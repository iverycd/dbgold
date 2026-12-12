package pgfamily

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRewriteQualifiedNamesOnly(t *testing.T) {
	sql := `SELECT "S.C" . "Foo""Bar", a."Col" /* outer /* "S.C".t */ end */, 'it''s "S.C".tbl', E'a\'b', $tag$"S.C".q;$tag$ FROM "S.C"."T" a -- "S.C".q`
	got, err := Rewrite(sql, "S.C", `M"Y`, true)
	require.NoError(t, err)
	require.Equal(t, `SELECT "M""Y" . "foo""bar", a."col" /* outer /* "S.C".t */ end */, 'it''s "S.C".tbl', E'a\'b', $tag$"S.C".q;$tag$ FROM "M""Y"."t" a -- "S.C".q`, got)
	for _, fragment := range []string{
		`CHECK (("A" > 10) AND (src.val("A") IS NOT NULL))`,
		`CREATE INDEX "I" ON src."Table" USING gin ("Doc") WHERE ("Active" IS TRUE)`,
		`CREATE INDEX "P" ON src."Table" ((lower("A"))) INCLUDE ("B")`,
		`'src.foo'::text || src."Name"`,
	} {
		got, err = Rewrite(fragment, "src", "Dst", false)
		require.NoError(t, err)
		require.Contains(t, got, `"Dst".`)
		require.Equal(t, fragment, strings.ReplaceAll(got, `"Dst".`, "src."))
	}
}

func TestRewriteSequenceReference(t *testing.T) {
	for _, input := range []string{
		`nextval('"src"."Seq''1"'::regclass)`,
		`nextval('"Seq''1"'::pg_catalog.regclass)`,
		`pg_catalog.nextval('src."Seq''1"')`,
		`pg_catalog.setval('src."Seq''1"', 10, false)`,
		`CAST('src."Seq''1"' AS regclass)`,
	} {
		got, err := Rewrite(input, "src", `X'"Z`, true)
		require.NoError(t, err)
		require.Contains(t, got, `'"X''""Z"."seq''1"'`)
	}
}

func TestRewriteRejectsAmbiguityAndIncompleteDefinitions(t *testing.T) {
	for _, s := range []string{
		`select src.x from other t join t2 as src on true`,
		`SELECT 1; SELECT 2`, `SELECT 'unterminated`, `SELECT "unterminated`, `/*not closed`,
		`SELECT $tag$a;b$$`, `SELECT E'abc\'`, `SELECT U&"a"`,
		`nextval('external.x'::regclass)`, `nextval('10'::regclass)`,
		`nextval('src.seq' || 'suffix')`, `currval(seq_name::regclass)`,
		`CREATE OR REPLACE VIEW src.v AS SELECT 1`,
		`CREATE FUNCTION src.f() RETURNS int LANGUAGE sql SECURITY DEFINER AS $$SELECT 5$$`,
		`CREATE FUNCTION src.f() RETURNS int LANGUAGE plpgsql AS $$BEGIN EXECUTE 'select 5'; END;$$`,
		`CREATE FUNCTION src.f() RETURNS int LANGUAGE sql SET search_path=other AS $$SELECT 5$$`,
		`CREATE FUNCTION src.f() RETURNS int LANGUAGE sql AS $$SELECT set_config('search_path','other',false)$$`,
		`CREATE FUNCTION src.f() RETURNS integer LANGUAGE c AS '/tmp/unknown'`,
	} {
		got, err := Rewrite(s, "src", "dst", false)
		require.Error(t, err, s)
		require.Empty(t, got, s)
	}
}

func TestRoutineSearchPathAndDollarQuoting(t *testing.T) {
	o := ProgramOptions{TargetSchema: `dst$fn$"`, Lower: true}
	sql, err := o.RoutineSQL("src", "procedure", "P", `CREATE OR REPLACE PROCEDURE src."P"(v integer)
 LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'src', 'pg_temp'
 AS $fn$ BEGIN INSERT INTO src."Foo" VALUES ('src.tab', v); END; $fn$`)
	require.NoError(t, err)
	require.Len(t, sql, 1)
	require.Contains(t, sql[0], `CREATE PROCEDURE "dst$fn$"""."p"`)
	require.NotContains(t, sql[0], "REPLACE")
	require.Contains(t, sql[0], `SET search_path TO pg_catalog, "dst$fn$""", pg_temp AS $fn_$`)
	require.Contains(t, sql[0], `INSERT INTO "dst$fn$"""."foo" VALUES ('src.tab', v); END; $fn_$`)
	require.Equal(t, 1, strings.Count(sql[0], "search_path"))
	name, ddl, err := o.RoutineOwner("src", "procedure", "P", `integer, src."MyType"`)
	require.NoError(t, err)
	require.Equal(t, `p(integer, "dst$fn$"""."mytype")`, name)
	require.Equal(t, `ALTER PROCEDURE "dst$fn$"""."p"(integer, "dst$fn$"""."mytype") OWNER TO "dst$fn$"""`, ddl)
}

