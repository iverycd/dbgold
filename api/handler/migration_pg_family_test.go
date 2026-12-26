package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/repair"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestPGFamilyPairCapabilities(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	GetSupportedPairs(c)
	require.Equal(t, http.StatusOK, rec.Code)
	var all []SupportedPair
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &all))
	type pair struct{ src, dst string }
	pairs := map[pair]SupportedPair{}
	for _, capability := range all {
		if !isPGFamilyPair(capability.Source, capability.Target) {
			require.Equal(t, capability.Source == "mysql" && capability.Target == "gbase8a", capability.SupportsRoutines)
			continue
		}
		key := pair{capability.Source, capability.Target}
		require.NotContains(t, pairs, key)
		pairs[key] = capability
	}
	require.Len(t, pairs, 49)
	products := []string{"postgres", "gaussdb", "highgo", "vastbase", "gbase", "seabox", "kingbase"}
	for _, src := range products {
		for _, dst := range products {
			capability := pairs[pair{src, dst}]
			require.True(t, isSQLMigrationPair(src, dst), "%s -> %s", src, dst)
			require.True(t, capability.SupportsTriggers)
			require.True(t, capability.SupportsRoutines)
			require.True(t, capability.SupportsCheckConstraints)
			require.True(t, capability.SupportsViewMigration)
			require.False(t, capability.SupportsFullSchema)
		}
	}
}

func TestPGFamilyScopeAndOptions(t *testing.T) {
	src := &store.Connection{DBType: "kingbase", Host: "localhost", Port: 5432, Database: "MixedDB", Username: "reader"}
	dst := &store.Connection{DBType: "postgres", Host: "127.0.0.1", Port: 5432, Database: "MixedDB", Username: "writer"}
	require.True(t, pgFamilySameEndpoint(src, dst))
	dst.Database = "OtherDB"
	require.False(t, pgFamilySameEndpoint(src, dst))
	yes, no := true, false
	for _, content := range []string{"", "both", "schema_only", "data_only"} {
		req := startDataMigrationRequest{MigrateContent: content}
		require.NoError(t, req.resolvePGFamilyOptions(src.DBType, dst.DBType, false))
		require.False(t, req.OverwriteExisting)
		require.False(t, req.LowerCaseNames)
		require.False(t, migrationChangeOwner(src.DBType, dst.DBType, req.ChangeOwner))
		require.Equal(t, content != "data_only", resolveTriggerMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateTriggers))
		require.Equal(t, content != "data_only", resolveRoutineMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateRoutines))
		require.False(t, resolveRoutineMigration(src.DBType, dst.DBType, req.MigrateContent, &no))
		require.False(t, resolveTriggerMigration(src.DBType, dst.DBType, req.MigrateContent, &no))
	}
	require.True(t, migrationChangeOwner(src.DBType, dst.DBType, &yes))
	require.True(t, migrationChangeOwner("mysql", dst.DBType, nil))
	for _, invalid := range []startDataMigrationRequest{
		{MigrateContent: "unsupported"},
		{MigrateContent: "data_only", OverwriteExisting: true},
		{MigrateContent: "data_only", MigrateTriggers: &yes},
		{MigrateContent: "data_only", MigrateRoutines: &yes},
		{MigrateContent: "schema_only", ValidateData: true},
	} {
		require.Error(t, invalid.resolvePGFamilyOptions(src.DBType, dst.DBType, true))
		require.Error(t, invalid.resolvePGFamilyOptions(src.DBType, dst.DBType, false))
	}
}

