<template>
  <div class="migration-report-panel">
    <div v-if="loading" style="text-align: center; padding: 24px">
      <a-spin />
    </div>

    <a-alert v-else-if="fetchError" type="error">{{ fetchError }} <a-button type="text" size="small" @click="loadReport">重试</a-button></a-alert>
    <a-empty v-else-if="noReport" description="暂无报告数据，请查看执行日志" />

    <template v-else-if="report">
      <div class="report-heading">
        <div><h3>迁移报告</h3><span>任务 {{ jobID }}</span></div>
        <a-button size="small" :loading="exporting" @click="exportReport">
          <template #icon><icon-download /></template>
          导出报告
        </a-button>
      </div>
      <MigrationTimingSummary :job="timingJob" :loading="timingLoading" :unavailable="timingUnavailable" />
      <MongoMigrationPanel v-if="report.mongo_preflight || timingJob?.dst_db_type === 'mongodb'" :result="report.mongo_preflight" :report="report" :job="timingJob" />
      <template v-else>
      <div class="report-stats">
        <div><span>迁移表数</span><strong>{{ tableRows[0]?.totalLabel }}</strong></div>
        <div>
          <span>原始报告记录失败</span>
          <div class="report-failure-stat">
            <strong :class="{ 'report-danger': failedCount > 0 }">{{ failedCount }}</strong>
            <a-button v-if="failedCount > 0 || preparationFailures.length" type="text" size="mini" @click="showOriginalFailures">查看失败原因</a-button>
          </div>
          <small v-if="preparationFailures.length" class="report-danger">迁移准备问题 {{ preparationFailures.length }} 项，需要处理</small>
        </div>
        <div><span>行数不一致</span><strong :class="{ 'row-count-mismatch': rowSummary.mismatched > 0 }">{{ rowSummary.checked ? rowSummary.mismatched : '—' }}</strong></div>
        <div><span>数据内容校验</span><strong :class="{ 'report-danger': dataValidationNeedsAttention(report.dataValidation) }">{{ dataValidationLabel(report.dataValidation) }}</strong></div>
        <div><span>迁移告警</span><strong>{{ report.warnings?.length || 0 }}</strong></div>
      </div>
      <div class="report-repair-summary" aria-live="polite">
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
      <a-tabs v-model:active-key="activeTab" :lazy-load="false" :destroy-on-hide="false">
        <!-- ===== 迁移概览 ===== -->
        <a-tab-pane key="overview" title="迁移概览">
          <a-alert v-if="preparationFailures.length" type="error" class="row-notice">
            迁移准备报错 {{ preparationFailures.length }} 项
            <a-button type="text" size="mini" @click="showOriginalFailures">查看原始报错</a-button>
          </a-alert>
          <a-alert v-if="rowIssueCount" type="warning" class="row-notice">
            {{ rowSummary.text }}
            <a-button type="text" size="mini" @click="showRowDifference()">{{ rowSummary.mismatched ? '查看行数差异' : '查看行数校验' }}</a-button>
          </a-alert>
          <a-table
            :data="overviewRows"
            row-key="key"
            :pagination="{ pageSize: 10 }"
            :scroll="{ x: 600 }"
            size="small"
            :row-class="record => overviewRowHasDetails(record) ? '' : 'report-row-no-details'"
            :expandable="{ icon: (_, record) => overviewRowHasDetails(record) ? undefined : null }"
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
            </template>

            <template #expand-row="{ record }">
              <OracleMySQLAutoIncrementPanel v-if="record.autoIncrementItems?.length" :items="record.autoIncrementItems" />
              <CompatibilityFunctionsPanel v-else-if="record.compatibilityReport" :report="record.compatibilityReport" :kind="record.compatibilityKind" />
              <div v-else class="failure-list">
                <div v-if="record.items.length > 5" class="failure-pagination">
                  <a-pagination
                    :current="getFailurePagination(record.key).current"
                    :page-size="getFailurePagination(record.key).pageSize"
                    :total="record.items.length"
                    :page-size-options="[5, 10, 20, 50]"
                    show-total
                    show-page-size
                    size="small"
                    @change="setFailurePage(record.key, $event)"
                    @page-size-change="setFailurePageSize(record.key, $event)"
                  />
                </div>
                <div
                  v-for="item in pagedFailureItems(record)"
                  :key="item.key"
                  class="failure-item"
                >
                  <div class="failure-heading">
                    <div class="failure-name">{{ item.nameLabel }}{{ item.name }}</div>
                    <a-button type="text" size="mini" @click="goToRepair(record.key, item)">去修复</a-button>
                  </div>
                  <template v-if="record.key === 'indexes'">
                    <div v-if="item.source_name" class="failure-context">源索引名称：{{ item.source_name }}</div>
                    <div v-if="item.target_name" class="failure-context">{{ item.targetNameLabel }}{{ item.target_name }}</div>
                    <div v-if="item.targetTableLabel" class="failure-context">目标表：{{ item.targetTableLabel }}</div>
                  </template>
                  <div v-if="item.table" class="failure-context">所属表：{{ item.table }}</div>
                  <div class="failure-context">失败阶段：{{ item.stageLabel }}</div>
                  <MigrationOriginalError :error="item.error" :driver-error="item.driver_error" @copy="copyReportText($event, '报错')" />
                  <div v-if="item.showTargetDDL" class="failure-ddl">
                    <template v-if="item.ddl?.trim()">
                      <div class="ddl-header">
                        <a-button size="mini" type="text" @click="copyDDL(item.ddl)">复制 DDL</a-button>
                        <span>目标 DDL：</span>
                      </div>
                      <pre class="ddl-code">{{ item.ddl }}</pre>
                    </template>
                    <span v-else style="color: #86909c">目标 DDL：{{ item.emptyDDLMessage }}</span>
                  </div>
                  <div v-if="item.source_ddl?.trim()" class="failure-source-ddl">
                    <template v-if="item.sourceIndexDDL">
                      <div class="ddl-header">
                        <a-button size="mini" type="text" @click="copyDDL(item.sourceIndexDDL)">复制源端索引定义</a-button>
                        <span>源端失败索引定义（仅供参考，需适配目标库）：</span>
                      </div>
                      <pre class="ddl-code">{{ item.sourceIndexDDL }}</pre>
                    </template>
                    <details v-if="item.sourceIndexDDL" class="source-table-details">
                      <summary>查看完整源端表定义</summary>
                      <div class="ddl-header">
                        <a-button size="mini" type="text" @click="copyDDL(item.source_ddl)">复制源端表定义</a-button>
                        <span>{{ item.sourceDDLLabel }}</span>
                      </div>
                      <pre class="ddl-code">{{ item.source_ddl }}</pre>
                    </details>
                    <template v-else>
                      <div class="ddl-header">
                        <a-button size="mini" type="text" @click="copyDDL(item.source_ddl)">{{ item.sourceDDLCopyLabel }}</a-button>
                        <span>{{ item.sourceDDLLabel }}</span>
                      </div>
                      <pre class="ddl-code">{{ item.source_ddl }}</pre>
                    </template>
                  </div>
                  <div v-if="item.suggestion || item.suggested_ddl || item.column_renames?.length" class="failure-suggestion">
                    <div class="ddl-header"><span>{{ item.suggested_ddl || item.column_renames?.length ? item.suggestedDDLLabel : '处理建议' }}</span></div>
                    <a-alert v-if="item.suggestion" type="warning">{{ item.suggestion }}</a-alert>
                    <ul v-if="item.column_renames?.length" class="column-renames">
                      <li v-for="(rename, index) in item.column_renames" :key="index">
                        <code>{{ rename.source }}</code> → <code>{{ rename.target }}</code>
                      </li>
                    </ul>
                    <template v-if="item.suggested_ddl">
                      <div class="ddl-header">
                        <a-button size="mini" type="text" @click="copyDDL(item.suggested_ddl)">复制建议 DDL</a-button>
                      </div>
                      <pre class="ddl-code">{{ item.suggested_ddl }}</pre>
                    </template>
                  </div>
                </div>
                <div v-if="record.failed > record.items.length" class="failure-context">另有 {{ record.failed - record.items.length }} 项未保存错误明细，请查看任务执行日志。</div>
              </div>
            </template>
          </a-table>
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
        <a-tab-pane key="repair">
          <template #title>
            对象修复
            <a-badge v-if="repairSummary.state === 'ready' && repairSummary.attention > 0" :count="repairSummary.attention" :dot-style="repairSummary.review === repairSummary.attention ? { backgroundColor: 'rgb(var(--orange-6))' } : undefined" style="margin-left: 6px" />
          </template>
          <MigrationRepairPanel ref="repairPanel" :jobID="jobID" :report="report" @summary-change="updateRepairSummary" @show-row-difference="showRowDifference">
            <template v-if="failedCount > 0" #empty-action>
              <a-button type="text" size="small" @click="showOriginalFailures">查看原始失败原因</a-button>
            </template>
          </MigrationRepairPanel>
        </a-tab-pane>
        <a-tab-pane v-if="report.warnings?.length" key="warnings" title="迁移告警">
          <MigrationWarningsTable :warnings="report.warnings" />
        </a-tab-pane>
      </a-tabs>
      <a-modal v-if="originalFailuresVisible" v-model:visible="originalFailuresVisible" title="原始失败原因" :mask-closable="false"
        width="min(800px, calc(100vw - 48px))" :body-style="{ maxHeight: '65vh', overflowY: 'auto' }">
        <article v-for="detail in visibleOriginalFailures" :key="detail.key" class="failure-item">
          <a-alert v-if="'missing' in detail" type="warning">{{ detail.category }}：另有 {{ detail.missing }} 项未保存错误明细，请查看任务执行日志。</a-alert>
          <template v-else>
            <div class="failure-name">{{ detail.category }} · {{ detail.name }}</div>
            <div v-if="detail.item.table" class="failure-context">所属表：{{ detail.item.table }}</div>
            <div class="failure-context">失败阶段：{{ detail.stageLabel }}</div>
            <MigrationOriginalError :error="detail.item.error" :driver-error="detail.item.driver_error" @copy="copyReportText($event, '报错')" />
            <details v-for="[label, ddl] in recordedFailureDDL(detail.item)" :key="label" class="source-table-details">
              <summary>{{ label }}</summary>
              <pre class="ddl-code">{{ ddl }}</pre>
            </details>
          </template>
        </article>
        <a-pagination v-if="originalFailures.length > 10" v-model:current="originalFailurePage" :total="originalFailures.length" :page-size="10" />
        <template #footer><a-button @click="originalFailuresVisible = false">关闭</a-button></template>
      </a-modal>
      <DamengNativePreflightPanel v-if="report.native_schema" :result="report.native_schema.preflight" :inventory="report.native_schema.inventory" :verification="report.native_schema.verification" readonly />
      <PartitionPreflightPanel v-if="report.partition_migration" :result="report.partition_migration" readonly />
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
import MongoMigrationPanel from '@/components/MongoMigrationPanel.vue'
import MigrationRowCountPanel from '@/components/MigrationRowCountPanel.vue'
import MigrationWarningsTable from '@/components/MigrationWarningsTable.vue'
import { indexMigrationDataIssues, rowCountEntries, summarizeRowCounts } from '@/utils/migrationDataIssues'
import MigrationRepairPanel from '@/components/MigrationRepairPanel.vue'
import MigrationOriginalError from '@/components/MigrationOriginalError.vue'
import MigrationTimingSummary from '@/components/MigrationTimingSummary.vue'
import CompatibilityFunctionsPanel from '@/components/CompatibilityFunctionsPanel.vue'
import OracleMySQLAutoIncrementPanel from '@/components/OracleMySQLAutoIncrementPanel.vue'
import DataValidationPanel from '@/components/DataValidationPanel.vue'
import AutoRepairPanel from '@/components/AutoRepairPanel.vue'
import { formatAutoRepairs, groupAutoRepairs } from '@/utils/autoRepairs'
import { formatMongoMigrationReport, reportCategories, migrationOverviewRows, overviewRowHasDetails, originalFailureDetails, formatReportCategories, formatReportRowCounts, formatReportWarnings, nativeSchemaNeedsAttention, dataValidationLabel, dataValidationNeedsAttention, formatDataValidation, formatMigrationTiming, preflightStatusLabel, migrationPGPreflight, migrationReportPreflightPanel, pgMySQLPreparationFailures, xuguTrailingSpaceNotice } from '@/utils/migrationReport'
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
  type ObjectResult,
} from '@/api/migration'
import { copyText } from '@/utils/clipboard'

