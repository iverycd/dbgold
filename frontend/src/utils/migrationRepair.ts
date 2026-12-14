import type { RecoveryPreview, RepairAttempt, RepairObject, RepairRecord, RepairUnit } from '@/api/migrationRepair'
import { formatDriverError, indexMigrationDataIssues, issuesForRepairRow, formatRowCountDetail, issueLabels, sameMigrationError, type MigrationTableEvidence } from './migrationDataIssues'
import type { MigrationDriverError, MigrationReport, ObjectResult } from '@/api/migration'

export interface RepairSummary {
  jobID: string
  state: 'loading' | 'ready' | 'unknown'
  repaired: number
  attention: number
  review?: number
}
export type RepairFocusTarget = Pick<ObjectResult, 'name' | 'source_name' | 'target_name' | 'table' | 'target_table' | 'target_schema'> & { kind: string }

export function repairStructureReady(object: RepairObject): boolean {
  return unitCommitted(object.status) || !!object.native_mysql && object.kind === 'table' &&
    object.status === 'reused' && !object.units?.length && !object.error
}

export function needsRepairAttention(object: RepairObject): boolean {
  return !repairStructureReady(object) || !!(object.data_status && object.data_status !== 'not_required' && !unitCommitted(object.data_status)) ||
    !!(object.table_alter_plan && !unitCommitted(object.table_alter_plan.status))
}

export const repairCategories = [
  { key: 'repaired', label: '修复执行成功', empty: '当前无修复执行成功的对象' },
  { key: 'pending', label: '待修复', empty: '当前无待修复对象' },
  { key: 'blocked', label: '依赖阻塞', empty: '当前无依赖阻塞对象' },
  { key: 'data', label: '待补数据', empty: '当前无待补数据对象' },
  { key: 'review', label: '待核对', empty: '当前无待核对对象' },
] as const
export type RepairCategory = typeof repairCategories[number]['key']
export type RepairFilter = 'attention' | 'all' | RepairCategory

// The primary record stays untouched so commands retain its ID and draft version.
export interface RepairDisplayRow extends RepairRecord {
  members: RepairRecord[]
  evidence?: MigrationTableEvidence
  recovery?: RepairAttempt
  historyUnavailable?: boolean
}

export function matchesRepairFilter(object: RepairObject, filter: RepairFilter, attempts: RepairAttempt[] = []): boolean {
  switch (filter) {
    case 'all': return true
    case 'attention': return needsRepairAttention(object)
    case 'repaired':
      if (object.table_alter_plan?.status === 'succeeded') return true
      return unitCommitted(object.status) && object.original_status !== 'succeeded' && !!(
        object.original_status || object.original_error || object.error ||
        object.units?.some(unit => unitCommitted(unit.status)) ||
        attempts.some(attempt => attempt.object_id === object.id && ['ddl', 'recovery'].includes(attempt.kind) && unitCommitted(attempt.status))
      )
    case 'pending': return !repairStructureReady(object) && object.status !== 'blocked' ||
      !!(object.table_alter_plan && !unitCommitted(object.table_alter_plan.status))
    case 'blocked': return object.status === 'blocked'
    case 'review': return false // Review depends on the complete table, including grouped data records.
    case 'data': {
      const status = object.data_status || (object.kind === 'data' ? object.status : '')
      return !object.diagnostic_only && isTableRepair(object) && !!status && status !== 'not_required' && !unitCommitted(status)
    }
  }
}

function canonicalRepairKind(kind: string): string {
  return ({ tables: 'table', data: 'table', primary_keys: 'primary_key', primaryKeys: 'primary_key', indexes: 'index', unique: 'index', foreign_keys: 'foreign_key', constraints: 'foreign_key', sequences: 'sequence', views: 'view', comments: 'comment', triggers: 'trigger', functions: 'function', procedures: 'procedure', check_constraints: 'check' } as Record<string, string>)[kind] || kind
}

// Match recorded identifiers exactly; case folding can select a different object.
export function matchingRepairRecords(records: RepairRecord[], target: RepairFocusTarget): RepairRecord[] {
  const names = [target.name, target.source_name, target.target_name].filter(Boolean)
  return records.filter(({ object }) => {
    if (canonicalRepairKind(object.kind) !== canonicalRepairKind(target.kind)) return false
    if (target.table && ![object.table, object.source_table].includes(target.table)) return false
    if (target.target_table && object.table !== target.target_table) return false
    if (target.target_schema && object.schema !== target.target_schema) return false
    if (target.source_name && ![object.source_name, object.name].includes(target.source_name)) return false
    if (target.target_name && ![object.target_name, object.name].includes(target.target_name)) return false
    return names.some(name => [object.name, object.source_name, object.target_name].includes(name))
  })
}

