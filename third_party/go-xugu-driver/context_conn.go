package xugu

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/types"
)

// PrepareContext implements driver.ConnPrepareContext.
func (c *Conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.beginCtx(ctx); err != nil {
		return nil, err
	}
	defer c.endCtx()
	return c.Prepare(query)
}

// ExecContext implements driver.ExecerContext.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.beginCtx(ctx); err != nil {
		return nil, err
	}
	defer c.endCtx()
	if c.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindNamedValuesLoc(query, args, c.bindLoc())
	if err != nil {
		return nil, err
	}
	c.applyPresets(params)
	b, err := c.sess.ExecSQL(query, params)
	if err != nil {
		return nil, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	if b.HasResultSet() {
		return nil, errHasResultSet
	}
	return newResult(c, b), nil
}

// QueryContext implements driver.QueryerContext.
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.beginCtx(ctx); err != nil {
		return nil, err
	}
	defer c.endCtx()
	if c.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindNamedValuesLoc(query, args, c.bindLoc())
	if err != nil {
		return nil, err
	}
	c.applyPresets(params)
	b, err := c.sess.ExecSQL(query, params)
	if err != nil {
		return nil, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	rs := firstRealResult(b)
	if rs == nil {
		return nil, errNoResultSet
	}
	return newRows(c, b, rs), nil
}

// BeginTx implements driver.ConnBeginTx.
func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.beginCtx(ctx); err != nil {
		return nil, err
	}
	defer c.endCtx()
	if c.closed() {
		return nil, errConnClosed
	}
	if c.inTx {
		return nil, errInTx
	}
	if opts.ReadOnly {
		b, err := c.sess.ExecSQL("SET TRANSACTION READ ONLY", nil)
		if err != nil {
			return nil, badConn(err)
		}
		if err := b.ServerError(); err != nil {
			// Do not silently open a writable transaction (SQLGO-CON-03 / XG-AC-CONN-05).
			return nil, wrapServer(err)
		}
	}
	if lvl := isolationLevelSQL(opts.Isolation); lvl != "" {
		b, err := c.sess.ExecSQL("SET TRANSACTION ISOLATION LEVEL "+lvl, nil)
		if err != nil {
			return nil, badConn(err)
		}
		if err := b.ServerError(); err != nil {
			return nil, wrapServer(err)
		}
	}
	return c.Begin()
}

// CheckNamedValue implements driver.NamedValueChecker.
func (c *Conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv == nil {
		return nil
	}
	switch nv.Value.(type) {
	case nil, int64, float64, bool, []byte, string, time.Time:
		return nil
	case int, int8, int16, int32, uint, uint8, uint16, uint32, uint64, float32:
		return nil
	default:
		// Let database/sql try default conversion.
		return driver.ErrSkip
	}
}

// ResetSession implements driver.SessionResetter (pool reuse).
func (c *Conn) ResetSession(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed() {
		return driver.ErrBadConn
	}
	if c.inTx {
		b, err := c.sess.ExecSQL("Rollback;", nil)
		c.inTx = false
		if err != nil {
			return driver.ErrBadConn
		}
		if b != nil && b.ServerError() != nil {
			return driver.ErrBadConn
		}
	}
	return nil
}

// IsValid implements driver.Validator.
func (c *Conn) IsValid() bool {
	return !c.closed()
}

func (c *Conn) beginCtx(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed() {
		return driver.ErrBadConn
	}
	if dl, ok := ctx.Deadline(); ok {
		if err := c.sess.SetDeadline(dl); err != nil {
			return badConn(err)
		}
	}
	return nil
}

func (c *Conn) endCtx() {
	if c != nil && c.sess != nil {
		c.sess.ClearDeadline()
	}
}

func isolationLevelSQL(level driver.IsolationLevel) string {
	switch sql.IsolationLevel(level) {
	case sql.LevelDefault:
		return ""
	case sql.LevelReadUncommitted:
		return "READ UNCOMMITTED"
	case sql.LevelReadCommitted:
		return "READ COMMITTED"
	case sql.LevelRepeatableRead:
		return "REPEATABLE READ"
	case sql.LevelSerializable:
		return "SERIALIZABLE"
	default:
		return ""
	}
}

// compile-time interface checks
var (
	_ driver.Conn               = (*Conn)(nil)
	_ driver.ConnPrepareContext = (*Conn)(nil)
	_ driver.ExecerContext      = (*Conn)(nil)
	_ driver.QueryerContext     = (*Conn)(nil)
	_ driver.ConnBeginTx        = (*Conn)(nil)
	_ driver.Pinger             = (*Conn)(nil)
	_ driver.SessionResetter    = (*Conn)(nil)
	_ driver.Validator          = (*Conn)(nil)
	_ driver.NamedValueChecker  = (*Conn)(nil)
)
