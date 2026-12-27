package source

import (
	"context"
	"database/sql"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestSQLServerSchemaBindsOnlyThisReader(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	base := &SQLServerReader{db: db, dbName: "Warehouse"}
	other := &MySQLReader{db: db, dbName: "Warehouse"}
	require.Same(t, other, WithSQLServerSchema(other, "Sales"))
	require.Same(t, base, WithSQLServerSchema(base, ""))
	const schema = "Sale]s"
	r := WithSQLServerSchema(base, schema).(*SQLServerReader)
	require.Empty(t, base.MigrationSchema())
	require.Equal(t, "Warehouse", r.dbName)
	require.Equal(t, schema, r.MigrationSchema())
	param := sql.Named("sourceSchema", schema)
	mock.ExpectQuery(regexp.QuoteMeta("AND t.schema_id=SCHEMA_ID(@sourceSchema)")).WithArgs(param).
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Order]s"))
	tables, err := r.ListTables(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"Order]s"}, tables)
	mock.ExpectQuery(regexp.QuoteMeta("c.TABLE_NAME = @p1 AND st.schema_id=SCHEMA_ID(@sourceSchema)")).WithArgs("Order]s", param).
		WillReturnRows(sqlmock.NewRows([]string{"name", "kind", "size", "precision", "scale", "null", "default", "identity"}).AddRow("ID", "int", 0, 10, 0, "NO", nil, false))
	info, err := r.GetTableDDLInfo(t.Context(), "Order]s")
	require.NoError(t, err)
	require.Len(t, info.Columns, 1)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM [Sale]]s].[Order]]s] ORDER BY (SELECT NULL)")).WillReturnRows(sqlmock.NewRows([]string{"ID"}).AddRow(9))
	_, _, rows, err := r.ReadPage(t.Context(), "Order]s", nil, 0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	mock.ExpectQuery(regexp.QuoteMeta("WHERE t.name=@p1 AND s.name=@p2")).WithArgs("Order]s", schema).
		WillReturnRows(sqlmock.NewRows([]string{"schema", "id"}).AddRow(schema, 5))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT_BIG(*) FROM [Sale]]s].[Order]]s]")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	count, err := r.CountRows(t.Context(), "Order]s")
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

func TestSQLServerSchemaDamengAndOracleKeepLegacyDefault(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	dm := &SQLServerDamengReader{&SQLServerReader{db: db, dbName: "Warehouse"}}
	ora := &SQLServerOracleReader{dm}
	require.Equal(t, "dbo", WithSQLServerSchema(dm, "").(*SQLServerDamengReader).MigrationSchema())
	require.Equal(t, "dbo", WithSQLServerSchema(ora, "").(*SQLServerOracleReader).SourceSchema())
	salesDM := WithSQLServerSchema(dm, "Sales").(*SQLServerDamengReader)
	salesOra := WithSQLServerSchema(ora, "Sales").(*SQLServerOracleReader)
	require.Equal(t, "Sales", salesOra.SourceSchema())
	param := sql.Named("sourceSchema", "Sales")
	for _, r := range []Reader{salesDM, salesOra} {
		mock.ExpectQuery("s.name = @sourceSchema").WithArgs(param).
			WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Orders"))
		got, err := r.ListTables(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{"Orders"}, got)
		mock.ExpectQuery("kcu.TABLE_SCHEMA = @sourceSchema AND kcu.TABLE_NAME = @p1").WithArgs("Orders", param).
			WillReturnRows(sqlmock.NewRows([]string{"col"}).AddRow("ID"))
		pk, err := r.GetPrimaryKey(t.Context(), "Orders")
		require.NoError(t, err)
		require.Equal(t, []string{"ID"}, pk)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT_BIG(*) FROM [Sales].[Orders]")).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
		count, err := r.CountRows(t.Context(), "Orders")
		require.NoError(t, err)
		require.EqualValues(t, 2, count)
	}
}

