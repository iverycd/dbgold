import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { migrationDataIssueUtils } from './helpers/migration-report.mjs'
import { createSqlCopyButton } from './helpers/sql-copy-button.mjs'
import { MigrationOriginalError } from './helpers/migration-original-error.mjs'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse, compileScript, compileStyle } from '@vue/compiler-sfc'
import { compile } from '@vue/compiler-dom'
import { renderToString } from '@vue/server-renderer'
import Arco from '@arco-design/web-vue'

function transpile(source) { return ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText }
const utilsContext = { exports: {}, require: id => { assert.equal(id, './migrationDataIssues'); return migrationDataIssueUtils } }
vm.runInNewContext(transpile(readFileSync(new URL('../src/utils/migrationRepair.ts', import.meta.url), 'utf8')), utilsContext)
const utils = utilsContext.exports
const batchSource = transpile(readFileSync(new URL('../src/utils/migrationRepairBatch.ts', import.meta.url), 'utf8'))
function loadBatchUtils(timers) {
  const context = { exports: {}, ...timers, require: id => {
    if (id === '@/utils/migrationRepair' || id === './migrationRepair') return utils
    throw new Error(`Unexpected batch import ${id}`)
  } }
  vm.runInNewContext(batchSource, context)
  return context.exports
}
const descriptor = parse(readFileSync(new URL('../src/components/MigrationRepairPanel.vue', import.meta.url), 'utf8')).descriptor
const recoveryDescriptor = parse(readFileSync(new URL('../src/components/TableRecoveryModal.vue', import.meta.url), 'utf8')).descriptor
const recoveryScript = new vm.Script(transpile(compileScript(recoveryDescriptor, { id: 'table-recovery', inlineTemplate: true }).content))
function recoveryComponent(copyButton) {
  const context = { exports: {}, require: id => id === 'vue' ? Vue : id === './SqlCopyButton.vue' ? { default: copyButton } : utils }
  recoveryScript.runInNewContext(context)
  return context.exports.default
}
const fields = 'records, binding, job, activeAttempt, editing, draftUnits, mappingForm, addColumnMapping, editorVisible, executionSnapshot, executionKey, recoveryVisible, recoveryObject, recoveryForm, recoveryPlan, canRecover, canExecute, stats, addUnit, restoreOriginal, attempts, openEditor, closeEditor, useSuggested, prepareExecute, confirmExecute, saveDraft, openRecovery, reviewRelated, loadPreview, invalidatePreview, confirmRecovery, refresh, refreshHistory, exportHistory, exportHtmlHistory, bindingForm, openBinding, saveBinding, summary, focusObject, page, highlightedObjectID, pendingFocus, showAllObjects, repairSection, errorDetailsVisible, errorObjectID, errorDetailRecord, openErrorDetails, closeErrorDetails'
const renderFields = 'emit, loading, error, filter, keyword, busy, cancelling, saving, submitting, executeVersion, historyVisible, loadingHistory, visibleAttempts, visibleRecords, editorDialect, qualified, primaryRecord, dependencyNames, statusColor, references, expandedReferences, toggleReference, copyRepairError, objectName, openHistory, cancelAttempt, connectionLabel, selectSourceConnection, sourceConnections, targetConnections, relatedCandidates, relatedChoices, recoveryError, recoveryIssue, closeRecovery, bindingVisible, previewing, selectRepairFilter, emptyDescription, pgTriggerEditor, pgTriggerUnitLabel, unknownExecutionMessage, canRetryOriginalPGTrigger, triggerPlanAvailable, triggerPlanCandidate, triggerPlanReviewed, gaussIndexPlanAvailable, nativeOracleDamengSequence, indexPlanMessage, sequencePlanMessage, canRefreshTriggerPlan, refreshingTriggerPlan, refreshTriggerPlan, saveTriggerPlan, clearTriggerPlan'
const batchFields = 'selectedObjectIDs, batchPreviewVisible, batchReviewed, batchPreparing, batchRunning, batchItems, batchStopped, batchHasRun, batchError, selectAllFiltered, clearBatchSelection, prepareBatch, confirmBatch, stopBatch, batchIneligibleReason, batchExecutableCount, batchCompletedCount, batchItemStatus, leaveBatchPage, restoreBatchPage'
const xuguFields = 'xuguReadOnly, xuguViewDeclaration, xuguLedger, repairBindingReady, xuguDraftReady, canEditTargetDDL, canExecuteTargetDDL'
const tableTypeFields = 'tableTypeMode, tableTypeOperation, alteringTable, tableAlterReviewed, tableTypeCandidate, savedTableTypeDraft, tableTypeEditAllowed, tableTypeReadOnlyReason, tableTypePreviewNotice, tableTypeEditorAvailable, recoveryBlockedByAlter, tableTypeEntryLabel, tableTypeOutcomeUnknown, tableTypeColumnKey, tableTypeColumns, tableTypeValues, tableTypeMappings, tableTypeSearch, tableTypePage, tableTypePageSize, tableTypeLoading, tableTypeError, tableTypeCatalogFresh, tableTypeReloadObject, retryTableTypeCatalog, tableTypeDisabled, tableTypeMappingEditable, tableTypeMappingError, tableTypeChanges, tableTypeFilteredColumns, tableTypePageColumns, tableTypePreviewUnits, tableTypePreviewStale, tableTypeSavedBindingStale, canGenerateTableTypePlan, canSaveTableTypeDraft, xuguTableTypeBinding, needsBindingConfig, selectTableTypeMode, refreshTableTypePlan, saveTableTypeDraft'
function panel(props, overrides = {}) {
  const lifecycle = {}, messages = [], scheduled = [], emitted = []
  let uuid = 0
  const timers = { setTimeout: fn => { scheduled.push(fn); return scheduled.length }, clearTimeout() {} }
  const batchUtils = loadBatchUtils(timers)
  const api = {
    listRepairs: async () => ({ data: { objects: [], binding: { configured: true } } }),
    listRepairAttempts: async () => ({ data: { items: [] } }),
    ...overrides,
  }
  const context = {
    exports: {}, defineProps: () => props, defineExpose() {}, defineEmits: () => (...args) => emitted.push(args),
    crypto: { randomUUID: () => `uuid-${++uuid}` },
    ...timers,
    require: id => {
      if (id === 'vue') return { ...Vue, onUnmounted: fn => { lifecycle.unmount = fn } }
      if (id === '@/utils/migrationRepair') return utils
      if (id === '@/utils/migrationRepairBatch') return batchUtils
      if (id === '@/utils/clipboard') return { copyText: overrides.copyText || (async () => {}) }
      if (id === '@/utils/dbType') return { getDbTypeLabel: value => value }
      if (id === '@/api/migrationRepair') return api
      if (id === '@/api/migration') return { getDataMigrationJob: overrides.getDataMigrationJob || (async id => ({ data: { job_id: id, status: 'failed', dst_db_type: 'postgres' } })) }
      if (id === '@/api/connections') return { listConnections: overrides.listConnections || (async () => ({ data: [] })) }
      if (id === '@arco-design/web-vue') return { Message: { success: text => messages.push(text), warning: text => messages.push(text), error: text => messages.push(text), info: text => messages.push(text) } }
      throw new Error(`Unexpected import ${id}`)
    },
  }
  vm.runInNewContext(transpile(`${descriptor.scriptSetup.content}\nexport { ${fields}, ${renderFields}, ${batchFields}, ${xuguFields}, ${tableTypeFields} };`), context)
  return { ...context.exports, lifecycle, messages, scheduled, emitted, clipboard: { copyText: overrides.copyText, Message: context.require('@arco-design/web-vue').Message } }
}
const tick = async () => { await Vue.nextTick(); await Promise.resolve(); await Vue.nextTick() }
const unit = (id, status, extra = {}) => ({ id, status, sql: `CREATE ${id}`, original_sql: `CREATE ${id}`, selected: true, destructive: false, ...extra })
const record = (extra = {}) => ({ version: 1, object: { id: 'obj', kind: 'table', name: 'Orders', target_name: 'Orders', schema: 'public', ddl: 'CREATE TABLE Orders (id INT)', status: 'failed', units: [unit('table', 'failed')], dependencies: [], legacy: false, requires_review: false, ...extra } })

test('table type requests have bounded timeouts while ordinary DDL drafts retain the API default', async () => {
  const calls = []
  const api = { post: async (...args) => calls.push(args), put: async (...args) => calls.push(args) }
  const context = { exports: {}, require: () => ({ default: api }) }
  vm.runInNewContext(transpile(readFileSync(new URL('../src/api/migrationRepair.ts', import.meta.url), 'utf8')), context)
  const { previewTableTypeRepairPlan, saveRepairDraft } = context.exports
  const column_types = { id: 'BIGINT' }
  await previewTableTypeRepairPlan('job/a', 'row b', { version: 1 })
  await previewTableTypeRepairPlan('job/a', 'row b', { version: 1, column_types })
  await previewTableTypeRepairPlan('job/a', 'row b', { version: 1, operation: 'alter', column_types })
  const draft = { mode: 'table_types', version: 1, column_types, plan_fingerprint: 'plan' }
  await saveRepairDraft('job/a', 'row b', draft)
  await saveRepairDraft('job/a', 'row b', { ...draft, operation: 'alter' })
  await saveRepairDraft('job/a', 'row b', { version: 1, mode: 'manual_sql', units: [] })
  assert.equal(calls[0][0], '/migration/data-migrate/job%2Fa/repairs/row%20b/table-type-plan')
  assert.deepEqual(calls.map(call => call[2]?.timeout), [35_000, 135_000, 40_000, 135_000, 40_000, undefined])
})

test('data status text distinguishes import outcomes and preserves unfamiliar statuses', () => {
  const cases = [
    [['succeeded', 'success', 'repaired'], '导入成功'],
    [['failed'], '数据待核对'],
    [['pending', 'not_started', 'skipped', 'needs_data', 'draft', ''], '待导入'],
    [['running'], '导入中'], [['queued'], '等待导入'], [['cancelling'], '取消中'],
    [['cancelled'], '已取消'], [['unknown', 'unverified', 'needs_verification'], '导入结果未知'],
    [['blocked'], '依赖阻塞'], [['not_required'], '无需导入'], [['future_state'], 'future_state'],
  ]
  for (const [statuses, expected] of cases) {
    for (const status of statuses) assert.equal(utils.repairDataStatus(status), expected, status)
  }
})

test('object status presentation separates table structure and data without duplicating data records', () => {
  const statuses = extra => JSON.parse(JSON.stringify(utils.repairObjectStatuses(record(extra).object)))
  for (const kind of ['table', 'tables']) {
    assert.deepEqual(statuses({ kind, status: 'succeeded', data_status: 'failed' }), [
      { label: '表结构', status: 'succeeded', text: '执行成功' },
      { label: '数据', status: 'needs_verification', text: '数据待核对' },
    ])
    assert.deepEqual(statuses({ kind, status: 'succeeded' }), [{ label: '表结构', status: 'succeeded', text: '执行成功' }])
  }
  assert.deepEqual(statuses({ kind: 'data', status: 'failed', data_status: 'succeeded' }), [{ label: '数据', status: 'succeeded', text: '导入成功' }])
  for (const data_status of [undefined, '']) {
    assert.deepEqual(statuses({ kind: 'data', status: 'failed', data_status }), [{ label: '数据', status: 'needs_verification', text: '数据待核对' }])
  }
  assert.deepEqual(statuses({ kind: 'index', status: 'unknown', data_status: 'not_required' }), [
    { label: '', status: 'unknown', text: '执行结果未知' },
    { label: '数据', status: 'not_required', text: '无需导入' },
  ])
})

test('repair history labels table structure and data separately and exports each data result once', () => {
  const tableHistory = utils.formatRepairHistory([record({ status: 'succeeded', data_status: 'failed', original_error: 'numeric field overflow' })], []).join('\n')
  assert.match(tableHistory, /表结构：执行成功/)
  assert.match(tableHistory, /数据：数据待核对/)
  assert.match(tableHistory, /原始错误：numeric field overflow/)
  for (const [data_status, expected] of [['succeeded', '导入成功'], [undefined, '数据待核对']]) {
    const history = utils.formatRepairHistory([record({ kind: 'data', status: 'failed', data_status, units: [] })], []).join('\n')
    assert.equal(history.match(new RegExp(`数据：${expected}`, 'g'))?.length, 1)
    assert.doesNotMatch(history, /表结构：|数据状态：|：待修复/)
  }
})

test('repair history keeps the migration driver error and each later attempt without repeating nested diagnostics', () => {
  const original = { message: 'original driver rejection', code: '1064' }
  const latest = { message: 'latest failed write\n  with context', sql_state: '22003', detail: 'raw value' }
  const table = record({ original_error: 'original create failed', original_driver_error: original, error: 'later write failed', units: [unit('create', 'failed', { error: 'original create failed', driver_error: original })] })
  const attempt = {
    id: 'a', object_id: table.object.id, kind: 'recovery', status: 'failed', error: '接续失败', driver_error: latest,
    units: [unit('insert', 'failed', { error: '写入失败', driver_error: latest })],
    result: { status: 'failed', committed_rows: 3, source_rows: 5, target_rows: 3, error: '部分写入失败', driver_error: latest },
  }
  const result = utils.formatRepairHistory([table], [attempt]).join('\n')
  assert.equal(result.match(/original driver rejection/g)?.length, 1)
  assert.equal(result.match(/latest failed write/g)?.length, 1)
  assert.match(result, /已提交 3 行；源 5 行 \/ 目标 3 行/)
  assert.match(result, /latest failed write\n  with context\nSQLSTATE：22003\nDETAIL：raw value/)
  assert.equal(utils.repairAttemptErrors(attempt).length, 0)
  const noUnitError = utils.repairAttemptErrors({ ...attempt, units: [] })
  assert.equal(noUnitError.length, 1)
  assert.equal(noUnitError[0].driver, latest)
})

test('HTML skips initial successes before formatting mappings or DDL and keeps all blocked/failed diagnostics', () => {
  const healthy = Array.from({ length: 18079 }, (_, i) => {
    const item = record({ id: 'ok' + i, kind: 'comment', status: 'succeeded', original_status: 'succeeded', units: [unit('initial', 'succeeded')] })
    Object.defineProperties(item.object, {
      ddl: { get() { assert.fail('HTML must not read successful DDL') } },
      column_mapping: { get() { assert.fail('HTML must not enumerate successful mappings') } },
    })
    return item
  })
  const failures = Array.from({ length: 5 }, (_, i) => record({
    id: 'bad' + i, target_name: 'Order' + i, status: i < 3 ? 'failed' : 'blocked',
    original_error: '拒绝 ' + i, original_driver_error: { message: 'DB error ' + i, sql_state: '42000' },
    column_mapping: { id: 'ID' }, suggested_ddl: 'suggested DDL ' + i,
  }))
  const html = utils.formatHtmlRepairHistory([...healthy, ...failures], [])
  assert.equal(html.total, 18084)
  assert.equal(html.attention, 5)
  assert.equal(html.records.length, 5)
  assert.equal(html.attempts.length, 0)
  for (const [i, entry] of html.records.entries()) {
    assert.equal(entry.name, 'public.Order' + i)
    assert.equal(entry.status, i < 3 ? '表结构：待修复' : '表结构：依赖阻塞')
    assert.equal(entry.attention, true)
    const body = entry.lines.join('\n')
    for (const detail of ['拒绝 ' + i, 'DB error ' + i, 'SQLSTATE：42000', '列映射：id → ID', 'CREATE TABLE Orders', 'suggested DDL ' + i]) assert.ok(body.includes(detail), detail)
  }
})

test('HTML distinguishes repaired objects, edited drafts and immutable SQL snapshots from normal successful objects', () => {
  const done = (id, extra = {}) => record({ id, target_name: id, kind: 'index', status: 'succeeded', original_status: 'succeeded', units: [unit('initial', 'succeeded')], ...extra })
  const records = [
    done('initial'), done('legacy', { original_status: undefined }),
    done('repaired', { original_status: 'failed', original_error: 'original failure' }),
    { ...done('edited', {
      original_error: 'revision rejected', dependencies: ['public.base'],
      units: [unit('edit', 'succeeded', { original_sql: 'CREATE old', error: 'revision rejected', driver_error: { message: 'raw detail' } })],
      table_type_plan: { column_types: { total: 'NUMERIC' } },
    }), version: 2 }, done('attempted'),
    done('types', { table_alter_plan: { status: 'succeeded', units: [unit('alter', 'succeeded')] } }),
    done('unverified', { status: 'unknown' }), done('diagnostic', { diagnostic_only: true, error: 'diagnosis' }),
    done('manual', { table_type_manual_draft: { column_mapping: { name: 'newName' }, units: [unit('manual', 'draft')] } }),
  ]
  const attempts = [
    { id: 'recent', created_at: 'today', object_id: 'attempted', kind: 'ddl', status: 'succeeded', units: [unit('new', 'succeeded')] },
    { id: 'previous', created_at: 'yesterday', object_id: 'attempted', kind: 'ddl', status: 'failed', units: [unit('old', 'failed', { driver_error: { message: 'old failure' } })] },
    { id: 'orphan', object_id: 'missing-object', kind: 'recovery', status: 'failed', result: { committed_rows: 4, source_rows: 10, target_rows: 4, error: 'stopped' } },
  ]
  const html = utils.formatHtmlRepairHistory(records, attempts)
  assert.equal(html.attention, 1)
  assert.deepEqual(Array.from(html.records, r => r.name), ['public.repaired', 'public.edited', 'public.attempted', 'public.types', 'public.unverified', 'public.diagnostic', 'public.manual'])
  assert.match(html.records[0].lines.join('\n'), /original failure/)
  const edited = html.records[1].lines.join('\n')
  for (const detail of ['草稿版本 2', 'public.base', 'CREATE old', 'CREATE edit', 'revision rejected', 'raw detail', 'total NUMERIC']) assert.ok(edited.includes(detail), detail)
  assert.match(html.records[3].lines.join('\n'), /CREATE alter/)
  assert.match(html.records[5].lines.join('\n'), /diagnosis/)
  assert.match(html.records[6].lines.join('\n'), /name → newName[\s\S]*CREATE manual/)
  assert.equal(html.attempts.length, 3)
  assert.match(html.attempts[0].name, /today.*public.attempted.*DDL 修复/)
  assert.match(html.attempts[0].lines.join('\n'), /CREATE new/)
  assert.match(html.attempts[1].lines.join('\n'), /CREATE old[\s\S]*old failure/)
  assert.match(html.attempts[2].name, /missing-object/)
  assert.match(html.attempts[2].lines.join('\n'), /已提交 4 行[\s\S]*stopped/)
})

test('HTML keeps SQL from legacy manual trigger and native view drafts when it is missing from the current units', () => {
  const trigger = record({ id: 'trigger', kind: 'trigger', units: [], manual_trigger: { sql: 'CREATE TRIGGER t', function_sql: 'CREATE FUNCTION f' } })
  const view = record({ id: 'view', kind: 'view', units: [unit('view', 'failed', { sql: 'CREATE VIEW new_v' })],
    native_view_draft: { original: { units: [{ sql: 'CREATE VIEW old_v' }] } } })
  const [first, second] = utils.formatHtmlRepairHistory([trigger, view], []).records
  assert.match(first.lines.join('\n'), /CREATE FUNCTION f[\s\S]*CREATE TRIGGER t/)
  assert.match(second.lines.join('\n'), /CREATE VIEW new_v[\s\S]*CREATE VIEW old_v/)
})

test('HTML groups related data failures and retains original counts even when the table now succeeds', () => {
  const [table, data] = tableDataFailure()
  const report = { rowCounts: [{ table: 'orders', src: 8, dst: 5, match: false }] }
  const history = utils.formatHtmlRepairHistory([table, data], [], report)
  assert.equal(history.total, 1)
  assert.equal(history.attention, 1)
  assert.equal(history.records.length, 1)
  assert.match(history.records[0].lines.join('\n'), /numeric field overflow: updatetime/)
  const success = record({ status: 'succeeded', data_status: 'succeeded', original_status: 'succeeded', target_name: 'orders', units: [] })
  const updated = utils.formatHtmlRepairHistory([success], [], report)
  assert.equal(updated.attention, 0)
  assert.match(updated.records[0].lines.join('\n'), /源 8 行，目标 5 行，少 3 行/)
})

