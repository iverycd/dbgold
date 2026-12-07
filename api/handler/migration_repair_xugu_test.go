package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/target"
	"dbgold/store"
	xugu "gitee.com/XuguDB/go-xugu-driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func seedXuguRepairJob(t *testing.T, schema, configuration string, dst *store.Connection) {
	t.Helper()
	seedHandlerRepair(t)
	ledger, err := store.DB.DB()
	require.NoError(t, err)
	ledger.SetMaxOpenConns(1)
	require.NoError(t, store.CreateConnection(dst))
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Where("job_id = ?", "job").Updates(map[string]any{
		"src_db_type": "mysql", "dst_db_type": "xugu", "dst_schema": schema, "repair_config_json": configuration,
		"dst_conn_host": dst.Host, "dst_conn_port": dst.Port, "dst_conn_database": dst.Database, "dst_conn_username": dst.Username,
	}).Error)
	require.NoError(t, store.DB.Model(&store.MigrationRepairBinding{}).Where("job_id = ?", "job").Updates(map[string]any{
		"dst_conn_id": dst.ID, "target_schema": schema, "target_fingerprint": connectionFingerprint(dst),
	}).Error)
}

func seedXuguRepairObject(t *testing.T, o repair.Object) {
	t.Helper()
	require.NoError(t, store.DB.Create(&store.MigrationRepairObject{
		JobID: "job", ObjectID: o.ID, Version: 1, ObjectJSON: repairJSON(o),
	}).Error)
}

func xuguRepairDraft(version int, sql string) string {
	return repairJSON(map[string]any{
		"mode": "manual_sql", "version": version, "reviewed": true,
		"units": []repair.Unit{{ID: "create", SQL: sql, Selected: true}},
	})
}

