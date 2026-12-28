package typemap

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
)

// PostgreSQL/GaussDB/SeaBox 语法兼容,共用 MySQLToPG。
func init() {
	Register("mysql", "postgres", MySQLToPG)
	Register("mysql", "gaussdb", MySQLToPG)
	Register("mysql", "seabox", MySQLToPG)
	Register("mysql", "highgo", MySQLToPG)
	Register("mysql", "vastbase", MySQLToPG)
	Register("mysql", "gbase", MySQLToPG)
	Register("mysql", "kingbase", MySQLToPG)
}

var mysqlCharDeclaration = regexp.MustCompile(`(?i)^\s*(char|varchar)\s*\(\s*([0-9]+)\s*\)\s*$`)

// MySQLToPG 将 MySQL 列的数据类型转换为 PostgreSQL 类型字符串。
// 对正长度字符列，useNvarchar2 优先于 charInLength。
func MySQLToPG(col source.ColumnInfo, charInLength, useNvarchar2 bool) string {
	if subtype, ok := source.MySQLSpatialSubtype(col.DataType); ok {
		if col.SpatialSRID != nil {
			return fmt.Sprintf("geometry(%s,%d)", subtype, *col.SpatialSRID)
		}
		if subtype == "Geometry" {
			return "geometry"
		}
		return fmt.Sprintf("geometry(%s)", subtype)
	}
	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	switch dt {
	case "tinyint", "smallint", "mediumint":
		return "int"
	case "int", "integer":
		if mysqlUnsignedColumn(col) {
			return "bigint"
		}
		return "int"
	case "bigint":
		if mysqlUnsignedColumn(col) {
			return "numeric(20,0)"
		}
		return "bigint"
	case "float":
		return "real"
	case "double", "double precision", "real":
		return "double precision"
	case "decimal", "numeric":
		if col.Precision > 0 {
			return fmt.Sprintf("decimal(%d,%d)", col.Precision, col.Scale)
		}
		return "decimal"
	case "char", "varchar":
		length := col.Length
		if length <= 0 {
			// CHARACTER_MAXIMUM_LENGTH 缺失时也会读成 0，先从 COLUMN_TYPE 恢复声明长度。
			if m := mysqlCharDeclaration.FindStringSubmatch(col.FormattedType); m != nil && strings.EqualFold(m[1], dt) {
				if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
					length = n
				}
			}
		}
		if length <= 0 {
			// PG 要求长度为正，使用变长类型避免给 MySQL 的空串补空格。
			return "varchar(1)"
		}
		if useNvarchar2 {
			return fmt.Sprintf("nvarchar2(%d)", length)
		}
		if charInLength {
			return fmt.Sprintf("%s(%d char)", dt, length)
		}
		return fmt.Sprintf("%s(%d)", dt, length)
	case "tinytext", "text", "mediumtext", "longtext":
		return "text"
	case "datetime", "timestamp":
		return "timestamp without time zone"
	case "date":
		return "date"
	case "time":
		return "time"
	case "tinyblob", "blob", "mediumblob", "longblob", "binary", "varbinary":
		return "bytea"
	case "json":
		return "jsonb"
	case "enum":
		return "varchar(255)"
	case "set":
		return "text"
	case "year":
		return "int"
	case "bit":
		return MySQLToMySQL(col, false, false)
	default:
		return dt
	}
}

func mysqlUnsignedColumn(col source.ColumnInfo) bool {
	for _, attribute := range strings.Fields(col.FormattedType) {
		if strings.EqualFold(attribute, "unsigned") {
			return true
		}
	}
	return false
}
