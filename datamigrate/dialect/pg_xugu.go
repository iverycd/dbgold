package dialect

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

func PGXuguColumnDeclaration(c source.ColumnInfo, targetName string) (string, error) {
	return pgXuguColumnDeclaration(c, targetName, TypeOpt{})
}

func pgXuguColumnDeclaration(c source.ColumnInfo, targetName string, opt TypeOpt) (string, error) {
	if !xuguValidName(targetName) || c.Generated != "" {
		return "", fmt.Errorf("虚谷列名无效或 PG 生成列表达式不能等价迁移")
	}
	typ, err := tableColumnType(opt, c, func() (string, error) { return typemap.PGToXugu(c) })
	if err != nil {
		return "", err
	}
	def := NewXugu().QuoteIdent(targetName) + " " + typ
	if c.Identity != "" && c.Identity != "0" || strings.EqualFold(c.Extra, "auto_increment") {
		next, err := strconv.ParseInt(c.XuguIdentityNext, 10, 64)
		step := c.XuguIdentityIncrement
		if step == 0 {
			step = 1
		}
		if err != nil || next <= 0 || step < 1 || typ != "SMALLINT" && typ != "INTEGER" && typ != "BIGINT" {
			return "", fmt.Errorf("PG 序列缺少可保留的虚谷 IDENTITY 续号、步长或整数类型")
		}
		if _, err := valueconv.PGXuguValue(c, typ, next); err != nil {
			return "", fmt.Errorf("PG 序列续号: %w", err)
		}
		def += fmt.Sprintf(" IDENTITY(%d,%d)", next, step)
	}
	if !c.IsNullable {
		def += " NOT NULL"
	}
	if c.Default == nil || c.XuguIdentityNext != "" {
		return def, nil
	}
	v, err := pgXuguDefault(c, typ)
	if err != nil {
		return "", source.PGXuguDefinitionError{Cause: fmt.Errorf("PG 默认值 %s 不能移入虚谷 %s: %w", *c.Default, typ, err), SQL: *c.Default}
	}
	if v == "NULL" && !c.IsNullable {
		// Omitting DEFAULT NULL preserves PG's rejection of missing values.
		return def, nil
	}
	return def + " DEFAULT " + v, nil
}

func pgXuguDefault(c source.ColumnInfo, mapped string) (string, error) {
	tokens, err := sqlsyntax.Lex(*c.Default)
	if err != nil {
		return "", err
	}
	tokens = pgOracleUnwrap(tokens)
	if len(tokens) == 0 {
		return "", fmt.Errorf("表达式为空")
	}
	if len(tokens) == 1 && tokens[0].Is("CURRENT_DATE") && mapped == "DATE" {
		return "CURRENT_DATE", nil
	}
	if (tokens[0].Is("CURRENT_TIMESTAMP") || tokens[0].Is("LOCALTIMESTAMP") || tokens[0].Is("NOW")) && strings.HasPrefix(mapped, "DATETIME(") {
		switch {
		case len(tokens) == 1 && !tokens[0].Is("NOW"), len(tokens) == 3 && tokens[1].Is("(") && tokens[2].Is(")"):
			return fmt.Sprintf("CURRENT_TIMESTAMP(%d)", c.DateTimePrecision), nil
		case len(tokens) == 4 && !tokens[0].Is("NOW") && tokens[1].Is("(") && tokens[2].Kind == 'n' && tokens[3].Is(")"):
			p, err := strconv.Atoi(tokens[2].Text)
			if err == nil && p >= 0 && p <= 6 {
				return fmt.Sprintf("CURRENT_TIMESTAMP(%d)", p), nil
			}
		}
		return "", fmt.Errorf("当前时间函数精度无效")
	}
	if strings.HasPrefix(mapped, "BIT(") || strings.HasPrefix(mapped, "VARBIT(") {
		return pgXuguBitDefault(tokens, c, mapped)
	}
	raw, err := pgXuguLiteral(tokens)
	if err != nil {
		return "", err
	}
	if raw == nil {
		return "NULL", nil
	}
	if mapped == "BLOB" {
		encoded, ok := strings.CutPrefix(raw.(string), `\x`)
		if !ok {
			return "", fmt.Errorf("bytea 常量需要十六进制格式")
		}
		raw, err = hex.DecodeString(encoded)
		if err != nil {
			return "", err
		}
	}
	value, err := valueconv.PGXuguValue(c, mapped, raw)
	if err != nil {
		return "", err
	}
	switch v := value.(type) {
	case valueconv.XuguBits:
		return "B'" + string(v) + "'", nil
	case bool:
		return strings.ToUpper(strconv.FormatBool(v)), nil
	case []byte:
		return fmt.Sprintf("X'%X'", v), nil
	case string:
		if strings.HasPrefix(mapped, "NUMERIC(") {
			return v, nil
		}
		return sqlsyntax.QuoteXuguString(v)
	default:
		return fmt.Sprint(v), nil
	}
}

