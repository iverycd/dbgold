package datamigrate

import (
	"fmt"
	"iter"
	"slices"
)

// Version 2 adds evidence without changing the presentation or counting unit
// of the original four-state list. A nil summary means no logical table was
// assessed; a confirmed empty selection has a non-nil summary with zero tables.
type AssessmentScope struct {
	SourceSchema string `json:"source_schema"`
	TargetSchema string `json:"target_schema"`
	Mode         string `json:"mode"`
	Content      string `json:"content"`
}

type AssessmentTableSummary struct {
	Total    int `json:"total"`
	Affected int `json:"affected"`
	Blocked  int `json:"blocked"`
}

type AssessmentCoverage struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type AssessmentDetail struct {
	RuleID     string `json:"rule_id,omitempty"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	Suggestion string `json:"suggestion"`
	SourceType string `json:"source_type,omitempty"`
	TargetType string `json:"target_type,omitempty"`
	TemplateID string `json:"template_id,omitempty"`
}

// A rule identifies a particular test, never a translated description.
// Diagnostics from planners without specific rule IDs are not proof that
// a particular prior check passed.
type AssessmentEvidence struct {
	RuleID      string `json:"rule_id,omitempty"`
	RuleVersion int    `json:"rule_version,omitempty"`
	Kind        string `json:"kind"`
	Table       string `json:"table,omitempty"`
	TargetTable string `json:"target_table,omitempty"`
	Name        string `json:"name,omitempty"`
	Column      string `json:"column,omitempty"`
	Target      string `json:"target,omitempty"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	// Consecutive checks on identically mapped columns need only their names.
	Columns []string `json:"columns,omitempty"`
}

type assessmentEvidenceKey struct {
	assessmentKey
	rule, target, diagnostic string
}

// Checks expands compact positive evidence only for a comparison. The report
// page need not render an item per successfully checked column.
func (r *AssessmentReport) Checks() iter.Seq[AssessmentEvidence] {
	return func(yield func(AssessmentEvidence) bool) {
		for _, e := range r.Evidence {
			if len(e.Columns) == 0 {
				if !yield(e) {
					return
				}
				continue
			}
			columns := e.Columns
			e.Columns = nil
			for _, col := range columns {
				e.Name, e.Column, e.Target = col, col, col
				if !yield(e) {
					return
				}
			}
		}
	}
}

func (b *assessmentBuilder) cover(kind, status, reason string) {
	c := AssessmentCoverage{Kind: kind, Status: status, Reason: reason}
	if !slices.Contains(b.Coverage, c) {
		b.Coverage = append(b.Coverage, c)
	}
}

func (b *assessmentBuilder) pass(f AssessmentFinding) {
	f.Status = "passed"
	b.recordEvidence(f)
}

func (b *assessmentBuilder) recordEvidence(f AssessmentFinding) {
	if f.Status == "passed" && f.RuleID == "" {
		return
	}
	e := AssessmentEvidence{RuleID: f.RuleID, Kind: f.Kind, Table: f.Table, Name: f.Name, Column: f.Column, Target: f.Target, Status: f.Status}
	if f.RuleID != "" {
		e.RuleVersion = 1
	}
	if f.RuleID == assessmentWriteRule {
		e.TargetTable = f.Target
	} else if f.Table != "" && (f.Kind != "table" || f.RuleID == "column.exists") {
		if i, ok := b.index[assessmentKey{ObjectRef: ObjectRef{Kind: "table", Table: f.Table, Name: f.Table}}]; ok {
			e.TargetTable = b.Items[i].Target
		}
	}
	if f.Status != "passed" {
		e.Reason = f.Reason
	}
	// A missing column is a table blocker in the legacy view. Preserve the
	// column identity in comparisons, even when several diagnostics merge.
	if e.RuleID == "column.exists" {
		e.Kind, e.Name = "column", e.Column
	}
	if b.evidenceIndex == nil {
		b.evidenceIndex = make(map[assessmentEvidenceKey]int)
	}
	if e.Status == "passed" && e.Column != "" && e.Column == e.Name && e.Name == e.Target {
		e.Columns = []string{e.Column}
		e.Name, e.Column, e.Target = "", "", ""
	}
	key := assessmentEvidenceKey{assessmentKey: assessmentKey{ObjectRef{Kind: e.Kind, Table: e.Table, Name: e.Name}, e.Column}, rule: e.RuleID, target: e.Target}
	if e.RuleID == "" {
		// Suppress duplicates from the partition and top-level plans within
		// this run only. Never use diagnostic text to match across reports.
		key.diagnostic = e.Reason
	}
	if idx, ok := b.evidenceIndex[key]; ok {
		old := &b.Evidence[idx]
		if len(e.Columns) != 0 {
			old.Columns = append(old.Columns, e.Columns...)
		} else if assessmentRank(e.Status) > assessmentRank(old.Status) {
			*old = e
		}
		return
	}
	b.evidenceIndex[key] = len(b.Evidence)
	b.Evidence = append(b.Evidence, e)
}

