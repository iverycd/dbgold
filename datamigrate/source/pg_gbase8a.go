package source

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// PGGBase8aReader is scoped to a single plan. Keep the original catalog
// descriptors separate from the transfer types consumed by the 8a writer.
type PGGBase8aReader struct {
	*PostgresReader
	dataOnly bool
	mu       sync.Mutex
	tables   map[string]*pg8aTable
	warnings map[string][]string
}

type pg8aTable struct {
	PGTable
	leafDDL []string
}

var _ GBase8aTableSource = (*PGGBase8aReader)(nil)

func NewPGGBase8aReader(r *PostgresReader, dataOnly bool) *PGGBase8aReader {
	return &PGGBase8aReader{PostgresReader: r, dataOnly: dataOnly, tables: make(map[string]*pg8aTable), warnings: make(map[string][]string)}
}

func (r *PGGBase8aReader) CheckGBase8aSource(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// DBType is shared by the entire PG family. detectProfile has queried
	// version() and the actual catalog on the selected connection.
	p := r.profile
	if p.Product != "postgres" || p.Catalog != "pg_catalog" || !strings.HasPrefix(p.Version, "PostgreSQL ") {
		return "", fmt.Errorf("GBase 8a 迁移需要 PostgreSQL 源库，当前为 %s %s", p.Product, p.Version)
	}
	for _, vendor := range []string{"opengauss", "gaussdb", "highgo", "vastbase", "gbase", "seabox", "kingbase", "greenplum", "cockroachdb", "redshift"} {
		if strings.Contains(strings.ToLower(p.Version), vendor) {
			return "", fmt.Errorf("GBase 8a 迁移未支持该 PostgreSQL 兼容产品 %s", p.Version)
		}
	}
	return p.Version, nil
}

func (r *PGGBase8aReader) ListTables(ctx context.Context) ([]string, error) {
	return r.ListTablesByName(ctx, nil)
}

func (r *PGGBase8aReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	if names != nil && len(names) == 0 {
		return nil, nil
	}
	// Exclude physical descendants even when their root is in another
	// schema. A selected but unreadable root must receive its own diagnostic.
	query := "SELECT c.relname FROM " + r.qcat("pg_class") + " c JOIN " + r.qcat("pg_namespace") + " n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind IN ('r','p')"
	if r.profile.Fields["pg_class.relispartition"] {
		query += " AND NOT c.relispartition"
	}
	query, args := r.pgTableMetadataQuery(query+" ORDER BY c.relname", "c.relname", names)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (r *PGGBase8aReader) GBase8aWarnings(table string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.warnings[table])
}

