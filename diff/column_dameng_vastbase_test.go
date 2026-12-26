package diff

import (
	"testing"

	"dbgold/datamigrate/source"

	"github.com/stretchr/testify/require"
)

func TestSchemaCompareDamengPGColumnDefaults(t *testing.T) {
	for _, product := range source.PGFamilyProducts() {
		t.Run(product, func(t *testing.T) {
			column := func(name, typ, def string) Column {
				c := testColumn(name, "", typ, false)
				c.Default = &def
				return c
			}
			dm := testCatalog("dameng", "App", &Table{Name: "ITEMS", Columns: []Column{
				column("AMOUNT", "NUMBER(12,2)", "0"),
				column("TITLE", "VARCHAR2(32 CHAR)", "'O''Brien'"),
			}})
			pg := testCatalog(product, "public", &Table{Name: "items", Columns: []Column{
				column("amount", "numeric(12,2)", "0.00::numeric"),
				column("title", "character varying(32)", "'O''Brien'::character varying"),
			}})
			for _, pair := range [][2]Catalog{{dm, pg}, {pg, dm}} {
				src, dst := pair[0], pair[1]
				opts := Options{CharInLength: true}
				changes, views := BuildComparison(src, dst, opts)
				require.Empty(t, changes)
				require.Equal(t, comparisonSame, views[0].Columns[0].Status)
				changes = Build(src, testCatalog(dst.Product, dst.Namespace), opts)
				require.Len(t, changes, 1)
				require.Equal(t, Applicable, changes[0].Status)
				require.Contains(t, changes[0].SQL[0], "DEFAULT 'O''Brien'")
				require.NotContains(t, changes[0].SQL[0], "::")
			}
			for _, tc := range []struct {
				col int
				def string
			}{{0, "0::text"}, {1, "'x'::integer"}, {1, "custom_fn()"}} {
				key := &pg.Tables["items"].Columns[tc.col]
				old := key.Default
				key.Default = &tc.def
				changes, views := BuildComparison(pg, dm, Options{CharInLength: true})
				require.Len(t, changes, 1)
				require.Equal(t, comparisonReview, views[0].Columns[tc.col].Status)
				require.Empty(t, changes[0].SQL)
				key.Default = old
			}
			dm.Tables["ITEMS"].Columns[1].FormattedType = "VARCHAR2(32 BYTE)"
			changes, _ := BuildComparison(dm, pg, Options{})
			require.Len(t, changes, 1)
			require.Contains(t, changes[0].Reason, "字节")
			require.NotContains(t, changes[0].Reason, "Vastbase")
			require.Empty(t, changes[0].SQL)
		})
	}
}

func TestDamengVastbaseColumnEquivalence(t *testing.T) {
	for _, tc := range []struct {
		dm, vb, dmDefault, vbDefault string
	}{
		{"INT", "int4", "0", "(0)"},
		{"BIGINT", "int8", "-20", "'-20'::bigint"},
		{"NUMBER(12, 2)", "numeric(12,2)", "0", "0.00::numeric"},
		{"DECIMAL(8)", "numeric(8,0)", "1", "'1.0'::numeric"},
		{"VARCHAR2(32 CHAR)", "character varying(32)", "'O''Brien'", "'O''Brien'::character varying"},
		{"CHAR(3 CHAR)", "character(3)", "'yes'", "'yes'::bpchar"},
		{"CLOB", "text", "'NULL'", "'NULL'::text"},
		{"BLOB", "bytea", "", ""},
		{"DOUBLE", "float8", "1e-2", "0.01"},
		{"REAL", "float4", "", ""},
		{"DATE", "date", "CURRENT_DATE", "current_date"},
		{"TIME(0)", "time(0) without time zone", "CURRENT_TIME", "current_time"},
		{"TIME(6)", "time without time zone", "", ""},
		{"TIMESTAMP(6)", "timestamp without time zone", "CURRENT_TIMESTAMP", "now()"},
		{"DATETIME(3)", "timestamp(3) without time zone", "CURRENT_TIMESTAMP(3)", "current_timestamp(3)"},
	} {
		t.Run(tc.dm, func(t *testing.T) {
			// FormattedType alone must retain size, scale and time precision.
			dm, vb := testColumn("A", "", tc.dm, false), testColumn("A", "", tc.vb, false)
			if tc.dmDefault != "" {
				dm.Default, vb.Default = &tc.dmDefault, &tc.vbDefault
			}
			for _, direction := range []struct {
				from, to string
				src, dst Column
			}{{"dameng", "vastbase", dm, vb}, {"vastbase", "dameng", vb, dm}} {
				source := testCatalog(direction.from, "src", &Table{Name: "T", Columns: []Column{direction.src}})
				target := testCatalog(direction.to, "dst", &Table{Name: "T", Columns: []Column{direction.dst}})
				changes, views := BuildComparison(source, target, Options{})
				require.Empty(t, changes, "%s -> %s", direction.from, direction.to)
				require.Equal(t, comparisonSame, views[0].Columns[0].Status)
				require.Equal(t, direction.dst.Default, views[0].Columns[0].Target.Default)
			}
		})
	}
}

