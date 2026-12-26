// datamigrate/target/gaussdb.go
package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	_ "gitee.com/opengauss/openGauss-connector-go-pq"
)

// GaussDBWriter 实现 Writer 接口，写入到 GaussDB 数据库
// GaussDB 与 PostgreSQL 语法完全兼容，仅驱动不同
type GaussDBWriter struct {
	pgFamilyCatalog
	db        *sql.DB
	schema    string
	srcType   string
	valueConv valueconv.CheckedValueConverter
	dia       dialect.Dialect
}

// SetSourceType 由 Migrator 注入源库类型(reader.DBType())。
func (w *GaussDBWriter) SetSourceType(srcType string) { w.srcType = srcType }

// Dialect 返回 GaussDB 方言。
func (w *GaussDBWriter) Dialect() dialect.Dialect { return w.dia }

// NewGaussDB 创建并连接 GaussDB Writer
// dsn 格式：host=... port=... user=... password=... dbname=... sslmode=disable
// schema 为空时使用连接默认 search_path
func NewGaussDB(dsn, schema string, pool ConnPoolConfig) (*GaussDBWriter, error) {
	db, err := sql.Open("opengauss", dsn)
	if err != nil {
		return nil, err
	}
	pool.applyTo(db)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	return &GaussDBWriter{db: db, schema: schema, valueConv: valueconv.NewPostgres(), dia: dialect.NewPostgres("gaussdb")}, nil
}

// qualifiedTable 返回带 schema 前缀的表名，schema 为空时直接返回表名
func (w *GaussDBWriter) qualifiedTable(table string) string {
	return dialect.NewPostgres("gaussdb").QualifyTable(w.schema, table)
}

func (w *GaussDBWriter) Close() error   { return w.db.Close() }
func (w *GaussDBWriter) DBType() string { return "gaussdb" }

func (w *GaussDBWriter) PoolStats() sql.DBStats { return w.db.Stats() }

func (w *GaussDBWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	return w.execStatements(ctx, stmts)
}

// CopyData 使用 GaussDB COPY 协议批量写入行数据。
// 写入前经 ValueConverter 把 Reader 输出的中立值落地为 COPY 协议能接受的形态。
func (w *GaussDBWriter) CopyData(ctx context.Context, table string, cols []string, colTypes []string, rows [][]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	var emptyColumn string
	if w.srcType == "mysql" {
		emptyColumn = firstEmptyMySQLText(cols, colTypes, rows)
	}
	tx, stmt, finish, err := w.beginCopyChecked(ctx, table, cols, emptyColumn)
	if err != nil {
		return err
	}
	defer finish()

	conv := make([]any, len(cols))
	for _, row := range rows {
		if len(conv) != len(row) {
			conv = make([]any, len(row))
		}
		if err := w.convertRowInto(conv, row, colTypes, cols); err != nil {
			return fmt.Errorf("表 %s 数据转换失败: %w", table, err)
		}
		if _, err := executeTargetWrite(ctx, stmt, conv...); err != nil {
			return err
		}
	}
	if _, err := executeTargetWrite(ctx, stmt); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return commitTargetWrite(tx)
}

// Empty strings can disappear silently in GaussDB A compatibility mode.
// Probe only when a MySQL text field actually contains an empty string, and
// on the same connection before entering the COPY protocol.
func firstEmptyMySQLText(cols, types []string, rows [][]any) string {
	for _, row := range rows {
		for i, v := range row {
			if i >= len(cols) {
				break
			}
			switch value := v.(type) {
			case string:
				if value == "" {
					return cols[i]
				}
			case []byte:
				if len(value) != 0 || i >= len(types) {
					continue
				}
				switch strings.ToUpper(types[i]) {
				case "CHAR", "VARCHAR", "TINYTEXT", "TEXT", "MEDIUMTEXT", "LONGTEXT", "ENUM", "SET":
					return cols[i]
				}
			}
		}
	}
	return ""
}

// CheckGaussMySQLEmptyText is shared by COPY and CDC. NULL is distinct from
// MySQL's empty text, including in a keyless row's before image.
func CheckGaussMySQLEmptyText(ctx context.Context, tx *sql.Tx, table, column string) error {
	var converts bool
	if err := tx.QueryRowContext(ctx, "SELECT CAST('' AS VARCHAR(1)) IS NULL").Scan(&converts); err != nil {
		return fmt.Errorf("表 %s 列 %s 无法确认 GaussDB 空串语义: %w", table, column, err)
	}
	if converts {
		return fmt.Errorf("表 %s 列 %s 的 MySQL 空串在当前 GaussDB 兼容模式下会变为 NULL，不能精确写入", table, column)
	}
	return nil
}

func (w *GaussDBWriter) beginCopy(ctx context.Context, table string, cols []string) (*sql.Tx, *sql.Stmt, func(), error) {
	return w.beginCopyChecked(ctx, table, cols, "")
}

