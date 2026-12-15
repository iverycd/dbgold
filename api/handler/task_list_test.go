package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/config"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func taskListRequest(handler gin.HandlerFunc, path string) *httptest.ResponseRecorder {
	router := gin.New()
	router.GET("/jobs", func(c *gin.Context) {
		c.Set("userID", uint(1))
		c.Set("role", "user")
		handler(c)
	})
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

func TestTaskListHandlersReturnPagesAndValidateQueries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store.Init(&config.Config{SQLitePath: ":memory:"})
	require.NoError(t, store.CreateDataMigrationJob(&store.DataMigrationJob{OwnerID: 1, JobID: "data-list", Status: "done"}))
	require.NoError(t, store.CreateIncrementalJob(&store.IncrementalMigrationJob{OwnerID: 1, JobID: "cdc-list", Status: "running"}))

	dataResponse := taskListRequest(ListDataMigrationJobs, "/jobs?page=1&page_size=20&status=done&origin=all")
	require.Equal(t, http.StatusOK, dataResponse.Code)
	var dataPage map[string]any
	require.NoError(t, json.Unmarshal(dataResponse.Body.Bytes(), &dataPage))
	require.EqualValues(t, 1, dataPage["total"])
	require.Len(t, dataPage["items"], 1)

	incrementalResponse := taskListRequest(ListIncremental, "/jobs?page=1&page_size=20&status=active")
	require.Equal(t, http.StatusOK, incrementalResponse.Code)
	var incrementalPage map[string]any
	require.NoError(t, json.Unmarshal(incrementalResponse.Body.Bytes(), &incrementalPage))
	require.EqualValues(t, 1, incrementalPage["total"])

	for _, path := range []string{
		"/jobs?page=0", "/jobs?page_size=25", "/jobs?status=unknown", "/jobs?origin=unknown",
	} {
		require.Equal(t, http.StatusBadRequest, taskListRequest(ListDataMigrationJobs, path).Code, path)
	}
	require.Equal(t, http.StatusBadRequest, taskListRequest(ListIncremental, "/jobs?status=running").Code)
}

func TestDataMigrationListSeparatesCompletionWarnings(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store.Init(&config.Config{SQLitePath: ":memory:"})
	t.Cleanup(func() { store.Close() })
	const summary = "2 个存储过程、3 个函数创建失败"
	for _, job := range []store.DataMigrationJob{
		{OwnerID: 1, JobID: "success", Status: "done"},
		{OwnerID: 1, JobID: "legacy", Status: "failed", Summary: summary},
		{OwnerID: 1, JobID: "warned", BatchID: "batch", Status: "done", Outcome: "warning", Summary: summary},
		{OwnerID: 2, JobID: "private", Status: "done", Outcome: "warning"},
	} {
		require.NoError(t, store.CreateDataMigrationJob(&job))
	}
	for _, tc := range []struct{ filter, jobID, status, outcome string }{
		{"warning", "warned", "done", "warning"},
		{"done", "success", "done", ""},
		{"failed", "legacy", "failed", ""},
	} {
		response := taskListRequest(ListDataMigrationJobs, "/jobs?status="+tc.filter)
		require.Equal(t, http.StatusOK, response.Code)
		var page store.PageResult[store.DataMigrationJobWithConn]
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
		require.EqualValues(t, 1, page.Total)
		require.Len(t, page.Items, 1)
		job := page.Items[0]
		require.Equal(t, tc.jobID, job.JobID)
		require.Equal(t, tc.status, job.Status)
		require.Equal(t, tc.outcome, job.Outcome)
		if tc.filter == "warning" {
			require.Equal(t, summary, job.Summary)
		}
	}
	require.Equal(t, http.StatusBadRequest, taskListRequest(ListIncremental, "/jobs?status=warning").Code)
}
