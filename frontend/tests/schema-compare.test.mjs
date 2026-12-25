import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'

const { descriptor } = parse(readFileSync(new URL('../src/views/SchemaCompareView.vue', import.meta.url), 'utf8'))
const { outputText } = ts.transpileModule(`${descriptor.scriptSetup.content}
  export { form, plan, planUsed, rows, selectedKeys, missingDependencies, selectedChanges, canPreview,
    previewVisible, compareError, canCompare, applyResults, applyError, loadSetup, selectConnection, runCompare, openPreview,
    selectDependencies, runApply, selectCatalog, scopeName, lists, tableList, loadTables, loadNamespaces,
    loadCatalogs, sideConnections, sqlText,
    preserveCaseAllowed, damengVastbase, caseModeHint, selectedTableCount,
    openChangeList, listVisible, listScope, clearListFilters, visibleRows, focusedIDs, clock };`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
})

const connections = [
  { id: 1, db_type: 'mysql' }, { id: 2, db_type: 'postgres' }, { id: 3, db_type: 'oracle' },
  { id: 4, db_type: 'dameng' }, { id: 5, db_type: 'vastbase' },
]

const changes = [
  { id: 'fk', table: 'orders', kind: 'foreign', status: 'applicable', depends_on: ['index'], order: 50, execution_order: 4 },
  { id: 'extra', table: 'archive', kind: 'table_extra', status: 'manual' },
  { id: 'index', table: 'orders', kind: 'index', status: 'applicable', depends_on: ['table'], order: 30, execution_order: 2 },
  { id: 'table', table: 'orders', kind: 'table_missing', status: 'applicable', order: 10, execution_order: 1 },
  { id: 'later-table', table: 'users', kind: 'table_missing', status: 'applicable', order: 10, execution_order: 3 },
]

function setup(t, options = {}) {
  const compareCalls = [], applyCalls = [], notices = []
  const context = {
    exports: {},
    require(id) {
      switch (id) {
        case 'vue': return { ...Vue, onMounted() {}, onBeforeUnmount() {} }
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
          compareSchema: async request => {
            compareCalls.push(JSON.parse(JSON.stringify(request)))
            if (options.compareSchema) return options.compareSchema(request)
            if (options.compareError) throw options.compareError
            return { data: { plan_id: 'plan', expires_at: new Date(Date.now() + 60_000).toISOString(), changes, ...options.plan } }
          },
          applySchemaChanges: async (planID, ids) => {
            applyCalls.push({ planID, ids: Array.from(ids) })
            if (options.applyError) throw options.applyError
            return { data: { results: [{ ...changes[3], status: 'applied' }, { ...changes[2], status: 'failed' }] } }
          },
        }
        case '@/utils/connectionDatabase': return { isPostgresDatabase: type => ['postgres', 'vastbase'].includes(type) }
        case '@arco-design/web-vue': return { Message: { info: message => notices.push(message) } }
        case '@/utils/clipboard':
        case '@/utils/dbType': return {}
        default: throw new Error(`Unexpected import: ${id}`)
      }
    },
  }
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  scope.run(() => vm.runInNewContext(outputText, context))
  return { view: context.exports, compareCalls, applyCalls, notices }
}

async function compare(view, tableInput = 'MixedCaseTable') {
  await view.loadSetup()
  await view.selectConnection('source', 1)
  await view.selectConnection('target', 2)
  view.form.tableInput = tableInput
  await view.runCompare()
}

