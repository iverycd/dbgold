package handler

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"sync"

	"dbgold/store"

	goora "github.com/sijms/go-ora/v2"
)

// Oracle sends DBMS_SQL.RETURN_RESULT as TTC cursor messages. QueryContext
// exposes those cursors in wire order and executes the original block once.
// A procedure that returns no cursors still completes as a command.
var _ driver.RowsNextResultSet = (*goora.DataSet)(nil)

func isOracleWorksheetProcedure(b queryBatch) bool {
	switch b.StatementType {
	case "begin", "declare", "call":
		return true
	default:
		return false
	}
}

func runOracleWorksheetProcedure(ctx context.Context, target worksheetSQL, text string, out worksheetOutput) error {
	rows, err := target.QueryContext(ctx, text)
	if err != nil {
		return err
	}
	defer rows.Close()
	returnedRows := false
	for {
		names, err := rows.Columns()
		if err != nil {
			return err
		}
		if len(names) > 0 {
			returnedRows = true
			if err = readWorksheetSet(rows, out); err != nil {
				return err
			}
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !returnedRows {
		return out.command(-1)
	}
	return nil
}

// go-ora listens to ctx while submitting a statement, but later TTC FETCH
// and CLOSE round trips happen inside driver.Rows without a context. Retain
// this worksheet's socket so cancelling a blocked fetch also releases it.
type oracleWorksheetTransport struct {
	dialer net.Dialer
	mu     sync.Mutex
	conn   net.Conn
}

func (d *oracleWorksheetTransport) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.conn = conn
	d.mu.Unlock()
	return conn, nil
}

func (d *oracleWorksheetTransport) interrupt() {
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

type cancellableOracleWorksheet struct {
	worksheetBackend
	transport *oracleWorksheetTransport
}

func openOracleWorksheet(ctx context.Context, connection *store.Connection, namespace string) (worksheetBackend, error) {
	transport := &oracleWorksheetTransport{}
	connector := goora.NewConnector(buildDSN(connection)).(*goora.OracleConnector)
	connector.Dialer(transport)
	w := &pinnedWorksheet{product: "oracle", db: sql.OpenDB(connector)}
	w.db.SetMaxOpenConns(1)
	w.db.SetMaxIdleConns(0)
	var err error
	w.conn, err = w.db.Conn(ctx)
	if err == nil {
		err = setQueryNamespace(ctx, w.conn, w.product, namespace)
	}
	if err != nil {
		w.close()
		return nil, err
	}
	return &cancellableOracleWorksheet{worksheetBackend: w, transport: transport}, nil
}

func (w *cancellableOracleWorksheet) execute(ctx context.Context, b queryBatch, out worksheetOutput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { w.transport.interrupt(); close(stopped) })
	err := w.worksheetBackend.execute(ctx, b, out)
	if !stop() {
		<-stopped
		return errors.Join(ctx.Err(), err)
	}
	return err
}
