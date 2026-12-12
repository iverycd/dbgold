package source

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestStreamPGMySQLRowsProjectionAndOrder(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	r := PostgresReader{db: db, schema: `Ap"p`}
	columns := []ColumnInfo{{Name: "Icon", PGMySQLDomainCast: "bytea"}, {Name: "Amount"}}
	mock.ExpectQuery(`SELECT "Icon"::pg_catalog.bytea AS "Icon", "Amount" FROM "Ap""p"."B""ooks" ORDER BY "Amount", "Icon"`).
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("Icon").OfType("BYTEA", []byte{}), sqlmock.NewColumn("Amount").OfType("NUMERIC", "")).
			AddRow([]byte{0, 255}, []byte("12345678901234567890.01")).AddRow([]byte{}, nil).AddRow(nil, []byte("0.00"))).RowsWillBeClosed()
	var batches [][][]any
	err = r.StreamPGMySQLRows(t.Context(), `B"ooks`, []string{"Amount", "Icon"}, 2, columns, func(cols, types []string, rows [][]any) error {
		require.Equal(t, []string{"Icon", "Amount"}, cols)
		require.Equal(t, []string{"BYTEA", "NUMERIC"}, types)
		batches = append(batches, rows)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, [][][]any{{{[]byte{0, 255}, "12345678901234567890.01"}, {[]byte{}, nil}}, {{nil, "0.00"}}}, batches)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStreamPGMySQLRowsKeylessSizeLimitAndCancellation(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	r := PostgresReader{db: db, schema: "public"}
	const query = `SELECT * FROM "public"."t"`
	mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"text"}).AddRow(strings.Repeat("x", 8<<20)).AddRow("next")).RowsWillBeClosed()
	var batches []int
	require.NoError(t, r.StreamPGMySQLRows(t.Context(), "t", nil, 2000, nil, func(_, _ []string, rows [][]any) error {
		batches = append(batches, len(rows))
		return nil
	}))
	require.Equal(t, []int{1, 1}, batches)
	for _, stop := range []error{errors.New("write failed"), context.Canceled} {
		mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"text"}).AddRow("first").AddRow("second")).RowsWillBeClosed()
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		err = r.StreamPGMySQLRows(ctx, "t", nil, 1, nil, func(_, _ []string, _ [][]any) error {
			calls++
			if stop == context.Canceled {
				cancel()
				return nil
			}
			return stop
		})
		cancel()
		require.ErrorIs(t, err, stop)
		require.Equal(t, 1, calls)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
