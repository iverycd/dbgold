package diff

import (
	"strconv"
	"strings"
	"testing"

	"dbgold/datamigrate/source"

	"github.com/stretchr/testify/require"
)

func TestSchemaCompareToMySQLNamesAndProperties(t *testing.T) {
	for _, product := range append(source.PGFamilyProducts(), "dameng") {
		t.Run(product, func(t *testing.T) {
			name := "Orders"
			if product == "dameng" {
				name = "ORDERS"
			}
			src := testCatalog(product, "src", &Table{Name: name,
				Columns: []Column{testColumn("OrderID", "int", "", false)},
				Keys:    []Key{{Kind: "primary", Name: "PK", Columns: []string{"OrderID"}}},
				Indexes: []Key{{Kind: "index", Name: "Pk", Columns: []string{"OrderID"}}},
			})
			for _, mode := range []int{0, 1, 2} {
				for _, preserve := range []bool{false, true} {
					dst := mysqlColumnDestination()
					dst.MySQLCharset, dst.MySQLCollation = "latin1", "latin1_swedish_ci"
					dst.CaseMode = mode
					target, column, index := "orders", "orderid", "pk"
					if preserve {
						column, index = "OrderID", "Pk"
						if mode != 1 {
							target = name
						}
					}
					opts := Options{Tables: []string{name}, PreserveCase: preserve}
					changes, views := BuildComparison(src, dst, opts)
					require.Len(t, views, 1)
					require.Equal(t, target, views[0].ExpectedName)
					require.Len(t, changes, 2)
					create, ix := changes[0], changes[1]
					require.Equal(t, Applicable, create.Status, create.Reason)
					require.Equal(t, Applicable, ix.Status, ix.Reason)
					require.Contains(t, create.SQL[0], "CREATE TABLE `app`.`"+target+"`")
					require.Contains(t, create.SQL[0], "PRIMARY KEY (`"+column+"`)")
					require.NotContains(t, create.SQL[0], "COLLATE")
					require.Equal(t, []string{create.ID}, ix.DependsOn)
					require.Equal(t, "CREATE INDEX `"+index+"` ON `app`.`"+target+"` (`"+column+"`)", ix.SQL[0])
					props := map[string]string{}
					for _, prop := range views[0].Properties {
						if prop.Kind == "comment" {
							continue
						}
						require.Nil(t, prop.Source)
						require.Nil(t, prop.Target)
						require.Equal(t, comparisonMissing, prop.Status)
						require.Equal(t, []string{create.ID}, prop.ChangeIDs)
						props[prop.Kind] = *prop.Expected
					}
					require.Equal(t, "InnoDB", props["engine"])
					if product == "dameng" {
						require.True(t, strings.HasSuffix(create.SQL[0], " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"))
						require.Equal(t, "utf8mb4", props["charset"])
						require.Equal(t, "由 MySQL 决定", props["collation"])
					} else {
						require.True(t, strings.HasSuffix(create.SQL[0], " ENGINE=InnoDB ROW_FORMAT=DYNAMIC"))
						require.Equal(t, dst.MySQLCharset, props["charset"])
						require.Equal(t, dst.MySQLCollation, props["collation"])
					}
					if mode == 2 {
						target = "OrDeRs"
					}
					dst.Tables[target] = &Table{Name: target, Charset: "utf8mb4", Collation: "utf8mb4_bin", Engine: "InnoDB",
						Columns: []Column{testColumn("OrderId", "int", "", false)},
						Keys:    []Key{{Kind: "primary", Name: "PRIMARY", Columns: []string{"OrderId"}}},
					}
					changes, views = BuildComparison(src, dst, opts)
					require.Len(t, changes, 1)
					require.Equal(t, "CREATE INDEX `"+index+"` ON `app`.`"+target+"` (`OrderId`)", changes[0].SQL[0])
					for _, prop := range views[0].Properties {
						require.Equal(t, comparisonSame, prop.Status)
						require.Equal(t, prop.Target, prop.Expected)
						if prop.Kind == "collation" {
							require.Equal(t, "utf8mb4_bin", *prop.Expected)
						}
					}
				}
			}
		})
	}
}

