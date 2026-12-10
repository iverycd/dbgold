package valueconv

import (
	"fmt"

	goora "github.com/sijms/go-ora/v2"
)

// PGOracleFixedNumber accepts only exact driver representations of a source
// NUMERIC. It is shared by the source scan and the actual Oracle bind.
func PGOracleFixedNumber(v any, precision, scale int64) (*goora.Number, error) {
	switch v := v.(type) {
	case string:
		return PGOracleNumber(v, precision, scale)
	case []byte:
		return PGOracleNumber(string(v), precision, scale)
	default:
		return nil, fmt.Errorf("NUMBER(%d,%d) 需要精确十进制源值，收到 %T", precision, scale, v)
	}
}
