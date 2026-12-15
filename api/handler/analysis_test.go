package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dbgold/config"
	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupAnalysisDB(t *testing.T) {
	t.Helper()
	require.NoError(t, store.InitWithError(&config.Config{SQLitePath: filepath.Join(t.TempDir(), "analysis.db")}))
	t.Cleanup(func() { store.Close() })
}

func TestAnalysisLifecycleAndAuthorization(t *testing.T) {
	setupAnalysisDB(t)
	m := analysisModule{kind: "data-compare"}
	source, target := &store.Connection{Name: "a", Password: "not-in-report"}, &store.Connection{Name: "b"}
	started := make(chan struct{})
	m.prepare = func(raw json.RawMessage, owner uint, admin bool, parent *store.AnalysisJob) (analysisWork, error) {
		return analysisWork{Source: source, Target: target, Config: map[string]string{"scope": "all"}, Run: func(ctx context.Context, notify func(string, int, int)) (analysisResult, error) {
			notify("读取", 1, 3)
			close(started)
			<-ctx.Done()
			return analysisResult{}, ctx.Err()
		}}, nil
	}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		owner := uint(9)
		if c.GetHeader("role") == "owner" {
			owner = 3
		}
		c.Set("userID", owner)
		c.Set("role", c.GetHeader("role"))
		c.Next()
	})
	r.POST("/jobs", m.start)
	r.GET("/jobs/:jobID", m.detail)
	r.GET("/jobs", m.list)
	r.POST("/jobs/:jobID/cancel", m.cancel)
	r.POST("/jobs/:jobID/recheck", m.recheck)
	r.GET("/jobs/:jobID/export", m.export)
	request := func(method, path, role string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/jobs"+path, strings.NewReader("{}"))
		req.Header.Set("role", role)
		r.ServeHTTP(rec, req)
		return rec
	}
	res := request("POST", "", "owner")
	require.Equal(t, http.StatusAccepted, res.Code)
	var j store.AnalysisJob
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &j))
	path := "/" + j.JobID
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	for _, op := range []struct{ method, path string }{{"GET", ""}, {"POST", "/cancel"}, {"POST", "/recheck"}, {"GET", "/export"}} {
		require.Equal(t, 404, request(op.method, path+op.path, "user").Code)
	}
	require.NotContains(t, request("GET", "", "user").Body.String(), j.JobID)
	require.Contains(t, request("GET", "", "admin").Body.String(), j.JobID)
	require.NotContains(t, request("GET", "", "owner").Body.String(), "config")
	res = request("GET", path, "owner")
	require.Contains(t, res.Body.String(), `"config":{"scope":"all"}`)
	require.NotContains(t, res.Body.String(), source.Password)
	require.Contains(t, res.Body.String(), `"done":1`)
	require.Equal(t, 409, request("POST", path+"/recheck", "owner").Code)
	require.Equal(t, 200, request("POST", path+"/cancel", "admin").Code)
	require.Eventually(t, func() bool { _, ok := analysisJobs.Load(j.JobID); return !ok }, 3*time.Second, 10*time.Millisecond)
	require.Contains(t, request("GET", path, "owner").Body.String(), `"status":"cancelled"`)
	require.Equal(t, 409, request("GET", path+"/export", "owner").Code)
	source.Host = "changed-host"
	require.Equal(t, 409, request("POST", path+"/recheck", "owner").Code)
}

func TestAnalysisResultAndFailures(t *testing.T) {
	setupAnalysisDB(t)
	for _, tc := range []struct {
		id, status string
		fail       bool
	}{
		{"good", "done", false}, {"error", "failed", true}, {"panic", "failed", true},
	} {
		j := store.AnalysisJob{JobID: tc.id, OwnerID: 1, Status: "running", Kind: "assessment"}
		require.NoError(t, store.DB.Create(&j).Error)
		runAnalysis(context.Background(), tc.id, analysisWork{Source: &store.Connection{Password: "p+word"}, Run: func(ctx context.Context, notify func(string, int, int)) (analysisResult, error) {
			if tc.id == "panic" {
				panic("p+word")
			}
			if tc.fail {
				return analysisResult{}, errors.New("connect failed p+word and p%2Bword")
			}
			notify("final", 3, 3)
			return analysisResult{Outcome: "blocked", Report: []string{"issue"}}, nil
		}})
		got, e := store.GetAnalysisJob(j.Kind, j.JobID, 1, false)
		require.NoError(t, e)
		require.Equal(t, tc.status, got.Status)
		require.NotNil(t, got.FinishedAt)
		require.NotContains(t, got.Summary, "word")
		if !tc.fail {
			require.JSONEq(t, `["issue"]`, got.ReportJSON)
			require.Equal(t, "blocked", got.Outcome)
		}
	}
}

func TestDashboardSampleDeltaAndResume(t *testing.T) {
	setupAnalysisDB(t)
	var s metricSampler
	p := datamigrate.MetricSnapshot{JobID: "a", Kind: "incremental", OwnerID: 1, Rows: 5, Bytes: 10}
	s.collect(p, false)
	s.collect(p, false)
	p.Rows, p.Bytes = 7, 22
	s.collect(p, true)
	s.flush()
	p.Rows, p.Bytes = 2, 3
	s.collect(p, true)
	s.flush()
	d, err := store.LoadDashboard(1, false, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 9, d.Rows)
	require.EqualValues(t, 25, d.Bytes)
}

