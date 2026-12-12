package source

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLIndexesForTables(t *testing.T) {
	r, mock := newIndexTestMySQLReader(t, "App")
	fields := []string{"schema", "table", "index", "non_unique", "ordinal", "column", "prefix", "method", "collation"}
	mock.ExpectQuery("SELECT TABLE_SCHEMA,TABLE_NAME,INDEX_NAME.*FROM information_schema.STATISTICS .*TABLE_NAME IN .*ORDER BY TABLE_NAME,INDEX_NAME,SEQ_IN_INDEX").
		WithArgs("App", "Orders", "Items").WillReturnRows(sqlmock.NewRows(fields).
		AddRow("App", "Orders", "PRIMARY", 0, 1, "id", nil, "BTREE", "A").
		AddRow("App", "Items", "PRIMARY", 0, 1, "item", nil, "BTREE", "D").
		AddRow("app", "Orders", "PRIMARY", 0, 1, "bad_schema", nil, "BTREE", "D").
		AddRow("App", "orders", "PRIMARY", 0, 1, "bad_table", nil, "BTREE", "D").
		AddRow("App", "Orders", "ix", 1, 1, "id", nil, "BTREE", "A").
		AddRow("App", "Orders", "ix", 1, 2, "label", 8, "BTREE", "D")).
		RowsWillBeClosed()
	got, err := r.NativeIndexesForTables(t.Context(), []string{"Orders", "Items", "Orders"})
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.True(t, got[0].IsPrimary)
	require.Equal(t, []string{"id"}, got[0].Columns)
	require.True(t, got[1].IsPrimary)
	require.Equal(t, []string{"item"}, got[1].Columns)
	require.Equal(t, []bool{true}, got[1].Descending)
	require.Equal(t, []string{"id", "label"}, got[2].Columns)
	require.Equal(t, []int{0, 8}, got[2].MySQLPrefixLengths)
	require.Equal(t, []bool{false, true}, got[2].Descending)
	mock.ExpectQuery("SELECT TABLE_SCHEMA,TABLE_NAME,INDEX_NAME").WithArgs("App", "A", "B").WillReturnRows(
		sqlmock.NewRows(fields).AddRow("App", "A", "PRIMARY", 0, 1, "id", nil, "BTREE", "A").
			AddRow("App", "B", "PRIMARY", 0, 1, "id", nil, "BTREE", "A").RowError(1, errors.New("incomplete catalog")))
	got, err = r.NativeIndexesForTables(t.Context(), []string{"A", "B"})
	require.ErrorContains(t, err, "incomplete")
	require.Nil(t, got)
}
