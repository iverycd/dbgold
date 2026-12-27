import type { SourceMetadataScope } from './connections'
import { isAxiosError, type AxiosResponse } from 'axios'
import api from './index'

// ===== 数据迁移 =====

export interface SupportedPair {
  supports_assessment?: boolean
  supports_check_constraints?: boolean
  supports_full_schema?: boolean
  supports_triggers?: boolean
  supports_routines?: boolean
  supports_view_migration?: boolean
  source: string
  target: string
}

export interface PGMySQLNumericOverride {
  table: string
  column: string
  type: 'int' | 'bigint' | 'decimal'
  precision?: number
  scale?: number
}

export type MongoWriteMode = 'protect' | 'append' | 'overwrite'

export interface MongoTableResult {
  table: string
  collection: string
  status: 'ready' | 'blocked' | 'running' | 'done' | 'failed' | 'cancelled'
  error?: string
  warnings?: string[]
  primary_key?: string[]
  source_rows: number
  baseline: number
  committed: number
  added: number
  failed_batch?: number
  temporary_collection?: string
}

export interface MongoPreflight {
  ready: boolean
  error?: string
  write_mode: MongoWriteMode
  database: string
  tables: MongoTableResult[]
}

export interface CharLengthOptions {
  char_length_multiplier?: number
  scale_fixed_char?: boolean
}

export interface GBase8aDistribution {
  mode: 'random' | 'hash' | 'replicated'
  columns?: string[]
}

// Explicit scope is optional so direct migration and historical tasks keep their
// database-specific src_database / target_schema interpretation.
export interface MigrationScope {
  source_catalog: string
  target_catalog: string
  source_schema: string
  target_schema: string
  source_default_catalog: string
  target_default_catalog: string
  source_fingerprint?: string
  target_fingerprint?: string
}

export interface StartDataMigrationRequest extends CharLengthOptions {
  scope?: MigrationScope
  gbase8a_distributions?: Record<string, GBase8aDistribution>
  mongo_write_mode?: MongoWriteMode
  mongo_expected_target?: {
    host: string
    port: number
    database: string
    mongo_replica_set: string
    mongo_seeds: string
    mongo_tls: boolean
  }
  create_missing_only?: boolean
  pg_mysql_numeric_overrides?: PGMySQLNumericOverride[]
  overwrite_existing?: boolean
  restrict_table_drop?: boolean
  validate_data?: boolean
  migrate_triggers?: boolean
  migrate_routines?: boolean
  excluded_objects?: MigrationObjectRef[]
  src_conn_id: number
  dst_conn_id: number
  migrate_mode: 'all' | 'include' | 'exclude'
  table_filter?: string
  migrate_content?: 'both' | 'schema_only' | 'data_only'
  page_size?: number
  max_parallel?: number
  intra_table_parallel?: number
  mysql_read_strategy?: 'offset' | 'stream'
  oracle_read_strategy?: 'offset' | 'stream'
  dameng_write_strategy?: 'row' | 'batch'
  lower_case_names?: boolean
  char_in_length?: boolean
  use_nvarchar2?: boolean
  distributed?: boolean
  change_owner?: boolean
  src_database?: string
  target_schema?: string
  strip_view_schemas?: string
  src_max_open_conns?: number
  src_max_idle_conns?: number
  src_conn_max_lifetime?: number
  dst_max_open_conns?: number
  dst_max_idle_conns?: number
  dst_conn_max_lifetime?: number
}

export interface ConnSnapshot {
  id: number
  name: string
  host: string
  port: number
  database: string
  username: string
}

export interface DataMigrationJob extends CharLengthOptions {
  gbase8a_distributions?: Record<string, GBase8aDistribution>
  mysql_native?: boolean
  routine_names?: string[]
  overwrite_existing?: boolean
  restrict_table_drop?: boolean
  mongo_write_mode?: MongoWriteMode
  validate_data?: boolean
  migrate_triggers?: boolean
  migrate_routines?: boolean
  id: number
  job_id: string
  src_conn_id: number
  dst_conn_id: number
  src_db_type: string
  source_database?: string
  source_schema?: string
  dst_db_type: string
  batch_id?: string
  migrate_mode: string
  migrate_content?: 'both' | 'schema_only' | 'data_only'
  migrate_objects?: string
  table_filter: string
  page_size: number
  max_parallel: number
  intra_table_parallel?: number
  mysql_read_strategy?: '' | 'offset' | 'stream'
  oracle_read_strategy?: '' | 'offset' | 'stream'
  dameng_write_strategy?: '' | 'row' | 'batch'
  lower_case_names?: boolean
  char_in_length?: boolean
  use_nvarchar2?: boolean
  change_owner?: boolean
  status: 'running' | 'done' | 'failed' | 'cancelled'
  outcome?: 'warning'
  estimated_transfer_bytes?: number | null
  summary: string
  created_at: string
  finished_at?: string
  dst_schema?: string
  src_conn?: ConnSnapshot
  dst_conn?: ConnSnapshot
}

