package types

// Protocol DataTypeID values (通信协议 §16). Gaps are preserved.
const (
	TypeEmpty      int16 = 0
	TypeNull       int16 = 1
	TypeBool       int16 = 2
	TypeI1         int16 = 3
	TypeI2         int16 = 4
	TypeI4         int16 = 5
	TypeI8         int16 = 6
	TypeNum        int16 = 7
	TypeR4         int16 = 8
	TypeR8         int16 = 9
	TypeDate       int16 = 10
	TypeTime       int16 = 11
	TypeTimeTZ     int16 = 12
	TypeDateTime   int16 = 13
	TypeDateTimeTZ int16 = 14
	TypeChar       int16 = 30
	TypeNChar      int16 = 31
	TypeClob       int16 = 32
	TypeBinary     int16 = 33
	TypeBlob       int16 = 34
	TypeStream     int16 = 44
	TypeRefCur     int16 = 1008
)

// TypeName returns a display name for a wire type id.
func TypeName(id int32) string {
	switch int16(id) {
	case TypeBool:
		return "BOOLEAN"
	case TypeI1:
		return "TINYINT"
	case TypeI2:
		return "SMALLINT"
	case TypeI4:
		return "INTEGER"
	case TypeI8:
		return "BIGINT"
	case TypeNum:
		return "NUMERIC"
	case TypeR4:
		return "FLOAT"
	case TypeR8:
		return "DOUBLE"
	case TypeDate:
		return "DATE"
	case TypeTime:
		return "TIME"
	case TypeTimeTZ:
		return "TIME_TZ"
	case TypeDateTime:
		return "DATETIME"
	case TypeDateTimeTZ:
		return "DATETIME_TZ"
	case TypeChar:
		return "CHAR"
	case TypeNChar:
		return "NCHAR"
	case TypeClob:
		return "CLOB"
	case TypeBinary:
		return "BINARY"
	case TypeBlob:
		return "BLOB"
	default:
		if id >= 15 && id <= 27 {
			return "INTERVAL"
		}
		return "UNKNOWN"
	}
}
