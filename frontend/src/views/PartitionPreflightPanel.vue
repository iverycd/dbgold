<template>
  <section v-if="!summary || summary.visible" class="partition-preflight" :class="{ 'partition-compact': summary }"
    :aria-label="summary || mysqlPreview || oraclePGPreview ? title : pgXugu ? '虚谷迁移预检与核验' : structurePreview ? '数据迁移结构预检' : '分区迁移预检与核验'">
    <div class="partition-heading">
      <button v-if="summary" type="button" class="partition-toggle" :aria-expanded="expanded" @click="expanded = !expanded">
        <strong>{{ title }}</strong>
        <span v-if="summary.partitionCount">分区表 {{ summary.partitionCount }}</span>
        <span v-if="summary.errorCount" class="partition-error">异常表 {{ summary.errorCount }}</span>
        <span v-else-if="summary.hasErrors" class="partition-error">预检异常</span>
        <span v-if="summary.incompleteCount" class="partition-warning">数据不完整 {{ summary.incompleteCount }} 张表</span>
        <span v-if="summary.warningCount" class="partition-warning">告警 {{ summary.warningCount }}</span>
        <span class="partition-action">{{ expanded ? '收起明细' : '展开明细' }}</span>
      </button>
      <div v-else>
        <h3>{{ title }}</h3>
        <p v-if="nativeViews">仅处理所选视图。目标同名对象会保留，依赖对象需已存在于目标库或包含在所选视图中。</p>
        <p v-else-if="gbase8a">按所选范围检查表结构、分区、分布方式和对象依赖。请核对无法等价转换的约束及自增列告警。</p>
        <p v-else-if="nativeMySQL">按所选范围列出迁移条件、阻止原因和触发器账号。<template v-if="readonly">含数据的任务还会显示已确认提交的行数。</template></p>
        <p v-else-if="mysqlPreview">按所选普通表和分区表列出结构、类型及数据兼容性检查结果。<template v-if="readonly">分区表还会显示分区映射及核验结果。</template></p>
        <p v-else-if="oraclePGPreview">按所选表列出预检结果和分区计划。</p>
        <p v-else>{{ pgXugu ? '按所选表列出结构、分区及数据兼容性检查结果。' : readonly ? '本次任务保存的分区计划、名称映射及核验结果' : structurePreview ? '只读检查已有目标列和分区结构。' : '开始迁移时自动检查原生分区结构与目标路由是否能够等价保留' }}</p>
      </div>
      <a-space v-if="expanded || grouped?.skippedRows" wrap>
        <template v-if="readonly && grouped?.skippedRows">
          <span class="partition-warning">整数越界，已跳过 {{ grouped.skippedRows }} 行</span>
          <a-button v-if="jobID" :loading="downloading" @click="downloadSkipped">
            {{ grouped.skipDetailsIncomplete ? '下载已保存明细' : '下载越界行明细' }}（NDJSON）
          </a-button>
        </template>
        <a-button v-if="expanded && result" @click="download">{{ mysqlPreview || pgXugu || structurePreview || oraclePGPreview ? '导出预检记录' : '导出分区记录' }}</a-button>
      </a-space>
    </div>
    <a-alert v-if="readonly && grouped?.skipDetailsIncomplete" type="warning">{{ incompleteSkipNotice }}</a-alert>
    <a-alert v-if="!readonly && (mysqlPreview || oraclePGPreview)" type="info">本次预检只读取数据。开始迁移时会再次自动预检。迁移和校验期间请暂停源库和目标库的业务写入及结构变更。</a-alert>
    <a-alert v-else-if="!readonly && !structurePreview && !pgXugu" type="info">开始迁移时会自动检查分区兼容性，检查本身不会修改数据库。迁移和校验期间请停止源库与目标库的业务写入及结构变更。</a-alert>
    <template v-if="result && expanded">
      <a-alert v-if="result.fatal_error" type="error">
        <div class="partition-messages" tabindex="0">{{ result.fatal_error }}</div>
        <template v-if="!readonly">请处理问题后再次点击“开始迁移”。</template>
      </a-alert>
      <a-alert v-else-if="summary?.preflightFailed" :type="result.can_start ? 'warning' : 'error'">
        {{ result.can_start ? '部分对象未通过预检，其余对象可继续迁移。' : '预检未通过，请查看任务日志和错误明细。' }}
      </a-alert>
      <a-alert v-else-if="!summary && nativeViews && !result.ready" :type="result.can_start ? 'warning' : 'error'">
        {{ result.can_start ? '部分视图未通过预检，其余视图可继续迁移。' : '没有可迁移的视图，请先处理以下问题。' }}
      </a-alert>
      <a-alert v-else-if="!summary && routinePreview && !result.ready" :type="result.can_start ? 'warning' : 'error'">
        {{ result.can_start ? '部分例程未通过预检，其余例程可继续迁移。' : '没有可迁移的例程，请先处理以下问题。' }}
      </a-alert>
      <a-alert v-else-if="!summary && !result.ready" :type="result.can_start ? 'warning' : 'error'">
        {{ readonly ? '本次执行前存在阻止项，请结合下方各表的执行和核验状态查看。' : result.can_start ? '部分表已被阻止，将跳过受影响表及其依赖对象，其余表继续迁移。请展开明细核对受影响的表。' : '当前任务不能开始，请处理阻止原因后再次点击“开始迁移”。' }}
      </a-alert>
      <details v-if="alerts.length" class="partition-alerts" :open="alerts.length <= 3">
        <summary>
          其他检查问题 {{ alerts.length }} 项
          <span v-if="alertErrors" class="partition-error">阻止 {{ alertErrors }}</span>
          <span v-if="alerts.length > alertErrors" class="partition-warning">告警 {{ alerts.length - alertErrors }}</span>
          <span v-if="alerts.length > 3" class="partition-preview">{{ issueLabel(alerts[0]) }}</span>
        </summary>
        <div class="partition-messages" tabindex="0" aria-label="检查问题明细">
          <a-alert v-for="(issue, index) in alerts" :key="index" :type="issue.severity">
            {{ issueLabel(issue) }}
            <div v-if="issue.suggestion" class="partition-suggestion">{{ issue.suggestion }}</div>
            <details v-if="issue.definition?.trim()">
              <summary>查看源端定义</summary>
              <SqlCopyButton :text="issue.definition" label="复制源端定义" />
              <pre tabindex="0">{{ issue.definition }}</pre>
            </details>
          </a-alert>
        </div>
      </details>
      <div v-if="!summary" class="partition-summary" aria-live="polite">
        <span v-if="(mysqlPreview || pgXugu || oraclePGPreview) && result.ready && result.can_start">预检通过</span>
        <span v-else-if="structurePreview && result.ready && result.can_start">结构预检通过</span>
        <span>{{ result.source_type }} → {{ result.target_type }}</span>
        <span v-if="nativeViews">阻止视图 {{ viewErrors.length }}</span>
        <span v-else-if="routinePreview">阻止例程 {{ alertErrors }}</span>
        <template v-else>
          <span>逻辑表 {{ result.tables?.length ?? 0 }}</span><span>分区表 {{ partitionCount }}</span>
          <span>阻止 {{ blockedCount }}</span><span>核验失败 {{ failedCount }}</span>
          <span v-if="grouped?.incompleteCount" class="partition-warning">数据不完整 {{ grouped.incompleteCount }} 张表</span>
        </template>
      </div>
      <a-table v-if="summary ? summary.tables.length : !nativeViews && !routinePreview" :data="summary || grouped?.skippedRows ? grouped?.tables : result.tables" row-key="source_table" :pagination="{ pageSize: 10, simple: true, hideOnSinglePage: true }" :scroll="{ x: 850, maxHeight: 'min(480px, 50vh)' }" size="small"
        :row-class="record => summary && !record.source && !record.plan ? 'partition-no-details' : ''"
        :expandable="{ icon: (_, record) => record.source || record.plan || record.error ? undefined : null }">
        <template #columns>
          <a-table-column title="源逻辑表" data-index="source_table" />
          <a-table-column title="目标表" data-index="target_table" />
          <a-table-column title="源分区方式" :width="160"><template #cell="{ record }">{{ partitionMethod(record) }}<span v-if="record.source?.automatic"> · 自动扩展</span></template></a-table-column>
          <a-table-column title="状态" :width="130"><template #cell="{ record }"><a-tag :color="statusColor(record.status)">{{ partitionStatusLabel(record) }}</a-tag></template></a-table-column>
          <a-table-column title="说明">
            <template #cell="{ record }">
              <div v-if="record.error" :class="{ 'partition-error': summary }">{{ record.error }}</div>
              <div v-else-if="summary && record.source?.unsupported" class="partition-error">{{ record.source.unsupported }}</div>
              <template v-if="nativeMySQL || gbase8a">
                <div v-if="record.read_strategy">读取方式 {{ record.read_strategy === 'stream' ? '单次扫描' : record.read_strategy === 'offset' ? '分页读取（OFFSET）' : record.read_strategy }}</div>
                <div v-if="record.append_baseline != null">追加前 {{ record.append_baseline }} 行</div>
                <div v-if="readonly && (record.read_strategy || record.committed_rows != null)">已确认提交 {{ record.committed_rows ?? 0 }} 行</div>
                <template v-if="readonly && record.skipped_rows">
                  <div class="partition-warning">整数越界，已跳过 {{ record.skipped_rows }} 行{{ record.skip_details_incomplete ? '（明细未完整保存）' : '' }}</div>
                  <details v-if="record.skipped_samples?.length">
                    <summary>查看越界示例（{{ record.skipped_samples.length }}）</summary>
                    <div v-for="(sample, index) in record.skipped_samples" :key="index">{{ skippedRowSample(sample) }}</div>
                  </details>
                </template>
                <details v-if="record.trigger_definers?.length" :open="record.trigger_definers.length <= 3">
                  <summary>触发器账号 {{ record.trigger_definers.length }} 个</summary>
                  <div class="partition-messages" tabindex="0">
                    <div v-for="definer in record.trigger_definers" :key="definer">触发器 DEFINER {{ definer }}</div>
                  </div>
                </details>
              </template>
              <div v-if="issuesByTable.has(record.source_table)" class="partition-messages" tabindex="0">
                <strong v-if="(issuesByTable.get(record.source_table)?.length ?? 0) > 1">检查问题 {{ issuesByTable.get(record.source_table)?.length }} 项</strong>
                <div v-for="(issue, index) in issuesByTable.get(record.source_table)" :key="index" :class="issue.severity === 'error' ? 'partition-error' : 'partition-warning'">
                  <div v-if="issue.reason !== record.error">{{ issue.reason }}</div>
                  <div v-if="issue.suggestion" class="partition-suggestion">{{ issue.suggestion }}</div>
                  <details v-if="issue.definition?.trim()">
                    <summary>查看源端定义</summary>
                    <SqlCopyButton :text="issue.definition" label="复制源端定义" />
                    <pre tabindex="0">{{ issue.definition }}</pre>
                  </details>
                </div>
              </div>
              <template v-if="!record.error && !issuesByTable.has(record.source_table)">{{ tableNote(record) }}</template>
            </template>
          </a-table-column>
        </template>
        <template #expand-row="{ record }">
          <div class="partition-detail">
            <a-alert v-if="record.error" type="error">{{ record.error }}</a-alert>
            <template v-if="record.plan">
              <p>{{ ruleLabel(record.plan.rule) }}。结构和分区名称映射随任务保存；目标使用默认物理存储设置。</p>
              <p v-if="record.plan.interval_materialization">迁移器还将恢复 {{ record.plan.interval_materialization.seeds.length }} 个现有自动叶分区（包括空叶），并保留后续自动扩展规则。下方显示可直接执行的建表 SQL；完整恢复计划保存在导出的分区记录中。</p>
              <a-table :data="mappingRows(record)" :pagination="{ pageSize: 10, simple: true, hideOnSinglePage: true }" size="small" :scroll="{ x: 760, maxHeight: 'min(300px, 38vh)' }">
                <template #columns>
                  <a-table-column title="源叶分区" data-index="source" />
                  <a-table-column title="目标叶分区 / 原生序号" data-index="target" />
                  <a-table-column title="源行数" data-index="sourceRows" :width="110" />
                  <a-table-column v-if="record.skipped_rows" title="越界跳过行数" data-index="skippedRows" :width="130" />
                  <a-table-column title="目标原有行数" data-index="baselineRows" :width="130" />
                  <a-table-column title="目标新增行数" data-index="addedRows" :width="130" />
                </template>
              </a-table>
              <details>
                <summary>查看目标建表 SQL</summary>
                <SqlCopyButton :text="plannedSQL(record)" label="复制建表 SQL" />
                <pre tabindex="0">{{ plannedSQL(record) }}</pre>
              </details>
              <details><summary>查看目标分区结构</summary><pre tabindex="0">{{ JSON.stringify(record.plan.target, null, 2) }}</pre></details>
            </template>
            <details v-if="record.source"><summary>查看源分区结构与边界</summary><pre tabindex="0">{{ JSON.stringify(record.source, null, 2) }}</pre></details>
          </div>
        </template>
      </a-table>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import SqlCopyButton from '@/components/SqlCopyButton.vue'
