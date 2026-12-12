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
			defer r.table(fmt.Sprintf("t%d", i))()
			for range 10 {
				r.committed([][]any{{int64(1), "中", nil}})
				SampleMetrics()
			}
		})
	}
	group.Wait()
	r.BeginCDC()
	r.CDCProgress("catching_up", false, 0, time.Time{})
	require.Nil(t, r.snapshot().LagSeconds)
	r.CDCProgress("running", true, 0, time.Time{})
	caughtUp := r.snapshot()
	r.CDCProgress("cutting_over", false, 13, time.Now())
	require.Equal(t, "running", caughtUp.Stage)
	require.Zero(t, *caughtUp.LagSeconds)
	s := r.snapshot()
	require.Len(t, s.Slow, 10)
	s.Slow[0].Table = "changed"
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
	require.EqualValues(t, 13, *last.LagSeconds)
	require.NotEqual(t, "changed", last.Slow[0].Table)
	beforeResume := len(finals)
	_, resumed := TrackMetrics(t.Context(), t.Name(), 27, "incremental")
	finish() // stale callback cannot retire the resumed execution
	resumed()
	require.Len(t, finals, beforeResume+1)
	require.True(t, finals[beforeResume])
	require.Zero(t, snapshots[len(snapshots)-1].Rows)
	require.Nil(t, snapshots[len(snapshots)-1].LagSeconds)
}

func TestMetricsTableProgress(t *testing.T) {
	_, r := testMetrics(t, "data")
	r.plan("data", 2)
	finishA := r.table("A")
	finishB := r.table("B")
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
	finishA = r.table("A")
	finishB = r.table("A")
	finishB()
	finishB()
	require.Equal(t, 1, r.snapshot().Done)
	require.Equal(t, "A", r.snapshot().CurrentTable)
	finishA()
	require.Equal(t, 2, r.snapshot().Done)

	var top MetricSnapshot
	for i := range 30 {
		top.addSlow(fmt.Sprint(i), time.Duration((i*7)%30)*time.Second)
	}
	require.Len(t, top.Slow, 10)
	for i, entry := range top.Slow {
		require.EqualValues(t, (29-i)*1000, entry.DurationMS)
	}
}

func TestMetricsEstimateRowBytes(t *testing.T) {
	row := []any{nil, "中", []byte{0, 1}, sql.RawBytes("a"), json.RawMessage("[]"), int8(1), uint16(1), int32(1), int64(1), false, time.Time{}, [16]byte{}}
	require.EqualValues(t, 3+2+1+2+1+2+4+8+1+8+16, EstimateRowBytes(row))
}

func TestMetricsFullCopyUsesOnlyAcknowledgedBatches(t *testing.T) {
	for _, scenario := range []string{"serial", "parallel", "partition", "failed", "schema_only", "cdc_snapshot"} {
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
			if scenario == "failed" || scenario == "schema_only" {
				require.Zero(t, s.Rows)
				require.Zero(t, s.Bytes)
			} else {
				require.EqualValues(t, 2, s.Rows)
				require.EqualValues(t, 16, s.Bytes)
				require.EqualValues(t, 2, s.TotalRows)
				require.Len(t, s.Slow, 1)
				require.Equal(t, "Root", s.Slow[0].Table)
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
		})
	}
	t.Run("PG to Oracle late failure then healthy table", func(t *testing.T) {
		ctx, metrics := testMetrics(t, "data")
		_, w, m := pgOracleFixture("ABroken", "ZHealthy")
		w.copyFailure, w.copyFailurePage = "ABROKEN", 2
		require.True(t, m.Run(ctx).HasFailures())
		s := metrics.snapshot()
		require.EqualValues(t, 3, s.Rows)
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
	})
	t.Run("Dameng native", func(t *testing.T) {
		ctx, metrics := testMetrics(t, "data")
		m, _, _ := nativeTestMigrator(Config{Mode: "all", Content: "both", PageSize: 1})
		require.False(t, m.Run(ctx).HasFailures())
		s := metrics.snapshot()
		require.EqualValues(t, 2, s.Rows)
		require.EqualValues(t, 2, s.TotalRows)
		require.EqualValues(t, len("a\x00中")+len("Mixed CASE"), s.Bytes)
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
		})
	}
}
