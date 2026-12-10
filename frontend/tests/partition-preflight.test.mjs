import { connectionDatabaseUtils, connectionDatabaseEditors } from './helpers/connection-database.mjs'
import { migrationReportUtils } from './helpers/migration-report.mjs'
import { partitionPreflightResponse } from './helpers/partition-preflight.mjs'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse, compileScript } from '@vue/compiler-sfc'
import { baseParse, compile } from '@vue/compiler-dom'
import { renderToString } from '@vue/server-renderer'

function load(source, require, globals = {}) {
  const result = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  const context = { exports: {}, require, AbortController, Blob, FormData, performance, ...globals }
  vm.runInNewContext(result.outputText, context)
  return context.exports
}
const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationView.vue', import.meta.url), 'utf8'))
const { descriptor: panelDescriptor } = parse(readFileSync(new URL('../src/views/PartitionPreflightPanel.vue', import.meta.url), 'utf8'))
function descendants(node) {
  return [node, ...(node.children ?? []).flatMap(descendants)]
}
const pageNodes = descendants(baseParse(descriptor.template.content))
const resultsNode = pageNodes.find(node => node.tag === 'section' && node.props.some(prop => prop.name === 'ref' && prop.value?.content === 'dataResultsSection'))
const actionNode = pageNodes.find(node => node.tag === 'MigrationActionBar')
const renderResults = new Function('Vue', compile(resultsNode.loc.source + actionNode.loc.source, { mode: 'function', prefixIdentifiers: true }).code)(Vue)
const partitionPanel = load(compileScript(panelDescriptor, { id: 'partition-results-test', inlineTemplate: true }).content, id => id === 'vue' ? Vue : id === '@/utils/connectionDatabase' ? connectionDatabaseUtils : {}).default

function registerShells(app, controls = {}) {
  for (const name of ['a-space', 'a-alert', 'a-tag', 'a-tabs', 'a-tab-pane', 'a-empty', 'icon-arrow-right', 'MigrationReportPanel']) {
    app.component(name, { setup: (_, { slots }) => () => Vue.h('div', slots.default?.()) })
  }
  app.component('a-button', {
    props: ['disabled', 'loading'],
    setup: (props, { slots, attrs }) => () => {
      const content = slots.default?.()
      controls.buttons?.push({ label: (content ?? []).map(vnode => vnode.children).join(''), click: attrs.onClick })
      return Vue.h('button', { disabled: props.disabled }, content)
    },
  })
  app.component('a-table', {
    props: ['data', 'pagination', 'expandable'],
    setup: (props, { slots }) => () => {
      controls.tables?.push(props)
      const columns = slots.columns?.() ?? []
      return Vue.h('div', { class: 'test-table' }, (props.data ?? []).map(record => Vue.h('div', [
        ...columns.map(column => column.children?.cell
          ? column.children.cell({ record })
          : String(record[column.props?.dataIndex ?? column.props?.['data-index']] ?? '')),
        ...(props.expandable?.icon(null, record) !== null ? slots['expand-row']?.({ record }) ?? [] : []),
      ])))
    },
  })
  app.component('a-table-column', { setup: () => () => null })
}
async function renderPage(p, controls = {}) {
  const app = Vue.createSSRApp({ render: () => renderResults(Vue.proxyRefs(p), []) })
  registerShells(app, controls)
  app.component('PartitionPreflightPanel', partitionPanel)
  app.component('MigrationActionBar', {
    props: ['status', 'busy'],
    setup: (props, { slots }) => () => Vue.h('aside', [props.status, slots.default?.()]),
  })
  return renderToString(app)
}
async function renderPanel(result, readonly = false) {
  const tables = []
  const app = Vue.createSSRApp(partitionPanel, { result, readonly })
  registerShells(app, { tables })
  return { html: await renderToString(app), tables }
}
function page(preflightResponse = partitionPreflightResponse()) {
  const starts = [], checks = [], messages = new Map(), cancellations = []
  const p = load(descriptor.scriptSetup.content + "\nexport { connections, dataMigrate, startDataMigration, partitionCheckIssues, dataMigrationChecking, dataMigrateResultTab, getLogClass, canStartMigration, cancelDataMigration, isDamengDataPreflight, isPGXugu, runPGCheck, pgBusy };", id => {
    switch (id) {
      case 'vue': return { ...Vue, onMounted() {}, onUnmounted() {}, provide() {} }
      case 'vue-router': return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
      case '@arco-design/web-vue': return { Message: { error: assert.fail }, Modal: {} }
      case '@/utils/connectionDatabase': return connectionDatabaseUtils
      case '@/composables/connectionDatabaseEditors': return connectionDatabaseEditors
      case '@/utils/migrationOptions': return { applyTargetMigrationDefaults() {} }
      case '@/utils/migrationReport': return migrationReportUtils
      case '@/api/migration': return {
        preflightDataMigration: async request => { checks.push(request); return preflightResponse },
        startDataMigration: async request => { starts.push(request); return { data: { job_id: 'job' } } },
        cancelDataMigration: async id => { cancellations.push(id) },
        createDataMigrateEventSource: () => ({ addEventListener: (name, listener) => messages.set(name, listener), close() {} }),
      }
      default: return {}
    }
  })
  p.connections.value = [{ id: 1, db_type: 'mysql', database: 'source' }, { id: 2, db_type: 'postgres', database: 'target' }]
  Object.assign(p.dataMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'source', dstSchema: 'public' })
  return { p, starts, checks, cancellations, receive: data => messages.get('message')({ data }) }
}

