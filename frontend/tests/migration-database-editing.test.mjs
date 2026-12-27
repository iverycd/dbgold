import { migrationReportUtils } from './helpers/migration-report.mjs'
import { partitionPreflightResponse } from './helpers/partition-preflight.mjs'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'
import { connectionDatabaseUtils, loadConnectionDatabaseEditors, migrationOptionsUtils, loadMigrationScope } from './helpers/connection-database.mjs'

const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationView.vue', import.meta.url), 'utf8'))
const source = ts.transpileModule(`${descriptor.scriptSetup.content}
export { connections, dataMigrate, viewMigrate, objMigrate, databaseEditors, canStartMigration,
  supportedPairs, applyAssessment, taskScopes, scopeChanged, dataMigrationRequest, dataMigrationConfirmVisible, requestDataMigration, confirmDataMigration, vmCanMigrate, pgRequest,
  loadSrcDatabases, loadDstSchemas, vmLoadSrcDatabases, vmLoadDstSchemas, omLoadSrcDatabases,
  refreshSchemas, schemaListLoading,
  vmLoadViews, omLoadTables, pgChecks, pgExclusions, runPGCheck, startDataMigration,
  handleMigrateViews, startObjectMigration, handleExportRoutines, configSummaries,
  captureConfig, executionStatus, vmSuccessRows, vmFailCount,
  clearMigrationResults, resetDataMigration, resetObjectMigration, migrationContextLocked,
  dataMigrateResultTab, objMigrateResultTab, onPGReportLoaded, connectSSE, omConnectSSE,
  dataMigrationStarting, dataMigrationChecking, pgBusy, nativeCheckBusy,
  srcEnvFilter, dstEnvFilter };`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText

function page(overrides = {}) {
  const calls = { starts: [], exports: [], schemas: [], units: [], errors: [], warnings: [], streams: [] }
  let p
  const editors = loadConnectionDatabaseEditors({
    updateConnectionDatabase: async (id, database) => ({ data: { ...p.connections.value.find(c => c.id === id), database } }),
  })
  const connectionAPI = {
    listConnectionSchemas: async id => { calls.schemas.push(id); return { data: ['dbo', 'public'] } },
    listConnectionDatabases: async id => { calls.units.push(id); return { data: ['AppSchema'] } },
    listConnectionViews: async () => ({ data: ['View1'] }),
    ...overrides.connections,
  }
  const submit = async req => { calls.starts.push(JSON.parse(JSON.stringify(req))); return { data: { job_id: 'job', results: [] } } }
  const context = {
    exports: {}, AbortController, performance,
    require(id) {
      switch (id) {
        case 'vue': return { ...Vue, provide() {}, onMounted() {}, onUnmounted() {} }
        case 'vue-router': return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
        case '@arco-design/web-vue': return { Message: {
          error: msg => calls.errors.push(msg), warning: msg => calls.warnings.push(msg), success() {},
        } }
        case '@/utils/connectionDatabase': return connectionDatabaseUtils
        case '@/composables/connectionDatabaseEditors': return editors
        case '@/utils/migrationReport': return migrationReportUtils
        case '@/utils/migrationOptions': return migrationOptionsUtils
        case '@/api/connections': return connectionAPI
        case '@/composables/migrationScope': return loadMigrationScope(connectionAPI, overrides.query)
        case '@/api/analysis': return overrides.analysis
        case '@/api/schema': return { downloadRoutines: async (...args) => calls.exports.push(args) }
        case '@/api/migration': return {
          startDataMigration: submit, migrateViews: submit, startObjectMigration: submit,
          listConnectionTables: async () => ({ data: ['Table1'] }),
          preflightDataMigration: async () => partitionPreflightResponse(),
          createDataMigrateEventSource: jobID => {
            const listeners = new Map()
            const stream = {
              jobID, closed: false, onerror: null,
              addEventListener(type, callback) { listeners.set(type, callback) },
              close() { this.closed = true },
              message(data) { listeners.get('message')?.({ data }) },
              error() { this.onerror?.() },
            }
            calls.streams.push(stream)
            return stream
          },
          ...overrides.migration,
        }
        default: return {}
      }
    },
  }
  vm.runInNewContext(source, context)
  p = context.exports
  p.connections.value = [
    { id: 1, db_type: 'mysql', database: 'SourceDb', host: 'source', name: 'source', port: 3306 },
    { id: 2, db_type: 'postgres', database: 'TargetDb', host: 'target', name: 'target', port: 5432 },
  ]
  for (const state of [p.dataMigrate, p.viewMigrate, p.objMigrate]) {
    Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'SourceDb', dstSchema: 'public' })
  }
  return { p, calls }
}
const flush = async () => { await Vue.nextTick(); await Promise.resolve(); await Vue.nextTick() }

function workflowState(p, kind) {
  return kind === 'data' ? p.dataMigrate : kind === 'views' ? p.viewMigrate : p.objMigrate
}

async function completedResults(p, kind) {
  const state = workflowState(p, kind)
  if (kind === 'views') {
    state.results = [{ name: 'OldView' }]
    state.compatibilityFunctions = { failed: 1 }
  } else {
    Object.assign(state, { finished: true, logs: ['old migration log'], currentJobId: `old-${kind}` })
    if (kind === 'data') p.configSummaries.data = p.captureConfig(kind)
    await flush()
    ;(kind === 'data' ? p.dataMigrateResultTab : p.objMigrateResultTab).value = 'report'
  }
}

function assertResultsCleared(p, kind) {
  const state = workflowState(p, kind)
  assert.equal(state.configExpanded, true)
  assert.equal(p.configSummaries[kind], null)
  if (kind === 'views') {
    assert.equal(state.results.length, 0)
    assert.equal(state.compatibilityFunctions, undefined)
  } else {
    assert.equal(state.finished, false)
    assert.equal(state.logs.length, 0)
    assert.equal(state.currentJobId, '')
    assert.equal((kind === 'data' ? p.dataMigrateResultTab : p.objMigrateResultTab).value, 'logs')
  }
}

