package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

type nativeMySQLObject struct {
	repair.Object
	stage      string
	statements []dialect.Statement
}

func (n *nativeMySQLRun) object(stage, kind, table, name, to, srcDDL string, ss ...dialect.Statement) *nativeMySQLObject {
	p := n.session()
	o := repair.Object{
		Kind: kind, Name: name, SourceName: name, TargetName: to,
		Schema: n.to.schema, SourceTable: table, NativeMySQL: &p, SourceDDL: srcDDL,
		Status: "pending", DataStatus: "not_required", Dependencies: []string{},
		Units: unitsFor(ss), DDL: dialect.JoinSQL(ss),
	}
	if t := n.tables[table]; t != nil {
		o.Table = t.Target
		if kind != "table" {
			o.Dependencies = append(o.Dependencies, repairID("table", t.Target, t.Target))
		}
	}
	o.ID = repairID(kind, o.Table, to)
	n.objects = append(n.objects, nativeMySQLObject{Object: o, stage: stage, statements: ss})
	return &n.objects[len(n.objects)-1]
}

func (m *Migrator) nativeTableStatements(t *nativeMySQLTable) []dialect.Statement {
	if m.cfg.objectMode() || m.cfg.Content == "data_only" {
		return nil
	}
	var ss []dialect.Statement
	if t.oldDDL != "" {
		ss = append(ss, dialect.Statement{SQL: "DROP TABLE " + nativeQualified(m.mysqlNative.to.schema, t.Target)})
	}
	return append(ss, dialect.Statement{SQL: t.ddl.CreateSQL})
}

func (d *nativeMySQLDDL) hasComments() bool {
	return d.Commented || slices.ContainsFunc(d.Columns, func(c nativeMySQLColumn) bool { return c.Commented })
}

