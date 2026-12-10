package dialect

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

type XuguDialect struct{}

func NewXugu() *XuguDialect                     { return &XuguDialect{} }
func (*XuguDialect) Name() string               { return "xugu" }
func (*XuguDialect) Caps() Capabilities         { return Capabilities{} }
func (*XuguDialect) QuoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func (d *XuguDialect) QualifyTable(schema, table string) string {
	if schema == "" {
		return d.QuoteIdent(table)
	}
	return d.QuoteIdent(schema) + "." + d.QuoteIdent(table)
}
func (*XuguDialect) MapType(c source.ColumnInfo, src string, _ TypeOpt) string {
	if source.IsPGFamily(src) {
		t, _ := typemap.PGToXugu(c)
		return t
	}
	if src != "mysql" {
		return ""
	}
	t, _ := typemap.MySQLToXugu(c)
	return t
}

var xuguCurrentTime = regexp.MustCompile(`(?i)^(?:current_timestamp|now)(?:\(([0-6]?)\))?$`)
var xuguBitDefault = regexp.MustCompile(`(?i)^b'([01]+)'$`)

func XuguColumnDeclaration(c source.ColumnInfo, targetName string) (string, error) {
	return xuguColumnDeclaration(c, targetName, TypeOpt{})
}

func xuguColumnDeclaration(c source.ColumnInfo, targetName string, opt TypeOpt) (string, error) {
	if c.Generated != "" || strings.Contains(strings.ToUpper(c.Extra), "VIRTUAL GENERATED") || strings.Contains(strings.ToUpper(c.Extra), "STORED GENERATED") {
		return "", fmt.Errorf("生成列暂不能等价迁移")
	}
	typ, err := tableColumnType(opt, c, func() (string, error) { return typemap.MySQLToXugu(c) })
	if err != nil {
		return "", err
	}
	if !xuguValidName(targetName) {
		return "", fmt.Errorf("列名超出虚谷标识符范围")
	}
	quoted := NewXugu().QuoteIdent(targetName)
	definition := quoted + " " + typ
	extra := strings.ToLower(strings.TrimSpace(c.Extra))
	if strings.Contains(extra, "invisible") {
		return "", fmt.Errorf("无法保留列属性 %s", c.Extra)
	}
	if _, expr, ok := strings.Cut(extra, "on update "); ok {
		parts := xuguCurrentTime.FindStringSubmatch(strings.TrimSpace(expr))
		if !strings.EqualFold(c.DataType, "timestamp") || parts == nil {
			return "", fmt.Errorf("无法保留列属性 %s", c.Extra)
		}
		precision := int64(0)
		if parts[1] != "" {
			precision, _ = strconv.ParseInt(parts[1], 10, 64)
		}
		if precision != c.DateTimePrecision {
			return "", fmt.Errorf("自动更新时间精度与 %s 不同", typ)
		}
		definition += " AUTO UPDATE"
	}
	if strings.Contains(extra, "auto_increment") {
		start, err := strconv.ParseInt(c.XuguIdentityNext, 10, 64)
		if err != nil || start <= 0 {
			return "", fmt.Errorf("AUTO_INCREMENT 下一值 %q 无效或超出虚谷自增范围", c.XuguIdentityNext)
		}
		switch typ {
		case "TINYINT", "SMALLINT", "INT", "INTEGER", "BIGINT":
			if _, err := valueconv.MySQLXuguValue(c, typ, start); err != nil {
				return "", fmt.Errorf("AUTO_INCREMENT 下一值: %w", err)
			}
		default:
			return "", fmt.Errorf("虚谷 %s 不支持整数自增列", typ)
		}
		definition += fmt.Sprintf(" IDENTITY(%d,1)", start)
	}
	if !c.IsNullable {
		definition += " NOT NULL"
	}
	if c.Default != nil && !strings.Contains(extra, "auto_increment") {
		v, err := xuguDefault(c, typ)
		if err != nil {
			return "", err
		}
		definition += " DEFAULT " + v
	} else if strings.EqualFold(c.DataType, "timestamp") && c.IsNullable {
		// Xugu fills an omitted TIMESTAMP with the current time if the
		// column has no explicit default and auto_set_timestamp is enabled.
		definition += " DEFAULT NULL"
	}
	if strings.EqualFold(c.DataType, "enum") {
		values, err := sqlsyntax.MySQLEnumSetMembers(c.FormattedType, "enum")
		if err != nil {
			return "", err
		}
		for i, v := range values {
			values[i], err = sqlsyntax.QuoteXuguString(v)
			if err != nil {
				return "", fmt.Errorf("ENUM 标签: %w", err)
			}
			// Comparing the encoded text prevents a case-insensitive target
			// collation from admitting noncanonical spellings as stored values.
			values[i] = "HEX(" + values[i] + ")"
		}
		definition += " CHECK (HEX(" + quoted + ") IN (" + strings.Join(values, ", ") + "))"
	}
	return definition, nil
}

