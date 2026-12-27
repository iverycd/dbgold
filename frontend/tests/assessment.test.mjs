import { loadMigrationScope } from './helpers/connection-database.mjs'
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
    counts: { unchecked: 2 }, notes: [],
    items: [
      { kind: 'existing', name: '同名目标表', status: 'warning', reason: '目标库存在 13 张同名表' },
      ...Array.from({ length: 13 }, (_, i) => ({ kind: 'table', name: 'Orders' + i, status: 'passed' })),
      { kind: 'column', name: 'LegacyColumn', status: 'passed' },
      { kind: 'permission', name: '写入权限', status: 'unchecked', reason: '未执行写入测试' },
      { kind: 'values', name: '特殊值与实际数据长度', status: 'unchecked', reason: '旧报告未逐值比对' },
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
  assert.match(html, /特殊值与实际数据长度[\s\S]*旧报告未逐值比对/)
  assert.equal(helpers.filterFindings(report.items, 'unchecked', 'values').length, 1)
})

const { descriptor } = parse(readSource('components/AssessmentForm.vue'))
function assessmentForm(registry = [], overrides = {}) {
  const connections = {
    listConnections: async () => ({ data: [] }),
    listConnectionDatabases: async () => ({ data: ['public'] }),
    listConnectionSchemas: async () => ({ data: ['public'] }),
    ...overrides.connections,
  }
  const submissions = []
  const form = load(descriptor.scriptSetup.content +
    '\nexport { loadConnections, ids, connections, pairs, options, scope, loadViews, views, viewNames, canStart, content, mode, filter, submit, overwrite, writeMode, triggers, routines, scanSpecialValues, charInLength, useNvarchar2, charLengthMultiplier, scaleFixedChar };',
  {
    defineEmits: () => (_, cfg) => submissions.push(cfg), defineProps: () => ({}),
    require(id) {
      if (id === 'vue') return { ...Vue, onMounted() {} }
      if (id === '@/utils/migrationOptions') return load(readSource('utils/migrationOptions.ts'))
      if (id === '@/utils/connectionDatabase') return load(readSource('utils/connectionDatabase.ts'))
      if (id === '@/utils/assessment') return helpers
      if (id === '@/api/migration') return { getSupportedPairs: async () => ({ data: registry }) }
      if (id === '@/api/connections') return connections
      if (id === '@/composables/migrationScope') return loadMigrationScope(connections, overrides.query)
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

const templates = load(readSource('utils/assessmentTemplate.ts'), {
  require: id => id === './connectionDatabase' ? load(readSource('utils/connectionDatabase.ts')) : {},
})
const textRisk = {
  rule_id: 'column.text_capacity', template_id: 'widen_text_v1', status: 'warning',
  reason: 'Docs.title 的字符容量变小', suggestion: '核对字符长度，调整后重新评估',
  source_type: 'VARCHAR(128) 字符', target_type: 'VARCHAR(64) 字符',
}
const numericRisk = {
  rule_id: 'column.numeric_capacity', template_id: 'widen_numeric_v1', status: 'warning',
  reason: '小数位减少', suggestion: '确认数值范围并复评',
  source_type: 'DECIMAL(8,3)', target_type: 'DECIMAL(10,2)',
}

function viewScript(path, exposed, { props = {}, modules = {} } = {}) {
  const { descriptor } = parse(readSource(path))
  const cleanup = []
  const view = load(descriptor.scriptSetup.content + '\nexport { ' + exposed + ' };', {
    AbortController, defineProps: () => props,
    require: id => {
      if (id === 'vue') return { ...Vue, onBeforeUnmount: fn => cleanup.push(fn) }
      if (id === '@/utils/assessment') return helpers
      if (id === '@/utils/assessmentTemplate') return templates
      if (id === '@/utils/dbType') return load(readSource('utils/dbType.ts'))
      return modules[id] || {}
    },
  })
  view.unmount = () => cleanup.forEach(fn => fn())
  return view
}

test('logical table impact comes from the report and never from object counts or the filtered page', async () => {
  const { descriptor } = parse(readSource('views/AssessmentView.vue'))
  const article = descriptor.template.content.match(/<article class="assessment-print">[\s\S]*?<\/article>/)[0]
  const report = {
    report_version: 2, task_impact: 'partial', table_summary: { total: 3, affected: 2, blocked: 1 },
    coverage: [{ kind: 'index', status: 'failed', reason: '无法读取索引目录' }],
    counts: { total: 25, blocked: 3, warning: 10, unchecked: 1, passed: 11 }, notes: [],
    items: [{ name: 'title', kind: 'column', status: 'warning', impact: 'object', details: [textRisk] }],
  }
  const print = () => renderToString(Vue.createSSRApp({
    render: Vue.compile(article),
    setup: () => ({
      ...helpers, job: { created_at: 0, config: {}, summary: '共 25 项' }, report, scope: '仅迁移指定表',
      conclusion: helpers.assessmentConclusion(report), endpoints: '数据库', state: () => helpers.assessmentStates[0],
    }),
  }))
  const html = await print()
  assert.match(html, /部分表受阻.*共 25 项/)
  assert.match(html, /逻辑表 3 张，涉及风险 2 张，其中明确受阻 1 张/)
  assert.match(html, /索引 · 检查失败 · 无法读取索引目录/)
  assert.match(html, /VARCHAR\(128\) 字符 → VARCHAR\(64\) 字符/)
  delete report.table_summary
  report.task_impact = 'blocked'
  assert.match(await print(), /任务受阻[\s\S]*表级评估未完成/)
  for (const [task_impact, expected] of [['all_blocked', '全部表受阻'], ['no_match', '无匹配表'], ['clear', '未发现任务级阻止项']]) {
    assert.equal(helpers.assessmentConclusion({ ...report, task_impact }), expected)
  }
  assert.match(helpers.assessmentConclusion({ counts: { blocked: 1 } }), /存在阻止项/)
  assert.doesNotMatch(helpers.assessmentConclusion({ counts: { passed: 0, unchecked: 1 } }), /全部检查项通过/)
})

test('permission filtering and printing use one write summary, each exception and the separate coverage note', async () => {
  const tables = Array.from({ length: 93 }, (_, i) => ({
    kind: 'table', group: '表结构与类型', name: 'Orders' + (i + 1), status: 'passed',
  }))
  const permission = { kind: 'permission', name: '目标写入权限', group: '基础环境' }
  const report = {
    report_version: 2, task_impact: 'partial', table_summary: { total: 93, affected: 2, blocked: 1 },
    counts: { total: 96, blocked: 1, warning: 0, unchecked: 1, passed: 94 },
    coverage: [{ kind: 'values', status: 'scope', reason: '未逐值比对内容' }],
    items: [
      ...tables,
      { ...permission, status: 'passed', reason: '已确认 91 张目标表的写入权限' },
      { ...permission, status: 'blocked', impact: 'table', table: 'Orders92', target: 'DST92', reason: '缺少 INSERT 权限' },
      { ...permission, status: 'unchecked', impact: 'object', table: 'Orders93', target: 'DST93', reason: '角色授权无法确认' },
    ],
    evidence: tables.map(({ name }, i) => ({
      ...permission, rule_id: 'target.table.write', rule_version: 1, table: name, target: 'DST' + (i + 1),
      status: i < 91 ? 'passed' : i === 91 ? 'blocked' : 'unchecked',
    })),
  }
  const job = Vue.shallowRef({ job_id: 'mixed', created_at: 0, config: {}, report })
  const view = viewScript('views/AssessmentView.vue', 'status, kind, kinds, search, filtered, pageItems, groups, state, conclusion', {
    modules: {
      'vue-router': { useRouter: () => ({}), useRoute: () => ({ params: { jobId: 'mixed' } }) },
      '@/composables/useAnalysis': { useAnalysis: () => ({ job }) },
    },
  })
  assert.deepEqual(Array.from(view.kinds.value), ['table', 'permission'])
  view.kind.value = 'permission'
  assert.equal(view.filtered.value.length, 3)
  view.status.value = 'passed'
  assert.deepEqual(view.filtered.value.map(item => item.reason), ['已确认 91 张目标表的写入权限'])
  view.status.value = 'blocked'
  view.search.value = ' orders92 '
  assert.deepEqual(view.filtered.value.map(item => item.impact), ['table'])
  view.status.value = 'unchecked'
  view.search.value = ' dst93 '
  await flush()
  assert.deepEqual(view.pageItems.value.map(item => item.table), ['Orders93'])
  const counts = new Map(view.groups.value).get('基础环境')
  assert.deepEqual({ ...counts }, { total: 3, blocked: 1, passed: 1, warning: 0, unchecked: 1 })

  const { descriptor } = parse(readSource('views/AssessmentView.vue'))
  const article = descriptor.template.content.match(/<article class="assessment-print">[\s\S]*?<\/article>/)[0]
  const html = await renderToString(Vue.createSSRApp({
    render: Vue.compile(article),
    setup: () => ({ ...helpers, ...view, job, report, scope: '', endpoints: '' }),
  }))
  assert.match(html, /部分表受阻 · 共 96 项检查/)
  assert.match(html, /逻辑表 93 张，涉及风险 2 张，其中明确受阻 1 张/)
  assert.match(html, /特殊值 · 范围说明 · 未逐值比对内容/)
  assert.equal(html.match(/<tr>/g).length, 97)
  const printed = html.split('</tr>').filter(row => row.includes('目标写入权限')).map(row => row.replace(/<[^>]+>/g, ''))
  assert.equal(printed.length, 3)
  assert.match(printed[0], /已确认 91 张目标表的写入权限/)
  assert.match(printed[1], /阻止整表权限目标写入权限Orders92DST92缺少 INSERT 权限/)
  assert.match(printed[2], /未检查对象权限目标写入权限Orders93DST93角色授权无法确认/)
  view.unmount()
})

test('remediation templates use native placeholders and require matching version, rule and explicit applicability', () => {
  const dialects = {
    mysql: /MODIFY COLUMN `\{\{目标列名\}\}`/, postgres: /ALTER COLUMN "\{\{目标列名\}\}" TYPE /,
    xugu: /ALTER COLUMN "\{\{目标列名\}\}" .*原有非空及默认值属性/, sqlserver: /ALTER COLUMN \[.*原有可空性/,
    oracle: /MODIFY \("/, dameng: /MODIFY "/, oscar: /MODIFY "/,
  }
  for (const db of ['gaussdb', 'highgo', 'vastbase', 'kingbase', 'gbase', 'seabox']) dialects[db] = dialects.postgres
  for (const [db, expected] of Object.entries(dialects)) {
    for (const risk of [textRisk, numericRisk]) {
      const template = templates.assessmentTemplate(2, db, risk)
      assert.match(template.sql, expected)
      assert.match(template.sql, /目标Schema.*目标表名[\s\S]*目标列名/)
      assert.match(template.sql, risk === textRisk ? /字符类型及长度/ : /精度和小数位数/)
      assert.doesNotMatch(template.sql, /Docs|title|VARCHAR|DECIMAL|128|64/)
    }
  }
  assert.match(templates.assessmentTemplate(2, 'mysql', textRisk).note, /字符集、排序规则、可空性、默认值、注释/)
  for (const [version, db, patch] of [
    [undefined, 'mysql', {}], [3, 'mysql', {}], [2, 'mongodb', {}], [2, 'gbase8a', {}],
    [2, 'mysql', { rule_id: 'column.exists' }], [2, 'mysql', { template_id: 'widen_numeric_v1' }],
    [2, 'mysql', { template_id: undefined }], [2, 'mysql', { template_id: 'widen_text_v2' }],
    [2, 'mysql', { target_type: '' }], [2, 'mysql', { status: 'unchecked' }],
  ]) assert.equal(templates.assessmentTemplate(version, db, { ...textRisk, ...patch }), undefined)
})

test('each merged finding retains its own steps and failed clipboard access leaves a manually selectable template', async () => {
  const details = [textRisk, { rule_id: 'other', reason: '无法确认单位', status: 'unchecked', suggestion: '人工复核' }]
  const copied = []
  const view = viewScript('components/AssessmentFindingDetails.vue', 'entries, copy, feedback, state', {
    props: { version: 2, target: 'mysql', details },
    modules: { '@/utils/clipboard': { copyText: async sql => {
      copied.push(sql)
      if (copied.length > 1) throw new Error('permission denied')
    } } },
  })
  const [first, second] = view.entries.value
  assert.equal(first.detail.suggestion, textRisk.suggestion)
  assert.equal(second.detail.suggestion, '人工复核')
  assert.equal(second.template, undefined)
  await view.copy(first.template.sql, 0)
  assert.match(view.feedback.value.message, /已复制/)
  await view.copy(first.template.sql, 0)
  assert.match(view.feedback.value.message, /手动选择/)
  assert.equal(copied[0], first.template.sql)
  assert.equal(view.entries.value[0].template.sql, first.template.sql)
  const { descriptor } = parse(readSource('components/AssessmentFindingDetails.vue'))
  const app = Vue.createSSRApp({
    render: Vue.compile(descriptor.template.content),
    setup: () => ({ ...view, target: 'mysql', ...load(readSource('utils/dbType.ts')) }),
  })
  app.use(Arco.default ?? Arco)
  const html = await renderToString(app)
  assert.match(html, /Docs.title[\s\S]*VARCHAR\(128\)[\s\S]*VARCHAR\(64\)[\s\S]*重新评估/)
  assert.match(html, /复制失败[\s\S]*无法确认单位[\s\S]*人工复核/)
  assert.equal(html.match(/<pre/g)?.length, 1)
  assert.equal(html.match(/<button/g)?.length, 1)
})

test('assessment and printed endpoints use the saved selection even when schema and catalog names match', () => {
  const job = Vue.shallowRef({
    job_id: 'report', source_name: 'A', target_name: 'B', source_type: 'sqlserver', target_type: 'postgres',
    config: { scope: { source_catalog: 'input', target_catalog: 'sales', source_schema: 'billing', target_schema: 'sales' } },
    report: { scope: { source_schema: 'dbo' } },
  })
  const view = viewScript('views/AssessmentView.vue', 'endpoints', {
    modules: {
      'vue-router': { useRouter: () => ({}), useRoute: () => ({ params: { jobId: 'report' } }) },
      '@/composables/useAnalysis': { useAnalysis: () => ({ job }) },
    },
  })
  assert.match(view.endpoints.value, /input \/ Schema billing → .*sales \/ Schema sales/)
  assert.doesNotMatch(view.endpoints.value, /dbo/)
  view.unmount()
})

test('filtered exports send criteria for all matching pages, reset stale details and prevent empty exports', async () => {
  const report = {
    items: Array.from({ length: 25 }, (_, i) => ({
      kind: 'column', group: '表结构与类型', table: 'Docs', name: 'title' + i, status: i < 14 ? 'warning' : 'passed',
    })),
    counts: { total: 25, warning: 14, passed: 11 },
  }
  const downloads = []
  const job = Vue.shallowRef({ job_id: 'report', report, config: {} })
  const view = viewScript('views/AssessmentView.vue',
    'status, kind, search, page, filtered, pageItems, groups, expanded, canExport, exportFiltered, exportHint, exportError', {
      modules: {
        'vue-router': { useRouter: () => ({}), useRoute: () => ({ params: { jobId: 'report' } }) },
        '@/composables/useAnalysis': { useAnalysis: () => ({ job }) },
        '@/api/assessment': { downloadAssessmentExport: async (id, options) => downloads.push([id, JSON.parse(JSON.stringify(options))]) },
      },
    })
  assert.equal(view.canExport.value, false)
  view.status.value = 'warning'
  view.kind.value = 'column'
  view.search.value = '  dOcS '
  await flush()
  assert.equal(view.filtered.value.length, 14)
  assert.equal(view.pageItems.value.length, 12)
  assert.equal(view.groups.value[0][1].total, 25)
  assert.match(view.exportHint.value, /14/)
  view.expanded.value = 0
  view.page.value = 2
  await flush()
  assert.equal(view.expanded.value, undefined)
  assert.equal(view.pageItems.value.length, 2)
  await view.exportFiltered()
  assert.deepEqual(downloads, [['report', { mode: 'filtered', status: 'warning', kind: 'column', keyword: 'dOcS' }]])
  view.search.value = 'missing'
  await flush()
  assert.equal(view.page.value, 1)
  assert.equal(view.canExport.value, false)
  assert.match(view.exportHint.value, /没有匹配/)
  await view.exportFiltered()
  assert.equal(downloads.length, 1)
  view.unmount()
})

function comparison(props, api) {
  return viewScript('components/AssessmentComparisonPanel.vue',
    'result, error, loading, base, change, showFirst, pageItems, download, load', {
      props, modules: { '@/api/assessment': api },
    })
}
const comparisonData = (job_id, base) => ({
  data: {
    current: { job_id }, base, baseline: { job_id: base === 'first' ? 'A' : 'B' },
    previous_available: true, first_available: true,
    counts: { resolved: base === 'first' ? 4 : 1, persistent: 1, unclassified: 0, unverified: 0, added: 0 },
    items: [{ change: 'resolved' }, { change: 'persistent' }],
  },
})

test('reassessment compares only the selected baseline, filters groups locally and exports the selected comparison', async () => {
  const reads = [], downloads = []
  const view = comparison({ jobId: 'C' }, {
    getAssessmentComparison: async (id, base) => { reads.push([id, base]); return comparisonData(id, base) },
    downloadAssessmentExport: async (id, body) => downloads.push([id, body.mode, body.base]),
  })
  await flush()
  assert.equal(view.result.value.baseline.job_id, 'B')
  assert.equal(view.result.value.counts.resolved, 1)
  view.change.value = 'persistent'
  assert.equal(view.pageItems.value.length, 1)
  view.base.value = 'first'
  await flush()
  assert.equal(view.result.value.baseline.job_id, 'A')
  assert.equal(view.result.value.counts.resolved, 4)
  assert.equal(view.change.value, undefined)
  await view.download()
  assert.deepEqual(reads, [['C', 'previous'], ['C', 'first']])
  assert.deepEqual(downloads, [['C', 'comparison', 'first']])
  view.unmount()
})

test('late and inaccessible comparison responses never restore a previous baseline or enable an export', async () => {
  const props = Vue.reactive({ jobId: 'C' })
  const pending = []
  let downloads = 0
  const view = comparison(props, {
    getAssessmentComparison: (id, base, signal) => new Promise((resolve, reject) => pending.push({ id, base, signal, resolve, reject })),
    downloadAssessmentExport: async () => downloads++,
  })
  pending[0].resolve(comparisonData('C', 'previous'))
  await flush()
  view.base.value = 'first'
  await flush()
  assert.equal(view.result.value, undefined)
  props.jobId = 'D'
  await flush()
  assert.equal(pending[1].signal.aborted, true)
  assert.equal(pending[2].base, 'previous')
  pending[2].resolve({ data: { ...comparisonData('D', 'previous').data, first_available: false } })
  await flush()
  pending[1].resolve(comparisonData('C', 'first'))
  await flush()
  assert.equal(view.result.value.current.job_id, 'D')
  assert.equal(view.showFirst.value, false)
  const retry = view.load()
  pending[3].reject({ response: { status: 403, data: { error: '无权访问' } } })
  await retry
  assert.equal(view.error.value, '无权访问')
  assert.equal(view.result.value, undefined)
  const inaccessible = view.load()
  pending[4].resolve({ data: { message: '没有可供对比的基准报告', first_available: false } })
  await inaccessible
  await view.download()
  assert.equal(downloads, 0)
  assert.match(view.result.value.message, /基准报告/)
  view.unmount()
})

test('comparison routes escape job IDs, keep unfiltered export separate and surface JSON errors from Excel responses', async () => {
  const calls = [], files = []
  const client = {
    get: async (path, { params }) => calls.push(['GET', path, params.base]),
    post: async (path, options, config) => {
      calls.push(['POST', path, options.mode, config.responseType])
      if (options.mode === 'filtered') throw { response: { data: new Blob([JSON.stringify({ error: '没有匹配的检查项' })]) } }
      return { data: new Blob(['workbook']) }
    },
  }
  const api = load(readSource('api/assessment.ts'), {
    Blob, require: id => id === './index' ? { default: client } : { saveAnalysisWorkbook: (_, name) => files.push(name) },
  })
  const controller = new AbortController()
  await api.getAssessmentComparison('C/1', 'first', controller.signal)
  await api.downloadAssessmentExport('C/1', { mode: 'comparison', base: 'first' }, controller.signal)
  await assert.rejects(api.downloadAssessmentExport('C/1', { mode: 'filtered', keyword: 'x' }, controller.signal), /没有匹配的检查项/)
  assert.deepEqual(calls, [
    ['GET', '/assessment/jobs/C%2F1/comparison', 'first'],
    ['POST', '/assessment/jobs/C%2F1/export', 'comparison', 'blob'],
    ['POST', '/assessment/jobs/C%2F1/export', 'filtered', 'blob'],
  ])
  assert.equal(files.length, 1)
  assert.match(files[0], /首次评估/)
})

test('assessment form follows registered capabilities and accepts the older registry', async () => {
  const { form } = assessmentForm([
    { source: 'mysql', target: 'postgres', supports_assessment: true },
    { source: 'mysql', target: 'oracle', supports_assessment: false },
    { source: 'mysql', target: 'gbase8a' },
    { source: 'mysql', target: 'gaussdb' },
  ])
  await form.loadConnections()
  assert.deepEqual(Array.from(form.pairs.value, pair => pair.target), ['postgres', 'gaussdb'])
})

test('one connection can select separate catalogs with the same schema and discard obsolete responses', async () => {
  let finishSchemas, finishViews
  const { form, submissions } = assessmentForm([], { connections: {
    listConnectionDatabases: async (id, catalog) => {
      if (catalog === 'old') return new Promise(resolve => { finishSchemas = resolve })
      return { data: ['public', 'sales'] }
    },
    listConnectionSchemas: async () => ({ data: ['sales'] }),
    listConnectionViews: async () => new Promise(resolve => { finishViews = resolve }),
  }, query: { listQueryCatalogs: async () => ({ data: ['orders', 'archive'] }) } })
  form.connections.value[0].scope_fingerprint = 'source'
  form.ids.src = 1
  await flush()
  form.ids.dst = 1
  await flush()
  const { src, dst } = form.scope
  await dst.selectCatalog('archive')
  src.selectSchema('sales')
  const oldViews = form.loadViews()
  const oldSchemas = src.selectCatalog('old')
  assert.equal(form.canStart.value, false)
  await src.selectCatalog('orders')
  assert.equal(src.schema, '')
  src.selectSchema('sales')
  finishSchemas({ data: ['obsolete'] })
  finishViews({ data: ['stale_view'] })
  await Promise.all([oldViews, oldSchemas])
  assert.deepEqual(Array.from(form.views.value), [])
  assert.deepEqual(Array.from(src.schemas), ['public', 'sales'])
  assert.equal(src.schema, 'sales')
  assert.equal(dst.schema, 'sales')
  assert.equal(form.connections.value[0].database, 'src')
  form.submit()
  assert.deepEqual(JSON.parse(JSON.stringify(submissions[0].scope)), {
    source_catalog: 'orders', target_catalog: 'archive', source_schema: 'sales', target_schema: 'sales',
    source_default_catalog: 'src', target_default_catalog: 'src', source_fingerprint: 'source', target_fingerprint: 'source',
  })
  await src.selectCatalog('archive')
  await dst.selectCatalog('orders')
  src.selectSchema('public')
  form.submit()
  assert.equal(submissions[1].source_catalog, 'archive')
  assert.equal(submissions[1].target_catalog, 'orders')
  assert.equal(submissions[0].scope.source_catalog, 'orders')
})

test('SQL Server source loads schemas in the chosen database and scopes the explicit view list', async () => {
  const queries = [], views = []
  const { form, submissions } = assessmentForm([], { connections: {
    listConnectionSchemas: async (...args) => { queries.push(args); return { data: ['dbo', 'sales'] } },
    listConnectionViews: async (...args) => { views.push(args); return { data: ['v_orders', 'ignore'] } },
  } })
  form.connections.value[0].db_type = 'sqlserver'
  form.connections.value[1].db_type = 'mysql'
  form.pairs.value = [{ source: 'sqlserver', target: 'mysql', supports_view_migration: true }]
  form.ids.src = 1
  await flush()
  form.ids.dst = 2
  await flush()
  await form.scope.src.selectCatalog('manual db')
  assert.deepEqual(queries.at(-1), [1, 'manual db'])
  assert.equal(form.canStart.value, false)
  form.scope.src.selectSchema('sales')
  await form.scope.dst.selectCatalog('target')
  await form.loadViews()
  assert.deepEqual(JSON.parse(JSON.stringify(views[0])), [1, 'manual db', 'mysql', { catalog: 'manual db', source_schema: 'sales' }])
  form.viewNames.value = ['v_orders']
  form.submit()
  const cfg = submissions[0]
  assert.equal(cfg.src_database, 'manual db')
  assert.equal(cfg.target_schema, 'target')
  assert.equal(cfg.scope.source_schema, 'sales')
  assert.equal(cfg.scope.target_schema, '')
  assert.deepEqual(Array.from(cfg.view_names), ['v_orders'])
  form.scope.src.selectSchema('dbo')
  await flush()
  assert.equal(form.viewNames.value.length, 0)
})

test('schema load failures, empty lists, retries and a fixed service are distinguishable', async () => {
  let attempt = 0
  const { form } = assessmentForm([], { connections: {
    listConnectionDatabases: async () => {
      if (++attempt === 1) throw { response: { status: 403 } }
      return { data: attempt === 2 ? [] : ['OWNER'] }
    },
  } })
  form.ids.src = 4
  await flush()
  const src = form.scope.src
  assert.equal(src.fixed, true)
  assert.match(src.schemaError, /无权/)
  await src.selectCatalog('ignored')
  assert.equal(src.catalog, 'dm')
  await src.loadSchemas()
  assert.match(src.schemaError, /未返回/)
  assert.equal(src.ready, false)
  await src.loadSchemas()
  assert.equal(src.schema, 'OWNER')
  assert.equal(src.schemaError, '')
  assert.equal(src.ready, true)
})