func TestDamengVastbaseColumnDifferences(t *testing.T) {
	for _, tc := range []struct{ dm, vb string }{
		{"NUMBER(12,2)", "numeric(12,3)"},
		{"NUMBER(12,2)", "numeric(13,2)"},
		{"VARCHAR2(5 CHAR)", "character varying(4)"},
		{"TIMESTAMP(0)", "timestamp(6) without time zone"},
		{"TIME(0)", "time without time zone"},
	} {
		src := testCatalog("dameng", "src", &Table{Name: "T", Columns: []Column{testColumn("A", "", tc.dm, false)}})
		dst := testCatalog("vastbase", "dst", &Table{Name: "T", Columns: []Column{testColumn("A", "", tc.vb, false)}})
		for _, pair := range [][2]Catalog{{src, dst}, {dst, src}} {
			changes, views := BuildComparison(pair[0], pair[1], Options{})
			require.Len(t, changes, 1)
			require.Equal(t, Manual, changes[0].Status)
			require.Empty(t, changes[0].SQL)
			require.Equal(t, comparisonDifferent, views[0].Columns[0].Status, "%+v", changes)
			require.Equal(t, []string{"type"}, views[0].Columns[0].ChangedFields)
		}
	}
}

func TestDamengVastbaseColumnReviewOnEitherSide(t *testing.T) {
	for _, tc := range []struct{ dm, vb string }{
		{"TEXT", "jsonb"},
		{"TEXT", "custom_array[]"},
		{"NUMBER(1)", "boolean"},
		{"TIMESTAMP", "timestamp with time zone"},
		{"TIMESTAMP(9)", "timestamp"},
		{"NUMBER(38,2)", "numeric(40,2)"},
		{"NUMBER", "numeric"},
		{"VARCHAR2(32 BYTE)", "character varying(32)"},
		{"VARCHAR2(32)", "character varying(32)"},
	} {
		src := testCatalog("dameng", "src", &Table{Name: "T", Columns: []Column{testColumn("A", "", tc.dm, true)}})
		dst := testCatalog("vastbase", "dst", &Table{Name: "T", Columns: []Column{testColumn("A", "", tc.vb, true)}})
		for _, pair := range [][2]Catalog{{src, dst}, {dst, src}} {
			changes, views := BuildComparison(pair[0], pair[1], Options{})
			require.Len(t, changes, 1)
			require.Equal(t, comparisonReview, views[0].Columns[0].Status, "%+v", changes)
			require.NotEmpty(t, views[0].Columns[0].Reason)
			require.Empty(t, changes[0].SQL)
		}
	}
}

func TestDamengVastbaseColumnDDL(t *testing.T) {
	dm, vb := testCatalog("dameng", "dm"), testCatalog("vastbase", "vb")
	note := testColumn("note", "varchar", "character varying(32)", false)
	note.Length = 32
	text := "'O''Brien'::character varying"
	note.Default = &text
	for _, tc := range []struct {
		options Options
		want    string
	}{
		{Options{CharInLength: true}, "varchar2(32 char)"},
		{Options{UseNvarchar2: true}, "nvarchar2(32)"},
	} {
		projected := projectColumn(note, "NOTE", vb, dm, tc.options)
		require.Empty(t, projected.reason)
		require.Equal(t, `"NOTE" `+tc.want+" DEFAULT 'O''Brien' NOT NULL", projected.body)
	}
	require.NotEmpty(t, projectColumn(note, "NOTE", vb, dm, Options{}).reason)
	dm.Mode = "CASE_SENSITIVE=1\nLENGTH_IN_CHAR=1\nNUMBER_MODE=0"
	require.Contains(t, projectColumn(note, "NOTE", vb, dm, Options{}).body, "varchar2(32 char)")

	code := testColumn("CODE", "VARCHAR", "VARCHAR(32 CHAR)", true)
	code.Length, code.DataLength, code.CharUsed = 32, 128, "C"
	require.Equal(t, `"code" character varying(32)`, projectColumn(code, "code", dm, vb, Options{}).body)
	code.CharUsed = "B"
	require.Empty(t, projectColumn(code, "code", dm, vb, Options{}).body)
}

