package diff

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDamengVastbaseSelectionAndDDL(t *testing.T) {
	for _, pair := range []Pair{{"dameng", "vastbase"}, {"vastbase", "dameng"}} {
		for _, strict := range []bool{false, true} {
			name := pair.Source + "_to_" + pair.Target
			if strict {
				name += "_strict"
			}
			t.Run(name, func(t *testing.T) {
				want := func(name string) string {
					if strict {
						return name
					}
					if pair.Target == "dameng" {
						return strings.ToUpper(name)
					}
					return strings.ToLower(name)
				}
				code := testColumn("BuS_Code", "integer", "", true)
				code.Comment = "业务编号"
				order := &Table{Name: "Orders", Columns: []Column{code},
					Indexes: []Key{{Kind: "index", Name: "Idx_Code", Columns: []string{code.Name}}}}
				src := testCatalog(pair.Source, "SRC", order, &Table{Name: "unselected"})
				dst := testCatalog(pair.Target, "Mixed_Schema", &Table{Name: "ONLY_TARGET"})
				opts := Options{Tables: []string{"Orders"}, PreserveCase: strict}
				if !strict {
					opts.Tables = []string{"ORDERS", "Orders", "orders"}
				}
				changes, views := BuildComparison(src, dst, opts)
				require.Len(t, views, 1)
				require.Equal(t, want(order.Name), views[0].ExpectedName)
				require.Len(t, changes, 3)
				require.Equal(t, "table_missing", changes[0].Kind)
				require.Equal(t, "index", changes[1].Kind)
				require.Equal(t, "column_comment", changes[2].Kind)
				for i, change := range changes {
					require.Equal(t, Applicable, change.Status, "%+v", change)
					require.Contains(t, change.SQL[0], `"Mixed_Schema"."`+want(order.Name)+`"`)
					require.Contains(t, change.SQL[0], `"`+want(code.Name)+`"`)
					if i > 0 {
						require.Equal(t, []string{changes[0].ID}, change.DependsOn)
					}
				}
				opts.Tables = []string{"only_target", "NoSuchTable"}
				_, views = BuildComparison(src, dst, opts)
				require.Len(t, views, 2)
				if strict {
					require.Equal(t, "NoSuchTable", views[0].ExpectedName)
					require.Equal(t, "only_target", views[1].ExpectedName)
					require.Equal(t, comparisonReview, views[1].Status)
				} else {
					require.Equal(t, "ONLY_TARGET", views[0].TargetName)
					require.Equal(t, comparisonExtra, views[0].Status)
					require.Equal(t, "NoSuchTable", views[1].ExpectedName)
				}
			})
		}
	}
}

func TestDamengVastbaseUsesRealNamesForDependencies(t *testing.T) {
	id, ref := testColumn("ID", "INT", "", false), testColumn("OWNER_ID", "INT", "", true)
	parent := &Table{Name: "ACCOUNT", Columns: []Column{id}, Keys: []Key{{Kind: "primary", Name: "PK_ACCOUNT", Columns: []string{"ID"}}}}
	child := &Table{Name: "ORDERS", Columns: []Column{ref}, Keys: []Key{
		{Kind: "foreign", Name: "FK", Columns: []string{"OWNER_ID"}, RefNamespace: "APP", RefTable: "ACCOUNT", RefColumns: []string{"ID"}},
	}}
	src := testCatalog("dameng", "APP", parent, child)
	currentID := testColumn("Id", "int4", "integer", false)
	actual := &Table{Name: "Account", Columns: []Column{currentID}, Keys: []Key{{Name: "account_pk", Kind: "primary", Columns: []string{"Id"}}}}
	dst := testCatalog("vastbase", "Business", actual)
	opts := Options{Tables: []string{"Orders"}}
	changes := Build(src, dst, opts)
	require.Len(t, changes, 2)
	require.Equal(t, Applicable, changes[1].Status)
	require.Equal(t, []string{changes[0].ID}, changes[1].DependsOn)
	require.Contains(t, changes[1].SQL[0], `FOREIGN KEY ("owner_id") REFERENCES "Business"."Account" ("Id")`)

	// An omitted parent must neither be created implicitly nor be assumed to
	// be compatible just because a column with the right name is a key.
	actual.Columns[0] = testColumn("Id", "text", "text", false)
	changes = Build(src, dst, opts)
	require.Equal(t, Manual, changes[1].Status)
	require.Empty(t, changes[1].SQL)
	delete(dst.Tables, actual.Name)
	changes = Build(src, dst, opts)
	require.Len(t, changes, 2)
	require.Equal(t, Manual, changes[1].Status)
	require.Contains(t, changes[1].Reason, "引用表")

	actual.Columns[0] = currentID
	dst.Tables[actual.Name] = actual
	existing := &Table{Name: "Orders", Columns: []Column{testColumn("Owner_Id", "int4", "integer", true)},
		Keys: []Key{{Kind: "foreign", Name: "another_fk", Columns: []string{"Owner_Id"}, RefNamespace: "Business", RefTable: "Account", RefColumns: []string{"Id"}}}}
	dst.Tables[existing.Name] = existing
	require.Empty(t, Build(src, dst, Options{}))
	child.Columns[0].Comment = "所有者"
	child.Indexes = []Key{{Name: "IX", Kind: "index", Columns: []string{"OWNER_ID"}}}
	changes = Build(src, dst, opts)
	require.Len(t, changes, 2)
	require.Contains(t, changes[0].SQL[0], `ON "Business"."Orders" ("Owner_Id")`)
	require.Contains(t, changes[1].SQL[0], `COLUMN "Business"."Orders"."Owner_Id"`)
}

