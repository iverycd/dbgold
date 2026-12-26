import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'
import { Select } from '@arco-design/web-vue'

const { descriptor } = parse(readFileSync(new URL('../src/views/SchemaCompareView.vue', import.meta.url), 'utf8'))
const { outputText } = ts.transpileModule(`${descriptor.scriptSetup.content}
  export { form, plan, planUsed, rows, selectedKeys, missingDependencies, selectedChanges, canPreview,
    previewVisible, compareError, canCompare, applyResults, applyError, loadSetup, selectConnection, runCompare, openPreview,
    selectDependencies, runApply, selectCatalog, scopeName, lists, tableList, loadTables, loadNamespaces,
    loadCatalogs, hasDatabase, schemaListReady, selectedNamespace, sideConnections, sqlText,
    preserveCaseAllowed, damengPG, damengMapping, caseModeHint, caseModeLabel, selectedTableCount,
    openChangeList, listVisible, listScope, clearListFilters, visibleRows, focusedIDs, clock, manualReasons,
    job, running, elapsed, showJobDetails, previewNotice, refresh, cancelJob, cancelling, recheck, canRecheck, readOnly, readOnlyMessage, restoreJob, editScope,
    openDetails, activeChange, detailVisible, changeError, definitions, loadingChange };`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
})

