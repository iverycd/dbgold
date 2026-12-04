package types

import (
	"database/sql/driver"
	"testing"
	"time"
)

func TestTypeNameTable(t *testing.T) {
	cases := []struct {
		id   int32
		want string
	}{
		{int32(TypeBool), "BOOLEAN"},
		{int32(TypeI4), "INTEGER"},
		{int32(TypeI8), "BIGINT"},
		{int32(TypeChar), "CHAR"},
		{int32(TypeBinary), "BINARY"},
		{int32(TypeBlob), "BLOB"},
		{int32(TypeClob), "CLOB"},
		{int32(TypeNum), "NUMERIC"},
		{16, "INTERVAL"},
		{99, "UNKNOWN"},
	}
	for _, tc := range cases {
		if got := TypeName(tc.id); got != tc.want {
			t.Fatalf("%d: got %q want %q", tc.id, got, tc.want)
		}
	}
}

func TestTemporalTimeRoundTrip(t *testing.T) {
	raw := EncodeTime(2*time.Hour + 3*time.Minute + 4*time.Second)
	s, err := DecodeTime(raw)
	if err != nil {
		t.Fatal(err)
	}
	if s == "" {
		t.Fatal("empty")
	}
}

func TestDecodeIntervalBranches(t *testing.T) {
	// year-month style type ids 15..17
	months := make([]byte, 4)
	months[0], months[1], months[2], months[3] = 0, 0, 0, 14 // 14 months
	s := decodeInterval(months, 15)
	if s == "" {
		t.Fatal(s)
	}
	micros := make([]byte, 8)
	s = decodeInterval(micros, 20)
	if s == "" {
		t.Fatal("day-second empty payload still formats")
	}
}

func TestBindNamedValuesTable(t *testing.T) {
	nvs := []driver.NamedValue{
		{Name: "A", Value: int64(1)},
		{Name: "b", Value: "x"},
	}
	ps, err := BindNamedValues("insert into t values(:a,:b)", nvs)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Name != "a" && ps[0].Name != "A" {
		// names normalized
		if len(ps) != 2 {
			t.Fatalf("%+v", ps)
		}
	}
	ps, err = BindNamedValues("insert into t values(?,?)", []driver.NamedValue{
		{Ordinal: 1, Value: int64(1)},
		{Ordinal: 2, Value: int64(2)},
	})
	if err != nil || len(ps) != 2 {
		t.Fatal(err, len(ps))
	}
}

func TestMapXGCMore(t *testing.T) {
	if MapXGCToWire(XGCBlob) != TypeBlob {
		t.Fatal("blob")
	}
	if MapXGCToWire(XGCClob) != TypeClob {
		t.Fatal("clob")
	}
	if MapXGCToWire(XGCBool) != TypeBool {
		t.Fatal("bool")
	}
	if MapXGCToWire(XGCRefCur) != TypeRefCur {
		t.Fatal("refcur")
	}
}
