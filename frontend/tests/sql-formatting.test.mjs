import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'
import { createSqlCopyButton } from './helpers/sql-copy-button.mjs'

const require = createRequire(import.meta.url)
const { EditorState, EditorSelection } = require('@codemirror/state')
const { EditorView, keymap } = require('@codemirror/view')
const { history, undo, redo } = require('@codemirror/commands')
const transpile = source => ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText
const utilsContext = { exports: {}, require }
vm.runInNewContext(transpile(readFileSync(new URL('../src/utils/sqlFormatting.ts', import.meta.url), 'utf8')), utilsContext)
const { createSQLFormatTransaction } = utilsContext.exports

const longSQL = `Create View "LongView" AS select a."OrderId", case when a.Status = 'MiXeD;value' then Coalesce(b.Name, 'Default') else 'Other' end as Label from "Orders" a left join (select OrderId, Name from Details where Enabled = 1) b on a."OrderId" = b.OrderId where a.Status <> 'Closed' and a.Total > 100; -- Keep Comment`

function state(doc, selection) {
  return EditorState.create({ doc, selection, extensions: [history()] })
}
function formatState(input, dbType = 'postgres') {
  const transaction = createSQLFormatTransaction(input, dbType)
  return transaction ? input.update(transaction).state : input
}

