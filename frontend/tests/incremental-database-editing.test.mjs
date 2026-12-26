import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

const { descriptor } = parse(readFileSync(new URL('../src/views/IncrementalMigrationPanel.vue', import.meta.url), 'utf8'))
const source = ts.transpileModule(`${descriptor.scriptSetup.content}
  export { form, schemas, loadSchemas, schemaLoad, ready, checking, starting, preflightResult, missingTableModalVisible,
    selectedMissingTables, targetConnections, isDamengTarget, preflight, start, retryAfterRepair, excludeMissingAndRetry,
    expanded, submittedJob, requestError, preflightGroups };`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText

const flushPromises = () => new Promise(resolve => setImmediate(resolve))

const deferred = () => {
  let resolve, reject
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

function panel(overrides = {}) {
  const props = Vue.reactive({ connections: [
    { id: 1, db_type: 'mysql', database: 'SourceCase', host: 'source' },
    { id: 2, db_type: 'postgres', database: 'TargetCase', host: 'target' },
    { id: 3, db_type: 'postgres', database: 'OtherTarget', host: 'other-target' },
  ] })
  const blocked = Vue.reactive(new Set())
  const locks = new Map()
  const checks = [], starts = [], errors = [], warnings = [], successes = [], lifecycle = {}
  const store = {
    isBlocked: id => blocked.has(id),
    acquireLock: ids => {
      for (const id of ids) locks.set(id, (locks.get(id) || 0) + 1)
      return () => { for (const id of ids) locks.set(id, locks.get(id) - 1) }
    },
  }
  const context = {
    exports: {},
    defineProps: () => props,
    require: id => {
      if (id === 'vue') return { ...Vue, onUnmounted: fn => { lifecycle.unmount = fn } }
      if (id === '@/composables/connectionDatabaseEditors') return { useConnectionDatabaseEditors: () => store }
      if (id === '@/api/connections') return {
        listConnectionSchemas: overrides.schemas || (async () => ({ data: ['public'] })),
      }
      if (id === '@/api/migration') return {
        preflightIncremental: request => {
          checks.push(structuredClone(JSON.parse(JSON.stringify(request))))
          return overrides.preflight ? overrides.preflight(request) : Promise.resolve({ data: { ok: true } })
        },
        startIncremental: request => {
          starts.push(structuredClone(JSON.parse(JSON.stringify(request))))
          return overrides.start ? overrides.start(request) : Promise.resolve({ data: {} })
        },
      }
      if (id === '@arco-design/web-vue') return {
        Message: {
          error: value => errors.push(value),
          warning: value => warnings.push(value),
          success: value => successes.push(value),
        },
        Modal: { error: value => errors.push(value.content) },
      }
      throw new Error(`Unexpected import ${id}`)
    },
  }
  vm.runInNewContext(source, context)
  const p = context.exports
  Object.assign(p.form, { src_conn_id: 1, dst_conn_id: 2, target_schema: 'public' })
  return { p, props, blocked, locks, checks, starts, errors, warnings, successes, lifecycle }
}

async function withPanel(run, overrides) {
  const scope = Vue.effectScope()
  try { await run(scope.run(() => panel(overrides))) } finally { scope.stop() }
}

test('Dameng is selectable and sends fixed uppercase naming without changing other targets', async () => {
  await withPanel(async ({ p, props, checks, starts }) => {
    props.connections.push({ id: 4, db_type: 'dameng', database: 'DMTEST', host: 'dm-target' })
    props.connections.push({ id: 5, db_type: 'oracle', database: 'ORA', host: 'unsupported-target' })
    assert.ok(p.targetConnections.value.some(connection => connection.id === 4))
    assert.ok(!p.targetConnections.value.some(connection => connection.id === 5))
    p.form.dst_conn_id = 4
    await flushPromises()
    assert.equal(p.isDamengTarget.value, true)
    assert.deepEqual(Array.from(p.schemas.value), ['DMTEST'])
    p.form.target_schema = 'DMTEST'
    p.form.lower_case_names = true
    await p.preflight()
    await p.start()
    assert.equal(checks.at(-1).dst_conn_id, 4)
    assert.equal(checks.at(-1).target_schema, 'DMTEST')
    assert.equal(checks.at(-1).lower_case_names, false)
    assert.equal(starts.at(-1).lower_case_names, false)
    p.form.dst_conn_id = 2
    await flushPromises()
    p.form.target_schema = 'public'
    assert.equal(p.isDamengTarget.value, false)
    await p.preflight()
    assert.equal(checks.at(-1).lower_case_names, true)
  }, { schemas: async id => ({ data: id === 4 ? ['DMTEST'] : ['public'] }) })
})

test('incremental database saves synchronize source names and invalidate schemas, exclusions and preflight', async () => {
  await withPanel(async ({ p, props, checks }) => {
    assert.equal(p.form.src_database, 'SourceCase')
    assert.equal(p.ready.value, true)
    await p.preflight()
    assert.equal(p.preflightResult.value.ok, true)
    p.form.excluded_tables = ['OldTable']
    p.preflightResult.value = { ok: true }
    p.missingTableModalVisible.value = true
    p.selectedMissingTables.value = ['OldTable']
    props.connections[0] = { ...props.connections[0], database: 'NewSourceCase' }
    assert.equal(p.form.src_database, 'NewSourceCase')
    assert.equal(p.preflightResult.value, null)
    assert.equal(p.form.excluded_tables.length, 0)
    assert.equal(p.missingTableModalVisible.value, false)
    assert.equal(p.selectedMissingTables.value.length, 0)
    props.connections[1] = { ...props.connections[1], database: 'NewTargetCase' }
    assert.equal(p.form.target_schema, '')
    assert.equal(p.schemas.value.length, 0)
    assert.equal(p.ready.value, false)
    await flushPromises()
    assert.deepEqual(Array.from(p.schemas.value), ['public'])
    p.form.target_schema = 'new_schema'
    await p.preflight()
    assert.equal(checks.at(-1).src_database, 'NewSourceCase')
    assert.equal(checks.at(-1).target_schema, 'new_schema')
  })
})

test('changing either database or connection resets the selected table scope', async () => {
  for (const change of [
    ({ props }) => { props.connections[0].database = 'NewSourceCase' },
    ({ props }) => { props.connections[1] = { ...props.connections[1], database: 'NewTargetCase' } },
    ({ p, props }) => {
      props.connections.push({ ...props.connections[0], id: 4 })
      p.form.src_conn_id = 4
    },
    ({ p }) => { p.form.dst_conn_id = 3 },
    ({ props }) => { props.connections[0].host = 'another-source-host' },
    ({ props }) => { props.connections[1].username = 'another-owner' },
  ]) {
    await withPanel(async context => {
      const { p } = context
      p.form.migrate_mode = 'include'
      p.form.table_filter = 'OldTable,*History'
      change(context)
      assert.equal(p.form.table_filter, '')
      assert.equal(p.form.migrate_mode, 'all')
    })
  }
})

test('connection display-name and environment refreshes preserve the selected table scope', async () => {
  await withPanel(async ({ p, props }) => {
    p.form.migrate_mode = 'exclude'
    p.form.table_filter = 'AuditLog,*History'
    props.connections[0] = { ...props.connections[0], name: 'Renamed source', env: 'production' }
    props.connections[1].name = 'Renamed target'
    assert.equal(p.form.table_filter, 'AuditLog,*History')
    assert.equal(p.form.migrate_mode, 'exclude')
  })
})

test('dirty or saving databases immediately invalidate preflight and prevent checks, retries and starts', async () => {
  await withPanel(async ({ p, blocked, checks, starts }) => {
    await p.preflight()
    assert.equal(p.preflightResult.value.ok, true)
    blocked.add(2)
    assert.equal(p.ready.value, false)
    assert.equal(p.preflightResult.value, null)
    // Even a stale result or programmatic invocation cannot bypass the guard.
    p.preflightResult.value = { ok: true }
    await p.preflight()
    await p.retryAfterRepair()
    await p.excludeMissingAndRetry()
    await p.start()
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 0)
    blocked.delete(2)
    await p.preflight()
    await p.start()
    assert.equal(checks.length, 2)
    assert.equal(starts.length, 1)
    assert.equal(starts[0].src_database, 'SourceCase')
    assert.equal(p.preflightResult.value, null)
  })
})

test('a late schema response cannot replace the list from a newly selected target or saved catalog', async () => {
  const requests = []
  await withPanel(async ({ p, props }) => {
    p.form.dst_conn_id = 3
    requests[1].resolve({ data: ['current_schema'] })
    await flushPromises()
    p.form.target_schema = 'current_schema'
    requests[0].resolve({ data: ['old_schema'] })
    await flushPromises()
    assert.deepEqual(Array.from(p.schemas.value), ['current_schema'])
    assert.equal(p.form.target_schema, 'current_schema')
    props.connections[2].database = 'SavedCatalog'
    assert.equal(p.form.target_schema, '')
    requests[2].resolve({ data: ['saved_schema'] })
    await flushPromises()
    assert.deepEqual(Array.from(p.schemas.value), ['saved_schema'])
  }, { schemas: () => { const request = deferred(); requests.push(request); return request.promise } })
})

test('refreshing incremental target schemas adds new options and preserves a valid preflight and exclusions', async () => {
  const requests = []
  await withPanel(async ({ p, checks, starts }) => {
    requests[0].resolve({ data: ['public'] })
    await flushPromises()
    p.form.excluded_tables = ['Audit']
    await p.preflight()
    const result = p.preflightResult.value
    const refresh = p.loadSchemas('refresh')
    assert.equal(p.ready.value, false)
    await p.loadSchemas('refresh')
    await p.preflight()
    await p.start()
    assert.equal(requests.length, 2)
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 0)
    requests[1].resolve({ data: ['public', 'NewSchema'] })
    await refresh
    assert.deepEqual(Array.from(p.schemas.value), ['public', 'NewSchema'])
    assert.equal(p.form.target_schema, 'public')
    assert.deepEqual(Array.from(p.form.excluded_tables), ['Audit'])
    assert.equal(p.preflightResult.value, result)
    assert.equal(p.ready.value, true)
  }, { schemas: () => { const request = deferred(); requests.push(request); return request.promise } })
})