func (m *Migrator) nativeObjectsForTable(ctx context.Context, t *nativeMySQLTable, idxs []source.IndexInfo, comments []source.CommentInfo) error {
	n := m.mysqlNative
	name := t.SourceTable
	d := t.ddl
	only := m.cfg.objectMode()
	want := func(kind string) bool { return !only || slices.Contains(m.cfg.Objects, kind) }
	build := !only && m.cfg.Content != "data_only"
	ss := m.nativeTableStatements(t)
	table := n.object("table", "table", name, name, t.Target, t.sourceDefinition, ss...)
	if !build {
		table.Status = "reused"
	}
	if !only && m.cfg.Content != "schema_only" {
		table.DataStatus = "pending"
	}
	table.PartitionPlan = t.Plan
	table.SourceColumns = slices.Clone(t.Columns)
	table.Columns = slices.Clone(t.Columns)
	table.ColumnMapping = map[string]string{}
	for i, c := range table.Columns {
		table.Columns[i].Name = m.objName(c.Name)
		table.ColumnMapping[c.Name] = table.Columns[i].Name
	}
	if !only && !build {
		return nil
	}
	// Native CREATE owns inline definitions. The ledger retains independent
	// object identities without executing the equivalent ALTER a second time.
	child := func(kind, nameFrom, to, sqlText string) *nativeMySQLObject {
		if !only {
			return n.object("embedded", kind, name, nameFrom, to, "")
		}
		return n.object("alter", kind, name, nameFrom, to, t.sourceDefinition, dialect.Statement{SQL: sqlText})
	}
	if (want("primary_keys") || want("indexes")) && len(d.Indexes) > 0 {
		if len(idxs) != len(d.Indexes) {
			var err error
			idxs, err = m.reader.(*source.MySQLReader).PartitionIndexes(ctx, name)
			if err != nil {
				return err
			}
		}
		for _, idx := range d.Indexes {
			kind, selection := "index", "indexes"
			if idx.Primary {
				kind, selection = "primary_key", "primary_keys"
			}
			if !want(selection) || m.crossExcluded(kind, name, idx.Name) {
				continue
			}
			o := child(kind, idx.Name, idx.TargetName, idx.SQL)
			for _, meta := range idxs {
				if meta.IndexName == idx.Name {
					meta.TableName, meta.IndexName = t.Target, idx.TargetName
					for i, key := range meta.Columns {
						meta.Columns[i] = m.objName(key)
					}
					o.Index = &meta
					break
				}
			}
		}
	}
	if want("check_constraints") {
		for _, c := range d.Checks {
			if !m.crossExcluded("check", name, c.Name) {
				child("check", c.Name, c.TargetName, c.SQL)
			}
		}
	}
	if want("comments") && d.hasComments() {
		if comments == nil {
			var err error
			comments, err = m.reader.(*source.MySQLReader).GetCommentsForTables(ctx, []string{name})
			if err != nil {
				return err
			}
		}
		for _, cm := range comments {
			col := cm.ColumnName
			label := name
			if col != "" {
				label += "." + col
			}
			if m.crossExcluded("comment", name, label) {
				if build {
					return fmt.Errorf("注释 %s 是原生建表定义的一部分，无法单独排除", label)
				}
				continue
			}
			cm.TableName, cm.ColumnName = t.Target, m.objName(col)
			var obj *nativeMySQLObject
			if only {
				stmts, err := m.writer.(*target.MySQLWriter).PrepareComment(ctx, cm)
				if err != nil {
					return err
				}
				obj = n.object("alter", "comment", name, label, m.objName(label), "", stmts...)
				obj.NativeMySQL.SQLMode += ",NO_BACKSLASH_ESCAPES"
			} else {
				obj = child("comment", label, m.objName(label), "")
			}
			obj.Comment = &cm
		}
	}
	if want("sequences") {
		for _, c := range d.Columns {
			if !c.AutoIncrement {
				continue
			}
			next := d.AutoIncrement
			if next == "" {
				next = "1"
			}
			label := name + "." + c.Name
			if m.crossExcluded("sequence", name, label) {
				if build {
					return fmt.Errorf("自增列 %s 是原生建表定义的一部分，无法单独排除", label)
				}
				continue
			}
			if only {
				var current string
				if err := n.dst.QueryRowContext(ctx, "SELECT CAST(AUTO_INCREMENT AS CHAR) FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?", n.to.schema, t.Target).Scan(&current); err != nil {
					return fmt.Errorf("无法确认目标自增列: %w", err)
				}
				if len(current) > len(next) || len(current) == len(next) && current > next {
					next = current
				}
			}
			child("sequence", label, m.objName(label), "ALTER TABLE "+nativeQualified(n.to.schema, t.Target)+" AUTO_INCREMENT = "+next)
		}
	}
	if want("foreign_keys") {
		for _, fk := range d.ForeignKeys {
			if m.crossExcluded("foreign_key", name, fk.Name) {
				continue
			}
			o := n.object("foreign_key", "foreign_key", name, fk.Name, fk.TargetName, t.sourceDefinition, dialect.Statement{SQL: fk.SQL})
			if other := n.tables[fk.RefTable]; other != nil && other != t {
				o.Dependencies = append(o.Dependencies, repairID("table", other.Target, other.Target))
			}
			mapped := func(cols []string) []string {
				r := slices.Clone(cols)
				for i, col := range r {
					r[i] = m.objName(col)
				}
				return r
			}
			o.ForeignKey = &source.FKInfo{TableName: t.Target, ConstraintName: fk.TargetName, Columns: mapped(fk.Columns), RefTable: fk.TargetRefTable, RefColumns: mapped(fk.RefColumns), RefSchema: n.to.schema, OnDelete: fk.OnDelete, OnUpdate: fk.OnUpdate}
		}
	}
	for _, tr := range t.triggers {
		o := n.object("trigger", "trigger", name, tr.name, tr.target, tr.sourceDDL, dialect.Statement{SQL: tr.sql})
		o.NativeMySQL = &tr.session
		for _, dep := range tr.dependencies {
			if other := n.tables[dep]; other != nil && other != t {
				o.Dependencies = append(o.Dependencies, repairID("table", other.Target, other.Target))
			}
		}
		if tr.previous != "" {
			o.Dependencies = append(o.Dependencies, repairID("trigger", t.Target, tr.previous))
		}
	}
	return nil
}

