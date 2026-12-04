package xugu

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"strconv"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

type execResult struct {
	conn     *Conn
	ver      int
	affected int64
	insertID int64
	hasID    bool
}

func newResult(c *Conn, b *protocol.Bundle) *execResult {
	r := &execResult{conn: c, affected: b.RowsAffected()}
	if c != nil && c.sess != nil {
		r.ver = c.sess.VersionNum()
	}
	if id, ok := b.LastInsertID(); ok {
		r.insertID = id
		r.hasID = true
	}
	return r
}

func (r *execResult) LastInsertId() (int64, error) {
	if r == nil {
		return 0, fmt.Errorf("xugu: LastInsertId not available")
	}
	if r.hasID {
		return r.insertID, nil
	}
	// Protocol >= 302: identity is carried on I; no identity → not available.
	if r.ver >= 302 {
		return 0, fmt.Errorf("xugu: LastInsertId not available")
	}
	// Protocol < 302 (e.g. 301): I has no identity; fall back like go-xugu-driver v1.0.15.
	id, err := r.queryLastInsertID()
	if err != nil {
		return 0, err
	}
	r.insertID = id
	r.hasID = true
	return id, nil
}

func (r *execResult) queryLastInsertID() (int64, error) {
	if r.conn == nil || r.conn.closed() {
		return 0, errConnClosed
	}
	b, err := r.conn.sess.ExecSQL("select last_insert_id();", nil)
	if err != nil {
		return 0, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return 0, wrapServer(err)
	}
	rs := firstRealResult(b)
	if rs == nil || len(rs.Rows) == 0 || len(rs.Rows[0]) == 0 {
		return 0, fmt.Errorf("xugu: last insert id error")
	}
	cell := rs.Rows[0][0]
	if cell == nil {
		return 0, fmt.Errorf("xugu: last insert id error")
	}
	// Prefer typed decode; keep old-driver BigEndian uint64 path for raw 8-byte cells.
	if len(rs.Fields) > 0 {
		v, err := types.DecodeCell(rs.Fields[0].TypeID, cell, "date")
		if err == nil {
			if id, ok := valueAsInt64(v); ok {
				return id, nil
			}
		}
	}
	if len(cell) == 8 {
		return int64(binary.BigEndian.Uint64(cell)), nil
	}
	if id, err := strconv.ParseInt(string(cell), 10, 64); err == nil {
		return id, nil
	}
	return 0, fmt.Errorf("xugu: last insert id error")
}

func valueAsInt64(v driver.Value) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	case []byte:
		if len(x) == 8 {
			return int64(binary.BigEndian.Uint64(x)), true
		}
		n, err := strconv.ParseInt(string(x), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func (r *execResult) RowsAffected() (int64, error) {
	if r == nil {
		return 0, fmt.Errorf("xugu: RowsAffected not available")
	}
	return r.affected, nil
}
