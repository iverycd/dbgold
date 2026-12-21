package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRestrictTableDropPreviewAndStart(t *testing.T) {
	for _, product := range source.PGFamilyProducts() {
		for _, tc := range []struct {
			mode, content string
			want          bool
		}{
			{"all", "", true}, {"exclude", "schema_only", true},
			{"include", "both", false}, {"all", "data_only", false},
		} {
			req := startDataMigrationRequest{MigrateMode: tc.mode, MigrateContent: tc.content, RestrictTableDrop: true}
			preview := req
			require.NoError(t, validateMigrationPreview(&preview, &store.Connection{DBType: "mysql"}, &store.Connection{DBType: product}))
			require.NoError(t, req.resolveMigrationOptions("mysql", product, false))
			require.Equal(t, tc.want, preview.RestrictTableDrop)
			require.Equal(t, tc.want, req.RestrictTableDrop)
		}
	}
	for _, pair := range [][2]string{{"postgres", "kingbase"}, {"mysql", "dameng"}, {"oracle", "gaussdb"}, {"mysql", "mysql"}} {
		req := startDataMigrationRequest{MigrateMode: "all", RestrictTableDrop: true}
		require.ErrorContains(t, req.resolveMigrationOptions(pair[0], pair[1], false), "非级联删表")
	}
}

func TestRestrictTableDropRequestsAndSavedJob(t *testing.T) {
	migrationHandlerTestDB(t)
	// A closed source port lets the worker finish without opening a business DB.
	src := &store.Connection{OwnerID: 7, Name: "src", DBType: "mysql", Host: "127.0.0.1", Port: 1, Database: "src"}
	dst := &store.Connection{OwnerID: 7, Name: "dst", DBType: "postgres", Host: "127.0.0.1", Port: 1, Database: "dst"}
	require.NoError(t, store.CreateConnection(src))
	require.NoError(t, store.CreateConnection(dst))
	post := func(handler gin.HandlerFunc, extra string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := fmt.Sprintf(`{"src_conn_id":%d,"dst_conn_id":%d,"migrate_mode":"all"%s}`, src.ID, dst.ID, extra)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Set("userID", uint(7))
		handler(c)
		return rec
	}
	const enabled = `,"restrict_table_drop":true`
	for _, handler := range []gin.HandlerFunc{PreflightDataMigration, StartDataMigration} {
		require.Equal(t, http.StatusBadRequest, post(handler, `,"restrict_table_drop":"true"`).Code)
		require.Equal(t, http.StatusBadRequest, post(handler, enabled+`,"view_names":["V"]`).Code)
		require.Equal(t, http.StatusBadRequest, post(handler, enabled+`,"migrate_objects":["indexes"],"table_names":["T"]`).Code)
	}
	require.Equal(t, http.StatusBadRequest, post(MigrateViews, enabled+`,"view_names":["V"]`).Code)
	require.Equal(t, http.StatusBadRequest, post(StartObjectMigration, enabled+`,"migrate_objects":["indexes"],"table_names":["T"]`).Code)
	for _, extra := range []string{"", enabled} {
		res := post(StartDataMigration, extra)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var response struct {
			JobID string `json:"job_id"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &response))
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(response.JobID) == nil }, 3*time.Second, 5*time.Millisecond)
		job, err := store.GetDataMigrationJobWithConn(response.JobID)
		require.NoError(t, err)
		require.Equal(t, extra == enabled, job.RestrictTableDrop)
		require.False(t, job.OverwriteExisting)
	}
}

func TestRestrictTableDropMixedBatch(t *testing.T) {
	parse := func(form string) batchOptions {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
		c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return parseBatchOptions(c)
	}
	_, err := parse("restrict_table_drop=bad").forPair("mysql", "gaussdb")
	require.ErrorContains(t, err, "restrict_table_drop")
	for _, form := range []string{"", "restrict_table_drop=false", "restrict_table_drop=true&migrate_content=data_only"} {
		row, err := parse(form).forPair("mysql", "postgres")
		require.NoError(t, err)
		require.False(t, row.RestrictTableDrop)
	}
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.BatchMigration{}))
	const batchID = "restrict-drop"
	require.NoError(t, store.CreateBatchMigration(&store.BatchMigration{OwnerID: 7, BatchID: batchID, Total: 2, Status: "running"}))
	row := batchRow{RowNum: 2, SrcDBType: "mysql", SrcHost: "127.0.0.1", SrcPort: 1, SrcDatabase: "app", DstDBType: "gaussdb", DstHost: "127.0.0.1", DstPort: 1, DstDatabase: "dst"}
	other := row
	other.RowNum, other.DstDBType = 3, "dameng"
	runBatch(batchID, 7, []batchRow{other, row}, parse("restrict_table_drop=true&migrate_content=schema_only"))
	jobs, err := store.ListJobsByBatch(batchID)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	require.False(t, jobs[0].RestrictTableDrop)
	require.True(t, jobs[1].RestrictTableDrop)
}

func TestRestrictTableDropRepairSnapshot(t *testing.T) {
	repairPersistenceDB(t)
	job, src, dst, manifest := repairPersistenceFixture(0)
	job.RestrictTableDrop, manifest.Config.RestrictTableDrop = true, true
	require.NoError(t, persistMigrationManifest(job, src, dst, manifest))
	b, err := store.GetMigrationRepairBinding(job.JobID)
	require.NoError(t, err)
	cfg, err := recoveryConfig(b)
	require.NoError(t, err)
	require.True(t, cfg.RestrictTableDrop)
}

func TestRestrictTableDropCannotChangeLegacyRepair(t *testing.T) {
	seedHandlerRepair(t)
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Where("job_id = ?", "job").
		Updates(map[string]any{"src_db_type": "mysql", "dst_db_type": "postgres"}).Error)
	require.NoError(t, store.DB.Model(&store.MigrationRepairBinding{}).Where("job_id = ?", "job").Update("legacy", true).Error)
	res := repairRequest(t, http.MethodPut, "/jobs/job/repairs/binding", `{"config":{"RestrictTableDrop":true}}`, 1, UpdateMigrationRepairBinding)
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Contains(t, res.Body.String(), "不能变更原任务的删表策略")
}
