import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import { renderToString } from 'vue/server-renderer'
import Arco from '@arco-design/web-vue'

function load(source, context = {}) {
  const js = ts.transpileModule(source, { compilerOptions: {
    module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022,
  } }).outputText
  const sandbox = { exports: {}, ...context }
  vm.runInNewContext(js, sandbox)
  return sandbox.exports
}
const readSource = path => readFileSync(new URL('../src/' + path, import.meta.url), 'utf8')
const helpers = load(readSource('utils/assessment.ts'))
const items = [
  { kind: 'table', group: '表结构与类型', name: 'One', status: 'blocked' },
  { kind: 'column', group: '表结构与类型', name: 'Email', table: 'Two', reason: 'varchar', status: 'passed' },
  { kind: 'values', group: '数据风险', name: '特殊值', suggestion: '检查日期', status: 'unchecked' },
]
test('assessment summary reports the full counts and filters by independent risk, kind and text', () => {
  assert.equal(helpers.groupFindings(items)[0][1].total, 2)
  assert.equal(helpers.groupFindings(items)[1][1].unchecked, 1)
  assert.deepEqual(helpers.filterFindings(items, 'passed', 'column', 'tWO'), [items[1]])
  assert.deepEqual(helpers.filterFindings(items, '', '', '日期'), [items[2]])
  assert.deepEqual(helpers.filterFindings(items, 'blocked', 'column'), [])
})

test('target object filter covers same-name warnings and historical data findings', () => {
  const findings = [
    { kind: 'table', group: '表结构与类型', name: 'Orders', status: 'passed' },
    { kind: 'existing', group: '数据风险', name: 'Orders', status: 'warning', reason: '目标存在同名表' },
    { kind: 'existing', group: '数据风险', name: 'Items', status: 'warning', reason: '目标表已有数据' },
    { kind: 'existing', group: '数据风险', name: 'Events', status: 'passed', reason: '目标表存在，当前为空' },
  ]
  assert.equal(helpers.assessmentKinds.existing, '目标对象状态')
  assert.deepEqual(helpers.filterFindings(findings, 'warning', 'existing'), findings.slice(1, 3))
  assert.deepEqual(helpers.filterFindings(findings, '', 'existing', '为空'), [findings[3]])
  assert.equal(helpers.groupFindings(findings)[1][1].warning, 2)
})

test('printable assessment includes all table summaries, risks and historical columns across pages', async () => {
  const { descriptor } = parse(readSource('views/AssessmentView.vue'))
  const article = descriptor.template.content.match(/<article class="assessment-print">[\s\S]*?<\/article>/)[0]
  const report = {
    counts: { unchecked: 1 }, notes: [],
    items: [
      { kind: 'existing', name: '同名目标表', status: 'warning', reason: '目标库存在 13 张同名表' },
      ...Array.from({ length: 13 }, (_, i) => ({ kind: 'table', name: 'Orders' + i, status: 'passed' })),
      { kind: 'column', name: 'LegacyColumn', status: 'passed' },
      { kind: 'permission', name: '写入权限', status: 'unchecked', reason: '未执行写入测试' },
    ],
  }
  const html = await renderToString(Vue.createSSRApp({
    render: Vue.compile(article),
    setup: () => ({
      job: { created_at: 0, config: {} }, report, pageItems: report.items.slice(0, 12),
      scope: '', conclusion: '', endpoints: '', assessmentKinds: helpers.assessmentKinds,
      state: item => helpers.assessmentStates.find(s => s.key === item.status),
    }),
  }))
  assert.equal(html.match(/<tr>/g).length, report.items.length + 1)
  assert.match(html, /目标库存在 13 张同名表[\s\S]*Orders12[\s\S]*LegacyColumn[\s\S]*未执行写入测试/)
})

const { descriptor } = parse(readSource('components/AssessmentForm.vue'))
function assessmentForm() {
  const submissions = []
  const form = load(descriptor.scriptSetup.content +
    '\nexport { ids, connections, pairs, options, scope, content, mode, filter, submit, overwrite, writeMode, triggers, routines, scanSpecialValues, charInLength, useNvarchar2, charLengthMultiplier, scaleFixedChar };',
  {
    defineEmits: () => (_, cfg) => submissions.push(cfg), defineProps: () => ({}),
    require(id) {
      if (id === 'vue') return { ...Vue, onMounted() {} }
      if (id === '@/utils/migrationOptions') return load(readSource('utils/migrationOptions.ts'))
      if (id === '@/utils/connectionDatabase') return load(readSource('utils/connectionDatabase.ts'))
      if (id === '@/utils/assessment') return helpers
      if (id === '@/api/connections') return {
        listConnectionDatabases: async () => ({ data: ['public'] }),
        listConnectionSchemas: async () => ({ data: ['public'] }),
      }
      return {}
    },
  })
  form.connections.value = [
    { id: 1, db_type: 'postgres', database: 'src' },
    { id: 2, db_type: 'postgres', database: 'dst' },
    { id: 3, db_type: 'mongodb', database: 'dest' },
    { id: 4, db_type: 'dameng', database: 'dm' },
  ]
  form.pairs.value = [
    { source: 'postgres', target: 'postgres', supports_triggers: true, supports_routines: true },
    { source: 'postgres', target: 'mongodb' },
    { source: 'dameng', target: 'dameng', supports_triggers: true },
  ]
  return { form, submissions }
}
const flush = async () => { await Vue.nextTick(); await Promise.resolve(); await Vue.nextTick() }

