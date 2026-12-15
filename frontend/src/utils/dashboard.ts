import type { DashboardTask, JobKind, Trends } from '@/api/dashboard'
import { getDbTypeLabel } from '@/utils/dbType'
import { isMigrationWarning, migrationWarningLabel } from '@/utils/migrationReport'

const stages: Record<string, string> = {
  preflight: '预检', schema: '创建结构', data: '复制数据', objects: '关联对象', validation: '校验',
  validating: '最终校验', snapshot: '全量快照', initializing: '初始化', catching_up: '增量追赶',
  running: '运行中', cutting_over: '切换中', reconnecting: '重连中', pausing: '暂停中', paused: '已暂停',
  paused_manual: '手动暂停', paused_ddl: 'DDL 待处理', paused_bootstrap_review: '初始化待复核',
  paused_restart: '重启暂停', paused_row_conflict: '数据冲突', cutover_blocked: '切换受阻',
  ready_to_cutover: '待切换', ready_with_warnings: '切换告警', failed: '执行失败', interrupted: '已中断',
  mismatch: '数据差异', incomplete: '未完整检查', blocked: '评估阻止', warning: '风险告警',
}
export const kindNames = { data: '迁移', incremental: '增量', 'data-compare': '比对', assessment: '评估' }
export function taskPath(t: {kind: JobKind; job_id: string}) {
  const prefix = t.kind === 'data' || t.kind === 'incremental' ? '/history/' : '/'
  return prefix + t.kind + '/' + encodeURIComponent(t.job_id)
}
export function taskStatus(t: DashboardTask, active = false) {
  if (active && (t.kind === 'assessment' || t.kind === 'data-compare')) return t.stage || '运行中'
  if (active) return stages[t.stage] || stages[t.status] || '运行中'
  if (t.kind === 'data' && isMigrationWarning(t)) return migrationWarningLabel
  return stages[t.status] || stages[t.outcome || ''] || '待处理'
}
export const routeName = (t: DashboardTask) =>
  (getDbTypeLabel(t.source_type) || '源库') + ' → ' + (getDbTypeLabel(t.target_type) || '目标库')
export function scaledBytes(value: number | null): string {
  if (value === null) return '—'
  const rank = Math.max(0, Math.min(5, Math.floor(Math.log10(value || 1) / 3)))
  return `${(value / 1000 ** rank).toLocaleString('zh-CN', { maximumFractionDigits: 2 })} ${['B','KB','MB','GB','TB','PB'][rank]}`
}
export function duration(seconds: number | null) {
  if (seconds === null) return '—'
  if (seconds < 1) return Math.round(seconds * 1000) + ' ms'
  if (seconds < 60) return Math.floor(seconds) + ' 秒'
  if (seconds < 3600) return Math.floor(seconds / 60) + ' 分 ' + Math.floor(seconds % 60) + ' 秒'
  return Math.floor(seconds / 3600) + ' 小时 ' + Math.floor(seconds % 3600 / 60) + ' 分'
}
export function progress(t: DashboardTask) {
  if (t.stage === 'data' && t.total_rows > 0 && t.rows !== null) {
    return { percent: Math.min(100, 100 * t.rows / t.total_rows), text: `${t.rows.toLocaleString()} / ${t.total_rows.toLocaleString()} 行` }
  }
  if (t.total > 0) return { percent: Math.min(100, 100 * t.done / t.total), text: `${t.done} / ${t.total}` }
  return undefined
}

export function chartSeries(data: Trends, metric: 'rows' | 'bytes' | 'lag_seconds') {
  return data.points.map(p => {
    // A running coarse bucket has not yet accumulated a full interval.
    const seconds = Math.min(data.step, Math.max(5, Math.floor((data.to - p.bucket) / 5) * 5 + 5))
    const value = metric === 'lag_seconds' ? p.lag_seconds : p[metric] / seconds / (metric === 'bytes' ? 1000000 : 1)
    return { t: p.bucket, value }
  })
}

export function chartPaths(series: ReturnType<typeof chartSeries>, data: Trends, max: number) {
  const segments: string[][] = []
  let prev = -Infinity
  for (const {t, value} of series) {
    if (value === null) continue
    if (t - prev > data.step) segments.push([])
    const x = Math.max(0, 1000 * (t - data.from) / (data.to - data.from))
    const y = 100 - 96 * value / max
    segments[segments.length - 1].push(`${x.toFixed(2)} ${y.toFixed(2)}`)
    prev = t
  }
  // A zero-length stroke with a round cap marks an isolated sample.
  return segments.map(points => ({
    d: 'M' + points.join(' L') + (points.length === 1 ? ' h0' : ''),
    isolated: points.length === 1,
  }))
}
