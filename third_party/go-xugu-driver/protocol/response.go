package protocol

import (
	"encoding/binary"
	"fmt"
)

const maxFieldCount = 4000

// FieldMeta is one result-set column description.
type FieldMeta struct {
	Descriptor []byte
	TypeID     int32
	Modi       int32
	Flags      int32
	Name       string
}

// ResultSet is one A-tagged query result.
type ResultSet struct {
	Fields         []FieldMeta
	Rows           [][][]byte // nil cell = SQL NULL
	Bookmarks      [][]byte
	DMLPlaceholder bool
}

// Affected is an I/U/D operation result.
type Affected struct {
	Tag      byte
	Count    int32
	Bookmark []byte
	Identity []byte
}

// TaggedText is an E/F/W/M payload.
type TaggedText struct {
	Tag  byte
	Text []byte
}

// OutputValue is an O or P payload.
type OutputValue struct {
	Tag    byte
	Index  int32
	TypeID int32
	Data   []byte
}

// Bundle is the parsed result of one command (until K).
type Bundle struct {
	ResultSets        []ResultSet
	Affected          []Affected
	Messages          []TaggedText
	Errors            []TaggedText
	Outputs           []OutputValue
	ConnectionInvalid bool
}

func (b *Bundle) HasResultSet() bool {
	for _, rs := range b.ResultSets {
		if !rs.DMLPlaceholder {
			return true
		}
	}
	return false
}

func (b *Bundle) RowsAffected() int64 {
	var n int64
	for _, a := range b.Affected {
		switch a.Tag {
		case 'I':
			n++
		case 'U', 'D':
			n += int64(a.Count)
		}
	}
	return n
}

func (b *Bundle) LastInsertID() (int64, bool) {
	for i := len(b.Affected) - 1; i >= 0; i-- {
		a := b.Affected[i]
		if a.Tag != 'I' {
			continue
		}
		if len(a.Identity) == 8 {
			return int64(binary.BigEndian.Uint64(a.Identity)), true
		}
	}
	return 0, false
}

func (b *Bundle) ServerError() error {
	if len(b.Errors) == 0 {
		return nil
	}
	return fmt.Errorf("%s", string(b.Errors[0].Text))
}

// ReadBundle consumes tags until K. protocolVersion is the active session version.
func ReadBundle(t Transport, protocolVersion int) (*Bundle, error) {
	return ReadBundleWithStreams(t, protocolVersion, nil)
}

// ReadBundleWithStreams is ReadBundle plus TYPE_STREAM (S) lob body upload (通信协议 §8).
// streams maps big-endian lob_id → full payload prepared by the client for this command.
func ReadBundleWithStreams(t Transport, protocolVersion int, streams map[uint64][]byte) (*Bundle, error) {
	return ReadBundleResults(t, protocolVersion, streams, nil)
}

// ResultConsumer receives wire results in order. It is called synchronously, so the
// destination controls the read rate and ordinary result rows never accumulate.
type ResultConsumer struct {
	Columns  func([]FieldMeta) error
	Row      func([][]byte) error
	Affected func(int64) error
	Output   func(OutputValue) error
}

const MaxWorksheetRowBytes = 64 << 20

type worksheetTransport struct{ Transport }

func (t worksheetTransport) ReadExact(n int) ([]byte, error) {
	if n > MaxWorksheetRowBytes {
		return nil, fmt.Errorf("xugu: result field exceeds %d bytes", MaxWorksheetRowBytes)
	}
	return t.Transport.ReadExact(n)
}

