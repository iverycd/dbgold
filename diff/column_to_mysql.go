package diff

import (
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

// Structure comparison can consult the catalogs only. Migration also has
// data-dependent conversions (notably unbounded NUMERIC) and lossy fallbacks.
// Only project types whose declaration can be determined from the catalog.
func projectToMySQLColumn(c Column, name string, from, to Catalog) projectedColumn {
	d := displayColumn(c)
	d.Name = name
	out := projectedColumn{definition: d}
	switch {
	case c.Unsupported != "":
		out.reason = c.Unsupported
	case !validIdentifier(to, name):
		out.reason = "目标列名不符合 MySQL 限制"
	case d.Identity != "" || c.IdentityInfo != nil:
		out.reason = "自增列及其序列参数需要人工核查"
	case d.Generated != "" || d.Extra != "" || c.DefaultOnNull:
		out.reason = "生成列或特殊列属性需要人工核查"
	case d.Collation != "" || d.Charset != "":
		out.reason = "源列的字符集或自定义排序规则需要人工核查"
	case c.TypeKind != "" && c.TypeKind != "b" || c.TypeSchema != "" && c.TypeSchema != "pg_catalog" && c.TypeSchema != "sys_catalog":
		out.reason = "扩展类型或自定义类型需要人工核查"
	default:
		out.reason = commentIssue(c.Comment, 1024)
	}
	if out.reason != "" {
		return out
	}

	raw := strings.ToLower(strings.TrimSpace(source.FormatColumnType(c.ColumnInfo)))
	d.Type = canonicalType(from.Product, raw)
	mapped, issue := toMySQLType(c, raw, d.Type, from)
	if issue != "" {
		out.reason = issue
		return out
	}
	out.definition.Type = mapped
	if strings.HasPrefix(mapped, "varchar(") || strings.HasPrefix(mapped, "char(") || mapped == "longtext" {
		// ADD COLUMN inherits the table defaults. For CREATE, PG sources
		// inherit the database defaults; DM requests utf8mb4 without COLLATE.
		if from.Product == "dameng" && !to.MySQLExisting {
			out.definition.Charset = "utf8mb4"
		} else {
			if !sqlWord.MatchString(to.MySQLCharset) || !sqlWord.MatchString(to.MySQLCollation) {
				out.reason = "无法确认目标 MySQL 字符集或排序规则"
				return out
			}
			out.definition.Charset, out.definition.Collation = to.MySQLCharset, to.MySQLCollation
		}
	}

	defSQL := ""
	if d.Default != nil {
		var ok bool
		out.definition.Default, defSQL, ok = toMySQLDefault(from.Product, to.MySQLVersion, d, out.definition)
		if !ok {
			out.reason = "默认表达式或默认值的目标范围需要人工核查"
			return out
		}
	}
	body := quote("mysql", name) + " " + mapped
	if d.Nullable {
		body += " NULL"
	} else {
		body += " NOT NULL"
	}
	if defSQL != "" {
		body += " DEFAULT " + defSQL
	}
	if c.Comment != "" {
		body += " COMMENT " + sqlString(c.Comment)
	}
	out.body = body
	return out
}

func toMySQLType(c Column, raw, native string, from Catalog) (string, string) {
	dm := from.Product == "dameng"
	if strings.Contains(native, "with time zone") || strings.Contains(native, "with local time zone") {
		return "", "跨库转换可能丢失时区信息"
	}
	if !standardType(from.Product, native) {
		return "", "无法确认源列类型或长度"
	}
	base, _, _ := strings.Cut(strings.TrimSuffix(native, " without time zone"), "(")
	info := source.ColumnInfo{DataType: base}
	args := typeArgs.FindStringSubmatch(native)
	var size int64
	if args != nil {
		var err error
		size, err = strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return "", "无法确认源列长度或精度"
		}
	}
	switch base {
	case "integer", "smallint", "bigint", "tinyint", "text", "clob", "blob", "bytea", "date":
	case "number", "numeric":
		if args == nil || size < 1 {
			return "", "未限定精度的数值类型需要人工核查"
		}
		scale, err := strconv.ParseInt(args[3], 10, 64)
		if err != nil || size > 65 || scale < 0 || scale > size || scale > 30 || dm && size > 38 {
			return "", "数值精度或小数位超出可确认的跨库范围"
		}
		if !dm && scale == 0 && size > 18 {
			return "", "迁移映射为 BIGINT 后可能溢出，需先核查实际数值范围"
		}
		info.Precision, info.Scale = size, scale
	case "char", "varchar2", "character", "character varying":
		if dm && (c.CharUsed == "B" || strings.HasSuffix(raw, " byte)") ||
			c.CharUsed != "C" && !strings.HasSuffix(native, " char)") && !from.hasDamengSetting("LENGTH_IN_CHAR=1")) {
			return "", "达梦字符列按字节计长或长度单位不明，需先核查字符容量"
		}
		if size < 1 || size > 16383 || (base == "char" || base == "character") && size > 255 {
			return "", "字符长度未限定或超出可确认的 MySQL 字符容量"
		}
		info.Length = size
	case "time", "timestamp":
		if args == nil && (!dm || base == "timestamp") {
			size = 6
		}
		if size > 6 || dm && base == "time" && size != 0 {
			return "", "迁移映射无法保留源列的时间精度"
		}
		info.DateTimePrecision = size
	default:
		return "", "该列类型无法确认与 MySQL 类型等价，需要人工核查"
	}
	if dm {
		mapped := typemap.DaMengToMySQL(info, false, false)
		if mapped == "text" && base == "varchar2" {
			return "", "迁移映射为 TEXT 后无法保留原字符长度限制"
		}
		return mapped, ""
	}
	mapped, err := typemap.PGToMySQLChecked(info)
	if err != nil {
		return "", err.Error()
	}
	return strings.ToLower(mapped), ""
}

