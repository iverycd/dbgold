package valueconv

import (
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"github.com/stretchr/testify/require"
)

func TestPGXuguValues(t *testing.T) {
	for _, tc := range []struct {
		col       source.ColumnInfo
		raw, want any
	}{
		{source.ColumnInfo{DataType: "bit", Length: 9}, []byte("001010011"), XuguBits("001010011")},
		{source.ColumnInfo{DataType: "float4"}, float64(1.2), float32(1.2)},
		{source.ColumnInfo{DataType: "bytea"}, []byte{0, 255}, []byte{0, 255}},
		{source.ColumnInfo{DataType: "uuid"}, "12345678-1234-5678-ABCD-ABCDEF123456", "12345678-1234-5678-abcd-abcdef123456"},
		{source.ColumnInfo{DataType: "text"}, "x  ", "x  "},
		{source.ColumnInfo{DataType: "numeric", Precision: 38, Scale: 4}, []byte("9007199254740993.2200"), "9007199254740993.2200"},
		{source.ColumnInfo{DataType: "timestamp", DateTimePrecision: 6}, time.Date(2025, 2, 3, 4, 5, 6, 123456000, time.FixedZone("local", 3600)), "2025-02-03 04:05:06.123456"},
		{source.ColumnInfo{DataType: "timestamptz", DateTimePrecision: 6}, "2025-02-03 04:05:06.123456+08", "2025-02-02 20:05:06.123456+00:00"},
		{source.ColumnInfo{DataType: "timetz", DateTimePrecision: 3}, "04:05:06.123+08", "04:05:06.123+08:00"},
	} {
		typ, err := typemap.PGToXugu(tc.col)
		require.NoError(t, err)
		got, err := PGXuguValue(tc.col, typ, tc.raw)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	for _, tc := range []struct {
		col source.ColumnInfo
		v   any
	}{
		{source.ColumnInfo{DataType: "varchar", Length: 100}, nil},
		{source.ColumnInfo{DataType: "bit", Length: 3}, []byte{7}},
		{source.ColumnInfo{DataType: "float8"}, "NaN"},
		{source.ColumnInfo{DataType: "numeric", Precision: 38, Scale: 6}, "1.0000001"},
		{source.ColumnInfo{DataType: "timestamptz", DateTimePrecision: 3}, "2025-02-03 12:30:01.000001+02"},
		{source.ColumnInfo{DataType: "date"}, "infinity"},
		{source.ColumnInfo{DataType: "date"}, time.Date(2024, 1, 1, 17, 0, 0, 0, time.UTC)},
		{source.ColumnInfo{DataType: "time"}, time.Date(0, 1, 2, 0, 0, 0, 0, time.UTC)},
		{source.ColumnInfo{DataType: "timetz"}, "03:00:00+08:00:30"},
		{source.ColumnInfo{DataType: "timetz"}, "03:00:00-14:00"},
		{source.ColumnInfo{DataType: "json"}, "{broken"},
	} {
		typ, err := typemap.PGToXugu(tc.col)
		require.NoError(t, err)
		_, err = PGXuguValue(tc.col, typ, tc.v)
		require.Error(t, err)
	}
}

func TestPGXuguBitsUsePhysicalWidthLimit(t *testing.T) {
	// The same source bytes may encode a short varying string or a malformed
	// fixed-length value. Fixed declarations must never gain trailing zeroes.
	for _, kind := range []string{"bit", "varbit"} {
		c := source.ColumnInfo{DataType: kind, Length: 60000}
		mapped, err := typemap.PGToXugu(c)
		require.NoError(t, err)
		wide := strings.Repeat("01", 30000)
		v, err := PGXuguValue(c, mapped, wide)
		require.NoError(t, err)
		require.Equal(t, XuguBits(wide), v)
		_, err = PGXuguValue(c, mapped, wide+"0")
		require.Error(t, err)
		v, err = PGXuguValue(c, mapped, []byte("001"))
		if kind == "bit" {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, XuguBits("001"), v)
		}
	}
}
