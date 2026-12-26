import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse, compileScript } from '@vue/compiler-sfc'
import Arco from '@arco-design/web-vue'
import { renderToString } from '@vue/server-renderer'
import { MigrationOriginalError } from './helpers/migration-original-error.mjs'
import { loadMigrationReportExport, loadRepairUtils, migrationDataIssueUtils, migrationReportUtils } from './helpers/migration-report.mjs'
import { autoRepairUtils } from './helpers/auto-repairs.mjs'

const views = ['MigrationReportPanel', 'DataMigrationJobDetailView']
const largeLineCount = 200000
const jobID = '12345678-report-export'
const scripts = new Map(views.map(view => {
  const { descriptor } = parse(readFileSync(new URL(`../src/views/${view}.vue`, import.meta.url), 'utf8'))
  const fields = `report, repairPanel, exportReport, overviewRows, rowSummary, rowPanel, showRowDifference, activeTab${view === 'DataMigrationJobDetailView' ? ', job, hasWarning, summaryText, reportPreflightPanel, reportHealthText, failedItems, filteredFailedItems, failedObjectCount, failedCategoryOptions, failureCategory, failureKeyword, risks' : ', loadReport, timingJob, timingLoading, timingUnavailable, exporting'}`
  return [view, ts.transpileModule(`${descriptor.scriptSetup.content}\nexport { ${fields} };`, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText]
}))

function emptyReport() {
  const report = { rowCounts: [] }
  for (const key of ['tables', 'data', 'primaryKeys', 'views', 'indexes', 'constraints', 'sequences', 'comments', 'triggers']) {
    report[key] = { total: 0, success: 0, failed: 0, items: [] }
  }
  return report
}

function failureReport(item) {
  const report = emptyReport()
  report.tables = { total: 1, success: 0, failed: 1, items: [{ name: 'failed_table', stage: 'execute', error: 'permission denied', ...item }] }
  return report
}

function numberedText(prefix, count = largeLineCount) {
  return Array.from({ length: count }, (_, index) => `${prefix}${index}`).join('\n')
}

function assertNumberedLines(text, prefix, count = largeLineCount, indent = '') {
  const expression = new RegExp(`^${indent}${prefix}(\\d+)$`, 'gm')
  let seen = 0
  for (const match of text.matchAll(expression)) {
    assert.equal(Number(match[1]), seen, `unexpected ${prefix} line at position ${seen}`)
    seen++
  }
  assert.equal(seen, count, `all ${prefix} lines are preserved`)
}

function harness(view, overrides = {}) {
  const downloads = [], clicks = [], messages = [], revoked = []
  const scope = Vue.effectScope()
  const props = Vue.reactive({ jobID })
  const route = Vue.reactive({ params: { jobId: jobID } })
  const context = {
    exports: {}, Blob, defineProps: () => props, defineEmits: () => () => {}, defineExpose() {},
    URL: {
      createObjectURL(blob) { downloads.push(blob); return 'blob:report-export' },
      revokeObjectURL(url) { revoked.push(url) },
    },
    document: { createElement: () => ({ click() { clicks.push({ href: this.href, download: this.download }) } }) },
    require: id => {
      if (id === 'vue') return { ...Vue, onMounted() {}, onUnmounted() {} }
      if (id === 'vue-router') return { useRoute: () => route, useRouter: () => ({}) }
      if (id === '@/utils/migrationDataIssues') return migrationDataIssueUtils
      if (id === '@/utils/migrationReport') return { ...migrationReportUtils, ...overrides.reportUtils }
      if (id === '@/utils/migrationReportExport') return loadMigrationReportExport(context, overrides)
      if (id === '@/utils/autoRepairs') return { ...autoRepairUtils, ...overrides.autoRepairUtils }
      if (id === '@/api/migration') return {
        getDataMigrationJob: async id => ({ data: { job_id: id } }),
        getDataMigrationReport: async () => ({ data: emptyReport() }),
        ...overrides.api,
      }
      if (id === '@/utils/clipboard') return {}
      if (id === '@arco-design/web-vue') return { Message: { error: message => messages.push(message), success() {} } }
      throw new Error(`Unexpected report import ${id}`)
    },
  }
  try {
    scope.run(() => vm.runInNewContext(scripts.get(view), context))
    const page = context.exports
    page.report.value = emptyReport()
    if (page.job) page.job.value = { job_id: jobID }
    return { page, props, route, downloads, clicks, messages, revoked, stop: () => scope.stop() }
  } catch (error) {
    scope.stop()
    throw error
  }
}

async function exportedText(h) {
  await h.page.exportReport('txt')
  assert.deepEqual(h.messages, [], 'successful export does not display an error')
  assert.equal(h.downloads.length, 1)
  assert.deepEqual(h.clicks, [{ href: 'blob:report-export', download: 'migration-report-12345678.txt' }])
  assert.deepEqual(h.revoked, ['blob:report-export'])
  assert.equal(h.downloads[0].type, 'text/plain;charset=utf-8')
  return h.downloads[0].text()
}

test('partial GBase 8a tables do not hide failed tables or change success totals', () => {
  const report = emptyReport()
  report.data = { total: 4, success: 1, incomplete: 2, failed: 1, items: [{ name: 'Failed', failed_page: 1, error: 'write failed' }] }
  const data = migrationReportUtils.reportCategories(report).find(row => row.key === 'data')
  assert.equal(data.statusLabel, '数据复制失败，2 张表数据不完整')
  assert.equal(data.statusColor, 'red')
  assert.equal(data.successLabel, '1')
  assert.equal(data.failedLabel, '1')
  assert.equal(data.items.length, 1)
})

test('routine warnings distinguish the completed table migration from failed objects and preserve their errors', async () => {
  const h = harness('DataMigrationJobDetailView')
  const { job, report, hasWarning, summaryText, failedItems, risks, reportHealthText } = h.page
  try {
    const summary = '2 个存储过程、3 个函数创建失败'
    job.value = { job_id: jobID, dst_db_type: 'postgres', status: 'done', outcome: 'warning', summary }
    const denied = { name: 'add_order', stage: 'create', ddl: 'CREATE PROCEDURE add_order()', error: 'creation failed', driver_error: { sql_state: '42501', message: 'permission denied' } }
    report.value.procedures = { total: 2, success: 0, failed: 2, items: [denied] }
    report.value.functions = { total: 5, success: 2, failed: 3, items: [] }
    assert.equal(hasWarning.value, true)
    assert.equal(summaryText.value, '表迁移已完成。目标库未能创建 2 个存储过程和 3 个函数，请查看下方错误详情，确认失败原因并进行相应处理。')
    assert.equal(reportHealthText.value, '需要处理')
    assert.equal(risks.value.length, 1)
    assert.equal(risks.value[0].level, 'warning')
    assert.equal(risks.value[0].tab, 'failures')
    assert.equal(failedItems.value[0].stageLabel, '目标对象创建失败')
    const text = await exportedText(h)
    for (const value of ['permission denied', '42501', denied.ddl, '目标对象创建失败']) assert.ok(text.includes(value), value)

    job.value = { job_id: jobID, status: 'failed', summary }
    assert.equal(hasWarning.value, false)
    assert.equal(summaryText.value, summary)
    assert.ok(risks.value.some(item => item.key === 'job-failed'))
    job.value = { job_id: jobID, status: 'done', outcome: 'warning', summary }
    report.value = null
    assert.equal(summaryText.value, summary)
    assert.equal(reportHealthText.value, '暂无报告')
  } finally { h.stop() }
})

test('native and compatibility routine warnings preserve the correct detail links and require driver evidence for syntax advice', () => {
  const h = harness('DataMigrationJobDetailView')
  const { job, report, summaryText, risks, failedItems } = h.page
  try {
    job.value = { job_id: jobID, dst_db_type: 'dameng', status: 'done', outcome: 'warning' }
    const item = { name: 'find_order', stage: 'compile', ddl: 'CREATE FUNCTION find_order()', error: 'syntax error', driver_error: { message: 'syntax error', code: '1064', sql_state: '42000' } }
    report.value.native_schema = { categories: [{ kind: 'function', label: '函数', total: 1, success: 0, failed: 1, items: [item] }] }
    assert.match(summaryText.value, /未能创建 1 个函数，/)
    assert.doesNotMatch(summaryText.value, /存储过程|不兼容/)
    assert.equal(failedItems.value[0].stageLabel, '目标对象编译失败')
    assert.equal(risks.value[0].tab, 'failures')

    job.value.dst_db_type = 'postgres'
    report.value = { ...emptyReport(), compatibility_functions: { total: 1, success: 0, created: 0, reused: 0, failed: 1,
      items: [{ kind: 'procedure', name: 'update_order', stage: 'create', status: 'failed', driver_error: { message: 'syntax error', sql_state: '42601' } }],
    } }
    assert.match(summaryText.value, /未能创建 1 个存储过程。该存储过程的 SQL 语法与目标数据库不兼容/)
    assert.equal(risks.value[0].tab, 'overview')
    assert.equal(risks.value[0].action, '查看兼容存储过程')
    assert.equal(risks.value[0].level, 'warning')
    assert.equal(failedItems.value.length, 0)
    job.value.dst_db_type = 'mysql'
    report.value = { ...emptyReport(), functions: { total: 1, success: 0, failed: 1, items: [item] } }
    assert.match(summaryText.value, /SQL 语法与目标数据库不兼容/)
  } finally { h.stop() }
})

test('history shows a saved PG to MySQL preparation failure without counting it as an executed object', async () => {
  const h = harness('DataMigrationJobDetailView')
  try {
    const plan = {
      ready: false, can_start: false, excluded: [],
      issues: [{ object: { kind: 'metadata', name: '源库目录' }, severity: 'error', reason: '源库目录读取失败', suggestion: '检查目录权限' }],
      objects: [{ object: { kind: 'table', name: 'Orders' }, statements: [{ SQL: 'CREATE TABLE `target`.`orders` (`id` INT)' }] }],
    }
    h.page.job.value = { job_id: jobID, status: 'done' }
    h.page.report.value.preflight = plan

    assert.equal(h.page.reportPreflightPanel.value, null)
    assert.equal(h.page.reportHealthText.value, '需要处理')
    assert.equal(h.page.failedObjectCount.value, 0)
    assert.equal(h.page.failedItems.value.length, 1)
    assert.equal(h.page.failedItems.value[0].name, '源库目录')
    assert.equal(h.page.failedItems.value[0].stageLabel, '迁移准备失败')
    assert.equal(h.page.failedItems.value[0].suggestion, undefined)
    assert.equal(h.page.risks.value.find(risk => risk.key === 'preparation')?.tab, 'failures')
    assert.ok((await exportedText(h)).includes(JSON.stringify(plan, null, 2)), 'the legacy plan and its SQL remain in exports')

    h.page.report.value.preflight = { ...plan, issues: [] }
    assert.equal(h.page.reportHealthText.value, '需要处理', 'a plan that refused to run stays visible as a failed task')
    assert.equal(h.page.failedObjectCount.value, 0)
  } finally { h.stop() }
})

test('history keeps real failures, supplements missing preparation errors, and retains the Oracle panel', () => {
  const h = harness('DataMigrationJobDetailView')
  try {
    const tableError = '无法映射数据类型'
    const viewDDL = 'SELECT id FROM orders'
    const report = h.page.report.value
    report.tables = { total: 2, success: 1, failed: 1, items: [{ name: 'Orders', stage: 'preflight', error: tableError }] }
    report.preflight = {
      ready: false, can_start: true, excluded: [], objects: [],
      issues: [
        { object: { kind: 'table', name: 'Orders' }, severity: 'error', reason: tableError },
        { object: { kind: 'view', name: 'OrderView' }, severity: 'error', reason: '视图定义无法转换', definition: viewDDL },
        { object: { kind: 'table', name: 'Healthy' }, severity: 'warning', reason: '类型转换提示' },
      ],
    }
    assert.equal(h.page.failedObjectCount.value, 1)
    assert.equal(h.page.failedItems.value.length, 2)
    assert.deepEqual(Array.from(h.page.failedItems.value, item => item.name), ['OrderView', 'Orders'])
    assert.equal(h.page.failedCategoryOptions.value.find(row => row.key === 'preparation')?.label, '迁移准备')
    h.page.failureCategory.value = 'preparation'
    h.page.failureKeyword.value = 'orderview'
    assert.equal(h.page.filteredFailedItems.value.length, 1)
    assert.equal(h.page.filteredFailedItems.value[0].source_ddl, viewDDL)

    delete report.preflight
    report.pg_oracle_preflight = { kind: 'pg_oracle', ready: true, objects: [], issues: [], excluded: [] }
    assert.equal(h.page.reportPreflightPanel.value?.kind, 'pg_oracle')
    assert.equal(h.page.failedItems.value.length, 1)
  } finally { h.stop() }
})

for (const view of views) {
  test(`${view} shows the first failed page and acknowledged rows in saved data failures and exports`, async () => {
    const h = harness(view)
    try {
      const items = [
        { name: 'Orders', failed_page: 4, committed_rows: 987, error: 'COPY failed', driver_error: { message: 'numeric field overflow' } },
        { name: 'Empty', failed_page: 1, error: '表 Empty 第 1 页读取失败' },
        { name: 'Legacy', error: 'legacy copy failed' },
        { name: 'Partial', committed_rows: 12, error: 'cancelled' },
      ]
      h.page.report.value.data = { total: items.length, success: 0, failed: items.length, items }
      const expected = ['首个失败页 4 · 已确认提交 987 行', '已确认提交 0 行', '', '已确认提交 12 行']
      const row = h.page.overviewRows.value.find(row => row.key === 'data')
      assert.deepEqual(Array.from(row.items, item => item.copyProgress), expected)
      if (h.page.failedItems) assert.deepEqual(Array.from(h.page.failedItems.value, item => item.copyProgress), expected)
      for (const text of [await exportedText(h), await exportedHtml(h)]) {
        for (const progress of expected.filter(Boolean)) assert.ok(text.includes(progress), progress)
        assert.equal(text.match(/已确认提交 0 行/g)?.length, 1)
        assert.doesNotMatch(text, /首个失败页 1/)
        for (const item of items) assert.ok(text.includes(item.error), item.error)
        assert.match(text, /numeric field overflow/)
      }
    } finally { h.stop() }
  })

  test(`${view} retains SQL Server batch progress, original MySQL error and skipped definitions`, async () => {
    const h = harness(view)
    try {
      const driver = { message: 'Error 1062 (23000): Duplicate entry 7 for key PRIMARY' }
      const error = '表 Orders 第 3 批写入失败: 主键冲突，已确认提交 4000 行'
      const report = h.page.report.value
      report.data = { total: 1, success: 0, failed: 1, items: [{
        name: 'Orders', stage: 'execute', failed_page: 3, committed_rows: 4000, error, driver_error: driver,
      }] }
      report.warnings = [{ table: 'Orders', column: 'ck_price', reason: '已跳过 CHECK 约束', source_ddl: 'CHECK ([Price] > 0)', count: 1 }]
      const item = h.page.overviewRows.value.find(row => row.key === 'data').items[0]
      assert.equal(item.failed_page, 3)
      assert.equal(item.committed_rows, 4000)
      assert.equal(item.copyProgress, '')
      const app = Vue.createSSRApp(MigrationOriginalError, { error: item.error, driverError: item.driver_error })
      app.component('a-button', { setup: () => () => null })
      const html = await renderToString(app)
      const text = await exportedText(h)
      for (const message of [error, driver.message]) {
        assert.ok(html.includes(message))
        assert.ok(text.includes(message))
      }
      assert.match(text, /已跳过 CHECK 约束[\s\S]*源端 DDL\nCHECK \(\[Price\] > 0\)/)
    } finally { h.stop() }
  })

  test(`${view} displays and exports an entirely failed category`, async () => {
    const h = harness(view)
    try {
      h.page.report.value.tables = { total: 621, success: 0, failed: 621, items: [] }
      const tables = h.page.overviewRows.value.find(row => row.key === 'tables')
      assert.equal(tables.statusLabel, '全部失败')
      assert.equal(tables.statusColor, 'red')
      assert.match(await exportedText(h), /表\s+总计 621\s+成功 0\s+失败 621\s+状态：全部失败/)
    } finally { h.stop() }
  })

  test(`${view} exports warnings and preserves optional source DDL`, async () => {
    const h = harness(view)
    try {
      const sourceDDL = 'CREATE TRIGGER T\nBEFORE INSERT ON ORDERS;'
      h.page.report.value.xugu_trim_trailing_spaces = true
      h.page.report.value.warnings = [
        { table: 'ORDERS', column: 'LABEL', reason: '空字符串转 NULL', count: 3 },
        { table: 'SOURCE', column: 'T', reason: '触发器需手工适配', count: 1, source_ddl: sourceDDL },
      ]
      const text = await exportedText(h)
      assert.match(text, /本次迁移允许移除适用字符值末尾的半角空格/)
      assert.match(text, /=== 迁移告警汇总 ===[\s\S]*=== 迁移告警 ===\nORDERS.LABEL: 空字符串转 NULL（3）\nSOURCE.T: 触发器需手工适配/)
      assert.ok(text.includes(`SOURCE.T: 触发器需手工适配（1）\n  源端 DDL\n${sourceDDL}`))
    } finally { h.stop() }
  })

  test(`${view} groups all 409 legacy warnings offline and keeps the original TXT details in source order`, async () => {
    const h = harness(view)
    try {
      const report = h.page.report.value
      const job = h.page.job ?? h.page.timingJob
      job.value = { job_id: jobID, src_db_type: 'mysql', dst_db_type: 'gbase8a', status: 'done' }
      const primary = 'GBase 8a 无法保证主键或唯一性约束，需在写入端防止重复值'
      const btree = '普通 BTREE 索引改为 HASH 索引，不保留排序能力'
      const ddl = 'CREATE TABLE T (\n  stamp TIMESTAMP COMMENT \'</pre><script>\'\n)'
      report.partition_migration = { source_type: 'mysql', target_type: 'gbase8a', ready: true, can_start: true, issues: [], tables: [] }
      // Reproduce the sample's overlapping groups without any customer data.
      report.warnings = Array.from({ length: 150 }, (_, i) => {
        const table = 'orders_' + i
        const warnings = []
        function addObject(name, reason, kind = 'index') {
          report.partition_migration.issues.push({ object: { kind, name, table }, severity: 'warning', reason })
          warnings.push({ table, column: '', reason: name + ' ' + reason, count: 1, source_ddl: i === 135 && name === 'PRIMARY' ? ddl : undefined })
        }
        if (i < 136) addObject('PRIMARY', primary)
        if (i >= 85 && i < 145) addObject('uk_' + i, primary)
        if (i < 5) addObject('fk_' + i, 'GBase 8a 无法等价执行此外键，未创建', 'foreign_key')
        if (i < 11) warnings.push({ table, column: 'id', reason: '自增列 id 已改为普通数值列。后续写入需显式提供 ID。', count: 1 })
        if (i < 58) {
          warnings.push({ table, column: 'stamp', reason: '列 stamp 从 timestamp 转为 DATETIME，按 UTC 保存，不自动转换时区', count: 1 })
          warnings.push({ table, column: 'notes', reason: '列 notes 从 text 转为 LONGTEXT', count: 1 })
        }
        if (i >= 109) addObject('ix_' + i, btree)
        if (i >= 109 && i < 115) addObject('ix_name_' + i, btree)
        if (i >= 116) addObject('ix_multi_' + i, 'GBase 8a 哈希索引仅支持单个完整列')
        return warnings
      }).flat()
      const text = await exportedText(h)
      const html = await exportedHtml(h)
      for (const output of [text, html]) {
        assert.ok(output.includes('3 组 · 409 条明细 · 涉及 150 张表'))
        assert.ok(output.includes('2 组 / 328 条'))
        assert.ok(output.includes('1 组 / 81 条'))
        assert.ok(output.includes('116 条明细 · 涉及 58 张表'))
        assert.ok(output.includes('212 条明细 · 涉及 145 张表'))
        assert.ok(output.includes('81 条明细 · 涉及 41 张表'))
        assert.equal(output.split('PRIMARY ' + primary).length - 1, 136)
        assert.ok(output.includes('ix_multi_149'))
      }
      assert.ok(text.includes(migrationReportUtils.formatReportWarnings(report.warnings).join('\n')))
      assert.match(html, /<details class="section" id="warnings">[\s\S]*?<details class="object">/)
      assert.match(html, /约束与自增变化 · 影响后续写入<\/span>/)
      assert.match(html, /<td>orders_135<\/td><td>PRIMARY<\/td>/)
      assert.match(html, /&lt;\/pre&gt;&lt;script&gt;/)
      assert.doesNotMatch(html, /<script|<link| src=|href="(?!#)/i)
    } finally { h.stop() }
  })

  test(`${view} omits an unknown warning scope without inventing an affected row total`, async () => {
    const h = harness(view)
    try {
      h.page.report.value.warnings = [
        { table: '', column: '', reason: '元数据需核实', count: 11 },
        { table: '', column: '', reason: '元数据需核实', count: 14 },
      ]
      for (const output of [await exportedText(h), await exportedHtml(h)]) {
        assert.ok(output.includes('1 组 · 2 条明细'))
        assert.doesNotMatch(output, /涉及 0 张表|25 条明细|25 行/)
      }
    } finally { h.stop() }
  })

  test(`${view} reports eight count differences, links the named table and preserves original counts in exports`, async () => {
    const h = harness(view)
    try {
      const report = failureReport({ name: 'unrelated_structure_error' })
      report.rowCounts = Array.from({ length: 353 }, (_, i) => ({ table: `matched_${i}`, src: 0, dst: 0, match: true }))
      for (const [table, src, dst] of [
        ['frame_visitlog', 398748, 398746], ['messages_center', 165, 164], ['workflow_activity_instance', 388, 386],
        ['workflow_context_value', 183, 182], ['workflow_pvi', 178, 177], ['workflow_pvi_material', 171, 170],
        ['workflow_transition_instance', 218, 217], ['workflow_workitem', 213, 212],
      ]) report.rowCounts.push({ table, src, dst, match: false })
      h.page.report.value = report
      const expected = '已核对 361 张表，其中 8 张行数不一致，校验时目标端合计少 10 行。'
      assert.equal(h.page.rowSummary.value.text, expected)
      const focused = []
      h.page.rowPanel.value = { focusTable: table => focused.push(table) }
      await h.page.showRowDifference('frame_visitlog')
      assert.equal(h.page.activeTab.value, view === 'MigrationReportPanel' ? 'rowcount' : 'rowcounts')
      assert.deepEqual(focused, ['frame_visitlog'])
      h.page.repairPanel.value = { exportHistory: async () => ['接续迁移成功'] }
      const text = await exportedText(h)
      assert.ok(text.includes(expected))
      assert.match(text, /原始报告记录失败 1 项/)
      assert.match(text, /frame_visitlog：行数不一致 · 源 398,748 行，目标 398,746 行，少 2 行/)
      assert.match(text, /接续迁移成功/)
    } finally { h.stop() }
  })

  test(`${view} exports a failed count without inventing a difference and retains concurrent copy errors`, async () => {
    const h = harness(view)
    try {
      const report = emptyReport()
      report.data_issues = [
        { table: 'orders', kind: 'copy_error', message: '第 3 页写入失败' },
        { table: 'orders', kind: 'row_count_mismatch' },
        { table: 'events', kind: 'row_count_error', message: '读取目标行数超时' },
      ]
      report.data = { total: 1, success: 0, failed: 1, items: [{ name: 'orders', stage: 'execute', error: '第 3 页写入失败' }] }
      report.rowCounts = [{ table: 'orders', src: 4, dst: 2, match: false }, { table: 'returns', src: 1, dst: 3, match: false }]
      h.page.report.value = report
      const text = await exportedText(h)
      assert.match(text, /已核对 2 张表，其中 2 张行数不一致，校验时目标端合计少 2 行，另有表合计多 2 行，1 张表行数统计失败/)
      assert.match(text, /orders · 数据复制失败 · 第 3 页写入失败/)
      assert.match(text, /失败阶段：数据复制失败/)
      assert.match(text, /events：行数统计失败 · 读取目标行数超时/)
      assert.doesNotMatch(text, /events[^\n]*源 [\d,]+ 行/)
    } finally { h.stop() }
  })

  test(`${view} exports the saved Oracle structural plan without substituting a historical MySQL plan`, async () => {
    const h = harness(view)
    try {
      const plan = { kind: 'pg_oracle', ready: false, can_start: true, objects: [{ object: { kind: 'check', table: 'Orders', name: 'positive' }, statements: [{ SQL: 'ALTER TABLE "APP"."ORDERS" ADD CONSTRAINT "POSITIVE" CHECK ("ID" > 0)' }] }], issues: [{ severity: 'error', reason: 'unsupported index' }] }
      h.page.report.value.pg_oracle_preflight = plan
      h.page.report.value.preflight = { kind: 'pg_mysql', objects: [{ target: 'old-unrelated-plan' }] }
      const text = await exportedText(h)
      assert.match(text, /兼容预检与计划/)
      assert.match(text, /pg_oracle/)
      assert.match(text, /unsupported index/)
      assert.ok(text.includes(JSON.stringify(plan, null, 2)))
      assert.doesNotMatch(text, /old-unrelated-plan/)
    } finally { h.stop() }
  })

  test(`${view} exports saved partition mappings and leaf verification without changing SQL`, async () => {
    const h = harness(view)
    try {
      h.page.report.value.partition_migration = {
        ready: false, can_start: true, source_type: 'mysql', target_type: 'postgres', issues: [], tables: [{
          source_table: 'MiXeD', target_table: 'mixed', status: 'succeeded', source_rows: { 'Src.P': 4 }, target_rows: { 'Dst.p': 9 }, baseline: { 'Dst.p': 5 },
          plan: { mapping: [{ source_schema: 'Src', source_name: 'P', target_schema: 'Dst', target_name: 'p' }], statements: [{ SQL: 'CREATE TABLE "Dst"."p" PARTITION OF "Dst"."mixed" FOR VALUES FROM (0) TO (10)' }] },
        }],
      }
      const text = await exportedText(h)
      assert.match(text, /分区迁移计划、名称映射与逐叶核验/)
      assert.match(text, /"source_name": "P"/)
      assert.match(text, /"baseline"/)
      assert.match(text, /FOR VALUES FROM \(0\) TO \(10\)/)
    } finally { h.stop() }
  })

  test(`${view} exports GBase 8a integer skips with actual count differences and incomplete detail notices`, async () => {
    const h = harness(view)
    try {
      const job = { job_id: jobID, dst_db_type: 'gbase8a', status: 'done', outcome: 'warning' }
      if (h.page.job) h.page.job.value = job
      else h.page.timingJob.value = job
      const report = h.page.report.value
      report.partition_migration = {
        ready: true, can_start: true, source_type: 'mysql', target_type: 'gbase8a', issues: [], tables: [{
          source_table: 'Orders', target_table: 'orders', status: 'incomplete', committed_rows: 3,
          skipped_rows: 2, skipped_by_partition: { P1: 2 },
          skipped_samples: [{ table: 'Orders', partition: 'P1', row: 4, key: { ID: '<item>' }, values: { A: '18446744073709551615' } }],
        }],
      }
      report.rowCounts = [{ table: 'Orders', src: 5, dst: 3, match: false }]
      report.data = { total: 1, success: 0, failed: 0, incomplete: 1, items: [] }
      report.data_issues = [{ table: 'Orders', kind: 'row_count_mismatch' }]
      report.warnings = [{ table: 'Orders', reason: '整数越界跳过', count: 2 }]
      assert.equal(h.page.rowSummary.value.mismatched, 1)
      const data = h.page.overviewRows.value.find(row => row.key === 'data')
      assert.equal(data.statusColor, 'orange')
      assert.equal(data.statusLabel, '1 张表数据不完整')
      assert.equal(data.total, data.success + data.failed + data.incomplete)
      const text = await exportedText(h)
      const html = await exportedHtml(h)
      for (const output of [text, html]) {
        assert.ok(output.includes('1 组 · 1 条明细 · 涉及 1 张表'))
        assert.match(output, /高风险[\s\S]*?1 组 \/ 1 条/)
        for (const detail of ['已完成（有警告）', '1 张表因整数越界跳过 2 行', '1 张表数据不完整', '分区 P1 跳过 2 行', '读取序号 4', '18446744073709551615', 'NDJSON']) {
          assert.ok(output.includes(detail), detail)
        }
      }
      assert.match(text, /数据迁移\s+总计 1\s+成功 0\s+失败 0\s+状态：1 张表数据不完整/)
      assert.match(text, /源 5 行，目标 3 行，少 2 行/)
      assert.match(html, /<td>5<\/td><td>3<\/td><td>-2<\/td>/)
      assert.match(html, /&lt;item&gt;/)
      assert.doesNotMatch(html, /<item>/)
      Object.assign(report.partition_migration.tables[0], { status: 'failed', skip_details_incomplete: true })
      report.data = { total: 1, success: 0, failed: 1, items: [] }
      job.status = 'failed'
      const failed = await exportedHtml(h)
      assert.match(failed, /部分越界行明细未保存/)
      assert.doesNotMatch(failed, /已完成（有警告）|1 张表数据不完整/)
    } finally { h.stop() }
  })

  for (const [status, bytes, expected] of [
    ['done', 0, '0 B'], ['failed', 12_680_000_000, '12.68 GB'], ['cancelled', 450_000_000, '450 MB'],
  ]) {
    test(`${view} exports the original timing and estimated transfer for a ${status} task`, async () => {
      const h = harness(view)
      try {
        const timing = {
          job_id: jobID, status, estimated_transfer_bytes: bytes,
          created_at: '2026-10-25T08:02:03', finished_at: '2026-10-26T09:04:06',
        }
        if (h.page.job) h.page.job.value = timing
        else h.page.timingJob.value = timing
        const text = await exportedText(h)
        assert.match(text, /^迁移开始时间：2026-10-25 08:02:03$/m)
        assert.match(text, /^迁移结束时间：2026-10-26 09:04:06$/m)
        assert.match(text, /^总耗时：1 天 1 小时 2 分 3 秒$/m)
        assert.match(text, /^导出时间: /m, 'the export time remains separate from migration timing')
        assert.ok(text.split('\n').includes(`预估传输量：${expected}`))
        assert.ok((await exportedHtml(h)).includes(`<dt>预估传输量</dt><dd>${expected}</dd>`))
      } finally { h.stop() }
    })
  }

  test(`${view} exports an unfinished task without inventing a finish time or elapsed duration`, async () => {
    const h = harness(view)
    try {
      const timing = { job_id: jobID, status: 'running', created_at: '2026-10-26T09:04:06' }
      if (h.page.job) h.page.job.value = timing
      else h.page.timingJob.value = timing
      const text = await exportedText(h)
      assert.match(text, /^迁移开始时间：2026-10-26 09:04:06$/m)
      assert.match(text, /^迁移结束时间：尚未结束$/m)
      assert.match(text, /^总耗时：进行中$/m)
      assert.doesNotMatch(text, /预估传输量/)
      assert.doesNotMatch(await exportedHtml(h), /预估传输量/)
    } finally { h.stop() }
  })

  test(`${view} discards an export if the task changes while repair history is loading`, async () => {
    const h = harness(view)
    try {
      let resolveHistory
      h.page.repairPanel.value = { exportHistory: () => new Promise(resolve => { resolveHistory = resolve }) }
      const exporting = h.page.exportReport('txt')
      await Vue.nextTick()
      assert.equal(typeof resolveHistory, 'function')
      if (view === 'MigrationReportPanel') h.props.jobID = '87654321-next-task'
      else h.route.params.jobId = '87654321-next-task'
      await Vue.nextTick()
      resolveHistory(['original task repair history'])
      await exporting
      assert.deepEqual(h.downloads, [])
      assert.deepEqual(h.clicks, [])
      assert.deepEqual(h.messages, [])
    } finally { h.stop() }
  })

  test(`${view} exports every line of a large repair history without swallowing a stack error`, async () => {
    const h = harness(view)
    try {
      const history = Array.from({ length: largeLineCount }, (_, index) => `HISTORY_LINE_${index}`)
      let historyRequests = 0
      h.page.repairPanel.value = { exportHistory: async () => { historyRequests++; return history } }
      const text = await exportedText(h)
      assert.equal(historyRequests, 1)
      assertNumberedLines(text, 'HISTORY_LINE_')
      assert.ok(text.endsWith(`HISTORY_LINE_${largeLineCount - 1}`))
    } finally { h.stop() }
  })

  test(`${view} exports all failed objects when the real category report exceeds the argument limit`, async () => {
    const h = harness(view)
    try {
      const count = 50000
      const report = emptyReport()
      report.tables = {
        total: count, success: 0, failed: count,
        items: Array.from({ length: count }, (_, index) => ({
          name: `FAILED_OBJECT_${index}`, stage: 'execute', error: 'permission denied', ddl: `CREATE TABLE failed_${index} (id INT);`,
        })),
      }
      assert.ok(migrationReportUtils.formatReportCategories(report).length > largeLineCount)
      h.page.report.value = report
      const text = await exportedText(h)
      assertNumberedLines(text, 'FAILED_OBJECT_', count, '  ● ')
      let seen = 0
      for (const match of text.matchAll(/^      CREATE TABLE failed_(\d+) \(id INT\);$/gm)) {
        assert.equal(Number(match[1]), seen++)
      }
      assert.equal(seen, count)
      assert.match(text, /表\s+总计 50000\s+成功 0\s+失败 50000/)
    } finally { h.stop() }
  })

  test(`${view} exports a long target DDL with all lines and indentation intact`, async () => {
    const h = harness(view)
    try {
      h.page.report.value = failureReport({ ddl: numberedText('TARGET_DDL_LINE_') })
      const text = await exportedText(h)
      assert.match(text, /目标 DDL：\n      TARGET_DDL_LINE_0\n/)
      assertNumberedLines(text, 'TARGET_DDL_LINE_', largeLineCount, '      ')
    } finally { h.stop() }
  })

  for (const section of ['auto repairs', 'content validation']) {
    test(`${view} appends an entire large ${section} section`, async () => {
      const prefix = section === 'auto repairs' ? 'AUTO_REPAIR_LINE_' : 'VALIDATION_LINE_'
      // Isolate the caller's unbounded section append without creating hundreds
      // of thousands of unrelated reactive records or validation samples.
      const lines = Array.from({ length: largeLineCount }, (_, index) => `${prefix}${index}`)
      const overrides = section === 'auto repairs'
        ? { autoRepairUtils: { formatAutoRepairs: () => lines } }
        : { reportUtils: { formatDataValidation: () => lines } }
      const h = harness(view, overrides)
      try {
        const text = await exportedText(h)
        assertNumberedLines(text, prefix)
      } finally { h.stop() }
    })
  }

  test(`${view} still exports an old report without optional sections or repair panel`, async () => {
    const h = harness(view)
    try {
      h.page.report.value = {}
      const text = await exportedText(h)
      assert.match(text, /^单次迁移报告\nJob ID: 12345678-report-export\n/)
      assert.match(text, /=== 迁移概览 ===/)
      assert.match(text, /=== 数据内容校验 ===\n未启用/)
      assert.match(text, /^迁移开始时间：未记录$/m)
      assert.match(text, /^迁移结束时间：未记录$/m)
      assert.match(text, /^总耗时：—$/m)
      assert.match(text, /^预估传输量：—$/m)
      assert.doesNotMatch(text, /undefined|null|HISTORY_LINE_/)
    } finally { h.stop() }
  })

  test(`${view} keeps a repair history request failure visible and does not download a partial report`, async () => {
    const h = harness(view)
    try {
      h.page.repairPanel.value = { exportHistory: async () => { throw new Error('修复历史读取失败') } }
      await h.page.exportReport('txt')
      assert.deepEqual(h.messages, ['修复历史读取失败'])
      assert.deepEqual(h.downloads, [])
      assert.deepEqual(h.clicks, [])
      assert.deepEqual(h.revoked, [])
    } finally { h.stop() }
  })
}

test('report export waits for pending task timing and then includes the fetched values', async () => {
  let resolveTiming
  const h = harness('MigrationReportPanel', {
    api: { getDataMigrationJob: () => new Promise(resolve => { resolveTiming = resolve }) },
  })
  try {
    await h.page.loadReport()
    assert.equal(h.page.timingLoading.value, true)
    const exporting = h.page.exportReport('txt')
    await Vue.nextTick()
    assert.equal(h.page.exporting.value, true)
    assert.deepEqual(h.downloads, [])
    resolveTiming({ data: {
      job_id: jobID, status: 'done', created_at: '2026-10-26T08:00:00', finished_at: '2026-10-26T08:01:02',
    } })
    await exporting
    assert.equal(h.downloads.length, 1)
    assert.equal(h.page.exporting.value, false)
    const text = await h.downloads[0].text()
    assert.match(text, /^迁移开始时间：2026-10-26 08:00:00$/m)
    assert.match(text, /^迁移结束时间：2026-10-26 08:01:02$/m)
    assert.match(text, /^总耗时：1 分 2 秒$/m)
  } finally { h.stop() }
})

test('report export preserves the report and explicitly marks unavailable timing when its request fails', async () => {
  let rejectTiming
  const h = harness('MigrationReportPanel', {
    api: { getDataMigrationJob: () => new Promise((_, reject) => { rejectTiming = reject }) },
  })
  try {
    await h.page.loadReport()
    const exporting = h.page.exportReport('txt')
    rejectTiming(new Error('timing request failed'))
    await exporting
    assert.equal(h.page.timingUnavailable.value, true)
    assert.equal(h.page.exporting.value, false)
    assert.equal(h.downloads.length, 1)
    assert.deepEqual(h.messages, [])
    const text = await h.downloads[0].text()
    assert.match(text, /^迁移开始时间：时间信息暂不可用$/m)
    assert.match(text, /^迁移结束时间：时间信息暂不可用$/m)
    assert.match(text, /^总耗时：—$/m)
    assert.match(text, /=== 迁移概览 ===/)
  } finally { h.stop() }
})

test('switching tasks while export waits for timing prevents a mismatched download and allows the new export', async () => {
  const pending = []
  const h = harness('MigrationReportPanel', {
    api: { getDataMigrationJob: id => new Promise(resolve => pending.push({ id, resolve })) },
  })
  try {
    await h.page.loadReport()
    const oldExport = h.page.exportReport('txt')
    h.props.jobID = '87654321-next-task'
    await Vue.nextTick()
    assert.equal(pending[1].id, '87654321-next-task')
    pending[0].resolve({ data: { job_id: jobID, created_at: '2020-01-01T00:00:00', estimated_transfer_bytes: 6000 } })
    await oldExport
    assert.equal(h.page.exporting.value, false)
    assert.deepEqual(h.downloads, [])
    pending[1].resolve({ data: {
      job_id: '87654321-next-task', status: 'done', created_at: '2026-10-26T10:00:00', finished_at: '2026-10-26T10:00:10',
      estimated_transfer_bytes: 1500000,
    } })
    await Vue.nextTick()
    await h.page.exportReport('txt')
    assert.equal(h.downloads.length, 1)
    assert.equal(h.clicks[0].download, 'migration-report-87654321.txt')
    const text = await h.downloads[0].text()
    assert.match(text, /^Job ID: 87654321-next-task$/m)
    assert.match(text, /^迁移开始时间：2026-10-26 10:00:00$/m)
    assert.match(text, /^预估传输量：1\.5 MB$/m)
    assert.doesNotMatch(text, /2020-01-01|12345678-report-export|6 KB/)
  } finally { h.stop() }
})

for (const [field, prefix, label] of [
  ['source_ddl', 'SOURCE_DDL_LINE_', '源端表定义'],
  ['suggested_ddl', 'SUGGESTED_DDL_LINE_', '建议 DDL'],
]) {
  test(`category formatter preserves all lines of a large ${field}`, () => {
    const text = migrationReportUtils.formatReportCategories(failureReport({ [field]: numberedText(prefix) })).join('\n')
    assert.ok(text.includes(label))
    assertNumberedLines(text, prefix, largeLineCount, '      ')
  })
}

test('category formatter preserves all lines of a large compatibility routine DDL', () => {
  const report = emptyReport()
  report.compatibility_functions = {
    total: 1, success: 0, failed: 1, created: 0, reused: 0,
    items: [{ name: 'long_function', schema: 'app', status: 'failed', ddl: numberedText('FUNCTION_DDL_LINE_'), error: 'permission denied' }],
  }
  const text = migrationReportUtils.formatReportCategories(report).join('\n')
  assert.match(text, /函数 DDL：\n      FUNCTION_DDL_LINE_0\n/)
  assertNumberedLines(text, 'FUNCTION_DDL_LINE_', largeLineCount, '      ')
})

test('category formatter preserves a large source index definition and its complete source table DDL', () => {
  const report = emptyReport()
  const columns = Array.from({ length: largeLineCount }, (_, index) => `\`id\` /* INDEX_LINE_${index} */`).join(',\n')
  report.indexes = {
    total: 1, success: 0, failed: 1,
    items: [{
      name: 'idx_long', source_name: 'idx_long', stage: 'execute', error: 'index rejected',
      source_ddl: `CREATE TABLE \`source_table\` (\`id\` int, KEY \`idx_long\` (\n${columns}\n))`,
    }],
  }
  const text = migrationReportUtils.formatReportCategories(report).join('\n')
  assert.match(text, /源端失败索引定义（仅供参考，需适配目标库）：\n      KEY `idx_long` \(/)
  assert.match(text, /源端表定义（仅供参考，需适配目标库）：\n      CREATE TABLE `source_table`/)
  let seen = 0
  for (const match of text.matchAll(/^      `id` \/\* INDEX_LINE_(\d+) \*\/,?$/gm)) {
    assert.equal(Number(match[1]), seen % largeLineCount)
    seen++
  }
  assert.equal(seen, largeLineCount * 2, 'the isolated index and source table both retain every line')
})

for (const view of views) {
  test(`${view} exports MongoDB evidence and original errors without SQL repair or DDL`, async () => {
    const h = harness(view)
    try {
      h.page.report.value = {
        ...emptyReport(),
        mongo_preflight: {
          ready: false, write_mode: 'append', database: 'orders', tables: [
            { table: 'Order', collection: 'Order', status: 'failed', primary_key: ['Region', 'Id'], source_rows: 5, baseline: 11,
              added: 3, committed: 3, failed_batch: 2, error: '写入失败', warnings: ['精度超限时使用文本', '精度超限时使用文本'] },
            { table: 'Blocked', collection: 'Blocked', status: 'blocked', error: '集合不支持追加' },
          ],
        },
        rowCounts: [{ table: 'Order', src: 5, dst: 3, match: false }],
        data_issues: [{ table: 'Order', kind: 'copy_error', message: '写入失败', driver_error: { message: 'E11000 duplicate key', code: '11000' } }],
        warnings: [{ table: 'Order', column: 'Json', reason: '嵌套字段', count: 3 }],
      }
      h.page.repairPanel.value = { exportHistory() { assert.fail('MongoDB has no SQL repair history') } }
      const job = h.page.job ?? h.page.timingJob
      job.value = { job_id: jobID, status: 'failed', estimated_transfer_bytes: 555 }
      const text = await exportedText(h)
      assert.match(text, /^预估传输量：555 B$/m)
      const html = await exportedHtml(h)
      assert.match(html, /<dt>预估传输量<\/dt><dd>555 B<\/dd>/)
      for (const output of [text, html]) {
        assert.ok(output.includes('2 条明细 · 涉及 1 个集合'))
        assert.ok(output.includes('精度超限时使用文本'))
        assert.ok(output.includes('嵌套字段'))
      }
      assert.match(text, /=== 迁移告警汇总 ===[\s\S]*告警 · Order · 精度超限时使用文本\n告警 · Order.Json · 嵌套字段（3）/)
      assert.match(html, /精度超限时使用文本<\/td><td>—<\/td>/)
      assert.match(html, /嵌套字段<\/td><td>3<\/td>/)
      for (const detail of ['orders', '追加文档', 'Order → Order', 'Region、Id', '源行数 5', '追加前 11', '已提交 3', '新增文档 3',
        '失败批次 2', '不一致', '精度超限时使用文本', '集合不支持追加', 'E11000 duplicate key', '嵌套字段']) assert.ok(text.includes(detail), detail)
      assert.equal(text.split('写入失败').length, 2)
      assert.doesNotMatch(text, /DDL|触发器|自动修复|数据内容校验/)
    } finally { h.stop() }
  })
}

test('MongoDB preview renders partial eligibility, warnings and blocking errors before submission', async () => {
  const { descriptor } = parse(readFileSync(new URL('../src/components/MongoMigrationPanel.vue', import.meta.url), 'utf8'))
  const script = compileScript(descriptor, { id: 'mongo-preview', inlineTemplate: true })
  const { outputText } = ts.transpileModule(script.content, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  const context = { exports: {}, require(id) {
    if (id === 'vue') return Vue
    if (id === '@/utils/migrationReport') return migrationReportUtils
    if (id === './MigrationOriginalError.vue') return { default: MigrationOriginalError }
    if (id === './MigrationWarningsTable.vue') return { default: { render: () => null } }
    return {}
  } }
  vm.runInNewContext(outputText, context)
  const result = { ready: false, database: 'inventory', write_mode: 'append', tables: [
    { table: 'Products', collection: 'Products', status: 'ready', source_rows: 9, baseline: 6, warnings: ['无主键表重试可能重复'] },
    { table: 'Blocked', collection: 'Blocked', status: 'blocked', error: '集合元数据读取失败' },
  ] }
  const app = Vue.createSSRApp(context.exports.default, { result })
  app.use(Arco.default ?? Arco)
  const html = await renderToString(app)
  assert.doesNotMatch(html, /预估传输量/)
  const job = { status: 'cancelled', estimated_transfer_bytes: 1000 }
  const completed = Vue.createSSRApp(context.exports.default, { result, job, report: emptyReport() })
  completed.use(Arco.default ?? Arco)
  assert.match(await renderToString(completed), /预估传输量\s*<strong>1 KB<\/strong>/)
  for (const detail of ['部分可执行', 'inventory', '追加文档', '可执行 1，阻止 1', 'Products', '无主键表重试可能重复', 'Blocked', '集合元数据读取失败']) {
    assert.ok(html.includes(detail), detail)
  }
  const { tables } = migrationReportUtils.mongoMigrationSummary(result)
  assert.equal(tables[0].idSource, '自动生成 ObjectId')
  assert.equal(tables[0].before, 6)
  assert.equal(tables[1].source, '—')
})

function htmlHistory(lines) {
  return { total: 0, attention: 0, records: [], attempts: [{ name: '执行记录', status: '执行成功', lines }] }
}

async function exportedHtml(h) {
  const index = h.downloads.length
  await h.page.exportReport()
  assert.deepEqual(h.messages, [])
  assert.equal(h.downloads.length, index + 1)
  assert.equal(h.downloads[index].type, 'text/html;charset=utf-8')
  assert.deepEqual(h.clicks[index], { href: 'blob:report-export', download: 'migration-report-12345678.html' })
  assert.equal(h.revoked[index], 'blob:report-export')
  const html = await h.downloads[index].text()
  const opened = html.match(/<details\b[^>]*\bopen\b[^>]*>/g)
  assert.deepEqual(opened, ['<details class="section" id="overview" open>'])
  return html
}

for (const view of views) {
  test(`${view} defaults to offline HTML even after a TXT export and includes every page`, async () => {
    const h = harness(view)
    try {
      const job = { job_id: jobID, created_at: '2026-12-01T10:00:00', finished_at: '2026-12-01T11:00:01', status: 'done' }
      if (h.page.job) h.page.job.value = job
      else h.page.timingJob.value = job
      const report = h.page.report.value
      report.tables = { total: 15, success: 15, failed: 0, items: [] }
      report.rowCounts = Array.from({ length: 15 }, (_, i) => ({ table: '表_' + i, src: 5, dst: 5, match: true }))
      report.dataValidation = { status: 'passed', tables: [] }

      const html = await exportedHtml(h)
      assert.match(html, /^<!doctype html>/i)
      assert.match(html, /<meta charset="utf-8">/)
      assert.match(html, /<title>DBGold 迁移报告 · 12345678-report-export<\/title>/)
      assert.match(html, /position:sticky/)
      assert.match(html, /@media print[\s\S]*details:not\(\[open\]\)[\s\S]*max-height:none;overflow:visible/)
      assert.match(html, /<details class="section" id="counts"><summary>/)
      assert.doesNotMatch(html, /id="(?:warnings|failures|repairs|history)"/)
      assert.match(html, /<table>/)
      assert.doesNotMatch(html, /<script|<link| src=|href="(?!#)/i)
      for (const [, anchor] of html.matchAll(/href="#([^"]+)"/g)) assert.ok(html.includes(`id="${anchor}"`))
      for (const detail of ['导出时间', '2026-12-01 10:00:00', '1 小时 0 分 1 秒', '迁移概览', '全部成功',
        '全量校验通过', '已核对 15 张表', '表_14']) assert.ok(html.includes(detail), detail)
      assert.equal((html.match(/<td>表_\d+<\/td>/g) || []).length, 15)
      await h.page.exportReport('txt')
      assert.equal(h.downloads[1].type, 'text/plain;charset=utf-8')
      const txt = await h.downloads[1].text()
      assert.match(txt, /^单次迁移报告\n/)
      assert.doesNotMatch(txt, /=== 迁移告警/)
      await exportedHtml(h)
    } finally { h.stop() }
  })

  test(`${view} HTML escapes all report text and preserves errors, original SQL, samples, plans and history`, async () => {
    const h = harness(view)
    try {
      const attack = '</pre><script>alert(1)</script><img src=x onerror="go()">'
      const report = failureReport({
        name: '订单<&>', error: '执行失败 ' + attack, driver_error: { message: '数据库错误 <bad>', code: '321', sql_state: '42000' },
        ddl: "CREATE TABLE orders (\n  label TEXT DEFAULT 'A&B'\n);", source_ddl: '原始定义 "orders"',
        suggestion: '保留换行', suggested_ddl: '建议 SQL <改名>', column_renames: [{ source: 'ID', target: 'ID_2' }],
      })
      report.tables.total = 2
      report.tables.success = 1
      report.xugu_trim_trailing_spaces = true
      report.warnings = [{ table: '订单', column: '备注', reason: attack, count: 2, source_ddl: 'CHECK (price > 0)' }]
      report.auto_repairs = [{ table: 'T', target_table: 't', source: 'FROM', target: 'FROM_1', reason: '关键字', status: 'applied' }]
      report.preflight = { ready: false, can_start: true, issues: [{ severity: 'error', object: { kind: 'metadata', name: '计划' }, reason: '准备阶段失败' }] }
      report.partition_migration = { tables: [{ source_table: 'T', target_table: 't', baseline: { dst_p: 8 },
        committed_rows: 3, source_rows: { src_p: 4 }, target_rows: { dst_p: 11 }, plan: { statements: [{ SQL: '分区 SQL ' + attack }] } }] }
      report.native_schema = { categories: [], inventory: [{ name: '达梦清单' }] }
      report.rowCounts = [{ table: 'T', src: 4, dst: 3, match: false }]
      report.data_issues = [{ table: 'T', kind: 'row_count_mismatch' }, { table: '未知表', kind: 'row_count_error', message: '读取超时' }]
      report.dataValidation = { status: 'mismatch', tables: [{
        source_table: 'T', target_table: 't', status: 'mismatch', source_rows: 4, target_rows: 3, missing_rows: 1, changed_rows: 1,
        extra_rows: 0, duplicate_keys: 0, samples: [{ type: 'changed', key_hash: 'sample-hash', fields: [
          { column: '备注', source: { text: '原始<值>' }, target: { text: '新值' } },
        ] }],
      }] }
      h.page.report.value = report
      h.page.repairPanel.value = { exportHtmlHistory: async () => htmlHistory(['修复 SQL\n  ' + attack]) }
      const html = await exportedHtml(h)
      assert.doesNotMatch(html, /<script|<img|<bad>|<值>|<改名>/i)
      assert.match(html, /id="validation">[\s\S]*?<\/table><\/div><details class="object">[\s\S]*?差异样本/)
      assert.match(html, /id="history">[\s\S]*?<details class="object">[\s\S]*?修复 SQL/)
      for (const detail of ['部分失败', '订单&lt;&amp;&gt;', '执行失败 &lt;/pre&gt;&lt;script&gt;', '数据库错误 &lt;bad&gt;', 'SQLSTATE：42000',
        'CREATE TABLE orders (\n  label TEXT DEFAULT &#39;A&amp;B&#39;\n);', '原始定义 &quot;orders&quot;', '建议 SQL &lt;改名&gt;', 'ID → ID_2',
        '半角空格', 'CHECK (price &gt; 0)', 'FROM_1', '准备阶段失败', '部分可执行', '分区 SQL &lt;/pre&gt;', 'dst_p', '已提交 3 行', '达梦清单',
        '1 张行数不一致', '读取超时', '内容不一致', 'sample-hash', '原始&lt;值&gt;', '修复 SQL\n  &lt;/pre&gt;']) assert.ok(html.includes(detail), detail)
      assert.match(html, /<td>未知表<\/td><td>—<\/td><td>—<\/td>/)
    } finally { h.stop() }
  })

  test(`${view} HTML keeps the MongoDB collection layout separate from SQL objects`, async () => {
    const h = harness(view)
    try {
      h.page.report.value = {
        mongo_preflight: { ready: true, database: 'orders', write_mode: 'append', tables: [{
          table: 'Order', collection: '订单', primary_key: ['Region', 'Id'], status: 'failed', source_rows: 4, baseline: 10,
          committed: 3, added: 3, failed_batch: 2, warnings: ['精度告警'], error: '写入失败 <文档>',
        }] },
        rowCounts: [{ table: 'Order', src: 4, dst: 3, match: false }],
        data_issues: [{ table: 'Order', kind: 'copy_error', message: '写入失败 <文档>', driver_error: { message: 'E11000 duplicate key' } }],
      }
      h.page.repairPanel.value = { exportHtmlHistory: () => assert.fail('MongoDB must not load SQL repair history') }
      const html = await exportedHtml(h)
      for (const detail of ['MongoDB 集合迁移与数量核对', '追加文档', 'Order → 订单', 'Region、Id', '追加前文档', '<td>10</td>',
        '失败批次 2', '不一致', '精度告警', 'E11000 duplicate key', '写入失败 &lt;文档&gt;']) assert.ok(html.includes(detail), detail)
      assert.equal(html.split('写入失败').length, 2)
      assert.match(html, /id="errors">[\s\S]*?<details class="object">[\s\S]*?E11000/)
      assert.doesNotMatch(html, /DDL|触发器|自动修复|数据内容校验/)
    } finally { h.stop() }
  })

  test(`${view} HTML handles legacy reports, duplicate clicks and repair history errors`, async () => {
    const h = harness(view)
    try {
      h.page.report.value = {}
      const html = await exportedHtml(h)
      assert.match(html, /未记录/)
      assert.match(html, /未启用/)
      assert.match(html, /<dt>预估传输量<\/dt><dd>—<\/dd>/)
      assert.doesNotMatch(html, /undefined|null|对象修复与执行历史/)
      let rejectHistory, requests = 0
      h.page.repairPanel.value = { exportHtmlHistory: () => new Promise((_, reject) => { requests++; rejectHistory = reject }) }
      const first = h.page.exportReport()
      await h.page.exportReport('txt')
      assert.equal(requests, 1)
      rejectHistory(new Error('读取修复记录失败'))
      await first
      assert.deepEqual(h.messages, ['读取修复记录失败'])
      assert.equal(h.downloads.length, 1)
      h.messages.length = 0
      h.page.repairPanel.value = null
      await exportedHtml(h)
    } finally { h.stop() }
  })

  test(`${view} does not export an old HTML report after switching jobs`, async () => {
    const h = harness(view)
    try {
      let finish
      h.page.repairPanel.value = { exportHtmlHistory: () => new Promise(resolve => { finish = resolve }) }
      const pending = h.page.exportReport()
      if (h.page.job) h.route.params.jobId = 'next-task'
      else h.props.jobID = 'next-task'
      await Vue.nextTick()
      finish(htmlHistory(['previous job']))
      await pending
      assert.deepEqual([h.downloads, h.clicks, h.messages], [[], [], []])
    } finally { h.stop() }
  })
}

test('HTML waits for timing and still exports when it is unavailable', async () => {
  let reject
  const h = harness('MigrationReportPanel', {
    api: { getDataMigrationJob: () => new Promise((_, fail) => { reject = fail }) },
  })
  try {
    await h.page.loadReport()
    const pending = exportedHtml(h)
    await Vue.nextTick()
    assert.equal(h.page.exporting.value, true)
    assert.equal(h.downloads.length, 0)
    reject(new Error('load failed'))
    const html = await pending
    assert.match(html, /时间信息暂不可用/)
    assert.equal(h.page.exporting.value, false)
  } finally { h.stop() }
})

test('HTML preserves every line of a large DDL and repair history as text blocks', async () => {
  const h = harness('MigrationReportPanel')
  try {
    h.page.report.value = failureReport({ ddl: numberedText('DDL_LINE_') })
    h.page.repairPanel.value = { exportHtmlHistory: async () => htmlHistory(Array.from({ length: largeLineCount }, (_, i) => 'REPAIR_LINE_' + i)) }
    const html = await exportedHtml(h)
    for (const prefix of ['DDL_LINE_', 'REPAIR_LINE_']) {
      const block = Array.from(html.matchAll(/<pre><code>([\s\S]*?)<\/code><\/pre>/g), m => m[1]).find(text => text.startsWith(prefix))
      assertNumberedLines(block, prefix)
    }
  } finally { h.stop() }
})

test('HTML includes every failed object beyond the argument limit', async () => {
  const h = harness('DataMigrationJobDetailView')
  try {
    const count = 50000
    h.page.report.value.tables = { total: count, success: 0, failed: count,
      items: Array.from({ length: count }, (_, i) => ({ name: 'FAILED_OBJECT_' + i, error: '拒绝访问', stage: 'execute', ddl: 'CREATE TABLE t' + i + ' (id INT)' })),
    }
    const html = await exportedHtml(h)
    let seen = 0
    for (const match of html.matchAll(/FAILED_OBJECT_(\d+)/g)) assert.equal(Number(match[1]), seen++)
    assert.equal(seen, count)
    assert.ok(html.includes('CREATE TABLE t49999 (id INT)'))
  } finally { h.stop() }
})

test('HTML stays below 1 MB for 2,525 tables and 18,084 objects without losing any affected object', async () => {
  const h = harness('MigrationReportPanel')
  try {
    const { formatHtmlRepairHistory } = loadRepairUtils()
    const report = emptyReport()
    report.tables = { total: 2525, success: 2525, failed: 0, items: [] }
    report.rowCounts = Array.from({ length: 2525 }, (_, i) => ({ table: 'test_table_' + i, src: i, dst: i, match: true }))
    const records = Array.from({ length: 18084 }, (_, i) => {
      const status = i < 3 ? 'failed' : i < 5 ? 'blocked' : 'succeeded'
      return { version: 1, object: {
        id: 'idx' + i, kind: 'index', name: 'IDX_' + i, status, original_status: status,
        ddl: i < 5 ? 'SQL for affected index ' + i : 'REDUNDANT_DDL',
        original_error: i < 5 ? '数据库错误 ' + i : '', column_mapping: i < 5 ? { id: 'ID' } : { skip: 'REDUNDANT_MAPPING' },
      } }
    })
    h.page.report.value = report
    h.page.repairPanel.value = {
      exportHistory: () => assert.fail('HTML must not generate the full TXT history'),
      exportHtmlHistory: async () => formatHtmlRepairHistory(records, [], report),
    }
    const html = await exportedHtml(h)
    assert.ok(h.downloads[0].size < 1_000_000)
    assert.doesNotMatch(html, /REDUNDANT_|id="history"/)
    assert.match(html, /5 项待处理/)
    assert.equal((html.match(/待修复/g) || []).length, 3)
    assert.equal((html.match(/依赖阻塞/g) || []).length, 2)
    for (let i = 0; i < 5; i++) {
      assert.ok(html.includes('SQL for affected index ' + i))
      assert.ok(html.includes('数据库错误 ' + i))
    }
    let count = 0
    for (const [, name, src, dst] of html.matchAll(/<td>test_table_(\d+)<\/td><td>([\d,]+)<\/td><td>([\d,]+)<\/td>/g)) {
      assert.equal(Number(name), count)
      assert.equal(src, count.toLocaleString('zh-CN'))
      assert.equal(dst, src)
      count++
    }
    assert.equal(count, 2525)
  } finally { h.stop() }
})
