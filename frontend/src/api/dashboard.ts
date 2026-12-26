import api from './index'

export type TrendRange = '1m' | '5m' | '1h' | '24h' | '7d' | '30d'
export type JobKind = 'data' | 'incremental' | 'assessment' | 'data-compare' | 'schema-compare'

export interface DashboardTask {
  job_id: string
  kind: JobKind
  source_type: string
  target_type: string
  status: string
  stage: string
  outcome?: string
  created_at: string
  batch_id?: string
  done: number
  total: number
  current_table?: string
  rows: number | null
  bytes: number | null
  total_rows: number
  lag_seconds: number | null
  rows_per_sec: number | null
  bytes_per_sec: number | null
  remaining_seconds: number | null
}

export interface DashboardTableCopy {
  copy_id: string
  job_id: string
  kind: JobKind
  table: string
  duration_ms: number
  rows: number | null
  bytes: number | null
}

export interface Dashboard {
  global: boolean
  at: string
  today: number
  today_statuses: Record<string, number>
  targets: Record<string, number>
  active: DashboardTask[]
  attention: DashboardTask[]
  batches: {batch_id: string; job_id: string; total: number; done: number; failed: number; status: string}[]
  slow: DashboardTableCopy[]
  largest: DashboardTableCopy[]
  most_rows: DashboardTableCopy[]
  rows: number
  bytes: number
  has_metrics: boolean
}

export interface TrendPoint {
  bucket: number
  rows: number
  bytes: number
  lag_seconds: number | null
}
export interface Trends {from: number; to: number; step: number; points: TrendPoint[]; task: { rows: number; bytes: number } | null}
export const getDashboard = (signal: AbortSignal) => api.get<Dashboard>('/migration/dashboard', {signal})
export const getTrends = (range: TrendRange, jobID: string, signal: AbortSignal) =>
  api.get<Trends>('/migration/dashboard/trends', { params: { range, job_id: jobID || undefined }, signal })
