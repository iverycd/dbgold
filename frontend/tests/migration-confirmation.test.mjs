import { migrationReportUtils } from './helpers/migration-report.mjs'
import { partitionPreflightResponse } from './helpers/partition-preflight.mjs'
import { connectionDatabaseUtils, connectionDatabaseEditors, migrationOptionsUtils } from './helpers/connection-database.mjs'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'
import { compile } from '@vue/compiler-dom'
import { renderToString } from '@vue/server-renderer'

const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationView.vue', import.meta.url), 'utf8'))
const modalTemplate = descriptor.template.content.match(/<a-modal[\s\S]*?<\/a-modal>/)[0]
const renderModal = new Function('Vue', compile(modalTemplate, { mode: 'function' }).code)(Vue)

function page({ start, preflight, objectStart, downloadRoutines, clock = performance, copyText, createEventSource } = {}) {
  const starts = [], checks = [], errors = [], catalogs = []
  const compiled = ts.transpileModule(`${descriptor.scriptSetup.content}
    export { connections, dataMigrate, supportedPairs, dataTargetConnections, srcConnections, pgConnections,
      loadDstSchemas, checkPairSupport, runPGCheck, mongoCheck, mongoWriteModes, canStartMigration, requestDataMigration, confirmDataMigration,
      dataMigrationConfirmVisible, dataMigrationStarting, dataMigrationChecking, dataMigrationContentLabel,
      dataMigrationScopeLabel, taskScopes, selectedSrc, selectedDst, targetDatabaseName, objMigrate, startObjectMigration, isDamengNative, isPGFamilyData, isMySQLXugu, isPGMySQLData,
      isSQLServerMySQL, isMySQLNative, isGBase8a, distributions, handleExportRoutines, objectTypeOptions, pgRequest, viewMigrate, canSelectMySQLReadStrategy, isOracleGaussDB, canSelectOracleReadStrategy, useOracleStream,
      canExportRoutines, vmCanMigrate, vmCheckPairSupport, canRestrictTableDrop, canScaleCharLength, charScaleOptions, canSelectDamengWriteStrategy, dataMigrationRequest, copyLogs };`, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  })
  const context = {
    exports: {}, AbortController, performance: clock,
    require: id => {
      switch (id) {
        case 'vue': return { ...Vue, provide() {}, onMounted() {}, onUnmounted() {} }
        case 'vue-router': return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
        case '@arco-design/web-vue': return { Message: { success() {}, error: msg => errors.push(msg) }, Modal: {} }
        case '@/utils/clipboard': return { copyText }
        case '@/utils/connectionDatabase': return connectionDatabaseUtils
      case '@/composables/connectionDatabaseEditors': return connectionDatabaseEditors
      case '@/utils/migrationReport': return migrationReportUtils
        case '@/utils/migrationOptions': return migrationOptionsUtils
        case '@/api/schema': return { downloadRoutines }
        case '@/api/connections': return {
          listConnectionViews: async (...args) => { catalogs.push(['views', ...args]); return { data: ['v_orders'] } },
        }
        case '@/api/migration': return {
          listConnectionTables: async (...args) => { catalogs.push(['tables', ...args]); return { data: ['orders'] } },
          startDataMigration: async request => { starts.push(request); return start ? start(request) : { data: { job_id: 'new-job' } } },
          startObjectMigration: async request => objectStart ? objectStart(request) : { data: { job_id: 'object-job' } },
          preflightDataMigration: async request => { checks.push(request); return preflight ? preflight(request) : partitionPreflightResponse() },
          createDataMigrateEventSource: createEventSource ?? (() => ({ addEventListener() {}, close() {} })),
        }
        default: return {}
      }
    },
  }
  vm.runInNewContext(compiled.outputText, context)
  const p = context.exports
  p.connections.value = [
    { id: 1, name: '源连接', db_type: 'mysql', host: 'source', port: 3306, database: 'source_db' },
    { id: 2, name: '目标连接', db_type: 'postgres', host: 'target', port: 5432, database: 'target_db' },
  ]
  Object.assign(p.dataMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'source_db', dstSchema: 'public' })
  return { p, starts, checks, errors, catalogs }
}

async function renderConfirmation(p) {
  let modalProps, alertProps
  const app = Vue.createSSRApp({ render: () => renderModal(Vue.proxyRefs(p), []) })
  app.component('a-modal', {
    props: ['visible', 'title', 'width', 'maskClosable', 'closable', 'escToClose', 'okText', 'cancelText', 'okButtonProps'],
    setup(props, { slots }) { modalProps = props; return () => Vue.h('section', slots.default()) },
  })
  app.component('a-alert', {
    props: ['type'],
    setup(props, { slots }) { alertProps = props; return () => Vue.h('aside', slots.default()) },
  })
  return { html: await renderToString(app), modalProps, alertProps }
}

test('confirmation shows the selected destination, content, range and mode-specific warning', async () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    for (const [content, label, status] of [
      ['both', '表结构 + 数据行', 'danger'],
      ['schema_only', '仅创建表结构', 'danger'],
      ['data_only', '仅迁移数据行', 'normal'],
    ]) {
      p.dataMigrate.content = content
      p.requestDataMigration()
      const { html, modalProps, alertProps } = await renderConfirmation(p)
      for (const text of ['目标连接', 'target:5432', 'target_db', 'public', label, '全库迁移']) assert.ok(html.includes(text), text)
      assert.equal(modalProps.title, '确认开始迁移')
      assert.equal(modalProps.maskClosable, false)
      assert.equal(modalProps.closable, true)
      assert.equal(modalProps.escToClose, true)
      assert.equal(modalProps.okText, '确认并开始')
      assert.equal(modalProps.cancelText, '取消')
      assert.equal(modalProps.okButtonProps.status, status)
      assert.equal(alertProps.type, content === 'data_only' ? 'info' : 'warning')
      assert.equal(html.includes('被删除重建'), content !== 'data_only')
      assert.equal(html.includes('现有数据会丢失'), content !== 'data_only')
      if (content === 'data_only') assert.ok(html.includes('向目标表写入数据'))
      p.dataMigrationConfirmVisible.value = false
    }
    for (const [mode, label] of [['include', '仅迁移指定表'], ['exclude', '排除指定表']]) {
      Object.assign(p.dataMigrate, { mode, filter: 'Orders,Audit_*' })
      assert.equal(p.dataMigrationScopeLabel.value, `${label}：Orders,Audit_*`)
    }
    p.connections.value[1].db_type = 'mysql'
    p.dataMigrate.dstSchema = 'another_database'
    const { html } = await renderConfirmation(p)
    assert.ok(html.includes('another_database'))
    assert.ok(!html.includes('目标 Schema'))
  } finally { scope.stop() }
})

