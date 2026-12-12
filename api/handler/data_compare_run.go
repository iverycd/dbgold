package handler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"dbgold/store"
)

type compareReport struct {
	Total      int            `json:"total"`
	Passed     int            `json:"passed"`
	Mismatch   int            `json:"mismatch"`
	Incomplete int            `json:"incomplete"`
	DurationMS int64          `json:"duration_ms"`
	Tables     []compareTable `json:"tables"`
}

type compareTable struct {
	validation.TableResult
	Columns      map[string]string `json:"columns,omitempty"`
	IgnoreSource []string          `json:"ignore_source,omitempty"`
	IgnoreTarget []string          `json:"ignore_target,omitempty"`
	PrimaryKey   []string          `json:"primary_key,omitempty"`
	Leaves       []compareLeaf     `json:"leaves,omitempty"`
	DurationMS   int64             `json:"duration_ms"`
}

type compareLeaf struct {
	Source     string `json:"source"`
	Target     string `json:"target"`
	SourceRows int64  `json:"source_rows"`
	TargetRows int64  `json:"target_rows"`
}

type compareCounts struct {
	total  int64
	leaves map[leafID]int64
}
type leafID struct{ schema, name string }

func compareLeafCounts(spec *source.PartitionSpec, product, schema string, counts map[string]int64) (compareCounts, error) {
	out := compareCounts{leaves: map[leafID]int64{}}
	seen := map[string]bool{}
	var walk func(*source.PartitionSpec) error
	walk = func(node *source.PartitionSpec) error {
		if node == nil || node.Unsupported != "" || len(node.Partitions) == 0 {
			return errors.New("分区目录不完整或不支持原生叶分区计数")
		}
		for _, p := range node.Partitions {
			if p.Subpartition != nil {
				if err := walk(p.Subpartition); err != nil {
					return err
				}
				continue
			}
			owner := p.Schema
			if owner == "" {
				owner = schema
			}
			key := partition.LeafKey(owner, p.Name)
			if product == "sqlserver" {
				key = p.Name
			}
			n, ok := counts[key]
			if !ok || seen[key] || n < 0 || n > math.MaxInt64-out.total {
				return fmt.Errorf("叶分区 %s 的计数缺失、重复或无效", key)
			}
			out.total += n
			out.leaves[leafID{owner, p.Name}] = n
			seen[key] = true
		}
		return nil
	}
	if err := walk(spec); err != nil {
		return out, err
	}
	if len(seen) != len(counts) {
		return out, errors.New("计数结果中出现了目录外的分区")
	}
	return out, nil
}

// Partition names from the historical plan are matched only against the live
// catalogs. They are never interpolated in a query or used as native selectors.
func matchCompareLeaves(src, dst compareCounts, mapping []partition.Mapping) ([]compareLeaf, bool) {
	if len(src.leaves) == 0 || len(src.leaves) != len(dst.leaves) {
		return nil, false
	}
	if len(mapping) == 0 {
		for id := range src.leaves {
			mapping = append(mapping, partition.Mapping{SourceSchema: id.schema, SourceName: id.name, TargetName: id.name})
		}
	}
	if len(mapping) != len(src.leaves) {
		return nil, false
	}
	index := func(counts compareCounts) map[string]leafID {
		byName := map[string]leafID{}
		for id := range counts.leaves {
			if _, ok := byName[id.name]; ok {
				byName[id.name] = leafID{}
			} else {
				byName[id.name] = id
			}
		}
		return byName
	}
	a, b := index(src), index(dst)
	seenA, seenB := map[leafID]bool{}, map[leafID]bool{}
	out := make([]compareLeaf, 0, len(mapping))
	for _, m := range mapping {
		x, y := leafID{m.SourceSchema, m.SourceName}, leafID{m.TargetSchema, m.TargetName}
		if x.schema == "" {
			x = a[x.name]
		}
		if y.schema == "" {
			y = b[y.name]
		}
		c1, ok1 := src.leaves[x]
		c2, ok2 := dst.leaves[y]
		if !ok1 || !ok2 || seenA[x] || seenB[y] {
			return nil, false
		}
		seenA[x], seenB[y] = true, true
		out = append(out, compareLeaf{partition.LeafKey(x.schema, x.name), partition.LeafKey(y.schema, y.name), c1, c2})
	}
	slices.SortFunc(out, func(a, b compareLeaf) int { return strings.Compare(a.Source, b.Source) })
	return out, true
}

