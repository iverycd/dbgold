package diff

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSchemaCompareAlignedColumnsAndIndependentChanges(t *testing.T) {
	amount := testColumn("amount", "numeric", "numeric(12,2)", false)
	current := testColumn("amount", "numeric", "numeric(10,2)", true)
	want, old := "3", "2"
	amount.Default, current.Default = &want, &old
	amount.Comment, current.Comment = "含税", "未税"
	id := testColumn("id", "int4", "integer", false)
	note := testColumn("note", "text", "text", true)
	src := testCatalog("postgres", "src", &Table{Name: "orders", Columns: []Column{id, amount, note}})
	dst := testCatalog("postgres", "dst", &Table{Name: "orders", Columns: []Column{
		testColumn("z", "text", "text", true), current, id, testColumn("a", "text", "text", true),
	}})
	changes, tables := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 5)
	require.Len(t, tables, 1)
	view := tables[0]
	require.Equal(t, "different", view.Status)
	require.Len(t, view.Columns, 5)
	columns := view.Columns
	require.Equal(t, "id", columns[0].Target.Name)
	require.Equal(t, "same", columns[0].Status)
	require.Empty(t, columns[0].ChangedFields)
	require.Empty(t, columns[0].ChangeIDs)
	require.Equal(t, "amount", columns[1].Source.Name)
	require.Equal(t, "numeric(12,2)", columns[1].Expected.Type)
	require.Equal(t, "numeric(10,2)", columns[1].Target.Type)
	require.Equal(t, "含税", columns[1].Expected.Comment)
	require.Equal(t, "未税", columns[1].Target.Comment)
	require.Equal(t, []string{"type", "nullable", "default", "comment"}, columns[1].ChangedFields)
	require.Equal(t, []string{changeID("orders", "column_definition", "amount"), changeID("orders", "column_comment", "amount")}, columns[1].ChangeIDs)
	require.Equal(t, "missing", columns[2].Status)
	require.Nil(t, columns[2].Target)
	require.Equal(t, "extra", columns[3].Status)
	require.Nil(t, columns[3].Source)
	require.Equal(t, "z", columns[3].Target.Name)
	require.Equal(t, "a", columns[4].Target.Name)
	ids := []string{}
	for _, change := range changes {
		ids = append(ids, change.ID)
		if change.Kind == "column_definition" {
			require.Equal(t, Manual, change.Status)
			require.Empty(t, change.SQL)
		}
		if change.Kind == "column_comment" {
			require.Equal(t, Applicable, change.Status)
		}
	}
	require.ElementsMatch(t, ids, view.ChangeIDs)
}

func TestSchemaCompareHighlightsOnlySemanticDifferences(t *testing.T) {
	id := testColumn("ID", "int", "int(11)", false)
	id.Extra = "auto_increment"
	currentID := testColumn("id", "int4", "integer", false)
	currentID.Identity = "d"
	text := testColumn("Memo", "varchar", "varchar(40)", true)
	text.Length = 40
	text.Charset, text.Collation = "utf8mb4", "utf8mb4_bin"
	currentText := testColumn("memo", "varchar", "character varying(40)", true)
	raw, cast := "Hi", "'Hi'::character varying"
	text.Default, currentText.Default = &raw, &cast
	src := testCatalog("mysql", "src", &Table{Name: "Orders", Columns: []Column{id, text},
		Indexes: []Key{{Name: "ByMemo", Kind: "index", Method: "BTREE", Columns: []string{"Memo"}}}})
	dst := testCatalog("postgres", "dst", &Table{Name: "orders", Columns: []Column{currentID, currentText},
		Indexes: []Key{{Name: "renamed_idx", Kind: "index", Columns: []string{"memo"}}}})
	changes, views := BuildComparison(src, dst, Options{})
	require.Empty(t, changes)
	require.Len(t, views, 1)
	view := views[0]
	require.Equal(t, "same", view.Status)
	require.Equal(t, "Orders", view.SourceName)
	require.Equal(t, "orders", view.ExpectedName)
	require.Equal(t, "orders", view.TargetName)
	require.Equal(t, "int(11)", view.Columns[0].Source.Type)
	require.Equal(t, "int", view.Columns[0].Expected.Type)
	require.Equal(t, "integer", view.Columns[0].Target.Type)
	require.Equal(t, "same", view.Columns[0].Status)
	require.Equal(t, "same", view.Columns[1].Status)
	require.Empty(t, view.Columns[1].ChangedFields)
	require.Equal(t, "same", view.Keys[0].Status)
	require.Equal(t, "bymemo", view.Keys[0].Expected.Name)
	require.Equal(t, "renamed_idx", view.Keys[0].Target.Name)
	require.Len(t, view.Properties, 1) // No MySQL storage options on PostgreSQL.

	for _, tc := range []struct {
		field  string
		change func(*Column)
	}{
		{"type", func(c *Column) { c.FormattedType = "character varying(55)" }},
		{"nullable", func(c *Column) { c.IsNullable = false }},
		{"default", func(c *Column) { c.Default = nil }},
		{"comment", func(c *Column) { c.Comment = "附注" }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			col := currentText
			tc.change(&col)
			dst.Tables["orders"].Columns[1] = col
			changes, views := BuildComparison(src, dst, Options{})
			require.Len(t, changes, 1)
			require.Equal(t, []string{tc.field}, views[0].Columns[1].ChangedFields)
			require.Equal(t, []string{changes[0].ID}, views[0].Columns[1].ChangeIDs)
		})
	}
}