import { isOracleToPostgresFamily, isPostgresDatabase } from '@/utils/connectionDatabase'
import { getDbTypeLabel } from '@/utils/dbType'
import { hasPartitions, isPartitionFailure, summarizePartitionReport } from '@/utils/partitionReport'
import { incompleteSkipNotice, partitionStatusLabel, skippedRowSample } from '@/utils/migrationReport'
import { downloadMigrationSkippedRows, type CompatibilityIssue, type PartitionPreflight, type PartitionTableResult } from '@/api/migration'

const props = defineProps<{ result?: PartitionPreflight | null; readonly?: boolean; structurePreview?: boolean; compact?: boolean; jobID?: string }>()
const grouped = computed(() => props.result ? summarizePartitionReport(props.result) : null)
const summary = computed(() => props.compact && props.readonly ? grouped.value : null)
const expanded = ref(true)
watch(summary, value => { expanded.value = !value || value.hasErrors || !!value.skippedRows }, { immediate: true })
const pgXugu = computed(() => props.result?.target_type === 'xugu' && isPostgresDatabase(props.result.source_type))
const nativeMySQL = computed(() => props.result?.source_type === 'mysql' && props.result.target_type === 'mysql')
const gbase8a = computed(() => props.result?.target_type === 'gbase8a')
const routinePreview = computed(() => gbase8a.value && !props.result?.tables?.length &&
  props.result?.issues?.some(issue => issue.object.kind === 'function' || issue.object.kind === 'procedure'))
