<template>
  <section class="partition-preflight" :aria-label="mysqlPreview || oracleGaussPreview ? title : pgXugu ? '虚谷迁移预检与核验' : structurePreview ? '数据迁移结构预检' : '分区迁移预检与核验'">
    <div class="partition-heading">
      <div>
        <h3>{{ title }}</h3>
        <p v-if="nativeViews">仅处理所选视图。目标同名对象会保留，依赖对象需已存在于目标库或包含在所选视图中。</p>
        <p v-else-if="nativeMySQL">按所选范围列出迁移条件、阻止原因和触发器账号。<template v-if="readonly">含数据的任务还会显示已确认提交的行数。</template></p>
        <p v-else-if="mysqlPreview">按所选普通表和分区表列出结构、类型及数据兼容性检查结果。<template v-if="readonly">分区表还会显示分区映射及核验结果。</template></p>
        <p v-else-if="oracleGaussPreview">按所选表列出预检结果和分区计划。</p>
        <p v-else>{{ pgXugu ? '按所选表列出结构、分区及数据兼容性检查结果。' : readonly ? '本次任务保存的分区计划、名称映射及核验结果' : structurePreview ? '只读检查已有目标列和分区结构。' : '开始迁移时自动检查原生分区结构与目标路由是否能够等价保留' }}</p>
      </div>
      <a-space wrap>
        <a-button v-if="result" @click="download">{{ mysqlPreview || pgXugu || structurePreview || oracleGaussPreview ? '导出预检记录' : '导出分区记录' }}</a-button>
      </a-space>
    </div>
    <a-alert v-if="!readonly && (mysqlPreview || oracleGaussPreview)" type="info">本次预检只读取数据。开始迁移时会再次自动预检。迁移和校验期间请暂停源库和目标库的业务写入及结构变更。</a-alert>
    <a-alert v-else-if="!readonly && !structurePreview && !pgXugu" type="info">开始迁移时会自动检查分区兼容性，检查本身不会修改数据库。迁移和校验期间请停止源库与目标库的业务写入及结构变更。</a-alert>
    <a-alert v-if="result?.fatal_error" type="error">{{ result.fatal_error }}<template v-if="!readonly"> 请处理问题后再次点击“开始迁移”。</template></a-alert>
    <a-alert v-else-if="nativeViews && !result?.ready" :type="result?.can_start ? 'warning' : 'error'">
      {{ result?.can_start ? '部分视图未通过预检，其余视图可继续迁移。' : '没有可迁移的视图，请先处理以下问题。' }}
    </a-alert>
    <a-alert v-else-if="result && !result.ready" :type="result.can_start ? 'warning' : 'error'">
      {{ readonly ? '本次执行前存在阻止项，请结合下方各表的执行和核验状态查看。' : result.can_start ? '部分表已被阻止，将跳过受影响表及其依赖对象，其余表继续迁移。请展开明细核对受影响的表。' : '当前任务不能开始，请处理阻止原因后再次点击“开始迁移”。' }}
    </a-alert>
    <template v-if="result">
      <a-alert v-for="issue in viewErrors" :key="issue.object.name" type="error">
        视图 {{ issue.object.name }} · {{ issue.reason }}
        <details v-if="issue.definition"><summary>查看源端定义</summary><pre tabindex="0">{{ issue.definition }}</pre></details>
      </a-alert>
      <a-alert v-for="issue in mysqlGeneralWarnings" :key="issue.reason" type="warning">{{ issue.reason }}</a-alert>
      <div class="partition-summary" aria-live="polite">
        <span v-if="(mysqlPreview || pgXugu || oracleGaussPreview) && result.ready && result.can_start">预检通过</span>
        <span v-else-if="structurePreview && result.ready && result.can_start">结构预检通过</span>
        <span>{{ result.source_type }} → {{ result.target_type }}</span>
        <span v-if="nativeViews">阻止视图 {{ viewErrors.length }}</span>
        <template v-else>
          <span>逻辑表 {{ result.tables?.length ?? 0 }}</span><span>分区表 {{ partitionCount }}</span>
          <span>阻止 {{ blockedCount }}</span><span>核验失败 {{ failedCount }}</span>
        </template>
      </div>
      <a-table v-if="!nativeViews" :data="result.tables" row-key="source_table" :pagination="{ pageSize: 10, showTotal: true }" :scroll="{ x: 850 }" size="small"
        :expandable="{ icon: (_, record) => record.source || record.plan || record.error ? undefined : null }">
        <template #columns>
          <a-table-column title="源逻辑表" data-index="source_table" />
          <a-table-column title="目标表" data-index="target_table" />
          <a-table-column title="源分区方式" :width="160"><template #cell="{ record }">{{ record.source?.method || '普通表' }}<span v-if="record.source?.automatic"> · 自动扩展</span></template></a-table-column>
          <a-table-column title="状态" :width="130"><template #cell="{ record }"><a-tag :color="statusColor(record.status)">{{ statusLabel(record.status) }}</a-tag></template></a-table-column>
          <a-table-column title="说明">
            <template #cell="{ record }">
              <div v-if="record.error">{{ record.error }}</div>
              <template v-if="nativeMySQL">
                <div v-if="record.read_strategy">读取方式 {{ record.read_strategy === 'stream' ? '单次扫描' : record.read_strategy === 'offset' ? '分页读取（OFFSET）' : record.read_strategy }}</div>
                <div v-if="record.append_baseline != null">追加前 {{ record.append_baseline }} 行</div>
                <div v-if="readonly && (record.read_strategy || record.committed_rows != null)">已确认提交 {{ record.committed_rows ?? 0 }} 行</div>
                <div v-for="definer in record.trigger_definers" :key="definer">触发器 DEFINER {{ definer }}</div>
              </template>
              <div v-for="(issue, index) in warningsByTable.get(record.source_table)" :key="index" class="partition-warning">
                <div>{{ issue.reason }}</div>
                <div v-if="issue.suggestion" class="partition-suggestion">{{ issue.suggestion }}</div>
                <details v-if="mysqlPreview && issue.definition"><summary>查看源端定义</summary><pre tabindex="0">{{ issue.definition }}</pre></details>
              </div>
              <template v-if="!record.error && !warningsByTable.has(record.source_table)">{{ record.plan ? '已生成原生分区计划' : '按普通表流程执行' }}</template>
            </template>
          </a-table-column>
        </template>
        <template #expand-row="{ record }">
          <div class="partition-detail">
            <a-alert v-if="record.error" type="error">{{ record.error }}</a-alert>
            <template v-if="record.plan">
              <p>{{ ruleLabel(record.plan.rule) }}。结构和分区名称映射随任务保存；目标使用默认物理存储设置。</p>
              <p v-if="record.plan.interval_materialization">迁移器还将恢复 {{ record.plan.interval_materialization.seeds.length }} 个现有自动叶分区（包括空叶），并保留后续自动扩展规则。下方显示可直接执行的建表 SQL；完整恢复计划保存在导出的分区记录中。</p>
              <a-table :data="mappingRows(record)" :pagination="{ pageSize: 10 }" size="small" :scroll="{ x: 760 }">
                <template #columns>
                  <a-table-column title="源叶分区" data-index="source" />
                  <a-table-column title="目标叶分区 / 原生序号" data-index="target" />
                  <a-table-column title="源行数" data-index="sourceRows" :width="110" />
                  <a-table-column title="目标原有行数" data-index="baselineRows" :width="130" />
                  <a-table-column title="目标新增行数" data-index="addedRows" :width="130" />
                </template>
              </a-table>
              <details><summary>查看目标建表 SQL</summary><pre tabindex="0">{{ plannedSQL(record) }}</pre></details>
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
import { computed } from 'vue'
import { isPostgresDatabase } from '@/utils/connectionDatabase'
import type { CompatibilityIssue, PartitionPreflight, PartitionTableResult } from '@/api/migration'

