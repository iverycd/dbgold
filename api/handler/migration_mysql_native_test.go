package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/repair"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLRequests(t *testing.T) {
	migrationHandlerTestDB(t)
	for _, name := range []string{"source", "target"} {
		require.NoError(t, store.CreateConnection(&store.Connection{
			OwnerID: 7, DBType: "mysql", Name: name, Database: name, Host: "127.0.0.1", Port: 1,
		}))
	}
	call := func(handler gin.HandlerFunc, fields string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"src_conn_id":1,"dst_conn_id":2,"migrate_mode":"all"`+fields+`}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("userID", uint(7))
		handler(c)
		return rec
	}
	for _, fields := range []string{
		`,"migrate_content":"other"`,
		`,"migrate_content":"data_only","overwrite_existing":true`,
		`,"migrate_content":"data_only","migrate_triggers":true`,
		`,"migrate_content":"schema_only","mysql_read_strategy":"stream"`,
		`,"migrate_content":"schema_only","validate_data":true`,
		`,"mysql_read_strategy":"range"`,
		`,"migrate_routines":true`,
		`,"view_names":[""]`,
		`,"table_names":["Orders"]`,
		`,"migrate_objects":["triggers"]`,
		`,"migrate_objects":["triggers"],"table_names":["Orders"],"view_names":["v"]`,
	} {
		for _, handler := range []gin.HandlerFunc{PreflightDataMigration, StartDataMigration} {
			rec := call(handler, fields)
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", fields, rec.Body.String())
		}
	}
	views := `,"view_names":["v"]`
	require.Equal(t, http.StatusBadRequest, call(StartDataMigration, views).Code)
	require.Equal(t, http.StatusBadGateway, call(PreflightDataMigration, views).Code)
	require.Equal(t, http.StatusBadRequest, call(MigrateViews, `,"view_names":[" "]`).Code)
	var before int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&before).Error)
	require.Zero(t, before)
	for _, tc := range []struct {
		fields, strategy                      string
		trigger, lowerCase, overwrite, object bool
	}{
		{`,"change_owner":true,"use_nvarchar2":true,"char_in_length":true`, "stream", true, false, false, false},
		{`,"migrate_content":"both","mysql_read_strategy":"offset","overwrite_existing":true,"lower_case_names":true,"migrate_triggers":false`, "offset", false, true, true, false},
		{`,"migrate_content":"schema_only"`, "", true, false, false, false},
		{`,"migrate_content":"data_only"`, "stream", false, false, false, false},
		{`,"migrate_objects":["triggers","check_constraints"],"table_names":["Orders"]`, "", true, false, false, true},
		{`,"migrate_objects":["indexes"],"table_names":["Orders"]`, "", false, false, false, true},
	} {
		// The deliberately closed port is reached only after request validation.
		preview := call(PreflightDataMigration, tc.fields)
		require.Equal(t, http.StatusBadGateway, preview.Code, preview.Body.String())
		handler := StartDataMigration
		if tc.object {
			require.Equal(t, http.StatusBadRequest, call(StartDataMigration, tc.fields).Code)
			handler = StartObjectMigration
		}
		rec := call(handler, tc.fields)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var response struct {
			ID string `json:"job_id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(response.ID) == nil }, 3*time.Second, time.Millisecond*5)
		job, err := store.GetDataMigrationJobWithConn(response.ID)
		require.NoError(t, err)
		require.True(t, job.MySQLNative)
		require.Equal(t, tc.strategy, job.MySQLReadStrategy)
		require.Equal(t, tc.trigger, job.MigrateTriggers)
		require.Equal(t, tc.lowerCase, job.LowerCaseNames)
		require.Equal(t, tc.overwrite, job.OverwriteExisting)
		require.False(t, job.ChangeOwner || job.CharInLength || job.UseNvarchar2)
		if tc.object {
			require.Equal(t, "Orders", job.TableFilter)
		}
	}
}

func TestNativeMySQLBatchOptionsIsolated(t *testing.T) {
	parse := func(s string) batchOptions {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(s))
		c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return parseBatchOptions(c)
	}
	common := parse("overwrite_existing=true&lower_case_names=true&change_owner=true&distributed=true")
	row, err := common.forPair("mysql", "mysql")
	require.NoError(t, err)
	require.False(t, row.OverwriteExisting || row.LowerCaseNames || row.Distributed || row.changeOwnerFor("mysql"))
	require.True(t, row.triggersFor("mysql", "mysql"))
	require.Equal(t, "stream", row.MySQLReadStrategy)
	explicit := parse("mysql_native_overwrite_existing=true&mysql_native_lower_case_names=true&mysql_read_strategy=offset&migrate_triggers=false")
	row, err = explicit.forPair("mysql", "mysql")
	require.NoError(t, err)
	require.True(t, row.OverwriteExisting && row.LowerCaseNames)
	require.False(t, row.triggersFor("mysql", "mysql"))
	require.Equal(t, "offset", row.MySQLReadStrategy)
	for _, pair := range [][2]string{{"mysql", "gaussdb"}, {"dameng", "dameng"}, {"postgres", "kingbase"}, {"sqlserver", "mysql"}} {
		other, err := explicit.forPair(pair[0], pair[1])
		require.NoError(t, err)
		require.False(t, other.OverwriteExisting)
		require.Empty(t, other.MySQLReadStrategy)
	}
	_, err = parse("migrate_content=data_only&mysql_native_overwrite_existing=true").forPair("mysql", "mysql")
	require.ErrorContains(t, err, "覆盖")
	_, err = parse("mysql_read_strategy=range").forPair("mysql", "mysql")
	require.ErrorContains(t, err, "mysql_read_strategy")
}

func TestNativeMySQLRepairGuardEffectiveDatabase(t *testing.T) {
	j := &store.DataMigrationJob{SrcDBType: "mysql", DstDBType: "mysql", SrcConnHost: "localhost", SrcConnPort: 3306, SrcConnDatabase: "ignored"}
	b := &store.MigrationRepairBinding{SourceDatabase: "orders", TargetSchema: "orders"}
	dst := &store.Connection{DBType: "mysql", Host: "127.0.0.1", Port: 3306, Database: "other"}
	require.True(t, sameMySQLRepairDatabase(j, b, dst))
	alternate := *dst
	alternate.Database = "different_default"
	require.Equal(t, migrationScope(dst, "orders"), migrationScope(&alternate, "orders"))
	require.NotEqual(t, migrationScope(dst, "orders"), migrationScope(&alternate, "orders_copy"))
	b.TargetSchema = "orders_copy"
	require.False(t, sameMySQLRepairDatabase(j, b, dst))
	b.TargetSchema, dst.Port = "orders", 3307
	require.False(t, sameMySQLRepairDatabase(j, b, dst))
}

func TestNativeMySQLTriggerRetryRequiresFrozenPlanAndData(t *testing.T) {
	db := repairPersistenceDB(t)
	j := &store.DataMigrationJob{JobID: "native", SrcDBType: "mysql", DstDBType: "mysql", MySQLNative: true}
	b := &store.MigrationRepairBinding{SourceDatabase: "src", TargetSchema: "dst"}
	plan := repair.NativeMySQLPlan{SourceUUID: "source", TargetUUID: "target", SourceSchema: "src"}
	table := repair.Object{ID: "table", Kind: "table", Schema: "dst", SourceTable: "Orders", SourceName: "Orders", TargetName: "orders", Table: "orders", NativeMySQL: &plan, DataStatus: "pending", Status: "succeeded"}
	table.NativeMySQLFingerprint = table.NativeMySQLDigest()
	const sqlText = "CREATE TRIGGER trg BEFORE INSERT ON orders FOR EACH ROW BEGIN SET NEW.id=1; END"
	trigger := repair.Object{ID: "trigger", Kind: "trigger", Name: "trg", Schema: "dst", SourceTable: "Orders", TargetName: "trg", Table: "orders", NativeMySQL: &plan, Status: "failed", Dependencies: []string{table.ID}, Units: []repair.Unit{{ID: "trigger:1", OriginalSQL: sqlText, SQL: sqlText, Selected: true, Status: "failed"}}}
	trigger.NativeMySQLFingerprint = trigger.NativeMySQLDigest()
	require.NoError(t, validateRepairTriggerConfig(j, datamigrate.Config{Content: "schema_only", Objects: []string{"check_constraints", "triggers"}}))
	require.False(t, trigger.CanEditDDL())
	require.True(t, trigger.CanExecuteDDL())
	require.ErrorContains(t, prepareRepairExecution(j, b, &trigger), "依赖")
	row := &store.MigrationRepairObject{JobID: j.JobID, ObjectID: table.ID, ObjectJSON: repairJSON(table), Version: 1}
	require.NoError(t, db.Create(row).Error)
	require.NoError(t, db.Create(&store.MigrationRepairObject{JobID: j.JobID, ObjectID: trigger.ID, ObjectJSON: repairJSON(trigger), Version: 1}).Error)
	require.ErrorContains(t, prepareRepairExecution(j, b, &trigger), "数据")
	// Recovery may preview the frozen trigger. Execution checks data status
	// only after a successful reload.
	related, versions, err := recoveryRelated(j, table, []string{trigger.ID})
	require.NoError(t, err)
	require.Equal(t, 1, versions[trigger.ID])
	require.Len(t, related, 1)
	require.True(t, related[0].TrustedNativeMySQL())
	check := func(status, data string) error {
		table.Status, table.DataStatus = status, data
		require.NoError(t, db.Model(row).Update("object_json", repairJSON(table)).Error)
		return prepareRepairExecution(j, b, &trigger)
	}
	for _, data := range []string{"", "failed", "pending", "unknown"} {
		require.ErrorContains(t, check("succeeded", data), "数据")
	}
	require.ErrorContains(t, check("failed", "succeeded"), "依赖")
	require.NoError(t, check("reused", "not_required"))
	require.NoError(t, check("succeeded", "succeeded"))
	b.TargetSchema = "other"
	require.ErrorContains(t, prepareRepairExecution(j, b, &trigger), "绑定")
	b.TargetSchema = "dst"
	trigger.Units[0].SQL = "CREATE TRIGGER changed"
	require.Error(t, prepareRepairExecution(j, b, &trigger))
	trigger.Units[0].SQL = sqlText
	trigger.Units[0].Status = "unknown"
	require.Error(t, prepareRepairExecution(j, b, &trigger))
	trigger.Units[0].Status = "failed"
	trigger.Dependencies = nil
	trigger.NativeMySQLFingerprint = trigger.NativeMySQLDigest()
	require.ErrorContains(t, prepareRepairExecution(j, b, &trigger), "依赖表")
}

func TestNativeMySQLRejectsDestructiveRetryAndMissingPlan(t *testing.T) {
	j := &store.DataMigrationJob{JobID: "native", SrcDBType: "mysql", DstDBType: "mysql", MySQLNative: true}
	b := &store.MigrationRepairBinding{SourceDatabase: "src", TargetSchema: "dst"}
	table := repair.Object{ID: "table", Kind: "table", Schema: "dst", TargetName: "orders", Status: "failed",
		Units: []repair.Unit{{ID: "drop", SQL: "DROP TABLE orders", OriginalSQL: "DROP TABLE orders", Selected: true, Destructive: true, Status: "failed"}, {ID: "create", SQL: "CREATE TABLE orders(id int)", OriginalSQL: "CREATE TABLE orders(id int)", Selected: true, Status: "pending"}}}
	require.ErrorContains(t, prepareRepairExecution(j, b, &table), "绑定")
	table.NativeMySQL = &repair.NativeMySQLPlan{SourceUUID: "source", TargetUUID: "target", SourceSchema: "src"}
	table.NativeMySQLFingerprint = table.NativeMySQLDigest()
	require.ErrorContains(t, prepareRepairExecution(j, b, &table), "删除")
	table.Units[0].Status = "succeeded"
	require.NoError(t, prepareRepairExecution(j, b, &table))
	require.False(t, table.Units[0].Selected)
	require.True(t, table.Units[1].Selected)
}