export function repairStatus(value: string) {
  return ({ unverified: '执行结果未知', reused: '沿用已有结构', draft: '草稿待执行', not_required: '无需导入', succeeded: '执行成功', repaired: '执行成功', success: '成功', failed: '待修复', pending: '未执行', blocked: '依赖阻塞', running: '执行中', queued: '等待执行', cancelled: '已取消', unknown: '执行结果未知', needs_verification: '执行结果未知', needs_data: '待补数据', not_started: '未执行', skipped: '未执行' } as Record<string, string>)[value] || value || '未执行'
}
export function repairDataStatus(value: string): string {
  if (unitCommitted(value)) return '导入成功'
  return ({ failed: '数据待核对', pending: '待导入', not_started: '待导入', skipped: '待导入', needs_data: '待导入', draft: '待导入', running: '导入中', queued: '等待导入', cancelling: '取消中', cancelled: '已取消', unknown: '导入结果未知', unverified: '导入结果未知', needs_verification: '导入结果未知', blocked: '依赖阻塞', not_required: '无需导入' } as Record<string, string>)[value] || value || '待导入'
}
export function repairObjectStatuses(object: RepairObject): { label: string; status: string; text: string }[] {
  return repairDisplayStatuses({ object, version: 0, members: [{ object, version: 0 }] })
}
export function repairKind(value: string) {
  return ({ table: '表', tables: '表', data: '数据', primary_key: '主键', primary_keys: '主键', primaryKeys: '主键', index: '索引', indexes: '索引', unique: '唯一约束', foreign_key: '外键', foreign_keys: '外键', constraints: '外键', sequence: '序列 / 自增', sequences: '序列 / 自增', view: '视图', views: '视图', comment: '表 / 列注释', comments: '表 / 列注释', trigger: '触发器', triggers: '触发器', function: '函数', procedure: '存储过程', package: '包', package_body: '包体', type: '自定义类型', type_body: '类型体', synonym: '同义词', materialized_view: '物化视图', grant: '对象授权', check: '检查约束', owner: 'Owner', distribution: '分布属性' } as Record<string, string>)[value] || value
}
export const attemptRunning = (status: string) => ['running', 'queued', 'cancelling'].includes(status)
export const unitCommitted = (status: string) => ['succeeded', 'success', 'repaired'].includes(status)
export const isTableRepair = (object: RepairObject) => ['table', 'tables', 'data'].includes(object.kind)
export const hasRepairDDL = (object: RepairObject) => !!(object.ddl || object.units?.length || object.suggested_ddl)
export const isMySQLPGTrigger = (object: RepairObject) => object.kind === 'trigger' && !!object.mysql_pg_trigger
export const isMySQLDamengTrigger = (object: RepairObject) => object.kind === 'trigger' && !!object.mysql_dameng_trigger
export const isGeneratedMySQLTrigger = (object: RepairObject) => isMySQLPGTrigger(object) || isMySQLDamengTrigger(object)
export const isManualPGTrigger = (object: RepairObject) => object.kind === 'trigger' && !!object.manual_trigger?.function_sql
export const canRegenerateTriggerPlan = (object: RepairObject): boolean => object.kind === 'trigger' && !object.native_mysql && !object.mysql_dameng_trigger && !object.native && !!object.diagnostic_only && !object.mysql_pg_trigger && !!object.source_name && !!object.source_table && !!object.source_ddl?.trim() && !object.ddl?.trim() && !object.suggested_ddl?.trim() && !object.units?.length && ['failed', 'pending', 'blocked', 'cancelled'].includes(object.status)
export function canRetryMySQLPGTrigger(object: RepairObject): boolean {
  if (!isMySQLPGTrigger(object) || object.diagnostic_only || !object.schema || !object.target_name || !['failed', 'pending', 'blocked', 'cancelled', 'rolled_back'].includes(object.status)) return false
  return object.units?.length === 2 && object.units.every(unit => !!unit.original_sql?.trim() && unit.sql === unit.original_sql && !unit.destructive && !['succeeded', 'success', 'repaired', 'unknown', 'unverified', 'needs_verification', 'running', 'queued'].includes(unit.status))
}
export function canRetryMySQLDamengTrigger(object: RepairObject): boolean {
  if (!isMySQLDamengTrigger(object) || object.diagnostic_only || !object.schema || !object.target_name || !['failed', 'pending', 'blocked', 'cancelled', 'rolled_back', 'unknown'].includes(object.status)) return false
  return object.units?.length === 1 && object.units.every(unit => !!unit.original_sql?.trim() && unit.sql === unit.original_sql && !unit.destructive && !['succeeded', 'success', 'repaired', 'queued'].includes(unit.status))
}
export function canRetryNative(object: RepairObject): boolean {
  return !!object.native && !!object.native_fingerprint && !object.native.managed && !object.diagnostic_only && object.native.schema === object.schema && object.native.name === object.target_name && object.units?.length > 0 && object.units.length === object.native.units.length && !['running', 'succeeded'].includes(object.status) && object.units.every((unit, index) => !!unit.original_sql && unit.sql === unit.original_sql && unit.sql === object.native!.units[index]?.sql)
}
export function canRetryManualTrigger(object: RepairObject): boolean {
  return object.kind === 'trigger' && !!object.manual_trigger && !isManualPGTrigger(object) && object.manual_trigger.revision > 0 && !object.diagnostic_only && object.status === 'unknown' && !!object.schema?.trim() && !!object.table?.trim() && !!object.target_name?.trim() && !!object.units?.length && object.units.some(unit => unit.sql === object.manual_trigger!.sql) && object.units.every(unit => !!unit.original_sql?.trim() && unit.sql === unit.original_sql && !unit.destructive)
}
const pgFamilyRetryable = (status: string) => ['failed', 'pending', 'blocked', 'cancelled', 'rolled_back'].includes(status)
export function canRetryPGFamily(object: RepairObject): boolean {
  return !!object.pg_family && !!object.pg_family_fingerprint && !object.manual_sql && !object.diagnostic_only && !!object.schema && !!object.target_name &&
    pgFamilyRetryable(object.status) && !!object.units?.length &&
    object.units.every(unit => !!unit.id && unit.selected && !unit.destructive && !!unit.original_sql?.trim() &&
      unit.sql === unit.original_sql && pgFamilyRetryable(unit.status))
}
export function canRetryNativeMySQL(object: RepairObject): boolean {
  return !!object.native_mysql && !!object.native_mysql_fingerprint && !object.manual_sql && !object.diagnostic_only &&
    !!object.schema && !!object.target_name && pgFamilyRetryable(object.status) &&
    !!object.units?.some(unit => unit.status !== 'succeeded') &&
    object.units.every(unit => !!unit.id && !!unit.original_sql?.trim() && unit.sql === unit.original_sql &&
      (unit.status === 'succeeded' || unit.selected && !unit.destructive && pgFamilyRetryable(unit.status) && /^(CREATE|ALTER) /i.test(unit.sql.trim())))
}
export const canExecuteRepairDDL = (object: RepairObject) => object.native_mysql || object.native_mysql_fingerprint ? canRetryNativeMySQL(object)
  : object.pg_family ? canRetryPGFamily(object)
  : canEditRepairDDL(object) || !object.manual_sql && (canRetryMySQLPGTrigger(object) || canRetryMySQLDamengTrigger(object) || canRetryNative(object) || canRetryManualTrigger(object))

