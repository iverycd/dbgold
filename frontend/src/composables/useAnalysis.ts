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
  function schedule() {
    window.clearTimeout(timer)
    if (!disposed && document.visibilityState === 'visible' && job.value?.status === 'running') {
      timer = window.setTimeout(refresh, 2500)
    }
  }
  async function refresh() {
    const id = currentID()
    if (!id || disposed) return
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
      if (e.response?.status === 404) job.value = undefined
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
    serial++
    window.clearTimeout(timer)
    job.value = undefined
    loading.value = false
    error.value = ''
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
    busy.value = true
    loadError = false
    error.value = ''
    try {
      await action()
    } catch (e: any) {
      error.value = e.response?.data?.error || '操作失败，请重试'
    } finally {
      busy.value = false
    }
  }
  function start(config: C) {
    return perform(async () => {
      const { data } = await startAnalysis(kind, config)
      if (!disposed) await router.push(`/${kind}/${data.job_id}`)
    })
  }
  function cancel() {
    return perform(async () => {
      await cancelAnalysis(kind, currentID())
      await refresh()
    })
  }
  function recheck() {
    return perform(async () => {
      const { data } = await recheckAnalysis(kind, currentID())
      if (!disposed) await router.push(`/${kind}/${data.job_id}`)
    })
  }
  function reset() {
    error.value = ''
    void router.push('/' + kind)
  }
  const download = () => perform(() => downloadAnalysis(kind, currentID()))
  return { job, loading, busy, error, start, cancel, recheck, download, reset, refresh }
}