test('long view SQL is indented while preserving mixed case, comments and literals', () => {
  const formatted = formatState(state(longSQL)).doc.toString()
  assert.ok(formatted.split('\n').length > 15)
  assert.match(formatted, /\n  a\."OrderId",/)
  assert.match(formatted, /\n  left join \(\n    select/)
  for (const text of ['Create View "LongView" AS', 'select', 'Coalesce', "'MiXeD;value'", "'Default'", '-- Keep Comment']) assert.ok(formatted.includes(text), text)
  assert.equal(createSQLFormatTransaction(state(formatted), 'postgres'), null, 'formatting is idempotent')
})

test('each target database uses its compatible dialect', () => {
  const cases = [
    ['mysql', 'select `OrderId` from `Orders` where Name = \'MiXeD\';'],
    ['postgres', 'select "OrderId"::integer from "Orders";'],
    ['sqlserver', 'select top 10 [OrderId] from [dbo].[Orders];'],
    ['oracle', 'select NVL("OrderId", 0) from "Orders";'],
    ['dameng', 'select NVL("OrderId", 0) from "Orders";'],
    ['oscar', 'select "OrderId" from "Orders";'],
  ]
  for (const [dbType, sql] of cases) assert.ok(formatState(state(sql), dbType).doc.toString().includes('\n'), dbType)
  const pgSQL = 'select "OrderId"::integer from "Orders";'
  const expected = formatState(state(pgSQL)).doc.toString()
  for (const dbType of ['gaussdb', 'highgo', 'vastbase', 'gbase', 'seabox', 'kingbase']) assert.equal(formatState(state(pgSQL), dbType).doc.toString(), expected, dbType)
})

test('selected SQL remains selected and surrounding text is unchanged', () => {
  const prefix = '-- untouched prefix\n', selected = 'select Id, Name from Orders where Id > 1;', suffix = '\nselect unchanged from Other;'
  const input = state(prefix + selected + suffix, EditorSelection.range(prefix.length + selected.length, prefix.length))
  const output = formatState(input)
  assert.ok(output.doc.toString().startsWith(prefix))
  assert.ok(output.doc.toString().endsWith(suffix))
  assert.equal(output.selection.main.from, prefix.length)
  assert.equal(output.selection.main.to, output.doc.length - suffix.length)
  assert.equal(output.sliceDoc(output.selection.main.from, output.selection.main.to), formatState(state(selected)).doc.toString())
})

test('empty text, whitespace selection and parse failures leave state untouched', () => {
  for (const text of ['', ' \n\t ']) assert.equal(createSQLFormatTransaction(state(text), 'mysql'), null)
  const whitespaceSelection = state('select Id from Orders;   ', EditorSelection.range(22, 25))
  assert.equal(createSQLFormatTransaction(whitespaceSelection, 'postgres'), null)
  const input = state("select 'unterminated", EditorSelection.cursor(4))
  assert.throws(() => createSQLFormatTransaction(input, 'postgres'), /Parse error/)
  assert.equal(input.doc.toString(), "select 'unterminated")
  assert.equal(input.selection.main.head, 4)
})

test('formatting is one undo step separate from typing before and after it', () => {
  const original = 'select Id from Orders'
  const target = { state: state(original), dispatch: transaction => { target.state = transaction.state } }
  target.state = target.state.update({ changes: { from: original.length, insert: ';' }, userEvent: 'input.type' }).state
  const beforeFormatting = target.state
  target.state = formatState(target.state)
  const formatted = target.state.doc.toString()
  assert.notEqual(formatted, beforeFormatting.doc.toString())
  assert.equal(undo(target), true)
  assert.equal(target.state.doc.toString(), beforeFormatting.doc.toString())
  assert.equal(redo(target), true)
  assert.equal(target.state.doc.toString(), formatted)
  target.state = target.state.update({ changes: { from: target.state.doc.length, insert: ' ' }, userEvent: 'input.type' }).state
  undo(target)
  assert.equal(target.state.doc.toString(), formatted)
  undo(target)
  assert.equal(target.state.doc.toString(), beforeFormatting.doc.toString())
  undo(target)
  assert.equal(target.state.doc.toString(), original)
})

const descriptor = parse(readFileSync(new URL('../src/components/SqlEditor.vue', import.meta.url), 'utf8')).descriptor
function editor(initialProps) {
  const lifecycle = {}, messages = [], emitted = [], selectionChanges = [], props = Vue.reactive(initialProps)
  let view
  class TestView {
    static theme = EditorView.theme
    static updateListener = EditorView.updateListener
    static editable = EditorView.editable
    constructor(config) { this.state = config.state; view = this }
    dispatch = (spec) => {
      const startState = this.state
      const transaction = spec.state ? spec : startState.update(spec)
      this.state = transaction.state
      for (const listener of this.state.facet(EditorView.updateListener)) {
        listener({ docChanged: transaction.docChanged, selectionSet: !!transaction.selection, startState, state: this.state })
      }
    }
    focus() { this.focused = true }
    destroy() {}
  }
  const context = {
    exports: {}, defineProps: () => props, defineExpose() {},
    defineEmits: () => (event, value) => {
      if (event === 'selection-change') selectionChanges.push(value)
      else emitted.push([event, value])
      if (event === 'update:modelValue') props.modelValue = value
    },
    require: id => {
      if (id === 'vue') return { ...Vue, onMounted: fn => { lifecycle.mount = fn }, onBeforeUnmount() {} }
      if (id === '@codemirror/view') return { ...require(id), EditorView: TestView }
      if (id === '@/utils/sqlFormatting') return utilsContext.exports
      if (id === '@arco-design/web-vue') return { Message: { warning: text => messages.push(text) } }
      return require(id)
    },
  }
  vm.runInNewContext(transpile(`${descriptor.scriptSetup.content}\nexport { editorHost, formatSQL, clearSQL, justCleared, undoClear, getExecutableSQL, getQueryInput, insertIdentifier };`), context)
  context.exports.editorHost.value = {}
  lifecycle.mount()
  const runShortcut = key => view.state.facet(keymap).flat().find(binding => binding.key === key).run(view)
  return { ...context.exports, view, messages, props, emitted, selectionChanges, runShortcut, shortcut: () => runShortcut('Mod-Shift-f') }
}

test('repair and query toolbars copy the full current draft, even without a database for formatting', async () => {
  const copied = [], component = {}
  const script = compileScript(descriptor, { id: 'sql-editor', inlineTemplate: true })
  const copyButton = createSqlCopyButton({ copyText: async text => copied.push(text) })
  vm.runInNewContext(transpile(script.content), { exports: component, require(id) {
    if (id === './SqlCopyButton.vue') return { default: copyButton }
    if (id === '@/utils/sqlFormatting') return utilsContext.exports
    if (id === '@arco-design/web-vue') return { Message: {} }
    if (id === 'vue') return Vue
    return require(id)
  } })
  async function toolbar(props) {
    const buttons = new Map()
    const app = Vue.createSSRApp(component.default, { dialect: 'postgres', showCopy: true, ...props })
    app.component('a-button', (attrs, { slots }) => {
      buttons.set(slots.default().map(child => child.children).join('').trim(), attrs)
      return null
    })
    for (const icon of ['copy', 'align-left', 'eraser']) app.component('icon-' + icon, () => null)
    await renderToString(app)
    return buttons
  }
  const modelValue = "  SELECT 1;\r\nSELECT '第二条';  "
  const query = await toolbar({ modelValue, executionMode: 'session' })
  assert.deepEqual([...query.keys()], ['复制 SQL'])
  await query.get('复制 SQL').onClick({ stopPropagation() {} })
  const repair = await toolbar({ modelValue, clearable: true, formatDbType: 'postgres', readOnly: true })
  assert.deepEqual([...repair.keys()], ['格式化 SQL', '复制 SQL', '清空编辑器'])
  assert.equal(repair.get('清空编辑器').disabled, true)
  assert.equal(repair.get('复制 SQL').disabled, false)
  await repair.get('复制 SQL').onClick({ stopPropagation() {} })
  assert.deepEqual(copied, [modelValue, modelValue])
  const empty = await toolbar({ modelValue: '', clearable: true })
  assert.equal(empty.get('清空编辑器').disabled, true)
  assert.equal(empty.get('复制 SQL').disabled, true)
})

test('clearing one repair step preserves other steps and undo restores the entire edited CRLF draft', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const sql = '  select a, b\r\nfrom t;  \r\n'
  const options = { modelValue: sql, dialect: 'postgres', formatDbType: 'postgres', executionMode: 'document', clearable: true }
  const first = scope.run(() => editor({ ...options }))
  const second = scope.run(() => editor({ ...options }))
  first.formatSQL()
  const formatted = first.props.modelValue
  first.view.dispatch({ changes: { from: 0, insert: ' /* new */ ' }, userEvent: 'input.type' })
  first.view.dispatch({ selection: EditorSelection.range(2, 6) })
  const draft = first.props.modelValue
  assert.ok(draft.includes('\r\n'))
  first.view.focused = false
  first.clearSQL()
  await Vue.nextTick()
  assert.equal(first.getExecutableSQL(), '')
  assert.equal(first.props.modelValue, '')
  assert.equal(first.view.state.selection.main.head, 0)
  assert.equal(first.view.focused, true)
  assert.equal(first.justCleared.value, true)
  assert.equal(first.selectionChanges.at(-1), false)
  assert.equal(undo(first.view), true)
  await Vue.nextTick()
  assert.equal(first.props.modelValue, draft)
  assert.equal(first.justCleared.value, false)
  assert.equal(undo(first.view), true)
  assert.equal(first.props.modelValue, formatted)
  first.clearSQL()
  first.undoClear()
  assert.equal(first.props.modelValue, formatted)
  first.clearSQL()
  first.view.dispatch({ changes: { from: 0, insert: 'SELECT 3' }, userEvent: 'input.type' })
  assert.equal(first.justCleared.value, false)
  first.undoClear()
  assert.equal(first.props.modelValue, 'SELECT 3')
  assert.equal(undo(first.view), true)
  assert.equal(first.props.modelValue, '')
  assert.equal(undo(first.view), true)
  assert.equal(first.props.modelValue, formatted)
  assert.ok(first.emitted.every(([event]) => event === 'update:modelValue'))
  assert.equal(second.props.modelValue, sql)
  assert.deepEqual(second.emitted, [])
})

