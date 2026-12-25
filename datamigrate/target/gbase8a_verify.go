package target

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
)

// VerifyGBase8aTable reads the newly created structure before the first
// INSERT. GCluster can accept a declaration and materialize a different
// column, depending on the cluster's configuration.
func (w *GBase8aWriter) VerifyGBase8aTable(ctx context.Context, table string, p GBase8aTablePlan) error {
	cols, err := w.gbase8aColumns(ctx, table)
	if err != nil {
		return err
	}
	if len(cols) != len(p.expected) || len(cols) == 0 {
		return fmt.Errorf("目标表 %s 的列数与建表计划不一致", table)
	}
	for i, c := range p.expected {
		got, ok := cols[strings.ToLower(c.Name)]
		want := p.columns[c.Name]
		if !ok || got.ordinal != i+1 || got.Kind != want.Kind || got.Auto != want.Auto || got.required == c.IsNullable {
			return fmt.Errorf("目标列 %s.%s 的类型、顺序、可空性或自增属性与建表计划不一致", table, c.Name)
		}
		switch got.Kind {
		case "VARCHAR", "TEXT", "LONGTEXT", "BLOB", "LONGBLOB":
			if got.Length < want.Length || got.Charset != "" && got.Charset != want.Charset {
				return fmt.Errorf("目标列 %s.%s 长度或编码与建表计划不兼容", table, c.Name)
			}
		case "DECIMAL":
			if got.Precision != want.Precision || got.Scale != want.Scale {
				return fmt.Errorf("目标列 %s.%s 精度与建表计划不一致", table, c.Name)
			}
		}
		if got.comment != c.Comment {
			return fmt.Errorf("目标列 %s.%s 注释与建表计划不一致", table, c.Name)
		}
		if v, ok := dialect.GBase8aDefaultValue(c, p.ColumnTypes[c.Name]); ok && !got.Auto {
			if !got.defaultValue.Valid || !gbase8aDefaultEqual(got.Kind, got.defaultValue.String, v) {
				return fmt.Errorf("目标列 %s.%s 默认值与建表计划不一致", table, c.Name)
			}
		}
	}
	var comment string
	if err := w.db.QueryRowContext(ctx, "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", w.schema, table).Scan(&comment); err != nil {
		return fmt.Errorf("核对目标表注释: %w", err)
	}
	if comment != p.comment {
		return fmt.Errorf("目标表 %s 注释与建表计划不一致", table)
	}
	var name, ddl string
	if err := w.db.QueryRowContext(ctx, "SHOW CREATE TABLE "+w.qualified(table)).Scan(&name, &ddl); err != nil {
		return fmt.Errorf("核对目标表分布: %w", err)
	}
	if !strings.EqualFold(name, table) {
		return fmt.Errorf("目标表 %s 名称与建表计划不一致", table)
	}
	return verifyGBase8aDistribution(ddl, p.distribution)
}

func gbase8aDefaultEqual(kind, got, want string) bool {
	if got == want {
		return true
	}
	switch kind {
	case "DECIMAL", "FLOAT", "DOUBLE", "BIGINT", "INT", "SMALLINT", "TINYINT":
		a, ok := new(big.Rat).SetString(got)
		b, valid := new(big.Rat).SetString(want)
		return ok && valid && a.Cmp(b) == 0
	case "TIME", "DATETIME":
		trim := func(v string) string {
			if strings.Contains(v, ".") {
				return strings.TrimSuffix(strings.TrimRight(v, "0"), ".")
			}
			return v
		}
		return trim(got) == trim(want)
	}
	return false
}

func verifyGBase8aDistribution(ddl string, want GBase8aDistribution) error {
	tokens, err := repairMySQLTokens(ddl)
	if err != nil {
		return fmt.Errorf("无法核对 GBase 8a 分布定义: %w", err)
	}
	mode := "random"
	var keys []string
	for i, t := range tokens {
		if t.depth != 0 || t.kind != 'w' {
			continue
		}
		if strings.EqualFold(t.value, "REPLICATED") {
			mode = "replicated"
			break
		}
		if strings.EqualFold(t.value, "DISTRIBUTED") {
			mode = "hash"
			if i+3 >= len(tokens) || !strings.EqualFold(tokens[i+1].value, "BY") || tokens[i+2].value != "(" {
				return fmt.Errorf("目标表 HASH 分布定义不完整")
			}
			for _, k := range tokens[i+3:] {
				if k.depth == 0 {
					break
				}
				if k.kind == 's' || k.kind == 'q' {
					keys = append(keys, k.value)
				}
			}
			break
		}
	}
	if want.Mode == "" {
		want.Mode = "random"
	}
	if mode != want.Mode || !slices.EqualFunc(keys, want.Columns, strings.EqualFold) {
		return fmt.Errorf("目标表分布 %s %v 与计划 %s %v 不一致", mode, keys, want.Mode, want.Columns)
	}
	return nil
}
