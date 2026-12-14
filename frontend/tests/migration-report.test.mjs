import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { createSSRApp, h } from 'vue'
import { parse } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'
import { createCompatibilityPanel } from './helpers/compatibility-functions.mjs'
import { loadMigrationReportExport, migrationDataIssueUtils, migrationReportUtils } from './helpers/migration-report.mjs'
import { autoRepairUtils } from './helpers/auto-repairs.mjs'

const { failureStage, describeFailure, categoryPresentation, compatibilityReportGroups, reportCategories, formatReportCategories, sourceIndexDefinition, migrationReportPreflightPanel, migrationPGPreflight, pgMySQLPreparationFailures } = migrationReportUtils
const empty = () => ({ total: 0, success: 0, failed: 0, items: [] })
const failure = overrides => ({ name: 'idx_orders', ddl: '', error: 'index error', ...overrides })

test('comment warnings identify tables and columns in the exported report', () => {
  const lines = migrationReportUtils.formatReportWarnings([
    { table: 'Orders', column: '', reason: '表注释已从 2049 字符截断到 2048 字符', count: 1 },
    { table: 'Orders', column: 'Id', reason: '列注释已从 1025 字符截断到 1024 字符', count: 1 },
  ])
  assert.equal(lines[1], 'Orders: 表注释已从 2049 字符截断到 2048 字符（1）')
  assert.equal(lines[2], 'Orders.Id: 列注释已从 1025 字符截断到 1024 字符（1）')
})

test('preflight failures describe the failed object without implying a task-wide stop', () => {
  const result = describeFailure(failure({ stage: 'preflight' }), 'tables')
  assert.equal(result.stageLabel, '迁移预检失败')
  assert.match(result.emptyDDLMessage, /尚未执行该对象的目标写入/)
})

test('dependency skips and task termination have distinct explanations', () => {
  const skipped = describeFailure(failure({ stage: 'dependency' }))
  assert.equal(skipped.stageLabel, '依赖对象失败，已跳过')
  assert.match(skipped.emptyDDLMessage, /未执行该对象/)
  const stopped = describeFailure(failure({ stage: 'task' }))
  assert.equal(stopped.stageLabel, '任务级错误，迁移已终止')
  assert.match(stopped.emptyDDLMessage, /此前已成功提交/)
})
const compatibilityFunctionSignatures = [
  ['get_uuid', 'get_uuid()'],
  ['auto_increase_itemid', 'auto_increase_itemid()'],
  ['count_rows', 'count_rows(table_name varchar, owner varchar DEFAULT NULL)'],
  ['fun_getpy', 'fun_getpy(p_name varchar)'],
  ['convertguid', 'convertguid(p_newguid varchar, p_instr varchar)'],
  ['convertguidlist', 'convertguidlist(p_newguid varchar, p_instr varchar)'],
  ['getcategoryinfopubcount', 'getcategoryinfopubcount(p_categorynum varchar, p_infostatuscode integer, p_startdate timestamp without time zone, p_enddate timestamp without time zone)'],
  ['getscore', 'getscore(p_infoid varchar)'],
  ['getcategoryscore', 'getcategoryscore(p_userguid varchar, p_fromdate date, p_todate date)'],
  ['getchildoulist', 'getchildoulist(p_rootid varchar)'],
  ['inter_arry', 'inter_arry(p_seta varchar, p_setb varchar)'],
  ['sec_to_dhm', 'sec_to_dhm(p_sec bigint)'],
  ['selectallusercount', 'selectallusercount()'],
  ['stuff', 'stuff(p_old varchar, p_start integer, p_length integer, p_replace varchar)'],
]
function report(indexes) {
  const result = { rowCounts: [] }
  for (const key of ['tables', 'data', 'primaryKeys', 'views', 'indexes', 'constraints', 'sequences', 'comments', 'triggers']) result[key] = empty()
  result.indexes = indexes
  return result
}

test('PG to MySQL preparation keeps unique plan-only blockers without changing outcome counts', () => {
  const r = report(empty())
  r.tables = { total: 3, success: 2, failed: 1, items: [failure({ name: 'Orders', table: 'Orders', error: 'unsupported index', stage: 'preflight' })] }
  r.views = { total: 1, success: 0, failed: 1, items: [failure({ name: 'order_view', source_name: 'Order_View', object_kind: 'view', error: 'unsupported view' })] }
  const issue = (object, reason, others) => ({ object, reason, severity: 'error', ...others })
  const childBlock = issue({ kind: 'index', table: 'Returns', name: 'fast' }, 'unsupported index', { definition: 'CREATE INDEX fast' })
  r.preflight = {
    kind: 'pg_mysql', ready: false, can_start: true,
    issues: [
      issue({ kind: 'index', table: 'Orders', name: 'fast' }, 'unsupported index'),
      issue({ kind: 'view', name: 'Order_View' }, 'unsupported view'),
      childBlock,
      { ...childBlock, reason: ' unsupported index ' },
      issue({ kind: 'metadata', name: '目标 DDL' }, 'metadata failed'),
      issue({ kind: 'table', name: 'Orders' }, 'identifier changed', { severity: 'warning' }),
    ],
  }
  const rows = reportCategories(r)
  const details = pgMySQLPreparationFailures(r, rows)
  assert.deepEqual(Array.from(details, ({ name, item }) => [name, item.error]), [
    ['Returns.fast', 'unsupported index'], ['目标 DDL', 'metadata failed'],
  ])
  assert.equal(details[0].item.source_ddl, 'CREATE INDEX fast')
  assert.equal(rows.find(row => row.key === 'tables').failed, 1)
  assert.equal(rows.find(row => row.key === 'tables').success, 2)
})

test('report display hides legacy MySQL plans while exports and other compatibility panels keep their saved plans', () => {
  const mysql = { ready: false }
  const oracle = { kind: 'pg_oracle', ready: true }
  const cross = { kind: 'cross', ready: true }
  for (const [savedReport, visible, exported] of [
    [{ preflight: mysql }, null, mysql],
    [{ pg_oracle_preflight: oracle }, oracle, oracle],
    [{ cross_preflight: cross, preflight: mysql }, cross, cross],
  ]) {
    assert.equal(migrationReportPreflightPanel(savedReport), visible)
    assert.equal(migrationPGPreflight(savedReport), exported)
    assert.equal(pgMySQLPreparationFailures(savedReport, []).length, 0)
  }
})

