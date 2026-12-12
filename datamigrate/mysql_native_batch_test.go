package datamigrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type nativeCatalogReader struct {
	*mockReader
	batches, indexed, annotated [][]string
}

func (r *nativeCatalogReader) AssessmentTableDDLInfos(_ context.Context, names []string) (map[string]*source.TableDDLInfo, error) {
	r.batches = append(r.batches, slices.Clone(names))
	return r.ddl, nil
}

func (r *nativeCatalogReader) NativeIndexesForTables(_ context.Context, names []string) ([]source.IndexInfo, error) {
	r.indexed = append(r.indexed, slices.Clone(names))
	var indexes []source.IndexInfo
	for _, name := range names {
		indexes = append(indexes, source.IndexInfo{TableName: name, IndexName: "PRIMARY", Columns: []string{"id"}, IsPrimary: true})
	}
	return indexes, nil
}

func (r *nativeCatalogReader) GetCommentsForTables(_ context.Context, names []string) ([]source.CommentInfo, error) {
	r.annotated = append(r.annotated, slices.Clone(names))
	var comments []source.CommentInfo
	for _, name := range names {
		comments = append(comments, source.CommentInfo{TableName: name, Comment: "comment " + name})
	}
	return comments, nil
}

func nativeBatchFixture(t *testing.T, names ...string) (nativePlanBatch, *nativeCatalogReader, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	r := &nativeCatalogReader{mockReader: &mockReader{ddl: map[string]*source.TableDDLInfo{}}}
	m, _ := newTestMigrator(r, &mockWriter{})
	m.cfg.Content = "both"
	m.partitionState = &partitionRunState{preflight: &PartitionPreflight{Ready: true}, blocked: map[string]bool{}}
	m.mysqlNative = &nativeMySQLRun{
		from: nativeMySQLProfile{schema: "src", version: "8.0.36", user: "user@host"},
		to:   nativeMySQLProfile{schema: "dst", version: "8.0.36", user: "user@host"},
		src:  db, dst: db, order: names, tables: map[string]*nativeMySQLTable{},
		supported: map[string]bool{"存储引擎InnoDB": true},
	}
	for _, name := range names {
		r.ddl[name] = &source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{{Name: "id", DataType: "int", FormattedType: "int"}}}
		m.mysqlNative.tables[name] = &nativeMySQLTable{Target: name, PartitionTableResult: &PartitionTableResult{SourceTable: name, TargetTable: name, Status: "ordinary"}}
	}
	return nativePlanBatch{m, names, true}, r, mock
}

const nativeTableBatchQuery = "SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,.*FROM information_schema.TABLES WHERE TABLE_SCHEMA=. AND TABLE_NAME IN"
const nativeSessionQuery = "SELECT @@SESSION.sql_mode, @@SESSION.sql_quote_show_create, @@SESSION.time_zone"

func nativeTableRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"schema", "table", "type", "engine", "collation"})
}

func expectNativeShow(mock sqlmock.Sqlmock, schema, name, ddl string) {
	mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE " + nativeDDLQualified(schema, name))).WillReturnRows(sqlmock.NewRows([]string{"name", "ddl"}).AddRow(name, ddl))
}

func expectNativeSession(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(nativeSessionQuery).WillReturnRows(sqlmock.NewRows([]string{"mode", "quote", "tz"}).AddRow("", 1, "+00:00"))
}

