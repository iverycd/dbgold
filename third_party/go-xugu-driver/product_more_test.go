package xugu

import (
	"database/sql/driver"
	"testing"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/session"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestParamPresetsTruncate(t *testing.T) {
	c, _ := testConn(wireUpdate(1))
	if err := c.SetParamTypes([]int{types.XGCChar}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetParamLengths([]int{2}); err != nil {
		t.Fatal(err)
	}
	_, err := c.Exec("update t set a=?", []driver.Value{"abcd"})
	if err != nil {
		t.Fatal(err)
	}
	c.ClearParamTypes()
	c.ClearParamLengths()
}

func TestExecBatchWireFrame(t *testing.T) {
	// two-row batch → one combined response U
	c, _ := testConn(wireUpdate(2))
	res, err := c.ExecBatch("insert into t values(?,?)", [][]interface{}{
		{int64(1), "a"},
		{int64(2), "b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := res.RowsAffected()
	if n != 2 {
		t.Fatalf("affected %d", n)
	}
}

func TestFetchCursorSQL(t *testing.T) {
	c, _ := testConn(wireSelectInt64("id", 1))
	rs, err := c.FetchCursor("c1", 100)
	if err != nil {
		t.Fatal(err)
	}
	_ = rs.Close()
}

func TestStreamLoadFakeHandshake(t *testing.T) {
	// MemoryTransport: continuous read stream (not Scripted per-WriteAll).
	var reads []byte
	reads = append(reads, 'X')         // initial status
	reads = append(reads, beI64(0)...) // ack
	reads = append(reads, wireUpdate(1)...)
	m := &protocol.MemoryTransport{Reads: reads}
	opt := testOpt()
	sess := session.NewWithTransport(m, opt, "301")
	c := &Conn{sess: sess, opt: opt}
	_, err := c.StreamLoad("t1", "APPEND", [][][]byte{
		{[]byte("1"), []byte("a")},
	}, 1, 1, []string{"id", "name"})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Writes) < 3 {
		t.Fatalf("writes %d", len(m.Writes))
	}
}

func TestCallProcRefCurName(t *testing.T) {
	name := []byte("CUR1")
	out := []byte{'P'}
	out = append(out, beI32(0)...)
	out = append(out, beI32(int32(types.TypeRefCur))...)
	out = append(out, beI32(int32(len(name)))...)
	out = append(out, name...)
	out = append(out, 'K')
	c, _ := testConn(out)
	got, err := c.CallProc("p", []interface{}{nil},
		[]int16{protocol.ParamOutput},
		[]int{types.XGCRefCur})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].(string) != "CUR1" {
		t.Fatalf("%#v", got[0])
	}
}