const props = defineProps<{ result?: PartitionPreflight | null; readonly?: boolean; structurePreview?: boolean }>()
const pgXugu = computed(() => props.result?.target_type === 'xugu' && isPostgresDatabase(props.result.source_type))
const nativeMySQL = computed(() => props.result?.source_type === 'mysql' && props.result.target_type === 'mysql')
const nativeViews = computed(() => nativeMySQL.value && !props.result?.tables?.length && !props.result?.fatal_error)
const viewErrors = computed(() => nativeViews.value ? props.result?.issues?.filter(issue => issue.severity === 'error' && issue.object.kind === 'view') ?? [] : [])
const mysqlPreview = computed(() => nativeMySQL.value || props.result?.source_type === 'sqlserver' && props.result.target_type === 'mysql')
const oracleGaussPreview = computed(() => !props.readonly && props.result?.source_type === 'oracle' && props.result.target_type === 'gaussdb')
const title = computed(() => {
  if (oracleGaussPreview.value) return 'Oracle → GaussDB 迁移预检'
  if (nativeMySQL.value) return props.readonly ? 'MySQL → MySQL 迁移预检与核验记录' : 'MySQL → MySQL 迁移预检'
  if (mysqlPreview.value) return props.readonly ? 'SQL Server → MySQL 迁移预检与核验记录' : 'SQL Server → MySQL 迁移预检'
  if (pgXugu.value) return props.readonly ? '虚谷迁移预检与核验记录' : '虚谷迁移预检'
  return props.readonly ? '分区迁移记录' : props.structurePreview ? '数据迁移结构预检' : '分区兼容性检查结果'
})
const mysqlGeneralWarnings = computed(() => mysqlPreview.value
  ? props.result?.issues?.filter(issue => issue.severity === 'warning' && issue.object.kind !== 'table')
  : [])