test('MySQL to PostgreSQL family confirms the drop strategy only for full or filtered rebuilds', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const { p } = scope.run(() => page())
  const config = p.dataMigrate
  for (const db of ['postgres', 'gaussdb', 'highgo', 'vastbase', 'gbase', 'seabox', 'kingbase']) {
    p.connections.value[1].db_type = db
    assert.equal(p.canRestrictTableDrop.value, true, db)
    assert.equal(p.dataMigrationRequest().restrict_table_drop, false)
  }
  assert.match((await renderConfirmation(p)).html, /级联删除（使用 CASCADE）/)
  Object.assign(config, { mode: 'exclude', filter: 'archive_*', content: 'schema_only', restrictTableDrop: true })
  assert.equal(p.dataMigrationRequest().restrict_table_drop, true)
  const { html } = await renderConfirmation(p)
  assert.match(html, /非级联删除（不使用 CASCADE）/)
  assert.match(html, /现有数据会丢失/)
  for (const [obj, key, value] of [
    [config, 'mode', 'include'], [config, 'content', 'data_only'],
    [p.connections.value[0], 'db_type', 'oracle'], [p.connections.value[1], 'db_type', 'dameng'],
  ]) {
    const before = obj[key]
    config.restrictTableDrop = true
    obj[key] = value
    assert.equal(p.canRestrictTableDrop.value, false)
    assert.equal('restrict_table_drop' in p.dataMigrationRequest(), false)
    assert.doesNotMatch((await renderConfirmation(p)).html, /目标表删除方式/)
    obj[key] = before
    assert.equal(p.dataMigrationRequest().restrict_table_drop, false)
  }
})

test('invalid configuration is rejected before showing confirmation', () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks, errors } = scope.run(() => page())
    Object.assign(p.dataMigrate, { mode: 'include', filter: 'Orders;DROP' })
    p.requestDataMigration()
    assert.equal(p.dataMigrationConfirmVisible.value, false)
    p.dataMigrate.filter = 'Orders'
    p.dataMigrate.dstSchema = ''
    p.requestDataMigration()
    assert.equal(p.dataMigrationConfirmVisible.value, false)
    assert.deepEqual(errors, ['请选择目标 Schema'])
    p.connections.value[1].db_type = 'oracle'
    p.requestDataMigration()
    assert.equal(p.dataMigrationConfirmVisible.value, true, 'Oracle permits its default schema')
    assert.equal(starts.length, 0)
    assert.equal(checks.length, 0)
  } finally { scope.stop() }
})

test('SQL Server to MySQL explains append checks and starts once without a separate preview or strategy flag', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks } = scope.run(() => page())
    p.connections.value[0].db_type = 'sqlserver'
    p.connections.value[1].db_type = 'mysql'
    Object.assign(p.dataMigrate, { content: 'schema_only', mode: 'include', filter: 'Orders', pageSize: 2000, intraTableParallel: 3 })
    await Vue.nextTick()
    const schema = await renderConfirmation(p)
    assert.match(schema.html, /被删除重建/)
    assert.doesNotMatch(schema.html, /暂停源库|追加到目标表/)
    p.dataMigrate.content = 'both'
    const both = await renderConfirmation(p)
    assert.match(both.html, /被删除重建/)
    assert.match(both.html, /暂停源库和目标库的业务写入/)
    p.dataMigrate.content = 'data_only'
    assert.doesNotMatch((await renderConfirmation(p)).html, /目标表原有数据/)
    p.dataMigrate.validateData = true
    p.requestDataMigration()
    const { html } = await renderConfirmation(p)
    assert.doesNotMatch(html, /被删除重建/)
    assert.match(html, /追加到目标表，按新增行数校验/)
    assert.match(html, /内容校验会核对新增数据和目标表原有数据/)
    assert.match(html, /暂停源库和目标库的业务写入/)
    await p.confirmDataMigration()
    assert.equal(checks.length, 0)
    assert.equal(starts.length, 1)
    assert.equal(starts[0].page_size, 2000)
    assert.equal(starts[0].intra_table_parallel, 3)
    assert.equal(starts[0].validate_data, true)
    assert.equal('mysql_read_strategy' in starts[0], false)
    assert.equal('dameng_write_strategy' in starts[0], false)
  } finally { scope.stop() }
})

test('MySQL single scan is opt-in for ordinary GaussDB data copies and submitted with the job', async () => {
  for (const strategy of ['offset', 'stream']) {
    const scope = Vue.effectScope()
    try {
      const { p, starts, checks } = scope.run(() => page())
      assert.equal(p.canSelectMySQLReadStrategy.value, false)
      p.connections.value[1].db_type = 'gaussdb'
      assert.equal(p.canSelectMySQLReadStrategy.value, true)
      assert.equal(p.dataMigrate.mysqlReadStrategy, 'offset')
      assert.equal('mysql_read_strategy' in p.dataMigrationRequest(), false)
      p.dataMigrate.mysqlReadStrategy = strategy
      p.dataMigrate.content = 'data_only'
      p.requestDataMigration()
      await p.confirmDataMigration()
      assert.equal(checks.length, 0)
      assert.equal(starts.length, 1)
      assert.equal(starts[0].mysql_read_strategy, strategy === 'stream' ? 'stream' : undefined)
    } finally { scope.stop() }
  }
})

test('Oracle character scaling only applies when creating PG-family tables and accepts one decimal without rounding', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks } = scope.run(() => page())
    assert.equal(p.canScaleCharLength.value, false)
    p.connections.value[0].db_type = 'oracle'
    await Vue.nextTick()
    const config = p.dataMigrate
    for (const db of ['postgres', 'gaussdb', 'highgo', 'vastbase', 'gbase', 'seabox', 'kingbase']) {
      p.connections.value[1].db_type = db
      assert.equal(p.canScaleCharLength.value, true, db)
      assert.equal(p.dataMigrationRequest().char_length_multiplier, 1)
      assert.equal(p.dataMigrationRequest().scale_fixed_char, false)
    }
    for (const invalid of ['', '0', '0.9', '1.25', '10.1', '10.00', '1e1', 'abc']) {
      config.charLengthMultiplier = invalid
      assert.equal(p.canStartMigration.value, false, invalid)
      p.requestDataMigration()
      assert.equal(p.dataMigrationConfirmVisible.value, false)
    }
    config.charLengthMultiplier = '10.0'
    assert.equal(p.dataMigrationRequest().char_length_multiplier, 10)
    assert.equal(p.dataMigrationRequest().scale_fixed_char, false)
    config.scaleFixedChar = true
    for (const key of ['charInLength', 'useNvarchar2']) {
      config[key] = true
      assert.equal('char_length_multiplier' in p.dataMigrationRequest(), false)
      assert.equal('scale_fixed_char' in p.dataMigrationRequest(), false)
      config[key] = false
    }
    config.content = 'data_only'
    assert.equal(p.canScaleCharLength.value, false)
    assert.equal('char_length_multiplier' in p.dataMigrationRequest(), false)
    config.content = 'both'
    assert.equal(p.dataMigrationRequest().char_length_multiplier, 1)
    assert.equal(p.dataMigrationRequest().scale_fixed_char, false)
    p.connections.value[1].db_type = 'dameng'
    assert.equal('char_length_multiplier' in p.dataMigrationRequest(), false)
    p.connections.value[1].db_type = 'gaussdb'
    Object.assign(config, { content: 'schema_only', charLengthMultiplier: '1.5', scaleFixedChar: true })
    p.requestDataMigration()
    assert.match((await renderConfirmation(p)).html, /VARCHAR 和 CHAR × 1.5/)
    await p.confirmDataMigration()
    assert.equal(checks.length, 0)
    assert.equal(starts.length, 1)
    assert.equal(starts[0].char_length_multiplier, 1.5)
    assert.equal(starts[0].scale_fixed_char, true)
  } finally { scope.stop() }
})

