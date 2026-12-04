package protocol

import (
	"context"
	"testing"
	"time"
)

func TestIsLoopbackHost(t *testing.T) {
	for _, h := range []string{"localhost", "127.0.0.1", "::1", "LOCALHOST"} {
		if !isLoopbackHost(h) {
			t.Fatalf("%s", h)
		}
	}
	if isLoopbackHost("db.example") {
		t.Fatal("remote")
	}
}

func TestDialTCP4ContextRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	// Port 1 is typically refused on localhost.
	_, err := DialTCP4Context(ctx, "127.0.0.1", 1, 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected dial error")
	}
	_, err = DialTCP4("127.0.0.1", 1, 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected dial error")
	}
}

func TestDialHostContextTCPFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := DialHostContext(ctx, "127.0.0.1", 1, 200*time.Millisecond, false, "")
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDialHostContextUnixPath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := DialHostContext(ctx, "/tmp/xugu-definitely-missing.sock", 0, 200*time.Millisecond, false, "")
	if err == nil {
		t.Fatal("expected unix dial error")
	}
}

func TestDialUnixContextMissing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := DialUnixContext(ctx, "/tmp/xugu-missing-uds.sock", 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestMemoryTransportBasics(t *testing.T) {
	m := &MemoryTransport{Reads: []byte{1, 2, 3}}
	got, err := m.ReadExact(2)
	if err != nil || got[0] != 1 || got[1] != 2 {
		t.Fatal(got, err)
	}
	if err := m.WriteAll([]byte{9}); err != nil || len(m.Writes) != 1 {
		t.Fatal(err)
	}
	m.ClearDeadline()
	if err := m.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}