test('shared character length controls show rounded examples and disable both fields on conflicts', async () => {
  const { descriptor } = parse(readSource('components/CharLengthScale.vue'))
  const script = compileScript(descriptor, { id: 'scale-test', inlineTemplate: true })
  const component = load(script.content, { require: id => id === 'vue' ? Vue : {} }).default
  function render(props) {
    const app = Vue.createSSRApp(component, { multiplier: '4', scaleFixedChar: false, conflict: false, invalid: false, ...props })
    app.use(Arco.default ?? Arco)
    return renderToString(app)
  }
  assert.match(await render(), /varchar\(5\) → varchar\(20\)/)
  const decimal = await render({ multiplier: '1.5', scaleFixedChar: true })
  assert.match(decimal, /varchar\(5\) → varchar\(8\)/)
  assert.match(decimal, /char\(2\) → char\(3\)/)
  const disabled = await render({ conflict: true })
  assert.match(disabled, /长度放大已停用/)
  assert.equal(disabled.match(/<input[^>]*\bdisabled\b/g)?.length, 2)
  assert.match(await render({ invalid: true, multiplier: '1.25' }), /请输入 1～10 的倍数，最多一位小数/)
})

test('Oracle assessments validate character scaling and describe the selected column types', async () => {
  const { form, submissions } = assessmentForm()
  form.connections.value.push({ id: 5, db_type: 'oracle', database: 'src' })
  form.pairs.value.push({ source: 'oracle', target: 'postgres' })
  form.ids.src = 5
  await flush()
  form.ids.dst = 2
  await flush()
  form.charLengthMultiplier.value = '1.25'
  form.submit()
  assert.equal(submissions.length, 0)
  form.charLengthMultiplier.value = '1.5'
  form.scaleFixedChar.value = true
  form.submit()
  assert.equal(submissions[0].char_length_multiplier, 1.5)
  assert.equal(submissions[0].scale_fixed_char, true)
  assert.match(helpers.assessmentOptions(submissions[0]), /VARCHAR 和 CHAR 长度放大 1.5 倍/)
  for (const flag of [form.charInLength, form.useNvarchar2]) {
    flag.value = true
    form.submit()
    assert.equal('char_length_multiplier' in submissions.at(-1), false)
    assert.equal('scale_fixed_char' in submissions.at(-1), false)
    flag.value = false
  }
  form.content.value = 'data_only'
  form.submit()
  assert.equal('char_length_multiplier' in submissions.at(-1), false)
})

test('special-value scans are opt-in and excluded from schema-only assessments', async () => {
  const { form, submissions } = assessmentForm()
  form.ids.src = 1
  await flush()
  form.ids.dst = 2
  await flush()
  form.submit()
  form.scanSpecialValues.value = true
  form.submit()
  form.content.value = 'schema_only'
  await flush()
  form.submit()
  assert.deepEqual(submissions.map(c => c.scan_special_values), [false, true, false])
  assert.match(helpers.assessmentOptions(submissions[1]), /特殊值扫描/)
})

test('assessment follows currently registered pairs, content and MongoDB write policy', async () => {
  const { form, submissions } = assessmentForm()
  form.ids.src = 1
  await flush()
  assert.equal(form.options.value.dst.some(c => c.id === 4), false)
  form.ids.dst = 2
  await flush()
  assert.equal(form.triggers.value, true)
  assert.equal(form.routines.value, true)
  form.overwrite.value = true
  form.content.value = 'data_only'
  form.mode.value = 'include'
  await flush()
  form.submit()
  assert.equal(submissions.length, 0)
  form.filter.value = 'order_*'
  form.submit()
  assert.equal(submissions[0].migrate_triggers, false)
  assert.equal(submissions[0].migrate_routines, false)
  assert.equal(submissions[0].overwrite_existing, false)
  form.ids.dst = 3
  await flush()
  form.writeMode.value = 'append'
  form.submit()
  assert.equal(submissions[1].mongo_write_mode, 'append')
  assert.equal(submissions[1].target_schema, '')
  assert.equal(submissions[1].lower_case_names, false)
  assert.equal(submissions[1].migrate_content, 'both')
  form.ids.src = 4
  await flush()
  form.ids.dst = 4
  await flush()
  form.submit()
  assert.equal(submissions[2].migrate_mode, 'all')
  assert.equal(submissions[2].table_filter, '')
  assert.equal(submissions[2].migrate_triggers, true)
})
