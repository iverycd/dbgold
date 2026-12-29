import { connectionDatabaseUtils, connectionDatabaseEditors, migrationOptionsUtils, dbTypeUtils } from './helpers/connection-database.mjs'
import { migrationReportUtils } from './helpers/migration-report.mjs'
import { partitionPreflightResponse } from './helpers/partition-preflight.mjs'
import { SqlCopyButton, createSqlCopyButton } from './helpers/sql-copy-button.mjs'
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
const { descriptor: batchDescriptor } = parse(readFileSync(new URL('../src/views/BatchMigrationView.vue', import.meta.url), 'utf8'))
const batchNodes = descendants(baseParse(batchDescriptor.template.content))
const resultsNode = pageNodes.find(node => node.tag === 'section' && node.props.some(prop => prop.name === 'ref' && prop.value?.content === 'dataResultsSection'))
const actionNode = pageNodes.find(node => node.tag === 'MigrationActionBar')
const renderResults = new Function('Vue', compile(resultsNode.loc.source + actionNode.loc.source, { mode: 'function', prefixIdentifiers: true }).code)(Vue)
function panelImport(id) {
  if (id === 'vue') return Vue
  if (id === '@/components/SqlCopyButton.vue') return { default: SqlCopyButton }
  if (id === '@arco-design/web-vue') return { Message: { error: assert.fail } }
  if (id === '@/api/migration') return { downloadMigrationSkippedRows: async jobID => jobID }
  if (id === '@/utils/migrationReport') return migrationReportUtils
  if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
  if (id === '@/utils/dbType') return dbTypeUtils
  if (id === '@/utils/partitionReport') return load(readFileSync(new URL('../src/utils/partitionReport.ts', import.meta.url), 'utf8'))
  throw new Error(`Unexpected partition panel import ${id}`)
}
const panelSource = compileScript(panelDescriptor, { id: 'partition-results-test', inlineTemplate: true }).content
const partitionPanel = load(panelSource, panelImport).default

