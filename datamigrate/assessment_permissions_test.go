package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type assessmentAccessWriter struct {
	*assessmentBatchWriter
	creates      int
	createStatus string
	writes       []target.AssessmentWrite
	status       map[string]string
	cancel       context.CancelFunc
}

func (w *assessmentAccessWriter) CheckMySQLDamengLoadTriggers(context.Context, string) error {
	return nil
}

func (w *assessmentAccessWriter) CanCreate(context.Context) target.PermissionResult {
	w.creates++
	return target.PermissionResult{Status: w.createStatus, Reason: "schema access"}
}
func (w *assessmentAccessWriter) CanWrite(_ context.Context, op target.AssessmentWrite) target.PermissionResult {
	w.writes = append(w.writes, op)
	if w.cancel != nil {
		w.cancel()
	}
	status := w.status[op.Table]
	if status == "" {
		status = "passed"
	}
	return target.PermissionResult{Status: status, Reason: "insert access"}
}

func assessmentAccessRows(r AssessmentReport) (out []AssessmentFinding) {
	for _, f := range r.Items {
		if f.Kind == "permission" && f.Name == "目标写入权限" {
			out = append(out, f)
		}
	}
	return out
}

func TestAssessmentWriteSummaryAndEvidence(t *testing.T) {
	names := assessmentBatchNames(93)
	for _, tc := range []struct {
		label, impact   string
		denied, unknown int
	}{
		{"all allowed", "clear", 0, 0}, {"91+1+1", "partial", 1, 1}, {"all denied", "all_blocked", 93, 0}, {"all unknown", "clear", 0, 93},
	} {
		t.Run(tc.label, func(t *testing.T) {
			m, _, base := newBatchAssessment(t, names...)
			w := &assessmentAccessWriter{assessmentBatchWriter: base, createStatus: "passed", status: map[string]string{}}
			m.writer = w
			for i, name := range names[:tc.denied+tc.unknown] {
				status := "unchecked"
				if i < tc.denied {
					status = "blocked"
				}
				w.status[strings.ToUpper(name)] = status
			}
			r := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
			require.Equal(t, 1, w.creates)
			require.Len(t, w.writes, 93)
			require.True(t, w.writes[0].NewTable)
			require.Equal(t, "ORDERS000", w.writes[0].Table)
			require.Len(t, w.writes[0].Columns, 1)
			require.Equal(t, tc.impact, r.TaskImpact)
			require.Equal(t, &AssessmentTableSummary{Total: 93, Affected: tc.denied + tc.unknown, Blocked: tc.denied}, r.TableSummary)
			require.Equal(t, tc.denied, r.Counts.Blocked)
			checks := map[string]AssessmentEvidence{}
			for e := range r.Checks() {
				if e.RuleID == assessmentWriteRule {
					require.Equal(t, 1, e.RuleVersion)
					require.Equal(t, strings.ToUpper(e.Table), e.Target)
					require.Equal(t, e.Target, e.TargetTable)
					require.NotEmpty(t, e.Table)
					checks[e.Table] = e
				}
			}
			require.Len(t, checks, 93)
			passed := 93 - tc.denied - tc.unknown
			rows := assessmentAccessRows(r)
			require.Len(t, rows, min(93, tc.denied+tc.unknown+1))
			for _, f := range rows {
				if f.Status == "passed" {
					require.Empty(t, f.Table)
					require.Contains(t, f.Reason, fmt.Sprintf("%d 张", passed))
					continue
				}
				require.Equal(t, w.status[f.Target], f.Status)
				require.Equal(t, f.Status, checks[f.Table].Status)
				require.Equal(t, f.Status == "blocked", f.BlocksTable())
			}
			require.False(t, slices.ContainsFunc(r.Items, func(f AssessmentFinding) bool { return f.Kind == "values" }))
			require.Contains(t, relatedTestCoverage(t, r, "values", "scope"), "实际数据长度")
			require.Empty(t, w.created)
			require.Empty(t, w.copied)
		})
	}
}

func TestAssessmentPermissionContentAndScope(t *testing.T) {
	for _, content := range []string{"schema_only", "data_only", "both"} {
		t.Run(content, func(t *testing.T) {
			m, r, base := newBatchAssessment(t, "Outside", "Orders", "Bad", "Missing")
			m.cfg.Content, m.cfg.Mode, m.cfg.Filter = content, "include", "Orders,Bad,Missing"
			r.metadataErrors["Bad"] = errors.New("blocked before write")
			base.existing = map[string]bool{"ORDERS": true, "BAD": true, "OUTSIDE": true}
			w := &assessmentAccessWriter{assessmentBatchWriter: base, createStatus: "passed", status: map[string]string{"ORDERS": "blocked"}}
			m.writer = w
			report := m.AssessCompatibility(t.Context(), AssessmentOptions{ScanSpecialValues: true}, nil)
			require.Equal(t, content != "data_only", w.creates == 1)
			if content == "schema_only" {
				require.Empty(t, w.writes)
				require.Empty(t, assessmentAccessRows(report))
				relatedTestCoverage(t, report, "values", "not_applicable")
				return
			}
			require.NotEmpty(t, w.writes)
			require.Equal(t, "ORDERS", w.writes[0].Table)
			require.Equal(t, content == "both", w.writes[0].NewTable)
			if content == "data_only" {
				require.Len(t, w.writes, 1)
			} else {
				require.Len(t, w.writes, 2)
			}
			for _, f := range report.Items {
				if f.Kind == "values" {
					require.Equal(t, "Missing", f.Table)
					require.Equal(t, "unchecked", f.Status)
					require.Contains(t, f.Reason, "无法完成特殊值扫描")
				}
			}
			if content == "both" {
				relatedTestCoverage(t, report, "values", "failed")
			}
		})
	}
}

