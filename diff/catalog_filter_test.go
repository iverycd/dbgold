package diff

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func catalogFilterFixture(t testing.TB) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock
}

func dmColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "COLUMN_NAME", "DATA_TYPE", "COLUMN_ID", "CHAR_LENGTH", "DATA_LENGTH",
		"DATA_PRECISION", "DATA_SCALE", "CHAR_USED", "NULLABLE", "DATA_DEFAULT"})
}

func dmFlagRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"ID", "NAME", "IDENTITY", "INFO1"})
}

func TestSchemaCompareDamengScopedCatalog(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	const table = "MiX'ed"
	mock.ExpectQuery("SELECT ID,NAME FROM SYS.SYSOBJECTS").WithArgs("APP").
		WillReturnRows(sqlmock.NewRows([]string{"ID", "NAME"}).AddRow(1, "APP"))
	mock.ExpectQuery("SELECT CAST\\(SF_GET_UNICODE_FLAG").WillReturnRows(sqlmock.NewRows([]string{"CHARSET", "CASE"}).AddRow("1", "1"))
	mock.ExpectQuery("FROM V\\$RLOG").WillReturnRows(sqlmock.NewRows([]string{"ID"}).AddRow("7"))
	mock.ExpectQuery("FROM V\\$DM_INI").WillReturnRows(sqlmock.NewRows([]string{"NAME", "VALUE"}))
	mock.ExpectQuery("FROM ALL_OBJECTS WHERE OWNER=").WithArgs("APP").
		WillReturnRows(sqlmock.NewRows([]string{"NAME", "KIND", "ID"}).AddRow("PARENT", "TABLE", 3).AddRow(table, "TABLE", 42).AddRow("View", "VIEW", 9))
	expect := func(query string, rows *sqlmock.Rows) {
		mock.ExpectQuery(regexp.QuoteMeta(query)).WithArgs("APP", table).WillReturnRows(rows).RowsWillBeClosed()
	}
	expect("FROM ALL_TABLES WHERE OWNER=? AND TEMPORARY='Y' AND TABLE_NAME IN (?)", sqlmock.NewRows([]string{"name"}))
	expect("FROM ALL_PART_TABLES WHERE OWNER=? AND TABLE_NAME IN (?)", sqlmock.NewRows([]string{"name"}))
	expect("FROM ALL_TAB_COLUMNS c WHERE c.OWNER=? AND c.TABLE_NAME IN (?)", dmColumnRows().
		AddRow(table, "Derived", "INT", 5, nil, 4, 10, 0, nil, "Y", "  Id+1  ").
		AddRow(table, "Title", "VARCHAR2", 3, 40, 160, nil, nil, "C", "Y", " 'Name' ").
		AddRow(table, "Id", "INT", 1, nil, 4, 10, 0, nil, "N", nil))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE sc.ID IN (?)")).WithArgs(42).
		WillReturnRows(dmFlagRows().AddRow(42, "Title", 0, 0).AddRow(42, "Id", 1, 0).AddRow(42, "Derived", 0, 3))
	mock.ExpectQuery("SELECT CAST\\(IDENT_SEED").WithArgs(`"APP"."MiX'ed"`, `"APP"."MiX'ed"`).
		WillReturnRows(sqlmock.NewRows([]string{"seed", "step"}).AddRow("10", "3"))
	expect("FROM SYS.SYSTABLECOMMENTS WHERE SCHNAME=? AND COMMENT$ IS NOT NULL AND TVNAME IN (?)",
		sqlmock.NewRows([]string{"TABLE", "COMMENT"}).AddRow(table, "Table comment"))
	expect("FROM SYS.SYSCOLUMNCOMMENTS WHERE SCHNAME=? AND COMMENT$ IS NOT NULL AND TVNAME IN (?)",
		sqlmock.NewRows([]string{"TABLE", "COLUMN", "COMMENT"}).AddRow(table, "Title", "Column comment"))
	expect("AND k.TABLE_NAME IN (?) ORDER BY k.TABLE_NAME,k.CONSTRAINT_NAME,kc.POSITION",
		sqlmock.NewRows([]string{"TABLE", "NAME", "KIND", "INDEX", "STATUS", "VALIDATED", "DEF", "COL", "REFOWNER", "REFTABLE", "REFCOL", "RULE"}).
			AddRow(table, "FK", "R", nil, "ENABLED", "VALIDATED", nil, "Id", "APP", "PARENT", "ID", "CASCADE").
			AddRow(table, "CONS134218813", "P", "PK_IX", "ENABLED", "VALIDATED", nil, "Id", nil, nil, nil, nil))
	expect("AND t.NAME IN (?)", sqlmock.NewRows([]string{"ID", "NAME", "TABLE"}).
		AddRow(33554432, "INDEX33554432", table).
		AddRow(134218813, "CONS134218813", table))
	expect("FROM ALL_INDEXES WHERE TABLE_OWNER=? AND TABLE_NAME IN (?)",
		sqlmock.NewRows([]string{"TABLE", "NAME", "OWNER", "UNIQUE", "STATUS", "TYPE"}).
			AddRow(table, "INDEX33554432", "APP", "UNIQUE", "VALID", "NORMAL").
			AddRow(table, "IX", "APP", "NONUNIQUE", "VALID", "NORMAL").
			AddRow(table, "PK_IX", "APP", "UNIQUE", "VALID", "NORMAL"))
	expect("FROM ALL_IND_COLUMNS WHERE TABLE_OWNER=? AND TABLE_NAME IN (?)",
		sqlmock.NewRows([]string{"TABLE", "NAME", "OWNER", "COL", "DESCEND"}).AddRow(table, "IX", "APP", "Title", "DESC"))

	c, err := ReadCatalog(t.Context(), db, "dameng", "APP", []string{table, table, "MISSING"})
	require.NoError(t, err)
	require.Len(t, c.Tables, 1)
	require.Equal(t, "TABLE", c.Occupied["PARENT"])
	require.Equal(t, "VIEW", c.Occupied["View"])
	got := c.Tables[table]
	require.NotNil(t, got)
	require.Equal(t, "Table comment", got.Comment)
	require.Len(t, got.Columns, 3)
	require.Equal(t, "auto_increment", got.Columns[0].Extra)
	require.NotNil(t, got.Columns[0].IdentityInfo)
	require.Equal(t, int64(10), got.Columns[0].IdentityInfo.Seed)
	require.Equal(t, int64(3), got.Columns[0].IdentityInfo.Increment)
	require.Nil(t, got.Columns[0].IdentityInfo.Last)
	require.Equal(t, "VARCHAR2(40 CHAR)", got.Columns[1].FormattedType)
	require.Equal(t, "Column comment", got.Columns[1].Comment)
	require.Equal(t, "'Name'", *got.Columns[1].Default)
	require.Equal(t, "Id+1", got.Columns[2].Generated)
	require.Nil(t, got.Columns[2].Default)
	require.Equal(t, "PARENT", got.Keys[0].RefTable)
	require.Equal(t, []string{"ID"}, got.Keys[0].RefColumns)
	require.False(t, got.Keys[0].GeneratedName)
	require.True(t, got.Keys[1].GeneratedName)
	require.Len(t, got.Indexes, 1)
	require.Equal(t, []bool{true}, got.Indexes[0].Descending)
}

