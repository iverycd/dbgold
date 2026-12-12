package validation

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"
)

type nativeMySQLKey struct{}

// WithNativeMySQL confines native representations to MySQL-to-MySQL checks.
// In particular, a spatial value cannot be compared as bytes across dialects.
func WithNativeMySQL(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeMySQLKey{}, true)
}

func NativeMySQLEnabled(ctx context.Context) bool {
	return ctx.Value(nativeMySQLKey{}) == true
}

// MySQLReadUTC ensures TIMESTAMP values denote the same instant on each side,
// including ambiguous local times during DST transitions. The caller owns conn.
func MySQLReadUTC(ctx context.Context, conn *sql.Conn) (func(), error) {
	var zone string
	if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.time_zone").Scan(&zone); err != nil {
		return nil, fmt.Errorf("读取 MySQL 会话时区: %w", err)
	}
	if zone == "+00:00" {
		return func() {}, nil
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	if _, err := conn.ExecContext(ctx, "SET SESSION time_zone='+00:00'"); err != nil {
		discard()
		return nil, fmt.Errorf("设置 MySQL 读取会话时区: %w", err)
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(cleanup, "SET SESSION time_zone=?", zone); err != nil {
			discard()
		}
	}, nil
}

// MySQLSpatialProjection emits a four-byte big-endian SRID and the server's
// standard WKB, never the engine's internal geometry format. NULL stays NULL.
func MySQLSpatialProjection(quoted string) string {
	return "CONCAT(UNHEX(LPAD(HEX(ST_SRID(" + quoted + ")),8,'0')),ST_AsBinary(" + quoted + "))"
}

func nativeMySQLBinaryType(t string) bool {
	switch strings.ToLower(t) {
	case "geometry", "point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geomcollection", "geometrycollection", "enum", "set":
		return true
	}
	return false
}

func nativeMySQLProjection(c Column) (string, error) {
	q := QuoteValidationIdent("mysql", c.Name)
	switch strings.ToLower(c.DatabaseType) {
	case "enum", "set":
		// The invalid ENUM ordinal 0 and an explicitly declared empty label
		// have identical displayed text. Compare both ordinal and label.
		return "CONCAT(CAST(" + q + " AS UNSIGNED),X'00'," + q + ")", nil
	default:
		if nativeMySQLBinaryType(c.DatabaseType) {
			return MySQLSpatialProjection(q), nil
		}
		return ValidationProjection("mysql", c)
	}
}