test('fully failed categories are red in the overview and keep their counts and failure stages in exports', () => {
  const r = report(empty())
  const counts = { tables: 621, primaryKeys: 441, views: 20, indexes: 113, constraints: 6, comments: 2522 }
  for (const [key, total] of Object.entries(counts)) r[key] = { total, success: 0, failed: total, items: [] }
  r.tables.items = [failure({ name: 'orders', stage: 'execute', error: 'target rejected DDL' })]
  r.views.items = [failure({ name: 'orders_view', stage: 'dependency', error: 'orders failed' })]

  const rows = reportCategories(r)
  const exported = formatReportCategories(r).join('\n')
  assert.match(exported, /原始报告记录失败 3723 项/)
  for (const [key, total] of Object.entries(counts)) {
    const row = rows.find(row => row.key === key)
    assert.equal(row.statusLabel, '全部失败')
    assert.equal(row.statusColor, 'red')
    assert.equal(row.total, total)
    assert.equal(row.success, 0)
    assert.equal(row.failed, total)
    assert.match(exported, new RegExp(`${row.label}\\s+总计 ${total}\\s+成功 0\\s+失败 ${total}\\s+状态：全部失败`))
  }
  assert.equal(rows.find(row => row.key === 'data').statusLabel, '无对象')
  assert.match(exported, /失败阶段：DDL 执行失败/)
  assert.match(exported, /失败阶段：依赖对象失败，已跳过/)
})

test('partial, unknown and pending results keep their category statuses', () => {
  const r = report({ total: 3, success: 0, failed: 2, items: [] })
  r.tables = { total: 2, total_unknown: true, success: 0, failed: 2, items: [] }
  r.triggers = { total: 3, success: 0, failed: 2, items: [] }
  r.trigger_migration_enabled = true

  const rows = reportCategories(r)
  for (const [key, label] of [['indexes', '部分失败'], ['tables', '对象总数未知'], ['triggers', '部分失败，待执行1个']]) {
    const row = rows.find(row => row.key === key)
    assert.equal(row.statusLabel, label)
    assert.equal(row.statusColor, 'orange')
  }
  r.triggers.failed = 3
  const triggers = reportCategories(r).find(row => row.key === 'triggers')
  assert.equal(triggers.statusLabel, '全部失败')
  assert.equal(triggers.statusColor, 'red')
})

test('view-only reports retain successful executions in the totals and show only failed views in failure details', () => {
  const r = report(empty())
  const success = { name: 'view_created', ddl: 'CREATE VIEW view_created AS SELECT 1', error: '' }
  const failed = { name: 'view_failed', ddl: 'CREATE VIEW view_failed AS SELECT 2', stage: 'validation', error: 'target reports INVALID' }
  for (const [items, failures] of [[[success], 0], [[success, failed], 1]]) {
    r.views = { total: items.length, success: 1, failed: failures, items }
    const rows = reportCategories(r)
    const views = rows.find(row => row.key === 'views')
    assert.equal(views.success, 1)
    assert.equal(views.failed, failures)
    assert.deepEqual([...views.items].map(item => item.name), failures ? ['view_failed'] : [])
    assert.deepEqual([...migrationReportUtils.originalFailureDetails(rows)].map(entry => entry.name), failures ? ['view_failed'] : [])
    const exported = formatReportCategories(r).join('\n')
    assert.doesNotMatch(exported, /view_created/)
    if (failures) {
      assert.equal(views.items[0].stageLabel, '目标视图有效性校验失败')
      assert.match(exported, /失败阶段：目标视图有效性校验失败/)
      assert.match(exported, /CREATE VIEW view_failed AS SELECT 2/)
    }
    assert.equal(r.views.items[0], success)
  }
})

test('original failure details include only failed compatibility routines and counted categories', () => {
  const r = report({ total: 4, success: 2, failed: 2, items: null })
  r.compatibility_functions = { total: 4, success: 2, created: 1, reused: 1, failed: 2, items: [
    { name: 'helper', status: 'created' }, { name: 'existing', status: 'reused' },
    { schema: 'public', name: 'convert', signature: 'convert(text)', status: 'failed', error: 'function error' },
    { schema: 'public', name: 'sync', kind: 'procedure', status: 'failed', error: 'procedure error' },
  ] }
  r.trigger_adaptation = { recorded: true, total: 5, success: 0, failed: 5, blocked: 0, pending: 0, unknown: 0 }
  const entries = migrationReportUtils.originalFailureDetails(reportCategories(r))
  assert.equal(entries.length, 3)
  assert.equal(entries[0].category, '索引')
  assert.equal(entries[0].missing, 2)
  assert.equal(entries[1].category, '兼容函数')
  assert.equal(entries[1].name, 'public.convert(text)')
  assert.equal(entries[2].category, '兼容存储过程')
  assert.equal(entries[2].item.error, 'procedure error')
})

for (const [label, category] of [
  ['new metadata failure', { total: 0, total_unknown: true, success: 0, failed: 1, items: [failure({ name: '元数据读取', stage: 'metadata' })] }],
  ['legacy metadata failure', { total: 1, success: 0, failed: 1, items: [failure({ name: '元数据读取' })] }],
]) {
  test(`${label} shows unknown object counts and preserves failure event count`, () => {
    const r = report(category)
    const row = reportCategories(r).find(row => row.key === 'indexes')
    assert.equal(row.totalLabel, '未知')
    assert.equal(row.failedLabel, '未知')
    assert.equal(row.failed, 1)
    assert.equal(row.statusLabel, '元数据读取失败')
    assert.equal(row.items[0].stageLabel, '元数据读取失败')
    assert.match(row.items[0].emptyDDLMessage, /尚未生成目标 DDL/)
    const text = formatReportCategories(r).join('\n')
    assert.match(text, /索引\s+总计 未知\s+成功 0\s+失败 未知\s+状态：元数据读取失败/)
    assert.match(text, /失败阶段：元数据读取失败/)
    assert.doesNotMatch(text, /索引\s+总计 1/)
  })
}

function knownMetadataSequenceReport() {
  const r = report(empty())
  r.sequences = {
    total: 34, success: 30, failed: 4,
    items: [2017, 2018, 2019, 2020].map(year => failure({
      name: `SQ_CODE_MAIN_${year}`, source_name: `SQ_CODE_MAIN_${year}`,
      table: `CODE_MAIN_${year}`, stage: 'metadata', error: `源序列 SQ_CODE_MAIN_${year} 不存在或当前账号不可见`,
    })),
  }
  return r
}

