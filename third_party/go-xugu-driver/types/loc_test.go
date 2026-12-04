package types

import (
	"testing"
	"time"
)

func TestAttachLocationAndFormatParam(t *testing.T) {
	bj, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	abs := time.Date(2020, 1, 2, 12, 0, 0, 0, time.UTC)
	tagged := AttachLocation(abs, bj)
	if tagged.Location() != bj || tagged.Hour() != 12 {
		t.Fatalf("attach %v", tagged)
	}
	s := FormatTimeParamString(abs, bj)
	if s != "2020-01-02 20:00:00.000+08:00" {
		t.Fatalf("format %q", s)
	}
}

func TestDecodeCellLocDateTime(t *testing.T) {
	bj, _ := time.LoadLocation("Asia/Shanghai")
	raw := EncodeDateTime(time.Date(2020, 1, 2, 15, 4, 5, 0, time.UTC))
	v, err := DecodeCellLoc(int32(TypeDateTime), raw, "date", bj)
	if err != nil {
		t.Fatal(err)
	}
	got := v.(time.Time)
	if got.Location().String() != "Asia/Shanghai" || got.Hour() != 15 {
		t.Fatalf("%v loc=%s", got, got.Location())
	}
	// TZ types ignore LOC.
	tzRaw := EncodeDateTimeTZ(time.Date(2020, 1, 2, 15, 4, 5, 0, FixedZoneFromMinutes(-300)))
	v, err = DecodeCellLoc(int32(TypeDateTimeTZ), tzRaw, "date", bj)
	if err != nil {
		t.Fatal(err)
	}
	_, off := v.(time.Time).Zone()
	if off != -300*60 {
		t.Fatalf("tz should keep wire offset, got %d", off)
	}
}
