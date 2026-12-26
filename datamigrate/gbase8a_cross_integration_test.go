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

// These tests exercise all/exclude, so use a dedicated empty Oracle user
// and a temporary PostgreSQL schema. Never enumerate a shared source schema.
func TestCrossGBase8aIntegration(t *testing.T) {
	dst := os.Getenv("DBGOLD_GBASE8A_TEST_DSN")
	if os.Getenv("DBGOLD_GBASE8A_ALLOW_DDL") != "1" || dst == "" {
		t.Skip("requires a disposable GCluster database and explicit DDL opt-in")
	}
	for driver, dsn := range map[string]string{"postgres": os.Getenv("DBGOLD_PG_GBASE8A_DSN"), "oracle": os.Getenv("DBGOLD_ORACLE_GBASE8A_DSN")} {
		t.Run(driver, func(t *testing.T) {
			if dsn == "" {
				t.Skip("requires disposable source")
			}
			crossGBase8aIntegration(t, driver, dsn, dst)
		})
	}
}

func crossGBase8aIntegration(t *testing.T, driver, dsn, dst string) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	id := fmt.Sprintf("cg%x", time.Now().UnixNano())
	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(db *sql.DB, q string) { t.Helper(); _, err := db.ExecContext(ctx, q); require.NoError(t, err, q) }
	src := func(q string) { t.Helper(); exec(db, q) }
	name := strings.ToLower
	var r source.Reader
	oracle := driver == "oracle"
	if oracle {
		owner := os.Getenv("DBGOLD_ORACLE_GBASE8A_SCHEMA")
		if owner == "" {
			t.Skip("set DBGOLD_ORACLE_GBASE8A_SCHEMA to an empty test user")
		}
		var session string
		var tables int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT USER,(SELECT COUNT(*) FROM USER_TABLES) FROM DUAL").Scan(&session, &tables))
		require.Equal(t, owner, session)
		require.Zero(t, tables, "use an isolated, empty Oracle test user")
		name = strings.ToUpper
		r, err = source.NewOracleForGBase8aContext(ctx, dsn, owner, source.ConnPoolConfig{})
	} else {
		src("CREATE SCHEMA " + id)
		defer db.Exec("DROP SCHEMA " + id + " CASCADE")
		src("SET search_path TO " + id)
		r, err = source.NewPostgresForGBase8aContext(ctx, dsn, id, source.ConnPoolConfig{})
	}
	require.NoError(t, err)
	defer r.Close()
	cfg, err := mysql.ParseDSN(dst)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	w, err := target.NewGBase8a(ctx, dst, cfg.DBName, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	g := w.DB()
	scalar := func(q string) string {
		t.Helper()
		var s string
		require.NoError(t, g.QueryRowContext(ctx, q).Scan(&s), q)
		return s
	}
	migrator := func(c Config) *Migrator {
		c.PageSize, c.MaxParallel, c.LowerCaseNames = 2, 2, true
		return NewMigrator(r, w, &Job{LogCh: make(chan string, 500)}, c)
	}
	run := func(c Config) MigrationReport {
		t.Helper()
		rep := migrator(c).Run(ctx)
		if rep.HasFailures() {
			t.Fatalf("migration failed: %s %s %+v %+v %+v %+v %+v", c.Mode, c.Content, rep.PartitionMigration, rep.Tables.Items, rep.Data.Items, rep.Indexes.Items, rep.DataIssues)
		}
		return rep
	}
	a, b, v, d, f := id+"a", id+"b", id+"v", id+"d", id+"f"
	p, bad, o := id+"p", id+"bad", id+"o"
	defer func() {
		for _, obj := range []string{"VIEW " + d, "VIEW " + v, "VIEW " + f, "TABLE " + o, "TABLE " + bad, "TABLE " + p, "TABLE " + b, "TABLE " + a} {
			kind, n, _ := strings.Cut(obj, " ")
			_, err := g.Exec("DROP " + kind + " IF EXISTS " + n)
			require.NoError(t, err)
		}
	}()
	const amount = "123456789012345678901.1234567"
	if oracle {
		src("CREATE SEQUENCE " + id + "s NOCACHE")
		defer db.Exec("DROP SEQUENCE " + id + "s")
		src("CREATE TABLE " + a + " (id NUMBER(18) PRIMARY KEY,label VARCHAR2(40 CHAR),amount NUMBER(28,7),ts DATE,bin BLOB,doc CLOB)")
		defer db.Exec("DROP TABLE " + a + " PURGE")
		src("CREATE TRIGGER " + id + "t BEFORE INSERT ON " + a + " FOR EACH ROW BEGIN IF :NEW.id IS NULL THEN SELECT " + id + "s.NEXTVAL INTO :NEW.id FROM DUAL; END IF; END;")
		src("INSERT INTO " + a + " (label,amount,ts,bin,doc) VALUES ('PAID'," + amount + ",TO_DATE('2026-01-02 03:04:05','YYYY-MM-DD HH24:MI:SS'),HEXTORAW('00FF41'),'账单')")
		src("INSERT INTO " + a + " (label,bin,doc) VALUES ('open',EMPTY_BLOB(),EMPTY_CLOB())")
		src("CREATE TABLE " + b + " (aid NUMBER(18) REFERENCES " + a + "(id), CHECK (aid>0))")
		defer db.Exec("DROP TABLE " + b + " PURGE")
	} else {
		src("CREATE TABLE " + a + " (id BIGSERIAL PRIMARY KEY,label VARCHAR(40),amount NUMERIC(28,7),ts TIMESTAMP,bin BYTEA,doc TEXT,u UUID,j JSONB,tz TIMESTAMPTZ)")
		src("INSERT INTO " + a + " (label,amount,ts,bin,doc,u,j,tz) VALUES ('PAID'," + amount + ",'2026-01-02 03:04:05',decode('00ff41','hex'),'账单','12345678-1234-5678-90ab-123456789abc','{\"n\":1}','2026-01-02 11:04:05.123456+08')")
		src("INSERT INTO " + a + " (label,bin,doc) VALUES ('open',decode('','hex'),'')")
		src("CREATE TABLE " + b + " (aid bigint REFERENCES " + a + "(id), CHECK (aid>0))")
	}
	src("CREATE INDEX " + id + "i ON " + a + "(label)")
	src("COMMENT ON TABLE " + a + " IS '账单'")
	src("COMMENT ON COLUMN " + a + ".label IS '状态'")
	src("INSERT INTO " + b + " VALUES (1)")
	src("CREATE VIEW " + v + " AS SELECT id,label AS state FROM " + a + " WHERE label='PAID'")
	if oracle {
		defer db.Exec("DROP VIEW " + v)
	}
	src("CREATE VIEW " + d + " AS SELECT id,state FROM " + v + " WHERE id>0")
	if oracle {
		defer db.Exec("DROP VIEW " + d)
	}
	src("CREATE VIEW " + f + " AS SELECT upper(label) AS title FROM " + a)
	if oracle {
		defer db.Exec("DROP VIEW " + f)
	}
	for _, mode := range []string{"all", "include", "exclude"} {
		c := Config{Mode: mode, Filter: map[string]string{"include": name(a), "exclude": name(b)}[mode], Content: "schema_only", OverwriteExisting: true}
		count := 1
		if mode == "all" {
			count = 2
		}
		pre := migrator(c).PreviewMigration(ctx, nil).(*PartitionPreflight)
		require.True(t, pre.Ready, "%s %+v", pre.FatalError, pre.Issues)
		require.Len(t, pre.Tables, count)
		schema := run(c)
		require.Equal(t, count, schema.Tables.Success)
		require.Empty(t, schema.RowCounts)
		require.Equal(t, "0", scalar("SELECT COUNT(*) FROM "+a))
		c.Content, c.OverwriteExisting = "data_only", false
		require.Equal(t, count, run(c).Data.Success)
		c.Content, c.OverwriteExisting = "both", true
		report := run(c)
		require.Equal(t, count, report.Data.Success)
		require.Equal(t, 1, report.Indexes.Success)
		require.Equal(t, 2, report.Comments.Success)
		require.Len(t, report.RowCounts, count)
		require.Equal(t, amount, scalar("SELECT amount FROM "+a+" WHERE id=1"))
		require.Equal(t, "\x00\xffA", scalar("SELECT bin FROM "+a+" WHERE id=1"))
		require.Equal(t, "账单", scalar("SELECT doc FROM "+a+" WHERE id=1"))
		require.Equal(t, "", scalar("SELECT doc FROM "+a+" WHERE id=2"))
		require.Equal(t, "", scalar("SELECT bin FROM "+a+" WHERE id=2"))
		require.Contains(t, scalar("SELECT ts FROM "+a+" WHERE id=1"), "03:04:05")
		if !oracle {
			require.Equal(t, "12345678-1234-5678-90ab-123456789abc", scalar("SELECT u FROM "+a+" WHERE id=1"))
			require.JSONEq(t, `{"n":1}`, scalar("SELECT j FROM "+a+" WHERE id=1"))
			require.Contains(t, scalar("SELECT tz FROM "+a+" WHERE id=1"), "03:04:05.123456")
		}
		exec(g, "INSERT INTO "+a+"(label) VALUES ('next')")
		require.Equal(t, "3", scalar("SELECT id FROM "+a+" WHERE label='next'"), "%+v", report.Warnings)
	}
	// Changes after planning must not destroy the old table or its data.
	overwrite := Config{Mode: "include", Filter: name(a), Content: "both", OverwriteExisting: true}
	m := migrator(overwrite)
	planned := m.planGBase8a(ctx, nil)
	require.True(t, planned.preview.Ready, "%+v", planned.preview.Issues)
	require.Equal(t, "id", planned.tables[0].create.NativeAuto)
	nextSQL := "SELECT nextval('" + a + "_id_seq')"
	if oracle {
		nextSQL = "SELECT " + id + "s.NEXTVAL FROM DUAL"
	}
	var next int64
	require.NoError(t, db.QueryRowContext(ctx, nextSQL).Scan(&next))
	require.Equal(t, int64(3), next)
	require.Contains(t, m.createGBase8aTable(ctx, planned, planned.tables[0]).Error, "下一值")
	require.Equal(t, "3", scalar("SELECT COUNT(*) FROM "+a))
	planned = m.planGBase8a(ctx, nil)
	require.True(t, planned.preview.Ready)
	require.Empty(t, planned.tables[0].create.NativeAuto)
	require.Contains(t, fmt.Sprint(planned.preview.Issues), "普通数值列")
	src("ALTER TABLE " + a + " ADD extra_col INT")
	require.Contains(t, m.createGBase8aTable(ctx, planned, planned.tables[0]).Error, "定义")
	require.Equal(t, "3", scalar("SELECT COUNT(*) FROM "+a))
	missing, _ := migrator(Config{ViewNames: []string{name(d)}}).RunSelectedViews(ctx)
	require.Equal(t, 1, missing.Views.Failed)
	views, items := migrator(Config{ViewNames: []string{name(d), name(f), name(v)}}).RunSelectedViews(ctx)
	require.Equal(t, 2, views.Views.Success, "%+v", items)
	require.Equal(t, 1, views.Views.Failed)
	require.Contains(t, strings.ToLower(views.Views.Items[0].SourceDDL), "upper")
	require.Equal(t, "PAID", scalar("SELECT state FROM "+d))
	exists, _ := migrator(Config{ViewNames: []string{name(v)}}).RunSelectedViews(ctx)
	require.Equal(t, 1, exists.Views.Failed)
	if oracle {
		src("CREATE TABLE " + o + " (id NUMBER(9) PRIMARY KEY, n NUMBER(19),m NUMBER(10))")
		defer db.Exec("DROP TABLE " + o + " PURGE")
		src("CREATE TABLE " + p + " (k NUMBER(9) NOT NULL) PARTITION BY RANGE(k) (PARTITION lo VALUES LESS THAN (0),PARTITION mid VALUES LESS THAN (10),PARTITION hi VALUES LESS THAN (MAXVALUE))")
		defer db.Exec("DROP TABLE " + p + " PURGE")
		src("CREATE TABLE " + bad + " (k NUMBER(9)) PARTITION BY RANGE(k) (PARTITION lo VALUES LESS THAN (0),PARTITION hi VALUES LESS THAN (MAXVALUE))")
		defer db.Exec("DROP TABLE " + bad + " PURGE")
	} else {
		src("CREATE TABLE " + o + " (id INT PRIMARY KEY,n NUMERIC(19),m NUMERIC)")
		src("CREATE TABLE " + p + " (k INT NOT NULL) PARTITION BY RANGE(k)")
		src("CREATE TABLE high PARTITION OF " + p + " FOR VALUES FROM (10) TO (MAXVALUE)")
		src("CREATE TABLE low PARTITION OF " + p + " FOR VALUES FROM (MINVALUE) TO (0)")
		src("CREATE TABLE middle PARTITION OF " + p + " FOR VALUES FROM (0) TO (10)")
		src("CREATE TABLE " + bad + " (k INT) PARTITION BY RANGE(k)")
		src("CREATE TABLE nullable_key PARTITION OF " + bad + " FOR VALUES FROM (MINVALUE) TO (MAXVALUE)")
	}
	src("INSERT INTO " + o + " VALUES(1,100,1)")
	src("INSERT INTO " + o + " VALUES(2,9999999999999999999,3000000000)")
	exec(g, "CREATE TABLE "+o+" (id INT,n BIGINT,m INT)")
	overflow := Config{Mode: "include", Filter: name(o), Content: "data_only"}
	rep := run(overflow)
	require.NotEmpty(t, rep.GBase8aSkipWarning())
	skipped := rep.PartitionMigration.Tables[0].SkippedDetails
	require.Len(t, skipped, 1)
	require.Equal(t, "2", skipped[0].Key[name("id")])
	require.Equal(t, map[string]string{name("n"): "9999999999999999999", name("m"): "3000000000"}, skipped[0].Values)
	src("DELETE FROM " + o + " WHERE id=1")
	allSkipped := migrator(overflow).Run(ctx)
	require.True(t, allSkipped.HasFailures())
	require.Empty(t, allSkipped.GBase8aSkipWarning())
	if !oracle {
		src("INSERT INTO " + o + " VALUES(3,0,1.2)")
		rejected := migrator(overflow).Run(ctx)
		require.True(t, rejected.HasFailures())
		require.False(t, rejected.PartitionMigration.CanStart)
		require.Equal(t, "1", scalar("SELECT COUNT(*) FROM "+o))
	}
	for _, k := range []int{-1, 0, 9, 10, 19} {
		src(fmt.Sprintf("INSERT INTO %s VALUES(%d)", p, k))
	}
	exec(g, "CREATE TABLE "+bad+" (k INT)")
	exec(g, "INSERT INTO "+bad+" VALUES (99)")
	partial := migrator(Config{Mode: "include", Filter: name(bad + "," + p), Content: "both", OverwriteExisting: true}).Run(ctx)
	require.True(t, partial.HasFailures())
	require.Equal(t, "99", scalar("SELECT k FROM "+bad))
	require.Equal(t, 1, partial.Data.Success, "%+v %+v", partial.PartitionMigration, partial.Data.Items)
	require.Equal(t, "5", scalar("SELECT COUNT(*) FROM "+p))
	appended := run(Config{Mode: "include", Filter: name(p), Content: "data_only"})
	require.Equal(t, []TableRowCount{{Table: p, Src: 5, Dst: 5, Match: true}}, appended.RowCounts)
	part := appended.PartitionMigration.Tables[0]
	require.Len(t, part.Baseline, 3)
	require.Equal(t, int64(5), part.CommittedRows)
	require.Equal(t, "10", scalar("SELECT COUNT(*) FROM "+p))

	// A LIST key exercises the NULL route, an empty leaf and source
	// per-partition skip details when appending into narrower columns.
	if oracle {
		src("DROP TABLE " + p + " PURGE")
		src("CREATE TABLE " + p + " (k NUMBER(9), n NUMBER(10)) PARTITION BY LIST(k) (PARTITION lo VALUES (NULL,-1),PARTITION mid VALUES (0,1),PARTITION hi VALUES(2))")
	} else {
		src("DROP TABLE " + p)
		src("CREATE TABLE " + p + " (k INT,n BIGINT) PARTITION BY LIST(k)")
		src("CREATE TABLE lo PARTITION OF " + p + " FOR VALUES IN (NULL,-1)")
		src("CREATE TABLE mid PARTITION OF " + p + " FOR VALUES IN (0,1)")
		src("CREATE TABLE hi PARTITION OF " + p + " FOR VALUES IN (2)")
	}
	src("INSERT INTO " + p + " VALUES(NULL,2)")
	src("INSERT INTO " + p + " VALUES(-1,3)")
	src("INSERT INTO " + p + " VALUES(0,4)")
	run(Config{Mode: "include", Filter: name(p), Content: "both", OverwriteExisting: true})
	src("INSERT INTO " + p + " VALUES(1,3000000000)")
	exec(g, "DROP TABLE "+p)
	exec(g, "CREATE TABLE "+p+" (k INT,n INT) PARTITION BY LIST(k) (PARTITION lo VALUES IN (NULL,-1),PARTITION mid VALUES IN (0,1),PARTITION hi VALUES IN (2))")
	exec(g, "INSERT INTO "+p+" VALUES(2,0)")
	list := run(Config{Mode: "include", Filter: name(p), Content: "data_only"})
	require.NotEmpty(t, list.GBase8aSkipWarning())
	require.Equal(t, []TableRowCount{{Table: p, Src: 4, Dst: 3}}, list.RowCounts)
	leaf := list.PartitionMigration.Tables[0]
	require.Len(t, leaf.Baseline, 3)
	require.Len(t, leaf.SkippedDetails, 1)
	require.Equal(t, name("mid"), leaf.SkippedDetails[0].Partition)
	require.Equal(t, int64(3), leaf.CommittedRows)
	require.Equal(t, "4", scalar("SELECT COUNT(*) FROM "+p))
	// Preserve quoted mixed-case identifiers when lowercasing is off.
	mixed, summary := id+"Items", id+"Summary"
	defer g.Exec("DROP TABLE IF EXISTS " + mixed)
	defer g.Exec("DROP VIEW IF EXISTS " + summary)
	if oracle {
		src(`CREATE TABLE "` + mixed + `" ("ItemId" NUMBER(9) PRIMARY KEY, "Flag" NUMBER(1) DEFAULT 1)`)
		defer db.Exec(`DROP TABLE "` + mixed + `" PURGE`)
	} else {
		src(`CREATE TABLE "` + mixed + `" ("ItemId" INT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, "Flag" BOOLEAN DEFAULT TRUE)`)
	}
	src(`INSERT INTO "` + mixed + `" ("ItemId") VALUES (7)`)
	src(`CREATE VIEW "` + summary + `" AS SELECT "ItemId","Flag" FROM "` + mixed + `" WHERE "ItemId"=7`)
	if oracle {
		defer db.Exec(`DROP VIEW "` + summary + `"`)
	}
	preserve := func(c Config) *Migrator {
		return NewMigrator(r, w, &Job{LogCh: make(chan string, 250)}, c)
	}
	report := preserve(Config{Mode: "include", Filter: mixed, Content: "both"}).Run(ctx)
	require.False(t, report.HasFailures(), "%+v %+v", report.PartitionMigration, report.Data.Items)
	viewReport, viewItems := preserve(Config{ViewNames: []string{summary}}).RunSelectedViews(ctx)
	require.Equal(t, 1, viewReport.Views.Success, "%+v", viewItems)
	require.Equal(t, "1", scalar("SELECT Flag FROM "+summary))
	if !oracle {
		// PostgreSQL's minimum int4 is outside GNode's signed range.
		// Dropping the maximum identity row must disable native continuation.
		src(`TRUNCATE "` + mixed + `" RESTART IDENTITY`)
		src(`ALTER TABLE "` + mixed + `" ADD n INT`)
		src(`INSERT INTO "` + mixed + `" (n) VALUES (1),(-2147483648)`)
		exec(g, "DROP VIEW "+summary)
		maxRow := preserve(Config{Mode: "include", Filter: mixed, Content: "both", OverwriteExisting: true}).Run(ctx)
		require.NotEmpty(t, maxRow.GBase8aSkipWarning(), "%+v %+v", maxRow.PartitionMigration, maxRow.Data.Items)
		require.Contains(t, fmt.Sprint(maxRow.Warnings), "源最大 ID 2")
		require.Equal(t, "1", scalar("SELECT ItemId FROM "+mixed))
	}

}