test('individual sequence metadata failures retain known totals, detail stages and exported counts', () => {
  const r = knownMetadataSequenceReport()
  const row = reportCategories(r).find(row => row.key === 'sequences')
  assert.equal(row.totalLabel, '34')
  assert.equal(row.success, 30)
  assert.equal(row.failedLabel, '4')
  assert.equal(row.failed, 4)
  assert.equal(row.statusLabel, '部分失败')
  assert.equal(row.statusColor, 'orange')
  assert.equal(row.items.length, 4)
  for (const item of row.items) {
    assert.equal(item.stageLabel, '元数据读取失败')
    assert.match(item.emptyDDLMessage, /尚未生成目标 DDL/)
  }
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /序列\s+总计 34\s+成功 30\s+失败 4\s+状态：部分失败/)
  assert.equal((text.match(/失败阶段：元数据读取失败/g) || []).length, 4)
  assert.doesNotMatch(text, /序列[^\n]*未知/)
  for (const item of r.sequences.items) {
    assert.ok(text.includes(item.name))
    assert.ok(text.includes(item.error))
  }
})

for (const view of ['MigrationReportPanel', 'DataMigrationJobDetailView']) {
  test(`${view} presents and exports the known 34/30/4 sequence counts`, async () => {
    const scope = Vue.effectScope()
    try {
      const { descriptor } = parse(readFileSync(new URL(`../src/views/${view}.vue`, import.meta.url), 'utf8'))
      const fields = view === 'MigrationReportPanel' ? 'report, tableRows, exportReport' : 'report, job, categoryRows, exportReport'
      const downloads = []
      const context = {
        exports: {}, Blob, defineProps: () => ({ jobID: 'known-sequences' }), defineEmits: () => () => {}, defineExpose() {},
        URL: { createObjectURL: blob => { downloads.push(blob); return 'blob:known-sequences' }, revokeObjectURL() {} },
        document: { createElement: () => ({ click() {} }) },
        require: id => {
          if (id === 'vue') return { ...Vue, onMounted() {}, onUnmounted() {} }
          if (id === 'vue-router') return { useRoute: () => ({ params: { jobId: 'known-sequences' } }), useRouter: () => ({}) }
          if (id === '@/utils/migrationDataIssues') return migrationDataIssueUtils
          if (id === '@/utils/migrationReport') return migrationReportUtils
          if (id === '@/utils/migrationReportExport') return loadMigrationReportExport(context)
          if (id === '@/utils/autoRepairs') return autoRepairUtils
          if (id === '@/api/migration' || id === '@/utils/clipboard') return {}
          if (id === '@arco-design/web-vue') return { Message: { error: message => assert.fail(message), success() {} } }
          throw new Error(`Unexpected report import ${id}`)
        },
      }
      scope.run(() => vm.runInNewContext(ts.transpileModule(`${descriptor.scriptSetup.content}\nexport { ${fields} };`, {
        compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
      }).outputText, context))
      const panel = context.exports
      panel.report.value = knownMetadataSequenceReport()
      if (panel.job) panel.job.value = { job_id: 'known-sequences' }
      const row = (panel.tableRows ?? panel.categoryRows).value.find(row => row.key === 'sequences')
      assert.equal(row.totalLabel, '34')
      assert.equal(row.success, 30)
      assert.equal(row.failedLabel, '4')
      assert.equal(row.statusLabel, '部分失败')
      await panel.exportReport('txt')
      assert.equal(downloads.length, 1)
      const text = await downloads[0].text()
      assert.match(text, /序列\s+总计 34\s+成功 30\s+失败 4\s+状态：部分失败/)
      assert.equal((text.match(/失败阶段：元数据读取失败/g) || []).length, 4)
      assert.doesNotMatch(text, /序列[^\n]*未知/)
    } finally { scope.stop() }
  })
}

for (const [label, identity] of [
  ['table identity', { table: 'Orders' }],
  ['source object identity', { source_name: '元数据读取' }],
  ['target object identity', { target_name: 'MetadataReadObject' }],
]) {
  test(`a real object named 元数据读取 with ${label} does not imply unknown category counts`, () => {
    const r = report({ total: 3, success: 2, failed: 1, items: [failure({ name: '元数据读取', stage: 'metadata', ...identity })] })
    const row = reportCategories(r).find(row => row.key === 'indexes')
    assert.equal(row.totalLabel, '3')
    assert.equal(row.failedLabel, '1')
    assert.equal(row.statusLabel, '部分失败')
    assert.equal(row.items[0].stageLabel, '元数据读取失败')
    assert.match(formatReportCategories(r).join('\n'), /索引\s+总计 3\s+成功 2\s+失败 1\s+状态：部分失败/)
  })
}

test('explicit total_unknown false trusts known counts even for a legacy metadata label', () => {
  const r = report({ total: 1, total_unknown: false, success: 0, failed: 1, items: [failure({ name: '元数据读取', stage: 'metadata' })] })
  const row = reportCategories(r).find(row => row.key === 'indexes')
  assert.equal(row.totalLabel, '1')
  assert.equal(row.failedLabel, '1')
  assert.equal(row.failed, 1)
  assert.equal(row.items[0].stageLabel, '元数据读取失败')
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /索引\s+总计 1\s+成功 0\s+失败 1/)
  assert.doesNotMatch(text, /索引[^\n]*未知/)
})

test('unsupported objects retain known counts and source-only DDL is clearly separated', () => {
  const ddl = 'CREATE TABLE `Orders` (`id` int, KEY `idx_expr` ((abs(`id`))))'
  const item = failure({ name: 'idx_expr', table: 'Orders', stage: 'unsupported', source_ddl: ddl })
  const r = report({ total: 5, success: 4, failed: 1, items: [item] })
  const row = reportCategories(r).find(row => row.key === 'indexes')
  assert.equal(row.totalLabel, '5')
  assert.equal(row.failedLabel, '1')
  assert.equal(row.items[0].stageLabel, '不支持自动转换')
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /所属表：Orders/)
  assert.match(text, /源端表定义（仅供参考，需适配目标库）：/)
  assert.ok(text.includes(ddl))
  assert.match(text, /目标 DDL：该对象暂不支持自动转换，未生成目标 DDL。/)
  assert.doesNotMatch(text, /元数据读取失败/)
})

test('execution, generic no-DDL and legacy cases are not misclassified as metadata failures', () => {
  assert.equal(describeFailure(failure({ stage: 'execute' })).stageLabel, 'DDL 执行失败')
  assert.equal(describeFailure(failure({})).emptyDDLMessage, '未记录 DDL。')
  assert.equal(failureStage(failure({ name: '元数据读取', stage: 'execute' })), 'execute')
  assert.equal(failureStage(failure({ name: '元数据读取', ddl: 'CREATE INDEX idx ON t(id)' })), undefined)
  const r = report({ total: 2, success: 1, failed: 1, items: [failure({ stage: 'execute', ddl: 'CREATE INDEX idx ON t(id)' })] })
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /失败阶段：DDL 执行失败/)
  assert.match(text, /目标 DDL：\n\s+CREATE INDEX idx ON t\(id\)/)
  assert.doesNotMatch(text, /未知|元数据读取失败/)
})

