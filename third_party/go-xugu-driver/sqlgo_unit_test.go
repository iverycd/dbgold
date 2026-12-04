package xugu

import (
	"database/sql"
	"testing"

	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestRegister(t *testing.T) {
	db, err := sql.Open(DriverName, "IP=127.0.0.1;DB=SYSTEM;User=SYSDBA;PWD=x")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
}

func TestParseDSNExport(t *testing.T) {
	o, err := ParseDSN("IP=a;DB=b;User=c;PWD=d;Port=1")
	if err != nil {
		t.Fatal(err)
	}
	if o.Port != 1 {
		t.Fatal(o.Port)
	}
}

func TestCountPlaceholders(t *testing.T) {
	if n := types.NumInputForSQL("select ? from t where a='?' and b=?"); n != 2 {
		t.Fatalf("n=%d", n)
	}
	if n := types.NumInputForSQL("insert into t values(:param)"); n != 1 {
		t.Fatalf("named n=%d", n)
	}
}

func TestOpenInvalidDSN(t *testing.T) {
	d := &Driver{}
	if _, err := d.Open("not-valid"); err == nil {
		t.Fatal("expected error")
	}
}

func TestXGConstants(t *testing.T) {
	if XG_C_INTEGER != 5 || XG_C_NUMERIC != 9 || XG_C_BLOB != 42 {
		t.Fatal("XG_C_* mismatch")
	}
}