export function canEditRepairDDL(object: RepairObject): boolean {
  if (object.pg_family || object.native_mysql || object.native_mysql_fingerprint) return false
  if (object.manual_sql) {
    const readOnly = (status: string) => ['unknown', 'unverified', 'needs_verification', 'running', 'queued'].includes(status)
    return !readOnly(object.status) && !object.units?.some(unit => readOnly(unit.status))
  }
  if (object.native_view_editable && object.kind === 'view' && object.native?.kind === 'view') return true
  if (object.kind === 'trigger') return !!object.manual_trigger_editable && !!object.schema?.trim() && !!object.target_name?.trim() && !!object.table?.trim()
  if (object.native || object.diagnostic_only || !object.schema?.trim() || !object.target_name?.trim()) return false
  if (['table', 'tables', 'view', 'views', 'sequence', 'sequences', 'owner', 'distribution'].includes(object.kind)) return true
  return ['index', 'indexes', 'primary_key', 'primary_keys', 'primaryKeys', 'unique', 'foreign_key', 'foreign_keys', 'constraints', 'comment', 'comments'].includes(object.kind) && !!(object.table || object.ddl || object.units?.length)
}
export function repairExecutionStatus(status: string): string {
  return unitCommitted(status) ? '执行成功' : status === 'failed' ? '执行失败' : repairStatus(status)
}
export function repairVerificationStatus(status: string): string {
  return status === 'succeeded' ? '核验通过' : status === 'failed' ? '核验未通过' : '待人工核验'
}
export function repairAttemptKind(kind: string) {
  return ({ ddl: 'DDL 修复', table_type_alter: '列类型调整', recovery: '接续迁移', verification: '历史自动核验（旧版本）', manual_verification: '历史人工核验（旧版本）' } as Record<string, string>)[kind] || kind
}
export function repairAttemptStatus(attempt: RepairAttempt) {
  if (attempt.kind === 'manual_verification') return '人工核验通过'
  if (attempt.kind === 'verification') return repairVerificationStatus(attempt.verification?.status || attempt.status)
  return repairExecutionStatus(attempt.status)
}
export function cloneRepairUnits(units: RepairUnit[] | null | undefined): RepairUnit[] {
  return (units || []).map(unit => ({ ...unit, selected: unitCommitted(unit.status) || unit.destructive ? false : !!unit.selected }))
}
export function cloneRepairExecutionUnits(object: RepairObject): RepairUnit[] {
  if (object.manual_sql) return cloneRepairUnits(object.units)
  if (object.manual_trigger) return object.units.map(unit => ({ ...unit, selected: !unitCommitted(unit.status) && !unit.destructive }))
  if (object.native) return (object.units || []).map(unit => ({ ...unit, selected: !unitCommitted(unit.status) && !unit.destructive }))
  const units = cloneRepairUnits(object.units)
  if (canRetryMySQLPGTrigger(object) || canRetryMySQLDamengTrigger(object)) units.forEach(unit => { unit.selected = true })
  return units
}
function inspectMapping(mapping: Record<string, string>) {
  const columns = Object.entries(mapping)
  const empty = columns.findIndex(([, target]) => !target.trim())
  if (empty >= 0) return { index: empty, error: '每个源列都需要指定目标列', detail: `请为源列 ${columns[empty][0]} 指定目标列` }
  const sources = new Map<string, string>()
  for (const [index, [source, target]] of columns.entries()) {
    if (sources.has(target)) return { index, error: '多个源列不能映射到同一个目标列', detail: `源列 ${sources.get(target)} 和 ${source} 都映射到了 ${target}，请修改映射` }
    sources.set(target, source)
  }
}
export function mappingError(mapping: Record<string, string>): string {
  return inspectMapping(mapping)?.error || ''
}

