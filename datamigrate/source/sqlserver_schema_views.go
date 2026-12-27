package source

import (
	"context"
	"database/sql"
	"strings"
)

// ListViewNames is used by the picker before any definitions are selected.
func (r *SQLServerReader) ListViewNames(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT DISTINCT name FROM sys.views WHERE is_ms_shipped=0"+r.schemaFilter("schema_id")+" ORDER BY name", r.schemaArgs()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (r *SQLServerDamengReader) ListViewNames(ctx context.Context) ([]string, error) {
	if r.schema != "" {
		return r.SQLServerReader.ListViewNames(ctx)
	}
	return scanRoutineNames(r.querySchema(ctx, "SELECT name FROM sys.views WHERE is_ms_shipped=0 AND schema_id=SCHEMA_ID(@sourceSchema) ORDER BY name"))
}

// Unqualified references can resolve to dbo even inside a different schema.
// Inspect the resolved dependency, not just the spelling in the view text.
// Keep unsupported views in the inventory for reporting and manual repair.
const sqlServerSchemaViews = `SELECT v.name,m.definition,CASE WHEN EXISTS (
 SELECT 1 FROM sys.sql_expression_dependencies d
 LEFT JOIN sys.objects o ON d.referenced_id=o.object_id
 WHERE d.referencing_id=v.object_id AND d.referenced_class=1 AND (
 d.referenced_server_name IS NOT NULL OR d.referenced_database_name IS NOT NULL
 OR o.schema_id<>v.schema_id OR o.type='SN'
 OR (d.referenced_schema_name IS NOT NULL AND d.referenced_schema_name<>SCHEMA_NAME(v.schema_id))))
 THEN 1 ELSE 0 END
 FROM sys.views v LEFT JOIN sys.sql_modules m ON m.object_id=v.object_id
 WHERE v.is_ms_shipped=0 AND v.schema_id=SCHEMA_ID(@sourceSchema)`

// nil means the whole schema. Explicit names are bound in bounded batches.
func (r *SQLServerReader) queryViews(ctx context.Context, query, order string, names []string, visit func(*sql.Rows) error) error {
	if names != nil {
		return querySQLServerBatches(ctx, r.db, query+" AND v.name IN (@scope)"+order, distinctSQLServerNames(names), visit, r.schemaArgs()...)
	}
	rows, err := r.db.QueryContext(ctx, query+order, r.schemaArgs()...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err = visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (r *SQLServerReader) scopedViews(ctx context.Context, names []string) ([]ViewInfo, error) {
	var out []ViewInfo
	err := r.queryViews(ctx, sqlServerSchemaViews, " ORDER BY v.name", names, func(rows *sql.Rows) error {
		var v ViewInfo
		var def sql.NullString
		var external bool
		if err := rows.Scan(&v.ViewName, &def, &external); err != nil {
			return err
		}
		v.Definition = def.String
		switch {
		case !def.Valid || strings.TrimSpace(def.String) == "":
			v.Unsupported = "SQL Server 视图定义不可读取或已加密"
		case external:
			v.Unsupported = "SQL Server 视图含跨库、跨 Schema 或同义词依赖，需要人工适配"
		}
		out = append(out, v)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SQLServerViewsByName limits explicit migrations to the requested objects.
// The target-specific adapters retain their legacy inventory for old jobs.
func (r *SQLServerReader) SQLServerViewsByName(ctx context.Context, target string, names []string) ([]ViewInfo, error) {
	if r.schema == "" {
		return r.GetViewsForTarget(ctx, target)
	}
	views, err := r.scopedViews(ctx, names)
	if target == "oscar" {
		for i := range views {
			views[i].Definition = transformSQLServerViewDef(views[i].Definition)
		}
	}
	return views, err
}

func (r *SQLServerDamengReader) SQLServerViewsByName(ctx context.Context, _ string, names []string) ([]ViewInfo, error) {
	if r.schema == "" {
		return r.GetViews(ctx)
	}
	return r.scopedViews(ctx, names)
}
