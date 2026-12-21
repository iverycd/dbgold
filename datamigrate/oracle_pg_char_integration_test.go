//go:build integration

package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// Run against a dedicated PG-family instance. Only the Oracle reader is a
// fixture. The real target performs type validation, CREATE TABLE and writes.
func TestOraclePGCharTargetIntegration(t *testing.T) {
	product := os.Getenv("DBGOLD_CHAR_LENGTH_TEST_TARGET")
	dsn := os.Getenv("DBGOLD_CHAR_LENGTH_TEST_DSN")
	if dsn == "" || os.Getenv("DBGOLD_CHAR_LENGTH_TEST_ALLOW_DDL") != "1" {
		t.Skip("requires DBGOLD_CHAR_LENGTH_TEST_TARGET, DBGOLD_CHAR_LENGTH_TEST_DSN and DBGOLD_CHAR_LENGTH_TEST_ALLOW_DDL=1")
	}
	require.True(t, source.IsPGFamily(product))
	driver := "postgres"
	switch product {
	case "gaussdb":
		driver = "opengauss"
	case "highgo":
		driver = "highgo"
	}
	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	defer db.Close()

	// Five GBK bytes become seven UTF-8 bytes after the source driver decodes them.
	value, err := simplifiedchinese.GBK.NewDecoder().String("\xd6\xd0\xb9\xfaA")
	require.NoError(t, err)
	require.Equal(t, "中国A", value)
	for _, tc := range []struct {
		factor              float64
		fixed               bool
		varcharLen, charLen int
	}{{1.5, false, 8, 2}, {4, true, 20, 8}} {
		t.Run(fmt.Sprintf("%s_%gx", product, tc.factor), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			schema := fmt.Sprintf("dbgold_chars_%x", time.Now().UnixNano())
			_, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema)
			require.NoError(t, err)
			defer func() {
				cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
				defer stop()
				if _, err := db.ExecContext(cleanup, "DROP TABLE IF EXISTS "+schema+".sample"); err != nil {
					t.Error(err)
				}
				if _, err := db.ExecContext(cleanup, "DROP SCHEMA "+schema); err != nil {
					t.Error(err)
				}
			}()
			w, err := newPGFamilyFixtureWriter(product, dsn, schema)
			require.NoError(t, err)
			defer w.Close()
			r := &oracleMySQLLiveReader{
				tables: []source.TableDDLInfo{{TableName: "sample", Columns: []source.ColumnInfo{
					{Name: "label", DataType: "VARCHAR2", Length: 5, DataLength: 5, CharUsed: "B", IsNullable: true},
					{Name: "flag", DataType: "CHAR", Length: 2, DataLength: 2, CharUsed: "B", IsNullable: true},
				}}},
				data: map[string][][]any{"sample": {{value, "OK"}}},
			}
			job := &Job{LogCh: make(chan string, 4096)}
			m := NewMigrator(r, w, job, Config{
				TargetDBType: product, TargetSchema: schema, Mode: "include", Filter: "sample",
				Content: "both", PageSize: 10, MaxParallel: 1, CaptureRepair: true,
				CharLengthMultiplier: tc.factor, ScaleFixedChar: tc.fixed,
			})
			p := m.PreflightPartitions(ctx)
			require.True(t, p.CanStart, "preflight=%+v", p)
			report := m.Run(ctx)
			require.False(t, report.HasFailures(), "report=%+v logs=%v", report, drainLogs(job))
			for column, want := range map[string]int{"label": tc.varcharLen, "flag": tc.charLen} {
				var length int
				require.NoError(t, db.QueryRowContext(ctx, `SELECT character_maximum_length FROM information_schema.columns
					WHERE table_schema=$1 AND table_name='sample' AND column_name=$2`, schema, column).Scan(&length))
				require.Equal(t, want, length, column)
			}
			var actual string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT label FROM "+schema+".sample").Scan(&actual))
			require.Equal(t, value, actual)
		})
	}
}
