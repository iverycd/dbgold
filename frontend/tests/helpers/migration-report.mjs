import { readFileSync } from 'node:fs'
import vm from 'node:vm'
import ts from 'typescript'
import { connectionDatabaseUtils } from './connection-database.mjs'
import { autoRepairUtils } from './auto-repairs.mjs'

const scripts = new Map()
function loadUtility(name, require, globals = {}) {
  if (!scripts.has(name)) {
    const source = readFileSync(new URL(`../../src/utils/${name}.ts`, import.meta.url), 'utf8')
    const { outputText } = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
    scripts.set(name, new vm.Script(outputText, { filename: name + '.ts' }))
  }
  const context = { exports: {}, require, ...globals }
  scripts.get(name).runInNewContext(context)
  return context.exports
}
export const failureGroupUtils = loadUtility('migrationFailureGroups')
export const migrationDataIssueUtils = loadUtility('migrationDataIssues')
export const transferSizeUtils = loadUtility('transferSize')
const warningGroupUtils = loadUtility('migrationWarningGroups')
export const migrationReportUtils = loadUtility('migrationReport', id => {
  if (id === './migrationWarningGroups') return warningGroupUtils
  if (id === './transferSize') return transferSizeUtils
  if (id === './connectionDatabase') return connectionDatabaseUtils
  if (id === './migrationDataIssues') return migrationDataIssueUtils
  throw new Error(`Unexpected report import ${id}`)
})
export const migrationReportPlanUtils = loadUtility('migrationReportPlanDetails', id => {
  if (id === './migrationReport') return migrationReportUtils
  if (id === './migrationDataIssues') return migrationDataIssueUtils
  throw new Error(`Unexpected plan import ${id}`)
})

export function loadRepairUtils() {
  return loadUtility('migrationRepair', id => {
    if (id === './migrationDataIssues') return migrationDataIssueUtils
    throw new Error(`Unexpected repair import ${id}`)
  })
}

export function loadMigrationReportExport({ Blob, document, URL }, overrides = {}) {
  function require(id) {
    if (id === './autoRepairs') return { ...autoRepairUtils, ...overrides.autoRepairUtils }
    if (id === './migrationReport') return { ...migrationReportUtils, ...overrides.reportUtils }
    if (id === './migrationDataIssues') return migrationDataIssueUtils
    if (id === './migrationReportPlanDetails') return migrationReportPlanUtils
    if (id === './migrationReportHtml') return loadUtility('migrationReportHtml', require)
    throw new Error(`Unexpected report export import ${id}`)
  }
  return loadUtility('migrationReportExport', require, { Blob, document, URL })
}
