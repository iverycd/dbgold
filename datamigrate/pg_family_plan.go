package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/pgfamily"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

var errPGFamilyAllBlocked = errors.New("全部所选表已被阻止，没有可执行的表")

// The public fields are a read-only preview. Execution always builds a fresh
// plan and keeps dependencies and frozen metadata on the server.
type PGFamilyPreflight struct {
	Kind               string               `json:"kind"`
	Ready              bool                 `json:"ready"`
	CanStart           bool                 `json:"can_start"`
	Source             source.PGProfile     `json:"source"`
	Target             source.PGProfile     `json:"target"`
	Issues             []CompatibilityIssue `json:"issues"`
	Excluded           []ObjectRef          `json:"excluded"`
	Objects            []PlannedObject      `json:"objects"`
	CheckScope         string               `json:"check_scope"`
	PartitionPreflight *PartitionPreflight  `json:"partition_preflight,omitempty"`

	tables       map[string]*source.PGTable
	order        []string
	baseline     map[string]int64
	existing     map[string]bool
	blocked      map[ObjectRef]error
	failed       map[ObjectRef]error
	sourceDDL    map[ObjectRef]string
	dependencies map[ObjectRef][]ObjectRef
	targets      map[ObjectRef]string
	reused       map[ObjectRef]bool
	sequences    map[ObjectRef]source.PGSequence
	fatal        error
}

func (m *Migrator) isPGFamilyMigration() bool {
	// Only the native reader supplies the schema-scoped PG catalogs and cursor.
	_, native := m.reader.(*source.PostgresReader)
	return native && source.IsPGFamily(m.reader.DBType()) && source.IsPGFamily(m.writer.DBType()) && m.cfg.MigrationPurpose != "cdc"
}

// CheckPGFamilyScope is shared by previews, execution and recovery. Distinct
// schemas in the same database are intentional supported destinations.
func CheckPGFamilyScope(ctx context.Context, r source.Reader, w target.Writer, cfg Config) error {
	if !source.IsPGFamily(r.DBType()) || !source.IsPGFamily(w.DBType()) {
		return nil
	}
	pg, ok := r.(*source.PostgresReader)
	if !ok {
		return fmt.Errorf("源库缺少 PG 目录读取能力")
	}
	schema, err := target.ResolveRepairSchema(ctx, w)
	if err != nil {
		return err
	}
	if cfg.TargetSchema != "" && schema != cfg.TargetSchema {
		return fmt.Errorf("目标 Schema 与迁移配置不一致")
	}
	if schema != pg.MigrationSchema() {
		return nil
	}
	same := cfg.PGFamilySameEndpoint
	if !same {
		src, err := pg.PGFamilyEndpoint(ctx)
		if err != nil {
			return fmt.Errorf("确认 PG 源库身份失败: %w", err)
		}
		dst, err := target.PGFamilyEndpoint(ctx, w)
		if err != nil {
			return fmt.Errorf("确认 PG 目标库身份失败: %w", err)
		}
		same = src == dst
	}
	if same {
		return fmt.Errorf("禁止迁移到同一实例、数据库和 Schema %q，请另选目标", schema)
	}
	return nil
}

func (p *PGFamilyPreflight) exclude(ref ObjectRef) bool {
	return slices.ContainsFunc(p.Excluded, func(o ObjectRef) bool {
		return o.Kind == "table" && o.Name == ref.Table || o.Kind == ref.Kind && o.Name == ref.Name && (o.Table == "" || o.Table == ref.Table)
	})
}

func (p *PGFamilyPreflight) block(ref ObjectRef, err error) {
	if err == nil || p.blocked[ref] != nil {
		return
	}
	if p.fatal == nil && isMigrationTaskError(err) {
		p.fatal = err
	}
	p.blocked[ref] = err
	p.Ready = false
	p.Issues = append(p.Issues, CompatibilityIssue{Object: ref, Severity: "error", Reason: err.Error(), Definition: p.sourceDDL[ref], Excludable: ref.Kind != "metadata" && ref.Kind != "target", Suggestion: "核对目标能力、对象定义和依赖关系后重试"})
}

func (p *PGFamilyPreflight) stop(err error) *PGFamilyPreflight {
	p.fatal = err
	p.CanStart = false
	p.block(ObjectRef{Kind: "metadata", Name: "迁移预检"}, err)
	return p
}

