package source

import (
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

const mysqlFKTestSchema = "Source.Mixed"

const mysqlFKTestRulesSQL = "SELECT CONSTRAINT_NAME, TABLE_NAME, REFERENCED_TABLE_NAME, DELETE_RULE, UPDATE_RULE " +
	"FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ?"

const mysqlFKTestColumnsSQL = "SELECT TABLE_NAME, CONSTRAINT_NAME, COLUMN_NAME, REFERENCED_TABLE_SCHEMA, " +
	"REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE " +
	"WHERE TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME IS NOT NULL ORDER BY TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION"

func mockMySQLFKReader(t *testing.T, target string) (Reader, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := partitionCatalogMock(t)
	reader := &MySQLReader{db: db, dbName: mysqlFKTestSchema, oracleTarget: target == "oracle", xuguTarget: target == "xugu"}
	if target == "sqlserver" {
		return &MySQLSQLServerReader{reader}, mock
	}
	return reader, mock
}

func mysqlFKTestRuleRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"CONSTRAINT_NAME", "TABLE_NAME", "REFERENCED_TABLE_NAME", "DELETE_RULE", "UPDATE_RULE"})
}

func mysqlFKTestColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "CONSTRAINT_NAME", "COLUMN_NAME", "REFERENCED_TABLE_SCHEMA", "REFERENCED_TABLE_NAME", "REFERENCED_COLUMN_NAME"})
}

func expectMySQLFKTestRules(mock sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery("^" + regexp.QuoteMeta(mysqlFKTestRulesSQL) + "$").WithArgs(mysqlFKTestSchema)
}

func expectMySQLFKTestColumns(mock sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery("^" + regexp.QuoteMeta(mysqlFKTestColumnsSQL) + "$").WithArgs(mysqlFKTestSchema)
}

func TestMySQLForeignKeysRawMetadata(t *testing.T) {
	for _, target := range []string{"xugu", "oracle", "sqlserver"} {
		t.Run(target, func(t *testing.T) {
			t.Run("empty catalog skips column query", func(t *testing.T) {
				reader, mock := mockMySQLFKReader(t, target)
				expectMySQLFKTestRules(mock).WillReturnRows(mysqlFKTestRuleRows()).RowsWillBeClosed()
				foreignKeys, err := reader.GetForeignKeys(t.Context())
				require.NoError(t, err)
				require.Empty(t, foreignKeys)
			})

			t.Run("rules and columns are merged by source names", func(t *testing.T) {
				reader, mock := mockMySQLFKReader(t, target)
				rules := mysqlFKTestRuleRows().
					AddRow("Part", "Child.FK", "ForeignParent", "NO ACTION", "SET NULL").
					AddRow("FK.Part", "Child", "ParentFromRule", "CASCADE", "RESTRICT")
				expectMySQLFKTestRules(mock).WillReturnRows(rules).RowsWillBeClosed()
				columns := mysqlFKTestColumnRows().
					AddRow("Child", "FK.Part", "ZChild", mysqlFKTestSchema, "Parent", "ZRef").
					AddRow("Child", "FK.Part", "AChild", mysqlFKTestSchema, "Parent", "ARef").
					AddRow("Child.FK", "Part", "OwnerID", "Other.Source", "ForeignParent", "ID").
					AddRow("Orphan", "FK_WithoutRule", "ParentID", mysqlFKTestSchema, "Parent", "ID")
				expectMySQLFKTestColumns(mock).WillReturnRows(columns).RowsWillBeClosed()

				foreignKeys, err := reader.GetForeignKeys(t.Context())
				require.NoError(t, err)
				require.Equal(t, []FKInfo{
					{
						TableName: "Child", ConstraintName: "FK.Part", Columns: []string{"ZChild", "AChild"},
						RefSchema: mysqlFKTestSchema, RefTable: "Parent", RefColumns: []string{"ZRef", "ARef"},
						OnDelete: "CASCADE", OnUpdate: "RESTRICT",
					},
					{
						TableName: "Child.FK", ConstraintName: "Part", Columns: []string{"OwnerID"},
						RefSchema: "Other.Source", RefTable: "ForeignParent", RefColumns: []string{"ID"},
						OnDelete: "NO ACTION", OnUpdate: "SET NULL", Unsupported: "暂不支持跨 MySQL database 外键",
					},
				}, foreignKeys)
			})
		})
	}
}

func TestMySQLForeignKeysLegacyColumnFallback(t *testing.T) {
	t.Run("missing rules still reads columns", func(t *testing.T) {
		reader, mock := mockMySQLFKReader(t, "")
		expectMySQLFKTestRules(mock).WillReturnRows(mysqlFKTestRuleRows()).RowsWillBeClosed()
		columns := mysqlFKTestColumnRows().AddRow("Child", "FK.Parent", "ParentID", "Other.Source", "Parent", "ID")
		expectMySQLFKTestColumns(mock).WillReturnRows(columns).RowsWillBeClosed()

		foreignKeys, err := reader.GetForeignKeys(t.Context())
		require.NoError(t, err)
		require.Equal(t, []FKInfo{{
			TableName: "Child", ConstraintName: "FK.Parent", Columns: []string{"ParentID"},
			RefTable: "Parent", RefColumns: []string{"ID"},
		}}, foreignKeys)
	})

	t.Run("rule matches prefer its referenced table", func(t *testing.T) {
		reader, mock := mockMySQLFKReader(t, "")
		rules := mysqlFKTestRuleRows().AddRow("FK.Parent", "Child", "ParentFromRule", "CASCADE", "RESTRICT")
		expectMySQLFKTestRules(mock).WillReturnRows(rules).RowsWillBeClosed()
		columns := mysqlFKTestColumnRows().AddRow("Child", "FK.Parent", "ParentID", nil, "ParentFromColumn", "ID")
		expectMySQLFKTestColumns(mock).WillReturnRows(columns).RowsWillBeClosed()

		foreignKeys, err := reader.GetForeignKeys(t.Context())
		require.NoError(t, err)
		require.Equal(t, []FKInfo{{
			TableName: "Child", ConstraintName: "FK.Parent", Columns: []string{"ParentID"},
			RefTable: "ParentFromRule", RefColumns: []string{"ID"}, OnDelete: "CASCADE", OnUpdate: "RESTRICT",
		}}, foreignKeys)
	})
}

func TestMySQLForeignKeysReadErrors(t *testing.T) {
	catalogErr := errors.New("metadata read failed")
	t.Run("rule iteration failure does not mean no foreign keys", func(t *testing.T) {
		reader, mock := mockMySQLFKReader(t, "xugu")
		rules := mysqlFKTestRuleRows().AddRow("FK", "Child", "Parent", "CASCADE", "RESTRICT").RowError(0, catalogErr)
		expectMySQLFKTestRules(mock).WillReturnRows(rules).RowsWillBeClosed()
		foreignKeys, err := reader.GetForeignKeys(t.Context())
		require.ErrorIs(t, err, catalogErr)
		require.Empty(t, foreignKeys)
	})

	t.Run("column query failure reaches the caller", func(t *testing.T) {
		reader, mock := mockMySQLFKReader(t, "xugu")
		rules := mysqlFKTestRuleRows().AddRow("FK", "Child", "Parent", "CASCADE", "RESTRICT")
		expectMySQLFKTestRules(mock).WillReturnRows(rules).RowsWillBeClosed()
		expectMySQLFKTestColumns(mock).WillReturnError(catalogErr)
		foreignKeys, err := reader.GetForeignKeys(t.Context())
		require.ErrorIs(t, err, catalogErr)
		require.Empty(t, foreignKeys)
	})
}
