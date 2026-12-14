import type {
  CompatibilityIssue, DamengNativeObject, MigrationObjectRef, MigrationReport, PartitionPreflight, PGPreflight,
} from '@/api/migration'
import { formatDriverError } from './migrationDataIssues'
import {
  autoIncrementStatus, compatibilityReportGroups, describeFailure, migrationPGPreflight, preflightCanStart, preflightStatusLabel,
} from './migrationReport'

interface Item { name: string; status?: string; lines: string[] }
interface Section {
  id: string
  title: string
  summary: string
  tone?: 'green' | 'orange' | 'red'
  items: Item[]
}

function qualified(...parts: (string | undefined)[]) {
  return parts.filter(Boolean).join('.')
}

function objectKey(object?: MigrationObjectRef) {
  return JSON.stringify([object?.kind, object?.table, object?.name])
}

function issueDetail(issue: CompatibilityIssue): Item {
  const lines = [issue.reason]
  if ('column' in issue && issue.column) lines.push(`字段：${issue.column}`)
  if (issue.suggestion) lines.push(`建议：${issue.suggestion}`)
  if (issue.definition) lines.push('源端定义', issue.definition)
  const { table, name, kind } = issue.object ?? {}
  return { name: qualified(table, name) || kind || '任务', status: issue.severity === 'warning' ? '告警' : '阻止', lines }
}

function compatibilityPlan(plan: PGPreflight): Section {
  const issues = plan.issues ?? []
  const items = issues.map(issueDetail)
  const affected = new Map(issues.map((issue, i) => [objectKey(issue.object), items[i]]))
  const mappings: string[] = []
  for (const entry of plan.objects ?? []) {
    const { object, target } = entry
    const name = qualified(object?.table, object?.name)
    if (target && name && target !== object.name && target !== name) mappings.push(`${name} → ${target}`)
    const detail = affected.size ? affected.get(objectKey(object)) : undefined
    if (detail && entry.statements?.length) {
      detail.lines.push('目标 SQL')
      for (const statement of entry.statements) detail.lines.push(statement.SQL)
    }
  }
  const scope: string[] = []
  if (plan.check_scope) scope.push(plan.check_scope === 'structure' ? '仅检查结构' : '检查结构与数值')
  if ('scope_note' in plan && plan.scope_note) scope.push(plan.scope_note)
  if (plan.source) scope.push(`源端：${[plan.source.product, plan.source.version, plan.source.schema, plan.source.verification].filter(Boolean).join(' · ')}`)
  if (plan.target) {
    const target = plan.target
    scope.push(`目标端：${['product' in target ? target.product : 'MySQL', target.version, 'schema' in target ? target.schema : target.database, target.verification].filter(Boolean).join(' · ')}`)
  }
  if (plan.rows_checked != null && plan.check_scope !== 'structure') scope.push(`已检查 ${plan.rows_checked} 行`)
  if (plan.objects?.length) scope.push(`计划对象 ${plan.objects.length} 个`)
  for (const ref of plan.excluded ?? []) scope.push(`已排除 ${ref.kind} · ${qualified(ref.table, ref.name)}`)
  if (scope.length) items.push({ name: '检查范围', lines: scope })
  if (mappings.length) items.push({ name: '对象名称映射', status: `${mappings.length} 项`, lines: mappings })
  if (!items.length && (plan.ready === false || plan.can_start === false)) items.push({ name: '预检结果', lines: [preflightStatusLabel(plan)] })
  return {
    id: 'preflight', title: '兼容预检与计划', summary: `${preflightStatusLabel(plan)} · ${issues.length} 项问题`,
    tone: !preflightCanStart(plan) ? 'red' : !plan.ready || issues.length ? 'orange' : 'green', items,
  }
}

const partitionStatuses: Record<string, string> = {
  ordinary: '普通表', ready: '可迁移', succeeded: '核验通过', blocked: '已阻止', failed: '核验失败', incomplete: '未完成',
}