const connections = [
  { id: 1, db_type: 'mysql' }, { id: 2, db_type: 'postgres' }, { id: 3, db_type: 'oracle' },
  { id: 4, db_type: 'dameng' }, { id: 5, db_type: 'vastbase' },
  { id: 6, db_type: 'gaussdb' }, { id: 7, db_type: 'highgo' }, { id: 8, db_type: 'gbase' },
  { id: 9, db_type: 'seabox' }, { id: 10, db_type: 'kingbase' }, { id: 11, db_type: 'gbase8a' },
]
const pgTypes = ['postgres', 'vastbase', 'gaussdb', 'highgo', 'gbase', 'seabox', 'kingbase']
const compareTypes = ['mysql', 'dameng', ...pgTypes]
const allPairs = compareTypes.flatMap(source => compareTypes.map(target => ({ source, target })))
const connectionID = type => connections.find(conn => conn.db_type === type).id
function utility(name, imports = {}) {
  const context = { exports: {}, require: id => imports[id] }
  vm.runInNewContext(ts.transpileModule(readFileSync(new URL('../src/utils/' + name + '.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText, context)
  return context.exports
}
const databaseUtils = utility('connectionDatabase')
const typeDiff = utility('schemaTypeDiff')
const textDiff = utility('schemaTextDiff')
const keyDiff = utility('schemaKeyDiff', { './schemaTextDiff': textDiff })
const objectReview = utility('schemaObjectReview')

const changes = [
  { id: 'fk', table: 'orders', kind: 'foreign', status: 'applicable', depends_on: ['index'], order: 50, execution_order: 4 },
  { id: 'extra', table: 'archive', kind: 'table_extra', status: 'manual' },
  { id: 'index', table: 'orders', kind: 'index', status: 'applicable', depends_on: ['table'], order: 30, execution_order: 2 },
  { id: 'table', table: 'orders', kind: 'table_missing', status: 'applicable', order: 10, execution_order: 1 },
  { id: 'later-table', table: 'users', kind: 'table_missing', status: 'applicable', order: 10, execution_order: 3 },
]

const composable = ts.transpileModule(readFileSync(new URL('../src/composables/useAnalysis.ts', import.meta.url), 'utf8'), {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText
const settle = () => new Promise(resolve => setImmediate(resolve))

test('history, tasks and on-demand details share the schema comparison job routes', async () => {
  const calls = []
  const api = {
    get(path, opts) { calls.push(['GET', path, opts?.params ?? opts?.signal]) },
    post(path, body) { calls.push(['POST', path, body]) },
  }
  function client(file) {
    const source = readFileSync(new URL('../src/api/' + file + '.ts', import.meta.url), 'utf8')
    const code = ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    }).outputText
    const context = { exports: {}, require(name) { assert.equal(name, './index'); return { default: api } } }
    vm.runInNewContext(code, context)
    return context.exports
  }
  const jobs = client('analysis'), schema = client('schema')
  const kind = 'schema-compare', id = 'job-1', path = '/schema/compare/jobs'
  const params = { page: 1, page_size: 20, status: 'running' }
  const payload = { tables: ['Orders'] }, { signal } = new AbortController()
  await jobs.listAnalyses(kind, params)
  await jobs.startAnalysis(kind, payload)
  await jobs.getAnalysisJob(kind, id)
  await jobs.cancelAnalysis(kind, id)
  await jobs.recheckAnalysis(kind, id)
  await schema.getSchemaTable(id, 0, signal)
  await schema.getSchemaChange(id, 'abc#1', signal)
  await jobs.listAnalyses('data-compare', params)
  assert.deepEqual(calls, [
    ['GET', path, params], ['POST', path, payload], ['GET', path + '/job-1', undefined],
    ['POST', path + '/job-1/cancel', undefined], ['POST', path + '/job-1/recheck', undefined],
    ['GET', path + '/job-1/tables/0', signal], ['GET', path + '/job-1/changes/abc%231', signal],
    ['GET', '/data-compare/jobs', params],
  ])
})

function setup(t, options = {}) {
  const compareCalls = [], applyCalls = [], notices = [], reads = [], cancelCalls = [], rechecks = []
  const route = Vue.reactive({ path: '/schema-compare', params: {} })
  async function navigate(path) {
    route.path = path
    route.params = { jobId: path.split('/')[2] }
    await settle()
  }
  if (options.initialJob) {
    route.path += '/' + options.initialJob
    route.params.jobId = options.initialJob
  }
  const tasks = new Map()
  const timers = new Map()
  let nextTimer = 1
  const task = (config, id = 'job-' + (tasks.size + 1)) => {
    tasks.set(id, config)
    return { data: { job_id: id } }
  }
  const context = {
    exports: {},
    Map,
    AbortController,
    document: { visibilityState: 'visible' },
    window: {
      clearTimeout(id) { timers.delete(id) },
      setTimeout(callback) { timers.set(nextTimer, callback); return nextTimer++ },
    },
    require(id) {
      switch (id) {
        case 'vue': return { ...Vue, onMounted() {}, onBeforeUnmount() {} }
        case 'vue-router': return { useRoute: () => route, useRouter: () => ({ push: navigate }) }
        case '@/composables/useAnalysis': return analysis.exports
        case '@/api/analysis': return {
          startAnalysis: async (kind, request) => {
            assert.equal(kind, 'schema-compare')
            const config = JSON.parse(JSON.stringify(request))
            compareCalls.push(config)
            if (options.compareSchema) return options.compareSchema(config)
            if (options.compareError) throw options.compareError
            return task(config)
          },
          getAnalysisJob: async (kind, id) => {
            assert.equal(kind, 'schema-compare')
            reads.push(id)
            if (options.getJob) return options.getJob(id)
            const config = tasks.get(id) || options.config
            const product = ep => (options.connections ?? connections).find(c => c.id === ep.connection_id).db_type
            return { data: { job_id: id, kind, status: 'done', config,
              source_type: product(config.source), target_type: product(config.target),
              created_at: new Date(Date.now() - 125000).toISOString(),
              report: { plan_id: 'plan', expires_at: new Date(Date.now() + 60_000).toISOString(), can_apply: true,
                tables: [], changes, ...options.plan }, ...options.job } }
          },
          cancelAnalysis: async (kind, id) => {
            cancelCalls.push([kind, id])
            if (options.cancelError) throw options.cancelError
          },
          recheckAnalysis: async (kind, id) => {
            rechecks.push([kind, id])
            return task(tasks.get(id) || options.config)
          },
        }
        case '@/api/connections': return {
          listConnections: async () => ({ data: options.connections ?? connections }),
        }
        case '@/api/query': return {
          listQueryCatalogs: options.listQueryCatalogs ?? (async id => ({ data: [id === 1 ? 'Src' : 'db'] })),
          listQueryNamespaces: options.listQueryNamespaces ?? (async () => ({ data: ['Dst'] })),
        }
        case '@/api/schema': return {
          getSchemaComparePairs: async () => ({ data: options.pairs ?? [{ source: 'mysql', target: 'postgres' }] }),
          listSchemaCompareTables: options.listSchemaCompareTables ?? (async () => ({ data: [] })),
          getSchemaChange: options.getSchemaChange,
          applySchemaChanges: async (planID, ids) => {
            applyCalls.push({ planID, ids: Array.from(ids) })
            if (options.applyError) throw options.applyError
            return { data: { results: [{ ...changes[3], status: 'applied' }, { ...changes[2], status: 'failed' }] } }
          },
        }
        case '@/utils/connectionDatabase': return databaseUtils
        case '@arco-design/web-vue': return { Message: { info: message => notices.push(message) } }
        case '@/utils/clipboard':
        case '@/utils/dbType': return {}
        default: throw new Error(`Unexpected import: ${id}`)
      }
    },
  }
  const analysis = { ...context, exports: {} }
  vm.runInNewContext(composable, analysis)
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  scope.run(() => vm.runInNewContext(outputText, context))
  return { view: context.exports, compareCalls, applyCalls, notices, timers, cancelCalls, reads, rechecks, route, navigate }
}

async function compare(view, tableInput = 'MixedCaseTable') {
  await view.loadSetup()
  await view.selectConnection('source', 1)
  await view.selectConnection('target', 2)
  view.form.tableInput = tableInput
  await view.runCompare()
}

async function editScope(view) {
  view.editScope()
  await settle()
}

test('the picker follows all 81 advertised directions and only shows applicable mapping controls', async t => {
  const { view } = setup(t, { pairs: allPairs })
  await view.loadSetup()
  const types = side => Array.from(view.sideConnections.value[side], conn => conn.db_type).sort()
  assert.deepEqual(types('source'), [...compareTypes].sort())
  for (const source of compareTypes) {
    await view.selectConnection('source', connectionID(source))
    assert.deepEqual(types('target'), [...compareTypes].sort())
    for (const target of compareTypes) {
      await view.selectConnection('target', connectionID(target))
      const pgSource = pgTypes.includes(source), pgTarget = pgTypes.includes(target)
      const dmPG = source === 'dameng' && pgTarget || pgSource && target === 'dameng'
      const preserve = dmPG || source === 'mysql' && pgTarget || source !== 'mysql' && target === 'mysql'
      const direction = source + ' → ' + target
      assert.equal(view.damengPG.value, dmPG, direction)
      assert.equal(view.preserveCaseAllowed.value, preserve, direction)
      assert.equal(view.damengMapping.value, target === 'dameng' && source !== target, direction)
      assert.equal(view.canCompare.value, source !== target, direction)
    }
  }
})

const crossPairs = pgTypes.flatMap(pg => [{ source: 'dameng', target: pg }, { source: pg, target: 'dameng' }])
for (const pair of crossPairs) {
  test(`${pair.source} to ${pair.target} preserves SQL names and invalidates preview on case change`, async t => {
    const source = connectionID(pair.source)
    const target = connectionID(pair.target)
    const toDameng = pair.target === 'dameng'
    const newColumn = toDameng ? 'TOTAL' : 'total'
    const sql = `ALTER TABLE "Dst"."oRdErS" ADD "${newColumn}" INT`
    const table = { source_name: 'Orders', target_name: 'oRdErS', change_ids: ['add', 'review'] }
    const { view, compareCalls, applyCalls } = setup(t, {
      pairs: [pair],
      listQueryNamespaces: async id => ({ data: [id === source ? 'Src' : 'Dst'] }),
      plan: { tables: [table], changes: [
        { id: 'add', table: 'oRdErS', object: newColumn, kind: 'column_missing', status: 'applicable', sql: [sql] },
        { id: 'review', table: 'oRdErS', kind: 'check', status: 'manual' },
      ] },
    })
    await view.loadSetup()
    await view.selectConnection('source', source)
    assert.deepEqual(Array.from(view.sideConnections.value.target, conn => conn.id), [target])
    await view.selectConnection('target', target)
    assert.equal(view.preserveCaseAllowed.value, true)
    assert.match(view.caseModeHint.value, /忽略大小写/)
    assert.match(view.caseModeHint.value, toDameng ? /使用大写/ : /使用小写/)
    assert.match(view.caseModeHint.value, /目标库中的实际名称/)
    view.form.tables = ['Orders', 'ORDERS']
    assert.equal(view.selectedTableCount.value, 1)
    view.form.preserveCase = true
    assert.equal(view.selectedTableCount.value, 2)
    view.form.preserveCase = false
    view.form.tables = []
    view.form.tableInput = 'Orders'
    view.form.charInLength = view.form.useNvarchar2 = true
    await view.runCompare()
    assert.deepEqual(compareCalls[0], {
      source: { connection_id: source, namespace: 'Src', ...(toDameng ? { catalog: 'db' } : {}) },
      target: { connection_id: target, namespace: 'Dst', ...(toDameng ? {} : { catalog: 'db' }) },
      tables: ['Orders'], preserve_case: false, char_in_length: toDameng, use_nvarchar2: toDameng,
    })
    view.openChangeList(view.plan.value.tables[0], ['add'])
    assert.deepEqual(Array.from(view.visibleRows.value, row => row.id), ['add'])
    view.selectedKeys.value = ['add', 'review']
    view.openPreview()
    assert.equal(view.previewVisible.value, true)
    assert.deepEqual(Array.from(view.selectedChanges.value, row => view.sqlText(row.sql)), [sql + ';'])

    await editScope(view)
    view.form.preserveCase = true
    assert.match(view.caseModeHint.value, /区分大小写.*保留源库原名/)
    assert.equal(view.previewVisible.value, false)
    assert.equal(view.listVisible.value, false)
    assert.equal(view.selectedKeys.value.length, 0)
    await view.runApply()
    assert.equal(applyCalls.length, 0)
    await view.runCompare()
    assert.deepEqual(compareCalls[1], { ...compareCalls[0], preserve_case: true })
    view.selectedKeys.value = ['review', 'add']
    view.openPreview()
    await view.runApply()
    assert.deepEqual(applyCalls, [{ planID: 'plan', ids: ['add'] }])
  })
}

for (const source of ['dameng', ...pgTypes]) {
  test(`${source} to MySQL preserves distinct inputs, restores case options and applies only selected IDs`, async t => {
    const sql = 'ALTER TABLE `Src`.`oRdErS` ADD COLUMN `OrderTotal` INT NULL'
    const { view, compareCalls, applyCalls, rechecks } = setup(t, {
      pairs: allPairs,
      plan: { changes: [
        { id: 'add', table: 'oRdErS', object: 'OrderTotal', kind: 'column_missing', status: 'applicable', sql: [sql] },
        { id: 'review', table: 'oRdErS', kind: 'table_definition', status: 'manual' },
      ] },
    })
    await view.loadSetup()
    await view.selectConnection('source', connectionID(source))
    await view.selectConnection('target', connectionID('mysql'))
    view.form.tables = ['Orders', 'ORDERS']
    assert.equal(view.selectedTableCount.value, 2)
    assert.match(view.caseModeHint.value, /使用小写/)
    await view.runCompare()
    assert.deepEqual(compareCalls[0], {
      source: { connection_id: connectionID(source), namespace: 'Dst', ...(source === 'dameng' ? {} : { catalog: 'db' }) },
      target: { connection_id: 1, catalog: 'Src', namespace: 'Src' },
      tables: ['Orders', 'ORDERS'], preserve_case: false, char_in_length: false, use_nvarchar2: false,
    })
    view.selectedKeys.value = ['add']
    view.openPreview()
    assert.equal(view.previewVisible.value, true)
    await editScope(view)
    view.form.preserveCase = true
    assert.equal(view.plan.value, null)
    assert.equal(view.previewVisible.value, false)
    assert.equal(view.selectedKeys.value.length, 0)
    assert.match(view.caseModeHint.value, /保留源库原名.*强制表名小写.*实际名称/)
    await view.runCompare()
    assert.deepEqual(compareCalls[1], { ...compareCalls[0], preserve_case: true })
    await view.recheck()
    assert.deepEqual(rechecks, [['schema-compare', 'job-2']])
    assert.equal(view.form.preserveCase, true)
    assert.equal(view.selectedTableCount.value, 2)
    assert.match(view.caseModeLabel.value, /保留源库原名/)
    view.selectedKeys.value = ['add', 'review']
    view.openPreview()
    assert.deepEqual(Array.from(view.selectedChanges.value, row => view.sqlText(row.sql)), [sql + ';'])
    await view.runApply()
    assert.deepEqual(applyCalls, [{ planID: 'plan', ids: ['add'] }])
  })
}

test('native Dameng uses original names and drops cross-dialect settings when the source changes', async t => {
  const { view, compareCalls, applyCalls } = setup(t, {
    pairs: allPairs, listQueryNamespaces: async () => ({ data: ['Src', 'Dst'] }),
  })
  await view.loadSetup()
  await view.selectConnection('source', connectionID('postgres'))
  await view.selectConnection('target', connectionID('dameng'))
  view.form.target.namespace = 'Dst'
  view.form.preserveCase = view.form.charInLength = view.form.useNvarchar2 = true
  await view.selectConnection('source', connectionID('dameng'))
  view.form.source.namespace = 'Dst'
  assert.equal(view.canCompare.value, false)
  assert.equal(view.form.preserveCase || view.form.charInLength || view.form.useNvarchar2, false)
  assert.equal(view.preserveCaseAllowed.value || view.damengMapping.value, false)
  assert.equal(view.caseModeHint.value, '')
  view.form.source.namespace = 'Src'
  view.form.tables = ['Orders', 'ORDERS']
  assert.equal(view.canCompare.value, true)
  assert.equal(view.selectedTableCount.value, 2)
  await view.runCompare()
  assert.deepEqual(compareCalls[0], {
    source: { connection_id: 4, namespace: 'Src' }, target: { connection_id: 4, namespace: 'Dst' },
    tables: ['Orders', 'ORDERS'], preserve_case: false, char_in_length: false, use_nvarchar2: false,
  })
  view.selectedKeys.value = ['table']
  view.openPreview()
  await view.runApply()
  assert.deepEqual(applyCalls, [{ planID: 'plan', ids: ['table'] }])
})

test('historical naming rules and scope labels survive missing connections', async t => {
  const config = {
    source: { connection_id: 4, namespace: 'Src' },
    target: { connection_id: 6, catalog: 'db', namespace: 'Dst' },
    tables: ['Orders', 'ORDERS'], preserve_case: false,
  }
  const { view } = setup(t, {
    initialJob: 'old', connections: [],
    getJob: async () => ({ data: { job_id: 'old', source_type: 'dameng', target_type: 'gaussdb', status: 'done',
      config, report: { plan_id: 'old-plan', can_apply: true, expires_at: new Date(Date.now() + 60000).toISOString() } } }),
  })
  await settle()
  assert.equal(view.selectedTableCount.value, 1)
  assert.match(view.caseModeLabel.value, /忽略大小写/)
  assert.equal(view.scopeName('target'), 'db / Dst')
  assert.equal(view.readOnly.value, true)
})

test('a changed target type keeps the original report read-only until the target is selected again', async t => {
  const config = {
    source: { connection_id: 2, catalog: 'db', namespace: 'Src' },
    target: { connection_id: 4, catalog: 'Shop', namespace: 'Shop' },
    tables: ['Orders', 'ORDERS'], preserve_case: true,
  }
  const sql = 'ALTER TABLE `Shop`.`Orders` ADD COLUMN `Amount` INT NULL'
  const options = {
    initialJob: 'old', config, pairs: allPairs, job: { target_type: 'mysql' },
    listQueryNamespaces: async id => ({ data: [id === 2 ? 'Src' : 'Dst'] }),
    getSchemaChange: async () => ({ data: { ...changes[3], sql: [sql] } }),
  }
  const { view, compareCalls, applyCalls, rechecks } = setup(t, options)
  await view.loadSetup()
  await settle()
  assert.equal(view.scopeName('target'), 'Shop')
  assert.match(view.caseModeLabel.value, /保留源库原名/)
  assert.equal(view.readOnly.value, true)
  assert.match(view.readOnlyMessage.value, /目标库.*类型已变更.*调整范围/)
  assert.equal(view.canRecheck.value, false)
  view.openChangeList()
  assert.equal(view.visibleRows.value.length, changes.length)
  await view.openDetails(view.rows.value[3])
  assert.deepEqual(view.activeChange.value.sql, [sql])
  view.selectedKeys.value = ['table']
  view.openPreview()
  assert.equal(view.previewVisible.value, false)
  await view.runApply()
  await view.recheck()
  await view.runCompare()
  assert.deepEqual([applyCalls, rechecks, compareCalls], [[], [], []])

  view.editScope()
  assert.equal(view.plan.value, null)
  assert.equal(view.selectedKeys.value.length, 0)
  assert.equal(view.canCompare.value, false)
  assert.equal(view.form.preserveCase, false)
  assert.deepEqual({ ...view.form.target }, { connectionId: 0, catalog: '', namespace: '' })
  assert.deepEqual(Array.from(view.form.tables), config.tables)
  view.restoreJob()
  assert.equal(view.readOnly.value, true)
  assert.equal(view.form.preserveCase, true)
  assert.equal(view.form.target.catalog, 'Shop')
  view.editScope()
  await view.selectConnection('target', 4)
  delete options.job
  await view.runCompare()
  assert.deepEqual(compareCalls, [{
    source: config.source, target: { connection_id: 4, namespace: 'Dst' }, tables: config.tables,
    preserve_case: false, char_in_length: false, use_nvarchar2: false,
  }])
  assert.equal(view.readOnly.value, false)
})

test('a changed source type clears its old tables and mapping options but keeps the unchanged target', async t => {
  const config = {
    source: { connection_id: 2, catalog: 'db', namespace: 'public' },
    target: { connection_id: 4, namespace: 'Dst' },
    tables: ['Orders'], preserve_case: true, char_in_length: true, use_nvarchar2: true,
  }
  const options = {
    initialJob: 'old', config, pairs: allPairs,
    connections: connections.map(conn => conn.id === 2 ? { ...conn, db_type: 'dameng' } : conn),
    job: { source_type: 'postgres' },
  }
  const { view, compareCalls, rechecks } = setup(t, options)
  await settle()
  await view.loadSetup()
  assert.equal(view.scopeName('source'), 'db / public')
  assert.match(view.readOnlyMessage.value, /源库.*类型已变更/)
  await view.recheck()
  assert.equal(rechecks.length, 0)
  view.editScope()
  assert.deepEqual({ ...view.form.source }, { connectionId: 0, catalog: '', namespace: '' })
  assert.equal(view.form.tables.length, 0)
  assert.equal(view.form.preserveCase || view.form.charInLength || view.form.useNvarchar2, false)
  await view.selectConnection('source', 2)
  delete options.job
  await view.runCompare()
  assert.deepEqual(compareCalls, [{
    source: { connection_id: 2, namespace: 'Dst' }, target: config.target,
    preserve_case: false, char_in_length: false, use_nvarchar2: false,
  }])
})

test('matching historical connection types preserve the scope, preview and original recheck route', async t => {
  const config = {
    source: { connection_id: 2, catalog: 'db', namespace: 'public' },
    target: { connection_id: 4, namespace: 'Dst' },
    tables: ['Orders'], preserve_case: true, char_in_length: true, use_nvarchar2: true,
  }
  const { view, rechecks } = setup(t, {
    initialJob: 'old', config, pairs: allPairs,
    listQueryNamespaces: async id => ({ data: [id === 2 ? 'public' : 'Dst'] }),
  })
  await view.loadSetup()
  await settle()
  assert.equal(view.readOnly.value, false)
  await editScope(view)
  assert.equal(view.selectedNamespace('source'), 'public')
  assert.equal(view.selectedNamespace('target'), 'Dst')
  assert.equal(view.canCompare.value, true)
  assert.equal(view.form.preserveCase && view.form.charInLength && view.form.useNvarchar2, true)
  assert.deepEqual(Array.from(view.form.tables), config.tables)
  view.restoreJob()
  assert.equal(view.canRecheck.value, true)
  await view.recheck()
  assert.deepEqual(rechecks, [['schema-compare', 'old']])
  assert.deepEqual(view.job.value.config, config)
  view.selectedKeys.value = ['table']
  view.openPreview()
  assert.equal(view.previewVisible.value, true)
})

test('editing a saved scope waits for a successful schema lookup before listing tables or submitting', async t => {
  const config = {
    source: { connection_id: 2, catalog: 'db', namespace: 'Sales' },
    target: { connection_id: 4, namespace: 'Dst' },
    tables: ['Orders'],
  }
  const tables = []
  let rejectSource
  const { view, compareCalls } = setup(t, {
    initialJob: 'old', config, pairs: allPairs,
    listQueryNamespaces: async id => {
      if (id === 4) return { data: ['Dst'] }
      if (!rejectSource) return new Promise((_, reject) => { rejectSource = reject })
      return { data: ['Other', 'Sales'] }
    },
    listSchemaCompareTables: async ep => { tables.push({ ...ep }); return { data: ['Orders'] } },
  })
  await view.loadSetup()
  await settle()
  await editScope(view)
  assert.equal(view.lists.source.schemas.loading, true)
  assert.equal(view.selectedNamespace('source'), undefined)
  assert.equal(view.selectedNamespace('target'), 'Dst')
  assert.equal(view.canCompare.value, false)
  await view.runCompare()
  rejectSource(new Error('offline'))
  await settle()
  assert.ok(view.lists.source.schemas.error)
  assert.equal(view.canCompare.value, false)
  await view.runCompare()
  assert.deepEqual(compareCalls, [])
  assert.deepEqual(tables, [])

  await view.loadNamespaces('source')
  assert.equal(view.selectedNamespace('source'), 'Sales')
  assert.deepEqual(tables, [config.source])
  assert.deepEqual(Array.from(view.form.tables), config.tables)
  assert.equal(view.canCompare.value, true)
  await view.runCompare()
  assert.deepEqual(compareCalls[0].tables, config.tables)
})

test('stale historical schemas are neither valid selections nor replaced by the only available names', async t => {
  const config = {
    source: { connection_id: 2, catalog: 'db', namespace: 'Sales' },
    target: { connection_id: 4, namespace: 'Archive' },
  }
  const tables = []
  const { view, compareCalls } = setup(t, {
    initialJob: 'old', config, pairs: allPairs,
    listQueryNamespaces: async id => ({ data: [id === 2 ? 'sales' : 'Current'] }),
    listSchemaCompareTables: async ep => { tables.push(ep.namespace); return { data: [] } },
  })
  await view.loadSetup()
  await settle()
  await editScope(view)
  assert.equal(view.selectedNamespace('source'), undefined)
  assert.equal(view.selectedNamespace('target'), undefined)
  assert.deepEqual(tables, [])
  await view.runCompare()
  view.form.source.namespace = 'sales'
  assert.deepEqual(tables, ['sales'])
  assert.equal(view.canCompare.value, false)
  await view.runCompare()
  assert.deepEqual(compareCalls, [])
  view.form.target.namespace = 'Current'
  assert.equal(view.canCompare.value, true)
  view.restoreJob()
  assert.equal(view.scopeName('source'), 'db / Sales')
  assert.equal(view.scopeName('target'), 'Archive')
})

test('switching between MySQL and Dameng sources resets case matching and the previous preview', async t => {
  const { view, compareCalls } = setup(t, {
    pairs: [...crossPairs, { source: 'mysql', target: 'vastbase' }, { source: 'mysql', target: 'dameng' }],
  })
  await view.loadSetup()
  await view.selectConnection('source', 1)
  await view.selectConnection('target', 5)
  view.form.preserveCase = true
  await view.runCompare()
  assert.equal(compareCalls[0].preserve_case, true)
  view.selectedKeys.value = ['table']
  view.openPreview()
  assert.equal(view.previewVisible.value, true)
  await editScope(view)
  await view.selectConnection('source', 4)
  assert.equal(view.plan.value, null)
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.form.preserveCase, false)
  view.form.preserveCase = true
  await view.selectConnection('source', 1)
  await view.selectConnection('target', 4)
  assert.equal(view.preserveCaseAllowed.value, false)
  assert.equal(view.damengPG.value, false)
  await view.runCompare()
  assert.equal(compareCalls[1].preserve_case, false)
})

test('an in-flight comparison cannot restore a plan after changing case mode', async t => {
  let finish
  const { view } = setup(t, { pairs: crossPairs, compareSchema: () => new Promise(resolve => { finish = resolve }) })
  await view.loadSetup()
  await view.selectConnection('source', 4)
  await view.selectConnection('target', 5)
  const pending = view.runCompare()
  view.form.preserveCase = true
  finish({ data: { job_id: 'obsolete' } })
  await pending
  assert.equal(view.plan.value, null)
  assert.equal(view.canCompare.value, true)
})

test('preview and execution preserve scope and apply only selected changes in dependency order', async t => {
  const { view, compareCalls, applyCalls } = setup(t)
  await compare(view)
  assert.deepEqual(Array.from(view.sideConnections.value.source, connection => connection.id), [1])
  assert.deepEqual(Array.from(view.sideConnections.value.target, connection => connection.id), [2])
  assert.deepEqual(compareCalls, [{
    source: { connection_id: 1, catalog: 'Src', namespace: 'Src' },
    target: { connection_id: 2, catalog: 'db', namespace: 'Dst' },
    tables: ['MixedCaseTable'], preserve_case: false, char_in_length: false, use_nvarchar2: false,
  }])
  assert.equal(view.rows.value.find(change => change.id === 'extra').disabled, true)
  view.selectedKeys.value = ['fk', 'extra', 'later-table']
  assert.deepEqual(Array.from(view.missingDependencies.value), ['index', 'table'])
  view.openPreview()
  assert.equal(view.previewVisible.value, false)
  view.selectDependencies()
  assert.deepEqual(Array.from(view.selectedChanges.value, change => change.id), ['table', 'index', 'later-table', 'fk'])
  await view.runApply()
  assert.equal(applyCalls.length, 0)
  view.openPreview()
  await view.runApply()
  assert.deepEqual(applyCalls, [{ planID: 'plan', ids: ['table', 'index', 'later-table', 'fk'] }])
  assert.deepEqual(Array.from(view.applyResults.value, result => result.status), ['applied', 'failed'])
  assert.equal(view.canPreview.value, false)
})

test('a catalog timeout displays the server stage, invalidates the old plan and allows retry', async t => {
  const options = {}
  const { view, compareCalls, applyCalls } = setup(t, options)
  await compare(view, '')
  view.selectedKeys.value = ['table']
  view.openPreview()
  assert.equal(view.previewVisible.value, true)

  const message = '源库 MySQL「Src」在「读取外键引用规则」阶段超时。本次请求的总时限为 90 秒。'
  options.compareError = { message: 'Request failed with status code 504', response: { status: 504, data: { error: message } } }
  await editScope(view)
  await view.runCompare()
  assert.equal(view.compareError.value, message)
  assert.equal(view.plan.value, null)
  assert.equal(view.selectedKeys.value.length, 0)
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.canPreview.value, false)
  await view.runApply()
  assert.equal(applyCalls.length, 0)

  delete options.compareError
  assert.equal(view.canCompare.value, true)
  await view.runCompare()
  assert.equal(compareCalls.length, 3)
  assert.deepEqual(compareCalls[2], compareCalls[1])
  assert.equal(view.compareError.value, '')
  assert.equal(view.plan.value.plan_id, 'plan')
})

test('changing scope clears the comparison and an apply failure requires a new plan', async t => {
  let names = ['Dst']
  const { view, applyCalls, compareCalls } = setup(t, {
    listQueryNamespaces: async () => ({ data: names }),
    applyError: { response: { data: { error: '目标结构已变化，请重新比对' } } },
  })
  await compare(view)
  view.selectedKeys.value = ['table']
  view.openPreview()
  names = ['Dst', 'NextSchema']
  await editScope(view)
  view.form.target.namespace = 'NextSchema'
  assert.equal(view.plan.value, null)
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.selectedKeys.value.length, 0)
  view.form.tables = []
  await view.runCompare()
  assert.equal('tables' in compareCalls[1], false)
  view.selectedKeys.value = ['table']
  view.openPreview()
  await view.runApply()
  assert.equal(view.planUsed.value, true)
  assert.match(view.applyError.value, /目标结构已变化/)
  view.openPreview()
  await view.runApply()
  assert.equal(applyCalls.length, 1)
})

test('a stale namespace failure cannot overwrite the latest selection when choosing a connection again', async t => {
  let rejectOld
  const old = new Promise((_, reject) => { rejectOld = reject })
  let calls = 0
  const { view } = setup(t, {
    pairs: [{ source: 'postgres', target: 'postgres' }],
    connections: [{ id: 2, db_type: 'postgres', database: 'db' }],
    listQueryNamespaces: () => ++calls === 1 ? old : Promise.resolve({ data: ['Current'] }),
  })
  await view.loadSetup()
  const stale = view.selectConnection('source', 2)
  await view.selectConnection('source', undefined)
  await view.selectConnection('source', 2)
  rejectOld(new Error('stale failure'))
  await stale
  assert.equal(view.form.source.namespace, 'Current')
  assert.deepEqual(Array.from(view.lists.source.schemas.names), ['Current'])
  assert.equal(view.lists.source.schemas.error, '')
})

const pgPair = [{ source: 'postgres', target: 'postgres' }]

test('one connection can compare the same schema name in different catalogs without changing the saved default', async t => {
  const conn = { id: 2, db_type: 'postgres', database: 'db_a' }
  const schemas = [], tables = []
  let names = ['public']
  const { view, compareCalls, notices, applyCalls } = setup(t, {
    pairs: pgPair, connections: [conn],
    listQueryCatalogs: async () => ({ data: ['db_a', 'db_b'] }),
    listQueryNamespaces: async (...args) => { schemas.push(args); return { data: names } },
    listSchemaCompareTables: async ep => { tables.push({ ...ep }); return { data: ['Orders', 'orders'] } },
  })
  await view.loadSetup()
  await view.selectConnection('source', 2)
  await view.selectConnection('target', 2)
  assert.equal(view.canCompare.value, false)
  view.form.tables = ['Orders', 'orders']
  view.form.tableInput = 'TargetOnly'
  await view.selectCatalog('target', 'db_b')
  assert.equal(view.canCompare.value, true)
  assert.equal(view.scopeName('source'), 'db_a / public')
  assert.equal(view.scopeName('target'), 'db_b / public')
  assert.equal(conn.database, 'db_a')
  assert.deepEqual(schemas, ['db_a', 'db_a', 'db_b'].map(db => [2, db, 'schema_compare']))
  assert.deepEqual(tables, [{ connection_id: 2, catalog: 'db_a', namespace: 'public' }])
  await view.runCompare()
  assert.deepEqual(compareCalls[0].source, tables[0])
  assert.deepEqual(compareCalls[0].target, { connection_id: 2, catalog: 'db_b', namespace: 'public' })
  assert.deepEqual(compareCalls[0].tables, ['Orders', 'orders', 'TargetOnly'])
  assert.equal(notices.length, 0)
  view.selectedKeys.value = ['table']
  view.openPreview()
  await editScope(view)
  await view.selectCatalog('target', 'db_c')
  assert.equal(view.plan.value, null)
  assert.equal(view.previewVisible.value, false)
  await view.runApply()
  assert.equal(applyCalls.length, 0)
  assert.equal(view.form.tables.length, 3)
  await view.selectCatalog('source', 'db_a')
  assert.equal(view.form.tables.length, 3)
  view.form.tableInput = 'unfinished'
  await view.selectCatalog('source', 'db_b')
  assert.equal(view.form.tables.length, 0)
  assert.equal(view.form.tableInput, '')
  assert.deepEqual(notices, ['已清空指定表，当前将比对全部表'])
  assert.deepEqual(tables.at(-1), { connection_id: 2, catalog: 'db_b', namespace: 'public' })
  await view.runCompare()
  assert.equal('tables' in compareCalls[1], false)
  names = ['public', 'other']
  await editScope(view)
  view.form.tables = ['Orders']
  view.form.source.namespace = 'other'
  assert.equal(view.form.tables.length, 0)
  assert.equal(tables.at(-1).namespace, 'other')
})

test('the schema dropdown filters real options without offering the search text', async t => {
  const { view } = setup(t, {
    pairs: pgPair,
    listQueryNamespaces: async () => ({ data: ['public', 'Sales', 'Sales_test'] }),
  })
  await view.loadSetup()
  await view.selectConnection('source', 2)
  view.form.source.namespace = 'public'
  view.form.tables = ['Orders']

  const picker = descriptor.template.content.match(/<a-form-item [^>]*label="Schema"[^>]*>\s*(<a-select[\s\S]*?<\/a-select>)/)[1]
  async function dropdown(inputValue) {
    const app = Vue.createSSRApp({ setup: () => ({ ...view, side: { key: 'source' } }), render: Vue.compile(picker) })
    // Arco normally teleports its menu in the browser. Render that slot directly
    // after the tick in which Select registers any user-created options.
    app.component('a-select', {
      ...Select,
      async setup(props, ctx) {
        assert.equal(props.allowSearch, true)
        assert.equal(props.modelValue, 'public')
        const render = Select.setup(Vue.shallowReactive({ ...props, inputValue }), ctx)
        await Vue.nextTick()
        return () => render().children.content()
      },
    })
    return (await renderToString(app)).replace(/<[^>]+>/g, ' ').trim().replace(/\s+/g, ' ')
  }
  assert.equal(await dropdown('aLE'), 'Sales Sales_test')
  assert.equal(await dropdown('missing'), '暂无匹配的 Schema')
  assert.equal(view.form.source.namespace, 'public')
  assert.deepEqual(Array.from(view.form.tables), ['Orders'])
})

test('both endpoints must submit an exact schema from their own database list', async t => {
  const { view, compareCalls } = setup(t, {
    pairs: pgPair,
    listQueryCatalogs: async () => ({ data: ['a', 'b'] }),
    listQueryNamespaces: async (_, db) => ({ data: db === 'a' ? ['Sales', 'Sales_test'] : ['Archive'] }),
  })
  await view.loadSetup()
  await view.selectConnection('source', 2)
  await view.selectConnection('target', 2)
  await view.selectCatalog('source', 'a')
  await view.selectCatalog('target', 'b')
  assert.equal(view.form.source.namespace, '')
  assert.equal(view.form.target.namespace, 'Archive')
  for (const [source, target] of [['Sal', 'Archive'], ['sales', 'Archive'], ['Sales', 'Sales_test'], ['Sales', 'missing']]) {
    view.form.source.namespace = source
    view.form.target.namespace = target
    assert.equal(view.canCompare.value, false)
    await view.runCompare()
  }
  assert.deepEqual(compareCalls, [])
  view.form.target.namespace = 'Archive'
  await view.runCompare()
  assert.equal(compareCalls[0].source.namespace, 'Sales')
  assert.equal(compareCalls[0].target.namespace, 'Archive')
})

test('schema failures require retry while catalog and table names can still be entered manually', async t => {
  let failed = true
  let tablesFailed = true
  const load = names => async () => {
    if (failed) throw new Error('unavailable')
    return { data: names }
  }
  const { view, compareCalls } = setup(t, {
    pairs: pgPair,
    listQueryCatalogs: load(['default']),
    listQueryNamespaces: load(['public']),
    listSchemaCompareTables: async () => {
      if (tablesFailed) throw new Error('unavailable')
      return { data: ['visible'] }
    },
  })
  await view.loadSetup()
  await view.selectConnection('source', 2)
  await view.selectConnection('target', 2)
  assert.match(view.lists.source.catalogs.error, /可手动输入/)
  await view.selectCatalog('source', 'manual_a')
  await view.selectCatalog('target', 'manual_b')
  for (const side of ['source', 'target']) {
    assert.ok(view.lists[side].schemas.error)
    assert.doesNotMatch(view.lists[side].schemas.error, /可手动输入/)
  }
  assert.equal(view.canCompare.value, false)
  failed = false
  await Promise.all([view.loadCatalogs('source'), view.loadNamespaces('source')])
  await settle()
  assert.equal(view.lists.source.catalogs.error, '')
  assert.equal(view.lists.source.schemas.error, '')
  assert.match(view.tableList.value.error, /可手动输入/)
  view.form.tableInput = 'InVisible'
  await view.runCompare()
  assert.deepEqual(compareCalls, [])
  tablesFailed = false
  await Promise.all([view.loadNamespaces('target'), view.loadTables()])
  assert.deepEqual(Array.from(view.tableList.value.names), ['visible'])
  await view.runCompare()
  assert.deepEqual(compareCalls[0].source, { connection_id: 2, catalog: 'manual_a', namespace: 'public' })
  assert.deepEqual(compareCalls[0].target, { connection_id: 2, catalog: 'manual_b', namespace: 'public' })
  assert.deepEqual(compareCalls[0].tables, ['InVisible'])
})

test('late catalogs, schemas and table names cannot replace the current source range', async t => {
  let finishCatalogs, finishSchemas, finishTables
  const { view } = setup(t, {
    pairs: pgPair,
    listQueryCatalogs: () => new Promise(resolve => { finishCatalogs = resolve }),
    listQueryNamespaces: async (_, db) => db === 'old'
      ? new Promise(resolve => { finishSchemas = resolve }) : { data: ['public', 'acct'] },
    listSchemaCompareTables: async ({ namespace }) => namespace === 'public'
      ? new Promise(resolve => { finishTables = resolve }) : { data: ['current'] },
  })
  await view.loadSetup()
  const oldConnection = view.selectConnection('source', 2)
  await view.selectConnection('source')
  finishCatalogs({ data: ['stale'] })
  await oldConnection
  assert.equal(view.form.source.catalog, '')
  assert.deepEqual(Array.from(view.lists.source.catalogs.names), [])
  const currentConnection = view.selectConnection('source', 2)
  const oldCatalog = view.selectCatalog('source', 'old')
  await view.selectCatalog('source', 'new')
  view.form.source.namespace = 'public'
  finishCatalogs({ data: ['old'] })
  finishSchemas({ data: ['stale'] })
  await Promise.all([oldCatalog, currentConnection])
  assert.equal(view.scopeName('source'), 'new / public')
  assert.deepEqual(Array.from(view.lists.source.schemas.names), ['public', 'acct'])
  view.form.source.namespace = 'acct'
  finishTables({ data: ['stale'] })
  await new Promise(resolve => setImmediate(resolve))
  assert.deepEqual(Array.from(view.tableList.value.names), ['current'])
  await view.selectCatalog('source', '')
  assert.equal(view.form.source.namespace, '')
  assert.deepEqual(Array.from(view.tableList.value.names), [])
})

test('drill-down filters only the displayed changes and expiry still blocks cross-table apply', async t => {
  const { view, applyCalls } = setup(t)
  await compare(view, '')
  const ids = () => Array.from(view.visibleRows.value, row => row.id)
  const orders = { change_ids: ['fk', 'index', 'table'] }
  view.selectedKeys.value = ['later-table']
  view.openChangeList(orders, ['index', 'fk'])
  assert.deepEqual(ids(), ['fk', 'index'])
  view.focusedIDs.value = []
  assert.deepEqual(ids(), ['fk', 'index', 'table'])
  view.selectedKeys.value.push('fk')
  view.selectDependencies()
  view.listScope.value = 'all'
  view.clearListFilters()
  assert.equal(ids().length, changes.length)
  assert.deepEqual(Array.from(view.selectedChanges.value, row => row.id), ['table', 'index', 'later-table', 'fk'])
  view.openPreview()
  assert.equal(view.previewVisible.value, true)
  view.clock.value = Date.now() + 120000
  assert.equal(view.canPreview.value, false)
  view.plan.value.expires_at = new Date(0).toISOString()
  await view.runApply()
  assert.equal(applyCalls.length, 0)
  await editScope(view)
  await view.runCompare()
  assert.equal(view.listVisible.value, false)
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.selectedKeys.value.length, 0)
})