export function qualifiedRepairName(object: RepairObject) {
  return object.schema ? `${object.schema}.${object.target_name}` : object.target_name
}

export function recoveryUnavailableReason(object: RepairObject) {
  if (object.native_mysql && !canRetryNativeMySQL(object)) return '缺少可重试的 MySQL 互迁原始计划'
  if (object.pg_family && !canRetryPGFamily(object)) return '缺少可完整重试的 PG 内核互迁原始计划'
  if (object.manual_sql && object.native) return '请在对象修复弹窗中执行达梦原生对象的手工 SQL'
  if (isManualPGTrigger(object)) return '请在对象修复弹窗单独提交手工触发器'
  if (['unknown', 'unverified', 'running'].includes(object.status)) return repairStatus(object.status)
  const unit = object.units?.find(unit => unit.status === 'unknown' || unit.status === 'running')
  return unit ? `执行单元${repairStatus(unit.status)}` : ''
}

export interface RecoveryForm {
  mapping: Record<string, string>
  related: Record<string, boolean>
  truncate: boolean
  confirmation: string
  sourceQuiesced: boolean
  targetQuiesced: boolean
  reviewed: boolean
}
export interface RecoveryIssue {
  field: 'mapping' | 'reviewDDL' | 'truncate' | 'confirmation' | 'sourceQuiesced' | 'targetQuiesced' | 'reviewed'
  message: string
  index?: number
}
export function firstRecoveryIssue(form: RecoveryForm, preview?: RecoveryPreview): RecoveryIssue | undefined {
  const mapping = inspectMapping(form.mapping)
  if (mapping) return { field: 'mapping', message: mapping.detail, index: mapping.index }
  if (!preview) return
  const reviewIndex = preview.related?.findIndex(object => object.requires_review && !object.pg_family && !object.native_mysql) ?? -1
  if (reviewIndex >= 0) return { field: 'reviewDDL', message: `请先复核关联对象 ${qualifiedRepairName(preview.related[reviewIndex])} 的 DDL`, index: reviewIndex }
  if (preview.data_required && preview.target_rows > 0) {
    if (!form.truncate) return { field: 'truncate', message: '请确认清空目标表后完整重导' }
    if (form.confirmation !== preview.qualified_target) return { field: 'confirmation', message: `请输入目标完整表名 ${preview.qualified_target}` }
  }
  if (!form.sourceQuiesced) return { field: 'sourceQuiesced', message: '请确认源表已停止写入' }
  if (!form.targetQuiesced) return { field: 'targetQuiesced', message: '请确认目标表已停止写入' }
  if (!form.reviewed) return { field: 'reviewed', message: '请确认已核对列映射和关联对象 DDL' }
}

function repairHistoryStatus(row: RepairDisplayRow, object = row.object) {
  return repairDisplayStatuses(row)
    .filter(status => object.kind !== 'data' || status.label === '数据')
    .map(({ label, text }) => `${label ? `${label}：` : ''}${text}`).join('；')
}

function appendRepairRecordDetails(lines: string[], row: RepairDisplayRow, object: RepairObject) {
  if (row.object.id === object.id) {
    for (const detail of reportDataDetails(row)) {
      if (detail.text && detail.text !== detail.driver?.message) lines.push(`原始数据核对：${detail.text}`)
      if (!row.members.some(member => member.object.original_driver_error?.message &&
        sameMigrationError(detail.text, detail.driver, member.object.original_error ?? member.object.error, member.object.original_driver_error))) {
        appendRepairDriverError(lines, detail.driver)
      }
    }
  }
  const original = object.original_error ?? object.error
  if (original && original !== object.original_driver_error?.message) lines.push(`原始错误：${original}`)
  appendRepairDriverError(lines, object.original_driver_error)
  if (object.original_error !== undefined && object.error && object.original_error !== object.error) lines.push(`当前错误：${object.error}`)
  if (object.ddl) lines.push(`原始 DDL：\n${object.ddl}`)
  if (object.source_ddl) lines.push(`源端定义（仅供参考）：\n${object.source_ddl}`)
  for (const [src, dst] of Object.entries(object.column_mapping || {})) lines.push(`列映射：${src} → ${dst}`)
  for (const [name, type] of Object.entries(object.applied_target_column_types || {})) lines.push(`已应用目标类型：${name} ${type}`)
  if (object.table_alter_plan) {
    lines.push(`列类型调整：${repairStatus(object.table_alter_plan.status)}`)
    if (object.table_alter_plan.error) lines.push(`错误：${object.table_alter_plan.error}`)
    for (const unit of object.table_alter_plan.units || []) {
      lines.push(`调整步骤 ${unit.id}（${repairStatus(unit.status)}）：\n${unit.sql}`)
      appendRepairError(lines, unit.error, unit.driver_error)
    }
  }
  for (const unit of object.units || []) {
    lines.push(`草稿步骤 ${unit.id}（${repairStatus(unit.status)}）：\n${unit.sql}`)
    if (!sameMigrationError(original, object.original_driver_error, unit.error, unit.driver_error)) {
      appendRepairError(lines, unit.error, unit.driver_error)
    }
  }
}

