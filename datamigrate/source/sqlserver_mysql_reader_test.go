package source

import (
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func mysqlSourceSQLServer(t *testing.T) (*SQLServerMySQLReader, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := partitionCatalogMock(t)
	db.SetMaxOpenConns(1)
	return WrapSQLServerForMySQL(&SQLServerReader{db: db, dbName: "NotASchema"}), mock
}

func mysqlSourceTables() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"name", "schema", "id", "partitioned"})
}

func mysqlSourceColumns() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "name", "type", "length", "bytes", "precision", "scale", "nullable", "ordinal", "default", "computed", "udt", "identity", "seed", "step", "last"})
}

func TestSQLServerMySQLScopeUsesBoundBatchesAndIsolatesAmbiguousTables(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	var names []string
	first := mysqlSourceTables()
	for i := range 200 {
		name := fmt.Sprintf("Orders%d", i)
		names = append(names, name)
		first.AddRow(name, "sales", i+1, false)
	}
	last := mysqlSourceTables().AddRow("Dup", "dbo", 201, false).AddRow("Dup", "Archive", 202, false).AddRow("P", "biz", 203, true)
	names = append(names, "Dup", "Dup", "P", "Missing")
	mock.ExpectQuery(`sys.partition_schemes.*t.name IN \(@p1,.*,@p200\)`).WillReturnRows(first).RowsWillBeClosed()
	mock.ExpectQuery(`t.name IN \(@p1,@p2,@p3\)`).WithArgs("Dup", "P", "Missing").WillReturnRows(last).RowsWillBeClosed()
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), names))
	ordinary, err := r.NonPartitionedTables(t.Context(), names)
	require.NoError(t, err)
	require.Len(t, ordinary, 200)
	require.True(t, ordinary["Orders22"])
	require.False(t, ordinary["P"])
	for _, name := range []string{"Dup", "Missing", "Unselected"} {
		_, err = r.PartitionMetadata(t.Context(), name)
		require.Error(t, err)
		_, err = r.GetTableDDLInfo(t.Context(), name)
		require.Error(t, err)
	}
	r.RestrictSQLServerMySQLScope([]string{"Orders22"})
	mock.ExpectQuery(`FROM sys.triggers .*parent_id IN \(@p1\)`).WithArgs(23).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	n, err := r.GetTriggerCount(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, n)
	mock.ExpectQuery(`SELECT t.name FROM sys.tables.*t.name IN \(@p1\)`).WithArgs("Next").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Next"))
	next, err := r.ListTablesByName(t.Context(), []string{"Next"})
	require.NoError(t, err)
	require.Equal(t, []string{"Next"}, next)
	mock.ExpectQuery(`SELECT t.name FROM sys.tables`).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Other").AddRow("Other"))
	all, err := r.ListTables(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"Other"}, all)
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), nil))
	_, err = r.CountRows(t.Context(), "Orders22")
	require.Error(t, err)
	count, err := r.GetTriggerCount(t.Context())
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestSQLServerMySQLColumnCacheAndIdentityState(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T", "Bad", "Wide").WillReturnRows(mysqlSourceTables().
		AddRow("T", "sales", 42, false).AddRow("Bad", "sales", 55, false).AddRow("Wide", "Archive", 91, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T", "Bad", "Wide"}))
	r.RestrictSQLServerMySQLScope([]string{"T", "Wide"})
	cols := mysqlSourceColumns().
		AddRow(42, "id", "int", 4, 4, 10, 0, false, 1, nil, false, false, true, "0", "3", "12").
		AddRow(42, "label", "nvarchar", 8, 16, 0, 0, true, 2, "(N'Abc')", false, false, false, nil, nil, nil).
		AddRow(42, "stamp", "datetime2", 8, 8, 27, 7, true, 3, nil, true, true, false, nil, nil, nil).
		AddRow(91, "big", "decimal", 17, 17, 38, 0, false, 1, nil, false, false, true, "1", "1", "9223372036854775808")
	mock.ExpectQuery(`FROM sys.columns c.*c.object_id IN \(@p1,@p2\)`).WithArgs(42, 91).WillReturnRows(cols).RowsWillBeClosed()
	info, err := r.GetTableDDLInfo(t.Context(), "T")
	require.NoError(t, err)
	require.Len(t, info.Columns, 3)
	require.Equal(t, int64(12), *info.Columns[0].IdentityInfo.Last)
	require.Equal(t, int64(8), info.Columns[1].Length)
	require.Equal(t, int64(16), info.Columns[1].DataLength)
	require.Equal(t, "computed", info.Columns[2].Generated)
	require.Equal(t, "user_defined", info.Columns[2].TypeKind)
	require.Equal(t, int64(7), info.Columns[2].DateTimePrecision)
	*info.Columns[0].IdentityInfo.Last = 99
	*info.Columns[1].Default = "modified"
	seqs, err := r.GetSequences(t.Context())
	require.NoError(t, err)
	require.Len(t, seqs, 2)
	require.Equal(t, int64(12), *seqs[0].IdentityInfo.Last)
	require.Equal(t, int64(3), seqs[0].IdentityInfo.Increment)
	require.Nil(t, seqs[1].IdentityInfo)
	require.Contains(t, seqs[1].Unsupported, "BIGINT")
	r.RestrictSQLServerMySQLScope([]string{"T"})
	info, err = r.GetTableDDLInfo(t.Context(), "T")
	require.NoError(t, err)
	require.Equal(t, "(N'Abc')", *info.Columns[1].Default)
	mock.ExpectQuery(`FROM sys.extended_properties.*ep.major_id IN \(@p1\)`).WithArgs(42).
		WillReturnRows(sqlmock.NewRows([]string{"id", "column", "comment"}).AddRow(42, "", "table").AddRow(42, "label", "标签"))
	comments, err := r.GetComments(t.Context())
	require.NoError(t, err)
	require.Len(t, comments, 2)
	comments[1].ColumnName = "x"
	comments, err = r.GetComments(t.Context())
	require.NoError(t, err)
	require.Equal(t, "label", comments[1].ColumnName)
	// A subsequent task must not reuse the previous catalog.
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T").WillReturnRows(mysqlSourceTables().AddRow("T", "dbo", 14, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T"}))
	mock.ExpectQuery(`FROM sys.columns c`).WithArgs(14).WillReturnRows(mysqlSourceColumns())
	_, err = r.GetTableDDLInfo(t.Context(), "T")
	require.ErrorContains(t, err, "无权读取列元数据")
}

