package datamigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
)

type nativeMySQLView struct {
	name, target, definition, ddl string
	refs                          []string
	err                           error
	visiting                      bool
	id                            string
}

func (m *Migrator) readNativeView(ctx context.Context, v *nativeMySQLView) error {
	n := m.mysqlNative
	if n.to.fold == 1 && v.target != strings.ToLower(v.target) {
		return fmt.Errorf("目标 lower_case_table_names=1 无法保留视图名 %s，请确认后启用名称转小写", v.target)
	}
	_, _, _, err := nativeTableMetadata(ctx, n.dst, n.to.schema, v.target)
	if err == nil {
		return fmt.Errorf("目标同名对象 %s 已存在，已保留", v.target)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var check, security string
	err = n.src.QueryRowContext(ctx, `SELECT COALESCE(VIEW_DEFINITION, ''), CHECK_OPTION, SECURITY_TYPE
		FROM information_schema.VIEWS WHERE TABLE_SCHEMA=? AND TABLE_NAME=?`, n.from.schema, v.name).Scan(&v.definition, &check, &security)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("源视图 %s 不存在或不可见", v.name)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(v.definition) == "" {
		return fmt.Errorf("无法读取源视图 %s 定义，请检查 SHOW VIEW 权限", v.name)
	}
	prepared, err := m.prepareMySQLView(ctx, source.ViewInfo{ViewName: v.name, Definition: v.definition})
	if err != nil {
		return err
	}
	v.refs, err = migrationViewDependencies(v.definition, "mysql")
	if err != nil {
		return err
	}
	// Omit the original DEFINER account. MySQL uses the executing account
	// while retaining the view's original SQL SECURITY and CHECK OPTION.
	if security != "INVOKER" && security != "DEFINER" {
		return fmt.Errorf("不支持的 SQL SECURITY %s", security)
	}
	v.ddl = "CREATE SQL SECURITY " + security + " VIEW " + nativeQualified(n.to.schema, v.target) + " AS " + prepared.Definition
	switch check {
	case "NONE":
	case "LOCAL", "CASCADED":
		v.ddl += " WITH " + check + " CHECK OPTION"
	default:
		return fmt.Errorf("不支持的 CHECK OPTION %s", check)
	}
	return nil
}

func (m *Migrator) planNativeViews(ctx context.Context, p *PartitionPreflight) *PartitionPreflight {
	n := m.mysqlNative
	key := func(name string, fold int) string {
		if fold != 0 {
			return strings.ToLower(name)
		}
		return name
	}
	selected := map[string]*nativeMySQLView{}
	targets := map[string]int{}
	var views []*nativeMySQLView
	for _, name := range m.cfg.ViewNames {
		if m.crossExcluded("view", "", name) {
			continue
		}
		sourceKey := key(name, n.from.fold)
		if selected[sourceKey] != nil {
			continue
		}
		v := &nativeMySQLView{name: name, target: m.objName(name)}
		views = append(views, v)
		selected[sourceKey] = v
		targets[key(v.target, n.to.fold)]++
	}
	if len(views) == 0 {
		p.FatalError = "所选范围没有可迁移的源视图"
		p.Ready = false
		p.CanStart = false
		return p
	}

	// Resolve only explicitly selected views. Other relations must already
	// exist in the destination. No dependency implicitly expands the scope.
	existing := map[string]bool{}
	var plan func(*nativeMySQLView) error
	plan = func(v *nativeMySQLView) (err error) {
		if v.id != "" || v.err != nil {
			return v.err
		}
		if v.visiting {
			return fmt.Errorf("视图 %s 存在循环依赖", v.name)
		}
		v.visiting = true
		defer func() {
			v.visiting = false
			v.err = err
		}()
		if targets[key(v.target, n.to.fold)] > 1 {
			return fmt.Errorf("映射到目标视图 %s 的源名称冲突", v.target)
		}
		if err := m.readNativeView(ctx, v); err != nil {
			return err
		}
		var deps []string
		for _, ref := range v.refs {
			if other := selected[key(ref, n.from.fold)]; other != nil {
				if err := plan(other); err != nil {
					if isMigrationTaskError(err) {
						return err
					}
					return fmt.Errorf("依赖视图 %s 未通过预检", ref)
				}
				deps = append(deps, other.id)
				continue
			}
			name := m.objName(ref)
			if existing[name] {
				continue
			}
			if _, _, _, err := nativeTableMetadata(ctx, n.dst, n.to.schema, name); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("目标缺少依赖对象 %s，请先迁移该对象或同时选择依赖视图", name)
				}
				return err
			}
			existing[name] = true
		}
		o := n.object("view", "view", "", v.name, v.target, v.definition, dialect.Statement{SQL: v.ddl})
		o.Dependencies = append(o.Dependencies, deps...)
		v.id = o.ID
		return nil
	}
	for _, v := range views {
		plan(v)
		if ctx.Err() != nil || v.err != nil && isMigrationTaskError(v.err) {
			if ctx.Err() != nil {
				v.err = ctx.Err()
			}
			p.FatalError = v.err.Error()
			p.Ready = false
			p.CanStart = false
			return p
		}
		if v.err != nil {
			p.Issues = append(p.Issues, CompatibilityIssue{Object: ObjectRef{Kind: "view", Name: v.name}, Severity: "error", Reason: v.err.Error(), Definition: v.definition})
		}
	}
	p.Ready = len(n.objects) == len(views)
	p.CanStart = len(n.objects) > 0
	return p
}

// The synchronous view endpoint returns successful DDL in addition to errors.
// The durable report only lists failures, and a repeated selection may have
// been coalesced by the source server's identifier rules.
func (m *Migrator) nativeViewResults(report MigrationReport, results []ObjectResult) []ObjectResult {
	planned := map[string]repair.Object{}
	if report.RepairManifest != nil {
		for _, o := range report.RepairManifest.Objects {
			if o.Kind == "view" && o.Status == "succeeded" {
				planned[o.SourceName] = o
			}
		}
	} else if n := m.mysqlNative; n != nil {
		for _, o := range n.objects {
			if o.Kind == "view" && n.failed[o.ID] == nil {
				planned[o.SourceName] = o.Object
			}
		}
	}
	if len(planned) != report.Views.Success {
		return results
	}
	for _, name := range m.cfg.ViewNames {
		o, ok := planned[name]
		if !ok {
			continue
		}
		results = append(results, ObjectResult{ObjectKind: "view", Name: o.TargetName, SourceName: o.SourceName, TargetName: o.TargetName, TargetSchema: o.Schema, SourceDDL: o.SourceDDL, DDL: o.DDL})
		delete(planned, name)
	}
	return results
}
