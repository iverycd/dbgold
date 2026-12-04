package protocol

import (
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"time"
)

// Transport is the protocol I/O contract (XG-SSL-T01/T02).
type Transport interface {
	ReadExact(n int) ([]byte, error)
	WriteAll(p []byte) error
	Close() error
	ClearDeadline()
	SetDeadline(t time.Time) error
}

type tcpTransport struct {
	conn   net.Conn
	closed bool
}

// DialTCP4 opens an IPv4 TCP connection with NODELAY and KEEPALIVE.
func DialTCP4(host string, port int, timeout time.Duration) (Transport, error) {
	return DialTCP4Context(context.Background(), host, port, timeout)
}

// DialTCP4Context dials IPv4 TCP with context cancellation.
func DialTCP4Context(ctx context.Context, host string, port int, timeout time.Duration) (Transport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, err
	}
	return wrapConn(c, timeout)
}

// DialUnixContext dials a Unix domain socket (optional localhost UDS path).
func DialUnixContext(ctx context.Context, path string, timeout time.Duration) (Transport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return wrapConn(c, timeout)
}

// DialHostContext selects TCP or Unix based on host shape / UseUDS.
func DialHostContext(ctx context.Context, host string, port int, timeout time.Duration, useUDS bool, udsPath string) (Transport, error) {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "/") || strings.HasPrefix(h, "@") {
		return DialUnixContext(ctx, h, timeout)
	}
	if useUDS && runtime.GOOS != "windows" && isLoopbackHost(h) {
		path := strings.TrimSpace(udsPath)
		if path == "" {
			path = "/tmp/.xugu.sock"
		}
		if tr, err := DialUnixContext(ctx, path, timeout); err == nil {
			return tr, nil
		}
		// Fall through to TCP if UDS is unavailable.
	}
	return DialTCP4Context(ctx, h, port, timeout)
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func wrapConn(c net.Conn, timeout time.Duration) (Transport, error) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
	}
	if timeout > 0 {
		_ = c.SetDeadline(time.Now().Add(timeout))
	}
	return &tcpTransport{conn: c}, nil
}

func (t *tcpTransport) ReadExact(n int) ([]byte, error) {
	if t.closed {
		return nil, fmt.Errorf("transport closed")
	}
	if n < 0 {
		return nil, fmt.Errorf("negative read length")
	}
	if n == 0 {
		return []byte{}, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(t.conn, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (t *tcpTransport) WriteAll(p []byte) error {
	if t.closed {
		return fmt.Errorf("transport closed")
	}
	if len(p) == 0 {
		return nil
	}
	off := 0
	for off < len(p) {
		n, err := t.conn.Write(p[off:])
		if err != nil {
			return err
		}
		if n <= 0 {
			return fmt.Errorf("connection closed")
		}
		off += n
	}
	return nil
}

func (t *tcpTransport) ClearDeadline() {
	_ = t.SetDeadline(time.Time{})
}

func (t *tcpTransport) SetDeadline(deadline time.Time) error {
	if t.closed || t.conn == nil {
		return fmt.Errorf("transport closed")
	}
	return t.conn.SetDeadline(deadline)
}

func (t *tcpTransport) Close() error {
	if t.closed {
		return nil
	}
	t.closed = true
	return t.conn.Close()
}

// MemoryTransport is a bidirectional buffer used by unit tests.
type MemoryTransport struct {
	Reads  []byte
	Writes []byte
	roff   int
}

func (m *MemoryTransport) ReadExact(n int) ([]byte, error) {
	if m.roff+n > len(m.Reads) {
		return nil, io.ErrUnexpectedEOF
	}
	out := make([]byte, n)
	copy(out, m.Reads[m.roff:m.roff+n])
	m.roff += n
	return out, nil
}

func (m *MemoryTransport) WriteAll(p []byte) error {
	m.Writes = append(m.Writes, p...)
	return nil
}

func (m *MemoryTransport) Close() error { return nil }

func (m *MemoryTransport) ClearDeadline() {}

func (m *MemoryTransport) SetDeadline(time.Time) error { return nil }
