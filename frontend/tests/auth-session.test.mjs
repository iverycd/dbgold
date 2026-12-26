import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import * as axios from 'axios'
import * as pinia from 'pinia'
import ts from 'typescript'
import * as vue from 'vue'

function page(initial = 'first') {
  const storage = new Map([['token', initial]])
  const localStorage = {
    getItem: key => storage.get(key) ?? null,
    setItem: (key, value) => storage.set(key, value),
    removeItem: key => storage.delete(key),
  }
  const window = Object.assign(new EventTarget(), { location: { href: '/query' } })
  function load(path, deps, globals = {}) {
    const source = readFileSync(new URL('../src/' + path, import.meta.url), 'utf8')
    const { outputText } = ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    })
    const context = { exports: {}, require: id => deps[id], localStorage, window, Event, ...globals }
    vm.runInNewContext(outputText, context)
    return context.exports
  }
  const client = load('api/index.ts', { axios })
  const authApi = load('api/auth.ts', { './index': client })
  const { useAuthStore } = load('stores/auth.ts', { vue, pinia, '@/api': client, '@/api/auth': authApi })
  const auth = useAuthStore(pinia.createPinia())
  const api = client.default
  const sent = []
  api.defaults.adapter = async config => {
    sent.push(config)
    return { config, data: { token: 'second', user: { id: 2 } } }
  }
  const cleanup = []
  const query = load('api/query.ts', { './index': client }, { fetch: async (url, init) => cleanup.push({ url, ...init }) })
  return { window, localStorage, sent, auth, api, cleanup, query }
}

test('query requests never adopt another tab’s token, even before the storage event', async () => {
  const { api, sent, localStorage } = page()
  await api.get('/query/history')
  assert.equal(sent[0].headers.Authorization, 'Bearer first')
  const pending = api.post('/query/sessions/example/executions', { sql: 'select 1' })
  localStorage.setItem('token', 'second')
  await assert.rejects(pending, /登录状态已变更/)
  await assert.rejects(api.post('/query/sessions'), /登录状态已变更/)
  localStorage.removeItem('token')
  await assert.rejects(api.get('/query/history'), /登录状态已变更/)
  assert.equal(sent.length, 1)
})

test('a late query session is discarded with the credentials that created it', async () => {
  const { api, query, cleanup, localStorage } = page()
  api.defaults.adapter = async config => {
    localStorage.setItem('token', 'second')
    return { data: { id: 'late' }, config }
  }
  const created = await query.createQuerySession({ connection_id: 1 })
  created.discard()
  assert.equal(cleanup.length, 1)
  assert.equal(cleanup[0].url, '/api/query/sessions/late')
  assert.equal(cleanup[0].method, 'DELETE')
  assert.equal(cleanup[0].headers.Authorization, 'Bearer first')
  assert.equal(cleanup[0].keepalive, true)
})

test('login and public requests work without credentials and login updates the page token', async () => {
  const { api, auth, sent, localStorage } = page(null)
  await api.get('/tickets/captcha')
  await api.get('/version')
  await auth.login('user', 'password')
  assert.ok(sent.every(request => !request.headers.Authorization))
  await api.get('/connections')
  assert.equal(sent.at(-1).headers.Authorization, 'Bearer second')
  assert.equal(localStorage.getItem('token'), 'second')
  auth.logout()
  assert.equal(localStorage.getItem('token'), null)
  await api.get('/tickets/captcha')
  assert.equal(sent.at(-1).headers.Authorization, undefined)
})

test('a stale 401, failed profile request or old logout cannot sign out the new account', async () => {
  const { api, auth, localStorage, window } = page()
  api.defaults.adapter = async config => {
    localStorage.setItem('token', 'second')
    throw new axios.AxiosError('expired', undefined, config, null, { status: 401 })
  }
  await auth.fetchMe()
  assert.equal(localStorage.getItem('token'), 'second')
  assert.equal(window.location.href, '/query')
  assert.equal(auth.token, null)
  auth.logout()
  assert.equal(localStorage.getItem('token'), 'second')
})

test('late profile responses cannot replace or remove a newer login in the same tab', async () => {
  for (const failed of [false, true]) {
    const { api, auth, localStorage } = page()
    const send = api.defaults.adapter
    let finish
    api.defaults.adapter = config => config.url === '/auth/me'
      ? new Promise((resolve, reject) => { finish = () => failed ? reject(Error()) : resolve({ data: { id: 1 } }) })
      : send(config)
    const pending = auth.fetchMe()
    await auth.login('next', 'password')
    finish()
    await pending
    assert.equal(auth.user.id, 2)
    assert.equal(auth.token, 'second')
    assert.equal(localStorage.getItem('token'), 'second')
  }
})

test('only a 401 for the active session clears its credentials and redirects', async () => {
  const { api, auth, localStorage, window } = page()
  api.defaults.adapter = async config => {
    throw new axios.AxiosError('unauthorized', undefined, config, null, { status: 401 })
  }
  await assert.rejects(auth.login('user', 'incorrect'), /unauthorized/)
  assert.equal(localStorage.getItem('token'), 'first')
  assert.equal(window.location.href, '/query')
  await assert.rejects(api.get('/query/history'), /unauthorized/)
  assert.equal(localStorage.getItem('token'), null)
  assert.equal(window.location.href, '/login')
})

test('query pages can handle session expiry before the default redirect', async () => {
  const { api, localStorage, window } = page()
  let handled = false
  window.addEventListener('dbgold:session-expired', event => {
    handled = localStorage.getItem('token') === null
    event.preventDefault()
  })
  api.defaults.adapter = async config => {
    throw new axios.AxiosError('expired', undefined, config, null, { status: 401 })
  }
  await assert.rejects(api.get('/query/history'), /expired/)
  assert.equal(handled, true)
  assert.equal(window.location.href, '/query')
})
