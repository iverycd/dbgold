import assert from 'node:assert/strict'
import { autoRepairUtils } from './helpers/auto-repairs.mjs'
import { failureGroupUtils, loadMigrationReportExport, migrationDataIssueUtils, migrationReportUtils } from './helpers/migration-report.mjs'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'
import { compile } from '@vue/compiler-dom'
import { renderToString } from '@vue/server-renderer'
import Arco from '@arco-design/web-vue'
import { createCompatibilityPanel } from './helpers/compatibility-functions.mjs'
import { MigrationOriginalError } from './helpers/migration-original-error.mjs'

const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationReportPanel.vue', import.meta.url), 'utf8'))
const script = ts.transpileModule(`${descriptor.scriptSetup.content}
export {
  report, loading, fetchError, noReport, timingJob, jobStatus, timingLoading, timingUnavailable, failedCount, tableRows, overviewRows, rowEntries, rowIssueCount, rowSummary,
  showRowDifference, rowPanel, savedPGPreflight, preflightActiveKeys, preparationFailures, exportReport, activeTab, warningSummary,
  exporting, repairSummary, updateRepairSummary, goToRepair, repairPanel, hasInlineDetails,
  failureCategory, failureRequest, originalFailures, showOriginalFailures,
};`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText
const renderCode = compile(descriptor.template.content, { mode: 'function', prefixIdentifiers: true }).code

function failureComponent(name, props, fields) {
  const { descriptor } = parse(readFileSync(new URL('../src/components/' + name + '.vue', import.meta.url), 'utf8'))
  const source = ts.transpileModule(descriptor.scriptSetup.content + '\nexport { ' + fields + ' }', {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
  const code = compile(descriptor.template.content, { mode: 'function', prefixIdentifiers: true }).code
  return (copied, capture) => ({
    name, props,
    setup(values, { emit }) {
      const context = {
        exports: {}, defineProps: () => values, defineEmits: () => emit,
        setTimeout() {}, clearTimeout() {},
        require(id) {
          if (id === 'vue') return { ...Vue, onMounted() {}, onUnmounted() {} }
          if (id === '@/utils/migrationReport') return migrationReportUtils
          if (id === '@/utils/migrationFailureGroups') return failureGroupUtils
          if (id === '@/utils/clipboard') return { copyText: async value => copied.push(value) }
          throw new Error('Unexpected import ' + id)
        },
      }
      vm.runInNewContext(source, context)
      capture?.(context.exports)
      return context.exports
    },
    render: vm.runInNewContext('(function() { ' + code + ' })()', { Vue }),
  })
}
const failureDetail = failureComponent('MigrationFailureDetail', ['entry', 'inline', 'repairable'], 'panel, item, emit, feedback, copyDDL, copyReportText')
const failureList = failureComponent('MigrationFailureList', ['entries', 'views', 'initialCategory'],
  'browser, list, narrow, inline, selected, categories, category, query, grouped, currentGroup, result, total, pageSize, page, shownGroups, shownRecords, changePage, changeView, showGroup, showDetail, closeDetail, repair')

function harness(props = { jobID: 'job-manual-ddl' }, api = {}) {
  const copied = [], downloads = [], clicks = [], tabStates = [], repairInstances = []
  const context = {
    exports: {}, Blob, Vue,
    defineProps: () => props,
    defineEmits: () => () => {}, defineExpose() {},
    URL: { createObjectURL(blob) { downloads.push(blob); return 'blob:report' }, revokeObjectURL() {} },
    document: { createElement: () => ({ click() {} }) },
    require: id => {
      if (id === 'vue') return { ...Vue, onMounted() {}, onUnmounted() {} }
      if (id === '@/api/migration') return api
      if (id === '@/utils/autoRepairs') return autoRepairUtils
      if (id === '@/utils/migrationDataIssues') return migrationDataIssueUtils
      if (id === '@/utils/migrationReport') return migrationReportUtils
      if (id === '@/utils/migrationReportExport') return loadMigrationReportExport(context)
      if (id === '@/utils/clipboard') return { copyText: async value => copied.push(value) }
      if (id === '@arco-design/web-vue') return { Message: { success() {}, error: msg => assert.fail(msg) } }
      throw new Error(`Unexpected import ${id}`)
    },
  }
  vm.runInNewContext(script, context)
  const p = context.exports
  const render = vm.runInNewContext(`(function() { ${renderCode} })()`, { Vue })
  const app = Vue.createSSRApp({ setup: () => ({ ...migrationReportUtils, ...p, jobID: 'job-manual-ddl' }), render })
  const passthrough = { setup: (_, { slots }) => () => Vue.h('div', slots.default?.()) }
  for (const name of ['a-alert', 'a-tag', 'a-empty', 'a-badge', 'a-collapse', 'a-collapse-item', 'MigrationReportExportButton', 'a-spin', 'MigrationTimingSummary', 'MongoMigrationPanel', 'MigrationWarningsTable', 'DamengNativePreflightPanel', 'PartitionPreflightPanel', 'OracleMySQLAutoIncrementPanel', 'a-table-column', 'PGPreflightPanel', 'AutoRepairPanel', 'DataValidationPanel', 'MigrationRowCountPanel']) app.component(name, passthrough)
  app.component('a-tabs', {
    props: ['activeKey', 'lazyLoad', 'destroyOnHide'],
    setup: (props, { slots }) => () => {
      const panes = slots.default()
      tabStates.push({ ...props, keys: panes.filter(pane => pane.type !== Vue.Comment).map(pane => pane.key), panes })
      return Vue.h(Arco.Tabs, props, { default: () => panes })
    },
  })
  app.component('a-tab-pane', Arco.TabPane)
  let list
  app.component('a-input', passthrough)
  app.component('icon-search', passthrough)
  app.component('MigrationFailureList', failureList(copied, value => { list = value }))
  app.component('MigrationFailureDetail', failureDetail(copied))
  app.component('a-pagination', Arco.Pagination)
  app.component('MigrationOriginalError', MigrationOriginalError)
  app.component('CompatibilityFunctionsPanel', createCompatibilityPanel(copied))
  app.component('a-space', passthrough)
  app.component('MigrationRepairPanel', { props: ['jobID'], setup: (props, { slots }) => {
    repairInstances.push(props.jobID)
    return () => Vue.h('div', ['修复操作面板', slots['empty-action']?.()])
  } })
  app.component('a-button', {
    setup: (_, { slots, attrs }) => () => {
      const children = slots.default?.() ?? []
      const label = children.map(v => typeof v.children === 'string' ? v.children : '').join('')
      clicks.push({ label, handler: attrs.onClick })
      return Vue.h('button', children)
    },
  })
  app.component('a-table', {
    props: ['data', 'expandable'],
    setup: (props, { slots }) => () => Vue.h('div', (props.data ?? []).flatMap(record => {
      if (!slots['expand-row']) return []
      assert.equal(props.expandable.icon(null, record), record.autoIncrementItems.length || (record.isCompatibility && record.items.length) ? undefined : null)
      return (record.isCompatibility || record.failed > 0) ? slots['expand-row']({ record }) : []
    })),
  })
  function detail(index = 0) {
    const entry = p.originalFailures.value[index]
    const detailApp = Vue.createSSRApp(failureDetail(copied), { entry, inline: true, repairable: !!entry.item.repairKind })
    for (const name of ['a-alert', 'a-button', 'MigrationOriginalError']) detailApp.component(name, app.component(name))
    return renderToString(detailApp)
  }
  return { p, app, copied, downloads, clicks, tabStates, repairInstances, detail, get list() { return list } }
}

function report(item, category = 'tables') {
  const empty = () => ({ total: 0, success: 0, failed: 0, items: [] })
  const result = {
    tables: empty(),
    data: empty(), primaryKeys: empty(), views: empty(), indexes: empty(), constraints: empty(),
    sequences: empty(), comments: empty(), triggers: empty(), rowCounts: [],
  }
  result[category] = { total: 1, success: 0, failed: 1, items: [item] }
  return result
}

function paginatedReport(count) {
  const items = Array.from({ length: count }, (_, index) => ({
    name: `Orders_${index}`, ddl: `CREATE TABLE Orders_${index} (id INT)`, error: `failure_${index}`,
  }))
  const result = report(items[0])
  result.tables = { total: count, success: 0, failed: count, items }
  return result
}

test('the report header uses job status and preserves a blocking reason even without object failures', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    h.p.timingJob.value = { status: 'failed', summary: '未找到匹配的表' }
    h.p.noReport.value = true
    assert.match(await renderToString(h.app), /未找到匹配的表[^]*预估传输量\s*<strong>—<\/strong>/)
    h.p.noReport.value = false
    h.p.report.value = paginatedReport(0)
    assert.match(await renderToString(h.app), /迁移失败[^]*未找到匹配的表/)
    h.p.timingJob.value = { status: 'done', outcome: 'warning' }
    assert.match(await renderToString(h.app), /已完成（有警告）/)
  } finally { scope.stop() }
})

test('the report shows committed bytes next to the table count only after the task finishes', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, app } = scope.run(harness)
    p.report.value = paginatedReport(0)
    p.timingJob.value = { status: 'running' }
    assert.doesNotMatch(await renderToString(app), /预估传输量/)
    p.timingJob.value = { status: 'failed', estimated_transfer_bytes: 12_680_000_000 }
    assert.match(await renderToString(app), /迁移表数[^]*预估传输量<\/span>\s*<strong>12\.68 GB<\/strong>[^]*原始失败/)
    p.timingJob.value = { status: 'cancelled', estimated_transfer_bytes: 0 }
    assert.match(await renderToString(app), /预估传输量<\/span>\s*<strong>0 B<\/strong>/)
  } finally { scope.stop() }
})

