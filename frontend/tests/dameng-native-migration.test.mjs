import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse, compileScript } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'
import { connectionDatabaseUtils, connectionDatabaseEditors } from './helpers/connection-database.mjs'
import { migrationReportUtils } from './helpers/migration-report.mjs'
import { createSqlCopyButton } from './helpers/sql-copy-button.mjs'

function execute(source, require = () => ({})) {
  const context = { exports: {}, require, FormData, Blob, AbortController, performance }
  vm.runInNewContext(ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText, context)
  return context.exports
}

test('Dameng native task submits complete schema and preserves an explicit overwrite choice', async () => {
  const scope = Vue.effectScope()
  const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationView.vue', import.meta.url), 'utf8'))
  const page = scope.run(() => execute(`${descriptor.scriptSetup.content}\nexport { connections, dataMigrate, isDamengNative, dataMigrationRequest };`, id => {
    if (id === 'vue') return { ...Vue, provide() {}, onMounted() {}, onUnmounted() {} }
    if (id === 'vue-router') return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
    if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
    if (id === '@/composables/connectionDatabaseEditors') return connectionDatabaseEditors
    if (id === '@/utils/migrationOptions') return { applyTargetMigrationDefaults() {} }
    return {}
  }))
  try {
    page.connections.value = [{ id: 1, db_type: 'dameng' }, { id: 2, db_type: 'dameng' }]
    Object.assign(page.dataMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'MixedOwner', dstSchema: 'TargetOwner' })
    await Vue.nextTick()
    assert.equal(page.isDamengNative.value, true)
    const initial = page.dataMigrationRequest()
    assert.equal(initial.overwrite_existing, false)
    assert.equal(initial.migrate_mode, 'all')
    assert.equal(initial.migrate_content, 'both')
    assert.equal(initial.migrate_triggers, true)
    assert.equal(initial.src_database, 'MixedOwner')
    assert.equal(initial.target_schema, 'TargetOwner')
    for (const flag of ['lower_case_names', 'char_in_length', 'use_nvarchar2', 'distributed', 'change_owner']) assert.equal(initial[flag], false)
    page.dataMigrate.overwriteExisting = true
    assert.equal(page.dataMigrationRequest().overwrite_existing, true)
  } finally { scope.stop() }
})

test('native extra objects remain reportable and verification errors require attention', () => {
  const report = { native_schema: { categories: [{ kind: 'package_body', label: '包体', total: 2, success: 1, failed: 1, items: [{ name: 'PKG', ddl: 'CREATE PACKAGE BODY PKG ...', error: 'compile error', stage: 'execute' }] }], verification: [{ severity: 'error', reason: 'missing synonym' }] } }
  const row = migrationReportUtils.reportCategories(report).find(row => row.key === 'native:package_body')
  assert.equal(row.failed, 1)
  assert.equal(row.items[0].repairKind, 'package_body')
  assert.match(migrationReportUtils.formatReportCategories(report).join('\n'), /包体.*总计 2.*成功 1.*失败 1/)
  assert.equal(migrationReportUtils.nativeSchemaNeedsAttention(report), true)
  report.native_schema.verification[0].severity = 'warning'
  assert.equal(migrationReportUtils.nativeSchemaNeedsAttention(report), false)
  report.native_schema.preflight = { ready: false }
  assert.equal(migrationReportUtils.nativeSchemaNeedsAttention(report), true)
})

test('native start accepts a partial preflight and refuses a task-level blocker', async () => {
  for (const allowed of [true, false]) {
    const scope = Vue.effectScope()
    const starts = []
    const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationView.vue', import.meta.url), 'utf8'))
    const page = scope.run(() => execute(`${descriptor.scriptSetup.content}\nexport { connections, dataMigrate, startDataMigration };`, id => {
      if (id === 'vue') return { ...Vue, provide() {}, onMounted() {}, onUnmounted() {} }
      if (id === 'vue-router') return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
      if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
      if (id === '@/composables/connectionDatabaseEditors') return connectionDatabaseEditors
      if (id === '@/utils/migrationOptions') return { applyTargetMigrationDefaults() {} }
      if (id === '@/utils/migrationReport') return migrationReportUtils
      if (id === '@arco-design/web-vue') return { Message: { error: message => assert.fail(message) } }
      if (id === '@/api/migration') return {
        preflightDamengNative: async () => ({ data: { ready: false, can_start: allowed } }),
        startDataMigration: async request => { starts.push(request); return { data: { job_id: 'native-job' } } },
        createDataMigrateEventSource: () => ({ addEventListener() {}, close() {} }),
      }
      return {}
    }))
    try {
      page.connections.value = [{ id: 1, db_type: 'dameng' }, { id: 2, db_type: 'dameng' }]
      Object.assign(page.dataMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'MixedOwner', dstSchema: 'TargetOwner' })
      await Vue.nextTick()
      await page.startDataMigration()
      assert.equal(starts.length, allowed ? 1 : 0)
      if (!allowed) assert.match(page.dataMigrate.logs.at(-1), /达梦全对象预检未通过，尚未启动任务，耗时 \d+ms$/)
    } finally { scope.stop() }
  }
})

