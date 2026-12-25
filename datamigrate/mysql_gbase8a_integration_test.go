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

// Use a fresh source schema so the all/exclude tests cannot discover and
// copy unrelated tables, even if another test is using the same server.
func TestGBase8aMigrationIntegration(t *testing.T) {
	srcDSN, dstDSN := os.Getenv("DBGOLD_MYSQL_TEST_DSN"), os.Getenv("DBGOLD_GBASE8A_TEST_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("requires isolated MySQL and GCluster test databases")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	src, err := mysql.ParseDSN(srcDSN)
	require.NoError(t, err)
	dst, err := mysql.ParseDSN(dstDSN)
	require.NoError(t, err)
	require.NotEmpty(t, dst.DBName)
	admin, err := sql.Open("mysql", src.FormatDSN())
	require.NoError(t, err)
	defer admin.Close()
	exec := func(db *sql.DB, q string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err, q)
	}
	id := fmt.Sprintf("dm%x", time.Now().UnixNano())
	src.DBName = id
	exec(admin, "CREATE DATABASE "+id+" CHARACTER SET utf8mb4")
	defer admin.Exec("DROP DATABASE " + id)
	db, err := sql.Open("mysql", src.FormatDSN())
	require.NoError(t, err)
	defer db.Close()
	r, err := source.NewMySQL(src.FormatDSN(), id, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	w, err := target.NewGBase8a(ctx, dstDSN, dst.DBName, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	v, err := r.CheckGBase8aSource(ctx)
	require.NoError(t, err)
	t.Logf("MySQL %s → GBase 8a %s", v, w.Version())
	g := w.DB()
	scalar := func(q string) string {
		t.Helper()
		var s string
		require.NoError(t, g.QueryRowContext(ctx, q).Scan(&s), q)
		return s
	}
	migrator := func(c Config) *Migrator {
		c.PageSize, c.MaxParallel = 2, 3
		return NewMigrator(r, w, &Job{LogCh: make(chan string, 300)}, c)
	}
	run := func(c Config) MigrationReport {
		t.Helper()
		report := migrator(c).Run(ctx)
		if report.HasFailures() {
			t.Fatalf("migration failed: %+v %+v %+v %+v %+v %+v", report.PartitionMigration, report.Tables.Items, report.Data.Items, report.Indexes.Items, report.Functions, report.Procedures)
		}
		return report
	}
	a, b, c := id+"a", id+"b", id+"c"
	vi, dep, other := id+"vi", id+"dep", id+"other"
	fn, proc, bad := id+"fn", id+"proc", id+"bad"
	defer func() {
		for _, o := range []string{"VIEW " + dep, "VIEW " + vi, "VIEW " + other, "PROCEDURE " + proc, "FUNCTION " + fn, "FUNCTION " + bad, "TABLE " + c, "TABLE " + b, "TABLE " + a} {
			kind, name, _ := strings.Cut(o, " ")
			if _, err := g.Exec("DROP " + kind + " IF EXISTS " + name); err != nil {
				t.Errorf("cleanup %s: %v", name, err)
			}
		}
	}()
	exec(db, "CREATE TABLE "+a+" (id INT AUTO_INCREMENT PRIMARY KEY, label VARCHAR(40) COMMENT '标签', amt DECIMAL(32,8), raw VARBINARY(20), z BIGINT UNSIGNED, dt DATETIME(6), KEY ix(label)) COMMENT='金额表'")
	exec(db, "INSERT INTO "+a+" VALUES (1001,?,123456789012345678901.12345678,X'41005cff',9223372036854775806,'2025-10-30 11:23:00.123456'),(1050,'',0,NULL,0,NULL),(1020,NULL,NULL,X'',NULL,NULL)", "中文😀'\\")
	exec(db, "CREATE TABLE "+b+" (n INT, parent_id INT, CONSTRAINT fk_parent FOREIGN KEY (parent_id) REFERENCES "+a+"(id))")
	exec(db, "INSERT INTO "+b+" VALUES (3,1001),(4,1050),(5,NULL)")
	exec(db, "CREATE VIEW "+vi+" AS SELECT id,label FROM "+a)
	exec(db, "CREATE VIEW "+dep+" AS SELECT id FROM "+vi+" WHERE id>1001")
	exec(db, "CREATE VIEW "+other+" AS SELECT 1 AS x")
	exec(db, "CREATE FUNCTION "+fn+"(n INT) RETURNS INT DETERMINISTIC RETURN n+1")
	exec(db, "CREATE PROCEDURE "+proc+"(IN x INT) BEGIN SELECT x+2 AS result; END")
	exec(db, "CREATE FUNCTION "+bad+"(n INT) RETURNS INT DETERMINISTIC BEGIN DECLARE y INT; SET y=n+1; RETURN y; END")
	cfg := Config{Mode: "all", Content: "both", GBase8aDistributions: map[string]target.GBase8aDistribution{a: {Mode: "hash", Columns: []string{"label"}}, b: {Mode: "replicated"}}}
	preview := migrator(cfg).PreviewMigration(ctx, nil).(*PartitionPreflight)
	require.True(t, preview.Ready, "%+v", preview.Issues)
	require.Len(t, preview.Tables, 2)
	require.Equal(t, "0", scalar("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA='"+dst.DBName+"' AND TABLE_NAME='"+a+"'"))
	rep := run(cfg)
	require.Equal(t, 2, rep.Tables.Success)
	require.Equal(t, 2, rep.Data.Success)
	require.Equal(t, 2, rep.Comments.Success)
	require.Equal(t, 2, rep.Indexes.Success) // explicit index and InnoDB's child-side FK index
	require.NotEmpty(t, rep.Warnings)
	require.Len(t, rep.RowCounts, 2)
	for _, check := range rep.RowCounts {
		require.True(t, check.Match)
		require.Equal(t, int64(3), check.Dst)
	}
	require.Equal(t, "中文😀'\\", scalar("SELECT label FROM "+a+" WHERE id=1001"))
	require.Equal(t, "A\x00\x5c\xff", scalar("SELECT raw FROM "+a+" WHERE id=1001"))
	require.Equal(t, "9223372036854775806", scalar("SELECT z FROM "+a+" WHERE id=1001"))
	require.Equal(t, "123456789012345678901.12345678", scalar("SELECT amt FROM "+a+" WHERE id=1001"))
	require.Contains(t, scalar("SELECT dt FROM "+a+" WHERE id=1001"), "123456")
	require.Equal(t, "1", scalar("SELECT COUNT(*) FROM "+a+" WHERE label IS NULL"))
	require.Equal(t, "1", scalar("SELECT COUNT(*) FROM "+a+" WHERE label=''"))
	require.Equal(t, "0", scalar("SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA='"+dst.DBName+"' AND TABLE_NAME='"+vi+"'"))
	exec(g, "INSERT INTO "+a+"(label) VALUES ('next')")
	require.Equal(t, "1051", scalar("SELECT id FROM "+a+" WHERE label='next'"))
	blocked := migrator(Config{Mode: "include", Filter: a}).Run(ctx)
	require.True(t, blocked.HasFailures())
	require.Contains(t, blocked.PartitionMigration.FatalError, "全部")
	require.Equal(t, "4", scalar("SELECT COUNT(*) FROM "+a))
	empty := migrator(Config{Mode: "include", Filter: "nothing"}).Run(ctx)
	require.Contains(t, empty.PartitionMigration.FatalError, "没有匹配")
	exec(g, "INSERT INTO "+b+"(n) VALUES (11),(12),(13),(14)")
	appendReport := run(Config{Mode: "exclude", Filter: a, Content: "data_only"})
	require.Equal(t, "10", scalar("SELECT COUNT(*) FROM "+b))
	require.Len(t, appendReport.RowCounts, 1)
	require.Equal(t, int64(3), appendReport.RowCounts[0].Dst)
	require.Equal(t, int64(7), appendReport.PartitionMigration.Tables[0].AppendBaseline)
	require.Equal(t, int64(3), appendReport.PartitionMigration.Tables[0].CommittedRows)
	for _, mode := range []string{"include", "exclude", "all"} {
		filter := map[string]string{"include": a + "," + b, "exclude": "other"}[mode]
		schema := run(Config{Mode: mode, Filter: filter, Content: "schema_only", OverwriteExisting: true})
		require.Equal(t, 2, schema.Tables.Success)
		require.Empty(t, schema.RowCounts)
		require.Equal(t, "0", scalar("SELECT COUNT(*) FROM "+a))
		require.Equal(t, 2, run(Config{Mode: mode, Filter: filter, Content: "data_only"}).Data.Success)
		require.Equal(t, 2, run(Config{Mode: mode, Filter: filter, Content: "both", OverwriteExisting: true}).Data.Success)
	}
	missing, _ := migrator(Config{ViewNames: []string{dep}}).RunSelectedViews(ctx)
	require.Equal(t, 1, missing.Views.Failed)
	require.Contains(t, missing.Views.Items[0].Error, vi)
	views, items := migrator(Config{ViewNames: []string{dep, vi}}).RunSelectedViews(ctx)
	require.Equal(t, 2, views.Views.Success, "%+v", items)
	require.Equal(t, "2", scalar("SELECT COUNT(*) FROM "+dep))
	require.Equal(t, "0", scalar("SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA='"+dst.DBName+"' AND TABLE_NAME='"+other+"'"))
	objects := migrator(Config{Objects: []string{"functions", "procedures"}, RoutineNames: []string{fn, proc, bad}}).Run(ctx)
	require.NotNil(t, objects.Functions, "%+v", objects.PartitionMigration)
	require.Equal(t, 1, objects.Functions.Success, "%+v", objects.Functions)
	require.Equal(t, 1, objects.Procedures.Success, "%+v", objects.Procedures)
	require.Equal(t, 1, objects.Functions.Failed)
	require.Contains(t, objects.Functions.Items[0].SourceDDL, "DECLARE")
	require.Equal(t, "10", scalar("SELECT "+fn+"(9)"))
	require.Equal(t, "11", scalar("CALL "+proc+"(9)"))
	exec(db, "CREATE TABLE "+c+" (id INT AUTO_INCREMENT PRIMARY KEY,n VARCHAR(5))")
	exec(db, "SET SESSION sql_mode='NO_AUTO_VALUE_ON_ZERO'")
	exec(db, "INSERT INTO "+c+" VALUES (0,'zero'),(1050,'other')")
	partial := migrator(Config{Mode: "include", Filter: c + "," + a}).Run(ctx)
	require.True(t, partial.HasFailures())
	require.True(t, partial.PartitionMigration.CanStart)
	require.Equal(t, 1, partial.Tables.Success, "%+v", partial.Tables.Items)
	require.Equal(t, "zero", scalar("SELECT n FROM "+c+" WHERE id=0"))
	require.Contains(t, fmt.Sprint(partial.Warnings), "普通数值列")
	exec(db, "DELETE FROM "+c+" WHERE id=0")
	exec(db, "ALTER TABLE "+c+" AUTO_INCREMENT=2000")
	reset := run(Config{Mode: "include", Filter: c, OverwriteExisting: true})
	require.Contains(t, fmt.Sprint(reset.Warnings), "普通数值列")
	exec(g, "DROP TABLE "+c)
	exec(g, "CREATE TABLE "+c+" (id BIGINT,n VARCHAR(5) NOT NULL)")
	exec(db, "INSERT INTO "+c+" VALUES (2020,'ok'),(2030,NULL)")
	strict := migrator(Config{Mode: "exclude", Filter: a + "," + b, Content: "data_only"}).Run(ctx)
	require.False(t, strict.PartitionMigration.CanStart)
	require.Contains(t, fmt.Sprint(strict.PartitionMigration.Issues), "NOT NULL")
	include := migrator(Config{Mode: "include", Filter: c, Content: "data_only"}).Run(ctx)
	require.True(t, include.PartitionMigration.Ready, "%+v", include.PartitionMigration.Issues)
	require.Equal(t, 1, include.Data.Failed)
	require.Contains(t, include.Data.Items[0].Error, "1048")
	require.Equal(t, 2, include.Data.Items[0].FailedPage)
	require.Equal(t, int64(2), include.Data.Items[0].CommittedRows)
	require.Equal(t, "2", scalar("SELECT COUNT(*) FROM "+c))

	// Changing the selection must not re-enable DROP via a stale distribution.
	protected := migrator(Config{Mode: "include", Filter: c, OverwriteExisting: true, ExcludedObjects: []ObjectRef{tableRef(c)}}).Run(ctx)
	require.False(t, protected.PartitionMigration.CanStart)
	require.Equal(t, "2", scalar("SELECT COUNT(*) FROM "+c))
	exec(db, "DROP TABLE "+c)
	extra := ""
	if strings.HasPrefix(v, "8.") {
		extra = ", hidden INT INVISIBLE DEFAULT 73, CHECK (i<0)"
	}
	exec(db, "CREATE TABLE "+c+" (i BIGINT, flags BIT(64), payload JSON, sz ENUM('S','L'), tags SET('a','b'), n INT DEFAULT 3, derived INT GENERATED ALWAYS AS (n+4) STORED, d DATE"+extra+")")
	exec(db, "INSERT INTO "+c+" (i,flags,payload,sz,tags,d) VALUES (-9223372036854775806,0xffffffffffffffff,JSON_OBJECT('a',1),'L','a,b','0000-00-00')")
	rebuild := Config{Mode: "include", Filter: c, OverwriteExisting: true}
	loss := migrator(rebuild).Run(ctx)
	require.False(t, loss.PartitionMigration.CanStart, "%+v", loss)
	require.Equal(t, "2", scalar("SELECT COUNT(*) FROM "+c))
	exec(db, "UPDATE "+c+" SET d='2022-02-22'")
	converted := run(rebuild)
	require.Contains(t, fmt.Sprint(converted.Warnings), "生成列")
	require.Equal(t, "-9223372036854775806", scalar("SELECT i FROM "+c))
	require.Equal(t, "18446744073709551615", scalar("SELECT flags FROM "+c))
	require.JSONEq(t, `{"a":1}`, scalar("SELECT payload FROM "+c))
	require.Equal(t, "a,b", scalar("SELECT tags FROM "+c))
	require.Equal(t, "L", scalar("SELECT sz FROM "+c))
	require.Equal(t, "7", scalar("SELECT derived FROM "+c))
	if extra != "" {
		require.Contains(t, fmt.Sprint(converted.Warnings), "CHECK")
		require.Equal(t, "73", scalar("SELECT hidden FROM "+c))
	}
	exec(db, "ALTER TABLE "+c+" ADD INDEX ix_n(n), MODIFY n INT DEFAULT 3 COMMENT '计数', COMMENT='选中表'")
	only := run(Config{Objects: []string{"indexes", "comments"}, TableNames: []string{c}})
	require.Equal(t, 1, only.Indexes.Success)
	require.Equal(t, 2, only.Comments.Success)
	require.Empty(t, only.RowCounts)
	require.Equal(t, "1", scalar("SELECT COUNT(*) FROM "+c))

	// Simulate a table appearing between read-only preflight and CREATE.
	exec(g, "DROP TABLE "+c)
	noDrop := migrator(Config{Mode: "include", Filter: c})
	plan := noDrop.planGBase8a(ctx, nil)
	require.True(t, plan.preview.Ready, "%+v", plan.preview.Issues)
	exec(g, "CREATE TABLE "+c+" (sentinel INT)")
	exec(g, "INSERT INTO "+c+" VALUES (42)")
	require.NotEmpty(t, noDrop.createGBase8aTable(ctx, plan, plan.tables[0]).Error)
	require.Equal(t, "42", scalar("SELECT sentinel FROM "+c))

	// A failed non-cascading drop never falls through to CREATE. Remove
	// only our temporary sentinel after the preflight has observed it.
	overwrite := migrator(rebuild)
	replacement := overwrite.planGBase8a(ctx, nil)
	require.True(t, replacement.preview.Ready, "%+v", replacement.preview.Issues)
	exec(g, "DROP TABLE "+c)
	failure := overwrite.createGBase8aTable(ctx, replacement, replacement.tables[0])
	require.Equal(t, "drop", failure.Stage, "%+v", failure)
	require.NotContains(t, failure.DDL, "CASCADE")
	require.NotEmpty(t, failure.Error)
	exists, err := w.TableExists(ctx, c)
	require.NoError(t, err)
	require.False(t, exists)

	// A non-unique key permits AUTO_INCREMENT in MySQL but cannot guarantee
	// safe continuation. No widening warning is needed for INT(11).
	exec(db, "DROP TABLE "+c)
	exec(db, "CREATE TABLE "+c+" (SYSID INT AUTO_INCREMENT, KEY ix_sysid (SYSID))")
	exec(db, "INSERT INTO "+c+" VALUES (42)")
	nonUnique := Config{Mode: "include", Filter: c, Content: "both"}
	manual := migrator(nonUnique).PreviewMigration(ctx, nil).(*PartitionPreflight)
	require.True(t, manual.Ready, "%+v", manual.Issues)
	require.Len(t, manual.Issues, 2)
	downgrade := manual.Issues[0]
	require.Equal(t, "warning", downgrade.Severity)
	require.Equal(t, "SYSID", downgrade.Column)
	require.Contains(t, downgrade.Reason, "独立唯一键")
	require.Contains(t, downgrade.Reason, "普通数值列")
	require.Contains(t, downgrade.Reason, "显式提供 ID")
	require.NotContains(t, downgrade.Reason, "无法确认源自增范围和下一值")
	require.Contains(t, downgrade.Definition, "AUTO_INCREMENT")
	require.Contains(t, manual.Issues[1].Reason, "BTREE")

	task := migrator(nonUnique)
	report := task.Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, "42", scalar("SELECT SYSID FROM "+c))
	require.NotNil(t, report.PartitionMigration)
	require.Equal(t, manual.Issues, report.PartitionMigration.Issues)
	require.Len(t, report.Warnings, 2)
	warning := report.Warnings[0]
	require.Equal(t, c, warning.Table)
	require.Equal(t, downgrade.Column, warning.Column)
	require.Equal(t, downgrade.Reason, warning.Reason)
	require.Equal(t, downgrade.Definition, warning.SourceDDL)
	require.Equal(t, int64(1), warning.Count)
	require.Contains(t, report.Warnings[1].Reason, manual.Issues[1].Reason)

	close(task.job.LogCh)
	var logs []string
	for line := range task.job.LogCh {
		logs = append(logs, line)
	}
	logText := strings.Join(logs, "\n")
	require.Equal(t, 1, strings.Count(logText, downgrade.Reason))
	require.Contains(t, logText, "告警 2 项")
	require.Equal(t, "int", scalar("SELECT LOWER(DATA_TYPE) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='"+dst.DBName+"' AND TABLE_NAME='"+c+"' AND COLUMN_NAME='SYSID'"))

	// The maximum ID would be skipped because of another integer column.
	// The valid rows, index, and decimal text of every bad value survive.
	exec(db, "DROP TABLE "+c)
	exec(db, "CREATE TABLE "+c+" (id INT AUTO_INCREMENT PRIMARY KEY, n INT UNSIGNED DEFAULT 3000000000, u BIGINT UNSIGNED, d DATE, KEY ix_n(n))")
	exec(db, "INSERT INTO "+c+" VALUES (1,7,8,NULL),(2,3000000000,18446744073709551615,NULL),(3,9,10,NULL),(4,3000000000,0,NULL)")
	var saved []GBase8aSkippedRow
	rebuild.SaveGBase8aSkippedRows = func(_ context.Context, batch []GBase8aSkippedRow) error {
		saved = append(saved, batch...)
		return nil
	}
	preview = migrator(rebuild).PreviewMigration(ctx, nil).(*PartitionPreflight)
	require.True(t, preview.Ready, "%+v", preview.Issues)
	require.Empty(t, saved)
	require.Contains(t, fmt.Sprint(preview.Issues), "源最大 ID 4")
	require.Contains(t, fmt.Sprint(preview.Issues), "默认值 3000000000")
	report = run(rebuild)
	require.NotEmpty(t, report.GBase8aSkipWarning())
	require.Equal(t, 1, report.Indexes.Success)
	require.Equal(t, 1, report.Data.Incomplete)
	require.Equal(t, []TableRowCount{{Table: c, Src: 4, Dst: 2}}, report.RowCounts)
	require.Equal(t, "4", scalar("SELECT SUM(id) FROM "+c))
	require.Len(t, saved, 2)
	details := map[string]map[string]string{}
	for _, row := range saved {
		details[row.Key["id"]] = row.Values
	}
	require.Equal(t, map[string]string{"n": "3000000000", "u": "18446744073709551615"}, details["2"])
	require.Equal(t, map[string]string{"n": "3000000000"}, details["4"])
	require.NotContains(t, strings.ToUpper(fmt.Sprint(report.Warnings)), "转为 BIGINT")

	// A preexisting wider target accepts an INT UNSIGNED outside the new
	// table's INT range. The oversized BIGINT still rejects only its row.
	exec(g, "DROP TABLE "+c)
	exec(g, "CREATE TABLE "+c+" (id INT, n BIGINT, u BIGINT, d DATE)")
	report = run(Config{Mode: "include", Filter: c, Content: "data_only"})
	require.Equal(t, []TableRowCount{{Table: c, Src: 4, Dst: 3}}, report.RowCounts)
	require.Equal(t, "3000000000", scalar("SELECT n FROM "+c+" WHERE id=4"))
	exec(db, "DELETE FROM "+c+" WHERE id<>2")
	allSkipped := migrator(Config{Mode: "include", Filter: c, Content: "data_only"}).Run(ctx)
	require.True(t, allSkipped.HasFailures())
	require.Empty(t, allSkipped.GBase8aSkipWarning())
	require.Equal(t, "3", scalar("SELECT COUNT(*) FROM "+c))
}

// The highest allocated ID must be checked without rounding and without
// relying on stream order. This probe needs only a disposable source.
func TestGBase8aMaxIdentityRowMySQLIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("requires an isolated MySQL database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	r, err := source.NewMySQL(dsn, cfg.DBName, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	ctx := t.Context()
	db := r.NativeMySQLCatalog()
	name := fmt.Sprintf("dbg8a_maxid_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, "CREATE TABLE "+name+" (id BIGINT PRIMARY KEY AUTO_INCREMENT, n INT UNSIGNED, d DATE)")
	require.NoError(t, err)
	defer func() { _, err := db.Exec("DROP TABLE " + name); require.NoError(t, err) }()
	_, err = db.ExecContext(ctx, "INSERT INTO "+name+" VALUES (9007199254740992,1,NULL),(9007199254740993,3000000000,NULL)")
	require.NoError(t, err)
	info, err := r.GBase8aTable(ctx, name)
	require.NoError(t, err)
	table := &gbase8aTable{columns: info.Columns, result: &PartitionTableResult{SourceTable: name}}
	_, high, next, err := r.GBase8aAutoValues(ctx, name, "id", "")
	require.NoError(t, err)
	require.Equal(t, "9007199254740993", high)
	require.Equal(t, "9007199254740994", next)
	require.ErrorContains(t, table.checkAutoRow(ctx, r, "id", high), "列 n 超出 INT")
	_, err = db.ExecContext(ctx, "UPDATE "+name+" SET n=IF(id=9007199254740992,3000000000,NULL)")
	require.NoError(t, err)
	require.NoError(t, table.checkAutoRow(ctx, r, "id", high))
}
