package datamigrate

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
)

type repairValueCheck func(any) error

func validateRepairTypeValues(ctx context.Context, r source.Reader, table string, columns []source.ColumnInfo, types map[string]string, size int, dst string) error {
	checks := make(map[string]repairValueCheck, len(types))
	for _, c := range columns {
		typ := types[c.Name]
		if check := repairTargetValueCheck(typ, dst); check != nil {
			base, _, _ := strings.Cut(typ, "(")
			if dst == "dameng" && isRepairDecimalType(base) {
				check = checkDamengRepairDecimal(r.DBType(), c, check)
			}
			checks[c.Name] = check
		}
	}
	if len(checks) == 0 {
		return nil
	}
	if size <= 0 || size > 20000 {
		size = 2000
	}
	checkRows := func(names []string, rows [][]any) error {
		if len(rows) == 0 {
			return nil
		}
		positions := map[string]int{}
		for i, name := range names {
			positions[name] = i
		}
		for name, check := range checks {
			i, ok := positions[name]
			if !ok {
				return fmt.Errorf("核对新列类型时缺少源列 %s", name)
			}
			for _, row := range rows {
				if i >= len(row) {
					return fmt.Errorf("无法按列核对表 %s 的数据", table)
				}
				if row[i] != nil {
					if err := check(row[i]); err != nil {
						return fmt.Errorf("列 %s 的数据不能无损写入 %s: %w", name, types[name], err)
					}
				}
			}
		}
		return nil
	}
	if stream, ok := r.(sqlServerMySQLStreamer); dst == "mysql" && r.DBType() == "sqlserver" && ok {
		return stream.StreamSQLServerMySQLRows(ctx, table, size, func(names, types []string, rows [][]any) error {
			for _, row := range rows {
				if len(row) != len(types) || len(names) != len(types) {
					return fmt.Errorf("表 %s 的源列数不一致", table)
				}
				for i, name := range names {
					if _, ok := checks[name]; !ok {
						continue
					}
					v, err := valueconv.SQLServerMySQL(row[i], types[i])
					if err != nil {
						return fmt.Errorf("列 %s 无法无损写入: %w", name, err)
					}
					row[i] = v
				}
			}
			return checkRows(names, rows)
		})
	}
	if stream, ok := r.(oscarDamengTableStream); dst == "dameng" && r.DBType() == "oscar" && ok {
		// Pagination without a primary key cannot reliably cover every
		// row. Use the same cursor that recovery uses to read these tables.
		return stream.StreamOscarDamengTable(ctx, table, size, func(names, _ []string, rows [][]any) error {
			return checkRows(names, rows)
		})
	}
	key, err := r.GetPrimaryKey(ctx, table)
	if err != nil {
		return fmt.Errorf("核对修复列数据时读取主键: %w", err)
	}
	for offset := int64(0); ; offset += int64(size) {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, _, rows, err := r.ReadPage(ctx, table, key, offset, int64(size))
		if err != nil {
			return fmt.Errorf("读取表 %s 的数据以核对新列类型: %w", table, err)
		}
		if err := checkRows(names, rows); err != nil {
			return err
		}
		if len(rows) < size {
			return nil
		}
	}
}

func checkDamengRepairDecimal(src string, c source.ColumnInfo, capacity repairValueCheck) repairValueCheck {
	var encode func(any, string) (any, error)
	typ := c.DataType
	switch src {
	case "oracle":
		encode = valueconv.OracleDameng
		typ = source.OracleDamengSourceType(c)
	case "oscar":
		encode = valueconv.OscarDameng
	default:
		return capacity
	}
	return func(v any) error {
		if err := capacity(v); err != nil {
			return err
		}
		_, err := encode(v, typ)
		return err
	}
}

func isRepairDecimalType(base string) bool {
	switch base {
	case "DECIMAL", "DEC", "NUMERIC", "NUMBER":
		return true
	}
	return false
}

func repairTargetValueCheck(typ, dst string) repairValueCheck {
	base, args, param := strings.Cut(typ, "(")
	unsigned := strings.Contains(typ, " UNSIGNED") || dst == "sqlserver" && base == "TINYINT"
	base = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(base, " UNSIGNED ZEROFILL"), " UNSIGNED"))
	bits := map[string]uint{"TINYINT": 8, "SMALLINT": 16, "INT2": 16, "MEDIUMINT": 24, "INTEGER": 32, "INT": 32, "INT4": 32, "BIGINT": 64, "INT8": 64}[base]
	if bits > 0 {
		limitBits := bits
		if !unsigned {
			limitBits--
		}
		limit := new(big.Int).Lsh(big.NewInt(1), limitBits)
		minimum := new(big.Int)
		if !unsigned {
			minimum.Neg(limit)
		}
		return func(v any) error {
			integerDigits, fraction, err := valueconv.SQLServerDecimalDigits(v)
			if err != nil || fraction != 0 || integerDigits > 20 {
				return fmt.Errorf("有小数或超出整数范围")
			}
			n, ok := new(big.Rat).SetString(strings.TrimSpace(valueconv.OracleText(v)))
			if !ok || !n.IsInt() || n.Num().Cmp(minimum) < 0 || n.Num().Cmp(limit) >= 0 {
				return fmt.Errorf("超出整数范围")
			}
			return nil
		}
	}
	if !param {
		return nil
	}
	args, _, hasEnd := strings.Cut(args, ")")
	if !hasEnd {
		return nil
	}
	first, rest, _ := strings.Cut(args, ",")
	n, err := strconv.Atoi(first)
	if err == nil && n > 0 && isRepairDecimalType(base) {
		scale := 0
		if rest != "" {
			scale, err = strconv.Atoi(rest)
		}
		if err != nil || scale < 0 || scale > n {
			return nil // Route-specific conversion validates special numeric scales.
		}
		return func(v any) error {
			integer, fraction, err := valueconv.SQLServerDecimalDigits(v)
			if err != nil || integer > n-scale || fraction > scale {
				return fmt.Errorf("整数位或小数位超出目标精度")
			}
			if unsigned && strings.HasPrefix(strings.TrimSpace(valueconv.OracleText(v)), "-") && (integer > 0 || fraction > 0) {
				return fmt.Errorf("负值不能写入无符号类型")
			}
			return nil
		}
	}
	first, unit, _ := strings.Cut(first, " ")
	n, err = strconv.Atoi(first)
	if err != nil || n < 1 {
		return nil
	}
	switch base {
	case "CHAR", "CHARACTER", "VARCHAR", "CHARACTER VARYING", "VARCHAR2", "NCHAR", "NVARCHAR", "NVARCHAR2", "BPCHAR":
		return func(v any) error {
			text := valueconv.OracleText(v)
			if !utf8.ValidString(text) {
				return fmt.Errorf("源数据不是有效字符文本")
			}
			length := utf8.RuneCountInString(text)
			if unit == "BYTE" || dst == "sqlserver" && base == "VARCHAR" {
				length = len(text)
			} else if dst == "sqlserver" {
				for _, r := range text {
					if r > 0xffff {
						length++
					}
				}
			}
			if length > n {
				return fmt.Errorf("字符长度超限")
			}
			return nil
		}
	}
	return nil
}
