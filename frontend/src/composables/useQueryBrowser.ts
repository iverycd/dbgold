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
export function draftContext(draft: QueryDraft): QueryContext {
  return { connection_id: draft.connectionId!, catalog: draft.catalog, namespace: draft.namespace }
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
    expanded.clear()
    loadingColumns.clear()
    Object.keys(columns).forEach(key => delete columns[key])
    loadingObjects.value = false
    state.value = 'idle'
  }

  async function refresh(contextOnly = false) {
    invalidate()
    const version = generation
    const target = draft.value, conn = connection.value, cap = capability.value
    if (!contextOnly) { catalogs.value = []; namespaces.value = [] }
    if (!conn || !cap) return
    state.value = 'loading'
    try {
      if (!contextOnly) {
        if (cap.catalog_mode === 'list') {
          const { data } = await listQueryCatalogs(conn.id)
          if (generation !== version) return
          catalogs.value = data ?? []
          const preferred = target.catalog || conn.database
          if (!pinned()) target.catalog = catalogs.value.includes(preferred) ? preferred : catalogs.value[0] ?? ''
        } else {
          if (!pinned()) target.catalog = cap.catalog_mode === 'fixed' ? conn.database : target.catalog || conn.database
        }
        if (cap.namespace_mode === 'database') {
          if (!pinned()) target.namespace = target.catalog
        } else {
          const { data } = await listQueryNamespaces(conn.id, target.catalog)
          if (generation !== version) return
          namespaces.value = data ?? []
          const preferred = target.namespace || (cap.namespace_mode === 'qualify' ? 'dbo' :
            cap.dialect === 'postgres' ? 'public' : conn.username)
          const folded = preferred ? namespaces.value.filter(name => name.toLowerCase() === preferred.toLowerCase()) : []
          if (!pinned()) target.namespace = namespaces.value.includes(preferred) ? preferred :
            folded.length === 1 ? folded[0] : namespaces.value[0] ?? ''
        }
      }
      state.value = 'ready'
      await search(true)
    } catch (cause) {
      if (generation !== version) return
      state.value = 'error'
      error.value = queryError(cause, '加载连接元数据失败')
    }
  }

  async function search(refreshing = false) {
    clearTimeout(timer)
    const version = ++searchGeneration
    if (state.value !== 'ready' || !draft.value.namespace) return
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
  return { catalogs, namespaces, objects, columns, expanded, loadingColumns, query, state, loadingObjects, error,
    groups, toggleGroup, loadMore, completionSchema, refresh, toggle, definition, invalidate }
}
