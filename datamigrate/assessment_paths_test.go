package datamigrate

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

func requireAssessmentPathTable(t *testing.T, p AssessmentReport, sourceName, targetName, status string) {
	t.Helper()
	var found []AssessmentFinding
	for _, item := range p.Items {
		if item.Kind == "table" && item.Name == sourceName {
			found = append(found, item)
		}
	}
	require.Len(t, found, 1, "%+v", p.Items)
	require.Equal(t, sourceName, found[0].Table)
	require.Equal(t, status, found[0].Status)
	if targetName != "" {
		require.Equal(t, targetName, found[0].Target)
	}
}

func TestAssessmentPathsMySQLNative(t *testing.T) {
	// An initialized plan is all this path needs. Both concrete drivers have
	// nil connections, so additional reads for presentation would panic.
	m, _ := newTestMigrator(&source.MySQLReader{}, &target.MySQLWriter{})
	require.True(t, m.isNativeMySQL())
	m.cfg.Content, m.cfg.LowerCaseNames = "schema_only", true
	p := &PartitionPreflight{CanStart: true, Tables: []*PartitionTableResult{
		{SourceTable: "Orders", TargetTable: "orders", Status: "ready"},
		{SourceTable: "Broken", TargetTable: "broken", Status: "blocked", Error: "unsupported engine"},
	}}
	m.mysqlNative = &nativeMySQLRun{tables: map[string]*nativeMySQLTable{
		"Orders": {PartitionTableResult: p.Tables[0], Target: "orders", oldDDL: "private_target_ddl"},
	}}
	b := &assessmentBuilder{targets: map[string]assessmentTarget{}}
	b.partitions(p)
	m.assessOrdinaryTables(t.Context(), b, p, func(string, int, int) {})
	report := b.finish()
	require.Equal(t, "partial", report.TaskImpact)
	require.Equal(t, 2, report.TableSummary.Total)
	require.Equal(t, 1, report.TableSummary.Blocked)
	requireAssessmentPathTable(t, report, "Orders", "orders", "passed")
	requireAssessmentPathTable(t, report, "Broken", "broken", "blocked")
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "private_target_ddl")
}

func TestAssessmentPathsPGFamily(t *testing.T) {
	// Exercise the actual PG plan builder before adapting its issues. An
	// index diagnostic is not in itself proof that its table was blocked.
	p := &PGFamilyPreflight{
		targets: map[ObjectRef]string{}, dependencies: map[ObjectRef][]ObjectRef{},
		sourceDDL: map[ObjectRef]string{}, blocked: map[ObjectRef]error{},
		Source: source.PGProfile{Product: "postgres"}, Target: source.PGProfile{Product: "gaussdb"},
	}
	for _, name := range []string{"Orders", "orders"} {
		p.add(tableRef(name), name, "create_table", "", []dialect.Statement{{SQL: "private_table_definition"}})
	}
	idx := ObjectRef{Kind: "index", Name: "Limit", Table: "Orders"}
	p.add(idx, "Limit", "index", "private_index_definition", nil)
	p.block(idx, errors.New("unsupported operator class"))
	p.PartitionPreflight = &PartitionPreflight{Issues: p.Issues, Tables: []*PartitionTableResult{{SourceTable: "Orders", Status: "ready"}}}
	b := &assessmentBuilder{}
	b.plan(p.Issues, p.Objects, p.PartitionPreflight)
	report := b.finish()
	require.Equal(t, "clear", report.TaskImpact)
	require.Equal(t, &AssessmentTableSummary{Total: 2, Affected: 1}, report.TableSummary)
	require.Equal(t, 1, report.Counts.Blocked)
	requireAssessmentPathTable(t, report, "Orders", "Orders", "passed")
	requireAssessmentPathTable(t, report, "orders", "orders", "passed")
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "private_")
}

func TestAssessmentPathsPGOracle(t *testing.T) {
	r, w, m := pgOracleFixture("Bad", "Good")
	m.cfg.Content = "schema_only"
	r.snapshot.Tables[0].Info.Columns[0].DataType = "_int4"
	report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, "partial", report.TaskImpact, "%+v", report.Items)
	require.Equal(t, 2, report.TableSummary.Total)
	require.Equal(t, 1, report.TableSummary.Blocked)
	requireAssessmentPathTable(t, report, "Bad", "", "blocked")
	requireAssessmentPathTable(t, report, "Good", "GOOD", "passed")
	require.Equal(t, [][]string{{"Bad", "Good"}}, r.requested)
	require.Empty(t, r.reads)
	require.Empty(t, w.statements)
	require.Empty(t, w.copied)
}

type assessmentNativeWriter struct{ *nativeTestWriter }

func (*assessmentNativeWriter) SchemaExists(context.Context, string) (bool, error) { return true, nil }

func TestAssessmentPathsDamengNative(t *testing.T) {
	m, r, w := nativeTestMigrator(Config{Mode: "all", Content: "both"})
	m.writer = &assessmentNativeWriter{w}
	addNativeHealthyTable(r, "Healthy", "healthy")
	r.snapshot.Objects = append(r.snapshot.Objects, damengnative.Object{
		ID: "inline", Kind: "index", Name: "Inline", Table: "Mixed", Managed: true,
		ParentID: "source-table", Dependencies: []string{"source-table"},
	})
	r.snapshot.Issues = []damengnative.Issue{{
		ObjectID: "inline", Kind: "index", Name: "Inline", Severity: "error", Reason: "inline name conflict",
	}}
	report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, "partial", report.TaskImpact, "%+v", report.Items)
	require.Equal(t, 2, report.TableSummary.Total)
	require.Equal(t, 1, report.TableSummary.Blocked)
	requireAssessmentPathTable(t, report, "Mixed", "", "blocked")
	requireAssessmentPathTable(t, report, "Healthy", "Healthy", "passed")
	require.Zero(t, r.scans)
	require.Empty(t, w.statements)
	require.Empty(t, w.copied)
}
