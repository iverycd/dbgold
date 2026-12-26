package handler

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"dbgold/datamigrate/failure"
	"dbgold/internal/jdbcbridge"
	"dbgold/store"
	xugudriver "gitee.com/XuguDB/go-xugu-driver"
	dm "gitee.com/chunanyong/dm"
)

type worksheetOutput interface {
	columns([]string, []string) error
	row([]any) error
	command(int64) error
}

type worksheetBackend interface {
	execute(context.Context, queryBatch, worksheetOutput) error
	transaction() string
	close()
}

type pinnedWorksheet struct {
	product     string
	db          *sql.DB
	conn        *sql.Conn
	tx          *sql.Tx
	releaseTx   context.CancelFunc
	oscar       *jdbcbridge.Worksheet
	inTx        bool
	txUncertain bool
	tds         *tdsTransactions
}

func openWorksheet(ctx context.Context, conn *store.Connection, namespace string) (worksheetBackend, error) {
	if conn.DBType == "oracle" {
		return openOracleWorksheet(ctx, conn, namespace)
	}
	w := &pinnedWorksheet{product: conn.DBType}
	var err error
	if conn.DBType == "oscar" {
		w.oscar, err = jdbcbridge.Default().OpenWorksheet(ctx, jdbcbridge.SessionOptions{URL: buildDSN(conn), Username: conn.Username, Password: conn.Password, Schema: namespace})
	} else {
		if w.product == "sqlserver" {
			w.tds = new(tdsTransactions)
			w.db, err = w.tds.open(buildDSN(conn))
		} else {
			w.db, err = openQueryDB(conn)
		}
		if err == nil {
			w.db.SetMaxOpenConns(1)
			w.db.SetMaxIdleConns(0)
			w.conn, err = w.db.Conn(ctx)
		}
		if err == nil {
			err = setWorksheetNamespace(ctx, w.conn, conn.DBType, namespace)
		}
	}
	if err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *pinnedWorksheet) transaction() string {
	if w.txUncertain {
		return "unknown"
	}
	if w.inTx || w.tds != nil && w.tds.active.Load() {
		return "active"
	}
	return "idle"
}

func (w *pinnedWorksheet) close() {
	if w.oscar != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = w.oscar.Close(ctx)
	}
	if w.tx != nil {
		timer := time.AfterFunc(5*time.Second, w.releaseTx)
		defer timer.Stop()
		_ = w.tx.Rollback()
	}
	if w.releaseTx != nil {
		w.releaseTx()
	}
	if w.conn != nil {
		_ = w.conn.Close()
	}
	if w.db != nil {
		_ = w.db.Close()
	}
}

// Use driver transaction primitives for plain controls, particularly Oracle and
// JDBC where autocommit lives in the driver. Options and native batches retain
// their database semantics and run once on the same physical connection.
func plainTxn(words []string) string {
	if len(words) > 3 {
		return ""
	}
	switch strings.Join(words, " ") {
	case "BEGIN", "BEGIN WORK", "BEGIN TRAN", "BEGIN TRANSACTION", "START TRANSACTION":
		return "begin"
	case "COMMIT", "COMMIT TRAN", "COMMIT TRANSACTION", "COMMIT WORK":
		return "commit"
	case "ROLLBACK", "ROLLBACK WORK", "ROLLBACK TRAN", "ROLLBACK TRANSACTION":
		return "rollback"
	}
	return ""
}

func (w *pinnedWorksheet) control(ctx context.Context, kind string) (bool, error) {
	if kind == "" {
		return false, nil
	}
	if w.oscar == nil && w.product != "oracle" && w.product != "dameng" {
		return false, nil
	}
	if w.product == "dameng" {
		if kind != "begin" && !w.inTx {
			return false, nil
		}
		if kind == "begin" && w.inTx {
			return true, fmt.Errorf("当前会话已有活动事务")
		}
		err := w.conn.Raw(func(c any) error {
			dc := c.(*dm.DmConnection)
			if kind == "begin" {
				_, err := dc.BeginTx(ctx, driver.TxOptions{})
				return err
			}
			return dc.FinishWorksheetTransaction(ctx, kind == "commit")
		})
		if err == nil {
			w.inTx = kind == "begin"
			w.txUncertain = false
		}
		return true, err
	}
	switch kind {
	case "begin":
		if w.inTx {
			return true, fmt.Errorf("当前会话已有活动事务")
		}
		var err error
		if w.oscar != nil {
			err = w.oscar.Begin(ctx)
		} else {
			// The transaction outlives this execution. Cancel a blocked begin,
			// then detach its transaction context once the driver accepts it.
			txCtx, release := context.WithCancel(context.Background())
			stop := context.AfterFunc(ctx, release)
			w.tx, err = w.conn.BeginTx(txCtx, nil)
			if !stop() && err == nil {
				err = ctx.Err()
			}
			if err != nil {
				release()
				w.tx = nil
			} else {
				w.releaseTx = release
			}
		}
		w.inTx = err == nil
		return true, err
	case "commit", "rollback":
		if !w.inTx {
			return false, nil
		}
		var err error
		switch {
		case w.oscar != nil:
			if kind == "commit" {
				err = w.oscar.Commit(ctx)
			} else {
				err = w.oscar.Rollback(ctx)
			}
		case w.tx != nil:
			stop := context.AfterFunc(ctx, w.releaseTx)
			defer stop()
			if kind == "commit" {
				err = w.tx.Commit()
			} else {
				err = w.tx.Rollback()
			}
			w.tx = nil
			w.releaseTx()
			w.releaseTx = nil
		default:
			return false, nil
		}
		w.inTx = false
		return true, err
	}
	return false, nil
}

