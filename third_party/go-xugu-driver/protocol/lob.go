package protocol

import (
	"fmt"
	"strconv"
	"strings"
)

// LobDescriptor is a C/B descriptor payload from a result cell (通信协议 §13).
type LobDescriptor struct {
	Flag  byte   // 'C' or 'B'
	ID    string // descriptor[0..12]
	Limit int64  // ascii decimal at [14..]
	Raw   []byte // full cell bytes
}

// ParseLobDescriptor parses a descriptor-mode LOB cell.
func ParseLobDescriptor(data []byte) (*LobDescriptor, error) {
	if len(data) < 15 {
		return nil, fmt.Errorf("lob descriptor too short: %d", len(data))
	}
	flag := data[0]
	if flag != 'C' && flag != 'B' {
		return nil, fmt.Errorf("not a lob descriptor flag %q", flag)
	}
	id := string(data[0:13])
	limStr := strings.TrimSpace(string(data[14:]))
	lim, err := strconv.ParseInt(limStr, 10, 64)
	if err != nil || lim < 0 {
		return nil, fmt.Errorf("invalid lob limit %q: %w", limStr, err)
	}
	raw := append([]byte(nil), data...)
	return &LobDescriptor{Flag: flag, ID: id, Limit: lim, Raw: raw}, nil
}

// IsInlineLobFlag reports c/b inline marker.
func IsInlineLobFlag(b byte) bool { return b == 'c' || b == 'b' }

// IsDescriptorLobFlag reports C/B descriptor marker.
func IsDescriptorLobFlag(b byte) bool { return b == 'C' || b == 'B' }

// LobGetSQL builds the get lob command text (通信协议 §13.3).
func LobGetSQL(d *LobDescriptor) string {
	id := strings.ReplaceAll(d.ID, "'", "''")
	return fmt.Sprintf("get lob '%s' offset 0 limit %d", id, d.Limit)
}

// ReadLobGetBody consumes the get-lob response (A + fields + R + chunks; no trailing K).
func ReadLobGetBody(t Transport, protocolVersion int) ([]byte, error) {
	return ReadLobGetBodyLimited(t, protocolVersion, 0)
}

// ReadLobGetBodyLimited enforces a per-value budget as chunks arrive.
func ReadLobGetBodyLimited(t Transport, protocolVersion, maxBytes int) ([]byte, error) {
	if maxBytes > 0 {
		t = worksheetTransport{t}
	}
	tag, err := t.ReadExact(1)
	if err != nil {
		return nil, err
	}
	if tag[0] != 'A' {
		return nil, fmt.Errorf("get lob: expected A, got %q", tag[0])
	}
	b := &Bundle{}
	rs, next, has, err := readResultSetMetaOnly(t, b, protocolVersion)
	if err != nil {
		return nil, err
	}
	_ = rs
	if !has || next != 'R' {
		return nil, fmt.Errorf("get lob: expected R after metadata, got has=%v tag=%q", has, next)
	}
	var out []byte
	for {
		outer, err := readI32Bundle(t, b)
		if err != nil {
			return nil, err
		}
		if outer == 0 {
			break
		}
		chunkLen, err := readI32Bundle(t, b)
		if err != nil {
			return nil, err
		}
		if chunkLen < 0 {
			return nil, fmt.Errorf("get lob: negative chunk_len %d", chunkLen)
		}
		if chunkLen == 0 {
			continue
		}
		if maxBytes > 0 && int(chunkLen) > maxBytes-len(out) {
			return nil, fmt.Errorf("xugu: LOB exceeds %d bytes", maxBytes)
		}
		chunk, err := readExactBundle(t, int(chunkLen), b)
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

// readResultSetMetaOnly reads A-body field descriptors then returns the next tag (no rows).
func readResultSetMetaOnly(t Transport, b *Bundle, protocolVersion int) (ResultSet, byte, bool, error) {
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
	tb, err := t.ReadExact(1)
	if err != nil {
		b.ConnectionInvalid = true
		return ResultSet{}, 0, false, err
	}
	return ResultSet{Fields: fields}, tb[0], true, nil
}
