package protocol

import (
	"encoding/binary"
	"fmt"
)

func PackI16(v int16) []byte {
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, uint16(v))
	return b
}

func PackI32(v int32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

func PackI64(v int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(v))
	return b
}

func UnpackI16(b []byte) (int16, error) {
	if len(b) < 2 {
		return 0, fmt.Errorf("i16 truncated")
	}
	return int16(binary.BigEndian.Uint16(b[:2])), nil
}

func UnpackI32(b []byte) (int32, error) {
	if len(b) < 4 {
		return 0, fmt.Errorf("i32 truncated")
	}
	return int32(binary.BigEndian.Uint32(b[:4])), nil
}

func UnpackI64(b []byte) (int64, error) {
	if len(b) < 8 {
		return 0, fmt.Errorf("i64 truncated")
	}
	return int64(binary.BigEndian.Uint64(b[:8])), nil
}

func PackStr32(data []byte) []byte {
	out := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(out[:4], uint32(len(data)))
	copy(out[4:], data)
	return out
}

func UnpackStr32(b []byte) (data []byte, n int, err error) {
	if len(b) < 4 {
		return nil, 0, fmt.Errorf("str32 truncated")
	}
	l, err := UnpackI32(b[:4])
	if err != nil {
		return nil, 0, err
	}
	if l < 0 {
		return nil, 0, fmt.Errorf("negative str32 length: %d", l)
	}
	if len(b) < 4+int(l) {
		return nil, 0, fmt.Errorf("str32 truncated")
	}
	out := make([]byte, l)
	copy(out, b[4:4+int(l)])
	return out, 4 + int(l), nil
}