export interface PageResult<T> {
  items: T[]
  total: number
  page: number
  page_size: number
}

export interface TaskListQuery {
  page: number
  page_size: 20 | 50 | 100
  keyword?: string
  status?: string
}

export interface DataMigrationListQuery extends TaskListQuery {
  origin?: 'all' | 'single' | 'batch'
}

export const getSupportedPairs = () =>
  api.get<SupportedPair[]>('/migration/data-migrate/supported-pairs')

export const startDataMigration = (data: StartDataMigrationRequest) =>
  api.post<{ job_id: string }>('/migration/data-migrate', data)

export const cancelDataMigration = (jobID: string) =>
  api.post<void>(`/migration/data-migrate/${jobID}/cancel`)

export const listDataMigrationJobs = (params: DataMigrationListQuery) =>
  api.get<PageResult<DataMigrationJob>>('/migration/data-migrate/jobs', { params })

export const getDataMigrationJob = (jobID: string) =>
  api.get<DataMigrationJob>(`/migration/data-migrate/jobs/${jobID}`)

// createDataMigrateEventSource 创建 SSE 连接，返回 EventSource 实例
// token 通过 query string 传递，因为浏览器 EventSource 不支持自定义 header
export const createDataMigrateEventSource = (jobID: string): EventSource => {
  const token = localStorage.getItem('token') ?? ''
  return new EventSource(`/api/migration/data-migrate/stream?jobID=${jobID}&token=${encodeURIComponent(token)}`)
}

// ===== 迁移报告 =====

export interface MigrationDriverError {
  message: string
  code?: string
  sql_state?: string
  detail?: string
  context?: string
  hint?: string
  column?: string
}

export interface ObjectResult {
  object_kind?: string
  name: string
  source_name?: string
  target_name?: string
  target_table?: string
  target_schema?: string
  table?: string
  stage?: 'metadata' | 'preflight' | 'unsupported' | 'execute' | 'create' | 'compile' | 'validation' | 'dependency' | 'task'
  ddl: string
  source_ddl?: string
  error: string
  driver_error?: MigrationDriverError
  committed_rows?: number
  failed_page?: number
  suggested_ddl?: string
  suggestion?: string
  column_renames?: { source: string; target: string }[]
}

export interface CategoryReport {
  total: number
  total_unknown?: boolean
  success: number
  incomplete?: number
  failed: number
  items: ObjectResult[]
}

export interface TableRowCount {
  table: string
  src: number
  dst: number
  match: boolean
}

export interface MigrationDataIssue {
  table: string
  target_table?: string
  kind: 'copy_error' | 'row_count_mismatch' | 'row_count_error' | 'content_validation' | 'verification_error'
  message?: string
  driver_error?: MigrationDriverError
}

export interface CompatibilityFunctionResult extends ObjectResult {
  kind?: 'function' | 'procedure'
  stage?: 'create' | 'compile'
  signature?: string
  schema: string
  status: 'created' | 'reused' | 'failed'
  generator?: string
  definition_warning?: string
}
export interface CompatibilityExtensionResult {
  name: string
  schema: string
  status: 'installed' | 'reused' | 'failed' | 'rolled_back' | 'unknown'
  sql?: string
  error?: string
  driver_error?: MigrationDriverError
}
export interface CompatibilityFunctionsReport {
  total: number
  success: number
  failed: number
  created: number
  reused: number
  items: CompatibilityFunctionResult[]
  extensions?: CompatibilityExtensionResult[]
}

export interface TriggerAdaptationReport {
	mode?: 'mysql_auto_increment'
	items?: OracleMySQLAutoResult[]
  recorded: boolean
  total: number
  success: number
  failed: number
  blocked: number
  pending: number
  unknown: number
}

export interface OracleMySQLAutoResult {
  table: string
  column: string
  trigger: string
  sequence_owner: string
  sequence: string
  target_table: string
  target_column: string
  shared_sequence: boolean
  conversion_status: string
  calibration_status: string
  start?: string
  error?: string
}

export type DataValidationStatus = 'passed' | 'mismatch' | 'error' | 'unsupported' | 'cancelled' | 'incomplete'

export interface DataValidationValue {
  text: string
  null?: boolean
  truncated?: boolean
  length?: number
  sha256?: string
}

export interface DataValidationDifference {
  type: 'missing' | 'extra' | 'changed' | 'duplicate_key'
  key?: Record<string, DataValidationValue>
  fields?: { column: string; source?: DataValidationValue; target?: DataValidationValue }[]
  key_hash?: string
  row_hash?: string
  columns?: string[]
}

export interface DataValidationTable {
  source_table: string
  target_table: string
  status: DataValidationStatus
  source_rows: number
  target_rows: number
  missing_rows: number
  extra_rows: number
  changed_rows: number
  duplicate_keys: number
  samples?: DataValidationDifference[]
  error?: string
  note?: string
}