func ReadBundleResults(t Transport, protocolVersion int, streams map[uint64][]byte, consumer *ResultConsumer) (*Bundle, error) {
	if consumer != nil {
		t = worksheetTransport{t}
	}
	b := &Bundle{}
	var pending byte
	hasPending := false
	for {
		var tag byte
		if hasPending {
			tag = pending
			hasPending = false
		} else {
			tb, err := t.ReadExact(1)
			if err != nil {
				b.ConnectionInvalid = true
				return b, err
			}
			tag = tb[0]
		}
		switch tag {
		case 'K':
			return b, nil
		case 'E', 'F':
			txt, err := readStr32Bundle(t, b)
			if err != nil {
				return b, err
			}
			if consumer == nil || len(b.Errors) == 0 {
				b.Errors = append(b.Errors, TaggedText{Tag: tag, Text: txt})
			}
		case 'W', 'M':
			txt, err := readStr32Bundle(t, b)
			if err != nil {
				return b, err
			}
			if consumer == nil {
				b.Messages = append(b.Messages, TaggedText{Tag: tag, Text: txt})
			}
		case 'I':
			bmLen, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			if bmLen < 0 {
				b.ConnectionInvalid = true
				return b, fmt.Errorf("negative insert bookmark length: %d", bmLen)
			}
			var bm []byte
			if bmLen > 0 {
				bm, err = readExactBundle(t, int(bmLen), b)
				if err != nil {
					return b, err
				}
			}
			var ident []byte
			if protocolVersion >= 302 {
				colNo, err := readI32Bundle(t, b)
				if err != nil {
					return b, err
				}
				if colNo >= 0 {
					ident, err = readExactBundle(t, 8, b)
					if err != nil {
						return b, err
					}
				}
			}
			if consumer != nil {
				if err := consumer.Affected(1); err != nil {
					return b, err
				}
			} else {
				b.Affected = append(b.Affected, Affected{Tag: 'I', Count: 1, Bookmark: bm, Identity: ident})
				b.ResultSets = append(b.ResultSets, emptyDML())
			}
		case 'U', 'D':
			n, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			if consumer != nil {
				if err := consumer.Affected(int64(n)); err != nil {
					return b, err
				}
			} else {
				b.Affected = append(b.Affected, Affected{Tag: tag, Count: n})
				b.ResultSets = append(b.ResultSets, emptyDML())
			}
		case 'A':
			rs, next, has, err := readResultSet(t, b, protocolVersion, consumer)
			if err != nil {
				return b, err
			}
			if consumer == nil {
				b.ResultSets = append(b.ResultSets, rs)
			}
			if has {
				pending = next
				hasPending = true
			}
		case '$':
			count, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			for i := int32(0); i < count; i++ {
				if _, err := readStr32Bundle(t, b); err != nil {
					return b, err
				}
				if _, err := readExactBundle(t, 12, b); err != nil {
					return b, err
				}
			}
		case 'O':
			typ, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			dl, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			var data []byte
			if dl > 0 {
				data, err = readExactBundle(t, int(dl), b)
				if err != nil {
					return b, err
				}
			}
			output := OutputValue{Tag: 'O', TypeID: typ, Data: data}
			if consumer == nil {
				b.Outputs = append(b.Outputs, output)
			} else if err := consumer.Output(output); err != nil {
				return b, err
			}
		case 'P':
			idx, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			typ, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			dl, err := readI32Bundle(t, b)
			if err != nil {
				return b, err
			}
			var data []byte
			if dl > 0 {
				data, err = readExactBundle(t, int(dl), b)
				if err != nil {
					return b, err
				}
			}
			output := OutputValue{Tag: 'P', Index: idx, TypeID: typ, Data: data}
			if consumer == nil {
				b.Outputs = append(b.Outputs, output)
			} else if err := consumer.Output(output); err != nil {
				return b, err
			}
		case 'S':
			idRaw, err := readExactBundle(t, 8, b)
			if err != nil {
				return b, err
			}
			lobID := binary.BigEndian.Uint64(idRaw)
			body, ok := streams[lobID]
			if !ok {
				// Protocol: must still terminate; do not silently pretend success.
				_ = t.WriteAll(PackI32(0))
				return b, fmt.Errorf("stream lob_id %d not found", lobID)
			}
			const chunk = 64 * 1024
			for off := 0; off < len(body); {
				n := chunk
				if off+n > len(body) {
					n = len(body) - off
				}
				if err := t.WriteAll(PackI32(int32(n))); err != nil {
					b.ConnectionInvalid = true
					return b, err
				}
				if err := t.WriteAll(body[off : off+n]); err != nil {
					b.ConnectionInvalid = true
					return b, err
				}
				off += n
			}
			if err := t.WriteAll(PackI32(0)); err != nil {
				b.ConnectionInvalid = true
				return b, err
			}
		case 'L':
			if _, err := readStr32Bundle(t, b); err != nil {
				return b, err
			}
			if err := t.WriteAll(PackI32(0)); err != nil {
				b.ConnectionInvalid = true
				return b, err
			}
		default:
			b.ConnectionInvalid = true
			return b, fmt.Errorf("unexpected tag %q", tag)
		}
	}
}

func emptyDML() ResultSet {
	return ResultSet{DMLPlaceholder: true}
}

