package handler

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Called for each registered assessment direction, alongside the legacy payload.
func checkAssessmentSelection(t *testing.T, src, dst *store.Connection) {
	t.Helper()
	endpoint := func(c *store.Connection, catalog, schema string) (string, string) {
		switch c.DBType {
		case "oracle", "dameng":
			return c.Database, schema
		case "mysql", "mongodb":
			return catalog, ""
		}
		return catalog, schema
	}
	s := migrationSelection{SourceDefaultCatalog: src.Database, TargetDefaultCatalog: dst.Database}
	s.SourceCatalog, s.SourceSchema = endpoint(src, "sales", "orders")
	s.TargetCatalog, s.TargetSchema = endpoint(dst, "archive", "HISTORY")
	cfg := assessmentConfig{Scope: &s, SrcConnID: src.ID, DstConnID: dst.ID, SrcDatabase: s.SourceSchema, TargetSchema: s.TargetSchema, MigrateMode: "all", MigrateContent: "both"}
	if src.DBType == "mysql" || src.DBType == "sqlserver" {
		cfg.SrcDatabase = s.SourceCatalog
	}
	if dst.DBType == "mysql" {
		cfg.TargetSchema = s.TargetCatalog
	}
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	w, err := prepareAssessment(raw, src.OwnerID, false, nil)
	require.NoError(t, err)
	require.Equal(t, s.SourceCatalog, w.Source.Database)
	require.Equal(t, s.SourceSchema, w.Source.SelectedSchema)
	require.Equal(t, s.TargetCatalog, w.Target.Database)
	require.Equal(t, s.TargetSchema, w.Target.SelectedSchema)
	require.Equal(t, src.Database, w.Source.SavedConnection.Database)
	require.Equal(t, dst.Database, w.Target.SavedConnection.Database)
	saved, err := json.Marshal(w.Config)
	require.NoError(t, err)
	recheck, err := prepareAssessment(nil, src.OwnerID, false, &store.AnalysisJob{ConfigJSON: string(saved)})
	require.NoError(t, err)
	require.Equal(t, w.Config, recheck.Config)
	require.Equal(t, w.Source, recheck.Source)
	require.Equal(t, w.Target, recheck.Target)
}

func TestAssessmentSelectionChecksOriginalConnectionBeforeHandoff(t *testing.T) {
	a := newAssessmentClient(t)
	c := &store.Connection{Name: "shared", OwnerID: 3, DBType: "postgres", Host: "127.0.0.1", Database: "main", Password: "sensitiveValue"}
	require.NoError(t, store.CreateConnection(c))
	scope := &migrationSelection{SourceCatalog: "sales", TargetCatalog: "warehouse", SourceSchema: "east", TargetSchema: "west", SourceDefaultCatalog: "main", TargetDefaultCatalog: "main"}
	cfg := assessmentConfig{Scope: scope, SrcConnID: c.ID, DstConnID: c.ID, SrcDatabase: "east", TargetSchema: "west", MigrateMode: "all"}
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	w, err := prepareAssessment(raw, 3, false, nil)
	require.NoError(t, err)
	snapshot, err := json.Marshal(w.Config)
	require.NoError(t, err)
	require.NotContains(t, string(snapshot), c.Password)
	require.Contains(t, string(snapshot), compareFingerprint(c))
	job := &store.AnalysisJob{Kind: "assessment", JobID: "temporary", OwnerID: 3, SourceType: "postgres", TargetType: "postgres", Endpoints: analysisEndpoints(w.Source, w.Target), ConfigJSON: string(snapshot), Status: "done", ReportJSON: "{}"}
	require.NoError(t, store.CreateAnalysisJob(job))
	a.do("GET", "temporary?for_migration=true", "user", "", 200)
	require.NoError(t, store.DB.Model(c).Update("password", "rotated").Error)
	a.do("GET", "temporary?for_migration=true", "user", "", 200)
	for _, column := range []string{"host", "username", "database"} {
		original := map[string]string{"host": "127.0.0.1", "username": "", "database": "main"}[column]
		require.NoError(t, store.DB.Model(c).Update(column, "changed").Error)
		a.do("GET", "temporary?for_migration=true", "user", "", 409)
		_, err = prepareAssessment(nil, 3, false, job)
		require.Error(t, err)
		require.NoError(t, store.DB.Model(c).Update(column, original).Error)
	}
	require.Contains(t, a.do("GET", "temporary", "user", "", 200).Body.String(), "warehouse")
	var n int64
	require.NoError(t, store.DB.Model(&store.AnalysisJob{}).Count(&n).Error)
	require.EqualValues(t, 1, n)
}