const props = defineProps<{ jobID: string }>()
const emit = defineEmits<{ loaded: [jobID: string, report: MigrationReport] }>()

const repairPanel = ref<InstanceType<typeof MigrationRepairPanel> | null>(null)
const activeTab = ref('overview')
const repairSummary = ref<RepairSummary>({ jobID: props.jobID, state: 'loading', repaired: 0, attention: 0 })
const report = ref<MigrationReport | null>(null)
const savedPGPreflight = computed(() => migrationReportPreflightPanel(report.value))
const timingJob = ref<DataMigrationJob | null>(null)
const timingLoading = ref(false)
const timingUnavailable = ref(false)
const exporting = ref(false)
const loading = ref(false)
const fetchError = ref('')
const noReport = ref(false)
const preflightSection = ref<HTMLElement | null>(null)
const preflightActiveKeys = ref<string[]>([])
const failurePagination = ref<Record<string, { current: number; pageSize: number }>>({})

function getFailurePagination(key: string) {
  return failurePagination.value[key] ?? { current: 1, pageSize: 5 }
}
function setFailurePage(key: string, current: number) {
  failurePagination.value[key] = { ...getFailurePagination(key), current }
}
function setFailurePageSize(key: string, pageSize: number) {
  failurePagination.value[key] = { current: 1, pageSize }
}
function pagedFailureItems(record: ReturnType<typeof reportCategories>[number]) {
  const { current, pageSize } = getFailurePagination(record.key)
  return record.items.slice((current - 1) * pageSize, current * pageSize)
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
const originalFailuresVisible = ref(false)
const originalFailurePage = ref(1)
const originalFailures = computed(() => [
  ...preparationFailures.value.map(detail => ({ ...detail, category: '迁移准备问题' })),
  ...originalFailureDetails(tableRows.value),
])
const visibleOriginalFailures = computed(() => originalFailures.value.slice((originalFailurePage.value - 1) * 10, originalFailurePage.value * 10))

function showOriginalFailures() {
  originalFailurePage.value = 1
  originalFailuresVisible.value = true
}
function recordedFailureDDL(item: ObjectResult) {
  return [['目标 DDL', item.ddl], ['源端 DDL', item.source_ddl], ['建议 DDL', item.suggested_ddl]].filter(([, ddl]) => ddl?.trim())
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
  originalFailuresVisible.value = false
  repairSummary.value = { jobID, state: 'loading', repaired: 0, attention: 0 }
  preflightActiveKeys.value = []
  failurePagination.value = {}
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

async function exportReport() {
  if (!report.value || exporting.value) return
  const request = reportRequest
  const jobID = props.jobID
  const r = report.value
  exporting.value = true
  try {
    if (timingPromise) await timingPromise
    if (request !== reportRequest || jobID !== props.jobID) return
    const lines: string[] = []

    lines.push('单次迁移报告')
    lines.push(`Job ID: ${jobID}`)
    for (const line of formatMigrationTiming(timingJob.value, timingUnavailable.value)) lines.push(line)
    lines.push(`导出时间: ${new Date().toLocaleString('zh-CN')}`)
    lines.push('')
    if (r.mongo_preflight || timingJob.value?.dst_db_type === 'mongodb') {
      for (const line of formatMongoMigrationReport(r, timingJob.value)) lines.push(line)
    } else {
      if (r.xugu_trim_trailing_spaces) lines.push(xuguTrailingSpaceNotice, '')

      for (const line of formatAutoRepairs(r.auto_repairs)) lines.push(line)
      const preflight = migrationPGPreflight(r)
      if (preflight) { lines.push('=== 兼容预检与计划 ===', JSON.stringify(preflight, null, 2), '') }
      if (r.partition_migration) {
        const plan = r.partition_migration
        const title = plan.target_type === 'mysql' && ['sqlserver', 'mysql'].includes(plan.source_type) ? (plan.source_type === 'mysql' ? 'MySQL → MySQL 迁移预检与核验' : 'SQL Server → MySQL 迁移预检与核验') : '分区迁移计划、名称映射与逐叶核验'
        lines.push('=== ' + title + ' ===', JSON.stringify(plan, null, 2), '')
      }
      for (const line of formatReportWarnings(r.warnings)) lines.push(line)
      for (const line of formatReportCategories(r)) lines.push(line)
      if (r.native_schema) lines.push('=== 达梦全对象清单、预检与核对 ===', JSON.stringify(r.native_schema, null, 2), '')

      for (const line of formatReportRowCounts(r)) lines.push(line)
      for (const line of formatDataValidation(r.dataValidation)) lines.push(line)
      if (repairPanel.value) {
        try {
          for (const line of await repairPanel.value.exportHistory()) lines.push(line)
        }
        catch (error: any) { Message.error(error?.response?.data?.error || error?.message || '修复历史加载失败，请重试导出'); return }
      }
    }
    if (request !== reportRequest || jobID !== props.jobID) return
    const blob = new Blob([lines.join('\n')], { type: 'text/plain;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `migration-report-${jobID.slice(0, 8)}.txt`
    a.click()
    URL.revokeObjectURL(url)
  } finally {
    exporting.value = false
  }
}

function copyDDL(ddl: string) { return copyReportText(ddl, 'DDL') }

async function copyReportText(value: string, label: string) {
  try {
    await copyText(value)
    Message.success(`${label}已复制`)
  } catch {
    Message.error('复制失败')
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
  container-type: inline-size;
}
.failure-list {
  padding: 8px 16px;
  background: #f7f8fa;
}
.failure-pagination {
  display: flex;
  justify-content: flex-end;
  margin-bottom: 8px;
}
.failure-item {
  padding: 8px 0;
  border-bottom: 1px solid #e5e6eb;
}
.failure-item:last-child {
  border-bottom: none;
}
.failure-name {
  font-weight: 600;
  margin-bottom: 4px;
}
.failure-heading { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; }
.report-repair-summary { margin: -8px 0 20px; color: var(--color-text-2); font-size: 13px; }
.auto-repair-summary { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; padding: 8px 12px; margin-bottom: 12px; border-radius: 4px; background: var(--color-fill-1); color: var(--color-text-2); font-size: 13px; }
.auto-repair-summary strong { color: var(--color-text-1); font-variant-numeric: tabular-nums; }
.failure-suggestion { margin-top: 12px; }
.failure-source-ddl { margin-top: 12px; }
.source-table-details { margin-top: 12px; }
.source-table-details summary { cursor: pointer; color: var(--color-text-2); margin-bottom: 8px; }
.failure-context { color: var(--color-text-2); font-size: 13px; margin-bottom: 4px; overflow-wrap: anywhere; }
.column-renames { padding-left: 20px; overflow-wrap: anywhere; }
.ddl-header {
  display: flex;
  justify-content: flex-start;
  align-items: center;
  gap: 8px;
  margin-bottom: 4px;
}
.ddl-code {
  background: #1d1d1d;
  color: #d4d4d4;
  padding: 8px 12px;
  border-radius: 4px;
  font-size: 12px;
  font-family: 'Menlo', 'Monaco', 'Courier New', monospace;
  overflow: auto;
  max-height: 320px;
  white-space: pre;
  margin: 0;
}

.report-heading { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 12px; margin-bottom: 20px; }
.report-heading h3 { margin: 0 0 6px; font-size: 16px; font-weight: 600; }
.report-heading span { color: var(--color-text-3); font-size: 12px; overflow-wrap: anywhere; }
.report-stats { display: grid; grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 12px; margin-bottom: 20px; }
.report-stats > div { padding: 16px; border: 1px solid var(--color-border-2); border-radius: 8px; background: var(--color-bg-2); }
.report-stats > div > span { display: block; color: var(--color-text-3); font-size: 12px; margin-bottom: 8px; }
.report-failure-stat { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 8px; }
.report-stats strong { font-size: 24px; font-weight: 600; font-variant-numeric: tabular-nums; }
.report-danger { color: #dc2626; }
.row-notice { margin-bottom: 12px; }
.row-count-mismatch { color: #ff7d00; }
.failure-name { overflow-wrap: anywhere; }
.migration-report-panel :deep(.arco-table-cell) { overflow-wrap: anywhere; }
/* Arco 2.58 falls back to its default icon for null. Keep the icon contract,
   and remove non-actionable buttons from both pointer and keyboard navigation. */
.migration-report-panel :deep(.report-row-no-details .arco-table-expand-btn) { display: none; }
.migration-report-panel :deep(.arco-tabs-tab-active), .migration-report-panel :deep(.arco-tabs-tab:hover) { color: #15803d; }
.migration-report-panel :deep(.arco-tabs-nav-ink) { background: #16a34a; }
@container (max-width: 767px) {
  .report-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .failure-pagination { justify-content: flex-start; overflow-x: auto; }
}
</style>
