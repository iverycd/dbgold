package source

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func oracleGaussDBIndexRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "INDEX_NAME", "COLUMN_NAME", "COLUMN_POSITION", "UNIQUENESS"})
}

func TestOracleGaussDBIndexesScopeAndOrder(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &OracleReader{db: db, owner: "APP"}
	for _, tables := range [][]string{nil, {}} {
		indexes, err := r.GetIndexesForTables(t.Context(), tables)
		require.NoError(t, err)
		require.Empty(t, indexes)
	}
	query := `FROM ALL_INDEXES i JOIN ALL_IND_COLUMNS ic .*WHERE i.TABLE_OWNER = i.OWNER AND i.OWNER = :1 AND i.TABLE_NAME IN \(:2,:3\) ` +
		`UNION ALL SELECT c.TABLE_NAME, c.INDEX_NAME, NULL, 0, 'PRIMARY' FROM ALL_CONSTRAINTS c ` +
		`WHERE c.CONSTRAINT_TYPE = 'P' AND c.INDEX_OWNER = c.OWNER AND c.INDEX_NAME IS NOT NULL AND c.OWNER = :4 AND c.TABLE_NAME IN \(:5,:6\)$`
	mock.ExpectQuery(query).WithArgs("APP", "O'Brien", "订单", "APP", "O'Brien", "订单").
		WillReturnRows(oracleGaussDBIndexRows().
			AddRow("订单", "PK_1", nil, 0, "PRIMARY").
			AddRow("订单", "IDX", "区域", 2, "NONUNIQUE").
			AddRow("O'Brien", "UNQ", "code", 1, "UNIQUE").
			AddRow("O'Brien", "RealPK", "id", 1, "UNIQUE").
			AddRow("订单", "PK_1", "编号", 1, "NONUNIQUE").
			AddRow("O'Brien", "RealPK", nil, 0, "PRIMARY").
			AddRow("订单", "IDX", "编号", 1, "NONUNIQUE").
			AddRow("O'Brien", "Another", "id", 1, "NONUNIQUE").
			AddRow("O'BRIEN", "Ignored", "id", 1, "NONUNIQUE")).RowsWillBeClosed()
	tables := []string{"订单", "O'Brien", "订单"}
	indexes, err := r.GetIndexesForTables(t.Context(), tables)
	require.NoError(t, err)
	require.Equal(t, []string{"订单", "O'Brien", "订单"}, tables)
	require.Equal(t, []IndexInfo{
		{TableName: "O'Brien", IndexName: "Another", Columns: []string{"id"}},
		{TableName: "O'Brien", IndexName: "UNQ", Columns: []string{"code"}, IsUnique: true},
		{TableName: "订单", IndexName: "IDX", Columns: []string{"编号", "区域"}},
	}, indexes)
}

func TestOracleGaussDBIndexesDiscardIncompleteBatches(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := &OracleReader{db: db, owner: "APP"}
	tables := make([]string, 501)
	args := []driver.Value{"APP"}
	for i := range tables {
		tables[i] = fmt.Sprintf("T%03d", i)
		args = append(args, tables[i])
	}
	mock.ExpectQuery("FROM ALL_INDEXES").WithArgs(slices.Concat(args[:501], args[:501])...).
		WillReturnRows(oracleGaussDBIndexRows().AddRow("T000", "A", "col", 1, "UNIQUE")).RowsWillBeClosed()
	failure := errors.New("catalog read interrupted")
	mock.ExpectQuery("FROM ALL_INDEXES").WithArgs("APP", "T500", "APP", "T500").
		WillReturnRows(oracleGaussDBIndexRows().AddRow("T500", "Z", "col", 1, "UNIQUE").RowError(0, failure)).RowsWillBeClosed()
	indexes, err := reader.GetIndexesForTables(t.Context(), tables)
	require.ErrorIs(t, err, failure)
	require.Nil(t, indexes)
}

func TestOracleGaussDBIndexesRejectIncompleteColumns(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := &OracleReader{db: db, owner: "APP"}
	for _, rows := range []*sqlmock.Rows{
		oracleGaussDBIndexRows().AddRow("T", "IDX", "b", 2, "UNIQUE"),
		oracleGaussDBIndexRows().AddRow("T", "IDX", "a", 1, "UNIQUE").AddRow("T", "IDX", "b", 1, "UNIQUE"),
		oracleGaussDBIndexRows().AddRow("T", "IDX", "a", "not a position", "UNIQUE"),
	} {
		mock.ExpectQuery("FROM ALL_INDEXES").WillReturnRows(rows).RowsWillBeClosed()
		indexes, err := reader.GetIndexesForTables(t.Context(), []string{"T"})
		require.Error(t, err)
		require.Nil(t, indexes)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	indexes, err := reader.GetIndexesForTables(ctx, []string{"T"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, indexes)
}
