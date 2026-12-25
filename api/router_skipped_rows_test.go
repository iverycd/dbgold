package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSkippedRowsDownloadRequiresAuthentication(t *testing.T) {
	router, _ := setupRouterTest(t)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/migration/data-migrate/job/skipped-rows", nil))
	require.Equal(t, http.StatusUnauthorized, response.Code)
}
