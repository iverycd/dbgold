// datamigrate/target/kingbase.go
package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	_ "github.com/lib/pq"
)

// KingbaseWriter 实现 Writer 接口，写入到人大金仓（KingbaseES）数据库
// Kingbase 与 PostgreSQL 协议兼容，复用 lib/pq 驱动和 PostgreSQL 方言
type KingbaseWriter struct {
	db        *sql.DB
	schema    string
	srcType   string
	valueConv valueconv.CheckedValueConverter
	dia       dialect.Dialect
}

func (w *KingbaseWriter) SetSourceType(srcType string) { w.srcType = srcType }
func (w *KingbaseWriter) Dialect() dialect.Dialect     { return w.dia }

// NewKingbase 创建并连接 Kingbase Writer
func NewKingbase(dsn, schema string, pool ConnPoolConfig) (*KingbaseWriter, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	pool.applyTo(db)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	return &KingbaseWriter{db: db, schema: schema, valueConv: valueconv.NewPostgres(), dia: dialect.NewPostgres("kingbase")}, nil
}

func (w *KingbaseWriter) qualifiedTable(table string) string {
	if w.schema == "" {
		return fmt.Sprintf(`"%s"`, table)
	}
	return fmt.Sprintf(`"%s"."%s"`, w.schema, table)
}

func (w *KingbaseWriter) Close() error   { return w.db.Close() }
func (w *KingbaseWriter) DBType() string { return "kingbase" }

func (w *KingbaseWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	return w.execStatements(ctx, stmts)
}

func (w *KingbaseWriter) CopyData(ctx context.Context, table string, cols []string, colTypes []string, rows [][]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	quotedCols := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = fmt.Sprintf(`"%s"`, c)
	}
	copySQL := fmt.Sprintf(`COPY %s (%s) FROM STDIN`, w.qualifiedTable(table), strings.Join(quotedCols, ", "))
	stmt, err := prepareTargetWrite(ctx, tx, copySQL)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, row := range rows {
		conv, err := w.convertRow(row, colTypes, cols...)
		if err != nil {
			return fmt.Errorf("表 %s 数据转换失败: %w", table, err)
		}
		if _, err := executeTargetWrite(ctx, stmt, conv...); err != nil {
			return err
		}
	}
	if _, err := executeTargetWrite(ctx, stmt); err != nil {
		return err
	}
	return commitTargetWrite(tx)
}

func (w *KingbaseWriter) convertRow(row []interface{}, colTypes []string, cols ...string) ([]interface{}, error) {
	if w.valueConv == nil {
		return row, nil
	}
	out := make([]interface{}, len(row))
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
			return nil, fmt.Errorf("%s (%s): %w", label, dt, err)
		}
	}
	return out, nil
}

func (w *KingbaseWriter) execStatements(ctx context.Context, stmts []dialect.Statement) error {
	for _, s := range stmts {
		if _, err := execObserved(ctx, w.db, s.SQL); err != nil {
			return err
		}
	}
	return nil
}

func (w *KingbaseWriter) CreateSequence(ctx context.Context, seq source.SequenceInfo, owner string) error {
	return createPGSequence(ctx, w.db, w.dia, w.schema, seq, owner)
}

func (w *KingbaseWriter) CreateIndex(ctx context.Context, idx source.IndexInfo) error {
	return createPGIndex(ctx, w.db, w.dia, w.schema, idx)
}

func (w *KingbaseWriter) CreateForeignKey(ctx context.Context, fk source.FKInfo) error {
	return w.execStatements(ctx, w.dia.ForeignKeyStatements(w.schema, fk))
}

func (w *KingbaseWriter) CreateComment(ctx context.Context, cm source.CommentInfo) error {
	return w.execStatements(ctx, w.dia.CommentStatements(w.schema, cm))
}

func (w *KingbaseWriter) CreateView(ctx context.Context, view source.ViewInfo) error {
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

func (w *KingbaseWriter) CountRows(ctx context.Context, table string) (int64, error) {
	var count int64
	err := w.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, w.qualifiedTable(table))).Scan(&count)
	return count, err
}

func (w *KingbaseWriter) AlterDistribute(ctx context.Context, table string, cols []string) error {
	ddl := fmt.Sprintf("ALTER TABLE %s DISTRIBUTE BY hash (%s);", w.qualifiedTable(table), strings.Join(cols, ", "))
	_, err := execObserved(ctx, w.db, ddl)
	return err
}

func (w *KingbaseWriter) SchemaExists(ctx context.Context, schema string) (bool, error) {
	var exists bool
	err := w.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname = $1)`,
		schema,
	).Scan(&exists)
	return exists, err
}

func (w *KingbaseWriter) ChangeOwner(ctx context.Context, objType, name, owner string) error {
	_, err := execObserved(ctx, w.db,
		fmt.Sprintf(`ALTER %s %s OWNER TO "%s"`, objType, w.qualifiedTable(name), owner))
	return err
}
