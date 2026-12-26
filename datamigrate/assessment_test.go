package datamigrate

import (
	"context"
	"errors"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// Embedded nil interfaces make any write or out-of-scope catalog read fail.
type assessmentReaderStub struct {
	source.Reader
	calls   []string
	columns []source.ColumnInfo
}

func (r *assessmentReaderStub) DBType() string { return "mysql" }
func (r *assessmentReaderStub) ListTables(context.Context) ([]string, error) {
	return []string{"Outside", "Inside"}, nil
}
func (r *assessmentReaderStub) GetTableDDLInfo(_ context.Context, name string) (*source.TableDDLInfo, error) {
	r.calls = append(r.calls, "ddl/"+name)
	return &source.TableDDLInfo{TableName: name, Columns: r.columns}, nil
}
func (r *assessmentReaderStub) GetPrimaryKey(_ context.Context, name string) ([]string, error) {
	r.calls = append(r.calls, "pk/"+name)
	return []string{"id"}, nil
}

type assessmentWriterStub struct {
	target.Writer
	inspected bool
}

func (w *assessmentWriterStub) DBType() string                                     { return "postgres" }
func (w *assessmentWriterStub) Dialect() dialect.Dialect                           { return dialect.NewPostgres("postgres") }
func (w *assessmentWriterStub) SchemaExists(context.Context, string) (bool, error) { return true, nil }
func (w *assessmentWriterStub) PrepareMySQLPGSpatial(context.Context) (*target.PGSpatialCapabilities, error) {
	panic("assessment attempted to install an extension")
}
func (w *assessmentWriterStub) InspectMySQLPGSpatial(context.Context) (*target.PGSpatialCapabilities, error) {
	w.inspected = true
	return nil, errors.New("missing spatial extension")
}
func (w *assessmentWriterStub) CheckMySQLPGSpatialTable(context.Context, string, *source.TableDDLInfo, *target.PGSpatialCapabilities) error {
	panic("already blocked")
}

func runAssessmentStub(cols []source.ColumnInfo) (*assessmentReaderStub, *assessmentWriterStub, AssessmentReport) {
	r := &assessmentReaderStub{columns: cols}
	w := &assessmentWriterStub{}
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 64)}, Config{TargetDBType: "postgres", TargetSchema: "public", Mode: "include", Filter: "Inside", LowerCaseNames: true, Content: "both"})
	return r, w, m.AssessCompatibility(context.Background(), AssessmentOptions{}, nil)
}

func TestAssessmentOrdinaryScopeAndMapping(t *testing.T) {
	r, w, p := runAssessmentStub([]source.ColumnInfo{{Name: "id", DataType: "int"}})
	require.Equal(t, []string{"ddl/Inside"}, r.calls)
	require.False(t, w.inspected)
	require.Zero(t, p.Counts.Blocked)
	require.Positive(t, p.Counts.Unchecked)
	require.Contains(t, p.Notes[1], "跳过目标已有约束")
	found := false
	for _, i := range p.Items {
		if i.Kind == "table" {
			require.Equal(t, "inside", i.Target)
			found = true
		}
		require.NotEqual(t, "column", i.Kind)
	}
	require.True(t, found)
}
func TestAssessmentBlocksNameCollisionsAndNeverInstallsExtensions(t *testing.T) {
	r, _, p := runAssessmentStub([]source.ColumnInfo{{Name: "c", DataType: "int"}, {Name: "C", DataType: "int"}})
	require.Equal(t, []string{"ddl/Inside"}, r.calls)
	require.Equal(t, 1, p.Counts.Blocked)
	require.Contains(t, p.Items[0].Reason, "同名")
	r, w, p := runAssessmentStub([]source.ColumnInfo{{Name: "geo", DataType: "POINT"}})
	require.True(t, w.inspected)
	require.Equal(t, []string{"ddl/Inside"}, r.calls)
	require.Equal(t, 1, p.Counts.Blocked)
	require.Contains(t, p.Items[0].Reason, "missing spatial extension")
}
func TestAssessmentMergesDiagnosticsOnce(t *testing.T) {
	b := assessmentBuilder{}
	b.add("table", "Orders", "passed", "plan", "")
	f := AssessmentFinding{Kind: "table", Table: "Orders", Name: "Orders", Column: "Id", Status: "blocked", Reason: "缺少目标列"}
	b.put(f)
	b.put(f)
	require.True(t, b.blocked("Orders"))
	require.Equal(t, AssessmentCounts{Total: 1, Blocked: 1}, b.finish().Counts)
	require.Equal(t, "Id", b.Items[0].Column)
	require.Equal(t, "缺少目标列", b.Items[0].Reason)
}
func TestAssessmentDetectsCapacityRisks(t *testing.T) {
	require.True(t, narrowerAssessmentType(source.ColumnInfo{DataType: "VARCHAR", Length: 255}, source.ColumnInfo{DataType: "char", Length: 20}))
	require.True(t, narrowerAssessmentType(source.ColumnInfo{DataType: "decimal", Precision: 8, Scale: 3}, source.ColumnInfo{DataType: "NUMBER", Precision: 10, Scale: 2}))
	require.False(t, narrowerAssessmentType(source.ColumnInfo{DataType: "decimal", Precision: 8, Scale: 3}, source.ColumnInfo{DataType: "NUMBER", Precision: 10, Scale: 4}))
}
func TestAssessmentMongoReportsUnverifiedDataAndBlockers(t *testing.T) {
	p := AssessMongo(&MongoPreflight{Database: "dest", Tables: []*MongoTableResult{
		{Table: "ok", Collection: "ok", Status: "ready", Baseline: 10},
		{Table: "oops", Collection: "oops", Status: "blocked", Error: "集合不可用"},
	}})
	require.Equal(t, AssessmentCounts{Total: 6, Passed: 2, Blocked: 1, Warning: 1, Unchecked: 2}, p.Counts)
	require.Equal(t, "oops", p.Items[0].Table)
}