func TestSQLServerMySQLScopedIndexesAndForeignKeys(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T").WillReturnRows(mysqlSourceTables().AddRow("T", "biz", 42, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T"}))
	indices := sqlmock.NewRows([]string{"id", "name", "primary", "unique", "kind", "filter", "disabled", "hypothetical", "ignoreDupKey", "col", "ord", "include", "desc", "locality", "predicate"}).
		AddRow(42, "PK_T", true, true, 1, false, false, false, false, "Id", 1, false, false, "global", nil).
		AddRow(42, "uq", false, true, 2, false, false, false, false, "Payload", 0, true, false, "global", nil).
		AddRow(42, "uq", false, true, 2, false, false, false, false, "A, B", 1, false, true, "global", nil).
		AddRow(42, "uq", false, true, 2, false, false, false, false, "Id", 2, false, false, "global", nil).
		AddRow(42, "filter", false, true, 2, true, false, false, false, "B", 1, false, false, "global", "([B] IS NOT NULL)").
		AddRow(42, "xml", false, false, 3, false, false, false, false, nil, nil, nil, nil, "global", nil)
	mock.ExpectQuery(`FROM sys.indexes i.*WHERE i.object_id IN \(@p1\).*ORDER BY i.object_id,i.index_id,ic.key_ordinal`).WithArgs(42).WillReturnRows(indices).RowsWillBeClosed()
	keys, err := r.GetPrimaryKeys(t.Context())
	require.NoError(t, err)
	require.Len(t, keys, 1)
	keys[0].Columns[0] = "mutated"
	pk, err := r.GetPrimaryKey(t.Context(), "T")
	require.NoError(t, err)
	require.Equal(t, []string{"Id"}, pk)
	indexes, err := r.GetIndexes(t.Context())
	require.NoError(t, err)
	require.Len(t, indexes, 3)
	require.Equal(t, []string{"A, B", "Id"}, indexes[0].Columns)
	require.Equal(t, []bool{true, false}, indexes[0].Descending)
	require.Equal(t, []string{"Payload"}, indexes[0].SQLServerIncludedColumns)
	require.Empty(t, indexes[0].Unsupported)
	require.Contains(t, indexes[1].Unsupported, "过滤")
	require.Equal(t, "WHERE ([B] IS NOT NULL)", indexes[1].Definition)
	require.NotEmpty(t, indexes[2].Unsupported)
	fks := sqlmock.NewRows([]string{"id", "table", "fk", "col", "schema", "ref", "refcol", "delete", "update", "disabled", "untrusted", "notForReplication", "ord"}).
		AddRow(10, "Outside", "inbound", "x", "biz", "T", "Id", "NO_ACTION", "SET_NULL", false, false, false, 1).
		AddRow(11, "T", "outgoing", "Id", "dbo", "P", "a", "CASCADE", "NO_ACTION", false, false, false, 1).
		AddRow(11, "T", "outgoing", "B", "dbo", "P", "b", "CASCADE", "NO_ACTION", false, false, false, 2).
		AddRow(12, "T", "bad", "Id", "biz", "Q", "x", "SET_DEFAULT", "NO_ACTION", false, false, false, 1).
		AddRow(13, "T", "untrusted", "Id", "biz", "Q", "x", "NO_ACTION", "NO_ACTION", false, true, false, 1)
	mock.ExpectQuery(`FROM sys.foreign_keys.*f.parent_object_id IN \(@p1\) OR f.referenced_object_id IN \(@p1\)`).WithArgs(42).WillReturnRows(fks)
	got, err := r.GetForeignKeys(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.Equal(t, "Outside", got[0].TableName)
	require.Equal(t, "SET NULL", got[0].OnUpdate)
	require.Equal(t, []string{"Id", "B"}, got[1].Columns)
	require.Equal(t, []string{"a", "b"}, got[1].RefColumns)
	require.NotEmpty(t, got[2].Unsupported)
	require.NotEmpty(t, got[3].Unsupported)
	got[1].RefColumns[0] = "mutated"
	got, err = r.GetForeignKeys(t.Context())
	require.NoError(t, err)
	require.Equal(t, "a", got[1].RefColumns[0])
}

