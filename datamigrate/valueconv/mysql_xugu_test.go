package valueconv

import (
	"math"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLXuguNumericUsesMappedPrecision(t *testing.T) {
	col := source.ColumnInfo{DataType: "decimal", Precision: 65, Scale: 30, IsNullable: true}
	const mapped = "NUMERIC(38,30)"
	largest := "99999999." + strings.Repeat("9", 30)
	for _, raw := range []string{largest, "-" + largest, "0." + strings.Repeat("0", 29) + "1"} {
		got, err := MySQLXuguValue(col, mapped, []byte(raw))
		require.NoError(t, err, raw)
		require.Equal(t, raw, got)
	}
	got, err := MySQLXuguValue(col, mapped, nil)
	require.NoError(t, err)
	require.Nil(t, got)
	for _, raw := range []string{"100000000", "-100000000", "0." + strings.Repeat("0", 30) + "1"} {
		_, err := MySQLXuguValue(col, mapped, raw)
		require.ErrorContains(t, err, mapped, raw)
	}
}

func TestMySQLXuguFloatingPointPreservesNativeValues(t *testing.T) {
	for _, tc := range []struct {
		name, mapped string
		raw, want    any
	}{
		{"float32 next value", "FLOAT", math.Nextafter32(1, 2), math.Nextafter32(1, 2)},
		{"float32 maximum", "FLOAT", float32(math.MaxFloat32), float32(math.MaxFloat32)},
		{"float32 subnormal", "FLOAT", float32(math.SmallestNonzeroFloat32), float32(math.SmallestNonzeroFloat32)},
		{"float64 next value", "DOUBLE", math.Nextafter(1, 2), math.Nextafter(1, 2)},
		{"float64 maximum", "DOUBLE", math.MaxFloat64, math.MaxFloat64},
		{"float64 subnormal", "DOUBLE", math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat64},
		{"single precision literal", "FLOAT", "0.1", float32(0.1)},
		{"double precision literal", "DOUBLE", []byte("1.0000000000000002"), math.Nextafter(1, 2)},
		{"zero literal", "FLOAT", "0.00e-100", float32(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MySQLXuguValue(source.ColumnInfo{}, tc.mapped, tc.raw)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMySQLXuguFloatingPointRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name, mapped string
		raw          any
	}{
		{"single precision literal overflow", "FLOAT", "3.5e38"},
		{"single precision literal underflow", "FLOAT", "-1e-46"},
		{"double precision literal overflow", "DOUBLE", "1.8e308"},
		{"double precision literal underflow", "DOUBLE", "-1e-325"},
		{"native single precision overflow", "FLOAT", math.MaxFloat64},
		{"native single precision underflow", "FLOAT", math.SmallestNonzeroFloat64},
		{"native single precision loss", "FLOAT", math.Nextafter(1, 2)},
		{"native infinity", "DOUBLE", math.Inf(1)},
		{"native NaN", "FLOAT", float32(math.NaN())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MySQLXuguValue(source.ColumnInfo{}, tc.mapped, tc.raw)
			require.ErrorContains(t, err, tc.mapped)
		})
	}
}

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

func TestMySQLXuguZeroCharValues(t *testing.T) {
	for _, kind := range []string{"char", "varchar"} {
		c := source.ColumnInfo{DataType: kind, FormattedType: kind + "(0)", IsNullable: true}
		v, err := MySQLXuguValue(c, "VARCHAR(1)", []byte{})
		require.NoError(t, err)
		require.Equal(t, "", v)
		v, err = MySQLXuguValue(c, "VARCHAR(1)", nil)
		require.NoError(t, err)
		require.Nil(t, v)
		_, err = MySQLXuguValue(c, "VARCHAR(1)", "x")
		require.ErrorContains(t, err, "零长度")
		c.FormattedType = kind + "(2)"
		_, err = MySQLXuguValue(c, "VARCHAR(2)", "中文本")
		require.ErrorContains(t, err, "长度")
	}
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
