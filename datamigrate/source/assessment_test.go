package source

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func mysqlAssessmentColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME", "DATA_TYPE", "CHARACTER_MAXIMUM_LENGTH",
		"NUMERIC_PRECISION", "NUMERIC_SCALE", "IS_NULLABLE", "COLUMN_DEFAULT", "EXTRA", "DATETIME_PRECISION", "COLUMN_TYPE"})
}

func TestMySQLAssessmentTableDDLInfosScopedBatch(t *testing.T) {
	r, mock := newIndexTestMySQLReader(t, "App")
	r.damengTarget = true
	rows := mysqlAssessmentColumnRows().
		AddRow("App", "Order's", "Total", "decimal", nil, 16, 3, "NO", "0.000", "", nil, "decimal(16,3) unsigned").
		AddRow("app", "Order's", "OtherSchema", "int", nil, 10, 0, "YES", nil, "", nil, "int").
		AddRow("App", "order's", "OtherTable", "int", nil, 10, 0, "YES", nil, "", nil, "int").
		AddRow("App", "Order's", "Created", "timestamp", nil, nil, nil, "YES", "CURRENT_TIMESTAMP(6)", "DEFAULT_GENERATED", 6, "timestamp(6)").
		AddRow("App", "Products", "Label", "varchar", 80, nil, nil, "YES", nil, "", nil, "varchar(80)")
	mock.ExpectQuery(`^SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, DATA_TYPE, .*COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = \? AND TABLE_NAME IN \(\?,\?,\?\) ORDER BY TABLE_NAME, ORDINAL_POSITION$`).
		WithArgs("App", "Order's", "Products", "Missing").WillReturnRows(rows).RowsWillBeClosed()

	got, err := r.AssessmentTableDDLInfos(t.Context(), []string{"Order's", "Products", "Missing", "Order's"})
	require.NoError(t, err)
	zero, now := "0.000", "CURRENT_TIMESTAMP(6)"
	require.Equal(t, map[string]*TableDDLInfo{
		"Order's": {TableName: "Order's", Columns: []ColumnInfo{
			{Name: "Total", DataType: "decimal", FormattedType: "decimal(16,3) unsigned", Precision: 16, Scale: 3, Default: &zero},
			{Name: "Created", DataType: "timestamp", FormattedType: "timestamp(6)", DateTimePrecision: 6, IsNullable: true, Default: &now, Extra: "DEFAULT_GENERATED"},
		}},
		"Products": {TableName: "Products", Columns: []ColumnInfo{
			{Name: "Label", DataType: "varchar", FormattedType: "varchar(80)", Length: 80, IsNullable: true},
		}},
	}, got)
}

func TestMySQLAssessmentTableDDLInfosSpatial(t *testing.T) {
	r, mock := newIndexTestMySQLReader(t, "App")
	mock.ExpectQuery("SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME").WithArgs("App", "Geo", "Plain").
		WillReturnRows(mysqlAssessmentColumnRows().
			AddRow("App", "Geo", "Point", "point", nil, nil, nil, "NO", nil, "", nil, "point").
			AddRow("App", "Geo", "Any", "geometry", nil, nil, nil, "YES", nil, "", nil, "geometry").
			AddRow("App", "Plain", "ID", "int", nil, 10, 0, "NO", nil, "auto_increment", nil, "int")).RowsWillBeClosed()
	mock.ExpectQuery(regexp.QuoteMeta(mysqlSpatialSRIDQuery)).WithArgs("App", "Geo").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "SRS_ID"}).AddRow("Point", 4326).AddRow("Any", nil)).RowsWillBeClosed()
	got, err := r.AssessmentTableDDLInfos(t.Context(), []string{"Geo", "Plain"})
	require.NoError(t, err)
	require.EqualValues(t, 4326, *got["Geo"].Columns[0].SpatialSRID)
	require.Nil(t, got["Geo"].Columns[1].SpatialSRID)
}

func TestMySQLAssessmentTableDDLInfosNoPartialResults(t *testing.T) {
	r, mock := newIndexTestMySQLReader(t, "App")
	got, err := r.AssessmentTableDDLInfos(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, got)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.AssessmentTableDDLInfos(ctx, []string{"Orders"})
	require.ErrorIs(t, err, context.Canceled)

	failure := errors.New("catalog interrupted")
	mock.ExpectQuery("SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME").WithArgs("App", "Orders", "Products").
		WillReturnRows(mysqlAssessmentColumnRows().
			AddRow("App", "Orders", "ID", "int", nil, 10, 0, "NO", nil, "", nil, "int").
			AddRow("App", "Products", "ID", "int", nil, 10, 0, "NO", nil, "", nil, "int").
			RowError(1, failure)).RowsWillBeClosed()
	got, err = r.AssessmentTableDDLInfos(t.Context(), []string{"Orders", "Products"})
	require.ErrorIs(t, err, failure)
	require.Nil(t, got)
}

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
	require.Equal(t, "values.nonfinite_number", checks[0].RuleID)
	require.Equal(t, "values.infinite_date", checks[1].RuleID)

	mysql := &MySQLReader{db: db, dbName: "orders"}
	mock.ExpectQuery("^SELECT COALESCE.+YEAR" + regexp.QuoteMeta("(`issued`)=0") + ".+ FROM `orders`.`a\"b`$").
		WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow([]byte("1")))
	checks, err = SpecialValueChecks(context.Background(), mysql, info)
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.Equal(t, "values.zero_date", checks[0].RuleID)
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

func TestAssessmentPartitionIndexesIncludePrimaryAndValidateLocalKeys(t *testing.T) {
	r, mock := newIndexTestMySQLReader(t, "App")
	r.damengTarget = true
	mock.ExpectQuery(`SELECT TABLE_NAME, INDEX_NAME, COLUMN_NAME, NON_UNIQUE, SUB_PART, INDEX_TYPE, COLLATION, SEQ_IN_INDEX FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = \? AND TABLE_NAME = \? ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`).
		WithArgs("App", "Root").
		WillReturnRows(sqlmock.NewRows([]string{"table", "name", "column", "non_unique", "prefix", "type", "direction", "ordinal"}).
			AddRow("root", "ignored", "wrong", 0, nil, "BTREE", "A", 1).
			AddRow("Root", "PRIMARY", "Id", 0, nil, "BTREE", "A", 1).
			AddRow("Root", "by_name", "Name", 0, 8, "BTREE", "D", 1).
			AddRow("Root", "broken", "Id", 0, nil, "BTREE", "A", 2).
			AddRow("Root", "bad_direction", "Id", 0, nil, "BTREE", nil, 1))
	got, err := r.AssessmentPartitionIndexes(t.Context(), "Root")
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.True(t, got[0].IsPrimary)
	require.Equal(t, "local", got[0].Locality)
	require.Equal(t, []string{"Id"}, got[0].Columns)
	require.Equal(t, []int{8}, got[1].MySQLPrefixLengths)
	require.True(t, got[1].Descending[0])
	require.Contains(t, got[2].Unsupported, "列顺序")
	require.Contains(t, got[3].Unsupported, "排序方向")
}
