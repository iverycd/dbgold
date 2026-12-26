package diff

import (
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
)

// An InnoDB FK may create its supporting index even though a PG or Dameng
// source did not declare one. Do not hide unrelated or differently shaped indexes.
func supportingForeignIndex(index Key, actual []Key, matched []bool) bool {
	if index.Kind != "index" || index.Unsupported != "" || len(index.PrefixLengths) > 0 ||
		!strings.EqualFold(index.Method, "btree") || slices.Contains(index.Descending, true) {
		return false
	}
	for i, key := range actual {
		if matched[i] && key.Kind == "foreign" && key.Unsupported == "" &&
			strings.EqualFold(index.Name, key.Name) && slices.EqualFunc(index.Columns, key.Columns, strings.EqualFold) {
			return true
		}
	}
	return false
}

// Never turn an overlong key into a prefix or silently alter uniqueness.
func (p *planner) mySQLKeyIssue(t *tableProjection, k Key) string {
	version, versionErr := dialect.ParseMySQLVersion(p.dst.MySQLVersion)
	if k.Kind == "check" {
		if versionErr != nil || !version.Checks() {
			return "无法确认目标 MySQL 会强制执行 CHECK 约束"
		}
		return ""
	}
	if (k.Kind == "index" || k.Kind == "unique") && strings.EqualFold(k.Name, "PRIMARY") {
		return "MySQL 保留 PRIMARY 作为主键索引名"
	}
	if len(k.Columns) > 16 {
		return "键的列数超过 MySQL 限制"
	}
	if slices.Contains(k.Descending, true) && (versionErr != nil || !version.AtLeast(8, 0, 1)) {
		return "无法确认目标 MySQL 支持降序索引"
	}
	width := 0
	for _, name := range k.Columns {
		col, ok := t.projectedDefinition(name)
		if !ok || col.reason != "" {
			return "索引或键依赖列的定义需要先处理"
		}
		if k.Kind == "primary" && col.definition.Nullable {
			return "无法将可空列直接设为 MySQL 主键"
		}
		typ := col.definition.Type
		switch {
		case strings.Contains(typ, "text"), strings.Contains(typ, "blob"):
			return "MySQL 大字段索引需要人工指定前缀"
		case strings.HasPrefix(typ, "char("), strings.HasPrefix(typ, "varchar("):
			if k.Kind == "primary" || k.Kind == "unique" {
				return "跨库文本键的排序规则与唯一性语义需要人工核查"
			}
			_, n, _ := strings.Cut(typ, "(")
			size, err := strconv.Atoi(strings.TrimSuffix(n, ")"))
			if err != nil || size < 1 {
				return "无法核实 MySQL 索引列的字符长度"
			}
			switch strings.ToLower(col.definition.Charset) {
			case "ascii", "latin1":
				width += size
			case "utf8", "utf8mb3":
				width += 3 * size
			default:
				width += 4 * size
			}
		case typ == "int":
			width += 4
		case typ == "smallint":
			width += 2
		case typ == "bigint":
			width += 8
		default:
			width += 32 // upper bound for the supported fixed-width types
		}
	}
	// Older configurations and tables without a confirmed row format
	// cannot be assumed to support large index prefixes.
	dynamic := p.src.Product != "dameng" // PG sources request DYNAMIC explicitly.
	if t.target != nil {
		dynamic = strings.EqualFold(t.target.MySQLRowFormat, "dynamic")
	}
	limit := 767
	if dynamic && versionErr == nil && version.Major >= 8 && p.dst.MySQLPageSize >= 4096 {
		limit = min(3072, p.dst.MySQLPageSize*3/16)
	}
	if width > limit {
		return "索引预计宽度超过已确认的 InnoDB 范围，需要人工核查"
	}
	return ""
}
