package source

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"testing"

	"dbgold/datamigrate/pgfamily"
	"github.com/stretchr/testify/require"
)

// Create only random, previously absent schemas on an explicitly disposable
// server. Exercise the real PG deparser, including its search_path spelling.
func TestPGFamilyProgramsIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PGFAMILY_SOURCE_DSN")
	if dsn == "" || os.Getenv("DBGOLD_PGFAMILY_ALLOW_DDL") != "1" {
		t.Skip("需要隔离 PG 和 DBGOLD_PGFAMILY_ALLOW_DDL=1")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err, query)
	}
	var suffix [8]byte
	_, err = rand.Read(suffix[:])
	require.NoError(t, err)
	src, dst := "Src."+hex.EncodeToString(suffix[:]), "Dst."+hex.EncodeToString(suffix[:])
	s, d := QuotePGIdent(src), QuotePGIdent(dst)
	exec("CREATE SCHEMA " + s)
	defer exec("DROP SCHEMA " + s + " CASCADE")
	exec("CREATE SCHEMA " + d)
	defer exec("DROP SCHEMA " + d + " CASCADE")
	exec("CREATE FUNCTION " + s + `."Start"() RETURNS integer LANGUAGE sql AS $$SELECT 10$$`)
	exec("CREATE TABLE " + s + `."Data" ("Val" integer DEFAULT ` + s + `."Start"())`)
	exec("CREATE FUNCTION " + s + `."Inc"(integer) RETURNS integer LANGUAGE sql AS $$SELECT $1 + 1$$`)
	exec("CREATE FUNCTION " + s + `."Inc"(text) RETURNS text LANGUAGE sql AS $$SELECT $1 || 'ok'$$`)
	exec("CREATE PROCEDURE " + s + `."Set"(v integer) LANGUAGE plpgsql AS $p$BEGIN UPDATE ` + s + `."Data" SET "Val"=v; END;$p$`)
	exec("CREATE FUNCTION " + s + `."Log"() RETURNS trigger LANGUAGE plpgsql AS $fn$BEGIN NEW."Val":=NEW."Val"+3; RETURN NEW; END;$fn$`)
	exec("CREATE TRIGGER \"Adjust\" BEFORE INSERT ON " + s + `."Data" FOR EACH ROW EXECUTE FUNCTION ` + s + `."Log"()`)
	exec("ALTER TABLE " + s + `."Data" ENABLE ALWAYS TRIGGER "Adjust"`)
	exec("CREATE VIEW " + s + `."Z" WITH (security_barrier=true) AS SELECT ` + s + `."Inc"("Val") AS "Result" FROM ` + s + `."Data"`)
	exec("CREATE VIEW " + s + `."A" AS SELECT * FROM ` + s + `."Z"`)
	reader := &PostgresReader{db: db, schema: src, metadataMode: pgMetadataOptionalObjects}
	require.NoError(t, reader.detectProfile(ctx, "postgres"))
	routines, err := reader.ListPGFamilyRoutines(ctx, "functions", "procedures")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"Inc(integer)", "Inc(text)", "Set(integer)", "Log()", "Start()"}, routines)
	opt := pgfamily.ProgramOptions{TargetSchema: dst, Tables: []string{"Data"}, Scoped: true, Views: []string{}, Functions: true, Procedures: true, Triggers: true}
	programs, err := reader.ReadPGFamilyPrograms(ctx, opt)
	require.NoError(t, err)
	require.Len(t, programs, 3, "%+v", programs)
	require.True(t, programs[0].BeforeTables)
	require.Equal(t, []string{"Data"}, programs[0].RequiredByTables)
	require.Equal(t, "Log()", programs[1].Name)
	require.Equal(t, "Adjust", programs[2].Name)
	opt.Scoped = false
	opt.Lower = true
	opt.Views = []string{"A", "Z"}
	programs, err = reader.ReadPGFamilyPrograms(ctx, opt)
	require.NoError(t, err)
	require.Len(t, programs, 8, "%+v", programs)
	for _, p := range programs {
		require.Empty(t, p.Reason, "%+v", p)
		if p.Name == "Set(integer)" {
			require.Equal(t, []string{"Data"}, p.DependsOnTables)
		}
		for _, query := range p.SQL {
			exec(query)
		}
		if p.BeforeTables {
			exec("CREATE TABLE " + d + ".data (val integer DEFAULT " + d + ".start())")
		}
	}
	exec("INSERT INTO " + d + ".data DEFAULT VALUES")
	var val int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT result FROM "+d+".a").Scan(&val))
	require.Equal(t, 14, val)
	exec("CALL " + d + ".set(20)")
	require.NoError(t, db.QueryRowContext(ctx, "SELECT result FROM "+d+".a").Scan(&val))
	require.Equal(t, 21, val)
	exec("CREATE FUNCTION " + s + `."Zebra"() RETURNS integer LANGUAGE sql AS $$SELECT 41$$`)
	exec("CREATE FUNCTION " + s + `."Alpha"() RETURNS integer LANGUAGE sql AS $$SELECT ` + s + `."Zebra"() + 1$$`)
	opt = pgfamily.ProgramOptions{TargetSchema: dst, Views: []string{}, Functions: true, Routines: []string{"Alpha()", "Zebra()"}}
	programs, err = reader.ReadPGFamilyPrograms(ctx, opt)
	require.NoError(t, err)
	require.Len(t, programs, 2)
	require.Equal(t, "Zebra()", programs[0].Name)
	require.Equal(t, []string{programs[0].ID}, programs[1].Dependencies)
	for _, p := range programs {
		require.Empty(t, p.Reason)
		exec(p.SQL[0])
	}
	require.NoError(t, db.QueryRowContext(ctx, "SELECT "+d+`."Alpha"()`).Scan(&val))
	require.Equal(t, 42, val)
	reader.schema = dst
	opt = pgfamily.ProgramOptions{TargetSchema: src, Views: []string{}, Functions: true, Routines: []string{"log()"}}
	programs, err = reader.ReadPGFamilyPrograms(ctx, opt)
	require.NoError(t, err)
	require.Len(t, programs, 1)
	require.Empty(t, programs[0].Reason, "%+v", programs[0])
}

func TestPGFamilyMetadataIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PGFAMILY_SOURCE_DSN")
	if dsn == "" || os.Getenv("DBGOLD_PGFAMILY_ALLOW_DDL") != "1" {
		t.Skip("需要隔离 PG 和 DBGOLD_PGFAMILY_ALLOW_DDL=1")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err, query)
	}
	var suffix [8]byte
	_, err = rand.Read(suffix[:])
	require.NoError(t, err)
	schema := "Metadata_" + hex.EncodeToString(suffix[:])
	q := QuotePGIdent(schema)
	exec("CREATE SCHEMA " + q)
	defer exec("DROP SCHEMA " + q + " CASCADE")
	exec("CREATE SEQUENCE " + q + ".gen START 20 INCREMENT BY 2")
	exec("CREATE TABLE " + q + ".slots(n integer DEFAULT (nextval('" + q + ".gen'::regclass) + 100), span int4range, CONSTRAINT non_overlapping EXCLUDE USING gist (span WITH &&))")
	exec("CREATE INDEX other_idx ON " + q + ".slots(n)")
	exec("CREATE TABLE " + q + `.other("Name" text COLLATE "C")`)
	r := &PostgresReader{db: db, schema: schema, metadataMode: pgMetadataOptionalObjects}
	require.NoError(t, r.detectProfile(ctx, "postgres"))
	table, issues, err := r.ReadPGFamilyTable(ctx, "slots", false, true)
	require.NoError(t, err)
	require.Empty(t, issues)
	require.Len(t, table.Indexes, 1)
	require.Equal(t, "other_idx", table.Indexes[0].IndexName)
	require.Len(t, table.Checks, 1)
	require.Equal(t, "non_overlapping", table.Checks[0].Name)
	require.Contains(t, table.Checks[0].Definition, "EXCLUDE USING gist")
	require.Empty(t, table.Info.Columns[0].Extra)
	require.Len(t, table.Sequences, 1)
	require.Equal(t, "gen", table.Sequences[0].Name)
	require.EqualValues(t, 20, table.Sequences[0].OriginalStart)
	require.EqualValues(t, 2, table.Sequences[0].Increment)
	require.False(t, table.Sequences[0].IsCalled)
	table, issues, err = r.ReadPGFamilyTable(ctx, "slots", true, true)
	require.NoError(t, err)
	require.Empty(t, issues)
	require.Empty(t, table.Sequences)
	require.Len(t, table.Checks, 1)
	_, _, err = r.ReadPGFamilyTable(ctx, "other", false, true)
	require.ErrorContains(t, err, "COLLATE")
	_, _, err = r.ReadPGFamilyTable(ctx, "other", false, true, "comments")
	require.NoError(t, err)
	table, issues, err = r.ReadPGFamilyTable(ctx, "slots", false, true, "comments")
	require.NoError(t, err)
	require.Empty(t, issues)
	require.Empty(t, table.Indexes)
	require.Empty(t, table.Checks)
	require.Empty(t, table.Sequences)
	table, _, err = r.ReadPGFamilyTable(ctx, "slots", false, true, "sequences")
	require.NoError(t, err)
	require.Len(t, table.Sequences, 1)
	require.Empty(t, table.Indexes)
	require.Empty(t, table.Checks)
	exec("CREATE TABLE " + q + ".restricted(id integer)")
	exec("ALTER TABLE " + q + ".restricted ENABLE ROW LEVEL SECURITY")
	exec("CREATE TABLE " + q + ".base(id integer)")
	exec("CREATE TABLE " + q + ".child() INHERITS (" + q + ".base)")
	names, err := r.ListPGFamilyTables(ctx, nil)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"slots", "other", "restricted", "base", "child"}, names)
	names, err = r.ListPGFamilyTables(ctx, []string{"base", "slots"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"slots", "base"}, names)
	_, _, err = r.ReadPGFamilyTable(ctx, "restricted", true, false)
	require.ErrorContains(t, err, "行级安全")
	for _, name := range []string{"base", "child"} {
		_, _, err = r.ReadPGFamilyTable(ctx, name, true, false)
		require.ErrorContains(t, err, "继承")
	}
}
