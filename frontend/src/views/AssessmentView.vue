<template>
  <div class="assessment">
    <header class="line">
      <h2>{{ jobId ? '兼容性评估报告' : '新建兼容性评估' }}</h2>
      <div class="actions">
        <router-link to="/history?tab=assessment">评估历史</router-link>
        <a-button v-if="jobId" @click="reset">新建评估</a-button>
        <a-button v-if="job && job.status !== 'running'" :loading="busy" @click="recheck">重新评估</a-button>
        <template v-if="job?.report">
          <a-button :loading="busy" @click="download">导出完整 Excel</a-button>
          <a-button @click="printReport">打印 / 保存 PDF</a-button>
          <a-button type="primary" @click="router.push({ path: '/migration', query: { assessment: job.job_id } })">带入迁移配置</a-button>
        </template>
      </div>
    </header>
    <a-alert v-if="error" type="error">
      {{ error }}
      <a-link v-if="jobId" @click="refresh">重新加载</a-link>
    </a-alert>
    <AssessmentForm v-if="!jobId" :busy="busy" @start="start" />
    <a-spin v-else-if="loading" tip="加载评估任务" />
    <template v-if="job">
      <section class="panel">
        <div class="line">
          <strong>{{ endpoints }}</strong>
          <span class="hint">{{ new Date(job.created_at).toLocaleString() }} · {{ job.job_id }}</span>
        </div>
        <p>{{ scope }}</p>
        <p v-if="job.config.view_names?.length">附加视图　{{ job.config.view_names.join('、') }}</p>
        <template v-if="job.status === 'running'">
          <div class="line">
            <span><a-spin :size="14" /> {{ job.stage }} <template v-if="job.total">{{ job.done }} / {{ job.total }}</template></span>
            <a-button status="danger" :loading="busy" @click="cancel">取消评估</a-button>
          </div>
          <a-progress v-if="job.total" :percent="Math.min(job.done / job.total, 1)" />
        </template>
        <a-alert v-else-if="job.status !== 'done'" :type="job.status === 'failed' ? 'error' : 'warning'">
          {{ job.status === 'failed' ? '评估失败' : job.status === 'cancelled' ? '评估已取消' : '评估已中断' }}
          · {{ job.summary }}
        </a-alert>
      </section>
      <template v-if="report">
        <section class="panel">
          <div class="line">
            <h3>检查结果</h3>
            <strong>{{ conclusion }}</strong>
          </div>
          <div v-if="report.table_summary" class="totals">
            <span>已评估逻辑表 <b>{{ report.table_summary.total }}</b> 张</span>
            <span>涉及风险 <b>{{ report.table_summary.affected }}</b> 张</span>
            <span>明确受阻 <b>{{ report.table_summary.blocked }}</b> 张</span>
            <span class="hint">涉及风险的表包括受阻、有告警或未检查项的表。</span>
          </div>
          <p v-else>{{ report.report_version ? '表级评估未完成。' : '历史报告未记录表级汇总。' }}</p>
          <div class="summary">
            <div class="donut" :style="{ background: gradient }">
              <div><b>{{ report.counts.total }}</b><span>检查项</span></div>
            </div>
            <div class="legend">
              <button v-for="s in assessmentStates" :key="s.key" type="button" :class="{ active: status === s.key }"
                :aria-pressed="status === s.key" @click="status = status === s.key ? '' : s.key">
                <i :style="{ background: s.color }" /> {{ s.name }} <b>{{ report.counts[s.key] }}</b>
              </button>
            </div>
            <div class="categories">
              <div v-for="[label,counts] in groups" :key="label" class="category">
                <span>{{ label }}</span>
                <div class="stack">
                  <i v-for="s in assessmentStates" :key="s.key" :title="label + ' · ' + s.name + ' ' + counts[s.key]"
                    :style="{ background: s.color, width: 100 * counts[s.key] / counts.total + '%' }" />
                </div>
                <b>{{ counts.total }}</b>
              </div>
            </div>
          </div>
          <div class="boundaries">
            <details v-if="report.coverage?.length" class="coverage">
              <summary>检查范围与未检查原因 · {{ report.coverage.length }} 条</summary>
              <div v-for="(entry,index) in report.coverage" :key="index">
                <b>{{ assessmentKinds[entry.kind] || entry.kind }}</b>
                <span>{{ coverageStates[entry.status] || entry.status }}</span>
                <span>{{ entry.reason }}</span>
              </div>
            </details>
            <p v-for="note in report.notes" :key="note">{{ note }}</p>
            <p><template v-if="report.counts.unchecked">未检查项缺少充分证据，需单独确认。</template>带入设置不会启动迁移或跳过正式预检。</p>
          </div>
        </section>
        <AssessmentComparisonPanel v-if="job.parent_id && job.status === 'done'" class="panel" :job-id="job.job_id" />
        <section class="panel">
          <div class="line">
            <h3>检查明细 <span class="hint">{{ filtered.length }} 项</span></h3>
            <div class="actions filters">
              <a-select v-model="status" :style="{ width: '120px' }" aria-label="风险等级" placeholder="全部风险" allow-clear>
                <a-option v-for="s in assessmentStates" :key="s.key" :value="s.key">{{ s.name }}</a-option>
              </a-select>
              <a-select v-model="kind" :style="{ width: '150px' }" aria-label="对象类型" placeholder="全部对象类型" allow-search allow-clear>
                <a-option v-for="k in kinds" :key="k" :value="k" :label="assessmentKinds[k] || k" />
              </a-select>
              <a-input-search v-model="search" :style="{ width: '230px' }" allow-clear aria-label="搜索检查项" placeholder="搜索表、字段、原因或建议" />
              <a-button :disabled="!canExport" :loading="exporting" :title="exportHint" @click="exportFiltered">导出筛选结果</a-button>
            </div>
          </div>
          <a-alert v-if="exportError" type="warning">{{ exportError }}</a-alert>
          <div class="table-wrap">
            <table>
              <thead><tr><th>风险 / 影响</th><th>对象类型 / 名称</th><th>源表 / 字段</th><th>目标对象</th><th>原因或检查结果</th><th>处理建议</th></tr></thead>
              <tbody>
                <template v-for="(item,i) in pageItems" :key="i">
                  <tr>
                    <td>
                      <a-tag :color="state(item).tag">{{ state(item).name }}</a-tag>
                      <div v-if="item.impact && item.status !== 'passed'" class="hint">{{ assessmentImpacts[item.impact] }}</div>
                    </td>
                    <td><span class="hint">{{ assessmentKinds[item.kind] || item.kind }}</span><br />{{ item.name }}</td>
                    <td>{{ item.table || '—' }}<template v-if="item.column"><br />{{ item.column }}</template></td>
                    <td>{{ item.target || '—' }}</td>
                    <td>{{ item.reason }}</td>
                    <td>
                      <div :class="{ brief: item.details?.length }">{{ item.suggestion || '—' }}</div>
                      <button v-if="item.details?.length" type="button" class="expand" :aria-expanded="expanded === i"
                        @click="expanded = expanded === i ? undefined : i">
                        {{ expanded === i ? '收起详情' : '查看整改详情' }} · {{ item.details.length }} 项
                      </button>
                    </td>
                  </tr>
                  <tr v-if="expanded === i && item.details?.length">
                    <td colspan="6" class="detail-row">
                      <AssessmentFindingDetails :details="item.details" :target="job.target_type" :version="report.report_version" />
                    </td>
                  </tr>
                </template>
              </tbody>
            </table>
          </div>
          <a-empty v-if="!filtered.length" description="没有匹配的检查项，无法导出筛选结果" />
          <a-pagination v-else v-model:current="page" :total="filtered.length" :page-size="pageSize" show-total />
        </section>
        <Teleport v-if="printing" to="body">
          <article class="assessment-print">
            <h1>迁移兼容性评估报告</h1>
            <p>{{ new Date(job.created_at).toLocaleString() }} · {{ job.job_id }}</p>
            <p>{{ endpoints }}</p>
            <p>{{ scope }}</p>
            <p v-if="job.config.view_names?.length">附加视图　{{ job.config.view_names.join('、') }}</p>
            <h3 v-if="report.report_version">{{ conclusion }} · 共 {{ report.counts.total }} 项检查</h3>
            <h3 v-else>{{ conclusion }} · {{ job.summary }}</h3>
            <p v-if="report.report_version">通过 {{ report.counts.passed }} 项，告警 {{ report.counts.warning }} 项，阻止 {{ report.counts.blocked }} 项，未检查 {{ report.counts.unchecked }} 项。</p>
            <p v-if="report.table_summary">已评估逻辑表 {{ report.table_summary.total }} 张，涉及风险 {{ report.table_summary.affected }} 张，其中明确受阻 {{ report.table_summary.blocked }} 张。风险包含告警和未检查项。</p>
            <p v-else>{{ report.report_version ? '表级评估未完成。' : '历史报告未记录表级汇总。' }}</p>
            <p v-for="(entry,index) in report.coverage" :key="index">
              {{ assessmentKinds[entry.kind] || entry.kind }} · {{ coverageStates[entry.status] || entry.status }} · {{ entry.reason }}
            </p>
            <p v-for="note in report.notes" :key="note">{{ note }}</p>
            <p v-if="report.counts.unchecked">未检查项缺少充分证据，需单独确认。</p>
            <table>
              <thead><tr><th>风险</th><th>类型 / 名称</th><th>源表 / 字段</th><th>目标</th><th>检查结果</th><th>处理建议</th></tr></thead>
              <tbody>
                <tr v-for="(item,i) in report.items" :key="i">
                  <td>{{ state(item).name }}<template v-if="item.impact && item.status !== 'passed'"><br />{{ assessmentImpacts[item.impact] }}</template></td>
                  <td>{{ assessmentKinds[item.kind] || item.kind }}<br />{{ item.name }}</td>
                  <td>{{ item.table }}<br />{{ item.column }}</td>
                  <td>{{ item.target }}</td>
                  <td>
                    {{ item.reason }}
                    <template v-for="(d, index) in item.details" :key="index">
                      <div v-if="d.source_type || d.target_type">{{ d.source_type || '未确认' }} → {{ d.target_type || '未确认' }}</div>
                    </template>
                  </td>
                  <td>{{ item.suggestion }}</td>
                </tr>
              </tbody>
            </table>
          </article>
        </Teleport>
      </template>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AssessmentComparisonPanel from '@/components/AssessmentComparisonPanel.vue'
