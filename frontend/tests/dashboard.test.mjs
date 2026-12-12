import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import vm from 'node:vm'
import { parse } from '@vue/compiler-sfc'
import * as vue from 'vue'
import ts from 'typescript'

const source = file => readFileSync(new URL('../src/' + file, import.meta.url), 'utf8')
function load(code, deps, globals = {}) {
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  })
  const context = { exports: {}, require(id) { assert.ok(id in deps, id); return deps[id] }, ...globals }
  vm.runInNewContext(outputText, context)
  return context.exports
}
const utils = load(source('utils/dashboard.ts'), { '@/utils/dbType': { getDbTypeLabel: name => name } })

test('dashboard formats committed counts, unknown progress and job routes', () => {
  assert.equal(utils.scaledBytes(null), '—')
  assert.equal(utils.scaledBytes(0), '0 B')
  assert.equal(utils.scaledBytes(1500000), '1.5 MB')
  assert.equal(utils.duration(null), '—')
  assert.equal(utils.progress({ total: 0, total_rows: 0 }), undefined)
  assert.equal(utils.progress({ stage: 'data', total_rows: 40, rows: 20 }).percent, 50)
  assert.equal(utils.progress({ stage: 'validation', total_rows: 40, rows: 40, total: 4, done: 3 }).percent, 75)
  assert.equal(utils.taskStatus({ kind: 'assessment', stage: '检查基础环境' }, true), '检查基础环境')
  assert.equal(utils.taskStatus({ status: 'done', outcome: 'warning' }), '风险告警')
  for (const kind of ['data','incremental','assessment','data-compare']) {
    const prefix = ['data','incremental'].includes(kind) ? '/history/' : '/'
    assert.equal(utils.taskPath({ kind, job_id:'abc/123' }), prefix + kind + '/abc%2F123')
  }
})

test('trends convert deltas to decimal MB/s, retain zeroes and break lines across missing samples', () => {
  const data = { from: 10, to: 35, step: 5, points: [10, 15, 20, 25, 35].map((bucket, i) =>
    ({ bucket, rows: 100, bytes: 5000000, lag_seconds: [3, 0, null, 1, 2][i] })) }
  const speed = utils.chartSeries(data, 'bytes')
  assert.equal(speed[0].value, 1)
  assert.equal(utils.chartSeries(data, 'rows')[1].value, 20)
  assert.equal(utils.chartPaths(speed, data, 1).length, 2)
  const lag = utils.chartSeries(data, 'lag_seconds')
  assert.equal(lag[1].value, 0)
  assert.equal(lag[2].value, null)
  assert.equal(utils.chartPaths(lag, data, 3).length, 3)
  assert.equal(utils.chartPaths([], data, 1).length, 0)
  const series = utils.chartSeries({ ...data, to: 65, step: 60, points: [{bucket: 0, rows: 60}, {bucket: 60, rows: 20}] }, 'rows')
  assert.equal(series[0].value, 1)
  assert.equal(series[1].value, 2)
})

test('dashboard pauses background requests, retries errors with the last snapshot visible and exits fullscreen', async () => {
  const { descriptor } = parse(source('views/DashboardView.vue'))
  const events = new Map()
  let mount, unmount, scheduled, fail = false, calls = 0
  const document = {
    hidden: false, fullscreenElement: null,
    addEventListener: (name, f) => events.set(name, f),
    removeEventListener: name => events.delete(name),
    exitFullscreen: async () => { document.fullscreenElement = null; events.get('fullscreenchange')() },
  }
  const window = {
    setTimeout(f, ms) { assert.equal(ms, 5000); scheduled = f; return 1 },
    clearTimeout() { scheduled = undefined },
    setInterval() { return 2 }, clearInterval() {},
  }
  const deps = {
    vue: { ...vue, onMounted: cb => { mount = cb }, onBeforeUnmount: cb => { unmount = cb } },
    'vue-router': { useRoute: () => ({query:{}}), useRouter: () => ({}) },
    '@/api/dashboard': {
      async getDashboard() { calls++; if (fail) throw Error('offline'); return {data:{today: calls}} },
      async getTrends() { return {data:{points:[]}} },
    },
    '@/utils/dashboard': utils, '@/components/MonitorChart.vue': {}, '@/utils/dbType': {},
  }
  const ui = load(descriptor.scriptSetup.content + '\nexport {board, expanded, fullscreen, data, error, range}', deps, { document, window, AbortController })
  const settle = () => new Promise(resolve => setImmediate(resolve))
  mount()
  await settle()
  assert.equal(ui.data.value.today, 1)
  fail = true
  await scheduled()
  assert.match(ui.error.value, /自动重试/)
  assert.equal(ui.data.value.today, 1)
  document.hidden = true
  events.get('visibilitychange')()
  ui.range.value = '7d'
  await settle()
  assert.equal(calls, 2)
  assert.equal(scheduled, undefined)
  fail = false
  document.hidden = false
  events.get('visibilitychange')()
  await settle()
  assert.equal(ui.data.value.today, 3)
  assert.equal(ui.error.value, '')
  ui.board.value = { async requestFullscreen() { document.fullscreenElement = ui.board.value; events.get('fullscreenchange')() } }
  await ui.fullscreen()
  assert.equal(ui.expanded.value, true)
  await ui.fullscreen()
  assert.equal(ui.expanded.value, false)
  unmount()
  assert.equal(events.size, 0)
  assert.equal(scheduled, undefined)
})
