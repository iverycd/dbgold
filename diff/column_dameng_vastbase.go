package diff

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

const implicitDamengLength = "达梦目标列的长度单位未确认为字符，请选择 CHAR 单位或核查目标定义"

func projectDamengVastbaseColumn(c Column, name string, from, to Catalog, options Options) projectedColumn {
	d, issue := damengVastbaseDefinition(c, from)
	d.Name = name
	mapped, mappingIssue := damengVastbaseType(d.Type, to, options)
	d.Type = mapped
	out := projectedColumn{definition: d, reason: firstReason(issue, mappingIssue)}
	if !validIdentifier(to, name) {
		out.reason = "目标列名不符合数据库限制"
	}
	if !standardType(to.Product, mapped) {
		out.reason = firstReason(out.reason, "目标类型需要人工适配")
	}
	if out.reason != "" {
		return out
	}
	out.body = quote(to.Product, name) + " " + mapped
	if d.Default != nil {
		out.body += " DEFAULT " + *d.Default
	}
	if !d.Nullable {
		out.body += " NOT NULL"
	}
	return out
}

// Compare against a copy. The displayed target must retain the catalog's
// spelling, including any casts on its default.
func compareDamengVastbaseColumn(expected projectedColumn, current Column, dst Catalog) (projectedColumn, columnDefinition, string) {
	actual, reason := damengVastbaseDefinition(current, dst)
	// For an existing column the catalog, not the CREATE option, determines
	// whether an unspecified length is measured in characters.
	if expected.reason == implicitDamengLength && reason == "" && strings.HasSuffix(actual.Type, " char)") {
		expected.definition.Type = strings.TrimSuffix(expected.definition.Type, ")") + " char)"
		expected.reason = ""
	}
	return expected, actual, reason
}