func TestNativeMySQLBatchCatalogCounts(t *testing.T) {
	names := make([]string, 1000)
	for i := range names {
		names[i] = fmt.Sprintf("T%04d", i)
	}
	b, reader, mock := nativeBatchFixture(t, names...)
	for batch := range slices.Chunk(names, partitionBatchSize) {
		args := []driver.Value{"dst"}
		src := nativeTableRows()
		for _, name := range batch {
			args = append(args, name)
			src.AddRow("src", name, "BASE TABLE", "InnoDB", "")
		}
		mock.ExpectQuery(nativeTableBatchQuery).WithArgs(slices.Clone(args)...).WillReturnRows(nativeTableRows())
		args[0] = "src"
		mock.ExpectQuery(nativeTableBatchQuery).WithArgs(args...).WillReturnRows(src)
		expectNativeSession(mock)
		for _, name := range batch {
			expectNativeShow(mock, "src", name, "CREATE TABLE "+nativeIdent(name)+" (`id` int, PRIMARY KEY (`id`)) ENGINE=InnoDB COMMENT='comment "+name+"'")
		}
		b.names = batch
		require.NoError(t, b.plan(t.Context()))
		require.Empty(t, b.partitionState.preflight.Issues)
		require.NoError(t, b.objects(t.Context()))
	}
	require.Len(t, reader.batches, 5)
	require.Equal(t, reader.batches, reader.indexed)
	require.Equal(t, reader.batches, reader.annotated)
	require.Len(t, b.mysqlNative.objects, 3*len(names))
	for i, name := range names {
		index := b.mysqlNative.objects[i*3+1].Index
		comment := b.mysqlNative.objects[i*3+2].Comment
		require.Equal(t, name, index.TableName)
		require.Equal(t, "comment "+name, comment.Comment)
	}
	require.Zero(t, b.mysqlNative.src.Stats().InUse)
	t.Logf("tables=%d TABLES+COLUMNS reads=%d (per-table=%d), session probes=%d, SHOW CREATE=%d", len(names), 3*len(reader.batches), 3*len(names), len(reader.batches), len(names))
}

func TestNativeMySQLBatchShowIsolation(t *testing.T) {
	b, _, mock := nativeBatchFixture(t, "A", "b", "C")
	mock.ExpectQuery(nativeSessionQuery).WillReturnRows(sqlmock.NewRows([]string{"mode", "quote", "tz"}).AddRow("ANSI_QUOTES", 0, "SYSTEM"))
	mock.ExpectExec("SET SESSION sql_mode='', SESSION sql_quote_show_create=1").WillReturnResult(sqlmock.NewResult(0, 0))
	expectNativeShow(mock, "src", "A", "first")
	mock.ExpectQuery("SHOW CREATE TABLE .*b").WillReturnError(errors.New("permission denied"))
	expectNativeShow(mock, "src", "C", "last")
	mock.ExpectExec("SET SESSION sql_mode=., SESSION sql_quote_show_create=.").WithArgs("ANSI_QUOTES", 0, "SYSTEM").WillReturnResult(sqlmock.NewResult(0, 0))
	got, err := b.definitions(t.Context(), false, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "first", "C": "last"}, got)
	require.Contains(t, b.mysqlNative.tables["b"].Error, "permission denied")
	require.Zero(t, b.mysqlNative.src.Stats().InUse)
	// A separate read must recheck the session and the live DDL.
	expectNativeSession(mock)
	expectNativeShow(mock, "src", "A", "new")
	fresh, err := nativeShowCreate(t.Context(), b.mysqlNative.src, "src", "A")
	require.NoError(t, err)
	require.Equal(t, "new", fresh)
}

func TestNativeMySQLBatchShowCleanup(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		t.Run(fmt.Sprint(cancel), func(t *testing.T) {
			b, _, mock := nativeBatchFixture(t, "A", "B")
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			mock.ExpectQuery(nativeSessionQuery).WillReturnRows(sqlmock.NewRows([]string{"mode", "quote", "tz"}).AddRow("ANSI", 0, "SYSTEM"))
			mock.ExpectExec("SET SESSION sql_mode=''").WillReturnResult(sqlmock.NewResult(0, 0))
			cleanup := mock.ExpectExec("SET SESSION sql_mode=.").WithArgs("ANSI", 0, "SYSTEM")
			if cancel {
				cleanup.WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				cleanup.WillReturnError(errors.New("restore failed"))
				mock.ExpectClose()
			}
			err := withNativeShowSession(ctx, b.mysqlNative.src, func(_ *sql.Conn) error {
				if cancel {
					stop()
				}
				return ctx.Err()
			})
			if cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				require.Zero(t, b.mysqlNative.src.Stats().OpenConnections)
			}
			require.Zero(t, b.mysqlNative.src.Stats().InUse)
		})
	}
}

