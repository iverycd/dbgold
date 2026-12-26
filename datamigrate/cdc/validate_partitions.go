package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
)

// CDC compares the two complete states at a fixed watermark. Its target
// contains the initial baseline and subsequent inserts, updates and deletes.
// Neither an append delta nor the number of DML events is a row-count baseline.
func validateCutoverCounts(ctx context.Context, src, dst *sql.DB, cfg Config, names []string) ([]CountValidation, bool, error) {
	if cfg.TargetDBType == "" {
		cfg.TargetDBType = "postgres"
	}
	results := make([]CountValidation, 0, len(names))
	match := len(names) > 0
	dstSchema := targetSchemaName(cfg)
	for batch := range slices.Chunk(names, 256) {
		if err := ctx.Err(); err != nil {
			return results, false, err
		}
		mapped := make([]string, len(batch))
		for i, name := range batch {
			mapped[i] = targetObjectName(cfg, name)
		}
		srcPlain, err := source.ReadNonPartitionedTables(ctx, src, "mysql", cfg.SourceDatabase, batch)
		if err != nil {
			return results, false, fmt.Errorf("读取源分区清单失败: %w", err)
		}
		dstPlain, err := source.ReadNonPartitionedTables(ctx, dst, cfg.TargetDBType, dstSchema, mapped)
		if err != nil {
			return results, false, fmt.Errorf("读取目标分区清单失败: %w", err)
		}
		for i, name := range batch {
			if err := ctx.Err(); err != nil {
				return results, false, err
			}
			item := CountValidation{Table: name}
			left, err := countCutoverTable(ctx, src, "mysql", cfg.SourceDatabase, name, srcPlain[name], dstPlain[mapped[i]])
			if err != nil {
				item.Error = "源库计数失败: " + err.Error()
			} else {
				item.Source = left.total
				right, err := countCutoverTable(ctx, dst, cfg.TargetDBType, dstSchema, mapped[i], dstPlain[mapped[i]], false)
				if err != nil {
					item.Error = "目标库计数失败: " + err.Error()
				} else {
					item = compareCutoverCounts(cfg, name, left, right)
				}
			}
			results = append(results, item)
			match = match && item.Match
		}
	}
	if err := ctx.Err(); err != nil {
		return results, false, err
	}
	return results, match, nil
}

type cutoverCount struct {
	total  int64
	spec   *source.PartitionSpec
	leaves map[string]int64
}

func countCutoverTable(ctx context.Context, db *sql.DB, product, schema, name string, plain, totalsOnly bool) (cutoverCount, error) {
	var spec *source.PartitionSpec
	if !plain {
		var err error
		if product == "mysql" && totalsOnly {
			spec, err = readMySQLCountLeaves(ctx, db, schema, name)
		} else {
			spec, err = source.ReadPartitionMetadata(ctx, db, product, schema, name)
			if err == nil && product == "mysql" && spec != nil && spec.Unsupported != "" {
				// A key expression may be impossible to translate while
				// MySQL can still address every physical leaf by name.
				spec, err = readMySQLCountLeaves(ctx, db, schema, name)
			}
		}
		if err != nil {
			return cutoverCount{}, err
		}
	}
	return countCutoverLayout(ctx, db, product, schema, name, spec)
}