// The scoped reader stops at an unreadable or RLS-protected table. Never
// enumerate unrelated views, routines or independent sequences in this path.
func (r *PGGBase8aReader) snapshot(ctx context.Context, name string) (*pg8aTable, error) {
	if name == "" {
		return nil, fmt.Errorf("需要指定 PostgreSQL 源表")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	t := r.tables[name]
	r.mu.Unlock()
	if t != nil {
		return t, nil
	}
	opt := PGSnapshotOptions{Tables: []string{name}, ScopeTableMetadata: true, ViewDefinitions: []string{}, columnSequencesOnly: true, DataOnly: r.dataOnly}
	snap, err := r.readPGSnapshotForTarget(ctx, map[string]bool{name: true}, true, true, &opt)
	if err != nil {
		return nil, err
	}
	if len(snap.Tables) != 1 {
		return nil, fmt.Errorf("无法确认 PostgreSQL 源表 %s 的唯一身份", name)
	}
	t = &pg8aTable{PGTable: snap.Tables[0]}
	t.Unsupported = append(t.Unsupported, snap.Objects...)
	for _, o := range t.Unsupported {
		if o.Reason == "" {
			continue
		}
		// Sequence state is optional. Failure to prove safe continuation
		// downgrades the column in GBase8aAutoValues.
		if o.Kind == "sequence" {
			continue
		}
		return nil, fmt.Errorf("表 %s 的 %s 元数据不可用，%s", name, o.Name, o.Reason)
	}
	if t.PartitionChild || t.Kind == "p" && t.Info.Partition == nil || t.Kind == "r" && t.Inherits || t.Kind != "p" && t.Kind != "r" {
		return nil, fmt.Errorf("表 %s 不是可独立迁移的 PostgreSQL 普通表或声明式分区根表", name)
	}
	if p := t.Info.Partition; p != nil && p.Unsupported == "" {
		pg8aNumericBounds(p)
		if err := r.pg8aCheckLeaves(ctx, t); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	r.tables[name] = t
	r.mu.Unlock()
	return t, nil
}

func (r *PGGBase8aReader) GBase8aForeignKeys(ctx context.Context, name string) ([]FKInfo, error) {
	t, err := r.snapshot(ctx, name)
	if err != nil {
		return nil, err
	}
	return slices.Clone(t.ForeignKeys), nil
}

func (r *PGGBase8aReader) PartitionHasChecks(ctx context.Context, name string) (bool, error) {
	t, err := r.snapshot(ctx, name)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(t.Checks, func(o PGObject) bool { return o.Kind == "check" }), nil
}

func (r *PGGBase8aReader) GetPrimaryKey(ctx context.Context, name string) ([]string, error) {
	t, err := r.snapshot(ctx, name)
	if err != nil {
		return nil, err
	}
	for _, idx := range t.Indexes {
		if idx.IsPrimary {
			if idx.PG != nil && idx.PG.KeyCount > 0 && idx.PG.KeyCount < len(idx.Columns) {
				return slices.Clone(idx.Columns[:idx.PG.KeyCount]), nil
			}
			return slices.Clone(idx.Columns), nil
		}
	}
	return nil, nil
}

func (r *PGGBase8aReader) PartitionIndexes(ctx context.Context, name string) ([]IndexInfo, error) {
	t, err := r.snapshot(ctx, name)
	if err != nil {
		return nil, err
	}
	// The shared planner renames target columns in place.
	out := slices.Clone(t.Indexes)
	for i := range out {
		idx := &out[i]
		idx.Columns = slices.Clone(idx.Columns)
		p := idx.PG
		if p == nil || idx.Unsupported != "" {
			continue
		}
		switch {
		case p.Predicate != "" || p.Expressions != "":
			idx.Unsupported = "部分或表达式索引无法等价转换为 GBase 8a 全局哈希索引"
		case p.KeyCount != len(idx.Columns):
			if idx.IsPrimary && p.KeyCount > 0 && p.KeyCount < len(idx.Columns) {
				idx.Columns = idx.Columns[:p.KeyCount]
			}
			idx.Unsupported = "GBase 8a 无法保留 INCLUDE 索引"
		case !p.Valid || p.NonDefaultOpClass || p.NonDefaultCollation:
			idx.Unsupported = "无效索引或自定义运算符类、排序规则无法等价转换为 GBase 8a 全局哈希索引"
		}
	}
	return out, nil
}

// GetTableSourceDDL is diagnostic only. In particular, preserve defaults and
// constraint definitions as deparsed by PostgreSQL, never as target SQL.
func (r *PGGBase8aReader) GetTableSourceDDL(ctx context.Context, name string) (string, error) {
	t, err := r.snapshot(ctx, name)
	if err != nil {
		return "", err
	}
	q := QuotePGIdent
	qual := q(r.schema) + "." + q(name)
	var defs, indexes []string
	for _, c := range t.Info.Columns {
		d := q(c.Name) + " " + c.FormattedType
		switch {
		case c.Identity == "a":
			d += " GENERATED ALWAYS AS IDENTITY"
		case c.Identity == "d":
			d += " GENERATED BY DEFAULT AS IDENTITY"
		case c.Generated != "" && c.Default != nil:
			d += " GENERATED ALWAYS AS (" + *c.Default + ")"
			if c.Generated == "v" {
				d += " VIRTUAL"
			} else {
				d += " STORED"
			}
		case c.Default != nil:
			d += " DEFAULT " + *c.Default
		}
		if !c.IsNullable {
			d += " NOT NULL"
		}
		defs = append(defs, d)
	}
	for _, idx := range t.Indexes {
		if p := idx.PG; p != nil && p.ConstraintName != "" {
			var def string
			if err := r.db.QueryRowContext(ctx, "SELECT pg_get_constraintdef(oid) FROM "+r.qcat("pg_constraint")+" WHERE conrelid=$1 AND conname=$2 AND contype IN ('p','u')", t.OID, p.ConstraintName).Scan(&def); err != nil {
				return "", err
			}
			defs = append(defs, "CONSTRAINT "+q(p.ConstraintName)+" "+def)
		} else if idx.Definition != "" {
			indexes = append(indexes, idx.Definition+";")
		}
	}
	for _, fk := range t.ForeignKeys {
		if fk.PG != nil {
			defs = append(defs, "CONSTRAINT "+q(fk.ConstraintName)+" "+fk.PG.Definition)
		}
	}
	for _, o := range t.Checks {
		defs = append(defs, "CONSTRAINT "+q(o.Name)+" "+o.Definition)
	}
	ddl := "CREATE TABLE " + qual + " (\n  " + strings.Join(defs, ",\n  ") + "\n)"
	if p := t.Info.Partition; p != nil && p.SourceDDL != "" {
		ddl += " PARTITION BY " + p.SourceDDL
	}
	return strings.Join(append(append([]string{ddl + ";"}, t.leafDDL...), indexes...), "\n"), nil
}
