import { readFileSync } from 'node:fs'
import vm from 'node:vm'
import * as Vue from 'vue'
import { parse } from '@vue/compiler-sfc'
import { compile } from '@vue/compiler-dom'
import { migrationDataIssueUtils } from './migration-report.mjs'

const source = readFileSync(new URL('../../src/components/MigrationOriginalError.vue', import.meta.url), 'utf8')
const template = parse(source).descriptor.template.content
const code = compile(template, { mode: 'function', prefixIdentifiers: true }).code
const render = vm.runInNewContext(`(function() { ${code} })()`, { Vue })

export const MigrationOriginalError = {
  props: ['error', 'heading', 'driverError'],
  emits: ['copy'],
  setup: (props, { emit }) => ({ emit, driverText: Vue.computed(() => migrationDataIssueUtils.formatDriverError(props.driverError)) }),
  render,
}
