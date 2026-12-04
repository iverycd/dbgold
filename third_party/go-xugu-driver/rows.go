package xugu

import (
	"database/sql/driver"
	"fmt"
	"io"
	"math"
	"reflect"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

type rows struct {
	conn   *Conn
	bundle *protocol.Bundle
	setIdx int
	sets   []protocol.ResultSet
	cur    *protocol.ResultSet
	row    int
	closed bool
}

func newRows(c *Conn, b *protocol.Bundle, first *protocol.ResultSet) *rows {
	var sets []protocol.ResultSet
	for _, rs := range b.ResultSets {
		if !rs.DMLPlaceholder {
			sets = append(sets, rs)
		}
	}
	idx := 0
	if first != nil {
		for i := range sets {
			if &sets[i] == first || sameResult(&sets[i], first) {
				idx = i
				break
			}
		}
	}
	r := &rows{conn: c, bundle: b, sets: sets, setIdx: idx}
	if len(sets) > 0 {
		r.cur = &r.sets[idx]
	}
	return r
}

func sameResult(a, b *protocol.ResultSet) bool {
	return a != nil && b != nil && len(a.Fields) == len(b.Fields) && len(a.Rows) == len(b.Rows)
}

func (r *rows) Columns() []string {
	if r.cur == nil {
		return nil
	}
	out := make([]string, len(r.cur.Fields))
	for i, f := range r.cur.Fields {
		out[i] = f.Name
	}
	return out
}

func (r *rows) Close() error {
	r.closed = true
	return nil
}

func (r *rows) Next(dest []driver.Value) error {
	if r.closed || r.cur == nil {
		return io.EOF
	}
	if r.row >= len(r.cur.Rows) {
		return io.EOF
	}
	row := r.cur.Rows[r.row]
	r.row++
	dateType := "date"
	var loc *time.Location
	if r.conn != nil && r.conn.sess != nil {
		dateType = r.conn.sess.DateType()
		loc = r.conn.sess.Location()
	}
	for i := range dest {
		if i >= len(row) || i >= len(r.cur.Fields) {
			dest[i] = nil
			continue
		}
		v, err := types.DecodeCellLoc(r.cur.Fields[i].TypeID, row[i], dateType, loc)
		if err != nil {
			return err
		}
		if ref, ok := v.(types.LobRef); ok {
			if r.conn == nil || r.conn.sess == nil {
				return fmt.Errorf("xugu: lob descriptor without session")
			}
			data, err := r.conn.sess.LobGet(ref.Data)
			if err != nil {
				return err
			}
			if int16(r.cur.Fields[i].TypeID) == types.TypeClob {
				v = string(data)
			} else {
				v = data
			}
		}
		dest[i] = v
	}
	return nil
}

func (r *rows) HasNextResultSet() bool {
	return r.setIdx+1 < len(r.sets)
}

func (r *rows) NextResultSet() error {
	if !r.HasNextResultSet() {
		return io.EOF
	}
	r.setIdx++
	r.cur = &r.sets[r.setIdx]
	r.row = 0
	return nil
}

func (r *rows) ColumnTypeDatabaseTypeName(index int) string {
	if r.cur == nil || index < 0 || index >= len(r.cur.Fields) {
		return ""
	}
	return types.TypeName(r.cur.Fields[index].TypeID)
}

func (r *rows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if r.cur == nil || index < 0 || index >= len(r.cur.Fields) {
		return false, false
	}
	// flags bit 2 = FIELD_NOT_NULL
	return r.cur.Fields[index].Flags&2 == 0, true
}

func (r *rows) ColumnTypeScanType(index int) reflect.Type {
	if r.cur == nil || index < 0 || index >= len(r.cur.Fields) {
		return reflect.TypeOf((*any)(nil)).Elem()
	}
	switch int16(r.cur.Fields[index].TypeID) {
	case types.TypeBool:
		return reflect.TypeOf(false)
	case types.TypeI1, types.TypeI2, types.TypeI4, types.TypeI8:
		return reflect.TypeOf(int64(0))
	case types.TypeR4, types.TypeR8:
		return reflect.TypeOf(float64(0))
	case types.TypeDate, types.TypeDateTime, types.TypeDateTimeTZ, types.TypeTimeTZ:
		return reflect.TypeOf(time.Time{})
	case types.TypeNum:
		return reflect.TypeOf("")
	case types.TypeBinary, types.TypeBlob:
		return reflect.TypeOf([]byte{})
	default:
		return reflect.TypeOf("")
	}
}

// ColumnTypeLength implements driver.RowsColumnTypeLength (SQLGO-ROW-05).
func (r *rows) ColumnTypeLength(index int) (length int64, ok bool) {
	if r.cur == nil || index < 0 || index >= len(r.cur.Fields) {
		return 0, false
	}
	f := r.cur.Fields[index]
	switch int16(f.TypeID) {
	case types.TypeChar, types.TypeNChar, types.TypeBinary:
		if f.Modi > 0 {
			return int64(f.Modi), true
		}
		return 0, false
	case types.TypeClob, types.TypeBlob:
		return math.MaxInt64, true
	default:
		return 0, false
	}
}

// ColumnTypePrecisionScale implements driver.RowsColumnTypePrecisionScale.
func (r *rows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	if r.cur == nil || index < 0 || index >= len(r.cur.Fields) {
		return 0, 0, false
	}
	f := r.cur.Fields[index]
	if int16(f.TypeID) != types.TypeNum {
		return 0, 0, false
	}
	// Convention used by several Xugu clients: modi = precision*256 + scale.
	if f.Modi <= 0 {
		return 0, 0, false
	}
	return int64(f.Modi / 256), int64(f.Modi % 256), true
}
