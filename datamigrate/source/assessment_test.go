package source

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestAssessmentSpecialValueFlagsReadOnlyAndScoped(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	pg := &PostgresReader{db: db, schema: "public"}
	info := &TableDDLInfo{TableName: `a"b`, Columns: []ColumnInfo{
		{Name: "total", DataType: "numeric"}, {Name: "issued", DataType: "date"},
		{Name: "ignored", DataType: "numeric", Generated: "always"},
		{Name: "domain", DataType: "numeric", TypeSchema: "custom"},
	}}
	mock.ExpectQuery(`^SELECT COALESCE\(MAX\(CASE WHEN CAST\("total" AS text\).+pg_catalog.isfinite\("issued"\).+ FROM "public"."a""b"$`).
		WillReturnRows(sqlmock.NewRows([]string{"n", "d"}).AddRow(1, 0))
	checks, err := SpecialValueChecks(context.Background(), pg, info)
	require.NoError(t, err)
	require.Len(t, checks, 2)
	require.True(t, checks[0].Found)
	require.False(t, checks[1].Found)
	require.Equal(t, "issued", checks[1].Column)

	mysql := &MySQLReader{db: db, dbName: "orders"}
	mock.ExpectQuery("^SELECT COALESCE.+YEAR" + regexp.QuoteMeta("(`issued`)=0") + ".+ FROM `orders`.`a\"b`$").
		WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow([]byte("1")))
	checks, err = SpecialValueChecks(context.Background(), mysql, info)
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.True(t, checks[0].Found)
	require.Equal(t, "issued", checks[0].Column)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAssessmentSQLServerViewsUsePickerScope(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	def := "CREATE VIEW [biz].[Sales] AS SELECT 1 AS [Amount]"
	for _, reader := range []Reader{r, r.SQLServerReader} {
		query := `FROM sys.views v.*v.name IN \(@p1\)`
		mock.ExpectQuery(query).WithArgs("Sales").WillReturnRows(sqlmock.NewRows([]string{"name", "definition"}).AddRow("Sales", def))
		v, err := AssessmentView(t.Context(), reader, "Sales")
		require.NoError(t, err)
		require.Empty(t, v.Unsupported)
		require.Equal(t, def, v.Definition)
		mock.ExpectQuery(query).WithArgs("Duplicate").WillReturnRows(sqlmock.NewRows([]string{"name", "definition"}).AddRow("Duplicate", "one").AddRow("Duplicate", "two"))
		v, err = AssessmentView(t.Context(), reader, "Duplicate")
		require.NoError(t, err)
		require.Contains(t, v.Unsupported, "schema 身份不唯一")
		mock.ExpectQuery(query).WithArgs("Secret").WillReturnRows(sqlmock.NewRows([]string{"name", "definition"}).AddRow("Secret", nil))
		v, err = AssessmentView(t.Context(), reader, "Secret")
		require.NoError(t, err)
		require.Contains(t, v.Unsupported, "不可读取或已加密")
	}
	dm := &SQLServerDamengReader{SQLServerReader: r.SQLServerReader}
	for _, reader := range []Reader{dm, &SQLServerOracleReader{SQLServerDamengReader: dm}} {
		mock.ExpectQuery("FROM sys.views v JOIN sys.schemas s").WithArgs("dbo", "Sales").WillReturnRows(sqlmock.NewRows([]string{"definition"}).AddRow("select 1"))
		v, err := AssessmentView(t.Context(), reader, "Sales")
		require.NoError(t, err)
		require.Equal(t, "select 1", v.Definition)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
