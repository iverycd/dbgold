package datamigrate

import (
	"context"
	"fmt"
	"slices"

	"dbgold/datamigrate/source"
)

func (m *Migrator) readPGXuguViews(ctx context.Context, names []string) ([]source.ViewInfo, error) {
	if len(names) == 0 {
		return nil, nil
	}
	snap, err := m.loadPGXuguSnapshot(ctx, []string{}, names)
	if err != nil {
		return nil, err
	}
	return snap.Views, nil
}

func (m *Migrator) preparePGXuguView(ctx context.Context, v source.ViewInfo) (source.ViewInfo, error) {
	if v.Unsupported != "" {
		return v, fmt.Errorf("%s", v.Unsupported)
	}
	deps, err := migrationViewDependencies(v.Definition, "postgres")
	if err != nil {
		return v, err
	}
	relations := make(map[string][]source.ColumnInfo, len(deps))
	for _, table := range deps {
		info, err := m.sourceTableDDLInfo(ctx, table)
		if err != nil {
			return v, err
		}
		if info == nil || len(info.Columns) == 0 {
			return v, fmt.Errorf("视图依赖 %s 的列元数据不可见", table)
		}
		relations[table] = info.Columns
	}
	v.Definition, _, err = translatePGViewForTarget(v, m.dmSourceSchema, m.cfg.TargetSchema, relations, m.objName, false, true)
	v.ViewName = m.objName(v.ViewName)
	return v, err
}

func (m *Migrator) preflightPGXuguViews(ctx context.Context, p *PartitionPreflight) {
	views, err := m.readPGXuguViews(ctx, m.cfg.ViewNames)
	if err != nil {
		p.Ready, p.FatalError = false, err.Error()
		return
	}
	for _, name := range m.cfg.ViewNames {
		index := slices.IndexFunc(views, func(v source.ViewInfo) bool { return v.ViewName == name })
		var definition string
		if index < 0 {
			err = fmt.Errorf("所选视图不存在或不可见")
		} else {
			definition = views[index].Definition
			_, err = m.preparePGXuguView(ctx, views[index])
		}
		if err == nil {
			p.CanStart = true
			continue
		}
		p.Ready = false
		p.Issues = append(p.Issues, CompatibilityIssue{Object: ObjectRef{Kind: "view", Name: name}, Severity: "error", Reason: err.Error(), Definition: definition})
	}
}
