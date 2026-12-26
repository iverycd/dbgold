import type { DataMigrationJob, MigrationReport, MongoPreflight } from '@/api/migration'

type ReportWarning = NonNullable<MigrationReport['warnings']>[number]
export type WarningLevel = 'high' | 'review' | 'info'
export interface WarningDetail extends Omit<ReportWarning, 'count'> {
  count?: number
  collection?: string
}

interface WarningCategory {
  key: string
  level: WarningLevel
  title: string
  impact: string
}

export interface WarningGroup extends WarningCategory {
  label: string
  tableCount: number
  items: WarningDetail[]
}

export interface WarningSummary {
  groups: WarningGroup[]
  levels: { level: WarningLevel; label: string; groupCount: number; detailCount: number }[]
  detailCount: number
  tableCount: number
  mongo: boolean
}

const levels = [
  { level: 'high', label: '高风险' },
  { level: 'review', label: '需核对' },
  { level: 'info', label: '兼容提示' },
] as const

// The order here is also the display order within each level.
const categories = [
  { key: 'skipped', level: 'high', title: '数据行被跳过', impact: '数据不完整，请核对跳行明细' },
  { key: 'partial', level: 'high', title: '集合写入结果待确认', impact: '重试前核对已提交的数据' },
  { key: 'columns', level: 'review', title: '字段类型或属性变化', impact: '核对报表筛选和统计' },
  { key: 'constraints', level: 'review', title: '约束与自增变化', impact: '影响后续写入' },
  { key: 'defaults', level: 'review', title: '默认值或自动计算行为变化', impact: '核对新增和更新时的字段取值' },
  { key: 'permissions', level: 'review', title: '视图或例程的权限变化', impact: '核对定义者和调用者权限' },
  { key: 'indexes', level: 'info', title: '普通索引转换或跳过', impact: '可能影响查询速度' },
] as const satisfies readonly WarningCategory[]
type CategoryKey = typeof categories[number]['key']

// Match the complete messages produced by the GBase 8a planner.
// Other database pairs can have similarly worded *unique* index changes.
const indexMessages = [
  '普通 BTREE 索引改为 HASH 索引，不保留排序能力',
  'GBase 8a 哈希索引仅支持单个完整列',
  'GBase 8a 哈希索引不保留降序',
]
const uniqueMessage = 'GBase 8a 无法保证主键或唯一性约束，需在写入端防止重复值'
const foreignKeyMessage = 'GBase 8a 无法等价执行此外键，未创建'
const objectMessages = [...indexMessages, uniqueMessage, foreignKeyMessage]

function gbaseCategory(reason: string): CategoryKey | undefined {
  if (indexMessages.includes(reason)) return 'indexes'
  if (reason === uniqueMessage || reason === foreignKeyMessage
    || reason === '目标库无法等价执行 MySQL CHECK 约束，未创建'
    || reason === '目标库无法等价执行源表 CHECK 约束，未创建'
    || reason === '仅结构迁移不导入历史 ID，目标自增列从初始值编号'
    || /^自增列 .+ 已改为普通数值列。/.test(reason)
    || /^无法确认自增列 .+ 的范围和下一值。/.test(reason)) return 'constraints'
  if (reason.startsWith('列 ') && ((reason.includes(' 从 ') && reason.includes(' 转为 '))
    || reason.includes('，不保留 UNSIGNED 属性') || reason.includes(' 按 UTC 写入，'))) return 'columns'
  if (/^列 .+ (?:的默认值.*未设置目标默认值|的 ON UPDATE 行为未保留)$/.test(reason)
    || /^生成列 .+ 仅保留当前值，后续写入不再自动计算$/.test(reason)) return 'defaults'
  if (reason === '目标视图使用迁移账号作为定义者，请核对访问权限'
    || reason === '目标例程使用 SQL SECURITY INVOKER，请核对调用者权限') return 'permissions'
}

// The report already contains the warning. Look up the original object name
// without counting the preflight issue again or splitting a quoted identifier.
function gbaseObjects(report?: MigrationReport | null) {
  const objects = new Map<string, { name: string; reason: string }>()
  for (const issue of report?.partition_migration?.issues ?? []) {
    const obj = issue.object
    if (issue.severity !== 'warning' || !obj?.table || !obj.name) continue
    objects.set(JSON.stringify([obj.table, obj.name + ' ' + issue.reason]), { name: obj.name, reason: issue.reason })
  }
  return (item: WarningDetail) => {
    const match = objects.get(JSON.stringify([item.table, item.reason]))
    if (match) return match
    // Older reports may contain the rendered message but no object metadata.
    const raw = item.reason ?? ''
    const reason = objectMessages.find(message => raw.endsWith(' ' + message))
    if (reason) return { name: raw.slice(0, -reason.length - 1), reason }
  }
}