for (const [kind, launch, endpoint] of [
  ['data', 'startDataMigration', 'startDataMigration'],
  ['views', 'handleMigrateViews', 'migrateViews'],
  ['objects', 'startObjectMigration', 'startObjectMigration'],
]) {
  test(`${kind}: fold only after launch and retain the submitted settings independently of later edits`, async () => {
    const scope = Vue.effectScope()
    try {
      let finish
      const { p, calls } = scope.run(() => page({ migration: {
        [endpoint]: () => new Promise(resolve => { finish = resolve }),
      } }))
      await flush()
      const state = workflowState(p, kind)
      Object.assign(p.dataMigrate, { mode: 'include', filter: 'orders*', content: 'schema_only' })
      Object.assign(p.objMigrate, { selected: ['orders'], manualTables: 'orders,customers', objects: ['indexes'] })
      p.viewMigrate.selected = ['Orders', 'Returns', 'Payments']
      const pending = p[launch]()
      assert.equal(state.configExpanded, true)
      assert.equal(p.configSummaries[kind], null)
      p.dataMigrate.filter = 'updated'
      p.objMigrate.selected = ['updated']
      p.viewMigrate.selected = ['updated']
      finish({ data: kind === 'views' ? { results: [
        { name: 'Orders' }, { name: 'Returns', error: 'create failed' }, { name: 'Payments', driver_error: { message: 'access denied' } },
      ] } : { job_id: 'new-job' } })
      await pending
      await flush()
      assert.equal(state.configExpanded, false)
      const summary = p.configSummaries[kind]
      assert.match(summary.source, /SourceDb/)
      assert.match(summary.target, /TargetDb.*public/)
      assert.match(summary.targetDetail, /TargetDb.*public/)
      assert.doesNotMatch(JSON.stringify(summary), /updated/)
      assert.equal(Object.values(p.configSummaries).filter(Boolean).length, 1)
      if (kind === 'data') {
        assert.match(summary.scope, /orders\*/)
        assert.equal(summary.content, '仅创建表结构')
      } else if (kind === 'views') {
        assert.equal(summary.scope, '3 个视图')
        assert.equal(p.vmFailCount.value, 2)
        assert.deepEqual(Array.from(p.vmSuccessRows.value, row => row.name), ['Orders'])
      } else {
        assert.equal(summary.scope, '2 张表')
        assert.equal(summary.content, '索引')
      }
      state.configExpanded = true
      if (kind !== 'views') {
        calls.streams.at(-1).message('[STREAM_END]')
        p.onPGReportLoaded(kind, 'new-job', {})
        await flush()
      }
      assert.equal(state.configExpanded, true)
      assert.equal(p.configSummaries[kind], summary)
      state.configExpanded = false
      state.dstSchema = 'other'
      assertResultsCleared(p, kind)
    } finally { scope.stop() }
  })

  test(`${kind}: empty submissions do not imply a task exists or attach a log stream`, async () => {
    const scope = Vue.effectScope()
    try {
      const { p, calls } = scope.run(() => page({ migration: {
        [endpoint]: async () => ({ data: {} }),
      } }))
      await flush()
      const state = workflowState(p, kind)
      p.viewMigrate.selected = ['Orders']
      Object.assign(p.objMigrate, { selected: ['orders'], objects: ['indexes'] })
      await p[launch]()
      assert.equal(state.running, false)
      assert.equal(state.configExpanded, true)
      assert.equal(p.configSummaries[kind], null)
      assert.equal(calls.streams.length, 0)
      if (kind === 'views') assert.match(calls.warnings.at(-1), /未收到视图执行结果/)
      else {
        assert.match(state.logs.at(-1), /未收到任务编号/)
        assert.match(p.executionStatus(kind), /启动未成功/)
      }
    } finally { scope.stop() }
  })

  test(`${kind}: submission errors keep the form visible and discard stale execution summaries`, async () => {
    const scope = Vue.effectScope()
    try {
      const { p } = scope.run(() => page({ migration: {
        [endpoint]: async () => { throw new Error('submission failed') },
      } }))
      await flush()
      const state = workflowState(p, kind)
      p.viewMigrate.selected = ['Orders']
      Object.assign(p.objMigrate, { selected: ['orders'], objects: ['indexes'] })
      p.configSummaries[kind] = p.captureConfig(kind)
      await p[launch]()
      assert.equal(state.running, false)
      assert.equal(state.configExpanded, true)
      assert.equal(p.configSummaries[kind], null)
    } finally { scope.stop() }
  })
}

function assertResultsPreserved(p, kind) {
  const state = workflowState(p, kind)
  if (kind === 'views') {
    assert.equal(state.results[0].name, 'OldView')
    assert.equal(state.compatibilityFunctions.failed, 1)
  } else {
    assert.equal(state.finished, true)
    assert.deepEqual(Array.from(state.logs), ['old migration log'])
    assert.equal(state.currentJobId, `old-${kind}`)
    assert.equal((kind === 'data' ? p.dataMigrateResultTab : p.objMigrateResultTab).value, 'report')
    if (kind === 'data') assert.match(p.configSummaries.data.targetDetail, /TargetDb/)
  }
}

test('Oracle source schemas load through the migration-unit API in all workflows without using the service name as a schema', async () => {
  const scope = Vue.effectScope()
  try {
    const requests = []
    const schemas = ['APP', 'MixedCaseSchema', 'EMPTY_APP']
    const { p, calls } = scope.run(() => page({ connections: {
      listConnectionDatabases: async id => { requests.push(id); return { data: schemas } },
    } }))
    Object.assign(p.connections.value[0], { db_type: 'oracle', database: 'ORCLPDB1', username: 'LOGIN_USER' })
    await flush()
    for (const [state, load] of [
      [p.dataMigrate, p.loadSrcDatabases],
      [p.viewMigrate, p.vmLoadSrcDatabases],
      [p.objMigrate, p.omLoadSrcDatabases],
    ]) {
      state.srcDatabase = 'ORCLPDB1'
      await load(1)
      assert.deepEqual(Array.from(state.srcDatabases), schemas)
      assert.equal(state.srcDatabase, '')
      assert.equal(p.connections.value[0].database, 'ORCLPDB1')
    }
    assert.deepEqual(requests, [1, 1, 1])
    assert.equal(calls.schemas.length, 0)
    assert.equal(calls.errors.length, 0)
  } finally { scope.stop() }
})

