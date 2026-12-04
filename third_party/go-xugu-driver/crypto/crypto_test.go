package crypto

import (
	"encoding/hex"
	"io"
	"strings"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\t' {
			return -1
		}
		return r
	}, s)
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDeriveSessionKeyVector(t *testing.T) {
	raw := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	want := mustHex(t, "61636162666667656b6868686d6f6d6e7272737177747474797b797a7e7e7f7d")
	got, err := DeriveSessionKey(raw, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got) != hex.EncodeToString(want) {
		t.Fatalf("session key\n got %x\nwant %x", got, want)
	}
}

func TestEscapeLoginLiteral(t *testing.T) {
	if EscapeLoginLiteral(`abc`) != `abc` {
		t.Fatal("plain")
	}
	if EscapeLoginLiteral(`a'b`) != `a''b` {
		t.Fatal("single")
	}
	if EscapeLoginLiteral(`O'Reilly's`) != `O''Reilly''s` {
		t.Fatal("multi")
	}
	if EscapeLoginLiteral(`''`) != `''''` {
		t.Fatal("only quotes")
	}
}

func TestBuildLoginTextEscapesQuotes(t *testing.T) {
	plain := BuildPlainLoginText(LoginOptions{
		Database: "SYS'TEM",
		User:     "a'b",
		Password: "p'w'd",
		Version:  "301",
	})
	if !strings.Contains(plain, `database = 'SYS''TEM'`) {
		t.Fatalf("database escape missing: %s", plain)
	}
	if !strings.Contains(plain, `user='a''b'`) {
		t.Fatalf("user escape missing: %s", plain)
	}
	if !strings.Contains(plain, `password='p''w''d'`) {
		t.Fatalf("password escape missing: %s", plain)
	}
	ssl := BuildSSLLoginText(LoginOptions{
		Database:   "SYSTEM",
		User:       "SYSDBA",
		Password:   "x'y",
		Charset:    "UTF'8",
		AutoCommit: true,
		Version:    "301",
	})
	if !strings.Contains(ssl, `database = 'SYSTEM'`) {
		t.Fatalf("ssl database quoted: %s", ssl)
	}
	if !strings.Contains(ssl, `password='x''y'`) {
		t.Fatalf("ssl password: %s", ssl)
	}
	if !strings.Contains(ssl, `char_set = 'UTF''8'`) {
		t.Fatalf("ssl charset: %s", ssl)
	}
}