func (p *PGFamilyPreflight) add(ref ObjectRef, targetName, stage, original string, statements []dialect.Statement, deps ...ObjectRef) {
	if p.exclude(ref) {
		return
	}
	if _, ok := p.targets[ref]; ok {
		return
	}
	if original != "" {
		p.sourceDDL[ref] = original
	}
	p.targets[ref] = targetName
	if ref.Table != "" {
		deps = append(deps, tableRef(ref.Table))
	}
	p.dependencies[ref] = append(p.dependencies[ref], deps...)
	p.Objects = append(p.Objects, PlannedObject{Object: ref, Target: targetName, Stage: stage, Statements: statements})
}

func (p *PGFamilyPreflight) dependencyError(ref ObjectRef) error {
	for _, dep := range p.dependencies[ref] {
		if p.exclude(dep) {
			return fmt.Errorf("依赖对象 %s 已排除", dep.Name)
		}
		if err := p.blocked[dep]; err != nil {
			return fmt.Errorf("依赖对象 %s 被阻止: %w", dep.Name, err)
		}
		if err := p.failed[dep]; err != nil {
			return fmt.Errorf("依赖对象 %s 失败: %w", dep.Name, err)
		}
	}
	return nil
}

func (m *Migrator) PreflightPGFamily(ctx context.Context) *PGFamilyPreflight {
	m.resetViewMigrationState()
	defer m.clearSourceTableDDLCache()
	return m.planPGFamily(ctx)
}

func (m *Migrator) planPGFamily(ctx context.Context) *PGFamilyPreflight {
	p := &PGFamilyPreflight{
		Kind: "pg_family", Ready: true, CheckScope: "structure",
		Issues: []CompatibilityIssue{}, Excluded: append([]ObjectRef{}, m.cfg.ExcludedObjects...), Objects: []PlannedObject{},
		tables: map[string]*source.PGTable{}, baseline: map[string]int64{}, existing: map[string]bool{},
		blocked: map[ObjectRef]error{}, failed: map[ObjectRef]error{},
		sourceDDL: map[ObjectRef]string{}, dependencies: map[ObjectRef][]ObjectRef{}, targets: map[ObjectRef]string{},
		reused: map[ObjectRef]bool{}, sequences: map[ObjectRef]source.PGSequence{},
	}
	r, ok := m.reader.(*source.PostgresReader)
	if !ok || !m.isPGFamilyMigration() {
		return p.stop(fmt.Errorf("该连接未提供 PG 系列互迁能力"))
	}
	p.Source = r.PGProfile()
	if err := CheckPGFamilyScope(ctx, r, m.writer, m.cfg); err != nil {
		return p.stop(err)
	}
	var err error
	p.Target, err = target.InspectPGFamily(ctx, m.writer)
	if err != nil {
		return p.stop(err)
	}
	m.cfg.TargetSchema = p.Target.Schema
	m.cfg.TargetDBType = p.Target.Product
	if m.cfg.Mode == "" {
		m.cfg.Mode = "all"
	}
	if m.cfg.Content == "" {
		m.cfg.Content = "both"
	}
	if m.cfg.objectMode() || len(m.cfg.ViewNames) > 0 {
		m.cfg.Content = "schema_only"
	}
	if m.cfg.Content == "data_only" && (m.cfg.OverwriteExisting || m.cfg.MigrateTriggers || m.cfg.MigrateRoutines) {
		return p.stop(fmt.Errorf("仅追加数据不允许覆盖、创建触发器或迁移例程"))
	}
	if m.cfg.Content != "both" && m.cfg.Content != "schema_only" && m.cfg.Content != "data_only" {
		return p.stop(fmt.Errorf("不支持的 PG 迁移内容"))
	}
	if m.cfg.Content != "data_only" {
		if err = target.CheckPGFamilyCreate(ctx, m.writer); err != nil {
			return p.stop(err)
		}
		if m.cfg.ChangeOwner {
			if err = target.CheckPGFamilyOwner(ctx, m.writer, p.Target.Schema); err != nil {
				return p.stop(err)
			}
		}
	}
	if len(m.cfg.ViewNames) == 0 && (!m.cfg.objectMode() || len(m.cfg.TableNames) > 0) {
		if err = m.planPGFamilyTables(ctx, p, r); err != nil {
			return p.stop(err)
		}
		if p.fatal != nil {
			return p.stop(p.fatal)
		}
		if len(p.order) == 0 {
			return p.stop(fmt.Errorf("筛选范围没有匹配的可迁移源表"))
		}
		if len(p.usable()) == 0 && len(m.cfg.RoutineNames) == 0 {
			return p.stop(errPGFamilyAllBlocked)
		}
	}
	if m.cfg.Content != "data_only" {
		if m.cfg.Mode == "all" && !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 {
			seqs, e := r.IndependentPGFamilySequences(ctx)
			if e != nil {
				p.block(ObjectRef{Kind: "sequence", Name: "独立序列"}, e)
			}
			for _, s := range seqs {
				m.planPGFamilyStandaloneSequence(ctx, p, s)
			}
		}
		if p.fatal != nil {
			return p.stop(p.fatal)
		}
		if err = m.planPGFamilyPrograms(ctx, p, r); err != nil {
			return p.stop(err)
		}
	}
	if ctx.Err() != nil {
		return p.stop(ctx.Err())
	}
	if p.fatal != nil {
		return p.stop(p.fatal)
	}
	// Dependency failures propagate transitively without blocking independent work.
	for changed := true; changed; {
		changed = false
		for _, o := range p.Objects {
			if p.blocked[o.Object] != nil {
				continue
			}
			if err := p.dependencyError(o.Object); err != nil {
				p.block(o.Object, err)
				changed = true
			}
		}
	}
	// A shared generator may be discovered before its referring table is
	// blocked (unsupported type, partition or routine). Don't create it on
	// behalf of a table that won't run. Keep true standalone sequences.
	needed := map[ObjectRef]bool{}
	for _, name := range p.usable() {
		for _, dep := range p.dependencies[tableRef(name)] {
			needed[dep] = true
		}
	}
	p.Objects = slices.DeleteFunc(p.Objects, func(o PlannedObject) bool {
		return o.Stage == "generator" && len(p.sequences[o.Object].Bindings) > 0 && !needed[o.Object] && p.blocked[o.Object] == nil
	})
	if len(m.cfg.ViewNames) > 0 || m.cfg.objectMode() {
		p.CanStart = slices.ContainsFunc(p.Objects, func(o PlannedObject) bool { return o.Object.Kind != "table" && p.blocked[o.Object] == nil })
	} else {
		p.CanStart = len(p.usable()) > 0
	}
	if !p.CanStart && len(p.order) > 0 && !m.cfg.objectMode() {
		return p.stop(errPGFamilyAllBlocked)
	}
	if !p.CanStart && p.Ready {
		return p.stop(fmt.Errorf("所选范围没有可迁移的对象"))
	}
	return p
}

