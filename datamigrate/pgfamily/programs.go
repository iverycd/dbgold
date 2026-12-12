package pgfamily

import (
	"fmt"
	"slices"
	"strings"
)

// A nil name list selects all eligible objects. An explicit empty list selects
// none. Trigger functions and functions used by the selected tables are resolved
// by catalog identity so overloaded routines cannot be conflated.
type ProgramOptions struct {
	TargetSchema                    string
	Lower, Scoped, LegacyTrigger    bool
	Tables, Views, Routines         []string
	Triggers, Functions, Procedures bool
}

// RoutineKind identifies native routine headers on forks where pg_proc has
// proisagg but lacks prokind. Never assume every non-aggregate is a function.
func RoutineKind(definition string) (string, error) {
	ts, err := scan(definition)
	if err != nil {
		return "", err
	}
	i := 1
	if ts.at(1).is("or") && ts.at(2).is("replace") {
		i = 3
	}
	if ts.at(0).is("create") {
		switch {
		case ts.at(i).is("function"):
			return "f", nil
		case ts.at(i).is("procedure"):
			return "p", nil
		}
	}
	return "", fmt.Errorf("无法从 PG 目录定义识别函数或存储过程")
}

// ID and Dependencies refer to the source catalog during this run only.
type Program struct {
	OwnerSQL                                              string
	Kind, Name, Table, TargetName, Definition, Reason, ID string
	SQL, Dependencies, DependsOnTables, RequiredByTables  []string
	BeforeTables                                          bool
}

// RoutineOwner uses the catalog argument types, without parameter names or
// defaults. The UI signature is only a lookup key and never enters the DDL.
func (o ProgramOptions) RoutineOwner(src, kind, name, params string) (signature, sql string, err error) {
	if kind != "function" && kind != "procedure" {
		return "", "", fmt.Errorf("未知的对象类型 %q", kind)
	}
	if params != "" {
		params, err = Rewrite(params, src, o.TargetSchema, o.Lower)
		if err != nil {
			return "", "", err
		}
	}
	args := "(" + params + ")"
	return o.Target(name) + args, "ALTER " + strings.ToUpper(kind) + " " + o.qualify(name) + args + " OWNER TO " + quote(o.TargetSchema), nil
}

func (o ProgramOptions) Target(name string) string { return mapped(name, o.Lower) }
func (o ProgramOptions) qualify(name string) string {
	return quote(o.TargetSchema) + "." + quote(o.Target(name))
}

func (o ProgramOptions) ViewSQL(src, name, definition string, options []string) ([]string, error) {
	var settings []string
	for _, option := range options {
		switch option {
		case "security_barrier=true", "security_barrier=false", "security_invoker=true", "security_invoker=false", "check_option=local", "check_option=cascaded":
			settings = append(settings, option)
		default:
			return nil, fmt.Errorf("不支持的视图选项 %q", option)
		}
	}
	query, err := Rewrite(definition, src, o.TargetSchema, o.Lower)
	if err != nil {
		return nil, err
	}
	head := "CREATE VIEW " + o.qualify(name)
	if len(settings) > 0 {
		head += " WITH (" + strings.Join(settings, ", ") + ")"
	}
	return []string{head + " AS " + query}, nil
}

// Catalog deparsers can omit a visible schema. Bind both named objects
// explicitly, including the trigger's function.
func qualifyAt(sql string, ts tokens, index int, schema, name string) (string, error) {
	first := ts.at(index)
	if !first.ident() {
		return "", fmt.Errorf("PG 定义缺少对象名 %q", name)
	}
	if ts.at(index + 1).is(".") {
		if first.value != schema {
			return "", fmt.Errorf("PG 定义引用了其他 Schema %q", first.value)
		}
		index += 2
	}
	last := ts.at(index)
	if !last.ident() || last.value != name {
		return "", fmt.Errorf("PG 定义中的对象名与目录 %q 不一致", name)
	}
	return sql[:first.start] + quote(schema) + "." + quote(name) + sql[last.end:], nil
}

func (o ProgramOptions) RoutineSQL(src, kind, name, definition string) ([]string, error) {
	sql, err := Rewrite(definition, src, o.TargetSchema, o.Lower)
	if err != nil {
		return nil, err
	}
	ts, err := scan(sql)
	if err != nil {
		return nil, err
	}
	if !ts.at(0).is("create") || !ts.at(1).is(kind) {
		return nil, fmt.Errorf("例程定义与目录类型不一致")
	}
	sql, err = qualifyAt(sql, ts, 2, o.TargetSchema, o.Target(name))
	if err != nil {
		return nil, err
	}
	return []string{sql}, nil
}

