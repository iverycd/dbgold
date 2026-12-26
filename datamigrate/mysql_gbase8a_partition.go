package datamigrate

import (
	"context"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
)

type gbase8aPartitionSource interface {
	PartitionMetadata(context.Context, string) (*source.PartitionSpec, error)
	GBase8aLeafCounts(context.Context, string, *source.PartitionSpec) (map[string]int64, error)
	StreamGBase8aRows(context.Context, string, string, []source.ColumnInfo, int, func([][]any) error) error
}

type gbase8aPartitionTarget interface {
	Schema() string
	GBase8aPartitionMetadata(context.Context, string) (*source.PartitionSpec, error)
	GBase8aLeafCounts(context.Context, string, *source.PartitionSpec) (map[string]int64, error)
}

// Keep ordinary and partitioned copies on the same accounting path. A single
// empty mapping denotes an ordinary table, never an unrecognized partition.
type gbase8aPartitionPlan struct {
	*PartitionTableResult
	Clause          string
	committedByLeaf map[string]int64
	countsRead      bool
}

func planGBase8aPartitions(info *source.TableDDLInfo, lowerCase bool, existingTypes map[string]string) (*gbase8aPartitionPlan, error) {
	return planGBase8aSourcePartitions("mysql", info, lowerCase, existingTypes)
}

func planGBase8aSourcePartitions(product string, info *source.TableDDLInfo, lowerCase bool, existingTypes map[string]string) (*gbase8aPartitionPlan, error) {
	if info == nil || info.TableName == "" {
		return nil, fmt.Errorf("源表元数据为空")
	}
	dst := info.TableName
	if lowerCase {
		dst = strings.ToLower(dst)
	}
	p := &gbase8aPartitionPlan{PartitionTableResult: &PartitionTableResult{
		SourceTable: info.TableName, TargetTable: dst, Status: "ordinary", ReadStrategy: "stream",
		Source: source.ClonePartitionSpec(info.Partition),
	}}
	if info.Partition == nil {
		return p, nil
	}
	var err error
	p.Plan, p.Clause, err = partition.CompileGBase8aSource(product, info, lowerCase, existingTypes)
	if err != nil {
		p.Status, p.Error = "blocked", err.Error()
		return p, err
	}
	p.Status = "ready"
	return p, nil
}

func (p *gbase8aPartitionPlan) Report() *PartitionTableResult {
	if p == nil || p.Source == nil {
		return nil
	}
	return p.PartitionTableResult
}

func (p *gbase8aPartitionPlan) Bind(schema string, statements []dialect.Statement) error {
	if p.Source == nil {
		return nil
	}
	if p.Plan == nil || schema == "" {
		return fmt.Errorf("未生成表 %s 的目标库分区映射", p.SourceTable)
	}
	for i := range p.Plan.Mapping {
		p.Plan.Mapping[i].TargetSchema = schema
		p.Plan.Target.Partitions[i].Schema = schema
	}
	plan, err := p.Plan.WithStatements(statements)
	if err != nil {
		return err
	}
	p.Plan = plan
	return nil
}

func (p *gbase8aPartitionPlan) CheckSource(ctx context.Context, r gbase8aPartitionSource) error {
	actual, err := r.PartitionMetadata(ctx, p.SourceTable)
	if err != nil {
		return fmt.Errorf("读取源表 %s 的分区定义: %w", p.SourceTable, err)
	}
	if err = partition.Equivalent(p.Source, actual); err != nil {
		return fmt.Errorf("源表 %s 的分区定义已发生变化: %w", p.SourceTable, err)
	}
	// CanonicalSpec ignores the key storage type for RANGE/LIST because
	// source and target types may differ. Comparing source to source must not.
	if p.Source != nil && actual.Keys[0].DataType != p.Source.Keys[0].DataType {
		return fmt.Errorf("源表 %s 的分区键类型已发生变化", p.SourceTable)
	}
	return ctx.Err()
}

func (p *gbase8aPartitionPlan) CheckTarget(ctx context.Context, w gbase8aPartitionTarget, table string) error {
	if p.Source != nil && (p.Plan == nil || p.Plan.Fingerprint == "") {
		// Append plans have no CREATE statement but still need a frozen
		// physical target namespace and mapping.
		if err := p.Bind(w.Schema(), nil); err != nil {
			return err
		}
	}
	actual, err := w.GBase8aPartitionMetadata(ctx, table)
	if err != nil {
		return err
	}
	if (p.Source == nil) != (actual == nil) {
		return fmt.Errorf("目标表 %s 的分区与源表不一致，不能在普通表和分区表之间追加", table)
	}
	if actual != nil {
		if err := partition.Equivalent(p.Plan.Target, actual); err != nil {
			return fmt.Errorf("目标表 %s 的分区方法、键、边界或分区名不一致: %w", table, err)
		}
	}
	return ctx.Err()
}

func (p *gbase8aPartitionPlan) mappings() []partition.Mapping {
	if p.Plan == nil {
		return []partition.Mapping{{}}
	}
	return p.Plan.Mapping
}

func (p *gbase8aPartitionPlan) targetSpec() *source.PartitionSpec {
	if p.Plan == nil {
		return nil
	}
	return p.Plan.Target
}