test('both failure links open original report errors when repair attention is zero', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const r = report({ name: 'Orders', stage: 'metadata', ddl: 'CREATE TABLE Orders', error: 'first line\nsecond line' })
    r.data = report({ name: 'Payments', ddl: '', error: '   ' }).tables
    h.p.report.value = r
    h.p.updateRepairSummary({ jobID: 'job-manual-ddl', state: 'ready', repaired: 0, attention: 0 })
    const overview = await renderToString(h.app)
    assert.match(overview, /原始报告记录失败 2 项，[^]*当前无待处理对象/)
    assert.doesNotMatch(overview, /CREATE TABLE Orders/)
    assert.match(await h.detail(), /原始报错[^]*first line\nsecond line/)
    await h.clicks.find(button => button.label === '复制报错').handler()
    assert.deepEqual(h.copied, ['first line\nsecond line'])
    for (const label of ['查看失败原因', '查看原始失败原因']) {
      await h.clicks.find(button => button.label === label).handler()
      assert.equal(h.p.activeTab.value, 'failures')
      const html = await renderToString(h.app)
      assert.match(html, /按错误原因/)
      assert.match(html, /元数据读取失败/)
      assert.doesNotMatch(html, /CREATE TABLE Orders/)
      assert.match(await h.detail(), /first line\nsecond line[^]*CREATE TABLE Orders/)
      assert.match(await h.detail(1), /未保存该对象的错误原文/)
    }
    h.p.report.value.tables.failed = 2
    h.p.showOriginalFailures()
    assert.match(await renderToString(h.app), /表：另有 1 项未保存错误明细，请查看任务执行日志/)
  } finally { scope.stop() }
})

