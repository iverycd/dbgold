package dialect

import (
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestXuguMappedNumericDefaultsAndIdentityAreRangeChecked(t *testing.T) {
	value := "-99999999.999999999999999999999999999999"
	col := source.ColumnInfo{DataType: "decimal", Precision: 65, Scale: 30, Default: &value}
	decl, err := XuguColumnDeclaration(col, "Amount")
	require.NoError(t, err)
	require.Equal(t, `"Amount" NUMERIC(38,30) NOT NULL DEFAULT `+value, decl)
	value = "-100000000"
	_, err = XuguColumnDeclaration(col, "Amount")
	require.ErrorContains(t, err, "默认值不能写入 NUMERIC(38,30)")

	value = "9223372036854775807"
	col = source.ColumnInfo{DataType: "bigint", FormattedType: "bigint unsigned", Default: &value}
	decl, err = XuguColumnDeclaration(col, "Id")
	require.NoError(t, err)
	require.Equal(t, `"Id" BIGINT NOT NULL DEFAULT `+value, decl)
	value = "9223372036854775808"
	_, err = XuguColumnDeclaration(col, "Id")
	require.ErrorContains(t, err, "默认值不能写入 BIGINT")
	col.Default, col.Extra, col.XuguIdentityNext = nil, "auto_increment", value
	_, err = XuguColumnDeclaration(col, "Id")
	require.ErrorContains(t, err, "AUTO_INCREMENT 下一值")
}

func TestXuguColumnDefinitionsUseSourceCaseAndIdentitySeed(t *testing.T) {
	e := "One"
	bits := "b'11'"
	d := NewXugu()
	info := &source.TableDDLInfo{TableName: "TestTable", Columns: []source.ColumnInfo{
		{Name: "Id", DataType: "bigint", Extra: "auto_increment", XuguIdentityNext: "900", XuguIdentityPrimaryKey: true},
		{Name: "Choice", DataType: "enum", FormattedType: `enum('One','two,three','MiX''s')`, IsNullable: true, Default: &e},
		{Name: "Bits", DataType: "bit", FormattedType: "bit(9)", Default: &bits},
	}}
	st, err := d.CreateTableStatements("Dst", info, "mysql", TypeOpt{}, strings.ToLower)
	require.NoError(t, err)
	require.Equal(t, `DROP TABLE IF EXISTS "Dst"."testtable" RESTRICT`, st[0].SQL)
	require.Contains(t, st[1].SQL, `"id" BIGINT IDENTITY(900,1)`)
	require.Contains(t, st[1].SQL, `CONSTRAINT "PK_testtable" PRIMARY KEY ("id")`)
	require.Contains(t, st[1].SQL, `"choice" VARCHAR(9) DEFAULT 'One' CHECK (HEX("choice") IN (HEX('One'), HEX('two,three'), HEX('MiX''s')))`)
	require.Contains(t, st[1].SQL, `"bits" BIT(9) NOT NULL DEFAULT B'000000011'`)
	info.Columns[2].Generated = "Id+1"
	st, err = d.CreateTableStatements("Dst", info, "mysql", TypeOpt{}, nil)
	require.Empty(t, st)
	require.ErrorContains(t, err, "生成列")
}

func TestXuguNativeDefaultsAndConstraints(t *testing.T) {
	now := "CURRENT_TIMESTAMP(3)"
	s, err := XuguColumnDeclaration(source.ColumnInfo{DataType: "timestamp", DateTimePrecision: 3, IsNullable: true, Extra: "DEFAULT_GENERATED on update CURRENT_TIMESTAMP(3)", Default: &now}, "Updated")
	require.NoError(t, err)
	require.Equal(t, `"Updated" TIMESTAMP(3) AUTO UPDATE DEFAULT CURRENT_TIMESTAMP(3)`, s)
	s, err = XuguColumnDeclaration(source.ColumnInfo{DataType: "timestamp", IsNullable: true}, "Created")
	require.NoError(t, err)
	require.Equal(t, `"Created" TIMESTAMP(0) DEFAULT NULL`, s)
	_, err = XuguColumnDeclaration(source.ColumnInfo{DataType: "datetime", Extra: "on update CURRENT_TIMESTAMP"}, "Updated")
	require.ErrorContains(t, err, "无法保留")
	_, err = XuguColumnDeclaration(source.ColumnInfo{DataType: "smallint", Extra: "auto_increment", XuguIdentityNext: "32768"}, "Id")
	require.ErrorContains(t, err, "AUTO_INCREMENT")
	binary := string([]byte{0, 127, 255})
	s, err = XuguColumnDeclaration(source.ColumnInfo{DataType: "varbinary", Length: 3, Default: &binary}, "Bytes")
	require.NoError(t, err)
	require.Equal(t, `"Bytes" BINARY(3) NOT NULL DEFAULT X'007FFF'`, s)

	d := NewXugu()
	f := source.FKInfo{TableName: "Child", RefTable: "Parent", ConstraintName: "fk", Columns: []string{"p"}, RefColumns: []string{"id"}, OnUpdate: "RESTRICT", OnDelete: "CASCADE"}
	require.Equal(t, `ALTER TABLE "S"."Child" ADD CONSTRAINT "fk" FOREIGN KEY ("p") REFERENCES "S"."Parent" ("id") ON DELETE CASCADE ON UPDATE NO ACTION`, d.ForeignKeyStatements("S", f)[0].SQL)
	idx := source.IndexInfo{TableName: "Child", IndexName: "Ix", Columns: []string{"p"}, Descending: []bool{true}, IsUnique: true}
	require.Equal(t, []Statement{{SQL: `CREATE UNIQUE INDEX "Child_Ix" ON "S"."Child" ("p" DESC)`}}, d.IndexStatements("S", idx))
	comment := source.CommentInfo{TableName: "Child", ColumnName: "p", Comment: "O'Brien"}
	require.Equal(t, `COMMENT ON COLUMN "S"."Child"."p" IS 'O''Brien'`, d.CommentStatements("S", comment)[0].SQL)
	comment.Comment = `C:\temp ]' keep`
	require.Equal(t, `COMMENT ON COLUMN "S"."Child"."p" IS q'{C:\temp ]' keep}'`, d.CommentStatements("S", comment)[0].SQL)
	comment.Comment = "bad\x00text"
	require.Empty(t, d.CommentStatements("S", comment))
	spaced := "x "
	s, err = XuguColumnDeclaration(source.ColumnInfo{DataType: "varchar", Length: 2, Default: &spaced}, "Label")
	require.NoError(t, err)
	require.Equal(t, `"Label" VARCHAR(2) NOT NULL DEFAULT 'x '`, s)
	year := "2024"
	s, err = XuguColumnDeclaration(source.ColumnInfo{DataType: "year", Default: &year}, "Y")
	require.NoError(t, err)
	require.Equal(t, `"Y" INTERVAL YEAR NOT NULL DEFAULT INTERVAL '2024' YEAR`, s)
}

func TestXuguSecondaryIndexUsesTableSchemaAndKeepsIndexNameUnqualified(t *testing.T) {
	d := NewXugu()
	idx := source.IndexInfo{TableName: `Order"Line`, IndexName: "active", Columns: []string{"Enabled"}}
	require.Equal(t, []Statement{{SQL: `CREATE INDEX "Order""Line_active" ON "App"."Order""Line" ("Enabled")`}}, d.IndexStatements("App", idx))
	idx.IsPrimary = true
	require.Equal(t, []Statement{{SQL: `ALTER TABLE "App"."Order""Line" ADD CONSTRAINT "PK_Order""Line" PRIMARY KEY ("Enabled")`}}, d.IndexStatements("App", idx))
	idx.IsPrimary = false
	idx.MySQLPrefixLengths = []int{3}
	require.Empty(t, d.IndexStatements("App", idx))
}
