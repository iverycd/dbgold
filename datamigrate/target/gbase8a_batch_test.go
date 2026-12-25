package target

import (
	"errors"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestGBase8aSkipOnlyConfirmedIntegerOverflow(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &GBase8aWriter{schema: "dst", db: db, packet: 4096}
	cols, types := []string{"i", "u", "d"}, []string{"int", "bigint", "date"}
	info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
		{Name: "i", DataType: "int"}, {Name: "u", DataType: "bigint", FormattedType: "bigint unsigned"}, {Name: "d", DataType: "date", IsNullable: true},
	}}
	plan, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, false, false)
	require.NoError(t, err)
	require.True(t, plan.CheckValues)
	rows := [][]any{{1, "2", nil}, {-2147483648, []byte("18446744073709551615"), nil}, {3, "4", nil}}
	require.NoError(t, w.ValidateGBase8aBatch("orders", cols, types, rows))
	require.ErrorIs(t, w.CopyData(t.Context(), "orders", cols, types, rows), valueconv.ErrGBase8aIntegerOverflow)
	mock.ExpectExec("INSERT INTO .*orders").WithArgs(1, 2, nil, 3, 4, nil).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectQuery("SHOW WARNINGS LIMIT 1").WillReturnRows(sqlmock.NewRows([]string{"Level", "Code", "Message"}))
	skips := 0
	var accepted [][]any
	hooks := GBase8aBatchHooks{
		Skip: func(i int, columns []int) error {
			skips++
			require.Equal(t, 1, i)
			require.Equal(t, []int{0, 1}, columns)
			return nil
		},
		Committed: func(rows [][]any) { accepted = append(accepted, rows...) },
	}
	n, err := w.CopyGBase8aBatchWithHooks(t.Context(), "orders", cols, types, rows, hooks)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	require.Equal(t, 1, skips)
	require.Equal(t, [][]any{rows[0], rows[2]}, accepted)
	for _, bad := range [][][]any{
		{{-2147483648, "bad", nil}}, {{-2147483648, "2", "0000-00-00"}}, {{"oops", "1", nil}},
	} {
		require.Error(t, w.ValidateGBase8aBatch("orders", cols, types, bad))
		n, err := w.CopyGBase8aBatchWithHooks(t.Context(), "orders", cols, types, bad, hooks)
		require.Error(t, err)
		require.Zero(t, n)
	}
	require.Equal(t, 1, skips)

	// Driver errors stay fatal even if they mention the same type of range.
	sentinel := errors.New("out of range value for column")
	mock.ExpectExec("INSERT INTO .*orders").WillReturnError(sentinel)
	n, err = w.CopyGBase8aBatchWithHooks(t.Context(), "orders", cols, types, rows, hooks)
	require.ErrorIs(t, err, sentinel)
	require.Zero(t, n)
	require.Equal(t, 2, skips)
	require.Len(t, accepted, 2)
	require.NoError(t, mock.ExpectationsWereMet())
}
