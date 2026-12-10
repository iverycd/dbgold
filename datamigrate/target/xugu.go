package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
	xg "gitee.com/XuguDB/go-xugu-driver"
)

type xuguWriteConnector struct{ driver.Connector }

func (c xuguWriteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// The writer emits double-quoted identifiers, which the MySQL compatibility
	// mode treats as strings. Set native mode on each physical connection before
	// applying the settings that preserve empty strings and zeroes in writes.
	ex := conn.(driver.ExecerContext)
	for _, q := range []string{
		"SET COMPATIBLE_MODE TO 'NONE'",
		"SET CHAR_SET TO UTF8",
		"SET NULL NULL",
		"SET IDENTITY_MODE TO DEFAULT_IDENTITY_MODE",
	} {
		if _, err = ex.ExecContext(ctx, q, nil); err != nil {
			conn.Close()
			return nil, fmt.Errorf("虚谷迁移会话初始化失败（%s）: %w", q, err)
		}
	}
	return conn, nil
}

type xuguColumn struct {
	source       source.ColumnInfo
	mapped       string
	enumLabels   []string
	pg           bool
	identityNext int64
	identityKey  string
}

type XuguWriter struct {
	db                *sql.DB
	schema            string
	mu                sync.RWMutex
	tables            map[string]map[string]xuguColumn
	temporalPrecision sync.Map
}

// Xugu limits the number of bound parameters in each SQL command.
const xuguMaxSQLParameters = 2047

// MySQLXuguTransactionLimit returns the server's DML row limit per transaction.
// Zero means the server does not impose a limit.
func (w *XuguWriter) MySQLXuguTransactionLimit(ctx context.Context) (int, error) {
	var limit int
	if err := w.db.QueryRowContext(ctx, "SHOW max_trans_modify").Scan(&limit); err != nil {
		return 0, fmt.Errorf("读取虚谷 max_trans_modify: %w", err)
	}
	if limit < 0 {
		return 0, fmt.Errorf("虚谷 max_trans_modify 返回无效值 %d", limit)
	}
	return limit, nil
}

func NewXuguWriter(dsn, schema string, pool ConnPoolConfig) (*XuguWriter, error) {
	base, err := (&xg.Driver{}).OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(xuguWriteConnector{base})
	pool.applyTo(db)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return initXuguWriter(ctx, db, schema)
}

func initXuguWriter(ctx context.Context, db *sql.DB, schema string) (*XuguWriter, error) {
	err := db.PingContext(ctx)
	if err == nil {
		if schema == "" {
			err = db.QueryRowContext(ctx, "SHOW CURRENT SCHEMA").Scan(&schema)
		} else {
			err = db.QueryRowContext(ctx, "SELECT SCHEMA_NAME FROM ALL_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=?", schema).Scan(&schema)
			if err == sql.ErrNoRows {
				err = fmt.Errorf("虚谷目标模式 %q 不存在或不可见", schema)
			}
		}
	}
	if err != nil || schema == "" {
		db.Close()
		if err == nil {
			err = fmt.Errorf("虚谷未返回当前模式")
		}
		return nil, err
	}
	return &XuguWriter{db: db, schema: schema}, nil
}
func (*XuguWriter) DBType() string            { return "xugu" }
func (*XuguWriter) Dialect() dialect.Dialect  { return dialect.NewXugu() }
func (w *XuguWriter) EffectiveSchema() string { return w.schema }
func (w *XuguWriter) Close() error            { return w.db.Close() }
func (w *XuguWriter) PoolStats() sql.DBStats  { return w.db.Stats() }

