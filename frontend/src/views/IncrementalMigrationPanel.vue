<template>
  <a-form :model="form" layout="vertical" class="incremental-panel">
    <MigrationConfigSummary
      v-if="submittedJob"
      v-model:expanded="expanded"
      source-type="mysql"
      :target-type="submittedJob.targetType"
      :source="submittedJob.source"
      :target="submittedJob.target"
      :source-detail="submittedJob.sourceDetail"
      :target-detail="submittedJob.targetDetail"
      :scope="submittedJob.scope"
      :scope-detail="submittedJob.scopeDetail"
      :content="submittedJob.content"
    >
      <router-link class="incremental-job-link" :to="`/history/incremental/${encodeURIComponent(submittedJob.id)}`">查看增量任务</router-link>
    </MigrationConfigSummary>

    <div v-show="expanded" class="migration-connections migration-connections-compact">
      <div class="migration-connection-side"><a-card class="conn-card">
        <div class="conn-card-header">
          <span class="connection-heading"><icon-storage aria-hidden="true" />源库</span>
          <MigrationDbTypeTag :db-type="selectedSrc?.db_type" />
        </div>
        <div class="migration-connection-selectors">
          <a-select v-model="srcEnvFilter" placeholder="按环境筛选" aria-label="源库环境" allow-clear>
            <template #prefix><span class="migration-select-label">环境</span></template>
            <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
          </a-select>
          <a-select v-model="form.src_conn_id" placeholder="选择源库连接" aria-label="源连接" allow-search>
            <template #prefix><span class="migration-select-label">连接</span></template>
            <a-option v-for="c in mysqlConnections" :key="c.id" :value="c.id" :label="c.name">
              {{ c.name }} · {{ c.host }}:{{ c.port }}
            </a-option>
          </a-select>
        </div>
        <div v-if="selectedSrc" class="conn-meta">
          <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ selectedSrc.host }}:{{ selectedSrc.port }}</span>
          <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ selectedSrc.username }}</span>
        </div>
        <DatabaseNameEditor :connection="selectedSrc" />
      </a-card></div>
      <div class="migration-connection-arrow"><icon-arrow-right /></div>
      <div class="migration-connection-side"><a-card class="conn-card">
        <div class="conn-card-header">
          <span class="connection-heading connection-heading-target"><icon-storage aria-hidden="true" />目标库</span>
          <MigrationDbTypeTag :db-type="selectedDst?.db_type" />
        </div>
        <div class="migration-connection-selectors">
          <a-select v-model="dstEnvFilter" placeholder="按环境筛选" aria-label="目标库环境" allow-clear>
            <template #prefix><span class="migration-select-label">环境</span></template>
            <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
          </a-select>
          <a-select v-model="form.dst_conn_id" placeholder="选择目标库连接" aria-label="目标连接" allow-search>
            <template #prefix><span class="migration-select-label">连接</span></template>
            <a-option v-for="c in targetConnections" :key="c.id" :value="c.id" :label="c.name">
              {{ c.name }} · {{ c.host }}:{{ c.port }}
            </a-option>
          </a-select>
        </div>
        <div v-if="selectedDst" class="conn-meta">
          <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ selectedDst.host }}:{{ selectedDst.port }}</span>
          <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ selectedDst.username }}</span>
        </div>
        <DatabaseNameEditor :connection="selectedDst" />
        <div class="migration-schema-field migration-schema-control">
          <a-select v-model="form.target_schema" class="migration-schema-select" placeholder="选择目标 Schema" aria-label="目标 Schema" allow-search>
            <template #prefix><span class="migration-select-label">目标 Schema</span></template>
            <a-option v-for="s in schemas" :key="s" :value="s">{{ s }}</a-option>
          </a-select>
          <SchemaRefreshButton
            v-if="selectedDst"
            side="target"
            :loading="!!schemaLoad"
            :disabled="schemaRefreshDisabled"
            @refresh="loadSchemas('refresh')"
          />
        </div>
      </a-card></div>
    </div>

    <section v-show="expanded" class="migration-surface migration-settings">
      <div class="migration-section-heading"><h3>同步设置</h3></div>
      <div class="incremental-options">
        <a-form-item label="启动方式">
          <a-radio-group v-model="form.start_mode">
            <a-radio value="full_then_cdc">全量快照后持续同步</a-radio>
            <a-radio value="incremental_only">从指定位点开始</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item v-if="form.start_mode === 'full_then_cdc'" label="全量失败处理">
          <a-radio-group v-model="form.bootstrap_failure_policy">
            <a-radio value="review_and_exclude">暂停审阅，确认排除后继续</a-radio>
            <a-radio value="fail_all">任意关键表失败则终止</a-radio>
          </a-radio-group>
          <template v-if="form.bootstrap_failure_policy === 'review_and_exclude'" #extra>明确确认排除失败表后，成功表才会开始增量同步。</template>
        </a-form-item>
        <a-form-item v-else label="位点类型">
          <a-radio-group v-model="form.position_mode">
            <a-radio value="gtid">GTID</a-radio>
            <a-radio value="file">文件</a-radio>
          </a-radio-group>
        </a-form-item>
      </div>
      <div v-if="form.start_mode === 'incremental_only'" class="incremental-position">
        <a-form-item v-if="form.position_mode === 'gtid'" label="GTID Set"><a-input v-model="form.start_gtid" placeholder="uuid:1-100" /></a-form-item>
        <template v-else>
          <a-form-item label="Binlog 文件"><a-input v-model="form.start_file" placeholder="mysql-bin.000001" /></a-form-item>
          <a-form-item label="位置"><a-input-number v-model="form.start_position" :min="4" style="width: 100%" /></a-form-item>
        </template>
      </div>
      <div class="incremental-scope">
        <a-form-item label="表范围">
          <a-select v-model="form.migrate_mode">
            <a-option value="all">全部表</a-option>
            <a-option value="include">仅包含</a-option>
            <a-option value="exclude">排除</a-option>
          </a-select>
        </a-form-item>
        <a-form-item label="表过滤"><a-input v-model="form.table_filter" :disabled="form.migrate_mode === 'all'" placeholder="逗号分隔，支持 *" /></a-form-item>
        <a-form-item label="名称">
          <a-tag v-if="isDamengTarget">固定转大写</a-tag>
          <a-checkbox v-else v-model="form.lower_case_names">转小写</a-checkbox>
          <template v-if="isDamengTarget" #extra>达梦 Schema、表名和列名统一使用大写。</template>
        </a-form-item>
      </div>
      <div v-if="form.excluded_tables?.length" class="incremental-exclusions">
        已选择排除 {{ form.excluded_tables.length }} 张缺失表
        <a-button type="text" size="small" :disabled="!ready || checking || starting" @click="retryAfterRepair">恢复全部并重新预检</a-button>
      </div>
      <a-alert type="warning">
        <template v-if="form.start_mode === 'full_then_cdc'">
          <strong>首次初始化将删除并重建所选目标表。</strong>建立快照时会短暂获取全局读锁，记录起始位点和表结构。快照结束前，请勿变更所选表的结构。
          全量完成后，系统会立即将检查点写入目标库。恢复时从检查点继续，不会再次删表。全量未完成的中断任务禁止直接恢复。
        </template>
        <template v-else>从历史位点开始会核验事务边界和源表结构变更。请提前创建目标表。</template>
        请保留所需的 binlog，保留时长应覆盖全量耗时、追赶耗时和安全余量。
        遇到压缩事务、显式 XA 或同步范围内的部分行镜像时，任务会停止并保留检查点。修改配置只对随后生成的 binlog 生效。
      </a-alert>
    </section>

    <section v-if="preflightResult" class="migration-surface incremental-preflight">
      <div class="migration-section-heading">
        <h3>兼容预检</h3>
        <a-tag :color="preflightResult.ok ? 'green' : 'red'">{{ preflightResult.ok ? '预检通过' : '存在阻止项' }}</a-tag>
      </div>
      <a-descriptions :column="{ xs: 1, sm: 2, lg: 3, xl: 5 }" size="small">
        <a-descriptions-item label="log_bin">{{ preflightResult.log_bin ? 'ON' : 'OFF' }}</a-descriptions-item>
        <a-descriptions-item label="format">{{ preflightResult.binlog_format }}</a-descriptions-item>
        <a-descriptions-item label="row image">{{ preflightResult.binlog_row_image }}</a-descriptions-item>
        <a-descriptions-item label="匹配表">{{ preflightResult.tables?.length || 0 }}</a-descriptions-item>
        <a-descriptions-item label="binlog 保留">{{ retentionText }}</a-descriptions-item>
      </a-descriptions>
      <a-descriptions :column="{ xs: 1, sm: 2, lg: 3 }" size="small" style="margin-top: 10px">
        <a-descriptions-item label="主键定位">{{ preflightLocatorCounts.primary }}</a-descriptions-item>
        <a-descriptions-item label="唯一索引定位">{{ preflightLocatorCounts.unique }}</a-descriptions-item>
        <a-descriptions-item label="更新前整行匹配">{{ preflightLocatorCounts.fullRow }}</a-descriptions-item>
      </a-descriptions>
      <a-alert v-if="preflightResult.missing_target_tables?.length" type="error" class="incremental-notice">
        目标库缺少 {{ preflightResult.missing_target_tables.length }} 张表，无法启动同步。
        <a-button type="text" size="small" :disabled="checking || starting" @click="missingTableModalVisible = true">处理缺失表</a-button>
      </a-alert>
      <a-alert v-for="group in preflightGroups" :key="group.label" :type="group.type" class="incremental-notice">
        <details :open="group.items.length <= 3">
          <summary>
            <strong>{{ group.label }}（{{ group.items.length }}）</strong>
            <span v-if="group.items.length > 3" class="incremental-preview">{{ group.items[0] }}</span>
          </summary>
          <ol class="incremental-list" tabindex="0" :aria-label="group.label">
            <li v-for="(item, index) in group.items" :key="index">{{ item }}</li>
          </ol>
        </details>
      </a-alert>
    </section>

    <a-alert v-if="requestError" type="error" class="incremental-notice">
      <div class="incremental-error" tabindex="0">{{ requestError }}</div>
    </a-alert>
    <MigrationActionBar v-if="expanded" :status="status" :busy="checking || starting">
      <a-button :loading="checking" :disabled="!ready || checking || starting" @click="preflight">运行预检</a-button>
      <a-button type="primary" :loading="starting" :disabled="!ready || checking || starting || !preflightResult?.ok" @click="start">启动增量任务</a-button>
    </MigrationActionBar>

    <a-modal v-model:visible="missingTableModalVisible" title="目标表不存在" width="min(620px, 94vw)" :body-style="{ maxHeight: '75vh', overflow: 'auto' }" :mask-closable="false" :footer="false">
      <a-alert type="error">
        从指定位点开始不会自动建表。确认排除后，这些表后续所有 INSERT、UPDATE、DELETE 都不会同步。
      </a-alert>
      <p>缺失 {{ preflightResult?.missing_target_tables?.length }} 张表，已选择 {{ selectedMissingTables.length }} 张</p>
      <a-checkbox-group v-model="selectedMissingTables" class="missing-table-list">
        <a-checkbox v-for="table in preflightResult?.missing_target_tables || []" :key="table.source_table" :value="table.source_table">
          <span class="missing-table-name">{{ table.source_table }}</span>
          <span class="missing-table-target">→ {{ table.target_schema }}.{{ table.target_table }}</span>
        </a-checkbox>
      </a-checkbox-group>
      <div class="missing-table-actions">
        <a-button @click="missingTableModalVisible = false">暂不处理</a-button>
        <a-button :loading="checking" :disabled="!ready || checking || starting" @click="retryAfterRepair">我已修复，重新预检</a-button>
        <a-button type="primary" status="danger" :loading="checking" :disabled="!ready || checking || starting || selectedMissingTables.length === 0" @click="excludeMissingAndRetry">
          排除所选并重新预检
        </a-button>
      </div>
    </a-modal>
  </a-form>
