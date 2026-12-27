package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ListPGXuguRoutineNames inventories standalone routines in the migration
// schema. It needs only catalog names and kinds, regardless of routine grants
// or how the source implements the routine.
func (r *PostgresReader) ListPGXuguRoutineNames(ctx context.Context, kind string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var pgKind string
	switch kind {
	case "function":
		pgKind = "f"
	case "procedure":
		pgKind = "p"
	default:
		return nil, fmt.Errorf("未知的 PG 例程类型 %q", kind)
	}
	if r.profile.Catalog == "" {
		return nil, fmt.Errorf("无法识别 PG 例程系统目录")
	}

	fields := r.profile.Fields
	filters := []string{"n.nspname=$1"}
	args := []any{r.schema}
	if fields["pg_proc.prokind"] {
		filters = append(filters, "p.prokind=$2")
		args = append(args, pgKind)
	} else {
		// Native PostgreSQL before 11 has no procedures. A fork with the
		// same legacy flags may still support procedures through its own DDL.
		if r.profile.Product != "postgres" || !fields["pg_proc.proisagg"] || !fields["pg_proc.proiswindow"] {
			return nil, fmt.Errorf("源库 %s 的例程目录缺少可识别的类型标记", r.profile.Product)
		}
		if kind == "procedure" {
			return nil, nil
		}
	}
	if fields["pg_proc.proisagg"] {
		filters = append(filters, "NOT p.proisagg")
	}
	if fields["pg_proc.proiswindow"] {
		filters = append(filters, "NOT p.proiswindow")
	}
	if fields["pg_proc.propackageid"] {
		filters = append(filters, "COALESCE(p.propackageid,0)=0")
	}
	query := "SELECT DISTINCT p.proname FROM " + r.qcat("pg_proc") + " p JOIN " +
		r.qcat("pg_namespace") + " n ON n.oid=p.pronamespace WHERE " +
		strings.Join(filters, " AND ") + " ORDER BY p.proname"
	return scanRoutineNames(r.db.QueryContext(ctx, query, args...))
}

// ListProcedureNames reads names from the migration scope without requiring
// access to procedure bodies. The catalog spelling is preserved for callers.
func (r *MySQLReader) ListProcedureNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.queryContext(ctx, `SELECT ROUTINE_NAME FROM INFORMATION_SCHEMA.ROUTINES
		WHERE ROUTINE_SCHEMA = ? AND ROUTINE_TYPE = 'PROCEDURE' ORDER BY ROUTINE_NAME`, r.dbName))
}

func (r *SQLServerReader) ListProcedureNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx, `SELECT name FROM sys.procedures
		WHERE is_ms_shipped = 0`+r.schemaFilter("schema_id")+` ORDER BY name`, r.schemaArgs()...))
}

func (r *OracleReader) ListProcedureNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx, `SELECT OBJECT_NAME FROM ALL_OBJECTS
		WHERE OWNER = :1 AND OBJECT_TYPE = 'PROCEDURE' ORDER BY OBJECT_NAME`, r.owner))
}

func (r *DaMengReader) ListProcedureNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx, `SELECT OBJECT_NAME FROM ALL_OBJECTS
		WHERE OWNER = ? AND OBJECT_TYPE = 'PROCEDURE' ORDER BY OBJECT_NAME`, r.schema))
}

// ListFunctionNames reads user-defined function names from readers that support
// routine inventory. Unsupported readers return an empty inventory.
func ListFunctionNames(ctx context.Context, r Reader) ([]string, error) {
	reader, ok := r.(interface {
		ListFunctionNames(context.Context) ([]string, error)
	})
	if !ok {
		return nil, nil
	}
	names, err := reader.ListFunctionNames(ctx)
	if err != nil {
		return nil, err
	}
	return names, nil
}

func (r *MySQLReader) ListFunctionNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.queryContext(ctx, `SELECT ROUTINE_NAME FROM INFORMATION_SCHEMA.ROUTINES
		WHERE ROUTINE_SCHEMA = ? AND ROUTINE_TYPE = 'FUNCTION' ORDER BY ROUTINE_NAME`, r.dbName))
}

func (r *SQLServerReader) ListFunctionNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx, `SELECT name FROM sys.objects
		WHERE type IN ('FN','IF','TF','FS','FT') AND is_ms_shipped = 0`+r.schemaFilter("schema_id")+` ORDER BY name`, r.schemaArgs()...))
}

func (r *OracleReader) ListFunctionNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx, `SELECT OBJECT_NAME FROM ALL_OBJECTS
		WHERE OWNER = :1 AND OBJECT_TYPE = 'FUNCTION' ORDER BY OBJECT_NAME`, r.owner))
}

func (r *DaMengReader) ListFunctionNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx, `SELECT OBJECT_NAME FROM ALL_OBJECTS
		WHERE OWNER = ? AND OBJECT_TYPE = 'FUNCTION' ORDER BY OBJECT_NAME`, r.schema))
}

func scanRoutineNames(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return names, nil
}