test('copy failures show confirmed commits in details without editing copied errors', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const error = '表 Orders 第 3 页写入失败: numeric field overflow'
    h.p.report.value = report({ name: 'Orders', error, failed_page: 3, committed_rows: 1742 }, 'data')
    const overview = await h.detail()
    assert.match(overview, /已确认提交 1742 行[^]*原始报错[^]*第 3 页写入失败/)
    assert.doesNotMatch(overview, /首个失败页/)
    await h.clicks.find(button => button.label === '复制报错').handler()
    assert.deepEqual(h.copied, [error])
    assert.equal(h.p.originalFailures.value[0].item.copyProgress, '已确认提交 1742 行')
  } finally { scope.stop() }
})

test('detail preserves migration context and copies multiline driver diagnostics verbatim', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const driver_error = { message: 'out of range\n  signed value', code: '1264', sql_state: '22003', detail: '<referenceweight>\n  decimal value', column: 'referenceweight', hint: 'increase scale' }
    h.p.report.value = report({ name: 'Orders', stage: 'execute', ddl: '', error: '迁移 Orders 建表失败', driver_error })
    const overview = await h.detail()
    assert.match(overview, /原始报错[^]*迁移 Orders 建表失败/)
    assert.match(overview, /数据库驱动异常[^]*out of range\n  signed value\n错误码：1264\nSQLSTATE：22003\n列：referenceweight\nDETAIL：&lt;referenceweight&gt;\n  decimal value\nHINT：increase scale/)
    await h.clicks.find(button => button.label === '复制驱动异常').handler()
    assert.deepEqual(h.copied, ['out of range\n  signed value\n错误码：1264\nSQLSTATE：22003\n列：referenceweight\nDETAIL：<referenceweight>\n  decimal value\nHINT：increase scale'])
    h.p.report.value = report({ name: 'Older', stage: 'preflight', ddl: '', error: '只能使用 INT' })
    const earlier = await h.detail()
    assert.match(earlier, /原始报错[^]*只能使用 INT/)
    assert.doesNotMatch(earlier, /数据库驱动异常/)
  } finally { scope.stop() }
})

test('original failures page ten at a time and switch to the newly loaded job', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'first' })
    const next = report({ name: 'NewJobTable', ddl: '', error: 'new job error' })
    const h = scope.run(() => harness(props, {
      getDataMigrationReport: async id => { assert.equal(id, 'second'); return { data: next } },
      getDataMigrationJob: async id => ({ data: { job_id: id } }),
    }))
    h.p.report.value = paginatedReport(11)
    h.p.showOriginalFailures()
    await renderToString(h.app)
    assert.equal(h.list.shownGroups.value.length, 10)
    h.list.changePage(2)
    assert.equal(h.list.shownGroups.value[0].entries[0].name, 'Orders_10')
    props.jobID = 'second'
    await Vue.nextTick()
    assert.equal(h.p.activeTab.value, 'overview')
    await new Promise(resolve => setImmediate(resolve))
    await h.p.showOriginalFailures()
    await renderToString(h.app)
    assert.equal(h.list.page.value, 1)
    assert.equal(h.list.shownGroups.value.length, 1)
    assert.equal(h.list.shownGroups.value[0].reason, 'new job error')
  } finally { scope.stop() }
})

