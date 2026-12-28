package typemap

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
)

func init() {
	Register("mysql", "xugu", func(c source.ColumnInfo, _, _ bool) string {
		t, _ := MySQLToXugu(c)
		return t
	})
}

const xuguNumericMaxPrecision = 38

func mysqlXuguSourceType(c source.ColumnInfo) (kind string, unsigned, zerofill bool) {
	kind = strings.ToLower(strings.TrimSpace(c.DataType))
	decl := strings.ToLower(c.FormattedType)
	zerofill = strings.Contains(decl, " zerofill") || strings.HasSuffix(kind, " zerofill")
	kind = strings.TrimSuffix(kind, " zerofill")
	unsigned = zerofill || strings.Contains(decl, " unsigned") || strings.HasSuffix(kind, " unsigned")
	return strings.TrimSuffix(kind, " unsigned"), unsigned, zerofill
}

// XuguNumericPrecision reads the capacity of a mapped NUMERIC declaration.
func XuguNumericPrecision(mapped string) (precision, scale int64, ok bool) {
	args, prefixed := strings.CutPrefix(mapped, "NUMERIC(")
	args, suffixed := strings.CutSuffix(args, ")")
	p, s, separated := strings.Cut(args, ",")
	if !prefixed || !suffixed || !separated {
		return 0, 0, false
	}
	precision, pErr := strconv.ParseInt(p, 10, 64)
	scale, sErr := strconv.ParseInt(s, 10, 64)
	return precision, scale, pErr == nil && sErr == nil &&
		precision >= 1 && precision <= xuguNumericMaxPrecision && scale >= 0 && scale <= precision
}

// MySQLXuguNumericLimit identifies source columns whose range is narrowed by mapping.
func MySQLXuguNumericLimit(c source.ColumnInfo) (source.MySQLXuguNumericLimit, bool) {
	kind, unsigned, _ := mysqlXuguSourceType(c)
	limit := source.MySQLXuguNumericLimit{Column: c.Name, SourceType: c.FormattedType}
	switch kind {
	case "dec", "fixed", "decimal", "numeric":
		if c.Precision <= xuguNumericMaxPrecision {
			return limit, false
		}
		mapped, err := MySQLToXugu(c)
		if err != nil {
			return limit, false // Column declaration validation reports the invalid type.
		}
		limit.TargetType = mapped
		limit.IntegerDigits = xuguNumericMaxPrecision - c.Scale
		if limit.SourceType == "" {
			limit.SourceType = fmt.Sprintf("DECIMAL(%d,%d)", c.Precision, c.Scale)
		}
	case "bigint":
		if !unsigned {
			return limit, false
		}
		limit.UnsignedBigInt, limit.TargetType = true, "BIGINT"
		if limit.SourceType == "" {
			limit.SourceType = "BIGINT UNSIGNED"
		}
	default:
		return limit, false
	}
	return limit, true
}

// MySQLXuguNumericWarnings describes numeric type changes visible at the target.
func MySQLXuguNumericWarnings(c source.ColumnInfo, createSchema bool) []string {
	var warnings []string
	if limit, ok := MySQLXuguNumericLimit(c); ok {
		warnings = append(warnings, "目标数值范围收窄："+limit.String())
	}
	if !createSchema {
		return warnings
	}
	kind, _, zerofill := mysqlXuguSourceType(c)
	switch kind {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint", "dec", "fixed", "decimal", "numeric",
		"float", "double", "double precision", "real":
		if zerofill {
			warnings = append(warnings, "虚谷目标列的数值显示不保留 MySQL ZEROFILL 补零格式")
		}
	}
	switch kind {
	case "float", "double", "double precision", "real":
		_, args, hasArgs := strings.Cut(c.FormattedType, "(")
		args, _, hasEnd := strings.Cut(args, ")")
		if hasArgs && hasEnd && strings.Contains(args, ",") {
			mapped, _ := MySQLToXugu(c)
			warnings = append(warnings, fmt.Sprintf("%s → %s，虚谷新写入值使用目标浮点类型的小数位规则", c.FormattedType, mapped))
		}
	}
	return warnings
}

