package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
)

func restoreDial(t *testing.T) {
	t.Helper()
	orig := DialFunc
	t.Cleanup(func() { DialFunc = orig })
}

func baseOpt(hosts ...string) *Options {
	return &Options{
		Hosts:        hosts,
		Port:         5138,
		Database:     "SYSTEM",
		User:         "SYSDBA",
		Password:     "x",
		Charset:      "utf8",
		AutoCommit:   true,
		LoginTimeout: time.Second,
		Version:      "301",
		DateType:     "date",
		IPSCooldown:  DefaultIPSCooldown,
	}
}

func TestConnectContextPlainOK(t *testing.T) {
	restoreDial(t)
	st := protocol.NewScriptedTransport([]byte{'N', 0, 0, 0, 0, 'K'})
	DialFunc = func(ctx context.Context, host string, port int, timeout time.Duration, useUDS bool, udsPath string) (protocol.Transport, error) {
		return st, nil
	}
	pool := NewHostPool(time.Second)
	s, err := ConnectContext(context.Background(), baseOpt("a"), pool)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.ProtocolVersion != "301" || s.DateType() != "date" {
		t.Fatalf("%+v", s)
	}
	if s.Invalid() {
		t.Fatal("valid")
	}
}

func TestConnectContextAuthFailNoRotate(t *testing.T) {
	restoreDial(t)
	msg := []byte("bad pwd")
	resp := []byte{'E', 0, 0, 0, byte(len(msg))}
	resp = append(resp, msg...)
	dials := 0
	DialFunc = func(ctx context.Context, host string, port int, timeout time.Duration, useUDS bool, udsPath string) (protocol.Transport, error) {
		dials++
		return protocol.NewScriptedTransport(resp), nil
	}
	pool := NewHostPool(time.Second)
	_, err := ConnectContext(context.Background(), baseOpt("a", "b"), pool)
	if !IsAuthError(err) {
		t.Fatalf("want auth got %v", err)
	}
	if dials != 1 {
		t.Fatalf("auth must not rotate, dials=%d", dials)
	}
	if pool.Cooling("a", 5138) {
		t.Fatal("auth must not cool")
	}
}

func TestConnectContextDialFailCooldownRotate(t *testing.T) {
	restoreDial(t)
	dials := []string{}
	DialFunc = func(ctx context.Context, host string, port int, timeout time.Duration, useUDS bool, udsPath string) (protocol.Transport, error) {
		dials = append(dials, host)
		if host == "a" {
			return nil, errors.New("dial a failed")
		}
		return protocol.NewScriptedTransport([]byte{'K'}), nil
	}
	pool := NewHostPool(30 * time.Second)
	s, err := ConnectContext(context.Background(), baseOpt("a", "b"), pool)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(dials) < 2 || dials[0] != "a" {
		t.Fatalf("dials %#v", dials)
	}
	if !pool.Cooling("a", 5138) {
		t.Fatal("a should cool after dial fail")
	}
	if pool.Cooling("b", 5138) {
		t.Fatal("b ok")
	}
}

func TestConnectContextCanceled(t *testing.T) {
	restoreDial(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ConnectContext(ctx, baseOpt("a"), NewHostPool(time.Second))
	if err == nil {
		t.Fatal("want cancel")
	}
}

func TestConnectWrapper(t *testing.T) {
	restoreDial(t)
	DialFunc = func(ctx context.Context, host string, port int, timeout time.Duration, useUDS bool, udsPath string) (protocol.Transport, error) {
		return protocol.NewScriptedTransport([]byte{'K'}), nil
	}
	s, err := Connect(baseOpt("h"))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestNewWithTransportAndExecSQL(t *testing.T) {
	st := protocol.NewScriptedTransport([]byte{'U', 0, 0, 0, 2, 'K'})
	s := NewWithTransport(st, baseOpt("h"), "301")
	b, err := s.ExecSQL("update t", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.RowsAffected() != 2 {
		t.Fatal(b.RowsAffected())
	}
	if err := s.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	s.ClearDeadline()
}

func TestAuthErrorHelpers(t *testing.T) {
	err := authErrorFromLogin("x")
	if !IsAuthError(err) || err.Error() == "" {
		t.Fatal(err)
	}
	var nilAE *AuthError
	_ = nilAE.Error()
}
