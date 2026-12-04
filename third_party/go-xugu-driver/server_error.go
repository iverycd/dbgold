package xugu

import (
	"fmt"
	"regexp"
	"strings"
)

// Error categories (XG-ERR-05).
const (
	ErrCategorySyntax      = "syntax"
	ErrCategoryIntegrity   = "integrity"
	ErrCategoryData        = "data"
	ErrCategoryOperational = "operational"
	ErrCategoryInterface   = "interface"
	ErrCategoryUnknown     = "unknown"
)

var (
	reXuguCode  = regexp.MustCompile(`(?i)\bE\d{4,5}\b`)
	reSQLState  = regexp.MustCompile(`\b[0-9A-Z]{5}\b`)
	integrityKW = []string{"unique", "duplicate", "constraint", "foreign key", "primary key", "not null"}
	syntaxKW    = []string{"syntax", "parse", "unexpected token", "near"}
	dataKW      = []string{"overflow", "truncate", "conversion", "invalid input", "out of range"}
	operKW      = []string{"timeout", "deadlock", "lock", "connection", "network", "unavailable"}
)

// ServerError is a structured server-side failure (XG-ERR-01/02/04/05, XG-AC-ERR-*).
type ServerError struct {
	Message  string // raw server text
	Code     string // e.g. E5021; empty if not parsed
	SQLState string // empty unless present in text (never fabricated)
	Category string
}

func (e *ServerError) Error() string {
	if e == nil {
		return "xugu: server error"
	}
	if e.Code != "" {
		return fmt.Sprintf("xugu: %s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("xugu: %s", e.Message)
}

// ParseServerError builds a ServerError from raw E/F text (XG-AC-ERR-03).
func ParseServerError(raw string) *ServerError {
	msg := strings.TrimSpace(raw)
	e := &ServerError{Message: msg, Category: ErrCategoryUnknown}
	if msg == "" {
		return e
	}
	if m := reXuguCode.FindString(msg); m != "" {
		e.Code = strings.ToUpper(m)
	}
	// Only keep SQLSTATE-looking tokens that are not the Xugu E-code.
	for _, m := range reSQLState.FindAllString(msg, -1) {
		up := strings.ToUpper(m)
		if strings.HasPrefix(up, "E") && len(up) >= 5 && up[1] >= '0' && up[1] <= '9' {
			continue
		}
		e.SQLState = up
		break
	}
	e.Category = classifyError(e.Code, msg)
	return e
}

func classifyError(code, msg string) string {
	low := strings.ToLower(msg)
	switch {
	case hasAny(low, syntaxKW):
		return ErrCategorySyntax
	case hasAny(low, integrityKW):
		return ErrCategoryIntegrity
	case hasAny(low, dataKW):
		return ErrCategoryData
	case hasAny(low, operKW):
		return ErrCategoryOperational
	}
	// Rough code bands when text has no keyword (best-effort, not protocol fields).
	if len(code) >= 5 {
		switch code[1] {
		case '1', '2':
			return ErrCategorySyntax
		case '3':
			return ErrCategoryData
		case '4', '5':
			return ErrCategoryOperational
		}
	}
	return ErrCategoryUnknown
}

func hasAny(s string, keys []string) bool {
	for _, k := range keys {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}