func TestNativeMySQLBatchFiltersAndFallback(t *testing.T) {
	b, r, mock := nativeBatchFixture(t, "A", "B", "C", "D", "E")
	b.mysqlNative.to.fold = 2
	mock.ExpectQuery(nativeTableBatchQuery).WithArgs("dst", "A", "B", "C", "D", "E").WillReturnRows(nativeTableRows().
		AddRow("dst", "a", "VIEW", "", "").AddRow("dst", "B", "BASE TABLE", "InnoDB", "").AddRow("other", "C", "BASE TABLE", "InnoDB", ""))
	// A partially returned source catalog must not replace the single-table
	// fallback. In this fixture C is actually InnoDB, and D is inaccessible.
	mock.ExpectQuery(nativeTableBatchQuery).WithArgs("src", "C", "D", "E").WillReturnRows(nativeTableRows().
		AddRow("src", "C", "BASE TABLE", "MyISAM", "").AddRow("src", "D", "BASE TABLE", "InnoDB", "").RowError(1, errors.New("interrupted")))
	for _, name := range []string{"C", "D", "E"} {
		q := mock.ExpectQuery("SELECT TABLE_TYPE,COALESCE").WithArgs("src", name)
		if name == "D" {
			q.WillReturnError(errors.New("denied"))
		} else {
			q.WillReturnRows(sqlmock.NewRows([]string{"kind", "engine", "collation"}).AddRow("BASE TABLE", "InnoDB", ""))
		}
	}
	expectNativeSession(mock)
	expectNativeShow(mock, "src", "C", "CREATE TABLE C (`id` int) ENGINE=InnoDB")
	expectNativeShow(mock, "src", "E", "CREATE TABLE E (`id` int) ENGINE=MyISAM TABLESPACE tmp")
	require.NoError(t, b.plan(t.Context()))
	require.Equal(t, [][]string{{"C"}}, r.batches)
	require.Equal(t, map[string]bool{"A": true, "B": true, "D": true, "E": true}, b.partitionState.blocked)
	require.Contains(t, b.mysqlNative.tables["D"].Error, "denied")
}

func TestNativeMySQLBatchDependencies(t *testing.T) {
	b, _, mock := nativeBatchFixture(t, "A", "B", "C", "D")
	for _, table := range b.active() {
		table.oldDDL = "old"
		table.ddl = &nativeMySQLDDL{}
	}
	b.mysqlNative.tables["A"].ddl.Checks = []nativeMySQLCheck{{TargetName: "skip_blocked_a"}}
	b.mysqlNative.tables["B"].ddl.Checks = []nativeMySQLCheck{{TargetName: "check_b"}}
	b.mysqlNative.tables["C"].ddl.ForeignKeys = []nativeMySQLForeignKey{{Name: "fk_c", TargetName: "fk_c"}}
	mock.ExpectQuery("SELECT REFERENCED_TABLE_SCHEMA.*KEY_COLUMN_USAGE").WithArgs("dst", "A", "B", "C", "D").WillReturnRows(
		sqlmock.NewRows([]string{"parent_schema", "parent", "schema", "child", "name"}).
			AddRow("dst", "A", "other", "D", "external_fk").AddRow("dst", "D", "dst", "C", "internal_fk"))
	mock.ExpectQuery("SELECT CONSTRAINT_SCHEMA.*TABLE_CONSTRAINTS").WithArgs("dst", "check_b", "fk_c").WillReturnRows(
		sqlmock.NewRows([]string{"schema", "owner", "kind", "name"}).
			AddRow("dst", "Other", "CHECK", "check_b").AddRow("dst", "C", "FOREIGN KEY", "fk_c"))
	require.NoError(t, b.checkNativeDependencies(t.Context(), true))
	require.Equal(t, map[string]bool{"A": true, "B": true}, b.partitionState.blocked)
	require.Contains(t, b.mysqlNative.tables["A"].Error, "external_fk")
	require.Contains(t, b.mysqlNative.tables["B"].Error, "check_b")
}