test('unknown counts without metadata details are never labeled successful', () => {
  assert.equal(categoryPresentation({ ...empty(), total_unknown: true }).statusLabel, '对象总数未知')
})

test('data failures retain column diagnostics and use their category for legacy stages', () => {
  const error = 'pq: numeric field overflow\nSQLSTATE: 22003\nDetail: A field with precision 8, scale 2 must round to an absolute value less than 10^6.\nWhere: COPY cg_purchasebudgetandou, line 42, column Amount: "1000000"'
  const r = report(empty())
  r.data = { total: 1, success: 0, failed: 1, items: [failure({ name: 'cg_purchasebudgetandou', error })] }
  const row = reportCategories(r).find(row => row.key === 'data')
  assert.equal(row.statusLabel, '数据待核对')
  assert.equal(row.statusColor, 'orange')
  const item = row.items[0]
  assert.equal(item.stageLabel, '数据待核对')
  assert.equal(item.showTargetDDL, false)
  assert.equal(item.error, error)
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /失败阶段：数据待核对/)
  assert.ok(text.includes(error))
  assert.doesNotMatch(text, /目标 DDL：|失败阶段未记录/)
})

test('data failures preserve recorded stages and target DDL when available', () => {
  const r = report(empty())
  r.data = { total: 1, success: 0, failed: 1, items: [failure({ stage: 'metadata' })] }
  assert.equal(reportCategories(r).find(row => row.key === 'data').items[0].stageLabel, '元数据读取失败')
  r.data.items = [failure({ ddl: 'CREATE TABLE t (Amount numeric(8, 2))' })]
  const item = reportCategories(r).find(row => row.key === 'data').items[0]
  assert.equal(item.showTargetDDL, true)
  assert.match(formatReportCategories(r).join('\n'), /目标 DDL：\n\s+CREATE TABLE t/)
})

test('the overview distinguishes completed copying from count verification', () => {
  const r = report(empty())
  r.data = { total: 2, success: 2, failed: 0, items: [] }
  r.rowCounts = [{ table: 'Orders', src: 3, dst: 2, match: false }]
  const dataRow = () => reportCategories(r).find(row => row.key === 'data')
  assert.equal(dataRow().statusLabel, '复制完成，行数待核对')
  assert.equal(dataRow().statusColor, 'orange')
  assert.equal(dataRow().success, 2)
  r.data_issues = [{ table: 'Sessions', kind: 'row_count_error', message: '无法读取目标表行数' }]
  assert.equal(dataRow().statusLabel, '复制完成，行数统计失败')
  r.data.success = 1
  assert.doesNotMatch(dataRow().statusLabel, /复制完成/)
})

test('target-only names identify a unique structured copy error and preserve its database message', () => {
  const r = report(empty())
  r.data = { total: 1, success: 0, failed: 1, items: [failure({ name: 'ORDERS_NEW', stage: 'execute', error: 'COPY rejected value' })] }
  r.data_issues = [{ table: 'Orders', target_table: 'ORDERS_NEW', kind: 'copy_error', message: 'COPY rejected value' }]
  const row = reportCategories(r).find(row => row.key === 'data')
  assert.equal(row.statusLabel, '数据复制失败')
  assert.equal(row.statusColor, 'red')
  assert.equal(row.items[0].stageLabel, '数据复制失败')
  assert.equal(row.items[0].error, 'COPY rejected value')
})

test('same-name objects from different tables get distinct stable detail keys', () => {
  const r = report({ total: 3, success: 0, failed: 3, items: [failure({ table: 'Orders' }), failure({ table: 'Archive' }), failure({ table: 'Orders' })] })
  const keys = () => reportCategories(r).find(row => row.key === 'indexes').items.map(item => item.key)
  assert.equal(new Set(keys()).size, 3)
  assert.deepEqual(keys(), keys())
})

test('failed index details and exported reports identify both ends when names change', () => {
  const definition = 'UNIQUE KEY `IxExpression` ((case when (`del_flag` = \'0\') then upper(`label_code`) else NULL end))'
  const ddl = `CREATE TABLE \`Orders\` (\`id\` int, ${definition}, KEY \`Good\` (\`id\`))`
  const item = failure({ name: 'orders_ixexpression', source_name: 'IxExpression', target_name: 'orders_ixexpression', table: 'Orders', target_table: 'orders', target_schema: 'dst', stage: 'unsupported', source_ddl: ddl })
  const r = report({ total: 2, success: 1, failed: 1, items: [item] })
  const detail = reportCategories(r).find(row => row.key === 'indexes').items[0]
  assert.equal(detail.nameLabel, '索引名称：')
  assert.equal(detail.sourceIndexDDL, definition)
  assert.equal(detail.targetTableLabel, 'dst.orders')
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /源索引名称：IxExpression/)
  assert.match(text, /目标索引名称（计划）：orders_ixexpression/)
  assert.match(text, /目标表：dst.orders/)
  assert.ok(text.includes(`源端失败索引定义（仅供参考，需适配目标库）：\n      ${definition}`))
  assert.match(text, /未生成目标 DDL/)
})

test('executed index details show the actual target identity alongside failed SQL', () => {
  const r = report({ total: 1, success: 0, failed: 1, items: [failure({ source_name: 'IxOrders', target_name: 'idx_orders', target_table: 'orders', stage: 'execute', ddl: 'CREATE INDEX idx_orders ON orders(id)' })] })
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /目标索引名称：idx_orders/)
  assert.match(text, /目标表：orders/)
  assert.doesNotMatch(text, /（计划）|undefined/)
})

test('source index extraction preserves nested expressions, quoting and multiline definitions', () => {
  const definition = "UNIQUE KEY `Ix``Expr` (\n  (concat('a,b)''c', `Name`, 'd\\\'e'))\n) COMMENT '原始,定义'"
  const ddl = `CREATE TABLE \`Orders(archive)\` (\`Name\` varchar(100) DEFAULT 'KEY fake (x)', ${definition}, KEY \`Other\` (\`Name\`))`
  assert.equal(sourceIndexDefinition(ddl, 'Ix`Expr'), definition)
  assert.equal(sourceIndexDefinition(ddl, 'ix`expr'), definition, 'legacy normalized index names remain supported')
  assert.equal(sourceIndexDefinition(ddl, 'Missing'), '')
  assert.equal(sourceIndexDefinition('CREATE INDEX Ix ON t(id)', 'Ix'), '')
  assert.equal(sourceIndexDefinition('CREATE TABLE t(id int, KEY `Ix` (id), KEY `IX` (id))', 'ix'), '', 'ambiguous legacy names must not select another index')
})