func (w *XuguWriter) SchemaExists(ctx context.Context, schema string) (bool, error) {
	var n int
	err := w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ALL_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=?", schema).Scan(&n)
	return n > 0, err
}
func (w *XuguWriter) CountRows(ctx context.Context, table string) (int64, error) {
	var n int64
	err := w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+w.Dialect().QualifyTable(w.schema, table)).Scan(&n)
	return n, err
}
func (*XuguWriter) ChangeOwner(context.Context, string, string, string) error {
	return fmt.Errorf("虚谷迁移不支持更改对象属主")
}
func (*XuguWriter) AlterDistribute(context.Context, string, []string) error { return nil }
func (*XuguWriter) CreateSequence(context.Context, source.SequenceInfo, string) error {
	return fmt.Errorf("虚谷自增列需在建表时定义 IDENTITY")
}
func (w *XuguWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	if len(stmts) == 0 {
		return fmt.Errorf("缺少虚谷建表语句")
	}
	return w.execStatements(ctx, stmts)
}
func (w *XuguWriter) execStatements(ctx context.Context, stmts []dialect.Statement) error {
	// Validate the full batch before an initial DROP can change the target.
	for _, s := range stmts {
		if !utf8.ValidString(s.SQL) {
			return fmt.Errorf("虚谷对象定义含有无效 UTF-8 字符")
		}
	}
	for _, s := range stmts {
		if _, err := execObserved(ctx, w.db, s.SQL); err != nil {
			return err
		}
	}
	return nil
}
func (w *XuguWriter) CreateIndex(ctx context.Context, i source.IndexInfo) error {
	stmts := w.Dialect().IndexStatements(w.schema, i)
	if len(stmts) == 0 {
		return fmt.Errorf("索引 %s 的定义无法等价迁移到虚谷", i.IndexName)
	}
	if !i.IsPrimary && (i.PG == nil || i.PG.ConstraintType != "u") && len(stmts) == 1 {
		return w.createXuguIndex(ctx, stmts[0].SQL, i)
	}
	return w.execStatements(ctx, stmts)
}
func (w *XuguWriter) CreateForeignKey(ctx context.Context, f source.FKInfo) error {
	stmts := w.Dialect().ForeignKeyStatements(w.schema, f)
	if len(stmts) == 0 {
		return fmt.Errorf("外键 %s 的定义无法等价迁移到虚谷", f.ConstraintName)
	}
	return w.execStatements(ctx, stmts)
}
func (w *XuguWriter) CreateView(ctx context.Context, v source.ViewInfo) error {
	stmts := w.Dialect().ViewStatements(w.schema, v)
	if len(stmts) == 0 {
		return fmt.Errorf("视图 %s 的定义不可用: %s", v.ViewName, v.Unsupported)
	}
	return w.execStatements(ctx, stmts)
}
func (w *XuguWriter) CreateComment(ctx context.Context, c source.CommentInfo) error {
	stmts := w.Dialect().CommentStatements(w.schema, c)
	if len(stmts) == 0 {
		return fmt.Errorf("表 %s 的注释无法写入虚谷文本字面量", c.TableName)
	}
	return w.execStatements(ctx, stmts)
}

// PrepareMySQLXugu records type/width independently of the MySQL wire metadata,
// which identifies BIT(1) and BIT(64) by the same database type name.
func (w *XuguWriter) PrepareMySQLXugu(ctx context.Context, info *source.TableDDLInfo, name dialect.NameFunc, dataOnly bool) error {
	return w.prepareXuguTable(ctx, info, name, dataOnly, false)
}

func (w *XuguWriter) PreparePGXugu(ctx context.Context, info *source.TableDDLInfo, name dialect.NameFunc, dataOnly bool) error {
	return w.prepareXuguTable(ctx, info, name, dataOnly, true)
}

