package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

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

// AssessmentTable checks the actual relation before attempting a lightweight
// existence probe. It reads no business values, defaults, or target constraints.
func AssessmentTable(ctx context.Context, w Writer, table string) (exists, nonempty bool, err error) {
	a, err := repairAccess(w)
	if err != nil || a.db == nil {
		return false, false, fmt.Errorf("当前驱动不支持只读目标表检查")
	}
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return false, false, err
	}
	exists, err = inspectOrdinaryTable(ctx, a, schema, table)
	if !exists || err != nil {
		return exists, false, err
	}
	qualified := w.Dialect().QualifyTable(schema, table)
	q := "SELECT 1 FROM " + qualified + " LIMIT 1"
	switch a.family {
	case "oracle", "dameng":
		q = "SELECT 1 FROM " + qualified + " WHERE ROWNUM = 1"
	case "sqlserver":
		q = "SELECT TOP (1) 1 FROM " + qualified
	case "xugu":
		q = "SELECT TOP 1 1 FROM " + qualified
	}
	var one int
	err = a.db.QueryRowContext(ctx, q).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	return true, err == nil, err
}

// AssessmentColumns respects the caller's deferred constraint policy.
func AssessmentColumns(ctx context.Context, w Writer, table string) ([]source.ColumnInfo, error) {
	return inspectColumns(ctx, w, table)
}
