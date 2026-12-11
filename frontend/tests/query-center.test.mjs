import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

const timers = new Map()
let timerID = 0
function moduleFrom(path, imports, globals = {}) {
  const content = readFileSync(new URL(path, import.meta.url), 'utf8')
  const script = path.endsWith('.vue') ? parse(content).descriptor.scriptSetup.content : content
  const { outputText } = ts.transpileModule(script, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  const sandbox = { exports: {}, setTimeout: (fn, ms) => { timers.set(++timerID, { fn, ms }); return timerID },
    clearTimeout: id => timers.delete(id), require: key => {
      if (key === 'vue') return Vue
      if (key in imports) return imports[key]
      throw Error('Unexpected import ' + key)
    }, ...globals }
  vm.runInNewContext(outputText, sandbox, { filename: path })
  return sandbox.exports
}
const data = payload => ({ data: payload })
const reject = (status, error, extra = {}) => Promise.reject({ response: { status, data: { error, ...extra } } })
const tick = () => new Promise(done => setImmediate(done))
function deferred() {
  let resolve, reject
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail })
  return { resolve, reject, promise }
}

const ctx = { connection_id: 1, catalog: 'db', namespace: 'app' }
const input = { sql: 'SELECT 1', mode: 'script', request_id: 'r' }
const report = (id, status = 'success', results = []) => ({ id, status, transaction: 'idle', session_lost: false,
  steps: [{ line: 1, end_line: 1, statement_type: 'select', status, duration_ms: 2, results }] })
const rows = (id, count, complete = true) => ({ id, kind: 'rows', columns: [{ name: 'id', type: 'INT' }], row_count: count, complete })

function work(overrides = {}) {
  let sessionCount = 0, requestCount = 0
  const api = {
    createQuerySession: async () => data({ id: 's' + ++sessionCount }),
    startQueryExecution: async () => data({ id: 'e' + ++requestCount }),
    getQueryExecution: async (_s, e) => data(report(e)),
    cancelQueryExecution: async () => data(null), closeQuerySession: async () => data(null),
    closeDepartingQuerySession: () => {}, getQueryPage: async () => data({ rows: [] }),
    ...overrides,
  }
  const run = moduleFrom('../src/composables/useQueryExecution.ts', { '@/api/query': api })
  return { run, api }
}

test('each worksheet executes independently and reuses its own session; duplicate clicks do not submit again', async () => {
  const slow = deferred(), starts = []
  const { run } = work({
    startQueryExecution: async (s, payload) => { starts.push([s, payload.sql]); return data({ id: s + '-exec' }) },
    getQueryExecution: async (s, e) => s === 's1' ? slow.promise : data(report(e)),
  })
  const a = run.newQueryRun(), b = run.newQueryRun()
  const first = run.executeInput(a, ctx, input)
  await tick()
  await run.executeInput(a, ctx, input)
  await run.executeInput(b, ctx, { ...input, sql: 'SELECT 2' })
  assert.equal(run.isRunning(a), true)
  assert.equal(run.isRunning(b), false)
  assert.deepEqual(starts, [['s1', 'SELECT 1'], ['s2', 'SELECT 2']])
  slow.resolve(data(report('s1-exec')))
  await first
  await run.executeInput(b, ctx, { ...input, sql: 'SELECT 3', request_id: 'different' })
  assert.equal(starts[2][0], 's2')
  await Promise.all([run.closeRun(a), run.closeRun(b)])
})

test('risk confirmation uses original SQL, cursor, context and request identifier', async () => {
  const calls = []
  const { run } = work({
    startQueryExecution: async (s, payload) => {
      calls.push([s, payload])
      if (!payload.confirmed) return reject(409, 'confirm', { code: 'confirmation_required', confirmation_mode: 'type_connection_name', connection_name: '生产' })
      return data({ id: 'done' })
    },
  })
  const a = run.newQueryRun(), sql = { ...input, sql: 'ALTER TABLE t ADD i INT', mode: 'current', cursor: 15 }
  await run.executeInput(a, ctx, sql)
  assert.equal(a.execution, '')
  assert.equal(a.confirmation.required.connection_name, '生产')
  await run.executeInput(a, ctx, { ...a.confirmation.input, confirmed: true, confirmation_text: '生产' })
  assert.equal(a.report.status, 'success')
  assert.deepEqual(calls.map(([s, p]) => [s, p.sql, p.request_id, p.cursor]), [
    ['s1', sql.sql, 'r', 15], ['s1', sql.sql, 'r', 15],
  ])
  await run.closeRun(a)
})

test('a click to cancel before submit returns sends the real execution id; late responses after close are ignored', async () => {
  const accepted = deferred(), status = deferred(), cancelled = [], closed = []
  const { run } = work({ startQueryExecution: () => accepted.promise, getQueryExecution: () => status.promise,
    cancelQueryExecution: async (s, e) => cancelled.push([s, e]), closeQuerySession: async s => closed.push(s) })
  const a = run.newQueryRun(), started = run.executeInput(a, ctx, input)
  await tick()
  await run.requestCancel(a)
  accepted.resolve(data({ id: 'real-id' }))
  await tick()
  assert.deepEqual(cancelled, [['s1', 'real-id']])
  await run.closeRun(a)
  status.resolve(data(report('real-id', 'cancelled')))
  await started
  assert.deepEqual(closed, ['s1'])
  assert.equal(a.session, '')
  assert.equal(a.report, null)
})

