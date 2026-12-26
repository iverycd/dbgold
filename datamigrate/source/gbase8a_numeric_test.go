package source

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGBase8aNumericPrecisionAndScale(t *testing.T) {
	for _, tc := range []struct {
		p, s, precision, scale int64
		kind                   string
	}{
		{2, -3, 5, 0, "int"}, {4, 7, 7, 7, "decimal"}, {18, 0, 18, 0, "bigint"},
		{19, 0, 19, 0, "decimal"}, {65, 30, 65, 30, "decimal"},
	} {
		var c ColumnInfo
		require.NoError(t, gbase8aNumericColumn(&c, tc.p, tc.s))
		require.Equal(t, tc.precision, c.Precision)
		require.Equal(t, tc.scale, c.Scale)
		require.Equal(t, tc.kind, c.DataType)
	}
	for _, v := range [][2]int64{{0, 0}, {66, 0}, {3, 31}, {65, -1}, {38, -84}} {
		require.Error(t, gbase8aNumericColumn(&ColumnInfo{}, v[0], v[1]))
	}
}

func TestGBase8aNumericExactText(t *testing.T) {
	for input, want := range map[string]string{"000": "0", "-00000": "0", "+009007199254740993": "9007199254740993", "-9.99E-3": "-0.00999", "1.234567890123456789E19": "12345678901234567890"} {
		s, err := gbase8aDecimalText([]byte(input))
		require.NoError(t, err)
		require.Equal(t, want, s)
	}
	for _, input := range []any{float64(1), float32(1), "", "-", "+", "1.0E999999999", "infinity", "NaN", "100 xyz"} {
		_, err := gbase8aDecimalText(input)
		require.Error(t, err)
	}
	var profile gbase8aNumericProfile
	var c ColumnInfo
	require.NoError(t, profile.observe(nil))
	require.NoError(t, profile.apply(&c))
	require.Equal(t, int64(65), c.Precision)
	require.Equal(t, int64(30), c.Scale)
	require.NoError(t, profile.observe("1e-2"))
	require.NoError(t, profile.observe(strings.Repeat("9", 63)))
	require.NoError(t, profile.apply(&c))
	require.Equal(t, int64(65), c.Precision)
	require.Equal(t, int64(2), c.Scale)
	require.Error(t, profile.observe("1e-3"))
}