func TestSQLServerMySQLSingleCursorPreservesRawValuesAndQuotedIdentity(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T]x").WillReturnRows(mysqlSourceTables().AddRow("T]x", "Biz]", 42, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T]x"}))
	stamp := time.Date(2024, 3, 14, 15, 9, 26, 123456700, time.UTC)
	query := regexp.QuoteMeta("SELECT * FROM [Biz]]].[T]]x]") + "$"
	for _, stream := range []func(string, func([]string, []string, [][]any) error) error{
		func(name string, f func([]string, []string, [][]any) error) error {
			return r.StreamSQLServerMySQLRows(t.Context(), name, 2, f)
		},
		func(name string, f func([]string, []string, [][]any) error) error {
			return r.StreamPartitionRows(t.Context(), name, 2, f)
		},
	} {
		rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("Txt").OfType("nvarchar", ""), sqlmock.NewColumn("Payload").OfType("varbinary", []byte{}), sqlmock.NewColumn("At").OfType("datetime2", time.Time{})).
			AddRow("a\x00b", []byte{0, 0xff}, stamp).AddRow("", []byte{}, nil).AddRow(nil, nil, nil)
		mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()
		var batches [][][]any
		err := stream("T]x", func(cols, types []string, batch [][]any) error {
			require.Equal(t, []string{"Txt", "Payload", "At"}, cols)
			require.Equal(t, []string{"NVARCHAR", "VARBINARY", "DATETIME2"}, types)
			batches = append(batches, batch)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, [][][]any{{{"a\x00b", []byte{0, 255}, stamp}, {"", []byte{}, nil}}, {{nil, nil, nil}}}, batches)
	}
	mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2)).RowsWillBeClosed()
	failed := errors.New("write failed")
	require.ErrorIs(t, r.StreamSQLServerMySQLRows(t.Context(), "T]x", 1, func([]string, []string, [][]any) error { return failed }), failed)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT_BIG(*) FROM [Biz]]].[T]]x]")).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	n, err := r.CountRows(t.Context(), "T]x")
	require.NoError(t, err)
	require.Equal(t, int64(3), n)
}

