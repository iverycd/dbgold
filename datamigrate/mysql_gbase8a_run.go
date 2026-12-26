package datamigrate

import (
	"context"
	"fmt"
	"sync"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/valueconv"
)

func (m *Migrator) executeGBase8a(ctx context.Context) (MigrationReport, []ObjectResult) {
	report := newMigrationReport()
	m.log.Infof("开始 %s → GBase 8a 自动预检", gbase8aSourceLabel(m.reader.DBType()))
	run := m.planGBase8a(ctx, func(v PartitionCheckProgress) {
		if v.Total > 0 && (v.Checked%50 == 0 || v.Checked == v.Total) {
			m.log.Infof("已预检 %d/%d 张表", v.Checked, v.Total)
		}
	})
	p := run.preview
	report.PartitionMigration = p
	for _, issue := range p.Issues {
		name := issue.Object.Name
		if issue.Object.Table != "" {
			name = issue.Object.Table + "." + name
		}
		if issue.Severity == "warning" {
			table := issue.Object.Table
			if table == "" {
				table = issue.Object.Name
			}
			reason := issue.Reason
			if issue.Object.Table != "" {
				reason = issue.Object.Name + " " + reason
			}
			report.Warnings = append(report.Warnings, valueconv.MigrationWarning{Table: table, Column: issue.Column, Reason: reason, Count: 1, SourceDDL: issue.Definition})
			m.log.Warnf("预检 %s • %s", name, issue.Reason)
		} else {
			m.log.Errorf("预检阻止 %s • %s", name, issue.Reason)
		}
	}
	var names []string
	byName := map[string]*gbase8aTable{}
	for _, t := range run.tables {
		if t.result.Status == "blocked" {
			c := &report.Tables
			if m.cfg.Content == "data_only" {
				c = &report.Data
			}
			if m.cfg.objectMode() {
				for _, kind := range m.cfg.Objects {
					switch kind {
					case "indexes":
						m.recordGBase8a(&report.Indexes, t.failure("preflight", "", nil))
					case "comments":
						m.recordGBase8a(&report.Comments, t.failure("preflight", "", nil))
					}
				}
			} else {
				m.recordGBase8a(c, t.failure("preflight", "", nil))
			}
			continue
		}
		names = append(names, t.result.SourceTable)
		byName[t.result.SourceTable] = t
	}
	if !p.CanStart {
		m.log.Errorf("自动预检失败 • %s", p.FatalError)
		if len(run.objects) == 0 && len(m.cfg.ViewNames) > 0 {
			item := ObjectResult{Name: "视图预检", Stage: "preflight", Error: p.FatalError}
			m.recordGBase8a(&report.Views, item)
			return report, report.Views.Items
		}
		views := m.runGBase8aObjects(ctx, run, &report)
		return report, views
	}
	m.log.Infof("自动预检完成，可执行 %d 张表，阻止 %d 张表，告警 %d 项", len(names), len(run.tables)-len(names), len(report.Warnings))
	m.planSchemaMetrics(ctx, len(names))
	if !m.cfg.objectMode() && m.cfg.Content != "data_only" {
		for _, name := range orderSelectedTableDrops(names, run.foreignKeys) {
			t := byName[name]
			done := MetricsFromContext(ctx).table(name)
			item := m.createGBase8aTable(ctx, run, t)
			done()
			m.recordGBase8a(&report.Tables, item)
			if item.Error == "" && t.inlineComments > 0 {
				report.Comments.Total += t.inlineComments
				report.Comments.Success += t.inlineComments
			}
		}
	}
	var tables []*gbase8aTable
	for _, name := range names {
		if t := byName[name]; t.result.Error == "" {
			tables = append(tables, t)
		}
	}
	if !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 && m.cfg.Content != "schema_only" {
		m.copyGBase8aTables(ctx, run.reader, run.writer, tables, &report)
	}
	MetricsFromContext(ctx).SetStage("objects")
	for _, t := range tables {
		if t.result.Error != "" {
			continue
		}
		m.gbase8aTableObjects(ctx, run, t, &report)
		if t.result.Error == "" && t.result.SkippedRows == 0 {
			t.result.Status = "succeeded"
		}
	}
	views := m.runGBase8aObjects(ctx, run, &report)
	m.log.Donef("GBase 8a 迁移结束，建表成功 %d，数据完整迁移 %d，部分迁移 %d，行数校验 %d 张表", report.Tables.Success, report.Data.Success, report.Data.Incomplete, len(report.RowCounts))
	return report, views
}

