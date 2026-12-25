package target

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Only this test's dedicated MySQL network uses this wrapper. Discard the
// second INSERT response after the real server has acknowledged the commit.
// Neither the cluster nor another connection needs to be stopped or changed.
type gbase8aLostResponse struct {
	net.Conn
	inserts    *atomic.Int32
	discard    bool
	onResponse context.CancelFunc
}

func (c *gbase8aLostResponse) Write(b []byte) (int, error) {
	// Classic protocol packet header followed by COM_QUERY.
	if len(b) >= 5 && b[4] == 3 && bytes.HasPrefix(b[5:], []byte("INSERT INTO ")) {
		c.discard = c.inserts.Add(1) == 2
	}
	return c.Conn.Write(b)
}

func (c *gbase8aLostResponse) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.discard && n > 0 {
		if c.onResponse != nil {
			// Trigger cancellation inside ExecContext, leaving the driver to
			// close its own socket. Bound the wait even on a broken driver.
			_ = c.Conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			c.onResponse()
			return c.Conn.Read(b)
		}
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestGBase8aConnectionIntegration(t *testing.T) {
	t.Run("disconnect", func(t *testing.T) { testGBase8aLostResponse(t, false) })
	t.Run("cancel", func(t *testing.T) { testGBase8aLostResponse(t, true) })
}

func testGBase8aLostResponse(t *testing.T, cancelInFlight bool) {
	control, table := gbase8aTestWriter(t)
	ctx := t.Context()
	cfg, err := mysql.ParseDSN(os.Getenv("DBGOLD_GBASE8A_TEST_DSN"))
	require.NoError(t, err)
	if cfg.TLS != nil {
		t.Skip("lost response injection requires an unencrypted test connection")
	}
	writeCtx, stopWrite := context.WithCancel(ctx)
	defer stopWrite()
	var onResponse context.CancelFunc
	if cancelInFlight {
		onResponse = stopWrite
	}
	var inserts atomic.Int32
	network := cfg.Net
	cfg.Net = "fault" + table
	mysql.RegisterDialContext(cfg.Net, func(ctx context.Context, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &gbase8aLostResponse{Conn: conn, inserts: &inserts, onResponse: onResponse}, nil
	})
	defer mysql.DeregisterDialContext(cfg.Net)
	w, err := NewGBase8a(ctx, cfg.FormatDSN(), "", ConnPoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer w.Close()
	info := &source.TableDDLInfo{TableName: table, Columns: []source.ColumnInfo{{Name: "id", DataType: "int"}}}
	p, err := w.PlanTable(ctx, info, GBase8aDistribution{}, false, false)
	require.NoError(t, err)
	gbase8aTestCreate(t, control, table, p)
	cols, types := []string{"id"}, []string{"int"}
	rows := make([][]any, mysqlInsertMaxRows+1)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	n, err := w.CopyGBase8aBatch(stopped, table, cols, types, rows)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, n)
	require.Zero(t, inserts.Load())

	n, err = w.CopyGBase8aBatch(writeCtx, table, cols, types, rows)
	if cancelInFlight {
		require.ErrorIs(t, err, context.Canceled)
	}
	require.ErrorContains(t, err, "提交状态待核实")
	require.ErrorContains(t, err, "未重试")
	require.EqualValues(t, mysqlInsertMaxRows, n)
	require.EqualValues(t, 2, inserts.Load())
	actual, err := control.CountRows(ctx, table)
	require.NoError(t, err)
	require.EqualValues(t, len(rows), actual)
}
