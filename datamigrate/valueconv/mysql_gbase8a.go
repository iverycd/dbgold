package valueconv

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/typemap"
)

// ErrGBase8aIntegerOverflow applies only to a valid source integer that an
// integer target cannot store. Other conversion failures must stop the copy.
var ErrGBase8aIntegerOverflow = errors.New("整数超出 GBase 8a 目标列范围")

// GBase8aColumn is the checked target descriptor, shared by the read-only
// value preflight and the write path. Name resolution belongs to the writer.
type GBase8aColumn struct {
	Kind, Charset            string
	Length, Precision, Scale int64
	Auto, TimestampMicros    bool
	TimestampNullToNow       bool
	ZeroLengthChar           bool
}

// ConvertGBase8a does not substitute NULL or round values. Keep exact numbers
// as decimal text; converting unsigned IDs through float64 loses low bits.
func ConvertGBase8a(v any, src string, target GBase8aColumn) (any, error) {
	if v == nil {
		if target.Auto {
			return nil, fmt.Errorf("NULL 会触发自增编号，无法保留原值")
		}
		return nil, nil
	}
	switch target.Kind {
	case "BINARY", "VARBINARY", "BLOB", "LONGBLOB":
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("二进制列需要原始字节")
		}
		if int64(len(b)) > target.Length || target.Kind == "BINARY" && int64(len(b)) != target.Length {
			return nil, fmt.Errorf("二进制值长度 %d 与 %s 容量 %d 不兼容", len(b), target.Kind, target.Length)
		}
		if b == nil {
			b = []byte{}
		}
		return b, nil
	case "CHAR", "VARCHAR", "TEXT", "LONGTEXT":
		s := OracleText(v)
		if target.ZeroLengthChar {
			if s != "" {
				return nil, fmt.Errorf("MySQL 零长度字符列出现非空文本")
			}
			if target.Kind == "CHAR" {
				return nil, fmt.Errorf("目标定长 CHAR 无法保留 MySQL 零长度列的空字符串，请使用变长字符列")
			}
		}
		if !utf8.ValidString(s) {
			return nil, fmt.Errorf("无效 UTF-8 文本")
		}
		if strings.EqualFold(src, "json") && !json.Valid([]byte(s)) {
			return nil, fmt.Errorf("无效 JSON")
		}
		n := int64(utf8.RuneCountInString(s))
		if n > target.Length || target.Kind == "CHAR" && n != target.Length {
			return nil, fmt.Errorf("文本长度 %d 与 %s 长度 %d 不兼容", n, target.Kind, target.Length)
		}
		if target.Charset != "utf8mb4" {
			for _, r := range s {
				if r > 0xffff {
					return nil, fmt.Errorf("目标字符集 %s 无法保存补充字符", target.Charset)
				}
			}
		}
		return s, nil
	case "TINYINT", "SMALLINT", "INT", "BIGINT", "DECIMAL":
		switch v.(type) {
		case float32, float64:
			return nil, fmt.Errorf("精确数值列不接受浮点值")
		}
		var s string
		if raw, ok := v.([]byte); ok && strings.EqualFold(src, "bit") {
			if len(raw) < 1 || len(raw) > 8 {
				return nil, fmt.Errorf("BIT 值宽度无效")
			}
			s = new(big.Int).SetBytes(raw).String()
		} else {
			s = OracleText(v)
		}
		if target.Kind == "DECIMAL" {
			digits := strings.TrimPrefix(s, "-")
			whole, frac, _ := strings.Cut(digits, ".")
			if whole == "" || strings.Trim(whole+frac, "0123456789") != "" ||
				int64(len(strings.TrimLeft(whole, "0"))) > target.Precision-target.Scale ||
				int64(len(strings.TrimRight(frac, "0"))) > target.Scale {
				return nil, fmt.Errorf("数值超出 DECIMAL(%d,%d) 范围或精度", target.Precision, target.Scale)
			}
			return s, nil
		}
		limit := typemap.GBase8aIntegerLimit(target.Kind)
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			// A BIGINT UNSIGNED can exceed int64. ParseInt can also report
			// ErrRange before reading a malformed suffix, so check all digits.
			digits := s
			if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
				digits = s[1:]
			}
			if !errors.Is(err, strconv.ErrRange) || strings.Trim(digits, "0123456789") != "" {
				return nil, fmt.Errorf("无效的 GBase 8a %s 整数值", target.Kind)
			}
		}
		if err != nil || n < -limit || n > limit {
			if typemap.MySQLGBase8aIntegerType(src) != "" {
				return nil, fmt.Errorf("%w（%s）", ErrGBase8aIntegerOverflow, target.Kind)
			}
			return nil, fmt.Errorf("整数超出 GBase 8a %s 范围", target.Kind)
		}
		if target.Auto && (n <= 0 || n == limit) {
			return nil, fmt.Errorf("自增列原值无法安全保留或继续编号")
		}
		return n, nil
	case "FLOAT", "DOUBLE":
		var f float64
		switch x := v.(type) {
		case float32:
			f = float64(x)
		case float64:
			f = x
		default:
			var err error
			bits := 64
			if strings.EqualFold(src, "float") {
				bits = 32
			}
			f, err = strconv.ParseFloat(OracleText(x), bits)
			if err != nil {
				return nil, fmt.Errorf("无效浮点值")
			}
		}
		// The storage layer rejects subnormal numbers. The FLOAT parser
		// also rejects the exact decimal rendering of math.MaxFloat32.
		mag := math.Abs(f)
		if math.IsNaN(f) || math.IsInf(f, 0) || mag > 0 && mag < 0x1p-1022 ||
			target.Kind == "FLOAT" && (float64(float32(f)) != f || mag >= math.MaxFloat32 || mag > 0 && mag < 1.175495e-38) {
			return nil, fmt.Errorf("浮点值超出 %s 可表达精度", target.Kind)
		}
		return f, nil
	case "TIME", "DATE", "DATETIME", "TIMESTAMP":
		return gbase8aTime(v, target)
	default:
		return nil, fmt.Errorf("未识别的 GBase 8a 类型 %q", target.Kind)
	}
}

