import { readFileSync } from 'node:fs'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'

const source = readFileSync(new URL('../../src/components/SqlCopyButton.vue', import.meta.url), 'utf8')
const script = compileScript(parse(source).descriptor, { id: 'sql-copy-button', inlineTemplate: true })
const compiled = new vm.Script(ts.transpileModule(script.content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText, { filename: 'SqlCopyButton.vue' })

export function createSqlCopyButton({ copyText = async () => {}, Message = { success() {}, error() {} } } = {}) {
  const component = {}
  compiled.runInNewContext({ exports: component, require(id) {
    if (id === 'vue') return Vue
    if (id === '@arco-design/web-vue') return { Message }
    if (id === '@/utils/clipboard') return { copyText }
    throw Error('Unexpected import ' + id)
  } })
  return component.default
}

export const SqlCopyButton = createSqlCopyButton()
