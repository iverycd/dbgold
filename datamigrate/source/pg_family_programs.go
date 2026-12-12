package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/pgfamily"
	"github.com/lib/pq"
)

const pgFamilySignature = "p.proname::text||'('||oidvectortypes(p.proargtypes)||')'"
const pgLegacyRoutineKind = "'?'::text"

// Catalog membership is authoritative. Extension members must be installed
// through the extension and never recreated from its implementation details.
func (r *PostgresReader) pgFamilyStandalone(catalog, oid string) string {
	return "NOT EXISTS (SELECT 1 FROM " + r.qcat("pg_depend") + " x WHERE x.classid='" + r.qcat(catalog) + "'::regclass AND x.objid=" + oid + " AND x.deptype='e')"
}

func (r *PostgresReader) pgFamilyRoutineKind() (string, string, error) {
	fields := r.profile.Fields
	kind := "'f'::text"
	filter := "n.nspname=$1 AND " + r.pgFamilyStandalone("pg_proc", "p.oid")
	if fields["pg_proc.prokind"] {
		kind = "p.prokind::text"
		filter += " AND p.prokind IN ('f','p')"
	} else if !fields["pg_proc.proisagg"] {
		return "", "", fmt.Errorf("源库 %s 缺少可识别的函数和过程类型标记", r.profile.Product)
	} else if r.profile.Product != "postgres" {
		// A fork with the pre-PG11 flags can still implement procedures.
		kind = pgLegacyRoutineKind
	}
	for _, flag := range []string{"proisagg", "proiswindow"} {
		if fields["pg_proc."+flag] {
			filter += " AND NOT p." + flag
		}
	}
	if fields["pg_proc.propackageid"] {
		filter += " AND COALESCE(p.propackageid,0)=0"
	}
	return kind, filter, nil
}

