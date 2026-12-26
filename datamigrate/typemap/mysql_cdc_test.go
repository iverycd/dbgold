package typemap

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLCDCExactTypeCapacity(t *testing.T) {
	require.Equal(t, "TIME(6)", MySQLToDameng(source.ColumnInfo{DataType: "time", DateTimePrecision: 6}, false, false))
	for _, tc := range []struct{ kind, def, extra, pg, dm string }{
		{"bit", "bit(1)", "", "bit(1)", "NUMBER(1)"},
		{"bit", "bit(64)", "", "bit(64)", "NUMBER(20)"},
		{"bit", "bit(8)", "", "bit(8)", "NUMBER(20)"},
		{"int", "INT(11) UNSIGNED ZEROFILL", "", "bigint", "BIGINT"},
		{"bigint", "bigint unsigned", "", "numeric(20,0)", "NUMBER(20,0)"},
		{"bigint", "bigint unsigned", "auto_increment", "numeric(20,0)", "BIGINT"},
		{"tinyint", "tinyint unsigned", "", "int", "SMALLINT"},
		{"smallint", "smallint unsigned", "", "int", "INT"},
	} {
		column := source.ColumnInfo{DataType: tc.kind, FormattedType: tc.def, Extra: tc.extra}
		require.Equal(t, tc.pg, MySQLToPG(column, false, false))
		require.Equal(t, tc.dm, MySQLToDameng(column, false, false))
	}
}
