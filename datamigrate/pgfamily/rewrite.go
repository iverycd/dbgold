// Package pgfamily prepares SQL obtained from the PostgreSQL catalogs for
// migration to another PG schema. It does not accept client-side scripts.
package pgfamily

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type token struct {
	start, end int
	kind       byte
	value      string
}

func (t token) ident() bool      { return t.kind == 'i' || t.kind == 'q' }
func (t token) is(s string) bool { return (t.kind == 'i' || t.kind == 'p') && t.value == s }

type tokens []token

func (ts tokens) at(i int) token {
	if i < 0 || i >= len(ts) {
		return token{}
	}
	return ts[i]
}

func identStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 128
}
func identPart(c byte) bool { return identStart(c) || c >= '0' && c <= '9' }

// Byte offsets let us change actual identifiers without regenerating whitespace,
// comments, operator spelling, dollar strings or literal escapes.
func scan(s string) (tokens, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return nil, fmt.Errorf("PG 定义含无效字符")
	}
	var out tokens
	for i := 0; i < len(s); {
		start := i
		switch {
		case strings.ContainsRune(" \t\r\n\v\f", rune(s[i])):
			i++
		case strings.HasPrefix(s[i:], "--"):
			for i < len(s) && s[i] != '\n' && s[i] != '\r' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			i += 2
			depth := 1
			for depth > 0 {
				switch {
				case i >= len(s):
					return nil, fmt.Errorf("PG 定义含未闭合注释")
				case strings.HasPrefix(s[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(s[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
			}
		case (s[i] == 'u' || s[i] == 'U') && i+2 < len(s) && s[i+1] == '&' && (s[i+2] == '"' || s[i+2] == '\''):
			return nil, fmt.Errorf("Unicode 转义标识符或字面量需人工核对")
		case s[i] == '\'' || s[i] == '"' || ((s[i] == 'e' || s[i] == 'E') && i+1 < len(s) && s[i+1] == '\''):
			escaped := s[i] == 'e' || s[i] == 'E'
			if escaped {
				i++
			}
			q := s[i]
			i++
			for {
				if i >= len(s) {
					return nil, fmt.Errorf("PG 定义含未闭合引号")
				}
				if escaped && s[i] == '\\' {
					i += 2
					continue
				}
				i++
				if s[i-1] != q {
					continue
				}
				if i >= len(s) || s[i] != q {
					break
				}
				i++
			}
			kind := byte('s')
			if q == '"' {
				kind = 'q'
			}
			value := strings.ReplaceAll(s[start+1:i-1], strings.Repeat(string(q), 2), string(q))
			if escaped {
				kind = 'e'
			}
			out = append(out, token{start, i, kind, value})
		case s[i] == '$' && i+1 < len(s) && (s[i+1] == '$' || identStart(s[i+1])):
			i++
			for i < len(s) && identPart(s[i]) {
				i++
			}
			if i >= len(s) || s[i] != '$' {
				return nil, fmt.Errorf("PG 定义的美元引号无效")
			}
			i++
			delimiter := s[start:i]
			j := strings.Index(s[i:], delimiter)
			if j < 0 {
				return nil, fmt.Errorf("PG 定义含未闭合美元引号")
			}
			body := s[i : i+j]
			i += j + len(delimiter)
			out = append(out, token{start, i, 'd', body})
		case identStart(s[i]):
			i++
			for i < len(s) && (identPart(s[i]) || s[i] == '$') {
				i++
			}
			out = append(out, token{start, i, 'i', strings.ToLower(s[start:i])})
		default:
			i++
			if s[start] == ':' && i < len(s) && s[i] == ':' {
				i++
			}
			out = append(out, token{start, i, 'p', s[start:i]})
		}
	}
	return out, nil
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func mapped(s string, lower bool) string {
	if lower {
		return strings.ToLower(s)
	}
	return s
}

func rebindRegclass(t token, src, dst string, lower bool) (string, error) {
	if t.kind == 'e' {
		return "", fmt.Errorf("转义 regclass 字面量需人工核对")
	}
	ts, err := scan(t.value)
	if err != nil {
		return "", err
	}
	if len(ts) == 3 && ts[0].ident() && ts[1].is(".") {
		if ts[0].value != src {
			return "", fmt.Errorf("regclass 依赖其他 Schema %q", ts[0].value)
		}
		ts = ts[2:]
	}
	if len(ts) != 1 || !ts[0].ident() {
		return "", fmt.Errorf("regclass 名称无法安全映射 %q", t.value)
	}
	v := quote(dst) + "." + quote(mapped(ts[0].value, lower))
	return "'" + strings.ReplaceAll(v, "'", "''") + "'", nil
}

func regclassLiteral(ts tokens, i int) bool {
	if ts.at(i - 1).is("regclass") {
		return true
	}
	if ts.at(i - 1).is("(") {
		switch ts.at(i - 2).value {
		case "nextval", "currval", "setval", "to_regclass":
			return ts.at(i - 2).ident()
		}
	}
	j := i + 1
	if !ts.at(j).is("::") && !(ts.at(j).is("as") && ts.at(i-1).is("(") && ts.at(i-2).is("cast")) {
		return false
	}
	j++
	if ts.at(j).is("pg_catalog") && ts.at(j+1).is(".") {
		j += 2
	}
	return ts.at(j).is("regclass")
}

func staticSequenceName(ts tokens, i int) bool {
	if !ts.at(i).ident() || !ts.at(i+1).is("(") {
		return true
	}
	switch ts.at(i).value {
	case "nextval", "currval", "setval", "to_regclass":
	default:
		return true
	}
	j := i + 2
	if ts.at(j).kind != 's' && ts.at(j).kind != 'd' {
		return false
	}
	j++
	if ts.at(j).is("::") {
		j++
		if ts.at(j).is("pg_catalog") && ts.at(j+1).is(".") {
			j += 2
		}
		if !ts.at(j).is("regclass") {
			return false
		}
		j++
	}
	return ts.at(j).is(")") || ts.at(j).is(",")
}

// Reject shadowing rather than turning alias.column into schema.column.
func shadowed(ts tokens, src string) bool {
	for i, t := range ts {
		if !t.ident() || t.value != src || ts.at(i+1).is(".") {
			continue
		}
		prev, next := ts.at(i-1), ts.at(i+1)
		if prev.is("as") || prev.is("declare") || prev.is("with") || next.is("as") ||
			(ts.at(i-2).is("from") || ts.at(i-2).is("join") || ts.at(i-2).is(".")) && prev.ident() ||
			prev.is(")") {
			return true
		}
	}
	return false
}

// Rewrite only accepts one expression or one server-generated statement.
// The only literal recursed into is an actual SQL or PL/pgSQL routine body.
// CREATE OR REPLACE routines are made create-only.
func Rewrite(sql, srcSchema, dstSchema string, lower bool) (string, error) {
	if srcSchema == "" || dstSchema == "" || strings.ContainsRune(srcSchema+dstSchema, 0) {
		return "", fmt.Errorf("需要有效的源和目标 Schema")
	}
	ts, err := scan(sql)
	if err != nil {
		return "", err
	}
	if len(ts) == 0 {
		return "", fmt.Errorf("PG 对象定义为空")
	}
	return rewrite(sql, ts, srcSchema, dstSchema, lower, false)
}

// A static path containing only the migration schema and the built-in
// namespaces can be rebound. A caller-dependent path or a third schema cannot.
func routinePath(ts tokens, pos int, src string) (int, error) {
	if !ts.at(pos).is("to") && !ts.at(pos).is("=") {
		return 0, fmt.Errorf("search_path 不是静态列表")
	}
	var path []string
	for {
		pos++
		t := ts.at(pos)
		if !t.ident() && t.kind != 's' {
			return 0, fmt.Errorf("无法识别 search_path")
		}
		path = append(path, t.value)
		pos++
		if !ts.at(pos).is(",") {
			break
		}
	}
	if len(path) > 0 && path[0] == "pg_catalog" {
		path = path[1:]
	}
	if len(path) > 0 && path[len(path)-1] == "pg_temp" {
		path = path[:len(path)-1]
	}
	if len(path) != 1 || path[0] != src {
		return 0, fmt.Errorf("自定义 search_path 的例程需人工核对绑定")
	}
	return pos, nil
}

func rewrite(sql string, ts tokens, src, dst string, lower, body bool) (string, error) {
	var out strings.Builder
	last := 0
	replace := func(t token, v string) {
		out.WriteString(sql[last:t.start])
		out.WriteString(v)
		last = t.end
	}
	routineAt := -1
	if !body && ts.at(0).is("create") {
		j := 1
		if ts.at(j).is("or") && ts.at(j+1).is("replace") {
			j += 2
		}
		if ts.at(j).is("function") || ts.at(j).is("procedure") {
			routineAt = j
			if j > 1 {
				replace(token{start: ts[1].start, end: ts[j].start}, "")
			}
		} else if j > 1 {
			return "", fmt.Errorf("PG 迁移不允许覆盖同名对象")
		}
	}
	bodyAt := -1
	pathStart, pathEnd := -1, -1
	if routineAt >= 0 {
		language := ""
		for i, t := range ts {
			if t.is("security") && ts.at(i+1).is("definer") {
				return "", fmt.Errorf("SECURITY DEFINER 例程需人工审查权限")
			}
			if t.is("set") && ts.at(i+1).ident() && ts.at(i+1).value == "search_path" {
				var err error
				pathStart = i
				pathEnd, err = routinePath(ts, i+2, src)
				if err != nil {
					return "", err
				}
			}
			if t.is("language") {
				language = ts.at(i + 1).value
			}
			if t.is("as") && (ts.at(i+1).kind == 'd' || ts.at(i+1).kind == 's') {
				bodyAt = i + 1
			}
		}
		if (language != "sql" && language != "plpgsql") || bodyAt < 0 {
			return "", fmt.Errorf("仅支持具有可解析定义的 SQL 和 PL/pgSQL 例程")
		}
	}
	hasShadow := src != dst && shadowed(ts, src)
	for i, t := range ts {
		if i > 0 && i < routineAt || i > pathStart && i < pathEnd {
			continue
		}
		if !body && t.is(";") && i != len(ts)-1 {
			return "", fmt.Errorf("不允许多条 SQL 语句")
		}
		if !staticSequenceName(ts, i) {
			return "", fmt.Errorf("序列引用不是可安全重绑的静态名称")
		}
		if body && (t.is("execute") || t.ident() && t.value == "set_config" || t.is("set") && (ts.at(i+1).value == "search_path" || ts.at(i+2).value == "search_path")) {
			return "", fmt.Errorf("例程包含动态 SQL 或会话路径变更，需人工核对")
		}
		switch {
		case i == pathStart:
			replace(token{start: t.start, end: ts[pathEnd-1].end}, "")
		case i == bodyAt:
			inner, err := scan(t.value)
			if err != nil {
				return "", err
			}
			v, err := rewrite(t.value, inner, src, dst, lower, true)
			if err != nil {
				return "", err
			}
			delimiter := "$dbgold$"
			if t.kind == 'd' {
				delimiter = sql[t.start : t.start+(t.end-t.start-len(t.value))/2]
			}
			for strings.Contains(v, delimiter) {
				delimiter = delimiter[:len(delimiter)-1] + "_$"
			}
			replace(t, delimiter+v+delimiter)
		case i == bodyAt-1 && bodyAt > 0:
			// SET LOCAL only affects CREATE. The routine's caller may have a
			// different search_path, so pin unqualified references at runtime.
			replace(t, "SET search_path TO pg_catalog, "+quote(dst)+", pg_temp AS")
		case (t.kind == 's' || t.kind == 'e' || t.kind == 'd') && regclassLiteral(ts, i):
			v, err := rebindRegclass(t, src, dst, lower)
			if err != nil {
				return "", err
			}
			replace(t, v)
		case t.ident() && t.value == src && ts.at(i+1).is(".") && !ts.at(i-1).is(".") && (ts.at(i+2).ident() || ts.at(i+2).is("*")):
			if hasShadow {
				return "", fmt.Errorf("源 Schema %q 与别名或局部变量重名，需人工核对", src)
			}
			replace(t, quote(dst))
		case lower && t.kind == 'q':
			replace(t, quote(strings.ToLower(t.value)))
		}
	}
	out.WriteString(sql[last:])
	return out.String(), nil
}
