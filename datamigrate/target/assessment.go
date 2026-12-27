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

// DM users may own additional schemas created with AUTHORIZATION. The
// username catalog alone cannot establish whether such a schema exists.
func AssessmentSchemaExists(ctx context.Context, w Writer, schema string) (bool, error) {
	if dm, ok := w.(*DaMengWriter); ok {
		var n int
		err := dm.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM SYS.VSYSOBJSCHEMAS WHERE NAME=?", strings.ToUpper(schema)).Scan(&n)
		if err == nil {
			return n == 1, nil
		}
	}
	return w.SchemaExists(ctx, schema)
}

// AssessmentCanCreate preserves the original single-check API. A complete
// assessment uses one shared permission snapshot for creation and writing.
func AssessmentCanCreate(ctx context.Context, w Writer, schema string) (bool, error) {
	result := NewAssessmentPermissions(w, schema).CanCreate(ctx)
	if result.Status == "unchecked" {
		return false, fmt.Errorf("%s", result.Reason)
	}
	return result.Status == "passed", nil
}

// AssessmentTableExists only consults the catalog, even for existing tables.
func AssessmentTableExists(ctx context.Context, w Writer, table string) (bool, error) {
	if ow, ok := w.(*OscarWriter); ok {
		return ow.assessmentTableExists(ctx, ow.schema, table)
	}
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
