package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/datamigrate"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func scopedHistoryJob(t *testing.T, src, dst *store.Connection) *store.DataMigrationJob {
	t.Helper()
	j := &store.DataMigrationJob{
		JobID: "scoped", OwnerID: 1, Status: "done", MigrateMode: "all", MigrateContent: "both",
		SrcConnID: src.ID, SrcDBType: src.DBType, SrcConnName: src.Name, SrcConnHost: src.Host, SrcConnPort: src.Port, SrcConnUsername: src.Username,
		DstConnID: dst.ID, DstDBType: dst.DBType, DstConnName: dst.Name, DstConnHost: dst.Host, DstConnPort: dst.Port, DstConnUsername: dst.Username,
	}
	recordMigrationScope(j, src, dst)
	require.NoError(t, store.CreateDataMigrationJob(j))
	if dst.DBType != "mongodb" {
		require.NoError(t, persistMigrationManifest(j, src, dst, datamigrate.RepairManifest{
			Config: datamigrate.Config{Content: "both", TargetSchema: j.DstSchema, TargetDBType: dst.DBType},
		}))
	}
	stored, err := store.GetDataMigrationJob(j.JobID)
	require.NoError(t, err)
	return stored
}

func TestRepairRestoresSeparateCatalogsOnSharedConnection(t *testing.T) {
	saved := seedDatabaseConnection(t)
	src, err := selectedMigrationEndpoint(saved, "orders", "sales", saved.Database, "")
	require.NoError(t, err)
	dst, err := selectedMigrationEndpoint(saved, "archive", "sales", saved.Database, "")
	require.NoError(t, err)
	j := scopedHistoryJob(t, src, dst)
	detail, err := store.GetDataMigrationJobWithConn(j.JobID)
	require.NoError(t, err)
	require.Equal(t, "orders", detail.SrcConn.Database)
	require.Equal(t, "archive", detail.DstConn.Database)
	require.Equal(t, "sales", detail.SourceSchema)
	require.Equal(t, "sales", detail.DstSchema)
	require.NotEmpty(t, j.SavedSourceFingerprint)
	require.NotContains(t, repairJSON(detail), j.SavedSourceFingerprint)
	require.NotContains(t, repairJSON(src), saved.Password)
	require.NotContains(t, repairJSON(src), saved.Database)
	require.NotContains(t, repairJSON(src), src.SelectedSchema)

	// Rebinding accepts the original endpoint with rotated credentials. It
	// must not turn the saved default into the execution database.
	replacement := *saved
	replacement.ID, replacement.Password = 0, "rotated"
	require.NoError(t, store.CreateConnection(&replacement))
	body := repairJSON(gin.H{"src_conn_id": replacement.ID, "dst_conn_id": replacement.ID})
	w := repairRequest(t, http.MethodPut, "/jobs/scoped/repairs/binding", body, 1, UpdateMigrationRepairBinding)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	b, err := store.GetMigrationRepairBinding(j.JobID)
	require.NoError(t, err)
	require.Equal(t, connectionFingerprint(src), b.SourceFingerprint)
	require.Equal(t, connectionFingerprint(dst), b.TargetFingerprint)
	ctx, _ := gin.CreateTestContext(nil)
	ctx.Set("userID", uint(1))
	ctx.Set("role", "user")
	sourceCopy, targetCopy, err := resolveRepairConnections(ctx, j, b, true)
	require.NoError(t, err)
	require.Equal(t, "orders", sourceCopy.Database)
	require.Equal(t, "archive", targetCopy.Database)
	require.Equal(t, replacement.Password, sourceCopy.Password)
	require.Equal(t, replacement.ID, targetCopy.ID)
	require.False(t, pgFamilySameEndpoint(sourceCopy, targetCopy))
	require.Equal(t, saved.Database, targetCopy.SavedConnection.Database)
	cfg, err := compareMigrationConfig(j, 1, false)
	require.NoError(t, err)
	require.Equal(t, "orders", cfg.Source.Catalog)
	require.Equal(t, "archive", cfg.Target.Catalog)
	require.Equal(t, "sales", cfg.Target.Namespace)
	work, err := prepareDataCompare([]byte(repairJSON(cfg)), 1, false, nil)
	require.NoError(t, err)
	require.Equal(t, "orders", work.Source.Database)
	require.Equal(t, "archive", work.Target.Database)
	unchanged, err := store.GetConnection(replacement.ID)
	require.NoError(t, err)
	require.Equal(t, saved.Database, unchanged.Database)
	require.Nil(t, unchanged.SavedConnection)
	require.Empty(t, unchanged.SelectedSchema)

	conflict := *b
	conflict.TargetSchema = "other"
	_, _, err = resolveRepairConnections(ctx, j, &conflict, true)
	require.ErrorContains(t, err, "范围不一致")
	changed := replacement
	changed.Database = "orders"
	_, err = restoreMigrationConnection(j, b, &changed, true)
	require.ErrorContains(t, err, "已变化")
	_, err = compareMigrationConfig(j, 2, false)
	require.ErrorContains(t, err, "无权访问")
	require.NoError(t, store.UpdateConnection(replacement.ID, map[string]any{"host": "another-server"}))
	_, _, err = resolveRepairConnections(ctx, j, b, true)
	require.ErrorContains(t, err, "已变化")
	_, err = compareMigrationConfig(j, 1, false)
	require.ErrorContains(t, err, "已变化")
	w = repairRequest(t, http.MethodPut, "/jobs/scoped/repairs/binding", body, 1, UpdateMigrationRepairBinding)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestRepairScopedOwnersPreserveCaseOrRejectUnsafeTarget(t *testing.T) {
	oracle := &store.Connection{DBType: "oracle", Database: "instance"}
	dm := &store.Connection{DBType: "dameng"}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/?catalog=instance&database=Sales", nil)
	conn, ok := migrationMetadataConnection(c, oracle, true)
	require.True(t, ok)
	require.Equal(t, "Sales", conn.SelectedSchema)

	scope := migrationSelection{
		SourceCatalog: oracle.Database, SourceDefaultCatalog: oracle.Database,
		SourceSchema: "Sales", TargetSchema: "History",
	}
	_, _, err := scope.resolve(oracle, dm, scope.SourceSchema, scope.TargetSchema)
	require.ErrorContains(t, err, "异构迁移到达梦")
	scope.TargetSchema = "HISTORY"
	src, dst, err := scope.resolve(oracle, dm, scope.SourceSchema, scope.TargetSchema)
	require.NoError(t, err)
	j := &store.DataMigrationJob{SrcDBType: "oracle", DstDBType: "dameng"}
	recordMigrationScope(j, src, dst)
	migrationSourceLocation(j, src, "Sales")
	require.Equal(t, "Sales", j.SourceSchema)
	b := initialRepairBinding(j, "", false)
	_, err = restoreMigrationConnection(j, b, dm, false)
	require.NoError(t, err)
	j.DstSchema, b.TargetSchema = "History", "History"
	_, err = restoreMigrationConnection(j, b, dm, false)
	require.ErrorContains(t, err, "异构迁移到达梦")

	native := migrationSelection{SourceSchema: "Sales", TargetSchema: "History"}
	src, dst, err = native.resolve(dm, dm, native.SourceSchema, native.TargetSchema)
	require.NoError(t, err)
	require.Equal(t, "Sales", src.SelectedSchema)
	require.Equal(t, "History", dst.SelectedSchema)
}

func TestRepairSQLServerScopeSurvivesHistoryAndComparison(t *testing.T) {
	for _, tc := range []struct{ product, database, schema string }{
		{"oracle", "orcl", "Archive"}, {"dameng", "", "APP"}, {"mysql", "orders_copy", ""},
		{"mongodb", "orders_copy", ""}, {"postgres", "archive", "sales"}, {"oscar", "archive", "sales"},
	} {
		t.Run(tc.product, func(t *testing.T) {
			migrationHandlerTestDB(t)
			require.NoError(t, store.DB.AutoMigrate(&store.MigrationRepairBinding{}, &store.MigrationRepairObject{}, &store.DataMigrationReport{}))
			s := &store.Connection{OwnerID: 1, DBType: "sqlserver", Name: "source", Host: "src", Database: "defaultdb", Username: "reader"}
			d := &store.Connection{OwnerID: 1, DBType: tc.product, Name: "target", Host: "dst", Database: "defaultdb", Username: "writer"}
			if tc.product == "oracle" || tc.product == "dameng" {
				d.Database = tc.database
			}
			require.NoError(t, store.CreateConnection(s))
			require.NoError(t, store.CreateConnection(d))
			src, err := selectedMigrationEndpoint(s, "orders", "Sales", s.Database, "")
			require.NoError(t, err)
			dst, err := selectedMigrationEndpoint(d, tc.database, tc.schema, d.Database, "")
			require.NoError(t, err)
			j := scopedHistoryJob(t, src, dst)
			require.Equal(t, "Sales", j.SourceSchema)
			require.Equal(t, "orders", j.SourceDatabase)
			// Different readers return either a schema or a database as their
			// legacy override. Neither may replace the explicit source scope.
			for _, override := range []string{"Sales", "orders"} {
				migrationSourceLocation(j, src, override)
				require.Equal(t, "Sales", j.SourceSchema)
				require.Equal(t, "orders", j.SourceDatabase)
			}
			if tc.product != "mongodb" {
				b, err := store.GetMigrationRepairBinding(j.JobID)
				require.NoError(t, err)
				ctx, _ := gin.CreateTestContext(nil)
				ctx.Set("userID", uint(1))
				ctx.Set("role", "user")
				sc, dc, err := resolveRepairConnections(ctx, j, b, true)
				require.NoError(t, err)
				require.Equal(t, "orders", sourceOverride(b, sc.DBType))
				require.Equal(t, "Sales", sc.SelectedSchema)
				require.Equal(t, tc.database, dc.Database)
				require.Equal(t, tc.schema, dc.SelectedSchema)
			}
			cfg, err := compareMigrationConfig(j, 1, false)
			require.NoError(t, err)
			require.Equal(t, "Sales", cfg.Source.Namespace)
			require.Equal(t, "orders", cfg.Source.Catalog)
			require.Equal(t, tc.database, cfg.Target.Catalog)
			namespace := tc.schema
			if namespace == "" {
				namespace = tc.database
			}
			require.Equal(t, namespace, cfg.Target.Namespace)
			work, err := prepareDataCompare([]byte(repairJSON(cfg)), 1, false, nil)
			require.NoError(t, err)
			require.Equal(t, "orders", work.Source.Database)
			require.Equal(t, tc.database, work.Target.Database)
			if tc.product == "mongodb" {
				require.NoError(t, store.DB.Model(d).Update("mongo_auth_source", "changed").Error)
				_, err = compareMigrationConfig(j, 1, false)
				require.ErrorContains(t, err, "已变化")
			}
		})
	}
}

func TestRepairSQLServerOracleEvidenceUsesSelectedSchema(t *testing.T) {
	src, dst, j, b, _ := pgOracleEvidenceFixture(t)
	src.DBType, src.SelectedSchema = "sqlserver", "MixedSchema"
	j.SrcDBType, b.SourceFingerprint = src.DBType, connectionFingerprint(src)
	seq := source.SequenceInfo{StartValueText: "1", Native: &source.NativeSequenceInfo{
		Schema: src.SelectedSchema, Name: "ORDERS_SEQ", OracleCross: true, OracleObjectID: 12,
		IncrementBy: "1", MinValue: "1", MaxValue: "9999", CacheSize: "0",
	}}
	obj := repair.Object{ID: "seq", Kind: "sequence", Sequence: &seq, TargetName: seq.Native.Name, Schema: "APP", Status: "succeeded"}
	for _, stmt := range dialect.NewOracle().SequenceStatements("APP", seq, "") {
		obj.Units = append(obj.Units, repair.Unit{SQL: stmt.SQL, OriginalSQL: stmt.SQL, Status: "succeeded"})
	}
	require.True(t, obj.TrustedCrossOracleSequence())
	seedPGOracleEvidence(t, j, b, obj)
	for _, schema := range []string{"MixedSchema", "", "other"} {
		src.SelectedSchema = schema
		ctx, err := withCrossOracleMigrationEvidence(t.Context(), j.OwnerID, src, dst, "MixedSchema", "APP")
		require.NoError(t, err)
		require.Equal(t, schema == "MixedSchema", len(datamigrate.CrossOracleEvidence(ctx)) == 1)
	}
}