test('Oracle to GaussDB starts once with the selected read strategy and keeps the transaction size', async () => {
  for (const [mode, content, strategy] of [
    ['all', 'both', 'offset'], ['all', 'both', 'stream'],
    ['include', 'data_only', 'stream'], ['exclude', 'both', 'stream'],
  ]) {
    const scope = Vue.effectScope()
    try {
      const { p, starts, checks } = scope.run(() => page())
      p.connections.value[0].db_type = 'oracle'
      p.connections.value[1].db_type = 'gaussdb'
      assert.equal(p.canSelectOracleReadStrategy.value, true)
      assert.equal(p.dataMigrate.oracleReadStrategy, 'offset')
      assert.equal('oracle_read_strategy' in p.dataMigrationRequest(), false)
      Object.assign(p.dataMigrate, {
        content, mode, filter: mode === 'all' ? '' : 'Orders', pageSize: 5000,
        intraTableParallel: 4, oracleReadStrategy: strategy,
      })
      p.requestDataMigration()
      const { html } = await renderConfirmation(p)
      assert.equal(html.includes('单次扫描（源库已停写）'), strategy === 'stream')
      assert.equal(html.includes('保持 Oracle 源库停写，直到迁移和校验结束'), strategy === 'stream')
      await p.confirmDataMigration()
      assert.equal(checks.length, 0)
      assert.equal(starts.length, 1)
      assert.equal(starts[0].migrate_mode, mode)
      assert.equal(starts[0].migrate_content, content)
      assert.equal(starts[0].oracle_read_strategy, strategy === 'stream' ? 'stream' : undefined)
      assert.equal(starts[0].page_size, 5000)
      assert.equal(starts[0].intra_table_parallel, 4)
      assert.equal('mysql_read_strategy' in starts[0], false)
      assert.equal('dameng_write_strategy' in starts[0], false)
    } finally { scope.stop() }
  }
})

test('Oracle single scan resets when the selected database, schema or eligibility changes', () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value[0].db_type = 'oracle'
    p.connections.value[1].db_type = 'gaussdb'
    for (const [object, field, value] of [
      [p.dataMigrate, 'content', 'schema_only'],
      [p.connections.value[0], 'db_type', 'mysql'],
      [p.connections.value[1], 'db_type', 'postgres'],
      [p.dataMigrate, 'srcConnId', undefined],
      [p.dataMigrate, 'dstConnId', undefined],
      [p.dataMigrate, 'srcDatabase', 'other'],
      [p.connections.value[1], 'database', 'other'],
      [p.dataMigrate, 'dstSchema', 'other'],
    ]) {
      const original = object[field]
      p.dataMigrate.oracleReadStrategy = 'stream'
      assert.equal(p.dataMigrationRequest().oracle_read_strategy, 'stream')
      object[field] = value
      assert.equal(p.dataMigrate.oracleReadStrategy, 'offset')
      assert.equal('oracle_read_strategy' in p.dataMigrationRequest(), false)
      object[field] = original
      assert.equal(p.canSelectOracleReadStrategy.value, true)
    }
  } finally { scope.stop() }
})

test('MySQL to DM data requests default to batch, send explicit row, and reset on scope changes', async () => {
  for (const policy of ['row', 'batch']) {
    const scope = Vue.effectScope()
    try {
      const { p, starts, checks } = scope.run(() => page())
      assert.equal(p.canSelectDamengWriteStrategy.value, false)
      p.connections.value[1].db_type = 'dameng'
      assert.equal(p.canSelectDamengWriteStrategy.value, true)
      assert.equal(p.dataMigrate.damengWriteStrategy, 'batch')
      assert.equal(p.dataMigrationRequest().dameng_write_strategy, 'batch')
      p.dataMigrate.damengWriteStrategy = policy
      p.dataMigrate.content = 'data_only'
      p.requestDataMigration()
      await p.confirmDataMigration()
      assert.equal(starts.length, 1)
      assert.equal(checks.length, 0)
      assert.equal(starts[0].dameng_write_strategy, policy)
      p.dataMigrate.content = 'schema_only'
      assert.equal(p.dataMigrate.damengWriteStrategy, 'batch')
      assert.equal(p.canSelectDamengWriteStrategy.value, false)
      assert.equal('dameng_write_strategy' in p.dataMigrationRequest(), false)
      p.dataMigrate.content = 'both'
      assert.equal(p.dataMigrationRequest().dameng_write_strategy, 'batch')
      p.dataMigrate.damengWriteStrategy = 'row'
      p.connections.value[1].db_type = 'gaussdb'
      assert.equal('dameng_write_strategy' in p.dataMigrationRequest(), false)
      p.connections.value[1].db_type = 'dameng'
      assert.equal(p.dataMigrationRequest().dameng_write_strategy, 'batch')
    } finally { scope.stop() }
  }
})

test('changing to schema only, another connection or another source database clears the single-scan selection', () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value[1].db_type = 'gaussdb'
    for (const [obj, field, value] of [
      [p.dataMigrate, 'content', 'schema_only'],
      [p.connections.value[1], 'db_type', 'postgres'],
      [p.connections.value[0], 'db_type', 'oracle'],
      [p.dataMigrate, 'srcConnId', undefined],
      [p.dataMigrate, 'dstConnId', undefined],
    ]) {
      const original = obj[field]
      p.dataMigrate.mysqlReadStrategy = 'stream'
      obj[field] = value
      assert.equal(p.canSelectMySQLReadStrategy.value, false)
      assert.equal(p.dataMigrate.mysqlReadStrategy, 'offset')
      assert.equal('mysql_read_strategy' in p.dataMigrationRequest(), false)
      obj[field] = original
      assert.equal(p.canSelectMySQLReadStrategy.value, true)
    }
    p.dataMigrate.mysqlReadStrategy = 'stream'
    p.dataMigrate.srcDatabase = 'another_source'
    assert.equal('mysql_read_strategy' in p.dataMigrationRequest(), false)
  } finally { scope.stop() }
})

