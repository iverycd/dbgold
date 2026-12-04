package xugu

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"strings"
	"time"
	"unicode"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

// Ext is the optional product extension surface (Batch / proc / LOB / stream / cursor).
type Ext interface {
	ExecBatch(sql string, rows [][]interface{}) (driver.Result, error)
	ExecBatchColumns(sql string, columns [][]interface{}) (driver.Result, error)
	CallProc(name string, args []interface{}, directions []int16, typeCodes []int) ([]driver.Value, error)
	CallFunc(name string, args []interface{}, directions []int16, typeCodes []int) ([]driver.Value, error)
	LobGet(descriptor []byte) ([]byte, error)
	StreamLoad(table, mode string, rows [][][]byte, parallelIns, parallelParse int, columns []string) (driver.Result, error)
	FetchCursor(name string, fetchSize int) (driver.Rows, error)
	SelectDB(name string) error
	SetAutoCommit(on bool) error
	SetDateType(v string) error
	SetLocation(loc *time.Location) error
	Location() *time.Location
	SetParamTypes(codes []int) error
	SetParamLengths(lens []int) error
	ClearParamTypes()
	ClearParamLengths()
}

// AsExt returns Ext when c is this driver's Conn.
func AsExt(c driver.Conn) (Ext, bool) {
	ext, ok := c.(*Conn)
	return ext, ok
}

// ExecBatch sends array_count batch parameters in one protocol frame (XG-CUR-07b).
func (c *Conn) ExecBatch(sql string, rows [][]interface{}) (driver.Result, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if len(rows) == 0 {
		return &execResult{}, nil
	}
	wireRows := make([][]protocol.WireParam, len(rows))
	for i, row := range rows {
		args := make([]driver.Value, len(row))
		for j, v := range row {
			args[j] = normalizeBatchValue(v)
		}
		ps, err := types.EncodeParamsLoc(args, c.bindLoc())
		if err != nil {
			return nil, fmt.Errorf("xugu: ExecBatch row %d: %w", i, err)
		}
		c.applyPresets(ps)
		wireRows[i] = ps
	}
	b, err := c.sess.ExecBatch(sql, wireRows)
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

// ExecBatchColumns accepts column-oriented parameters and transposes to row batch (XG-CUR-07).
// columns[i] is the value sequence for bind position i; all columns must share the same length.
func (c *Conn) ExecBatchColumns(sql string, columns [][]interface{}) (driver.Result, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if len(columns) == 0 {
		return &execResult{}, nil
	}
	nRows := len(columns[0])
	for i, col := range columns {
		if len(col) != nRows {
			return nil, fmt.Errorf("xugu: ExecBatchColumns column %d length %d != %d", i, len(col), nRows)
		}
	}
	if nRows == 0 {
		return &execResult{}, nil
	}
	rows := make([][]interface{}, nRows)
	for r := 0; r < nRows; r++ {
		row := make([]interface{}, len(columns))
		for cidx := range columns {
			row[cidx] = columns[cidx][r]
		}
		rows[r] = row
	}
	return c.ExecBatch(sql, rows)
}

// BindStream registers a TYPE_STREAM placeholder + body for S-tag upload on the next Exec.
func (c *Conn) BindStream(lobID uint64, body []byte) protocol.WireParam {
	if c != nil && c.sess != nil {
		c.sess.PutStream(lobID, body)
	}
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], lobID)
	return protocol.WireParam{
		InOut:  protocol.ParamInput,
		DBType: 44, // TYPE_STREAM
		Data:   id[:],
	}
}

func (c *Conn) CallProc(name string, args []interface{}, directions []int16, typeCodes []int) ([]driver.Value, error) {
	return c.callRoutine(name, args, directions, typeCodes, false)
}

func (c *Conn) CallFunc(name string, args []interface{}, directions []int16, typeCodes []int) ([]driver.Value, error) {
	return c.callRoutine(name, args, directions, typeCodes, true)
}

func (c *Conn) LobGet(descriptor []byte) ([]byte, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	return c.sess.LobGet(descriptor)
}

