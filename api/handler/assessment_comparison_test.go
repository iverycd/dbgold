package handler

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

type assessmentClient struct {
	t      *testing.T
	router *gin.Engine
}

func newAssessmentClient(t *testing.T) assessmentClient {
	t.Helper()
	setupAnalysisDB(t)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", uint(3))
		c.Set("role", c.GetHeader("role"))
		c.Next()
	})
	RegisterAnalysisRoutes(r.Group("/api"))
	return assessmentClient{t, r}
}

func (a assessmentClient) save(id, parent, status string, owner uint, report datamigrate.AssessmentReport) {
	a.t.Helper()
	b, err := json.Marshal(report)
	require.NoError(a.t, err)
	job := &store.AnalysisJob{Kind: "assessment", JobID: id, ParentID: parent, OwnerID: owner, SourceType: "mysql", TargetType: "postgres", Endpoints: "same",
		Summary:    assessmentHistorySummary(report),
		ConfigJSON: `{"src_conn_id":1,"dst_conn_id":2,"src_database":"biz","target_schema":"public","migrate_mode":"all","migrate_content":"data_only"}`, Status: status, Outcome: "blocked", ReportJSON: string(b)}
	require.NoError(a.t, store.CreateAnalysisJob(job))
}

func (a assessmentClient) do(method, path, role, body string, want int) *httptest.ResponseRecorder {
	a.t.Helper()
	r := httptest.NewRequest(method, "/api/assessment/jobs/"+path, strings.NewReader(body))
	r.Header.Set("role", role)
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, r)
	require.Equalf(a.t, want, w.Code, "%s %s %.200s", path, body, w.Body.Bytes())
	return w
}