test('Oracle source schema failures show the backend error and clear previous schema selections in all workflows', async () => {
  const scope = Vue.effectScope()
  try {
    const backendError = '读取 Oracle Schema 列表超时，请检查网络连接和数据库负载'
    const { p, calls } = scope.run(() => page({ connections: {
      listConnectionDatabases: async () => {
        throw { response: { data: { error: backendError } }, message: 'Request failed with status code 504' }
      },
    } }))
    Object.assign(p.connections.value[0], { db_type: 'oracle', database: 'ORCLPDB1' })
    await flush()
    for (const [state, load] of [
      [p.dataMigrate, p.loadSrcDatabases],
      [p.viewMigrate, p.vmLoadSrcDatabases],
      [p.objMigrate, p.omLoadSrcDatabases],
    ]) {
      state.srcDatabase = 'PREVIOUS_APP'
      state.srcDatabases = ['PREVIOUS_APP']
      await load(1)
      assert.equal(state.srcDatabase, '')
      assert.equal(state.srcDatabases.length, 0)
    }
    assert.deepEqual(calls.errors, Array(3).fill(`获取源 Schema 失败: ${backendError}`))
  } finally { scope.stop() }
})

test('saved source database synchronizes all workflows and discards old selections and preflight', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, calls } = scope.run(() => page())
    await flush()
    assert.equal(p.canStartMigration.value, true) // evaluate before the editor mounts
    const editor = p.databaseEditors.editorFor(p.connections.value[0])
    p.viewMigrate.selected = ['OldView']
    p.objMigrate.selected = ['OldTable']
    p.objMigrate.manualTables = 'OldManual'
    p.pgChecks.data = { ready: true }
    editor.setDraft('MixedCaseDb')
    assert.equal(p.canStartMigration.value, false)
    await p.startDataMigration()
    await p.handleMigrateViews()
    await p.startObjectMigration()
    await p.handleExportRoutines()
    await p.runPGCheck('data')
    assert.equal(calls.starts.length, 0)
    assert.equal(calls.exports.length, 0)
    assert.equal(p.pgChecks.data, null)
    await editor.save()
    await flush()
    for (const state of [p.dataMigrate, p.viewMigrate, p.objMigrate]) assert.equal(state.srcDatabase, 'MixedCaseDb')
    assert.equal(p.viewMigrate.selected.length, 0)
    assert.equal(p.objMigrate.selected.length, 0)
    assert.equal(p.objMigrate.manualTables, '')
    assert.deepEqual(Array.from(p.viewMigrate.views), ['View1'])
    assert.deepEqual(Array.from(p.objMigrate.tables), ['Table1'])
    assert.equal(calls.units.length, 0) // real databases do not reload a second migration-unit selector
    await p.handleExportRoutines()
    assert.deepEqual(calls.exports[0], [1, 'MixedCaseDb'])
  } finally { scope.stop() }
})

test('saving a MySQL connection used at both ends updates source and target database without duplicate schema selection', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, calls } = scope.run(() => page())
    p.dataMigrate.dstConnId = 1
    await flush()
    const editor = p.databaseEditors.editorFor(p.connections.value[0])
    editor.setDraft('OtherDb')
    await editor.save()
    await flush()
    assert.equal(p.dataMigrate.srcDatabase, 'OtherDb')
    assert.equal(p.dataMigrate.dstSchema, 'OtherDb')
    assert.equal(calls.schemas.length, 0)
    await p.startDataMigration()
    assert.equal(calls.starts[0].src_database, 'OtherDb')
    assert.equal(calls.starts[0].target_schema, 'OtherDb')
  } finally { scope.stop() }
})

test('PostgreSQL database saves clear the source schema and reject object lists from the previous database', async () => {
  const scope = Vue.effectScope()
  try {
    let finishOld
    const old = new Promise(resolve => { finishOld = resolve })
    const { p } = scope.run(() => page({ connections: { listConnectionViews: () => old } }))
    p.connections.value[0].db_type = 'postgres'
    p.viewMigrate.srcDatabase = 'OldSchema'
    await flush()
    const request = p.vmLoadViews()
    const editor = p.databaseEditors.editorFor(p.connections.value[0])
    editor.setDraft('NewCatalog')
    await editor.save()
    await flush()
    assert.equal(p.viewMigrate.srcDatabase, '')
    assert.deepEqual(Array.from(p.viewMigrate.srcDatabases), ['AppSchema'])
    finishOld({ data: ['WrongView'] })
    await request
    assert.equal(p.viewMigrate.views.length, 0)
    assert.equal(p.connections.value[0].database, 'NewCatalog')
  } finally { scope.stop() }
})

test('changing only the destination schema does not discard a valid source object list', async () => {
  const scope = Vue.effectScope()
  try {
    let finish
    const pending = new Promise(resolve => { finish = resolve })
    const { p } = scope.run(() => page({ connections: { listConnectionViews: () => pending } }))
    await flush()
    const request = p.vmLoadViews()
    p.viewMigrate.dstSchema = 'AnotherSchema'
    finish({ data: ['ValidView'] })
    await request
    assert.deepEqual(Array.from(p.viewMigrate.views), ['ValidView'])
  } finally { scope.stop() }
})

test('schema refreshes preserve migration choices and preflight until the selected source disappears', async () => {
  const scope = Vue.effectScope()
  try {
    let sourceSchemas = ['SourceDb', 'NewSource']
    const { p, calls } = scope.run(() => page({ connections: {
      listConnectionDatabases: async () => ({ data: sourceSchemas }),
      listConnectionSchemas: async () => ({ data: ['public', 'NewTarget'] }),
    } }))
    p.connections.value[0].db_type = 'postgres'
    Object.assign(p.dataMigrate, { mode: 'include', filter: 'Orders' })
    Object.assign(p.viewMigrate, { views: ['LatestOrders'], selected: ['LatestOrders'] })
    Object.assign(p.objMigrate, { tables: ['Orders'], selected: ['Orders'], manualTables: 'OtherTable' })
    const kinds = ['data', 'views', 'objects']
    await flush()
    for (const kind of kinds) p.pgExclusions[kind] = [{ kind: 'table', name: 'Excluded' }]
    await flush()
    for (const kind of kinds) {
      const state = workflowState(p, kind)
      p.pgChecks[kind] = { ready: true }
      await p.refreshSchemas(kind, 'source')
      await p.refreshSchemas(kind, 'target')
      await flush()
      assert.deepEqual(Array.from(state.srcDatabases), ['SourceDb', 'NewSource'])
      assert.deepEqual(Array.from(state.dstSchemas), ['public', 'NewTarget'])
      assert.equal(state.srcDatabase, 'SourceDb')
      assert.equal(state.dstSchema, 'public')
      assert.equal(p.pgChecks[kind]?.ready, true)
      assert.equal(p.pgExclusions[kind][0].name, 'Excluded')
    }
    assert.equal(p.dataMigrate.mode, 'include')
    assert.equal(p.dataMigrate.filter, 'Orders')
    assert.deepEqual(Array.from(p.viewMigrate.selected), ['LatestOrders'])
    assert.deepEqual(Array.from(p.objMigrate.selected), ['Orders'])
    assert.equal(p.objMigrate.manualTables, 'OtherTable')
    assert.equal(calls.warnings.length, 0)

    sourceSchemas = ['NewSource']
    for (const kind of kinds) {
      const state = workflowState(p, kind)
      await p.refreshSchemas(kind, 'source')
      await flush()
      assert.equal(state.srcDatabase, '')
      assert.equal(state.dstSchema, 'public')
      assert.equal(p.pgChecks[kind], null)
      assert.equal(p.pgExclusions[kind].length, 0)
    }
    assert.equal(calls.warnings.length, kinds.length)
    assert.equal(p.dataMigrate.mode, 'all')
    assert.equal(p.dataMigrate.filter, '')
    assert.equal(p.viewMigrate.views.length, 0)
    assert.equal(p.viewMigrate.selected.length, 0)
    assert.equal(p.objMigrate.tables.length, 0)
    assert.equal(p.objMigrate.selected.length, 0)
    assert.equal(p.objMigrate.manualTables, '')
  } finally { scope.stop() }
})