test('legacy reports isolate their failed index without inventing missing target metadata', () => {
  const definition = 'KEY `IxOrders` ((abs(`id`)))'
  const r = report({ total: 1, success: 0, failed: 1, items: [failure({ name: 'ixorders', stage: 'unsupported', source_ddl: `CREATE TABLE t(id int, ${definition})` })] })
  const item = reportCategories(r).find(row => row.key === 'indexes').items[0]
  assert.equal(item.sourceIndexDDL, definition)
  const text = formatReportCategories(r).join('\n')
  assert.match(text, /索引名称：ixorders/)
  assert.doesNotMatch(text, /目标索引名称|目标表：|源索引名称/)
})

for (const status of ['created', 'reused']) {
  test(`single lowercase compatibility function preserves ${status} counts and definition in exports`, () => {
    const r = report(empty())
    const created = status === 'created' ? 1 : 0
    const reused = status === 'reused' ? 1 : 0
    const ddl = 'CREATE FUNCTION app.get_uuid() RETURNS varchar AS actual_definition'
    r.compatibility_functions = { total: 1, success: 1, failed: 0, created, reused, items: [
      { name: 'get_uuid', schema: 'app', status, ddl, error: '' },
    ] }
    const row = reportCategories(r).find(row => row.isCompatibility)
    assert.equal(row.totalLabel, '1')
    assert.equal(row.success, 1)
    assert.equal(row.failed, 0)
    assert.equal(row.created, created)
    assert.equal(row.reused, reused)
    assert.equal(row.items.length, 1)
    assert.equal(row.items[0].name, 'get_uuid')
    const text = formatReportCategories(r).join('\n')
    assert.match(text, /兼容函数\s+总计 1\s+成功 1\s+失败 0/)
    assert.ok(text.includes(`新建 ${created}，复用 ${reused}`))
    assert.ok(text.includes(`app.get_uuid：${created ? '新建' : '复用'}`))
    assert.ok(text.includes(ddl))
    assert.doesNotMatch(text, /GET_UUID|失败项详情|失败阶段：/)
  })
}

test('historical compatibility functions show new and reused successes with actual definitions', () => {
  const r = report(empty())
  r.compatibility_functions = { total: 2, success: 2, failed: 0, created: 1, reused: 1, items: [
    { name: 'get_uuid', schema: 'app', status: 'created', generator: 'extensions.uuid_generate_v4', ddl: 'CREATE FUNCTION app.get_uuid()', error: '' },
    { name: 'GET_UUID', schema: 'app', status: 'reused', ddl: 'EXISTING BUSINESS FUNCTION', error: '' },
  ], extensions: [{ name: 'uuid-ossp', schema: 'extensions', status: 'installed', sql: 'CREATE EXTENSION IF NOT EXISTS "uuid-ossp"' }] }
  const rows = reportCategories(r)
  const row = rows.find(row => row.key === 'compatibility_functions')
  assert.equal(row.label, '兼容函数')
  assert.equal(row.isCompatibility, true)
  assert.equal(row.failed, 0)
  assert.equal(row.created, 1)
  assert.equal(row.reused, 1)
  assert.equal(row.items.length, 2)
  const text = formatReportCategories(r).join('\n')
  for (const expected of ['兼容函数明细', '新建 1，复用 1', 'app.get_uuid：新建', 'app.GET_UUID：复用', 'EXISTING BUSINESS FUNCTION', '底层函数：extensions.uuid_generate_v4', '扩展 extensions.uuid-ossp：已安装', 'CREATE EXTENSION IF NOT EXISTS']) assert.ok(text.includes(expected), expected)
  assert.doesNotMatch(text, /失败项详情|失败阶段：/)
})

test('four compatibility functions preserve parameter signatures and partial failure details', () => {
  const r = report(empty())
  r.compatibility_functions = { total: 4, success: 3, failed: 1, created: 2, reused: 1, items: [
    { name: 'get_uuid', signature: 'get_uuid()', schema: 'app', status: 'reused', ddl: 'EXISTING UUID', error: '' },
    { name: 'auto_increase_itemid', signature: 'auto_increase_itemid()', schema: 'app', status: 'created', ddl: 'CREATE FUNCTION app.auto_increase_itemid()', error: '' },
    { name: 'count_rows', signature: 'count_rows(table_name varchar, owner varchar DEFAULT NULL)', schema: 'app', status: 'created', ddl: 'CREATE FUNCTION app.count_rows(table_name varchar, owner varchar DEFAULT NULL)', error: '' },
    { name: 'fun_getpy', signature: 'fun_getpy(p_name varchar)', schema: 'app', status: 'failed', ddl: 'CREATE FUNCTION app.fun_getpy(p_name varchar)', error: 'pinyin mapping unavailable' },
  ] }
  const row = reportCategories(r).find(row => row.isCompatibility)
  assert.equal(row.totalLabel, '4')
  assert.equal(row.success, 3)
  assert.equal(row.failed, 1)
  assert.equal(row.created, 2)
  assert.equal(row.reused, 1)
  assert.equal(row.items.length, 4)
  assert.equal(row.items[2].signature, 'count_rows(table_name varchar, owner varchar DEFAULT NULL)')
  const text = formatReportCategories(r).join('\n')
  for (const expected of [
    '兼容函数', '新建 2，复用 1', 'app.get_uuid()：复用', 'app.auto_increase_itemid()：新建',
    'app.count_rows(table_name varchar, owner varchar DEFAULT NULL)：新建',
    'app.fun_getpy(p_name varchar)：失败', 'pinyin mapping unavailable',
  ]) assert.ok(text.includes(expected), expected)
  assert.doesNotMatch(text, /app.count_rows\(\)：|app.fun_getpy\(\)：|失败项详情|失败阶段：/)
})