test('abandoning an in-flight connection closes the late session without submitting SQL', async () => {
  const created = deferred(), closed = [], submitted = []
  const { run } = work({ createQuerySession: () => created.promise, closeQuerySession: async id => closed.push(id),
    startQueryExecution: async (...args) => submitted.push(args) })
  const a = run.newQueryRun(), task = run.executeInput(a, ctx, input)
  run.abandonRun(a, 'token')
  created.resolve(data({ id: 'late' }))
  await task
  assert.deepEqual(closed, ['late'])
  assert.deepEqual(submitted, [])
})

test('multiple result sets page on the server and a stale page cannot replace the current result', async () => {
  const firstPage = deferred(), calls = []
  const { run } = work({ getQueryExecution: async () => data(report('e', 'success', [rows('one', 10000), rows('two', 125)])),
    getQueryPage: async (s, e, id, offset, limit) => {
      calls.push([s, e, id, offset, limit])
      if (id === 'one') return firstPage.promise
      return data({ rows: [[offset + 1]], row_count: 125, complete: true })
    } })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, input)
  assert.equal(run.resultsFor(a).length, 2)
  run.switchResult(a, 'two')
  run.switchPage(a, 3)
  await tick()
  firstPage.resolve(data({ rows: [['stale']] }))
  await tick()
  assert.deepEqual(calls.map(c => c.slice(2)), [['one', 0, 50], ['two', 0, 50], ['two', 100, 50]])
  assert.deepEqual(Array.from(a.rows[0]), [101])
  assert.equal(a.resultId, 'two')
  await run.closeRun(a)
})

test('expired sessions clear cached rows and require another explicit execute', async () => {
  const { run, api } = work({ getQueryExecution: async () => data(report('e', 'success', [rows('set', 2)])),
    getQueryPage: async () => data({ rows: [[1], [2]] }) })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, input)
  await tick()
  assert.equal(a.rows.length, 2)
  api.getQueryExecution = async () => reject(410, 'expired')
  await run.refreshExecution(a)
  assert.equal(a.rows.length, 0)
  assert.equal(a.report, null)
  assert.equal(a.session, '')
  assert.match(a.error, /过期/)
})

test('ambiguous submission can only be recovered using its original request; no automatic replay', async () => {
  const calls = [], { run } = work({ startQueryExecution: async (_s, payload) => {
    calls.push(payload.request_id)
    if (calls.length === 1) throw Error('network error')
    return data({ id: 'accepted' })
  } })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, input)
  assert.equal(a.uncertainInput.request_id, 'r')
  assert.deepEqual(calls, ['r'])
  await run.executeInput(a, ctx, a.uncertainInput)
  assert.deepEqual(calls, ['r', 'r'])
  assert.equal(a.execution, 'accepted')
  await run.closeRun(a)
})

function browser(t, overrides = {}, cap = { catalog_mode: 'list', namespace_mode: 'schema', object_types: ['table', 'view', 'trigger'] }) {
  const draft = Vue.ref({ id: 't', connectionId: 1, catalog: '', namespace: '', sql: '' })
  const connection = Vue.computed(() => ({ id: draft.value.connectionId, database: 'db' }))
  const api = { listQueryCatalogs: async () => data(['db']), listQueryNamespaces: async () => data(['app']),
    listQueryObjects: async () => data([]), listQueryColumns: async () => data([]), ...overrides }
  const { run } = work()
  const m = moduleFrom('../src/composables/useQueryBrowser.ts', { '@/api/query': api, './useQueryExecution': run })
  const scope = Vue.effectScope()
  const b = scope.run(() => m.useQueryBrowser(draft, connection, Vue.ref(cap), () => false))
  t.after(() => { b.invalidate(); scope.stop() })
  return { b, api, draft, m }
}

test('stale catalog and object requests after fast connection/schema switching cannot populate the current scope', async t => {
  const oldCatalog = deferred(), oldObjects = deferred()
  const { b, draft } = browser(t, { listQueryCatalogs: id => id === 1 ? oldCatalog.promise : Promise.resolve(data(['db'])),
    listQueryObjects: ctx => ctx.namespace === 'app' ? oldObjects.promise : Promise.resolve(data([{ name: 'recent', type: 'table' }])) })
  const first = b.refresh()
  draft.value.connectionId = 2
  const second = b.refresh()
  await tick()
  draft.value.namespace = 'archive'
  await b.refresh(true)
  oldObjects.resolve(data([{ name: 'old', type: 'table' }]))
  oldCatalog.resolve(data(['stale']))
  await Promise.all([first, second])
  assert.deepEqual(Array.from(b.catalogs.value), ['db'])
  assert.equal(b.objects.value[0].name, 'recent')
  assert.equal(b.state.value, 'ready')
})

