package diff

import (
	"errors"
	"testing"

	"dbgold/datamigrate/source"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestSchemaCompareDamengNativeIdentity(t *testing.T) {
	id := testColumn("OrderId", "BIGINT", "", false)
	id.Extra = "auto_increment"
	last := int64(13)
	id.IdentityInfo = &source.IdentityInfo{Seed: 10, Increment: 3, Last: &last}
	src := testCatalog("dameng", "Src", &Table{Name: "Orders", Columns: []Column{id}})
	dst := testCatalog("dameng", "Dst")
	changes, views := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, Applicable, changes[0].Status)
	require.Contains(t, changes[0].SQL[0], `"OrderId" bigint IDENTITY(10,3) NOT NULL`)
	require.Equal(t, "IDENTITY(10,3)", views[0].Columns[0].Source.Identity)

	target := id
	next := int64(121)
	target.IdentityInfo = &source.IdentityInfo{Seed: 10, Increment: 3, Last: &next}
	dst.Tables["Orders"] = &Table{Name: "Orders", Columns: []Column{target}}
	require.Empty(t, Build(src, dst, Options{}))
	for _, dstInfo := range []*source.IdentityInfo{{Seed: 10, Increment: 2}, {Seed: 1, Increment: 3}} {
		dst.Tables["Orders"].Columns[0].IdentityInfo = dstInfo
		changes, views = BuildComparison(src, dst, Options{})
		require.Len(t, changes, 1)
		require.Equal(t, Manual, changes[0].Status)
		require.Empty(t, changes[0].SQL)
		require.Equal(t, []string{"identity"}, views[0].Columns[0].ChangedFields)
		require.Equal(t, comparisonDifferent, views[0].Columns[0].Status)
	}

	dst.Tables["Orders"].Columns[0].IdentityInfo = nil
	changes, views = BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, comparisonReview, views[0].Columns[0].Status)
	require.Empty(t, views[0].Columns[0].ChangedFields)
	require.Contains(t, changes[0].Reason, "起点和步长")
	src.Tables["Orders"].Columns[0].IdentityInfo = nil
	delete(dst.Tables, "Orders")
	changes = Build(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, Manual, changes[0].Status)
	require.Empty(t, changes[0].SQL)
	require.Contains(t, changes[0].Reason, "起点和步长")
	id.Extra = ""
	id.IdentityInfo = &source.IdentityInfo{Seed: 10, Increment: 0}
	require.Contains(t, projectDamengNativeColumn(id, "OrderId", src, dst).reason, "起点和步长")
}

func TestSchemaCompareDamengIdentityCatalogIsScopedAndBatched(t *testing.T) {
	auto := testColumn("id", "BIGINT", "", false)
	auto.Extra = "auto_increment"
	catalog := testCatalog("dameng", "Src",
		&Table{Name: "Base", Columns: []Column{auto}},
		&Table{Name: "Ignored", Unsupported: "分区表", Columns: []Column{auto}},
		&Table{Name: `Mixed"Name`, Columns: []Column{auto}},
		&Table{Name: "Plain", Columns: []Column{testColumn("N", "INT", "", true)}},
	)
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
	}{
		{"valid", sqlmock.NewRows([]string{"seed", "step", "seed", "step"}).AddRow("0", "1", "-10", "3")},
		{"unconfirmed", sqlmock.NewRows([]string{"seed", "step", "seed", "step"}).AddRow("1", "0", nil, "1")},
		{"unavailable", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := catalogFilterFixture(t)
			a, b := `"Src"."Base"`, `"Src"."Mixed""Name"`
			const pair = `CAST\(IDENT_SEED\(\?\) AS VARCHAR\(80\)\),CAST\(IDENT_INCR\(\?\) AS VARCHAR\(80\)\)`
			expect := mock.ExpectQuery("^SELECT "+pair+","+pair+"$").WithArgs(a, a, b, b)
			if tc.rows == nil {
				expect.WillReturnError(errors.New("missing privilege"))
			} else {
				expect.WillReturnRows(tc.rows).RowsWillBeClosed()
			}
			base, mixed := &catalog.Tables["Base"].Columns[0], &catalog.Tables[`Mixed"Name`].Columns[0]
			base.IdentityInfo, mixed.IdentityInfo = nil, nil
			require.NoError(t, readDamengIdentities(t.Context(), db, &catalog))
			if tc.name == "valid" {
				require.Equal(t, &source.IdentityInfo{Seed: 0, Increment: 1}, base.IdentityInfo)
				require.Equal(t, &source.IdentityInfo{Seed: -10, Increment: 3}, mixed.IdentityInfo)
			} else {
				require.Nil(t, base.IdentityInfo)
				require.Nil(t, mixed.IdentityInfo)
				require.Contains(t, projectDamengNativeColumn(*mixed, "id", catalog, catalog).reason, "起点和步长")
			}
		})
	}
}