func TestSchemaCompareDamengGeneratedNamesRequireNativeProof(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	keys := map[dmObjectID]*Key{
		{"T", "CONS134217728"}: {},
		{"T", "CONS134217729"}: {},
		{"T", "CONS134217730"}: {},
		{"T", "CONS150994944"}: {},
		{"T", "cons134217731"}: {},
	}
	mock.ExpectQuery(`i.SUBTYPE\$='CONS' AND i.ID BETWEEN 134217728 AND 150994943.*AND t.NAME IN \(\?\)`).
		WithArgs("APP", "T").WillReturnRows(sqlmock.NewRows([]string{"ID", "NAME", "TABLE"}).
		AddRow(134217728, "CONS134217728", "T").
		AddRow(134217732, "CONS134217729", "T").
		AddRow(134217730, "CONS134217730", "Another").
		AddRow(150994944, "CONS150994944", "T").
		AddRow(134217731, "cons134217731", "T").
		AddRow(33554433, "INDEX33554434", "T"))
	indexes := map[dmObjectID]bool{}
	require.NoError(t, readDamengGeneratedNames(t.Context(), db, "APP", catalogFilter{"T"}, keys, indexes))
	for id, key := range keys {
		require.Equal(t, id.name == "CONS134217728", key.GeneratedName, id.name)
	}
	require.Empty(t, indexes)
}