func TestAssessmentPermissionGlobalStopAndCancellation(t *testing.T) {
	m, r, base := newBatchAssessment(t, "Orders")
	w := &assessmentAccessWriter{assessmentBatchWriter: base, createStatus: "blocked"}
	m.writer = w
	report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, "blocked", report.TaskImpact)
	require.Equal(t, 1, report.Counts.Blocked)
	require.Empty(t, w.writes)
	require.Empty(t, r.columns)
	require.Empty(t, assessmentAccessRows(report))
	w.createStatus = "unchecked"
	m.cfg.Mode, m.cfg.Filter = "include", "absent*"
	report = m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, "no_match", report.TaskImpact)
	require.Empty(t, w.writes)
	require.Empty(t, assessmentAccessRows(report))

	b := assessmentBuilder{permissions: w}
	op := target.AssessmentWrite{Table: "ORDERS"}
	ctx, cancel := context.WithCancel(t.Context())
	w.cancel = cancel
	b.checkWrite(ctx, "Orders", op)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, b.Evidence)
	w.cancel = nil
	b.checkWrite(t.Context(), "Orders", op)
	b.checkWrite(t.Context(), "Orders", op)
	require.Len(t, w.writes, 2)
	require.Len(t, b.Evidence, 1)
	require.Equal(t, 1, b.writesPassed)
}

func TestAssessmentPGAppendPermissionFailures(t *testing.T) {
	m, _, _ := newBatchAssessment(t)
	p := &PGFamilyPreflight{blocked: map[ObjectRef]error{}}
	p.block(tableRef("Orders"), &target.PGAppendPermissionError{Table: "ORDERS", Reason: "需要 SELECT"})
	p.stop(errPGFamilyAllBlocked)
	b := &assessmentBuilder{appendOnly: true}
	m.assessPGPlan(b, p)
	r := b.finish()
	require.Equal(t, "all_blocked", r.TaskImpact)
	require.Equal(t, 1, r.Counts.Blocked)
	rows := assessmentAccessRows(r)
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Reason, "SELECT")
	require.Equal(t, "Orders", rows[0].Table)
	require.True(t, rows[0].BlocksTable())
}

type namedCreateWriter struct{ *assessmentAccessWriter }

func (*namedCreateWriter) TableScopedCreate() bool { return true }
func (*namedCreateWriter) CanCreateTable(table string) target.PermissionResult {
	if table == "ORDERS" {
		return target.PermissionResult{Status: "passed"}
	}
	return target.PermissionResult{Status: "blocked", Reason: "no table CREATE"}
}

func TestAssessmentTableScopedCreate(t *testing.T) {
	for _, content := range []string{"schema_only", "both"} {
		m, _, base := newBatchAssessment(t, "Orders", "Payments")
		m.cfg.Content = content
		w := &namedCreateWriter{&assessmentAccessWriter{assessmentBatchWriter: base, createStatus: "unchecked"}}
		m.writer = w
		r := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
		require.Equal(t, "partial", r.TaskImpact)
		require.Equal(t, &AssessmentTableSummary{Total: 2, Blocked: 1, Affected: 1}, r.TableSummary)
		require.Equal(t, 1, r.Counts.Blocked)
		require.Equal(t, "target.table.create", r.Items[0].RuleID)
		require.Equal(t, "PAYMENTS", r.Items[0].Target)
		require.True(t, slices.ContainsFunc(r.Items, func(f AssessmentFinding) bool {
			return f.Kind == "permission" && f.Name == "目标建表权限" && f.Status == "passed" && strings.Contains(f.Reason, "1 张")
		}))
		if content == "both" {
			require.Len(t, w.writes, 1)
			require.Equal(t, "ORDERS", w.writes[0].Table)
		} else {
			require.Empty(t, w.writes)
		}
	}
}

func TestAssessmentNativeWritableColumns(t *testing.T) {
	m, _ := newTestMigrator(&source.MySQLReader{}, &target.MySQLWriter{})
	m.cfg.Content, m.cfg.LowerCaseNames = "data_only", true
	m.mysqlNative = &nativeMySQLRun{tables: map[string]*nativeMySQLTable{
		"Orders": {Target: "orders", Columns: []source.ColumnInfo{{Name: "Id"}, {Name: "Stored", Extra: "STORED GENERATED"}, {Name: "Stamp", Extra: "DEFAULT_GENERATED"}, {Name: "Hidden", Extra: "INVISIBLE"}, {Name: "Virtual", Generated: "expr"}}},
	}}
	w := &assessmentAccessWriter{}
	b := assessmentBuilder{permissions: w, appendOnly: true}
	m.assessTablePermissions(t.Context(), &b, "Orders", "orders", nil)
	require.Equal(t, []target.AssessmentWrite{{Table: "orders", Columns: []string{"id", "stamp", "hidden"}}}, w.writes)
}
