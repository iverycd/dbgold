package protocol

import (
	"bytes"
	"testing"
)

func TestPackUnpack(t *testing.T) {
	if v, err := UnpackI16(PackI16(-2)); err != nil || v != -2 {
		t.Fatalf("i16 %v %v", v, err)
	}
	if v, err := UnpackI32(PackI32(0x01020304)); err != nil || v != 0x01020304 {
		t.Fatalf("i32 %v %v", v, err)
	}
	if v, err := UnpackI64(PackI64(-9)); err != nil || v != -9 {
		t.Fatalf("i64 %v %v", v, err)
	}
	raw := PackStr32([]byte("ab"))
	got, n, err := UnpackStr32(raw)
	if err != nil || n != 6 || string(got) != "ab" {
		t.Fatalf("str32 %q n=%d err=%v", got, n, err)
	}
}

func TestEncodeCommandSelect1(t *testing.T) {
	got := EncodeCommand("select 1", nil)
	want := []byte{0x3F, 0x00, 0x00, 0x00, 0x08, 's', 'e', 'l', 'e', 'c', 't', ' ', '1', 0x00, 0x00, 0x00, 0x00, 0x00}
	if !bytes.Equal(got, want) {
		t.Fatalf("\n got %x\nwant %x", got, want)
	}
}

func TestEncodeCommandParam(t *testing.T) {
	got := EncodeCommand("select ?", []WireParam{{InOut: ParamInput, DBType: 30, Data: []byte("x")}})
	if got[0] != '?' {
		t.Fatal("missing ?")
	}
	if got[len(got)-1] != 'x' {
		t.Fatalf("tail %x", got)
	}
}

func TestLoginResponseK(t *testing.T) {
	m := &MemoryTransport{Reads: []byte{'K'}}
	v, err := ParseLoginResponse(m, "301")
	if err != nil || v != "201" {
		t.Fatalf("got %s err=%v", v, err)
	}
}

func TestLoginResponseN(t *testing.T) {
	m := &MemoryTransport{Reads: []byte{'N', 0, 0, 0, 0, 'K'}}
	v, err := ParseLoginResponse(m, "301")
	if err != nil || v != "301" {
		t.Fatalf("got %s err=%v", v, err)
	}
}

func TestLoginResponseAuthError(t *testing.T) {
	// E + str32 "bad"
	msg := []byte("bad")
	buf := []byte{'E', 0, 0, 0, byte(len(msg))}
	buf = append(buf, msg...)
	m := &MemoryTransport{Reads: buf}
	_, err := ParseLoginResponse(m, "301")
	ae, ok := err.(*LoginAuthError)
	if !ok || ae.Message != "bad" {
		t.Fatalf("want LoginAuthError got %T %v", err, err)
	}
}

func TestReadBundleK(t *testing.T) {
	m := &MemoryTransport{Reads: []byte{'K'}}
	b, err := ReadBundle(m, 301)
	if err != nil || b == nil {
		t.Fatal(err)
	}
}

func TestReadBundleUpdate(t *testing.T) {
	// U + affected 2 + K
	m := &MemoryTransport{Reads: []byte{'U', 0, 0, 0, 2, 'K'}}
	b, err := ReadBundle(m, 301)
	if err != nil {
		t.Fatal(err)
	}
	if b.RowsAffected() != 2 {
		t.Fatalf("affected %d", b.RowsAffected())
	}
}
