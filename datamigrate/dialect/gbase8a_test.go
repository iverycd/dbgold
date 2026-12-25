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
	require.Equal(t, "DECIMAL(20,0)", types["buyer"])
	require.Len(t, warnings, 1)
	q := JoinSQL(s)
	require.NotContains(t, q, "DROP")
	require.NotContains(t, q, "IF NOT EXISTS")
	require.NotContains(t, q, "now()")
	require.Contains(t, q, "BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY")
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
