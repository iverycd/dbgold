import assert from 'node:assert/strict'
import { autoRepairUtils } from './helpers/auto-repairs.mjs'
import { failureGroupUtils, loadMigrationReportExport, migrationDataIssueUtils, migrationReportUtils } from './helpers/migration-report.mjs'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

const flushRequests = () => new Promise(resolve => setImmediate(resolve))

function panel(name, props, exports, { api = {}, emit = () => {}, copied = [], lifecycle = {}, globals = {} } = {}) {
  const { descriptor } = parse(readFileSync(new URL(`../src/views/${name}.vue`, import.meta.url), 'utf8'))
  const source = ts.transpileModule(`${descriptor.scriptSetup.content}\nexport { ${exports} };`, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
  const context = {
    ...globals,
    exports: {},
    defineProps: () => props,
    withDefaults: value => value,
    defineEmits: () => emit,
    defineExpose() {},
    require: id => {
      if (id === 'vue') return { ...Vue, onMounted: fn => { lifecycle.mount = fn }, onUnmounted: fn => { lifecycle.unmount = fn } }
      if (id === '@/api/migration') return {
        getDataMigrationJob: async jobID => ({ data: { job_id: jobID } }),
        ...api,
      }
      if (id === '@/utils/autoRepairs') return autoRepairUtils
      if (id === '@/utils/migrationDataIssues') return migrationDataIssueUtils
      if (id === '@/utils/migrationFailureGroups') return failureGroupUtils
      if (id === '@/utils/migrationReport') return migrationReportUtils
      if (id === '@/utils/migrationReportExport') return loadMigrationReportExport(context)
      if (id === '@/utils/clipboard') return { copyText: async text => copied.push(text) }
      if (id === '@arco-design/web-vue') return { Message: { success() {}, error() {} } }
      throw new Error(`Unexpected import ${id}`)
    },
  }
  vm.runInNewContext(source, context)
  return context.exports
}
function preflight() {
  return {
    ready: true, rows_checked: 100, source: {}, target: {}, excluded: [],
    issues: Array.from({ length: 24 }, (_, i) => ({ object: { kind: 'table', name: `Orders_${i}` }, severity: i === 23 ? 'error' : 'warning' })),
    objects: Array.from({ length: 612 }, (_, i) => ({ object: { kind: 'table', name: `Orders_${i}` }, target: `dst.Orders_${i}`, statements: [{ SQL: `CREATE TABLE Orders_${i} (id INT)` }] })),
  }
}

function failureReport(count) {
  return {
    tables: {
      total: count, success: 0, failed: count,
      items: Array.from({ length: count }, (_, index) => ({ name: `Orders_${index}`, ddl: `CREATE TABLE Orders_${index} (id INT)`, error: `failure_${index}` })),
    },
  }
}

function failureList(props, emit) {
  return panel('../components/MigrationFailureList', props,
    'page, pageSize, changePage, changeView, grouped, query, category, shownGroups, shownRecords, showGroup, currentGroup, showDetail, selected, closeDetail, repair, records, result, total', { emit })
}

function failures(count) {
  return migrationReportUtils.originalFailureDetails(migrationReportUtils.reportCategories(failureReport(count)))
}

test('both failure views cover pagination boundaries without omissions or duplicates', async () => {
  const scope = Vue.effectScope()
  try {
    for (const count of [0, 5, 6, 350, 2827]) {
      const entries = failures(count)
      const p = scope.run(() => failureList({ entries }))
      assert.equal(p.grouped.value, true)
      for (const byReason of [true, false]) {
        p.changeView(byReason)
        for (const size of [5, 10, 20, 50]) {
          p.pageSize.value = size
          await Vue.nextTick()
          assert.equal(p.page.value, 1)
          const visited = []
          for (let page = 1; page <= Math.ceil(count / size); page++) {
            p.changePage(page)
            const slice = byReason ? p.shownGroups.value.flatMap(group => group.entries) : p.shownRecords.value
            visited.push(...slice.map(entry => entry.key))
          }
          assert.deepEqual(visited, Array.from(entries, entry => entry.key))
        }
      }
    }
  } finally { scope.stop() }
})

test('search covers every page, keeps a selected group together and targets the chosen record', async () => {
  const scope = Vue.effectScope()
  try {
    const entries = failures(350)
    entries[348].item.error = entries[349].item.error = 'repeated error'
    const index = { ...entries[0], category: '索引', key: 'idx', kind: 'indexes' }
    const events = []
    const p = scope.run(() => failureList({ entries: [...entries, index] }, (...args) => events.push(args)))
    p.changePage(3)
    p.category.value = '索引'
    await Vue.nextTick()
    assert.equal(p.page.value, 1)
    assert.equal(p.total.value, 1)
    p.category.value = '表'
    p.query.value = 'REPEATED'
    await Vue.nextTick()
    assert.equal(p.result.value.records.length, 2)
    p.showGroup(p.shownGroups.value[0])
    assert.equal(p.grouped.value, false)
    assert.deepEqual(Array.from(p.shownRecords.value, row => row.name), ['Orders_348', 'Orders_349'])
    const button = { focus() { this.focused = true } }
    p.showDetail(p.shownRecords.value[1], { currentTarget: button })
    p.closeDetail()
    await Vue.nextTick()
    assert.equal(button.focused, true)
    assert.equal(p.query.value, 'REPEATED')
    p.showDetail(p.shownRecords.value[1], { currentTarget: button })
    p.repair()
    assert.equal(events.length, 1)
    assert.equal(events[0][0], 'repair')
    assert.equal(events[0][1], 'tables')
    assert.equal(events[0][2].name, 'Orders_349')
    p.changeView(true)
    p.query.value = 'orders_347'
    await Vue.nextTick()
    assert.equal(p.shownGroups.value[0].entries[0].name, 'Orders_347')
    p.query.value = ''
    await Vue.nextTick()
    p.changePage(5)
    p.showGroup(p.shownGroups.value[0])
    p.changeView(true)
    assert.equal(p.page.value, 5)
  } finally { scope.stop() }
})

test('editing the search inside a group stays in that group and returning restores the original query', async () => {
  const scope = Vue.effectScope()
  try {
    const entries = failures(350)
    entries[348].item.error = entries[349].item.error = 'same reason'
    const p = scope.run(() => failureList({ entries }))
    p.query.value = 'orders_349'
    p.showGroup(p.shownGroups.value[0])
    p.query.value = 'orders_347'
    await Vue.nextTick()
    assert.equal(p.total.value, 0)
    p.query.value = ''
    await Vue.nextTick()
    assert.deepEqual(Array.from(p.shownRecords.value, row => row.name), ['Orders_348', 'Orders_349'])
    p.changeView(true)
    await Vue.nextTick()
    assert.equal(p.query.value, 'orders_349')
    assert.equal(p.shownGroups.value[0].entries.length, 1)
  } finally { scope.stop() }
})

test('reloading or switching report jobs clears stale failure search, page and details', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ entries: failures(350) })
    const p = scope.run(() => failureList(props))
    p.changeView(false)
    p.query.value = 'Orders'
    p.pageSize.value = 50
    await Vue.nextTick()
    p.changePage(4)
    p.showDetail(p.shownRecords.value[0], { currentTarget: null })
    props.entries = failures(6)
    await Vue.nextTick()
    assert.equal(p.selected.value, undefined)
    assert.equal(p.query.value, '')
    assert.equal(p.page.value, 1)
    assert.equal(p.pageSize.value, 10)
    assert.equal(p.grouped.value, true)
    assert.equal(p.total.value, 6)
  } finally { scope.stop() }
})

