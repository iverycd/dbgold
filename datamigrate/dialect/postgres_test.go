package dialect

import (
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

// identity 模拟 migrator.objName 在 LowerCaseNames=false 时的行为(原样返回)。
func identity(s string) string { return s }

func strptr(s string) *string { return &s }

func TestOraclePGCharLengthMultiplier(t *testing.T) {
	scale := TypeOpt{CharLengthMultiplier: 1.5}
	both := TypeOpt{CharLengthMultiplier: 1.5, ScaleFixedChar: true}
	for _, tc := range []struct {
		typ    string
		length int64
		opt    TypeOpt
		want   string
		scaled int64
	}{
		{"VARCHAR2", 5, scale, "varchar(8)", 8},
		{" nvarchar2 (5) ", 5, scale, "varchar(8)", 8},
		{"VARCHAR", 100, TypeOpt{CharLengthMultiplier: 1.1}, "varchar(110)", 110},
		{"VARCHAR2(32767 BYTE)", 32767, TypeOpt{CharLengthMultiplier: 10}, "varchar(327670)", 327670},
		{"CHAR", 5, scale, "char(5)", 0},
		{"NCHAR", 5, both, "char(8)", 8},
		{"CHARACTER", 4, both, "char(6)", 6},
		{"char(5)", 5, both, "char(8)", 8},
		{"VARCHAR2", 5, TypeOpt{}, "varchar(5)", 0},
		{"CHAR", 5, TypeOpt{CharLengthMultiplier: 1, ScaleFixedChar: true}, "char(5)", 0},
		{"VARCHAR2", 5, TypeOpt{CharLengthMultiplier: 1.5, CharInLength: true}, "varchar(5 char)", 0},
		{"CHAR", 5, TypeOpt{CharLengthMultiplier: 1.5, ScaleFixedChar: true, CharInLength: true, UseNvarchar2: true}, "nvarchar2(5)", 0},
		{"VARCHAR2", 5, TypeOpt{CharLengthMultiplier: 1.5, UseNvarchar2: true}, "nvarchar2(5)", 0},
		{"CLOB", 5, both, "text", 0},
		{"RAW", 5, both, "bytea", 0},
		{"NUMBER", 5, both, "decimal", 0},
		{"MY_VARCHAR2(5)", 5, both, "my_varchar2(5)", 0},
	} {
		col := source.ColumnInfo{Name: "C", DataType: tc.typ, Length: tc.length, DataLength: tc.length * 2}
		length, scaled := ScaledOracleCharLength(col, tc.opt)
		require.Equal(t, tc.scaled > 0, scaled, tc.typ)
		require.Equal(t, max(tc.length, tc.scaled), length, tc.typ)
		for _, target := range source.PGFamilyProducts() {
			require.Equal(t, tc.want, NewPostgres(target).MapType(col, "oracle", tc.opt), "%s -> %s", tc.typ, target)
		}
	}
}

func TestOraclePGCharLengthManualTypesAndScope(t *testing.T) {
	d := NewPostgres("gaussdb")
	col := source.ColumnInfo{Name: "C", DataType: "VARCHAR2", Length: 5}
	opt := TypeOpt{CharLengthMultiplier: 2, ScaleFixedChar: true}
	require.Equal(t, NewMySQL().MapType(col, "oracle", TypeOpt{}), NewMySQL().MapType(col, "oracle", opt))
	for _, src := range []string{"mysql", "dameng", "sqlserver"} {
		other := source.ColumnInfo{Name: "C", DataType: "varchar", Length: 5}
		require.Equal(t, d.MapType(other, src, TypeOpt{}), d.MapType(other, src, opt), src)
	}
	col.RepairTargetType = "VARCHAR(9)"
	_, scaled := ScaledOracleCharLength(col, opt)
	require.False(t, scaled)
	require.Equal(t, "VARCHAR(9)", d.MapType(col, "oracle", opt))
	col.RepairTargetType = ""
	opt.TargetColumnTypes = map[string]string{"C": "VARCHAR(7)"}
	_, scaled = ScaledOracleCharLength(col, opt)
	require.False(t, scaled)
	require.Equal(t, "VARCHAR(7)", d.MapType(col, "oracle", opt))
}

// TestPostgresCreateTable_Golden 锁定 PostgresDialect 建表 DDL 的逐字符输出,
// 与重构前 migrator.buildCreateTableDDL 的 PG 行为对齐。
func TestPostgresCreateTable_Golden(t *testing.T) {
	d := NewPostgres("postgres")
	info := &source.TableDDLInfo{
		TableName: "users",
		Columns: []source.ColumnInfo{
			{Name: "id", DataType: "bigint", IsNullable: false, Extra: "auto_increment"},
			{Name: "name", DataType: "varchar", Length: 100, IsNullable: false},
			{Name: "age", DataType: "int", IsNullable: true, Default: strptr("0")},
			{Name: "created", DataType: "datetime", IsNullable: true, Default: strptr("CURRENT_TIMESTAMP")},
			{Name: "flag", DataType: "bit", IsNullable: true, Default: strptr("b'0'")},
		},
	}
	stmts, err := d.CreateTableStatements("", info, "mysql", TypeOpt{}, identity)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	want := `DROP TABLE IF EXISTS "users" CASCADE;
CREATE TABLE "users" (
  "id" bigint NOT NULL,
  "name" varchar(100) NOT NULL,
  "age" int DEFAULT '0',
  "created" timestamp without time zone DEFAULT CURRENT_TIMESTAMP,
  "flag" bit DEFAULT B'0'
);`
	if got := JoinSQL(stmts); got != want {
		t.Errorf("create table DDL mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestMySQLPGZeroLengthCharacterColumns(t *testing.T) {
	sourceTable := func() *source.TableDDLInfo {
		return &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
			{Name: "flag", DataType: "char", Length: 0, FormattedType: "char(0)", Default: strptr("")},
			{Name: "note", DataType: "varchar", Length: 0, FormattedType: "varchar(0)", IsNullable: true},
			{Name: "code", DataType: "char", Length: 8},
			{Name: "name", DataType: "varchar", Length: 100, IsNullable: true},
			{Name: "manual", DataType: "char", Length: 0, FormattedType: "char(0)", IsNullable: true},
		}}
	}
	opt := TypeOpt{RestrictTableDrop: true, TargetColumnTypes: map[string]string{"manual": "VARCHAR(12)"}}
	want := `DROP TABLE IF EXISTS "app"."orders";
CREATE TABLE "app"."orders" (
  "flag" varchar(1) NOT NULL DEFAULT '',
  "note" varchar(1),
  "code" char(8) NOT NULL,
  "name" varchar(100),
  "manual" VARCHAR(12)
);`
	for _, target := range source.PGFamilyProducts() {
		t.Run(target, func(t *testing.T) {
			info := sourceTable()
			stmts, err := NewPostgres(target).CreateTableStatements("app", info, "mysql", opt, identity)
			require.NoError(t, err)
			require.Equal(t, want, JoinSQL(stmts))
			require.Equal(t, sourceTable(), info)
		})
	}
}

// TestPostgresCreateTable_WithSchema 验证带 schema 前缀的建表。
func TestPostgresCreateTable_WithSchema(t *testing.T) {
	d := NewPostgres("postgres")
	info := &source.TableDDLInfo{
		TableName: "t1",
		Columns:   []source.ColumnInfo{{Name: "c1", DataType: "int", IsNullable: true}},
	}
	stmts, _ := d.CreateTableStatements("myschema", info, "mysql", TypeOpt{}, identity)
	want := `DROP TABLE IF EXISTS "myschema"."t1" CASCADE;
CREATE TABLE "myschema"."t1" (
  "c1" int
);`
	if got := JoinSQL(stmts); got != want {
		t.Errorf("mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestPostgresIndexStatements_Golden(t *testing.T) {
	d := NewPostgres("postgres")
	cases := []struct {
		idx  source.IndexInfo
		want string
	}{
		{source.IndexInfo{TableName: "t", IsPrimary: true, Columns: []string{"id"}},
			`ALTER TABLE "s"."t" ADD PRIMARY KEY ("id");`},
		{source.IndexInfo{TableName: "t", IndexName: "uq_x", IsUnique: true, Columns: []string{"x"}},
			`CREATE UNIQUE INDEX IF NOT EXISTS "uq_x" ON "s"."t" ("x");`},
		{source.IndexInfo{TableName: `Mix"ed`, IndexName: "SourceName", TargetIndexName: `Target"Name`, PGUniqueConstraint: true, IsUnique: true, Columns: []string{`Channel"Id`, "OutcaseCode"}},
			`ALTER TABLE "s"."Mix""ed" ADD CONSTRAINT "Target""Name" UNIQUE ("Channel""Id", "OutcaseCode");`},
		{source.IndexInfo{TableName: "t", IndexName: "ix_y", Columns: []string{"y", "z"}},
			`CREATE INDEX IF NOT EXISTS "ix_y" ON "s"."t" ("y", "z");`},
	}
	for _, c := range cases {
		if got := JoinSQL(d.IndexStatements("s", c.idx)); got != c.want {
			t.Errorf("index mismatch:\n got: %s\nwant: %s", got, c.want)
		}
	}
}

func TestPostgresForeignKey_Golden(t *testing.T) {
	d := NewPostgres("postgres")
	fk := source.FKInfo{
		TableName: "child", ConstraintName: "fk1",
		Columns: []string{"pid"}, RefTable: "parent", RefColumns: []string{"id"},
		OnDelete: "CASCADE", OnUpdate: "NO ACTION",
	}
	want := `ALTER TABLE "s"."child" ADD CONSTRAINT "fk1" FOREIGN KEY ("pid") REFERENCES "s"."parent" ("id") ON DELETE CASCADE ON UPDATE NO ACTION;`
	if got := JoinSQL(d.ForeignKeyStatements("s", fk)); got != want {
		t.Errorf("fk mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestPostgresSequence_Golden(t *testing.T) {
	d := NewPostgres("postgres")
	seq := source.SequenceInfo{TableName: "t", ColumnName: "id", StartValue: 100}
	want := `CREATE SEQUENCE "s"."seq_t_id" INCREMENT BY 1 START 100;
ALTER TABLE "s"."t" ALTER COLUMN "id" SET DEFAULT nextval('"s"."seq_t_id"');
ALTER SEQUENCE "s"."seq_t_id" OWNED BY "s"."t"."id"`
	if got := JoinSQL(d.SequenceStatements("s", seq, "")); got != want {
		t.Errorf("sequence mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestPostgresSequence_QuotedNames(t *testing.T) {
	d := NewPostgres("gaussdb")
	seq := source.SequenceInfo{TableName: "Code_ItemLev", ColumnName: "SYSID", StartValue: 1}
	want := `CREATE SEQUENCE "TargetSchema"."seq_Code_ItemLev_SYSID" INCREMENT BY 1 START 1;
ALTER TABLE "TargetSchema"."Code_ItemLev" ALTER COLUMN "SYSID" SET DEFAULT nextval('"TargetSchema"."seq_Code_ItemLev_SYSID"');
ALTER SEQUENCE "TargetSchema"."seq_Code_ItemLev_SYSID" OWNER TO "TargetSchema";
ALTER SEQUENCE "TargetSchema"."seq_Code_ItemLev_SYSID" OWNED BY "TargetSchema"."Code_ItemLev"."SYSID"`
	if got := JoinSQL(d.SequenceStatements("TargetSchema", seq, "TargetSchema")); got != want {
		t.Errorf("quoted sequence mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestPostgresSequenceOwnerPrecedesOwnedBy(t *testing.T) {
	d := NewPostgres("highgo")
	seq := source.SequenceInfo{TableName: "Orders", ColumnName: "ID", StartValue: 7}
	ddl := JoinSQL(d.SequenceStatements("AppSchema", seq, "AppSchema"))
	ownerPos := strings.Index(ddl, `ALTER SEQUENCE "AppSchema"."seq_Orders_ID" OWNER TO "AppSchema"`)
	ownedByPos := strings.Index(ddl, `ALTER SEQUENCE "AppSchema"."seq_Orders_ID" OWNED BY`)
	if ownerPos < 0 || ownedByPos < 0 || ownerPos >= ownedByPos {
		t.Fatalf("sequence owner must be changed before OWNED BY:\n%s", ddl)
	}
}

// TestGaussSeaboxUUID 验证 gaussdb/seabox 的函数默认值与视图 UUID 差异。
func TestGaussSeaboxUUID(t *testing.T) {
	info := &source.TableDDLInfo{
		TableName: "t",
		Columns:   []source.ColumnInfo{{Name: "g", DataType: "char", Length: 36, IsNullable: true, Default: strptr("UUID()")}},
	}
	cases := map[string]string{
		"postgres": ` DEFAULT gen_random_uuid()`,
		"gaussdb":  ` DEFAULT uuid()`,
		"seabox":   ` DEFAULT sys_guid()`,
	}
	for name, frag := range cases {
		d := NewPostgres(name)
		stmts, _ := d.CreateTableStatements("", info, "mysql", TypeOpt{}, identity)
		if got := JoinSQL(stmts); !contains(got, frag) {
			t.Errorf("[%s] expected fragment %q in:\n%s", name, frag, got)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestPostgresComment_Golden(t *testing.T) {
	d := NewPostgres("postgres")
	// 表注释
	tbl := source.CommentInfo{TableName: "users", Comment: "用户表"}
	if got := JoinSQL(d.CommentStatements("s", tbl)); got != `COMMENT ON TABLE "s"."users" IS '用户表';` {
		t.Errorf("table comment mismatch: %s", got)
	}
	// 列注释 + 单引号转义
	col := source.CommentInfo{TableName: "users", ColumnName: "name", Comment: "it's name"}
	if got := JoinSQL(d.CommentStatements("s", col)); got != `COMMENT ON COLUMN "s"."users"."name" IS 'it''s name';` {
		t.Errorf("column comment mismatch: %s", got)
	}
}

func TestPGFamilySequenceUsesPortableCreate(t *testing.T) {
	for _, product := range []string{"postgres", "gaussdb", "highgo", "kingbase", "vastbase", "gbase", "seabox"} {
		t.Run(product, func(t *testing.T) {
			d := NewPostgres(product)
			seq := source.SequenceInfo{TableName: "Orders", ColumnName: "ID", StartValue: 123}
			ss := d.SequenceStatements("MixedSchema", seq, "Owner")
			want := `CREATE SEQUENCE "MixedSchema"."seq_Orders_ID" INCREMENT BY 1 START 123;
ALTER TABLE "MixedSchema"."Orders" ALTER COLUMN "ID" SET DEFAULT nextval('"MixedSchema"."seq_Orders_ID"');
ALTER SEQUENCE "MixedSchema"."seq_Orders_ID" OWNER TO "Owner";
ALTER SEQUENCE "MixedSchema"."seq_Orders_ID" OWNED BY "MixedSchema"."Orders"."ID"`
			if got := JoinSQL(ss); got != want {
				t.Fatalf("unexpected sequence DDL:\n%s", got)
			}
		})
	}
}