func TestMigrationSelectionRejectsConflictingOrIncompleteScopes(t *testing.T) {
	src := &store.Connection{DBType: "sqlserver", Database: "main"}
	dst := &store.Connection{DBType: "mongodb", Database: "defaultdb", Host: "localhost", Port: 27017}
	s := migrationSelection{SourceDefaultCatalog: "main", TargetDefaultCatalog: "defaultdb", SourceCatalog: "shop", TargetCatalog: "warehouse", SourceSchema: "sales"}
	for _, change := range []func(*migrationSelection){
		func(s *migrationSelection) { s.SourceCatalog = "other" },
		func(s *migrationSelection) { s.SourceSchema = "" },
		func(s *migrationSelection) { s.SourceSchema = "sys" },
		func(s *migrationSelection) { s.TargetCatalog = "" },
		func(s *migrationSelection) { s.TargetSchema = "public" },
		func(s *migrationSelection) { s.SourceFingerprint = "old" },
		func(s *migrationSelection) { s.TargetDefaultCatalog = "changed" },
	} {
		bad := s
		change(&bad)
		_, _, err := bad.resolve(src, dst, "shop", "")
		require.Error(t, err)
	}
	source, target, err := s.resolve(src, dst, "shop", "")
	require.NoError(t, err)
	require.Equal(t, "main", src.Database)
	require.Equal(t, "defaultdb", dst.Database)
	require.Equal(t, "sales", source.SelectedSchema)
	confirm := &mongoExpectedTarget{Database: "defaultdb", Host: dst.Host, Port: dst.Port}
	req := startDataMigrationRequest{MigrateMode: "all", MongoWriteMode: "overwrite", MongoExpectedTarget: confirm}
	require.ErrorContains(t, req.resolveMongoOptions(source, target), "目标连接已变化")
	confirm.Database = "warehouse"
	require.NoError(t, req.resolveMongoOptions(source, target))
	for _, product := range []string{"oracle", "dameng"} {
		_, err := migrationCatalogCopy(&store.Connection{DBType: product, Database: "service"}, "other")
		require.Error(t, err)
	}
}

func TestMigrationObjectSelection(t *testing.T) {
	saved := &store.Connection{DBType: "sqlserver", Database: "main"}
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"database=shop&catalog=shop&source_schema=west", 200},
		{"database=shop&catalog=shop", 400},
		{"database=main&catalog=shop&source_schema=west", 400},
		{"database=shop&catalog=shop&source_schema=*", 400},
		{"database=shop&catalog=shop&source_schema=sys", 400},
	} {
		r := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(r)
		c.Request = httptest.NewRequest("GET", "/?"+tc.query, nil)
		conn, ok := migrationMetadataConnection(c, saved, true)
		require.Equal(t, tc.status, r.Code)
		require.Equal(t, tc.status == 200, ok)
		if ok {
			require.Equal(t, "shop", conn.Database)
			require.Equal(t, "west", conn.SelectedSchema)
		}
		require.Equal(t, "main", saved.Database)
		require.Empty(t, saved.SelectedSchema)
	}
}

func TestAssessmentExportsAndComparesExactScope(t *testing.T) {
	makeJob := func(catalog, schema string) *store.AnalysisJob {
		cfg := assessmentConfig{
			Scope:       &migrationSelection{SourceCatalog: catalog, SourceSchema: schema, TargetCatalog: "warehouse", TargetSchema: "sales"},
			SrcDatabase: catalog, TargetSchema: "sales", MigrateMode: "all", MigrateContent: "both",
		}
		data, err := json.Marshal(cfg)
		require.NoError(t, err)
		return &store.AnalysisJob{SourceName: "A", SourceType: "sqlserver", TargetName: "B", TargetType: "postgres",
			ConfigJSON: string(data), ReportJSON: "{}", Endpoints: "shared"}
	}
	job := makeJob("sales", "sales")
	f, err := assessmentExcel(job)
	require.NoError(t, err)
	defer f.Close()
	rows, err := f.GetRows("评估概览")
	require.NoError(t, err)
	require.Contains(t, rows, []string{"源端", "A (sqlserver) · sales / Schema sales"})
	require.Contains(t, rows, []string{"目标端", "B (postgres) · warehouse / Schema sales"})
	report := &datamigrate.AssessmentReport{ReportVersion: 2}
	require.Empty(t, assessmentScopeDifference(job, makeJob("sales", "sales"), report, report))
	require.NotEmpty(t, assessmentScopeDifference(job, makeJob("archive", "sales"), report, report))
	require.NotEmpty(t, assessmentScopeDifference(job, makeJob("sales", "dbo"), report, report))
}
