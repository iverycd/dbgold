package typemap

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

func init() {
	Register("sqlserver", "mysql", SQLServerToMySQL)
}

// SQLServerToMySQL is the registry adapter. Unknown SQL Server type names are
// never emitted as MySQL declarations, even when they resemble valid SQL.
func SQLServerToMySQL(col source.ColumnInfo, _, _ bool) string {
	typ, _ := SQLServerToMySQLChecked(col)
	return typ
}

// SQLServerToMySQLChecked validates declarations for both schema and data-only
// plans. The source value checks separately verify dates, offsets and 100ns
// fractions before any target table is replaced.
func SQLServerToMySQLChecked(col source.ColumnInfo) (string, error) {
	fail := func(reason string) (string, error) {
		return "", fmt.Errorf("列 %s (%s) 无法无损迁移到 MySQL，%s", col.Name, col.DataType, reason)
	}
	if col.TypeKind == "user_defined" {
		return fail("用户定义类型需要手工映射")
	}
	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	switch dt {
	case "tinyint", "smallint":
		return "smallint", nil
	case "int", "bigint", "date":
		return dt, nil
	case "char", "nchar", "varchar", "nvarchar":
		if col.Length == -1 && (dt == "varchar" || dt == "nvarchar") {
			return "longtext", nil
		}
		if col.Length < 1 || col.Length > 8000 {
			return fail("字符长度元数据无效")
		}
		// MySQL CHAR normally trims trailing spaces on retrieval. VARCHAR
		// keeps SQL Server's existing fixed-width padding intact.
		return fmt.Sprintf("varchar(%d)", col.Length), nil
	case "text", "ntext", "xml":
		return "longtext", nil
	case "image":
		return "longblob", nil
	case "varbinary", "binary":
		if col.Length == -1 && dt == "varbinary" {
			return "longblob", nil
		}
		if col.Length < 1 || col.Length > 8000 {
			return fail("二进制长度元数据无效")
		}
		if dt == "binary" && col.Length > 255 {
			dt = "varbinary"
		}
		return fmt.Sprintf("%s(%d)", dt, col.Length), nil
	case "bit":
		return "tinyint(1)", nil
	case "uniqueidentifier":
		return "char(36)", nil
	case "datetime2", "datetimeoffset", "time":
		if col.DateTimePrecision < 0 || col.DateTimePrecision > 7 {
			return fail("小数秒精度元数据无效")
		}
		if dt == "time" {
			return "time(6)", nil
		}
		fallthrough
	case "smalldatetime", "datetime":
		return "datetime(6)", nil
	case "timestamp", "rowversion":
		return "varbinary(8)", nil
	case "numeric", "decimal":
		if col.Precision < 1 || col.Precision > 38 || col.Scale < 0 || col.Scale > col.Precision || col.Scale > 30 {
			return fail(fmt.Sprintf("DECIMAL(%d,%d) 精度无效或超过 MySQL 的 30 位小数上限", col.Precision, col.Scale))
		}
		return fmt.Sprintf("decimal(%d,%d)", col.Precision, col.Scale), nil
	case "money":
		return "decimal(19,4)", nil
	case "smallmoney":
		return "decimal(10,4)", nil
	case "real":
		return "float", nil
	case "float":
		if singlePrecisionFloat(col.Precision) {
			return "float", nil
		}
		return "double", nil
	default:
		return fail("尚未支持该类型")
	}
}
