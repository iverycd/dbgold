package cdc

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestApplyBarrierWhileSamplingCutover(t *testing.T) {
	r := JobRegistry{jobs: map[string]*control{}}
	_, err := r.Register("job")
	require.NoError(t, err)
	release := r.LockApply("job")
	var wg sync.WaitGroup
	done := make(chan bool, 1)
	wg.Go(func() {
		defer r.LockApply("job")()
		p, ok := r.CutoverBoundary("job")
		done <- ok && p.Pos == 99
	})
	select {
	case <-done:
		t.Fatal("commit passed a pending sample")
	case <-time.After(10 * time.Millisecond):
	}
	require.True(t, r.RequestCutover("job", Position{File: "bin.1", Pos: 99}))
	release()
	wg.Wait()
	require.True(t, <-done)
	require.False(t, r.Cancel("job", "pause"))
	r.Remove("job")
}
func TestTransactionLimitAndReconnection(t *testing.T) {
	t.Setenv("DBGOLD_CDC_MAX_TRANSACTION_BYTES", "1024")
	limit, err := transactionLimit(Config{})
	require.NoError(t, err)
	change := Change{Before: []any{make([]byte, 600)}, After: []any{make([]byte, 600)}}
	require.Greater(t, bufferedChangeBytes([]Change{change}), limit)
	t.Setenv("DBGOLD_CDC_MAX_TRANSACTION_BYTES", "NaN")
	_, err = transactionLimit(Config{})
	require.Error(t, err)
	for _, err := range []error{io.ErrUnexpectedEOF, driver.ErrBadConn} {
		require.True(t, transientConnection(err))
	}
	for _, err := range []error{errors.New("DDL"), context.Canceled, ErrRowConflict} {
		require.False(t, transientConnection(err))
	}
}
func TestSourceScopeBindsNames(t *testing.T) {
	scope, args := sourceTableScope("sales", []string{"A", "orders' OR 1=1 --"})
	require.Equal(t, " AND c.TABLE_NAME IN (?,?)", scopedTableClause("c.", scope))
	require.Equal(t, []any{"sales", "A", "orders' OR 1=1 --"}, args)
}

func TestBoundaryWakesIdleReplicationWithoutCancelingApply(t *testing.T) {
	r := JobRegistry{jobs: map[string]*control{}}
	ctx, err := r.Register("idle")
	require.NoError(t, err)
	wait, cancel := r.eventWait(ctx, "idle")
	defer cancel()
	require.True(t, r.RequestCutover("idle", Position{File: "log.1", Pos: 42}))
	require.ErrorIs(t, wait.Err(), context.Canceled)
	require.NoError(t, ctx.Err())
	require.True(t, r.ClearCutover("idle"))
	_, cuttingOver, refresh := r.publication("idle")
	require.False(t, cuttingOver)
	require.True(t, refresh)
	_, _, refresh = r.publication("idle")
	require.False(t, refresh)
	next, cleanup := r.eventWait(ctx, "idle")
	defer cleanup()
	require.NoError(t, next.Err())
	r.Remove("idle")
	require.ErrorIs(t, next.Err(), context.Canceled)
}

func TestCannotInferProgressFromUnrelatedCoordinates(t *testing.T) {
	applied := Position{File: "mysql-bin.000009", Pos: 88}
	for _, requested := range []Position{
		{GTID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-2"},
		{File: "other.000008", Pos: 4},
		{File: "aaa", Pos: 4},
		{Pos: 4},
	} {
		require.False(t, PositionReached(applied, requested))
	}
}

func TestBoundSourceNameDiscovery(t *testing.T) {
	db, mock := newSequenceMock(t)
	const base = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_TYPE='BASE TABLE'"
	const order = " ORDER BY TABLE_NAME"
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"TABLE_NAME"}) }
	mock.ExpectQuery(base+" AND TABLE_NAME IN (?,?)"+order).WithArgs("sales", "Orders", "a'b").WillReturnRows(
		rows().AddRow("a'b").AddRow("orders").AddRow("Orders"))
	got, err := discoverSourceTables(t.Context(), db, "sales", "include", " Orders, a'b , Orders")
	require.NoError(t, err)
	require.Equal(t, []string{"a'b", "Orders"}, got)
	for _, filter := range []string{"ord*", "order?", "[oO]rders", `order\s`} {
		mock.ExpectQuery(base + order).WithArgs("sales").WillReturnRows(rows().AddRow("orders").AddRow("items"))
		got, err := discoverSourceTables(t.Context(), db, "sales", "include", filter)
		require.NoError(t, err)
		require.Equal(t, []string{"orders"}, got)
	}
	mock.ExpectQuery(base + order).WithArgs("sales").WillReturnRows(rows().AddRow("orders").AddRow("items"))
	got, err = discoverSourceTables(t.Context(), db, "sales", "exclude", "orders")
	require.NoError(t, err)
	require.Equal(t, []string{"items"}, got)
	mock.ExpectQuery(base+" AND TABLE_NAME IN (?)"+order).WithArgs("sales", "missing").WillReturnRows(rows())
	_, err = LoadTables(t.Context(), db, "sales", "include", "missing")
	require.ErrorContains(t, err, "没有匹配")
	_, err = LoadTables(t.Context(), db, "sales", "include", " , ")
	require.ErrorContains(t, err, "没有匹配")

	names := make([]string, sourceMetadataBatchSize+1)
	for i := range names {
		names[i] = fmt.Sprintf("t%d", i)
	}
	scope, _ := sourceTableScope("sales", names[:sourceMetadataBatchSize])
	mock.ExpectQuery(base + scopedTableClause("", scope) + order).WillReturnRows(rows().AddRow("t0"))
	mock.ExpectQuery(base+" AND TABLE_NAME IN (?)"+order).WithArgs("sales", names[sourceMetadataBatchSize]).WillReturnRows(rows().AddRow("t0").AddRow(names[sourceMetadataBatchSize]))
	got, err = discoverSourceTables(t.Context(), db, "sales", "include", strings.Join(names, ","))
	require.NoError(t, err)
	require.Equal(t, []string{"t0", names[sourceMetadataBatchSize]}, got)
}