func xuguDefault(c source.ColumnInfo, typ string) (string, error) {
	raw := *c.Default
	kind := strings.ToLower(c.DataType)
	generated := strings.Contains(strings.ToLower(c.Extra), "default_generated")
	if (kind == "datetime" || kind == "timestamp") && xuguCurrentTime.MatchString(raw) {
		parts := xuguCurrentTime.FindStringSubmatch(raw)
		if parts[1] != "" {
			return "CURRENT_TIMESTAMP(" + parts[1] + ")", nil
		}
		return "CURRENT_TIMESTAMP", nil
	}
	if generated {
		return "", fmt.Errorf("无法保留 MySQL 表达式默认值 %q", raw)
	}
	binary := kind == "binary" || kind == "varbinary" || strings.Contains(kind, "blob")
	if !binary && strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("默认值含 NUL，无法写入 DDL")
	}
	if kind == "bit" {
		bits := xuguBitDefault.FindStringSubmatch(raw)
		if bits == nil {
			return "", fmt.Errorf("无法识别 BIT 默认值 %q", raw)
		}
		if typ == "BOOLEAN" {
			n, e := strconv.ParseUint(bits[1], 2, 1)
			if e != nil {
				return "", e
			}
			return strings.ToUpper(strconv.FormatBool(n != 0)), nil
		}
		var width int
		fmt.Sscanf(typ, "BIT(%d)", &width)
		if len(bits[1]) > width {
			return "", fmt.Errorf("BIT 默认值超出 %s", typ)
		}
		return "B'" + strings.Repeat("0", width-len(bits[1])) + bits[1] + "'", nil
	}
	var input any = raw
	if binary {
		input = []byte(raw)
	}
	value, err := valueconv.MySQLXuguValue(c, typ, input)
	if err != nil {
		return "", fmt.Errorf("默认值不能写入 %s: %w", typ, err)
	}
	switch v := value.(type) {
	case int64:
		if typ == "INTERVAL YEAR" {
			return fmt.Sprintf("INTERVAL '%d' YEAR", v), nil
		}
		return strconv.FormatInt(v, 10), nil
	case bool:
		return strings.ToUpper(strconv.FormatBool(v)), nil
	case []byte:
		return fmt.Sprintf("X'%X'", v), nil
	case string:
		if strings.HasPrefix(typ, "NUMERIC(") {
			return v, nil
		}
		return sqlsyntax.QuoteXuguString(v)
	default:
		return fmt.Sprint(v), nil
	}
}

