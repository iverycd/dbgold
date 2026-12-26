package api

import (
	"dbgold/config"
	"dbgold/store"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRouterTest(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store.Init(&config.Config{SQLitePath: ":memory:"})
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>dbgold</html>"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log('ok')"), 0o644))
	r, err := NewRouterWithOptions(RouterOptions{StaticDir: dir})
	require.NoError(t, err)
	return r, dir
}

func TestHealthEndpoints(t *testing.T) {
	r, _ := setupRouterTest(t)
	for _, path := range []string{"/api/health/live", "/api/health/ready"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusOK, w.Code)
	}
}

func TestRepairVerificationRoutesAreRemoved(t *testing.T) {
	r, _ := setupRouterTest(t)
	executionRegistered := false
	for _, route := range r.Routes() {
		require.NotEqual(t, "/api/migration/data-migrate/:jobID/repairs/:objectID/verify", route.Path)
		require.NotEqual(t, "/api/migration/data-migrate/:jobID/repairs/:objectID/confirm-verification", route.Path)
		if route.Path == "/api/migration/data-migrate/:jobID/repairs/:objectID/execute" && route.Method == http.MethodPost {
			executionRegistered = true
		}
	}
	require.True(t, executionRegistered)
}

func TestTriggerPlanRoutesRequireAuthentication(t *testing.T) {
	r, _ := setupRouterTest(t)
	found := map[string]bool{}
	path := "/api/migration/data-migrate/:jobID/repairs/:objectID/trigger-plan"
	for _, route := range r.Routes() {
		if route.Path == path {
			found[route.Method] = true
		}
	}
	require.True(t, found[http.MethodPost])
	require.True(t, found[http.MethodPut])
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		response := httptest.NewRecorder()
		r.ServeHTTP(response, httptest.NewRequest(method, "/api/migration/data-migrate/job/repairs/trg/trigger-plan", nil))
		require.Equal(t, http.StatusUnauthorized, response.Code)
	}
}

func TestStaticSiteAndSPAFallback(t *testing.T) {
	r, _ := setupRouterTest(t)

	asset := httptest.NewRecorder()
	r.ServeHTTP(asset, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	assert.Equal(t, http.StatusOK, asset.Code)
	assert.Contains(t, asset.Header().Get("Cache-Control"), "immutable")

	spa := httptest.NewRecorder()
	r.ServeHTTP(spa, httptest.NewRequest(http.MethodGet, "/history/data/job-1", nil))
	assert.Equal(t, http.StatusOK, spa.Code)
	assert.Contains(t, spa.Body.String(), "dbgold")
	assert.Equal(t, "no-cache", spa.Header().Get("Cache-Control"))
	index := httptest.NewRecorder()
	r.ServeHTTP(index, httptest.NewRequest(http.MethodGet, "/index.html", nil))
	assert.Equal(t, "no-cache", index.Header().Get("Cache-Control"))

	missingAPI := httptest.NewRecorder()
	r.ServeHTTP(missingAPI, httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil))
	assert.Equal(t, http.StatusNotFound, missingAPI.Code)
	assert.NotContains(t, missingAPI.Body.String(), "<html>")
}

func TestStaticSiteCannotFollowLinkToConfig(t *testing.T) {
	r, web := setupRouterTest(t)
	config := filepath.Join(t.TempDir(), "dbgold.env")
	require.NoError(t, os.WriteFile(config, []byte("private configuration"), 0o600))
	if err := os.Symlink(config, filepath.Join(web, "config-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/config-link", nil))
	require.Equal(t, "<html>dbgold</html>", response.Body.String())
}

func TestAnalysisAndDashboardRequireAuthentication(t *testing.T) {
	r, _ := setupRouterTest(t)
	check := func(method, path string) {
		t.Helper()
		res := httptest.NewRecorder()
		r.ServeHTTP(res, httptest.NewRequest(method, "/api/"+path, nil))
		require.Equal(t, http.StatusUnauthorized, res.Code, "%s %s", method, path)
	}
	for _, path := range []string{"schema/compare/tables", "data-compare/tables", "data-compare/from-migration/job", "migration/dashboard", "migration/dashboard/trends"} {
		check(http.MethodGet, path)
	}
	for _, path := range []string{"data-compare/jobs", "assessment/jobs"} {
		for _, suffix := range []string{"", "/job", "/job/export"} {
			check(http.MethodGet, path+suffix)
		}
		for _, suffix := range []string{"", "/job/cancel", "/job/recheck"} {
			check(http.MethodPost, path+suffix)
		}
	}
	for _, suffix := range []string{"", "/job", "/job/tables/0", "/job/changes/id"} {
		check(http.MethodGet, "schema/compare/jobs"+suffix)
	}
	for _, suffix := range []string{"", "/job/cancel", "/job/recheck"} {
		check(http.MethodPost, "schema/compare/jobs"+suffix)
	}
}