func TestTriggerStateAndBindings(t *testing.T) {
	o := ProgramOptions{TargetSchema: "Dst"}
	for state, mode := range map[string]string{"O": "", "D": "DISABLE", "A": "ENABLE ALWAYS", "R": "ENABLE REPLICA"} {
		query := `CREATE TRIGGER "Trig" AFTER UPDATE OF "V" ON "T" FOR EACH ROW EXECUTE FUNCTION f('src.arg')`
		ss, err := o.TriggerSQL("src", "T", "Trig", "f", query, state)
		require.NoError(t, err)
		require.Equal(t, `CREATE TRIGGER "Trig" AFTER UPDATE OF "V" ON "Dst"."T" FOR EACH ROW EXECUTE FUNCTION "Dst"."f"('src.arg')`, ss[0])
		if mode == "" {
			require.Len(t, ss, 1)
			continue
		}
		require.Equal(t, `ALTER TABLE "Dst"."T" `+mode+` TRIGGER "Trig"`, ss[1])
	}
	for _, query := range []string{
		`CREATE TRIGGER "Trig" BEFORE INSERT ON "Wrong" EXECUTE FUNCTION f()`,
		`CREATE TRIGGER "Trig" BEFORE INSERT ON "T" EXECUTE FUNCTION other.f()`,
		`CREATE TRIGGER "Trig" BEFORE INSERT ON "T" EXECUTE FUNCTION wrong()`,
	} {
		_, err := o.TriggerSQL("src", "T", "Trig", "f", query, "O")
		require.Error(t, err)
	}
}

func TestOrderAndCycleIsolation(t *testing.T) {
	p := Order([]Program{
		{ID: "a", Kind: "view", Dependencies: []string{"b"}},
		{ID: "b", Kind: "view", Dependencies: []string{"a"}},
		{ID: "trigger", Kind: "trigger", Dependencies: []string{"f"}},
		{ID: "f", Kind: "function", Dependencies: []string{"g"}, BeforeTables: true},
		{ID: "g", Kind: "function"},
	})
	require.Len(t, p, 5)
	require.Equal(t, "g", p[0].ID)
	require.True(t, p[0].BeforeTables)
	require.Equal(t, "f", p[1].ID)
	require.NotEmpty(t, p[2].Reason)
	require.NotEmpty(t, p[3].Reason)
	require.Equal(t, "trigger", p[4].ID)
	require.Empty(t, p[4].Reason)
}

func TestOrderRejectsOverlappingTargetSignatures(t *testing.T) {
	p := Order([]Program{
		{ID: "one", Kind: "function", Name: "F(integer)", TargetName: "f(integer)", SQL: []string{"f"}},
		{ID: "two", Kind: "procedure", Name: "f(integer)", TargetName: "f(integer)", SQL: []string{"p"}},
		{ID: "ok", Kind: "function", Name: "F(text)", TargetName: "f(text)", SQL: []string{"g"}},
	})
	require.Len(t, p, 3)
	for _, program := range p {
		if program.ID == "ok" {
			require.Empty(t, program.Reason)
			require.NotEmpty(t, program.SQL)
		} else {
			require.Contains(t, program.Reason, "同一目标对象")
			require.Empty(t, program.SQL)
		}
	}
}

func TestCompareCatalogStatements(t *testing.T) {
	a := `CREATE FUNCTION "Dst"."f"(x integer) RETURNS integer LANGUAGE sql SET search_path TO pg_catalog, "Dst", pg_temp AS $$ SELECT 1 $$;`
	b := `CREATE OR REPLACE FUNCTION "Dst".f(x integer)
	RETURNS integer LANGUAGE sql SET search_path TO 'pg_catalog', 'Dst', 'pg_temp' AS $function$ SELECT 1 $function$`
	require.True(t, EqualSQL(a, b))
	require.True(t, EqualSQL(`CHECK ("foo" > 1)`, `Check ( foo /*x*/>1);`))
	require.False(t, EqualSQL(a, strings.ReplaceAll(b, "'Dst'", "'dst'")))
	require.False(t, EqualSQL(a, strings.ReplaceAll(b, "SELECT 1", "SELECT 2")))
	require.False(t, EqualSQL(`SELECT 'AA'`, `SELECT 'aa'`))
	require.False(t, EqualSQL(`CHECK ("Foo" > 1)`, `CHECK (foo > 1)`))
	require.False(t, EqualSQL("SELECT 1; SELECT 2", "SELECT 1; SELECT 2"))
	got, err := ConstraintDefinition(`ALTER TABLE ONLY "X"."Y" ADD CONSTRAINT "Mixed Name" UNIQUE (a,b) DEFERRABLE;`)
	require.NoError(t, err)
	require.Equal(t, `UNIQUE (a,b) DEFERRABLE`, got)
	for _, s := range []string{"ALTER TABLE t ADD CONSTRAINT c", "ALTER TABLE t ADD CONSTRAINT c CHECK (a > 0), DROP COLUMN x", "ALTER TABLE t ADD CONSTRAINT c CHECK (a > 0); SELECT 1"} {
		_, err := ConstraintDefinition(s)
		require.Error(t, err, s)
	}
}

func TestStaticDependencyBindingHonorsSelectedSignatures(t *testing.T) {
	programs := []Program{
		{ID: "run", Name: "run()", Kind: "procedure", Definition: `CREATE PROCEDURE "App".run() LANGUAGE plpgsql AS $x$
BEGIN
 INSERT INTO "App"."T" (n) VALUES ("App".seed());
 UPDATE "App"."T" SET n="App".calc(12::integer);
 PERFORM "App".calc('uncertain');
 PERFORM "App".calc(x);
 PERFORM "App".not_selected();
 PERFORM external.f();
 PERFORM 'SELECT * FROM "App".literal';
 -- SELECT * FROM "App".commented
 PERFORM 1 FROM "App".v JOIN "App".data d ON true;
END;$x$`},
		{ID: "seed", Name: "seed()", Kind: "function"},
		{ID: "int", Name: "calc(integer)", Kind: "function"},
		{ID: "text", Name: "calc(text)", Kind: "function"},
		{ID: "view", Name: "v", Kind: "view"},
		{ID: "f", Name: "f()", Kind: "function"},
	}
	BindRoutineReferences(programs, "App")
	require.Equal(t, []string{"seed", "int", "view"}, programs[0].Dependencies)
	require.Equal(t, []string{"T", "data"}, programs[0].DependsOnTables)
}
