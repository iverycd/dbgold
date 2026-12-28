package typemap

import (
	"dbgold/datamigrate/source"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

func init() {
	Register("mysql", "mysql", MySQLToMySQL)
}

// MySQLToMySQL 同构映射:MySQL → MySQL,基本原样保留类型,补全长度/精度。
// charInLength / useNvarchar2 对 MySQL 目标无意义,保留签名以符合 Mapper 接口。
func MySQLToMySQL(col source.ColumnInfo, charInLength, useNvarchar2 bool) string {
	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	switch dt {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
		if dt == "integer" {
			return "int"
		}
		return dt
	case "float", "double", "double precision", "real":
		return mysqlFloatingDeclaration(col)
	case "decimal", "numeric":
		if col.Precision > 0 {
			return fmt.Sprintf("decimal(%d,%d)", col.Precision, col.Scale)
		}
		return "decimal"
	case "char", "varchar":
		n := source.MySQLCharLength(col)
		if n <= 0 && !source.IsMySQLZeroLengthChar(col) {
			n = 1
		}
		if dt == "char" {
			if n > mysqlCharMaxChars {
				return fmt.Sprintf("varchar(%d)", n)
			}
			return fmt.Sprintf("char(%d)", n)
		}
		if n > mysqlVarcharMaxChars {
			return "text"
		}
		return fmt.Sprintf("varchar(%d)", n)
	case "tinytext", "text", "mediumtext", "longtext":
		return dt
	case "tinyblob", "blob", "mediumblob", "longblob":
		return dt
	case "binary", "varbinary":
		n := col.Length
		if n <= 0 {
			n = 1
		}
		return fmt.Sprintf("%s(%d)", dt, n)
	case "date":
		return "date"
	case "time":
		return "time"
	case "datetime", "timestamp":
		return "datetime(6)"
	case "year":
		return "int"
	case "json":
		return "json"
	case "bit":
		// MySQL's CHARACTER_MAXIMUM_LENGTH is NULL for BIT. Its complete
		// COLUMN_TYPE (and NUMERIC_PRECISION) carries the bit count instead.
		if m := mysqlNativeBitType.FindStringSubmatch(strings.TrimSpace(col.FormattedType)); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 1 && n <= 64 {
				return fmt.Sprintf("bit(%d)", n)
			}
		}
		if col.Precision >= 1 && col.Precision <= 64 {
			return fmt.Sprintf("bit(%d)", col.Precision)
		}
		if col.Length > 0 {
			return fmt.Sprintf("bit(%d)", col.Length)
		}
		return "bit"
	case "enum", "set":
		// 原始枚举/集合定义不在 ColumnInfo 中,降级为 varchar 保值
		return "varchar(255)"
	case "geometry", "point", "linestring", "polygon":
		return "longtext"
	default:
		return dt
	}
}

var mysqlNativeBitType = regexp.MustCompile(`(?i)^bit\(([0-9]+)\)$`)
