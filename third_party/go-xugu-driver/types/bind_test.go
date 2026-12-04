package types

import (
	"database/sql/driver"
	"testing"
)

func TestScanPlaceholdersNamed(t *testing.T) {
	pos, named := ScanPlaceholders(`insert into t values(:param)`)
	if pos != 0 || len(named) != 1 || named[0] != "param" {
		t.Fatalf("got pos=%d named=%v", pos, named)
	}
	pos, named = ScanPlaceholders(`insert into t values(:a, :A, :b)`)
	if pos != 0 || len(named) != 2 || named[0] != "a" || named[1] != "b" {
		t.Fatalf("unique names: %v", named)
	}
}

func TestScanPlaceholdersPositionalWins(t *testing.T) {
	pos, named := ScanPlaceholders(`insert into t values(?, :x)`)
	if pos != 1 {
		t.Fatalf("pos=%d", pos)
	}
	_ = named
}

func TestBindArgsNamedSetsWireName(t *testing.T) {
	ps, err := BindArgs(`insert into t values(:param)`, []driver.Value{true})
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Name != "param" {
		t.Fatalf("%+v", ps)
	}
}

func TestNumInputForSQL(t *testing.T) {
	if NumInputForSQL(`select ?`) != 1 {
		t.Fatal("?")
	}
	if NumInputForSQL(`select :a, :b`) != 2 {
		t.Fatal(":name")
	}
}
