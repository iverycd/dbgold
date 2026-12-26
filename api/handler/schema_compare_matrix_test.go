package handler

import (
	"database/sql/driver"
	"regexp"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/diff"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestSchemaCompareApplyNewDirections(t *testing.T) {
	// Keep this list independent of the advertised pairs. Vastbase already
	// supported Dameng in both directions, but not a MySQL destination.
	pairs := []diff.Pair{
		{Source: "dameng", Target: "dameng"},
		{Source: "dameng", Target: "mysql"},
		{Source: "vastbase", Target: "mysql"},
	}
	for _, pg := range []string{"postgres", "gaussdb", "highgo", "gbase", "seabox", "kingbase"} {
		pairs = append(pairs,
			diff.Pair{Source: "dameng", Target: pg},
			diff.Pair{Source: pg, Target: "dameng"},
			diff.Pair{Source: pg, Target: "mysql"},
		)
	}
	require.Len(t, pairs, 21)
	for _, pair := range pairs {
		t.Run(pair.Source+"_to_"+pair.Target, func(t *testing.T) {
			require.True(t, diff.SupportsPair(pair.Source, pair.Target))
			testSchemaMatrixApply(t, pair)
		})
	}
}

func matrixName(product, name string) string {
	if product == "dameng" {
		return strings.ToUpper(name)
	}
	return name
}

type matrixTargetState struct {
	score, payments, index bool
}