func TestSSLLoginRSAVector(t *testing.T) {
	raw := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	key, err := DeriveSessionKey(raw, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	// Encryption-guide fixed vector uses unquoted database form from §5.3 sample.
	// Product BuildSSLLoginText quotes database; keep this string literal for RSA/Turing vectors.
	text := "login database = SYSTEM user='SYSDBA' password='abc' char_set = 'UTF8' iso_level = '' lock_timeout = 300 auto_commit = 'on' return_cursor_id  = 'on' version = '301'"
	if len(text) != 164 {
		t.Fatalf("login text len=%d want 164\n%s", len(text), text)
	}
	marked := Insert7([]byte(text))
	marked = append(marked, 0)
	wantMarked := mustHex(t, "6c6f67696e206461746162617365203d2053595354454d20757365723d270707535953444241272070617373776f72643d276162632720636861725f7365070774203d202755544638272069736f5f6c6576656c203d202727206c6f636b07075f74696d656f7574203d20333030206175746f5f636f6d6d6974203d202707076f6e272072657475726e5f637572736f725f696420203d20276f6e2720760707657273696f6e203d20273330312700")
	if hex.EncodeToString(marked) != hex.EncodeToString(wantMarked) {
		t.Fatalf("insert7+NUL\n got %x\nwant %x", marked, wantMarked)
	}
	e := mustHex(t, "0100010000000000000000000000000000000000000000000000000000000000")
	n := mustHex(t, "edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")
	cipher, err := BuildSSLPayload(key, text, e, n)
	if err != nil {
		t.Fatal(err)
	}
	wantC := []string{
		"f52d1237e77de28490330d2d99a1021a73da577c17ecd3206f07ce57d9fb8d0c",
		"69cf6d62bae6d7739d00791e55cfa05ea833cf1a48d97ab957c519f44dfeee07",
		"a0e00f11c5459e708428def22baa90f0539f08b1ee64eecdf012fadcee049a78",
		"e46f75ce862af495099121e0d2551612deba557a6fdd6a3353b7e429ae7e675b",
		"0abe8f72b2afdab79c9fc351a436c0f50d291b38b697434235658c24481fa717",
		"bfff0230a802bc4b6a12e586d7294ae96a25b42f51ca2505ba67edbd0998ac3b",
		"ab5dc0adcc471aeb0dd8f6947cc74990b06500bdd7b057dbfab15913d228a975",
	}
	if len(cipher) != 32*len(wantC) {
		t.Fatalf("cipher len=%d", len(cipher))
	}
	for i, w := range wantC {
		got := hex.EncodeToString(cipher[i*32 : (i+1)*32])
		if got != w {
			t.Fatalf("C%d\n got %s\nwant %s", i, got, w)
		}
	}
}

func TestRandomSessionKey(t *testing.T) {
	key, err := RandomSessionKey([]byte("pwd"))
	if err != nil || len(key) != 32 {
		t.Fatalf("%v len=%d", err, len(key))
	}
}

func TestNewCryptoTransportClose(t *testing.T) {
	inner := &memTR{reads: []byte{}}
	ct := NewCryptoTransport(inner, make([]byte, 32))
	if err := ct.Close(); err != nil {
		t.Fatal(err)
	}
}

type memTR struct{ reads []byte }

func (m *memTR) ReadExact(n int) ([]byte, error) {
	if n > len(m.reads) {
		return nil, io.EOF
	}
	out := m.reads[:n]
	m.reads = m.reads[n:]
	return out, nil
}
func (m *memTR) WriteAll([]byte) error { return nil }
func (m *memTR) Close() error          { return nil }

func TestTuringVectors(t *testing.T) {
	key := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	want1 := mustHex(t, "38cbd98552349d107312d71ed3854549037e7979cb24924a084546ccf8c85aaf5ccbb1d1cf6b46461a86e2225355929211d73d4cad01baed2fe739826ce3d80b7acb39cd85a1fec8d49d209156292d0c29d5484914d03aa7936f3e090bd802c401dd06b65f8a28728742c64e86c666756fd8c07e31eb3960adc8de0d6d66f07065fa62e171a137acd2f88e872ad7d08ce31ee31e5141c922ec057e64547740c5e7507862e53acdff40f2a6b0cd8118b110f0e69e21eee91747d2563d151c511145de02ba214e8f0b83f655a3a28ce0a40be5007a3d1d948fb18b3ca0b45dd34f8128d73575dbd3aa252b25e16fd378211dd425131677c36892e48480c74b49a8643d329e3df1042031530febbce6de336ebd506e1388747df6a91c1cb092b32f25e2b244f724f84870e4557b025b1ee02336e86e799545ca7f43ca0130c489a79c21aba17aa283978b7986ed4362bc2019138fe4")
	want2 := mustHex(t, "c88c944a2ea91f91638e6babf2888846d5a8d293971cf73e5f3be650fd81ad26cc736555fff759f977ed184298dae0288ffe744f9545ff8547a4b278a701ca70908c133e0fadb588e7f0fea8e80d3d04a8db5fb8555b45901e4e6b8e9708137e9955c3a174e6683342522ce7186bf0d631266be39858062c70711af600de5638710aecfd81dfb69bbf62c6f944ecc064f748d5bc39217894d25583106987979187392f78a88a431a0bf603a033923e829d0669ef2de86fe6f55f38b2bb0f352559c514e25986b9e312dcc7990f1fb8d73f3b83102f291473771342417524f2fa2c185842c5c0221dbe839c2f75bc2a7672d2978909b59287783da0f07ca589b17fb9f7387f359196a51f9f8f9ec443e54873391aad80f6b067bfdfb96747af567ebe355fa4b6d55766c1f5c6378f25cd8f1f2a4c071e6442de86e86f7ee4dcf5f3a797f47d37a4390edfee3cb151aefdfdf47bc9")

	tu := NewTuring(key)
	got1 := append([]byte(nil), tu.stream[:]...)
	if hex.EncodeToString(got1) != hex.EncodeToString(want1) {
		t.Fatalf("first 340\n got %x\nwant %x", got1, want1)
	}

	zeros := make([]byte, 3400)
	tu.Crypt(zeros)
	got2 := append([]byte(nil), tu.stream[:]...)
	if hex.EncodeToString(got2) != hex.EncodeToString(want2) {
		t.Fatalf("second 340 after 3400 bytes\n got %x\nwant %x", got2, want2)
	}
}