function appendRepairAttemptDetails(lines: string[], attempt: RepairAttempt) {
  if (attempt.kind === 'manual_verification') lines.push(`确认人：用户 #${attempt.owner_id}；确认时间：${attempt.finished_at || attempt.created_at}；核验依据：${attempt.verification?.message || ''}`)
  for (const unit of attempt.units || []) {
    lines.push(`步骤 ${unit.id}（${repairExecutionStatus(unit.status)}）：\n${unit.sql}`)
    appendRepairError(lines, unit.error, unit.driver_error)
  }
  if (attempt.verification) lines.push(`历史核验（旧版本，${repairVerificationStatus(attempt.verification.status)}）：${attempt.verification.message}`)
  if (attempt.result) lines.push(`已提交 ${attempt.result.committed_rows} 行；源 ${attempt.result.source_rows} 行 / 目标 ${attempt.result.target_rows} 行`)
  for (const error of repairAttemptErrors(attempt)) appendRepairError(lines, error.text, error.driver)
}

export function formatRepairHistory(records: RepairRecord[], attempts: RepairAttempt[], report?: MigrationReport | null): string[] {
  const lines = ['','=== 对象修复记录（原始迁移结果保留） ===']
  if (!records.length) lines.push('无对象修复记录')
  const rowsByID = new Map<string, RepairDisplayRow>()
  for (const row of presentRepairRecords(records, attempts, report)) {
    for (const { object } of row.members) rowsByID.set(object.id, row)
  }
  for (const { object, version } of records) {
    const row = rowsByID.get(object.id)!
    const statuses = repairHistoryStatus(row, object)
    lines.push(`【${repairKind(object.kind)}】${qualifiedRepairName(object)}：${statuses}；草稿版本 ${version}`)
    appendRepairRecordDetails(lines, row, object)
  }
  lines.push('', '=== 执行历史（提交时的 SQL 快照） ===')
  if (!attempts.length) lines.push('尚未执行修复')
  for (const attempt of attempts) {
    lines.push(`${attempt.created_at} ${attempt.id} 对象 ${attempt.object_id} ${repairAttemptKind(attempt.kind)}：${repairAttemptStatus(attempt)}`)
    appendRepairAttemptDetails(lines, attempt)
  }
  return lines
}

export interface HtmlRepairHistory {
  total: number
  attention: number
  records: { name: string; kind: string; status: string; attention: boolean; lines: string[] }[]
  attempts: { name: string; status: string; lines: string[] }[]
}

// The migration itself seeds version 1 with DDL, column mappings and execution
// units, even for objects that never needed a repair.
function hasRepairDetails({ object, version }: RepairRecord, attempted: Set<string>): boolean {
  if (version > 1 || attempted.has(object.id) || object.status === 'repaired' || object.data_status === 'repaired') return true
  if (object.original_status && object.original_status !== object.status && !unitCommitted(object.original_status)) return true
  if (object.original_error || object.original_driver_error?.message || object.error || object.suggested_ddl ||
      object.diagnostic_only || object.requires_review || object.verification || object.manual_verification) return true
  if (object.manual_sql || object.manual_trigger || object.native_view_draft || object.table_type_manual_draft ||
      object.table_type_plan || object.table_alter_plan || Object.keys(object.applied_target_column_types ?? {}).length) return true
  return !!object.units?.some(unit => unit.error || unit.driver_error?.message || !unitCommitted(unit.status) ||
    (unit.original_sql && unit.sql !== unit.original_sql))
}