func TestNativeMySQLBatchConstraintCollation(t *testing.T) {
	for _, tc := range []struct {
		name, secondKind string
		empty            bool
	}{
		{"same type", "FOREIGN KEY", false},
		{"different types", "CHECK", false},
		{"empty target stays batched", "CHECK", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, mock := nativeBatchFixture(t, "A", "B")
			b.mysqlNative.tables["A"].ddl = &nativeMySQLDDL{ForeignKeys: []nativeMySQLForeignKey{{Name: "cafe", TargetName: "cafe"}}}
			if tc.secondKind == "CHECK" {
				b.mysqlNative.tables["B"].ddl = &nativeMySQLDDL{Checks: []nativeMySQLCheck{{TargetName: "café"}}}
			} else {
				b.mysqlNative.tables["B"].ddl = &nativeMySQLDDL{ForeignKeys: []nativeMySQLForeignKey{{Name: "café", TargetName: "café"}}}
			}
			owners := sqlmock.NewRows([]string{"schema", "owner", "kind", "name"})
			if !tc.empty {
				owners.AddRow("dst", "Other", "FOREIGN KEY", "café")
			}
			mock.ExpectQuery("SELECT CONSTRAINT_SCHEMA.*TABLE_CONSTRAINTS").WithArgs("dst", "cafe", "café").WillReturnRows(owners)
			if !tc.empty {
				const single = "SELECT TABLE_NAME FROM information_schema.TABLE_CONSTRAINTS"
				mock.ExpectQuery(single).WithArgs("dst", "cafe", "FOREIGN KEY").WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow("Other"))
				second := sqlmock.NewRows([]string{"owner"})
				if tc.secondKind == "FOREIGN KEY" {
					second.AddRow("Other")
				}
				mock.ExpectQuery(single).WithArgs("dst", "café", tc.secondKind).WillReturnRows(second)
			}
			require.NoError(t, b.checkNativeDependencies(t.Context(), true))
			require.Equal(t, !tc.empty, b.partitionState.blocked["A"])
			require.Equal(t, !tc.empty && tc.secondKind == "FOREIGN KEY", b.partitionState.blocked["B"])
			if !tc.empty {
				require.Contains(t, b.mysqlNative.tables["A"].Error, "Other")
			}
		})
	}
}