func (m *Migrator) recordGBase8a(c *CategoryReport, item ObjectResult) {
	c.Total++
	if item.Error == "" {
		c.Success++
		return
	}
	c.Failed++
	c.Items = append(c.Items, item)
	m.log.Errorf("%s [%s] %s", item.Name, item.Stage, item.Error)
}

func (t *gbase8aTable) failure(stage, ddl string, err error) ObjectResult {
	p := t.result
	if err != nil {
		p.Error, p.Status = err.Error(), "failed"
	}
	obj := ObjectResult{Name: p.SourceTable, Table: p.SourceTable, TargetTable: p.TargetTable, Stage: stage, DDL: ddl, SourceDDL: p.sourceDefinition, Error: p.Error, CommittedRows: p.CommittedRows}
	if err != nil {
		obj = obj.withDriverError(err)
	}
	return obj
}

// Oracle and PostgreSQL sequence positions are separate from table DDL.
// Recheck the binding and range with fresh metadata before creating an
// AUTO_INCREMENT table, especially before deleting an existing target.
func (m *Migrator) recheckGBase8aSource(ctx context.Context, t *gbase8aTable) error {
	if !t.drop && t.autoColumn == "" {
		return nil
	}
	r := m.gbase8aSource()
	table := t.result.SourceTable
	current, err := r.GetTableSourceDDL(ctx, table)
	if err != nil {
		return err
	}
	if current != t.result.sourceDefinition {
		return fmt.Errorf("预检后源表定义或自增计数已变化，保留目标表")
	}
	if t.autoColumn == "" {
		return nil
	}
	if _, err := r.GBase8aTable(ctx, table); err != nil {
		return err
	}
	low, high, next, err := r.GBase8aAutoValues(ctx, table, t.autoColumn, current)
	if err != nil {
		return fmt.Errorf("复核源自增列 %s 失败: %w", t.autoColumn, err)
	}
	if low != t.autoRange.Min || high != t.autoRange.Max || next != t.autoRange.Next {
		return fmt.Errorf("预检后源自增列 %s 的范围或下一值已变化，保留目标表", t.autoColumn)
	}
	if high != "" && m.cfg.Content == "both" {
		return t.checkAutoRow(ctx, r, t.autoColumn, high)
	}
	return nil
}

func (m *Migrator) createGBase8aTable(ctx context.Context, run *gbase8aRun, t *gbase8aTable) ObjectResult {
	dst := t.result.TargetTable
	w := run.writer
	if err := t.part.CheckSource(ctx, run.reader); err != nil {
		return t.failure("preflight", "", err)
	}
	if err := m.recheckGBase8aSource(ctx, t); err != nil {
		return t.failure("preflight", "", err)
	}
	if t.drop {
		drop := "DROP TABLE " + w.Dialect().QualifyTable(w.Schema(), dst)
		m.log.DDL(drop)
		if err := w.DropTable(ctx, dst); err != nil {
			return t.failure("drop", drop, err)
		}
	}
	ddl := dialect.JoinSQL(t.create.Statements)
	m.log.DDL(ddl)
	if err := w.CreateTable(ctx, t.create.Statements); err != nil {
		return t.failure("create", ddl, err)
	}
	if err := w.VerifyGBase8aTable(ctx, dst, t.create); err != nil {
		return t.failure("verification", ddl, err)
	}
	if err := t.part.CheckTarget(ctx, w, dst); err != nil {
		return t.failure("verification", ddl, err)
	}
	return ObjectResult{}
}

type gbase8aDataTarget interface {
	gbase8aPartitionTarget
	CopyGBase8aBatchWithHooks(context.Context, string, []string, []string, [][]any, target.GBase8aBatchHooks) (int64, error)
}

type gbase8aCopyResult struct {
	item  ObjectResult
	count TableRowCount
	err   error
}

