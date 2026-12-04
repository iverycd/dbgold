package xugu

import (
	"database/sql/driver"

	"gitee.com/XuguDB/go-xugu-driver/types"
)

// Stmt is a server-side PREPARE handle (SQLGO-STMT-*).
type Stmt struct {
	conn     *Conn
	name     string
	query    string
	numInput int
	closed   bool
}

func (s *Stmt) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.conn == nil || s.conn.closed() {
		return nil
	}
	_, err := s.conn.sess.ExecSQL("DEALLOCATE "+s.name, nil)
	return badConn(err)
}

func (s *Stmt) NumInput() int { return s.numInput }

func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	if s.closed || s.conn.closed() {
		return nil, errConnClosed
	}
	// Execute prepared handle with positional wire params; names already in PREPARE text.
	params, err := types.BindArgsLoc(s.query, args, s.conn.bindLoc())
	if err != nil {
		return nil, err
	}
	// Clear names on execute path: server matches by prepare slot / position.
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

func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	if s.closed || s.conn.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindArgsLoc(s.query, args, s.conn.bindLoc())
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
