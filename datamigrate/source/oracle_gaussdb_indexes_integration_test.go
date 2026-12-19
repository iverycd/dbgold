package source

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Compare both readers on a stable Oracle catalog. This only reads metadata.
func TestOracleGaussDBIndexesReadOnlyIntegration(t *testing.T) {
	dsn, schema := os.Getenv("DBGOLD_ORACLE_TEST_DSN"), os.Getenv("DBGOLD_ORACLE_TEST_SCHEMA")
	if dsn == "" || schema == "" {
		t.Skip("只读索引对比需要 DBGOLD_ORACLE_TEST_DSN 和 DBGOLD_ORACLE_TEST_SCHEMA")
	}
	r, err := NewOracle(dsn, schema, ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	tables, err := r.ListTables(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, tables)
	start := time.Now()
	original, err := r.GetIndexes(ctx)
	require.NoError(t, err)
	t.Logf("原查询（全库和指定表都读取整个目录）耗时 %s", time.Since(start))
	byTable := make(map[string][]IndexInfo)
	for _, idx := range original {
		byTable[idx.TableName] = append(byTable[idx.TableName], idx)
	}
	selected := tables[:1]
	for _, table := range tables {
		if len(byTable[table]) > 0 {
			selected = []string{table}
			break
		}
	}
	for _, scope := range [][]string{selected, tables} {
		start = time.Now()
		got, err := r.GetIndexesForTables(ctx, scope)
		require.NoError(t, err)
		t.Logf("按范围查询 %d 张表，%d 个索引，耗时 %s", len(scope), len(got), time.Since(start))
		expected := make([]IndexInfo, 0, len(got))
		for _, table := range scope {
			expected = append(expected, byTable[table]...)
		}
		require.Equal(t, expected, got)
	}
}