test('fourteen compatibility functions render and export business signatures with partial failures', async () => {
  const signatures = compatibilityFunctionSignatures
  const items = signatures.map(([name, signature]) => ({
    name, signature, schema: 'app',
    status: name === 'getchildoulist' ? 'failed' : ['get_uuid', 'getscore'].includes(name) ? 'reused' : 'created',
    ddl: name === 'getscore' ? 'EXISTING BUSINESS SCORE FUNCTION' : `CREATE FUNCTION app.${signature}`,
    error: name === 'getchildoulist' ? 'permission denied for schema app' : '',
  }))
  const r = report(empty())
  const total = items.length
  assert.equal(total, 14)
  r.compatibility_functions = { total, success: total - 1, failed: 1, created: total - 3, reused: 2, items }
  const row = reportCategories(r).find(row => row.isCompatibility)
  assert.equal(row.totalLabel, String(total))
  assert.equal(row.success, total - 1)
  assert.equal(row.failed, 1)
  assert.equal(row.created, total - 3)
  assert.equal(row.reused, 2)
  assert.equal(row.items.length, total)
  const text = formatReportCategories(r).join('\n')
  assert.match(text, new RegExp(`兼容函数\\s+总计 ${total}\\s+成功 ${total - 1}\\s+失败 1`))
  assert.ok(text.includes(`新建 ${total - 3}，复用 2`))
  for (const item of items) {
    const status = { created: '新建', reused: '复用', failed: '失败' }[item.status]
    assert.ok(text.includes(`app.${item.signature}：${status}`), item.name)
    assert.ok(text.includes(item.ddl), item.name)
  }
  assert.ok(text.includes('permission denied for schema app'))
  assert.ok(text.includes('EXISTING BUSINESS SCORE FUNCTION'))
  assert.doesNotMatch(text, /失败项详情|失败阶段：/)

  let html = ''
  for (const page of [1, 2]) {
    const panel = createCompatibilityPanel([], page)
    const app = createSSRApp({ render: () => h(panel, { report: r.compatibility_functions }) })
    const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
    for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button', 'a-pagination']) app.component(name, passthrough)
    const pageHTML = await renderToString(app)
    assert.equal((pageHTML.match(/<article>/g) || []).length, page === 1 ? 10 : 4)
    html += pageHTML
  }
  for (const [, signature] of signatures) assert.ok(html.includes(`app.${signature}`), signature)
  assert.ok(html.includes('permission denied for schema app'))
  assert.ok(html.includes('EXISTING BUSINESS SCORE FUNCTION'))
})

test('compatibility panel renders argument signatures and keeps legacy name fallback', async () => {
  const panel = createCompatibilityPanel()
  const app = createSSRApp({ render: () => h(panel, { report: {
    total: 3, success: 3, failed: 0, created: 2, reused: 1, items: [
      { name: 'get_uuid', schema: 'app', status: 'reused', ddl: '', error: '' },
      { name: 'count_rows', signature: 'count_rows(table_name varchar, owner varchar DEFAULT NULL)', schema: 'app', status: 'created', ddl: '', error: '' },
      { name: 'fun_getpy', signature: 'fun_getpy(p_name varchar)', schema: 'app', status: 'created', ddl: '', error: '' },
    ],
  } }) })
  const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
  for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button']) app.component(name, passthrough)
  const html = await renderToString(app)
  for (const expected of ['app.get_uuid()', 'app.count_rows(table_name varchar, owner varchar DEFAULT NULL)', 'app.fun_getpy(p_name varchar)']) assert.ok(html.includes(expected), expected)
  assert.doesNotMatch(html, /app.count_rows\(\)<|app.fun_getpy\(\)</)
})

test('compatibility failure and unreadable definitions remain explicit in exports', () => {
  const r = report(empty())
  r.compatibility_functions = { total: 2, success: 1, failed: 1, created: 0, reused: 1, items: [
    { name: 'get_uuid', schema: 'app', status: 'reused', ddl: '', error: '', definition_warning: '无法读取已有函数定义: denied' },
    { name: 'GET_UUID', schema: 'app', status: 'failed', ddl: 'CREATE FUNCTION app."GET_UUID"()', error: 'transaction rolled back' },
  ], extensions: [{ name: 'uuid-ossp', schema: 'app', status: 'rolled_back', sql: 'CREATE EXTENSION', error: 'transaction rolled back' }] }
  const row = reportCategories(r).find(row => row.isCompatibility)
  assert.equal(row.failed, 1)
  const text = formatReportCategories(r).join('\n')
  for (const expected of ['无法读取已有函数定义: denied', 'transaction rolled back', 'app.GET_UUID：失败', '已回滚']) assert.ok(text.includes(expected), expected)
})

test('Dameng existing functions explicitly skip without claiming verified definitions', async () => {
  const r = report(empty())
  r.compatibility_functions = { total: 1, success: 1, failed: 0, created: 0, reused: 1, items: [
    { name: 'GETITEMTEXT', signature: 'GETITEMTEXT(p_question IN VARCHAR(50), p_codename IN VARCHAR(50))', schema: 'APP', status: 'reused', ddl: '', error: '', definition_warning: '已存在，跳过，未校验定义' },
  ] }
  const panel = createCompatibilityPanel()
  const app = createSSRApp({ render: () => h(panel, { report: r.compatibility_functions }) })
  const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
  for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button']) app.component(name, passthrough)
  const html = await renderToString(app)
  assert.match(html, /已存在，跳过，未校验定义/)
  assert.doesNotMatch(html, /尚未生成函数 DDL|CREATE FUNCTION/)
  const exported = formatReportCategories(r).join('\n')
  assert.match(exported, /APP.GETITEMTEXT[^\n]*：已存在，跳过，未校验定义/)
})

test('old and non-PG reports do not acquire compatibility function rows', () => {
  assert.equal(reportCategories(report(empty())).some(row => row.isCompatibility), false)
  assert.doesNotMatch(formatReportCategories(report(empty())).join('\n'), /兼容函数/)
})

