package types

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
)

// PlaceholderKind is "?" or a bare :name identifier.
type PlaceholderKind int

const (
	PlaceholderPositional PlaceholderKind = iota
	PlaceholderNamed
)

// ScanPlaceholders finds ? and :name outside quotes (SQLGO-STMT-03/05).
// Positional ? takes precedence for binding mode when any ? is present.
func ScanPlaceholders(sql string) (positional int, named []string) {
	seen := map[string]struct{}{}
	inS, inD := false, false
	esc := false
	for i := 0; i < len(sql); {
		ch := sql[i]
		if esc {
			esc = false
			i++
			continue
		}
		if ch == '\\' {
			esc = true
			i++
			continue
		}
		if !inD && ch == '\'' {
			inS = !inS
			i++
			continue
		}
		if !inS && ch == '"' {
			inD = !inD
			i++
			continue
		}
		if inS || inD {
			i++
			continue
		}
		if ch == '?' {
			positional++
			i++
			continue
		}
		if ch == ':' {
			j := i + 1
			if j < len(sql) {
				r, w := utf8.DecodeRuneInString(sql[j:])
				if r == '_' || unicode.IsLetter(r) {
					j += w
					for j < len(sql) {
						r, w = utf8.DecodeRuneInString(sql[j:])
						if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
							j += w
							continue
						}
						break
					}
					name := sql[i+1 : j]
					key := toUpperASCII(name)
					if _, ok := seen[key]; !ok {
						seen[key] = struct{}{}
						named = append(named, name)
					}
					i = j
					continue
				}
			}
		}
		i++
	}
	return positional, named
}

// BindArgs builds wire parameters for SQL with ? or :name placeholders.
// When both appear, ? mode wins (positional, empty wire names).
// For :name-only SQL, unique names in first-seen order are paired with args
// in order; each WireParam.Name is set (without leading ':').
func BindArgs(sql string, args []driver.Value) ([]protocol.WireParam, error) {
	return BindArgsLoc(sql, args, nil)
}

// BindArgsLoc is BindArgs with session LOC for naive DATETIME encoding.
func BindArgsLoc(sql string, args []driver.Value, loc *time.Location) ([]protocol.WireParam, error) {
	positional, named := ScanPlaceholders(sql)
	if positional > 0 {
		if positional != len(args) {
			return nil, fmt.Errorf("xugu: expected %d arguments, got %d", positional, len(args))
		}
		return EncodeParamsLoc(args, loc)
	}
	if len(named) == 0 {
		if len(args) != 0 {
			return nil, fmt.Errorf("xugu: %d arguments but SQL has no placeholders", len(args))
		}
		return nil, nil
	}
	if len(args) != len(named) {
		return nil, fmt.Errorf("xugu: expected %d named arguments, got %d", len(named), len(args))
	}
	out := make([]protocol.WireParam, len(named))
	for i, name := range named {
		p, err := EncodeParamLoc(args[i], loc)
		if err != nil {
			return nil, err
		}
		p.Name = name
		out[i] = p
	}
	return out, nil
}

// NumInputForSQL returns the placeholder count for driver.Stmt.NumInput.
func NumInputForSQL(sql string) int {
	positional, named := ScanPlaceholders(sql)
	if positional > 0 {
		return positional
	}
	return len(named)
}

// BindNamedValues binds database/sql NamedValue lists (Context APIs / sql.Named).
func BindNamedValues(sql string, nvs []driver.NamedValue) ([]protocol.WireParam, error) {
	return BindNamedValuesLoc(sql, nvs, nil)
}

// BindNamedValuesLoc is BindNamedValues with session LOC.
func BindNamedValuesLoc(sql string, nvs []driver.NamedValue, loc *time.Location) ([]protocol.WireParam, error) {
	args := make([]driver.Value, len(nvs))
	hasName := false
	for i, nv := range nvs {
		args[i] = nv.Value
		if nv.Name != "" {
			hasName = true
		}
	}
	positional, named := ScanPlaceholders(sql)
	if positional > 0 || !hasName || len(named) == 0 {
		// Positional: respect Ordinal order when provided.
		ordered := make([]driver.Value, len(nvs))
		copy(ordered, args)
		if len(nvs) > 0 {
			maxOrd := 0
			for _, nv := range nvs {
				if nv.Ordinal > maxOrd {
					maxOrd = nv.Ordinal
				}
			}
			if maxOrd > 0 && maxOrd == len(nvs) {
				for _, nv := range nvs {
					if nv.Ordinal < 1 || nv.Ordinal > len(ordered) {
						return nil, fmt.Errorf("xugu: bad NamedValue ordinal %d", nv.Ordinal)
					}
					ordered[nv.Ordinal-1] = nv.Value
				}
			}
		}
		return BindArgsLoc(sql, ordered, loc)
	}
	// Named: map Name → value (case-insensitive; strip leading :/@).
	byName := make(map[string]driver.Value, len(nvs))
	for _, nv := range nvs {
		key := toUpperASCII(normalizeParamName(nv.Name))
		byName[key] = nv.Value
	}
	out := make([]protocol.WireParam, len(named))
	for i, name := range named {
		v, ok := byName[toUpperASCII(name)]
		if !ok {
			return nil, fmt.Errorf("xugu: missing named argument %q", name)
		}
		p, err := EncodeParamLoc(v, loc)
		if err != nil {
			return nil, err
		}
		p.Name = name
		out[i] = p
	}
	return out, nil
}

func normalizeParamName(name string) string {
	s := strings.TrimSpace(name)
	if len(s) > 0 && (s[0] == ':' || s[0] == '@') {
		s = s[1:]
	}
	return s
}

func toUpperASCII(s string) string {
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}
