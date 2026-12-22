import type { originalFailureDetails } from './migrationReport'

export type FailureEntry = ReturnType<typeof originalFailureDetails>[number]
export type FailureRecord = Extract<FailureEntry, { item: unknown }>
export interface FailureGroup {
  key: string
  reason: string
  category: string
  stageLabel: string
  entries: FailureRecord[]
}

// Only omit an identifier in a known position, and only if it names this object.
// Splitting the message around the name also prevents collisions with literal
// placeholders in unrecognised messages. Never change the underlying record.
function knownMessage(entry: FailureRecord, text: string) {
  if (!text) return
  const { item, category } = entry
  const kind = (item.object_kind || entry.kind || category).replace(/^native:/, '')
  const table = kind === 'table' || kind === 'tables' || kind === '表'
  const data = entry.kind === 'data' || kind === 'data' || kind === '数据迁移'
  const index = kind === 'index' || kind === 'indexes' || kind === '索引'
  const view = kind === 'view' || kind === 'views' || kind === '视图'
  const sequence = kind === 'sequence' || kind === 'sequences' || kind === '序列'
  const target = item.target_name || (table && item.target_table) || item.name
  const source = item.source_name || item.table || item.name

  if (target && (table || index || view || sequence)) {
    const relation = table ? '表' : index ? '索引' : view ? '视图' : '序列'
    const pg = text.match(/^((?:pq: )?relation )"([^"]+)" already exists$/)
    if (pg && pg[2] === target) {
      return { parts: [pg[1], 'already exists'], label: `目标${relation}已存在` }
    }
    const mysql = text.match(/^((?:Error 1050(?: \(42S01\))?: )?Table )'([^']+)' already exists$/)
    if (mysql && (table || view) && mysql[2] === target) {
      return { parts: [mysql[1], 'already exists'], label: `目标${relation}已存在` }
    }
    const duplicate = text.match(/^((?:Error 1061(?: \(42000\))?: )?Duplicate key name )'([^']+)'$/)
    if (duplicate && index && duplicate[2] === target) {
      return { parts: [duplicate[1], ''], label: '目标索引重名' }
    }
  }
  if (table || data) {
    const tableError = text.match(/^(源表|目标表) (.+) (不存在|已存在(?:，未启用覆盖重建)?)$/)
    if (tableError && tableError[2] === (tableError[1] === '源表' ? source : item.target_table || target)) {
      return { parts: [tableError[1], tableError[3]], label: tableError[1] + tableError[3] }
    }
  }
  if (data && source && text.startsWith(`表 ${source} `)) {
    const rest = text.slice(source.length + 3)
    if (/^第 \d+ [页批](?:读取|写入)失败: /.test(rest)) {
      return { parts: ['表', rest], label: rest }
    }
  }
}

export function groupFailures(entries: readonly FailureEntry[], query = '', category = '') {
  const groups = new Map<string, FailureGroup>()
  const records: FailureRecord[] = []
  const missing: Extract<FailureEntry, { missing: number }>[] = []
  const search = query.trim().toLowerCase()
  for (const entry of entries) {
    if (category && entry.category !== category) continue
    if ('missing' in entry) {
      // The quantity is known, but there is no name or error to search.
      missing.push(entry)
      continue
    }
    const { item, stageLabel } = entry
    const error = item.error || ''
    const driver = item.driver_error
    const message = driver?.message || ''
    const diagnostic = [driver?.code, driver?.sql_state, driver?.column, driver?.detail, driver?.context, driver?.hint]
    const outer = knownMessage(entry, error)
    const inner = message === error ? outer : knownMessage(entry, message)
    const raw = error || message
    const reason = /^(?:pq: )?ud_recyclebin does not support DROP CASCADE$/.test(raw)
      ? 'ud_recyclebin 不支持 DROP CASCADE'
      : outer?.label || error || inner?.label || message || '未记录报错'
    if (search && ![
      entry.name, entry.category, stageLabel, item.name, item.source_name, item.target_name, item.table,
      item.target_table, item.target_schema, reason, error, message, ...diagnostic,
    ].some(value => value?.toLowerCase().includes(search))) continue

    const identity = JSON.stringify([
      entry.kind, entry.category, item.object_kind, item.stage, stageLabel, item.failed_page,
      outer?.parts ?? error, inner?.parts ?? message, ...diagnostic,
    ])
    let group = groups.get(identity)
    if (!group) {
      group = { key: entry.key, reason, category: entry.category, stageLabel, entries: [] }
      groups.set(identity, group)
    }
    group.entries.push(entry)
    records.push(entry)
  }
  return { groups: [...groups.values()].sort((a, b) => b.entries.length - a.entries.length), records, missing }
}
