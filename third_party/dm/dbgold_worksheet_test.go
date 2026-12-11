package dm

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func worksheetPipe(t *testing.T) (*DmConnection, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	dc := &DmConnection{dmConnector: &DmConnector{}, closech: make(chan struct{})}
	dc.Access = &dm_build_2{dm_build_3: client, dm_build_5: Dm_build_1305(Dm_build_297), dm_build_6: dc}
	return dc, server
}

func TestWorksheetInterruptsStreamingFetch(t *testing.T) {
	for _, operation := range []string{"page", "next result set"} {
		t.Run(operation, func(t *testing.T) {
			dc, server := worksheetPipe(t)
			dc.startWatcher()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop, err := dc.WatchWorksheet(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			// QueryContext's regular watcher finishes before the caller drains rows.
			if err := dc.watchCancel(ctx); err != nil {
				t.Fatal(err)
			}
			dc.finish()
			rows := &innerRows{dmStmt: &DmStatement{dmConn: dc}, totalRowCount: 2}
			done := make(chan error, 1)
			go func() {
				if operation == "page" {
					done <- rows.Next(nil)
				} else if rows.HasNextResultSet() {
					done <- rows.NextResultSet()
				} else {
					done <- io.EOF
				}
			}()
			// The peer received the fetch request but never sends a response.
			server.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := io.ReadFull(server, make([]byte, Dm_build_326)); err != nil {
				t.Fatal(err)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("fetch returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("pending fetch remained blocked")
			}
			stop()
			if !dc.closed.IsSet() {
				t.Fatal("cancelled connection is still open")
			}
		})
	}
}

func TestWorksheetDisarmedBeforeNextExecution(t *testing.T) {
	dc, server := worksheetPipe(t)
	ctx, cancel := context.WithCancel(context.Background())
	stop, err := dc.WatchWorksheet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	nextStop, err := dc.WatchWorksheet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer nextStop()
	cancel()
	go server.Write([]byte{42})
	dc.Access.dm_build_3.SetReadDeadline(time.Now().Add(time.Second))
	var reply [1]byte
	if _, err := io.ReadFull(dc.Access.dm_build_3, reply[:]); err != nil || reply[0] != 42 {
		t.Fatalf("next execution read %v, %v", reply, err)
	}
}

type delayedWorksheetClose struct {
	net.Conn
	closing chan struct{}
	release chan struct{}
}

func (c *delayedWorksheetClose) Close() error {
	close(c.closing)
	<-c.release
	return c.Conn.Close()
}

func TestWorksheetStopWaitsForDeadlineCallback(t *testing.T) {
	dc, _ := worksheetPipe(t)
	socket := &delayedWorksheetClose{dc.Access.dm_build_3, make(chan struct{}), make(chan struct{})}
	dc.Access.dm_build_3 = socket
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(socket.release) }) }
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	stop, err := dc.WatchWorksheet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-socket.closing:
	case <-time.After(time.Second):
		t.Fatal("deadline did not start closing the socket")
	}
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("stop completed before closing the socket")
	case <-time.After(10 * time.Millisecond):
	}
	release()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stop remained blocked after the callback ended")
	}
	if !errors.Is(dc.canceled.Value(), context.DeadlineExceeded) {
		t.Fatalf("session closed with %v", dc.canceled.Value())
	}
}

func TestWorksheetPeerDisconnectReportsIncompleteFetch(t *testing.T) {
	for _, worksheet := range []bool{false, true} {
		dc, server := worksheetPipe(t)
		if worksheet {
			stop, err := dc.WatchWorksheet(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
		}
		go func() {
			io.ReadFull(server, make([]byte, Dm_build_326))
			server.Close()
		}()
		rows := &innerRows{dmStmt: &DmStatement{dmConn: dc}, totalRowCount: 2}
		err := rows.Next(nil)
		if err == nil || worksheet == errors.Is(err, io.EOF) {
			t.Fatalf("worksheet=%v fetch returned %v", worksheet, err)
		}
	}
}
