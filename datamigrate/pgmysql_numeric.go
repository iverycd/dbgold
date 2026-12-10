package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

// PGMySQLNumericOverride selects a destination for one exact numeric source
// column, identified by its unmodified catalog names.
type PGMySQLNumericOverride struct {
	Table     string `json:"table"`
	Column    string `json:"column"`
	Type      string `json:"type"`
	Precision int64  `json:"precision,omitempty"`
	Scale     int64  `json:"scale,omitempty"`
}

func canonicalPGMySQLNumericOverride(override PGMySQLNumericOverride) string {
	typ := strings.ToUpper(strings.TrimSpace(override.Type))
	if typ == "DECIMAL" {
		return fmt.Sprintf("DECIMAL(%d,%d)", override.Precision, override.Scale)
	}
	return typ
}

func pgMySQLExactNumericType(typ string) bool {
	base, _, _ := strings.Cut(typ, "(")
	return base == "INT" || base == "INTEGER" || base == "BIGINT" || base == "DECIMAL" || base == "NUMERIC"
}

func parsePGMySQLNumericType(table, column, typ string) (PGMySQLNumericOverride, error) {
	o := PGMySQLNumericOverride{Table: table, Column: column, Type: typ}
	switch typ {
	case "INTEGER":
		o.Type = "INT"
	case "INT", "BIGINT":
	default:
		base, raw, ok := strings.Cut(typ, "(")
		if !ok || base != "DECIMAL" && base != "NUMERIC" {
			return o, fmt.Errorf("PG 数值列 %s 请选择 INT、BIGINT 或精确 DECIMAL(精度,小数位)", column)
		}
		p, s, _ := strings.Cut(strings.TrimSuffix(raw, ")"), ",")
		if s == "" {
			s = "0"
		}
		var e1, e2 error
		o.Precision, e1 = strconv.ParseInt(p, 10, 64)
		o.Scale, e2 = strconv.ParseInt(s, 10, 64)
		o.Type = "DECIMAL"
		if !strings.HasSuffix(raw, ")") || e1 != nil || e2 != nil {
			return o, fmt.Errorf("PG 数值列 %s 的 DECIMAL 精度无效", column)
		}
	}
	return o, ValidatePGMySQLNumericOverrides([]PGMySQLNumericOverride{o})
}

func ValidatePGMySQLNumericOverrides(overrides []PGMySQLNumericOverride) error {
	seen := make(map[[2]string]bool, len(overrides))
	for _, override := range overrides {
		key := [2]string{override.Table, override.Column}
		if override.Table == "" || override.Column == "" || strings.ContainsRune(override.Table, 0) || strings.ContainsRune(override.Column, 0) {
			return fmt.Errorf("数值映射需要有效的源表名和列名")
		}
		if seen[key] {
			return fmt.Errorf("列 %s.%s 的数值映射重复", override.Table, override.Column)
		}
		seen[key] = true
		switch strings.ToUpper(strings.TrimSpace(override.Type)) {
		case "INT", "BIGINT":
			if override.Precision != 0 || override.Scale != 0 {
				return fmt.Errorf("列 %s.%s 的整数映射不接受 precision 或 scale", override.Table, override.Column)
			}
		case "DECIMAL":
			if override.Precision < 1 || override.Precision > 65 || override.Scale < 0 || override.Scale > 30 || override.Scale > override.Precision {
				return fmt.Errorf("列 %s.%s 的 DECIMAL 映射需要 1..65 位精度，以及 0..30 位且不超过精度的小数位", override.Table, override.Column)
			}
		default:
			return fmt.Errorf("列 %s.%s 的数值映射必须为 INT、BIGINT 或 DECIMAL", override.Table, override.Column)
		}
	}
	return nil
}

func pgMySQLNumericOverridesForTables(overrides []PGMySQLNumericOverride, tables map[string]source.PGTable, selected map[string]bool) (map[[2]string]PGMySQLNumericOverride, error) {
	result := make(map[[2]string]PGMySQLNumericOverride, len(overrides))
	for _, override := range overrides {
		if !selected[override.Table] {
			return nil, fmt.Errorf("数值映射的源表 %s 不在本次迁移范围内", override.Table)
		}
		columns := tables[override.Table].Info.Columns
		index := slices.IndexFunc(columns, func(c source.ColumnInfo) bool { return c.Name == override.Column })
		if index < 0 || !pgMySQLNumericColumn(columns[index]) {
			return nil, fmt.Errorf("数值映射的源列 %s.%s 必须是可读取的 NUMERIC 或 DECIMAL 列", override.Table, override.Column)
		}
		override.Type = strings.ToUpper(strings.TrimSpace(override.Type))
		result[[2]string{override.Table, override.Column}] = override
	}
	return result, nil
}

func pgMySQLNumericColumn(c source.ColumnInfo) bool {
	return strings.EqualFold(c.DataType, "numeric") || strings.EqualFold(c.DataType, "decimal")
}

