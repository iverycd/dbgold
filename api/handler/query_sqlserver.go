package handler

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/golang-sql/sqlexp"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
)

// Observe transaction descriptors decoded from TDS ENVCHANGE tokens on this
// connection. A status SELECT between user batches would overwrite @@ROWCOUNT.
type tdsTransactions struct{ active atomic.Bool }

func (t *tdsTransactions) open(dsn string) (*sql.DB, error) {
	d := new(mssql.Driver)
	d.SetContextLogger(t)
	c, err := d.OpenConnector(fmt.Sprintf("%s;%s=%d", dsn, msdsn.LogParam, msdsn.LogTransaction))
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(c), nil
}

func (t *tdsTransactions) Log(_ context.Context, category msdsn.Log, event string) {
	if category != msdsn.LogTransaction {
		return
	}
	switch {
	case strings.HasPrefix(event, "BEGIN TRANSACTION "):
		t.active.Store(true)
	case strings.HasPrefix(event, "COMMIT TRANSACTION "), strings.HasPrefix(event, "ROLLBACK TRANSACTION "):
		t.active.Store(false)
	}
}

func runTSQLBatch(ctx context.Context, target worksheetSQL, text string, out worksheetOutput) error {
	// The TDS driver provides updates and result sets in wire order.
	ctx, cancel := context.WithCancel(ctx)
	messages := new(sqlexp.ReturnMessage)
	rows, err := target.QueryContext(ctx, text, messages)
	if err != nil {
		cancel()
		return err
	}
	defer rows.Close()
	defer cancel()
	for {
		message := messages.Message(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		switch m := message.(type) {
		case sqlexp.MsgNext:
			if err = readWorksheetSet(rows, out); err != nil {
				return err
			}
		case sqlexp.MsgRowsAffected:
			if err = out.command(m.Count); err != nil {
				return err
			}
		case sqlexp.MsgNextResultSet:
			if !rows.NextResultSet() {
				return rows.Err()
			}
		case sqlexp.MsgError:
			return m.Error
		}
	}
}
