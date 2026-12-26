package datamigrate

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

// Use only catalog properties. In particular, FormattedType can contain enum
// literals or an arbitrary expression and must not be copied to the report.
func assessmentColumnType(c source.ColumnInfo) string {
	name, _, _ := strings.Cut(c.DataType, "(")
	return strings.ToUpper(strings.TrimSpace(name))
}

func assessmentCapacityRule(c source.ColumnInfo) string {
	if c.TypeKind == "user_defined" || c.TypeSchema != "" && c.TypeSchema != "pg_catalog" {
		return ""
	}
	switch assessmentColumnType(c) {
	case "VARCHAR", "VARCHAR2", "NVARCHAR", "NVARCHAR2", "CHAR", "NCHAR", "BPCHAR", "CHARACTER", "CHARACTER VARYING":
		return "column.text_capacity"
	case "NUMERIC", "DECIMAL", "DEC", "NUMBER":
		return "column.numeric_capacity"
	}
	return ""
}

// The unit does not follow from the type name alone. In particular a byte
// limit cannot prove that the same number of characters will fit.
func assessmentLength(product string, c source.ColumnInfo) (int64, string) {
	switch c.CharUsed {
	case "C":
		return c.Length, "字符"
	case "B":
		if c.DataLength > 0 {
			return c.DataLength, "字节"
		}
		return c.Length, "字节"
	case "":
		switch {
		case product == "mysql", source.IsPGFamily(product):
			return c.Length, "字符"
		case product == "sqlserver":
			if strings.HasPrefix(assessmentColumnType(c), "N") {
				return c.Length, "UTF-16 代码单元"
			}
			return c.Length, "字节"
		}
	}
	return c.Length, ""
}

func assessmentTextLabel(c source.ColumnInfo, unit string) string {
	name := assessmentColumnType(c)
	if c.Length <= 0 {
		return name + "（无界或长度未知）"
	}
	if unit == "" {
		unit = "单位未知"
	}
	return fmt.Sprintf("%s(%d)（%s）", name, c.Length, unit)
}

func assessmentNumberLabel(c source.ColumnInfo) string {
	name := assessmentColumnType(c)
	if c.Precision <= 0 {
		return name + "（精度未知）"
	}
	return fmt.Sprintf("%s(%d,%d)", name, c.Precision, c.Scale)
}

func narrowerAssessmentType(src, dst source.ColumnInfo) bool {
	rule := assessmentCapacityRule(src)
	if rule != assessmentCapacityRule(dst) {
		return false
	}
	switch rule {
	case "column.text_capacity":
		return dst.Length > 0 && src.Length > dst.Length
	case "column.numeric_capacity":
		return src.Precision > 0 && dst.Precision > 0 &&
			(dst.Scale < src.Scale || dst.Precision-dst.Scale < src.Precision-src.Scale)
	}
	return false
}

