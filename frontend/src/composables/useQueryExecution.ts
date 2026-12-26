import { reactive } from 'vue'
import type { Connection } from '@/api/connections'
import {
  cancelQueryExecution, closeDepartingQuerySession, closeQuerySession, createQuerySession, getQueryExecution,
  getQueryPage, lookupQueryRequest, startQueryExecution, type ConfirmationRequired, type QueryContext, type QueryExecution,
  type QueryInput, type QueryResult, type QueryStep,
} from '@/api/query'

export type EditorInput = Pick<QueryInput, 'sql' | 'mode' | 'cursor'> & { lineOffset?: number }
type SubmittedInput = EditorInput & QueryInput
type SubmissionState = 'idle' | 'submitting' | 'confirmation' | 'rejected' | 'uncertain' | 'accepted'
type LookupState = 'idle' | 'checking' | 'not_found' | 'unavailable' | 'replaced' | 'failed'
type PendingConfirmation = { input: SubmittedInput; context: QueryContext; required: ConfirmationRequired }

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
    session: '', sessionConnection: undefined as Connection | undefined, execution: '', report: null as QueryExecution | null,
    starting: false, closing: false, cancelRequested: false, sendingCancel: false,
    // The visible report can belong to the previous execution until this submission is accepted.
    submissionState: 'idle' as SubmissionState, previousResult: false, targetChanged: false,
    confirmation: null as PendingConfirmation | null, lineOffset: 0,
    uncertainInput: null as SubmittedInput | null, uncertainContext: null as QueryContext | null,
    uncertainSession: '', lookupState: 'idle' as LookupState, lookupMessage: '',
    error: '', statusError: '', resultId: '', page: 1, pageSize: 50, rows: [] as unknown[][],
    selectedRows: new Set<number>(),
    pageLoading: false, pageError: '', pageVersion: 0, statusVersion: 0, version: 0, timer: undefined as ReturnType<typeof setTimeout> | undefined,
  })
}

export type QueryRun = ReturnType<typeof newQueryRun>

export function isRunning(run: QueryRun) {
  return run.starting || Boolean(run.execution && (!run.report || run.report.status === 'running'))
}

export function needsLeaveWarning(run: QueryRun) {
  return isRunning(run) || !!run.uncertainInput || run.report?.transaction === 'active' ||
    run.report?.transaction === 'unknown' || run.report?.status === 'unknown'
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
  run.selectedRows.clear()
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
  const unknown = needsLeaveWarning(run)
  resetRun(run)
  run.error = unknown ? '数据库会话或结果已过期，无法核实执行或事务状态。请先核对数据库。' :
    '数据库会话或结果已过期。再次执行将创建新会话。'
}

function setTimer(run: QueryRun, delay: number) {
  stopTimer(run)
  run.timer = setTimeout(() => { void refreshExecution(run) }, delay)
}

export async function refreshExecution(run: QueryRun) {
  const { session, execution, version } = run
  if (!session || !execution || run.starting) return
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
  if (run.starting || !selected || selected.kind !== 'rows') return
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
  if (run.starting) return
  run.selectedRows.clear()
  run.page = page
  run.pageSize = size
  run.rows = []
  void loadPage(run)
}

