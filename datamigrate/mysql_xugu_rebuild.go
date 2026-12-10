package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"

	xg "gitee.com/XuguDB/go-xugu-driver"
)

type xuguRebuildWriter interface {
	InspectXuguRebuild(context.Context) (target.XuguRebuildCatalog, error)
	SnapshotXuguRebuildView(context.Context, target.XuguRebuildObject) (target.XuguRebuildView, error)
	DropXuguRebuildView(context.Context, target.XuguRebuildView) error
	CreateXuguRebuildView(context.Context, target.XuguRebuildView, dialect.Statement) error
	RestoreXuguRebuildView(context.Context, target.XuguRebuildView) error
}

type xuguRebuildNode struct {
	object     target.XuguRebuildObject
	table      string
	view       xuguRebuildSourceView
	dependents []target.XuguRebuildDependency
	err        error
	checked    bool
	checking   bool
	backup     *xuguViewBackup
}

type xuguRebuildSourceView struct {
	name string
	ddl  dialect.Statement
	deps []string
}

type mysqlXuguRebuild struct {
	writer      xuguRebuildWriter
	catalog     target.XuguRebuildCatalog
	nodes       map[target.XuguRebuildObject]*xuguRebuildNode
	tables      map[string]*xuguRebuildNode
	views       map[string]*xuguViewBackup // source view name
	removed     []*xuguViewBackup          // actual or uncertain drops, in drop order
	foreignKeys []source.FKInfo
	fkErr       error
	fksRead     bool
}

func (s *mysqlXuguRebuild) key(name string) string {
	if s.catalog.FoldNames {
		return strings.ToLower(name)
	}
	return name
}

func (s *mysqlXuguRebuild) node(object target.XuguRebuildObject) *xuguRebuildNode {
	n := s.nodes[object]
	if n == nil {
		n = &xuguRebuildNode{object: object}
		s.nodes[object] = n
	}
	return n
}

func (s *mysqlXuguRebuild) inTarget(object target.XuguRebuildObject) bool {
	return s.key(object.Schema) == s.key(s.catalog.Schema)
}

func xuguObjectLabel(object target.XuguRebuildObject) string {
	if object.Schema != "" && object.Name != "" {
		return object.Schema + "." + object.Name
	}
	return fmt.Sprintf("目录对象（类型 %s，模式 ID %d，对象 ID %d）", object.Kind, object.SchemaID, object.ID)
}

func (m *Migrator) inspectXuguRebuild(ctx context.Context, w xuguRebuildWriter, tables []string) (target.XuguRebuildCatalog, error) {
	if m.isPGXugu() {
		scoped, ok := w.(interface {
			InspectXuguRebuildForTables(context.Context, []string) (target.XuguRebuildCatalog, error)
		})
		if !ok {
			return target.XuguRebuildCatalog{}, fmt.Errorf("虚谷目标缺少按表读取依赖的能力")
		}
		names := make([]string, len(tables))
		for i, table := range tables {
			names[i] = m.objName(table)
		}
		return scoped.InspectXuguRebuildForTables(ctx, names)
	}
	return w.InspectXuguRebuild(ctx)
}

