package target

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
)

const (
	pgMySQLForeignKeyDictionary57 = `SELECT ID,FOR_NAME,REF_NAME,N_COLS FROM information_schema.INNODB_SYS_FOREIGN WHERE LOWER(SUBSTRING_INDEX(REF_NAME,'/',1))=LOWER(?)`
	pgMySQLForeignKeyDictionary80 = `SELECT ID,FOR_NAME,REF_NAME,N_COLS FROM information_schema.INNODB_FOREIGN WHERE LOWER(SUBSTRING_INDEX(REF_NAME,'/',1))=LOWER(?)`
	pgMySQLDictionaryWarningCount = `SHOW COUNT(*) WARNINGS`
	pgMySQLForeignKeyChildBatch   = 128
)

type pgMySQLForeignKeyDictionaryRow struct {
	id, child, parent string
	columns           int
}

type pgMySQLForeignKeyIdentity struct{ child, name string }

type pgMySQLForeignKeyDetail struct {
	key     *MySQLForeignKey
	columns int
}

type pgMySQLForeignKeyScope struct {
	nameKey   func(string) string
	database  string
	replacing map[string]string
	details   map[pgMySQLForeignKeyIdentity]pgMySQLForeignKeyDetail
}

// PGMySQLInboundForeignKeys inventories InnoDB parents that the PG migration
// will replace. The caller must verify that all those tables use InnoDB and
// supply their actual catalog names. If the dictionary is unavailable or its
// identities cannot be interpreted safely, checked is false and the caller
// must fall back to the full catalog inventory before changing the target.
func (w *MySQLWriter) PGMySQLInboundForeignKeys(ctx context.Context, profile MySQLProfile, replacing []string) (keys []MySQLForeignKey, checked bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(replacing) == 0 {
		return nil, true, nil
	}
	var query string
	switch v := profile.Parsed; {
	case v.Major == 5 && v.Minor == 7:
		query = pgMySQLForeignKeyDictionary57
	case v.Major == 8 && v.Minor == 0:
		query = pgMySQLForeignKeyDictionary80
	default:
		return nil, false, nil
	}
	if profile.LowerCaseTableNames < 0 || profile.LowerCaseTableNames > 2 || !pgMySQLPlainDictionaryName(profile.Database) {
		return nil, false, nil
	}
	nameKey := func(name string) string { return name }
	if profile.LowerCaseTableNames != 0 {
		nameKey = strings.ToLower
	}
	scope := pgMySQLForeignKeyScope{database: profile.Database, nameKey: nameKey, replacing: make(map[string]string, len(replacing)), details: map[pgMySQLForeignKeyIdentity]pgMySQLForeignKeyDetail{}}
	for _, name := range replacing {
		if !pgMySQLPlainDictionaryName(name) {
			return nil, false, nil
		}
		if old, found := scope.replacing[nameKey(name)]; found && old != name {
			return nil, false, nil
		}
		scope.replacing[nameKey(name)] = name
	}
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("获取目标 MySQL 外键目录连接: %w", err)
	}
	defer conn.Close()
	rows, err := readPGMySQLForeignKeyDictionary(ctx, conn, query, scope.database)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if pgMySQLForeignKeyDictionaryUnavailable(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// The dictionary can skip rows with warnings. Check the same MySQL
	// session immediately after consuming all rows, before another statement.
	var warnings int
	if err := conn.QueryRowContext(ctx, pgMySQLDictionaryWarningCount).Scan(&warnings); err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if pgMySQLForeignKeyDictionaryUnavailable(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("校验目标 MySQL 外键目录警告: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if warnings != 0 {
		return nil, false, nil
	}
	return w.completePGMySQLForeignKeyDictionary(ctx, conn, scope, rows)
}

func readPGMySQLForeignKeyDictionary(ctx context.Context, conn *sql.Conn, query, database string) ([]pgMySQLForeignKeyDictionaryRow, error) {
	rows, err := conn.QueryContext(ctx, query, database)
	if err != nil {
		return nil, fmt.Errorf("读取目标 MySQL InnoDB 外键目录: %w", err)
	}
	defer rows.Close()
	var result []pgMySQLForeignKeyDictionaryRow
	for rows.Next() {
		var row pgMySQLForeignKeyDictionaryRow
		if err := rows.Scan(&row.id, &row.child, &row.parent, &row.columns); err != nil {
			return nil, fmt.Errorf("读取目标 MySQL InnoDB 外键目录: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取目标 MySQL InnoDB 外键目录: %w", err)
	}
	return result, nil
}

func pgMySQLForeignKeyDictionaryUnavailable(err error) bool {
	var myErr *mysql.MySQLError
	if !errors.As(err, &myErr) {
		return false
	}
	switch myErr.Number {
	case 1044, 1054, 1109, 1142, 1146, 1227:
		return true // Optional catalog or permission, such as the PROCESS grant.
	}
	return false
}

func pgMySQLPlainDictionaryName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	// Even plain ASCII filename-reserved names can be encoded by MySQL.
	upper := strings.ToUpper(name)
	switch upper {
	case "AUX", "CON", "NUL", "PRN":
		return false
	}
	return !(len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) && upper[3] >= '1' && upper[3] <= '9')
}

