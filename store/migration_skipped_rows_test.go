package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationSkippedRowsCursorAndRollback(t *testing.T) {
	setupTestDB(t)
	ctx := t.Context()
	require.NoError(t, AppendDataMigrationSkippedRows(ctx, nil))
	require.NoError(t, AppendDataMigrationSkippedRows(ctx, []DataMigrationSkippedRow{
		{JobID: "a", RowJSON: `{"row":1}`},
		{JobID: "b", RowJSON: `{"row":2}`},
		{JobID: "a", RowJSON: `{"row":3}`},
	}))
	first, err := ListDataMigrationSkippedRows(ctx, "a", 0, 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, `{"row":1}`, first[0].RowJSON)
	last, err := ListDataMigrationSkippedRows(ctx, "a", first[0].ID, 2)
	require.NoError(t, err)
	require.Len(t, last, 1)
	require.Equal(t, `{"row":3}`, last[0].RowJSON)

	// Fail the last statement of a multi-statement write.
	rows := make([]DataMigrationSkippedRow, 501)
	for i := range rows {
		rows[i] = DataMigrationSkippedRow{JobID: "a", RowJSON: `{"row":4}`}
	}
	rows[len(rows)-1].ID = first[0].ID
	require.Error(t, AppendDataMigrationSkippedRows(ctx, rows))
	rest, err := ListDataMigrationSkippedRows(ctx, "a", last[0].ID, 10)
	require.NoError(t, err)
	require.Empty(t, rest)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, AppendDataMigrationSkippedRows(cancelled, rows[:1]), context.Canceled)
	_, err = ListDataMigrationSkippedRows(cancelled, "a", 0, 1)
	require.ErrorIs(t, err, context.Canceled)
}