func TestSchemaCompareDamengNativeColumns(t *testing.T) {
	src, dst := testCatalog("dameng", "Src"), testCatalog("dameng", "Dst")
	src.Mode, dst.Mode = "LENGTH_IN_CHAR=0\nNUMBER_MODE=0", "LENGTH_IN_CHAR=0\nNUMBER_MODE=0"
	text := testColumn("Title", "VARCHAR", "VARCHAR(10)", true)
	text.CharUsed = "B"
	projected := projectDamengNativeColumn(text, "Title", src, dst)
	require.Empty(t, projected.reason)
	require.Equal(t, `"Title" varchar2(10)`, projected.body)
	dst.Mode = "LENGTH_IN_CHAR=1\nNUMBER_MODE=1"
	projected = projectDamengNativeColumn(text, "Title", src, dst)
	require.Empty(t, projected.body)
	require.Contains(t, projected.reason, "字节")
	// Existing definitions take precedence over the current length default.
	checked, actual, reason := compareDamengNativeColumn(projected, text, dst)
	require.Empty(t, checked.reason)
	require.Empty(t, reason)
	require.Equal(t, actual, checked.definition)
	char := testColumn("Title", "VARCHAR2", "VARCHAR2(10 CHAR)", true)
	_, _, reason = compareDamengNativeColumn(projected, char, dst)
	require.Contains(t, reason, "字节")
	require.Equal(t, `"Title" varchar2(10 char)`, projectDamengNativeColumn(char, "Title", src, dst).body)
	char.CharUsed = "B"
	require.Contains(t, projectDamengNativeColumn(char, "Title", src, dst).reason, "标记不一致")
	require.Empty(t, projectDamengNativeColumn(testColumn("Title", "CHAR", "", true), "Title", src, dst).body)
	national := testColumn("Title", "NVARCHAR", "NVARCHAR(10)", true)
	national.CharUsed = "C"
	projected = projectDamengNativeColumn(national, "Title", src, dst)
	require.Contains(t, projected.reason, "长度单位")
	checked, actual, reason = compareDamengNativeColumn(projected, national, dst)
	require.Empty(t, checked.reason)
	require.Empty(t, reason)
	require.Equal(t, actual, checked.definition)
	dst.Mode += "\nNVARCHAR_LENGTH_IN_CHAR=1"
	require.Equal(t, `"Title" nvarchar2(10)`, projectDamengNativeColumn(national, "Title", src, dst).body)
	national.CharUsed = "B"
	require.Empty(t, projectDamengNativeColumn(national, "Title", dst, dst).body)
	real := testColumn("R", "REAL", "", true)
	require.Empty(t, projectDamengNativeColumn(real, "R", src, src).reason)
	require.Contains(t, projectDamengNativeColumn(real, "R", src, dst).reason, "存储模式")
	amount := testColumn("Amount", "DECIMAL", "DECIMAL(12, 2)", false)
	zero := "(0.00)"
	amount.Default = &zero
	require.Equal(t, `"Amount" number(12,2) DEFAULT 0.00 NOT NULL`, projectDamengNativeColumn(amount, "Amount", src, dst).body)
	unknown := "custom_fn()"
	amount.Default = &unknown
	projected = projectDamengNativeColumn(amount, "Amount", src, dst)
	require.Empty(t, projected.body)
	require.Contains(t, projected.reason, "默认表达式")
}

func TestSchemaCompareMySQLDamengKeepsMappedIdentity(t *testing.T) {
	id := testColumn("id", "int", "int", false)
	id.Extra = "auto_increment"
	dstID := testColumn("ID", "INT", "INT", false)
	dstID.Extra = "auto_increment"
	dstID.IdentityInfo = &source.IdentityInfo{Seed: 1, Increment: 1}
	src := testCatalog("mysql", "app", &Table{Name: "items", Columns: []Column{id}})
	dst := testCatalog("dameng", "APP", &Table{Name: "ITEMS", Columns: []Column{dstID}})
	require.Empty(t, Build(src, dst, Options{}))
}