func pgXuguBitDefault(tokens []sqlsyntax.Token, c source.ColumnInfo, mapped string) (string, error) {
	if len(tokens) >= 2 && tokens[0].Is("B") && tokens[1].Kind == 's' {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 || (tokens[0].Kind != 's' && !tokens[0].Is("NULL")) {
		return "", fmt.Errorf("BIT 默认值必须为位串常量")
	}
	literal := tokens[0]
	tokens = tokens[1:]
	for len(tokens) >= 2 && tokens[0].Is("::") {
		fixed := pgOracleBuiltinToken(tokens[1], "bit")
		if !fixed && !pgOracleBuiltinToken(tokens[1], "varbit") {
			break
		}
		tokens = tokens[2:]
		if fixed && len(tokens) > 0 && tokens[0].Is("VARYING") {
			fixed = false
			tokens = tokens[1:]
		}
		var width int64
		if fixed {
			width = 1
		}
		if len(tokens) >= 3 && tokens[0].Is("(") && tokens[1].Kind == 'n' && tokens[2].Is(")") {
			var err error
			width, err = strconv.ParseInt(tokens[1].Text, 10, 64)
			if err != nil || width < 1 {
				return "", fmt.Errorf("BIT 默认值类型宽度无效")
			}
			tokens = tokens[3:]
		}
		n := int64(len(literal.Value))
		if literal.Kind == 's' && (fixed && n != width || !fixed && width > 0 && n > width) {
			return "", fmt.Errorf("PG BIT 默认值转换会截断或填充位串")
		}
	}
	if len(tokens) != 0 {
		return "", fmt.Errorf("不支持的 PG BIT 默认值类型转换")
	}
	if literal.Is("NULL") {
		return "NULL", nil
	}
	v, err := valueconv.PGXuguValue(c, mapped, literal.Value)
	if err != nil {
		return "", err
	}
	return "B'" + string(v.(valueconv.XuguBits)) + "'", nil
}

// PGXuguNumericDefaultLiteral validates the PG expression before choosing a
// fixed target precision. The exact decimal text participates in inference.
func PGXuguNumericDefaultLiteral(c source.ColumnInfo) (any, error) {
	if c.Default == nil || strings.EqualFold(c.Extra, "auto_increment") {
		return nil, nil
	}
	ts, err := sqlsyntax.Lex(*c.Default)
	if err != nil {
		return nil, err
	}
	return pgXuguLiteral(pgOracleUnwrap(ts))
}

func pgXuguLiteral(tokens []sqlsyntax.Token) (any, error) {
	p := sqlsyntax.Expr{Tokens: tokens, TypedLiteral: true}
	literal, err := p.Parse()
	if err != nil {
		return nil, err
	}
	if literal == "NULL" {
		return nil, nil
	}
	// Both target planners accept exactly one validated scalar value.
	return pgMySQLLiteralValue(literal)
}

func pgXuguIndexSupported(i source.IndexInfo) bool {
	p := i.PG
	if p == nil {
		return true
	}
	if p.KeyCount != len(i.Columns) || p.Expressions != "" || p.Predicate != "" && !i.PGXuguNullFilteredUnique || p.NonDefaultOpClass || p.NonDefaultCollation || p.NullsNotDistinct || !p.Valid || !p.Immediate || p.Deferrable || p.InitiallyDeferred || p.ConstraintType != "" && !p.Validated {
		return false
	}
	for _, v := range p.Options {
		if v != 0 && v != 3 {
			return false
		} // PG default ASC NULLS LAST and DESC NULLS FIRST.
	}
	return true
}

// PG can restrict SET NULL/DEFAULT to an explicit subset of FK columns.
func pgXuguForeignKeySupported(f source.FKInfo) bool {
	p := f.PG
	if p == nil {
		return true
	}
	if !p.Validated || p.Deferrable || p.InitiallyDeferred || p.Match != "s" || f.OnDelete == "" || f.OnUpdate == "" {
		return false
	}
	tokens, err := sqlsyntax.Lex(p.Definition)
	if err != nil {
		return false
	}
	for i := 0; i+2 < len(tokens); i++ {
		if tokens[i].Is("SET") && (tokens[i+1].Is("NULL") || tokens[i+1].Is("DEFAULT")) && tokens[i+2].Is("(") {
			return false
		}
	}
	return true
}

func PGXuguCheckStatement(schema, table string, check source.PGObject, columns []source.ColumnInfo, name NameFunc) (Statement, error) {
	if name == nil {
		name = func(s string) string { return s }
	}
	if check.Kind != "check" || check.Reason != "" || !xuguValidName(name(check.Name)) || check.PG != nil && (check.PG.Type != "c" || !check.PG.Validated || check.PG.NoInherit || check.PG.Deferrable) {
		return Statement{}, fmt.Errorf("虚谷无法保留约束 %s 的检查语义", check.Name)
	}
	expr, err := PGXuguCheckExpression(check.Definition, columns, name)
	if err != nil {
		return Statement{}, err
	}
	d := NewXugu()
	return Statement{SQL: "ALTER TABLE " + d.QualifyTable(schema, table) + " ADD CONSTRAINT " + d.QuoteIdent(name(check.Name)) + " CHECK (" + expr + ")"}, nil
}

// PGXuguCheckExpression is also used to compare the actual target CHECK with
// the projected source CHECK. Both sides must parse to the same expression.
func PGXuguCheckExpression(def string, columns []source.ColumnInfo, name NameFunc) (string, error) {
	tokens, err := sqlsyntax.Lex(def)
	if err != nil {
		return "", err
	}
	if len(tokens) > 0 && tokens[0].Is("CHECK") {
		tokens = tokens[1:]
	}
	p := sqlsyntax.Expr{Tokens: tokens, NativeBoolean: true, StringLiteral: sqlsyntax.QuoteXuguString, Resolve: func(parts []string) (string, error) {
		if len(parts) == 1 {
			for _, c := range columns {
				if c.Name == parts[0] {
					return NewXugu().QuoteIdent(name(c.Name)), nil
				}
			}
		}
		return "", fmt.Errorf("CHECK 中的列 %q 无法解析", strings.Join(parts, "."))
	}}
	return p.Parse()
}
