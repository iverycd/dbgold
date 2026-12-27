import type { SourceMetadataScope } from './connections'
import api from './index'

export interface SchemaComparePair {
  source: string
  target: string
}

interface SchemaCompareEndpoint {
  connection_id: number
  catalog?: string
  namespace: string
}

export interface SchemaCompareRequest {
  source: SchemaCompareEndpoint
  target: SchemaCompareEndpoint
  tables?: string[]
  preserve_case?: boolean
  char_in_length?: boolean
  use_nvarchar2?: boolean
}

interface SchemaChangeIdentity {
  id: string
  table: string
  object?: string
  kind: string
}

export interface SchemaChange extends SchemaChangeIdentity {
  status: 'applicable' | 'manual'
  reason?: string
  source?: unknown
  expected?: unknown
  target?: unknown
  sql?: string[]
  depends_on?: string[]
  order?: number
  execution_order?: number
}

export type SchemaComparisonStatus = 'same' | 'different' | 'missing' | 'extra' | 'review'

export interface SchemaColumn {
  name: string
  type: string
  nullable: boolean
  default: string | null
  identity?: string
  generated?: string
  extra?: string
  charset?: string
  collation?: string
  comment?: string
}

export interface SchemaKey {
  name: string
  kind: string
  columns?: string[]
  descending?: boolean[]
  prefix_lengths?: number[]
  method?: string
  ref_namespace?: string
  ref_table?: string
  ref_columns?: string[]
  on_delete?: string
  on_update?: string
  definition?: string
  unsupported?: string
}

export interface SchemaComparisonRow<T> {
  kind: string
  status: SchemaComparisonStatus
  reason?: string
  source?: T
  expected?: T
  target?: T
  changed_fields?: string[]
  change_ids?: string[]
}

export interface SchemaTableComparison {
  table_index?: number
  search_names?: string[]
  source_name?: string
  expected_name?: string
  target_name?: string
  target_missing?: boolean
  status: SchemaComparisonStatus
  reason?: string
  change_ids: string[]
  columns: SchemaComparisonRow<SchemaColumn>[]
  keys: SchemaComparisonRow<SchemaKey>[]
  properties: SchemaComparisonRow<string>[]
}

export interface SchemaComparePlan {
  plan_id: string
  expires_at: string
  can_apply: boolean
  changes: SchemaChange[] | null
  tables: SchemaTableComparison[]
}

export interface SchemaApplyResult extends SchemaChangeIdentity {
  status: 'applied' | 'failed' | 'skipped' | 'unknown'
  error?: string
}

export const getSchemaComparePairs = () => api.get<SchemaComparePair[]>('/schema/compare/supported-pairs')

export const listSchemaCompareTables = (params: SchemaCompareEndpoint) =>
  api.get<string[]>('/schema/compare/tables', { params })

export const getSchemaTable = (id: string, index: number, signal: AbortSignal) =>
  api.get<SchemaTableComparison>(`/schema/compare/jobs/${encodeURIComponent(id)}/tables/${index}`, { signal })

export const getSchemaChange = (id: string, change: string, signal: AbortSignal) =>
  api.get<SchemaChange>(`/schema/compare/jobs/${encodeURIComponent(id)}/changes/${encodeURIComponent(change)}`, { signal })

export const applySchemaChanges = (plan_id: string, change_ids: string[]) =>
  api.post<{ results: SchemaApplyResult[] }>('/schema/compare/apply', { plan_id, change_ids }, { timeout: 190_000 })

// downloadRoutines 导出源库自定义函数/存储过程/触发器原始 DDL 为 .sql 文件。
// 后端返回附件流，失败时返回 JSON 错误，需带 token（用 fetch + blob）。
export const downloadRoutines = async (connectionId: number, database: string,
  triggers?: { migrate_mode: 'all' | 'include' | 'exclude'; table_filter: string }, scope?: SourceMetadataScope) => {
  const token = localStorage.getItem('token') ?? ''
  const params = new URLSearchParams({
    connection_id: String(connectionId),
    database,
    ...(triggers ? { scope: 'triggers', ...triggers } : {}),
    ...scope,
  })
  const resp = await fetch(`/api/schema/export-routines?${params.toString()}`, {
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) {
    let msg = '导出失败'
    try {
      const data = (await resp.json()) as { error?: string }
      if (data.error) msg = data.error
    } catch {
      // 非 JSON 响应，用默认提示
    }
    throw new Error(msg)
  }
  const blob = await resp.blob()
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = triggers ? `${database}_triggers.sql` : `${database}_routines_triggers.sql`
  a.click()
  URL.revokeObjectURL(url)
}