func TestNativeMySQLBatchAppend(t *testing.T) {
	b, _, mock := nativeBatchFixture(t, "A", "B", "C", "D")
	b.cfg.Content = "data_only"
	mock.ExpectQuery(nativeTableBatchQuery).WithArgs("dst", "A", "B", "C", "D").WillReturnRows(nativeTableRows().
		AddRow("dst", "A", "BASE TABLE", "InnoDB", "").AddRow("dst", "B", "BASE TABLE", "InnoDB", "").
		AddRow("dst", "C", "BASE TABLE", "InnoDB", "").AddRow("dst", "D", "BASE TABLE", "InnoDB", ""))
	mock.ExpectQuery("SELECT EXISTS.*USER_PRIVILEGES.*SCHEMA_PRIVILEGES").WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(true))
	mock.ExpectQuery("SELECT TRIGGER_SCHEMA,EVENT_OBJECT_TABLE,TRIGGER_NAME.*EVENT_MANIPULATION='INSERT'").WithArgs("dst", "A", "B", "C", "D").WillReturnRows(
		sqlmock.NewRows([]string{"schema", "table", "trigger"}).AddRow("dst", "A", "block").AddRow("dst", "d", "other"))
	mock.ExpectQuery(nativeTableBatchQuery).WithArgs("src", "B", "C", "D").WillReturnRows(nativeTableRows().
		AddRow("src", "B", "BASE TABLE", "InnoDB", "").AddRow("src", "C", "BASE TABLE", "InnoDB", "").AddRow("src", "D", "BASE TABLE", "InnoDB", ""))
	expectNativeSession(mock)
	for _, name := range []string{"B", "C", "D"} {
		expectNativeShow(mock, "src", name, "CREATE TABLE "+name+" (`id` int) ENGINE=InnoDB")
	}
	mock.ExpectQuery("SELECT BINARY TABLE_SCHEMA.*PARTITIONS").WithArgs("dst", "B", "C", "D").WillReturnRows(
		sqlmock.NewRows([]string{"schema", "table", "rows", "parts"}).AddRow("dst", "B", 1, 0).AddRow("dst", "C", 1, 0).AddRow("dst", "D", 1, 0))
	for _, schema := range []string{"src", "dst"} {
		nullable := "YES"
		if schema == "dst" {
			nullable = "NO"
		}
		mock.ExpectQuery("SELECT TABLE_SCHEMA,TABLE_NAME,COLUMN_NAME,COLUMN_TYPE.*IS_NULLABLE FROM information_schema.COLUMNS").WithArgs(schema, "B", "C", "D").WillReturnRows(
			sqlmock.NewRows([]string{"schema", "table", "col", "type", "charset", "collation", "extra", "expression", "nullable"}).
				AddRow(schema, "B", "id", "int", "", "", "", "", nullable).AddRow(schema, "C", "id", "int", "", "", "", "", "YES").AddRow(schema, "D", "id", "int", "", "", "", "", "YES"))
	}
	expectNativeSession(mock)
	expectNativeShow(mock, "dst", "C", "CREATE TABLE C (`id` int, UNIQUE KEY `u` (`id`)) ENGINE=InnoDB")
	expectNativeShow(mock, "dst", "D", "CREATE TABLE D (`id` int) ENGINE=InnoDB")
	require.NoError(t, b.plan(t.Context()))
	require.Contains(t, b.mysqlNative.tables["A"].Error, "INSERT 触发器")
	require.Contains(t, b.mysqlNative.tables["B"].Error, "NOT NULL")
	require.Contains(t, b.mysqlNative.tables["C"].Error, "唯一索引")
	require.Equal(t, map[string]bool{"A": true, "B": true, "C": true}, b.partitionState.blocked)
	require.Empty(t, b.mysqlNative.tables["D"].oldDDL)
}

func TestNativeMySQLBatchTriggerScope(t *testing.T) {
	b, _, mock := nativeBatchFixture(t, "Hidden", "Visible", "Broken")
	const grantee = "'user'@'host'"
	mock.ExpectQuery("SELECT EXISTS.*USER_PRIVILEGES.*SCHEMA_PRIVILEGES").WithArgs(grantee, grantee, "src").
		WillReturnRows(sqlmock.NewRows([]string{"allowed"}).AddRow(false))
	for _, name := range b.names {
		mock.ExpectQuery("SELECT EXISTS.*TABLE_PRIVILEGES").WithArgs(grantee, grantee, "src", grantee, "src", name).
			WillReturnRows(sqlmock.NewRows([]string{"allowed"}).AddRow(name != "Hidden"))
	}
	fields := []string{"schema", "table", "trigger", "timing", "event", "statement", "mode", "definer", "charset", "collation", "order"}
	mock.ExpectQuery("SELECT TRIGGER_SCHEMA,EVENT_OBJECT_TABLE,TRIGGER_NAME.*EVENT_OBJECT_TABLE IN").WithArgs("src", "Visible", "Broken").
		WillReturnRows(sqlmock.NewRows(fields).AddRow("src", "Broken", "trigger_bad", "INVALID", "INSERT", "SET NEW.id=1", "", "user@host", "utf8", "utf8_general_ci", 1).
			AddRow("src", "visible", "wrong_case", "INVALID", "INSERT", "SET NEW.id=1", "", "user@host", "utf8", "utf8_general_ci", 1))
	mock.ExpectQuery("SELECT EXISTS.*TABLE_PRIVILEGES").WithArgs(grantee, grantee, "dst", grantee, "dst", "Broken").
		WillReturnRows(sqlmock.NewRows([]string{"allowed"}).AddRow(true))
	require.NoError(t, b.triggers(t.Context()))
	require.Equal(t, map[string]bool{"Hidden": true, "Broken": true}, b.partitionState.blocked)
	require.Contains(t, b.mysqlNative.tables["Hidden"].Error, "TRIGGER")
	require.Contains(t, b.mysqlNative.tables["Broken"].Error, "trigger_bad")
}

