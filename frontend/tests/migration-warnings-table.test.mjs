import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import Arco from '@arco-design/web-vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import * as Vue from 'vue'
import { migrationReportUtils } from './helpers/migration-report.mjs'

const { descriptor } = parse(readFileSync(new URL('../src/components/MigrationWarningsTable.vue', import.meta.url), 'utf8'))
const script = compileScript(descriptor, { id: 'migration-warnings', inlineTemplate: true })
const { outputText } = ts.transpileModule(script.content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
})

function mount(t, warnings, mongoPlan) {
  const copied = []
  const context = { exports: {}, require(id) {
    if (id === 'vue') return Vue
    if (id === '@arco-design/web-vue') return { Message: { success() {}, error: assert.fail } }
    if (id === '@/utils/clipboard') return { copyText: async text => copied.push(text) }
    throw new Error(`Unexpected component import ${id}`)
  } }
  vm.runInNewContext(outputText, context)
  const element = tag => ({ tag, children: [] })
  const root = element('root')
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
  const job = { src_db_type: 'mysql', dst_db_type: mongoPlan ? 'mongodb' : 'gbase8a' }
  const summarize = warnings => migrationReportUtils.summarizeMigrationWarnings({ warnings, mongo_preflight: mongoPlan }, job)
  const summary = Vue.shallowRef(summarize(warnings))
  const app = renderer.createApp(() => Vue.h(context.exports.default, { summary: summary.value, showSummary: !!mongoPlan }))
  app.component('a-button', Arco.Button)
  app.component('a-pagination', Arco.Pagination)
  app.component('a-tag', Arco.Tag)
  app.mount(root)
  t.after(() => app.unmount())
  const nodes = node => [node, ...(node.children || []).flatMap(nodes)]
  const find = tag => nodes(root).filter(node => node.tag === tag)
  const groups = () => find('button').filter(node => node['aria-expanded'] !== undefined)
  const text = node => nodes(node).map(child => child.text).join('')
  const replaceWarnings = async warnings => {
    summary.value = summarize(warnings)
    await Vue.nextTick()
  }
  return { groups, find, text, copied, replaceWarnings }
}

async function click(node) {
  assert.ok(node, 'expected a visible control')
  node.onClick({})
  await Vue.nextTick()
}

test('warning groups start collapsed and paginate independently with the original DDL on the matching row', async t => {
  const ddl = "CREATE TABLE orders_11 (id INT PRIMARY KEY)\nCOMMENT '<sample>&';"
  const reason = 'GBase 8a 无法保证主键或唯一性约束，需在写入端防止重复值'
  const warnings = Array.from({ length: 11 }, (_, i) => ({
    table: 'orders_' + (i + 1), column: 'PRIMARY', reason, count: 1, source_ddl: i === 10 ? ddl : undefined,
  }))
  warnings.push({ table: 'customers', column: 'idx_name', reason: 'GBase 8a 哈希索引不保留降序', count: 1 })
  const { groups, find, text, copied } = mount(t, warnings)
  const expanded = () => groups().map(button => button['aria-expanded'])
  assert.deepEqual(expanded(), [false, false])
  assert.match(text(groups()[0]), /需核对.*11\s*张表.*11\s*条明细/)
  assert.match(text(groups()[1]), /兼容提示/)
  assert.equal(find('tbody').length, 0)
  await click(groups()[0])
  assert.deepEqual(expanded(), [true, false])
  assert.equal(find('tbody')[0].children.filter(node => node.tag === 'tr').length, 10)
  assert.doesNotMatch(text(find('tbody')[0]), /orders_11/)
  assert.equal(find('details').length, 0)
  await click(groups()[1])
  await click(find('li').find(item => text(item) === '2'))
  assert.deepEqual(expanded(), [true, true])
  assert.match(text(find('tbody')[0]), /orders_11/)
  assert.doesNotMatch(text(find('tbody')[0]), /orders_10/)
  assert.match(text(find('tbody')[1]), /customers/)
  assert.ok(text(find('tbody')[0]).includes(reason))
  assert.deepEqual(find('summary').map(text), ['查看源端 DDL'])
  assert.deepEqual(find('pre').map(text), [ddl])
  await click(find('button').find(button => text(button) === '复制源端 DDL'))
  assert.deepEqual(copied, [ddl])
})

test('expanding all groups retains the literal reason text and omits empty DDL', async t => {
  const reason = '<b>原始原因</b> & 需核对'
  const { groups, find, text } = mount(t, [
    { table: 'orders', column: 'id', reason: '整数越界跳过', count: 3 },
    { table: 'orders', column: 'note', reason, count: 1, source_ddl: '   ' },
  ])
  assert.match(text(groups()[0]), /高风险/)
  assert.ok(text(groups()[1]).includes(reason))
  await click(find('button').find(button => text(button) === '全部展开'))
  assert.deepEqual(groups().map(button => button['aria-expanded']), [true, true])
  assert.ok(find('td').some(cell => text(cell) === reason))
  assert.equal(find('details').length, 0)
  await click(find('button').find(button => text(button) === '全部收起'))
  assert.deepEqual(groups().map(button => button['aria-expanded']), [false, false])
  assert.equal(find('tbody').length, 0)
})

test('replacing the report resets expansion and pagination, even when the group key is unchanged', async t => {
  const row = { table: 'old', column: 'note', reason: '整数越界跳过', count: 1 }
  const { groups, find, text, replaceWarnings } = mount(t, Array(11).fill(row))
  await click(groups()[0])
  await click(find('li').find(item => text(item) === '2'))
  await replaceWarnings([{ ...row, table: 'new' }])
  assert.equal(groups()[0]['aria-expanded'], false)
  await click(groups()[0])
  assert.match(text(find('tbody')[0]), /new/)
  assert.equal(find('li').length, 0)
})

test('an empty warning summary has no groups or details', t => {
  const { groups, find } = mount(t, [])
  assert.equal(groups().length, 0)
  assert.equal(find('table').length, 0)
})

test('MongoDB shows inline level counts and the source table alongside its collection', async t => {
  const { groups, find, text } = mount(t, [], {
    tables: [{ table: 'orders', collection: 'sales', warnings: ['精度变化'] }],
  })
  assert.deepEqual(find('strong').map(text), ['0 组', '1 组', '0 组'])
  assert.match(text(groups()[0]), /1\s*个集合/)
  await click(groups()[0])
  assert.match(text(find('tbody')[0]), /orders\s*→\s*sales/)
})
