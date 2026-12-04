package protocol

import "encoding/binary"

// EncodeBatchCommand builds a '?' frame with array_count batch parameters (通信协议 §7).
// rows must be non-empty and rectangular; first row carries full descriptors.
func EncodeBatchCommand(sql string, rows [][]WireParam, protocolVersion int) []byte {
	if len(rows) == 0 {
		return EncodeCommand(sql, nil)
	}
	paramCount := len(rows[0])
	arrayCount := len(rows)
	combined := uint32(paramCount) | (uint32(arrayCount) << 16)

	sqlBytes := []byte(sql)
	size := 1 + 4 + len(sqlBytes) + 1 + 4
	// first row full params
	nameBytes := make([][]byte, paramCount)
	for i := 0; i < paramCount; i++ {
		p := rows[0][i]
		nameBytes[i] = []byte(p.Name)
		size += 2 + len(nameBytes[i]) + 2 + 2 + 4 + len(p.Data)
	}

	useTypeByte := protocolVersion > 201
	var chunk []byte
	if arrayCount > 1 {
		for r := 1; r < arrayCount; r++ {
			row := rows[r]
			for i := 0; i < paramCount; i++ {
				p := row[i]
				if useTypeByte {
					chunk = append(chunk, byte(p.DBType))
				}
				var lenBuf [4]byte
				binary.BigEndian.PutUint32(lenBuf[:], uint32(len(p.Data)))
				chunk = append(chunk, lenBuf[:]...)
				chunk = append(chunk, p.Data...)
			}
		}
		size += 4 + len(chunk)
	}

	out := make([]byte, size)
	o := 0
	out[o] = '?'
	o++
	binary.BigEndian.PutUint32(out[o:], uint32(len(sqlBytes)))
	o += 4
	copy(out[o:], sqlBytes)
	o += len(sqlBytes)
	out[o] = 0
	o++
	binary.BigEndian.PutUint32(out[o:], combined)
	o += 4
	for i := 0; i < paramCount; i++ {
		p := rows[0][i]
		nb := nameBytes[i]
		binary.BigEndian.PutUint16(out[o:], uint16(len(nb)))
		o += 2
		copy(out[o:], nb)
		o += len(nb)
		binary.BigEndian.PutUint16(out[o:], uint16(p.InOut))
		o += 2
		binary.BigEndian.PutUint16(out[o:], uint16(p.DBType))
		o += 2
		binary.BigEndian.PutUint32(out[o:], uint32(len(p.Data)))
		o += 4
		copy(out[o:], p.Data)
		o += len(p.Data)
	}
	if arrayCount > 1 {
		binary.BigEndian.PutUint32(out[o:], uint32(len(chunk)))
		o += 4
		copy(out[o:], chunk)
	}
	return out
}