func TestDashboardCopySamplesAndResponse(t *testing.T) {
	setupAnalysisDB(t)
	var s metricSampler
	now := time.Now().Unix()
	p := datamigrate.MetricSnapshot{JobID: "job", Kind: "incremental", OwnerID: 1, Stage: "data",
		Rows: 1, Bytes: 12, Copies: []datamigrate.TableCopy{
			{CopyID: "a", Table: "orders", Rows: 1, Bytes: 12, DurationMS: 500, UpdatedUnix: now - 1},
		}}
	s.collect(p, false)
	s.flush()
	request := func(user uint) store.Dashboard {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("userID", user)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/migration/dashboard", nil)
		GetMigrationDashboard(c)
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), "owner_id")
		var d store.Dashboard
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
		return d
	}
	d := request(1)
	require.Len(t, d.Slow, 1)
	require.Equal(t, new(int64(1)), d.Slow[0].Rows)
	p.Rows, p.Bytes = 5, 48
	p.Copies = []datamigrate.TableCopy{
		{CopyID: "a", Table: "orders", Rows: 2, Bytes: 42, DurationMS: 700, UpdatedUnix: now},
		{CopyID: "b", Table: "items", Rows: 3, Bytes: 6, DurationMS: 80, UpdatedUnix: now},
		{CopyID: "expired", Table: "old", DurationMS: 9000, UpdatedUnix: now - 86401},
	}
	s.collect(p, false)
	p.Stage, p.Rows, p.Bytes, p.Copies = "running", 8, 90, nil
	s.collect(p, true)
	s.flush()
	d = request(1)
	require.EqualValues(t, 8, d.Rows)
	require.EqualValues(t, 90, d.Bytes)
	require.Len(t, d.Slow, 2)
	require.Len(t, d.Largest, 2)
	require.Len(t, d.MostRows, 2)
	require.Equal(t, store.DashboardCopy{CopyID: "a", JobID: "job", Kind: "incremental", Table: "orders",
		DurationMS: 700, Rows: new(int64(2)), Bytes: new(int64(42))}, d.Slow[0])
	require.Equal(t, d.Slow[0], d.Largest[0])
	require.Equal(t, "items", d.MostRows[0].Table)
	hidden := request(2)
	require.Empty(t, hidden.Slow)
	require.Empty(t, hidden.Largest)
	require.Empty(t, hidden.MostRows)
}

func TestDashboardRetryKeepsLatestTableReadingAndTaskDeltas(t *testing.T) {
	updates := []store.MetricUpdate{
		{MetricTotal: store.MetricTotal{RowCount: 3}, Copies: []store.MetricCopy{{CopyID: "a"}, {CopyID: "b", Rows: new(int64(2))}}},
		{MetricTotal: store.MetricTotal{RowCount: 5}, Copies: []store.MetricCopy{{CopyID: "b", Rows: new(int64(7))}, {CopyID: "c"}}},
	}
	require.Equal(t, 1, compactCopyRetries(updates, 2))
	require.Empty(t, updates[0].Copies)
	require.EqualValues(t, 3, updates[0].RowCount)
	require.Len(t, updates[1].Copies, 2)
	require.Equal(t, new(int64(7)), updates[1].Copies[0].Rows)
	require.EqualValues(t, 5, updates[1].RowCount)
}

func TestDashboardTrendRanges(t *testing.T) {
	setupAnalysisDB(t)
	now := time.Now().Unix()
	require.NoError(t, store.SaveMetricUpdates([]store.MetricUpdate{
		{MetricTotal: store.MetricTotal{JobID: "a", OwnerID: 1, UpdatedUnix: now - 360, RowCount: 10}},
		{MetricTotal: store.MetricTotal{JobID: "a", OwnerID: 1, UpdatedUnix: now - 120, RowCount: 20}},
		{MetricTotal: store.MetricTotal{JobID: "a", OwnerID: 1, UpdatedUnix: now - 20, RowCount: 30}},
		{MetricTotal: store.MetricTotal{JobID: "b", OwnerID: 1, UpdatedUnix: now - 20, RowCount: 40}},
		{MetricTotal: store.MetricTotal{JobID: "c", OwnerID: 2, UpdatedUnix: now - 20, RowCount: 50}},
	}))
	request := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("userID", uint(1))
		c.Request = httptest.NewRequest(http.MethodGet, "/migration/dashboard/trends"+query, nil)
		GetMigrationTrends(c)
		return rec
	}
	for _, tc := range []struct {
		query   string
		seconds int64
		step    int64
		rows    []int64
	}{
		{"?range=1m", 60, 5, []int64{70}},
		{"?range=5m", 300, 5, []int64{20, 70}},
		{"?range=5m&job_id=a", 300, 5, []int64{20, 30}},
		{"", 3600, 5, []int64{10, 20, 70}},
		{"?range=1h", 3600, 5, []int64{10, 20, 70}},
		{"?range=24h", 86400, 60, []int64{10, 20, 70}},
		{"?range=7d&job_id=b", 7 * 86400, 600, []int64{40}},
		{"?range=30d&job_id=c", 30 * 86400, 3600, nil},
	} {
		res := request(tc.query)
		require.Equal(t, http.StatusOK, res.Code, tc.query)
		var trend struct {
			From, To, Step int64
			Points         []store.MetricPoint
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &trend))
		require.Equal(t, tc.seconds, trend.To-trend.From, tc.query)
		require.Equal(t, tc.step, trend.Step, tc.query)
		require.Len(t, trend.Points, len(tc.rows), tc.query)
		for i, rows := range tc.rows {
			require.Equal(t, rows, trend.Points[i].Rows, tc.query)
		}
	}
	res := request("?range=2m")
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Contains(t, res.Body.String(), "1m、5m")
}