func TestPGFamilySelectionPreservesSignaturesAndViewScope(t *testing.T) {
	sigs := []string{"Calc(integer, text)", "Calc(text)"}
	for _, tc := range []struct {
		objects, tables, routines []string
		valid                     bool
	}{
		{[]string{"functions"}, nil, sigs, true},
		{[]string{"functions", "procedures", "triggers"}, []string{"Events"}, sigs, true},
		{[]string{"triggers"}, []string{"Events"}, nil, true},
		{[]string{"triggers"}, nil, nil, false},
		{[]string{"triggers"}, []string{" "}, nil, false},
		{[]string{"functions", "indexes"}, nil, sigs, false},
		{[]string{"functions"}, []string{"Events"}, sigs, false},
		{[]string{"functions"}, nil, nil, false},
		{[]string{"functions"}, nil, []string{""}, false},
		{[]string{"indexes"}, []string{"Events"}, sigs, false},
	} {
		err := validateMigrationSelection("postgres", "highgo", tc.objects, tc.tables, tc.routines)
		require.Equal(t, tc.valid, err == nil, "%+v", tc)
		req := startDataMigrationRequest{MigrateObjects: tc.objects, TableNames: tc.tables, RoutineNames: tc.routines}
		require.Error(t, req.resolvePGFamilyOptions("postgres", "highgo", false))
		err = req.resolvePGFamilyOptions("postgres", "highgo", true)
		require.Equal(t, tc.valid, err == nil, "%+v", tc)
		if tc.valid {
			require.Equal(t, "schema_only", req.MigrateContent)
			require.Equal(t, tc.routines, req.RoutineNames)
			require.Equal(t, selectsRoutines(tc.objects), *req.MigrateRoutines)
			require.Equal(t, slices.Contains(tc.objects, "triggers"), *req.MigrateTriggers)
		}
	}
	require.Error(t, validateMigrationSelection("postgres", "mysql", []string{"functions"}, nil, sigs))
	req := startDataMigrationRequest{ViewNames: []string{"OneView"}, OverwriteExisting: true}
	require.NoError(t, req.resolvePGFamilyOptions("postgres", "postgres", true))
	require.False(t, *req.MigrateRoutines)
	require.False(t, *req.MigrateTriggers)
	require.False(t, req.OverwriteExisting)
	require.Equal(t, []string{"OneView"}, req.ViewNames)
}

func TestPGFamilyBatchOptionsAndTemplate(t *testing.T) {
	parse := func(form string) batchOptions {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
		c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return parseBatchOptions(c)
	}
	opts := parse("")
	pg, err := opts.forPGFamily("highgo", "postgres")
	require.NoError(t, err)
	require.False(t, pg.LowerCaseNames)
	require.False(t, pg.changeOwnerFor("postgres"))
	require.False(t, pg.OverwriteExisting)
	require.True(t, pg.triggersFor("highgo", "postgres"))
	require.True(t, opts.changeOwnerFor("postgres"))
	require.True(t, opts.LowerCaseNames)
	opts = parse("migrate_content=schema_only&overwrite_existing=true&change_owner=true&lower_case_names=true&migrate_triggers=false&pg_family_overwrite_existing=false&pg_family_lower_case_names=false&pg_family_migrate_triggers=true&pg_family_change_owner=false&migrate_routines=false")
	pg, err = opts.forPGFamily("postgres", "kingbase")
	require.NoError(t, err)
	require.False(t, pg.LowerCaseNames)
	require.False(t, pg.OverwriteExisting)
	require.False(t, pg.changeOwnerFor("kingbase"))
	require.True(t, pg.triggersFor("postgres", "kingbase"))
	require.False(t, resolveRoutineMigration("postgres", "kingbase", pg.MigrateContent, pg.MigrateRoutines))
	legacy, err := opts.forPGFamily("mysql", "kingbase")
	require.NoError(t, err)
	require.Equal(t, opts, legacy)
	require.False(t, legacy.triggersFor("mysql", "kingbase"))
	_, err = parse("migrate_content=data_only&pg_family_overwrite_existing=true").forPGFamily("gbase", "seabox")
	require.Error(t, err)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	DownloadBatchTemplate(c)
	f, err := excelize.OpenReader(rec.Body)
	require.NoError(t, err)
	defer f.Close()
	rows, err := f.GetRows("db_config")
	require.NoError(t, err)
	require.Equal(t, append(slices.Clone(batchHeaders), "source_schema"), rows[0])
	parsed, err := parseBatchExcel(f)
	require.NoError(t, err)
	require.True(t, parsed[0].Supported)
	require.Empty(t, parsed[0].SrcSchema)
}

