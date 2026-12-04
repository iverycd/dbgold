package protocol

import (
	"bytes"
	"testing"
)

func be32(v int32) []byte { return PackI32(v) }
func be16(v int16) []byte { return PackI16(v) }
func be64(v int64) []byte { return PackI64(v) }

func str32(s string) []byte {
	b := []byte(s)
	return append(PackI32(int32(len(b))), b...)
}

func TestReadBundleTagsTable(t *testing.T) {
	tests := []struct {
		name  string
		ver   int
		raw   []byte
		check func(t *testing.T, b *Bundle)
	}{
		{
			name: "K_empty",
			ver:  301,
			raw:  []byte{'K'},
			check: func(t *testing.T, b *Bundle) {
				if b.HasResultSet() || b.ServerError() != nil {
					t.Fatal(b)
				}
			},
		},
		{
			name: "U_affected",
			ver:  301,
			raw:  append(append([]byte{'U'}, be32(5)...), 'K'),
			check: func(t *testing.T, b *Bundle) {
				if b.RowsAffected() != 5 || b.HasResultSet() {
					t.Fatalf("%+v aff=%d", b, b.RowsAffected())
				}
			},
		},
		{
			name: "D_affected",
			ver:  301,
			raw:  append(append([]byte{'D'}, be32(2)...), 'K'),
			check: func(t *testing.T, b *Bundle) {
				if b.RowsAffected() != 2 {
					t.Fatal(b.RowsAffected())
				}
			},
		},
		{
			name: "E_error",
			ver:  301,
			raw:  append(append([]byte{'E'}, str32("E5021 x")...), 'K'),
			check: func(t *testing.T, b *Bundle) {
				err := b.ServerError()
				if err == nil || !bytes.Contains([]byte(err.Error()), []byte("E5021")) {
					t.Fatal(err)
				}
			},
		},
		{
			name: "W_message",
			ver:  301,
			raw:  append(append([]byte{'W'}, str32("warn")...), 'K'),
			check: func(t *testing.T, b *Bundle) {
				if len(b.Messages) != 1 || string(b.Messages[0].Text) != "warn" {
					t.Fatal(b.Messages)
				}
			},
		},
		{
			name: "I_v301_no_identity",
			ver:  301,
			raw:  append(append([]byte{'I'}, be32(0)...), 'K'),
			check: func(t *testing.T, b *Bundle) {
				if b.RowsAffected() != 1 {
					t.Fatal(b.RowsAffected())
				}
				if _, ok := b.LastInsertID(); ok {
					t.Fatal("no identity on 301")
				}
			},
		},
		{
			name: "I_v302_identity",
			ver:  302,
			raw: func() []byte {
				out := []byte{'I'}
				out = append(out, be32(0)...) // bm
				out = append(out, be32(0)...) // col
				out = append(out, be64(42)...)
				out = append(out, 'K')
				return out
			}(),
			check: func(t *testing.T, b *Bundle) {
				id, ok := b.LastInsertID()
				if !ok || id != 42 {
					t.Fatalf("%d %v", id, ok)
				}
			},
		},
		{
			name: "O_and_P_outputs",
			ver:  301,
			raw: func() []byte {
				out := []byte{'O'}
				out = append(out, be32(30)...) // type char
				out = append(out, be32(2)...)
				out = append(out, 'h', 'i')
				out = append(out, 'P')
				out = append(out, be32(1)...) // index
				out = append(out, be32(6)...) // type i8
				out = append(out, be32(8)...)
				out = append(out, be64(9)...)
				out = append(out, 'K')
				return out
			}(),
			check: func(t *testing.T, b *Bundle) {
				if len(b.Outputs) != 2 || b.Outputs[0].Tag != 'O' || b.Outputs[1].Tag != 'P' {
					t.Fatalf("%+v", b.Outputs)
				}
			},
		},
		{
			name: "dollar_skip",
			ver:  301,
			raw: func() []byte {
				out := []byte{'$'}
				out = append(out, be32(1)...)
				out = append(out, str32("n")...)
				out = append(out, make([]byte, 12)...)
				out = append(out, 'K')
				return out
			}(),
			check: func(t *testing.T, b *Bundle) {
				if b.ServerError() != nil {
					t.Fatal(b.ServerError())
				}
			},
		},
		{
			name: "A_one_row_descriptor",
			ver:  301,
			raw: func() []byte {
				desc := []byte("schema.table%col")
				out := []byte{'A'}
				out = append(out, be32(1)...)
				out = append(out, be32(int32(len(desc)))...)
				out = append(out, desc...)
				out = append(out, be32(6)...) // I8
				out = append(out, be32(0)...)
				out = append(out, be32(0)...)
				out = append(out, 'R')
				out = append(out, be32(8)...)
				out = append(out, be64(7)...)
				out = append(out, 'K')
				return out
			}(),
			check: func(t *testing.T, b *Bundle) {
				if !b.HasResultSet() || len(b.ResultSets) != 1 {
					t.Fatal(b.ResultSets)
				}
				rs := b.ResultSets[0]
				if rs.Fields[0].Name != "col" || len(rs.Rows) != 1 {
					t.Fatalf("%+v", rs)
				}
			},
		},
		{
			name: "A_v303_fields",
			ver:  303,
			raw: func() []byte {
				out := []byte{'A'}
				out = append(out, be32(1)...)
				// schema, table, col, alias as i16-len strings
				for _, s := range []string{"s", "t", "c", "alias"} {
					out = append(out, be16(int16(len(s)))...)
					out = append(out, s...)
				}
				out = append(out, be32(30)...) // char
				out = append(out, be32(16)...)
				out = append(out, be32(0)...)
				out = append(out, 'R')
				out = append(out, be32(1)...)
				out = append(out, 'z')
				out = append(out, 'K')
				return out
			}(),
			check: func(t *testing.T, b *Bundle) {
				if b.ResultSets[0].Fields[0].Name != "alias" {
					t.Fatal(b.ResultSets[0].Fields[0].Name)
				}
			},
		},
		{
			name: "star_row_with_bookmark",
			ver:  301,
			raw: func() []byte {
				desc := []byte("c")
				out := []byte{'A'}
				out = append(out, be32(1)...)
				out = append(out, be32(int32(len(desc)))...)
				out = append(out, desc...)
				out = append(out, be32(30)...)
				out = append(out, be32(0)...)
				out = append(out, be32(0)...)
				out = append(out, '*')
				out = append(out, be32(2)...)
				out = append(out, 'b', 'm')
				out = append(out, be32(1)...)
				out = append(out, 'x')
				out = append(out, 'K')
				return out
			}(),
			check: func(t *testing.T, b *Bundle) {
				rs := b.ResultSets[0]
				if len(rs.Bookmarks) != 1 || string(rs.Bookmarks[0]) != "bm" {
					t.Fatal(rs.Bookmarks)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &MemoryTransport{Reads: tc.raw}
			b, err := ReadBundle(m, tc.ver)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, b)
		})
	}
}

