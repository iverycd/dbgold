package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

func testMetrics(t *testing.T, kind string) (context.Context, *RunMetrics) {
	t.Helper()
	SetMetricsSink(func(MetricSnapshot, bool) {})
	t.Cleanup(func() { SetMetricsSink(nil) })
	ctx, finish := TrackMetrics(t.Context(), t.Name(), 202, kind)
	t.Cleanup(finish)
	r := MetricsFromContext(ctx)
	require.NotNil(t, r)
	return ctx, r
}

func TestEstimatedTransferBytesDoesNotConsumeTableCopies(t *testing.T) {
	require.Nil(t, MetricsFromContext(t.Context()).EstimatedTransferBytes())
	ctx, metrics := testMetrics(t, "data")
	before := metrics.EstimatedTransferBytes()
	work, finish := startTableCopy(ctx, "orders")
	MetricsFromContext(work).committed([][]any{{int64(7), "中"}})
	finish()

	require.Equal(t, new(int64(0)), before)
	require.Equal(t, new(int64(11)), metrics.EstimatedTransferBytes())
	sample := metrics.snapshot()
	require.Len(t, sample.Copies, 1)
	require.Equal(t, int64(11), sample.Copies[0].Bytes)
	require.Equal(t, new(sample.Bytes), metrics.EstimatedTransferBytes())
}

func TestMetricsConcurrentSamplingAndResume(t *testing.T) {
	var snapshots []MetricSnapshot
	var finals []bool
	// The sampler must serialize callbacks without making the copy workers
	// wait for the callback's queue or sharing its mutable snapshot storage.
	SetMetricsSink(func(s MetricSnapshot, final bool) {
		snapshots = append(snapshots, s)
		finals = append(finals, final)
	})
	t.Cleanup(func() { SetMetricsSink(nil) })
	ctx, finish := TrackMetrics(t.Context(), t.Name(), 27, "incremental")
	defer finish()
	r := MetricsFromContext(ctx)
	const workers = 32
	r.plan("data", workers)
	var group sync.WaitGroup
	for i := range workers {
		group.Go(func() {
			work, done := startTableCopy(ctx, fmt.Sprintf("t%d", i))
			defer done()
			for range 10 {
				MetricsFromContext(work).committed([][]any{{int64(1), "中", nil}})
				SampleMetrics()
			}
		})
	}
	group.Wait()
	SampleMetrics()
	latest := make(map[string]TableCopy)
	for _, snap := range snapshots {
		for _, c := range snap.Copies {
			latest[c.Table] = c
		}
	}
	require.Len(t, latest, workers)
	for _, c := range latest {
		require.EqualValues(t, 10, c.Rows)
		require.EqualValues(t, 110, c.Bytes)
	}
	r.BeginCDC()
	r.CDCProgress("catching_up", false, 0, time.Time{})
	require.Nil(t, r.snapshot().LagSeconds)
	r.CDCProgress("running", true, 0, time.Time{})
	caughtUp := r.snapshot()
	r.CDCProgress("cutting_over", false, 13, time.Now())
	require.Equal(t, "running", caughtUp.Stage)
	require.Zero(t, *caughtUp.LagSeconds)
	s := r.snapshot()
	require.Empty(t, s.Copies)
	*s.LagSeconds = 42
	r.CDCCommit("new", 1, 10)
	group.Go(finish)
	group.Go(finish)
	group.Go(SampleMetrics)
	group.Wait()
	SampleMetrics()
	last := snapshots[len(snapshots)-1]
	require.True(t, finals[len(finals)-1])
	for _, flag := range finals[:len(finals)-1] {
		require.False(t, flag)
	}
	require.Equal(t, t.Name(), last.JobID)
	require.EqualValues(t, 27, last.OwnerID)
	require.Equal(t, "incremental", last.Kind)
	require.Equal(t, "cutting_over", last.Stage)
	require.Equal(t, "new", last.CurrentTable)
	require.Zero(t, last.Total)
	require.EqualValues(t, 321, last.Rows)
	require.EqualValues(t, 3530, last.Bytes)
	require.Empty(t, last.Copies)
	require.EqualValues(t, 13, *last.LagSeconds)
	beforeResume := len(finals)
	_, resumed := TrackMetrics(t.Context(), t.Name(), 27, "incremental")
	finish() // stale callback cannot retire the resumed execution
	resumed()
	require.Len(t, finals, beforeResume+1)
	require.True(t, finals[beforeResume])
	require.Zero(t, snapshots[len(snapshots)-1].Rows)
	require.Nil(t, snapshots[len(snapshots)-1].LagSeconds)
}

