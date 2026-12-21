import type { CharLengthOptions, MongoWriteMode } from './migration'

export interface AssessmentConfig extends CharLengthOptions {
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
}
export interface AssessmentReport {
  counts: Record<AssessmentStatus | 'total', number>
  items: AssessmentFinding[]
  notes: string[]
}
