package typemap

import (
	"fmt"

	"dbgold/datamigrate/source"
)

func init() {
	for _, product := range []string{"postgres", "gaussdb", "highgo", "vastbase", "gbase", "seabox", "kingbase"} {
		Register(product, "xugu", func(c source.ColumnInfo, _, _ bool) string {
			t, _ := PGToXugu(c)
			return t
		})
	}
}

// PGToXugu returns the same native declaration for creation, append checks and
// value binding. The caller resolves unconstrained numerics before conversion.
func PGToXugu(c source.ColumnInfo) (string, error) {
	if c.TypeKind != "" && c.TypeKind != "b" || c.TypeSchema != "" && c.TypeSchema != "pg_catalog" && c.TypeSchema != "sys_catalog" {
		return "", fmt.Errorf("虚谷不能自动映射 PG 用户定义类型 %s.%s", c.TypeSchema, c.DataType)
	}
	kind := PGOracleBaseType(c.DataType)
	switch kind {
	case "int2":
		return "SMALLINT", nil
	case "int4":
		return "INTEGER", nil
	case "int8":
		return "BIGINT", nil
	case "float4":
		return "FLOAT", nil
	case "float8":
		return "DOUBLE", nil
	case "numeric":
		if c.Precision < 1 || c.Precision > xuguNumericMaxPrecision || c.Scale < 0 || c.Scale > c.Precision {
			return "", fmt.Errorf("PG NUMERIC(%d,%d) 缺少可无损表示的虚谷定点精度", c.Precision, c.Scale)
		}
		return fmt.Sprintf("NUMERIC(%d,%d)", c.Precision, c.Scale), nil
	case "bool":
		return "BOOLEAN", nil
	case "bit", "varbit":
		if c.Length < 1 || c.Length > 60000 {
			return "", fmt.Errorf("源 %s 未限制位宽或超过虚谷 60000 位上限，无法保留列值域", c.DataType)
		}
		if kind == "varbit" {
			return fmt.Sprintf("VARBIT(%d)", c.Length), nil
		}
		return fmt.Sprintf("BIT(%d)", c.Length), nil
	case "varchar", "bpchar":
		if kind == "varchar" && c.Length <= 0 {
			return "CLOB", nil
		}
		if c.Length <= 0 || c.Length > 60000 {
			return "", fmt.Errorf("字符长度 %d 无法映射到虚谷 %s", c.Length, kind)
		}
		if kind == "bpchar" {
			return fmt.Sprintf("CHAR(%d)", c.Length), nil
		}
		return fmt.Sprintf("VARCHAR(%d)", c.Length), nil
	case "text":
		return "CLOB", nil
	case "bytea":
		return "BLOB", nil
	case "json", "jsonb":
		return "JSON", nil
	case "uuid":
		return "CHAR(36)", nil
	case "date":
		return "DATE", nil
	case "timestamp", "timestamptz", "time", "timetz", "time without time zone", "time with time zone":
		if c.DateTimePrecision < 0 || c.DateTimePrecision > 6 {
			return "", fmt.Errorf("PG 时间精度 %d 超出虚谷列容量", c.DateTimePrecision)
		}
		t := "TIME"
		if kind == "timestamp" || kind == "timestamptz" {
			t = "DATETIME"
		}
		t = fmt.Sprintf("%s(%d)", t, c.DateTimePrecision)
		if kind == "timestamptz" || kind == "timetz" || kind == "time with time zone" {
			t += " WITH TIME ZONE"
		}
		return t, nil
	}
	return "", fmt.Errorf("不支持 PG 类型 %q 到虚谷的转换", c.DataType)
}
