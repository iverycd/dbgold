<template>
  <section>
    <div class="filters">
      <a-input v-model="keyword" allow-clear placeholder="任务 ID / 源连接 / 目标连接" aria-label="搜索任务" style="max-width:340px">
        <template #prefix><icon-search /></template>
      </a-input>
      <a-select v-model="status" allow-clear aria-label="任务状态" placeholder="全部状态" style="width:140px">
        <a-option v-for="(label, value) in statuses" :key="value" :value="value">{{ label }}</a-option>
      </a-select>
      <a-button :loading="loading" @click="load()"><template #icon><icon-refresh /></template>刷新</a-button>
      <a-button type="primary" class="create" @click="router.push('/' + kind)"><template #icon><icon-plus /></template>{{ kind === 'assessment' ? '新建评估' : '新建比对' }}</a-button>
    </div>
    <a-alert v-if="error" type="error">{{ error }}</a-alert>
    <a-table :data="jobs" row-key="job_id" :loading="loading"
      :pagination="{ current: page, pageSize: 20, total, showTotal: true }" @page-change="changePage">
      <template #columns>
        <a-table-column title="任务" :width="136">
          <template #cell="{ record }">
            <router-link :to="path(record)">{{ record.job_id.slice(0, 8) }}…</router-link>
            <small v-if="record.parent_id">{{ kind === 'assessment' ? '复评任务' : '复查任务' }}</small>
          </template>
        </a-table-column>
        <a-table-column title="源库 → 目标库">
          <template #cell="{ record }">
            {{ record.source_name }} → {{ record.target_name }}
            <small>{{ getDbTypeLabel(record.source_type) }} → {{ getDbTypeLabel(record.target_type) }}</small>
          </template>
        </a-table-column>
        <a-table-column title="状态与结果">
          <template #cell="{ record }">
            <a-tag :color="tagColor(record)">{{ resultLabel(record) }}</a-tag>
            <small v-if="record.status === 'running'">{{ record.stage }} {{ record.total ? record.done + ' / ' + record.total : '' }}</small>
            <small v-else :title="record.summary">{{ record.summary }}</small>
          </template>
        </a-table-column>
        <a-table-column title="开始时间" :width="170"><template #cell="{ record }">{{ new Date(record.created_at).toLocaleString('zh-CN', { hour12: false }) }}</template></a-table-column>
        <a-table-column title="操作" :width="82"><template #cell="{ record }"><a-button size="mini" @click="router.push(path(record))">详情</a-button></template></a-table-column>
      </template>
    </a-table>
  </section>
</template>

<script setup lang="ts">
import { ref, onMounted, onBeforeUnmount, watch } from 'vue'
import { useRouter } from 'vue-router'
import { type AnalysisKind, type AnalysisRow, listAnalyses } from '@/api/analysis'
import { getDbTypeLabel } from '@/utils/dbType'

const props = defineProps<{ kind: AnalysisKind }>()
const router = useRouter()
const jobs = ref<AnalysisRow[]>([])
const keyword = ref('')
const status = ref('')
const loading = ref(false)
const error = ref('')
const page = ref(1)
const total = ref(0)
const statuses = { running: '运行中', done: '已完成', cancelled: '已取消', failed: '失败', interrupted: '已中断' }
const outcomes: Record<string, string> = { passed: '通过', mismatch: '有差异', incomplete: '未完整检查', warning: '有告警', blocked: '有阻止项' }
const path = (row: AnalysisRow) => `/${props.kind}/${encodeURIComponent(row.job_id)}`
function resultLabel(row: AnalysisRow) {
  return row.status === 'done' ? outcomes[row.outcome] || statuses.done : statuses[row.status]
}
function tagColor(row: AnalysisRow) {
  if (row.status === 'running') return 'blue'
  if (row.status === 'failed' || row.outcome === 'blocked') return 'red'
  if (row.status !== 'done') return 'gray'
  return row.outcome === 'passed' ? 'green' : 'orange'
}
let timer: number | undefined
let serial = 0
async function load(silent = false) {
  window.clearTimeout(timer)
  const id = ++serial
  loading.value = !silent
  try {
    const { data } = await listAnalyses(props.kind, { page: page.value, page_size: 20, keyword: keyword.value.trim(), status: status.value })
    if (id !== serial) return
    jobs.value = data.items
    total.value = data.total
    error.value = ''
  } catch (e: any) {
    if (id !== serial) return
    if ([401, 403, 404].includes(e.response?.status)) {
      jobs.value = []
      total.value = 0
    }
    error.value = e.response?.data?.error || '任务列表刷新失败'
  } finally {
    if (id === serial) {
      loading.value = false
      if (!document.hidden && jobs.value.some(j => j.status === 'running')) timer = window.setTimeout(() => load(true), 5000)
    }
  }
}
function changePage(p: number) { page.value = p; void load() }
watch([keyword, status], () => {
  serial++
  window.clearTimeout(timer)
  timer = window.setTimeout(() => changePage(1), 280)
})
function show() {
  if (document.hidden) window.clearTimeout(timer)
  else void load(true)
}
onMounted(() => {
  document.addEventListener('visibilitychange', show)
  void load()
})
onBeforeUnmount(() => {
  serial++
  window.clearTimeout(timer)
  document.removeEventListener('visibilitychange', show)
})
</script>

<style scoped>
.filters { display:flex; align-items:center; flex-wrap:wrap; gap:10px; margin-bottom:14px }
.create { margin-left:auto }
a { font-family:var(--font-mono); text-decoration:none; color:#165dff; font-size:13px }
small { display:block; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; max-width:320px; margin-top:5px; color:var(--fg-muted) }
</style>
