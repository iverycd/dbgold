package xugu

import (
	"bytes"
	"database/sql/driver"
	"testing"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestParseServerError(t *testing.T) {
	e := ParseServerError("E5021 syntax error near SELECT")
	if e.Code != "E5021" || e.Category != ErrCategorySyntax {
		t.Fatalf("%+v", e)
	}
	if !contains(e.Error(), "E5021") {
		t.Fatal(e.Error())
	}
	e2 := ParseServerError("unique constraint violated")
	if e2.Category != ErrCategoryIntegrity {
		t.Fatalf("%+v", e2)
	}
}

func TestXuguDriverAlias(t *testing.T) {
	var _ driver.Driver = &XuguDriver{}
	var _ driver.DriverContext = &XuguDriver{}
	d := &XuguDriver{}
	if _, err := d.OpenConnector("IP=127.0.0.1;DB=SYSTEM;User=u;PWD=p"); err != nil {
		t.Fatal(err)
	}
}

func TestCompatibleVersionConst(t *testing.T) {
	if Version == "" || CompatibleVersion == "" {
		t.Fatal("version consts")
	}
}

func TestCallProcOUTWriteback(t *testing.T) {
	// P index=1 type=I4 value=99
	out := []byte{'P'}
	out = append(out, beI32(1)...)
	out = append(out, beI32(int32(types.TypeI4))...)
	out = append(out, beI32(4)...)
	out = append(out, beI32(99)...)
	out = append(out, 'K')

	c, _ := testConn(out)
	ext, ok := AsExt(c)
	if !ok {
		t.Fatal("AsExt")
	}
	got, err := ext.CallProc("my_proc", []interface{}{int64(1), int64(0)},
		[]int16{protocol.ParamInput, protocol.ParamOutput},
		[]int{types.XGCInteger, types.XGCInteger})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].(int64) != 99 {
		t.Fatalf("%#v", got)
	}
}

func TestCallFuncAppendsO(t *testing.T) {
	raw := []byte{'O'}
	raw = append(raw, beI32(int32(types.TypeI8))...)
	raw = append(raw, beI32(8)...)
	raw = append(raw, beI64(7)...)
	raw = append(raw, 'K')
	c, _ := testConn(raw)
	got, err := c.CallFunc("f", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].(int64) != 7 {
		t.Fatalf("%#v", got)
	}
}

func TestLobGetAndRowsResolve(t *testing.T) {
	desc := make([]byte, 13)
	desc[0] = 'B'
	for i := 1; i < 13; i++ {
		desc[i] = '1'
	}
	desc = append(desc, '|')
	desc = append(desc, []byte("3")...)

	selectResp := wireResultSet301(
		[]fakeCol{{name: "b", typ: types.TypeBlob}},
		[][][]byte{[][]byte{desc}},
		'K',
	)
	lobBody := wireLobGetBody([]byte("xyz"))

	c, _ := testConn(selectResp, lobBody)
	rs, err := c.Query("select b from t", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	dest := make([]driver.Value, 1)
	if err := rs.Next(dest); err != nil {
		t.Fatal(err)
	}
	got, ok := dest[0].([]byte)
	if !ok || !bytes.Equal(got, []byte("xyz")) {
		t.Fatalf("%T %#v", dest[0], dest[0])
	}
}

func TestLobGetAPI(t *testing.T) {
	desc := make([]byte, 13)
	desc[0] = 'C'
	for i := 1; i < 13; i++ {
		desc[i] = '2'
	}
	desc = append(desc, '|')
	desc = append(desc, []byte("2")...)
	c, _ := testConn(wireLobGetBody([]byte("hi")))
	data, err := c.LobGet(desc)
	if err != nil || string(data) != "hi" {
		t.Fatalf("%q %v", data, err)
	}
}

func wireLobGetBody(payload []byte) []byte {
	// A + 1 field + R + outer/chunk + outer0  (no K)
	desc := []byte("t%lob")
	out := []byte{'A'}
	out = append(out, beI32(1)...)
	out = append(out, beI32(int32(len(desc)))...)
	out = append(out, desc...)
	out = append(out, beI32(int32(types.TypeBlob))...)
	out = append(out, beI32(0)...)
	out = append(out, beI32(0)...)
	out = append(out, 'R')
	out = append(out, beI32(1)...) // outer opaque
	out = append(out, beI32(int32(len(payload)))...)
	out = append(out, payload...)
	out = append(out, beI32(0)...) // end
	return out
}

func TestWrapServerParsesCode(t *testing.T) {
	err := wrapServer(protocolBundleError("E5021 boom"))
	se, ok := err.(*ServerError)
	if !ok || se.Code != "E5021" {
		t.Fatalf("%T %v", err, err)
	}
}

type protoErr string

func (e protoErr) Error() string { return string(e) }

func protocolBundleError(msg string) error { return protoErr(msg) }
