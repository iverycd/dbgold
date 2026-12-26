package diff

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

// The extra declaration is significant only for native comparisons. The
// MySQL -> Dameng path still compares its mapped AUTO_INCREMENT marker.
func displayDamengNativeColumn(c Column) columnDefinition {
	d := displayColumn(c)
	if id := c.IdentityInfo; id != nil && id.Increment != 0 {
		d.Identity = fmt.Sprintf("IDENTITY(%d,%d)", id.Seed, id.Increment)
	} else if id != nil || d.Identity == "auto_increment" {
		d.Identity = "IDENTITY"
	}
	if d.Extra == "auto_increment" {
		d.Extra = ""
	}
	return d
}

const (
	unverifiedDamengByteLength     = "达梦目标库默认长度单位未确认为字节，无法保留源列的字节长度"
	unverifiedDamengNationalLength = "无法确认达梦目标国家字符列的长度单位"
)

func projectDamengNativeColumn(c Column, name string, from, to Catalog) projectedColumn {
	d, reason := damengNativeDefinition(c, from)
	d.Name = name
	out := projectedColumn{definition: d, reason: reason}
	if reason != "" {
		return out
	}
	switch {
	case !validIdentifier(to, name):
		out.reason = "目标列名不符合数据库限制"
	case damengByteColumn(d.Type) && !to.hasDamengSetting("LENGTH_IN_CHAR=0"):
		out.reason = unverifiedDamengByteLength
	case d.Type == "real" && !to.hasDamengSetting("NUMBER_MODE=0"):
		out.reason = "达梦目标 REAL 存储模式未确认为二进制浮点，需要人工核查"
	case strings.HasPrefix(d.Type, "nvarchar2(") && !to.hasDamengSetting("NVARCHAR_LENGTH_IN_CHAR=1"):
		out.reason = unverifiedDamengNationalLength
	default:
		out.body = quote(to.Product, name) + " " + d.Type
		if d.Identity != "" {
			out.body += " " + d.Identity
		}
		if d.Default != nil {
			out.body += " DEFAULT " + *d.Default
		}
		if !d.Nullable {
			out.body += " NOT NULL"
		}
	}
	return out
}

func compareDamengNativeColumn(expected projectedColumn, current Column, dst Catalog) (projectedColumn, columnDefinition, string) {
	actual, reason := damengNativeDefinition(current, dst)
	// Existing columns have their own length unit. A subsequent change to
	// the database default does not change a stored byte declaration.
	if expected.reason == unverifiedDamengByteLength && reason == "" && damengByteColumn(actual.Type) {
		expected.reason = ""
	}
	if expected.reason == unverifiedDamengNationalLength && reason == "" && strings.HasPrefix(actual.Type, "nvarchar2(") {
		expected.reason = ""
	}
	// A hidden definition requires review, but it is not proof that two
	// identity declarations differ. Only suppress the highlight in that case.
	if expected.definition.Identity != "" && actual.Identity != "" &&
		(expected.definition.Identity == "IDENTITY" || actual.Identity == "IDENTITY") {
		actual.Identity = expected.definition.Identity
	}
	if reason == "" && (damengByteColumn(expected.definition.Type) && strings.HasSuffix(actual.Type, " char)") ||
		damengByteColumn(actual.Type) && strings.HasSuffix(expected.definition.Type, " char)")) {
		reason = "达梦两端分别按字节和字符计长，无法确认等价"
	}
	return expected, actual, reason
}

func damengByteColumn(typ string) bool {
	return (strings.HasPrefix(typ, "varchar2(") || strings.HasPrefix(typ, "char(")) && !strings.HasSuffix(typ, " char)")
}

func damengNativeDefinition(c Column, db Catalog) (columnDefinition, string) {
	d := displayDamengNativeColumn(c)
	raw := strings.ToLower(strings.TrimSpace(source.FormatColumnType(c.ColumnInfo)))
	d.Type = canonicalType("dameng", raw)
	if strings.HasPrefix(d.Type, "nvarchar(") {
		d.Type = strings.Replace(d.Type, "nvarchar(", "nvarchar2(", 1)
	}
	switch {
	case c.Unsupported != "":
		return d, c.Unsupported
	case d.Generated != "" || d.Extra != "" || c.DefaultOnNull:
		return d, "生成列或特殊列属性需要人工核查"
	case d.Collation != "" || d.Charset != "":
		return d, "列字符集或排序规则需要人工核查"
	case !standardType("dameng", d.Type) || d.Type == "char":
		return d, "达梦列类型或长度不可确认，需要人工核查"
	case d.Identity != "":
		if c.IdentityInfo == nil || c.IdentityInfo.Increment == 0 {
			return d, "无法确认达梦自增列的起点和步长，需要人工核查"
		}
		if d.Default != nil || (d.Type != "integer" && d.Type != "bigint" && d.Type != "smallint" && d.Type != "tinyint") {
			return d, "达梦自增列类型或默认值需要人工核查"
		}
	case d.Type == "real" && (!db.hasDamengSetting("NUMBER_MODE=0") || c.DataLength != 0 && c.DataLength != 4):
		return d, "达梦 REAL 存储模式未确认为二进制浮点，需要人工核查"
	case d.Type == "double" && c.DataLength != 0 && c.DataLength != 8:
		return d, "达梦浮点列的存储精度需要人工核查"
	case strings.HasPrefix(d.Type, "nvarchar2("):
		if c.CharUsed == "B" || c.CharUsed != "C" && !db.hasDamengSetting("NVARCHAR_LENGTH_IN_CHAR=1") {
			return d, "无法确认达梦国家字符列的长度单位"
		}
	case c.CharUsed == "B" && strings.HasSuffix(raw, " char)") || c.CharUsed == "C" && strings.HasSuffix(raw, " byte)"):
		return d, "达梦列的字节与字符长度标记不一致，需要人工核查"
	case damengByteColumn(d.Type):
		switch {
		case c.CharUsed == "B" || strings.HasSuffix(raw, " byte)"):
		case c.CharUsed == "C" || db.hasDamengSetting("LENGTH_IN_CHAR=1"):
			d.Type = strings.TrimSuffix(d.Type, ")") + " char)"
		case !db.hasDamengSetting("LENGTH_IN_CHAR=0"):
			return d, "达梦列的长度单位不明，无法确认字符容量"
		}
	}
	if d.Default != nil {
		def, ok := damengPGDefault("dameng", d)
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
