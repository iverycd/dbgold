package dialect

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

type GBase8aDistribution struct {
	Mode    string   `json:"mode"`
	Columns []string `json:"columns,omitempty"`
}

type GBase8aWarning struct {
	Column string
	Reason string
}

type GBase8aDialect struct{}

func NewGBase8a() *GBase8aDialect                  { return &GBase8aDialect{} }
func (*GBase8aDialect) Name() string               { return "gbase8a" }
func (*GBase8aDialect) Caps() Capabilities         { return Capabilities{SupportsDistribute: true} }
func (*GBase8aDialect) QuoteIdent(s string) string { return NewMySQL().QuoteIdent(s) }
func (*GBase8aDialect) QualifyTable(schema, table string) string {
	return NewMySQL().QualifyTable(schema, table)
}
func (*GBase8aDialect) MapType(c source.ColumnInfo, src string, _ TypeOpt) string {
	if mapper, ok := typemap.Get(src, "gbase8a"); ok {
		return mapper(c, false, false)
	}
	return ""
}

var gbase8aReplicaSuffix = regexp.MustCompile(`(?i)_n[0-9]+$`)
var gbase8aIntegerLiteral = regexp.MustCompile(`^[+-]?[0-9]+$`)

// GBase8aString quotes strings for column definitions and view literals.
func GBase8aString(s string) string {
	// Single-quote doubling keeps this a single literal even when backslash
	// escaping has been disabled on the server.
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "''").Replace(s) + "'"
}

func gbase8aDistributionSQL(table string, dist GBase8aDistribution, types map[string]string, native string) (string, error) {
	if dist.Mode != "hash" && len(dist.Columns) > 0 {
		return "", fmt.Errorf("仅 HASH 分布允许指定分布列")
	}
	switch dist.Mode {
	case "", "random":
		return "", nil
	case "replicated":
		if gbase8aReplicaSuffix.MatchString(table) {
			return "", fmt.Errorf("复制表名称 %s 不能以 _n 加数字结尾", table)
		}
		return " REPLICATED", nil
	case "hash":
		if len(dist.Columns) == 0 {
			return "", fmt.Errorf("HASH 分布至少需要一列")
		}
		seen := map[string]bool{}
		cols := make([]string, len(dist.Columns))
		for i, n := range dist.Columns {
			t, ok := types[n]
			if !ok {
				return "", fmt.Errorf("HASH 分布列 %s 不在目标表中", n)
			}
			if seen[strings.ToLower(n)] {
				return "", fmt.Errorf("HASH 分布列 %s 重复", n)
			}
			seen[strings.ToLower(n)] = true
			if n == native {
				return "", fmt.Errorf("自增列 %s 不能作为 HASH 分布列", n)
			}
			kind, _, _ := strings.Cut(t, "(")
			switch kind {
			case "INT", "BIGINT", "SMALLINT", "TINYINT", "DECIMAL", "VARCHAR":
			default:
				return "", fmt.Errorf("HASH 分布列 %s 的目标类型 %s 不支持", n, t)
			}
			cols[i] = GBase8aString(n)
		}
		return " DISTRIBUTED BY (" + strings.Join(cols, ", ") + ")", nil
	default:
		return "", fmt.Errorf("未知的 GBase 8a 表分布方式 %q", dist.Mode)
	}
}

func (d *GBase8aDialect) CreateTableStatements(schema string, info *source.TableDDLInfo, src string, _ TypeOpt, name NameFunc) ([]Statement, error) {
	if info == nil {
		return nil, fmt.Errorf("GBase 8a 缺少源表定义")
	}
	if info.Partition != nil {
		return nil, fmt.Errorf("分区表需要通过 GBase 8a 迁移预检核对路由")
	}
	copyInfo := *info
	if name != nil {
		copyInfo.TableName = name(info.TableName)
	}
	copyInfo.Columns = make([]source.ColumnInfo, len(info.Columns))
	for i, raw := range info.Columns {
		c, err := source.GBase8aStaticColumn(src, raw)
		if err != nil {
			return nil, err
		}
		if name != nil {
			c.Name = name(raw.Name)
		}
		copyInfo.Columns[i] = c
	}
	stmts, _, _, err := d.PlanTable(schema, &copyInfo, GBase8aDistribution{}, "")
	return stmts, err
}

