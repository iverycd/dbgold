package target

import (
	"errors"
	"os"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestDMAssessmentSchemaPermissions(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		owner                 any
		grants, roles, scoped []string
		create, write         string
	}{
		{"nondefault owned schema", 1, []string{"CREATE TABLE", "INSERT TABLE"}, nil, nil, "passed", "passed"},
		{"DBA grants", 0, []string{"CHECK ROLES"}, []string{"CREATE ANY TABLE", "INSERT ANY TABLE"}, nil, "passed", "passed"},
		{"role grants not visible", 0, []string{"CHECK ROLES"}, nil, nil, "unchecked", "unchecked"},
		{"unrelated owner", 0, []string{"CREATE TABLE", "INSERT TABLE"}, nil, nil, "blocked", "unchecked"},
		{"invisible owner", nil, []string{"CREATE TABLE", "INSERT TABLE"}, nil, nil, "unchecked", "unchecked"},
		{"schema grants", 0, nil, nil, []string{"CREATE ANY TABLE", "INSERT"}, "passed", "passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := spatialMock(t)
			mock.ExpectQuery("SELECT CASE WHEN PID").WithArgs("APP").WillReturnRows(sqlmock.NewRows([]string{"owned"}).AddRow(tc.owner))
			mock.ExpectQuery(regexp.QuoteMeta(dmUserPermissions)).WillReturnRows(permissionNamesRows(tc.grants...))
			if len(tc.grants) > 0 && tc.grants[0] == "CHECK ROLES" {
				q := mock.ExpectQuery(regexp.QuoteMeta(dmRolePermissions))
				if tc.roles == nil {
					q.WillReturnError(errors.New("private"))
				} else {
					q.WillReturnRows(permissionNamesRows(tc.roles...))
				}
			}
			if tc.create != "passed" || tc.scoped != nil {
				mock.ExpectQuery(regexp.QuoteMeta(dmSchemaPermissions)).WithArgs("APP", "APP").WillReturnRows(permissionNamesRows(tc.scoped...))
			}
			p := newDMPermissions(&DaMengWriter{}, db, "app")
			require.Equal(t, tc.create, p.CanCreate(t.Context()).Status)
			require.Equal(t, tc.write, p.CanWrite(t.Context(), AssessmentWrite{Table: "t", NewTable: true, Identity: true}).Status)
		})
	}
}

func TestDMAssessmentExistingInsert(t *testing.T) {
	for _, tc := range []struct {
		name          string
		w             Writer
		schema, table string
		tableGrant    bool
		columns       []string
		want          string
	}{
		{"table grant", &DaMengWriter{}, "APP", "ORDERS", true, nil, "passed"},
		{"cross uppercase", &DaMengWriter{}, "APP", "ORDERS", false, []string{"ID", "NAME_"}, "passed"},
		{"native quoted", &DaMengNativeWriter{}, "App", "Orders", false, []string{"Id", "Name_"}, "passed"},
		{"missing identity column", &DaMengWriter{}, "APP", "ORDERS", false, []string{"NAME_"}, "blocked"},
		{"missing mapped column", &DaMengNativeWriter{}, "App", "Orders", false, []string{"ID", "Name_"}, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := spatialMock(t)
			mock.ExpectQuery("SELECT CASE WHEN PID").WithArgs(tc.schema).WillReturnRows(permissionNamesRows("0"))
			mock.ExpectQuery(regexp.QuoteMeta(dmUserPermissions)).WillReturnRows(permissionNamesRows())
			mock.ExpectQuery(regexp.QuoteMeta(dmSchemaPermissions)).WithArgs(tc.schema, tc.schema).WillReturnRows(permissionNamesRows())
			table := mock.ExpectQuery("SELECT COUNT.*FROM ALL_TAB_PRIVS").WithArgs(tc.schema, tc.table)
			if tc.tableGrant {
				table.WillReturnRows(permissionNamesRows("1"))
			} else {
				table.WillReturnRows(permissionNamesRows("0"))
				mock.ExpectQuery("SELECT COLUMN_NAME FROM ALL_COL_PRIVS WHERE TABLE_SCHEMA").WithArgs(tc.schema, tc.table).WillReturnRows(permissionNamesRows(tc.columns...))
			}
			p := newDMPermissions(tc.w, db, "App")
			op := AssessmentWrite{Table: "Orders", Columns: []string{"Id", "Name_"}, Identity: true}
			require.Equal(t, tc.want, p.CanWrite(t.Context(), op).Status)
			require.Equal(t, []string{"Id", "Name_"}, op.Columns)
		})
	}
}