func TestSchemaCompareDamengUnverifiedGeneratedColumn(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	c := Catalog{Namespace: "ABC", Tables: map[string]*Table{"T": {Name: "T", Identity: "24"}}}
	mock.ExpectQuery(`FROM ALL_TAB_COLUMNS c WHERE c.OWNER=\?$`).WithArgs("ABC").WillReturnRows(dmColumnRows().
		AddRow("T", "Amount", "INT", 1, nil, 4, nil, nil, nil, "Y", "1+1").
		AddRow("T", "Generated", "INT", 2, nil, 4, nil, nil, nil, "Y", nil).
		AddRow("V", "Amount", "INT", 1, nil, 4, nil, nil, nil, "N", "23"))
	mock.ExpectQuery(`WHERE sc.ID IN \(\?\)`).WithArgs(24).WillReturnRows(dmFlagRows().
		AddRow(24, "AMOUNT", 0, 1).AddRow(24, "Generated", 0, 1))
	require.NoError(t, readDamengColumns(t.Context(), db, &c, nil))
	require.Len(t, c.Tables["T"].Columns, 2)
	for _, col := range c.Tables["T"].Columns {
		require.Nil(t, col.Default)
		require.NotEmpty(t, col.Unsupported)
	}
}

func TestSchemaCompareMySQLScopedCatalog(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	const schema = "Sales"
	mock.ExpectQuery("FROM information_schema.SCHEMATA").WithArgs(schema).
		WillReturnRows(sqlmock.NewRows([]string{"host", "port", "server", "version", "case", "mode", "charset", "collation", "page_size"}).
			AddRow("localhost", 3306, 9, "8.0.36", 0, "", "utf8mb4", "utf8mb4_bin", 16384))
	mock.ExpectQuery("SELECT TABLE_NAME,TABLE_TYPE FROM information_schema.TABLES").WithArgs(schema, schema).
		WillReturnRows(sqlmock.NewRows([]string{"name", "kind"}).AddRow("Child", "BASE TABLE").AddRow("child", "BASE TABLE"))
	expect := func(query string, rows *sqlmock.Rows) {
		mock.ExpectQuery(query).WithArgs(schema, schema, "Child").WillReturnRows(rows).RowsWillBeClosed()
	}
	expect(`FROM information_schema.TABLES t .* AND BINARY t.TABLE_NAME IN \(\?\)`,
		sqlmock.NewRows([]string{"table", "engine", "created", "options", "comment", "collation", "charset", "row_format"}).
			AddRow("Child", "InnoDB", "now", "", "Prices", "utf8mb4_bin", "utf8mb4", "Dynamic"))
	expect(`FROM information_schema.COLUMNS .* AND BINARY TABLE_NAME IN \(\?\) ORDER BY`,
		sqlmock.NewRows([]string{"table", "col", "type", "fulltype", "pos", "len", "prec", "scale", "timeprec", "null", "default", "extra", "generated", "comment", "charset", "collation"}).
			AddRow("Child", "Id", "int", "int", 1, nil, 10, nil, nil, "NO", nil, "auto_increment", nil, "code", nil, nil))
	mock.ExpectQuery("SELECT COUNT.*STATISTICS").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	expect(`FROM information_schema.STATISTICS .* AND BINARY TABLE_NAME IN \(\?\) ORDER BY`,
		sqlmock.NewRows([]string{"table", "index", "col", "nonunique", "prefix", "method", "direction", "visible"}).
			AddRow("Child", "PRIMARY", "Id", 0, nil, "BTREE", "A", "YES"))
	mock.ExpectQuery(mysqlConstraintInventory).WithArgs(schema, schema).WillReturnRows(mysqlConstraintInventoryRows().
		AddRow("Child", "Duplicate", "CHECK").AddRow("Child", "Owner", "FOREIGN KEY").AddRow("child", "Duplicate", "CHECK").AddRow("child", "Other", "CHECK"))
	expect(mysqlConstraintRules+` AND BINARY TABLE_NAME IN \(\?\)`, mysqlConstraintRuleRows().AddRow("Child", "Owner", "CASCADE", "CASCADE"))
	expect(`FROM information_schema.KEY_COLUMN_USAGE .* AND BINARY TABLE_NAME IN \(\?\) ORDER BY`,
		mysqlConstraintColumnRows().AddRow("Child", "Owner", "Id", schema, "Parent", "ParentID", 1))
	mock.ExpectQuery(mysqlCheckDefinitions+` AND BINARY CONSTRAINT_NAME IN \(\?\)`).WithArgs(schema, schema, "Duplicate").
		WillReturnRows(mysqlCheckRows().AddRow("Duplicate", "Id>0"))
	c, err := ReadCatalog(t.Context(), db, "mysql", schema, []string{"Child"})
	require.NoError(t, err)
	require.Equal(t, 16384, c.MySQLPageSize)
	require.Equal(t, "Dynamic", c.Tables["Child"].MySQLRowFormat)
	require.Len(t, c.Tables, 1)
	require.Equal(t, "BASE TABLE", c.Occupied["child"])
	child := c.Tables["Child"]
	require.Equal(t, "Prices", child.Comment)
	require.Equal(t, "code", child.Columns[0].Comment)
	require.Len(t, child.Keys, 3)
	require.Equal(t, "primary", child.Keys[0].Kind)
	require.Empty(t, child.Keys[1].Definition)
	require.Contains(t, child.Keys[1].Unsupported, "不可见")
	require.Equal(t, []string{"ParentID"}, child.Keys[2].RefColumns)
}

