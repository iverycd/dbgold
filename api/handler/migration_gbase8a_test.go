package handler

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func TestGBase8aConnectionAndCapabilities(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	GetSupportedPairs(c)
	var pairs []SupportedPair
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pairs))
	var sources []string
	for _, pair := range pairs {
		require.NotEqual(t, "gbase8a", pair.Source)
		if pair.Target == "gbase8a" {
			sources = append(sources, pair.Source)
			require.True(t, isGBase8aPair(pair.Source, pair.Target))
			require.False(t, isSQLMigrationPair(pair.Source, pair.Target))
			require.Equal(t, pair.Source == "mysql", pair.SupportsRoutines)
			require.True(t, pair.SupportsViewMigration)
			require.False(t, pair.SupportsCheckConstraints || pair.SupportsTriggers || pair.SupportsFullSchema)
		}
	}
	require.ElementsMatch(t, []string{"mysql", "oracle", "postgres"}, sources)
	require.False(t, isGBase8aPair("gbase", "gbase8a"))
	job := &store.DataMigrationJob{DstDBType: "gbase8a"}
	migrationSourceLocation(job, &store.Connection{DBType: "oracle", Username: "sales", Database: "orcl"}, "")
	require.Equal(t, "orcl", job.SourceDatabase)
	require.Equal(t, "SALES", job.SourceSchema)
	require.False(t, source.IsPGFamily("gbase8a"))
	require.True(t, source.IsPGFamily("gbase"))
	require.True(t, supportsConnectionDatabase("gbase8a"))
	driverName, query := connectionCatalogQuery("gbase8a")
	require.Equal(t, "mysql", driverName)
	require.Contains(t, query, "gctmpdb")
	migrationHandlerTestDB(t)
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"cluster","host":"127.0.0.1","db_type":"gbase8a","username":"writer","password":"Q?x@/","database":"dw"}`))
	c.Set("userID", uint(7))
	CreateConnection(c)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	dst, err := store.GetConnectionOwned(1, 7, false)
	require.NoError(t, err)
	require.Equal(t, 5258, dst.Port)
	cfg, err := mysql.ParseDSN(buildDSN(dst))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:5258", cfg.Addr)
	require.Equal(t, "Q?x@/", cfg.Passwd)
	require.Equal(t, "dw", cfg.DBName)
	require.True(t, cfg.InterpolateParams)
	require.False(t, cfg.ParseTime || cfg.MultiStatements)
	other := *dst
	other.Database = "another"
	require.Equal(t, migrationScope(dst, "sales"), migrationScope(&other, "SALES"))
	require.NotEqual(t, migrationScope(dst, "sales"), migrationScope(&other, "ops"))
	src := &store.Connection{DBType: "mysql", Host: "localhost", Port: 3306, Database: "source"}
	ordinary, err := mysql.ParseDSN(buildDSN(src))
	require.NoError(t, err)
	require.True(t, ordinary.ParseTime)
	gbaseSource, err := mysql.ParseDSN(mysqlDSN(src, "selected", false))
	require.NoError(t, err)
	require.Equal(t, "selected", gbaseSource.DBName)
	require.False(t, gbaseSource.ParseTime)
	_, err = buildSrcReader(dst, "", source.ConnPoolConfig{})
	require.ErrorContains(t, err, "目标库")
}

func TestGBase8aMigrationRequests(t *testing.T) {
	migrationHandlerTestDB(t)
	for _, dbType := range []string{"mysql", "gbase8a"} {
		require.NoError(t, store.CreateConnection(&store.Connection{OwnerID: 7, DBType: dbType, Name: dbType, Database: "db", Host: "127.0.0.1", Port: 1}))
	}
	call := func(h gin.HandlerFunc, fields string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"src_conn_id":1,"dst_conn_id":2,"migrate_mode":"all"`+fields+`}`))
		c.Set("userID", uint(7))
		h(c)
		return rec
	}
	for _, fields := range []string{
		`,"migrate_content":"wrong"`,
		`,"excluded_objects":[{"kind":"table","name":"T"}]`,
		`,"migrate_content":"data_only","overwrite_existing":true`,
		`,"migrate_content":"data_only","gbase8a_distributions":{"t":{"mode":"random"}}`,
		`,"gbase8a_distributions":{"t":{"mode":"hash","columns":["ID","id"]}}`,
		`,"gbase8a_distributions":{"t":{"mode":"hash"}}`,
		`,"gbase8a_distributions":{"t":{"mode":"unknown"}}`,
		`,"gbase8a_distributions":{"t":{"mode":"replicated","columns":["x"]}}`,
		`,"validate_data":true`, `,"migrate_triggers":true`, `,"migrate_routines":true`,
		`,"view_names":[" "]`, `,"table_names":["t"]`,
		`,"migrate_objects":["functions"]`, `,"migrate_objects":["comments"]`,
		`,"migrate_objects":["indexes"],"table_names":["t"],"view_names":["v"]`,
	} {
		for _, h := range []gin.HandlerFunc{StartDataMigration, PreflightDataMigration} {
			res := call(h, fields)
			require.Equal(t, http.StatusBadRequest, res.Code, "%s: %s", fields, res.Body.String())
		}
	}
	for _, kind := range []string{"primary_keys", "foreign_keys", "check_constraints", "sequences", "triggers", "events"} {
		fields := `,"migrate_objects":["` + kind + `"],"table_names":["t"]`
		require.Equal(t, http.StatusBadRequest, call(StartObjectMigration, fields).Code, kind)
		require.Equal(t, http.StatusBadRequest, call(PreflightDataMigration, fields).Code, kind)
	}
	require.Equal(t, http.StatusBadRequest, call(MigrateViews, `,"view_names":[" "]`).Code)
	require.Equal(t, http.StatusBadRequest, call(StartDataMigration, `,"view_names":["v"]`).Code)
	require.Equal(t, http.StatusBadGateway, call(PreflightDataMigration, `,"view_names":["v"]`).Code)
	var count int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.Zero(t, count)
	const spec = `{"Orders":{"mode":"hash","columns":["Org","Region"]},"Countries":{"mode":"replicated"}}`
	for _, tc := range []struct {
		fields              string
		h                   gin.HandlerFunc
		overwrite, routines bool
	}{
		{"", StartDataMigration, false, false},
		{`,"overwrite_existing":true,"gbase8a_distributions":` + spec, StartDataMigration, true, false},
		{`,"migrate_objects":["functions","procedures"],"routine_names":["calc"]`, StartObjectMigration, false, true},
		{`,"migrate_objects":["indexes","comments","functions"],"table_names":["T"],"routine_names":["calc"]`, StartObjectMigration, false, true},
	} {
		// The closed port is reached only after the request has passed validation.
		require.Equal(t, http.StatusBadGateway, call(PreflightDataMigration, tc.fields).Code, tc.fields)
		rec := call(tc.h, tc.fields)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body struct {
			ID string `json:"job_id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Eventually(t, func() bool { return datamigrate.Registry.Get(body.ID) == nil }, 3*time.Second, 5*time.Millisecond)
		job, err := store.GetDataMigrationJobWithConn(body.ID)
		require.NoError(t, err)
		require.False(t, job.MySQLNative || job.ChangeOwner || job.MigrateTriggers || job.ValidateData)
		require.Equal(t, tc.overwrite, job.OverwriteExisting)
		require.Equal(t, tc.routines, job.MigrateRoutines)
		if tc.overwrite {
			require.JSONEq(t, spec, string(job.GBase8aDistributions))
		} else {
			require.Empty(t, job.GBase8aDistributions)
		}
		if tc.routines {
			require.Equal(t, []string{"calc"}, job.RoutineNames)
			require.Equal(t, "schema_only", job.MigrateContent)
		}
	}
	invalid := startDataMigrationRequest{MigrateMode: "include", TableFilter: " , "}
	require.Error(t, invalid.resolveMigrationOptions("mysql", "gbase8a", false))
	require.Error(t, validateMySQLTableScope("exclude", "T,["))
	require.NoError(t, validateMySQLTableScope("exclude", "T,Project_*"))
	require.Error(t, validateMySQLTableScope("", ""))
	other := startDataMigrationRequest{GBase8aDistributions: map[string]target.GBase8aDistribution{"t": {Mode: "random"}}}
	require.Error(t, other.resolveMigrationOptions("mysql", "gbase", true))
}

func TestGBase8aSchemaMigrationRequests(t *testing.T) {
	for _, src := range []string{"oracle", "postgres"} {
		t.Run(src, func(t *testing.T) {
			migrationHandlerTestDB(t)
			for _, dbType := range []string{src, "gbase8a"} {
				require.NoError(t, store.CreateConnection(&store.Connection{OwnerID: 7, DBType: dbType, Name: dbType, Database: "db", Host: "127.0.0.1", Port: 1}))
			}
			call := func(h gin.HandlerFunc, fields string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"src_conn_id":1,"dst_conn_id":2,"src_database":"Sales","target_schema":"dw","migrate_mode":"all"`+fields+`}`))
				c.Set("userID", uint(7))
				h(c)
				return rec
			}
			for _, fields := range []string{
				`,"migrate_routines":true`, `,"migrate_triggers":true`, `,"validate_data":true`,
				`,"migrate_content":"data_only","gbase8a_distributions":{"t":{"mode":"random"}}`,
				`,"migrate_content":"data_only","overwrite_existing":true`,
				`,"mysql_read_strategy":"stream"`, `,"oracle_read_strategy":"stream"`,
			} {
				for _, h := range []gin.HandlerFunc{StartDataMigration, PreflightDataMigration} {
					res := call(h, fields)
					require.Equal(t, http.StatusBadRequest, res.Code, "%s: %s", fields, res.Body.String())
				}
			}
			for _, kind := range []string{"functions", "procedures", "triggers", "primary_keys", "foreign_keys", "sequences", "check_constraints"} {
				fields := `,"migrate_objects":["` + kind + `"],"table_names":["t"]`
				if kind == "functions" || kind == "procedures" {
					fields = `,"migrate_objects":["` + kind + `"],"routine_names":["f"]`
				}
				for _, h := range []gin.HandlerFunc{StartObjectMigration, PreflightDataMigration} {
					res := call(h, fields)
					require.Equal(t, http.StatusBadRequest, res.Code, "%s: %s", kind, res.Body.String())
				}
			}
			require.Equal(t, http.StatusBadRequest, call(MigrateViews, `,"view_names":[" "]`).Code)
			require.Equal(t, http.StatusBadRequest, call(StartDataMigration, `,"view_names":["v"]`).Code)
			require.Equal(t, http.StatusBadGateway, call(PreflightDataMigration, `,"view_names":["v"]`).Code)
			const spec = `{"Orders":{"mode":"hash","columns":["Org","Region"]}}`
			for _, tc := range []struct {
				fields  string
				h       gin.HandlerFunc
				content string
			}{
				{`,"overwrite_existing":true,"gbase8a_distributions":` + spec, StartDataMigration, "both"},
				{`,"migrate_content":"data_only"`, StartDataMigration, "data_only"},
				{`,"migrate_objects":["indexes","comments"],"table_names":["Orders"]`, StartObjectMigration, "schema_only"},
			} {
				// Validation should succeed before attempting the intentionally unreachable source.
				require.Equal(t, http.StatusBadGateway, call(PreflightDataMigration, tc.fields).Code, tc.fields)
				rec := call(tc.h, tc.fields)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var body struct {
					ID string `json:"job_id"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Eventually(t, func() bool { return datamigrate.Registry.Get(body.ID) == nil }, 3*time.Second, 5*time.Millisecond)
				job, err := store.GetDataMigrationJobWithConn(body.ID)
				require.NoError(t, err)
				require.Equal(t, tc.content, job.MigrateContent)
				require.Equal(t, "db", job.SrcConnDatabase)
				require.Equal(t, "Sales", job.SourceSchema)
				require.Equal(t, "dw", job.DstSchema)
				require.False(t, job.MySQLNative || job.ChangeOwner || job.MigrateRoutines || job.MigrateTriggers || job.ValidateData)
				if tc.content == "both" {
					require.True(t, job.OverwriteExisting)
					require.JSONEq(t, spec, string(job.GBase8aDistributions))
				} else {
					require.Empty(t, job.GBase8aDistributions)
				}
			}
		})
	}
}

// This opt-in probe issues only catalog reads against an isolated cluster.
func TestGBase8aHandlerConnectionIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_GBASE8A_TEST_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_GBASE8A_TEST_DSN for a GCluster test database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	host, p, err := net.SplitHostPort(cfg.Addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(p)
	require.NoError(t, err)
	conn := &store.Connection{DBType: "gbase8a", Host: host, Port: port, Database: cfg.DBName, Username: cfg.User, Password: cfg.Passwd}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, testDatabaseConnection(ctx, conn))
	databases, err := queryConnectionCatalogs(ctx, conn)
	require.NoError(t, err)
	require.Contains(t, databases, cfg.DBName)
	require.NotContains(t, databases, "gctmpdb")
	w, err := buildDstWriterContext(ctx, conn, cfg.DBName, target.ConnPoolConfig{}, "mysql")
	require.NoError(t, err)
	defer w.Close()
	actual, err := target.ResolveRepairSchema(ctx, w)
	require.NoError(t, err)
	require.True(t, strings.EqualFold(cfg.DBName, actual))
}
