package datamigrate

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"dbgold/datamigrate/source"
)

// Preflight restores the original reader before the assessment runs. Use the
// saved logical roots directly, never the reader's schema-wide catalogs.
func (m *Migrator) assessPGXuguRelated(ctx context.Context, b *assessmentBuilder, eligible map[string]bool) {
	var tables map[string]*source.PGTable
	if m.partitionState != nil {
		tables = m.partitionState.pgXuguTables
	}
	counts := map[string]int{}
	checked, unique := 0, 0
	for _, name := range slices.Sorted(maps.Keys(eligible)) {
		if ctx.Err() != nil {
			return
		}
		t := tables[name]
		if t == nil || t.Info.TableName != name {
			b.put(AssessmentFinding{
				Kind: "metadata", Name: "源关联对象快照", Table: name, Status: "unchecked", RuleID: "source.snapshot",
				Reason: "本次预检缺少匹配的源表快照，未补查全库目录", Suggestion: "请核对源表身份和目录权限后重新评估",
			})
			continue
		}
		checked++
		for _, idx := range t.Indexes {
			if ctx.Err() != nil {
				return
			}
			if idx.TableName != name {
				continue
			}
			kind := "index"
			if idx.IsPrimary {
				kind = "primary_key"
			} else if idx.IsUnique {
				unique++
			}
			counts[kind]++
			// The preflight already attached the conversion warning to
			// this table. Do not turn it into a second risk or a clean pass.
			if !idx.PGXuguNullFilteredUnique {
				m.assessSourceIndex(ctx, b, kind, idx)
			}
		}
		for _, fk := range t.ForeignKeys {
			if ctx.Err() != nil {
				return
			}
			if fk.TableName != name {
				continue
			}
			counts["foreign_key"]++
			m.assessSourceForeignKey(b, fk, eligible)
		}
		// preparePGXuguTables validated each CHECK before allowing the
		// table to proceed. Keep only its identity, never the expression.
		for _, check := range t.Checks {
			counts["check"]++
			f := relatedFinding("check", name, check.Name)
			f.Target = m.objName(check.Name)
			b.pass(f)
		}
	}
	for _, kind := range []string{"primary_key", "index", "foreign_key", "check"} {
		if checked > 0 {
			reason := fmt.Sprintf("从 %d 张可评估表的预检快照核对了 %d 个源%s", checked, counts[kind], assessmentCatalogLabels[kind])
			if kind == "index" {
				reason += fmt.Sprintf("，其中 %d 个唯一键", unique)
			}
			b.cover(kind, "checked", reason+"。")
		}
		if missing := len(eligible) - checked; missing > 0 {
			b.cover(kind, "failed", fmt.Sprintf("%d 张表缺少本次预检快照，未读取全库目录。", missing))
		}
	}
	b.cover("sequence", "not_applicable", "随表结构处理关联的 IDENTITY 列，不单独迁移源序列")
}