func TestSchemaCompareMySQLConstraintInventorySharedWithParents(t *testing.T) {
	db, mock, inventory := mysqlConstraintFixture(t)
	inventory.mysql = &mySQLConstraintInventory{}
	inventory.Tables["Parent"] = &Table{Name: "Parent"}
	mock.ExpectQuery(mysqlConstraintInventory).WithArgs(inventory.Namespace, inventory.Namespace).
		WillReturnRows(mysqlConstraintInventoryRows().
			AddRow("Child", "ChildCheck", "CHECK").
			AddRow("Parent", "ParentCheck", "CHECK").
			AddRow("Other", "OtherFK", "FOREIGN KEY"))
	for _, name := range []string{"Child", "Parent"} {
		subset := inventory.subset([]string{name})
		mock.ExpectQuery(mysqlCheckDefinitions+` AND BINARY CONSTRAINT_NAME IN \(\?\)`).
			WithArgs(inventory.Namespace, inventory.Namespace, name+"Check").
			WillReturnRows(mysqlCheckRows().AddRow(name+"Check", "Id > 0"))
		require.NoError(t, readMySQLForeignKeys(t.Context(), db, &subset, true))
		require.Len(t, subset.Tables[name].Keys, 1)
		require.Equal(t, "Id > 0", subset.Tables[name].Keys[0].Definition)
	}
	var observed []string
	require.NoError(t, inventory.eachMySQLConstraint(t.Context(), db, func(table, name, kind string) {
		if kind == "FOREIGN KEY" {
			observed = append(observed, table+"."+name)
		}
	}))
	require.Equal(t, []string{"Other.OtherFK"}, observed)
}

