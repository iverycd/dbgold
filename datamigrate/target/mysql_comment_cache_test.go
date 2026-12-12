package target

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func cachedCommentWriter(t *testing.T, src string) (*MySQLWriter, sqlmock.Sqlmock) {
	t.Helper()
	w, mock := mysqlCommentWriter(t, src)
	// Keep sqlmock registered when the private SHOW CREATE session is discarded.
	keep, err := w.db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = keep.Close() })
	return w, mock
}

func expectMySQLCommentRead(mock sqlmock.Sqlmock, table, ddl string) {
	mock.ExpectExec(regexp.QuoteMeta("SET SESSION sql_mode='', sql_quote_show_create=1")).WillReturnResult(sqlmock.NewResult(0, 0))
	query := mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE `app`.`" + table + "`"))
	if ddl == "" {
		query.WillReturnError(errors.New("definition unavailable"))
	} else {
		query.WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow(table, ddl))
	}
	mock.ExpectClose()
}

func TestMySQLCommentCacheReadsWideTableOnce(t *testing.T) {
	const width = 1000
	cols := make([]string, width)
	for i := range cols {
		cols[i] = fmt.Sprintf("`C%d` int DEFAULT (abs(-1)) COMMENT 'old'", i)
	}
	ddl := "CREATE TABLE `T` (" + strings.Join(cols, ", ") + ") ENGINE=InnoDB"
	for _, src := range []string{"oracle", "dameng", "sqlserver", "oscar"} {
		t.Run(src, func(t *testing.T) {
			w, mock := mysqlCommentWriter(t, src)
			expectMySQLCommentRead(mock, "T", ddl)
			ctx := WithMySQLCommentCache(t.Context())
			for i := range cols {
				cm := source.CommentInfo{TableName: "T", ColumnName: fmt.Sprintf("c%d", i), Comment: fmt.Sprintf("new '%d'", i)}
				ss, err := w.PrepareComment(ctx, cm)
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("ALTER TABLE `app`.`T` MODIFY COLUMN `C%d` int DEFAULT (abs(-1)) COMMENT 'new ''%d'''", i, i), dialect.JoinSQL(ss))
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err := w.PrepareComment(cancelled, source.CommentInfo{TableName: "T", ColumnName: "c0"})
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestMySQLCommentCacheScopeAndFailures(t *testing.T) {
	w, mock := cachedCommentWriter(t, "dameng")
	ctx := WithMySQLCommentCache(t.Context())
	cm := source.CommentInfo{TableName: "T", ColumnName: "c", Comment: "text"}
	for _, ddl := range []string{"", "CREATE TABLE `T` (`c` int", "CREATE TABLE `T` (`c` int, `C` int)"} {
		expectMySQLCommentRead(mock, "T", ddl)
		_, err := w.PrepareComment(ctx, cm)
		require.ErrorContains(t, err, "SHOW CREATE TABLE")
	}
	for _, tc := range []struct {
		ctx    context.Context
		table  string
		typ    string
		repair bool
	}{
		{ctx, "T", "tinyint", false},
		{ctx, "Other", "smallint", false},
		{ctx, "T", "int", false}, // the first table has been evicted
		{WithMySQLCommentCache(t.Context()), "T", "bigint", false},
		{t.Context(), "T", "decimal(8,2)", false},
		{t.Context(), "T", "decimal(9,2)", false},
		{ctx, "T", "decimal(10,2)", true}, // repairs always read the live target
	} {
		cm.TableName = tc.table
		expectMySQLCommentRead(mock, tc.table, "CREATE TABLE `"+tc.table+"` (`c` "+tc.typ+")")
		var ss []dialect.Statement
		var err error
		if tc.repair {
			ss, err = GenerateRepairComment(tc.ctx, w, cm)
		} else {
			ss, err = w.PrepareComment(tc.ctx, cm)
		}
		require.NoError(t, err)
		require.Contains(t, dialect.JoinSQL(ss), "MODIFY COLUMN `c` "+tc.typ+" COMMENT 'text'")
	}
}

func TestMySQLCommentCachePreservesPerColumnExecution(t *testing.T) {
	w, mock := cachedCommentWriter(t, "oracle")
	expectMySQLCommentRead(mock, "T", "CREATE TABLE `T` (`id` bigint NOT NULL AUTO_INCREMENT, `txt` varchar(80) DEFAULT 'a,b\\n', PRIMARY KEY (`id`))")
	var events []repair.Event
	ctx := repair.WithObserver(WithMySQLCommentCache(t.Context()), func(event repair.Event) error {
		events = append(events, event)
		return nil
	})
	for i, query := range []string{
		"ALTER TABLE `app`.`T` MODIFY COLUMN `id` bigint NOT NULL AUTO_INCREMENT COMMENT 'new'",
		"ALTER TABLE `app`.`T` MODIFY COLUMN `txt` varchar(80) DEFAULT 'a,b\n' COMMENT 'new'",
	} {
		mock.ExpectExec(regexp.QuoteMeta(mysqlCommentModeSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		exec := mock.ExpectExec(regexp.QuoteMeta(query))
		if i == 0 {
			exec.WillReturnError(errors.New("column locked"))
		} else {
			exec.WillReturnResult(sqlmock.NewResult(0, 0))
		}
		mock.ExpectClose()
		err := w.CreateComment(ctx, source.CommentInfo{TableName: "T", ColumnName: []string{"id", "txt"}[i], Comment: "new"})
		if i == 0 {
			require.ErrorContains(t, err, "column locked")
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, repair.Event{SQL: query, Status: "running"}, events[2*i])
		require.Equal(t, []string{"failed", "succeeded"}[i], events[2*i+1].Status)
	}
}

func TestMySQLCommentCacheRejectsAmbiguousUnicodeColumns(t *testing.T) {
	w, mock := mysqlCommentWriter(t, "sqlserver")
	expectMySQLCommentRead(mock, "T", "CREATE TABLE `T` (`s` int, `ſ` int, `id` int)")
	ctx := WithMySQLCommentCache(t.Context())
	_, err := w.PrepareComment(ctx, source.CommentInfo{TableName: "T", ColumnName: "id", Comment: "ok"})
	require.NoError(t, err)
	_, err = w.PrepareComment(ctx, source.CommentInfo{TableName: "T", ColumnName: "S", Comment: "ambiguous"})
	require.ErrorContains(t, err, "未唯一识别列")
}