func TestDamengVastbaseColumnDefaultsAndDependencies(t *testing.T) {
	col := testColumn("A", "int4", "integer", true)
	target := testColumn("A", "INT", "INT", true)
	want, actual := "1", "2"
	col.Default, target.Default = &want, &actual
	src := testCatalog("vastbase", "src", &Table{Name: "T", Columns: []Column{col}})
	dst := testCatalog("dameng", "dst", &Table{Name: "T", Columns: []Column{target}})
	changes, views := BuildComparison(src, dst, Options{})
	require.Len(t, changes, 1)
	require.Equal(t, comparisonDifferent, views[0].Columns[0].Status)
	require.Equal(t, []string{"default"}, views[0].Columns[0].ChangedFields)

	actual = "custom_fn()"
	src.Tables["T"].Columns[0].Comment = "说明"
	src.Tables["T"].Indexes = []Key{{Name: "IA", Kind: "index", Columns: []string{"A"}}}
	changes, views = BuildComparison(src, dst, Options{})
	require.Equal(t, comparisonReview, views[0].Columns[0].Status)
	require.Len(t, changes, 3)
	for _, item := range changes {
		require.Equal(t, Manual, item.Status)
		require.Empty(t, item.SQL)
	}
}

func TestDamengVastbaseColumnNeverCopiesUnsafeDDL(t *testing.T) {
	for _, def := range []string{"nextval('seq')", "NULL::int + 2", "now() + interval '1 day'", "1; SELECT 2", "'1'::text", "'1'::numeric(5,1)"} {
		c := testColumn("a", "int4", "integer", true)
		c.Default = &def
		src := testCatalog("vastbase", "src", &Table{Name: "t", Columns: []Column{c}})
		changes := Build(src, testCatalog("dameng", "dst"), Options{})
		require.Len(t, changes, 1)
		require.Equal(t, Manual, changes[0].Status)
		require.Contains(t, changes[0].Reason, "默认表达式")
		require.Empty(t, changes[0].SQL)
	}
	for _, attr := range []func(*Column){
		func(c *Column) { c.Extra = "auto_increment" },
		func(c *Column) { c.Identity = "d" },
		func(c *Column) { c.Generated = "a * 2" },
		func(c *Column) { c.TypeSchema = "app" },
		func(c *Column) { c.TypeKind = "d" },
		func(c *Column) { c.Collation = "my_collation" },
	} {
		for _, pair := range [][2]string{{"dameng", "vastbase"}, {"vastbase", "dameng"}} {
			c := testColumn("a", "integer", "integer", true)
			attr(&c)
			projected := projectColumn(c, "a", testCatalog(pair[0], "src"), testCatalog(pair[1], "dst"), Options{})
			require.NotEmpty(t, projected.reason)
			require.Empty(t, projected.body)
		}
	}
}

func TestDamengVastbaseNumericStorageRequiresReview(t *testing.T) {
	dm := testCatalog("dameng", "src", &Table{Name: "T", Columns: []Column{testColumn("A", "REAL", "REAL", true)}})
	vb := testCatalog("vastbase", "dst", &Table{Name: "t", Columns: []Column{testColumn("a", "float4", "real", true)}})
	dm.Mode = "NUMBER_MODE=1"
	for _, pair := range [][2]Catalog{{dm, vb}, {vb, dm}} {
		changes, views := BuildComparison(pair[0], pair[1], Options{})
		require.Len(t, changes, 1)
		require.Equal(t, comparisonReview, views[0].Columns[0].Status)
		require.Empty(t, changes[0].SQL)
	}
	dm.Mode = "NUMBER_MODE=0"
	require.Empty(t, Build(dm, vb, Options{}))
	dm.Tables["T"].Columns[0].DataLength = 22
	require.Equal(t, Manual, Build(dm, vb, Options{})[0].Status)
}
