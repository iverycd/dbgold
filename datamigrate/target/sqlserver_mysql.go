package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"dbgold/datamigrate/valueconv"
)

// Use one physical connection for the settings, transaction and cleanup.
// A failed SET or restore must not leave a changed session in the pool.
func (w *MySQLWriter) sqlServerMySQLSession(ctx context.Context) (*sql.Conn, int64, func(), error) {
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return nil, 0, nil, err
	}
	var original string
	var packet int64
	if err = conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode,@@SESSION.max_allowed_packet").Scan(&original, &packet); err != nil {
		conn.Close()
		return nil, 0, nil, fmt.Errorf("读取 MySQL 写入会话参数: %w", err)
	}
	if packet <= 0 {
		conn.Close()
		return nil, 0, nil, fmt.Errorf("无效的 MySQL max_allowed_packet=%d", packet)
	}
	mode := original
	for _, required := range []string{"STRICT_ALL_TABLES", "NO_AUTO_VALUE_ON_ZERO", "NO_BACKSLASH_ESCAPES"} {
		if !strings.Contains(","+strings.ToUpper(mode)+",", ","+required+",") {
			if mode != "" {
				mode += ","
			}
			mode += required
		}
	}
	if mode == original {
		return conn, packet, func() { conn.Close() }, nil
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	if _, err = conn.ExecContext(ctx, "SET SESSION sql_mode=?", mode); err != nil {
		discard()
		conn.Close()
		return nil, 0, nil, fmt.Errorf("设置 MySQL 严格会话: %w", err)
	}
	restore := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(cleanup, "SET SESSION sql_mode=?", original); err != nil {
			discard()
		}
		conn.Close()
	}
	return conn, packet, restore, nil
}

const (
	sqlServerMySQLMaxRows   = 500
	sqlServerMySQLMaxParams = 65535
)

func (w *MySQLWriter) copySQLServerMySQL(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if len(cols) == 0 || len(types) != len(cols) || len(cols) > sqlServerMySQLMaxParams {
		return fmt.Errorf("表 %s 的写入列数 %d 或源类型数量 %d 无效", table, len(cols), len(types))
	}
	conn, packet, restore, err := w.sqlServerMySQLSession(ctx)
	if err != nil {
		return err
	}
	defer restore()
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
	tuple := "(" + strings.Repeat("?, ", len(cols)-1) + "?)"
	limit := min(len(rows), sqlServerMySQLMaxRows, sqlServerMySQLMaxParams/len(cols))
	// maxAllowedPacket=0 tells the Go driver to use the server's value.
	if w.clientMaxPacket > 0 {
		packet = min(packet, w.clientMaxPacket)
	}
	budget := packet * 3 / 4
	args := make([]any, 0, limit*len(cols))
	values := make([]any, len(cols))
	var stmt *sql.Stmt
	var stmtRows int
	var size int64
	flush := func(last int) error {
		count := len(args) / len(cols)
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
		rowSize := int64(len(tuple) + 2 + 12*len(cols))
		for j, raw := range row {
			v, err := valueconv.SQLServerMySQL(raw, types[j])
			if err != nil {
				return fmt.Errorf("表 %s 列 %s 批内第 %d 行: %w", table, cols[j], i+1, err)
			}
			values[j] = v
			switch x := v.(type) {
			case string:
				rowSize += int64(len(x))
			case []byte:
				rowSize += int64(len(x))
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
