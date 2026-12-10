package dialect

import (
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestPGXuguDeclarations(t *testing.T) {
	info := &source.TableDDLInfo{TableName: "Mixed", Columns: []source.ColumnInfo{
		{Name: "Id", DataType: "int8", Identity: "d", Extra: "auto_increment", XuguIdentityNext: "13", XuguIdentityIncrement: 3, XuguIdentityPrimaryKey: true},
		{Name: "Name", DataType: "varchar", Length: 30, IsNullable: true},
	}}
	for _, product := range []string{"postgres", "gaussdb", "highgo", "vastbase", "gbase", "seabox", "kingbase"} {
		st, err := NewXugu().CreateTableStatements("Dst", info, product, TypeOpt{}, strings.ToLower)
		require.NoError(t, err)
		require.Equal(t, `DROP TABLE IF EXISTS "Dst"."mixed" RESTRICT`, st[0].SQL)
		require.Contains(t, st[1].SQL, `"id" BIGINT IDENTITY(13,3) NOT NULL`)
		require.Contains(t, st[1].SQL, `PRIMARY KEY ("id")`)
	}
	for _, tc := range []struct {
		col            source.ColumnInfo
		original, want string
	}{
		{source.ColumnInfo{DataType: "numeric", Precision: 38, Scale: 4}, "'9007199254740993.2200'::numeric", "9007199254740993.2200"},
		{source.ColumnInfo{DataType: "bool"}, "true", "TRUE"},
		{source.ColumnInfo{DataType: "text"}, `'a''b\c'::text`, `q'[a'b\c]'`},
		{source.ColumnInfo{DataType: "bytea"}, `'\x00ff'::bytea`, "X'00FF'"},
		{source.ColumnInfo{DataType: "bit", Length: 5}, "B'00110'::bit(5)", "B'00110'"},
		{source.ColumnInfo{DataType: "bit", Length: 7}, `'0011000'::"bit"(7)`, "B'0011000'"},
		{source.ColumnInfo{DataType: "timestamp", DateTimePrecision: 3}, "now()", "CURRENT_TIMESTAMP(3)"},
	} {
		tc.col.Default = &tc.original
		got, err := PGXuguColumnDeclaration(tc.col, "Col")
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(got, " DEFAULT "+tc.want), got)
	}
	bad := "random()"
	_, err := PGXuguColumnDeclaration(source.ColumnInfo{DataType: "float8", Default: &bad}, "x")
	require.Error(t, err)
	for _, c := range []source.ColumnInfo{{DataType: "int4", TypeSchema: "extension"}, {DataType: "int8", Generated: "s"}, {DataType: "numeric", Precision: 39, Scale: 6}, {DataType: "int2", Extra: "auto_increment", XuguIdentityNext: "32768"}, {DataType: "_text"}} {
		_, err := PGXuguColumnDeclaration(c, "x")
		require.Error(t, err)
	}
}

func TestPGXuguNullDefaults(t *testing.T) {
	for _, tc := range []struct {
		col    source.ColumnInfo
		raw    string
		mapped string
	}{
		{source.ColumnInfo{DataType: "varchar", Length: 100}, "NULL::varchar", "VARCHAR(100)"},
		{source.ColumnInfo{DataType: "varchar", Length: 50}, "((NULL::character varying))", "VARCHAR(50)"},
		{source.ColumnInfo{DataType: "int4"}, "NULL", "INTEGER"},
		{source.ColumnInfo{DataType: "numeric", Precision: 10, Scale: 2}, "NULL::numeric", "NUMERIC(10,2)"},
		{source.ColumnInfo{DataType: "bit", Length: 7}, `NULL::"bit"(7)`, "BIT(7)"},
		{source.ColumnInfo{DataType: "varbit", Length: 8}, "NULL::bit varying(8)", "VARBIT(8)"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			tc.col.Default = &tc.raw
			got, err := PGXuguColumnDeclaration(tc.col, "v")
			require.NoError(t, err)
			require.Equal(t, `"v" `+tc.mapped+" NOT NULL", got)
			tc.col.IsNullable = true
			got, err = PGXuguColumnDeclaration(tc.col, "v")
			require.NoError(t, err)
			require.Equal(t, `"v" `+tc.mapped+" DEFAULT NULL", got)
		})
	}
	raw := "'NULL'::varchar"
	col := source.ColumnInfo{DataType: "varchar", Length: 100, Default: &raw}
	got, err := PGXuguColumnDeclaration(col, "v")
	require.NoError(t, err)
	require.Equal(t, `"v" VARCHAR(100) NOT NULL DEFAULT 'NULL'`, got)
	raw = "NULL::custom_type"
	_, err = PGXuguColumnDeclaration(col, "v")
	var def source.PGXuguDefinitionError
	require.ErrorAs(t, err, &def)
	require.Equal(t, raw, def.SourceDefinition())
	raw = "B NULL::bit"
	col.DataType, col.Length = "bit", 1
	_, err = PGXuguColumnDeclaration(col, "v")
	require.ErrorAs(t, err, &def)
	require.Equal(t, raw, def.SourceDefinition())
}

