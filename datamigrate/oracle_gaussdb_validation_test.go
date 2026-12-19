package datamigrate

import (
	"context"
	"errors"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
	"github.com/stretchr/testify/require"
)

type oracleValidationReader struct {
	*contentTestReader
	streamed []string
}

func (*oracleValidationReader) DBType() string { return "oracle" }

func (r *oracleValidationReader) StreamOracleRows(ctx context.Context, table string, keys []string, _, _ int, consume func([]string, []string, [][]any) error) error {
	r.streamed = append(r.streamed, table)
	cols, types, rows, err := r.ReadPage(ctx, table, keys, 0, int64(len(r.rows[table])))
	if err != nil || len(rows) == 0 {
		return err
	}
	return consume(cols, types, rows)
}

type oracleValidationWriter struct {
	*contentTestWriter
	scanErr error
	drift   bool
}

func (*oracleValidationWriter) DBType() string           { return "gaussdb" }
func (*oracleValidationWriter) Dialect() dialect.Dialect { return dialect.NewPostgres("gaussdb") }

func (w *oracleValidationWriter) CopyOraclePage(ctx context.Context, table string, cols, types []string, next func() ([][]any, error)) (target.OracleCopyTiming, error) {
	var page [][]any
	for {
		rows, err := next()
		if err != nil {
			return target.OracleCopyTiming{}, err
		}
		if rows == nil {
			return target.OracleCopyTiming{}, w.CopyData(ctx, table, cols, types, page)
		}
		page = append(page, rows...)
	}
}

func (w *oracleValidationWriter) OpenValidationScan(ctx context.Context, table string, cols []validation.Column) (validation.RowStream, error) {
	if w.scanErr != nil {
		return nil, w.scanErr
	}
	return w.contentTestWriter.OpenValidationScan(ctx, table, cols)
}

func (w *oracleValidationWriter) CountRows(ctx context.Context, table string) (int64, error) {
	n, err := w.contentTestWriter.CountRows(ctx, table)
	if w.drift && w.scans > 0 {
		n++
	}
	return n, err
}

func oracleValidationAppend(strategy string) (*Migrator, *oracleValidationReader, *oracleValidationWriter) {
	src, dst, m := contentFixture()
	r, w := &oracleValidationReader{contentTestReader: src}, &oracleValidationWriter{contentTestWriter: dst}
	m.reader, m.writer = r, w
	m.cfg.Content, m.cfg.TargetDBType, m.cfg.OracleReadStrategy = "data_only", "gaussdb", strategy
	m.cfg.PageSize, m.cfg.IntraTableParallel = 1, 1
	r.rows["Users"] = [][]any{{int64(1), "first"}, {int64(2), "second"}}
	w.rows["users"] = [][]any{{int64(99), "existing"}}
	return m, r, w
}

