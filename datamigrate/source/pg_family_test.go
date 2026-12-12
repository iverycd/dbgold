package source

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func pgFamilyTestProfile() PGProfile {
	return PGProfile{
		Catalog:   "pg_catalog",
		Fields:    map[string]bool{"pg_class.relrowsecurity": true, "pg_inherits.inhparent": true, "pg_inherits.inhrelid": true},
		Functions: map[string]bool{"has_table_privilege": true, "pg_get_indexdef": true, "pg_get_constraintdef": true, "obj_description": true, "col_description": true},
	}
}

func TestPGFamilyAppendDoesNotReadSequenceState(t *testing.T) {
	for _, check := range []bool{true, false} {
		t.Run(map[bool]string{true: "all", false: "include"}[check], func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &PostgresReader{db: db, schema: "App", profile: pgFamilyTestProfile()}
			const arg = `{"T"}`
			mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind.*c.relname::text=ANY`).WithArgs("App", arg).WillReturnRows(pgSnapshotIdentityRows().AddRow(9, "T", "r", false, nil, true, false))
			empty := func(q string) {
				mock.ExpectQuery(q).WithArgs("App", arg).WillReturnRows(sqlmock.NewRows([]string{"unused"}))
			}
			if check {
				empty(`SELECT t.relname,i.relname,.*ex.conindid=ix.indexrelid AND ex.contype='x'.*t.relname::text=ANY`)
				empty(`SELECT c.conname,t.relname,.*pg_get_constraintdef.*t.relname::text=ANY`)
			} else {
				empty(`SELECT t.relname,i.relname,.*ix.indisprimary AND t.relname::text=ANY`)
				empty(`SELECT c.conname,t.relname,rn.nspname,rt.relname FROM .*t.relname::text=ANY`)
			}
			mock.ExpectQuery(`SELECT a.attnum,a.attname,t.typname`).WithArgs("App", "T").WillReturnRows(sqlmock.NewRows([]string{"ordinal", "name", "type", "kind", "schema", "mod", "nullable", "default", "identity", "generated", "comment", "formatted"}).AddRow(1, "n", "int8", "b", "pg_catalog", -1, false, `nextval('"App".seq'::regclass)`, "", "", nil, "bigint"))
			if check {
				empty(`SELECT t.relname,c.conname,c.contype.*t.relname::text=ANY`)
				empty(`SELECT t.relname,i.relname FROM .*t.relname::text=ANY`)
			}
			// This user has table SELECT only. Any sequence query would add an
			// unexpected metadata issue and stop an otherwise valid append.
			table, issues, err := r.ReadPGFamilyTable(t.Context(), "T", true, check)
			require.NoError(t, err)
			require.Empty(t, issues)
			require.Empty(t, table.Sequences)
			require.Equal(t, "auto_increment", table.Info.Columns[0].Extra)
		})
	}
}

func TestPGFamilyBlocksCollationBeforeFurtherMetadata(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "App", profile: pgFamilyTestProfile()}
	r.profile.Catalog = "sys_catalog"
	r.profile.Fields["pg_attribute.attcollation"], r.profile.Fields["pg_type.typcollation"] = true, true
	mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind.*c.relname::text=ANY`).WithArgs("App", `{"T"}`).WillReturnRows(pgSnapshotIdentityRows().AddRow(7, "T", "r", false, nil, true, false))
	mock.ExpectQuery(`SELECT a.attname FROM "sys_catalog"."pg_attribute".*a.attcollation<>t.typcollation`).WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Code"))
	_, _, err := r.ReadPGFamilyTable(t.Context(), "T", false, true)
	require.ErrorContains(t, err, "T.Code")
	require.ErrorContains(t, err, "COLLATE")
}

func TestPGFamilyScopedTableListAndLegacyCatalog(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("KingbaseES V8"))
	mock.ExpectQuery(`SELECT c.relname, a.attname FROM pg_catalog.pg_attribute`).WithArgs("pg_catalog").
		WillReturnRows(sqlmock.NewRows([]string{"table", "column"}).AddRow("pg_class", "relname").AddRow("pg_attribute", "attname"))
	mock.ExpectQuery(`SELECT c.relname, a.attname FROM sys_catalog.pg_attribute`).WithArgs("sys_catalog").
		WillReturnRows(sqlmock.NewRows([]string{"table", "column"}).AddRow("pg_class", "relname").AddRow("pg_attribute", "attname").
			AddRow("pg_attribute", "atttypid").AddRow("pg_type", "typtype").AddRow("pg_proc", "proisagg").
			AddRow("pg_inherits", "inhparent").AddRow("pg_inherits", "inhrelid"))
	mock.ExpectQuery(`SELECT p.proname,has_function_privilege.*"sys_catalog"."pg_proc".*row_security_active`).WithArgs("sys_catalog").
		WillReturnRows(sqlmock.NewRows([]string{"function", "ok"}).AddRow("format_type", true).AddRow("pg_get_expr", true).
			AddRow("row_security_active", true).AddRow("has_table_privilege", true))
	mock.ExpectQuery(`SELECT EXISTS.*"sys_catalog"."pg_namespace"`).WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(`SELECT name,setting FROM "sys_catalog"."pg_settings"`).WillReturnRows(sqlmock.NewRows([]string{"name", "value"}))
	profile, err := InspectPGFamily(t.Context(), db, "kingbase", "App")
	require.NoError(t, err)
	require.Equal(t, "sys_catalog", profile.Catalog)
	require.True(t, profile.Fields["pg_proc.proisagg"])
	r := &PostgresReader{db: db, schema: "App", profile: profile}
	names, err := r.ListPGFamilyTables(t.Context(), []string{})
	require.NoError(t, err)
	require.Empty(t, names)
	mock.ExpectQuery(`SELECT c.relname FROM "sys_catalog"."pg_class".*c.relkind IN \('r','p'\).*x.deptype='e'.*c.relname::text=ANY.*ORDER BY c.relname`).
		WithArgs("App", `{"Mixed","Restricted"}`).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Mixed").AddRow("Restricted"))
	names, err = r.ListPGFamilyTables(t.Context(), []string{"Mixed", "Restricted"})
	require.NoError(t, err)
	require.Equal(t, []string{"Mixed", "Restricted"}, names)
	mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind.*"sys_catalog"."row_security_active"\(c.oid\)`).
		WithArgs("App", `{"Restricted"}`).WillReturnRows(pgSnapshotIdentityRows().AddRow(7, "Restricted", "r", false, nil, true, true))
	_, _, err = r.ReadPGFamilyTable(t.Context(), "Restricted", true, false)
	require.ErrorContains(t, err, "行级安全")
}

func TestPGFamilyTableReadFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		property string
		reason   string
	}{
		{"pg_class.relrowsecurity", "行级安全"},
		{"pg_inherits.inhparent", "继承"},
		{"pg_inherits.inhrelid", "继承"},
		{"has_table_privilege", "SELECT"},
	} {
		t.Run(tc.property, func(t *testing.T) {
			db, _ := partitionCatalogMock(t)
			r := &PostgresReader{db: db, schema: "App", profile: pgFamilyTestProfile()}
			delete(r.profile.Fields, tc.property)
			delete(r.profile.Functions, tc.property)
			_, _, err := r.ReadPGFamilyTable(t.Context(), "T", true, false)
			require.ErrorContains(t, err, tc.reason)
		})
	}
	for _, tc := range []struct {
		name                        string
		inherit, readable, security any
		reason                      string
	}{
		{"rls", false, true, true, "行级安全"},
		{"inherits", true, true, false, "继承"},
		{"privilege", false, false, false, "SELECT"},
		{"unknownPrivilege", false, nil, false, "NULL"},
		{"unknownRLS", false, true, nil, "NULL"},
		{"unknownInheritance", nil, true, false, "NULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &PostgresReader{db: db, schema: "App", profile: pgFamilyTestProfile()}
			r.profile.Fields["pg_class.relforcerowsecurity"] = true
			mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind.*c.relrowsecurity OR c.relforcerowsecurity`).
				WithArgs("App", `{"T"}`).WillReturnRows(pgSnapshotIdentityRows().AddRow(7, "T", "r", tc.inherit, nil, tc.readable, tc.security))
			_, _, err := r.ReadPGFamilyTable(t.Context(), "T", false, true)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}