// MySQLToXugu returns the checked declaration used by both DDL and row conversion.
func MySQLToXugu(c source.ColumnInfo) (string, error) {
	kind, unsigned, _ := mysqlXuguSourceType(c)
	decl := strings.ToLower(c.FormattedType)
	switch kind {
	case "tinyint":
		if unsigned {
			return "SMALLINT", nil
		}
		return "TINYINT", nil
	case "smallint":
		if unsigned {
			return "INT", nil
		}
		return "SMALLINT", nil
	case "mediumint":
		return "INT", nil
	case "int", "integer":
		if unsigned {
			return "BIGINT", nil
		}
		return strings.ToUpper(kind), nil
	case "bigint":
		return "BIGINT", nil
	case "dec", "fixed", "decimal", "numeric":
		if c.Precision < 1 || c.Precision > 65 || c.Scale < 0 || c.Scale > c.Precision {
			return "", fmt.Errorf("无效的 MySQL DECIMAL(%d,%d) 声明", c.Precision, c.Scale)
		}
		precision := min(c.Precision, xuguNumericMaxPrecision)
		if c.Scale > precision {
			return "", fmt.Errorf("DECIMAL(%d,%d) 的小数位数超出虚谷 NUMERIC 上限 %d", c.Precision, c.Scale, precision)
		}
		return fmt.Sprintf("NUMERIC(%d,%d)", precision, c.Scale), nil
	case "float":
		return "FLOAT", nil
	case "double", "double precision", "real":
		return "DOUBLE", nil
	case "bool", "boolean":
		return "BOOLEAN", nil
	case "bit":
		width := c.Precision
		if strings.HasPrefix(decl, "bit(") && strings.HasSuffix(decl, ")") {
			n, err := strconv.ParseInt(decl[4:len(decl)-1], 10, 64)
			if err != nil {
				return "", fmt.Errorf("无效的 BIT 声明 %s", c.FormattedType)
			}
			width = n
		}
		if width == 0 {
			width = 1
		}
		if width < 1 || width > 64 {
			return "", fmt.Errorf("无效的 BIT 位宽 %d", width)
		}
		if width == 1 {
			return "BOOLEAN", nil
		}
		return fmt.Sprintf("BIT(%d)", width), nil
	case "char", "varchar", "binary", "varbinary", "enum", "set":
		if source.IsMySQLZeroLengthChar(c) {
			return "VARCHAR(1)", nil
		}
		n := source.MySQLCharLength(c)
		if kind == "enum" || kind == "set" {
			labels, err := sqlsyntax.MySQLEnumSetMembers(c.FormattedType, kind)
			if err != nil {
				return "", err
			}
			var size int
			for _, label := range labels {
				count := utf8.RuneCountInString(label)
				if kind == "enum" {
					size = max(size, count)
				} else {
					size += count
				}
			}
			if kind == "set" {
				size += len(labels) - 1
			}
			n = max(n, int64(size), 1)
			kind = "varchar"
		}
		limit := int64(60000)
		if kind == "binary" || kind == "varbinary" {
			limit = 65536
		}
		if n < 1 || n > limit {
			return "", fmt.Errorf("%s 长度 %d 超出虚谷列容量", kind, n)
		}
		if kind == "varbinary" {
			kind = "binary"
		}
		return fmt.Sprintf("%s(%d)", strings.ToUpper(kind), n), nil
	case "tinyblob", "mediumblob", "blob", "longblob":
		return "BLOB", nil
	case "tinytext", "mediumtext", "text", "longtext":
		return "CLOB", nil
	case "date", "json":
		return strings.ToUpper(kind), nil
	case "time", "datetime", "timestamp":
		if c.DateTimePrecision < 0 || c.DateTimePrecision > 6 {
			return "", fmt.Errorf("不支持的小数秒精度 %d", c.DateTimePrecision)
		}
		return fmt.Sprintf("%s(%d)", strings.ToUpper(kind), c.DateTimePrecision), nil
	case "year":
		return "INTERVAL YEAR", nil
	default:
		return "", fmt.Errorf("不支持 MySQL 类型 %s 到虚谷的转换", c.DataType)
	}
}
