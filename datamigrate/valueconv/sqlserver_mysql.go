package valueconv

import (
	"fmt"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

// SQLServerMySQL converts a SQL Server driver's value before binding it to
// MySQL. dt is the uppercase source type, including for partitioned tables.
func SQLServerMySQL(v any, dt string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch dt {
	case "UNIQUEIDENTIFIER":
		// Scanning into any yields SQL Server's mixed-endian 16-byte GUID.
		if id, ok := v.(mssql.UniqueIdentifier); ok {
			return id.String(), nil
		}
		if s, ok := v.(string); ok && !uuidPattern.MatchString(s) {
			return nil, fmt.Errorf("无效的 UNIQUEIDENTIFIER 字符串")
		}
		var id mssql.UniqueIdentifier
		if err := id.Scan(v); err != nil {
			return nil, fmt.Errorf("转换 UNIQUEIDENTIFIER: %w", err)
		}
		return id.String(), nil
	case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
		// Never pass exact decimal data through a floating-point conversion.
		switch n := v.(type) {
		case []byte:
			return string(n), nil
		case string:
			return n, nil
		default:
			return nil, fmt.Errorf("%s 需要精确十进制文本，收到 %T", dt, v)
		}
	case "BIT":
		if b, ok := v.(bool); ok {
			if b {
				return int64(1), nil
			}
			return int64(0), nil
		}
	case "CHAR", "NCHAR", "VARCHAR", "NVARCHAR", "TEXT", "NTEXT", "XML":
		if b, ok := v.([]byte); ok {
			return string(b), nil
		}
	case "DATETIMEOFFSET":
		return nil, fmt.Errorf("MySQL DATETIME 无法保留 SQL Server DATETIMEOFFSET 的时区偏移")
	case "DATE", "TIME", "DATETIME", "DATETIME2", "SMALLDATETIME":
		t, ok := v.(time.Time)
		if !ok {
			return nil, fmt.Errorf("%s 驱动值类型不支持: %T", dt, v)
		}
		if t.Nanosecond()%1000 != 0 {
			return nil, fmt.Errorf("%s 小数秒超过 MySQL 支持的 6 位精度", dt)
		}
		// SQL Server TIME has a synthetic year of 1. Formatting wall-clock
		// fields also prevents the MySQL driver from applying the DSN zone.
		if dt == "TIME" {
			return t.Format("15:04:05.000000"), nil
		}
		if t.Year() < 1000 || t.Year() > 9999 {
			return nil, fmt.Errorf("%s 日期超出 MySQL 1000..9999 范围", dt)
		}
		if dt == "DATE" {
			return t.Format("2006-01-02"), nil
		}
		return t.Format("2006-01-02 15:04:05.000000"), nil
	}
	return v, nil
}
