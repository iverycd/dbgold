package datamigrate

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// These fixtures use only newly created, isolated schemas. Supplying DSNs
// alone never authorizes changes to a running server.
func TestPGFamilyIntegration(t *testing.T) {
	srcDSN := os.Getenv("DBGOLD_PGFAMILY_SOURCE_DSN")
	dstDSN := os.Getenv("DBGOLD_PGFAMILY_TARGET_DSN")
	if srcDSN == "" || os.Getenv("DBGOLD_PGFAMILY_ALLOW_DDL") != "1" {
		t.Skip("需要隔离 PostgreSQL 和 DBGOLD_PGFAMILY_ALLOW_DDL=1")
	}
	if dstDSN == "" {
		dstDSN = srcDSN
	}
	ctx := t.Context()
	src, err := sql.Open("postgres", srcDSN)
	require.NoError(t, err)
	defer src.Close()
	dst, err := sql.Open("postgres", dstDSN)
	require.NoError(t, err)
	defer dst.Close()
	schema := func(db *sql.DB, prefix string) string {
		name := prefix + strings.ReplaceAll(uuid.NewString(), "-", "")
		_, err := db.ExecContext(ctx, "CREATE SCHEMA "+source.QuotePGIdent(name))
		require.NoError(t, err)
		return name
	}
	drop := func(db *sql.DB, name string) {
		_, err := db.Exec("DROP SCHEMA " + source.QuotePGIdent(name) + " CASCADE")
		require.NoError(t, err)
	}
	a, b := schema(src, "Src_"), schema(dst, "Dst_")
	defer drop(src, a)
	defer drop(dst, b)
	s, d := source.QuotePGIdent(a), source.QuotePGIdent(b)
	exec := func(db *sql.DB, text string) {
		t.Helper()
		_, e := db.ExecContext(ctx, text)
		require.NoError(t, e, text)
	}
	scalar := func(query string) int {
		t.Helper()
		var n int
		require.NoError(t, dst.QueryRowContext(ctx, query).Scan(&n), query)
		return n
	}
	from, e := source.NewPostgresProductForPGFamilyContext(ctx, "postgres", "postgres", srcDSN, a, source.ConnPoolConfig{})
	require.NoError(t, e)
	defer from.Close()
	to, e := target.NewPostgres(dstDSN, b, target.ConnPoolConfig{})
	require.NoError(t, e)
	defer to.Close()
	migrator := func(c Config) *Migrator {
		c.CaptureRepair = true
		c.TargetSchema = b
		c.TargetDBType = "postgres"
		c.MaxParallel = 3
		c.PageSize = 1
		return NewMigrator(from, to, &Job{LogCh: make(chan string, 4096)}, c)
	}
	check := func(r MigrationReport) {
		t.Helper()
		if r.HasFailures() {
			t.Fatalf("issues=%+v tables=%+v data=%+v keys=%+v constraints=%+v indexes=%+v seq=%+v triggers=%+v routines=%+v/%+v views=%+v validation=%+v", r.PGFamilyPreflight.Issues, r.Tables.Items, r.Data.Items, r.PrimaryKeys.Items, r.Constraints.Items, r.Indexes.Items, r.Sequences.Items, r.Triggers.Items, r.Functions, r.Procedures, r.Views.Items, r.DataValidation)
		}
	}
	exec(src, "CREATE FUNCTION "+s+".seed() RETURNS integer LANGUAGE sql AS $$SELECT 10$$")
	exec(src, "CREATE SEQUENCE "+s+".standalone START 43 INCREMENT 3")
	exec(src, "CREATE SEQUENCE "+s+".shared START 100")
	exec(src, "CREATE TABLE "+s+`."Parent" ("Id" bigint GENERATED ALWAYS AS IDENTITY (START 7 INCREMENT 3) PRIMARY KEY, n numeric(34,9) DEFAULT `+s+`.seed() NOT NULL, data bytea, x jsonb, bag integer[], "K" text UNIQUE, note text DEFAULT 'Keep.Case', ts timestamptz, other integer GENERATED ALWAYS AS ("Id" + 10) STORED, fk bigint DEFAULT nextval('`+s+`.shared'), CONSTRAINT positive CHECK (n > 0))`)
	exec(src, "CREATE INDEX part_expr ON "+s+`."Parent" (lower("K") DESC) WHERE "K" IS NOT NULL`)
	exec(src, "COMMENT ON COLUMN "+s+`."Parent"."K" IS '文本''备注'`)
	exec(src, "COMMENT ON TABLE "+s+`."Parent" IS '表备注'`)
	exec(src, "INSERT INTO "+s+`."Parent"("K",n,data,x,bag,ts) VALUES ('One',123456789012345678901.123456789,decode('0041ff','hex'),'{"k":1}',ARRAY[2,3,NULL],'2020-01-02 03:04:05+08'),('Two',9,NULL,NULL,NULL,NULL)`)
	exec(src, "CREATE TABLE "+s+`.child (id serial PRIMARY KEY, parent bigint REFERENCES `+s+`."Parent"("Id") ON DELETE CASCADE, fk bigint DEFAULT nextval('`+s+`.shared'))`)
	exec(src, "INSERT INTO "+s+".child(parent) VALUES (7),(10)")
	exec(src, "CREATE TABLE "+s+".ranges(n integer NOT NULL, v text) PARTITION BY RANGE(n)")
	exec(src, "CREATE TABLE "+s+".ranges_1 PARTITION OF "+s+".ranges FOR VALUES FROM (0) TO (10)")
	exec(src, "CREATE TABLE "+s+".ranges_2 PARTITION OF "+s+".ranges FOR VALUES FROM (10) TO (20)")
	exec(src, "INSERT INTO "+s+".ranges VALUES (1,'a'),(1,'a'),(3,NULL)")
	exec(src, "CREATE FUNCTION "+s+`.set_n() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN NEW.n:=NEW.n+5;RETURN NEW;END;$$`)
	exec(src, "CREATE TRIGGER adjust BEFORE INSERT ON "+s+`."Parent" FOR EACH ROW EXECUTE FUNCTION `+s+".set_n()")
	exec(src, "CREATE PROCEDURE "+s+`.change_note() LANGUAGE plpgsql AS $$BEGIN UPDATE `+s+`."Parent" SET note='changed'; END;$$`)
	exec(src, "CREATE VIEW "+s+`.chosen AS SELECT * FROM `+s+`."Parent"`)
	exec(src, "CREATE VIEW "+s+".unrelated AS SELECT 1 AS x")
	run := migrator(Config{Mode: "all", Content: "both", MigrateRoutines: true, MigrateTriggers: true})
	plan := run.PreflightPGFamily(ctx)
	require.True(t, plan.Ready, "%+v", plan.Issues)
	require.Zero(t, scalar("SELECT count(*) FROM information_schema.tables WHERE table_schema='"+b+"'"))
	report := run.Run(ctx)
	check(report)
	require.Equal(t, 3, report.Tables.Success)
	require.Equal(t, 3, report.Data.Success)
	require.Len(t, report.RowCounts, 3)
	require.Equal(t, 4, report.Sequences.Success)
	require.Equal(t, 1, report.Triggers.Success)
	require.Equal(t, 2, report.Functions.Success)
	require.Equal(t, 1, report.Procedures.Success)
	require.NotNil(t, report.RepairManifest)
	require.Equal(t, 1, scalar("SELECT count(*) FROM "+d+`."Parent" WHERE "Id"=7 AND n=123456789012345678901.123456789 AND other=17 AND data=decode('0041ff','hex') AND bag=ARRAY[2,3,NULL] AND x='{"k":1}'::jsonb AND ts='2020-01-02 03:04:05+08' AND note='Keep.Case'`))
	require.Equal(t, 43, scalar("SELECT nextval('"+d+".standalone')"))
	exec(dst, "INSERT INTO "+d+`."Parent"("K") VALUES('Three')`)
	require.Equal(t, 15, scalar("SELECT n::int FROM "+d+`."Parent" WHERE "Id"=13`))
	exec(dst, "CALL "+d+".change_note()")
	require.Equal(t, 3, scalar("SELECT count(*) FROM "+d+`."Parent" WHERE note='changed'`))
	require.Zero(t, scalar("SELECT count(*) FROM information_schema.views WHERE table_schema='"+b+"'"))
	views, results := migrator(Config{ViewNames: []string{"chosen"}}).RunSelectedViews(ctx)
	check(views)
	require.Len(t, results, 1)
	require.Equal(t, 3, scalar("SELECT count(*) FROM "+d+".chosen"))
	require.Equal(t, 1, scalar("SELECT count(*) FROM information_schema.views WHERE table_schema='"+b+"'"))
	require.Equal(t, 1, scalar("SELECT count(*) FROM pg_indexes WHERE schemaname='"+b+"' AND indexname='part_expr' AND indexdef ILIKE '%WHERE%'"))
	require.Equal(t, 1, scalar("SELECT count(*) FROM pg_class WHERE oid='"+d+`."Parent"'::regclass AND obj_description(oid)='表备注' AND col_description(oid,6)='文本''备注'`))
	_, e = dst.ExecContext(ctx, "INSERT INTO "+d+".child(parent) VALUES(12345)")
	require.Error(t, e)
	_, e = dst.ExecContext(ctx, "INSERT INTO "+d+`."Parent"(n) VALUES(-10)`)
	require.Error(t, e)
	// Appending must include the existing baseline and retain per-leaf checks.
	appendPart := migrator(Config{Mode: "include", Filter: "ranges", Content: "data_only", ValidateData: true}).Run(ctx)
	check(appendPart)
	require.Len(t, appendPart.RowCounts, 1)
	require.EqualValues(t, 3, appendPart.RowCounts[0].Dst)
	require.Equal(t, 6, scalar("SELECT count(*) FROM "+d+".ranges"))
	exec(src, "CREATE TABLE "+s+".fresh(v int)")
	exec(src, "INSERT INTO "+s+".fresh VALUES (22)")
	partial := migrator(Config{Mode: "include", Filter: "fresh,child", Content: "both"}).Run(ctx)
	require.True(t, partial.HasFailures())
	require.True(t, partial.PGFamilyPreflight.CanStart)
	require.Equal(t, 1, partial.Tables.Success)
	require.Equal(t, 22, scalar("SELECT v FROM "+d+".fresh"))
	exec(src, "CREATE TABLE "+s+".retained(id int primary key)")
	exec(dst, "CREATE TABLE "+d+".retained(id int primary key)")
	exec(dst, "INSERT INTO "+d+".retained VALUES (11),(22)")
	exec(dst, "CREATE TABLE "+d+".dep(id integer REFERENCES "+d+".retained(id))")
	protected := migrator(Config{Mode: "include", Filter: "retained", Content: "both", OverwriteExisting: true}).Run(ctx)
	require.True(t, protected.HasFailures())
	require.Equal(t, 0, protected.Data.Success)
	require.NotEmpty(t, protected.Tables.Items)
	require.NotNil(t, protected.Tables.Items[0].DriverError, "%+v", protected.Tables.Items)
	require.Equal(t, 2, scalar("SELECT count(*) FROM "+d+".retained"))
	require.Equal(t, 1, scalar("SELECT count(*) FROM pg_constraint WHERE conrelid='"+d+".dep'::regclass AND contype='f'"))
	t.Run("scope", func(t *testing.T) {
		same, err := target.NewPostgres(srcDSN, a, target.ConnPoolConfig{})
		require.NoError(t, err)
		defer same.Close()
		require.ErrorContains(t, CheckPGFamilyScope(ctx, from, same, Config{}), "同一实例")
		require.NoError(t, CheckPGFamilyScope(ctx, from, to, Config{PGFamilySameEndpoint: true}))
		if srcDSN != dstDSN {
			exec(dst, "CREATE SCHEMA "+s)
			defer drop(dst, a)
			other, err := target.NewPostgres(dstDSN, a, target.ConnPoolConfig{})
			require.NoError(t, err)
			defer other.Close()
			require.NoError(t, CheckPGFamilyScope(ctx, from, other, Config{}))
		}
		empty := migrator(Config{Mode: "include", Filter: "nothing_found"}).Run(ctx)
		require.True(t, empty.HasFailures())
		require.False(t, empty.PGFamilyPreflight.CanStart)
		require.Contains(t, empty.PGFamilyPreflight.Issues[0].Reason, "没有匹配")
	})
	t.Run("rebuild orders selected children first", func(t *testing.T) {
		exec(src, "CREATE TABLE "+s+".aa(id int PRIMARY KEY)")
		exec(src, "CREATE TABLE "+s+".zz(id int PRIMARY KEY, pid int REFERENCES "+s+".aa(id))")
		exec(src, "INSERT INTO "+s+".aa VALUES (17)")
		exec(src, "INSERT INTO "+s+".zz VALUES (3,17)")
		cfg := Config{Mode: "include", Filter: "aa,zz", Content: "both", OverwriteExisting: true}
		check(migrator(cfg).Run(ctx))
		exec(dst, "INSERT INTO "+d+".aa VALUES (33)")
		r := migrator(cfg).Run(ctx)
		check(r)
		require.Equal(t, 2, r.PrimaryKeys.Success)
		require.Equal(t, 1, r.Constraints.Success)
		require.Equal(t, 1, scalar("SELECT count(*) FROM "+d+".aa"))
		require.Equal(t, 17, scalar("SELECT pid FROM "+d+".zz"))
		require.Equal(t, []string{"zz", "aa"}, r.PGFamilyPreflight.order)
	})
	t.Run("include passes target constraints to database", func(t *testing.T) {
		exec(src, "CREATE TABLE "+s+".checkme(n integer)")
		exec(src, "INSERT INTO "+s+".checkme VALUES(-1)")
		exec(dst, "CREATE TABLE "+d+".checkme(n integer CONSTRAINT must_positive CHECK(n>0))")
		r := migrator(Config{Mode: "include", Filter: "checkme", Content: "data_only"}).Run(ctx)
		require.True(t, r.PGFamilyPreflight.Ready, "%+v", r.PGFamilyPreflight.Issues)
		require.Equal(t, 1, r.Data.Failed)
		require.NotNil(t, r.Data.Items[0].DriverError, "%+v", r.Data.Items)
		require.Contains(t, r.Data.Items[0].DriverError.Message, "must_positive")
		require.Zero(t, scalar("SELECT count(*) FROM "+d+".checkme"))
		p := migrator(Config{Mode: "exclude", Filter: "nothing_found", Content: "data_only"}).PreflightPGFamily(ctx)
		require.ErrorContains(t, p.blocked[tableRef("checkme")], "CHECK")
		require.NoError(t, p.blocked[tableRef("zz")])
	})
	t.Run("schema only, recovery and sequence progress", func(t *testing.T) {
		exec(src, "CREATE TABLE "+s+`."CaseMap" ("N" integer GENERATED BY DEFAULT AS IDENTITY (START 2 INCREMENT 2), g integer GENERATED ALWAYS AS ("N"*3) STORED)`)
		exec(src, "INSERT INTO "+s+`."CaseMap"("N") VALUES (20),(31)`)
		cfg := Config{Mode: "include", Filter: "CaseMap", Content: "schema_only", TargetDBType: "postgres", TargetSchema: b, LowerCaseNames: true}
		r := migrator(cfg).Run(ctx)
		check(r)
		require.Zero(t, scalar("SELECT count(*) FROM "+d+".casemap"))
		cfg.Content = "both"
		cfg.ValidateData = true
		obj := familyTableRecord(t, r, "CaseMap")
		obj.DataStatus = "failed"
		p, err := PreviewRecovery(ctx, from, to, cfg, obj, nil, nil)
		require.NoError(t, err)
		res, err := RunRecovery(ctx, from, to, cfg, p, false, nil)
		require.NoError(t, err)
		require.EqualValues(t, 2, res.CommittedRows)
		require.Equal(t, 93, scalar("SELECT g FROM "+d+".casemap WHERE n=31"))
		require.Equal(t, 32, scalar("INSERT INTO "+d+".casemap DEFAULT VALUES RETURNING n"))
		cfg.Content = "data_only"
		_, err = PreviewRecovery(ctx, from, to, cfg, obj, nil, nil)
		require.ErrorContains(t, err, "追加目标非空")
		check(migrator(cfg).Run(ctx))
		require.Equal(t, 34, scalar("INSERT INTO "+d+".casemap DEFAULT VALUES RETURNING n"))
	})
	t.Run("partition recovery", func(t *testing.T) {
		cfg := Config{Mode: "include", Filter: "ranges", Content: "both", TargetDBType: "postgres", TargetSchema: b, ValidateData: true}
		obj := familyTableRecord(t, report, "ranges")
		obj.DataStatus = "failed"
		p, err := PreviewRecovery(ctx, from, to, cfg, obj, nil, nil)
		require.NoError(t, err)
		_, err = RunRecovery(ctx, from, to, cfg, p, false, nil)
		require.ErrorContains(t, err, "单独确认")
		require.Equal(t, 6, scalar("SELECT count(*) FROM "+d+".ranges"))
		res, err := RunRecovery(ctx, from, to, cfg, p, true, nil)
		require.NoError(t, err)
		require.EqualValues(t, 3, res.CommittedRows)
		require.Equal(t, 3, scalar("SELECT count(*) FROM "+d+".ranges"))
	})
	t.Run("retry failed view using frozen SQL", func(t *testing.T) {
		exec(src, "CREATE TABLE "+s+".needed(id int)")
		exec(src, "CREATE VIEW "+s+".needs_table AS SELECT id FROM "+s+".needed")
		r, _ := migrator(Config{ViewNames: []string{"needs_table"}}).RunSelectedViews(ctx)
		require.True(t, r.HasFailures())
		require.NotNil(t, r.RepairManifest)
		require.Len(t, r.RepairManifest.Objects, 1)
		obj := r.RepairManifest.Objects[0]
		require.Equal(t, "failed", obj.Status, "%+v", obj)
		require.True(t, obj.TrustedPGFamily())
		exec(dst, "CREATE TABLE "+d+".needed(id int)")
		out, err := target.ExecuteRepair(ctx, to, obj, obj.Units, nil)
		require.NoError(t, err, "%+v", obj.Units)
		require.Equal(t, "succeeded", out[0].Status)
		require.Zero(t, scalar("SELECT count(*) FROM "+d+".needs_table"))
	})
	t.Run("standalone objects and exact routine selection", func(t *testing.T) {
		exec(src, "CREATE FUNCTION "+s+".times_n(n integer) RETURNS integer LANGUAGE sql AS $$SELECT n*2$$")
		exec(src, "CREATE FUNCTION "+s+".times_n(n integer,v integer) RETURNS integer LANGUAGE sql AS $$SELECT n*v$$")
		job := Config{Objects: []string{"functions"}, RoutineNames: []string{"times_n(integer, integer)"}}
		r := migrator(job).Run(ctx)
		check(r)
		require.Equal(t, 1, r.Functions.Success)
		require.Equal(t, 28, scalar("SELECT "+d+".times_n(4,7)"))
		require.Equal(t, 1, scalar("SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='"+b+"' AND p.proname='times_n'"))
		check(migrator(job).Run(ctx))
		r = migrator(Config{Objects: []string{"primary_keys", "foreign_keys"}, TableNames: []string{"zz"}}).Run(ctx)
		check(r)
		require.Equal(t, 1, r.PrimaryKeys.Success)
		require.Equal(t, 1, r.Constraints.Success)
	})
	t.Run("comments and sequence defaults", func(t *testing.T) {
		comments := Config{Objects: []string{"comments"}, TableNames: []string{"Parent"}}
		check(migrator(comments).Run(ctx))
		exec(dst, "COMMENT ON TABLE "+d+`."Parent" IS 'keep existing'`)
		conflict := migrator(comments).Run(ctx)
		require.Equal(t, 1, conflict.Comments.Failed)
		require.Equal(t, 1, scalar("SELECT count(*) FROM pg_class WHERE oid='"+d+`."Parent"'::regclass AND obj_description(oid)='keep existing'`))

		exec(src, "CREATE SEQUENCE "+s+".offset_seq START 7 INCREMENT 2")
		exec(src, "CREATE TABLE "+s+".offsets(n integer DEFAULT nextval('"+s+".offset_seq')+100)")
		exec(dst, "CREATE TABLE "+d+".offsets(n integer DEFAULT 88)")
		job := Config{Objects: []string{"sequences"}, TableNames: []string{"offsets"}}
		r := migrator(job).Run(ctx)
		require.True(t, r.HasFailures())
		require.Equal(t, 88, scalar("INSERT INTO "+d+".offsets DEFAULT VALUES RETURNING n"))
		exec(dst, "ALTER TABLE "+d+".offsets ALTER COLUMN n DROP DEFAULT")
		check(migrator(job).Run(ctx))
		require.Equal(t, 107, scalar("INSERT INTO "+d+".offsets DEFAULT VALUES RETURNING n"))
	})
	t.Run("blocked table keeps definition and no writes", func(t *testing.T) {
		exec(src, "CREATE TYPE "+s+".custom_kind AS ENUM('ok','pending')")
		exec(src, "CREATE SEQUENCE "+s+".typed_seq")
		exec(src, "CREATE TABLE "+s+".typed(v "+s+".custom_kind, n int DEFAULT nextval('"+s+".typed_seq'))")
		exec(dst, "CREATE TABLE "+d+".typed(v text)")
		exec(dst, "INSERT INTO "+d+".typed VALUES('keep')")
		r := migrator(Config{Mode: "include", Filter: "typed", Content: "both", OverwriteExisting: true}).Run(ctx)
		require.True(t, r.HasFailures())
		require.False(t, r.PGFamilyPreflight.CanStart)
		require.Contains(t, r.Tables.Items[0].SourceDDL, "custom_kind")
		require.Equal(t, 1, scalar("SELECT count(*) FROM "+d+".typed WHERE v='keep'"))
		exec(src, "CREATE TABLE "+s+".other_good(n int)")
		partial := migrator(Config{Mode: "include", Filter: "typed,other_good", Content: "both", OverwriteExisting: true}).Run(ctx)
		require.Equal(t, 1, partial.Tables.Success)
		require.Zero(t, scalar("SELECT count(*) FROM pg_sequences WHERE schemaname='"+b+"' AND sequencename='typed_seq'"))
	})
	t.Run("preserve independent sequence progress", func(t *testing.T) {
		exec(src, "CREATE SEQUENCE "+s+".already START 91")
		exec(dst, "CREATE SEQUENCE "+d+".already START 91")
		exec(src, "CREATE TABLE "+s+".seq_user(i bigint DEFAULT nextval('"+s+".already'))")
		cfg := Config{Mode: "include", Filter: "seq_user", Content: "schema_only"}
		check(migrator(cfg).Run(ctx))
		require.Equal(t, 91, scalar("INSERT INTO "+d+".seq_user DEFAULT VALUES RETURNING i"))
		cfg.OverwriteExisting = true
		r := migrator(cfg).Run(ctx)
		require.False(t, r.PGFamilyPreflight.CanStart)
		require.Equal(t, 1, scalar("SELECT count(*) FROM "+d+".seq_user"))
		require.Equal(t, 92, scalar("INSERT INTO "+d+".seq_user DEFAULT VALUES RETURNING i"))
	})
	for _, o := range report.RepairManifest.Objects {
		if o.Kind == "index" && o.TargetName == "part_expr" {
			require.True(t, o.TrustedPGFamily())
			changed := o
			changed.Units = append([]repair.Unit{}, o.Units...)
			changed.Units[0].SQL = "SELECT 1"
			require.False(t, changed.TrustedPGFamily())
			return
		}
	}
	t.Fatal("missing expression index repair record")
}

func familyTableRecord(t *testing.T, r MigrationReport, table string) repair.Object {
	t.Helper()
	require.NotNil(t, r.RepairManifest)
	for _, o := range r.RepairManifest.Objects {
		if o.Kind == "table" && o.SourceTable == table {
			return o
		}
	}
	t.Fatalf("missing repair manifest table %s", table)
	return repair.Object{}
}