// MongoDB historically deduplicates the two sources by their displayed line.
// Keep that identity and order, but retain the structured data for drill-down.
export function summarizeMongoWarnings(plan?: MongoPreflight, warnings?: ReportWarning[]) {
  const entries = new Map<string, WarningDetail & { mongoText: string }>()
  const collections = new Map<string, string>()
  for (const row of plan?.tables ?? []) {
    collections.set(row.table, row.collection)
    for (const raw of row.warnings ?? []) {
      const reason = raw || '未记录告警原因'
      const mongoText = (row.table ? row.table + ' · ' : '') + reason
      entries.set(mongoText, { table: row.table, column: '', collection: row.collection, reason, mongoText })
    }
  }
  for (const item of warnings ?? []) {
    const name = [item.table, item.column].filter(Boolean).join('.')
    const reason = item.reason || '未记录告警原因'
    const mongoText = (name ? name + ' · ' : '') + reason + (item.count ? '（' + item.count + '）' : '')
    entries.set(mongoText, { ...item, reason, collection: collections.get(item.table), mongoText })
  }
  const warningDetails = [...entries.values()]
  return { warningDetails, warningSummary: groupWarnings(warningDetails, true) }
}

function distinctTables(items: WarningDetail[]) {
  return new Set(items.map(item => item.collection || item.table).filter(Boolean)).size
}

export function formatWarningScope(count: number, mongo: boolean) {
  return count ? ` · 涉及 ${count} ${mongo ? '个集合' : '张表'}` : ''
}

export function summarizeMigrationWarnings(report?: MigrationReport | null, job?: DataMigrationJob | null): WarningSummary {
  if (report?.mongo_preflight || job?.dst_db_type === 'mongodb') {
    return summarizeMongoWarnings(report?.mongo_preflight, report?.warnings).warningSummary
  }
  const plan = report?.partition_migration
  const source = plan?.source_type || job?.src_db_type
  const gbase = (source === 'mysql' || source === 'postgres' || source === 'oracle')
    && (plan?.target_type || job?.dst_db_type) === 'gbase8a'
  const details = report?.warnings ?? []
  return groupWarnings(details, false, gbase && details.length ? gbaseObjects(report) : undefined)
}

function groupWarnings(details: WarningDetail[], mongo: boolean, lookupGBaseObject?: ReturnType<typeof gbaseObjects>): WarningSummary {
  const buckets = new Map<CategoryKey, WarningDetail[]>()
  const other = new Map<string, WarningDetail[]>()
  for (const item of details) {
    const object = lookupGBaseObject?.(item)
    const reason = (object?.reason ?? item.reason ?? '').trim()
    let key: CategoryKey | undefined
    if (/^整数值超出目标范围，已跳过 \d+ 行，数据不完整/.test(reason) || reason === '整数越界跳过') {
      key = 'skipped'
    } else if (mongo && (reason.startsWith('失败后未能复核目标新增数:') || reason === '已提交的数据不会回滚，请核对目标集合后再重试')) {
      key = 'partial'
    } else if (lookupGBaseObject) {
      key = gbaseCategory(reason)
    }
    // Unknown messages only share a group if the original reasons agree.
    const rows = (key ? buckets.get(key) : other.get(item.reason)) ?? []
    const row = object && !item.column ? { ...item, column: object.name } : item
    rows.push(row.reason ? row : { ...row, reason: '未记录告警原因' })
    if (key) buckets.set(key, rows)
    else other.set(item.reason, rows)
  }

  const groups: WarningGroup[] = []
  const totals = levels.map(({ level, label }) => {
    let detailCount = 0
    const start = groups.length
    function append(category: WarningCategory, items: WarningDetail[]) {
      groups.push({ ...category, label, tableCount: distinctTables(items), items })
      detailCount += items.length
    }
    for (const category of categories) {
      const rows = buckets.get(category.key)
      if (category.level === level && rows) append(category, rows)
    }
    if (level === 'review') {
      for (const [reason, items] of other) {
        append({ key: 'other-' + groups.length, level, title: reason || '未记录告警原因', impact: '请核对原始明细' }, items)
      }
    }
    return { level, label, groupCount: groups.length - start, detailCount }
  })
  return { levels: totals, groups, detailCount: details.length, tableCount: distinctTables(details), mongo }
}