func (m *Migrator) beginNativeRepair() error {
	if !m.cfg.CaptureRepair {
		return nil
	}
	n := m.mysqlNative
	m.repairs = &repairRecorder{}
	if m.cfg.RepairObjectSink != nil && m.cfg.RepairSink == nil {
		return fmt.Errorf("缺少完整修复清单保存回调")
	}
	for _, name := range n.order {
		t := n.tables[name]
		if t.Status != "blocked" {
			continue
		}
		o := repair.Object{ID: repairID("table", t.Target, t.Target), Kind: "table", SourceTable: name, SourceName: name, Name: name, Table: t.Target, Schema: n.to.schema, TargetName: t.Target, Status: "blocked", Error: t.Error, DiagnosticOnly: true, RequiresReview: true, SourceDDL: t.sourceDefinition, DataStatus: "not_required"}
		m.repairs.appendObject(o)
	}
	for _, o := range n.objects {
		if t := n.tables[o.SourceTable]; t != nil && t.Status == "blocked" {
			continue
		}
		o.NativeMySQLFingerprint = o.NativeMySQLDigest()
		m.repairs.appendObject(o.Object)
	}
	return m.flushRepairsLocked()
}

func (m *Migrator) failNativeObject(report *MigrationReport, o nativeMySQLObject, stage string, err error) {
	n := m.mysqlNative
	n.failed[o.ID] = err
	if o.Kind == "table" {
		m.blockMigrationTable(o.SourceName, stage, err)
		n.tables[o.SourceName].failure = err
	}
	if t := n.tables[o.SourceTable]; t != nil && t.failure == nil && o.Kind != "table" {
		t.failure = fmt.Errorf("%s %s: %w", o.Kind, o.SourceName, err)
		t.Status, t.Error = "failed", t.failure.Error()
	}
	cat := pgCategory(report, o.Kind)
	cat.Total++
	cat.Failed++
	cat.Items = append(cat.Items, (ObjectResult{ObjectKind: o.Kind, Name: o.SourceName, Table: o.SourceTable, SourceName: o.SourceName, SourceDDL: o.SourceDDL, TargetName: o.TargetName, TargetTable: o.Table, TargetSchema: o.Schema, DDL: o.DDL, Stage: stage, Error: err.Error()}).withDriverError(err))
	m.log.Errorf("MySQL %s [%s] %s: %v", o.Kind, o.SourceName, stage, err)
}

func (m *Migrator) executeNative(ctx context.Context, report *MigrationReport, o nativeMySQLObject) {
	n := m.mysqlNative
	t := n.tables[o.SourceTable]
	if ctx.Err() != nil || t != nil && t.Status == "blocked" || o.Status == "reused" {
		return
	}
	if o.stage == "table" {
		defer MetricsFromContext(ctx).table(o.SourceName)()
	}
	for _, id := range o.Dependencies {
		if err := n.failed[id]; err != nil {
			m.failNativeObject(report, o, "dependency", fmt.Errorf("依赖对象未完成: %w", err))
			return
		}
	}
	if o.stage == "embedded" {
		if m.repairs != nil {
			if i := m.repairs.objectPosition(o.ID); i >= 0 {
				m.repairs.objects[i].Status = "succeeded"
			}
		}
	} else {
		if o.Kind == "table" {
			// Never drop a table which appeared after preflight. Recheck the same
			// frozen source and destination before executing destructive DDL.
			if err := m.recheckNativeTable(ctx, t); err != nil {
				m.failNativeObject(report, o, "preflight", err)
				return
			}
		}
		err := m.captureRepairCall(ctx, o.Object, o.statements, func(c context.Context) error {
			if e := m.writer.(*target.MySQLWriter).ExecuteNativeMySQLDDL(c, o.Schema, o.NativeMySQL, o.statements); e != nil {
				return e
			}
			if o.Kind == "table" {
				actual, e := nativeShowCreate(c, n.dst, n.to.schema, t.Target)
				if e != nil {
					return e
				}
				return verifyNativeMySQLDDL(t.ddl, actual, false)
			}
			return nil
		})
		if err != nil {
			m.stopMigrationTask(ctx, err)
			m.failNativeObject(report, o, "execute", err)
			return
		}
		if o.Kind == "table" {
			t.schemaExecuted = true
		}
	}
	cat := pgCategory(report, o.Kind)
	cat.Total++
	cat.Success++
}

