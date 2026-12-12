package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/validation"
)

// NativeMySQLTypePrefix marks values produced by the native projection. The
// generic MySQL source has different BIT and geometry conversion rules.
const NativeMySQLTypePrefix = "mysql-native:"

// NativeMySQLWriteColumns returns a private slice suitable for recovery too.
// DEFAULT_GENERATED denotes a default expression, not a computed column.
// Invisible non-generated columns must be copied explicitly.
func NativeMySQLWriteColumns(cols []ColumnInfo) []ColumnInfo {
	return slices.DeleteFunc(slices.Clone(cols), func(c ColumnInfo) bool {
		extra := strings.ToUpper(c.Extra)
		return c.Generated != "" || strings.Contains(extra, "VIRTUAL GENERATED") || strings.Contains(extra, "STORED GENERATED")
	})
}

func nativeMySQLProjection(col ColumnInfo) string {
	q := mysqlOracleIdent(col.Name)
	var expr string
	switch strings.ToLower(col.DataType) {
	case "date", "time", "datetime", "timestamp":
		// Avoid the driver's parseTime normalization of partial zero dates.
		expr = "CAST(" + q + " AS CHAR)"
	case "enum", "set", "bit":
		// Numeric bindings also preserve SETs with comma-containing labels
		// and BIT(64) with its high bit set.
		expr = "CAST(" + q + " AS UNSIGNED)"
	default:
		if _, spatial := MySQLSpatialSubtype(col.DataType); !spatial {
			return q
		}
		expr = validation.MySQLSpatialProjection(q)
	}
	return expr + " AS " + q
}

// StreamNativeMySQLRows uses a prepared SELECT for binary FLOAT/DOUBLE and
// preserves text, decimal and binary payloads including embedded zero bytes.
// Both strategies use identical projections, time zone and bounded batches.
func (r *MySQLReader) StreamNativeMySQLRows(ctx context.Context, table string, cols []ColumnInfo, strategy string, pageSize int, consume func([]string, []string, [][]any) error) error {
	if pageSize <= 0 || consume == nil || r.snapshotTx != nil {
		return fmt.Errorf("表 %s 的 MySQL 同构读取参数或事务状态无效", table)
	}
	cols = NativeMySQLWriteColumns(cols)
	if len(cols) == 0 {
		return fmt.Errorf("表 %s 缺少可写入列", table)
	}
	types := make([]string, len(cols))
	exprs := make([]string, len(cols))
	for i, col := range cols {
		types[i] = NativeMySQLTypePrefix + strings.ToLower(col.DataType)
		exprs[i] = nativeMySQLProjection(col)
	}
	query := "SELECT " + strings.Join(exprs, ",") + " FROM " + mysqlOracleIdent(r.dbName) + "." + mysqlOracleIdent(table)
	paged := false
	switch strategy {
	case "", "stream":
	case "offset":
		keys, err := r.GetPrimaryKey(ctx, table)
		if err != nil {
			return fmt.Errorf("读取表 %s 的分页主键: %w", table, err)
		}
		// Never page an unordered result. Duplicate and NULL rows on a
		// keyless table must come from a single result set.
		if len(keys) != 0 {
			paged = true
			for i, key := range keys {
				// Qualify the original column, not a projected alias (ENUM etc).
				keys[i] = mysqlOracleIdent(table) + "." + mysqlOracleIdent(key)
			}
			query += " ORDER BY " + strings.Join(keys, ",") + " LIMIT ? OFFSET ?"
		}
	default:
		return fmt.Errorf("未知 MySQL 读取策略 %q", strategy)
	}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	restore, err := validation.MySQLReadUTC(ctx, conn)
	if err != nil {
		return err
	}
	defer restore()
	stmt, err := conn.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	var offset int64
	for {
		var args []any
		if paged {
			args = []any{pageSize, offset}
		}
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return err
		}
		before := offset
		err = readNativeMySQLRows(ctx, rows, cols, types, pageSize, func(names, types []string, batch [][]any) error {
			offset += int64(len(batch))
			return consume(names, types, batch)
		})
		if err != nil || !paged || offset-before < int64(pageSize) {
			return err
		}
	}
}

func readNativeMySQLRows(ctx context.Context, rows *sql.Rows, cols []ColumnInfo, types []string, size int, consume func([]string, []string, [][]any) error) error {
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return err
	}
	if len(names) != len(cols) {
		return fmt.Errorf("MySQL 读取列数 %d 与计划 %d 不一致", len(names), len(cols))
	}
	for i, c := range cols {
		if c.Name != names[i] {
			return fmt.Errorf("MySQL 第 %d 列与计划不一致，预期 %s，读取 %s", i+1, c.Name, names[i])
		}
	}
	return streamSQLBatches(ctx, rows, size, types, streamRowFormat{emptyNilBytes: true, maxBatchBytes: 8 << 20}, nil, consume)
}
