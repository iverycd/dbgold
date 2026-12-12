package datamigrate

import (
	"context"
	"fmt"
	"slices"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
)

func (m *Migrator) isPGXugu() bool {
	return m.cfg.TargetDBType == "xugu" && source.IsPGFamily(m.reader.DBType())
}

func (m *Migrator) isXuguMigration() bool { return m.isMySQLXugu() || m.isPGXugu() }

// Bind one scoped source snapshot before compiling ordinary and partition DDL.
// Rows, sequence state and numeric ranges are read only for eligible roots.
func (m *Migrator) preparePGXuguTables(ctx context.Context, p *PartitionPreflight) error {
	s := m.partitionState
	tables := make([]string, 0, len(p.Tables))
	for _, t := range p.Tables {
		if !s.blocked[t.SourceTable] {
			tables = append(tables, t.SourceTable)
		}
	}
	if len(tables) == 0 {
		return nil
	}
	snap, err := m.loadPGXuguSnapshot(ctx, tables, []string{})
	if err != nil {
		return err
	}
	s.pgSnapshot = snap
	s.pgXuguTables = make(map[string]*source.PGTable, len(snap.Tables))
	for i := range snap.Tables {
		t := &snap.Tables[i]
		name := t.Info.TableName
		entry := s.tables[name]
		if entry == nil || s.blocked[name] {
			continue
		}
		s.pgXuguTables[name] = t
		t.Info.Partition = source.ClonePartitionSpec(entry.Source)
		if len(t.Info.Columns) == 0 || len(t.Unsupported) > 0 && t.Unsupported[0].Kind == "metadata" {
			reason := "源表缺少列元数据"
			if len(t.Unsupported) > 0 {
				reason = t.Unsupported[0].Reason
			}
			m.blockPartitionTable(entry, fmt.Errorf("%s", reason))
			continue
		}
		if m.cfg.objectMode() {
			continue
		}
		if m.cfg.Content != "data_only" {
			// Reject keys without an equivalent target definition before dropping the table.
			for _, idx := range t.Indexes {
				if idx.Unsupported != "" && (idx.IsPrimary || idx.IsUnique) {
					m.blockPGXuguDefinition(entry, idx.IndexName, idx.Unsupported, idx.Definition)
					break
				}
			}
			if s.blocked[name] {
				continue
			}
			for _, fk := range t.ForeignKeys {
				if fk.Unsupported != "" {
					def := ""
					if fk.PG != nil {
						def = fk.PG.Definition
					}
					m.blockPGXuguDefinition(entry, fk.ConstraintName, fk.Unsupported, def)
					break
				}
			}
			if s.blocked[name] {
				continue
			}
			for _, check := range t.Checks {
				if _, err := dialect.PGXuguCheckStatement(m.cfg.TargetSchema, entry.TargetTable, check, t.Info.Columns, m.objName); err != nil {
					m.blockPGXuguDefinition(entry, check.Name, err.Error(), check.Definition)
					break
				}
			}
			if s.blocked[name] {
				continue
			}
		}
		warnings, err := m.preparePGXuguSourceTable(ctx, t)
		if err != nil {
			if ctx.Err() != nil || m.stopMigrationTask(ctx, err) {
				return err
			}
			m.blockPartitionTable(entry, err)
			continue
		}
		for _, warning := range warnings {
			p.Issues = append(p.Issues, CompatibilityIssue{Object: tableRef(name), Severity: "warning", Reason: warning})
		}
	}
	for _, name := range tables {
		if s.pgXuguTables[name] == nil {
			m.blockPartitionTable(s.tables[name], fmt.Errorf("所选 PG 表 %s 的目录元数据不可见", name))
		}
	}
	if m.cfg.Content != "data_only" && !m.cfg.objectMode() {
		for name, e := range coordinatePGXuguNumericFKs(snap, func(name string) bool { return s.blocked[name] }) {
			if t := s.tables[name]; t != nil {
				m.blockPartitionTable(t, e)
			}
		}
		for _, t := range snap.Tables {
			if s.blocked[t.Info.TableName] {
				continue
			}
			for _, c := range t.Info.Columns {
				if c.PGXuguInferredNumeric {
					basis := "根据实际值、常量默认值及关联外键确定精度"
					if c.PGXuguEmptyNumeric {
						basis = "全列为空且无数值默认值，采用缺省或关联外键精度"
					}
					p.Issues = append(p.Issues, CompatibilityIssue{Object: tableRef(t.Info.TableName), Severity: "warning", Reason: fmt.Sprintf("列 %s %s，目标类型 NUMERIC(%d,%d)", c.Name, basis, c.Precision, c.Scale)})
				}
			}
		}
	}
	m.reader = source.NewPGXuguSnapshotReader(m.reader, snap)
	return nil
}

