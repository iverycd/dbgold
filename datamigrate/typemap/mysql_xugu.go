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

// MySQLToXugu returns the checked declaration used by both DDL and row conversion.
func MySQLToXugu(c source.ColumnInfo) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(c.DataType))
	decl := strings.ToLower(c.FormattedType)
	unsigned := strings.Contains(decl, " unsigned") || strings.HasSuffix(kind, " unsigned")
	kind = strings.TrimSuffix(kind, " unsigned")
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
		if c.Precision < 1 || c.Precision > 38 || c.Scale < 0 || c.Scale > c.Precision {
			return "", fmt.Errorf("DECIMAL(%d,%d) 超出虚谷 NUMERIC 精度（最多 38 位）", c.Precision, c.Scale)
		}
		return fmt.Sprintf("NUMERIC(%d,%d)", c.Precision, c.Scale), nil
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
		n := c.Length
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
