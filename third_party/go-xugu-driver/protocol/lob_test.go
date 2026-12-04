package protocol

import (
	"bytes"
	"testing"
)

func TestParseLobDescriptorAndSQL(t *testing.T) {
	raw := make([]byte, 13)
	raw[0] = 'C'
	for i := 1; i < 13; i++ {
		raw[i] = 'a'
	}
	raw = append(raw, '|')
	raw = append(raw, []byte("10")...)
	d, err := ParseLobDescriptor(raw)
	if err != nil || d.Limit != 10 || d.Flag != 'C' {
		t.Fatalf("%+v %v", d, err)
	}
	sql := LobGetSQL(d)
	if !bytes.Contains([]byte(sql), []byte("get lob '")) || !bytes.Contains([]byte(sql), []byte("limit 10")) {
		t.Fatal(sql)
	}
}

func TestReadLobGetBody(t *testing.T) {
	desc := []byte("t%x")
	var raw []byte
	raw = append(raw, 'A')
	raw = append(raw, PackI32(1)...)
	raw = append(raw, PackI32(int32(len(desc)))...)
	raw = append(raw, desc...)
	raw = append(raw, PackI32(34)...)
	raw = append(raw, PackI32(0)...)
	raw = append(raw, PackI32(0)...)
	raw = append(raw, 'R')
	raw = append(raw, PackI32(1)...)
	raw = append(raw, PackI32(4)...)
	raw = append(raw, []byte("data")...)
	raw = append(raw, PackI32(0)...)
	m := &MemoryTransport{Reads: raw}
	got, err := ReadLobGetBody(m, 301)
	if err != nil || string(got) != "data" {
		t.Fatalf("%q %v", got, err)
	}
}