func readResultSet(t Transport, b *Bundle, protocolVersion int, consumer *ResultConsumer) (ResultSet, byte, bool, error) {
	fc, err := readI32Bundle(t, b)
	if err != nil {
		return ResultSet{}, 0, false, err
	}
	if fc < 0 || fc > maxFieldCount {
		b.ConnectionInvalid = true
		return ResultSet{}, 0, false, fmt.Errorf("field_count out of range: %d", fc)
	}
	fields := make([]FieldMeta, 0, fc)
	for i := int32(0); i < fc; i++ {
		fm, err := readField(t, b, protocolVersion)
		if err != nil {
			return ResultSet{}, 0, false, err
		}
		fields = append(fields, fm)
	}
	if consumer != nil {
		if err := consumer.Columns(fields); err != nil {
			return ResultSet{}, 0, false, err
		}
	}
	var rows [][][]byte
	var bookmarks [][]byte
	for {
		tb, err := t.ReadExact(1)
		if err != nil {
			b.ConnectionInvalid = true
			return ResultSet{}, 0, false, err
		}
		tag := tb[0]
		if tag != 'R' && tag != '*' {
			return ResultSet{Fields: fields, Rows: rows, Bookmarks: bookmarks}, tag, true, nil
		}
		var bm []byte
		if tag == '*' {
			bmLen, err := readI32Bundle(t, b)
			if err != nil {
				return ResultSet{}, 0, false, err
			}
			if bmLen < 0 {
				b.ConnectionInvalid = true
				return ResultSet{}, 0, false, fmt.Errorf("negative bookmark length: %d", bmLen)
			}
			if bmLen > 0 {
				bm, err = readExactBundle(t, int(bmLen), b)
				if err != nil {
					return ResultSet{}, 0, false, err
				}
			}
		}
		row := make([][]byte, len(fields))
		remaining := MaxWorksheetRowBytes
		for i := range fields {
			dl, err := readI32Bundle(t, b)
			if err != nil {
				return ResultSet{}, 0, false, err
			}
			if dl > 0 {
				if consumer != nil {
					if int(dl) > remaining {
						return ResultSet{}, 0, false, fmt.Errorf("xugu: result row exceeds %d bytes", MaxWorksheetRowBytes)
					}
					remaining -= int(dl)
				}
				row[i], err = readExactBundle(t, int(dl), b)
				if err != nil {
					return ResultSet{}, 0, false, err
				}
			}
		}
		if consumer != nil {
			if err := consumer.Row(row); err != nil {
				return ResultSet{}, 0, false, err
			}
		} else {
			rows = append(rows, row)
			bookmarks = append(bookmarks, bm)
		}
	}
}

func readField(t Transport, b *Bundle, protocolVersion int) (FieldMeta, error) {
	if protocolVersion >= 303 {
		schema, err := readI16Bytes(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		table, err := readI16Bytes(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		col, err := readI16Bytes(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		alias, err := readI16Bytes(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		typ, err := readI32Bundle(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		modi, err := readI32Bundle(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		flags, err := readI32Bundle(t, b)
		if err != nil {
			return FieldMeta{}, err
		}
		name := string(col)
		if len(alias) > 0 {
			name = string(alias)
		}
		_ = schema
		_ = table
		return FieldMeta{Name: name, TypeID: typ, Modi: modi, Flags: flags}, nil
	}
	descLen, err := readI32Bundle(t, b)
	if err != nil {
		return FieldMeta{}, err
	}
	if descLen < 0 {
		b.ConnectionInvalid = true
		return FieldMeta{}, fmt.Errorf("negative descriptor length: %d", descLen)
	}
	var desc []byte
	if descLen > 0 {
		desc, err = readExactBundle(t, int(descLen), b)
		if err != nil {
			return FieldMeta{}, err
		}
	}
	typ, err := readI32Bundle(t, b)
	if err != nil {
		return FieldMeta{}, err
	}
	modi, err := readI32Bundle(t, b)
	if err != nil {
		return FieldMeta{}, err
	}
	flags, err := readI32Bundle(t, b)
	if err != nil {
		return FieldMeta{}, err
	}
	return FieldMeta{
		Descriptor: desc,
		TypeID:     typ,
		Modi:       modi,
		Flags:      flags,
		Name:       fieldNameFromDescriptor(desc),
	}, nil
}

func fieldNameFromDescriptor(desc []byte) string {
	text := string(desc)
	if pct := lastIndexByte(text, '%'); pct >= 0 {
		return text[pct+1:]
	}
	if dot := lastIndexByte(text, '.'); dot >= 0 {
		return text[dot+1:]
	}
	return text
}

func lastIndexByte(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func readI16Bytes(t Transport, b *Bundle) ([]byte, error) {
	hdr, err := readExactBundle(t, 2, b)
	if err != nil {
		return nil, err
	}
	n, err := UnpackI16(hdr)
	if err != nil {
		b.ConnectionInvalid = true
		return nil, err
	}
	if n < 0 {
		b.ConnectionInvalid = true
		return nil, fmt.Errorf("negative i16 length: %d", n)
	}
	if n == 0 {
		return []byte{}, nil
	}
	return readExactBundle(t, int(n), b)
}

func readI32Bundle(t Transport, b *Bundle) (int32, error) {
	raw, err := readExactBundle(t, 4, b)
	if err != nil {
		return 0, err
	}
	return UnpackI32(raw)
}

func readStr32Bundle(t Transport, b *Bundle) ([]byte, error) {
	n, err := readI32Bundle(t, b)
	if err != nil {
		return nil, err
	}
	if n < 0 {
		b.ConnectionInvalid = true
		return nil, fmt.Errorf("negative str32 length: %d", n)
	}
	if n == 0 {
		return []byte{}, nil
	}
	return readExactBundle(t, int(n), b)
}

func readExactBundle(t Transport, n int, b *Bundle) ([]byte, error) {
	raw, err := t.ReadExact(n)
	if err != nil {
		b.ConnectionInvalid = true
		return nil, err
	}
	return raw, nil
}