// PlanTable emits CREATE without IF NOT EXISTS: a concurrent table creation
// must fail this operation and must never be mistaken for our new table.
func (d *GBase8aDialect) PlanTable(schema string, info *source.TableDDLInfo, dist GBase8aDistribution, native string) ([]Statement, map[string]string, []GBase8aWarning, error) {
	if info == nil || len(info.Columns) == 0 {
		return nil, nil, nil, fmt.Errorf("GBase 8a 缺少源表列定义")
	}
	if len(info.Columns) > 2000 {
		return nil, nil, nil, fmt.Errorf("GBase 8a 每表最多支持 2000 列")
	}
	if !gbase8aIdentifier(info.TableName, 56) || len(info.TableName) > 64 {
		return nil, nil, nil, fmt.Errorf("GBase 8a 表名 %q 无效或过长", info.TableName)
	}
	var warnings []GBase8aWarning
	var defs []string
	types := make(map[string]string, len(info.Columns))
	seen := make(map[string]bool, len(info.Columns))
	for _, c := range info.Columns {
		if !gbase8aIdentifier(c.Name, 64) || seen[strings.ToLower(c.Name)] {
			return nil, nil, nil, fmt.Errorf("GBase 8a 列名 %q 无效或重复", c.Name)
		}
		seen[strings.ToLower(c.Name)] = true
		t, err := typemap.MySQLToGBase8a(c)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("列 %s: %w", c.Name, err)
		}
		types[c.Name] = t
		extra := strings.ToLower(c.Extra)
		def := "  " + d.QuoteIdent(c.Name) + " " + t
		if !c.IsNullable {
			def += " NOT NULL"
		}
		if c.Name == native {
			if c.IsNullable || !strings.Contains(extra, "auto_increment") || typemap.MySQLGBase8aIntegerType(c.DataType) == "" {
				return nil, nil, nil, fmt.Errorf("列 %s 不能声明原生自增", c.Name)
			}
			def += " AUTO_INCREMENT PRIMARY KEY"
		} else if c.Default != nil {
			v, ok := GBase8aDefaultValue(c, t)
			if ok {
				def += " DEFAULT " + GBase8aString(v)
			} else {
				reason := fmt.Sprintf("列 %s 的默认值无法等价转换，未设置目标默认值", c.Name)
				if typemap.MySQLGBase8aIntegerType(c.DataType) != "" && !strings.Contains(extra, "default_generated") && gbase8aIntegerLiteral.MatchString(*c.Default) {
					reason = fmt.Sprintf("列 %s 的默认值 %s 超出 %s 可用范围，未设置目标默认值", c.Name, *c.Default, t)
				}
				warnings = append(warnings, GBase8aWarning{Column: c.Name, Reason: reason})
			}
		}
		if strings.Contains(extra, "on update") {
			warnings = append(warnings, GBase8aWarning{Column: c.Name, Reason: fmt.Sprintf("列 %s 的 ON UPDATE 行为未保留", c.Name)})
		}
		if c.Comment != "" {
			if !gbase8aComment(c.Comment) {
				return nil, nil, nil, fmt.Errorf("列 %s 的注释过长或包含无效字符", c.Name)
			}
			def += " COMMENT " + GBase8aString(c.Comment)
		}
		defs = append(defs, def)
	}
	distribution, err := gbase8aDistributionSQL(info.TableName, dist, types, native)
	if err != nil {
		return nil, nil, nil, err
	}
	q := "CREATE TABLE " + d.QualifyTable(schema, info.TableName) + " (\n" + strings.Join(defs, ",\n") + "\n)" + distribution + " DEFAULT CHARSET=utf8mb4"
	if info.Comment != "" {
		if !gbase8aComment(info.Comment) {
			return nil, nil, nil, fmt.Errorf("表注释过长或包含无效字符")
		}
		q += " COMMENT " + GBase8aString(info.Comment)
	}
	return []Statement{{SQL: q}}, types, warnings, nil
}