func testSchemaMatrixApply(t *testing.T, pair diff.Pair) {
	ctx := t.Context()
	from, to := pair.Source, pair.Target
	srcName := func(name string) string { return matrixName(from, name) }
	dstName := func(name string) string { return matrixName(to, name) }
	column := func(name string) diff.Column {
		info := source.ColumnInfo{Name: srcName(name), DataType: "int4", FormattedType: "integer", IsNullable: true}
		if from == "dameng" {
			info.DataType, info.FormattedType = "INT", "INT"
		}
		return diff.Column{ColumnInfo: info}
	}
	src := diff.Catalog{Product: from, Namespace: srcName("src"), Tables: map[string]*diff.Table{
		srcName("orders"): {Name: srcName("orders"), Columns: []diff.Column{column("id"), column("score")},
			Indexes: []diff.Key{{Kind: "index", Name: srcName("idx_score"), Columns: []string{srcName("score")}}}},
		srcName("payments"): {Name: srcName("payments"), Columns: []diff.Column{column("id")}},
	}}
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	// MySQL and compatible PG products discard their session after each
	// statement. Keep sqlmock's DSN alive between groups and the recheck.
	hold, err := db.Conn(ctx)
	require.NoError(t, err)
	defer hold.Close()
	initial := matrixTargetState{}
	withScore := matrixTargetState{score: true}
	withPayments := matrixTargetState{score: true, payments: true}
	withIndex := matrixTargetState{score: true, payments: true, index: true}
	readTable := func(table string, state matrixTargetState) diff.Catalog {
		t.Helper()
		expectMatrixCatalog(mock, to, table, state)
		c, err := diff.ReadCatalog(ctx, db, to, dstName("dst"), []string{dstName(table)})
		require.NoError(t, err)
		return c
	}
	read := func(state matrixTargetState) diff.Catalog {
		t.Helper()
		c := readTable("orders", state)
		if state.payments {
			name := dstName("payments")
			c.Tables[name] = readTable("payments", state).Tables[name]
		}
		return c
	}
	dst := read(initial)
	opts := diff.Options{Tables: []string{srcName("orders"), srcName("payments")}}
	changes, views := diff.BuildComparison(src, dst, opts)
	require.Len(t, views, 2)
	require.Len(t, changes, 4, "%+v", changes)
	numberSchemaExecutionOrder(changes)
	plan := &schemaComparePlan{Changes: changes}
	byKind := map[string]diff.Change{}
	for _, c := range changes {
		byKind[c.Kind] = c
	}
	create, add := byKind["table_missing"], byKind["column_missing"]
	index, extra := byKind["index"], byKind["column_extra"]
	for _, c := range []diff.Change{create, add, index} {
		require.Equal(t, diff.Applicable, c.Status, "%+v", c)
		require.Len(t, c.SQL, 1)
	}
	require.Equal(t, dstName("legacy"), extra.Object)
	require.Equal(t, diff.Manual, extra.Status)
	require.Empty(t, extra.SQL)
	require.Equal(t, []string{add.ID}, index.DependsOn)
	require.Less(t, add.ExecutionOrder, index.ExecutionOrder)
	for _, invalid := range [][]string{{index.ID}, {create.ID, extra.ID}} {
		_, err = selectSchemaChanges(plan, invalid)
		require.Error(t, err)
	}
	// Authorize two independent changes. The index is intentionally left
	// unchecked. Match the expected target SQL independently of plan.SQL.
	selected, err := selectSchemaChanges(plan, []string{create.ID, add.ID})
	require.NoError(t, err)
	require.Len(t, selected, 2)
	addSQL := `ALTER TABLE "dst"."orders" ADD COLUMN "score" integer`
	createSQL := `CREATE TABLE "dst"."payments" ( "id" integer )`
	indexSQL := `CREATE INDEX "idx_score" ON "dst"."orders" ("score")`
	switch to {
	case "dameng":
		addSQL = `ALTER TABLE "DST"."ORDERS" ADD COLUMN "SCORE" integer`
		createSQL = `CREATE TABLE "DST"."PAYMENTS" ( "ID" integer )`
		indexSQL = `CREATE INDEX "DST"."IDX_SCORE" ON "DST"."ORDERS" ("SCORE")`
	case "mysql":
		addSQL = "ALTER TABLE `dst`.`orders` ADD COLUMN `score` int NULL"
		createSQL = "CREATE TABLE `dst`.`payments` ( `id` int NULL ) ENGINE=InnoDB"
		if from == "dameng" {
			createSQL += " DEFAULT CHARSET=utf8mb4"
		} else {
			createSQL += " ROW_FORMAT=DYNAMIC"
		}
		indexSQL = "CREATE INDEX `idx_score` ON `dst`.`orders` (`score`)"
	}
	require.Equal(t, indexSQL, index.SQL[0])
	exec := func(query string) {
		mock.ExpectExec("^" + regexp.QuoteMeta(query) + "$").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	probe := func() {
		mock.ExpectQuery(regexp.QuoteMeta(`SELECT 'a\\b'`)).WillReturnRows(sqlmock.NewRows([]string{"probe"}).AddRow(`a\\b`))
	}
	beginPG := func() {
		mock.ExpectBegin()
		exec("SET LOCAL lock_timeout = '5s'")
		probe()
	}
	execution := &schemaExecutionOptions{foldNames: from != to}
	if execution.foldNames {
		// A concurrent writer creates Payments after the initial verification.
		// Only the per-group guard can catch it, including in a PG transaction.
		if to == "postgres" {
			beginPG()
		}
		expectMatrixInventory(mock, to, false, dstName("orders"), "Payments")
		if to == "postgres" {
			mock.ExpectRollback()
		}
		blocked := executeSchemaChanges(ctx, db, dst, []diff.Change{create}, execution)
		require.Len(t, blocked, 1)
		require.Equal(t, schemaFailed, blocked[0].Status)
		require.Contains(t, blocked[0].Error, "大小写冲突")
		require.NoError(t, mock.ExpectationsWereMet())
	}

	expectGroup := func(table, ddl string, before, after matrixTargetState) {
		if to == "postgres" {
			beginPG()
			if table == "orders" {
				exec(`LOCK TABLE "dst"."orders" IN ACCESS EXCLUSIVE MODE`)
			}
		}
		expectMatrixCatalog(mock, to, table, before)
		if to == "mysql" {
			exec("SET SESSION lock_wait_timeout=5")
			exec(schemaMySQLDDLSQLMode)
		} else if to != "postgres" && to != "dameng" {
			probe()
		}
		exec(ddl)
		if to == "postgres" {
			expectMatrixCatalog(mock, to, table, after)
			mock.ExpectCommit()
		} else if to != "dameng" {
			mock.ExpectClose()
		}
	}
	expectGroup("orders", addSQL, initial, withScore)
	expectGroup("payments", createSQL, withScore, withPayments)
	results := executeSchemaChanges(ctx, db, dst, selected, execution)
	require.Len(t, results, 2)
	for i, chosen := range []diff.Change{add, create} {
		require.Equal(t, chosen.ID, results[i].ID)
		require.Equal(t, schemaApplied, results[i].Status, "%+v", results)
	}

	// Re-read the simulated post-DDL definitions. The unselected index is
	// still pending but no longer depends on adding its column.
	updated := read(withPayments)
	next := &schemaComparePlan{Changes: diff.Build(src, updated, opts)}
	require.Len(t, next.Changes, 2, "%+v", next.Changes)
	remaining, err := selectSchemaChanges(next, []string{index.ID})
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Empty(t, remaining[0].DependsOn)
	require.Equal(t, index.SQL, remaining[0].SQL)
	require.Contains(t, next.Changes, extra)

	// The second authorization covers only the index. Read it back from
	// each product's index metadata before comparing the entire scope again.
	expectGroup("orders", indexSQL, withPayments, withIndex)
	results = executeSchemaChanges(ctx, db, updated, remaining, execution)
	require.Len(t, results, 1)
	require.Equal(t, index.ID, results[0].ID)
	require.Equal(t, schemaApplied, results[0].Status, "%+v", results)
	final := read(withIndex)
	indexes := final.Tables[dstName("orders")].Indexes
	require.Len(t, indexes, 1)
	require.Equal(t, dstName("idx_score"), indexes[0].Name)
	require.Equal(t, []string{dstName("score")}, indexes[0].Columns)
	require.Equal(t, []diff.Change{extra}, diff.Build(src, final, opts))
	mock.ExpectClose()
	mock.ExpectClose()
	require.NoError(t, hold.Close())
	require.NoError(t, db.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

func expectMatrixInventory(mock sqlmock.Sqlmock, product string, indexed bool, tables ...string) {
	ns := matrixName(product, "dst")
	rows := func(n int) *sqlmock.Rows { return sqlmock.NewRows(make([]string, n)) }
	query := func(fragment string, data *sqlmock.Rows, args ...driver.Value) {
		mock.ExpectQuery(regexp.QuoteMeta(fragment)).WithArgs(args...).WillReturnRows(data).RowsWillBeClosed()
	}
	switch product {
	case "mysql":
		query("SELECT @@hostname", rows(9).AddRow("localhost", 3306, 1, "8.0.36", 0, "", "utf8mb4", "utf8mb4_bin", 16384), ns)
		names := rows(2)
		for _, table := range tables {
			names.AddRow(table, "BASE TABLE")
		}
		query("SELECT TABLE_NAME,TABLE_TYPE", names, ns, ns)
	case "dameng":
		query("SELECT ID,NAME", rows(2).AddRow(1, ns), ns)
		query("SF_GET_UNICODE_FLAG", rows(2).AddRow("1", "1"))
		query("DB_MAGIC", rows(1).AddRow("1"))
		query("SELECT PARA_NAME", rows(2))
		names := rows(3)
		for i, table := range tables {
			names.AddRow(table, "TABLE", i+1)
		}
		if indexed {
			names.AddRow("IDX_SCORE", "INDEX", 33554433)
		}
		query("SELECT OBJECT_NAME,OBJECT_TYPE", names, ns)
	default:
		query("SELECT co.relname,a.attname", rows(2).AddRow("pg_class", "relname").AddRow("pg_attribute", "attname"), "pg_catalog")
		query("SELECT current_database", rows(7).AddRow("db", 1, 1, "localhost", 5432, product, 63), ns)
		query("SELECT name,setting", rows(2))
		names := rows(3)
		for i, table := range tables {
			names.AddRow(table, "r", i+1)
		}
		if indexed {
			names.AddRow("idx_score", "i", 3)
		}
		query("SELECT co.relname,co.relkind", names, ns)
	}
}

// Supply a scoped catalog for a single table to both the DDL guards and the
// independent recheck, including all occupied names in the namespace.
func expectMatrixCatalog(mock sqlmock.Sqlmock, product, table string, state matrixTargetState) {
	name := func(s string) string { return matrixName(product, s) }
	ns, tbl := name("dst"), name(table)
	rows := func(n int) *sqlmock.Rows { return sqlmock.NewRows(make([]string, n)) }
	query := func(fragment string, data *sqlmock.Rows, args ...driver.Value) {
		mock.ExpectQuery(regexp.QuoteMeta(fragment)).WithArgs(args...).WillReturnRows(data).RowsWillBeClosed()
	}
	tables := []string{name("orders")}
	if state.payments {
		tables = append(tables, name("payments"))
	}
	expectMatrixInventory(mock, product, state.index, tables...)
	id, columns := 1, []string{"id", "legacy"}
	if table == "payments" {
		if !state.payments {
			return
		}
		id, columns = 2, []string{"id"}
	} else if state.score {
		columns = append(columns, "score")
	}
	indexed := state.index && table == "orders"
	switch product {
	case "mysql":
		query("SELECT t.TABLE_NAME,t.ENGINE", rows(8).AddRow(tbl, "InnoDB", "date", "", "", "utf8mb4_bin", "utf8mb4", "Dynamic"), ns, ns, tbl)
		cols := rows(16)
		for i, col := range columns {
			cols.AddRow(tbl, col, "int", "int", i+1, nil, 10, 0, nil, "YES", nil, "", "", "", nil, nil)
		}
		query("SELECT TABLE_NAME,COLUMN_NAME", cols, ns, ns, tbl)
		query("SELECT COUNT", rows(1).AddRow(0))
		indexes := rows(8)
		if indexed {
			indexes.AddRow(tbl, "idx_score", "score", 1, nil, "BTREE", "A", "YES")
		}
		query("SELECT TABLE_NAME,INDEX_NAME", indexes, ns, ns, tbl)
		query("SELECT TABLE_NAME,CONSTRAINT_NAME,CONSTRAINT_TYPE", rows(3), ns, ns)
	case "dameng":
		query("SELECT TABLE_NAME FROM ALL_TABLES", rows(1), ns, tbl)
		query("SELECT TABLE_NAME FROM ALL_PART_TABLES", rows(1), ns, tbl)
		cols, flags := rows(11), rows(4)
		for i, col := range columns {
			cols.AddRow(tbl, name(col), "INT", i+1, nil, 4, 10, 0, nil, "Y", nil)
			flags.AddRow(id, name(col), 0, 0)
		}
		query("SELECT c.TABLE_NAME,c.COLUMN_NAME", cols, ns, tbl)
		query("SELECT sc.ID,sc.NAME", flags, id)
		for _, q := range []string{"SELECT TVNAME,COMMENT", "SELECT TVNAME,COLNAME", "SELECT k.TABLE_NAME"} {
			query(q, rows(1), ns, tbl)
		}
		objects, indexes := rows(3), rows(6)
		if indexed {
			objects.AddRow(33554433, "IDX_SCORE", tbl)
			indexes.AddRow(tbl, "IDX_SCORE", ns, "NONUNIQUE", "VALID", "NORMAL")
		}
		query("SELECT i.ID,i.NAME", objects, ns, tbl)
		query("SELECT TABLE_NAME,INDEX_NAME,OWNER", indexes, ns, tbl)
		if indexed {
			query("SELECT TABLE_NAME,INDEX_NAME,INDEX_OWNER", rows(5).AddRow(tbl, "IDX_SCORE", ns, "SCORE", "ASC"), ns, tbl)
		}
	default:
		arg := `{"` + tbl + `"}`
		query("SELECT co.relname,co.relkind", rows(9).AddRow(tbl, "r", id, "", "p", false, false, false, ""), ns, arg)
		cols := rows(15)
		for i, col := range columns {
			cols.AddRow(tbl, i+1, col, "int4", "b", "pg_catalog", -1, true, nil, "", "", "", "integer", "", false)
		}
		query("SELECT co.relname,a.attnum,a.attname", cols, ns, arg)
		indexes := rows(20)
		if indexed {
			// score is attribute 3, after the pre-existing id and legacy columns.
			indexes.AddRow(tbl, "idx_score", "3", "0", false, false, "btree", false, false, true, true, 1, 1,
				false, true, false, false, "", false, "CREATE INDEX idx_score ON dst.orders USING btree (score)")
		}
		query("SELECT t.relname,ixr.relname", indexes, ns, arg)
		query("SELECT t.relname,cn.conname", rows(1), ns, arg)
	}
}