test('manual target refresh respects explicit SQL Server schemas and the Oracle empty selection', async () => {
  const scope = Vue.effectScope()
  try {
    let schemas = ['dbo', 'Custom']
    const { p, calls } = scope.run(() => page({ connections: {
      listConnectionSchemas: async () => ({ data: schemas }),
    } }))
    p.connections.value[1].db_type = 'sqlserver'
    await p.loadDstSchemas(2)
    assert.equal(p.dataMigrate.dstSchema, 'dbo')
    const refreshing = p.refreshSchemas('data', 'target')
    p.dataMigrate.dstSchema = 'Custom'
    await refreshing
    assert.equal(p.dataMigrate.dstSchema, 'Custom')

    schemas = ['dbo']
    p.pgChecks.data = { ready: true }
    await p.refreshSchemas('data', 'target')
    assert.equal(p.dataMigrate.dstSchema, '')
    assert.equal(p.pgChecks.data, null)
    assert.equal(calls.warnings.length, 1)
    p.connections.value[1].db_type = 'oracle'
    schemas = ['LOGIN_USER', 'Custom']
    await p.loadDstSchemas(2)
    await p.refreshSchemas('data', 'target')
    assert.equal(p.dataMigrate.dstSchema, '')
    assert.deepEqual(Array.from(p.dataMigrate.dstSchemas), schemas)
    assert.equal(calls.warnings.length, 1)
  } finally { scope.stop() }
})

for (const [side, fetchList, list, selected, schema] of [
  ['source', 'listConnectionDatabases', 'srcDatabases', 'srcDatabase', 'SourceDb'],
  ['target', 'listConnectionSchemas', 'dstSchemas', 'dstSchema', 'public'],
]) {
  test(`a failed ${side} refresh keeps previous options and can be retried without duplicate requests`, async () => {
    const scope = Vue.effectScope()
    try {
      let attempts = 0, rejectFirst
      const { p, calls } = scope.run(() => page({ connections: {
        [fetchList]: () => {
          if (++attempts === 1) return new Promise((_, reject) => { rejectFirst = reject })
          return Promise.resolve({ data: [schema, 'New'] })
        },
      } }))
      p.connections.value[0].db_type = 'postgres'
      const state = p.viewMigrate
      state[list] = [schema]
      state.selected = ['SomeView']
      await flush()
      p.pgChecks.views = { ready: true }
      const first = p.refreshSchemas('views', side)
      const repeated = p.refreshSchemas('views', side)
      assert.equal(attempts, 1)
      assert.equal(p.schemaListLoading('views', side), true)
      rejectFirst(new Error('database unavailable'))
      await Promise.all([first, repeated])
      assert.equal(p.schemaListLoading('views', side), false)
      assert.match(calls.errors[0], /database unavailable/)
      assert.equal(state[selected], schema)
      assert.deepEqual(Array.from(state[list]), [schema])
      assert.deepEqual(Array.from(state.selected), ['SomeView'])
      assert.equal(p.pgChecks.views.ready, true)
      await p.refreshSchemas('views', side)
      assert.equal(attempts, 2)
      assert.deepEqual(Array.from(state[list]), [schema, 'New'])
    } finally { scope.stop() }
  })
}

test('switching connections during a refresh ignores a late error without stopping the replacement load', async () => {
  const scope = Vue.effectScope()
  try {
    let rejectOld, finishNew
    const { p, calls } = scope.run(() => page({ connections: {
      listConnectionSchemas: id => id === 2
        ? new Promise((_, reject) => { rejectOld = reject })
        : new Promise(resolve => { finishNew = resolve }),
    } }))
    await flush()
    const original = p.refreshSchemas('data', 'target')
    p.connections.value.push({ id: 3, db_type: 'postgres', database: 'OtherDatabase' })
    p.dataMigrate.dstConnId = 3
    const replacement = p.loadDstSchemas(3)
    rejectOld(new Error('wrong database'))
    await original
    assert.equal(calls.errors.length, 0)
    assert.equal(p.schemaListLoading('data', 'target'), true)
    finishNew({ data: ['NewDatabaseSchema'] })
    await replacement
    assert.equal(p.schemaListLoading('data', 'target'), false)
    assert.deepEqual(Array.from(p.dataMigrate.dstSchemas), ['NewDatabaseSchema'])
  } finally { scope.stop() }
})

test('a preflight that starts and finishes during refresh protects its chosen schema and result', async () => {
  const scope = Vue.effectScope()
  try {
    let finishRefresh
    const { p, calls } = scope.run(() => page({ connections: {
      listConnectionSchemas: () => new Promise(resolve => { finishRefresh = resolve }),
    } }))
    await flush()
    p.objMigrate.dstSchemas = ['public']
    const request = p.refreshSchemas('objects', 'target')
    await p.runPGCheck('objects')
    const preflight = p.pgChecks.objects
    assert.ok(preflight)
    finishRefresh({ data: ['NewTarget'] })
    await request
    assert.equal(p.objMigrate.dstSchema, 'public')
    assert.deepEqual(Array.from(p.objMigrate.dstSchemas), ['public'])
    assert.equal(p.pgChecks.objects, preflight)
    assert.equal(calls.warnings.length, 0)
    assert.equal(p.schemaListLoading('objects', 'target'), false)
  } finally { scope.stop() }
})