test('a failed manual refresh preserves the selected schema until a successful refresh shows it is gone', async () => {
  const requests = []
  await withPanel(async ({ p, errors, warnings }) => {
    requests[0].resolve({ data: ['public'] })
    await flushPromises()
    p.form.excluded_tables = ['Audit']
    await p.preflight()
    let refresh = p.loadSchemas('refresh')
    requests[1].reject({ response: { data: { error: '网络错误' } } })
    await refresh
    assert.deepEqual(errors, ['网络错误'])
    assert.deepEqual(Array.from(p.schemas.value), ['public'])
    assert.equal(p.form.target_schema, 'public')
    assert.equal(p.preflightResult.value.ok, true)
    refresh = p.loadSchemas('refresh')
    requests[2].resolve({ data: ['NewSchema'] })
    await refresh
    assert.deepEqual(Array.from(p.schemas.value), ['NewSchema'])
    assert.equal(p.form.target_schema, '')
    assert.equal(p.form.excluded_tables.length, 0)
    assert.equal(p.preflightResult.value, null)
    assert.match(warnings[0], /public/)
  }, { schemas: () => { const request = deferred(); requests.push(request); return request.promise } })
})

test('a stale refresh cannot clear the selection or loading state of the next connection', async () => {
  const requests = []
  await withPanel(async ({ p, errors }) => {
    requests[0].resolve({ data: ['public'] })
    await flushPromises()
    const refresh = p.loadSchemas('refresh')
    p.form.dst_conn_id = 3
    requests[1].reject({ response: { data: { error: '旧连接已关闭' } } })
    await refresh
    assert.equal(p.schemaLoad.value, 'connection')
    assert.deepEqual(errors, [])
    requests[2].resolve({ data: ['OtherSchema'] })
    await flushPromises()
    assert.deepEqual(Array.from(p.schemas.value), ['OtherSchema'])
    assert.equal(p.schemaLoad.value, undefined)
  }, { schemas: () => { const request = deferred(); requests.push(request); return request.promise } })
})

