package valueconv

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDamengFixedNumberExactCapacity(t *testing.T) {
	for _, v := range []any{nil, "-999.9900", []byte("123e-2"), "0.000000"} {
		require.NoError(t, ValidateDamengFixedNumber(v, 5, 2), "%v", v)
	}
	for _, v := range []any{"1000", "0.001", "NaN", "1/2", 1.25} {
		require.Error(t, ValidateDamengFixedNumber(v, 5, 2), "%v", v)
	}
	require.Error(t, ValidateDamengFixedNumber("0", 39, 2))
}

func TestDamengDataNumberValidatesDriverEncoding(t *testing.T) {
	for _, src := range []string{"oracle", "oscar"} {
		require.NoError(t, ValidateDamengDataNumber("-1.234500", src, "NUMERIC", 20, 6))
		require.ErrorContains(t, ValidateDamengDataNumber("-1234567890123456789012345678901234567.1", src, "NUMERIC", 38, 1), "驱动无法无损编码")
		require.Error(t, ValidateDamengDataNumber("1.23", src, "FLOAT", 20, 6))
	}
}