func (m *Migrator) blockPGXuguDefinition(t *PartitionTableResult, name, reason, definition string) {
	m.blockPartitionTable(t, pgXuguSourceError(fmt.Errorf("%s：%s", name, reason), definition))
}

func pgXuguSourceError(err error, definition string) error {
	return source.PGXuguDefinitionError{Cause: err, SQL: definition}
}

func (m *Migrator) reportPGXuguIndexConversions(p *PartitionPreflight) {
	if !m.wantPGObject("index") {
		return
	}
	for _, table := range p.Tables {
		if m.partitionState.blocked[table.SourceTable] {
			continue
		}
		for _, idx := range m.partitionState.pgXuguTables[table.SourceTable].Indexes {
			if idx.PGXuguNullFilteredUnique {
				p.Issues = append(p.Issues, CompatibilityIssue{
					Object: tableRef(table.SourceTable), Severity: "warning", Definition: idx.Definition,
					Reason: fmt.Sprintf("唯一索引 %s 的源过滤条件为 %s，目标唯一索引覆盖全表，键列顺序和唯一性规则保留", idx.IndexName, idx.PG.Predicate),
				})
			}
		}
	}
}

func (m *Migrator) preparePGXuguTarget(ctx context.Context, name string) error {
	w, ok := m.writer.(interface {
		PreparePGXugu(context.Context, *source.TableDDLInfo, dialect.NameFunc, bool) error
		CheckPGXuguAppend(context.Context, source.PGTable, dialect.NameFunc) error
	})
	if !ok {
		return fmt.Errorf("虚谷目标缺少 PG 表结构或追加校验能力")
	}
	t := m.partitionState.pgXuguTables[name]
	ctx = m.targetConstraintContext(ctx)
	appendRows := m.cfg.Content == "data_only"
	if err := w.PreparePGXugu(ctx, &t.Info, m.objName, appendRows); err != nil {
		return err
	}
	if appendRows {
		return w.CheckPGXuguAppend(ctx, *t, m.objName)
	}
	if _, err := m.baseCreateTableStatements(ctx, name, &t.Info, dialect.TypeOpt{}); err != nil {
		return err
	}
	return m.checkPGXuguObjectNames(ctx, t)
}

func (m *Migrator) checkPGXuguObjectNames(ctx context.Context, t *source.PGTable) error {
	w, ok := m.writer.(interface {
		CheckPGXuguRebuild(context.Context, string, []string, []string, bool) error
	})
	if !ok {
		return fmt.Errorf("虚谷目标缺少按表读取约束及触发器的能力")
	}
	want := func(kind string) bool { return !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, kind) }
	var constraints, indexes []string
	for _, idx := range t.Indexes {
		key := m.targetPostIndex(ctx, idx)
		name := dialect.IndexName(m.writer.Dialect(), key)
		if idx.IsPrimary && want("primary_keys") {
			constraints = append(constraints, name)
		} else if !idx.IsPrimary && want("indexes") && idx.Unsupported == "" {
			if idx.PG != nil && idx.PG.ConstraintType == "u" {
				constraints = append(constraints, name)
			} else {
				indexes = append(indexes, name)
			}
		}
	}
	if want("foreign_keys") {
		for _, fk := range t.ForeignKeys {
			if fk.Unsupported == "" {
				constraints = append(constraints, m.objName(fk.ConstraintName))
			}
		}
	}
	if want("check_constraints") {
		for _, c := range t.Checks {
			constraints = append(constraints, m.objName(c.Name))
		}
	}
	return w.CheckPGXuguRebuild(m.targetConstraintContext(ctx), m.objName(t.Info.TableName), constraints, indexes, !m.cfg.objectMode())
}

func (m *Migrator) preflightPGXuguRebuild(ctx context.Context, p *PartitionPreflight) {
	// Only selected views may be replaced. A dependent target view outside a
	// PG table job always remains in place.
	var names []string
	planned := map[string]string{}
	for _, entry := range p.Tables {
		if !m.partitionState.blocked[entry.SourceTable] {
			names = append(names, entry.SourceTable)
			planned[entry.SourceTable] = "ready"
		}
	}
	report := newMigrationReport()
	m.partitionState.pgXuguOrder = m.prepareMySQLXuguRebuild(ctx, names, planned, &report)
	for _, item := range report.Tables.Items {
		if e := m.migrationTableError(item.Name); e != nil {
			m.blockPartitionTable(m.partitionState.tables[item.Name], e)
		}
	}
}