test('old successful or failed preflights cannot overwrite newer configuration and locks are released', async () => {
  const requests = []
  await withPanel(async ({ p, props, locks, errors }) => {
    const oldCheck = p.preflight()
    assert.equal(locks.get(1), 1)
    assert.equal(locks.get(2), 1)
    props.connections[0].database = 'NewSource'
    assert.equal(p.checking.value, false)
    const currentCheck = p.preflight()
    assert.equal(locks.get(1), 2)
    requests[1].resolve({ data: { ok: true, marker: 'current' } })
    await currentCheck
    requests[0].resolve({ data: { ok: false, missing_target_tables: [{ source_table: 'stale' }] } })
    await oldCheck
    assert.equal(p.preflightResult.value.marker, 'current')
    assert.equal(p.missingTableModalVisible.value, false)
    assert.equal(p.checking.value, false)
    assert.equal(locks.get(1), 0)
    const lateFailure = p.preflight()
    p.form.table_filter = 'new-*'
    requests[2].reject({ response: { data: { error: 'stale error', preflight: { ok: false } } } })
    await lateFailure
    assert.equal(p.preflightResult.value, null)
    assert.equal(errors.length, 0)
    assert.equal(locks.get(2), 0)
  }, { preflight: () => { const request = deferred(); requests.push(request); return request.promise } })
})

