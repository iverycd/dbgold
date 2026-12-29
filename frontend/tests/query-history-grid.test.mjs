import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import { compileScript, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import * as Vue from 'vue'
import { createSqlCopyButton } from './helpers/sql-copy-button.mjs'

function compile(name) {
  const { descriptor } = parse(readFileSync(new URL('../src/components/' + name + '.vue', import.meta.url), 'utf8'))
  const script = compileScript(descriptor, { id: name, inlineTemplate: true })
  return new vm.Script(ts.transpileModule(script.content, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText, { filename: name + '.vue' })
}
const history = compile('QueryHistoryDrawer'), grid = compile('QueryResultGrid')
const element = tag => ({ tag, children: [] })
const renderer = Vue.createRenderer({
  createElement: element, createText: text => ({ text }), createComment: () => ({}),
  setText(node, text) { node.text = text }, setElementText(node, text) { node.text = text },
  patchProp(node, key, previous, value) { node[key] = value },
  insert(node, parent, anchor) {
    if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1)
    node.parent = parent
    parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
  },
  remove(node) { node.parent.children.splice(node.parent.children.indexOf(node), 1) },
  parentNode: node => node.parent,
  nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1],
})
const nodes = node => [node, ...(node.children || []).flatMap(nodes)]
const text = node => nodes(node).map(child => child.text).join('').trim()
const tick = () => new Promise(resolve => setImmediate(resolve))

function mount(t, script, props, imports) {
  const component = {}
  script.runInNewContext({ exports: component, Set, require(name) {
    if (name === 'vue') return Vue
    if (name in imports) return imports[name]
    throw Error('Unexpected import ' + name)
  } })
  const root = element('root')
  const app = renderer.createApp(() => Vue.h(component.default, { ...props }))
  // Keep the real template and Vue's node updates. Replace the portal and
  // dropdowns with local controls exposing the same model and slot events.
  for (const tag of ['button', 'option', 'tag', 'spin', 'alert', 'empty', 'modal']) {
    app.component('a-' + tag, (attrs, { slots }) => Vue.h(tag, attrs, slots.default?.()))
  }
  for (const icon of ['refresh', 'plus', 'copy']) app.component('icon-' + icon, () => null)
  app.component('a-drawer', (attrs, { slots }) => attrs.visible ? Vue.h('aside', attrs, slots.default()) : null)
  app.component('a-select', (attrs, { slots }) => Vue.h('select', { ...attrs, onChange: attrs['onUpdate:modelValue'] }, slots.default()))
  app.mount(root)
  t.after(() => app.unmount())
  const find = tag => nodes(root).filter(n => n.tag === tag)
  const button = label => find('button').find(n => text(n) === label || n['aria-label'] === label)
  async function click(label) {
    const control = button(label)
    assert.ok(control, label)
    control.onClick({})
    await tick()
  }
  return { root, find, button, click }
}

test('retry preview shows the original target, production warning and exact cursor before a separate confirmation', async t => {
  const events = []
  const review = {
    kind: 'retry', tabId: 'old', reason: '若未送达会执行原请求',
    connection: { name: '报表库', db_type: 'postgres', env: '生产', host: 'db.local', port: 5432, username: 'report' },
    context: { catalog: 'shop', namespace: 'sales' },
    input: { mode: 'current', sql: 'SELECT 1;\nSELECT 2', cursor: 13, request_id: 'original' },
  }
  const { root, find, click } = mount(t, compile('QuerySubmissionReview'), {
    review, onConfirm: () => events.push('confirm'), onCancel: () => events.push('cancel'),
  }, { '@/utils/dbType': { getDbTypeLabel: () => 'PostgreSQL' } })
  assert.match(text(root), /生产.*报表库.*PostgreSQL.*db.local.*5432.*report.*shop.*sales.*第 2 行，第 4 列/s)
  assert.equal(find('alert')[0].type, 'error')
  assert.equal(text(find('pre')[0]), review.input.sql)
  assert.deepEqual(events, [])
  await click('确认重试原请求')
  assert.deepEqual(events, ['confirm'])
})

const record = id => ({ id, connection_id: 5, connection_name: '测试连接', db_type: 'postgres', target_token: 'target',
  catalog: 'shop', namespace: 'sales', sql: 'SELECT ' + id, created_at: '2026-01-02T12:00:00Z', duration_ms: 7, status: 'success' })
const batch = (start, count) => Array.from({ length: count }, (_, i) => record(start - i))

function drawer(t, clipboard) {
  const requests = [], opened = []
  const props = Vue.shallowReactive({ visible: false, connections: [{ id: 5, name: '测试连接' }],
    onOpen: item => opened.push(item), 'onUpdate:visible': value => { props.visible = value } })
  const view = mount(t, history, props, {
    '@/api/query': { listQueryHistory: params => new Promise((resolve, reject) =>
      requests.push({ params, respond: data => resolve({ data }), fail: message => reject(Error(message)) })) },
    '@/composables/useQueryExecution': { queryError: err => err.message },
    '@/utils/dbType': { getDbTypeLabel: name => name },
    './SqlCopyButton.vue': { default: createSqlCopyButton(clipboard) },
  })
  const filter = async (label, value) => {
    view.find('select').find(n => n['aria-label'] === label).onChange(value)
    await tick()
  }
  const previews = () => view.find('pre').filter(node => node.class.includes('preview')).map(text)
  assert.equal(requests.length, 0)
  props.visible = true
  return { ...view, requests, opened, props, filter, previews }
}

