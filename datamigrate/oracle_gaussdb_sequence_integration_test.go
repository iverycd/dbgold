package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// Opt in with a disposable Oracle account and GaussDB database. Register
// cleanup only after each CREATE succeeds. The target schema is new per run.
func TestOracleGaussDBSequenceMigrationIntegration(t *testing.T) {
	srcDSN := os.Getenv("DBGOLD_ORACLE_GAUSS_SEQUENCE_SOURCE_DSN")
	dstDSN := os.Getenv("DBGOLD_ORACLE_GAUSS_SEQUENCE_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" || os.Getenv("DBGOLD_ORACLE_GAUSS_SEQUENCE_ALLOW_DDL") != "1" {
		t.Skip("requires disposable DBGOLD_ORACLE_GAUSS_SEQUENCE_SOURCE_DSN / TARGET_DSN and DBGOLD_ORACLE_GAUSS_SEQUENCE_ALLOW_DDL=1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	src, err := sql.Open("oracle", srcDSN)
	require.NoError(t, err)
	defer src.Close()
	dst, err := sql.Open("opengauss", dstDSN)
	require.NoError(t, err)
	defer dst.Close()
	var owner string
	require.NoError(t, src.QueryRowContext(ctx, "SELECT USER FROM DUAL").Scan(&owner))
	require.Regexp(t, "^[A-Z][A-Z0-9_$#]*$", owner)
	for _, tc := range []struct {
		name                string
		oracle, gauss, want int64
		unavailable         bool
	}{
		{"history", 801, 0, 1001, false},
		{"oracle", 1201, 0, 1201, false},
		{"gauss", 1201, 1501, 1501, false},
		{"lagging", 801, 1, 1001, false},
		{"missing", 1, 0, 1001, true},
		{"missing_with_progress", 1, 1501, 1501, true},
		{"shared_then_repaired", 801, 1, 2001, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := func(db *sql.DB, query string) {
				t.Helper()
				_, err := db.ExecContext(ctx, query)
				require.NoError(t, err, query)
			}
			cleanup := func(db *sql.DB, query string) {
				c, stop := context.WithTimeout(context.Background(), 15*time.Second)
				defer stop()
				if _, err := db.ExecContext(c, query); err != nil {
					t.Errorf("%s: %v", query, err)
				}
			}

			name := fmt.Sprintf("DGS%X", time.Now().UnixNano())
			table, seq := owner+"."+name, owner+"."+name+"_S"
			exec(src, fmt.Sprintf("CREATE SEQUENCE %s START WITH %d INCREMENT BY 1 NOCACHE NOCYCLE", seq, tc.oracle))
			sequenceExists := true
			defer func() {
				if sequenceExists {
					cleanup(src, "DROP SEQUENCE "+seq)
				}
			}()
			exec(src, "CREATE TABLE "+table+" (ID NUMBER(18) PRIMARY KEY, TAG NUMBER(4) NOT NULL)")
			defer cleanup(src, "DROP TABLE "+table+" PURGE") // also drops its trigger
			exec(src, "CREATE TRIGGER "+table+"_TR BEFORE INSERT ON "+table+" FOR EACH ROW BEGIN IF :NEW.ID IS NULL THEN SELECT "+seq+".NEXTVAL INTO :NEW.ID FROM DUAL; END IF; END;")
			if tc.oracle == 1 {
				exec(src, "INSERT INTO "+table+" (TAG) VALUES (1)")
			} else {
				exec(src, "INSERT INTO "+table+" (ID,TAG) VALUES (1,1)")
			}
			exec(src, "INSERT INTO "+table+" (ID,TAG) VALUES (1000,2)")
			if tc.unavailable {
				// Keep the enabled INSERT trigger visible, but omit its sequence from ALL_SEQUENCES.
				exec(src, "DROP SEQUENCE "+seq)
				sequenceExists = false
			}

			schema := strings.ToLower(name) + "_test"
			exec(dst, "CREATE SCHEMA "+schema)
			defer cleanup(dst, "DROP SCHEMA "+schema+" CASCADE")
			to := schema + "." + strings.ToLower(name)
			targetSeq := schema + ".seq_" + strings.ToLower(name) + "_id"
			if tc.gauss > 0 {
				exec(dst, fmt.Sprintf("CREATE SEQUENCE %s START %d", targetSeq, tc.gauss))
			}
			shared := tc.name == "shared_then_repaired"
			if shared {
				exec(dst, "CREATE TABLE "+schema+".other (id bigint DEFAULT nextval('"+targetSeq+"'))")
			}
			r, err := source.NewOracle(srcDSN, owner, source.ConnPoolConfig{})
			require.NoError(t, err)
			defer r.Close()
			w, err := target.NewGaussDB(dstDSN, schema, target.ConnPoolConfig{})
			require.NoError(t, err)
			defer w.Close()
			job := &Job{LogCh: make(chan string, 512)}
			m := NewMigrator(r, w, job, Config{
				Mode: "include", Filter: name, Content: "both", TargetDBType: "gaussdb", TargetSchema: schema,
				LowerCaseNames: true, PageSize: 10, MaxParallel: 1, IntraTableParallel: 1, CaptureRepair: true,
			})
			report := m.Run(ctx)
			logs := strings.Join(drainLogs(job), "\n")
			require.Equal(t, shared, report.HasFailures(), "report=%+v logs=%s", report, logs)
			if shared {
				require.Equal(t, 1, report.Data.Success)
				require.Equal(t, 1, report.Sequences.Failed)
				require.Contains(t, report.Sequences.Items[0].Error, "共享")
				obj := gaussCalibrationLedger(t, report)
				// Remove the conflicting dependency and raise MAX before retry.
				exec(dst, "DROP TABLE "+schema+".other")
				exec(dst, "INSERT INTO "+to+" (id,tag) VALUES (2000,5)")
				obj.Units, err = target.ExecuteRepair(ctx, w, obj, obj.Units, nil)
				require.NoError(t, err)
				require.True(t, obj.AllUnitsSucceeded())
				verified, err := target.InspectRepair(ctx, w, obj)
				require.NoError(t, err)
				require.Equal(t, "succeeded", verified.Status, verified.Message)
			} else {
				require.Equal(t, 1, report.Sequences.Success)
			}
			if tc.unavailable {
				require.Len(t, report.Warnings, 1)
				require.Contains(t, report.Warnings[0].Reason, seq)
				require.Contains(t, report.Warnings[0].Reason, fmt.Sprint(tc.want))
				require.Contains(t, logs, report.Warnings[0].Reason)
			} else {
				require.Empty(t, report.Warnings)
			}

			exec(dst, "INSERT INTO "+to+" (tag) VALUES (3)")
			exec(dst, "INSERT INTO "+to+" (tag) VALUES (4)")
			rows, err := dst.QueryContext(ctx, "SELECT id FROM "+to+" ORDER BY tag")
			require.NoError(t, err)
			defer rows.Close()
			var ids []int64
			for rows.Next() {
				var id int64
				require.NoError(t, rows.Scan(&id))
				ids = append(ids, id)
			}
			require.NoError(t, rows.Err())
			want := []int64{1, 1000, tc.want, tc.want + 1}
			if shared {
				want = append(want, 2000)
			}
			require.Equal(t, want, ids)
		})
	}
}
