package xugu

import (
	"strings"
	"testing"

	native "gitee.com/XuguDB/go-xugu-driver"
)

func TestBuildDSN(t *testing.T) {
	const password = "p=ass @ #密码"
	dsn, err := BuildDSN("::1", 5138, "Mixed DB", "AppUser", password)
	if err != nil {
		t.Fatal(err)
	}
	options, err := native.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if options.Hosts[0] != "::1" || options.Port != 5138 || options.Database != "Mixed DB" || options.User != "AppUser" || options.Password != password {
		t.Fatal("driver parsed different connection settings")
	}
	for _, invalid := range []string{"test;IP=other", " padded", "padded "} {
		dsn, err := BuildDSN("host", 5138, "DB", "USER", invalid)
		if dsn != "" || err == nil || strings.Contains(err.Error(), invalid) {
			t.Fatalf("unsupported password must fail without returning credentials")
		}
	}
}
