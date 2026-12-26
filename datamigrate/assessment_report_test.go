package datamigrate

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestAssessmentSummaryLimitsImpactToLogicalTables(t *testing.T) {
	b := assessmentBuilder{}
	for _, name := range []string{"Docs", "docs", "Docs"} {
		b.add("table", name, "passed", "计划已核对", "")
	}
	b.put(AssessmentFinding{Kind: "index", Table: "Docs", Name: "idx", Status: "blocked", Reason: "索引不支持"})
	b.put(AssessmentFinding{Kind: "foreign_key", Table: "Docs", Name: "fk", Status: "blocked", Reason: "外键不支持"})
	b.put(AssessmentFinding{Kind: "partition", Table: "Docs", Name: "leaf", Status: "warning", Reason: "分区告警"})
	r := b.finish()
	require.Equal(t, &AssessmentTableSummary{Total: 2, Affected: 1}, r.TableSummary)
	require.Equal(t, "clear", r.TaskImpact)
	require.Equal(t, 2, r.Counts.Blocked)
	require.Equal(t, "object", r.Items[0].Impact)
	require.Equal(t, 2, r.ReportVersion)

	m, _, _ := newPartitionFlow(t, "Only")
	m.cfg.Mode, m.cfg.Filter = "include", "Absent"
	r = m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, "no_match", r.TaskImpact, "%+v", r.Items)
	require.Equal(t, &AssessmentTableSummary{}, r.TableSummary)

	r = AssessMongo(&MongoPreflight{Error: "连接失败"})
	require.Equal(t, "blocked", r.TaskImpact)
	require.Nil(t, r.TableSummary)
	r = AssessMongo(&MongoPreflight{Error: "全部源表被预检阻止", Tables: []*MongoTableResult{{Table: "Only", Status: "blocked", Error: "无法映射"}}})
	require.Equal(t, "all_blocked", r.TaskImpact)
	require.Equal(t, &AssessmentTableSummary{Total: 1, Affected: 1, Blocked: 1}, r.TableSummary)
}

func TestAssessmentRuleEvidencePrecedesMerging(t *testing.T) {
	b := assessmentBuilder{}
	for _, id := range []string{"a", "b", "a"} {
		b.put(AssessmentFinding{RuleID: id, Kind: "column", Table: "Docs", Name: "title", Target: "title", Status: "warning", Reason: id})
	}
	for range 2 {
		b.add("metadata", "未知", "unchecked", "未提供", "")
	}
	r := b.finish()
	require.Len(t, r.Items, 2)
	require.Len(t, r.Items[0].Details, 2)
	require.Len(t, r.Evidence, 3)
	require.Equal(t, 1, r.Evidence[0].RuleVersion)
	require.Equal(t, 1, r.Counts.Warning)
	var legacy AssessmentReport
	require.NoError(t, json.Unmarshal([]byte(`{"counts":{"total":1,"warning":1},"items":[{"kind":"column","status":"warning","name":"x","reason":"old"}],"notes":[]}`), &legacy))
	require.Nil(t, legacy.TableSummary)
	require.Empty(t, slices.Collect(legacy.Checks()))
	require.Equal(t, 1, legacy.Counts.Warning)
}

func TestAssessmentCapacityUsesOnlyComparableDeclarations(t *testing.T) {
	v := func(n int64, unit string) source.ColumnInfo {
		return source.ColumnInfo{DataType: "VARCHAR", Length: n, CharUsed: unit}
	}
	num := func(p, s int64) source.ColumnInfo {
		return source.ColumnInfo{DataType: "decimal", Precision: p, Scale: s}
	}
	for _, tc := range []struct {
		name                     string
		src, dst                 source.ColumnInfo
		target, status, template string
	}{
		{"same unit", v(128, ""), v(64, ""), "postgres", "warning", "widen_text_v1"},
		{"byte units", v(128, "B"), v(64, "B"), "oracle", "warning", "widen_text_v1"},
		{"different units", v(64, "C"), v(64, "B"), "oracle", "unchecked", ""},
		{"unknown units", v(64, ""), v(30, ""), "dameng", "unchecked", ""},
		{"unbounded", v(64, ""), v(-1, ""), "postgres", "unchecked", ""},
		{"varchar bytes", v(64, ""), v(64, ""), "sqlserver", "unchecked", ""},
		{"utf16", v(64, ""), source.ColumnInfo{DataType: "nvarchar", Length: 64}, "sqlserver", "unchecked", ""},
		{"generated", v(80, ""), source.ColumnInfo{DataType: "varchar(32)", Length: 32, Generated: "generated"}, "mysql", "warning", ""},
		{"integer places", num(8, 3), num(8, 4), "xugu", "warning", "widen_numeric_v1"},
		{"fraction places", num(8, 3), num(10, 2), "postgres", "warning", "widen_numeric_v1"},
		{"larger", num(8, 3), num(10, 4), "mysql", "passed", ""},
		{"negative scale", num(8, 3), num(10, -1), "postgres", "unchecked", ""},
		{"unknown precision", num(0, 0), num(10, 2), "postgres", "unchecked", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := assessmentCapacity("mysql", tc.target, tc.src, tc.dst)
			require.Equal(t, tc.status, d.Status)
			require.Equal(t, tc.template, d.TemplateID)
			if d.Status != "passed" {
				require.NotEmpty(t, d.SourceType)
				require.NotEmpty(t, d.TargetType)
				require.NotEmpty(t, d.Suggestion)
			}
		})
	}
}

