package handler

import (
	"encoding/json"
	"fmt"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/stretchr/testify/require"
)

func assessmentWriteEvidence(table, target, status string) datamigrate.AssessmentEvidence {
	return datamigrate.AssessmentEvidence{
		RuleID: "target.table.write", RuleVersion: 1, Kind: "permission", Name: "目标写入权限",
		Table: table, TargetTable: target, Target: target, Status: status,
	}
}

func TestAssessmentWriteComparisonNeedsPerTableEvidence(t *testing.T) {
	a := newAssessmentClient(t)
	a.save("base", "", "done", 3, datamigrate.AssessmentReport{
		ReportVersion: 2,
		Evidence: []datamigrate.AssessmentEvidence{
			assessmentWriteEvidence("Orders", "ORDERS", "blocked"),
			assessmentWriteEvidence("Sales", "SALES", "blocked"),
			assessmentWriteEvidence("Events", "EVENTS", "blocked"),
			assessmentWriteEvidence("Archive", "ARCHIVE", "blocked"),
			assessmentWriteEvidence("Invoices", "INVOICES", "blocked"),
			assessmentWriteEvidence("Docs", "DOCS", "passed"),
			assessmentColumnCheck("title", "warning"),
		},
	})
	newVersion := assessmentWriteEvidence("Invoices", "INVOICES", "passed")
	newVersion.RuleVersion = 2
	a.save("retry", "base", "done", 3, datamigrate.AssessmentReport{
		ReportVersion: 2,
		Items: []datamigrate.AssessmentFinding{
			{Kind: "permission", Name: "目标写入权限", Status: "passed", Reason: "已确认 3 张目标表的写入权限"},
			{Kind: "permission", Name: "目标写入权限", Status: "unchecked", Table: "Events", Target: "EVENTS"},
			{Kind: "permission", Name: "目标写入权限", Status: "blocked", Table: "Docs", Target: "DOCS", Impact: "table"},
		},
		Evidence: []datamigrate.AssessmentEvidence{
			assessmentWriteEvidence("Orders", "ORDERS", "passed"),
			assessmentWriteEvidence("Sales", "sales", "passed"),
			assessmentWriteEvidence("Events", "EVENTS", "unchecked"),
			newVersion,
			assessmentWriteEvidence("Docs", "DOCS", "blocked"),
		},
	})
	diff := a.diff("retry/comparison")
	require.Equal(t, assessmentChangeCounts{Resolved: 1, Added: 1, Unverified: 5}, diff.Counts)
	var changes []string
	for _, item := range diff.Items {
		if item.Kind == "column" {
			require.Equal(t, "unverified", item.Change)
			require.Contains(t, item.Reason, "该表受阻")
			continue
		}
		require.Equal(t, "target.table.write", item.RuleID)
		changes = append(changes, item.Table+"/"+item.Change)
	}
	require.ElementsMatch(t, []string{
		"Orders/resolved", "Sales/unverified", "Events/unverified", "Archive/unverified", "Invoices/unverified", "Docs/added",
	}, changes)
}

