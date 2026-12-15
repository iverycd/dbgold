package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/valueconv"
)

func pgFamilyCategory(report *MigrationReport, kind string) *CategoryReport {
	switch kind {
	case "function":
		if report.Functions == nil {
			report.Functions = &CategoryReport{Items: []ObjectResult{}}
		}
		return report.Functions
	case "procedure":
		if report.Procedures == nil {
			report.Procedures = &CategoryReport{Items: []ObjectResult{}}
		}
		return report.Procedures
	case "owner":
		return &report.Tables
	}
	return pgCategory(report, kind)
}

func (m *Migrator) pgFamilyRepairObject(p *PGFamilyPreflight, o PlannedObject) repair.Object {
	ref := o.Object
	obj := m.plannedRepairObject(o)
	obj.PGFamily = true
	obj.Schema = p.Target.Schema
	obj.Name, obj.TargetName = ref.Name, o.Target
	obj.ID = repairID(obj.Kind, obj.Table, obj.TargetName)
	obj.Status, obj.DataStatus = "pending", "not_required"
	obj.SourceDDL = p.sourceDDL[ref]
	obj.DDL = dialect.JoinSQL(o.Statements)
	obj.Units = unitsFor(o.Statements)
	obj.Dependencies = []string{}
	for _, dep := range p.dependencies[ref] {
		if name, ok := p.targets[dep]; ok {
			table := m.objName(dep.Table)
			if dep.Kind == "table" {
				table = name
			}
			id := repairID(dep.Kind, table, name)
			if id != obj.ID && !slices.Contains(obj.Dependencies, id) {
				obj.Dependencies = append(obj.Dependencies, id)
			}
		}
	}
	if obj.Kind == "table" {
		obj.SourceTable = ref.Name
		if t := p.tables[ref.Name]; t != nil {
			obj.SourceColumns = slices.Clone(t.Info.Columns)
			obj.Columns = slices.Clone(t.Info.Columns)
			obj.ColumnMapping = map[string]string{}
			for i, c := range obj.Columns {
				obj.Columns[i].Name = m.objName(c.Name)
				obj.ColumnMapping[c.Name] = obj.Columns[i].Name
			}
			if part := m.partitionState.tables[ref.Name]; part != nil {
				obj.PartitionPlan = part.Plan
			}
		}
		if m.cfg.Content != "schema_only" {
			obj.DataStatus = "pending"
		}
	}
	if err := p.blocked[ref]; err != nil {
		obj.Status = "blocked"
		obj.Error = err.Error()
		obj.RequiresReview = true
		obj.DiagnosticOnly = true
	}
	if len(obj.Units) == 0 && o.Stage != "existing" && o.Stage != "embedded" {
		obj.DiagnosticOnly = true
	}
	obj.PGFamilyFingerprint = obj.PGFamilyDigest()
	return obj
}

func (m *Migrator) beginPGFamilyRepair(p *PGFamilyPreflight) error {
	if !m.cfg.CaptureRepair {
		return nil
	}
	m.repairs = &repairRecorder{}
	if m.cfg.RepairObjectSink != nil && m.cfg.RepairSink == nil {
		return fmt.Errorf("缺少完整修复清单保存回调")
	}
	for _, o := range p.Objects {
		m.repairs.appendObject(m.pgFamilyRepairObject(p, o))
	}
	return m.flushRepairsLocked()
}

func (m *Migrator) pgFamilyFailure(report *MigrationReport, p *PGFamilyPreflight, o PlannedObject, stage string, err error) {
	ref := o.Object
	p.failed[ref] = err
	if ref.Kind == "table" {
		m.blockMigrationTable(ref.Name, stage, err)
	}
	cat := pgFamilyCategory(report, ref.Kind)
	cat.Total++
	cat.Failed++
	item := ObjectResult{ObjectKind: ref.Kind, Name: ref.Name, SourceName: ref.Name, Table: ref.Table, TargetName: o.Target, TargetTable: m.objName(ref.Table), TargetSchema: p.Target.Schema, SourceDDL: p.sourceDDL[ref], DDL: dialect.JoinSQL(o.Statements), Stage: stage, Error: err.Error()}
	cat.Items = append(cat.Items, item.withDriverError(err))
	m.log.Errorf("%s [%s] %s: %v", ref.Kind, ref.Name, stage, err)
	if r := m.repairs; r != nil && stage == "dependency" {
		obj := m.pgFamilyRepairObject(p, o)
		if i := r.objectPosition(obj.ID); i >= 0 {
			entry := &r.objects[i]
			entry.Status, entry.Error = "blocked", err.Error()
			entry.RequiresReview = true
			for j := range entry.Units {
				entry.Units[j].Status = "blocked"
			}
		}
	}
}