func TestSchemaCompareDamengNativeConstraintNames(t *testing.T) {
	// A name that only resembles a generated one still belongs to the user.
	names := [3]string{"CONS134218813", "CONS134218814", "CONS134218815"}
	fresh := [3]string{"CONS134219001", "CONS134219002", "CONS134219003"}
	catalog := func(schema string, generated bool, names [3]string) Catalog {
		parent := &Table{Name: "Account", Columns: []Column{
			testColumn("Id", "INT", "", false), testColumn("Code", "INT", "", false),
		}, Keys: []Key{
			{Kind: "primary", Name: names[0], GeneratedName: generated, Columns: []string{"Id"}},
			{Kind: "unique", Name: names[1], GeneratedName: generated, Columns: []string{"Code"}},
		}}
		child := &Table{Name: "Orders", Columns: []Column{testColumn("Owner", "INT", "", true)}, Keys: []Key{
			{Kind: "foreign", Name: names[2], GeneratedName: generated, Columns: []string{"Owner"},
				RefNamespace: schema, RefTable: "Account", RefColumns: []string{"Id"}, OnDelete: "CASCADE"},
		}}
		return testCatalog("dameng", schema, parent, child)
	}
	for _, tc := range []struct {
		name      string
		generated bool
		after     [3]string
	}{
		{"generated", true, fresh},
		{"user-defined", false, names},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := catalog("Src", tc.generated, names), testCatalog("dameng", "Dst")
			if tc.generated {
				for _, name := range names {
					dst.Occupied[name] = "CONSTRAINT"
				}
			}
			changes := Build(src, dst, Options{})
			require.Len(t, changes, 3)
			for _, c := range changes {
				require.Equal(t, Applicable, c.Status, c.Reason)
				require.Len(t, c.SQL, 1)
			}
			parent, child, fk := changes[0], changes[1], changes[2]
			require.Equal(t, "Account", parent.Table)
			require.Equal(t, "Orders", child.Table)
			require.Equal(t, "foreign", fk.Kind)
			require.ElementsMatch(t, []string{parent.ID, child.ID}, fk.DependsOn)
			prefix := func(name string) string {
				if tc.generated {
					return ""
				}
				return `CONSTRAINT "` + name + `" `
			}
			require.Contains(t, parent.SQL[0], prefix(names[0])+`PRIMARY KEY ("Id")`)
			require.Contains(t, parent.SQL[0], prefix(names[1])+`UNIQUE ("Code")`)
			require.Equal(t, `ALTER TABLE "Dst"."Orders" ADD `+prefix(names[2])+
				`FOREIGN KEY ("Owner") REFERENCES "Dst"."Account" ("Id") ON DELETE CASCADE`, fk.SQL[0])
			if tc.generated {
				require.NotContains(t, parent.SQL[0], "CONSTRAINT")
			}
			after := catalog("Dst", tc.generated, tc.after)
			changes, views := BuildComparison(src, after, Options{})
			require.Empty(t, changes)
			for _, view := range views {
				require.Equal(t, comparisonSame, view.Status)
				for _, key := range view.Keys {
					require.Equal(t, comparisonSame, key.Status)
					require.Equal(t, tc.generated, key.Expected.GeneratedName)
					require.Equal(t, tc.generated, key.Target.GeneratedName)
				}
			}
			// Different actions must not disappear when constraint IDs change.
			after.Tables["Orders"].Keys[0].OnDelete = "NO ACTION"
			changes = Build(src, after, Options{})
			require.NotEmpty(t, changes)
			for _, c := range changes {
				require.Equal(t, "foreign", c.Kind)
				require.Equal(t, Manual, c.Status)
				require.Empty(t, c.SQL)
			}
		})
	}
	for i, kind := range []string{"primary", "unique", "foreign"} {
		t.Run("user-renamed-"+kind, func(t *testing.T) {
			renamed := names
			renamed[i] = fresh[i]
			changes := Build(catalog("Src", false, names), catalog("Dst", false, renamed), Options{})
			require.NotEmpty(t, changes)
			for _, change := range changes {
				require.Equal(t, kind, change.Kind)
				require.Equal(t, Manual, change.Status)
				require.Empty(t, change.SQL)
			}
		})
	}
}

