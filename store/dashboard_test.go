package store

import (
	"encoding/json"
	"fmt"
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

func TestDashboardMigrationWarningNeedsAttentionAndCountsAsFinished(t *testing.T) {
	setupTestDB(t)
	now := time.Now()
	require.NoError(t, CreateBatchMigration(&BatchMigration{OwnerID: 1, BatchID: "group", Total: 2, Status: "done", CreatedAt: now}))
	for _, job := range []DataMigrationJob{
		{JobID: "success", OwnerID: 1, BatchID: "group", Status: "done", CreatedAt: now},
		{JobID: "warned", OwnerID: 1, BatchID: "group", Status: "done", Outcome: "warning", CreatedAt: now},
		{JobID: "private", OwnerID: 2, Status: "done", Outcome: "warning", CreatedAt: now},
	} {
		require.NoError(t, CreateDataMigrationJob(&job))
	}
	d, err := LoadDashboard(1, false, now)
	require.NoError(t, err)
	require.EqualValues(t, 2, d.Today)
	require.Equal(t, map[string]int64{"completed": 1, "attention": 1}, d.TodayStatuses)
	require.Len(t, d.Attention, 1)
	require.Equal(t, "warned", d.Attention[0].JobID)
	require.Equal(t, "done", d.Attention[0].Status)
	require.Equal(t, "warning", d.Attention[0].Outcome)
	require.Len(t, d.Batches, 1)
	require.Equal(t, 2, d.Batches[0].Done)
	require.Zero(t, d.Batches[0].Failed)
	children, err := ListJobsByBatch("group")
	require.NoError(t, err)
	require.Len(t, children, 2)
	require.Equal(t, "warning", children[1].Outcome)
}

func TestDashboardIndependentCopyRankings(t *testing.T) {
	setupTestDB(t)
	now := time.Now().Truncate(time.Minute).Add(23 * time.Second)
	recent := now.Unix()
	job := MetricTotal{JobID: "batch-child", Kind: "data", OwnerID: 1, UpdatedUnix: recent}
	// More than one insert batch. Each ranking's first ten are disjoint.
	var copies []MetricCopy
	for i := range 110 {
		copies = append(copies, MetricCopy{
			CopyID: fmt.Sprintf("id-%03d", i), JobID: job.JobID, Kind: job.Kind, OwnerID: job.OwnerID,
			Table: fmt.Sprintf("table_%d", i), DurationMS: int64(i), UpdatedUnix: recent,
			Bytes: new(int64(109 - i)), Rows: new(int64((i + 55) % 110)),
		})
	}
	copies[109].UpdatedUnix = now.Add(-24 * time.Hour).Unix()
	other := MetricCopy{
		CopyID: "secret", JobID: "private", OwnerID: 2, Kind: "incremental", Table: "secret_table",
		DurationMS: 1000, Rows: new(int64(1000)), Bytes: new(int64(1000)), UpdatedUnix: recent,
	}
	require.NoError(t, SaveMetricUpdates([]MetricUpdate{
		{MetricTotal: job, Copies: copies},
		{MetricTotal: MetricTotal{JobID: other.JobID, OwnerID: other.OwnerID, Kind: other.Kind, UpdatedUnix: recent}, Copies: []MetricCopy{other}},
	}))
	d, err := LoadDashboard(1, false, now)
	require.NoError(t, err)
	require.Len(t, d.Slow, 10)
	require.Len(t, d.Largest, 10)
	require.Len(t, d.MostRows, 10)
	for i := range 10 {
		require.Equal(t, copies[109-i].CopyID, d.Slow[i].CopyID)
		require.Equal(t, copies[i].CopyID, d.Largest[i].CopyID)
		require.Equal(t, copies[54-i].CopyID, d.MostRows[i].CopyID)
	}
	require.Equal(t, DashboardCopy{
		CopyID: "id-000", JobID: job.JobID, Kind: job.Kind, Table: "table_0",
		DurationMS: 0, Rows: new(int64(55)), Bytes: new(int64(109)),
	}, d.Largest[0])
	global, err := LoadDashboard(1, true, now)
	require.NoError(t, err)
	for _, list := range [][]DashboardCopy{global.Slow, global.Largest, global.MostRows} {
		require.Equal(t, other.CopyID, list[0].CopyID)
	}
	// Expiration is per copy, to the second, even before physical cleanup.
	later := now.Add(time.Second)
	d, err = LoadDashboard(1, false, later)
	require.NoError(t, err)
	require.Len(t, d.Slow, 10)
	require.Equal(t, copies[108].CopyID, d.Slow[0].CopyID)
	require.Equal(t, copies[99].CopyID, d.Slow[9].CopyID)
	require.NoError(t, CompactMetrics(later))
	var n int64
	require.NoError(t, DB.Model(&MetricCopy{}).Where("owner_id = 1").Count(&n).Error)
	require.EqualValues(t, 109, n)
}

func TestDashboardCopySnapshotsAndCDC(t *testing.T) {
	setupTestDB(t)
	now := time.Now().Truncate(time.Second)
	job := MetricTotal{JobID: "cdc", Kind: "incremental", OwnerID: 6, UpdatedUnix: now.Unix()}
	first := MetricCopy{
		CopyID: "a", JobID: job.JobID, Kind: job.Kind, OwnerID: job.OwnerID,
		Table: "same", DurationMS: 10, Rows: new(int64(1)), Bytes: new(int64(10)), UpdatedUnix: now.Unix(),
	}
	second := first
	second.CopyID, second.Rows, second.Bytes = "b", new(int64(0)), new(int64(0))
	final := first
	final.Rows, final.Bytes, final.UpdatedUnix = new(int64(3)), new(int64(30)), now.Unix()+1
	require.NoError(t, SaveMetricUpdates([]MetricUpdate{
		{MetricTotal: job, Copies: []MetricCopy{second, first}},
		{MetricTotal: job, Copies: []MetricCopy{final}},
		{MetricTotal: job, Copies: []MetricCopy{first}},
	}))
	d, err := LoadDashboard(6, false, now.Add(time.Second))
	require.NoError(t, err)
	for _, list := range [][]DashboardCopy{d.Slow, d.Largest, d.MostRows} {
		require.Len(t, list, 2)
		require.Equal(t, "a", list[0].CopyID)
		require.Equal(t, "b", list[1].CopyID)
		require.Equal(t, final.Rows, list[0].Rows)
		require.Equal(t, final.Bytes, list[0].Bytes)
		require.Equal(t, second.Rows, list[1].Rows)
		require.Equal(t, second.Bytes, list[1].Bytes)
	}
	later := now.Add(25 * time.Hour)
	job.UpdatedUnix, job.RowCount, job.ByteCount = later.Unix(), 1, 9
	require.NoError(t, SaveMetricUpdates([]MetricUpdate{{MetricTotal: job}}))
	d, err = LoadDashboard(6, false, later)
	require.NoError(t, err)
	require.EqualValues(t, 9, d.Bytes)
	body, err := json.Marshal(d)
	require.NoError(t, err)
	for _, key := range []string{"slow", "largest", "most_rows"} {
		require.Contains(t, string(body), `"`+key+`":[]`)
	}
}

func TestDashboardUpgradeLegacySlowTables(t *testing.T) {
	cfg := &config.Config{SQLitePath: filepath.Join(t.TempDir(), "dashboard.sqlite")}
	require.NoError(t, InitWithError(cfg))
	t.Cleanup(func() { Close() })
	now := time.Now()
	old := MetricTotal{
		JobID: "legacy", OwnerID: 8, Kind: "incremental", RowCount: 15, ByteCount: 222,
		UpdatedUnix: now.Add(-time.Hour).Unix(), LongestMS: 45,
		SlowJSON: `[{"table":"t","duration_ms":45},{"table":"t","duration_ms":44}]`,
	}
	expired := old
	expired.JobID, expired.UpdatedUnix = "expired", now.Add(-25*time.Hour).Unix()
	broken := old
	broken.JobID, broken.SlowJSON = "broken", "["
	require.NoError(t, DB.Create(&[]MetricTotal{old, expired, broken}).Error)
	for range 2 {
		require.NoError(t, Close())
		require.NoError(t, InitWithError(cfg))
		d, err := LoadDashboard(8, false, now)
		require.NoError(t, err)
		require.EqualValues(t, 3*15, d.Rows)
		require.EqualValues(t, 3*222, d.Bytes)
		require.Len(t, d.Slow, 2)
		require.Empty(t, d.Largest)
		require.Empty(t, d.MostRows)
		require.NotEqual(t, d.Slow[0].CopyID, d.Slow[1].CopyID)
		require.Equal(t, old.JobID, d.Slow[0].JobID)
		require.EqualValues(t, 45, d.Slow[0].DurationMS)
		body, err := json.Marshal(d.Slow[0])
		require.NoError(t, err)
		require.Contains(t, string(body), `"bytes":null`)
		require.Contains(t, string(body), `"rows":null`)
	}
	later := now.Add(24 * time.Hour)
	require.NoError(t, CompactMetrics(later))
	require.NoError(t, SaveMetricUpdates([]MetricUpdate{{MetricTotal: MetricTotal{JobID: old.JobID, OwnerID: old.OwnerID, Kind: old.Kind, UpdatedUnix: later.Unix()}}}))
	require.NoError(t, Close())
	require.NoError(t, InitWithError(cfg))
	d, err := LoadDashboard(8, false, later)
	require.NoError(t, err)
	require.Empty(t, d.Slow)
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
