// datamigrate/target/mysql_ops.go
package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

// CopyData 每页提交一次。多行 INSERT 在页内分块，不拆分事务。
func (w *MySQLWriter) CopyData(ctx context.Context, table string, cols []string, colTypes []string, rows [][]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	if w.srcType == "mysql" && len(colTypes) > 0 && strings.HasPrefix(colTypes[0], source.NativeMySQLTypePrefix) {
		return w.copyNativeMySQL(ctx, table, cols, colTypes, rows)
	}
	if w.srcType == "sqlserver" {
		return w.copySQLServerMySQL(ctx, table, cols, colTypes, rows)
	}
	if w.useMySQLFullLoad(ctx, table) {
		return w.copyMySQLFullLoad(ctx, table, cols, colTypes, rows)
	}
	var tx *sql.Tx
	var err error
	if source.IsPGFamily(w.srcType) {
		conn, restore, e := w.pgSession(ctx)
		if e != nil {
			return e
		}
		defer restore()
		tx, err = conn.BeginTx(ctx, nil)
	} else if w.srcType == "oracle" {
		conn, restore, e := w.oracleLoadSession(ctx)
		if e != nil {
			return e
		}
		defer restore()
		tx, err = conn.BeginTx(ctx, nil)
	} else if w.srcType == "oscar" {
		conn, restore, e := w.oscarSession(ctx)
		if e != nil {
			return e
		}
		defer restore()
		tx, err = conn.BeginTx(ctx, nil)
	} else {
		tx, err = w.db.BeginTx(ctx, nil)
	}
	if err != nil {
		return err
	}
	defer tx.Rollback()

	quotedCols := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = w.quoteIdent(c)
		placeholders[i] = "?"
	}
	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		w.qualifiedTable(table), strings.Join(quotedCols, ", "), strings.Join(placeholders, ", "))
	stmt, err := prepareTargetWrite(ctx, tx, insertSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, row := range rows {
		conv := row
		if w.valueConv != nil {
			conv = make([]any, len(row))
			w.convertMySQLValues(conv, row, colTypes)
		}
		if w.srcType == "oscar" && w.oscarMaxPacket > 0 {
			if i, err := checkOscarMySQLValues(conv, w.oscarMaxPacket); err != nil && i < len(cols) {
				return fmt.Errorf("目标表 %s 列 %s 的%w", table, cols[i], err)
			}
		}
		if _, err := executeTargetWrite(ctx, stmt, conv...); err != nil {
			return err
		}
	}
	return commitTargetWrite(tx)
}

// Multi-row inserts reuse the binding buffer without changing the source rows.
func (w *MySQLWriter) convertMySQLValues(out, row []any, colTypes []string) {
	if w.valueConv == nil {
		copy(out, row)
		return
	}
	for i, v := range row {
		dt := ""
		if i < len(colTypes) {
			dt = colTypes[i]
		}
		out[i] = w.valueConv.Convert(v, w.srcType, dt)
	}
}

func checkOscarMySQLValues(values []any, packet int64) (int, error) {
	for i, value := range values {
		var size int
		switch v := value.(type) {
		case []byte:
			size = len(v)
		case string:
			size = len(v)
		}
		if int64(size) > packet {
			return i, fmt.Errorf("单值为 %d 字节，超出 MySQL max_allowed_packet=%d", size, packet)
		}
	}
	return 0, nil
}

// CreateSequence 修正自增列种子(MySQL 自增已在建表声明 AUTO_INCREMENT)。
// 修正失败必须返回调用方并计入报告，不能忽略后续插入语义。
func (w *MySQLWriter) CreateSequence(ctx context.Context, seq source.SequenceInfo, owner string) error {
	if w.srcType == "sqlserver" {
		s, err := w.sqlServerMySQLRecoverySequence(ctx, seq)
		if err != nil {
			return err
		}
		ss, start, err := w.PrepareOracleMySQLAutoIncrement(ctx, s)
		if err != nil {
			return err
		}
		return w.ExecuteOracleMySQLAutoIncrement(ctx, s, ss, start)
	}
	if w.srcType == "oscar" {
		statements, start, err := w.PrepareOscarMySQLAutoIncrement(ctx, seq)
		if err != nil {
			return err
		}
		return w.ExecuteOscarMySQLAutoIncrement(ctx, seq, statements, start)
	}
	if seq.OracleMySQL != nil {
		statements, start, err := w.PrepareOracleMySQLAutoIncrement(ctx, seq)
		if err != nil {
			return err
		}
		return w.ExecuteOracleMySQLAutoIncrement(ctx, seq, statements, start)
	}
	stmts := w.dia.SequenceStatements(w.schema, seq, owner)
	return w.execStatements(ctx, stmts)
}

func (w *MySQLWriter) CreateIndex(ctx context.Context, idx source.IndexInfo) error {
	if err := w.validateOscarIndex(idx); err != nil {
		return err
	}
	return w.execStatements(ctx, w.dia.IndexStatements(w.schema, idx))
}

func (w *MySQLWriter) CreateForeignKey(ctx context.Context, fk source.FKInfo) error {
	if w.srcType == "oscar" {
		if fk.Unsupported != "" {
			return fmt.Errorf("%s", fk.Unsupported)
		}
		for _, action := range []string{fk.OnDelete, fk.OnUpdate} {
			switch strings.ToUpper(strings.TrimSpace(action)) {
			case "", "NO ACTION", "RESTRICT", "CASCADE", "SET NULL":
			default:
				return fmt.Errorf("MySQL 不支持 Oscar 外键 %s 的引用动作 %q", fk.ConstraintName, action)
			}
		}
	}
	return w.execStatements(ctx, w.dia.ForeignKeyStatements(w.schema, fk))
}

func (w *MySQLWriter) CreateComment(ctx context.Context, cm source.CommentInfo) error {
	if UsesPreparedMySQLComments(w.srcType) {
		statements, err := w.PrepareComment(ctx, cm)
		if err != nil {
			return err
		}
		return w.ExecuteCommentStatements(ctx, statements)
	}
	return w.execStatements(ctx, w.dia.CommentStatements(w.schema, cm))
}

func (w *MySQLWriter) CreateView(ctx context.Context, view source.ViewInfo) error {
	return w.execStatements(ctx, w.dia.ViewStatements(w.schema, view))
}

// CountRows 返回指定表的行数。
func (w *MySQLWriter) CountRows(ctx context.Context, table string) (int64, error) {
	var count int64
	err := w.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COUNT(*) FROM %s", w.qualifiedTable(table))).Scan(&count)
	return count, err
}

// AlterDistribute MySQL 非分布式,无操作。
func (w *MySQLWriter) AlterDistribute(_ context.Context, _ string, _ []string) error {
	return nil
}

// SchemaExists 检查目标 database 是否存在。
func (w *MySQLWriter) SchemaExists(ctx context.Context, schema string) (bool, error) {
	var cnt int
	err := w.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?`,
		schema).Scan(&cnt)
	if err != nil {
		return false, err
	}
	return cnt > 0, nil
}

// ChangeOwner MySQL 对象 owner 即所在 database,无 ALTER ... OWNER TO,空操作。
func (w *MySQLWriter) ChangeOwner(_ context.Context, _, _, _ string) error {
	return nil
}
