<template>
  <div class="compare">
    <a-alert v-if="error" type="error">{{ error }} <a-button v-if="jobId" type="text" size="small" @click="refresh">重新加载</a-button></a-alert>
    <section v-if="!jobId" class="panel">
      <a-alert v-if="setupError" type="error" class="notice">{{ setupError }} <a-button type="text" size="small" @click="initialize">重试</a-button></a-alert>
      <a-alert v-if="needsSourceSchema" type="warning" class="notice">原迁移任务未记录 SQL Server 源 Schema。请核对后手动选择 Schema，并重新确认表和映射。</a-alert>
      <a-alert v-else-if="form.migration_id" class="notice">已带入迁移范围和可用映射。请核对连接和实际表名。本次只比较两端现有数据，追加前已有的目标数据也参与比对。</a-alert>
      <details v-if="form.excluded_tables?.length" class="note notice">
        <summary>所有范围均沿用迁移时排除的 {{ form.excluded_tables.length }} 张源表，点击查看名单</summary>
        {{ form.excluded_tables.join('、') }}
      </details>
      <a-form :model="form" layout="vertical" :disabled="busy || initializing" @submit="submit">
        <div class="endpoints">
          <div v-for="side in sides" :key="side" class="endpoint">
            <div class="line heading">
              <h2><icon-storage />{{ side === 'source' ? '源库' : '目标库' }}</h2>
              <a-tag v-if="chosen[side]" size="small" :color="getDbTypeColor(chosen[side]!.db_type)">{{ getDbTypeLabel(chosen[side]!.db_type) }}</a-tag>
            </div>
            <a-form-item label="连接" required>
              <a-select :model-value="form[side].connection_id || undefined" :disabled="side === 'target' && !chosen.source"
                :placeholder="side === 'target' && !chosen.source ? '请先选择源库连接' : '选择数据库连接'" allow-clear allow-search @change="changeConnection(side, Number($event) || 0)">
                <a-option v-for="c in available[side]" :key="c.id" :value="c.id" :label="c.name">
                  <a-tag size="small" :color="getDbTypeColor(c.db_type)">{{ getDbTypeLabel(c.db_type) }}</a-tag> {{ c.name }} {{ c.env ? ' · ' + c.env : '' }}
                </a-option>
              </a-select>
            </a-form-item>
            <div class="scope">
              <a-form-item v-if="!fixed(side) || form[side].catalog" :label="fixed(side) ? '连接服务' : '数据库'" required>
                <a-select :model-value="form[side].catalog || undefined" :options="state[side].catalogs" :disabled="!chosen[side] || fixed(side)" :loading="state[side].loading"
                  allow-search allow-create placeholder="选择或输入数据库" @change="changeCatalog(side, String($event || ''))" />
              </a-form-item>
              <a-form-item v-if="!single(side)" label="Schema" required>
                <a-select :model-value="form[side].namespace || undefined" :options="state[side].namespaces" :disabled="!chosen[side] || !fixed(side) && !form[side].catalog"
                  :loading="state[side].loading" allow-search allow-create placeholder="选择或输入 Schema" @change="changeNamespace(side, String($event || ''))" />
              </a-form-item>
            </div>
            <div v-if="chosen[side]" class="meta">{{ chosen[side]!.host }}:{{ chosen[side]!.port }} · {{ chosen[side]!.username }}</div>
            <a-alert v-if="state[side].error" type="warning">{{ state[side].error }}<a-button type="text" size="mini" @click="loadEndpoint(side)">重试</a-button></a-alert>
          </div>
          <span class="arrow"><icon-arrow-right /></span>
        </div>
        <div class="scope">
          <a-form-item label="比对范围">
            <a-radio-group v-model="form.scope" type="button" @change="scopeChanged">
              <a-radio value="all">全部源表</a-radio><a-radio value="include">仅指定表</a-radio><a-radio value="exclude">排除指定表</a-radio>
            </a-radio-group>
          </a-form-item>
          <a-form-item label="比对方式">
            <a-radio-group v-model="form.mode" type="button">
              <a-radio value="content" :disabled="countOnly">全量内容</a-radio>
              <a-radio value="count">{{ mongo ? '精确行数与文档数' : '精确行数' }}</a-radio>
            </a-radio-group>
          </a-form-item>
        </div>
        <a-form-item v-if="form.scope !== 'all'" :label="form.scope === 'include' ? '指定源表' : '排除源表'" required>
          <a-select v-model="form.tables" :disabled="!form.source.namespace" :loading="tablesLoading" multiple allow-search allow-clear allow-create
            :options="tables" :max-tag-count="8" placeholder="选择或输入原始表名，按回车添加" @popup-visible-change="value => value && loadTables()" />
          <template v-if="form.use_patterns" #extra>沿用原迁移任务的通配符匹配规则。</template>
        </a-form-item>
        <a-alert v-if="tablesError" type="error">{{ tablesError }} <a-button type="text" size="small" @click="loadTables">重试</a-button></a-alert>
        <div class="line mappings">
          <div><strong>{{ form.mode === 'content' ? '表与字段映射' : '表名映射' }}</strong>
            <p>默认按原名精确匹配{{ form.mode === 'content' ? '，可调整列名或忽略非主键列' : '' }}。{{ form.mappings.length ? '已配置 ' + form.mappings.length + ' 张表。' : '' }}</p>
          </div>
          <a-button :disabled="!ready" @click="mappingOpen = true"><template #icon><icon-settings /></template>配置映射</a-button>
        </div>
        <a-alert v-if="countOnly" type="info">该目标仅支持精确数量比对，数量相等无法证明内容一致。</a-alert>
        <p class="note">{{ form.mode === 'content' ? '将全量读取两端数据，发现差异时会再次读取样例，需预留临时磁盘空间。' : '将读取两端实际数量，分区表按叶分区汇总。' }}请暂停两端业务写入及结构变更，直至任务完成。</p>
        <div class="line footer">
          <router-link to="/history?tab=data-compare">查看比对历史</router-link>
          <a-button type="primary" html-type="submit" :loading="busy" :disabled="!ready || initializing || !!setupError"><template #icon><icon-search /></template>开始比对</a-button>
        </div>
      </a-form>
      <DataCompareMapping v-if="mappingOpen" :config="form" :mongo="mongo" @update="form.mappings = $event" @close="mappingOpen = false" />
    </section>
    <template v-else-if="job">
      <section class="panel">
        <div class="line">
          <div class="route"><strong>{{ job.source_name }}</strong> / {{ scopeName(job.config.source) }} <icon-arrow-right /> <strong>{{ job.target_name }}</strong> / {{ scopeName(job.config.target) }}
            <a-tag>{{ job.config.mode === 'content' ? '全量内容' : '精确数量' }}</a-tag>
          </div>
          <div class="actions">
            <a-button v-if="job.status === 'running'" status="danger" :loading="busy" @click="cancel">取消比对</a-button>
            <template v-else>
              <a-button v-if="job.report" :loading="busy" @click="download"><template #icon><icon-download /></template>导出 Excel</a-button>
              <a-button v-if="job.report && job.report.passed !== job.report.total" type="primary" :loading="busy" @click="recheck">仅复查异常表</a-button>
              <a-button @click="edit">调整范围</a-button>
            </template>
            <a-button @click="reset">新建比对</a-button>
          </div>
        </div>
        <p class="meta">
          {{ job.job_id }} · {{ new Date(job.created_at).toLocaleString() }}
          <router-link v-if="job.parent_id" :to="'/data-compare/' + job.parent_id">查看原比对</router-link>
          <router-link to="/history?tab=data-compare">比对历史</router-link>
        </p>
        <p v-if="job.config.migration_id" class="note">按两端当前数据比对，未扣除历史追加前的目标数据。</p>
        <details v-if="job.config.excluded_tables?.length" class="note">
          <summary>已沿用迁移时排除的 {{ job.config.excluded_tables.length }} 张源表</summary>
          {{ job.config.excluded_tables.join('、') }}
        </details>
        <template v-if="job.status === 'running'">
          <p>{{ job.stage }} · {{ job.done }} / {{ job.total }} 张表</p>
          <a-progress :percent="job.total ? job.done / job.total : 0" color="#15803d" />
        </template>
        <a-alert v-else-if="job.status !== 'done'" type="warning">{{ job.summary }}</a-alert>
      </section>
      <DataCompareResults v-if="job.report" :key="job.job_id" :report="job.report" :content="job.config.mode === 'content'" :mongo="job.target_type === 'mongodb'" />
    </template>
    <a-spin v-else-if="loading" tip="正在读取比对任务" />
    <a-button v-else @click="reset">返回新建比对</a-button>
  </div>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { listConnections, listConnectionDatabases, type Connection } from '@/api/connections'
