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
  await run.confirmSubmission(a, '生产')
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

test('starting B immediately invalidates A pages and polls, even before B returns its id', async () => {
  for (const timing of ['early 404', 'late 404', 'old rows']) {
    const oldPage = deferred(), oldStatus = deferred(), next = deferred(), starts = [], cancels = []
    const { run, api } = work({
      startQueryExecution: async (_, p) => { starts.push(p.request_id); return starts.length === 1 ? data({ id: 'A' }) : next.promise },
      getQueryExecution: async (_, id) => data(report(id, 'success', [rows(id, 101)])),
      getQueryPage: async (_, __, result, offset) => offset ? oldPage.promise : data({ rows: [[result]], row_count: 101 }),
      cancelQueryExecution: async (_, id) => cancels.push(id),
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    await tick()
    api.getQueryExecution = async (_, id) => id === 'A' ? oldStatus.promise : data(report('B', 'running', [rows('B', 101)]))
    run.switchPage(a, 2)
    const poll = run.refreshExecution(a)
    const submitting = run.executeInput(a, ctx, { ...input, request_id: 'b' })
    const late = async () => {
      if (timing === 'old rows') oldPage.resolve(data({ rows: [['STALE']], row_count: 101 }))
      else oldPage.reject({ response: { status: 404 } })
      await tick()
      oldStatus.reject({ response: { status: 404 } })
      await poll
      await tick()
    }
    if (timing !== 'late 404') {
      await late()
      assert.equal(a.rows.length, 0)
      assert.equal(a.pageError, '')
    }
    next.resolve(data({ id: 'B' }))
    await submitting
    if (timing === 'late 404') await late()
    await tick()
    assert.deepEqual(starts, ['r', 'b'])
    assert.equal(a.execution, 'B', timing)
    assert.equal(a.rows[0][0], 'B')
    assert.equal(a.error + a.pageError + a.statusError, '')
    await run.requestCancel(a)
    assert.deepEqual(cancels, ['B'])
    await run.closeRun(a)
  }
})

test('a refusal or dismissed confirmation never credits the old rows to the new submission', async () => {
  const { run } = work({
    startQueryExecution: async (_, p) => {
      if (p.request_id === 'B') return reject(400, '语句解析失败')
      if (p.request_id === 'confirm') return reject(409, 'confirm', { code: 'confirmation_required' })
      return data({ id: p.request_id })
    },
    getQueryExecution: async (_, id) => {
      const result = report(id, 'success', [rows(id, 1)])
      if (id === 'C') {
        result.status = 'failed'
        result.steps.push({ status: 'failed', error: 'missing table', results: [] })
      }
      return data(result)
    },
    getQueryPage: async (_, id) => data({ rows: [[id]], row_count: 1 }),
  })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, { ...input, request_id: 'A' })
  await tick()
  a.selectedRows.add(0)
  await run.executeInput(a, ctx, { ...input, request_id: 'B' })
  assert.equal(a.error, '语句解析失败')
  a.error = ''
  assert.equal(a.selectedRows.size, 0)
  assert.equal(a.previousResult, true)
  assert.equal(a.submissionState, 'rejected')
  assert.equal(a.rows[0][0], 'A')
  await run.executeInput(a, ctx, { ...input, request_id: 'confirm' })
  assert.equal(a.submissionState, 'confirmation')
  run.dismissConfirmation(a)
  assert.equal(a.confirmation, null)
  assert.equal(a.previousResult, true)
  assert.equal(a.rows[0][0], 'A')
  await run.executeInput(a, ctx, { ...input, request_id: 'C' })
  await tick()
  assert.equal(a.submissionState, 'accepted')
  assert.equal(a.report.status, 'failed')
  assert.equal(a.previousResult, false)
  assert.equal(a.rows[0][0], 'C')
  await run.executeInput(a, ctx, { ...input, request_id: 'D' })
  await tick()
  assert.equal(a.report.status, 'success')
  assert.equal(a.previousResult, false)
  assert.equal(a.rows[0][0], 'D')
  await run.closeRun(a)
})

test('an ambiguous submission needs a read-only check and an explicit retry of the original request', async () => {
  const calls = [], checks = []
  const { run } = work({
    startQueryExecution: async (s, p) => {
      calls.push([s, p.sql, p.mode, p.cursor, p.request_id])
      if (calls.length === 1) throw Error('network error')
      return data({ id: 'accepted' })
    },
    lookupQueryRequest: async (s, id) => { checks.push([s, id]); return data({ state: 'not_found' }) },
  })
  const a = run.newQueryRun()
  const original = { ...input, mode: 'current', cursor: 4 }
  const context = { ...ctx }
  await run.executeInput(a, context, original)
  original.sql = 'changed'
  context.catalog = 'other'
  assert.equal(a.uncertainInput.request_id, 'r')
  assert.equal(a.uncertainContext.catalog, 'db')
  assert.equal(run.needsLeaveWarning(a), true)
  await run.retrySubmission(a)
  await run.executeInput(a, ctx, a.uncertainInput)
  assert.equal(calls.length, 1)
  await run.checkSubmission(a)
  assert.equal(a.lookupState, 'not_found')
  assert.deepEqual(checks, [['s1', 'r']])
  assert.equal(calls.length, 1)
  await Promise.all([run.retrySubmission(a), run.retrySubmission(a)])
  assert.deepEqual(calls, Array(2).fill(['s1', 'SELECT 1', 'current', 4, 'r']))
  assert.equal(a.execution, 'accepted')
  assert.equal(a.uncertainInput, null)
  assert.equal(run.needsLeaveWarning(a), false)
  await run.closeRun(a)
})

test('successful checks resume polling and incomplete results without repeating the submission', async () => {
  let submits = 0, polls = 0, checks = 0
  const { run } = work({
    startQueryExecution: async () => { submits++; return reject(502, 'lost response') },
    lookupQueryRequest: async () => {
      checks++
      if (checks === 1) throw Error('offline')
      return data({ state: 'accepted', execution_id: 'original' })
    },
    getQueryExecution: async (s, e) => {
      assert.deepEqual([s, e], ['s1', 'original'])
      if (++polls === 1) return data(report(e, 'running'))
      return data({ ...report(e, 'unknown', [rows('result', 1, false)]), session_lost: true, transaction: 'unknown' })
    },
    getQueryPage: async () => data({ rows: [['partial']], row_count: 1, complete: false }),
  })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, { ...input, mode: 'selection', lineOffset: 53 })
  await run.checkSubmission(a)
  assert.equal(a.lookupState, 'failed')
  assert.match(a.lookupMessage, /offline/)
  await run.retrySubmission(a)
  assert.equal(submits, 1)
  assert.equal(run.needsLeaveWarning(a), true)
  await run.checkSubmission(a)
  assert.equal(a.uncertainInput, null)
  assert.equal(a.execution, 'original')
  assert.equal(a.lineOffset, 53)
  assert.equal(run.isRunning(a), true)
  await run.refreshExecution(a)
  await tick()
  assert.equal(a.rows[0][0], 'partial')
  assert.equal(a.report.session_lost, true)
  assert.equal(run.isRunning(a), false)
  assert.equal(run.needsLeaveWarning(a), true)
  await run.retrySubmission(a)
  assert.equal(submits, 1)
  await run.closeRun(a)
})

