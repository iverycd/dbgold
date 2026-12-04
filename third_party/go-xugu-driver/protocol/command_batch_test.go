package protocol

import (
	"encoding/binary"
	"testing"
)

func TestEncodeBatchCommandCombined(t *testing.T) {
	rows := [][]WireParam{
		{{InOut: ParamInput, DBType: 6, Data: PackI64(1)}, {InOut: ParamInput, DBType: 30, Data: []byte("a")}},
		{{InOut: ParamInput, DBType: 6, Data: PackI64(2)}, {InOut: ParamInput, DBType: 30, Data: []byte("b")}},
	}
	frame := EncodeBatchCommand("insert into t values(?,?)", rows, 301)
	if frame[0] != '?' {
		t.Fatal("tag")
	}
	// skip sql
	sqlLen := int(binary.BigEndian.Uint32(frame[1:5]))
	off := 1 + 4 + sqlLen + 1
	combined := binary.BigEndian.Uint32(frame[off : off+4])
	paramCount := combined & 0xffff
	arrayCount := combined >> 16
	if paramCount != 2 || arrayCount != 2 {
		t.Fatalf("combined param=%d array=%d", paramCount, arrayCount)
	}
}

func TestEncodeStreamLoadPayloadNullBits(t *testing.T) {
	payload, err := EncodeStreamLoadPayload(2, [][][]byte{
		{[]byte("x"), nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) < 5 {
		t.Fatalf("%x", payload)
	}
}
