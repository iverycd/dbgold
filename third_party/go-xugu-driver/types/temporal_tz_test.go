package types

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestDateTimeTZRoundTrip(t *testing.T) {
	loc := FixedZoneFromMinutes(480) // +08:00
	in := time.Date(2020, 1, 2, 15, 4, 5, 0, loc)
	raw := EncodeDateTimeTZ(in)
	if len(raw) != 10 {
		t.Fatalf("len=%d", len(raw))
	}
	out, err := DecodeDateTimeTZ(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Equal(in) {
		t.Fatalf("equal? got %v want %v", out, in)
	}
	_, off := out.Zone()
	if off != 480*60 {
		t.Fatalf("offset %d", off)
	}
}

func TestDateTimeTZNegativeOffset(t *testing.T) {
	loc := FixedZoneFromMinutes(-300) // -05:00
	in := time.Date(2020, 6, 1, 12, 0, 0, 0, loc)
	out, err := DecodeDateTimeTZ(EncodeDateTimeTZ(in))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Equal(in) {
		t.Fatalf("%v vs %v", out, in)
	}
	_, off := out.Zone()
	if off != -300*60 {
		t.Fatalf("offset %d", off)
	}
}

func TestTimeTZRoundTrip(t *testing.T) {
	raw := EncodeTimeTZ(15*time.Hour+4*time.Minute+5*time.Second+123*time.Millisecond, 480)
	out, err := DecodeTimeTZ(raw)
	if err != nil {
		t.Fatal(err)
	}
	if out.Hour() != 15 || out.Minute() != 4 || out.Second() != 5 || out.Nanosecond() != 123_000_000 {
		t.Fatalf("tod %v", out)
	}
	_, off := out.Zone()
	if off != 480*60 {
		t.Fatalf("offset %d", off)
	}
}

func TestTimeTZLiveSemanticsUTCPlusOffset(t *testing.T) {
	// Live server stores T as UTC ms-of-day: 07:04:05 UTC +08:00 → wall 15:04:05.
	var raw [6]byte
	binary.BigEndian.PutUint32(raw[0:4], uint32(int32((7*time.Hour + 4*time.Minute + 5*time.Second).Milliseconds())))
	binary.BigEndian.PutUint16(raw[4:6], uint16(int16(480)))
	out, err := DecodeTimeTZ(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	if out.Format("15:04:05-07:00") != "15:04:05+08:00" {
		t.Fatalf("%v", out)
	}
}

func TestDecodeCellTZModes(t *testing.T) {
	loc := FixedZoneFromMinutes(480)
	in := time.Date(2020, 1, 2, 15, 4, 5, 0, loc)
	raw := EncodeDateTimeTZ(in)

	v, err := DecodeCell(int32(TypeDateTimeTZ), raw, "date")
	if err != nil {
		t.Fatal(err)
	}
	got := v.(time.Time)
	if !got.Equal(in) {
		t.Fatalf("%v", got)
	}

	v, err = DecodeCell(int32(TypeDateTimeTZ), raw, "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "2020-01-02 15:04:05+08:00" {
		t.Fatalf("char %q", v)
	}

	inMs := time.Date(2020, 1, 2, 15, 4, 5, 123*1_000_000, loc)
	v, err = DecodeCell(int32(TypeDateTimeTZ), EncodeDateTimeTZ(inMs), "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "2020-01-02 15:04:05.123+08:00" {
		t.Fatalf("char ms %q", v)
	}

	traw := EncodeTimeTZ(3*time.Hour, -480) // wall 03:00-08:00
	v, err = DecodeCell(int32(TypeTimeTZ), traw, "date")
	if err != nil {
		t.Fatal(err)
	}
	tt := v.(time.Time)
	if tt.Hour() != 3 {
		t.Fatal(tt)
	}
	v, err = DecodeCell(int32(TypeTimeTZ), traw, "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "03:00:00-08:00" {
		t.Fatalf("time char %q", v)
	}

	v, err = DecodeCell(int32(TypeTimeTZ), EncodeTimeTZ(3*time.Hour+7*time.Millisecond, 480), "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "03:00:00.007+08:00" {
		t.Fatalf("time char ms %q", v)
	}
}

func TestDateTimeCharOmitZeroMillis(t *testing.T) {
	zero := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	v, err := DecodeCell(int32(TypeDateTime), EncodeDateTime(zero), "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "2020-01-02 03:04:05" {
		t.Fatalf("%q", v)
	}
	with := time.Date(2020, 1, 2, 3, 4, 5, 456*1_000_000, time.UTC)
	v, err = DecodeCell(int32(TypeDateTime), EncodeDateTime(with), "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "2020-01-02 03:04:05.456" {
		t.Fatalf("%q", v)
	}
}