async function renderNativePreflight(result) {
  const { descriptor } = parse(readFileSync(new URL('../src/views/DamengNativePreflightPanel.vue', import.meta.url), 'utf8'))
  const copied = [], buttons = []
  const component = execute(compileScript(descriptor, { id: 'native-partial-test', inlineTemplate: true }).content, id => {
    if (id === 'vue') return Vue
    if (id === '@/components/SqlCopyButton.vue') return { default: createSqlCopyButton({ copyText: text => copied.push(text) }) }
    return migrationReportUtils
  }).default
  const app = Vue.createSSRApp(component, { result })
  const pages = []
  for (const name of ['a-alert', 'a-tag', 'a-table-column', 'icon-copy']) app.component(name, { setup: (_, { slots }) => () => Vue.h('div', slots.default?.()) })
  app.component('a-button', { setup: (_, { slots, attrs }) => () => {
    const content = slots.default()
    buttons.push({ label: content.map(node => node.children).join('').trim(), click: attrs.onClick })
    return Vue.h('button', content)
  } })
  app.component('a-table', { props: ['data', 'pagination', 'scroll'], setup: (props, { slots }) => () => {
    pages.push(props)
    return Vue.h('div', [
      ...slots.columns().flatMap(column => props.data.map(record => column.children?.cell?.({ record }) ?? [])),
      ...props.data.filter(record => record.units?.length).map(record => slots['expand-row']?.({ record })),
    ])
  } })
  return { html: await renderToString(app), pages, buttons, copied }
}

test('native preflight copies individual drops separately from the ordered object plan', async () => {
  const drop = 'DROP PROCEDURE "p"'
  const units = [{ sql: 'CREATE PROCEDURE "p" AS\nBEGIN NULL; END;' }, { sql: 'ALTER PROCEDURE "p" COMPILE' }]
  const { buttons, copied } = await renderNativePreflight({
    ready: true, source: {}, target: {}, objects: [{ id: 'p', units }], drops: [{ id: 'p', drop_sql: drop }],
  })
  for (const label of ['复制删除语句', '复制计划 SQL']) {
    await buttons.find(b => b.label === label).click({ stopPropagation() {} })
  }
  assert.deepEqual(copied, [drop, units.map(u => u.sql).join('\n\n')])
})

test('native partial preflight and blocked inventory have clear labels with ten rows per page', async () => {
  const result = { kind: 'dameng_native', ready: false, can_start: true, source: {}, target: {}, objects: [{ id: 'T', name: 'Bad', kind: 'table', status: 'blocked', units: [] }], issues: [], drops: [], conflicts: [] }
  const { html, pages } = await renderNativePreflight(result)
  assert.match(html, /部分可执行/)
  assert.match(html, /已跳过（依赖阻塞）/)
  assert.equal(pages[0].pagination.pageSize, 10)
})

test('large native previews keep overwrite risk visible and surface blockers ahead of warnings without changing the report', async () => {
  const objects = Array.from({ length: 300 }, (_, i) => ({ id: String(i), name: 'T' + i, kind: 'table', drop_sql: 'DROP TABLE T' + i }))
  const issues = objects.map(({ name }) => ({ name, severity: 'warning', reason: 'warning' }))
  issues.push({ name: 'Blocked', severity: 'error', reason: 'blocked' })
  const { html, pages } = await renderNativePreflight({ ready: false, can_start: false, source: {}, target: {}, objects, issues, drops: objects })
  assert.match(html, /已有对象及数据会被替换/)
  assert.match(html, /删除重建清单（300）/)
  assert.match(html, /阻止 1/)
  assert.match(html, /告警 300/)
  assert.equal(pages[1].data[0].name, 'Blocked')
  assert.equal(issues[0].name, 'T0')
  assert.equal(pages[2].data.at(-1).name, 'T299')
  for (const page of pages) {
    assert.equal(page.pagination.pageSize, 10)
    assert.equal(page.scroll.maxHeight, 'min(480px, 50vh)')
  }
})

test('native batch overwrite serializes false by default and true when selected', async () => {
  const requests = []
  const api = execute(readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8'), () => ({ default: { post: async (url, data) => { requests.push(data); return {} } } }))
  for (const choice of [undefined, true]) {
    await api.startBatch(new Blob(['excel']), [], { migrate_content: 'both', overwrite_existing: choice })
    assert.equal(requests.at(-1).get('overwrite_existing'), String(!!choice))
  }
})

test('native procedural retry is read-only, refuses changed units and selects only unfinished units', () => {
  const utils = execute(readFileSync(new URL('../src/utils/migrationRepair.ts', import.meta.url), 'utf8'))
  const object = { native: { schema: 'Dst', name: 'P', units: [{ sql: 'CREATE PROCEDURE P' }, { sql: 'ALTER PROCEDURE P COMPILE' }] }, native_fingerprint: 'server-fingerprint', schema: 'Dst', target_name: 'P', kind: 'procedure', status: 'failed', units: [{ sql: 'CREATE PROCEDURE P', original_sql: 'CREATE PROCEDURE P', status: 'succeeded' }, { sql: 'ALTER PROCEDURE P COMPILE', original_sql: 'ALTER PROCEDURE P COMPILE', status: 'failed' }] }
  assert.equal(utils.canEditRepairDDL(object), false)
  assert.equal(utils.canExecuteRepairDDL(object), true)
  assert.deepEqual([...utils.cloneRepairExecutionUnits(object).map(unit => unit.selected)], [false, true])
  object.status = 'unknown'
  object.units[1].status = 'unknown'
  assert.equal(utils.canExecuteRepairDDL(object), true, '可信原生计划由服务端先目录对账，再决定是否可重试')
  assert.deepEqual([...utils.cloneRepairExecutionUnits(object).map(unit => unit.selected)], [false, true])
  object.units[1].sql += ' changed'
  assert.equal(utils.canExecuteRepairDDL(object), false)
})
