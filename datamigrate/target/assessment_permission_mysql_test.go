package target

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

const mysqlUsage = "GRANT USAGE ON *.* TO `loader`@`%`"

func mysqlAssessmentMock(t *testing.T, schema, version string, fold int) (*mysqlPermissions, sqlmock.Sqlmock) {
	db, m := spatialMock(t)
	m.ExpectQuery(regexp.QuoteMeta("SELECT VERSION(), @@lower_case_table_names")).
		WillReturnRows(sqlmock.NewRows([]string{"v", "fold"}).AddRow(version, fold))
	return NewAssessmentPermissions(&MySQLWriter{db: db}, schema).(*mysqlPermissions), m
}

func TestMySQLAssessmentEffectiveRoles(t *testing.T) {
	p, m := mysqlAssessmentMock(t, "App", "8.0.45", 1)
	m.ExpectQuery("SELECT @@partial_revokes").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(false))
	m.ExpectQuery("SELECT CURRENT_ROLE").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("active"))
	m.ExpectQuery("SELECT ROLE_NAME, ROLE_HOST FROM information_schema.ENABLED_ROLES").WillReturnRows(
		sqlmock.NewRows([]string{"name", "host"}).AddRow("r`x", "%").AddRow("staff", "localhost"))
	m.ExpectQuery(regexp.QuoteMeta("SHOW GRANTS FOR CURRENT_USER USING `r``x`@`%`, `staff`@`localhost`")).WillReturnRows(
		sqlmock.NewRows([]string{"grants"}).AddRow(mysqlUsage).
			AddRow("GRANT `staff`@`localhost` TO `loader`@`%`").
			AddRow("GRANT CREATE, CREATE TEMPORARY TABLES ON `app`.* TO `loader`@`%`").
			AddRow("GRANT INSERT ON `other`.* TO `loader`@`%`").
			AddRow("GRANT EXECUTE ON PROCEDURE `app`.`p` TO `loader`@`%`").
			AddRow("GRANT INSERT (`Id`, `a,b`, `quoted``name`), SELECT ON `app`.`orders` TO `loader`@`%`"))
	ctx := t.Context()
	require.Equal(t, "passed", p.CanCreate(ctx).Status)
	require.False(t, p.TableScopedCreate())
	for _, c := range []struct {
		table  string
		cols   []string
		status string
	}{
		{"Orders", []string{"ID", "a,b", "quoted`name"}, "passed"},
		{"ORDERS", []string{"id", "extra"}, "blocked"},
		{"Orders", nil, "unchecked"},
		{"Payments", []string{"id"}, "blocked"},
	} {
		require.Equal(t, c.status, p.CanWrite(ctx, AssessmentWrite{Table: c.table, Columns: c.cols}).Status)
	}
}

func TestMySQLAssessmentLegacyAndTableGrants(t *testing.T) {
	p, m := mysqlAssessmentMock(t, "sales_1", "5.7.44-log", 0)
	m.ExpectQuery("^SHOW GRANTS$").WillReturnRows(sqlmock.NewRows([]string{"grants"}).AddRow(mysqlUsage).
		AddRow("GRANT CREATE TEMPORARY TABLES ON `sales_1`.* TO `u`@`%`").
		AddRow("GRANT CREATE, INSERT ON `sales_1`.`Orders` TO `u`@`%`"))
	ctx := t.Context()
	require.Equal(t, "unchecked", p.CanCreate(ctx).Status)
	require.True(t, p.TableScopedCreate())
	require.Equal(t, "passed", p.CanCreateTable("Orders").Status)
	require.Equal(t, "blocked", p.CanCreateTable("orders").Status)
	require.Equal(t, "passed", p.CanWrite(ctx, AssessmentWrite{Table: "Orders", NewTable: true}).Status)
	require.Equal(t, "blocked", p.CanWrite(ctx, AssessmentWrite{Table: "orders"}).Status)
}

func TestMySQLAssessmentDatabaseScope(t *testing.T) {
	for _, tc := range []struct {
		label          string
		partial        bool
		grants         []string
		create, insert string
	}{
		{"global", false, []string{"GRANT ALL PRIVILEGES ON *.* TO u"}, "passed", "passed"},
		{"revoke", true, []string{"GRANT INSERT, CREATE ON *.* TO u", "REVOKE INSERT ON `x_y`.* FROM u"}, "passed", "blocked"},
		{"table overrides revoke", true, []string{"GRANT INSERT ON *.* TO u", "REVOKE INSERT ON `x_y`.* FROM u", "GRANT INSERT ON `x_y`.`a` TO u"}, "blocked", "passed"},
		{"literal", true, []string{"GRANT CREATE, INSERT ON `x%`.* TO u"}, "blocked", "blocked"},
		{"wildcard", false, []string{"GRANT CREATE, INSERT ON `x%`.* TO u"}, "passed", "passed"},
		{"escaped", false, []string{"GRANT CREATE, INSERT ON `x\\_y`.* TO u"}, "passed", "passed"},
		{"ambiguous", false, []string{"GRANT CREATE ON `x%`.* TO u", "GRANT INSERT ON `x_y`.* TO u"}, "unchecked", "unchecked"},
		{"malformed", false, []string{"GRANT INSERT (`id`,) ON `x_y`.`a` TO u"}, "unchecked", "unchecked"},
		{"no create", false, []string{"GRANT CREATE TEMPORARY TABLES, CREATE VIEW ON `x_y`.* TO u"}, "blocked", "blocked"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p, m := mysqlAssessmentMock(t, "x_y", "8.4.4", 0)
			m.ExpectQuery("SELECT @@partial_revokes").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(tc.partial))
			m.ExpectQuery("SELECT CURRENT_ROLE").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("NONE"))
			rows := sqlmock.NewRows([]string{"grants"}).AddRow(mysqlUsage)
			for _, g := range tc.grants {
				rows.AddRow(g)
			}
			m.ExpectQuery("^SHOW GRANTS$").WillReturnRows(rows)
			require.Equal(t, tc.create, p.CanCreate(t.Context()).Status)
			require.Equal(t, tc.insert, p.CanWrite(t.Context(), AssessmentWrite{Table: "a"}).Status)
		})
	}
}

func TestMySQLAssessmentIncompleteSnapshot(t *testing.T) {
	p, m := mysqlAssessmentMock(t, "app", "5.7.44", 0)
	m.ExpectQuery("^SHOW GRANTS$").WillReturnRows(sqlmock.NewRows([]string{"g"}).
		AddRow("GRANT CREATE, INSERT ON *.* TO sensitive_user").AddRow("").RowError(1, errors.New("sensitive_secret")))
	for _, r := range []PermissionResult{p.CanCreate(t.Context()), p.CanWrite(t.Context(), AssessmentWrite{Table: "a"})} {
		require.Equal(t, "unchecked", r.Status)
		require.NotContains(t, r.Reason, "sensitive")
		require.NotContains(t, r.Reason, "GRANT")
	}
	p, m = mysqlAssessmentMock(t, "app", "8.0.15", 0)
	m.ExpectQuery("SELECT CURRENT_ROLE").WillReturnError(errors.New("sensitive_role"))
	require.Equal(t, "unchecked", p.CanCreate(t.Context()).Status)
	p, _ = mysqlAssessmentMock(t, "app", "10.6-MariaDB", 0)
	require.Equal(t, "unchecked", p.CanCreate(t.Context()).Status)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, "unchecked", (&mysqlPermissions{}).CanCreate(ctx).Status)
}
