package diff

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// Feed both modes through the SQL readers. A scoped reader must bind the
// physical spelling and must not request the unrelated table's details.
func comparisonFixture(t *testing.T, pair Pair, target, scoped bool) CatalogEndpoint {
	t.Helper()
	db, mock := catalogFilterFixture(t)
	product, namespace, other := pair.Source, "src", "audit"
	if target {
		product, namespace, other = pair.Target, "dst", "logs"
	}
	actual := func(name string) string {
		if product == "dameng" {
			return strings.ToUpper(name)
		}
		return name
	}
	names := []string{actual("orders"), actual(other)}
	rows := func(n int) *sqlmock.Rows { return sqlmock.NewRows(make([]string, n)) }
	expect := func(query string, result *sqlmock.Rows, args ...driver.Value) {
		mock.ExpectQuery(query).WithArgs(args...).WillReturnRows(result).RowsWillBeClosed()
	}
	args := []driver.Value{namespace}
	if product == "mysql" {
		args = append(args, namespace)
	}
	selected := names
	if scoped {
		selected = names[:1]
		switch product {
		case "mysql", "dameng":
			args = append(args, names[0])
		default:
			args = append(args, `{"orders"}`)
		}
	}
	forColumns := func(add func(table string, id int, col string, pos int)) {
		for i, name := range selected {
			add(name, i+1, actual("id"), 1)
			if i == 0 && !target {
				add(name, 1, actual("amount"), 2)
			}
		}
	}
	switch product {
	case "mysql":
		expect("SELECT @@hostname", rows(9).AddRow("localhost", 3306, 1, "8.0.36", 0, "", "utf8mb4", "utf8mb4_bin", 16384), namespace)
		expect("SELECT TABLE_NAME,TABLE_TYPE", rows(2).AddRow(names[0], "BASE TABLE").AddRow(names[1], "BASE TABLE"), namespace, namespace)
		props, cols := rows(8), rows(16)
		for _, name := range selected {
			props.AddRow(name, "InnoDB", "date", "", "", "utf8mb4_bin", "utf8mb4", "Dynamic")
		}
		forColumns(func(name string, _ int, col string, pos int) {
			cols.AddRow(name, col, "int", "int", pos, nil, 10, 0, nil, "YES", nil, "", "", "", nil, nil)
		})
		expect("SELECT t.TABLE_NAME,t.ENGINE", props, args...)
		expect("SELECT TABLE_NAME,COLUMN_NAME", cols, args...)
		expect("SELECT COUNT", rows(1).AddRow(0))
		expect("SELECT TABLE_NAME,INDEX_NAME", rows(8), args...)
		expect("SELECT TABLE_NAME,CONSTRAINT_NAME,CONSTRAINT_TYPE", rows(3), namespace, namespace)
	case "dameng":
		expect("SELECT ID,NAME", rows(2).AddRow(1, namespace), namespace)
		expect("SF_GET_UNICODE_FLAG", rows(2).AddRow("1", "1"))
		expect("DB_MAGIC", rows(1).AddRow("1"))
		expect("SELECT PARA_NAME", rows(2))
		expect("SELECT OBJECT_NAME,OBJECT_TYPE", rows(3).AddRow(names[0], "TABLE", "1").AddRow(names[1], "TABLE", "2"), namespace)
		expect("SELECT TABLE_NAME FROM ALL_TABLES", rows(1), args...)
		expect("SELECT TABLE_NAME FROM ALL_PART_TABLES", rows(1), args...)
		cols, flags := dmColumnRows(), dmFlagRows()
		forColumns(func(name string, id int, col string, pos int) {
			cols.AddRow(name, col, "INT", pos, nil, 4, 10, 0, nil, "Y", nil)
			flags.AddRow(id, col, 0, 0)
		})
		expect("SELECT c.TABLE_NAME,c.COLUMN_NAME", cols, args...)
		ids := []driver.Value{1}
		if !scoped {
			ids = []driver.Value{2, 1} // alphabetical order of table names
		}
		expect("SELECT sc.ID,sc.NAME", flags, ids...)
		for _, query := range []string{"SELECT TVNAME,COMMENT", "SELECT TVNAME,COLNAME", "SELECT k.TABLE_NAME", "SELECT i.ID,i.NAME", "SELECT TABLE_NAME,INDEX_NAME,OWNER"} {
			expect(query, rows(1), args...)
		}
		if scoped && target && pair.Source != "mysql" {
			expect("SELECT TABLE_NAME,CONSTRAINT_NAME FROM ALL_CONSTRAINTS", rows(2), namespace)
		}
	default:
		expect("SELECT co.relname,a.attname", rows(2).AddRow("pg_class", "relname").AddRow("pg_attribute", "attname"))
		expect("SELECT current_database", rows(7).AddRow("db", "1", "1", "localhost", "5432", "version", 63), namespace)
		expect("SELECT name,setting", rows(2))
		expect("SELECT co.relname,co.relkind", rows(3).AddRow(names[0], "r", "1").AddRow(names[1], "r", "2"), namespace)
		props, cols := rows(9), rows(15)
		for i, name := range selected {
			props.AddRow(name, "r", strconv.Itoa(i+1), "", "p", false, false, false, "")
		}
		forColumns(func(name string, _ int, col string, pos int) {
			cols.AddRow(name, pos, col, "int4", "b", "pg_catalog", -1, true, nil, "", "", "", "integer", "", false)
		})
		expect("SELECT co.relname,co.relkind", props, args...)
		expect("SELECT co.relname,a.attnum,a.attname", cols, args...)
		expect("SELECT t.relname,ixr.relname", rows(1), args...)
		expect("SELECT t.relname,cn.conname", rows(1), args...)
		if scoped && target && pair.Source == "dameng" {
			expect("SELECT t.relname,k.conname", rows(2), namespace)
		}
	}
	return CatalogEndpoint{DB: db, Product: product, Namespace: namespace}
}