func TestAssessmentWriteHistoryAndExports(t *testing.T) {
	a := newAssessmentClient(t)
	report := datamigrate.AssessmentReport{
		ReportVersion: 2, TaskImpact: "partial",
		TableSummary: &datamigrate.AssessmentTableSummary{Total: 93, Affected: 2, Blocked: 1},
		Counts:       datamigrate.AssessmentCounts{Total: 96, Passed: 94, Blocked: 1, Unchecked: 1},
		Coverage:     []datamigrate.AssessmentCoverage{{Kind: "values", Status: "scope", Reason: "未逐值比对内容"}},
		Items: []datamigrate.AssessmentFinding{
			{Kind: "permission", Name: "目标写入权限", Table: "Orders92", Target: "DST92", Status: "blocked", Impact: "table", Reason: "缺少 INSERT 权限"},
			{Kind: "permission", Name: "目标写入权限", Table: "Orders93", Target: "DST93", Status: "unchecked", Impact: "object", Reason: "角色授权无法确认"},
			{Kind: "permission", Name: "目标写入权限", Status: "passed", Impact: "task", Reason: "已确认 91 张目标表的写入权限"},
		},
	}
	for i := 1; i <= 93; i++ {
		table, target := fmt.Sprintf("Orders%d", i), fmt.Sprintf("DST%d", i)
		report.Items = append(report.Items, datamigrate.AssessmentFinding{Kind: "table", Name: table, Table: table, Target: target, Status: "passed"})
		status := "passed"
		if i == 92 {
			status = "blocked"
		} else if i == 93 {
			status = "unchecked"
		}
		report.Evidence = append(report.Evidence, assessmentWriteEvidence(table, target, status))
	}
	a.save("mixed", "", "done", 3, report)
	var detail struct {
		Summary string
		Report  datamigrate.AssessmentReport
	}
	require.NoError(t, json.Unmarshal(a.do("GET", "mixed", "user", "", 200).Body.Bytes(), &detail))
	require.Contains(t, detail.Summary, "部分表受阻。共 93 张表，涉及风险或未核实 2 张，受阻 1 张")
	require.Contains(t, detail.Summary, "共 96 项，通过 94，告警 0，阻止 1，未检查 1")
	require.Len(t, detail.Report.Items, 96)
	require.Len(t, detail.Report.Evidence, 93)
	history, err := store.QueryAnalysisJobs("assessment", 3, false, store.JobListFilter{Page: 1, PageSize: 12})
	require.NoError(t, err)
	require.Len(t, history.Items, 1)
	require.Equal(t, detail.Summary, history.Items[0].Summary)
	require.Empty(t, history.Items[0].ReportJSON)
	full := assessmentXLSX(t, a.do("GET", "mixed/export", "user", "", 200))
	all, err := full.GetRows("全部检查")
	require.NoError(t, err)
	require.Len(t, all, 97)
	risks, err := full.GetRows("风险清单")
	require.NoError(t, err)
	require.Len(t, risks, 3)

	filtered := assessmentXLSX(t, a.do("POST", "mixed/export", "user", `{"mode":"filtered","kind":"permission"}`, 200))
	rows, err := filtered.GetRows("整改清单")
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, risks[1:], rows[1:3])
	require.Equal(t, []string{"Orders92", "", "DST92", "阻止"}, rows[1][3:7])
	require.Equal(t, "整表", rows[1][9])
	require.Equal(t, []string{"Orders93", "", "DST93", "未检查"}, rows[2][3:7])
	require.Equal(t, "已确认 91 张目标表的写入权限", rows[3][7])
	overview, err := filtered.GetRows("评估概览")
	require.NoError(t, err)
	require.Contains(t, overview, []string{"检查范围 · 特殊值", "范围说明 · 未逐值比对内容"})
	require.Contains(t, overview, []string{"匹配数", "3 项（概览统计仍为完整报告）"})
	require.Contains(t, overview, []string{"逻辑表统计", "共 93 张，涉及风险 2 张，其中明确受阻 1 张。风险包含告警和未检查项。"})
	one := assessmentXLSX(t, a.do("POST", "mixed/export", "user", `{"mode":"filtered","kind":"permission","status":"unchecked","keyword":" dst93 "}`, 200))
	matches, err := one.GetRows("整改清单")
	require.NoError(t, err)
	require.Equal(t, [][]string{rows[0], rows[2]}, matches)
	a.do("POST", "mixed/export", "user", `{"mode":"filtered","kind":"values"}`, 409)

	// Archived reports keep the old unchecked item even after new reports
	// switched to coverage-only notes.
	a.save("historical", "", "done", 3, datamigrate.AssessmentReport{
		Counts: datamigrate.AssessmentCounts{Total: 1, Unchecked: 1},
		Items:  []datamigrate.AssessmentFinding{{Kind: "values", Name: "特殊值与实际数据长度", Status: "unchecked"}},
	})
	old := assessmentXLSX(t, a.do("POST", "historical/export", "user", `{"mode":"filtered","kind":"values"}`, 200))
	legacy, err := old.GetRows("整改清单")
	require.NoError(t, err)
	require.Len(t, legacy, 2)
	require.Equal(t, "特殊值与实际数据长度", legacy[1][2])
	require.Equal(t, "未检查", legacy[1][6])
}
