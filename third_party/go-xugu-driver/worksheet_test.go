package xugu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/session"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestWorksheetWireOrderAndDelayedLOB(t *testing.T) {
	tmp := t.TempDir()
	ctx := WithWorksheetTempDir(context.Background(), tmp)
	mixed := wireResultSet301([]fakeCol{{name: "text", typ: types.TypeClob}}, [][][]byte{{[]byte("cfirst")}, {[]byte("C123456789012 4")}, {[]byte("clast")}}, 'U')
	mixed = append(mixed, beI32(3)...)
	mixed = append(mixed, wireSelectInt64("empty")...)
	lob := wireResultSet301([]fakeCol{{name: "v", typ: types.TypeClob}}, nil, 'R')
	lob = append(lob, beI32(8)...)
	lob = append(lob, beI32(4)...)
	lob = append(lob, []byte("body")...)
	lob = append(lob, beI32(0)...)
	c, tr := testConn(mixed, lob)
	var events []string
	err := c.ExecuteWorksheet(ctx, "call demo()", nil, func(names, types []string) error { events = append(events, "set "+names[0]); return nil }, func(v []any) error { events = append(events, "row "+fmt.Sprint(v[0])); return nil }, func(n int64) error { events = append(events, fmt.Sprint("count ", n)); return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"set text", "row first", "row body", "row last", "count 3", "set empty"}
	if !reflect.DeepEqual(events, want) || len(tr.Writes) != 2 {
		t.Fatalf("events %v, writes %d", events, len(tr.Writes))
	}
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 0 {
		t.Fatalf("spool leak %v: %v", left, err)
	}
}

func TestWorksheetSinkFailureDoesNotReplay(t *testing.T) {
	c, tr := testConn(wireSelectInt64("id", 1, 2, 3))
	fail := errors.New("out of disk")
	err := c.ExecuteWorksheet(context.Background(), "write returning id", nil, func([]string, []string) error { return nil }, func([]any) error { return fail }, func(int64) error { return nil })
	if !errors.Is(err, fail) || !WorksheetLost(err) || !c.sess.Invalid() || len(tr.Writes) != 1 {
		t.Fatalf("err=%v invalid=%v writes=%d", err, c.sess.Invalid(), len(tr.Writes))
	}
}

type worksheetPipe struct{ net.Conn }

func (p worksheetPipe) ReadExact(n int) ([]byte, error) {
	b := make([]byte, n)
	_, e := io.ReadFull(p.Conn, b)
	return b, e
}
func (p worksheetPipe) WriteAll(b []byte) error { _, e := p.Conn.Write(b); return e }
func (p worksheetPipe) ClearDeadline()          { _ = p.SetDeadline(time.Time{}) }

func TestWorksheetCancellationInterruptsPendingRead(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		name := "cancel"
		if timeout {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			c := &Conn{sess: session.NewWithTransport(worksheetPipe{client}, testOpt(), "301")}
			ctx, cancel := context.WithCancel(context.Background())
			want := context.Canceled
			if timeout {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
				want = context.DeadlineExceeded
			}
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- c.ExecuteWorksheet(ctx, "SELECT wait()", nil, func([]string, []string) error { return nil }, func([]any) error { return nil }, func(int64) error { return nil })
			}()
			cmd := protocol.EncodeCommand("SELECT wait()", nil)
			if _, err := io.ReadFull(server, make([]byte, len(cmd))); err != nil {
				t.Fatal(err)
			}
			if !timeout {
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) || !WorksheetLost(err) || !c.sess.Invalid() {
					t.Fatalf("err %v, invalid %v", err, c.sess.Invalid())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("query read was not interrupted")
			}
		})
	}
}