test('view failure list excludes successes and preserves the original and target view definitions', () => {
  const scope = Vue.effectScope()
  try {
    const views = [{ name: 'ok', error: '', ddl: 'OK' }, { name: 'bad', error: 'denied', source_ddl: 'source', ddl: 'target' }]
    const p = scope.run(() => failureList({ views }))
    assert.equal(p.total.value, 1)
    assert.equal(p.records.value[0].name, 'bad')
    assert.equal(p.records.value[0].item.source_ddl, 'source')
    assert.equal(p.records.value[0].item.ddl, 'target')
    assert.equal(p.records.value[0].item.repairKind, undefined)
  } finally { scope.stop() }
})

test('row-count panel prioritizes late differences and jumps to the exact table on a ten-row page', async () => {
  const scope = Vue.effectScope()
  try {
    const rows = Array.from({ length: 65 }, (_, i) => ({
      table: `Orders_${i}`, src: 10, dst: i % 3 === 0 ? 9 : 10, match: i % 3 !== 0,
    }))
    const original = structuredClone(rows)
    const props = Vue.reactive({ entries: migrationDataIssueUtils.rowCountEntries({ rowCounts: rows }), summary: '' })
    const p = scope.run(() => panel('../components/MigrationRowCountPanel', props,
      'filter, keyword, page, focusedTable, visibleRows, focusTable'))
    assert.equal(p.visibleRows.value[1].table, 'Orders_3')
    assert.equal(p.visibleRows.value.slice(0, 10).filter(row => row.mismatch).length, 10)
    assert.deepEqual(rows, original)
    p.keyword.value = 'Orders_1'
    await p.focusTable('Orders_60')
    assert.equal(p.keyword.value, '')
    assert.equal(p.page.value, 3)
    assert.equal(p.visibleRows.value.slice(20, 30)[0].table, 'Orders_60')
    assert.equal(p.focusedTable.value, 'Orders_60')
    await p.focusTable()
    assert.equal(p.filter.value, 'attention')
    assert.equal(p.page.value, 1)
    assert.equal(p.visibleRows.value.length, 22)
  } finally { scope.stop() }
})

