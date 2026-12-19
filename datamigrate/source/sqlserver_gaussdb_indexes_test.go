package source

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func sqlServerGaussDBIndexRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"object_id", "index_id", "table_name", "index_name", "is_unique", "column_name"})
}

func TestSQLServerGaussDBIndexesScopeAndOrder(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &SQLServerReader{db: db}
	for _, scope := range [][]string{nil, {}} {
		got, err := r.GetIndexesForTables(t.Context(), scope)
		require.NoError(t, err)
		require.Empty(t, got)
	}
	query := strings.ToUpper(sqlServerGaussDBIndexes)
	require.NotContains(t, query, "FOR XML")
	require.NotContains(t, query, "STUFF(")
	require.NotContains(t, query, "IS_INCLUDED_COLUMN")
	mock.ExpectQuery("FROM sys.tables t .*JOIN sys.index_columns ic .*JOIN sys.columns c .*"+
		"WHERE t.is_ms_shipped = 0 AND i.type > 0 AND i.is_primary_key = 0 AND t.name IN \\(@p1,@p2\\) "+
		"ORDER BY t.name, i.name, i.object_id, i.index_id, ic.key_ordinal, ic.index_column_id$").
		WithArgs("accounts", "O'Brien").WillReturnRows(sqlServerGaussDBIndexRows().
		// A collation match outside the exact scope must be discarded.
		AddRow(7, 1, "Accounts", "other", false, "Id").
		// The INCLUDE column with ordinal zero retains its legacy position.
		AddRow(42, 3, "accounts", "IX_Shared", true, "Payload").
		AddRow(42, 3, "accounts", "IX_Shared", true, "Region, Code").
		AddRow(42, 3, "accounts", "IX_Shared", true, "Id").
		AddRow(42, 2, "accounts", "UX_Label", true, "标签").
		AddRow(17, 3, "O'Brien", "IX_Shared", false, "Id")).RowsWillBeClosed()

	tables := []string{"accounts", "O'Brien", "accounts"}
	got, err := r.GetIndexesForTables(t.Context(), tables)
	require.NoError(t, err)
	require.Equal(t, []string{"accounts", "O'Brien", "accounts"}, tables)
	require.Equal(t, []IndexInfo{
		{TableName: "accounts", IndexName: "IX_Shared", IsUnique: true, Columns: []string{"Payload", "Region, Code", "Id"}},
		{TableName: "accounts", IndexName: "UX_Label", IsUnique: true, Columns: []string{"标签"}},
		{TableName: "O'Brien", IndexName: "IX_Shared", Columns: []string{"Id"}},
	}, got)
}

func TestSQLServerGaussDBIndexesBatches(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	db.SetMaxOpenConns(1)
	r := &SQLServerReader{db: db}
	var tables []string
	var args []driver.Value
	for i := range sqlServerBatchSize {
		table := fmt.Sprintf("a%03d", i)
		tables = append(tables, table)
		args = append(args, table)
	}
	tables = append(tables, "Z")
	failure := errors.New("catalog read interrupted")
	for _, fail := range []bool{true, false} {
		mock.ExpectQuery("FROM sys.tables t").WithArgs(args...).
			WillReturnRows(sqlServerGaussDBIndexRows().AddRow(1, 2, "a000", "IX", false, "Id")).RowsWillBeClosed()
		last := sqlServerGaussDBIndexRows().AddRow(2, 2, "Z", "IX", false, "Code")
		if fail {
			last.RowError(0, failure)
		}
		mock.ExpectQuery("FROM sys.tables t").WithArgs("Z").WillReturnRows(last).RowsWillBeClosed()
		got, err := r.GetIndexesForTables(t.Context(), tables)
		if fail {
			require.ErrorIs(t, err, failure)
			require.Nil(t, got)
			continue
		}
		require.NoError(t, err)
		require.Len(t, got, 2)
		require.Equal(t, "a000", got[0].TableName)
		require.Equal(t, "Z", got[1].TableName)
	}
}

func TestSQLServerGaussDBIndexesDiscardFailedRead(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &SQLServerReader{db: db}
	mock.ExpectQuery("FROM sys.tables t").WithArgs("T").WillReturnRows(sqlServerGaussDBIndexRows().
		AddRow(1, 2, "T", "IX", false, "Code").
		AddRow(1, 2, "T", "IX", false, nil)).RowsWillBeClosed()
	got, err := r.GetIndexesForTables(t.Context(), []string{"T"})
	require.Error(t, err)
	require.Nil(t, got)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err = r.GetIndexesForTables(ctx, []string{"T"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
}