export interface DataValidationReport {
  status: DataValidationStatus
  tables: DataValidationTable[]
}

export interface MigrationReport {
  mongo_preflight?: MongoPreflight
  data_issues?: MigrationDataIssue[]
  partition_migration?: PartitionPreflight
  xugu_trim_trailing_spaces?: boolean
  native_schema?: { preflight?: DamengNativePreflight; categories: (CategoryReport & { kind: string; label: string })[]; verification: DamengNativeIssue[]; inventory: DamengNativeObject[] }
  dataValidation?: DataValidationReport
  trigger_migration_enabled?: boolean
  trigger_adaptation?: TriggerAdaptationReport
 compatibility_functions?: CompatibilityFunctionsReport
	 auto_repairs?: AutoRepair[]
	 warnings?: { table: string; column: string; reason: string; count: number; source_ddl?: string }[]
  preflight?: PGMySQLPreflight
  pg_oracle_preflight?: PGOraclePreflight
  pg_family_preflight?: PGFamilyPreflight
  functions?: CategoryReport
  procedures?: CategoryReport
  cross_preflight?: CrossPreflight
  tables: CategoryReport
  data: CategoryReport
  primaryKeys: CategoryReport
  views: CategoryReport
  indexes: CategoryReport
  constraints: CategoryReport
  sequences: CategoryReport
  comments: CategoryReport
  triggers: CategoryReport
  rowCounts: TableRowCount[]
}

export interface AutoRepair {
  type: 'column_rename' | 'oracle_mysql_longtext' | 'oracle_mysql_comment_truncate'
  table: string
  target_table: string
  source: string
  source_type?: string
  target: string
  reason: string
  status: 'applied' | 'reused'
}

export const getDataMigrationReport = (jobID: string) =>
  api.get<MigrationReport>(`/migration/data-migrate/${jobID}/report`)

export async function downloadMigrationSkippedRows(jobID: string) {
  // Keep NDJSON intact, including integer strings beyond JavaScript's safe range.
  const path = `/migration/data-migrate/${encodeURIComponent(jobID)}/skipped-rows`
  const { data } = await api.get<Blob>(path, { responseType: 'blob', timeout: 0 }).catch(async error => {
    if (isAxiosError(error) && error.response?.data instanceof Blob) {
      const detail = await new Response(error.response.data).json().catch(() => null)
      if (detail?.error) throw new Error(detail.error)
    }
    throw new Error('下载越界行明细失败，请稍后重试')
  })
  const link = document.createElement('a')
  link.href = URL.createObjectURL(data)
  link.download = `migration-${jobID}-skipped-rows.ndjson`
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(link.href), 10000)
}

// ===== MySQL Binlog CDC =====

export interface IncrementalRequest {
  src_conn_id: number
  dst_conn_id: number
  src_database: string
  target_schema: string
  start_mode: 'full_then_cdc' | 'incremental_only'
  position_mode?: 'auto' | 'gtid' | 'file'
  start_gtid?: string
  start_file?: string
  start_position?: number
  server_id?: number
  migrate_mode: 'all' | 'include' | 'exclude'
  table_filter?: string
  excluded_tables?: string[]
  lower_case_names?: boolean
  bootstrap_failure_policy?: 'review_and_exclude' | 'fail_all'
  keyless_change_policy?: 'full_row_match'
}

export interface CDCPosition { file: string; position: number; gtid: string }
export interface CDCTableInfo {
  name: string
  engine: string
  columns: string[]
  primary_key_indexes: number[]
  locator_strategy: 'primary_key' | 'unique_key' | 'full_row'
  locator_index?: string
  locator_columns: string[]
  locator_warning?: string
}
export interface TargetTableIssue {
  source_table: string
  target_schema: string
  target_table: string
}
export interface IncrementalPreflight {
  ok: boolean
  log_bin: boolean
  binlog_format: string
  binlog_row_image: string
  gtid_mode: string
  binlog_retention_seconds: number | null
  current_position: CDCPosition
  tables: CDCTableInfo[]
  no_primary_key_tables: string[]
  missing_target_tables: TargetTableIssue[]
  excluded_tables: TargetTableIssue[]
  errors: string[]
  warnings: string[]
}

export interface IncrementalConnectionSnapshot {
  id: number
  name: string
  host: string
  port: number
  database: string
  username: string
}