test('background comparisons submit once, restore progress and wait for the cancellation result', async t => {
  const options = { job: { status: 'running', stage: '读取达梦列定义', done: 12, total: 2100, report: undefined } }
  const { view, compareCalls, reads, route, timers, cancelCalls } = setup(t, options)
  await compare(view, '')
  assert.equal(route.path, '/schema-compare/job-1')
  assert.deepEqual(reads, ['job-1'])
  assert.equal(view.job.value.stage, '读取达梦列定义')
  assert.equal(view.running.value, true)
  assert.match(view.elapsed.value, /2 分 [56] 秒/)
  assert.equal(view.plan.value, null)
  assert.equal(timers.size, 1)
  await view.runCompare()
  assert.equal(compareCalls.length, 1)
  const reload = setup(t, { ...options, initialJob: 'job-1', config: compareCalls[0] })
  await settle()
  assert.equal(reload.view.job.value.total, 2100)
  assert.equal(reload.compareCalls.length, 0)
  await view.cancelJob()
  await view.cancelJob()
  assert.deepEqual(cancelCalls, [['schema-compare', 'job-1']])
  assert.equal(view.cancelling.value, true)
  assert.equal(view.running.value, true)
  options.job = { status: 'cancelled', summary: '任务已取消' }
  await view.refresh()
  assert.equal(view.plan.value, null)
  assert.equal(view.running.value, false)
  assert.equal(timers.size, 0)
  assert.equal(view.canPreview.value, false)
})