// StreamLoad loads binary rows via LOAD … FROM STREAM (XG-CONN-M06).
// mode is APPEND or REPLACE; rows are cells as raw bytes (nil = NULL).
func (c *Conn) StreamLoad(table, mode string, rows [][][]byte, parallelIns, parallelParse int, columns []string) (driver.Result, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if err := validateIdent(table); err != nil {
		return nil, err
	}
	mode = strings.ToUpper(strings.TrimSpace(mode))
	if mode != "APPEND" && mode != "REPLACE" {
		return nil, fmt.Errorf("xugu: StreamLoad mode must be APPEND or REPLACE")
	}
	if parallelIns <= 0 {
		parallelIns = 1
	}
	if parallelParse <= 0 {
		parallelParse = 1
	}
	colCount := 0
	if len(columns) > 0 {
		colCount = len(columns)
	} else if len(rows) > 0 {
		colCount = len(rows[0])
	}
	if colCount == 0 {
		return &execResult{}, nil
	}
	// SQL shape from 通信协议 §15 (column list omitted — live servers reject "(cols)" here).
	var bld strings.Builder
	bld.WriteString("LOAD ")
	bld.WriteString(mode)
	bld.WriteString(" TABLE ")
	bld.WriteString(table)
	bld.WriteString(" FROM STREAM\n")
	bld.WriteString("RECORDS DELIMITED BY '' FIELDS TERMINATED BY '' PARALLEL ")
	bld.WriteString(fmt.Sprintf("%d,%d", parallelIns, parallelParse))
	_ = columns // retained in API for binders; wire SQL follows protocol sample without col list
	chunks := [][][][]byte{rows}
	bundle, err := c.sess.StreamLoad(bld.String(), colCount, chunks)
	if err != nil {
		return nil, badConn(err)
	}
	if err := bundle.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	return newResult(c, bundle), nil
}

func (c *Conn) callRoutine(name string, args []interface{}, directions []int16, typeCodes []int, wantFunc bool) ([]driver.Value, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if err := validateIdent(name); err != nil {
		return nil, err
	}
	n := len(args)
	if len(directions) != n || len(typeCodes) != n {
		return nil, fmt.Errorf("xugu: args/directions/typeCodes length mismatch")
	}
	params, err := encodeCallParams(args, directions, typeCodes, c.bindLoc())
	if err != nil {
		return nil, err
	}
	sql := buildExecuteSQL(name, n)
	b, err := c.sess.ExecSQL(sql, params)
	if err != nil {
		return nil, badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return nil, wrapServer(err)
	}
	out := make([]driver.Value, n)
	for i, a := range args {
		out[i] = normalizeBatchValue(a)
	}
	dateType := c.sess.DateType()
	loc := c.bindLoc()
	for _, o := range b.Outputs {
		v, err := types.DecodeCellLoc(o.TypeID, o.Data, dateType, loc)
		if err != nil {
			return nil, err
		}
		// REFCUR OUT often zero-length; non-empty data is cursor name text (XG-TYPE-02).
		if int16(o.TypeID) == types.TypeRefCur || typeCodesSafe(typeCodes, int(o.Index)) == types.XGCRefCur {
			if len(o.Data) == 0 {
				v = ""
			} else if s, ok := v.(string); ok {
				v = s
			} else {
				v = strings.TrimRight(string(o.Data), "\x00")
			}
		}
		switch o.Tag {
		case 'P':
			if o.Index >= 0 && int(o.Index) < len(out) {
				out[o.Index] = v
			}
		case 'O':
			if wantFunc {
				out = append(out, v)
			}
		}
	}
	return out, nil
}

func typeCodesSafe(codes []int, idx int) int {
	if idx < 0 || idx >= len(codes) {
		return -1
	}
	return codes[idx]
}

func buildExecuteSQL(name string, nArgs int) string {
	if nArgs == 0 {
		return "execute " + name
	}
	var b strings.Builder
	b.WriteString("execute ")
	b.WriteString(name)
	b.WriteByte('(')
	for i := 0; i < nArgs; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	b.WriteByte(')')
	return b.String()
}

func validateIdent(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("xugu: empty identifier")
	}
	for i, r := range name {
		if r == '_' || unicode.IsLetter(r) || (i > 0 && unicode.IsDigit(r)) || r == '.' {
			continue
		}
		return fmt.Errorf("xugu: invalid identifier %q", name)
	}
	return nil
}

func encodeCallParams(args []interface{}, directions []int16, typeCodes []int, loc *time.Location) ([]protocol.WireParam, error) {
	out := make([]protocol.WireParam, len(args))
	for i := range args {
		dir := directions[i]
		if dir != protocol.ParamInput && dir != protocol.ParamOutput && dir != protocol.ParamInOut {
			return nil, fmt.Errorf("xugu: invalid direction %d at %d", dir, i)
		}
		dbt := types.MapXGCToWire(typeCodes[i])
		p := protocol.WireParam{InOut: dir, DBType: dbt}
		if dir == protocol.ParamOutput {
			out[i] = p
			continue
		}
		wp, err := types.EncodeParamLoc(normalizeBatchValue(args[i]), loc)
		if err != nil {
			return nil, err
		}
		p.Data = wp.Data
		out[i] = p
	}
	return out, nil
}

func normalizeBatchValue(v interface{}) driver.Value {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case driver.Value:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case uint:
		return int64(x)
	case float32:
		return float64(x)
	default:
		return x
	}
}