func TestSQLServerMySQLTemporalValuesUseOneTargetedProbe(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T", "NoTime").WillReturnRows(mysqlSourceTables().AddRow("T", "biz", 42, false).AddRow("NoTime", "dbo", 43, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T", "NoTime"}))
	cols := mysqlSourceColumns().
		AddRow(42, "At]", "datetime2", 8, 8, 27, 7, true, 1, nil, false, false, false, nil, nil, nil).
		AddRow(42, "TZ", "datetimeoffset", 10, 10, 34, 7, true, 2, nil, false, false, false, nil, nil, nil).
		AddRow(42, "Clock", "time", 5, 5, 16, 6, true, 3, nil, false, false, false, nil, nil, nil).
		AddRow(43, "id", "int", 4, 4, 10, 0, false, 1, nil, false, false, false, nil, nil, nil)
	mock.ExpectQuery("FROM sys.columns c").WithArgs(42, 43).WillReturnRows(cols)
	require.NoError(t, r.ValidateSQLServerMySQLValues(t.Context(), "NoTime", nil))
	query := `SELECT TOP \(1\) CASE .* FROM \[biz\]\.\[T\] WHERE ` + regexp.QuoteMeta("YEAR([At]]]) < 1000 OR DATEPART(nanosecond,[At]]]) % 1000 <> 0 OR [TZ] IS NOT NULL OR DATEPART(nanosecond,[Clock]) % 1000000 <> 0")
	p := map[string]int64{"Clock": 3}
	mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"issue"}))
	require.NoError(t, r.ValidateSQLServerMySQLValues(t.Context(), "T", p))
	for i, reason := range []string{"早于 1000 年", "精度 6", "时区偏移", "精度 3"} {
		mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"issue"}).AddRow(i + 1))
		require.ErrorContains(t, r.ValidateSQLServerMySQLValues(t.Context(), "T", p), reason)
	}
}

func TestSQLServerMySQLViewsUseRequestedRawDefinitions(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	views, err := r.SQLServerMySQLViews(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, views)
	def := "CREATE VIEW [biz].[V] AS SELECT N'UpperCase' AS [Label]"
	mock.ExpectQuery(`FROM sys.views v.*v.name IN \(@p1,@p2,@p3\)`).WithArgs("V", "Dup", "Secret").
		WillReturnRows(sqlmock.NewRows([]string{"name", "definition"}).AddRow("Dup", "one").AddRow("Dup", "two").AddRow("V", def).AddRow("Secret", nil))
	views, err = r.SQLServerMySQLViews(t.Context(), []string{"V", "Dup", "Secret"})
	require.NoError(t, err)
	require.Len(t, views, 3)
	require.Equal(t, def, views[0].Definition)
	require.Contains(t, views[1].Unsupported, "不唯一")
	require.Contains(t, views[2].Unsupported, "不可读取")
}

