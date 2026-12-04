package protocol

import (
	"encoding/binary"
	"fmt"
)

// StreamLoadHandshakeAck performs post-LOAD handshake (通信协议 §15).
// Call after sending the LOAD … FROM STREAM command frame: read 1-byte status,
// send i64 0, read i64 ack.
func StreamLoadHandshakeAck(tr Transport) error {
	tag, err := tr.ReadExact(1)
	if err != nil {
		return err
	}
	switch tag[0] {
	case 'E', 'F':
		msg, err := readStr32(tr)
		if err != nil {
			return err
		}
		return fmt.Errorf("stream load failed: %s", string(msg))
	default:
		// Non E/F: one opaque status byte already consumed (通信协议 §15).
	}
	if err := tr.WriteAll(PackI64(0)); err != nil {
		return err
	}
	ack, err := tr.ReadExact(8)
	if err != nil {
		return err
	}
	_ = ack
	return nil
}

// SendStreamLoadChunk writes row_count + payload_len + payload.
func SendStreamLoadChunk(tr Transport, rowCount int, payload []byte) error {
	if err := tr.WriteAll(PackI32(int32(rowCount))); err != nil {
		return err
	}
	if err := tr.WriteAll(PackI32(int32(len(payload)))); err != nil {
		return err
	}
	return tr.WriteAll(payload)
}

// FinishStreamLoad writes the zero row_count terminator.
func FinishStreamLoad(tr Transport) error {
	return tr.WriteAll(PackI32(0))
}

// EncodeStreamLoadPayload builds one chunk payload for colCount columns (通信协议 §15).
// Each row is [][]byte; nil cell = SQL NULL.
func EncodeStreamLoadPayload(colCount int, rows [][][]byte) ([]byte, error) {
	signBytes := (colCount + 3) / 4
	var out []byte
	for _, row := range rows {
		if len(row) != colCount {
			return nil, fmt.Errorf("stream load: row width %d != %d", len(row), colCount)
		}
		var body []byte
		signs := make([]byte, signBytes)
		for c := 0; c < colCount; c++ {
			byteIdx := c / 4
			shift := uint((c % 4) * 2)
			if row[c] == nil {
				signs[byteIdx] |= 0x01 << shift
				continue
			}
			signs[byteIdx] |= 0x02 << shift
			var lb [4]byte
			binary.BigEndian.PutUint32(lb[:], uint32(len(row[c])))
			body = append(body, lb[:]...)
			body = append(body, row[c]...)
		}
		rowContent := append(signs, body...)
		var rl [4]byte
		binary.BigEndian.PutUint32(rl[:], uint32(len(rowContent)))
		out = append(out, rl[:]...)
		out = append(out, rowContent...)
	}
	return out, nil
}