test('task detail renders saved stream settings and legacy pagination', async () => {
  const detail = parse(readFileSync(new URL('../src/views/DataMigrationJobDetailView.vue', import.meta.url), 'utf8'))
  const params = detail.descriptor.template.content.split('<h2>执行参数</h2>')[1].match(/<dl[\s\S]*?<\/dl>/)[0]
  const render = new Function('Vue', compile(params, { mode: 'function' }).code)(Vue)
  const job = { src_db_type: 'mysql', dst_db_type: 'gaussdb' }
  async function html(fields) {
    return renderToString(Vue.createSSRApp({ render: () => render({ job: { ...job, ...fields }, pgFamilyJob: migrationReportUtils.isPGFamilyJob({ ...job, ...fields }), ...connectionDatabaseUtils, yesNo: value => value ? '是' : '否' }, []) }))
  }
  assert.match(await html({ migrate_content: 'both' }), /级联删除（使用 CASCADE）/)
  assert.match(await html({ migrate_content: 'schema_only', restrict_table_drop: true, batch_id: 'batch' }), /非级联删除（不使用 CASCADE）/)
  assert.match(await html({ migrate_content: 'both', migrate_mode: 'include' }), /非级联删除（不使用 CASCADE）/)
  for (const fields of [{ migrate_objects: 'views' }, { migrate_content: 'data_only' }, { dst_db_type: 'dameng' }]) {
    assert.doesNotMatch(await html({ migrate_content: 'both', ...fields }), /目标表删除方式/)
  }
  const pgDetails = await html({ src_db_type: 'kingbase', dst_db_type: 'highgo', migrate_objects: 'functions', routine_names: ['Calc(integer, text)', 'Calc(text)'] })
  assert.match(pgDetails, /Calc\(integer, text\)、Calc\(text\)/)
  assert.doesNotMatch(pgDetails, /覆盖同名表|字符按长度映射/)
  assert.match(await html({ src_db_type: 'gaussdb', dst_db_type: 'postgres', migrate_content: 'both' }), /覆盖同名表/)
  const native = await html({ dst_db_type: 'mysql', mysql_native: true, mysql_read_strategy: 'stream', batch_id: 'batch' })
  assert.match(native, /单次扫描（静态源库）/)
  assert.match(native, /表内写入并发数/)
  assert.match(native, /覆盖同名表/)
  assert.doesNotMatch(native, /字符按长度映射|NVARCHAR2|修改对象 Owner/)
  const legacy = await html({ dst_db_type: 'mysql' })
  assert.match(legacy, /分页读取（OFFSET）/)
  assert.doesNotMatch(legacy, /覆盖同名表/)
  const oracle = await html({ src_db_type: 'oracle', oracle_read_strategy: 'stream' })
  assert.match(oracle, /字段长度放大倍数<\/dt><dd>1 倍/)
  const scaled = await html({ src_db_type: 'oracle', batch_id: 'batch', char_length_multiplier: 4, scale_fixed_char: true })
  assert.match(scaled, /字段长度放大倍数<\/dt><dd>4 倍/)
  assert.match(scaled, /同时放大定长 CHAR<\/dt><dd>是/)
  for (const fields of [{ migrate_objects: 'indexes' }, { migrate_content: 'data_only' }, { dst_db_type: 'dameng' }]) {
    assert.doesNotMatch(await html({ src_db_type: 'oracle', ...fields }), /字段长度放大/)
  }
  assert.match(oracle, /Oracle 普通表读取方式[\s\S]*单次扫描（源库已停写）/)
  assert.match(oracle, /每次提交行数/)
  assert.match(oracle, /表内写入并发数/)
  assert.match(await html({ src_db_type: 'oracle' }), /Oracle 普通表读取方式[\s\S]*分页读取/)
  for (const fields of [{ dst_db_type: 'postgres' }, { batch_id: 'batch' }, { migrate_objects: 'indexes' }, { migrate_content: 'schema_only' }]) {
    assert.doesNotMatch(await html({ src_db_type: 'oracle', ...fields }), /Oracle 普通表读取方式/)
  }
  assert.match(await html({ dst_db_type: 'dameng', dameng_write_strategy: 'batch' }), /批量写入/)
  assert.match(await html({ dst_db_type: 'dameng' }), /逐行写入/)
  assert.doesNotMatch(await html({ dst_db_type: 'dameng', src_db_type: 'dameng' }), /达梦普通表写入方式/)
  assert.doesNotMatch(await html({ dst_db_type: 'dameng', batch_id: 'batch' }), /达梦普通表写入方式/)
  assert.doesNotMatch(await html({ dst_db_type: 'dameng', batch_id: 'batch', dameng_write_strategy: '' }), /达梦普通表写入方式/)
  assert.match(await html({ dst_db_type: 'dameng', batch_id: 'batch', dameng_write_strategy: 'batch' }), /达梦普通表写入方式[\s\S]*批量写入/)
  assert.match(await html({ dst_db_type: 'dameng', batch_id: 'batch', dameng_write_strategy: 'row' }), /达梦普通表写入方式[\s\S]*逐行写入/)
  assert.match(await html({ mysql_read_strategy: 'stream' }), /单次扫描（静态源库）/)
  for (const fields of [{}, { mysql_read_strategy: '' }, { mysql_read_strategy: 'offset' }]) {
    assert.match(await html(fields), /分页读取（OFFSET）/)
  }
  for (const fields of [{ dst_db_type: 'postgres' }, { batch_id: 'batch' }, { migrate_objects: 'indexes' }]) {
    assert.doesNotMatch(await html(fields), /普通表读取方式/)
  }
})

test('Dameng native confirmation explains default conflict blocking and optional overwrite', async () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value[0].db_type = 'dameng'
    p.connections.value[1].db_type = 'dameng'
    p.dataMigrate.srcDatabase = 'MixedOwner'
    await Vue.nextTick()
    p.requestDataMigration()
    const blocked = await renderConfirmation(p)
    assert.match(blocked.html, /Schema 全部对象 \+ 数据/)
    assert.match(blocked.html, /整个 Schema：MixedOwner/)
    assert.match(blocked.html, /发现冲突将阻止迁移/)
    assert.doesNotMatch(blocked.html, /现有数据会丢失/)
    assert.equal(blocked.modalProps.okButtonProps.status, 'normal')
    p.dataMigrate.overwriteExisting = true
    const overwrite = await renderConfirmation(p)
    assert.match(overwrite.html, /计划内的目标同名对象/)
    assert.match(overwrite.html, /删除后重建/)
    assert.equal(overwrite.modalProps.okButtonProps.status, 'danger')
  } finally { scope.stop() }
})

test('opening and dismissing confirmation preserves existing configuration, logs and report', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks } = scope.run(() => page())
    Object.assign(p.dataMigrate, { finished: true, logs: ['old log'], currentJobId: 'old-job' })
    await Vue.nextTick()
    const before = JSON.stringify(p.dataMigrate)
    p.requestDataMigration()
    assert.equal(p.dataMigrationConfirmVisible.value, true)
    assert.equal(p.canStartMigration.value, false)
    p.requestDataMigration()
    assert.equal(JSON.stringify(p.dataMigrate), before)
    // Cancel, close and Escape all update the modal's visible model without launching.
    p.dataMigrationConfirmVisible.value = false
    await p.confirmDataMigration()
    assert.equal(JSON.stringify(p.dataMigrate), before)
    assert.equal(starts.length, 0)
    assert.equal(checks.length, 0)
    assert.equal(p.canStartMigration.value, true)
  } finally { scope.stop() }
})