test('history copies one complete step from a collapsed preview without opening or executing it', async t => {
  const copied = [], messages = []
  const { requests, previews, opened, find, props } = drawer(t, {
    copyText: async value => copied.push(value),
    Message: { success: value => messages.push(value) },
  })
  await tick()
  const sql = "  SELECT '" + 'x'.repeat(300) + "';\r\n-- 保留尾注  "
  requests[0].respond([{ ...record(10), sql, truncated: true }, record(9), { ...record(8), sql: '  \n' }])
  await tick()
  const buttons = find('button').filter(node => text(node) === '复制 SQL')
  assert.equal(buttons.length, 3)
  assert.equal(buttons[2].disabled, true)
  const preview = previews()[0]
  assert.ok(preview.length < sql.length)
  let stopped = 0, prevented = 0
  buttons[0].onMousedown({ preventDefault() { prevented++ } })
  for (const button of buttons) await button.onClick({ stopPropagation() { stopped++ } })
  assert.equal(stopped, 3)
  assert.equal(prevented, 1)
  assert.deepEqual(copied, [sql, 'SELECT 9'])
  assert.deepEqual(messages, ['SQL 已复制', 'SQL 已复制'])
  assert.equal(props.visible, true)
  assert.equal(previews()[0], preview)
  assert.deepEqual(opened, [])
  assert.equal(requests.length, 1)
})

test('SQL copy button guards missing text and surfaces clipboard errors without reporting success', async t => {
  const errors = [], success = []
  const props = Vue.reactive({ text: null, label: '复制源端定义' })
  const { button } = mount(t, compile('SqlCopyButton'), props, {
    '@/utils/clipboard': { copyText: async () => { throw Error('denied') } },
    '@arco-design/web-vue': { Message: { error: msg => errors.push(msg), success: msg => success.push(msg) } },
  })
  const copy = button(props.label)
  assert.equal(copy.disabled, true)
  await copy.onClick({ stopPropagation() {} })
  assert.deepEqual(errors, [])
  props.text = 'SELECT 1;'
  await Vue.nextTick()
  assert.equal(copy.disabled, false)
  await copy.onClick({ stopPropagation() {} })
  assert.deepEqual(errors, ['复制源端定义失败'])
  assert.deepEqual(success, [])
})

test('personal history advances from the last displayed row and retries a failed next page without skipping rows', async t => {
  const { requests, previews, find, button, click } = drawer(t)
  await tick()
  assert.equal(requests[0].params.limit, 21)
  assert.equal(requests[0].params.scope, undefined)
  requests[0].respond(batch(43, 21))
  await tick()
  assert.equal(previews().length, 20)
  await click('加载更早记录')
  assert.equal(requests[1].params.before_id, 24)
  requests[1].fail('暂时无法读取')
  await tick()
  assert.match(text(find('alert')[0]), /暂时无法读取/)
  assert.equal(previews().length, 20)
  await click('重试')
  assert.equal(requests[2].params.before_id, 24)
  requests[2].respond(batch(23, 21))
  await tick()
  await click('加载更早记录')
  assert.equal(requests[3].params.before_id, 4)
  requests[3].respond(batch(3, 3))
  await tick()
  assert.deepEqual(previews(), batch(43, 43).map(r => r.sql))
  assert.equal(button('加载更早记录'), undefined)
})

test('combined filters reset the cursor and late pages, errors or closed-drawer responses cannot replace a newer search', async t => {
  const { requests, previews, find, props, filter, click } = drawer(t)
  await tick()
  requests[0].respond(batch(100, 21))
  await tick()
  await click('加载更早记录')
  await filter('按连接筛选', 5)
  await filter('按执行状态筛选', 'failed')
  assert.equal(requests[2].params.before_id, undefined)
  assert.equal(requests[3].params.connection_id, 5)
  assert.equal(requests[3].params.status, 'failed')
  assert.equal(requests[3].params.before_id, undefined)
  requests[3].respond([{ ...record(6), status: 'failed' }])
  await tick()
  requests[2].fail('过期错误')
  requests[1].respond(batch(80, 21))
  await tick()
  assert.deepEqual(previews(), ['SELECT 6'])
  assert.equal(find('alert').length, 0)
  await filter('按连接筛选', '')
  await filter('按执行状态筛选', '')
  assert.equal(requests.at(-1).params.connection_id, undefined)
  assert.equal(requests.at(-1).params.status, undefined)
  const pending = requests.at(-1)
  find('aside')[0].onCancel()
  await tick()
  assert.equal(props.visible, false)
  props.visible = true
  await tick()
  requests.at(-1).respond([])
  await tick()
  pending.respond(batch(60, 2))
  await tick()
  assert.equal(find('empty').length, 1)
  assert.deepEqual(previews(), [])
})

