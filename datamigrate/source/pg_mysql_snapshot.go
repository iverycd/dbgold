package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/failure"
	"github.com/lib/pq"
)

// PGMySQLSnapshotOptions selects the tables and view definitions used by the
// MySQL migration plan. Nil Tables or ViewDefinitions select all of that kind.
// ViewIdentities also includes the named views for validating saved exclusions.
type PGMySQLSnapshotOptions = PGSnapshotOptions

type PGSnapshotOptions struct {
	pgFamily              bool
	pgFamilyObjects       []string
	columnSequencesOnly   bool
	Tables                []string
	Strict                bool
	ReadTriggers          bool
	ViewDefinitions       []string
	ViewIdentities        []string
	ScopeTableMetadata    bool
	DataOnly              bool
	ReadSecondaryIndexes  bool
	ReadChecks            bool
	TriggerIdentityTables []string
}

func (r *PostgresReader) ReadPGMySQLSnapshot(ctx context.Context, options PGMySQLSnapshotOptions) (*PGSnapshot, error) {
	var selected map[string]bool
	if options.Tables != nil {
		selected = make(map[string]bool, len(options.Tables))
		for _, name := range options.Tables {
			selected[name] = true
		}
	}
	snap, err := r.readPGSnapshotForTarget(ctx, selected, !options.Strict, false, &options)
	if err != nil {
		return nil, err
	}
	if r.profile.Product == "kingbase" {
		if err := r.normalizeKingbaseMySQLDomains(ctx, snap); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

func (r *PostgresReader) readPGMySQLSnapshotObjects(ctx context.Context, snap *PGSnapshot, options PGMySQLSnapshotOptions) error {
	if options.ReadTriggers {
		var tables []string
		if options.ScopeTableMetadata && options.Tables != nil {
			tables = slices.Clone(options.Tables)
			if options.DataOnly {
				tables = tables[:0]
			}
			tables = append(tables, options.TriggerIdentityTables...)
		}
		if err := r.readPGMySQLTriggerIdentities(ctx, snap, tables); err != nil {
			return fmt.Errorf("读取源库触发器名称: %w", err)
		}
	}
	return r.readPGMySQLViews(ctx, snap, options)
}

func (r *PostgresReader) readPGMySQLTriggerIdentities(ctx context.Context, snap *PGSnapshot, tables []string) error {
	query := `SELECT t.relname,g.tgname FROM ` + r.qcat("pg_trigger") + ` g JOIN ` + r.qcat("pg_class") + ` t ON t.oid=g.tgrelid JOIN ` + r.qcat("pg_namespace") + ` n ON n.oid=t.relnamespace WHERE n.nspname=$1 AND NOT g.tgisinternal ORDER BY t.relname,g.tgname`
	query, args := r.pgTableMetadataQuery(query, "t.relname", tables)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		o := PGObject{Kind: "trigger", Reason: "触发器需要人工适配"}
		if err := rows.Scan(&o.Table, &o.Name); err != nil {
			return err
		}
		snap.Objects = append(snap.Objects, o)
	}
	return pgFinishOptionalRows(rows)
}

func (r *PostgresReader) readPGMySQLViews(ctx context.Context, snap *PGSnapshot, options PGMySQLSnapshotOptions) error {
	definition := `pg_get_viewdef(c.oid,true)`
	args := []any{r.schema}
	var filter string
	switch {
	case options.ViewDefinitions == nil:
	case len(options.ViewDefinitions) == 0 && len(options.ViewIdentities) == 0:
		return nil
	case len(options.ViewDefinitions) == 0:
		definition = `NULL::text`
		filter = ` AND c.relname::text=ANY($2::text[])`
		args = append(args, pq.Array(options.ViewIdentities))
	case len(options.ViewIdentities) == 0:
		filter = ` AND c.relname::text=ANY($2::text[])`
		args = append(args, pq.Array(options.ViewDefinitions))
	default:
		definition = `CASE WHEN c.relname::text=ANY($2::text[]) THEN pg_get_viewdef(c.oid,true) END`
		filter = ` AND (c.relname::text=ANY($2::text[]) OR c.relname::text=ANY($3::text[]))`
		args = append(args, pq.Array(options.ViewDefinitions), pq.Array(options.ViewIdentities))
	}
	query := `SELECT c.relname,` + definition + ` FROM ` + r.qcat("pg_class") + ` c JOIN ` + r.qcat("pg_namespace") + ` n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind='v'` + filter + ` ORDER BY c.relname`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("读取源库视图元数据: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v ViewInfo
		var raw sql.NullString
		if err := rows.Scan(&v.ViewName, &raw); err != nil {
			return fmt.Errorf("读取源库视图元数据: %w", err)
		}
		if options.ViewDefinitions == nil || slices.Contains(options.ViewDefinitions, v.ViewName) {
			if !raw.Valid || strings.TrimSpace(raw.String) == "" {
				if options.Strict {
					return fmt.Errorf("视图 %s 定义不可读取", v.ViewName)
				}
				v.Unsupported = "视图定义不可读取"
			} else {
				v.Definition = strings.TrimRight(strings.TrimSpace(raw.String), ";")
			}
		}
		snap.Views = append(snap.Views, v)
	}
	if err := pgFinishOptionalRows(rows); err != nil {
		return fmt.Errorf("读取源库视图元数据: %w", err)
	}
	for i := range snap.Views {
		v := &snap.Views[i]
		if v.Definition == "" {
			continue
		}
		info, err := r.pgColumnsForTarget(ctx, v.ViewName, options.columnSequencesOnly)
		if err != nil {
			err = fmt.Errorf("读取视图 %s 列元数据: %w", v.ViewName, err)
			if options.Strict || failure.IsTaskError(err) {
				return err
			}
			v.Unsupported = err.Error()
			continue
		}
		v.Columns = info.Columns
	}
	return nil
}
