import { reactive } from 'vue'
import {
  cancelQueryExecution, closeDepartingQuerySession, closeQuerySession, createQuerySession, getQueryExecution,
  getQueryPage, startQueryExecution, type ConfirmationRequired, type QueryContext, type QueryExecution,
  type QueryInput, type QueryResult, type QueryStep,
} from '@/api/query'

export type EditorInput = Pick<QueryInput, 'sql' | 'mode' | 'cursor'> & { lineOffset?: number }
type SubmittedInput = EditorInput & QueryInput

interface ServerError {
  response?: { status: number; data?: { error?: string; code?: string } }
  message?: string
}

export function queryError(error: unknown, fallback: string) {
  const err = error as ServerError
  return err?.response?.data?.error || err?.message || fallback
}

export function isMissingSession(error: unknown) {
  const status = (error as ServerError)?.response?.status
  return status === 404 || status === 410
}

export function newQueryRun() {
  return reactive({
    session: '', execution: '', report: null as QueryExecution | null,
    starting: false, closing: false, cancelRequested: false, sendingCancel: false,
    confirmation: null as { input: SubmittedInput; required: ConfirmationRequired } | null,
    uncertainInput: null as SubmittedInput | null, lineOffset: 0,
    error: '', statusError: '', resultId: '', page: 1, pageSize: 50, rows: [] as unknown[][],
    pageLoading: false, pageError: '', pageVersion: 0, statusVersion: 0, version: 0, timer: undefined as ReturnType<typeof setTimeout> | undefined,
  })
}

export type QueryRun = ReturnType<typeof newQueryRun>

export function isRunning(run: QueryRun) {
  return run.starting || Boolean(run.execution && (!run.report || run.report.status === 'running'))
}

export function resultsFor(run: QueryRun) {
  return (run.report?.steps ?? []).flatMap((step, stepIndex) =>
    (step.results ?? []).map((result, resultIndex) => ({ stepIndex, resultIndex, result, step })))
}

export function selectedResult(run: QueryRun) {
  return resultsFor(run).find(({ result }) => result.id === run.resultId)?.result
}

export function interruptedResult(result?: QueryResult, step?: QueryStep) {
  if (result?.kind !== 'rows' || result.complete || !step || step.status === 'running') return null
  const read = result.read_count === undefined ? '已读取行数未记录' : `已读取 ${result.read_count} 行`
  const reason = step.error || (step.status === 'cancelled' ? '执行已取消' : '数据库未返回详细原因')
  return { counts: `${read}，可查看 ${result.row_count} 行`, reason }
}

function stopTimer(run: QueryRun) {
  if (run.timer !== undefined) clearTimeout(run.timer)
  run.timer = undefined
}

function resetRun(run: QueryRun) {
  stopTimer(run)
  const version = run.version + 1
  const pageVersion = run.pageVersion + 1
  Object.assign(run, newQueryRun(), { version, pageVersion })
}

export async function closeRun(run: QueryRun) {
  if (run.closing) return false
  run.closing = true
  const session = run.session
  const generation = run.version
  try {
    if (session) await closeQuerySession(session)
    if (run.version === generation) resetRun(run)
    return true
  } catch (error) {
    if (run.version !== generation) return true
    if (isMissingSession(error)) { resetRun(run); return true }
    run.error = queryError(error, '关闭会话失败，请重试')
    return false
  } finally {
    if (run.version === generation) run.closing = false
  }
}

export function abandonRun(run: QueryRun, token: string) {
  if (run.session) closeDepartingQuerySession(run.session, token)
  resetRun(run)
}

function expire(run: QueryRun) {
  resetRun(run)
  run.error = '数据库会话或结果已过期。再次执行将创建新会话。'
}

function setTimer(run: QueryRun, delay: number) {
  stopTimer(run)
  run.timer = setTimeout(() => { void refreshExecution(run) }, delay)
}

export async function refreshExecution(run: QueryRun) {
  const { session, execution, version } = run
  if (!session || !execution) return
  const statusVersion = ++run.statusVersion
  try {
    const { data } = await getQueryExecution(session, execution)
    if (run.version !== version || run.execution !== execution || run.statusVersion !== statusVersion) return
    run.statusError = ''
    const previous = selectedResult(run)
    run.report = data
    let current = selectedResult(run)
    if (!current) {
      const first = resultsFor(run)[0]
      if (first) {
        run.resultId = first.result.id
        run.page = 1
        current = first.result
      }
    }
    if (current?.kind === 'rows' && !run.pageLoading && shouldRefreshPage(run, previous, current)) {
      void loadPage(run)
    }
    if (data.status === 'running') setTimer(run, 600)
    else {
      run.cancelRequested = false
      const expiry = Date.parse(data.expires_at ?? '')
      // A status read does not renew the lease. Bound timers also work when the local clock is skewed.
      const delay = Number.isFinite(expiry) ? Math.min(30 * 60_000, Math.max(5000, expiry - Date.now() + 500)) : 60_000
      setTimer(run, delay)
    }
  } catch (error) {
    if (run.version !== version || run.execution !== execution || run.statusVersion !== statusVersion) return
    if (isMissingSession(error)) { expire(run); return }
    run.statusError = queryError(error, '获取执行状态失败，正在重新连接')
    setTimer(run, 2500)
  }
}