test('history distinguishes errors and empty results, expands full SQL and opens one unchanged new or legacy record', async t => {
  const { requests, previews, root, find, opened, click } = drawer(t)
  await tick()
  requests[0].fail('读取失败')
  await tick()
  assert.equal(find('empty').length, 0)
  await click('重试')
  assert.equal(requests[1].params.before_id, undefined)
  const failed = { ...record(10), status: 'failed', error: '找不到 <orders>', sql: 'SELECT ' + 'x'.repeat(300),
    row_count: 23, affected_rows: 0, truncated: true }
  const legacy = { ...record(9), connection_id: 77, namespace: 'archive', catalog: undefined, target_token: undefined }
  requests[1].respond([failed, legacy])
  await tick()
  assert.match(text(root), /失败.*7 ms.*shop \/ sales.*找不到 <orders>.*archive/s)
  assert.ok(previews()[0].length < failed.sql.length)
  await click('查看详情')
  assert.equal(previews()[0], failed.sql)
  assert.match(text(root), /读取 23 行 · 影响 0 行.*结果已截断/s)
  await click('收起')
  assert.ok(previews()[0].length < failed.sql.length)
  assert.doesNotMatch(text(root), /结果已截断/)
  await click('在新标签打开')
  assert.deepEqual(opened, [failed])
  find('button').filter(n => text(n) === '在新标签打开')[1].onClick()
  assert.deepEqual(opened, [failed, legacy])
  assert.equal(requests.length, 2)
  await click('刷新执行历史')
  requests[2].respond([])
  await tick()
  assert.equal(find('alert').length, 0)
  assert.equal(find('empty').length, 1)
})

function resultGrid(t, names, rows, denied = false) {
  const copied = [], success = [], errors = [], details = []
  const props = Vue.shallowReactive({ columns: names.map(name => ({ name, type: 'TEXT' })), rows, offset: 50,
    selectedRows: new Set(), disabled: false, 'onUpdate:selectedRows': selected => { props.selectedRows = selected },
    onDetail: detail => details.push({ ...detail }) })
  const view = mount(t, grid, props, {
    '@arco-design/web-vue': { Message: { success: msg => success.push(msg), error: msg => errors.push(msg) } },
    '@/utils/clipboard': { copyText: async value => { if (denied) throw Error('denied'); copied.push(value) } },
  })
  const toggle = async index => { view.find('input')[index].onChange({}); await Vue.nextTick() }
  return { ...view, props, copied, success, errors, details, toggle }
}

test('non-contiguous selected rows copy in page order with one header, page offset and row numbers excluded', async t => {
  const { button, click, toggle, find, copied, success } = resultGrid(t, ['id', 'id'], [[11, 12], [21, 22], [31, 32]])
  assert.ok(button('复制已选 0 行').disabled)
  assert.equal(find('input')[1]['aria-label'], '选择第 51 行')
  await toggle(3)
  await toggle(1)
  assert.equal(find('input')[0].indeterminate, true)
  await click('复制已选 2 行')
  assert.equal(copied[0], 'id\tid\n11\t12\n31\t32')
  assert.match(success[0], /2 行/)
  await click('复制本页')
  assert.equal(copied[1], 'id\tid\n11\t12\n21\t22\n31\t32')
  await toggle(0)
  assert.ok(find('input').every(input => input.checked))
  await toggle(0)
  assert.ok(button('复制已选 0 行').disabled)
})

test('TSV preserves positional data and quotes, separates NULL from empty text and leaves single-cell details untouched', async t => {
  const { copied, click, details, find } = resultGrid(t, ['=列名', '内容', '空', '空', '长整数'], [
    ['=1+2', '中文\t换行\n"引号"', null, '', '9007199254740993'],
    [' +1+2', '@name', '-1+2', -12.5, 'a\rb'],
  ])
  await click('复制本页')
  assert.equal(copied[0], [
    "'=列名\t内容\t空\t空\t长整数",
    "'=1+2\t\"中文\t换行\n\"\"引号\"\"\"\tNULL\t\t9007199254740993",
    "' +1+2\t'@name\t'-1+2\t-12.5\t\"a\rb\"",
  ].join('\n'))
  find('td')[0].children[0].onClick()
  find('td')[1].children[0].onClick()
  assert.deepEqual(details, [{ title: '=列名', text: '=1+2' }, { title: '内容', text: '中文\t换行\n"引号"' }])
})

test('disabled or unselected controls never copy and clipboard denial has no success message', async t => {
  const { props, button, click, toggle, find, errors, success } = resultGrid(t, ['id'], [[1]], true)
  await click('复制已选 0 行')
  await toggle(1)
  props.disabled = true
  await tick()
  assert.ok(button('复制本页').disabled && button('复制已选 1 行').disabled)
  assert.ok(find('input').every(input => input.disabled))
  await click('复制本页')
  await click('复制已选 1 行')
  assert.deepEqual(errors, [])
  props.disabled = false
  await tick()
  await click('复制已选 1 行')
  assert.match(errors[0], /复制失败/)
  assert.deepEqual(success, [])
})