func (m *Migrator) executePGFamily(ctx context.Context, p *PGFamilyPreflight, report *MigrationReport, o PlannedObject) {
	ref := o.Object
	if ctx.Err() != nil || p.blocked[ref] != nil {
		return
	}
	if o.Stage == "table" {
		defer MetricsFromContext(ctx).table(ref.Name)()
	}
	if err := p.dependencyError(ref); err != nil {
		m.pgFamilyFailure(report, p, o, "dependency", err)
		return
	}
	if ref.Kind == "table" {
		if err := m.recheckPartitionSource(ctx, ref.Name); err != nil {
			m.stopMigrationTask(ctx, err)
			m.pgFamilyFailure(report, p, o, "dependency", err)
			return
		}
	}
	obj := m.pgFamilyRepairObject(p, o)
	failureStage := "execute"
	err := m.captureRepairCall(ctx, obj, o.Statements, func(c context.Context) error {
		if ref.Kind == "comment" && m.cfg.objectMode() && !p.reused[ref] {
			same, e := target.PGFamilyReuse(c, m.writer, ref.Kind, obj.Table, obj.TargetName, o.Statements[0].SQL)
			if e != nil || same {
				return e
			}
		}
		if p.reused[ref] {
			sql := o.Statements[0].SQL
			var extra []string
			if ref.Kind == "trigger" && len(o.Statements) > 1 {
				extra = append(extra, o.Statements[1].SQL)
			}
			var same bool
			var err error
			if seq, ok := p.sequences[ref]; ok {
				same, err = target.PGFamilyReuseSequence(c, m.writer, seq, obj.TargetName)
			} else {
				same, err = target.PGFamilyReuse(c, m.writer, ref.Kind, obj.Table, obj.TargetName, sql, extra...)
			}
			if err != nil {
				return err
			}
			if !same {
				return fmt.Errorf("已核验的目标对象 %s 在执行前发生变化", ref.Name)
			}
			return nil
		}
		// Only the first routine statement creates it. A later ALTER OWNER,
		// session setup, or a failed commit must still fail the job.
		if isRoutineKind(ref.Kind) && len(o.Statements) > 0 {
			parent := c
			c = repair.WithObserver(parent, func(event repair.Event) error {
				if event.Status == "failed" && event.SQL == o.Statements[0].SQL {
					failureStage = "create"
				}
				return repair.ObserveEvent(parent, event)
			})
		}
		return target.ExecPGFamily(c, m.writer, o.Statements)
	})
	if err != nil {
		m.stopMigrationTask(ctx, err)
		m.pgFamilyFailure(report, p, o, failureStage, err)
		return
	}
	if ref.Kind == "table" {
		if entry := m.partitionState.tables[ref.Name]; entry != nil {
			entry.schemaExecuted = true
		}
	}
	if p.reused[ref] {
		m.log.Infof("复用已核对的 %s [%s]", ref.Kind, ref.Name)
	}
	if o.Stage == "existing" || o.Stage == "owner" {
		return
	}
	cat := pgFamilyCategory(report, ref.Kind)
	cat.Total++
	cat.Success++
}