import { listQueryCatalogs, listQueryNamespaces } from '@/api/query'
import { getSupportedPairs, type SupportedPair } from '@/api/migration'
import { compareFromMigration, listCompareTables, type CompareConfig, type CompareEndpoint, type CompareReport } from '@/api/dataCompare'
import { getDbTypeColor, getDbTypeLabel } from '@/utils/dbType'
import { compareRequest } from '@/utils/dataCompare'
import { useAnalysis } from '@/composables/useAnalysis'
import DataCompareMapping from '@/components/DataCompareMapping.vue'
import DataCompareResults from '@/components/DataCompareResults.vue'

const route = useRoute()
const jobId = computed(() => String(route.params.jobId || ''))
const { job, loading, busy, error, start, cancel, recheck, download, reset, refresh } = useAnalysis<CompareReport, CompareConfig>('data-compare')
const sides = ['source', 'target'] as const
type Side = typeof sides[number]
const endpoint = (): CompareEndpoint => ({ connection_id: 0, namespace: '', catalog: '' })
const defaults = (): CompareConfig => ({ source: endpoint(), target: endpoint(), scope: 'all', mode: 'content', tables: [], mappings: [] })
const newSide = () => ({ error: '', loading: false, namespaces: [] as string[], catalogs: [] as string[] })
const state = reactive({ source: newSide(), target: newSide() })
const form = ref<CompareConfig>(defaults())
const connections = ref<Connection[]>([])
const supported = ref<SupportedPair[]>([])
const setupError = ref('')
const initializing = ref(false)
const tables = ref<string[]>([])
const tablesLoading = ref(false)
const tablesError = ref('')
const mappingOpen = ref(false)
const serial = { source: 0, target: 0, names: 0, setup: 0 }
const chosen = computed(() => ({
  source: connections.value.find(c => c.id === form.value.source.connection_id),
  target: connections.value.find(c => c.id === form.value.target.connection_id),
}))
const available = computed(() => {
  const source = connections.value.filter(c => supported.value.some(pair => pair.source === c.db_type))
  const target = connections.value.filter(c => source.includes(c) || supported.value.some(pair => pair.source === chosen.value.source?.db_type && pair.target === c.db_type))
  return { source, target }
})
const fixed = (side: Side) => ['oracle', 'dameng'].includes(chosen.value[side]?.db_type || '')
const single = (side: Side) => ['mysql', 'mongodb'].includes(chosen.value[side]?.db_type || '')
const mongo = computed(() => chosen.value.target?.db_type === 'mongodb')
const needsSourceSchema = computed(() => !!form.value.migration_id && chosen.value.source?.db_type === 'sqlserver' && !form.value.source.namespace)
const countOnly = computed(() => mongo.value || chosen.value.target?.db_type === 'xugu')
const ready = computed(() => sides.every(s => chosen.value[s] && form.value[s].namespace && (fixed(s) || form.value[s].catalog)) && (form.value.scope === 'all' || form.value.tables.length > 0))
const scopeName = (e: CompareEndpoint) => !e.catalog || e.namespace === e.catalog ? e.namespace : e.catalog + ' / ' + e.namespace
let editing: CompareConfig | undefined

