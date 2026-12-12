package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"dbgold/datamigrate/source"
)

// Use one physical connection for the settings, transaction and cleanup.
// A failed SET or restore must not leave a changed session in the pool.
func (w *MySQLWriter) mysqlInsertSession(ctx context.Context, native bool) (*sql.Conn, int64, func(), error) {
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return nil, 0, nil, err
	}
	var original, zone string
	var packet int64
	var foreignKeys, uniqueKeys int
	query := "SELECT @@SESSION.sql_mode,@@SESSION.max_allowed_packet"
	fields := []any{&original, &packet}
	utc := native || source.IsPGFamily(w.srcType)
	if utc {
		query += ",@@SESSION.time_zone"
		fields = append(fields, &zone)
	}
	if native {
		query += ",@@SESSION.foreign_key_checks,@@SESSION.unique_checks"
		fields = append(fields, &foreignKeys, &uniqueKeys)
	}
	if err = conn.QueryRowContext(ctx, query).Scan(fields...); err != nil {
		conn.Close()
		return nil, 0, nil, fmt.Errorf("读取 MySQL 写入会话参数: %w", err)
	}
	if packet <= 0 {
		conn.Close()
		return nil, 0, nil, fmt.Errorf("无效的 MySQL max_allowed_packet=%d", packet)
	}
	mode := original
	if native {
		// DATE/DATETIME may contain historical zero components. Keep strict
		// conversion checks, but do not reject those representable values.
		// TRADITIONAL expands to both NO_ZERO_* modes when set again.
		parts := strings.Split(mode, ",")
		kept := parts[:0]
		for _, part := range parts {
			switch strings.ToUpper(strings.TrimSpace(part)) {
			case "NO_ZERO_DATE", "NO_ZERO_IN_DATE", "TRADITIONAL":
			default:
				kept = append(kept, part)
			}
		}
		mode = strings.Join(kept, ",")
	}
	// Even if the target defaults to a permissive mode, a multi-row INSERT
	// must reject invalid values. Preserve the source-specific escape policy.
	requiredModes := []string{"STRICT_ALL_TABLES", "NO_AUTO_VALUE_ON_ZERO"}
	if w.srcType != "oracle" && w.srcType != "dameng" {
		requiredModes = append(requiredModes, "NO_BACKSLASH_ESCAPES")
	}
	for _, required := range requiredModes {
		if !strings.Contains(","+strings.ToUpper(mode)+",", ","+required+",") {
			if mode != "" {
				mode += ","
			}
			mode += required
		}
	}
	if mode == original && (!utc || zone == "+00:00") && (!native || foreignKeys == 1 && uniqueKeys == 1) {
		return conn, packet, func() { conn.Close() }, nil
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	settings := "SET SESSION sql_mode=?"
	apply, revert := []any{mode}, []any{original}
	if utc {
		settings += ", SESSION time_zone=?"
		apply = append(apply, "+00:00")
		revert = append(revert, zone)
	}
	if native {
		settings += ", SESSION foreign_key_checks=?, SESSION unique_checks=?"
		apply = append(apply, 1, 1)
		revert = append(revert, foreignKeys, uniqueKeys)
	}
	if _, err = conn.ExecContext(ctx, settings, apply...); err != nil {
		discard()
		conn.Close()
		return nil, 0, nil, fmt.Errorf("设置 MySQL 严格会话: %w", err)
	}
	restore := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(cleanup, settings, revert...); err != nil {
			discard()
		}
		conn.Close()
	}
	return conn, packet, restore, nil
}

const (
	mysqlInsertMaxRows   = 500
	mysqlInsertMaxParams = 65535
)

type mysqlInsertLayout struct {
	tuple  string
	params int
	// bind fills every placeholder for one row. On error it reports the
	// source column index, which may differ from the parameter index.
	bind func(values, row []any) (int, error)
}

// insertMySQLPage shares statement sizing, reuse and the page-level commit
// boundary. The caller owns session setup and the source-specific bindings.
func (w *MySQLWriter) insertMySQLPage(ctx context.Context, conn *sql.Conn, packet int64, table string, cols []string, rows [][]any, layout mysqlInsertLayout) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启 MySQL 表 %s 写入事务: %w", table, err)
	}
	defer tx.Rollback()

	names := make([]string, len(cols))
	for i, name := range cols {
		names[i] = w.quoteIdent(name)
	}
	prefix := "INSERT INTO " + w.qualifiedTable(table) + " (" + strings.Join(names, ", ") + ") VALUES "
	tuple := layout.tuple
	limit := min(len(rows), mysqlInsertMaxRows, mysqlInsertMaxParams/layout.params)
	// maxAllowedPacket=0 tells the Go driver to use the server's value.
	if w.clientMaxPacket > 0 {
		packet = min(packet, w.clientMaxPacket)
	}
	budget := packet * 3 / 4
	args := make([]any, 0, limit*layout.params)
	values := make([]any, layout.params)
	var stmt *sql.Stmt
	var stmtRows int
	var size int64
	flush := func(last int) error {
		count := len(args) / layout.params
		if count == 0 {
			return nil
		}
		writeErr := func(err error) error {
			if count == 1 {
				return fmt.Errorf("写入表 %s 批内第 %d 行: %w", table, last, err)
			}
			return fmt.Errorf("写入表 %s 批内第 %d–%d 行: %w", table, last-count+1, last, err)
		}
		// Reuse a full chunk's prepared statement. Keep at most one open
		// statement per transaction, even for variable-size LOB rows.
		if count != stmtRows {
			if stmt != nil {
				stmt.Close()
			}
			query := prefix + tuple + strings.Repeat(", "+tuple, count-1)
			prepared, err := prepareTargetWrite(ctx, tx, query)
			if err != nil {
				return writeErr(err)
			}
			stmt, stmtRows = prepared, count
		}
		if _, err := executeTargetWrite(ctx, stmt, args...); err != nil {
			return writeErr(err)
		}
		clear(args)
		args, size = args[:0], 0
		return nil
	}
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(row) != len(cols) {
			return fmt.Errorf("表 %s 批内第 %d 行有 %d 列，预期 %d 列", table, i+1, len(row), len(cols))
		}
		// Count SQL text plus binary bindings conservatively: per parameter
		// allow two type bytes, one null byte and up to nine length/value bytes.
		if j, err := layout.bind(values, row); err != nil {
			return fmt.Errorf("表 %s 列 %s 批内第 %d 行: %w", table, cols[j], i+1, err)
		}
		rowSize := int64(len(tuple) + 2 + 12*layout.params)
		for _, v := range values {
			switch x := v.(type) {
			case string:
				rowSize += int64(len(x))
			case []byte:
				rowSize += int64(len(x))
			case time.Time:
				// go-sql-driver/mysql encodes time.Time as a text value.
				rowSize += int64(len("2006-01-02 15:04:05.999999999"))
			}
		}
		// A single large row is sent on its own, allowing the driver to
		// stream long values. Never replay a failed write or split a page's commit.
		if size+rowSize+int64(len(prefix)+16) > budget {
			if err := flush(i); err != nil {
				return err
			}
		}
		args = append(args, values...)
		size += rowSize
		if len(args) == cap(args) || i+1 == len(rows) {
			if err := flush(i + 1); err != nil {
				return err
			}
		}
	}
	if err := commitTargetWrite(tx); err != nil {
		return fmt.Errorf("提交 MySQL 表 %s 本批 %d 行失败: %w", table, len(rows), err)
	}
	return nil
}