func TestDamengVastbaseCaseConflictsNeverChooseAnArbitraryMatch(t *testing.T) {
	column := func(name string) Column { return testColumn(name, "integer", "integer", true) }
	table := func(name string) *Table { return &Table{Name: name, Columns: []Column{column("Col")}} }
	for _, side := range []string{"source tables", "target tables", "source columns", "target columns"} {
		t.Run(side, func(t *testing.T) {
			src, dst := testCatalog("vastbase", "src", table("data")), testCatalog("dameng", "dst", table("data"))
			src.Tables["data"].Comment = "changed"
			conflict := src
			if strings.HasPrefix(side, "target") {
				conflict = dst
			}
			if strings.HasSuffix(side, "tables") {
				conflict.Tables["Data"] = table("Data")
			} else {
				conflict.Tables["data"].Columns = append(conflict.Tables["data"].Columns, column("COL"))
			}
			changes, views := BuildComparison(src, dst, Options{Tables: []string{"data"}})
			require.NotEmpty(t, changes)
			ids := map[string]bool{}
			for _, c := range changes {
				require.Equal(t, Manual, c.Status)
				require.Empty(t, c.SQL)
				require.NotEmpty(t, c.Reason)
				require.False(t, ids[c.ID])
				ids[c.ID] = true
			}
			for _, v := range views {
				require.Equal(t, comparisonReview, v.Status)
			}
			changes, views = BuildComparison(src, dst, Options{PreserveCase: true, Tables: []string{"data"}})
			require.Len(t, views, 1)
			require.Equal(t, "data", views[0].TargetName)
			require.True(t, containsApplicableComment(changes), "%+v", changes)
		})
	}
	// Even strict mode must not emit a CREATE that aliases two columns on
	// an explicitly case-insensitive Dameng server.
	tbl := table("Mix")
	tbl.Columns = append(tbl.Columns, column("COL"))
	dst := testCatalog("dameng", "dst")
	dst.Mode = "CHARSET=1\nCASE_SENSITIVE=0\nLENGTH_IN_CHAR=0"
	changes := Build(testCatalog("vastbase", "src", tbl), dst, Options{PreserveCase: true})
	require.Len(t, changes, 1)
	require.Equal(t, Manual, changes[0].Status)
	require.Empty(t, changes[0].SQL)
}

func containsApplicableComment(changes []Change) bool {
	for _, c := range changes {
		if c.Kind == "table_comment" && c.Status == Applicable {
			return true
		}
	}
	return false
}

func TestDamengVastbaseReviewBlocksDependentDDL(t *testing.T) {
	col := testColumn("payload", "jsonb", "jsonb", true)
	col.Comment = "payload as JSON"
	src := testCatalog("vastbase", "src", &Table{Name: "items", Columns: []Column{col}, Indexes: []Key{{Kind: "index", Name: "ix_payload", Columns: []string{"payload"}}},
		Keys: []Key{{Kind: "check", Name: "ck", Definition: "CHECK (payload IS NOT NULL)"}}})
	dst := testCatalog("dameng", "dst", &Table{Name: "ITEMS", Columns: []Column{testColumn("PAYLOAD", "TEXT", "TEXT", true)},
		Keys: []Key{{Kind: "check", Name: "CK", Definition: "CHECK (PAYLOAD IS NOT NULL)"}}})
	changes, views := BuildComparison(src, dst, Options{})
	require.Equal(t, comparisonReview, views[0].Status)
	require.Equal(t, comparisonReview, views[0].Keys[0].Status)
	require.Len(t, changes, 4)
	for _, c := range changes {
		require.Equal(t, Manual, c.Status)
		require.Empty(t, c.SQL)
	}
}

func TestDamengVastbaseIndexReservations(t *testing.T) {
	items := &Table{Name: "inventory", Columns: []Column{testColumn("price", "int4", "integer", true)},
		Indexes: []Key{{Kind: "index", Name: "Price", Columns: []string{"price"}}}}
	src := testCatalog("vastbase", "src", items, &Table{Name: "price", Columns: items.Columns})
	dst := testCatalog("dameng", "dst")
	opts := Options{Tables: []string{"inventory"}}
	changes := Build(src, dst, opts)
	require.Len(t, changes, 2)
	require.Equal(t, "index", changes[1].Kind)
	require.Equal(t, Applicable, changes[1].Status)
	// Reserving the actual table first prevents a later index name conflict.
	changes = Build(src, dst, Options{})
	require.Len(t, changes, 3)
	require.Equal(t, Manual, changes[2].Status)
	require.Contains(t, changes[2].Reason, "占用")
	dst.Mode = "CASE_SENSITIVE=0"
	dst.Occupied["price"] = "VIEW"
	opts.PreserveCase = true
	changes = Build(src, dst, opts)
	require.Len(t, changes, 2)
	require.Equal(t, Manual, changes[1].Status)
	require.Empty(t, changes[1].SQL)
}

func TestDamengVastbaseAmbiguousIndexNames(t *testing.T) {
	a := testColumn("A", "integer", "integer", true)
	b := testColumn("B", "integer", "integer", true)
	src := testCatalog("dameng", "src", &Table{Name: "T", Columns: []Column{a, b},
		Indexes: []Key{{Kind: "index", Name: "IDX", Columns: []string{"A"}}}})
	dst := testCatalog("vastbase", "dst", &Table{Name: "t", Columns: []Column{a, b}, Indexes: []Key{
		{Kind: "index", Name: "IDX", Columns: []string{"B"}}, {Kind: "index", Name: "idx", Columns: []string{"A"}},
	}})
	changes, views := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, Manual, changes[0].Status)
	require.Empty(t, changes[0].SQL)
	require.Equal(t, comparisonReview, views[0].Status)
	require.Contains(t, views[0].Reason, "索引")
}
