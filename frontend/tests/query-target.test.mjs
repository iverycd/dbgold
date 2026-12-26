import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'

const source = readFileSync(new URL('../src/composables/useQueryBrowser.ts', import.meta.url), 'utf8')
const script = new vm.Script(ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText)
const history = { connection_id: 1, catalog: 'chosen', namespace: 'Orders', target_token: 'original' }
const blank = () => ({ id: 'tab', sql: 'SELECT 1', catalog: '', namespace: '' })
const reload = draft => JSON.parse(JSON.stringify(draft))

function fixture(t, modes = {}) {
  const draft = Vue.ref({ ...blank(), connectionId: 1 })
  const conn = Vue.ref({ id: 1, target_token: 'original', database: 'default', username: 'owner', env: 'test' })
  const capability = Vue.ref({ catalog_mode: 'list', namespace_mode: 'schema', dialect: 'postgres', object_types: [], ...modes })
  const calls = [], api = {
    listQueryCatalogs: async () => ({ data: ['first', 'default', 'chosen'] }),
    listQueryNamespaces: async (_, catalog) => {
      calls.push(['namespaces', catalog])
      return { data: ['public', 'Orders', 'other'] }
    },
    listQueryObjects: async ctx => {
      calls.push(['objects', ctx.catalog, ctx.namespace])
      return { data: [] }
    },
  }
  const m = {}
  const imports = { vue: Vue, '@/api/query': api, './useQueryExecution': { queryError: err => err.message } }
  script.runInNewContext({ exports: m, require: name => imports[name], setTimeout, clearTimeout })
  const scope = Vue.effectScope()
  const browser = scope.run(() => m.useQueryBrowser(draft, conn, capability, () => false))
  t.after(() => { browser.invalidate(); scope.stop() })
  async function restore(saved) {
    draft.value = blank()
    m.restoreQueryTarget(draft.value, saved)
    await browser.refresh()
    return browser.targetCheck.value.state
  }
  return { browser, draft, conn, calls, api, m, restore }
}

test('a new tab chooses defaults, persists only its selected scope and checks the current token at session creation', async t => {
  const { browser, conn, draft, m, restore } = fixture(t)
  await browser.refresh()
  assert.equal(browser.targetCheck.value.state, 'ready')
  const saved = reload(draft.value)
  const scope = { connection_id: 1, catalog: 'default', namespace: 'public' }
  assert.deepEqual(saved.target, { ...scope, target_token: 'original' })
  assert.deepEqual({ ...m.draftContext(draft.value) }, scope)
  assert.deepEqual({ ...m.draftContext(draft.value, conn.value) }, saved.target)
  conn.value.database = 'first'
  assert.equal(await restore(saved), 'ready')
  assert.equal(draft.value.catalog, 'default')
  assert.equal(await restore(history), 'ready')
  assert.equal(draft.value.catalog, 'chosen')
  assert.equal(draft.value.namespace, 'Orders')
})

test('a changed target stays pending across metadata refresh, autosave, tab changes and a server conflict', async t => {
  const { browser, draft, conn, m, restore } = fixture(t)
  conn.value.target_token = 'production'
  assert.equal(await restore(history), 'confirm')
  await browser.refresh()
  assert.equal(draft.value.target.target_token, 'original')
  assert.equal(await restore(reload(draft.value)), 'confirm')
  const update = { namespace: 'other' }
  m.resetQueryTarget(draft.value, update, conn.value)
  Object.assign(draft.value, update)
  await browser.refresh(true)
  assert.equal(await restore(reload(draft.value)), 'confirm')
  assert.equal(draft.value.namespace, 'other')
  m.confirmQueryTarget(draft.value, conn.value)
  assert.equal(browser.targetCheck.value.state, 'ready')
  assert.equal(await restore(reload(draft.value)), 'ready')
  m.invalidateQueryTarget(draft.value)
  assert.equal(await restore(reload(draft.value)), 'confirm')
})

