package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
)

var assessmentCatalogLabels = map[string]string{
	"primary_key": "主键", "index": "非主键索引", "foreign_key": "外键",
	"check": "CHECK 约束", "sequence": "序列及自增列", "trigger": "触发器",
}

// Driver errors may contain the executed statement, bind values or a DSN.
// Report only the access failure class, including in the coverage summary.
func catalogAssessmentError(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout"):
		return "读取源目录超时，未使用不完整的查询结果"
	case strings.Contains(msg, "denied") || strings.Contains(msg, "permission") || strings.Contains(msg, "privilege") || strings.Contains(msg, "权限") || strings.Contains(msg, "ora-01031"):
		return "源目录读取权限不足，未使用不完整的查询结果"
	default:
		return "读取源目录失败，未使用不完整的查询结果"
	}
}

func (b *assessmentBuilder) uncheckedCatalog(kind, status, reason string) {
	b.cover(kind, status, reason)
	b.put(AssessmentFinding{
		Kind: kind, Name: "源" + assessmentCatalogLabels[kind] + "目录", Status: "unchecked",
		RuleID: "source." + kind + ".catalog", Reason: reason, Suggestion: "请核对源库目录权限和驱动能力，单独复核对象",
	})
}

func (b *assessmentBuilder) relatedCoverage(kind string, tables, count int) {
	b.cover(kind, "checked", fmt.Sprintf("已核对 %d 张可评估表的源%s目录，返回 %d 个对象。", tables, assessmentCatalogLabels[kind], count))
}

func relatedFinding(kind, table, name string) AssessmentFinding {
	return AssessmentFinding{RuleID: "source." + kind + ".definition", Kind: kind, Table: table, Name: name}
}

// A successful generation is evidence of a source conversion only. It neither
// implies a successful write nor verifies any existing target constraints.
func (b *assessmentBuilder) relatedDefinition(f AssessmentFinding, unsupported string, generated bool) {
	switch {
	case unsupported != "":
		f.Status, f.Reason = "blocked", unsupported
		switch f.Kind {
		case "index", "primary_key":
			f.Suggestion = "核对目标数据库支持的索引类型、键列和唯一性。调整定义后重新评估，确认同一对象能生成目标定义。"
		case "foreign_key":
			f.Suggestion = "核对外键两端的字段映射、引用键和级联动作。调整后重新评估，确认同一外键能生成目标定义。"
		}
	case !generated:
		f.Status, f.Reason = "unchecked", "未生成独立的目标定义，需在迁移时结合目标表结构核实"
	default:
		b.pass(f)
		return
	}
	b.put(f)
}

func (m *Migrator) restrictAssessmentSQLServerScope(eligible map[string]bool) bool {
	r, ok := m.reader.(interface{ RestrictSQLServerMySQLAssessmentScope([]string) bool })
	return ok && r.RestrictSQLServerMySQLAssessmentScope(slices.Sorted(maps.Keys(eligible)))
}

func (m *Migrator) assessSourceIndex(ctx context.Context, b *assessmentBuilder, kind string, idx source.IndexInfo) {
	f := relatedFinding(kind, idx.TableName, idx.IndexName)
	x := m.targetPostIndex(ctx, idx)
	d := m.writer.Dialect()
	f.Target = dialect.IndexName(d, x)
	if idx.IsPrimary && m.writer.DBType() == "mysql" {
		f.Target = "PRIMARY"
	}
	if m.isSQLServerMySQL() {
		// Mirror skipSQLServerMySQLIndex without logging the source definition
		// or claiming that an assessment already executed the migration.
		if x.Unsupported != "" {
			label := "索引"
			if idx.IsPrimary {
				label = "主键"
			} else if idx.IsUnique {
				label = "唯一索引"
			}
			f.Status, f.Reason = "warning", "预计跳过"+label+"，"+x.Unsupported
			f.Suggestion = "核对键列、过滤条件和唯一性要求，避免直接去掉过滤条件而改变约束范围。调整后重新评估，确认同一索引能生成等价定义且不再跳过。"
			b.put(f)
			return
		}
		var changes []string
		if len(idx.SQLServerIncludedColumns) != 0 {
			changes = append(changes, "仅迁移键列，省略 INCLUDE 列 "+strings.Join(idx.SQLServerIncludedColumns, "、"))
		}
		if slices.Contains(idx.Descending, true) && strings.HasPrefix(m.sqlServerMySQLVersion, "5.7.") {
			changes = append(changes, "MySQL 5.7 忽略 DESC，按升序建立")
		}
		if len(changes) != 0 {
			f.Status, f.Reason = "warning", strings.Join(changes, "。")
			f.Suggestion = "核对覆盖列、排序方向和查询计划，避免将 INCLUDE 列直接并入唯一键。调整后重新评估同一索引，确认不再省略所需列或改变排序。"
			b.put(f)
			return
		}
	}
	b.relatedDefinition(f, x.Unsupported, x.Unsupported == "" && len(x.Columns) > 0 && len(d.IndexStatements(m.cfg.TargetSchema, x)) > 0)
}

