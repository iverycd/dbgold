package typemap

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestXuguMappedTypesAndNarrowingErrors(t *testing.T) {
	for _, tc := range []struct{ kind, decl, want string }{
		{"tinyint", "tinyint(1)", "TINYINT"}, {"tinyint", "tinyint unsigned", "SMALLINT"}, {"smallint", "smallint unsigned", "INT"},
		{"mediumint", "mediumint", "INT"}, {"mediumint", "mediumint unsigned", "INT"},
		{"int", "int unsigned", "BIGINT"}, {"int", "int(8) zerofill", "BIGINT"}, {"integer", "integer unsigned", "BIGINT"},
		{"integer", "integer", "INTEGER"}, {"bigint", "bigint(20)", "BIGINT"}, {"bigint", "bigint unsigned", "BIGINT"},
		{"dec", "dec(25,6)", "NUMERIC(25,6)"},
		{"bit", "bit(1)", "BOOLEAN"}, {"bit", "bit(33)", "BIT(33)"}, {"bool", "bool", "BOOLEAN"}, {"double precision", "double precision", "DOUBLE"},
		{"varbinary", "varbinary(9)", "BINARY(9)"}, {"longblob", "", "BLOB"}, {"longtext", "", "CLOB"},
		{"year", "", "INTERVAL YEAR"}, {"json", "", "JSON"}, {"timestamp", "timestamp(6)", "TIMESTAMP(6)"},
		{"set", "set('X','Mixed')", "VARCHAR(9)"},
	} {
		c := source.ColumnInfo{DataType: tc.kind, FormattedType: tc.decl, DateTimePrecision: 6, Length: 9, Precision: 25, Scale: 6}
		s, err := MySQLToXugu(c)
		require.NoError(t, err)
		require.Equal(t, tc.want, s, tc)
	}
	for _, c := range []source.ColumnInfo{{DataType: "decimal", Precision: 65, Scale: 39}, {DataType: "decimal", Precision: 66},
		{DataType: "point"}, {DataType: "bit", FormattedType: "bit(65)"}, {DataType: "varchar", Length: 60001}} {
		_, err := MySQLToXugu(c)
		require.Error(t, err)
	}
	m, ok := Get("mysql", "xugu")
	require.True(t, ok)
	require.Equal(t, "DATE", m(source.ColumnInfo{DataType: "date"}, false, false))
}

func TestMySQLToXuguPreservesDecimalScaleWithinTargetLimit(t *testing.T) {
	for _, tc := range []struct {
		kind, want       string
		precision, scale int64
	}{
		{"decimal", "NUMERIC(38,30)", 38, 30},
		{"decimal", "NUMERIC(38,30)", 65, 30},
		{"numeric", "NUMERIC(38,0)", 65, 0},
		{"fixed", "NUMERIC(38,38)", 39, 38},
	} {
		c := source.ColumnInfo{DataType: tc.kind, Precision: tc.precision, Scale: tc.scale}
		mapped, err := MySQLToXugu(c)
		require.NoError(t, err)
		require.Equal(t, tc.want, mapped)
		limit, narrowed := MySQLXuguNumericLimit(c)
		require.Equal(t, tc.precision > 38, narrowed)
		if narrowed {
			require.Equal(t, int64(38)-tc.scale, limit.IntegerDigits)
			require.Equal(t, mapped, limit.TargetType)
		}
	}
}

func TestMySQLXuguNumericMappingWarnings(t *testing.T) {
	unsigned := source.ColumnInfo{DataType: "bigint", FormattedType: "bigint(20) unsigned zerofill"}
	warnings := MySQLXuguNumericWarnings(unsigned, true)
	require.Len(t, warnings, 2)
	require.Contains(t, warnings[0], "9223372036854775807")
	require.Contains(t, warnings[1], "ZEROFILL")
	require.Equal(t, warnings[:1], MySQLXuguNumericWarnings(unsigned, false))
	legacy := source.ColumnInfo{DataType: "double", FormattedType: "double(20,5)"}
	require.Equal(t, []string{"double(20,5) → DOUBLE，虚谷新写入值使用目标浮点类型的小数位规则"}, MySQLXuguNumericWarnings(legacy, true))
	require.Empty(t, MySQLXuguNumericWarnings(legacy, false))
	require.Empty(t, MySQLXuguNumericWarnings(source.ColumnInfo{DataType: "float", FormattedType: "float"}, true))
}