export interface IncrementalJob {
  source_schema_version: number
  id: number
  job_id: string
  src_conn_id: number
  dst_conn_id: number
  src_db_type: string
  dst_db_type: string
  src_conn?: IncrementalConnectionSnapshot | null
  dst_conn?: IncrementalConnectionSnapshot | null
  src_database: string
  target_schema: string
  start_mode: string
  source_uuid?: string
  start_file?: string
  start_position?: number
  start_gtid?: string
  bootstrap_completed: boolean
  bootstrap_failure_policy: string
  keyless_change_policy: string
  locator_strategy_version: number
  primary_locator_count: number
  unique_locator_count: number
  full_row_locator_count: number
  bootstrap_state: string
  pending_file: string
  pending_position: number
  pending_gtid: string
  effective_table_count: number
  excluded_table_count: number
  failed_object_count: number
  failed_ddl_count: number
  bootstrap_manifest_hash: string
  status: string
  phase: string
  summary: string
  last_error: string
  blocking_ddl: string
  blocking_file: string
  blocking_position: number
  blocking_gtid: string
  conflict_table: string
  conflict_action: string
  conflict_file: string
  conflict_position: number
  conflict_gtid: string
  conflict_error: string
  conflict_before_hash: string
  checkpoint_file: string
  checkpoint_position: number
  checkpoint_gtid: string
  source_head_file: string
  source_head_position: number
  source_head_gtid: string
  caught_up: boolean
  lag_seconds: number
  cutover_scope?: CutoverScope
  cutover_round?: string
  cutover_dependencies?: string
  verified_file?: string
  verified_position?: number
  verified_at?: string
  history_progress?: string
  last_probe_at?: string
  last_commit_at?: string
  reconnect_count?: number
  buffered_bytes?: number
  peak_buffered_bytes?: number
  log_availability?: string
  log_checked_at?: string
  cutover_file: string
  cutover_position: number
  cutover_gtid: string
  validation_state: string
  validation_json: string
  content_validation_state: string
  content_validation_waived_by?: number
  content_validation_waived_at?: string
  content_validation_waiver_reason?: string
  insert_count: number
  update_count: number
  delete_count: number
  skipped_count: number
  warning_count: number
  log_dropped_count: number
  last_event_at?: string
  created_at: string
  updated_at: string
  finished_at?: string
}

export interface BootstrapIssue {
  table: string
  stage: 'schema' | 'data' | 'row_count' | 'cdc_compatibility' | 'target_missing'
  error: string
  ddl?: string
}

export interface BootstrapReview {
  state: string
  position: CDCPosition
  effective_tables: string[]
  excluded_tables: BootstrapIssue[]
  manifest_hash: string
  requested_count: number
  warnings: string[]
  failed_objects: BootstrapFailedObject[]
  failure_report_version: number
  locator_strategy_version: number
  locator_strategies: LocatorStrategy[]
}

export interface LocatorStrategy {
  table: string
  strategy: 'primary_key' | 'unique_key' | 'full_row'
  index?: string
  columns: string[]
}

export interface BootstrapFailedObject {
  category: 'table' | 'data' | 'primary_key' | 'view' | 'index' | 'foreign_key' | 'sequence' | 'comment' | 'row_count' | 'cdc_compatibility'
  name: string
  error: string
  ddl?: string
  stage: 'schema' | 'data' | 'objects' | 'validation'
}

export type IncrementalLogLevel = 'info' | 'ddl' | 'data' | 'index' | 'warn' | 'error' | 'done'

export interface IncrementalMigrationLog {
  id: number
  job_id?: string
  phase: string
  level: IncrementalLogLevel
  line: string
  created_at: string
}

export interface IncrementalMigrationLogPage {
  items: IncrementalMigrationLog[]
  oldest_id: number
  newest_id: number
  has_older: boolean
  has_newer: boolean
  log_dropped_count: number
}

export interface IncrementalMigrationLogQuery {
  after_id?: number
  before_id?: number
  limit?: number
}

export const preflightIncremental = (data: IncrementalRequest) =>
  api.post<IncrementalPreflight>('/migration/incremental/preflight', data)
export const startIncremental = (data: IncrementalRequest) =>
  api.post<{ job_id: string; preflight: IncrementalPreflight }>('/migration/incremental/jobs', data)
export const listIncrementalJobs = (params: TaskListQuery) =>
  api.get<PageResult<IncrementalJob>>('/migration/incremental/jobs', { params })
export const getIncrementalJob = (jobID: string) => api.get<IncrementalJob>(`/migration/incremental/jobs/${jobID}`)
export const getIncrementalMigrationLogs = (jobID: string, params: IncrementalMigrationLogQuery = {}) =>
  api.get<IncrementalMigrationLogPage>(`/migration/incremental/jobs/${jobID}/logs`, { params })
export const getIncrementalBootstrapReview = (jobID: string) =>
  api.get<BootstrapReview>(`/migration/incremental/jobs/${jobID}/bootstrap-review`)
