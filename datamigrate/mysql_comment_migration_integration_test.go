package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// The explicit opt-in authorizes two disposable databases on one isolated server.
func TestMySQLCommentMigrationIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_MYSQL_COMMENT_TEST_DSN")
	if dsn == "" || os.Getenv("DBGOLD_MYSQL_COMMENT_TEST_ALLOW_DDL") != "1" {
		t.Skip("requires DBGOLD_MYSQL_COMMENT_TEST_DSN and DBGOLD_MYSQL_COMMENT_TEST_ALLOW_DDL=1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["charset"] = "utf8mb4"
	db, err := sql.Open("mysql", cfg.FormatDSN())
	require.NoError(t, err)
	defer db.Close()
	suffix := fmt.Sprint(time.Now().UnixNano())
	src, dst := "dbgold_comment_src_"+suffix, "dbgold_comment_dst_"+suffix
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	for _, schema := range []string{src, dst} {
		exec("CREATE DATABASE " + schema + " CHARACTER SET utf8mb4")
		defer func() {
			if _, err := db.ExecContext(context.Background(), "DROP DATABASE "+schema); err != nil {
				t.Errorf("clean up %s: %v", schema, err)
			}
		}()
	}
	cfg.DBName = src
	r, err := source.NewMySQL(cfg.FormatDSN(), src, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	cfg.DBName = dst
	w, err := target.NewMySQL(cfg.FormatDSN(), dst, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()

	run := func(table string, objects []string) {
		t.Helper()
		options := Config{Mode: "include", Filter: table, Content: "both", TargetDBType: "mysql", TargetSchema: dst, PageSize: 10, MaxParallel: 1, CaptureRepair: true}
		if len(objects) > 0 {
			options.Content, options.Objects, options.TableNames = "schema_only", objects, []string{table}
		}
		job := &Job{LogCh: make(chan string, 1024)}
		report := NewMigrator(r, w, job, options).Run(ctx)
		require.False(t, report.HasFailures(), "report=%+v logs=%v", report, drainLogs(job))
		require.Equal(t, 3, report.Comments.Success)
		var text string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?", dst, table).Scan(&text))
		require.Equal(t, "表 '注释'", text)
		require.Equal(t, "编号", oracleMySQLLiveColumnComment(t, ctx, db, dst, table, "Id"))
		require.Equal(t, "中文 '值' \\path\n下一行", oracleMySQLLiveColumnComment(t, ctx, db, dst, table, "Label"))
	}
	const definition = " (Id INT NOT NULL COMMENT '编号', Label VARCHAR(32) COMMENT '中文 ''值'' \\\\path\n下一行', Optional INT, PRIMARY KEY (Id)) ENGINE=InnoDB COMMENT='表 ''注释'''"
	exec("CREATE TABLE " + src + ".ordinary" + definition)
	exec("INSERT INTO " + src + ".ordinary VALUES (1,'源数据',NULL)")
	run("ordinary", nil)

	const partitions = " PARTITION BY RANGE COLUMNS (Id) (PARTITION p0 VALUES LESS THAN (10), PARTITION p1 VALUES LESS THAN (MAXVALUE))"
	exec("CREATE TABLE " + src + ".items" + definition + partitions)
	exec("CREATE TABLE " + dst + ".items (Id INT NOT NULL AUTO_INCREMENT, Label VARCHAR(80) COLLATE utf8mb4_bin NOT NULL DEFAULT 'a,b' COMMENT 'old', Optional INT COMMENT '保留', PRIMARY KEY (Id)) ENGINE=InnoDB COMMENT='旧表'" + partitions)
	exec("INSERT INTO " + dst + ".items (Label) VALUES ('原数据')")
	before := oracleMySQLLiveColumnAttributes(t, ctx, db, dst, "items")
	run("items", []string{"comments"})
	require.Equal(t, before, oracleMySQLLiveColumnAttributes(t, ctx, db, dst, "items"))
	require.Equal(t, "保留", oracleMySQLLiveColumnComment(t, ctx, db, dst, "items", "Optional"))
	var label string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT Label FROM "+dst+".items PARTITION(p0) WHERE Id=1").Scan(&label))
	require.Equal(t, "原数据", label)

	// MySQL itself cannot supply overlong source comments. Exercise the live
	// target with a Dameng reader fixture, including a generated target column.
	exec("CREATE TABLE " + dst + ".MixedCase (Id INT NOT NULL, Computed INT GENERATED ALWAYS AS (Id+1) STORED)")
	exec("INSERT INTO " + dst + ".MixedCase (Id) VALUES (41)")
	before = oracleMySQLLiveColumnAttributes(t, ctx, db, dst, "MixedCase")
	m, fixture, _ := mysqlCommentMigrationFixture("dameng")
	tableText, columnText := strings.Repeat("表", 2048), strings.Repeat("列", 1024)
	fixture.comments = []source.CommentInfo{
		{TableName: "MixedCase", Comment: tableText + "尾"},
		{TableName: "MixedCase", ColumnName: "Computed", Comment: columnText + "尾"},
	}
	m.cfg.TargetSchema, m.cfg.Objects = dst, []string{"comments"}
	report := NewMigrator(fixture, w, m.job, m.cfg).Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report.Comments)
	require.Equal(t, 2, report.Comments.Success)
	require.Len(t, report.Warnings, 2)
	require.Equal(t, before, oracleMySQLLiveColumnAttributes(t, ctx, db, dst, "MixedCase"))
	var stored string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME='MixedCase'", dst).Scan(&stored))
	require.Equal(t, tableText, stored)
	require.Equal(t, columnText, oracleMySQLLiveColumnComment(t, ctx, db, dst, "MixedCase", "Computed"))
	var computed int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT Computed FROM "+dst+".MixedCase").Scan(&computed))
	require.Equal(t, 42, computed)
}
