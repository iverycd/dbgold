package source

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestMySQLFullLoadPGOrdinaryTableScope(t *testing.T) {
	for _, catalog := range []string{"pg_catalog", "sys_catalog"} {
		t.Run(catalog, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			fields := map[string]bool{}
			if catalog == "sys_catalog" {
				fields["pg_class.parttype"] = true
				fields["pg_partition.parentid"] = true
			}
			r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Catalog: catalog, Fields: fields}}
			ordinary, err := r.NonPartitionedTables(t.Context(), nil)
			require.NoError(t, err)
			require.Empty(t, ordinary)
			query := `SELECT c.relname FROM "pg_catalog"."pg_class" c JOIN "pg_catalog"."pg_namespace" n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=ANY($2) AND c.relkind='r' AND NOT EXISTS (SELECT 1 FROM "pg_catalog"."pg_inherits" h WHERE h.inhparent=c.oid OR h.inhrelid=c.oid)`
			if catalog == "sys_catalog" {
				query = strings.ReplaceAll(query, "pg_catalog", catalog) + ` AND c.parttype NOT IN ('p','s') AND NOT EXISTS (SELECT 1 FROM "sys_catalog"."pg_partition" part WHERE part.parentid=c.oid)`
			}
			mock.ExpectQuery("^"+regexp.QuoteMeta(query)+"$").WithArgs("App", `{"Ordinary","P","Child","Duplicate"}`).
				WillReturnRows(sqlmock.NewRows([]string{"relname"}).AddRow("Ordinary").AddRow("Duplicate").AddRow("Duplicate")).RowsWillBeClosed()
			ordinary, err = r.NonPartitionedTables(t.Context(), []string{"Ordinary", "P", "Child", "Duplicate"})
			require.NoError(t, err)
			require.True(t, ordinary["Ordinary"])
			for _, name := range []string{"P", "Child", "Duplicate", "ordinary"} {
				require.False(t, ordinary[name], name)
			}
		})
	}
}

func TestMySQLFullLoadOracleStyleOrdinaryTableScope(t *testing.T) {
	for _, product := range []string{"oracle", "dameng"} {
		t.Run(product, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			read := (&DaMengReader{db: db, schema: "App"}).NonPartitionedTables
			predicate := "t.OWNER=? AND t.TABLE_NAME IN (?,?)"
			if product == "oracle" {
				read = WrapOracleForMySQL(&OracleReader{db: db, owner: "App"}).NonPartitionedTables
				predicate = "t.OWNER=:1 AND t.TABLE_NAME IN (:2,:3)"
			}
			query := regexp.QuoteMeta("FROM ALL_TABLES t WHERE " + predicate + " AND NOT EXISTS (SELECT 1 FROM ALL_PART_TABLES p WHERE p.OWNER=t.OWNER AND p.TABLE_NAME=t.TABLE_NAME)")
			mock.ExpectQuery(query).WithArgs("App", "O'Brien", "P").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("O'Brien")).RowsWillBeClosed()
			names := []string{"O'Brien", "P"}
			got, err := read(t.Context(), names)
			require.NoError(t, err)
			require.Equal(t, map[string]bool{"O'Brien": true}, got)
			cause := errors.New("catalog interrupted")
			mock.ExpectQuery(query).WithArgs("App", "O'Brien", "P").
				WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("O'Brien").AddRow("P").RowError(1, cause)).RowsWillBeClosed()
			_, err = read(t.Context(), names)
			require.ErrorIs(t, err, cause)
		})
	}
}