test('a completion racing cancellation uses the server result; recheck creates a distinct job', async t => {
  const options = { job: { status: 'running', report: undefined }, cancelError: { response: { status: 409 } } }
  const { view, rechecks, route, compareCalls } = setup(t, options)
  await compare(view)
  options.job = { status: 'done' }
  await view.cancelJob()
  assert.equal(view.job.value.status, 'done')
  assert.equal(view.cancelling.value, false)
  assert.equal(view.compareError.value, '')
  view.selectedKeys.value = ['table']
  await view.recheck()
  assert.deepEqual(rechecks, [['schema-compare', 'job-1']])
  assert.equal(route.path, '/schema-compare/job-2')
  assert.equal(compareCalls.length, 1)
  assert.deepEqual(Array.from(view.form.tables), ['MixedCaseTable'])
  assert.equal(view.selectedKeys.value.length, 0)
})

test('task details stay open during polling and collapse for a new comparison', async t => {
  const options = { job: { status: 'running', total: 0, report: undefined } }
  const { view } = setup(t, options)
  await compare(view)
  assert.equal(view.showJobDetails.value, false)
  view.showJobDetails.value = true
  await view.refresh()
  assert.equal(view.showJobDetails.value, true)
  options.job = { status: 'done' }
  await view.refresh()
  assert.equal(view.showJobDetails.value, true)
  await view.recheck()
  assert.equal(view.showJobDetails.value, false)
})

