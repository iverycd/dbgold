package dialect

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestGBase8aDistributionDDL(t *testing.T) {
	d := NewGBase8a()
	info := &source.TableDDLInfo{TableName: "orders", Comment: "首'单", Columns: []source.ColumnInfo{
		{Name: "id", DataType: "int", Extra: "auto_increment"},
		{Name: "buyer", DataType: "bigint", FormattedType: "bigint unsigned"},
		{Name: "state", DataType: "varchar", Length: 10, Default: new("ok'"), Comment: "类'别"},
		{Name: "stamp", DataType: "datetime", Extra: "DEFAULT_GENERATED", Default: new("now()")},
	}}
	s, types, warnings, err := d.PlanTable("ds", info, GBase8aDistribution{Mode: "hash", Columns: []string{"buyer", "state"}}, "id")
	require.NoError(t, err)
	require.Len(t, s, 1)
	require.Equal(t, "BIGINT", types["buyer"])
	require.Len(t, warnings, 1)
	q := JoinSQL(s)
	require.NotContains(t, q, "DROP")
	require.NotContains(t, q, "IF NOT EXISTS")
	require.NotContains(t, q, "now()")
	require.Contains(t, q, "`id` INT NOT NULL AUTO_INCREMENT PRIMARY KEY")
	require.Contains(t, q, "DISTRIBUTED BY ('buyer', 'state') DEFAULT CHARSET=utf8mb4 COMMENT '首''单'")
	require.Contains(t, q, "DEFAULT 'ok''' COMMENT '类''别'")
	for _, dist := range []GBase8aDistribution{
		{Mode: "hash"}, {Mode: "unknown"}, {Mode: "hash", Columns: []string{"missing"}},
		{Mode: "hash", Columns: []string{"buyer", "buyer"}}, {Mode: "hash", Columns: []string{"id"}},
		{Mode: "hash", Columns: []string{"stamp"}}, {Mode: "replicated", Columns: []string{"buyer"}},
	} {
		_, _, _, err = d.PlanTable("ds", info, dist, "id")
		require.Error(t, err)
	}
	info.TableName = "orders_n12"
	_, _, _, err = d.PlanTable("ds", info, GBase8aDistribution{Mode: "replicated"}, "")
	require.Error(t, err)
}

func TestGBase8aIntegerDefaults(t *testing.T) {
	info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
		{Name: "a", DataType: "tinyint", Default: new("-127")},
		{Name: "b", DataType: "smallint", Default: new("00042")},
		{Name: "c", DataType: "int", Default: new("2147483647")},
		{Name: "d", DataType: "bigint", Default: new("9223372036854775806")},
		{Name: "e", DataType: "tinyint", Default: new("-128")},
		{Name: "f", DataType: "smallint", Default: new("-32768")},
		{Name: "g", DataType: "int unsigned", Default: new("4294967295")},
		{Name: "h", DataType: "bigint unsigned", Default: new("18446744073709551615")},
		{Name: "i", DataType: "int", Default: new("abs(-5)"), Extra: "DEFAULT_GENERATED"},
	}}
	stmts, types, warnings, err := NewGBase8a().PlanTable("ds", info, GBase8aDistribution{Mode: "hash", Columns: []string{"a"}}, "")
	require.NoError(t, err)
	q := JoinSQL(stmts)
	for _, value := range []string{"-127", "42", "2147483647", "9223372036854775806"} {
		require.Contains(t, q, "DEFAULT '"+value+"'")
	}
	require.Len(t, warnings, 5)
	for i, col := range info.Columns[4:8] {
		require.Equal(t, col.Name, warnings[i].Column)
		require.Contains(t, warnings[i].Reason, "列 "+col.Name+" 的默认值 "+*col.Default+" 超出 "+types[col.Name])
		require.Contains(t, warnings[i].Reason, "未设置目标默认值")
		require.NotContains(t, q, *col.Default)
	}
	require.Contains(t, warnings[4].Reason, "默认值无法等价转换")
	require.NotContains(t, warnings[4].Reason, "abs(-5)")
}

func TestGBase8aOnlyEmitSupportedIndexes(t *testing.T) {
	d := NewGBase8a()
	s := d.IndexStatements("db", source.IndexInfo{TableName: "orders", IndexName: "ix_id", Columns: []string{"id"}, Method: "BTREE"})
	require.Contains(t, JoinSQL(s), "USING HASH GLOBAL")
	for _, idx := range []source.IndexInfo{
		{IsUnique: true, Columns: []string{"a"}}, {IsPrimary: true, Columns: []string{"b"}},
		{Columns: []string{"a", "b"}}, {Method: "FULLTEXT", Columns: []string{"a"}},
		{Columns: []string{"a"}, PrefixLengths: []int{3}}, {Columns: []string{"a"}, Descending: []bool{true}},
	} {
		require.Empty(t, d.IndexStatements("db", idx))
		require.NotEmpty(t, GBase8aIndexWarning(idx))
	}
}

func TestGBase8aCrossSourceStaticDDL(t *testing.T) {
	d := NewGBase8a()
	for _, tc := range []struct {
		product string
		col     source.ColumnInfo
		want    string
	}{
		{"oracle", source.ColumnInfo{DataType: "DATE"}, "DATETIME"},
		{"oracle", source.ColumnInfo{DataType: "NUMBER", Precision: 25, Scale: 5}, "DECIMAL(25,5)"},
		{"postgres", source.ColumnInfo{DataType: "uuid"}, "VARCHAR(36)"},
		{"postgres", source.ColumnInfo{DataType: "timestamptz"}, "DATETIME"},
		{"postgres", source.ColumnInfo{DataType: "jsonb"}, "LONGTEXT"},
		{"postgres", source.ColumnInfo{DataType: "bytea"}, "LONGBLOB"},
		{"postgres", source.ColumnInfo{DataType: "numeric"}, ""},
		{"oracle", source.ColumnInfo{DataType: "NUMBER"}, ""},
		{"gbase", source.ColumnInfo{DataType: "int4"}, ""},
	} {
		tc.col.Name = "value_col"
		require.Equal(t, tc.want, d.MapType(tc.col, tc.product, TypeOpt{}))
		table := &source.TableDDLInfo{TableName: "demo", Columns: []source.ColumnInfo{tc.col}}
		statements, err := d.CreateTableStatements("wh", table, tc.product, TypeOpt{}, nil)
		if tc.want == "" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Contains(t, JoinSQL(statements), "`value_col` "+tc.want)
		require.Equal(t, tc.col, table.Columns[0])
	}
}