func TestAssessmentColumnChecksStoreOnlyVerifiedColumns(t *testing.T) {
	m, _ := newTestMigrator(&mockReader{}, &mockWriter{})
	m.cfg.Mode, m.cfg.Content, m.cfg.LowerCaseNames = "include", "data_only", true
	var src []source.ColumnInfo
	for _, name := range []string{"title", "body", "Missing", "after"} {
		src = append(src, source.ColumnInfo{Name: name, DataType: "varchar", Length: 128, FormattedType: "secret_expression", IsNullable: true})
	}
	dst := slices.Clone(src)
	dst[0].DataType, dst[0].Length, dst[0].IsNullable = "character varying", 64, false
	b := assessmentBuilder{}
	m.compareAssessmentColumns(&b, "Docs", src, slices.Delete(dst, 2, 3))
	r := b.finish()
	require.Equal(t, 1, r.Counts.Warning)
	require.Equal(t, 1, r.Counts.Blocked)
	require.Equal(t, "missing", r.Items[0].Target)
	require.Contains(t, r.Items[0].Suggestion, "missing")
	d := r.Items[1].Details[0]
	require.Contains(t, d.SourceType, "VARCHAR(128)")
	require.Contains(t, d.TargetType, "(64)")
	require.Equal(t, "widen_text_v1", d.TemplateID)
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret_expression")
	require.NotContains(t, string(raw), "after")
	require.NotContains(t, string(raw), "column.nullability")
	var decoded AssessmentReport
	require.NoError(t, json.Unmarshal(raw, &decoded))
	checks := slices.Collect(decoded.Checks())
	require.Len(t, checks, 5)
	for _, c := range checks {
		require.Equal(t, "column", c.Kind)
		require.Equal(t, c.Column, c.Name)
		if c.Name == "Missing" {
			require.Equal(t, "column.exists", c.RuleID)
			require.Equal(t, "blocked", c.Status)
		}
	}

	var wide []source.ColumnInfo
	for i := range 1000 {
		wide = append(wide, source.ColumnInfo{Name: fmt.Sprintf("title%d", i), DataType: "varchar", Length: 128})
	}
	b = assessmentBuilder{}
	m.compareAssessmentColumns(&b, "Docs", wide, wide)
	r = b.finish()
	require.Empty(t, r.Items)
	require.Len(t, r.Evidence, 2)
	require.Len(t, slices.Collect(r.Checks()), 2000)
}

func TestAssessmentCoverageReportsKnownSpecialValueScope(t *testing.T) {
	b := assessmentBuilder{scanSpecialValues: true, scan: assessmentScan{columns: 3, matched: 1, empty: 2, failed: 1}}
	r := b.finish()
	require.Contains(t, relatedTestCoverage(t, r, "values", "checked"), "1 列命中，2 列未命中")
	require.Contains(t, relatedTestCoverage(t, r, "values", "failed"), "1 张表")
	require.Contains(t, relatedTestCoverage(t, r, "values", "not_applicable"), "2 张表")
	_, _, r = runAssessmentStub([]source.ColumnInfo{{Name: "created", DataType: "date"}})
	relatedTestCoverage(t, r, "values", "disabled")
	relatedTestCoverage(t, r, "constraint", "skipped")
	require.Equal(t, "public", r.Scope.TargetSchema)
}

func TestAssessmentLargeReportBatchSize(t *testing.T) {
	m, r, w := newBatchAssessment(t, assessmentBatchNames(562)...)
	started := time.Now()
	report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	elapsed := time.Since(started)
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.Equal(t, 562, report.TableSummary.Total)
	require.Len(t, r.partitions, 3)
	require.Len(t, r.columns, 3)
	require.Len(t, w.tables, 3)
	require.Empty(t, r.pageReads)
	require.Empty(t, w.copied)
	t.Logf("562 tables, partition/column/target batches %d/%d/%d, %d report bytes, %s", len(r.partitions), len(r.columns), len(w.tables), len(raw), elapsed)
}
