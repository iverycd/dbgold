package handler

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Use disposable test databases. All source/target objects use a new random
// suffix. Never enable this test against production or a user's local catalog.
func TestGBase8aMigrationHTTPIntegration(t *testing.T) {
	sourceDSN, targetDSN := os.Getenv("DBGOLD_GBASE8A_HTTP_SOURCE_DSN"), os.Getenv("DBGOLD_GBASE8A_HTTP_TARGET_DSN")
	if sourceDSN == "" || targetDSN == "" {
		t.Skip("set DBGOLD_GBASE8A_HTTP_SOURCE_DSN and DBGOLD_GBASE8A_HTTP_TARGET_DSN to disposable test databases")
	}
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}, &store.DataMigrationSkippedRow{}, &store.MigrationRepairLock{}, &store.MetricTotal{}, &store.MetricSample{}, &store.MetricCopy{}))
	srv := gin.New()
	srv.Use(func(c *gin.Context) { c.Set("userID", uint(7)) })
	srv.POST("/connections", CreateConnection)
	srv.GET("/schema/export-routines", ExportRoutines)
	srv.GET("/connections/:id/routines", ListConnectionRoutines)
	srv.GET("/connections/:id/catalogs", ListConnectionCatalogs)
	srv.POST("/migration/data/preflight", PreflightDataMigration)
	srv.POST("/migration/data-migrate", StartDataMigration)
	srv.POST("/migration/object-migrate", StartObjectMigration)
	srv.POST("/migration/view-migrate", MigrateViews)
	srv.GET("/migration/data-migrate/jobs/:jobID", GetDataMigrationJobDetail)
	srv.GET("/migration/data-migrate/:jobID/report", GetDataMigrationReport)
	srv.GET("/migration/data-migrate/:jobID/skipped-rows", ExportDataMigrationSkippedRows)
	httpServer := httptest.NewServer(srv)
	defer httpServer.Close()
	client := httpServer.Client()
	client.Timeout = 50 * time.Second
	call := func(path string, body any, out any) {
		t.Helper()
		var resp *http.Response
		var err error
		if body == nil {
			resp, err = client.Get(httpServer.URL + path)
		} else {
			data, e := json.Marshal(body)
			require.NoError(t, e)
			resp, err = client.Post(httpServer.URL+path, "application/json", bytes.NewReader(data))
		}
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s returned %d: %s", path, resp.StatusCode, b)
		}
		require.NoError(t, json.Unmarshal(b, out))
	}
	connect := func(kind, dsn string) (*sql.DB, *store.Connection) {
		t.Helper()
		cfg, err := mysql.ParseDSN(dsn)
		require.NoError(t, err)
		require.NotEmpty(t, cfg.DBName)
		host, p, err := net.SplitHostPort(cfg.Addr)
		require.NoError(t, err)
		port, err := strconv.Atoi(p)
		require.NoError(t, err)
		var saved store.Connection
		call("/connections", gin.H{"db_type": kind, "name": kind, "username": cfg.User, "password": cfg.Passwd, "host": host, "port": port, "database": cfg.DBName}, &saved)
		cfg.InterpolateParams = true
		db, err := sql.Open("mysql", cfg.FormatDSN())
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		return db, &saved
	}
	src, source := connect("mysql", sourceDSN)
	dst, target := connect("gbase8a", targetDSN)
	var databases []string
	call(fmt.Sprintf("/connections/%d/catalogs", target.ID), nil, &databases)
	require.Contains(t, databases, target.Database)
	tag := strconv.FormatInt(time.Now().UnixNano(), 36)
	table, view, fn, proc := "http_t"+tag, "http_v"+tag, "http_f"+tag, "http_p"+tag
	exec := func(query string) {
		t.Helper()
		_, err := src.Exec(query)
		require.NoError(t, err)
	}
	exec("CREATE TABLE " + table + " (id INT NOT NULL, region INT, name VARCHAR(40)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4")
	t.Cleanup(func() {
		for _, db := range []*sql.DB{dst, src} {
			for _, object := range []string{"VIEW " + view, "FUNCTION " + fn, "PROCEDURE " + proc, "TABLE " + table} {
				kind, n, _ := strings.Cut(object, " ")
				if _, err := db.Exec("DROP " + kind + " IF EXISTS " + n); err != nil {
					t.Errorf("cleanup %s: %v", object, err)
				}
			}
		}
	})
	exec("INSERT INTO " + table + " VALUES (1, 10, 'sample'),(2, 20, '中文')")
	exec("CREATE VIEW " + view + " AS SELECT id,name FROM " + table)
	exec("CREATE FUNCTION " + fn + "(x INT) RETURNS INT DETERMINISTIC RETURN x + 1")
	exec("CREATE PROCEDURE " + proc + "() SELECT 1")
	var functions []string
	call(fmt.Sprintf("/connections/%d/routines?kinds=functions", source.ID), nil, &functions)
	require.Contains(t, functions, fn)
	require.NotContains(t, functions, proc)
	other, trigger, unselected := "http_z"+tag, "http_at"+tag, "http_zt"+tag
	exec("CREATE TABLE " + other + " (id INT NOT NULL)")
	t.Cleanup(func() { _, err := src.Exec("DROP TABLE " + other); require.NoError(t, err) })
	exec("CREATE TRIGGER " + trigger + " BEFORE INSERT ON " + table + " FOR EACH ROW SET NEW.id=NEW.id+1")
	exec("CREATE TRIGGER " + unselected + " BEFORE INSERT ON " + other + " FOR EACH ROW SET NEW.id=NEW.id+2")
	for _, tc := range []struct {
		mode, filter  string
		first, second bool
	}{
		{"include", table, true, false},
		{"include", other + "*", false, true},
		{"exclude", other, true, false},
		{"all", "", true, true},
	} {
		params := url.Values{"connection_id": {fmt.Sprint(source.ID)}, "database": {source.Database}, "scope": {"triggers"}, "migrate_mode": {tc.mode}, "table_filter": {tc.filter}}
		response, err := client.Get(httpServer.URL + "/schema/export-routines?" + params.Encode())
		require.NoError(t, err)
		content, err := io.ReadAll(response.Body)
		response.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(content))
		require.Equal(t, tc.first, strings.Contains(string(content), trigger))
		require.Equal(t, tc.second, strings.Contains(string(content), unselected))
		require.Contains(t, string(content), "DELIMITER $$")
		require.NotContains(t, string(content), proc)
		require.NotContains(t, string(content), fn)
		require.NotContains(t, string(content), "CREATE EVENT")
	}
	run := func(endpoint string, opts gin.H) (datamigrate.MigrationReport, store.DataMigrationJob) {
		t.Helper()
		opts["src_conn_id"], opts["dst_conn_id"] = source.ID, target.ID
		opts["src_database"], opts["target_schema"] = source.Database, target.Database
		if opts["migrate_mode"] == nil {
			opts["migrate_mode"] = "all"
		}
		var preview struct {
			Partition *datamigrate.PartitionPreflight `json:"partition_preflight"`
		}
		call("/migration/data/preflight", opts, &preview)
		require.NotNil(t, preview.Partition)
		require.True(t, preview.Partition.CanStart, "%s: %+v", endpoint, preview.Partition)
		var result struct {
			JobID string `json:"job_id"`
		}
		call("/migration/"+endpoint, opts, &result)
		require.NotEmpty(t, result.JobID)
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(result.JobID) == nil }, 50*time.Second, 50*time.Millisecond)
		var details store.DataMigrationJob
		call("/migration/data-migrate/jobs/"+result.JobID, nil, &details)
		require.Equal(t, "gbase8a", details.DstDBType)
		require.Equal(t, target.Database, details.DstSchema)
		var report datamigrate.MigrationReport
		call("/migration/data-migrate/"+result.JobID+"/report", nil, &report)
		require.Equal(t, "done", details.Status, "%s: %s %+v", endpoint, details.Summary, report)
		require.NotNil(t, report.PartitionMigration)
		return report, details
	}
	body := gin.H{"migrate_mode": "include", "table_filter": table, "gbase8a_distributions": gin.H{table: gin.H{"mode": "hash", "columns": []string{"region"}}}}
	report, _ := run("data-migrate", body)
	require.Len(t, report.RowCounts, 1)
	require.True(t, report.RowCounts[0].Match)
	require.EqualValues(t, 2, report.RowCounts[0].Dst)
	var name string
	require.NoError(t, dst.QueryRow("SELECT name FROM "+table+" WHERE id=2").Scan(&name))
	require.Equal(t, "中文", name)
	var blocked struct {
		Partition *datamigrate.PartitionPreflight `json:"partition_preflight"`
	}
	call("/migration/data/preflight", body, &blocked)
	require.False(t, blocked.Partition.CanStart)

	// The job's full export must come from the stored rows, including uint64
	// values that would lose precision if passed through a floating point type.
	exec("ALTER TABLE " + table + " ADD COLUMN amount BIGINT UNSIGNED")
	exec("UPDATE " + table + " SET amount = 18446744073709551615 WHERE id = 1")
	body["overwrite_existing"] = true
	report, details := run("data-migrate", body)
	require.Equal(t, 1, report.Tables.Success)
	require.Equal(t, "warning", details.Outcome)
	require.EqualValues(t, 1, report.PartitionMigration.Tables[0].SkippedRows)
	require.False(t, report.PartitionMigration.Tables[0].SkipDetailsIncomplete)
	var skipped datamigrate.GBase8aSkippedRow
	call("/migration/data-migrate/"+details.JobID+"/skipped-rows", nil, &skipped)
	require.Equal(t, table, skipped.Table)
	require.Equal(t, "18446744073709551615", skipped.Values["amount"])

	views, _ := run("view-migrate", gin.H{"view_names": []string{view}})
	require.Equal(t, 1, views.Views.Success)
	objects, _ := run("object-migrate", gin.H{"migrate_objects": []string{"functions", "procedures"}, "routine_names": []string{fn, proc}})
	require.Equal(t, 1, objects.Functions.Success)
	require.Equal(t, 1, objects.Procedures.Success)
}
