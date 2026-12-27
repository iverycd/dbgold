package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
)

func (m *Migrator) preflightSQLServerMySQLViews(ctx context.Context, p *PartitionPreflight) {
	views, err := m.readViews(ctx)
	if err != nil {
		p.Ready, p.FatalError = false, err.Error()
		return
	}
	for _, name := range m.cfg.ViewNames {
		i := slices.IndexFunc(views, func(v source.ViewInfo) bool { return v.ViewName == name })
		var view source.ViewInfo
		if i < 0 {
			err = fmt.Errorf("所选视图不存在或不可见")
		} else {
			view = views[i]
			_, err = m.preparedMigrationView(ctx, view)
		}
		if err == nil {
			p.CanStart = true
			continue
		}
		p.Ready = false
		p.Issues = append(p.Issues, CompatibilityIssue{Object: ObjectRef{Kind: "view", Name: name}, Severity: "error", Reason: err.Error(), Definition: view.Definition})
	}
}

// Only translate a single SELECT. T-SQL module text and literal values must
// never go through the legacy whole-definition LOWER/REPLACE path.
func (m *Migrator) prepareSQLServerMySQLView(view source.ViewInfo) (source.ViewInfo, error) {
	out := view
	out.ViewName, out.Definition = m.objName(view.ViewName), ""
	fail := func(reason string) (source.ViewInfo, error) {
		return out, fmt.Errorf("SQL Server 视图 %s 需要人工适配: %s", view.ViewName, reason)
	}
	tokens, err := lexOscarView(view.Definition)
	if err != nil {
		return fail("无法解析引用或字符串")
	}
	ts := slices.DeleteFunc(tokens, func(t viewToken) bool { return t.kind == 'w' })
	if len(ts) > 0 && ts[len(ts)-1].text == ";" {
		ts = ts[:len(ts)-1]
	}
	at := func(i int) viewToken {
		if i < 0 || i >= len(ts) {
			return viewToken{}
		}
		return ts[i]
	}
	word := func(i int) string {
		if at(i).kind != 'i' {
			return ""
		}
		return strings.ToUpper(at(i).name)
	}
	id := func(i int) bool { return at(i).kind == 'i' || at(i).kind == 'q' }
	start := 0
	if word(0) == "CREATE" || word(0) == "ALTER" {
		start++
		if word(start) == "OR" && word(start+1) == "ALTER" {
			start += 2
		}
		if word(start) != "VIEW" || !id(start+1) {
			return fail("视图头部无法识别")
		}
		start++
		if at(start+1).text == "." && id(start+2) {
			start += 2
		}
		if !strings.EqualFold(at(start).name, view.ViewName) || word(start+1) != "AS" {
			return fail("视图名称不符，或含显式列清单及其他属性")
		}
		start += 2
	}
	if word(start) != "SELECT" {
		return fail("仅支持单个 SELECT")
	}
	parts := []string{"SELECT"}
	start++
	if word(start) == "DISTINCT" || word(start) == "ALL" {
		parts = append(parts, word(start))
		start++
	}
	limit := ""
	if word(start) == "TOP" {
		start++
		paren := at(start).text == "("
		if paren {
			start++
		}
		n, err := strconv.ParseUint(at(start).text, 10, 63)
		if err != nil {
			return fail("TOP 需要固定行数")
		}
		limit = strconv.FormatUint(n, 10)
		start++
		if paren {
			if at(start).text != ")" {
				return fail("TOP 表达式不受支持")
			}
			start++
		}
		if word(start) == "PERCENT" || word(start) == "WITH" {
			return fail("无法等价转换 TOP PERCENT 或 WITH TIES")
		}
	}
	quote := m.writer.Dialect().QuoteIdent
	stripSchema := func(name string) bool {
		if m.dmSourceSchema != "" {
			return name == m.dmSourceSchema
		}
		return strings.EqualFold(name, "dbo") || slices.ContainsFunc(m.cfg.StripViewSchemas, func(s string) bool { return strings.EqualFold(s, name) })
	}
	depth, ordered := 0, false
	for i := start; i < len(ts); i++ {
		t := ts[i]
		w := word(i)
		switch t.kind {
		case 's':
			lit := t.text
			if strings.HasPrefix(lit, "N'") || strings.HasPrefix(lit, "n'") {
				lit = lit[1:]
			}
			if !strings.HasPrefix(lit, "'") || strings.ContainsAny(lit, "\x00\\") {
				return fail("字符串的转义规则不等价")
			}
			parts = append(parts, lit)
		case 'p':
			switch t.text {
			case "(":
				depth++
			case ")":
				depth--
				if depth < 0 {
					return fail("括号不匹配")
				}
			case ">", "<", "!":
				next := at(i + 1).text
				if next == "=" || (t.text == "<" && next == ">") {
					t.text += next
					i++
				} else if t.text == "!" {
					return fail("不支持的比较运算")
				}
			case "=", ".", ",", "*":
			default:
				if _, err := strconv.ParseFloat(t.text, 64); err != nil {
					return fail("无法证明运算符 " + t.text + " 的语义等价")
				}
			}
			parts = append(parts, t.text)
		default:
			switch w {
			case "FROM", "JOIN":
				i++
				if !id(i) {
					return fail("不支持派生表或表值函数")
				}
				if at(i+1).text == "." {
					if !stripSchema(at(i).name) || !id(i+2) || at(i+3).text == "." {
						return fail("源关系含未指定移除的 schema 或跨库引用")
					}
					i += 2
				}
				if at(i+1).text == "(" {
					return fail("不支持表值函数")
				}
				parts = append(parts, w, m.writer.Dialect().QualifyTable(m.cfg.TargetSchema, m.objName(at(i).name)))
			case "ORDER":
				if depth != 0 || word(i+1) != "BY" {
					return fail("不支持该排序表达式")
				}
				ordered = true
				parts = append(parts, w)
			case "WHERE", "AS", "INNER", "LEFT", "RIGHT", "OUTER", "CROSS", "ON", "AND", "OR", "NOT", "IS", "NULL", "IN", "BETWEEN", "BY", "ASC", "DESC", "GROUP", "HAVING", "DISTINCT", "CASE", "WHEN", "THEN", "ELSE", "END":
				parts = append(parts, w)
			case "COUNT", "MIN", "MAX", "SUM", "COALESCE", "NULLIF":
				if at(i+1).text != "(" {
					return fail("函数调用格式无法识别")
				}
				parts = append(parts, w+"(")
				i++
				depth++
			case "UNION", "SELECT", "EXCEPT", "INTERSECT", "WITH", "TOP", "OFFSET", "FETCH", "LIMIT", "INTO", "COLLATE", "APPLY", "FULL", "PIVOT", "UNPIVOT", "OVER", "FOR", "OPTION", "CURRENT_TIMESTAMP", "CURRENT_USER":
				return fail("暂不支持 " + w)
			default:
				if at(i+1).text == "(" {
					return fail("暂不支持函数 " + t.name)
				}
				if at(i+1).text == "." && at(i+3).text == "." {
					if !stripSchema(t.name) {
						return fail("跨 schema 列引用")
					}
					i++
					continue
				}
				parts = append(parts, quote(m.objName(t.name)))
			}
		}
	}
	if depth != 0 || start >= len(ts) {
		return fail("SELECT 列清单或括号不完整")
	}
	if limit != "" {
		if !ordered {
			return fail("TOP 没有明确的 ORDER BY，无法确定结果集")
		}
		parts = append(parts, "LIMIT", limit)
	}
	out.Definition = strings.Join(parts, " ")
	return out, nil
}