export const downloadIncrementalFailedDDL = async (jobID: string) => {
  const token = localStorage.getItem('token') ?? ''
  const resp = await fetch(`/api/migration/incremental/jobs/${encodeURIComponent(jobID)}/export-failed-ddl`, {
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) {
    let message = '导出修复 SQL 失败'
    try {
      const data = (await resp.json()) as { error?: string }
      if (data.error) message = data.error
    } catch {
      // Keep the stable fallback for non-JSON proxy errors.
    }
    throw new Error(message)
  }
  const disposition = resp.headers.get('Content-Disposition') || ''
  const filenameMatch = disposition.match(/filename="?([^";]+)"?/i)
  const filename = filenameMatch?.[1] || `incremental-${jobID.slice(0, 8)}-failed-ddl.sql`
  const blob = await resp.blob()
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = filename
  anchor.click()
  URL.revokeObjectURL(url)
}
export const acceptIncrementalBootstrapExclusions = (jobID: string, manifestHash: string) =>
  api.post(`/migration/incremental/jobs/${jobID}/accept-bootstrap-exclusions`, { manifest_hash: manifestHash, acknowledge: true })
export const pauseIncrementalJob = (jobID: string) => api.post(`/migration/incremental/jobs/${jobID}/pause`)
export const resumeIncrementalJob = (jobID: string) => api.post(`/migration/incremental/jobs/${jobID}/resume`)
export type CutoverScope = 'tables' | 'instance'
export interface CutoverPreview {
  effective_tables: string[]
  excluded_tables: string[]
  dependencies: string[] | null
  scope_hash: string
}
export const previewIncrementalCutover = (jobID: string, cutover_scope: CutoverScope) =>
  api.post<CutoverPreview>(`/migration/incremental/jobs/${jobID}/prepare-cutover`, { cutover_scope, preview: true })
export const prepareIncrementalCutover = (jobID: string, cutover_scope: CutoverScope, scope_hash: string) =>
  api.post(`/migration/incremental/jobs/${jobID}/prepare-cutover`, { cutover_scope, scope_hash })
export const cancelIncrementalCutover = (jobID: string, cutover_round?: string) =>
  api.post(`/migration/incremental/jobs/${jobID}/cancel-cutover`, { cutover_round })
export const stopIncrementalJob = (jobID: string, acknowledgeWarnings = false, acknowledgeExclusions = false, acknowledgeContentValidation = false, cutover_round?: string, content_validation_waiver_reason?: string) =>
  api.post(`/migration/incremental/jobs/${jobID}/stop`, {
    cutover_round,
    acknowledge_warnings: acknowledgeWarnings,
    acknowledge_exclusions: acknowledgeExclusions,
    acknowledge_content_validation: acknowledgeContentValidation,
    content_validation_waiver_reason,
  }, { timeout: 0 })
export const abortIncrementalJob = (jobID: string) => api.post(`/migration/incremental/jobs/${jobID}/abort`)
export const acknowledgeIncrementalDDL = (job: IncrementalJob) => api.post(`/migration/incremental/jobs/${job.job_id}/ack-ddl`, {
  boundary: { file: job.blocking_file, position: job.blocking_position, gtid: job.blocking_gtid },
  data_reviewed: true,
})

// ===== 视图迁移 =====

export interface MigrateViewsRequest {
  scope?: MigrationScope
  create_missing_only?: boolean
  pg_mysql_numeric_overrides?: PGMySQLNumericOverride[]
  excluded_objects?: MigrationObjectRef[]
  src_conn_id: number
  dst_conn_id: number
  view_names: string[]
  src_database?: string
  target_schema?: string
  lower_case_names?: boolean
  change_owner?: boolean
  strip_view_schemas?: string
}

// migrateViews 同步批量迁移选中的视图，返回每个视图的结果
export const migrateViews = (data: MigrateViewsRequest) =>
  api.post<{ job_id: string; results: ObjectResult[]; compatibility_functions?: CompatibilityFunctionsReport }>('/migration/view-migrate', data, { timeout: 300000 })

// ===== 对象迁移（主键/索引/序列/外键）=====

// 对象迁移支持的对象类型
export type MigrateObjectType = 'primary_keys' | 'indexes' | 'sequences' | 'foreign_keys' | 'check_constraints' | 'comments' | 'triggers' | 'functions' | 'procedures'

// listConnectionTables 列出源连接指定库下的全部表名
export const listConnectionTables = (connId: number, database?: string, targetType?: string, scope?: SourceMetadataScope) =>
  api.get<string[]>(`/connections/${connId}/tables`, {
    params: { database, target_type: targetType, ...scope },
  })

export const listConnectionRoutines = (connId: number, database: string, kinds: string[]) =>
  api.get<string[]>(`/connections/${connId}/routines`, {
    params: { database, kinds: kinds.join(',') },
  })

export interface StartObjectMigrationRequest {
  routine_names?: string[]
  excluded_objects?: MigrationObjectRef[]
  src_conn_id: number
  dst_conn_id: number
  migrate_objects: MigrateObjectType[]
  table_names: string[]
  src_database?: string
  target_schema?: string
  lower_case_names?: boolean
  change_owner?: boolean
  distributed?: boolean
  src_max_open_conns?: number
  src_max_idle_conns?: number
  src_conn_max_lifetime?: number
  dst_max_open_conns?: number
  dst_max_idle_conns?: number
  dst_conn_max_lifetime?: number
}

