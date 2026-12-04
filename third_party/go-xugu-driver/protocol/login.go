package protocol

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// LoginAuthError is a server authentication / login rejection (wire tags E/F).
type LoginAuthError struct {
	Message string
}

func (e *LoginAuthError) Error() string {
	if e == nil {
		return "login failed"
	}
	return fmt.Sprintf("login failed: %s", e.Message)
}

// ParseLoginResponse reads the plaintext or already-decrypted login result.
// Returns the active protocol version string ("201" or the client-declared version).
func ParseLoginResponse(t Transport, declaredVersion string) (string, error) {
	tag, err := t.ReadExact(1)
	if err != nil {
		return "", err
	}
	switch tag[0] {
	case 'K':
		return "201", nil
	case 'N':
		rest, err := t.ReadExact(5)
		if err != nil {
			return "", err
		}
		if rest[4] != 'K' {
			_ = t.Close()
			return "", fmt.Errorf("login failed: expected K after N response")
		}
		v := strings.TrimSpace(declaredVersion)
		if v == "" {
			v = "301"
		}
		return v, nil
	case 'E', 'F':
		msg, err := readStr32(t)
		_ = t.Close()
		if err != nil {
			return "", err
		}
		return "", &LoginAuthError{Message: string(msg)}
	default:
		_ = t.Close()
		return "", fmt.Errorf("login failed: unexpected tag %q", tag[0])
	}
}

func readStr32(t Transport) ([]byte, error) {
	hdr, err := t.ReadExact(4)
	if err != nil {
		return nil, err
	}
	n, err := UnpackI32(hdr)
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, fmt.Errorf("negative str32 length: %d", n)
	}
	if n == 0 {
		return []byte{}, nil
	}
	return t.ReadExact(int(n))
}

// VersionNumber parses a protocol version string to an integer.
func VersionNumber(s string) int {
	var digits strings.Builder
	for _, r := range s {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		}
	}
	n, _ := strconv.Atoi(digits.String())
	return n
}
