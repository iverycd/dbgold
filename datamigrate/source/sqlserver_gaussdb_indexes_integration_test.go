package source

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Run against a stable SQL Server catalog. No target connection or DDL is needed.
func TestSQLServerGaussDBIndexesReadOnlyIntegration(t *testing.T) {
	if os.Getenv("DBGOLD_SQLSERVER_GAUSSDB_INDEX_COMPARE") != "1" {
		t.Skip("设置 DBGOLD_SQLSERVER_GAUSSDB_INDEX_COMPARE=1 启用只读索引对比")
	}
	dsn := os.Getenv("DBGOLD_SQLSERVER_PG_SOURCE_DSN")
	if dsn == "" {
		t.Skip("需要 DBGOLD_SQLSERVER_PG_SOURCE_DSN")
	}
	r, err := NewSQLServer(dsn, "", ConnPoolConfig{})
	if err != nil {
		t.Fatal("无法连接 SQL Server 源库")
	}
	defer r.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	// Use the source collation for both ordering and cross-schema ambiguity.
	tables, err := scanRoutineNames(r.db.QueryContext(ctx, `SELECT name FROM sys.tables
		WHERE type = 'U' GROUP BY name HAVING COUNT(*) = 1 ORDER BY name`))
	require.NoError(t, err)
	require.NotEmpty(t, tables)
	start := time.Now()
	original, err := r.GetIndexes(ctx)
	require.NoError(t, err)
	t.Logf("原查询（全库和指定表均读取整个目录）耗时 %s", time.Since(start))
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

	var raw map[[2]string][]string
	for _, scope := range [][]string{selected, tables} {
		start = time.Now()
		got, err := r.GetIndexesForTables(ctx, scope)
		require.NoError(t, err)
		t.Logf("按范围查询 %d 张表，%d 个索引，耗时 %s", len(scope), len(got), time.Since(start))
		var expected []IndexInfo
		for _, table := range scope {
			expected = append(expected, byTable[table]...)
		}
		require.Len(t, got, len(expected))
		for i, want := range expected {
			// XML splitting loses names containing ", " and gives INCLUDE
			// columns tied on key_ordinal no defined relative order.
			if !slices.Equal(want.Columns, got[i].Columns) {
				if raw == nil {
					raw = sqlServerGaussDBCatalogColumns(t, ctx, r)
				}
				want.Columns = raw[[2]string{want.TableName, want.IndexName}]
				require.NotEmpty(t, want.Columns)
			}
			require.Equal(t, want, got[i])
		}
	}
}

func sqlServerGaussDBCatalogColumns(t *testing.T, ctx context.Context, r *SQLServerReader) map[[2]string][]string {
	t.Helper()
	rows, err := r.db.QueryContext(ctx, `SELECT t.name, i.name, c.name
		FROM sys.index_columns ic
		JOIN sys.tables t ON t.object_id = ic.object_id
		JOIN sys.indexes i ON i.object_id = ic.object_id AND i.index_id = ic.index_id
		JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
		WHERE t.is_ms_shipped = 0 AND i.type > 0 AND i.is_primary_key = 0
		ORDER BY t.name, i.name, ic.key_ordinal, ic.index_column_id`)
	require.NoError(t, err)
	defer rows.Close()
	columns := make(map[[2]string][]string)
	for rows.Next() {
		var key [2]string
		var column string
		require.NoError(t, rows.Scan(&key[0], &key[1], &column))
		columns[key] = append(columns[key], column)
	}
	require.NoError(t, rows.Err())
	return columns
}
