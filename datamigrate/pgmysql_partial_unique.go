package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
)

// A normal MySQL unique index permits duplicate keys that contain NULL.
// A PG unique index with only a first-key IS NOT NULL predicate imposes
// exactly that uniqueness, provided the PG index uses ordinary NULL semantics.
func equivalentPGMySQLPartialUnique(idx source.IndexInfo, preserveCase bool) bool {
	if !idx.IsUnique || idx.IsPrimary || idx.Method != "btree" || idx.Unsupported != "部分索引" || len(idx.Columns) == 0 {
		return false
	}
	tokens, err := sqlsyntax.Lex(idx.Definition)
	if err != nil {
		return false
	}
	depth := 0
	for i, tok := range tokens {
		switch {
		case tok.Is("("):
			depth++
		case tok.Is(")"):
			depth--
		case depth == 0 && tok.Is("WHERE"):
			predicate := tokens[i+1:]
			for len(predicate) > 2 && predicate[0].Is("(") && predicate[len(predicate)-1].Is(")") {
				predicate = predicate[1 : len(predicate)-1]
			}
			return len(predicate) == 4 && (predicate[0].Kind == 'i' || predicate[0].Kind == 'q') &&
				predicate[0].Identifier(preserveCase) == idx.Columns[0] &&
				predicate[1].Is("IS") && predicate[2].Is("NOT") && predicate[3].Is("NULL")
		}
	}
	return false
}

func (m *Migrator) planPGMySQLIndex(idx source.IndexInfo, database string, dia *dialect.MySQLDialect) PlannedObject {
	target := mappedPGIndex(idx, m.objName)
	obj := PlannedObject{Object: idxRef(idx), Target: target.IndexName, Stage: "index"}
	if idx.Unsupported == "" {
		obj.Statements = dia.IndexStatements(database, target)
	}
	return obj
}

func (m *Migrator) validatePGMySQLPartialUniqueRows(ctx context.Context, p *PGMySQLPreflight, db *sql.DB, log *Logger) {
	if !p.CanStart || p.globalError || m.cfg.Content == "schema_only" || p.viewOnly || p.objectOnly ||
		m.cfg.Content == "data_only" && m.cfg.skipTargetConstraintChecks() {
		return
	}
	var finish func(error, []CompatibilityIssue)
	start := len(p.Issues)
	for _, table := range p.tables {
		if p.objectBlocked(tableRef(table.Info.TableName)) {
			continue
		}
		for _, idx := range table.Indexes {
			if !idx.PGMySQLNullFilteredUnique {
				continue
			}
			if finish == nil {
				finish = startPGMySQLPreparationStage(ctx, log, "校验部分唯一索引数据")
			}
			if err := m.checkPGMySQLPartialUniqueRows(ctx, p, db, table, idx); err != nil {
				if m.stopMigrationTask(ctx, err) {
					p.add(ObjectRef{Kind: "metadata", Name: idx.IndexName}, err.Error(), false)
					finish(err, p.Issues[start:])
					return
				}
				p.add(idxRef(idx), fmt.Sprintf("索引 %s: %v", idx.IndexName, err), true)
				p.Issues[len(p.Issues)-1].Definition = idx.Definition
				break
			}
		}
	}
	if finish != nil {
		finish(nil, p.Issues[start:])
	}
}

func (m *Migrator) checkPGMySQLPartialUniqueRows(ctx context.Context, p *PGMySQLPreflight, db *sql.DB, table source.PGTable, idx source.IndexInfo) error {
	// Reuse the normal exact value converter and MySQL's own key weights
	// before creating any target object. Project only the participating key
	// columns for comparison and ignore rows outside the source predicate.
	keyTable := table
	keyTable.Info.Columns = make([]source.ColumnInfo, 0, len(idx.Columns))
	keyCols := make(map[string]bool, len(idx.Columns))
	positions := make([]int, 0, len(idx.Columns))
	for _, column := range idx.Columns {
		found := false
		for i, c := range table.Info.Columns {
			if c.Name == column {
				keyTable.Info.Columns = append(keyTable.Info.Columns, c)
				keyCols[column] = true
				positions = append(positions, i)
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("未找到索引列 %s", column)
		}
	}
	seen := map[[32]byte]bool{}
	checkKeys := func(cols []string, _ []string, rows [][]any) error {
		converted, err := convertPGPage(keyTable, cols, rows)
		if err != nil {
			return err
		}
		weighted, _, err := inspectPGTextPage(ctx, db, keyTable, p.textRules[table.Info.TableName], converted, keyCols, p.Target.MaxAllowedPacket)
		if err != nil {
			return err
		}
		for _, row := range weighted {
			key, valid, err := pgKey(row, keyTable.Info.Columns, idx.Columns)
			if err != nil {
				return err
			}
			if valid {
				if seen[key] {
					return fmt.Errorf("按目标排序规则存在重复唯一键（%s）", strings.Join(idx.Columns, ", "))
				}
				seen[key] = true
			}
		}
		return nil
	}
	pageSize := m.cfg.PageSize
	if pageSize <= 0 {
		pageSize = 2000
	}
	pageSize = min(pageSize, 20000)
	if r, ok := m.reader.(interface {
		StreamPGMySQLUniqueKeys(context.Context, string, []source.ColumnInfo, int, func([]string, []string, [][]any) error) error
	}); ok {
		return r.StreamPGMySQLUniqueKeys(ctx, table.Info.TableName, keyTable.Info.Columns, pageSize, checkKeys)
	}
	checkPage := func(cols []string, _ []string, rows [][]any) error {
		for i, pos := range positions {
			if pos >= len(cols) || cols[pos] != idx.Columns[i] {
				return fmt.Errorf("索引键列在预检后变化")
			}
		}
		values := make([][]any, 0, len(rows))
		for _, row := range rows {
			if len(row) != len(cols) {
				return fmt.Errorf("源行与索引列数量不匹配")
			}
			if row[positions[0]] == nil {
				continue
			}
			key := make([]any, len(positions))
			for j, pos := range positions {
				key[j] = row[pos]
			}
			values = append(values, key)
		}
		return checkKeys(idx.Columns, nil, values)
	}
	if table.Info.Partition != nil {
		if r, ok := m.reader.(source.PartitionReader); ok {
			return r.StreamPartitionRows(ctx, table.Info.TableName, pageSize, checkPage)
		}
		return fmt.Errorf("源库缺少分区流式读取能力")
	}
	for offset := int64(0); ; offset += int64(pageSize) {
		cols, types, rows, err := m.reader.ReadPage(ctx, table.Info.TableName, pgPrimary(table), offset, int64(pageSize))
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		if err := checkPage(cols, types, rows); err != nil {
			return err
		}
		if len(rows) < pageSize {
			return nil
		}
	}
}