func gbase8aTime(v any, t GBase8aColumn) (string, error) {
	layout := "2006-01-02 15:04:05.999999"
	switch t.Kind {
	case "DATE":
		layout = "2006-01-02"
	case "TIME":
		layout = "15:04:05.999999"
	}
	var s string
	if tm, ok := v.(time.Time); ok {
		if tm.IsZero() || tm.Nanosecond()%1000 != 0 {
			return "", fmt.Errorf("零日期或超过微秒精度")
		}
		s = tm.Format(layout)
	} else {
		s = OracleText(v)
	}
	base, frac, _ := strings.Cut(s, ".")
	if len(frac) > 6 || strings.Trim(frac, "0123456789") != "" || t.Kind == "DATE" && frac != "" {
		return "", fmt.Errorf("无效小数秒或超过时间精度")
	}
	if t.Kind == "TIME" {
		h, ms, ok := strings.Cut(strings.TrimPrefix(base, "-"), ":")
		hour, err := strconv.ParseUint(h, 10, 16)
		_, e := time.Parse("04:05", ms)
		if !ok || err != nil || hour > 838 || e != nil || hour == 838 && ms == "59:59" && strings.Trim(frac, "0") != "" {
			return "", fmt.Errorf("无效或超范围的 TIME")
		}
		return s, nil
	}
	tm, err := time.Parse(layout, s)
	if err != nil || tm.Year() < 1 {
		return "", fmt.Errorf("零日期或非法 %s，无法保留原值", t.Kind)
	}
	if t.Kind == "TIMESTAMP" {
		if !t.TimestampMicros && tm.Nanosecond() != 0 {
			return "", fmt.Errorf("目标 TIMESTAMP 未开启微秒精度")
		}
		if tm.Unix() < 1 || tm.Unix() > 2145916799 {
			return "", fmt.Errorf("超过 GBase 8a TIMESTAMP 的保守取值范围")
		}
	}
	return s, nil
}