test('the migration page sends one launch request and reports partition checks in the job stream', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks, receive } = scope.run(page)
    assert.match(await renderPage(p), /任务启动后可在执行日志中查看预检进度/)
    await p.startDataMigration()
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 0)
    assert.equal(p.dataMigrate.currentJobId, 'job')
    const blockedLog = '[WARN] 源表 Blocked 未通过分区预检：no native equivalent'
    receive('[INFO] 源表分区检查：第 2/3 批，已检查 200/450 张表')
    receive(blockedLog)
    receive('[INFO] 其余表继续迁移')
    assert.equal(p.dataMigrate.logs.at(-2), blockedLog)
    const html = await renderPage(p)
    assert.match(html, /第 2\/3 批，已检查 200\/450 张表/)
    assert.match(html, /no native equivalent/)
    assert.match(html, /其余表继续迁移/)
    receive('[STREAM_END]')
    assert.equal(p.dataMigrate.finished, true)
    assert.equal(checks.length, 0)
  } finally { scope.stop() }
})

test('达梦 data-only manual preview displays numeric hints and empty successful results', async () => {
  for (const source of ['oracle', 'oscar']) {
    const scope = Vue.effectScope()
    try {
      const warnings = source === 'oracle' ? [{ object: { kind: 'table', name: 'Orders' }, severity: 'warning',
        reason: '列 Amount 按目标已有 NUMBER(26,2) 迁移', suggestion: '任务启动后逐值检查是否可无损写入' }] : []
      const manual = partitionPreflightResponse({ source_type: source, target_type: 'dameng', issues: warnings, tables: [
        { source_table: 'Orders', target_table: 'ORDERS', status: 'ordinary' },
      ] })
      const { p, starts, checks, receive } = scope.run(() => page(manual))
      p.connections.value = [{ id: 1, db_type: source, database: 'source' }, { id: 2, db_type: 'dameng', database: 'target' }]
      Object.assign(p.dataMigrate, { content: 'data_only', mode: 'include', filter: 'Orders', srcDatabase: 'source', dstSchema: 'APP' })
      await Vue.nextTick()

      const buttons = []
      assert.match(await renderPage(p, { buttons }), /运行预检/)
      await buttons.find(button => button.label.trim() === '运行预检').click()
      assert.equal(checks.length, 1)
      assert.equal(checks[0].migrate_content, 'data_only')
      assert.equal(checks[0].table_filter, 'Orders')
      assert.equal(starts.length, 0)
      const html = await renderPage(p)
      assert.match(html, /数据迁移结构预检/)
      assert.match(html, /结构预检通过/)
      if (warnings.length) {
        assert.match(html, /列 Amount 按目标已有 NUMBER\(26,2\) 迁移/)
        assert.match(html, /任务启动后逐值检查是否可无损写入/)
      }

      await p.startDataMigration()
      assert.equal(starts.length, 1)
      assert.equal(checks.length, 1)
      assert.match(await renderPage(p), /<button[^>]*disabled[^>]*>重新预检<\/button>/)
      receive('[STREAM_END]')
      p.dataMigrate.content = 'both'
      await Vue.nextTick()
      assert.doesNotMatch(await renderPage(p), /运行预检|重新预检|数据迁移结构预检/)
    } finally { scope.stop() }
  }
})

