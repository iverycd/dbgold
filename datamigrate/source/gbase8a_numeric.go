package source

import (
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// Decimal sources can have a negative scale or more fractional digits than
// significant digits. Choose a domain that also holds future in-range values.
func gbase8aNumericColumn(c *ColumnInfo, precision, scale int64) error {
	if precision < 1 || precision > 65 || scale < -65 || scale > 30 {
		return fmt.Errorf("列 %s 的精度 (%d,%d) 无法由 GBase 8a 精确保留", c.Name, precision, scale)
	}
	whole, fraction := max(precision-scale, 0), max(scale, 0)
	if whole+fraction > 65 {
		return fmt.Errorf("列 %s 需要 %d 位整数、%d 位小数，超出 GBase 8a 精度", c.Name, whole, fraction)
	}
	c.Precision, c.Scale = whole+fraction, fraction
	switch {
	case fraction != 0 || whole > 18:
		c.DataType = "decimal"
	case whole > 9:
		c.DataType = "bigint"
	case whole > 4:
		c.DataType = "int"
	default:
		c.DataType = "smallint"
	}
	return nil
}

// Accept exact driver representations only. In particular a float64 roundtrip
// can change an ID before the destination range check even runs.
func gbase8aDecimalText(v any) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case []byte:
		s = string(x)
	case int, int16, int32, int64, uint64:
		s = fmt.Sprint(x)
	case decimal.Decimal:
		return gbase8aDecimalText(x.String())
	default:
		return "", fmt.Errorf("精确数值不接受 %T", v)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("精确数值为空")
	}
	if !strings.ContainsAny(s, "Ee.") {
		negative := s[0] == '-'
		digits := s
		if negative || s[0] == '+' {
			digits = s[1:]
		}
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return "", fmt.Errorf("非有限或非法精确数值")
		}
		s = strings.TrimLeft(digits, "0")
		if s == "" {
			return "0", nil
		}
		if negative {
			return "-" + s, nil
		}
		return s, nil
	}
	d, err := decimal.NewFromString(s)
	if err != nil || d.Exponent() < -16383 || d.Exponent() > 131072 {
		return "", fmt.Errorf("非有限、非法或超出范围的精确数值")
	}
	return d.String(), nil
}

type gbase8aNumericProfile struct {
	whole, fraction int64
	seen            bool
}

func (p *gbase8aNumericProfile) observe(v any) error {
	if v == nil {
		return nil
	}
	s, err := gbase8aDecimalText(v)
	if err != nil {
		return err
	}
	a, b, _ := strings.Cut(strings.TrimPrefix(s, "-"), ".")
	p.seen = true
	p.whole = max(p.whole, int64(len(strings.TrimLeft(a, "0"))))
	p.fraction = max(p.fraction, int64(len(b)))
	if p.whole+p.fraction > 65 || p.fraction > 30 {
		return fmt.Errorf("源列需要 %d 位整数、%d 位小数，无法存入 GBase 8a DECIMAL", p.whole, p.fraction)
	}
	return nil
}

func (p gbase8aNumericProfile) apply(c *ColumnInfo) error {
	if !p.seen {
		c.DataType, c.Precision, c.Scale = "decimal", 65, 30
		return nil
	}
	// Leave headroom when the observed sample is small, without sacrificing
	// an observed significant digit to reserve space for future values.
	if p.fraction == 0 {
		return gbase8aNumericColumn(c, max(18, p.whole), 0)
	}
	scale := min(max(6, p.fraction), 65-p.whole)
	return gbase8aNumericColumn(c, max(20, p.whole)+scale, scale)
}