const crossPairs = [{ source: 'dameng', target: 'vastbase' }, { source: 'vastbase', target: 'dameng' }]
for (const pair of crossPairs) {
  test(`${pair.source} to ${pair.target} preserves SQL names and invalidates preview on case change`, async t => {
    const source = connections.find(conn => conn.db_type === pair.source).id
    const target = connections.find(conn => conn.db_type === pair.target).id
    const toDameng = pair.target === 'dameng'
    const newColumn = toDameng ? 'TOTAL' : 'total'
    const sql = `ALTER TABLE "Dst"."oRdErS" ADD "${newColumn}" INT`
    const table = { source_name: 'Orders', target_name: 'oRdErS', change_ids: ['add', 'review'] }
    const { view, compareCalls, applyCalls } = setup(t, {
      pairs: crossPairs,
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
  await view.selectConnection('source', 4)
  assert.equal(view.plan.value, null)
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.form.preserveCase, false)
  view.form.preserveCase = true
  await view.selectConnection('source', 1)
  await view.selectConnection('target', 4)
  assert.equal(view.preserveCaseAllowed.value, false)
  assert.equal(view.damengVastbase.value, false)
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
  finish({ data: { plan_id: 'obsolete', changes } })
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
  const { view, applyCalls, compareCalls } = setup(t, { applyError: { response: { data: { error: '目标结构已变化，请重新比对' } } } })
  await compare(view)
  view.selectedKeys.value = ['table']
  view.openPreview()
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
  const { view, compareCalls, notices, applyCalls } = setup(t, {
    pairs: pgPair, connections: [conn],
    listQueryCatalogs: async () => ({ data: ['db_a', 'db_b'] }),
    listQueryNamespaces: async (...args) => { schemas.push(args); return { data: ['public'] } },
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
  assert.deepEqual(tables[1], { connection_id: 2, catalog: 'db_b', namespace: 'public' })
  await view.runCompare()
  assert.equal('tables' in compareCalls[1], false)
  view.form.tables = ['Orders']
  view.form.source.namespace = 'other'
  assert.equal(view.form.tables.length, 0)
  assert.equal(tables[2].namespace, 'other')
})

test('manual catalog, schema and table names survive list failures and retries', async t => {
  let failed = true
  const load = names => async () => {
    if (failed) throw new Error('unavailable')
    return { data: names }
  }
  const { view, compareCalls } = setup(t, {
    pairs: pgPair,
    listQueryCatalogs: load(['default']),
    listQueryNamespaces: load(['public']),
    listSchemaCompareTables: load(['visible']),
  })
  await view.loadSetup()
  await view.selectConnection('source', 2)
  await view.selectConnection('target', 2)
  assert.match(view.lists.source.catalogs.error, /可手动输入/)
  await view.selectCatalog('source', 'manual_a')
  await view.selectCatalog('target', 'manual_b')
  assert.match(view.lists.source.schemas.error, /可手动输入/)
  assert.equal(view.canCompare.value, false)
  view.form.source.namespace = 'acct'
  view.form.target.namespace = 'acct'
  view.form.tableInput = 'InVisible'
  await new Promise(resolve => setImmediate(resolve))
  assert.match(view.tableList.value.error, /可手动输入/)
  failed = false
  await Promise.all([view.loadCatalogs('source'), view.loadNamespaces('source'), view.loadTables()])
  assert.equal(view.lists.source.catalogs.error, '')
  assert.equal(view.lists.source.schemas.error, '')
  assert.deepEqual(Array.from(view.tableList.value.names), ['visible'])
  await view.runCompare()
  assert.deepEqual(compareCalls[0].source, { connection_id: 2, catalog: 'manual_a', namespace: 'acct' })
  assert.deepEqual(compareCalls[0].target, { connection_id: 2, catalog: 'manual_b', namespace: 'acct' })
  assert.deepEqual(compareCalls[0].tables, ['InVisible'])
})

test('late catalogs, schemas and table names cannot replace the current source range', async t => {
  let finishCatalogs, finishSchemas, finishTables
  const { view } = setup(t, {
    pairs: pgPair,
    listQueryCatalogs: () => new Promise(resolve => { finishCatalogs = resolve }),
    listQueryNamespaces: async (_, db) => db === 'old'
      ? new Promise(resolve => { finishSchemas = resolve }) : { data: ['public'] },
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
  finishCatalogs({ data: ['old'] })
  finishSchemas({ data: ['stale'] })
  await Promise.all([oldCatalog, currentConnection])
  assert.equal(view.scopeName('source'), 'new / public')
  assert.deepEqual(Array.from(view.lists.source.schemas.names), ['public'])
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
  await view.runCompare()
  assert.equal(view.listVisible.value, false)
  assert.equal(view.previewVisible.value, false)
  assert.equal(view.selectedKeys.value.length, 0)
})

function component(name, inlineTemplate) {
  const { descriptor } = parse(readFileSync(new URL('../src/components/' + name + '.vue', import.meta.url), 'utf8'))
  const script = compileScript(descriptor, { id: name, inlineTemplate })
  const context = { exports: {}, Set, require: id => id === 'vue' ? Vue : {} }
  vm.runInNewContext(ts.transpileModule(script.content, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText, context)
  return context.exports.default
}

const comparison = component('SchemaComparison', false)
const grid = component('SchemaDefinitionGrid', true)
const column = (name, type, attrs = {}) => ({ name, type, nullable: true, default: null, ...attrs })
const equal = { kind: 'column', status: 'same', source: column('ID', 'int(11)'), expected: column('id', 'int'), target: column('id', 'integer') }
const price = { kind: 'column', status: 'different', source: column('price', 'decimal(12,2)'),
  target: column('price', 'numeric(10,2)'), changed_fields: ['type'], change_ids: ['amount'] }
const account = { source_name: 'accounts', target_name: 'accounts', status: 'same', columns: [equal], keys: [], properties: [], change_ids: [] }
const orders = { source_name: 'Orders', target_name: 'orders', status: 'different', columns: [equal, price,
  { kind: 'column', status: 'missing', source: column('memo', 'text'), change_ids: ['memo'] }], keys: [], properties: [], change_ids: ['amount', 'memo'] }
const products = { ...account, source_name: 'products', target_name: 'products', status: 'different',
  keys: [{ kind: 'index', status: 'extra', target: { name: 'idx', columns: ['id'] } }], change_ids: ['idx'] }

function directory(t, tables) {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  return scope.run(() => comparison.setup({ tables }, { expose() {}, emit() {} }))
}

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

async function renderGrid(rows, tab = 'columns', expanded = new Set()) {
  const app = Vue.createSSRApp(grid, { table: orders, tab, rows, expanded, sourceLabel: 'MySQL', targetLabel: 'PostgreSQL' })
  app.component('icon-right', () => null)
  return renderToString(app)
}

test('the comparison displays actual matched names and keeps case collisions available for review', async t => {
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
  assert.match(html, /USER_ID.*→ User_Id/)
  assert.doesNotMatch(html, /highlight/)
})

test('only the actual differing target properties are highlighted and values are escaped', async () => {
  const html = await renderGrid([equal, price, {
    kind: 'column', status: 'different', source: column('label', 'text', { default: '', comment: '<b>名称</b>' }),
    target: column('label', 'text', { nullable: false }), changed_fields: ['default', 'nullable', 'comment'],
  }, orders.columns[2], { kind: 'column', status: 'extra', target: column('old', 'text') }])
  assert.match(html, /映射后 int/)
  assert.match(html, /&lt;b&gt;名称&lt;\/b&gt;/)
  assert.match(html, /目标缺列/)
  assert.match(html, /目标独有/)
  assert.match(html, /不存在/)
  assert.doesNotMatch(html, /<td class="source">(?:(?!<\/td>)[\s\S])*highlight/)
  const highlights = Array.from(html.matchAll(/class="[^"]*highlight[^"]*" data-field="([^"]+)">([^<]+)</g), m => [m[1], m[2]])
  assert.deepEqual(highlights, [['type', 'numeric(10,2)'], ['nullable', 'NOT NULL'], ['default', '无'], ['comment', '无']])
})

test('foreign keys and table comments preserve both definitions, rule differences and review reasons', async () => {
  const fk = { kind: 'foreign', name: 'fk', ref_table: 'accounts', columns: ['account_id'], ref_columns: ['id'], on_delete: 'CASCADE' }
  const rule = { kind: 'foreign', status: 'different', source: fk, target: { ...fk, on_delete: 'SET NULL' }, changed_fields: ['on_delete'] }
  const keys = await renderGrid([
    rule,
    { kind: 'check', status: 'review', source: { name: 'positive', definition: 'price > 0' }, reason: '检查约束需要手工处理' },
  ], 'keys')
  assert.match(keys, /外键/)
  assert.match(keys, /account_id/)
  assert.doesNotMatch(keys, /引用表/)
  assert.match(await renderGrid([rule], 'keys', new Set([rule])), /引用表.*accounts/)
  assert.match(keys, /highlight[^>]*data-field="on_delete">SET NULL/)
  assert.match(keys, /检查约束需要手工处理/)
  assert.match(keys, /price &gt; 0/)
  const props = await renderGrid([{ kind: 'comment', source: '新说明', target: '', status: 'different' }], 'properties')
  assert.match(props, /表注释/)
  assert.match(props, /highlight[^>]*data-field="comment">无/)
  assert.doesNotMatch(props, /不存在/)
})

test('type parameter highlighting uses backend differences and preserves complete values', async () => {
  for (const [from, to, expected] of [
    ['varchar(500)', 'varchar(1500)', ['1500']],
    ['decimal(12,2)', 'decimal(12, 4)', ['4']],
    ['numeric(12, 2)', 'numeric(18,4)', ['18', '4']],
    ['timestamp(0) without time zone', 'timestamp(3) without time zone', ['3']],
    ['int(11)', 'bigint(20)', ['bigint(20)']],
    ['int(11)', 'int(20) unsigned', ['int(20) unsigned']],
    ['enum(\'A\')', 'enum(\'B\')', ['enum(&#39;B&#39;)']],
  ]) {
    const html = await renderGrid([{ ...price, source: column('c', from), target: column('c', to) }])
    const marked = Array.from(html.matchAll(/class="[^"]*highlight[^"]*" data-field="type">([^<]+)</g), m => m[1])
    assert.deepEqual(marked, expected, to)
    if (!to.includes("'")) assert.ok(html.replace(/<[^>]+>/g, '').includes(to), to)
  }
  const equivalent = await renderGrid([{ ...equal, target: column('id', 'int(10)') }])
  assert.doesNotMatch(equivalent, /highlight/)
  const mapped = await renderGrid([{ ...price, expected: column('price', 'numeric(12,2)') }])
  assert.match(mapped, /映射后 numeric\(12,2\)/)
  assert.match(mapped, /highlight[^>]*data-field="type">10</)
})

test('compact field rows hide repeated metadata, retain other differences and expand independently', async () => {
  const attrs = { charset: 'utf8mb4', collation: 'utf8mb4_general_ci' }
  const first = { ...price, source: column('upstream_encode_name', 'varchar(500)', attrs),
    target: column('upstream_encode_name', 'varchar(1500)', attrs) }
  const second = { kind: 'column', status: 'extra', target: column('pingurl', 'varchar(200)', attrs) }
  const rows = [first, second]
  const compact = await renderGrid(rows)
  assert.doesNotMatch(compact, /utf8mb4|attribute-line/)
  assert.equal(compact.match(/aria-expanded="false"/g).length, 2)
  assert.match(compact, /title="不存在"/)
  assert.match(compact, /aria-hidden="true">—/)
  const expanded = await renderGrid(rows, 'columns', new Set([second]))
  assert.equal(expanded.match(/utf8mb4_general_ci/g).length, 1)
  assert.match(expanded, /aria-expanded="true" aria-label="收起 pingurl 的属性"/)
  const changed = await renderGrid([{ ...first, target: { ...first.target, collation: 'utf8mb4_bin' },
    changed_fields: ['type', 'collation'] }])
  assert.match(changed, /utf8mb4_general_ci/)
  assert.match(changed, /highlight[^>]*data-field="collation">utf8mb4_bin/)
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
  assert.match(await renderGrid(products.keys, 'keys', panel.expanded), /名称/)
})
