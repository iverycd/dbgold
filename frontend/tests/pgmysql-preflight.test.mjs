import { connectionDatabaseUtils, connectionDatabaseEditors } from './helpers/connection-database.mjs'
import { migrationReportUtils } from './helpers/migration-report.mjs'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

function load(source, require) {
  const compiled = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  const context = { exports: {}, require, AbortController, FormData, Blob, performance }
  vm.runInNewContext(compiled.outputText, context)
  return context.exports
}
function page(preflight, starts, errors, options = {}) {
  const helpers = load(readFileSync(new URL('../src/utils/migrationOptions.ts', import.meta.url), 'utf8'), () => {})
  const { descriptor } = parse(readFileSync(new URL('../src/views/MigrationView.vue', import.meta.url), 'utf8'))
  return load(`${descriptor.scriptSetup.content}
    export { connections, supportedPairs, omCanMigrate, pgRequest, objectTypeOptions, objectSupportsChecks, dataMigrate, viewMigrate, vmCompatibilityGroups, objMigrate, pgChecks, pgBusy, pgExclusions, isPGPreflightSelection, runPGCheck, excludePGObject, restorePGObject, startDataMigration, handleMigrateViews, startObjectMigration, pgTaskSummaries, onPGReportLoaded, resetDataMigration, resetObjectMigration, showPGTaskResult, dataMigrateResultTab, objMigrateResultTab, dataReportPanel, objectReportPanel };`, id => {
    switch (id) {
      case 'vue': return { ...Vue, provide() {}, onMounted() {}, onUnmounted() {} }
      case 'vue-router': return { useRoute: () => ({ query: {} }), onBeforeRouteLeave() {} }
      case '@arco-design/web-vue': return { Message: { error: message => errors ? errors.push(message) : assert.fail(message), success() {}, warning: message => options.warnings?.push(message) }, Modal: {} }
      case '@/utils/connectionDatabase': return connectionDatabaseUtils
      case '@/composables/connectionDatabaseEditors': return connectionDatabaseEditors
      case '@/composables/migrationScope': return {}
      case '@/utils/migrationOptions': return helpers
      case '@/utils/migrationReport': return migrationReportUtils
      case '@/utils/clipboard': return {}
      case '@/api/schema': return {}
      case '@/api/connections': return { listConnectionViews: async () => ({ data: ['MixedObject'] }) }
      case '@/api/migration': return {
        listConnectionTables: async () => ({ data: ['MixedObject'] }),
        listConnectionRoutines: options.listConnectionRoutines ?? (async () => ({ data: [] })),
        preflightDataMigration: preflight,
        startDataMigration: options.start ?? (async request => { starts.push(request); return { data: { job_id: 'job' } } }),
        startObjectMigration: options.start ?? (async request => { starts.push(request); return { data: { job_id: 'job' } } }),
        migrateViews: options.migrateViews ?? (async request => { starts.push(request); return { data: { results: [] } } }),
        createDataMigrateEventSource: () => ({ addEventListener() {}, close() {} }),
      }
      default: throw new Error(`Unexpected import ${id}`)
    }
  })
}
async function select(p) {
  p.connections.value = [{ id: 1, db_type: 'gaussdb' }, { id: 2, db_type: 'oracle' }]
  p.dataMigrate.srcConnId = 1
  p.dataMigrate.dstConnId = 2
  p.dataMigrate.srcDatabase = 'public'
  p.dataMigrate.dstSchema = 'target'
  await Vue.nextTick()
}