func TestSchemaComparePGGroupsExternalParents(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	c := Catalog{Namespace: "Business", Tables: map[string]*Table{"Child": {Name: "Child", Identity: "11"}}, Occupied: map[string]string{"Child": "r"}, pg: pgCatalog{name: "pg_catalog"}}
	expect := func(query, alias string, rows *sqlmock.Rows) {
		mock.ExpectQuery(query+".*"+regexp.QuoteMeta(alias+".relname::text=ANY($2::text[])")).
			WithArgs(c.Namespace, pq.Array([]string{"Child"})).WillReturnRows(rows)
	}
	expect("SELECT co.relname,co.relkind", "co", sqlmock.NewRows([]string{"name", "kind", "oid", "comment", "persistence", "inherits", "partition", "security", "options"}).
		AddRow("Child", "r", "11", "child", "p", false, false, false, ""))
	expect("SELECT co.relname,a.attnum", "co", sqlmock.NewRows([]string{"table", "ord", "name", "typ", "kind", "namespace", "mod", "nullable", "default", "identity", "generated", "comment", "formatted", "collation", "owned"}).
		AddRow("Child", 2, "Pid", "int4", "b", "pg_catalog", -1, false, nil, "", "", "", "integer", "", false))
	expect("SELECT t.relname,ixr.relname", "t", sqlmock.NewRows([]string{"empty"}))
	expect("SELECT t.relname,cn.conname", "t", sqlmock.NewRows([]string{"table", "name", "kind", "local", "refs", "schema", "refTable", "id", "update", "delete", "match", "defer", "valid", "def"}).
		AddRow("Child", "A", "f", "{2}", "{4}", "Business", "Parent", "80", "a", "c", "s", false, true, "").
		AddRow("Child", "B", "f", "{2}", "{4}", "Other", "Parent", "81", "a", "c", "s", false, true, "").
		AddRow("Child", "C", "f", "{2}", "{3}", "Business", "Parent", "80", "a", "c", "s", false, true, ""))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE attrelid=ANY($1::oid[])")).WithArgs(pq.Array([]string{"80", "81"})).
		WillReturnRows(sqlmock.NewRows([]string{"id", "num", "col"}).AddRow("80", 4, "One").AddRow("81", 4, "Two").AddRow("80", 3, "Three"))
	require.NoError(t, readPGDetails(t.Context(), db, &c, true))
	require.Len(t, c.Tables, 1)
	keys := c.Tables["Child"].Keys
	require.Len(t, keys, 3)
	for i, want := range []string{"One", "Two", "Three"} {
		require.Equal(t, []string{want}, keys[i].RefColumns)
		require.Empty(t, keys[i].Unsupported)
	}
}

func TestSchemaCompareBatchBoundaryAndCancellation(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	names := make(catalogFilter, catalogBatchSize+1)
	args := []driver.Value{"Schema"}
	for i := range names {
		names[i] = fmt.Sprintf("T'%04d", i)
		if i < catalogBatchSize {
			args = append(args, names[i])
		}
	}
	query := "SELECT TABLE_NAME FROM ALL_TABLES WHERE OWNER=?"
	exec := func(ctx context.Context, f catalogFilter) error {
		return f.rows(ctx, db, "tables", query, "TABLE_NAME", "TABLE_NAME", func(*sql.Rows) error { return nil }, "Schema")
	}
	require.NoError(t, exec(t.Context(), catalogFilter{}))
	for _, cancelDuringRead := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		mock.ExpectQuery(regexp.QuoteMeta(query + " AND TABLE_NAME IN " + catalogPlaceholders(catalogBatchSize) + " ORDER BY TABLE_NAME")).
			WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"table"})).RowsWillBeClosed()
		if cancelDuringRead {
			ctx = context.WithValue(ctx, catalogObserverKey{}, func(e CatalogEvent) {
				if e.Done {
					cancel()
				}
			})
			require.ErrorIs(t, exec(ctx, names), context.Canceled)
		} else {
			mock.ExpectQuery(regexp.QuoteMeta(query+" AND TABLE_NAME IN (?) ORDER BY TABLE_NAME")).
				WithArgs("Schema", names[catalogBatchSize]).WillReturnRows(sqlmock.NewRows([]string{"table"})).RowsWillBeClosed()
			require.NoError(t, exec(ctx, names))
		}
		cancel()
	}
}

