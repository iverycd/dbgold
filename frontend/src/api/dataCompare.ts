import api from './index'
import type { DataValidationTable } from './migration'
import type { QueryContext } from './query'

export interface CompareEndpoint extends QueryContext {
  fingerprint?: string
}

export interface CompareMapping {
  source_table: string
  target_table: string
  columns?: Record<string, string>
  ignore_source?: string[]
  ignore_target?: string[]
  partitions?: { source_schema?: string; source_name: string; target_schema?: string; target_name: string; target_ordinal?: number }[]
}

export interface CompareConfig {
  source: CompareEndpoint
  target: CompareEndpoint
  mode: 'count' | 'content'
  scope: 'all' | 'include' | 'exclude'
  tables: string[]
  excluded_tables?: string[]
  use_patterns?: boolean
  mappings: CompareMapping[]
  migration_id?: string
}

export interface CompareTable extends DataValidationTable {
  columns?: Record<string, string>
  ignore_source?: string[]
  ignore_target?: string[]
  primary_key?: string[]
  duration_ms: number
  leaves?: { source: string; target: string; source_rows: number; target_rows: number }[]
}

export interface CompareReport {
  total: number
  passed: number
  mismatch: number
  incomplete: number
  duration_ms: number
  tables: CompareTable[]
}

export const compareFromMigration = (id: string) =>
  api.get<CompareConfig>('/data-compare/from-migration/' + encodeURIComponent(id))

export const listCompareTables = ({ connection_id, catalog, namespace }: CompareEndpoint) =>
  api.get<string[]>('/data-compare/tables', { params: { connection_id, catalog, namespace } })
