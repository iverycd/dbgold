package pgfamily

import (
	"slices"
	"strings"
)

// BindRoutineReferences adds ordering edges that pg_depend does not record
// for string-body routines. Only schema-qualified static references count.
// Never look up additional objects or infer an overload from argument count.
func BindRoutineReferences(programs []Program, schema string) {
	routines, views := map[string]string{}, map[string]string{}
	for _, p := range programs {
		switch p.Kind {
		case "function", "procedure":
			routines[p.Name] = p.ID
		case "view":
			views[p.Name] = p.ID
		}
	}
	for i := range programs {
		p := &programs[i]
		if p.Reason != "" || p.Kind != "function" && p.Kind != "procedure" {
			continue
		}
		ts, err := scan(p.Definition)
		if err != nil {
			continue
		}
		for j, t := range ts {
			body := ts.at(j + 1)
			if t.is("as") && (body.kind == 's' || body.kind == 'd') {
				if inner, err := scan(body.value); err == nil {
					p.bindStaticReferences(inner, schema, routines, views)
				}
				break
			}
		}
	}
}

func (p *Program) bindStaticReferences(ts tokens, schema string, routines, views map[string]string) {
	for i, t := range ts {
		if !t.ident() || t.value != schema || ts.at(i-1).is(".") || !ts.at(i+1).is(".") || !ts.at(i+2).ident() {
			continue
		}
		name := ts[i+2].value
		pos := i - 1
		if ts.at(pos).is("only") {
			pos--
		}
		prev := ts.at(pos)
		insert := prev.is("into") && (ts.at(pos-1).is("insert") || ts.at(pos-1).is("merge"))
		var id string
		switch {
		case !insert && ts.at(i+3).is("("):
			if sig, ok := staticCallSignature(ts, i+2); ok {
				id = routines[sig]
			}
		case insert || prev.is("from") || prev.is("join") || prev.is("update") || prev.is("table") || prev.is("truncate"):
			id = views[name]
			if id == "" && !slices.Contains(p.DependsOnTables, name) {
				p.DependsOnTables = append(p.DependsOnTables, name)
			}
		}
		if id != "" && id != p.ID && !slices.Contains(p.Dependencies, id) {
			p.Dependencies = append(p.Dependencies, id)
		}
	}
}

// Match oidvectortypes output only for empty calls or simple arguments with
// explicit type casts. Names, inferred literals and expressions can otherwise
// bind to a different overload, including one outside this migration.
func staticCallSignature(ts tokens, name int) (string, bool) {
	pos := name + 2
	var params []string
	if !ts.at(pos).is(")") {
		for {
			if ts.at(pos).is("$") {
				pos++
			}
			if t := ts.at(pos); t.ident() || t.kind == 's' {
				pos++
			} else if isDigitToken(t) {
				for isDigitToken(ts.at(pos)) {
					pos++
				}
			} else {
				return "", false
			}
			if !ts.at(pos).is("::") || ts.at(pos+1).kind != 'i' {
				return "", false
			}
			params = append(params, ts[pos+1].value)
			pos += 2
			if ts.at(pos).is(")") {
				break
			}
			if !ts.at(pos).is(",") {
				return "", false
			}
			pos++
		}
	}
	return ts[name].value + "(" + strings.Join(params, ", ") + ")", true
}

func isDigitToken(t token) bool { return t.kind == 'p' && t.value >= "0" && t.value <= "9" }
