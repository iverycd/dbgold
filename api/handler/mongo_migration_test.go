package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestMongoCapabilitiesAndIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	GetSupportedPairs(c)
	var pairs []SupportedPair
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &pairs))
	types := []string{}
	for _, p := range pairs {
		require.NotEqual(t, "mongodb", p.Source)
		if p.Target != "mongodb" {
			continue
		}
		types = append(types, p.Source)
		require.False(t, p.SupportsViewMigration || p.SupportsFullSchema || p.SupportsCheckConstraints || p.SupportsTriggers)
		require.Error(t, validateObjectMigrationOptions(p.Source, p.Target, []string{"indexes"}))
		require.False(t, isSQLMigrationPair(p.Source, p.Target))
	}
	require.ElementsMatch(t, []string{"mysql", "oracle", "dameng", "oscar", "sqlserver", "postgres", "gaussdb", "seabox", "highgo", "vastbase", "gbase", "kingbase"}, types)
	dst := &store.Connection{DBType: "mongodb", Host: "localhost", Port: 27017, Database: "business"}
	_, err := buildDstWriter(dst, "", target.ConnPoolConfig{})
	require.Error(t, err)
	_, err = buildSrcReader(dst, "", source.ConnPoolConfig{})
	require.Error(t, err)
	src := &store.Connection{DBType: "mysql"}
	req := startDataMigrationRequest{MigrateMode: "all"}
	require.NoError(t, req.resolveMongoOptions(src, dst))
	require.Equal(t, "protect", req.MongoWriteMode)
	require.Equal(t, 1000, req.PageSize)
	require.Equal(t, 4, req.MaxParallel)
	require.Error(t, req.resolveMongoOptions(src, src))
	for _, r := range []startDataMigrationRequest{
		{MigrateMode: "include", TableFilter: ", "}, {MigrateMode: "exclude"}, {MigrateMode: "all", MongoWriteMode: "replace"},
		{MigrateMode: "exclude", TableFilter: "bad["}, {MigrateMode: "all", TableNames: []string{"limited"}},
		{MigrateMode: "all", ViewNames: []string{"some_view"}}, {MigrateMode: "all", MigrateObjects: []string{"indexes"}},
		{MigrateMode: "all", TargetSchema: "public"}, {MigrateMode: "all", OverwriteExisting: true},
		{MigrateMode: "all", MaxParallel: 33}, {MigrateMode: "all", PageSize: 100001},
		{MigrateMode: "all", ValidateData: true}, {MigrateMode: "all", LowerCaseNames: true}, {MigrateMode: "all", MigrateContent: "schema_only"},
	} {
		require.Error(t, r.resolveMongoOptions(src, dst))
	}
	br := &batchRow{SrcDBType: "mysql", DstDBType: "mongodb", SrcHost: "localhost", DstHost: "localhost", SrcDatabase: "a", DstDatabase: "b", SrcUsername: "u", DstUsername: "u", TargetSchema: "x"}
	validateBatchRow(br, "3306", "27017")
	require.False(t, br.Supported)
}

func setupMongoTaskTest(t *testing.T, src, dst *store.Connection) {
	t.Helper()
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}, &store.MigrationRepairLock{}))
	src.Name, src.OwnerID = "source", 7
	dst.Name, dst.OwnerID = "target", 7
	require.NoError(t, store.CreateConnection(src))
	require.NoError(t, store.CreateConnection(dst))
}

func requestMongoTask(t *testing.T, fn gin.HandlerFunc, req startDataMigrationRequest, status int) []byte {
	t.Helper()
	b, err := json.Marshal(req)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("userID", uint(7))
	c.Set("role", "user")
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
	c.Request.Header.Set("Content-Type", "application/json")
	fn(c)
	require.Equal(t, status, w.Code, w.Body.String())
	return w.Body.Bytes()
}