func TestSchemaCompareDamengNativeGeneratedIDsAreLocal(t *testing.T) {
	// Different databases can assign the same numeric IDs in a different order.
	catalog := func(schema, first, second string) Catalog {
		return testCatalog("dameng", schema, &Table{Name: "Account", Columns: []Column{
			testColumn("Name", "INT", "", false), testColumn("Code", "INT", "", false),
		}, Keys: []Key{
			{Kind: "unique", Name: first, GeneratedName: true, Columns: []string{"Name"}},
			{Kind: "unique", Name: second, GeneratedName: true, Columns: []string{"Code"}},
		}})
	}
	src := catalog("Src", "CONS134218813", "CONS134218814")
	dst := catalog("Dst", "CONS134218814", "CONS134218813")
	require.Empty(t, Build(src, dst, Options{}))

	// If the same ID now refers to a different definition, surface the
	// differing columns once, never an extra and a missing key with one ID.
	dst = catalog("Dst", "CONS134218813", "CONS134218814")
	dst.Tables["Account"].Keys[0].Columns = []string{"Name", "Code"}
	changes, views := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, Manual, changes[0].Status)
	require.Empty(t, changes[0].SQL)
	require.Equal(t, []string{"columns"}, views[0].Keys[0].ChangedFields)
}

func TestSchemaCompareDamengNativeCaseRules(t *testing.T) {
	table := func(name, col, index string) *Table {
		return &Table{Name: name, Columns: []Column{testColumn(col, "INT", "", true)},
			Indexes: []Key{{Name: index, Kind: "index", Columns: []string{col}}}}
	}
	src := testCatalog("dameng", "Src", table("Orders", "LineNo", "Ix_Line"))
	src.Mode = "CASE_SENSITIVE=1"
	dst := testCatalog("dameng", "Dst", table("orders", "LINENO", "IX_LINE"))
	for _, opts := range []Options{{}, {PreserveCase: true}} {
		// Native comparison follows the target instance's policy independently
		// of the case mapping option used by heterogeneous comparisons.
		dst.Mode = "CASE_SENSITIVE=0"
		changes, views := BuildComparison(src, dst, opts)
		require.Empty(t, changes)
		require.Len(t, views, 1)
		require.Equal(t, "orders", views[0].ExpectedName)
		require.Equal(t, "LINENO", views[0].Columns[0].Expected.Name)
		require.Equal(t, comparisonSame, views[0].Keys[0].Status)
		dst.Mode = "CASE_SENSITIVE=1"
		changes, views = BuildComparison(src, dst, opts)
		require.Len(t, views, 2)
		require.Len(t, changes, 2)
		for _, change := range changes {
			require.Equal(t, Manual, change.Status)
			require.Empty(t, change.SQL)
		}
	}
	// A missing column keeps the source spelling. SQL for existing objects
	// must use actual target spelling, including index column references.
	dst.Mode = "CASE_SENSITIVE=0"
	dst.Tables["orders"].Indexes = nil
	src.Tables["Orders"].Columns = append(src.Tables["Orders"].Columns, testColumn("Memo", "INT", "", true))
	changes := Build(src, dst, Options{Tables: []string{"ORDERS"}})
	require.Len(t, changes, 2)
	require.Equal(t, []string{`ALTER TABLE "Dst"."orders" ADD COLUMN "Memo" integer`}, changes[0].SQL)
	require.Equal(t, []string{`CREATE INDEX "Dst"."Ix_Line" ON "Dst"."orders" ("LINENO")`}, changes[1].SQL)

	for _, kind := range []string{"table", "column", "index"} {
		t.Run("collision-"+kind, func(t *testing.T) {
			orders := table("Orders", "LineNo", "Ix_Line")
			src := testCatalog("dameng", "Src", orders)
			src.Mode = "CASE_SENSITIVE=1"
			switch kind {
			case "table":
				src.Tables["orders"] = table("orders", "Item", "Ix_Item")
			case "column":
				orders.Columns = append(orders.Columns, testColumn("lineno", "INT", "", true))
			case "index":
				orders.Indexes = append(orders.Indexes, Key{Name: "ix_line", Kind: "index", Columns: []string{"LineNo"}})
			}
			dst := testCatalog("dameng", "Dst")
			dst.Mode = "CASE_SENSITIVE=0"
			changes, views := BuildComparison(src, dst, Options{PreserveCase: true})
			require.NotEmpty(t, changes)
			for _, change := range changes {
				require.Equal(t, Manual, change.Status)
				require.Empty(t, change.SQL)
				require.Contains(t, change.Reason, "同一目标名称")
			}
			for _, view := range views {
				require.Equal(t, comparisonReview, view.Status)
			}
			dst.Mode = "CASE_SENSITIVE=1"
			changes = Build(src, dst, Options{})
			require.NotEmpty(t, changes)
			for _, change := range changes {
				require.Equal(t, Applicable, change.Status, change.Reason)
			}
			require.Contains(t, changes[0].SQL[0], `CREATE TABLE "Dst"."Orders"`)
			require.Contains(t, changes[0].SQL[0], `"LineNo" integer`)
		})
	}
}