for (const status of ['created', 'reused', 'failed']) {
  test(`ten functions and one ${status} procedure have separate counts, details and exports`, async () => {
    const functions = Array.from({ length: 10 }, (_, index) => ({
      name: `function_${index}`, kind: index === 0 ? 'function' : undefined,
      schema: 'app', status: index < 8 ? 'created' : 'reused', error: '', ddl: `FUNCTION_DEFINITION_${index};`,
    }))
    const procedure = { kind: 'procedure', name: 'changedatatohistory', signature: 'changedatatohistory(p_id varchar)', schema: 'app', status, ddl: 'PROCEDURE_DEFINITION;', error: status === 'failed' ? 'procedure unavailable' : '' }
    const r = report(empty())
    r.compatibility_functions = {
      total: 11, success: status === 'failed' ? 10 : 11, failed: status === 'failed' ? 1 : 0,
      created: 8 + Number(status === 'created'), reused: 2 + Number(status === 'reused'), items: [...functions, procedure],
      extensions: [{ name: 'uuid-ossp', schema: 'app', status: 'reused', sql: 'EXTENSION_DEFINITION;' }],
    }
    const rows = reportCategories(r).filter(row => row.isCompatibility)
    assert.equal(rows.length, 2)
    assert.equal(rows[0].key, 'compatibility_functions')
    assert.equal(rows[1].key, 'compatibility_procedures')
    assert.equal(rows[0].total, 10)
    assert.equal(rows[0].success, 10)
    assert.equal(rows[0].failed, 0)
    assert.equal(rows[0].created, 8)
    assert.equal(rows[0].reused, 2)
    assert.equal(rows[1].total, 1)
    assert.equal(rows[1].success, Number(status !== 'failed'))
    assert.equal(rows[1].failed, Number(status === 'failed'))
    assert.equal(rows[1].created, Number(status === 'created'))
    assert.equal(rows[1].reused, Number(status === 'reused'))
    for (const key of ['total', 'success', 'failed', 'created', 'reused']) {
      assert.equal(rows.reduce((sum, row) => sum + row[key], 0), r.compatibility_functions[key], key)
    }
    assert.equal(rows[0].compatibilityReport.items.length, 10)
    assert.equal(rows[1].compatibilityReport.items.length, 1)
    assert.equal(rows[0].compatibilityReport.extensions.length, 1)
    assert.equal(rows[1].compatibilityReport.extensions, undefined)

    const text = formatReportCategories(r).join('\n')
    const [functionDetails, procedureDetails] = text.split('=== 兼容函数明细 ===')[1].split('=== 兼容存储过程明细 ===')
    assert.match(functionDetails, /函数 DDL：/)
    assert.match(procedureDetails, /存储过程 DDL：/)
    assert.doesNotMatch(functionDetails, /changedatatohistory|PROCEDURE_DEFINITION/)
    assert.doesNotMatch(procedureDetails, /FUNCTION_DEFINITION|uuid-ossp/)
    assert.equal(text.split('PROCEDURE_DEFINITION;').length - 1, 1)
    assert.equal(text.split('EXTENSION_DEFINITION;').length - 1, 1)
    assert.doesNotMatch(text, /失败项详情|失败阶段：/)

    for (const row of rows) {
      const app = createSSRApp({ render: () => h(createCompatibilityPanel(), { report: row.compatibilityReport, kind: row.compatibilityKind }) })
      const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
      for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button']) app.component(name, passthrough)
      const html = await renderToString(app)
      assert.ok(html.includes(`<h4>${row.label}</h4>`))
      assert.match(html, /<details class="sql-details"><summary>查看 DDL<\/summary>/)
      if (row.compatibilityKind === 'procedure') {
        assert.ok(html.includes(procedure.signature))
        assert.doesNotMatch(html, /FUNCTION_DEFINITION|uuid-ossp/)
      } else {
        assert.doesNotMatch(html, /changedatatohistory|PROCEDURE_DEFINITION/)
        assert.match(html, /uuid-ossp/)
      }
    }
  })
}

test('incomplete historical compatibility details retain aggregate counts when procedures are separated', () => {
  const legacy = { total: 10, success: 8, failed: 2, created: 7, reused: 1 }
  const oldGroups = compatibilityReportGroups(legacy)
  assert.equal(oldGroups.length, 1)
  for (const key of ['total', 'success', 'failed', 'created', 'reused']) assert.equal(oldGroups[0].report[key], legacy[key])
  assert.equal(oldGroups[0].report.items.length, 0)
  const procedure = { kind: 'procedure', name: 'changedatatohistory', schema: 'app', status: 'failed', error: 'unsupported', ddl: '' }
  const r = report(empty())
  r.compatibility_functions = { ...legacy, total: 11, failed: 3, items: [procedure] }
  const [functions, procedures] = reportCategories(r).filter(row => row.isCompatibility)
  for (const key of ['total', 'success', 'failed', 'created', 'reused']) assert.equal(functions[key], legacy[key])
  assert.equal(functions.items.length, 0)
  assert.equal(procedures.failed, 1)
  const exported = formatReportCategories(r).join('\n')
  assert.match(exported, /兼容函数\s+总计 10\s+成功 8\s+失败 2/)
  assert.match(exported, /兼容存储过程\s+总计 1\s+成功 0\s+失败 1/)
  assert.match(exported, /尚未生成存储过程 DDL/)
  assert.equal(r.compatibility_functions.items.length, 1, 'grouping does not mutate the saved report')
})

for (const statuses of [['created', 'reused'], ['reused', 'failed'], ['failed', 'created']]) {
  test(`ten functions and two ${statuses.join('/')} procedures retain separate counts and DDL`, async () => {
    const functions = Array.from({ length: 10 }, (_, index) => ({
      name: `function_${index}`, schema: 'app', status: index < 8 ? 'created' : 'reused',
      ddl: `FUNCTION_DEFINITION_${index};`, error: '',
    }))
    const procedures = ['changedatatohistory', 'changedatatomain'].map((name, index) => ({
      kind: 'procedure', name, signature: `${name}(p_processversioninstanceguid varchar)`, schema: 'app',
      status: statuses[index], ddl: `CREATE PROCEDURE app.${name};`,
      error: statuses[index] === 'failed' ? `${name} unavailable` : '',
    }))
    const count = status => procedures.filter(item => item.status === status).length
    const r = report(empty())
    r.compatibility_functions = {
      total: 12, success: 12 - count('failed'), failed: count('failed'),
      created: 8 + count('created'), reused: 2 + count('reused'), items: [...functions, ...procedures],
    }
    const rows = reportCategories(r).filter(row => row.isCompatibility)
    assert.deepEqual(Array.from(rows, row => [row.key, row.total]), [['compatibility_functions', 10], ['compatibility_procedures', 2]])
    const [functionRow, procedureRow] = rows
    assert.equal(procedureRow.success, 2 - count('failed'))
    for (const status of ['failed', 'created', 'reused']) assert.equal(procedureRow[status], count(status))
    assert.deepEqual(Array.from(procedureRow.compatibilityReport.items, item => item.name), procedures.map(item => item.name))
    for (const key of ['total', 'success', 'failed', 'created', 'reused']) {
      assert.equal(rows.reduce((sum, row) => sum + row[key], 0), r.compatibility_functions[key], key)
    }
    const text = formatReportCategories(r).join('\n')
    const [functionDetails, procedureDetails] = text.split('=== 兼容函数明细 ===')[1].split('=== 兼容存储过程明细 ===')
    for (const procedure of procedures) {
      assert.equal(procedureDetails.split(procedure.ddl).length - 1, 1)
      assert.ok(procedureDetails.includes(procedure.signature))
      assert.ok(!functionDetails.includes(procedure.name))
    }
    assert.doesNotMatch(procedureDetails, /FUNCTION_DEFINITION/)
    const panel = createCompatibilityPanel()
    const app = createSSRApp({ render: () => h(panel, { report: procedureRow.compatibilityReport, kind: procedureRow.compatibilityKind }) })
    const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
    for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button']) app.component(name, passthrough)
    const html = await renderToString(app)
    assert.equal(html.split('class="function-heading"').length - 1, 2)
    for (const procedure of procedures) {
      assert.ok(html.includes(procedure.signature))
      assert.equal(html.split(procedure.ddl).length - 1, 1)
      if (procedure.error) assert.ok(html.includes(procedure.error))
    }
    assert.doesNotMatch(html, /FUNCTION_DEFINITION/)
    assert.equal(functionRow.compatibilityReport.items.length, 10)
    assert.equal(r.compatibility_functions.items.length, 12)
  })
}