test('history overview expands recorded errors and preserves missing historical errors and preparation errors', async () => {
  const source = readFileSync(new URL('../src/views/DataMigrationJobDetailView.vue', import.meta.url), 'utf8')
  const overviewTemplate = parse(source).descriptor.template.content.match(/<a-tab-pane key="overview"[\s\S]*?<\/a-tab-pane>/)[0]
  const render = vm.runInNewContext(`(function() { ${compile(overviewTemplate, { mode: 'function', prefixIdentifiers: true }).code} })()`, { Vue })
  const error = 'ERROR 1264 (22003): out of range\nDETAIL: <referenceweight>'
  const r = report({ name: 'mt_task_design', ddl: 'CREATE TABLE mt_task_design', stage: 'execute', error })
  r.data = report({ name: 'Orders', failed_page: 2, error: 'Oracle read failed' }, 'data').data
  r.tables.failed = 2
  r.preflight = { issues: [{ object: { kind: 'metadata', name: '读取目录' }, severity: 'error', reason: 'permission denied' }] }
  const categories = migrationReportUtils.reportCategories(r)
  const app = Vue.createSSRApp({
    setup: () => ({
      report: r, rowIssueCount: 0, overviewRows: migrationReportUtils.migrationOverviewRows(categories),
      preparationFailures: migrationReportUtils.pgMySQLPreparationFailures(r, categories),
      overviewRowHasDetails: migrationReportUtils.overviewRowHasDetails, focusRepair() {}, copy() {},
    }),
    render,
  })
  const passthrough = { setup: (_, { slots }) => () => Vue.h('div', slots.default?.()) }
  for (const name of ['a-tab-pane', 'a-alert', 'a-collapse', 'a-collapse-item', 'a-button', 'a-list-item', 'a-table-column', 'OracleMySQLAutoIncrementPanel', 'CompatibilityFunctionsPanel']) app.component(name, passthrough)
  app.component('a-list', { props: ['data'], setup: (props, { slots }) => () => props.data.flatMap(item => slots.item({ item })) })
  app.component('a-table', {
    props: ['data', 'expandable'],
    setup: (props, { slots }) => () => props.data.flatMap(record => props.expandable.icon(false, record) === undefined ? slots['expand-row']({ record }) : []),
  })
  app.component('MigrationOriginalError', MigrationOriginalError)
  const html = await renderToString(app)
  assert.match(html, /mt_task_design[^]*DDL 执行失败[^]*原始报错[^]*ERROR 1264 \(22003\): out of range\nDETAIL: &lt;referenceweight&gt;/)
  assert.match(html, /1 项未保存错误明细/)
  assert.match(html, /读取目录[^]*permission denied/)
  assert.match(html, /首个失败页 2 · 已确认提交 0 行[^]*Oracle read failed/)
})

function memoryRenderer() {
  const element = tag => ({ tag, children: [], addEventListener() {}, options: [], style: {}, offsetWidth: 0, offsetHeight: 0, offsetTop: 0, offsetLeft: 0 })
  const renderer = Vue.createRenderer({
    createElement: element, createText: text => ({ text }), createComment: text => ({ text }),
    setText: (node, text) => { node.text = text }, setElementText: (node, text) => { node.text = text },
    patchProp: (node, key, previous, value) => { node[key] = value },
    insert(node, parent, anchor) {
      if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1)
      node.parent = parent
      const index = parent.children.indexOf(anchor)
      parent.children.splice(index < 0 ? parent.children.length : index, 0, node)
    },
    remove: node => { node.parent?.children.splice(node.parent.children.indexOf(node), 1) },
    parentNode: node => node.parent,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1],
  })
  return { renderer, root: element('root') }
}

function componentInstances(vnode, name) {
  if (!vnode) return []
  const instance = vnode.component
  if (instance) return [
    ...(instance.type.name === name ? [instance] : []),
    ...componentInstances(instance.subTree, name),
  ]
  return Array.isArray(vnode.children) ? vnode.children.flatMap(child => componentInstances(child, name)) : []
}

