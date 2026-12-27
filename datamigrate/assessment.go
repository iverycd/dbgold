package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

// PreviewMigration is the same read-only dispatch for a manual preview and an
// independent assessment. The latter reduces the planner's in-memory evidence
// to display records, never to an executable migration plan.
func (m *Migrator) PreviewMigration(ctx context.Context, progress func(PartitionCheckProgress)) any {
	switch {
	case m.isPGFamilyMigration():
		return m.PreflightPGFamily(ctx)
	case m.isCrossMigration():
		return m.PreflightCrossMigration(ctx)
	case m.isDamengNative():
		return m.PreflightDamengNative(ctx)
	case m.isPGMySQL():
		return m.PreflightPGMySQL(ctx)
	case m.isPGOracle():
		return m.PreflightPGOracle(ctx)
	default:
		return m.PreflightPartitionsWithProgress(ctx, progress)
	}
}

type AssessmentFinding struct {
	RuleID     string             `json:"rule_id,omitempty"`
	Impact     string             `json:"impact,omitempty"`
	Details    []AssessmentDetail `json:"details,omitempty"`
	Group      string             `json:"group"`
	Kind       string             `json:"kind"`
	Name       string             `json:"name"`
	Table      string             `json:"table,omitempty"`
	Column     string             `json:"column,omitempty"`
	Target     string             `json:"target,omitempty"`
	Status     string             `json:"status"`
	Reason     string             `json:"reason"`
	Suggestion string             `json:"suggestion,omitempty"`
}

type AssessmentCounts struct {
	Passed    int `json:"passed"`
	Warning   int `json:"warning"`
	Blocked   int `json:"blocked"`
	Unchecked int `json:"unchecked"`
	Total     int `json:"total"`
}

type AssessmentReport struct {
	ReportVersion int                     `json:"report_version,omitempty"`
	Scope         *AssessmentScope        `json:"scope,omitempty"`
	TableSummary  *AssessmentTableSummary `json:"table_summary,omitempty"`
	TaskImpact    string                  `json:"task_impact,omitempty"`
	Coverage      []AssessmentCoverage    `json:"coverage,omitempty"`
	Evidence      []AssessmentEvidence    `json:"evidence,omitempty"`
	Counts        AssessmentCounts        `json:"counts"`
	Items         []AssessmentFinding     `json:"items"`
	Notes         []string                `json:"notes"`
}

type assessmentBuilder struct {
	AssessmentReport
	evidenceIndex     map[assessmentEvidenceKey]int
	affected          map[string]bool
	globalBlock       bool
	noMatch           bool
	scan              assessmentScan
	index             map[assessmentKey]int
	scanSpecialValues bool
	appendOnly        bool
	targets           map[string]assessmentTarget // by exact source name, only when known
	sameName          int
	permissions       target.AssessmentPermissions
	tableCreator      target.AssessmentTableCreator
	createsPassed     map[string]bool
	writesPassed      int
	writeChecked      map[string]bool
	blockedTables     map[string]bool
	crossOracleInfo   map[string]*source.TableDDLInfo
}

type assessmentTarget struct {
	exists bool
	rows   *int64 // nil when only the catalog was inspected
}

type assessmentKey struct {
	ObjectRef
	Column string
}

const (
	assessmentEnv       = "基础环境"
	assessmentStructure = "表结构与类型"
	assessmentObjects   = "关联对象"
	assessmentAdvanced  = "高级对象"
	assessmentRisks     = "数据风险"
)

func assessmentGroup(kind string) string {
	switch kind {
	case "version", "settings", "permission", "schema", "metadata", "target", "config", "task", "instance", "driver":
		return assessmentEnv
	case "table", "column", "type", "name":
		return assessmentStructure
	case "view", "trigger", "function", "procedure", "partition", "routine", "package", "materialized_view", "db_link":
		return assessmentAdvanced
	case "data", "existing", "capacity", "values":
		return assessmentRisks
	default:
		return assessmentObjects
	}
}

func assessmentRank(status string) int {
	switch status {
	case "blocked":
		return 3
	case "warning":
		return 2
	case "unchecked":
		return 1
	}
	return 0
}