func pgMySQLUnboundedNumeric(c source.ColumnInfo) bool {
	return pgMySQLNumericColumn(c) && c.Precision == 0 && c.Scale == 0
}

func pgMySQLUnboundNumericKey(t source.PGTable, keys []string) bool {
	return slices.ContainsFunc(t.Info.Columns, func(c source.ColumnInfo) bool {
		return pgMySQLUnboundedNumeric(c) && c.PGMySQLNumericType == "" && slices.Contains(keys, c.Name)
	})
}

func (o PGMySQLNumericOverride) apply(c source.ColumnInfo) source.ColumnInfo {
	c.PGMySQLNumericType = o.Type
	if o.Type == "DECIMAL" {
		c.Precision, c.Scale = o.Precision, o.Scale
	}
	return c
}

// View SQL resolves names and expressions using source metadata. Its dependent
// tables join the plan only after compilation for comparison with the target.
func (m *Migrator) planPGMySQLViewNumericColumns(p *PGMySQLPreflight, tables map[string]source.PGTable) error {
	dependencies := make(map[string]bool, len(p.tables))
	for _, table := range p.tables {
		dependencies[table.Info.TableName] = true
	}
	overrides, err := pgMySQLNumericOverridesForTables(m.cfg.PGMySQLNumericOverrides, tables, dependencies)
	if err != nil {
		return err
	}
	for i := range p.tables {
		t := &p.tables[i]
		t.Info.Columns = slices.Clone(t.Info.Columns)
		for j, c := range t.Info.Columns {
			if override, ok := overrides[[2]string{t.Info.TableName, c.Name}]; ok {
				t.Info.Columns[j] = planPGMySQLNumericColumn(p, tableRef(t.Info.TableName), c, override)
			}
		}
	}
	return nil
}

func planPGMySQLNumericColumn(p *PGMySQLPreflight, ref ObjectRef, c source.ColumnInfo, override PGMySQLNumericOverride) source.ColumnInfo {
	if !pgMySQLNumericColumn(c) {
		return c
	}
	originalPrecision, originalScale := c.Precision, c.Scale
	original := fmt.Sprintf("%s(%d,%d)", strings.ToLower(c.DataType), originalPrecision, originalScale)
	unbounded := originalPrecision == 0 && originalScale == 0
	if override.Type != "" {
		c = override.apply(c)
	}
	if integer := typemap.PGMySQLNumericInteger(c); integer != "" {
		reason := "按源定义的整数位数映射"
		if override.Type != "" {
			reason = "按指定映射"
		}
		limit := "-9223372036854775808..9223372036854775807"
		if integer == "INT" {
			limit = "-2147483648..2147483647"
		}
		if !unbounded && (override.Type != "" || originalPrecision-originalScale > 18) {
			reason += "，目标整数范围可能缩小"
		}
		if originalScale < 0 {
			reason += fmt.Sprintf("，源列按 10^%d 的倍数舍入，目标端需在业务写入时处理", -originalScale)
		}
		p.Issues = append(p.Issues, CompatibilityIssue{
			Object: ref, Severity: "warning",
			Reason:     fmt.Sprintf("列 %s: %s → 有符号 %s（%s）", c.Name, original, integer, reason),
			Suggestion: fmt.Sprintf("目标范围 %s；复制任务在执行 DDL 前检查全列，写入时再次检查", limit),
		})
		return c
	}
	if override.Type == "DECIMAL" {
		p.warn(ref, fmt.Sprintf("列 %s: %s → DECIMAL(%d,%d)（按指定映射，执行 DDL 前校验精度）", c.Name, original, c.Precision, c.Scale))
		return c
	}
	if c.Precision > 65 {
		mapped := c
		mapped.Precision = 65
		if _, err := typemap.PGToMySQLChecked(mapped); err == nil {
			p.Issues = append(p.Issues, CompatibilityIssue{
				Object: ref, Severity: "warning",
				Reason:     fmt.Sprintf("列 %s: %s 将映射为 DECIMAL(65,%d)，保留小数位；实际数据在复制时逐值校验", c.Name, original, c.Scale),
				Suggestion: fmt.Sprintf("目标最多容纳 %d 位整数、%d 位小数；默认值超限将阻止预检；实际数据超限会在复制时停止，已提交批次可能保留，后续业务写入也须遵守此范围", 65-c.Scale, c.Scale),
			})
			return mapped
		}
	}
	return c
}

func pgMySQLLegacyDecimal(c source.ColumnInfo, actual mysqlColumn) (source.ColumnInfo, bool) {
	if c.PGMySQLNumericType != "" || c.Precision <= 0 || typemap.PGMySQLNumericInteger(c) == "" || c.Scale != 0 {
		return c, false
	}
	legacyPrecision := min(c.Precision, 65)
	if normalizedMySQLType(actual.typ) != fmt.Sprintf("decimal(%d,0)", legacyPrecision) {
		return c, false
	}
	c.PGMySQLNumericType, c.Precision = "DECIMAL", legacyPrecision
	return c, true
}

