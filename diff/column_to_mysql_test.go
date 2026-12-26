package diff

import (
	"strings"
	"testing"

	"dbgold/datamigrate/source"

	"github.com/stretchr/testify/require"
)

func mysqlColumnDestination() Catalog {
	dst := testCatalog("mysql", "app")
	dst.MySQLVersion, dst.MySQLCharset, dst.MySQLCollation = "8.0.36", "utf8mb4", "utf8mb4_bin"
	return dst
}

func TestSchemaCompareToMySQLColumnRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		product, native, defaultSQL, mapped, storedType, storedDefault string
	}{
		{"postgres", "int2", "(0)", "smallint", "smallint(6)", "0"},
		{"postgres", "int4", "'-12'::integer", "int", "integer(11)", "-12"},
		{"postgres", "int8", "-9223372036854775808", "bigint", "bigint(20)", "-9223372036854775808"},
		{"postgres", "numeric(12,2)", "1.20::numeric", "decimal(12,2)", "numeric(12, 2)", "1.2"},
		{"postgres", "numeric(9)", "10", "int", "int", "10"},
		{"postgres", "numeric(18,0)", "10", "bigint", "bigint", "10"},
		{"postgres", "numeric(4,4)", "'0.25'::numeric", "decimal(4,4)", "decimal(4,4)", "0.2500"},
		{"postgres", "character varying(32)", "'O''Brien'::character varying", "varchar(32)", "varchar(32)", "O'Brien"},
		{"postgres", "character(4)", "'NULL'::bpchar", "char(4)", "char(4)", "NULL"},
		{"postgres", "varchar(8)", "NULL::character varying", "varchar(8)", "varchar(8)", ""},
		{"postgres", "time(0) without time zone", "'09:08:07'", "time(0)", "time", "09:08:07"},
		{"postgres", "timestamp(3) without time zone", "now()", "datetime(3)", "datetime(3)", "current_timestamp(3)"},
		{"postgres", "timestamp(3) without time zone", "'2025-01-01 11:30:45.1'::timestamp without time zone", "datetime(3)", "datetime(3)", "2025-01-01 11:30:45.1"},
		{"postgres", "timestamp without time zone", "'2025-01-01 11:30:45'::timestamp without time zone", "datetime(6)", "datetime(6)", "2025-01-01 11:30:45.000000"},
		{"postgres", "date", "'2024-02-29'::date", "date", "date", "2024-02-29"},
		{"postgres", "bytea", "", "longblob", "longblob", ""},
		{"dameng", "INT", "-1", "int", "int(11)", "-1"},
		{"dameng", "NUMBER(32, 8)", "1e-3", "decimal(32,8)", "decimal(32,8)", "0.00100000"},
		{"dameng", "NUMBER(10)", "1", "decimal(10,0)", "decimal(10,0)", "1"},
		{"dameng", "VARCHAR2(20 CHAR)", "'中文'", "varchar(20)", "varchar(20)", "中文"},
		{"dameng", "TIMESTAMP(6)", "CURRENT_TIMESTAMP", "datetime(6)", "datetime(6)", "CURRENT_TIMESTAMP(6)"},
		{"dameng", "TIME", "", "time", "time", ""},
		{"dameng", "CLOB", "", "longtext", "longtext", ""},
	} {
		t.Run(tc.product+"/"+tc.native, func(t *testing.T) {
			col := testColumn("X", "", tc.native, true)
			if tc.defaultSQL != "" {
				col.Default = &tc.defaultSQL
			}
			dst := mysqlColumnDestination()
			dst.MySQLExisting = true
			want := projectColumn(col, "x", testCatalog(tc.product, "src"), dst, Options{})
			require.Empty(t, want.reason)
			require.Equal(t, tc.mapped, want.definition.Type)
			require.Contains(t, want.body, "`x` "+tc.mapped+" NULL")
			cur := testColumn("x", "", tc.storedType, true)
			if tc.storedDefault != "" {
				cur.Default = &tc.storedDefault
			}
			if strings.HasPrefix(strings.ToUpper(tc.storedDefault), "CURRENT_TIMESTAMP") {
				cur.Extra = "DEFAULT_GENERATED"
			}
			if want.definition.Charset != "" {
				cur.Charset, cur.Collation = dst.MySQLCharset, dst.MySQLCollation
			}
			expected, actual, issue := compareToMySQLColumn(want, cur)
			require.Empty(t, issue)
			require.Empty(t, columnDifferences("mysql", expected.definition, actual, false), "%+v vs %+v", expected.definition, actual)
			if tc.storedDefault == "" {
				require.NotContains(t, want.body, "DEFAULT")
			}
		})
	}
}