func TestMetricsCopyLifetimes(t *testing.T) {
	ctx, r := testMetrics(t, "incremental")
	r.plan("data", 3)
	a, finishA := startTableCopy(ctx, "same")
	b, finishB := startTableCopy(ctx, "same")
	MetricsFromContext(a).committed([][]any{{"hello"}})
	initial := r.snapshot()
	require.Len(t, initial.Copies, 2)
	byID := make(map[string]TableCopy)
	for _, c := range initial.Copies {
		require.NotEmpty(t, c.CopyID)
		byID[c.CopyID] = c
	}
	require.Len(t, byID, 2)
	initial.Copies[0].Table = "changed"
	MetricsFromContext(b).committed([][]any{{"a"}, {"b"}})
	finishB()
	finishB()
	MetricsFromContext(a).committed([][]any{{"world"}})
	finishA()
	_, finishEmpty := startTableCopy(ctx, "empty")
	finishEmpty()
	// A whole table and the switch to CDC can occur between sampler ticks.
	r.BeginCDC()
	r.CDCCommit("same", 7, 100)
	last := r.snapshot()
	require.Len(t, last.Copies, 3)
	finishedB, finishedA, empty := last.Copies[0], last.Copies[1], last.Copies[2]
	require.Equal(t, "same", finishedA.Table)
	require.Equal(t, "same", finishedB.Table)
	require.Contains(t, byID, finishedB.CopyID)
	require.EqualValues(t, 0, byID[finishedB.CopyID].Rows)
	require.EqualValues(t, 5, byID[finishedA.CopyID].Bytes)
	require.EqualValues(t, 2, finishedB.Rows)
	require.EqualValues(t, 2, finishedB.Bytes)
	require.EqualValues(t, 2, finishedA.Rows)
	require.EqualValues(t, 10, finishedA.Bytes)
	require.Equal(t, "empty", empty.Table)
	require.Zero(t, empty.Rows)
	require.Zero(t, empty.Bytes)
	require.Positive(t, empty.UpdatedUnix)
	require.EqualValues(t, 11, last.Rows)
	require.EqualValues(t, 112, last.Bytes)
	require.Empty(t, r.snapshot().Copies)
}

func TestMetricsTableProgress(t *testing.T) {
	ctx, r := testMetrics(t, "data")
	r.plan("data", 2)
	_, finishA := startTableCopy(ctx, "A")
	_, finishB := startTableCopy(ctx, "B")
	r.knownTableRows(24)
	require.Zero(t, r.snapshot().TotalRows)
	require.Equal(t, "A", r.snapshot().CurrentTable)
	finishA()
	require.Equal(t, "B", r.snapshot().CurrentTable)
	r.knownTableRows(31)
	finishB()
	s := r.snapshot()
	require.EqualValues(t, 55, s.TotalRows)
	require.Equal(t, 2, s.Done)
	require.Empty(t, s.CurrentTable)

	// Two physical copies from one source may be in flight at the same time.
	r.plan("data", 2)
	_, finishA = startTableCopy(ctx, "A")
	_, finishB = startTableCopy(ctx, "A")
	finishB()
	finishB()
	require.Equal(t, 1, r.snapshot().Done)
	require.Equal(t, "A", r.snapshot().CurrentTable)
	finishA()
	require.Equal(t, 2, r.snapshot().Done)

	// The sampler cannot truncate to the ten longest copies. Short copies
	// can still lead the other rankings or replace expired entries.
	r.plan("data", 30)
	for i := range 30 {
		_, end := startTableCopy(ctx, fmt.Sprint(i))
		end()
	}
	require.Len(t, r.snapshot().Copies, 30)
}