func (p *gbase8aPartitionPlan) Copy(ctx context.Context, r gbase8aPartitionSource, w gbase8aPartitionTarget,
	table string, columns []source.ColumnInfo, batchSize int, consume func(leaf string, offset int64, rows [][]any) (committed, skipped int64, err error)) (int64, error) {
	if p.Source != nil && p.Plan == nil || p.committedByLeaf != nil || consume == nil {
		return 0, fmt.Errorf("表 %s 的分区迁移计划未就绪或已经执行", table)
	}
	if err := p.CheckSource(ctx, r); err != nil {
		return 0, err
	}
	if err := p.CheckTarget(ctx, w, table); err != nil {
		return 0, err
	}
	// Freeze *all* leaves before the first INSERT. Capturing one immediately
	// before streaming it could hide an earlier batch routed to the wrong leaf.
	baseline, err := w.GBase8aLeafCounts(ctx, table, p.targetSpec())
	if err != nil {
		return 0, fmt.Errorf("读取目标表 %s 追加前基线: %w", table, err)
	}
	p.Baseline = baseline
	for _, m := range p.mappings() {
		n, ok := baseline[partition.LeafKey(m.TargetSchema, m.TargetName)]
		if !ok || n < 0 {
			return 0, fmt.Errorf("目标表 %s 分区 %s 的追加前基线无效", table, m.TargetName)
		}
		p.AppendBaseline += n
	}
	p.committedByLeaf = map[string]int64{}
	batch := 0
	for _, m := range p.mappings() {
		if err := ctx.Err(); err != nil {
			return p.CommittedRows, err
		}
		key := partition.LeafKey(m.SourceSchema, m.SourceName)
		p.committedByLeaf[key] = 0
		var offset int64
		err = r.StreamGBase8aRows(ctx, p.SourceTable, m.SourceName, columns, batchSize, func(rows [][]any) error {
			batch++
			n, skipped, writeErr := consume(m.SourceName, offset, rows)
			offset += int64(len(rows))
			if n < 0 || n > int64(len(rows)) {
				return fmt.Errorf("第 %d 批返回无效的已提交行数 %d", batch, n)
			}
			if skipped < 0 || skipped > int64(len(rows))-n {
				return fmt.Errorf("第 %d 批返回无效的跳过行数 %d", batch, skipped)
			}
			if skipped > 0 {
				if p.SkippedByPartition == nil {
					p.SkippedByPartition = map[string]int64{}
				}
				p.SkippedByPartition[key] += skipped
				p.SkippedRows += skipped
			}
			p.CommittedRows += n
			p.committedByLeaf[key] += n
			if writeErr != nil {
				return fmt.Errorf("第 %d 批写入失败，累计已提交 %d 行: %w", batch, p.CommittedRows, writeErr)
			}
			if n+skipped != int64(len(rows)) {
				return fmt.Errorf("第 %d 批读取 %d 行，已跳过 %d 行，仅确认提交 %d 行", batch, len(rows), skipped, n)
			}
			return ctx.Err()
		})
		if err != nil {
			if key != "" {
				err = fmt.Errorf("分区 %s: %w", key, err)
			}
			return p.CommittedRows, err
		}
	}
	p.dataExecuted = true
	return p.CommittedRows, ctx.Err()
}

func (p *gbase8aPartitionPlan) Verify(ctx context.Context, r gbase8aPartitionSource, w gbase8aPartitionTarget, table string) (TableRowCount, error) {
	count := TableRowCount{Table: table}
	if !p.dataExecuted {
		return count, fmt.Errorf("表 %s 未完成写入，无法校验", table)
	}
	if err := p.CheckSource(ctx, r); err != nil {
		return count, err
	}
	if err := p.CheckTarget(ctx, w, table); err != nil {
		return count, err
	}
	var err error
	p.SourceRows, err = r.GBase8aLeafCounts(ctx, p.SourceTable, p.Source)
	if err != nil {
		return count, fmt.Errorf("读取源表 %s 的行数: %w", p.SourceTable, err)
	}
	p.TargetRows, err = w.GBase8aLeafCounts(ctx, table, p.targetSpec())
	if err != nil {
		return count, fmt.Errorf("读取目标表 %s 的行数: %w", table, err)
	}
	if err := ctx.Err(); err != nil {
		return count, err
	}
	var mismatch error
	for _, m := range p.mappings() {
		src, dst := partition.LeafKey(m.SourceSchema, m.SourceName), partition.LeafKey(m.TargetSchema, m.TargetName)
		s, okS := p.SourceRows[src]
		d, okD := p.TargetRows[dst]
		b, okB := p.Baseline[dst]
		c, okC := p.committedByLeaf[src]
		if !okS || !okD || !okB || !okC || s < 0 || d < 0 {
			return count, fmt.Errorf("表 %s 分区 %s 缺少源、目标、追加前或已提交行数", table, m.SourceName)
		}
		count.Src += s
		count.Dst += d - b
		skipped := p.SkippedByPartition[src]
		if mismatch == nil && (d-b != c || s-skipped != c) {
			label := table
			if src != "" {
				label += " 分区 " + m.SourceName
			}
			mismatch = fmt.Errorf("%s 行数不一致，源=%d 已提交=%d 跳过=%d 目标新增=%d 追加前=%d", label, s, c, skipped, d-b, b)
		}
	}
	p.countsRead = true
	if mismatch == nil && (count.Src-p.SkippedRows != p.CommittedRows || count.Dst != p.CommittedRows) {
		mismatch = fmt.Errorf("表 %s 的源行数 %d、跳过 %d、已提交 %d 和目标新增 %d 不一致", table, count.Src, p.SkippedRows, p.CommittedRows, count.Dst)
	}
	count.Match = mismatch == nil && p.SkippedRows == 0
	return count, mismatch
}
