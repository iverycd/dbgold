import type { SchemaKey, SchemaComparisonRow, SchemaTableComparison } from '@/api/schema'
import { schemaTextDiff } from './schemaTextDiff'

type Part = { text: string, changed?: boolean }
type Line = { field: string, label: string, source: Part[], target: Part[], mappedFrom?: string }

const labels: Record<string, string> = {
  name: '名称', columns: '键列', descending: '排序方向', prefix_lengths: '前缀长度', method: '索引方法',
  ref_namespace: '引用范围', ref_table: '引用表', ref_columns: '引用列',
  on_delete: '删除规则', on_update: '更新规则', definition: '条件',
}
const hidden = '定义不可见'

function columns(key: SchemaKey, full = false) {
  return key.columns?.map((name, i) => {
    const prefix = key.prefix_lengths?.[i]
    const direction = key.descending?.[i] ? ' DESC' : full && key.descending?.[i] === false ? ' ASC' : ''
    return (name || hidden) + (prefix ? '(' + prefix + ')' : '') + direction
  }).join(', ')
}

export function schemaKeyDefinition(key: SchemaKey): string {
  if (key.definition) {
    if (key.kind === 'check' && !/^\s*(CHECK|EXCLUDE)\b/i.test(key.definition)) return 'CHECK (' + key.definition + ')'
    return key.definition
  }
  if (key.kind === 'check') return hidden
  const list = key.columns?.length ? '(' + columns(key, true) + ')' : hidden
  if (key.kind === 'foreign') {
    const table = [key.ref_namespace, key.ref_table || hidden].filter(Boolean).join('.')
    const refs = key.ref_columns?.map(name => name || hidden).join(', ') || hidden
    return list + ' REFERENCES ' + table + '(' + refs + ')' +
      (key.on_delete ? ' ON DELETE ' + key.on_delete : '') + (key.on_update ? ' ON UPDATE ' + key.on_update : '')
  }
  const kind = key.kind === 'primary' ? 'PRIMARY KEY ' : key.kind === 'unique' ? 'UNIQUE ' : ''
  return kind + list + (key.method ? ' USING ' + key.method.toUpperCase() : '')
}

function summary(key?: SchemaKey): Part[] {
  if (!key) return []
  const text = key.kind === 'check' ? key.definition : columns(key) || key.definition
  return [{ text: text || hidden }]
}

function value(key: SchemaKey, field: string, i: number) {
  switch (field) {
    case 'columns':
    case 'ref_columns': return key[field]?.[i] ?? '无此列'
    case 'descending': return key.descending?.[i] ? 'DESC' : 'ASC'
    case 'prefix_lengths': return String(key.prefix_lengths?.[i] || '全长')
    case 'method': return key.method?.toUpperCase() || 'BTREE'
    case 'on_delete':
    case 'on_update': return key[field] || 'NO ACTION'
    case 'definition': return key.definition || hidden
    default: return String(key[field as keyof SchemaKey] || '无')
  }
}

// The planner compares projected names and only checks direction and prefix on shared positions.
function positions(left: SchemaKey, right: SchemaKey, field: string, matches: SchemaTableComparison['columns']) {
  const list = field === 'ref_columns' ? 'ref_columns' : 'columns'
  const size = field === list ? Math.max : Math.min
  const count = size(left[list]?.length ?? 0, right[list]?.length ?? 0)
  const changed: number[] = []
  for (let i = 0; i < count; i++) {
    const a = value(left, field, i)
    const b = value(right, field, i)
    if (a === b) continue
    // A composite index can include a case-only spelling the planner already matched.
    if (field === 'columns' && a.toLowerCase() === b.toLowerCase() &&
      matches.some(row => (row.expected ?? row.source)?.name === a && row.target?.name === b)) continue
    changed.push(i)
  }
  return changed
}

function parts(key: SchemaKey, field: string, indices: number[]): Part[] {
  const result: Part[] = []
  for (const i of indices) {
    if (result.length) result.push({ text: ', ' })
    const text = value(key, field, i) || hidden
    if (field === 'descending' || field === 'prefix_lengths') {
      const name = key.columns?.[i] || hidden
      const prefix = field === 'prefix_lengths' && key.prefix_lengths?.[i]
      result.push({ text: name + (prefix ? '(' : ' ') }, { text, changed: true })
      if (prefix) result.push({ text: ')' })
    } else {
      result.push({ text, changed: true })
    }
  }
  return result
}

export function schemaKeyLines(row: SchemaComparisonRow<SchemaKey>, matches: SchemaTableComparison['columns']): Line[] {
  const { source, expected, target, changed_fields = [] } = row
  if (!source || !target || !changed_fields.length) {
    const field = row.kind === 'check' ? 'definition' : 'columns'
    return [{ field, label: row.status === 'different' ? '定义不同' : '', source: summary(source), target: summary(target) }]
  }

  return [...new Set(changed_fields)].map(field => {
    const indexed = ['columns', 'ref_columns', 'descending', 'prefix_lengths'].includes(field)
    const indices = indexed ? positions(expected ?? source, target, field, matches) : [0]
    let label = (labels[field] || field) + '不同'
    if (indexed && indices.length) {
      const location = '第 ' + indices.map(i => i + 1).join('、') + ' 列'
      if (field === 'columns') label = location + '不同'
      else if (field === 'ref_columns') label = '引用' + location + '不同'
      else if (indices.length > 1 || changed_fields.length > 1) label = location + label
    }
    if (!indices.length) {
      return { field, label, source: [{ text: schemaKeyDefinition(source) }], target: [{ text: schemaKeyDefinition(target) }] }
    }
    // Show the projection only if otherwise the user would see the same value on both sides.
    const mapped = expected && indices.some(i => value(source, field, i) !== value(expected, field, i) &&
      (!source[field as keyof SchemaKey] || value(source, field, i) === value(target, field, i)))
    const left = mapped ? expected : source
    const mappedFrom = mapped ? parts(source, field, indices).map(p => p.text).join('') : undefined
    const diff = field === 'definition'
      ? schemaTextDiff(value(left, field, 0), value(target, field, 0), field)
      : { source: parts(left, field, indices), target: parts(target, field, indices) }
    return { field, label, mappedFrom, ...diff }
  })
}