// Projection is local to independent comparisons. The migration validator
// still rejects every extra column. Check complete native metadata (including
// ignored columns and both PKs) before each projection and after scanning.
type compareProjection struct {
	validation.Scanner
	raw, visible validation.Table
	table        string
}

func (p compareProjection) DescribeValidationTable(ctx context.Context, table string) (validation.Table, error) {
	if table != p.table {
		return validation.Table{}, errors.New("比对表名与选定范围不符")
	}
	actual, err := p.Scanner.DescribeValidationTable(ctx, table)
	if err != nil {
		return validation.Table{}, err
	}
	if !slices.Equal(actual.Columns, p.raw.Columns) || !slices.Equal(actual.PrimaryKey, p.raw.PrimaryKey) {
		return validation.Table{}, fmt.Errorf("比对期间表 %s 原始列定义或主键发生变化", table)
	}
	return p.visible, nil
}
func (p compareProjection) OpenValidationScan(ctx context.Context, table string, columns []validation.Column) (validation.RowStream, error) {
	if _, err := p.DescribeValidationTable(ctx, table); err != nil {
		return nil, err
	}
	if !slices.Equal(columns, p.visible.Columns) {
		return nil, errors.New("读取列与确认的映射不一致")
	}
	return p.Scanner.OpenValidationScan(ctx, table, columns)
}

func projectCompareTable(ctx context.Context, scan validation.Scanner, table string, ignore []string) (compareProjection, error) {
	meta, err := scan.DescribeValidationTable(ctx, table)
	if err != nil {
		return compareProjection{}, err
	}
	meta.Columns = slices.Clone(meta.Columns)
	meta.PrimaryKey = slices.Clone(meta.PrimaryKey)
	p := compareProjection{Scanner: scan, table: table, raw: meta, visible: validation.Table{PrimaryKey: meta.PrimaryKey}}
	skip, err := compareNames(ignore)
	if err != nil {
		return p, err
	}
	seen := map[string]bool{}
	for _, col := range meta.Columns {
		if col.Name == "" || seen[col.Name] {
			return p, errors.New("原始列名缺失或重复")
		}
		seen[col.Name] = true
		if !skip[col.Name] {
			p.visible.Columns = append(p.visible.Columns, col)
		}
	}
	for _, key := range meta.PrimaryKey {
		if !seen[key] || skip[key] {
			return p, fmt.Errorf("主键列 %s 不可见或被忽略", key)
		}
	}
	for name := range skip {
		if !seen[name] {
			return p, fmt.Errorf("指定忽略的列 %s 不存在", name)
		}
	}
	if len(p.visible.Columns) == 0 {
		return p, errors.New("至少需要一个可比对字段")
	}
	return p, nil
}

func planCompareContent(ctx context.Context, src, dst validation.Scanner, m compareMapping) (compareProjection, compareProjection, validation.Plan, error) {
	var a, b compareProjection
	var plan validation.Plan
	var err error
	a, err = projectCompareTable(ctx, src, m.Source, m.IgnoreSource)
	if err != nil {
		return a, b, plan, fmt.Errorf("源表：%w", err)
	}
	b, err = projectCompareTable(ctx, dst, m.Target, m.IgnoreTarget)
	if err != nil {
		return a, b, plan, fmt.Errorf("目标表：%w", err)
	}
	targets := make(map[string]validation.Column, len(b.visible.Columns))
	for _, c := range b.visible.Columns {
		targets[c.Name] = c
	}
	matches := 0
	plan = validation.Plan{SourceTable: m.Source, TargetTable: m.Target, SourceColumns: a.visible.Columns, PrimaryKey: a.visible.PrimaryKey}
	for _, c := range a.visible.Columns {
		name, ok := m.Columns[c.Name]
		if !ok {
			name = c.Name
		} else {
			matches++
		}
		target, ok := targets[name]
		if !ok {
			return a, b, plan, fmt.Errorf("目标列 %s 不存在、被忽略或被重复映射（源列 %s）", name, c.Name)
		}
		plan.TargetColumns = append(plan.TargetColumns, target)
		delete(targets, name)
	}
	if matches != len(m.Columns) {
		return a, b, plan, errors.New("映射包含不存在或已忽略的源列")
	}
	if len(targets) > 0 {
		return a, b, plan, fmt.Errorf("目标表有 %d 个未映射字段，请明确映射或忽略", len(targets))
	}
	b.visible.Columns = plan.TargetColumns
	return a, b, plan, nil
}