test('incremental start locks both connections until its snapshot request completes', async () => {
  const pending = deferred()
  await withPanel(async ({ p, locks, starts, props }) => {
    await p.start()
    assert.equal(starts.length, 0)
    await p.preflight()
    const running = p.start()
    assert.equal(p.starting.value, true)
    assert.equal(locks.get(1), 1)
    assert.equal(locks.get(2), 1)
    await p.start()
    assert.equal(starts.length, 1)
    props.connections[0].database = 'LaterDatabase'
    assert.equal(starts[0].src_database, 'SourceCase')
    pending.resolve({ data: {} })
    await running
    assert.equal(p.starting.value, false)
    assert.equal(locks.get(1), 0)
    assert.equal(locks.get(2), 0)
  }, { start: () => pending.promise })
})

test('unmounted incremental panels discard pending schema and preflight results', async () => {
  const schema = deferred(), check = deferred()
  await withPanel(async ({ p, lifecycle, successes, locks }) => {
    const checking = p.preflight()
    lifecycle.unmount()
    schema.resolve({ data: ['stale'] })
    check.resolve({ data: { ok: true } })
    await checking
    assert.equal(p.schemas.value.length, 0)
    assert.equal(p.preflightResult.value, null)
    assert.equal(successes.length, 0)
    assert.equal(locks.get(1), 0)
  }, { schemas: () => schema.promise, preflight: () => check.promise })
})


test('a connection conflict during start requires a new preflight and releases editor locks', async () => {
  await withPanel(async ({ p, locks, starts, errors }) => {
    await p.preflight()
    await p.start()
    assert.equal(p.preflightResult.value, null)
    assert.equal(p.starting.value, false)
    assert.equal(locks.get(1), 0)
    assert.equal(locks.get(2), 0)
    assert.deepEqual(errors, ['连接已变更，请重新预检'])
    assert.equal(p.expanded.value, true)
    assert.equal(p.requestError.value, errors[0])
    await p.start()
    assert.equal(starts.length, 1)
  }, { start: async () => { throw { response: { status: 409, data: { error: '连接已变更，请重新预检' } } } } })
})

test('only a confirmed incremental job collapses settings and its snapshot stays independent of edits', async () => {
  const pending = deferred()
  await withPanel(async ({ p, props }) => {
    props.connections[0].name = 'Orders'
    Object.assign(p.form, { migrate_mode: 'include', table_filter: 'Order*', start_mode: 'incremental_only', start_gtid: 'uuid:1-100' })
    p.form.excluded_tables = ['OrderArchive']
    await p.preflight()
    const running = p.start()
    assert.equal(p.expanded.value, true)
    assert.equal(p.submittedJob.value, undefined)
    pending.resolve({ data: { job_id: 'cdc-1' } })
    await running
    assert.equal(p.expanded.value, false)
    assert.equal(p.preflightResult.value, null)
    assert.equal(p.submittedJob.value.id, 'cdc-1')
    assert.match(p.submittedJob.value.target, /TargetCase.*public/)
    assert.match(p.submittedJob.value.content, /GTID/)
    p.expanded.value = true
    p.form.table_filter = 'Other*'
    props.connections[0].name = 'Updated'
    assert.equal(p.submittedJob.value.source, 'Orders / SourceCase')
    assert.match(p.submittedJob.value.scopeDetail, /Order\*.*OrderArchive/)
    await p.preflight()
    assert.equal(p.submittedJob.value, undefined)
    assert.equal(p.expanded.value, true)
  }, { start: () => pending.promise })
})

