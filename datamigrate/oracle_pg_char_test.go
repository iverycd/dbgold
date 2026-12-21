package datamigrate

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestValidateCharLengthOptions(t *testing.T) {
	for _, n := range []float64{1, 1.1, 1.5, 2.3, 4, 9.9, 10} {
		require.NoError(t, ValidateCharLengthOptions(n, true, false, false))
	}
	for _, n := range []float64{0, 0.9, 1.25, 10.1, math.Inf(1), math.NaN()} {
		require.Error(t, ValidateCharLengthOptions(n, false, false, false))
	}
	require.NoError(t, ValidateCharLengthOptions(1, false, true, true))
	require.Error(t, ValidateCharLengthOptions(4, false, true, false))
	require.Error(t, ValidateCharLengthOptions(2, false, false, true))
	require.Error(t, ValidateCharLengthOptions(1, true, false, true))
}

type charScaleReader struct{ *partitionFlowReader }

func (*charScaleReader) DBType() string { return "oracle" }

type charScaleWriter struct {
	*partitionFlowWriter
	checks []string
	reject map[string]error
}

func (w *charScaleWriter) CheckPGCharType(_ context.Context, decl string) error {
	w.checks = append(w.checks, decl)
	return w.reject[decl]
}

func charScaleFixture(t *testing.T, names ...string) (*Migrator, *charScaleReader, *charScaleWriter) {
	t.Helper()
	m, src, dst := newPartitionFlow(t, names...)
	r := &charScaleReader{src}
	w := &charScaleWriter{partitionFlowWriter: dst, reject: make(map[string]error)}
	m.reader, m.writer = r, w
	m.cfg.Content = "schema_only"
	m.cfg.CharLengthMultiplier = 1.5
	for _, name := range names {
		r.ddl[name].Columns = append(r.ddl[name].Columns,
			source.ColumnInfo{Name: "Name", DataType: "VARCHAR2", Length: 5},
			source.ColumnInfo{Name: "Flag", DataType: "CHAR", Length: 2},
			source.ColumnInfo{Name: "Notes", DataType: "CLOB"})
	}
	return m, r, w
}

func TestOraclePGCharPreflightScopedBeforeDrop(t *testing.T) {
	m, r, w := charScaleFixture(t, "A", "B", "C", "D", "Ignored")
	m.cfg.Mode, m.cfg.Filter, m.cfg.ScaleFixedChar = "include", "A,B,C,D", true
	m.cfg.CaptureRepair = true
	r.ddl["A"].Columns[1].Length = 100
	r.ddl["B"].Columns[1].Length = 100
	r.ddl["Ignored"].Columns[1].Length = 111
	w.reject["varchar(150)"] = errors.New("target length rejected")
	check := m.PreflightPartitions(t.Context())
	require.True(t, check.CanStart)
	require.False(t, check.Ready)
	require.Len(t, check.Tables, 4)
	require.Len(t, check.Issues, 2)
	require.Equal(t, []string{"varchar(150)", "varchar(8)", "char(3)"}, w.checks)
	require.Empty(t, w.created)
	require.Zero(t, r.metadataCalls["Ignored"])

	w.checks = nil
	report := m.Run(t.Context())
	require.Equal(t, 2, report.Tables.Success, "%+v", report.Tables)
	require.Equal(t, 2, report.Tables.Failed)
	require.Equal(t, []string{"varchar(150)", "varchar(8)", "char(3)"}, w.checks)
	require.Len(t, w.created, 2)
	for _, ddl := range w.created {
		require.Contains(t, ddl, "varchar(8)")
		require.Contains(t, ddl, "char(3)")
		require.Contains(t, ddl, "text")
		require.NotContains(t, ddl, "CASCADE")
		require.NotContains(t, ddl, `"A"`)
		require.NotContains(t, ddl, `"B"`)
	}
	for _, result := range report.Tables.Items {
		require.Equal(t, "preflight", result.Stage)
		for _, message := range []string{result.Name, "Name", "100", "1.5", "varchar(150)", "target length rejected"} {
			require.Contains(t, result.Error, message)
		}
	}
	require.EqualValues(t, 5, r.ddl["C"].Columns[1].Length)
}

func TestOraclePGCharPreflightSkipsBlockedTablesAndRechecks(t *testing.T) {
	m, r, w := charScaleFixture(t, "A", "B")
	r.metadataErrors["A"] = errors.New("blocked metadata")
	r.ddl["A"].Columns[1].Length = 90
	require.True(t, m.PreflightPartitions(t.Context()).CanStart)
	require.Equal(t, []string{"varchar(8)"}, w.checks)
	w.reject["varchar(8)"] = errors.New("no such length")
	report := m.Run(t.Context())
	require.False(t, report.PartitionMigration.CanStart)
	require.Equal(t, 2, report.Tables.Failed)
	require.Equal(t, []string{"varchar(8)", "varchar(8)"}, w.checks)
	require.Empty(t, w.created)
	require.Empty(t, w.copied)
}