func TestNativeMySQLBatchTriggerUsesSelectedSpelling(t *testing.T) {
	for _, fold := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(fold), func(t *testing.T) {
			b, _, mock := nativeBatchFixture(t, "Visible")
			b.mysqlNative.from.fold = fold
			b.cfg.ExcludedObjects = []ObjectRef{{Kind: "trigger", Table: "Visible", Name: "excluded"}}
			fields := []string{"schema", "table", "trigger", "timing", "event", "statement", "mode", "definer", "charset", "collation", "order"}
			mock.ExpectQuery("SELECT TRIGGER_SCHEMA,EVENT_OBJECT_TABLE,TRIGGER_NAME.*EVENT_OBJECT_TABLE IN").WithArgs("src", "Visible").
				WillReturnRows(sqlmock.NewRows(fields).
					AddRow("src", "visible", "keep", "BEFORE", "INSERT", "SET NEW.id=1", "", "user@host", "utf8", "utf8_general_ci", 1).
					AddRow("src", "visible", "excluded", "BEFORE", "INSERT", "SET NEW.id=2", "", "user@host", "utf8", "utf8_general_ci", 2).
					AddRow("other", "Visible", "unrelated", "BEFORE", "INSERT", "SET NEW.id=3", "", "user@host", "utf8", "utf8_general_ci", 3))
			got, err := b.readNativeTriggers(t.Context(), "", b.names)
			require.NoError(t, err)
			if fold == 0 {
				require.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			require.Len(t, got["Visible"], 1)
			require.Equal(t, "keep", got["Visible"][0].name)
		})
	}
}

func TestNativeMySQLBatchSingleTableScope(t *testing.T) {
	b, r, mock := nativeBatchFixture(t, "Single")
	b.bulk = false
	b.cfg.Mode = "include"
	mock.ExpectQuery("SELECT TABLE_TYPE,COALESCE").WithArgs("dst", "Single").
		WillReturnRows(sqlmock.NewRows([]string{"kind", "engine", "collation"}))
	mock.ExpectQuery("SELECT TABLE_TYPE,COALESCE").WithArgs("src", "Single").
		WillReturnRows(sqlmock.NewRows([]string{"kind", "engine", "collation"}).AddRow("BASE TABLE", "InnoDB", ""))
	expectNativeSession(mock)
	expectNativeShow(mock, "src", "Single", "CREATE TABLE Single ("+nativeIdent("id")+" int) ENGINE=InnoDB")
	require.NoError(t, b.plan(t.Context()))
	require.Empty(t, r.batches)
	require.Empty(t, b.partitionState.preflight.Issues)
	b.mysqlNative.tables["Single"].ddl.Checks = []nativeMySQLCheck{{TargetName: "no_lookup"}}
	require.NoError(t, b.checkNativeDependencies(t.Context(), false))
	require.Empty(t, b.partitionState.preflight.Issues)
}

func TestNativeMySQLBatchCancelOrDisconnect(t *testing.T) {
	b, _, mock := nativeBatchFixture(t, "A", "B")
	mock.ExpectQuery(nativeTableBatchQuery).WithArgs("dst", "A", "B").WillReturnError(context.DeadlineExceeded)
	require.ErrorIs(t, b.plan(t.Context()), context.DeadlineExceeded)
	require.Empty(t, b.partitionState.blocked)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, b.plan(ctx), context.Canceled)
}
