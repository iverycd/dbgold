package handler

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Run only against a disposable PostgreSQL instance with separate postgres and
// pgfamily_target databases. Each run owns two newly created random schemas.
func TestPGFamilyMigrationAPIIntegration(t *testing.T) {
	port, err := strconv.Atoi(os.Getenv("DBGOLD_PGFAMILY_API_PORT"))
	if err != nil || port <= 0 || os.Getenv("DBGOLD_PGFAMILY_ALLOW_DDL") != "1" {
		t.Skip("需要临时 PostgreSQL、DBGOLD_PGFAMILY_API_PORT 和 DBGOLD_PGFAMILY_ALLOW_DDL=1")
	}
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}, &store.MigrationRepairBinding{}, &store.MigrationRepairObject{}, &store.MigrationRepairAttempt{}, &store.MigrationRecoveryPreview{}, &store.MigrationRepairLock{}))
	setup := func(database string) (*store.Connection, *sql.DB, string) {
		t.Helper()
		c := &store.Connection{Name: database, OwnerID: 7, DBType: "postgres", Host: "127.0.0.1", Port: port, Database: database, Username: "postgres", Password: os.Getenv("DBGOLD_PGFAMILY_API_PASSWORD")}
		db, err := sql.Open("postgres", buildDSN(c))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		schema := "api_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		_, err = db.Exec("CREATE SCHEMA " + schema)
		require.NoError(t, err)
		t.Cleanup(func() { _, e := db.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, e) })
		require.NoError(t, store.CreateConnection(c))
		return c, db, schema
	}
	src, r, s := setup("postgres")
	dst, w, d := setup("pgfamily_target")
	exec := func(q string) { t.Helper(); _, err := r.Exec(q); require.NoError(t, err) }
	exec(`CREATE TABLE ` + s + `."MixedTable" ("Id" int PRIMARY KEY, "Title" text NOT NULL)`)
	exec(`INSERT INTO ` + s + `."MixedTable" VALUES (1, 'Alpha'), (2, '中文')`)
	exec(`CREATE VIEW ` + s + `."OneView" AS SELECT "Title" FROM ` + s + `."MixedTable"`)
	exec(`CREATE VIEW ` + s + `."OtherView" AS SELECT 42 AS x`)

	request := func(fn gin.HandlerFunc, params gin.Params, query string, body map[string]any, out any) {
		t.Helper()
		method := http.MethodGet
		if body != nil {
			method = http.MethodPost
		}
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Params = params
		c.Set("userID", uint(7))
		c.Set("role", "user")
		c.Request = httptest.NewRequest(method, "/"+query, bytes.NewReader(payload))
		c.Request.Header.Set("Content-Type", "application/json")
		fn(c)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), out))
	}
	post := func(fn gin.HandlerFunc, opts map[string]any, out any) {
		t.Helper()
		opts["src_conn_id"], opts["dst_conn_id"] = src.ID, dst.ID
		opts["src_database"], opts["target_schema"] = s, d
		request(fn, nil, "", opts, out)
	}
	list := func(fn gin.HandlerFunc) []string {
		t.Helper()
		var names []string
		request(fn, gin.Params{{Key: "id", Value: fmt.Sprint(src.ID)}}, "?database="+s+"&target_type=postgres", nil, &names)
		return names
	}
	finish := func(fn gin.HandlerFunc, opts map[string]any) datamigrate.MigrationReport {
		t.Helper()
		var response struct {
			JobID string `json:"job_id"`
		}
		post(fn, opts, &response)
		require.NotEmpty(t, response.JobID)
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(response.JobID) == nil }, 20*time.Second, 20*time.Millisecond)
		id := gin.Params{{Key: "jobID", Value: response.JobID}}
		var details store.DataMigrationJob
		request(GetDataMigrationJobDetail, id, "", nil, &details)
		require.Equal(t, s, details.SourceSchema)
		require.Equal(t, d, details.DstSchema)
		require.Equal(t, src.Database, details.SourceDatabase)
		var report datamigrate.MigrationReport
		request(GetDataMigrationReport, id, "", nil, &report)
		require.NotNil(t, report.PGFamilyPreflight)
		require.True(t, report.PGFamilyPreflight.CanStart, "%+v", report.PGFamilyPreflight.Issues)
		require.Equal(t, "done", details.Status, "summary=%s report=%+v", details.Summary, report)
		return report
	}
	require.Equal(t, []string{"MixedTable"}, list(ListConnectionTables))
	require.ElementsMatch(t, []string{"OneView", "OtherView"}, list(ListConnectionViews))
	var pre datamigrate.PGFamilyPreflight
	post(PreflightDataMigration, map[string]any{"migrate_mode": "all"}, &pre)
	require.True(t, pre.Ready, "%+v", pre.Issues)
	var count int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.Zero(t, count)
	report := finish(StartDataMigration, map[string]any{"migrate_mode": "all", "validate_data": true})
	require.Equal(t, 1, report.Tables.Success)
	require.Equal(t, 1, report.Data.Success)
	require.Zero(t, report.Views.Total)
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var title string
	require.NoError(t, w.QueryRow(`SELECT "Title" FROM `+d+`."MixedTable" WHERE "Id"=2`).Scan(&title))
	require.Equal(t, "中文", title)
	exec(`CREATE FUNCTION ` + s + `."Calc"(integer,text) RETURNS text LANGUAGE sql AS $$ SELECT $1::text || $2 $$`)
	exec(`CREATE FUNCTION ` + s + `."Calc"(text) RETURNS text LANGUAGE sql AS $$ SELECT $1 $$`)
	require.ElementsMatch(t, []string{"Calc(integer, text)", "Calc(text)"}, list(ListConnectionRoutines))
	report = finish(StartObjectMigration, map[string]any{"migrate_objects": []string{"functions"}, "routine_names": []string{"Calc(integer, text)"}})
	require.NotNil(t, report.Functions)
	require.Equal(t, 1, report.Functions.Success)
	require.NoError(t, w.QueryRow(`SELECT `+d+`."Calc"(3, 'ok')`).Scan(&title))
	require.Equal(t, "3ok", title)
	require.NoError(t, w.QueryRow(`SELECT count(*) FROM pg_proc WHERE pronamespace=$1::regnamespace AND proname='Calc'`, d).Scan(&count))
	require.EqualValues(t, 1, count)
	report = finish(MigrateViews, map[string]any{"view_names": []string{"OneView"}})
	require.Equal(t, 1, report.Views.Success)
	require.NoError(t, w.QueryRow(`SELECT count(*) FROM `+d+`."OneView"`).Scan(&count))
	require.EqualValues(t, 2, count)
	require.NoError(t, w.QueryRow(`SELECT count(*) FROM pg_views WHERE schemaname=$1`, d).Scan(&count))
	require.EqualValues(t, 1, count)
}