test('schema responses from before a database save are ignored', async () => {
  const scope = Vue.effectScope()
  try {
    let finishOldSchema
    const oldSchemas = new Promise(resolve => { finishOldSchema = resolve })
    let schemas = 0
    const { p } = scope.run(() => page({
      connections: { listConnectionSchemas: () => ++schemas === 1 ? oldSchemas : Promise.resolve({ data: ['NewSchema'] }) },
    }))
    await flush()
    const oldRequest = p.refreshSchemas('data', 'target')
    const editor = p.databaseEditors.editorFor(p.connections.value[1])
    editor.setDraft('NewTarget')
    await editor.save()
    await flush()
    finishOldSchema({ data: ['OldSchema'] })
    await oldRequest
    assert.deepEqual(Array.from(p.dataMigrate.dstSchemas), ['NewSchema'])
    assert.equal(p.dataMigrate.dstSchema, '')
    assert.equal(p.pgChecks.data, null)
  } finally { scope.stop() }
})

test('completed report and route summary clear after saving a different database', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, calls } = scope.run(() => page())
    await flush()
    await p.startDataMigration()
    const editor = p.databaseEditors.editorFor(p.connections.value[1])
    editor.setDraft('BlockedWhileRunning')
    assert.equal(editor.dirty, false)
    calls.streams[0].message('[STREAM_END]')
    assert.equal(p.dataMigrate.finished, true)
    editor.setDraft('LaterTarget')
    await editor.save()
    await flush()
    assert.equal(p.connections.value[1].database, 'LaterTarget')
    assertResultsCleared(p, 'data')
  } finally { scope.stop() }
})

test('saving an unrelated connection preserves the current workflow preflight', async () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    const other = { id: 3, db_type: 'mysql', database: 'UnrelatedDb' }
    p.connections.value.push(other)
    await flush()
    p.pgChecks.data = { ready: true, marker: 'keep' }
    const editor = p.databaseEditors.editorFor(other)
    editor.setDraft('ChangedElsewhere')
    await editor.save()
    await flush()
    assert.equal(p.pgChecks.data.marker, 'keep')
  } finally { scope.stop() }
})

for (const kind of ['data', 'views', 'objects']) {
  for (const [field, value] of [
    ['srcConnId', 3], ['dstConnId', 4], ['srcDatabase', 'OtherSourceSchema'], ['dstSchema', 'OtherTargetSchema'],
  ]) {
    test(`${kind}: changing ${field} clears completed results`, async () => {
      const scope = Vue.effectScope()
      try {
        const { p } = scope.run(() => page())
        p.connections.value.push(
          { id: 3, db_type: 'mysql', database: 'AnotherSource' },
          { id: 4, db_type: 'postgres', database: 'AnotherTarget' },
        )
        await flush()
        await completedResults(p, kind)
        workflowState(p, kind)[field] = value
        await flush()
        assertResultsCleared(p, kind)
        assert.equal(workflowState(p, kind).running, false)
      } finally { scope.stop() }
    })
  }

  for (const connectionIndex of [0, 1]) {
    test(`${kind}: saving the ${connectionIndex === 0 ? 'source' : 'target'} database clears completed results`, async () => {
      const scope = Vue.effectScope()
      try {
        const { p } = scope.run(() => page())
        await flush()
        await completedResults(p, kind)
        const editor = p.databaseEditors.editorFor(p.connections.value[connectionIndex])
        editor.setDraft(`ChangedDatabase${connectionIndex}`)
        await editor.save()
        await flush()
        assert.equal(p.connections.value[connectionIndex].database, `ChangedDatabase${connectionIndex}`)
        assertResultsCleared(p, kind)
      } finally { scope.stop() }
    })
  }
}

test('drafts, unchanged context, filters, options and unrelated database saves preserve completed results', async () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value.push({ id: 3, db_type: 'mysql', database: 'UnrelatedDb' })
    await flush()
    for (const kind of ['data', 'views', 'objects']) await completedResults(p, kind)
    const editor = p.databaseEditors.editorFor(p.connections.value[0])
    editor.setDraft('UnsavedDatabase')
    await flush()
    for (const kind of ['data', 'views', 'objects']) assertResultsPreserved(p, kind)
    editor.resetDraft()
    for (const state of [p.dataMigrate, p.viewMigrate, p.objMigrate]) {
      Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'SourceDb', dstSchema: 'public' })
    }
    Object.assign(p.dataMigrate, { mode: 'exclude', filter: 'ExampleTable', pageSize: 1000, maxParallel: 2 })
    Object.assign(p.viewMigrate, { search: 'view', lowerCaseNames: false, selected: ['SomeView'] })
    Object.assign(p.objMigrate, { search: 'table', objects: ['indexes'], selected: ['SomeTable'] })
    p.srcEnvFilter.value = 'production'
    p.dstEnvFilter.value = 'development'
    await flush()
    for (const kind of ['data', 'views', 'objects']) assertResultsPreserved(p, kind)
    const unrelatedEditor = p.databaseEditors.editorFor(p.connections.value[2])
    unrelatedEditor.setDraft('ChangedElsewhere')
    await unrelatedEditor.save()
    await flush()
    for (const kind of ['data', 'views', 'objects']) assertResultsPreserved(p, kind)
  } finally { scope.stop() }
})

test('all migration routes and database editors use the workflow context lock', () => {
  const template = descriptor.template.content
  for (const [kind, state] of [['data', 'dataMigrate'], ['views', 'viewMigrate'], ['objects', 'objMigrate']]) {
    for (const field of ['srcConnId', 'dstConnId', 'srcDatabase', 'dstSchema']) {
      const select = Array.from(template.matchAll(/<a-select\b[\s\S]*?>/g)).map(match => match[0]).find(tag => tag.includes(`v-model="${state}.${field}"`))
      assert.ok(select, `${state}.${field} selector exists`)
      assert.ok(select.includes(`:disabled="migrationContextLocked('${kind}')"`), `${state}.${field} locks during execution and preflight`)
    }
    const selections = kind === 'data' ? ['selectedSrc', 'selectedDst'] : kind === 'views' ? ['vmSelectedSrc', 'vmSelectedDst'] : ['omSelectedSrc', 'omSelectedDst']
    for (const selection of selections) {
      const editor = Array.from(template.matchAll(/<DatabaseNameEditor\b[\s\S]*?\/>/g)).map(match => match[0]).find(tag => tag.includes(`:connection="${selection}"`))
      assert.ok(editor?.includes(`:disabled="migrationContextLocked('${kind}')"`), `${selection} editor locks during execution and preflight`)
    }
  }
})

