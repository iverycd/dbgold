package datamigrate

import (
	"context"
	"fmt"
	"slices"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

type pgOracleFixedNumberWriter interface {
	InspectPGOracleDataTableNumbers(context.Context, string, []source.ColumnInfo, map[string]string, map[string]bool, bool) (map[string]valueconv.OracleColumn, error)
	CopyPGOracleDataWithNumbers(context.Context, string, []string, []string, [][]any, []valueconv.OracleColumn, bool) error
}

func (m *Migrator) inspectPGOracleDataNumbers(ctx context.Context, p *PGOraclePreflight, w pgOracleInspector, t source.PGTable, allowedTriggers map[string]string, running bool) error {
	table, cols := t.Info.TableName, t.Info.Columns
	name := m.objName(table)
	writable, ok := w.(pgOracleFixedNumberWriter)
	if !ok || p.objectOnly || p.viewOnly {
		return w.ValidatePGOracleDataTable(ctx, name, cols, allowedTriggers)
	}
	candidates := make(map[string]bool)
	for _, c := range cols {
		if typemap.PGOracleBaseType(c.DataType) == "numeric" && c.Precision == 0 && c.Scale == 0 &&
			c.RepairTargetType == "" && (c.Identity == "" || c.Identity == "0") && c.Extra != "auto_increment" &&
			m.fixedNumericNonRoutingColumn(table, c.Name) {
			candidates[c.Name] = true
		}
	}
	if len(candidates) == 0 {
		return w.ValidatePGOracleDataTable(ctx, name, cols, allowedTriggers)
	}
	bindings, err := writable.InspectPGOracleDataTableNumbers(ctx, name, cols, allowedTriggers, candidates, m.hasPartitionPlan(table))
	if err != nil || len(bindings) == 0 {
		return err
	}
	sourceNames := make([]string, 0, len(bindings))
	targetNumbers := make([]valueconv.OracleColumn, 0, len(bindings))
	for _, c := range cols {
		if dst, ok := bindings[c.Name]; ok {
			sourceNames = append(sourceNames, c.Name)
			targetNumbers = append(targetNumbers, dst)
			p.Issues = append(p.Issues, CompatibilityIssue{
				Object:   ObjectRef{Kind: "column", Table: table, Name: c.Name},
				Severity: "warning", Reason: fmt.Sprintf("列 %s 采用已有目标 NUMBER(%d,%d)", c.Name, dst.Precision, dst.Scale),
				Suggestion: "启动时逐值校验能否无损写入，写入前复核目标定义",
			})
		}
	}
	if !running {
		return nil
	}
	// All affected values are checked before the table becomes eligible for
	// any writes. The writer repeats exact conversion for each copied batch.
	p.CheckScope = "structure_and_numeric"
	m.log.Infof("正在校验表 %s 的数值列…", table)
	checked, err := m.checkPGOracleFixedNumbers(ctx, table, sourceNames, targetNumbers)
	p.RowsChecked += checked
	if err != nil {
		return err
	}
	if p.fixedNumbers == nil {
		p.fixedNumbers = make(map[string][]valueconv.OracleColumn)
	}
	p.fixedNumbers[table] = targetNumbers
	return nil
}

func (m *Migrator) checkPGOracleFixedNumbers(ctx context.Context, table string, columns []string, numbers []valueconv.OracleColumn) (int64, error) {
	// The projected PG stream is shared with PG → MySQL. It preserves the
	// driver's exact NUMERIC values and avoids OFFSET scans and unrelated LOBs.
	reader, ok := m.reader.(pgMySQLNumericStreamReader)
	if !ok {
		return 0, fmt.Errorf("源表 %s 缺少可验证的数值列读取能力", table)
	}
	batch := m.cfg.PageSize
	if batch <= 0 {
		batch = 2000
	}
	var checked int64
	err := reader.StreamPGMySQLNumericRows(ctx, table, columns, min(batch, 20000), func(names, _ []string, rows [][]any) error {
		if !slices.Equal(names, columns) {
			return fmt.Errorf("表 %s 数值校验的源列与计划不一致", table)
		}
		for _, row := range rows {
			if len(row) != len(columns) {
				return fmt.Errorf("表 %s 数值校验的行列数不一致", table)
			}
			checked++
			for i, v := range row {
				if v == nil {
					continue
				}
				dst := numbers[i]
				if _, e := valueconv.PGOracleFixedNumber(v, dst.Precision, dst.Scale); e != nil {
					return fmt.Errorf("列 %s 的数据不能无损迁移: %w", columns[i], e)
				}
			}
		}
		return nil
	})
	return checked, err
}
