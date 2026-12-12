package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"dbgold/datamigrate/pgfamily"
	"dbgold/datamigrate/source"
	"github.com/lib/pq"
)

// Compare catalog definitions by complete object identity, including the
// table for constraints/triggers and the input argument types for overloads.
// The generated statement is comparison data and is never run as a probe.
func PGFamilyReuse(ctx context.Context, w Writer, kind, table, name, ddl string, extra ...string) (bool, error) {
	// The UI groups unique constraints and standalone indexes together.
	if kind == "index" && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(ddl)), "ALTER TABLE ") {
		kind = "constraint"
	}
	switch kind {
	case "index", "constraint", "primary_key", "foreign_key", "check":
		if ConstraintChecksDeferred(ctx) {
			return false, nil
		}
	}
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return false, err
	}
	if kind == "comment" {
		return t.reuseComment(ctx, table, name, ddl)
	}
	tx, err := t.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// A deparser qualifies objects outside the search path. Check both
	// explicit and schema-local references without changing pooled sessions.
	for i, path := range []string{source.QuotePGIdent(t.profile.Catalog), source.QuotePGIdent(t.profile.Catalog) + ", " + source.QuotePGIdent(t.schema)} {
		if i == 1 && (kind == "function" || kind == "procedure" || kind == "trigger") {
			break
		}
		if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO "+path); err != nil {
			return false, err
		}
		actual, e := t.reuseDefinition(ctx, tx, kind, table, name)
		if errors.Is(e, sql.ErrNoRows) && i == 0 {
			return false, nil
		}
		if e != nil {
			return false, fmt.Errorf("读取目标 %s %s 定义: %w", kind, name, e)
		}
		want := []string{ddl}
		if kind == "trigger" {
			want = append(want, extra...)
		}
		switch kind {
		case "primary_key", "constraint", "foreign_key", "check":
			want[0], err = pgfamily.ConstraintDefinition(ddl)
			if err != nil {
				return false, err
			}
		}
		if len(actual) != len(want) {
			break
		}
		matches := true
		for j := range actual {
			if !pgfamily.EqualSQL(actual[j], want[j]) {
				matches = false
				break
			}
		}
		if matches {
			return true, nil
		}
	}
	return false, fmt.Errorf("目标 %s %s 已存在，定义或所属对象不一致，未覆盖", kind, name)
}

func (t pgFamilyTarget) reuseComment(ctx context.Context, table, name, ddl string) (bool, error) {
	qualified := qualifiedTriggerIdent(t.schema, table)
	prefix := "COMMENT ON TABLE " + qualified
	query := `SELECT @.obj_description(c.oid,'pg_class') FROM @.pg_class c
 JOIN @.pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')`
	args := []any{t.schema, table}
	if name != table {
		// Both table and column identifiers may themselves contain periods.
		column, ok := strings.CutPrefix(name, table+".")
		if !ok || column == "" {
			return false, fmt.Errorf("目标注释 %s 与表 %s 不匹配", name, table)
		}
		prefix = "COMMENT ON COLUMN " + qualified + "." + source.QuotePGIdent(column)
		query = `SELECT @.col_description(c.oid,a.attnum) FROM @.pg_class c
 JOIN @.pg_namespace n ON n.oid=c.relnamespace JOIN @.pg_attribute a ON a.attrelid=c.oid
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')
 AND a.attname=$3 AND a.attnum>0 AND NOT a.attisdropped`
		args = append(args, column)
	}
	var value sql.NullString
	err := t.db.QueryRowContext(ctx, t.catalogSQL(query), args...).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("目标注释 %s 所属的表或列不存在", name)
	}
	if err != nil {
		return false, fmt.Errorf("读取目标注释 %s: %w", name, err)
	}
	if !value.Valid {
		return false, nil
	}
	actual := prefix + " IS '" + strings.ReplaceAll(value.String, "'", "''") + "'"
	if !pgfamily.EqualSQL(actual, ddl) {
		return false, fmt.Errorf("目标注释 %s 已存在，内容或所属对象不一致，未覆盖", name)
	}
	return true, nil
}

func (t pgFamilyTarget) reuseDefinition(ctx context.Context, tx *sql.Tx, kind, table, name string) ([]string, error) {
	row := func(q string, args ...any) *sql.Row { return tx.QueryRowContext(ctx, t.catalogSQL(q), args...) }
	var def string
	var err error
	switch kind {
	case "view":
		var options pq.StringArray
		query := `SELECT CASE WHEN c.relkind='v' THEN pg_get_viewdef(c.oid,false) ELSE '' END,` +
			t.optional("pg_class.reloptions", "c.reloptions::text", "NULL::text") +
			` FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2`
		err = row(query, t.schema, name).Scan(&def, &options)
		if err != nil {
			return nil, err
		}
		return (pgfamily.ProgramOptions{TargetSchema: t.schema}).ViewSQL(t.schema, name, def, options)
	case "function", "procedure":
		query := `SELECT pg_get_functiondef(p.oid) FROM @.pg_proc p JOIN @.pg_namespace n ON n.oid=p.pronamespace
 WHERE n.nspname=$1 AND p.proname||'('||oidvectortypes(p.proargtypes)||')'=$2`
		err = row(query, t.schema, name).Scan(&def)
	case "trigger":
		var state, function string
		query := `SELECT pg_get_triggerdef(g.oid),g.tgenabled,p.proname FROM @.pg_trigger g
 JOIN @.pg_class c ON c.oid=g.tgrelid JOIN @.pg_namespace n ON n.oid=c.relnamespace
 JOIN @.pg_proc p ON p.oid=g.tgfoid WHERE n.nspname=$1 AND c.relname=$2 AND g.tgname=$3 AND NOT g.tgisinternal`
		err = row(query, t.schema, table, name).Scan(&def, &state, &function)
		if err != nil {
			return nil, err
		}
		return (pgfamily.ProgramOptions{TargetSchema: t.schema}).TriggerSQL(t.schema, table, name, function, def, state)
	case "index":
		query := `SELECT CASE WHEN i.indisvalid AND r.relname=$2 AND r.relnamespace=c.relnamespace THEN pg_get_indexdef(c.oid) ELSE '' END
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace LEFT JOIN @.pg_index i ON i.indexrelid=c.oid
 LEFT JOIN @.pg_class r ON r.oid=i.indrelid WHERE n.nspname=$1 AND c.relname=$3`
		err = row(query, t.schema, table, name).Scan(&def)
	case "primary_key", "constraint", "foreign_key", "check":
		q := `SELECT pg_get_constraintdef(k.oid) FROM @.pg_constraint k JOIN @.pg_class c ON c.oid=k.conrelid
 JOIN @.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2 AND k.conname=$3`
		err = row(q, t.schema, table, name).Scan(&def)
	default:
		return nil, fmt.Errorf("不支持核对目标对象类型 %s", kind)
	}
	return []string{def}, err
}
