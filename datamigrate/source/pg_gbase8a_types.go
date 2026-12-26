package source

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/sqlsyntax"
)

func (r *PGGBase8aReader) GBase8aTable(ctx context.Context, table string) (*TableDDLInfo, error) {
	t, err := r.snapshot(ctx, table)
	if err != nil {
		return nil, err
	}
	info := t.Info
	info.Columns = slices.Clone(info.Columns)
	info.Partition = ClonePartitionSpec(info.Partition)
	var unbounded, auto []int
	var warnings []string
	for _, o := range t.Checks {
		if o.Kind == "constraint" {
			warnings = append(warnings, fmt.Sprintf("GBase 8a 无法等价执行排除约束 %s，未创建", o.Name))
		}
	}
	for i, src := range t.Info.Columns {
		c := &info.Columns[i]
		if err := pg8aColumn(c, r.dataOnly); err != nil {
			return nil, fmt.Errorf("PostgreSQL 列 %s.%s: %w", table, c.Name, err)
		}
		if !r.dataOnly && (src.DataType == "numeric" || src.DataType == "decimal") && src.Precision == 0 {
			unbounded = append(unbounded, i)
		}
		if c.Extra == "auto_increment" {
			auto = append(auto, i)
		}
		switch src.DataType {
		case "bit", "varbit":
			warnings = append(warnings, fmt.Sprintf("列 %s 按 0/1 文本保留位串与前导零，不保留位运算语义", src.Name))
		case "uuid":
			warnings = append(warnings, fmt.Sprintf("列 %s 将 UUID 保存为规范字符串，不保留 UUID 类型约束", src.Name))
		case "numeric":
			if src.Scale < 0 || src.Scale > src.Precision {
				warnings = append(warnings, fmt.Sprintf("列 %s 保留 %s 的当前值，目标写入不再按原标度舍入或限制有效位数", src.Name, src.FormattedType))
			}
		}
	}
	if len(auto) > 1 {
		for _, i := range auto {
			c := &info.Columns[i]
			c.Extra = ""
			warnings = append(warnings, fmt.Sprintf("表 %s 有多个自增候选，列 %s 改为普通数值列，后续写入需显式提供 ID", table, c.Name))
		}
	} else if len(auto) == 1 && info.Columns[auto[0]].Identity == "a" {
		warnings = append(warnings, fmt.Sprintf("列 %s 的 GENERATED ALWAYS 限制在 GBase 8a 不生效，目标允许显式赋值", info.Columns[auto[0]].Name))
	}
	if p := info.Partition; p != nil && p.Unsupported == "" {
		// Inferred integer storage for an unbounded NUMERIC does not prove
		// that a future fractional partition key will route identically.
		for _, key := range p.Keys {
			for _, src := range t.Info.Columns {
				if key.Column == src.Name && src.DataType == "numeric" && src.Precision == 0 {
					p.Unsupported = "无界 NUMERIC 分区键不能保证整数路由等价"
				}
			}
		}
	}
	if len(unbounded) > 0 && (info.Partition == nil || info.Partition.Unsupported == "") {
		if err := r.inferNumeric(ctx, &info, unbounded); err != nil {
			return nil, err
		}
		for _, i := range unbounded {
			c := info.Columns[i]
			warnings = append(warnings, fmt.Sprintf("列 %s 的 NUMERIC 未声明精度，按全列数据和常量默认值推断为 %s", c.Name, pg8aTypeLabel(c)))
		}
	}
	r.mu.Lock()
	r.warnings[table] = warnings
	r.mu.Unlock()
	return &info, nil
}

func pg8aTypeLabel(c ColumnInfo) string {
	if c.DataType == "decimal" {
		return fmt.Sprintf("DECIMAL(%d,%d)", c.Precision, c.Scale)
	}
	return strings.ToUpper(c.DataType)
}

