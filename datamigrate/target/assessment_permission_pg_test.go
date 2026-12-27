package target

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestPGAssessmentPermissions(t *testing.T) {
	const schema, table = `App"Sales`, `Orders"2026`
	for _, product := range pgSequenceProducts {
		t.Run(product, func(t *testing.T) {
			db, m := spatialMock(t)
			w := pgSequenceWriter(db, schema, product)
			catalog := "pg_catalog"
			if product == "kingbase" {
				catalog = "sys_catalog"
				w.(interface{ pgCatalog() *pgFamilyCatalog }).pgCatalog().profile.Catalog = catalog
			}
			p := NewAssessmentPermissions(w, schema)
			for _, tc := range []struct {
				create any
				want   string
			}{{true, "passed"}, {false, "blocked"}, {nil, "unchecked"}} {
				m.ExpectQuery("SELECT " + catalog + ".has_schema_privilege.*USAGE.*CREATE").WithArgs(schema).
					WillReturnRows(sqlmock.NewRows([]string{"usage", "create"}).AddRow(true, tc.create))
				if product == "gaussdb" && tc.create != true {
					m.ExpectQuery("SELECT pg_catalog.has_any_privilege").WithArgs(schema, "CREATE ANY TABLE").
						WillReturnRows(sqlmock.NewRows([]string{"any"}).AddRow(false))
				}
				require.Equal(t, tc.want, p.CanCreate(t.Context()).Status)
			}
			op := AssessmentWrite{Table: table, Columns: []string{"ID", `Pay"load`}}
			for _, tc := range []struct {
				table                    any
				written, allowed, denied int
				want                     string
			}{
				{true, 0, 0, 0, "passed"}, {nil, 0, 0, 0, "unchecked"},
				{false, 2, 2, 0, "passed"}, {false, 2, 1, 1, "blocked"},
				{false, 1, 1, 0, "unchecked"}, {false, 2, 1, 0, "unchecked"},
			} {
				m.ExpectQuery("SELECT .*has_table_privilege.*"+catalog+".pg_class.*n.nspname=.*c.relname=").WithArgs(schema, table).
					WillReturnRows(sqlmock.NewRows([]string{"usage", "insert", "rls"}).AddRow(true, tc.table, false))
				if product == "gaussdb" && tc.table != true {
					m.ExpectQuery("SELECT pg_catalog.has_any_privilege").WithArgs(schema, "INSERT ANY TABLE").
						WillReturnRows(sqlmock.NewRows([]string{"any"}).AddRow(false))
				}
				if tc.table == false {
					m.ExpectQuery("SELECT count.*has_column_privilege.*attname=ANY").WithArgs(schema, table, pq.Array(op.Columns)).
						WillReturnRows(sqlmock.NewRows([]string{"found", "allowed", "denied"}).AddRow(tc.written, tc.allowed, tc.denied))
				}
				require.Equal(t, tc.want, p.CanWrite(t.Context(), op).Status)
			}
		})
	}
}

func TestPGAssessmentNewTableDefaults(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		early, inherit, custom bool
		allow                  any
		want                   string
	}{
		{"owner changes after data", false, false, false, nil, "passed"},
		{"cannot prove rights after handoff", true, false, false, nil, "unchecked"},
		{"owner rights inherited", true, true, false, nil, "passed"},
		{"default insert revoked", false, true, true, false, "blocked"},
		{"insert via public or role", false, true, true, true, "passed"},
		{"ACL inaccessible", false, true, true, nil, "unchecked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m := spatialMock(t)
			p := NewAssessmentPermissions(pgSequenceWriter(db, "app", "postgres"), "app")
			m.ExpectQuery("SELECT .*pg_has_role.*pg_default_acl.*defaclnamespace=0").WithArgs("app").
				WillReturnRows(sqlmock.NewRows([]string{"usage", "super", "inherit", "custom"}).AddRow(true, false, tc.inherit, tc.custom))
			if tc.custom {
				m.ExpectQuery("SELECT EXISTS .*aclexplode.*INSERT.*pg_has_role").WithArgs("app").
					WillReturnRows(sqlmock.NewRows([]string{"allowed"}).AddRow(tc.allow))
			}
			for _, table := range []string{"replaced", "new"} {
				require.Equal(t, tc.want, p.CanWrite(t.Context(), AssessmentWrite{Table: table, NewTable: true, ChangeOwnerBeforeWrite: tc.early}).Status)
			}
		})
	}
}

