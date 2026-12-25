package typemap

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLToGBase8aTypeDomains(t *testing.T) {
	mapper, ok := Get("mysql", "gbase8a")
	require.True(t, ok)
	for _, tc := range []struct {
		kind, decl string
		size       int64
		want       string
	}{
		{"tinyint", "tinyint(4)", 0, "TINYINT"},
		{"tinyint", "tinyint(1) unsigned", 0, "TINYINT"},
		{"smallint", "smallint unsigned", 0, "SMALLINT"},
		{"mediumint", "", 0, "INT"},
		{"int", "int(11)", 0, "INT"},
		{"INT(11) UNSIGNED ZEROFILL", "", 0, "INT"},
		{"integer", "", 0, "INT"},
		{"bigint", "", 0, "BIGINT"},
		{"bigint", "bigint(20) unsigned", 0, "BIGINT"},
		{"year", "", 0, "SMALLINT"},
		{"decimal", "", 0, "DECIMAL(65,30)"},
		{"float", "", 0, "DOUBLE"},
		{"bit", "bit(64)", 0, "DECIMAL(20,0)"},
		{"timestamp", "timestamp(6)", 0, "DATETIME"},
		{"varchar", "", 8191, "VARCHAR(8191)"},
		{"varchar", "", 8192, "LONGTEXT"},
		{"enum", "", 50, "VARCHAR(50)"},
		{"set", "", 20, "VARCHAR(20)"},
		{"json", "", 0, "LONGTEXT"},
		{"blob", "", 0, "LONGBLOB"},
		{"varbinary", "", 32767, "BLOB"},
		{"varbinary", "", 32768, "LONGBLOB"},
		{"point", "", 0, "LONGBLOB"},
	} {
		c := source.ColumnInfo{DataType: tc.kind, Length: tc.size, FormattedType: tc.decl, Precision: 65, Scale: 30, DateTimePrecision: 6}
		got, err := MySQLToGBase8a(c)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, tc.kind)
		require.Equal(t, got, mapper(c, false, false))
	}
	for _, c := range []source.ColumnInfo{{DataType: "unknown"}, {DataType: "decimal", Precision: 66}, {DataType: "decimal", Precision: 32, Scale: 31}, {DataType: "decimal", Precision: 8, Scale: 9}, {DataType: "datetime", DateTimePrecision: 7}} {
		_, err := MySQLToGBase8a(c)
		require.Error(t, err)
	}
}
