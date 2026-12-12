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