// Only bind signed exact types. Other actual types still go through the
// planner's ordinary type-mismatch check.
func pgMySQLExistingNumericColumn(table string, c source.ColumnInfo, actualType string) (source.ColumnInfo, bool) {
	typ := strings.ToUpper(normalizedMySQLType(actualType))
	o, err := parsePGMySQLNumericType(table, c.Name, typ)
	if err != nil || canonicalPGMySQLNumericOverride(o) != typ {
		return c, false
	}
	return o.apply(c), true
}

type pgMySQLNumericStreamReader interface {
	StreamPGMySQLNumericRows(context.Context, string, []string, int, func([]string, []string, [][]any) error) error
}

func pgMySQLNumericValidationColumns(columns []source.ColumnInfo) []source.ColumnInfo {
	var selected []source.ColumnInfo
	for _, c := range columns {
		if typemap.PGMySQLNumericInteger(c) != "" || c.PGMySQLNumericType == "DECIMAL" {
			selected = append(selected, c)
		}
	}
	return selected
}

func (m *Migrator) pgMySQLNumericBatchSize() int {
	batch := m.cfg.PageSize
	if batch <= 0 {
		batch = 2000
	}
	return min(batch, 20000)
}

func (m *Migrator) validatePGMySQLNumericRows(ctx context.Context, p *PGMySQLPreflight, stageLog *Logger, scanned map[string]bool) {
	if p.globalError || p.viewOnly || p.objectOnly {
		return
	}
	var finish func(error, []CompatibilityIssue)
	var taskErr error
	startIssues := len(p.Issues)
	for _, t := range p.tables {
		ref := tableRef(t.Info.TableName)
		if p.objectBlocked(ref) || scanned[ref.Name] {
			continue
		}
		selected := pgMySQLNumericValidationColumns(t.Info.Columns)
		if m.cfg.Content == "schema_only" {
			selected = slices.DeleteFunc(selected, func(c source.ColumnInfo) bool { return c.PGMySQLNumericType == "" })
		}
		if len(selected) == 0 {
			continue
		}
		if finish == nil {
			finish = startPGMySQLPreparationStage(ctx, stageLog, "校验需转换的数值列")
			p.CheckScope = "structure_and_numeric"
			p.ScopeNote = strings.TrimSpace(p.ScopeNote + " 执行前逐值校验需转换的数值列。")
		}
		checked, err := checkPGMySQLNumericTable(ctx, m.reader, t.Info.TableName, pgPrimary(t), selected, m.pgMySQLNumericBatchSize(), nil)
		p.RowsChecked += checked
		if err != nil {
			if m.stopMigrationTask(ctx, err) || ctx.Err() != nil {
				taskErr = err
				p.add(ObjectRef{Kind: "metadata", Name: "数值校验"}, err.Error(), false)
				break
			}
			p.add(ref, err.Error(), true)
		}
	}
	if finish != nil {
		finish(taskErr, p.Issues[startIssues:])
	}
}

func checkPGMySQLNumericTable(ctx context.Context, r source.Reader, table string, primaryKey []string, selected []source.ColumnInfo, batch int, infer map[string]*pgMySQLNumericRange) (int64, error) {
	var checked int64
	consume := func(names, _ []string, rows [][]any) error {
		positions := make([]int, len(selected))
		for i, c := range selected {
			positions[i] = slices.Index(names, c.Name)
			if positions[i] < 0 {
				return fmt.Errorf("数值校验缺少源列 %s.%s", table, c.Name)
			}
		}
		for _, row := range rows {
			if len(row) != len(names) {
				return fmt.Errorf("表 %s 数值校验的行列数不一致", table)
			}
			checked++
			for i, c := range selected {
				v := row[positions[i]]
				var err error
				if profile := infer[c.Name]; profile != nil && v != nil {
					err = profile.observe(v)
				} else {
					_, err = valueconv.PGMySQLValue(v, c)
				}
				if err != nil {
					return fmt.Errorf("列 %s 的数据不能无损迁移: %w", c.Name, err)
				}
			}
		}
		return nil
	}
	if streaming, ok := r.(pgMySQLNumericStreamReader); ok {
		names := make([]string, len(selected))
		for i, c := range selected {
			names[i] = c.Name
		}
		err := streaming.StreamPGMySQLNumericRows(ctx, table, names, batch, consume)
		return checked, err
	}
	for offset := int64(0); ; offset += int64(batch) {
		if err := ctx.Err(); err != nil {
			return checked, err
		}
		names, types, rows, err := r.ReadPage(ctx, table, primaryKey, offset, int64(batch))
		if err != nil || len(rows) == 0 {
			return checked, err
		}
		if err := consume(names, types, rows); err != nil {
			return checked, err
		}
		if len(rows) < batch {
			return checked, nil
		}
	}
}
