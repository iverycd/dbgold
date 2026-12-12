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
	require.Equal(t, []string{"ddl/Inside", "pk/Inside"}, r.calls)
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
		if i.Kind == "column" {
			require.Contains(t, i.Reason, "→")
		}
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
