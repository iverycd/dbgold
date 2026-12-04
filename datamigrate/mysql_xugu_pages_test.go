package datamigrate

import (
	"context"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

type xuguCopyPageReader struct {
	*xuguPartitionPreflightReader
	offsetSizes, streamSizes, partitionSizes []int
}

func (r *xuguCopyPageReader) ReadPage(_ context.Context, table string, _ []string, offset, limit int64) ([]string, []string, [][]any, error) {
	r.offsetSizes = append(r.offsetSizes, int(limit))
	rows := r.rows[table]
	return []string{"Id"}, []string{"INT"}, rows[offset:min(offset+limit, int64(len(rows)))], nil
}

func (r *xuguCopyPageReader) StreamMySQLTable(_ context.Context, table string, _ *source.MySQLScanRange, size int, consume func([]string, []string, [][]any) error) error {
	r.streamSizes = append(r.streamSizes, size)
	return r.streamPages(table, size, consume)
}

func (r *xuguCopyPageReader) StreamPartitionRows(_ context.Context, table string, size int, consume func([]string, []string, [][]any) error) error {
	r.partitionSizes = append(r.partitionSizes, size)
	return r.streamPages(table, size, consume)
}

func (r *xuguCopyPageReader) streamPages(table string, size int, consume func([]string, []string, [][]any) error) error {
	rows := r.rows[table]
	for start := 0; start < len(rows); start += size {
		if err := consume([]string{"Id"}, []string{"INT"}, rows[start:min(start+size, len(rows))]); err != nil {
			return err
		}
	}
	return nil
}

func (r *xuguCopyPageReader) CountRows(_ context.Context, table string) (int64, error) {
	return int64(len(r.rows[table])), nil
}

func (r *xuguCopyPageReader) CountPartitionRows(_ context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	rows := r.rows[table]
	counts := partitionFlowCounts(rows, "Src")
	return map[string]int64{spec.Partitions[0].Name: counts["Src.Low"], spec.Partitions[1].Name: counts["Src.High"]}, nil
}

type xuguCopyPageWriter struct {
	*xuguPartitionPreflightWriter
	limit, probes int
	probeErr      error
	mu            sync.Mutex
	pageSizes     []int
	lowRows       int64
}

func (w *xuguCopyPageWriter) MySQLXuguTransactionLimit(context.Context) (int, error) {
	w.probes++
	return w.limit, w.probeErr
}

func (w *xuguCopyPageWriter) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pageSizes = append(w.pageSizes, len(rows))
	for _, row := range rows {
		if row[0].(int) < 10 {
			w.lowRows++
		}
	}
	return w.xuguRecordingWriter.CopyData(ctx, table, cols, types, rows)
}

func (w *xuguCopyPageWriter) CountPartitionRows(_ context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	return map[string]int64{spec.Partitions[0].Name: w.lowRows, spec.Partitions[1].Name: w.counts[table] - w.lowRows}, nil
}

func TestMySQLXuguTransactionLimitControlsAllReadPaths(t *testing.T) {
	for _, mode := range []string{"offset", "parallel offset", "stream", "partition"} {
		t.Run(mode, func(t *testing.T) {
			r, recording, m := newXuguPartitionPreflightFixture()
			reader := &xuguCopyPageReader{xuguPartitionPreflightReader: r}
			writer := &xuguCopyPageWriter{xuguPartitionPreflightWriter: &xuguPartitionPreflightWriter{xuguRecordingWriter: recording}, limit: 10000}
			m.reader, m.writer = reader, writer
			m.cfg.Mode, m.cfg.Filter, m.cfg.PageSize = "include", "A", 20000
			r.rows["A"] = make([][]any, 10001)
			for i := range r.rows["A"] {
				r.rows["A"][i] = []any{i + 1}
			}
			switch mode {
			case "parallel offset":
				m.cfg.IntraTableParallel = 2
			case "stream":
				m.cfg.MySQLReadStrategy = "stream"
			case "partition":
				r.specs = map[string]*source.PartitionSpec{"A": partitionFlowSpec()}
				writer.actual = func() *source.PartitionSpec { return m.partitionState.tables["A"].Plan.Target }
			}
			report := m.Run(t.Context())
			require.False(t, report.HasFailures(), "%+v", report)
			require.Equal(t, 1, report.Data.Success)
			require.Equal(t, 1, writer.probes)
			require.ElementsMatch(t, []int{10000, 1}, writer.pageSizes)
			require.Equal(t, 20000, m.cfg.PageSize)
			switch mode {
			case "offset", "parallel offset":
				require.Equal(t, []int{10000, 10000}, reader.offsetSizes)
			case "stream":
				require.Equal(t, []int{10000}, reader.streamSizes)
			case "partition":
				require.Equal(t, []int{10000}, reader.partitionSizes)
				require.Equal(t, "succeeded", report.PartitionMigration.Tables[0].Status)
			}
		})
	}
}

func TestMySQLXuguTransactionLimitFallbackAndScope(t *testing.T) {
	for _, tc := range []struct {
		name, content          string
		limit, requested, want int
		objects                []string
		views                  []string
		err                    error
	}{
		{name: "smaller limit", content: "data_only", limit: 17, want: 17},
		{name: "smaller request", requested: 5, limit: 10000, want: 5},
		{name: "unlimited", want: 20000},
		{name: "no probe permission", err: errors.New("permission denied"), want: 2000},
		{name: "schema only", content: "schema_only", want: 20000},
		{name: "selected objects", objects: []string{"indexes"}, want: 20000},
		{name: "selected views", views: []string{"Example"}, want: 20000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, recording, m := newXuguPartitionPreflightFixture()
			w := &xuguCopyPageWriter{xuguPartitionPreflightWriter: &xuguPartitionPreflightWriter{xuguRecordingWriter: recording}, limit: tc.limit, probeErr: tc.err}
			m.writer, m.cfg.PageSize = w, tc.requested
			if m.cfg.PageSize == 0 {
				m.cfg.PageSize = 20000
			}
			m.cfg.Content, m.cfg.Objects, m.cfg.ViewNames = tc.content, tc.objects, tc.views
			require.True(t, m.prepareMySQLXuguPageSize(t.Context()))
			require.Equal(t, tc.want, m.copyPageSize())
			if tc.content == "schema_only" || len(tc.objects)+len(tc.views) > 0 {
				require.Zero(t, w.probes)
			} else {
				require.Equal(t, 1, w.probes)
			}
		})
	}
}

func TestMySQLXuguTransactionProbeConnectionLossStopsBeforeDDL(t *testing.T) {
	r, recording, m := newXuguPartitionPreflightFixture()
	m.writer = &xuguCopyPageWriter{xuguPartitionPreflightWriter: &xuguPartitionPreflightWriter{xuguRecordingWriter: recording}, probeErr: driver.ErrBadConn}
	report := m.Run(t.Context())
	require.True(t, report.HasFailures())
	require.Len(t, report.Tables.Items, 1)
	require.Equal(t, "task", report.Tables.Items[0].Stage)
	require.Contains(t, report.Tables.Items[0].Error, driver.ErrBadConn.Error())
	require.Zero(t, r.pageReads)
	requireNoXuguTargetWrites(t, recording)
}
