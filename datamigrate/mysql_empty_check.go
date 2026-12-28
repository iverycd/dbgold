package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

type mysqlEmptyReader interface {
	FirstMySQLEmptyColumn(context.Context, string, []string) (string, error)
}

func (m *Migrator) checksMySQLEmptyText() bool {
	if m.reader.DBType() != "mysql" || m.cfg.objectMode() || len(m.cfg.ViewNames) != 0 {
		return false
	}
	if _, ok := partitionSourceReader(m.reader).(source.PartitionReader); !ok {
		return false
	}
	switch m.writer.DBType() {
	case "oracle", "dameng", "oscar", "sqlserver", "xugu":
		return true
	default:
		return source.IsPGFamily(m.writer.DBType())
	}
}

// Inspect only the selected, still eligible tables. The same source snapshot
// is used for the repair inventory, DDL generation and copy in this run.
func (m *Migrator) preflightMySQLEmptyText(ctx context.Context, p *PartitionPreflight) error {
	var ordinary []string
	for _, t := range p.Tables {
		if !m.partitionState.blocked[t.SourceTable] && t.Source == nil {
			ordinary = append(ordinary, t.SourceTable)
		}
	}
	var prepared map[string]sourceTableDDLResult
	if m.assessment != nil && m.isMySQLDameng() {
		for batch := range slices.Chunk(ordinary, partitionBatchSize) {
			m.loadAssessmentColumns(ctx, batch)
		}
	} else {
		var err error
		prepared, err = m.prewarmSourceTableDDL(ctx, ordinary, nil)
		if err != nil {
			return err
		}
	}

	checked := make(map[string]error)
	for _, t := range p.Tables {
		if m.partitionState.blocked[t.SourceTable] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		result, ok := prepared[t.SourceTable]
		if !ok {
			result.info, result.err = m.sourceTableDDLInfo(ctx, t.SourceTable)
		}
		err := result.err
		if err != nil {
			err = fmt.Errorf("读取表 %s 字符列定义失败: %w", t.SourceTable, err)
		} else if result.info == nil || len(result.info.Columns) == 0 {
			err = fmt.Errorf("表 %s 缺少列元数据", t.SourceTable)
		} else {
			err = m.checkMySQLEmptyTable(ctx, t, result.info.Columns, checked)
		}
		if err != nil {
			if isMigrationTaskError(err) {
				return err
			}
			m.blockPartitionTable(t, err)
		}
	}
	return ctx.Err()
}

func (m *Migrator) checkMySQLEmptyTable(ctx context.Context, t *PartitionTableResult, columns []source.ColumnInfo, checked map[string]error) error {
	checkData := m.cfg.Content != "schema_only" && (m.assessment == nil || m.assessment.scanSpecialValues)
	dataOnly := m.cfg.Content == "data_only"
	var existing map[string]string
	var existingErr error
	var atRisk []string
	for _, c := range columns {
		if !source.IsMySQLZeroLengthChar(c) {
			continue
		}
		emptyDefault := !dataOnly && c.Default != nil && *c.Default == ""
		if !checkData && !emptyDefault {
			continue
		}
		var decl string
		var risk error
		if dataOnly && !m.isOracle() {
			if existing == nil && existingErr == nil {
				if m.isMySQLDameng() {
					if _, err := m.planDamengTable(ctx, t.SourceTable); err != nil {
						return err
					}
				}
				existing, existingErr = target.MySQLEmptyColumnTypes(ctx, m.writer, m.assessmentTableName(t.SourceTable))
			}
			decl = existing[m.targetColumn(t.SourceTable, c.Name)]
			if existingErr != nil {
				risk = fmt.Errorf("无法读取目标列类型: %w", existingErr)
			}
		} else {
			decl = m.writer.Dialect().MapType(c, "mysql", m.cfg.columnTypeOptions())
		}
		if risk == nil {
			var seen bool
			risk, seen = checked[decl]
			if !seen {
				risk = target.CheckMySQLEmptyTarget(ctx, m.writer, decl)
				checked[decl] = risk
			}
		}
		if risk == nil {
			continue
		}
		if isMigrationTaskError(risk) {
			return risk
		}
		if emptyDefault {
			return fmt.Errorf("表 %s 列 %s 无法保留 DEFAULT '': %w", t.SourceTable, c.Name, risk)
		}
		if t.mysqlEmptyRisk == nil {
			t.mysqlEmptyRisk = make(map[string]error)
		}
		t.mysqlEmptyRisk[c.Name] = risk
		atRisk = append(atRisk, c.Name)
	}
	if len(atRisk) == 0 {
		return nil
	}
	reader, ok := partitionSourceReader(m.reader).(mysqlEmptyReader)
	if !ok {
		return fmt.Errorf("表 %s 列 %s 无法检查源数据中的空串", t.SourceTable, strings.Join(atRisk, ", "))
	}
	name, err := reader.FirstMySQLEmptyColumn(ctx, t.SourceTable, atRisk)
	if err != nil {
		return fmt.Errorf("表 %s 列 %s 检查源数据中的空串失败: %w", t.SourceTable, strings.Join(atRisk, ", "), err)
	}
	if name != "" {
		return fmt.Errorf("表 %s 列 %s 含空串，无法无损迁移: %w", t.SourceTable, name, t.mysqlEmptyRisk[name])
	}
	return nil
}
