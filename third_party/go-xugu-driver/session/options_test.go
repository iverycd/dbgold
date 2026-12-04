package session

import (
	"testing"
	"time"
)

func TestParseDSN(t *testing.T) {
	o, err := ParseDSN("IP=127.0.0.1,10.0.0.2;Port=5138;DB=SYSTEM;User=SYSDBA;PWD=secret;USE_SSL=on;AUTO_COMMIT=off")
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Hosts) != 2 || o.Hosts[0] != "127.0.0.1" {
		t.Fatalf("hosts %#v", o.Hosts)
	}
	if o.Port != 5138 || o.Database != "SYSTEM" || o.User != "SYSDBA" || o.Password != "secret" {
		t.Fatalf("%+v", o)
	}
	if !o.UseSSL || o.AutoCommit {
		t.Fatalf("ssl/ac %+v", o)
	}
}

func TestParseDSNMissing(t *testing.T) {
	if _, err := ParseDSN("Port=1;DB=x;User=y"); err == nil {
		t.Fatal("expected missing host")
	}
	if _, err := ParseDSN("IP=1.1.1.1;User=y"); err == nil {
		t.Fatal("expected missing db")
	}
	if _, err := ParseDSN("not-a-dsn"); err == nil {
		t.Fatal("expected invalid segment")
	}
}

func TestParseDSNAliases(t *testing.T) {
	o, err := ParseDSN("HOST=h;DATABASE=d;USER=u;PASSWORD=p;USESSL=true;CHARSET=UTF8")
	if err != nil {
		t.Fatal(err)
	}
	if o.Hosts[0] != "h" || o.Database != "d" || o.Charset != "UTF8" || !o.UseSSL {
		t.Fatalf("%+v", o)
	}
	if o.IPSCooldown != DefaultIPSCooldown {
		t.Fatalf("default cooldown %v", o.IPSCooldown)
	}
}

func TestParseDSNLoc(t *testing.T) {
	o, err := ParseDSN("IP=h;DB=d;User=u;PWD=p;LOC=UTC")
	if err != nil {
		t.Fatal(err)
	}
	if o.Loc != time.UTC {
		t.Fatalf("loc %#v", o.Loc)
	}
	o, err = ParseDSN("IP=h;DB=d;User=u;PWD=p;LOC=Local")
	if err != nil {
		t.Fatal(err)
	}
	if o.Loc != time.Local {
		t.Fatal("want Local")
	}
	o, err = ParseDSN("IP=h;DB=d;User=u;PWD=p;TIMEZONE=Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if o.Loc == nil || o.Loc.String() != "Asia/Shanghai" {
		t.Fatalf("%v", o.Loc)
	}
	if _, err := ParseDSN("IP=h;DB=d;User=u;PWD=p;LOC=Not/AZone"); err == nil {
		t.Fatal("expected invalid LOC")
	}
}

func TestParseDSNIPSCooldown(t *testing.T) {
	o, err := ParseDSN("IP=a,b;Port=1;DB=d;User=u;PWD=p;IPS_COOLDOWN=10;USE_UDS=on;UDS_PATH=/tmp/x.sock")
	if err != nil {
		t.Fatal(err)
	}
	if o.IPSCooldown != 10*time.Second {
		t.Fatalf("cooldown %v", o.IPSCooldown)
	}
	if !o.UseUDS || o.UDSPath != "/tmp/x.sock" {
		t.Fatalf("uds %+v", o)
	}
}
