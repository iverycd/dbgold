package datamigrate

import (
	"os"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// This optional pre-provisioned PG fixture exercises the actual planner and
// the report as one read-only operation. See docs/analysis-monitoring.md.
func TestAssessmentPGPermissionReportIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_REPORT_DSN")
	if dsn == "" {
		t.Skip("需要隔离 PostgreSQL 权限报告测试库")
	}
	ctx := t.Context()
	from, err := source.NewPostgresProductForPGFamilyContext(ctx, "postgres", "postgres", dsn, "acl_source", source.ConnPoolConfig{})
	require.NoError(t, err)
	defer from.Close()
	to, err := target.NewPostgres(dsn, "acl_check", target.ConnPoolConfig{})
	require.NoError(t, err)
	defer to.Close()
	assess := func(content, filter string, scan bool) AssessmentReport {
		cfg := Config{Mode: "include", Content: content, Filter: filter, TargetSchema: "acl_check", TargetDBType: "postgres", PageSize: 5, MaxParallel: 1}
		m := NewMigrator(from, to, &Job{LogCh: make(chan string, 1024)}, cfg)
		return m.AssessCompatibility(ctx, AssessmentOptions{ScanSpecialValues: scan}, nil)
	}
	r := assess("both", "sales*", false)
	require.Equal(t, &AssessmentTableSummary{Total: 93}, r.TableSummary, "%v", r.Items[:min(4, len(r.Items))])
	require.Equal(t, AssessmentCounts{Total: 98, Passed: 98}, r.Counts, "%v", r.Items[:min(4, len(r.Items))])
	require.Len(t, assessmentAccessRows(r), 1)
	require.Contains(t, assessmentAccessRows(r)[0].Reason, "93 张")
	r = assess("both", "sales1,sales2", true)
	require.Equal(t, 1, r.Counts.Warning)
	require.Equal(t, "values.infinite_date", r.Items[0].RuleID)
	require.Equal(t, "sales1", r.Items[0].Table)
	require.Equal(t, "event_day", r.Items[0].Column)
	require.Zero(t, r.Counts.Unchecked)
	r = assess("data_only", "allowed,denied,col_only,no_select,secured", false)
	require.Equal(t, "partial", r.TaskImpact, "%v", r.Items)
	require.Equal(t, &AssessmentTableSummary{Total: 5, Blocked: 4, Affected: 4}, r.TableSummary)
	require.Equal(t, 4, r.Counts.Blocked)
	require.Len(t, assessmentAccessRows(r), 5)
	reasons := map[string]string{"denied": "INSERT", "col_only": "INSERT", "no_select": "SELECT", "secured": "行级安全"}
	for _, f := range assessmentAccessRows(r) {
		if f.Status == "passed" {
			require.Contains(t, f.Reason, "1 张")
			continue
		}
		require.Contains(t, reasons, f.Table)
		require.Contains(t, f.Reason, reasons[f.Table])
		require.True(t, f.BlocksTable())
	}
	r = assess("data_only", "denied", false)
	require.Equal(t, "all_blocked", r.TaskImpact, "%v", r.Items)
	require.Equal(t, 1, r.Counts.Blocked)
	require.Len(t, assessmentAccessRows(r), 1)
}
