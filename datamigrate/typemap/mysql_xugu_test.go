package typemap

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestXuguMappedTypesAndNarrowingErrors(t *testing.T) {
	for _, tc := range []struct{ kind, decl, want string }{
		{"tinyint", "tinyint(1)", "TINYINT"}, {"tinyint", "tinyint unsigned", "SMALLINT"}, {"smallint", "smallint unsigned", "INT"},
		{"mediumint", "mediumint unsigned", "INT"}, {"int", "int unsigned", "BIGINT"}, {"integer", "integer unsigned", "BIGINT"},
		{"integer", "integer", "INTEGER"}, {"bigint", "bigint unsigned", "BIGINT"}, {"dec", "dec(25,6)", "NUMERIC(25,6)"},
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
	for _, c := range []source.ColumnInfo{{DataType: "decimal", Precision: 39}, {DataType: "point"}, {DataType: "bit", FormattedType: "bit(65)"}, {DataType: "varchar", Length: 60001}} {
		_, err := MySQLToXugu(c)
		require.Error(t, err)
	}
	m, ok := Get("mysql", "xugu")
	require.True(t, ok)
	require.Equal(t, "DATE", m(source.ColumnInfo{DataType: "date"}, false, false))
}
