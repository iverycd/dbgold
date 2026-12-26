import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'

const { descriptor } = parse(readFileSync(new URL('../src/components/IncrementalCutoverDialog.vue', import.meta.url), 'utf8'))
const script = ts.transpileModule(`${descriptor.scriptSetup.content}
  export { open, mode, scope, confirmed, loading, error, refreshScope, invalidate, submit };`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText

function dialog() {
  const previews = [], requests = [], events = []
  const context = {
    exports: {},
    defineEmits: () => event => events.push(event),
    defineExpose: () => {},
    require(id) {
      if (id === 'vue') return Vue
      if (id === '@arco-design/web-vue') return { Message: { success() {} } }
      if (id === '@/api/migration') return {
        previewIncrementalCutover: (job, mode) => new Promise((resolve, reject) => previews.push({ job, mode, resolve, reject })),
        prepareIncrementalCutover: async (...request) => requests.push(request),
      }
      throw new Error('Unknown import ' + id)
    },
  }
  vm.runInNewContext(script, context)
  return { ui: context.exports, previews, requests, events }
}

test('a late instance preview cannot replace the confirmed table scope', async () => {
  const { ui, previews, requests, events } = dialog()
  ui.open('job')
  assert.equal(previews[0].mode, 'instance')
  ui.mode.value = 'tables'
  const next = ui.refreshScope()
  previews[1].resolve({ data: { scope_hash: 'tables-hash', effective_tables: ['orders'] } })
  await next
  previews[0].resolve({ data: { scope_hash: 'old' } })
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(ui.scope.value.scope_hash, 'tables-hash')
  assert.equal(await ui.submit(), false)
  ui.confirmed.value = true
  assert.equal(await ui.submit(), true)
  assert.deepEqual(requests, [['job', 'tables', 'tables-hash']])
  assert.deepEqual(events, ['prepared'])
})

test('failed or cancelled preview invalidates the previous approval', async () => {
  const { ui, previews, requests } = dialog()
  ui.open('job1')
  ui.confirmed.value = true
  ui.invalidate()
  ui.open('job2')
  previews[1].reject({ response: { data: { error: '日志不可见' } } })
  previews[0].resolve({ data: { scope_hash: 'late' } })
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(ui.error.value, '日志不可见')
  assert.equal(ui.confirmed.value, false)
  assert.equal(await ui.submit(), false)
  assert.equal(requests.length, 0)
})

test('content waiver records a separate, non-empty reason per confirmation', () => {
  const source = readFileSync(new URL('../src/components/confirmIncrementalWaiver.ts', import.meta.url), 'utf8')
  const prompts = [], approved = [], warnings = []
  const context = {
    exports: {},
    require(id) {
      if (id === 'vue') return Vue
      if (id === '@arco-design/web-vue') return {
        Textarea: 'textarea',
        Modal: { confirm: options => prompts.push(options) },
        Message: { warning: message => warnings.push(message) },
      }
      throw new Error('Unknown import ' + id)
    },
  }
  vm.runInNewContext(ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText, context)
  const ask = () => context.exports.confirmIncrementalWaiver(reason => approved.push(reason))
  ask()
  const input = prompts[0].content().children[1].props.onInput
  for (const reason of [' ', '字'.repeat(501)]) {
    input(reason)
    assert.equal(prompts[0].onBeforeOk(), false)
  }
  input('  已核对历史差异  ')
  assert.equal(prompts[0].onBeforeOk(), true)
  prompts[0].onOk()
  ask()
  assert.equal(prompts[1].onBeforeOk(), false)
  assert.equal(warnings.length, 3)
  assert.deepEqual(approved, ['已核对历史差异'])
})