test('list renders only a page of summaries and never all detail text or DDL', async () => {
  const scope = Vue.effectScope()
  try {
    for (const count of [0, 5, 6, 10, 11, 350, 2827]) {
      const h = scope.run(harness)
      h.p.report.value = paginatedReport(count)
      const html = await renderToString(h.app)
      assert.equal((html.match(/>查看对象<\/button>/g) || []).length, Math.min(count, 10))
      assert.equal(html.includes('class="arco-pagination '), count > 10)
      assert.equal(html.includes('每页条数'), count > 5)
      assert.doesNotMatch(html, /CREATE TABLE Orders|failure-detail|failure_10"/)
    }
  } finally { scope.stop() }
})

test('real Arco pagination navigates later failures, copies and repairs the visible object, and exports every page', async () => {
  const scope = Vue.effectScope()
  let app
  try {
    const h = scope.run(harness), focused = []
    h.p.report.value = paginatedReport(350)
    const host = memoryRenderer()
    app = host.renderer.createApp(h.app._component)
    for (const [name, component] of Object.entries(h.app._context.components)) {
      if (name !== 'a-pagination' && name !== 'MigrationRepairPanel') app.component(name, component)
    }
    app.component('MigrationRepairPanel', {
      props: ['jobID'],
      setup(_, { expose }) {
        expose({ focusObject: target => focused.push(target), exportHistory: async () => [] })
        return () => Vue.h('div', '修复操作面板')
      },
    })
    app.component('a-pagination', Arco.Pagination)
    app.mount(host.root); await Vue.nextTick()
    await h.p.showOriginalFailures('表')
    const instances = name => componentInstances(app._instance.subTree, name)
    const pagination = () => instances('Pagination')[0]
    assert.equal(pagination().props.total, 350)
    assert.equal(h.list.category.value, '表')
    h.list.changeView(false)
    h.list.pageSize.value = 5
    await Vue.nextTick()
    instances('Pager').find(instance => instance.props.pageNumber === 70).subTree.props.onClick({})
    await Vue.nextTick()
    assert.equal(pagination().props.current, 70)
    const expectedNames = Array.from({ length: 5 }, (_, index) => `Orders_${345 + index}`)
    for (const record of h.list.shownRecords.value) {
      h.clicks.length = 0
      h.list.showDetail(record, { currentTarget: null })
      await Vue.nextTick()
      assert.equal(instances('MigrationFailureDetail').length, 1)
      await h.clicks.find(button => button.label === '复制 DDL').handler()
      h.clicks.find(button => button.label === '去修复').handler()
      await Vue.nextTick()
      assert.equal(h.p.activeTab.value, 'repair')
      h.p.activeTab.value = 'failures'
      await Vue.nextTick()
      assert.equal(pagination().props.current, 70)
    }
    assert.deepEqual(h.copied.slice().sort(), expectedNames.map(name => `CREATE TABLE ${name} (id INT)`).sort())
    assert.deepEqual(focused.map(target => target.name).sort(), expectedNames.slice().sort())
    assert.ok(focused.every(target => target.kind === 'tables'))
    h.list.query.value = 'Orders_349'
    await Vue.nextTick()
    assert.equal(h.list.total.value, 1)
    await h.p.exportReport('txt')
    const exported = await h.downloads[0].text()
    for (let index = 0; index < 350; index++) assert.ok(exported.includes(`CREATE TABLE Orders_${index} (id INT)`), `export contains object ${index}`)
    assert.equal((exported.match(/CREATE TABLE Orders_\d+ \(id INT\)/g) || []).length, 350)
    h.list.query.value = ''
    h.list.pageSize.value = 50
    await Vue.nextTick()
    assert.equal(pagination().props.current, 1)
    assert.equal(pagination().props.pageSize, 50)
    assert.equal(h.list.shownRecords.value.length, 50)
  } finally { app?.unmount(); scope.stop() }
})

test('report expands function and procedure slices once and copies their own DDL', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const r = report({ name: 'unused', ddl: '', error: '' })
    r.tables = { total: 0, success: 0, failed: 0, items: [] }
    r.compatibility_functions = { total: 11, success: 10, failed: 1, created: 8, reused: 2, items: [
      { name: 'get_uuid', schema: 'app', status: 'reused', ddl: 'FUNCTION_DDL_ONLY', error: '' },
      { kind: 'procedure', name: 'changedatatohistory', schema: 'app', status: 'failed', ddl: 'PROCEDURE_DDL_ONLY', error: 'procedure unavailable' },
    ], extensions: [{ name: 'uuid-ossp', schema: 'app', status: 'reused' }] }
    h.p.report.value = r
    h.p.loading.value = false
    const html = await renderToString(h.app)
    assert.match(html, /<h4>兼容函数<\/h4>/)
    assert.match(html, /<h4>兼容存储过程<\/h4>/)
    for (const text of ['FUNCTION_DDL_ONLY', 'PROCEDURE_DDL_ONLY', 'uuid-ossp']) assert.equal(html.split(text).length - 1, 1, text)
    const copyButtons = h.clicks.filter(button => button.label === '复制 DDL')
    assert.equal(copyButtons.length, 2)
    for (const button of copyButtons) await button.handler()
    assert.deepEqual(h.copied, ['FUNCTION_DDL_ONLY', 'PROCEDURE_DDL_ONLY'])
    assert.equal(h.p.failedCount.value, 1)
  } finally { scope.stop() }
})

test('mounted Arco tabs retain repair execution state and export history before opening repair', async () => {
  const scope = Vue.effectScope()
  let app
  try {
    const h = scope.run(harness), lifecycle = [], focused = []
    h.p.report.value = report({ name: 'Orders', ddl: '', error: 'original error' })
    const host = memoryRenderer()
    app = host.renderer.createApp(h.app._component)
    for (const [name, component] of Object.entries(h.app._context.components)) {
      if (name !== 'MigrationRepairPanel') app.component(name, component)
    }
    let complete
    app.component('MigrationRepairPanel', {
      props: ['jobID'], emits: ['summary-change'],
      setup(props, { expose, emit }) {
        const status = Vue.ref('running')
        Vue.onMounted(() => lifecycle.push('mounted'))
        Vue.onUnmounted(() => lifecycle.push('unmounted'))
        complete = () => { status.value = 'succeeded'; emit('summary-change', { jobID: props.jobID, state: 'ready', repaired: 1, attention: 0 }) }
        expose({ exportHistory: async () => [`修复执行状态：${status.value}`], focusObject: target => focused.push(target) })
        return () => Vue.h('div', status.value)
      },
    })
    app.mount(host.root); await Vue.nextTick()
    const repairInstance = h.p.repairPanel.value
    assert.ok(repairInstance, 'hidden repair tab exposes its history immediately')
    await h.p.exportReport('txt')
    assert.match(await h.downloads[0].text(), /修复执行状态：running/)
    await h.p.goToRepair('tables', { name: 'Orders' })
    assert.equal(focused[0].name, 'Orders')
    h.p.activeTab.value = 'overview'; await Vue.nextTick()
    assert.equal(h.p.repairPanel.value, repairInstance)
    assert.deepEqual(lifecycle, ['mounted'])
    complete(); await Vue.nextTick()
    assert.equal(h.p.repairSummary.value.repaired, 1, 'hidden repair still updates the report')
    await h.p.exportReport('txt')
    assert.match(await h.downloads[1].text(), /修复执行状态：succeeded/)
    app.unmount(); app = null
    assert.deepEqual(lifecycle, ['mounted', 'unmounted'])
  } finally { app?.unmount(); scope.stop() }
})