func (b *assessmentBuilder) affect(table string) {
	if table == "" {
		return
	}
	if b.affected == nil {
		b.affected = make(map[string]bool)
	}
	b.affected[table] = true
}

// BlocksTable distinguishes a failure of the whole load from an unrelated
// object's diagnostic. Older reports did not record Impact.
func (f AssessmentFinding) BlocksTable() bool {
	return f.Status == "blocked" && (f.Kind == "table" || f.Impact == "table" && f.Table != "")
}

func (b *assessmentBuilder) record(f *AssessmentFinding) {
	if f.Impact == "" {
		switch f.Kind {
		case "table":
			f.Impact = "table"
		case "task", "selection", "driver", "config", "settings", "instance", "schema", "permission", "version", "target", "metadata":
			if f.Table == "" {
				f.Impact = "task"
			} else {
				f.Impact = "object"
			}
		default:
			f.Impact = "object"
		}
	}
	if f.BlocksTable() {
		if b.blockedTables == nil {
			b.blockedTables = make(map[string]bool)
		}
		b.blockedTables[f.Table] = true
	}
	if f.Impact == "task" && f.Status == "blocked" {
		b.globalBlock = true
		// Legacy preview types have no separate empty-selection code. Restrict
		// this adapter to their explicit scope errors, never object messages.
		switch f.Reason {
		case "所选范围没有可迁移的源表", "所选范围没有匹配的源表", "筛选范围没有匹配的可迁移源表", "没有可迁移的表":
			b.noMatch = true
		}
	}
	if f.Status != "passed" {
		b.affect(f.Table)
		if len(f.Details) == 0 {
			f.Details = []AssessmentDetail{{RuleID: f.RuleID, Status: f.Status, Reason: f.Reason, Suggestion: f.Suggestion}}
		}
	}
	// Same-name targets have one summary row in the original list but
	// independent evidence per table, recorded by assessExisting.
	if f.RuleID != "target.same_name" || f.Table != "" {
		b.recordEvidence(*f)
	}
}

type assessmentScan struct {
	columns, matched, failed, empty int
}

func (b *assessmentBuilder) summarize() {
	b.ReportVersion = 2
	var sum AssessmentTableSummary
	// put has already merged the logical root names with exact identity.
	for _, item := range b.Items {
		if item.Kind != "table" {
			continue
		}
		sum.Total++
		if b.blocked(item.Table) {
			sum.Blocked++
		}
		if b.affected[item.Table] {
			sum.Affected++
		}
	}
	if sum.Total > 0 || b.noMatch {
		b.TableSummary = &sum
	}
	switch {
	case b.noMatch && sum.Total == 0:
		b.TaskImpact = "no_match"
	case b.globalBlock:
		b.TaskImpact = "blocked"
	case sum.Total == 0:
		b.TaskImpact = "unknown"
	case sum.Total == sum.Blocked:
		b.TaskImpact = "all_blocked"
	case sum.Blocked != 0:
		b.TaskImpact = "partial"
	default:
		b.TaskImpact = "clear"
	}
	if sum.Total > 0 {
		b.cover("table", "checked", fmt.Sprintf("已取得 %d 张逻辑表的评估记录，其中 %d 张明确受阻。", sum.Total, sum.Blocked))
	}
	if b.scanSpecialValues {
		s := b.scan
		if s.columns > 0 {
			b.cover("values", "checked", fmt.Sprintf("特殊值扫描覆盖 %d 列，%d 列命中，%d 列未命中。", s.columns, s.matched, s.columns-s.matched))
		}
		if s.failed > 0 {
			b.cover("values", "failed", fmt.Sprintf("%d 张表未能完成特殊值扫描，请核对读取权限和数据库支持。", s.failed))
		}
		if s.empty > 0 {
			b.cover("values", "not_applicable", fmt.Sprintf("%d 张表没有适用的特殊值检查列。", s.empty))
		}
		if s == (assessmentScan{}) {
			b.cover("values", "skipped", "本次没有可执行额外特殊值扫描的表。")
		}
	}
}