func TestSchemaCompareKeyAndPropertyChanges(t *testing.T) {
	id := testColumn("id", "int", "int", false)
	fk := Key{Name: "fk", Kind: "foreign", Columns: []string{"id"}, RefNamespace: "src", RefTable: "parent", RefColumns: []string{"id"}, OnDelete: "RESTRICT"}
	currentFK := fk
	currentFK.RefNamespace, currentFK.RefTable, currentFK.OnDelete = "dst", "other", "CASCADE"
	index := Key{Name: "ix", Kind: "index", Columns: []string{"id"}}
	currentIndex := index
	currentIndex.Descending = []bool{true}
	src := testCatalog("mysql", "src", &Table{Name: "t", Engine: "InnoDB", Charset: "utf8mb4", Collation: "utf8mb4_bin",
		Comment: "注释", Columns: []Column{id}, Keys: []Key{fk}, Indexes: []Key{index}})
	dst := testCatalog("mysql", "dst", &Table{Name: "t", Engine: "InnoDB", Charset: "utf8mb4", Collation: "utf8mb4_general_ci",
		Columns: []Column{id}, Keys: []Key{currentFK}, Indexes: []Key{currentIndex}})
	changes, tables := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 4)
	view := tables[0]
	require.Equal(t, "same", view.Columns[0].Status)
	require.Equal(t, []string{"ref_table", "on_delete"}, view.Keys[0].ChangedFields)
	require.Equal(t, []string{"descending"}, view.Keys[1].ChangedFields)
	require.Equal(t, []string{changeID("t", "foreign", "fk")}, view.Keys[0].ChangeIDs)
	require.Len(t, view.Properties, 4)
	comment := view.Properties[0]
	require.Equal(t, "注释", *comment.Source)
	require.Equal(t, "", *comment.Target)
	require.Equal(t, []string{changeID("t", "table_comment", "")}, comment.ChangeIDs)
	require.Equal(t, "same", view.Properties[1].Status)
	require.Equal(t, "same", view.Properties[2].Status)
	require.Equal(t, "different", view.Properties[3].Status)
	require.Equal(t, []string{changeID("t", "table_definition", "")}, view.Properties[3].ChangeIDs)
	body, err := json.Marshal(view)
	require.NoError(t, err)
	require.Contains(t, string(body), `"ref_table":"other"`)
	require.Contains(t, string(body), `"target":""`)
	require.Contains(t, string(body), `"nullable":false`)
}

func TestSchemaCompareSingleSidedAndUnknownTables(t *testing.T) {
	id := testColumn("RowID", "int", "int", false)
	other := testColumn("Row_ID", "int", "int", true)
	pk := Key{Name: "PRIMARY", Kind: "primary", Columns: []string{"RowID"}}
	src := testCatalog("mysql", "src", &Table{Name: "Orders", Columns: []Column{id, other}, Keys: []Key{pk}}, &Table{Name: "omit"})
	dst := testCatalog("dameng", "dst", &Table{Name: "ARCHIVE", Columns: []Column{other}, Indexes: []Key{{Name: "idx", Kind: "index"}}, Unsupported: "分区表需要手工处理"},
		&Table{Name: "IGNORED"})
	changes, views := BuildComparison(src, dst, Options{Tables: []string{"Orders", "ARCHIVE", "unknown"}})
	require.Len(t, changes, 3)
	require.Len(t, views, 3)
	require.Equal(t, "missing", views[0].Status)
	require.True(t, views[0].TargetMissing)
	require.Equal(t, "ORDERS", views[0].ExpectedName)
	require.Equal(t, "ROW_ID_2", views[0].Columns[0].Expected.Name)
	require.Nil(t, views[0].Columns[0].Target)
	require.Equal(t, []string{"ROW_ID_2"}, views[0].Keys[0].Expected.Columns)
	require.Equal(t, "missing", views[0].Keys[0].Status)
	require.Len(t, views[0].ChangeIDs, 1)
	require.Equal(t, changeID("ORDERS", "table_missing", ""), views[0].ChangeIDs[0])
	require.Equal(t, "extra", views[1].Status)
	require.False(t, views[1].TargetMissing)
	require.Equal(t, "分区表需要手工处理", views[1].Reason)
	require.Equal(t, "ARCHIVE", views[1].TargetName)
	require.Equal(t, "Row_ID", views[1].Columns[0].Target.Name)
	require.Nil(t, views[1].Columns[0].Source)
	require.Equal(t, "idx", views[1].Keys[0].Target.Name)
	require.Equal(t, "review", views[2].Status)
	require.False(t, views[2].TargetMissing)
	require.Equal(t, "unknown", views[2].ExpectedName)
	require.Contains(t, views[2].Reason, "未找到")
	require.Empty(t, views[2].Columns)
	require.NotNil(t, views[2].Columns)
}