func (m *Migrator) prepareMySQLXuguRebuild(ctx context.Context, tables []string, ddl map[string]string, report *MigrationReport) []string {
	w, ok := m.writer.(xuguRebuildWriter)
	if !ok || len(ddl) == 0 {
		return tables
	}
	catalog, err := m.inspectXuguRebuild(m.targetConstraintContext(ctx), w, tables)
	if err != nil {
		if m.stopMigrationTask(ctx, err) {
			return tables
		}
		if m.isPGXugu() {
			for _, name := range tables {
				m.reportMySQLXuguBlockedTable(report, name, ddl[name], fmt.Errorf("虚谷目标依赖目录读取失败: %w", err))
			}
		} else {
			m.log.Warnf("无法读取虚谷目标依赖目录，使用限制性删表：%v", err)
		}
		return tables
	}
	if !catalog.Complete {
		m.log.Warn("虚谷目标依赖目录的可见范围有限，将保留无法核实的目标依赖")
	}
	s := &mysqlXuguRebuild{
		writer: w, catalog: catalog, nodes: make(map[target.XuguRebuildObject]*xuguRebuildNode),
		tables: make(map[string]*xuguRebuildNode), views: make(map[string]*xuguViewBackup),
	}
	m.xuguRebuild = s

	selected := make(map[string]string, len(tables))
	for _, table := range tables {
		key := s.key(m.objName(table))
		if other, exists := selected[key]; exists {
			conflict := fmt.Errorf("虚谷目标表名冲突：%s 和 %s", other, table)
			m.reportMySQLXuguBlockedTable(report, other, ddl[other], conflict)
			m.reportMySQLXuguBlockedTable(report, table, ddl[table], conflict)
			continue
		}
		selected[key] = table
	}
	for _, object := range catalog.Objects {
		if !s.inTarget(object) {
			continue
		}
		if table := selected[s.key(object.Name)]; table != "" {
			if object.Kind == "view" {
				m.reportMySQLXuguBlockedTable(report, table, ddl[table], fmt.Errorf("与目标视图 %s 同名，保留已有视图", xuguObjectLabel(object)))
				continue
			}
			if object.Kind != "table" {
				continue
			}
			n := s.node(object)
			n.table = table
			if ddl[table] == "" || m.migrationTableBlocked(table) {
				n.err = fmt.Errorf("表 %s 未进入可执行的重建范围", table)
			}
			s.tables[table] = n
		}
	}
	views := m.xuguRebuildSourceViews(ctx, s, selected, ddl)
	for _, dep := range catalog.Dependencies {
		ref, child := s.node(dep.Referenced), s.node(dep.Dependent)
		if dep.Constraint != "" && (ref.table != "" || child.table != "") {
			// Dropping even the child alone would remove a target FK. An exact
			// replacement must be in Phase 3's scope on both ends.
			if !m.xuguRebuildsForeignKey(ctx, s, dep, child, ref) && child.table != "" && child.err == nil {
				child.err = fmt.Errorf("保留目标外键 %s：%s 引用 %s，未找到范围内可重建的定义", dep.Constraint, xuguObjectLabel(dep.Dependent), xuguObjectLabel(dep.Referenced))
			}
			if child == ref {
				continue // Let RESTRICT decide whether a self-reference blocks DROP.
			}
		}
		if child.object.Kind == "view" && s.inTarget(child.object) {
			child.view = views[s.key(child.object.Name)]
		}
		ref.dependents = append(ref.dependents, dep)
	}

	for _, table := range tables {
		if n := s.tables[table]; n != nil {
			if err := s.checkNode(ctx, n, m); err != nil {
				m.retainMySQLXuguViews(table, err)
			}
		}
	}
	// A blocked parent will keep its old table. Keep its selected children as
	// well when rebuilding them would delete an existing FK to that parent.
	for changed := true; changed; {
		changed = false
		for _, dep := range catalog.Dependencies {
			if dep.Constraint == "" {
				continue
			}
			ref, child := s.nodes[dep.Referenced], s.nodes[dep.Dependent]
			if ref.table != "" && ref.err != nil && child.table != "" && child.err == nil {
				child.err = fmt.Errorf("保留外键 %s，引用表 %s 无法重建：%w", dep.Constraint, xuguObjectLabel(ref.object), ref.err)
				m.retainMySQLXuguViews(child.table, child.err)
				changed = true
			}
		}
		for _, table := range tables {
			n := s.tables[table]
			if n != nil && n.err == nil {
				if err := s.checkRetainedDependents(n); err != nil {
					n.err = err
					m.retainMySQLXuguViews(table, err)
					changed = true
				}
			}
		}
	}

	order := make([]string, 0, len(tables))
	visited := make(map[string]bool, len(tables))
	var appendTable func(string)
	appendTable = func(table string) {
		if visited[table] {
			return
		}
		visited[table] = true
		if n := s.tables[table]; n != nil && n.err == nil {
			for _, dep := range n.dependents {
				if child := s.nodes[dep.Dependent]; child.table != "" {
					appendTable(child.table)
				}
			}
		}
		order = append(order, table)
	}
	for _, table := range tables {
		if n := s.tables[table]; n != nil && n.err != nil {
			m.reportMySQLXuguBlockedTable(report, table, ddl[table], n.err)
		}
		appendTable(table)
	}
	return order
}

func (m *Migrator) xuguRebuildSourceViews(ctx context.Context, s *mysqlXuguRebuild, selected, ddl map[string]string) map[string]xuguRebuildSourceView {
	candidates := map[string]xuguRebuildSourceView{}
	if m.isPGXugu() || m.cfg.Mode == "include" || len(m.cfg.ViewNames) != 0 {
		return candidates
	}
	var hasTargetView bool
	for _, dep := range s.catalog.Dependencies {
		if dep.Dependent.Kind == "view" && s.inTarget(dep.Dependent) {
			hasTargetView = true
			break
		}
	}
	if !hasTargetView {
		return candidates
	}
	views, err := m.readViews(ctx)
	if err != nil {
		if !m.stopMigrationTask(ctx, err) {
			m.log.Warnf("读取源视图失败，保留虚谷目标视图：%v", err)
		}
		return candidates
	}
	collisions := map[string]bool{}
	for _, view := range views {
		key := s.key(m.objName(view.ViewName))
		if old, found := candidates[key]; found && old.name != view.ViewName {
			collisions[key] = true
		}
		candidate := xuguRebuildSourceView{name: view.ViewName}
		deps, err := migrationViewDependencies(view.Definition, "mysql")
		if err == nil && selected[key] == "" && m.migrationObjectError(ObjectRef{Kind: "view", Name: view.ViewName}) == nil && !m.crossExcluded("view", "", view.ViewName) {
			prepared, err := m.preparedMigrationView(ctx, view)
			if m.stopMigrationTask(ctx, err) {
				return nil
			}
			if stmts := m.writer.Dialect().ViewStatements(s.catalog.Schema, prepared); err == nil && len(stmts) == 1 {
				candidate.ddl, candidate.deps = stmts[0], deps
			}
		}
		candidates[key] = candidate
	}
	for key := range collisions {
		candidates[key] = xuguRebuildSourceView{}
	}
	for changed := true; changed; {
		changed = false
		for key, view := range candidates {
			if view.ddl.SQL == "" {
				continue
			}
			for _, dep := range view.deps {
				dst := s.key(m.objName(dep))
				if candidates[dst].ddl.SQL == "" && ddl[selected[dst]] == "" {
					view.ddl = dialect.Statement{}
					candidates[key] = view
					changed = true
					break
				}
			}
		}
	}
	return candidates
}