function appendHtmlRepairDetails(lines: string[], row: RepairDisplayRow, { object, version }: RepairRecord) {
  const prefix = row.members.length > 1 ? `【${repairKind(object.kind)}】` : ''
  lines.push(`${prefix}草稿版本 ${version}`)
  if (object.original_status && object.original_status !== object.status) lines.push(`原始状态：${repairStatus(object.original_status)}`)
  if (object.dependencies?.length) lines.push(`依赖对象：${object.dependencies.join('、')}`)
  appendRepairRecordDetails(lines, row, object)
  if (object.suggested_ddl) lines.push(`建议 DDL：\n${object.suggested_ddl}`)
  // Older manual trigger drafts and native views may keep SQL outside the normal units.
  if (object.manual_trigger || object.native_view_draft) {
    const included = new Set([object.ddl, object.source_ddl, object.suggested_ddl])
    for (const unit of object.units ?? []) {
      included.add(unit.sql)
      included.add(unit.original_sql)
    }
    const appendSQL = (label: string, sql?: string) => {
      if (!sql || included.has(sql)) return
      lines.push(`${label}：\n${sql}`)
      included.add(sql)
    }
    appendSQL('触发器函数草稿', object.manual_trigger?.function_sql)
    appendSQL('触发器草稿', object.manual_trigger?.sql)
    for (const unit of object.native_view_draft?.original?.units ?? []) appendSQL('视图原始 SQL', unit.sql)
  }
  for (const unit of object.units ?? []) {
    if (unit.original_sql && unit.original_sql !== unit.sql && unit.original_sql !== object.ddl) {
      lines.push(`步骤 ${unit.id} 原始 SQL：\n${unit.original_sql}`)
    }
    // The TXT formatter deduplicates identical error text even when only the unit has the raw driver error.
    if (unit.error && unit.error === (object.original_error ?? object.error) && !object.original_driver_error?.message) {
      appendRepairDriverError(lines, unit.driver_error)
    }
  }
  for (const [column, type] of Object.entries(object.table_alter_plan?.column_types ?? {})) lines.push(`调整列类型：${column} ${type}`)
  for (const [column, type] of Object.entries(object.table_type_plan?.column_types ?? {})) lines.push(`草稿列类型：${column} ${type}`)
  const manual = object.table_type_manual_draft
  if (manual) {
    for (const [src, dst] of Object.entries(manual.column_mapping ?? {})) lines.push(`手工草稿列映射：${src} → ${dst}`)
    for (const unit of manual.units ?? []) {
      lines.push(`手工草稿步骤 ${unit.id}：\n${unit.sql}`)
      appendRepairError(lines, unit.error, unit.driver_error)
    }
  }
  if (object.verification?.message) lines.push(`历史核验（旧版本，${repairVerificationStatus(object.verification.status)}）：${object.verification.message}`)
  if (object.manual_verification?.evidence) lines.push(`历史人工核验（旧版本）：${object.manual_verification.evidence}`)
}

export function formatHtmlRepairHistory(records: RepairRecord[], attempts: RepairAttempt[], report?: MigrationReport | null): HtmlRepairHistory {
  const rows = presentRepairRecords(records, attempts, report)
  const attempted = new Set(attempts.map(attempt => attempt.object_id))
  const names = new Map<string, string>()
  const result: HtmlRepairHistory = { total: rows.length, attention: 0, records: [], attempts: [] }
  for (const row of rows) {
    const attention = needsRepairDisplayAttention(row)
    if (!attention && !row.evidence?.issues.length && !row.members.some(member => hasRepairDetails(member, attempted))) continue
    if (attention) result.attention++
    const name = qualifiedRepairName(row.object) || row.object.name || row.object.id
    const lines: string[] = []
    for (const member of row.members) {
      if (attempted.has(member.object.id)) names.set(member.object.id, name)
      appendHtmlRepairDetails(lines, row, member)
    }
    result.records.push({ name, kind: repairKind(row.object.kind), status: repairHistoryStatus(row), attention, lines })
  }
  for (const attempt of attempts) {
    const name = [attempt.created_at, names.get(attempt.object_id) || attempt.object_id, repairAttemptKind(attempt.kind)].filter(Boolean).join(' · ')
    const lines = [`执行 ID：${attempt.id}`, `对象 ID：${attempt.object_id}`]
    if (attempt.finished_at) lines.push(`结束时间：${attempt.finished_at}`)
    appendRepairAttemptDetails(lines, attempt)
    result.attempts.push({ name, status: repairAttemptStatus(attempt), lines })
  }
  return result
}

function appendRepairDriverError(lines: string[], error?: MigrationDriverError) {
  const driver = formatDriverError(error)
  if (driver) lines.push(`数据库驱动异常：\n${driver}`)
}

function appendRepairError(lines: string[], text?: string, driver?: MigrationDriverError) {
  if (text && text !== driver?.message) lines.push(`错误：${text}`)
  appendRepairDriverError(lines, driver)
}

export function repairAttemptErrors(attempt: RepairAttempt) {
  const errors: { label: string; text?: string; driver?: MigrationDriverError }[] = []
  for (const candidate of [
    { label: '本次尝试报错', text: attempt.error, driver: attempt.driver_error },
    { label: '接续迁移报错', text: attempt.result?.error, driver: attempt.result?.driver_error },
  ]) {
    if (!candidate.text && !candidate.driver?.message) continue
    if (attempt.units?.some(unit => (!candidate.driver || unit.driver_error) && sameMigrationError(unit.error, unit.driver_error, candidate.text, candidate.driver))) continue
    const duplicate = errors.find(error => sameMigrationError(error.text, error.driver, candidate.text, candidate.driver))
    if (duplicate) duplicate.driver ??= candidate.driver
    else errors.push(candidate)
  }
  return errors
}

export function showRepairUnitError(object: RepairObject, unit: RepairUnit) {
  return !!(unit.error || unit.driver_error?.message) && !(object.original_driver_error?.message &&
    sameMigrationError(object.original_error ?? object.error, object.original_driver_error, unit.error, unit.driver_error))
}

function repairTableIdentity(object: RepairObject, source = false): { name: string; valid: boolean } {
  const names = (source ? [object.source_table, object.source_name] : [object.table, object.target_name]).filter((name): name is string => !!name)
  return { name: names[0] || '', valid: new Set(names).size <= 1 }
}

