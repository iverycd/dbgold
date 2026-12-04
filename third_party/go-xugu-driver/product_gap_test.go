package xugu

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/session"
)

func TestExecBatchColumnsTranspose(t *testing.T) {
	c, _ := testConn(wireUpdate(2))
	res, err := c.ExecBatchColumns("insert into t values(?,?)", [][]interface{}{
		{int64(1), int64(2)},
		{"a", "b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := res.RowsAffected()
	if n != 2 {
		t.Fatalf("aff %d", n)
	}
}

func TestSelectDBRejectIllegal(t *testing.T) {
	c, _ := testConn()
	if err := c.SelectDB("bad name"); err == nil {
		t.Fatal("expected reject")
	}
	if err := c.SelectDB(""); err == nil {
		t.Fatal("empty")
	}
}

func TestSelectDBAndAutoCommitAndDateType(t *testing.T) {
	c, _ := testConn(wireOK(), wireOK())
	if err := c.SelectDB("SYSTEM"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetAutoCommit(false); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDateType("date"); err != nil {
		t.Fatal(err)
	}
	if c.DateType() != "date" {
		t.Fatal(c.DateType())
	}
	if err := c.SetDateType("nope"); err == nil {
		t.Fatal("bad datetype")
	}
}

func TestDefaultDateTypeDate(t *testing.T) {
	o, err := session.ParseDSN("IP=h;DB=d;User=u;PWD=p")
	if err != nil {
		t.Fatal(err)
	}
	if o.DateType != "date" {
		t.Fatalf("default datetype=%q want date", o.DateType)
	}
	if o.Loc != time.Local {
		t.Fatalf("default LOC want Local, got %#v", o.Loc)
	}
}

func TestStreamTagUploadsBody(t *testing.T) {
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], 42)
	body := []byte("HELLO-STREAM")

	// Response: S + lob_id + K  (client uploads during S)
	resp := []byte{'S'}
	resp = append(resp, id[:]...)
	resp = append(resp, 'K')
	m := &protocol.MemoryTransport{Reads: resp}
	opt := testOpt()
	sess := session.NewWithTransport(m, opt, "301")
	sess.PutStream(42, body)
	b, err := sess.ExecSQL("insert into t values(?)", []protocol.WireParam{{
		InOut: protocol.ParamInput, DBType: 44, Data: id[:],
	}})
	if err != nil {
		t.Fatal(err)
	}
	_ = b
	// MemoryTransport concatenates all WriteAll into Writes.
	if !bytes.Contains(m.Writes, body) {
		t.Fatalf("body not uploaded: %#v", m.Writes)
	}
}
