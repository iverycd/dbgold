import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compile } from '@vue/compiler-dom'
import { parse } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'
import { migrationReportUtils } from './helpers/migration-report.mjs'

const view = name => parse(readFileSync(new URL(`../src/views/${name}.vue`, import.meta.url), 'utf8')).descriptor
const history = view('HistoryView')

function loadHistory(query, requests) {
  const source = history.scriptSetup.content + '\nexport { dataStatusOptions, dataQueryObject, readDataQuery, loadDataJobs, dataJobStatusColor, dataJobStatusText }'
  const script = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  const context = { exports: {}, document: { visibilityState: 'hidden' }, require(id) {
    if (id === 'vue') return { ...Vue, onMounted() {}, onBeforeUnmount() {} }
    if (id === 'vue-router') return { useRouter: () => ({}), useRoute: () => ({ query }) }
    if (id === '@/utils/migrationReport') return migrationReportUtils
    if (id === '@/api/migration') return { async listDataMigrationJobs(params) {
      requests.push(params)
      return { data: { items: [], total: 0, page: 1 } }
    } }
    return {}
  } }
  vm.runInNewContext(script.outputText, context)
  return context.exports
}

test('history forwards the warning filter to the server and keeps it distinct from success and failure', async () => {
  const scope = Vue.effectScope()
  try {
    const requests = [], query = { origin: 'batch', page: '2' }
    const page = scope.run(() => loadHistory(query, requests))
    assert.equal(page.dataStatusOptions.find(option => option.value === 'warning').label, '已完成（有警告）')
    for (const status of ['warning', 'done', 'failed']) {
      query.status = status
      page.readDataQuery()
      assert.equal(page.dataQueryObject().status, status)
      await page.loadDataJobs()
      assert.equal(requests.at(-1).status, status)
      assert.equal(requests.at(-1).origin, 'batch')
      assert.equal(requests.at(-1).page, 2)
    }
  } finally { scope.stop() }
})

for (const descriptor of [history, view('BatchMigrationView')]) {
  test(`${descriptor === history ? 'history' : 'batch'} renders a warning only for completed migrations with a warning outcome`, async () => {
    const scope = Vue.effectScope()
    try {
      const column = descriptor.template.content.match(/<a-table-column title="状态"[^>]*>[\s\S]*?<\/a-table-column>/g)
        .find(content => content.includes('record.status'))
      const render = new Function('Vue', compile(column, { mode: 'function', prefixIdentifiers: true }).code)(Vue)
      const page = scope.run(() => loadHistory({}, []))
      const summary = '2 个存储过程、3 个函数创建失败'
      const cell = (status, outcome) => {
        const app = Vue.createSSRApp({ setup: () => ({ ...page, ...migrationReportUtils }), render })
        app.component('a-table-column', { inheritAttrs: false, setup: (_, { slots }) => () => slots.cell({ record: { status, outcome, summary } }) })
        app.component('a-tag', { setup: (_, { slots }) => () => Vue.h('span', slots.default()) })
        app.component('a-tooltip', { inheritAttrs: false, setup: (_, { slots }) => () => slots.default() })
        app.component('icon-loading', { render: () => null })
        return renderToString(app)
      }
      const warning = await cell('done', 'warning')
      assert.match(warning, /color="orange">已完成（有警告）/)
      assert.ok(warning.includes(summary))
      assert.match(await cell('done'), /color="green">(?:✓ 完成|成功)/)
      assert.match(await cell('failed', 'warning'), /color="red">(?:✕ )?失败/)
      assert.match(await cell('cancelled', 'warning'), /color="gray">已取消/)
      assert.match(await cell('running', 'warning'), /color="blue">.*运行中/)
    } finally { scope.stop() }
  })
}
