import type { IncrementalJob } from '@/api/migration'

export const incrementalStatusLabels: Record<string, string> = {
  initializing: '初始化',
  snapshot: '全量快照',
  catching_up: '追赶',
  running: '运行中',
  reconnecting: '重连中',
  pausing: '暂停中',
  paused_manual: '已暂停',
  paused_restart: '重启后暂停',
  paused_ddl: 'DDL 暂停',
  paused_row_conflict: '行冲突暂停',
  paused_bootstrap_review: '全量待确认',
  cutting_over: '追赶切换边界',
  validating: '最终校验',
  ready_to_cutover: '可完成切换',
  ready_with_warnings: '带风险待确认',
  cutover_blocked: '切换受阻',
  stopped: '已完成',
  aborted: '已放弃',
  failed: '失败',
}

export const bootstrapStageLabels: Record<string, string> = {
  schema: '建表',
  data: '数据复制',
  row_count: '行数校验',
  cdc_compatibility: 'CDC 兼容性',
  target_missing: '目标表缺失',
  objects: '对象创建',
  validation: '校验',
}

export const incrementalStatusText = (status: string) => incrementalStatusLabels[status] || status
export const bootstrapStageText = (stage: string) => bootstrapStageLabels[stage] || stage

export function incrementalStatusColor(status: string) {
  if (['running', 'ready_to_cutover', 'stopped'].includes(status)) return 'green'
  if (['failed', 'cutover_blocked'].includes(status)) return 'red'
  if (status.startsWith('paused') || status === 'ready_with_warnings') return 'orange'
  if (status === 'aborted') return 'orangered'
  return 'blue'
}

export function pausable(job: IncrementalJob) {
  return ['catching_up', 'running', 'reconnecting'].includes(job.status)
}

export function unsafeBootstrap(job: IncrementalJob) {
  return job.start_mode === 'full_then_cdc' && !job.bootstrap_completed && ['paused_restart', 'failed'].includes(job.status)
}

export function legacyIncrementalSchema(job: IncrementalJob) {
  return job.source_schema_version !== 1
}

export function resumable(job: IncrementalJob) {
  return job.bootstrap_state !== 'history_failed' && !legacyIncrementalSchema(job) && ['paused_manual', 'paused_restart', 'failed', 'paused_row_conflict'].includes(job.status) && job.locator_strategy_version === 1
}

export function preparable(status: string) {
  return ['running', 'catching_up'].includes(status)
}

export function cancelable(status: string) {
  return ['cutting_over', 'validating', 'ready_to_cutover', 'ready_with_warnings', 'cutover_blocked'].includes(status)
}

export function completable(job: IncrementalJob) {
  return ['ready_to_cutover', 'ready_with_warnings'].includes(job.status) && job.validation_state === 'passed'
    && (job.content_validation_state === 'passed' || cutoverContentNeedsAcknowledgment(job))
}

export function cutoverContentNeedsAcknowledgment(job: IncrementalJob) {
  return job.content_validation_state === 'needs_acknowledgment'
}

export function cutoverHasWarnings(job: IncrementalJob) {
  return job.skipped_count > 0 || job.warning_count > 0 || job.excluded_table_count > 0
}

export function abortable(status: string) {
  return !['validating', 'stopped', 'aborted'].includes(status)
}

export function bootstrapLogPolling(job: IncrementalJob) {
  return ['initializing', 'snapshot', 'paused_bootstrap_review', 'running', 'catching_up', 'reconnecting'].includes(job.status)
}

export function positionText(file: string, position: number, gtid: string) {
  const filePosition = file ? `${file}:${position || 0}` : '—'
  if (!gtid) return filePosition
  return file ? `${filePosition} · GTID ${gtid}` : `GTID ${gtid}`
}

export function connectionEndpoint(conn: { host: string; port: number }) {
  const host = conn.host.includes(':') && !conn.host.startsWith('[') ? `[${conn.host}]` : conn.host
  return `${host}:${conn.port}`
}

export const formatIncrementalDate = (value?: string) => value ? new Date(value).toLocaleString('zh-CN') : '—'

export function syncProgress(job: IncrementalJob, now = Date.now()) {
  if (job.phase === 'checking_history') return '核验历史日志'
  if (job.status === 'reconnecting') return '正在重连'
  if (!['running', 'catching_up'].includes(job.status)) return incrementalStatusText(job.status)
  const probe = Date.parse(job.last_probe_at || '')
  if (!Number.isFinite(probe) || now - probe > 15000) return '同步进度未知'
  if (job.caught_up) return '已追平'
  return job.lag_seconds > 0 ? `约落后 ${job.lag_seconds} 秒` : '正在追赶'
}

export function confirmCutoverText(job: IncrementalJob) {
  const scope = job.cutover_scope === 'tables' ? '有效表及关联写入' : '源 MySQL 实例'
  const warnings = cutoverHasWarnings(job) ? `已核对同步警告及 ${job.excluded_table_count} 张排除表。` : ''
  return `${warnings}请确认${scope}与目标表仍停写，直至流量切换完成。`
}

export function cutoverDependencyText(raw?: string) {
  if (!raw) return '未记录'
  try {
    const list = JSON.parse(raw)
    if (list === null) return '无'
    if (Array.isArray(list) && list.every(name => typeof name === 'string')) return list.join('、') || '无'
  } catch {
    // Older or incomplete records must not be shown as an empty scope.
  }
  return '无法读取，请重新核对停写范围'
}