test('report renders overview first and mounts repair in an inactive persistent tab', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    h.p.report.value = report({ name: 'Orders', ddl: '', error: 'original error' })
    h.p.report.value.rowCounts = [{ table: 'Orders', src: 1, dst: 1, match: true }]
    h.p.report.value.warnings = [{ table: 'Orders', column: 'Name', reason: 'warning', count: 1 }]
    const html = await renderToString(h.app)
    assert.equal(h.p.activeTab.value, 'overview')
    assert.deepEqual(Array.from(h.tabStates[0].keys), ['overview', 'failures', 'rowcount', 'validation', 'repair', 'warnings'])
    assert.equal(h.tabStates[0].lazyLoad, false)
    assert.equal(h.tabStates[0].destroyOnHide, false)
    assert.deepEqual(h.repairInstances, ['job-manual-ddl'], 'repair loads before its tab is opened')
    assert.match(html, /原始报告记录失败/)
    assert.match(html, /class="arco-tabs-content-item arco-tabs-content-item-active"[^]*original error/)
    assert.match(html, /class="arco-tabs-content-item"><div class="arco-tabs-pane"><!--\[-->[^]*修复操作面板/)
    const focused = []
    h.p.repairPanel.value = { focusObject: target => focused.push(target), exportHistory: async () => ['修复导出记录'] }
    await h.p.exportReport('txt')
    assert.match(await h.downloads[0].text(), /修复导出记录/)
    assert.equal(h.p.activeTab.value, 'overview', 'export does not open the repair tab')
    await h.p.showOriginalFailures('表')
    assert.equal(h.p.activeTab.value, 'failures')
    assert.equal(h.p.failureCategory.value, '表')
    await h.p.goToRepair('tables', h.p.originalFailures.value[0].item)
    assert.equal(h.p.activeTab.value, 'repair')
    assert.equal(focused[0].name, 'Orders')
    assert.equal(focused[0].kind, 'tables')
  } finally { scope.stop() }
})

test('report summary and repair badge distinguish loaded, failed and completed repair state', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    h.p.report.value = report({ name: 'Orders', ddl: '', error: 'original error' })
    h.p.updateRepairSummary({ jobID: 'job-manual-ddl', state: 'ready', repaired: 1, attention: 2 })
    let html = await renderToString(h.app)
    assert.match(html, /原始报告记录失败 1 项，[^]*修复执行成功 1 项，[^]*当前待处理 2 个对象/)
    const titleBadge = () => h.tabStates.at(-1).panes.find(pane => pane.key === 'repair').children.title().find(vnode => vnode.props?.count)
    assert.equal(titleBadge().props.count, 2)
    h.p.updateRepairSummary({ jobID: 'job-manual-ddl', state: 'unknown', repaired: 1, attention: 0 })
    html = await renderToString(h.app)
    assert.match(html, /修复状态未知/)
    assert.doesNotMatch(html, /当前无待处理对象/)
    assert.equal(titleBadge(), undefined)
    h.p.updateRepairSummary({ jobID: 'job-manual-ddl', state: 'ready', repaired: 1, attention: 0 })
    html = await renderToString(h.app)
    assert.match(html, /修复执行成功 1 项，[^]*当前无待处理对象/)
    assert.equal(titleBadge(), undefined)
    assert.equal(h.p.failedCount.value, 1, 'original report failure is retained')
  } finally { scope.stop() }
})

test('failure details render manual DDL, copy exactly the suggestion, and export both versions', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const original = 'DROP TABLE "T";\nCREATE TABLE "T" ("ROWID" INT)'
    const suggested = 'CREATE TABLE "T" ("SRC_ROWID" INT);'
    h.p.report.value = report({ name: 'T', ddl: original, error: '达梦禁止的列名: ROWID',
      suggested_ddl: suggested, suggestion: '字段已建议改名；当前迁移工具不会自动应用此映射。',
      column_renames: [{ source: 'RowId', target: 'SRC_ROWID' }],
    })
    const html = await h.detail()
    assert.match(html, /建议 DDL（手动创建）/)
    assert.match(html, /RowId<\/code> → <code>SRC_ROWID/)
    assert.match(html, /不会自动应用此映射/)
    const copy = h.clicks.find(c => c.label === '复制建议 DDL')
    assert.ok(copy)
    await copy.handler()
    assert.deepEqual(h.copied, [suggested])
    await h.p.exportReport('txt')
    const text = await h.downloads[0].text()
    assert.ok(text.includes(original.split('\n')[0]))
    assert.ok(text.includes('建议 DDL（手动创建）：'))
    assert.ok(text.includes(suggested))
    assert.ok(text.includes('建议列名：RowId → SRC_ROWID'))
    assert.ok(text.includes('不会自动应用此映射'))
  } finally { scope.stop() }
})

test('data copy errors show and export a manual ALTER for the existing table', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const sql = 'ALTER TABLE "APP"."CG_WIDE" ENABLE USING LONG ROW;'
    h.p.report.value = report({ name: 'cg_wide', error: '页内第 41 行: Error -2665: 记录超长', suggestion: '手动启用后接续迁移此表', suggested_ddl: sql }, 'data')
    const html = await h.detail()
    assert.match(html, /建议 DDL（手动执行）/)
    assert.match(html, /页内第 41 行/)
    await h.clicks.find(button => button.label === '复制建议 DDL').handler()
    assert.deepEqual(h.copied, [sql])
    await h.p.exportReport('txt')
    const text = await h.downloads[0].text()
    assert.ok(text.includes('建议 DDL（手动执行）'))
    assert.ok(text.includes(sql))
  } finally { scope.stop() }
})