func TestSchemaCompareToMySQLCaseConflicts(t *testing.T) {
	col := testColumn("X", "int", "", true)
	src := testCatalog("postgres", "src", &Table{Name: "Orders", Columns: []Column{col}})
	dst := mysqlColumnDestination()
	dst.Tables["orders"] = &Table{Name: "orders"}
	assertBlocked := func(opts Options, targetMissing bool) {
		t.Helper()
		changes, views := BuildComparison(src, dst, opts)
		require.NotEmpty(t, changes)
		require.Equal(t, comparisonReview, views[0].Status)
		for _, view := range views {
			require.Equal(t, targetMissing, view.TargetMissing)
		}
		for _, c := range changes {
			require.Equal(t, Manual, c.Status)
			require.Empty(t, c.SQL)
		}
	}
	assertBlocked(Options{PreserveCase: true}, false)
	dst.Occupied["Orders"] = "BASE TABLE" // Scoped detail omitted a different spelling.
	assertBlocked(Options{Tables: []string{"Orders"}}, false)
	dst.Tables["Orders"] = &Table{Name: "Orders"}
	assertBlocked(Options{}, false)
	changes := Build(src, dst, Options{PreserveCase: true, Tables: []string{"Orders"}})
	require.Len(t, changes, 1)
	require.Equal(t, "ALTER TABLE `app`.`Orders` ADD COLUMN `X` int NULL", changes[0].SQL[0])
	dst = mysqlColumnDestination()
	src.Tables["orders"] = &Table{Name: "orders", Columns: []Column{col}}
	assertBlocked(Options{}, false)
	assertBlocked(Options{Tables: []string{"Orders"}}, false)
	delete(src.Tables, "orders")
	src.Tables["Orders"].Columns = append(src.Tables["Orders"].Columns, testColumn("x", "int", "", true))
	assertBlocked(Options{PreserveCase: true}, true) // Only the column names collide.
}

func TestSchemaCompareToMySQLForeignKeys(t *testing.T) {
	parent := &Table{Name: "Parent", Columns: []Column{testColumn("ID", "int", "", false)}, Keys: []Key{{Kind: "primary", Name: "PK", Columns: []string{"ID"}}}}
	child := &Table{Name: "Child", Columns: []Column{testColumn("A", "int", "", true), testColumn("B", "int", "", true)},
		Keys: []Key{{Kind: "foreign", Name: "FK", Columns: []string{"A"}, RefNamespace: "src", RefTable: "Parent", RefColumns: []string{"ID"}}}}
	src := testCatalog("postgres", "src", parent, child)
	dst := mysqlColumnDestination()
	dst.CaseMode = 2
	opts := Options{Tables: []string{"Child"}}
	missingParent := Build(src, dst, opts)
	require.Len(t, missingParent, 2)
	require.Equal(t, Manual, missingParent[1].Status)
	require.Empty(t, missingParent[1].SQL)
	ref := &Table{Name: "PaRent", Columns: []Column{testColumn("Id", "int", "int unsigned", false)}, Keys: []Key{{Kind: "primary", Name: "PRIMARY", Columns: []string{"Id"}}}}
	dst.Tables[ref.Name] = ref
	incompatible := Build(src, dst, opts)
	require.Equal(t, Manual, incompatible[1].Status)
	require.Contains(t, incompatible[1].Reason, "类型")
	ref.Columns[0].FormattedType = "int"
	valid := Build(src, dst, opts)
	require.Len(t, valid, 2)
	require.Equal(t, Applicable, valid[1].Status, valid[1].Reason)
	require.Equal(t, []string{valid[0].ID}, valid[1].DependsOn)
	require.Equal(t, "ALTER TABLE `app`.`child` ADD CONSTRAINT `fk` FOREIGN KEY (`a`) REFERENCES `app`.`PaRent` (`Id`)", valid[1].SQL[0])

	actual := &Table{Name: "child", Columns: []Column{testColumn("a", "int", "", true), testColumn("b", "int", "", true)},
		Keys:    []Key{{Kind: "foreign", Name: "fk", Columns: []string{"a"}, RefNamespace: "app", RefTable: ref.Name, RefColumns: []string{"Id"}}},
		Indexes: []Key{{Kind: "index", Name: "fk", Method: "btree", Columns: []string{"a"}}}}
	dst.Tables["child"] = actual
	require.Empty(t, Build(src, dst, opts))
	actual.Indexes[0].Name = "unrelated"
	extra := Build(src, dst, opts)
	require.Len(t, extra, 1)
	require.Equal(t, "unrelated", extra[0].Object)
	actual.Indexes[0].Name = "fk"
	actual.Keys[0].Columns, actual.Indexes[0].Columns = []string{"b"}, []string{"b"}
	changes, views := BuildComparison(src, dst, opts)
	require.Len(t, changes, 2)
	require.Equal(t, comparisonDifferent, views[0].Keys[0].Status)
	require.Equal(t, comparisonExtra, views[0].Keys[1].Status)
}

