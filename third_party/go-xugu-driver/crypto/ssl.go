package crypto

import (
	"fmt"
	"strconv"
	"strings"
)

// SSLMagic is the 5-byte plaintext handshake prefix "~ssl~" (not TLS).
var SSLMagic = []byte{0x7E, 0x73, 0x73, 0x6C, 0x7E}

// Transport is the readExact/writeAll contract used by the protocol layer.
type Transport interface {
	ReadExact(n int) ([]byte, error)
	WriteAll(p []byte) error
	Close() error
}

// CryptoTransport wraps a raw TCP transport with independent TX/RX Turing streams.
type CryptoTransport struct {
	inner Transport
	tx    *Turing
	rx    *Turing
}

func NewCryptoTransport(inner Transport, sessionKey []byte) *CryptoTransport {
	return &CryptoTransport{
		inner: inner,
		tx:    NewTuring(sessionKey),
		rx:    NewTuring(sessionKey),
	}
}

func (t *CryptoTransport) ReadExact(n int) ([]byte, error) {
	buf, err := t.inner.ReadExact(n)
	if err != nil {
		return nil, err
	}
	t.rx.Crypt(buf)
	return buf, nil
}

func (t *CryptoTransport) WriteAll(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	buf := make([]byte, len(p))
	copy(buf, p)
	t.tx.Crypt(buf)
	return t.inner.WriteAll(buf)
}

func (t *CryptoTransport) Close() error {
	return t.inner.Close()
}

// LoginOptions is the ordered login-text field set from the encryption guide §5.3.
type LoginOptions struct {
	Database         string
	User             string
	Password         string
	Charset          string
	IsoLevel         string
	CurrentSchema    string
	CompatibleMode   string
	KeywordFilter    string
	LockTimeout      int
	AutoCommit       bool
	ReturnCursorID   bool
	LobRetDescriptor bool
	Version          string
}

// EscapeLoginLiteral escapes a single-quoted login attribute value (XG-AC-CONN-11):
// every ' inside the literal becomes ''.
func EscapeLoginLiteral(s string) string {
	if !strings.ContainsRune(s, '\'') {
		return s
	}
	return strings.ReplaceAll(s, "'", "''")
}

func writeQuotedLogin(b *strings.Builder, value string) {
	b.WriteByte('\'')
	b.WriteString(EscapeLoginLiteral(value))
	b.WriteByte('\'')
}

// BuildPlainLoginText builds the plaintext login body (optional charset/iso).
func BuildPlainLoginText(o LoginOptions) string {
	if o.Version == "" {
		o.Version = "301"
	}
	var b strings.Builder
	// database also quoted+escaped (XG-AC-CONN-11); protocol sample omits quotes
	// for simple names, but quoted form is accepted and required when value has '.
	b.WriteString("login database = ")
	writeQuotedLogin(&b, o.Database)
	b.WriteString(" user=")
	writeQuotedLogin(&b, o.User)
	b.WriteString(" password=")
	writeQuotedLogin(&b, o.Password)
	if o.Charset != "" {
		b.WriteString(" char_set = ")
		writeQuotedLogin(&b, o.Charset)
	}
	if o.IsoLevel != "" {
		b.WriteString(" iso_level = ")
		writeQuotedLogin(&b, o.IsoLevel)
	}
	appendOptionalLoginFields(&b, o)
	if o.AutoCommit {
		b.WriteString(" auto_commit = 'on'")
	} else {
		b.WriteString(" auto_commit = 'off'")
	}
	if o.ReturnCursorID {
		b.WriteString(" return_cursor_id = 'on'")
	}
	if o.LobRetDescriptor {
		b.WriteString(" lob_ret=descriptor")
	}
	b.WriteString(" version = ")
	writeQuotedLogin(&b, o.Version)
	return b.String()
}

// BuildSSLLoginText always emits char_set / iso_level (empty if unset) and
// uses two spaces before '=' in return_cursor_id (encryption guide §5.3).
func BuildSSLLoginText(o LoginOptions) string {
	if o.Version == "" {
		o.Version = "301"
	}
	var b strings.Builder
	b.WriteString("login database = ")
	writeQuotedLogin(&b, o.Database)
	b.WriteString(" user=")
	writeQuotedLogin(&b, o.User)
	b.WriteString(" password=")
	writeQuotedLogin(&b, o.Password)
	b.WriteString(" char_set = ")
	writeQuotedLogin(&b, o.Charset)
	b.WriteString(" iso_level = ")
	writeQuotedLogin(&b, o.IsoLevel)
	appendOptionalLoginFields(&b, o)
	if o.AutoCommit {
		b.WriteString(" auto_commit = 'on'")
	} else {
		b.WriteString(" auto_commit = 'off'")
	}
	if o.ReturnCursorID {
		b.WriteString(" return_cursor_id  = 'on'")
	}
	if o.LobRetDescriptor {
		b.WriteString(" lob_ret=descriptor")
	}
	b.WriteString(" version = ")
	writeQuotedLogin(&b, o.Version)
	return b.String()
}

func appendOptionalLoginFields(b *strings.Builder, o LoginOptions) {
	if o.CurrentSchema != "" {
		b.WriteString(" current_schema = ")
		writeQuotedLogin(b, o.CurrentSchema)
	}
	if o.CompatibleMode != "" {
		b.WriteString(" compatible_mode = ")
		writeQuotedLogin(b, o.CompatibleMode)
	}
	if o.KeywordFilter != "" {
		b.WriteString(" keyword_filter=")
		writeQuotedLogin(b, o.KeywordFilter)
	}
	if o.LockTimeout > 0 {
		b.WriteString(" lock_timeout = ")
		b.WriteString(strconv.Itoa(o.LockTimeout))
	}
}

// BuildSSLPayload assembles RSA ciphertext: key ‖ insert_7(login) ‖ NUL.
func BuildSSLPayload(sessionKey []byte, loginText string, exponentLE, modulusLE []byte) ([]byte, error) {
	if len(sessionKey) != 32 {
		return nil, fmt.Errorf("session key must be 32 bytes")
	}
	marked := Insert7([]byte(loginText))
	plain := make([]byte, 32+len(marked)+1)
	copy(plain, sessionKey)
	copy(plain[32:], marked)
	plain[32+len(marked)] = 0x00
	return EncryptRSABlocks(plain, exponentLE, modulusLE)
}

// Handshake performs ~ssl~ + RSA login and returns an encrypted transport.
// keyRandom may be a 32-byte test vector; pass nil to use crypto/rand.
func Handshake(raw Transport, password string, loginText string, keyRandom []byte) (*CryptoTransport, error) {
	if err := raw.WriteAll(SSLMagic); err != nil {
		_ = raw.Close()
		return nil, err
	}
	exponent, err := raw.ReadExact(32)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	modulus, err := raw.ReadExact(32)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	var sessionKey []byte
	if len(keyRandom) == 0 {
		sessionKey, err = RandomSessionKey([]byte(password))
	} else {
		sessionKey, err = DeriveSessionKey(keyRandom, []byte(password))
	}
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	cipher, err := BuildSSLPayload(sessionKey, loginText, exponent, modulus)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := raw.WriteAll(cipher); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return NewCryptoTransport(raw, sessionKey), nil
}