func (p *PGFamilyPreflight) usable() []string {
	var names []string
	for _, name := range p.order {
		if p.blocked[tableRef(name)] == nil && p.tables[name] != nil {
			names = append(names, name)
		}
	}
	return names
}

func (m *Migrator) planPGFamilyTables(ctx context.Context, p *PGFamilyPreflight, r *source.PostgresReader) error {
	var exact []string
	if m.cfg.objectMode() {
		exact = m.cfg.TableNames
	} else if m.cfg.Mode == "include" && !strings.ContainsAny(m.cfg.Filter, "*?[\\") {
		exact = append([]string{}, parsePatterns(m.cfg.Filter)...)
	}
	names, err := r.ListPGFamilyTables(ctx, exact)
	if err != nil {
		return err
	}
	if len(names) > 0 && len(exact) > 0 {
		found := make(map[string]bool, len(names))
		for _, name := range names {
			found[name] = true
		}
		for _, name := range exact {
			if !p.exclude(tableRef(name)) && !found[name] {
				p.block(tableRef(name), fmt.Errorf("源表 %s 不存在", name))
			}
		}
	}
	if !m.cfg.objectMode() {
		names = FilterTables(names, m.cfg.Mode, m.cfg.Filter)
	}
	names = slices.DeleteFunc(names, func(n string) bool { return p.exclude(tableRef(n)) })
	roots, err := r.PartitionRootsForTables(ctx, names)
	if err != nil {
		return err
	}
	pre := &PartitionPreflight{Ready: true, SourceType: p.Source.Product, TargetType: p.Target.Product, Issues: []CompatibilityIssue{}, Tables: []*PartitionTableResult{}}
	state := &partitionRunState{preflight: pre, roots: roots, tables: map[string]*PartitionTableResult{}, blocked: map[string]bool{}}
	m.partitionState = state
	seen := map[string]string{}
	for _, name := range names {
		if root := roots[name]; root != "" && root != name {
			if slices.Contains(exact, name) {
				p.block(tableRef(name), fmt.Errorf("%s 是物理分区，请选择逻辑根表 %s", name, root))
			}
			continue
		}
		p.order = append(p.order, name)
		to := m.objName(name)
		if other := seen[to]; other != "" {
			conflict := fmt.Errorf("源表 %s 与 %s 映射到同一目标名 %s", other, name, to)
			p.block(tableRef(other), conflict)
			p.block(tableRef(name), conflict)
		}
		seen[to] = name
	}
	var keys []source.FKInfo
	var incoming []target.MigrationDependency
	for _, name := range p.order {
		if p.fatal != nil {
			return p.fatal
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ref := tableRef(name)
		if p.blocked[ref] != nil {
			continue
		}
		to := m.objName(name)
		kind, e := target.PGFamilyRelation(ctx, m.writer, to)
		if e != nil {
			p.block(ref, e)
			continue
		}
		if kind != "" && kind != "r" && kind != "p" {
			p.block(ref, fmt.Errorf("目标同名对象 %s 不是普通表或分区根表", to))
			continue
		}
		p.existing[name] = kind != ""
		appendOnly := m.cfg.Content == "data_only"
		rebuild := !appendOnly && !m.cfg.objectMode()
		if !rebuild && kind == "" {
			p.block(ref, fmt.Errorf("目标表 %s 不存在", to))
			continue
		}
		if rebuild && kind != "" && !m.cfg.OverwriteExisting {
			p.block(ref, fmt.Errorf("目标表 %s 已存在，未启用覆盖重建", to))
			continue
		}
		t, issues, e := r.ReadPGFamilyTable(ctx, name, appendOnly, !m.cfg.skipTargetConstraintChecks(), m.cfg.Objects...)
		if e != nil {
			p.block(ref, e)
			continue
		}
		p.tables[name] = t
		if rebuild {
			p.sourceDDL[ref] = pgFamilySourceDDL(p.Source.Schema, t.Info)
		}
		for _, issue := range issues {
			if issue.Kind == "comment" || appendOnly && m.cfg.skipTargetConstraintChecks() {
				continue
			}
			if m.cfg.objectMode() && !m.wantPGFamily(issue.Kind) {
				continue
			}
			p.block(ref, fmt.Errorf("%s: %s", issue.Name, issue.Reason))
			break
		}
		if p.blocked[ref] != nil {
			continue
		}
		if kind != "" && rebuild && !m.cfg.skipTargetConstraintChecks() {
			deps, e := target.PGFamilyIncoming(ctx, m.writer, to)
			if e != nil {
				p.block(ref, e)
				continue
			}
			incoming = append(incoming, deps...)
		}
		if e = m.planPGFamilyTable(ctx, p, t); e != nil {
			p.block(ref, e)
			continue
		}
		for _, fk := range t.ForeignKeys {
			if fk.RefSchema == p.Source.Schema {
				keys = append(keys, fk)
			}
		}
		for _, issue := range issues {
			if issue.Kind == "comment" && !appendOnly && m.wantPGFamily("comment") {
				p.block(ObjectRef{Kind: "comment", Name: issue.Name, Table: name}, fmt.Errorf("%s", issue.Reason))
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, dep := range incoming {
			parent := seen[dep.RefTable]
			if parent == "" || p.blocked[tableRef(parent)] != nil {
				continue
			}
			if child := seen[dep.Table]; dep.Schema == p.Target.Schema && child != "" && p.blocked[tableRef(child)] == nil {
				continue
			}
			p.block(tableRef(parent), fmt.Errorf("保留目标表 %s.%s 的外键 %s 引用了该表，跳过覆盖重建", dep.Schema, dep.Table, dep.Name))
			changed = true
		}
	}
	p.order = orderSelectedTableDrops(p.order, keys)
	state.all = p.order
	if state.hasPartitions {
		p.PartitionPreflight = pre
		m.checkPartitionPlanNames()
		for _, entry := range pre.Tables {
			if state.blocked[entry.SourceTable] {
				p.block(tableRef(entry.SourceTable), fmt.Errorf("%s", entry.Error))
			}
		}
		pre.CanStart = len(p.usable()) != 0
	}
	return nil
}

func (m *Migrator) planPGFamilyPrograms(ctx context.Context, p *PGFamilyPreflight, r *source.PostgresReader) error {
	opt := pgfamily.ProgramOptions{LegacyTrigger: !p.Target.Fields["pg_proc.prokind"], TargetSchema: p.Target.Schema, Lower: m.cfg.LowerCaseNames, Tables: append([]string{}, p.usable()...), Views: []string{}, Scoped: m.cfg.Mode != "all"}
	switch {
	case len(m.cfg.ViewNames) > 0:
		opt.Views = slices.DeleteFunc(slices.Clone(m.cfg.ViewNames), func(n string) bool { return p.exclude(ObjectRef{Kind: "view", Name: n}) })
		opt.Routines = []string{}
	case m.cfg.objectMode():
		opt.Triggers = slices.Contains(m.cfg.Objects, "triggers")
		opt.Functions = slices.Contains(m.cfg.Objects, "functions")
		opt.Procedures = slices.Contains(m.cfg.Objects, "procedures")
		opt.Routines = append([]string{}, m.cfg.RoutineNames...)
	default:
		opt.Triggers = m.cfg.MigrateTriggers
		opt.Functions = m.cfg.MigrateRoutines
		opt.Procedures = m.cfg.MigrateRoutines
	}
	if len(opt.Views) == 0 && !opt.Triggers && !opt.Functions && !opt.Procedures {
		return nil
	}
	programs, err := r.ReadPGFamilyPrograms(ctx, opt)
	if err != nil {
		if isMigrationTaskError(err) || ctx.Err() != nil {
			return err
		}
		p.block(ObjectRef{Kind: "metadata", Name: "可编程对象和视图"}, err)
		return nil
	}
	ids := map[string]ObjectRef{}
	for _, pr := range programs {
		ids[pr.ID] = ObjectRef{Kind: pr.Kind, Name: pr.Name, Table: pr.Table}
	}
	for _, pr := range programs {
		ref := ids[pr.ID]
		for _, table := range pr.RequiredByTables {
			p.dependencies[tableRef(table)] = append(p.dependencies[tableRef(table)], ref)
		}
		if p.exclude(ref) {
			continue
		}
		stage := "program"
		if pr.BeforeTables {
			stage = "prerequisite"
		}
		if pr.Kind == "trigger" {
			stage = "trigger"
		}
		var deps []ObjectRef
		for _, id := range pr.Dependencies {
			if dep, ok := ids[id]; ok {
				deps = append(deps, dep)
			}
		}
		for _, table := range pr.DependsOnTables {
			if p.tables[table] != nil || p.blocked[tableRef(table)] != nil {
				deps = append(deps, tableRef(table))
			}
		}
		statements := pgFamilySQL(pr.SQL...)
		if m.cfg.ChangeOwner && len(statements) > 0 {
			if pr.OwnerSQL != "" {
				statements = append(statements, dialect.Statement{SQL: pr.OwnerSQL})
			}
			if pr.Kind == "view" {
				statements = append(statements, dialect.Statement{SQL: "ALTER VIEW " + m.pgFamilyName(pr.Name) + " OWNER TO " + source.QuotePGIdent(p.Target.Schema)})
			}
		}
		name := pr.TargetName
		if name == "" {
			name = m.objName(ref.Name)
		}
		p.add(ref, name, stage, pr.Definition, statements, deps...)
		if pr.Reason != "" {
			p.block(ref, fmt.Errorf("%s", pr.Reason))
			continue
		}
		if len(statements) == 0 {
			p.block(ref, fmt.Errorf("没有可执行的对象定义"))
			continue
		}
		if ref.Kind != "trigger" || m.cfg.objectMode() {
			m.inspectPGFamilyObject(ctx, p, ref, name, statements[0].SQL, pr.SQL[1:]...)
		}
	}
	return nil
}

func (m *Migrator) inspectPGFamilyObject(ctx context.Context, p *PGFamilyPreflight, ref ObjectRef, name, sql string, extra ...string) {
	if p.fatal != nil || p.blocked[ref] != nil || p.exclude(ref) {
		return
	}
	reuse, err := target.PGFamilyReuse(ctx, m.writer, ref.Kind, m.objName(ref.Table), name, sql, extra...)
	if err != nil {
		p.block(ref, err)
		return
	}
	p.reused[ref] = reuse
}

func (m *Migrator) wantPGFamily(kind string) bool {
	if kind == "check" || kind == "constraint" {
		return !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "check_constraints")
	}
	return m.wantPGObject(kind)
}

func pgFamilySQL(text ...string) []dialect.Statement {
	out := make([]dialect.Statement, 0, len(text))
	for _, sql := range text {
		out = append(out, dialect.Statement{SQL: sql})
	}
	return out
}