func (m *Migrator) recheckNativeTable(ctx context.Context, t *nativeMySQLTable) error {
	n := m.mysqlNative
	src, err := nativeShowCreate(ctx, n.src, n.from.schema, t.SourceTable)
	if err != nil {
		return err
	}
	if src != t.sourceDefinition {
		return fmt.Errorf("源表 %s 定义已变化", t.SourceTable)
	}
	if t.oldDDL != "" {
		old, err := nativeShowCreate(ctx, n.dst, n.to.schema, t.Target)
		if err != nil {
			return err
		}
		if old != t.oldDDL {
			return fmt.Errorf("目标表 %s 定义已变化，停止覆盖", t.Target)
		}
	}
	return m.recheckPartitionSource(ctx, t.SourceTable)
}

func (m *Migrator) runNativeMySQL(ctx context.Context) MigrationReport {
	report := newMigrationReport()
	report.TriggerMigrationEnabled = m.nativeTriggersRequested()
	m.log.Info("正在执行 MySQL → MySQL 自动预检…")
	p := m.preparePartitionsForRun(ctx)
	n := m.mysqlNative
	for _, issue := range p.Issues {
		if issue.Object.Kind == "view" && issue.Severity == "error" {
			report.Views.Total++
			report.Views.Failed++
			report.Views.Items = append(report.Views.Items, ObjectResult{ObjectKind: "view", Name: issue.Object.Name, SourceName: issue.Object.Name, SourceDDL: issue.Definition, Stage: "preflight", Error: issue.Reason})
		}
	}
	if p.FatalError != "" {
		m.log.Errorf("自动预检失败: %s", p.FatalError)
		return report
	}
	usable := slices.DeleteFunc(slices.Clone(n.order), func(name string) bool { return n.tables[name].Status == "blocked" })
	m.freezeDataValidation(ctx, usable)
	for _, f := range m.validationTables {
		if f.err != nil {
			t := n.tables[f.name]
			m.blockPartitionTable(t.PartitionTableResult, f.err)
		}
	}
	if len(n.order) > 0 {
		m.propagateNativeDependencies()
		usable = slices.DeleteFunc(usable, func(name string) bool { return m.partitionState.blocked[name] })
		p.CanStart = len(usable) > 0
	}
	m.log.Infof("MySQL %s → %s 自动预检：%d 张表，可执行 %d，阻止 %d", n.from.version, n.to.version, len(n.order), len(n.order)-len(m.partitionState.blocked), len(m.partitionState.blocked))
	for _, t := range p.Tables {
		for _, def := range t.TriggerDefiners {
			m.log.Infof("触发器执行账号 [%s] %s", t.SourceTable, def)
		}
		if t.Status == "blocked" {
			n.failed[repairID("table", t.TargetTable, t.TargetTable)] = fmt.Errorf("%s", t.Error)
		}
	}
	if err := m.beginNativeRepair(); err != nil {
		recordMetadataFailure(&report.Tables, err)
		return report
	}
	if !p.CanStart {
		m.log.Error("自动预检后没有可执行的表或视图")
		return report
	}
	if ctx.Err() != nil {
		return report
	}
	n.started = true
	m.logPreparationComplete(ctx)
	m.planSchemaMetrics(ctx, len(usable))
	tables := map[string]nativeMySQLObject{}
	for _, o := range n.objects {
		if o.stage == "table" {
			tables[o.SourceName] = o
		}
	}
	for _, name := range orderSelectedTableDrops(usable, n.foreignKeys) {
		if o, ok := tables[name]; ok {
			m.executeNative(ctx, &report, o)
		}
	}
	for _, o := range n.objects {
		if o.stage == "embedded" || o.stage == "alter" || o.stage == "view" {
			m.executeNative(ctx, &report, o)
		}
	}
	if !m.cfg.objectMode() && m.cfg.Content != "schema_only" && len(m.cfg.ViewNames) == 0 {
		m.copyNativeTables(ctx, &report)
	}
	MetricsFromContext(ctx).SetStage("objects")
	for _, o := range n.objects {
		if o.stage == "foreign_key" {
			m.executeNative(ctx, &report, o)
		}
	}
	return report
}

