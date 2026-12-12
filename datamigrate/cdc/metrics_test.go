package cdc

import (
	"errors"
	"testing"

	"dbgold/datamigrate"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/stretchr/testify/require"
)

func TestMetricsCDCCheckpointGatesWritesAndCounters(t *testing.T) {
	var snapshot datamigrate.MetricSnapshot
	datamigrate.SetMetricsSink(func(s datamigrate.MetricSnapshot, final bool) { snapshot = s })
	t.Cleanup(func() { datamigrate.SetMetricsSink(nil) })
	ctx, finish := datamigrate.TrackMetrics(t.Context(), t.Name(), 8, "incremental")
	defer finish()
	metrics := datamigrate.MetricsFromContext(ctx)
	applied := Position{File: "mysql-bin.000001", Pos: 80}
	next := Position{File: applied.File, Pos: 150}
	changes := []Change{{Action: "insert", Table: &TableInfo{Name: "orders"}, After: []any{"order"}}}
	state := &transactionState{Position: next, Changes: changes}
	// The target can reject the checkpoint after all DML succeeded.
	failed := errors.New("checkpoint rolled back")
	_, advanced, err := state.applyPending(applied, metrics, func() (Stats, error) {
		return Stats{Inserts: 1}, failed
	})
	require.ErrorIs(t, err, failed)
	require.False(t, advanced)
	datamigrate.SampleMetrics()
	require.Zero(t, snapshot.Rows)
	require.Zero(t, snapshot.Bytes)
	// Commit the retry, then receive the same transaction after a reconnect.
	calls := 0
	apply := func() (Stats, error) {
		calls++
		return Stats{Inserts: 1}, nil
	}
	_, advanced, err = state.applyPending(applied, metrics, apply)
	require.NoError(t, err)
	require.True(t, advanced)
	require.Empty(t, state.Changes)
	state.Changes = changes
	_, advanced, err = state.applyPending(next, metrics, apply)
	require.NoError(t, err)
	require.False(t, advanced)
	require.Empty(t, state.Changes)
	require.Equal(t, 1, calls)
	// A source ROLLBACK can advance the checkpoint without any row effects.
	state.Changes = changes
	event, err := state.Consume(&replication.BinlogEvent{
		Header: &replication.EventHeader{LogPos: 230, EventType: replication.QUERY_EVENT},
		Event:  &replication.QueryEvent{Query: []byte("ROLLBACK")},
	})
	require.NoError(t, err)
	require.True(t, event.Commit)
	_, advanced, err = state.applyPending(next, metrics, func() (Stats, error) {
		require.Empty(t, state.Changes)
		return Stats{}, nil
	})
	require.NoError(t, err)
	require.True(t, advanced)
	finish()
	require.EqualValues(t, 1, snapshot.Rows)
	require.EqualValues(t, 5, snapshot.Bytes)
}

func TestMetricsCDCCommittedChangeImages(t *testing.T) {
	var snapshot datamigrate.MetricSnapshot
	datamigrate.SetMetricsSink(func(s datamigrate.MetricSnapshot, final bool) { snapshot = s })
	t.Cleanup(func() { datamigrate.SetMetricsSink(nil) })
	ctx, finish := datamigrate.TrackMetrics(t.Context(), t.Name(), 8, "incremental")
	defer finish()
	r := datamigrate.MetricsFromContext(ctx)
	table := &TableInfo{Name: "orders"}
	changes := []Change{
		{Action: "insert", Table: table, After: []any{int64(77)}},
		{Action: "update", Table: table, Before: []any{"a long prior value"}, After: []any{"中"}},
		{Action: "delete", Table: table, Before: []any{[]byte{1, 2}}},
	}
	recordCommittedChanges(r, changes, Stats{Inserts: 1, Updates: 1, Deletes: 1})
	recordCommittedChanges(r, changes, Stats{})
	recordCommittedChanges(r, nil, Stats{Position: Position{File: "binlog.000001", Pos: 204}})
	finish()
	require.Equal(t, "orders", snapshot.CurrentTable)
	require.EqualValues(t, 3, snapshot.Rows)
	require.EqualValues(t, 8+3+2, snapshot.Bytes)
}