func TestSchemaCompareToMySQLKeyLimits(t *testing.T) {
	for _, tc := range []struct {
		version, kind, index, want string
		page, chars                int
		desc                       bool
	}{
		{"8.0.36", "index", "ix", Applicable, 16384, 765, true},
		{"8.0.36", "index", "ix", Manual, 16384, 768, false},
		{"8.0.36", "index", "ix", Manual, 4096, 400, false},
		{"8.0.36", "unique", "uq", Manual, 16384, 900, false},
		{"8.0.36", "index", "PRIMARY", Manual, 16384, 10, false},
		{"8.0.36", "index", "idx ", Manual, 16384, 10, false},
		{"5.7.44", "index", "ix", Manual, 16384, 10, true},
		{"unknown", "index", "ix", Manual, 16384, 10, true},
	} {
		src := testCatalog("postgres", "src", &Table{Name: "orders",
			Columns: []Column{testColumn("memo", "varchar", "varchar("+strconv.Itoa(tc.chars)+")", true), testColumn("amount", "int", "", true)}})
		key := Key{Kind: tc.kind, Name: tc.index, Columns: []string{"memo", "amount"}, Descending: []bool{tc.desc}}
		if tc.kind == "index" {
			src.Tables["orders"].Indexes = []Key{key}
		} else {
			src.Tables["orders"].Keys = []Key{key}
		}
		dst := mysqlColumnDestination()
		dst.MySQLVersion, dst.MySQLPageSize = tc.version, tc.page
		changes := Build(src, dst, Options{})
		c := changes[len(changes)-1]
		require.Equal(t, tc.want, c.Status, "%+v: %+v", tc, c)
		if c.Status == Manual {
			require.Empty(t, c.SQL)
		}
	}
}

func TestSchemaCompareToMySQLVersionedDefaultsAndChecks(t *testing.T) {
	src := testCatalog("postgres", "src")
	col := testColumn("start_date", "date", "", true)
	expr := "CURRENT_DATE"
	col.Default = &expr
	for _, version := range []string{"5.7.44", "8.0.12", "8.0.13", "8.0.16", "unknown"} {
		dst := mysqlColumnDestination()
		dst.MySQLVersion = version
		projected := projectColumn(col, col.Name, src, dst, Options{})
		if version == "8.0.13" || version == "8.0.16" {
			require.Contains(t, projected.body, "DEFAULT (CURRENT_DATE)")
			actual := col
			stored := "curdate()"
			actual.Default, actual.Extra = &stored, "DEFAULT_GENERATED"
			wanted, current, reason := compareToMySQLColumn(projected, actual)
			require.Empty(t, reason)
			require.Empty(t, columnDifferences("mysql", wanted.definition, current, false))
		} else {
			require.Empty(t, projected.body)
			require.NotEmpty(t, projected.reason)
		}
		p := newPlanner(src, dst, Options{})
		key := p.projectKey(&tableProjection{}, Key{Kind: "check", Name: "c", Definition: "x>0"})
		require.NotEmpty(t, key.Unsupported)
		require.Equal(t, version == "8.0.16", strings.Contains(key.Unsupported, "跨库"))
	}
}
