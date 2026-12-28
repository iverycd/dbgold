package valueconv

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"github.com/shopspring/decimal"
)

// XuguBits is validated bit text, distinct from an ordinary string value.
// The target uses a native bit literal so the connection's CHAR-to-BIT mode
// cannot reverse, pad or truncate a non-byte-aligned MySQL BIT value.
type XuguBits string

func MySQLXuguValue(c source.ColumnInfo, mapped string, value any) (any, error) {
	if value == nil {
		if !c.IsNullable {
			return nil, fmt.Errorf("非空列收到 NULL")
		}
		return nil, nil
	}
	typ, _, _ := strings.Cut(mapped, "(")
	switch typ {
	case "BINARY", "BLOB":
		b, ok := value.([]byte)
		if !ok {
			return nil, fmt.Errorf("源值不是二进制")
		}
		if typ == "BINARY" && int64(len(b)) > c.Length {
			return nil, fmt.Errorf("二进制值超过目标长度 %d", c.Length)
		}
		return b, nil
	case "BIT", "BOOLEAN":
		if b, ok := value.(bool); ok && typ == "BOOLEAN" {
			return b, nil
		}
		var n big.Int
		if b, ok := value.([]byte); ok && strings.EqualFold(c.DataType, "bit") {
			n.SetBytes(b)
		} else if _, ok := n.SetString(OracleText(value), 10); !ok {
			return nil, fmt.Errorf("无效的布尔或位值")
		}
		if typ == "BOOLEAN" {
			if n.Sign() < 0 || n.BitLen() > 1 {
				return nil, fmt.Errorf("BOOLEAN 只可写入 0 或 1")
			}
			return n.Sign() != 0, nil
		}
		var width int
		_, err := fmt.Sscanf(mapped, "BIT(%d)", &width)
		if err != nil || n.Sign() < 0 || n.BitLen() > width {
			return nil, fmt.Errorf("超出 %s 位宽", mapped)
		}
		s := n.Text(2)
		return XuguBits(strings.Repeat("0", width-len(s)) + s), nil
	case "TINYINT", "SMALLINT", "INT", "INTEGER", "BIGINT", "INTERVAL YEAR":
		bits := 64
		switch typ {
		case "TINYINT":
			bits = 8
		case "SMALLINT":
			bits = 16
		case "INT", "INTEGER":
			bits = 32
		}
		v, err := strconv.ParseInt(OracleText(value), 10, bits)
		if err != nil {
			return nil, fmt.Errorf("值 %q 超出 %s 范围或不是整数", OracleText(value), typ)
		}
		if typ == "INTERVAL YEAR" && v != 0 && (v < 1901 || v > 2155) {
			return nil, fmt.Errorf("无效的 MySQL YEAR 值 %d", v)
		}
		return v, nil
	case "NUMERIC":
		precision, scale, ok := typemap.XuguNumericPrecision(mapped)
		if !ok {
			return nil, fmt.Errorf("无效的虚谷定点类型 %s", mapped)
		}
		switch value.(type) {
		case float32, float64:
			return nil, fmt.Errorf("%s 需要精确的十进制源值", mapped)
		}
		n, err := decimal.NewFromString(OracleText(value))
		if err != nil || !n.Truncate(int32(scale)).Equal(n) || n.Abs().GreaterThanOrEqual(decimal.New(1, int32(precision-scale))) {
			return nil, fmt.Errorf("数值超出 %s 的精度或标度", mapped)
		}
		return n.StringFixed(int32(scale)), nil
	case "FLOAT", "DOUBLE":
		bits := 64
		if typ == "FLOAT" {
			bits = 32
		}
		var n float64
		switch raw := value.(type) {
		case float32:
			n = float64(raw)
		case float64:
			n = raw
		default:
			text := OracleText(raw)
			var err error
			n, err = strconv.ParseFloat(text, bits)
			if err != nil {
				return nil, fmt.Errorf("数值超出 %s 范围", typ)
			}
			if n == 0 {
				exact, err := decimal.NewFromString(text)
				if err != nil || !exact.IsZero() {
					return nil, fmt.Errorf("数值超出 %s 范围", typ)
				}
			}
		}
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("数值超出 %s 范围", typ)
		}
		if bits == 32 {
			native := float32(n)
			if float64(native) != n {
				return nil, fmt.Errorf("数值超出 %s 范围或精度", typ)
			}
			return native, nil
		}
		return n, nil
	case "DATE", "TIME", "DATETIME", "TIMESTAMP":
		layout := "2006-01-02 15:04:05.999999"
		switch typ {
		case "DATE":
			layout = "2006-01-02"
		case "TIME":
			layout = "15:04:05.999999"
		}
		var t time.Time
		if raw, ok := value.(time.Time); ok {
			t = raw
		} else {
			s := OracleText(value)
			if OracleZeroDate(s) {
				return nil, fmt.Errorf("虚谷不能保留 MySQL 零日期 %q", s)
			}
			var err error
			t, err = time.Parse(layout, s)
			if err != nil {
				return nil, fmt.Errorf("时间 %q 无法无损转换为 %s", s, mapped)
			}
		}
		if typ != "TIME" && (t.Year() <= 0 || t.IsZero()) {
			return nil, fmt.Errorf("时间超出虚谷日期范围")
		}
		if c.DateTimePrecision < 0 || c.DateTimePrecision > 6 || t.Nanosecond()%int(math.Pow10(9-int(c.DateTimePrecision))) != 0 {
			return nil, fmt.Errorf("超出 %s 小数秒精度", mapped)
		}
		return t.Format(layout), nil
	case "VARCHAR", "CHAR", "CLOB", "JSON":
		s := OracleText(value)
		if !utf8.ValidString(s) {
			return nil, fmt.Errorf("无效 UTF-8 文本")
		}
		if typ == "CHAR" || typ == "VARCHAR" {
			if s != "" && source.IsMySQLZeroLengthChar(c) {
				return nil, fmt.Errorf("MySQL 零长度字符列出现非空文本")
			}
			if n := source.MySQLCharLength(c); n > 0 && int64(utf8.RuneCountInString(s)) > n {
				return nil, fmt.Errorf("文本超过 %s 长度", mapped)
			}
		}
		if typ == "JSON" && !json.Valid([]byte(s)) {
			return nil, fmt.Errorf("无效 JSON")
		}
		return s, nil
	default:
		return nil, fmt.Errorf("虚谷列类型 %s 缺少写入转换", mapped)
	}
}
