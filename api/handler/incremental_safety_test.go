package handler

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dbgold/config"
	"dbgold/datamigrate/cdc"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestIncrementalPositionSelection(t *testing.T) {
	const valid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-23"
	for _, tc := range []struct {
		mode, gtid, file string
		pos              uint32
		want             string
	}{
		{"gtid", valid, "", 0, "gtid"}, {"", valid, "", 0, "gtid"}, {"auto", "", "bin.1", 4, "file"},
		{"unknown", valid, "", 0, ""}, {"file", valid, "", 0, ""}, {"gtid", "", "bin.1", 4, ""}, {"file", "", "bin.1", 3, ""},
		{"gtid", valid, "bin.1", 4, ""}, {"", "invalid", "", 0, ""}, {"", valid, "bin.1", 0, ""}, {"", "", "", 0, ""},
	} {
		req := incrementalRequest{StartMode: "incremental_only", PositionMode: tc.mode, StartGTID: tc.gtid, StartFile: tc.file, StartPosition: tc.pos}
		err := normalizeIncrementalStart(&req)
		if tc.want == "" {
			require.Error(t, err, "%+v", tc)
		} else {
			require.NoError(t, err)
			require.Equal(t, tc.want, req.PositionMode)
		}
	}
	req := incrementalRequest{StartMode: "full_then_cdc", PositionMode: "file", StartGTID: valid, StartFile: "bin.1", StartPosition: 4}
	require.NoError(t, normalizeIncrementalStart(&req))
	require.Equal(t, incrementalRequest{StartMode: "full_then_cdc", PositionMode: "auto"}, req)
}

func TestCutoverRejectsStaleDialogAndRestart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store.Init(&config.Config{SQLitePath: ":memory:"})
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("userID", uint(1)); c.Set("role", "user") })
	router.POST("/:jobID/stop", StopIncremental)
	router.POST("/:jobID/cancel", CancelIncrementalCutover)
	router.POST("/:jobID/prepare", PrepareIncrementalCutover)
	j := &store.IncrementalMigrationJob{JobID: "live", OwnerID: 1, LocatorStrategyVersion: 1, Status: "ready_to_cutover", CutoverScope: "tables", CutoverRound: "round2", ValidationState: "passed", ContentValidationState: "passed"}
	require.NoError(t, store.CreateIncrementalJob(j))
	for _, action := range []string{"stop", "cancel", "prepare"} {
		data := `{"cutover_round":"round1"}`
		expected := 409
		if action == "prepare" {
			data = `{"cutover_scope":"some"}`
			expected = 400
		}
		req := httptest.NewRequest("POST", "/live/"+action, strings.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, expected, w.Code, w.Body.String())
	}
	fresh, err := store.GetIncrementalJob("live")
	require.NoError(t, err)
	require.Equal(t, "ready_to_cutover", fresh.Status)
	stale := *fresh
	stale.CutoverRound = "round1"
	ok, err := store.UpdateCutoverRound(&stale, []string{fresh.Status}, clearCutover("running", "running", ""))
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, store.PauseInterruptedIncrementalJobs())
	fresh, err = store.GetIncrementalJob("live")
	require.NoError(t, err)
	require.Equal(t, "cutover_blocked", fresh.Status)
	require.NotEqual(t, "passed", fresh.ValidationState)
}

func TestExpireIncrementalProbe(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-3 * time.Second)
	stale := now.Add(-16 * time.Second)
	for _, test := range []struct {
		last   *time.Time
		status string
		want   bool
	}{
		{nil, "running", false}, {&fresh, "running", true}, {&stale, "running", false}, {&fresh, "reconnecting", false}, {&fresh, "paused_manual", false},
	} {
		j := store.IncrementalMigrationJob{CaughtUp: true, LastProbeAt: test.last, Status: test.status}
		expireIncrementalProbe(&j, now)
		require.Equal(t, test.want, j.CaughtUp)
		if !test.want {
			require.EqualValues(t, -1, j.LagSeconds)
		}
	}
}

func TestIncrementalPauseAlreadyRemovedDoesNotStick(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store.Init(&config.Config{SQLitePath: ":memory:"})
	require.NoError(t, store.CreateIncrementalJob(&store.IncrementalMigrationJob{JobID: "stale", OwnerID: 1, Status: "running", Phase: "running", StartMode: "incremental_only"}))
	router := gin.New()
	router.POST("/:jobID/pause", func(c *gin.Context) { c.Set("userID", uint(1)); c.Set("role", "user"); PauseIncremental(c) })
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("POST", "/stale/pause", nil))
	require.Equal(t, 409, w.Code)
	j, err := store.GetIncrementalJob("stale")
	require.NoError(t, err)
	require.Equal(t, "running", j.Status)
}

