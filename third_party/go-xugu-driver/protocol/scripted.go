package protocol

import (
	"fmt"
	"io"
	"time"
)

// ScriptedTransport pairs each WriteAll (command) with the next queued response body.
// Used by unit tests to exercise binding without a live server.
type ScriptedTransport struct {
	Responses [][]byte
	Writes    [][]byte
	buf       []byte
	off       int
	closed    bool
	deadline  time.Time
}

// NewScriptedTransport queues response payloads in order.
func NewScriptedTransport(responses ...[]byte) *ScriptedTransport {
	out := make([][]byte, len(responses))
	copy(out, responses)
	return &ScriptedTransport{Responses: out}
}

// Push appends another response for a subsequent WriteAll.
func (s *ScriptedTransport) Push(resp []byte) {
	s.Responses = append(s.Responses, append([]byte(nil), resp...))
}

func (s *ScriptedTransport) WriteAll(p []byte) error {
	if s.closed {
		return fmt.Errorf("transport closed")
	}
	s.Writes = append(s.Writes, append([]byte(nil), p...))
	if len(s.Responses) == 0 {
		return fmt.Errorf("scripted transport: no response queued (write #%d)", len(s.Writes))
	}
	s.buf = s.Responses[0]
	s.Responses = s.Responses[1:]
	s.off = 0
	return nil
}

func (s *ScriptedTransport) ReadExact(n int) ([]byte, error) {
	if s.closed {
		return nil, fmt.Errorf("transport closed")
	}
	if n < 0 {
		return nil, fmt.Errorf("negative read length")
	}
	if n == 0 {
		return []byte{}, nil
	}
	if s.off+n > len(s.buf) {
		return nil, io.ErrUnexpectedEOF
	}
	out := make([]byte, n)
	copy(out, s.buf[s.off:s.off+n])
	s.off += n
	return out, nil
}

func (s *ScriptedTransport) Close() error {
	s.closed = true
	return nil
}

func (s *ScriptedTransport) ClearDeadline() {
	s.deadline = time.Time{}
}

func (s *ScriptedTransport) SetDeadline(t time.Time) error {
	if s.closed {
		return fmt.Errorf("transport closed")
	}
	s.deadline = t
	return nil
}
