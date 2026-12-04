package types

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestTemporalRoundTripDateModes(t *testing.T) {
	day := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	raw := EncodeDate(day)

	v, err := DecodeCell(int32(TypeDate), raw, "date")
	if err != nil {
		t.Fatal(err)
	}
	got := v.(time.Time)
	if got.Format("2006-01-02") != "2020-01-02" {
		t.Fatalf("date object %v", got)
	}

	v, err = DecodeCell(int32(TypeDate), raw, "char")
	if err != nil || v.(string) != "2020-01-02" {
		t.Fatalf("date char %v %v", v, err)
	}
}

func TestTemporalRoundTripTime(t *testing.T) {
	raw := EncodeTime(15*time.Hour + 4*time.Minute + 5*time.Second + 123*time.Millisecond)
	v, err := DecodeCell(int32(TypeTime), raw, "date")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "15:04:05.123" {
		t.Fatalf("time always string got %q", v)
	}
	raw0 := EncodeTime(15*time.Hour + 4*time.Minute + 5*time.Second)
	v, _ = DecodeCell(int32(TypeTime), raw0, "char")
	if v.(string) != "15:04:05" {
		t.Fatalf("omit ms %q", v)
	}
}

func TestTemporalRoundTripDateTimeWriteRead(t *testing.T) {
	in := time.Date(2020, 1, 2, 15, 4, 5, 123*1_000_000, time.UTC)
	p, err := EncodeParam(in)
	if err != nil {
		t.Fatal(err)
	}
	if p.DBType != TypeChar || string(p.Data) != "2020-01-02 15:04:05.123+00:00" {
		t.Fatalf("encode param type=%d %q", p.DBType, p.Data)
	}

	// Result-side char decode still omits zero ms / uses binary path for wire cells.
	in0 := time.Date(2020, 1, 2, 15, 4, 5, 0, time.UTC)
	v, _ := DecodeCell(int32(TypeDateTime), EncodeDateTime(in0), "char")
	if v.(string) != "2020-01-02 15:04:05" {
		t.Fatalf("char zero ms %q", v)
	}
	v, _ = DecodeCell(int32(TypeDateTime), EncodeDateTime(in), "char")
	if v.(string) != "2020-01-02 15:04:05.123" {
		t.Fatalf("char ms %q", v)
	}
}

func TestTemporalRoundTripDateTimeTZWriteRead(t *testing.T) {
	loc := FixedZoneFromMinutes(480)
	in := time.Date(2020, 1, 2, 15, 4, 5, 123*1_000_000, loc)
	raw := EncodeDateTimeTZ(in)
	if len(raw) != 10 {
		t.Fatalf("len %d", len(raw))
	}
	tz := int16(binary.BigEndian.Uint16(raw[8:10]))
	if tz != 480 {
		t.Fatalf("tz field %d", tz)
	}

	v, err := DecodeCell(int32(TypeDateTimeTZ), raw, "date")
	if err != nil {
		t.Fatal(err)
	}
	got := v.(time.Time)
	if !got.Equal(in) {
		t.Fatalf("%v vs %v", got, in)
	}
	_, off := got.Zone()
	if off != 480*60 {
		t.Fatalf("off %d", off)
	}

	v, err = DecodeCell(int32(TypeDateTimeTZ), raw, "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "2020-01-02 15:04:05.123+08:00" {
		t.Fatalf("char %q", v)
	}
}

func TestTemporalRoundTripTimeTZWriteRead(t *testing.T) {
	tod := 15*time.Hour + 4*time.Minute + 5*time.Second + 7*time.Millisecond
	raw := EncodeTimeTZ(tod, 480) // wall 15:04:05.007+08:00 → UTC 07:04:05.007
	utcWire := int32(binary.BigEndian.Uint32(raw[:4]))
	if utcWire != int32((7*time.Hour + 4*time.Minute + 5*time.Second + 7*time.Millisecond).Milliseconds()) {
		t.Fatalf("utc wire ms %d", utcWire)
	}

	v, err := DecodeCell(int32(TypeTimeTZ), raw, "date")
	if err != nil {
		t.Fatal(err)
	}
	got := v.(time.Time)
	if got.Hour() != 15 || got.Minute() != 4 || got.Second() != 5 || got.Nanosecond() != 7_000_000 {
		t.Fatalf("%v", got)
	}
	_, off := got.Zone()
	if off != 480*60 {
		t.Fatalf("off %d", off)
	}

	v, err = DecodeCell(int32(TypeTimeTZ), raw, "char")
	if err != nil {
		t.Fatal(err)
	}
	if v.(string) != "15:04:05.007+08:00" {
		t.Fatalf("char %q", v)
	}
}

func TestEncodeParamTimeTimeAsCharWithMSAndZone(t *testing.T) {
	utc := time.Date(2020, 1, 2, 15, 4, 5, 0, time.UTC)
	p, err := EncodeParam(utc)
	if err != nil {
		t.Fatal(err)
	}
	if p.DBType != TypeChar || string(p.Data) != "2020-01-02 15:04:05.000+00:00" {
		t.Fatalf("UTC CHAR got type=%d %q", p.DBType, p.Data)
	}

	loc := FixedZoneFromMinutes(480)
	in := time.Date(2020, 1, 2, 15, 4, 5, 123*1_000_000, loc)
	p, err = EncodeParam(in)
	if err != nil {
		t.Fatal(err)
	}
	if p.DBType != TypeChar || string(p.Data) != "2020-01-02 15:04:05.123+08:00" {
		t.Fatalf("FixedZone CHAR got type=%d %q", p.DBType, p.Data)
	}

	bj, _ := time.LoadLocation("Asia/Shanghai")
	p, err = EncodeParamLoc(utc, bj)
	if err != nil {
		t.Fatal(err)
	}
	// 15:04 UTC → 23:04 +08
	if string(p.Data) != "2020-01-02 23:04:05.000+08:00" {
		t.Fatalf("LOC pack %q", p.Data)
	}
}