func (r *PostgresReader) ListPGFamilyRoutines(ctx context.Context, kinds ...string) ([]string, error) {
	kind, filter, err := r.pgFamilyRoutineKind()
	if err != nil {
		return nil, err
	}
	f, p := len(kinds) == 0, len(kinds) == 0
	for _, name := range kinds {
		switch name {
		case "function", "functions":
			f = true
		case "procedure", "procedures":
			p = true
		default:
			return nil, fmt.Errorf("未知的 PG 例程类型 %q", name)
		}
	}
	if kind == pgLegacyRoutineKind {
		query := "SELECT " + pgFamilySignature + ",pg_get_functiondef(p.oid) FROM " + r.qcat("pg_proc") + " p JOIN " + r.qcat("pg_namespace") + " n ON n.oid=p.pronamespace WHERE " + filter + " ORDER BY p.proname,p.oid"
		rows, err := r.db.QueryContext(ctx, query, r.schema)
		if err != nil {
			return nil, fmt.Errorf("旧版 PG 目录缺少 prokind，读取例程类型失败: %w", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var sig, def string
			if err := rows.Scan(&sig, &def); err != nil {
				return nil, err
			}
			k, err := pgfamily.RoutineKind(def)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", sig, err)
			}
			if k == "p" && p || k == "f" && f {
				out = append(out, sig)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}
	if !p {
		filter += " AND " + kind + "='f'"
	}
	if !f {
		filter += " AND " + kind + "='p'"
	}
	query := "SELECT " + pgFamilySignature + " FROM " + r.qcat("pg_proc") + " p JOIN " + r.qcat("pg_namespace") + " n ON n.oid=p.pronamespace WHERE " + filter + " ORDER BY p.proname,p.oid"
	return scanRoutineNames(r.db.QueryContext(ctx, query, r.schema))
}

type pgProgramPlan struct {
	opt                       pgfamily.ProgramOptions
	objects                   []pgfamily.Program
	views, triggers, routines []int64
	triggerFuncs              []int64
	before                    map[int64][]string
}

func pgProgramID(prefix string, id int64) string { return prefix + ":" + strconv.FormatInt(id, 10) }

func (r *PostgresReader) ReadPGFamilyPrograms(ctx context.Context, opt pgfamily.ProgramOptions) ([]pgfamily.Program, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	plan := pgProgramPlan{opt: opt, before: map[int64][]string{}}
	if opt.TargetSchema == "" {
		return nil, fmt.Errorf("PG 可编程对象缺少目标 Schema")
	}
	// Missing permissions on optional catalogs should not cancel independent
	// tables or other object categories. Connection and task failures still do.
	addFailure := func(kind, name string, err error) error {
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if failure.IsTaskError(err) {
			return err
		}
		object := pgfamily.Program{ID: "catalog:" + kind + ":" + name, Kind: kind, Name: name, TargetName: name, Reason: err.Error()}
		if kind == "function" || kind == "procedure" {
			for _, names := range plan.before {
				object.RequiredByTables = append(object.RequiredByTables, names...)
			}
			slices.Sort(object.RequiredByTables)
			object.RequiredByTables = slices.Compact(object.RequiredByTables)
		}
		plan.objects = append(plan.objects, object)
		return nil
	}
	if opt.Views == nil || len(opt.Views) > 0 {
		if err := addFailure("view", "视图元数据", r.pgFamilyViews(ctx, &plan)); err != nil {
			return nil, err
		}
	}
	tableScope := opt.Tables == nil || len(opt.Tables) > 0
	if opt.Triggers && tableScope {
		if err := addFailure("trigger", "触发器元数据", r.pgFamilyTriggers(ctx, &plan)); err != nil {
			return nil, err
		}
	}
	requested := (opt.Functions || opt.Procedures) && (opt.Routines == nil || len(opt.Routines) > 0)
	if requested && opt.Routines == nil && tableScope {
		if err := addFailure("function", "建表依赖的例程", r.pgFamilyTableFunctions(ctx, &plan)); err != nil {
			return nil, err
		}
	}
	if requested && (!opt.Scoped || opt.Routines != nil || len(plan.before) > 0) || len(plan.triggerFuncs) > 0 {
		kind := "function"
		if !opt.Functions && opt.Procedures {
			kind = "procedure"
		}
		if err := addFailure(kind, "例程元数据", r.pgFamilyRoutines(ctx, &plan)); err != nil {
			return nil, err
		}
	}
	if len(plan.views)+len(plan.routines)+len(plan.triggers) > 0 {
		if err := r.pgFamilyProgramDependencies(ctx, &plan); err != nil {
			if ctx.Err() != nil || failure.IsTaskError(err) {
				return nil, err
			}
			for i := range plan.objects {
				p := &plan.objects[i]
				if p.Reason == "" {
					p.Reason = fmt.Sprintf("读取 PG 对象依赖失败: %v", err)
				}
			}
		}
	}
	pgfamily.BindRoutineReferences(plan.objects, r.schema)
	return pgfamily.Order(plan.objects), nil
}

func (r *PostgresReader) pgFamilyViews(ctx context.Context, plan *pgProgramPlan) error {
	o := plan.opt
	options := r.field("pg_class", "reloptions", "c", "NULL::text[]")
	query := "SELECT c.oid,c.relname,pg_get_viewdef(c.oid,false)," + options + " FROM " + r.qcat("pg_class") + " c JOIN " + r.qcat("pg_namespace") + " n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind='v' AND " + r.pgFamilyStandalone("pg_class", "c.oid") + " ORDER BY c.relname"
	query, args := r.pgTableMetadataQuery(query, "c.relname", o.Views)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id int64
		var name string
		var def sql.NullString
		var settings pq.StringArray
		if err := rows.Scan(&id, &name, &def, &settings); err != nil {
			return err
		}
		found[name] = true
		p := pgfamily.Program{ID: pgProgramID("view", id), Kind: "view", Name: name, TargetName: o.Target(name), Definition: def.String}
		p.SQL, err = o.ViewSQL(r.schema, name, p.Definition, settings)
		if err != nil {
			p.Reason = err.Error()
		}
		plan.views = append(plan.views, id)
		plan.objects = append(plan.objects, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range o.Views {
		if !found[name] {
			plan.objects = append(plan.objects, pgfamily.Program{Kind: "view", ID: "missing:view:" + name, Name: name, TargetName: o.Target(name), Reason: "所选视图不存在、不可读取或属于扩展"})
		}
	}
	return nil
}

func (r *PostgresReader) pgFamilyTriggers(ctx context.Context, plan *pgProgramPlan) error {
	o := plan.opt
	q := "SELECT g.oid,t.relname,g.tgname,pg_get_triggerdef(g.oid),g.tgenabled,g.tgfoid,f.proname,fn.nspname FROM " + r.qcat("pg_trigger") + " g JOIN " + r.qcat("pg_class") + " t ON t.oid=g.tgrelid JOIN " + r.qcat("pg_namespace") + " n ON n.oid=t.relnamespace JOIN " + r.qcat("pg_proc") + " f ON f.oid=g.tgfoid JOIN " + r.qcat("pg_namespace") + " fn ON fn.oid=f.pronamespace WHERE n.nspname=$1 AND t.relkind IN ('r','p') AND NOT g.tgisinternal AND " + r.pgFamilyStandalone("pg_trigger", "g.oid")
	if r.profile.Fields["pg_trigger.tgparentid"] {
		q += " AND g.tgparentid=0"
	}
	query, args := r.pgTableMetadataQuery(q+" ORDER BY t.relname,g.tgname", "t.relname", o.Tables)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, funID int64
		var table, name, state, fun, schema string
		var def sql.NullString
		if err := rows.Scan(&id, &table, &name, &def, &state, &funID, &fun, &schema); err != nil {
			return err
		}
		p := pgfamily.Program{ID: pgProgramID("trigger", id), Kind: "trigger", Name: name, Table: table, TargetName: o.Target(name), Definition: def.String, DependsOnTables: []string{table}}
		if schema != r.schema {
			p.Reason = "触发器函数位于其他 Schema " + schema
		} else {
			p.SQL, err = o.TriggerSQL(r.schema, table, name, fun, p.Definition, state)
			if err != nil {
				p.Reason = err.Error()
			} else {
				p.Dependencies = []string{pgProgramID("routine", funID)}
				plan.triggerFuncs = append(plan.triggerFuncs, funID)
			}
		}
		plan.triggers = append(plan.triggers, id)
		plan.objects = append(plan.objects, p)
	}
	return rows.Err()
}

// A table can depend on a routine through DEFAULT, a generated column, a
// constraint or an expression/partial index. Resolve those dependencies by OID.
func (r *PostgresReader) pgFamilyTableFunctions(ctx context.Context, plan *pgProgramPlan) error {
	class, ns, proc, attr, con, idx, dep := r.qcat("pg_class"), r.qcat("pg_namespace"), r.qcat("pg_proc"), r.qcat("pg_attrdef"), r.qcat("pg_constraint"), r.qcat("pg_index"), r.qcat("pg_depend")
	selection, args := r.pgTableMetadataQuery("SELECT t.oid,t.relname FROM "+class+" t JOIN "+ns+" n ON n.oid=t.relnamespace WHERE n.nspname=$1 AND t.relkind IN ('r','p')", "t.relname", plan.opt.Tables)
	q := "WITH selected AS (" + selection + "), bindings AS (" +
		"SELECT '" + attr + "'::regclass AS classid,a.oid AS objid,s.relname FROM " + attr + " a JOIN selected s ON a.adrelid=s.oid UNION ALL " +
		"SELECT '" + con + "'::regclass,c.oid,s.relname FROM " + con + " c JOIN selected s ON c.conrelid=s.oid UNION ALL " +
		"SELECT '" + class + "'::regclass,i.indexrelid,s.relname FROM " + idx + " i JOIN selected s ON i.indrelid=s.oid) " +
		"SELECT DISTINCT d.refobjid,b.relname FROM bindings b JOIN " + dep + " d ON d.classid=b.classid AND d.objid=b.objid JOIN " + proc + " p ON p.oid=d.refobjid JOIN " + ns + " n ON n.oid=p.pronamespace WHERE d.refclassid='" + proc + "'::regclass AND n.nspname=$1 AND " + r.pgFamilyStandalone("pg_proc", "p.oid") + " ORDER BY d.refobjid,b.relname"
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var table string
		if err := rows.Scan(&id, &table); err != nil {
			return err
		}
		plan.before[id] = append(plan.before[id], table)
	}
	return rows.Err()
}

func (r *PostgresReader) pgFamilyRoutines(ctx context.Context, plan *pgProgramPlan) error {
	o := plan.opt
	kind, filter, err := r.pgFamilyRoutineKind()
	if err != nil {
		return err
	}
	proc, ns, dep := r.qcat("pg_proc"), r.qcat("pg_namespace"), r.qcat("pg_depend")
	args := []any{r.schema}
	var choices []string
	if o.Functions || o.Procedures {
		sel := "true"
		if !o.Functions && kind != pgLegacyRoutineKind {
			sel = kind + "='p'"
		}
		if !o.Procedures && kind != pgLegacyRoutineKind {
			sel = kind + "='f'"
		}
		if o.Routines != nil {
			args = append(args, pq.Array(o.Routines))
			sel += " AND " + pgFamilySignature + "=ANY($2::text[])"
		} else if o.Scoped {
			sel = "false"
		}
		choices = append(choices, "("+sel+")")
	}
	needed := slices.Clone(plan.triggerFuncs)
	for id := range plan.before {
		needed = append(needed, id)
	}
	if len(needed) > 0 {
		slices.Sort(needed)
		args = append(args, pq.Array(slices.Compact(needed)))
		choices = append(choices, fmt.Sprintf("p.oid=ANY($%d::oid[])", len(args)))
	}
	if len(choices) == 0 || len(choices) == 1 && choices[0] == "(false)" {
		return nil
	}
	base := " FROM " + proc + " p JOIN " + ns + " n ON n.oid=p.pronamespace WHERE " + filter
	roots := "SELECT p.oid" + base + " AND (" + strings.Join(choices, " OR ") + ")"
	if len(needed) > 0 {
		roots += " UNION SELECT d.refobjid FROM wanted w JOIN " + dep + " d ON d.objid=w.oid WHERE d.classid='" + proc + "'::regclass AND d.refclassid='" + proc + "'::regclass AND d.deptype='n'"
	}
	query := "WITH RECURSIVE wanted(oid) AS (" + roots + ") SELECT p.oid,p.proname,oidvectortypes(p.proargtypes)," + kind + ",pg_get_functiondef(p.oid)" + base + " AND p.oid IN (SELECT oid FROM wanted) ORDER BY p.proname,p.oid"
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id int64
		var name, params, k string
		var def sql.NullString
		if err := rows.Scan(&id, &name, &params, &k, &def); err != nil {
			return err
		}
		sig := name + "(" + params + ")"
		var kindErr error
		if k == "?" {
			k, kindErr = pgfamily.RoutineKind(def.String)
			if (k == "p" && !o.Procedures || k == "f" && !o.Functions) && !slices.Contains(needed, id) {
				continue
			}
		}
		found[sig] = true
		p := pgfamily.Program{ID: pgProgramID("routine", id), Kind: "function", Name: sig, TargetName: o.Target(name) + "(" + params + ")", Definition: def.String, BeforeTables: len(plan.before[id]) > 0, RequiredByTables: plan.before[id]}
		if k == "p" {
			p.Kind = "procedure"
		}
		err = kindErr
		if err == nil {
			p.SQL, err = o.RoutineSQL(r.schema, p.Kind, name, p.Definition)
		}
		if err == nil {
			p.TargetName, p.OwnerSQL, err = o.RoutineOwner(r.schema, p.Kind, name, params)
		}
		if err != nil {
			p.Reason = err.Error()
		}
		plan.routines = append(plan.routines, id)
		plan.objects = append(plan.objects, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range o.Routines {
		if !found[name] {
			kind := "function"
			if !o.Functions {
				kind = "procedure"
			}
			plan.objects = append(plan.objects, pgfamily.Program{Kind: kind, ID: "missing:routine:" + name, Name: name, TargetName: name, Reason: "所选例程签名不存在、不可读取或属于扩展"})
		}
	}
	return nil
}

// The rewrite rule owns a view's dependencies. A trigger owns its tgfoid
// directly, and pg_proc stores parsed SQL bodies and argument dependencies.
func (r *PostgresReader) pgFamilyProgramDependencies(ctx context.Context, plan *pgProgramPlan) error {
	proc, rew, trg, dep, rel, ns := r.qcat("pg_proc"), r.qcat("pg_rewrite"), r.qcat("pg_trigger"), r.qcat("pg_depend"), r.qcat("pg_class"), r.qcat("pg_namespace")
	var parts []string
	var args []any
	selected := func(sql string, ids []int64) {
		if len(ids) == 0 {
			return
		}
		args = append(args, pq.Array(ids))
		parts = append(parts, sql+fmt.Sprintf("=ANY($%d::oid[])", len(args)))
	}
	selected("SELECT 'view:'||r.ev_class::text AS id, '"+rew+"'::regclass AS classid,r.oid FROM "+rew+" r WHERE r.rulename='_RETURN' AND r.ev_class", plan.views)
	selected("SELECT 'routine:'||p.oid::text AS id,'"+proc+"'::regclass AS classid,p.oid FROM "+proc+" p WHERE p.oid", plan.routines)
	selected("SELECT 'trigger:'||g.oid::text AS id,'"+trg+"'::regclass AS classid,g.oid FROM "+trg+" g WHERE g.oid", plan.triggers)
	args = append(args, r.schema)
	q := "WITH selected AS (" + strings.Join(parts, " UNION ALL ") + ") " +
		"SELECT DISTINCT s.id,d.refobjid,COALESCE(t.relkind::text,'routine'),COALESCE(t.relname::text,'') FROM selected s JOIN " + dep + " d ON d.classid=s.classid AND d.objid=s.oid " +
		"LEFT JOIN " + rel + " t ON d.refclassid='" + rel + "'::regclass AND t.oid=d.refobjid LEFT JOIN " + ns + " n ON n.oid=t.relnamespace " +
		"WHERE d.refclassid='" + proc + "'::regclass OR n.nspname=$" + strconv.Itoa(len(args)) + " ORDER BY 1,2"
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	objects := map[string]*pgfamily.Program{}
	for i := range plan.objects {
		p := &plan.objects[i]
		objects[p.ID] = p
	}
	for _, p := range objects {
		if p.Kind == "trigger" && len(p.Dependencies) > 0 && objects[p.Dependencies[0]] == nil {
			p.Reason = "触发器函数不可读取或属于扩展，需人工核对"
		}
	}
	for rows.Next() {
		var id, k, name string
		var ref int64
		if err := rows.Scan(&id, &ref, &k, &name); err != nil {
			return err
		}
		p := objects[id]
		if p == nil {
			continue
		}
		switch k {
		case "r", "p", "f":
			if !slices.Contains(p.DependsOnTables, name) {
				p.DependsOnTables = append(p.DependsOnTables, name)
			}
		case "v", "routine":
			if k == "v" {
				k = "view"
			}
			other := pgProgramID(k, ref)
			if other != id && objects[other] != nil && !slices.Contains(p.Dependencies, other) {
				p.Dependencies = append(p.Dependencies, other)
			}
		}
	}
	return rows.Err()
}
