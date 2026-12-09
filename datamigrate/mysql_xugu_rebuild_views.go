package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

type xuguViewBackup struct {
	snapshot target.XuguRebuildView
	record   repair.Object
	ready    bool
}

func newXuguViewBackup(snapshot target.XuguRebuildView, sourceName string) (*xuguViewBackup, error) {
	restore, err := snapshot.RestoreStatements()
	if err != nil {
		return nil, err
	}
	obj := snapshot.Object
	drop := dialect.Statement{SQL: "DROP VIEW " + dialect.NewXugu().QualifyTable(obj.Schema, obj.Name) + " RESTRICT"}
	units := unitsFor(append([]dialect.Statement{drop}, restore...))
	for i := range units {
		units[i].Selected = false
	}
	return &xuguViewBackup{snapshot: snapshot, record: repair.Object{
		ID: repairID("xugu_view_backup", "", obj.Name), Kind: "view_backup", DiagnosticOnly: true,
		Name: obj.Name + "（虚谷原视图）", SourceName: sourceName, TargetName: obj.Name, Schema: obj.Schema,
		TargetOwner: snapshot.OwnerName, TargetOwnerID: snapshot.OwnerID,
		Status: "running", Units: units, DDL: drop.SQL, SuggestedDDL: dialect.JoinSQL(restore),
	}}, nil
}

func (m *Migrator) saveXuguViewBackup(b *xuguViewBackup) error {
	r := m.repairs
	r.mu.Lock()
	defer r.mu.Unlock()
	record := b.record
	record.Units = slices.Clone(record.Units)
	if i := r.objectPosition(record.ID); i >= 0 {
		r.objects[i] = record
	} else {
		r.appendObject(record)
	}
	return m.flushRepairObjectLocked(record)
}

func (m *Migrator) releaseMySQLXuguDependencies(ctx context.Context, table string, completed map[string]bool) error {
	s := m.xuguRebuild
	if s == nil || s.tables[table] == nil {
		return nil
	}
	return m.releaseXuguNodeDependents(ctx, s.tables[table], completed)
}

func (m *Migrator) releaseXuguNodeDependents(ctx context.Context, n *xuguRebuildNode, completed map[string]bool) error {
	s := m.xuguRebuild
	for _, dep := range n.dependents {
		child := s.nodes[dep.Dependent]
		if child.table != "" {
			if !completed[child.table] {
				err := m.migrationTableError(child.table)
				if err == nil {
					err = fmt.Errorf("表 %s 尚未重建", child.table)
				}
				return xuguRetainedDependency(dep, err)
			}
			continue
		}
		if child.err != nil {
			return xuguRetainedDependency(dep, child.err)
		}
		b := child.backup
		if b == nil {
			return xuguRetainedDependency(dep, fmt.Errorf("目标视图恢复记录不可用"))
		}
		if b.record.Units[0].Status == "succeeded" {
			continue
		}
		if err := m.releaseXuguNodeDependents(ctx, child, completed); err != nil {
			child.err = err
			m.blockMigrationObject(ObjectRef{Kind: "view", Name: child.view.name}, err)
			return xuguRetainedDependency(dep, err)
		}
		if err := m.dropXuguView(ctx, b); err != nil {
			child.err = err
			m.blockMigrationObject(ObjectRef{Kind: "view", Name: child.view.name}, err)
			return xuguRetainedDependency(dep, err)
		}
	}
	return nil
}

func (m *Migrator) dropXuguView(ctx context.Context, b *xuguViewBackup) error {
	b.record.Units[0].Status = "running"
	if err := m.saveXuguViewBackup(b); err != nil {
		return err
	}
	s := m.xuguRebuild
	dropErr := s.writer.DropXuguRebuildView(ctx, b.snapshot)
	if dropErr == nil {
		b.record.Units[0].Status = "succeeded"
		s.removed = append(s.removed, b)
	} else {
		b.record.Status = "failed"
		b.record.Units[0].Status = "failed"
		b.record.Units[0].Error, b.record.Error = dropErr.Error(), dropErr.Error()
		b.record.OriginalDriverError = failure.DriverDiagnostic(dropErr)
		b.record.Units[0].DriverError = b.record.OriginalDriverError
		var uncertain *target.XuguRebuildDropError
		if errors.As(dropErr, &uncertain) && (uncertain.OutcomeUnknown || uncertain.Dropped) {
			if uncertain.Dropped {
				b.record.Units[0].Status = "succeeded"
			} else {
				b.record.Status, b.record.Units[0].Status = "unknown", "unknown"
			}
			s.removed = append(s.removed, b)
		}
	}
	if dropErr == nil {
		m.log.DDLf("已临时移除虚谷视图 %s", xuguObjectLabel(b.snapshot.Object))
	}
	return errors.Join(dropErr, m.saveXuguViewBackup(b))
}