func (m *Migrator) runPGFamily(ctx context.Context) MigrationReport {
	report := newMigrationReport()
	m.log.Info("正在执行 PG 内核迁移自动预检…")
	p := m.planPGFamily(ctx)
	report.PGFamilyPreflight = p
	report.TriggerMigrationEnabled = m.cfg.MigrateTriggers || slices.Contains(m.cfg.Objects, "triggers")
	m.log.Infof("%s → %s 自动预检完成，所选表 %d，可执行 %d，问题 %d", p.Source.Product, p.Target.Product, len(p.order), len(p.usable()), len(p.Issues))
	plans := make(map[ObjectRef]PlannedObject, len(p.Objects))
	for _, o := range p.Objects {
		plans[o.Object] = o
	}
	for _, issue := range p.Issues {
		if issue.Severity != "error" {
			m.log.Warn(issue.Reason)
			continue
		}
		o, ok := plans[issue.Object]
		if !ok {
			o = PlannedObject{Object: issue.Object, Target: m.objName(issue.Object.Name), Stage: "preflight"}
			if issue.Object.Kind == "table" {
				p.Objects = append(p.Objects, o)
			}
		}
		m.pgFamilyFailure(&report, p, o, "preflight", p.blocked[issue.Object])
	}
	if err := m.beginPGFamilyRepair(p); err != nil {
		m.pgFamilyFailure(&report, p, PlannedObject{Object: ObjectRef{Kind: "metadata", Name: "修复记录持久化"}}, "task", err)
		return report
	}
	if !p.CanStart || ctx.Err() != nil {
		return report
	}
	m.pgFamilyPlan = p
	usable := p.usable()
	m.freezeDataValidation(ctx, usable)
	m.logPreparationComplete(ctx)
	m.planSchemaMetrics(ctx, len(usable))
	runStage := func(stage string) {
		for _, o := range p.Objects {
			if o.Stage == stage {
				m.executePGFamily(ctx, p, &report, o)
			}
		}
	}
	runStage("generator")
	runStage("prerequisite")
	for _, name := range p.order {
		if o, ok := plans[tableRef(name)]; ok {
			m.executePGFamily(ctx, p, &report, o)
		}
	}
	runStage("embedded")
	if m.cfg.Content != "schema_only" {
		m.copyPGFamilyTables(ctx, p, &report)
	}
	MetricsFromContext(ctx).SetStage("objects")
	for _, stage := range []string{"sequence", "program", "constraint", "foreign_key", "comment"} {
		runStage(stage)
	}
	return report
}

func (m *Migrator) finishPGFamilyTriggers(ctx context.Context, report *MigrationReport) {
	p := m.pgFamilyPlan
	for _, o := range p.Objects {
		if o.Stage != "trigger" {
			continue
		}
		table := o.Object.Table
		if m.cfg.Content != "schema_only" {
			if why := repairDataVerificationFailure(*report, repair.Object{Table: m.objName(table), SourceTable: table, TargetName: m.objName(table), SourceName: table}); why != "" {
				p.failed[tableRef(table)] = fmt.Errorf("数据校验未通过: %s", why)
			}
		}
		m.executePGFamily(ctx, p, report, o)
	}
	// Keep ownership until dependent DDL and any validation scans are done.
	for _, o := range p.Objects {
		if o.Stage == "owner" {
			m.executePGFamily(ctx, p, report, o)
		}
	}
	if ctx.Err() == nil {
		m.log.Donef("PG 内核迁移完成，建表 %d，数据表 %d，触发器 %d", report.Tables.Success, report.Data.Success, report.Triggers.Success)
	}
}

func (m *Migrator) copyPGFamilyRows(ctx context.Context, table string, committed *int64) error {
	t := m.pgFamilyPlan.tables[table]
	size := m.cfg.PageSize
	if size <= 0 {
		size = 20000
	}
	return m.reader.(*source.PostgresReader).StreamPGFamily(ctx, &t.Info, size, func(cols, types []string, rows [][]any) error {
		mapped := slices.Clone(cols)
		for i := range mapped {
			mapped[i] = m.objName(mapped[i])
		}
		if err := m.writer.CopyData(ctx, m.objName(table), mapped, types, rows); err != nil {
			return fmt.Errorf("表 %s 已提交 %d 行: %w", table, *committed, err)
		}
		MetricsFromContext(ctx).committed(rows)
		*committed += int64(len(rows))
		return nil
	})
}

type pgFamilyCopyResult struct {
	table     string
	committed int64
	count     *partitionRowCheck
	err       error
	warnings  []string
}

