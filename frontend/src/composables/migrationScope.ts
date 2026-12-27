import { reactive } from 'vue'
import { listConnectionDatabases, listConnectionSchemas, type Connection, type SourceMetadataScope } from '@/api/connections'
import { listQueryCatalogs } from '@/api/query'
import type { MigrationScope } from '@/api/migration'

type Side = 'src' | 'dst'

function describeFailure(error: any, label: string): string {
  if (error?.response?.status === 403) return `无权读取${label}，请检查连接权限`
  return `读取${label}失败，${error?.response?.data?.error || error?.message || '请检查连接与权限'}`
}

// Each picker owns its own request generations, even when both ends use the same connection.
function createEndpoint(side: Side) {
  let catalogRequest = 0
  let schemaRequest = 0
  const endpoint = reactive({
    id: 0,
    type: '',
    defaultCatalog: '',
    fingerprint: undefined as string | undefined,
    catalog: '',
    schema: '',
    catalogs: [] as string[],
    schemas: [] as string[],
    loadingCatalogs: false,
    loadingSchemas: false,
    catalogError: '',
    schemaError: '',
    get fixed(): boolean { return this.type === 'oracle' || this.type === 'dameng' },
    get single(): boolean { return this.type === 'mysql' || this.type === 'mongodb' },
    get ready(): boolean {
      return !!this.id && (this.fixed || !!this.catalog.trim()) &&
        (this.single || !this.loadingSchemas && !!this.schema.trim())
    },
    get unit(): string {
      if (this.type === 'mongodb') return ''
      return this.single || side === 'src' && this.type === 'sqlserver' ? this.catalog : this.schema
    },
    get metadata(): SourceMetadataScope {
      return { catalog: this.catalog, ...(this.type === 'sqlserver' ? { source_schema: this.schema } : {}) }
    },
    connect,
    loadCatalogs,
    selectCatalog,
    loadSchemas,
    selectSchema,
  })

  async function connect(conn?: Connection, saved?: MigrationScope) {
    catalogRequest++
    schemaRequest++
    const src = side === 'src'
    const storedCatalog = src ? saved?.source_catalog : saved?.target_catalog
    const schema = src ? saved?.source_schema : saved?.target_schema
    const original = src ? saved?.source_default_catalog : saved?.target_default_catalog
    const fingerprint = src ? saved?.source_fingerprint : saved?.target_fingerprint
    Object.assign(endpoint, {
      id: conn?.id || 0, type: conn?.db_type || '',
      fingerprint: fingerprint || conn?.scope_fingerprint,
      defaultCatalog: original ?? conn?.database ?? '',
      catalog: storedCatalog ?? conn?.database ?? '', schema: '',
      catalogs: [], schemas: [], catalogError: '', schemaError: '',
      loadingCatalogs: false, loadingSchemas: false,
    })
    if (!conn) return
    if (saved && (storedCatalog == null || (endpoint.fixed && endpoint.catalog !== conn.database) ||
      (!endpoint.fixed && !endpoint.catalog.trim()) || (endpoint.single ? !!schema : !schema?.trim()))) {
      throw new Error('评估中的数据库或 Schema 无效，请重新评估')
    }
    if (!endpoint.fixed) void loadCatalogs()
    if (!endpoint.single && (endpoint.fixed || endpoint.catalog)) await loadSchemas(schema)
  }

  async function loadCatalogs() {
    const request = ++catalogRequest
    endpoint.loadingCatalogs = true
    endpoint.catalogError = ''
    try {
      const response = await (endpoint.type === 'mongodb' ? listConnectionDatabases(endpoint.id) : listQueryCatalogs(endpoint.id))
      if (request !== catalogRequest) return
      endpoint.catalogs = [...new Set((response.data ?? []).filter(Boolean))]
      if (!endpoint.catalogs.length) endpoint.catalogError = '未返回数据库列表，可手动输入库名'
    } catch (e) {
      if (request === catalogRequest) endpoint.catalogError = describeFailure(e, '数据库列表') + '，可手动输入库名'
    } finally {
      if (request === catalogRequest) endpoint.loadingCatalogs = false
    }
  }

  async function selectCatalog(value: string) {
    if (endpoint.fixed || value === endpoint.catalog) return
    schemaRequest++
    endpoint.catalog = value
    endpoint.schema = ''
    endpoint.schemas = []
    endpoint.schemaError = ''
    endpoint.loadingSchemas = false
    if (!endpoint.single && value.trim()) await loadSchemas()
  }

  async function loadSchemas(restore?: string) {
    const request = ++schemaRequest
    endpoint.loadingSchemas = true
    endpoint.schemaError = ''
    try {
      // /databases is the source migration unit list. SQL Server lists databases
      // there, so its source schema, like its target schema, comes from /schemas.
      const list = side === 'src' && endpoint.type !== 'sqlserver' ? listConnectionDatabases : listConnectionSchemas
      const response = await list(endpoint.id, endpoint.catalog)
      if (request !== schemaRequest) return
      const values = [...new Set((response.data ?? []).filter(Boolean))]
      endpoint.schemas = values
      if (restore != null) {
        if (!values.includes(restore)) throw new Error(`原 Schema “${restore}” 已不存在或不可访问`)
        endpoint.schema = restore
      } else if (endpoint.schema && !values.includes(endpoint.schema)) {
        endpoint.schema = ''
        endpoint.schemaError = '原 Schema 不在列表中，请重新选择'
      } else if (!values.length) endpoint.schemaError = '未返回可用的 Schema，可手动输入'
      else if (values.length === 1) endpoint.schema = values[0]
      else if (!endpoint.schema && side === 'dst' && endpoint.type === 'sqlserver' && values.includes('dbo')) endpoint.schema = 'dbo'
    } catch (e) {
      if (request !== schemaRequest) return
      endpoint.schemaError = describeFailure(e, 'Schema')
      if (restore != null) throw new Error(endpoint.schemaError)
    } finally {
      if (request === schemaRequest) endpoint.loadingSchemas = false
    }
  }

  function selectSchema(value: string) {
    if (!endpoint.single && !endpoint.loadingSchemas) endpoint.schema = value
  }

  return endpoint
}

export type ScopeEndpoint = ReturnType<typeof createEndpoint>

export function createMigrationScope() {
  const src = createEndpoint('src')
  const dst = createEndpoint('dst')
  function snapshot(): MigrationScope {
    return {
      source_catalog: src.catalog, target_catalog: dst.catalog,
      source_schema: src.schema, target_schema: dst.schema,
      source_default_catalog: src.defaultCatalog, target_default_catalog: dst.defaultCatalog,
      ...(src.fingerprint ? { source_fingerprint: src.fingerprint } : {}),
      ...(dst.fingerprint ? { target_fingerprint: dst.fingerprint } : {}),
    }
  }
  function targetError() {
    if (dst.type === 'dameng' && src.type !== 'dameng' && dst.schema !== dst.schema.toUpperCase()) {
      return '异构迁移到达梦只支持大写的目标 Schema，请重新选择。'
    }
    return ''
  }
  return { src, dst, snapshot, targetError, get ready() { return src.ready && dst.ready && !targetError() } }
}

export type ScopeSelection = ReturnType<typeof createMigrationScope>