// Keep the target catalog value separate from its escaped SQL literal.
// information_schema stores the text without the surrounding SQL quotes.
func toMySQLDefault(product, version string, src, dst columnDefinition) (*string, string, bool) {
	value, ok := damengPGDefault(product, src)
	base, _, _ := strings.Cut(dst.Type, "(")
	if !ok {
		if base == "date" || base == "datetime" || base == "time" {
			return mySQLTemporalLiteral(product, src, dst.Type)
		}
		return nil, "", false
	}
	if value == "" {
		return nil, "", true
	}
	switch {
	case base == "date" && value == "CURRENT_DATE" && source.IsPGFamily(product):
		v, err := dialect.ParseMySQLVersion(version)
		if err != nil {
			return nil, "", false
		}
		clause, err := dialect.PGDefault(value, "DATE", dst.Nullable, v)
		return &value, strings.TrimPrefix(clause, " DEFAULT "), err == nil
	case regexpNumericType(base):
		n, ok := new(big.Rat).SetString(value)
		if !ok {
			return nil, "", false
		}
		if base == "decimal" {
			args := typeArgs.FindStringSubmatch(dst.Type)
			precision, _ := strconv.Atoi(args[2])
			scale, _ := strconv.Atoi(args[3])
			value = n.FloatString(scale)
			roundTrip, _ := new(big.Rat).SetString(value)
			whole, _, _ := strings.Cut(value, ".")
			if roundTrip.Cmp(n) != 0 || len(strings.TrimLeft(whole, "-0")) > precision-scale {
				return nil, "", false
			}
		} else {
			if !n.IsInt() || !n.Num().IsInt64() {
				return nil, "", false
			}
			i := n.Num().Int64()
			if base == "smallint" && int64(int16(i)) != i || base == "int" && int64(int32(i)) != i {
				return nil, "", false
			}
			value = n.Num().String()
		}
		return &value, value, true
	case base == "varchar" || base == "char":
		if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
			return nil, "", false
		}
		text := strings.ReplaceAll(value[1:len(value)-1], "''", "'")
		size, _ := strconv.Atoi(typeArgs.FindStringSubmatch(dst.Type)[2])
		if utf8.RuneCountInString(text) > size || base == "char" && strings.HasSuffix(text, " ") ||
			dst.Charset != "utf8mb4" && strings.ContainsFunc(text, func(r rune) bool { return r > 127 }) {
			return nil, "", false
		}
		return &text, sqlString(text), true
	case base == "datetime":
		precision := strings.TrimPrefix(dst.Type, base)
		if precision == "(0)" {
			precision = ""
		}
		if strings.HasPrefix(value, "CURRENT_TIMESTAMP(") && value != "CURRENT_TIMESTAMP"+precision && !(precision == "" && value == "CURRENT_TIMESTAMP(0)") {
			return nil, "", false
		}
		value = "CURRENT_TIMESTAMP" + precision
		return &value, value, true
	}
	return nil, "", false
}