test('legacy, incomplete and uncertain records never acquire a token from refreshing or autosaving', async t => {
  const { draft, restore } = fixture(t)
  for (const item of [
    { connectionId: 1, catalog: 'chosen', namespace: 'Orders' },
    { connection_id: 1, namespace: 'Orders' },
    { ...history, target_token: undefined },
    { ...history, catalog: undefined },
  ]) {
    assert.equal(await restore(item), 'confirm')
    assert.equal(await restore(reload(draft.value)), 'confirm')
    assert.equal(draft.value.target.target_token, undefined)
  }
})

test('lost connection, catalog and case-sensitive schema require a new choice before object queries', async t => {
  const { browser, draft, conn, calls, restore, m } = fixture(t)
  const original = conn.value
  conn.value = undefined
  assert.equal(await restore(history), 'blocked')
  assert.equal(draft.value.sql, 'SELECT 1')
  assert.equal(draft.value.connectionId, 1)
  conn.value = { ...original, id: 2 }
  assert.equal(await restore(history), 'blocked')
  conn.value = original
  assert.equal(await restore({ ...history, catalog: 'deleted' }), 'blocked')
  assert.equal(draft.value.catalog, 'deleted')
  assert.deepEqual(Array.from(browser.catalogs.value), ['first', 'default', 'chosen'])
  assert.deepEqual(calls, [])
  assert.equal(await restore({ ...history, namespace: 'orders' }), 'blocked')
  assert.equal(draft.value.namespace, 'orders')
  assert.deepEqual(calls, [['namespaces', 'chosen']])
  const update = { namespace: 'Orders' }
  m.resetQueryTarget(draft.value, update, conn.value)
  Object.assign(draft.value, update)
  await browser.refresh(true)
  assert.equal(browser.targetCheck.value.state, 'ready')
  assert.equal(await restore(reload(draft.value)), 'ready')
})

test('metadata outages retain the original selection and can be retried', async t => {
  const { api, browser, draft, restore } = fixture(t)
  const read = api.listQueryNamespaces
  api.listQueryNamespaces = async () => { throw Error('offline') }
  await restore(history)
  assert.equal(browser.state.value, 'error')
  assert.equal(browser.error.value, 'offline')
  assert.deepEqual(reload(draft.value.target), history)
  api.listQueryNamespaces = read
  await browser.refresh()
  assert.equal(browser.state.value, 'ready')
  assert.equal(browser.targetCheck.value.state, 'ready')
  api.listQueryCatalogs = async () => { throw { response: { status: 404 } } }
  assert.equal(await restore(history), 'blocked')
})

test('MySQL history uses its database as namespace, including legacy USE with no catalog', async t => {
  const { calls, draft, restore } = fixture(t, { namespace_mode: 'database', dialect: 'mysql' })
  assert.equal(await restore({ ...history, namespace: 'chosen' }), 'ready')
  assert.equal(await restore({ connection_id: 1, namespace: 'chosen' }), 'confirm')
  assert.equal(draft.value.catalog, 'chosen')
  assert.equal(draft.value.namespace, 'chosen')
  assert.deepEqual(calls, [['objects', 'chosen', 'chosen'], ['objects', 'chosen', 'chosen']])
})

test('fixed services require confirmation when changed, manual catalogs and empty default contexts survive', async t => {
  const fixed = fixture(t, { catalog_mode: 'fixed', dialect: 'oracle' })
  assert.equal(await fixed.restore(history), 'confirm')
  assert.equal(fixed.draft.value.catalog, 'default')
  assert.equal(fixed.draft.value.target.catalog, 'chosen')
  assert.equal(await fixed.restore(reload(fixed.draft.value)), 'confirm')
  const manual = fixture(t, { catalog_mode: 'manual', dialect: 'oscar' })
  assert.equal(await manual.restore(history), 'ready')
  assert.equal(manual.draft.value.catalog, 'chosen')
  const pg = fixture(t)
  assert.equal(await pg.restore({ ...history, namespace: '' }), 'ready')
  assert.equal(pg.draft.value.namespace, '')
  assert.deepEqual(pg.calls, [['namespaces', 'chosen']])
  const tds = fixture(t, { namespace_mode: 'qualify', dialect: 'sqlserver' })
  assert.equal(await tds.restore(history), 'ready')
  assert.equal(tds.draft.value.namespace, 'Orders')
})