test('execution and preflight lock each workflow context and shared connection database editors', async () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value.push({ id: 3, db_type: 'mysql', database: 'UnrelatedDb' })
    await flush()
    const cases = [
      ...['data', 'views', 'objects'].map(kind => ({ kind, set: value => { workflowState(p, kind).running = value } })),
      ...['data', 'views', 'objects'].map(kind => ({ kind, set: value => { p.pgBusy[kind] = value } })),
      ...['dataMigrationStarting', 'dataMigrationChecking', 'nativeCheckBusy'].map(ref => ({ kind: 'data', set: value => { p[ref].value = value } })),
    ]
    for (const { kind, set } of cases) {
      set(true)
      assert.equal(p.migrationContextLocked(kind), true)
      for (const connection of p.connections.value.slice(0, 2)) {
        assert.equal(p.databaseEditors.isLocked(connection.id), true)
        const editor = p.databaseEditors.editorFor(connection)
        editor.setDraft('BlockedDatabase')
        assert.equal(editor.dirty, false)
      }
      assert.equal(p.databaseEditors.isLocked(3), false)
      set(false)
      assert.equal(p.migrationContextLocked(kind), false)
      assert.equal(p.databaseEditors.isLocked(1), false)
      assert.equal(p.databaseEditors.isLocked(2), false)
    }
  } finally { scope.stop() }
})

test('preflight locks database editing and ignores its response after a programmatic context change', async () => {
  const scope = Vue.effectScope()
  try {
    let finishPreflight
    const { p } = scope.run(() => page({ migration: {
      preflightDataMigration: () => new Promise(resolve => { finishPreflight = resolve }),
    } }))
    await flush()
    const request = p.runPGCheck('data')
    const editor = p.databaseEditors.editorFor(p.connections.value[1])
    editor.setDraft('BlockedTarget')
    assert.equal(editor.dirty, false)
    assert.equal(p.migrationContextLocked('data'), true)
    p.dataMigrate.dstSchema = 'ChangedProgrammatically'
    finishPreflight({ data: { ready: true } })
    await request
    await flush()
    assert.equal(p.pgChecks.data, null)
    assert.equal(p.migrationContextLocked('data'), false)
  } finally { scope.stop() }
})

for (const kind of ['data', 'objects']) {
  test(`${kind}: clearing and resetting detach streams and ignore late events and reports`, async () => {
    const scope = Vue.effectScope()
    try {
      const { p, calls } = scope.run(() => page())
      await flush()
      const state = workflowState(p, kind)
      const connect = kind === 'data' ? p.connectSSE : p.omConnectSSE
      const reset = kind === 'data' ? p.resetDataMigration : p.resetObjectMigration
      state.currentJobId = 'old-job'
      connect('old-job')
      const oldStream = calls.streams[0]
      oldStream.message('old live log')
      assert.equal(state.logs.at(-1), 'old live log')
      p.clearMigrationResults(kind)
      assert.equal(oldStream.closed, true)
      oldStream.message('late old log')
      oldStream.message('[STREAM_END]')
      oldStream.error()
      p.onPGReportLoaded(kind, 'old-job', { preflight: { ready: true } })
      await flush()
      assertResultsCleared(p, kind)

      state.currentJobId = 'new-job'
      state.running = true
      connect('new-job')
      const newStream = calls.streams[1]
      oldStream.message('late old log after reconnect')
      oldStream.message('[STREAM_END]')
      oldStream.error()
      assert.equal(state.running, true)
      assert.equal(newStream.closed, false)
      assert.equal(state.logs.length, 0)
      newStream.message('new live log')
      assert.deepEqual(Array.from(state.logs), ['new live log'])
      reset()
      assert.equal(newStream.closed, false, 'manual reset must not detach an active migration')
      assert.equal(state.running, true)
      newStream.message('[STREAM_END]')
      assert.equal(state.finished, true)
      assert.equal(state.running, false)
      reset()
      assert.equal(newStream.closed, true)
      newStream.message('late log after reset')
      newStream.error()
      await flush()
      assertResultsCleared(p, kind)

      if (kind === 'objects') Object.assign(state, { selected: ['Table1'], objects: ['indexes'] })
      await (kind === 'data' ? p.startDataMigration() : p.startObjectMigration())
      assert.equal(calls.starts.length, 1)
      assert.equal(state.currentJobId, 'job')
      const activeStream = calls.streams.at(-1)
      activeStream.message('fresh task log')
      assert.equal(state.logs.at(-1), 'fresh task log')
      activeStream.message('[STREAM_END]')
      assert.equal(state.finished, true)
      assert.equal(state.running, false)
    } finally { scope.stop() }
  })
}

test('Oracle assessments restore character scaling for launch and reset missing historical options', async () => {
  const result = {
    kind: 'assessment', status: 'done', source_type: 'oracle', target_type: 'postgres',
    config: {
      src_conn_id: 1, dst_conn_id: 2, src_database: 'AppSchema', target_schema: 'public',
      source_catalog: 'SourceDb', target_catalog: 'TargetDb', migrate_content: 'both',
      migrate_mode: 'all', table_filter: '', char_length_multiplier: 1.5, scale_fixed_char: true,
    },
    report: { ready: true },
  }
  const { p, calls } = page({ analysis: { getAnalysisJob: async () => ({ data: result }) } })
  p.connections.value[0].db_type = 'oracle'
  p.supportedPairs.value = [{ source: 'oracle', target: 'postgres' }]
  await p.applyAssessment('preview')
  assert.deepEqual(calls.errors, [])
  assert.deepEqual(calls.starts, [])
  assert.equal(p.dataMigrate.charLengthMultiplier, '1.5')
  assert.equal(p.dataMigrate.scaleFixedChar, true)
  delete result.config.char_length_multiplier
  delete result.config.scale_fixed_char
  await p.applyAssessment('legacy')
  assert.equal(p.dataMigrate.charLengthMultiplier, '1')
  assert.equal(p.dataMigrate.scaleFixedChar, false)
})