// One object can have several DDL steps and the same diagnostic in both the
// top-level and partition plans. Count its highest severity once and keep all
// distinct diagnostics. Never persist the underlying SQL, literals or row data.
func (b *assessmentBuilder) put(f AssessmentFinding) {
	if b.index == nil {
		b.index = make(map[assessmentKey]int)
	}
	if f.Group == "" {
		f.Group = assessmentGroup(f.Kind)
	}
	if f.Kind == "table" && f.Name != "" {
		f.Table = f.Name
	}
	if f.Kind == "column" && f.Column == "" {
		f.Column = f.Name
	}
	if f.Name == "" {
		f.Name = f.Table
	}
	if f.Name == "" {
		f.Name = f.Group
	}
	k := assessmentKey{ObjectRef{Kind: f.Kind, Table: f.Table, Name: f.Name}, f.Column}
	if f.Kind == "table" {
		k.Column = ""
	}
	if f.Status != "passed" && f.Suggestion == "" {
		switch f.Status {
		case "unchecked":
			f.Suggestion = "请在目标环境单独核实此项"
		case "warning":
			f.Suggestion = "请复核映射和业务影响后再迁移"
		default:
			f.Suggestion = "请处理该问题后重新评估，或调整迁移范围"
		}
	}
	b.record(&f)
	if i, exists := b.index[k]; exists {
		old := &b.Items[i]
		for _, d := range f.Details {
			if !slices.Contains(old.Details, d) {
				old.Details = append(old.Details, d)
			}
		}
		if f.Target != "" {
			old.Target = f.Target
		}
		if f.Column != "" && old.Column == "" {
			old.Column = f.Column
		}
		if f.Status == "passed" {
			return
		}
		if old.Status == "passed" || old.Status == "unchecked" && f.Status != "unchecked" {
			old.Status, old.Reason, old.Suggestion, old.RuleID, old.Impact = f.Status, f.Reason, f.Suggestion, f.RuleID, f.Impact
			return
		}
		if assessmentRank(f.Status) > assessmentRank(old.Status) {
			old.Status, old.RuleID, old.Impact = f.Status, f.RuleID, f.Impact
		}
		if !slices.Contains(strings.Split(old.Reason, "\n"), f.Reason) {
			old.Reason += "\n" + f.Reason
		}
		if !slices.Contains(strings.Split(old.Suggestion, "\n"), f.Suggestion) {
			old.Suggestion += "\n" + f.Suggestion
		}
		return
	}
	b.index[k] = len(b.Items)
	b.Items = append(b.Items, f)
}

func (b *assessmentBuilder) add(kind, name, status, reason, suggestion string) {
	var rule string
	switch kind {
	case "schema":
		rule = "target.schema"
	case "permission", "version":
		rule = "environment." + kind
	}
	b.put(AssessmentFinding{RuleID: rule, Kind: kind, Name: name, Status: status, Reason: reason, Suggestion: suggestion})
}

func (b *assessmentBuilder) finish() AssessmentReport {
	if len(b.createsPassed) > 0 {
		b.put(AssessmentFinding{Kind: "permission", Name: "目标建表权限", Status: "passed",
			Reason: fmt.Sprintf("已确认 %d 张目标表的建表权限", len(b.createsPassed))})
	}
	if b.writesPassed > 0 {
		b.put(AssessmentFinding{Kind: "permission", Name: "目标写入权限", Status: "passed",
			Reason: fmt.Sprintf("已确认 %d 张目标表的写入权限", b.writesPassed)})
	}
	if b.sameName > 0 {
		suggestion := "核对覆盖策略并备份目标数据"
		if b.appendOnly {
			suggestion = "请确认追加范围，避免重复写入"
		}
		b.put(AssessmentFinding{RuleID: "target.same_name", Kind: "existing", Name: "同名目标表", Status: "warning",
			Reason: fmt.Sprintf("目标库存在 %d 张同名表，未探测是否有数据。可在表明细中搜索“同名目标表”。", b.sameName), Suggestion: suggestion})
	}
	b.summarize()
	slices.SortStableFunc(b.Items, func(a, c AssessmentFinding) int { return assessmentRank(c.Status) - assessmentRank(a.Status) })
	for _, f := range b.Items {
		b.Counts.Total++
		switch f.Status {
		case "passed":
			b.Counts.Passed++
		case "warning":
			b.Counts.Warning++
		case "blocked":
			b.Counts.Blocked++
		default:
			b.Counts.Unchecked++
		}
	}
	return b.AssessmentReport
}