func TestSQLServerSchemaMySQLAndMongoRebindObjectIDs(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := WrapSQLServerForMySQL(&SQLServerReader{db: db, dbName: "Warehouse"})
	for i, schema := range []string{"dbo", "Sales"} {
		reader = WithSQLServerSchema(reader, schema).(*SQLServerMySQLReader)
		require.Nil(t, reader.scope)
		param := sql.Named("sourceSchema", schema)
		filter := regexp.QuoteMeta("t.name IN (@p1) AND t.schema_id=SCHEMA_ID(@sourceSchema)")
		mock.ExpectQuery(filter).WithArgs("Orders", param).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Orders"))
		names, err := reader.ListTablesByName(t.Context(), []string{"Orders"})
		require.NoError(t, err)
		mock.ExpectQuery(filter).WithArgs("Orders", param).WillReturnRows(sqlmock.NewRows([]string{"name", "schema", "id", "partitioned"}).AddRow("Orders", schema, i+8, false))
		require.NoError(t, reader.PrepareSQLServerMySQLScope(t.Context(), names))
		require.EqualValues(t, i+8, reader.scope.tables["Orders"].id)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM [" + schema + "].[Orders]")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(i + 1))
		var scanned [][]any
		err = reader.StreamSQLServerMySQLRows(t.Context(), "Orders", 1, func(_, _ []string, rows [][]any) error { scanned = append(scanned, rows...); return nil })
		require.NoError(t, err)
		require.Equal(t, [][]any{{int64(i + 1)}}, scanned)
		mock.ExpectQuery(regexp.QuoteMeta("v.schema_id=SCHEMA_ID(@sourceSchema) AND v.name IN (@p1)")).WithArgs("V", param).
			WillReturnRows(sqlmock.NewRows([]string{"view", "definition", "external"}).AddRow("V", "SELECT * FROM ["+schema+"].[Orders]", false))
		views, err := reader.SQLServerMySQLViews(t.Context(), []string{"V"})
		require.NoError(t, err)
		require.Len(t, views, 1)
		require.Contains(t, views[0].Definition, "["+schema+"]")
	}
}

func TestSQLServerSchemaDependenciesAndAssessment(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := WithSQLServerSchema(&SQLServerReader{db: db}, "Sales").(*SQLServerReader)
	mock.ExpectQuery(regexp.QuoteMeta("tp.schema_id=SCHEMA_ID(@sourceSchema)")).WithArgs(sql.Named("sourceSchema", "Sales")).
		WillReturnRows(sqlmock.NewRows([]string{"fk", "t", "col", "ref", "refcol", "schema", "del", "upd"}).
			AddRow("fk1", "Orders", "ID", "Users", "ID", "Sales", "NO_ACTION", "NO_ACTION").
			AddRow("fk2", "Orders", "ID", "Users", "ID", "dbo", "NO_ACTION", "NO_ACTION"))
	fks, err := r.GetForeignKeys(t.Context())
	require.NoError(t, err)
	require.Len(t, fks, 2)
	require.Empty(t, fks[0].Unsupported)
	require.Contains(t, fks[1].Unsupported, "dbo.Users")
	_, err = r.GetViewRelationColumns(t.Context(), "dbo", "Orders")
	require.ErrorContains(t, err, "跨 Schema")
	mock.ExpectQuery("o.name=@p1 AND s.name=@p2").WithArgs("Orders", "Sales").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "object", "id"}))
	_, err = r.GetViewRelationColumns(t.Context(), "", "Orders")
	require.ErrorContains(t, err, "Sales.Orders")
	mock.ExpectQuery("FROM sys.sql_expression_dependencies.*"+regexp.QuoteMeta("v.schema_id=SCHEMA_ID(@sourceSchema) AND v.name IN (@p1)")).WithArgs("V", sql.Named("sourceSchema", "Sales")).
		WillReturnRows(sqlmock.NewRows([]string{"view", "definition", "external"}).AddRow("V", "SELECT * FROM Sales.Orders", false))
	view, err := AssessmentView(t.Context(), r, "V")
	require.NoError(t, err)
	require.Equal(t, "SELECT * FROM Sales.Orders", view.Definition)
}

func TestSQLServerSchemaPartitionAndValidation(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := WithSQLServerSchema(&SQLServerReader{db: db}, "Sales").(*SQLServerReader)
	mock.ExpectQuery("t.name=@p1 AND s.name=@p2").WithArgs("Orders", "Sales").WillReturnRows(sqlmock.NewRows([]string{"schema", "id"}).AddRow("Sales", 99))
	mock.ExpectQuery("SELECT pf.name,pf.boundary_value_on_right").WithArgs(99).
		WillReturnRows(sqlmock.NewRows([]string{"fn", "right", "fanout", "column", "type", "collation"}).AddRow("pf", true, 2, "ID", "int", nil))
	mock.ExpectQuery("SELECT rv.boundary_id").WithArgs("pf").WillReturnRows(sqlmock.NewRows([]string{"id", "typ", "value"}).AddRow(1, "int", "50"))
	spec, err := r.PartitionMetadata(t.Context(), "Orders")
	require.NoError(t, err)
	require.Len(t, spec.Partitions, 2)
	require.Equal(t, "Sales", spec.Partitions[0].Schema)
	mock.ExpectQuery(regexp.QuoteMeta("COUNT_BIG(*) FROM [Sales].[Orders] GROUP BY $PARTITION.[pf]([ID])")).
		WillReturnRows(sqlmock.NewRows([]string{"part", "n"}).AddRow(1, 9))
	counts, err := r.CountPartitionRows(t.Context(), "Orders", spec)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"1": 9, "2": 0}, counts)
	mock.ExpectQuery("s.name=@p1 AND o.name=@p2").WithArgs("Sales", "Orders").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "prec", "scale", "time", "size"}).AddRow("ID", "int", 10, 0, 0, 4))
	mock.ExpectQuery("s.name=@p1 AND o.name=@p2 AND i.is_primary_key=1").WithArgs("Sales", "Orders").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("ID"))
	cols, err := r.DescribeValidationTable(t.Context(), "Orders")
	require.NoError(t, err)
	require.Len(t, cols.Columns, 1)
}