test('preview notices follow the retained report independently of the task details', async t => {
  const { view } = setup(t)
  await compare(view)
  assert.equal(view.previewNotice.value, '')
  view.clock.value = Date.parse(view.plan.value.expires_at)
  assert.match(view.previewNotice.value, /已过期/)
  await editScope(view)
  assert.match(view.previewNotice.value, /已过期/)
  view.form.tables = []
  assert.equal(view.plan.value, null)
  assert.equal(view.previewNotice.value, '')
})

test('failed and interrupted jobs retain stage errors but never expose a partial plan', async t => {
  for (const status of ['failed', 'interrupted']) {
    const { view, timers } = setup(t, { job: { status, summary: '读取列定义时中断' } })
    await compare(view)
    assert.equal(view.job.value.summary, '读取列定义时中断')
    assert.equal(view.plan.value, null)
    assert.equal(timers.size, 0)
    assert.equal(view.canPreview.value, false)
  }
})

test('history reload is read-only for an expired, unavailable or consumed plan', async t => {
  for (const plan of [{ can_apply: false, plan_id: '' }, { expires_at: new Date(0).toISOString() }]) {
    const { view, applyCalls } = setup(t, { plan })
    await compare(view)
    assert.equal(view.readOnly.value, true)
    assert.equal(view.rows.value.length, changes.length)
    view.selectedKeys.value = ['table']
    view.openPreview()
    await view.runApply()
    assert.equal(applyCalls.length, 0)
  }
  const { view, applyCalls } = setup(t)
  await compare(view)
  view.selectedKeys.value = ['table']
  view.openPreview()
  await view.runApply()
  view.editScope()
  view.form.tables = ['another']
  view.restoreJob()
  assert.equal(view.readOnly.value, true)
  assert.deepEqual(Array.from(view.form.tables), ['MixedCaseTable'])
  assert.equal(applyCalls.length, 1)
})

test('a delayed result for a previous route cannot replace a new job or revive a revoked preview', async t => {
  const options = {}
  const { view, navigate, timers } = setup(t, options)
  await compare(view)
  view.selectedKeys.value = ['table']
  view.openPreview()
  let finish
  options.getJob = () => new Promise(resolve => { finish = resolve })
  const pending = view.refresh()
  options.config = view.job.value.config
  delete options.getJob
  await navigate('/schema-compare/another')
  finish({ data: { job_id: 'job-1', status: 'done', report: { plan_id: 'stale' } } })
  await pending
  assert.equal(view.job.value.job_id, 'another')
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.selectedKeys.value.length, 0)
  options.getJob = async () => { throw { response: { status: 403, data: { error: '无权访问' } } } }
  await view.refresh()
  assert.equal(view.job.value, undefined)
  assert.equal(view.plan.value, null)
  assert.equal(view.form.source.connectionId, 0)
  assert.equal(view.compareError.value, '无权访问')
  assert.equal(timers.size, 0)
})

test('change definitions load on demand and access revocation clears the entire result', async t => {
  let finish
  const { view } = setup(t, { getSchemaChange: async (jobID, id) => {
    assert.equal(jobID, 'job-1')
    if (id === 'fk') return new Promise(resolve => { finish = resolve })
    if (id === 'index') throw { response: { status: 404, data: { error: '比对详情不存在或无权访问' } } }
    return { data: { id, source: { name: 'child' } } }
  } })
  await compare(view)
  const pending = view.openDetails(changes[0])
  await view.openDetails(changes[3])
  finish({ data: { id: 'fk' } })
  await pending
  assert.equal(view.activeChange.value.id, 'table')
  assert.match(view.definitions.value[0].value, /child/)
  assert.equal(view.loadingChange.value, false)
  await view.openDetails(changes[2])
  assert.equal(view.detailVisible.value, false)
  assert.equal(view.plan.value, null)
  assert.equal(view.job.value, undefined)
})