func (b *assessmentBuilder) issues(issues []CompatibilityIssue) {
	for _, issue := range issues {
		status := "blocked"
		if issue.Severity == "warning" {
			status = "warning"
		}
		r := issue.Object
		b.put(AssessmentFinding{Kind: r.Kind, Name: r.Name, Table: r.Table, Column: issue.Column, Status: status, Reason: issue.Reason, Suggestion: issue.Suggestion})
	}
}

func (b *assessmentBuilder) blocked(table string) bool {
	return b.blockedTables[table]
}

func (b *assessmentBuilder) plan(issues []CompatibilityIssue, objects []PlannedObject, partitions *PartitionPreflight) {
	b.issues(issues)
	if partitions != nil {
		b.partitions(partitions)
	}
	for _, obj := range objects {
		ref := obj.Object
		if ref.Kind != "table" || strings.HasPrefix(obj.Stage, "drop") || b.blocked(ref.Name) {
			continue
		}
		b.put(AssessmentFinding{Kind: ref.Kind, Name: ref.Name, Table: ref.Table, Target: obj.Target, Status: "passed", Reason: "已生成目标对象计划"})
	}
}

func (b *assessmentBuilder) partitions(p *PartitionPreflight) {
	b.issues(p.Issues)
	if p.FatalError != "" {
		b.add("task", "迁移范围", "blocked", p.FatalError, "检查源表筛选条件和目录权限")
	}
	for _, t := range p.Tables {
		if t.Status == "blocked" || t.Error != "" {
			b.put(AssessmentFinding{Kind: "table", Name: t.SourceTable, Target: t.TargetTable, Status: "blocked", Reason: t.Error})
			continue
		}
		if !b.appendOnly || t.Plan == nil || len(t.Plan.Mapping) == 0 || b.blocked(t.SourceTable) {
			continue
		}
		// Trust only a complete, verified set of target leaf counts.
		var rows int64
		complete := true
		for _, leaf := range t.Plan.Mapping {
			n, ok := partitionRowCount(t.Baseline, leaf.TargetSchema, leaf.TargetName, leaf.TargetOrdinal)
			if !ok || n < 0 {
				complete = false
				break
			}
			rows += n
		}
		if complete {
			b.targets[t.SourceTable] = assessmentTarget{exists: true, rows: &rows}
		} else {
			b.put(AssessmentFinding{Kind: "existing", Table: t.SourceTable, Name: t.SourceTable, Target: t.TargetTable, Status: "unchecked", Reason: "目标分区追加基线不完整"})
		}
	}
}

func (b *assessmentBuilder) native(p *damengnative.Preflight) {
	refs := map[string]damengnative.Object{}
	for _, o := range p.Objects {
		refs[o.ID] = o
		if issue, found := p.Blocked[o.ID]; found {
			b.put(AssessmentFinding{Kind: o.Kind, Name: o.Name, Table: o.Table, Status: "blocked", Reason: issue.Reason})
			continue
		}
		if o.Kind == "table" {
			b.put(AssessmentFinding{Kind: o.Kind, Name: o.Name, Table: o.Table, Target: o.Name, Status: "passed", Reason: "原生定义已完成映射与依赖检查"})
		}
	}
	for _, x := range p.Issues {
		o := refs[x.ObjectID]
		status := "blocked"
		if x.Severity == "warning" {
			status = "warning"
		}
		table := o.Table
		if o.Kind == "table" {
			table = o.Name
		}
		b.put(AssessmentFinding{Kind: x.Kind, Name: x.Name, Table: table, Status: status, Reason: x.Reason})
	}
	for _, o := range p.Drops {
		table := o.Table
		if o.Kind == "table" {
			table = o.Name
		}
		b.put(AssessmentFinding{Kind: "existing", Name: o.Kind + " / " + o.Name, Table: table, Status: "warning", Reason: "目标同名对象在覆盖计划内", Suggestion: "正式迁移前备份该对象及其数据"})
	}
}