func TestMetricsEstimateRowBytes(t *testing.T) {
	row := []any{nil, "中", []byte{0, 1}, sql.RawBytes("a"), json.RawMessage("[]"), int8(1), uint16(1), int32(1), int64(1), false, time.Time{}, [16]byte{}}
	require.EqualValues(t, 3+2+1+2+1+2+4+8+1+8+16, EstimateRowBytes(row))
}

func TestMetricsFullCopyUsesOnlyAcknowledgedBatches(t *testing.T) {
	for _, scenario := range []string{"serial", "parallel", "partition", "failed", "empty", "schema_only", "cdc_snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, r := testMetrics(t, "data")
			m, reader, writer := newPartitionFlow(t, "Root")
			m.cfg.PageSize, m.cfg.IntraTableParallel = 10, 1
			switch scenario {
			case "parallel":
				m.cfg.IntraTableParallel = 2
			case "partition":
				reader.specs["Root"] = partitionFlowSpec()
				m.cfg.Content = "data_only"
				writer.counts["Root"] = map[string]int64{"Dst.Low": 3, "Dst.High": 7}
			case "failed":
				writer.copyErr = errors.New("rejected write")
			case "empty":
				reader.rows["Root"] = nil
			case "schema_only":
				m.cfg.Content = "schema_only"
			case "cdc_snapshot":
				m.cfg.MigrationPurpose = "cdc"
			}
			report := m.Run(ctx)
			require.Equal(t, scenario == "failed", report.HasFailures(), "%+v", report)
			s := r.snapshot()
			require.Equal(t, 1, s.Total)
			require.Equal(t, 1, s.Done)
			if scenario == "schema_only" {
				require.Empty(t, s.Copies)
			} else {
				require.Len(t, s.Copies, 1)
				require.Equal(t, "Root", s.Copies[0].Table)
				require.Equal(t, s.Rows, s.Copies[0].Rows)
				require.Equal(t, s.Bytes, s.Copies[0].Bytes)
			}
			if scenario == "failed" || scenario == "schema_only" || scenario == "empty" {
				require.Zero(t, s.Rows)
				require.Zero(t, s.Bytes)
			} else {
				require.EqualValues(t, 2, s.Rows)
				require.EqualValues(t, 16, s.Bytes)
				require.EqualValues(t, 2, s.TotalRows)
			}
		})
	}
}