func TestOracleGaussDBCopyValidationAppend(t *testing.T) {
	for _, tc := range []struct {
		name, strategy string
		validate       bool
	}{
		{"default", "", false}, {"offset_with_validation", "offset", true},
		{"stream", "stream", false}, {"stream_with_validation", "stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, r, w := oracleValidationAppend(tc.strategy)
			m.cfg.ValidateData = tc.validate
			report := m.Run(t.Context())
			require.False(t, report.HasFailures(), "%+v", report)
			require.Equal(t, []TableRowCount{{Table: "users", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
			require.Equal(t, [][]any{{int64(99), "existing"}, {int64(1), "first"}, {int64(2), "second"}}, w.rows["users"])
			if tc.strategy == "stream" {
				require.Equal(t, []string{"Users"}, r.streamed)
			} else {
				require.Empty(t, r.streamed)
			}
			if !tc.validate {
				require.Nil(t, report.DataValidation)
				require.Zero(t, r.scans+w.scans)
				return
			}
			require.NotNil(t, report.DataValidation)
			require.Equal(t, validation.StatusPassed, report.DataValidation.Status)
			require.Len(t, report.DataValidation.Tables, 1)
			result := report.DataValidation.Tables[0]
			require.EqualValues(t, 2, result.SourceRows)
			require.EqualValues(t, 2, result.TargetRows)
		})
	}
}

func TestOracleGaussDBCopyValidationExistingContentChanged(t *testing.T) {
	m, _, w := oracleValidationAppend("stream")
	w.afterCopy = func() { w.rows["users"][0][1] = "changed" }
	report := m.Run(t.Context())
	require.True(t, report.HasFailures())
	require.Equal(t, []TableRowCount{{Table: "users", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
	require.NotNil(t, report.DataValidation)
	require.Equal(t, validation.StatusMismatch, report.DataValidation.Status)
}

func TestOracleGaussDBCopyValidationCommittedMismatch(t *testing.T) {
	m, r, w := oracleValidationAppend("stream")
	m.cfg.ValidateData = false
	// The final source and target counts agree, but the extra row was not copied by this job.
	w.afterCopy = func() {
		w.afterCopy = nil
		r.rows["Users"] = append(r.rows["Users"], []any{int64(3), "external"})
		w.rows["users"] = append(w.rows["users"], []any{int64(3), "external"})
	}
	report := m.Run(t.Context())
	require.True(t, report.HasFailures())
	require.Equal(t, []TableRowCount{{Table: "users", Src: 3, Dst: 3, Match: false}}, report.RowCounts)
	require.Len(t, report.DataIssues, 1)
	require.Contains(t, report.DataIssues[0].Message, "已提交=2")
}

func TestOracleGaussDBCopyValidationFilter(t *testing.T) {
	t.Run("exclude", func(t *testing.T) {
		m, r, w := oracleValidationAppend("stream")
		r.tables = append(r.tables, "Other")
		r.rows["Other"] = [][]any{{int64(3), "excluded"}}
		m.cfg.Mode, m.cfg.Filter = "exclude", "Other"
		report := m.Run(t.Context())
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, []string{"Users"}, r.streamed)
		require.NotContains(t, w.rows, "other")
		require.Len(t, report.DataValidation.Tables, 1)
	})
	t.Run("no_match", func(t *testing.T) {
		m, r, w := oracleValidationAppend("stream")
		m.cfg.Mode, m.cfg.Filter = "include", "Missing"
		report := m.Run(t.Context())
		require.True(t, report.HasFailures())
		require.Len(t, report.Tables.Items, 1)
		require.Equal(t, "preflight", report.Tables.Items[0].Stage)
		require.Contains(t, report.Tables.Items[0].Error, "没有可执行的表")
		require.Empty(t, r.streamed)
		require.Zero(t, r.scans+w.scans)
		require.Len(t, w.rows["users"], 1)
	})
}

func TestOracleGaussDBCopyValidationBaselineFailure(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		configure  func(*oracleValidationWriter)
	}{
		{"count", "count unavailable", func(w *oracleValidationWriter) { w.countErr = errors.New("count unavailable") }},
		{"scan", "scan unavailable", func(w *oracleValidationWriter) { w.scanErr = errors.New("scan unavailable") }},
		{"changed", "追加前行数已变化", func(w *oracleValidationWriter) { w.drift = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, r, w := oracleValidationAppend("stream")
			tc.configure(w)
			report := m.Run(t.Context())
			require.True(t, report.HasFailures())
			require.Equal(t, 1, report.Data.Failed)
			require.Len(t, report.Data.Items, 1)
			require.Contains(t, report.Data.Items[0].Error, tc.want)
			require.Empty(t, r.streamed)
			require.Equal(t, [][]any{{int64(99), "existing"}}, w.rows["users"])
		})
	}
}

type oracleValidationPartitionReader struct {
	*partitionFlowReader
	afterStream func()
}

func (*oracleValidationPartitionReader) DBType() string { return "oracle" }

func (r *oracleValidationPartitionReader) StreamPartitionRows(ctx context.Context, table string, batch int, consume func([]string, []string, [][]any) error) error {
	err := r.partitionFlowReader.StreamPartitionRows(ctx, table, batch, consume)
	if err == nil && r.afterStream != nil {
		r.afterStream()
	}
	return err
}

type oracleValidationPartitionWriter struct {
	*partitionFlowWriter
	baselineChanged, misrouted, rejectSecond bool
	reads                                    int
}

func (*oracleValidationPartitionWriter) DBType() string { return "gaussdb" }
func (*oracleValidationPartitionWriter) Dialect() dialect.Dialect {
	return dialect.NewPostgres("gaussdb")
}

func (w *oracleValidationPartitionWriter) CountPartitionRows(ctx context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	counts, err := w.partitionFlowWriter.CountPartitionRows(ctx, table, spec)
	w.reads++
	// Keep the total unchanged while moving a row between leaves.
	if (w.baselineChanged && w.reads > 1) || (w.misrouted && len(w.copied) > 0) {
		counts["Dst.Low"]--
		counts["Dst.High"]++
	}
	return counts, err
}

func (w *oracleValidationPartitionWriter) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if w.rejectSecond && len(w.copied) > 0 {
		return errors.New("second batch rejected")
	}
	return w.partitionFlowWriter.CopyData(ctx, table, cols, types, rows)
}

func oracleValidationPartition(t *testing.T) (*Migrator, *oracleValidationPartitionReader, *oracleValidationPartitionWriter) {
	t.Helper()
	m, src, dst := newPartitionFlow(t, "Root", "Other")
	r, w := &oracleValidationPartitionReader{partitionFlowReader: src}, &oracleValidationPartitionWriter{partitionFlowWriter: dst}
	m.reader, m.writer = r, w
	m.cfg.TargetDBType, m.cfg.Content, m.cfg.OracleReadStrategy = "gaussdb", "data_only", "stream"
	m.cfg.Mode, m.cfg.Filter = "include", "Root"
	r.specs["Root"] = partitionFlowSpec()
	r.specs["Root"].Method = "RANGE"
	w.profile.Product = "gaussdb"
	delete(w.profile.Features, "postgres_declarative")
	w.profile.Features["inline_gauss"] = true
	w.counts["Root"] = map[string]int64{"Dst.Low": 5, "Dst.High": 3}
	return m, r, w
}

func TestOracleGaussDBCopyValidationPartition(t *testing.T) {
	m, r, w := oracleValidationPartition(t)
	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, []string{"Root"}, r.streamed)
	require.Zero(t, r.metadataCalls["Other"])
	require.Empty(t, r.pageReads)
	require.Equal(t, []string{"Root", "Root"}, w.copied)
	require.Equal(t, []TableRowCount{{Table: "Root", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
	require.NotNil(t, report.PartitionMigration)
	require.Len(t, report.PartitionMigration.Tables, 1)
	part := report.PartitionMigration.Tables[0]
	require.Equal(t, "succeeded", part.Status)
	require.EqualValues(t, 2, part.CommittedRows)
	require.Equal(t, map[string]int64{"Dst.Low": 5, "Dst.High": 3}, part.Baseline)
	require.Equal(t, map[string]int64{"Dst.Low": 6, "Dst.High": 4}, part.TargetRows)
}

func TestOracleGaussDBCopyValidationPartitionFailures(t *testing.T) {
	t.Run("partial_preflight", func(t *testing.T) {
		m, r, w := oracleValidationPartition(t)
		m.cfg.Mode, m.cfg.Filter = "all", ""
		r.metadataErrors["Other"] = errors.New("partition metadata unavailable")
		report := m.Run(t.Context())
		require.True(t, report.HasFailures())
		require.Equal(t, []string{"Root"}, r.streamed)
		require.Equal(t, []string{"Root", "Root"}, w.copied)
		require.Equal(t, []TableRowCount{{Table: "Root", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
	})
	t.Run("committed_mismatch", func(t *testing.T) {
		m, r, w := oracleValidationPartition(t)
		r.afterStream = func() {
			r.rows["Root"] = append(r.rows["Root"], []any{12})
			w.counts["Root"]["Dst.High"]++
		}
		report := m.Run(t.Context())
		require.True(t, report.HasFailures())
		require.Equal(t, []TableRowCount{{Table: "Root", Src: 3, Dst: 3, Match: false}}, report.RowCounts)
		part := report.PartitionMigration.Tables[0]
		require.EqualValues(t, 2, part.CommittedRows)
		require.Contains(t, part.Error, "已提交=2")
	})
	t.Run("changed_baseline", func(t *testing.T) {
		m, r, w := oracleValidationPartition(t)
		w.baselineChanged = true
		report := m.Run(t.Context())
		require.True(t, report.HasFailures())
		require.Equal(t, 1, report.Data.Failed)
		require.Contains(t, report.Data.Items[0].Error, "追加前行数已变化")
		require.Empty(t, r.streamed)
		require.Empty(t, w.copied)
	})
	t.Run("misrouted_increment", func(t *testing.T) {
		m, _, w := oracleValidationPartition(t)
		w.misrouted = true
		report := m.Run(t.Context())
		require.True(t, report.HasFailures())
		require.Equal(t, []TableRowCount{{Table: "Root", Src: 2, Dst: 2, Match: false}}, report.RowCounts)
		part := report.PartitionMigration.Tables[0]
		require.EqualValues(t, 2, part.CommittedRows)
		require.Contains(t, part.Error, "分区 Low 行数不一致")
	})
	t.Run("second_batch_failed", func(t *testing.T) {
		m, _, w := oracleValidationPartition(t)
		w.rejectSecond = true
		report := m.Run(t.Context())
		require.True(t, report.HasFailures())
		require.Equal(t, 1, report.Data.Failed)
		require.Contains(t, report.Data.Items[0].Error, "second batch rejected")
		require.EqualValues(t, 1, report.Data.Items[0].CommittedRows)
		require.Equal(t, 2, report.Data.Items[0].FailedPage)
		require.EqualValues(t, 1, report.PartitionMigration.Tables[0].CommittedRows)
		require.Equal(t, map[string]int64{"Dst.Low": 6, "Dst.High": 3}, w.counts["Root"])
	})
}
