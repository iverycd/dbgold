package datamigrate

import (
	"context"
	"strings"

	"dbgold/datamigrate/source"
)

func (m *Migrator) assessmentTableName(name string) string {
	to := m.objName(name)
	if m.writer.DBType() == "dameng" && !m.isDamengNative() {
		// The DM dialect quotes uppercase table names, even for a lowercase source.
		return strings.ToUpper(to)
	}
	return to
}

// Only prefetch ordinary tables. Partition planning has already frozen the
// definitions of partition roots. Errors and missing names fall through to the
// usual per-table reader so one bad table cannot block the rest of the batch.
func (m *Migrator) loadAssessmentColumns(ctx context.Context, batch []string) {
	r, ok := m.reader.(interface {
		AssessmentTableDDLInfos(context.Context, []string) (map[string]*source.TableDDLInfo, error)
	})
	if !ok || !m.isMySQLDameng() || ctx.Err() != nil {
		return
	}
	var missing []string
	m.sourceDDLCache.mu.Lock()
	for _, name := range batch {
		if m.sourceDDLCache.tables[name] == nil && m.dmPlans[name] == nil {
			missing = append(missing, name)
		}
	}
	m.sourceDDLCache.mu.Unlock()
	if len(missing) == 0 {
		return
	}
	infos, err := r.AssessmentTableDDLInfos(ctx, missing)
	if err != nil || ctx.Err() != nil {
		return
	}
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	for _, name := range missing {
		if info := infos[name]; info != nil && info.TableName == name && len(info.Columns) > 0 {
			m.sourceDDLCache.tables[name] = cloneSourceTableDDLInfo(info)
		}
	}
}

// A successful catalog query confirms both matches and absences. On error
// leave the batch unknown so assessExisting can check each name independently.
func (m *Migrator) loadAssessmentTargets(ctx context.Context, b *assessmentBuilder, ready []string) {
	w, ok := m.writer.(interface {
		AssessmentExistingTables(context.Context, []string) (map[string]bool, error)
	})
	if !ok || !m.isMySQLDameng() || ctx.Err() != nil {
		return
	}
	var targets []string
	for _, name := range ready {
		if _, known := b.targets[name]; !known {
			targets = append(targets, m.assessmentTableName(name))
		}
	}
	if len(targets) == 0 {
		return
	}
	existing, err := w.AssessmentExistingTables(ctx, targets)
	if err != nil || ctx.Err() != nil {
		return
	}
	for _, name := range ready {
		if _, known := b.targets[name]; !known {
			b.targets[name] = assessmentTarget{exists: existing[m.assessmentTableName(name)]}
		}
	}
}