test('PG sources can preview XuGu table migration and submit the same selection once', async () => {
  const scope = Vue.effectScope()
  try {
    const manual = partitionPreflightResponse({ source_type: 'kingbase', target_type: 'xugu', tables: [
      { source_table: '订单', target_table: '订单', status: 'ordinary' },
    ] })
    const { p, starts, checks } = scope.run(() => page(manual))
    p.connections.value = [{ id: 1, db_type: 'kingbase', database: 'source' }, { id: 2, db_type: 'xugu', database: 'target' }]
    Object.assign(p.dataMigrate, { content: 'both', mode: 'include', filter: '订单', srcDatabase: 'app', dstSchema: 'dest', intraTableParallel: 8, stripViewSchemas: 'stale' })
    await Vue.nextTick()
    const buttons = []
    await renderPage(p, { buttons })
    await buttons.find(button => button.label.trim() === '运行预检').click()
    const html = await renderPage(p)
    assert.match(html, /虚谷迁移预检/)
    assert.match(html, /预检通过/)
    assert.match(html, /订单/)
    assert.equal(starts.length, 0)
    await p.startDataMigration()
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 1)
    for (const request of [starts[0], checks[0]]) {
      assert.equal(request.migrate_mode, 'include')
      assert.equal(request.table_filter, '订单')
      assert.equal(request.src_database, 'app')
      assert.equal(request.target_schema, 'dest')
      assert.equal(request.intra_table_parallel, 1)
      assert.equal(request.strip_view_schemas, undefined)
    }
    const history = await renderPanel(manual.data.partition_preflight, true)
    assert.match(history.html, /虚谷迁移预检与核验记录/)
  } finally { scope.stop() }
})

test('PG to XuGu batch resolves cursor and schema options per direction', async () => {
  const { descriptor } = parse(readFileSync(new URL('../src/views/BatchMigrationView.vue', import.meta.url), 'utf8'))
  const scope = Vue.effectScope()
  const requests = []
  try {
    const page = scope.run(() => load(descriptor.scriptSetup.content + '\nexport { validateResult, selectedFile, options, onlyPGXuguRows, handleStart }', id => {
      if (id === 'vue') return { ...Vue, onUnmounted() {} }
      if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
      if (id === '@/utils/migrationOptions') return { defaultBatchOwnerOptions: () => ({ change_owner: true }) }
      if (id === '@/api/migration') return {
        startBatch: async (_file, _excluded, options) => { requests.push({ ...options }); return { data: { batch_id: 'test' } } },
        listBatchJobs: async () => ({ data: [] }),
      }
      return {}
    }, { setInterval: () => 1, clearInterval() {} }))
    const row = (src_db_type, dst_db_type) => ({ supported: true, src_db_type, dst_db_type })
    page.selectedFile.value = { name: 'routes.xlsx' }
    page.options.intra_table_parallel = 8
    page.options.strip_view_schemas = 'other'
    page.validateResult.value = { rows: [row('highgo', 'xugu'), row('postgres', 'xugu')] }
    assert.equal(page.onlyPGXuguRows.value, true)
    await page.handleStart()
    assert.equal(requests[0].intra_table_parallel, 1)
    assert.equal(requests[0].strip_view_schemas, '')
    page.validateResult.value = { rows: [row('postgres', 'xugu'), row('mysql', 'dameng')] }
    assert.equal(page.onlyPGXuguRows.value, false)
    await page.handleStart()
    assert.equal(requests[1].intra_table_parallel, 8)
    assert.equal(requests[1].strip_view_schemas, 'other')
  } finally { scope.stop() }
})