func (w *XuguWriter) prepareXuguTable(ctx context.Context, info *source.TableDDLInfo, name dialect.NameFunc, dataOnly, pg bool) error {
	if info == nil || len(info.Columns) == 0 {
		return fmt.Errorf("缺少虚谷迁移源表列定义")
	}
	if name == nil {
		name = func(s string) string { return s }
	}
	table := name(info.TableName)
	cols := make(map[string]xuguColumn, len(info.Columns))
	declare, mapType := dialect.XuguColumnDeclaration, typemap.MySQLToXugu
	if pg {
		declare, mapType = dialect.PGXuguColumnDeclaration, typemap.PGToXugu
	}
	for _, c := range info.Columns {
		dst := name(c.Name)
		if !pg || !dataOnly {
			if _, err := declare(c, dst); err != nil {
				return fmt.Errorf("表 %s 列 %s: %w", table, dst, err)
			}
		}
		if _, ok := cols[dst]; ok {
			return fmt.Errorf("表 %s 目标列名 %s 冲突", table, dst)
		}
		mapped, err := mapType(c)
		if err != nil {
			return err
		}
		if c.DateTimePrecision > 3 && (strings.HasPrefix(mapped, "TIME(") || strings.HasPrefix(mapped, "DATETIME(") || strings.HasPrefix(mapped, "TIMESTAMP(")) {
			if err := w.checkXuguTimePrecision(ctx, c, mapped); err != nil {
				return fmt.Errorf("表 %s 列 %s: %w", table, dst, err)
			}
		}
		col := xuguColumn{source: c, mapped: mapped, pg: pg}
		if pg && c.XuguIdentityKeyName != "" {
			col.identityKey = name(c.XuguIdentityKeyName)
		}
		if pg && c.XuguIdentityNext != "" {
			col.identityNext, err = strconv.ParseInt(c.XuguIdentityNext, 10, 64)
			if err != nil || col.identityNext <= 0 {
				return fmt.Errorf("表 %s 列 %s 的虚谷 IDENTITY 续号无效", table, dst)
			}
		}
		if !pg && strings.EqualFold(c.DataType, "enum") {
			col.enumLabels, err = sqlsyntax.MySQLEnumSetMembers(c.FormattedType, "enum")
			if err != nil {
				return err
			}
		}
		cols[dst] = col
	}
	if dataOnly {
		if err := w.checkXuguColumns(ctx, table, cols); err != nil {
			return err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tables == nil {
		w.tables = map[string]map[string]xuguColumn{}
	}
	w.tables[table] = cols
	return nil
}

// V12 accepts declarations up to (6), even on kernels whose temporal storage
// or conversion only distinguishes milliseconds. Compare values on the server
// because the Go driver's temporal result codec itself formats milliseconds.
func (w *XuguWriter) checkXuguTimePrecision(ctx context.Context, c source.ColumnInfo, mapped string) error {
	if _, ok := w.temporalPrecision.Load(mapped); ok {
		return nil
	}
	prefix := "2001-02-03 01:02:03."
	if strings.HasPrefix(mapped, "TIME(") {
		prefix = "01:02:03."
	}
	prefix += strings.Repeat("1", int(c.DateTimePrecision-1))
	q := "SELECT CASE WHEN CAST(? AS " + mapped + ") <> CAST(? AS " + mapped + ") THEN 1 ELSE 0 END FROM DUAL"
	suffix := ""
	if strings.HasSuffix(mapped, " WITH TIME ZONE") {
		suffix = "+00:00"
	}
	var distinct int
	if err := w.db.QueryRowContext(ctx, q, prefix+"1"+suffix, prefix+"2"+suffix).Scan(&distinct); err != nil {
		return fmt.Errorf("检查 %s 小数秒精度: %w", mapped, err)
	}
	if distinct != 1 {
		return fmt.Errorf("虚谷实例不能区分 %s 的最小小数秒单位", mapped)
	}
	w.temporalPrecision.Store(mapped, true)
	return nil
}

func (w *XuguWriter) CopyData(ctx context.Context, table string, columns, _ []string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	w.mu.RLock()
	plan := w.tables[table]
	w.mu.RUnlock()
	if len(columns) == 0 || len(columns) != len(plan) {
		return fmt.Errorf("虚谷表 %s 缺少完整的写入列定义", table)
	}
	if len(columns) > xuguMaxSQLParameters {
		return fmt.Errorf("虚谷表 %s 的列数 %d 超出单条 SQL 参数上限 %d", table, len(columns), xuguMaxSQLParameters)
	}
	mapped := make([]xuguColumn, len(columns))
	names := make([]string, len(columns))
	seen := map[string]bool{}
	for i, n := range columns {
		c, ok := plan[n]
		if !ok || seen[n] {
			return fmt.Errorf("虚谷表 %s 写入列 %s 与源元数据不一致", table, n)
		}
		seen[n] = true
		mapped[i] = c
		names[i] = w.Dialect().QuoteIdent(n)
	}
	header := "INSERT INTO " + w.Dialect().QualifyTable(w.schema, table) + " (" + strings.Join(names, ", ") + ") VALUES "
	if !utf8.ValidString(header) {
		return fmt.Errorf("表 %s 的写入标识符含有无效 UTF-8 字符", table)
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("启动虚谷表 %s 写入事务: %w", table, err)
	}
	defer tx.Rollback()
	// Each row can bind at most one parameter per column. The transaction
	// spans the full input page even when it requires multiple SQL commands.
	batchSize := min(128, xuguMaxSQLParameters/len(columns))
	for first := 0; first < len(rows); {
		if err := ctx.Err(); err != nil {
			return err
		}
		var values []string
		var args []any
		size := 0
		start := first
		for first < len(rows) && len(values) < batchSize && size < 4<<20 {
			row := rows[first]
			if len(row) != len(columns) {
				return fmt.Errorf("表 %s 第 %d 行列数不匹配", table, first+1)
			}
			placeholders := make([]string, len(row))
			for j, raw := range row {
				c := mapped[j]
				ordinal, hasOrdinal := raw.(source.MySQLXuguEnumOrdinal)
				if hasOrdinal {
					if ordinal <= 0 || int64(ordinal) > int64(len(c.enumLabels)) {
						return fmt.Errorf("表 %s 列 %s 第 %d 行含未定义 ENUM 序号 %d", table, columns[j], first+1, ordinal)
					}
					raw = c.enumLabels[ordinal-1]
				}
				convert := valueconv.MySQLXuguValue
				if c.pg {
					convert = valueconv.PGXuguValue
				}
				val, err := convert(c.source, c.mapped, raw)
				if err != nil {
					return fmt.Errorf("表 %s 列 %s 第 %d 行: %w", table, columns[j], first+1, err)
				}
				if c.identityNext > 0 {
					n, ok := val.(int64)
					if !ok || n >= c.identityNext {
						return fmt.Errorf("表 %s 列 %s 第 %d 行的自增值已达到预检续号或为 NULL，请重新预检", table, columns[j], first+1)
					}
				}
				if s, ok := val.(string); ok && !hasOrdinal && c.enumLabels != nil && !slices.Contains(c.enumLabels, s) {
					return fmt.Errorf("表 %s 列 %s 第 %d 行含未定义 ENUM 值", table, columns[j], first+1)
				}
				// The driver encodes empty text and binary binds as one NUL octet.
				// Use the native empty literals and a dedicated literal for packed bits.
				switch v := val.(type) {
				case valueconv.XuguBits:
					size += len(v)
					placeholders[j] = "B'" + string(v) + "'"
					continue
				case string:
					if v == "" {
						placeholders[j] = "''"
						continue
					}
					size += len(v)
				case []byte:
					if len(v) == 0 {
						placeholders[j] = "X''"
						continue
					}
					size += len(v)
				}
				placeholders[j] = "?"
				args = append(args, val)
			}
			values = append(values, "("+strings.Join(placeholders, ",")+")")
			first++
		}
		if _, err := executeTargetSQL(ctx, tx, header+strings.Join(values, ","), args...); err != nil {
			var serverErr *xg.ServerError
			if errors.As(err, &serverErr) && serverErr != nil && serverErr.Code == "E14024" {
				err = fmt.Errorf("本批 %d 行未提交。重试前请核对已提交的数据，并调低每批行数或确认目标库 max_trans_modify: %w", len(rows), err)
			}
			return fmt.Errorf("写入虚谷表 %s 第 %d–%d 行（%d 个绑定参数）: %w", table, start+1, first, len(args), err)
		}
	}
	if err := commitTargetWrite(tx); err != nil {
		if failure.IsTaskError(err) {
			return fmt.Errorf("虚谷表 %s 写入事务提交结果未知（本批 %d 行）: %w", table, len(rows), err)
		}
		return fmt.Errorf("提交虚谷表 %s 写入事务失败: %w", table, err)
	}
	return nil
}
