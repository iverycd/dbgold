import api from './index'

export type AnalysisKind = 'data-compare' | 'assessment' | 'schema-compare'
export interface AnalysisJob<R = unknown, C = unknown> {
  job_id: string
  kind: AnalysisKind
  owner_id: number
  parent_id: string
  source_name: string
  target_name: string
  source_type: string
  target_type: string
  status: 'running' | 'done' | 'failed' | 'cancelled' | 'interrupted'
  stage: string
  done: number
  total: number
  outcome: string
  summary: string
  created_at: string
  finished_at?: string
  config: C
  report?: R
}
const jobs = (kind: AnalysisKind) => kind === 'schema-compare' ? '/schema/compare/jobs' : `/${kind}/jobs`
const path = (kind: AnalysisKind, id: string) => `${jobs(kind)}/${encodeURIComponent(id)}`
export function getAnalysisJob<R, C>(kind: AnalysisKind, id: string, options?: { forMigration: boolean }) {
  return api.get<AnalysisJob<R, C>>(path(kind, id), kind === 'schema-compare' ? { timeout: 120_000 } : options?.forMigration ? { params: { for_migration: true } } : undefined)
}
export type AnalysisRow = Omit<AnalysisJob, 'config' | 'report'>
export const listAnalyses = (kind: AnalysisKind, params: {page: number; page_size: number; status?: string; keyword?: string}) =>
  api.get<{items: AnalysisRow[]; total: number}>(jobs(kind), { params })
export const startAnalysis = (kind: AnalysisKind, config: unknown) =>
  api.post<{job_id: string}>(jobs(kind), config)
export const cancelAnalysis = (kind: AnalysisKind, id: string) => api.post(path(kind, id) + '/cancel')
export const recheckAnalysis = (kind: AnalysisKind, id: string) =>
  api.post<{job_id: string}>(path(kind, id) + '/recheck')
export async function downloadAnalysis(kind: AnalysisKind, id: string) {
  const { data } = await api.get<Blob>(path(kind, id) + '/export', { responseType: 'blob', timeout: 120000 })
  saveAnalysisWorkbook(data, `${kind === 'assessment' ? '兼容性评估' : '数据比对'}-${id}.xlsx`)
}

export function saveAnalysisWorkbook(data: Blob, filename: string) {
  const link = document.createElement('a')
  link.href = URL.createObjectURL(data)
  link.download = filename
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(link.href), 10000)
}
