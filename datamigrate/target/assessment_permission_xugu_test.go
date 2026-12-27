package target

import (
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func xuguAssessmentFixture(t *testing.T, owner int64, dba bool) (AssessmentPermissions, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := spatialMock(t)
	mock.ExpectQuery(regexp.QuoteMeta(xuguPermissionScope)).WithArgs("MiX").
		WillReturnRows(sqlmock.NewRows([]string{"schemaID", "owner", "user", "dba"}).AddRow(101, owner, 42, dba))
	return NewAssessmentPermissions(&XuguWriter{db: db, schema: "MiX"}, "MiX"), mock
}

func xuguACLRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"kind", "object", "bits"})
}

func TestXuguAssessmentPermissions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		owner         int64
		acl           *sqlmock.Rows
		create, write string
	}{
		{"own schema", 42, xuguACLRows().AddRow(5, 0, 0x80), "passed", "passed"},
		{"foreign schema", 15, xuguACLRows().AddRow(5, 0, 0x80), "blocked", "unchecked"},
		{"create only", 15, xuguACLRows().AddRow(5, -101, 0x100), "passed", "unchecked"},
		{"database + schema", 15, xuguACLRows().AddRow(5, 0, 0x100).AddRow(5, -101, 4), "passed", "passed"},
		{"admin role", 15, xuguACLRows().AddRow(0, 0, 0x7fffff), "passed", "passed"},
		{"audit role", 15, xuguACLRows().AddRow(0, 0, 0x10000000), "blocked", "unchecked"},
		{"incomplete", 15, xuguACLRows().AddRow(5, -101, 0x104).AddRow(5, 0, 0).RowError(1, errors.New("private")), "unchecked", "unchecked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, mock := xuguAssessmentFixture(t, tc.owner, false)
			mock.ExpectQuery("FROM SYS_ACLS .*SYS_ROLE_MEMBERS .*OBJECT_TYPE=5").WithArgs(-101).WillReturnRows(tc.acl)
			create := p.CanCreate(t.Context())
			require.Equal(t, tc.create, create.Status)
			require.NotContains(t, create.Reason, "private")
			for _, table := range []string{"A", "B"} {
				require.Equal(t, tc.write, p.CanWrite(t.Context(), AssessmentWrite{Table: table, NewTable: true}).Status)
			}
		})
	}
}

func TestXuguAssessmentRestrictedCatalog(t *testing.T) {
	p, mock := xuguAssessmentFixture(t, 19, false)
	mock.ExpectQuery("FROM SYS_ACLS").WithArgs(-101).WillReturnError(errors.New("unavailable"))
	mock.ExpectQuery("FROM ALL_ACLS .*IS_ROLE_MEMBER").WithArgs(-101).
		WillReturnRows(xuguACLRows().AddRow(5, -101, 0x100))
	require.Equal(t, "passed", p.CanCreate(t.Context()).Status)
	mock.ExpectQuery("SELECT t.TABLE_ID, t.USER_ID, t.ACL_MASK").WithArgs("MiX", "A").
		WillReturnRows(sqlmock.NewRows([]string{"id", "owner", "mask"}).AddRow(11, 19, 2015))
	mock.ExpectQuery("FROM ALL_ACLS").WithArgs(11).WillReturnRows(xuguACLRows())
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), AssessmentWrite{Table: "A"}).Status)
}

func TestXuguAssessmentTableScope(t *testing.T) {
	p, mock := xuguAssessmentFixture(t, 19, false)
	mock.ExpectQuery("FROM SYS_ACLS").WithArgs(-101).WillReturnRows(xuguACLRows())
	for _, tc := range []struct {
		name                    string
		id, owner, mask, grants int
		want                    string
	}{
		{"owns", 201, 42, 2015, -1, "passed"},
		{"insert", 202, 19, 2015, 4, "passed"},
		{"update only", 203, 19, 2015, 2, "blocked"},
		{"disabled", 204, 42, 2011, -1, "unchecked"},
	} {
		mock.ExpectQuery("SELECT t.TABLE_ID, t.USER_ID, t.ACL_MASK .*t.TABLE_NAME=").WithArgs("MiX", tc.name).
			WillReturnRows(sqlmock.NewRows([]string{"id", "owner", "mask"}).AddRow(tc.id, tc.owner, tc.mask))
		if tc.grants >= 0 {
			mock.ExpectQuery("FROM SYS_ACLS .*OBJECT_TYPE=5 AND OBJECT_ID=").WithArgs(tc.id).
				WillReturnRows(xuguACLRows().AddRow(5, tc.id, tc.grants))
		}
		require.Equal(t, tc.want, p.CanWrite(t.Context(), AssessmentWrite{Table: tc.name}).Status, tc.name)
	}
}

func TestXuguAssessmentAdmin(t *testing.T) {
	p, _ := xuguAssessmentFixture(t, 19, true)
	require.Equal(t, "passed", p.CanCreate(t.Context()).Status)
	require.Equal(t, "passed", p.CanWrite(t.Context(), AssessmentWrite{NewTable: true}).Status)
}
