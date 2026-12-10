package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

type damengDataNumberWriter interface {
	ConfigureDamengDataNumbers(map[string]map[string]target.DamengDataNumber)
}

func (m *Migrator) canPlanDamengDataNumbers() bool {
	return m.cfg.Content == "data_only" && !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 &&
		m.cfg.MigrationPurpose != "cdc" && (m.isOracleDameng() || m.isOscarDameng())
}

func (m *Migrator) hasDamengDataNumbers(table string) bool {
	p := m.dmPlans[table]
	return p != nil && len(p.numbers) != 0
}

func (m *Migrator) planDamengDataNumbers(ctx context.Context, p *damengTablePlan, opt dialect.TypeOpt, manual bool) (bool, error) {
	if !m.canPlanDamengDataNumbers() {
		return false, nil
	}
	candidates := map[string]bool{}
	table := p.source.TableName
	for _, c := range p.source.Columns {
		if c.Precision != 0 || c.Scale != 0 || c.RepairTargetType != "" || c.Generated != "" ||
			c.Extra == "auto_increment" || c.Identity != "" || c.IdentityInfo != nil || strings.Contains(c.DataType, "(") {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(c.DataType)) {
		case "NUMBER", "NUMERIC", "DECIMAL", "DEC":
			if m.fixedNumericNonRoutingColumn(table, c.Name) {
				candidates[p.columns[c.Name]] = true
			}
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	if _, ok := m.writer.(damengDataNumberWriter); !ok {
		return false, nil
	}
	info := *p.target
	info.TableName = m.objName(table)
	inspectionCtx := m.targetConstraintContext(ctx)
	var err error
	if m.isOracleDameng() {
		planner, ok := m.writer.(interface {
			PlanOracleDamengDataNumbers(context.Context, *source.TableDDLInfo, dialect.TypeOpt, map[string]bool, bool) (map[string]target.DamengDataNumber, error)
		})
		if !ok {
			return false, nil
		}
		if manual {
			if err := prepareOracleDamengWriter(ctx, m.writer, []*source.TableDDLInfo{&info}, opt); err != nil {
				return true, err
			}
		}
		p.numbers, err = planner.PlanOracleDamengDataNumbers(inspectionCtx, &info, opt, candidates, m.hasPartitionPlan(table))
		if err == nil && manual && len(p.numbers) != 0 {
			if checker, ok := m.writer.(interface {
				ValidateOracleDamengLoadTriggers(context.Context, *source.TableDDLInfo) error
			}); ok {
				err = checker.ValidateOracleDamengLoadTriggers(ctx, &info)
			}
		}
	} else {
		planner, ok := m.writer.(interface {
			PlanOscarDamengDataNumbers(context.Context, *source.TableDDLInfo, map[string]bool, bool) (map[string]target.DamengDataNumber, error)
		})
		if !ok {
			return false, nil
		}
		p.numbers, err = planner.PlanOscarDamengDataNumbers(inspectionCtx, &info, candidates, m.hasPartitionPlan(table))
	}
	return true, err
}

func (m *Migrator) inspectDamengDataNumbers(ctx context.Context, preflight *PartitionPreflight) {
	opt := dialect.TypeOpt{CharInLength: m.cfg.CharInLength, UseNvarchar2: m.cfg.UseNvarchar2}
	for _, t := range preflight.Tables {
		if t.Status == "blocked" {
			continue
		}
		p, err := m.planDamengTable(ctx, t.SourceTable)
		if err == nil {
			_, err = m.planDamengDataNumbers(ctx, p, opt, true)
		}
		if ctx.Err() != nil || isMigrationTaskError(err) {
			if ctx.Err() != nil {
				err = context.Cause(ctx)
			}
			preflight.Ready, preflight.CanStart, preflight.FatalError = false, false, err.Error()
			return
		}
		if err != nil {
			m.blockPartitionTable(t, err)
			continue
		}
		for _, c := range p.source.Columns {
			if number, ok := p.numbers[p.columns[c.Name]]; ok {
				preflight.Issues = append(preflight.Issues, CompatibilityIssue{
					Object: tableRef(t.SourceTable), Severity: "warning",
					Reason:     fmt.Sprintf("列 %s 按目标已有 %s 迁移", c.Name, number),
					Suggestion: "任务启动后逐值检查是否可无损写入",
				})
			}
		}
	}
	if len(preflight.Tables) != 0 {
		preflight.CanStart = slices.ContainsFunc(preflight.Tables, func(t *PartitionTableResult) bool { return t.Status != "blocked" })
	}
}

func (m *Migrator) preflightDamengDataNumberValues(ctx context.Context, tables []string, failed map[string]bool, report *MigrationReport) bool {
	writer, ok := m.writer.(damengDataNumberWriter)
	if !ok {
		return true
	}
	approved := make(map[string]map[string]target.DamengDataNumber)
	for _, table := range tables {
		if failed[table] || m.migrationTableBlocked(table) || !m.hasDamengDataNumbers(table) {
			continue
		}
		p := m.dmPlans[table]
		m.log.Infof("正在校验表 [%s] 的定点数值列…", table)
		checked, err := m.scanDamengDataNumbers(ctx, table, p)
		if err == nil && m.isOracleDameng() && !m.hasPartitionPlan(table) {
			p.numberBaseline, err = m.writer.CountRows(ctx, m.objName(table))
			if err != nil {
				err = fmt.Errorf("读取目标表追加前行数: %w", err)
			}
		}
		if ctx.Err() != nil || m.stopMigrationTask(ctx, err) {
			return false
		}
		if err != nil {
			failed[table], m.dmBlocked[table] = true, true
			m.blockMigrationTable(table, "preflight", err)
			item := objectResultForError(table, "", err)
			item.TargetTable, item.Stage = m.objName(table), "preflight"
			report.Tables.Total = len(tables)
			report.Tables.Failed++
			report.Tables.Items = append(report.Tables.Items, item)
			m.log.Errorf("数值预检 [%s]，跳过该表: %v", table, err)
			continue
		}
		approved[m.objName(table)] = p.numbers
		for _, c := range p.source.Columns {
			if number, ok := p.numbers[p.columns[c.Name]]; ok {
				reason := fmt.Sprintf("采用目标已有 %s，无损校验通过，共检查 %d 行", number, checked)
				report.Warnings = append(report.Warnings, valueconv.MigrationWarning{Table: table, Column: c.Name, Reason: reason, Count: 1})
				m.log.Infof("数值预检 [%s.%s] %s", table, c.Name, reason)
			}
		}
	}
	if len(approved) != 0 {
		writer.ConfigureDamengDataNumbers(approved)
	}
	return true
}

func (m *Migrator) scanDamengDataNumbers(ctx context.Context, table string, p *damengTablePlan) (int64, error) {
	names := make([]string, 0, len(p.numbers))
	for _, c := range p.source.Columns {
		if _, ok := p.numbers[p.columns[c.Name]]; ok {
			names = append(names, c.Name)
		}
	}
	databaseType := m.reader.DBType()
	var checked int64
	batch := m.damengDataNumberBatchSize()
	consume := func(columns, types []string, rows [][]any) error {
		positions := make([]int, len(names))
		for i, name := range names {
			positions[i] = slices.Index(columns, name)
			if positions[i] < 0 || positions[i] >= len(types) {
				return fmt.Errorf("数值预检缺少源列 %s.%s 的名称或类型", table, name)
			}
			typ := types[positions[i]]
			base := typemap.OracleDamengBaseType(typ)
			if databaseType == "oscar" {
				base = source.OscarDamengColumnType(typ)
			}
			switch base {
			case "NUMBER", "NUMERIC", "DECIMAL", "DEC":
			default:
				return fmt.Errorf("表 %s 列 %s 的源数值类型已变为 %s，请重新预检", table, name, typ)
			}
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(row) != len(columns) {
				return fmt.Errorf("表 %s 数值预检返回的行宽与列数不一致", table)
			}
			for i, name := range names {
				index := positions[i]
				number := p.numbers[p.columns[name]]
				if err := valueconv.ValidateDamengDataNumber(row[index], databaseType, types[index], number.Precision, number.Scale); err != nil {
					return fmt.Errorf("列 %s 的数据不能无损写入 %s: %w", name, number, err)
				}
			}
			checked++
		}
		return nil
	}
	var err error
	switch reader := m.reader.(type) {
	case interface {
		StreamDamengNumericRows(context.Context, string, []string, int, func([]string, []string, [][]any) error) error
	}:
		err = reader.StreamDamengNumericRows(ctx, table, names, batch, consume)
	case oscarDamengTableStream:
		err = reader.StreamOscarDamengTable(ctx, table, batch, consume)
	default:
		err = m.streamOracleDamengRows(ctx, table, batch, consume)
	}
	return checked, err
}

func (m *Migrator) damengDataNumberBatchSize() int {
	batch := m.copyPageSize()
	if batch <= 0 {
		return 2000
	}
	return min(batch, 20000)
}

func (m *Migrator) streamOracleDamengRows(ctx context.Context, table string, batch int, consume func([]string, []string, [][]any) error) error {
	reader, ok := m.reader.(interface {
		StreamPartitionRows(context.Context, string, int, func([]string, []string, [][]any) error) error
	})
	if !ok {
		return fmt.Errorf("源表 %s 缺少固定游标读取能力", table)
	}
	return reader.StreamPartitionRows(ctx, table, batch, consume)
}

func (m *Migrator) migrateOracleDamengNumberTable(ctx context.Context, table string) error {
	p := m.dmPlans[table]
	for _, frozen := range m.validationTables {
		if frozen.name == table && frozen.err != nil {
			return dataCheckError{verificationError, frozen.err}
		}
	}
	count, err := m.writer.CountRows(ctx, m.objName(table))
	if err != nil {
		m.stopMigrationTask(ctx, err)
		return dataCheckError{rowCountError, countReadError(nil, err)}
	}
	if count != p.numberBaseline {
		return dataCheckError{verificationError, fmt.Errorf("目标表 %s 行数已偏离追加前基线，冻结=%d 当前=%d", table, p.numberBaseline, count)}
	}
	var committed int64
	err = m.streamOracleDamengRows(ctx, table, m.damengDataNumberBatchSize(), func(columns, types []string, rows [][]any) error {
		mapped := make([]string, len(columns))
		for i, col := range columns {
			mapped[i] = m.targetColumn(table, col)
		}
		if err := m.copyTableBatch(ctx, m.objName(table), mapped, types, rows); err != nil {
			return err
		}
		committed += int64(len(rows))
		return nil
	})
	if err != nil {
		m.stopMigrationTask(ctx, err)
		return fmt.Errorf("表 %s 已提交 %d 行: %w", table, committed, err)
	}
	p.numberCommitted = committed
	m.log.Dataf("迁移 %s: %d 行 ... OK", table, committed)
	return nil
}