func (m *Migrator) finishNativeMySQL(ctx context.Context, report *MigrationReport) {
	n := m.mysqlNative
	if !n.started || ctx.Err() != nil {
		return
	}
	for _, name := range n.order {
		t := n.tables[name]
		if t.Status == "blocked" {
			continue
		}
		if t.failure == nil && t.schemaExecuted && len(t.ddl.ForeignKeys) > 0 && !slices.ContainsFunc(t.ddl.ForeignKeys, func(f nativeMySQLForeignKey) bool {
			return m.crossExcluded("foreign_key", name, f.Name) || n.failed[repairID("foreign_key", t.Target, f.TargetName)] != nil
		}) {
			ddl, err := nativeShowCreate(ctx, n.dst, n.to.schema, t.Target)
			if err == nil {
				err = verifyNativeMySQLDDL(t.ddl, ddl, true)
			}
			if err != nil {
				t.failure = err
				recordMetadataFailure(&report.Constraints, err)
			}
		}
		if t.failure == nil && m.cfg.Content != "schema_only" && !m.cfg.objectMode() {
			if why := repairDataVerificationFailure(*report, repair.Object{Table: t.Target, SourceTable: name, TargetName: t.Target, SourceName: name}); why != "" {
				t.failure = fmt.Errorf("表数据校验未通过: %s", why)
			}
		}
		if t.failure != nil || t.Status == "failed" || t.Status == "incomplete" {
			if t.failure == nil {
				t.failure = fmt.Errorf("%s", t.Error)
			}
			n.failed[repairID("table", t.Target, t.Target)] = t.failure
			t.Status, t.Error = "failed", t.failure.Error()
		} else if ctx.Err() == nil {
			t.Status = "succeeded"
		}
	}
	for _, o := range n.objects {
		if o.stage == "trigger" {
			m.executeNative(ctx, report, o)
		}
	}
	if ctx.Err() == nil {
		m.log.Donef("MySQL 同构迁移结束，建表 %d，数据表 %d，触发器 %d", report.Tables.Success, report.Data.Success, report.Triggers.Success)
	}
}

func (m *Migrator) copyNativeTable(ctx context.Context, t *nativeMySQLTable) error {
	ctx, finish := startTableCopy(ctx, t.SourceTable)
	defer finish()
	name := t.SourceTable
	if m.cfg.Content == "data_only" {
		n := m.mysqlNative
		if err := n.to.triggerAccess(ctx, n.dst, t.Target); err != nil {
			return fmt.Errorf("无法核对目标触发器: %w", err)
		}
	}
	if err := m.writer.(*target.MySQLWriter).CheckMySQLLoad(ctx, t.Target); err != nil {
		return err
	}
	if m.cfg.Content == "data_only" {
		if err := m.checkNativeAppend(ctx, t); err != nil {
			return err
		}
	}
	if t.Plan != nil {
		err := m.migratePartitionData(ctx, name)
		t.CommittedRows = t.committed
		if err != nil {
			return err
		}
		t.rowCheck = m.readPartitionRowCounts(ctx, t.PartitionTableResult)
	} else {
		if m.cfg.Content == "data_only" {
			count, err := m.writer.CountRows(ctx, t.Target)
			if err != nil {
				return err
			}
			if count != t.AppendBaseline {
				return fmt.Errorf("目标表 %s 追加前行数已变化，原 %d 当前 %d", t.Target, t.AppendBaseline, count)
			}
		}
		var err error
		t.CommittedRows, t.failedPage, err = m.copyNativeMySQLTable(ctx, name)
		if err != nil {
			return err
		}
		t.dataExecuted = true
		src, se := m.reader.CountRows(ctx, name)
		dst, de := m.writer.CountRows(ctx, t.Target)
		t.rowCheck = &partitionRowCheck{count: TableRowCount{Table: t.Target, Src: src, Dst: dst - t.AppendBaseline}, readErr: countReadError(se, de)}
		t.rowCheck.count.Match = t.rowCheck.readErr == nil && src == dst-t.AppendBaseline && src == t.CommittedRows
		if !t.rowCheck.count.Match {
			t.rowCheck.mismatch = fmt.Sprintf("行数不一致，源 %d，目标新增 %d，已提交 %d", src, dst-t.AppendBaseline, t.CommittedRows)
		}
	}
	if t.rowCheck.readErr != nil {
		return t.rowCheck.readErr
	}
	if !t.rowCheck.count.Match {
		return fmt.Errorf("%s", t.rowCheck.mismatch)
	}
	m.markDataValidationCopied(name)
	return nil
}