func TestAssessmentAppendOnlyReportsColumnRisks(t *testing.T) {
	for _, mode := range []string{"all", "include", "exclude"} {
		t.Run(mode, func(t *testing.T) {
			m, _ := newTestMigrator(&mockReader{}, &mockWriter{})
			m.cfg.Mode, m.cfg.Content = mode, "data_only"
			columns := []source.ColumnInfo{
				{Name: "id", DataType: "int"},
				{Name: "title", DataType: "varchar", Length: 128, IsNullable: true},
			}
			dst := []source.ColumnInfo{columns[0], {Name: "title", DataType: "varchar", Length: 64}}
			b := assessmentBuilder{}
			m.compareAssessmentColumns(&b, "Docs", columns, dst)
			report := b.finish()
			require.Equal(t, "column", report.Items[0].Kind)
			require.Equal(t, "title", report.Items[0].Column)
			require.Zero(t, report.Counts.Passed)
			if mode == "include" {
				require.Equal(t, 1, report.Counts.Warning)
			} else {
				require.Equal(t, 2, report.Counts.Warning)
				require.Equal(t, "constraint", report.Items[1].Kind)
			}
			b = assessmentBuilder{}
			m.compareAssessmentColumns(&b, "Docs", columns, dst[1:])
			require.True(t, b.blocked("Docs"))
			require.Len(t, b.Items, 1, "stop after the first missing column")
			require.Equal(t, "id", b.Items[0].Column)
		})
	}
}

type assessmentTriggerWriter struct {
	*assessmentBatchWriter
	checked []string
}

func (w *assessmentTriggerWriter) CheckMySQLDamengLoadTriggers(_ context.Context, name string) error {
	w.checked = append(w.checked, name)
	return errors.New("target trigger enabled")
}

func TestAssessmentAppendChecksTriggersOnlyForEligibleTargets(t *testing.T) {
	m, r, w := newBatchAssessment(t, "Outside", "Orders", "Missing", "Bad")
	triggers := &assessmentTriggerWriter{assessmentBatchWriter: w}
	m.writer = triggers
	m.cfg.Mode, m.cfg.Filter, m.cfg.Content = "include", "Orders,Missing,Bad", "data_only"
	w.existing = map[string]bool{"ORDERS": true, "BAD": true, "OUTSIDE": true}
	r.metadataErrors["Bad"] = errors.New("unreadable metadata")
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{ScanSpecialValues: true}, nil)
	require.Equal(t, []string{"ORDERS"}, triggers.checked)
	require.Equal(t, 3, p.Counts.Blocked)
	for _, f := range p.Items {
		if f.Table == "Orders" {
			require.Contains(t, f.Reason, "target trigger enabled")
		}
		require.False(t, f.Table != "" && (f.Kind == "capacity" || f.Kind == "values"))
	}
}

type assessmentCountingReader struct {
	*partitionFlowReader
	read []string
}

func (r *assessmentCountingReader) GetTableDDLInfo(ctx context.Context, name string) (*source.TableDDLInfo, error) {
	r.read = append(r.read, name)
	return r.partitionFlowReader.GetTableDDLInfo(ctx, name)
}

func TestAssessmentPartitionReusesDefinitionsOnlyWithinOneRun(t *testing.T) {
	m, r, _ := newPartitionFlow(t, "Root", "Low", "High", "Plain")
	r.specs["Root"] = partitionFlowSpec()
	r.roots["Low"], r.roots["High"] = "Root", "Root"
	reader := &assessmentCountingReader{partitionFlowReader: r}
	m.reader = reader
	for i := 0; i < 2; i++ {
		reader.read = nil
		p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
		require.Zero(t, p.Counts.Blocked, "%+v", p.Items)
		require.Equal(t, 2, p.TableSummary.Total)
		require.Equal(t, []string{"Root", "Plain"}, reader.read)
		require.NotNil(t, m.partitionState.tables["Root"].Plan)
		require.Nil(t, m.sourceDDLCache.tables)
		require.Nil(t, m.assessment)
	}
}

