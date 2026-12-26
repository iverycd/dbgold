import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import vm from 'node:vm'
import { compile } from '@vue/compiler-dom'
import { parse } from '@vue/compiler-sfc'
import * as vue from 'vue'
import { renderToString } from 'vue/server-renderer'
import ts from 'typescript'
import { migrationReportUtils, transferSizeUtils } from './helpers/migration-report.mjs'

const source = file => readFileSync(new URL('../src/' + file, import.meta.url), 'utf8')
function load(code, deps, globals = {}) {
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  })
  const context = { exports: {}, require(id) { assert.ok(id in deps, id); return deps[id] }, ...globals }
  vm.runInNewContext(outputText, context)
  return context.exports
}
const utils = load(source('utils/dashboard.ts'), {
  '@/utils/dbType': { getDbTypeLabel: name => name },
  '@/utils/migrationReport': migrationReportUtils,
  './transferSize': transferSizeUtils,
})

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
  assert.equal(utils.taskStatus({ kind: 'data', status: 'done', outcome: 'warning' }), '已完成（有警告）')
  assert.equal(utils.taskStatus({ kind: 'data', status: 'failed', outcome: 'warning' }), '执行失败')
  assert.equal(utils.taskStatus({ kind: 'schema-compare', stage: '读取达梦列定义' }, true), '读取达梦列定义')
  assert.equal(utils.taskStatus({ kind: 'schema-compare', outcome: 'mismatch' }), '结构差异')
  for (const kind of ['data','incremental','assessment','data-compare','schema-compare']) {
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

test('monitor charts show seconds for minute ranges and retain the longer range labels', () => {
  const { descriptor } = parse(source('components/MonitorChart.vue'))
  const from = new Date(2026, 0, 2, 9, 5, 30).getTime() / 1000
  const props = vue.reactive({ trends: { from, to: from + 60, step: 5, points: [] }, lag: false })
  const chart = load(descriptor.scriptSetup.content + '\nexport {time, primary, secondary}',
    { vue, '@/utils/dashboard': utils }, { defineProps: () => props })
  for (const [seconds, step, label] of [
    [60, 5, '09:05:30'], [300, 5, '09:05:30'], [3600, 5, '09:05'],
    [86400, 60, '09:05'], [7 * 86400, 600, '1/2'], [30 * 86400, 3600, '1/2'],
  ]) {
    props.trends = { from, to: from + seconds, step, points: [] }
    assert.equal(chart.time(from), label)
    assert.equal(chart.time(from, true), '1/2 09:05:30')
  }
  props.trends = { from, to: from + 60, step: 5, points: [] }
  assert.equal(chart.primary.value.length, 0)
  props.trends.points = [from, from + 5].map(bucket => ({ bucket, rows: 5, bytes: 500, lag_seconds: 1 }))
  assert.equal(chart.primary.value.length, 1)
  assert.equal(chart.secondary.value.length, 1)
  props.lag = true
  assert.equal(chart.primary.value.length, 1)
  assert.equal(chart.secondary.value.length, 0)
})

test('table rankings use independent lists, link to tasks and distinguish missing values from zero', async () => {
  const { descriptor } = parse(source('views/DashboardView.vue'))
  const ui = load(descriptor.scriptSetup.content + '\nexport {data, copyModes, copyRank, rankedCopies}', {
    vue: { ...vue, onMounted() {}, onBeforeUnmount() {} },
    'vue-router': { useRoute: () => ({ query: {} }), useRouter: () => ({}) },
    '@/api/dashboard': {}, '@/utils/dashboard': utils, '@/components/MonitorChart.vue': {}, '@/utils/dbType': {},
  })
  const panel = descriptor.template.content.match(/<article class="surface slow">[\s\S]*?<\/article>/)[0]
  const render = new Function('Vue', compile(panel, { mode: 'function', prefixIdentifiers: true }).code)(vue)
  const RouterLink = {
    props: ['to'],
    setup: (props, { slots }) => () => vue.h('a', { href: props.to }, slots.default()),
  }
  const renderPanel = () => renderToString(vue.createSSRApp({
    components: { RouterLink }, setup: () => ({ ...ui, ...utils }), render,
  }))
  const copy = { job_id: 'abc/123', kind: 'data', table: 'orders', duration_ms: 750000 }
  ui.data.value = {
    slow: [{ ...copy, copy_id: 'a', rows: null, bytes: null }, { ...copy, copy_id: 'b', rows: 0, bytes: 0 }],
    largest: [{ ...copy, copy_id: 'c', kind: 'incremental', table: 'images', rows: 12345678, bytes: 12560000000 }],
    most_rows: [{ ...copy, copy_id: 'd', table: 'logs', rows: 50000000, bytes: 50000000 }],
  }
  let html = await renderPanel()
  assert.match(html, /aria-pressed="true">复制耗时/)
  assert.match(html, /href="\/history\/data\/abc%2F123"/)
  assert.match(html, /<td>—<\/td><td>—<\/td><td>12 分 30 秒<\/td>/)
  assert.match(html, /<td>0 B<\/td><td>0<\/td>/)
  assert.doesNotMatch(html, /images|logs/)
  ui.copyRank.value = 'largest'
  html = await renderPanel()
  assert.match(html, /aria-pressed="true">表大小/)
  assert.match(html, /href="\/history\/incremental\/abc%2F123"/)
  assert.match(html, /images.*12\.56 GB.*12,345,678.*12 分 30 秒/)
  ui.copyRank.value = 'most_rows'
  html = await renderPanel()
  assert.match(html, /aria-sort="descending">已提交行数/)
  assert.match(html, /logs.*50 MB.*50,000,000/)
  ui.data.value = { slow: [copy] }
  assert.match(await renderPanel(), /暂无表行数记录/)
  ui.copyRank.value = 'slow'
  assert.match(await renderPanel(), /<td>—<\/td><td>—<\/td>/)
})

test('dashboard switches ranges with the task filter, refreshes, retries and pauses in the background', async () => {
  const { descriptor } = parse(source('views/DashboardView.vue'))
  const events = new Map()
  const route = vue.reactive({query:{}})
  const requests = []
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
    'vue-router': { useRoute: () => route, useRouter: () => ({}) },
    '@/api/dashboard': {
      async getDashboard() { calls++; if (fail) throw Error('offline'); return {data:{today: calls, most_rows: [{rows:calls}]}} },
      async getTrends(range, jobID) { requests.push([range, jobID]); return {data:{points:[]}} },
    },
    '@/utils/dashboard': utils, '@/components/MonitorChart.vue': {}, '@/utils/dbType': {},
  }
  const ui = load(descriptor.scriptSetup.content + '\nexport {board, expanded, fullscreen, data, error, range, windows, copyRank, rankedCopies}', deps, { document, window, AbortController })
  const settle = () => new Promise(resolve => setImmediate(resolve))
  mount()
  await settle()
  assert.deepEqual(Array.from(ui.windows, w => w.key), ['1m','5m','1h','24h','7d','30d'])
  assert.deepEqual(requests[0], ['1h', ''])
  assert.equal(ui.data.value.today, 1)
  ui.copyRank.value = 'most_rows'
  assert.equal(ui.rankedCopies.value[0].rows, 1)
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
  assert.equal(ui.rankedCopies.value[0].rows, 3)
  assert.equal(ui.error.value, '')
  const jobID = 'abcdef01-2345-6789-abcd-ef0123456789'
  route.query.job_id = jobID
  for (const range of ['1m', '5m']) {
    ui.range.value = range
    await settle()
    await scheduled()
    assert.deepEqual(requests.slice(-2), [[range, jobID], [range, jobID]])
  }
  ui.board.value = { async requestFullscreen() { document.fullscreenElement = ui.board.value; events.get('fullscreenchange')() } }
  await ui.fullscreen()
  assert.equal(ui.expanded.value, true)
  assert.equal(ui.copyRank.value, 'most_rows')
  await ui.fullscreen()
  assert.equal(ui.expanded.value, false)
  unmount()
  assert.equal(events.size, 0)
  assert.equal(scheduled, undefined)
})