test('confirmation submits once and blocks repeated clicks while the request or job is running', async () => {
  const scope = Vue.effectScope()
  try {
    let resolveStart, notifyStart, copied
    let now = 1000
    const reachedStart = new Promise(resolve => { notifyStart = resolve })
    const { p, starts, checks } = scope.run(() => page({
      clock: { now: () => now },
      start: () => { notifyStart(); return new Promise(resolve => { resolveStart = resolve }) },
      copyText: async text => { copied = text },
    }))
    p.requestDataMigration()
    const pending = p.confirmDataMigration()
    assert.equal(p.dataMigrationConfirmVisible.value, false)
    assert.equal(p.dataMigrationStarting.value, true)
    assert.deepEqual([...p.dataMigrate.logs], ['[INFO] 正在提交迁移任务…'])
    assert.equal(p.dataMigrate.currentJobId, '', 'submission feedback precedes the task ID and log stream')
    await reachedStart
    assert.deepEqual([...p.dataMigrate.logs], ['[INFO] 正在提交迁移任务…'])
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.equal(starts.length, 1)
    now += 35.6
    resolveStart({ data: { job_id: 'new-job' } })
    await pending
    assert.equal(p.dataMigrationStarting.value, false)
    assert.equal(p.dataMigrate.currentJobId, 'new-job')
    assert.equal(p.dataMigrate.logs.at(-1), '[INFO] 迁移任务已创建，耗时 36ms，正在连接日志流…')
    p.copyLogs()
    assert.equal(copied, p.dataMigrate.logs.join('\n'))
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 0)
    assert.equal(p.canStartMigration.value, false)
  } finally { scope.stop() }
})

test('MySQL to Xugu confirmation submits directly and shows task preflight in the job log stream', async () => {
  const scope = Vue.effectScope()
  try {
    let resolveStart, receiveLog
    let streamClosed = false
    const streamJobs = []
    const { p, starts, checks } = scope.run(() => page({
      start: () => new Promise(resolve => { resolveStart = resolve }),
      preflight: async () => assert.fail('Xugu preflight belongs to the submitted job'),
      createEventSource: jobID => {
        streamJobs.push(jobID)
        return {
          addEventListener(event, listener) {
            assert.equal(event, 'message')
            receiveLog = data => listener({ data })
          },
          close() { streamClosed = true },
        }
      },
    }))
    p.connections.value[1].db_type = 'xugu'
    p.requestDataMigration()
    assert.equal(p.dataMigrationConfirmVisible.value, true)
    assert.equal(starts.length, 0)
    assert.match((await renderConfirmation(p)).html, /虚谷可能移除 CHAR \/ VARCHAR 字符值及列默认值末尾的半角空格/)
    const pending = p.confirmDataMigration()
    assert.equal(starts.length, 1)
    assert.equal('xugu_trim_trailing_spaces' in starts[0], false)
    assert.equal(checks.length, 0)
    assert.equal(p.dataMigrationChecking.value, false)
    assert.deepEqual([...p.dataMigrate.logs], ['[INFO] 正在提交迁移任务…'])
    assert.equal(p.dataMigrate.currentJobId, '')
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.equal(starts.length, 1)
    resolveStart({ data: { job_id: 'xugu-job' } })
    await pending
    assert.deepEqual(streamJobs, ['xugu-job'])
    assert.equal(p.dataMigrate.running, true)
    assert.match(p.dataMigrate.logs.at(-1), /迁移任务已创建/)
    const progress = '[INFO] 正在检查虚谷分区兼容性'
    receiveLog(progress)
    assert.equal(p.dataMigrate.logs.at(-1), progress)
    receiveLog('[STREAM_END]')
    assert.equal(p.dataMigrate.running, false)
    assert.equal(p.dataMigrate.finished, true)
    assert.equal(p.dataMigrate.currentJobId, 'xugu-job')
    assert.equal(streamClosed, true)
    assert.equal(checks.length, 0)
  } finally { scope.stop() }
})

test('only MySQL to Xugu shows the trailing-space notice for the selected content', async () => {
  assert.doesNotMatch(descriptor.template.content, /允许去除尾部空格/)
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value[1].db_type = 'xugu'
    for (const [content, values] of [
      ['both', '字符值及列默认值'],
      ['schema_only', '列默认值'],
      ['data_only', '字符值'],
    ]) {
      p.dataMigrate.content = content
      const { html } = await renderConfirmation(p)
      assert.ok(html.includes(`虚谷可能移除 CHAR / VARCHAR ${values}末尾的半角空格`), content)
      assert.equal('xugu_trim_trailing_spaces' in p.dataMigrationRequest(), false, content)
    }
    p.connections.value[1].db_type = 'postgres'
    assert.doesNotMatch((await renderConfirmation(p)).html, /半角空格/)
  } finally { scope.stop() }
})

test('object migration shows submission feedback while awaiting the task ID', async () => {
  const scope = Vue.effectScope()
  try {
    let resolveStart
    const { p } = scope.run(() => page({ objectStart: () => new Promise(resolve => { resolveStart = resolve }) }))
    Object.assign(p.objMigrate, { srcConnId: 1, dstConnId: 2, dstSchema: 'public', selected: ['MixedTable'], objects: ['indexes'] })
    const pending = p.startObjectMigration()
    assert.equal(p.objMigrate.running, true)
    assert.match(p.objMigrate.logs[0], /正在提交迁移任务/)
    assert.equal(p.objMigrate.currentJobId, '')
    resolveStart({ data: { job_id: 'object-job' } })
    await pending
    assert.equal(p.objMigrate.currentJobId, 'object-job')
    assert.match(p.objMigrate.logs.at(-1), /迁移任务已创建/)
  } finally { scope.stop() }
})

test('PG/Oracle submits after confirmation and a blocked job allows another attempt', async () => {
  const scope = Vue.effectScope()
  try {
    let receiveLog
    const { p, starts, checks } = scope.run(() => page({
      createEventSource: () => ({
        addEventListener(_, listener) { receiveLog = data => listener({ data }) },
        close() {},
      }),
    }))
    p.connections.value[0].db_type = 'postgres'
    p.connections.value[1].db_type = 'oracle'
    await Vue.nextTick()
    p.requestDataMigration()
    assert.equal(checks.length, 0)
    await p.confirmDataMigration()
    assert.equal(checks.length, 0)
    assert.equal(starts.length, 1)
    receiveLog('[ERROR] 迁移预检未通过')
    receiveLog('[STREAM_END]')
    assert.equal(p.canStartMigration.value, true)
    assert.equal(p.dataMigrate.logs.at(-1), '[ERROR] 迁移预检未通过')
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.equal(checks.length, 0)
    assert.equal(starts.length, 2)
  } finally { scope.stop() }
})

