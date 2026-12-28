package datamigrate

import (
	"fmt"

	"dbgold/datamigrate/valueconv"
)

// Preflight may have found only NULLs. Recheck the actual batch using the
// original MySQL names, before mapping them or handing rows to a writer.
func (m *Migrator) checkMySQLZeroCharRows(table string, cols []string, rows [][]any) error {
	if m.partitionState == nil || len(rows) == 0 {
		return nil
	}
	t := m.partitionState.tables[table]
	if t == nil || len(t.mysqlEmptyRisk) == 0 {
		return nil
	}
	for i, col := range cols {
		reason := t.mysqlEmptyRisk[col]
		if reason == nil {
			continue
		}
		for j, row := range rows {
			if i >= len(row) {
				return fmt.Errorf("表 %s 批内第 %d 行缺少列 %s", table, j+1, col)
			}
			if row[i] == nil {
				continue
			}
			if valueconv.OracleText(row[i]) != "" {
				return fmt.Errorf("表 %s 零长度列 %s 批内第 %d 行出现非空文本，请核对源表定义", table, col, j+1)
			}
			return fmt.Errorf("表 %s 列 %s 批内第 %d 行出现空串，已停止写入: %w", table, col, j+1, reason)
		}
	}
	return nil
}
