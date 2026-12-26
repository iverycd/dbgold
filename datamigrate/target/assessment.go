package target

import (
	"context"
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

func AssessmentTargetVersion(ctx context.Context, w Writer) (string, error) {
	a, err := repairAccess(w)
	if err != nil || a.db == nil {
		return "", fmt.Errorf("当前驱动未提供版本读取接口")
	}
	return source.AssessmentVersion(ctx, a.db, w.DBType())
}

// Permissions which cannot be proven via the catalogs stay unchecked. Never
// create a probe table, install an extension or consume a sequence value.
func AssessmentCanCreate(ctx context.Context, w Writer, schema string) (bool, error) {
	a, err := repairAccess(w)
	if err != nil {
		return false, err
	}
	var allowed bool
	switch a.family {
	case "postgres":
		err = a.db.QueryRowContext(ctx, "SELECT has_schema_privilege($1, 'USAGE') AND has_schema_privilege($1, 'CREATE')", schema).Scan(&allowed)
	case "sqlserver":
		err = a.db.QueryRowContext(ctx, "SELECT CASE WHEN HAS_PERMS_BY_NAME(DB_NAME(), 'DATABASE', 'CREATE TABLE')=1 AND HAS_PERMS_BY_NAME(@p1, 'SCHEMA', 'ALTER')=1 THEN 1 ELSE 0 END", schema).Scan(&allowed)
	default:
		return false, fmt.Errorf("无法只读确认当前账号在该 Schema 的全部建表权限")
	}
	return allowed, err
}

// AssessmentTableExists only consults the catalog, even for existing tables.
func AssessmentTableExists(ctx context.Context, w Writer, table string) (bool, error) {
	a, err := repairAccess(w)
	if err != nil || a.db == nil {
		return false, fmt.Errorf("当前驱动不支持只读目标表检查")
	}
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return false, err
	}
	return inspectOrdinaryTable(ctx, a, schema, table)
}

// AssessmentExistingTables looks up one batch of physical target names.
// A failed catalog read must not turn missing results into absent tables.
func (w *DaMengWriter) AssessmentExistingTables(ctx context.Context, tables []string) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	existing := make(map[string]bool, len(tables))
	if len(tables) == 0 {
		return existing, nil
	}
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return nil, err
	}
	args := make([]any, len(tables)+1)
	args[0] = schema
	for i, table := range tables {
		args[i+1] = table
	}
	// ALL_OBJECTS avoids the cost of reading table statistics for a name lookup.
	q := "SELECT OBJECT_NAME FROM ALL_OBJECTS WHERE OWNER=? AND OBJECT_TYPE='TABLE' AND OBJECT_NAME IN (" + strings.Repeat("?,", len(tables)-1) + "?)"
	rows, err := w.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			return nil, err
		}
		existing[table] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return existing, nil
}

// AssessmentColumns respects the caller's deferred constraint policy.
func AssessmentColumns(ctx context.Context, w Writer, table string) ([]source.ColumnInfo, error) {
	return inspectColumnsWithUnits(ctx, w, table, true)
}
