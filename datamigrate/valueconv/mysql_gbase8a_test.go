package valueconv

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGBase8aCheckedValues(t *testing.T) {
	decimal := GBase8aColumn{Kind: "DECIMAL", Precision: 20}
	v, err := ConvertGBase8a([]byte{255, 255, 255, 255, 255, 255, 255, 255}, "bit", decimal)
	require.NoError(t, err)
	require.Equal(t, "18446744073709551615", v)
	for _, tc := range []struct {
		src     string
		col     GBase8aColumn
		ok, bad any
	}{
		{"bigint", decimal, "18446744073709551615", "184467440737095516150"},
		{"float", GBase8aColumn{Kind: "FLOAT"}, float32(1.25), float32(math.MaxFloat32)},
		{"float", GBase8aColumn{Kind: "FLOAT"}, float32(1.25), float32(math.SmallestNonzeroFloat32)},
		{"float", GBase8aColumn{Kind: "DOUBLE"}, float32(math.MaxFloat32), math.Inf(1)},
		{"float", GBase8aColumn{Kind: "DOUBLE"}, float32(math.SmallestNonzeroFloat32), math.NaN()},
		{"double", GBase8aColumn{Kind: "DOUBLE"}, math.MaxFloat64, math.SmallestNonzeroFloat64},
		{"decimal", GBase8aColumn{Kind: "DECIMAL", Precision: 10, Scale: 2}, "12345678.22", "12345678.229"},
		{"decimal", GBase8aColumn{Kind: "DECIMAL", Precision: 10, Scale: 2}, "0.00", float64(0.1)},
		{"tinyint", GBase8aColumn{Kind: "TINYINT"}, "-127", "-128"},
		{"bigint", GBase8aColumn{Kind: "BIGINT"}, "9223372036854775806", "9223372036854775807"},
		{"bigint", GBase8aColumn{Kind: "BIGINT", Auto: true}, 1001, 0},
		{"date", GBase8aColumn{Kind: "DATE"}, "2024-02-29", "2024-00-01"},
		{"datetime", GBase8aColumn{Kind: "DATETIME"}, "2024-02-29 00:00:00.123456", "0000-00-00 00:00:00"},
		{"timestamp", GBase8aColumn{Kind: "TIMESTAMP"}, "2000-01-01 01:02:03", "2000-01-01 01:02:03.000001"},
		{"time", GBase8aColumn{Kind: "TIME"}, "-838:59:58.999999", "-838:59:59.000001"},
		{"time", GBase8aColumn{Kind: "TIME"}, "838:59:59.000000", "839:00:00"},
		{"json", GBase8aColumn{Kind: "LONGTEXT", Length: 20, Charset: "utf8mb4"}, `{"x":"😊"}`, "{bad}"},
		{"varchar", GBase8aColumn{Kind: "VARCHAR", Length: 5, Charset: "utf8"}, "文本", "😊"},
		{"varchar", GBase8aColumn{Kind: "VARCHAR", Length: 3, Charset: "utf8mb4"}, "😊中文", "😊中文字"},
		{"blob", GBase8aColumn{Kind: "BLOB", Length: 2}, []byte{0, 255}, []byte{1, 2, 3}},
	} {
		_, err := ConvertGBase8a(tc.ok, tc.src, tc.col)
		require.NoError(t, err, tc.src)
		_, err = ConvertGBase8a(tc.bad, tc.src, tc.col)
		require.Error(t, err, tc.src)
	}
}
