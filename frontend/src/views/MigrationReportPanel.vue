<template>
  <div class="migration-report-panel">
    <div v-if="loading" style="text-align: center; padding: 24px">
      <a-spin />
    </div>

    <template v-else-if="fetchError || noReport">
      <a-alert v-if="fetchError" type="error">{{ fetchError }} <a-button type="text" size="small" @click="loadReport">重试</a-button></a-alert>
      <a-alert v-else-if="timingJob?.summary && (timingJob.status === 'failed' || timingJob.status === 'cancelled')"
        :type="timingJob.status === 'failed' ? 'error' : 'warning'" class="job-error">{{ timingJob.summary }}</a-alert>
      <p v-if="timingJob && timingJob.status !== 'running'">预估传输量 <strong>{{ formatEstimatedTransfer(timingJob) }}</strong></p>
      <a-empty v-if="noReport" description="暂无报告数据，请查看执行日志" />
    </template>

    <template v-else-if="report">
      <div class="report-heading">
        <div class="report-job">
          <a-tag v-if="jobStatus" :color="jobStatus.color">{{ jobStatus.text }}</a-tag>
          <span class="report-job-id">任务 {{ jobID }}</span>
        </div>
        <MigrationTimingSummary compact :job="timingJob" :loading="timingLoading" :unavailable="timingUnavailable" />
        <MigrationReportExportButton size="small" :loading="exporting" @export="exportReport" />
      </div>
      <a-alert v-if="timingJob?.status === 'failed' && timingJob.summary && !failedCount" type="error" class="job-error">{{ timingJob.summary }}</a-alert>
      <MongoMigrationPanel v-if="report.mongo_preflight || timingJob?.dst_db_type === 'mongodb'" :result="report.mongo_preflight" :report="report" :job="timingJob" />
      <template v-else>
      <div class="report-stats">
        <div><span>迁移表数</span><strong>{{ tableRows[0]?.totalLabel }}</strong></div>
        <div v-if="timingJob?.status !== 'running'" title="按目标库已确认提交的业务数据估算">
          <span>预估传输量</span><strong>{{ formatEstimatedTransfer(timingJob) }}</strong>
        </div>
        <div>
          <span>原始失败</span>
          <div class="report-failure-stat">
            <strong :class="{ 'report-danger': failedCount > 0 }">{{ failedCount }}</strong>
            <a-button v-if="failedCount > 0 || preparationFailures.length" type="text" size="mini" @click="showOriginalFailures()">查看失败原因</a-button>
          </div>
          <small v-if="preparationFailures.length" class="report-danger">迁移准备问题 {{ preparationFailures.length }} 项，需要处理</small>
        </div>
        <div><span>行数不一致</span><strong :class="{ 'row-count-mismatch': rowSummary.mismatched > 0 }">{{ rowSummary.checked ? rowSummary.mismatched : '—' }}</strong></div>
        <div><span>数据内容校验</span><strong :class="{ 'report-danger': dataValidationNeedsAttention(report.dataValidation) }">{{ dataValidationLabel(report.dataValidation) }}</strong></div>
        <div v-for="stat in warningSummary.levels" :key="stat.level">
          <span>{{ stat.label }}</span>
          <strong :class="stat.groupCount > 0 && 'warning-' + stat.level">{{ stat.groupCount }} 组</strong>
          <small class="warning-count">{{ stat.detailCount }} 条</small>
        </div>
      </div>
      <div v-if="!disableRepair" class="report-repair-summary" aria-live="polite">
        <span>原始报告记录失败 {{ failedCount }} 项，</span>
        <span v-if="repairSummary.state === 'loading'">修复状态加载中</span>
        <span v-else-if="repairSummary.state === 'unknown'">修复状态未知，请在对象修复中刷新重试</span>
        <template v-else>
          <span>修复执行成功 {{ repairSummary.repaired }} 项，</span>
          <span>{{ repairSummary.attention ? `当前待处理 ${repairSummary.attention} 个对象` : '当前无待处理对象' }}</span>
        </template>
      </div>
      <a-alert v-if="report.xugu_trim_trailing_spaces" type="warning" style="margin-bottom: 12px">{{ xuguTrailingSpaceNotice }}</a-alert>
      <a-alert v-if="dataValidationNeedsAttention(report.dataValidation)" type="warning" style="margin-bottom: 12px">数据内容校验未全部通过，请在“数据内容校验”中核查差异与失败原因。</a-alert>
      <a-alert v-if="nativeSchemaNeedsAttention(report)" type="error" style="margin-bottom:12px">达梦 Schema 预检或对象完整性核对未通过，请查看下方全对象清单和问题明细。</a-alert>
      <div v-if="report.auto_repairs?.length" class="auto-repair-summary" aria-label="自动修复汇总">
        <span>自动修复涉及 <strong>{{ autoRepairTableCount }}</strong> 张表、<strong>{{ report.auto_repairs.length }}</strong> 项字段调整</span>
        <a-button type="text" size="small" @click="activeTab = 'auto-repairs'">查看明细</a-button>
      </div>
      <div ref="reportTabs" class="report-tabs">
        <a-tabs v-model:active-key="activeTab" :lazy-load="false" :destroy-on-hide="false">
          <!-- ===== 迁移概览 ===== -->
          <a-tab-pane key="overview" title="迁移概览">
            <a-alert v-if="preparationFailures.length" type="error" class="row-notice">
              迁移准备报错 {{ preparationFailures.length }} 项
              <a-button type="text" size="mini" @click="showOriginalFailures('迁移准备问题')">查看原始报错</a-button>
            </a-alert>
            <a-alert v-if="rowIssueCount" type="warning" class="row-notice">
              {{ rowSummary.text }}
              <a-button type="text" size="mini" @click="showRowDifference()">{{ rowSummary.mismatched ? '查看行数差异' : '查看行数校验' }}</a-button>
            </a-alert>
            <a-table
              :data="overviewRows"
              row-key="key"
              :pagination="overviewRows.length > 10 ? { pageSize: 10 } : false"
              :scroll="{ x: 620, maxHeight: 'min(480px, 50vh)' }"
              size="small"
              :row-class="record => hasInlineDetails(record) ? '' : 'report-row-no-details'"
              :expandable="{ icon: (_, record) => hasInlineDetails(record) ? undefined : null }"
            >
              <template #columns>
                <a-table-column title="对象类型" data-index="label" :width="120" />
                <a-table-column title="总数" data-index="totalLabel" :width="80" />
                <a-table-column title="成功" :width="80">
                  <template #cell="{ record }">
                    <span>{{ record.successLabel }}</span>
                  </template>
                </a-table-column>
                <a-table-column title="失败" :width="80">
                  <template #cell="{ record }">
                    <span v-if="record.isTrigger">—</span>
                    <span v-else :style="record.failed > 0 ? 'color: #f53f3f' : ''">{{ record.failedLabel }}</span>
                  </template>
                </a-table-column>
                <a-table-column title="状态">
                  <template #cell="{ record }">
                    <span v-if="record.isTrigger" style="color: #86909c">
                      <template v-if="record.sourceInventoryOnly">{{ record.statusLabel }}</template>
                      <template v-else>⊘ 未迁移（{{ record.total === -1 ? '获取失败' : record.total + ' 个' }}）</template>
                    </span>
                    <template v-else><a-tag :color="record.statusColor">{{ record.statusLabel }}</a-tag><span v-if="record.isCompatibility"> 新建 {{ record.created }}，复用 {{ record.reused }}</span></template>
                  </template>
                </a-table-column>
                <a-table-column title="明细" :width="108" fixed="right" align="center">
                  <template #cell="{ record }">
                    <a-button v-if="record.failed > 0 && !record.isInformational" type="text" size="small"
                      :aria-label="`查看${record.label}失败原因`" @click="showOriginalFailures(record.label)">查看原因</a-button>
                    <span v-else class="report-muted">—</span>
                  </template>
                </a-table-column>
              </template>

              <template #expand-row="{ record }">
                <OracleMySQLAutoIncrementPanel v-if="record.autoIncrementItems?.length" :items="record.autoIncrementItems" />
                <CompatibilityFunctionsPanel v-else-if="record.compatibilityReport" :report="record.compatibilityReport" :kind="record.compatibilityKind" />
              </template>
            </a-table>
          </a-tab-pane>

          <a-tab-pane v-if="originalFailures.length" key="failures" title="失败明细">
            <MigrationFailureList
              :key="failureRequest"
              :entries="originalFailures"
              :disable-repair="disableRepair"
              :initial-category="failureCategory"
              @repair="goToRepair"
            />
          </a-tab-pane>

          <a-tab-pane v-if="report.auto_repairs?.length" key="auto-repairs">
            <template #title>自动修复明细（{{ report.auto_repairs.length }}）</template>
            <AutoRepairPanel :key="jobID" :repairs="report.auto_repairs" />
          </a-tab-pane>

          <!-- ===== 行数对比 ===== -->
          <a-tab-pane v-if="rowEntries.length" key="rowcount">
            <template #title>行数对比 <a-badge v-if="rowIssueCount" :count="rowIssueCount" :dot-style="{ backgroundColor: 'rgb(var(--orange-6))' }" /></template>
            <MigrationRowCountPanel :key="jobID" ref="rowPanel" :entries="rowEntries" :summary="rowSummary.text" />
          </a-tab-pane>
          <a-tab-pane key="validation" title="数据内容校验">
            <DataValidationPanel :report="report.dataValidation" />
          </a-tab-pane>
          <a-tab-pane v-if="!disableRepair" key="repair">
            <template #title>
              对象修复
              <a-badge v-if="repairSummary.state === 'ready' && repairSummary.attention > 0" :count="repairSummary.attention" :dot-style="repairSummary.review === repairSummary.attention ? { backgroundColor: 'rgb(var(--orange-6))' } : undefined" style="margin-left: 6px" />
            </template>
            <MigrationRepairPanel ref="repairPanel" :jobID="jobID" :report="report" @summary-change="updateRepairSummary" @show-row-difference="showRowDifference">
              <template v-if="failedCount > 0" #empty-action>
                <a-button type="text" size="small" @click="showOriginalFailures()">查看原始失败原因</a-button>
              </template>
            </MigrationRepairPanel>
          </a-tab-pane>
          <a-tab-pane v-if="warningSummary.detailCount" key="warnings" title="迁移告警与提示">
            <MigrationWarningsTable :summary="warningSummary" />
          </a-tab-pane>
        </a-tabs>
      </div>
      <DamengNativePreflightPanel v-if="report.native_schema" :result="report.native_schema.preflight" :inventory="report.native_schema.inventory" :verification="report.native_schema.verification" readonly />
      <PartitionPreflightPanel v-if="report.partition_migration" :result="report.partition_migration" :jobID="jobID" readonly :compact="compactPartitionRecords" />
      <div v-if="savedPGPreflight" ref="preflightSection" style="margin-top: 16px" tabindex="-1" aria-label="迁移前预检记录">
        <a-collapse v-model:active-key="preflightActiveKeys">
          <a-collapse-item key="preflight" :header="`迁移前预检记录（${preflightStatusLabel(savedPGPreflight)}）`">
            <PGPreflightPanel :result="savedPGPreflight" :excluded="savedPGPreflight.excluded" readonly />
          </a-collapse-item>
        </a-collapse>
      </div>
      </template>
    </template>
  </div>