test('old reports omit the suggestion section and remain exportable', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    h.p.report.value = report({ name: 'T', ddl: 'CREATE TABLE T (id INT)', error: 'old failure' })
    const html = await h.detail()
    assert.match(html, /old failure/)
    assert.doesNotMatch(html, /建议 DDL|复制建议|column-renames/)
    await h.p.exportReport('txt')
    const text = await h.downloads[0].text()
    assert.ok(text.includes('CREATE TABLE T (id INT)'))
    assert.ok(!text.includes('建议 DDL'))
  } finally { scope.stop() }
})

test('unsupported SQL Server view keeps its source and manual candidate distinct in the report', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const source = "CREATE VIEW [dbo].[CatalogView] AS SELECT name FROM syscolumns WHERE id=object_id('SourceView')"
    const suggested = "CREATE VIEW app.catalogview AS SELECT column_name AS name FROM information_schema.columns WHERE table_schema='app' AND table_name='sourceview'"
    const diagnostic = '系统目录返回的原始列名作为业务值使用，无法保证大小写关联等价，需人工适配'
    h.p.report.value = report({ name: 'catalogview', ddl: '', stage: 'unsupported', error: diagnostic, source_ddl: source, suggested_ddl: suggested }, 'views')
    const html = await h.detail()
    for (const label of ['源端视图定义（仅供参考，需适配目标库）', '不支持自动转换', diagnostic, '建议 DDL（手动创建）']) assert.ok(html.includes(label), label)
    const sourceCopy = h.clicks.find(c => c.label === '复制源端视图定义')
    const suggestionCopy = h.clicks.find(c => c.label === '复制建议 DDL')
    assert.ok(sourceCopy)
    assert.ok(suggestionCopy)
    await sourceCopy.handler(); await suggestionCopy.handler()
    assert.deepEqual(h.copied, [source, suggested])
    assert.equal(h.p.report.value.views.items[0].ddl, '', 'candidate is not executable target DDL')
    await h.p.exportReport('txt')
    const text = await h.downloads[0].text()
    for (const value of [source, suggested, diagnostic, '源端视图定义（仅供参考，需适配目标库）']) assert.ok(text.includes(value), value)
  } finally { scope.stop() }
})

test('data failures display and export multiline column diagnostics without an empty DDL section', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const error = 'pq: numeric field overflow\nSQLSTATE: 22003\nDetail: precision 8, scale 2\nWhere: COPY cg_purchasebudgetandou, line 42, column Amount: "1000000"'
    h.p.report.value = report({ name: 'cg_purchasebudgetandou', ddl: '', error }, 'data')
    const html = await h.detail()
    assert.match(html, /失败阶段：数据待核对/)
    assert.match(html, /numeric field overflow\nSQLSTATE: 22003\nDetail: precision 8, scale 2\nWhere: COPY cg_purchasebudgetandou, line 42, column Amount/)
    assert.doesNotMatch(html, /目标 DDL：|失败阶段未记录/)
    assert.ok(!h.clicks.some(c => c.label === '复制 DDL'))
    await h.p.exportReport('txt')
    const text = await h.downloads[0].text()
    assert.ok(text.includes(error))
    assert.match(text, /失败阶段：数据待核对/)
    assert.doesNotMatch(text, /目标 DDL：/)
  } finally { scope.stop() }
})

test('incomplete suggestion shows the reason and renames without a copy button', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    h.p.report.value = report({ name: 'T', ddl: '', error: '达梦禁止的列名: ROWID',
      suggestion: '无法生成完整建议 DDL：不支持转换到达梦', column_renames: [{ source: 'ROWID', target: 'SRC_ROWID' }],
    })
    const html = await h.detail()
    assert.match(html, /无法生成完整建议 DDL/)
    assert.match(html, /SRC_ROWID/)
    assert.ok(!h.clicks.some(c => c.label === '复制建议 DDL'))
  } finally { scope.stop() }
})

test('unsupported index renders and copies source definition separately from target DDL', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    const sourceDDL = 'CREATE TABLE `Orders` (`id` int, KEY `idx_expr` ((abs(`id`))))'
    h.p.report.value = report({ name: 'orders_idx_expr', source_name: 'idx_expr', target_name: 'orders_idx_expr',
      target_table: 'orders', target_schema: 'dst', table: 'Orders', stage: 'unsupported', ddl: '',
      source_ddl: sourceDDL, error: '表达式索引暂不支持自动转换',
      suggestion: '请参考源端表定义，手动适配目标库索引。',
    }, 'indexes')
    const html = await h.detail()
    assert.match(html, /索引名称：orders_idx_expr/)
    assert.match(html, /源索引名称：idx_expr/)
    assert.match(html, /目标索引名称（计划）：orders_idx_expr/)
    assert.match(html, /目标表：dst.orders/)
    assert.match(html, /源端失败索引定义（仅供参考，需适配目标库）/)
    assert.match(html, /<details[^>]*><summary>查看完整源端表定义<\/summary>/)
    assert.match(html, /所属表：Orders/)
    assert.match(html, /失败阶段：不支持自动转换/)
    assert.match(html, /目标 DDL：该对象暂不支持自动转换，未生成目标 DDL。/)
    assert.match(html, /源端表定义（仅供参考，需适配目标库）/)
    assert.match(html, /处理建议/)
    assert.doesNotMatch(html, /建议 DDL（手动创建）/)
    const copy = h.clicks.find(c => c.label === '复制源端表定义')
    const indexCopy = h.clicks.find(c => c.label === '复制源端索引定义')
    assert.ok(copy)
    assert.ok(indexCopy)
    assert.ok(!h.clicks.some(c => c.label === '复制 DDL'))
    await copy.handler()
    await indexCopy.handler()
    assert.deepEqual(h.copied, [sourceDDL, 'KEY `idx_expr` ((abs(`id`)))'])
    await h.p.exportReport('txt')
    const text = await h.downloads[0].text()
    assert.ok(text.includes(sourceDDL))
    assert.match(text, /源端表定义（仅供参考，需适配目标库）：/)
    assert.match(text, /失败阶段：不支持自动转换/)
  } finally { scope.stop() }
})