test('HTML and TXT load a fresh repair snapshot once per export and reject stale history', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'job' })
    let objectCalls = 0, attemptCalls = 0, finish
    const p = scope.run(() => panel(props, {
      listRepairs: async () => { objectCalls++; return repairList([record({ status: 'succeeded', original_status: 'succeeded', units: [], column_mapping: { n: 'm' } })]) },
      listRepairAttempts: async () => {
        if (++attemptCalls === 3) return new Promise(resolve => { finish = resolve })
        return { data: { items: [] } }
      },
    }))
    await tick()
    objectCalls = attemptCalls = 0
    assert.equal((await p.exportHtmlHistory()).records.length, 0)
    assert.deepEqual([objectCalls, attemptCalls], [1, 1])
    const txt = (await p.exportHistory()).join('\n')
    assert.equal(txt, '\n=== 对象修复记录（原始迁移结果保留） ===\n【表】public.Orders：表结构：执行成功；草稿版本 1\n原始 DDL：\nCREATE TABLE Orders (id INT)\n列映射：n → m\n\n=== 执行历史（提交时的 SQL 快照） ===\n尚未执行修复')
    assert.deepEqual([objectCalls, attemptCalls], [2, 2])
    const pending = p.exportHtmlHistory()
    props.jobID = 'next'
    await tick()
    finish({ data: { items: [] } })
    await assert.rejects(pending, /任务已切换/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('pure row-count differences are actionable review items and the original numbers survive recovery', async () => {
  const scope = Vue.effectScope()
  try {
    const names = ['frame_visitlog', 'messages_center', 'workflow_activity_instance', 'workflow_context_value', 'workflow_pvi', 'workflow_pvi_material', 'workflow_transition_instance', 'workflow_workitem']
    const differences = [2, 1, 2, 1, 1, 1, 1, 1]
    const rows = names.map((table, i) => ({ table, src: i ? 165 : 398748, dst: (i ? 165 : 398748) - differences[i], match: false }))
    const report = { rowCounts: rows, data: { failed: 0, items: [] } }
    const objects = names.map(name => record({ id: name, name, table: name, target_name: name, status: 'succeeded', original_status: 'succeeded', data_status: 'failed', units: [unit(name, 'succeeded', { sql: 'CREATE TABLE ' + name + '(id int)' })] }))
    const attempts = []
    const p = scope.run(() => panel({ jobID: 'job', report }, {
      listRepairs: async () => repairList(objects), listRepairAttempts: async () => ({ data: { items: attempts } }),
    })); await tick()
    assert.equal(p.summary.value.review, 8)
    assert.equal(p.summary.value.attention, 8)
    assert.equal(p.stats.value.data, 0)
    p.selectRepairFilter('review')
    let showDifference
    let html = await renderPanel(p, tree => {
      const table = findNodes(tree, node => !!node.children?.columns)[0]
      const column = table.children.columns().find(node => node.props?.title === '操作')
      const controls = column.children.cell({ record: p.visibleRecords.value[1] })[0].children
      showDifference = controls.find(control => control.children?.default && nodeText(control.children.default()) === '查看行数差异')
    })
    showDifference.props.onClick()
    assert.deepEqual(Array.from(p.emitted.at(-1)), ['show-row-difference', 'messages_center'])
    assert.ok(statusCells(html).every(cell => cell.text.startsWith('表结构：已创建数据：行数不一致，待核对源') && cell.colors[1] === 'orange'))
    assert.match(html, /源 398,748 行，目标 398,746 行，少 2 行/)
    assert.match(html, /查看行数差异/)
    const text = (await p.exportHistory()).join('\n')
    assert.match(text, /数据：行数不一致，待核对/)
    assert.match(text, /源 398,748 行，目标 398,746 行，少 2 行/)
    objects[0].object.data_status = 'succeeded'
    attempts.push({ id: 'resume', kind: 'recovery', status: 'succeeded', object_id: names[0], units: [] })
    await p.refresh()
    assert.equal(p.stats.value.review, 7)
    assert.equal(p.stats.value.repaired, 1)
    p.showAllObjects()
    html = await renderPanel(p)
    assert.equal(statusCells(html)[0].text, '表结构：执行成功数据：导入成功')
    assert.match((await p.exportHistory()).join('\n'), /数据：导入成功/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('explicit data errors and recent recovery outcomes take priority over the original mismatch', () => {
  const object = record({ name: 'Invoices', table: 'Invoices', target_name: 'Invoices', status: 'succeeded', original_status: 'succeeded', data_status: 'failed' })
  const count = { table: 'Invoices', src: 8, dst: 7, match: false }
  const current = (report, attempts = []) => {
    const [row] = utils.presentRepairRecords([object], attempts, report)
    return { status: utils.repairDisplayStatuses(row)[1].text, review: utils.matchesRepairDisplayFilter(row, 'review'), data: utils.matchesRepairDisplayFilter(row, 'data') }
  }
  for (const [kind, expected, data] of [
    ['copy_error', '数据复制失败', true], ['row_count_error', '行数统计失败', false],
    ['content_validation', '数据内容有差异', false], ['verification_error', '数据校验未通过', false],
  ]) {
    assert.deepEqual(current({ rowCounts: [count], data_issues: [{ table: 'Invoices', kind, message: 'details' }] }), { status: expected, review: false, data })
  }
  assert.deepEqual(current({ rowCounts: [] }), { status: '数据待核对', review: false, data: false })
  const attempt = { object_id: 'obj', kind: 'recovery', status: 'failed' }
  assert.deepEqual(current({ rowCounts: [count] }, [attempt]), { status: '接续迁移失败', review: false, data: true })
})

test('an unresolved structure or diagnostic error excludes the table from count-only review', () => {
  const count = { table: 'Orders', src: 165, dst: 164, match: false }
  const report = { rowCounts: [count], data_issues: [{ table: 'Orders', kind: 'row_count_mismatch', message: '源目标相差一行' }] }
  for (const extra of [{ status: 'failed' }, { status: 'blocked' }, { kind: 'data', status: 'failed', diagnostic_only: true, original_error: '旧诊断' }]) {
    const [row] = utils.presentRepairRecords([record({ data_status: 'failed', ...extra })], [], report)
    assert.equal(utils.matchesRepairDisplayFilter(row, 'review'), false)
    assert.equal(utils.matchesRepairDisplayFilter(row, 'attention'), true)
  }
  const records = [record({ id: 'table', status: 'succeeded', data_status: 'failed' }), record({ id: 'data', kind: 'data', status: 'failed', data_status: 'failed', original_error: '既有写入错误', dependencies: ['table'] })]
  const [row] = utils.presentRepairRecords(records, [], report)
  assert.equal(utils.matchesRepairDisplayFilter(row, 'review'), false)
  assert.ok(utils.repairDisplayErrors(row).some(detail => detail.text === '既有写入错误'))
  records[1].object.original_error = '已提交 164 行，行数核验未通过'
  const reported = { ...report, data: { failed: 1, items: [{ name: 'Orders', error: records[1].object.original_error }] } }
  const [deduplicated] = utils.presentRepairRecords(records, [], reported)
  assert.equal(utils.matchesRepairDisplayFilter(deduplicated, 'review'), true)
  assert.equal(utils.matchesRepairDisplayFilter(deduplicated, 'pending'), false)
})

test('summary counts attention objects once and updates after DDL and data completion', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    const table = record({ id: 'table', data_status: 'failed' })
    p.records.value = [table, table, record({ id: 'blocked', status: 'blocked' }), record({ id: 'data', status: 'succeeded', original_status: 'failed', data_status: 'pending' }), record({ id: 'ok', status: 'succeeded', original_status: 'succeeded' })]
    await tick()
    assert.equal(p.summary.value.attention, 3)
    assert.equal(new Set(p.visibleRecords.value.map(item => item.object.id)).size, 3)
    assert.equal(p.summary.value.repaired, 1)
    assert.equal(p.emitted.at(-1)[0], 'summary-change')
    assert.equal(p.emitted.at(-1)[1].attention, 3)
    p.records.value = [record({ status: 'succeeded', original_status: 'failed', data_status: 'pending' })]
    await tick()
    assert.equal(p.summary.value.repaired, 1)
    assert.equal(p.summary.value.attention, 1, 'DDL success still needs data')
    p.records.value[0].object.data_status = 'succeeded'
    await tick()
    assert.equal(p.summary.value.attention, 0)
    assert.equal(p.emitted.at(-1)[1].attention, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('repair state is unknown on failed loading and becomes ready only after retry', async () => {
  const scope = Vue.effectScope()
  try {
    let failed = true
    const p = scope.run(() => panel({ jobID: 'job' }, { listRepairs: async () => {
      if (failed) throw new Error('network down')
      return { data: { objects: [], binding: { configured: true } } }
    } }))
    assert.equal(p.emitted[0][1].state, 'loading')
    await tick()
    assert.equal(p.summary.value.state, 'unknown')
    assert.doesNotMatch(await renderPanel(p), /当前无待处理对象/)
    failed = false; await p.refresh(); await tick()
    assert.equal(p.summary.value.state, 'ready')
    assert.match(await renderPanel(p), /当前无待处理对象/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('repair matching preserves case and distinguishes types, tables, schemas and renamed identifiers', () => {
  const records = [
    record({ id: 'selected', kind: 'index', name: 'orders_Ix', source_name: 'Ix', target_name: 'orders_Ix', source_table: 'Orders', table: 'orders', schema: 'dst' }),
    record({ id: 'other-table', kind: 'index', name: 'orders_Ix', source_name: 'Ix', target_name: 'orders_Ix', table: 'Archive', schema: 'dst' }),
    record({ id: 'other-kind', kind: 'primary_key', name: 'orders_Ix', source_name: 'Ix', target_name: 'orders_Ix', table: 'orders', schema: 'dst' }),
    record({ id: 'other-schema', kind: 'index', name: 'orders_Ix', source_name: 'Ix', target_name: 'orders_Ix', table: 'orders', schema: 'other' }),
    record({ id: 'other-case', kind: 'index', name: 'orders_ix', source_name: 'ix', target_name: 'orders_ix', table: 'orders', schema: 'dst' }),
  ]
  const target = { kind: 'indexes', name: 'orders_Ix', source_name: 'Ix', target_name: 'orders_Ix', table: 'Orders', target_table: 'orders', target_schema: 'dst' }
  assert.deepEqual(Array.from(utils.matchingRepairRecords(records, target), item => item.object.id), ['selected'])
  assert.equal(utils.matchingRepairRecords(records, { ...target, name: 'ORDERS_IX', source_name: 'IX', target_name: 'ORDERS_IX' }).length, 0)
  assert.equal(utils.matchingRepairRecords(records, { kind: 'indexes', name: 'orders_Ix' }).length, 3, 'ambiguous records are returned for user selection')
  assert.equal(utils.matchingRepairRecords([record()], { kind: 'data', name: 'Orders' }).length, 1, 'data failures can locate the table recovery record')
})

test('focus includes repaired objects, selects the matching page and focuses its highlighted anchor', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = Array.from({ length: 23 }, (_, index) => record({ id: `object-${index}`, name: `Index${index}`, kind: 'index', table: 'Orders', target_name: `Index${index}`, status: 'succeeded', original_status: 'failed' }))
    const actions = []
    p.repairSection.value = { querySelectorAll: () => [{ dataset: { repairObjectId: 'object-22' }, focus: () => actions.push('focus'), scrollIntoView: () => actions.push('scroll') }] }
    p.keyword.value = 'unrelated'; await tick()
    await p.focusObject({ kind: 'indexes', name: 'Index22', table: 'Orders' })
    assert.equal(p.filter.value, 'all')
    assert.equal(p.keyword.value, '')
    assert.equal(p.highlightedObjectID.value, 'object-22')
    assert.equal(p.page.value, 3)
    assert.deepEqual(actions, ['focus', 'scroll'])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('ambiguous and missing legacy matches filter by name without opening an editor', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [record({ id: 'one', kind: 'index', name: 'Ix', target_name: 'Ix', table: 'Orders' }), record({ id: 'two', kind: 'index', name: 'Ix', target_name: 'Ix', table: 'Archive' })]
    await p.focusObject({ kind: 'indexes', name: 'Ix' })
    assert.equal(p.keyword.value, 'Ix')
    assert.equal(p.visibleRecords.value.length, 2)
    assert.equal(p.highlightedObjectID.value, '')
    assert.equal(p.editorVisible.value, false)
    await p.focusObject({ kind: 'indexes', name: 'Missing' })
    assert.equal(p.keyword.value, 'Missing')
    assert.equal(p.visibleRecords.value.length, 0)
    assert.match(await renderPanel(p), /没有匹配的对象/)
    p.showAllObjects(); await tick()
    assert.equal(p.visibleRecords.value.length, 2)
    p.filter.value = 'attention'; p.records.value.forEach(item => { item.object.status = 'succeeded' })
    await tick()
    const html = await renderPanel(p)
    assert.match(html, /当前无待处理对象/)
    assert.match(html, /查看全部对象/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('focus waits for loading and task changes clear pending navigation and old summary data', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'old' }), requests = []
    const p = scope.run(() => panel(props, { listRepairs: id => new Promise(resolve => requests.push({ id, resolve })) }))
    await p.focusObject({ kind: 'tables', name: 'Orders' })
    assert.ok(p.pendingFocus.value)
    requests[0].resolve({ data: { objects: [record()], binding: { configured: true } } }); await tick(); await tick()
    assert.equal(p.highlightedObjectID.value, 'obj')
    assert.equal(p.filter.value, 'all')
    p.selectRepairFilter('blocked'); p.keyword.value = 'Orders'; p.page.value = 4
    const refresh = p.refresh()
    await p.focusObject({ kind: 'tables', name: 'Orders' })
    props.jobID = 'new'; await tick()
    assert.equal(p.pendingFocus.value, null)
    assert.equal(p.highlightedObjectID.value, '')
    assert.equal(p.keyword.value, '')
    assert.equal(p.filter.value, 'attention')
    assert.equal(p.page.value, 1)
    assert.equal(p.summary.value.jobID, 'new')
    assert.equal(p.summary.value.state, 'loading')
    requests[2].resolve({ data: { objects: [], binding: { configured: true } } }); await tick()
    requests[1].resolve({ data: { objects: [record()], binding: { configured: true } } }); await refresh; await tick()
    assert.equal(p.summary.value.attention, 0)
    assert.equal(p.summary.value.state, 'ready')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

async function renderPanel({ inspectRecovery, inspectEditor, clipboard, copyButtons, ...p }, onRender, onEditor, onTooltip) {
  const code = compile(descriptor.template.content, { mode: 'function', prefixIdentifiers: true }).code
  const render = vm.runInNewContext(`(function() { ${code} })()`, { Vue })
  const app = Vue.createSSRApp({
    setup: () => ({ ...p, ...utils, getDbTypeLabel: value => value === 'gaussdb' ? 'GaussDB' : value }),
    render(...args) { const tree = render.apply(this, args); onRender?.(tree); return tree },
  })
  const copyButton = createSqlCopyButton(clipboard)
  app.component('TableRecoveryModal', recoveryComponent(copyButton))
  app.component('MigrationOriginalError', MigrationOriginalError)
  app.component('SqlCopyButton', copyButton)
  const passthrough = { setup: (_, { slots }) => () => Vue.h('div', slots.default?.()) }
  for (const name of ['a-textarea', 'a-space', 'a-pagination', 'a-alert', 'a-spin', 'a-select', 'a-option', 'a-input-search', 'a-collapse', 'a-collapse-item', 'a-checkbox', 'a-form', 'a-form-item', 'a-input', 'a-input-number', 'a-switch']) app.component(name, passthrough)
  app.component('a-button', { setup: (_, { slots, attrs }) => () => {
    const children = slots.default?.()
    if (attrs.class === 'sql-copy-button') copyButtons?.push({ label: nodeText(children).trim(), disabled: attrs.disabled, click: () => attrs.onClick({ stopPropagation() {} }) })
    return Vue.h('div', children)
  } })
  app.component('a-tooltip', { props: ['trigger'], setup: (props, { slots }) => () => {
    const children = slots.default?.()
    onTooltip?.({ trigger: props.trigger, children, content: slots.content?.() })
    return Vue.h('div', children)
  } })
  app.component('a-tag', { props: ['color'], setup: (props, { slots }) => () => Vue.h('span', { 'data-status-color': props.color }, slots.default?.()) })
  for (const name of ['icon-info-circle', 'icon-copy', 'icon-storage', 'icon-right', 'icon-undo', 'icon-plus', 'icon-minus-circle']) app.component(name, { setup: () => () => Vue.h('svg', { 'aria-hidden': 'true' }) })
  app.component('a-empty', Arco.Empty)
  for (const name of ['a-modal', 'a-drawer']) app.component(name, { props: ['visible'], setup: (props, { slots, attrs }) => () => {
    if (!props.visible) return null
    const tree = Vue.h('div', [...slots.title?.() || [], ...slots.default?.() || [], ...slots.footer?.() || []])
    if (attrs.title === '接续此表迁移') inspectRecovery?.(tree)
    if (attrs['modal-class'] === 'repair-editor-modal') inspectEditor?.(tree)
    return tree
  } })
  app.component('a-table-column', { setup: () => () => null })
  app.component('a-table', {
    props: ['data'],
    setup: (props, { slots }) => () => Vue.h('div', props.data?.length ? props.data.flatMap(record => (slots.columns?.() || []).map(column => Vue.h('section', { 'data-table-column': column.props?.title }, column.children?.cell?.({ record })))) : slots.empty?.()),
  })
  app.component('SqlEditor', { props: { modelValue: String, formatDbType: String, formatDisabled: Boolean, executionMode: String, showCopy: Boolean, clearable: Boolean }, setup: props => () => { onEditor?.(props); return Vue.h('textarea', props.modelValue) } })
  return renderToString(app)
}

function findNodes(tree, predicate) {
  const children = Array.isArray(tree.children) ? tree.children.flatMap(child => findNodes(child, predicate)) : []
  return predicate(tree) ? [tree, ...children] : children
}

const statusCells = html => Array.from(html.matchAll(/<section data-table-column="修复状态">([\s\S]*?)<\/section>/g), match => ({
  text: match[1].replace(/<[^>]*>/g, '').replace(/\s+/g, ''),
  colors: Array.from(match[1].matchAll(/data-status-color="([^"]*)"/g), color => color[1]),
}))

test('rendered repair statuses label each phase, color failures and show data records only once', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [
      record({ id: 'data-failed', status: 'succeeded', data_status: 'failed' }),
      record({ id: 'all-succeeded', status: 'succeeded', data_status: 'succeeded' }),
      record({ id: 'no-data', status: 'succeeded', data_status: 'not_required' }),
      record({ id: 'unknown', status: 'unknown', data_status: 'unverified' }),
      record({ id: 'data-preferred', kind: 'data', status: 'failed', data_status: 'succeeded' }),
      record({ id: 'data-fallback', kind: 'data', status: 'failed' }),
    ]
    p.showAllObjects(); await tick()
    const html = await renderPanel(p)
    assert.deepEqual(statusCells(html), [
      { text: '表结构：执行成功数据：数据待核对', colors: ['green', 'orange'] },
      { text: '表结构：执行成功数据：导入成功', colors: ['green', 'green'] },
      { text: '表结构：执行成功数据：无需导入', colors: ['green', 'gray'] },
      { text: '表结构：执行结果未知数据：导入结果未知', colors: ['orange', 'orange'] },
      { text: '数据：导入成功', colors: ['green'] },
      { text: '数据：数据待核对', colors: ['orange'] },
    ])
    assert.match(html, /修复对象后，可按需接续数据与关联对象迁移。原始报告保持不变。/)
    assert.match(html, /表结构已执行成功，无需重复执行 DDL/)
    assert.doesNotMatch(html, /执行成功即完成修复/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

const flush = async () => { await new Promise(resolve => setImmediate(resolve)); await tick() }
const repairList = objects => ({ data: { objects: JSON.parse(JSON.stringify(objects)), binding: { configured: true, src_conn_id: 1, dst_conn_id: 2, source_database: 'source', source_schema: 'source_schema', target_schema: 'public', legacy: false } } })

function tableDataFailure() {
  const table = { version: 7, object: { ...record().object, id: 'table', source_name: 'Orders', source_table: 'Orders', table: 'orders', target_name: 'orders', status: 'succeeded', original_status: 'succeeded', original_error: '', data_status: 'failed', units: [unit('table', 'succeeded', { selected: false })] } }
  const data = record({ id: 'data', kind: 'data', source_name: 'Orders', source_table: 'Orders', table: 'orders', target_name: 'orders', dependencies: ['table'], ddl: '', units: [], status: 'failed', original_status: 'failed', data_status: 'failed', original_error: 'numeric field overflow: updatetime', error: 'numeric field overflow: updatetime' })
  return [table, data]
}

const tableCells = html => Array.from(html.matchAll(/<section data-table-column="([^"]*)">([\s\S]*?)<\/section>/g), match => ({
  title: match[1], html: match[2], text: match[2].replace(/<[^>]*>/g, '').replace(/\s+/g, ' ').trim(),
}))
const objectCell = (html, objectID) => tableCells(html).find(cell => cell.html.includes(`data-repair-object-id="${objectID}"`))
const nodeText = node => Array.isArray(node) ? node.map(nodeText).join('') : typeof node === 'string' ? node : nodeText(node?.children || '')

test('compact object information retains full names and related tables without repeating a table itself', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    const longName = `Orders_${'WithLongName'.repeat(8)}`
    p.records.value = [record({ id: 'table', target_name: longName, table: longName }), record({ id: 'index', kind: 'index', name: 'OrdersIndex', target_name: 'OrdersIndex', table: 'Orders' })]
    const tooltips = []
    const html = await renderPanel(p, undefined, undefined, tooltip => tooltips.push(tooltip))
    assert.ok(tableCells(html).every(cell => cell.title !== '模式名'), 'schema belongs in the object column')
    const table = objectCell(html, 'table'), index = objectCell(html, 'index')
    assert.ok(table.text.includes(longName))
    assert.ok(table.text.includes('public'))
    assert.ok(table.text.includes('表'))
    assert.ok(!table.text.includes('所属表：'), 'a table does not repeat its own name as parent metadata')
    assert.ok(index.text.includes('public'))
    assert.ok(index.text.includes('索引'))
    assert.ok(index.text.includes('所属表：Orders'))
    assert.ok(tooltips.some(tooltip => nodeText(tooltip.content).includes(longName)), 'the full object name remains available on hover')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('batch restriction moves to a keyboard reachable tooltip and preserves the disabled row identity', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [record({ units: [] })]
    const row = p.visibleRecords.value[0], tooltips = []
    const html = await renderPanel(p, undefined, undefined, tooltip => tooltips.push(tooltip))
    assert.equal(row.key, 'obj')
    assert.equal(row.disabled, true)
    assert.equal(row.batchReason, p.batchIneligibleReason(row.object))
    const tooltip = tooltips.find(item => (item.children || []).some(child => findNodes(child, node => node.type === 'button' && node.props?.['aria-label'] === `不可批量：${row.batchReason}`).length))
    assert.ok(tooltip, 'batch restriction has a native button with an accessible explanation')
    const button = tooltip.children.flatMap(child => findNodes(child, node => node.type === 'button'))[0]
    assert.equal(button.props.type, 'button')
    assert.ok(button.props.tabindex === undefined || Number(button.props.tabindex) >= 0)
    assert.ok(!button.props.disabled)
    assert.deepEqual(Array.from(tooltip.trigger).sort(), ['focus', 'hover'])
    assert.ok(nodeText(tooltip.content).includes(row.batchReason))
    assert.ok(!objectCell(html, 'obj').text.includes('不可批量：'), 'the long reason does not take up row space')
    p.selectAllFiltered(); assert.equal(p.selectedObjectIDs.value.length, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('error summaries show one phase and expose every original grouped error in a read-only detail modal', async () => {
  const scope = Vue.effectScope()
  try {
    let requests = 0
    const p = scope.run(() => panel({ jobID: 'job' }, { listRepairs: async () => { requests++; return repairList([]) } })); await tick()
    const errors = ['invalid structure identifier\nSQL position 42', 'numeric field overflow\ncolumn updatetime', 'permission denied for import archive']
    const table = record({ id: 'table', table: 'Orders', source_name: 'Orders', source_table: 'Orders', original_error: errors[0] })
    const data = (id, text) => record({ id, kind: 'data', table: 'Orders', source_name: 'Orders', source_table: 'Orders', original_error: text, dependencies: ['table'], ddl: '', units: [], data_status: 'failed' })
    p.records.value = [table, data('data-one', errors[1]), data('data-two', errors[2])]
    const row = p.visibleRecords.value[0]
    assert.equal(row.errors.length, 3)
    assert.deepEqual(Array.from(row.errors, detail => detail.text), errors)
    let modal
    const html = await renderPanel(p, tree => { modal = findNodes(tree, node => node.props?.title === '原始错误与校验信息')[0] })
    const summary = tableCells(html).find(cell => cell.title === '原始错误与校验信息').text
    assert.ok(summary.includes('结构：'))
    assert.ok(summary.includes('invalid structure identifier'))
    assert.ok(summary.includes('共 3 条'))
    assert.ok(summary.includes('详情'))
    assert.ok(!summary.includes('numeric field overflow'))
    assert.ok(!summary.includes('permission denied'))
    assert.equal(modal.props['mask-closable'], false)
    assert.equal(p.errorDetailsVisible.value, false)
    p.openErrorDetails(row); await tick()
    assert.equal(p.errorDetailsVisible.value, true)
    assert.equal(p.errorObjectID.value, 'table')
    assert.equal(p.errorDetailRecord.value.object.id, 'table')
    const details = await renderPanel(p)
    for (const text of errors) assert.ok(details.includes(text), text)
    assert.match(details, /数据/)
    assert.doesNotMatch(details, /<textarea|contenteditable="true"/)
    assert.equal(requests, 1, 'viewing existing error details does not fetch records again')
    p.keyword.value = 'permission denied'; await tick()
    assert.equal(p.visibleRecords.value.length, 1, 'search finds an error hidden by the summary')
    p.keyword.value = 'unrelated'; await tick()
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.errorDetailRecord.value.object.id, 'table', 'the open detail stays bound to all display records rather than search results')
    for (const text of errors) assert.ok((await renderPanel(p)).includes(text), text)
    p.closeErrorDetails(); await tick()
    assert.equal(p.errorDetailsVisible.value, false)
    assert.equal(p.errorObjectID.value, '')
    assert.equal(p.errorDetailRecord.value, undefined)
    assert.doesNotMatch(await renderPanel(p), /numeric field overflow|permission denied/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('switching tasks clears an open error detail and cannot show a same-ID record from the next task', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'old' })
    const p = scope.run(() => panel(props, { listRepairs: async id => repairList([record({ original_error: `${id} task error` })]) })); await tick()
    p.openErrorDetails(p.visibleRecords.value[0]); await tick()
    assert.match(await renderPanel(p), /old task error/)
    props.jobID = 'new'; await tick(); await tick()
    assert.equal(p.errorDetailsVisible.value, false)
    assert.equal(p.errorObjectID.value, '')
    assert.equal(p.errorDetailRecord.value, undefined)
    assert.doesNotMatch(await renderPanel(p), /old task error/)
    p.openErrorDetails(p.visibleRecords.value[0]); await tick()
    assert.equal(p.errorDetailRecord.value.object.original_error, 'new task error')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('compact row actions keep DDL, recovery and history in order and retain diagnostic access', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [record({ id: 'editable' }), record({ id: 'manual', name: 'MissingDDL', target_name: 'MissingDDL', ddl: '', units: [] }), record({ id: 'diagnostic', diagnostic_only: true, name: 'Diagnostic', target_name: 'Diagnostic', ddl: '', units: [] })]
    const actions = tableCells(await renderPanel(p)).filter(cell => cell.title === '操作').map(cell => cell.text)
    assert.match(actions[0], /编辑 DDL.*接续迁移.*历史/)
    assert.match(actions[1], /编写 DDL.*接续迁移.*历史/)
    assert.match(actions[2], /查看诊断.*历史/)
    assert.ok(!actions[2].includes('接续迁移'))
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('table and data failure render once, share counts and remain searchable by the data error', async () => {
  const scope = Vue.effectScope()
  try {
    const report = { data_issues: [{ table: 'Orders', target_table: 'orders', kind: 'copy_error', message: 'numeric field overflow: updatetime' }] }
    const p = scope.run(() => panel({ jobID: 'job', report }, { listRepairs: async () => repairList(tableDataFailure()) })); await tick()
    p.selectRepairFilter('data'); await tick()
    assert.equal(p.visibleRecords.value.length, 1)
    assert.equal(p.stats.value.data, 1)
    assert.equal(p.summary.value.attention, 1)
    const row = p.visibleRecords.value[0]
    assert.equal(row.object.id, 'table')
    assert.equal(row.version, 7)
    assert.equal(row.members.length, 2)
    assert.equal(row.object.original_error, '', 'data error must not be written onto the table object')
    const html = await renderPanel(p)
    assert.deepEqual(statusCells(html), [{ text: '表结构：执行成功数据：数据复制失败', colors: ['green', 'red'] }])
    assert.equal(html.match(/接续迁移/g)?.length, 1)
    assert.equal(html.match(/numeric field overflow: updatetime/g)?.length, 1)
    assert.match(html, /数据：/)
    p.keyword.value = 'updatetime'; await tick()
    assert.equal(p.visibleRecords.value[0].object.id, 'table')
    p.keyword.value = 'unrelated'; await tick()
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.stats.value.data, 1, 'counts stay independent of the search')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('group history includes both IDs from either entry and full export keeps original records', async () => {
  const scope = Vue.effectScope()
  try {
    const objects = tableDataFailure()
    const history = ['table', 'data', 'unrelated'].map((object_id, index) => ({ id: `attempt-${index}`, object_id, kind: 'recovery', status: 'failed', units: [], created_at: '' }))
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList(objects),
      listRepairAttempts: async () => ({ data: { items: history } }),
    })); await tick()
    for (const objectID of ['table', 'data']) {
      p.openHistory(objectID); await tick()
      assert.deepEqual(Array.from(p.visibleAttempts.value, attempt => attempt.object_id), ['table', 'data'])
    }
    p.openHistory(); await tick()
    assert.equal(p.visibleAttempts.value.length, 3)
    const exported = (await p.exportHistory()).join('\n')
    assert.match(exported, /【表】public.orders/)
    assert.match(exported, /【数据】public.orders/)
    assert.match(exported, /对象 table/)
    assert.match(exported, /对象 data/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('report focus resolves table and data matches to one grouped row on the correct page', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [...Array.from({ length: 12 }, (_, index) => record({ id: `view-${index}`, kind: 'view', name: `View${index}`, target_name: `View${index}` })), ...tableDataFailure()]
    const actions = []
    p.repairSection.value = { querySelectorAll: () => [{ dataset: { repairObjectId: 'table' }, focus: () => actions.push('focus'), scrollIntoView: () => actions.push('scroll') }] }
    await p.focusObject({ kind: 'data', name: 'Orders', source_name: 'Orders', target_name: 'orders', table: 'Orders', target_table: 'orders', target_schema: 'public' })
    assert.equal(p.highlightedObjectID.value, 'table')
    assert.equal(p.keyword.value, '')
    assert.equal(p.page.value, 2)
    assert.equal(p.visibleRecords.value.length, 13)
    assert.deepEqual(actions, ['focus', 'scroll'])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('grouped actions retain the original table version and never batch replay completed DDL', async () => {
  const scope = Vue.effectScope()
  try {
    const objects = tableDataFailure(), calls = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList(objects),
      previewRecovery: async (job, object, request) => {
        calls.push({ job, object, request })
        return { data: { token: 'preview', preview: { data_required: true, target_rows: 0, column_mapping: {}, related: [] } } }
      },
    })); await tick()
    const row = p.visibleRecords.value[0], primary = p.primaryRecord(row)
    assert.equal(primary, p.records.value[0])
    p.openEditor(primary)
    assert.equal(p.editing.value.version, 7)
    assert.equal(p.editing.value.object.id, 'table')
    assert.equal(p.draftUnits.value[0].selected, false)
    p.closeEditor()
    p.selectAllFiltered()
    assert.equal(p.selectedObjectIDs.value.length, 0)
    p.openRecovery(primary); await tick(); await tick()
    assert.equal(calls.length, 1)
    assert.equal(calls[0].object, 'table')
    assert.equal(calls[0].request.version, 7)
    assert.equal(objects[0].object.original_error, '')
    assert.equal(objects[1].object.error, 'numeric field overflow: updatetime')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('group data conflict stays visible until all records converge after refresh', async () => {
  const scope = Vue.effectScope()
  try {
    const objects = tableDataFailure()
    objects[0].object.data_status = 'succeeded'
    objects[1].object.data_status = 'unknown'
    const p = scope.run(() => panel({ jobID: 'job' }, { listRepairs: async () => repairList(objects) })); await tick()
    p.selectRepairFilter('attention'); await tick()
    assert.equal(p.visibleRecords.value.length, 1)
    assert.equal(p.stats.value.data, 0)
    assert.equal(p.summary.value.attention, 1)
    assert.deepEqual(statusCells(await renderPanel(p)), [{ text: '表结构：执行成功数据：数据状态待核对', colors: ['green', 'orange'] }])
    objects[1].object.status = 'succeeded'
    objects[1].object.data_status = 'succeeded'
    await p.refresh(); await tick()
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.stats.value.data, 0)
    assert.equal(p.summary.value.attention, 0)
    assert.equal(p.stats.value.repaired, 1)
    p.showAllObjects(); await tick()
    assert.deepEqual(statusCells(await renderPanel(p)), [{ text: '表结构：执行成功数据：导入成功', colors: ['green', 'green'] }])
    assert.match(await renderPanel(p), /numeric field overflow: updatetime/, 'original error remains available after successful recovery')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('batch selection spans pages, excludes ineligible objects and resets when filters change', async () => {
  const scope = Vue.effectScope()
  try {
    const eligible = Array.from({ length: 23 }, (_, index) => record({ id: `object-${index}`, name: `Orders${index}`, target_name: `Orders${index}` }))
    const objects = [...eligible, record({ id: 'done', status: 'succeeded' }), record({ id: 'unknown', status: 'unknown' }), record({ id: 'diagnostic', diagnostic_only: true }), record({ id: 'empty', units: [] }), record({ id: 'unchecked', units: [unit('unchecked', 'failed', { selected: false })] })]
    const p = scope.run(() => panel({ jobID: 'job' }, { listRepairs: async () => repairList(objects) })); await tick()
    p.showAllObjects(); await tick(); p.selectAllFiltered()
    assert.deepEqual(Array.from(p.selectedObjectIDs.value), eligible.map(item => item.object.id))
    p.page.value = 3; await tick()
    assert.equal(p.selectedObjectIDs.value.length, 23, 'changing pages preserves selection')
    let table
    const html = await renderPanel(p, tree => { table = findNodes(tree, node => node.props?.['row-key'] === 'key')[0] })
    assert.equal(table.props['row-selection'].onlyCurrent, false)
    assert.equal(table.props['selected-keys'].length, 23)
    assert.equal(p.visibleRecords.value.find(item => item.object.id === 'unknown').disabled, true)
    for (const label of ['全选当前筛选结果', '清空选择', '批量执行（23）', '不可批量：']) assert.ok(html.includes(label), label)
    p.keyword.value = 'Orders22'; await tick()
    assert.equal(p.selectedObjectIDs.value.length, 0)
    p.selectAllFiltered(); assert.deepEqual(Array.from(p.selectedObjectIDs.value), ['object-22'])
    p.clearBatchSelection(); assert.equal(p.selectedObjectIDs.value.length, 0)
    p.selectAllFiltered(); p.filter.value = 'blocked'; await tick()
    assert.equal(p.selectedObjectIDs.value.length, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('batch preview refreshes saved units without adopting suggested SQL and requires one review', async () => {
  const scope = Vue.effectScope()
  try {
    const copied = [], copyButtons = []
    let objects = [record({ kind: 'view', units: [unit('view', 'failed', { sql: 'STALE SQL' })] })], saves = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      copyText: async text => copied.push(text),
      listRepairs: async () => repairList(objects),
      saveRepairDraft: async () => { saves++; throw new Error('review must precede execution') },
    })); await tick()
    p.selectAllFiltered()
    const savedSQL = 'CREATE VIEW "OrdersView" AS\nSELECT "Id" FROM "Orders";'
    objects = [{ version: 7, object: { ...objects[0].object, suggested_ddl: 'SUGGESTED SQL MUST NOT RUN', units: [
      unit('view', 'failed', { sql: savedSQL }),
      unit('unchecked', 'failed', { sql: 'UNCHECKED SQL MUST NOT RUN', selected: false }),
      unit('done', 'succeeded', { sql: 'COMMITTED SQL MUST NOT RUN' }),
      unit('drop', 'failed', { sql: 'DESTRUCTIVE SQL MUST NOT RUN', destructive: true }),
    ] } }]
    await p.prepareBatch()
    assert.equal(p.batchPreviewVisible.value, true)
    assert.equal(p.batchReviewed.value, false)
    assert.equal(p.batchExecutableCount.value, 1)
    assert.equal(p.batchItems.value[0].record.version, 7)
    assert.equal(p.batchItems.value[0].record.object.units[0].sql, savedSQL)
    assert.deepEqual(Array.from(p.batchItems.value[0].record.object.units, item => item.selected), [true, false, false, false])
    assert.equal(p.editorVisible.value, false)
    let preview
    const html = await renderPanel({ ...p, copyButtons }, tree => { preview = findNodes(tree, node => node.props?.title === '确认批量执行 DDL')[0] })
    assert.equal(preview.props['mask-closable'], false)
    for (const label of ['目标数据库：postgres', 'Schema：public', '草稿版本 7', '我已核对以上执行单元']) assert.ok(html.includes(label), label)
    assert.ok(html.includes('CREATE VIEW'))
    assert.doesNotMatch(html, /STALE SQL|SUGGESTED SQL MUST NOT RUN|UNCHECKED SQL MUST NOT RUN|COMMITTED SQL MUST NOT RUN|DESTRUCTIVE SQL MUST NOT RUN/)
    assert.equal(copyButtons.length, 1)
    await copyButtons[0].click()
    assert.deepEqual(copied, [savedSQL])
    assert.equal(p.batchReviewed.value, false)
    await p.confirmBatch()
    assert.equal(saves, 0, 'confirming without the shared review checkbox cannot save or submit')
    objects[0].object.units[0].sql = 'CHANGED AFTER PREVIEW'
    assert.equal(p.batchItems.value[0].record.object.units[0].sql, savedSQL, 'confirmation holds an independent snapshot')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('batch confirmation saves the reviewed snapshot once and blocks competing editor actions', async () => {
  const scope = Vue.effectScope()
  try {
    let objects = [record({ kind: 'view', units: [unit('view', 'failed', { sql: 'CREATE VIEW saved AS SELECT 1' })] })], resolveSave, resolveConnections
    const calls = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList(objects),
      listConnections: () => new Promise(resolve => { resolveConnections = resolve }),
      saveRepairDraft: (...args) => { calls.push(['save', ...args]); return new Promise(resolve => { resolveSave = resolve }) },
      executeRepair: async (...args) => {
        calls.push(['execute', ...args])
        objects = [{ version: 3, object: { ...objects[0].object, status: 'succeeded', units: [unit('view', 'succeeded', { sql: objects[0].object.units[0].sql })] } }]
        return { data: { id: 'batch-attempt', job_id: 'job', kind: 'ddl', object_id: 'obj', status: 'succeeded', units: [] } }
      },
      getRepairAttempt: async () => ({ data: { id: 'batch-attempt', job_id: 'job', kind: 'ddl', object_id: 'obj', status: 'succeeded', units: [] } }),
    })); await tick()
    const openingBinding = p.openBinding()
    p.selectAllFiltered(); await p.prepareBatch(); p.batchReviewed.value = true
    const run = p.confirmBatch(), duplicate = p.confirmBatch()
    await flush()
    assert.equal(p.batchRunning.value, true)
    assert.equal(p.busy.value, true)
    assert.equal(calls.length, 1)
    assert.equal(calls[0][0], 'save')
    assert.equal(calls[0][3].reviewed, true)
    assert.equal(calls[0][3].version, 1)
    assert.equal(calls[0][3].units[0].sql, 'CREATE VIEW saved AS SELECT 1')
    resolveConnections({ data: [] }); await openingBinding
    assert.equal(p.bindingVisible.value, false, 'a connection lookup started before the batch cannot open during execution')
    p.openEditor(objects[0]); await p.openBinding(); p.openRecovery(objects[0])
    assert.equal(p.editorVisible.value, false)
    assert.equal(p.bindingVisible.value, false)
    assert.equal(p.recoveryVisible.value, false)
    resolveSave({ data: { version: 2, object: { ...objects[0].object, units: calls[0][3].units } } })
    await Promise.all([run, duplicate]); await flush()
    assert.equal(calls.length, 2)
    assert.equal(calls[1][0], 'execute')
    assert.equal(calls[1][3].version, 2)
    assert.equal(calls[1][3].confirmed, true)
    assert.ok(calls[1][3].request_id)
    assert.equal(p.batchRunning.value, false)
    assert.equal(p.batchCompletedCount.value, 1)
    assert.equal(p.batchItems.value[0].status, 'succeeded')
    assert.match(await renderPanel(p), /本次批量执行结果/)
    await p.confirmBatch(); assert.equal(calls.length, 2, 'a finished confirmation cannot be replayed')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

for (const leave of ['switch task', 'unmount', 'pagehide']) {
  test(`batch does not execute a saved object after ${leave}`, async () => {
    const scope = Vue.effectScope()
    try {
      const props = Vue.reactive({ jobID: 'old' }), objects = [record(), record({ id: 'next' })]
      let resolveSave, saves = 0, executions = 0
      const p = scope.run(() => panel(props, {
        listRepairs: async id => repairList(id === 'old' ? objects : []),
        saveRepairDraft: () => { saves++; return new Promise(resolve => { resolveSave = resolve }) },
        executeRepair: async () => { executions++; throw new Error('stale queue must not execute') },
      })); await tick()
      p.selectAllFiltered(); await p.prepareBatch(); p.batchReviewed.value = true
      const run = p.confirmBatch(); await flush()
      assert.equal(saves, 1)
      if (leave === 'switch task') { props.jobID = 'new'; await tick() } else if (leave === 'pagehide') p.leaveBatchPage(); else p.lifecycle.unmount()
      resolveSave({ data: { version: 2, object: objects[0].object } })
      await run; await flush()
      assert.equal(executions, 0)
      assert.equal(saves, 1, 'later queue items remain untouched')
      if (leave === 'switch task') {
        assert.equal(p.selectedObjectIDs.value.length, 0)
        assert.equal(p.batchItems.value.length, 0)
        assert.equal(p.batchPreviewVisible.value, false)
        p.lifecycle.unmount()
      }
      if (leave === 'pagehide') p.lifecycle.unmount()
    } finally { scope.stop() }
  })
}

test('switching tasks while preparing a batch discards its late preview', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'old' }), objects = [record()]
    let loadCount = 0, resolvePreview
    const p = scope.run(() => panel(props, { listRepairs: id => {
      if (id === 'old' && ++loadCount > 1) return new Promise(resolve => { resolvePreview = resolve })
      return Promise.resolve(repairList(id === 'old' ? objects : []))
    } })); await tick()
    p.selectAllFiltered(); const preparation = p.prepareBatch()
    props.jobID = 'new'; await tick()
    resolvePreview(repairList(objects)); await preparation; await flush()
    assert.equal(p.batchPreviewVisible.value, false)
    assert.equal(p.batchItems.value.length, 0)
    assert.equal(p.records.value.length, 0)
    assert.equal(p.batchPreparing.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

for (const action of ['stop queue', 'cancel attempt']) {
  test(`${action} stops pending batch objects while the submitted attempt reaches a terminal result`, async () => {
    const scope = Vue.effectScope()
    try {
      const objects = [record({ id: 'first', kind: 'view' }), record({ id: 'second', kind: 'view' })], saves = [], executions = [], cancellations = []
      const attempt = { id: 'attempt-first', job_id: 'job', kind: 'ddl', object_id: 'first', status: 'running', units: [] }
      const p = scope.run(() => panel({ jobID: 'job' }, {
        listRepairs: async () => repairList(objects),
        saveRepairDraft: async (_, id, draft) => { saves.push(id); return { data: { version: 2, object: { ...objects.find(item => item.object.id === id).object, units: draft.units } } } },
        executeRepair: async (_, id) => { executions.push(id); return { data: { ...attempt } } },
        getRepairAttempt: async () => ({ data: { ...attempt, status: action === 'cancel attempt' ? 'cancelled' : 'succeeded' } }),
        cancelRepairAttempt: async (...args) => { cancellations.push(args); return {} },
      })); await tick()
      p.selectAllFiltered(); await p.prepareBatch(); p.batchReviewed.value = true
      const run = p.confirmBatch(); await flush()
      assert.equal(p.activeAttempt.value.id, attempt.id)
      assert.equal(p.batchRunning.value, true)
      assert.deepEqual(executions, ['first'], 'the second object must wait for an actual terminal result')
      assert.match(await renderPanel(p), /停止后续执行/)
      if (action === 'cancel attempt') await p.cancelAttempt(); else p.stopBatch()
      assert.equal(p.batchStopped.value, true)
      assert.equal(p.batchRunning.value, true, 'the accepted attempt remains monitored')
      assert.equal(p.batchItems.value.find(item => item.record.object.id === 'second').status, 'stopped')
      assert.equal(cancellations.length, action === 'cancel attempt' ? 1 : 0)
      p.scheduled.at(-1)(); await run; await flush()
      assert.deepEqual(saves, ['first'])
      assert.deepEqual(executions, ['first'])
      assert.equal(p.batchRunning.value, false)
      assert.equal(p.batchCompletedCount.value, 2)
      assert.equal(p.activeAttempt.value.status, action === 'cancel attempt' ? 'cancelled' : 'succeeded')
      p.lifecycle.unmount()
    } finally { scope.stop() }
  })
}

test('restoring a cached page refreshes a completed server attempt without resuming its batch', async () => {
  const scope = Vue.effectScope()
  try {
    let objects = [record({ id: 'first', kind: 'view' }), record({ id: 'second', kind: 'view' })], accepted = false, completed = false
    const saves = [], executions = [], polls = []
    const attempt = { id: 'attempt-first', job_id: 'job', kind: 'ddl', object_id: 'first', status: 'running', units: [] }
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => {
        const result = repairList(objects)
        if (accepted && !completed) result.data.running_attempt_id = attempt.id
        return result
      },
      saveRepairDraft: async (_, id, draft) => { saves.push(id); return { data: { version: 2, object: { ...objects.find(item => item.object.id === id).object, units: draft.units } } } },
      executeRepair: async (_, id) => { executions.push(id); accepted = true; return { data: { ...attempt } } },
      getRepairAttempt: async (_, id) => { polls.push(id); return { data: { ...attempt, status: completed ? 'succeeded' : 'running' } } },
    })); await tick()
    p.selectAllFiltered(); await p.prepareBatch(); p.batchReviewed.value = true
    const run = p.confirmBatch(); await flush()
    assert.equal(p.activeAttempt.value.status, 'running')
    assert.deepEqual(executions, ['first'])
    p.leaveBatchPage(); await run; await flush()
    assert.equal(p.batchRunning.value, false)
    assert.deepEqual(Array.from(p.batchItems.value, item => item.status), ['unknown', 'stopped'])
    completed = true
    objects = [{ version: 3, object: { ...objects[0].object, status: 'succeeded', units: [unit('table', 'succeeded')] } }, objects[1]]
    p.restoreBatchPage({ persisted: true }); await flush()
    assert.deepEqual(polls, ['attempt-first'], 'a server-completed attempt is polled even without running_attempt_id')
    assert.equal(p.activeAttempt.value.status, 'succeeded')
    assert.deepEqual(Array.from(p.batchItems.value, item => item.status), ['succeeded', 'stopped'])
    assert.equal(p.batchRunning.value, false)
    assert.equal(p.batchStopped.value, true)
    assert.equal(p.busy.value, false)
    assert.equal(p.batchCompletedCount.value, 2)
    assert.equal(p.records.value.find(item => item.object.id === 'second').object.status, 'failed')
    assert.deepEqual(saves, ['first'])
    assert.deepEqual(executions, ['first'], 'returning to the page must never submit the remaining object')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('repair formatting uses the target dialect and honors read-only and busy states', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.job.value.dst_db_type = 'dameng'
    p.openEditor(record({ units: [unit('pending', 'pending'), unit('success', 'succeeded'), unit('danger', 'pending', { destructive: true })] }))
    let editors
    const inspect = async () => { editors = []; return renderPanel(p, undefined, props => { editors.push(props) }) }
    await inspect()
    assert.equal(editors.length, 1, 'successful and destructive units stay read-only')
    assert.equal(editors[0].formatDbType, 'dameng')
    assert.equal(editors[0].formatDisabled, false)
    p.saving.value = true; await inspect()
    assert.equal(editors[0].formatDisabled, true)
    p.saving.value = false; p.job.value.status = 'running'; await inspect()
    assert.equal(editors[0].formatDisabled, true)
    p.job.value.status = 'failed'; p.editing.value.object.status = 'unknown'; await inspect()
    assert.equal(editors[0].formatDisabled, true)
    p.openEditor(record({ units: [unit('waiting', 'running'), unit('uncertain', 'unknown'), unit('draft', 'pending')] }))
    await inspect()
    assert.deepEqual(editors.map(editor => editor.formatDisabled), [true, true, false])
    assert.ok(editors.every(editor => editor.showCopy))
    p.openEditor(record({ diagnostic_only: true })); await inspect()
    assert.equal(editors.length, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('manual SQL preserves whitespace, comments and line endings when saved, reopened and executed', async () => {
  const scope = Vue.effectScope()
  try {
    const original = 'Create View "OrdersView" AS select Id, Name from "Orders" where Id > 1;'
    let saved = record({ kind: 'view', ddl: original, units: [unit('view', 'failed', { sql: original, original_sql: original })] })
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => ({ data: { objects: [saved], binding: { configured: true } } }),
      saveRepairDraft: async (_, __, draft) => {
        saved = { version: saved.version + 1, object: { ...saved.object, units: draft.units.map(item => ({ ...item })) } }
        return { data: saved }
      },
    })); await tick()
    p.openEditor(saved)
    assert.equal(p.draftUnits.value[0].sql, original)
    const edited = '  -- keep this comment\r\nBEGIN\r\n  NULL;\r\nEND;  \r\n'
    p.draftUnits.value[0].sql = edited
    assert.equal(await p.saveDraft(), true)
    p.closeEditor(); p.openEditor(saved)
    assert.equal(p.draftUnits.value[0].sql, edited)
    assert.equal(p.draftUnits.value[0].original_sql, original)
    assert.equal(p.editing.value.object.ddl, original)
    await p.prepareExecute()
    assert.equal(p.executionSnapshot.value[0].sql, edited)
    p.draftUnits.value[0].sql = original
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('category buttons and dropdown filter the same objects and keep counts independent of search', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [
      record({ id: 'fixed', status: 'succeeded', original_status: 'failed', data_status: 'pending' }),
      record({ id: 'pending', status: 'pending' }),
      record({ id: 'failed', status: 'failed' }),
      record({ id: 'draft', status: 'draft' }),
      record({ id: 'unknown', status: 'unknown' }),
      record({ id: 'blocked', status: 'blocked', data_status: 'blocked' }),
      record({ id: 'original-success', status: 'succeeded', original_status: 'succeeded' }),
      record({ id: 'diagnostic', diagnostic_only: true, data_status: 'failed' }),
      record({ id: 'index', kind: 'index', data_status: 'failed' }),
    ]
    const expected = {
      repaired: ['fixed'], pending: ['pending', 'failed', 'draft', 'unknown', 'diagnostic', 'index'],
      blocked: ['blocked'], data: ['fixed', 'blocked'], review: [],
    }
    assert.equal(utils.repairCategories.find(category => category.key === 'repaired').label, '修复执行成功')
    let buttons, dropdown
    await renderPanel(p, tree => {
      buttons = findNodes(tree, node => node.type === 'button' && node.props?.class?.includes('repair-stat'))
      dropdown = findNodes(tree, node => node.props?.style?.width === '150px' && node.props?.['onUpdate:modelValue'])[0]
    })
    assert.equal(buttons.length, 5)
    assert.ok(dropdown)
    for (const [index, category] of utils.repairCategories.entries()) {
      p.keyword.value = 'unrelated'; p.page.value = 5
      p.highlightedObjectID.value = 'fixed'; p.pendingFocus.value = { kind: 'tables', name: 'Orders' }
      buttons[index].props.onClick()
      await tick()
      assert.equal(p.filter.value, category.key)
      assert.equal(p.keyword.value, '')
      assert.equal(p.page.value, 1)
      assert.equal(p.highlightedObjectID.value, '')
      assert.equal(p.pendingFocus.value, null)
      assert.deepEqual(Array.from(p.visibleRecords.value, item => item.object.id), expected[category.key])
      assert.equal(p.stats.value[category.key], expected[category.key].length)
      let renderedDropdown
      const html = await renderPanel(p, tree => {
        renderedDropdown = findNodes(tree, node => node.props?.style?.width === '150px' && node.props?.['onUpdate:modelValue'])[0]
      })
      assert.equal(renderedDropdown.props.modelValue, category.key)
      const renderedButtons = html.match(/<button\b[^>]*class="[^"]*\brepair-stat\b[^"]*"[^>]*>.*?<\/button>/gs)
      assert.equal(renderedButtons.length, 5)
      assert.match(renderedButtons[index], /type="button"/)
      assert.match(renderedButtons[index], /aria-pressed="true"/)
      assert.match(renderedButtons[index], /repair-stat-active/)
      assert.doesNotMatch(renderedButtons[index], /disabled/)
      assert.ok(renderedButtons[index].includes(category.label))
    }
    p.keyword.value = 'does-not-match'
    dropdown.props['onUpdate:modelValue']('pending')
    await tick()
    assert.equal(p.filter.value, 'pending')
    assert.equal(p.keyword.value, 'does-not-match')
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.stats.value.pending, expected.pending.length)
    assert.equal(p.emptyDescription.value, '没有匹配的对象')
    // Clicking the already selected category still clears the search and page.
    p.page.value = 3; buttons[1].props.onClick(); await tick()
    assert.equal(p.page.value, 1)
    assert.equal(p.visibleRecords.value.length, expected.pending.length)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('zero-count categories stay clickable and explain empty results with a reset action', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [record({ status: 'succeeded', original_status: 'succeeded' })]
    assert.equal(utils.repairCategories.find(category => category.key === 'repaired').empty, '当前无修复执行成功的对象')
    let buttons
    await renderPanel(p, tree => { buttons = findNodes(tree, node => node.type === 'button' && node.props?.class?.includes('repair-stat')) })
    for (const [index, category] of utils.repairCategories.entries()) {
      assert.equal(p.stats.value[category.key], 0)
      assert.equal(buttons[index].props.disabled, undefined)
      buttons[index].props.onClick(); await tick()
      const html = await renderPanel(p)
      assert.equal(p.visibleRecords.value.length, 0)
      assert.ok(html.includes(category.empty))
      assert.ok(html.includes('查看全部对象'))
    }
    p.showAllObjects(); await tick()
    assert.equal(p.filter.value, 'all')
    assert.equal(p.visibleRecords.value.length, 1)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('repaired category preserves legacy execution evidence and excludes verification-only success', () => {
  const object = record({ status: 'succeeded', units: [] }).object
  assert.equal(utils.matchesRepairFilter(object, 'repaired'), false)
  for (const extra of [{ original_status: 'failed' }, { original_error: 'failed migration' }, { error: 'legacy failure' }, { units: [unit('create', 'succeeded')] }]) {
    assert.equal(utils.matchesRepairFilter({ ...object, ...extra }, 'repaired'), true)
  }
  for (const kind of ['ddl', 'recovery']) {
    assert.equal(utils.matchesRepairFilter(object, 'repaired', [{ object_id: 'obj', kind, status: 'succeeded' }]), true)
  }
  for (const kind of ['verification', 'manual_verification']) {
    assert.equal(utils.matchesRepairFilter(object, 'repaired', [{ object_id: 'obj', kind, status: 'succeeded' }]), false)
  }
  assert.equal(utils.matchesRepairFilter(object, 'repaired', [{ object_id: 'other', kind: 'ddl', status: 'succeeded' }]), false)
  assert.equal(utils.matchesRepairFilter({ ...object, original_status: 'succeeded', units: [unit('create', 'succeeded')] }, 'repaired'), false)
  assert.equal(utils.matchesRepairFilter({ ...object, status: 'unknown', original_status: 'failed' }, 'repaired'), false)
  for (const status of ['success', 'repaired']) assert.equal(utils.matchesRepairFilter({ ...object, status, original_status: 'failed' }, 'repaired'), true)
  for (const data_status of [undefined, 'not_required', 'succeeded', 'success', 'repaired']) assert.equal(utils.matchesRepairFilter({ ...object, data_status }, 'data'), false)
})

test('refresh keeps category and search while repairs leave it and pagination shrinks', async () => {
  const scope = Vue.effectScope()
  try {
    let saved = Array.from({ length: 12 }, (_, index) => record({ id: `obj-${index}`, original_status: 'failed', original_error: 'original failure' }))
    let fail = false
    const p = scope.run(() => panel({ jobID: 'job' }, { listRepairs: async () => {
      if (fail) throw new Error('refresh unavailable')
      return { data: { objects: saved, binding: { configured: true } } }
    } })); await tick()
    p.selectRepairFilter('pending'); p.keyword.value = 'Orders'; await tick(); p.page.value = 2
    saved = saved.map((item, index) => index >= 9 ? { ...item, object: { ...item.object, status: 'succeeded', units: [unit('create', 'succeeded')] } } : item)
    await p.refresh(); await tick()
    assert.equal(p.filter.value, 'pending')
    assert.equal(p.keyword.value, 'Orders')
    assert.equal(p.visibleRecords.value.length, 9)
    assert.equal(p.page.value, 1)
    assert.equal(p.stats.value.pending, 9)
    assert.equal(p.stats.value.repaired, 3)
    assert.equal(p.emitted.at(-1)[1].attention, 9)
    fail = true; await p.refresh(); await tick()
    assert.equal(p.summary.value.state, 'unknown')
    assert.equal(p.emptyDescription.value, '修复状态未知，请刷新重试')
    assert.equal(p.filter.value, 'pending')
    assert.equal(p.keyword.value, 'Orders')
    fail = false
    saved = saved.map(item => ({ ...item, object: { ...item.object, status: 'succeeded', units: [unit('create', 'succeeded')] } }))
    await p.refresh(); await tick()
    assert.equal(p.summary.value.state, 'ready')
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.stats.value.pending, 0)
    assert.equal(p.stats.value.repaired, 12)
    assert.equal(p.emitted.at(-1)[1].attention, 0)
    assert.equal(saved[0].object.original_error, 'original failure')
    p.selectRepairFilter('repaired'); await tick()
    assert.equal(p.visibleRecords.value.length, 12)
    p.page.value = 2; await p.refresh(); await tick()
    assert.equal(p.page.value, 2, 'valid page is preserved during refresh')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('data recovery completion updates category membership and summary through polling', async () => {
  const scope = Vue.effectScope()
  try {
    let saved = record({ status: 'succeeded', original_status: 'failed', data_status: 'pending' })
    let completed = false
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => ({ data: { objects: [saved], binding: { configured: true } } }),
      startRecovery: async () => ({ data: { id: 'recovery', kind: 'recovery', object_id: 'obj', status: 'running', units: [] } }),
      getRepairAttempt: async () => ({ data: { id: 'recovery', kind: 'recovery', object_id: 'obj', status: completed ? 'succeeded' : 'running', units: [] } }),
    })); await tick()
    p.selectRepairFilter('repaired'); await tick()
    assert.equal(p.visibleRecords.value.length, 1)
    assert.equal(p.stats.value.data, 1)
    p.selectRepairFilter('data'); await tick()
    assert.equal(p.visibleRecords.value.length, 1)
    assert.equal(statusCells(await renderPanel(p))[0].text, '表结构：执行成功数据：待导入')
    p.recoveryObject.value = saved
    p.recoveryPlan.value = { token: 'preview', preview: { data_required: true, target_rows: 0, related: [] } }
    p.recoveryForm.sourceQuiesced = true; p.recoveryForm.targetQuiesced = true; p.recoveryForm.reviewed = true
    await p.confirmRecovery()
    assert.equal(p.activeAttempt.value.status, 'running')
    completed = true; saved = { ...saved, object: { ...saved.object, data_status: 'succeeded' } }
    p.scheduled.at(-1)()
    await new Promise(resolve => setImmediate(resolve)); await tick()
    assert.equal(p.activeAttempt.value.status, 'succeeded')
    assert.equal(p.filter.value, 'data')
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.stats.value.data, 0)
    assert.equal(p.stats.value.repaired, 1)
    assert.equal(p.summary.value.attention, 0)
    assert.equal(p.emitted.at(-1)[1].attention, 0)
    assert.match(await renderPanel(p), /当前无待补数据对象/)
    p.selectRepairFilter('repaired'); await tick()
    assert.equal(p.visibleRecords.value.length, 1)
    assert.deepEqual(statusCells(await renderPanel(p)), [{ text: '表结构：执行成功数据：导入成功', colors: ['green', 'green'] }])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('rendered manual repair shows its entry and editor while keeping source definition read-only', async () => {
  const scope = Vue.effectScope()
  try {
    const failed = record({ kind: 'index', table: 'Orders', target_name: 'ix', ddl: '', units: [], source_ddl: 'SOURCE REFERENCE SQL' })
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.job.value.dst_db_type = 'gaussdb'; p.records.value = [failed]
    assert.ok((await renderPanel(p)).includes('编写 DDL'))
    p.openEditor(failed)
    p.toggleReference('source')
    const html = await renderPanel(p)
    for (const label of ['添加执行单元', '保存草稿', '保存并执行', 'GaussDB', 'Schema：public', '所属表：Orders', '源端定义（只读', 'SOURCE REFERENCE SQL']) assert.ok(html.includes(label), label)
    assert.match(html, /<textarea\b[^>]*><\/textarea>/)
    assert.ok(!html.includes('恢复原文'))
    p.openEditor(record({ diagnostic_only: true, units: [], ddl: '' }))
    p.records.value = [] // Inspect diagnostic controls without the table's explanatory batch text.
    const diagnostic = await renderPanel(p)
    for (const label of ['添加执行单元', '保存草稿', '保存并执行']) assert.ok(!diagnostic.includes(label), label)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('failed table without original DDL previews, saves and executes the revised column types', async () => {
  const scope = Vue.effectScope()
  try {
    const failed = record({ table_type_editable: true, ddl: '', units: [], original_error: '不能将含小数的 NUMERIC 写入 INT' })
    const sql = 'CREATE TABLE Orders (weight DECIMAL(18,4))'
    const columns = [{ source_name: 'ReferenceWeight', source_type: 'NUMERIC', target_name: 'referenceweight', target_type: 'INT' }]
    const generated = [unit('create', 'pending', { sql, original_sql: sql })]
    const previewRequests = []
    let saved = failed, saveRequest, executeRequest
    const attempt = { id: 'table-type-attempt', kind: 'ddl', object_id: 'obj', status: 'running', units: generated }
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([saved]),
      previewTableTypeRepairPlan: async (_job, _object, request) => {
        previewRequests.push(JSON.parse(JSON.stringify(request)))
        return { data: { version: request.version, columns, units: request.column_types ? generated : [], fingerprint: request.column_types ? 'preview' : undefined } }
      },
      saveRepairDraft: async (_job, _object, request) => {
        saveRequest = JSON.parse(JSON.stringify(request))
        saved = { version: 2, object: { ...failed.object, status: 'draft', units: generated, table_type_plan: { column_types: saveRequest.column_types, binding_version: 1 }, column_mapping: saveRequest.column_mapping } }
        return { data: saved }
      },
      executeRepair: async (_job, _object, request) => {
        executeRequest = JSON.parse(JSON.stringify(request))
        return { data: attempt }
      },
      getRepairAttempt: async () => ({ data: attempt }),
    }))
    await tick()
    p.openEditor(failed)
    await tick()
    assert.deepEqual(previewRequests, [{ version: 1 }])
    const html = await renderPanel(p)
    assert.match(html, /目标列类型/)
    assert.match(html, /ReferenceWeight/)
    assert.match(html, /不能将含小数的 NUMERIC 写入 INT/)
    assert.doesNotMatch(html, /<textarea/)
    p.tableTypeSearch.value = 'invalid'
    await tick()
    assert.match(await renderPanel(p), /没有匹配的列/)
    p.tableTypeSearch.value = ''

    p.tableTypeValues.value.ReferenceWeight = 'DECIMAL(18,4)'
    assert.equal(p.canExecute.value, false)
    await p.refreshTableTypePlan(true)
    assert.equal(p.canExecute.value, true)
    p.tableTypeMappings.value.ReferenceWeight = 'weight'
    assert.equal(p.canExecute.value, false)
    assert.match(await renderPanel(p), /列设置已更改/)
    await p.refreshTableTypePlan(true)
    assert.match(await renderPanel(p), /CREATE TABLE Orders \(weight DECIMAL\(18,4\)\)/)
    await p.saveTableTypeDraft()
    assert.deepEqual(saveRequest, {
      version: 1, mode: 'table_types', reviewed: true, column_mapping: { ReferenceWeight: 'weight' },
      column_types: { ReferenceWeight: 'DECIMAL(18,4)' }, plan_fingerprint: 'preview',
    })
    assert.equal(executeRequest, undefined)
    p.closeEditor()
    columns[0].target_name = 'weight'
    p.openEditor(saved)
    await tick()
    assert.equal(p.tableTypeValues.value.ReferenceWeight, 'DECIMAL(18,4)')
    assert.equal(p.canExecute.value, true)
    p.binding.value.version = 2
    assert.equal(p.canExecute.value, false)
    assert.match(await renderPanel(p), /连接绑定已更改/)
    p.binding.value.version = 1
    await p.prepareExecute()
    assert.deepEqual(executeRequest, { version: 2, request_id: 'uuid-2', confirmed: true })
    assert.equal(p.executionSnapshot.value[0].sql, sql)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('an existing target uses catalog column names and requires explicit confirmation before ALTER', async () => {
  const scope = Vue.effectScope()
  try {
    const existing = record({ diagnostic_only: true, table_type_editable: true, table_alter_editable: true, ddl: '', units: [], data_status: 'failed', original_error: 'original preflight failure' })
    const sql = 'ALTER TABLE public."Orders" ALTER COLUMN "LocalWeight" TYPE DECIMAL(18,4)'
    const columns = [
      { source_name: 'WeightInSource', source_type: 'NUMERIC', target_name: 'Weight', target_type: 'INT' },
      { source_name: '', source_type: '', target_name: 'LocalWeight', target_type: 'SMALLINT' },
    ]
    const generated = [unit('alter', 'pending', { sql, original_sql: sql })]
    const previewRequests = []
    let saved = existing, saveRequest, executeRequest
    const attempt = { id: 'alter-attempt', kind: 'table_type_alter', object_id: 'obj', status: 'succeeded', units: generated }
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => {
        const response = repairList([saved])
        if (!executeRequest) response.data.binding.configured = false // ALTER can use a verified target-only binding.
        return response
      },
      previewTableTypeRepairPlan: async (_job, _object, request) => {
        previewRequests.push(JSON.parse(JSON.stringify(request)))
        return { data: { version: request.version, operation: 'alter', columns, units: request.column_types ? generated : [], fingerprint: request.column_types ? 'preview' : undefined } }
      },
      saveRepairDraft: async (_job, _object, request) => {
        saveRequest = JSON.parse(JSON.stringify(request))
        saved = { version: 2, object: { ...existing.object, table_alter_plan: { status: 'draft', object_version: 2, column_types: saveRequest.column_types, units: generated } } }
        return { data: saved }
      },
      executeRepair: async (_job, _object, request) => {
        executeRequest = JSON.parse(JSON.stringify(request))
        columns[1].target_type = 'DECIMAL(18,4)'
        saved = { version: 3, object: { ...saved.object, table_alter_plan: { ...saved.object.table_alter_plan, status: 'succeeded', units: [unit('alter', 'succeeded', { sql })] }, applied_target_column_types: { LocalWeight: 'DECIMAL(18,4)' } } }
        return { data: attempt }
      },
      getRepairAttempt: async () => ({ data: attempt }),
    }))
    await tick()
    p.openEditor(existing)
    await tick()
    assert.deepEqual(previewRequests[0], { version: 1 })
    assert.equal(p.alteringTable.value, true)
    assert.equal(p.tableTypeMappingEditable.value, false)
    assert.match(await renderPanel(p), /调整已有目标表的列类型[^]*当前类型[^]*LocalWeight[^]*SMALLINT/)

    p.tableTypeValues.value.LocalWeight = 'DECIMAL(18,4)'
    await p.refreshTableTypePlan(true)
    assert.deepEqual(previewRequests[1], { version: 1, operation: 'alter', column_types: { LocalWeight: 'DECIMAL(18,4)' } })
    assert.match(await renderPanel(p), /确认类型转换可能造成舍入或截断/)
    await p.prepareExecute()
    assert.equal(executeRequest, undefined)
    p.tableAlterReviewed.value = true
    assert.equal(p.canExecute.value, true)
    assert.equal(await p.saveTableTypeDraft(), true)
    assert.deepEqual(saveRequest, { mode: 'table_types', operation: 'alter', version: 1, reviewed: true, column_types: { LocalWeight: 'DECIMAL(18,4)' }, plan_fingerprint: 'preview' })
    assert.equal(saved.object.status, 'failed')
    assert.deepEqual(saved.object.units, [])
    p.closeEditor()
    p.openEditor(saved)
    await tick()
    assert.equal(p.canExecute.value, false)
    p.tableAlterReviewed.value = true
    assert.equal(p.canExecute.value, true)
    await p.prepareExecute()
    assert.deepEqual(executeRequest, { operation: 'alter', version: 2, request_id: 'uuid-1', confirmed: true })
    assert.equal(p.executionSnapshot.value[0].sql, sql)
    assert.equal(p.editorVisible.value, true)
    assert.equal(p.canExecute.value, false)
    assert.equal(p.tableTypeColumns.value[1].target_type, 'DECIMAL(18,4)')
    assert.match(await renderPanel(p), /已应用/)
    assert.match(await renderPanel(p), /接续迁移/)
    p.openRecovery(saved)
    assert.equal(p.recoveryVisible.value, true)
    assert.match(utils.formatRepairHistory([saved], [attempt]).join('\n'), /已应用目标类型：LocalWeight DECIMAL\(18,4\)[^]*列类型调整/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('a catalog timeout is recoverable in the modal and a fresh read retains edits to existing columns', async () => {
  const scope = Vue.effectScope()
  try {
    const failed = record({ table_type_editable: true })
    const columns = [
      { source_name: 'id', source_type: 'INTEGER', target_name: 'id', target_type: 'INT' },
      { source_name: 'removed', source_type: 'NUMERIC', target_name: 'removed', target_type: 'INT' },
    ]
    let reads = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([failed]),
      previewTableTypeRepairPlan: async () => {
        reads++
        if (reads === 1) throw Object.assign(new Error('timeout of 30000ms exceeded'), { code: 'ECONNABORTED' })
        if (reads === 3) throw { response: { status: 504, data: { error: '连接目标库超时，请重试。' } } }
        return { data: { version: 1, operation: 'create', columns: reads === 4 ? columns.slice(0, 1) : columns, units: [] } }
      },
    }))
    await tick()
    p.openEditor(failed)
    await tick()
    const html = await renderPanel(p)
    assert.match(html, /读取列类型超时[^]*重试读取列类型[^]*核对连接/)
    assert.doesNotMatch(html, /timeout of 30000ms/)
    assert.equal(p.canExecute.value, false)
    await p.retryTableTypeCatalog()
    assert.equal(p.tableTypeCatalogFresh.value, true)
    assert.equal(p.tableTypeColumns.value.length, 2)
    p.tableTypeMappings.value.id = 'new_id'
    p.tableTypeValues.value.id = 'BIGINT'
    p.tableTypeValues.value.removed = 'DECIMAL(18,4)'
    await p.retryTableTypeCatalog()
    assert.equal(p.tableTypeCatalogFresh.value, false)
    assert.equal(p.canGenerateTableTypePlan.value, false)
    assert.match(await renderPanel(p), /连接目标库超时/)
    await p.retryTableTypeCatalog()
    assert.equal(p.tableTypeValues.value.id, 'BIGINT')
    assert.equal(p.tableTypeMappings.value.id, 'new_id')
    assert.equal('removed' in p.tableTypeValues.value, false)
    assert.match(await renderPanel(p), /部分列已不存在/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('a stale catalog version reloads the repair record before making another request', async () => {
  const scope = Vue.effectScope()
  try {
    const initial = record({ table_type_editable: true }), latest = { ...initial, version: 2 }
    let reads = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([reads ? latest : initial]),
      previewTableTypeRepairPlan: async (_job, _object, { version }) => {
        reads++
        if (version === 1) throw { response: { status: 409 } }
        return { data: { version, operation: 'create', columns: [{ source_name: 'id', source_type: 'INTEGER', target_name: 'id', target_type: 'INT' }], units: [] } }
      },
    }))
    await tick()
    p.openEditor(initial)
    await tick()
    assert.match(await renderPanel(p), /重新加载修复对象/)
    await p.retryTableTypeCatalog()
    await tick()
    assert.equal(reads, 2)
    assert.equal(p.editing.value.version, 2)
    assert.equal(p.tableTypeCatalogFresh.value, true)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('an uncertain ALTER opens the current target catalog read-only and a failed ALTER requires a fresh plan', async () => {
  const scope = Vue.effectScope()
  try {
    const previous = { column_types: { id: 'BIGINT' }, units: [unit('alter', 'failed', { sql: 'ALTER TABLE Orders ALTER COLUMN id TYPE BIGINT' })] }
    const unknown = record({ table_alter_plan: { ...previous, status: 'unknown', error: 'driver disconnected' } })
    const failed = record({ table_alter_plan: { ...previous, status: 'failed' }, table_alter_editable: true })
    let reads = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([unknown]),
      previewTableTypeRepairPlan: async () => {
        reads++
        return { data: { version: 1, operation: 'alter', columns: [{ source_name: '', source_type: '', target_name: 'id', target_type: 'SMALLINT' }], units: [] } }
      },
    }))
    await tick()
    assert.match(await renderPanel(p), /查看目标列/)
    p.openEditor(unknown)
    await tick()
    assert.equal(reads, 1)
    assert.equal(p.tableTypeDisabled.value, true)
    const html = await renderPanel(p)
    assert.match(html, /上次类型调整的执行结果未知[^]*driver disconnected[^]*SMALLINT/)
    assert.doesNotMatch(html, /生成调整 SQL|执行类型调整|保存草稿/)
    p.openRecovery(unknown)
    assert.equal(p.recoveryVisible.value, false)

    p.openEditor(failed)
    await tick()
    assert.equal(p.canGenerateTableTypePlan.value, true)
    assert.equal(p.canExecute.value, false)
    assert.match(await renderPanel(p), /上次调整失败，请根据当前列类型重新生成调整 SQL/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('table-type preview ignores closed editors and restores an archived hand-written draft', async () => {
  const scope = Vue.effectScope()
  try {
    let resolveOld
    const recordWithPlan = record({
      table_type_editable: true, table_type_plan: { column_types: { id: 'BIGINT' } },
      table_type_manual_draft: { units: [unit('manual', 'pending', { sql: 'CREATE TABLE Orders (historical INT)' })], column_mapping: { id: 'historical' } },
    })
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([]),
      previewTableTypeRepairPlan: (_job, id, request) => id === 'old' ? new Promise(resolve => { resolveOld = resolve }) : Promise.resolve({
        data: { version: request.version, columns: [{ source_name: 'id', source_type: 'INT', target_name: 'id', target_type: 'INT' }], units: [] },
      }),
    }))
    await tick()
    p.openEditor(record({ id: 'old', table_type_editable: true }))
    p.closeEditor()
    p.openEditor(recordWithPlan)
    await tick()
    resolveOld({ data: { version: 1, columns: [{ source_name: 'old column' }], units: [] } })
    await tick()
    assert.equal(p.tableTypeColumns.value[0].source_name, 'id')
    p.tableTypeValues.value.id = 'DECIMAL(12,2)'
    p.selectTableTypeMode(false)
    assert.equal(p.draftUnits.value[0].sql, 'CREATE TABLE Orders (historical INT)')
    assert.equal(p.mappingForm.values.id, 'historical')
    assert.match(await renderPanel(p), /CREATE TABLE Orders \(historical INT\)/)
    p.selectTableTypeMode(true)
    assert.equal(p.tableTypeValues.value.id, 'DECIMAL(12,2)')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('Xugu structured table repair binds the original source for preview and keeps column names read-only', async () => {
  const scope = Vue.effectScope()
  try {
    const failed = record({ table_type_editable: true, xugu_manual_ddl_editable: true, ddl: '', units: [] })
    let request
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: async () => ({ data: { status: 'failed', src_db_type: 'mysql', dst_db_type: 'xugu' } }),
      listRepairs: async () => ({
        data: { objects: [failed], binding: { configured: !!request, legacy: true, src_conn_id: request?.src_conn_id, dst_conn_id: 9, target_schema: 'public' } },
      }),
      listConnections: async () => ({ data: [{ id: 1, db_type: 'mysql' }, { id: 9, db_type: 'xugu' }] }),
      bindRepairConnections: async (_job, params) => { request = JSON.parse(JSON.stringify(params)); return { data: {} } },
      previewTableTypeRepairPlan: async () => {
        if (!request) throw new Error('请绑定原 MySQL 源连接')
        return { data: { version: 1, columns: [{ source_name: 'id', source_type: 'INT', target_name: 'ID', target_type: 'INTEGER' }], units: [] } }
      },
    }))
    await tick()
    p.openEditor(failed)
    await tick()
    assert.match(await renderPanel(p), /请绑定原 MySQL 源连接/)
    await p.openBinding()
    p.bindingForm.src_conn_id = 1
    p.bindingForm.config.Content = 'both'
    assert.match(await renderPanel(p), /源连接（生成建表计划时使用）/)
    await p.saveBinding()
    await tick()
    assert.equal(request.src_conn_id, 1)
    assert.equal(request.config.Content, 'both')
    assert.equal('source_database' in request, false)
    assert.equal('source_schema' in request, false)
    assert.equal(p.tableTypeColumns.value.length, 1)
    assert.equal(p.tableTypeMappingEditable.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('Xugu view repair submits one edited DDL document and preserves history', async () => {
  const scope = Vue.effectScope()
  try {
    const original = 'CREATE VIEW "public"."Orders" AS SELECT id FROM "OrderSource"'
    const sql = 'CREATE OR REPLACE VIEW "public"."Orders" AS\nSELECT id FROM "OrderSource" WHERE id > 0;'
    const repairable = record({ kind: 'view', xugu_manual_ddl_editable: true, ddl: original, source_ddl: 'SOURCE VIEW DEFINITION', units: [unit('create', 'failed', { sql: original, original_sql: original })] })
    let saved = repairable, savedRequest, executeRequest, attempt
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: async () => ({ data: { status: 'failed', src_db_type: 'mysql', dst_db_type: 'xugu' } }),
      listRepairs: async () => ({ data: { objects: [saved], binding: { configured: false, dst_conn_id: 2, target_schema: 'public' } } }),
      saveRepairDraft: async (_job, _object, request) => {
        savedRequest = JSON.parse(JSON.stringify(request))
        saved = { version: 2, object: { ...repairable.object, status: 'draft', manual_sql: true, units: savedRequest.units } }
        return { data: saved }
      },
      executeRepair: async (_job, _object, request) => {
        executeRequest = JSON.parse(JSON.stringify(request))
        saved = { version: 3, object: { ...saved.object, status: 'succeeded', xugu_manual_ddl_editable: false } }
        attempt = { id: 'xugu-attempt', kind: 'ddl', object_id: repairable.object.id, status: 'succeeded', units: savedRequest.units }
        return { data: attempt }
      },
      getRepairAttempt: async () => ({ data: attempt }),
      listRepairAttempts: async () => ({ data: { items: attempt ? [attempt] : [] } }),
    })); await tick()
    assert.match(await renderPanel(p), /编辑 DDL/)
    p.openEditor(repairable)
    p.toggleReference('source')
    const editors = []
    const html = await renderPanel(p, undefined, props => editors.push(props))
    assert.equal(editors.length, 1)
    assert.equal(editors[0].modelValue, original)
    assert.equal(editors[0].executionMode, 'document')
    assert.match(html, /SOURCE VIEW DEFINITION/)
    assert.match(html, /原始目标 DDL/)
    assert.doesNotMatch(html, /添加执行单元|移除此单元|批量执行|接续迁移|补充列映射|重新生成索引计划/)
    p.draftUnits.value.find(step => step.id === 'create').sql = sql
    await p.prepareExecute()
    assert.equal(savedRequest.mode, 'manual_sql')
    assert.equal(savedRequest.reviewed, true)
    assert.equal('column_mapping' in savedRequest, false)
    assert.deepEqual(savedRequest.units.map(step => [step.id, step.sql, step.selected]), [['create', sql, true]])
    assert.deepEqual(executeRequest, { version: 2, request_id: 'uuid-1', confirmed: true })
    assert.equal(p.executionSnapshot.value.length, 1)
    assert.equal(p.editorVisible.value, false)
    p.showAllObjects()
    assert.doesNotMatch(await renderPanel(p), /编辑 DDL|编写 DDL/)
    assert.ok((await p.exportHistory()).join('\n').includes(sql))
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('Xugu table repair retains a committed DROP TABLE as an unselected step', async () => {
  const scope = Vue.effectScope()
  try {
    const dropSQL = 'DROP TABLE IF EXISTS "public"."Orders" RESTRICT'
    const createSQL = 'CREATE TABLE "public"."Orders" (id INT)'
    const revisedSQL = 'CREATE TABLE "public"."Orders" (id BIGINT)'
    const drop = unit('drop', 'succeeded', { sql: dropSQL, original_sql: dropSQL, selected: false, destructive: true })
    const create = unit('create', 'failed', { sql: createSQL, original_sql: createSQL })
    const table = record({ xugu_manual_ddl_editable: true, ddl: `${dropSQL};\n${createSQL}`, units: [drop, create] })
    let savedRequest
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: async () => ({ data: { status: 'failed', src_db_type: 'mysql', dst_db_type: 'xugu' } }),
      listRepairs: async () => repairList([table]),
      saveRepairDraft: async (_job, _object, request) => {
        savedRequest = JSON.parse(JSON.stringify(request))
        return { data: { version: 2, object: { ...table.object, status: 'draft', manual_sql: true, units: savedRequest.units } } }
      },
    })); await tick()
    p.openEditor(table)
    const editors = []
    const html = await renderPanel(p, undefined, props => editors.push(props))
    assert.match(html, /已提交步骤/)
    assert.equal(editors.length, 1)
    assert.equal(editors[0].modelValue, createSQL)
    p.draftUnits.value.find(step => step.id === 'create').sql = revisedSQL
    assert.equal(await p.saveDraft(), true)
    assert.deepEqual(savedRequest.units, [drop, { ...create, sql: revisedSQL }])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('Xugu repair gates blank, unsupported and uncertain objects and rebinds only the original target', async () => {
  const scope = Vue.effectScope()
  try {
    const blank = record({ id: 'blank', kind: 'view', ddl: '', units: [], xugu_manual_ddl_editable: true })
    const uncertain = record({ id: 'unknown', kind: 'view', status: 'unknown', xugu_manual_ddl_editable: true })
    const uncertainUnit = record({ id: 'unknown-unit', kind: 'view', units: [unit('uncertain', 'unknown')], xugu_manual_ddl_editable: true })
    const unsupported = record({ id: 'diagnostic', kind: 'index', diagnostic_only: true, ddl: 'CREATE INDEX original_index ON Orders (id)' })
    let request
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: async () => ({ data: { status: 'failed', src_db_type: 'mysql', dst_db_type: 'xugu' } }),
      listRepairs: async () => ({ data: { objects: [blank, uncertain, uncertainUnit, unsupported], binding: { configured: false, legacy: true, src_conn_id: 1, dst_conn_id: request?.dst_conn_id, target_schema: 'public' } } }),
      listConnections: async () => ({ data: [{ id: 1, db_type: 'mysql' }, { id: 9, db_type: 'xugu' }] }),
      bindRepairConnections: async (_job, params) => { request = JSON.parse(JSON.stringify(params)); return { data: {} } },
    })); await tick()
    const actions = tableCells(await renderPanel(p)).filter(cell => cell.title === '操作').map(cell => cell.text)
    assert.equal(actions.filter(action => action.includes('编写 DDL')).length, 1)
    assert.equal(actions.filter(action => action.includes('查看诊断')).length, 3)
    await p.openBinding()
    const bindingHTML = await renderPanel(p)
    assert.match(bindingHTML, /绑定原目标连接/)
    assert.doesNotMatch(bindingHTML, /源连接（接续数据需要）|原迁移内容|源 schema/)
    p.bindingForm.dst_conn_id = 9
    await p.saveBinding()
    assert.deepEqual(request, { src_conn_id: 0, dst_conn_id: 9 })
    p.openEditor(blank)
    assert.equal(p.draftUnits.value.length, 1)
    assert.equal(p.draftUnits.value[0].sql, '')
    assert.equal(p.canExecute.value, false)
    assert.equal(await p.saveDraft(), false)
    p.draftUnits.value[0].sql = 'CREATE VIEW "public"."Orders" AS SELECT 1 AS id'
    assert.equal(p.canExecute.value, true)
    p.openEditor(uncertainUnit)
    assert.equal(p.canExecute.value, false)
    assert.equal(await p.saveDraft(), false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('repair references start collapsed and copy the displayed definitions without changing the draft', async () => {
  const scope = Vue.effectScope()
  try {
    const copied = [], copyButtons = []
    const p = scope.run(() => panel({ jobID: 'job' }, { copyText: async text => copied.push(text) }))
    await tick()
    const source = '  SELECT a\r\nFROM base;  ', suggested = 'SELECT a FROM public.base;', original = 'SELECT a FROM target;'
    p.openEditor(record({
      kind: 'view', source_ddl: source, suggested_ddl: suggested, ddl: original, dependencies: ['base'],
      original_error: 'syntax error', original_driver_error: { message: 'driver details', sql_state: '42601' },
    }))
    p.draftUnits.value[0].sql = 'unsaved draft'
    let toggles
    const initial = await renderPanel({ ...p, copyButtons, inspectEditor: tree => {
      toggles = findNodes(tree, n => n.type === 'button' && n.props?.['aria-expanded'] === false)
    } })
    assert.match(initial, /<details class="driver-error-details">/)
    assert.equal(copyButtons.length, 0)
    assert.equal(toggles.length, 4)
    for (const button of toggles) button.props.onClick()
    const expanded = await renderPanel({ ...p, copyButtons })
    assert.match(expanded, /<li>base<\/li>/)
    assert.deepEqual(copyButtons.map(b => b.label), ['复制源端定义', '复制建议 DDL', '复制原始目标 DDL'])
    for (const button of copyButtons) await button.click()
    assert.deepEqual(copied, [source, suggested, original])
    assert.equal(p.draftUnits.value[0].sql, 'unsaved draft')

    p.openEditor(record({ kind: 'trigger', mysql_pg_trigger: {}, source_ddl: 'previous source', units: [] }))
    assert.equal(p.expandedReferences.size, 0)
    p.triggerPlanCandidate.value = { object: { source_ddl: 'current trigger definition', units: [] }, message: '核对' }
    copyButtons.length = 0
    await renderPanel({ ...p, copyButtons })
    assert.equal(copyButtons.length, 1)
    await copyButtons[0].click()
    assert.equal(copied.at(-1), 'current trigger definition')
    assert.equal(p.triggerPlanReviewed.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('diagnostic DDL and execution history copy each exact snapshot independently', async () => {
  const scope = Vue.effectScope()
  try {
    const copied = [], copyButtons = []
    const p = scope.run(() => panel({ jobID: 'job' }, { copyText: async text => copied.push(text) }))
    await tick()
    p.job.value.dst_db_type = 'xugu'
    p.records.value = [record({ kind: 'view', original_error: 'error', ddl: 'target DDL', source_ddl: 'source DDL' })]
    p.openErrorDetails(p.visibleRecords.value[0])
    await renderPanel({ ...p, copyButtons })
    assert.deepEqual(copyButtons.map(b => b.label), ['复制目标 DDL', '复制源端 DDL'])
    for (const button of copyButtons) await button.click()
    p.closeErrorDetails()
    p.attempts.value = [{ id: 'past', object_id: 'obj', kind: 'ddl', status: 'failed', units: [
      unit('first', 'succeeded'), unit('second', 'failed', { sql: '  SELECT 2;\n' }),
    ] }]
    p.historyVisible.value = true
    copyButtons.length = 0
    await renderPanel({ ...p, copyButtons })
    for (const button of copyButtons) await button.click()
    assert.deepEqual(copied, ['target DDL', 'source DDL', 'CREATE first', '  SELECT 2;\n'])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('recovery copies all displayed units of one related object, falling back to its DDL', async () => {
  const scope = Vue.effectScope()
  try {
    const copied = [], copyButtons = []
    const p = scope.run(() => panel({ jobID: 'job' }, { copyText: async text => copied.push(text) }))
    await tick()
    p.recoveryObject.value = record()
    p.recoveryVisible.value = true
    p.recoveryPlan.value = { preview: { data_required: false, related: [
      record({ id: 'a', units: [unit('one', 'pending'), unit('two', 'pending')] }).object,
      record({ id: 'b', units: [], ddl: 'CREATE INDEX fallback' }).object,
    ] } }
    await renderPanel({ ...p, copyButtons })
    assert.deepEqual(copyButtons.map(b => b.label), ['复制 DDL', '复制 DDL'])
    for (const button of copyButtons) await button.click()
    assert.deepEqual(copied, ['CREATE one\n\nCREATE two', 'CREATE INDEX fallback'])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('copy buttons use the current SQL of each step, including read-only steps', async () => {
  const scope = Vue.effectScope()
  try {
    const copied = []
    const p = scope.run(() => panel({ jobID: 'job' }, { copyText: async text => {
      if (text === 'denied') throw new Error('clipboard unavailable')
      copied.push(text)
    } })); await tick()
    const original = record({ units: [unit('done', 'succeeded'), unit('edit', 'failed')] })
    p.openEditor(original)
    const draft = '  SELECT 1;\r\n-- keep whitespace  '
    p.draftUnits.value[1].sql = draft
    p.draftUnits.value[1].selected = false
    p.addUnit()
    const copyButtons = [], editors = []
    await renderPanel({ ...p, copyButtons }, undefined, props => editors.push(props))
    assert.equal(copyButtons.length, 1, 'only the committed unit has a header copy button')
    await copyButtons[0].click()
    assert.deepEqual(copied, ['CREATE done'])
    assert.equal(p.messages.at(-1), 'SQL 已复制')
    assert.deepEqual(editors.map(e => [e.modelValue, e.showCopy, e.clearable]), [[draft, true, true], ['', true, true]])
    assert.equal(p.draftUnits.value[1].selected, false)
    p.openEditor(record({ kind: 'trigger', mysql_pg_trigger: {}, units: [unit('a', 'failed', { sql: 'denied' }), unit('b', 'failed')] }))
    copyButtons.length = 0
    await renderPanel({ ...p, copyButtons })
    await copyButtons[0].click()
    assert.equal(p.messages.at(-1), '复制 SQL 失败')
    await copyButtons[1].click()
    assert.equal(copied.at(-1), 'CREATE b')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('SQL Server view suggestions stay read-only until explicitly adopted and do not execute on adoption', async () => {
  const scope = Vue.effectScope()
  try {
    const source = "CREATE VIEW [dbo].[CatalogView] AS SELECT name FROM syscolumns WHERE id=object_id('SourceView')"
    const suggested = "CREATE OR REPLACE VIEW app.catalogview AS SELECT column_name AS name FROM information_schema.columns WHERE table_schema='app' AND table_name='sourceview'"
    const failed = record({ kind: 'view', name: 'catalogview', target_name: 'catalogview', schema: 'app', ddl: '', units: [], source_ddl: source, suggested_ddl: suggested, original_error: '系统目录列名参与业务关联，需人工适配', requires_review: true })
    const calls = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      saveRepairDraft: async () => { calls.push('save'); throw new Error('must not save on adoption') },
      executeRepair: async () => { calls.push('execute'); throw new Error('must not execute on adoption') },
    }))
    await tick(); p.job.value.dst_db_type = 'kingbase'; p.records.value = [failed]
    p.openEditor(failed)
    assert.equal(p.draftUnits.value.length, 0, 'opening the editor does not adopt the candidate')
    p.toggleReference('source')
    p.toggleReference('suggested')
    const html = await renderPanel(p)
    for (const label of ['源端定义（只读', '采用建议 DDL', '系统目录列名参与业务关联，需人工适配']) assert.ok(html.includes(label), label)
    const text = html.replaceAll('&#39;', "'")
    assert.ok(text.includes(source))
    assert.ok(text.includes(suggested))
    p.useSuggested()
    assert.equal(p.draftUnits.value.length, 1)
    assert.equal(p.draftUnits.value[0].sql, suggested)
    assert.equal(p.draftUnits.value[0].original_sql, '')
    assert.deepEqual(calls, [], 'adoption changes only the local draft')
    assert.equal(failed.object.source_ddl, source)
    assert.equal(failed.object.suggested_ddl, suggested)
    assert.equal(failed.object.ddl, '')
    assert.equal(failed.object.units.length, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('unsupported index saves and executes manual target SQL in one action', async () => {
  const scope = Vue.effectScope()
  try {
    const calls = [], source = 'CREATE TABLE source_t(id INT, KEY ix ((source_expression)))'
    const failed = record({ kind: 'index', table: 'Orders', target_name: 'ix', ddl: '', units: [], source_ddl: source, original_error: 'unsupported expression' })
    const p = scope.run(() => panel({ jobID: 'job' }, {
      saveRepairDraft: async (...args) => { calls.push(['save', ...args]); return { data: { version: 2, object: { ...failed.object, units: args[2].units } } } },
      executeRepair: async (...args) => { calls.push(['execute', ...args]); return { data: { id: 'attempt', status: 'running' } } },
      getRepairAttempt: async () => ({ data: { id: 'attempt', status: 'running', units: [] } }),
    }))
    await tick(); p.openEditor(failed)
    assert.equal(p.draftUnits.value.length, 1)
    assert.equal(p.draftUnits.value[0].sql, '')
    assert.equal(p.draftUnits.value[0].original_sql, '')
    assert.equal(p.canExecute.value, false)
    assert.equal(p.editing.value.object.source_ddl, source)
    const sql = 'CREATE INDEX ix ON public.Orders ((lower(name)))'
    p.draftUnits.value[0].sql = sql
    await p.prepareExecute()
    assert.equal(calls.length, 2)
    assert.equal(p.executionSnapshot.value[0].sql, sql)
    await p.confirmExecute()
    assert.equal(calls[1][0], 'execute')
    assert.equal(calls[1][3].version, 2)
    p.openEditor({ version: 2, object: { ...failed.object, units: [{ ...p.executionSnapshot.value[0], status: 'pending' }] } })
    assert.equal(p.draftUnits.value.length, 1)
    assert.equal(p.draftUnits.value[0].sql, sql)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('diagnostics, data failures and indexes without table identity cannot submit DDL', async () => {
  const scope = Vue.effectScope()
  try {
    let saved = 0
    const p = scope.run(() => panel({ jobID: 'job' }, { saveRepairDraft: async () => { saved++; throw new Error('unexpected save') } }))
    await tick()
    for (const object of [record({ diagnostic_only: true }), record({ kind: 'data' }), record({ kind: 'index', ddl: '', units: [] })]) {
      assert.equal(utils.canEditRepairDDL(object.object), false)
      p.openEditor(object); p.addUnit()
      assert.equal(p.canExecute.value, false)
      assert.equal(await p.saveDraft(), false)
      await p.prepareExecute()
    }
    assert.equal(saved, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('successful manual repairs are counted and never reselect their SQL', async () => {
  const scope = Vue.effectScope()
  try {
    const object = record({ kind: 'index', table: 'Orders', status: 'succeeded', original_status: 'failed', units: [unit('ix', 'succeeded', { original_sql: '', sql: 'CREATE INDEX ix ON Orders ((id+1))' })] })
    const p = scope.run(() => panel({ jobID: 'job' }, { listRepairs: async () => ({ data: { objects: [object], binding: { configured: true } } }) }))
    await tick(); p.openEditor(object)
    assert.equal(p.stats.value.repaired, 1)
    assert.equal(p.stats.value.pending, 0)
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.draftUnits.value[0].selected, false)
    assert.equal(p.canExecute.value, false)
    const history = utils.formatRepairHistory([object], [{ id: 'a', object_id: 'obj', kind: 'ddl', created_at: 'now', status: 'succeeded', units: object.object.units, verification: { status: 'unknown', message: 'check expression manually' } }]).join('\n')
    assert.ok(history.includes('执行成功'))
    assert.ok(history.includes('历史核验（旧版本'))
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('restoring original SQL preserves successful and manually added steps', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.openEditor(record({ units: [unit('done', 'succeeded', { sql: 'committed edited SQL', original_sql: 'old failing SQL' }), unit('edit', 'failed', { sql: 'edited', original_sql: 'original' })] }))
    p.addUnit(); p.draftUnits.value[2].sql = 'manual SQL'
    p.restoreOriginal()
    assert.equal(p.draftUnits.value[0].sql, 'committed edited SQL')
    assert.equal(p.draftUnits.value[0].selected, false)
    assert.equal(p.draftUnits.value[1].sql, 'original')
    assert.equal(p.draftUnits.value[2].sql, 'manual SQL')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('reopening repair drafts never selects committed or destructive steps and preserves program bodies', () => {
  const body = "BEGIN\n x := 'a;b';\n NULL;\nEND;"
  const cloned = utils.cloneRepairUnits([unit('done', 'succeeded'), unit('drop', 'failed', { destructive: true }), unit('procedure', 'failed', { sql: body })])
  assert.deepEqual(Array.from(cloned, item => item.selected), [false, false, true])
  assert.equal(cloned[2].sql, body)
  assert.equal(utils.mappingError({ a: 'id', b: 'id' }), '多个源列不能映射到同一个目标列')
  assert.equal(utils.mappingError({ a: '' }), '每个源列都需要指定目标列')
})

test('switching job drops old list, history and editor responses', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'old' }), lists = [], histories = []
    const p = scope.run(() => panel(props, {
      listRepairs: id => new Promise(resolve => lists.push({ id, resolve })),
      listRepairAttempts: id => new Promise(resolve => histories.push({ id, resolve })),
    }))
    const history = p.refreshHistory()
    props.jobID = 'new'; await tick()
    histories[2].resolve({ data: { items: [] } })
    histories[0].resolve({ data: { items: [] } })
    lists[1].resolve({ data: { objects: [record({ name: 'new' })], binding: { configured: true } } }); await tick()
    lists[0].resolve({ data: { objects: [record({ name: 'old' })], binding: { configured: true } } })
    histories[1].resolve({ data: { items: [{ id: 'old-attempt' }] } }); await history; await tick()
    assert.equal(p.records.value[0].object.name, 'new')
    assert.equal(p.attempts.value.length, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('one action saves a versioned complete-unit snapshot before execution', async () => {
  const scope = Vue.effectScope()
  try {
    const calls = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      saveRepairDraft: async (...args) => { calls.push(['save', ...args]); return { data: { version: 2, object: { ...record().object, units: args[2].units } } } },
      executeRepair: async (...args) => { calls.push(['execute', ...args]); return { data: { id: 'attempt', status: 'running' } } },
      getRepairAttempt: async () => ({ data: { id: 'attempt', status: 'running', units: [] } }),
    }))
    await tick()
    p.openEditor(record({ units: [unit('done', 'succeeded'), unit('drop', 'failed', { destructive: true }), unit('procedure', 'failed', { sql: 'BEGIN NULL; END;' })] }))
    await p.prepareExecute()
    assert.equal(calls.length, 2)
    assert.equal(p.executionSnapshot.value.length, 1)
    assert.equal(p.executionSnapshot.value[0].sql, 'BEGIN NULL; END;')
    await p.confirmExecute()
    assert.equal(calls[1][0], 'execute')
    assert.equal(calls[1][3].version, 2)
    assert.equal(calls[1][3].confirmed, true)
    assert.equal(calls[1][3].request_id, 'uuid-1')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('stale recovery previews cannot authorize changed mappings', async () => {
  const scope = Vue.effectScope()
  try {
    let resolvePreview
    const p = scope.run(() => panel({ jobID: 'job' }, { previewRecovery: () => new Promise(resolve => { resolvePreview = resolve }) }))
    await tick()
    p.openEditor(record())
    p.openRecovery(record())
    p.recoveryForm.mapping = { id: 'renamed' }
    p.invalidatePreview()
    resolvePreview({ data: { token: 'stale', preview: { column_mapping: { id: 'id' } } } }); await tick()
    assert.equal(p.recoveryPlan.value, null)
    assert.equal(p.canRecover.value, false)
    assert.equal(p.recoveryForm.mapping.id, 'renamed')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('recovery bulk controls select across pages and omit ineligible IDs from the preview', async () => {
  const scope = Vue.effectScope()
  try {
    const mapping = Object.fromEntries(Array.from({ length: 50 }, (_, i) => ['source' + i, 'target' + i]))
    const table = record({ status: 'succeeded', column_mapping: mapping })
    const related = Array.from({ length: 36 }, (_, i) => record({
      id: 'item' + i, kind: i < 12 ? 'index' : 'comment', name: 'item' + i, target_name: 'item' + i, table: 'Orders',
      status: i === 0 ? 'unknown' : 'blocked', units: [unit('ddl', i === 1 ? 'running' : 'pending')],
    }))
    const requests = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => ({ data: { objects: [table, ...related], binding: { configured: true } } }),
      previewRecovery: async (_job, _id, req) => {
        requests.push(req)
        return { data: { token: 'preview', preview: { column_mapping: mapping, related: related.filter(row => req.related_object_ids.includes(row.object.id)).map(row => row.object) } } }
      },
    }))
    await tick(); p.openRecovery(table); await flush()
    assert.deepEqual([...requests[0].related_object_ids], [])
    let controls
    const render = () => renderPanel({ ...p, inspectRecovery: tree => {
      controls = {
        bulk: findNodes(tree, node => node.props?.class === 'bulk-actions')[0].children,
        indexes: findNodes(tree, node => node.key === '索引')[0],
      }
    } })
    assert.match(await render(), /已选 0 \/ 可选 34/)
    controls.bulk[0].props.onClick()
    assert.equal(p.recoveryPlan.value, null)
    let html = await render()
    assert.match(html, /已选 34 \/ 可选 34/)
    assert.match(html, /不可选 · 执行单元执行中/)
    assert.equal(html.match(/class="mapping-row"/g)?.length, 10)
    assert.equal(html.match(/class="choice-row"/g)?.length, 10)
    controls.indexes.props.onChange(false)
    assert.match(await render(), /已选 24 \/ 可选 34/)
    assert.equal(requests.length, 1, 'selection edits do not send preview requests')
    await p.loadPreview()
    assert.deepEqual([...requests[1].related_object_ids], related.slice(12).map(({ object }) => object.id))
    html = await render()
    assert.equal(html.match(/class="ddl-row"/g)?.length, 10)
    controls.bulk[1].props.onClick()
    assert.match(await render(), /已选 0 \/ 可选 34/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('recovery guides the operator to the offending field and submits the reviewed preview only once', async () => {
  const scope = Vue.effectScope()
  try {
    const requests = []
    let accept
    const p = scope.run(() => panel({ jobID: 'job' }, {
      startRecovery: (_job, _id, request) => { requests.push(request); return new Promise(resolve => { accept = resolve }) },
      getRepairAttempt: async () => ({ data: { id: 'attempt', kind: 'recovery', status: 'running', units: [] } }),
    }))
    await tick()
    p.recoveryObject.value = record()
    const related = Array.from({ length: 23 }, (_, i) => record({ target_name: 'item' + i, requires_review: i === 22 }).object)
    p.recoveryPlan.value = { token: 'reviewed', preview: { data_required: true, target_rows: 1, qualified_target: 'public.Orders', related } }
    p.recoveryForm.mapping = { a: 'id', b: 'id' }
    assert.equal(p.recoveryIssue.value.index, 1)
    assert.match(p.recoveryIssue.value.message, /a 和 b 都映射到了 id/)
    p.recoveryForm.mapping.b = ' '
    assert.match(p.recoveryIssue.value.message, /请为源列 b 指定目标列/)
    p.recoveryForm.mapping.b = 'name'
    assert.equal(p.recoveryIssue.value.field, 'reviewDDL')
    assert.equal(p.recoveryIssue.value.index, 22)
    p.recoveryPlan.value.preview.related[22].requires_review = false
    for (const [field, value] of Object.entries({ truncate: true, confirmation: 'public.Orders', sourceQuiesced: true, targetQuiesced: true, reviewed: true })) {
      assert.equal(p.recoveryIssue.value.field, field)
      await p.confirmRecovery()
      assert.equal(requests.length, 0)
      p.recoveryForm[field] = value
    }
    const pending = p.confirmRecovery()
    assert.equal(p.submitting.value, true)
    await p.confirmRecovery()
    assert.equal(requests.length, 1)
    assert.equal(requests[0].token, 'reviewed')
    accept({ data: { id: 'attempt', kind: 'recovery', status: 'running', units: [] } })
    await pending
    assert.equal(p.submitting.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('nonempty target requires exact table confirmation and both stop-write confirmations', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.recoveryPlan.value = { token: 'preview', preview: { data_required: true, target_rows: 4, qualified_target: 'public.Orders' } }
    p.recoveryForm.sourceQuiesced = true; p.recoveryForm.targetQuiesced = true; p.recoveryForm.reviewed = true
    assert.equal(p.canRecover.value, false)
    p.recoveryForm.truncate = true; p.recoveryForm.confirmation = 'Orders'
    assert.equal(p.canRecover.value, false)
    p.recoveryForm.confirmation = 'public.Orders'
    assert.equal(p.canRecover.value, true)
    p.recoveryForm.targetQuiesced = false
    assert.equal(p.canRecover.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('report history includes original errors, drafts and immutable submitted SQL', () => {
  const object = record({ error: 'original failure', ddl: 'old DDL', units: [unit('new', 'pending', { sql: 'draft DDL' })] })
  const lines = utils.formatRepairHistory([object], [{ id: 'attempt', object_id: 'obj', created_at: 'today', kind: 'ddl', status: 'failed', units: [unit('new', 'failed', { sql: 'submitted DDL', error: 'database failure' })] }]).join('\n')
  for (const expected of ['original failure', 'old DDL', 'draft DDL', 'submitted DDL', 'database failure']) assert.ok(lines.includes(expected))
})

test('typing while a save is pending preserves newer edits and does not authorize the old snapshot', async () => {
  const scope = Vue.effectScope()
  try {
    let finishSave
    const p = scope.run(() => panel({ jobID: 'job' }, { saveRepairDraft: () => new Promise(resolve => { finishSave = resolve }) }))
    await tick(); p.openEditor(record())
    const pending = p.prepareExecute()
    p.draftUnits.value[0].sql = 'CREATE TABLE newer (id BIGINT)'
    finishSave({ data: { version: 2, object: record().object } })
    await pending
    assert.equal(p.editing.value.version, 2)
    assert.equal(p.draftUnits.value[0].sql, 'CREATE TABLE newer (id BIGINT)')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('recovery cannot execute regenerated related candidates before their explicit review', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.recoveryPlan.value = { token: 'preview', preview: { data_required: false, target_rows: 20, related: [{ id: 'pk', requires_review: true }] } }
    p.recoveryForm.sourceQuiesced = true; p.recoveryForm.targetQuiesced = true; p.recoveryForm.reviewed = true
    assert.equal(p.canRecover.value, false)
    p.recoveryPlan.value.preview.related[0].requires_review = false
    assert.equal(p.canRecover.value, true)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('table DDL and renamed source-column mapping are saved together before execution', async () => {
  const scope = Vue.effectScope()
  try {
    let submitted
    const original = record({ source_columns: [{ Name: 'ROWID' }], column_mapping: { ROWID: 'ROW_ID' } })
    const p = scope.run(() => panel({ jobID: 'job' }, { saveRepairDraft: async (_job, _object, request) => {
      submitted = JSON.parse(JSON.stringify(request))
      return { data: { version: 2, object: { ...original.object, units: request.units, column_mapping: request.column_mapping } } }
    } }))
    await tick(); p.openEditor(original)
    p.draftUnits.value[0].sql = 'CREATE TABLE Orders (renamed_id INT)'
    p.mappingForm.values.ROWID = 'renamed_id'
    await p.prepareExecute()
    assert.equal(submitted.column_mapping.ROWID, 'renamed_id')
    assert.equal(submitted.units[0].sql, 'CREATE TABLE Orders (renamed_id INT)')
    p.mappingForm.values.ROWID = 'another_name'
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('mapping-only save on a completed table keeps every successful SQL unit unselected', async () => {
  const scope = Vue.effectScope()
  try {
    let submitted
    const original = record({ status: 'succeeded', units: [unit('create', 'succeeded')], column_mapping: { id: 'id' } })
    const p = scope.run(() => panel({ jobID: 'job' }, { saveRepairDraft: async (_job, _object, request) => {
      submitted = JSON.parse(JSON.stringify(request))
      return { data: { version: 2, object: { ...original.object, units: request.units, column_mapping: request.column_mapping } } }
    } }))
    await tick(); p.openEditor(original)
    p.mappingForm.values.id = 'renamed_id'
    await p.saveDraft()
    assert.equal(submitted.units[0].selected, false)
    assert.equal(submitted.units[0].sql, 'CREATE create')
    assert.equal(p.editing.value.object.status, 'succeeded')
    assert.equal(p.editing.value.object.column_mapping.id, 'renamed_id')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('legacy tasks require explicit content selection and support manual source-column mappings', async () => {
  const scope = Vue.effectScope()
  try {
    let calls = 0
    const p = scope.run(() => panel({ jobID: 'job' }, { bindRepairConnections: async () => { calls++; return { data: {} } } }))
    await tick(); p.binding.value = { configured: false, legacy: true, dst_conn_id: 1 }
    await p.openBinding()
    assert.equal(p.bindingForm.config.Content, '')
    await p.saveBinding()
    assert.equal(calls, 0)
    p.bindingForm.config.Content = 'schema_only'
    await p.saveBinding()
    assert.equal(calls, 1)
    p.openEditor(record({ legacy: true, source_columns: undefined, columns: undefined }))
    p.mappingForm.source = 'ROWID'; p.mappingForm.target = 'ROW_ID'
    p.addColumnMapping()
    assert.equal(p.mappingForm.values.ROWID, 'ROW_ID')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('schema-only recovery never submits stale truncate consent', async () => {
  const scope = Vue.effectScope()
  try {
    let submitted
    const p = scope.run(() => panel({ jobID: 'job' }, {
      startRecovery: async (_job, _object, request) => { submitted = request; return { data: { id: 'recovery', status: 'running' } } },
      getRepairAttempt: async () => ({ data: { id: 'recovery', status: 'running', units: [] } }),
    }))
    await tick()
    p.recoveryObject.value = record({ status: 'succeeded', data_status: 'not_required' })
    p.recoveryPlan.value = { token: 'preview', preview: { data_required: false, target_rows: 20, related: [] } }
    p.recoveryForm.sourceQuiesced = true; p.recoveryForm.targetQuiesced = true; p.recoveryForm.reviewed = true
    p.recoveryForm.truncate = true; p.recoveryForm.confirmation = 'public.Orders'
    await p.confirmRecovery()
    assert.equal(submitted.truncate, false)
    assert.equal(submitted.confirmation_text, undefined)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('pending related objects can be reviewed one at a time and return to a usable recovery preview', async () => {
  const scope = Vue.effectScope()
  try {
    const table = record({ status: 'succeeded' })
    let index = { version: 1, object: { ...record().object, id: 'index', kind: 'index', table: 'Orders', name: 'ix_id', target_name: 'ix_id', requires_review: true } }
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => ({ data: { objects: [table, index], binding: { configured: true } } }),
      previewRecovery: async (_job, _object, request) => ({ data: { token: 'preview', preview: { data_required: false, target_rows: 1, column_mapping: {}, related: request.related_object_ids.includes('index') ? [index.object] : [] } } }),
      saveRepairDraft: async (_job, _object, request) => {
        index = { version: 2, object: { ...index.object, units: request.units, requires_review: !request.reviewed } }
        return { data: index }
      },
    }))
    await tick(); p.openRecovery(table); await tick(); await tick()
    assert.equal(p.recoveryForm.related.index, false)
    p.recoveryForm.related.index = true; p.invalidatePreview(); await p.loadPreview()
    p.recoveryForm.sourceQuiesced = true; p.recoveryForm.targetQuiesced = true; p.recoveryForm.reviewed = true
    assert.equal(p.canRecover.value, false)
    p.reviewRelated('index')
    assert.equal(p.editorVisible.value, true)
    assert.equal(p.editing.value.object.id, 'index')
    await p.saveDraft(); p.closeEditor(); await tick(); await tick()
    assert.equal(p.recoveryVisible.value, true)
    assert.equal(p.recoveryPlan.value.preview.related[0].requires_review, false)
    p.recoveryForm.reviewed = true
    assert.equal(p.canRecover.value, true)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('legacy PostgreSQL schema snapshot is not reused as the source database', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.job.value = { src_db_type: 'postgres', src_conn: { database: 'old_schema' } }
    p.binding.value = { configured: false, legacy: true }
    await p.openBinding()
    assert.equal(p.bindingForm.source_database, '')
    assert.equal(p.bindingForm.source_schema, '')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('legacy Dameng binding keeps the connection database separate from the owner snapshot', async t => {
  for (const [name, connections, expectedDatabase] of [
    ['empty connection database', [{ id: 1, db_type: 'dameng', database: '' }], ''],
    ['missing saved source connection', [], ''],
    ['configured connection database', [{ id: 1, db_type: 'dameng', database: 'connection_default' }], 'connection_default'],
  ]) await t.test(name, async () => {
    const scope = Vue.effectScope()
    try {
      let submitted
      const p = scope.run(() => panel({ jobID: 'job' }, {
        listConnections: async () => ({ data: connections }),
        bindRepairConnections: async (_job, request) => { submitted = JSON.parse(JSON.stringify(request)); return { data: {} } },
      })); await tick()
      p.job.value = { src_db_type: 'dameng', source_schema: 'EPOINTWEBBUILDER5_3_942', src_conn: { database: 'EPOINTWEBBUILDER5_3_942' } }
      p.binding.value = { configured: false, legacy: true, src_conn_id: 1, dst_conn_id: 2 }
      await p.openBinding()
      assert.equal(p.bindingForm.source_database, expectedDatabase)
      assert.equal(p.bindingForm.source_schema, 'EPOINTWEBBUILDER5_3_942')
      p.bindingForm.config.Content = 'both'
      await p.saveBinding()
      assert.equal(submitted.source_database, expectedDatabase)
      assert.equal(submitted.source_schema, 'EPOINTWEBBUILDER5_3_942')
      p.lifecycle.unmount()
    } finally { scope.stop() }
  })
})

test('legacy database-source bindings still use their frozen database snapshot', async t => {
  for (const type of ['mysql', 'sqlserver', 'oracle']) await t.test(type, async () => {
    const scope = Vue.effectScope()
    try {
      const p = scope.run(() => panel({ jobID: 'job' })); await tick()
      p.job.value = { src_db_type: type, src_conn: { database: 'source_database' } }
      p.binding.value = { configured: false, legacy: true }
      await p.openBinding()
      assert.equal(p.bindingForm.source_database, 'source_database')
      p.lifecycle.unmount()
    } finally { scope.stop() }
  })
})

test('binding identity errors display backend detail and keep the binding dialog open', async () => {
  const scope = Vue.effectScope()
  try {
    const message = '源连接与原任务不匹配：主机（原任务 "db-a"，所选 "db-b"）、账号（原任务 "sysdba"，所选 "other"）'
    let calls = 0
    const p = scope.run(() => panel({ jobID: 'job' }, { bindRepairConnections: async () => { calls++; throw { response: { data: { error: message } } } } })); await tick()
    p.binding.value = { configured: true, legacy: false, src_conn_id: 1, dst_conn_id: 2 }
    await p.openBinding()
    await p.saveBinding()
    assert.equal(calls, 1)
    assert.equal(p.error.value, message)
    assert.deepEqual(p.messages, [message])
    assert.equal(p.bindingVisible.value, true)
    assert.equal(p.saving.value, false)
    assert.equal(p.recoveryPlan.value, null)
    assert.ok((await renderPanel(p)).includes('源连接与原任务不匹配：主机'))
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('recovery identity errors display backend detail without enabling execution', async () => {
  const scope = Vue.effectScope()
  try {
    const message = '目标连接与原任务不匹配：数据库（原任务 "prod"，所选 "archive"）'
    let starts = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      previewRecovery: async () => { throw { response: { data: { error: message } } } },
      startRecovery: async () => { starts++; assert.fail('failed preview cannot submit recovery') },
    })); await tick()
    p.openRecovery(record())
    await flush()
    assert.equal(p.error.value, message)
    assert.deepEqual(p.messages, [message])
    assert.equal(p.recoveryVisible.value, true)
    assert.equal(p.previewing.value, false)
    assert.equal(p.recoveryPlan.value, null)
    p.recoveryForm.sourceQuiesced = true; p.recoveryForm.targetQuiesced = true; p.recoveryForm.reviewed = true
    assert.equal(p.canRecover.value, false)
    await p.confirmRecovery()
    assert.equal(starts, 0)
    assert.ok((await renderPanel(p)).includes('目标连接与原任务不匹配：数据库'))
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('unknown execution results are unresolved and cannot be counted as success', () => {
  assert.equal(utils.repairStatus('unknown'), '执行结果未知')
  assert.equal(utils.repairStatus('unverified'), '执行结果未知')
  assert.equal(utils.unitCommitted('unknown'), false)
  assert.equal(utils.unitCommitted('unverified'), false)
})

test('export distinguishes immutable original error from the latest repair failure', () => {
  const lines = utils.formatRepairHistory([record({ original_error: 'original create failed', error: 'dependency failed' })], []).join('\n')
  assert.match(lines, /原始错误：original create failed/)
  assert.match(lines, /当前错误：dependency failed/)
  assert.doesNotMatch(lines, /原始错误：dependency failed/)
  const pending = utils.formatRepairHistory([record({ original_status: 'pending', original_error: '', error: 'later failure' })], []).join('\n')
  assert.doesNotMatch(pending, /原始错误：later failure/)
  assert.match(pending, /当前错误：later failure/)
})


test('manual expression-index execution immediately completes the repair without verification', async () => {
  const scope = Vue.effectScope()
  try {
    const original = record({ kind: 'index', table: 'Orders', target_name: 'ix_expr', original_status: 'failed', original_error: 'unsupported expression', units: [], ddl: '' })
    let saved = original
    const calls = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => ({ data: { objects: [saved], binding: { configured: true } } }),
      saveRepairDraft: async (_job, _object, body) => { saved = { version: 2, object: { ...original.object, status: 'draft', units: body.units } }; return { data: saved } },
      executeRepair: async (...args) => {
        calls.push(args)
        saved = { version: 3, object: { ...saved.object, status: 'succeeded', units: saved.object.units.map(unit => ({ ...unit, status: 'succeeded', selected: false })) } }
        return { data: { id: 'ddl-attempt', object_id: 'obj', kind: 'ddl', status: 'succeeded', units: saved.object.units } }
      },
      getRepairAttempt: async () => ({ data: { id: 'ddl-attempt', object_id: 'obj', kind: 'ddl', status: 'succeeded', units: saved.object.units } }),
    }))
    await tick(); p.selectRepairFilter('pending'); p.openEditor(original)
    p.draftUnits.value[0].sql = 'CREATE UNIQUE INDEX ix_expr ON public.Orders ((id+1))'
    await p.prepareExecute(); await p.confirmExecute()
    await tick()
    assert.equal(calls.length, 1)
    assert.equal(p.filter.value, 'pending')
    assert.equal(p.stats.value.repaired, 1)
    assert.equal(p.stats.value.pending, 0)
    assert.equal(p.visibleRecords.value.length, 0)
    assert.equal(p.emitted.at(-1)[1].repaired, 1)
    assert.equal(p.emitted.at(-1)[1].attention, 0)
    await p.refresh()
    p.selectRepairFilter('repaired')
    assert.equal(p.visibleRecords.value.length, 1)
    const html = await renderPanel(p)
    assert.ok(html.includes('执行成功'))
    assert.ok(html.includes('编辑 DDL'))
    assert.ok(html.includes('历史'))
    for (const text of ['重新核验', '人工确认已核验', '已执行待核验', '当前对象核验']) assert.ok(!html.includes(text), text)
    p.openEditor(p.records.value[0])
    assert.equal(p.draftUnits.value[0].selected, false)
    assert.equal(p.canExecute.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('old verification metadata cannot change current execution success or its repair count', async () => {
  const scope = Vue.effectScope()
  try {
    const object = record({ status: 'succeeded', original_status: undefined, error: '', verification: { status: 'failed', message: 'old definition check failed' }, manual_verification: { confirmed_by: 7, evidence: 'old evidence' }, units: [unit('create', 'succeeded')] })
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [object]; p.filter.value = 'all'
    p.activeAttempt.value = { id: 'old', object_id: 'obj', kind: 'ddl', status: 'succeeded', verification: { status: 'unknown', message: 'old warning' } }
    assert.equal(p.stats.value.repaired, 1)
    const html = await renderPanel(p)
    assert.ok(html.includes('执行成功'))
    for (const text of ['old definition check failed', 'old evidence', 'old warning', '已执行待核验']) assert.ok(!html.includes(text), text)
    p.records.value = [record({ status: 'unknown', units: [unit('create', 'unknown')] })]
    assert.equal(p.stats.value.repaired, 0)
    assert.ok((await renderPanel(p)).includes('执行结果未知'))
    p.openEditor(p.records.value[0])
    assert.equal(p.canExecute.value, false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('legacy verification history remains explicitly historical in the drawer and export', async () => {
  const scope = Vue.effectScope()
  try {
    const object = record({ status: 'succeeded' })
    const attempts = [
      { id: 'ddl', kind: 'ddl', object_id: 'obj', status: 'succeeded', units: [], created_at: 'execution-time', verification: { status: 'unknown', message: 'execution-time limitation' } },
      { id: 'auto', kind: 'verification', object_id: 'obj', status: 'unknown', units: [], created_at: 'check-time', verification: { status: 'unknown', message: 'old check' } },
      { id: 'manual', kind: 'manual_verification', object_id: 'obj', owner_id: 7, status: 'succeeded', units: [unit('create', 'succeeded')], created_at: 'manual-time', finished_at: 'confirmed-time', verification: { status: 'succeeded', message: 'old evidence' } },
    ]
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.records.value = [object]; p.attempts.value = attempts; p.historyVisible.value = true
    const html = await renderPanel(p)
    const exported = utils.formatRepairHistory([object], attempts).join('\n')
    for (const text of ['历史自动核验（旧版本）', '历史人工核验（旧版本）', '历史核验（旧版本', '用户 #7', 'confirmed-time', 'old evidence', 'execution-time limitation']) {
      assert.ok(html.includes(text), text)
      assert.ok(exported.includes(text), text)
    }
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('MySQL PG triggers retry both original units read-only without saving a draft', async () => {
  const scope = Vue.effectScope()
  try {
    let saves = 0
    const p = scope.run(() => panel({ jobID: 'job' }, { saveRepairDraft: async () => { saves++; throw new Error('trigger must stay read-only') } }))
    await tick()
    const trigger = record({ kind: 'trigger', table: 'Orders', mysql_pg_trigger: {}, units: [unit('function', 'failed'), unit('trigger', 'rolled_back')] })
    p.records.value = [trigger]
    p.openEditor(trigger)
    assert.equal(utils.canEditRepairDDL(trigger.object), false)
    assert.equal(utils.canRetryMySQLPGTrigger(trigger.object), true)
    assert.equal(p.canExecute.value, true)
    await p.prepareExecute()
    assert.equal(saves, 0)
    assert.equal(p.executionSnapshot.value.length, 2)
    assert.deepEqual([...p.executionSnapshot.value.map(item => item.sql)], ['CREATE function', 'CREATE trigger'])
    const editors = []
    const html = await renderPanel(p, undefined, editor => editors.push(editor))
    assert.match(html, /触发器 SQL 为只读/)
    assert.equal(editors.length, 0)
    for (const state of ['unknown', 'running', 'succeeded']) {
      trigger.object.units[0].status = state
      assert.equal(utils.canRetryMySQLPGTrigger(trigger.object), false)
    }
    trigger.object.units[0].status = 'failed'
    trigger.object.units[0].sql += ' -- edited'
    assert.equal(utils.canRetryMySQLPGTrigger(trigger.object), false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})


test('MySQL Dameng trigger retry is one immutable read-only unit and reconciles unknown results', async () => {
  const scope = Vue.effectScope()
  try {
    let saves = 0
    const p = scope.run(() => panel({ jobID: 'job' }, { saveRepairDraft: async () => { saves++; throw new Error('DM trigger must stay read-only') } }))
    await tick()
    const trigger = record({ kind: 'trigger', table: 'ORDERS', mysql_dameng_trigger: {}, units: [unit('dm-trigger', 'failed')] })
    p.records.value = [trigger]
    p.openEditor(trigger)
    assert.equal(utils.canEditRepairDDL(trigger.object), false)
    assert.equal(utils.canRetryMySQLDamengTrigger(trigger.object), true)
    assert.equal(p.canExecute.value, true)
    await p.prepareExecute()
    assert.equal(saves, 0)
    assert.equal(p.executionSnapshot.value.length, 1)
    trigger.object.status = 'unknown'
    trigger.object.units[0].status = 'unknown'
    p.openEditor(trigger)
    assert.equal(utils.canRetryMySQLDamengTrigger(trigger.object), true)
    assert.equal(p.canExecute.value, true)
    await p.prepareExecute()
    const editors = []
    const html = await renderPanel(p, undefined, editor => editors.push(editor))
    assert.match(html, /达梦 DDL 可能自动提交/)
    assert.match(html, /重试先核对目标目录/)
    assert.match(html, /确认不存在才执行冻结的 CREATE/)
    assert.equal(editors.length, 0)
    trigger.object.units[0].sql += ' changed'
    assert.equal(utils.canRetryMySQLDamengTrigger(trigger.object), false)
    trigger.object.units[0].sql = trigger.object.units[0].original_sql
    trigger.object.units.push(unit('extra', 'failed'))
    assert.equal(utils.canRetryMySQLDamengTrigger(trigger.object), false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

const triggerSQL = 'CREATE OR REPLACE TRIGGER "Target"."trg" BEFORE DELETE ON "Target"."Orders" FOR EACH ROW BEGIN DELETE FROM "Target"."Audit" WHERE id = :OLD.id; END;'
const manualTriggerRecord = (extra = {}) => record({ kind: 'trigger', table: 'Orders', schema: 'Target', target_name: 'trg', ddl: triggerSQL, source_ddl: 'SOURCE TRIGGER REFERENCE', diagnostic_only: true, requires_review: true, manual_trigger_editable: true, units: [unit('create-trigger', 'failed', { sql: triggerSQL, original_sql: triggerSQL })], ...extra })

const pgFunctionSQL = `CREATE FUNCTION "Target".helper() RETURNS trigger AS $body$
DECLARE n integer := 1;
BEGIN
  NEW.id := NEW.id + n; RETURN NEW;
END;
$body$ LANGUAGE plpgsql;`
const pgTriggerSQL = 'CREATE TRIGGER trg BEFORE INSERT ON "Target"."Orders" FOR EACH ROW EXECUTE PROCEDURE "Target".helper();'
const pgTriggerRecord = (extra = {}) => manualTriggerRecord({ ddl: '', error: '语句 declare 需要人工适配', original_error: '语句 declare 需要人工适配', source_name: 'trg', source_table: 'Orders', units: [], ...extra })
const pgJob = async id => ({ data: { job_id: id, status: 'failed', src_db_type: 'mysql', dst_db_type: 'vastbase' } })
const pgTriggerUnits = [unit('function', 'rolled_back', { sql: pgFunctionSQL, original_sql: pgFunctionSQL }), unit('trigger', 'failed', { sql: pgTriggerSQL, original_sql: pgTriggerSQL })]

test('PG-family trigger repairs can submit one user-selected SQL step', async () => {
  const scope = Vue.effectScope()
  try {
    const original = pgTriggerRecord(), saves = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: pgJob,
      saveRepairDraft: async (_job, _id, data) => {
        saves.push(data)
        return { data: { version: 2, object: { ...original.object, manual_sql: true, units: data.units } } }
      },
    })); await tick()
    p.openEditor(original)
    p.toggleReference('source')
    const html = await renderPanel(p)
    for (const label of ['SOURCE TRIGGER REFERENCE', '语句 declare 需要人工适配', '重新生成触发器方案', '添加执行单元']) assert.ok(html.includes(label))
    assert.equal(p.canExecute.value, false)
    p.draftUnits.value[0].sql = pgFunctionSQL
    assert.equal(p.canExecute.value, true)
    await p.prepareExecute()
    assert.equal(saves[0].mode, 'manual_sql')
    assert.deepEqual([...p.executionSnapshot.value.map(item => item.sql)], [pgFunctionSQL])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('PG generated statements are prefilled verbatim and can still be retried without saving', async () => {
  const scope = Vue.effectScope()
  try {
    const requests = []
    const saved = pgTriggerRecord({ mysql_pg_trigger: {}, diagnostic_only: false, ddl: pgFunctionSQL + '\n' + pgTriggerSQL, units: pgTriggerUnits })
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: pgJob,
      saveRepairDraft: async () => assert.fail('original retry must not switch to a manual plan'),
      executeRepair: async (_job, _id, request) => { requests.push(request); throw new Error('connection lost') },
    })); await tick(); p.openEditor(saved)
    assert.deepEqual([...p.draftUnits.value.map(item => item.sql)], [pgFunctionSQL, pgTriggerSQL])
    assert.equal(p.canRetryOriginalPGTrigger.value, true)
    p.draftUnits.value[0].sql += '\n-- edited'
    assert.equal(p.canRetryOriginalPGTrigger.value, false)
    await p.prepareExecute(true)
    assert.equal(requests.length, 0)
    p.restoreOriginal()
    await p.prepareExecute(true); await p.prepareExecute(true)
    assert.equal(requests.length, 2)
    assert.equal(requests[0].version, saved.version)
    assert.equal(requests[0].request_id, requests[1].request_id)
    assert.deepEqual([...p.executionSnapshot.value.map(item => item.sql)], [pgFunctionSQL, pgTriggerSQL])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('PG manual pair can be reopened, edited after a step error, and submitted again', async () => {
  const scope = Vue.effectScope()
  try {
    const calls = []
    const failure = 'column missing does not exist'
    let saved = pgTriggerRecord(), submissions = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      getDataMigrationJob: pgJob,
      listRepairs: async () => repairList([saved]),
      saveRepairDraft: async (_job, _id, draft) => {
        calls.push(['save', draft.version, draft.mode, ...draft.units.map(item => item.sql)])
        saved = { version: saved.version + 1, object: { ...saved.object, status: 'draft', diagnostic_only: false, manual_sql: true, units: draft.units.map(item => ({ ...item, status: 'pending', error: '' })) } }
        return { data: saved }
      },
      executeRepair: async (_job, _id, request) => {
        calls.push(['execute', request.version, request.confirmed])
        const status = ++submissions === 1 ? 'failed' : 'succeeded'
        saved = { version: saved.version + 1, object: { ...saved.object, status, error: status === 'failed' ? failure : '', manual_trigger_editable: status === 'failed', units: saved.object.units.map((item, index) => ({ ...item, status: status === 'failed' && index === 0 ? 'rolled_back' : status, error: status === 'failed' && index === 1 ? failure : '' })) } }
        return { data: { id: `attempt-${submissions}`, object_id: 'obj', kind: 'ddl', status, units: saved.object.units } }
      },
      getRepairAttempt: async () => ({ data: { id: `attempt-${submissions}`, object_id: 'obj', kind: 'ddl', status: saved.object.status, units: saved.object.units } }),
    })); await tick(); p.openEditor(saved)
    p.draftUnits.value[0].sql = pgFunctionSQL
    p.addUnit()
    const broken = pgTriggerSQL.replace('BEFORE INSERT', 'BEFORE UPDATE OF missing')
    p.draftUnits.value[1].sql = broken
    assert.equal(await p.saveDraft(), true)
    p.closeEditor(); p.openEditor(saved)
    assert.deepEqual([...p.draftUnits.value.map(item => item.sql)], [pgFunctionSQL, broken])
    await p.prepareExecute()
    assert.equal(p.editorVisible.value, true)
    assert.equal(p.draftUnits.value[0].status, 'rolled_back')
    assert.equal(p.draftUnits.value[1].error, failure)
    assert.match(await renderPanel(p), /column missing does not exist/)
    p.draftUnits.value[1].sql = pgTriggerSQL
    await p.prepareExecute()
    assert.equal(p.editorVisible.value, false)
    assert.deepEqual(calls.map(call => [...call]), [
      ['save', 1, 'manual_sql', pgFunctionSQL, broken],
      ['save', 2, 'manual_sql', pgFunctionSQL, broken],
      ['execute', 3, true],
      ['save', 4, 'manual_sql', pgFunctionSQL, pgTriggerSQL],
      ['execute', 5, true],
    ])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('PG manual pair stays out of batch and table recovery, and unknown results stay read-only', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' }, { getDataMigrationJob: pgJob })); await tick()
    const pair = pgTriggerRecord({ diagnostic_only: false, status: 'draft', manual_trigger: { function_sql: pgFunctionSQL, sql: pgTriggerSQL, revision: 1 }, units: pgTriggerUnits })
    p.records.value = [pair]
    p.recoveryObject.value = record({ id: 'orders' })
    assert.deepEqual([...p.relatedCandidates.value], [])
    assert.match(p.batchIneligibleReason(pair.object), /对象修复弹窗/)
    p.openEditor({ ...pair, object: { ...pair.object, status: 'unknown', manual_trigger_editable: false } })
    assert.equal(p.canExecute.value, false)
    const editors = []
    const html = await renderPanel(p, undefined, editor => editors.push(editor))
    assert.equal(editors.length, 0)
    assert.match(html, /请在目标数据库检查实际执行结果/)
    assert.doesNotMatch(html, /核对并重试|保存并执行/)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('Dameng trigger drafts expose their existing units without changing SQL or replaying successful steps', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.job.value.dst_db_type = 'dameng'
    for (const extra of [{}, { mysql_dameng_trigger: {} }, { native: { schema: 'Target', name: 'trg', units: [{ sql: triggerSQL }, { sql: 'ALTER TRIGGER "Target"."trg" COMPILE' }] }, units: [unit('create-trigger', 'succeeded', { sql: triggerSQL, original_sql: triggerSQL }), unit('compile-trigger', 'failed', { sql: 'ALTER TRIGGER "Target"."trg" COMPILE' })] }, { manual_trigger: { sql: triggerSQL, revision: 2 } }]) {
      const original = manualTriggerRecord(extra)
      p.openEditor(original)
      assert.equal(utils.canEditRepairDDL(original.object), true)
      assert.equal(p.draftUnits.value.length, original.object.units.length)
      assert.equal(p.draftUnits.value[0].sql, triggerSQL)
      assert.equal(p.draftUnits.value[0].selected, !extra.native)
      assert.equal(p.draftUnits.value[0].destructive, false)
      assert.equal(p.editing.value.object.source_ddl, 'SOURCE TRIGGER REFERENCE')
      assert.equal(p.editing.value.object.ddl, triggerSQL)
      const html = await renderPanel(p)
      assert.ok(html.includes('保存并执行'))
      assert.ok(!html.includes('确认执行 DDL'))
      assert.ok(!html.includes('我已核对完整执行单元'))
      assert.ok(html.includes('添加执行单元'))
    }
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('source-only trigger opens an empty draft and capability false keeps triggers read-only', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.job.value.dst_db_type = 'dameng'
    p.openEditor(manualTriggerRecord({ ddl: '', units: [] }))
    assert.equal(p.draftUnits.value.length, 1)
    assert.equal(p.draftUnits.value[0].sql, '')
    assert.equal(p.canExecute.value, false)
    for (const extra of [{ manual_trigger_editable: false }, { manual_trigger_editable: undefined }, { table: '' }]) assert.equal(utils.canEditRepairDDL(manualTriggerRecord(extra).object), false)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('manual trigger saves its single SQL with explicit mode then executes directly and keeps failure editable', async () => {
  const scope = Vue.effectScope()
  try {
    const calls = []
    let saved = manualTriggerRecord()
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => ({ data: { objects: [saved], binding: { configured: true } } }),
      saveRepairDraft: async (_job, _id, draft) => {
        calls.push(['save', JSON.parse(JSON.stringify(draft))])
        saved = { version: saved.version + 1, object: { ...saved.object, diagnostic_only: false, status: 'draft', manual_trigger: { sql: draft.units[0].sql, revision: 1 }, units: draft.units } }
        return { data: saved }
      },
      executeRepair: async (_job, _id, request) => { calls.push(['execute', request]); saved.object.status = 'failed'; saved.object.error = 'line 5 syntax error'; return { data: { id: 'attempt', object_id: 'obj', status: 'failed' } } },
      getRepairAttempt: async () => ({ data: { id: 'attempt', object_id: 'obj', status: 'failed', units: [], error: 'line 5 syntax error' } }),
    })); await tick()
    p.job.value.dst_db_type = 'dameng'; p.openEditor(saved)
    await p.prepareExecute()
    assert.deepEqual(calls.map(call => call[0]), ['save', 'execute'])
    assert.equal(calls[0][1].mode, 'manual_sql')
    assert.equal(calls[0][1].reviewed, true)
    assert.equal(calls[0][1].units.length, 1)
    assert.equal(calls[1][1].version, 2)
    assert.equal(calls[1][1].confirmed, true)
    assert.equal(p.editorVisible.value, true)
    assert.equal(p.editing.value.object.error, 'line 5 syntax error')
    assert.equal(p.draftUnits.value.length, 1)
    assert.equal(p.canExecute.value, true)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('single-object action locks save plus submit and reuses a request id after a network failure', async () => {
  const scope = Vue.effectScope()
  try {
    let finishSave, saves = 0
    const requests = []
    const p = scope.run(() => panel({ jobID: 'job' }, {
      saveRepairDraft: async (_job, _id, draft) => { saves++; return new Promise(resolve => { finishSave = () => resolve({ data: { version: 2, object: { ...record().object, units: draft.units } } }) }) },
      executeRepair: async (_job, _id, request) => { requests.push(request); throw new Error('connection lost') },
    })); await tick(); p.openEditor(record())
    const first = p.prepareExecute()
    assert.equal(p.submitting.value, true)
    await p.prepareExecute()
    assert.equal(saves, 1)
    finishSave(); await first
    assert.equal(p.submitting.value, false)
    assert.equal(p.editorVisible.value, true)
    assert.equal(requests.length, 1)
    await p.prepareExecute()
    assert.equal(saves, 1, 'same saved version is not saved again after an uncertain POST response')
    assert.equal(requests.length, 2)
    assert.equal(requests[1].request_id, requests[0].request_id)
    assert.equal(requests[1].version, requests[0].version)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('failed saving, edits during saving and switching objects prevent direct SQL submission', async () => {
  for (const scenario of ['failed', 'edited', 'switched']) {
    const scope = Vue.effectScope()
    try {
      let finishSave, executions = 0
      const p = scope.run(() => panel({ jobID: 'job' }, {
        saveRepairDraft: async (_job, _id, draft) => {
          if (scenario === 'failed') throw new Error('validation failed')
          return new Promise(resolve => { finishSave = () => resolve({ data: { version: 2, object: { ...record().object, units: draft.units } } }) })
        },
        executeRepair: async () => { executions++; assert.fail('stale or rejected draft must not execute') },
      })); await tick(); p.openEditor(record())
      const request = p.prepareExecute()
      if (scenario === 'edited') p.draftUnits.value[0].sql = 'CREATE TABLE Orders(id BIGINT)'
      if (scenario === 'switched') p.openEditor(record({ id: 'other', name: 'Other', target_name: 'Other' }))
      finishSave?.(); await request
      assert.equal(executions, 0, scenario)
      assert.equal(p.submitting.value, false, scenario)
      assert.equal(p.editorVisible.value, true, scenario)
      if (scenario === 'edited') assert.equal(p.draftUnits.value[0].sql, 'CREATE TABLE Orders(id BIGINT)')
      if (scenario === 'switched') assert.equal(p.editing.value.object.id, 'other')
      p.lifecycle.unmount()
    } finally { scope.stop() }
  }
})

test('unknown saved manual trigger stays read-only and reconciles frozen units without saving', async () => {
  const scope = Vue.effectScope()
  try {
    const requests = []
    const object = manualTriggerRecord({ manual_trigger_editable: false, diagnostic_only: false, status: 'unknown', manual_trigger: { sql: triggerSQL, revision: 1 }, units: [unit('create-trigger', 'unknown', { sql: triggerSQL, original_sql: triggerSQL, selected: false })] })
    const p = scope.run(() => panel({ jobID: 'job' }, {
      saveRepairDraft: async () => assert.fail('unknown manual SQL must stay frozen'),
      executeRepair: async (_job, _id, request) => { requests.push(request); throw new Error('connection lost') },
    })); await tick(); p.job.value.dst_db_type = 'dameng'; p.openEditor(object)
    assert.equal(utils.canEditRepairDDL(object.object), false)
    assert.equal(utils.canRetryManualTrigger(object.object), true)
    assert.equal(p.canExecute.value, true)
    let editors = []
    const html = await renderPanel(p, undefined, props => editors.push(props))
    assert.equal(editors.length, 0)
    assert.ok(html.includes('核对并重试'))
    await p.prepareExecute(); await p.prepareExecute()
    assert.equal(requests.length, 2)
    assert.equal(requests[0].request_id, requests[1].request_id)
    assert.equal(p.executionSnapshot.value[0].sql, triggerSQL)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('repair editor is wider with a viewport-bounded SQL area and preserves invalid input', async () => {
  assert.match(descriptor.template.content, /width="min\(1120px, calc\(100vw - 48px\)\)"/)
  assert.match(descriptor.styles[0].content, /min-height: min\(180px, 30dvh\); max-height: min\(320px, 40dvh\)/)
  const compiled = compileStyle({ source: descriptor.styles[0].content, filename: 'MigrationRepairPanel.vue', id: 'data-v-repair', scoped: true }).code
  assert.match(compiled, /\.unit-editor \.repair-sql-editor\[data-v-repair\] \.cm-scroller/, 'repair sizes outrank the asynchronously loaded SqlEditor auto-height rule')
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    const invalid = "CREATE VIEW OrdersView AS SELECT 'unterminated"
    p.openEditor(record({ kind: 'view', units: [unit('view', 'failed', { sql: invalid, original_sql: invalid })] }))
    assert.equal(p.draftUnits.value[0].sql, invalid)
    assert.equal(p.messages.length, 0)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('batch executes a saved native manual trigger plan without resaving its physical phases', async () => {
  const scope = Vue.effectScope()
  try {
    const compileSQL = 'ALTER TRIGGER "Target"."trg" COMPILE'
    const native = { schema: 'Target', name: 'trg', units: [{ sql: triggerSQL, phase: 'create' }, { sql: compileSQL, phase: 'compile' }] }
    const saved = manualTriggerRecord({ diagnostic_only: false, requires_review: false, status: 'draft', manual_trigger: { sql: triggerSQL, revision: 1 }, native, units: [unit('create-trigger', 'pending', { sql: triggerSQL, original_sql: triggerSQL }), unit('compile-trigger', 'pending', { sql: compileSQL, original_sql: compileSQL })] })
    let saves = 0, submits = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([saved]),
      saveRepairDraft: async () => { saves++; assert.fail('saved native manual plan must not be converted again') },
      executeRepair: async (_job, _object, request) => { submits++; assert.equal(request.version, saved.version); return { data: { id: 'attempt', object_id: 'obj', kind: 'ddl', status: 'succeeded', units: saved.object.units } } },
    })); await tick()
    p.selectAllFiltered(); await p.prepareBatch()
    assert.equal(p.batchItems.value[0].record.object.units.length, 2)
    p.batchReviewed.value = true; await p.confirmBatch()
    assert.equal(saves, 0)
    assert.equal(submits, 1)
    assert.equal(p.batchItems.value[0].status, 'succeeded')
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('manual SQL drafts retain selection across batch and recovery and report only SQL execution', async () => {
  const scope = Vue.effectScope()
  try {
    const units = [unit('chosen', 'pending', { sql: '  SELECT 1; ' }), unit('omitted', 'pending', { selected: false })]
    const saved = record({ manual_sql: true, kind: 'index', table: 'Orders', status: 'draft', units })
    let requests = 0
    const p = scope.run(() => panel({ jobID: 'job' }, {
      listRepairs: async () => repairList([saved]),
      saveRepairDraft: async () => assert.fail('batch must execute the saved version'),
      executeRepair: async (_job, _id, request) => {
        requests++
        assert.equal(request.version, saved.version)
        return { data: { id: 'attempt', object_id: 'obj', kind: 'ddl', status: 'succeeded', units: [units[0]] } }
      },
    })); await tick()
    p.selectAllFiltered(); await p.prepareBatch()
    assert.deepEqual([...p.batchItems.value[0].record.object.units.filter(unit => unit.selected).map(unit => unit.sql)], ['  SELECT 1; '])
    p.batchReviewed.value = true; await p.confirmBatch()
    assert.equal(requests, 1)
    assert.equal(utils.recoveryUnavailableReason(saved.object), '')
    assert.match(utils.recoveryUnavailableReason({ ...saved.object, native: {} }), /单独|修复弹窗/)
    const native = { ...saved.object, manual_sql: true, native: {}, manual_trigger: { sql: 'old plan' } }
    p.openEditor({ object: native, version: 4 })
    assert.deepEqual([...p.draftUnits.value.map(unit => [unit.sql, unit.selected])], units.map(unit => [unit.sql, unit.selected]))
    p.openEditor({ object: { ...native, status: 'unknown' }, version: 5 })
    assert.equal(p.canExecute.value, false)
    const html = await renderPanel(p)
    assert.ok(html.includes('复制 SQL'))
    assert.doesNotMatch(html, /保存并执行|重试原 SQL/)
    const [status] = utils.repairObjectStatuses({ ...saved.object, status: 'succeeded', kind: 'table' })
    assert.deepEqual([status.label, status.text], ['手工 SQL', '执行成功'])
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('legacy and suggested trigger SQL can be restored verbatim', async () => {
  const scope = Vue.effectScope()
  try {
    const suggested = triggerSQL.replace('"Audit"', '"SuggestedAudit"')
    const original = manualTriggerRecord({ units: [], suggested_ddl: suggested })
    const p = scope.run(() => panel({ jobID: 'job' })); await tick()
    p.job.value.dst_db_type = 'dameng'; p.openEditor(original)
    p.draftUnits.value[0].sql = 'unsaved user changes'
    p.restoreOriginal()
    assert.equal(p.draftUnits.value[0].sql, triggerSQL)
    p.useSuggested()
    assert.equal(p.draftUnits.value[0].sql, suggested)
    assert.equal(original.object.ddl, triggerSQL)
    assert.equal(original.object.suggested_ddl, suggested)
    const savedSQL = triggerSQL.replace('"Audit"', '"SavedAudit"')
    p.openEditor(manualTriggerRecord({ manual_trigger: { sql: savedSQL, revision: 2 }, units: [unit('create-trigger', 'pending', { sql: savedSQL, original_sql: triggerSQL })] }))
    assert.equal(p.draftUnits.value[0].sql, savedSQL)
    p.lifecycle.unmount()
  } finally { scope.stop() }
})

test('native view exposes the frozen create and lets the operator replace the failed compile step', async () => {
  const first = 'CREATE VIEW "APP"."V" AS SELECT 0'
  const edited = 'CREATE OR REPLACE VIEW "APP"."V" AS SELECT 1'
  const compile = 'ALTER VIEW "APP"."V" COMPILE'
  const obj = record({ id: 'v', kind: 'view', name: 'V', target_name: 'V', schema: 'APP', native_view_editable: true, native_fingerprint: 'f',
    native: { kind: 'view', schema: 'APP', name: 'V', units: [{ phase: 'after_data', sql: edited }, { phase: 'compile', sql: compile }] },
    native_view_draft: { original: { units: [{ sql: first, phase: 'after_data' }] } }, units: [unit('create','succeeded',{sql: edited}), unit('compile','failed',{sql: compile})] })
  let saved
  const p = panel({ jobID: 'job' }, { saveRepairDraft: async (_id, _object, payload) => { saved = payload; return {data:obj} } })
  p.openEditor(obj)
  assert.equal(p.draftUnits.value.length, 2)
  assert.equal(p.draftUnits.value[0].selected, false)
  assert.equal(p.draftUnits.value[0].sql, edited)
  p.draftUnits.value[1].sql = first
  await p.saveDraft()
  assert.equal(saved.mode, 'manual_sql')
  assert.deepEqual([...saved.units.map(u => u.sql)], [edited, first])
  assert.equal(utils.canEditRepairDDL({...obj.object, native_view_editable:false}),false)
})

test('PG family retries are read-only and require the complete uncommitted program', () => {
  const procedure = 'CREATE PROCEDURE dst.p() LANGUAGE plpgsql AS $$ BEGIN NULL; END; $$'
  const owner = 'ALTER PROCEDURE dst.p() OWNER TO dst'
  const object = {
    pg_family: true, pg_family_fingerprint: 'frozen', status: 'failed', kind: 'procedure', schema: 'dst', target_name: 'p()',
    units: [
      { id: 'definition', sql: procedure, original_sql: procedure, status: 'rolled_back', selected: true },
      { id: 'owner', sql: owner, original_sql: owner, status: 'failed', selected: true },
    ],
  }
  assert.equal(utils.canEditRepairDDL(object), false)
  assert.equal(utils.canExecuteRepairDDL(object), true)
  const units = utils.cloneRepairExecutionUnits(object)
  assert.equal(units[0].selected, true)
  assert.equal(units[1].selected, true)
  for (const invalid of [{ diagnostic_only: true }, { pg_family_fingerprint: '' }, { target_name: '' }, { status: 'unknown' }, { manual_sql: true }, { units: [] }]) {
    assert.equal(utils.canExecuteRepairDDL({ ...object, ...invalid }), false)
  }
  assert.equal(utils.recoveryUnavailableReason(object), '')
  object.units[0].status = 'succeeded'
  assert.equal(utils.canExecuteRepairDDL(object), false)
  assert.match(utils.recoveryUnavailableReason(object), /原始计划/)
  object.units[0].status = 'rolled_back'
  object.units[1].sql = 'SELECT 1'
  assert.equal(utils.canExecuteRepairDDL(object), false)
})

test('native MySQL retries only frozen uncommitted SQL and never replays a DROP', () => {
  const object = record({
    native_mysql: { source_schema: 'app', source_uuid: 'source', target_uuid: 'target' },
    native_mysql_fingerprint: 'hash', kind: 'trigger', units: [unit('TRIGGER', 'failed')],
  }).object
  assert.equal(utils.canEditRepairDDL(object), false)
  assert.equal(utils.canExecuteRepairDDL(object), true)
  assert.equal(utils.canExecuteRepairDDL({ ...object, native_mysql_fingerprint: '' }), false)
  assert.equal(utils.canExecuteRepairDDL({ ...object, status: 'unknown' }), false)
  assert.equal(utils.canExecuteRepairDDL({ ...object, units: [unit('TRIGGER', 'failed', { sql: 'CREATE changed' })] }), false)
  const drop = unit('drop', 'failed', { sql: 'DROP TABLE t', original_sql: 'DROP TABLE t', destructive: true })
  assert.equal(utils.canExecuteRepairDDL({ ...object, units: [drop, ...object.units] }), false)
  const table = { ...object, kind: 'table', units: [{ ...drop, status: 'succeeded' }, unit('TABLE', 'failed')] }
  assert.equal(utils.canExecuteRepairDDL(table), true)
  assert.deepEqual(Array.from(utils.cloneRepairExecutionUnits(table), u => u.selected), [false, true])
})

test('native MySQL trigger batches require a ready table and successful or unnecessary data load', () => {
  const batch = loadBatchUtils()
  const native = { native_mysql: { source_schema: 'app', source_uuid: 'source', target_uuid: 'target' }, native_mysql_fingerprint: 'hash' }
  const trigger = record({ ...native, id: 'trigger', kind: 'trigger', dependencies: ['table'], units: [unit('TRIGGER', 'failed')] })
  const table = record({ ...native, id: 'table', kind: 'table', units: [], status: 'reused', data_status: 'not_required' })
  const item = () => batch.buildRepairBatch([trigger, table], ['trigger'], () => 'x')[0]
  assert.equal(utils.repairStatus(table.object.status), '沿用已有结构')
  assert.equal(utils.needsRepairAttention(table.object), false)
  assert.equal(utils.matchesRepairFilter(table.object, 'pending'), false)
  assert.equal(utils.needsRepairAttention({ ...table.object, data_status: 'failed' }), true)
  assert.equal(item().status, 'pending')
  table.object.status = 'succeeded'
  table.object.data_status = 'failed'
  assert.equal(item().status, 'skipped')
  table.object.data_status = 'succeeded'
  assert.equal(item().status, 'pending')
})
