package types

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
)

// EncodeParam maps a driver.Value onto a protocol parameter (SQLGO-TYP-*).
func EncodeParam(v driver.Value) (protocol.WireParam, error) {
	if v == nil {
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeChar, Data: nil}, nil
	}
	switch x := v.(type) {
	case int64:
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeI8, Data: protocol.PackI64(x)}, nil
	case int:
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeI8, Data: protocol.PackI64(int64(x))}, nil
	case int32:
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeI4, Data: protocol.PackI32(x)}, nil
	case int16:
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeI2, Data: protocol.PackI16(x)}, nil
	case int8:
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeI1, Data: []byte{byte(x)}}, nil
	case uint8:
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeI1, Data: []byte{x}}, nil
	case float64:
		bits := math.Float64bits(x)
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeR8, Data: protocol.PackI64(int64(bits))}, nil
	case float32:
		bits := math.Float32bits(x)
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeR4, Data: protocol.PackI32(int32(bits))}, nil
	case bool:
		b := byte(0)
		if x {
			b = 1
		}
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeBool, Data: []byte{b}}, nil
	case string:
		data := []byte(x)
		if len(data) == 0 {
			data = []byte{0}
		}
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeChar, Data: data}, nil
	case []byte:
		// Typed nil []byte → SQL NULL (data_len=0). Non-nil empty → placeholder (XG-TYPE-08).
		if x == nil {
			return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeBinary, Data: nil}, nil
		}
		data := x
		if len(data) == 0 {
			data = []byte{0}
		}
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeBinary, Data: data}, nil
	case time.Time:
		return encodeTimeParam(x, nil)
	default:
		s := fmt.Sprint(x)
		data := []byte(s)
		if len(data) == 0 {
			data = []byte{0}
		}
		return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeChar, Data: data}, nil
	}
}

// EncodeParamLoc is EncodeParam with session LOC (wall + offset in CHAR text).
func EncodeParamLoc(v driver.Value, loc *time.Location) (protocol.WireParam, error) {
	if t, ok := v.(time.Time); ok {
		return encodeTimeParam(t, loc)
	}
	return EncodeParam(v)
}

func encodeTimeParam(x time.Time, loc *time.Location) (protocol.WireParam, error) {
	// Align with MySQL/old-driver: bind time.Time as CHAR datetime text.
	// Always include milliseconds and numeric zone offset so DATETIME_TZ keeps TZ.
	s := FormatTimeParamString(x, loc)
	return protocol.WireParam{InOut: protocol.ParamInput, DBType: TypeChar, Data: []byte(s)}, nil
}

// EncodeParams converts a slice of driver.Value.
func EncodeParams(args []driver.Value) ([]protocol.WireParam, error) {
	return EncodeParamsLoc(args, nil)
}