export function switchResult(run: QueryRun, id: string) {
  if (run.starting) return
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

function clearResults(run: QueryRun) {
  ++run.pageVersion
  run.selectedRows.clear()
  Object.assign(run, { execution: '', report: null, previousResult: false, resultId: '', rows: [], page: 1,
    pageError: '', pageLoading: false, statusError: '' })
}

async function accept(run: QueryRun, execution: string, lineOffset: number) {
  clearResults(run)
  Object.assign(run, { execution, lineOffset, starting: false, submissionState: 'accepted', error: '',
    uncertainInput: null, uncertainContext: null, uncertainSession: '', lookupState: 'idle', lookupMessage: '' })
  if (run.cancelRequested) void requestCancel(run)
  await refreshExecution(run)
}

function unconfirmed(input: SubmittedInput) {
  const { confirmed: _confirmed, confirmation_text: _text, ...original } = input
  return original
}

function setLookup(run: QueryRun, state: LookupState, message: string) {
  run.lookupState = state
  run.lookupMessage = message
}

function unavailable(run: QueryRun) {
  setLookup(run, 'unavailable', '原会话已过期或不可用，无法核实执行和事务状态。请核对数据库，不要在新会话中直接重试。')
}

// A lookup must never send SQL, even when the original response never reached the client.
export async function checkSubmission(run: QueryRun) {
  const { session, uncertainInput: input, version } = run
  if (!input || run.starting || run.closing || run.confirmation ||
    ['checking', 'unavailable', 'replaced'].includes(run.lookupState)) return
  if (!session || session !== run.uncertainSession) { unavailable(run); return }
  setLookup(run, 'checking', '正在核实原请求…')
  try {
    const { data } = await lookupQueryRequest(session, input.request_id)
    if (run.version !== version || run.uncertainInput !== input || run.session !== session) return
    if (data.state === 'accepted' && data.execution_id) {
      await accept(run, data.execution_id, input.lineOffset ?? 0)
    } else if (data.state === 'not_found' && run.targetChanged) {
      setLookup(run, 'failed', '尚未确认原请求是否到达。执行目标已变化，不能重试原请求。')
    } else if (data.state === 'not_found') {
      setLookup(run, 'not_found', '尚未确认原请求是否到达。可继续检查，或确认后使用原请求重试。若原请求未到达，重试会执行 SQL。')
    } else if (data.state === 'replaced') {
      setLookup(run, 'replaced', '原请求已受理，结果已被替换。请核对数据库中的执行结果和事务状态。')
    } else if (data.state === 'unavailable') {
      unavailable(run)
    } else {
      setLookup(run, 'failed', '未获取到有效的请求状态，请再次检查。')
    }
  } catch (error) {
    if (run.version !== version || run.uncertainInput !== input || run.session !== session) return
    if (isMissingSession(error)) unavailable(run)
    else setLookup(run, 'failed', '核实失败，提交状态仍未知。请再次检查。' + queryError(error, ''))
  }
}

export function dismissConfirmation(run: QueryRun) {
  if (!run.confirmation) return
  run.confirmation = null
  run.submissionState = run.uncertainInput ? 'uncertain' : 'idle'
  if (run.uncertainInput) setLookup(run, 'idle', '已取消本次重试。原请求状态仍未知，请再次检查。')
}

export async function confirmSubmission(run: QueryRun, confirmationText: string) {
  const pending = run.confirmation
  if (!pending || !run.session || run.closing || isRunning(run)) return
  if (pending.required.confirmation_mode === 'type_connection_name' && confirmationText !== pending.required.connection_name) return
  await submit(run, pending.context, { ...pending.input, confirmed: true, confirmation_text: confirmationText })
}

// Called only after the user has reviewed the original request and explicitly chosen to retry.
export async function retrySubmission(run: QueryRun) {
  if (!run.uncertainInput || !run.uncertainContext || run.lookupState !== 'not_found' ||
    run.targetChanged || run.confirmation || run.closing || isRunning(run)) return
  await submit(run, run.uncertainContext, run.uncertainInput)
}

export async function executeInput(run: QueryRun, context: QueryContext, input: SubmittedInput) {
  if (isRunning(run) || run.closing || run.confirmation || run.uncertainInput || (run.targetChanged && run.session)) return
  await submit(run, { ...context }, unconfirmed(input))
}

async function submit(run: QueryRun, context: QueryContext, input: SubmittedInput) {
  const retrying = !!run.uncertainInput
  if (retrying && (!run.session || run.session !== run.uncertainSession || run.report?.session_lost)) {
    unavailable(run)
    return
  }
  stopTimer(run)
  // The server may replace the old execution before this POST's response arrives.
  // Invalidate both polls and page reads before making any asynchronous call.
  const version = ++run.version
  ++run.pageVersion
  run.pageLoading = false
  run.selectedRows.clear()
  run.previousResult = !!run.report
  run.submissionState = 'submitting'
  run.targetChanged = false
  run.starting = true
  run.cancelRequested = false
  run.sendingCancel = false
  run.confirmation = null
  run.error = ''
  run.statusError = ''
  if (retrying) setLookup(run, 'idle', '正在使用原请求重试…')
  let submitting = false
  try {
    if (run.report?.session_lost) {
      // Starting here requires a new explicit user action. Previously shown results have their own lease.
      if (run.session) await closeQuerySession(run.session).catch(error => { if (!isMissingSession(error)) throw error })
      if (run.version !== version) return
      run.session = ''
      clearResults(run)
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
      run.submissionState = 'idle'
      run.error = '已取消执行'
      return
    }
    submitting = true
    const { lineOffset = 0, ...payload } = input
    const { data } = await startQueryExecution(run.session, payload)
    if (run.version !== version) return
    if (!data?.id) throw Error('未收到执行编号')
    submitting = false
    await accept(run, data.id, lineOffset)
  } catch (error) {
    if (run.version !== version) return
    const response = (error as ServerError).response
    const cancelled = run.cancelRequested
    run.cancelRequested = false
    const code = response?.data?.code
    if (code === 'target_changed' || code === 'target_unavailable') {
      // A 404 for the saved connection is not an expired worksheet. Keep its
      // transaction, previous results, and close handle while the view reloads targets.
      run.targetChanged = true
      run.submissionState = retrying ? 'uncertain' : 'rejected'
      const reason = queryError(error, '执行目标已变更或不可用，请重新核对。')
      if (retrying) setLookup(run, 'failed', '原请求状态仍未知，不能重试。' + reason)
      else run.error = reason
    } else if (response?.status === 409 && code === 'confirmation_required') {
      run.submissionState = 'confirmation'
      run.confirmation = { input: unconfirmed(input), context, required: response.data as unknown as ConfirmationRequired }
      if (cancelled) dismissConfirmation(run)
    } else if (submitting && (!response?.status || response.status === 408 || response.status >= 500)) {
      clearResults(run)
      run.submissionState = 'uncertain'
      run.uncertainInput = unconfirmed(input)
      run.uncertainContext = context
      run.uncertainSession = run.session
      setLookup(run, 'idle', '提交状态未知，请先检查原请求。离开页面或切换连接后将无法继续核实。')
    } else if (retrying) {
      // Refusing this retry does not establish what happened to the first POST.
      run.submissionState = 'uncertain'
      if (isMissingSession(error)) unavailable(run)
      else setLookup(run, 'failed', '重试未获确认，原请求状态仍未知。' + queryError(error, '请再次检查。'))
    } else if (isMissingSession(error) && run.session) {
      expire(run)
    } else {
      run.submissionState = 'rejected'
      run.error = queryError(error, '执行请求失败')
    }
  } finally {
    if (run.version === version) {
      run.starting = false
      if (run.execution && !run.timer) setTimer(run, 1000)
    }
  }
}
