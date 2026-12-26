package source

import (
	"context"
	"fmt"
	"strings"
)

// pg_get_expr quotes NUMERIC boundaries. A typmod such as numeric(8,0)
// prevents the generic catalog reader from tagging these as numbers. Preserve
// the original order and leave every non-integral value for strict rejection.
func pg8aNumericBounds(p *PartitionSpec) {
	if p == nil || len(p.Keys) != 1 || !strings.HasPrefix(p.Keys[0].DataType, "numeric(") {
		return
	}
	normalize := func(values []PartitionValue) {
		for i, v := range values {
			if v.Kind != "string" && v.Kind != "number" {
				continue
			}
			if s, err := gbase8aDecimalText(v.Text); err == nil && !strings.Contains(s, ".") {
				values[i] = PartitionValue{Kind: "number", Text: s}
			}
		}
	}
	for _, part := range p.Partitions {
		normalize(part.Lower)
		normalize(part.Upper)
		for _, tuple := range part.Values {
			normalize(tuple)
		}
	}
}

// The execution check must re-read the catalog, not the frozen snapshot.
func (r *PGGBase8aReader) PartitionMetadata(ctx context.Context, table string) (*PartitionSpec, error) {
	p, err := r.PostgresReader.PartitionMetadata(ctx, table)
	if err != nil || p == nil || p.Unsupported != "" {
		return p, err
	}
	pg8aNumericBounds(p)
	r.mu.Lock()
	t := r.tables[table]
	r.mu.Unlock()
	if t != nil {
		fresh := &pg8aTable{PGTable: PGTable{OID: t.OID, Info: TableDDLInfo{TableName: table, Partition: p}}}
		if err := r.pg8aCheckLeaves(ctx, fresh); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Direct leaf reads have different permission and row-security checks from a
// SELECT through the root. A root privilege alone cannot prove a complete copy.
func (r *PGGBase8aReader) pg8aCheckLeaves(ctx context.Context, t *pg8aTable) error {
	spec := t.Info.Partition
	query := `SELECT n.nspname,c.relname,c.relkind,c.relrowsecurity,has_schema_privilege(n.oid,'USAGE') AND has_table_privilege(c.oid,'SELECT'),pg_get_expr(c.relpartbound,c.oid)
 FROM pg_catalog.pg_inherits h JOIN pg_catalog.pg_class c ON c.oid=h.inhrelid
 JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE h.inhparent=$1 ORDER BY c.oid`
	rows, err := r.db.QueryContext(ctx, query, t.OID)
	if err != nil {
		return err
	}
	defer rows.Close()
	parent := QuotePGIdent(r.schema) + "." + QuotePGIdent(t.Info.TableName)
	for rows.Next() {
		var schema, leaf, kind, bound string
		var secured, readable bool
		if err := rows.Scan(&schema, &leaf, &kind, &secured, &readable, &bound); err != nil {
			return err
		}
		i := len(t.leafDDL)
		if i >= len(spec.Partitions) || spec.Partitions[i].Schema != schema || spec.Partitions[i].Name != leaf {
			return fmt.Errorf("源表 %s 的物理分区在预检期间发生变化", parent)
		}
		q := QuotePGIdent(schema) + "." + QuotePGIdent(leaf)
		t.leafDDL = append(t.leafDDL, "CREATE TABLE "+q+" PARTITION OF "+parent+" "+bound+";")
		if kind != "r" || secured || !readable {
			spec.Unsupported = fmt.Sprintf("分区 %s 不是可直接完整读取的普通叶分区，请检查子分区、外部表、schema USAGE 及 SELECT 权限及行级安全策略", q)
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(t.leafDDL) != len(spec.Partitions) {
		return fmt.Errorf("源表 %s 的物理分区数量在预检期间发生变化", parent)
	}
	return nil
}

func (r *PGGBase8aReader) GBase8aLeafCounts(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	if spec != nil {
		return r.CountPartitionRows(ctx, table, spec)
	}
	n, err := r.CountRows(ctx, table)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"": n}, nil
}

func pg8aProjection(c ColumnInfo) string {
	q := QuotePGIdent(c.Name)
	switch c.DataType {
	case "int2", "int4", "int8", "numeric", "decimal", "uuid", "json", "jsonb", "bit", "varbit", "time":
		return q + "::pg_catalog.text AS " + q
	case "bool", "boolean":
		return q + "::pg_catalog.int4 AS " + q
	case "timestamptz":
		return "(" + q + " AT TIME ZONE 'UTC') AS " + q
	case "float4":
		// Make PostgreSQL widen the stored value before text rendering.
		return q + "::pg_catalog.float8 AS " + q
	}
	// bpchar::text would strip trailing spaces. Keep binary values in lib/pq's
	// native BYTEA path so an empty byte slice stays distinct from NULL.
	return q
}

func (r *PGGBase8aReader) StreamGBase8aRows(ctx context.Context, table, leaf string, columns []ColumnInfo, batchSize int, consume func([][]any) error) error {
	if table == "" || len(columns) == 0 || batchSize <= 0 || consume == nil {
		return fmt.Errorf("表 %s 的 PostgreSQL 读取参数无效", table)
	}
	t, err := r.snapshot(ctx, table)
	if err != nil {
		return err
	}
	schema, relation, only := r.schema, table, ""
	if leaf != "" {
		p := t.Info.Partition
		if p == nil || p.Unsupported != "" {
			return fmt.Errorf("源表 %s 缺少完整分区定义", table)
		}
		found := false
		for _, part := range p.Partitions {
			if part.Name != leaf {
				continue
			}
			if found || part.Schema == "" || part.Subpartition != nil {
				return fmt.Errorf("无法确认表 %s 的唯一物理叶分区 %s", table, leaf)
			}
			schema, relation, only = part.Schema, part.Name, "ONLY "
			found = true
		}
		if !found {
			return fmt.Errorf("叶分区 %s 不属于源表 %s", leaf, table)
		}
	}
	source := make(map[string]ColumnInfo, len(t.Info.Columns))
	for _, c := range t.Info.Columns {
		source[c.Name] = c
	}
	projection := make([]string, len(columns))
	var decimalCols []int
	for i, mapped := range columns {
		c, ok := source[mapped.Name]
		if !ok {
			return fmt.Errorf("源表 %s 缺少列 %s", table, mapped.Name)
		}
		projection[i] = pg8aProjection(c)
		if c.DataType == "numeric" || c.DataType == "decimal" {
			decimalCols = append(decimalCols, i)
		}
	}
	query := "SELECT " + strings.Join(projection, ", ") + " FROM " + only + QuotePGIdent(schema) + "." + QuotePGIdent(relation)
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	format := streamRowFormat{emptyNilBytes: true, maxBatchBytes: 8 << 20, isolateLargeRows: true}
	return streamSQLBatches(ctx, rows, batchSize, nil, format, nil, func(names, _ []string, batch [][]any) error {
		if len(names) != len(columns) {
			return fmt.Errorf("表 %s 的实际读取列数发生变化", table)
		}
		for _, row := range batch {
			for _, i := range decimalCols {
				if row[i] == nil {
					continue
				}
				s, err := gbase8aDecimalText(row[i])
				if err != nil {
					return fmt.Errorf("列 %s.%s 无法保留精确值: %w", table, columns[i].Name, err)
				}
				row[i] = s
			}
		}
		return consume(batch)
	})
}