const partitionCount = computed(() => props.result?.tables?.filter(table => table.source).length ?? 0)
const blockedCount = computed(() => props.result?.tables?.filter(table => table.status === 'blocked').length ?? 0)
const failedCount = computed(() => props.result?.tables?.filter(table => table.status === 'failed' || table.status === 'incomplete').length ?? 0)
const warningsByTable = computed(() => {
  const warnings = new Map<string, CompatibilityIssue[]>()
  for (const issue of props.result?.issues ?? []) {
    if (issue.severity !== 'warning' || issue.object.kind !== 'table') continue
    const table = issue.object.name
    const tableWarnings = warnings.get(table) ?? []
    tableWarnings.push(issue)
    warnings.set(table, tableWarnings)
  }
  return warnings
})
function statusLabel(status: string) {
  return ({ ordinary: '普通表', ready: '可迁移', blocked: '已阻止', succeeded: '核验通过', failed: '核验失败', incomplete: '未完成' } as Record<string, string>)[status] ?? status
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
      addedRows: targetRows === undefined ? '—' : targetRows - baselineRows,
    }
  })
}
function plannedSQL(table: PartitionTableResult) {
  return table.plan?.statements
    .filter(statement => !table.plan?.interval_materialization || !statement.SQL.includes('/* DBGOLD_INTERVAL_MATERIALIZE '))
    .map(statement => statement.SQL).join(';\n') ?? ''
}
function download() {
  const url = URL.createObjectURL(new Blob([JSON.stringify(props.result, null, 2)], { type: 'application/json;charset=utf-8' }))
  const link = document.createElement('a')
  link.href = url
  link.download = nativeMySQL.value ? 'mysql-mysql-preflight.json' : mysqlPreview.value ? 'sqlserver-mysql-preflight.json' : oracleGaussPreview.value ? 'oracle-gaussdb-preflight.json' : pgXugu.value ? 'pg-xugu-preflight.json' : props.structurePreview ? 'structure-preflight.json' : 'partition-migration.json'
  link.click()
  URL.revokeObjectURL(url)
}
</script>

<style scoped>
.partition-preflight { margin: 20px 0; padding: 20px; border: 1px solid var(--color-border-2); border-radius: 8px; background: var(--color-bg-1); min-width: 0; }
.partition-heading { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 12px; margin-bottom: 14px; }
.partition-heading h3 { margin: 0 0 6px; font-size: 16px; }.partition-heading p { margin: 0; color: var(--color-text-3); font-size: 13px; }
.partition-preflight :deep(.arco-alert) { margin-bottom: 12px; }.partition-summary { display: flex; flex-wrap: wrap; gap: 8px 20px; padding: 12px 0; color: var(--color-text-2); font-size: 13px; }
.partition-detail { padding: 12px; min-width: 0; }.partition-detail p { color: var(--color-text-2); font-size: 13px; }.partition-detail details { margin-top: 14px; }summary { cursor: pointer; color: var(--color-text-2); }
.partition-warning + .partition-warning { margin-top: 8px; }
.partition-suggestion { color: var(--color-text-2); font-size: 12px; }
pre { max-height: 360px; padding: 12px; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; background: var(--color-fill-1); font: 12px/1.7 monospace; }
.partition-preflight :deep(.arco-table-cell) { overflow-wrap: anywhere; }
</style>