func compareOne(ctx context.Context, src, dst *compareReader, m compareMapping, mode string, t *compareTable) error {
	var a, b compareProjection
	var plan validation.Plan
	var err error
	if mode == "content" {
		a, b, plan, err = planCompareContent(ctx, src.scan, dst.scan, m)
		if err != nil {
			return err
		}
		t.Columns = map[string]string{}
		for i, col := range plan.SourceColumns {
			t.Columns[col.Name] = plan.TargetColumns[i].Name
		}
		t.PrimaryKey = plan.PrimaryKey
	}
	srcSpec, err := src.partition(ctx, m.Source)
	if err != nil {
		return fmt.Errorf("源表分区：%w", err)
	}
	if srcSpec != nil && srcSpec.Unsupported != "" {
		return fmt.Errorf("源表分区：%s", srcSpec.Unsupported)
	}
	dstSpec, err := dst.partition(ctx, m.Target)
	if err != nil {
		return fmt.Errorf("目标表分区：%w", err)
	}
	if dstSpec != nil && dstSpec.Unsupported != "" {
		return fmt.Errorf("目标表分区：%s", dstSpec.Unsupported)
	}
	// Never turn a historical leaf-level verification into an ordinary-table
	// match when either or both catalogs have since lost their partitions.
	if len(m.Partitions) > 0 && (srcSpec == nil || dstSpec == nil) {
		return errors.New("原分区映射要求两端均为分区表，当前目录已不符合原比对范围")
	}
	var left, right compareCounts
	if mode == "count" || srcSpec != nil {
		left, err = src.count(ctx, m.Source, srcSpec)
		if err != nil {
			return fmt.Errorf("源表计数：%w", err)
		}
		t.SourceRows = left.total
	}
	if mode == "count" || dstSpec != nil {
		right, err = dst.count(ctx, m.Target, dstSpec)
		if err != nil {
			return fmt.Errorf("目标计数：%w", err)
		}
		t.TargetRows = right.total
	}
	if mode == "content" {
		t.TableResult = validation.Validate(ctx, a, b, plan)
		if t.Status != validation.StatusPassed && t.Status != validation.StatusMismatch {
			return nil
		}
		if srcSpec != nil && t.SourceRows != left.total || dstSpec != nil && t.TargetRows != right.total {
			return errors.New("内容扫描行数与叶分区汇总不一致，请确认两端停写")
		}
	} else {
		t.Status = validation.StatusPassed
		if t.SourceRows != t.TargetRows {
			t.Status = validation.StatusMismatch
		}
	}
	if srcSpec != nil || dstSpec != nil {
		// Reject a rewritten topology or a newly materialized interval leaf.
		for _, side := range []struct {
			r    *compareReader
			name string
			spec *source.PartitionSpec
		}{{src, m.Source, srcSpec}, {dst, m.Target, dstSpec}} {
			if side.spec == nil {
				continue
			}
			current, err := side.r.partition(ctx, side.name)
			if err != nil {
				return err
			}
			if err = partition.Equivalent(side.spec, current); err != nil {
				return fmt.Errorf("比对期间分区定义发生变化或无法确认：%w", err)
			}
		}
		leaves, ok := matchCompareLeaves(left, right, m.Partitions)
		if !ok {
			if len(m.Partitions) > 0 {
				return errors.New("原分区映射与当前叶分区不符，无法按原范围核验")
			}
			t.Note = "按叶分区汇总行数，无法确认两端分区一一对应，仅比较整表。"
		} else {
			t.Leaves = leaves
			for _, leaf := range leaves {
				if leaf.SourceRows != leaf.TargetRows {
					t.Status = validation.StatusMismatch
					t.Note = "部分叶分区行数不一致。"
				}
			}
		}
	}
	return nil
}

