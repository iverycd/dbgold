package typemap

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

func init() {
	for _, product := range []string{"mysql", "oracle", "postgres"} {
		Register(product, "gbase8a", func(c source.ColumnInfo, _, _ bool) string {
			column, err := source.GBase8aStaticColumn(product, c)
			if err != nil {
				return ""
			}
			t, _ := MySQLToGBase8a(column)
			return t
		})
	}
}

// GBase8aIntegerLimit returns the maximum absolute value GNode can store.
// The SQL parser accepts a wider range (V953 manual §5.1.3).
// Zero denotes a non-integer target.
func GBase8aIntegerLimit(kind string) int64 {
	switch kind {
	case "TINYINT":
		return 127
	case "SMALLINT":
		return 32767
	case "INT":
		return 2147483647
	case "BIGINT":
		return 9223372036854775806
	}
	return 0
}

// MySQLGBase8aIntegerType maps only integer sources. Display width,
// UNSIGNED and ZEROFILL do not change the target's storage type.
func MySQLGBase8aIntegerType(src string) string {
	kind := strings.TrimSpace(src)
	if i := strings.IndexAny(kind, "( \t"); i >= 0 {
		kind = kind[:i]
	}
	kind = strings.ToUpper(kind)
	switch kind {
	case "TINYINT", "SMALLINT", "INT", "BIGINT":
		return kind
	case "MEDIUMINT", "INTEGER":
		return "INT"
	}
	return ""
}

func MySQLToGBase8a(c source.ColumnInfo) (string, error) {
	if t := MySQLGBase8aIntegerType(c.DataType); t != "" {
		return t, nil
	}
	kind, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(c.DataType)), " ")
	switch kind {
	case "bool", "boolean", "year":
		return "SMALLINT", nil
	case "bit":
		return "DECIMAL(20,0)", nil
	case "decimal", "numeric", "dec", "fixed":
		if c.Precision < 1 || c.Precision > 65 || c.Scale < 0 || c.Scale > 30 || c.Scale > c.Precision {
			return "", fmt.Errorf("无法无损保留 DECIMAL(%d,%d)", c.Precision, c.Scale)
		}
		return fmt.Sprintf("DECIMAL(%d,%d)", c.Precision, c.Scale), nil
	case "float", "double", "real":
		// GNode rejects subnormal FLOAT values and the largest float32,
		// whereas DOUBLE can store the complete finite float32 domain.
		return "DOUBLE", nil
	case "date", "datetime", "time", "timestamp":
		if c.DateTimePrecision < 0 || c.DateTimePrecision > 6 {
			return "", fmt.Errorf("无效的小数秒精度 %d", c.DateTimePrecision)
		}
		// Source is read in UTC. Avoid the target's optional TIMESTAMP precision.
		if kind == "timestamp" {
			return "DATETIME", nil
		}
		return strings.ToUpper(kind), nil
	case "char", "varchar", "enum", "set":
		c.Length = source.MySQLCharLength(c)
		// Bound by the smaller utf8mb4 character limits, so a target can
		// never silently turn an oversized VARCHAR into a different type.
		switch {
		case c.Length < 0:
			return "", fmt.Errorf("不支持负数列长度 %d", c.Length)
		case c.Length == 0 && (kind == "enum" || kind == "set"):
			return "LONGTEXT", nil
		case c.Length <= 8191:
			return fmt.Sprintf("VARCHAR(%d)", max(1, c.Length)), nil
		default:
			return "LONGTEXT", nil
		}
	case "tinytext":
		return "TEXT", nil
	case "text", "mediumtext", "longtext", "json":
		return "LONGTEXT", nil
	case "tinyblob":
		return "BLOB", nil
	case "binary", "varbinary":
		if c.Length > 0 && c.Length <= 32767 {
			return "BLOB", nil
		}
		return "LONGBLOB", nil
	case "blob", "mediumblob", "longblob", "geometry", "geometrycollection", "point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon":
		return "LONGBLOB", nil
	default:
		return "", fmt.Errorf("MySQL 类型 %q 无法无损转换到 GBase 8a", c.DataType)
	}
}
