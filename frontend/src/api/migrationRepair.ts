import api from './index'
import type { MigrationDriverError } from './migration'

export interface RepairUnit {
  id: string
  sql: string
  original_sql: string
  status: string
  error?: string
  driver_error?: MigrationDriverError
  selected: boolean
  destructive: boolean
}
export interface RepairColumn {
  Name: string
  DataType: string
  FormattedType?: string
  IsNullable: boolean
  Default?: string | null
  Extra?: string
  Generated?: string
  Identity?: string
}
export interface RepairVerification { status: string; message: string }
export interface ManualVerification { confirmed_by: number; confirmed_at: string; evidence: string; fingerprint: string }
export type TableTypeOperation = 'create' | 'alter'
interface TableAlterPlan {
  column_types: Record<string, string>
  binding_version?: number
  object_version?: number
  status: 'draft' | 'running' | 'failed' | 'unknown' | 'succeeded'
  error?: string
  units?: RepairUnit[]
}
export interface RepairObject {
  native_mysql?: { source_uuid: string; target_uuid: string; source_schema: string }
  native_mysql_fingerprint?: string
  pg_family?: boolean
  pg_family_fingerprint?: string
  manual_sql?: boolean
  table_type_editable?: boolean
  table_type_blocker?: string
  table_type_plan?: { column_types: Record<string, string>; binding_version?: number }
  table_type_manual_draft?: { units: RepairUnit[]; column_mapping?: Record<string, string> }
  table_alter_editable?: boolean
  table_alter_blocker?: string
  table_alter_plan?: TableAlterPlan
  applied_target_column_types?: Record<string, string>
  partition_plan?: object
  xugu_manual_ddl_editable?: boolean
  manual_trigger?: { sql: string; function_sql?: string; revision: number; [key: string]: unknown }
  manual_trigger_editable?: boolean
  native?: { id: string; kind: string; name: string; schema: string; managed?: boolean; units: { sql: string; phase: string }[] }
  native_view_editable?: boolean
  native_view_draft?: { original: { units: { sql: string; phase: string }[] } }
  native_fingerprint?: string
  mysql_pg_trigger?: Record<string, unknown>
  mysql_dameng_trigger?: Record<string, unknown>
  verification?: RepairVerification
  manual_verification?: ManualVerification
  id: string
  kind: string
  name: string
  table?: string
  source_name?: string
  source_table?: string
  target_name: string
  schema: string
  ddl: string
  source_ddl?: string
  diagnostic_only?: boolean
  suggested_ddl?: string
  error?: string
  original_error?: string
  original_driver_error?: MigrationDriverError
  status: string
  original_status?: string
  units: RepairUnit[]
  dependencies: string[]
  column_mapping?: Record<string, string>
  columns?: RepairColumn[]
  source_columns?: RepairColumn[]
  sequence?: { Native?: { Name?: string }; Unsupported?: string; FailureStage?: string }
  index?: { IsPrimary: boolean; IsUnique: boolean; gaussdb?: Record<string, unknown> }
  foreign_key?: { TableName: string; Columns: string[]; RefSchema: string; RefTable: string; RefColumns: string[] }
  legacy: boolean
  requires_review: boolean
  data_status?: string
}
export interface RepairRecord { object: RepairObject; version: number }
export interface SequenceRepairPlan extends RepairRecord { has_changes: boolean; message: string }
export interface TriggerRepairPlan extends RepairRecord { binding_version: number; plan_hash: string; message: string }
export interface TableTypeColumn {
  source_name: string
  source_type: string
  target_name: string
  target_type: string
}
export interface TableTypeRepairPlan {
  version: number
  operation?: TableTypeOperation
  columns: TableTypeColumn[]
  units: RepairUnit[]
  fingerprint?: string
  blocker?: string
}
export interface RepairBinding {
  version?: number
  src_conn_id: number
  dst_conn_id: number
  source_database: string
  source_schema: string
  target_schema: string
  configured: boolean
  legacy: boolean
}
export interface RepairList { objects: RepairRecord[]; binding: RepairBinding; running_attempt_id?: string }
export interface RecoveryResult { status: string; committed_rows: number; source_rows: number; target_rows: number; error?: string; driver_error?: MigrationDriverError }
export interface RepairAttempt {
  id: string
  job_id: string
  object_id: string
  kind: 'ddl' | 'table_type_alter' | 'recovery' | 'verification' | 'manual_verification'
  owner_id?: number
  status: string
  units: RepairUnit[]
  result?: RecoveryResult
  verification?: { status: string; message: string }
  error?: string
  driver_error?: MigrationDriverError
  created_at: string
  finished_at?: string
}
export interface RecoveryPreview {
  object_id: string
  source_table: string
  target_table: string
  qualified_target: string
  source_rows: number
  target_rows: number
  column_mapping: Record<string, string>
  source_columns: RepairColumn[]
  target_columns: RepairColumn[]
  related: RepairObject[]
  data_required: boolean
  fingerprint: string
  warnings: string[]
}
export interface RecoveryPlan { token: string; preview: RecoveryPreview }
export interface RepairConfig {
  MigrateTriggers?: boolean
  Content: string
  PageSize: number
  LowerCaseNames: boolean
  CharInLength: boolean
  UseNvarchar2: boolean
  Distributed: boolean
  ChangeOwner: boolean
  TargetSchema: string
  Objects: string[]
}
export interface BindingRequest {
  src_conn_id: number
  dst_conn_id: number
  source_database?: string
  source_schema?: string
  config?: RepairConfig
}
const base = (job: string) => `/migration/data-migrate/${encodeURIComponent(job)}`
const objectURL = (job: string, object: string) => `${base(job)}/repairs/${encodeURIComponent(object)}`
export const listRepairs = (job: string) => api.get<RepairList>(`${base(job)}/repairs`)
export const bindRepairConnections = (job: string, data: BindingRequest) => api.put(`${base(job)}/repairs/binding`, data)
type RepairDraft = {
  version: number
  column_mapping?: Record<string, string>
  reviewed?: boolean
} & ({
  units: RepairUnit[]
  sequence_plan?: boolean
  index_plan?: boolean
  mode?: 'manual_sql' | 'manual_trigger' | 'native_view'
} | {
  mode: 'table_types'
  operation?: TableTypeOperation
  column_types: Record<string, string>
  plan_fingerprint: string
})
// Building an executable plan rechecks database metadata. Leave time for the
// server's 25-second ALTER and two-minute CREATE budgets to report a cause.
const tableTypePlanTimeout = (operation?: TableTypeOperation) => operation === 'alter' ? 40_000 : 135_000
export const saveRepairDraft = (job: string, object: string, data: RepairDraft) => data.mode === 'table_types'
  ? api.put<RepairRecord>(objectURL(job, object), data, { timeout: tableTypePlanTimeout(data.operation) })
  : api.put<RepairRecord>(objectURL(job, object), data)