// DDL is ordered. Once it has succeeded, each table owns an independent
// stream, baseline and verification result. Reduce results in selection order.
func (m *Migrator) copyGBase8aTables(ctx context.Context, r gbase8aPartitionSource, w gbase8aDataTarget, tables []*gbase8aTable, report *MigrationReport) {
	metrics := MetricsFromContext(ctx)
	metrics.plan("data", len(tables))
	results := make([]gbase8aCopyResult, len(tables))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(len(tables), m.cfg.MaxParallel) {
		wg.Go(func() {
			for i := range jobs {
				results[i] = m.copyGBase8aTable(ctx, r, w, tables[i])
			}
		})
	}
	for i := range tables {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for i, t := range tables {
		res := results[i]
		if t.result.Status == "incomplete" {
			report.Data.Total++
			report.Data.Incomplete++
		} else {
			m.recordGBase8a(&report.Data, res.item)
		}
		src, dst := t.result.SourceTable, t.result.TargetTable
		detail := res.item.Error
		if n := t.result.SkippedRows; n > 0 {
			reason := fmt.Sprintf("整数值超出目标范围，已跳过 %d 行，数据不完整", n)
			if t.create.NativeAuto != "" && m.cfg.Content == "data_only" {
				reason += fmt.Sprintf("。目标表已有自增列 %s，后续写入前请核对下一编号，避免重用已跳过的 ID", t.create.NativeAuto)
			}
			report.Warnings = append(report.Warnings, valueconv.MigrationWarning{Table: src, Reason: reason, Count: n})
			m.log.Warnf("表 %s • %s", src, reason)
			if detail == "" {
				detail = reason
			}
		}
		if res.item.Stage == "copy" {
			report.addDataFailure(src, dst, copyError, res.err)
			continue
		}
		report.addRowCount(src, dst, res.count, res.err, detail)
		m.log.Dataf("表 %s 行数核对，源 %d，目标新增 %d，原有 %d，已提交 %d", src, res.count.Src, res.count.Dst, t.result.AppendBaseline, t.result.CommittedRows)
	}
	metrics.finishCounts(report.RowCounts)
}

func (m *Migrator) copyGBase8aTable(ctx context.Context, r gbase8aPartitionSource, w gbase8aDataTarget, t *gbase8aTable) gbase8aCopyResult {
	src, dst := t.result.SourceTable, t.result.TargetTable
	ctx, done := startTableCopy(ctx, src)
	defer done()
	batch := 0
	total, err := t.part.Copy(ctx, r, w, dst, t.columns, m.cfg.PageSize, func(leaf string, offset int64, rows [][]any) (int64, int64, error) {
		batch++
		return m.writeGBase8aPage(ctx, w, t, leaf, offset, rows)
	})
	if err != nil {
		item := t.failure("copy", "", err)
		item.FailedPage = batch
		return gbase8aCopyResult{item: item, err: err}
	}
	count, err := t.part.Verify(ctx, r, w, dst)
	result := gbase8aCopyResult{count: count}
	switch {
	case err != nil:
		if !t.part.countsRead {
			result.err = err
		}
		result.item = t.failure("verification", "", err)
	case t.result.SkippedRows > 0 && total == 0:
		result.item = t.failure("verification", "", fmt.Errorf("源表 %d 行全部因整数越界被跳过，未写入任何数据", count.Src))
	case t.result.SkippedRows > 0:
		// Verify has reconciled each leaf. Allow post-copy indexes while
		// retaining the incomplete table status and true row difference.
		t.result.Status = "incomplete"
	}
	return result
}

func (m *Migrator) gbase8aTableObjects(ctx context.Context, run *gbase8aRun, t *gbase8aTable, report *MigrationReport) {
	w := run.writer
	for _, idx := range t.indexes {
		ddl := dialect.JoinSQL(w.Dialect().IndexStatements(w.Schema(), idx))
		m.log.Index(ddl)
		var item ObjectResult
		if err := w.CreateIndex(ctx, idx); err != nil {
			t.result.Status, t.result.Error = "failed", err.Error()
			item = objectResultForError(idx.IndexName, ddl, err)
			item.Table, item.SourceDDL, item.Stage = t.result.SourceTable, t.result.sourceDefinition, "create"
		}
		m.recordGBase8a(&report.Indexes, item)
	}
	if !m.cfg.objectMode() {
		return
	}
	for _, c := range t.comments {
		c.TableName = t.result.TargetTable
		c.ColumnName = m.objName(c.ColumnName)
		var item ObjectResult
		if err := w.CreateComment(ctx, c); err != nil {
			t.result.Status, t.result.Error = "failed", err.Error()
			name := c.TableName
			if c.ColumnName != "" {
				name += "." + c.ColumnName
			}
			item = objectResultForError(name, "", err)
			item.Table, item.SourceDDL, item.Stage = t.result.SourceTable, t.result.sourceDefinition, "execute"
		}
		m.recordGBase8a(&report.Comments, item)
	}
}
