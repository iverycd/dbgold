package datamigrate

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/format"
)

type gbase8aObject struct {
	ref         ObjectRef
	source, ddl string
	err         error
	refs        []ObjectRef
	deps        []*gbase8aObject
}

func (run *gbase8aRun) hasObject(ctx context.Context, ref ObjectRef) (bool, error) {
	q := "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?"
	args := []any{run.writer.Schema(), ref.Name}
	if ref.Kind == "function" || ref.Kind == "procedure" {
		q = "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=? AND ROUTINE_NAME=? AND ROUTINE_TYPE=?"
		args = append(args, strings.ToUpper(ref.Kind))
	}
	var n int
	err := run.writer.DB().QueryRowContext(ctx, q, args...).Scan(&n)
	return n > 0, err
}

func (m *Migrator) planGBase8aObjects(ctx context.Context, run *gbase8aRun) error {
	var selected []*gbase8aObject
	lookup := map[ObjectRef]*gbase8aObject{}
	key := func(r ObjectRef) ObjectRef { r.Name = strings.ToLower(r.Name); return r }
	add := func(kind, name string, err error) {
		if m.crossExcluded(kind, "", name) {
			return
		}
		ref := ObjectRef{Kind: kind, Name: name}
		if prev := lookup[key(ref)]; prev != nil {
			if prev.ref.Name != name {
				prev.err = fmt.Errorf("目标名称 %s 重复", name)
			}
			return
		}
		obj := &gbase8aObject{ref: ref, err: err}
		lookup[key(ref)] = obj
		selected = append(selected, obj)
	}
	for _, name := range m.cfg.ViewNames {
		add("view", name, nil)
	}
	fn, proc := slices.Contains(m.cfg.Objects, "functions"), slices.Contains(m.cfg.Objects, "procedures")
	mysql, nativeMySQL := run.reader.(*source.MySQLReader)
	if fn || proc {
		if !nativeMySQL {
			return fmt.Errorf("该源库不支持例程迁移")
		}
		if len(m.cfg.RoutineNames) == 0 {
			return fmt.Errorf("必须明确选择函数或存储过程")
		}
		catalog, err := mysql.GBase8aRoutines(ctx, m.cfg.RoutineNames, fn, proc)
		if err != nil {
			return fmt.Errorf("读取源例程: %w", err)
		}
		for _, entry := range catalog {
			add(strings.ToLower(entry.Kind), entry.Name, nil)
		}
		for _, name := range m.cfg.RoutineNames {
			if !slices.ContainsFunc(catalog, func(r source.GBase8aRoutine) bool { return strings.EqualFold(r.Name, name) }) {
				kind := "function"
				if !fn {
					kind = "procedure"
				}
				add(kind, name, fmt.Errorf("未找到所选 MySQL 例程 %s", name))
			}
		}
	}
	for _, o := range selected {
		if o.err != nil {
			continue
		}
		var view source.GBase8aView
		if nativeMySQL {
			o.source, o.err = mysql.GBase8aObjectDDL(ctx, strings.ToUpper(o.ref.Kind), o.ref.Name)
		} else {
			view, o.err = source.ReadGBase8aView(ctx, m.reader, o.ref.Name)
			o.source = view.SQL
		}
		if o.err != nil {
			continue
		}
		targetRef := ObjectRef{Kind: o.ref.Kind, Name: m.objName(o.ref.Name)}
		exists, err := run.hasObject(ctx, targetRef)
		if err != nil {
			o.err = err
			continue
		}
		if exists {
			o.err = fmt.Errorf("目标对象 %s 已存在，保留原定义", targetRef.Name)
			continue
		}
		if nativeMySQL {
			o.ddl, o.err = compileGBase8aObject(o, run.reader.MigrationSchema(), run.writer.Schema(), targetRef.Name)
		} else {
			o.ddl, o.refs, o.err = compileGBase8aView(view, run.reader.DBType(), run.reader.MigrationSchema(), run.writer.Schema(), targetRef.Name, m.objName)
		}
		if o.err != nil {
			continue
		}
		for _, ref := range o.refs {
			if dep := lookup[key(ref)]; dep != nil {
				o.deps = append(o.deps, dep)
				continue
			}
			if !nativeMySQL {
				ref.Name = m.objName(ref.Name)
			}
			ok, err := run.hasObject(ctx, ref)
			if err != nil {
				o.err = err
				break
			}
			if !ok {
				o.err = fmt.Errorf("缺少依赖 %s，未选择该对象且目标库中不存在", ref.Name)
				break
			}
		}
	}
	// Only edges between selected objects participate in ordering. A missing
	// external dependency never expands the selection or creates a placeholder.
	seen := map[*gbase8aObject]bool{}
	var visit func(*gbase8aObject)
	visit = func(o *gbase8aObject) {
		if done, ok := seen[o]; ok {
			if !done {
				o.err = fmt.Errorf("对象 %s 存在循环依赖", o.ref.Name)
			}
			return
		}
		seen[o] = false
		for _, dep := range o.deps {
			visit(dep)
			if o.err == nil && dep.err != nil {
				o.err = fmt.Errorf("依赖 %s 预检未通过", dep.ref.Name)
			}
		}
		seen[o] = true
		if o.err != nil {
			run.issue(o.ref, "error", o.err.Error(), o.source)
		} else {
			run.preview.CanStart = true
			reason := "目标视图使用迁移账号作为定义者，请核对访问权限"
			if o.ref.Kind != "view" {
				reason = "目标例程使用 SQL SECURITY INVOKER，请核对调用者权限"
			}
			run.issue(o.ref, "warning", reason, o.source)
		}
		run.objects = append(run.objects, o)
	}
	for _, o := range selected {
		visit(o)
	}
	return nil
}