func (w *MySQLWriter) completePGMySQLForeignKeyDictionary(ctx context.Context, conn *sql.Conn, scope pgMySQLForeignKeyScope, rows []pgMySQLForeignKeyDictionaryRow) ([]MySQLForeignKey, bool, error) {
	slices.SortFunc(rows, func(a, b pgMySQLForeignKeyDictionaryRow) int {
		return cmp.Or(cmp.Compare(a.child, b.child), cmp.Compare(a.id, b.id))
	})
	seen := map[string]bool{}
	children := map[string]bool{}
	// Reserve a slot for each row before storing pointers to individual keys.
	result := make([]MySQLForeignKey, 0, len(rows))
	for _, row := range rows {
		parentSchema, parent, ok := strings.Cut(row.parent, "/")
		if !ok || !pgMySQLPlainDictionaryName(parentSchema) || !pgMySQLPlainDictionaryName(parent) {
			return nil, false, nil
		}
		parentName, selected := scope.replacing[scope.nameKey(parent)]
		if scope.nameKey(parentSchema) != scope.nameKey(scope.database) || !selected {
			continue
		}
		childSchema, child, childOK := strings.Cut(row.child, "/")
		idSchema, name, idOK := strings.Cut(row.id, "/")
		if !childOK || !idOK || !pgMySQLPlainDictionaryName(childSchema) || !pgMySQLPlainDictionaryName(child) || !pgMySQLPlainDictionaryName(idSchema) || !pgMySQLPlainDictionaryName(name) || scope.nameKey(idSchema) != scope.nameKey(childSchema) {
			return nil, false, nil
		}
		constraintKey := strings.ToLower(name) // InnoDB constraint names are case-insensitive within a schema.
		id := scope.nameKey(idSchema) + "/" + constraintKey
		if row.columns <= 0 || seen[id] {
			return nil, false, fmt.Errorf("目标 MySQL InnoDB 外键 %q 的定义不完整或重复", row.id)
		}
		seen[id] = true
		result = append(result, MySQLForeignKey{Schema: childSchema, Table: child, ConstraintName: name, RefSchema: scope.database, RefTable: parentName})
		if childName, selected := scope.replacing[scope.nameKey(child)]; scope.nameKey(childSchema) == scope.nameKey(scope.database) && selected {
			children[childName] = true
			identity := pgMySQLForeignKeyIdentity{scope.nameKey(child), constraintKey}
			scope.details[identity] = pgMySQLForeignKeyDetail{key: &result[len(result)-1], columns: row.columns}
		}
	}
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(children)), pgMySQLForeignKeyChildBatch) {
		if err := scope.readPGMySQLForeignKeyDetails(ctx, conn, batch); err != nil {
			return nil, false, err
		}
	}
	for i := range result {
		fk := &result[i]
		if scope.nameKey(fk.Schema) != scope.nameKey(scope.database) {
			continue
		}
		detail, found := scope.details[pgMySQLForeignKeyIdentity{scope.nameKey(fk.Table), strings.ToLower(fk.ConstraintName)}]
		if !found {
			continue
		}
		if len(fk.Columns) != detail.columns || fk.OnDelete == "" || fk.OnUpdate == "" {
			return nil, false, fmt.Errorf("目标 MySQL 外键 %s.%s.%s 缺少完整列或动作定义", fk.Schema, fk.Table, fk.ConstraintName)
		}
		w.buildMySQLForeignKeyDDL(fk)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return result, true, nil
}