import AssessmentFindingDetails from '@/components/AssessmentFindingDetails.vue'
import AssessmentForm from '@/components/AssessmentForm.vue'
import { useAnalysis } from '@/composables/useAnalysis'
import { type AssessmentConfig, type AssessmentFinding, type AssessmentReport, type AssessmentStatus, downloadAssessmentExport } from '@/api/assessment'
import {
  assessmentConclusion, assessmentImpacts, assessmentKinds, assessmentModes, assessmentOptions,
  assessmentStates, coverageStates, filterFindings, groupFindings,
} from '@/utils/assessment'
import { getDbTypeLabel } from '@/utils/dbType'

const router = useRouter()
const route = useRoute()
const jobId = computed(() => route.params.jobId)
const { job, busy, loading, error, start, recheck, cancel, refresh, download, reset } = useAnalysis<AssessmentReport, AssessmentConfig>('assessment')
const report = computed(() => job.value?.report)
const status = ref<AssessmentStatus | ''>('')
const kind = ref('')
const search = ref('')
const page = ref(1)
const pageSize = 12
const printing = ref(false)
const expanded = ref<number>()
const exporting = ref(false)
const exportError = ref('')
let exportRequest: AbortController | undefined
const state = (item: AssessmentFinding) => assessmentStates.find(s => s.key === item.status)!
watch(jobId, () => { status.value = ''; kind.value = ''; search.value = '' })
watch([jobId, status, kind, search], () => {
  page.value = 1
  exportRequest?.abort()
  exporting.value = false
  exportError.value = ''
})
watch([jobId, status, kind, search, page], () => { expanded.value = undefined })
onBeforeUnmount(() => exportRequest?.abort())
const filtered = computed(() => filterFindings(report.value?.items ?? [], status.value, kind.value, search.value))
const pageItems = computed(() => filtered.value.slice((page.value - 1) * pageSize, page.value * pageSize))
const kinds = computed(() => Array.from(new Set(report.value?.items?.map(item => item.kind))))
const groups = computed(() => groupFindings(report.value?.items ?? []))
const conclusion = computed(() => report.value ? assessmentConclusion(report.value) : '')
const hasFilter = computed(() => !!(status.value || kind.value || search.value?.trim()))
const canExport = computed(() => hasFilter.value && filtered.value.length > 0)
const exportHint = computed(() => {
  if (!hasFilter.value) return '请先筛选检查项'
  return canExport.value ? `导出全部 ${filtered.value.length} 条匹配结果` : '没有匹配的检查项'
})
async function exportFiltered() {
  if (!job.value || !canExport.value || exporting.value) return
  exportRequest = new AbortController()
  const { signal } = exportRequest
  exporting.value = true
  exportError.value = ''
  try {
    await downloadAssessmentExport(job.value.job_id, {
      mode: 'filtered', status: status.value || undefined, kind: kind.value || undefined, keyword: search.value?.trim() || undefined,
    }, signal)
  } catch (e: any) {
    if (!signal.aborted) exportError.value = e.message || '导出筛选结果失败'
  } finally {
    if (!signal.aborted) exporting.value = false
  }
}
const endpoints = computed(() => {
  const j = job.value
  if (!j) return ''
  const selected = j.config.scope
  function endpoint(name: string, type: string, database: string, schema: string) {
    const location = selected ? [database, schema && 'Schema ' + schema].filter(Boolean).join(' / ') : [...new Set([database, schema].filter(Boolean))].join(' / ')
    return name + ' (' + getDbTypeLabel(type) + ') · ' + location
  }
  if (selected) return endpoint(j.source_name, j.source_type, selected.source_catalog, selected.source_schema) + ' → ' +
    endpoint(j.target_name, j.target_type, selected.target_catalog, selected.target_schema)
  return endpoint(j.source_name, j.source_type, j.config.source_catalog, j.report?.scope?.source_schema || j.config.src_database) + ' → ' +
    endpoint(j.target_name, j.target_type, j.config.target_catalog, j.report?.scope?.target_schema || j.config.target_schema)
})
const scope = computed(() => {
  const c = job.value?.config
  const legacy = !c?.scope && job.value?.source_type === 'sqlserver' && !job.value.report?.scope?.source_schema
  return c ? [assessmentModes[c.migrate_mode], c.table_filter, assessmentOptions(c),
    legacy && '历史记录未指定源 Schema，沿用原迁移方向的范围'].filter(Boolean).join(' · ') : ''
})
const gradient = computed(() => {
  const c = report.value?.counts
  if (!c?.total) return 'var(--border)'
  let start = 0
  const segments = assessmentStates.map(s => {
    const end = start + 100 * c[s.key] / c.total
    const segment = s.color + ' ' + start + '% ' + end + '%'
    start = end
    return segment
  })
  return 'conic-gradient(' + segments.join(',') + ')'
})
async function printReport() {
  printing.value = true
  await nextTick()
  try { window.print() } finally { printing.value = false }
}
</script>