func pg8aColumn(c *ColumnInfo, dataOnly bool) error {
	if c.TypeKind != "" && c.TypeKind != "b" || c.TypeSchema != "" && c.TypeSchema != "pg_catalog" {
		return fmt.Errorf("不支持无损迁移自定义类型 %s.%s", c.TypeSchema, c.DataType)
	}
	original := c.DataType
	precision, scale := c.Precision, c.Scale
	if c.FormattedType == "" {
		c.FormattedType = original
	}
	switch original {
	case "int2", "smallint":
		c.DataType = "smallint"
	case "int4", "integer", "int":
		c.DataType = "int"
	case "int8", "bigint":
		c.DataType = "bigint"
	case "numeric", "decimal":
		if c.Precision == 0 {
			// The append planner replaces this provisional category with the
			// actual target declaration and validates every value against it.
			c.DataType, c.Precision, c.Scale = "decimal", 65, 30
		} else if err := gbase8aNumericColumn(c, c.Precision, c.Scale); err != nil {
			if !dataOnly {
				return err
			}
			c.DataType, c.Precision, c.Scale = "decimal", 65, 30
		}
	case "float4", "real":
		c.DataType = "float"
	case "float8", "double precision":
		c.DataType = "double"
	case "bool", "boolean":
		c.DataType = "boolean"
	case "bit", "varbit", "varchar", "bpchar", "character varying", "character":
		c.DataType = "varchar"
		if c.Length == 0 || c.Length > 8191 {
			c.DataType = "longtext"
		}
	case "text":
		c.DataType = "longtext"
	case "uuid":
		c.DataType, c.Length = "varchar", 36
	case "bytea":
		c.DataType = "longblob"
	case "json", "jsonb":
		c.DataType = "json"
	case "timestamp":
		c.DataType = "datetime"
	case "timestamptz":
		// The shared TIMESTAMP transfer representation denotes UTC.
		c.DataType = "timestamp"
	case "date", "time":
	default:
		return fmt.Errorf("PostgreSQL 类型 %s 无法无损映射到 GBase 8a", c.FormattedType)
	}
	switch {
	case dataOnly:
		c.Default, c.Extra = nil, ""
	case c.Extra == "auto_increment" || c.Generated != "":
		// A PG expression is evidence only. Never pass nextval or a
		// generated column expression to the target as a literal.
		c.Default = nil
	case c.Default != nil:
		value, ok := pg8aDefault(*c.Default, original)
		if ok && value != nil {
			switch original {
			case "numeric", "decimal":
				// PostgreSQL coerces DEFAULT literals to the column typmod
				// when inserting. Never pass a value requiring rounding.
				if precision > 0 {
					whole, frac, _ := strings.Cut(strings.TrimPrefix(*value, "-"), ".")
					ok = int64(len(strings.TrimLeft(whole, "0"))) <= max(0, precision-scale) &&
						int64(len(frac)) <= max(0, scale)
					if scale < 0 && whole != "0" {
						ok = ok && strings.HasSuffix(whole, strings.Repeat("0", int(-scale)))
					}
				}
			case "bpchar":
				if c.DataType == "varchar" {
					pad := int(c.Length) - utf8.RuneCountInString(*value)
					if pad < 0 {
						ok = false
					} else {
						*value += strings.Repeat(" ", pad)
					}
				}
			}
		}
		if ok {
			c.Default = value
		} else {
			// The target emits its standard omitted-default warning.
			c.Extra = "default_generated"
		}
	}
	return nil
}

// Accept a single scalar constant only. In particular, never evaluate a PG
// function to discover its default, even if the function appears immutable.
func pg8aDefault(raw, original string) (*string, bool) {
	tokens, err := sqlsyntax.Lex(raw)
	if err != nil || len(tokens) == 0 {
		return nil, false
	}
	expr := sqlsyntax.Expr{Tokens: tokens, TypedLiteral: true}
	s, err := expr.Parse()
	if err != nil || strings.HasPrefix(s, "(") {
		return nil, false
	}
	if s == "NULL" {
		return nil, true
	}
	if strings.HasPrefix(s, "'") {
		s = strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	switch original {
	case "numeric", "decimal", "int2", "int4", "int8":
		s, err = gbase8aDecimalText(s)
		if err != nil {
			return nil, false
		}
	case "date", "timestamp":
		layout := "2006-01-02"
		if original == "timestamp" {
			layout += " 15:04:05"
		}
		if tm, err := time.Parse(layout, s); err != nil || tm.Year() < 1 {
			return nil, false
		}
	case "timestamptz":
		// pg_get_expr uses the source session's offset.
		var tm time.Time
		for _, layout := range []string{"2006-01-02 15:04:05Z07", "2006-01-02 15:04:05Z07:00"} {
			tm, err = time.Parse(layout, s)
			if err == nil {
				break
			}
		}
		if err != nil {
			return nil, false
		}
		s = tm.UTC().Format("2006-01-02 15:04:05.999999")
	}
	return &s, true
}

func (r *PGGBase8aReader) inferNumeric(ctx context.Context, info *TableDDLInfo, indices []int) error {
	names := make([]string, len(indices))
	profiles := make([]gbase8aNumericProfile, len(indices))
	for j, i := range indices {
		c := info.Columns[i]
		names[j] = c.Name
		if c.Default != nil && c.Extra != "default_generated" {
			if err := profiles[j].observe(*c.Default); err != nil {
				return fmt.Errorf("列 %s 默认值: %w", c.Name, err)
			}
		}
	}
	err := r.StreamPGMySQLNumericRows(ctx, info.TableName, names, 1024, func(_, _ []string, rows [][]any) error {
		for _, row := range rows {
			for j, value := range row {
				if err := profiles[j].observe(value); err != nil {
					return fmt.Errorf("列 %s 的 NUMERIC 推断失败: %w", names[j], err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for j, i := range indices {
		if err := profiles[j].apply(&info.Columns[i]); err != nil {
			return fmt.Errorf("列 %s 的 NUMERIC 推断失败: %w", names[j], err)
		}
	}
	return nil
}
