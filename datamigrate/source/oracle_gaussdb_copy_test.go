package source

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestOracleGaussDBCopyLOBPageKeepsOrderAndRange(t *testing.T) {
	r, mock := oraclePageTestReader(t, 19)
	for _, tc := range []struct {
		keys   []string
		offset int64
		query  string
	}{
		{[]string{"ID"}, 0, `SELECT * FROM "Mi""xed"."T" ORDER BY "ID" OFFSET 0 ROWS FETCH NEXT 20 ROWS ONLY`},
		{nil, 40, `SELECT * FROM "Mi""xed"."T" ORDER BY ROWID OFFSET 40 ROWS FETCH NEXT 20 ROWS ONLY`},
		{[]string{`I"D`, "Part"}, 40, `SELECT /*+ FIRST_ROWS(20) */ * FROM "Mi""xed"."T" ORDER BY "I""D", "Part" OFFSET 40 ROWS FETCH NEXT 20 ROWS ONLY`},
	} {
		mock.ExpectQuery(tc.query).WillReturnRows(sqlmock.NewRows([]string{"ID"}).AddRow(1)).RowsWillBeClosed()
		_, _, rows, err := r.ReadLOBPage(t.Context(), "T", tc.keys, tc.offset, 20)
		require.NoError(t, err)
		require.Len(t, rows, 1)
	}
	r.version = 11
	r.pageColumns.Store("T", []string{"ID"})
	mock.ExpectQuery(`SELECT DBG_PAGE."ID" FROM (SELECT DBG_INNER.*, ROWNUM "DBGOLD_PAGE_ROWNUM" FROM (SELECT * FROM "Mi""xed"."T" ORDER BY "ID") DBG_INNER WHERE ROWNUM <= 60) DBG_PAGE WHERE DBG_PAGE."DBGOLD_PAGE_ROWNUM" > 40`).WillReturnRows(sqlmock.NewRows([]string{"ID"}))
	_, _, _, err := r.ReadLOBPage(t.Context(), "T", []string{"ID"}, 40, 20)
	require.NoError(t, err)
}

func TestOracleGaussDBCopyOrderedCursorMatchesReadPage(t *testing.T) {
	r, mock := oraclePageTestReader(t, 19)
	const table = `Ta"ble`
	keys := []string{`Id"Key`, "Group"}
	const query = `SELECT * FROM "Mi""xed"."Ta""ble" ORDER BY "Id""Key", "Group"`
	stamp := time.Date(2024, 2, 29, 14, 5, 6, 123456000, time.UTC)
	data := func() *sqlmock.Rows {
		return sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn(keys[0]).OfType("number", int64(0)),
			sqlmock.NewColumn(keys[1]).OfType("nvarchar2", ""),
			sqlmock.NewColumn("Text").OfType("clob", ""),
			sqlmock.NewColumn("Raw").OfType("RAW", []byte{}),
			sqlmock.NewColumn("Binary").OfType("BLOB", []byte{}),
			sqlmock.NewColumn("Created").OfType("timestamp", stamp)).
			AddRow(1, "中\x00文", []byte("a\x00b"), []byte{0, 255}, []byte{1, 0}, stamp).
			AddRow(2, []byte("A\x00B"), "c\x00d", []byte{}, []byte(nil), nil).
			AddRow(3, "E", nil, nil, nil, nil)
	}
	mock.ExpectQuery(query).WillReturnRows(data()).RowsWillBeClosed()
	var batches [][][]any
	err := r.StreamOracleRows(t.Context(), table, keys, 2, 0, func(cols, types []string, batch [][]any) error {
		require.Equal(t, []string{keys[0], keys[1], "Text", "Raw", "Binary", "Created"}, cols)
		require.Equal(t, []string{"NUMBER", "NVARCHAR2", "CLOB", "RAW", "BLOB", "TIMESTAMP"}, types)
		batches = append(batches, batch)
		return nil
	})
	require.NoError(t, err)
	// Retaining the first batch across the next fetch must also retain binary data.
	require.Equal(t, [][][]any{
		{{int64(1), "中文", "ab", []byte{0, 255}, []byte{1, 0}, stamp},
			{int64(2), "AB", "cd", []byte{}, []byte(nil), nil}},
		{{int64(3), "E", nil, nil, nil, nil}},
	}, batches)
	mock.ExpectQuery(query + " OFFSET 0 ROWS FETCH NEXT 3 ROWS ONLY").WillReturnRows(data()).RowsWillBeClosed()
	_, _, page, err := r.ReadPage(t.Context(), table, keys, 0, 3)
	require.NoError(t, err)
	require.Equal(t, page, append(batches[0], batches[1]...))
	require.Zero(t, r.PoolStats().InUse)
}

