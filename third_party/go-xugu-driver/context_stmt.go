package xugu

import (
	"context"
	"database/sql/driver"

	"gitee.com/XuguDB/go-xugu-driver/types"
)

// ExecContext implements driver.StmtExecContext.
func (s *Stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.conn.beginCtx(ctx); err != nil {
		return nil, err
	}
	defer s.conn.endCtx()
	if s.closed || s.conn.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindNamedValuesLoc(s.query, args, s.conn.bindLoc())
	if err != nil {
		return nil, err
	}
	for i := range params {
		params[i].Name = ""
	}
	s.conn.applyPresets(params)
	b, err := s.conn.sess.ExecSQL("? "+s.name, params)
	if err != nil {
		return nil, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	if b.HasResultSet() {
		return nil, errHasResultSet
	}
	return newResult(s.conn, b), nil
}

// QueryContext implements driver.StmtQueryContext.
func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.conn.beginCtx(ctx); err != nil {
		return nil, err
	}
	defer s.conn.endCtx()
	if s.closed || s.conn.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindNamedValuesLoc(s.query, args, s.conn.bindLoc())
	if err != nil {
		return nil, err
	}
	for i := range params {
		params[i].Name = ""
	}
	s.conn.applyPresets(params)
	b, err := s.conn.sess.ExecSQL("? "+s.name, params)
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
	return newRows(s.conn, b, rs), nil
}

// CheckNamedValue implements driver.NamedValueChecker on Stmt.
func (s *Stmt) CheckNamedValue(nv *driver.NamedValue) error {
	if s.conn == nil {
		return nil
	}
	return s.conn.CheckNamedValue(nv)
}

var (
	_ driver.Stmt              = (*Stmt)(nil)
	_ driver.StmtExecContext   = (*Stmt)(nil)
	_ driver.StmtQueryContext  = (*Stmt)(nil)
	_ driver.NamedValueChecker = (*Stmt)(nil)
)