for (const source of ['postgres', 'gaussdb', 'highgo', 'vastbase', 'gbase', 'seabox', 'kingbase']) {
  test(`${source} → MySQL: all three entries submit directly and leave view failures available to repair`, async () => {
    const scope = Vue.effectScope()
    try {
      const checks = [], starts = [], warnings = []
      const p = scope.run(() => page(async request => { checks.push(request); return { data: { can_start: false } } }, starts, [], {
        warnings,
        migrateViews: async request => {
          starts.push(request)
          return { data: { job_id: 'view-job', results: [{ name: 'MixedView', error: '需要目标 SQL' }] } }
        },
      }))
      p.connections.value = [{ id: 1, db_type: source }, { id: 2, db_type: 'mysql' }]
      p.supportedPairs.value = [{ source, target: 'mysql' }]
      for (const [kind, stateKey, launchKey] of [['data', 'dataMigrate', 'startDataMigration'], ['views', 'viewMigrate', 'handleMigrateViews'], ['objects', 'objMigrate', 'startObjectMigration']]) {
        const state = p[stateKey]
        Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'MixedSchema', dstSchema: 'target' })
        if (kind === 'views') state.selected = ['MixedView']
        if (kind === 'objects') Object.assign(state, { selected: ['MixedTable'], objects: ['indexes'] })
        await Vue.nextTick()
        assert.equal(p.isPGPreflightSelection(kind), false)
        await p.runPGCheck(kind)
        p.excludePGObject(kind, { kind: 'table', name: 'MixedTable' })
        assert.equal(p.pgExclusions[kind].length, 0)
        const before = starts.length
        await p[launchKey]()
        assert.equal(starts.length, before + 1)
        assert.equal(checks.length, 0)
        assert.equal(p.pgChecks[kind], null)
        assert.equal(starts.at(-1).src_database, 'MixedSchema')
        assert.equal(starts.at(-1).target_schema, 'target')
        assert.equal(starts.at(-1).excluded_objects, undefined)
        if (kind === 'views') {
          assert.equal(p.viewMigrate.jobId, 'view-job')
          assert.equal(p.viewMigrate.results[0].error, '需要目标 SQL')
          assert.equal(warnings.length, 1)
        } else {
          assert.equal(state.currentJobId, 'job')
          assert.equal(p.pgTaskSummaries.value[kind], null)
        }
      }
    } finally { scope.stop() }
  })

  test(`${source} → Oracle: data jobs preflight after submission and all entries preserve selected scope`, async () => {
    const scope = Vue.effectScope()
    try {
      const checks = [], starts = []
      const preview = { kind: 'pg_oracle', ready: false, can_start: true, check_scope: 'structure', issues: [] }
      const p = scope.run(() => page(async request => { checks.push(request); return { data: preview } }, starts))
      p.connections.value = [{ id: 1, db_type: source }, { id: 2, db_type: 'oracle' }]
      p.supportedPairs.value = [{ source, target: 'oracle', supports_check_constraints: true }]
      for (const [kind, stateKey, launchKey] of [['data', 'dataMigrate', 'startDataMigration'], ['views', 'viewMigrate', 'handleMigrateViews'], ['objects', 'objMigrate', 'startObjectMigration']]) {
        const state = p[stateKey]
        Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'MixedSchema', dstSchema: 'APP' })
        if (kind !== 'data') state.selected = ['MixedTable']
        if (kind === 'objects') state.objects = ['check_constraints']
        await Vue.nextTick()
        const before = starts.length
        const checked = checks.length
        await p[launchKey]()
        assert.equal(starts.length, before + 1)
        assert.equal(checks.length, checked + (kind === 'data' ? 0 : 1))
        assert.equal(starts.at(-1).src_database, 'MixedSchema')
        assert.equal(starts.at(-1).target_schema, 'APP')
        assert.equal(starts.at(-1).lower_case_names, false)
        assert.equal(starts.at(-1).change_owner, false)
        if (kind === 'objects') assert.deepEqual([...starts.at(-1).migrate_objects], ['check_constraints'])
        if (kind !== 'views') {
          p.onPGReportLoaded(kind, 'job', { pg_oracle_preflight: preview })
          assert.equal(p.pgTaskSummaries.value[kind].preflight.kind, 'pg_oracle')
        }
      }
    } finally { scope.stop() }
  })
}

test('CHECK object selection follows the advertised capability and is removed on target change', async () => {
  const scope = Vue.effectScope()
  try {
    const p = scope.run(() => page(async () => ({ data: { ready: true } }), []))
    p.connections.value = [{ id: 1, db_type: 'postgres' }, { id: 2, db_type: 'oracle' }, { id: 3, db_type: 'mysql' }]
    p.supportedPairs.value = [{ source: 'postgres', target: 'oracle', supports_check_constraints: true }, { source: 'postgres', target: 'mysql' }]
    Object.assign(p.objMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'APP' })
    await Vue.nextTick()
    assert.equal(p.objectSupportsChecks.value, true)
    assert.equal(p.objectTypeOptions.value.some(item => item.value === 'check_constraints'), true)
    p.objMigrate.objects = ['check_constraints', 'indexes']
    p.objMigrate.dstConnId = 3
    await Vue.nextTick()
    assert.equal(p.objectTypeOptions.value.some(item => item.value === 'check_constraints'), false)
    assert.deepEqual([...p.objMigrate.objects], ['indexes'])
  } finally { scope.stop() }
})

test('PG/Oracle carries manual preview exclusions and displays the job error without a preview for that request', async () => {
  const scope = Vue.effectScope()
  try {
    const checks = [], starts = []
    const object = { kind: 'index', table: 'Mixed', name: 'PartialIndex' }
    const issue = { object, severity: 'error', excludable: true, reason: '需要人工处理' }
    const p = scope.run(() => page(async request => {
      checks.push(request)
      return { data: { ready: false, can_start: false, issues: [issue] } }
    }, starts))
    await select(p)
    await p.runPGCheck('data')
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 0)
    p.excludePGObject('data', object)
    await Vue.nextTick()
    assert.equal(p.pgChecks.data, null)
    await p.startDataMigration()
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 1)
    assert.equal(starts[0].excluded_objects[0].name, 'PartialIndex')
    assert.equal(p.pgTaskSummaries.value.data, null)
    p.onPGReportLoaded('data', 'job', { pg_oracle_preflight: { ready: false, can_start: false, issues: [issue] } })
    assert.equal(p.pgTaskSummaries.value.data.preview, null)
    assert.equal(p.pgTaskSummaries.value.data.preflight.issues[0].reason, '需要人工处理')
    p.dataMigrate.srcDatabase = 'different_schema'
    await Vue.nextTick()
    assert.equal(p.pgExclusions.data.length, 0)
    assert.equal(p.pgChecks.data, null)
    assert.equal(p.pgTaskSummaries.value.data, null)
  } finally { scope.stop() }
})

