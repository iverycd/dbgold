import { computed, reactive, ref, watch, type ComputedRef } from 'vue'
import type { Connection } from '@/api/connections'
import {
  getQueryDefinition, listQueryCatalogs, listQueryColumns, listQueryNamespaces, listQueryObjects,
  type QueryCapability, type QueryColumn, type QueryContext, type QueryObject,
} from '@/api/query'
import { queryError } from './useQueryExecution'

export interface QueryDraft {
  id: string
  title: string
  connectionId?: number
  catalog: string
  namespace: string
  sql: string
  // Persist the last chosen or confirmed target separately from the current
  // selectors. Refreshing metadata must not acknowledge a changed connection.
  target?: QueryContext
}

export const objectLabels: Record<string, string> = {
  table: '数据表', view: '视图', materialized_view: '物化视图', sequence: '序列', trigger: '触发器',
  function: '函数', procedure: '存储过程', index: '索引', constraint: '约束',
}
const groupOrder = Object.keys(objectLabels)
const groupBatchSize = 100

export function queryObjectKey(object: QueryObject) {
  return JSON.stringify([object.type, object.name, object.parent, object.signature])
}
export function hasColumns(object: QueryObject) {
  return ['table', 'view', 'materialized_view'].includes(object.type)
}
export function draftContext(draft: QueryDraft, conn?: Connection): QueryContext {
  const ctx: QueryContext = { connection_id: draft.connectionId!, catalog: draft.catalog, namespace: draft.namespace }
  if (conn?.target_token) ctx.target_token = conn.target_token
  return ctx
}

type TargetSource = Partial<QueryContext> & Pick<QueryDraft, 'connectionId' | 'target'>

export function restoreQueryTarget(draft: QueryDraft, source: TargetSource) {
  const saved = source.target ?? source
  const id = saved.connection_id ?? source.connectionId
  draft.connectionId = typeof id === 'number' && id > 0 ? id : undefined
  draft.catalog = typeof saved.catalog === 'string' ? saved.catalog : ''
  draft.namespace = typeof saved.namespace === 'string' ? saved.namespace : ''
  draft.target = draftContext(draft)
  if (typeof saved.target_token === 'string' && typeof saved.catalog === 'string' && typeof saved.namespace === 'string') {
    draft.target.target_token = saved.target_token
  }
}

function targetMatches(draft: QueryDraft, conn?: Connection) {
  const target = draft.target
  return !!target?.target_token && target.target_token === conn?.target_token &&
    target.connection_id === draft.connectionId && target.catalog === draft.catalog && target.namespace === draft.namespace
}

export function confirmQueryTarget(draft: QueryDraft, conn: Connection) {
  draft.target = draftContext(draft, conn)
}

export function invalidateQueryTarget(draft: QueryDraft) {
  draft.target = draftContext(draft)
}

export function resetQueryTarget(draft: QueryDraft, update: Partial<QueryDraft>, conn?: Connection) {
  // Selecting another schema does not confirm a pending endpoint change.
  if (draft.target && !update.connectionId && !targetMatches(draft, conn)) {
    draft.target = draftContext({ ...draft, ...update })
  } else {
    delete draft.target
  }
}