function partitionDetails(result: PartitionPreflight, title: string): Section {
  const items = (result.issues ?? []).map(issueDetail)
  if (result.fatal_error) items.unshift({ name: '任务', status: '预检失败', lines: [result.fatal_error] })
  const issues = items.length
  const ordinary: string[] = []
  let affected = 0
  for (const row of result.tables ?? []) {
    const { plan, source, status, error, source_table, target_table } = row
    const lines: string[] = []
    if (error) lines.push(error)
    if (source?.unsupported) lines.push(source.unsupported)
    if (row.read_strategy) lines.push(`读取方式：${row.read_strategy}`)
    if (row.append_baseline != null) lines.push(`追加前 ${row.append_baseline} 行`)
    if (row.committed_rows != null) lines.push(`已提交 ${row.committed_rows} 行`)
    if (row.trigger_definers?.length) lines.push(`触发器 DEFINER：${row.trigger_definers.join('、')}`)
    if (plan?.rule) lines.push(`分区规则：${plan.rule}`)
    for (const m of plan?.mapping ?? []) {
      const ordinal = m.target_ordinal ? `原生序号 ${m.target_ordinal}` : ''
      const target = [qualified(m.target_schema, m.target_name), ordinal].filter(Boolean).join(' · ')
      lines.push(`${qualified(m.source_schema, m.source_name)} → ${target}`)
    }
    // Keep the original keys, including ordinal and unmapped leaves in incomplete checks.
    for (const [label, counts] of [['源分区', row.source_rows], ['目标原有', row.baseline], ['目标分区', row.target_rows]] as const) {
      for (const [key, count] of Object.entries(counts ?? {})) lines.push(`${label} ${key}：${count} 行`)
    }
    const name = target_table && source_table !== target_table ? `${source_table} → ${target_table}` : source_table
    if (error || source?.unsupported || !['succeeded', 'ordinary', 'ready'].includes(status)) {
      affected++
      const sourceDDL = source?.source_ddl || plan?.source?.source_ddl
      if (sourceDDL) lines.push('源端定义', sourceDDL)
      for (const statement of plan?.statements ?? []) lines.push('目标 SQL', statement.SQL)
    } else if (!source && !plan && !row.source_rows && !row.target_rows && !row.baseline) {
      // Some engines include every ordinary table in the partition preflight.
      if (lines.length || source_table !== target_table) ordinary.push([name, ...lines].join(' · '))
      continue
    }
    items.push({ name, status: partitionStatuses[status] || status || '状态未记录', lines: lines.length ? lines : [`目标表：${target_table || '未记录'}`] })
  }
  if (ordinary.length) items.push({ name: '普通表映射与核验记录', status: `${ordinary.length} 张表`, lines: ordinary })
  const blocked = (result.can_start ?? result.ready) === false
  const note = affected ? `${affected} 张需核对` : issues ? `${issues} 项提示` : blocked ? '预检未通过' : '无异常'
  if (!items.length && blocked) items.push({ name: '预检结果', lines: [note] })
  return {
    id: 'partitions', title, summary: `${result.tables?.length ?? 0} 张表 · ${note}`,
    tone: result.fatal_error || blocked ? 'red' : issues || affected ? 'orange' : 'green', items,
  }
}

const nativeStatuses: Record<string, string> = {
  succeeded: '已完成', failed: '失败', pending: '待执行', blocked: '依赖阻塞', skipped: '已跳过', unknown: '结果未知',
  cancelled: '已取消', VALID: '源端有效', INVALID: '源端无效', Y: '源端有效', N: '源端无效',
  ENABLED: '源端已启用', DISABLED: '源端已禁用',
}

function nativeDetails(native: NonNullable<MigrationReport['native_schema']>): Section {
  const plan = native.preflight
  const objects = native.inventory?.length ? native.inventory : plan?.objects ?? []
  const issues = [...(plan?.issues ?? []), ...(native.verification ?? [])]
  const ids = new Set(issues.map(issue => issue.object_id).filter(Boolean))
  const names = new Set(issues.filter(issue => !issue.object_id && issue.name).map(issue => issue.name))
  const items: Item[] = issues.map(issue => ({
    name: issue.name || issue.object_id || issue.kind || '任务', status: issue.severity === 'warning' ? '告警' : '核对异常', lines: [issue.reason],
  }))
  const name = (object: DamengNativeObject) => qualified(object.schema, object.name)
  let affected = 0
  for (const object of objects) {
    const status = object.status ?? ''
    const healthy = ['succeeded', 'VALID', 'Y', 'ENABLED'].includes(status) || !status && object.managed
    if (healthy && !ids.has(object.id) && !names.has(object.name) && !names.has(name(object))) continue
    affected++
    const lines = [`类型：${object.kind || '未记录'}`]
    if (object.table) lines.push(`所属表：${object.table}`)
    if (object.dependencies?.length) lines.push(`依赖对象：${object.dependencies.join('、')}`)
    for (const unit of object.units ?? []) lines.push(unit.sql)
    if (object.drop_sql) lines.push('删除语句', object.drop_sql)
    items.push({ name: name(object) || object.id || '对象名未记录', status: nativeStatuses[status] || status || '状态未记录', lines })
  }
  if (plan?.conflicts?.length) items.push({ name: '同名冲突', lines: plan.conflicts.map(name) })
  if (plan?.drops?.length) items.push({ name: '计划删除重建', lines: plan.drops.map(name) })
  if (!items.length && plan && !preflightCanStart(plan)) items.push({ name: '预检结果', lines: [preflightStatusLabel(plan)] })
  const status = plan ? preflightStatusLabel(plan) + ' · ' : ''
  const note = affected ? `${affected} 个需核对` : issues.length ? `${issues.length} 项问题` : `${objects.length} 个对象`
  return {
    id: 'native', title: '达梦对象预检与核对', summary: status + note,
    tone: (plan && !preflightCanStart(plan)) || issues.some(issue => issue.severity !== 'warning') ? 'red' : items.length ? 'orange' : 'green', items,
  }
}