// A plain target has no routing to compare. Fetch only the physical names
// and skip SHOW CREATE, partition key parsing and column metadata entirely.
// MySQL PARTITION accepts both partition names and subpartition names.
func readMySQLCountLeaves(ctx context.Context, db *sql.DB, schema, name string) (*source.PartitionSpec, error) {
	rows, err := db.QueryContext(ctx, `SELECT PARTITION_NAME,SUBPARTITION_NAME
        FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA=? AND TABLE_NAME=?
        AND BINARY TABLE_SCHEMA=BINARY ? AND BINARY TABLE_NAME=BINARY ?
        ORDER BY PARTITION_ORDINAL_POSITION,SUBPARTITION_ORDINAL_POSITION`, schema, name, schema, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	spec := &source.PartitionSpec{}
	for rows.Next() {
		var part, sub sql.NullString
		if err := rows.Scan(&part, &sub); err != nil {
			return nil, err
		}
		if part.String == "" || sub.Valid && sub.String == "" {
			return nil, fmt.Errorf("源表 %s 的叶分区目录不完整或已变化", name)
		}
		leaf := part.String
		if sub.Valid {
			leaf = sub.String
		}
		spec.Partitions = append(spec.Partitions, source.Partition{Schema: schema, Name: leaf})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(spec.Partitions) == 0 {
		return nil, fmt.Errorf("源表 %s 缺少可见的分区目录", name)
	}
	return spec, nil
}

func countCutoverLayout(ctx context.Context, db *sql.DB, product, schema, name string, spec *source.PartitionSpec) (cutoverCount, error) {
	if spec == nil {
		quote := quoteIdent
		if product == "mysql" {
			quote = func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
		}
		var count int64
		err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quote(schema)+"."+quote(name)).Scan(&count)
		if err == nil && count < 0 {
			err = fmt.Errorf("表 %s 行数不能为负数", name)
		}
		return cutoverCount{total: count}, err
	}
	leaves, err := source.CountPartitionRows(source.WithBatchedPartitionCounts(ctx), db, product, schema, name, spec)
	if err != nil {
		return cutoverCount{}, err
	}
	if len(leaves) == 0 {
		return cutoverCount{}, fmt.Errorf("表 %s 缺少可核验的叶分区", name)
	}
	count := cutoverCount{spec: spec, leaves: leaves}
	for _, n := range leaves {
		if n < 0 || n > math.MaxInt64-count.total {
			return cutoverCount{}, fmt.Errorf("表 %s 分区行数无效或汇总溢出", name)
		}
		count.total += n
	}
	return count, nil
}

// A CDC checkpoint has no ordinary migration partition mapping. Prove
// identical routing first. Names alone, hash bucket numbers, arbitrary
// expressions and differently collated keys cannot provide that proof.
func comparableLeaves(cfg Config, spec *source.PartitionSpec, schema string, fromSource bool) (*source.PartitionSpec, []string) {
	normalized, err := partition.CanonicalSpec(spec)
	if err != nil || normalized == nil {
		return nil, nil
	}
	var leaves []string
	var visit func(*source.PartitionSpec) bool
	visit = func(s *source.PartitionSpec) bool {
		s.Method = strings.TrimSuffix(s.Method, " COLUMNS")
		if (s.Method != "RANGE" && s.Method != "LIST") || len(s.Keys) == 0 || len(s.Partitions) == 0 || s.Automatic != "" || s.Interval != nil {
			return false
		}
		s.RowMovement = ""
		for i, key := range s.Keys {
			if key.Column == "" || key.Collation != "" {
				return false
			}
			if fromSource {
				s.Keys[i].Column = targetObjectName(cfg, key.Column)
			}
		}
		for i := range s.Partitions {
			p := &s.Partitions[i]
			incompleteRange := s.Method == "RANGE" && (len(p.Lower) != len(s.Keys) || len(p.Upper) != len(s.Keys))
			incompleteList := s.Method == "LIST" && len(p.Values) == 0
			if p.Name == "" || !p.Default && (incompleteRange || incompleteList) {
				return false
			}
			if p.Subpartition != nil {
				if !visit(p.Subpartition) {
					return false
				}
			} else {
				owner := p.Schema
				if owner == "" {
					owner = schema
				}
				leaves = append(leaves, partition.LeafKey(owner, p.Name))
			}
			p.Schema, p.Name, p.Ordinal = "", "", i+1
		}
		return true
	}
	if !visit(normalized) {
		return nil, nil
	}
	return normalized, leaves
}

func compareCutoverCounts(cfg Config, name string, left, right cutoverCount) CountValidation {
	item := CountValidation{Table: name, Source: left.total, Target: right.total, Match: left.total == right.total}
	if left.spec == nil && right.spec == nil {
		return item
	}
	item.PartitionCheck = "分区布局不同或无法逐一对应，按整表汇总比对"
	if left.spec == nil || right.spec == nil {
		return item
	}
	src, srcKeys := comparableLeaves(cfg, left.spec, cfg.SourceDatabase, true)
	dst, dstKeys := comparableLeaves(cfg, right.spec, targetSchemaName(cfg), false)
	if src == nil || dst == nil || len(srcKeys) != len(dstKeys) || partition.Equivalent(src, dst) != nil {
		return item
	}
	item.PartitionCheck = fmt.Sprintf("已逐一核对 %d 个叶分区", len(srcKeys))
	for i, key := range srcKeys {
		a, ok1 := left.leaves[key]
		b, ok2 := right.leaves[dstKeys[i]]
		if !ok1 || !ok2 || a != b {
			item.Match = false
			if !ok1 || !ok2 {
				item.Error = fmt.Sprintf("叶分区 %s 或 %s 缺少计数", key, dstKeys[i])
			} else {
				item.Error = fmt.Sprintf("叶分区行数不一致，%s=%d，%s=%d", key, a, dstKeys[i], b)
			}
			break
		}
	}
	return item
}
