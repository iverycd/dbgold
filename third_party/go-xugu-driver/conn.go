package xugu

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync/atomic"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/session"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

var prepareSeq atomic.Uint64

// Conn implements driver.Conn plus modern optional interfaces
// (Context / BeginTx / NamedValue / SessionResetter / Validator / Pinger).
type Conn struct {
	sess       *session.Session
	opt        *session.Options
	inTx       bool
	typePreset map[int]int // 0-based XG_C_* (XG-CUR-08)
	lenPreset  map[int]int // 0-based max length (XG-CUR-09)
}

func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	name := fmt.Sprintf("xg%d", prepareSeq.Add(1))
	sql := "PREPARE " + name + " AS " + query
	b, err := c.sess.ExecSQL(sql, nil)
	if err != nil {
		return nil, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	n := types.NumInputForSQL(query)
	return &Stmt{conn: c, name: name, query: query, numInput: n}, nil
}

func (c *Conn) Close() error {
	if c.sess == nil {
		return nil
	}
	err := c.sess.Close()
	c.sess = nil
	return err
}

func (c *Conn) Begin() (driver.Tx, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if c.inTx {
		return nil, errInTx
	}
	b, err := c.sess.ExecSQL("Begin;", nil)
	if err != nil {
		return nil, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	c.inTx = true
	return &Tx{conn: c}, nil
}

func (c *Conn) bindLoc() *time.Location {
	if c == nil || c.sess == nil {
		return nil
	}
	return c.sess.Location()
}

func (c *Conn) Exec(query string, args []driver.Value) (driver.Result, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindArgsLoc(query, args, c.bindLoc())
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

func (c *Conn) Query(query string, args []driver.Value) (driver.Rows, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	params, err := types.BindArgsLoc(query, args, c.bindLoc())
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

// SetParamTypes presets XG_C_* bind types by 0-based index (XG-CUR-08).
func (c *Conn) SetParamTypes(codes []int) error {
	if c.closed() {
		return errConnClosed
	}
	c.typePreset = make(map[int]int, len(codes))
	for i, code := range codes {
		if code < 0 {
			return fmt.Errorf("xugu: invalid type code %d at %d", code, i)
		}
		c.typePreset[i] = code
	}
	return nil
}

// SetParamLengths presets max bind lengths by 0-based index (XG-CUR-09).
func (c *Conn) SetParamLengths(lens []int) error {
	if c.closed() {
		return errConnClosed
	}
	c.lenPreset = make(map[int]int, len(lens))
	for i, n := range lens {
		if n < 0 {
			return fmt.Errorf("xugu: invalid length %d at %d", n, i)
		}
		c.lenPreset[i] = n
	}
	return nil
}

// ClearParamTypes clears type presets (XG-CUR-10).
func (c *Conn) ClearParamTypes() { c.typePreset = nil }

// ClearParamLengths clears length presets (XG-CUR-10).
func (c *Conn) ClearParamLengths() { c.lenPreset = nil }

func (c *Conn) applyPresets(params []protocol.WireParam) {
	if c == nil || len(params) == 0 {
		return
	}
	for i := range params {
		if t, ok := c.typePreset[i]; ok {
			wire := types.MapXGCToWire(t)
			params[i].DBType = wire
			params[i].Data = coerceDataForWireType(wire, params[i].Data)
		}
		if n, ok := c.lenPreset[i]; ok && n > 0 && len(params[i].Data) > n {
			params[i].Data = params[i].Data[:n]
		}
	}
}

// coerceDataForWireType trims/pads fixed-width payloads after a type preset override.
func coerceDataForWireType(dbt int16, data []byte) []byte {
	if data == nil {
		return nil
	}
	switch dbt {
	case types.TypeI1:
		if len(data) >= 1 {
			return data[len(data)-1:]
		}
	case types.TypeI2:
		if len(data) >= 2 {
			return data[len(data)-2:]
		}
	case types.TypeI4:
		if len(data) >= 4 {
			return data[len(data)-4:]
		}
	case types.TypeI8:
		if len(data) >= 8 {
			return data[len(data)-8:]
		}
		if len(data) < 8 {
			out := make([]byte, 8)
			copy(out[8-len(data):], data)
			return out
		}
	}
	return data
}

// FetchCursor runs FETCH n FROM <name> and returns rows (XG-TYPE-02).
func (c *Conn) FetchCursor(name string, fetchSize int) (driver.Rows, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if err := validateIdent(name); err != nil {
		return nil, err
	}
	if fetchSize <= 0 {
		fetchSize = 20000
	}
	sql := fmt.Sprintf("FETCH %d FROM %s", fetchSize, name)
	b, err := c.sess.ExecSQL(sql, nil)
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

func (c *Conn) Ping(ctx context.Context) error {
	if err := c.beginCtx(ctx); err != nil {
		return err
	}
	defer c.endCtx()
	b, err := c.sess.ExecSQL("select 1 from dual", nil)
	if err != nil {
		return driver.ErrBadConn
	}
	if err := b.ServerError(); err != nil {
		return wrapServer(err)
	}
	return nil
}

func (c *Conn) closed() bool {
	return c == nil || c.sess == nil || c.sess.Invalid()
}

func firstRealResult(b *protocol.Bundle) *protocol.ResultSet {
	if b == nil {
		return nil
	}
	for i := range b.ResultSets {
		if !b.ResultSets[i].DMLPlaceholder {
			return &b.ResultSets[i]
		}
	}
	return nil
}
