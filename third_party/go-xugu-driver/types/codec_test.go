package types

import (
	"bytes"
	"database/sql/driver"
	"math"
	"testing"
	"time"
)

func TestEncodeDecodeScalars(t *testing.T) {
	p, err := EncodeParam(int64(42))
	if err != nil || p.DBType != TypeI8 {
		t.Fatalf("%+v %v", p, err)
	}
	v, err := DecodeCell(int32(TypeI8), p.Data, "date")
	if err != nil || v.(int64) != 42 {
		t.Fatalf("%v %v", v, err)
	}

	p, _ = EncodeParam(true)
	v, _ = DecodeCell(int32(TypeBool), p.Data, "date")
	if v != true {
		t.Fatalf("bool %v", v)
	}

	p, _ = EncodeParam("hi")
	v, _ = DecodeCell(int32(TypeChar), p.Data, "date")
	if v != "hi" {
		t.Fatalf("str %v", v)
	}

	p, _ = EncodeParam([]byte{1, 2})
	v, _ = DecodeCell(int32(TypeBinary), p.Data, "date")
	if !bytes.Equal(v.([]byte), []byte{1, 2}) {
		t.Fatalf("bin %v", v)
	}

	p, _ = EncodeParam(3.5)
	v, _ = DecodeCell(int32(TypeR8), p.Data, "date")
	if math.Abs(v.(float64)-3.5) > 1e-9 {
		t.Fatalf("f64 %v", v)
	}

	now := time.Date(2020, 1, 2, 3, 4, 5, 123*1_000_000, time.UTC)
	p, _ = EncodeParam(now)
	if p.DBType != TypeChar || string(p.Data) != "2020-01-02 03:04:05.123+00:00" {
		t.Fatalf("time.Time bind as CHAR, got type=%d %q", p.DBType, p.Data)
	}

	p, _ = EncodeParam(nil)
	if p.Data != nil {
		t.Fatal("nil should be CHAR NULL")
	}
	v, _ = DecodeCell(int32(TypeChar), nil, "date")
	if v != nil {
		t.Fatal("decode nil")
	}
}

// req: XG-TYPE-08 — empty string / empty []byte must not encode as NULL (data_len=0).
func TestEncodeEmptyStringAndBinaryNotNull(t *testing.T) {
	p, err := EncodeParam("")
	if err != nil {
		t.Fatal(err)
	}
	if p.Data == nil || len(p.Data) == 0 {
		t.Fatalf("empty string must use non-empty placeholder, got %#v", p.Data)
	}

	p, err = EncodeParam([]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Data == nil || len(p.Data) == 0 {
		t.Fatalf("empty []byte must use non-empty placeholder, got %#v", p.Data)
	}
	if p.DBType != TypeBinary {
		t.Fatalf("dbtype %d", p.DBType)
	}

	// Explicit nil []byte is still NULL (same as driver nil).
	var nilBytes []byte
	p, err = EncodeParam(nilBytes)
	if err != nil {
		t.Fatal(err)
	}
	if p.Data != nil {
		t.Fatalf("nil []byte should remain NULL, got %#v", p.Data)
	}
}

func TestEncodeParams(t *testing.T) {
	ps, err := EncodeParams([]driver.Value{int64(1), "a"})
	if err != nil || len(ps) != 2 {
		t.Fatal(err)
	}
}

func TestDecodeDateChar(t *testing.T) {
	d := EncodeDate(time.Date(1970, 1, 2, 0, 0, 0, 0, time.UTC))
	v, err := DecodeCell(int32(TypeDate), d, "char")
	if err != nil || v != "1970-01-02" {
		t.Fatalf("%v %v", v, err)
	}
}

func TestXGCMap(t *testing.T) {
	if MapXGCToWire(XGCNumeric) != TypeChar {
		t.Fatal("numeric should bind as CHAR text")
	}
	if MapXGCToWire(XGCInteger) != TypeI4 {
		t.Fatal("int")
	}
}