func TestMySQLFullLoadOracleStream(t *testing.T) {
	r, mock := mysqlAutoReader(t)
	r.autoLoaded = true
	const table = `T"x`
	r.auto = []OracleMySQLAutoIncrement{{TableName: table, ColumnName: "Id"}}
	columns := []string{"Id", "Label", "Binary", "At"}
	r.pageColumns.Store(table, columns)
	const query = `SELECT TO_CHAR("Id",'TM9','NLS_NUMERIC_CHARACTERS=''.,''') AS "Id", "Label", "Binary", "At" FROM "APP"."T""x"`
	stamp := time.Date(2024, 2, 29, 6, 30, 10, 123456000, time.UTC)
	data := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("Id").OfType("VARCHAR2", ""),
		sqlmock.NewColumn("Label").OfType("nvarchar2", ""), sqlmock.NewColumn("Binary").OfType("RAW", []byte{}),
		sqlmock.NewColumn("At").OfType("TIMESTAMP", stamp)).
		AddRow([]byte("9007199254740993"), []byte("a\x00b"), []byte{0, 255}, stamp).
		AddRow("0", "中\x00文", []byte{}, nil).AddRow("-1", nil, nil, nil)
	mock.ExpectQuery("^" + regexp.QuoteMeta(query) + "$").WillReturnRows(data).RowsWillBeClosed()
	var batches [][][]any
	var firstTypes []string
	err := r.StreamMySQLFullTable(t.Context(), table, 2, false, func(cols, types []string, rows [][]any) error {
		require.Equal(t, columns, cols)
		require.Equal(t, []string{"NUMBER", "NVARCHAR2", "RAW", "TIMESTAMP"}, types)
		if firstTypes == nil {
			firstTypes = types
		} else {
			require.NotSame(t, &firstTypes[0], &types[0])
		}
		batches = append(batches, rows)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, [][][]any{{{"9007199254740993", "ab", []byte{0, 255}, stamp}, {"0", "中文", []byte{}, nil}}, {{"-1", nil, nil, nil}}}, batches)
}

func TestMySQLFullLoadOracleRejectsInvalidID(t *testing.T) {
	r, mock := mysqlAutoReader(t)
	r.autoLoaded = true
	r.auto = []OracleMySQLAutoIncrement{{TableName: "T", ColumnName: "ID"}}
	r.pageColumns.Store("T", []string{"ID"})
	mock.ExpectQuery("SELECT TO_CHAR").WillReturnRows(sqlmock.NewRows([]string{"ID"}).AddRow("9223372036854775808")).RowsWillBeClosed()
	err := r.StreamMySQLFullTable(t.Context(), "T", 2, false, func(_, _ []string, _ [][]any) error {
		t.Fatal("invalid identity reached writer")
		return nil
	})
	require.ErrorContains(t, err, "T.ID")
	require.ErrorContains(t, err, "BIGINT")
	require.Error(t, r.StreamMySQLFullTable(t.Context(), "T", 2, true, nil))
}

func TestMySQLFullLoadDamengStream(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &DaMengReader{db: db, schema: `S"rc`}
	const query = `SELECT * FROM "S""rc"."Ta""ble"`
	data := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("TXT").OfType("longvarchar", ""),
		sqlmock.NewColumn("DATA").OfType("blob", []byte{}), sqlmock.NewColumn("N").OfType("DECIMAL", "")).
		AddRow([]byte("a\x00b"), []byte{0, 1, 255}, "9007199254740993.01").
		AddRow("中\x00文", []byte{}, nil).AddRow(nil, nil, nil)
	mock.ExpectQuery("^" + regexp.QuoteMeta(query) + "$").WillReturnRows(data).RowsWillBeClosed()
	var got [][]any
	err := r.StreamMySQLFullTable(t.Context(), `Ta"ble`, 1, false, func(cols, types []string, rows [][]any) error {
		require.Equal(t, []string{"TXT", "DATA", "N"}, cols)
		require.Equal(t, []string{"LONGVARCHAR", "BLOB", "DECIMAL"}, types)
		require.Len(t, rows, 1)
		got = append(got, rows...)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, [][]any{{"ab", []byte{0, 1, 255}, "9007199254740993.01"}, {"中文", []byte{}, nil}, {nil, nil, nil}}, got)
}

