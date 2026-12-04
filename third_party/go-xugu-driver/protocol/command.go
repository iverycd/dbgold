package protocol

import "encoding/binary"

const ParamInput int16 = 1
const ParamOutput int16 = 2
const ParamInOut int16 = 3

// WireParam is one bound parameter on the '?' command frame.
type WireParam struct {
	Name   string
	InOut  int16
	DBType int16
	Data   []byte
}

// EncodeCommand builds '?' + sql_len:i32be + SQL + NUL + param_count + parameters.
func EncodeCommand(sql string, params []WireParam) []byte {
	sqlBytes := []byte(sql)
	size := 1 + 4 + len(sqlBytes) + 1 + 4
	nameBytes := make([][]byte, len(params))
	for i, p := range params {
		nameBytes[i] = []byte(p.Name)
		size += 2 + len(nameBytes[i]) + 2 + 2 + 4 + len(p.Data)
	}
	out := make([]byte, size)
	o := 0
	out[o] = '?'
	o++
	binary.BigEndian.PutUint32(out[o:], uint32(len(sqlBytes)))
	o += 4
	copy(out[o:], sqlBytes)
	o += len(sqlBytes)
	out[o] = 0
	o++
	binary.BigEndian.PutUint32(out[o:], uint32(len(params)))
	o += 4
	for i, p := range params {
		nb := nameBytes[i]
		binary.BigEndian.PutUint16(out[o:], uint16(len(nb)))
		o += 2
		copy(out[o:], nb)
		o += len(nb)
		binary.BigEndian.PutUint16(out[o:], uint16(p.InOut))
		o += 2
		binary.BigEndian.PutUint16(out[o:], uint16(p.DBType))
		o += 2
		binary.BigEndian.PutUint32(out[o:], uint32(len(p.Data)))
		o += 4
		if len(p.Data) > 0 {
			copy(out[o:], p.Data)
			o += len(p.Data)
		}
	}
	return out
}
