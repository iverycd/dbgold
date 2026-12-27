package target

import (
	"errors"
	"os"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func permissionNamesRows(names ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"NAME"})
	for _, n := range names {
		rows.AddRow(n)
	}
	return rows
}

func TestOracleAssessmentPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, user, version string
		grants, scoped      []string
		create, write       string
	}{
		{"own", "SALES", "", []string{"CREATE TABLE"}, nil, "passed", "passed"},
		{"cross without any", "M", "19.1", []string{"CREATE TABLE"}, nil, "blocked", "unchecked"},
		{"create alone never proves insert", "M", "19.1", []string{"CREATE ANY TABLE"}, nil, "passed", "unchecked"},
		{"cross", "M", "", []string{"CREATE ANY TABLE", "INSERT ANY TABLE"}, nil, "passed", "passed"},
		{"scoped", "M", "23.0", nil, []string{"CREATE ANY TABLE", "INSERT ANY TABLE"}, "passed", "passed"},
		{"schema grants inaccessible", "M", "23.0", nil, nil, "unchecked", "unchecked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := spatialMock(t)
			mock.ExpectQuery("SELECT USER FROM DUAL").WillReturnRows(permissionNamesRows(tc.user))
			mock.ExpectQuery("SELECT PRIVILEGE FROM SESSION_PRIVS").WillReturnRows(permissionNamesRows(tc.grants...))
			if tc.version != "" {
				mock.ExpectQuery("SELECT VERSION FROM PRODUCT_COMPONENT_VERSION").WillReturnRows(permissionNamesRows(tc.version))
			}
			if tc.version == "23.0" {
				q := mock.ExpectQuery("SELECT PRIVILEGE FROM SESSION_SCHEMA_PRIVS").WithArgs("SALES")
				if tc.scoped == nil {
					q.WillReturnError(errors.New("private details"))
				} else {
					q.WillReturnRows(permissionNamesRows(tc.scoped...))
				}
			}
			p := newOraclePermissions(db, "SALES")
			got := p.CanCreate(t.Context())
			require.Equal(t, tc.create, got.Status)
			require.NotContains(t, got.Reason, "private details")
			require.Equal(t, tc.write, p.CanWrite(t.Context(), AssessmentWrite{Table: "T", NewTable: true}).Status)
		})
	}
}

func TestOracleAssessmentExistingInsert(t *testing.T) {
	db, mock := spatialMock(t)
	mock.ExpectQuery("SELECT USER FROM DUAL").WillReturnRows(permissionNamesRows("M"))
	mock.ExpectQuery("SELECT PRIVILEGE FROM SESSION_PRIVS").WillReturnRows(permissionNamesRows())
	mock.ExpectQuery("SELECT VERSION FROM PRODUCT_COMPONENT_VERSION").WillReturnRows(permissionNamesRows("19.0"))
	p := newOraclePermissions(db, "B")
	for _, tc := range []struct {
		table       string
		tableGrants int
		rows        *sqlmock.Rows
		want        string
	}{
		{"T1", 1, nil, "passed"},
		{"T2", 0, permissionNamesRows("ID", "title"), "passed"},
		{"T3", 0, permissionNamesRows("ID", "TITLE"), "blocked"},
		{"T4", 0, permissionNamesRows("ID", "title").RowError(1, errors.New("private")), "unchecked"},
	} {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM ALL_TAB_PRIVS WHERE TABLE_SCHEMA=:1 AND TABLE_NAME=:2"+insertGrantees)).
			WithArgs("B", tc.table).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(tc.tableGrants))
		if tc.rows != nil {
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COLUMN_NAME FROM ALL_COL_PRIVS WHERE TABLE_SCHEMA=:1 AND TABLE_NAME=:2"+insertGrantees)).
				WithArgs("B", tc.table).WillReturnRows(tc.rows).RowsWillBeClosed()
		}
		got := p.CanWrite(t.Context(), AssessmentWrite{Table: tc.table, Columns: []string{"ID", "title"}})
		require.Equal(t, tc.want, got.Status, tc.table)
		require.NotContains(t, got.Reason, "private")
	}
}

// Read-only fixture: an ordinary user with CREATE TABLE in its own schema,
// INSERT on PERMS.T1 via an enabled role, INSERT on PERMS.T2.ID via that
// role and PERMS.T2.NAME_ directly. Both tables also have a NOTE column.
func TestOracleAssessmentPermissionsReadOnly(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_ORACLE_DSN")
	if dsn == "" {
		t.Skip("requires isolated PERMS fixture with table and column grants")
	}
	w, err := NewOracle(dsn, "PERMS", ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	own := NewAssessmentPermissions(w, w.username)
	require.Equal(t, "passed", own.CanCreate(t.Context()).Status)
	require.Equal(t, "passed", own.CanWrite(t.Context(), AssessmentWrite{Table: "T_NEW", NewTable: true}).Status)
	cross := NewAssessmentPermissions(w, "PERMS")
	require.Equal(t, "blocked", cross.CanCreate(t.Context()).Status)
	for _, tc := range []struct {
		table   string
		columns []string
		want    string
	}{
		{"T1", []string{"ID", "NAME_", "NOTE"}, "passed"},
		{"T2", []string{"ID", "NAME_"}, "passed"},
		{"T2", []string{"ID", "NOTE"}, "blocked"},
	} {
		got := cross.CanWrite(t.Context(), AssessmentWrite{Table: tc.table, Columns: tc.columns})
		require.Equal(t, tc.want, got.Status, "%s: %s", tc.table, got.Reason)
	}
}
