package target

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"dbgold/datamigrate/dialect"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func pgMySQLFKDictionaryRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"ID", "FOR_NAME", "REF_NAME", "N_COLS"})
}

func pgMySQLFKColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "CONSTRAINT_NAME", "REFERENCED_TABLE_SCHEMA", "REFERENCED_TABLE_NAME", "COLUMN_NAME", "REFERENCED_COLUMN_NAME", "ORDINAL_POSITION"})
}

func pgMySQLFKActionRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"CONSTRAINT_SCHEMA", "TABLE_NAME", "CONSTRAINT_NAME", "UNIQUE_CONSTRAINT_SCHEMA", "REFERENCED_TABLE_NAME", "DELETE_RULE", "UPDATE_RULE"})
}

func expectPGMySQLDictionaryWarnings(mock sqlmock.Sqlmock, count int) {
	mock.ExpectQuery(regexp.QuoteMeta(pgMySQLDictionaryWarningCount)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
}

func TestPGMySQLInboundForeignKeysKeepsRetainedChildrenAndOnlyHydratesReplacements(t *testing.T) {
	for _, tc := range []struct {
		name, dictionarySQL, dictionarySchema, dictionaryChild, dictionaryParent string
		version                                                                  dialect.MySQLVersion
		caseMode                                                                 int
	}{
		{"5.7 exact names", pgMySQLForeignKeyDictionary57, "App", "Child", "Parent", dialect.MySQLVersion{Major: 5, Minor: 7}, 0},
		{"8.0 lowercase", pgMySQLForeignKeyDictionary80, "app", "child", "parent", dialect.MySQLVersion{Major: 8}, 1},
		{"8.0 lower dictionary names", pgMySQLForeignKeyDictionary80, "app", "child", "parent", dialect.MySQLVersion{Major: 8}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, mock := oracleMySQLDependencyMock(t, "App")
			profile := MySQLProfile{Database: "App", Parsed: tc.version, LowerCaseTableNames: tc.caseMode}
			schema := tc.dictionarySchema + "/"
			dictionary := pgMySQLFKDictionaryRows().
				AddRow(schema+"FK_COMPOSITE", schema+tc.dictionaryChild, schema+tc.dictionaryParent, 2).
				AddRow(schema+"self", schema+tc.dictionaryChild, schema+tc.dictionaryChild, 1).
				AddRow("other/retained", "other/Retained", schema+tc.dictionaryParent, 1).
				AddRow(schema+"local_retained", schema+"RetainedLocal", schema+tc.dictionaryParent, 1).
				AddRow(schema+"unrelated", schema+tc.dictionaryChild, schema+"NotReplacing", 1)
			if tc.caseMode == 0 {
				dictionary.AddRow("app/case_mismatch", "app/Retained", "app/Parent", 1)
			}
			mock.ExpectQuery(regexp.QuoteMeta(tc.dictionarySQL)).WithArgs("App").WillReturnRows(dictionary).RowsWillBeClosed()
			expectPGMySQLDictionaryWarnings(mock, 0)
			mock.ExpectQuery(`FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA=\? AND REFERENCED_TABLE_SCHEMA=\? AND TABLE_NAME IN \(\?,\?\)`).WithArgs("App", "App", "Child", "").WillReturnRows(pgMySQLFKColumnRows().
				AddRow("App", "Child", "Fk_Composite", "App", "Parent", "B`", "ID2", 1).
				AddRow("App", "Child", "Fk_Composite", "App", "Parent", "A", "ID1", 2).
				AddRow("App", "Child", "self", "App", "Child", "ParentId", "Id", 1).
				AddRow("App", "Child", "unrelated", "App", "NotReplacing", "OtherId", "Id", 1)).RowsWillBeClosed()
			mock.ExpectQuery(`FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=\? AND UNIQUE_CONSTRAINT_SCHEMA=\? AND TABLE_NAME IN \(\?,\?\)`).WithArgs("App", "App", "Child", "").WillReturnRows(pgMySQLFKActionRows().
				AddRow("App", "Child", "Fk_Composite", "App", "Parent", "CASCADE", "SET NULL").
				AddRow("App", "Child", "self", "App", "Child", "RESTRICT", "NO ACTION").
				AddRow("App", "Child", "unrelated", "App", "NotReplacing", "RESTRICT", "RESTRICT")).RowsWillBeClosed()
			keys, checked, err := w.PGMySQLInboundForeignKeys(context.Background(), profile, []string{"Child", "Parent"})
			require.NoError(t, err)
			require.True(t, checked)
			require.Len(t, keys, 4)
			byName := map[string]MySQLForeignKey{}
			for _, key := range keys {
				byName[key.ConstraintName] = key
			}
			require.Equal(t, "ALTER TABLE `App`.`Child` DROP FOREIGN KEY `Fk_Composite`", byName["Fk_Composite"].DropSQL)
			require.Equal(t, "ALTER TABLE `App`.`Child` ADD CONSTRAINT `Fk_Composite` FOREIGN KEY (`B```, `A`) REFERENCES `App`.`Parent` (`ID2`, `ID1`) ON DELETE CASCADE ON UPDATE SET NULL", byName["Fk_Composite"].RestoreSQL)
			require.Equal(t, "Child", byName["self"].Table)
			require.Equal(t, "Child", byName["self"].RefTable)
			require.Contains(t, keys, MySQLForeignKey{Schema: "other", Table: "Retained", ConstraintName: "retained", RefSchema: "App", RefTable: "Parent"})
			require.Contains(t, keys, MySQLForeignKey{Schema: tc.dictionarySchema, Table: "RetainedLocal", ConstraintName: "local_retained", RefSchema: "App", RefTable: "Parent"})
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPGMySQLInboundForeignKeysFallbackAndFailures(t *testing.T) {
	ctx := context.Background()
	profile := MySQLProfile{Database: "app", Parsed: dialect.MySQLVersion{Major: 5, Minor: 7}}
	t.Run("encoded or reserved replacement", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		for _, name := range []string{"Has space", "p@0024", "Con", "COM1", "lpt2"} {
			keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{name})
			require.NoError(t, err)
			require.False(t, checked)
			require.Nil(t, keys)
		}
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("dictionary permission or availability", func(t *testing.T) {
		for _, code := range []uint16{1227, 1146} {
			w, mock := oracleMySQLDependencyMock(t, "app")
			mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary57)).WithArgs("app").WillReturnError(&mysql.MySQLError{Number: code})
			keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{"Parent"})
			require.NoError(t, err)
			require.False(t, checked)
			require.Nil(t, keys)
			require.NoError(t, mock.ExpectationsWereMet())
		}
	})
	t.Run("dictionary partial warning", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary57)).WithArgs("app").WillReturnRows(pgMySQLFKDictionaryRows()).RowsWillBeClosed()
		expectPGMySQLDictionaryWarnings(mock, 1)
		keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{"Parent"})
		require.NoError(t, err)
		require.False(t, checked)
		require.Nil(t, keys)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("dictionary warning check unavailable", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary57)).WithArgs("app").WillReturnRows(pgMySQLFKDictionaryRows()).RowsWillBeClosed()
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLDictionaryWarningCount)).WillReturnError(&mysql.MySQLError{Number: 1142})
		keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{"Parent"})
		require.NoError(t, err)
		require.False(t, checked)
		require.Nil(t, keys)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("dictionary warning check canceled", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary57)).WithArgs("app").WillReturnRows(pgMySQLFKDictionaryRows()).RowsWillBeClosed()
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLDictionaryWarningCount)).WillReturnError(context.Canceled)
		keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{"Parent"})
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, checked)
		require.Nil(t, keys)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("ambiguous dictionary identity", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary57)).WithArgs("app").WillReturnRows(pgMySQLFKDictionaryRows().AddRow("other/fk", "other/Child@0024", "app/Parent", 1))
		expectPGMySQLDictionaryWarnings(mock, 0)
		_, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{"Parent"})
		require.NoError(t, err)
		require.False(t, checked)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("streaming error", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		want := errors.New("catalog connection lost")
		mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary57)).WithArgs("app").WillReturnRows(pgMySQLFKDictionaryRows().AddRow("other/fk", "other/Child", "app/Parent", 1).RowError(0, want))
		keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, []string{"Parent"})
		require.ErrorIs(t, err, want)
		require.False(t, checked)
		require.Nil(t, keys)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("cancellation", func(t *testing.T) {
		w, mock := oracleMySQLDependencyMock(t, "app")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, checked, err := w.PGMySQLInboundForeignKeys(canceled, profile, []string{"Parent"})
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, checked)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestPGMySQLInboundForeignKeysRejectsInconsistentDetails(t *testing.T) {
	for _, tc := range []struct {
		name, detailName, detailParent string
		ordinal, expectedColumns       int
		readActions                    bool
	}{
		{name: "wrong identity", detailName: "other", detailParent: "Parent", ordinal: 1, expectedColumns: 1},
		{name: "wrong parent", detailName: "fk", detailParent: "Another", ordinal: 1, expectedColumns: 1},
		{name: "missing column", detailName: "fk", detailParent: "Parent", ordinal: 1, expectedColumns: 2, readActions: true},
		{name: "wrong ordinals", detailName: "fk", detailParent: "Parent", ordinal: 2, expectedColumns: 2},
		{name: "missing actions", detailName: "fk", detailParent: "Parent", ordinal: 1, expectedColumns: 1, readActions: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, mock := oracleMySQLDependencyMock(t, "app")
			profile := MySQLProfile{Database: "app", Parsed: dialect.MySQLVersion{Major: 8}}
			mock.ExpectQuery(regexp.QuoteMeta(pgMySQLForeignKeyDictionary80)).WithArgs("app").WillReturnRows(pgMySQLFKDictionaryRows().AddRow("app/fk", "app/Child", "app/Parent", tc.expectedColumns))
			expectPGMySQLDictionaryWarnings(mock, 0)
			mock.ExpectQuery(`FROM information_schema.KEY_COLUMN_USAGE`).WithArgs("app", "app", "Child", "").WillReturnRows(pgMySQLFKColumnRows().AddRow("app", "Child", tc.detailName, "app", tc.detailParent, "P", "ID", tc.ordinal))
			if tc.readActions {
				mock.ExpectQuery(`FROM information_schema.REFERENTIAL_CONSTRAINTS`).WithArgs("app", "app", "Child", "").WillReturnRows(pgMySQLFKActionRows())
			}
			keys, checked, err := w.PGMySQLInboundForeignKeys(context.Background(), profile, []string{"Child", "Parent", "Another"})
			require.Error(t, err)
			require.False(t, checked)
			require.Nil(t, keys)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
