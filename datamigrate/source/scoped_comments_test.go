package source

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func commentRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"table", "column", "comment"})
}

func TestScopedCommentsEmptySelectionDoesNotQuery(t *testing.T) {
	db, _ := partitionCatalogMock(t)
	for _, reader := range []TableCommentReader{
		&MySQLReader{db: db}, &DaMengReader{db: db}, &PostgresReader{db: db},
	} {
		for _, tables := range [][]string{nil, {}} {
			comments, err := reader.GetCommentsForTables(t.Context(), tables)
			require.NoError(t, err)
			require.Empty(t, comments)
		}
	}
}

func TestGetCommentsStillReadsWholeSchema(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	for _, tc := range []struct {
		reader Reader
		query  string
		args   []driver.Value
	}{
		{&MySQLReader{db: db, dbName: "App"}, "FROM information_schema.TABLES .*FROM information_schema.COLUMNS", []driver.Value{"App", "App"}},
		{&DaMengReader{db: db, schema: "App"}, "FROM ALL_TAB_COMMENTS .*FROM ALL_COL_COMMENTS", []driver.Value{"App", "App"}},
		{&PostgresReader{db: db, schema: "App", profile: PGProfile{Catalog: "pg_catalog"}}, "obj_description.*col_description", []driver.Value{"App"}},
	} {
		mock.ExpectQuery(tc.query).WithArgs(tc.args...).WillReturnRows(commentRows().AddRow("A", nil, "table").AddRow("B", "Id", "key")).RowsWillBeClosed()
		comments, err := tc.reader.GetComments(t.Context())
		require.NoError(t, err)
		require.Equal(t, []CommentInfo{{TableName: "A", Comment: "table"}, {TableName: "B", ColumnName: "Id", Comment: "key"}}, comments)
	}
}

func TestScopedCommentsBindBothBranchesAndKeepOriginalNames(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	for _, tc := range []struct {
		reader TableCommentReader
		query  string
	}{
		{&MySQLReader{db: db, dbName: "App"},
			`FROM information_schema.TABLES WHERE TABLE_SCHEMA = \?.*TABLE_NAME IN \(\?,\?\) UNION ALL .*FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = \?.*TABLE_NAME IN \(\?,\?\)`},
		{&DaMengReader{db: db, schema: "App"},
			`FROM SYS.SYSTABLECOMMENTS WHERE SCHNAME=\?.*TVNAME IN \(\?,\?\) UNION ALL .*FROM SYS.SYSCOLUMNCOMMENTS WHERE SCHNAME=\?.*TVNAME IN \(\?,\?\)`},
	} {
		mock.ExpectQuery(tc.query).WithArgs("App", "O'Reilly", "订单", "App", "O'Reilly", "订单").
			WillReturnRows(commentRows().AddRow("O'Reilly", nil, "  原 文  ").
				AddRow("o'reilly", "ignored", "wrong case").AddRow("订单", "CoL", "a'b")).RowsWillBeClosed()
		names := []string{"订单", "O'Reilly", "订单"}
		comments, err := tc.reader.GetCommentsForTables(t.Context(), names)
		require.NoError(t, err)
		require.Equal(t, []string{"订单", "O'Reilly", "订单"}, names)
		require.Equal(t, []CommentInfo{
			{TableName: "O'Reilly", Comment: "  原 文  "},
			{TableName: "订单", ColumnName: "CoL", Comment: "a'b"},
		}, comments)
	}
}

func TestScopedCommentsBatchFailureReturnsNoPartialResult(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	names := make([]string, 501)
	args := []driver.Value{"App"}
	for i := range names {
		names[i] = fmt.Sprintf("T%03d", i)
		args = append(args, names[i])
	}
	reader := &DaMengReader{db: db, schema: "App"}
	mock.ExpectQuery("FROM SYS.SYSTABLECOMMENTS").WithArgs(slices.Concat(args[:501], args[:501])...).
		WillReturnRows(commentRows().AddRow("T000", nil, "first")).RowsWillBeClosed()
	failure := errors.New("catalog interrupted")
	mock.ExpectQuery("FROM SYS.SYSTABLECOMMENTS").WithArgs("App", "T500", "App", "T500").
		WillReturnRows(commentRows().AddRow("T500", nil, "last").RowError(0, failure)).RowsWillBeClosed()
	comments, err := reader.GetCommentsForTables(t.Context(), names)
	require.ErrorIs(t, err, failure)
	require.Nil(t, comments)
}

func TestPGScopedCommentsUseLogicalRelationsAndDetectedCatalog(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	for _, tc := range []struct {
		catalog       string
		partitionFlag bool
		predicate     string
	}{
		{"pg_catalog", true, " AND NOT c.relispartition"},
		{"sys_catalog", false, ""},
	} {
		r := &PostgresReader{db: db, schema: "App", profile: PGProfile{
			Catalog: tc.catalog, Fields: map[string]bool{"pg_class.relispartition": tc.partitionFlag},
		}}
		query := `WITH selected_tables AS \(SELECT c.oid,c.relname FROM "` + tc.catalog + `"."pg_class" c .*` +
			`WHERE n.nspname=\$1 AND c.relkind IN \('r','p'\)` + tc.predicate + ` AND c.relname::text=ANY\(\$2::text\[\]\)\) .*` +
			`obj_description.*FROM selected_tables c .*UNION ALL .*col_description.*FROM selected_tables c JOIN .*a.attnum>0 AND NOT a.attisdropped`
		mock.ExpectQuery(query).WithArgs("App", `{"Root","O'Reilly"}`).
			WillReturnRows(commentRows().AddRow("Root", "", "parent").AddRow("Root", "Id", "key")).RowsWillBeClosed()
		var reader TableCommentReader = WrapPostgresForSQLServer(r)
		comments, err := reader.GetCommentsForTables(t.Context(), []string{"Root", "O'Reilly"})
		require.NoError(t, err)
		require.Equal(t, []CommentInfo{
			{TableName: "Root", Comment: "parent"},
			{TableName: "Root", ColumnName: "Id", Comment: "key"},
		}, comments)
	}
}
