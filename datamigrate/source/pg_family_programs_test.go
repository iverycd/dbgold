package source

import (
	"context"
	"errors"
	"testing"

	"dbgold/datamigrate/pgfamily"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGFamilyRoutineCatalogCompatibility(t *testing.T) {
	for _, product := range PGFamilyProducts() {
		t.Run(product, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Product: product, Catalog: "sys_catalog", Fields: map[string]bool{"pg_proc.prokind": true, "pg_proc.propackageid": true}}}
			mock.ExpectQuery(`SELECT .*oidvectortypes.*FROM "sys_catalog"."pg_proc".*x.deptype='e'.*propackageid.*prokind::text='p'`).
				WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Save(integer, text)")).RowsWillBeClosed()
			got, err := r.ListPGFamilyRoutines(t.Context(), "procedures")
			require.NoError(t, err)
			require.Equal(t, []string{"Save(integer, text)"}, got)
		})
	}
}

func TestPGFamilyLegacyRoutineCatalog(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Product: "kingbase", Catalog: "sys_catalog", Fields: map[string]bool{"pg_proc.proisagg": true, "pg_proc.proiswindow": true}}}
	q := `SELECT .*pg_get_functiondef.*FROM "sys_catalog"."pg_proc".*NOT p.proisagg AND NOT p.proiswindow`
	mock.ExpectQuery(q).WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"sig", "definition"}).
		AddRow("x(integer)", `CREATE FUNCTION "App".x(i integer) RETURNS integer LANGUAGE sql AS $$ SELECT i $$`).
		AddRow("x(text)", `CREATE OR REPLACE PROCEDURE "App".x(v text) LANGUAGE sql AS $$ SELECT v $$`))
	got, err := r.ListPGFamilyRoutines(t.Context(), "procedures")
	require.NoError(t, err)
	require.Equal(t, []string{"x(text)"}, got)
	mock.ExpectQuery(q).WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"sig", "definition"}).AddRow("x()", "unknown"))
	_, err = r.ListPGFamilyRoutines(t.Context(), "functions")
	require.ErrorContains(t, err, "识别")
	r.profile.Product = "postgres"
	mock.ExpectQuery(`SELECT .*FROM "sys_catalog"."pg_proc".*NOT p.proisagg AND NOT p.proiswindow AND 'f'::text='f'`).
		WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"sig"}).AddRow("f()"))
	got, err = r.ListPGFamilyRoutines(t.Context(), "function")
	require.NoError(t, err)
	require.Equal(t, []string{"f()"}, got)
	r.profile.Fields = nil
	_, err = r.ListPGFamilyRoutines(t.Context())
	require.ErrorContains(t, err, "类型标记")
}

