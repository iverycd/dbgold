import api from './index'
import { saveAnalysisWorkbook } from './analysis'
import type { CharLengthOptions, MigrationScope, MongoWriteMode } from './migration'

export interface AssessmentConfig extends CharLengthOptions {
  scope?: MigrationScope
  src_conn_id: number
  dst_conn_id: number
  src_database: string
  target_schema: string
  source_catalog: string
  target_catalog: string
  migrate_mode: 'all' | 'include' | 'exclude'
  table_filter: string
  migrate_content: 'both' | 'schema_only' | 'data_only'
  lower_case_names: boolean
  char_in_length: boolean
  use_nvarchar2: boolean
  distributed: boolean
  change_owner?: boolean
  migrate_triggers?: boolean
  migrate_routines?: boolean
  overwrite_existing: boolean
  mongo_write_mode?: MongoWriteMode
  view_names?: string[]
  scan_special_values?: boolean
}
export type AssessmentStatus = 'passed' | 'blocked' | 'warning' | 'unchecked'
export interface AssessmentDetail {
  rule_id?: string
  status: AssessmentStatus
  reason: string
  suggestion?: string
  source_type?: string
  target_type?: string
  template_id?: 'widen_text_v1' | 'widen_numeric_v1'
}
export interface AssessmentFinding {
  group: string
  kind: string
  name: string
  table?: string
  column?: string
  target?: string
  status: AssessmentStatus
  reason: string
  suggestion?: string
  rule_id?: string
  impact?: 'task' | 'table' | 'object'
  details?: AssessmentDetail[]
}
export interface AssessmentReport {
  report_version?: number
  scope?: { source_schema: string; target_schema: string; mode: AssessmentConfig['migrate_mode']; content: AssessmentConfig['migrate_content'] }
  table_summary?: { total: number; affected: number; blocked: number }
  task_impact?: 'blocked' | 'no_match' | 'all_blocked' | 'partial' | 'unknown' | 'clear'
  coverage?: Array<{ kind: string; status: string; reason: string }>
  evidence?: Array<Pick<AssessmentFinding, 'rule_id' | 'kind' | 'status' | 'table' | 'column' | 'target'> & {
    rule_version?: number
    name?: string
    target_table?: string
    reason?: string
    columns?: string[]
  }>
  counts: Record<AssessmentStatus | 'total', number>
  items: AssessmentFinding[]
  notes: string[]
}

export type AssessmentBase = 'previous' | 'first'
export type AssessmentChange = 'added' | 'persistent' | 'resolved' | 'unverified' | 'unclassified'
export interface AssessmentDifference extends Pick<AssessmentFinding, 'kind' | 'name' | 'table' | 'column' | 'target' | 'rule_id' | 'reason'> {
  change: AssessmentChange
  before?: string
  after?: string
}
export interface AssessmentComparison {
  base: AssessmentBase
  current: { job_id: string; created_at: string }
  baseline?: { job_id: string; created_at: string }
  first_available: boolean
  previous_available: boolean
  message?: string
  counts: Record<AssessmentChange, number>
  items: AssessmentDifference[]
}
export type AssessmentExport =
  | { mode: 'filtered'; status?: AssessmentStatus; kind?: string; keyword?: string }
  | { mode: 'comparison'; base: AssessmentBase }

const jobPath = (id: string) => '/assessment/jobs/' + encodeURIComponent(id)
export function getAssessmentComparison(id: string, base: AssessmentBase, signal: AbortSignal) {
  return api.get<AssessmentComparison>(jobPath(id) + '/comparison', { params: { base }, signal })
}

export async function downloadAssessmentExport(id: string, options: AssessmentExport, signal: AbortSignal) {
  const title = options.mode === 'filtered' ? '筛选结果' : options.base === 'first' ? '与首次评估对比' : '与上次评估对比'
  try {
    const { data } = await api.post<Blob>(jobPath(id) + '/export', options, {
      responseType: 'blob', timeout: 120_000, signal,
    })
    if (!signal.aborted) saveAnalysisWorkbook(data, `兼容性评估-${title}-${id}.xlsx`)
  } catch (error: any) {
    // Axios also returns a Blob for JSON error responses to workbook downloads.
    let body = error.response?.data
    if (body instanceof Blob) {
      try { body = JSON.parse(await body.text()) } catch { body = null }
    }
    throw new Error(body?.error || '导出失败，请重试')
  }
}