test('failed job preflight keeps the concrete log and job id for the report', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks, receive } = scope.run(page)
    await p.startDataMigration()
    receive('[ERROR] 分区预检失败：cannot read partition catalog')
    receive('[STREAM_END]')
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 0)
    assert.equal(p.dataMigrate.running, false)
    assert.equal(p.dataMigrate.finished, true)
    assert.equal(p.dataMigrate.currentJobId, 'job')
    assert.match(await renderPage(p), /cannot read partition catalog/)
  } finally { scope.stop() }
})

test('a running preflight can be cancelled through its submitted job', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, cancellations, receive } = scope.run(page)
    await p.startDataMigration()
    await p.cancelDataMigration()
    assert.deepEqual(cancellations, ['job'])
    receive('[STREAM_END]')
    assert.equal(p.dataMigrate.finished, true)
  } finally { scope.stop() }
})

function streamedCheck(body) {
  const api = { post: async (url, _, config) => {
    assert.equal(url, '/migration/data/preflight')
    assert.equal(config.headers.Accept, 'application/x-ndjson')
    assert.ok(config.signal)
    return { data: body, headers: { 'content-type': 'application/x-ndjson' } }
  } }
  const source = readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8')
  return load(source, id => id === './index' ? { default: api } : { isAxiosError: () => false },
    { TextDecoder, ReadableStream, Response }).preflightDataMigration
}

test('standalone partition preview streaming parses progress and a split multibyte result', async () => {
  let stream, progressReceived
  const progress = new Promise(resolve => { progressReceived = resolve })
  const check = streamedCheck(new ReadableStream({ start(c) { stream = c } }))
  const pending = check({}, new AbortController().signal, progressReceived)
  const encoder = new TextEncoder()
  const progressFrame = { stage: 'source', batch: 2, batches: 3, checked: 200, total: 450 }
  stream.enqueue(encoder.encode(JSON.stringify({ type: 'progress', progress: progressFrame }) + '\n'))
  assert.deepEqual(JSON.parse(JSON.stringify(await progress)), progressFrame)
  const result = partitionPreflightResponse({ tables: [{ source_table: '订单', status: 'ordinary' }] }).data
  const bytes = encoder.encode(JSON.stringify({ type: 'result', ...result }) + '\n')
  const split = bytes.indexOf(encoder.encode('订')[0]) + 1
  stream.enqueue(bytes.slice(0, split))
  stream.enqueue(bytes.slice(split))
  stream.close()
  assert.equal((await pending).data.partition_preflight.tables[0].source_table, '订单')
})

test('standalone partition preview requires a complete result', async () => {
  const body = new ReadableStream({ start(c) {
    c.enqueue(new TextEncoder().encode('{"type":"progress","progress":{"stage":"listing"}}\n{"type":"result"'))
    c.close()
  } })
  await assert.rejects(streamedCheck(body)({}, new AbortController().signal, () => {}), /连接中断，未收到完整结果/)
})