const nativeViews = computed(() => !props.result?.tables?.length && !props.result?.fatal_error &&
  (nativeMySQL.value || gbase8a.value && props.result?.issues?.some(issue => issue.object.kind === 'view')))
const viewErrors = computed(() => nativeViews.value ? props.result?.issues?.filter(issue => issue.severity === 'error' && issue.object.kind === 'view') ?? [] : [])
const mysqlPreview = computed(() => nativeMySQL.value || gbase8a.value || props.result?.source_type === 'sqlserver' && props.result.target_type === 'mysql')
const oraclePGPreview = computed(() => isOracleToPostgresFamily(props.result?.source_type, props.result?.target_type))
const title = computed(() => {
  if (gbase8a.value && props.result) return `${getDbTypeLabel(props.result.source_type)} → GBase 8a 迁移预检${props.readonly ? '与核验记录' : ''}`
  if (summary.value) return summary.value.partitionCount ? '分区迁移记录' : '迁移预检与核验记录'
  if (oraclePGPreview.value && props.result) return `Oracle → ${getDbTypeLabel(props.result.target_type)} 迁移预检${props.readonly ? '与核验记录' : ''}`
  if (nativeMySQL.value) return props.readonly ? 'MySQL → MySQL 迁移预检与核验记录' : 'MySQL → MySQL 迁移预检'
  if (mysqlPreview.value) return props.readonly ? 'SQL Server → MySQL 迁移预检与核验记录' : 'SQL Server → MySQL 迁移预检'
  if (pgXugu.value) return props.readonly ? '虚谷迁移预检与核验记录' : '虚谷迁移预检'
  return props.readonly ? '分区迁移记录' : props.structurePreview ? '数据迁移结构预检' : '分区兼容性检查结果'
})
const alerts = computed(() => [...(grouped.value?.alerts ?? [])].sort((a, b) => Number(b.severity === 'error') - Number(a.severity === 'error')))
const alertErrors = computed(() => alerts.value.filter(issue => issue.severity === 'error').length)
const partitionCount = computed(() => props.result?.tables?.filter(table => table.source).length ?? 0)
const blockedCount = computed(() => props.result?.tables?.filter(table => table.status === 'blocked').length ?? 0)
const failedCount = computed(() => props.result?.tables?.filter(table => table.status === 'failed' || table.status === 'incomplete' && !table.skipped_rows).length ?? 0)
const issuesByTable = computed(() => grouped.value?.tableIssues ?? new Map<string, CompatibilityIssue[]>())
function issueLabel({ object, reason }: CompatibilityIssue) {
  if (!object?.name) return reason
  const labels: Record<string, string> = { view: '视图 ', function: '函数 ', procedure: '存储过程 ' }
  return `${labels[object.kind] ?? ''}${object.name} · ${reason}`
}
function partitionMethod(row: PartitionTableResult) {
  if (summary.value && hasPartitions(row)) return row.source?.method || row.plan?.source?.method || '分区方式未记录'
  return row.source?.method || '普通表'
}
function tableNote(row: PartitionTableResult) {
  if (row.skipped_rows) return ''
  if (summary.value) {
    if (row.source?.unsupported) return ''
    if (isPartitionFailure(row.status)) return '未记录具体原因，请查看任务日志'
    if (!row.plan && hasPartitions(row)) return '未记录分区计划'
  }
  return row.plan ? '已生成原生分区计划' : '按普通表流程执行'
}
function statusColor(status: string) {
  return ({ ordinary: 'gray', ready: 'green', blocked: 'red', succeeded: 'green', failed: 'red', incomplete: 'orange' } as Record<string, string>)[status] ?? 'gray'
}
function ruleLabel(rule: string) {
  return ({ 'native-declarative-partitions': '使用目标原生声明式分区', 'native-inline-partitions': '使用目标原生建表分区语法', 'native-range-ordinal-map': '使用目标原生 RANGE 分区，按序号保存源名称映射' } as Record<string, string>)[rule] ?? '使用目标原生分区'
}
function nativeCount(rows: Record<string, number> | undefined, schema: string | undefined, name: string, ordinal?: number) {
  if (!rows) return undefined
  const keys = [schema ? `${schema}.${name}` : name, name, ...(ordinal ? [String(ordinal)] : [])]
  for (const key of keys) if (Object.prototype.hasOwnProperty.call(rows, key)) return rows[key]
  return undefined
}
function mappingRows(table: PartitionTableResult) {
  return (table.plan?.mapping ?? []).map(mapping => {
    const sourceRows = nativeCount(table.source_rows, mapping.source_schema, mapping.source_name)
    const targetRows = nativeCount(table.target_rows, mapping.target_schema, mapping.target_name, mapping.target_ordinal)
    const baselineRows = nativeCount(table.baseline, mapping.target_schema, mapping.target_name, mapping.target_ordinal) ?? 0
    return {
      source: mapping.source_schema ? `${mapping.source_schema}.${mapping.source_name}` : mapping.source_name,
      target: mapping.target_ordinal ? `原生分区 ${mapping.target_ordinal}` : mapping.target_schema ? `${mapping.target_schema}.${mapping.target_name}` : mapping.target_name,
      sourceRows: sourceRows ?? '—', baselineRows: table.target_rows || table.baseline ? baselineRows : '—',
      skippedRows: nativeCount(table.skipped_by_partition, mapping.source_schema, mapping.source_name) ?? 0,
      addedRows: targetRows === undefined ? '—' : targetRows - baselineRows,
    }
  })
}
function plannedSQL(table: PartitionTableResult) {
  return table.plan?.statements
    ?.filter(statement => statement.SQL?.trim() && (!table.plan?.interval_materialization || !statement.SQL.includes('/* DBGOLD_INTERVAL_MATERIALIZE ')))
    .map(statement => statement.SQL).join(';\n') ?? ''
}
const downloading = ref(false)
async function downloadSkipped() {
  if (!props.jobID || downloading.value) return
  downloading.value = true
  try {
    await downloadMigrationSkippedRows(props.jobID)
  } catch (error) {
    Message.error(error instanceof Error ? error.message : '下载越界行明细失败')
  } finally {
    downloading.value = false
  }
}
function download() {
  const url = URL.createObjectURL(new Blob([JSON.stringify(props.result, null, 2)], { type: 'application/json;charset=utf-8' }))
  const link = document.createElement('a')
  link.href = url
  link.download = gbase8a.value ? `${props.result?.source_type}-gbase8a-preflight.json` : nativeMySQL.value ? 'mysql-mysql-preflight.json' : mysqlPreview.value ? 'sqlserver-mysql-preflight.json' : oraclePGPreview.value ? `oracle-${props.result?.target_type}-preflight.json` : pgXugu.value ? 'pg-xugu-preflight.json' : props.structurePreview ? 'structure-preflight.json' : 'partition-migration.json'
  link.click()
  URL.revokeObjectURL(url)
}
</script>