test('clear and its quick undo guard read-only, pending and empty editors', async t => {
  const scope = Vue.effectScope()
  t.after(() => scope.stop())
  const e = scope.run(() => editor({ modelValue: 'SELECT 1', executionMode: 'document', dialect: 'postgres' }))
  e.clearSQL()
  e.props.clearable = true
  e.props.formatDisabled = true
  e.clearSQL()
  e.props.formatDisabled = false
  e.props.readOnly = true
  e.clearSQL()
  assert.deepEqual(e.emitted, [])
  e.props.readOnly = false
  e.clearSQL()
  e.clearSQL()
  e.props.formatDisabled = true
  e.undoClear()
  assert.deepEqual(e.emitted, [['update:modelValue', '']])
  e.props.readOnly = true
  e.props.formatDisabled = false
  e.undoClear()
  assert.equal(e.props.modelValue, '')
  e.props.readOnly = false
  e.undoClear()
  assert.equal(e.props.modelValue, 'SELECT 1')
})

test('editor button command and shortcut update only their unit and support undo', async () => {
  const scope = Vue.effectScope()
  try {
    const first = scope.run(() => editor({ modelValue: longSQL, dialect: 'postgres', formatDbType: 'gaussdb', executionMode: 'document' }))
    const second = scope.run(() => editor({ modelValue: 'select OtherId from Other;', dialect: 'postgres', formatDbType: 'postgres' }))
    assert.equal(first.view.state.doc.toString(), longSQL, 'mount does not format automatically')
    first.formatSQL()
    await Vue.nextTick()
    const formatted = first.props.modelValue
    assert.ok(formatted.includes('\n'))
    assert.equal(first.getExecutableSQL(), formatted)
    assert.equal(second.props.modelValue, 'select OtherId from Other;')
    undo(first.view)
    await Vue.nextTick()
    assert.equal(first.props.modelValue, longSQL)
    assert.equal(first.shortcut(), true)
    await Vue.nextTick()
    assert.equal(first.props.modelValue, formatted)
    assert.ok(first.emitted.every(([event]) => event === 'update:modelValue'), 'formatting never executes SQL')
  } finally { scope.stop() }
})

