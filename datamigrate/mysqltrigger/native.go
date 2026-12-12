package mysqltrigger

import (
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/sqlsyntax"
)

// NativeReference identifies dependencies that must exist when the body is
// installed. A function-like token may instead be a built-in SQL function.
type NativeReference struct {
	Kind, Name string
	Qualified  bool
}

// RewriteNative keeps the stored program (including delimiters inside string
// literals, SQL modes and local variables) intact. Only rewrite identifiers
// in relation/routine positions and NEW/OLD column references.
func RewriteNative(body, mode, src, dst string, lower bool) (string, []NativeReference, error) {
	opts := "," + strings.ToUpper(mode) + ","
	ts, err := lex(body, strings.Contains(opts, ",ANSI_QUOTES,"), strings.Contains(opts, ",NO_BACKSLASH_ESCAPES,"))
	if err != nil {
		return "", nil, err
	}
	if len(ts) == 0 {
		return "", nil, fmt.Errorf("触发器正文为空")
	}
	word := func(i int) string {
		if i < 0 || i >= len(ts) {
			return ""
		}
		return ts[i].word
	}
	raw := func(i int) string {
		if i < 0 || i >= len(ts) {
			return ""
		}
		return ts[i].raw
	}
	name := func(i int) string {
		if i < 0 || i >= len(ts) {
			return ""
		}
		s, _ := identifier(ts[i])
		return s
	}
	// Track comma joins separately from argument lists and SELECT expressions.
	// The FROM in EXTRACT(... FROM ...) etc. has no relation operand.
	relations := map[int]bool{}
	inList := []bool{false}
	expression := []bool{false}
	for i, t := range ts {
		level := len(inList) - 1
		switch t.raw {
		case "(":
			inList = append(inList, false)
			expression = append(expression, word(i-1) == "EXTRACT" || word(i-1) == "TRIM" || word(i-1) == "SUBSTRING" || word(i-1) == "SUBSTR")
		case ")":
			if level == 0 {
				return "", nil, fmt.Errorf("触发器括号不匹配")
			}
			inList = inList[:level]
			expression = expression[:level]
		case ";":
			inList[level] = false
		case ",":
			if inList[level] {
				relations[i+1] = true
			}
		default:
			switch t.word {
			case "FROM":
				if expression[level] {
					continue
				}
				inList[level] = true
				relations[i+1] = true
			case "UPDATE":
				if word(i-1) != "KEY" {
					inList[level] = true
				}
			case "WHERE", "SET", "ORDER", "GROUP", "LIMIT", "HAVING", "INTO", "VALUES", "SELECT", "UNION", "RETURNING":
				inList[level] = false
			}
		}
	}
	if len(inList) != 1 {
		return "", nil, fmt.Errorf("触发器括号不匹配")
	}
	replacements := map[int]string{}
	qualifiers := map[int]string{}
	var refs []NativeReference
	for i := 0; i < len(ts); i++ {
		if name(i) == "" {
			continue
		}
		if (strings.EqualFold(name(i), "OLD") || strings.EqualFold(name(i), "NEW")) && raw(i+1) == "." && !relations[i] {
			if lower && name(i+2) != "" {
				replacements[i+2] = sqlsyntax.QuoteIdent(strings.ToLower(name(i + 2)))
			}
			i += 2
			continue
		}
		kind := ""
		j := i - 1
		for word(j) == "IGNORE" || word(j) == "LOW_PRIORITY" || word(j) == "DELAYED" || word(j) == "HIGH_PRIORITY" {
			j--
		}
		switch word(j) {
		case "INTO":
			// SELECT ... INTO local_variable does not refer to a relation.
			k := j - 1
			for word(k) == "IGNORE" || word(k) == "LOW_PRIORITY" || word(k) == "DELAYED" || word(k) == "HIGH_PRIORITY" {
				k--
			}
			if word(k) == "INSERT" || word(k) == "REPLACE" {
				kind = "table"
			}
		case "JOIN", "STRAIGHT_JOIN", "INSERT", "REPLACE":
			if word(i) != "INTO" && word(i) != "IGNORE" && word(i) != "LOW_PRIORITY" && word(i) != "HIGH_PRIORITY" && word(i) != "DELAYED" {
				kind = "table"
			}
		case "UPDATE":
			if word(j-1) != "KEY" && word(i) != "IGNORE" && word(i) != "LOW_PRIORITY" {
				kind = "table"
			}
		case "CALL":
			kind = "procedure"
		}
		if relations[i] {
			kind = "table"
		}
		qualified := raw(i+1) == "." && name(i+2) != ""
		if qualified && (kind != "" || raw(i+3) == "(" || raw(i+3) == ".") {
			if name(i) != src {
				return "", nil, fmt.Errorf("触发器跨库引用 %s 无法安全映射", name(i))
			}
			replacements[i] = sqlsyntax.QuoteIdent(dst)
			i += 2
			if kind == "" && raw(i+1) == "." {
				kind = "table"
			}
		} else if qualified {
			if name(i) == src {
				return "", nil, fmt.Errorf("触发器中 %s 的限定引用无法安全映射", src)
			}
			qualifiers[i] = name(i)
			continue
		} else if raw(i-1) == "." {
			continue
		}
		if kind == "" && raw(i+1) == "(" {
			kind = "function"
		}
		if kind == "" {
			continue
		}
		ref := NativeReference{Kind: kind, Name: name(i), Qualified: qualified}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
		if lower && kind == "table" {
			replacements[i] = sqlsyntax.QuoteIdent(strings.ToLower(ref.Name))
		}
	}
	if lower {
		for i, qualifier := range qualifiers {
			if slices.ContainsFunc(refs, func(r NativeReference) bool { return r.Kind == "table" && r.Name == qualifier }) {
				replacements[i] = sqlsyntax.QuoteIdent(strings.ToLower(qualifier))
			}
		}
	}
	var b strings.Builder
	start := 0
	for i, t := range ts {
		if r, ok := replacements[i]; ok {
			b.WriteString(body[start:t.start])
			b.WriteString(r)
			start = t.end
		}
	}
	b.WriteString(body[start:])
	return b.String(), refs, nil
}