test('PG to MySQL confirmation warns about overwrite and source writes and only starts when confirmed', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks } = scope.run(() => page())
    p.connections.value[0].db_type = 'postgres'
    p.connections.value[1].db_type = 'mysql'
    await Vue.nextTick()
    for (const content of ['both', 'schema_only', 'data_only']) {
      p.dataMigrate.content = content
      p.requestDataMigration()
      const { html } = await renderConfirmation(p)
      assert.match(html, /请在迁移和校验期间停止源库写入及结构变更/)
      assert.equal(html.includes('现有数据会丢失'), content !== 'data_only')
      p.dataMigrationConfirmVisible.value = false
      await p.confirmDataMigration()
      assert.equal(starts.length, 0)
      assert.equal(checks.length, 0)
    }
    p.requestDataMigration()
    await Promise.all([p.confirmDataMigration(), p.confirmDataMigration()])
    assert.equal(checks.length, 0)
    assert.equal(starts.length, 1)
    assert.equal(p.dataMigrate.currentJobId, 'new-job')
    assert.doesNotMatch(p.dataMigrate.logs.join('\n'), /预检|正在检查迁移条件/)
  } finally { scope.stop() }
})

test('a failed start releases the submission guard and can be retried with confirmation', async () => {
  const scope = Vue.effectScope()
  try {
    let fail = true, now = 0
    const { p, starts } = scope.run(() => page({
      clock: { now: () => now },
      start: async () => {
        now += fail ? 41 : 12
        if (fail) throw new Error('connection unavailable')
        return { data: { job_id: 'retried-job' } }
      },
    }))
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.equal(p.dataMigrate.finished, true)
    assert.equal(p.dataMigrate.logs.at(-1), '[ERROR] 启动失败: connection unavailable，耗时 41ms')
    assert.equal(p.canStartMigration.value, true)
    fail = false
    now += 1000
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.equal(starts.length, 2)
    assert.equal(p.dataMigrate.currentJobId, 'retried-job')
    assert.equal(p.dataMigrate.logs[0], '[INFO] 正在提交迁移任务…')
    assert.equal(p.dataMigrate.logs.at(-1), '[INFO] 迁移任务已创建，耗时 12ms，正在连接日志流…')
  } finally { scope.stop() }
})

test('MongoDB is only a single-migration target and accepts an explicit database without target schema', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const { p } = scope.run(() => page())
  const mongo = { id: 3, db_type: 'mongodb', host: 'm1', port: 27017, database: '', mongo_replica_set: 'rs0',
    mongo_seeds: 'm2:27017,m3:27017', mongo_tls: true, mongo_auth_source: 'admin', username: 'migration' }
  p.connections.value.push(mongo)
  assert.equal(p.dataTargetConnections.value.some(c => c.id === 3), false)
  p.supportedPairs.value = [{ source: 'mysql', target: 'mongodb', supports_view_migration: false }]
  assert.equal(p.dataTargetConnections.value.some(c => c.id === 3), true)
  assert.equal(p.srcConnections.value.some(c => c.id === 3), false)
  assert.equal(p.pgConnections.value.some(c => c.id === 3), false)
  p.dataMigrate.dstConnId = 3
  p.checkPairSupport()
  await p.loadDstSchemas(3)
  assert.equal(p.dataMigrate.dstSchema, '')
  assert.equal(p.canStartMigration.value, false)
  p.connections.value[2].database = 'orders'
  assert.equal(p.canStartMigration.value, true)
  assert.equal(p.dataMigrate.mongoWriteMode, 'protect')
  p.dataMigrate.mongoWriteMode = 'overwrite'
  p.connections.value[2].database = 'other'
  assert.equal(p.dataMigrate.mongoWriteMode, 'protect')
  assert.deepEqual({ ...p.dataMigrationRequest().mongo_expected_target }, {
    host: 'm1', port: 27017, database: 'other', mongo_replica_set: 'rs0', mongo_seeds: 'm2:27017,m3:27017', mongo_tls: true,
  })
  p.dataMigrate.dstConnId = 2
  assert.equal('mongo_write_mode' in p.dataMigrationRequest(), false)
  assert.equal('mongo_expected_target' in p.dataMigrationRequest(), false)
})

test('MongoDB manual preview and launch share the Mongo-only request and invalidate old checks', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const plan = { ready: false, write_mode: 'append', database: 'target_db', tables: [{ table: '商品', status: 'ready' }, { table: 'Audit', status: 'blocked' }] }
  const { p, starts, checks, errors } = scope.run(() => page({ preflight: () => ({ data: { ready: false, mongo_preflight: plan } }) }))
  p.connections.value[1].db_type = 'mongodb'
  Object.assign(p.dataMigrate, { mode: 'include', filter: '  , ', dstSchema: '', content: 'schema_only', lowerCaseNames: true, changeOwner: true, validateData: true })
  await Vue.nextTick()
  p.requestDataMigration()
  assert.equal(p.dataMigrationConfirmVisible.value, false)
  p.dataMigrate.filter = '商品,Order.*,Audit'
  p.dataMigrate.mongoWriteMode = 'append'
  await Vue.nextTick()
  await p.runPGCheck('data')
  assert.equal(p.mongoCheck.value.tables[1].status, 'blocked')
  assert.equal(starts.length, 0)
  assert.deepEqual(structuredClone(checks[0]), { src_conn_id: 1, dst_conn_id: 2, src_database: 'source_db', migrate_content: 'both',
    mongo_expected_target: { host: 'target', port: 5432, database: 'target_db', mongo_replica_set: '', mongo_seeds: '', mongo_tls: false },
    migrate_mode: 'include', table_filter: '商品,Order.*,Audit', mongo_write_mode: 'append', page_size: 1000, max_parallel: 4 })
  p.dataMigrate.mongoWriteMode = 'overwrite'
  await Vue.nextTick()
  assert.equal(p.mongoCheck.value, null)
  p.dataMigrate.mongoWriteMode = 'append'
  p.requestDataMigration()
  await Promise.all([p.confirmDataMigration(), p.confirmDataMigration()])
  assert.equal(starts.length, 1)
  assert.equal(checks.length, 1)
  assert.deepEqual(starts[0], checks[0])
  assert.deepEqual(errors, [])
})

test('MongoDB confirms the selected write mode and reserves the destructive warning for replacement', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const { p, starts, checks } = scope.run(() => page())
  p.connections.value[1].db_type = 'mongodb'
  p.dataMigrate.dstSchema = ''
  for (const [mode, status, warning] of [
    ['protect', 'normal', /同名集合会阻止该表/],
    ['append', 'normal', /无主键表重复追加/],
    ['overwrite', 'danger', /原有数据、索引和集合配置会被替换/],
  ]) {
    p.dataMigrate.mongoWriteMode = mode
    p.requestDataMigration()
    const { html, modalProps } = await renderConfirmation(p)
    assert.equal(modalProps.okButtonProps.status, status)
    assert.match(html, /target_db/)
    assert.match(html, warning)
    assert.doesNotMatch(html, /目标 Schema|被删除重建/)
    p.dataMigrationConfirmVisible.value = false
  }
  p.requestDataMigration()
  await p.confirmDataMigration()
  assert.equal(checks.length, 0)
  assert.equal(starts.length, 1)
  assert.equal(starts[0].mongo_write_mode, 'overwrite')
})

