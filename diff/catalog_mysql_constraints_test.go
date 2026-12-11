package diff

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"dbgold/datamigrate/repair"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

const (
	mysqlTableSchemaFilter   = `TABLE_SCHEMA\s*=\s*\? AND BINARY TABLE_SCHEMA\s*=\s*BINARY \?`
	mysqlConstraintInventory = `FROM information_schema\.TABLE_CONSTRAINTS WHERE ` + mysqlTableSchemaFilter + ` .*ORDER BY BINARY TABLE_NAME,\s*BINARY CONSTRAINT_NAME`
	mysqlConstraintRules     = `FROM information_schema\.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA\s*=\s*\? AND BINARY CONSTRAINT_SCHEMA\s*=\s*BINARY \?`
	mysqlConstraintColumns   = `FROM information_schema\.KEY_COLUMN_USAGE WHERE ` + mysqlTableSchemaFilter + ` AND REFERENCED_TABLE_NAME IS NOT NULL ORDER BY BINARY TABLE_NAME,\s*BINARY CONSTRAINT_NAME,\s*ORDINAL_POSITION`
)

func mysqlConstraintFixture(t *testing.T) (*sql.DB, sqlmock.Sqlmock, *Catalog) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock, &Catalog{Namespace: "app-9.4.1-sp1", Tables: map[string]*Table{"Child": {Name: "Child"}}}
}

func mysqlConstraintInventoryRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "CONSTRAINT_NAME", "CONSTRAINT_TYPE"})
}

func mysqlConstraintRuleRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "CONSTRAINT_NAME", "UPDATE_RULE", "DELETE_RULE"})
}

func mysqlConstraintColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "CONSTRAINT_NAME", "COLUMN_NAME", "REFERENCED_TABLE_SCHEMA", "REFERENCED_TABLE_NAME", "REFERENCED_COLUMN_NAME", "ORDINAL_POSITION"})
}

func TestMySQLConstraintCatalogMergesExactNamesAndOrderedColumns(t *testing.T) {
	db, mock, c := mysqlConstraintFixture(t)
	mock.ExpectQuery(mysqlConstraintInventory).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintInventoryRows().
		AddRow("Child", "BrokenReference", "FOREIGN KEY").
		AddRow("Child", "Chk", "CHECK").
		AddRow("Child", "NoColumns", "FOREIGN KEY").
		AddRow("Child", "NoRule", "FOREIGN KEY").
		AddRow("Child", "ParentFK", "FOREIGN KEY").
		AddRow("child", "OutsideFK", "FOREIGN KEY")).RowsWillBeClosed()
	mock.ExpectQuery(mysqlConstraintRules).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintRuleRows().
		AddRow("Child", "BrokenReference", "RESTRICT", "CASCADE").
		AddRow("Child", "ParentFK", "RESTRICT", "CASCADE").
		AddRow("Child", "NoColumns", "RESTRICT", "CASCADE").
		AddRow("child", "NoRule", "RESTRICT", "CASCADE")).RowsWillBeClosed()
	mock.ExpectQuery(mysqlConstraintColumns).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintColumnRows().
		AddRow("Child", "BrokenReference", "Id", c.Namespace, "Parent", nil, 1).
		AddRow("Child", "NoRule", "A", c.Namespace, "Parent", "Id", 1).
		AddRow("Child", "ParentFK", "Z", "OtherSchema", "Parent", "Id", 1).
		AddRow("Child", "ParentFK", "A", "OtherSchema", "Parent", "Code", 2).
		AddRow("Child", "nocolumns", "A", c.Namespace, "Parent", "Id", 1)).RowsWillBeClosed()

	require.NoError(t, readMySQLForeignKeys(t.Context(), db, c))
	keys := c.Tables["Child"].Keys
	require.Len(t, keys, 5)
	require.Equal(t, "BrokenReference", keys[0].Name)
	require.NotEmpty(t, keys[0].Unsupported)
	require.Equal(t, "Chk", keys[1].Name)
	require.Equal(t, "check", keys[1].Kind)
	require.NotEmpty(t, keys[1].Unsupported)
	require.Equal(t, "NoColumns", keys[2].Name)
	require.NotEmpty(t, keys[2].Unsupported)
	require.Equal(t, "NoRule", keys[3].Name)
	require.NotEmpty(t, keys[3].Unsupported)
	require.Equal(t, Key{
		Name: "ParentFK", Kind: "foreign", RefNamespace: "OtherSchema", RefTable: "Parent",
		OnUpdate: "RESTRICT", OnDelete: "CASCADE",
		Columns: []string{"Z", "A"}, RefColumns: []string{"Id", "Code"},
	}, keys[4])
}