test('editor disables formatting dynamically and does not claim the query center shortcut', () => {
  const scope = Vue.effectScope()
  try {
    const e = scope.run(() => editor({ modelValue: 'select Id from Orders;', dialect: 'postgres', formatDbType: 'postgres', formatDisabled: true }))
    e.formatSQL(); e.shortcut()
    assert.equal(e.emitted.length, 0)
    e.props.formatDisabled = false
    e.props.formatDbType = undefined
    assert.equal(e.shortcut(), false)
    e.formatSQL()
    assert.equal(e.emitted.length, 0)
    e.props.formatDbType = 'postgres'
    e.shortcut()
    assert.equal(e.emitted.length, 1)
  } finally { scope.stop() }
})

test('editor reports parse errors without changing its document or selection', () => {
  const scope = Vue.effectScope()
  try {
    const e = scope.run(() => editor({ modelValue: "select 'unterminated", dialect: 'postgres', formatDbType: 'postgres' }))
    e.view.dispatch({ selection: EditorSelection.range(0, e.props.modelValue.length) })
    const selection = e.view.state.selection
    e.formatSQL()
    assert.equal(e.view.state.selection, selection)
    assert.equal(e.view.state.doc.toString(), "select 'unterminated")
    assert.equal(e.emitted.length, 0)
    assert.deepEqual(e.messages, ['格式化失败，请检查 SQL 或目标数据库语法'])
  } finally { scope.stop() }
})

test('read-only editor locks user edits and formatting while a repair request is pending', async () => {
  const scope = Vue.effectScope()
  try {
    const e = scope.run(() => editor({ modelValue: 'select Id from Orders;', dialect: 'postgres', formatDbType: 'postgres', readOnly: true }))
    assert.equal(e.view.state.facet(EditorState.readOnly), true)
    assert.equal(e.view.state.facet(EditorView.editable), false)
    e.formatSQL()
    assert.equal(e.emitted.length, 0)
    e.props.readOnly = false; await Vue.nextTick()
    assert.equal(e.view.state.facet(EditorState.readOnly), false)
    assert.equal(e.view.state.facet(EditorView.editable), true)
    e.formatSQL()
    assert.equal(e.emitted.length, 1)
  } finally { scope.stop() }
})