test('legacy metadata failure explains absent DDL and keeps counting failure events', async () => {
  const scope = Vue.effectScope()
  try {
    const h = scope.run(harness)
    h.p.report.value = report({ name: '元数据读取', ddl: '', error: 'converting NULL to string is unsupported' })
    const html = await h.detail()
    assert.match(html, /元数据读取失败，尚未生成目标 DDL。/)
    assert.doesNotMatch(html, /DDL：—/)
    assert.equal(h.p.tableRows.value[0].totalLabel, '未知')
    assert.equal(h.p.tableRows.value[0].failedLabel, '未知')
    assert.equal(h.p.failedCount.value, 1)
    assert.deepEqual(h.clicks.filter(c => c.label.includes('复制')).map(c => c.label), ['复制报错'])
    await h.p.exportReport('txt')
    assert.match(await h.downloads[0].text(), /总计 未知\s+成功 0\s+失败 未知/)
  } finally { scope.stop() }
})


for (const status of ['created', 'reused']) {
 test(`single lowercase ${status} compatibility function renders and copies its only definition`, async () => {
  const scope = Vue.effectScope()
  try {
   const h = scope.run(harness)
   const r = report({ name: 'unused', error: '' })
   r.tables = { total: 0, success: 0, failed: 0, items: [] }
   const created = status === 'created' ? 1 : 0
   const reused = status === 'reused' ? 1 : 0
   const ddl = 'CREATE FUNCTION app.get_uuid() RETURNS varchar AS single_definition'
   r.compatibility_functions = { total: 1, success: 1, failed: 0, created, reused, items: [
    { name: 'get_uuid', schema: 'app', status, ddl, error: '' },
   ] }
   h.p.report.value = r
   const html = await renderToString(h.app)
   for (const text of ['总数 1', '成功 1', '失败 0', `新建 ${created}`, `复用 ${reused}`, 'app.get_uuid()', 'single_definition']) assert.ok(html.includes(text), text)
   assert.equal((html.match(/<article>/g) || []).length, 1)
   assert.doesNotMatch(html, /GET_UUID/)
   assert.equal(h.p.failedCount.value, 0)
   assert.equal(h.clicks.some(button => button.label === '去修复'), false)
   const copies = h.clicks.filter(button => button.label === '复制 DDL')
   assert.equal(copies.length, 1)
   await copies[0].handler()
   assert.deepEqual(h.copied, [ddl])
   await h.p.exportReport('txt')
   const exported = await h.downloads[0].text()
   assert.match(exported, /兼容函数\s+总计 1\s+成功 1\s+失败 0/)
   assert.ok(exported.includes(`新建 ${created}，复用 ${reused}`))
   assert.doesNotMatch(exported, /GET_UUID/)
  } finally { scope.stop() }
 })
}

test('historical successful compatibility functions expand, copy actual DDL and export without repair actions', async () => {
 const scope = Vue.effectScope()
 try {
  const h = scope.run(harness)
  const r = report({ name: 'unused', error: '' })
  r.tables = { total: 0, success: 0, failed: 0, items: [] }
  const ddl = 'CREATE FUNCTION app.get_uuid() RETURNS varchar AS actual_definition'
  r.compatibility_functions = { total: 2, success: 2, failed: 0, created: 1, reused: 1, items: [
   { name: 'get_uuid', schema: 'app', status: 'created', generator: 'extensions.uuid_generate_v4', ddl, error: '' },
   { name: 'GET_UUID', schema: 'app', status: 'reused', ddl: '', error: '', definition_warning: '无法读取已有函数定义: denied' },
  ], extensions: [{ name: 'uuid-ossp', schema: 'extensions', status: 'installed', sql: 'CREATE EXTENSION IF NOT EXISTS "uuid-ossp"' }] }
  h.p.report.value = r
  const html = await renderToString(h.app)
  for (const text of ['兼容函数', 'app.get_uuid()', 'app.GET_UUID()', '新建', '复用', 'actual_definition', '无法读取已有函数定义: denied', 'uuid-ossp', '已安装']) assert.ok(html.includes(text), text)
  assert.equal(h.p.failedCount.value, 0)
  assert.equal(h.clicks.some(button => button.label === '去修复'), false)
  const copy = h.clicks.find(button => button.label === '复制 DDL')
  assert.ok(copy)
  await copy.handler()
  assert.equal(h.copied[0], ddl)
  await h.p.exportReport('txt')
  const exported = await h.downloads[0].text()
  assert.ok(exported.includes(ddl))
  assert.ok(exported.includes('app.GET_UUID：复用'))
  assert.ok(exported.includes('CREATE EXTENSION IF NOT EXISTS'))
 } finally { scope.stop() }
})
