package xugu

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
)

var errConnClosed = errors.New("xugu: connection is closed")
var errInTx = errors.New("xugu: connection is already in a transaction")
var errNotInTx = errors.New("xugu: not in a transaction")
var errNoResultSet = errors.New("xugu: statement did not return a result set")
var errHasResultSet = errors.New("xugu: statement returned a result set; use Query")

func badConn(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, driver.ErrBadConn) {
		return err
	}
	var ne net.Error
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.As(err, &ne) {
		return fmt.Errorf("%w: %w", driver.ErrBadConn, err)
	}
	return err
}

func wrapServer(err error) error {
	if err == nil {
		return nil
	}
	var se *ServerError
	if errors.As(err, &se) {
		return se
	}
	// Bundle / login errors carry raw server text — parse code/category (XG-ERR-*).
	msg := err.Error()
	for _, p := range []string{"xugu: authentication failed: ", "xugu: ", "login failed: "} {
		if strings.HasPrefix(msg, p) {
			msg = strings.TrimPrefix(msg, p)
			break
		}
	}
	return ParseServerError(msg)
}
