package datamigrate

import (
	"context"
	"database/sql"
	"fmt"

	"dbgold/datamigrate/source"
)

// The stages share one bounded slice of the plan, never a database-wide
// snapshot. Recompute the scope between stages so blocked tables drop out.
type pgTargetBatch struct {
	m      *Migrator
	plan   *PGMySQLPreflight
	db     *sql.DB
	tables []source.PGTable
}

func (m *Migrator) pgTargetBatchSize() int {
	if m.isMySQLFullLoad() && m.cfg.Content == "data_only" {
		return partitionBatchSize
	}
	return 1
}

type pgTargetCatalog[T any] struct {
	fields, from, alias, criteria, order string
	scan                                 func(*T) []any
	// Empty results are valid for constraint lists, not for a table or its columns.
	required bool
}

func (q pgTargetCatalog[T]) read(ctx context.Context, b pgTargetBatch, names []string) (map[string][]T, error) {
	schema := b.plan.Target.Database
	nameKey := func(name string) string { return oracleMySQLTargetKey(name, b.plan.Target.LowerCaseTableNames) }
	tableField := q.alias + "TABLE_NAME"
	cols := q.fields
	predicate := tableField + "=?"
	args := []any{schema, names[0]}
	order := q.order
	multiple := len(names) > 1
	requested := make(map[string]string, len(names))
	if multiple {
		for _, name := range names {
			key := nameKey(name)
			if _, ok := requested[key]; ok {
				return nil, fmt.Errorf("目标表名不唯一: %s", name)
			}
			requested[key] = name
		}
		filter, values := pgMySQLTargetTableFilter(names)
		predicate = tableField + " IN " + filter
		args = append([]any{schema}, values...)
		cols = q.alias + "TABLE_SCHEMA," + tableField + "," + cols
		if order != "" {
			order = tableField + "," + order
		}
	}
	if order != "" {
		order = " ORDER BY " + order
	}
	sqlText := "SELECT " + cols + " FROM information_schema." + q.from + " WHERE " + q.alias + "TABLE_SCHEMA=? AND " + predicate + q.criteria + order
	rows, err := b.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]T, len(names))
	for rows.Next() {
		var v T
		var owner, shown string
		dest := q.scan(&v)
		if multiple {
			dest = append([]any{&owner, &shown}, dest...)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		key := names[0]
		if multiple {
			var found bool
			key, found = requested[nameKey(shown)]
			if !found || nameKey(owner) != nameKey(schema) {
				// Metadata collation can match different spellings. Never infer that
				// constraints are absent from an ambiguous batch.
				return nil, fmt.Errorf("目标目录返回范围外的表 %s.%s", owner, shown)
			}
		}
		out[key] = append(out[key], v)
	}
	return out, rows.Err()
}

func (q pgTargetCatalog[T]) apply(ctx context.Context, b pgTargetBatch, check func(source.PGTable, []T) error) error {
	names := make([]string, 0, len(b.tables))
	var eligible []source.PGTable
	for _, t := range b.tables {
		if !b.plan.objectBlocked(tableRef(t.Info.TableName)) {
			names = append(names, b.m.objName(t.Info.TableName))
			eligible = append(eligible, t)
		}
	}
	if len(names) == 0 {
		return nil
	}
	rows, err := q.read(ctx, b, names)
	if isMigrationTaskError(err) {
		return err
	}
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		ref := tableRef(eligible[i].Info.TableName)
		if b.plan.objectBlocked(ref) {
			continue
		}
		values, readErr := rows[name], err
		if len(names) > 1 && (err != nil || q.required && len(values) == 0) {
			single, e := q.read(ctx, b, []string{name})
			values, readErr = single[name], e
		}
		if readErr != nil {
			if b.m.pgTargetBatchSize() == 1 || isMigrationTaskError(readErr) {
				return readErr
			}
			b.plan.add(ref, fmt.Sprintf("读取目标表 %s 的元数据失败: %v", name, readErr), false)
			continue
		}
		if e := check(eligible[i], values); e != nil {
			return e
		}
	}
	return nil
}

type pgTargetTable struct {
	engine, format sql.NullString
	kind           string
}
type pgTargetIndex struct {
	name, method string
	column       sql.NullString
	nonUnique    int
	prefix       sql.NullInt64
}
type pgTargetCheck struct{ name, expr, enforced string }
type pgTargetFK struct{ name, column, schema, table, refColumn, onDelete, onUpdate string }

var pgTargetTables = pgTargetCatalog[pgTargetTable]{
	fields: "ENGINE,TABLE_TYPE,ROW_FORMAT", from: "TABLES", required: true,
	scan: func(v *pgTargetTable) []any { return []any{&v.engine, &v.kind, &v.format} },
}
var pgTargetColumns = pgTargetCatalog[mysqlColumn]{
	fields: "COLUMN_NAME,COLUMN_TYPE,IS_NULLABLE,EXTRA,COLLATION_NAME,COLUMN_DEFAULT,GENERATION_EXPRESSION", from: "COLUMNS", order: "ORDINAL_POSITION", required: true,
	scan: func(v *mysqlColumn) []any {
		return []any{&v.name, &v.typ, &v.nullable, &v.extra, &v.collation, &v.def, &v.generated}
	},
}
var pgTargetIndexes = pgTargetCatalog[pgTargetIndex]{
	fields: "INDEX_NAME,COLUMN_NAME,NON_UNIQUE,SUB_PART,INDEX_TYPE", from: "STATISTICS", order: "INDEX_NAME,SEQ_IN_INDEX",
	scan: func(v *pgTargetIndex) []any { return []any{&v.name, &v.column, &v.nonUnique, &v.prefix, &v.method} },
}
var pgTargetChecks = pgTargetCatalog[pgTargetCheck]{
	fields: "tc.CONSTRAINT_NAME,cc.CHECK_CLAUSE,tc.ENFORCED", alias: "tc.", criteria: " AND tc.CONSTRAINT_TYPE='CHECK'",
	from: "TABLE_CONSTRAINTS tc JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA=tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME=tc.CONSTRAINT_NAME",
	scan: func(v *pgTargetCheck) []any { return []any{&v.name, &v.expr, &v.enforced} },
}
var pgTargetFKs = pgTargetCatalog[pgTargetFK]{
	fields: "k.CONSTRAINT_NAME,k.COLUMN_NAME,k.REFERENCED_TABLE_SCHEMA,k.REFERENCED_TABLE_NAME,k.REFERENCED_COLUMN_NAME,r.DELETE_RULE,r.UPDATE_RULE", alias: "k.", criteria: " AND k.REFERENCED_TABLE_NAME IS NOT NULL", order: "k.CONSTRAINT_NAME,k.ORDINAL_POSITION",
	from: "KEY_COLUMN_USAGE k JOIN information_schema.REFERENTIAL_CONSTRAINTS r ON r.CONSTRAINT_SCHEMA=k.CONSTRAINT_SCHEMA AND r.CONSTRAINT_NAME=k.CONSTRAINT_NAME AND r.TABLE_NAME=k.TABLE_NAME",
	scan: func(v *pgTargetFK) []any {
		return []any{&v.name, &v.column, &v.schema, &v.table, &v.refColumn, &v.onDelete, &v.onUpdate}
	},
}
