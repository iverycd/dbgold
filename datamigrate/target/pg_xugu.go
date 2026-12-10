package target

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
)

func (w *XuguWriter) PGXuguNumericTargets(ctx context.Context, table string) (map[string]source.ColumnInfo, error) {
	columns, err := readXuguColumns(ctx, w.db, w.schema, table)
	if err != nil {
		return nil, err
	}
	result := map[string]source.ColumnInfo{}
	for _, c := range columns {
		if c.DataType == "NUMERIC" {
			result[c.Name] = c.ColumnInfo
		}
	}
	return result, nil
}

func (w *XuguWriter) ExecutePGXuguCheck(ctx context.Context, stmt dialect.Statement) error {
	return w.execStatements(ctx, []dialect.Statement{stmt})
}

// CheckPGXuguAppend inspects only objects attached to this target table. In
// include mode the target itself checks existing constraints on INSERT.
func (w *XuguWriter) CheckPGXuguAppend(ctx context.Context, t source.PGTable, name dialect.NameFunc) error {
	if name == nil {
		name = func(s string) string { return s }
	}
	table := name(t.Info.TableName)
	if err := w.checkPGXuguTriggers(ctx, table); err != nil {
		return err
	}
	if ConstraintChecksDeferred(ctx) {
		return nil
	}

	const constraints = "SELECT f.CONS_NAME,f.CONS_TYPE,f.DEFINE,ps.SCHEMA_NAME,p.TABLE_NAME,f.UPDATE_ACTION,f.DELETE_ACTION,f.MATCH_TYPE,f.DEFERRABLE,f.INITDEFERRED" + xuguTableCatalog +
		" JOIN ALL_CONSTRAINTS f ON f.DB_ID=t.DB_ID AND f.TABLE_ID=t.TABLE_ID" +
		" LEFT JOIN ALL_TABLES p ON p.DB_ID=f.DB_ID AND p.TABLE_ID=f.REF_TABLE_ID" +
		" LEFT JOIN ALL_SCHEMAS ps ON ps.DB_ID=p.DB_ID AND ps.SCHEMA_ID=p.SCHEMA_ID" + xuguTableFilter +
		" AND f.CONS_TYPE IN ('P','U','F','C') AND COALESCE(f.ENABLE,TRUE)=TRUE ORDER BY f.CONS_NAME"
	rows, err := w.db.QueryContext(ctx, constraints, w.schema, table)
	if err != nil {
		return fmt.Errorf("读取虚谷表 %s 约束: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var n, kind, def string
		var schema, parent, upd, del, match sql.NullString
		var deferred, initial sql.NullBool
		if err := rows.Scan(&n, &kind, &def, &schema, &parent, &upd, &del, &match, &deferred, &initial); err != nil {
			return err
		}
		switch kind {
		case "P", "U":
			if pgXuguMatchKey(t, name, def, kind == "P") {
				continue
			}
		case "F":
			if !deferred.Bool && !initial.Bool && schema.String == w.schema && match.String == "U" && pgXuguMatchForeignKey(t.ForeignKeys, name, def, parent.String, upd.String, del.String) {
				continue
			}
		case "C":
			if pgXuguMatchCheck(t, name, n, def) {
				continue
			}
		}
		return fmt.Errorf("虚谷表 %s 的已有 %s 约束 %s 与源定义不兼容", table, kind, n)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	const uniqueIndexes = `SELECT i.INDEX_NAME,i."KEYS" ` + xuguTableCatalog +
		" JOIN ALL_INDEXES i ON i.DB_ID=t.DB_ID AND i.TABLE_ID=t.TABLE_ID" + xuguTableFilter +
		" AND i.IS_UNIQUE=TRUE AND i.VALID=1"
	rows, err = w.db.QueryContext(ctx, uniqueIndexes, w.schema, table)
	if err != nil {
		return fmt.Errorf("读取虚谷表 %s 唯一索引: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var n, keys string
		if err = rows.Scan(&n, &keys); err != nil {
			return err
		}
		if !pgXuguMatchKey(t, name, keys, false) {
			return fmt.Errorf("虚谷表 %s 的已有唯一索引 %s 与源定义不兼容", table, n)
		}
	}
	return rows.Err()
}

func (w *XuguWriter) checkPGXuguTriggers(ctx context.Context, table string) error {
	const triggers = "SELECT MIN(g.TRIG_NAME)" + xuguTableCatalog +
		" JOIN ALL_TRIGGERS g ON g.DB_ID=t.DB_ID AND g.OBJ_ID=t.TABLE_ID" + xuguTableFilter +
		" AND g.ENABLE=TRUE AND COALESCE(g.IS_SYS,FALSE)=FALSE"
	var trigger sql.NullString
	if err := w.db.QueryRowContext(ctx, triggers, w.schema, table).Scan(&trigger); err != nil {
		return fmt.Errorf("读取虚谷表 %s 业务触发器: %w", table, err)
	}
	if trigger.Valid {
		return fmt.Errorf("虚谷表 %s 存在已启用的业务触发器 %s", table, trigger.String)
	}
	return nil
}

// CheckPGXuguRebuild verifies names in the namespace being used by the
// actual planned statements. An overwrite frees the old table's own names.
func (w *XuguWriter) CheckPGXuguRebuild(ctx context.Context, table string, constraintNames, indexNames []string, replaceTable bool) error {
	if replaceTable {
		if err := w.checkPGXuguTriggers(ctx, table); err != nil {
			return err
		}
	}
	if ConstraintChecksDeferred(ctx) {
		return nil
	}
	type namespace struct {
		objects, column, label string
		names                  []string
	}
	for _, ns := range []namespace{{"ALL_CONSTRAINTS", "CONS_NAME", "约束", constraintNames}, {"ALL_INDEXES", "INDEX_NAME", "索引", indexNames}} {
		for start := 0; start < len(ns.names); start += 500 {
			names := ns.names[start:min(start+500, len(ns.names))]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
			q := "SELECT t.TABLE_NAME,o." + ns.column + xuguTableCatalog + " JOIN " + ns.objects + " o ON o.DB_ID=t.DB_ID AND o.TABLE_ID=t.TABLE_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND o." + ns.column + " IN (" + placeholders + ")"
			args := []any{w.schema}
			for _, n := range names {
				args = append(args, n)
			}
			if replaceTable {
				q += " AND t.TABLE_NAME<>?"
				args = append(args, table)
			}
			var owner, occupied string
			err := w.db.QueryRowContext(ctx, q, args...).Scan(&owner, &occupied)
			if err == nil {
				return fmt.Errorf("虚谷目标%s名 %s 已被表 %s.%s 使用", ns.label, occupied, w.schema, owner)
			}
			if err != sql.ErrNoRows {
				return fmt.Errorf("读取虚谷目标%s名称: %w", ns.label, err)
			}
		}
	}
	return nil
}

func pgXuguMatchKey(t source.PGTable, name dialect.NameFunc, keys string, primary bool) bool {
	for _, idx := range t.Indexes {
		if !idx.IsPrimary && (primary || !idx.IsUnique) || len(dialect.NewXugu().IndexStatements("", idx)) == 0 {
			continue
		}
		idx.Columns = pgXuguNames(idx.Columns, name)
		if xuguIndexKeysMatch(keys, idx, func(a, b string) bool { return a == b }) {
			return true
		}
	}
	// Xugu creates a unique index for an identity even when the source had
	// no constraint. Preparation verified this column's value domain.
	if !primary {
		for _, c := range t.Info.Columns {
			if c.XuguIdentityNext != "" && c.XuguIdentityUnique && xuguIndexKeysMatch(keys, source.IndexInfo{Columns: []string{name(c.Name)}}, func(a, b string) bool { return a == b }) {
				return true
			}
		}
	}
	return false
}
func pgXuguNames(names []string, name dialect.NameFunc) []string {
	out := slices.Clone(names)
	for i, n := range out {
		out[i] = name(n)
	}
	return out
}

func pgXuguMatchForeignKey(fks []source.FKInfo, name dialect.NameFunc, definition, parent, update, del string) bool {
	c, r := xuguRebuildFKColumns(definition)
	if len(c) == 0 {
		return false
	}
	actions := map[string]string{"NO ACTION": "n", "RESTRICT": "n", "CASCADE": "c", "SET NULL": "u", "SET DEFAULT": "d"}
	for _, f := range fks {
		if name(f.RefTable) == parent && len(dialect.NewXugu().ForeignKeyStatements("", f)) != 0 && actions[f.OnUpdate] == update && actions[f.OnDelete] == del && slices.Equal(c, pgXuguNames(f.Columns, name)) && slices.Equal(r, pgXuguNames(f.RefColumns, name)) {
			return true
		}
	}
	return false
}

func pgXuguMatchCheck(t source.PGTable, name dialect.NameFunc, n, definition string) bool {
	actualColumns := slices.Clone(t.Info.Columns)
	for i := range actualColumns {
		actualColumns[i].Name = name(actualColumns[i].Name)
	}
	actual, err := dialect.PGXuguCheckExpression(definition, actualColumns, func(s string) string { return s })
	if err != nil {
		return false
	}
	for _, check := range t.Checks {
		if check.Kind != "check" || name(check.Name) != n {
			continue
		}
		sourceExpr, err := dialect.PGXuguCheckExpression(check.Definition, t.Info.Columns, name)
		if err == nil && strings.TrimSpace(sourceExpr) == strings.TrimSpace(actual) {
			return true
		}
	}
	return false
}

// VerifyPGXuguIdentityKey makes sure the server retained the source key's
// name and column when it built the implicit unique index for IDENTITY.
func (w *XuguWriter) VerifyPGXuguIdentityKey(ctx context.Context, table string) error {
	w.mu.RLock()
	plan := w.tables[table]
	w.mu.RUnlock()
	for column, c := range plan {
		if c.identityKey == "" {
			continue
		}
		const q = "SELECT f.CONS_TYPE,f.DEFINE" + xuguTableCatalog +
			" JOIN ALL_CONSTRAINTS f ON f.DB_ID=t.DB_ID AND f.TABLE_ID=t.TABLE_ID" + xuguTableFilter +
			" AND f.CONS_NAME=? AND f.ENABLE=TRUE AND f.VALID=TRUE"
		var kind, definition string
		if err := w.db.QueryRowContext(ctx, q, w.schema, table, c.identityKey).Scan(&kind, &definition); err != nil {
			return fmt.Errorf("核验虚谷表 %s 的具名自增约束 %s: %w", table, c.identityKey, err)
		}
		want := "U"
		if c.source.XuguIdentityPrimaryKey {
			want = "P"
		}
		if kind != want || !xuguIndexKeysMatch(definition, source.IndexInfo{Columns: []string{column}}, func(a, b string) bool { return a == b }) {
			return fmt.Errorf("虚谷自增约束 %s 的类型或键列与源定义不同", c.identityKey)
		}
	}
	return nil
}