<style scoped>
.assessment { display: grid; gap: 16px; grid-template-columns: minmax(0,1fr); color: var(--fg-primary); }
.panel { padding: 18px 22px; border: 1px solid var(--border); border-radius: var(--radius-md); box-shadow: var(--shadow-sm); background: var(--bg-surface); }
.line, .actions { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; overflow-wrap: anywhere; }
.line { justify-content: space-between; }
.actions a { color: #15803d; text-decoration: none; }
.totals { display: flex; align-items: baseline; gap: 6px 20px; flex-wrap: wrap; margin-top: 16px; font-size: 13px; }
.totals b { font-size: 18px; margin: 0 2px; }
h2, h3 { margin: 0; font-size: 16px; }
p, .hint { color: var(--fg-muted); font-size: 13px; line-height: 1.6; overflow-wrap: anywhere; font-weight: 400; }
p { margin: 8px 0 0; }
.summary { display: grid; grid-template-columns: 145px minmax(150px, .5fr) minmax(300px, 1fr); gap: 28px; align-items: center; padding: 22px 0; }
.donut { height: 140px; width: 140px; display: grid; place-items: center; border-radius: 50%; }
.donut div { display: grid; align-content: center; text-align: center; gap: 4px; background: var(--bg-surface); width: 108px; height: 108px; border-radius: 50%; color: var(--fg-muted); font-size: 12px; }
.donut b { font-size: 23px; color: var(--fg-primary); }
.legend, .categories { display: grid; gap: 8px; }
.legend button { display: flex; align-items: center; gap: 8px; border: 0; cursor: pointer; background: transparent; padding: 6px 10px; color: inherit; border-radius: 4px; }
.legend button:hover, .legend button.active { background: var(--bg-surface2); }
.legend b { margin-left: auto; }
.legend i { width: 9px; height: 9px; border-radius: 3px; }
.category { display: grid; grid-template-columns: 90px minmax(60px,1fr) 55px; gap: 10px; font-size: 13px; align-items: center; }
.category b { text-align: right; }
.stack { display: flex; overflow: hidden; height: 9px; border-radius: 4px; }
.boundaries { border-top: 1px solid var(--border); padding-top: 6px; }
.coverage { margin-top: 6px; font-size: 13px; line-height: 1.65; }
.coverage summary { cursor: pointer; width: fit-content; font-weight: 600; }
.coverage div { display: grid; gap: 10px; grid-template-columns: 100px 75px 1fr; padding: 6px 0; border-bottom: 1px solid var(--border); overflow-wrap: anywhere; }
.brief { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.expand { padding: 4px 0; background: none; border: none; font: inherit; cursor: pointer; color: #165dff; }
.expand:hover { text-decoration: underline; }
.detail-row { padding: 0; }
.table-wrap { overflow-x: auto; margin: 16px 0; }
table { border-collapse: collapse; width: 100%; table-layout: fixed; }
.table-wrap table { min-width: 860px; }
th, td { text-align: left; padding: 11px 9px; border-bottom: 1px solid var(--border); overflow-wrap: anywhere; white-space: pre-line; font-size: 13px; line-height: 1.6; }
th { background: var(--bg-surface2); }
th:first-child { width: 10%; }
th:nth-child(2) { width: 16%; }
th:nth-child(3), th:nth-child(4) { width: 13%; }
.assessment :deep(.arco-btn-primary:not(:disabled)) { background: #15803d; }
.assessment-print { display: none; }
@media(max-width:930px) {
  .summary { grid-template-columns: 140px 1fr; }
  .categories { grid-column: 1 / -1; }
}
@media(max-width:600px) {
  .coverage div { grid-template-columns: auto 1fr; gap: 4px 12px; }
  .coverage div span:last-child { grid-column: 1 / -1; }
  .panel { padding: 14px; }
  .summary { gap: 14px; grid-template-columns: auto 1fr; }
  .donut { width: 112px; height: 112px; }
  .donut div { width: 86px; height: 86px; }
}
@media print {
  :global(body:has(.assessment-print) > :not(.assessment-print)) { display: none !important; }
  :global(body:has(.assessment-print)) { overflow: visible !important; height: auto !important; background: white !important; }
  .assessment-print { display: block; color: black; overflow-wrap: anywhere; }
  .assessment-print p { font-size: 10pt; color: #333; }
  .assessment-print th, .assessment-print td { padding: 5px; border: 1px solid #aaa; font-size: 9pt; }
  tr { break-inside: avoid; }
}
</style>