func TestXuguManualRepairAPI(t *testing.T) {
	dst := &store.Connection{OwnerID: 1, DBType: "xugu", Host: "127.0.0.1", Port: 5138, Database: "testdb", Username: "admin"}
	seedXuguRepairJob(t, "app", "{}", dst)
	view := repair.Object{ID: "view", Kind: "view", Schema: "app", TargetName: "MyView", Status: "failed"}
	index := repair.Object{ID: "index", Kind: "index", Schema: "app", TargetName: "MyIndex", Table: "Orders", Status: "failed"}
	seedXuguRepairObject(t, view)
	seedXuguRepairObject(t, index)
	seedXuguRepairObject(t, repair.Object{ID: "legacy-table", Kind: "table", Schema: "app", TargetName: "Orders",
		Table: "Orders", Legacy: true, Status: "failed", DDL: `CREATE TABLE "app"."orders" ("id" INTEGER)`})
	const viewPath = "/jobs/job/repairs/view"
	const indexPath = "/jobs/job/repairs/index"
	get := func(path string) repair.Object {
		res := repairRequest(t, http.MethodGet, path, "", 1, GetMigrationRepair)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var out struct{ Object repair.Object }
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &out))
		return out.Object
	}
	require.True(t, get(viewPath).XuguManualDDLEditable)
	require.False(t, get(indexPath).XuguManualDDLEditable)
	require.False(t, get("/jobs/job/repairs/legacy-table").XuguManualDDLEditable)
	const revised = `CREATE OR REPLACE VIEW app.MyView AS SELECT 1 AS "v"`
	const indexSQL = `CREATE INDEX "MyIndex" ON "app"."Orders" ("id")`
	res := repairRequest(t, http.MethodPut, viewPath, xuguRepairDraft(1, revised), 2, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusNotFound, res.Code)
	res = repairRequest(t, http.MethodPut, indexPath, xuguRepairDraft(1, indexSQL), 1, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusBadRequest, res.Code)
	res = repairRequest(t, http.MethodPost, indexPath, `{"version":1,"request_id":"old-index","confirmed":true}`, 1, ExecuteMigrationRepair)
	require.Equal(t, http.StatusBadRequest, res.Code)

	for _, invalid := range []string{
		`CREATE VIEW "wrong"."MyView" AS SELECT 1`,
		`CREATE VIEW "app"."OtherView" AS SELECT 1`,
		revised + `; DROP VIEW "app"."MyView"`,
	} {
		res := repairRequest(t, http.MethodPut, viewPath, xuguRepairDraft(1, invalid), 1, SaveMigrationRepairDraft)
		require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
	}
	res = repairRequest(t, http.MethodPut, "/jobs/job/repairs/table", xuguRepairDraft(1, `ALTER TABLE "app"."Orders" ADD COLUMN "note" VARCHAR(32)`), 1, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusBadRequest, res.Code)
	res = repairRequest(t, http.MethodPost, "/jobs/job/repairs/table", "{}", 1, PreviewMigrationRecovery)
	require.Equal(t, http.StatusBadRequest, res.Code)
	res = repairRequest(t, http.MethodPut, viewPath, xuguRepairDraft(1, revised), 1, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	saved := get(viewPath)
	require.True(t, saved.ManualSQL)
	require.Equal(t, revised, saved.Units[0].SQL)
	saved.Units[0].SQL = `CREATE VIEW "wrong"."MyView" AS SELECT 1`
	job, err := store.GetDataMigrationJob("job")
	require.NoError(t, err)
	binding, err := store.GetMigrationRepairBinding("job")
	require.NoError(t, err)
	require.Error(t, prepareRepairExecution(job, binding, &saved), "saved SQL is revalidated for execution")

	require.NoError(t, store.DB.Model(job).Update("repair_config_json", repairJSON(datamigrate.Config{XuguIndexRepair: true})).Error)
	require.True(t, get(indexPath).XuguManualDDLEditable)
	res = repairRequest(t, http.MethodPut, indexPath, xuguRepairDraft(1, indexSQL), 1, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
}

func TestXuguRepairBindingOnlyUpdatesOriginalTarget(t *testing.T) {
	dst := &store.Connection{OwnerID: 1, DBType: "xugu", Host: "localhost", Port: 5138, Database: "old_db", Username: "admin"}
	seedXuguRepairJob(t, "app", "{}", dst)
	require.NoError(t, store.DB.Model(&store.MigrationRepairBinding{}).Where("job_id = ?", "job").
		Updates(map[string]any{"src_conn_id": 42, "source_database": "original_source", "config_json": "{}"}).Error)
	replacement := *dst
	replacement.ID = 0
	replacement.Name = "rotated credentials"
	require.NoError(t, store.CreateConnection(&replacement))
	wrong := replacement
	wrong.ID, wrong.Database = 0, "other_db"
	require.NoError(t, store.CreateConnection(&wrong))
	const path = "/jobs/job/repairs/binding"
	res := repairRequest(t, http.MethodPut, path, fmt.Sprintf(`{"dst_conn_id":%d}`, wrong.ID), 1, UpdateMigrationRepairBinding)
	require.Equal(t, http.StatusBadRequest, res.Code)
	res = repairRequest(t, http.MethodPut, path, fmt.Sprintf(`{"dst_conn_id":%d,"config":{"TargetSchema":"wrong"}}`, replacement.ID), 1, UpdateMigrationRepairBinding)
	require.Equal(t, http.StatusBadRequest, res.Code)
	res = repairRequest(t, http.MethodPut, path, fmt.Sprintf(`{"dst_conn_id":%d}`, replacement.ID), 1, UpdateMigrationRepairBinding)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	binding, err := store.GetMigrationRepairBinding("job")
	require.NoError(t, err)
	require.Equal(t, replacement.ID, binding.DstConnID)
	require.Equal(t, uint(42), binding.SrcConnID)
	require.Equal(t, "original_source", binding.SourceDatabase)
	require.Equal(t, "app", binding.TargetSchema)
	require.Equal(t, "{}", binding.ConfigJSON)
	require.Equal(t, 2, binding.Version)
}

func TestXuguHistoricalViewRepairIntegration(t *testing.T) {
	dsn, schema := os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN"), os.Getenv("MYSQL_XUGU_TEST_SCHEMA")
	if dsn == "" || schema == "" {
		t.Skip("requires isolated MYSQL_XUGU_TEST_TARGET_DSN and MYSQL_XUGU_TEST_SCHEMA")
	}
	opts, err := xugu.ParseDSN(dsn)
	require.NoError(t, err)
	dst := &store.Connection{OwnerID: 1, DBType: "xugu", Host: opts.Hosts[0], Port: opts.Port, Database: opts.Database, Username: opts.User, Password: opts.Password}
	seedXuguRepairJob(t, schema, "{}", dst)
	if opts.UseSSL || opts.UseUDS {
		// The saved connection model has no transport option for these fixture DSNs.
		oldWriter := newMigrationRepairWriter
		t.Cleanup(func() { newMigrationRepairWriter = oldWriter })
		newMigrationRepairWriter = func(conn *store.Connection, targetSchema string, pool target.ConnPoolConfig) (target.Writer, error) {
			if conn.ID != dst.ID || targetSchema != schema {
				return nil, fmt.Errorf("unexpected repair target")
			}
			return target.NewXuguWriter(dsn, targetSchema, pool)
		}
	}

	db, err := sql.Open(xugu.DriverName, dsn+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	prefix := "xgfix" + strings.ReplaceAll(uuid.NewString(), "-", "")[:15]
	d := dialect.NewXugu()
	table, view := d.QualifyTable(schema, prefix+"t"), d.QualifyTable(schema, prefix+"v")
	_, err = db.ExecContext(ctx, "CREATE TABLE "+table+` ("oucodelevel" CLOB)`)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := db.ExecContext(cleanupCtx, "DROP VIEW IF EXISTS "+view)
		require.NoError(t, err)
		_, err = db.ExecContext(cleanupCtx, "DROP TABLE "+table)
		require.NoError(t, err)
	})
	_, err = db.ExecContext(ctx, "INSERT INTO "+table+` VALUES ('HQ')`)
	require.NoError(t, err)
	head := "CREATE OR REPLACE VIEW " + view + " AS "
	original := head + `SELECT "oucodelevel" FROM ` + table + ` UNION SELECT "oucodelevel" FROM ` + table
	_, err = db.ExecContext(ctx, original)
	require.ErrorContains(t, err, "E17066")
	originalError := err.Error()
	obj := repair.Object{ID: "view", Kind: "view", Status: "failed", Schema: schema, TargetName: prefix + "v",
		DDL: original, Error: originalError, OriginalStatus: "failed", OriginalError: originalError,
		Units: []repair.Unit{{ID: "create", SQL: original, OriginalSQL: original, Status: "failed", Selected: true}},
	}
	seedXuguRepairObject(t, obj)
	historical := repairJSON(datamigrate.MigrationReport{Views: datamigrate.CategoryReport{Total: 1, Failed: 1,
		Items: []datamigrate.ObjectResult{{Name: obj.TargetName, DDL: original, Error: originalError}},
	}})
	require.NoError(t, store.CreateDataMigrationReport(&store.DataMigrationReport{JobID: "job", ReportJSON: historical}))
	const path = "/jobs/job/repairs/view"
	saveAndExecute := func(version int, requestID, statement, want string) {
		t.Helper()
		res := repairRequest(t, http.MethodPut, path, xuguRepairDraft(version, statement), 1, SaveMigrationRepairDraft)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		request := fmt.Sprintf(`{"version":%d,"request_id":%q,"confirmed":true}`, version+1, requestID)
		res = repairRequest(t, http.MethodPost, path, request, 1, ExecuteMigrationRepair)
		require.Equal(t, http.StatusAccepted, res.Code, res.Body.String())
		var result store.MigrationRepairAttempt
		require.Eventually(t, func() bool {
			return store.DB.First(&result, "job_id = ? AND request_id = ?", "job", requestID).Error == nil && result.FinishedAt != nil
		}, 12*time.Second, 30*time.Millisecond)
		require.Equal(t, want, result.Status, result.Error)
		var units []repair.Unit
		require.NoError(t, json.Unmarshal([]byte(result.UnitsJSON), &units))
		require.Len(t, units, 1)
		require.Equal(t, statement, units[0].SQL)
		if want == "failed" {
			require.Contains(t, result.Error, "E17066")
		}
	}
	saveAndExecute(1, "still-clob", original, "failed")
	row, err := store.GetMigrationRepairObject("job", "view")
	require.NoError(t, err)
	branch := `SELECT CAST("oucodelevel" AS VARCHAR(32)) AS "oucodelevel" FROM ` + table
	var caseSensitive bool
	require.NoError(t, db.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&caseSensitive))
	revisedHead := head
	if !caseSensitive {
		schemaSQL := d.QuoteIdent(schema)
		if regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`).MatchString(schema) {
			schemaSQL = schema
		}
		revisedHead = "CREATE OR REPLACE VIEW " + schemaSQL + "." + prefix + "v AS "
	}
	saveAndExecute(row.Version, "cast-revision", revisedHead+branch+" UNION "+branch, "succeeded")
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+view).Scan(&count))
	require.Equal(t, 1, count, "the edited UNION still removes duplicate rows")
	report, err := store.GetDataMigrationReport("job")
	require.NoError(t, err)
	require.Equal(t, historical, report.ReportJSON)
}