function component(name, inlineTemplate, api = {}) {
  const { descriptor } = parse(readFileSync(new URL('../src/components/' + name + '.vue', import.meta.url), 'utf8'))
  const script = compileScript(descriptor, { id: name, inlineTemplate })
  const context = { exports: {}, Set, Map, AbortController, require(id) {
    if (id === 'vue') return Vue
    if (id === '@/api/schema') return api
    if (id === '@/utils/schemaTypeDiff') return typeDiff
    if (id === '@/utils/schemaTextDiff') return textDiff
    if (id === '@/utils/schemaKeyDiff') return keyDiff
    if (id === '@/utils/schemaObjectReview') return objectReview
    if (id === './SchemaComparisonRows.vue') return { default: comparisonRows }
    if (id === './SchemaColumnRows.vue') return { default: columnRows }
    if (id === './SchemaObjectRows.vue') return { default: objectRows }
    if (id === './SchemaDefinitionGrid.vue') return { default: grid }
    if (id === './SchemaReviewIcon.vue') return { default: () => Vue.h('svg') }
    return {}
  } }
  vm.runInNewContext(ts.transpileModule(script.content, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText, context)
  return context.exports.default
}

const comparisonRows = component('SchemaComparisonRows', true)
const columnRows = component('SchemaColumnRows', true)
const objectRows = component('SchemaObjectRows', true)
const grid = component('SchemaDefinitionGrid', true)
const comparison = component('SchemaComparison', false)
const comparisonView = component('SchemaComparison', true)
const column = (name, type, attrs = {}) => ({ name, type, nullable: true, default: null, ...attrs })
const equal = { kind: 'column', status: 'same', source: column('ID', 'int(11)'), expected: column('id', 'int'), target: column('id', 'integer') }
const price = { kind: 'column', status: 'different', source: column('price', 'decimal(12,2)'),
  target: column('price', 'numeric(10,2)'), changed_fields: ['type'], change_ids: ['amount'] }
const account = { source_name: 'accounts', target_name: 'accounts', status: 'same', columns: [equal], keys: [], properties: [], change_ids: [] }
const orders = { source_name: 'Orders', target_name: 'orders', status: 'different', columns: [equal, price,
  { kind: 'column', status: 'missing', source: column('memo', 'text'), change_ids: ['memo'] }], keys: [], properties: [], change_ids: ['amount', 'memo'] }
const products = { ...account, source_name: 'products', target_name: 'products', status: 'different',
  keys: [{ kind: 'index', status: 'extra', target: { name: 'idx', columns: ['id'] } }], change_ids: ['idx'] }

function directory(t, tables, manualReasons) {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  return scope.run(() => comparison.setup({ tables, manualReasons }, { expose() {}, emit() {} }))
}

test('large directories search unloaded columns and keys, request only active tables and ignore old results', async t => {
  let finishFirst
  const seen = [], unavailable = []
  const summary = Array.from({ length: 2100 }, (_, i) => ({
    source_name: 't' + i, status: 'different', table_index: i, columns: [], keys: [], properties: [], change_ids: [],
    search_names: i === 2099 ? ['unit_price'] : i === 1700 ? ['idx_child'] : [],
  }))
  const panelComponent = component('SchemaComparison', false, {
    async getSchemaTable(jobID, index, signal) {
      assert.equal(jobID, 'j')
      seen.push({ index, signal })
      if (index === 0) return new Promise(resolve => { finishFirst = resolve })
      if (index === 50) throw { response: { status: 403, data: { error: '无权访问' } } }
      return { data: { ...summary[index],
        columns: [{ ...equal, source: column('unit_price', 'int') }],
        keys: [{ kind: 'index', status: 'same', source: { name: 'idx_child' } }] } }
    },
  })
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const panel = scope.run(() => panelComponent.setup({ tables: summary, jobId: 'j' },
    { expose() {}, emit: (...args) => unavailable.push(args) }))
  assert.equal(panel.directoryRows.value.length, 50)
  assert.equal(seen.length, 1)
  panel.selectPage(42)
  await settle()
  assert.equal(panel.directoryPage.value, 42)
  assert.equal(seen[0].signal.aborted, true)
  assert.equal(panel.detail.value.source_name, 't2050')
  finishFirst({ data: summary[0] })
  await settle()
  assert.equal(panel.detail.value.source_name, 't2050')
  panel.search.value = 'PRICE'
  await settle()
  assert.equal(panel.visibleTables.value.length, 1)
  assert.equal(panel.detail.value.source_name, 't2099')
  assert.equal(panel.currentRows.value[0].source.name, 'unit_price')
  panel.search.value = 'idx_'
  await settle()
  assert.equal(panel.tab.value, 'keys')
  assert.equal(panel.visibleRows.value[0].source.name, 'idx_child')
  assert.deepEqual(seen.map(item => item.index), [0, 2050, 2099, 1700])
  panel.search.value = ''
  panel.selectPage(2)
  await settle()
  assert.deepEqual(unavailable, [['unavailable', '无权访问']])
  assert.equal(panel.detail.value, undefined)
})

test('table directory selects the first difference and searches mapped fields without dropping unchanged context', async t => {
  const panel = directory(t, [account, orders, products])
  assert.equal(panel.visibleTables.value.length, 2)
  assert.equal(panel.active.value.name, 'Orders')
  assert.equal(panel.visibleRows.value.length, 2)
  panel.mode.value = 'type'
  assert.deepEqual(Array.from(panel.visibleRows.value, row => row.source.name), ['price'])
  panel.mode.value = 'all'
  assert.equal(panel.visibleRows.value.length, 3)
  panel.selectTable(2)
  await Vue.nextTick()
  assert.equal(panel.tab.value, 'keys')
  panel.chooseTab('columns')
  assert.equal(panel.mode.value, 'all')
  panel.search.value = 'PRICE'
  await Vue.nextTick()
  assert.equal(panel.active.value.name, 'Orders')
  assert.equal(panel.visibleRows.value.length, 1)
  panel.search.value = 'id'
  await Vue.nextTick()
  assert.equal(panel.mode.value, 'all')
  assert.equal(panel.visibleRows.value[0].status, 'same')
  panel.filter.value = 'same'
  await Vue.nextTick()
  assert.equal(panel.active.value.name, 'accounts')
  panel.search.value = 'not-found'
  await Vue.nextTick()
  assert.equal(panel.active.value, undefined)
  assert.equal(directory(t, [account]).mode.value, 'all')
})

function gridProps(rows, tab = 'columns', expanded = new Set(), options = {}) {
  return { table: orders, tab, rows, expanded, sourceLabel: 'MySQL', targetLabel: 'PostgreSQL', ...options }
}

async function renderGrid(...args) {
  const app = Vue.createSSRApp(grid, gridProps(...args))
  app.component('icon-right', () => null)
  return renderToString(app)
}

async function renderComparison(table, props = {}) {
  const app = Vue.createSSRApp(comparisonView, {
    tables: [table], sourceLabel: '达梦', targetLabel: 'Vastbase', totalChanges: 1, selectedCount: 0, ...props,
  })
  for (const name of ['icon-layers', 'icon-list', 'icon-storage', 'icon-search', 'icon-arrow-right', 'icon-expand',
    'icon-shrink', 'icon-right', 'a-select', 'a-option', 'a-input', 'a-pagination', 'a-button', 'a-empty', 'a-spin']) {
    app.component(name, () => null)
  }
  app.component('a-alert', (_, { slots }) => Vue.h('aside', slots.default()))
  return renderToString(app)
}

test('the change list shows the full count alongside selections, including a zero-difference result', async () => {
  const selected = await renderComparison(orders, { totalChanges: 37761, selectedCount: 2 })
  assert.match(selected, /变更清单.*37,761.*已选 2/)
  const empty = await renderComparison(account, { totalChanges: 0 })
  assert.match(empty, /class="changes-button"[^>]*disabled[^>]*>.*变更清单.*>0</)
})

function highlights(html, field) {
  return Array.from(html.matchAll(/<\w+ ([^>]+)>([^<]+)/g))
    .filter(([, attrs]) => attrs.includes('data-field="' + field + '"') && /\bhighlight\b/.test(attrs))
    .map(([, , value]) => value)
}

test('case-only mappings expand to the actual names while conflicting tables remain distinct', async t => {
  const row = { ...equal, source: column('USER_ID', 'INTEGER'), expected: column('user_id', 'integer'),
    target: column('User_Id', 'integer') }
  const matched = { ...account, source_name: 'ORDERS', expected_name: 'orders', target_name: 'Orders', columns: [row] }
  const review = { ...account, status: 'review', target_name: undefined, expected_name: 'users', reason: '名称冲突' }
  const panel = directory(t, [matched, { ...review, source_name: 'Users' }, { ...review, source_name: 'USERS' }])
  assert.deepEqual(Array.from(panel.visibleTables.value, item => item.name), ['Users', 'USERS'])
  panel.filter.value = 'all'
  panel.search.value = 'user_id'
  await Vue.nextTick()
  assert.equal(panel.active.value.title, 'ORDERS → Orders')
  const html = await renderGrid(panel.visibleRows.value)
  assert.match(html, /USER_ID/)
  assert.doesNotMatch(html, /highlight|user_id|User_Id/)
  const details = await renderGrid([row], 'columns', new Set([row]))
  assert.match(details, /user_id/)
  assert.match(details, /User_Id/)
  const renamed = await renderGrid([{ ...row, target: column('account_id', 'integer') }])
  assert.match(renamed, /account_id/)
})

test('only changed attributes appear on both sides, with empty literals distinct from absent defaults', async () => {
  const row = {
    kind: 'column', status: 'different', source: column('label', 'text', { default: '', comment: '<b>名称</b>' }),
    target: column('label', 'text', { nullable: false }), changed_fields: ['default', 'nullable', 'comment'],
  }
  const html = await renderGrid([row])
  assert.doesNotMatch(html, /data-field="type"|>text<|<b>名称<\/b>/)
  for (const label of ['可空性不同', '默认值不同', '注释不同']) assert.ok(html.includes(label))
  assert.deepEqual(highlights(html, 'nullable'), ['NULL', 'NOT NULL'])
  assert.deepEqual(highlights(html, 'default'), ['&#39;&#39;', '无'])
  assert.deepEqual(highlights(html, 'comment'), ['&lt;b&gt;名称&lt;/b&gt;', '无'])
  const all = await renderGrid([row, equal], 'columns', new Set(), { showAll: true })
  assert.match(all, />text</)
  assert.match(all, /int\(11\)/)
  assert.match(all, /integer/)
  assert.deepEqual(highlights(all, 'type'), [])
  assert.deepEqual(highlights(all, 'nullable'), ['NULL', 'NOT NULL'])
})

test('a comment change alone hides the type, conventional mapping and matching nullability', async () => {
  const row = {
    kind: 'column', status: 'different', changed_fields: ['comment'],
    source: column('Memo', 'varchar(40)', { comment: '备注' }),
    expected: column('memo', 'varchar(40)', { comment: '备注' }),
    target: column('memo', 'varchar(40)'),
  }
  const compact = await renderGrid([row])
  assert.deepEqual(highlights(compact, 'comment'), ['备注', '无'])
  assert.doesNotMatch(compact, /varchar|NULL|映射后|>memo</)
  const expanded = await renderGrid([row], 'columns', new Set([row]))
  assert.match(expanded, /varchar\(40\) NULL/)
})

test('confirmed missing columns, missing tables and target-only columns keep their own statuses', async () => {
  const html = await renderGrid([orders.columns[2], { kind: 'column', status: 'extra', target: column('old', 'text') }])
  assert.match(html, /目标缺列/)
  assert.match(html, /目标独有/)
  assert.doesNotMatch(html, /未匹配|需人工核查/)
  // Older reports lack target_missing, but the table status can still confirm absence.
  const missing = await renderComparison({ ...orders, target_name: undefined, status: 'missing', columns: [orders.columns[2]] })
  assert.equal(missing.match(/目标表不存在/g)?.length, 1)
  assert.match(missing, /class="absent"[^>]*>—</)
  assert.doesNotMatch(missing, /未匹配|目标缺列|无此表|class="warning"/)
})

test('the folded comparison explains target defaults and changes hidden by identical raw types', async () => {
  const html = await renderGrid([{
    kind: 'column', status: 'different', changed_fields: ['type', 'collation'],
    source: column('note', 'text'),
    expected: column('note', 'longtext', { collation: 'utf8mb4_general_ci' }),
    target: column('note', 'text', { collation: 'utf8mb4_bin' }),
  }])
  assert.match(html, /预期目标/)
  assert.deepEqual(highlights(html, 'type'), ['longtext', 'text'])
  assert.deepEqual(highlights(html, 'collation'), ['utf8mb4_general_ci', 'utf8mb4_bin'])
})

const reviewLength = {
  kind: 'column', status: 'review', changed_fields: ['type'], change_ids: ['length'],
  source: column('ROW_GUID', 'VARCHAR(200)', { nullable: false }),
  expected: column('row_guid', 'character varying(200)', { nullable: false }),
  target: column('row_guid', 'varchar(50)', { nullable: false }),
  reason: '达梦按字节计长，PG 系按字符计长，需要人工核查',
}

test('missing target with manual CREATE review shows one header, eight placeholders and only relevant warnings', async t => {
  const columns = [
    column('ROWGUID', 'VARCHAR(200)'), column('CATEGORYNAME', 'VARCHAR(200)'), column('CATEGORYSIGN', 'VARCHAR(200)'),
    column('ORDERNUMBER', 'INT'), column('PARENTGUID', 'VARCHAR(200)'), column('SERVERGUID', 'VARCHAR(200)'),
    column('CANEDIT', 'INT'), column('OPERATEDATE', 'TIMESTAMP(6)'),
  ].map(source => ({ kind: 'column', status: 'review', source, reason: source.name === 'ROWGUID' ? reviewLength.reason : undefined }))
  const table = {
    source_name: 'ACT_FLOW_CATEGORY', expected_name: 'act_flow_category', target_missing: true, status: 'review',
    reason: 'rowguid：' + reviewLength.reason, columns, change_ids: ['create'],
    keys: [{ kind: 'primary', status: 'review', source: { kind: 'primary', name: 'pk', columns: ['ROWGUID'] } }],
    properties: [{ kind: 'comment', status: 'review', source: '' }],
  }
  const html = await renderComparison(table)
  assert.equal(html.match(/目标表不存在/g)?.length, 1)
  assert.match(html, /源库 8 列.*目标表不存在.*reason-content.*rowguid：达梦按字节计长/)
  assert.equal(html.match(/class="absent"[^>]*>—</g)?.length, 8)
  assert.equal(html.match(/class="warning"/g)?.length, 1)
  assert.match(html, /展开 ROWGUID 的核查原因/)
  assert.doesNotMatch(html, /未匹配|目标缺列|无此表/)
  const expanded = await renderGrid(columns, 'columns', new Set(columns), { table })
  assert.match(expanded, /核查原因.*达梦按字节计长/)
  assert.doesNotMatch(expanded, /未匹配|目标表不存在|表级提示/)

  const panel = directory(t, [table, { ...table, source_name: 'Other', target_missing: undefined, reason: '目标名称冲突' }])
  assert.equal(panel.counts.value.find(item => item.status === 'review').count, 2)
  assert.equal(panel.counts.value.find(item => item.status === 'missing').count, 1)
  panel.filter.value = 'review'
  assert.equal(panel.visibleTables.value.length, 2)
  panel.filter.value = 'missing'
  assert.deepEqual(Array.from(panel.visibleTables.value, item => item.name), ['ACT_FLOW_CATEGORY'])
  for (const tab of ['keys', 'properties']) {
    panel.chooseTab(tab)
    assert.equal(panel.targetMissing.value, true)
    assert.equal(panel.showReviewLegend.value, false)
    const rows = await renderGrid(table[tab], tab, new Set(), { table })
    assert.match(rows, /class="absent"[^>]*>—</)
    assert.doesNotMatch(rows, /未匹配|class="warning"/)
  }
})

test('unresolved table matches and old review reports do not imply a missing target', async () => {
  const row = { kind: 'column', status: 'review', source: column('id', 'INT') }
  for (const reason of ['多个目标表仅大小写不同', reviewLength.reason]) {
    const html = await renderComparison({ ...orders, target_name: undefined, status: 'review', reason, columns: [row] })
    assert.match(html, /目标库 未匹配/)
    assert.match(html, /class="unmatched">未匹配/)
    assert.doesNotMatch(html, /目标表不存在/)
  }
})

test('mapped length differences highlight both parameters and keep the review reason behind expansion', async () => {
  const row = reviewLength
  const html = await renderGrid([row])
  assert.deepEqual(highlights(html, 'type'), ['200', '50'])
  assert.match(html, /长度参数不同/)
  assert.doesNotMatch(html, /row_guid|character varying|NOT NULL|达梦按字节计长|>需人工核查</)
  assert.match(html, /aria-label="需人工核查，展开 ROW_GUID 的核查原因"/)
  const details = await renderGrid([row], 'columns', new Set([row]), { table: { ...orders, reason: row.reason } })
  assert.ok(details.includes(row.reason))
  assert.match(details, /character varying\(200\)/)
  assert.match(details, /row_guid/)
  assert.match(details, /NOT NULL/)
})

test('review-only columns remain visible but do not count as type differences or claim a missing column', async t => {
  const unmatched = {
    kind: 'column', status: 'review', source: column('TENANTGUID', 'VARCHAR(200)'),
    expected: column('tenantguid', 'character varying(200)'), reason: '目标存在仅大小写不同的列',
  }
  const table = { ...orders, status: 'review', columns: [reviewLength, unmatched, equal] }
  const panel = directory(t, [table])
  assert.equal(panel.visibleRows.value.length, 2)
  assert.equal(panel.typeCount.value, 1)
  assert.equal(panel.showReviewLegend.value, true)
  const html = await renderGrid([unmatched])
  assert.match(html, /TENANTGUID/)
  assert.match(html, /VARCHAR\(200\)/)
  assert.match(html, /未匹配/)
  assert.doesNotMatch(html, /目标缺列|highlight|目标存在仅大小写/)
  const details = await renderGrid([unmatched], 'columns', new Set([unmatched]))
  assert.ok(details.includes(unmatched.reason))
  const blocked = { ...price, status: 'review', changed_fields: [] }
  const fallback = await renderGrid([blocked], 'columns', new Set([blocked]),
    { table: { ...table, reason: '多个源表映射到同一目标表' } })
  assert.match(fallback, /表级提示.*多个源表映射到同一目标表/)
  assert.doesNotMatch(fallback, /highlight|类型不同/)
  panel.mode.value = 'type'
  assert.deepEqual(Array.from(panel.visibleRows.value), [reviewLength])
  panel.chooseTab('keys')
  assert.equal(panel.showReviewLegend.value, false)
})

function mountGrid(t, ...args) {
  const events = [], buttons = []
  const renderer = Vue.createRenderer({
    createElement(tag) {
      const el = {}
      if (tag === 'button') buttons.push(el)
      return el
    },
    createText: () => ({}), createComment: () => ({}), setElementText() {}, insert() {}, remove() {},
    patchProp(el, name, _, value) { el[name] = value },
  })
  const app = renderer.createApp(grid, {
    ...gridProps(...args),
    onToggle: row => events.push(['toggle', row]),
    onLocate: ids => events.push(['locate', ids]),
  })
  app.component('icon-right', () => null)
  app.mount({})
  t.after(() => app.unmount())
  return { buttons, events }
}

test('the warning and field name toggle details separately from change-list navigation', t => {
  const { buttons, events } = mountGrid(t, [reviewLength])
  const warning = buttons.find(b => b['aria-label']?.includes('需人工核查'))
  const name = buttons.find(b => b['aria-label'] === '展开 ROW_GUID 的属性')
  const locate = buttons.find(b => b.title === '在变更清单中查看')
  assert.ok(warning && name && locate)
  assert.notEqual(warning, locate)
  warning.onClick({})
  name.onClick({})
  locate.onClick({})
  assert.deepEqual(events, [['toggle', reviewLength], ['toggle', reviewLength], ['locate', ['length']]])
})

test('composite indexes show the changed positions and separate prefix and direction differences', async () => {
  const source = { kind: 'index', name: 'idx_route', columns: ['channel_id', 'status', 'name', 'updated_at'],
    prefix_lengths: [0, 0, 32, 0], descending: [false, false, false, true], method: 'btree' }
  const target = { ...source, columns: ['channel_id', 'priority', 'name', 'updated_at'],
    prefix_lengths: [0, 0, 16, 0], descending: [] }
  const row = { kind: 'index', status: 'different', source, target, changed_fields: ['columns', 'descending', 'prefix_lengths'] }
  const html = await renderGrid([row], 'keys')
  assert.match(html, /第 2 列不同/)
  assert.deepEqual(highlights(html, 'columns'), ['status', 'priority'])
  assert.deepEqual(highlights(html, 'descending'), ['DESC', 'ASC'])
  assert.deepEqual(highlights(html, 'prefix_lengths'), ['32', '16'])
  const lines = html.split('</tr>').slice(1, -1).map(line => line.replace(/<[^>]+>/g, ''))
  assert.equal(lines.length, 3)
  assert.ok(lines.some(line => /updated_at DESC.*updated_at ASC.*排序方向不同/.test(line)))
  assert.ok(lines.some(line => /name\(32\).*name\(16\).*前缀长度不同/.test(line)))
  assert.doesNotMatch(html, /channel_id|BTREE|映射后/)
  const expanded = await renderGrid([row], 'keys', new Set([row]))
  assert.match(expanded, /channel_id.*status.*name\(32\).*updated_at DESC.*USING BTREE/)
})

test('foreign keys and CHECK constraints highlight just the rule or operator and expand to full definitions', async () => {
  const fk = { kind: 'foreign', name: 'fk_channel', ref_table: 'channel', columns: ['channel_id'],
    ref_columns: ['id'], on_delete: 'CASCADE', on_update: 'RESTRICT' }
  const rule = { kind: 'foreign', status: 'different', source: fk, target: { ...fk, on_delete: 'RESTRICT' }, changed_fields: ['on_delete'] }
  const check = { kind: 'check', name: 'ck_weight', definition: 'weight >= 0' }
  const constraint = { kind: 'check', status: 'review', source: check, target: { ...check, definition: 'weight > 0' },
    changed_fields: ['definition'], reason: '检查约束需要手工处理' }
  const rows = [rule, constraint]
  const html = await renderGrid(rows, 'keys')
  assert.match(html, /外键/)
  assert.deepEqual(highlights(html, 'on_delete'), ['CASCADE', 'RESTRICT'])
  assert.deepEqual(highlights(html, 'definition'), ['&gt;=', '&gt;'])
  assert.doesNotMatch(html, /channel_id|REFERENCES|ON UPDATE|检查约束需要手工处理/)
  const expanded = await renderGrid(rows, 'keys', new Set(rows))
  assert.match(expanded, /\(channel_id\) REFERENCES channel\(id\) ON DELETE CASCADE ON UPDATE RESTRICT/)
  assert.match(expanded, /CHECK \(weight &gt;= 0\)/)
  assert.match(expanded, /检查约束需要手工处理/)
})

test('key comparisons keep projections and manual creation separate from unconfirmed matches', async () => {
  const key = { kind: 'index', name: 'idx_user', columns: ['team', 'user_id'] }
  const row = { kind: 'index', status: 'different', source: key, target: key, changed_fields: ['columns'],
    expected: { ...key, columns: ['team', 'owner_id'] } }
  const projected = await renderGrid([row], 'keys')
  assert.match(projected, /预期目标/)
  assert.deepEqual(highlights(projected, 'columns'), ['owner_id', 'user_id'])
  assert.doesNotMatch(projected, /team/)
  assert.match(await renderGrid([row], 'keys', new Set([row])), /映射后（预期）.*team, owner_id/)
  const caseMatch = { ...row, expected: { ...key, columns: ['id', 'user_id'] }, target: { ...key, columns: ['ID', 'owner_id'] } }
  const matched = { ...equal, target: column('ID', 'int') }
  const compact = await renderGrid([caseMatch], 'keys', new Set(), { table: { ...orders, columns: [matched] } })
  assert.deepEqual(highlights(compact, 'columns'), ['user_id', 'owner_id'])
  assert.match(compact, /第 2 列不同/)
  const missing = { kind: 'unique', status: 'missing', source: { ...key, kind: 'unique' }, reason: '已有表的键约束需人工处理' }
  const html = await renderGrid([missing], 'keys')
  assert.match(html, /目标缺少/)
  assert.match(html, /class="warning"/)
  assert.doesNotMatch(html, /未匹配|已有表的键约束/)
  assert.match(await renderGrid([missing], 'keys', new Set([missing])), /不存在.*已有表的键约束/)
  const review = await renderGrid([{ ...missing, status: 'review' }], 'keys')
  assert.match(review, /未匹配/)
  assert.doesNotMatch(review, /目标缺少|highlight/)
})

test('a review reason stays with its object across tabs, but table-level notices stay visible', t => {
  const check = { kind: 'check', status: 'review', reason: '检查约束需要手工处理' }
  const table = { ...account, status: 'review', keys: [check], reason: check.reason }
  const panel = directory(t, [table, { ...table, source_name: 'blocked', reason: '多个源表映射到同一目标表' }])
  assert.equal(panel.tab.value, 'keys')
  assert.equal(panel.showReviewLegend.value, true)
  assert.equal(panel.tableNotice.value, undefined)
  panel.chooseTab('properties')
  assert.equal(panel.tableNotice.value, undefined)
  assert.equal(panel.showReviewLegend.value, false)
  panel.selectTable(1)
  assert.equal(panel.tableNotice.value, '多个源表映射到同一目标表')
})

test('text comparisons keep unchanged ranges, insertions and complete Unicode characters distinct', () => {
  const marks = parts => Array.from(parts.filter(part => part.changed), part => part.text)
  const bounds = textDiff.schemaTextDiff('n >= 0 AND n <= 10', 'n > 0 AND n < 10', 'definition')
  assert.deepEqual(marks(bounds.source), ['>=', '<='])
  assert.deepEqual(marks(bounds.target), ['>', '<'])
  const added = textDiff.schemaTextDiff('渠道配置', '渠道🟢配置', 'comment')
  assert.deepEqual(marks(added.source), [])
  assert.deepEqual(marks(added.target), ['🟢'])
})

test('table comments keep the differing phrase in context and distinguish empty text from missing objects', async () => {
  const source = '上游渠道路由配置，按渠道维护上游地址和请求策略。'
  const target = source.replace('路由', '转发')
  const row = { kind: 'comment', status: 'different', source, target, changed_fields: ['comment'] }
  const html = await renderGrid([row], 'properties')
  assert.match(html, /表注释/)
  assert.deepEqual(highlights(html, 'comment'), ['路由', '转发'])
  assert.doesNotMatch(html, /请求策略/)
  const expanded = await renderGrid([row], 'properties', new Set([row]))
  assert.ok(expanded.includes(source) && expanded.includes(target))
  const empty = await renderGrid([{ ...row, target: '' }], 'properties')
  assert.match(empty, /无注释/)
  assert.doesNotMatch(empty, /不存在|未匹配/)
})

test('a manual table change marks its property and keeps review separate from change-list navigation', async t => {
  const row = { kind: 'collation', status: 'different', source: 'utf8mb4_bin', target: 'utf8mb4_general_ci',
    changed_fields: ['collation'], change_ids: ['options'] }
  const reason = '已有表的引擎或默认排序规则需要人工处理'
  const { view } = setup(t, { plan: { changes: [
    { id: 'options', kind: 'table_definition', status: 'manual', reason },
    { id: 'other', kind: 'table_comment', status: 'manual', reason: '其他变更原因' },
    { id: 'auto', kind: 'table_comment', status: 'applicable', reason: '可自动处理' },
  ] } })
  await compare(view)
  const manualReasons = view.manualReasons.value
  assert.deepEqual([...manualReasons.keys()], ['options', 'other'])
  const args = [[row], 'properties', new Set(), { manualReasons }]
  const html = await renderGrid(...args)
  assert.deepEqual(highlights(html, 'collation'), ['bin', 'general_ci'])
  assert.doesNotMatch(html, /已有表的引擎|其他变更原因/)
  const { buttons, events } = mountGrid(t, ...args)
  buttons.find(b => b.class === 'warning').onClick({})
  buttons.find(b => b.class === 'locate').onClick({})
  assert.deepEqual(events, [['toggle', row], ['locate', ['options']]])
  const expanded = await renderGrid([row], 'properties', new Set([row]), { manualReasons })
  assert.ok(expanded.includes(reason))
  assert.doesNotMatch(expanded, /其他变更原因/)

  const same = { kind: 'engine', status: 'same', source: 'InnoDB', target: 'InnoDB' }
  const panel = directory(t, [{ ...orders, reason, properties: [row, same] }], manualReasons)
  panel.chooseTab('properties')
  assert.equal(panel.showReviewLegend.value, true)
  assert.equal(panel.tableNotice.value, undefined)
  panel.toggleAll()
  assert.deepEqual([...panel.expanded], [row])
  panel.mode.value = 'all'
  assert.equal(panel.allExpanded.value, false)
  panel.toggleAll()
  assert.equal(panel.expanded.has(same), true)
  panel.chooseTab('columns')
  assert.equal(panel.showReviewLegend.value, false)
  assert.equal(panel.tableNotice.value, reason)
  panel.chooseTab('properties')
  assert.equal(panel.allExpanded.value, true)
})

test('MySQL table defaults are shown as expected target values even when the source has no such property', async () => {
  const html = await renderGrid([
    { kind: 'engine', status: 'missing', expected: 'InnoDB' },
    { kind: 'charset', status: 'same', expected: 'utf8mb4', target: 'utf8mb4' },
    { kind: 'collation', status: 'different', expected: 'utf8mb4_bin', target: 'latin1_bin', changed_fields: ['collation'] },
  ], 'properties')
  assert.equal(html.match(/预期目标/g)?.length, 3)
  assert.match(html, /存储引擎.*预期目标.*InnoDB/)
  assert.match(html, /字符集.*预期目标.*utf8mb4/)
  assert.match(html.replace(/<[^>]+>/g, ''), /排序规则.*预期目标.*utf8mb4_bin.*latin1_bin/)
  assert.deepEqual(highlights(html, 'collation'), ['utf8mb4', 'latin1'])
})

test('Dameng identity parameters are visible in changed and expanded columns', async () => {
  const row = {
    kind: 'column', status: 'different', changed_fields: ['identity'],
    source: column('ID', 'INT', { identity: 'identity(10,3)' }), target: column('ID', 'INT', { identity: 'identity(1,1)' }),
  }
  const html = await renderGrid([row])
  assert.match(html, /自增/)
  assert.deepEqual(highlights(html, 'identity'), ['IDENTITY(10,3)', 'IDENTITY(1,1)'])
  const native = { ...row, status: 'same', target: row.source, changed_fields: [] }
  assert.match(await renderGrid([native], 'columns', new Set([native])), /IDENTITY\(10,3\)/)
})

test('type parameter highlighting uses backend differences and preserves complete values', async () => {
  for (const [from, to, expected] of [
    ['varchar(500)', 'varchar(1500)', ['500', '1500']],
    ['decimal(12,2)', 'decimal(12, 4)', ['2', '4']],
    ['numeric(12, 2)', 'numeric(18,4)', ['12', '2', '18', '4']],
    ['timestamp(0) without time zone', 'timestamp(3) without time zone', ['0', '3']],
    ['int(11)', 'bigint(20)', ['int(11)', 'bigint(20)']],
    ['int(11)', 'int(20) unsigned', ['int(11)', 'int(20) unsigned']],
    ['TEXT', 'varchar(1500)', ['TEXT', 'varchar(1500)']],
    ["enum('A')", "enum('B')", ['enum(&#39;A&#39;)', 'enum(&#39;B&#39;)']],
  ]) {
    const html = await renderGrid([{ ...price, source: column('c', from), target: column('c', to) }])
    assert.deepEqual(highlights(html, 'type'), expected, to)
    const text = html.replace(/<[^>]+>/g, '').replaceAll('&#39;', "'")
    assert.ok(text.includes(from) && text.includes(to), text)
  }
  const equivalent = await renderGrid([{ ...equal, target: column('id', 'int(10)') }])
  assert.doesNotMatch(equivalent, /highlight/)
  const mapped = await renderGrid([{ ...price, expected: column('price', 'numeric(12,2)') }])
  assert.deepEqual(highlights(mapped, 'type'), ['12', '10'])
  assert.match(mapped, /精度不同/)
  const converted = await renderGrid([{ ...price, expected: column('price', 'numeric(9,2)') }])
  assert.deepEqual(highlights(converted, 'type'), ['decimal(12,2)', 'numeric(10,2)'])
})

test('compact field rows hide repeated metadata, retain other differences and expand independently', async () => {
  const attrs = { charset: 'utf8mb4', collation: 'utf8mb4_general_ci' }
  const first = { ...price, source: column('upstream_encode_name', 'varchar(500)', attrs),
    target: column('upstream_encode_name', 'varchar(1500)', attrs) }
  const second = { kind: 'column', status: 'extra', target: column('pingurl', 'varchar(200)', attrs) }
  const rows = [first, second]
  const compact = await renderGrid(rows)
  assert.doesNotMatch(compact, /utf8mb4/)
  assert.equal(compact.match(/aria-expanded="false"/g).length, 2)
  assert.match(compact, /目标独有/)
  const expanded = await renderGrid(rows, 'columns', new Set([second]))
  assert.equal(expanded.match(/utf8mb4_general_ci/g).length, 1)
  assert.match(expanded, /aria-label="收起 pingurl 的属性"/)
  assert.match(expanded, /aria-label="展开 upstream_encode_name 的属性"/)
  const changed = await renderGrid([{ ...first, target: { ...first.target, collation: 'utf8mb4_bin' },
    changed_fields: ['type', 'collation'] }])
  assert.deepEqual(highlights(changed, 'type'), ['500', '1500'])
  assert.deepEqual(highlights(changed, 'collation'), ['utf8mb4_general_ci', 'utf8mb4_bin'])
  assert.doesNotMatch(changed, /字符集/)
})

test('expand all follows the visible objects and switching tables clears expanded rows', async t => {
  const panel = directory(t, [orders, products])
  panel.toggleRow(price)
  assert.equal(panel.allExpanded.value, false)
  panel.mode.value = 'type'
  assert.equal(panel.allExpanded.value, true)
  panel.toggleAll()
  assert.equal(panel.expanded.size, 0)
  panel.mode.value = 'all'
  panel.toggleAll()
  assert.equal(panel.expanded.size, 3)
  panel.chooseTab('keys')
  assert.equal(panel.allExpanded.value, false)
  panel.chooseTab('columns')
  assert.equal(panel.allExpanded.value, true)
  panel.selectTable(1)
  await Vue.nextTick()
  assert.equal(panel.expanded.size, 0)
  panel.toggleAll()
  assert.equal(panel.expanded.has(products.keys[0]), true)
  assert.match(await renderGrid(products.keys, 'keys', panel.expanded), /目标独有.*\(id\)/)
})
