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
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMySQLXuguPresetRoutinesIntegration(t *testing.T) {
	srcDSN, dstDSN := os.Getenv("MYSQL_XUGU_TEST_SOURCE_DSN"), os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("requires MYSQL_XUGU_TEST_SOURCE_DSN and MYSQL_XUGU_TEST_TARGET_DSN with schema creation permissions")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	prefix := "dbgold_routine_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	database, otherDatabase, targetSchema := prefix, prefix+"_other", strings.ToUpper(prefix)
	src, err := sql.Open("mysql", srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	dst, err := sql.Open("xugu", dstDSN+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { _ = dst.Close() })
	exec := func(db *sql.DB, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, "%s", statement)
	}
	cleanup := func(db *sql.DB, statement string) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := db.ExecContext(ctx, statement)
			require.NoError(t, err, "%s", statement)
		})
	}
	for _, name := range []string{database, otherDatabase} {
		exec(src, "CREATE DATABASE `"+name+"`")
		cleanup(src, "DROP DATABASE `"+name+"`")
	}
	xugu := dialect.NewXugu()
	exec(dst, "CREATE SCHEMA "+xugu.QuoteIdent(targetSchema))
	cleanup(dst, "DROP SCHEMA "+xugu.QuoteIdent(targetSchema)+" CASCADE")
	for _, statement := range []string{
		"CREATE TABLE `" + database + "`.`work_items` (id INT PRIMARY KEY)",
		"INSERT INTO `" + database + "`.`work_items` VALUES (7)",
		"CREATE FUNCTION `" + database + "`.`GeT_UuId`() RETURNS VARCHAR(36) DETERMINISTIC RETURN 'source-only'",
		"CREATE FUNCTION `" + database + "`.`Stuff`(a VARCHAR(20), b INT, c INT, d VARCHAR(20)) RETURNS VARCHAR(20) DETERMINISTIC RETURN 'source-only'",
		"CREATE PROCEDURE `" + database + "`.`AutoMarkCount`() SELECT 1",
		"CREATE PROCEDURE `" + database + "`.`GetDate`() SELECT 1",
		"CREATE FUNCTION `" + database + "`.`unknown_fn`() RETURNS INT DETERMINISTIC RETURN 1",
		"CREATE PROCEDURE `" + database + "`.`unknown_proc`() SELECT 1",
		"CREATE FUNCTION `" + otherDatabase + "`.`NewId`() RETURNS INT DETERMINISTIC RETURN 1",
		"CREATE VIEW `" + database + "`.`picked` AS SELECT `" + database + "`.`GeT_UuId`() AS token, `" + database + "`.`Stuff`('abcabc',1,3,'x') AS replaced",
		"CREATE VIEW `" + database + "`.`unselected` AS SELECT 1 AS number",
	} {
		exec(src, statement)
	}
	qualified := func(name string) string { return xugu.QualifyTable(targetSchema, name) }
	exec(dst, "CREATE TABLE "+qualified("work_items")+` ("id" INT PRIMARY KEY)`)
	mysqlConfig, err := mysql.ParseDSN(srcDSN)
	require.NoError(t, err)
	mysqlConfig.DBName = database
	reader, err := source.NewMySQLForXugu(mysqlConfig.FormatDSN(), database, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	writer, err := target.NewXuguWriter(dstDSN, targetSchema, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	job := func(config Config) *Migrator {
		return NewMigrator(reader, writer, &Job{LogCh: make(chan string, 256)}, config)
	}
	cfg := Config{TargetDBType: "xugu", TargetSchema: targetSchema, Mode: "include", Filter: "work_items", Content: "data_only", CaptureRepair: true}
	report := job(cfg).Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, 1, report.Data.Success)
	require.NotNil(t, report.CompatibilityFunctions)
	require.Equal(t, 3, report.CompatibilityFunctions.Created)
	require.Len(t, report.CompatibilityFunctions.Items, 3)
	require.Equal(t, "get_uuid", report.CompatibilityFunctions.Items[0].Name)
	require.Equal(t, "function", report.CompatibilityFunctions.Items[0].Kind)
	require.Equal(t, "stuff", report.CompatibilityFunctions.Items[1].Name)
	require.Equal(t, "automarkcount", report.CompatibilityFunctions.Items[2].Name)
	require.Equal(t, "procedure", report.CompatibilityFunctions.Items[2].Kind)

	cfg.Content, cfg.OverwriteExisting = "both", true
	report = job(cfg).Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, 3, report.CompatibilityFunctions.Reused)
	var count int
	require.NoError(t, dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified("work_items")+` WHERE "id"=7`).Scan(&count))
	require.Equal(t, 1, count)

	cfg.ViewNames = []string{"picked"}
	report, results := job(cfg).RunSelectedViews(ctx)
	require.False(t, report.HasFailures(), "%+v / %+v", report, results)
	require.Len(t, results, 1)
	require.Equal(t, 3, report.CompatibilityFunctions.Reused)
	require.Contains(t, results[0].DDL, qualified("get_uuid")+"()")
	require.Contains(t, results[0].DDL, qualified("stuff")+"(")
	var token, replaced string
	require.NoError(t, dst.QueryRowContext(ctx, `SELECT "token","replaced" FROM `+qualified("picked")).Scan(&token, &replaced))
	_, err = uuid.Parse(token)
	require.NoError(t, err, "selected view must execute the Xugu implementation")
	require.Equal(t, "xabc", replaced, "Xugu resolves positional STUFF to its built-in")
	require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_VIEWS v JOIN ALL_SCHEMAS s
	 ON v.DB_ID=s.DB_ID AND v.SCHEMA_ID=s.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND v.VIEW_NAME='unselected'`, targetSchema).Scan(&count))
	require.Zero(t, count)
}
