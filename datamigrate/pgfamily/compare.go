package pgfamily

import (
	"fmt"
	"slices"
	"strings"
)

// ConstraintDefinition returns the server-deparsed part of a single ADD
// CONSTRAINT statement. Reject multiple actions instead of guessing the end.
func ConstraintDefinition(sql string) (string, error) {
	ts, err := scan(sql)
	if err != nil {
		return "", err
	}
	if !ts.at(0).is("alter") || !ts.at(1).is("table") {
		return "", fmt.Errorf("需要 ALTER TABLE ADD CONSTRAINT 定义")
	}
	i := 2
	if ts.at(i).is("only") {
		i++
	}
	if !ts.at(i).ident() {
		return "", fmt.Errorf("缺少约束表名")
	}
	i++
	if ts.at(i).is(".") && ts.at(i+1).ident() {
		i += 2
	}
	if !ts.at(i).is("add") || !ts.at(i+1).is("constraint") || !ts.at(i+2).ident() || i+3 >= len(ts) {
		return "", fmt.Errorf("需要单个命名约束")
	}
	i += 3
	if ts[len(ts)-1].is(";") {
		ts = ts[:len(ts)-1]
	}
	depth := 0
	for _, t := range ts[i:] {
		switch {
		case t.is("("), t.is("["):
			depth++
		case t.is(")"), t.is("]"):
			depth--
		case t.is(";"), depth == 0 && t.is(","):
			return "", fmt.Errorf("不允许多个约束动作")
		}
		if depth < 0 {
			break
		}
	}
	if depth != 0 || i >= len(ts) {
		return "", fmt.Errorf("约束定义不完整")
	}
	return sql[ts[i].start:ts[len(ts)-1].end], nil
}

// EqualSQL compares deparsed statements without ignoring significant literal
// content or case in quoted names. In particular, the server returns
// CREATE OR REPLACE and quotes each search_path element as a SQL literal.
func EqualSQL(a, b string) bool {
	left, err := comparisonTokens(a)
	if err != nil {
		return false
	}
	right, err := comparisonTokens(b)
	return err == nil && len(left) > 0 && slices.Equal(left, right)
}

type part struct {
	kind  byte
	value string
}

func comparisonTokens(s string) ([]part, error) {
	ts, err := scan(s)
	if err != nil {
		return nil, err
	}
	if len(ts) > 0 && ts[len(ts)-1].is(";") {
		ts = ts[:len(ts)-1]
	}
	var out []part
	path := false
	routine := ts.at(0).is("create") && (ts.at(1).is("function") || ts.at(1).is("procedure") ||
		ts.at(1).is("or") && ts.at(2).is("replace") && (ts.at(3).is("function") || ts.at(3).is("procedure")))
	for i, t := range ts {
		if routine && ts.at(1).is("or") && (i == 1 || i == 2) {
			continue
		}
		if t.is(";") {
			return nil, fmt.Errorf("不允许多条语句")
		}
		if routine && ts.at(i-3).is("set") && ts.at(i-2).is("search_path") && ts.at(i-1).is("to") {
			path = true
		}
		p := part{t.kind, t.value}
		if path && t.kind == 's' {
			p.kind = 'i'
			if strings.HasPrefix(p.value, `"`) && strings.HasSuffix(p.value, `"`) && len(p.value) > 1 {
				p.value = strings.ReplaceAll(p.value[1:len(p.value)-1], `""`, `"`)
			}
		}
		if path && !t.is(",") && !ts.at(i+1).is(",") {
			path = false
		}
		if p.kind == 'q' {
			p.kind = 'i'
		}
		if p.kind == 'd' {
			p.kind = 's'
		}
		out = append(out, p)
	}
	return out, nil
}