test('partition details show exact mapping counts, append baselines and native SQL Server ordinals', () => {
  const source = panelDescriptor.scriptSetup.content.replace(/const props = defineProps[^\n]+/, 'const props = require("test-props")').replace(/defineEmits[^\n]+/, '')
  const panel = load(source + '\nexport { mappingRows, statusLabel, plannedSQL };', id => id === 'vue' ? Vue : {})
  const table = {
    plan: { mapping: [{ source_schema: 'Source', source_name: 'P', target_name: '2', target_ordinal: 2 }], statements: [{ SQL: 'CREATE PARTITION FUNCTION ...' }] },
    source_rows: { 'Source.P': 4 }, target_rows: { '2': 9 }, baseline: { '2': 5 },
  }
  const rows = panel.mappingRows(table)
  assert.equal(rows[0].sourceRows, 4)
  assert.equal(rows[0].baselineRows, 5)
  assert.equal(rows[0].addedRows, 4)
  assert.equal(rows[0].target, '原生分区 2')
  assert.equal(panel.statusLabel('blocked'), '已阻止')
  assert.match(panel.plannedSQL(table), /CREATE PARTITION FUNCTION/)
  const interval = { plan: { interval_materialization: { seeds: [{ partition_name: 'P_AUTO' }] }, statements: [
    { SQL: 'CREATE TABLE t(k INT) PARTITION BY RANGE(k) INTERVAL(10)' },
    { SQL: 'ALTER TABLE "s"."t" /* DBGOLD_INTERVAL_MATERIALIZE frozen-plan */' },
  ] } }
  assert.match(panel.plannedSQL(interval), /INTERVAL\(10\)/)
  assert.doesNotMatch(panel.plannedSQL(interval), /DBGOLD_INTERVAL_MATERIALIZE/)
  const tables = panelDescriptor.template.content.match(/<a-table\s[\s\S]*?>/g)
  assert.equal(tables.length, 2)
  for (const tableTemplate of tables) assert.match(tableTemplate, /pageSize: 10/)
})

test('readonly history keeps partition definitions, mapping, verification, export and expandable rows', async () => {
  const result = partitionPreflightResponse({ tables: [
    { source_table: 'Ordinary', target_table: 'ordinary', status: 'ordinary' },
    { source_table: 'Orders', target_table: 'orders', status: 'succeeded', source: { method: 'RANGE', partitions: [{ name: 'P_OLD' }] },
      plan: { target: { method: 'RANGE', partitions: [{ name: 'P_NEW' }] }, mapping: [{ source_name: 'P_OLD', target_name: 'P_NEW' }], statements: [{ SQL: 'CREATE TABLE orders(k INT) PARTITION BY RANGE(k)' }] },
      source_rows: { P_OLD: 4 }, target_rows: { P_NEW: 4 },
    },
  ] }).data.partition_preflight
  const { html, tables } = await renderPanel(result, true)
  for (const text of ['分区迁移记录', '核验通过', 'P_OLD', 'P_NEW', '查看目标建表 SQL', 'CREATE TABLE orders', '查看源分区结构与边界', '导出分区记录']) assert.ok(html.includes(text), text)
  assert.doesNotMatch(html, /运行分区预检|重新预检|再次点击开始迁移/)
  assert.ok(tables.length >= 2)
  for (const table of tables) assert.equal(table.pagination.pageSize, 10)
  assert.equal(tables[0].expandable.icon(null, result.tables[0]), null)
  assert.equal(tables[0].expandable.icon(null, result.tables[1]), undefined)

  let blob, clicked = false, revoked = false
  const panel = load(panelDescriptor.scriptSetup.content + '\nexport { download };', id => id === 'vue' ? Vue : {}, {
    defineProps: () => ({ result, readonly: true }),
    URL: { createObjectURL: value => { blob = value; return 'blob:partition-record' }, revokeObjectURL: () => { revoked = true } },
    document: { createElement: () => ({ click: () => { clicked = true } }) },
  })
  panel.download()
  assert.equal(clicked && revoked, true)
  assert.deepEqual(JSON.parse(await blob.text()), result)
})