test('seventeen compatibility items group all three procedures with mixed statuses and output signatures', async () => {
  const functions = compatibilityFunctionSignatures.map(([name, signature], index) => ({
    name, signature, schema: 'app', status: 'created', ddl: `FUNCTION_BODY_${index};`, error: '',
  }))
  const procedures = [
    { kind: 'procedure', name: 'changedatatohistory', signature: 'changedatatohistory(p_processversioninstanceguid varchar)', schema: 'app', status: 'created', ddl: 'HISTORY_PROCEDURE_BODY;', error: '' },
    { kind: 'procedure', name: 'changedatatomain', signature: 'changedatatomain(p_processversioninstanceguid varchar)', schema: 'app', status: 'reused', ddl: 'MAIN_PROCEDURE_BODY;', error: '' },
    { kind: 'procedure', name: 'createpvi', signature: 'createpvi(p_processguid varchar, p_processversioninstanceguid varchar, p_userguid varchar, p_username varchar, p_workitemguid varchar, p_ouguid varchar, INOUT p_handleurl varchar DEFAULT NULL)', schema: 'app', status: 'failed', ddl: 'CREATE_PVI_PROCEDURE_BODY;', error: 'createpvi permission denied' },
  ]
  const r = report(empty())
  const items = [...functions, ...procedures]
  assert.equal(items.length, 17)
  r.compatibility_functions = { total: items.length, success: items.length - 1, failed: 1, created: functions.length + 1, reused: 1, items }
  const [functionRow, procedureRow] = reportCategories(r).filter(row => row.isCompatibility)
  assert.equal(functionRow.total, functions.length)
  assert.equal(procedureRow.total, procedures.length)
  assert.equal(procedureRow.success, 2)
  for (const key of ['created', 'reused', 'failed']) assert.equal(procedureRow[key], 1)
  for (const key of ['total', 'success', 'failed', 'created', 'reused']) assert.equal(functionRow[key] + procedureRow[key], r.compatibility_functions[key])
  const text = formatReportCategories(r).join('\n')
  const [functionDetails, procedureDetails] = text.split('=== 兼容函数明细 ===')[1].split('=== 兼容存储过程明细 ===')
  for (const item of functions) {
    assert.ok(functionDetails.includes(item.signature))
    assert.ok(!procedureDetails.includes(item.signature))
  }
  for (const procedure of procedures) {
    assert.ok(procedureDetails.includes(procedure.signature))
    assert.equal(procedureDetails.split(procedure.ddl).length - 1, 1)
    assert.ok(!functionDetails.includes(procedure.name))
  }
  assert.doesNotMatch(procedureDetails, /FUNCTION_BODY/)
  const app = createSSRApp({ render: () => h(createCompatibilityPanel(), { report: procedureRow.compatibilityReport, kind: 'procedure' }) })
  const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
  for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button']) app.component(name, passthrough)
  const html = await renderToString(app)
  assert.equal(html.split('class="function-heading"').length - 1, 3)
  for (const procedure of procedures) {
    assert.ok(html.includes(procedure.signature))
    assert.equal(html.split(procedure.ddl).length - 1, 1)
  }
  assert.ok(html.includes('createpvi permission denied'))
  assert.doesNotMatch(html, /FUNCTION_BODY/)
})

test('Dameng seven functions and two procedures retain separate results, OUT signature and original DDL', async () => {
  const r = report(empty())
  const functions = ['GETCHILDOULIST', 'GETITEMTEXT', 'GETOUNAMEBYUSERGUID', 'GETQUESTIONTEXT', 'GETUSERNAMEBYUSERGUID', 'SELECTALLUSERCOUNT', 'FUN_GETPY'].map(name => ({ name, kind: 'function', schema: 'APP', status: 'reused', ddl: '', definition_warning: '已存在，跳过，未校验定义' }))
  const ddl = "CREATE PROCEDURE APP.GETCURRENTNUMBER(NumberName_ nvarchar2,NumberFlag_ nvarchar2,FlowNumberLen number,CurrentNumber out nvarchar2)\nas\nbegin\n  dbms_output.put_line(' maxValues is null;');\n  commit;\nend;"
  const procedures = [
    { name: 'EPOINT_PROC_ALTER', signature: 'EPOINT_PROC_ALTER()', kind: 'procedure', schema: 'APP', status: 'reused', ddl: '', definition_warning: '已存在，跳过，未校验定义' },
    { name: 'GETCURRENTNUMBER', signature: 'GETCURRENTNUMBER(NumberName_ nvarchar2,NumberFlag_ nvarchar2,FlowNumberLen number,CurrentNumber out nvarchar2)', kind: 'procedure', schema: 'APP', status: 'failed', ddl, error: '存储过程编译状态 INVALID: 8:3 invalid column' },
  ]
  r.compatibility_functions = { total: 9, success: 8, failed: 1, created: 0, reused: 8, items: [...functions, ...procedures] }
  const rows = reportCategories(r).filter(row => row.isCompatibility)
  assert.deepEqual(Array.from(rows, row => [row.key, row.total, row.success, row.failed]), [['compatibility_functions', 7, 7, 0], ['compatibility_procedures', 2, 1, 1]])
  const text = formatReportCategories(r).join('\n')
  assert.ok(text.includes(ddl.split('\n').map(line => `      ${line}`).join('\n')))
  assert.match(text, /APP.EPOINT_PROC_ALTER[^\n]*：已存在，跳过，未校验定义/)
  const panel = createCompatibilityPanel()
  const app = createSSRApp({ render: () => h(panel, { report: rows[1].compatibilityReport, kind: 'procedure' }) })
  const passthrough = { setup: (_, { slots }) => () => h('div', slots.default?.()) }
  for (const name of ['a-space', 'a-tag', 'a-alert', 'a-button', 'a-pagination']) app.component(name, passthrough)
  const html = await renderToString(app)
  assert.ok(html.includes(procedures[1].signature))
  assert.ok(html.includes(procedures[1].error))
  assert.ok(html.includes('已存在，跳过，未校验定义'))
  assert.doesNotMatch(html, /FUN_GETPY/)
})
