import { onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  type AnalysisJob, type AnalysisKind, getAnalysisJob, startAnalysis, recheckAnalysis,
  cancelAnalysis, downloadAnalysis,
} from '@/api/analysis'

export function useAnalysis<R, C>(kind: AnalysisKind) {
  const route = useRoute()
  const router = useRouter()
  const job = shallowRef<AnalysisJob<R, C>>()
  const loading = ref(false)
  const busy = ref(false)
  const error = ref('')
  let timer: number | undefined
  let serial = 0
  let disposed = false
  let loadError = false

  function currentID() {
    return route.path.startsWith('/' + kind + '/') ? String(route.params.jobId || '') : ''
  }
  function clearJob(message = '') {
    serial++
    window.clearTimeout(timer)
    job.value = undefined
    loading.value = false
    error.value = message
    loadError = !!message
  }
  function schedule() {
    window.clearTimeout(timer)
    if (!disposed && document.visibilityState === 'visible' && job.value?.status === 'running') {
      timer = window.setTimeout(refresh, 2500)
    }
  }
  async function refresh() {
    const id = currentID()
    if (!id || disposed) return
    window.clearTimeout(timer)
    const ticket = ++serial
    loading.value = !job.value
    try {
      const res = await getAnalysisJob<R, C>(kind, id)
      if (ticket !== serial) return
      job.value = res.data
      if (loadError) error.value = ''
      loadError = false
    } catch (e: any) {
      if (ticket !== serial) return
      if ([401, 403, 404].includes(e.response?.status)) job.value = undefined
      loadError = true
      error.value = e.response?.data?.error || '读取任务失败，请刷新重试'
    } finally {
      if (ticket === serial) {
        loading.value = false
        schedule()
      }
    }
  }
  function handleVisibility() {
    if (document.hidden) window.clearTimeout(timer)
    else if (job.value?.status === 'running') void refresh()
  }
  watch(currentID, () => {
    clearJob()
    void refresh()
  }, { immediate: true })
  onMounted(() => document.addEventListener('visibilitychange', handleVisibility))
  onBeforeUnmount(() => {
    serial++
    disposed = true
    document.removeEventListener('visibilitychange', handleVisibility)
    window.clearTimeout(timer)
  })

  async function perform(action: () => Promise<void>) {
    if (busy.value || disposed) return
    const origin = currentID()
    busy.value = true
    loadError = false
    error.value = ''
    try {
      await action()
    } catch (e: any) {
      if (disposed || currentID() !== origin) return
      const message = e.response?.data?.error || '操作失败，请重试'
      if (origin && [401, 403, 404].includes(e.response?.status)) clearJob(message)
      else error.value = message
    } finally {
      busy.value = false
    }
  }
  function start(config: C, isCurrent = () => true) {
    const origin = currentID()
    return perform(async () => {
      const { data } = await startAnalysis(kind, config)
      if (!disposed && isCurrent() && currentID() === origin) await router.push(`/${kind}/${encodeURIComponent(data.job_id)}`)
    })
  }
  function cancel() {
    const id = currentID()
    return perform(async () => {
      try {
        await cancelAnalysis(kind, id)
      } catch (e: any) {
        // A task can finish between the last status read and the cancellation.
        if (e.response?.status !== 409) throw e
      }
      if (currentID() === id) await refresh()
    })
  }
  function recheck() {
    const id = currentID()
    return perform(async () => {
      const { data } = await recheckAnalysis(kind, id)
      if (!disposed && currentID() === id) await router.push(`/${kind}/${encodeURIComponent(data.job_id)}`)
    })
  }
  function reset() {
    error.value = ''
    void router.push('/' + kind)
  }
  const download = () => perform(() => downloadAnalysis(kind, currentID()))
  return { job, loading, busy, error, start, cancel, recheck, download, reset, refresh, clearJob }
}