func (m *Migrator) copyPGFamilyTable(ctx context.Context, p *PGFamilyPreflight, name string) (res pgFamilyCopyResult) {
	ctx, finish := startTableCopy(ctx, name)
	defer finish()
	res.table = name
	to := m.objName(name)
	if m.cfg.Content == "data_only" {
		for _, frozen := range m.validationTables {
			if frozen.name == name && frozen.err != nil {
				res.err = frozen.err
				return
			}
		}
		if res.err = target.CheckPGFamilyTriggers(ctx, m.writer, to); res.err != nil {
			return
		}
	}
	if m.hasPartitionPlan(name) {
		res.err = m.migratePartitionData(ctx, name)
		res.committed = m.partitionState.tables[name].committed
		if res.err == nil {
			res.count = m.partitionCheckForTable(ctx, name)
		}
	} else {
		baseline := p.baseline[name]
		if m.cfg.Content == "data_only" {
			n, e := m.writer.CountRows(ctx, to)
			if e != nil {
				res.err = e
				return
			}
			if n != baseline {
				res.err = fmt.Errorf("目标表 %s 追加前行数已变化", to)
				return
			}
		}
		if res.err = m.copyPGFamilyRows(ctx, name, &res.committed); res.err == nil {
			src, se := m.reader.CountRows(ctx, name)
			dst, de := m.writer.CountRows(ctx, to)
			check := &partitionRowCheck{count: TableRowCount{Table: to, Src: src, Dst: dst - baseline}, readErr: countReadError(se, de)}
			check.count.Match = check.readErr == nil && src == dst-baseline && res.committed == src
			if !check.count.Match {
				check.mismatch = fmt.Sprintf("行数核验失败，源 %d，目标增量 %d，已提交 %d", src, dst-baseline, res.committed)
			}
			res.count = check
		}
	}
	if res.err != nil {
		return
	}
	if res.count.readErr != nil {
		res.err = res.count.readErr
		return
	}
	if !res.count.count.Match {
		res.err = fmt.Errorf("%s", res.count.mismatch)
		return
	}
	m.markDataValidationCopied(name)
	if res.committed > 0 {
		res.warnings, res.err = target.AdvancePGFamilySequences(ctx, m.writer, to)
		if res.err != nil {
			res.err = fmt.Errorf("数据已提交，续号校准失败: %w", res.err)
		}
	}
	return
}

// Append in parent-first waves. Cycles go to the database unchanged, without
// disabling any target checks. Freeze the work list before starting workers.
func (m *Migrator) copyPGFamilyTables(ctx context.Context, p *PGFamilyPreflight, report *MigrationReport) {
	remaining := map[string]bool{}
	for _, name := range p.usable() {
		if p.failed[tableRef(name)] == nil {
			remaining[name] = true
		}
	}
	MetricsFromContext(ctx).plan("data", len(remaining))
	for len(remaining) > 0 && ctx.Err() == nil {
		var batch []string
		for _, name := range p.order {
			if !remaining[name] {
				continue
			}
			if m.cfg.Content == "data_only" && slices.ContainsFunc(p.tables[name].ForeignKeys, func(fk source.FKInfo) bool {
				return fk.RefSchema == p.Source.Schema && fk.RefTable != name && remaining[fk.RefTable]
			}) {
				continue
			}
			batch = append(batch, name)
		}
		if len(batch) == 0 {
			for _, name := range p.order {
				if remaining[name] {
					batch = []string{name}
					break
				}
			}
		}
		var wg sync.WaitGroup
		queue := make(chan int, len(batch))
		results := make([]pgFamilyCopyResult, len(batch))
		for i, name := range batch {
			queue <- i
			delete(remaining, name)
		}
		close(queue)
		for range min(len(batch), max(1, m.cfg.MaxParallel)) {
			wg.Go(func() {
				for i := range queue {
					if ctx.Err() != nil {
						return
					}
					results[i] = m.copyPGFamilyTable(ctx, p, batch[i])
					m.stopMigrationTask(ctx, results[i].err)
				}
			})
		}
		wg.Wait()
		for _, res := range results {
			name := res.table
			if name == "" {
				continue
			}
			to := m.objName(name)
			report.Data.Total++
			if res.count != nil {
				report.addRowCount(name, to, res.count.count, res.count.readErr, res.count.mismatch)
			}
			for _, warning := range res.warnings {
				report.Warnings = append(report.Warnings, valueconv.MigrationWarning{Table: name, Reason: warning, Count: 1})
				m.log.Warn(warning)
			}
			if res.err != nil {
				p.failed[tableRef(name)] = res.err
				m.blockMigrationTable(name, "data", res.err)
				report.Data.Failed++
				report.Data.Items = append(report.Data.Items, (ObjectResult{ObjectKind: "data", Name: name, Table: name, TargetName: to, CommittedRows: res.committed, Stage: "execute", Error: res.err.Error()}).withDriverError(res.err))
				m.log.Errorf("数据迁移 [%s] 失败: %v", name, res.err)
			} else {
				report.Data.Success++
				m.log.Dataf("迁移 %s: %d 行 ... OK", name, res.committed)
			}
		}
	}
}