func TestOraclePGCharPartitionPlanAndExecution(t *testing.T) {
	m, r, w := charScaleFixture(t, "Root", "Ordinary")
	m.cfg.CharLengthMultiplier = 4
	r.specs["Root"] = partitionFlowSpec()
	check := m.PreflightPartitions(t.Context())
	require.True(t, check.Ready, "%+v", check.Issues)
	require.NotNil(t, check.Tables[0].Plan)
	require.Contains(t, dialect.JoinSQL(check.Tables[0].Plan.Statements), "varchar(20)")
	require.Equal(t, []string{"varchar(20)"}, w.checks)
	report := m.Run(t.Context())
	require.Equal(t, 2, report.Tables.Success, "%+v", report.Tables)
	require.Zero(t, report.Tables.Failed)
	require.Len(t, w.created, 2)
	for _, ddl := range w.created {
		require.Contains(t, ddl, "varchar(20)")
		require.Contains(t, ddl, "char(2)")
	}
}

func TestOraclePGCharPreflightNoChange(t *testing.T) {
	m, _, w := charScaleFixture(t, "T")
	for _, cfg := range []Config{
		{}, {CharLengthMultiplier: 1}, {CharLengthMultiplier: 4, Content: "data_only"},
		{CharLengthMultiplier: 4, ViewNames: []string{"V"}}, {CharLengthMultiplier: 4, Objects: []string{"indexes"}},
		{CharLengthMultiplier: 4, MigrationPurpose: "cdc"},
	} {
		m.cfg = cfg
		require.False(t, m.scalesOracleCharColumns())
		require.LessOrEqual(t, cfg.columnTypeOptions().CharLengthMultiplier, 1.0)
		m.PreflightPartitions(t.Context())
	}
	require.Empty(t, w.checks)
}

type concurrentCharScaleReader struct {
	*charScaleReader
	reads atomic.Int32
}

func (*concurrentCharScaleReader) MetadataReadConcurrency() int { return 2 }
func (r *concurrentCharScaleReader) GetTableDDLInfo(ctx context.Context, table string) (*source.TableDDLInfo, error) {
	r.reads.Add(1)
	return r.charScaleReader.GetTableDDLInfo(ctx, table)
}

func TestOraclePGCharPreflightFreezesSourceDefinition(t *testing.T) {
	m, r, w := charScaleFixture(t, "A", "B", "C", "Skipped")
	reader := &concurrentCharScaleReader{charScaleReader: r}
	m.reader = reader
	m.cfg.CaptureRepair = true
	m.cfg.Mode, m.cfg.Filter = "include", "A,B,C"
	r.specs["C"] = partitionFlowSpec()

	require.True(t, m.PreflightPartitions(t.Context()).Ready)
	require.EqualValues(t, 3, reader.reads.Load())
	// A fresh Run must see any change after the manual check, then reuse
	// the checked columns for the repair manifest and the real CREATE.
	r.ddl["B"].Columns[1].Length = 7
	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "%+v", report.Tables)
	require.EqualValues(t, 6, reader.reads.Load())
	require.Equal(t, []string{"varchar(8)", "varchar(8)", "varchar(11)"}, w.checks)
	require.Len(t, w.created, 3)
	require.Contains(t, w.created[1], "varchar(11)")
}

func TestOraclePGCharPreflightPreservesCollidingTargets(t *testing.T) {
	m, r, w := charScaleFixture(t, "T", "t", "missing", "ok")
	m.cfg.LowerCaseNames = true
	r.ddl["T"].Columns[1].Length = 100
	r.ddl["missing"].Columns[1].Length = 0
	w.reject["varchar(150)"] = errors.New("length rejected")
	p := m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart)
	require.Len(t, p.Issues, 3)
	require.Contains(t, p.Tables[0].Error, "目标表名冲突")
	require.Contains(t, p.Tables[1].Error, "目标表名冲突")
	require.Contains(t, p.Tables[2].Error, "源长度 0 无效")
	require.Zero(t, r.metadataCalls["T"])
	require.Zero(t, r.metadataCalls["t"])
	require.Equal(t, []string{"varchar(8)"}, w.checks)
	m.cfg.Mode, m.cfg.Filter = "include", "t"
	require.True(t, m.PreflightPartitions(t.Context()).Ready)
	m.cfg.Mode, m.cfg.Filter = "all", ""
	report := m.Run(t.Context())
	require.Equal(t, 3, report.Tables.Failed)
	require.Len(t, w.created, 1)
	require.Contains(t, w.created[0], `"ok"`)
}

func TestOraclePGCharPreflightNoMatchingTables(t *testing.T) {
	m, _, w := charScaleFixture(t, "T")
	m.cfg.Mode, m.cfg.Filter = "include", "other"
	report := m.Run(t.Context())
	require.True(t, report.HasFailures())
	require.Contains(t, report.PartitionMigration.FatalError, "没有可迁移的源表")
	require.Empty(t, w.checks)
	require.Empty(t, w.created)
}

func TestOraclePGCharAssessment(t *testing.T) {
	m, r, w := charScaleFixture(t, "A", "B")
	r.ddl["B"].Columns[1].Length = 100
	w.reject["varchar(150)"] = errors.New("length rejected")
	assessment := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	byTable := map[string]AssessmentFinding{}
	for _, item := range assessment.Items {
		if item.Kind == "table" {
			byTable[item.Name] = item
		}
	}
	require.Equal(t, "passed", byTable["A"].Status, "%+v", assessment.Items)
	require.Contains(t, byTable["A"].Reason, "varchar(8)")
	require.Equal(t, "blocked", byTable["B"].Status)
	require.Contains(t, byTable["B"].Reason, "varchar(150)")
	require.Empty(t, w.created)
	require.Empty(t, w.copied)
}
