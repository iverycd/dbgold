package valueconv

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLXuguExactTemporalText(t *testing.T) {
	datetime := source.ColumnInfo{DataType: "datetime", DateTimePrecision: 6}
	got, err := MySQLXuguValue(datetime, "DATETIME(6)", []byte("2024-02-29 01:02:03.999123"))
	require.NoError(t, err)
	require.Equal(t, "2024-02-29 01:02:03.999123", got)
	for _, raw := range []string{"0000-00-00 00:00:00", "2024-00-10 00:00:00", "2023-02-29 00:00:00"} {
		_, err := MySQLXuguValue(datetime, "DATETIME(6)", raw)
		require.Error(t, err, raw)
	}
	clock := source.ColumnInfo{DataType: "time", DateTimePrecision: 3}
	for _, raw := range []string{"24:00:00", "-01:00:00", "00:00:00.000001"} {
		_, err := MySQLXuguValue(clock, "TIME(3)", raw)
		require.Error(t, err, raw)
	}
	got, err = MySQLXuguValue(source.ColumnInfo{DataType: "year"}, "INTERVAL YEAR", []byte("2023"))
	require.NoError(t, err)
	require.Equal(t, int64(2023), got)
}

func TestMySQLXuguBinaryTextAndJSON(t *testing.T) {
	blob := source.ColumnInfo{DataType: "blob", IsNullable: true}
	for _, raw := range []any{nil, []byte{}, []byte{0x00, 0x80, 0xff, 0x00}} {
		got, err := MySQLXuguValue(blob, "BLOB", raw)
		require.NoError(t, err)
		require.Equal(t, raw, got)
	}
	_, err := MySQLXuguValue(source.ColumnInfo{DataType: "text"}, "CLOB", []byte{0xff})
	require.ErrorContains(t, err, "UTF-8")
	json := source.ColumnInfo{DataType: "json"}
	raw := `{"Hi": 123456789012345678901234567890}`
	value, err := MySQLXuguValue(json, "JSON", []byte(raw))
	require.NoError(t, err)
	require.Equal(t, raw, value)
	_, err = MySQLXuguValue(json, "JSON", `{}`+`{}`)
	require.ErrorContains(t, err, "JSON")
	text := source.ColumnInfo{DataType: "varchar", Length: 8}
	value, err = MySQLXuguValue(text, "VARCHAR(8)", " x\t ")
	require.NoError(t, err)
	require.Equal(t, " x\t ", value)
	_, err = MySQLXuguValue(text, "VARCHAR(8)", "too long ")
	require.ErrorContains(t, err, "长度")
	clob, err := MySQLXuguValue(source.ColumnInfo{DataType: "text"}, "CLOB", "x ")
	require.NoError(t, err)
	require.Equal(t, "x ", clob)
}
