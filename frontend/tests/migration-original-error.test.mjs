import assert from 'node:assert/strict'
import test from 'node:test'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { MigrationOriginalError } from './helpers/migration-original-error.mjs'

async function renderError(props) {
  const copied = [], buttons = new Map()
  const app = createSSRApp(MigrationOriginalError, { ...props, onCopy: value => copied.push(value) })
  app.component('a-button', {
    setup(_, { slots, attrs }) {
      return () => {
        const children = slots.default()
        buttons.set(children[0].children, attrs.onClick)
        return h('button', children)
      }
    },
  })
  return { html: await renderToString(app), buttons, copied }
}

test('compact repair errors keep the original visible and copy the full collapsed driver details independently', async () => {
  const error = '  pq: syntax error\r\n  at or near 2  '
  const driverError = { message: 'syntax error\n  at or near 2', sql_state: '42601', column: '0', detail: '<unexpected>' }
  const { html, buttons, copied } = await renderError({ compact: true, error, driverError })
  assert.match(html, /原始报错[^]*pq: syntax error[^]*<details[^>]*><summary>数据库驱动异常详情<\/summary>/)
  assert.doesNotMatch(html, /<details[^>]*\bopen\b/)
  assert.match(html, /SQLSTATE：42601\n列：0\nDETAIL：&lt;unexpected&gt;[^]*复制驱动异常[^]*<\/details>/)
  buttons.get('复制报错')()
  buttons.get('复制驱动异常')()
  assert.deepEqual(copied, [error, 'syntax error\n  at or near 2\nSQLSTATE：42601\n列：0\nDETAIL：<unexpected>'])
})

test('compact errors keep the driver message visible when the original is repeated or missing', async () => {
  const driverError = { message: '  missing column  ', hint: 'check column names' }
  for (const error of [driverError.message, undefined, '  ']) {
    const { html, buttons, copied } = await renderError({ compact: true, heading: '步骤报错', error, driverError })
    assert.match(html, /步骤报错[^]*missing column[^]*<details/)
    buttons.get('复制报错')()
    buttons.get('复制驱动异常')()
    assert.deepEqual(copied, [driverError.message, '  missing column  \nHINT：check column names'])
  }
})

test('ordinary reports still show driver diagnostics inline without repeating the same error', async () => {
  const driverError = { message: 'missing column', hint: 'check column names' }
  const { html, buttons, copied } = await renderError({ error: driverError.message, driverError })
  assert.doesNotMatch(html, /<details|original-error-compact|原始报错/)
  assert.match(html, /数据库驱动异常[^]*missing column\nHINT：check column names/)
  assert.deepEqual([...buttons.keys()], ['复制驱动异常'])
  buttons.get('复制驱动异常')()
  assert.deepEqual(copied, ['missing column\nHINT：check column names'])
})

test('a missing error never offers to copy the placeholder or shows an empty disclosure', async () => {
  for (const compact of [true, false]) {
    const empty = await renderError({ compact, error: '  ', driverError: { message: '' } })
    assert.match(empty.html, /未保存该对象的错误原文/)
    assert.doesNotMatch(empty.html, /<details|复制/)
    assert.equal(empty.buttons.size, 0)
    const original = await renderError({ compact, error: 'table not found' })
    assert.doesNotMatch(original.html, /<details|数据库驱动异常/)
    original.buttons.get('复制报错')()
    assert.deepEqual(original.copied, ['table not found'])
  }
})
