package valueconv

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

// PGXuguValue interprets PG wire values before passing ordinary scalar values
// to the same target range and UTF-8 checks used for other Xugu writes.
func PGXuguValue(c source.ColumnInfo, mapped string, value any) (any, error) {
	if value == nil {
		return MySQLXuguValue(c, mapped, nil)
	}
	kind := typemap.PGOracleBaseType(c.DataType)
	switch kind {
	case "bit", "varbit":
		s := OracleText(value)
		if (kind == "bit" && int64(len(s)) != c.Length) || int64(len(s)) > c.Length || strings.Trim(s, "01") != "" {
			return nil, fmt.Errorf("位串与 %s 的位宽或取值不符", mapped)
		}
		return XuguBits(s), nil
	case "bool":
		b, err := strconv.ParseBool(OracleText(value))
		if err != nil {
			return nil, fmt.Errorf("PG 布尔值无效")
		}
		return b, nil
	case "uuid":
		s := OracleText(value)
		if !uuidPattern.MatchString(s) {
			return nil, fmt.Errorf("无效的 PG UUID")
		}
		return strings.ToLower(s), nil
	case "float4":
		// lib/pq returns the source FLOAT4 shortest round-trip text as a float64.
		f, err := strconv.ParseFloat(OracleText(value), 32)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, fmt.Errorf("PG 单精度值不能写入虚谷 FLOAT")
		}
		return float32(f), nil
	case "date", "timestamp", "timestamptz", "time", "timetz", "time without time zone", "time with time zone":
		return pgXuguTime(c, mapped, value)
	}
	return MySQLXuguValue(c, mapped, value)
}

func pgXuguTime(c source.ColumnInfo, mapped string, value any) (string, error) {
	clock := strings.HasPrefix(mapped, "TIME(")
	zoned := strings.HasSuffix(mapped, " WITH TIME ZONE")
	layout := "2006-01-02 15:04:05.999999999"
	if clock {
		layout = "15:04:05.999999999"
	} else if mapped == "DATE" {
		layout = "2006-01-02"
	}
	t, ok := value.(time.Time)
	if !ok {
		s := OracleText(value)
		layouts := []string{layout}
		if zoned {
			layouts = []string{layout + "Z07:00", layout + "Z07", layout + "Z07:00:00"}
			if !clock {
				layouts = append(layouts, time.RFC3339Nano)
			}
		}
		var err error
		for _, f := range layouts {
			t, err = time.Parse(f, s)
			if err == nil {
				break
			}
		}
		if err != nil {
			return "", fmt.Errorf("PG 时间值不能无损写入 %s", mapped)
		}
	}
	// lib/pq represents the legal PG TIME 24:00 as midnight on Jan 2,
	// year zero. Formatting just the clock would silently turn it into 00:00.
	if clock && t.Year() == 0 && t.YearDay() == 2 {
		return "", fmt.Errorf("虚谷 TIME 不能表示 PG 24:00")
	}
	if mapped == "DATE" && (t.Hour() != 0 || t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0) {
		return "", fmt.Errorf("PG DATE 的源值含有时间部分")
	}
	if zoned && !clock {
		t = t.UTC() // PG timestamptz stores an instant.
	}
	if !clock && (t.Year() < 1 || t.Year() > 9999) {
		return "", fmt.Errorf("PG 日期超出目标公元 1..9999 年范围")
	}
	if c.DateTimePrecision < 0 || c.DateTimePrecision > 6 || t.Nanosecond()%int(math.Pow10(9-int(c.DateTimePrecision))) != 0 {
		return "", fmt.Errorf("PG 时间值超过 %s 精度", mapped)
	}
	if zoned {
		_, offset := t.Zone()
		if offset < -(12*60+59)*60 || offset > (14*60+59)*60 {
			return "", fmt.Errorf("PG 时区偏移超出虚谷 -12:59..+14:59 范围")
		}
		if offset%60 != 0 {
			return "", fmt.Errorf("PG 时区偏移包含秒，虚谷需要整分钟")
		}
		layout += "-07:00"
	}
	return t.Format(layout), nil
}
