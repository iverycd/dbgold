package crypto

import "math/bits"

// Turing is QUALCOMM Turing with Xugu wrapping: 340-byte stream reused 10 times
// (XG-SSL-TU01..TU08). TX and RX must be independent instances.
type Turing struct {
	keyWords [8]uint32
	register [17]uint32
	keyedS0  [256]uint32
	keyedS1  [256]uint32
	keyedS2  [256]uint32
	keyedS3  [256]uint32
	stream   [340]byte
	position int
}

var roundOrder = [17]int{0, 5, 10, 15, 3, 8, 13, 1, 6, 11, 16, 4, 9, 14, 2, 7, 12}

// NewTuring initializes a stream from a 32-byte key and an empty IV.
func NewTuring(key32 []byte) *Turing {
	if len(key32) != 32 {
		panic("turing key must be 32 bytes")
	}
	t := &Turing{}
	t.loadKey(key32)
	t.loadEmptyIV()
	t.generate340()
	t.position = 0
	return t
}

// Crypt XORs buf in place with the continuous key stream.
func (t *Turing) Crypt(buf []byte) {
	for i := range buf {
		buf[i] ^= t.stream[t.position%340]
		t.position++
		if t.position == 3400 {
			t.generate340()
			t.position = 0
		}
	}
}

func (t *Turing) loadKey(key []byte) {
	for i := 0; i < 8; i++ {
		t.keyWords[i] = fixedS(bytesToWordBE(key, i*4))
	}
	mixWords(t.keyWords[:])

	for j := 0; j < 256; j++ {
		var w uint32
		k := j
		for i := 0; i < 8; i++ {
			k = int(sbox[byteAt(t.keyWords[i], 0)^byte(k)])
			w ^= bits.RotateLeft32(qbox[k], i)
		}
		t.keyedS0[j] = (w & 0x00FFFFFF) | (uint32(k) << 24)
	}
	for j := 0; j < 256; j++ {
		var w uint32
		k := j
		for i := 0; i < 8; i++ {
			k = int(sbox[byteAt(t.keyWords[i], 1)^byte(k)])
			w ^= bits.RotateLeft32(qbox[k], i+8)
		}
		t.keyedS1[j] = (w & 0xFF00FFFF) | (uint32(k) << 16)
	}
	for j := 0; j < 256; j++ {
		var w uint32
		k := j
		for i := 0; i < 8; i++ {
			k = int(sbox[byteAt(t.keyWords[i], 2)^byte(k)])
			w ^= bits.RotateLeft32(qbox[k], i+16)
		}
		t.keyedS2[j] = (w & 0xFFFF00FF) | (uint32(k) << 8)
	}
	for j := 0; j < 256; j++ {
		var w uint32
		k := j
		for i := 0; i < 8; i++ {
			k = int(sbox[byteAt(t.keyWords[i], 3)^byte(k)])
			w ^= bits.RotateLeft32(qbox[k], i+24)
		}
		t.keyedS3[j] = (w & 0xFFFFFF00) | uint32(k)
	}
}

func (t *Turing) loadEmptyIV() {
	for i := 0; i < 8; i++ {
		t.register[i] = t.keyWords[i]
	}
	t.register[8] = 0x01020380
	j := 0
	for i := 9; i < 17; i++ {
		x := t.register[j] + t.register[i-1]
		t.register[i] = t.keyedS(x, 0)
		j++
	}
	mixWords(t.register[:])
}

func (t *Turing) generate340() {
	off := 0
	for _, z := range roundOrder {
		t.round(z, t.stream[off:off+20])
		off += 20
	}
}

func (t *Turing) round(z int, out []byte) {
	t.step(z)
	a := t.register[offset(z+1, 16)]
	b := t.register[offset(z+1, 13)]
	c := t.register[offset(z+1, 6)]
	d := t.register[offset(z+1, 1)]
	e := t.register[offset(z+1, 0)]
	a, b, c, d, e = pht(a, b, c, d, e)
	a = t.keyedS(a, 0)
	b = t.keyedS(b, 1)
	c = t.keyedS(c, 2)
	d = t.keyedS(d, 3)
	e = t.keyedS(e, 0)
	a, b, c, d, e = pht(a, b, c, d, e)
	t.step(z + 1)
	t.step(z + 2)
	t.step(z + 3)
	a += t.register[offset(z+4, 14)]
	b += t.register[offset(z+4, 12)]
	c += t.register[offset(z+4, 8)]
	d += t.register[offset(z+4, 1)]
	e += t.register[offset(z+4, 0)]
	putWordBE(out, 0, a)
	putWordBE(out, 4, b)
	putWordBE(out, 8, c)
	putWordBE(out, 12, d)
	putWordBE(out, 16, e)
	t.step(z + 4)
}

func (t *Turing) step(zero int) {
	target := offset(zero, 0)
	old := t.register[target]
	t.register[target] = t.register[offset(zero, 15)] ^
		t.register[offset(zero, 4)] ^
		(old << 8) ^
		multab[(old>>24)&0xFF]
}

func (t *Turing) keyedS(word uint32, rotation int) uint32 {
	return t.keyedS0[byteAt(word, (0+rotation)&3)] ^
		t.keyedS1[byteAt(word, (1+rotation)&3)] ^
		t.keyedS2[byteAt(word, (2+rotation)&3)] ^
		t.keyedS3[byteAt(word, (3+rotation)&3)]
}

func fixedS(w uint32) uint32 {
	b := sbox[byteAt(w, 0)]
	w = ((w ^ qbox[b]) & 0x00FFFFFF) | (uint32(b) << 24)
	b = sbox[byteAt(w, 1)]
	w = ((w ^ bits.RotateLeft32(qbox[b], 8)) & 0xFF00FFFF) | (uint32(b) << 16)
	b = sbox[byteAt(w, 2)]
	w = ((w ^ bits.RotateLeft32(qbox[b], 16)) & 0xFFFF00FF) | (uint32(b) << 8)
	b = sbox[byteAt(w, 3)]
	w = ((w ^ bits.RotateLeft32(qbox[b], 24)) & 0xFFFFFF00) | uint32(b)
	return w
}

func mixWords(words []uint32) {
	var sum uint32
	for i := 0; i < len(words)-1; i++ {
		sum += words[i]
	}
	last := len(words) - 1
	words[last] += sum
	sum = words[last]
	for i := 0; i < last; i++ {
		words[i] += sum
	}
}

func pht(a, b, c, d, e uint32) (uint32, uint32, uint32, uint32, uint32) {
	e = e + a + b + c + d
	a += e
	b += e
	c += e
	d += e
	return a, b, c, d, e
}

func offset(zero, index int) int { return (zero + index) % 17 }

func byteAt(word uint32, index int) byte {
	return byte((word >> (24 - 8*index)) & 0xFF)
}

func bytesToWordBE(b []byte, off int) uint32 {
	return uint32(b[off])<<24 | uint32(b[off+1])<<16 | uint32(b[off+2])<<8 | uint32(b[off+3])
}

func putWordBE(out []byte, off int, word uint32) {
	out[off] = byteAt(word, 0)
	out[off+1] = byteAt(word, 1)
	out[off+2] = byteAt(word, 2)
	out[off+3] = byteAt(word, 3)
}