// Use the same checks on both ends. For example TEXT -> jsonb needs review
// even though converting the source TEXT by itself is unambiguous.
func damengVastbaseDefinition(c Column, db Catalog) (columnDefinition, string) {
	d := displayColumn(c)
	raw := strings.ToLower(strings.TrimSpace(source.FormatColumnType(c.ColumnInfo)))
	d.Type = canonicalType(db.Product, raw)
	switch {
	case c.Unsupported != "":
		return d, c.Unsupported
	case d.Identity != "" || c.IdentityInfo != nil:
		return d, "自增列和序列的跨库语义需要人工核查"
	case d.Generated != "" || d.Extra != "" || c.DefaultOnNull:
		return d, "生成列或特殊列属性需要人工核查"
	case d.Collation != "" || d.Charset != "":
		return d, "跨库字符集或排序规则需要人工核查"
	case c.TypeKind != "" && c.TypeKind != "b" || c.TypeSchema != "" && c.TypeSchema != "pg_catalog" && c.TypeSchema != "sys_catalog":
		return d, "自定义类型需要人工核查"
	case strings.Contains(d.Type, "with time zone") || strings.Contains(d.Type, "with local time zone"):
		return d, "跨库转换可能丢失时区信息"
	case d.Type == "jsonb" || d.Type == "json":
		return d, "文本与 JSON 类型的格式约束不同，需要人工核查"
	case d.Type == "boolean" || d.Type == "bit":
		return d, "布尔值与数值的取值范围不同，需要人工核查"
	}

	if db.Product == "dameng" {
		switch {
		case d.Type == "clob":
			d.Type = "text"
		case d.Type == "real" || d.Type == "double":
			// REAL may be backed by a decimal on Dameng. A matching
			// declaration alone is insufficient when the storage differs.
			expectedBytes := int64(8)
			if d.Type == "real" {
				expectedBytes = 4
				if c.DamengFloatStorage == "" && db.hasDamengSetting("NUMBER_MODE=1") {
					return d, "达梦 REAL 可能使用十进制存储，需要人工核查"
				}
			}
			if c.DamengFloatStorage != "" && c.DamengFloatStorage != d.Type ||
				c.DataLength != 0 && c.DataLength != expectedBytes {
				return d, "达梦浮点列的存储精度需要人工核查"
			}
		case strings.HasPrefix(d.Type, "nvarchar") && c.CharUsed == "B":
			return d, "达梦按字节计长，Vastbase 按字符计长，需要人工核查"
		case strings.HasPrefix(d.Type, "nvarchar("):
			d.Type = strings.Replace(d.Type, "nvarchar(", "nvarchar2(", 1)
		case strings.HasPrefix(d.Type, "varchar2(") || strings.HasPrefix(d.Type, "char("):
			if c.CharUsed == "B" || strings.HasSuffix(raw, " byte)") {
				return d, "达梦按字节计长，Vastbase 按字符计长，需要人工核查"
			}
			if !strings.HasSuffix(d.Type, " char)") {
				if c.CharUsed != "C" && !db.hasDamengSetting("LENGTH_IN_CHAR=1") {
					return d, "达梦列的长度单位不明，无法确认字符容量"
				}
				d.Type = strings.TrimSuffix(d.Type, ")") + " char)"
			}
		}
	}

	if !standardType(db.Product, d.Type) {
		return d, "列类型或长度不可确认，需要人工核查"
	}
	base, _, _ := strings.Cut(d.Type, "(")
	switch base {
	case "number", "numeric":
		m := typeArgs.FindStringSubmatch(d.Type)
		if m == nil {
			return d, "未限定精度的数值类型需要人工核查"
		}
		precision, _ := strconv.Atoi(m[2])
		scale, _ := strconv.Atoi(m[3])
		if precision < 1 || precision > 38 || scale < 0 || scale > precision {
			return d, "数值精度或小数位超出可确认的跨库范围"
		}
	case "timestamp", "time":
		if m := typeArgs.FindStringSubmatch(d.Type); m != nil {
			if precision, _ := strconv.Atoi(m[2]); precision > 6 {
				return d, "时间精度超过 6 位，需要人工核查"
			}
		}
	case "char", "varchar2", "nvarchar2", "character", "character varying":
		m := typeArgs.FindStringSubmatch(d.Type)
		if m == nil {
			return d, "字符长度未限定，需要人工核查"
		}
		if size, err := strconv.Atoi(m[2]); err != nil || size <= 0 {
			return d, "字符长度无效，需要人工核查"
		}
	case "tinyint", "uuid", "bit", "bit varying":
		return d, "跨库转换可能改变取值范围，需要人工核查"
	}
	if d.Default != nil {
		def, ok := damengVastbaseDefault(db.Product, d)
		if !ok {
			return d, "默认表达式需要人工核查"
		}
		d.Default = nil
		if def != "" {
			d.Default = &def
		}
	}
	return d, ""
}

