package crypto

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// DeriveSessionKey XORs 32 random bytes with the password (cycling) then
// clears the high bit of the last byte (XG-SSL-K01..K03).
func DeriveSessionKey(random32, passwordUTF8 []byte) ([]byte, error) {
	if len(random32) != 32 {
		return nil, fmt.Errorf("session key random must be 32 bytes")
	}
	key := make([]byte, 32)
	copy(key, random32)
	if len(passwordUTF8) > 0 {
		for i := 0; i < 32; i++ {
			key[i] ^= passwordUTF8[i%len(passwordUTF8)]
		}
	}
	key[31] &= 0x7F
	return key, nil
}

// RandomSessionKey generates a production session key with crypto/rand.
func RandomSessionKey(passwordUTF8 []byte) ([]byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	return DeriveSessionKey(raw, passwordUTF8)
}

// EncryptRSABlocks encrypts plaintext in 32-byte little-endian blocks:
// c = m^e mod n, no PKCS/OAEP padding (XG-SSL-R01..R05).
func EncryptRSABlocks(plaintext, exponentLE, modulusLE []byte) ([]byte, error) {
	if len(exponentLE) != 32 || len(modulusLE) != 32 {
		return nil, fmt.Errorf("RSA exponent and modulus must each be 32 little-endian bytes")
	}
	e := new(big.Int).SetBytes(reverseCopy(exponentLE))
	n := new(big.Int).SetBytes(reverseCopy(modulusLE))
	if n.Sign() == 0 {
		return nil, fmt.Errorf("RSA modulus must be non-zero")
	}
	if len(plaintext) == 0 {
		return nil, nil
	}
	blockCount := (len(plaintext) + 31) / 32
	out := make([]byte, blockCount*32)
	block := make([]byte, 32)
	for i := 0; i < blockCount; i++ {
		for j := range block {
			block[j] = 0
		}
		off := i * 32
		take := 32
		if remain := len(plaintext) - off; remain < take {
			take = remain
		}
		copy(block, plaintext[off:off+take])
		m := new(big.Int).SetBytes(reverseCopy(block))
		c := new(big.Int).Exp(m, e, n)
		cBytes := c.Bytes() // big-endian, minimal
		// write as 32-byte little-endian
		le := make([]byte, 32)
		for j := 0; j < len(cBytes) && j < 32; j++ {
			le[j] = cBytes[len(cBytes)-1-j]
		}
		copy(out[off:off+32], le)
	}
	return out, nil
}

func reverseCopy(in []byte) []byte {
	out := make([]byte, len(in))
	for i := range in {
		out[len(in)-1-i] = in[i]
	}
	return out
}