func AssessMongo(p *MongoPreflight) AssessmentReport {
	b := assessmentBuilder{}
	b.Scope = &AssessmentScope{TargetSchema: p.Database}
	b.cover("values", "not_applicable", "文档映射预检未执行逐行 BSON 转换或写入。")
	b.Notes = []string{"核对源表结构、字段到文档的映射、源行数和目标集合状态。文档体积、实际字段值及写入权限需在迁移时验证。"}
	if p.Error != "" {
		b.add("task", "集合预检", "blocked", p.Error, "请核对连接、写入策略和表筛选条件")
		// This is the aggregate result of the individual table checks.
		if p.Error == "全部源表被预检阻止" && len(p.Tables) > 0 {
			b.globalBlock = false
		}
	}
	if len(p.Tables) > 0 {
		b.add("schema", p.Database, "passed", "已连接目标数据库并检查拓扑", "")
	}
	for _, t := range p.Tables {
		if t.Status != "ready" {
			b.put(AssessmentFinding{RuleID: "mongo.mapping", Kind: "table", Name: t.Table, Target: t.Collection, Status: "blocked", Reason: t.Error})
			continue
		}
		b.put(AssessmentFinding{RuleID: "mongo.mapping", Kind: "table", Name: t.Table, Target: t.Collection, Status: "passed", Reason: fmt.Sprintf("映射为 BSON 文档，源表 %d 行", t.SourceRows)})
		if t.Baseline > 0 {
			b.put(AssessmentFinding{RuleID: "target.rows", Kind: "existing", Name: t.Table, Table: t.Table, Target: t.Collection, Status: "warning", Reason: fmt.Sprintf("目标集合已有 %d 条文档", t.Baseline), Suggestion: "核对追加范围与重复键风险"})
		} else if p.WriteMode == "append" {
			b.pass(AssessmentFinding{RuleID: "target.rows", Kind: "existing", Name: t.Table, Table: t.Table, Target: t.Collection})
		}
		for _, reason := range t.Warnings {
			b.put(AssessmentFinding{Kind: "data", Name: t.Table, Table: t.Table, Status: "warning", Reason: reason})
		}
	}
	b.add("values", "文档值与大小", "unchecked", "未逐行生成或写入 BSON 文档", "请检查大字段、非有限数值和目标集合校验规则")
	b.add("permission", "目标写入权限", "unchecked", "评估未执行集合写入或替换", "请核对目标库角色和写入策略")
	return b.finish()
}

type AssessmentOptions struct {
	Views             []string
	ScanSpecialValues bool
}