func TestReadBundleUnexpectedTag(t *testing.T) {
	m := &MemoryTransport{Reads: []byte{'Z'}}
	b, err := ReadBundle(m, 301)
	if err == nil || !b.ConnectionInvalid {
		t.Fatalf("err=%v invalid=%v", err, b.ConnectionInvalid)
	}
}

func TestFieldNameFromDescriptor(t *testing.T) {
	if fieldNameFromDescriptor([]byte("a%b")) != "b" {
		t.Fatal("pct")
	}
	if fieldNameFromDescriptor([]byte("a.b")) != "b" {
		t.Fatal("dot")
	}
	if fieldNameFromDescriptor([]byte("plain")) != "plain" {
		t.Fatal("plain")
	}
}

func TestReadBundleStreamTags(t *testing.T) {
	// S: 8-byte lob_id then client uploads body chunks + i32 0 terminator
	raw := []byte{'S'}
	raw = append(raw, make([]byte, 8)...)
	raw = append(raw, 'K')
	m := &MemoryTransport{Reads: raw}
	streams := map[uint64][]byte{0: []byte("payload")}
	if _, err := ReadBundleWithStreams(m, 301, streams); err != nil {
		t.Fatal(err)
	}
	if len(m.Writes) == 0 {
		t.Fatal("expected stream upload writes")
	}

	raw = []byte{'L'}
	raw = append(raw, str32("x")...)
	raw = append(raw, 'K')
	m = &MemoryTransport{Reads: raw}
	if _, err := ReadBundle(m, 301); err != nil {
		t.Fatal(err)
	}
}

func TestVersionNumber(t *testing.T) {
	if VersionNumber("301") != 301 {
		t.Fatal(VersionNumber("301"))
	}
	if VersionNumber("v302a") != 302 {
		t.Fatal(VersionNumber("v302a"))
	}
}