test('preflight filters search all pages and reset pagination; DDL selection and copying follow the visible object', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ result: preflight(), excluded: [] })
    const copied = []
    const p = scope.run(() => panel('PGMySQLPreflightPanel', props,
      'issueSearch, issuePage, severity, filteredIssues, objectSearch, objectPage, pagedObjects, selectedObject, selectedSQL, copySQL', { copied }))
    p.issuePage.value = 3
    p.severity.value = 'error'
    await Vue.nextTick()
    assert.equal(p.issuePage.value, 1)
    assert.equal(p.filteredIssues.value.length, 1)
    p.issueSearch.value = ' ORDERS_23 '
    assert.equal(p.filteredIssues.value[0].object.name, 'Orders_23')
    p.objectPage.value = 62
    await Vue.nextTick()
    assert.equal(p.pagedObjects.value.length, 2)
    assert.equal(p.selectedObject.value.object.name, 'Orders_610')
    p.objectSearch.value = ' dst.ORDERS_611 '
    await Vue.nextTick()
    assert.equal(p.objectPage.value, 1)
    assert.equal(p.selectedObject.value.object.name, 'Orders_611')
    await p.copySQL()
    assert.equal(copied[0], 'CREATE TABLE Orders_611 (id INT);')
    p.selectedObject.value.statements = [{ SQL: ' \n ' }]
    assert.equal(p.selectedSQL.value, '')
    await p.copySQL()
    assert.equal(copied.length, 1, 'empty plans must not overwrite the clipboard')
    p.objectSearch.value = 'no-match'
    await Vue.nextTick()
    assert.equal(p.selectedObject.value, undefined)
    assert.equal(p.selectedSQL.value, '')
  } finally { scope.stop() }
})

test('invalidating a preflight removes the old DDL and resets the selected results tab', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ result: preflight(), excluded: [] })
    const p = scope.run(() => panel('PGMySQLPreflightPanel', props, 'activeTab, objectPage, selectedObject, selectedSQL'))
    p.activeTab.value = 'ddl'
    p.objectPage.value = 20
    await Vue.nextTick()
    props.result = null
    await Vue.nextTick()
    assert.equal(p.activeTab.value, 'issues')
    assert.equal(p.objectPage.value, 1)
    assert.equal(p.selectedObject.value, undefined)
    assert.equal(p.selectedSQL.value, '')
  } finally { scope.stop() }
})

test('changing report jobs discards late responses and never emits loaded for an old or unmounted task', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'old-job' })
    const pending = [], emitted = [], lifecycle = {}
    const p = scope.run(() => panel('MigrationReportPanel', props, 'loadReport, report, loading', {
      lifecycle, emit: (...args) => emitted.push(args),
      api: { getDataMigrationReport: id => new Promise(resolve => pending.push({ id, resolve })) },
    }))
    const oldRequest = p.loadReport()
    props.jobID = 'new-job'
    await Vue.nextTick()
    assert.equal(pending[1].id, 'new-job')
    pending[1].resolve({ data: { marker: 'new-report' } })
    await Vue.nextTick()
    pending[0].resolve({ data: { marker: 'old-report' } })
    await oldRequest
    assert.equal(p.report.value.marker, 'new-report')
    assert.deepEqual(emitted, [['loaded', 'new-job', { marker: 'new-report' }]])
    assert.equal(p.loading.value, false)
    const last = p.loadReport()
    lifecycle.unmount()
    pending[2].resolve({ data: { marker: 'unmounted-report' } })
    await last
    assert.equal(emitted.length, 1)
  } finally { scope.stop() }
})