func (m *Migrator) runGBase8aObjects(ctx context.Context, run *gbase8aRun, report *MigrationReport) []ObjectResult {
	var views []ObjectResult
	for _, o := range run.objects {
		item := ObjectResult{Name: o.ref.Name, ObjectKind: o.ref.Kind, SourceDDL: o.source, DDL: o.ddl, TargetName: m.objName(o.ref.Name), TargetSchema: run.writer.Schema()}
		item.Stage = "preflight"
		if o.err == nil && !run.preview.CanStart {
			o.err = fmt.Errorf("%s", run.preview.FatalError)
		}
		for _, dep := range o.deps {
			if dep.err != nil && o.err == nil {
				item.Stage = "dependency"
				o.err = fmt.Errorf("依赖 %s 创建失败", dep.ref.Name)
			}
		}
		if o.err == nil {
			item.Stage = "create"
			m.log.DDL(o.ddl)
			o.err = run.writer.CreateTable(ctx, []dialect.Statement{{SQL: o.ddl}})
		}
		if o.err != nil {
			item.Error = o.err.Error()
			item = item.withDriverError(o.err)
		}
		m.recordGBase8a(pgFamilyCategory(report, o.ref.Kind), item)
		if o.ref.Kind == "view" {
			views = append(views, item)
		}
	}
	return views
}

// Use the MySQL parser for SQL bodies. Only relocate catalog identifiers,
// never matching text inside a string, an alias or a quoted identifier.
type gbase8aSQL struct {
	obj      *gbase8aObject
	src, dst string
	err      error
}

func (v *gbase8aSQL) Enter(node ast.Node) (ast.Node, bool) {
	var schema *ast.CIStr
	var dep ObjectRef
	switch n := node.(type) {
	case *ast.TableName:
		schema = &n.Schema
		dep = ObjectRef{Kind: "view", Name: n.Name.O}
	case *ast.ColumnName:
		schema = &n.Schema
	case *ast.FuncCallExpr:
		if n.Schema.O != "" {
			schema = &n.Schema
			dep = ObjectRef{Kind: "function", Name: n.FnName.O}
		} else {
			switch n.FnName.L {
			case "abs", "lower", "upper", "concat", "ifnull", "coalesce", "length", "round", "trim", "substring", "substr", "if", "nullif", "now", "year", "month", "day", "date", "char_length", "replace", "left", "right", "mod", "floor", "ceil", "current_date", "current_timestamp":
			default:
				schema = &n.Schema
				dep = ObjectRef{Kind: "function", Name: n.FnName.O}
			}
		}
	case *ast.CommonTableExpression, *ast.WindowFuncExpr, *ast.VariableExpr:
		v.err = fmt.Errorf("包含无法等价转换的公共表表达式、窗口函数或变量")
	case *ast.SelectStmt:
		if n.SelectIntoOpt != nil {
			v.err = fmt.Errorf("不支持 SELECT INTO")
		}
	}
	if schema != nil && schema.O != "" {
		if !strings.EqualFold(schema.O, v.src) {
			v.err = fmt.Errorf("引用了未映射的其他数据库 %s", schema.O)
		} else {
			*schema = ast.NewCIStr(v.dst)
		}
	}
	if dep.Name != "" && !slices.Contains(v.obj.refs, dep) {
		v.obj.refs = append(v.obj.refs, dep)
	}
	return node, v.err != nil
}
func (v *gbase8aSQL) Leave(n ast.Node) (ast.Node, bool) { return n, v.err == nil }

// SHOW CREATE prefixes a routine with the source account. Parse that
// specific header, and construct a fresh, qualified invoker-rights header.
var gbase8aRoutineHeader = regexp.MustCompile("(?is)^CREATE\\s+(?:DEFINER\\s*=\\s*`(?:``|[^`])*`@`(?:``|[^`])*`\\s+)?(FUNCTION|PROCEDURE)\\s+`((?:``|[^`])*)`\\s*")