func assessmentCapacity(srcDB, dstDB string, src, dst source.ColumnInfo) AssessmentDetail {
	d := AssessmentDetail{RuleID: assessmentCapacityRule(src), Status: "passed"}
	if d.RuleID == "" || d.RuleID != assessmentCapacityRule(dst) {
		return AssessmentDetail{}
	}
	switch d.RuleID {
	case "column.text_capacity":
		var su, du string
		src.Length, su = assessmentLength(srcDB, src)
		dst.Length, du = assessmentLength(dstDB, dst)
		if su == "" || su != du || src.Length <= 0 || dst.Length <= 0 {
			d.Status = "unchecked"
			d.Reason = "长度单位不同、未确认或缺少有限长度，无法核实容量。"
			d.Suggestion = "核对两端字符集、长度单位及实际声明上限。按相同单位确认目标可容纳源列后再复评。"
		} else if narrowerAssessmentType(src, dst) {
			d.Status, d.TemplateID = "warning", "widen_text_v1"
			d.Reason = fmt.Sprintf("目标容量由源列的 %d %s降至 %d %s，较长内容可能无法完整写入。", src.Length, su, dst.Length, du)
			d.Suggestion = fmt.Sprintf("核对字符集、行宽和索引限制，保留原列属性并评审扩容方案。调整后复评，目标长度应至少为 %d %s。", src.Length, su)
		}
		if d.Status != "passed" {
			d.SourceType, d.TargetType = assessmentTextLabel(src, su), assessmentTextLabel(dst, du)
		}
	case "column.numeric_capacity":
		if src.Precision <= 0 || dst.Precision <= 0 || src.Scale < 0 || dst.Scale < 0 || src.Scale > src.Precision || dst.Scale > dst.Precision {
			d.Status = "unchecked"
			d.Reason = "精度未知或标度不在常规范围内，无法直接比较数值容量。"
			d.Suggestion = "核对精度、标度及舍入规则，人工确认两端可表示的范围。明确声明精度后再复评。"
		} else if narrowerAssessmentType(src, dst) {
			d.Status, d.TemplateID = "warning", "widen_numeric_v1"
			d.Reason = fmt.Sprintf("整数位从 %d 变为 %d，小数位从 %d 变为 %d，写入时可能溢出或舍入。", src.Precision-src.Scale, dst.Precision-dst.Scale, src.Scale, dst.Scale)
			d.Suggestion = fmt.Sprintf("核对类型精度上限和已有数据，分别保留两端所需的整数位及小数位。调整后复评，目标至少应容纳 %d 位整数和 %d 位小数。", src.Precision-src.Scale, src.Scale)
		}
		if d.Status != "passed" {
			d.SourceType, d.TargetType = assessmentNumberLabel(src), assessmentNumberLabel(dst)
		}
	}
	// Templates are limited to straightforward, writable columns.
	if dst.Generated != "" || dst.Identity != "" || dst.Extra != "" || strings.Contains(strings.ToUpper(dst.DataType), "UNSIGNED") {
		d.TemplateID = ""
	}
	return d
}

func (m *Migrator) compareAssessmentColumns(b *assessmentBuilder, name string, sourceColumns, targetColumns []source.ColumnInfo) {
	dest := make(map[string]source.ColumnInfo, len(targetColumns))
	for _, c := range targetColumns {
		dest[m.migrationTargetNameKey(c.Name)] = c
	}
	for _, c := range sourceColumns {
		column := m.targetColumn(name, c.Name)
		t, ok := dest[m.migrationTargetNameKey(column)]
		f := AssessmentFinding{RuleID: "column.exists", Kind: "column", Table: name, Name: c.Name, Column: c.Name, Target: column}
		if !ok {
			f.Kind, f.Name, f.Status = "table", name, "blocked"
			f.Reason = "找不到目标列 " + column
			f.Suggestion = fmt.Sprintf("该表无法按现有映射追加。核对大小写及名称转换，确认目标表 %s 中存在与源列 %s 对应的可写列 %s，补齐结构或修正映射后复评。", m.assessmentTableName(name), c.Name, column)
			b.put(f)
			return
		}
		b.pass(f)
		f.Target = t.Name
		if d := assessmentCapacity(m.reader.DBType(), m.writer.DBType(), c, t); d.RuleID != "" {
			check := f
			check.RuleID = d.RuleID
			if d.Status == "passed" {
				b.pass(check)
			} else {
				check.Status, check.Reason, check.Suggestion = d.Status, d.Reason, d.Suggestion
				check.Details = []AssessmentDetail{d}
				b.put(check)
			}
		}
		if m.cfg.skipTargetConstraintChecks() {
			continue
		}
		f.Kind, f.RuleID = "constraint", "column.nullability"
		if c.IsNullable && !t.IsNullable {
			f.Status, f.Reason = "warning", "源列允许空值，目标列要求非空"
			f.Suggestion = "请确认空值处理策略。复评时应确认源列已限制空值或目标列允许空值。"
			b.put(f)
		} else {
			b.pass(f)
		}
	}
}