function compatibleRepairTable(table: RepairObject, data: RepairObject): boolean {
  if (table.schema !== data.schema) return false
  const tableTarget = repairTableIdentity(table)
  const dataTarget = repairTableIdentity(data)
  const tableSource = repairTableIdentity(table, true)
  const dataSource = repairTableIdentity(data, true)
  if (![tableTarget, dataTarget, tableSource, dataSource].every(identity => identity.valid)) return false
  if (tableTarget.name && dataTarget.name && tableTarget.name !== dataTarget.name) return false
  return !(tableSource.name && dataSource.name && tableSource.name !== dataSource.name)
}

export function groupRepairRecords(records: RepairRecord[]): RepairDisplayRow[] {
  const recordsByID = new Map<string, RepairRecord>()
  for (const record of records) {
    if (!recordsByID.has(record.object.id)) recordsByID.set(record.object.id, record)
  }
  const uniqueRecords = [...recordsByID.values()]
  const tableRecords = uniqueRecords.filter(({ object }) => ['table', 'tables'].includes(object.kind))
  const groups = new Map<RepairRecord, RepairDisplayRow>()
  const memberships = new Map<RepairRecord, RepairDisplayRow>()

  for (const data of uniqueRecords) {
    if (data.object.kind !== 'data' || data.object.diagnostic_only) continue
    const dependencies = new Set(data.object.dependencies || [])
    const tableDependencies = tableRecords.filter(({ object }) => dependencies.has(object.id))
    let table: RepairRecord | undefined
    if (dependencies.size) {
      // Explicit dependencies must resolve; missing or contradictory IDs cannot fall back to a name.
      if (tableDependencies.length !== 1 || [...dependencies].some(id => !recordsByID.has(id))) continue
      const candidate = tableDependencies[0]!
      if (!candidate.object.diagnostic_only && compatibleRepairTable(candidate.object, data.object)) table = candidate
    } else {
      const identity = repairTableIdentity(data.object)
      if (!identity.valid || !identity.name) continue
      const candidates = tableRecords.filter(({ object }) => !object.diagnostic_only && object.schema === data.object.schema && repairTableIdentity(object).name === identity.name)
      if (candidates.length === 1 && compatibleRepairTable(candidates[0]!.object, data.object)) table = candidates[0]
    }
    if (!table) continue
    let group = groups.get(table)
    if (!group) {
      group = { ...table, members: [table] }
      groups.set(table, group)
      memberships.set(table, group)
    }
    group.members.push(data)
    memberships.set(data, group)
  }

  for (const group of groups.values()) {
    const sourceNames = group.members.map(({ object }) => repairTableIdentity(object, true).name).filter(Boolean)
    if (new Set(sourceNames).size <= 1) continue
    // Missing table metadata must not let the first data record claim a shared target.
    for (const member of group.members) memberships.delete(member)
  }

  const emitted = new Set<RepairDisplayRow>()
  const rows: RepairDisplayRow[] = []
  for (const record of uniqueRecords) {
    const row = memberships.get(record) || { ...record, members: [record] }
    if (emitted.has(row)) continue
    emitted.add(row)
    rows.push(row)
  }
  return rows
}

// Recovery attempts arrive newest first from the API. Key by every original member ID.
export function presentRepairRecords(records: RepairRecord[], attempts: RepairAttempt[], report?: MigrationReport | null, historyAvailable = true): RepairDisplayRow[] {
  const rows = groupRepairRecords(records)
  const index = indexMigrationDataIssues(report, rows)
  const rowByMember = new Map<string, RepairDisplayRow>()
  for (const row of rows) {
    row.evidence = issuesForRepairRow(index, row)
    row.historyUnavailable = !historyAvailable
    for (const { object } of row.members) rowByMember.set(object.id, row)
  }
  for (const attempt of attempts) {
    const row = rowByMember.get(attempt.object_id)
    if (attempt.kind === 'recovery' && row && !row.recovery) row.recovery = attempt
  }
  return rows
}

function reportDataDetails(row: RepairDisplayRow) {
  if (!row.evidence) return []
  const difference = repairCountDifference(row)
  const details: { text: string; driver?: MigrationDriverError }[] = []
  for (const issue of row.evidence.issues) {
    const text = issue.kind === 'row_count_mismatch' && difference ? difference.detail : issue.message || issueLabels[issue.kind]
    const duplicate = details.find(detail => sameMigrationError(detail.text, detail.driver, text, issue.driver_error))
    if (duplicate) duplicate.driver ??= issue.driver_error
    else details.push({ text, driver: issue.driver_error })
  }
  return details
}

export function repairDisplayErrors(row: RepairDisplayRow) {
  const errors: { label: '结构' | '数据' | ''; text: string; driver?: MigrationDriverError }[] = []
  function add(label: typeof errors[number]['label'], text: string, driver?: MigrationDriverError, anyLabel = false) {
    const existing = errors.find(error => (anyLabel || error.label === label) && sameMigrationError(error.text, error.driver, text, driver))
    if (existing) {
      if (driver) existing.driver ??= driver
    } else if (text || driver?.message) {
      errors.push({ label, text: text || driver!.message, ...(driver ? { driver } : {}) })
    }
  }
  for (const { object } of row.members) {
    const label = object.kind === 'data' ? '数据' : ['table', 'tables'].includes(object.kind) ? '结构' : ''
    add(label, object.original_error ?? object.error ?? '', object.original_driver_error)
  }
  // A pure count difference is already displayed below the current status.
  for (const detail of repairCountDifference(row)?.current ? [] : reportDataDetails(row)) {
    add('数据', detail.text, detail.driver, true)
  }
  return errors
}