// Append follows source FK waves, without switching off the target's own
// checks. In a cycle, let the database enforce the constraints.
func (m *Migrator) copyNativeTables(ctx context.Context, report *MigrationReport) {
	n := m.mysqlNative
	if m.observeDataCopy != nil {
		m.observeDataCopy("", true)
		defer m.observeDataCopy("", false)
	}
	remaining := map[string]bool{}
	for _, name := range n.order {
		t := n.tables[name]
		if t.Status != "blocked" && t.failure == nil {
			remaining[name] = true
		}
	}
	MetricsFromContext(ctx).plan("data", len(remaining))
	for len(remaining) > 0 && ctx.Err() == nil {
		var batch []*nativeMySQLTable
		for _, name := range n.order {
			if !remaining[name] {
				continue
			}
			t := n.tables[name]
			if m.cfg.Content == "data_only" && slices.ContainsFunc(t.ddl.ForeignKeys, func(f nativeMySQLForeignKey) bool { return f.RefTable != name && remaining[f.RefTable] }) {
				continue
			}
			batch = append(batch, t)
		}
		if len(batch) == 0 {
			for _, name := range n.order {
				if remaining[name] {
					batch = append(batch, n.tables[name])
					break
				}
			}
		}
		var wg sync.WaitGroup
		queue := make(chan *nativeMySQLTable, len(batch))
		for _, t := range batch {
			delete(remaining, t.SourceTable)
			queue <- t
		}
		close(queue)
		for range min(len(batch), m.cfg.MaxParallel) {
			wg.Go(func() {
				for t := range queue {
					if ctx.Err() != nil {
						return
					}
					if m.observeDataCopy != nil {
						m.observeDataCopy(t.SourceTable, true)
					}
					t.failure = m.copyNativeTable(ctx, t)
					if m.observeDataCopy != nil {
						m.observeDataCopy(t.SourceTable, false)
					}
					m.stopMigrationTask(ctx, t.failure)
				}
			})
		}
		wg.Wait()
		for _, t := range batch {
			name := t.SourceTable
			if t.rowCheck != nil {
				report.addRowCount(name, t.Target, t.rowCheck.count, t.rowCheck.readErr, t.rowCheck.mismatch)
			}
			if t.failure == nil && !t.dataExecuted {
				continue
			}
			report.Data.Total++
			if err := t.failure; err != nil {
				report.Data.Failed++
				m.blockMigrationTable(name, "data", err)
				n.failed[repairID("table", t.Target, t.Target)] = err
				item := ObjectResult{ObjectKind: "data", Name: name, SourceName: name, Table: name, TargetName: t.Target, TargetTable: t.Target, TargetSchema: n.to.schema, CommittedRows: t.CommittedRows, FailedPage: t.failedPage, Stage: "execute", Error: err.Error()}
				report.Data.Items = append(report.Data.Items, item.withDriverError(err))
				m.log.Errorf("数据迁移 [%s] 失败: %v", name, err)
			} else {
				report.Data.Success++
				m.log.Dataf("行数核验 [%s] %s：源 %d，基线 %d，目标新增 %d，已提交 %d", name, strings.ToUpper(t.ReadStrategy), t.rowCheck.count.Src, t.AppendBaseline, t.rowCheck.count.Dst, t.CommittedRows)
			}
		}
	}
}