func TestSchemaCompareAllSupportedPairs(t *testing.T) {
	// Do not derive the expected matrix from the feature under test.
	products := strings.Fields("mysql dameng postgres gaussdb highgo vastbase gbase seabox kingbase")
	var want []Pair
	for _, src := range products {
		for _, dst := range products {
			want = append(want, Pair{src, dst})
		}
	}
	require.ElementsMatch(t, want, SupportedPairs())
	for _, pair := range want {
		t.Run(pair.Source+"_to_"+pair.Target, func(t *testing.T) {
			read := func(t *testing.T, opts Options) (Catalog, Catalog) {
				scoped := len(opts.Tables) > 0
				src, dst, err := ReadComparisonCatalogs(t.Context(), comparisonFixture(t, pair, false, scoped), comparisonFixture(t, pair, true, scoped), opts)
				require.NoError(t, err)
				return src, dst
			}
			fullSrc, fullDst := read(t, Options{})
			t.Run("full", func(t *testing.T) {
				changes, views := BuildComparison(fullSrc, fullDst, Options{})
				require.Len(t, views, 3)
				seen := map[string]string{}
				for _, change := range changes {
					seen[strings.ToLower(change.Table)] = change.Kind
					if change.Kind == "table_extra" {
						require.Equal(t, Manual, change.Status)
						require.Empty(t, change.SQL)
					} else {
						require.Equal(t, Applicable, change.Status, "%+v", change)
						require.Len(t, change.SQL, 1)
						require.NotContains(t, strings.ToUpper(change.SQL[0]), "DROP ")
					}
				}
				require.Len(t, changes, 3)
				require.Equal(t, map[string]string{"orders": "column_missing", "audit": "table_missing", "logs": "table_extra"}, seen)
			})
			t.Run("selected", func(t *testing.T) {
				name := "orders"
				if pair.Source == "dameng" {
					name = "ORDERS"
				}
				opts := Options{Tables: []string{name}}
				src, dst := read(t, opts)
				require.Len(t, src.Tables, 1)
				require.Len(t, dst.Tables, 1)
				// The previous algorithm filtered only at planning time.
				wantChanges, wantViews := BuildComparison(fullSrc, fullDst, opts)
				changes, views := BuildComparison(src, dst, opts)
				require.Len(t, views, 1)
				require.Len(t, changes, 1)
				require.Equal(t, "column_missing", changes[0].Kind)
				require.Equal(t, Applicable, changes[0].Status, "%+v", changes)
				require.NotEmpty(t, changes[0].SQL)
				require.Equal(t, wantChanges, changes)
				require.Equal(t, wantViews, views)
			})
		})
	}
}

func TestSchemaCompareCatalogEvents(t *testing.T) {
	db, mock := catalogFilterFixture(t)
	failure := errors.New("reader failed")
	mock.ExpectQuery("before").WillDelayFor(time.Millisecond).WillReturnError(failure)
	mock.ExpectQuery("during").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).RowError(1, failure))
	for i, stage := range []string{"before", "during"} {
		var events []CatalogEvent
		ctx := CatalogEndpoint{Observe: func(e CatalogEvent) { events = append(events, e) }}.observed(t.Context())
		err := catalogRows(ctx, db, stage, stage, func(*sql.Rows) error { return nil })
		require.ErrorIs(t, err, failure)
		require.Len(t, events, 2)
		require.False(t, events[0].Done)
		e := events[1]
		require.True(t, e.Done && e.Failed)
		require.Equal(t, i, e.Rows)
		require.Equal(t, []string{"query", "read"}[i], e.Failure)
		require.Equal(t, i == 0, e.FirstRow == 0)
		require.Greater(t, e.Elapsed, e.FirstRow)
	}
}

func TestSchemaComparePlannerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := testCatalog("postgres", "src", &Table{Name: "orders"})
	changes, views, err := BuildComparisonContext(ctx, src, testCatalog("postgres", "dst"), Options{}, func(done, total int) { cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, changes)
	require.Nil(t, views)
}

func TestSchemaCompareScopedMySQLNames(t *testing.T) {
	for _, scenario := range []string{"primary", "duplicate index", "index occupied", "folded table", "view occupied"} {
		t.Run(scenario, func(t *testing.T) {
			db, mock := catalogFilterFixture(t)
			orders, audit := &Table{Name: "Orders"}, &Table{Name: "audit"}
			if scenario == "folded table" {
				audit.Name = "orders"
			}
			all := testCatalog("mysql", "src", orders, audit)
			dst := testCatalog("postgres", "dst")
			dst.Occupied["unrelated"] = "v"
			if scenario == "index occupied" {
				dst.Occupied["orders_ix"] = "i"
			}
			if scenario == "view occupied" {
				dst.Occupied["orders"] = "v"
			}
			opts := Options{Tables: []string{"Orders"}}
			p := newPlanner(all, dst, opts)
			require.NoError(t, p.preflight(t.Context()))
			selected, _, _ := p.selection()
			require.Len(t, selected, 1)
			src := all.subset([]string{"Orders"})
			orders.Columns = []Column{testColumn("id", "int", "int", false)}
			orders.Keys = []Key{{Name: "PRIMARY", Kind: "primary", Columns: []string{"id"}}}
			audit.Columns, audit.Keys = orders.Columns, orders.Keys
			if scenario == "duplicate index" || scenario == "index occupied" {
				orders.Indexes = []Key{{Name: "ix", Kind: "index", Method: "btree", Columns: []string{"id"}}}
				audit.Indexes = orders.Indexes
				mock.ExpectQuery(mysqlConstraintInventory).WithArgs("src", "src").WillReturnRows(sqlmock.NewRows([]string{"table", "key", "kind"}))
				mock.ExpectQuery("SELECT TABLE_NAME,INDEX_NAME .*SEQ_IN_INDEX=1").WithArgs("src", "src").
					WillReturnRows(sqlmock.NewRows([]string{"table", "key"}).AddRow("Orders", "ix").AddRow("audit", "ix").AddRow("audit", "PRIMARY"))
			}
			require.NoError(t, p.scopedNames(t.Context(), t.Context(), CatalogEndpoint{DB: db}, CatalogEndpoint{}, &src, &dst, selected))
			require.NotContains(t, dst.Occupied, "unrelated")
			require.NotContains(t, src.Names.IndexCounts, "primary")
			changes, views := BuildComparison(src, dst, opts)
			original, originalViews := BuildComparison(all, p.dst, opts)
			require.Equal(t, original, changes)
			require.Equal(t, originalViews, views)
			require.NotEmpty(t, changes)
			switch scenario {
			case "primary":
				require.Equal(t, Applicable, changes[0].Status)
			case "duplicate index":
				require.Len(t, changes, 2)
				require.Contains(t, changes[1].SQL[0], `"orders_ix"`)
			case "index occupied":
				require.Len(t, changes, 2)
				require.Equal(t, Manual, changes[1].Status)
			default:
				require.Equal(t, Manual, changes[0].Status)
			}
		})
	}
}

func TestSchemaCompareScopedForeignName(t *testing.T) {
	for _, target := range []string{"mysql", "dameng"} {
		t.Run(target, func(t *testing.T) {
			db, mock := catalogFilterFixture(t)
			child := &Table{Name: "child"}
			src := testCatalog("mysql", "src", child)
			all := testCatalog(target, "dst", &Table{Name: "audit"})
			p := newPlanner(src, all, Options{Tables: []string{"child"}})
			require.NoError(t, p.preflight(t.Context()))
			selected, _, _ := p.selection()
			child.Keys = []Key{{Kind: "foreign", Name: "fk", Columns: []string{"id"}}}
			dst := all.subset(nil)
			name := foreignScope("fk")
			if target == "mysql" {
				mock.ExpectQuery(mysqlConstraintInventory).WithArgs("dst", "dst").WillReturnRows(
					sqlmock.NewRows([]string{"table", "name", "kind"}).AddRow("audit", "FK", "FOREIGN KEY").AddRow("audit", "unused", "FOREIGN KEY"))
			} else {
				name = "CHILD_FK"
				mock.ExpectQuery("SELECT TABLE_NAME,CONSTRAINT_NAME FROM ALL_CONSTRAINTS").WithArgs("dst").WillReturnRows(
					sqlmock.NewRows([]string{"table", "name"}).AddRow("audit", name).AddRow("audit", "unused"))
			}
			require.NoError(t, p.scopedNames(t.Context(), t.Context(), CatalogEndpoint{}, CatalogEndpoint{DB: db}, &src, &dst, selected))
			require.Equal(t, map[string]bool{name: true}, dst.Names.Reserved)
		})
	}
}
