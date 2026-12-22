package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func migrationDetailBytes(t *testing.T, jobID string, userID uint, role string, status int) *int64 {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("userID", userID)
	c.Set("role", role)
	c.Params = gin.Params{{Key: "jobID", Value: jobID}}
	GetDataMigrationJobDetail(c)
	require.Equal(t, status, w.Code, w.Body.String())
	var detail struct {
		Bytes *int64 `json:"estimated_transfer_bytes"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
	return detail.Bytes
}

func TestMigrationTransferBeforeDashboardFlush(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}, &store.MetricTotal{}, &store.MetricSample{}))
	var sampler metricSampler
	datamigrate.SetMetricsSink(sampler.collect)
	t.Cleanup(func() { datamigrate.SetMetricsSink(nil) })

	for _, tc := range []struct {
		name, status string
		bytes        int64
		startupError bool
		rowCounts    []datamigrate.TableRowCount
	}{
		{name: "success", status: "done", bytes: 1500000},
		{name: "row mismatch", status: "failed", bytes: 123, rowCounts: []datamigrate.TableRowCount{{Table: "orders", Src: 2, Dst: 1, Match: false}}},
		{name: "cancelled", status: "cancelled", bytes: 42},
		{name: "empty", status: "done"},
		{name: "startup error", status: "failed", startupError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &store.DataMigrationJob{JobID: tc.name, OwnerID: 1, Status: "running"}
			require.NoError(t, store.CreateDataMigrationJob(job))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, finish := datamigrate.TrackMetrics(ctx, job.JobID, job.OwnerID, "data")
			if tc.bytes > 0 {
				// Use the public commit hook to populate the shared task counter.
				datamigrate.MetricsFromContext(ctx).CDCCommit("orders", 1, tc.bytes)
			}
			if tc.startupError {
				startup := newMigrationStartup(ctx, &datamigrate.Job{LogCh: make(chan string, 2)}, job)
				started, ok := startup.begin("连接源数据库")
				require.True(t, ok)
				require.False(t, startup.finish("连接源数据库", started, errors.New("连接失败")))
			} else {
				if tc.status == "cancelled" {
					cancel()
				}
				finishDataMigration(ctx, job, datamigrate.MigrationReport{RowCounts: tc.rowCounts})
			}

			// The worker has finished, but no dashboard sample has reached SQLite yet.
			finish()
			saved, err := store.GetDataMigrationJob(job.JobID)
			require.NoError(t, err)
			require.Equal(t, tc.status, saved.Status)
			require.Equal(t, new(tc.bytes), saved.EstimatedTransferBytes)
			require.Equal(t, new(tc.bytes), migrationDetailBytes(t, job.JobID, 1, "user", http.StatusOK))

			sampler.flush()
			total, err := store.LoadTaskTransfer(1, false, job.JobID)
			require.NoError(t, err)
			require.NotNil(t, total)
			require.Equal(t, tc.bytes, total.Bytes)
		})
	}
}

func TestMigrationTransferLegacyDetails(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.MetricTotal{}))
	for _, job := range []store.DataMigrationJob{
		{JobID: "old", OwnerID: 1, Status: "done"},
		{JobID: "zero", OwnerID: 1, Status: "done"},
		{JobID: "missing", OwnerID: 1, Status: "done"},
		{JobID: "active", OwnerID: 1, Status: "running"},
		{JobID: "final", OwnerID: 1, Status: "done", EstimatedTransferBytes: new(int64(6000))},
	} {
		require.NoError(t, store.CreateDataMigrationJob(&job))
	}
	for _, id := range []string{"old", "active", "final"} {
		require.NoError(t, store.DB.Create(&store.MetricTotal{JobID: id, OwnerID: 1, ByteCount: 5000}).Error)
	}
	require.NoError(t, store.DB.Create(&store.MetricTotal{JobID: "zero", OwnerID: 1}).Error)
	require.Nil(t, migrationDetailBytes(t, "active", 1, "user", http.StatusOK))
	require.Equal(t, new(int64(6000)), migrationDetailBytes(t, "final", 1, "user", http.StatusOK))
	require.Equal(t, new(int64(5000)), migrationDetailBytes(t, "old", 1, "user", http.StatusOK))
	require.Equal(t, new(int64(5000)), migrationDetailBytes(t, "old", 2, "admin", http.StatusOK))
	require.Nil(t, migrationDetailBytes(t, "old", 2, "user", http.StatusNotFound))
	require.Equal(t, new(int64(0)), migrationDetailBytes(t, "zero", 1, "user", http.StatusOK))
	require.Nil(t, migrationDetailBytes(t, "missing", 1, "user", http.StatusOK))

	require.NoError(t, store.DB.Migrator().DropTable(&store.MetricTotal{}))
	require.Nil(t, migrationDetailBytes(t, "old", 1, "user", http.StatusOK))
}
