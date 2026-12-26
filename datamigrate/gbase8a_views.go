package datamigrate

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
)

// Only the basic SELECT grammar is shared with the PG view converter. Never
// pass Oracle SQL through the legacy PostgreSQL text rewrites or use MySQL's
// routine parser to infer the meaning of an unsupported source expression.
func compileGBase8aView(v source.GBase8aView, product, schema, database, view string, name func(string) string) (string, []ObjectRef, error) {
	ts, err := sqlsyntax.Lex(v.SQL)
	if err != nil {
		return "", nil, err
	}
	if len(ts) > 0 && ts[len(ts)-1].Is(";") {
		ts = ts[:len(ts)-1]
	}
	depth := 0
	for i, t := range ts {
		if product == "oracle" && t.Kind == 'i' {
			ts[i].Value = strings.ToUpper(t.Text)
		}
		switch {
		case t.Is("("):
			depth++
		case t.Is(")"):
			depth--
		case t.Is("::"):
			if product != "postgres" || i+1 >= len(ts) || !ts[i+1].Is("text") {
				return "", nil, fmt.Errorf("视图类型转换需人工处理")
			}
		case t.Is(";"), t.Is("UNION"), t.Is("WITH"), t.Is("SELECT") && i != 0, t.Is("ROWNUM"), t.Is("ROWID"), t.Is("CONNECT"), t.Is("GROUP"), t.Is("ORDER"), t.Is("LIMIT"), t.Is("OFFSET"):
			return "", nil, fmt.Errorf("基础视图不支持 %s，需人工处理", t.Text)
		case t.Kind == 's' && product == "oracle" && t.Value == "":
			return "", nil, fmt.Errorf("Oracle 空字符串的 NULL 语义需人工处理")
		}
		if depth < 0 {
			return "", nil, fmt.Errorf("视图括号不匹配")
		}
	}
	if depth != 0 {
		return "", nil, fmt.Errorf("视图括号不匹配")
	}
	relations := map[string]bool{}
	for table, cols := range v.Relations {
		key := strings.ToLower(name(table))
		if relations[key] {
			return "", nil, fmt.Errorf("视图依赖表或视图 %s 在目标重名", table)
		}
		relations[key] = true
		seen := map[string]bool{}
		for _, col := range cols {
			n := strings.ToLower(name(col.Name))
			if seen[n] {
				return "", nil, fmt.Errorf("视图依赖列 %s 在目标重名", col.Name)
			}
			seen[n] = true
		}
	}
	parser := pgViewParser{gbase8a: true, schema: schema, database: database, relations: v.Relations, name: name}
	sql, refs, err := parser.translateSelect(v.Columns, ts)
	if err != nil {
		return "", nil, err
	}
	var deps []ObjectRef
	for _, ref := range refs {
		deps = append(deps, ObjectRef{Kind: "view", Name: ref})
	}
	q := sqlsyntax.QuoteIdent
	return "CREATE VIEW " + q(database) + "." + q(view) + " AS " + sql, deps, nil
}

func (p *pgViewParser) gbase8aProjection(segment []sqlsyntax.Token) (string, error) {
	// Oracle allows an alias without AS. The catalog determines the output
	// name, including when the view header supplies a separate column list.
	n := len(segment)
	if n >= 2 && (segment[n-1].Kind == 'i' || segment[n-1].Kind == 'q') && !segment[n-2].Is(".") && !segment[n-2].Is("::") && !segment[n-2].Is("AS") {
		segment = segment[:n-1]
	}
	ex := p.expression(segment, false)
	s, err := ex.Parse()
	if err != nil {
		return "", err
	}
	if _, ok := p.resolved[s]; ok {
		return s, nil
	}
	if len(segment) == 1 && (segment[0].Kind == 's' || segment[0].Kind == 'n' || segment[0].Is("NULL") || segment[0].Is("TRUE") || segment[0].Is("FALSE")) {
		return s, nil
	}
	if len(segment) == 3 && segment[0].Kind == 's' && segment[1].Is("::") && segment[2].Is("text") {
		return s, nil
	}
	return "", fmt.Errorf("仅支持基础列或常量投影")
}