test('assessment restores only reviewed table and view inputs without starting the migration', async () => {
  const result = {
    kind: 'assessment', status: 'done', source_type: 'mysql', target_type: 'postgres',
    config: {
      src_conn_id: 1, dst_conn_id: 2, src_database: 'SourceDb', target_schema: 'public',
      source_catalog: 'SourceDb', target_catalog: 'TargetDb', migrate_content: 'schema_only',
      migrate_mode: 'include', table_filter: 'customer*', lower_case_names: true,
      migrate_triggers: false, view_names: ['View1'],
    },
    report: { ready: true },
  }
  const { p, calls } = page({ analysis: { getAnalysisJob: async (kind, id) => {
    assert.equal(kind, 'assessment')
    assert.equal(id, 'preview')
    return { data: result }
  } } })
  p.supportedPairs.value = [{ source: 'mysql', target: 'postgres', supports_view_migration: true, supports_triggers: true }]
  await p.applyAssessment('preview')
  assert.equal(p.dataMigrate.mode, 'include')
  assert.equal(p.dataMigrate.filter, 'customer*')
  assert.equal(p.dataMigrate.content, 'schema_only')
  assert.equal(p.dataMigrate.migrateTriggers, false)
  assert.deepEqual([...p.viewMigrate.selected], ['View1'])
  assert.equal(p.pgChecks.data, null)
  assert.deepEqual(calls.starts, [])
  assert.deepEqual(calls.errors, [])
  result.config.target_schema = 'missing'
  await p.applyAssessment('preview')
  assert.equal(p.canStartMigration.value, false)
  assert.equal(p.dataMigrate.srcConnId, undefined)
  assert.equal(calls.errors.length, 1)
  assert.deepEqual(calls.starts, [])
})

function scopedAssessment(overrides = {}) {
  const config = {
    src_conn_id: 1, dst_conn_id: 2, src_database: 'sales', target_schema: 'sales',
    source_catalog: 'input', target_catalog: 'orders', migrate_content: 'both',
    migrate_mode: 'include', table_filter: 'customer*', overwrite_existing: true,
    view_names: ['v_orders'],
    scope: {
      source_catalog: 'input', target_catalog: 'orders', source_schema: 'sales', target_schema: 'sales',
      source_default_catalog: 'SourceDb', target_default_catalog: 'TargetDb',
      source_fingerprint: 'origin1', target_fingerprint: 'origin2',
    },
  }
  const job = { kind: 'assessment', status: 'done', source_type: 'postgres', target_type: 'postgres', config }
  const views = [], checks = []
  const { p, calls } = page({
    analysis: { getAnalysisJob: async (type, id, options) => {
      assert.equal(type, 'assessment')
      assert.equal(id, 'report')
      assert.equal(options.forMigration, true)
      return { data: job }
    } },
    connections: {
      listConnectionDatabases: async () => ({ data: ['sales', 'public'] }),
      listConnectionSchemas: async () => ({ data: ['sales', 'dbo'] }),
      listConnectionViews: async (...args) => { views.push(args); return { data: ['v_orders', 'other'] } },
    },
    migration: { preflightDataMigration: async body => {
      checks.push(JSON.parse(JSON.stringify(body)))
      return { data: { ready: true, issues: [], objects: [] } }
    } },
    ...overrides,
  })
  p.connections.value[0].db_type = 'postgres'
  p.supportedPairs.value = [{ source: 'postgres', target: 'postgres', supports_view_migration: true }]
  return { p, calls, job, config, checks, views }
}

test('temporary assessment scopes round-trip through preflight, confirmation and exactly one table launch', async t => {
  const fx = Vue.effectScope()
  t.after(() => fx.stop())
  const { p, calls, config, checks } = fx.run(() => scopedAssessment())
  await p.applyAssessment('report')
  assert.deepEqual(calls.errors, [])
  assert.equal(calls.starts.length, 0)
  assert.equal(p.scopeChanged('data'), false)
  assert.equal(p.dataMigrate.overwriteExisting, true)
  assert.equal(p.dataMigrate.filter, 'customer*')
  assert.equal(p.captureConfig('data').target, 'target / orders / sales')
  await p.runPGCheck('data')
  assert.deepEqual(checks[0].scope, config.scope)
  p.pgExclusions.data = [{ kind: 'table', name: 'customer1' }]
  p.requestDataMigration()
  assert.equal(p.dataMigrationConfirmVisible.value, true)
  const selection = p.taskScopes.data
  await selection.dst.selectCatalog('archive')
  assert.equal(p.dataMigrationConfirmVisible.value, false)
  await p.confirmDataMigration()
  assert.equal(calls.starts.length, 0)
  assert.equal(p.canStartMigration.value, false)
  assert.equal(p.dataMigrate.filter, 'customer*')
  assert.equal(p.pgChecks.data, null)
  assert.equal(p.pgExclusions.data.length, 0)
  assert.equal(p.dataMigrate.overwriteExisting, false)
  selection.dst.selectSchema('sales')
  await flush()
  assert.equal(p.scopeChanged('data'), true)
  assert.equal(p.scopeChanged('views'), false)
  assert.equal(p.captureConfig('views').target, 'target / orders / sales')
  assert.equal(p.captureConfig('data').target, 'target / archive / sales')
  await p.runPGCheck('data')
  p.requestDataMigration()
  await p.confirmDataMigration()
  assert.equal(checks.length, 2)
  assert.equal(calls.starts.length, 1)
  assert.deepEqual(calls.starts[0].scope, { ...config.scope, target_catalog: 'archive' })
  assert.deepEqual(checks[1].scope, calls.starts[0].scope)
  assert.equal(config.scope.target_catalog, 'orders')
  assert.equal(p.connections.value[1].database, 'TargetDb')
  assert.equal(p.configSummaries.data.target, 'target / archive / sales')
})

