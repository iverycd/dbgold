<template>
  <section aria-label="复评差异">
    <div class="row">
      <h3>复评差异</h3>
      <a-radio-group v-if="showFirst || base === 'first'" v-model="base" type="button" size="small" aria-label="对比基准">
        <a-radio value="previous">与上次对比</a-radio>
        <a-radio value="first">与首次对比</a-radio>
      </a-radio-group>
      <span v-else-if="result?.baseline" class="hint">与上次对比</span>
      <a-button size="small" :loading="exporting" :disabled="!result?.baseline" @click="download">导出差异</a-button>
    </div>
    <a-spin v-if="loading" tip="正在读取复评差异" />
    <a-alert v-else-if="error" type="warning">{{ error }} <a-link @click="load">重新加载差异</a-link></a-alert>
    <template v-else-if="result">
      <a-alert v-if="result.message" type="warning">{{ result.message }}</a-alert>
      <template v-if="result.baseline">
        <div class="references">
          <div>
            <b>{{ base === 'first' ? '首次' : '上次' }}评估</b>
            {{ time(result.baseline.created_at) }}
            <router-link :to="'/assessment/' + encodeURIComponent(result.baseline.job_id)">{{ result.baseline.job_id }}</router-link>
          </div>
          <div><b>本次评估</b> {{ time(result.current.created_at) }} <span>{{ result.current.job_id }}</span></div>
        </div>
        <div class="groups">
          <button v-for="(group,key) in changes" :key="key" type="button" :aria-pressed="change === key"
            :disabled="!result.counts[key]" @click="change = change === key ? undefined : key">
            {{ group.name }} <b>{{ result.counts[key] }}</b>
          </button>
        </div>
        <p class="hint">按对象和规则统计。未复核表示旧风险缺少本次验证，本次发现表示基准缺少可比依据。导出包含全部分组。</p>
        <div v-if="items.length" class="table-wrap">
          <table>
            <thead><tr><th>变化</th><th>对象 / 规则</th><th>源表 / 字段</th><th>目标对象</th><th>基准 → 本次</th><th>判定原因</th></tr></thead>
            <tbody>
              <tr v-for="(item,index) in pageItems" :key="index">
                <td><a-tag :color="changes[item.change].tag">{{ changes[item.change].name }}</a-tag></td>
                <td><span class="hint">{{ assessmentKinds[item.kind] || item.kind }}</span> {{ item.name }}<br /><code>{{ item.rule_id }}</code></td>
                <td>{{ item.table || '—' }}<template v-if="item.column"><br />{{ item.column }}</template></td>
                <td>{{ item.target || '—' }}</td>
                <td>
                  {{ statusName(item.before) }} → {{ statusName(item.after) }}
                  <div v-if="item.change === 'persistent' && item.before !== item.after" class="hint">等级变化</div>
                </td>
                <td>{{ item.reason }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <a-empty v-else description="没有可列出的风险变化" />
        <a-pagination v-if="items.length > pageSize" v-model:current="page" :total="items.length" :page-size="pageSize" show-total />
      </template>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import {
  type AssessmentBase, type AssessmentChange, type AssessmentComparison,
  getAssessmentComparison, downloadAssessmentExport,
} from '@/api/assessment'
import { assessmentKinds, assessmentStates } from '@/utils/assessment'

const props = defineProps<{ jobId: string }>()
const changes = {
  added: { name: '新增', tag: 'red' }, persistent: { name: '仍存在', tag: 'orange' },
  resolved: { name: '已解决', tag: 'green' }, unverified: { name: '未复核', tag: 'gray' },
  unclassified: { name: '本次发现', tag: 'blue' },
} as const
const time = (value: string) => new Date(value).toLocaleString()
const statusName = (status?: string) => assessmentStates.find(s => s.key === status)?.name || status || '—'
const base = ref<AssessmentBase>('previous')
const showFirst = ref(false)
const loading = ref(false)
const exporting = ref(false)
const result = shallowRef<AssessmentComparison>()
const error = ref('')
const change = ref<AssessmentChange>()
const page = ref(1)
const pageSize = 8
const items = computed(() => {
  const all = result.value?.items ?? []
  return change.value ? all.filter(item => item.change === change.value) : all
})
const pageItems = computed(() => items.value.slice((page.value - 1) * pageSize, page.value * pageSize))
watch(change, () => { page.value = 1 })

// Scope both requests to one job and baseline. A baseline failure must not
// clear the visible current report or leave a stale comparison available.
let request: AbortController | undefined
async function load() {
  request?.abort()
  request = new AbortController()
  const { signal } = request
  error.value = ''
  result.value = undefined
  loading.value = true
  exporting.value = false
  change.value = undefined
  page.value = 1
  try {
    const { data } = await getAssessmentComparison(props.jobId, base.value, signal)
    if (signal.aborted) return
    result.value = data
    showFirst.value = data.first_available
  } catch (e: any) {
    if (!signal.aborted) error.value = e.response?.data?.error || '读取复评差异失败'
  } finally {
    if (!signal.aborted) loading.value = false
  }
}
watch([() => props.jobId, base], ([id], [oldId]) => {
  if (id !== oldId) {
    showFirst.value = false
    if (base.value !== 'previous') {
      base.value = 'previous'
      return
    }
  }
  void load()
}, { immediate: true })
onBeforeUnmount(() => request?.abort())

async function download() {
  if (!result.value?.baseline || !request || exporting.value) return
  const { signal } = request
  exporting.value = true
  try {
    await downloadAssessmentExport(props.jobId, { mode: 'comparison', base: base.value }, signal)
  } catch (e: any) {
    if (!signal.aborted) {
      result.value = undefined
      error.value = e.message || '导出差异失败'
    }
  } finally {
    if (!signal.aborted) exporting.value = false
  }
}
</script>

<style scoped>
section { display: grid; gap: 12px; grid-template-columns: minmax(0, 1fr); font-size: 13px; }
.row, .groups { display: flex; align-items: center; flex-wrap: wrap; gap: 10px; }
.row > :last-child { margin-left: auto; }
h3 { font-size: 16px; margin: 0; }
.references { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 300px), 1fr)); gap: 10px; }
.references div { display: flex; flex-wrap: wrap; gap: 5px 12px; align-items: center; }
.references a, .references span, code { font: 12px var(--font-mono, monospace); overflow-wrap: anywhere; }
.references a { color: #165dff; }
.groups button { flex: 1 1 115px; padding: 10px 14px; border: 1px solid var(--border); border-radius: 6px; color: inherit; background: var(--bg-surface); font: inherit; display: flex; align-items: center; gap: 10px; }
.groups b { margin-left: auto; font-size: 16px; }
.groups button:not(:disabled) { cursor: pointer; }
.groups button:not(:disabled):hover, .groups button[aria-pressed="true"] { border-color: #15803d; background: var(--bg-surface2); }
.hint, code { margin: 0; font-size: 12px; color: var(--fg-muted); line-height: 1.55; }
.table-wrap { overflow-x: auto; }
table { border-collapse: collapse; width: 100%; min-width: 820px; table-layout: fixed; }
th, td { padding: 9px; text-align: left; border-bottom: 1px solid var(--border); overflow-wrap: anywhere; line-height: 1.6; }
th { background: var(--bg-surface2); }
th:first-child { width: 10%; }
th:nth-child(3), th:nth-child(4), th:nth-child(5) { width: 13%; }
th:last-child { width: 29%; }
</style>
