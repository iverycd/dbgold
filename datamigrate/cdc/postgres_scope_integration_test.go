//go:build integration

package cdc

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPGSequenceScopeIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated matrix targets")
	}
	for _, target := range []string{"postgres", "gaussdb"} {
		t.Run(target, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			schema := fmt.Sprintf("itseq_%x", time.Now().UnixNano())
			q := schema + "."
			cfg := Config{JobID: schema, TargetDBType: target, TargetSchema: schema, TargetDSN: matrixTargetDSN(t, target), LowerCaseNames: true}
			db, err := openTargetDB(cfg)
			require.NoError(t, err)
			defer db.Close()
			run := func(stmt string) {
				t.Helper()
				_, err := db.ExecContext(ctx, stmt)
				require.NoError(t, err, stmt)
			}
			// Use an isolated NOLOGIN role only for the PostgreSQL permission test.
			if target == "postgres" {
				run("CREATE ROLE " + schema + " NOLOGIN")
				defer func() { _, e := db.Exec("DROP ROLE " + schema); require.NoError(t, e) }()
			}
			run("CREATE SCHEMA " + schema)
			defer func() { _, e := db.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, e) }()
			var tables []TableInfo
			for i, name := range []string{"orders", "audit_log"} {
				run("CREATE TABLE " + q + name + " (id serial PRIMARY KEY)")
				run(fmt.Sprintf("INSERT INTO %s%s VALUES (%d)", q, name, (i+1)*100))
				tables = append(tables, TableInfo{Name: name, Columns: []string{"id"}, AutoIncrement: []int{0}})
			}
			run("CREATE TABLE " + q + "unselected (id INT DEFAULT nextval('" + q + "audit_log_id_seq'::regclass))")
			a, err := newPostgresApplier(ctx, cfg)
			require.NoError(t, err)
			defer a.Close()
			a.db.SetMaxOpenConns(1)
			assertSequences := func(want ...int) {
				t.Helper()
				for i, table := range tables {
					var last int
					var called bool
					require.NoError(t, db.QueryRowContext(ctx, "SELECT last_value,is_called FROM "+q+table.Name+"_id_seq").Scan(&last, &called))
					require.Equal(t, want[i], last)
					require.False(t, called)
				}
			}
			require.ErrorContains(t, a.SyncSequences(ctx, tables), "共享")
			assertSequences(1, 1)
			run("DROP TABLE " + q + "unselected")
			if target == "postgres" {
				run("GRANT USAGE ON SCHEMA " + schema + " TO " + schema)
				run("GRANT SELECT ON ALL TABLES IN SCHEMA " + schema + " TO " + schema)
				run("GRANT SELECT ON ALL SEQUENCES IN SCHEMA " + schema + " TO " + schema)
				run("GRANT UPDATE ON SEQUENCE " + q + "orders_id_seq TO " + schema)
				_, err = a.db.ExecContext(ctx, "SET ROLE "+schema)
				require.NoError(t, err)
				require.ErrorContains(t, a.SyncSequences(ctx, tables), "audit_log_id_seq")
				assertSequences(101, 1)
				_, err = a.db.ExecContext(ctx, "RESET ROLE")
				require.NoError(t, err)
			}
			require.NoError(t, a.SyncSequences(ctx, tables))
			assertSequences(101, 201)
			require.NoError(t, a.SyncSequences(ctx, tables))
			assertSequences(101, 201)

			if target == "postgres" {
				// Both first tuples have ctid=(0,1). A ctid-only mutation can
				// silently write the unselected tuple from the other partition.
				run("CREATE TABLE " + q + "ledger (amount INT) PARTITION BY LIST(amount)")
				run("CREATE TABLE " + q + "ledger_a PARTITION OF " + q + "ledger FOR VALUES IN (1,3)")
				run("CREATE TABLE " + q + "ledger_b PARTITION OF " + q + "ledger FOR VALUES IN (2)")
				run("INSERT INTO " + q + "ledger VALUES(1),(2)")
				keyless := &TableInfo{Name: "ledger", Columns: []string{"amount"}, ColumnTypes: []string{"INT"}, LocatorColumns: []string{"amount"}, LocatorStrategy: LocatorFullRow}
				_, err = a.Apply(ctx, []Change{{Table: keyless, Action: "update", Before: []any{1}, After: []any{3}}, {Table: keyless, Action: "delete", Before: []any{3}}}, Position{File: "bin.000001", Pos: 201})
				require.NoError(t, err)
				var count, amount int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*),max(amount) FROM "+q+"ledger").Scan(&count, &amount))
				require.Equal(t, 1, count)
				require.Equal(t, 2, amount)
			}
		})
	}
}