func TestMetricsSpecializedWriters(t *testing.T) {
	for _, strategy := range []string{"stream", "range", "offset"} {
		t.Run("MySQL to Dameng batch "+strategy, func(t *testing.T) {
			ctx, metrics := testMetrics(t, "data")
			m, _, w := newFullScanTest(strategy, "MixedCase")
			m.cfg.DamengWriteStrategy = "batch"
			observed := &mysqlDMStrategyWriter{fullScanTestWriter: w, product: "dameng"}
			m.writer = observed
			require.NoError(t, m.migrateTableData(ctx, "MixedCase"))
			require.EqualValues(t, 3, observed.batches.Load())
			s := metrics.snapshot()
			require.EqualValues(t, 6, s.Rows)
			require.EqualValues(t, 48, s.Bytes)
			require.Len(t, s.Copies, 1)
			require.Equal(t, "MixedCase", s.Copies[0].Table)
			require.Equal(t, s.Bytes, s.Copies[0].Bytes)
		})
	}
	t.Run("PG to Oracle late failure then healthy table", func(t *testing.T) {
		ctx, metrics := testMetrics(t, "data")
		_, w, m := pgOracleFixture("ABroken", "ZHealthy")
		w.copyFailure, w.copyFailurePage = "ABROKEN", 2
		require.True(t, m.Run(ctx).HasFailures())
		s := metrics.snapshot()
		require.EqualValues(t, 3, s.Rows)
		require.Len(t, s.Copies, 2)
		require.Equal(t, "ABroken", s.Copies[0].Table)
		require.EqualValues(t, 1, s.Copies[0].Rows)
		require.EqualValues(t, 2, s.Copies[1].Rows)
		require.Equal(t, 2, s.Done)
		require.Equal(t, 2, s.Total)
		require.Zero(t, s.TotalRows)
	})
	t.Run("SQL Server to MySQL second page fails", func(t *testing.T) {
		ctx, metrics := testMetrics(t, "data")
		r, w, m := streamFixture()
		r.rows["Users"] = [][]any{{int64(1), "abc"}, {int64(2), "lost"}}
		w.failPage = 2
		require.True(t, m.Run(ctx).HasFailures())
		s := metrics.snapshot()
		require.EqualValues(t, 1, s.Rows)
		require.EqualValues(t, 11, s.Bytes)
		require.Len(t, s.Copies, 1)
		require.Equal(t, s.Bytes, s.Copies[0].Bytes)
	})
	t.Run("Dameng native", func(t *testing.T) {
		ctx, metrics := testMetrics(t, "data")
		m, _, _ := nativeTestMigrator(Config{Mode: "all", Content: "both", PageSize: 1})
		require.False(t, m.Run(ctx).HasFailures())
		s := metrics.snapshot()
		require.EqualValues(t, 2, s.Rows)
		require.EqualValues(t, 2, s.TotalRows)
		require.EqualValues(t, len("a\x00中")+len("Mixed CASE"), s.Bytes)
		require.Len(t, s.Copies, 1)
		require.Equal(t, s.Bytes, s.Copies[0].Bytes)
	})
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("Dameng native error after commit=%t", committed), func(t *testing.T) {
			ctx, metrics := testMetrics(t, "data")
			_, r, w := nativeTestMigrator(Config{})
			table := r.snapshot.Tables[0]
			table.CaptureRowID = true
			r.rows = [][]any{{int64(1), "rowid-1"}, {"中", "rowid-2"}}
			w.copyErr = errors.New("writer failed")
			if committed {
				w.copyErr = &target.DamengNativePostCommitError{Err: w.copyErr}
			}
			_, err := copyDamengNativeTable(ctx, r, w, table, "Dst", 1, nil)
			require.ErrorIs(t, err, w.copyErr)
			s := metrics.snapshot()
			if committed {
				require.EqualValues(t, 1, s.Rows)
				require.EqualValues(t, 8, s.Bytes)
			} else {
				require.Zero(t, s.Rows)
				require.Zero(t, s.Bytes)
			}
		})
	}
}

func TestMetricsMongoTotalAvailableBeforeFirstWrite(t *testing.T) {
	ctx, metrics := testMetrics(t, "data")
	m, reader, dst := mongoRunFixture("append")
	for _, name := range []string{"B", "C", "D"} {
		reader.tables = append(reader.tables, name)
		reader.rows[name] = [][]any{{3}}
	}
	var first MetricSnapshot
	dst.afterInsert = func(string) {
		if dst.inserts == 1 {
			first = metrics.snapshot()
		}
	}
	m.run(ctx)
	require.Equal(t, 4, first.Total)
	require.EqualValues(t, 5, first.TotalRows)
	require.Zero(t, first.Rows)
	require.EqualValues(t, 5, metrics.snapshot().Rows)
}

func TestMetricsMongoPublishedOnly(t *testing.T) {
	for _, test := range []struct {
		mode, scenario string
		rows           int64
	}{
		{"append", "ordered prefix", 1},
		{"overwrite", "rename failed", 0},
		{"overwrite", "verified rename", 2},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			ctx, metrics := testMetrics(t, "data")
			m, _, d := mongoRunFixture(test.mode)
			switch test.scenario {
			case "ordered prefix":
				d.shortAck = true
			case "rename failed":
				d.renameFailure = errors.New("denied")
			case "verified rename":
				d.renameReply = errors.New("lost reply")
			}
			m.run(ctx)
			s := metrics.snapshot()
			require.EqualValues(t, 2, s.TotalRows)
			require.Equal(t, test.rows, s.Rows)
			doc, err := m.plans[0].mapping.encode([]any{1})
			require.NoError(t, err)
			require.Equal(t, test.rows*int64(len(doc)), s.Bytes)
			require.Len(t, s.Copies, 1)
			require.Equal(t, s.Rows, s.Copies[0].Rows)
			require.Equal(t, s.Bytes, s.Copies[0].Bytes)
		})
	}
}
