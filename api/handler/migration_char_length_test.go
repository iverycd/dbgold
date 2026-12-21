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

func TestOracleCharLengthAssessmentAndPreview(t *testing.T) {
	src := &store.Connection{DBType: "oracle"}
	factor := 1.5
	for _, product := range source.PGFamilyProducts() {
		t.Run(product, func(t *testing.T) {
			dst := &store.Connection{DBType: product}
			cfg := assessmentConfig{
				SrcDatabase: "APP", TargetSchema: "dst", MigrateMode: "include", TableFilter: "T", MigrateContent: "schema_only",
				CharLengthMultiplier: &factor, ScaleFixedChar: true, ViewNames: []string{"V"},
			}
			raw, err := json.Marshal(cfg)
			require.NoError(t, err)
			var restored assessmentConfig
			require.NoError(t, json.Unmarshal(raw, &restored))
			req, err := restored.migrationPreview(src, dst)
			require.NoError(t, err)
			require.Equal(t, factor, *req.CharLengthMultiplier)
			require.True(t, req.ScaleFixedChar)
			require.Empty(t, req.ViewNames) // Supplemental assessment views remain separate.
			require.NoError(t, req.resolveMigrationOptions(src.DBType, dst.DBType, false))
			req.ViewNames = []string{"V"}
			require.Error(t, validateMigrationPreview(&req, src, dst))

			cfg.CharInLength = true
			_, err = cfg.migrationPreview(src, dst)
			require.Error(t, err)
		})
	}
}

