import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import { compileScript, parse } from '@vue/compiler-sfc'
import { renderToString } from 'vue/server-renderer'
import ts from 'typescript'
import * as Vue from 'vue'
import { dbTypeUtils } from './helpers/connection-database.mjs'

const component = path => parse(readFileSync(new URL(`../src/${path}.vue`, import.meta.url), 'utf8')).descriptor
const tag = compileScript(component('components/MigrationDbTypeTag'), { id: 'db-type-tag', inlineTemplate: true })
const context = { exports: {}, require(id) {
  if (id === 'vue') return Vue
  if (id === '@/utils/dbType') return dbTypeUtils
  throw new Error(`Unexpected import ${id}`)
} }
vm.runInNewContext(ts.transpileModule(tag.content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText, context)

const migration = component('views/MigrationView').template.content
const incremental = component('views/IncrementalMigrationPanel').template.content

for (const [tab, source, target] of [
  ['data-migrate', 'selectedSrc', 'selectedDst'],
  ['view-migrate', 'vmSelectedSrc', 'vmSelectedDst'],
  ['object-migrate', 'omSelectedSrc', 'omSelectedDst'],
  ['incremental', 'selectedSrc', 'selectedDst'],
]) {
  test(`${tab} headers show the type of each selected connection independently`, async () => {
    const panel = tab === 'incremental' ? incremental : migration.split(`<a-tab-pane key="${tab}"`)[1].split('</a-tab-pane>')[0]
    const headers = panel.match(/<div class="conn-card-header">[\s\S]*?<\/div>/g)
    assert.equal(headers?.length, 2)
    const render = Vue.compile(headers.join(''))
    const selection = { dataMigrate: {}, [source]: undefined, [target]: undefined }
    async function headings() {
      const app = Vue.createSSRApp({ setup: () => selection, render })
      app.component('MigrationDbTypeTag', context.exports.default)
      app.component('a-tag', ({ color }, { slots }) => [`[${color}]`, ...slots.default()])
      for (const name of ['icon-storage', 'icon-download', 'a-tooltip', 'a-button']) app.component(name, () => null)
      return (await renderToString(app)).replace(/<[^>]+>/g, '').replace(/\s+/g, '')
    }

    assert.equal(await headings(), '源库目标库')
    selection[source] = { db_type: 'mysql' }
    assert.equal(await headings(), '源库[orange]MySQL目标库')
    selection[target] = { db_type: 'postgres' }
    assert.equal(await headings(), '源库[orange]MySQL目标库[blue]PostgreSQL')
    selection[target] = { db_type: 'dameng' }
    assert.equal(await headings(), '源库[orange]MySQL目标库[purple]达梦')
    selection[source] = undefined
    assert.equal(await headings(), '源库目标库[purple]达梦')
  })
}