func compileGBase8aObject(o *gbase8aObject, src, dst, name string) (string, error) {
	q := sqlsyntax.QuoteIdent
	qualified := q(dst) + "." + q(name)
	header := "CREATE VIEW " + qualified + " AS "
	body := o.source
	function := o.ref.Kind == "function"
	if o.ref.Kind != "view" {
		match := gbase8aRoutineHeader.FindStringSubmatch(o.source)
		if match == nil || !strings.EqualFold(match[1], o.ref.Kind) || !strings.EqualFold(strings.ReplaceAll(match[2], "``", "`"), o.ref.Name) {
			return "", fmt.Errorf("无法确认源例程名称或定义者")
		}
		signature, statement, err := gbase8aRoutineBody(o.source[len(match[0]):], function)
		if err != nil {
			return "", err
		}
		header = "CREATE " + strings.ToUpper(o.ref.Kind) + " " + qualified + signature + " SQL SECURITY INVOKER "
		body = statement
		if function {
			header += "RETURN "
			body = "SELECT " + statement
		}
	}
	stmt, err := parser.New().ParseOneStmt(body, "utf8mb4", "utf8mb4_bin")
	if err != nil {
		return "", fmt.Errorf("解析源 SQL: %w", err)
	}
	if o.ref.Kind == "view" {
		view, ok := stmt.(*ast.CreateViewStmt)
		if !ok || !strings.EqualFold(view.ViewName.Name.O, o.ref.Name) || len(view.Cols) != 0 || strings.HasSuffix(strings.ToUpper(strings.TrimSpace(body)), "CHECK OPTION") {
			return "", fmt.Errorf("无法等价转换视图名称、列清单或 CHECK OPTION")
		}
		stmt = view.Select
	}
	var node ast.Node = stmt
	switch n := stmt.(type) {
	case *ast.SelectStmt:
		if function {
			if len(n.Fields.Fields) != 1 || n.Fields.Fields[0].Expr == nil || n.From != nil || n.Where != nil {
				return "", fmt.Errorf("函数仅支持标量 RETURN 表达式")
			}
			node = n.Fields.Fields[0].Expr
		}
	case *ast.SetOprStmt:
		if function {
			return "", fmt.Errorf("函数不支持集合运算")
		}
	case *ast.InsertStmt:
		if o.ref.Kind != "procedure" || n.IsReplace || len(n.OnDuplicate) > 0 || n.IgnoreErr {
			return "", fmt.Errorf("仅存储过程支持普通 INSERT")
		}
	default:
		return "", fmt.Errorf("仅支持查询、标量函数及单条查询或插入的存储过程")
	}
	v := &gbase8aSQL{obj: o, src: src, dst: dst}
	if _, ok := node.Accept(v); !ok {
		return "", v.err
	}
	var b strings.Builder
	flags := format.DefaultRestoreFlags | format.RestoreStringWithoutCharset | format.RestoreStringEscapeBackslash | format.RestoreSpacesAroundBinaryOperation
	if err = node.Restore(format.NewRestoreCtx(flags, &b)); err != nil {
		return "", err
	}
	return header + b.String(), nil
}

func gbase8aRoutineBody(def string, fn bool) (string, string, error) {
	if strings.ContainsAny(def, "\\\"") || strings.Contains(def, "/*") || strings.Contains(def, "--") || strings.Contains(def, "||") {
		return "", "", fmt.Errorf("例程存在依赖 SQL 模式的转义、注释或运算符，需人工转换")
	}
	tokens, err := sqlsyntax.Lex(def)
	if err != nil {
		return "", "", err
	}
	var sig []string
	var i int
	for i = 0; i < len(tokens); i++ {
		t := tokens[i]
		if t.Is("return") || t.Is("begin") || t.Is("select") || t.Is("insert") {
			break
		}
		if t.Is("sql") && i+2 < len(tokens) && tokens[i+1].Is("security") && (tokens[i+2].Is("definer") || tokens[i+2].Is("invoker")) {
			i += 2
			continue
		}
		if t.Is(";") || t.Is("collate") || t.Is("json") || t.Is("unsigned") || t.Is("charset") || t.Is("prepare") || t.Is("execute") || t.Is("declare") || t.Is("set") || t.Is("call") {
			return "", "", fmt.Errorf("例程包含不支持的声明 %s", t.Text)
		}
		sig = append(sig, t.Text)
	}
	body := tokens[i:]
	if len(body) >= 3 && body[0].Is("begin") && body[len(body)-1].Is("end") && body[len(body)-2].Is(";") {
		body = body[1 : len(body)-2]
	}
	if len(sig) < 2 || sig[0] != "(" || len(body) == 0 || fn != body[0].Is("return") {
		return "", "", fmt.Errorf("仅支持单条 SQL 例程")
	}
	if fn {
		body = body[1:]
	}
	var parts []string
	for _, t := range body {
		if t.Is(";") {
			return "", "", fmt.Errorf("多语句例程需人工转换")
		}
		parts = append(parts, t.Text)
	}
	return strings.Join(sig, " "), strings.Join(parts, " "), nil
}
