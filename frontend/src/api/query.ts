import api from './index'

export interface QueryCapability {
  db_type: string
  dialect: string
  catalog_mode: 'list' | 'manual' | 'fixed'
  namespace_mode: 'database' | 'schema' | 'qualify'
  object_types: string[]
}

export interface QueryObject {
  name: string
  type: string
  parent?: string
  signature?: string
  matched_columns?: string[]
}

export interface QueryColumn {
  name: string
  data_type: string
  nullable: boolean
  primary_key: boolean
}

export interface QueryResult {
  id: string
  kind: 'rows' | 'command'
  columns: { name: string; type: string }[]
  row_count: number
  read_count?: number
  affected_rows: number
  complete: boolean
}

export interface QueryStep {
  line: number
  end_line: number
  statement_type: string
  status: string
  error?: string
  duration_ms: number
  results: QueryResult[]
}

export interface QueryExecution {
  id: string
  status: 'running' | 'success' | 'failed' | 'cancelled' | 'unknown'
  transaction: 'idle' | 'active' | 'unknown'
  session_lost: boolean
  target_uncertain?: boolean
  expires_at?: string
  steps: QueryStep[]
}

export interface QueryInput {
  sql: string
  mode: 'current' | 'selection' | 'script'
  cursor?: number
  request_id: string
  confirmed?: boolean
  confirmation_text?: string
}

export interface ConfirmationRequired {
  code: 'confirmation_required'
  risk_level: string
  confirmation_mode: 'click' | 'type_connection_name'
  statement_type: string
  connection_name: string
  preview_sql?: string
  first_line?: number
  end_line?: number
}

export interface QueryContext {
  connection_id: number
  catalog: string
  namespace: string
  target_token?: string
}

export interface QueryHistoryEntry extends Omit<QueryContext, 'catalog'> {
  id: number
  connection_name: string
  db_type: string
  catalog?: string
  sql: string
  status: QueryExecution['status']
  duration_ms: number
  row_count: number
  affected_rows: number
  truncated: boolean
  created_at: string
  error?: string
}

export interface QueryRequestStatus {
  state: 'accepted' | 'replaced' | 'not_found' | 'unavailable'
  execution_id?: string
}

function sessionPath(session: string) {
  return '/query/sessions/' + encodeURIComponent(session)
}
function executionPath(session: string, execution: string) {
  return sessionPath(session) + '/executions/' + encodeURIComponent(execution)
}

export const listQueryCapabilities = () => api.get<QueryCapability[]>('/query/capabilities')
export const listQueryHistory = (params: { connection_id?: number; status?: string; before_id?: number; limit: number }) =>
  api.get<QueryHistoryEntry[]>('/query/history', { params })
export const listQueryCatalogs = (id: number) => api.get<string[]>(`/query/connections/${id}/catalogs`)
export const listQueryNamespaces = (id: number, catalog: string, scope?: 'schema_compare') =>
  api.get<string[]>(`/query/connections/${id}/namespaces`, { params: { catalog, scope } })
export const listQueryObjects = (ctx: QueryContext, q = '') =>
  api.get<QueryObject[]>(`/query/connections/${ctx.connection_id}/objects`, { params: { catalog: ctx.catalog, namespace: ctx.namespace, q } })
export const listQueryColumns = (ctx: QueryContext, object: string) =>
  api.get<QueryColumn[]>(`/query/connections/${ctx.connection_id}/columns`, { params: { catalog: ctx.catalog, namespace: ctx.namespace, object } })
export const getQueryDefinition = (ctx: QueryContext, obj: QueryObject) =>
  api.get<{ definition: string; format: 'source' | 'catalog' }>(`/query/connections/${ctx.connection_id}/definition`, {
    params: { catalog: ctx.catalog, namespace: ctx.namespace, object: obj.name, type: obj.type, parent: obj.parent, signature: obj.signature },
  })

export async function createQuerySession(context: QueryContext) {
  const { data, config } = await api.post<{ id: string }>('/query/sessions', context)
  // Creation may finish after logout. Only the original credentials can release this session.
  const authorization = String(config.headers.Authorization)
  return { data, discard: () => closeWithKeepalive(data.id, authorization) }
}
export const closeQuerySession = (session: string) => api.delete(sessionPath(session))
export const lookupQueryRequest = (session: string, requestId: string) =>
  api.get<QueryRequestStatus>(sessionPath(session) + '/requests', { params: { request_id: requestId } })
export const startQueryExecution = (session: string, input: QueryInput) =>
  api.post<{ id: string }>(sessionPath(session) + '/executions', input)
export const getQueryExecution = (session: string, id: string) => api.get<QueryExecution>(executionPath(session, id))
export const cancelQueryExecution = (session: string, id: string) => api.post(executionPath(session, id) + '/cancel')
export const getQueryPage = (session: string, id: string, result: string, offset: number, limit: number) =>
  api.get<{ rows: unknown[][]; row_count: number; complete: boolean }>(
    executionPath(session, id) + '/results/' + encodeURIComponent(result), { params: { offset, limit } })

// Page navigation can outlive the Vue instance. Let the browser finish the short close request.
export function closeDepartingQuerySession(id: string, token: string) {
  closeWithKeepalive(id, 'Bearer ' + token)
}

function closeWithKeepalive(id: string, authorization: string) {
  void fetch('/api' + sessionPath(id), { method: 'DELETE', headers: { Authorization: authorization }, keepalive: true }).catch(() => {})
}