func (m *Migrator) AssessCompatibility(ctx context.Context, options AssessmentOptions, progress func(string, int, int)) AssessmentReport {
	b := assessmentBuilder{
		scanSpecialValues: options.ScanSpecialValues,
		appendOnly:        m.cfg.Content == "data_only",
		targets:           make(map[string]assessmentTarget),
	}
	b.Scope = &AssessmentScope{SourceSchema: m.dmSourceSchema, TargetSchema: m.cfg.TargetSchema, Mode: m.cfg.Mode, Content: m.cfg.Content}
	if m.cfg.Content == "schema_only" {
		b.scanSpecialValues = false
		b.cover("values", "not_applicable", "仅迁移表结构，无需额外扫描特殊值。")
	} else {
		if !options.ScanSpecialValues {
			b.cover("values", "disabled", "未启用额外的特殊值扫描。专用预检保留原有检查范围。")
		}
		b.cover("values", "scope", "特殊值与实际数据长度仅按适用规则探测，未对全部字段逐值转换、核对实际长度或比对内容。请按需核对超长文本、日期边界、浮点特殊值和精度。")
	}
	if b.appendOnly {
		b.cover("table", "not_applicable", "仅追加数据，不生成新表及关联对象的建表计划。")
	}
	b.Notes = []string{"结果仅反映评估时可读取的目录、迁移规则和数据探测。未执行 DDL 或试写。正式迁移将再次自动预检。"}
	if m.cfg.skipTargetConstraintChecks() {
		const skip = "仅迁移指定表时跳过目标已有约束和约束重名比对，执行时由目标数据库应用约束。"
		b.Notes = append(b.Notes, skip)
		b.cover("constraint", "skipped", skip)
	}
	if progress == nil {
		progress = func(string, int, int) {}
	}
	progress("检查基础环境", 0, 0)
	ready := m.assessEnvironment(ctx, &b)
	b.Scope.TargetSchema = m.cfg.TargetSchema
	if !ready {
		b.cover("table", "skipped", "基础环境检查未通过，未开始表级评估。")
		return b.finish()
	}
	m.assessment = &b
	m.resetSourceTableDDLCache()
	m.resetViewMigrationState()
	m.mysqlPGTriggers, m.mysqlPGTriggerError = nil, nil
	m.mysqlDMTriggers, m.mysqlDMTriggerError = nil, nil
	defer func() {
		m.assessment = nil
		m.dmPlans = nil
		m.clearSourceTableDDLCache()
	}()
	progress("执行只读预检", 0, 0)
	result := m.PreviewMigration(ctx, func(p PartitionCheckProgress) { progress("检查表与分区", p.Checked, p.Total) })
	var plans []source.PGTable
	switch p := result.(type) {
	case *PGFamilyPreflight:
		m.assessPGPlan(&b, p)
		for _, name := range p.order {
			if t := p.tables[name]; t != nil {
				plans = append(plans, *t)
				if rows, ok := p.baseline[name]; ok {
					b.targets[name] = assessmentTarget{exists: true, rows: &rows}
				} else if exists, ok := p.existing[name]; ok && (!b.appendOnly || t.Info.Partition == nil) {
					b.targets[name] = assessmentTarget{exists: exists}
				}
			}
		}
	case *PGMySQLPreflight:
		b.globalBlock = p.globalError
		b.plan(p.Issues, p.Objects, p.PartitionPreflight)
		plans = p.tables
		// An index or other dependent object can block its owning table even
		// when the diagnostic is attached to the object in the preview.
		for _, t := range plans {
			name := t.Info.TableName
			if err := p.blockedDependency(tableRef(name), map[ObjectRef]bool{}); err != nil && !b.blocked(name) {
				b.add("table", name, "blocked", err.Error(), "请先处理该表的关联对象或依赖问题")
			}
		}
		if p.RowsChecked > 0 {
			b.Notes = append(b.Notes, fmt.Sprintf("数值映射预检累计检查 %d 行次。", p.RowsChecked))
		}
		if p.ScopeNote != "" {
			b.Notes = append(b.Notes, p.ScopeNote)
		}
	case *PGOraclePreflight:
		b.globalBlock = p.globalError
		b.plan(p.Issues, p.Objects, p.PartitionPreflight)
		plans = p.tables
		for _, t := range plans {
			name := t.Info.TableName
			if !b.blocked(name) {
				if err := p.dependencyError(tableRef(name), map[ObjectRef]bool{}); err != nil {
					b.add("table", name, "blocked", err.Error(), "请先处理该表的关联对象或依赖问题")
				}
			}
		}
		if p.RowsChecked > 0 {
			b.Notes = append(b.Notes, fmt.Sprintf("数值映射预检累计检查 %d 行次。", p.RowsChecked))
		}
	case *CrossPreflight:
		b.plan(p.Issues, p.Objects, p.PartitionPreflight)
		seen := make(map[string]bool)
		for _, obj := range p.Objects {
			if ctx.Err() != nil || b.globalBlock {
				break
			}
			name := obj.Object.Name
			if obj.Object.Kind != "table" || strings.HasPrefix(obj.Stage, "drop") || seen[name] || b.blocked(name) {
				continue
			}
			seen[name] = true
			if b.appendOnly && m.isCrossOracle() {
				// Oracle validates the target table. SQL Server's column lookup
				// alone cannot distinguish a table from a view.
				b.targets[name] = assessmentTarget{exists: true}
			}
			info := b.crossOracleInfo[m.objName(name)]
			m.assessPlannedTarget(ctx, &b, name, info, true)
		}
	case *damengnative.Preflight:
		if p.Source.Schema != "" {
			b.Scope.SourceSchema = p.Source.Schema
		}
		if p.Target.Schema != "" {
			b.Scope.TargetSchema = p.Target.Schema
		}
		b.native(p)
		if !b.globalBlock && p.Snapshot != nil && m.cfg.Content != "schema_only" {
			for _, table := range p.Snapshot.Tables {
				if ctx.Err() != nil {
					break
				}
				if _, ok := b.index[assessmentKey{ObjectRef: ObjectRef{Kind: "table", Name: table.Name, Table: table.Name}}]; !ok || b.blocked(table.Name) {
					continue
				}
				write := target.AssessmentWrite{Table: table.Name, NewTable: !b.appendOnly}
				for _, col := range table.Columns {
					if col.Writable {
						write.Columns = append(write.Columns, col.Name)
						write.Identity = write.Identity || col.Identity
					}
				}
				b.checkWrite(ctx, table.Name, write)
			}
		}
	case *PartitionPreflight:
		b.partitions(p)
		if !b.globalBlock {
			m.assessOrdinaryTables(ctx, &b, p, progress)
		}
	}
	if b.globalBlock {
		b.cover("table", "skipped", "任务级预检未通过，未继续补充检查。")
		return b.finish()
	}
	for i, t := range plans {
		if ctx.Err() != nil {
			break
		}
		name := t.Info.TableName
		if b.blocked(name) {
			continue
		}
		progress("汇总表结构与目标状态", i+1, len(plans))
		b.put(AssessmentFinding{Kind: "table", Name: name, Target: m.objName(name), Status: "passed", Reason: "通过专用迁移计划检查"})
		m.assessPlannedTarget(ctx, &b, name, &t.Info, true)
		m.assessValues(ctx, &b, &t.Info)
	}
	if len(options.Views) > 0 {
		m.assessViews(ctx, &b, options.Views)
	} else if !m.isDamengNative() {
		b.Notes = append(b.Notes, "本次未选择视图。表迁移不会自动纳入未选择的视图。")
	}
	if b.scanSpecialValues {
		b.Notes = append(b.Notes, "额外扫描仅覆盖可评估表的普通日期列及 PG 数值列，按账号可见行探测零日期、无穷值或 NaN。")
	}
	if !slices.ContainsFunc(b.Items, func(f AssessmentFinding) bool { return f.Kind == "table" }) &&
		!slices.ContainsFunc(b.Items, func(f AssessmentFinding) bool { return f.Status == "blocked" }) && !m.isDamengNative() {
		b.add("task", "迁移范围", "blocked", "所选范围没有匹配的源表", "检查源 Schema、表名及通配符")
	}
	return b.finish()
}