func TestMySQLFullLoadAppendOrder(t *testing.T) {
	for _, product := range []string{"oracle", "dameng"} {
		t.Run(product, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			const table = `Ta"ble`
			stream := (&DaMengReader{db: db, schema: "S"}).StreamMySQLFullTable
			projection := "*"
			keyless := ""
			if product == "oracle" {
				r := WrapOracleForMySQL(&OracleReader{db: db, owner: "S"})
				r.autoLoaded = true
				r.auto = []OracleMySQLAutoIncrement{{TableName: table, ColumnName: "Id"}}
				r.pageColumns.Store(table, []string{"Id", `K"ey`})
				stream = r.StreamMySQLFullTable
				projection = `TO_CHAR("Id",'TM9','NLS_NUMERIC_CHARACTERS=''.,''') AS "Id", "K""ey"`
				keyless = " ORDER BY ROWID"
			}
			for _, withKey := range []bool{true, false} {
				keys := sqlmock.NewRows([]string{"COLUMN_NAME"})
				order := keyless
				if withKey {
					keys.AddRow("Id").AddRow(`K"ey`)
					order = ` ORDER BY "Ta""ble"."Id", "Ta""ble"."K""ey"`
				}
				mock.ExpectQuery(`SELECT cc.COLUMN_NAME FROM ALL_CONSTRAINTS.*ORDER BY cc.POSITION`).
					WithArgs("S", table).WillReturnRows(keys).RowsWillBeClosed()
				query := "SELECT " + projection + ` FROM "S"."Ta""ble"` + order
				mock.ExpectQuery("^" + regexp.QuoteMeta(query) + "$").WillReturnRows(
					sqlmock.NewRows([]string{"Id", `K"ey`}).AddRow("2", "a").AddRow("10", "b").AddRow("9007199254740993", "c")).RowsWillBeClosed()
				var got []any
				err := stream(t.Context(), table, 2, true, func(_, _ []string, rows [][]any) error {
					for _, row := range rows {
						got = append(got, row[0])
					}
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, []any{"2", "10", "9007199254740993"}, got)
			}
			denied := errors.New("primary key catalog denied")
			mock.ExpectQuery("SELECT cc.COLUMN_NAME FROM ALL_CONSTRAINTS").WithArgs("S", table).WillReturnError(denied)
			err := stream(t.Context(), table, 2, true, func(_, _ []string, _ [][]any) error {
				t.Fatal("ordered load must not fall back to an unordered read")
				return nil
			})
			require.ErrorIs(t, err, denied)
		})
	}
}

func TestMySQLFullLoadStreamByteBudgetAndCleanup(t *testing.T) {
	for _, product := range []string{"oracle", "dameng"} {
		t.Run(product, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			stream := (&DaMengReader{db: db, schema: "S"}).StreamMySQLFullTable
			if product == "oracle" {
				r := WrapOracleForMySQL(&OracleReader{db: db, owner: "S"})
				r.autoLoaded = true
				stream = r.StreamMySQLFullTable
			}
			const query = `SELECT * FROM "S"."T"`
			v := strings.Repeat("a", 4<<20)
			data := sqlmock.NewRows([]string{"txt"}).AddRow(v).AddRow(v).AddRow("tail")
			mock.ExpectQuery("^" + regexp.QuoteMeta(query) + "$").WillReturnRows(data).RowsWillBeClosed()
			stop := errors.New("stop after 8 MiB")
			err := stream(t.Context(), "T", 20000, false, func(_, _ []string, rows [][]any) error {
				require.Len(t, rows, 2)
				return stop
			})
			require.ErrorIs(t, err, stop)
			require.Zero(t, db.Stats().InUse)
		})
	}
}