func TestAssessmentPartitionBaselineEvidence(t *testing.T) {
	m, r, w := newPartitionFlow(t, "Root")
	r.specs["Root"] = partitionFlowSpec()
	m.cfg.Content = "data_only"
	for _, rows := range []int64{0, 9} {
		w.counts["Root"] = map[string]int64{"Dst.Low": rows, "Dst.High": 2 * rows}
		p := m.PreflightPartitions(t.Context())
		require.True(t, p.Ready, "%+v", p.Issues)
		b := assessmentBuilder{appendOnly: true, targets: make(map[string]assessmentTarget)}
		b.partitions(p)
		b.add("table", "Root", "passed", "ok", "")
		m.assessExisting(t.Context(), &b, "Root", nil)
		result := b.finish()
		require.Zero(t, result.Counts.Unchecked)
		if rows == 0 {
			require.Len(t, result.Items, 1)
			require.Contains(t, result.Items[0].Reason, "目标表为空")
		} else {
			require.Equal(t, 1, result.Counts.Warning)
			require.Equal(t, "Root", result.Items[0].Table)
			require.Contains(t, result.Items[0].Reason, "27 行")
		}
	}
}

func TestAssessmentLeavesManualPreviewUnchanged(t *testing.T) {
	m, r, w := newBatchAssessment(t, "One", "Two")
	m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Len(t, r.partitions, 1)
	require.True(t, m.PreflightPartitions(t.Context()).Ready)
	require.Equal(t, map[string]int{"One": 1, "Two": 1}, r.metadataCalls)
	require.Len(t, r.partitions, 1)
	require.Len(t, r.columns, 1)
	require.Len(t, w.tables, 1)

	m, pg, _ := pgCommentFixture(t, "dameng")
	m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Empty(t, pg.queries)
	require.True(t, m.PreflightPartitions(t.Context()).Ready)
	require.Equal(t, [][]string{{"Root", "Ordinary"}}, pg.queries)
}

func TestAssessmentRelatedObjectsRetainOnlyRisks(t *testing.T) {
	m, r, _ := newBatchAssessment(t, "Orders")
	r.indexes = []source.IndexInfo{
		{TableName: "Orders", IndexName: "idx", Columns: []string{"Id"}},
		{TableName: "Orders", IndexName: "bad", Unsupported: "expression unsupported"},
	}
	r.fks = []source.FKInfo{{TableName: "Orders", ConstraintName: "fk", Unsupported: "unsupported reference"}}
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, 2, p.Counts.Blocked)
	require.Equal(t, &AssessmentTableSummary{Total: 1, Affected: 1}, p.TableSummary)
	require.Equal(t, "clear", p.TaskImpact)
	require.Equal(t, "bad", p.Items[0].Name)
	require.Equal(t, "fk", p.Items[1].Name)
	for _, item := range p.Items {
		require.NotEqual(t, "idx", item.Name)
	}
}

type assessmentCrossReader struct {
	*oracleFixtureReader
	read []string
}

func (r *assessmentCrossReader) GetTableDDLInfo(ctx context.Context, name string) (*source.TableDDLInfo, error) {
	r.read = append(r.read, name)
	return r.oracleFixtureReader.GetTableDDLInfo(ctx, name)
}

func TestAssessmentCrossPlanDoesNotRereadColumnsForDisplay(t *testing.T) {
	r := &assessmentCrossReader{oracleFixtureReader: crossFixture("sqlserver")}
	w := &oracleRecordingWriter{dia: dialect.NewOracle()}
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 64)}, Config{
		TargetDBType: "oracle", TargetSchema: "APP", Mode: "include", Filter: "A", Content: "schema_only",
	})
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Zero(t, p.Counts.Blocked, "%+v", p.Items)
	require.Equal(t, []string{"A"}, r.read)
	require.Empty(t, w.ddlAttempts)
	for _, item := range p.Items {
		require.NotEqual(t, "column", item.Kind)
	}
}

func TestAssessmentPGMySQLStopsAfterIndexBlocksTable(t *testing.T) {
	m, r, mock := newPGPartitionScope(t)
	m.cfg.TargetSchema = "target"
	m.writer.(*pgPlanWriter).Writer = &mockWriter{}
	r.all = append(r.all, "BadIndex")
	r.snapshot.Tables = append(r.snapshot.Tables, source.PGTable{
		Info:    source.TableDDLInfo{TableName: "BadIndex", Columns: []source.ColumnInfo{{Name: "Id", DataType: "int4"}}},
		Indexes: []source.IndexInfo{{TableName: "BadIndex", IndexName: "ix", Unsupported: "unsupported index expression"}},
	})
	expectPGPartitionScopeTarget(mock, true)
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	statuses := map[string]string{}
	for _, item := range p.Items {
		if item.Kind == "table" {
			statuses[item.Name] = item.Status
		}
		if item.Table == "BadIndex" {
			require.Equal(t, "blocked", item.Status)
			require.Contains(t, item.Reason, "unsupported index expression")
		}
	}
	require.Equal(t, "partial", p.TaskImpact)
	// One blocked partition root plus one blocked owner of the bad index.
	require.Equal(t, 3, p.TableSummary.Total)
	require.Equal(t, 2, p.TableSummary.Blocked)
	require.Equal(t, "blocked", statuses["Blocked"])
	require.Equal(t, "blocked", statuses["BadIndex"])
	require.Equal(t, "passed", statuses["Good"])
}