func TestSQLServerMySQLPartitionUsesBoundObjectAndFreshNativeMetadata(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("P", "Plain").
		WillReturnRows(mysqlSourceTables().AddRow("P", "Archive", 42, true).AddRow("Plain", "dbo", 17, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"P", "Plain"}))
	ordinary, err := r.NonPartitionedTables(t.Context(), []string{"P", "Plain"})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"Plain": true}, ordinary)
	spec, err := r.PartitionMetadata(t.Context(), "Plain")
	require.NoError(t, err)
	require.Nil(t, spec)
	r.RestrictSQLServerMySQLScope([]string{"P"})
	for _, bound := range []string{"10", "11"} {
		mock.ExpectQuery(`SELECT pf.name,pf.boundary_value_on_right.*WHERE i.object_id=@p1`).WithArgs(42).
			WillReturnRows(sqlmock.NewRows([]string{"function", "right", "fanout", "column", "type", "collation"}).AddRow("PF", true, 2, "Key", "int", nil))
		mock.ExpectQuery(`SELECT rv.boundary_id,CONVERT`).WithArgs("PF").
			WillReturnRows(sqlmock.NewRows([]string{"ordinal", "kind", "bound"}).AddRow(1, "int", bound))
		spec, err = r.PartitionMetadata(t.Context(), "P")
		require.NoError(t, err)
		require.Equal(t, "Archive", spec.Partitions[0].Schema)
		require.Equal(t, bound, spec.Partitions[0].Upper[0].Text)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT $PARTITION.[PF]([Key]),COUNT_BIG(*) FROM [Archive].[P] GROUP BY $PARTITION.[PF]([Key])")).
		WillReturnRows(sqlmock.NewRows([]string{"partition", "count"}).AddRow(2, 9))
	counts, err := r.CountPartitionRows(t.Context(), "P", spec)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"1": 0, "2": 9}, counts)
	mock.ExpectQuery(`SELECT pf.name,pf.boundary_value_on_right`).WithArgs(42).
		WillReturnRows(sqlmock.NewRows([]string{"function", "right", "fanout", "column", "type", "collation"}))
	_, err = r.PartitionMetadata(t.Context(), "P")
	require.ErrorContains(t, err, "已变化")
}

func TestSQLServerMySQLPartialCatalogFailureDoesNotPublishStaleColumns(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T").WillReturnRows(mysqlSourceTables().AddRow("T", "dbo", 9, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T"}))
	failed := errors.New("catalog failed")
	mock.ExpectQuery("FROM sys.columns c").WithArgs(9).WillReturnRows(mysqlSourceColumns().
		AddRow(9, "old", "int", 4, 4, 10, 0, false, 1, nil, false, false, false, nil, nil, nil).
		AddRow(9, "old2", "int", 4, 4, 10, 0, false, 2, nil, false, false, false, nil, nil, nil).
		RowError(1, failed)).RowsWillBeClosed()
	_, err := r.GetTableDDLInfo(t.Context(), "T")
	require.ErrorIs(t, err, failed)
	mock.ExpectQuery("FROM sys.columns c").WithArgs(9).WillReturnRows(mysqlSourceColumns().
		AddRow(9, "current", "int", 4, 4, 10, 0, false, 1, nil, false, false, false, nil, nil, nil))
	got, err := r.GetTableDDLInfo(t.Context(), "T")
	require.NoError(t, err)
	require.Len(t, got.Columns, 1)
	require.Equal(t, "current", got.Columns[0].Name)
}