func TestSchemaCompareMissingTableWithManualReview(t *testing.T) {
	table := &Table{Name: "ACT_FLOW_CATEGORY", Columns: []Column{
		testColumn("ROWGUID", "", "VARCHAR(200 BYTE)", false),
		testColumn("ORDERNUMBER", "INT", "", true),
	}}
	src := testCatalog("dameng", "src", table)
	dst := testCatalog("vastbase", "dst")
	opts := Options{Tables: []string{table.Name}}
	changes, views := BuildComparison(src, dst, opts)
	require.Len(t, views, 1)
	view := views[0]
	require.True(t, view.TargetMissing)
	require.Equal(t, comparisonReview, view.Status)
	require.Contains(t, view.Reason, "rowguid")
	require.Contains(t, view.Columns[0].Reason, "字节")
	require.Empty(t, view.Columns[1].Reason)
	require.Len(t, changes, 1)
	require.Equal(t, Manual, changes[0].Status)
	require.Empty(t, changes[0].SQL)
	body, err := json.Marshal(view)
	require.NoError(t, err)
	require.Contains(t, string(body), `"target_missing":true`)

	table.Unsupported = "分区表需要手工处理"
	_, views = BuildComparison(src, dst, opts)
	require.True(t, views[0].TargetMissing)
	require.Equal(t, table.Unsupported, views[0].Reason)

	dst.Occupied["act_flow_category"] = "VIEW"
	_, views = BuildComparison(src, dst, opts)
	require.False(t, views[0].TargetMissing)
	require.Contains(t, views[0].Reason, "占用")
	body, err = json.Marshal(views[0])
	require.NoError(t, err)
	require.NotContains(t, string(body), `"target_missing"`)

	table.Unsupported = ""
	delete(dst.Occupied, "act_flow_category")
	dst.Tables["act_flow_category"] = &Table{Name: "act_flow_category", Columns: []Column{testColumn("ordernumber", "int4", "integer", true)}}
	changes, views = BuildComparison(src, dst, opts)
	require.False(t, views[0].TargetMissing)
	require.Equal(t, comparisonReview, views[0].Status)
	require.Equal(t, "column_missing", changes[0].Kind)
}

func TestSchemaCompareBlockedAndUnverifiableRows(t *testing.T) {
	id := testColumn("id", "int", "int", false)
	src := testCatalog("mysql", "src", &Table{Name: "Orders", Columns: []Column{id}}, &Table{Name: "orders", Columns: []Column{id}})
	dst := testCatalog("postgres", "dst", &Table{Name: "orders", Columns: []Column{testColumn("id", "text", "text", true)}})
	changes, views := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 2)
	require.Len(t, views, 2)
	require.NotEqual(t, views[0].SourceName, views[1].SourceName)
	require.NotEqual(t, views[0].ChangeIDs[0], views[1].ChangeIDs[0])
	for _, view := range views {
		require.Equal(t, "review", view.Status)
		require.Contains(t, view.Reason, "多个源表")
		require.Equal(t, "review", view.Columns[0].Status)
		require.Empty(t, view.Columns[0].ChangedFields)
	}
	other := testColumn("ID", "int", "int", false)
	src = testCatalog("mysql", "src", &Table{Name: "Orders", Columns: []Column{id, other}, Keys: []Key{{Kind: "primary", Columns: []string{"ID"}}}})
	changes, views = BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, "review", views[0].Status)
	require.Len(t, views[0].Columns, 2)
	require.Nil(t, views[0].Columns[1].Expected)
	require.Empty(t, views[0].Columns[0].ChangedFields)

	id.Unsupported = "生成列定义不可见"
	src = testCatalog("postgres", "src", &Table{Name: "orders", Columns: []Column{id}})
	dst.Tables["orders"].Columns = []Column{id}
	changes, views = BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, "review", views[0].Status)
	require.Equal(t, "review", views[0].Columns[0].Status)
	require.Empty(t, views[0].Columns[0].ChangedFields)
	require.Contains(t, views[0].Columns[0].Reason, id.Unsupported)
}