func TestPGAssessmentScopeAndSecurity(t *testing.T) {
	db, m := spatialMock(t)
	p := NewAssessmentPermissions(pgSequenceWriter(db, "app", "postgres"), "app")
	op := AssessmentWrite{Table: "Orders"}
	table := func() *sqlmock.ExpectedQuery {
		return m.ExpectQuery("SELECT .*has_table_privilege.*row_security_active").WithArgs("app", op.Table)
	}
	fields := []string{"usage", "insert", "rls"}
	table().WillReturnRows(sqlmock.NewRows(fields).AddRow(true, true, true))
	r := p.CanWrite(t.Context(), op)
	require.Equal(t, "blocked", r.Status)
	require.Contains(t, r.Reason, "COPY")
	table().WillReturnRows(sqlmock.NewRows(fields))
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), op).Status)
	table().WillReturnError(errors.New("secret driver text"))
	r = p.CanWrite(t.Context(), op)
	require.Equal(t, "unchecked", r.Status)
	require.NotContains(t, r.Reason, "secret")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, "unchecked", p.CanWrite(ctx, op).Status)
}

func TestGaussAssessmentSystemGrants(t *testing.T) {
	db, m := spatialMock(t)
	p := NewAssessmentPermissions(pgSequenceWriter(db, "app", "gaussdb"), "app")
	m.ExpectQuery("SELECT .*has_schema_privilege").WithArgs("app").WillReturnRows(sqlmock.NewRows([]string{"usage", "create"}).AddRow(false, false))
	m.ExpectQuery("SELECT .*has_any_privilege").WithArgs("app", "CREATE ANY TABLE").WillReturnRows(sqlmock.NewRows([]string{"allowed"}).AddRow(true))
	require.Equal(t, "passed", p.CanCreate(t.Context()).Status)
	for _, grant := range []any{true, nil} {
		m.ExpectQuery("SELECT .*has_table_privilege.*pg_rlspolicy").WithArgs("app", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"usage", "insert", "rls"}).AddRow(false, false, false))
		m.ExpectQuery("SELECT .*has_any_privilege").WithArgs("app", "INSERT ANY TABLE").WillReturnRows(sqlmock.NewRows([]string{"allowed"}).AddRow(grant))
		want := "passed"
		if grant == nil {
			want = "unchecked"
		}
		require.Equal(t, want, p.CanWrite(t.Context(), AssessmentWrite{Table: "orders"}).Status)
	}
}

func TestPGAssessmentCatalogFallbacks(t *testing.T) {
	db, m := spatialMock(t)
	p := NewAssessmentPermissions(pgSequenceWriter(db, "App", "kingbase"), "App")
	m.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("App").WillReturnError(&pq.Error{Code: "3F000"})
	m.ExpectQuery("SELECT sys_catalog.has_schema_privilege").WithArgs("App").
		WillReturnRows(sqlmock.NewRows([]string{"usage", "create"}).AddRow(true, true))
	require.Equal(t, "passed", p.CanCreate(t.Context()).Status)
	op := AssessmentWrite{Table: "Sales"}
	m.ExpectQuery("SELECT .*sys_catalog.row_security_active").WithArgs("App", "Sales").WillReturnError(&pq.Error{Code: "42883"})
	for _, tc := range []struct {
		rls  bool
		want string
	}{{false, "passed"}, {true, "unchecked"}} {
		m.ExpectQuery("SELECT .*c.relrowsecurity.*sys_catalog.pg_class").WithArgs("App", "Sales").
			WillReturnRows(sqlmock.NewRows([]string{"usage", "insert", "rls"}).AddRow(true, true, tc.rls))
		require.Equal(t, tc.want, p.CanWrite(t.Context(), op).Status)
	}
}
