package target

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
)

// DamengDataNumber is the actual fixed precision of a column in an existing table.
type DamengDataNumber struct {
	Precision, Scale  int64
	partitionVerified bool
}

func (n DamengDataNumber) String() string {
	return fmt.Sprintf("NUMBER(%d,%d)", n.Precision, n.Scale)
}

func (w *DaMengWriter) readDamengExistingColumns(ctx context.Context, table string) (map[string]damengExistingColumn, error) {
	rows, err := w.db.QueryContext(ctx, damengExistingColumnsSQL, w.schema, strings.ToUpper(table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	actual := map[string]damengExistingColumn{}
	for rows.Next() {
		var c damengExistingColumn
		if err := rows.Scan(&c.name, &c.kind, &c.chars, &c.bytes, &c.precision, &c.scale, &c.nullable, &c.units, &c.identity); err != nil {
			return nil, err
		}
		actual[c.name] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return actual, rows.Close()
}

func (c damengExistingColumn) fixedDataNumber(src source.ColumnInfo, candidates map[string]bool, partitionVerified bool) (DamengDataNumber, bool) {
	if !candidates[c.name] || src.Precision != 0 || src.Scale != 0 || src.Generated != "" || src.RepairTargetType != "" ||
		src.Identity != "" || src.Extra == "auto_increment" || dmBaseType(src.DataType) != "NUMBER" || c.identity != 0 ||
		dmBaseType(c.kind) != "NUMBER" || c.precision < 1 || c.precision > 38 || c.scale < 0 || c.scale > c.precision {
		return DamengDataNumber{}, false
	}
	return DamengDataNumber{Precision: c.precision, Scale: c.scale, partitionVerified: partitionVerified}, true
}

// ConfigureDamengDataNumbers sets the successful, fully checked plans before
// copy workers start. Copy callers retain only an immutable snapshot.
func (w *DaMengWriter) ConfigureDamengDataNumbers(plan map[string]map[string]DamengDataNumber) {
	tables := make(map[string]map[string]DamengDataNumber, len(plan))
	for table, columns := range plan {
		tables[strings.ToUpper(table)] = maps.Clone(columns)
	}
	w.dataNumbersMu.Lock()
	w.dataNumbers = tables
	w.dataNumbersMu.Unlock()
}

func (w *DaMengWriter) damengDataNumbers(table string) map[string]DamengDataNumber {
	w.dataNumbersMu.RLock()
	defer w.dataNumbersMu.RUnlock()
	return w.dataNumbers[strings.ToUpper(table)]
}

type damengDataNumberCatalog interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const damengDataNumberPartitionsSQL = `SELECT COUNT(*) FROM ALL_PART_TABLES WHERE OWNER=? AND TABLE_NAME=?`

// Unlike Oracle's catalog, DM8 exposes the generated flag in SYSCOLINFOS.
const damengDataNumberColumnsSQL = `SELECT c.COLUMN_NAME,c.DATA_TYPE,NVL(c.DATA_PRECISION,0),NVL(c.DATA_SCALE,0),sc.INFO2 & 0x01,NVL(ci.INFO1,0) & 0x01
 FROM ALL_TAB_COLUMNS c JOIN SYS.SYSOBJECTS o ON o.NAME=c.TABLE_NAME AND o.SUBTYPE$='UTAB'
 AND o.SCHID=(SELECT ID FROM SYS.SYSOBJECTS WHERE TYPE$='SCH' AND NAME=c.OWNER)
 JOIN SYS.SYSCOLUMNS sc ON sc.ID=o.ID AND sc.NAME=c.COLUMN_NAME
 LEFT JOIN SYS.SYSCOLINFOS ci ON ci.ID=o.ID AND ci.COLID=sc.COLID
 WHERE c.OWNER=? AND c.TABLE_NAME=? AND c.COLUMN_NAME IN (`

const damengDataNumberNonRoutingSQL = ` AND NOT EXISTS (SELECT 1 FROM ALL_PART_KEY_COLUMNS k WHERE k.OWNER=c.OWNER AND k.NAME=c.TABLE_NAME AND k.OBJECT_TYPE='TABLE' AND k.COLUMN_NAME=c.COLUMN_NAME)
 AND NOT EXISTS (SELECT 1 FROM ALL_SUBPART_KEY_COLUMNS k WHERE k.OWNER=c.OWNER AND k.NAME=c.TABLE_NAME AND k.OBJECT_TYPE='TABLE' AND k.COLUMN_NAME=c.COLUMN_NAME)`

func (w *DaMengWriter) verifyDamengDataNumbers(ctx context.Context, catalog damengDataNumberCatalog, table string, numbers map[string]DamengDataNumber) error {
	if len(numbers) == 0 {
		return nil
	}
	table = strings.ToUpper(table)
	names := slices.Sorted(maps.Keys(numbers))
	var partitioned int
	if err := catalog.QueryRowContext(ctx, damengDataNumberPartitionsSQL, w.schema, table).Scan(&partitioned); err != nil {
		return fmt.Errorf("核对达梦目标表 %s 的分区定义: %w", table, err)
	}
	if (partitioned != 0) != numbers[names[0]].partitionVerified {
		return fmt.Errorf("目标表 %s 的分区状态与迁移计划不一致，无法沿用已有定点列", table)
	}
	args := []any{w.schema, table}
	for _, name := range names {
		args = append(args, name)
	}
	query := damengDataNumberColumnsSQL + strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + ")"
	if partitioned != 0 {
		query += damengDataNumberNonRoutingSQL
	}
	rows, err := catalog.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("核对达梦目标表 %s 的定点列: %w", table, err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name, kind string
		var precision, scale, identity, generated int64
		if err := rows.Scan(&name, &kind, &precision, &scale, &identity, &generated); err != nil {
			return err
		}
		want, ok := numbers[name]
		if !ok || seen[name] || dmBaseType(kind) != "NUMBER" || precision != want.Precision || scale != want.Scale || identity != 0 || generated != 0 {
			return fmt.Errorf("目标列 %s.%s 的类型或可写性与所需 %s 不一致", table, name, want)
		}
		seen[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if !seen[name] {
			return fmt.Errorf("目标表 %s 的定点列 %s 不存在或当前用于分区路由", table, name)
		}
	}
	return nil
}

func validateDamengDataNumberBatch(table string, numbers map[string]DamengDataNumber, cols, types []string, rows [][]any) error {
	if len(numbers) == 0 {
		return nil
	}
	if len(cols) != len(types) {
		return fmt.Errorf("表 %s 缺少源列类型", table)
	}
	type numberPosition struct {
		index int
		limit DamengDataNumber
	}
	positions := make([]numberPosition, 0, len(numbers))
	seen := make(map[string]bool, len(numbers))
	for i, column := range cols {
		name := strings.ToUpper(column)
		if n, ok := numbers[name]; ok {
			if seen[name] || dmBaseType(types[i]) != "NUMBER" {
				return fmt.Errorf("表 %s 的写入列 %s 与计划中的定点列不一致", table, column)
			}
			positions = append(positions, numberPosition{index: i, limit: n})
			seen[name] = true
		}
	}
	if len(positions) != len(numbers) {
		return fmt.Errorf("表 %s 的写入数据缺少计划中的定点列", table)
	}
	for rowIndex, row := range rows {
		if len(row) != len(cols) {
			return fmt.Errorf("表 %s 行列数不匹配", table)
		}
		for _, position := range positions {
			if err := valueconv.ValidateDamengFixedNumber(row[position.index], position.limit.Precision, position.limit.Scale); err != nil {
				return fmt.Errorf("%s.%s 第 %d 行: %w", table, cols[position.index], rowIndex+1, err)
			}
		}
	}
	return nil
}
