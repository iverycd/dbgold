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

func TestUpsertCascadeScopeIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated CDC matrix targets")
	}
	for _, product := range []string{"postgres", "gaussdb"} {
		t.Run(product, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			schema := fmt.Sprintf("itups_%x", time.Now().UnixNano())
			cfg := Config{TargetDBType: product, TargetDSN: matrixTargetDSN(t, product), TargetSchema: schema, JobID: schema, ManagedCheckpoint: true}
			db, err := openTargetDB(cfg)
			require.NoError(t, err)
			defer db.Close()
			exec := func(q string) { t.Helper(); _, err := db.ExecContext(ctx, q); require.NoError(t, err, q) }
			exec("CREATE SCHEMA " + schema)
			defer func() { _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, err) }()
			exec("CREATE TABLE " + schema + ".parent_tbl (id INT PRIMARY KEY, external_id INT UNIQUE)")
			exec("CREATE TABLE " + schema + ".external_tbl (ref_id INT REFERENCES " + schema + ".parent_tbl(external_id) ON UPDATE CASCADE)")
			exec("INSERT INTO " + schema + ".parent_tbl VALUES (1,10)")
			exec("INSERT INTO " + schema + ".external_tbl VALUES (10)")
			require.NoError(t, ClaimTargetSchema(ctx, cfg, nil, func(string) (bool, error) { return false, nil }))
			pos := Position{File: "bin.000001", Pos: 10}
			require.NoError(t, InitializeTargetBootstrapRecord(ctx, cfg, BootstrapRecord{State: "completed", Position: pos}))
			a, err := newExistingTargetApplier(ctx, cfg)
			require.NoError(t, err)
			defer a.Close()
			table := &TableInfo{Name: "parent_tbl", Columns: []string{"id", "external_id"}, ColumnTypes: []string{"INT", "INT"}, LocatorStrategy: LocatorPrimaryKey, PrimaryKey: []int{0}, LocatorColumns: []string{"id"}, ForeignKeysKnown: true}
			next := Position{File: pos.File, Pos: 30}
			insert := func(id, n int64) Change { return Change{Table: table, Action: "insert", After: []any{id, n}} }
			_, err = applyExistingCheckpoint(ctx, a, []Change{insert(2, 11), insert(1, 20)}, pos, next, "")
			require.ErrorContains(t, err, "级联")
			old, ok, err := a.LoadCheckpoint(ctx)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, pos, old)
			var n int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT ref_id FROM "+schema+".external_tbl").Scan(&n))
			require.Equal(t, 10, n)
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+schema+".parent_tbl").Scan(&n))
			require.Equal(t, 1, n)
			_, err = applyExistingCheckpoint(ctx, a, []Change{insert(2, 11), insert(1, 10)}, pos, next, "")
			require.NoError(t, err)
		})
	}
}