test('replaced, unavailable, expired and invalid checks cannot enable a retry or release the leave warning', async () => {
  for (const state of ['replaced', 'unavailable', 'expired', 'accepted']) {
    let submits = 0
    const { run } = work({
      startQueryExecution: async () => { submits++; throw Error('offline') },
      lookupQueryRequest: async () => state === 'expired' ? reject(404, 'expired') : data({ state }),
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    await run.checkSubmission(a)
    assert.equal(a.lookupState, state === 'expired' ? 'unavailable' : state === 'accepted' ? 'failed' : state)
    assert.ok(a.lookupMessage)
    assert.equal(run.needsLeaveWarning(a), true)
    await run.retrySubmission(a)
    await run.executeInput(a, ctx, { ...input, request_id: 'another' })
    assert.equal(submits, 1)
    await run.closeRun(a)
    assert.equal(run.needsLeaveWarning(a), false)
  }
})

test('a retry drops the original risk confirmation; dismissing a new challenge preserves the pending request', async () => {
  const attempts = []
  const { run } = work({
    startQueryExecution: async (s, p) => {
      attempts.push([s, p])
      if (!p.confirmed) return reject(409, 'confirm', {
        code: 'confirmation_required', confirmation_mode: 'type_connection_name', connection_name: '生产',
      })
      if (attempts.length === 2) throw Error('lost first confirmation')
      return data({ id: 'accepted' })
    },
    lookupQueryRequest: async () => data({ state: 'not_found' }),
  })
  const a = run.newQueryRun()
  await run.executeInput(a, ctx, { ...input, sql: 'DROP TABLE t;', mode: 'selection', lineOffset: 7 })
  await run.confirmSubmission(a, '生产')
  assert.equal(a.uncertainInput.confirmed, undefined)
  assert.equal(a.uncertainInput.confirmation_text, undefined)
  await run.checkSubmission(a)
  await run.retrySubmission(a)
  assert.equal(a.submissionState, 'confirmation')
  assert.equal(attempts[2][1].confirmed, undefined)
  assert.equal(attempts[2][1].confirmation_text, undefined)
  run.dismissConfirmation(a)
  assert.equal(a.submissionState, 'uncertain')
  assert.equal(run.needsLeaveWarning(a), true)
  await run.checkSubmission(a)
  await run.retrySubmission(a)
  await run.confirmSubmission(a, '测试')
  assert.equal(attempts.length, 4)
  await run.confirmSubmission(a, '生产')
  assert.equal(attempts.length, 5)
  assert.ok(attempts.every(([s, p]) => s === 's1' && p.request_id === 'r' && p.sql === 'DROP TABLE t;' && p.mode === 'selection'))
  assert.equal(a.lineOffset, 7)
  assert.equal(a.uncertainInput, null)
  await run.closeRun(a)
})

test('a refused retry cannot resume in another session or clear the original unknown outcome', async () => {
  for (const status of [409, 410, 503]) {
    const sessions = []
    const { run } = work({
      startQueryExecution: async s => {
        sessions.push(s)
        if (sessions.length === 1) throw Error('lost')
        return reject(status, 'retry refused')
      },
      lookupQueryRequest: async () => data({ state: 'not_found' }),
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    await run.checkSubmission(a)
    await run.retrySubmission(a)
    assert.equal(a.submissionState, 'uncertain')
    assert.equal(a.uncertainInput.request_id, input.request_id)
    assert.equal(run.needsLeaveWarning(a), true)
    await run.retrySubmission(a)
    assert.deepEqual(sessions, ['s1', 's1'])
    await run.closeRun(a)
    await run.retrySubmission(a)
    assert.equal(sessions.length, 2)
  }
})

test('late checks cannot restore a closed tab or change selection in another tab', async () => {
  const late = deferred()
  let checks = 0, submits = 0, polls = 0
  const { run } = work({
    startQueryExecution: async s => {
      submits++
      if (s === 's1') throw Error('unreachable')
      return data({ id: 'B' })
    },
    lookupQueryRequest: async () => { checks++; return late.promise },
    getQueryExecution: async (_, id) => { polls++; return data(report(id, 'success', [rows('B', 125), rows('B2', 10)])) },
    getQueryPage: async (_, __, result) => data({ rows: [[result]], row_count: 125 }),
  })
  const a = run.newQueryRun(), b = run.newQueryRun()
  await run.executeInput(a, ctx, input)
  const pending = run.checkSubmission(a)
  await run.checkSubmission(a)
  await run.executeInput(b, ctx, input)
  await tick()
  b.selectedRows.add(0)
  await run.closeRun(a)
  late.resolve(data({ state: 'accepted', execution_id: 'A' }))
  await pending
  assert.deepEqual([checks, submits, polls], [1, 2, 1])
  assert.equal(a.execution, '')
  assert.equal(a.lookupMessage, '')
  assert.equal(b.rows[0][0], 'B')
  assert.equal(b.error + b.statusError + b.pageError, '')
  assert.equal(b.selectedRows.size, 1)
  for (const change of [() => run.switchPage(b, 2), () => run.switchPage(b, 1, 10), () => run.switchResult(b, 'B2')]) {
    change()
    await tick()
    assert.equal(b.selectedRows.size, 0)
    b.selectedRows.add(0)
  }
  await run.closeRun(b)
  assert.equal(b.selectedRows.size, 0)
})

test('active and unknown transactions retain leave protection when the next submission loses its receipt', async () => {
  for (const transaction of ['active', 'unknown']) {
    const { run } = work({
      startQueryExecution: async (_, p) => p.request_id === 'r' ? data({ id: 'first' }) : reject(408, 'timeout'),
      getQueryExecution: async (_, id) => data({ ...report(id), transaction }),
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    assert.equal(run.needsLeaveWarning(a), true)
    await run.executeInput(a, ctx, { ...input, request_id: 'next' })
    assert.equal(run.needsLeaveWarning(a), true)
    assert.equal(a.submissionState, 'uncertain')
    await run.closeRun(a)
    assert.equal(run.needsLeaveWarning(a), false)
  }
})

const targetConflicts = [[409, 'target_changed'], [404, 'target_unavailable'], [400, 'target_unavailable']]

test('changed or inaccessible targets reach the view without opening a session or submitting SQL', async () => {
  for (const [status, code] of targetConflicts) {
    let submits = 0
    const { run } = work({
      createQuerySession: async () => reject(status, '请核对目标', { code }),
      startQueryExecution: async () => { submits++ },
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    assert.equal(a.targetChanged, true)
    assert.equal(a.submissionState, 'rejected')
    assert.equal(a.session, '')
    assert.equal(submits, 0)
  }
})

test('losing access to the connection does not discard the old transaction or its close action', async () => {
  for (const [status, code] of targetConflicts) {
    const closed = []
    const { run } = work({
      startQueryExecution: async (_, p) => p.request_id === 'r' ? data({ id: 'A' }) : reject(status, '目标不可用', { code }),
      getQueryExecution: async (_, id) => data({ ...report(id, 'success', [rows('R', 1)]), transaction: 'active' }),
      getQueryPage: async () => data({ rows: [['A']], row_count: 1 }),
      closeQuerySession: async id => closed.push(id),
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    await tick()
    await run.executeInput(a, ctx, { ...input, request_id: 'B' })
    assert.equal(a.targetChanged, true)
    assert.equal(a.error, '目标不可用')
    assert.equal(a.previousResult, true)
    assert.equal(a.rows[0][0], 'A')
    assert.equal(a.report.transaction, 'active')
    assert.equal(run.needsLeaveWarning(a), true)
    await run.closeRun(a)
    assert.deepEqual(closed, ['s1'])
    assert.equal(a.targetChanged, false)
  }
})

test('a target change between lookup and retry blocks further submissions but allows read-only recovery', async () => {
  for (const [status, code] of targetConflicts) {
    let checks = 0, submits = 0
    const { run } = work({
      startQueryExecution: async () => {
        if (++submits === 1) throw Error('offline')
        return reject(status, '目标已变化', { code })
      },
      lookupQueryRequest: async () => ++checks <= 2 ? data({ state: 'not_found' }) : data({ state: 'accepted', execution_id: 'A' }),
    })
    const a = run.newQueryRun()
    await run.executeInput(a, ctx, input)
    await run.checkSubmission(a)
    await run.retrySubmission(a)
    assert.equal(a.targetChanged, true)
    assert.equal(a.submissionState, 'uncertain')
    assert.equal(a.uncertainInput.request_id, 'r')
    assert.equal(run.needsLeaveWarning(a), true)
    await run.checkSubmission(a)
    await run.retrySubmission(a)
    await run.checkSubmission(a)
    assert.equal(submits, 2)
    assert.equal(a.session, 's1')
    assert.equal(a.execution, 'A')
    assert.equal(a.uncertainInput, null)
    assert.equal(a.targetChanged, true)
    await run.closeRun(a)
  }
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

function fireSearchTimer() {
  Array.from(timers.values()).at(-1).fn()
  return tick()
}

test('object groups follow browser order, start closed and expand independently unless empty', async t => {
  const order = ['table', 'view', 'materialized_view', 'sequence', 'trigger', 'function', 'procedure', 'index', 'constraint']
  const { b } = browser(t, { listQueryObjects: async () => data([{ type: 'table', name: 't' }, { type: 'view', name: 'v' }]) },
    { catalog_mode: 'list', namespace_mode: 'schema', object_types: [...order].reverse() })
  await b.refresh()
  assert.deepEqual(Array.from(b.groups.value, g => g.type), order)
  assert.ok(b.groups.value.every(g => !g.isOpen && !g.items.length))
  b.toggleGroup('table')
  b.toggleGroup('view')
  b.toggleGroup('sequence')
  assert.deepEqual(Array.from(b.groups.value.slice(0, 4), g => [g.count, g.isOpen, g.items.length]),
    [[1, true, 1], [1, true, 1], [0, false, 0], [0, false, 0]])
  b.toggleGroup('table')
  assert.equal(b.groups.value[1].items[0].name, 'v')
})

test('large groups reveal 100 objects at a time without refetching, losing column cache or limiting completions', async t => {
  const tables = Array.from({ length: 3341 }, (_, i) => ({ type: 'table', name: 't' + i }))
  let reads = 0, columnReads = 0
  const { b, m } = browser(t, {
    listQueryObjects: async () => { reads++; return data(tables) },
    listQueryColumns: async () => { columnReads++; return data([{ name: 'id' }]) },
  })
  await b.refresh()
  const group = () => b.groups.value[0]
  assert.equal(group().count, 3341)
  assert.equal(group().items.length, 0)
  b.toggleGroup('table')
  assert.equal(group().items.length, 100)
  assert.equal(columnReads, 0)
  await b.toggle(group().items[0])
  b.loadMore('table')
  assert.equal(group().items.length, 200)
  assert.equal(group().items[100].name, 't100')
  for (let n = 200; n <= tables.length; n += 100) b.loadMore('table')
  assert.deepEqual(Array.from(group().items, item => item.name), tables.map(item => item.name))
  b.toggleGroup('table')
  assert.equal(group().items.length, 0)
  assert.equal(b.columns[m.queryObjectKey(tables[0])][0].name, 'id')
  assert.equal(Object.keys(b.completionSchema.value.app).length, 3341)
  b.toggleGroup('table')
  assert.equal(group().items.length, 100)
  assert.equal(reads, 1)
  assert.equal(columnReads, 1)
})

test('only fresh search hits open groups, and clearing the search restores the original groups', async t => {
  const table = { type: 'table', name: 'orders' }, view = { type: 'view', name: 'summary' }, late = deferred()
  const { b } = browser(t, { listQueryObjects: async (_, q) => {
    if (q === 'old') return late.promise
    if (q === 'customer') return data([{ ...table, matched_columns: ['customer_id'] }])
    return data(q ? [] : [table, view])
  } })
  await b.refresh()
  b.toggleGroup('view')
  b.query.value = 'old'
  assert.ok(!b.groups.value.some(g => g.type === 'table' && g.isOpen))
  await fireSearchTimer()
  b.query.value = 'customer'
  await fireSearchTimer()
  assert.deepEqual(Array.from(b.groups.value, g => [g.type, g.isOpen, g.count]), [['table', true, 1]])
  assert.equal(b.groups.value[0].items[0].matched_columns[0], 'customer_id')
  b.toggleGroup('table')
  assert.equal(b.groups.value[0].isOpen, false)
  b.query.value = 'absent'
  await fireSearchTimer()
  assert.equal(b.groups.value.length, 0)
  b.query.value = ''
  await fireSearchTimer()
  late.resolve(data([table]))
  await tick()
  assert.deepEqual(Array.from(b.groups.value, g => [g.type, g.isOpen]), [['table', false], ['view', true], ['trigger', false]])
})

test('search typed while loading a schema survives initialization and refresh without filtering SQL completions', async t => {
  const schemas = deferred()
  const table = { type: 'table', name: 'orders' }, view = { type: 'view', name: 'summary' }
  const { b } = browser(t, {
    listQueryNamespaces: () => schemas.promise,
    listQueryObjects: async (_, q) => data(q ? [table] : [table, view]),
  })
  const first = b.refresh()
  await tick()
  b.query.value = 'orders'
  schemas.resolve(data(['app']))
  await first
  assert.equal(b.query.value, 'orders')
  assert.deepEqual(Array.from(b.groups.value, g => [g.type, g.isOpen]), [['table', true]])
  await b.refresh()
  assert.deepEqual(Object.keys(b.completionSchema.value.app), ['orders', 'summary'])
  assert.equal(b.groups.value.length, 1)
})

test('an initial catalog arriving after search populates completions without replacing the matches', async t => {
  const catalog = deferred(), table = { type: 'table', name: 'orders' }
  const { b } = browser(t, { listQueryObjects: (_, q) => q ? Promise.resolve(data([table])) : catalog.promise })
  const pending = b.refresh()
  await tick()
  b.query.value = 'orders'
  await fireSearchTimer()
  catalog.resolve(data([table, { type: 'view', name: 'summary' }]))
  await pending
  assert.deepEqual(Array.from(b.groups.value, g => g.type), ['table'])
  assert.deepEqual(Object.keys(b.completionSchema.value.app), ['orders', 'summary'])
})

test('refresh keeps only valid open groups in the same context and failed requests do not invent empty groups', async t => {
  const table = { type: 'table', name: 'orders' }, view = { type: 'view', name: 'summary' }
  const { b, api, draft } = browser(t, { listQueryObjects: async () => data([table, view]) })
  await b.refresh()
  b.toggleGroup('table')
  b.toggleGroup('view')
  api.listQueryObjects = async () => data([table])
  await b.refresh()
  assert.deepEqual(Array.from(b.groups.value, g => g.isOpen), [true, false, false])
  for (const change of [{ namespace: 'archive' }, { catalog: 'history' }, { connectionId: 2 }, { id: 'other' }]) {
    Object.assign(draft.value, change)
    await b.refresh(true)
    assert.equal(b.groups.value[0].isOpen, false)
    b.toggleGroup('table')
  }
  api.listQueryObjects = () => reject(500, 'catalog unavailable')
  await b.refresh(true)
  assert.equal(b.error.value, 'catalog unavailable')
  assert.equal(b.groups.value.length, 0)
  api.listQueryObjects = async () => data([])
  await b.refresh(true)
  assert.deepEqual(Array.from(b.groups.value, g => [g.type, g.count]), [['table', 0], ['view', 0], ['trigger', 0]])
})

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
  await fireSearchTimer()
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
