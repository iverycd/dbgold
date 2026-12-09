package damengnative

import (
	"fmt"
	"strings"
)

// ReplaceTableColumnTypes rewrites catalog-proven type spans in a native table
// definition. Defaults, constraints, and storage clauses keep their exact bytes.
func ReplaceTableColumnTypes(sql string, original, replacements map[string]string) (string, bool, error) {
	ts, err := nativeTokens(sql)
	if err != nil {
		return "", false, err
	}
	if len(ts) < 4 || ts[0].kind != 'i' || !strings.EqualFold(ts[0].value, "CREATE") ||
		ts[1].kind != 'i' || !strings.EqualFold(ts[1].value, "TABLE") {
		return sql, false, nil
	}
	i := 2
	if len(ts) > 5 && strings.EqualFold(ts[i].value, "IF") && strings.EqualFold(ts[i+1].value, "NOT") && strings.EqualFold(ts[i+2].value, "EXISTS") {
		i += 3
	}
	if i >= len(ts) || ts[i].kind != 'q' && ts[i].kind != 'i' {
		return "", true, fmt.Errorf("原生 CREATE TABLE 缺少有效表名")
	}
	i++
	if i+1 < len(ts) && ts[i].value == "." {
		i += 2
	}
	if i >= len(ts) || ts[i].value != "(" {
		return "", true, fmt.Errorf("原生 CREATE TABLE 缺少明确的列声明")
	}
	type edit struct {
		first, last int
		decl        string
	}
	var edits []edit
	found := map[string]bool{}
	inspect := func(start, end int) error {
		if start+1 >= end || ts[start].kind != 'q' && ts[start].kind != 'i' {
			return nil
		}
		name := ts[start].value
		if ts[start].kind == 'i' {
			name = strings.ToUpper(name)
		}
		replacement := replacements[name]
		if replacement == "" {
			return nil
		}
		old, e := nativeTokens(original[name])
		if e != nil || len(old) == 0 || start+1+len(old) > end || found[name] {
			return fmt.Errorf("无法确认原生列 %s 的类型边界", name)
		}
		for j, tok := range old {
			actual := ts[start+1+j]
			if tok.kind != actual.kind || tok.kind == 'q' && tok.value != actual.value ||
				tok.kind != 'q' && !strings.EqualFold(tok.value, actual.value) {
				return fmt.Errorf("原生列 %s 的类型与目录记录不同", name)
			}
		}
		if next := start + 1 + len(old); next < end && (ts[next].value == "(" || ts[next].value == "." || strings.EqualFold(ts[next].value, "WITH") || strings.EqualFold(ts[next].value, "WITHOUT")) {
			return fmt.Errorf("无法确认原生列 %s 的类型边界", name)
		}
		found[name] = true
		edits = append(edits, edit{ts[start+1].start, ts[start+len(old)].end, replacement})
		return nil
	}
	depth, start := 1, i+1
	for j := start; j < len(ts); j++ {
		switch {
		case ts[j].kind != 'p':
			continue
		case ts[j].value == "(":
			depth++
		case ts[j].value == ")":
			depth--
		}
		if depth == 0 || depth == 1 && ts[j].value == "," {
			if e := inspect(start, j); e != nil {
				return "", true, e
			}
			start = j + 1
		}
		if depth == 0 {
			break
		}
	}
	if depth != 0 || len(found) != len(replacements) {
		return "", true, fmt.Errorf("原生建表语句缺少所选列的完整类型定义")
	}
	for j := len(edits) - 1; j >= 0; j-- {
		e := edits[j]
		sql = sql[:e.first] + e.decl + sql[e.last:]
	}
	return sql, true, nil
}