test('late start success preserves newer edits and a response without a job ID never collapses', async () => {
  const pending = deferred()
  await withPanel(async ({ p }) => {
    await p.preflight()
    const running = p.start()
    p.form.target_schema = 'new_target'
    pending.resolve({ data: { job_id: 'cdc-old' } })
    await running
    assert.equal(p.expanded.value, true)
    assert.equal(p.form.target_schema, 'new_target')
    assert.match(p.submittedJob.value.target, /public/)
  }, { start: () => pending.promise })
  await withPanel(async ({ p }) => {
    await p.preflight()
    await p.start()
    assert.equal(p.expanded.value, true)
    assert.equal(p.submittedJob.value, undefined)
    assert.match(p.requestError.value, /未收到任务编号/)
  })
})

test('failed launch rechecks show every issue, require explicit missing-table exclusion and support restoring all', async () => {
  const rows = Array.from({ length: 500 }, (_, index) => ({ name: 'Orders_' + index, locator_strategy: 'full_row' }))
  const result = {
    ok: false, tables: rows,
    missing_target_tables: rows.map(({ name }) => ({ source_table: name, target_schema: 'public', target_table: name })),
    errors: rows.map(({ name }) => 'Missing ' + name), warnings: rows.map(({ name }) => 'Warning ' + name),
  }
  await withPanel(async ({ p, checks, starts }) => {
    await p.preflight()
    await p.start()
    assert.equal(p.expanded.value, true)
    assert.equal(p.preflightResult.value.ok, false)
    assert.equal(p.missingTableModalVisible.value, true)
    assert.equal(p.selectedMissingTables.value.length, 0)
    assert.equal(p.preflightGroups.value.length, 3)
    for (const group of p.preflightGroups.value) {
      assert.equal(group.items.length, 500)
      assert.match(group.items[0], /Orders_0$/)
      assert.match(group.items.at(-1), /Orders_499$/)
    }
    await p.start()
    assert.equal(starts.length, 1)
    p.selectedMissingTables.value = ['Orders_0', 'Orders_499']
    await p.excludeMissingAndRetry()
    assert.deepEqual(checks.at(-1).excluded_tables, ['Orders_0', 'Orders_499'])
    assert.equal(p.missingTableModalVisible.value, false)
    assert.equal(p.requestError.value, '')
    await p.retryAfterRepair()
    assert.deepEqual(checks.at(-1).excluded_tables, [])
  }, { start: async () => { throw { response: { status: 400, data: { error: '增量迁移预检未通过', preflight: result } } } } })
})

test('only the selected MySQL start position reaches preflight and submission', async () => {
  await withPanel(async ({ p, checks, starts }) => {
    const gtid = 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-5'
    Object.assign(p.form, { start_mode: 'incremental_only', position_mode: 'gtid', start_gtid: gtid, start_file: 'mysql.001', start_position: 123 })
    await p.preflight()
    assert.equal(checks.at(-1).start_gtid, gtid)
    assert.equal(checks.at(-1).start_file, undefined)
    assert.equal(checks.at(-1).start_position, undefined)
    p.form.position_mode = 'file'
    await p.preflight()
    await p.start()
    for (const req of [checks.at(-1), starts.at(-1)]) {
      assert.equal(req.start_gtid, undefined)
      assert.equal(req.start_file, 'mysql.001')
      assert.equal(req.start_position, 123)
    }
    p.form.start_mode = 'full_then_cdc'
    await p.preflight()
    assert.equal(checks.at(-1).position_mode, 'auto')
    assert.equal(checks.at(-1).start_file, undefined)
    assert.equal(checks.at(-1).start_gtid, undefined)
  })
})