function shouldRefreshPage(run: QueryRun, previous: QueryResult | undefined, current: QueryResult) {
  if (!previous || previous.id !== current.id) return true
  if (run.rows.length >= run.pageSize || current.row_count <= (run.page - 1) * run.pageSize) return false
  return current.row_count !== previous.row_count || current.complete !== previous.complete || (!run.rows.length && !run.pageError)
}

export async function loadPage(run: QueryRun) {
  const selected = selectedResult(run)
  if (!selected || selected.kind !== 'rows') return
  const version = ++run.pageVersion
  run.pageLoading = true
  run.pageError = ''
  try {
    const { data } = await getQueryPage(run.session, run.execution, selected.id, (run.page - 1) * run.pageSize, run.pageSize)
    if (run.pageVersion !== version) return
    run.rows = data.rows ?? []
    const current = selectedResult(run)
    if (current && data.row_count < current.row_count && run.rows.length < run.pageSize) {
      // A terminal status can arrive while the first partial page is still in flight.
      void loadPage(run)
    }
  } catch (error) {
    if (run.pageVersion !== version) return
    if (isMissingSession(error)) {
      // Status determines whether this is an expired session or a missing individual result.
      void refreshExecution(run)
    }
    run.pageError = queryError(error, '读取结果页失败')
  } finally {
    if (run.pageVersion === version) run.pageLoading = false
  }
}

export function switchPage(run: QueryRun, page: number, size = run.pageSize) {
  run.page = page
  run.pageSize = size
  run.rows = []
  void loadPage(run)
}

export function switchResult(run: QueryRun, id: string) {
  ++run.pageVersion
  run.resultId = id
  run.pageLoading = false
  run.pageError = ''
  switchPage(run, 1)
}

export async function requestCancel(run: QueryRun) {
  if (!isRunning(run) || run.sendingCancel) return
  run.cancelRequested = true
  if (!run.execution || run.starting) return
  run.sendingCancel = true
  const version = run.version
  try {
    await cancelQueryExecution(run.session, run.execution)
  } catch (error) {
    if (run.version !== version) return
    run.cancelRequested = false
    run.error = queryError(error, '取消请求失败')
  } finally {
    if (run.version === version) run.sendingCancel = false
  }
}

export async function executeInput(run: QueryRun, context: QueryContext, input: SubmittedInput) {
  if (isRunning(run) || run.closing) return
  stopTimer(run)
  const version = ++run.version
  run.starting = true
  run.cancelRequested = false
  run.confirmation = null
  run.uncertainInput = null
  run.error = ''
  run.statusError = ''
  let submitting = false
  try {
    if (run.report?.session_lost) {
      // Starting here requires a new explicit user action. Previously shown results have their own lease.
      if (run.session) await closeQuerySession(run.session).catch(error => { if (!isMissingSession(error)) throw error })
      if (run.version !== version) return
      run.session = ''
      run.execution = ''
      run.report = null
      run.rows = []
      run.resultId = ''
      ++run.pageVersion
    }
    if (!run.session) {
      const { data } = await createQuerySession(context)
      if (run.version !== version) {
        await closeQuerySession(data.id).catch(() => {})
        return
      }
      run.session = data.id
    }
    if (run.cancelRequested) {
      run.cancelRequested = false
      run.error = '已取消执行'
      return
    }
    submitting = true
    const { lineOffset = 0, ...payload } = input
    const { data } = await startQueryExecution(run.session, payload)
    submitting = false
    if (run.version !== version) return
    ++run.pageVersion
    Object.assign(run, { execution: data.id, lineOffset, report: null, resultId: '', rows: [], page: 1, pageError: '', pageLoading: false })
    run.starting = false
    if (run.cancelRequested) void requestCancel(run)
    await refreshExecution(run)
  } catch (error) {
    if (run.version !== version) return
    const response = (error as ServerError).response
    if (response?.status === 409 && response.data?.code === 'confirmation_required') {
      if (!run.cancelRequested) run.confirmation = { input, required: response.data as unknown as ConfirmationRequired }
    } else if (isMissingSession(error) && run.session) {
      expire(run)
    } else if (submitting && (!response || (response.status ?? 0) >= 500)) {
      ++run.pageVersion
      Object.assign(run, { execution: '', report: null, resultId: '', rows: [], pageLoading: false, pageError: '' })
      run.uncertainInput = input
      run.error = '提交状态未知。使用原请求重试可找回本次执行；若服务器尚未收到请求，将执行原 SQL。'
    } else {
      run.error = queryError(error, '执行请求失败')
    }
  } finally {
    if (run.version === version) {
      run.starting = false
      if (run.execution && !run.timer) setTimer(run, 1000)
    }
  }
}