func TestPGXuguConstraints(t *testing.T) {
	columns := []source.ColumnInfo{{Name: "Price"}, {Name: "active"}, {Name: "label"}}
	check := source.PGObject{Name: "Positive", Kind: "check", Definition: `CHECK (("Price" >= 0) AND (active = true) AND (label <> 'a\b'::text))`}
	s, err := PGXuguCheckStatement("S", "orders", check, columns, strings.ToLower)
	require.NoError(t, err)
	require.Contains(t, s.SQL, `ADD CONSTRAINT "positive" CHECK`)
	require.Contains(t, s.SQL, `"price" >= 0`)
	require.Contains(t, s.SQL, `"active" = TRUE`)
	require.Contains(t, s.SQL, `q'[a\b]'`)
	check.Definition = `CHECK (mystery_function("Price"))`
	_, err = PGXuguCheckStatement("S", "orders", check, columns, nil)
	require.Error(t, err)
	idx := source.IndexInfo{TableName: "T", Columns: []string{"Id"}, IsUnique: true, PG: &source.PGIndexMetadata{KeyCount: 1, Valid: true, Immediate: true}}
	require.Len(t, NewXugu().IndexStatements("S", idx), 1)
	idx.PG.Predicate = "Id > 0"
	require.Empty(t, NewXugu().IndexStatements("S", idx))
	fk := source.FKInfo{Columns: []string{"Id"}, RefColumns: []string{"Id"}, OnDelete: "CASCADE", OnUpdate: "NO ACTION", PG: &source.PGConstraintMetadata{Validated: true, Match: "s"}}
	require.Len(t, NewXugu().ForeignKeyStatements("S", fk), 1)
	fk.PG.Deferrable = true
	require.Empty(t, NewXugu().ForeignKeyStatements("S", fk))
}

func TestPGXuguPreservesNamedUniqueAndIdentityKeys(t *testing.T) {
	d := NewXugu()
	i := source.IndexInfo{TableName: "Orders", IndexName: "uq_account", Columns: []string{"Account", "Currency"}, IsUnique: true, PG: &source.PGIndexMetadata{Valid: true, Immediate: true, Validated: true, ConstraintType: "u", ConstraintName: "uq_account", KeyCount: 2}}
	require.Equal(t, `ALTER TABLE "S"."Orders" ADD CONSTRAINT "uq_account" UNIQUE ("Account", "Currency")`, d.IndexStatements("S", i)[0].SQL)
	i.PG.ConstraintType, i.PG.ConstraintName = "", ""
	require.Contains(t, d.IndexStatements("S", i)[0].SQL, `CREATE UNIQUE INDEX "Orders_uq_account"`)
	c := source.ColumnInfo{Name: "Id", DataType: "int4", Extra: "auto_increment", XuguIdentityNext: "123", XuguIdentityKeyName: "Chosen_Key"}
	info := source.TableDDLInfo{TableName: "Orders", Columns: []source.ColumnInfo{c}}
	st, err := d.CreateTableStatements("S", &info, "postgres", TypeOpt{}, strings.ToLower)
	require.NoError(t, err)
	require.Contains(t, st[1].SQL, `CONSTRAINT "chosen_key" UNIQUE ("id")`)
	info.Columns[0].XuguIdentityPrimaryKey = true
	st, err = d.CreateTableStatements("S", &info, "gaussdb", TypeOpt{}, strings.ToLower)
	require.NoError(t, err)
	require.Contains(t, st[1].SQL, `CONSTRAINT "chosen_key" PRIMARY KEY ("id")`)
}
func TestPGXuguVaryingBitsAndDefaultDiagnostics(t *testing.T) {
	def := `'001'::bit varying(70)`
	c := source.ColumnInfo{DataType: "varbit", Length: 70, IsNullable: true, Default: &def}
	s, err := PGXuguColumnDeclaration(c, "v")
	require.NoError(t, err)
	require.Equal(t, `"v" VARBIT(70) DEFAULT B'001'`, s)
	def = `B''::varbit`
	s, err = PGXuguColumnDeclaration(c, "v")
	require.NoError(t, err)
	require.Contains(t, s, "DEFAULT B''")
	def = `'001'::bit(7)`
	_, err = PGXuguColumnDeclaration(c, "v")
	var sourceDef source.PGXuguDefinitionError
	require.ErrorAs(t, err, &sourceDef)
	require.Equal(t, def, sourceDef.SourceDefinition())
	require.ErrorContains(t, err, "位串")
	c.Default = nil
	c.Length = 0
	_, err = PGXuguColumnDeclaration(c, "v")
	require.ErrorContains(t, err, "60000")
	c.Length = 60001
	_, err = PGXuguColumnDeclaration(c, "v")
	require.ErrorContains(t, err, "60000")
}