func (m *Migrator) assessSourceForeignKey(b *assessmentBuilder, k source.FKInfo, eligible map[string]bool) {
	f := relatedFinding("foreign_key", k.TableName, k.ConstraintName)
	x := m.mappedMigrationForeignKey(k)
	f.Target = x.ConstraintName
	switch {
	case m.cfg.Mode == "exclude" && !eligible[k.RefTable] && matchesAny(k.RefTable, parsePatterns(m.cfg.Filter)):
		f.Status, f.Reason = "warning", "引用表 "+k.RefTable+" 已排除，预计跳过外键"
		f.Suggestion = "确认引用关系是否需要保留。调整范围后重新评估，确认两端表都在范围内且该外键可以生成。"
	case m.isSQLServerMySQL() && x.Unsupported != "":
		f.Status, f.Reason = "warning", "预计跳过外键，"+x.Unsupported
		f.Suggestion = "确认引用键及删除、更新动作的业务要求，避免直接去掉引用动作。调整后重新评估，确认同一外键能生成等价定义且不再跳过。"
	case b.blocked(k.RefTable):
		f.Status, f.Reason = "blocked", "外键依赖已受阻的表 "+k.RefTable
	case x.Unsupported == "" && !eligible[k.RefTable] && (m.isSQLServerMySQL() || m.isPGXugu()):
		f.Status, f.Reason = "warning", "外键引用本次范围外的表 "+k.RefTable+"，未核对目标引用表和引用键"
		f.Suggestion = "请单独确认引用表及引用键在目标库可用，或将两端表纳入评估后复核该外键。"
	default:
		b.relatedDefinition(f, x.Unsupported, x.Unsupported == "" && len(x.Columns) > 0 && len(x.Columns) == len(x.RefColumns) && len(m.migrationForeignKeyStatements(x)) > 0)
		return
	}
	b.put(f)
}

func (m *Migrator) assessSourceSequence(ctx context.Context, b *assessmentBuilder, seq source.SequenceInfo) {
	if m.isSQLServerMySQL() {
		seq = m.sqlServerMySQLSequenceForRun(ctx, seq)
		if seq.Unsupported != "" {
			// Schema preflight already reports non-equivalent IDENTITY columns.
			return
		}
	}
	x := m.targetSequence(seq)
	f := relatedFinding("sequence", seq.TableName, seq.ColumnName)
	f.Target = x.ColumnName
	if seq.Native != nil {
		f.Name, f.Target = seq.Native.Name, x.Native.Name
	}
	b.relatedDefinition(f, x.Unsupported, x.Unsupported == "" && len(m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, x, "")) > 0)
}

func (m *Migrator) assessSourceTriggers(ctx context.Context, b *assessmentBuilder, eligible map[string]bool) {
	n := 0
	add := func(t source.TriggerInfo, err error) {
		if !eligible[t.TableName] {
			return
		}
		n++
		f := relatedFinding("trigger", t.TableName, t.Name)
		if err != nil {
			b.relatedDefinition(f, err.Error(), false)
		} else {
			b.pass(f)
		}
	}
	switch {
	case m.mysqlDMTriggerRequested():
		m.prepareMySQLDamengTriggers(ctx)
		if m.mysqlDMTriggerError != nil {
			b.uncheckedCatalog("trigger", "failed", catalogAssessmentError(m.mysqlDMTriggerError))
			return
		}
		for _, tr := range m.mysqlDMTriggers {
			add(tr.source, tr.err)
		}
	case m.reader.DBType() == "mysql" && source.IsPGFamily(m.writer.DBType()) && m.mysqlPGTriggerRequested():
		m.prepareMySQLPGTriggers(ctx)
		if m.mysqlPGTriggerError != nil {
			b.uncheckedCatalog("trigger", "failed", catalogAssessmentError(m.mysqlPGTriggerError))
			return
		}
		for _, tr := range m.mysqlPGTriggers {
			add(tr.source, tr.err)
		}
	default:
		b.cover("trigger", "unsupported", "当前路径不支持单独核对源触发器")
		return
	}
	b.relatedCoverage("trigger", len(eligible), n)
}
