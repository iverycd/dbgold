import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as Vue from 'vue'
import { compileScript, parse } from '@vue/compiler-sfc'
import Arco from '@arco-design/web-vue'

const { descriptor } = parse(readFileSync(new URL('../src/components/MigrationReportExportButton.vue', import.meta.url), 'utf8'))
const script = compileScript(descriptor, { id: 'report-export-button', inlineTemplate: true })
const context = { exports: {}, require: id => { assert.equal(id, 'vue'); return Vue } }
vm.runInNewContext(ts.transpileModule(script.content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText, context)

function mount(t) {
  const formats = [], props = Vue.reactive({ size: 'small' })
  let focused
  const element = tag => ({
    tag, children: [],
    focus(options) {
      assert.equal(options?.preventScroll, true, 'focusing an Arco popup before positioning must not move the page')
      focused = this
    },
  })
  const host = element('root')
  const renderer = Vue.createRenderer({
    createElement: element, createText: text => ({ text }), createComment: () => ({}),
    setText(node, text) { node.text = text }, setElementText(node, text) { node.text = text },
    patchProp(node, key, previous, value) { node[key] = value },
    insert(node, parent, anchor) {
      node.parent = parent
      parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
    },
    remove(node) { node.parent.children.splice(node.parent.children.indexOf(node), 1) },
    parentNode: node => node.parent,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1],
  })
  const app = renderer.createApp(() => Vue.h(context.exports.default, { ...props, onExport: value => formats.push(value) }))
  app.component('a-button-group', Arco.ButtonGroup)
  app.component('a-button', Arco.Button)
  app.component('a-doption', Arco.Doption)
  app.component('icon-download', () => Vue.h('svg'))
  app.component('icon-down', () => Vue.h('svg'))
  // Render the Arco dropdown inline without its browser-only teleport and positioning.
  app.component('a-dropdown', {
    props: Arco.Dropdown.props,
    emits: Arco.Dropdown.emits,
    setup: (props, { slots, emit }) => () => [
      Vue.cloneVNode(slots.default()[0], { onClick: () => emit('update:popupVisible', !props.popupVisible) }),
      props.popupVisible && Vue.h('ul', slots.content()),
    ],
  })
  app.mount(host)
  t.after(() => app.unmount())
  const nodes = node => [node, ...(node.children || []).flatMap(nodes)]
  const find = tag => nodes(host).filter(node => node.tag === tag)
  const textContent = node => nodes(node).map(child => child.text).join('').trim()
  const [main, trigger] = find('button')
  return { main, trigger, options: () => find('li'), focused: () => focused, textContent, formats, props }
}

test('main action stays HTML after selecting TXT and each menu action emits once', async t => {
  const { main, trigger, options, formats, textContent } = mount(t)
  assert.match(main.class, /arco-btn-size-small/)
  assert.equal(textContent(main), '导出报告')
  assert.equal(trigger['aria-label'], '选择导出格式')
  main.onClick({})
  for (const index of [1, 0]) {
    trigger.onClick({})
    await Vue.nextTick()
    assert.equal(trigger['aria-expanded'], true)
    assert.deepEqual(options().map(textContent), ['HTML（默认）', 'TXT'])
    options()[index].onClick({})
    await Vue.nextTick()
    assert.equal(trigger['aria-expanded'], false)
    main.onClick({})
  }
  assert.deepEqual(formats, ['html', 'txt', 'html', 'html', 'html'])
})

test('keyboard navigation chooses a format and escape dismisses without downloading', async t => {
  const { trigger, options, focused, formats } = mount(t)
  function press(node, key) {
    for (const handler of [node.onKeydown].flat()) handler({ key, preventDefault() {}, stopPropagation() {} })
  }
  press(trigger, 'ArrowDown')
  await Vue.nextTick()
  assert.equal(focused(), options()[0])
  press(focused(), 'ArrowDown')
  assert.equal(focused(), options()[1])
  press(focused(), 'Enter')
  await Vue.nextTick()
  assert.equal(focused(), trigger)
  trigger.onClick({})
  await Vue.nextTick()
  press(focused(), 'Escape')
  await Vue.nextTick()
  assert.equal(focused(), trigger)
  assert.equal(options().length, 0)
  assert.deepEqual(formats, ['txt'])
})

test('disabled or loading blocks both actions and closes an open menu', async t => {
  const { main, trigger, options, formats, props } = mount(t)
  for (const prop of ['disabled', 'loading']) {
    trigger.onClick({})
    await Vue.nextTick()
    props[prop] = true
    await Vue.nextTick()
    assert.equal(options().length, 0)
    if (prop === 'loading') assert.match(main.class, /arco-btn-loading/)
    for (const button of [main, trigger]) {
      assert.equal(button.disabled, true)
      button.onClick({ preventDefault() {} })
    }
    props[prop] = false
    await Vue.nextTick()
  }
  assert.deepEqual(formats, [])
})