func TestIncrementalDDLAcknowledgementBindsEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store.Init(&config.Config{SQLitePath: ":memory:"})
	require.NoError(t, store.CreateIncrementalJob(&store.IncrementalMigrationJob{JobID: "ddl", OwnerID: 1, Status: "paused_ddl", SourceSchemaVersion: 1, BlockingDDL: "TRUNCATE TABLE orders", BlockingFile: "mysql.02", BlockingPos: 300}))
	router := gin.New()
	router.POST("/:jobID/ack", func(c *gin.Context) { c.Set("userID", uint(1)); c.Set("role", "user"); AckIncrementalDDL(c) })
	for _, body := range []string{`{}`, `{"boundary":{"file":"mysql.01","position":300},"data_reviewed":true}`, `{"boundary":{"file":"mysql.02","position":300}}`} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("POST", "/ddl/ack", strings.NewReader(body)))
		require.Equal(t, 409, w.Code, w.Body.String())
	}
	j, err := store.GetIncrementalJob("ddl")
	require.NoError(t, err)
	require.Equal(t, "paused_ddl", j.Status)
}

func TestCutoverPreviewBoundToDependenciesAndMode(t *testing.T) {
	j := &store.IncrementalMigrationJob{JobID: "one", CutoverScope: "tables", ManifestHash: "manifest"}
	cfg := cdc.Config{SourceUUID: "source", TableNames: []string{"orders"}}
	parents := []string{"other.parent"}
	preview := cutoverScopeHash(j, cfg, parents)
	require.Equal(t, preview, cutoverScopeHash(j, cfg, parents))
	require.NotEqual(t, preview, cutoverScopeHash(j, cfg, []string{"other.parent2"}))
	j.CutoverScope = "instance"
	require.NotEqual(t, preview, cutoverScopeHash(j, cfg, parents))
	j.CutoverScope = "tables"
	j.JobID = "two"
	require.NotEqual(t, preview, cutoverScopeHash(j, cfg, parents))
}

func TestRestartInvalidatesExplicitConfirmationOnly(t *testing.T) {
	store.Init(&config.Config{SQLitePath: ":memory:"})
	for _, id := range []string{"explicit", "legacy"} {
		j := &store.IncrementalMigrationJob{JobID: id, LocatorStrategyVersion: 1, Status: "ready_with_warnings", CutoverScope: "instance", ValidationState: "passed"}
		if id == "explicit" {
			j.CutoverRound = "round"
		}
		require.NoError(t, store.CreateIncrementalJob(j))
	}
	require.NoError(t, store.PauseInterruptedIncrementalJobs())
	fresh, err := store.GetIncrementalJob("explicit")
	require.NoError(t, err)
	require.Equal(t, "cutover_blocked", fresh.Status)
	require.Equal(t, "interrupted", fresh.ValidationState)
	legacy, err := store.GetIncrementalJob("legacy")
	require.NoError(t, err)
	require.Equal(t, "ready_with_warnings", legacy.Status)
}

func TestCutoverContentWaiverRequiresReason(t *testing.T) {
	store.Init(&config.Config{SQLitePath: ":memory:"})
	require.NoError(t, store.CreateIncrementalJob(&store.IncrementalMigrationJob{
		JobID: "waiver", OwnerID: 1, Status: "ready_with_warnings", CutoverRound: "round",
		ValidationState: "passed", ContentValidationState: contentValidationNeedsAcknowledgment,
	}))
	router := gin.New()
	router.POST("/:jobID", func(c *gin.Context) { c.Set("userID", uint(1)); c.Set("role", "user"); StopIncremental(c) })
	for _, reason := range []string{"  ", strings.Repeat("字", 501)} {
		w := httptest.NewRecorder()
		body := `{"cutover_round":"round","acknowledge_content_validation":true,"content_validation_waiver_reason":"` + reason + `"}`
		router.ServeHTTP(w, httptest.NewRequest("POST", "/waiver", strings.NewReader(body)))
		require.Equal(t, 409, w.Code)
		require.Contains(t, w.Body.String(), "豁免原因")
	}
	j, err := store.GetIncrementalJob("waiver")
	require.NoError(t, err)
	require.Nil(t, j.ContentValidationWaivedAt)
	require.Empty(t, j.ContentValidationWaiverReason)
}
