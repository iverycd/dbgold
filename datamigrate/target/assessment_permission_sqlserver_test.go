package target

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestSQLServerAssessmentCreate(t *testing.T) {
	db, m := spatialMock(t)
	p := NewAssessmentPermissions(&SQLServerWriter{db: db}, "App")
	for _, tc := range []struct {
		create, alter any
		want          string
	}{
		{1, 1, "passed"}, {0, 1, "blocked"}, {1, 0, "blocked"}, {nil, 1, "unchecked"}, {1, nil, "unchecked"},
		{nil, 0, "blocked"}, {0, nil, "blocked"}, {nil, nil, "unchecked"},
	} {
		m.ExpectQuery("SELECT HAS_PERMS_BY_NAME.*CREATE TABLE.*HAS_PERMS_BY_NAME.*ALTER").WithArgs("App").
			WillReturnRows(sqlmock.NewRows([]string{"create", "alter"}).AddRow(tc.create, tc.alter))
		require.Equal(t, tc.want, p.CanCreate(t.Context()).Status)
	}
}

func TestSQLServerAssessmentWrite(t *testing.T) {
	db, m := spatialMock(t)
	const schema, table = "App]", "Order.s"
	p := NewAssessmentPermissions(&SQLServerWriter{db: db}, schema)
	existing := func() *sqlmock.ExpectedQuery {
		return m.ExpectQuery("SELECT HAS_PERMS_BY_NAME.*QUOTENAME.*OBJECT.*INSERT.*ALTER.*FROM sys.tables.*WHERE s.name=@p1 AND t.name=@p2").WithArgs(schema, table)
	}
	fields := []string{"insert", "alter", "owner"}
	for _, tc := range []struct {
		insert, alter, owner any
		identity             bool
		want                 string
	}{
		{1, nil, nil, false, "passed"}, {0, 1, 0, false, "blocked"}, {nil, 1, 0, false, "unchecked"},
		{1, 0, 1, true, "passed"}, {1, 1, 0, true, "passed"}, {1, 0, 0, true, "blocked"},
		{1, nil, 0, true, "unchecked"}, {1, 0, nil, true, "unchecked"}, {0, 1, 1, true, "blocked"},
	} {
		existing().WillReturnRows(sqlmock.NewRows(append(fields, "identity")).AddRow(tc.insert, tc.alter, tc.owner, nil))
		require.Equal(t, tc.want, p.CanWrite(t.Context(), AssessmentWrite{Table: table, Identity: tc.identity}).Status)
	}
	for _, tc := range []struct{ column, want string }{{"Id", "blocked"}, {"Note", "passed"}} {
		existing().WillReturnRows(sqlmock.NewRows(append(fields, "identity")).AddRow(1, 0, 0, "Id"))
		require.Equal(t, tc.want, p.CanWrite(t.Context(), AssessmentWrite{Table: table, Columns: []string{tc.column}}).Status)
	}
	existing().WillReturnRows(sqlmock.NewRows(fields))
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), AssessmentWrite{Table: table}).Status)
	existing().WillReturnError(errors.New("secret connection error"))
	r := p.CanWrite(t.Context(), AssessmentWrite{Table: table})
	require.Equal(t, "unchecked", r.Status)
	require.NotContains(t, r.Reason, "secret")
	// Do not reuse permissions of a replaced object. Read the schema once.
	m.ExpectQuery("SELECT HAS_PERMS_BY_NAME.*SCHEMA.*INSERT.*ALTER.*FROM sys.schemas").WithArgs(schema).
		WillReturnRows(sqlmock.NewRows(fields).AddRow(1, nil, 0))
	require.Equal(t, "passed", p.CanWrite(t.Context(), AssessmentWrite{Table: table, NewTable: true}).Status)
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), AssessmentWrite{Table: "Other", NewTable: true, Identity: true}).Status)
}