func (s *mysqlXuguRebuild) checkNode(ctx context.Context, n *xuguRebuildNode, m *Migrator) error {
	if n.err != nil || n.checked {
		return n.err
	}
	if n.checking {
		return fmt.Errorf("目标对象 %s 存在循环依赖", xuguObjectLabel(n.object))
	}
	n.checking = true
	defer func() { n.checking, n.checked = false, true }()
	switch {
	case n.table != "":
	case n.view.name == "" || n.view.ddl.SQL == "":
		n.err = fmt.Errorf("目标对象 %s 未进入可重建范围", xuguObjectLabel(n.object))
	case !s.catalog.Complete || m.repairs == nil || m.cfg.RepairSink == nil:
		n.err = fmt.Errorf("目标视图 %s 的完整目录或持久化恢复记录不可用", xuguObjectLabel(n.object))
	}
	for _, dep := range n.dependents {
		if n.err != nil {
			break
		}
		if err := s.checkNode(ctx, s.nodes[dep.Dependent], m); err != nil {
			n.err = xuguRetainedDependency(dep, err)
		}
	}
	if n.err == nil && n.view.name != "" {
		snapshot, err := s.writer.SnapshotXuguRebuildView(ctx, n.object)
		if err != nil {
			m.stopMigrationTask(ctx, err)
			n.err = fmt.Errorf("保留目标视图 %s：%w", xuguObjectLabel(n.object), err)
		} else if _, err := snapshot.RebuildStatement(n.view.ddl); err != nil {
			n.err = fmt.Errorf("保留目标视图 %s：%w", xuguObjectLabel(n.object), err)
		} else if backup, err := newXuguViewBackup(snapshot, n.view.name); err != nil {
			n.err = fmt.Errorf("保留目标视图 %s：%w", xuguObjectLabel(n.object), err)
		} else {
			n.backup, s.views[n.view.name] = backup, backup
		}
	}
	if n.err != nil && n.view.name != "" {
		m.blockMigrationObject(ObjectRef{Kind: "view", Name: n.view.name}, n.err)
	}
	return n.err
}

func (s *mysqlXuguRebuild) checkRetainedDependents(n *xuguRebuildNode) error {
	for _, dep := range n.dependents {
		child := s.nodes[dep.Dependent]
		if child.err != nil {
			return xuguRetainedDependency(dep, child.err)
		}
		if child.backup != nil {
			if err := s.checkRetainedDependents(child); err != nil {
				return xuguRetainedDependency(dep, err)
			}
		}
	}
	return nil
}

func xuguRetainedDependency(dep target.XuguRebuildDependency, err error) error {
	if dep.Constraint != "" {
		return fmt.Errorf("目标外键 %s（%s → %s）阻塞重建：%w", dep.Constraint, xuguObjectLabel(dep.Dependent), xuguObjectLabel(dep.Referenced), err)
	}
	return fmt.Errorf("目标依赖 %s 阻塞重建：%w", xuguObjectLabel(dep.Dependent), err)
}

func (m *Migrator) reportMySQLXuguBlockedTable(report *MigrationReport, table, ddl string, err error) {
	if m.migrationTableBlocked(table) {
		return
	}
	m.blockMigrationTable(table, "dependency", err)
	m.retainMySQLXuguViews(table, err)
	report.Tables.Failed++
	report.Tables.Items = append(report.Tables.Items, ObjectResult{
		Name: table, Table: table, SourceName: table, TargetName: m.objName(table), TargetSchema: m.cfg.TargetSchema,
		Stage: "dependency", Error: err.Error(), DDL: ddl,
	})
	m.log.Warnf("跳过虚谷表 %s：%v", table, err)
}