func TestSchemaCompareToMySQLQuotedTextAndExistingTable(t *testing.T) {
	for _, product := range append(source.PGFamilyProducts(), "dameng") {
		t.Run(product, func(t *testing.T) {
			src := testCatalog(product, "src")
			dst := mysqlColumnDestination()
			dst.MySQLVersion = "8.4.2"
			col := testColumn("name", "varchar", "character varying(20)", false)
			def := "'O''Brien'::character varying"
			if product == "dameng" {
				col.DataType, col.FormattedType, col.CharUsed = "VARCHAR2", "VARCHAR2(20 CHAR)", "C"
				def = "'O''Brien'"
			}
			col.Length, col.Default, col.Comment = 20, &def, "说明 '值'\\path"
			p := projectColumn(col, "a`b", src, dst, Options{})
			require.Empty(t, p.reason)
			require.Equal(t, "`a``b` varchar(20) NOT NULL DEFAULT 'O''Brien' COMMENT '说明 ''值''\\path'", p.body)
			require.Equal(t, "O'Brien", *p.definition.Default)
			require.Equal(t, "utf8mb4", p.definition.Charset)
			if product == "dameng" {
				require.Empty(t, p.definition.Collation)
			} else {
				require.Equal(t, dst.MySQLCollation, p.definition.Collation)
			}
			dst.MySQLCharset, dst.MySQLCollation, dst.MySQLExisting = "latin1", "latin1_swedish_ci", true
			p = projectColumn(col, "name", src, dst, Options{})
			require.Empty(t, p.reason)
			require.Equal(t, "latin1", p.definition.Charset)
			require.Equal(t, "latin1_swedish_ci", p.definition.Collation)
			require.Equal(t, def, *col.Default)
		})
	}
}

func TestSchemaCompareToMySQLReview(t *testing.T) {
	dst := mysqlColumnDestination()
	for _, tc := range []struct{ product, native, def string }{
		{"postgres", "numeric", ""},
		{"postgres", "numeric(19,0)", ""},
		{"postgres", "numeric(12,-1)", ""},
		{"postgres", "numeric(66,1)", ""},
		{"postgres", "numeric(38,31)", ""},
		{"postgres", "numeric(6,2)", "1.234"},
		{"postgres", "numeric(6,2)", "10000"},
		{"postgres", "integer", "2147483648"},
		{"postgres", "integer", "'1'::text"},
		{"postgres", "integer", "NULL::int + 2"},
		{"postgres", "integer", "1; SELECT 2"},
		{"postgres", "integer", "nextval('id')"},
		{"postgres", "uuid", ""},
		{"postgres", "jsonb", ""},
		{"postgres", "boolean", ""},
		{"postgres", "timestamp with time zone", ""},
		{"postgres", "timestamp(3)", "CURRENT_TIMESTAMP(2)"},
		{"postgres", "timestamp(3)", "'2025-01-01 11:30:45.1234'::timestamp without time zone"},
		{"postgres", "time(9)", ""},
		{"postgres", "date", "'2025-02-29'::date"},
		{"postgres", "varchar", ""},
		{"postgres", "varchar(4)", "'longer'"},
		{"postgres", "varchar(20)", "'x'||secret()"},
		{"postgres", "text", "'unknown'"},
		{"dameng", "NUMBER", ""},
		{"dameng", "NUMBER(38,-2)", ""},
		{"dameng", "VARCHAR2(20 BYTE)", ""},
		{"dameng", "VARCHAR(20)", ""},
		{"dameng", "VARCHAR2(16001 CHAR)", ""},
		{"dameng", "CHAR(256 CHAR)", ""},
		{"dameng", "TIME(3)", ""},
		{"dameng", "TIMESTAMP(9)", ""},
		{"dameng", "TIMESTAMP WITH LOCAL TIME ZONE", ""},
		{"dameng", "UNKNOWN_TYPE", ""},
	} {
		t.Run(tc.product+"/"+tc.native+"/"+tc.def, func(t *testing.T) {
			c := testColumn("id", "", tc.native, true)
			if tc.def != "" {
				c.Default = &tc.def
			}
			p := projectColumn(c, "id", testCatalog(tc.product, "src"), dst, Options{})
			require.NotEmpty(t, p.reason)
			require.Empty(t, p.body)
		})
	}
	for _, set := range []func(*Column){
		func(c *Column) { c.Extra = "auto_increment" },
		func(c *Column) { c.Identity = "a" },
		func(c *Column) { c.Generated = "x+1" },
		func(c *Column) { c.DefaultOnNull = true },
		func(c *Column) { c.TypeKind = "d" },
		func(c *Column) { c.TypeSchema = "custom" },
		func(c *Column) { c.Collation = "custom" },
		func(c *Column) { c.Comment = strings.Repeat("x", 1025) },
		func(c *Column) { c.Name = "a " },
	} {
		col := testColumn("id", "int4", "integer", true)
		set(&col)
		p := projectColumn(col, col.Name, testCatalog("postgres", "src"), dst, Options{})
		require.NotEmpty(t, p.reason)
		require.Empty(t, p.body)
	}
}

