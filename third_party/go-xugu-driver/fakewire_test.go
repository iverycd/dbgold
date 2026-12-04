package xugu

import (
	"encoding/binary"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

func beI32(v int32) []byte { return protocol.PackI32(v) }
func beI64(v int64) []byte { return protocol.PackI64(v) }

func wireStr32(s string) []byte {
	b := []byte(s)
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out, uint32(len(b)))
	copy(out[4:], b)
	return out
}

// wireOK is a bare success terminator.
func wireOK() []byte { return []byte{'K'} }

func wireUpdate(n int32) []byte {
	out := []byte{'U'}
	out = append(out, beI32(n)...)
	out = append(out, 'K')
	return out
}

func wireError(msg string) []byte {
	out := []byte{'E'}
	out = append(out, wireStr32(msg)...)
	out = append(out, 'K')
	return out
}

// wireInsert301 builds I + bookmark0 + K (protocol < 302: no identity).
func wireInsert301() []byte {
	out := []byte{'I'}
	out = append(out, beI32(0)...) // bookmark len
	out = append(out, 'K')
	return out
}

// wireInsertID builds I + bookmark0 + col0 + identity (requires protocol >= 302).
func wireInsertID(id int64) []byte {
	out := []byte{'I'}
	out = append(out, beI32(0)...) // bookmark len
	out = append(out, beI32(0)...) // col no
	out = append(out, beI64(id)...)
	out = append(out, 'K')
	return out
}

type fakeCol struct {
	name  string
	typ   int16
	modi  int32
	flags int32
}

// wireResultSet301 builds A + fields (v<303 descriptor form) + R rows + trailing tag (usually absorbed by next).
func wireResultSet301(cols []fakeCol, rows [][][]byte, nextTag byte) []byte {
	out := []byte{'A'}
	out = append(out, beI32(int32(len(cols)))...)
	for _, c := range cols {
		desc := []byte("t%" + c.name)
		out = append(out, beI32(int32(len(desc)))...)
		out = append(out, desc...)
		out = append(out, beI32(int32(c.typ))...)
		out = append(out, beI32(c.modi)...)
		out = append(out, beI32(c.flags)...)
	}
	for _, row := range rows {
		out = append(out, 'R')
		for _, cell := range row {
			if cell == nil {
				out = append(out, beI32(0)...)
				continue
			}
			out = append(out, beI32(int32(len(cell)))...)
			out = append(out, cell...)
		}
	}
	out = append(out, nextTag)
	return out
}

func wireSelectInt64(name string, vals ...int64) []byte {
	cols := []fakeCol{{name: name, typ: types.TypeI8}}
	rows := make([][][]byte, len(vals))
	for i, v := range vals {
		rows[i] = [][]byte{beI64(v)}
	}
	body := wireResultSet301(cols, rows, 'K')
	return body
}

func wireSelectTwoSets() []byte {
	// First set ends with pending tag 'A'; second set body has no leading 'A'.
	first := wireResultSet301(
		[]fakeCol{{name: "a", typ: types.TypeI8}},
		[][][]byte{{beI64(1)}},
		'A',
	)
	var second []byte
	second = append(second, beI32(1)...)
	desc := []byte("t%b")
	second = append(second, beI32(int32(len(desc)))...)
	second = append(second, desc...)
	second = append(second, beI32(int32(types.TypeChar))...)
	second = append(second, beI32(32)...)
	second = append(second, beI32(0)...)
	second = append(second, 'R')
	second = append(second, beI32(1)...)
	second = append(second, 'x')
	second = append(second, 'K')
	return append(first, second...)
}

func wireSelectChar(name string, s string) []byte {
	return wireResultSet301(
		[]fakeCol{{name: name, typ: types.TypeChar, modi: int32(len(s) + 8)}},
		[][][]byte{{[]byte(s)}},
		'K',
	)
}

func wireSelectNum(name string, modi int32, text string) []byte {
	return wireResultSet301(
		[]fakeCol{{name: name, typ: types.TypeNum, modi: modi}},
		[][][]byte{{[]byte(text)}},
		'K',
	)
}