test('changing migration configuration cancels pending checks and discards late results', async () => {
  const scope = Vue.effectScope()
  try {
    let resolve, signal
    const p = scope.run(() => page((_, s) => { signal = s; return new Promise(r => { resolve = r }) }, []))
    await select(p)
    const pending = p.runPGCheck('data')
    p.dataMigrate.lowerCaseNames = !p.dataMigrate.lowerCaseNames
    await Vue.nextTick()
    assert.equal(signal.aborted, true)
    resolve({ data: { ready: true } })
    await pending
    assert.equal(p.pgChecks.data, null)
  } finally { scope.stop() }
})

for (const [kind, stateKey, launchKey] of [
  ['data', 'dataMigrate', 'startDataMigration'],
  ['views', 'viewMigrate', 'handleMigrateViews'],
  ['objects', 'objMigrate', 'startObjectMigration'],
]) {
  test(`${kind}: manual partial checks and launch behavior respect workflow scope`, async () => {
    const scope = Vue.effectScope()
    try {
      let allowed = true
      const checks = [], starts = []
      const p = scope.run(() => page(async request => {
        checks.push(request)
        return { data: { ready: false, can_start: allowed, partition_preflight: { can_start: true, tables: [] } } }
      }, starts))
      await select(p)
      Object.assign(p[stateKey], { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
      if (kind !== 'data') p[stateKey].selected = ['Mixed']
      if (kind === 'objects') p[stateKey].objects = ['indexes']
      await Vue.nextTick()
      await p.runPGCheck(kind)
      await p[launchKey]()
      assert.equal(starts.length, 1)
      assert.equal(checks.length, 1, 'a partial successful check is reused')
      allowed = false
      await p.runPGCheck(kind)
      await p[launchKey]()
      assert.equal(starts.length, kind === 'data' ? 2 : 1)
    } finally { scope.stop() }
  })

  test(`${kind}: launch reuses a successful preview only while configuration is unchanged`, async () => {
    const scope = Vue.effectScope()
    try {
      const checks = [], starts = []
      const p = scope.run(() => page(async request => { checks.push(request); return { data: { ready: true } } }, starts))
      await select(p)
      const state = p[stateKey]
      Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
      if (kind !== 'data') state.selected = ['Mixed']
      if (kind === 'objects') state.objects = ['indexes']
      await Vue.nextTick()
      await p.runPGCheck(kind)
      await p[launchKey]()
      assert.equal(checks.length, 1, 'launch must not repeat the successful preview')
      assert.equal(starts.length, 1)
      // Change options and launch in the same tick, before watchers have run.
      state.lowerCaseNames = !state.lowerCaseNames
      await p[launchKey]()
      const changedOptionChecks = kind === 'data' ? 1 : 2
      assert.equal(checks.length, changedOptionChecks)
      assert.equal(starts.length, 2)
      await p.runPGCheck(kind)
      assert.equal(checks.length, changedOptionChecks + 1, 'manual recheck always sends a request')
      await p[launchKey]()
      assert.equal(checks.length, changedOptionChecks + 1)
      assert.equal(starts.length, 3)
    } finally { scope.stop() }
  })
}

test('excluding and restoring an object invalidates a previously successful preview', async () => {
  const scope = Vue.effectScope()
  try {
    const checks = [], starts = []
    const p = scope.run(() => page(async request => { checks.push(JSON.parse(JSON.stringify(request))); return { data: { ready: true } } }, starts))
    await select(p)
    await p.runPGCheck('data')
    const object = { kind: 'index', table: 'Mixed', name: 'PartialIndex' }
    p.excludePGObject('data', object)
    await p.startDataMigration()
    assert.equal(checks.length, 1)
    assert.equal(starts[0].excluded_objects.length, 1)
    p.restorePGObject('data', object)
    await p.startDataMigration()
    assert.equal(checks.length, 1)
    assert.equal(starts[1].excluded_objects.length, 0)
  } finally { scope.stop() }
})

test('a failed manual recheck cannot leave a previous successful result reusable', async () => {
  const scope = Vue.effectScope()
  try {
    let count = 0
    const starts = [], errors = []
    const p = scope.run(() => page(async () => {
      count++
      if (count > 1) throw new Error('connection unavailable')
      return { data: { ready: true } }
    }, starts, errors))
    await select(p)
    await p.runPGCheck('data')
    await p.runPGCheck('data')
    assert.equal(p.pgChecks.data, null)
    await p.startDataMigration()
    assert.equal(count, 2)
    assert.equal(starts.length, 1)
    assert.equal(errors.length, 1)
  } finally { scope.stop() }
})

test('batch request serializes exclusions under the intended Excel row', () => {
  const requests = []
  const api = load(readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8'), () => ({ default: { post: (url, data) => requests.push({ url, data }) } }))
  const exclusions = { 2: [{ kind: 'view', name: 'ComplexView' }], 3: [{ kind: 'routine', name: 'OldRoutine()' }] }
  api.startBatch(new Blob(['fixture']), [], { excluded_objects_by_row: exclusions })
  assert.deepEqual(JSON.parse(requests[0].data.get('excluded_objects_by_row')), exclusions)
})

test('batch exclusion menu limits routine signatures to PG family rows', () => {
  const { descriptor } = parse(readFileSync(new URL('../src/views/BatchMigrationView.vue', import.meta.url), 'utf8'))
  const scope = Vue.effectScope()
  try {
    const page = scope.run(() => load(`${descriptor.scriptSetup.content}\nexport { exclusionKinds, rowExclusionKinds, validateResult, batchObjectDraft, options, addBatchObjectExclusion };`, id => {
      if (id === 'vue') return { ...Vue, onUnmounted() {} }
      if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
      if (id === '@/utils/migrationOptions') return { defaultBatchOwnerOptions: () => ({}) }
      return {}
    }))
    const kinds = new Set(page.exclusionKinds.map(option => option.value))
    page.validateResult.value = { rows: [
      { row_num: 2, src_db_type: 'postgres', dst_db_type: 'mysql', supported: true },
      { row_num: 3, src_db_type: 'kingbase', dst_db_type: 'gaussdb', supported: true },
    ] }
    page.batchObjectDraft.row = 3
    assert.equal(page.rowExclusionKinds.value.some(kind => kind.value === 'function'), true)
    assert.equal(page.rowExclusionKinds.value.some(kind => kind.value === 'procedure'), true)
    assert.equal(page.rowExclusionKinds.value.some(kind => kind.value === 'view'), false)
    Object.assign(page.batchObjectDraft, { kind: 'function', name: 'Calc(integer, text)' })
    page.addBatchObjectExclusion()
    assert.equal(page.options.excluded_objects_by_row[3][0].name, 'Calc(integer, text)')
    assert.equal(page.options.excluded_objects_by_row[2], undefined)
    page.batchObjectDraft.row = 2
    assert.equal(page.batchObjectDraft.kind, 'table')
    assert.equal(page.rowExclusionKinds.value.some(kind => kind.value === 'function'), false)
    assert.equal(kinds.has('routine'), false)
    assert.equal(kinds.has('view'), true)
    assert.equal(kinds.has('table'), true)
  } finally { scope.stop() }
})

for (const [kind, stateKey, launchKey] of [
  ['data', 'dataMigrate', 'startDataMigration'],
  ['objects', 'objMigrate', 'startObjectMigration'],
]) {
  test(`${kind}: a failed new launch cannot display the previous job report`, async () => {
    const scope = Vue.effectScope()
    try {
      const starts = []
      const p = scope.run(() => page(async () => ({ data: { ready: true } }), starts))
      await select(p)
      const state = p[stateKey]
      Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
      if (kind === 'objects') Object.assign(state, { selected: ['Orders'], objects: ['indexes'] })
      await p[launchKey]()
      assert.equal(state.currentJobId, 'job')
      Object.assign(state, { finished: true, running: false })
      starts.push = () => { throw new Error('launch unavailable') }
      await p[launchKey]()
      assert.equal(state.currentJobId, '')
      assert.equal(state.finished, true)
      assert.match(state.logs.at(-1), /launch unavailable/)
    } finally { scope.stop() }
  })
}

for (const [kind, stateKey, launchKey, resetKey, tabKey, panelKey] of [
  ['data', 'dataMigrate', 'startDataMigration', 'resetDataMigration', 'dataMigrateResultTab', 'dataReportPanel'],
  ['objects', 'objMigrate', 'startObjectMigration', 'resetObjectMigration', 'objMigrateResultTab', 'objectReportPanel'],
]) {
  test(`${kind}: summary waits for the job, uses its saved preflight, and resets with configuration`, async () => {
    const scope = Vue.effectScope()
    try {
      let resolveStart
      const preview = { ready: true, issues: [{ severity: 'warning' }], check_scope: 'structure' }
      const p = scope.run(() => page(async () => ({ data: preview }), [], [], {
        start: () => new Promise(resolve => { resolveStart = resolve }),
      }))
      await select(p)
      const state = p[stateKey]
      Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
      if (kind === 'objects') Object.assign(state, { selected: ['Orders'], objects: ['indexes'] })
      await Vue.nextTick()
      await p.runPGCheck(kind)
      const start = p[launchKey]()
      while (!resolveStart) await Vue.nextTick()
      assert.equal(p.pgTaskSummaries.value[kind], null, 'pending start keeps the full preview')
      resolveStart({ data: { job_id: 'first-job' } })
      await start
      assert.equal(p.pgTaskSummaries.value[kind].preview.ready, true)
      assert.equal(p.pgTaskSummaries.value[kind].preflight, null, 'running or missing report uses the page result')
      // Completion/cancellation alone must not invent a backend preflight result.
      Object.assign(state, { running: false, finished: true })
      assert.equal(p.pgTaskSummaries.value[kind].preflight, null)
      const failure = { ready: false, issues: [{ severity: 'error' }, { severity: 'error' }] }
      p.onPGReportLoaded(kind, 'old-job', { preflight: failure })
      assert.equal(p.pgTaskSummaries.value[kind].preflight, null)
      p.onPGReportLoaded(kind, 'first-job', { preflight: failure })
      assert.equal(p.pgTaskSummaries.value[kind].preflight.ready, false)
      assert.equal(p.pgTaskSummaries.value[kind].preflight.issues.length, 2)
      let opened = 0
      p[panelKey].value = { showPreflight: async () => { opened++ } }
      p[tabKey].value = 'logs'
      await p.showPGTaskResult(kind, 'report')
      assert.equal(p[tabKey].value, 'report')
      assert.equal(opened, 1)
      p.onPGReportLoaded(kind, 'first-job', { preflight: preview })
      assert.equal(p.pgTaskSummaries.value[kind].preflight.ready, true)
      state.lowerCaseNames = !state.lowerCaseNames
      assert.equal(p.pgTaskSummaries.value[kind], null, 'even before watchers flush, edited config hides the old summary')
      await Vue.nextTick()
      p.onPGReportLoaded(kind, 'first-job', { preflight: failure })
      assert.equal(p.pgTaskSummaries.value[kind], null)
      state.lowerCaseNames = !state.lowerCaseNames
      await Vue.nextTick()
      assert.equal(p.pgTaskSummaries.value[kind], null, 'restoring options does not revive the old summary')
      resolveStart = null
      await p.runPGCheck(kind)
      const second = p[launchKey]()
      while (!resolveStart) await Vue.nextTick()
      resolveStart({ data: { job_id: 'second-job' } })
      await second
      p.onPGReportLoaded(kind, 'first-job', { preflight: failure })
      assert.equal(p.pgTaskSummaries.value[kind].jobID, 'second-job')
      assert.equal(p.pgTaskSummaries.value[kind].preflight, null)
      p.onPGReportLoaded(kind, 'second-job', {})
      assert.equal(p.pgTaskSummaries.value[kind].preflight, null, 'legacy report without preflight retains page attribution')
      Object.assign(state, { running: false, finished: true })
      p[resetKey]()
      assert.equal(p.pgTaskSummaries.value[kind], null)
      assert.equal(state.currentJobId, '')
    } finally { scope.stop() }
  })

  test(`${kind}: editing configuration while launch is pending cannot attach its summary to new options`, async () => {
    const scope = Vue.effectScope()
    try {
      let resolveStart
      const p = scope.run(() => page(async () => ({ data: { ready: true } }), [], [], {
        start: () => new Promise(resolve => { resolveStart = resolve }),
      }))
      await select(p)
      const state = p[stateKey]
      Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
      if (kind === 'objects') Object.assign(state, { selected: ['Orders'], objects: ['indexes'] })
      await Vue.nextTick()
      const start = p[launchKey]()
      while (!resolveStart) await Vue.nextTick()
      state.lowerCaseNames = !state.lowerCaseNames
      await Vue.nextTick()
      resolveStart({ data: { job_id: 'job' } })
      await start
      assert.equal(state.currentJobId, 'job', 'original task remains available')
      assert.equal(p.pgTaskSummaries.value[kind], null)
    } finally { scope.stop() }
  })
}

for (const [kind, stateKey, launchKey, resetKey] of [
  ['data', 'dataMigrate', 'startDataMigration', 'resetDataMigration'],
  ['objects', 'objMigrate', 'startObjectMigration', 'resetObjectMigration'],
]) {
  test(kind + ': restart keeps configuration but clears preview, exclusions and cached success', async () => {
    const scope = Vue.effectScope()
    try {
      let checks = 0
      const p = scope.run(() => page(async () => { checks++; return { data: { ready: true } } }, []))
      await select(p)
      const state = p[stateKey]
      Object.assign(state, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target', lowerCaseNames: false })
      if (kind === 'objects') Object.assign(state, { selected: ['Orders'], objects: ['indexes'] })
      await Vue.nextTick()
      state.lowerCaseNames = false
      p.pgExclusions[kind] = [{ kind: 'index', name: 'old_index' }]
      await Vue.nextTick()
      await p[launchKey]()
      Object.assign(state, { running: false, finished: true })
      p[resetKey]()
      assert.equal(p.pgChecks[kind], null)
      assert.equal(p.pgBusy[kind], false)
      assert.equal(p.pgExclusions[kind].length, 0)
      assert.equal(p.pgTaskSummaries.value[kind], null)
      assert.equal(state.srcConnId, 1)
      assert.equal(state.dstConnId, 2)
      assert.equal(state.srcDatabase, 'public')
      assert.equal(state.dstSchema, 'target')
      assert.equal(state.lowerCaseNames, false)
      await p[launchKey]()
      assert.equal(checks, kind === 'data' ? 0 : 2)
      // Reset again without exclusions: a matching request key must not reuse success.
      Object.assign(state, { running: false, finished: true })
      p[resetKey]()
      await p[launchKey]()
      assert.equal(checks, kind === 'data' ? 0 : 3)
    } finally { scope.stop() }
  })

  test(kind + ': reset aborts pending preview and late completion leaves newer request busy', async () => {
    const scope = Vue.effectScope()
    try {
      const pending = []
      const p = scope.run(() => page((request, signal) => new Promise(resolve => pending.push({ signal, resolve })), []))
      await select(p)
      Object.assign(p[stateKey], { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
      await Vue.nextTick()
      const old = p.runPGCheck(kind)
      p[resetKey]()
      assert.equal(pending[0].signal.aborted, true)
      assert.equal(p.pgBusy[kind], false)
      await Vue.nextTick()
      const fresh = p.runPGCheck(kind)
      pending[0].resolve({ data: { ready: true, marker: 'old' } })
      await old
      assert.equal(p.pgChecks[kind], null)
      assert.equal(p.pgBusy[kind], true)
      pending[1].resolve({ data: { ready: true, marker: 'new' } })
      await fresh
      assert.equal(p.pgChecks[kind].marker, 'new')
      assert.equal(p.pgBusy[kind], false)
    } finally { scope.stop() }
  })
}

test('clearing panel results resets filters, pages and selected DDL', async () => {
  const scope = Vue.effectScope()
  try {
    const props = Vue.reactive({ result: { ready: true, issues: [], objects: [] }, excluded: [] })
    const { descriptor } = parse(readFileSync(new URL('../src/views/PGMySQLPreflightPanel.vue', import.meta.url), 'utf8'))
    const source = descriptor.scriptSetup.content
      .replace(/const props = withDefaults[^\n]+/, 'const props = require("test-props")')
      .replace(/defineEmits[^\n]+/, '')
    const panel = scope.run(() => load(source + '\nexport { activeTab, severity, issueSearch, issuePage, objectSearch, objectPage, selectedObjectKey, selectedSQL };', id => {
      if (id === 'vue') return Vue
      if (id === 'test-props') return props
      return {}
    }))
    for (const [key, value] of Object.entries({ activeTab: 'objects', severity: 'error', issueSearch: 'old', issuePage: 3, objectSearch: 'old', objectPage: 4, selectedObjectKey: 'old' })) panel[key].value = value
    await Vue.nextTick()
    props.result = null
    await Vue.nextTick()
    assert.equal(panel.activeTab.value, 'issues')
    assert.equal(panel.severity.value, 'all')
    assert.equal(panel.issueSearch.value, '')
    assert.equal(panel.objectSearch.value, '')
    assert.equal(panel.issuePage.value, 1)
    assert.equal(panel.objectPage.value, 1)
    assert.equal(panel.selectedObjectKey.value, '')
    assert.equal(panel.selectedSQL.value, '')
  } finally { scope.stop() }
})


test('view migration retains actual successes and failures when compatibility preparation fails', async () => {
 const scope = Vue.effectScope()
 try {
  const warnings = [], errors = [], starts = []
  const compatibility = { total: 2, success: 0, failed: 2, created: 0, reused: 0, items: [] }
  const results = [{ name: 'plain', error: '', ddl: 'CREATE VIEW plain AS SELECT 1' }, { name: 'dependent', error: 'function get_uuid does not exist', ddl: 'CREATE VIEW dependent AS SELECT get_uuid()' }]
  const p = scope.run(() => page(async () => assert.fail('no PG/MySQL preflight'), starts, errors, {
   warnings,
   migrateViews: async request => { starts.push(request); return { data: { job_id: 'view-job', results, compatibility_functions: compatibility } } },
  }))
  p.connections.value = [{ id: 1, db_type: 'mysql' }, { id: 2, db_type: 'gaussdb' }]
  p.viewMigrate.srcConnId = 1; p.viewMigrate.dstConnId = 2; p.viewMigrate.dstSchema = 'app'
  await Vue.nextTick()
  p.viewMigrate.selected = ['plain', 'dependent']
  await p.handleMigrateViews()
  assert.equal(starts.length, 1)
  assert.equal(p.viewMigrate.results.length, 2)
  assert.equal(p.viewMigrate.results[0].error, '')
  assert.equal(p.viewMigrate.compatibilityFunctions.failed, 2)
  assert.equal(p.viewMigrate.jobId, 'view-job')
  assert.equal(errors.length, 0)
  assert.match(warnings[0], /视图迁移成功 1 个，失败 1 个/)
  assert.doesNotMatch(warnings[0], /未执行/)
 } finally { scope.stop() }
})

test('view migration shows procedure failures separately while preserving view results', async () => {
  const scope = Vue.effectScope()
  try {
    const warnings = [], errors = [], starts = []
    const compatibility = { total: 11, success: 10, failed: 1, created: 8, reused: 2, items: [
      { kind: 'procedure', name: 'changedatatohistory', schema: 'app', status: 'failed', ddl: '', error: 'unsupported procedure' },
    ] }
    const p = scope.run(() => page(async () => assert.fail('no PG/MySQL preflight'), starts, errors, {
      warnings,
      migrateViews: async request => { starts.push(request); return { data: { results: [{ name: 'plain', error: '', ddl: 'CREATE VIEW plain AS SELECT 1' }], compatibility_functions: compatibility } } },
    }))
    p.connections.value = [{ id: 1, db_type: 'mysql' }, { id: 2, db_type: 'postgres' }]
    Object.assign(p.viewMigrate, { srcConnId: 1, dstConnId: 2, dstSchema: 'app' })
    await Vue.nextTick()
    p.viewMigrate.selected = ['plain']
    await p.handleMigrateViews()
    assert.equal(errors.length, 0)
    assert.equal(p.viewMigrate.results.length, 1)
    assert.equal(p.vmCompatibilityGroups.value.length, 2)
    assert.equal(p.vmCompatibilityGroups.value[0].report.failed, 0)
    assert.equal(p.vmCompatibilityGroups.value[1].report.failed, 1)
    assert.match(warnings[0], /^兼容存储过程初始化失败；视图迁移成功 1 个，失败 0 个/)
    assert.doesNotMatch(warnings[0], /兼容函数初始化失败/)
  } finally { scope.stop() }
})

for (const [source, target] of [['dameng', 'oracle'], ['dameng', 'sqlserver'], ['sqlserver', 'oracle']]) {
  test(`${source} → ${target}: data preflights in its job and object and view entry points use shared preview`, async () => {
    const scope = Vue.effectScope()
    try {
      const checks = [], starts = []
      const preview = { kind: 'cross', ready: false, can_start: true, check_scope: 'structure', issues: [], objects: [], source: { product: source }, target: { product: target } }
      const p = scope.run(() => page(async request => { checks.push(request); return { data: preview } }, starts))
      p.connections.value = [{ id: 1, db_type: source }, { id: 2, db_type: target }]
      p.supportedPairs.value = [{ source, target }]
      for (const [kind, stateKey, launchKey] of [['data', 'dataMigrate', 'startDataMigration'], ['views', 'viewMigrate', 'handleMigrateViews'], ['objects', 'objMigrate', 'startObjectMigration']]) {
        Object.assign(p[stateKey], { srcConnId: 1, dstConnId: 2, srcDatabase: 'MixedDB', dstSchema: target === 'oracle' ? 'APP' : 'dbo' })
        // SQL Server reloads its scoped inventory when the target changes.
        await Vue.nextTick()
        if (kind !== 'data') p[stateKey].selected = ['MixedObject']
        if (kind === 'objects') p[stateKey].objects = ['indexes', 'sequences']
        await Vue.nextTick()
        const before = starts.length
        const checked = checks.length
        await p[launchKey]()
        assert.equal(starts.length, before + 1)
        assert.equal(checks.length, checked + (kind === 'data' ? 0 : 1))
        assert.equal(starts.at(-1).src_database, 'MixedDB')
        if (target === 'oracle') assert.equal(starts.at(-1).lower_case_names, false)
        if (kind !== 'views') {
          p.onPGReportLoaded(kind, 'job', { cross_preflight: preview })
          assert.equal(p.pgTaskSummaries.value[kind].preflight.kind, 'cross')
        }
      }
    } finally { scope.stop() }
  })
}

test('PG to Oracle view-only preflight opens a repair job for selected view errors and still blocks global errors', async () => {
  const scope = Vue.effectScope()
  try {
    const starts = []
    const viewIssue = { object: { kind: 'view', name: 'Broken' }, severity: 'error', reason: '需要目标 SQL' }
    let issues = [viewIssue]
    const p = scope.run(() => page(async () => ({ data: { ready: false, can_start: false, issues } }), starts))
    p.connections.value = [{ id: 1, db_type: 'postgres' }, { id: 2, db_type: 'oracle' }]
    Object.assign(p.viewMigrate, { srcConnId: 1, dstConnId: 2, srcDatabase: 'public', dstSchema: 'target' })
    await Vue.nextTick()
    p.viewMigrate.selected = ['Broken']
    await p.handleMigrateViews()
    assert.equal(starts.length, 1)
    issues = [viewIssue, { object: { kind: 'target', name: 'target' }, severity: 'error', reason: '权限不足' }]
    await p.handleMigrateViews()
    assert.equal(starts.length, 1)
  } finally { scope.stop() }
})

test('PG family object selection preserves overloaded signatures and does not include previous table selections', async () => {
  const scope = Vue.effectScope()
  try {
    const checks = [], starts = [], requests = []
    const signatures = ['Calc(integer, text)', 'Calc(text)']
    const result = { kind: 'pg_family', can_start: true, ready: true, check_scope: 'structure', issues: [] }
    const p = scope.run(() => page(async request => { checks.push(request); return { data: result } }, starts, undefined, {
      listConnectionRoutines: async (id, schema, kinds) => {
        requests.push([id, schema, [...kinds]])
        return { data: signatures }
      },
    }))
    p.connections.value = [{ id: 1, db_type: 'highgo' }, { id: 2, db_type: 'gaussdb' }]
    p.supportedPairs.value = [{ source: 'highgo', target: 'gaussdb', supports_routines: true, supports_triggers: true }]
    Object.assign(p.objMigrate, { srcConnId: 1, srcDatabase: 'MixedSchema', dstConnId: 2, dstSchema: 'dst', selected: ['OldTable'], objects: ['functions'] })
    await Vue.nextTick()
    assert.equal(p.isPGPreflightSelection('objects'), true)
    assert.equal(p.omCanMigrate.value, false)
    await p.runPGCheck('objects')
    assert.equal(checks.length, 0)
    assert.deepEqual(requests, [[1, 'MixedSchema', ['functions']]])
    assert.deepEqual([...p.objMigrate.routines], signatures)
    p.objMigrate.routineNames = [signatures[0]]
    p.objMigrate.dstSchema = 'AnotherSchema'
    await Vue.nextTick()
    assert.equal(p.omCanMigrate.value, true)
    assert.deepEqual([...p.pgRequest('objects').table_names], [])
    p.objMigrate.objects.push('indexes')
    assert.deepEqual([...p.pgRequest('objects').table_names], ['OldTable'])
    p.objMigrate.objects.pop()
    await p.runPGCheck('objects')
    await p.startObjectMigration()
    assert.equal(starts.length, 1)
    assert.equal(checks.length, 1)
    for (const request of [checks[0], starts[0]]) {
      assert.deepEqual([...request.table_names], [])
      assert.deepEqual([...request.migrate_objects], ['functions'])
      assert.deepEqual([...request.routine_names], ['Calc(integer, text)'])
      assert.equal(request.lower_case_names, false)
      assert.equal(request.change_owner, false)
    }
    p.onPGReportLoaded('objects', 'job', { pg_family_preflight: result })
    assert.equal(p.pgTaskSummaries.value.objects.preflight.kind, 'pg_family')
  } finally { scope.stop() }
})

test('PG family routine list discards late responses and drops unsupported options after a target change', async () => {
  const scope = Vue.effectScope()
  try {
    const pending = []
    const p = scope.run(() => page(undefined, [], undefined, {
      listConnectionRoutines: (id, schema, kinds) => new Promise(resolve => pending.push({ schema, kinds, resolve })),
    }))
    p.connections.value = [{ id: 1, db_type: 'postgres' }, { id: 2, db_type: 'mysql' }]
    p.supportedPairs.value = [{ source: 'postgres', target: 'postgres', supports_routines: true }, { source: 'postgres', target: 'mysql' }]
    Object.assign(p.objMigrate, { srcConnId: 1, dstConnId: 1, srcDatabase: 'public', dstSchema: 'archive', objects: ['procedures'] })
    await Vue.nextTick()
    p.objMigrate.srcDatabase = 'other'
    await Vue.nextTick()
    assert.equal(pending[1].schema, 'other')
    pending[1].resolve({ data: ['NewProc()'] })
    await Vue.nextTick()
    pending[0].resolve({ data: ['OldProc()'] })
    await Vue.nextTick()
    assert.deepEqual([...p.objMigrate.routines], ['NewProc()'])
    p.objMigrate.routineNames = ['NewProc()']
    p.objMigrate.dstConnId = 2
    await Vue.nextTick()
    assert.deepEqual([...p.objMigrate.objects], [])
    assert.deepEqual([...p.objMigrate.routineNames], [])
    assert.equal(p.pgRequest('objects').routine_names, undefined)
  } finally { scope.stop() }
})

test('PG family preview and launch preserve explicit ordinary views and historical report categories', async () => {
  const scope = Vue.effectScope()
  try {
    const checks = [], starts = []
    const result = { kind: 'pg_family', can_start: true, ready: true, check_scope: 'structure', issues: [] }
    const p = scope.run(() => page(async request => { checks.push(request); return { data: result } }, starts))
    p.connections.value = [{ id: 1, db_type: 'seabox' }, { id: 2, db_type: 'vastbase' }]
    p.supportedPairs.value = [{ source: 'seabox', target: 'vastbase', supports_view_migration: true }]
    Object.assign(p.viewMigrate, { srcConnId: 1, srcDatabase: 'public', dstConnId: 2, dstSchema: 'dst' })
    await Vue.nextTick()
    await p.runPGCheck('views')
    assert.equal(checks.length, 0)
    p.viewMigrate.selected = ['OneView']
    await p.handleMigrateViews()
    assert.equal(checks.length, 1)
    assert.equal(starts.length, 1)
    for (const request of [checks[0], starts[0]]) {
      assert.deepEqual([...request.view_names], ['OneView'])
      assert.equal(request.strip_view_schemas, undefined)
      assert.equal(request.change_owner, false)
      assert.equal(request.lower_case_names, false)
    }
    const category = { total: 1, success: 1, failed: 0, items: [] }
    const report = { pg_family_preflight: result, functions: category, procedures: category }
    assert.equal(migrationReportUtils.migrationReportPreflightPanel(report), result)
    assert.equal(migrationReportUtils.migrationPGPreflight(report), result)
    const labels = migrationReportUtils.reportCategories(report).map(entry => entry.label)
    assert.equal(labels.includes('函数'), true)
    assert.equal(labels.includes('存储过程'), true)
    assert.equal(migrationReportUtils.reportCategories({}).some(entry => entry.key === 'functions'), false)
  } finally { scope.stop() }
})

test('mixed PG batch options stay independent and data-only upload suppresses structural flags', () => {
  const requests = []
  const api = load(readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8'), () => ({ default: { post: (url, data) => requests.push(data) } }))
  const options = { pg_family_overwrite_existing: true, pg_family_change_owner: true, pg_family_lower_case_names: false, pg_family_migrate_triggers: true, migrate_routines: true, migrate_triggers: false, lower_case_names: true, change_owner: false }
  for (const content of ['both', 'schema_only', 'data_only']) {
    api.startBatch(new Blob(['fixture']), [], { ...options, migrate_content: content })
    const request = requests.at(-1)
    for (const key of ['pg_family_overwrite_existing', 'pg_family_change_owner', 'pg_family_migrate_triggers', 'migrate_routines']) {
      assert.equal(request.get(key), String(content !== 'data_only'))
    }
    assert.equal(request.get('migrate_triggers'), 'false')
    assert.equal(request.get('pg_family_lower_case_names'), 'false')
    assert.equal(request.get('lower_case_names'), 'true')
  }
})
