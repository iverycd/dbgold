package types

// Bind-side XG_C_* constants (XG-MOD-02).
const (
	XGCNull                = 0
	XGCBool                = 1
	XGCChar                = 2
	XGCTinyInt             = 3
	XGCShort               = 4
	XGCSmallInt            = 4
	XGCInteger             = 5
	XGCBigInt              = 6
	XGCFloat               = 7
	XGCDouble              = 8
	XGCNumeric             = 9
	XGCDate                = 10
	XGCTime                = 11
	XGCTimeTZ              = 12
	XGCDateTime            = 13
	XGCTimestamp           = 13
	XGCDateTimeTZ          = 14
	XGCBinary              = 15
	XGCNVarBinary          = 18
	XGCInterval            = 21
	DateTimeAsLong         = 23
	XGCIntervalYearToMonth = 28
	XGCIntervalDayToSecond = 31
	XGCLob                 = 40
	XGCClob                = 41
	XGCBlob                = 42
	XGCRefCur              = 58
	XGCNChar               = 62
	XGCCharN1              = 63
)

// MapXGCToWire maps a bind XG_C_* code to a protocol DataTypeID.
func MapXGCToWire(xgc int) int16 {
	switch xgc {
	case XGCBool:
		return TypeBool
	case XGCTinyInt:
		return TypeI1
	case XGCSmallInt:
		return TypeI2
	case XGCInteger:
		return TypeI4
	case XGCBigInt:
		return TypeI8
	case XGCFloat:
		return TypeR4
	case XGCDouble:
		return TypeR8
	case XGCNumeric:
		return TypeChar
	case XGCDate:
		return TypeDate
	case XGCTime:
		return TypeTime
	case XGCTimeTZ:
		return TypeTimeTZ
	case XGCDateTime:
		return TypeDateTime
	case XGCDateTimeTZ:
		return TypeDateTimeTZ
	case XGCBinary, XGCNVarBinary:
		return TypeBinary
	case XGCLob, XGCClob:
		return TypeClob
	case XGCBlob:
		return TypeBlob
	case XGCNChar, XGCCharN1:
		return TypeNChar
	case XGCRefCur:
		return TypeRefCur
	case XGCIntervalYearToMonth, XGCInterval:
		return 16
	case XGCIntervalDayToSecond:
		return 24
	default:
		return TypeChar
	}
}
