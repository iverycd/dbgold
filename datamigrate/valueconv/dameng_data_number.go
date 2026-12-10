package valueconv

import (
	"fmt"

	"dbgold/datamigrate/typemap"
)

// ValidateDamengFixedNumber checks capacity without allowing decimal rounding.
func ValidateDamengFixedNumber(v any, precision, scale int64) error {
	if precision < 1 || precision > 38 || scale < 0 || scale > precision {
		return fmt.Errorf("无效的达梦目标类型 NUMBER(%d,%d)", precision, scale)
	}
	switch v.(type) {
	case nil, string, []byte:
	default:
		return fmt.Errorf("NUMBER(%d,%d) 需要精确十进制源值，收到 %T", precision, scale, v)
	}
	integer, fraction, err := SQLServerDecimalDigits(v)
	if err != nil {
		return err
	}
	if int64(integer) > precision-scale || int64(fraction) > scale {
		return fmt.Errorf("整数位或小数位超出目标 NUMBER(%d,%d) 范围", precision, scale)
	}
	return nil
}

// ValidateDamengDataNumber also exercises the exact driver encoding used by CopyData.
func ValidateDamengDataNumber(v any, sourceType, databaseType string, precision, scale int64) error {
	switch typemap.OracleDamengBaseType(databaseType) {
	case "NUMBER", "NUMERIC", "DECIMAL", "DEC":
	default:
		return fmt.Errorf("源类型 %s 与计划中的达梦定点列不一致", databaseType)
	}
	if err := ValidateDamengFixedNumber(v, precision, scale); err != nil {
		return err
	}
	switch sourceType {
	case "oracle":
		_, err := OracleDameng(v, databaseType)
		return err
	case "oscar":
		_, err := OscarDameng(v, databaseType)
		return err
	default:
		return fmt.Errorf("不支持从 %s 校验达梦定点数值", sourceType)
	}
}