function clearNames() {
  serial.names++
  tables.value = []
  tablesLoading.value = false
  tablesError.value = ''
}
function clearMappings(side: Side) {
  form.value.mappings = []
  delete form.value.migration_id
  if (side === 'source') {
    form.value.tables = []
    form.value.use_patterns = false
    delete form.value.excluded_tables
    clearNames()
  }
}
function changeConnection(side: Side, id: number) {
  clearMappings(side)
  const c = connections.value.find(x => x.id === id)
  form.value[side] = { ...endpoint(), connection_id: id, catalog: c?.database || '' }
  state[side] = newSide()
  if (side === 'source' && (!id || !available.value.target.some(x => x.id === form.value.target.connection_id))) changeConnection('target', 0)
  if (countOnly.value) form.value.mode = 'count'
  if (single(side)) form.value[side].namespace = form.value[side].catalog
  void loadEndpoint(side)
}
async function loadEndpoint(side: Side) {
  const token = ++serial[side]
  const c = chosen.value[side]
  if (!c) return
  const ep = form.value[side]
  const data = state[side]
  data.error = ''
  data.loading = true
  try {
    if (!fixed(side)) {
      const response = await (c.db_type === 'mongodb' ? listConnectionDatabases(c.id) : listQueryCatalogs(c.id))
      if (token !== serial[side]) return
      data.catalogs = [...new Set([ep.catalog, ...response.data].filter(Boolean))]
      if (!ep.catalog && data.catalogs.length === 1) ep.catalog = data.catalogs[0]
    } else data.catalogs = [ep.catalog]
    if (single(side)) ep.namespace = ep.catalog
    else if (fixed(side) || ep.catalog) await loadNamespaces(side, token)
  } catch (e: any) {
    if (token === serial[side]) data.error = e.response?.data?.error || '数据库清单加载失败，可手动输入'
  } finally { if (token === serial[side]) data.loading = false }
}
async function loadNamespaces(side: Side, token: number) {
  const ep = form.value[side]
  const data = state[side]
  data.loading = true
  data.error = ''
  try {
    const response = await listQueryNamespaces(ep.connection_id, ep.catalog)
    if (token !== serial[side]) return
    data.namespaces = [...new Set([ep.namespace, ...response.data].filter(Boolean))]
    if (!ep.namespace && data.namespaces.length === 1 && !(side === 'source' && needsSourceSchema.value)) ep.namespace = data.namespaces[0]
  } catch (e: any) {
    if (token === serial[side]) data.error = e.response?.data?.error || 'Schema 清单加载失败，可手动输入'
  } finally { if (token === serial[side]) data.loading = false }
}
function changeCatalog(side: Side, name: string) {
  if (form.value[side].catalog === name) return
  clearMappings(side)
  form.value[side].catalog = name
  form.value[side].namespace = single(side) ? name : ''
  state[side].namespaces = []
  const token = ++serial[side]
  if (!single(side) && name) void loadNamespaces(side, token)
  else state[side].loading = false
}
function changeNamespace(side: Side, name: string) {
  if (form.value[side].namespace !== name) clearMappings(side)
  form.value[side].namespace = name
}
function scopeChanged() {
  form.value.tables = []
  form.value.use_patterns = false
  void loadTables()
}
async function loadTables() {
  if (form.value.scope === 'all' || !form.value.source.namespace || tablesLoading.value || tables.value.length) return
  const token = ++serial.names
  tablesLoading.value = true
  tablesError.value = ''
  try {
    const res = await listCompareTables(form.value.source)
    if (token === serial.names) {
      const excluded = new Set(form.value.excluded_tables)
      tables.value = res.data.filter(name => !excluded.has(name))
    }
  } catch (e: any) {
    if (token === serial.names) tablesError.value = e.response?.data?.error || '读取表名失败'
  } finally { if (token === serial.names) tablesLoading.value = false }
}
async function initialize() {
  const token = ++serial.setup
  for (const side of sides) { serial[side]++; state[side] = newSide() }
  mappingOpen.value = false
  clearNames()
  if (jobId.value) return
  initializing.value = true
  setupError.value = ''
  form.value = defaults()
  try {
    const migration = typeof route.query.migration === 'string' ? route.query.migration : ''
    const [conns, pairs, previous] = await Promise.all([listConnections(), getSupportedPairs(), migration ? compareFromMigration(migration) : undefined])
    if (token !== serial.setup) return
    connections.value = conns.data
    supported.value = pairs.data.filter(pair => pair.target !== 'gbase8a')
    form.value = previous?.data || editing || defaults()
    editing = undefined
    if (form.value.source.connection_id) await Promise.all(sides.map(loadEndpoint))
  } catch (e: any) {
    if (token === serial.setup) setupError.value = e.response?.data?.error || '加载比对范围失败'
  } finally { if (token === serial.setup) initializing.value = false }
}
function edit() {
  editing = JSON.parse(JSON.stringify(job.value?.config))
  reset()
}
function submit() {
  if (ready.value && !busy.value && !initializing.value && !setupError.value) void start(compareRequest(form.value))
}
watch([jobId, () => route.query.migration], initialize, { immediate: true })
</script>