type worksheetSQL interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (w *pinnedWorksheet) execute(ctx context.Context, b queryBatch, out worksheetOutput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.product == "dameng" {
		var stop func()
		err := w.conn.Raw(func(raw any) error {
			var err error
			stop, err = raw.(*dm.DmConnection).WatchWorksheet(ctx)
			return err
		})
		if err != nil {
			return err
		}
		defer stop()
	}
	// Oracle-style transaction options and SAVEPOINT must enter the driver's
	// manual commit mode before subsequent SQL is issued on this connection.
	implicitBegin := !w.inTx && (w.product == "oracle" || w.product == "dameng") &&
		(len(b.words) > 1 && b.words[0] == "SET" && b.words[1] == "TRANSACTION" || len(b.words) > 0 && b.words[0] == "SAVEPOINT")
	if implicitBegin {
		if _, err := w.control(ctx, "begin"); err != nil {
			return err
		}
	}
	control := plainTxn(b.words)
	if handled, err := w.control(ctx, control); handled {
		if err != nil {
			return err
		}
		return out.command(0)
	}
	if control == "begin" {
		switch w.product {
		case "xugu":
			b.text = "Begin;"
		case "sqlserver":
			b.text = "BEGIN TRANSACTION"
			b.ReturnsRows = false
		}
	}
	var err error
	if w.oscar != nil {
		err = w.oscar.Execute(ctx, b.text, nil, out.columns, out.row, out.command)
	} else if w.product == "xugu" {
		err = w.conn.Raw(func(raw any) error {
			conn, ok := raw.(*xugudriver.Conn)
			if !ok {
				return fmt.Errorf("无效的虚谷连接")
			}
			return conn.ExecuteWorksheet(ctx, b.text, nil, out.columns, out.row, out.command)
		})
	} else {
		var target worksheetSQL = w.conn
		if w.tx != nil {
			target = w.tx
		}
		switch {
		case w.product == "oracle" && isOracleWorksheetProcedure(b):
			err = runOracleWorksheetProcedure(ctx, target, b.text, out)
		case w.product == "sqlserver":
			err = runTSQLBatch(ctx, target, b.text, out)
		case b.ReturnsRows:
			err = runWorksheetRows(ctx, target, b.text, out)
		default:
			var res sql.Result
			res, err = target.ExecContext(ctx, b.text)
			if err == nil {
				n, e := res.RowsAffected()
				if e != nil {
					n = -1
				}
				err = out.command(n)
			}
		}
	}
	if implicitBegin && err != nil && ctx.Err() == nil && !lostWorksheet(err) {
		_, rollbackErr := w.control(ctx, "rollback")
		if rollbackErr != nil {
			err = errors.Join(err, rollbackErr)
		}
	}
	w.updateTransaction(ctx, b, err)
	return err
}

func (w *pinnedWorksheet) updateTransaction(ctx context.Context, b queryBatch, execErr error) {
	if len(b.words) == 0 || ctx.Err() != nil || lostWorksheet(execErr) {
		return
	}
	if w.tds != nil {
		return
	}
	if execErr != nil {
		return
	}
	if w.product == "oracle" || w.product == "dameng" || w.oscar != nil {
		return
	}
	word := b.words[0]
	switch word {
	case "BEGIN", "START":
		w.inTx = true
		w.txUncertain = false
	case "END", "COMMIT", "ABORT", "ROLLBACK":
		for _, token := range b.words {
			if token == "TO" {
				return
			}
		}
		w.inTx = len(b.words) >= 2 && b.words[len(b.words)-2] == "AND" && b.words[len(b.words)-1] == "CHAIN"
		w.txUncertain = false
	}
	if w.product != "mysql" {
		return
	}
	switch word {
	case "CREATE", "DROP":
		if len(b.words) > 1 && b.words[1] == "TEMPORARY" {
			return
		}
		fallthrough
	case "ALTER", "TRUNCATE", "RENAME", "GRANT", "REVOKE", "LOCK", "UNLOCK":
		w.inTx = false
		w.txUncertain = false
	case "SET", "CALL", "EXECUTE":
		// Procedures and session autocommit settings can end or open a
		// transaction without a visible control keyword.
		w.txUncertain = true
	}
}

func readWorksheetSet(rows *sql.Rows, out worksheetOutput) error {
	types, err := rows.ColumnTypes()
	if err != nil {
		return err
	}
	if len(types) == 0 {
		return nil
	}
	names, dbTypes := make([]string, len(types)), make([]string, len(types))
	values, pointers := make([]any, len(types)), make([]any, len(types))
	for i, col := range types {
		names[i] = col.Name()
		dbTypes[i] = col.DatabaseTypeName()
		pointers[i] = &values[i]
	}
	if err = out.columns(names, dbTypes); err != nil {
		return err
	}
	for rows.Next() {
		if err = rows.Scan(pointers...); err != nil {
			return resultOutputError(err)
		}
		if err = out.row(values); err != nil {
			return err
		}
	}
	return rows.Err()
}
func runWorksheetRows(ctx context.Context, target worksheetSQL, text string, out worksheetOutput) error {
	rows, err := target.QueryContext(ctx, text)
	if err != nil {
		return err
	}
	defer rows.Close()
	for {
		if err = readWorksheetSet(rows, out); err != nil {
			return err
		}
		if !rows.NextResultSet() {
			return rows.Err()
		}
	}
}

func lostWorksheet(err error) bool {
	return jdbcbridge.WorksheetLost(err) || xugudriver.WorksheetLost(err) || failure.IsTaskError(err)
}