func (s pgMySQLForeignKeyScope) readPGMySQLForeignKeyDetails(ctx context.Context, conn *sql.Conn, children []string) error {
	exactChildren := make(map[string]bool, len(children))
	args := make([]any, 0, len(children)+3)
	args = append(args, s.database, s.database)
	for _, table := range children {
		exactChildren[s.nameKey(table)] = true
		args = append(args, table)
	}
	if len(children) == 1 {
		// MySQL 5.7 may case-fold a single-table equality lookup. Keep an IN list.
		args = append(args, "")
	}
	tableArguments := len(args) - 2
	in := " AND TABLE_NAME IN (" + strings.Repeat("?,", tableArguments-1) + "?)"
	columns := `SELECT TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME,REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME,COLUMN_NAME,REFERENCED_COLUMN_NAME,ORDINAL_POSITION
 FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA=? AND REFERENCED_TABLE_SCHEMA=?` + in + ` ORDER BY TABLE_NAME,CONSTRAINT_NAME,ORDINAL_POSITION`
	if err := s.readPGMySQLForeignKeyColumns(ctx, conn, columns, args, exactChildren); err != nil {
		return fmt.Errorf("读取目标 MySQL 外键列: %w", err)
	}
	actions := `SELECT CONSTRAINT_SCHEMA,TABLE_NAME,CONSTRAINT_NAME,UNIQUE_CONSTRAINT_SCHEMA,REFERENCED_TABLE_NAME,DELETE_RULE,UPDATE_RULE
 FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=? AND UNIQUE_CONSTRAINT_SCHEMA=?` + in
	if err := s.readPGMySQLForeignKeyActions(ctx, conn, actions, args, exactChildren); err != nil {
		return fmt.Errorf("读取目标 MySQL 外键动作: %w", err)
	}
	return nil
}

func (s pgMySQLForeignKeyScope) pgMySQLForeignKeyDetailForRow(children map[string]bool, schema, child, name, parentSchema, parent string) (pgMySQLForeignKeyDetail, error) {
	childKey := s.nameKey(child)
	_, replaceParent := s.replacing[s.nameKey(parent)]
	if !children[childKey] || s.nameKey(schema) != s.nameKey(s.database) || s.nameKey(parentSchema) != s.nameKey(s.database) || !replaceParent {
		return pgMySQLForeignKeyDetail{}, nil
	}
	detail := s.details[pgMySQLForeignKeyIdentity{childKey, strings.ToLower(name)}]
	if detail.key == nil || s.nameKey(detail.key.RefTable) != s.nameKey(parent) {
		return pgMySQLForeignKeyDetail{}, fmt.Errorf("目标 MySQL 外键 %s.%s.%s 与 InnoDB 外键目录不一致", schema, child, name)
	}
	return detail, nil
}

func (s pgMySQLForeignKeyScope) readPGMySQLForeignKeyColumns(ctx context.Context, conn *sql.Conn, query string, args []any, children map[string]bool) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, child, name, parentSchema, parent, column, refColumn string
		var ordinal int
		if err = rows.Scan(&schema, &child, &name, &parentSchema, &parent, &column, &refColumn, &ordinal); err != nil {
			return err
		}
		detail, err := s.pgMySQLForeignKeyDetailForRow(children, schema, child, name, parentSchema, parent)
		if err != nil {
			return err
		}
		fk := detail.key
		if fk == nil {
			continue
		}
		if column == "" || refColumn == "" || ordinal != len(fk.Columns)+1 || ordinal > detail.columns {
			return fmt.Errorf("目标 MySQL 外键 %s.%s.%s 的列顺序或定义不完整", schema, child, name)
		}
		if ordinal == 1 {
			// Use the exact SQL catalog spelling for both ends and the name.
			fk.Schema, fk.Table, fk.ConstraintName, fk.RefSchema, fk.RefTable = schema, child, name, parentSchema, parent
		} else if fk.Schema != schema || fk.Table != child || fk.ConstraintName != name || fk.RefSchema != parentSchema || fk.RefTable != parent {
			return fmt.Errorf("目标 MySQL 外键 %s.%s.%s 的列定义不一致", schema, child, name)
		}
		fk.Columns = append(fk.Columns, column)
		fk.RefColumns = append(fk.RefColumns, refColumn)
	}
	return rows.Err()
}

func (s pgMySQLForeignKeyScope) readPGMySQLForeignKeyActions(ctx context.Context, conn *sql.Conn, query string, args []any, children map[string]bool) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, child, name, parentSchema, parent, deletion, update string
		if err = rows.Scan(&schema, &child, &name, &parentSchema, &parent, &deletion, &update); err != nil {
			return err
		}
		detail, err := s.pgMySQLForeignKeyDetailForRow(children, schema, child, name, parentSchema, parent)
		if err != nil {
			return err
		}
		fk := detail.key
		if fk == nil {
			continue
		}
		if len(fk.Columns) != detail.columns || fk.OnDelete != "" || fk.ConstraintName != name || s.nameKey(fk.Table) != s.nameKey(child) {
			return fmt.Errorf("目标 MySQL 外键 %s.%s.%s 的动作和列定义不一致", schema, child, name)
		}
		fk.OnDelete, err = oracleMySQLFKAction(deletion)
		if err != nil {
			return fmt.Errorf("外键 %s.%s.%s: %w", schema, child, name, err)
		}
		fk.OnUpdate, err = oracleMySQLFKAction(update)
		if err != nil {
			return fmt.Errorf("外键 %s.%s.%s: %w", schema, child, name, err)
		}
	}
	return rows.Err()
}