// startObjectMigration 启动仅对象迁移任务，返回 job_id（复用 SSE 日志流与迁移报告）
export const startObjectMigration = (data: StartObjectMigrationRequest) =>
  api.post<{ job_id: string }>('/migration/object-migrate', data)

// ===== 批量迁移（Excel 上传）=====

export interface BatchRow {
  row_num: number
  src_db_type: string
  src_host: string
  src_port: number
  src_database: string
  src_schema?: string
  src_username: string
  dst_db_type: string
  dst_host: string
  dst_port: number
  dst_database: string
  dst_username: string
  target_schema: string
  supported: boolean
  reason: string
}

export interface BatchValidateResult {
  rows: BatchRow[]
  supported_count: number
  unsupported_count: number
}

export interface BatchMigration {
  id: number
  batch_id: string
  file_name: string
  total: number
  status: 'running' | 'done' | 'cancelled'
  created_at: string
  finished_at?: string
}

// validateBatch 上传 Excel 校验每行迁移对是否受支持（不执行）
export const validateBatch = (file: File) => {
  const fd = new FormData()
  fd.append('file', file)
  return api.post<BatchValidateResult>('/migration/batch/validate', fd)
}

// 批量迁移整批共用的迁移选项（对齐单任务默认值）
export interface BatchOptions extends CharLengthOptions {
  restrict_table_drop?: boolean
  mysql_native_overwrite_existing?: boolean
  mysql_native_lower_case_names?: boolean
  mysql_read_strategy?: 'stream' | 'offset'
  pg_family_overwrite_existing?: boolean
  pg_family_lower_case_names?: boolean
  pg_family_change_owner?: boolean
  pg_family_migrate_triggers?: boolean
  overwrite_existing?: boolean
  validate_data?: boolean
  migrate_triggers?: boolean
  migrate_routines?: boolean
  dameng_write_strategy?: 'batch' | 'row'
  excluded_objects_by_row?: Record<number, MigrationObjectRef[]>
  migrate_content: 'both' | 'schema_only' | 'data_only'
  page_size: number
  max_parallel: number
  intra_table_parallel: number
  lower_case_names: boolean
  char_in_length: boolean
  use_nvarchar2: boolean
  distributed: boolean
  change_owner: boolean
  oscar_change_owner?: boolean
  strip_view_schemas: string
}

// startBatch 确认执行：重新上传 Excel + 被排除行号 + 整批迁移选项，后端串行执行受支持行
export const startBatch = (file: File, excludeRows: number[], opts: BatchOptions) => {
  const fd = new FormData()
  fd.append('file', file)
  if (excludeRows.length) fd.append('exclude_rows', excludeRows.join(','))
  if (opts.excluded_objects_by_row) fd.append('excluded_objects_by_row', JSON.stringify(opts.excluded_objects_by_row))
  fd.append('migrate_content', opts.migrate_content)
  if (opts.restrict_table_drop !== undefined && opts.migrate_content !== 'data_only') fd.append('restrict_table_drop', String(opts.restrict_table_drop))
  fd.append('overwrite_existing', String(!!opts.overwrite_existing))
  fd.append('validate_data', String(!!opts.validate_data))
  for (const key of ['pg_family_overwrite_existing', 'pg_family_lower_case_names', 'pg_family_change_owner', 'pg_family_migrate_triggers', 'migrate_routines'] as const) {
    if (opts[key] === undefined) continue
    const enabled = opts.migrate_content !== 'data_only' || key === 'pg_family_lower_case_names'
    fd.append(key, String(enabled && opts[key]))
  }
  if (opts.migrate_triggers !== undefined) fd.append('migrate_triggers', String(opts.migrate_triggers))
  if (opts.mysql_native_overwrite_existing !== undefined) fd.append('mysql_native_overwrite_existing', String(opts.migrate_content !== 'data_only' && opts.mysql_native_overwrite_existing))
  if (opts.mysql_native_lower_case_names !== undefined) fd.append('mysql_native_lower_case_names', String(opts.mysql_native_lower_case_names))
  if (opts.migrate_content !== 'schema_only' && opts.mysql_read_strategy) fd.append('mysql_read_strategy', opts.mysql_read_strategy)
  if (opts.dameng_write_strategy) fd.append('dameng_write_strategy', opts.dameng_write_strategy)
  fd.append('page_size', String(opts.page_size))
  fd.append('max_parallel', String(opts.max_parallel))
  fd.append('intra_table_parallel', String(opts.intra_table_parallel))
  fd.append('lower_case_names', String(opts.lower_case_names))
  fd.append('char_in_length', String(opts.char_in_length))
  fd.append('use_nvarchar2', String(opts.use_nvarchar2))
  if (opts.char_length_multiplier !== undefined) {
    fd.append('char_length_multiplier', String(opts.char_length_multiplier))
    fd.append('scale_fixed_char', String(!!opts.scale_fixed_char))
  }
  fd.append('distributed', String(opts.distributed))
  fd.append('change_owner', String(opts.change_owner))
  if (opts.oscar_change_owner !== undefined) {
    fd.append('oscar_change_owner', String(opts.oscar_change_owner))
  }
  fd.append('strip_view_schemas', opts.strip_view_schemas)
  return api.post<{ batch_id: string; total: number }>('/migration/batch/start', fd)
}

