import type { AssessmentDetail } from '@/api/assessment'
import { isPostgresDatabase } from './connectionDatabase'

// These are examples for manual review. Only an explicit template reference
// confirms comparable units or known precision. Never interpolate report text.
const templates = {
  widen_text_v1: {
    rule: 'column.text_capacity',
    declaration: '{{扩容后的字符类型及长度}}',
    guidance: '仅适用于长度单位一致的字符列。保留原类型和长度单位，核对字符集、行宽与索引长度限制。',
  },
  widen_numeric_v1: {
    rule: 'column.numeric_capacity',
    declaration: '{{调整后的定点类型及精度和小数位数}}',
    guidance: '仅适用于精度和小数位数明确的定点列。分别核对整数位和小数位，兼顾已有数据及目标库的精度上限。',
  },
}

export function assessmentTemplate(version: number | undefined, target: string, detail: AssessmentDetail) {
  if (version !== 2 || !detail.template_id || !detail.rule_id || !detail.source_type || !detail.target_type || detail.status !== 'warning') return
  const spec = templates[detail.template_id]
  if (!spec || spec.rule !== detail.rule_id) return
  const isText = detail.template_id === 'widen_text_v1'
  const type = spec.declaration
  const table = '"{{目标Schema}}"."{{目标表名}}"'
  const column = '"{{目标列名}}"'
  let sql: string
  let note: string
  switch (target) {
    case 'mysql':
      sql = 'ALTER TABLE `{{目标Schema}}`.`{{目标表名}}`\n  MODIFY COLUMN `{{目标列名}}` ' + type + ' {{原有列属性}};'
      note = '按 SHOW CREATE TABLE 核对完整列定义，保留字符集、排序规则、可空性、默认值、注释及其他原有属性。'
      break
    case 'xugu':
      sql = `ALTER TABLE ${table}\n  ALTER COLUMN ${column} ${type} {{原有非空及默认值属性}};`
      note = '核对原有非空、默认值、索引和约束，并评估重整表对业务的影响。'
      break
    case 'sqlserver':
      sql = `ALTER TABLE [{{目标Schema}}].[{{目标表名}}]\n  ALTER COLUMN [{{目标列名}}] ${type}${isText ? ' {{原有排序规则}}' : ''} {{原有可空性}};`
      note = '保留原列可空性和适用的排序规则，核对依赖的索引与约束。'
      break
    case 'oracle':
      sql = `ALTER TABLE ${table}\n  MODIFY (${column} ${type});`
      note = '核对原列长度语义、默认值、可空性及相关约束。'
      break
    case 'dameng':
    case 'oscar':
      sql = `ALTER TABLE ${table}\n  MODIFY ${column} ${type};`
      note = '核对原列长度语义、默认值、可空性及相关约束。'
      break
    default:
      if (!isPostgresDatabase(target)) return
      sql = `ALTER TABLE ${table}\n  ALTER COLUMN ${column} TYPE ${type}${isText ? ' {{原有排序规则}}' : ''};`
      note = '仅用于可隐式转换的同类扩容。核对原有排序规则、默认值和依赖对象。'
  }
  return { sql, guidance: spec.guidance, note }
}