test('a ready report is displayed while its task timing is still loading', async () => {
  const scope = Vue.effectScope()
  try {
    let resolveTiming
    const emitted = []
    const p = scope.run(() => panel('MigrationReportPanel', { jobID: 'timed-job' },
      'loadReport, report, loading, timingJob, timingLoading, timingUnavailable', {
        emit: (...args) => emitted.push(args),
        api: {
          getDataMigrationReport: async () => ({ data: { marker: 'ready-report' } }),
          getDataMigrationJob: () => new Promise(resolve => { resolveTiming = resolve }),
        },
      }))
    const loaded = p.loadReport()
    await flushRequests()
    assert.equal(p.report.value.marker, 'ready-report')
    assert.equal(p.loading.value, false, 'timing does not hold the report loading state')
    assert.equal(p.timingLoading.value, true)
    assert.equal(p.timingJob.value, null)
    assert.equal(p.timingUnavailable.value, false)
    assert.deepEqual(emitted, [['loaded', 'timed-job', { marker: 'ready-report' }]])
    await loaded
    resolveTiming({ data: { job_id: 'timed-job', created_at: '2026-10-26T08:00:00+08:00' } })
    await flushRequests()
    assert.equal(p.timingJob.value.job_id, 'timed-job')
    assert.equal(p.timingLoading.value, false)
  } finally { scope.stop() }
})

for (const outcome of ['resolve', 'reject']) {
  test(`late task timing ${outcome} cannot overwrite the new task or finish its loading state`, async () => {
    const scope = Vue.effectScope()
    try {
      const props = Vue.reactive({ jobID: 'old-job' }), pending = [], lifecycle = {}
      const p = scope.run(() => panel('MigrationReportPanel', props,
        'loadReport, timingJob, timingLoading, timingUnavailable', {
          lifecycle,
          api: {
            getDataMigrationReport: async () => ({ data: {} }),
            getDataMigrationJob: id => new Promise((resolve, reject) => pending.push({ id, resolve, reject })),
          },
        }))
      await p.loadReport()
      props.jobID = 'new-job'
      await Vue.nextTick()
      assert.equal(pending[1].id, 'new-job')
      pending[0][outcome](outcome === 'resolve' ? { data: { job_id: 'old-job' } } : new Error('old request failed'))
      await flushRequests()
      assert.equal(p.timingJob.value, null)
      assert.equal(p.timingLoading.value, true)
      assert.equal(p.timingUnavailable.value, false)
      pending[1].resolve({ data: { job_id: 'new-job', created_at: '2026-10-26T09:00:00+08:00' } })
      await flushRequests()
      assert.equal(p.timingJob.value.job_id, 'new-job')
      assert.equal(p.timingLoading.value, false)

      await p.loadReport()
      assert.equal(p.timingJob.value, null, 'reloading clears the previous timing immediately')
      lifecycle.unmount()
      pending[2].resolve({ data: { job_id: 'unmounted-job' } })
      await flushRequests()
      assert.equal(p.timingJob.value, null, 'unmounted task timing cannot be written back')
    } finally { scope.stop() }
  })
}

test('timing failure leaves a usable report and a retry clears the timing error', async () => {
  const scope = Vue.effectScope()
  try {
    let attempt = 0, resolveTiming
    const p = scope.run(() => panel('MigrationReportPanel', { jobID: 'timed-job' },
      'loadReport, report, fetchError, timingJob, timingLoading, timingUnavailable', {
        api: {
          getDataMigrationReport: async () => ({ data: { marker: 'ready-report' } }),
          getDataMigrationJob: () => {
            if (++attempt === 1) return Promise.reject(new Error('task details unavailable'))
            return new Promise(resolve => { resolveTiming = resolve })
          },
        },
      }))
    await p.loadReport()
    assert.equal(p.report.value.marker, 'ready-report')
    assert.equal(p.fetchError.value, '')
    assert.equal(p.timingUnavailable.value, true)
    assert.equal(p.timingLoading.value, false)
    const retry = p.loadReport()
    assert.equal(p.timingUnavailable.value, false)
    assert.equal(p.timingLoading.value, true)
    resolveTiming({ data: { job_id: 'timed-job' } })
    await retry
    assert.equal(p.timingJob.value.job_id, 'timed-job')
    assert.equal(p.timingUnavailable.value, false)
  } finally { scope.stop() }
})

test('report errors and missing reports have distinct states and a successful retry emits loaded', async () => {
  const scope = Vue.effectScope()
  try {
    let attempt = 0
    const emitted = []
    const p = scope.run(() => panel('MigrationReportPanel', { jobID: 'job' }, 'loadReport, fetchError, noReport, report, loading', {
      emit: (...args) => emitted.push(args),
      api: { getDataMigrationReport: async () => {
        attempt++
        if (attempt === 1) throw { response: { status: 500 } }
        if (attempt === 2) throw { response: { status: 404 } }
        return { data: { marker: 'success' } }
      } },
    }))
    await p.loadReport()
    assert.equal(p.fetchError.value, '暂无报告数据')
    assert.equal(p.loading.value, false)
    await p.loadReport()
    assert.equal(p.fetchError.value, '')
    assert.equal(p.noReport.value, true)
    await p.loadReport()
    assert.equal(p.noReport.value, false)
    assert.equal(p.report.value.marker, 'success')
    assert.deepEqual(emitted, [['loaded', 'job', { marker: 'success' }]])
  } finally { scope.stop() }
})