func TestSQLServerMySQLChecksReadOnlyRunnableTableIDsInBatches(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	_, err := r.SQLServerMySQLChecks(t.Context())
	require.ErrorContains(t, err, "迁移表范围")
	var names []string
	first := mysqlSourceTables()
	for i := range 200 {
		name := fmt.Sprintf("T%d", i)
		names = append(names, name)
		first.AddRow(name, "biz", i+1, false)
	}
	names = append(names, "Last", "Blocked")
	mock.ExpectQuery(`sys.partition_schemes.*t.name IN \(@p1,.*,@p200\)`).WillReturnRows(first).RowsWillBeClosed()
	mock.ExpectQuery(`t.name IN \(@p1,@p2\)`).WithArgs("Last", "Blocked").
		WillReturnRows(mysqlSourceTables().AddRow("Last", "biz", 201, false).AddRow("Blocked", "dbo", 202, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), names))
	r.RestrictSQLServerMySQLScope(names[:201])

	const raw = "([Label]<>N'KeepCase' AND [Amount]>(0))"
	columns := []string{"table", "name", "definition", "disabled", "untrusted"}
	mock.ExpectQuery(`FROM sys.check_constraints cc WHERE cc.parent_object_id IN \(@p1,.*,@p200\)`).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(1, "CK_Label", raw, false, false)).RowsWillBeClosed()
	mock.ExpectQuery(`FROM sys.check_constraints cc WHERE cc.parent_object_id IN \(@p1\)`).WithArgs(201).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(201, "CK_Old", "([X]>(0))", true, false).AddRow(201, "CK_Private", nil, false, false)).RowsWillBeClosed()
	checks, err := r.SQLServerMySQLChecks(t.Context())
	require.NoError(t, err)
	require.Len(t, checks, 3)
	require.Equal(t, "T0", checks[0].TableName)
	require.Equal(t, "CK_Label", checks[0].Name)
	require.Equal(t, raw, checks[0].Definition)
	require.Contains(t, checks[0].Unsupported, "手工适配")
	require.Equal(t, "Last", checks[1].TableName)
	require.Contains(t, checks[1].Unsupported, "禁用")
	require.Contains(t, checks[2].Unsupported, "不可读取")

	checks[0].Definition = "edited"
	r.RestrictSQLServerMySQLScope([]string{"T0"})
	checks, err = r.SQLServerMySQLChecks(t.Context())
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.Equal(t, raw, checks[0].Definition)
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), nil))
	checks, err = r.SQLServerMySQLChecks(t.Context())
	require.NoError(t, err)
	require.Empty(t, checks)
}

func TestSQLServerMySQLFrozenProjectionAndWideRows(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	mock.ExpectQuery("sys.partition_schemes").WithArgs("T").WillReturnRows(mysqlSourceTables().AddRow("T", "finance", 42, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"T"}))
	mock.ExpectQuery("FROM sys.columns c").WithArgs(42).WillReturnRows(mysqlSourceColumns().
		AddRow(42, "Lo]b", "varbinary", -1, -1, 0, 0, true, 1, nil, false, false, false, nil, nil, nil).
		AddRow(42, "Value", "decimal", 9, 9, 18, 4, true, 2, nil, false, false, false, nil, nil, nil))
	probe := regexp.QuoteMeta("ROUND([Value],2,1) <> [Value]")
	mock.ExpectQuery(probe).WillReturnRows(sqlmock.NewRows([]string{"issue"}).AddRow(1))
	require.ErrorContains(t, r.ValidateSQLServerMySQLValues(t.Context(), "T", map[string]int64{"Value": 2}), "目标精度 2")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT [Lo]]b],[Value] FROM [finance].[T]")).WillReturnRows(
		sqlmock.NewRows([]string{"Lo]b", "Value"}).AddRow(make([]byte, 8<<20), "1.00").AddRow(nil, "2.00"))
	var sizes []int
	require.NoError(t, r.StreamSQLServerMySQLRows(t.Context(), "T", 1000, func(_, _ []string, rows [][]any) error {
		sizes = append(sizes, len(rows))
		return nil
	}))
	require.Equal(t, []int{1, 1}, sizes)
	mock.ExpectQuery("SELECT DISTINCT name FROM sys.views").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("V"))
	names, err := r.ListViewNames(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"V"}, names)
}