func (w *GaussDBWriter) beginCopyChecked(ctx context.Context, table string, cols []string, emptyColumn string) (*sql.Tx, *sql.Stmt, func(), error) {
	// 等待连接时响应取消。开始 COPY 后必须先关闭语句，才能发 ROLLBACK。
	// 若让 database/sql 自动回滚，驱动会持有连接锁等待 COPY 结束，
	// 而关闭 COPY 语句也需要同一把锁。
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	txCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	tx, err := w.db.BeginTx(txCtx, nil)
	stop()
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = tx.Rollback()
		cancel()
		return nil, nil, nil, err
	}

	if emptyColumn != "" {
		if err = CheckGaussMySQLEmptyText(ctx, tx, table, emptyColumn); err != nil {
			_ = tx.Rollback()
			cancel()
			return nil, nil, nil, err
		}
	}

	// ogpq.CopyIn 直接拼表名进 SQL，必须用带引号的 qualified 形式保证大小写正确
	quotedCols := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = dialect.NewPostgres("gaussdb").QuoteIdent(c)
	}
	copySQL := fmt.Sprintf(`COPY %s (%s) FROM STDIN`, w.qualifiedTable(table), strings.Join(quotedCols, ", "))
	stmt, err := prepareTargetWrite(ctx, tx, copySQL)
	if err != nil {
		_ = tx.Rollback()
		cancel()
		return nil, nil, nil, err
	}
	finish := func() {
		_ = stmt.Close()
		_ = tx.Rollback()
		cancel()
	}
	return tx, stmt, finish, nil
}

// convertRowInto 只写入本次 COPY 的临时空间，保留原始行用于提交后的统计。
func (w *GaussDBWriter) convertRowInto(out, row []any, colTypes, cols []string) error {
	if w.valueConv == nil {
		copy(out, row)
		return nil
	}
	for i, v := range row {
		dt := ""
		if i < len(colTypes) {
			dt = colTypes[i]
		}
		var err error
		out[i], err = w.valueConv.Convert(v, w.srcType, dt)
		if err != nil {
			label := fmt.Sprintf("第 %d 列", i+1)
			if i < len(cols) {
				label += " " + cols[i]
			}
			return fmt.Errorf("%s (%s): %w", label, dt, err)
		}
	}
	return nil
}

func (w *GaussDBWriter) execStatements(ctx context.Context, stmts []dialect.Statement) error {
	for _, s := range stmts {
		if _, err := execObserved(ctx, w.db, s.SQL); err != nil {
			return err
		}
	}
	return nil
}

func (w *GaussDBWriter) CreateSequence(ctx context.Context, seq source.SequenceInfo, owner string) error {
	return createPGSequence(ctx, w.db, w.dia, w.schema, seq, owner)
}

func (w *GaussDBWriter) CreateIndex(ctx context.Context, idx source.IndexInfo) error {
	if idx.GaussDB != nil {
		return w.createGaussDBIndex(ctx, idx)
	}
	return createPGIndex(ctx, w.db, w.dia, w.schema, idx)
}

func (w *GaussDBWriter) CreateForeignKey(ctx context.Context, fk source.FKInfo) error {
	return w.execStatements(ctx, w.dia.ForeignKeyStatements(w.schema, fk))
}

func (w *GaussDBWriter) CreateComment(ctx context.Context, cm source.CommentInfo) error {
	return w.execStatements(ctx, w.dia.CommentStatements(w.schema, cm))
}

func (w *GaussDBWriter) CreateView(ctx context.Context, view source.ViewInfo) error {
	stmts := w.dia.ViewStatements(w.schema, view)
	if w.schema == "" {
		return w.execStatements(ctx, stmts)
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO "+w.dia.QuoteIdent(w.schema)); err != nil {
		return err
	}
	return execObservedTransaction(ctx, tx, stmts)
}

// CountRows 返回指定表的行数
func (w *GaussDBWriter) CountRows(ctx context.Context, table string) (int64, error) {
	var count int64
	err := w.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, w.qualifiedTable(table))).Scan(&count)
	return count, err
}

// AlterDistribute 将表的分布列设置为指定列，适用于 GaussDB 分布式版
func (w *GaussDBWriter) AlterDistribute(ctx context.Context, table string, cols []string) error {
	ddl := fmt.Sprintf("ALTER TABLE %s DISTRIBUTE BY hash (%s);", w.qualifiedTable(table), strings.Join(cols, ", "))
	_, err := execObserved(ctx, w.db, ddl)
	return err
}

func (w *GaussDBWriter) SchemaExists(ctx context.Context, schema string) (bool, error) {
	var exists bool
	err := w.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname = $1)`,
		schema,
	).Scan(&exists)
	return exists, err
}

func (w *GaussDBWriter) ChangeOwner(ctx context.Context, objType, name, owner string) error {
	_, err := execObserved(ctx, w.db,
		fmt.Sprintf(`ALTER %s %s OWNER TO %s`, objType, w.qualifiedTable(name), source.QuotePGIdent(owner)))
	return err
}
