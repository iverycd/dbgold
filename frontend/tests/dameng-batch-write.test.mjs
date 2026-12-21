import assert from 'node:assert/strict'
import { connectionDatabaseUtils, migrationOptionsUtils } from './helpers/connection-database.mjs'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

function execute(source, require) {
  const context = { exports: {}, require, FormData, Blob, setInterval: () => 1, clearInterval() {} }
  const js = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  vm.runInNewContext(js.outputText, context)
  return context.exports
}

function batchPage() {
  const forms = []
  const api = execute(readFileSync(new URL('../src/api/migration.ts', import.meta.url), 'utf8'), () => ({
    default: { post: async (_url, form) => { forms.push(form); return { data: { batch_id: 'test' } } } },
  }))
  const { descriptor } = parse(readFileSync(new URL('../src/views/BatchMigrationView.vue', import.meta.url), 'utf8'))
  const scope = Vue.effectScope()
  const page = scope.run(() => execute(`${descriptor.scriptSetup.content}
    export { validateResult, selectedFile, options, canSelectDamengWriteStrategy, handleFileChange, handleStart,
      charLengthMultiplier, scaleFixedChar, canScaleCharLength, canRestrictTableDrop };`, id => {
    if (id === 'vue') return { ...Vue, onUnmounted() {} }
    if (id === '@/api/migration') return { startBatch: api.startBatch, listBatchJobs: async () => ({ data: [] }) }
    if (id === '@/utils/connectionDatabase') return connectionDatabaseUtils
    if (id === '@/utils/migrationOptions') return migrationOptionsUtils
    if (id === '@arco-design/web-vue') return { Message: { error: text => assert.fail(text) } }
    return {}
  }))
  const row = (src_db_type, dst_db_type, supported = true) => ({ src_db_type, dst_db_type, supported })
  const input = rows => { page.validateResult.value = { rows, supported_count: rows.filter(r => r.supported).length } }
  return { page, scope, forms, row, input }
}

test('only supported MySQL to PG rebuilds enable the batch drop option, including mixed batches', async t => {
  const { page, scope, forms, row, input } = batchPage()
  t.after(() => scope.stop())
  async function expectDrop(value) {
    assert.equal(page.canRestrictTableDrop.value, value !== null)
    const before = forms.length
    await page.handleStart()
    assert.equal(forms.length, before + 1)
    assert.equal(forms.at(-1).get('restrict_table_drop'), value)
  }
  page.selectedFile.value = new Blob(['excel'])
  input([row('mysql', 'dameng'), row('oracle', 'postgres'), row('mysql', 'gaussdb', false)])
  await expectDrop(null)
  input([row('mysql', 'kingbase'), row('mysql', 'postgres'), row('mysql', 'dameng')])
  await expectDrop('false')
  page.options.restrict_table_drop = true
  await expectDrop('true')
  page.options.migrate_content = 'schema_only'
  await expectDrop('true')
  page.options.migrate_content = 'data_only'
  await expectDrop(null)
  page.options.migrate_content = 'both'
  await expectDrop('false')
  page.options.restrict_table_drop = true
  page.handleFileChange([], { file: new Blob(['new excel']) })
  input([row('mysql', 'gaussdb')])
  await expectDrop('false')
})

test('Excel submits one multiplier for all eligible Oracle to PG rows, excluding unrelated migrations', async () => {
  const { page, scope, forms, row, input } = batchPage()
  async function expectScale(multiplier, fixed) {
    const before = forms.length
    await page.handleStart()
    assert.equal(forms.length, before + 1)
    assert.equal(forms.at(-1).get('char_length_multiplier'), multiplier)
    assert.equal(forms.at(-1).get('scale_fixed_char'), fixed)
  }
  try {
    page.selectedFile.value = new Blob(['excel'])
    input([row('mysql', 'gaussdb'), row('oracle', 'kingbase', false)])
    assert.equal(page.canScaleCharLength.value, false)
    await expectScale(null, null)

    input([row('oracle', 'gaussdb'), row('oracle', 'kingbase'), row('mysql', 'postgres')])
    assert.equal(page.canScaleCharLength.value, true)
    page.charLengthMultiplier.value = '1.25'
    await page.handleStart()
    assert.equal(forms.length, 1)
    page.charLengthMultiplier.value = '1.5'
    await expectScale('1.5', 'false')
    page.scaleFixedChar.value = true
    page.options.migrate_content = 'schema_only'
    await expectScale('1.5', 'true')
    for (const key of ['char_in_length', 'use_nvarchar2']) {
      page.options[key] = true
      await expectScale(null, null)
      page.options[key] = false
    }
    page.options.migrate_content = 'data_only'
    await expectScale(null, null)
    page.options.migrate_content = 'both'
    page.charLengthMultiplier.value = '4'
    page.handleFileChange([], { file: new Blob(['new excel']) })
    input([row('oracle', 'postgres')])
    await expectScale('1', 'false')
  } finally { scope.stop() }
})

test('Excel applies the selected DM writer only when supported MySQL to DM data rows exist', async () => {
  const { page, scope, forms, row, input } = batchPage()
  async function expectForm(strategy) {
    const before = forms.length
    await page.handleStart()
    assert.equal(forms.length, before + 1)
    assert.equal(forms.at(-1).get('dameng_write_strategy'), strategy)
  }

  try {
    page.selectedFile.value = new Blob(['excel'])
    input([row('mysql', 'dameng', false), row('dameng', 'dameng'), row('mysql', 'gaussdb')])
    assert.equal(page.canSelectDamengWriteStrategy.value, false)
    await expectForm(null)

    input([row('mysql', 'dameng'), row('mysql', 'postgres')])
    assert.equal(page.canSelectDamengWriteStrategy.value, true)
    await expectForm('batch')
    page.options.dameng_write_strategy = 'row'
    page.options.migrate_content = 'data_only'
    await expectForm('row')
    page.options.migrate_content = 'schema_only'
    assert.equal(page.canSelectDamengWriteStrategy.value, false)
    await expectForm(null)
    page.options.migrate_content = 'both'
    await expectForm('batch')

    page.options.dameng_write_strategy = 'row'
    page.handleFileChange([], { file: new Blob(['new excel']) })
    assert.equal(page.canSelectDamengWriteStrategy.value, false)
    input([row('oracle', 'dameng')])
    await expectForm(null)
    input([row('mysql', 'dameng')])
    await expectForm('batch')

    input([row('mysql', 'dameng'), row('gaussdb', 'kingbase')])
    await expectForm('batch')
    assert.equal(forms.at(-1).get('pg_family_migrate_triggers'), 'true')
    assert.equal(forms.at(-1).get('migrate_routines'), 'true')
    assert.equal(forms.at(-1).get('pg_family_lower_case_names'), 'false')
    assert.equal(forms.at(-1).get('pg_family_change_owner'), 'false')
    assert.equal(forms.at(-1).get('pg_family_overwrite_existing'), 'false')
    input([row('postgres', 'postgres')])
    await expectForm(null)
    assert.equal(forms.at(-1).get('intra_table_parallel'), '1')
    assert.equal(forms.at(-1).get('strip_view_schemas') || '', '')
  } finally { scope.stop() }
})