test('object and field search goes to the selected schema; unexpanded matched fields and overloaded routine metadata are preserved', async t => {
  const calls = [], defs = []
  const { b, m, draft } = browser(t, { listQueryObjects: async (context, q) => {
    calls.push([context.namespace, q])
    return data(q ? [{ name: 'orders', type: 'table', matched_columns: ['customer_id'] }] : [{ name: 'orders', type: 'table' }])
  }, getQueryDefinition: async (context, obj) => { defs.push([context.namespace, obj]); return data({ definition: 'definition', format: 'source' }) } })
  await b.refresh()
  b.query.value = 'customer'
  const lastTimer = Array.from(timers.values()).at(-1)
  await lastTimer.fn()
  await tick()
  assert.deepEqual(calls, [['app', ''], ['app', 'customer']])
  assert.equal(b.completionSchema.value.app.orders[0], 'customer_id')
  const routine = { name: 'calc', type: 'function', signature: '(int)' }
  assert.equal((await b.definition(routine)).definition, 'definition')
  assert.deepEqual(defs, [[draft.value.namespace, routine]])
  assert.equal(m.quoteQueryName('odd]table', 'sqlserver'), '[odd]]table]')
  assert.equal(m.quoteQueryName('a"b', 'postgres'), '"a""b"')
})

test('manual catalogs retain the supplied database, and empty schemas still allow default-context execution', async t => {
  const catalogs = [], schemas = []
  const { b, draft } = browser(t, { listQueryCatalogs: () => catalogs.push(true),
    listQueryNamespaces: async (_id, catalog) => { schemas.push(catalog); return data([]) } },
  { catalog_mode: 'manual', namespace_mode: 'schema', object_types: [] })
  draft.value.catalog = 'chosen'
  await b.refresh()
  assert.deepEqual(catalogs, [])
  assert.deepEqual(schemas, ['chosen'])
  assert.equal(draft.value.namespace, '')
  assert.equal(b.state.value, 'ready')
})

test('the final status refreshes a partial page even when its earlier response is still in flight', async () => {
  const initialPage = deferred()
  let polls = 0, reads = 0
  const { run } = work({
    getQueryExecution: async () => ++polls === 1 ? data(report('e', 'running', [rows('r', 1, false)])) : data(report('e', 'success', [rows('r', 2)])),
    getQueryPage: async () => ++reads === 1 ? initialPage.promise : data({ rows: [[1], [2]], row_count: 2, complete: true }),
  })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, input)
  await run.refreshExecution(a)
  initialPage.resolve(data({ rows: [[1]], row_count: 1, complete: false }))
  await tick()
  assert.equal(reads, 2)
  assert.equal(a.rows.length, 2)
  await run.closeRun(a)
})

test('a disconnected execution keeps its partial result until the user explicitly starts again', async () => {
  const closed = [], starts = []
  const { run } = work({ startQueryExecution: async (s, p) => { starts.push([s, p.request_id]); return data({ id: 'e' }) },
    getQueryExecution: async s => data(s === 's1' ? { ...report('e', 'unknown', [rows('r', 10, false)]), session_lost: true } : report('e')),
    getQueryPage: async () => data({ rows: [['partial']], row_count: 10, complete: false }), closeQuerySession: async id => closed.push(id) })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, input)
  await tick()
  assert.equal(a.rows[0][0], 'partial')
  assert.equal(a.report.session_lost, true)
  assert.deepEqual(starts, [['s1', 'r']])
  await run.executeInput(a, ctx, { ...input, request_id: 'next' })
  assert.deepEqual(closed, ['s1'])
  assert.deepEqual(starts, [['s1', 'r'], ['s2', 'next']])
  assert.equal(a.rows.length, 0)
  await run.closeRun(a)
})

test('an interrupted result reports database reads, pageable rows and the original error of its own step', () => {
  const { run } = work()
  const good = rows('complete', 4), partial = { ...rows('partial', 2, false), read_count: 3 }
  const a = run.newQueryRun()
  a.report = { ...report('e', 'failed'), steps: [
    { status: 'success', results: [good] },
    { status: 'failed', error: '写入临时结果时磁盘空间不足', results: [partial] },
  ] }
  const [first, second] = run.resultsFor(a)
  assert.equal(run.interruptedResult(first.result, first.step), null)
  assert.deepEqual({ ...run.interruptedResult(second.result, second.step) },
    { counts: '已读取 3 行，可查看 2 行', reason: '写入临时结果时磁盘空间不足' })
  assert.equal(run.interruptedResult(partial, { status: 'running' }), null)
  assert.deepEqual({ ...run.interruptedResult(rows('legacy', 0, false), { status: 'cancelled' }) },
    { counts: '已读取行数未记录，可查看 0 行', reason: '执行已取消' })
  assert.equal(run.interruptedResult({ ...partial, read_count: 0, row_count: 0 }, { status: 'unknown' }).counts, '已读取 0 行，可查看 0 行')
})