func TestSQLServerSchemaViewDependencyOutsideScope(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	base := WithSQLServerSchema(&SQLServerReader{db: db}, "Sales").(*SQLServerReader)
	dm := &SQLServerDamengReader{base}
	oracle := &SQLServerOracleReader{dm}
	const raw = "CREATE VIEW [Sales].[V] AS SELECT * FROM Orders"
	param := sql.Named("sourceSchema", "Sales")
	for _, r := range []Reader{base, dm, oracle, WrapSQLServerForMySQL(base)} {
		mock.ExpectQuery("FROM sys.sql_expression_dependencies.*o.schema_id<>v.schema_id.*"+regexp.QuoteMeta("v.schema_id=SCHEMA_ID(@sourceSchema) AND v.name IN (@p1)")).WithArgs("V", param).
			WillReturnRows(sqlmock.NewRows([]string{"view", "definition", "external"}).AddRow("V", raw, true))
		view, err := AssessmentView(t.Context(), r, "V")
		require.NoError(t, err)
		require.Contains(t, view.Unsupported, "跨 Schema")
		require.Equal(t, raw, view.Definition)
	}
	mock.ExpectQuery("FROM sys.sql_expression_dependencies.*"+regexp.QuoteMeta("v.schema_id=SCHEMA_ID(@sourceSchema) AND v.name IN (@p1)")).WithArgs("V", param).
		WillReturnRows(sqlmock.NewRows([]string{"view", "definition", "external"}).AddRow("V", raw, true))
	mock.ExpectQuery(regexp.QuoteMeta("v.schema_id=SCHEMA_ID(@sourceSchema) AND v.is_ms_shipped=0 AND v.name IN (@p1)")).WithArgs("V", param).
		WillReturnRows(sqlmock.NewRows([]string{"view", "column", "type", "length", "precision", "scale", "nullable"}).AddRow("V", "ID", "int", 4, 10, 0, false))
	views, err := oracle.SQLServerViewsByName(t.Context(), "oracle", []string{"V"})
	require.NoError(t, err)
	require.Len(t, views, 1)
	require.Len(t, views[0].Columns, 1)
	require.Contains(t, views[0].Unsupported, "跨 Schema")
}

func TestSQLServerSchemaPickersAndTableSelection(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	base := WithSQLServerSchema(&SQLServerReader{db: db}, "Sales").(*SQLServerReader)
	dm := &SQLServerDamengReader{base}
	oracle := &SQLServerOracleReader{dm}
	param := sql.Named("sourceSchema", "Sales")
	type listing interface {
		ListViewNames(context.Context) ([]string, error)
		ListTablesByName(context.Context, []string) ([]string, error)
	}
	for _, r := range []listing{base, dm, oracle, WrapSQLServerForMySQL(base)} {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT DISTINCT name FROM sys.views WHERE is_ms_shipped=0 AND schema_id=SCHEMA_ID(@sourceSchema) ORDER BY name")).WithArgs(param).
			WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("V"))
		views, err := r.ListViewNames(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{"V"}, views)
		mock.ExpectQuery(regexp.QuoteMeta("t.name IN (@p1) AND t.schema_id=SCHEMA_ID(@sourceSchema)")).WithArgs("Orders", param).
			WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Orders"))
		tables, err := r.ListTablesByName(t.Context(), []string{"Orders"})
		require.NoError(t, err)
		require.Equal(t, []string{"Orders"}, tables)
	}
	require.Empty(t, WithSQLServerSchema(base, "").(*SQLServerReader).MigrationSchema())
	require.Equal(t, "dbo", WithSQLServerSchema(dm, "").(*SQLServerDamengReader).MigrationSchema())
}
