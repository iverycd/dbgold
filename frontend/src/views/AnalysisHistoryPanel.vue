<template>
  <section :class="{ 'schema-history': isSchema }">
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
    <a-table :data="jobs" row-key="job_id" :loading="loading" :bordered="!isSchema" :table-layout-fixed="isSchema"
      :pagination="{ current: page, pageSize: 20, total, showTotal: true }" @page-change="changePage">
      <template #columns>
        <a-table-column title="任务" :width="136">
          <template #cell="{ record }">
            <router-link :to="path(record)" :title="isSchema ? record.job_id : undefined">{{ record.job_id.slice(0, 8) }}…</router-link>
            <small v-if="record.parent_id">{{ kind === 'assessment' ? '复评任务' : '复查任务' }}</small>
          </template>
        </a-table-column>
        <a-table-column title="源库 → 目标库" :body-cell-class="{ 'history-route': isSchema }">
          <template #cell="{ record }">
            <span v-if="isSchema" class="endpoints">
              <span>{{ record.source_name || '—' }}<small>{{ getDbTypeLabel(record.source_type) }}</small></span>
              <icon-arrow-right aria-hidden="true" />
              <span>{{ record.target_name || '—' }}<small>{{ getDbTypeLabel(record.target_type) }}</small></span>
            </span>
            <template v-else>
              {{ record.source_name }} → {{ record.target_name }}
              <small>{{ getDbTypeLabel(record.source_type) }} → {{ getDbTypeLabel(record.target_type) }}</small>
            </template>
          </template>
        </a-table-column>
        <a-table-column title="状态与结果" :width="isSchema ? 272 : undefined" :body-cell-class="{ 'history-result': isSchema }">
          <template #cell="{ record }">
            <a-tag :color="tagColor(record)">{{ resultLabel(record) }}</a-tag>
            <small v-if="record.status === 'running'">{{ record.stage }} {{ record.total ? record.done + ' / ' + record.total : '' }}</small>
            <small v-else :title="record.summary">{{ record.summary }}</small>
          </template>
        </a-table-column>
        <a-table-column title="开始时间" :width="isSchema ? 132 : 170" :body-cell-class="{ 'history-time': isSchema }">
          <template #cell="{ record }">{{ new Date(record.created_at).toLocaleString('zh-CN', { hour12: false }) }}</template>
        </a-table-column>
        <a-table-column title="操作" :width="82" :body-cell-class="{ 'history-action': isSchema }">
          <template #cell="{ record }">
            <a-button size="mini" :type="isSchema ? 'text' : undefined" @click="router.push(path(record))">详情</a-button>
          </template>
        </a-table-column>
      </template>
    </a-table>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, onMounted, onBeforeUnmount, watch } from 'vue'
import { useRouter } from 'vue-router'
import { type AnalysisKind, type AnalysisRow, listAnalyses } from '@/api/analysis'
import { getDbTypeLabel } from '@/utils/dbType'

const props = defineProps<{ kind: AnalysisKind }>()
const isSchema = computed(() => props.kind === 'schema-compare')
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

.schema-history {
  container-type: inline-size;
  --history-green: #15794c;
  background: var(--bg-surface);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  overflow: hidden;
}
.schema-history .filters { gap: 12px; margin: 0; padding: 16px; border-bottom: 1px solid var(--border); }
.schema-history .filters :deep(.arco-input-wrapper) { flex: 1 1 200px; }
.schema-history .filters :deep(.arco-input-wrapper:not(:focus-within)),
.schema-history .filters :deep(.arco-select-view:not(:focus-within)),
.schema-history :deep(.arco-table) { box-shadow: none !important; }
.schema-history .create {
  background: var(--history-green) !important;
  border-color: transparent !important;
  box-shadow: none !important;
}
.schema-history .create:hover { background: #10613d !important; }
.schema-history a, .schema-history :deep(.history-action .arco-btn) { color: var(--history-green); font-weight: 600; }
.schema-history a:hover { text-decoration: underline; text-underline-offset: 3px; }
.schema-history :deep(.arco-table-th) { border-bottom-color: var(--border) !important; }
.schema-history :deep(.arco-table-td) { background: transparent; font-size: 13px; word-break: normal; overflow-wrap: anywhere; }
.schema-history :deep(.arco-table-tr:hover .arco-table-td) { background: var(--bg-surface2) !important; }
.schema-history :deep(.arco-table-pagination) { margin: 0; padding: 12px 16px; }
.schema-history :deep(.arco-pagination) { flex-wrap: wrap; row-gap: 6px; }
.schema-history :deep(.arco-pagination-list) { white-space: normal; }
.schema-history small { max-width: none; margin-top: 3px; white-space: normal; font-size: 12px; font-weight: 400; }
.schema-history .endpoints {
  display: grid; grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr); gap: 12px;
  align-items: center; font-weight: 600;
}
.schema-history .endpoints :deep(svg) { color: var(--history-green); }
.schema-history :deep(.history-time), .schema-history :deep(.history-result) { font-variant-numeric: tabular-nums; }

@container (max-width: 860px) {
  .schema-history :deep(colgroup) { display: none; }
  .schema-history :deep(thead) { position: absolute; clip-path: inset(100%); width: 1px; height: 1px; overflow: hidden; }
  .schema-history :deep(.arco-table-element), .schema-history :deep(tbody) { display: block; }
  .schema-history :deep(.arco-table-tr-empty) { display: grid; }
  .schema-history :deep(.arco-table-tr:not(.arco-table-tr-empty)) {
    display: grid; grid-template-columns: minmax(0, 1fr) auto auto; align-items: center; gap: 10px 12px;
    padding: 12px 16px; border-bottom: 1px solid var(--border);
  }
  .schema-history :deep(.arco-table-td) { border-bottom: none !important; }
  .schema-history :deep(.arco-table-cell) { padding: 0; }
  .schema-history :deep(.history-route), .schema-history :deep(.history-result) { grid-column: 1 / -1; }
  .schema-history :deep(.history-time) { grid-area: 1 / 2; color: var(--fg-muted) !important; font-size: 12px; }
  .schema-history :deep(.history-action) { grid-area: 1 / -2; }
  .schema-history :deep(.history-result .arco-table-td-content) { display: flex; gap: 8px; align-items: center; }
  .schema-history :deep(.history-result small) { margin: 0; }
}
@container (max-width: 645px) {
  .schema-history .filters { padding: 12px; gap: 8px; }
  .schema-history .filters :deep(.arco-input-wrapper) { flex-basis: 100%; max-width: none !important; }
}
@container (max-width: 420px) {
  .schema-history :deep(.arco-table-tr:not(.arco-table-tr-empty)) { grid-template-columns: minmax(0, 1fr) auto; padding: 12px; }
  .schema-history :deep(.history-time) { grid-area: auto / 1 / auto / -1; }
  .schema-history .filters :deep(.arco-select) { flex: 1 1 105px; }
  .schema-history .filters :deep(.arco-btn) { padding-inline: 8px; }
}
@container (max-width: 315px) {
  .schema-history .filters :deep(.arco-select) { flex-basis: 100%; }
}
</style>
