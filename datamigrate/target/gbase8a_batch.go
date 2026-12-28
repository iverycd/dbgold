package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"dbgold/datamigrate/valueconv"
	"github.com/go-sql-driver/mysql"
)

func (w *GBase8aWriter) CopyData(ctx context.Context, table string, cols, colTypes []string, rows [][]any) error {
	_, err := w.CopyGBase8aBatch(ctx, table, cols, colTypes, rows)
	return err
}

// ValidateGBase8aBatch executes the exact same bindings and packet checks as
// the writer. No connection is acquired and no target statements are run.
func (w *GBase8aWriter) ValidateGBase8aBatch(table string, cols, colTypes []string, rows [][]any) error {
	_, err := w.gbase8aBatch(context.Background(), table, cols, colTypes, rows, true, GBase8aBatchHooks{})
	return err
}

// CopyGBase8aBatch counts acknowledged, auto-committed statements, including
// the successful prefix of a page whose later statement failed.
func (w *GBase8aWriter) CopyGBase8aBatch(ctx context.Context, table string, cols, colTypes []string, rows [][]any) (int64, error) {
	return w.gbase8aBatch(ctx, table, cols, colTypes, rows, false, GBase8aBatchHooks{})
}

// GBase8aBatchHooks receives zero-based offsets into the original source
// page. A nil Skip keeps direct callers strict: no row is silently dropped.
type GBase8aBatchHooks struct {
	Skip      func(row int, columns []int) error
	Committed func(rows [][]any)
}

func (w *GBase8aWriter) CopyGBase8aBatchWithHooks(ctx context.Context, table string, cols, colTypes []string, rows [][]any, hooks GBase8aBatchHooks) (int64, error) {
	return w.gbase8aBatch(ctx, table, cols, colTypes, rows, false, hooks)
}

func (w *GBase8aWriter) gbase8aBatch(ctx context.Context, table string, cols, colTypes []string, rows [][]any, check bool, hooks GBase8aBatchHooks) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	w.mu.RLock()
	p, ok := w.plans[table]
	w.mu.RUnlock()
	if !ok || len(cols) == 0 || len(cols) != len(p.columns) || len(colTypes) != len(cols) {
		return 0, fmt.Errorf("GBase 8a 表 %s 缺少一致的预检列计划", table)
	}
	fields := make([]valueconv.GBase8aColumn, len(cols))
	quoted := make([]string, len(cols))
	seen := map[string]bool{}
	var utc bool
	for i, name := range cols {
		field, ok := p.columns[name]
		if !ok || seen[name] {
			return 0, fmt.Errorf("GBase 8a 表 %s 的写入列 %s 与预检不一致", table, name)
		}
		fields[i] = field
		quoted[i] = w.Dialect().QuoteIdent(name)
		seen[name] = true
		utc = utc || field.Kind == "TIMESTAMP"
	}
	prefix := "INSERT INTO " + w.qualified(table) + " (" + strings.Join(quoted, ", ") + ") VALUES "
	tuple := "(" + strings.Repeat("?,", len(cols)-1) + "?)"
	limit := min(mysqlInsertMaxRows, mysqlInsertMaxParams/len(cols), len(rows))
	args := make([]any, 0, limit*len(cols))
	bound := make([]any, len(cols))
	var conn *sql.Conn
	if !check {
		var err error
		var release func()
		conn, release, err = w.gbase8aSession(ctx, p.NativeAuto != "", utc)
		if err != nil {
			return 0, err
		}
		defer release()
	}
	var pending [][]any
	if hooks.Committed != nil {
		pending = make([][]any, 0, limit)
	}
	var committed int64
	var size int64
	batch := 0
	flush := func() error {
		n := len(args) / len(cols)
		if n == 0 {
			return nil
		}
		if !check {
			batch++
			query := prefix + tuple + strings.Repeat(","+tuple, n-1)
			result, err := executeTargetSQL(ctx, conn, query, args...)
			if err != nil {
				if uncertainRepairError(err) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, mysql.ErrInvalidConn) {
					return fmt.Errorf("表 %s 第 %d 批提交状态待核实，已确认 %d 行，未重试: %w", table, batch, committed, err)
				}
				return fmt.Errorf("表 %s 第 %d 批写入失败，已确认提交 %d 行: %w", table, batch, committed, err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("表 %s 第 %d 批已提交，实际行数待核实: %w", table, batch, err)
			}
			if affected < 0 {
				return fmt.Errorf("表 %s 第 %d 批已提交，实际行数待核实", table, batch)
			}
			committed += affected
			if hooks.Committed != nil && affected > 0 && affected <= int64(n) {
				hooks.Committed(pending[:affected])
				pending = pending[:0]
			}
			if affected != int64(n) {
				return fmt.Errorf("表 %s 第 %d 批预期 %d 行，实际提交 %d 行", table, batch, n, affected)
			}
			// Even with strict modes, GCluster may report conversion errors as
			// warnings. Read them before any other statement on this session.
			var level, message string
			var code int
			err = conn.QueryRowContext(ctx, "SHOW WARNINGS LIMIT 1").Scan(&level, &code, &message)
			if err == nil {
				return fmt.Errorf("表 %s 第 %d 批提交后返回 %s %d: %s", table, batch, level, code, message)
			}
			if err != sql.ErrNoRows {
				return fmt.Errorf("读取表 %s 第 %d 批写入警告失败: %w", table, batch, err)
			}
		}
		clear(args)
		args = args[:0]
		size = 0
		return nil
	}
	var overflow []int
	for i, row := range rows {
		overflow = overflow[:0]
		if err := ctx.Err(); err != nil {
			return committed, err
		}
		if len(row) != len(cols) {
			return committed, fmt.Errorf("表 %s 第 %d 行列数不符", table, i+1)
		}
		rowBytes := int64(len(tuple) + 1)
		for j, v := range row {
			// GCluster silently converts NULL to the current time even
			// under STRICT_ALL_TABLES. Do not preflight existing NOT NULL
			// constraints in selected-table mode. Guard the write itself.
			if !check && v == nil && fields[j].TimestampNullToNow {
				return committed, fmt.Errorf("表 %s 列 %s 第 %d 行的 NULL 会被目标 TIMESTAMP 改写为当前时间，已停止写入", table, cols[j], i+1)
			}
			if v != nil && fields[j].ZeroLengthChar && p.emptyTextRisk != nil {
				return committed, fmt.Errorf("表 %s 列 %s 第 %d 行无法保留空串: %w", table, cols[j], i+1, p.emptyTextRisk)
			}
			value, err := valueconv.ConvertGBase8a(v, colTypes[j], fields[j])
			if (check || hooks.Skip != nil) && errors.Is(err, valueconv.ErrGBase8aIntegerOverflow) {
				// Still validate every other cell. Only an integer range
				// failure can be accounted for by skipping this row.
				overflow = append(overflow, j)
				continue
			}
			if err != nil {
				return committed, fmt.Errorf("表 %s 列 %s 第 %d 行: %w", table, cols[j], i+1, err)
			}
			bound[j] = value
			rowBytes += gbase8aLiteralSize(value)
		}
		if len(overflow) != 0 {
			if hooks.Skip != nil {
				if err := hooks.Skip(i, overflow); err != nil {
					return committed, err
				}
			}
			continue
		}
		if rowBytes+int64(len(prefix))+5 > w.packet {
			return committed, fmt.Errorf("表 %s 第 %d 行超出 GBase 8a 写入包限制 %d 字节", table, i+1, w.packet)
		}
		if len(args) == limit*len(cols) || size+rowBytes+int64(len(prefix))+5 > w.packet {
			if err := flush(); err != nil {
				return committed, err
			}
		}
		if hooks.Committed != nil {
			pending = append(pending, row)
		}
		args = append(args, bound...)
		size += rowBytes
	}
	err := flush()
	return committed, err
}