func (o ProgramOptions) TriggerSQL(src, table, name, function, definition, state string) ([]string, error) {
	sql, err := Rewrite(definition, src, o.TargetSchema, o.Lower)
	if err != nil {
		return nil, err
	}
	ts, err := scan(sql)
	if err != nil {
		return nil, err
	}
	j := 1
	if ts.at(j).is("constraint") {
		j++
	}
	if !ts.at(0).is("create") || !ts.at(j).is("trigger") || !ts.at(j+1).ident() || ts.at(j+1).value != o.Target(name) {
		return nil, fmt.Errorf("触发器定义与目录不一致")
	}
	on, fn := -1, -1
	for i, t := range ts {
		if t.is("on") && on < 0 {
			on = i + 1
		}
		if t.is("execute") && (ts.at(i+1).is("function") || ts.at(i+1).is("procedure")) {
			fn = i + 2
		}
	}
	if on < 0 || fn <= on {
		return nil, fmt.Errorf("触发器定义缺少所属表或执行函数")
	}
	// Work from the end so the first splice leaves the earlier offsets valid.
	sql, err = qualifyAt(sql, ts, fn, o.TargetSchema, o.Target(function))
	if err != nil {
		return nil, err
	}
	if o.LegacyTrigger && ts.at(fn-1).is("function") {
		sql = sql[:ts[fn-1].start] + "PROCEDURE" + sql[ts[fn-1].end:]
	}
	sql, err = qualifyAt(sql, ts, on, o.TargetSchema, o.Target(table))
	if err != nil {
		return nil, err
	}
	mode := ""
	switch state {
	case "O":
		return []string{sql}, nil
	case "D":
		mode = "DISABLE"
	case "A":
		mode = "ENABLE ALWAYS"
	case "R":
		mode = "ENABLE REPLICA"
	default:
		return nil, fmt.Errorf("未知的触发器启用状态 %q", state)
	}
	return []string{sql, "ALTER TABLE " + o.qualify(table) + " " + mode + " TRIGGER " + quote(o.Target(name))}, nil
}

// Order keeps independent objects available even when a separate group cycles.
// A routine required in a column definition needs its prerequisites first too.
func Order(programs []Program) []Program {
	byID := make(map[string]*Program, len(programs))
	type identity struct{ kind, table, name string }
	byTarget := make(map[identity]*Program)
	for i := range programs {
		p := &programs[i]
		byID[p.ID] = p
		if p.Reason != "" || p.TargetName == "" {
			continue
		}
		key := identity{p.Kind, p.Table, p.TargetName}
		if p.Kind == "procedure" {
			key.kind = "function"
		}
		if other := byTarget[key]; other != nil && other.ID != p.ID {
			p.Reason = fmt.Sprintf("源对象 %s 与 %s 映射到同一目标对象 %s", p.Name, other.Name, p.TargetName)
			other.Reason = p.Reason
		} else {
			byTarget[key] = p
		}
	}
	state := map[string]int{}
	var ordered []*Program
	var visit func(*Program) bool
	visit = func(p *Program) bool {
		switch state[p.ID] {
		case 1:
			return false
		case 2:
			return true
		}
		state[p.ID] = 1
		for _, id := range p.Dependencies {
			d := byID[id]
			if d == nil {
				continue
			}
			if p.BeforeTables {
				d.BeforeTables = true
			}
			if !visit(d) && p.Reason == "" {
				p.Reason = "存在循环依赖，需人工核对"
			}
			if d.Reason != "" && p.Reason == "" {
				p.Reason = "依赖对象无法迁移 " + d.Name
			}
		}
		state[p.ID] = 2
		ordered = append(ordered, p)
		return true
	}
	for i := range programs {
		if programs[i].BeforeTables {
			visit(&programs[i])
		}
	}
	for _, kind := range []string{"function", "procedure", "view", "trigger"} {
		for i := range programs {
			if programs[i].Kind == kind {
				visit(&programs[i])
			}
		}
	}
	var out []Program
	for _, p := range ordered {
		p.Dependencies = slices.Compact(p.Dependencies)
		if p.Reason != "" {
			p.SQL = nil
		}
		out = append(out, *p)
	}
	return out
}