test('toolbar and execution shortcut both resolve the final statement after its semicolon', () => {
  const scope = Vue.effectScope()
  try {
    const first = "SELECT ';' AS delimiter;"
    const final = 'SELECT 2;'
    const modelValue = `${first}\n${final}\n\n-- trailing comment ;\n`
    const e = scope.run(() => editor({ modelValue, dialect: 'postgres' }))
    const finalEnd = modelValue.indexOf(final) + final.length
    for (const cursor of [0, first.length, finalEnd - 1, finalEnd, finalEnd + 1, modelValue.length]) {
      const expected = cursor === 0 ? first : final
      e.view.dispatch({ selection: EditorSelection.cursor(cursor) })
      assert.equal(e.getExecutableSQL(), expected)
      assert.equal(e.runShortcut('Mod-Enter'), true)
      assert.deepEqual(e.emitted.at(-1), ['execute', expected])
    }
  } finally { scope.stop() }
})

test('session mode sends the full document and UTF-16 cursor or the exact selected text and source line', () => {
  const scope = Vue.effectScope()
  try {
    const sql = "SELECT '🍊';\nSELECT * FROM sales"
    const e = scope.run(() => editor({ modelValue: sql, dialect: 'postgres', executionMode: 'session' }))
    const pos = sql.indexOf('sales')
    e.view.dispatch({ selection: EditorSelection.cursor(pos) })
    assert.deepEqual({ ...e.getQueryInput() }, { mode: 'current', sql, cursor: pos })
    e.view.dispatch({ selection: EditorSelection.range(pos, pos + 5) })
    assert.deepEqual({ ...e.getQueryInput() }, { mode: 'selection', sql: 'sales', lineOffset: 1 })
    e.insertIdentifier('"app"."Orders"')
    assert.equal(e.view.state.doc.toString(), sql.slice(0, pos) + '"app"."Orders"')
    assert.equal(e.runShortcut('Mod-Enter'), true)
    assert.deepEqual(e.emitted.at(-1), ['execute', ''])
  } finally { scope.stop() }
})

test('selection status tracks executable text, and the selection takes priority in statement mode', () => {
  const scope = Vue.effectScope()
  try {
    const first = 'SELECT 1;'
    const second = 'SELECT 2;'
    const modelValue = `${first}\n${second}`
    const e = scope.run(() => editor({ modelValue, dialect: 'postgres' }))
    assert.deepEqual(e.selectionChanges, [false])
    e.view.dispatch({ selection: EditorSelection.range(0, first.length) })
    assert.deepEqual(e.selectionChanges, [false, true])
    assert.equal(e.getExecutableSQL(), first)
    e.runShortcut('Mod-Enter')
    assert.deepEqual(e.emitted.at(-1), ['execute', first])
    e.view.dispatch({ selection: EditorSelection.range(first.length, first.length + 1) })
    assert.deepEqual(e.selectionChanges, [false, true, false])
    assert.equal(e.getExecutableSQL(), second)
    e.runShortcut('Mod-Enter')
    assert.deepEqual(e.emitted.at(-1), ['execute', second])
  } finally { scope.stop() }
})

test('comment-only input has no current statement, and document mode keeps its full SQL', () => {
  const scope = Vue.effectScope()
  try {
    const comments = '-- comment ;\n/* more ; */\n'
    const empty = scope.run(() => editor({ modelValue: comments, dialect: 'postgres' }))
    assert.equal(empty.getExecutableSQL(), '')
    empty.runShortcut('Mod-Enter')
    assert.deepEqual(empty.emitted.at(-1), ['execute', ''])
    const modelValue = '  SELECT 1;\r\nSELECT 2;  \r\n'
    const script = scope.run(() => editor({ modelValue, dialect: 'postgres', executionMode: 'document' }))
    script.view.dispatch({ selection: EditorSelection.range(0, 9) })
    assert.equal(script.getExecutableSQL(), modelValue)
    script.runShortcut('Mod-Enter')
    assert.deepEqual(script.emitted.at(-1), ['execute', modelValue])
    script.view.dispatch({ changes: { from: 0, insert: '-- ' } })
    assert.deepEqual(script.emitted.at(-1), ['update:modelValue', '-- ' + modelValue])
    const formatted = scope.run(() => editor({ modelValue: 'select a, b\r\nfrom t', dialect: 'postgres', executionMode: 'document', formatDbType: 'postgres' }))
    formatted.formatSQL()
    assert.ok(formatted.view.state.doc.lines > 2)
    assert.doesNotMatch(formatted.getExecutableSQL(), /(^|[^\r])\n/)
  } finally { scope.stop() }
})