test('PG family table confirmation protects existing tables and submits once without a separate preflight', async () => {
  const scope = Vue.effectScope()
  try {
    const { p, starts, checks } = scope.run(() => page())
    p.connections.value[0].db_type = 'kingbase'
    p.supportedPairs.value = [{ source: 'kingbase', target: 'postgres', supports_triggers: true, supports_routines: true }]
    await Vue.nextTick()
    p.requestDataMigration()
    const initial = await renderConfirmation(p)
    assert.equal(initial.modalProps.okButtonProps.status, 'normal')
    assert.match(initial.html, /保留并跳过冲突表/)
    assert.doesNotMatch(initial.html, /现有数据会丢失/)
    assert.equal(p.dataMigrationRequest().migrate_triggers, true)
    assert.equal(p.dataMigrationRequest().migrate_routines, true)
    assert.equal(p.dataMigrationRequest().change_owner, false)
    assert.equal(p.dataMigrationRequest().lower_case_names, false)
    p.dataMigrationConfirmVisible.value = false
    p.dataMigrate.overwriteExisting = true
    p.requestDataMigration()
    const overwrite = await renderConfirmation(p)
    assert.equal(overwrite.modalProps.okButtonProps.status, 'danger')
    assert.match(overwrite.html, /现有数据会丢失/)
    p.dataMigrate.dstSchema = 'another_schema'
    await Vue.nextTick()
    assert.equal(p.dataMigrate.overwriteExisting, false)
    assert.equal(p.dataMigrationConfirmVisible.value, false)
    Object.assign(p.dataMigrate, { mode: 'include', filter: 'Orders', overwriteExisting: true, migrateTriggers: false, migrateRoutines: false, changeOwner: true, lowerCaseNames: true })
    p.requestDataMigration()
    await Promise.all([p.confirmDataMigration(), p.confirmDataMigration()])
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 0)
    assert.equal(starts[0].migrate_mode, 'include')
    assert.equal(starts[0].table_filter, 'Orders')
    assert.equal(starts[0].target_schema, 'another_schema')
    assert.equal(starts[0].overwrite_existing, true)
    assert.equal(starts[0].migrate_routines, false)
    assert.equal(starts[0].migrate_triggers, false)
    assert.equal(starts[0].change_owner, true)
    assert.equal(starts[0].lower_case_names, true)
  } finally { scope.stop() }
})

test('PG family data-only mode clears structural options and describes append and sequence calibration', async () => {
  const scope = Vue.effectScope()
  try {
    const { p } = scope.run(() => page())
    p.connections.value[0].db_type = 'postgres'
    p.supportedPairs.value = [{ source: 'postgres', target: 'postgres', supports_triggers: true, supports_routines: true }]
    await Vue.nextTick()
    Object.assign(p.dataMigrate, { overwriteExisting: true, changeOwner: true, distributed: true, content: 'data_only' })
    await Vue.nextTick()
    const request = p.dataMigrationRequest()
    for (const key of ['overwrite_existing', 'change_owner', 'distributed', 'migrate_routines', 'migrate_triggers']) assert.equal(request[key], false, key)
    p.requestDataMigration()
    const { html, modalProps } = await renderConfirmation(p)
    assert.match(html, /追加到目标表/)
    assert.match(html, /序列.*校准/)
    assert.equal(modalProps.okButtonProps.status, 'normal')
    p.dataMigrate.content = 'schema_only'
    await Vue.nextTick()
    assert.equal(p.dataMigrationRequest().migrate_routines, true)
    assert.equal(p.dataMigrationRequest().migrate_triggers, true)
    assert.equal(p.dataMigrationRequest().overwrite_existing, false)
  } finally { scope.stop() }
})

test('MySQL native confirmation preserves names, protects tables, and starts once with matching options', async () => {
  for (const content of ['both', 'schema_only', 'data_only']) {
    const scope = Vue.effectScope()
    try {
      const { p, starts, checks } = scope.run(() => page())
      p.supportedPairs.value = [{ source: 'mysql', target: 'mysql', supports_triggers: true }]
      p.connections.value[1].db_type = 'mysql'
      Object.assign(p.dataMigrate, { content, mode: 'include', filter: 'Orders', dstSchema: 'app' })
      await Vue.nextTick()
      const request = p.dataMigrationRequest()
      assert.equal(request.lower_case_names, false)
      assert.equal(request.overwrite_existing, false)
      assert.equal(request.migrate_triggers, content !== 'data_only')
      assert.equal(request.mysql_read_strategy, content === 'schema_only' ? undefined : 'stream')
      p.requestDataMigration()
      const { html, modalProps } = await renderConfirmation(p)
      assert.equal(modalProps.okButtonProps.status, 'normal')
      assert.match(html, /暂停两端写入及结构变更/)
      assert.doesNotMatch(html, /现有数据会丢失/)
      if (content === 'data_only') {
        assert.match(html, /新增行数/)
        assert.match(html, /INSERT 触发器/)
      } else {
        assert.match(html, /跳过冲突表/)
        assert.match(html, /DEFINER/)
        p.dataMigrate.overwriteExisting = true
        p.dataMigrate.migrateTriggers = false
        const overwrite = await renderConfirmation(p)
        assert.equal(overwrite.modalProps.okButtonProps.status, 'danger')
        assert.match(overwrite.html, /DROP TABLE 无法回滚/)
      }
      if (content !== 'schema_only') p.dataMigrate.mysqlReadStrategy = 'offset'
      await p.confirmDataMigration()
      assert.equal(starts.length, 1)
      assert.equal(checks.length, 0)
      assert.equal(starts[0].overwrite_existing, content !== 'data_only')
      assert.equal(starts[0].migrate_triggers, false)
      assert.equal(starts[0].mysql_read_strategy, content === 'schema_only' ? undefined : 'offset')
      assert.equal(starts[0].table_filter, 'Orders')
    } finally { scope.stop() }
  }
})

