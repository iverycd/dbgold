package handler

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Disposable PostgreSQL only. The four catalogs deliberately have the same
// schema and table names, so a fallback to the saved catalog would appear valid.
func TestAssessmentScopeIntegration(t *testing.T) {
	port, err := strconv.Atoi(os.Getenv("DBGOLD_PGFAMILY_API_PORT"))
	if err != nil || port <= 0 || os.Getenv("DBGOLD_PGFAMILY_ALLOW_DDL") != "1" || os.Getenv("DBGOLD_ASSESSMENT_SCOPE_INTEGRATION") != "1" {
		t.Skip("需要隔离 PostgreSQL 和显式开启 DBGOLD_ASSESSMENT_SCOPE_INTEGRATION=1")
	}
	a := newAssessmentClient(t)
	a.router.GET("/schemas/:id", ListConnectionSchemas)
	a.router.GET("/views/:id", ListConnectionViews)
	a.router.GET("/tables/:id", ListConnectionTables)
	a.router.POST("/check", PreflightDataMigration)
	a.router.POST("/start", StartDataMigration)
	a.router.POST("/views", MigrateViews)
	saved := &store.Connection{Name: "shared", OwnerID: 3, DBType: "postgres", Host: "127.0.0.1", Port: port, Database: "postgres", Username: "postgres", Password: os.Getenv("DBGOLD_PGFAMILY_API_PASSWORD")}
	require.NoError(t, store.CreateConnection(saved))
	id := strconv.Itoa(int(saved.ID))
	schema := "scope_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	exec := func(db *sql.DB, q string) {
		t.Helper()
		_, err := db.Exec(q)
		require.NoError(t, err)
	}
	const source, assessed, final = "dbgold_source", "dbgold_assessed", "dbgold_final"
	dbs := map[string]*sql.DB{}
	for _, catalog := range []string{saved.Database, source, assessed, final} {
		conn := *saved
		conn.Database = catalog
		db, err := sql.Open("postgres", buildDSN(&conn))
		require.NoError(t, err)
		dbs[catalog] = db
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		exec(db, "CREATE SCHEMA "+schema)
		t.Cleanup(func() { exec(db, "DROP SCHEMA "+schema+" CASCADE") })
		exec(db, "CREATE TABLE "+schema+".orders (id integer PRIMARY KEY, marker text NOT NULL)")
		if catalog == source {
			exec(db, "INSERT INTO "+schema+".orders VALUES (1,'first'),(2,'second'),(3,'third')")
			exec(db, "CREATE VIEW "+schema+".chosen AS SELECT marker FROM "+schema+".orders")
			exec(db, "CREATE VIEW "+schema+".ignored AS SELECT 42 AS id")
		} else {
			exec(db, "INSERT INTO "+schema+".orders VALUES (99, 'baseline')")
		}
	}
	request := func(path string, body any, status int, out any) {
		t.Helper()
		method := http.MethodGet
		if body != nil {
			method = http.MethodPost
		}
		data, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("role", "user")
		w := httptest.NewRecorder()
		a.router.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
	}
	var names []string
	request("/schemas/"+id+"?catalog="+source, nil, 200, &names)
	require.Contains(t, names, schema)
	objectQuery := id + "?database=" + schema + "&catalog=" + source
	request("/tables/"+objectQuery, nil, 200, &names)
	require.Equal(t, []string{"orders"}, names)
	request("/views/"+objectQuery, nil, 200, &names)
	require.ElementsMatch(t, []string{"chosen", "ignored"}, names)
	scope := migrationSelection{
		SourceCatalog: source, TargetCatalog: assessed, SourceSchema: schema, TargetSchema: schema,
		SourceDefaultCatalog: saved.Database, TargetDefaultCatalog: saved.Database,
	}
	cfg := assessmentConfig{
		Scope: &scope, SrcConnID: saved.ID, DstConnID: saved.ID, SrcDatabase: schema, TargetSchema: schema,
		MigrateContent: "data_only", MigrateMode: "include", TableFilter: "orders", ViewNames: []string{"chosen"},
	}
	type job struct {
		ID string `json:"job_id"`
	}
	assess := func(path string, body any) *store.AnalysisJob {
		t.Helper()
		var resp job
		request("/api/assessment/jobs"+path, body, 202, &resp)
		require.NotEmpty(t, resp.ID)
		require.Eventually(t, func() bool { _, ok := analysisJobs.Load(resp.ID); return !ok }, 20*time.Second, 20*time.Millisecond)
		j, err := store.GetAnalysisJob("assessment", resp.ID, 3, false)
		require.NoError(t, err)
		require.Equal(t, "done", j.Status, j.Summary)
		require.Contains(t, j.ReportJSON, "orders")
		return j
	}
	first := assess("", cfg)
	require.NotContains(t, first.ReportJSON, "ignored")
	var handoff struct {
		Config assessmentConfig `json:"config"`
	}
	request("/api/assessment/jobs/"+first.JobID+"?for_migration=true", nil, 200, &handoff)
	require.Equal(t, assessed, handoff.Config.Scope.TargetCatalog)
	require.Equal(t, source, handoff.Config.Scope.SourceCatalog)
	require.Equal(t, []string{"chosen"}, handoff.Config.ViewNames)
	handoff.Config.Scope.TargetCatalog = final
	opts := startDataMigrationRequest{
		Scope: handoff.Config.Scope, SrcConnID: saved.ID, DstConnID: saved.ID, SrcDatabase: schema, TargetSchema: schema,
		MigrateContent: "data_only", MigrateMode: "include", TableFilter: "orders", ValidateData: true,
	}
	var pre datamigrate.PGFamilyPreflight
	request("/check", opts, 200, &pre)
	require.True(t, pre.CanStart, "%+v", pre.Issues)
	countJobs := func(want int64) {
		t.Helper()
		var count int64
		require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
		require.Equal(t, want, count)
	}
	countJobs(0)
	migrate := func(path string, body any) *store.DataMigrationJob {
		t.Helper()
		var resp job
		request(path, body, 200, &resp)
		require.NotEmpty(t, resp.ID)
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(resp.ID) == nil }, 20*time.Second, 20*time.Millisecond)
		j, err := store.GetDataMigrationJob(resp.ID)
		require.NoError(t, err)
		require.Equal(t, "done", j.Status, j.Summary)
		require.Equal(t, source, j.SourceDatabase)
		require.Equal(t, final, j.DstConnDatabase)
		require.Equal(t, schema, j.SourceSchema)
		require.Equal(t, schema, j.DstSchema)
		return j
	}
	task := migrate("/start", opts)
	countJobs(1)
	record, err := store.GetDataMigrationReport(task.JobID)
	require.NoError(t, err)
	var report datamigrate.MigrationReport
	require.NoError(t, json.Unmarshal([]byte(record.ReportJSON), &report))
	require.NotNil(t, report.PGFamilyPreflight)
	require.True(t, report.PGFamilyPreflight.CanStart)
	require.Len(t, report.RowCounts, 1)
	require.True(t, report.RowCounts[0].Match)
	require.EqualValues(t, 3, report.RowCounts[0].Dst)
	var compare compareConfig
	request("/api/data-compare/from-migration/"+task.JobID, nil, 200, &compare)
	require.Equal(t, source, compare.Source.Catalog)
	require.Equal(t, final, compare.Target.Catalog)
	require.Equal(t, []string{"orders"}, compare.Tables)
	// An independent comparison sees all rows, including the original baseline.
	raw, err := json.Marshal(compare)
	require.NoError(t, err)
	work, err := prepareDataCompare(raw, 3, false, nil)
	require.NoError(t, err)
	result, err := work.Run(t.Context(), func(string, int, int) {})
	require.NoError(t, err)
	diff := result.Report.(compareReport)
	require.Equal(t, 1, diff.Mismatch, "%+v", diff)
	require.Len(t, diff.Tables, 1)
	require.EqualValues(t, 3, diff.Tables[0].SourceRows)
	require.EqualValues(t, 4, diff.Tables[0].TargetRows)
	migrate("/views", migrateViewsRequest{
		Scope: handoff.Config.Scope, SrcConnID: saved.ID, DstConnID: saved.ID,
		SrcDatabase: schema, TargetSchema: schema, ViewNames: handoff.Config.ViewNames,
	})
	countJobs(2)
	for catalog, want := range map[string]string{saved.Database: "baseline", source: "first,second,third", assessed: "baseline", final: "first,second,third,baseline"} {
		var markers string
		require.NoError(t, dbs[catalog].QueryRow("SELECT string_agg(marker, ',' ORDER BY id) FROM "+schema+".orders").Scan(&markers))
		require.Equal(t, want, markers, catalog)
		if catalog != source {
			var views string
			require.NoError(t, dbs[catalog].QueryRow("SELECT coalesce(string_agg(viewname,','),'') FROM pg_views WHERE schemaname=$1", schema).Scan(&views))
			if catalog == final {
				require.Equal(t, "chosen", views)
			} else {
				require.Empty(t, views, catalog)
			}
		}
	}
	recheck := assess("/"+first.JobID+"/recheck", map[string]any{})
	require.JSONEq(t, first.ConfigJSON, recheck.ConfigJSON)
	original, err := store.GetConnectionOwned(saved.ID, 3, false)
	require.NoError(t, err)
	require.Equal(t, saved.Database, original.Database)
}