export function quoteQueryName(value: string, dialect: string) {
  if (dialect === 'mysql') return '`' + value.replace(/`/g, '``') + '`'
  if (['mssql', 'sqlserver', 'tsql'].includes(dialect)) return '[' + value.replace(/\]/g, ']]') + ']'
  return '"' + value.replace(/"/g, '""') + '"'
}

export function useQueryBrowser(draft: ComputedRef<QueryDraft>, connection: ComputedRef<Connection | undefined>,
  capability: ComputedRef<QueryCapability | undefined>, pinned: () => boolean) {
  const catalogs = ref<string[]>([]), namespaces = ref<string[]>([])
  const objects = ref<QueryObject[]>([]), completionObjects = ref<QueryObject[]>([])
  // Only open groups have a limit. Searches must not overwrite the user's browsing state.
  const browseLimits = reactive(new Map<string, number>()), searchLimits = reactive(new Map<string, number>())
  const loadedQuery = ref<string>()
  const limits = computed(() => loadedQuery.value ? searchLimits : browseLimits)
  const columns = reactive<Record<string, QueryColumn[]>>({})
  const expanded = reactive(new Set<string>()), loadingColumns = reactive(new Set<string>())
  const query = ref(''), state = ref<'idle' | 'loading' | 'ready' | 'error'>('idle'), loadingObjects = ref(false), error = ref('')
  const unavailable = ref('')
  const targetCheck = computed(() => {
    const current = draft.value, conn = connection.value
    if (unavailable.value) return { state: 'blocked', reason: unavailable.value }
    if (current.target) {
      if (!conn || !capability.value || conn.id !== current.connectionId) {
        return { state: 'blocked', reason: '原连接已不可用，请重新选择连接。' }
      }
      if (!targetMatches(current, conn)) {
        return { state: 'confirm', reason: current.target.target_token && conn.target_token
          ? '原执行目标已变更，请在执行前核对当前目标。' : '无法核实原执行目标，请在执行前核对当前目标。' }
      }
    }
    return { state: 'ready', reason: '' }
  })
  let generation = 0, searchGeneration = 0, catalogGeneration = 0
  let timer: ReturnType<typeof setTimeout> | undefined, completionTimer: ReturnType<typeof setTimeout> | undefined
  let completionVersion = 0

  watch([() => draft.value.id, () => draft.value.connectionId, () => draft.value.catalog, () => draft.value.namespace], () => {
    browseLimits.clear()
    // Resolving the default catalog or schema must not erase text typed while it loads.
    if (state.value !== 'loading') query.value = ''
  }, { flush: 'sync' })

  function invalidate() {
    ++generation
    ++searchGeneration
    catalogGeneration = 0
    clearTimeout(timer)
    clearTimeout(completionTimer)
    ++completionVersion
    loadedQuery.value = undefined
    searchLimits.clear()
    objects.value = []
    completionObjects.value = []
    error.value = ''
    unavailable.value = ''
    expanded.clear()
    loadingColumns.clear()
    Object.keys(columns).forEach(key => delete columns[key])
    loadingObjects.value = false
    state.value = 'idle'
  }

  async function refresh(contextOnly = false) {
    invalidate()
    const version = generation
    const current = draft.value, conn = connection.value, cap = capability.value
    if (!contextOnly) { catalogs.value = []; namespaces.value = [] }
    if (!conn || !cap || current.connectionId !== conn.id) return
    state.value = 'loading'
    try {
      if (!contextOnly) {
        if (cap.catalog_mode === 'list') {
          const { data } = await listQueryCatalogs(conn.id)
          if (generation !== version) return
          catalogs.value = data ?? []
          // Legacy MySQL history may only record the database in namespace.
          const preferred = current.catalog || (cap.namespace_mode === 'database' && current.namespace) || conn.database
          if (!pinned()) {
            if ((current.target || current.catalog) && !catalogs.value.includes(preferred) && (preferred || catalogs.value.length)) {
              unavailable.value = '原数据库不可用，请重新选择数据库。'
              state.value = 'ready'
              return
            }
            current.catalog = catalogs.value.includes(preferred) ? preferred : catalogs.value[0] ?? ''
          }
        } else if (!pinned()) {
          current.catalog = cap.catalog_mode === 'fixed' ? conn.database : current.catalog || conn.database
        }
        if (cap.namespace_mode === 'database') {
          if (!pinned()) current.namespace = current.catalog
        } else {
          const { data } = await listQueryNamespaces(conn.id, current.catalog)
          if (generation !== version) return
          namespaces.value = data ?? []
          // An empty saved namespace means the database's default context.
          // Only a new selection may fall back to a suggested schema.
          if (!pinned() && !current.target && !current.namespace) {
            const preferred = cap.namespace_mode === 'qualify' ? 'dbo' : cap.dialect === 'postgres' ? 'public' : conn.username
            const folded = preferred ? namespaces.value.filter(name => name.toLowerCase() === preferred.toLowerCase()) : []
            current.namespace = namespaces.value.includes(preferred) ? preferred :
              folded.length === 1 ? folded[0] : namespaces.value[0] ?? ''
          }
        }
      }
      if (!pinned() && (!contextOnly || current.target) && cap.namespace_mode !== 'database' && current.namespace &&
        !namespaces.value.includes(current.namespace)) {
        unavailable.value = '原 Schema 不可用，请重新选择 Schema。'
        state.value = 'ready'
        return
      }
      if (!pinned() && !current.target && conn.target_token) confirmQueryTarget(current, conn)
      state.value = 'ready'
      await search(true)
    } catch (cause) {
      if (generation !== version) return
      if (current.target && (cause as { response?: { status?: number } })?.response?.status === 404) {
        unavailable.value = '原连接已不可用，请重新选择连接。'
      }
      state.value = 'error'
      error.value = queryError(cause, '加载连接元数据失败')
    }
  }

  async function search(refreshing = false) {
    clearTimeout(timer)
    const version = ++searchGeneration
    if (state.value !== 'ready' || targetCheck.value.state === 'blocked' || !draft.value.namespace) return
    const q = query.value.trim()
    loadingObjects.value = true
    loadedQuery.value = undefined
    error.value = ''
    try {
      const context = draftContext(draft.value)
      // A newer filtered search can supersede the list without superseding SQL completion.
      if (refreshing || !q) catalogGeneration = version
      const [result, catalog] = await Promise.all([
        listQueryObjects(context, q),
        refreshing && q ? listQueryObjects(context, '') : undefined,
      ])
      if (version === catalogGeneration) completionObjects.value = (catalog ?? result).data ?? []
      if (version !== searchGeneration) return
      objects.value = result.data ?? []
      loadedQuery.value = q
      if (q) {
        searchLimits.clear()
        for (const [type, items] of groupedObjects.value) {
          if (items.length) searchLimits.set(type, groupBatchSize)
        }
      } else {
        for (const type of browseLimits.keys()) {
          if (!groupedObjects.value.get(type)?.length) browseLimits.delete(type)
          else browseLimits.set(type, groupBatchSize)
        }
      }
    } catch (cause) {
      if (version !== searchGeneration) return
      objects.value = []
      error.value = queryError(cause, '加载对象失败')
    } finally {
      if (version === searchGeneration) loadingObjects.value = false
    }
  }

  watch(query, () => {
    ++searchGeneration
    clearTimeout(timer)
    if (state.value === 'ready') timer = setTimeout(() => { void search() }, 200)
  }, { flush: 'sync' })

  async function toggle(object: QueryObject) {
    const key = queryObjectKey(object)
    if (expanded.has(key)) { expanded.delete(key); return }
    expanded.add(key)
    await loadColumns(object, true)
  }

  async function loadColumns(object: QueryObject, showError: boolean) {
    const key = queryObjectKey(object)
    if (columns[key] || loadingColumns.has(key)) return
    const version = generation
    loadingColumns.add(key)
    try {
      const { data } = await listQueryColumns(draftContext(draft.value), object.name)
      if (version === generation) columns[key] = data ?? []
    } catch (cause) {
      if (version === generation && (showError || expanded.has(key))) {
        expanded.delete(key)
        error.value = queryError(cause, '加载字段失败')
      }
    } finally {
      if (version === generation) loadingColumns.delete(key)
    }
  }

  // Load metadata only for relations named in this editor. CodeMirror uses it for qualified names and table aliases.
  watch([() => draft.value.sql, completionObjects], () => {
    const version = ++completionVersion
    clearTimeout(completionTimer)
    if (!completionObjects.value.length || !draft.value.sql.trim()) return
    completionTimer = setTimeout(async () => {
      const identifiers = new Set<string>()
      const tokens = draft.value.sql.match(/"(?:[^"]|"")*"|`(?:[^`]|``)*`|\[(?:[^\]]|\]\])*\]|[\p{L}\p{M}\p{N}_$]+/gu) ?? []
      for (const token of tokens) {
        const name = /^["`\[]/.test(token) ? token.slice(1, -1).replace(/""|``|\]\]/g, pair => pair[0]) : token
        identifiers.add(name.toLowerCase())
      }
      for (const object of completionObjects.value) {
        if (version !== completionVersion) return
        if (hasColumns(object) && identifiers.has(object.name.toLowerCase())) await loadColumns(object, false)
      }
    }, 200)
  })

  async function definition(object: QueryObject) {
    const version = generation
    try {
      const { data } = await getQueryDefinition(draftContext(draft.value), object)
      return version === generation ? data : undefined
    } catch (cause) {
      if (version === generation) error.value = queryError(cause, '读取对象定义失败')
    }
  }

  const groupedObjects = computed(() => {
    const supported = new Set(capability.value?.object_types)
    const grouped = new Map<string, QueryObject[]>()
    for (const type of groupOrder) {
      if (supported.delete(type)) grouped.set(type, [])
    }
    for (const type of supported) grouped.set(type, [])
    for (const object of objects.value) grouped.get(object.type)?.push(object)
    return grouped
  })
  const groups = computed(() => {
    // Use the query that produced these objects, not the text still being debounced.
    if (loadedQuery.value === undefined) return []
    return Array.from(groupedObjects.value, ([type, items]) => {
      const limit = limits.value.get(type) ?? 0
      return { type, label: objectLabels[type] ?? type, count: items.length, isOpen: limit > 0, items: items.slice(0, limit) }
    }).filter(group => !loadedQuery.value || group.count)
  })

  function toggleGroup(type: string) {
    if (!groupedObjects.value.get(type)?.length) return
    if (!limits.value.delete(type)) limits.value.set(type, groupBatchSize)
  }

  function loadMore(type: string) {
    const limit = limits.value.get(type)
    if (limit && limit < (groupedObjects.value.get(type)?.length ?? 0)) limits.value.set(type, limit + groupBatchSize)
  }

  const completionSchema = computed(() => {
    const schema: Record<string, string[]> = Object.create(null)
    const candidates = objects.value === completionObjects.value ? objects.value : [...completionObjects.value, ...objects.value]
    for (const object of candidates) {
      // CodeMirror accepts an escaped dot in an identifier, an unescaped dot denotes a nested namespace.
      const key = object.name.replace(/\./g, '\\.')
      if (hasColumns(object)) schema[key] = columns[queryObjectKey(object)]?.map(col => col.name) ?? object.matched_columns ?? []
      else if (!schema[key]) schema[key] = []
    }
    return draft.value.namespace ? { [draft.value.namespace.replace(/\./g, '\\.')]: schema } : schema
  })
  return { catalogs, namespaces, objects, columns, expanded, loadingColumns, query, state, targetCheck, loadingObjects, error,
    groups, toggleGroup, loadMore, completionSchema, refresh, toggle, definition, invalidate }
}