func TestOracleCharLengthRequests(t *testing.T) {
	migrationHandlerTestDB(t)
	// A closed source port lets us check the saved task without accessing any user database.
	src := &store.Connection{OwnerID: 7, Name: "src", DBType: "oracle", Host: "127.0.0.1", Port: 1, Database: "src"}
	dst := &store.Connection{OwnerID: 7, Name: "dst", DBType: "gaussdb", Host: "127.0.0.1", Port: 1, Database: "dst"}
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
	for _, extra := range []string{
		`,"char_length_multiplier":0`, `,"char_length_multiplier":1.25`, `,"char_length_multiplier":10.1`,
		`,"char_length_multiplier":"4"`, `,"char_length_multiplier":4,"char_in_length":true`,
		`,"char_length_multiplier":1,"scale_fixed_char":true,"use_nvarchar2":true`,
		`,"char_length_multiplier":4,"migrate_content":"data_only"`,
		`,"char_length_multiplier":4,"migrate_objects":["indexes"],"table_names":["T"]`,
	} {
		for _, handler := range []gin.HandlerFunc{PreflightDataMigration, StartDataMigration} {
			res := post(handler, extra)
			require.Equal(t, http.StatusBadRequest, res.Code, extra)
		}
	}
	require.Equal(t, http.StatusBadRequest, post(MigrateViews, `,"char_length_multiplier":4,"view_names":["V"]`).Code)
	require.Equal(t, http.StatusBadRequest, post(StartObjectMigration, `,"scale_fixed_char":true,"migrate_objects":["indexes"],"table_names":["T"]`).Code)
	for _, tt := range []struct {
		extra  string
		factor float64
		fixed  bool
	}{
		{"", 1, false},
		{`,"char_length_multiplier":1,"char_in_length":true,"use_nvarchar2":true`, 1, false},
		{`,"char_length_multiplier":4.5,"scale_fixed_char":true`, 4.5, true},
	} {
		res := post(StartDataMigration, tt.extra)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var response struct {
			JobID string `json:"job_id"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &response))
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(response.JobID) == nil }, 3*time.Second, 5*time.Millisecond)
		job, err := store.GetDataMigrationJobWithConn(response.JobID)
		require.NoError(t, err)
		require.Equal(t, tt.factor, job.CharLengthMultiplier)
		require.Equal(t, tt.fixed, job.ScaleFixedChar)
	}
	jobs, err := store.ListDataMigrationJobs(7, false)
	require.NoError(t, err)
	require.Len(t, jobs, 3)
}

func TestOracleCharLengthBatchIsolation(t *testing.T) {
	parse := func(form string) batchOptions {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
		c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return parseBatchOptions(c)
	}
	for _, invalid := range []string{"", "bad", "null", "0", "0.9", "2.35", "11", "4&char_in_length=true", "4&use_nvarchar2=true", "4&scale_fixed_char=bad"} {
		_, err := parse("char_length_multiplier="+invalid).forPair("oracle", "gaussdb")
		require.Error(t, err, invalid)
		_, err = parse("char_length_multiplier="+invalid).forPair("mysql", "gaussdb")
		require.NoError(t, err)
	}
	opts := parse("char_length_multiplier=1.5&scale_fixed_char=true")
	for _, pair := range [][2]string{{"oracle", "mysql"}, {"postgres", "kingbase"}, {"mysql", "gaussdb"}, {"mysql", "mysql"}} {
		row, err := opts.forPair(pair[0], pair[1])
		require.NoError(t, err)
		require.Nil(t, row.CharLengthMultiplier)
		require.False(t, row.ScaleFixedChar)
		req := startDataMigrationRequest{CharLengthMultiplier: opts.CharLengthMultiplier}
		require.Error(t, req.resolveMigrationOptions(pair[0], pair[1], false))
	}
	for _, target := range source.PGFamilyProducts() {
		row, err := opts.forPair("oracle", target)
		require.NoError(t, err)
		require.Equal(t, 1.5, *row.CharLengthMultiplier)
		require.True(t, row.ScaleFixedChar)
	}
	opts.MigrateContent = "data_only"
	row, err := opts.forPair("oracle", "gaussdb")
	require.NoError(t, err)
	require.Nil(t, row.CharLengthMultiplier)
	require.False(t, row.ScaleFixedChar)
}

func TestOracleCharLengthMixedBatchJobs(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.BatchMigration{}))
	const batchID = "char-length"
	require.NoError(t, store.CreateBatchMigration(&store.BatchMigration{OwnerID: 7, BatchID: batchID, Total: 2, Status: "running"}))
	row := batchRow{RowNum: 2, SrcDBType: "oracle", SrcHost: "127.0.0.1", SrcPort: 1, SrcDatabase: "app", DstDBType: "gaussdb", DstHost: "127.0.0.1", DstPort: 1, DstDatabase: "dst"}
	other := row
	other.RowNum, other.SrcDBType = 3, "mysql"
	factor := 4.0
	runBatch(batchID, 7, []batchRow{row, other}, batchOptions{MigrateContent: "both", CharLengthMultiplier: &factor, ScaleFixedChar: true})
	jobs, err := store.ListJobsByBatch(batchID)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	require.Equal(t, factor, jobs[0].CharLengthMultiplier)
	require.True(t, jobs[0].ScaleFixedChar)
	require.Equal(t, 1.0, jobs[1].CharLengthMultiplier)
	require.False(t, jobs[1].ScaleFixedChar)
}

func TestOracleCharLengthRepairSnapshot(t *testing.T) {
	repairPersistenceDB(t)
	job, src, dst, manifest := repairPersistenceFixture(0)
	job.SrcDBType, src.DBType = "oracle", "oracle"
	manifest.Config.CharLengthMultiplier, manifest.Config.ScaleFixedChar = 2.5, true
	require.NoError(t, persistMigrationManifest(job, src, dst, manifest))
	b, err := store.GetMigrationRepairBinding(job.JobID)
	require.NoError(t, err)
	cfg, err := recoveryConfig(b)
	require.NoError(t, err)
	require.Equal(t, 2.5, cfg.CharLengthMultiplier)
	require.True(t, cfg.ScaleFixedChar)
}

func TestOracleCharLengthLegacyRepairCannotEnableScaling(t *testing.T) {
	seedHandlerRepair(t)
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Where("job_id = ?", "job").Updates(map[string]any{"src_db_type": "oracle", "dst_db_type": "gaussdb"}).Error)
	require.NoError(t, store.DB.Model(&store.MigrationRepairBinding{}).Where("job_id = ?", "job").Update("legacy", true).Error)
	for _, config := range []string{`{"CharLengthMultiplier":2.5}`, `{"ScaleFixedChar":true}`} {
		w := repairRequest(t, http.MethodPut, "/jobs/job/repairs/binding", `{"config":`+config+`}`, 1, UpdateMigrationRepairBinding)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "不能变更原任务的字符长度放大设置")
	}
}