func TestOracleGaussDBCopyKeylessByteBudget(t *testing.T) {
	r, mock := oraclePageTestReader(t, 11)
	large := strings.Repeat("字", 300)
	data := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("Body").OfType("NCLOB", "")).
		AddRow("prefix").AddRow(large).AddRow("small").AddRow("tail")
	mock.ExpectQuery(`SELECT * FROM "Mi""xed"."T" ORDER BY ROWID`).WillReturnRows(data).RowsWillBeClosed()
	var batches [][][]any
	err := r.StreamOracleRows(t.Context(), "T", nil, 20000, 512, func(_, _ []string, batch [][]any) error {
		batches = append(batches, batch)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, [][][]any{{{"prefix"}}, {{large}}, {{"small"}, {"tail"}}}, batches)
}

func TestOracleGaussDBCopyNoEmptyBatches(t *testing.T) {
	r, mock := oraclePageTestReader(t, 19)
	for _, count := range []int{0, 4} {
		data := sqlmock.NewRows([]string{"ID"})
		for i := range count {
			data.AddRow(i)
		}
		mock.ExpectQuery(`SELECT * FROM "Mi""xed"."T" ORDER BY ROWID`).WillReturnRows(data).RowsWillBeClosed()
		calls := 0
		err := r.StreamOracleRows(t.Context(), "T", nil, 2, 1024, func(_, _ []string, batch [][]any) error {
			require.Len(t, batch, 2)
			calls++
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, count/2, calls)
	}
}

func TestOracleGaussDBCopyDropsPartialBatchOnReadError(t *testing.T) {
	r, mock := oraclePageTestReader(t, 19)
	interrupted := errors.New("fetch interrupted")
	data := sqlmock.NewRows([]string{"ID"}).AddRow(1).AddRow(2).AddRow(3).AddRow(4).RowError(3, interrupted)
	mock.ExpectQuery(`SELECT * FROM "Mi""xed"."T" ORDER BY ROWID`).WillReturnRows(data).RowsWillBeClosed()
	var batches [][][]any
	err := r.StreamOracleRows(t.Context(), "T", nil, 2, 0, func(_, _ []string, batch [][]any) error {
		batches = append(batches, batch)
		return nil
	})
	require.ErrorIs(t, err, interrupted)
	require.Equal(t, [][][]any{{{int64(1)}, {int64(2)}}}, batches)
	require.Zero(t, r.PoolStats().InUse)
}

func TestOracleGaussDBCopyStopsOnConsumerFailureOrCancellation(t *testing.T) {
	rejected := errors.New("target rejected data")
	for _, tc := range []struct {
		name string
		size int
		want error
	}{
		{"rejected", 1, rejected},
		{"cancel during scan", 1, context.Canceled},
		{"cancel during tail", 3, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, mock := oraclePageTestReader(t, 19)
			data := sqlmock.NewRows([]string{"ID"}).AddRow(1).AddRow(2)
			mock.ExpectQuery(`SELECT * FROM "Mi""xed"."T" ORDER BY ROWID`).WillReturnRows(data).RowsWillBeClosed()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			err := r.StreamOracleRows(ctx, "T", nil, tc.size, 0, func(_, _ []string, _ [][]any) error {
				calls++
				if tc.want == rejected {
					return rejected
				}
				cancel()
				return nil
			})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, 1, calls)
			require.Zero(t, r.PoolStats().InUse)
		})
	}
}

func TestOracleGaussDBCopyRejectsInvalidSettingsAndReturnsQueryError(t *testing.T) {
	r, mock := oraclePageTestReader(t, 19)
	consume := func(_, _ []string, _ [][]any) error {
		t.Fatal("unexpected data")
		return nil
	}
	require.ErrorContains(t, r.StreamOracleRows(t.Context(), "T", nil, 0, 0, consume), "页长")
	require.ErrorContains(t, r.StreamOracleRows(t.Context(), "T", nil, 1, -1, consume), "字节")
	require.ErrorContains(t, r.StreamOracleRows(t.Context(), "T", nil, 1, 0, nil), "回调")
	denied := errors.New("ORA-00942")
	mock.ExpectQuery(`SELECT * FROM "Mi""xed"."T" ORDER BY ROWID`).WillReturnError(denied)
	require.ErrorIs(t, r.StreamOracleRows(t.Context(), "T", nil, 1, 0, consume), denied)
}
