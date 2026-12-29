import { readFileSync } from 'node:fs'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import { migrationDataIssueUtils } from './migration-report.mjs'

const source = readFileSync(new URL('../../src/components/MigrationOriginalError.vue', import.meta.url), 'utf8')
const script = compileScript(parse(source).descriptor, { id: 'migration-original-error', inlineTemplate: true })
const { outputText } = ts.transpileModule(script.content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
})
const context = { exports: {}, require(id) {
  if (id === 'vue') return Vue
  if (id === '@/utils/migrationDataIssues') return migrationDataIssueUtils
  throw new Error(`Unexpected component import ${id}`)
} }
vm.runInNewContext(outputText, context)
export const MigrationOriginalError = context.exports.default