func mySQLTemporalLiteral(product string, src columnDefinition, targetType string) (*string, string, bool) {
	m := stringDefault.FindStringSubmatch(strings.TrimSpace(*src.Default))
	if m == nil {
		return nil, "", false
	}
	if m[2] != "" {
		cast := canonicalType(product, m[2])
		base, _, _ := strings.Cut(src.Type, "(")
		if product == "dameng" || cast != src.Type && cast != canonicalType(product, base) {
			return nil, "", false
		}
	}
	value, ok := normalizeMySQLTemporalLiteral(m[1], targetType)
	if !ok {
		return nil, "", false
	}
	return &value, sqlString(value), true
}

// MySQL may omit trailing fractional zeros in the catalog. Use the target
// precision on both sides without rounding a non-representable default.
func normalizeMySQLTemporalLiteral(raw, targetType string) (string, bool) {
	base, _, _ := strings.Cut(targetType, "(")
	layout := time.DateOnly
	if base == "datetime" {
		layout = time.DateTime
	} else if base == "time" {
		layout = time.TimeOnly
	}
	v, err := time.Parse(layout, raw)
	if err != nil || base != "time" && v.Year() < 1000 {
		return "", false
	}
	precision := 0
	if args := typeArgs.FindStringSubmatch(targetType); args != nil {
		precision, _ = strconv.Atoi(args[2])
	}
	if _, fraction, _ := strings.Cut(raw, "."); precision > 6 || len(fraction) > precision || strings.ContainsRune(raw, ',') {
		return "", false
	}
	if precision != 0 {
		layout += "." + strings.Repeat("0", precision)
	}
	return v.Format(layout), true
}

// Only the comparison copy is normalized. Preserve the spelling and raw
// default from the MySQL catalog in the target column shown to the user.
func compareToMySQLColumn(expected projectedColumn, current Column) (projectedColumn, columnDefinition, string) {
	actual := displayColumn(current)
	if current.Unsupported != "" {
		return expected, actual, current.Unsupported
	}
	if actual.Identity != "" || actual.Generated != "" || columnExtra(actual.Extra) != "" {
		return expected, actual, "目标列的自增、生成或特殊属性需要人工核查"
	}
	actual.Type = canonicalType("mysql", source.FormatColumnType(current.ColumnInfo))
	if strings.HasPrefix(actual.Type, "numeric(") {
		actual.Type = "decimal" + strings.TrimPrefix(actual.Type, "numeric")
	}
	if !standardType("mysql", actual.Type) {
		return expected, actual, "目标 MySQL 列类型需要人工核查"
	}
	if actual.Type == "date" && actual.Default != nil && strings.EqualFold(actual.Extra, "DEFAULT_GENERATED") {
		switch strings.ToLower(*actual.Default) {
		case "curdate()", "current_date", "current_date()":
			value := "CURRENT_DATE"
			actual.Default, actual.Extra = &value, ""
			return expected, actual, ""
		}
	}
	if _, _, ok := defaultForm("mysql", actual); !ok || actual.Default == nil && actual.Extra != "" {
		return expected, actual, "目标 MySQL 列的默认表达式需要人工核查"
	}
	base, _, _ := strings.Cut(actual.Type, "(")
	if actual.Default != nil && (base == "time" || base == "datetime") && !currentTime.MatchString(*actual.Default) {
		value, ok := normalizeMySQLTemporalLiteral(*actual.Default, actual.Type)
		if !ok {
			return expected, actual, "目标 MySQL 列的时间默认值需要人工核查"
		}
		actual.Default = &value
	}
	return expected, actual, ""
}