</template>

<script setup lang="ts">
import MigrationActionBar from '@/components/MigrationActionBar.vue'
import MigrationConfigSummary from '@/components/MigrationConfigSummary.vue'
import MigrationDbTypeTag from '@/components/MigrationDbTypeTag.vue'
import DatabaseNameEditor from '@/components/DatabaseNameEditor.vue'
import SchemaRefreshButton from '@/components/SchemaRefreshButton.vue'
import { useConnectionDatabaseEditors } from '@/composables/connectionDatabaseEditors'
import { computed, onUnmounted, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { listConnectionSchemas, type Connection } from '@/api/connections'
import {
  preflightIncremental,
  startIncremental,
  type IncrementalPreflight,
  type IncrementalRequest,
} from '@/api/migration'

type IncrementalForm = Omit<IncrementalRequest, 'src_conn_id' | 'dst_conn_id'> & {
  src_conn_id?: number
  dst_conn_id?: number
}

const props = defineProps<{ connections: Connection[] }>()
const connections = computed(() => props.connections)
const databaseEditors = useConnectionDatabaseEditors()
const schemas = ref<string[]>([])
const schemaLoad = ref<'connection' | 'refresh'>()
const srcEnvFilter = ref<string | undefined>(undefined)
const dstEnvFilter = ref<string | undefined>(undefined)
const checking = ref(false)
const starting = ref(false)
const expanded = ref(true)
const submittedJob = ref<ReturnType<typeof submissionSnapshot> & { id: string }>()
const requestError = ref('')
const preflightResult = ref<IncrementalPreflight | null>(null)

const form = reactive<IncrementalForm>({
  src_conn_id: undefined,
  dst_conn_id: undefined,
  src_database: '',
  target_schema: '',
  start_mode: 'full_then_cdc',
  position_mode: 'gtid',
  start_gtid: '',
  start_file: '',
  start_position: 4,
  migrate_mode: 'all',
  table_filter: '',
  excluded_tables: [],
  lower_case_names: true,
  bootstrap_failure_policy: 'review_and_exclude',
  keyless_change_policy: 'full_row_match',
})

const envHistory = computed(() => {
  const set = new Set(connections.value.map(c => c.env).filter((env): env is string => !!env))
  return Array.from(set)
})
const mysqlConnections = computed(() => connections.value.filter(c =>
  c.db_type === 'mysql' && (!srcEnvFilter.value || c.env === srcEnvFilter.value)
))
const incrementalTargetTypes = new Set(['postgres', 'gaussdb', 'highgo', 'vastbase', 'gbase', 'kingbase', 'seabox', 'dameng'])
const targetConnections = computed(() => connections.value.filter(c =>
  incrementalTargetTypes.has(c.db_type) && (!dstEnvFilter.value || c.env === dstEnvFilter.value)
))
const selectedSrc = computed(() => connections.value.find(c => c.id === form.src_conn_id))
const selectedDst = computed(() => connections.value.find(c => c.id === form.dst_conn_id))
const isDamengTarget = computed(() => selectedDst.value?.db_type === 'dameng')
const databaseBlocked = computed(() => databaseEditors.isBlocked(form.src_conn_id) || databaseEditors.isBlocked(form.dst_conn_id))
const schemaRefreshDisabled = computed(() => !!schemaLoad.value || checking.value || starting.value || databaseEditors.isBlocked(form.dst_conn_id))
const ready = computed(() => !databaseBlocked.value && schemaLoad.value !== 'refresh' &&
  !!(form.src_conn_id && form.dst_conn_id && form.src_database && form.target_schema))
const status = computed(() => {
  if (databaseBlocked.value) return '数据库名称尚未保存，请先验证并保存'
  if (checking.value) return '正在检查同步条件'
  if (starting.value) return '正在创建增量任务'
  if (requestError.value) return '操作失败，请查看错误提示'
  if (preflightResult.value) return preflightResult.value.ok ? '预检通过，可以启动增量任务' : '预检未通过，请处理问题'
  return '请先完成配置并运行预检'
})
const retentionText = computed(() => {
  const seconds = preflightResult.value?.binlog_retention_seconds
  if (seconds == null) return '未知'
  if (seconds === 0) return '不自动清理'
  return `${(seconds / 3600).toFixed(1)} 小时`
})
const preflightLocatorCounts = computed(() => {
  const tables = preflightResult.value?.tables || []
  return {
    primary: tables.filter(table => table.locator_strategy === 'primary_key').length,
    unique: tables.filter(table => table.locator_strategy === 'unique_key').length,
    fullRow: tables.filter(table => table.locator_strategy === 'full_row').length,
  }
})
const preflightFullRowTables = computed(() => (preflightResult.value?.tables || [])
  .filter(table => table.locator_strategy === 'full_row').map(table => table.name))
const preflightGroups = computed(() => {
  const result = preflightResult.value
  return [
    { type: 'error' as const, label: '阻止项', items: result?.errors ?? [] },
    { type: 'warning' as const, label: '告警', items: result?.warnings ?? [] },
    { type: 'warning' as const, label: '更新前整行匹配，UPDATE / DELETE 可能导致目标端全表扫描', items: preflightFullRowTables.value },
    { type: 'warning' as const, label: '已确认排除，后续变更不会同步', items: result?.excluded_tables?.map(table => table.source_table) ?? [] },
  ].filter(group => group.items.length)
})

const missingTableModalVisible = ref(false)
const selectedMissingTables = ref<string[]>([])

let preflightVersion = 0
let schemaVersion = 0
let disposed = false

function resetPreflightState() {
  preflightVersion++
  requestError.value = ''
  checking.value = false
  preflightResult.value = null
  missingTableModalVisible.value = false
  selectedMissingTables.value = []
}

watch(() => [
  form.src_conn_id, form.dst_conn_id, form.src_database, form.target_schema, form.start_mode, form.position_mode,
  form.start_gtid, form.start_file, form.start_position, form.migrate_mode, form.table_filter, form.lower_case_names,
  form.bootstrap_failure_policy, form.keyless_change_policy,
], () => {
  form.excluded_tables = []
  resetPreflightState()
}, { flush: 'sync' })
watch(() => form.excluded_tables, resetPreflightState, { deep: true, flush: 'sync' })
watch(databaseBlocked, blocked => {
  if (blocked) {
    form.excluded_tables = []
    resetPreflightState()
  }
}, { flush: 'sync' })
function connectionIdentity(connection?: Connection): string {
  return JSON.stringify(connection && [
    connection.id, connection.db_type, connection.host, connection.port,
    connection.username, connection.database,
  ]) || ''
}
watch([
  () => connectionIdentity(selectedSrc.value),
  () => connectionIdentity(selectedDst.value),
], () => {
  form.table_filter = ''
  form.migrate_mode = 'all'
}, { flush: 'sync' })
watch(selectedSrc, connection => {
  form.src_database = connection?.database || ''
  form.excluded_tables = []
  resetPreflightState()
}, { immediate: true, deep: true, flush: 'sync' })
watch(selectedDst, () => {
  form.excluded_tables = []
  resetPreflightState()
  void loadSchemas()
}, { immediate: true, deep: true, flush: 'sync' })

async function loadSchemas(mode: 'connection' | 'refresh' = 'connection') {
  if (mode === 'refresh' && schemaRefreshDisabled.value) return
  const version = ++schemaVersion
  const connection = selectedDst.value
  if (mode === 'connection') {
    form.target_schema = ''
    schemas.value = []
  }
  schemaLoad.value = connection ? mode : undefined
  if (!connection) return
  try {
    const response = await listConnectionSchemas(connection.id)
    if (disposed || version !== schemaVersion) return
    schemas.value = response.data || []
    if (mode === 'refresh' && form.target_schema && !schemas.value.includes(form.target_schema)) {
      Message.warning(`当前目标 Schema「${form.target_schema}」已不在列表中，请重新选择`)
      form.target_schema = ''
    }
  } catch (e: any) {
    if (disposed || version !== schemaVersion) return
    Message.error(e?.response?.data?.error || '加载目标 Schema 失败')
  } finally {
    if (!disposed && version === schemaVersion) schemaLoad.value = undefined
  }
}
function incrementalStartFields(input: Pick<IncrementalRequest, 'start_mode' | 'position_mode' | 'start_file' | 'start_position' | 'start_gtid'>) {
  const mode = input.start_mode === 'full_then_cdc' ? 'auto' : input.position_mode
  return {
    position_mode: mode,
    start_gtid: mode === 'gtid' ? input.start_gtid?.trim() : undefined,
    start_file: mode === 'file' ? input.start_file?.trim() : undefined,
    start_position: mode === 'file' ? input.start_position : undefined,
  }
}
function buildRequest(): IncrementalRequest | null {
  if (!form.src_conn_id || !form.dst_conn_id) return null
  return {
    ...form,
    ...incrementalStartFields(form),
    excluded_tables: [...(form.excluded_tables ?? [])],
    src_conn_id: form.src_conn_id,
    dst_conn_id: form.dst_conn_id,
    lower_case_names: isDamengTarget.value ? false : form.lower_case_names,
  }
}
function submissionSnapshot(request: IncrementalRequest) {
  const scope = { all: '全部表', include: '仅包含指定表', exclude: '排除指定表' }[request.migrate_mode]
  const excluded = request.excluded_tables ?? []
  const source = [selectedSrc.value?.name, request.src_database].filter(Boolean).join(' / ')
  const target = [selectedDst.value?.name, selectedDst.value?.database, request.target_schema].filter(Boolean).join(' / ')
  return {
    source, target,
    sourceDetail: selectedSrc.value ? `${source} · ${selectedSrc.value.host}:${selectedSrc.value.port}` : source,
    targetDetail: selectedDst.value ? `${target} · ${selectedDst.value.host}:${selectedDst.value.port}` : target,
    targetType: selectedDst.value?.db_type,
    scope: excluded.length ? `${scope}，另排除 ${excluded.length} 张` : scope,
    scopeDetail: [scope, request.migrate_mode !== 'all' && request.table_filter, excluded.length ? `已排除 ${excluded.join('、')}` : ''].filter(Boolean).join(' · '),
    content: request.start_mode === 'full_then_cdc' ? '全量快照后持续同步' : request.position_mode === 'file' ? '从文件位点开始' : '从 GTID 开始',
  }
}
function showPreflight(result: IncrementalPreflight | null) {
  preflightResult.value = result
  selectedMissingTables.value = []
  missingTableModalVisible.value = !!result?.missing_target_tables?.length
}
async function preflight() {
  if (!ready.value || checking.value || starting.value) return
  const request = buildRequest()
  if (!request) return
  const version = ++preflightVersion
  const release = databaseEditors.acquireLock([request.src_conn_id, request.dst_conn_id])
  expanded.value = true
  submittedJob.value = undefined
  requestError.value = ''
  checking.value = true
  try {
    const response = await preflightIncremental(request)
    if (disposed || version !== preflightVersion || databaseBlocked.value) return
    showPreflight(response.data)
    if (response.data.ok) Message.success('预检通过')
    else Message.error('预检未通过')
  } catch (e: any) {
    if (disposed || version !== preflightVersion || databaseBlocked.value) return
    showPreflight(e?.response?.data?.preflight || null)
    requestError.value = e?.response?.data?.error || '预检失败'
    Message.error('预检失败')
  } finally {
    release()
    if (version === preflightVersion) checking.value = false
  }
}
async function retryAfterRepair() {
  if (!ready.value || checking.value || starting.value) return
  form.excluded_tables = []
  missingTableModalVisible.value = false
  await preflight()
}
async function excludeMissingAndRetry() {
  if (!ready.value || checking.value || starting.value) return
  form.excluded_tables = Array.from(new Set([...(form.excluded_tables || []), ...selectedMissingTables.value]))
  missingTableModalVisible.value = false
  await preflight()
}
async function start() {
  if (!ready.value || checking.value || starting.value || !preflightResult.value?.ok) return
  const request = buildRequest()
  if (!request) return
  const version = preflightVersion
  const snapshot = submissionSnapshot(request)
  const release = databaseEditors.acquireLock([request.src_conn_id, request.dst_conn_id])
  requestError.value = ''
  starting.value = true
  try {
    const { data } = await startIncremental(request)
    if (disposed) return
    const unchanged = version === preflightVersion
    if (unchanged) resetPreflightState()
    if (!data?.job_id) {
      const message = '未收到任务编号，请先在任务中心确认是否已启动'
      if (unchanged) requestError.value = message
      Message.warning(message)
      return
    }
    submittedJob.value = { id: data.job_id, ...snapshot }
    expanded.value = !unchanged
    Message.success('增量任务已启动')
  } catch (e: any) {
    if (disposed) return
    const errorMessage = e?.response?.data?.error || '启动失败'
    expanded.value = true
    if (version === preflightVersion) {
      if (e?.response?.status === 409) resetPreflightState()
      else if (e?.response?.data?.preflight) showPreflight(e.response.data.preflight)
      requestError.value = errorMessage
    }
    if (e?.response?.status === 409) {
      Modal.error({
        title: '无法启动增量任务',
        content: errorMessage,
        okText: '知道了',
        hideCancel: true,
        maskClosable: false,
      })
    } else {
      Message.error('启动增量任务失败')
    }
  } finally {
    release()
    starting.value = false
  }
}

onUnmounted(() => {
  disposed = true
  schemaVersion++
  resetPreflightState()
})
</script>

<style scoped>
.incremental-panel { min-width: 0; }
.incremental-job-link { color: #15803d; font-size: 13px; font-weight: 500; }
.incremental-options, .incremental-position, .incremental-scope { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); column-gap: 16px; }
.incremental-position > :only-child { grid-column: 1 / -1; }
.incremental-scope { grid-template-columns: 1fr 2fr 1fr; }
.incremental-notice { margin-top: 10px; overflow-wrap: anywhere; }
.incremental-notice :deep(.arco-alert-body) { min-width: 0; }
.incremental-exclusions { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; margin-bottom: 12px; font-size: 13px; }
.incremental-notice summary { cursor: pointer; }
.incremental-preview { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.incremental-notice details[open] .incremental-preview { display: none; }
.incremental-list, .incremental-error { max-height: min(300px, 38vh); overflow: auto; white-space: pre-wrap; }
.incremental-list { margin: 6px 0 0; padding-left: 34px; }
.incremental-list li + li { margin-top: 6px; }
.missing-table-list { display: flex; flex-direction: column; flex-wrap: nowrap; gap: 10px; max-height: min(320px, 40vh); overflow-y: auto; }
.missing-table-list :deep(.arco-checkbox) { flex-shrink: 0; white-space: normal; overflow-wrap: anywhere; }
.missing-table-name { font-family: var(--font-mono); }
.missing-table-target { margin-left: 8px; color: var(--color-text-3); font-family: var(--font-mono); font-size: 12px; }
.missing-table-actions { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-top: 20px; }
@container (max-width: 980px) {
  .incremental-options { grid-template-columns: minmax(0, 1fr); }
}
@container (max-width: 620px) {
  .incremental-position, .incremental-scope { grid-template-columns: minmax(0, 1fr); }
}
</style>
