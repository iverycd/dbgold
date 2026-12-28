package typemap

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLZeroLengthCharTargets(t *testing.T) {
	for _, tc := range []struct {
		target, charZero, varcharZero, recovered, unknown string
	}{
		{"dameng", "VARCHAR2(1)", "VARCHAR2(1)", "VARCHAR2(64)", "VARCHAR2(1)"},
		{"oscar", "VARCHAR(1)", "VARCHAR(1)", "VARCHAR(64)", "VARCHAR(255)"},
		{"oracle", "VARCHAR2(1 CHAR)", "VARCHAR2(1 CHAR)", "VARCHAR2(64 CHAR)", ""},
		{"sqlserver", "NVARCHAR(1)", "NVARCHAR(1)", "NVARCHAR(128)", ""},
		{"xugu", "VARCHAR(1)", "VARCHAR(1)", "VARCHAR(64)", ""},
		{"gbase8a", "VARCHAR(1)", "VARCHAR(1)", "VARCHAR(64)", "VARCHAR(1)"},
		{"mysql", "char(0)", "varchar(0)", "varchar(64)", "varchar(1)"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			m, ok := Get("mysql", tc.target)
			require.True(t, ok)
			require.Equal(t, tc.charZero, m(source.ColumnInfo{DataType: "char", FormattedType: "char(0)"}, false, false))
			require.Equal(t, tc.varcharZero, m(source.ColumnInfo{DataType: "varchar", FormattedType: "varchar(0)"}, false, false))
			require.Equal(t, tc.recovered, m(source.ColumnInfo{DataType: "varchar", FormattedType: "varchar(64)"}, false, false))
			require.Equal(t, tc.unknown, m(source.ColumnInfo{DataType: "varchar"}, false, false))
		})
	}
	for _, kind := range []string{"char", "varchar"} {
		c := source.ColumnInfo{DataType: kind, FormattedType: kind + "(0)"}
		require.Equal(t, "VARCHAR2(1 CHAR)", MySQLToDameng(c, true, false))
		require.Equal(t, "NVARCHAR2(1)", MySQLToDameng(c, true, true))
		require.Equal(t, "NVARCHAR2(1)", MySQLToOracle(c, false, true))
		require.Equal(t, "NVARCHAR2(1)", MySQLToOscar(c, false, true))
	}
}