test('temporary SQL Server schemas keep src_database as the catalog and submit only reselected views', async t => {
  const fx = Vue.effectScope()
  t.after(() => fx.stop())
  const { p, calls, job, config, views } = fx.run(() => scopedAssessment())
  job.source_type = p.connections.value[0].db_type = 'sqlserver'
  p.supportedPairs.value[0].source = 'sqlserver'
  config.src_database = 'input'
  await p.applyAssessment('report')
  assert.deepEqual(calls.errors, [])
  assert.deepEqual(Array.from(p.viewMigrate.selected), ['v_orders'])
  assert.equal(views.at(-1)[3].source_schema, 'sales')
  const view = p.taskScopes.views
  await view.dst.selectCatalog('archive')
  view.dst.selectSchema('sales')
  await flush()
  assert.deepEqual(Array.from(p.viewMigrate.selected), ['v_orders'])
  view.src.selectSchema('dbo')
  await flush()
  assert.equal(p.viewMigrate.selected.length, 0)
  assert.equal(p.vmCanMigrate.value, false)
  assert.equal(views.at(-1)[3].catalog, 'input')
  assert.equal(views.at(-1)[3].source_schema, 'dbo')
  p.viewMigrate.selected = ['other']
  assert.equal(p.pgRequest('views').scope.source_schema, 'dbo')
  await p.handleMigrateViews()
  assert.deepEqual(calls.starts[0].view_names, ['other'])
  assert.equal(calls.starts[0].src_database, 'input')
  assert.equal(calls.starts[0].scope.source_schema, 'dbo')
  assert.equal(calls.starts[0].scope.target_catalog, 'archive')
  assert.equal(p.dataMigrationRequest().scope.source_schema, 'sales')
  assert.equal(p.dataMigrationRequest().scope.target_catalog, 'orders')
  assert.equal(p.captureConfig('data').source, 'source / input / sales')
  assert.equal(p.dataMigrate.filter, 'customer*')
  p.dataMigrate.mode = 'all'
  assert.equal(p.captureConfig('data').scope, '源 Schema sales 内全部表')
  await p.handleExportRoutines()
  assert.equal(calls.exports[0][3].source_schema, 'sales')
})

test('a changed MongoDB database resets overwrite and binds both checks and launch to the new target', async t => {
  const fx = Vue.effectScope()
  t.after(() => fx.stop())
  const { p, calls, job, config, checks } = fx.run(() => scopedAssessment())
  job.target_type = p.connections.value[1].db_type = 'mongodb'
  p.supportedPairs.value[0].target = 'mongodb'
  config.view_names = []
  config.scope.target_schema = config.target_schema = ''
  config.mongo_write_mode = 'overwrite'
  await p.applyAssessment('report')
  assert.deepEqual(calls.errors, [])
  assert.equal(p.dataMigrate.mongoWriteMode, 'overwrite')
  await p.taskScopes.data.dst.selectCatalog('archive')
  assert.equal(p.dataMigrate.mongoWriteMode, 'protect')
  assert.equal(p.captureConfig('data').target, 'target / archive')
  await flush()
  await p.runPGCheck('data')
  p.requestDataMigration()
  await p.confirmDataMigration()
  assert.equal(checks.length, 1)
  assert.equal(calls.starts.length, 1)
  assert.equal(checks[0].mongo_expected_target.database, 'archive')
  assert.deepEqual(checks[0].mongo_expected_target, calls.starts[0].mongo_expected_target)
  assert.deepEqual(checks[0].scope, calls.starts[0].scope)
  assert.equal(calls.starts[0].scope.target_catalog, 'archive')
  assert.equal(calls.starts[0].scope.target_schema, '')
  assert.equal(calls.starts[0].mongo_write_mode, 'protect')
})

test('switching view connections retains only verified views and synchronizes same-name catalogs across products', async t => {
  const fx = Vue.effectScope()
  t.after(() => fx.stop())
  const { p, calls, views } = fx.run(() => scopedAssessment())
  await p.applyAssessment('report')
  p.connections.value.push({ id: 3, db_type: 'mysql', database: 'input', scope_fingerprint: 'next-token' })
  p.viewMigrate.dstConnId = 3
  await p.vmLoadDstSchemas(3)
  await flush()
  assert.equal(views.at(-1)[2], 'mysql')
  assert.deepEqual(Array.from(p.viewMigrate.selected), ['v_orders'])
  assert.equal(p.pgRequest('views').scope.target_schema, '')
  p.taskScopes.views.src.selectSchema('')
  p.viewMigrate.search = 'old'
  p.viewMigrate.srcConnId = 3
  await p.vmLoadSrcDatabases(3)
  await flush()
  assert.equal(p.viewMigrate.search, '')
  assert.equal(p.viewMigrate.selected.length, 0)
  assert.equal(p.viewMigrate.srcDatabase, 'input')
  assert.equal(p.pgRequest('views').scope.source_schema, '')
  assert.equal(calls.starts.length, 0)
})

for (const mode of ['include', 'exclude']) {
  test(`changing the temporary source never widens ${mode} to all tables`, async t => {
    const fx = Vue.effectScope()
    t.after(() => fx.stop())
    const { p, calls, config } = fx.run(() => scopedAssessment())
    config.migrate_mode = mode
    await p.applyAssessment('report')
    p.taskScopes.data.src.selectSchema('public')
    assert.equal(p.dataMigrate.mode, mode)
    assert.equal(p.dataMigrate.filter, '')
    assert.equal(p.canStartMigration.value, false)
    await p.startDataMigration()
    assert.equal(calls.starts.length, 0)
    p.dataMigrate.filter = 'chosen'
    await p.taskScopes.data.src.selectCatalog('new')
    p.taskScopes.data.src.selectSchema('sales')
    assert.equal(p.dataMigrate.filter, '')
    assert.equal(p.canStartMigration.value, false)
    p.dataMigrate.filter = 'orders'
    assert.equal(p.canStartMigration.value, true)
    p.connections.value.push({ id: 3, db_type: 'postgres', database: 'next', scope_fingerprint: 'next-token' })
    p.dataMigrate.srcConnId = 3
    await p.loadSrcDatabases(3)
    assert.equal(p.taskScopes.data.src.fingerprint, 'next-token')
    assert.equal(p.dataMigrationRequest().scope.source_default_catalog, 'next')
    assert.equal(p.dataMigrationRequest().scope.target_fingerprint, 'origin2')
  })
}

test('unavailable assessed namespaces block handoff and never fall back to connection defaults', async t => {
  const fx = Vue.effectScope()
  t.after(() => fx.stop())
  const { p, calls } = fx.run(() => scopedAssessment({ connections: {
    listConnectionDatabases: async () => ({ data: ['public'] }),
  } }))
  await p.applyAssessment('report')
  assert.equal(p.canStartMigration.value, false)
  assert.equal(p.vmCanMigrate.value, false)
  assert.equal(calls.starts.length, 0)
  assert.match(calls.errors[0], /sales/)
})
