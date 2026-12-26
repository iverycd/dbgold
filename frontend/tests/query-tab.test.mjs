import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import { parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import * as vue from 'vue'

function load(file, globals, deps = {}, expose = '') {
  const source = readFileSync(new URL('../src/' + file, import.meta.url), 'utf8')
  const code = file.endsWith('.vue') ? parse(source).descriptor.scriptSetup.content : source
  const { outputText } = ts.transpileModule(code + expose, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  })
  const context = { exports: {}, require: id => deps[id], ...globals }
  vm.runInNewContext(outputText, context, { filename: file })
  return context.exports
}

function browser() {
  const tabs = [], warnings = [], pushes = [], opens = []
  const window = {
    location: new URL('https://dbgold.test/connections'),
    setTimeout: fn => fn(),
    open(url, name) {
      opens.push([url, name])
      const existing = tabs.find(t => !t.closed && t.name === name)
      if (existing) return existing
      const tab = {
        name, closed: false, opener: window, navigations: [], focuses: 0,
        document: { hasFocus: () => true },
        focus() { this.focuses++ },
        location: { href: 'about:blank', replace(href) {
          tab.navigations.push(href)
          tab.location = new URL(href)
        } },
      }
      tabs.push(tab)
      return tab
    },
  }
  const globals = { window, document: { hasFocus: () => true }, URL, localStorage: { getItem: () => 'current' } }
  const router = { push: path => pushes.push(path), resolve: path => ({ href: '/base' + path }) }
  function mountMenu() {
    return load('components/AppLayout.vue', globals, {
      vue: { ...vue, onMounted() {} },
      'vue-router': { useRouter: () => router, useRoute: () => ({ path: '/connections' }) },
      '@/stores/auth': { useAuthStore: () => ({ token: 'current' }) },
      '@arco-design/web-vue': { Message: { warning: text => warnings.push(text) } },
      '@/utils/queryTab': load('utils/queryTab.ts', globals),
    }, '\nexport { navigate, currentRoute }')
  }
  return { tabs, warnings, pushes, opens, globals, mountMenu }
}

test('the query menu opens once, reuses without navigation across main-page reloads and reopens after close', () => {
  const { tabs, opens, pushes, warnings, mountMenu } = browser()
  const menu = mountMenu()
  menu.navigate('/query')
  menu.navigate('/query')
  mountMenu().navigate('/query')
  assert.equal(tabs.length, 1)
  assert.equal(tabs[0].opener, null)
  assert.equal(tabs[0].focuses, 3)
  assert.deepEqual(tabs[0].navigations, ['https://dbgold.test/base/query'])
  assert.ok(opens.every(([url, name]) => url === '' && name === tabs[0].name))
  tabs[0].closed = true
  menu.navigate('/query')
  assert.equal(tabs.length, 2)
  assert.deepEqual(tabs[1].navigations, tabs[0].navigations)
  assert.equal(menu.currentRoute.value, '/connections')
  assert.deepEqual(warnings, [])
  menu.navigate('/history')
  assert.deepEqual(pushes, ['/history'])
})

test('a blocked popup or stale login leaves the original page untouched and explains what to do', () => {
  const { globals, pushes, warnings, mountMenu } = browser()
  const menu = mountMenu()
  globals.window.open = () => null
  menu.navigate('/query')
  assert.match(warnings[0], /允许.*新标签页/)
  globals.localStorage.getItem = () => 'different'
  menu.navigate('/query')
  assert.match(warnings[1], /登录状态已变更/)
  assert.deepEqual(pushes, [])
})

test('ignored focus prompts manual switching without refreshing or overwriting another page', () => {
  const { tabs, warnings, mountMenu } = browser()
  const menu = mountMenu()
  menu.navigate('/query')
  tabs[0].document.hasFocus = () => false
  menu.navigate('/query')
  assert.match(warnings[0], /手动切换/)
  assert.equal(tabs[0].navigations.length, 1)
  tabs[0].location = new URL('https://dbgold.test/connections')
  menu.navigate('/query')
  assert.equal(tabs[0].location.pathname, '/connections')
  assert.equal(tabs[1].location.pathname, '/base/query')
})
