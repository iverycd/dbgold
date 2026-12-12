package datamigrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"time"
)

// A qualified SHOW CREATE can otherwise omit identifiers and table options,
// or emit literals using a different timezone and escaping than the replay.
// Restore the private session before it can be reused by another job.
func nativeShowCreate(ctx context.Context, db *sql.DB, schema, table string) (string, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var mode, tz string
	var quote int
	if err = conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.sql_quote_show_create, @@SESSION.time_zone").Scan(&mode, &quote, &tz); err != nil {
		return "", err
	}
	if mode != "" || quote != 1 || tz != "+00:00" {
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, e := conn.ExecContext(cleanup, "SET SESSION sql_mode=?, SESSION sql_quote_show_create=?, SESSION time_zone=?", mode, quote, tz); e != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		if _, err = conn.ExecContext(ctx, "SET SESSION sql_mode='', SESSION sql_quote_show_create=1, SESSION time_zone='+00:00'"); err != nil {
			return "", err
		}
	}
	var name, ddl string
	if err = conn.QueryRowContext(ctx, "SHOW CREATE TABLE "+nativeDDLQualified(schema, table)).Scan(&name, &ddl); err != nil {
		return "", err
	}
	if name != table {
		return "", fmt.Errorf("SHOW CREATE 返回表 %q 与计划表 %q 不一致", name, table)
	}
	return ddl, nil
}
