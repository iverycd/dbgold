package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"dbgold/config"
	"github.com/stretchr/testify/require"
)

func TestDashboardScopedCountsAndSampling(t *testing.T) {
	setupTestDB(t)
	now := time.Now().Truncate(5 * time.Second)
	require.NoError(t, DB.Create(&BatchMigration{OwnerID: 1, BatchID: "group", Total: 4, Status: "running", CreatedAt: now}).Error)
	for _, j := range []DataMigrationJob{
		{JobID: "running", BatchID: "group", Status: "running", SrcDBType: "mysql", DstDBType: "postgres", OwnerID: 1, SrcConnName: "hidden-ip", DstConnUsername: "secret-user", CreatedAt: now},
		{JobID: "completed", BatchID: "group", Status: "done", OwnerID: 1, DstDBType: "mysql", CreatedAt: now},
		{JobID: "failed", BatchID: "group", Status: "failed", Summary: "sensitive SQL", OwnerID: 1, DstDBType: "mysql", CreatedAt: now},
		{JobID: "other-task", Status: "running", OwnerID: 2, DstDBType: "mysql", CreatedAt: now},
	} {
		require.NoError(t, DB.Create(&j).Error)
	}
	require.NoError(t, DB.Create(&IncrementalMigrationJob{JobID: "cdc", OwnerID: 1, Status: "catching_up", LagSeconds: 23, LastEventAt: &now, CreatedAt: now.Add(-48 * time.Hour)}).Error)
	require.NoError(t, DB.Create(&AnalysisJob{JobID: "test", OwnerID: 1, Status: "done", Outcome: "mismatch", Kind: "data-compare", ReportJSON: "secret-report", CreatedAt: now}).Error)
	require.NoError(t, DB.Create(&AnalysisJob{JobID: "test2", OwnerID: 1, Status: "running", Kind: "assessment", CreatedAt: now}).Error)
	var updates []MetricUpdate
	for i := 0; i < 2; i++ {
		updates = append(updates, MetricUpdate{MetricTotal: MetricTotal{JobID: "running", Kind: "data", OwnerID: 1, Stage: "data", UpdatedUnix: now.Unix() - int64(i*5), RowCount: 10, ByteCount: 50, LongestMS: 1024, SlowJSON: `[{"table":"users","duration_ms":1024}]`, TotalRows: 100, Done: 1, Total: 2}})
	}
	updates = append(updates, MetricUpdate{MetricTotal: MetricTotal{JobID: "other-task", OwnerID: 2, UpdatedUnix: now.Unix(), RowCount: 31, ByteCount: 77}})
	require.NoError(t, SaveMetricUpdates(updates))
	d, err := LoadDashboard(1, false, now)
	require.NoError(t, err)
	require.False(t, d.Global)
	require.EqualValues(t, 5, d.Today)
	require.EqualValues(t, 2, d.TodayStatuses["attention"])
	require.EqualValues(t, 2, d.Targets["mysql"])
	require.Len(t, d.Active, 3)
	require.Len(t, d.Attention, 2)
	require.Len(t, d.Slow, 1)
	require.Equal(t, "users", d.Slow[0].Table)
	require.Len(t, d.Batches, 1)
	require.Equal(t, DashboardBatch{BatchID: "group", Total: 4, Done: 2, Failed: 1, Status: "running", JobID: "running"}, d.Batches[0])
	require.EqualValues(t, 20, d.Rows)
	require.EqualValues(t, 100, d.Bytes)
	found := map[string]DashboardTask{}
	for _, j := range d.Active {
		found[j.JobID] = j
	}
	require.Equal(t, new(int64(23)), found["cdc"].LagSeconds)
	require.Equal(t, new(2.0), found["running"].RowsPerSec)
	require.Equal(t, new(int64(40)), found["running"].RemainingSeconds)
	body, _ := json.Marshal(d)
	for _, v := range []string{"hidden-ip", "secret-user", "other-task", "sensitive SQL", "secret-report"} {
		require.NotContains(t, string(body), v)
	}
	global, err := LoadDashboard(1, true, now)
	require.NoError(t, err)
	require.True(t, global.Global)
	require.EqualValues(t, 6, global.Today)
	require.EqualValues(t, 177, global.Bytes)
}

func TestDashboardRollupRestartAndRetention(t *testing.T) {
	cfg := &config.Config{SQLitePath: filepath.Join(t.TempDir(), "isolated.sqlite")}
	require.NoError(t, InitWithError(cfg))
	t.Cleanup(func() { Close() })
	now := time.Now().Truncate(time.Minute)
	require.NoError(t, DB.Create(&AnalysisJob{JobID: "a", OwnerID: 7, Kind: "assessment", Status: "running", ConfigJSON: "{}", ReportJSON: "secret"}).Error)
	for i, offset := range []time.Duration{-31 * 24 * time.Hour, -25 * time.Hour, -25*time.Hour + 5*time.Second, -time.Minute, -time.Minute} {
		require.NoError(t, SaveMetricUpdates([]MetricUpdate{{MetricTotal: MetricTotal{JobID: "a", OwnerID: 7, UpdatedUnix: now.Add(offset).Unix(), ByteCount: 200, RowCount: 20}, LagSeconds: new(int64(i))}}))
	}
	require.NoError(t, Close())
	require.NoError(t, InitWithError(cfg))
	job, err := GetAnalysisJob("assessment", "a", 7, false)
	require.NoError(t, err)
	require.Equal(t, "interrupted", job.Status)
	_, err = GetAnalysisJob("assessment", "a", 8, false)
	require.Error(t, err)
	page, err := QueryAnalysisJobs("assessment", 7, false, JobListFilter{Page: 1, PageSize: 20, Keyword: "a"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Empty(t, page.Items[0].ReportJSON)
	for i := 0; i < 2; i++ {
		require.NoError(t, CompactMetrics(now))
	}
	var samples []MetricSample
	require.NoError(t, DB.Order("bucket").Find(&samples).Error)
	require.Len(t, samples, 2)
	require.EqualValues(t, 60, samples[0].Seconds)
	require.EqualValues(t, 5, samples[1].Seconds)
	require.EqualValues(t, 400, samples[0].ByteDelta)
	require.EqualValues(t, 40, samples[1].RowDelta)
	pts, err := MetricTrend(7, false, "a", 0, now.Unix(), 60)
	require.NoError(t, err)
	require.Len(t, pts, 2)
	require.Equal(t, new(int64(2)), pts[0].LagSeconds)
	require.EqualValues(t, 400, pts[1].Bytes)
	missing, err := MetricTrend(8, false, "a", 0, now.Unix(), 60)
	require.NoError(t, err)
	require.Empty(t, missing)
	d, err := LoadDashboard(7, false, now)
	require.NoError(t, err)
	require.EqualValues(t, 1000, d.Bytes)
	own, err := LoadTaskTransfer(7, false, "a")
	require.NoError(t, err)
	require.Equal(t, &TaskTransfer{Rows: 100, Bytes: 1000}, own)
	hidden, err := LoadTaskTransfer(8, false, "a")
	require.NoError(t, err)
	require.Nil(t, hidden)
	global, err := LoadTaskTransfer(8, true, "a")
	require.NoError(t, err)
	require.Equal(t, own, global)
}
