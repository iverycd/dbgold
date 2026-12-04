package protocol

import (
	"testing"
	"time"
)

func TestScriptedTransportRoundTrip(t *testing.T) {
	st := NewScriptedTransport([]byte{'K'})
	st.Push([]byte{'U', 0, 0, 0, 1, 'K'})
	if err := st.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	st.ClearDeadline()

	if err := st.WriteAll([]byte("cmd1")); err != nil {
		t.Fatal(err)
	}
	got, err := st.ReadExact(1)
	if err != nil || got[0] != 'K' {
		t.Fatalf("%v %v", got, err)
	}

	if err := st.WriteAll([]byte("cmd2")); err != nil {
		t.Fatal(err)
	}
	b, err := ReadBundle(st, 301)
	if err != nil || b.RowsAffected() != 1 {
		t.Fatalf("%v %v", b, err)
	}

	empty, err := st.ReadExact(0)
	if err != nil || len(empty) != 0 {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteAll([]byte("x")); err == nil {
		t.Fatal("closed write")
	}
}

func TestScriptedTransportNoResponse(t *testing.T) {
	st := NewScriptedTransport()
	if err := st.WriteAll([]byte("x")); err == nil {
		t.Fatal("expected error")
	}
}