test('GBase 8a keeps existing tables and uses one submission with the exact distribution rules previewed', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const { p, starts, checks, errors } = scope.run(() => page())
  p.supportedPairs.value = [{ source: 'mysql', target: 'gbase8a', supports_routines: true }]
  p.connections.value.push({ id: 3, name: 'GBase 8a', db_type: 'gbase8a', host: 'cluster', port: 5258, database: 'warehouse' })
  p.dataMigrate.dstConnId = 3
  p.checkPairSupport()
  await p.loadDstSchemas(3)
  await Vue.nextTick()
  assert.ok(p.dataTargetConnections.value.some(c => c.id === 3))
  assert.equal(p.srcConnections.value.some(c => c.id === 3), false)
  assert.equal(p.isPGFamilyData.value || p.isMySQLNative.value, false)
  const initial = p.dataMigrationRequest()
  assert.equal(initial.target_schema, 'warehouse')
  for (const key of ['lower_case_names', 'overwrite_existing', 'distributed', 'change_owner', 'migrate_triggers', 'validate_data']) assert.equal(initial[key], false, key)
  assert.equal(initial.gbase8a_distributions, undefined)
  assert.equal(initial.intra_table_parallel, 1)
  p.requestDataMigration()
  const initialModal = await renderConfirmation(p)
  assert.match(initialModal.html, /保留并跳过冲突表/)
  assert.match(initialModal.html, /默认随机分布/)
  assert.match(initialModal.html, /整数超出目标列范围时将跳过整行/)
  assert.ok(!initialModal.html.includes('目标 Schema'))
  assert.equal(initialModal.modalProps.okButtonProps.status, 'normal')
  p.dataMigrationConfirmVisible.value = false
  p.distributions.value = [{ table: 'Orders', mode: 'hash', columns: [] }]
  p.requestDataMigration()
  assert.equal(p.dataMigrationConfirmVisible.value, false)
  assert.match(errors.at(-1), /哈希分布列/)
  p.distributions.value[0].columns = ['Tenant', 'Region']
  p.distributions.value.push({ table: 'Dictionary', mode: 'replicated', columns: ['hidden'] })
  p.dataMigrate.overwriteExisting = true
  await Vue.nextTick()
  await p.runPGCheck('data')
  assert.equal(checks.length, 1)
  p.requestDataMigration()
  const modal = await renderConfirmation(p)
  assert.equal(modal.modalProps.okButtonProps.status, 'danger')
  assert.match(modal.html, /被删除重建，现有数据会丢失/)
  assert.match(modal.html, /重建后的表将为空/)
  await p.confirmDataMigration()
  assert.equal(starts.length, 1)
  assert.equal(checks.length, 1)
  assert.equal(starts[0].overwrite_existing, true)
  assert.deepEqual(JSON.parse(JSON.stringify(starts[0].gbase8a_distributions)), {
    Orders: { mode: 'hash', columns: ['Tenant', 'Region'] }, Dictionary: { mode: 'replicated' },
  })
  assert.deepEqual(checks[0], starts[0])
})

test('GBase 8a hides structural settings for append and keeps object and view selection explicit', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const { p } = scope.run(() => page())
  p.supportedPairs.value = [{ source: 'mysql', target: 'gbase8a', supports_routines: true }]
  p.connections.value.push({ id: 3, db_type: 'gbase8a', database: 'warehouse' })
  p.dataMigrate.dstConnId = 3
  await p.loadDstSchemas(3)
  p.distributions.value = [{ table: 'orders', mode: 'hash', columns: ['id'] }]
  p.dataMigrate.overwriteExisting = true
  p.dataMigrate.content = 'data_only'
  await Vue.nextTick()
  assert.equal(p.dataMigrationRequest().overwrite_existing, false)
  assert.equal(p.dataMigrationRequest().gbase8a_distributions, undefined)
  assert.match((await renderConfirmation(p)).html, /追加到目标表/)
  p.dataMigrate.dstConnId = 2
  await Vue.nextTick()
  assert.equal(p.distributions.value.length, 0)
  const common = { srcConnId: 1, dstConnId: 3, srcDatabase: 'source_db', dstSchema: 'warehouse' }
  Object.assign(p.objMigrate, common, { objects: ['functions', 'procedures'], routineNames: ['Calc'] })
  assert.deepEqual(Array.from(p.objectTypeOptions.value, o => o.value), ['indexes', 'comments', 'functions', 'procedures'])
  const objects = p.pgRequest('objects')
  assert.equal(objects.table_names.length, 0)
  assert.equal(objects.routine_names[0], 'Calc')
  Object.assign(p.viewMigrate, common, { selected: ['v_orders'], stripViewSchemas: 'unrelated' })
  const views = p.pgRequest('views')
  assert.equal(views.view_names[0], 'v_orders')
  assert.equal(views.strip_view_schemas, undefined)
})

for (const source of ['oracle', 'postgres']) {
  test(`${source} to GBase 8a scopes the source schema and only offers supported objects`, async t => {
    const scope = Vue.effectScope()
    t.after(() => scope.stop())
    const { p, starts, checks, catalogs, errors } = scope.run(() => page())
    p.connections.value[0].db_type = source
    p.supportedPairs.value = [{ source, target: 'gbase8a', supports_view_migration: true, supports_routines: false }]
    p.connections.value.push({ id: 3, name: '8a', db_type: 'gbase8a', database: 'warehouse' })
    const common = { srcConnId: 1, dstConnId: 3, srcDatabase: 'SALES', dstSchema: 'warehouse' }
    Object.assign(p.dataMigrate, common)
    p.checkPairSupport()
    await p.loadDstSchemas(3)
    await Vue.nextTick()
    assert.equal(p.dataMigrate.unsupportedMsg, '')
    assert.equal(p.dataMigrationScopeLabel.value, '源 Schema SALES 内全部表')
    assert.equal(p.canExportRoutines.value, false)
    assert.equal(p.canSelectOracleReadStrategy.value, false)
    p.distributions.value = [{ table: 'orders', mode: 'hash', columns: ['id'] }]
    p.requestDataMigration()
    await p.confirmDataMigration()
    assert.deepEqual(errors, [])
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 0)
    const request = starts[0]
    assert.equal(request.src_database, 'SALES')
    assert.equal(request.target_schema, 'warehouse')
    assert.equal(request.gbase8a_distributions.orders.columns[0], 'id')
    assert.equal(request.migrate_triggers, false)
    assert.equal(request.validate_data, false)
    assert.equal(request.migrate_routines, undefined)

    Object.assign(p.objMigrate, common, { objects: ['functions', 'procedures', 'indexes', 'comments'] })
    Object.assign(p.viewMigrate, common, { selected: ['stale'] })
    p.vmCheckPairSupport()
    await Vue.nextTick()
    assert.ok(catalogs.some(args => args.join() === 'views,1,SALES,gbase8a'))
    assert.ok(catalogs.some(args => args.join() === 'tables,1,SALES,gbase8a'))
    assert.equal(p.vmCanMigrate.value, false)
    p.viewMigrate.selected = ['v_orders']
    assert.equal(p.vmCanMigrate.value, true)
    assert.deepEqual(Array.from(p.pgRequest('views').view_names), ['v_orders'])
    assert.deepEqual(Array.from(p.objectTypeOptions.value, o => o.value), ['indexes', 'comments'])
    assert.deepEqual(Array.from(p.pgRequest('objects').migrate_objects), ['indexes', 'comments'])
  })
}

test('GBase 8a trigger SQL export follows the table filter and blocks blank filtered requests', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const exports = []
  const { p } = scope.run(() => page({ downloadRoutines: (...args) => exports.push(args) }))
  p.connections.value[1].db_type = 'gbase8a'
  for (const mode of ['include', 'exclude', 'all']) {
    Object.assign(p.dataMigrate, { mode, filter: 'Orders,Line*' })
    await p.handleExportRoutines()
    assert.deepEqual(JSON.parse(JSON.stringify(exports.at(-1))), [1, 'source_db',
      { migrate_mode: mode, table_filter: mode === 'all' ? '' : 'Orders,Line*' }])
  }
  Object.assign(p.dataMigrate, { mode: 'exclude', filter: '' })
  await p.handleExportRoutines()
  assert.equal(exports.length, 3)
  p.connections.value[1].db_type = 'postgres'
  await p.handleExportRoutines()
  assert.equal(exports.at(-1)[2], undefined)
})
