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

func TestGBase8aIntegerOverflow(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		limit int64
	}{
		{"TINYINT", 127},
		{"SMALLINT", 32767},
		{"INT", 2147483647},
		{"BIGINT", 9223372036854775806},
	} {
		target := GBase8aColumn{Kind: tc.kind}
		for _, n := range []int64{-tc.limit, tc.limit} {
			got, err := ConvertGBase8a(n, tc.kind, target)
			require.NoError(t, err)
			require.Equal(t, n, got)
		}
		for _, n := range []int64{-tc.limit - 1, tc.limit + 1} {
			_, err := ConvertGBase8a(n, tc.kind, target)
			require.ErrorIs(t, err, ErrGBase8aIntegerOverflow, tc.kind)
		}
	}
	for _, v := range []any{[]byte("18446744073709551615"), uint64(math.MaxUint64), int64(math.MinInt64)} {
		_, err := ConvertGBase8a(v, "bigint(20) unsigned", GBase8aColumn{Kind: "BIGINT"})
		require.ErrorIs(t, err, ErrGBase8aIntegerOverflow)
	}
	_, err := ConvertGBase8a("4294967295", "integer", GBase8aColumn{Kind: "INT"})
	require.ErrorIs(t, err, ErrGBase8aIntegerOverflow)
	v, err := ConvertGBase8a("4294967295", "integer", GBase8aColumn{Kind: "BIGINT"})
	require.NoError(t, err)
	require.Equal(t, int64(4294967295), v)
}

func TestGBase8aOtherErrorsAreNotIntegerOverflow(t *testing.T) {
	tiny := GBase8aColumn{Kind: "TINYINT"}
	auto := GBase8aColumn{Kind: "TINYINT", Auto: true}
	for _, tc := range []struct {
		src string
		col GBase8aColumn
		v   any
	}{
		{"tinyint", auto, 0}, {"tinyint", auto, nil}, {"tinyint", auto, -1}, {"tinyint", auto, 127},
		{"int", tiny, "1e3"}, {"int", tiny, "128.0"}, {"int", tiny, 128.0},
		{"bigint", tiny, "18446744073709551615999bad"},
		{"decimal", tiny, "128"}, {"bit", tiny, []byte{255}}, {"year", tiny, 2025},
		{"bigint", GBase8aColumn{Kind: "DECIMAL", Precision: 2}, "123"},
	} {
		_, err := ConvertGBase8a(tc.v, tc.src, tc.col)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrGBase8aIntegerOverflow, tc.v)
	}
}