// EncodeParamsLoc encodes args; session LOC affects time.Time CHAR formatting.
func EncodeParamsLoc(args []driver.Value, loc *time.Location) ([]protocol.WireParam, error) {
	out := make([]protocol.WireParam, len(args))
	for i, a := range args {
		p, err := EncodeParamLoc(a, loc)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}

// DecodeCell maps a result cell to a driver.Value (SQLGO-ROW-03, SQLGO-TYP-*).
func DecodeCell(typeID int32, data []byte, dateType string) (driver.Value, error) {
	return DecodeCellLoc(typeID, data, dateType, nil)
}

// DecodeCellLoc is DecodeCell with LOC for naive DATE/DATETIME Location tagging.
func DecodeCellLoc(typeID int32, data []byte, dateType string, loc *time.Location) (driver.Value, error) {
	if data == nil {
		return nil, nil
	}
	switch int16(typeID) {
	case TypeBool:
		return decodeBool(data), nil
	case TypeI1:
		if len(data) == 0 {
			return int64(0), nil
		}
		return int64(int8(data[0])), nil
	case TypeI2:
		if len(data) < 2 {
			return int64(0), nil
		}
		v, _ := protocol.UnpackI16(data)
		return int64(v), nil
	case TypeI4:
		if len(data) < 4 {
			return int64(0), nil
		}
		v, _ := protocol.UnpackI32(data)
		return int64(v), nil
	case TypeI8:
		if len(data) < 8 {
			return int64(0), nil
		}
		v, _ := protocol.UnpackI64(data)
		return v, nil
	case TypeR4:
		if len(data) < 4 {
			return float64(0), nil
		}
		bits, _ := protocol.UnpackI32(data)
		return float64(math.Float32frombits(uint32(bits))), nil
	case TypeR8:
		if len(data) < 8 {
			return float64(0), nil
		}
		bits, _ := protocol.UnpackI64(data)
		return math.Float64frombits(uint64(bits)), nil
	case TypeDate:
		t, err := DecodeDate(data)
		if err != nil {
			return nil, err
		}
		if dateType == "char" {
			return t.Format("2006-01-02"), nil
		}
		return AttachLocation(t, loc), nil
	case TypeTime:
		s, err := DecodeTime(data)
		if err != nil {
			return nil, err
		}
		return s, nil
	case TypeTimeTZ:
		t, err := DecodeTimeTZ(data)
		if err != nil {
			return nil, err
		}
		if dateType == "char" {
			return formatTimeTZChar(t), nil
		}
		return t, nil
	case TypeDateTime:
		t, err := DecodeDateTime(data)
		if err != nil {
			return nil, err
		}
		if dateType == "char" {
			return formatDateTimeChar(t), nil
		}
		return AttachLocation(t, loc), nil
	case TypeDateTimeTZ:
		t, err := DecodeDateTimeTZ(data)
		if err != nil {
			return nil, err
		}
		if dateType == "char" {
			return formatDateTimeTZChar(t), nil
		}
		return t, nil
	case TypeNum:
		// Prefer string to preserve NUMERIC/DECIMAL precision (SQLGO-TYP-07).
		return strings.TrimRight(string(data), "\x00"), nil
	case TypeBinary:
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil
	case TypeBlob, TypeClob:
		return decodeLobCell(data, int16(typeID))
	default:
		if typeID >= 15 && typeID <= 27 {
			return decodeInterval(data, typeID), nil
		}
		s := strings.TrimRight(string(data), "\x00")
		return s, nil
	}
}

// LobRef is a descriptor-mode LOB cell requiring Session.LobGet (XG-TYPE-01).
type LobRef struct {
	Data []byte
}

func decodeLobCell(data []byte, typeID int16) (driver.Value, error) {
	if len(data) == 0 {
		return nil, nil
	}
	switch data[0] {
	case 'c', 'b':
		out := make([]byte, len(data)-1)
		copy(out, data[1:])
		if typeID == TypeClob {
			return string(out), nil
		}
		return out, nil
	case 'C', 'B':
		raw := make([]byte, len(data))
		copy(raw, data)
		return LobRef{Data: raw}, nil
	default:
		out := make([]byte, len(data))
		copy(out, data)
		if typeID == TypeClob {
			return string(out), nil
		}
		return out, nil
	}
}

func decodeBool(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if len(data) == 1 {
		b := data[0]
		switch b {
		case 0, '0', 'F', 'f', 'N', 'n':
			return false
		case 1, '1', 'T', 't', 'Y', 'y':
			return true
		default:
			return b != 0
		}
	}
	s := strings.TrimSpace(strings.TrimRight(string(data), "\x00"))
	switch strings.ToUpper(s) {
	case "FALSE", "F", "0", "NO":
		return false
	case "TRUE", "T", "1", "YES":
		return true
	default:
		return data[0] != 0
	}
}

func decodeInterval(data []byte, typeID int32) string {
	if typeID >= 15 && typeID <= 17 {
		if len(data) < 4 {
			return strings.TrimRight(string(data), "\x00")
		}
		months := int32(binary.BigEndian.Uint32(data[:4]))
		y := months / 12
		m := months % 12
		if m < 0 {
			y--
			m += 12
		}
		return fmt.Sprintf("%d-%02d", y, m)
	}
	if len(data) >= 8 {
		micros := int64(binary.BigEndian.Uint64(data[:8]))
		total := micros / 1_000_000
		const daySec = 24 * 60 * 60
		days := int(total / daySec)
		rem := total % daySec
		if rem < 0 {
			days--
			rem += daySec
		}
		hours := int(rem / 3600)
		rem %= 3600
		mins := int(rem / 60)
		secs := int(rem % 60)
		return fmt.Sprintf("%d %d:%02d:%02d", days, hours, mins, secs)
	}
	if len(data) >= 4 {
		v := int32(binary.BigEndian.Uint32(data[:4]))
		return strconv.FormatInt(int64(v), 10)
	}
	return strings.TrimRight(string(data), "\x00")
}