func runMongoHTTP(t *testing.T, req startDataMigrationRequest, want string) datamigrate.MigrationReport {
	t.Helper()
	var started struct {
		ID string `json:"job_id"`
	}
	require.NoError(t, json.Unmarshal(requestMongoTask(t, StartDataMigration, req, http.StatusOK), &started))
	require.NotEmpty(t, started.ID)
	require.Eventually(t, func() bool { return datamigrate.Registry.Get(started.ID) == nil }, time.Minute, 10*time.Millisecond)
	job, err := store.GetDataMigrationJob(started.ID)
	require.NoError(t, err)
	r, err := store.GetDataMigrationReport(started.ID)
	require.NoError(t, err)
	var report datamigrate.MigrationReport
	require.NoError(t, json.Unmarshal([]byte(r.ReportJSON), &report))
	require.NotNil(t, report.MongoPreflight)
	require.Equal(t, want, job.Status, r.ReportJSON)
	require.Equal(t, job.MongoWriteMode, report.MongoPreflight.WriteMode)
	require.Equal(t, want == "failed", report.HasFailures())
	require.Empty(t, job.RepairConfigJSON)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("userID", uint(7))
	c.Params = gin.Params{{Key: "jobID", Value: job.JobID}}
	ListMigrationRepairs(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
	return report
}

func TestMongoStartupFailureSavedAndPrivate(t *testing.T) {
	src := &store.Connection{DBType: "mysql", Host: "127.0.0.1", Port: 1, Database: "unused", Password: "secret_never_log"}
	dst := &store.Connection{DBType: "mongodb", Host: "localhost", Port: 27017, Database: "dbgold_target"}
	setupMongoTaskTest(t, src, dst)
	req := startDataMigrationRequest{SrcConnID: src.ID, DstConnID: dst.ID, MigrateMode: "all"}
	report := runMongoHTTP(t, req, "failed")
	require.Contains(t, report.MongoPreflight.Error, "连接源数据库失败")
	require.NotContains(t, report.MongoPreflight.Error, src.Password)
	req.MongoWriteMode = "bad"
	for _, fn := range []gin.HandlerFunc{PreflightDataMigration, StartDataMigration} {
		requestMongoTask(t, fn, req, http.StatusBadRequest)
	}
	require.NoError(t, store.DB.Model(dst).Update("owner_id", 88).Error)
	req.MongoWriteMode = "protect"
	requestMongoTask(t, PreflightDataMigration, req, http.StatusNotFound)
	requestMongoTask(t, StartDataMigration, req, http.StatusBadRequest)
	var count int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestMongoDestinationConfirmation(t *testing.T) {
	src := &store.Connection{DBType: "mysql"}
	dst := &store.Connection{DBType: "mongodb", Host: "localhost", Port: 27017, Database: "original", MongoReplicaSet: "rs0", MongoSeeds: "other:27017", MongoTLS: true}
	setupMongoTaskTest(t, src, dst)
	snapshot := mongoExpectedTarget{Host: "localhost", Port: 27017, Database: "original", MongoReplicaSet: "rs0", MongoSeeds: "other:27017", MongoTLS: true}
	req := startDataMigrationRequest{SrcConnID: src.ID, DstConnID: dst.ID, MigrateMode: "all", MongoWriteMode: "overwrite", MongoExpectedTarget: &snapshot}
	require.NoError(t, req.resolveMongoOptions(src, dst))
	for _, change := range []func(*mongoExpectedTarget){
		func(s *mongoExpectedTarget) { s.Database = "other" },
		func(s *mongoExpectedTarget) { s.Host = "other" },
		func(s *mongoExpectedTarget) { s.Port++ },
		func(s *mongoExpectedTarget) { s.MongoSeeds = "" },
		func(s *mongoExpectedTarget) { s.MongoReplicaSet = "rs1" },
		func(s *mongoExpectedTarget) { s.MongoTLS = false },
	} {
		stale := snapshot
		change(&stale)
		req.MongoExpectedTarget = &stale
		for _, fn := range []gin.HandlerFunc{PreflightDataMigration, StartDataMigration} {
			require.Contains(t, string(requestMongoTask(t, fn, req, http.StatusBadRequest)), "目标连接已变化")
		}
	}
	var count int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.Zero(t, count)
}
