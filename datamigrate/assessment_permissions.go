package datamigrate

import (
	"context"
	"errors"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

const assessmentWriteRule = "target.table.write"

// The PG append planner has stronger requirements than an ordinary INSERT.
// Reuse the planner's finding once, including when no table is executable.
func (m *Migrator) assessPGPlan(b *assessmentBuilder, p *PGFamilyPreflight) {
	allBlocked := errors.Is(p.fatal, errPGFamilyAllBlocked)
	b.globalBlock = p.fatal != nil && !allBlocked
	var other []CompatibilityIssue
	for _, issue := range p.Issues {
		ref := issue.Object
		if allBlocked && ref.Kind == "metadata" && p.blocked[ref] == p.fatal {
			continue // the table summary already conveys this aggregate
		}
		var denial *target.PGAppendPermissionError
		if ref.Kind == "table" && errors.As(p.blocked[ref], &denial) {
			to := m.objName(ref.Name)
			b.put(AssessmentFinding{RuleID: "target.exists", Kind: "table", Name: ref.Name, Target: to, Status: "passed", Reason: "已确认追加目标表存在"})
			b.recordWrite(ref.Name, to, target.PermissionResult{Status: "blocked", Reason: denial.Error()})
			continue
		}
		other = append(other, issue)
	}
	b.plan(other, p.Objects, p.PartitionPreflight)
}

// The plan owns names and generated-column decisions. Reuse its column list
// without querying the source again or rerunning append compatibility checks.
func (m *Migrator) assessTablePermissions(ctx context.Context, b *assessmentBuilder, name, to string, info *source.TableDDLInfo) {
	if b.permissions == nil || ctx.Err() != nil || b.blocked(name) || b.writeChecked[name] {
		return
	}
	if b.tableCreator != nil && !b.createsPassed[name] {
		result := b.tableCreator.CanCreateTable(to)
		f := AssessmentFinding{Kind: "permission", RuleID: "target.table.create", Name: "目标建表权限", Table: name, Target: to, Status: result.Status, Reason: result.Reason}
		if result.Status != "passed" {
			f.Impact, f.Suggestion = "table", "请核对此目标表名的 CREATE 授权，处理后复评。"
			b.put(f)
			return
		}
		b.createsPassed[name] = true
		b.pass(f)
	}
	if m.cfg.Content == "schema_only" {
		return
	}
	if b.appendOnly && m.isPGFamilyMigration() {
		// A successful PG-family append plan already verified table privileges,
		// row security and the ability to read the baseline.
		b.recordWrite(name, to, target.PermissionResult{Status: "passed"})
		return
	}
	write := target.AssessmentWrite{
		Table: to, NewTable: !b.appendOnly,
		ChangeOwnerBeforeWrite: !b.appendOnly && m.cfg.ChangeOwner && !m.isPGFamilyMigration() &&
			(source.IsPGFamily(m.writer.DBType()) || m.isOscar()),
	}
	var columns []source.ColumnInfo
	if info != nil {
		columns = info.Columns
	}
	if m.mysqlNative != nil && m.mysqlNative.tables[name] != nil {
		columns = source.NativeMySQLWriteColumns(m.mysqlNative.tables[name].Columns)
	}
	if m.sqlServerSource != nil && m.sqlServerSource.tables[name].info != nil {
		columns = m.sqlServerSource.tables[name].info.Columns
	}
	for _, col := range columns {
		if m.isPGFamilyMigration() && col.Generated != "" {
			continue
		}
		write.Columns = append(write.Columns, m.targetColumn(name, col.Name))
		switch m.writer.DBType() {
		case "sqlserver":
			write.Identity = write.Identity || dialect.SQLServerHasIdentity(col, m.reader.DBType())
		case "dameng":
			write.Identity = write.Identity || col.Identity != "" || strings.EqualFold(col.Extra, "auto_increment")
		}
	}
	b.checkWrite(ctx, name, write)
}

func (b *assessmentBuilder) checkWrite(ctx context.Context, name string, op target.AssessmentWrite) {
	if ctx.Err() != nil || b.writeChecked[name] || b.blocked(name) || b.permissions == nil {
		return
	}
	result := b.permissions.CanWrite(ctx, op)
	if ctx.Err() == nil {
		b.recordWrite(name, op.Table, result)
	}
}

func (b *assessmentBuilder) recordWrite(name, to string, result target.PermissionResult) {
	if b.writeChecked[name] {
		return
	}
	if b.writeChecked == nil {
		b.writeChecked = make(map[string]bool)
	}
	b.writeChecked[name] = true
	f := AssessmentFinding{Kind: "permission", RuleID: assessmentWriteRule, Name: "目标写入权限", Table: name, Target: to, Status: result.Status, Reason: result.Reason}
	switch result.Status {
	case "passed":
		// A summary is for display only. A later comparison requires proof
		// for exactly the same source table, target mapping and rule.
		b.writesPassed++
		b.pass(f)
		return
	case "blocked":
		f.Impact = "table"
		f.Suggestion = "请核对该表及实际写入列所需的权限和写入限制，处理后用同一账号复评。"
	default:
		f.Status = "unchecked"
		f.Suggestion = "请管理员核对该表的有效授权、角色和目录可见性，复评仍无法确认时请人工核实。"
	}
	b.put(f)
}