func TestMySQLConstraintCatalogDigestIgnoresRuleRowOrder(t *testing.T) {
	readDigest := func(ruleNames ...string) string {
		db, mock, c := mysqlConstraintFixture(t)
		mock.ExpectQuery(mysqlConstraintInventory).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintInventoryRows().
			AddRow("Child", "CheckId", "CHECK").
			AddRow("Child", "OwnerFK", "FOREIGN KEY").
			AddRow("Child", "ParentFK", "FOREIGN KEY"))
		deleteRules := map[string]string{"OwnerFK": "RESTRICT", "ParentFK": "CASCADE"}
		rules := mysqlConstraintRuleRows()
		for _, name := range ruleNames {
			rules.AddRow("Child", name, "RESTRICT", deleteRules[name])
		}
		mock.ExpectQuery(mysqlConstraintRules).WithArgs(c.Namespace, c.Namespace).WillReturnRows(rules)
		mock.ExpectQuery(mysqlConstraintColumns).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintColumnRows().
			AddRow("Child", "OwnerFK", "Owner", c.Namespace, "Owners", "Id", 1).
			AddRow("Child", "ParentFK", "Parent", c.Namespace, "Parents", "Id", 1))
		require.NoError(t, readMySQLForeignKeys(t.Context(), db, c))
		require.Len(t, c.Tables["Child"].Keys, 3)
		return repair.Hash(c)
	}
	previewDigest := readDigest("OwnerFK", "ParentFK")
	require.Equal(t, previewDigest, readDigest("ParentFK", "OwnerFK"))
}

func TestMySQLConstraintCatalogMarksInconsistentCompositeForeignKey(t *testing.T) {
	for _, tc := range []struct {
		name      string
		namespace string
		table     string
		ordinal   int
	}{
		{"missing column", "Owners", "Parent", 3},
		{"different referenced table", "Owners", "OtherParent", 2},
		{"different referenced schema", "OtherOwners", "Parent", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, c := mysqlConstraintFixture(t)
			mock.ExpectQuery(mysqlConstraintInventory).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintInventoryRows().
				AddRow("Child", "ParentFK", "FOREIGN KEY"))
			mock.ExpectQuery(mysqlConstraintRules).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintRuleRows().
				AddRow("Child", "ParentFK", "RESTRICT", "CASCADE"))
			mock.ExpectQuery(mysqlConstraintColumns).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintColumnRows().
				AddRow("Child", "ParentFK", "A", "Owners", "Parent", "Id", 1).
				AddRow("Child", "ParentFK", "B", tc.namespace, tc.table, "Code", tc.ordinal))
			require.NoError(t, readMySQLForeignKeys(t.Context(), db, c))
			keys := c.Tables["Child"].Keys
			require.Len(t, keys, 1)
			require.Equal(t, "ParentFK", keys[0].Name)
			require.NotEmpty(t, keys[0].Unsupported)
		})
	}
}

func TestMySQLConstraintCatalogSkipsUnusedForeignKeyQueries(t *testing.T) {
	for _, hasCheck := range []bool{false, true} {
		name := "empty catalog"
		if hasCheck {
			name = "check and unselected foreign key"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, c := mysqlConstraintFixture(t)
			inventory := mysqlConstraintInventoryRows()
			if hasCheck {
				inventory.AddRow("Child", "CheckId", "CHECK").AddRow("Elsewhere", "Ignored", "FOREIGN KEY")
			}
			mock.ExpectQuery(mysqlConstraintInventory).WithArgs(c.Namespace, c.Namespace).WillReturnRows(inventory)
			require.NoError(t, readMySQLForeignKeys(t.Context(), db, c))
			if hasCheck {
				require.Len(t, c.Tables["Child"].Keys, 1)
				require.Equal(t, "check", c.Tables["Child"].Keys[0].Kind)
			} else {
				require.Empty(t, c.Tables["Child"].Keys)
			}
		})
	}
}

func TestMySQLConstraintCatalogReportsFailedRead(t *testing.T) {
	for _, tc := range []struct {
		query string
		stage string
		cause error
	}{
		{mysqlConstraintInventory, "读取外键和检查约束清单", context.DeadlineExceeded},
		{mysqlConstraintRules, "读取外键引用规则", errors.New("catalog access denied")},
		{mysqlConstraintRules, "读取外键引用规则", context.DeadlineExceeded},
		{mysqlConstraintColumns, "读取外键列映射", context.DeadlineExceeded},
	} {
		t.Run(tc.stage+"/"+tc.cause.Error(), func(t *testing.T) {
			db, mock, c := mysqlConstraintFixture(t)
			inventory := mock.ExpectQuery(mysqlConstraintInventory).WithArgs(c.Namespace, c.Namespace)
			if tc.query == mysqlConstraintInventory {
				inventory.WillReturnError(tc.cause)
			} else {
				inventory.WillReturnRows(mysqlConstraintInventoryRows().AddRow("Child", "ParentFK", "FOREIGN KEY"))
				rules := mock.ExpectQuery(mysqlConstraintRules).WithArgs(c.Namespace, c.Namespace)
				if tc.query == mysqlConstraintRules {
					rules.WillReturnError(tc.cause)
				} else {
					rules.WillReturnRows(mysqlConstraintRuleRows().AddRow("Child", "ParentFK", "RESTRICT", "CASCADE"))
					mock.ExpectQuery(mysqlConstraintColumns).WithArgs(c.Namespace, c.Namespace).WillReturnRows(mysqlConstraintColumnRows().
						AddRow("Child", "ParentFK", "Id", c.Namespace, "Parent", "Id", 1).RowError(0, tc.cause))
				}
			}
			err := readMySQLForeignKeys(t.Context(), db, c)
			require.ErrorIs(t, err, tc.cause)
			require.ErrorContains(t, err, tc.stage)
		})
	}
}
