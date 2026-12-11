package datamigrate

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPGXuguPresetRoutinesIntegration(t *testing.T) {
	srcDSN, dstDSN := os.Getenv("PGXUGU_TEST_SOURCE_DSN"), os.Getenv("PGXUGU_TEST_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("requires PGXUGU_TEST_SOURCE_DSN and PGXUGU_TEST_TARGET_DSN with schema creation permissions")
	}
	product := os.Getenv("PGXUGU_TEST_PRODUCT")
	if product == "" {
		product = "postgres"
	}
	require.True(t, source.IsPGFamily(product), "unsupported source product %q", product)
	driver := "postgres"
	switch product {
	case "gaussdb":
		driver = "opengauss"
	case "highgo":
		driver = "highgo"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pg, err := sql.Open(driver, srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	xg, err := sql.Open("xugu", dstDSN+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { _ = xg.Close() })
	prefix := "pgrtn_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	xugu := dialect.NewXugu()
	newSchema := func(t *testing.T, db *sql.DB, quotedName string) {
		t.Helper()
		_, err := db.ExecContext(ctx, "CREATE SCHEMA "+quotedName)
		require.NoError(t, err)
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := db.ExecContext(cleanupCtx, "DROP SCHEMA "+quotedName+" CASCADE")
			require.NoError(t, err)
		})
	}
	exec := func(t *testing.T, db *sql.DB, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, "%s", statement)
	}
	newReader := func(t *testing.T, schema string) *source.PostgresReader {
		t.Helper()
		r, err := source.NewPostgresProductForXuguContext(ctx, product, driver, srcDSN, schema, source.ConnPoolConfig{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	newWriter := func(t *testing.T, schema string) *target.XuguWriter {
		t.Helper()
		newSchema(t, xg, xugu.QuoteIdent(schema))
		w, err := target.NewXuguWriter(dstDSN, schema, target.ConnPoolConfig{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		return w
	}
	job := func(reader source.Reader, writer target.Writer, config Config) *Migrator {
		return NewMigrator(reader, writer, &Job{LogCh: make(chan string, 512)}, config)
	}
	routineCount := func(t *testing.T, schema string) int {
		t.Helper()
		var count int
		require.NoError(t, xg.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_PROCEDURES p JOIN ALL_SCHEMAS s
		 ON p.DB_ID=s.DB_ID AND p.SCHEMA_ID=s.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=?`, schema).Scan(&count))
		return count
	}

	t.Run("scoped_type_matching_and_reuse", func(t *testing.T) {
		schema, other := prefix, prefix+"_other"
		newSchema(t, pg, source.QuotePGIdent(schema))
		newSchema(t, pg, source.QuotePGIdent(other))
		src := func(name string) string { return source.QuotePGIdent(schema) + "." + source.QuotePGIdent(name) }
		otherSrc := func(name string) string { return source.QuotePGIdent(other) + "." + source.QuotePGIdent(name) }
		for _, statement := range []string{
			"CREATE TABLE " + src("items") + " (id integer PRIMARY KEY)",
			"INSERT INTO " + src("items") + " VALUES (7)",
			"CREATE VIEW " + src("picked") + " AS SELECT i.id FROM " + src("items") + " i",
			"CREATE VIEW " + src("untouched") + " AS SELECT i.id FROM " + src("items") + " i",
			"CREATE FUNCTION " + src("GeT_UuId") + `() RETURNS varchar LANGUAGE plpgsql AS $$ BEGIN RETURN 'source-only'; END; $$`,
			"CREATE FUNCTION " + src("GeT_UuId") + `(v integer) RETURNS varchar LANGUAGE plpgsql AS $$ BEGIN RETURN 'overload'; END; $$`,
			"CREATE FUNCTION " + src("get_uuid") + `(v varchar) RETURNS varchar LANGUAGE plpgsql AS $$ BEGIN RETURN 'other spelling'; END; $$`,
			"CREATE PROCEDURE " + src("GetQingDanRCJGL_Proc") + `() LANGUAGE plpgsql AS $$ BEGIN NULL; END; $$`,
			"CREATE FUNCTION " + src("AutoMarkCount") + `() RETURNS integer LANGUAGE plpgsql AS $$ BEGIN RETURN 1; END; $$`,
			"CREATE PROCEDURE " + src("GetDate") + `() LANGUAGE plpgsql AS $$ BEGIN NULL; END; $$`,
			"CREATE FUNCTION " + src("unlisted_fn") + `() RETURNS integer LANGUAGE plpgsql AS $$ BEGIN RETURN 1; END; $$`,
			"CREATE PROCEDURE " + src("unlisted_proc") + `() LANGUAGE plpgsql AS $$ BEGIN NULL; END; $$`,
			"CREATE FUNCTION " + otherSrc("NewId") + `() RETURNS integer LANGUAGE plpgsql AS $$ BEGIN RETURN 1; END; $$`,
			"CREATE PROCEDURE " + otherSrc("ChangeDataToMain") + `() LANGUAGE plpgsql AS $$ BEGIN NULL; END; $$`,
		} {
			exec(t, pg, statement)
		}
		r := newReader(t, schema)
		dstSchema := strings.ToUpper(prefix)
		w := newWriter(t, dstSchema)
		dst := func(name string) string { return xugu.QualifyTable(dstSchema, name) }
		exec(t, xg, "CREATE TABLE "+dst("items")+` ("id" INT PRIMARY KEY)`)
		cfg := Config{Content: "data_only", Mode: "include", Filter: "items", CaptureRepair: true}
		m := job(r, w, cfg)
		check := m.PreflightPartitions(ctx)
		require.True(t, check.CanStart, "%+v", check)
		require.Zero(t, routineCount(t, dstSchema))
		report := m.Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, report.Data.Success)
		require.NotNil(t, report.CompatibilityFunctions)
		require.Equal(t, 2, report.CompatibilityFunctions.Created)
		require.Len(t, report.CompatibilityFunctions.Items, 2)
		require.Equal(t, "get_uuid", report.CompatibilityFunctions.Items[0].Name)
		require.Equal(t, "function", report.CompatibilityFunctions.Items[0].Kind)
		require.Equal(t, "getqingdanrcjgl_proc", report.CompatibilityFunctions.Items[1].Name)
		require.Equal(t, "procedure", report.CompatibilityFunctions.Items[1].Kind)
		require.Equal(t, 2, routineCount(t, dstSchema))
		var token string
		require.NoError(t, xg.QueryRowContext(ctx, "SELECT "+dst("get_uuid")+"() FROM DUAL").Scan(&token))
		_, err := uuid.Parse(token)
		require.NoError(t, err, "target executes the Xugu body instead of the source definition")

		cfg.Content, cfg.OverwriteExisting = "both", true
		report = job(r, w, cfg).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 2, report.CompatibilityFunctions.Reused)
		var count int
		require.NoError(t, xg.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+dst("items")+` WHERE "id"=7`).Scan(&count))
		require.Equal(t, 1, count)

		viewSchema := dstSchema + "_VIEW"
		vw := newWriter(t, viewSchema)
		viewTarget := func(name string) string { return xugu.QualifyTable(viewSchema, name) }
		exec(t, xg, "CREATE TABLE "+viewTarget("items")+` ("id" INT PRIMARY KEY)`)
		exec(t, xg, "INSERT INTO "+viewTarget("items")+" VALUES (17)")
		cfg.ViewNames = []string{"picked"}
		vm := job(r, vw, cfg)
		check = vm.PreflightPartitions(ctx)
		require.True(t, check.CanStart, "%+v", check)
		require.Zero(t, routineCount(t, viewSchema))
		for _, status := range []string{"created", "reused"} {
			report, views := vm.RunSelectedViews(ctx)
			require.False(t, report.HasFailures(), "%+v / %+v", report, views)
			require.Equal(t, 1, report.Views.Success)
			require.Len(t, report.CompatibilityFunctions.Items, 2)
			for _, item := range report.CompatibilityFunctions.Items {
				require.Equal(t, status, item.Status)
			}
		}
		require.NoError(t, xg.QueryRowContext(ctx, `SELECT "id" FROM `+viewTarget("picked")).Scan(&count))
		require.Equal(t, 17, count)
		require.NoError(t, xg.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_VIEWS v JOIN ALL_SCHEMAS s
		 ON v.DB_ID=s.DB_ID AND v.SCHEMA_ID=s.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND LOWER(v.VIEW_NAME)='untouched'`, viewSchema).Scan(&count))
		require.Zero(t, count)
	})

	t.Run("selected_relation_owns_name", func(t *testing.T) {
		schema := prefix + "_conflict"
		newSchema(t, pg, source.QuotePGIdent(schema))
		src := func(name string) string { return source.QuotePGIdent(schema) + "." + source.QuotePGIdent(name) }
		for _, statement := range []string{
			"CREATE TABLE " + src("get_uuid") + " (id integer PRIMARY KEY)",
			"INSERT INTO " + src("get_uuid") + " VALUES (73)",
			"CREATE VIEW " + src("getdate") + " AS SELECT CASE WHEN id>0 THEN 1 ELSE 0 END AS flag FROM " + src("get_uuid"),
			"CREATE FUNCTION " + src("GeT_UuId") + `() RETURNS varchar LANGUAGE plpgsql AS $$ BEGIN RETURN 'source-only'; END; $$`,
			"CREATE FUNCTION " + src("GetDate") + `() RETURNS integer LANGUAGE plpgsql AS $$ BEGIN RETURN 1; END; $$`,
		} {
			exec(t, pg, statement)
		}
		r := newReader(t, schema)
		dstSchema := strings.ToUpper(schema)
		w := newWriter(t, dstSchema)
		cfg := Config{Content: "both", Mode: "include", Filter: "get_uuid", CaptureRepair: true}
		report := job(r, w, cfg).Run(ctx)
		require.True(t, report.HasFailures())
		require.Equal(t, 1, report.Tables.Success)
		require.Equal(t, 1, report.Data.Success)
		require.Equal(t, 1, report.CompatibilityFunctions.Created)
		require.Equal(t, 1, report.CompatibilityFunctions.Failed)
		require.Equal(t, "get_uuid", report.CompatibilityFunctions.Items[0].Name)
		require.Contains(t, report.CompatibilityFunctions.Items[0].Error, "本次选择的表或视图")
		var id int
		require.NoError(t, xg.QueryRowContext(ctx, `SELECT "id" FROM `+xugu.QualifyTable(dstSchema, "get_uuid")).Scan(&id))
		require.Equal(t, 73, id)

		viewSchema := dstSchema + "_VIEW"
		vw := newWriter(t, viewSchema)
		cfg.ViewNames = []string{"getdate"}
		report, views := job(r, vw, cfg).RunSelectedViews(ctx)
		require.True(t, report.HasFailures())
		require.Equal(t, 1, report.Views.Failed)
		require.Len(t, views, 1)
		require.Equal(t, 1, report.CompatibilityFunctions.Created)
		require.Equal(t, 1, report.CompatibilityFunctions.Failed)
		require.Equal(t, "getdate", report.CompatibilityFunctions.Items[1].Name)
		require.Contains(t, report.CompatibilityFunctions.Items[1].Error, "本次选择的表或视图")
		require.Equal(t, 1, routineCount(t, viewSchema))
	})
}
