import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

const source = name => readFileSync(new URL('../src/' + name, import.meta.url), 'utf8')
function load(code, dependencies = {}) {
  const context = {
    exports: {},
    require(name) {
      if (!(name in dependencies)) throw new Error('Unexpected import ' + name)
      return dependencies[name]
    },
  }
  const out = ts.transpileModule(code, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  vm.runInNewContext(out.outputText, context)
  return context.exports
}
const helpers = load(source('utils/dataCompare.ts'))
const plain = obj => JSON.parse(JSON.stringify(obj))

test('only the selected names keep mappings and count mode sends no column options', () => {
  const form = {
    scope: 'include', tables: ['A'], mode: 'count',
    mappings: [
      { source_table: 'A', target_table: 'a', columns: { ID: 'id' }, ignore_source: ['other'] },
      { source_table: 'B', target_table: 'b' },
    ],
  }
  assert.deepEqual(plain(helpers.compareRequest(form).mappings), [{ source_table: 'A', target_table: 'a' }])
  form.scope = 'exclude'
  assert.deepEqual(plain(helpers.compareRequest(form).mappings), [{ source_table: 'B', target_table: 'b' }])
  form.scope = 'all'
  form.mode = 'content'
  assert.deepEqual(plain(helpers.compareRequest(form).mappings), form.mappings)
  assert.deepEqual(plain(helpers.compareRequest(form).tables), [])
})

test('non-key columns can be explicitly excluded, but extra columns and repeated or ignored keys block saving', () => {
  const left = [{ name: 'id', primary_key: true }, { name: 'code' }, { name: 'ts' }]
  const right = [{ name: 'ID', primary_key: true }, { name: 'code' }, { name: 'extra' }]
  const mapped = { columns: { id: 'ID' }, ignore_source: ['ts'], ignore_target: ['extra'] }
  assert.equal(helpers.mappingIssue(mapped, left, right), '')
  assert.match(helpers.mappingIssue({ ...mapped, ignore_target: [] }, left, right), /extra/)
  assert.match(helpers.mappingIssue({ ...mapped, ignore_target: ['ID'] }, left, right), /主键/)
  assert.match(helpers.mappingIssue({ ...mapped, ignore_source: ['id'] }, left, right), /主键/)
  assert.match(helpers.mappingIssue({ ...mapped, columns: { id: 'ID', code: 'ID' } }, left, right), /重复/)
})

test('result filters include both table names and incomplete states', () => {
  const rows = [
    { source_table: 'A', target_table: 'OrderLine', status: 'passed' },
    { source_table: 'Order', target_table: 'B', status: 'mismatch' },
    { source_table: 'C', target_table: 'orders', status: 'unsupported' },
    { source_table: 'D', target_table: 'd', status: 'cancelled' },
  ]
  assert.deepEqual(helpers.filterComparisons(rows, 'order', 'all'), rows.slice(0, 3))
  assert.deepEqual(helpers.filterComparisons(rows, 'ORDER', 'mismatch'), [rows[1]])
  assert.deepEqual(helpers.filterComparisons(rows, '', 'incomplete'), rows.slice(2))
})

function setup(t, overrides = {}) {
  const { descriptor } = parse(source('views/DataCompareView.vue'))
  const code = descriptor.scriptSetup.content + '\nexport { form, ready, available, changeConnection, changeNamespace, initialize, submit, countOnly, state, needsSourceSchema };'
  const requests = []
  const route = { params: {}, query: overrides.query || {} }
  const connections = overrides.connections || [
    { id: 1, db_type: 'mysql', database: 'sales' },
    { id: 2, db_type: 'postgres', database: 'project' },
    { id: 3, db_type: 'mongodb', database: 'docs' },
    { id: 4, db_type: 'oracle', database: 'svc' },
  ]
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const view = scope.run(() => load(code, {
    vue: { ...Vue, watch() {} },
    'vue-router': { useRoute: () => route },
    '@/api/connections': {
      listConnections: async () => ({ data: connections }),
      listConnectionDatabases: async () => ({ data: ['docs'] }),
    },
    '@/api/query': {
      listQueryCatalogs: overrides.listQueryCatalogs || (async () => ({ data: ['sales', 'project'] })),
      listQueryNamespaces: overrides.listQueryNamespaces || (async () => ({ data: ['public', 'acct'] })),
    },
    '@/api/migration': { getSupportedPairs: async () => ({ data: [
      { source: 'mysql', target: 'mongodb' }, { source: 'postgres', target: 'postgres' }, { source: 'oracle', target: 'postgres' },
    ] }) },
    '@/api/dataCompare': { compareFromMigration: overrides.compareFromMigration },
    '@/utils/dataCompare': helpers,
    '@/composables/useAnalysis': { useAnalysis: () => ({ busy: Vue.ref(false), start: config => requests.push(plain(config)) }) },
  }))
  return { view, requests }
}

test('migration comparison keeps explicit catalogs and never infers an unknown SQL Server schema from a single option', async t => {
  const original = {
    migration_id: 'from-history', scope: 'include', mode: 'count', tables: ['orders'], mappings: [],
    source: { connection_id: 1, catalog: 'shop', namespace: '' },
    target: { connection_id: 2, catalog: 'archive', namespace: 'public' },
  }
  const { view, requests } = setup(t, {
    query: { migration: 'from-history' },
    connections: [{ id: 1, db_type: 'sqlserver', database: 'master' }, { id: 2, db_type: 'postgres', database: 'postgres' }],
    compareFromMigration: async () => ({ data: plain(original) }),
    listQueryNamespaces: async () => ({ data: ['dbo'] }),
  })
  await view.initialize()
  assert.equal(view.needsSourceSchema.value, true)
  assert.equal(view.ready.value, false)
  view.submit()
  assert.equal(requests.length, 0)
  original.source.namespace = 'sales'
  await view.initialize()
  assert.equal(view.needsSourceSchema.value, false)
  view.submit()
  assert.deepEqual(requests[0].source, original.source)
  assert.deepEqual(requests[0].target, original.target)
})

test('the form permits homogeneous and heterogeneous SQL comparisons and enforces count-only targets', async t => {
  const { view, requests } = setup(t)
  await view.initialize()
  view.changeConnection('source', 1)
  assert.deepEqual(plain(view.available.value.target.map(c => c.id)), [1, 2, 3, 4])
  view.changeConnection('target', 3)
  assert.equal(view.countOnly.value, true)
  view.submit()
  assert.equal(requests[0].mode, 'count')
  assert.equal(requests[0].target.namespace, 'docs')
  view.form.value.mappings = [{ source_table: 'A', target_table: 'a' }]
  view.changeConnection('target', 2)
  assert.equal(view.countOnly.value, false)
  assert.equal(view.form.value.mappings.length, 0)
  assert.equal(view.ready.value, false)
  view.changeNamespace('target', 'acct')
  assert.equal(view.ready.value, true)
})

test('historical exact exclusions override patterns and follow the source only', async t => {
  const { view, requests } = setup(t)
  await view.initialize()
  view.changeConnection('source', 1)
  view.changeConnection('target', 3)
  const form = view.form.value
  Object.assign(form, { scope: 'include', tables: ['A*'], use_patterns: true, excluded_tables: ['AB', 'A*'],
    mappings: [{ source_table: 'AB', target_table: 'ab' }, { source_table: 'AC', target_table: 'ac' }] })
  assert.deepEqual(['AB', 'AC', 'A*'].filter(helpers.inCompareScope(form)), ['AC'])
  view.submit()
  assert.deepEqual(requests[0].excluded_tables, ['AB', 'A*'])
  assert.deepEqual(requests[0].mappings, [{ source_table: 'AC', target_table: 'ac' }])
  view.changeConnection('target', 2)
  assert.deepEqual(plain(form.excluded_tables), ['AB', 'A*'])
  view.changeConnection('source', 2)
  assert.equal(form.excluded_tables, undefined)
})

test('an old connection response cannot overwrite a later selection', async t => {
  let finish
  const delayed = new Promise(resolve => { finish = resolve })
  const { view } = setup(t, { listQueryCatalogs: id => id === 1 ? delayed : Promise.resolve({ data: ['project'] }) })
  await view.initialize()
  view.changeConnection('source', 1)
  view.changeConnection('source', 2)
  await new Promise(resolve => setImmediate(resolve))
  finish({ data: ['stale'] })
  await new Promise(resolve => setImmediate(resolve))
  assert.deepEqual(plain(view.state.source.catalogs), ['project'])
  assert.equal(view.form.value.source.catalog, 'project')
})