</template>

<script setup lang="ts">
import MigrationReportExportButton from '@/components/MigrationReportExportButton.vue'
import { downloadMigrationReport, type MigrationReportExportFormat } from '@/utils/migrationReportExport'
import MongoMigrationPanel from '@/components/MongoMigrationPanel.vue'
import MigrationRowCountPanel from '@/components/MigrationRowCountPanel.vue'
import MigrationWarningsTable from '@/components/MigrationWarningsTable.vue'
import { indexMigrationDataIssues, rowCountEntries, summarizeRowCounts } from '@/utils/migrationDataIssues'
import MigrationRepairPanel from '@/components/MigrationRepairPanel.vue'
import MigrationFailureList from '@/components/MigrationFailureList.vue'
import MigrationTimingSummary from '@/components/MigrationTimingSummary.vue'
import CompatibilityFunctionsPanel from '@/components/CompatibilityFunctionsPanel.vue'
import OracleMySQLAutoIncrementPanel from '@/components/OracleMySQLAutoIncrementPanel.vue'
import DataValidationPanel from '@/components/DataValidationPanel.vue'
import AutoRepairPanel from '@/components/AutoRepairPanel.vue'
import { groupAutoRepairs } from '@/utils/autoRepairs'
import { formatEstimatedTransfer, reportCategories, migrationOverviewRows, overviewRowHasDetails, originalFailureDetails, nativeSchemaNeedsAttention, dataValidationLabel, dataValidationNeedsAttention, preflightStatusLabel, migrationReportPreflightPanel, pgMySQLPreparationFailures, xuguTrailingSpaceNotice, isMigrationWarning, migrationWarningLabel, summarizeMigrationWarnings } from '@/utils/migrationReport'
import type { RepairFocusTarget, RepairSummary } from '@/utils/migrationRepair'
import PGPreflightPanel from './PGMySQLPreflightPanel.vue'
import DamengNativePreflightPanel from './DamengNativePreflightPanel.vue'
import PartitionPreflightPanel from './PartitionPreflightPanel.vue'
import { ref, computed, nextTick, onMounted, onUnmounted, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import {
  getDataMigrationReport,
  getDataMigrationJob,
  type DataMigrationJob,
  type MigrationReport,
} from '@/api/migration'

const props = defineProps<{ jobID: string; compactPartitionRecords?: boolean; disableRepair?: boolean }>()
const emit = defineEmits<{ loaded: [jobID: string, report: MigrationReport] }>()

const repairPanel = ref<InstanceType<typeof MigrationRepairPanel> | null>(null)
const activeTab = ref('overview')
const reportTabs = ref<HTMLElement | null>(null)
const repairSummary = ref<RepairSummary>({ jobID: props.jobID, state: 'loading', repaired: 0, attention: 0 })
const report = ref<MigrationReport | null>(null)
const savedPGPreflight = computed(() => migrationReportPreflightPanel(report.value))
const timingJob = ref<DataMigrationJob | null>(null)
const warningSummary = computed(() => summarizeMigrationWarnings(report.value, timingJob.value))
const jobStatus = computed(() => {
  const job = timingJob.value
  if (!job) return
  if (isMigrationWarning(job)) return { text: migrationWarningLabel, color: 'orange' }
  return {
    running: { text: '迁移中', color: 'blue' },
    done: { text: '已完成', color: 'green' },
    failed: { text: '迁移失败', color: 'red' },
    cancelled: { text: '已取消', color: 'gray' },
  }[job.status]
})
const timingLoading = ref(false)
const timingUnavailable = ref(false)
const exporting = ref(false)
const loading = ref(false)
const fetchError = ref('')
const noReport = ref(false)
const preflightSection = ref<HTMLElement | null>(null)
const preflightActiveKeys = ref<string[]>([])
const failureCategory = ref('')
const failureRequest = ref(0)

// Ordinary failures use the shared list. Special inventory rows retain their own views.
function hasInlineDetails(row: Record<string, unknown>) {
  return (row.isCompatibility || row.isTriggerAdaptation) && overviewRowHasDetails(row)
}

function updateRepairSummary(summary: RepairSummary) {
  if (summary.jobID === props.jobID) repairSummary.value = summary
}
async function goToRepair(kind: string, item: Omit<RepairFocusTarget, 'kind'>) {
  kind = kind.startsWith('native:') ? kind.slice(7) : kind
  const jobID = props.jobID
  activeTab.value = 'repair'
  await nextTick()
  if (jobID !== props.jobID) return
  await repairPanel.value?.focusObject({ ...item, kind })
}

async function showPreflight() {
  if (!savedPGPreflight.value) return
  preflightActiveKeys.value = ['preflight']
  await nextTick()
  preflightSection.value?.focus({ preventScroll: true })
  preflightSection.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
defineExpose({ showPreflight })

const tableRows = computed(() => report.value ? reportCategories(report.value) : [])
const overviewRows = computed(() => migrationOverviewRows(tableRows.value))
const autoRepairTableCount = computed(() => groupAutoRepairs(report.value?.auto_repairs).length)

const dataIssueIndex = computed(() => indexMigrationDataIssues(report.value))
const rowSummary = computed(() => summarizeRowCounts(report.value, dataIssueIndex.value))
const rowEntries = computed(() => rowCountEntries(report.value, dataIssueIndex.value))
const rowIssueCount = computed(() => rowEntries.value.filter(entry => entry.color !== 'green').length)
const rowPanel = ref<InstanceType<typeof MigrationRowCountPanel> | null>(null)
async function showRowDifference(table?: string) {
  const id = props.jobID
  activeTab.value = 'rowcount'
  await nextTick()
  if (id === props.jobID) await rowPanel.value?.focusTable(table)
}
const failedCount = computed(() => tableRows.value.reduce((total, row) => total + (row.isInformational ? 0 : row.failed), 0))
const preparationFailures = computed(() => report.value ? pgMySQLPreparationFailures(report.value, tableRows.value) : [])
const originalFailures = computed(() => [
  ...preparationFailures.value.map(detail => ({ ...detail, category: '迁移准备问题' })),
  ...originalFailureDetails(tableRows.value),
])

async function showOriginalFailures(category = '') {
  failureCategory.value = category
  failureRequest.value++
  activeTab.value = 'failures'
  await nextTick()
  if (activeTab.value === 'failures') reportTabs.value?.scrollIntoView?.({ block: 'nearest' })
}

let reportRequest = 0
let timingPromise: Promise<void> | null = null

async function loadTiming(jobID: string, request: number) {
  const isCurrent = () => request === reportRequest && jobID === props.jobID
  try {
    const res = await getDataMigrationJob(jobID)
    if (isCurrent()) timingJob.value = res.data
  } catch {
    if (isCurrent()) timingUnavailable.value = true
  } finally {
    if (isCurrent()) timingLoading.value = false
  }
}

async function loadReport() {
  const request = ++reportRequest
  const jobID = props.jobID
  loading.value = true
  fetchError.value = ''
  noReport.value = false
  report.value = null
  timingJob.value = null
  timingLoading.value = true
  timingUnavailable.value = false
  timingPromise = loadTiming(jobID, request)
  activeTab.value = 'overview'
  failureCategory.value = ''
  repairSummary.value = { jobID, state: 'loading', repaired: 0, attention: 0 }
  preflightActiveKeys.value = []
  try {
    const res = await getDataMigrationReport(jobID)
    if (request !== reportRequest) return
    report.value = res.data
    const preflight = savedPGPreflight.value
    preflightActiveKeys.value = preflight && !preflight.ready ? ['preflight'] : []
    emit('loaded', jobID, res.data)
  } catch (e: any) {
    if (request !== reportRequest) return
    if (e?.response?.status === 404) {
      noReport.value = true
    } else {
      fetchError.value = '暂无报告数据'
    }
  } finally {
    if (request === reportRequest) loading.value = false
  }
}

async function exportReport(format: MigrationReportExportFormat = 'html') {
  if (!report.value || exporting.value) return
  const request = reportRequest
  const jobID = props.jobID
  const currentReport = report.value
  const isCurrent = () => request === reportRequest && jobID === props.jobID
  exporting.value = true
  try {
    if (timingPromise) await timingPromise
    if (!isCurrent()) return
    await downloadMigrationReport({
      origin: 'panel', jobID, job: timingJob.value, report: currentReport, timingUnavailable: timingUnavailable.value,
      repairPanel: repairPanel.value, isCurrent,
    }, format)
  } catch (error: any) {
    if (isCurrent()) Message.error(error?.response?.data?.error || error?.message || '导出报告失败，请重试')
  } finally {
    exporting.value = false
  }
}

onMounted(loadReport)
watch(() => report.value?.auto_repairs?.length, count => {
  if (!count && activeTab.value === 'auto-repairs') activeTab.value = 'overview'
})
watch(() => props.jobID, loadReport)
onUnmounted(() => { reportRequest++ })
</script>

<style scoped>
.migration-report-panel {
  min-width: 0;
  container: report / inline-size;
}
.report-repair-summary { margin: 9px 0 12px; color: var(--color-text-3); font-size: 12px; line-height: 1.6; }
.auto-repair-summary { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; padding: 8px 12px; margin-bottom: 12px; border-radius: 4px; background: var(--color-fill-1); color: var(--color-text-2); font-size: 13px; }
.auto-repair-summary strong { color: var(--color-text-1); font-variant-numeric: tabular-nums; }
.report-heading { display: flex; align-items: center; gap: 16px; margin-bottom: 14px; }
.report-job { flex: 1; min-width: 0; display: flex; flex-wrap: wrap; gap: 5px 10px; align-items: center; }
.report-job-id { color: var(--color-text-2); font-size: 12px; overflow-wrap: anywhere; }
.job-error { margin-bottom: 12px; max-height: min(160px, 25vh); overflow: auto; overflow-wrap: anywhere; }
.report-muted { color: var(--color-text-4); }
.report-stats {
  display: grid;
  grid-template-columns: 1fr 1.25fr 1.4fr 1.1fr 1.2fr repeat(3, 1fr);
  gap: 12px 0;
  padding: 14px 0;
  border: 1px solid var(--color-border-2);
  border-radius: 9px;
  background: var(--color-bg-2);
}
.report-stats > div { min-width: 0; padding: 0 16px; overflow-wrap: anywhere; }
.report-stats > div + div { border-left: 1px solid var(--color-border-2); }
.report-stats > div > span { display: block; color: var(--color-text-2); font-size: 12px; margin-bottom: 5px; }
.report-failure-stat { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 8px; }
.report-failure-stat :deep(.arco-btn) { padding: 0; color: #15803d; }
.report-stats strong { font-size: 20px; font-weight: 600; line-height: 1.3; font-variant-numeric: tabular-nums; }
.warning-count { display: block; margin-top: 2px; color: var(--color-text-2); font-size: 12px; }
.warning-high { color: rgb(var(--danger-7)); }
.warning-review { color: rgb(var(--orange-7)); }
.warning-info { color: rgb(var(--arcoblue-7)); }
.report-tabs { scroll-margin-bottom: 80px; }
.report-danger { color: #dc2626; }
.row-notice { margin-bottom: 12px; }
.row-count-mismatch { color: #ff7d00; }

.migration-report-panel :deep(.arco-table-cell) { overflow-wrap: anywhere; }
/* Arco 2.58 falls back to its default icon for null. Keep the icon contract,
   and remove non-actionable buttons from both pointer and keyboard navigation. */
.migration-report-panel :deep(.report-row-no-details .arco-table-expand-btn) { display: none; }
.migration-report-panel :deep(.arco-tabs-tab-active), .migration-report-panel :deep(.arco-tabs-tab:hover) { color: #15803d; }
.migration-report-panel :deep(.arco-tabs-nav-ink) { background: #16a34a; }
@container report (max-width: 900px) {
  .report-heading { flex-wrap: wrap; gap: 10px; }
  .report-heading :deep(.migration-timing) { flex-basis: 100%; order: 1; }
  .report-stats > div { padding: 0 10px; }
}
@container report (max-width: 960px) {
  .report-stats { grid-template-columns: repeat(4, minmax(0, 1fr)); }
  .report-stats > div:nth-child(4n+1) { border-left: 0; }
}
@container report (max-width: 560px) {
  .report-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .report-stats > div:nth-child(odd) { border-left: 0; }
}
@container report (max-width: 400px) {
  .report-job { flex-direction: column; align-items: flex-start; }
  .report-stats strong { font-size: 17px; }
}
</style>