// Only map explicitly supported types. The migration mappers intentionally
// accept lossy fallbacks such as an arbitrary PG type -> TEXT.
func damengVastbaseType(native string, to Catalog, options Options) (string, string) {
	base, _, _ := strings.Cut(native, "(")
	info := source.ColumnInfo{DataType: base}
	if m := typeArgs.FindStringSubmatch(native); m != nil {
		info.Length, _ = strconv.ParseInt(m[2], 10, 64)
		info.Precision = info.Length
		info.Scale, _ = strconv.ParseInt(m[3], 10, 64)
	}
	switch base {
	case "integer", "smallint", "bigint", "text", "date":
		return native, ""
	case "real":
		if to.hasDamengSetting("NUMBER_MODE=1") {
			return native, "目标达梦 REAL 可能使用十进制存储，需要人工核查"
		}
		return native, ""
	case "double":
		return "double precision", ""
	case "double precision":
		return "double", ""
	case "timestamp", "time", "timestamp without time zone", "time without time zone":
		// TIME without an explicit precision defaults to 0 in DM and 6 in PG.
		if native == "time" {
			return "time(0) without time zone", ""
		}
		if native == "time without time zone" {
			return "time(6)", ""
		}
		return canonicalType(to.Product, strings.TrimSuffix(native, " without time zone")), ""
	case "number", "blob", "varchar2", "nvarchar2", "char":
		if (base == "varchar2" || base == "nvarchar2" || base == "char") && info.Length <= 0 {
			return native, "字符长度未限定，需要人工核查"
		}
		if base == "nvarchar2" {
			info.DataType = "varchar2"
		}
		return canonicalType(to.Product, typemap.DaMengToPG(info, false, false)), ""
	case "numeric", "bytea", "character varying", "character", "jsonb", "json", "boolean", "uuid":
		mapped := canonicalType(to.Product, typemap.PGToDameng(info, options.CharInLength, options.UseNvarchar2))
		if base == "character varying" || base == "character" {
			if info.Length <= 0 || base == "character" && options.UseNvarchar2 {
				return mapped, "字符长度或定长语义需要人工核查"
			}
			if !options.UseNvarchar2 && !options.CharInLength {
				if !to.hasDamengSetting("LENGTH_IN_CHAR=1") {
					return mapped, implicitDamengLength
				}
				mapped = strings.TrimSuffix(mapped, ")") + " char)"
			}
		}
		return mapped, ""
	default:
		return native, "未确认跨库类型映射，需要人工核查"
	}
}

var damengVastbaseScalarCast = regexp.MustCompile(`(?i)^(NULL|[+0-9.e-]+)\s*::\s*([a-z][a-z0-9_ (),]*)$`)

// Accept a small grammar of scalar defaults. Rebuild literals and recognized
// keywords, never use an unverified catalog expression as target SQL.
func damengVastbaseDefault(product string, d columnDefinition) (string, bool) {
	expr := strings.TrimSpace(*d.Default)
	for len(expr) >= 2 && expr[0] == '(' && expr[len(expr)-1] == ')' {
		expr = strings.TrimSpace(expr[1 : len(expr)-1])
	}
	base, _, _ := strings.Cut(d.Type, "(")
	numeric := regexpNumericType(base)
	text := base == "char" || base == "character" || base == "varchar2" || base == "nvarchar2" || base == "character varying" || base == "text"
	validCast := func(cast string) bool {
		typ := canonicalType(product, cast)
		return typ == d.Type || typ == base
	}
	if m := damengVastbaseScalarCast.FindStringSubmatch(expr); m != nil {
		if product != "vastbase" || !validCast(m[2]) {
			return "", false
		}
		expr = m[1]
	}
	if strings.EqualFold(expr, "NULL") {
		return "", true
	}
	if m := stringDefault.FindStringSubmatch(expr); m != nil {
		if m[2] != "" && (product != "vastbase" || !validCast(m[2])) {
			return "", false
		}
		expr = strings.ReplaceAll(m[1], "''", "'")
		if text {
			return sqlString(expr), utf8.ValidString(expr) && !strings.ContainsAny(expr, "\x00\\")
		}
		if !numeric {
			return "", false
		}
	}
	if numeric && numericLiteral.MatchString(expr) {
		return expr, true
	}
	if strings.HasPrefix(base, "timestamp") {
		if m := currentTime.FindStringSubmatch(expr); m != nil {
			if m[1] != "" {
				return "CURRENT_TIMESTAMP(" + m[1] + ")", true
			}
			return "CURRENT_TIMESTAMP", true
		}
		if strings.EqualFold(expr, "now()") {
			return "CURRENT_TIMESTAMP", true
		}
	}
	for _, keyword := range []string{"date", "time"} {
		if (base == keyword || base == keyword+" without time zone") && strings.EqualFold(expr, "current_"+keyword) {
			return "CURRENT_" + strings.ToUpper(keyword), true
		}
	}
	return "", false
}