func TestSchemaCompareToMySQLRecheckExistingText(t *testing.T) {
	for _, product := range append(source.PGFamilyProducts(), "dameng") {
		t.Run(product, func(t *testing.T) {
			col := testColumn("memo", "varchar", "character varying(20)", true)
			literal, stored := "'O''Brien'::character varying", "O'Brien"
			if product == "dameng" {
				col.DataType, col.FormattedType, col.CharUsed = "VARCHAR2", "VARCHAR2(20 CHAR)", "C"
				literal = "'O''Brien'"
			}
			col.Length, col.Default, col.Comment = 20, &literal, "备注"
			src := testCatalog(product, "src", &Table{Name: "orders", Columns: []Column{col}})
			dst := mysqlColumnDestination()
			targetCol := testColumn("memo", "varchar", "varchar(20)", true)
			targetCol.Default, targetCol.Comment = &stored, col.Comment
			targetCol.Charset, targetCol.Collation = "utf8mb4", "utf8mb4_general_ci"
			target := &Table{Name: "orders", Engine: "InnoDB", Charset: targetCol.Charset, Collation: targetCol.Collation, Columns: []Column{targetCol}}
			dst.Tables["orders"] = target
			changes, views := BuildComparison(src, dst, Options{})
			require.Empty(t, changes)
			row := views[0].Columns[0]
			require.Equal(t, comparisonSame, row.Status)
			require.Equal(t, literal, *row.Source.Default)
			require.Equal(t, stored, *row.Expected.Default)
			require.Equal(t, stored, *row.Target.Default)
			require.Equal(t, target.Collation, row.Expected.Collation)

			target.Columns[0].Collation = "utf8mb4_bin"
			changes, views = BuildComparison(src, dst, Options{})
			require.Len(t, changes, 1)
			require.Equal(t, Manual, changes[0].Status)
			require.Empty(t, changes[0].SQL)
			require.Equal(t, []string{"collation"}, views[0].Columns[0].ChangedFields)
		})
	}
}

func TestSchemaCompareToMySQLManualDefaultBlocksDependentDDL(t *testing.T) {
	srcCol := testColumn("id", "int4", "integer", true)
	srcCol.Comment = "新注释"
	src := testCatalog("postgres", "src", &Table{Name: "orders", Columns: []Column{srcCol},
		Indexes: []Key{{Kind: "index", Name: "ix_id", Columns: []string{"id"}}}})
	dstCol := testColumn("id", "int", "int", true)
	unknown := "rand()"
	dstCol.Default, dstCol.Extra = &unknown, "DEFAULT_GENERATED"
	dst := mysqlColumnDestination()
	dst.Tables["orders"] = &Table{Name: "orders", Engine: "InnoDB", Charset: dst.MySQLCharset, Collation: dst.MySQLCollation, Columns: []Column{dstCol}}
	changes, views := BuildComparison(src, dst, Options{MySQLColumnComment: func(_, _, _ string) (string, error) {
		t.Fatal("unsafe column definition must not be rewritten for a comment")
		return "", nil
	}})
	require.Len(t, changes, 3)
	for _, ch := range changes {
		require.Equal(t, Manual, ch.Status)
		require.Empty(t, ch.SQL)
	}
	require.Equal(t, comparisonReview, views[0].Columns[0].Status)
	require.Equal(t, unknown, *views[0].Columns[0].Target.Default)
}
