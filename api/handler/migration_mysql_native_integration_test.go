package handler

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/repair"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Exercise the persisted HTTP jobs using two disposable databases on one
// instance. The target connection initially points at the source database.
func TestNativeMySQLMigrationAPIIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_REPAIR_MYSQL_DSN")
	if dsn == "" || os.Getenv("DBGOLD_NATIVE_MYSQL_ALLOW_DDL") != "1" {
		t.Skip("requires a disposable MySQL test DSN and explicit DDL flag")
	}
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(cfg.Addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	src := fmt.Sprintf("native_api_%d", time.Now().UnixNano())
	dst := src + "_dst"
	exec := func(q string) { t.Helper(); _, err := db.ExecContext(t.Context(), q); require.NoError(t, err) }
	for _, name := range []string{src, dst} {
		exec("CREATE DATABASE " + name)
		defer db.Exec("DROP DATABASE " + name)
	}
	exec("CREATE TABLE " + src + ".Orders (ID int primary key)")
	exec("INSERT INTO " + src + ".Orders VALUES(1)")
	exec("CREATE TRIGGER " + src + ".Adjust BEFORE INSERT ON " + src + ".Orders FOR EACH ROW BEGIN SET NEW.ID=NEW.ID+10; END")
	exec("CREATE VIEW " + src + ".Sales AS SELECT ID FROM " + src + ".Orders")
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}, &store.MigrationRepairBinding{}, &store.MigrationRepairObject{}, &store.MigrationRepairAttempt{}, &store.MigrationRecoveryPreview{}, &store.MigrationRepairLock{}))
	for _, name := range []string{"src", "dst"} {
		require.NoError(t, store.CreateConnection(&store.Connection{OwnerID: 1, Name: name, Host: host, Port: port, Username: cfg.User, Password: cfg.Passwd, Database: src, DBType: "mysql"}))
	}
	type result struct {
		ID      string                          `json:"job_id"`
		Preview *datamigrate.PartitionPreflight `json:"partition_preflight"`
		Results []datamigrate.ObjectResult      `json:"results"`
	}
	call := func(handler gin.HandlerFunc, fields string) result {
		t.Helper()
		body := `{"src_conn_id":1,"dst_conn_id":2,"src_database":"` + src + `","target_schema":"` + dst + `",` + fields + `}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("userID", uint(1))
		handler(c)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var out result
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
		if out.ID != "" {
			require.Eventually(t, func() bool { return datamigrate.Registry.Get(out.ID) == nil }, 15*time.Second, time.Millisecond*10)
			job, err := store.GetDataMigrationJob(out.ID)
			require.NoError(t, err)
			require.True(t, job.MySQLNative)
			require.Equal(t, "done", job.Status, job.Summary)
			require.Equal(t, src, job.SourceDatabase)
			require.Equal(t, dst, job.DstSchema)
		}
		return out
	}
	const table = `"migrate_mode":"all","migrate_content":"both","migrate_triggers":false`
	require.True(t, call(PreflightDataMigration, table).Preview.Ready)
	start := call(StartDataMigration, table)
	require.NotEmpty(t, start.ID)
	require.False(t, call(PreflightDataMigration, table).Preview.CanStart)
	const object = `"migrate_mode":"all","migrate_objects":["triggers"],"table_names":["Orders"]`
	require.True(t, call(PreflightDataMigration, object).Preview.Ready)
	task := call(StartObjectMigration, object)
	objects, rows, err := repairObjects(task.ID)
	require.NoError(t, err)
	require.Len(t, objects, 2)
	var trigger repair.Object
	var row store.MigrationRepairObject
	for i, o := range objects {
		require.True(t, o.TrustedNativeMySQL(), "%+v", o)
		if o.Kind == "trigger" {
			trigger = o
			row = rows[i]
		}
	}
	require.Equal(t, "succeeded", trigger.Status)
	require.NoError(t, validateMigrationRepairDependencies(task.ID, trigger))
	const views = `"migrate_mode":"all","view_names":["Sales"]`
	require.True(t, call(PreflightDataMigration, views).Preview.Ready)
	created := call(MigrateViews, views)
	require.Len(t, created.Results, 1)
	require.Contains(t, created.Results[0].DDL, dst)
	// Replay an interrupted trigger installation with the exact persisted unit.
	exec("DROP TRIGGER " + dst + ".Adjust")
	trigger.Status = "failed"
	trigger.Units[0].Status = "failed"
	trigger.Units[0].Selected = true
	require.NoError(t, store.DB.Model(&row).Update("object_json", repairJSON(trigger)).Error)
	path := "/jobs/" + task.ID + "/repairs/" + trigger.ID
	body := repairJSON(gin.H{"version": row.Version, "confirmed": true, "request_id": "native-trigger"})
	response := repairRequest(t, http.MethodPost, path, body, 1, ExecuteMigrationRepair)
	require.Equal(t, http.StatusAccepted, response.Code, response.Body.String())
	var attempt store.MigrationRepairAttempt
	require.Eventually(t, func() bool {
		return store.DB.First(&attempt, "request_id = ?", "native-trigger").Error == nil && attempt.Status != "running"
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, "succeeded", attempt.Status, attempt.Error)
	exec("INSERT INTO " + dst + ".Orders VALUES(2)")
	var total int
	require.NoError(t, db.QueryRow("SELECT SUM(ID) FROM "+dst+".Sales").Scan(&total))
	require.Equal(t, 13, total)
	require.NoError(t, db.QueryRow("SELECT SUM(ID) FROM "+src+".Sales").Scan(&total))
	require.Equal(t, 1, total)

	// The saved target still points at the source. Explicit task scopes must
	// preserve the existing destination rows and append only in the selected DB.
	exec("CREATE TABLE " + src + ".Scoped (ID int primary key)")
	exec("CREATE TABLE " + dst + ".Scoped (ID int primary key)")
	exec("INSERT INTO " + src + ".Scoped VALUES(1),(2)")
	exec("INSERT INTO " + dst + ".Scoped VALUES(99)")
	selection := repairJSON(migrationSelection{SourceCatalog: src, TargetCatalog: dst, SourceDefaultCatalog: src, TargetDefaultCatalog: src})
	fields := `"migrate_mode":"include","table_filter":"Scoped","migrate_content":"data_only","scope":` + selection
	blocked := call(PreflightDataMigration, strings.Replace(fields, "Scoped", "Orders", 1))
	require.False(t, blocked.Preview.CanStart, "the existing INSERT trigger must block Orders")
	require.True(t, call(PreflightDataMigration, fields).Preview.Ready)
	job := call(StartDataMigration, fields)
	detail, err := store.GetDataMigrationJob(job.ID)
	require.NoError(t, err)
	require.Equal(t, dst, detail.DstConnDatabase)
	compare, err := compareMigrationConfig(detail, 1, false)
	require.NoError(t, err)
	require.Equal(t, src, compare.Source.Catalog)
	require.Equal(t, dst, compare.Target.Catalog)
	require.NoError(t, db.QueryRow("SELECT SUM(ID) FROM "+dst+".Scoped").Scan(&total))
	require.Equal(t, 102, total)
	require.NoError(t, db.QueryRow("SELECT SUM(ID) FROM "+src+".Scoped").Scan(&total))
	require.Equal(t, 3, total)
}
