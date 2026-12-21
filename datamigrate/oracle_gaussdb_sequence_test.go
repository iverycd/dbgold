package datamigrate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type gaussCalibrationReader struct {
	*oracleValidationReader
	queries [][]string
}

func (r *gaussCalibrationReader) GetOracleGaussSequences(_ context.Context, tables []string) ([]source.SequenceInfo, error) {
	r.queries = append(r.queries, slices.Clone(tables))
	return slices.Clone(r.sequences), nil
}

type gaussCalibrationWriter struct {
	*oracleValidationWriter
	prepared []source.SequenceInfo
	executed []string
	before   func(source.SequenceInfo) error
	after    error
}

func (w *gaussCalibrationWriter) PrepareOracleGaussSequence(_ context.Context, s source.SequenceInfo, owner string) ([]dialect.Statement, int64, error) {
	w.prepared = append(w.prepared, s)
	if w.before != nil {
		if err := w.before(s); err != nil {
			return nil, 0, err
		}
	}
	// The target adapter's range and advancement calculations have separate
	// SQL tests. Return a value distinct from the source floor for the ledger.
	s.StartValue = 1001
	return w.Dialect().SequenceStatements("Dst", s, owner), s.StartValue, nil
}

func (w *gaussCalibrationWriter) ExecuteOracleGaussSequence(ctx context.Context, s source.SequenceInfo, ss []dialect.Statement) error {
	w.executed = append(w.executed, s.TableName)
	for _, st := range ss {
		if err := repair.Observe(ctx, st.SQL, "running", nil); err != nil {
			return err
		}
		if err := repair.Observe(ctx, st.SQL, "succeeded", nil); err != nil {
			return err
		}
	}
	return w.after
}

func gaussCalibrationFixture() (*Migrator, *gaussCalibrationReader, *gaussCalibrationWriter) {
	m, src, dst := oracleValidationAppend("offset")
	r := &gaussCalibrationReader{oracleValidationReader: src}
	w := &gaussCalibrationWriter{oracleValidationWriter: dst}
	r.sequences = []source.SequenceInfo{{TableName: "Users", ColumnName: "ID", StartValue: 1,
		OracleGauss: &source.OracleGaussSequence{Name: "APP.USER_ID"}}}
	r.rows["Users"] = [][]any{{int64(1000), "first"}, {int64(2), "second"}}
	w.rows = map[string][][]any{}
	m.reader, m.writer = r, w
	m.cfg.Content, m.cfg.TargetSchema, m.cfg.CaptureRepair = "both", "Dst", true
	return m, r, w
}

func gaussCalibrationLedger(t *testing.T, report MigrationReport) repair.Object {
	t.Helper()
	require.NotNil(t, report.RepairManifest)
	for _, obj := range report.RepairManifest.Objects {
		if obj.Kind == "sequence" && obj.Sequence != nil {
			return obj
		}
	}
	t.Fatal("missing sequence in repair inventory")
	return repair.Object{}
}