function specialObjects(report: MigrationReport, sections: Section[]) {
  const adaptation = report.trigger_adaptation
  if (adaptation?.mode === 'mysql_auto_increment') {
    const items: Item[] = []
    for (const row of adaptation.items ?? []) {
      if (!row.error && !row.shared_sequence && ['converted', 'reused'].includes(row.conversion_status) && row.calibration_status === 'succeeded') continue
      const lines = [
        `${qualified(row.sequence_owner, row.sequence)} → ${qualified(row.target_table, row.target_column)} AUTO_INCREMENT`,
        `源列：${qualified(row.table, row.column)}，起点：${row.start ?? '未记录'}`,
        `转换：${autoIncrementStatus(row.conversion_status)}，校准：${autoIncrementStatus(row.calibration_status)}`,
      ]
      if (row.shared_sequence) lines.push('共享序列：转换后各表独立自增，新 ID 不再保证跨表唯一')
      if (row.error) lines.push(row.error)
      const failed = row.error || row.conversion_status === 'failed' || row.calibration_status === 'failed'
      const status = failed ? '失败' : row.shared_sequence ? '共享序列' : autoIncrementStatus(row.calibration_status)
      items.push({ name: row.trigger, status, lines })
    }
    if (items.length) sections.push({ id: 'auto-increment', title: '自增列形式的触发器明细', summary: `${items.length} 项需关注`, tone: adaptation.failed ? 'red' : 'orange', items })
  }
  for (const { key, label, report: group } of compatibilityReportGroups(report.compatibility_functions)) {
    const items: Item[] = []
    for (const [index, row] of [...group.items, ...(group.extensions ?? [])].entries()) {
      const driver = formatDriverError(row.driver_error)
      const warning = 'definition_warning' in row && row.definition_warning
      if (!warning && !driver && !row.error && ['created', 'installed', 'reused'].includes(row.status)) continue
      const lines: string[] = []
      if ('generator' in row && row.generator) lines.push(`底层函数：${row.generator}`)
      if (warning) lines.push(warning)
      if ('stage' in row && row.stage) lines.push(`阶段：${describeFailure(row).stageLabel}`)
      if (row.error && row.error !== row.driver_error?.message) lines.push(row.error)
      if (driver) lines.push(driver)
      if ('source_ddl' in row && row.source_ddl) lines.push('源端定义', row.source_ddl)
      const sql = 'ddl' in row ? row.ddl : row.sql
      if (sql) lines.push('目标 SQL', sql)
      if ('suggestion' in row && row.suggestion) lines.push(`建议：${row.suggestion}`)
      if ('suggested_ddl' in row && row.suggested_ddl) lines.push('建议 SQL', row.suggested_ddl)
      const routine = 'signature' in row && row.signature || row.name
      const name = index < group.items.length ? qualified(row.schema, routine) : `扩展 ${qualified(row.schema, row.name)}`
      const status = ({ failed: '失败', rolled_back: '已回滚', unknown: '结果待核验' } as Record<string, string>)[row.status] || '告警'
      items.push({ name, status, lines: lines.length ? lines : ['未记录详细原因'] })
    }
    if (items.length) sections.push({ id: key, title: `${label}明细`, summary: `${items.length} 项需关注`, tone: group.failed ? 'red' : 'orange', items })
  }
}

export function reportPlanDetails(report: MigrationReport, partitionTitle: string): Section[] {
  const sections: Section[] = []
  specialObjects(report, sections)
  const preflight = migrationPGPreflight(report)
  if (preflight) sections.push(compatibilityPlan(preflight))
  const partitions = report.partition_migration ?? preflight?.partition_preflight
  if (partitions) sections.push(partitionDetails(partitions, partitionTitle))
  if (report.native_schema) sections.push(nativeDetails(report.native_schema))
  return sections.filter(section => section.items.length)
}