func (m *Migrator) assessEnvironment(ctx context.Context, b *assessmentBuilder) bool {
	schema := m.cfg.TargetSchema
	if schema == "" {
		var err error
		schema, err = target.ResolveRepairSchema(ctx, m.writer)
		if err != nil {
			b.add("schema", "目标 Schema", "blocked", err.Error(), "请指定目标 Schema")
			return false
		}
		m.cfg.TargetSchema = schema
	}
	exists, err := target.AssessmentSchemaExists(ctx, m.writer, schema)
	if err != nil || !exists {
		reason := "目标 Schema 不存在或当前账号不可见"
		if err != nil {
			reason = err.Error()
		}
		b.add("schema", schema, "blocked", reason, "核对目标 Schema 名称、当前账号和目录可见性。请管理员确认访问权限，复评时应能读取该 Schema。")
		return false
	}
	b.add("schema", schema, "passed", "已确认目标 Schema 存在", "")
	version := func(name, v string, e error) {
		if e != nil || v == "" {
			b.add("version", name, "unchecked", "未能确认版本", "请核对数据库版本和兼容模式")
			return
		}
		b.add("version", name, "passed", v, "")
	}
	s, e := source.AssessmentSourceVersion(ctx, m.reader)
	version("源库版本", s, e)
	t, e := target.AssessmentTargetVersion(ctx, m.writer)
	version("目标库版本", t, e)
	b.permissions = target.NewAssessmentPermissions(m.writer, schema)
	if !b.appendOnly && ctx.Err() == nil {
		result := b.permissions.CanCreate(ctx)
		if ctx.Err() != nil {
			return false
		}
		if creator, ok := b.permissions.(target.AssessmentTableCreator); ok && creator.TableScopedCreate() {
			b.tableCreator = creator
			b.createsPassed = make(map[string]bool)
			return true
		}
		suggestion := ""
		if result.Status != "passed" {
			suggestion = "请管理员核实当前账号及生效角色在目标库和 Schema 的建表权限，按需授权后复评。"
		}
		b.put(AssessmentFinding{Kind: "permission", RuleID: "environment.permission", Name: "目标建表权限",
			Status: result.Status, Reason: result.Reason, Suggestion: suggestion})
		return result.Status != "blocked"
	}
	return ctx.Err() == nil
}
