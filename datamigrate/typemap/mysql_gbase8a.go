package typemap

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

func init() {
	Register("mysql", "gbase8a", func(c source.ColumnInfo, _, _ bool) string {
		t, _ := MySQLToGBase8a(c)
		return t
	})
}

// MySQLToGBase8a covers the full source integer range, including values
// reserved by the GNode storage layer. The cluster's SQL parser accepts a
// wider range than a data node can actually store (V953 manual §5.1.3).
func MySQLToGBase8a(c source.ColumnInfo) (string, error) {
	kind, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(c.DataType)), " ")
	switch kind {
	case "tinyint", "bool", "boolean", "year":
		return "SMALLINT", nil
	case "smallint", "mediumint":
		return "INT", nil
	case "int", "integer":
		return "BIGINT", nil
	case "bigint":
		if strings.Contains(strings.ToLower(c.DataType+" "+c.FormattedType), "unsigned") {
			return "DECIMAL(20,0)", nil
		}
		return "DECIMAL(19,0)", nil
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