func (m *Migrator) copyPGXuguTable(ctx context.Context, table string) error {
	t := m.partitionState.tables[table]
	if t.Plan == nil && m.cfg.Content == "data_only" {
		n, err := m.writer.CountRows(ctx, t.TargetTable)
		if err != nil {
			return dataCheckError{rowCountError, err}
		}
		if n != m.xuguAppendCounts[table] {
			return dataCheckError{verificationError, fmt.Errorf("目标表 %s 追加前基线已变化", t.TargetTable)}
		}
	}
	r := partitionSourceReader(m.reader).(source.PartitionReader)
	batch := 0
	err := streamPGMySQLPartitionRows(ctx, r, table, m.copyPageSize(), m.partitionState.pgXuguTables[table].Info.Columns, func(cols, types []string, rows [][]any) error {
		batch++
		mapped := make([]string, len(cols))
		for i, col := range cols {
			mapped[i] = m.targetColumn(table, col)
		}
		if err := m.writer.CopyData(ctx, t.TargetTable, mapped, types, rows); err != nil {
			return fmt.Errorf("表 %s 已提交 %d 行，第 %d 批写入失败: %w", table, t.committed, batch, err)
		}
		MetricsFromContext(ctx).committed(rows)
		t.committed += int64(len(rows))
		return nil
	})
	m.stopMigrationTask(ctx, err)
	return err
}

func (m *Migrator) createPGXuguChecks(ctx context.Context, report *MigrationReport, tables map[string]bool) {
	if m.partitionState == nil || m.partitionState.pgSnapshot == nil {
		return
	}
	w, ok := m.writer.(interface {
		ExecutePGXuguCheck(context.Context, dialect.Statement) error
	})
	for _, t := range m.partitionState.pgSnapshot.Tables {
		if !tables[t.Info.TableName] {
			continue
		}
		for _, c := range t.Checks {
			if ctx.Err() != nil {
				return
			}
			report.Constraints.Total++
			table, name := m.objName(t.Info.TableName), m.objName(c.Name)
			stmt, err := dialect.PGXuguCheckStatement(m.cfg.TargetSchema, table, c, t.Info.Columns, m.objName)
			if err == nil && !ok {
				err = fmt.Errorf("虚谷目标缺少 CHECK 写入能力")
			}
			if err == nil {
				err = m.captureRepairCall(ctx, repair.Object{Kind: "check_constraint", Table: table, Name: c.Name, TargetName: name}, []dialect.Statement{stmt}, func(ctx context.Context) error { return w.ExecutePGXuguCheck(ctx, stmt) })
			}
			if err != nil {
				result := objectResultForError(name, stmt.SQL, err)
				result.Table, result.SourceDDL = t.Info.TableName, c.Definition
				report.Constraints.Failed++
				report.Constraints.Items = append(report.Constraints.Items, result)
				if m.stopMigrationTask(ctx, err) {
					return
				}
				continue
			}
			report.Constraints.Success++
		}
	}
}

// Append to existing FK-constrained tables by dependency level. Independent
// parents can write concurrently. For cycles the target enforces its existing
// constraints on each serial attempt and returns the original error.
func pgXuguAppendOrder(tables []string, snap *source.PGSnapshot) ([]string, map[string]bool) {
	parents := map[string]int{}
	children := map[string][]string{}
	for _, table := range tables {
		parents[table] = 0
	}
	for _, t := range snap.Tables {
		child := t.Info.TableName
		if _, ok := parents[child]; !ok {
			continue
		}
		for _, fk := range t.ForeignKeys {
			if _, ok := parents[fk.RefTable]; !ok || child == fk.RefTable || fk.RefSchema != "" && fk.RefSchema != snap.Profile.Schema {
				continue
			}
			children[fk.RefTable] = append(children[fk.RefTable], child)
			parents[child]++
		}
	}
	if len(children) == 0 {
		return tables, nil
	}
	var level, order []string
	barriers := map[string]bool{}
	for _, t := range tables {
		if parents[t] == 0 {
			level = append(level, t)
		}
	}
	for len(level) > 0 {
		if len(order) > 0 {
			barriers[level[0]] = true
		}
		order = append(order, level...)
		var next []string
		for _, table := range level {
			for _, child := range children[table] {
				parents[child]--
				if parents[child] == 0 {
					next = append(next, child)
				}
			}
		}
		level = next
	}
	for _, table := range tables {
		if parents[table] > 0 {
			barriers[table] = true
			order = append(order, table)
		}
	}
	return order, barriers
}