func TestPGFamilyProgramScopeAndDependencies(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Product: "gaussdb", Catalog: "pg_catalog", Fields: map[string]bool{"pg_proc.proisagg": true, "pg_trigger.tgparentid": true}}}
	o := pgfamily.ProgramOptions{TargetSchema: "Dst", Tables: []string{"T"}, Views: []string{}, Functions: true, Procedures: true, Triggers: true, Scoped: true, LegacyTrigger: true}
	mock.ExpectQuery(`SELECT g.oid.*NOT g.tgisinternal.*g.tgparentid=0 AND t.relname::text=ANY`).
		WithArgs("App", `{"T"}`).WillReturnRows(sqlmock.NewRows([]string{"oid", "table", "name", "ddl", "state", "func", "funcName", "schema"}).
		AddRow(300, "T", "audit", `CREATE TRIGGER audit AFTER UPDATE ON "App"."T" EXECUTE FUNCTION "App".audit()`, "D", 30, "audit", "App"))
	mock.ExpectQuery(`WITH selected AS \(SELECT t.oid,t.relname.*t.relname::text=ANY.*bindings AS`).
		WithArgs("App", `{"T"}`).WillReturnRows(sqlmock.NewRows([]string{"id", "table"}).AddRow(10, "T"))
	mock.ExpectQuery(`WITH RECURSIVE wanted.*p.oid=ANY.*pg_get_functiondef`).WithArgs("App", `{10,30}`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "params", "kind", "def"}).
			AddRow(30, "audit", "", "?", `CREATE FUNCTION "App".audit() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$`).
			AddRow(10, "start", "", "?", `CREATE FUNCTION "App".start() RETURNS integer LANGUAGE sql AS $$SELECT "App".helper()$$`).
			AddRow(20, "helper", "", "?", `CREATE FUNCTION "App".helper() RETURNS integer LANGUAGE sql AS $$SELECT 3$$`))
	mock.ExpectQuery(`WITH selected AS \(SELECT 'routine:'.*UNION ALL SELECT 'trigger:'.*ORDER BY 1,2`).
		WithArgs(`{30,10,20}`, `{300}`, "App").WillReturnRows(sqlmock.NewRows([]string{"id", "ref", "kind", "name"}).
		AddRow("routine:10", 20, "routine", "").AddRow("trigger:300", 30, "routine", "").AddRow("trigger:300", 100, "r", "T"))
	programs, err := r.ReadPGFamilyPrograms(t.Context(), o)
	require.NoError(t, err)
	require.Len(t, programs, 4)
	require.Equal(t, "helper()", programs[0].Name)
	require.True(t, programs[0].BeforeTables)
	require.True(t, programs[1].BeforeTables)
	require.Equal(t, []string{"T"}, programs[1].RequiredByTables)
	require.Equal(t, []string{"routine:20"}, programs[1].Dependencies)
	require.Equal(t, "audit()", programs[2].Name)
	require.Equal(t, []string{"routine:30"}, programs[3].Dependencies)
	require.Equal(t, []string{"T"}, programs[3].DependsOnTables)
	require.Equal(t, []string{`CREATE TRIGGER audit AFTER UPDATE ON "Dst"."T" EXECUTE PROCEDURE "Dst"."audit"()`, `ALTER TABLE "Dst"."T" DISABLE TRIGGER "audit"`}, programs[3].SQL)
}

func TestPGFamilyProgramExplicitSelectionAndFailure(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "APP", profile: PGProfile{Product: "postgres", Catalog: "pg_catalog", Fields: map[string]bool{"pg_proc.prokind": true}}}
	o := pgfamily.ProgramOptions{TargetSchema: "DST", Tables: []string{}, Views: []string{}, Functions: true, Routines: []string{"f(integer, text)"}}
	const ddl = `CREATE FUNCTION "APP".f(integer, text) RETURNS integer LANGUAGE sql SECURITY DEFINER AS $$ SELECT $1 $$`
	mock.ExpectQuery(`WITH RECURSIVE wanted.*oidvectortypes.*=ANY.*pg_get_functiondef`).WithArgs("APP", `{"f(integer, text)"}`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "params", "kind", "def"}).AddRow(2, "f", "integer, text", "f", ddl))
	mock.ExpectQuery(`WITH selected AS \(SELECT 'routine:'.*pg_depend`).WithArgs(`{2}`, "APP").
		WillReturnRows(sqlmock.NewRows([]string{"id", "ref", "kind", "name"}))
	programs, err := r.ReadPGFamilyPrograms(t.Context(), o)
	require.NoError(t, err)
	require.Len(t, programs, 1)
	require.Empty(t, programs[0].SQL)
	require.Equal(t, ddl, programs[0].Definition)
	require.Contains(t, programs[0].Reason, "SECURITY DEFINER")
	o.Functions = false
	o.Routines = []string{}
	o.Views = []string{"chosen"}
	mock.ExpectQuery(`SELECT c.oid,c.relname,pg_get_viewdef.*c.relname::text=ANY`).WithArgs("APP", `{"chosen"}`).
		WillReturnError(errors.New("definition permission denied"))
	programs, err = r.ReadPGFamilyPrograms(t.Context(), o)
	require.NoError(t, err)
	require.Len(t, programs, 1)
	require.Contains(t, programs[0].Reason, "permission denied")
	mock.ExpectQuery(`SELECT c.oid,c.relname,pg_get_viewdef.*c.relname::text=ANY`).WithArgs("APP", `{"chosen"}`).
		WillReturnError(context.Canceled)
	_, err = r.ReadPGFamilyPrograms(t.Context(), o)
	require.ErrorIs(t, err, context.Canceled)
	o.Views = []string{}
	o.Triggers = true
	o.Functions = true
	o.Scoped = true
	o.Routines = nil
	programs, err = r.ReadPGFamilyPrograms(t.Context(), o)
	require.NoError(t, err)
	require.Empty(t, programs)
}