export const listBatches = () => api.get<BatchMigration[]>('/migration/batch')

export const listBatchJobs = (batchID: string) =>
  api.get<DataMigrationJob[]>(`/migration/batch/${batchID}/jobs`)

export const cancelBatch = (batchID: string) =>
  api.post<void>(`/migration/batch/${batchID}/cancel`)

// downloadBatchTemplate 下载空模板 xlsx（GET 文件，需带 token，用 fetch + blob）
export const downloadBatchTemplate = async () => {
  const token = localStorage.getItem('token') ?? ''
  const resp = await fetch('/api/migration/batch/template', {
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) throw new Error('下载模板失败')
  const blob = await resp.blob()
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = 'batch_migration_template.xlsx'
  a.click()
  URL.revokeObjectURL(url)
}

export interface MigrationObjectRef { kind: string; table?: string; name: string }
export interface CompatibilityIssue {
  object: MigrationObjectRef
  severity: 'error' | 'warning'
  reason: string
  suggestion: string
  excludable: boolean
  definition?: string
}
export interface PGMySQLPreflight {
  kind?: 'pg_mysql'
  partition_preflight?: PartitionPreflight
  check_scope?: 'structure' | 'structure_and_numeric'
  scope_note?: string
  ready: boolean
  can_start?: boolean
  source: { product: string; version: string; mode: string; schema: string; verification: string }
  target: { version: string; database: string; target_charset?: string; target_collation: string; verification: string }
  issues: CompatibilityIssue[]
  excluded: MigrationObjectRef[]
  objects: { object: MigrationObjectRef; target: string; stage: string; statements: { SQL: string }[] }[]
  rows_checked: number
}
export interface PGOraclePreflight extends Omit<PGMySQLPreflight, 'kind' | 'target' | 'scope_note'> {
  kind: 'pg_oracle'
  target: { product: string; version: string; schema: string; charset: string; ncharset: string; verification: string }
}
export interface CrossPreflight extends Omit<PGOraclePreflight, 'kind'> { kind: 'cross' }
export interface PGFamilyPreflight extends Omit<PGMySQLPreflight, 'kind' | 'target' | 'rows_checked'> {
  kind: 'pg_family'
  target: PGMySQLPreflight['source']
  rows_checked?: number
}
export type PGPreflight = PGMySQLPreflight | PGOraclePreflight | CrossPreflight | PGFamilyPreflight
export type PGMySQLPreflightRequest = StartDataMigrationRequest & {
  migrate_objects?: MigrateObjectType[]
  table_names?: string[]
  routine_names?: string[]
  view_names?: string[]
}
export type PGPreflightRequest = PGMySQLPreflightRequest
export interface PartitionCheckProgress {
  stage: 'listing' | 'source' | 'target'
  batch: number
  batches: number
  checked: number
  total: number
}

async function readPartitionProgress(body: ReadableStream<Uint8Array>, onProgress: (p: PartitionCheckProgress) => void) {
  const reader = body.getReader()
  const decoder = new TextDecoder('utf-8', { fatal: true })
  let fragments: string[] = []
  let result: PartitionPreflightResponse | undefined
  try {
    while (true) {
      const { done, value } = await reader.read()
      const lines = decoder.decode(value, { stream: !done }).split('\n')
      for (const line of lines.slice(0, -1)) {
        fragments.push(line)
        const frame = JSON.parse(fragments.join(''))
        fragments = []
        if (result) throw new Error('预检结果后收到多余消息')
        if (frame.type === 'progress') onProgress(frame.progress)
        else if (frame.type === 'result' && typeof frame.partition_preflight?.can_start === 'boolean' &&
          typeof frame.partition_preflight.ready === 'boolean' && Array.isArray(frame.partition_preflight.tables)) {
          result = { ready: frame.ready, partition_preflight: frame.partition_preflight }
        } else throw new Error('服务端返回了无效的预检消息')
      }
      const tail = lines[lines.length - 1]
      if (tail) fragments.push(tail)
      if (done) break
    }
    if (!result || fragments.length) throw new Error('预检连接中断，未收到完整结果')
    return result
  } catch (error) {
    await reader.cancel().catch(() => {})
    throw error
  } finally {
    reader.releaseLock()
  }
}

export function preflightDataMigration<T = PGPreflight>(data: PGPreflightRequest, signal?: AbortSignal): Promise<AxiosResponse<T>>
export function preflightDataMigration(data: PGPreflightRequest, signal: AbortSignal, onProgress: (p: PartitionCheckProgress) => void): Promise<{ data: PartitionPreflightResponse }>
export async function preflightDataMigration<T>(data: PGPreflightRequest, signal?: AbortSignal, onProgress?: (p: PartitionCheckProgress) => void) {
  const url = '/migration/data/preflight'
  if (!onProgress) return api.post<T>(url, data, { timeout: 0, signal })
  try {
    const response = await api.post<ReadableStream<Uint8Array>>(url, data, {
      adapter: 'fetch', responseType: 'stream', headers: { Accept: 'application/x-ndjson' }, timeout: 0, signal,
    })
    if (String(response.headers['content-type']).includes('application/json')) {
      return { data: await new Response(response.data).json() as PartitionPreflightResponse }
    }
    return { data: await readPartitionProgress(response.data, onProgress) }
  } catch (error) {
    if (isAxiosError(error) && error.response?.data instanceof ReadableStream) {
      const detail = await new Response(error.response.data).json().catch(() => null)
      if (detail?.error) throw new Error(detail.error)
    }
    throw error
  }
}

export interface PartitionValue { kind: 'number' | 'string' | 'date' | 'timestamp' | 'null' | 'minvalue' | 'maxvalue'; text?: string }
export interface PartitionKey { column?: string; expression?: string; data_type?: string; collation?: string }
export interface PartitionNode {
  schema?: string; name: string; ordinal: number; lower?: PartitionValue[]; upper?: PartitionValue[]
  values?: PartitionValue[][]; default?: boolean; lower_inclusive?: boolean; upper_inclusive?: boolean
  hash_modulus?: number; hash_remainder?: number; subpartition?: PartitionSpec; is_interval?: boolean
}
export interface PartitionSpec {
  method: string; keys: PartitionKey[]; partitions: PartitionNode[]; automatic?: string; algorithm?: string
  interval?: { unit: 'number' | 'month' | 'second'; amount: string; transition: PartitionValue }
  source_ddl?: string; unsupported?: string
}
export interface PartitionMapping { source_schema?: string; source_name: string; target_schema?: string; target_name: string; target_ordinal?: number }
export interface PartitionPlan {
  source: PartitionSpec; target: PartitionSpec; statements: { SQL: string }[]; mapping?: PartitionMapping[]
  fingerprint: string; rule: string
  key_columns?: { column: string; data_type: string; nullable: boolean }[]
  interval_materialization?: { schema: string; table: string; columns: string[]; values: PartitionValue[]; key_index: number; seeds: { partition_name: string; value: PartitionValue }[] }
}
export interface MigrationSkippedRow {
  table: string
  partition?: string
  row: number
  key?: Record<string, string>
  values: Record<string, string>
}
export interface PartitionTableResult {
  read_strategy?: string
  committed_rows?: number
  skipped_rows?: number
  skipped_by_partition?: Record<string, number>
  skipped_samples?: MigrationSkippedRow[]
  skip_details_incomplete?: boolean
  append_baseline?: number
  trigger_definers?: string[]
  source_table: string; target_table: string; status: string; error?: string; source?: PartitionSpec; plan?: PartitionPlan
  source_rows?: Record<string, number>; target_rows?: Record<string, number>; baseline?: Record<string, number>
}
export interface PartitionPreflight {
  ready: boolean; can_start: boolean; source_type: string; target_type: string; fatal_error?: string
  issues: CompatibilityIssue[]; tables: PartitionTableResult[]
}
export interface PartitionPreflightResponse { ready: boolean; can_start?: boolean; partition_preflight: PartitionPreflight }

export interface DamengNativeIssue { object_id?: string; kind?: string; name?: string; severity: string; reason: string }
export interface DamengNativeObject {
  id: string; kind: string; name: string; schema: string; table?: string; status?: string; managed?: boolean
  dependencies: string[]; units: { sql: string; phase: string }[]; drop_sql?: string
}
export interface DamengNativeProfile { version: string; instance: string; schema: string; settings: Record<string, string> }
export interface DamengNativePreflight {
  kind: 'dameng_native'; ready: boolean; source: DamengNativeProfile; target: DamengNativeProfile
  can_start?: boolean
  objects: DamengNativeObject[]; conflicts: DamengNativeObject[]; drops: DamengNativeObject[]; issues: DamengNativeIssue[]; fingerprint: string
}
export const preflightDamengNative = (data: StartDataMigrationRequest, signal?: AbortSignal) =>
  api.post<DamengNativePreflight>('/migration/data/preflight', data, { timeout: 0, signal })