func (a assessmentClient) diff(path string) assessmentComparison {
	a.t.Helper()
	var result assessmentComparison
	w := a.do("GET", path, "user", "", 200)
	require.NoError(a.t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(a.t, "no-store", w.Header().Get("Cache-Control"))
	return result
}

func assessmentXLSX(t *testing.T, rec *httptest.ResponseRecorder) *excelize.File {
	t.Helper()
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	file, err := excelize.OpenReader(rec.Body)
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func assessmentColumnCheck(column, status string) datamigrate.AssessmentEvidence {
	return datamigrate.AssessmentEvidence{RuleID: "column.text_capacity", RuleVersion: 1, Kind: "column", Table: "Docs", Name: column, Column: column, Target: column, Status: status}
}

func TestAssessmentComparisonPreviousFirstAndExport(t *testing.T) {
	a := newAssessmentClient(t)
	rep := func(n int) datamigrate.AssessmentReport {
		r := datamigrate.AssessmentReport{ReportVersion: 2}
		compact := datamigrate.AssessmentEvidence{Table: "Docs", Kind: "column", Status: "passed", RuleID: "column.text_capacity", RuleVersion: 1}
		for i := range 5 {
			column := fmt.Sprintf("c%d", i)
			if i < n {
				r.Evidence = append(r.Evidence, assessmentColumnCheck(column, "warning"))
			} else {
				compact.Columns = append(compact.Columns, column)
			}
		}
		if len(compact.Columns) > 0 {
			r.Evidence = append(r.Evidence, compact)
		}
		return r
	}
	a.save("A", "", "done", 3, rep(5))
	a.save("B", "A", "done", 3, rep(2))
	a.save("C", "B", "done", 3, rep(1))
	a.save("D", "B", "done", 3, rep(1))
	one := a.diff("B/comparison")
	require.Equal(t, "A", one.Baseline.JobID)
	require.True(t, one.PreviousAvailable)
	require.False(t, one.FirstAvailable)
	for _, branch := range []string{"C", "D"} {
		previous := a.diff(branch + "/comparison")
		require.Equal(t, "previous", previous.Base)
		require.Equal(t, branch, previous.Current.JobID)
		require.Equal(t, "B", previous.Baseline.JobID)
		require.True(t, previous.FirstAvailable)
		require.Equal(t, assessmentChangeCounts{Persistent: 1, Resolved: 1}, previous.Counts)
		first := a.diff(branch + "/comparison?base=first")
		require.Equal(t, "A", first.Baseline.JobID)
		require.Equal(t, assessmentChangeCounts{Persistent: 1, Resolved: 4}, first.Counts)
		require.Len(t, first.Items, 5)
	}
	file := assessmentXLSX(t, a.do("POST", "C/export", "user", `{"mode":"comparison","base":"first"}`, 200))
	rows, err := file.GetRows("评估概览")
	require.NoError(t, err)
	require.Contains(t, rows, []string{"基准任务", "A"})
	require.Contains(t, rows, []string{"本次任务", "C"})
	require.Contains(t, rows, []string{"已解决", "4"})
	require.Contains(t, rows, []string{"对比方式", "首次评估"})
	diff, err := file.GetRows("复评差异")
	require.NoError(t, err)
	require.Len(t, diff, 6)
	require.Equal(t, []string{"告警", "通过"}, diff[5][7:9])
	a.do("GET", "C/comparison?base=first&job_id=D", "user", "", 400)
	a.do("GET", "C/comparison?base=first&base=previous", "user", "", 400)
	a.do("GET", "C/comparison?base=other", "user", "", 400)
	a.do("POST", "C/export", "user", `{"mode":"comparison","base":"first","job_id":"D"}`, 400)
	var n int64
	require.NoError(t, store.DB.Model(&store.AnalysisJob{}).Count(&n).Error)
	require.EqualValues(t, 4, n)
}

func TestAssessmentComparisonTraversalPermissions(t *testing.T) {
	a := newAssessmentClient(t)
	r := datamigrate.AssessmentReport{ReportVersion: 2, Evidence: []datamigrate.AssessmentEvidence{assessmentColumnCheck("private_name", "warning")}}
	a.save("root", "", "done", 9, r)
	a.save("child", "root", "done", 3, datamigrate.AssessmentReport{ReportVersion: 2})
	w := a.do("GET", "child/comparison", "user", "", 200)
	require.NotContains(t, w.Body.String(), "private_name")
	require.NotContains(t, w.Body.String(), "root")
	a.do("GET", "root/comparison", "user", "", 404)
	a.do("POST", "child/export", "user", `{"mode":"comparison","base":"previous"}`, 409)
	a.do("POST", "root/export", "user", `{"mode":"filtered","status":"warning"}`, 404)
	require.Contains(t, a.do("GET", "child/comparison", "admin", "", 200).Body.String(), "private_name")
	a.do("POST", "child/export", "admin", `{"mode":"comparison","base":"previous"}`, 200)
	a.do("GET", "child", "user", "", 200)
	a.save("next", "child", "done", 3, r)
	child := a.diff("next/comparison")
	require.True(t, child.PreviousAvailable)
	require.False(t, child.FirstAvailable)
	a.do("POST", "next/export", "user", `{"mode":"comparison","base":"first"}`, 409)
	a.save("fa", "", "failed", 3, r)
	a.save("ok", "fa", "done", 3, r)
	a.save("cancelled", "ok", "cancelled", 3, r)
	a.save("interrupted", "cancelled", "interrupted", 3, r)
	a.save("failed", "interrupted", "failed", 3, r)
	a.save("latest", "failed", "done", 3, r)
	latest := a.diff("latest/comparison")
	require.Equal(t, "ok", latest.Baseline.JobID)
	require.False(t, latest.FirstAvailable)
	require.Nil(t, a.diff("latest/comparison?base=first").Baseline)
	a.save("loop", "loop", "done", 3, r)
	a.save("broken", "deleted", "done", 3, r)
	for _, id := range []string{"loop", "broken", "failed", "cancelled", "interrupted"} {
		out := a.diff(id + "/comparison")
		require.Nil(t, out.Baseline)
		require.NotEmpty(t, out.Message)
		a.do("GET", id, "user", "", 200)
	}
	w = httptest.NewRecorder()
	a.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/data-compare/jobs/child/comparison", nil))
	require.Equal(t, 404, w.Code)
}

func TestAssessmentComparisonUnavailableBaseline(t *testing.T) {
	a := newAssessmentClient(t)
	r := datamigrate.AssessmentReport{ReportVersion: 2}
	a.save("first", "", "done", 3, r)
	a.save("middle", "first", "done", 3, r)
	a.save("last", "middle", "done", 3, r)
	require.Equal(t, "first", a.diff("last/comparison?base=first").Baseline.JobID)
	// A download is a separate request, even after the page was authorized.
	first := store.DB.Model(&store.AnalysisJob{}).Where("job_id = ?", "first")
	require.NoError(t, first.Update("owner_id", 9).Error)
	a.do("POST", "last/export", "user", `{"mode":"comparison","base":"first"}`, 409)
	require.NoError(t, first.Updates(map[string]any{"owner_id": 3, "report_json": "null"}).Error)
	bad := a.diff("last/comparison?base=first")
	require.Nil(t, bad.Baseline)
	require.NotEmpty(t, bad.Message)
	require.False(t, bad.FirstAvailable)
	require.True(t, bad.PreviousAvailable)
	require.Equal(t, "middle", a.diff("last/comparison").Baseline.JobID)
	a.do("GET", "last/export", "user", "", 200)
}

func TestAssessmentComparisonEvidence(t *testing.T) {
	// One column can have independent rules. Only a pass for the exact
	// rule and object confirms a risk is new or resolved.
	old := assessmentColumnCheck("Title", "warning")
	num := old
	num.RuleID = "column.precision"
	changed := old
	changed.Status = "blocked"
	changed.Reason = "文案已调整"
	now := num
	now.Status = "passed"
	early := assessmentColumnCheck("A", "blocked")
	early.RuleID = "column.exists"
	newBlock := assessmentColumnCheck("B", "blocked")
	newBlock.RuleID = "column.exists"
	f := datamigrate.AssessmentFinding{Table: "Docs", Kind: "table", Column: "A", Name: "Docs", Status: "blocked"}
	before := datamigrate.AssessmentReport{ReportVersion: 2, Items: []datamigrate.AssessmentFinding{f}, Evidence: []datamigrate.AssessmentEvidence{old, num, old, early, assessmentColumnCheck("x", "passed"), assessmentColumnCheck("y", "warning")}}
	f.Column = "B"
	after := datamigrate.AssessmentReport{ReportVersion: 2, Items: []datamigrate.AssessmentFinding{f}, Evidence: []datamigrate.AssessmentEvidence{newBlock, now, changed, assessmentColumnCheck("x", "warning"), assessmentColumnCheck("y", "unchecked")}}
	var out assessmentComparison
	out.compare(&before, &after)
	require.Equal(t, assessmentChangeCounts{Persistent: 1, Resolved: 1, Unverified: 2, Unclassified: 1, Added: 1}, out.Counts)
	for _, item := range out.Items {
		if item.Change == "persistent" {
			require.Equal(t, "warning", item.Before)
			require.Equal(t, "blocked", item.After)
			require.Contains(t, item.Reason, "文案已调整")
		}
		if item.Change == "unclassified" {
			require.Equal(t, "B", item.Column)
		}
		if item.Column == "A" {
			require.Equal(t, "unverified", item.Change)
			require.Contains(t, item.Reason, "受阻")
		}
	}
	for _, change := range []func(*datamigrate.AssessmentEvidence){
		func(e *datamigrate.AssessmentEvidence) { e.RuleVersion++ },
		func(e *datamigrate.AssessmentEvidence) { e.Target = "new" },
		func(e *datamigrate.AssessmentEvidence) { e.Table = "DOCS" },
		func(e *datamigrate.AssessmentEvidence) { e.RuleID = "" },
	} {
		other := old
		change(&other)
		var mismatch assessmentComparison
		mismatch.compare(&datamigrate.AssessmentReport{Evidence: []datamigrate.AssessmentEvidence{old}}, &datamigrate.AssessmentReport{Evidence: []datamigrate.AssessmentEvidence{other}})
		require.Equal(t, assessmentChangeCounts{Unverified: 1, Unclassified: 1}, mismatch.Counts)
	}
	old.RuleID = ""
	other := old
	other.Reason = "另一个缺少规则编号的诊断"
	var unknown assessmentComparison
	both := datamigrate.AssessmentReport{Evidence: []datamigrate.AssessmentEvidence{old, other}}
	unknown.compare(&both, &both)
	require.Equal(t, assessmentChangeCounts{Unverified: 2, Unclassified: 2}, unknown.Counts)
}

func TestAssessmentComparisonLegacyAndScope(t *testing.T) {
	a := newAssessmentClient(t)
	a.save("old", "", "done", 3, datamigrate.AssessmentReport{Items: []datamigrate.AssessmentFinding{{Kind: "column", Name: "title", Table: "Docs", Status: "warning", Reason: "原告警"}}})
	r := datamigrate.AssessmentReport{ReportVersion: 2, Evidence: []datamigrate.AssessmentEvidence{assessmentColumnCheck("title", "warning")}}
	a.save("new", "old", "done", 3, r)
	legacy := a.diff("new/comparison")
	require.Equal(t, assessmentChangeCounts{Unclassified: 1, Unverified: 1}, legacy.Counts)
	require.Contains(t, legacy.Message, "旧报告")
	a.do("GET", "old/export", "user", "", 200)
	r.Scope = &datamigrate.AssessmentScope{SourceSchema: "biz", TargetSchema: "other", Content: "data_only", Mode: "all"}
	a.save("changed", "new", "done", 3, r)
	result := a.diff("changed/comparison")
	require.Contains(t, result.Message, "实际范围")
	require.Equal(t, legacy.Counts, result.Counts)
	for field, value := range map[string]string{"endpoints": "new server", "config_json": `{"migrate_content":"both"}`} {
		a.save(field, "new", "done", 3, r)
		require.NoError(t, store.DB.Model(&store.AnalysisJob{}).Where("job_id = ?", field).Update(field, value).Error)
		d := a.diff(field + "/comparison")
		require.NotEmpty(t, d.Message)
		require.Equal(t, legacy.Counts, d.Counts)
	}
}

func TestAssessmentExportFilteredAndFull(t *testing.T) {
	a := newAssessmentClient(t)
	r := datamigrate.AssessmentReport{ReportVersion: 2, TaskImpact: "partial", TableSummary: &datamigrate.AssessmentTableSummary{Total: 3, Affected: 2, Blocked: 1},
		Coverage: []datamigrate.AssessmentCoverage{{Kind: "index", Status: "unchecked", Reason: "权限不足"}}}
	for i := range 25 {
		f := datamigrate.AssessmentFinding{Kind: "column", Group: "字段", Table: "Docs", Name: fmt.Sprintf("=A%d", i), Status: "warning", Reason: "长度风险", Suggestion: "Check TITLE",
			Impact: "object", Details: []datamigrate.AssessmentDetail{{Status: "warning", SourceType: "VARCHAR(128)", TargetType: "VARCHAR(64)", Suggestion: "核对索引并重新评估"}}}
		if i >= 14 {
			f.Suggestion = "hidden"
		}
		if i == 22 {
			f.Kind = "table"
			f.Suggestion = "Title"
		}
		if i == 23 {
			f.Status = "passed"
			f.Suggestion = "Title"
		}
		r.Items = append(r.Items, f)
	}
	a.save("report", "", "done", 3, r)
	file := assessmentXLSX(t, a.do("POST", "report/export", "user", `{"mode":"filtered","status":"warning","kind":"column","keyword":"  TitLE "}`, 200))
	require.Equal(t, []string{"评估概览", "整改清单"}, file.GetSheetList())
	rows, err := file.GetRows("整改清单")
	require.NoError(t, err)
	require.Len(t, rows, 15)
	require.Equal(t, "=A0", rows[1][2])
	formula, err := file.GetCellFormula("整改清单", "C2")
	require.NoError(t, err)
	require.Empty(t, formula)
	require.Contains(t, rows[1][10], "VARCHAR(128) → VARCHAR(64)")
	require.Contains(t, rows[1][10], "核对索引并重新评估")
	overview, err := file.GetRows("评估概览")
	require.NoError(t, err)
	require.Contains(t, overview, []string{"匹配数", "14 项（概览统计仍为完整报告）"})
	require.Contains(t, overview, []string{"任务影响", "部分表受阻"})
	require.Contains(t, overview, []string{"检查范围 · 索引", "未检查 · 权限不足"})
	require.Contains(t, overview, []string{"逻辑表统计", "共 3 张，涉及风险 2 张，其中明确受阻 1 张。风险包含告警和未检查项。"})
	all := assessmentXLSX(t, a.do("GET", "report/export", "user", "", 200))
	require.Equal(t, []string{"评估概览", "风险清单", "全部检查"}, all.GetSheetList())
	rows, err = all.GetRows("全部检查")
	require.NoError(t, err)
	require.Len(t, rows, 26)
	for _, body := range []string{`{}`, `{"mode":"filtered"}`, `{"mode":"filtered","status":"unknown"}`, `{"mode":"comparison","base":"previous","status":"warning"}`, `{"mode":"filtered","keyword":"x"}{}`} {
		a.do("POST", "report/export", "user", body, 400)
	}
	a.do("POST", "report/export", "user", `{"mode":"filtered","keyword":"no match"}`, 409)
}

func TestAssessmentComparisonRequiresSameTargetTable(t *testing.T) {
	before := assessmentColumnCheck("title", "warning")
	before.TargetTable = "Docs"
	after := before
	after.TargetTable, after.Status = "docs", "passed"
	var diff assessmentComparison
	diff.compare(&datamigrate.AssessmentReport{Evidence: []datamigrate.AssessmentEvidence{before}},
		&datamigrate.AssessmentReport{Evidence: []datamigrate.AssessmentEvidence{after}})
	require.Equal(t, assessmentChangeCounts{Unverified: 1}, diff.Counts)
}

func TestAssessmentReportComparisonRoundTrip(t *testing.T) {
	a := newAssessmentClient(t)
	save := func(id, parent string, baseline int64) {
		r := datamigrate.AssessMongo(&datamigrate.MongoPreflight{Database: "dst", WriteMode: "append",
			Tables: []*datamigrate.MongoTableResult{{Table: "Docs", Collection: "Docs", Baseline: baseline, Status: "ready"}}})
		r.Scope.SourceSchema, r.Scope.Mode, r.Scope.Content = "biz", "all", "data_only"
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		require.NoError(t, store.CreateAnalysisJob(&store.AnalysisJob{
			Kind: "assessment", JobID: id, ParentID: parent, OwnerID: 3, SourceType: "mysql", TargetType: "mongodb",
			Endpoints: "same", Status: "done", Summary: assessmentHistorySummary(r), ReportJSON: string(raw),
			ConfigJSON: `{"src_conn_id":1,"dst_conn_id":2,"src_database":"biz","target_schema":"dst","migrate_mode":"all","migrate_content":"data_only","mongo_write_mode":"append"}`,
		}))
	}
	save("docs-a", "", 3)
	save("docs-b", "docs-a", 0)
	save("docs-c", "docs-b", 2)
	diff := a.diff("docs-b/comparison")
	require.Equal(t, assessmentChangeCounts{Resolved: 1}, diff.Counts)
	require.Equal(t, "target.rows", diff.Items[0].RuleID)
	require.Equal(t, assessmentChangeCounts{Added: 1}, a.diff("docs-c/comparison").Counts)
	require.Equal(t, assessmentChangeCounts{Persistent: 1}, a.diff("docs-c/comparison?base=first").Counts)
	file := assessmentXLSX(t, a.do("POST", "docs-b/export", "user", `{"mode":"comparison","base":"previous"}`, 200))
	rows, err := file.GetRows(file.GetSheetList()[1])
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Contains(t, rows[1], "已解决")
	require.Contains(t, rows[1], "Docs")
}
