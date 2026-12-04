package session

import (
	"errors"
	"fmt"
	"strings"
)

// AuthError is a server-side authentication / login rejection (E/F).
// IPS must not cooldown-rotate past this; return immediately (XG-CONN-P08).
type AuthError struct {
	Message string
}

func (e *AuthError) Error() string {
	if e == nil {
		return "xugu: authentication failed"
	}
	return fmt.Sprintf("xugu: authentication failed: %s", e.Message)
}

// IsAuthError reports whether err is or wraps AuthError.
func IsAuthError(err error) bool {
	var ae *AuthError
	return errors.As(err, &ae)
}

func authErrorFromLogin(msg string) error {
	return &AuthError{Message: strings.TrimSpace(msg)}
}