func compareScope(cfg compareConfig, available []string) []string {
	selected := available
	excluded, _ := compareNames(cfg.ExcludedTables)
	switch {
	case cfg.UsePatterns && cfg.Scope != "all":
		selected = datamigrate.FilterTables(available, cfg.Scope, strings.Join(cfg.Tables, ","))
	case cfg.Scope == "include":
		selected = cfg.Tables
	case cfg.Scope == "exclude":
		for _, name := range cfg.Tables {
			excluded[name] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(selected), func(name string) bool { return excluded[name] })
}

func runDataCompare(ctx context.Context, cfg compareConfig, sourceConn, targetConn *store.Connection, progress func(string, int, int)) (analysisResult, error) {
	started := time.Now()
	src, err := openCompareReader(ctx, sourceConn, cfg.Source.Namespace)
	if err != nil {
		return analysisResult{}, fmt.Errorf("连接源库：%w", err)
	}
	defer src.close()
	dst, err := openCompareReader(ctx, targetConn, cfg.Target.Namespace)
	if err != nil {
		return analysisResult{}, fmt.Errorf("连接目标库：%w", err)
	}
	defer dst.close()
	return compareWithReaders(ctx, cfg, src, dst, started, progress, analysisWork{Source: sourceConn, Target: targetConn})
}

func compareWithReaders(ctx context.Context, cfg compareConfig, src, dst *compareReader, started time.Time, progress func(string, int, int), work analysisWork) (analysisResult, error) {
	if src.product == "mysql" && dst.product == "mysql" {
		ctx = validation.WithNativeMySQL(ctx)
	}
	progress("读取逻辑表范围", 0, 0)
	var exact []string
	if cfg.Scope == "include" && !cfg.UsePatterns {
		exact = compareScope(cfg, nil)
		if len(exact) == 0 {
			return analysisResult{}, errors.New("筛选后没有匹配的源表")
		}
	}
	names, err := src.tables(ctx, exact)
	if err != nil {
		return analysisResult{}, fmt.Errorf("读取源表清单：%w", err)
	}
	tables := exact
	if tables == nil {
		tables = compareScope(cfg, names)
	}
	if len(tables) == 0 {
		return analysisResult{}, errors.New("筛选后没有匹配的源表")
	}
	mappings := map[string]compareMapping{}
	for _, m := range cfg.Mappings {
		mappings[m.Source] = m
	}
	targets := make([]string, 0, len(tables))
	uses := map[string]int{}
	for _, name := range tables {
		m, ok := mappings[name]
		if !ok {
			m = compareMapping{Source: name, Target: name}
			mappings[name] = m
		}
		uses[m.Target]++
		targets = append(targets, m.Target)
	}
	dest, err := dst.tables(ctx, targets)
	if err != nil {
		return analysisResult{}, fmt.Errorf("读取目标表清单：%w", err)
	}
	report := compareReport{Total: len(tables), Tables: make([]compareTable, 0, len(tables))}
	sourceSet, _ := compareNames(names)
	targetSet, _ := compareNames(dest)
	for i, name := range tables {
		m := mappings[name]
		t := compareTable{TableResult: validation.TableResult{SourceTable: name, TargetTable: m.Target, Status: validation.StatusIncomplete}, Columns: m.Columns, IgnoreSource: m.IgnoreSource, IgnoreTarget: m.IgnoreTarget}
		begin := time.Now()
		switch {
		case ctx.Err() != nil:
			t.Status = validation.StatusCancelled
			t.Error = "任务已取消，未完成此表比对"
		case !sourceSet[name]:
			t.Error = "源表不存在、不可见或不是逻辑根表"
		case uses[m.Target] > 1:
			t.Error = "多个源表映射到同一目标，须一一对应"
		case !targetSet[m.Target]:
			t.Error = "目标表或集合不存在、不可见或不是逻辑根表"
		default:
			progress("比对 "+name, i, len(tables))
			if err := compareOne(ctx, src, dst, m, cfg.Mode, &t); err != nil {
				t.Status = validation.StatusError
				t.Error = err.Error()
			}
			if ctx.Err() != nil {
				t.Status = validation.StatusCancelled
				t.Error = "任务已取消，未完成此表比对"
			}
		}
		if t.Error != "" {
			t.Error = analysisError(errors.New(t.Error), work)
		}
		t.DurationMS = time.Since(begin).Milliseconds()
		switch t.Status {
		case validation.StatusPassed:
			report.Passed++
		case validation.StatusMismatch:
			report.Mismatch++
		default:
			report.Incomplete++
		}
		report.Tables = append(report.Tables, t)
		if ctx.Err() == nil {
			progress("已比对 "+name, i+1, len(tables))
		}
	}
	report.DurationMS = time.Since(started).Milliseconds()
	outcome := "passed"
	if report.Incomplete > 0 {
		outcome = "incomplete"
	} else if report.Mismatch > 0 {
		outcome = "mismatch"
	}
	summary := fmt.Sprintf("共 %d 张表，一致 %d，差异 %d，无法比对 %d", report.Total, report.Passed, report.Mismatch, report.Incomplete)
	return analysisResult{Report: report, Outcome: outcome, Summary: summary}, ctx.Err()
}