function normalizedRepairDataStatus(status: string): string {
  if (unitCommitted(status)) return 'succeeded'
  if (['unknown', 'unverified', 'needs_verification'].includes(status)) return 'unknown'
  return ['pending', 'not_started', 'skipped', 'needs_data', 'draft'].includes(status) ? 'pending' : status
}

function repairDisplayDataStatus(row: RepairDisplayRow) {
  const statuses = row.members.map(({ object }) => object.kind === 'data' ? object.data_status || object.status : object.data_status).filter((status): status is string => !!status)
  if (!statuses.length) return
  if (new Set(statuses.map(normalizedRepairDataStatus)).size > 1) return { status: 'needs_verification', text: '数据状态待核对', conflict: true }
  const status = statuses[0]!
  if (status !== 'failed') return { status, text: repairDataStatus(status) }
  if (row.historyUnavailable) return { status: 'needs_verification', text: '接续记录暂不可用，数据待核对' }
  if (row.recovery) {
    const outcome = row.recovery.status
    if (outcome === 'failed') return { status: 'failed', text: '接续迁移失败' }
    if (attemptRunning(outcome) || outcome === 'cancelled') return { status: outcome, text: repairAttemptStatus(row.recovery) }
    return { status: 'needs_verification', text: '接续结果待核对' }
  }
  const evidence = row.evidence
  if (evidence?.issues.some(issue => issue.kind === 'copy_error')) return { status: 'failed', text: issueLabels.copy_error }
  if (evidence?.pureMismatch) {
    const otherIssue = row.members.some(({ object }) => {
      if (object.diagnostic_only) return true
      if (object.kind !== 'data') return object.status === 'failed' || object.status === 'blocked'
      const error = object.original_error || object.error
      return !!error && !evidence.originalMismatchErrors?.includes(error) && evidence.issues.every(issue => issue.message !== error)
    })
    return otherIssue ? { status: 'needs_verification', text: '行数不一致，另有问题待核对' } : { status: 'row_count_mismatch', text: '行数不一致，待核对' }
  }
  const issue = evidence?.issues.find(issue => ['row_count_error', 'content_validation', 'verification_error'].includes(issue.kind))
  return { status: 'needs_verification', text: issue ? issueLabels[issue.kind] : '数据待核对' }
}

export function repairCountDifference(row: RepairDisplayRow) {
  const evidence = row.evidence
  const count = evidence?.rowCount
  if (!count || count.match || count.src === count.dst || !evidence?.issues.some(issue => issue.kind === 'row_count_mismatch') || evidence.issues.some(issue => issue.kind === 'row_count_error')) return
  return { table: count.table, detail: formatRowCountDetail(count), current: repairDisplayDataStatus(row)?.status === 'row_count_mismatch' }
}

export function repairDisplayStatuses(row: RepairDisplayRow): { label: string; status: string; text: string }[] {
  const { object } = row
  const data = repairDisplayDataStatus(row)
  const isTable = ['table', 'tables'].includes(object.kind)
  const created = !object.manual_sql && isTable && data?.status === 'row_count_mismatch' && unitCommitted(object.status) && object.units?.some(unit =>
    unitCommitted(unit.status) && /^\s*create\s+(?:(?:global|local|temporary|temp|unlogged)\s+)*table\s+(?!if\s+not\s+exists\b)\S/i.test(unit.sql))
  const statuses = object.kind === 'data' ? [] : [{ label: object.manual_sql ? '手工 SQL' : isTable ? '表结构' : '', status: object.status, text: created ? '已创建' : repairStatus(object.status) }]
  if (data) statuses.push({ label: '数据', status: data.status, text: data.text })
  return statuses
}

export function needsRepairDisplayAttention(row: RepairDisplayRow): boolean {
  return row.members.some(({ object }) => needsRepairAttention(object)) || repairDisplayDataStatus(row)?.conflict === true
}

export function matchesRepairDisplayFilter(row: RepairDisplayRow, filter: RepairFilter, attempts: RepairAttempt[] = []): boolean {
  if (filter === 'attention') return needsRepairDisplayAttention(row)
  if (filter === 'repaired' && row.recovery && unitCommitted(row.recovery.status) && !needsRepairDisplayAttention(row)) return true
  if (filter === 'data' || filter === 'review' || filter === 'pending') {
    const status = repairDisplayDataStatus(row)?.status
    const review = !row.object.diagnostic_only && isTableRepair(row.object) && (status === 'row_count_mismatch' || status === 'needs_verification')
    if (filter === 'review') return review && status === 'row_count_mismatch'
    if (review) return filter === 'pending' && row.members.some(({ object }) => object.kind !== 'data' && matchesRepairFilter(object, filter, attempts))
  }
  return row.members.some(({ object }) => matchesRepairFilter(object, filter, attempts))
}