export const previewTableTypeRepairPlan = (job: string, object: string, data: { version: number; operation?: TableTypeOperation; column_mapping?: Record<string, string>; column_types?: Record<string, string> }) =>
  api.post<TableTypeRepairPlan>(`${objectURL(job, object)}/table-type-plan`, data, {
    timeout: Object.keys(data.column_types || {}).length ? tableTypePlanTimeout(data.operation) : 35_000,
  })
export const refreshIndexRepairPlan = (job: string, object: string, data: { version: number }) => api.post<SequenceRepairPlan>(`${objectURL(job, object)}/index-plan`, data)
export const refreshSequenceRepairPlan = (job: string, object: string, data: { version: number }) => api.post<SequenceRepairPlan>(`${objectURL(job, object)}/sequence-plan`, data)
export const previewTriggerRepairPlan = (job: string, object: string, data: { version: number }) => api.post<TriggerRepairPlan>(`${objectURL(job, object)}/trigger-plan`, data)
export const saveTriggerRepairPlan = (job: string, object: string, data: { version: number; binding_version: number; plan_hash: string; reviewed: true }) => api.put<RepairRecord>(`${objectURL(job, object)}/trigger-plan`, data)
export const executeRepair = (job: string, object: string, data: { version: number; request_id: string; confirmed: true; operation?: TableTypeOperation }) => api.post<RepairAttempt>(`${objectURL(job, object)}/execute`, data)
export const listRepairAttempts = (job: string) => api.get<{ items: RepairAttempt[] }>(`${base(job)}/repair-attempts`)
export const getRepairAttempt = (job: string, attempt: string) => api.get<RepairAttempt>(`${base(job)}/repair-attempts/${encodeURIComponent(attempt)}`)
export const cancelRepairAttempt = (job: string, attempt: string) => api.post(`${base(job)}/repair-attempts/${encodeURIComponent(attempt)}/cancel`)
export const previewRecovery = (job: string, object: string, data: { version: number; column_mapping?: Record<string, string>; related_object_ids?: string[] }) => api.post<RecoveryPlan>(`${objectURL(job, object)}/recovery-preview`, data)
export const startRecovery = (job: string, object: string, data: { token: string; request_id: string; confirmed: true; source_quiesced: boolean; target_quiesced: boolean; truncate: boolean; confirmation_text?: string }) => api.post<RepairAttempt>(`${objectURL(job, object)}/recover`, data)