func TestSchemaCompareCatalogDetectsChangedTableDuringRead(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	c := Catalog{Namespace: "APP", Tables: map[string]*Table{"T": {Name: "T", Identity: "23"}}, Occupied: map[string]string{"T": "r"}, pg: pgCatalog{name: "pg_catalog"}}
	mock.ExpectQuery("SELECT co.relname,co.relkind").WillReturnRows(sqlmock.NewRows([]string{"name", "kind", "id", "comment", "persistence", "inherits", "partitioned", "security", "options"}).
		AddRow("T", "r", "24", "", "p", false, false, false, ""))
	require.ErrorContains(t, readPGDetails(t.Context(), db, &c, true), "已发生变化")
	mock.ExpectQuery("FROM information_schema.TABLES t").WillReturnRows(sqlmock.NewRows([]string{"name"}))
	require.ErrorContains(t, readMySQLDetails(t.Context(), db, &c, true), "表已消失")
	mock.ExpectQuery("FROM ALL_TAB_COLUMNS c WHERE c.OWNER=").WillReturnRows(dmColumnRows().
		AddRow("T", "A", "INT", 1, nil, 4, 10, 0, nil, "N", nil).
		AddRow("T", "B", "INT", 1, nil, 4, 10, 0, nil, "N", nil))
	require.ErrorContains(t, readDamengColumns(t.Context(), db, &c, nil), "列名或序号重复")
}

// The mock models query counts and local assembly only, not DM server latency.
func damengLargeColumnFixture(n int) (*sql.DB, sqlmock.Sqlmock, *Catalog, error) {
	db, mock, err := sqlmock.New()
	if err != nil {
		return nil, nil, nil, err
	}
	c := &Catalog{Namespace: "APP", Tables: make(map[string]*Table, n)}
	cols := dmColumnRows()
	for i := range n {
		name := fmt.Sprintf("T%05d", i)
		c.Tables[name] = &Table{Name: name, Identity: strconv.Itoa(i + 100)}
		cols.AddRow(name, "Amount", "DECIMAL", 4, nil, 8, 10, 2, nil, "Y", "0").AddRow(name, "Id", "INT", 1, nil, 4, 10, 0, nil, "N", nil)
	}
	mock.ExpectQuery(`FROM ALL_TAB_COLUMNS c WHERE c.OWNER=\?$`).WithArgs("APP").WillReturnRows(cols)
	for batch := range slices.Chunk(sortedNames(c.Tables), catalogBatchSize) {
		flags := dmFlagRows()
		var ids []driver.Value
		for _, name := range batch {
			id, _ := strconv.ParseInt(c.Tables[name].Identity, 10, 64)
			ids = append(ids, id)
			flags.AddRow(id, "Amount", 0, 0).AddRow(id, "Id", 1, 0)
		}
		mock.ExpectQuery(regexp.QuoteMeta("WHERE sc.ID IN " + catalogPlaceholders(len(ids)))).WithArgs(ids...).WillReturnRows(flags)
	}
	return db, mock, c, nil
}

func TestSchemaCompareDamengLargeSchemaQueryCount(t *testing.T) {
	db, mock, c, err := damengLargeColumnFixture(2001)
	require.NoError(t, err)
	defer db.Close()
	q := &countedConstraintReads{Queryer: db}
	require.NoError(t, readDamengColumns(t.Context(), q, c, nil))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, 6, q.queries)
	for _, table := range c.Tables {
		require.Len(t, table.Columns, 2)
		require.Equal(t, "auto_increment", table.Columns[0].Extra)
		require.Equal(t, "DECIMAL(10,2)", table.Columns[1].FormattedType)
	}
}

func BenchmarkDamengCatalogColumns2001(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		db, mock, c, err := damengLargeColumnFixture(2001)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err = readDamengColumns(b.Context(), db, c, nil); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err = mock.ExpectationsWereMet(); err != nil {
			b.Fatal(err)
		}
		_ = db.Close()
		b.StartTimer()
	}
}