func gbase8aIdentifier(s string, limit int) bool {
	return s != "" && !strings.HasSuffix(s, " ") && !strings.ContainsRune(s, 0) && utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit
}
func gbase8aComment(s string) bool {
	return utf8.ValidString(s) && len(s) <= 2000 && !strings.ContainsRune(s, 0)
}

// GBase8aDefaultValue returns the unquoted value for DDL and catalog verification.
func GBase8aDefaultValue(c source.ColumnInfo, t string) (string, bool) {
	if c.Default == nil {
		return "", false
	}
	v := *c.Default
	if strings.Contains(strings.ToLower(c.Extra), "default_generated") || strings.ContainsRune(v, 0) {
		return "", false
	}
	if limit := typemap.GBase8aIntegerLimit(t); limit > 0 {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < -limit || n > limit {
			return "", false
		}
		return strconv.FormatInt(n, 10), true
	}
	switch t {
	case "LONGTEXT", "TEXT", "BLOB", "LONGBLOB":
		return "", false
	case "DATETIME", "DATE", "TIME":
		if strings.HasPrefix(strings.ToUpper(v), "CURRENT_") || strings.HasPrefix(v, "0000-") {
			return "", false
		}
	}
	if strings.EqualFold(c.DataType, "bit") && len(v) >= 3 && strings.EqualFold(v[:2], "b'") && strings.HasSuffix(v, "'") {
		b, err := strconv.ParseUint(v[2:len(v)-1], 2, 64)
		return strconv.FormatUint(b, 10), err == nil
	}
	return v, true
}

func GBase8aIndexWarning(idx source.IndexInfo) string {
	switch {
	case idx.Unsupported != "":
		return idx.Unsupported
	case idx.IsPrimary || idx.IsUnique:
		return "GBase 8a 无法保证主键或唯一性约束，需在写入端防止重复值"
	case len(idx.Columns) != 1 || idx.MySQLExpression != "" || idx.MySQLTargetPrefix(0) > 0 || idx.Columns[0] == "":
		return "GBase 8a 哈希索引仅支持单个完整列"
	case len(idx.Descending) > 0 && idx.Descending[0]:
		return "GBase 8a 哈希索引不保留降序"
	}
	switch strings.ToUpper(idx.Method) {
	case "", "BTREE", "HASH":
		return ""
	}
	return "无法等价转换 " + idx.Method + " 索引"
}
func (d *GBase8aDialect) IndexStatements(schema string, idx source.IndexInfo) []Statement {
	if GBase8aIndexWarning(idx) != "" {
		return nil
	}
	return []Statement{{SQL: "CREATE INDEX " + d.QuoteIdent(idx.IndexName) + " ON " + d.QualifyTable(schema, idx.TableName) + " (" + d.QuoteIdent(idx.Columns[0]) + ") USING HASH GLOBAL"}}
}
func (d *GBase8aDialect) ViewStatements(schema string, v source.ViewInfo) []Statement {
	if v.Unsupported != "" || strings.TrimSpace(v.Definition) == "" {
		return nil
	}
	return []Statement{{SQL: "CREATE VIEW " + d.QualifyTable(schema, v.ViewName) + " AS " + v.Definition}}
}
func (*GBase8aDialect) SequenceStatements(string, source.SequenceInfo, string) []Statement {
	return nil
}
func (*GBase8aDialect) ForeignKeyStatements(string, source.FKInfo) []Statement   { return nil }
func (*GBase8aDialect) CommentStatements(string, source.CommentInfo) []Statement { return nil }
func (*GBase8aDialect) AdjustViewDefinition(def string) string                   { return def }