// Closed loopback ports let the real API enqueue a task and persist its options
// while ensuring startup stops before reaching any external database.
func TestPGFamilyEndpointsPersistExactlyOneJobPerSubmission(t *testing.T) {
	migrationHandlerTestDB(t)
	src := &store.Connection{OwnerID: 7, Name: "source", DBType: "postgres", Host: "127.0.0.1", Port: 1, Database: "sourceDB"}
	dst := &store.Connection{OwnerID: 7, Name: "target", DBType: "kingbase", Host: "127.0.0.1", Port: 1, Database: "targetDB"}
	require.NoError(t, store.CreateConnection(src))
	require.NoError(t, store.CreateConnection(dst))
	post := func(handler gin.HandlerFunc, extra map[string]any, code int) *store.DataMigrationJob {
		t.Helper()
		extra["src_conn_id"], extra["dst_conn_id"] = src.ID, dst.ID
		extra["src_database"], extra["target_schema"] = "SrcSchema", "DstSchema"
		body, err := json.Marshal(extra)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("userID", uint(7))
		c.Set("role", "user")
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		handler(c)
		require.Equal(t, code, rec.Code, rec.Body.String())
		if code != http.StatusOK {
			return nil
		}
		var id struct {
			JobID string `json:"job_id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &id))
		require.NotEmpty(t, id.JobID)
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(id.JobID) == nil }, 5*time.Second, time.Millisecond*5)
		job, err := store.GetDataMigrationJob(id.JobID)
		require.NoError(t, err)
		require.Equal(t, "failed", job.Status)
		require.Equal(t, "sourceDB", job.SrcConnDatabase)
		require.Equal(t, "sourceDB", job.SourceDatabase)
		require.Equal(t, "SrcSchema", job.SourceSchema)
		require.Equal(t, "DstSchema", job.DstSchema)
		return job
	}
	sigs := []string{"Calc(integer, text)", "Calc(text)"}
	post(PreflightDataMigration, map[string]any{"migrate_mode": "all", "migrate_objects": []string{"functions"}, "routine_names": sigs}, http.StatusBadGateway)
	post(StartObjectMigration, map[string]any{"migrate_objects": []string{"indexes"}}, http.StatusBadRequest)
	post(StartObjectMigration, map[string]any{"migrate_objects": []string{"procedures"}}, http.StatusBadRequest)
	post(StartDataMigration, map[string]any{"migrate_mode": "all", "migrate_content": "data_only", "overwrite_existing": true}, http.StatusBadRequest)
	job := post(StartDataMigration, map[string]any{"migrate_mode": "all"}, http.StatusOK)
	require.True(t, job.MigrateTriggers)
	require.True(t, job.MigrateRoutines)
	require.False(t, job.OverwriteExisting)
	require.False(t, job.ChangeOwner)
	job = post(StartDataMigration, map[string]any{"migrate_mode": "include", "table_filter": "Foo", "overwrite_existing": true, "migrate_routines": false, "migrate_triggers": false, "change_owner": true}, http.StatusOK)
	require.True(t, job.OverwriteExisting)
	require.True(t, job.ChangeOwner)
	require.False(t, job.MigrateTriggers)
	require.False(t, job.MigrateRoutines)
	job = post(StartObjectMigration, map[string]any{"migrate_objects": []string{"functions"}, "routine_names": sigs}, http.StatusOK)
	require.True(t, job.MigrateRoutines)
	require.False(t, job.MigrateTriggers)
	require.Equal(t, "functions", job.MigrateObjects)
	require.Equal(t, sigs, job.RoutineNames)
	var count int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.EqualValues(t, 3, count)
	for _, tc := range []struct {
		user uint
		kind string
		code int
	}{{9, "functions", 404}, {7, "unknown", 400}, {7, "functions,procedures", 502}} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("userID", tc.user)
		c.Set("role", "user")
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(src.ID)}}
		c.Request = httptest.NewRequest(http.MethodGet, "/routines?kinds="+tc.kind, nil)
		ListConnectionRoutines(c)
		require.Equal(t, tc.code, rec.Code, rec.Body.String())
	}
}

func TestPGFamilyRepairAcceptsOnlyFrozenCompleteSQL(t *testing.T) {
	const definition = "CREATE FUNCTION dst.f(integer) RETURNS integer LANGUAGE sql AS $$SELECT $1 + 1$$"
	const owner = "ALTER FUNCTION dst.f(integer) OWNER TO dst"
	job := &store.DataMigrationJob{SrcDBType: "postgres", DstDBType: "kingbase"}
	binding := &store.MigrationRepairBinding{TargetSchema: "dst"}
	obj := repair.Object{ID: "f", PGFamily: true, Kind: "function", Schema: "dst", TargetName: "f(integer)", Status: "failed", Units: []repair.Unit{
		{ID: "definition", Status: "rolled_back", Selected: true, OriginalSQL: definition, SQL: definition},
		{ID: "owner", Status: "failed", Selected: true, OriginalSQL: owner, SQL: owner},
	}}
	obj.PGFamilyFingerprint = obj.PGFamilyDigest()
	require.NoError(t, prepareRepairExecution(job, binding, &obj))
	require.True(t, obj.Units[0].Selected)
	require.True(t, obj.Units[1].Selected)
	require.False(t, obj.CanEditDDL())
	require.Error(t, validateRepairObjectScope(obj, obj.Units[1:], "kingbase"))
	for _, mutate := range []func(*repair.Object){
		func(o *repair.Object) { o.Units[1].SQL = "SELECT 1" },
		func(o *repair.Object) { o.Units[1].SQL = "SELECT 1"; o.Units[1].OriginalSQL = "SELECT 1" },
		func(o *repair.Object) { o.Units[1].Status = "unknown" },
		func(o *repair.Object) { o.Units[0].Status = "succeeded" },
		func(o *repair.Object) { o.Units[0].Selected = false },
		func(o *repair.Object) { o.PGFamily = false },
		func(o *repair.Object) { o.ManualSQL = true },
		func(o *repair.Object) { o.DiagnosticOnly = true },
		func(o *repair.Object) { o.TargetName = "" },
		func(o *repair.Object) { o.Schema = "other" },
		func(o *repair.Object) { o.Units[1].Destructive = true },
	} {
		changed := obj
		changed.Units = slices.Clone(obj.Units)
		mutate(&changed)
		require.Error(t, prepareRepairExecution(job, binding, &changed))
	}
}

func TestPGFamilyMixedBatchPersistsRowOptions(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.BatchMigration{}))
	const batchID = "mixed"
	require.NoError(t, store.CreateBatchMigration(&store.BatchMigration{OwnerID: 7, BatchID: batchID, Total: 2, Status: "running"}))
	yes, no := true, false
	opts := batchOptions{
		MigrateContent: "both", LowerCaseNames: true, ChangeOwner: &yes, MigrateTriggers: &no, IntraTableParallel: 4,
		PGFamilyLowerCase: &no, PGFamilyChangeOwner: &no, PGFamilyTriggers: &yes, PGFamilyOverwrite: &yes, MigrateRoutines: &yes,
		ExcludedObjects: map[int][]datamigrate.ObjectRef{2: {{Kind: "function", Name: "Calc(integer, text)"}}},
	}
	row := batchRow{RowNum: 2, SrcDBType: "postgres", SrcHost: "127.0.0.1", SrcPort: 1, SrcDatabase: "app", SrcSchema: "SourceSchema", SrcUsername: "reader", DstDBType: "highgo", DstHost: "127.0.0.1", DstPort: 1, DstDatabase: "other", TargetSchema: "TargetSchema", DstUsername: "writer"}
	other := row
	other.RowNum, other.SrcDBType, other.SrcSchema = 3, "mysql", ""
	runBatch(batchID, 7, []batchRow{row, other}, opts)
	jobs, err := store.ListJobsByBatch(batchID)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	require.Equal(t, "app", jobs[0].SourceDatabase)
	require.Equal(t, "SourceSchema", jobs[0].SourceSchema)
	require.Equal(t, "TargetSchema", jobs[0].DstSchema)
	require.Equal(t, "both", jobs[0].MigrateContent)
	require.Equal(t, 1, jobs[0].IntraTableParallel)
	require.False(t, jobs[0].ChangeOwner)
	require.False(t, jobs[0].LowerCaseNames)
	require.True(t, jobs[0].MigrateTriggers)
	require.True(t, jobs[0].MigrateRoutines)
	require.True(t, jobs[0].OverwriteExisting)
	require.Contains(t, jobs[0].ExcludedObjects, "Calc(integer, text)")
	require.Equal(t, 4, jobs[1].IntraTableParallel)
	require.True(t, jobs[1].ChangeOwner)
	require.True(t, jobs[1].LowerCaseNames)
	require.False(t, jobs[1].MigrateTriggers)
	require.False(t, jobs[1].MigrateRoutines)
	require.False(t, jobs[1].OverwriteExisting)
	require.Empty(t, jobs[1].ExcludedObjects)
}

func TestPGFamilyRepairRecoveryUsesOnlyOriginalPrograms(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}, &store.MigrationRepairBinding{}, &store.MigrationRepairObject{}, &store.MigrationRepairAttempt{}))
	job := &store.DataMigrationJob{JobID: "pg-frozen", OwnerID: 1, Status: "failed", SrcDBType: "highgo", DstDBType: "postgres", DstSchema: "dst"}
	require.NoError(t, store.CreateDataMigrationJob(job))
	table := repair.Object{ID: "table", Kind: "table", PGFamily: true, Schema: "dst", Table: "events", TargetName: "events", Name: "events", Status: "succeeded", DataStatus: "failed"}
	const ddl = "CREATE FUNCTION dst.notify() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END; $$"
	fn := repair.Object{ID: "notify", Kind: "function", Name: "notify()", TargetName: "notify()", Schema: "dst", PGFamily: true, Status: "blocked", RequiresReview: true, Dependencies: []string{table.ID}, Units: []repair.Unit{{ID: "f", SQL: ddl, OriginalSQL: ddl, Status: "blocked", Selected: true}}}
	fn.PGFamilyFingerprint = fn.PGFamilyDigest()
	binding := &store.MigrationRepairBinding{JobID: job.JobID, TargetSchema: table.Schema, Version: 1}
	var rows []store.MigrationRepairObject
	for _, o := range []repair.Object{table, fn} {
		rows = append(rows, store.MigrationRepairObject{JobID: job.JobID, ObjectID: o.ID, ObjectJSON: repairJSON(o), Version: 1})
	}
	require.NoError(t, store.SeedMigrationRepairs(binding, rows))
	resp := repairRequest(t, http.MethodPut, "/jobs/pg-frozen/repairs/notify", `{"version":1,"reviewed":true,"mode":"manual_sql","units":[{"id":"f","sql":"SELECT 1","selected":true}]}`, 1, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
	require.Contains(t, resp.Body.String(), "原任务保存的完整 SQL")
	require.Error(t, prepareRepairExecution(job, binding, &fn), "cannot execute a dependent program before data recovery")
	related, versions, err := recoveryRelated(job, table, []string{fn.ID})
	require.NoError(t, err)
	require.Len(t, related, 1)
	require.Equal(t, ddl, related[0].Units[0].SQL)
	require.Equal(t, 1, versions[fn.ID])
	table.DataStatus = "succeeded"
	require.NoError(t, store.SaveMigrationRepairObject(job.JobID, table.ID, 1, repairJSON(table)))
	require.NoError(t, prepareRepairExecution(job, binding, &fn))
	fn.Units[0].SQL = "SELECT 1"
	require.NoError(t, store.SaveMigrationRepairObject(job.JobID, fn.ID, 1, repairJSON(fn)))
	_, _, err = recoveryRelated(job, table, []string{fn.ID})
	require.Error(t, err)
}