func TestOracleGaussSequenceAfterCopy(t *testing.T) {
	for _, tc := range []struct{ content, strategy, reason string }{
		{"both", "offset", "ORA-01031: insufficient privileges"},
		{"", "stream", ""},
	} {
		t.Run(tc.strategy, func(t *testing.T) {
			m, r, w := gaussCalibrationFixture()
			m.cfg.Content, m.cfg.OracleReadStrategy = tc.content, tc.strategy
			m.cfg.ChangeOwner, m.cfg.Distributed = true, true
			r.sequences[0].OracleGauss.ReadError = tc.reason
			w.before = func(seq source.SequenceInfo) error {
				require.Equal(t, r.rows["Users"], w.rows["users"])
				require.Equal(t, "users", seq.TableName)
				require.Equal(t, "id", seq.ColumnName)
				require.True(t, seq.OracleGauss.Distributed)
				require.True(t, seq.OracleGauss.ChangeOwner)
				return nil
			}
			report := m.Run(t.Context())
			require.False(t, report.HasFailures(), "%+v", report)
			require.Equal(t, [][]string{{"Users"}}, r.queries)
			require.Equal(t, []string{"users"}, w.executed)
			require.Empty(t, w.sequenceOwners)
			require.Equal(t, 1, report.Sequences.Success)
			require.Equal(t, []TableRowCount{{Table: "users", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
			obj := gaussCalibrationLedger(t, report)
			require.Equal(t, "succeeded", obj.Status)
			require.True(t, obj.AllUnitsSucceeded())
			require.Len(t, obj.Units, 4)
			require.Contains(t, obj.DDL, "START 1001")
			require.Contains(t, obj.Units[0].SQL, "START 1001")
			require.EqualValues(t, 1, obj.Sequence.StartValue)
			require.False(t, r.sequences[0].OracleGauss.Distributed)
			logs := strings.Join(drainLogs(m.job), "\n")
			require.Contains(t, logs, "下一值为 1001")
			if tc.reason == "" {
				require.Empty(t, report.Warnings)
			} else {
				require.Len(t, report.Warnings, 1)
				require.Equal(t, "users", report.Warnings[0].Table)
				require.Equal(t, "id", report.Warnings[0].Column)
				for _, fragment := range []string{"APP.USER_ID", tc.reason, "1001"} {
					require.Contains(t, report.Warnings[0].Reason, fragment)
					require.Contains(t, logs, fragment)
				}
			}
		})
	}
}

func TestOracleGaussSequenceFailureAndRetryInventory(t *testing.T) {
	for _, phase := range []string{"prepare", "verify"} {
		t.Run(phase, func(t *testing.T) {
			m, r, w := gaussCalibrationFixture()
			failure := errors.New("cannot verify sequence ownership")
			if phase == "prepare" {
				w.before = func(source.SequenceInfo) error { return failure }
			} else {
				w.after = failure
			}
			report := m.Run(t.Context())
			require.True(t, report.HasFailures())
			require.Equal(t, 1, report.Sequences.Failed)
			require.Equal(t, 1, report.Data.Success)
			require.Equal(t, r.rows["Users"], w.rows["users"])
			require.Len(t, report.Sequences.Items, 1)
			item := report.Sequences.Items[0]
			require.Contains(t, item.Error, failure.Error())
			require.Equal(t, "users", item.TargetTable)
			require.Equal(t, "APP.USER_ID", item.SourceName)
			obj := gaussCalibrationLedger(t, report)
			require.Equal(t, "failed", obj.Status)
			require.NoError(t, target.ValidateOracleGaussSequenceRepair(obj, obj.Units, "gaussdb"))
			if phase == "prepare" {
				require.Empty(t, w.executed)
				require.Empty(t, item.DDL)
				require.Equal(t, "pending", obj.Units[0].Status)
			} else {
				require.Contains(t, item.DDL, "START 1001")
				last := obj.Units[len(obj.Units)-1]
				require.Equal(t, target.OracleGaussSequenceRetrySQL, last.SQL)
				require.True(t, last.Selected)
				require.Equal(t, "failed", last.Status)
			}
		})
	}
}

func TestOracleGaussSequenceScopedFailureDoesNotStopOthers(t *testing.T) {
	m, r, w := gaussCalibrationFixture()
	m.cfg.CaptureRepair = false
	for _, table := range []string{"Other", "Blocked", "Unselected"} {
		r.sequences = append(r.sequences, source.SequenceInfo{TableName: table, ColumnName: "ID", StartValue: 10})
	}
	m.blockMigrationTable("Blocked", "data", errors.New("copy failed"))
	w.before = func(s source.SequenceInfo) error {
		if s.TableName == "other" {
			return errors.New("target maximum unavailable")
		}
		return nil
	}
	report := newMigrationReport()
	tables := []string{"Users", "Blocked", "Other"}
	m.createPostDDL(t.Context(), &report, tables, tables, nil)
	require.Equal(t, [][]string{{"Other", "Users"}}, r.queries)
	require.Equal(t, []string{"users"}, w.executed)
	require.Equal(t, 2, report.Sequences.Total)
	require.Equal(t, 1, report.Sequences.Failed)
	require.Equal(t, 1, report.Sequences.Success)
}

func TestOracleGaussSequenceModeIsolation(t *testing.T) {
	for _, mode := range []string{"schema_only", "data_only", "objects", "views", "cdc", "assessment", "postgres"} {
		t.Run(mode, func(t *testing.T) {
			m, r, w := gaussCalibrationFixture()
			r.sequences[0].OracleGauss = nil
			switch mode {
			case "objects":
				m.cfg.Objects = []string{"sequences"}
			case "views":
				m.cfg.ViewNames = []string{"v"}
			case "cdc":
				m.cfg.MigrationPurpose = mode
			case "assessment":
				m.assessment = &assessmentBuilder{}
			case "postgres":
				m.writer = &mockWriter{}
			default:
				m.cfg.Content = mode
			}
			scope := map[string]bool{"Users": true}
			got, err := m.migrationSequences(t.Context(), scope, scope)
			require.NoError(t, err)
			require.Equal(t, r.sequences, got)
			require.Empty(t, r.queries)
			require.Empty(t, w.prepared)
		})
	}
}

func TestOracleGaussSequenceRecoveryReadsMappedColumn(t *testing.T) {
	m, r, w := gaussCalibrationFixture()
	m.cfg.Distributed = true
	p := repair.RecoveryPreview{SourceTable: "Users", TargetTable: "people", ColumnMapping: map[string]string{"ID": "user_key"}}
	seqs, err := RecoverySequences(t.Context(), r, w, m.cfg, p)
	require.NoError(t, err)
	require.Len(t, seqs, 1)
	require.Equal(t, [][]string{{"Users"}}, r.queries)
	require.Equal(t, "people", seqs[0].TableName)
	require.Equal(t, "user_key", seqs[0].ColumnName)
	require.True(t, seqs[0].OracleGauss.Distributed)
}

type gaussPartitionCalibrationWriter struct {
	*oracleValidationPartitionWriter
	table  string
	copies int
}

func (w *gaussPartitionCalibrationWriter) PrepareOracleGaussSequence(_ context.Context, seq source.SequenceInfo, owner string) ([]dialect.Statement, int64, error) {
	w.table = seq.TableName
	w.copies = len(w.copied)
	seq.StartValue = 12
	return w.Dialect().SequenceStatements("Dst", seq, owner), 12, nil
}

func (w *gaussPartitionCalibrationWriter) ExecuteOracleGaussSequence(context.Context, source.SequenceInfo, []dialect.Statement) error {
	return nil
}

func TestOracleGaussSequencePartitionAfterAllBatches(t *testing.T) {
	m, r, dst := oracleValidationPartition(t)
	m.cfg.Content = "both"
	w := &gaussPartitionCalibrationWriter{oracleValidationPartitionWriter: dst}
	m.writer = w
	delete(w.counts, "Root")
	r.sequences = []source.SequenceInfo{{TableName: "Root", ColumnName: "Id", StartValue: 1}, {TableName: "Other", ColumnName: "Id", StartValue: 20}}
	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, 1, report.Sequences.Success)
	require.Equal(t, "Root", w.table)
	require.Equal(t, 2, w.copies)
	require.Equal(t, []TableRowCount{{Table: "Root", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
	require.EqualValues(t, 2, report.PartitionMigration.Tables[0].CommittedRows)
}