// Account for the bytes added by MySQL text-protocol interpolation, including
// escaping the binary prefix and NULs. A naive 2*len cap rejects large LOBs
// even when their encoded form fits.
func gbase8aLiteralSize(v any) int64 {
	var n int64
	switch raw := v.(type) {
	case string:
		n = int64(len(raw) + 2)
		for i := 0; i < len(raw); i++ {
			if gbase8aEscape(raw[i]) {
				n++
			}
		}
	case []byte:
		n = int64(len(raw) + 9)
		for _, b := range raw {
			if gbase8aEscape(b) {
				n++
			}
		}
	case nil:
		return 4
	default:
		return 32
	}
	return n
}

func gbase8aEscape(c byte) bool {
	switch c {
	case 0, '\r', '\n', 26, '\'', '"', '\\':
		return true
	}
	return false
}

func (w *GBase8aWriter) gbase8aSession(ctx context.Context, auto, utc bool) (*sql.Conn, func(), error) {
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	release := func() { _ = conn.Close() }
	if !auto && !utc {
		return conn, release, nil
	}
	// Never change GLOBAL, never leak overrides through the shared pool.
	var restoreAuto bool
	var zone string
	release = func() {
		defer conn.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var restoreErr error
		if zone != "" {
			_, restoreErr = conn.ExecContext(cleanup, "SET SESSION time_zone=?", zone)
		}
		if restoreErr == nil && restoreAuto {
			_, restoreErr = conn.ExecContext(cleanup, "SET SESSION _gbase_auto_increment_allow_insert=0")
		}
		if restoreErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}
	if auto {
		var initial int
		if err = conn.QueryRowContext(ctx, "SELECT @@SESSION._gbase_auto_increment_allow_insert").Scan(&initial); err == nil && initial == 0 {
			restoreAuto = true
			_, err = conn.ExecContext(ctx, "SET SESSION _gbase_auto_increment_allow_insert=1")
		}
	}
	if err == nil && utc {
		if err = conn.QueryRowContext(ctx, "SELECT @@SESSION.time_zone").Scan(&zone); err == nil {
			_, err = conn.ExecContext(ctx, "SET SESSION time_zone='+00:00'")
		}
	}
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("GBase 8a 写入会话准备失败: %w", err)
	}
	return conn, release, nil
}
