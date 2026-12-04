package crypto

// Insert7 inserts two 0x07 bytes after every complete 30-byte segment
// of the login body (XG-SSL-I01). The trailing NUL is appended by the caller.
func Insert7(input []byte) []byte {
	if len(input) == 0 {
		return nil
	}
	pairs := len(input) / 30
	out := make([]byte, 0, len(input)+pairs*2)
	src := 0
	for src+30 <= len(input) {
		out = append(out, input[src:src+30]...)
		out = append(out, 0x07, 0x07)
		src += 30
	}
	if src < len(input) {
		out = append(out, input[src:]...)
	}
	return out
}