func xuguValidName(s string) bool {
	return s != "" && len(s) <= 127 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func (d *XuguDialect) CreateTableStatements(schema string, info *source.TableDDLInfo, src string, opt TypeOpt, name NameFunc) ([]Statement, error) {
	pg := source.IsPGFamily(src)
	if (!pg && src != "mysql") || info == nil || len(info.Columns) == 0 {
		return nil, fmt.Errorf("虚谷建表缺少支持的源列元数据")
	}
	if name == nil {
		name = func(s string) string { return s }
	}
	table := name(info.TableName)
	if !xuguValidName(table) || schema != "" && !xuguValidName(schema) {
		return nil, fmt.Errorf("虚谷目标表或模式名无效: %q.%q", schema, table)
	}
	columns := make([]string, len(info.Columns))
	seen := map[string]bool{}
	identityKey := ""
	for i, c := range info.Columns {
		col := name(c.Name)
		if seen[col] {
			return nil, fmt.Errorf("表 %s 的目标列名 %s 冲突", table, col)
		}
		seen[col] = true
		declare := xuguColumnDeclaration
		if pg {
			declare = pgXuguColumnDeclaration
		}
		def, err := declare(c, col, opt)
		if err != nil {
			return nil, fmt.Errorf("表 %s 列 %s: %w", info.TableName, c.Name, err)
		}
		columns[i] = "  " + def
		if c.XuguIdentityPrimaryKey || pg && c.XuguIdentityKeyName != "" {
			keyName := d.IndexName(source.IndexInfo{TableName: table, IsPrimary: true})
			if pg && c.XuguIdentityKeyName != "" {
				keyName = name(c.XuguIdentityKeyName)
			}
			if !xuguValidName(keyName) {
				return nil, fmt.Errorf("虚谷自增约束名 %q 无效", keyName)
			}
			kind := "UNIQUE"
			if c.XuguIdentityPrimaryKey {
				kind = "PRIMARY KEY"
			}
			identityKey = "  CONSTRAINT " + d.QuoteIdent(keyName) + " " + kind + " (" + d.QuoteIdent(col) + ")"
		}
	}
	// Xugu creates a unique key for IDENTITY. Declare the source primary key
	// in the same CREATE TABLE so the server uses it instead of a separate key.
	if identityKey != "" {
		columns = append(columns, identityKey)
	}
	qt := d.QualifyTable(schema, table)
	return []Statement{{SQL: "DROP TABLE IF EXISTS " + qt + " RESTRICT"}, {SQL: "CREATE TABLE " + qt + " (\n" + strings.Join(columns, ",\n") + "\n)"}}, nil
}

// Identity definitions are part of CREATE TABLE and share its repair record.
func (*XuguDialect) SequenceStatements(string, source.SequenceInfo, string) []Statement { return nil }
func (d *XuguDialect) IndexName(i source.IndexInfo) string {
	name := i.TableName + "_" + i.IndexName
	if i.IsPrimary {
		name = "PK_" + i.TableName
	}
	if i.PG != nil && (i.PG.ConstraintType == "p" || i.PG.ConstraintType == "u") && i.IndexName != "" {
		// PG keeps the backing index and its owning key constraint under
		// the same name. The caller has already mapped its case.
		name = i.IndexName
	}
	if len(name) <= 127 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	cut := 110
	for !utf8.RuneStart(name[cut]) {
		cut--
	}
	return fmt.Sprintf("%s_%x", name[:cut], sum[:8])
}
func (d *XuguDialect) IndexStatements(schema string, i source.IndexInfo) []Statement {
	if !pgXuguIndexSupported(i) || len(i.Columns) == 0 || i.Unsupported != "" || i.MySQLExpression != "" || (i.Method != "" && !strings.EqualFold(i.Method, "BTREE")) {
		return nil
	}
	for _, p := range i.MySQLPrefixLengths {
		if p > 0 {
			return nil
		}
	}
	cols := strings.Join(orderedIndexColumns(d, i), ", ")
	table := d.QualifyTable(schema, i.TableName)
	idx := d.QuoteIdent(d.IndexName(i))
	if i.IsPrimary {
		return []Statement{{SQL: "ALTER TABLE " + table + " ADD CONSTRAINT " + idx + " PRIMARY KEY (" + cols + ")"}}
	}
	if i.PG != nil && i.PG.ConstraintType == "u" {
		if !i.IsUnique {
			return nil
		}
		return []Statement{{SQL: "ALTER TABLE " + table + " ADD CONSTRAINT " + idx + " UNIQUE (" + cols + ")"}}
	}
	unique := ""
	if i.IsUnique {
		unique = "UNIQUE "
	}
	return []Statement{{SQL: "CREATE " + unique + "INDEX " + idx + " ON " + table + " (" + cols + ")"}}
}
func (d *XuguDialect) ForeignKeyStatements(schema string, f source.FKInfo) []Statement {
	if !pgXuguForeignKeySupported(f) {
		return nil
	}
	if f.Unsupported != "" || len(f.Columns) == 0 || len(f.RefColumns) != len(f.Columns) {
		return nil
	}
	cols := func(names []string) string {
		q := make([]string, len(names))
		for i, n := range names {
			q[i] = d.QuoteIdent(n)
		}
		return strings.Join(q, ", ")
	}
	sql := "ALTER TABLE " + d.QualifyTable(schema, f.TableName) + " ADD CONSTRAINT " + d.QuoteIdent(f.ConstraintName) + " FOREIGN KEY (" + cols(f.Columns) + ") REFERENCES " + d.QualifyTable(schema, f.RefTable) + " (" + cols(f.RefColumns) + ")"
	for _, action := range []struct{ clause, value string }{{"DELETE", f.OnDelete}, {"UPDATE", f.OnUpdate}} {
		switch v := strings.ToUpper(strings.TrimSpace(action.value)); v {
		case "":
		case "RESTRICT":
			// MySQL/InnoDB checks RESTRICT immediately. In Xugu RESTRICT
			// may propagate an update, while NO ACTION rejects the change.
			sql += " ON " + action.clause + " NO ACTION"
		case "NO ACTION", "CASCADE", "SET NULL", "SET DEFAULT":
			sql += " ON " + action.clause + " " + v
		default:
			return nil
		}
	}
	return []Statement{{SQL: sql}}
}
func (d *XuguDialect) ViewStatements(schema string, v source.ViewInfo) []Statement {
	if v.Unsupported != "" || strings.TrimSpace(v.Definition) == "" {
		return nil
	}
	return []Statement{{SQL: "CREATE OR REPLACE VIEW " + d.QualifyTable(schema, v.ViewName) + " AS " + v.Definition}}
}
func (*XuguDialect) AdjustViewDefinition(def string) string { return def }
func (d *XuguDialect) CommentStatements(schema string, c source.CommentInfo) []Statement {
	text, err := sqlsyntax.QuoteXuguString(c.Comment)
	if err != nil {
		return nil
	}
	target := "TABLE " + d.QualifyTable(schema, c.TableName)
	if c.ColumnName != "" {
		target = "COLUMN " + d.QualifyTable(schema, c.TableName) + "." + d.QuoteIdent(c.ColumnName)
	}
	return []Statement{{SQL: "COMMENT ON " + target + " IS " + text}}
}