func TestMySQLFullLoadBatchedPartitionCounts(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	spec := &PartitionSpec{Partitions: []Partition{{Name: "parent", Subpartition: &PartitionSpec{}}}}
	var queries []string
	group := sqlmock.NewRows([]string{"idx", "n"})
	expected := map[string]int64{}
	for i := range 33 {
		name := fmt.Sprintf("p%d", i)
		leaves := spec.Partitions[0].Subpartition
		leaves.Partitions = append(leaves.Partitions, Partition{Name: name})
		expected["App."+name] = int64(i)
		if i < 32 {
			queries = append(queries, fmt.Sprintf("SELECT %d,COUNT(*) FROM `App`.`T``x` PARTITION (`%s`)", i, name))
			group.AddRow(31-i, 31-i) // the driver need not preserve UNION ALL order
		}
	}
	mock.ExpectQuery("^" + regexp.QuoteMeta(strings.Join(queries, " UNION ALL ")) + "$").WillReturnRows(group).RowsWillBeClosed()
	mock.ExpectQuery("^" + regexp.QuoteMeta("SELECT COUNT(*) FROM `App`.`T``x` PARTITION (`p32`)") + "$").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(32)).RowsWillBeClosed()
	got, err := CountPartitionRows(WithBatchedPartitionCounts(t.Context()), db, "mysql", "App", "T`x", spec)
	require.NoError(t, err)
	require.Equal(t, expected, got)
}

func TestMySQLFullLoadPartitionCountScope(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	nested := &PartitionSpec{Partitions: []Partition{{Name: "a"}, {Name: `b"x`}}}
	spec := &PartitionSpec{Partitions: []Partition{{Name: "root", Subpartition: nested}}}
	const first = `COUNT(*) FROM "S"."T" SUBPARTITION ("a")`
	const second = `COUNT(*) FROM "S"."T" SUBPARTITION ("b""x")`
	for _, product := range []string{"oracle", "dameng"} {
		for n, query := range []string{first, second} {
			mock.ExpectQuery("^" + regexp.QuoteMeta("SELECT "+query) + "$").
				WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(n)).RowsWillBeClosed()
		}
		single, err := CountPartitionRows(t.Context(), db, product, "S", "T", spec)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"S.a": 0, `S.b"x`: 1}, single)
		mock.ExpectQuery("^" + regexp.QuoteMeta("SELECT 0,"+first+" UNION ALL SELECT 1,"+second) + "$").
			WillReturnRows(sqlmock.NewRows([]string{"idx", "n"}).AddRow(1, 1).AddRow(0, 0)).RowsWillBeClosed()
		batch, err := CountPartitionRows(WithBatchedPartitionCounts(t.Context()), db, product, "S", "T", spec)
		require.NoError(t, err)
		require.Equal(t, single, batch)
	}
	nested.Partitions[1].Name = "a"
	_, err := CountPartitionRows(WithBatchedPartitionCounts(t.Context()), db, "oracle", "S", "T", spec)
	require.ErrorContains(t, err, "分区叶身份重复")
}

func TestMySQLFullLoadRejectsInvalidPartitionCounts(t *testing.T) {
	pairs := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"idx", "n"}) }
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
	}{
		{"missing", pairs().AddRow(1, 20)},
		{"duplicate", pairs().AddRow(0, 1).AddRow(0, 2)},
		{"negative index", pairs().AddRow(-1, 1)},
		{"unknown index", pairs().AddRow(2, 1)},
		{"negative count", pairs().AddRow(0, 1).AddRow(1, -1)},
		{"null", pairs().AddRow(0, 1).AddRow(1, nil)},
		{"interrupted", pairs().AddRow(0, 1).AddRow(1, 1).RowError(1, errors.New("stream interrupted"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			spec := &PartitionSpec{Partitions: []Partition{{Name: "p"}, {Name: "q", Schema: "Other"}}}
			const query = `SELECT 0,COUNT(*) FROM ONLY "App"."p" UNION ALL SELECT 1,COUNT(*) FROM ONLY "Other"."q"`
			mock.ExpectQuery("^" + regexp.QuoteMeta(query) + "$").WillReturnRows(tc.rows).RowsWillBeClosed()
			got, err := CountPartitionRows(WithBatchedPartitionCounts(t.Context()), db, "postgres", "App", "T", spec)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
	db, mock := partitionCatalogMock(t)
	spec := &PartitionSpec{Partitions: []Partition{{Name: "p"}}}
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COUNT(*) FROM "App"."T" PARTITION ("p")`)).
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(-1)).RowsWillBeClosed()
	got, err := CountPartitionRows(WithBatchedPartitionCounts(t.Context()), db, "oracle", "App", "T", spec)
	require.Error(t, err)
	require.Nil(t, got)
}
