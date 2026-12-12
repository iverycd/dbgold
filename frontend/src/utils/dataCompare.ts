import type { CompareConfig, CompareMapping, CompareTable } from '@/api/dataCompare'
import type { QueryColumn } from '@/api/query'

export const compareBadge = (status: string) => {
  if (status === 'passed') return { label: '一致', color: 'green', key: 'passed' }
  if (status === 'mismatch') return { label: '有差异', color: 'orange', key: 'mismatch' }
  return { label: status === 'cancelled' ? '已取消' : '无法比对', color: 'red', key: 'incomplete' }
}

export const compareTime = (ms: number) => {
  if (ms < 1000) return ms + ' ms'
  if (ms < 60000) return (ms / 1000).toFixed(2) + ' 秒'
  return Math.floor(ms / 60000) + ' 分 ' + Math.floor(ms % 60000 / 1000) + ' 秒'
}

export function filterComparisons(rows: CompareTable[], query: string, status: string) {
  const term = query.trim().toLowerCase()
  return rows.filter(r => (status === 'all' || compareBadge(r.status).key === status)
    && (!term || [r.source_table, r.target_table].some(name => name.toLowerCase().includes(term))))
}

export function inCompareScope(form: CompareConfig) {
  const names = new Set(form.tables)
  const excluded = new Set(form.excluded_tables)
  return (name: string) => !excluded.has(name) && (form.use_patterns || form.scope === 'all'
    || (form.scope === 'include') === names.has(name))
}

export function compareRequest(form: CompareConfig): CompareConfig {
  const selected = inCompareScope(form)
  const mappings = form.mappings.filter(m => selected(m.source_table))
  return {
    ...form,
    tables: form.scope === 'all' ? [] : form.tables,
    mappings: form.mode === 'content' ? mappings : mappings.map(({ source_table, target_table, partitions }) =>
      ({ source_table, target_table, partitions })),
  }
}

export function mappingIssue(map: CompareMapping, left: QueryColumn[], right: QueryColumn[]) {
  const source = new Set(left.map(c => c.name))
  const target = new Set(right.map(c => c.name))
  if (!source.size || !target.size) return '未读取到两端字段，请检查表名和访问权限'
  for (const name of map.ignore_source || []) {
    if (!source.delete(name) || left.some(c => c.name === name && c.primary_key)) return '请检查忽略的源列，主键列不能忽略'
  }
  for (const name of map.ignore_target || []) {
    if (!target.delete(name) || right.some(c => c.name === name && c.primary_key)) return '请检查忽略的目标列，主键列不能忽略'
  }
  if (!source.size) return '至少保留一个比对字段'
  for (const name of source) {
    const dest = map.columns && Object.prototype.hasOwnProperty.call(map.columns, name) ? map.columns[name] : name
    if (!target.delete(dest)) return '目标列「' + dest + '」不存在、被忽略或重复使用'
  }
  if (target.size) return '请映射或明确忽略目标列「' + Array.from(target).join('、') + '」'
  return ''
}