function registerShells(app, controls = {}) {
  for (const name of ['a-space', 'a-alert', 'a-tag', 'a-tabs', 'a-tab-pane', 'a-empty', 'icon-arrow-right', 'icon-copy', 'MigrationReportPanel']) {
    app.component(name, { setup: (_, { slots }) => () => Vue.h('div', slots.default?.()) })
  }
  app.component('a-button', {
    props: ['disabled', 'loading'],
    setup: (props, { slots, attrs }) => () => {
      const content = slots.default?.()
      controls.buttons?.push({ label: (content ?? []).map(vnode => vnode.children).join('').trim(), click: attrs.onClick })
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
async function renderCopyOptions(nodes, page) {
  const template = nodes.filter(node =>
    node.tag === 'a-alert' && /v-if="(?:isSQLServerMySQL|sqlServerMySQLRows)/.test(node.loc.source) ||
    node.tag === 'a-form-item' && /v-model="(?:dataMigrate\.(?:pageSize|intraTableParallel|oracleReadStrategy|restrictTableDrop)|options\.(?:page_size|intra_table_parallel))"/.test(node.loc.source),
  ).map(node => node.loc.source).join('')
  const render = new Function('Vue', compile(template, { mode: 'function', prefixIdentifiers: true }).code)(Vue)
  const app = Vue.createSSRApp({ render: () => render(Vue.proxyRefs(page), []) })
  registerShells(app)
  app.component('a-form-item', {
    props: ['label'],
    setup: (props, { slots }) => () => Vue.h('div', [Vue.h('label', props.label), slots.default?.(), slots.extra?.()]),
  })
  for (const name of ['a-radio-group', 'a-radio', 'a-checkbox']) {
    app.component(name, { setup: (_, { slots }) => () => Vue.h('span', slots.default?.()) })
  }
  app.component('a-input-number', { setup: () => () => null })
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
  const p = load(descriptor.scriptSetup.content + "\nexport { connections, dataMigrate, startDataMigration, partitionCheckIssues, executionStatus, dataMigrationChecking, dataMigrateResultTab, getLogClass, canStartMigration, cancelDataMigration, isDamengDataPreflight, isPGXugu, isSQLServerMySQL, isMySQLNative, isOracleGaussDB, canRestrictTableDrop, canScaleCharLength, canSelectOracleReadStrategy, useOracleStream, isOscarDameng, viewMigrate, objMigrate, pgChecks, streamsTableRows, runPGCheck, pgBusy };", id => {
    switch (id) {
      case 'vue': return { ...Vue, onMounted() {}, onUnmounted() {}, provide() {} }
      case 'vue-router': return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
      case '@arco-design/web-vue': return { Message: { error: assert.fail }, Modal: {} }
      case '@/utils/connectionDatabase': return connectionDatabaseUtils
      case '@/composables/connectionDatabaseEditors': return connectionDatabaseEditors
      case '@/utils/migrationOptions': return migrationOptionsUtils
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

test('MySQL to PG applies the same non-cascading DROP option to manual preview and launch', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const { p, starts, checks } = scope.run(() => page(partitionPreflightResponse({
    tables: [{ source_table: 'Orders', target_table: 'orders', status: 'ready',
      plan: { statements: [{ SQL: 'DROP TABLE IF EXISTS orders' }, { SQL: 'CREATE TABLE orders(k INT)' }] } }],
  })))
  assert.match(await renderCopyOptions(pageNodes, p), /删除目标表时不使用 CASCADE/)
  p.dataMigrate.mode = 'include'
  assert.doesNotMatch(await renderCopyOptions(pageNodes, p), /删除目标表时不使用 CASCADE/)
  Object.assign(p.dataMigrate, { mode: 'exclude', filter: 'logs', restrictTableDrop: true })
  await Vue.nextTick()
  const buttons = []
  await renderPage(p, { buttons })
  await buttons.find(button => button.label.trim() === '运行预检').click()
  assert.match(await renderPage(p), /DROP TABLE IF EXISTS orders;/)
  assert.equal(starts.length, 0)
  await p.startDataMigration()
  assert.equal(starts.length, 1)
  assert.equal(checks.length, 1)
  assert.equal(starts[0].restrict_table_drop, true)
  assert.equal(checks[0].restrict_table_drop, true)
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

test('Oracle read strategy appears once, immediately after migration content outside advanced settings', () => {
  const settings = pageNodes.find(node => node.tag === 'section' && node.props.some(prop => prop.value?.content === 'migration-surface migration-settings'))
  const fields = settings.children.filter(node => node.tag)
  const content = fields.findIndex(node => node.props.some(prop => prop.name === 'label' && prop.value?.content === '迁移内容'))
  const choices = pageNodes.filter(node => node.tag === 'a-form-item' && node.loc.source.includes('v-model="dataMigrate.oracleReadStrategy"'))
  assert.notEqual(content, -1)
  assert.equal(choices.length, 1)
  assert.equal(fields[content + 1], choices[0])
  assert.match(choices[0].loc.source, /:disabled="dataMigrate.running"/)
  assert.match(choices[0].loc.source, /保持 Oracle 源库停写，直到迁移和校验结束/)
})

test('Oracle manual preflight and launch use the same ordinary table scope and scan settings', async () => {
  const scope = Vue.effectScope()
  try {
    const manual = partitionPreflightResponse({ source_type: 'oracle', target_type: 'gaussdb', tables: [
      { source_table: 'Orders', target_table: 'orders', status: 'ordinary' },
    ] })
    const { p, starts, checks } = scope.run(() => page(manual))
    assert.doesNotMatch(await renderCopyOptions(pageNodes, p), /Oracle 普通表读取方式/)
    p.connections.value[0].db_type = 'oracle'
    p.connections.value[1].db_type = 'gaussdb'
    const defaults = await renderCopyOptions(pageNodes, p)
    assert.match(defaults, /Oracle 普通表读取方式/)
    assert.match(defaults, /分页读取（默认）/)
    assert.match(defaults, /单次扫描（源库已停写）/)
    assert.match(defaults, /仍按每页行数提交/)
    assert.match(defaults, /分区表沿用原读取方式/)
    assert.match(defaults, /表内分页并发数/)
    p.dataMigrate.content = 'schema_only'
    assert.doesNotMatch(await renderCopyOptions(pageNodes, p), /Oracle 普通表读取方式/)
    Object.assign(p.dataMigrate, {
      content: 'data_only', mode: 'include', filter: 'Orders', oracleReadStrategy: 'stream',
      intraTableParallel: 4, pageSize: 10000,
    })
    await Vue.nextTick()
    const options = await renderCopyOptions(pageNodes, p)
    assert.match(options, /每次提交行数/)
    assert.match(options, /表内写入并发数/)
    const buttons = []
    await renderPage(p, { buttons })
    await buttons.find(button => button.label.trim() === '运行预检').click()
    const preview = await renderPage(p)
    assert.match(preview, /Oracle → GaussDB 迁移预检/)
    assert.match(preview, /预检通过/)
    assert.match(preview, /开始迁移时会再次自动预检/)
    assert.match(preview, /Orders/)
    assert.equal(starts.length, 0)
    await p.startDataMigration()
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 1)
    for (const request of [checks[0], starts[0]]) {
      assert.equal(request.oracle_read_strategy, 'stream')
      assert.equal(request.migrate_content, 'data_only')
      assert.equal(request.table_filter, 'Orders')
      assert.equal(request.page_size, 10000)
      assert.equal(request.intra_table_parallel, 4)
    }
  } finally { scope.stop() }
})

test('Oracle to PostgreSQL manual preflight and launch share the same character scaling settings', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks } = scope.run(() => page(partitionPreflightResponse({
      source_type: 'oracle', target_type: 'postgres',
      tables: [{ source_table: 'Orders', target_table: 'orders', status: 'ordinary' }],
    })))
    p.connections.value[0].db_type = 'oracle'
    p.dataMigrate.charLengthMultiplier = '4'
    await Vue.nextTick()
    const buttons = []
    await renderPage(p, { buttons })
    await buttons.find(button => button.label.trim() === '运行预检').click()
    assert.match(await renderPage(p), /Oracle → PostgreSQL 迁移预检/)
    await p.startDataMigration()
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 1)
    for (const request of [checks[0], starts[0]]) {
      assert.equal(request.char_length_multiplier, 4)
      assert.equal(request.scale_fixed_char, false)
    }
  } finally { scope.stop() }
})

test('SQL Server to MySQL shows streaming controls and manual preview stays separate from launch', async () => {
  const scope = Vue.effectScope()
  try {
    const manual = partitionPreflightResponse({ source_type: 'sqlserver', target_type: 'mysql', tables: [
      { source_table: 'Orders', target_table: 'orders', status: 'ordinary' },
    ] })
    const { p, starts, checks } = scope.run(() => page(manual))
    const other = await renderCopyOptions(pageNodes, p)
    assert.match(other, /每页行数/)
    assert.match(other, /表内分页并发数/)
    p.connections.value[0].db_type = 'sqlserver'
    p.connections.value[1].db_type = 'mysql'
    Object.assign(p.dataMigrate, { content: 'data_only', mode: 'include', filter: 'Orders', intraTableParallel: 4 })
    await Vue.nextTick()
    const options = await renderCopyOptions(pageNodes, p)
    assert.match(options, /每张普通表只扫描一次/)
    assert.match(options, /每批行数/)
    assert.match(options, /表内写入并发数/)
    const buttons = []
    await renderPage(p, { buttons })
    await buttons.find(button => button.label.trim() === '运行预检').click()
    const preview = await renderPage(p)
    assert.match(preview, /SQL Server → MySQL 迁移预检/)
    assert.match(preview, /预检通过/)
    assert.match(preview, /开始迁移时会再次自动预检/)
    assert.match(preview, /Orders/)
    assert.equal(starts.length, 0)
    await p.startDataMigration()
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 1)
    for (const request of [checks[0], starts[0]]) {
      assert.equal(request.migrate_content, 'data_only')
      assert.equal(request.table_filter, 'Orders')
      assert.equal(request.intra_table_parallel, 4)
    }
  } finally { scope.stop() }
})

async function renderSavedReport(view, report, compactPartitionRecords = false) {
  const { descriptor } = parse(readFileSync(new URL(`../src/views/${view}.vue`, import.meta.url), 'utf8'))
  const nodes = descendants(baseParse(descriptor.template.content))
  const panel = nodes.find(node => node.tag === 'PartitionPreflightPanel')
  const warnings = nodes.find(node => node.tag === 'a-tab-pane' && node.loc.source.includes('<MigrationWarningsTable'))
  const render = new Function('Vue', compile(panel.loc.source + warnings.loc.source, { mode: 'function', prefixIdentifiers: true }).code)(Vue)
  const warningSummary = migrationReportUtils.summarizeMigrationWarnings(report)
  const app = Vue.createSSRApp({ render: () => render({ report, warningSummary, compactPartitionRecords, jobID: 'saved-job' }, []) })
  const tables = []
  registerShells(app, { tables })
  app.component('PartitionPreflightPanel', partitionPanel)
  app.component('MigrationWarningsTable', { props: ['summary'], setup: props => () => Vue.h('div', '迁移告警 ' + props.summary.detailCount) })
  return { html: await renderToString(app), tables }
}

function renderTableReport(overrides) {
  const { partition_preflight } = partitionPreflightResponse(overrides).data
  return renderSavedReport('MigrationReportPanel', { partition_migration: partition_preflight }, true)
}

test('GBase 8a reports surface integer skips by table and partition, separately from failures', async () => {
  const affected = {
    source_table: 'Orders', target_table: 'orders', status: 'incomplete', committed_rows: 3,
    skipped_rows: 2, skipped_by_partition: { P1: 2 }, source_rows: { P1: 5 }, target_rows: { P1: 3 },
    plan: { mapping: [{ source_name: 'P1', target_name: 'P1' }], statements: [] },
    skipped_samples: [{ table: 'Orders', partition: 'P1', row: 4, key: { ID: '<key>' }, values: { A: '18446744073709551615', B: '2147483648' } }],
  }
  const plan = partitionPreflightResponse({ target_type: 'gbase8a', tables: [
    { source_table: 'Clean', target_table: 'clean', status: 'succeeded', source_rows: { '': 8 }, target_rows: { '': 8 }, baseline: { '': 0 } }, affected,
  ] }).data.partition_preflight
  for (const view of ['MigrationReportPanel', 'DataMigrationJobDetailView']) {
    const render = () => renderSavedReport(view, { partition_migration: plan }, view === 'MigrationReportPanel')
    const { html, tables } = await render()
    assert.equal(tables[0].data[0].source_table, 'Orders')
    assert.equal(tables[1].data[0].skippedRows, 2)
    assert.equal(tables[1].data[0].addedRows, 3)
    if (view === 'MigrationReportPanel') assert.match(html, /分区表 1/)
    for (const text of ['数据不完整', '已确认提交 3 行', '已跳过 2 行', '下载越界行明细', 'NDJSON', '查看越界示例', '分区 P1', '读取序号 4', '&lt;key&gt;', '18446744073709551615', '2147483648']) {
      assert.ok(html.includes(text), view + ' ' + text)
    }
    assert.doesNotMatch(html, /核验失败 1|预检异常|未记录具体原因|<key>/)
    affected.skip_details_incomplete = true
    const partial = await render()
    assert.match(partial.html, /下载已保存明细/)
    assert.match(partial.html, /部分越界行明细未保存/)
    delete affected.skip_details_incomplete
  }
  const failed = await renderTableReport({ target_type: 'gbase8a', tables: [{ ...affected, status: 'failed', error: '核对异常' }] })
  assert.match(failed.html, /核验失败/)
  assert.doesNotMatch(failed.html, /数据不完整/)
  const ordinary = await renderTableReport({ target_type: 'gbase8a', tables: [{
    source_table: 'Orders', target_table: 'orders', status: 'incomplete', committed_rows: 3,
    skipped_rows: 2, skipped_by_partition: { '': 2 }, source_rows: { '': 5 }, target_rows: { '': 3 },
  }] })
  assert.match(ordinary.html, /普通表/)
  assert.doesNotMatch(ordinary.html, /分区方式未记录|分区表 1|查看越界示例/)
  const clean = await renderTableReport({ target_type: 'gbase8a', tables: [plan.tables[0]] })
  assert.doesNotMatch(clean.html, /越界|NDJSON|数据不完整|分区表 1/)
})

test('skipped rows download uses authenticated API and preserves NDJSON bytes, including oversized integer strings', async () => {
  const ndjson = new Blob(['{"row":4,"values":{"A":"18446744073709551615"}}\n{"row":7,"values":{"B":"2147483648"}}\n'])
  const downloads = []
  const api = { get: async (url, options) => {
    assert.equal(url, '/migration/data-migrate/job%2B1/skipped-rows')
    assert.equal(options.responseType, 'blob')
    return { data: ndjson }
  } }
  const source = readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8')
  const { downloadMigrationSkippedRows } = load(source, id => id === './index' ? { default: api } : { isAxiosError: () => true }, {
    URL: { createObjectURL(blob) { assert.equal(blob, ndjson); return 'blob:skipped' }, revokeObjectURL() {} },
    document: { createElement: () => ({ click() { downloads.push(this.download) } }) },
    window: { setTimeout: callback => callback() }, Response,
  })
  await downloadMigrationSkippedRows('job+1')
  assert.deepEqual(downloads, ['migration-job+1-skipped-rows.ndjson'])
  api.get = async () => { throw { response: { data: new Blob(['{"error":"明细文件已清理"}']) } } }
  await assert.rejects(downloadMigrationSkippedRows('job+1'), /明细文件已清理/)
  assert.equal(downloads.length, 1)
})

test('only the table migration footer hides a clean ordinary-only report', async () => {
  const compactReports = [...pageNodes, ...batchNodes].filter(node => node.tag === 'MigrationReportPanel' &&
    node.props.some(prop => prop.name === 'compact-partition-records'))
  assert.deepEqual(compactReports.map(node => node.props.find(prop => prop.name === 'ref')?.value.content), ['dataReportPanel'])

  const report = { partition_migration: partitionPreflightResponse({
    source_type: 'oracle', target_type: 'gaussdb',
    tables: Array.from({ length: 2482 }, (_, i) => ({ source_table: `T${i}`, target_table: `t${i}`, status: 'ordinary' })),
  }).data.partition_preflight }
  const footer = await renderSavedReport('MigrationReportPanel', report, true)
  assert.equal(footer.tables.length, 0)
  assert.doesNotMatch(footer.html, /<section|<button|导出|核验记录/)
  const detail = await renderSavedReport('DataMigrationJobDetailView', report)
  assert.equal(detail.tables[0].data.length, 2482)
  assert.match(detail.html, /导出预检记录/)
  assert.match(detail.html, /T2481/)
})

test('normal partitions and warnings without partitions show a collapsed count without mounting details', async () => {
  const ordinary = { source_table: 'Products', target_table: 'products', status: 'ordinary' }
  const partition = { source_table: 'Orders', target_table: 'orders', status: 'succeeded', source: { method: 'RANGE' } }
  const issues = [
    { object: { kind: 'table', name: 'Products' }, severity: 'warning', reason: '列类型已调整' },
    { object: { kind: 'constraint', name: 'CHECK' }, severity: 'warning', reason: '无法读取源端约束' },
  ]
  for (const [result, count] of [
    [{ tables: [ordinary, partition] }, /分区表\s*1/],
    [{ tables: [{ ...partition, source: undefined, target_rows: { P1: 0 } }] }, /分区表\s*1/],
    [{ tables: [ordinary], issues }, /告警\s*2/],
  ]) {
    const { html, tables } = await renderTableReport(result)
    assert.match(html, /aria-expanded="false"/)
    assert.match(html, count)
    assert.equal(tables.length, 0)
  }
})

test('late table failures open on the first page without reordering the saved report', async () => {
  const ordinary = Array.from({ length: 12 }, (_, i) => ({ source_table: `T${i}`, target_table: `t${i}`, status: 'ordinary' }))
  for (const problem of [
    { status: 'blocked' },
    { status: 'failed', source: { method: 'RANGE' }, error: 'row count mismatch' },
    { status: 'incomplete', source: { method: 'LIST' } },
    { status: 'ordinary', error: 'cannot read partition catalog' },
  ]) {
    const rows = [...ordinary, { source_table: 'Orders', target_table: 'orders', ...problem }]
    const original = structuredClone(rows)
    const { html, tables } = await renderTableReport({ tables: rows })
    assert.match(html, /aria-expanded="true"/)
    assert.equal(tables[0].data[0].source_table, 'Orders')
    if (problem.error) assert.ok(html.includes(problem.error))
    assert.deepEqual(rows, original)
  }
})

test('preflight failures without a partition or table plan still expose the reason', async () => {
  for (const [result, reason] of [
    [{ fatal_error: 'partition metadata unavailable' }, /partition metadata unavailable/],
    [{ ready: false, can_start: false }, /阻止|预检未通过/],
    [{ target_type: 'mysql', tables: null, issues: [
      { object: { kind: 'view', name: 'Sales' }, severity: 'error', reason: '目标缺少依赖对象 Orders' },
    ] }, /目标缺少依赖对象 Orders/],
  ]) {
    const { html } = await renderTableReport(result)
    assert.match(html, /aria-expanded="true"/)
    assert.match(html, reason)
  }
})

test('long partition issue lists lead with a blocker and keep every warning, definition and table count', async () => {
  const issues = Array.from({ length: 350 }, (_, index) => ({
    object: { kind: 'view', name: 'View_' + index }, severity: 'warning', reason: '告警内容' + index,
  }))
  issues.push({ object: { kind: 'view', name: 'BlockedView' }, severity: 'error', reason: '依赖对象缺失', definition: 'CREATE VIEW BlockedView' })
  issues.push({ object: { kind: 'table', name: 'Orders' }, severity: 'warning', reason: '检查触发器账号' })
  const { html } = await renderPanel({
    ready: false, can_start: true, source_type: 'mysql', target_type: 'mysql', issues,
    tables: [{ source_table: 'Orders', target_table: 'orders', status: 'ready', append_baseline: 41, committed_rows: 57 }],
  }, true)
  assert.match(html, /<details class="partition-alerts"[^>]*><summary>[^<]*351 项/)
  assert.match(html, /阻止 1/)
  assert.match(html, /告警 350/)
  assert.ok(html.indexOf('依赖对象缺失') < html.indexOf('告警内容0'))
  for (const text of ['CREATE VIEW BlockedView', '告警内容0', '告警内容349', '检查触发器账号', '追加前 41 行', '已确认提交 57 行']) assert.ok(html.includes(text))
  assert.equal(issues[0].object.name, 'View_0')
})

test('incomplete partition metadata never falls back to an ordinary table explanation', async () => {
  const { html } = await renderTableReport({
    tables: [
      { source_table: 'Invoices', status: 'incomplete', target_rows: { p1: 0 } },
      { source_table: 'Orders', status: 'ready', source: { unsupported: '源库缺少分区边界目录' } },
    ],
  })
  assert.match(html, /aria-expanded="true"/)
  assert.match(html, /分区表\s*2/)
  assert.match(html, /分区方式未记录/)
  assert.match(html, /源库缺少分区边界目录/)
  assert.doesNotMatch(html, /普通表/)
})

test('a table issue with no status change takes priority over ordinary rows and warnings', async () => {
  const { html, tables } = await renderTableReport({
    tables: ['Customers', 'Products', 'Orders'].map(name => ({ source_table: name, target_table: name, status: 'ordinary' })),
    issues: [
      { object: { kind: 'table', name: 'Products' }, severity: 'warning', reason: '列类型已调整' },
      { object: { kind: 'table', name: 'Orders' }, severity: 'error', reason: 'pq: length rejected' },
    ],
  })
  assert.match(html, /aria-expanded="true"/)
  assert.match(html, /pq: length rejected/)
  assert.match(html, /列类型已调整/)
  assert.deepEqual(Array.from(tables[0].data, row => row.source_table), ['Orders', 'Products', 'Customers'])
})

test('ordinary-only SQL Server to MySQL preflight and warnings remain visible in both saved reports', async () => {
  const saved = partitionPreflightResponse({
    source_type: 'sqlserver', target_type: 'mysql',
    tables: [{ source_table: 'Orders', target_table: 'orders', status: 'ordinary' }],
    issues: [
      { object: { kind: 'table', name: 'Orders' }, severity: 'warning', reason: '已跳过 CHECK 约束 ck_price', definition: 'CHECK ([price] > 0)' },
      { object: { kind: 'constraint', name: 'CHECK' }, severity: 'warning', reason: '无法读取源端 CHECK 约束' },
    ],
  }).data.partition_preflight
  const report = { partition_migration: saved, warnings: [{ table: 'Orders', column: 'ck_price', reason: '已跳过 CHECK 约束 ck_price', count: 1 }] }
  for (const view of ['MigrationReportPanel', 'DataMigrationJobDetailView']) {
    const { html } = await renderSavedReport(view, report)
    for (const text of ['SQL Server → MySQL 迁移预检与核验记录', '普通表和分区表', '导出预检记录', 'Orders', '已跳过 CHECK 约束 ck_price', '查看源端定义', 'CHECK ([price] &gt; 0)', '无法读取源端 CHECK 约束', '迁移告警 1']) {
      assert.ok(html.includes(text), view + ' ' + text)
    }
    assert.doesNotMatch(html, /分区迁移记录|分区兼容性检查结果|开始迁移时会再次自动预检/)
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

test('batch distinguishes SQL Server streaming tasks from mixed, schema-only and unsupported rows', async () => {
  const scope = Vue.effectScope()
  try {
    const page = scope.run(() => load(batchDescriptor.scriptSetup.content + '\nexport { validateResult, options, onlySQLServerMySQLRows, sqlServerMySQLRows, onlyMySQLNativeRows }', id => {
      if (id === 'vue') return { ...Vue, onUnmounted() {} }
      if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
      if (id === '@/utils/migrationOptions') return { defaultBatchOwnerOptions: () => ({ change_owner: true }) }
      return {}
    }))
    const pair = { supported: true, src_db_type: 'sqlserver', dst_db_type: 'mysql' }
    const other = { supported: true, src_db_type: 'mysql', dst_db_type: 'dameng' }
    page.validateResult.value = { rows: [pair, { ...other, supported: false }] }
    Object.assign(page.options, { migrate_content: 'data_only', validate_data: true })
    const pure = await renderCopyOptions(batchNodes, page)
    assert.match(pure, /每批行数<\/label>/)
    assert.match(pure, /表内写入并发数/)
    assert.match(pure, /按新增行数校验/)
    assert.match(pure, /包括目标表原有数据/)
    assert.match(pure, /暂停源库和目标库的业务写入/)
    page.validateResult.value = { rows: [pair, other, { ...pair, supported: false }] }
    page.options.validate_data = false
    const mixed = await renderCopyOptions(batchNodes, page)
    assert.match(mixed, /表内并发 intraTableParallel/)
    assert.match(mixed, /1 个 SQL Server → MySQL 任务/)
    assert.match(mixed, /表内并发数控制同时写入的批次数/)
    assert.doesNotMatch(mixed, /原有数据/)
    page.options.migrate_content = 'schema_only'
    assert.doesNotMatch(await renderCopyOptions(batchNodes, page), /SQL Server → MySQL/)
    page.options.migrate_content = 'both'
    page.validateResult.value = { rows: [other, { ...pair, supported: false }] }
    assert.doesNotMatch(await renderCopyOptions(batchNodes, page), /SQL Server → MySQL|表内写入并发数/)
  } finally { scope.stop() }
})

test('PG to XuGu batch resolves cursor and schema options per direction', async () => {
  const scope = Vue.effectScope()
  const requests = []
  try {
    const page = scope.run(() => load(batchDescriptor.scriptSetup.content + '\nexport { validateResult, selectedFile, options, onlyPGXuguRows, handleStart }', id => {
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
  const panel = load(panelDescriptor.scriptSetup.content + '\nexport { mappingRows, plannedSQL };', panelImport, { defineProps: () => ({}) })
  const table = {
    plan: { mapping: [{ source_schema: 'Source', source_name: 'P', target_name: '2', target_ordinal: 2 }], statements: [{ SQL: 'CREATE PARTITION FUNCTION ...' }] },
    source_rows: { 'Source.P': 4 }, target_rows: { '2': 9 }, baseline: { '2': 5 },
  }
  const rows = panel.mappingRows(table)
  assert.equal(rows[0].sourceRows, 4)
  assert.equal(rows[0].baselineRows, 5)
  assert.equal(rows[0].addedRows, 4)
  assert.equal(rows[0].target, '原生分区 2')
  assert.equal(migrationReportUtils.partitionStatusLabel({ status: 'blocked' }), '已阻止')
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

test('partition preflight copies each source definition and only the visible target SQL', async () => {
  const copied = [], buttons = []
  const panel = load(panelSource, id => id === '@/components/SqlCopyButton.vue'
    ? { default: createSqlCopyButton({ copyText: text => copied.push(text) }) }
    : panelImport(id)).default
  const definition = '  CHECK (id > 0)  '
  const source = 'SELECT id\nFROM orders'
  const create = 'CREATE TABLE orders(id INT) PARTITION BY RANGE(id) INTERVAL(10)'
  const result = partitionPreflightResponse({
    issues: [
      { severity: 'error', object: { kind: 'view', name: 'v' }, definition: source },
      { severity: 'warning', object: { kind: 'table', name: 'orders' }, definition },
    ],
    tables: [{ source_table: 'orders', target_table: 'orders', plan: {
      interval_materialization: { seeds: [] },
      statements: [{ SQL: create }, { SQL: 'ALTER TABLE orders /* DBGOLD_INTERVAL_MATERIALIZE private */' }],
    } }],
  }).data.partition_preflight
  const app = Vue.createSSRApp(panel, { result, readonly: true })
  registerShells(app, { buttons })
  const html = await renderToString(app)
  assert.doesNotMatch(html, /DBGOLD_INTERVAL_MATERIALIZE/)
  const actions = buttons.filter(b => b.label.startsWith('复制'))
  assert.deepEqual(actions.map(b => b.label), ['复制源端定义', '复制源端定义', '复制建表 SQL'])
  for (const action of actions) await action.click({ stopPropagation() {} })
  assert.deepEqual(copied, [source, definition, create])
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
  const panel = load(panelDescriptor.scriptSetup.content + '\nexport { download };', panelImport, {
    defineProps: () => ({ result, readonly: true }),
    URL: { createObjectURL: value => { blob = value; return 'blob:partition-record' }, revokeObjectURL: () => { revoked = true } },
    document: { createElement: () => ({ click: () => { clicked = true } }) },
  })
  panel.download()
  assert.equal(clicked && revoked, true)
  assert.deepEqual(JSON.parse(await blob.text()), result)
})

test('MySQL native previews stay separate from launch and retain the selected table, view or object scope', async () => {
  const scope = Vue.effectScope()
  try {
    const manual = partitionPreflightResponse({
      source_type: 'mysql', target_type: 'mysql', tables: [{
        source_table: 'Orders', target_table: 'Orders', status: 'ordinary', read_strategy: 'stream',
        append_baseline: 15, committed_rows: 7, trigger_definers: ['audit: app@localhost'],
      }],
    })
    const { p, starts, checks } = scope.run(() => page(manual))
    p.connections.value[1].db_type = 'mysql'
    Object.assign(p.dataMigrate, { content: 'data_only', mode: 'include', filter: 'Orders', dstSchema: 'app' })
    await Vue.nextTick()
    const buttons = []
    await renderPage(p, { buttons })
    await buttons.find(button => button.label.trim() === '运行预检').click()
    const html = await renderPage(p)
    for (const text of ['MySQL → MySQL 迁移预检', '预检通过', 'Orders', '单次扫描', '追加前 15 行', '触发器 DEFINER audit: app@localhost']) assert.match(html, new RegExp(text))
    assert.doesNotMatch(html, /已确认提交/)
    const saved = await renderPanel(manual.data.partition_preflight, true)
    assert.match(saved.html, /已确认提交 7 行/)
    await p.startDataMigration()
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 1)
    assert.equal(checks[0].mysql_read_strategy, 'stream')
    assert.equal(JSON.stringify(starts[0]), JSON.stringify(checks[0]))
    Object.assign(p.viewMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'source', dstSchema: 'app', selected: ['ViewSales'] })
    Object.assign(p.objMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'source', dstSchema: 'app', selected: ['Orders'], objects: ['indexes'] })
    await Vue.nextTick()
    await p.runPGCheck('views')
    await p.runPGCheck('objects')
    assert.equal(checks.length, 3)
    assert.deepEqual(Array.from(checks[1].view_names), ['ViewSales'])
    assert.equal(checks[1].lower_case_names, false)
    assert.deepEqual(Array.from(checks[2].table_names), ['Orders'])
    assert.deepEqual(Array.from(checks[2].migrate_objects), ['indexes'])
    assert.equal(checks[2].lower_case_names, false)
    assert.equal(starts.length, 1)
  } finally { scope.stop() }
})

test('native MySQL mixed Excel rows have independent protection and read options', async () => {
  const scope = Vue.effectScope()
  try {
    const page = scope.run(() => load(batchDescriptor.scriptSetup.content + '\nexport { validateResult, selectedFile, options, onlyMySQLNativeRows }', id => {
      if (id === 'vue') return { ...Vue, onUnmounted() {} }
      if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
      if (id === '@/utils/migrationOptions') return { defaultBatchOwnerOptions: () => ({ change_owner: true }) }
      return {}
    }))
    page.selectedFile.value = { name: 'pairs.xlsx' }
    const native = { supported: true, src_db_type: 'mysql', dst_db_type: 'mysql' }
    page.validateResult.value = { rows: [native, { ...native, dst_db_type: 'dameng' }] }
    assert.equal(page.onlyMySQLNativeRows.value, false)
    page.options.overwrite_existing = true
    assert.equal(page.options.lower_case_names, true)
    assert.equal(page.options.mysql_native_lower_case_names, false)
    assert.equal(page.options.mysql_native_overwrite_existing, false)
    assert.equal(page.options.mysql_read_strategy, 'stream')
    const sent = []
    const api = load(readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8'), () => ({ default: { post: (_, fd) => sent.push(fd) } }))
    page.options.mysql_native_overwrite_existing = true
    page.options.mysql_read_strategy = 'offset'
    api.startBatch(new Blob(), [], page.options)
    assert.equal(sent[0].get('mysql_native_overwrite_existing'), 'true')
    assert.equal(sent[0].get('mysql_native_lower_case_names'), 'false')
    assert.equal(sent[0].get('mysql_read_strategy'), 'offset')
    page.options.migrate_content = 'data_only'
    await Vue.nextTick()
    assert.equal(page.options.mysql_native_overwrite_existing, false)
    page.options.migrate_content = 'schema_only'
    api.startBatch(new Blob(), [], page.options)
    assert.equal(sent[1].has('mysql_read_strategy'), false)
    page.options.migrate_content = 'both'
    assert.equal(page.options.mysql_read_strategy, 'stream')
    page.options.mysql_native_overwrite_existing = true
    page.selectedFile.value = { name: 'replacement.xlsx' }
    assert.equal(page.options.mysql_native_overwrite_existing, false)
  } finally { scope.stop() }
})

test('native MySQL view failures show the reason even when there is no table plan', async () => {
  const { html } = await renderPanel({
    source_type: 'mysql', target_type: 'mysql', ready: false, can_start: true, tables: null,
    issues: [{ object: { kind: 'view', name: 'V' }, severity: 'error', reason: '目标缺少依赖对象 Orders', definition: 'select id from Orders' }],
  })
  assert.match(html, /部分视图未通过预检/)
  assert.match(html, /视图 V · 目标缺少依赖对象 Orders/)
  assert.match(html, /select id from Orders/)
  assert.doesNotMatch(html, /逻辑表 0/)
})

test('Oracle character length failures are visible in the saved preflight for ordinary tables', async () => {
  const result = partitionPreflightResponse({
    source_type: 'oracle', target_type: 'gaussdb', ready: false, can_start: false,
    tables: [{
      source_table: 'orders', target_table: 'orders', status: 'blocked',
      error: '表 orders 列 label 原长度 5，放大 4 倍后目标类型 varchar(20) 检查失败: pq: length rejected',
    }],
  }).data.partition_preflight
  const { html } = await renderPanel(result, true)
  assert.match(html, /Oracle → GaussDB 迁移预检与核验记录/)
  assert.match(html, /导出预检记录/)
  assert.match(html, /varchar\(20\).*pq: length rejected/)
  assert.doesNotMatch(html, /再次自动预检/)
})

test('GBase 8a previews and saved reports identify the native source and blocked views', async () => {
  for (const [source, label] of [['oracle', 'Oracle'], ['postgres', 'PostgreSQL']]) {
    const result = partitionPreflightResponse({
      source_type: source, target_type: 'gbase8a', ready: false, can_start: false, tables: [],
      issues: [{ object: { kind: 'view', name: 'v_orders' }, severity: 'error', reason: '无法等价转换' }],
    }).data.partition_preflight
    const { html } = await renderPanel(result)
    assert.ok(html.includes(`${label} → GBase 8a 迁移预检`))
    assert.match(html, /阻止视图 1/)
    assert.match(html, /视图 v_orders/)
    assert.doesNotMatch(html, /MySQL|SQL Server/)
    const saved = await renderPanel(result, true)
    assert.ok(saved.html.includes(`${label} → GBase 8a 迁移预检与核验记录`))
  }
})

test('GBase 8a preflight and saved report distinguish table warnings and routine-only requests', async () => {
  const result = partitionPreflightResponse({
    source_type: 'mysql', target_type: 'gbase8a',
    tables: [{ source_table: 'orders', target_table: 'orders', status: 'succeeded', committed_rows: 7, append_baseline: 2 }],
    issues: [{ object: { kind: 'table', name: 'orders' }, severity: 'warning', reason: '自增属性已降级' }],
  }).data.partition_preflight
  const { html } = await renderPanel(result, true)
  for (const text of ['MySQL → GBase 8a 迁移预检与核验记录', '自增属性已降级', '追加前 2 行', '已确认提交 7 行']) assert.ok(html.includes(text), text)
  const routines = await renderPanel({ ...result, ready: false, can_start: false, tables: [],
    issues: [{ object: { kind: 'procedure', name: 'calculate' }, severity: 'error', reason: '缺少依赖' }],
  })
  assert.match(routines.html, /存储过程 calculate/)
  assert.match(routines.html, /阻止例程 1/)
  assert.doesNotMatch(routines.html, /逻辑表|阻止视图|SQL Server/)
})