test('Oracle report preflight expands failures by default and can focus a saved successful record', async () => {
  const scope = Vue.effectScope()
  try {
    let ready = false
    const p = scope.run(() => panel('MigrationReportPanel', { jobID: 'job' }, 'loadReport, preflightActiveKeys, preflightSection, showPreflight', {
      api: { getDataMigrationReport: async () => ({ data: { pg_oracle_preflight: { kind: 'pg_oracle', ready } } }) },
    }))
    await p.loadReport()
    assert.deepEqual(Array.from(p.preflightActiveKeys.value), ['preflight'])
    ready = true
    await p.loadReport()
    assert.equal(p.preflightActiveKeys.value.length, 0)
    const actions = []
    p.preflightSection.value = { focus: () => actions.push('focus'), scrollIntoView: () => actions.push('scroll') }
    await p.showPreflight()
    assert.deepEqual(Array.from(p.preflightActiveKeys.value), ['preflight'])
    assert.deepEqual(actions, ['focus', 'scroll'])
  } finally { scope.stop() }
})

test('PG to MySQL report hides the preflight panel while showing preparation failures and retaining the full export', async () => {
  const scope = Vue.effectScope()
  try {
    const reason = '读取源 Schema 元数据失败'
    const plan = {
      ready: false,
      issues: [{ severity: 'error', object: { kind: 'metadata', name: '源库元数据' }, reason }],
      objects: [{ object: { kind: 'table', name: 'T' }, statements: [{ SQL: 'CREATE TABLE `T` (id INT)' }] }],
    }
    const downloads = []
    const p = scope.run(() => panel('MigrationReportPanel', { jobID: 'job' },
      'loadReport, savedPGPreflight, preflightActiveKeys, preflightSection, showPreflight, failedCount, preparationFailures, showOriginalFailures, activeTab, originalFailures, exportReport', {
        api: { getDataMigrationReport: async () => ({ data: { preflight: plan } }) },
        globals: {
          Blob,
          URL: { createObjectURL: blob => { downloads.push(blob); return 'blob:report' }, revokeObjectURL() {} },
          document: { createElement: () => ({ click() {} }) },
        },
      }))
    await p.loadReport()
    assert.equal(p.savedPGPreflight.value, null)
    assert.equal(p.preflightActiveKeys.value.length, 0)
    const actions = []
    p.preflightSection.value = { focus: () => actions.push('focus'), scrollIntoView: () => actions.push('scroll') }
    await p.showPreflight()
    assert.equal(p.preflightActiveKeys.value.length, 0)
    assert.deepEqual(actions, [])
    assert.equal(p.failedCount.value, 0)
    assert.equal(p.preparationFailures.value.length, 1)
    p.showOriginalFailures()
    assert.equal(p.activeTab.value, 'failures')
    assert.equal(p.originalFailures.value[0].category, '迁移准备问题')
    assert.equal(p.originalFailures.value[0].item.error, reason)
    await p.exportReport('txt')
    assert.equal(downloads.length, 1)
    assert.ok((await downloads[0].text()).includes(JSON.stringify(plan, null, 2)))
  } finally { scope.stop() }
})

test('changing report jobs resets repair navigation and rejects late summary events and links', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ jobID: 'old' }), focused = []
    const p = scope.run(() => panel('MigrationReportPanel', props, 'loadReport, activeTab, repairSummary, updateRepairSummary, goToRepair, repairPanel', {
      api: { getDataMigrationReport: async () => ({ data: {} }) },
    }))
    await p.loadReport()
    p.updateRepairSummary({ jobID: 'old', state: 'ready', repaired: 1, attention: 0 })
    p.repairPanel.value = { focusObject: target => focused.push(target) }
    const navigate = p.goToRepair('indexes', { name: 'OldIndex' })
    props.jobID = 'new'
    await navigate; await Vue.nextTick()
    assert.equal(focused.length, 0)
    assert.equal(p.activeTab.value, 'overview')
    assert.equal(p.repairSummary.value.jobID, 'new')
    assert.equal(p.repairSummary.value.state, 'loading')
    assert.equal(p.repairSummary.value.repaired, 0)
    p.updateRepairSummary({ jobID: 'old', state: 'ready', repaired: 99, attention: 99 })
    assert.equal(p.repairSummary.value.repaired, 0)
  } finally { scope.stop() }
})
