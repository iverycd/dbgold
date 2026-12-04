package xugu

import (
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func TestBadConnPreservesTransportCause(t *testing.T) {
	for _, cause := range []error{io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, &net.OpError{Op: "read", Err: errors.New("connection reset")}} {
		err := badConn(cause)
		if !errors.Is(err, driver.ErrBadConn) || !errors.Is(err, cause) || !strings.Contains(err.Error(), cause.Error()) {
			t.Errorf("badConn(%v) = %v, want BadConn wrapping the original cause", cause, err)
		}
	}
	for _, cause := range []error{nil, errors.New("invalid packet"), driver.ErrBadConn} {
		if err := badConn(cause); err != cause {
			t.Errorf("badConn(%v) = %v, want original error", cause, err)
		}
	}
}