func (m *Migrator) executeMigrationView(ctx context.Context, original string, prepared source.ViewInfo) (string, error) {
	statements := m.writer.Dialect().ViewStatements(m.cfg.TargetSchema, prepared)
	viewDDL := dialect.JoinSQL(statements)
	s := m.xuguRebuild
	if s == nil || s.views[original] == nil || s.views[original].record.Units[0].Status != "succeeded" {
		return viewDDL, m.repairView(ctx, prepared)
	}
	b := s.views[original]
	if len(statements) != 1 {
		return viewDDL, fmt.Errorf("虚谷视图 %s 缺少可重建的源定义", prepared.ViewName)
	}
	create, err := b.snapshot.RebuildStatement(statements[0])
	if err != nil {
		return viewDDL, err
	}
	o := repair.Object{Kind: "view", Name: prepared.ViewName, TargetName: prepared.ViewName}
	err = m.captureRepairCall(ctx, o, []dialect.Statement{create}, func(ctx context.Context) error {
		return s.writer.CreateXuguRebuildView(ctx, b.snapshot, create)
	})
	if err != nil {
		return create.SQL, err
	}
	b.ready = true
	b.record.Status = "succeeded"
	for i := 1; i < len(b.record.Units); i++ {
		b.record.Units[i].Status = "skipped"
	}
	if err := m.saveXuguViewBackup(b); err != nil {
		m.stopMigrationTask(ctx, err)
		return create.SQL, err
	}
	return create.SQL, nil
}

func (m *Migrator) restoreMySQLXuguViews(ctx context.Context, report *MigrationReport) {
	s := m.xuguRebuild
	if s == nil || len(s.removed) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for i := len(s.removed) - 1; i >= 0; i-- {
		b := s.removed[i]
		if b.ready {
			continue
		}
		err := s.writer.RestoreXuguRebuildView(ctx, b.snapshot)
		outcome := "已恢复迁移前的目标视图"
		if err == nil {
			b.record.Status = "succeeded"
		} else {
			b.record.Status, b.record.RequiresReview = "failed", true
			outcome = fmt.Sprintf("恢复迁移前的目标视图失败：%v", err)
			b.record.Error = strings.TrimSpace(b.record.Error + "\n" + outcome)
			if b.record.OriginalDriverError == nil {
				b.record.OriginalDriverError = failure.DriverDiagnostic(err)
			}
		}
		for j := 1; j < len(b.record.Units); j++ {
			if err == nil {
				b.record.Units[j].Status = "succeeded"
			} else {
				b.record.Units[j].Status, b.record.Units[j].Error = "unknown", err.Error()
			}
		}
		if saveErr := m.saveXuguViewBackup(b); saveErr != nil {
			m.stopMigrationTask(ctx, saveErr)
			outcome += "；恢复结果无法持久化：" + saveErr.Error()
			err = errors.Join(err, saveErr)
		}
		m.recordXuguViewRestore(report, b, outcome, err)
	}
}

func (m *Migrator) recordXuguViewRestore(report *MigrationReport, b *xuguViewBackup, outcome string, err error) {
	m.log.Infof("虚谷视图 %s：%s", xuguObjectLabel(b.snapshot.Object), outcome)
	for i := range report.Views.Items {
		item := &report.Views.Items[i]
		if item.SourceName != b.record.SourceName {
			continue
		}
		item.Suggestion = strings.TrimSpace(item.Suggestion + "\n" + outcome)
		if err != nil {
			item.Suggestion += "；恢复 SQL 已保存至对象台账"
			if item.DriverError == nil {
				*item = item.withDriverError(err)
			}
		}
		return
	}
	if err != nil {
		report.Views.Total++
		report.Views.Failed++
		report.Views.Items = append(report.Views.Items, (ObjectResult{
			Name: b.snapshot.Object.Name, SourceName: b.record.SourceName, TargetName: b.snapshot.Object.Name,
			TargetSchema: b.snapshot.Object.Schema, DDL: b.record.SuggestedDDL, Stage: "execute", Error: outcome,
		}).withDriverError(err))
	}
}