func (m *Migrator) retainMySQLXuguViews(table string, cause error) {
	s := m.xuguRebuild
	if s == nil || s.tables[table] == nil {
		return
	}
	seen := map[*xuguRebuildNode]bool{}
	var visit func(*xuguRebuildNode)
	visit = func(n *xuguRebuildNode) {
		if seen[n] {
			return
		}
		seen[n] = true
		for _, dep := range n.dependents {
			child := s.nodes[dep.Dependent]
			if child.object.Kind != "view" {
				continue
			}
			if child.view.name != "" {
				ref := ObjectRef{Kind: "view", Name: child.view.name}
				if child.err == nil {
					child.err = fmt.Errorf("目标视图 %s 依赖未完成重建的表 %s：%w", xuguObjectLabel(child.object), table, cause)
				}
				if m.migrationObjectError(ref) == nil {
					m.blockMigrationObject(ref, child.err)
				}
			}
			visit(child)
		}
	}
	visit(s.tables[table])
}

func (m *Migrator) xuguRebuildsForeignKey(ctx context.Context, s *mysqlXuguRebuild, dep target.XuguRebuildDependency, child, parent *xuguRebuildNode) bool {
	if child.table == "" || parent.table == "" || len(dep.Columns) == 0 || len(dep.RefColumns) != len(dep.Columns) {
		return false
	}
	if !s.fksRead {
		s.foreignKeys, s.fkErr = m.sourceForeignKeys(ctx)
		s.fksRead = true
		if m.stopMigrationTask(ctx, s.fkErr) {
			return false
		}
	}
	for _, fk := range s.foreignKeys {
		if fk.TableName != child.table || fk.RefTable != parent.table || s.key(m.objName(fk.ConstraintName)) != s.key(dep.Constraint) ||
			fk.Unsupported != "" || m.crossExcluded("foreign_key", fk.TableName, fk.ConstraintName) ||
			(fk.RefSchema != "" && fk.RefSchema != m.dmSourceSchema) {
			continue
		}
		mapped := m.mappedMigrationForeignKey(fk)
		sameName := func(a, b string) bool { return s.key(a) == s.key(b) }
		if !slices.EqualFunc(dep.Columns, mapped.Columns, sameName) || !slices.EqualFunc(dep.RefColumns, mapped.RefColumns, sameName) {
			continue
		}
		return len(m.migrationForeignKeyStatements(mapped)) > 0
	}
	return false
}

func (m *Migrator) migrationForeignKeys(ctx context.Context) ([]source.FKInfo, error) {
	if s := m.xuguRebuild; s != nil && s.fksRead {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return cloneMySQLForeignKeys(s.foreignKeys), s.fkErr
	}
	return m.sourceForeignKeys(ctx)
}

func (m *Migrator) mappedMigrationForeignKey(fk source.FKInfo) source.FKInfo {
	mapped := fk
	mapped.TableName, mapped.RefTable, mapped.ConstraintName = m.objName(fk.TableName), m.objName(fk.RefTable), m.objName(fk.ConstraintName)
	mapped.Columns = make([]string, len(fk.Columns))
	for i, column := range fk.Columns {
		mapped.Columns[i] = m.targetColumn(fk.TableName, column)
	}
	mapped.RefColumns = make([]string, len(fk.RefColumns))
	for i, column := range fk.RefColumns {
		mapped.RefColumns[i] = m.targetColumn(fk.RefTable, column)
	}
	return mapped
}

func (m *Migrator) explainMySQLXuguDropFailure(ctx context.Context, table string, err error) error {
	if m.cfg.skipTargetConstraintChecks() {
		return err
	}
	w, ok := m.writer.(xuguRebuildWriter)
	var server *xg.ServerError
	if !ok || !errors.As(err, &server) || server.Code != "E5025" || ctx.Err() != nil {
		return err
	}
	catalog, inspectErr := m.inspectXuguRebuild(ctx, w, []string{table})
	if inspectErr != nil {
		m.stopMigrationTask(ctx, inspectErr)
		return fmt.Errorf("%w；无法重新读取目标依赖：%v", err, inspectErr)
	}
	key := (&mysqlXuguRebuild{catalog: catalog}).key
	var names []string
	for _, dep := range catalog.Dependencies {
		if dep.Referenced.Kind == "table" && key(dep.Referenced.Schema) == key(catalog.Schema) && key(dep.Referenced.Name) == key(m.objName(table)) {
			name := xuguObjectLabel(dep.Dependent)
			if dep.Constraint != "" {
				name += " 的外键 " + dep.Constraint
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("%w；当前目标目录未识别出具体阻塞对象，已保留旧表", err)
	}
	slices.Sort(names)
	return fmt.Errorf("%w；目标阻塞对象：%s", err, strings.Join(slices.Compact(names), "、"))
}
