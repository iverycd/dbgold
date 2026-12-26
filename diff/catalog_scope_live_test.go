package diff

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/repair"

	"github.com/stretchr/testify/require"
)

// TestSchemaCompareDamengScopeLive only reads metadata. Use separate variables
// from the DDL fixtures so enabling it never enables a test that creates objects.
func TestSchemaCompareDamengScopeLive(t *testing.T) {
	const prefix = "DBGOLD_COMPARE_BENCH_"
	if os.Getenv(prefix+"DM_DSN") == "" || os.Getenv(prefix+"VASTBASE_DSN") == "" {
		t.Skip("requires dedicated schema comparison benchmark DSNs")
	}
	var names []string
	require.NoError(t, json.Unmarshal([]byte(os.Getenv(prefix+"TABLES")), &names))
	require.GreaterOrEqual(t, len(names), 2, "provide two or more source tables, using exact spellings")
	endpoint := func(driver, product, key string) CatalogEndpoint {
		db, err := sql.Open(driver, os.Getenv(prefix+key+"_DSN"))
		if err != nil {
			t.Fatalf("cannot open %s connection", product)
		}
		t.Cleanup(func() { _ = db.Close() })
		schema := os.Getenv(prefix + key + "_SCHEMA")
		require.NotEmpty(t, schema)
		return CatalogEndpoint{DB: db, Product: product, Namespace: schema, Observe: func(e CatalogEvent) {
			if e.Done {
				t.Logf("%s %s rows=%d first=%v elapsed=%v failure=%s", product, e.Stage, e.Rows, e.FirstRow, e.Elapsed, e.Failure)
			}
		}}
	}
	left, right := endpoint("dm", "dameng", "DM"), endpoint("postgres", "vastbase", "VASTBASE")
	var allSrc, allDst Catalog
	for i, selected := range [][]string{nil, names[:1], names} {
		opts := Options{Tables: selected}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
		src, dst, err := ReadComparisonCatalogs(ctx, left, right, opts)
		if err != nil {
			cancel()
			t.Fatalf("catalog read failed for scope %d, see stage timings", i)
		}
		loaded := time.Now()
		changes, views, err := BuildComparisonContext(ctx, src, dst, opts, nil)
		cancel()
		require.NoError(t, err)
		elapsed := time.Since(start)
		columns := 0
		for _, table := range src.Tables {
			columns += len(table.Columns)
		}
		digest := repair.Hash([]any{changes, views})
		t.Logf("selected=%d source_tables=%d source_columns=%d target_tables=%d views=%d changes=%d read=%v total=%v digest=%s",
			len(selected), len(src.Tables), columns, len(dst.Tables), len(views), len(changes), loaded.Sub(start), elapsed, digest)
		if i == 0 {
			allSrc, allDst = src, dst
			for _, name := range names {
				if allSrc.Tables[name] == nil {
					t.Fatal("benchmark selection contains a missing source table")
				}
			}
			continue
		}
		// Compare to selecting the same tables after loading the full catalogs.
		// Truncating a full DDL plan would incorrectly retain parent CREATEs.
		fullChanges, fullViews := BuildComparison(allSrc, allDst, opts)
		require.Equal(t, repair.Hash([]any{fullChanges, fullViews}), digest, "selected plan differs from full inventory planning")
	}
}