<style scoped>
.compare { display:grid; gap:14px; grid-template-columns:minmax(0,1fr); align-content:start; }
.panel { min-width:0; padding:18px; border:1px solid var(--border); border-radius:var(--radius-md); box-shadow:var(--shadow-sm); background:var(--bg-surface); }
.notice { margin-bottom:14px; }
summary { cursor:pointer; }
.endpoints,.scope { display:grid; grid-template-columns:repeat(2,minmax(0,1fr)); gap:24px; position:relative; }
.endpoints { margin-bottom:18px; }
.endpoint { padding:16px 18px; border:1px solid var(--border); background:var(--bg-surface2); border-radius:8px; min-width:0; }
.endpoint .scope { display:flex; flex-wrap:wrap; gap:0 10px; }
.endpoint .scope :deep(.arco-form-item) { flex:1 1 135px; min-width:0; }
.line,.actions,.route,h2 { display:flex; flex-wrap:wrap; gap:10px; align-items:center; }
.line { justify-content:space-between; }
.heading { margin-bottom:12px; }
h2 { margin:0; color:var(--fg-primary); font-size:15px; }
.heading svg,.route svg,.arrow { color:#15803d; }
.arrow { position:absolute; top:50%; left:50%; transform:translate(-50%,-50%); border:1px solid var(--border); border-radius:50%; background:var(--bg-surface); display:grid; place-items:center; width:32px; height:32px; }
.meta,.note,p { color:var(--fg-muted); font-size:12px; margin:5px 0; overflow-wrap:anywhere; line-height:1.6; }
.meta,.footer { border-top:1px solid var(--border); padding-top:12px; margin-top:14px; }
.meta a { margin-inline-start:12px; }
.note { margin:12px 0; }
.mappings { padding:12px 14px; background:var(--bg-surface2); border-radius:6px; margin-bottom:12px; }
.mappings p { margin-bottom:0; }
.route { overflow-wrap:anywhere; }
.compare :deep(.arco-form-item) { margin-bottom:14px; }
.compare :deep(.arco-radio-group) { flex-wrap:wrap; }
.compare :deep(.arco-btn-primary:not(:disabled)) { background:#15803d; }
@media (max-width:760px) {
  .panel,.endpoint { padding:12px; }
  .endpoints,.scope { grid-template-columns:1fr; gap:10px; }
  .arrow { display:none; }
}
</style>