<style scoped>
.partition-preflight { margin: 20px 0; padding: 20px; border: 1px solid var(--color-border-2); border-radius: 8px; background: var(--color-bg-1); min-width: 0; overflow-wrap: anywhere; }
.partition-heading { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 12px; margin-bottom: 14px; }
.partition-compact { padding: 0 16px; }
.partition-compact .partition-heading { margin: 0; }
.partition-toggle { display: flex; align-items: center; flex: 1; flex-wrap: wrap; gap: 6px 16px; padding: 14px 0; border: none; background: none; font: inherit; color: var(--color-text-2); cursor: pointer; }
.partition-toggle strong { color: var(--color-text-1); }
.partition-action { margin-left: auto; color: rgb(var(--primary-6)); }
.partition-toggle:hover .partition-action { text-decoration: underline; }
.partition-warning { color: #b45309; }
.partition-error { color: var(--destructive); }
.partition-alerts { margin: 12px 0; }
.partition-alerts > summary { font-weight: 500; margin-bottom: 8px; }
.partition-alerts > summary span { margin-left: 8px; }
.partition-preview { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; font-weight: 400; }
.partition-alerts[open] .partition-preview { display: none; }
.partition-messages { max-height: min(240px, 32vh); overflow: auto; }
.partition-preflight :deep(.arco-alert-body) { min-width: 0; }
.partition-compact :deep(.partition-no-details .arco-table-expand-btn) { display: none; }
.partition-compact :deep(.arco-table) { margin-bottom: 12px; }
.partition-heading h3 { margin: 0 0 6px; font-size: 16px; }.partition-heading p { margin: 0; color: var(--color-text-3); font-size: 13px; }
.partition-preflight :deep(.arco-alert) { margin-bottom: 12px; }.partition-summary { display: flex; flex-wrap: wrap; gap: 8px 20px; padding: 12px 0; color: var(--color-text-2); font-size: 13px; }
.partition-detail { padding: 12px; min-width: 0; }.partition-detail p { color: var(--color-text-2); font-size: 13px; }.partition-detail details { margin-top: 14px; }summary { cursor: pointer; color: var(--color-text-2); }
.partition-warning + .partition-warning { margin-top: 8px; }
.partition-suggestion { color: var(--color-text-2); font-size: 12px; }
pre { margin: 4px 0 0; max-height: min(360px, 40vh); padding: 12px; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; background: var(--color-fill-1); font: 12px/1.7 monospace; }
.partition-preflight :deep(.arco-table-cell) { overflow-wrap: anywhere; }
</style>
