package handler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"slices"
	"time"

	"dbgold/datamigrate"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type assessmentReference struct {
	JobID     string    `json:"job_id"`
	CreatedAt time.Time `json:"created_at"`
}

type assessmentComparison struct {
	Base              string                 `json:"base"`
	Current           assessmentReference    `json:"current"`
	Baseline          *assessmentReference   `json:"baseline,omitempty"`
	FirstAvailable    bool                   `json:"first_available"`
	PreviousAvailable bool                   `json:"previous_available"`
	Message           string                 `json:"message,omitempty"`
	Counts            assessmentChangeCounts `json:"counts"`
	Items             []assessmentChange     `json:"items"`
}

type assessmentChangeCounts struct {
	Added        int `json:"added"`
	Persistent   int `json:"persistent"`
	Resolved     int `json:"resolved"`
	Unverified   int `json:"unverified"`
	Unclassified int `json:"unclassified"`
}

type assessmentChange struct {
	Change string `json:"change"`
	Kind   string `json:"kind"`
	RuleID string `json:"rule_id,omitempty"`
	Name   string `json:"name"`
	Table  string `json:"table,omitempty"`
	Column string `json:"column,omitempty"`
	Target string `json:"target,omitempty"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
	Reason string `json:"reason"`
}

func (m analysisModule) compareAssessment(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	base := "previous"
	if values, ok := query["base"]; ok && len(values) == 1 {
		base = values[0]
		delete(query, "base")
	}
	if err != nil || len(query) != 0 || (base != "previous" && base != "first") {
		c.JSON(400, gin.H{"error": "对比基准只能选择上次或首次评估"})
		return
	}
	if j := m.owned(c); j != nil {
		if result := assessmentDiff(c, j, base); result != nil {
			c.JSON(200, result)
		}
	}
}

// Only the current branch can supply a baseline. A missing or inaccessible
// link stops the walk, even if a job earlier in the chain would be visible.
func assessmentAncestors(ctx context.Context, j *store.AnalysisJob, owner uint, admin bool) (previous, first string, err error) {
	seen := map[string]bool{j.JobID: true}
	for id := j.ParentID; id != ""; {
		if seen[id] {
			return "", "", nil
		}
		seen[id] = true
		link, e := store.GetAnalysisJobLink(ctx, "assessment", id, owner, admin)
		if errors.Is(e, gorm.ErrRecordNotFound) {
			break
		}
		if e != nil {
			return "", "", e
		}
		if link.Status == "done" && link.HasReport {
			if previous == "" {
				previous = id
			}
			if link.ParentID == "" && previous != id {
				first = id
			}
		}
		id = link.ParentID
	}
	return previous, first, nil
}

// GET and Excel use the same authorization, selection and classification.
func assessmentDiff(c *gin.Context, current *store.AnalysisJob, base string) *assessmentComparison {
	c.Header("Cache-Control", "no-store")
	out := &assessmentComparison{
		Current: assessmentReference{current.JobID, current.CreatedAt}, Base: base,
		Items: []assessmentChange{},
	}
	if current.Status != "done" || current.ReportJSON == "" {
		out.Message = "本次评估没有已完成的报告，无法对比"
		return out
	}
	owner, admin := middleware.GetCurrentUserID(c), middleware.IsAdmin(c)
	previous, first, err := assessmentAncestors(c.Request.Context(), current, owner, admin)
	if err != nil {
		c.JSON(500, gin.H{"error": "读取复评记录失败"})
		return nil
	}
	out.PreviousAvailable, out.FirstAvailable = previous != "", first != ""
	id := previous
	if base == "first" {
		id = first
	}
	if id == "" {
		out.Message = "没有可供对比的基准报告，请核对任务状态和访问权限"
		return out
	}
	prior, err := store.GetAnalysisJob("assessment", id, owner, admin)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(500, gin.H{"error": "读取基准报告失败"})
		return nil
	}
	var before, after *datamigrate.AssessmentReport
	if err != nil || prior.Status != "done" || json.Unmarshal([]byte(prior.ReportJSON), &before) != nil || before == nil {
		if base == "first" {
			out.FirstAvailable = false
		} else {
			out.PreviousAvailable = false
		}
		out.Message = "无法读取所选报告，请核对任务状态和访问权限"
		return out
	}
	if json.Unmarshal([]byte(current.ReportJSON), &after) != nil || after == nil {
		out.PreviousAvailable, out.FirstAvailable = false, false
		out.Message = "无法读取本次评估报告"
		return out
	}
	out.Baseline = &assessmentReference{prior.JobID, prior.CreatedAt}
	out.Message = assessmentScopeDifference(prior, current, before, after)
	out.compare(before, after)
	return out
}

// Configuration is immutable. Compare both requested and resolved namespaces,
// since e.g. a target schema can be inferred during preflight.
func assessmentScopeDifference(prior, current *store.AnalysisJob, before, after *datamigrate.AssessmentReport) string {
	if before.ReportVersion < 2 || before.ReportVersion != after.ReportVersion {
		return "旧报告缺少检查依据或报告版本不同，仅分别列出风险"
	}
	if prior.Endpoints == "" || prior.Endpoints != current.Endpoints ||
		prior.TargetType != current.TargetType || prior.SourceType != current.SourceType {
		return "无法确认两次评估的连接及账号一致，仅分别列出风险"
	}
	var a, b assessmentConfig
	if json.Unmarshal([]byte(prior.ConfigJSON), &a) != nil || json.Unmarshal([]byte(current.ConfigJSON), &b) != nil ||
		!reflect.DeepEqual(a, b) {
		return "两次评估的配置不同或不可用，仅分别列出风险"
	}
	scope := func(r *datamigrate.AssessmentReport) datamigrate.AssessmentScope {
		if r.Scope != nil {
			return *r.Scope
		}
		return datamigrate.AssessmentScope{SourceSchema: a.SrcDatabase, TargetSchema: a.TargetSchema, Mode: a.MigrateMode, Content: a.MigrateContent}
	}
	if scope(before) != scope(after) {
		return "两次评估的实际范围或迁移内容不同，仅分别列出风险"
	}
	return ""
}

type assessmentRiskKey struct {
	Kind, Table, Name, Column, Target, TargetTable, RuleID string
	RuleVersion                                            int
}

func riskKey(e datamigrate.AssessmentEvidence) assessmentRiskKey {
	return assessmentRiskKey{e.Kind, e.Table, e.Name, e.Column, e.Target, e.TargetTable, e.RuleID, e.RuleVersion}
}

func isAssessmentRisk(status string) bool {
	return status == "warning" || status == "blocked"
}

// Keep only risks in memory. Passes for large schemas are compact on disk
// and need to be examined only for rules that flagged a risk on the other side.
type assessmentRisks map[assessmentRiskKey]datamigrate.AssessmentEvidence

func assessmentReportRisks(r *datamigrate.AssessmentReport) (assessmentRisks, []datamigrate.AssessmentEvidence) {
	risks := assessmentRisks{}
	var unstructured []datamigrate.AssessmentEvidence
	for e := range r.Checks() {
		if !isAssessmentRisk(e.Status) {
			continue
		}
		if e.RuleID == "" || e.RuleVersion <= 0 {
			// Several diagnostics can concern the same object. Keep them
			// separate without using their wording to establish identity.
			unstructured = append(unstructured, e)
			continue
		}
		key := riskKey(e)
		if risks[key].Status != "blocked" {
			risks[key] = e
		}
	}
	// Merged items are a compatibility fallback only. A blocked table
	// can already be represented by evidence on its missing column.
	if len(r.Evidence) > 0 {
		return risks, unstructured
	}
	for _, item := range r.Items {
		if !isAssessmentRisk(item.Status) {
			continue
		}
		// A legacy/unstructured finding remains visible without manufacturing
		// a rule or treating a later omission as a successful recheck.
		e := datamigrate.AssessmentEvidence{Kind: item.Kind, Name: item.Name, Table: item.Table,
			Column: item.Column, Target: item.Target, Status: item.Status, Reason: item.Reason}
		unstructured = append(unstructured, e)
	}
	return risks, unstructured
}

// Only a pass on exactly the same rule and object counts. A stronger
// result (risk or incomplete check) always takes priority over a pass.
func (risks assessmentRisks) includeChecks(r *datamigrate.AssessmentReport, opposite assessmentRisks) {
	if len(opposite) == 0 {
		return
	}
	for e := range r.Checks() {
		if e.Status != "passed" && e.Status != "unchecked" {
			continue
		}
		key := riskKey(e)
		if !isAssessmentRisk(opposite[key].Status) {
			continue
		}
		if status := risks[key].Status; status == "" || status == "passed" {
			risks[key] = e
		}
	}
}

func (out *assessmentComparison) compare(before, after *datamigrate.AssessmentReport) {
	old, oldUnknown := assessmentReportRisks(before)
	now, nowUnknown := assessmentReportRisks(after)
	for _, e := range oldUnknown {
		out.addChange("unverified", e, e.Status, "", "基准缺少可核对的规则标识或版本，无法确认是否解决")
	}
	for _, e := range nowUnknown {
		out.addChange("unclassified", e, "", e.Status, "本次缺少可核对的规则标识或版本，无法确认是否新增")
	}
	sameScope := out.Message == ""
	blocked := make(map[string]bool)
	if sameScope {
		old.includeChecks(before, now)
		now.includeChecks(after, old)
		for _, item := range after.Items {
			if item.Kind == "table" && item.Status == "blocked" && item.Table != "" {
				blocked[item.Table] = true
			}
		}
	}
	for key, prior := range old {
		if !isAssessmentRisk(prior.Status) {
			continue
		}
		n := now[key]
		if !sameScope {
			n = datamigrate.AssessmentEvidence{}
		}
		switch {
		case isAssessmentRisk(n.Status):
			out.addChange("persistent", n, prior.Status, n.Status, "同一问题仍存在")
			delete(now, key)
		case n.Status == "passed":
			out.addChange("resolved", n, prior.Status, "passed", "同一对象和规则本次已明确通过。原问题为"+cmp.Or(prior.Reason, prior.RuleID))
		default:
			reason := "本次缺少同一对象、映射和规则版本的检查依据"
			if blocked[key.Table] {
				reason = "本次该表受阻，缺少同一规则的复核结果"
			}
			out.addChange("unverified", prior, prior.Status, n.Status, cmp.Or(n.Reason, out.Message, reason))
		}
	}
	for key, n := range now {
		if !isAssessmentRisk(n.Status) {
			continue
		}
		p := old[key]
		if !sameScope {
			p = datamigrate.AssessmentEvidence{}
		}
		if p.Status == "passed" {
			out.addChange("added", n, "passed", n.Status, "基准检查通过，本次发现风险")
		} else {
			out.addChange("unclassified", n, p.Status, n.Status, cmp.Or(out.Message, "基准缺少可比的检查依据，无法确认是否新增"))
		}
	}
	slices.SortFunc(out.Items, func(a, b assessmentChange) int {
		return cmp.Or(cmp.Compare(a.Change, b.Change), cmp.Compare(a.Table, b.Table), cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Name, b.Name), cmp.Compare(a.Column, b.Column), cmp.Compare(a.Target, b.Target), cmp.Compare(a.RuleID, b.RuleID),
			cmp.Compare(a.Reason, b.Reason))
	})
}

func (out *assessmentComparison) addChange(change string, e datamigrate.AssessmentEvidence, before, after, reason string) {
	switch change {
	case "added":
		out.Counts.Added++
	case "persistent":
		out.Counts.Persistent++
	case "resolved":
		out.Counts.Resolved++
	case "unverified":
		out.Counts.Unverified++
	case "unclassified":
		out.Counts.Unclassified++
	}
	if e.Reason != "" && e.Reason != reason {
		reason += "。" + e.Reason
	}
	out.Items = append(out.Items, assessmentChange{Change: change, RuleID: e.RuleID, Kind: e.Kind, Name: e.Name,
		Table: e.Table, Column: e.Column, Target: e.Target, Before: before, After: after, Reason: reason})
}
