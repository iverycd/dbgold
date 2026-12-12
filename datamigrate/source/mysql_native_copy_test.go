package source

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLCopyExplicitProjection(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "Db`A"}
	cols := []ColumnInfo{
		{Name: "Key", DataType: "bigint", Extra: "auto_increment"},
		{Name: "Gen", DataType: "int", Generated: "1+1"},
		{Name: "Text", DataType: "text", Extra: "INVISIBLE"},
		{Name: "Stored", DataType: "int", Extra: "STORED GENERATED INVISIBLE"},
		{Name: "At", DataType: "timestamp", Extra: "DEFAULT_GENERATED on update CURRENT_TIMESTAMP(6)"},
		{Name: "Bits", DataType: "bit"},
		{Name: "Label", DataType: "enum"},
		{Name: "Pos", DataType: "point"},
	}
	names := []string{"Key", "Text", "At", "Bits", "Label", "Pos"}
	mock.ExpectQuery("SELECT @@SESSION.time_zone").WillReturnRows(sqlmock.NewRows([]string{"tz"}).AddRow("+08:00"))
	mock.ExpectExec("SET SESSION time_zone=").WillReturnResult(sqlmock.NewResult(0, 0))
	query := "SELECT `Key`,`Text`,CAST(`At` AS CHAR) AS `At`,CAST(`Bits` AS UNSIGNED) AS `Bits`,CAST(`Label` AS UNSIGNED) AS `Label`,CONCAT(UNHEX(LPAD(HEX(ST_SRID(`Pos`)),8,'0')),ST_AsBinary(`Pos`)) AS `Pos` FROM `Db``A`.`T``x`"
	mock.ExpectPrepare(regexp.QuoteMeta(query)).WillBeClosed().ExpectQuery().RowsWillBeClosed().
		WillReturnRows(sqlmock.NewRows(names).
			AddRow(0, []byte("a\x00b"), []byte("2024-00-12 11:12:13.000001"), []byte("18446744073709551615"), 1, []byte{0, 0, 16, 230, 1}).
			AddRow(1, []byte(nil), nil, nil, nil, nil).
			AddRow(2, nil, nil, nil, nil, nil))
	mock.ExpectExec(regexp.QuoteMeta("SET SESSION time_zone=?")).WithArgs("+08:00").WillReturnResult(sqlmock.NewResult(0, 0))
	var batches [][][]any
	err := r.StreamNativeMySQLRows(t.Context(), "T`x", cols, "stream", 2, func(got, types []string, batch [][]any) error {
		require.Equal(t, names, got)
		require.Equal(t, "mysql-native:point", types[5])
		batches = append(batches, batch)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, batches, 2)
	require.Equal(t, []any{int64(0), []byte("a\x00b"), []byte("2024-00-12 11:12:13.000001"), []byte("18446744073709551615"), int64(1), []byte{0, 0, 16, 230, 1}}, batches[0][0])
	require.Equal(t, []byte{}, batches[0][1][1])
	require.Nil(t, batches[1][0][1])
	require.Equal(t, "Gen", cols[1].Name)
}

func TestNativeMySQLCopyOffsetAndKeylessFallback(t *testing.T) {
	for _, paged := range []bool{true, false} {
		t.Run(map[bool]string{true: "composite", false: "keyless"}[paged], func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &MySQLReader{db: db, dbName: "src"}
			keys := sqlmock.NewRows([]string{"COLUMN_NAME"})
			if paged {
				keys.AddRow("a").AddRow("b")
			}
			mock.ExpectQuery("SELECT COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE").WithArgs("src", "T").WillReturnRows(keys)
			mock.ExpectQuery("SELECT @@SESSION.time_zone").WillReturnRows(sqlmock.NewRows([]string{"tz"}).AddRow("+00:00"))
			query := "SELECT `a`,`b` FROM `src`.`T`"
			if paged {
				query += " ORDER BY `T`.`a`,`T`.`b` LIMIT ? OFFSET ?"
			}
			stmt := mock.ExpectPrepare(regexp.QuoteMeta(query) + "$").WillBeClosed()
			values := sqlmock.NewRows([]string{"a", "b"}).AddRow(1, 2).AddRow(1, 3)
			if paged {
				stmt.ExpectQuery().WithArgs(2, 0).WillReturnRows(values)
				stmt.ExpectQuery().WithArgs(2, 2).WillReturnRows(sqlmock.NewRows([]string{"a", "b"}).AddRow(2, 4))
			} else {
				stmt.ExpectQuery().WillReturnRows(values.AddRow(1, 3))
			}
			var rows [][]any
			err := r.StreamNativeMySQLRows(t.Context(), "T", []ColumnInfo{{Name: "a", DataType: "int"}, {Name: "b", DataType: "int"}}, "offset", 2, func(_, _ []string, batch [][]any) error {
				rows = append(rows, batch...)
				return nil
			})
			require.NoError(t, err)
			require.Len(t, rows, 3)
			if !paged {
				require.Equal(t, rows[1], rows[2])
			}
		})
	}
}

func TestNativeMySQLCopyWideRowsAndSourceCleanup(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "src"}
	mock.ExpectQuery("SELECT @@SESSION.time_zone").WillReturnRows(sqlmock.NewRows([]string{"tz"}).AddRow("SYSTEM"))
	mock.ExpectExec("SET SESSION time_zone=").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare("SELECT `data` FROM").WillBeClosed().ExpectQuery().RowsWillBeClosed().WillReturnRows(
		sqlmock.NewRows([]string{"data"}).AddRow(strings.Repeat("a", 8<<20)).AddRow("next").AddRow("tail"))
	mock.ExpectExec("SET SESSION time_zone=").WithArgs("SYSTEM").WillReturnError(errors.New("restore failed"))
	stop := errors.New("stop after first batch")
	err := r.StreamNativeMySQLRows(t.Context(), "T", []ColumnInfo{{Name: "data", DataType: "longtext"}}, "", 20000, func(_, _ []string, batch [][]any) error {
		require.Len(t, batch, 1)
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Zero(t, db.Stats().OpenConnections)
}