func TestSchemaCompareCreateSharesOnlyRelevantChangeIDs(t *testing.T) {
	id := testColumn("id", "int4", "integer", false)
	note := testColumn("note", "text", "text", true)
	note.Comment = "说明"
	src := testCatalog("postgres", "src", &Table{Name: "orders", Comment: "订单", Columns: []Column{id, note},
		Keys:    []Key{{Name: "pk", Kind: "primary", Columns: []string{"id"}}},
		Indexes: []Key{{Name: "idx", Kind: "index", Columns: []string{"note"}}}})
	dst := testCatalog("postgres", "dst")
	changes, tables := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 4)
	view := tables[0]
	create := changeID("orders", "table_missing", "")
	require.Equal(t, []string{create}, view.Columns[0].ChangeIDs)
	require.Equal(t, []string{create, changeID("orders", "column_comment", "note")}, view.Columns[1].ChangeIDs)
	require.Equal(t, []string{create}, view.Keys[0].ChangeIDs)
	require.Equal(t, []string{changeID("orders", "index", "idx")}, view.Keys[1].ChangeIDs)
	require.Equal(t, []string{changeID("orders", "table_comment", "")}, view.Properties[0].ChangeIDs)
	for _, change := range changes {
		if change.ID != create {
			require.Equal(t, []string{create}, change.DependsOn)
		}
	}
	src.Tables["orders"].Columns[0].Unsupported = "定义不可见"
	changes, tables = BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, Manual, changes[0].Status)
	require.Equal(t, []string{create}, tables[0].ChangeIDs)
	require.Len(t, tables[0].Columns, 2)
	require.Len(t, tables[0].Keys, 2)
	require.Contains(t, tables[0].Reason, "定义不可见")
}

func TestSchemaCompareColumnCommentReadOnceAndPreservesTargetCase(t *testing.T) {
	srcCol := testColumn("Memo", "varchar", "varchar(40)", true)
	dstCol := testColumn("memo", "varchar", "varchar(40)", true)
	srcCol.Comment = "备注"
	src := testCatalog("mysql", "src", &Table{Name: "Orders", Columns: []Column{srcCol}})
	dst := testCatalog("mysql", "dst", &Table{Name: "orders", Columns: []Column{dstCol}})
	dst.CaseMode = 1
	reads := 0
	changes, tables := BuildComparison(src, dst, Options{MySQLColumnComment: func(table, column, comment string) (string, error) {
		reads++
		require.Equal(t, "orders", table)
		require.Equal(t, "memo", column)
		require.Equal(t, "备注", comment)
		return "DDL", nil
	}})
	require.Equal(t, 1, reads)
	require.Len(t, changes, 1)
	require.Equal(t, []string{"DDL"}, changes[0].SQL)
	require.Equal(t, []string{"comment"}, tables[0].Columns[0].ChangedFields)
	require.Equal(t, "Memo", tables[0].Columns[0].Source.Name)
	require.Equal(t, "memo", tables[0].Columns[0].Expected.Name)
	require.Equal(t, "memo", tables[0].Columns[0].Target.Name)
}

func TestSchemaCompareReviewHighlightsOnlyVisibleDifferences(t *testing.T) {
	col := testColumn("total", "int4", "integer", true)
	col.Generated = "amount * 2"
	hidden := testColumn("total", "int4", "integer", false)
	hidden.Unsupported = "生成列定义不可见"
	check := Key{Name: "positive", Kind: "check", Definition: "CHECK (total > 0)", Unsupported: "检查约束需要手工处理"}
	current := check
	current.Definition = "CHECK (total >= 0)"
	src := testCatalog("postgres", "src", &Table{Name: "orders", Columns: []Column{col}, Keys: []Key{check}})
	dst := testCatalog("postgres", "dst", &Table{Name: "orders", Columns: []Column{hidden}, Keys: []Key{current}})
	changes, tables := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 2)
	for _, change := range changes {
		require.Equal(t, Manual, change.Status)
	}
	view := tables[0]
	require.Equal(t, "review", view.Columns[0].Status)
	require.Equal(t, hidden.Unsupported, view.Columns[0].Reason)
	require.Equal(t, []string{"nullable"}, view.Columns[0].ChangedFields)
	require.Equal(t, "review", view.Keys[0].Status)
	require.Equal(t, []string{"definition"}, view.Keys[0].ChangedFields)
	dst.Tables["orders"].Keys[0].Definition = ""
	_, tables = BuildComparison(src, dst, Options{})
	require.Equal(t, "review", tables[0].Keys[0].Status)
	require.Empty(t, tables[0].Keys[0].ChangedFields)
}