func TestDMAssessmentSchemaOffException(t *testing.T) {
	db, mock := spatialMock(t)
	mock.ExpectQuery("SELECT CASE WHEN PID").WithArgs("APP").WillReturnRows(permissionNamesRows("0"))
	mock.ExpectQuery(regexp.QuoteMeta(dmUserPermissions)).WillReturnRows(permissionNamesRows())
	mock.ExpectQuery(regexp.QuoteMeta(dmSchemaPermissions)).WithArgs("APP", "APP").WillReturnRows(permissionNamesRows("INSERT"))
	p := newDMPermissions(&DaMengWriter{}, db, "APP")
	mock.ExpectQuery("SELECT COUNT.*INSERT OFF").WithArgs("APP", "T1").WillReturnRows(permissionNamesRows("0"))
	require.Equal(t, "passed", p.CanWrite(t.Context(), AssessmentWrite{Table: "T1"}).Status)
	mock.ExpectQuery("SELECT COUNT.*INSERT OFF").WithArgs("APP", "T2").WillReturnRows(permissionNamesRows("1"))
	mock.ExpectQuery("SELECT COUNT.*FROM ALL_TAB_PRIVS").WithArgs("APP", "T2").WillReturnRows(permissionNamesRows("0"))
	mock.ExpectQuery("SELECT COLUMN_NAME FROM ALL_COL_PRIVS").WithArgs("APP", "T2").WillReturnRows(permissionNamesRows())
	require.Equal(t, "blocked", p.CanWrite(t.Context(), AssessmentWrite{Table: "T2", Columns: []string{"ID"}}).Status)
	mock.ExpectQuery("SELECT COUNT.*INSERT OFF").WithArgs("APP", "T3").WillReturnError(errors.New("private"))
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), AssessmentWrite{Table: "T3"}).Status)
}

// Read-only integration fixture in another user's PERMS schema. The
// assessment account has CREATE ANY TABLE and INSERT on schema PERMS,
// except for INSERT OFF on PERMS.T2. Both T1 and T2 have an ID column.
func TestDMAssessmentPermissionsReadOnly(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_DM_DSN")
	if dsn == "" {
		t.Skip("requires isolated PERMS fixture with schema INSERT and T2 exception")
	}
	w, err := NewDaMeng(dsn, "PERMS", ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	for _, writer := range []Writer{w, &DaMengNativeWriter{w}} {
		p := NewAssessmentPermissions(writer, "PERMS")
		require.Equal(t, "passed", p.CanCreate(t.Context()).Status)
		for _, tc := range []struct {
			table    string
			newTable bool
			want     string
		}{
			{"T1", false, "passed"}, {"T2", false, "blocked"}, {"T_NEW", true, "passed"},
		} {
			got := p.CanWrite(t.Context(), AssessmentWrite{Table: tc.table, Columns: []string{"ID"}, NewTable: tc.newTable, Identity: true})
			require.Equal(t, tc.want, got.Status, "%s: %s", tc.table, got.Reason)
		}
	}
}

// The non-owner has only INSERT(ID, NAME_) on PERMS.T1, where ID is an
// identity column. The third column, NOTE, has no grant.
func TestDMAssessmentIdentityColumnsReadOnly(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_DM_COLUMNS_DSN")
	if dsn == "" {
		t.Skip("requires isolated PERMS.T1 fixture with column grants")
	}
	w, err := NewDaMeng(dsn, "PERMS", ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	for _, writer := range []Writer{w, &DaMengNativeWriter{w}} {
		p := NewAssessmentPermissions(writer, "PERMS")
		op := AssessmentWrite{Table: "T1", Columns: []string{"ID", "NAME_"}, Identity: true}
		require.Equal(t, "passed", p.CanWrite(t.Context(), op).Status)
		op.Columns = append(op.Columns, "NOTE")
		require.Equal(t, "blocked", p.CanWrite(t.Context(), op).Status)
		op.NewTable = true
		require.Equal(t, "unchecked", p.CanWrite(t.Context(), op).Status)
	}
}

func TestDMAssessmentAdminReadOnly(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_DM_ADMIN_DSN")
	if dsn == "" {
		t.Skip("requires isolated SYSDBA fixture with default DBA role and existing PERMS schema")
	}
	w, err := NewDaMeng(dsn, "SYSDBA", ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	for _, schema := range []string{"SYSDBA", "PERMS"} {
		p := NewAssessmentPermissions(w, schema)
		require.Equal(t, "passed", p.CanCreate(t.Context()).Status)
		require.Equal(t, "passed", p.CanWrite(t.Context(), AssessmentWrite{Table: "T_NEW", NewTable: true}).Status)
	}
}

func TestAssessmentDetectsDMAdditionalSchema(t *testing.T) {
	db, m := spatialMock(t)
	m.ExpectQuery("SELECT COUNT.*FROM SYS.VSYSOBJSCHEMAS WHERE NAME=").WithArgs("SALES").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	ok, err := AssessmentSchemaExists(t.Context(), &DaMengWriter{db: db}, "Sales")
	require.NoError(t, err)
	require.True(t, ok)
}
