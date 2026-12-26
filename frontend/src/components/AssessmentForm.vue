<template>
  <div class="assessment-form">
    <a-alert v-if="loadError" type="error">
      {{ loadError }}
      <a-button size="mini" @click="loadConnections">重试</a-button>
    </a-alert>
    <div class="connections">
      <section v-for="side in sides" :key="side" class="panel">
        <h3>
          {{ side === 'src' ? '源库' : '目标库' }}
          <a-tag v-if="selected[side]" size="small" :color="getDbTypeColor(selected[side]!.db_type)">
            {{ getDbTypeLabel(selected[side]!.db_type) }}
          </a-tag>
        </h3>
        <div class="fields">
          <label>
            已保存连接
            <a-select v-model="ids[side]" :loading="loading" :disabled="side === 'dst' && !selected.src"
              placeholder="选择连接" allow-search allow-clear>
              <a-option v-for="c in options[side]" :key="c.id" :value="c.id" :label="c.name + ' · ' + getDbTypeLabel(c.db_type)" />
            </a-select>
          </label>
          <label>
            {{ usesCatalog(side) ? '数据库' : 'Schema' }}
            <a-input v-if="usesCatalog(side)" :model-value="selected[side]?.database" readonly />
            <a-select v-else v-model="scope[side]" :disabled="!selected[side]" :loading="reading[side]" allow-search placeholder="选择 Schema">
              <a-option v-for="schema in schemas[side]" :key="schema" :value="schema">{{ schema }}</a-option>
            </a-select>
          </label>
        </div>
        <small v-if="errors[side]">{{ errors[side] }} <a-link @click="loadScope(side)">重试</a-link></small>
        <p v-else-if="selected[side]">{{ selected[side]!.host }}:{{ selected[side]!.port }} · {{ selected[side]!.database }}</p>
        <p v-else>{{ side === 'src' ? '从已保存的连接中选择源端' : '仅列出已注册迁移方向的目标连接' }}</p>
      </section>
    </div>
    <section class="panel">
      <h3>迁移范围与选项</h3>
      <a-alert v-if="nativeDM">达梦原生迁移的评估范围固定为整个 Schema，迁移内容为表结构及数据。</a-alert>
      <div class="fields">
        <label>
          表范围
          <a-select v-model="mode" :disabled="nativeDM">
            <a-option v-for="(label,key) in assessmentModes" :key="key" :value="key">{{ label }}</a-option>
          </a-select>
        </label>
        <label v-if="mongo">
          集合写入策略
          <a-select v-model="writeMode">
            <a-option v-for="(label,key) in mongoModes" :key="key" :value="key">{{ label }}</a-option>
          </a-select>
        </label>
        <label v-else>
          迁移内容
          <a-select v-model="content" :disabled="nativeDM">
            <a-option v-for="(label,key) in assessmentContents" :key="key" :value="key">{{ label }}</a-option>
          </a-select>
        </label>
      </div>
      <label v-if="mode !== 'all'">
        表名或通配符
        <a-input v-model="filter" allow-clear placeholder="使用英文逗号分隔，例如 orders,detail_*,sales_202?" />
      </label>
      <p v-if="mode === 'include'">仅检查匹配表，跳过目标已有约束和约束重名比对。</p>
      <div v-if="pair && !mongo" class="checks">
        <a-checkbox v-if="!nativeDM" v-model="mapping.lowerCaseNames">对象名转小写</a-checkbox>
        <a-checkbox v-if="!nativeDM && pair.supports_triggers && withSchema" v-model="triggers">迁移触发器</a-checkbox>
        <a-checkbox v-if="pair.supports_routines && withSchema && !nativeDM" v-model="routines">迁移函数和存储过程</a-checkbox>
        <a-checkbox v-if="withSchema && (pgPair || nativeDM || nativeMySQL)" v-model="overwrite">覆盖重建</a-checkbox>
        <a-checkbox v-if="allowOwner" v-model="mapping.changeOwner">更改对象所有者</a-checkbox>
        <a-checkbox v-if="pair.target === 'gaussdb' && !pgPair && withSchema" v-model="distributed">分布式模式</a-checkbox>
        <template v-if="canScaleCharLength || (!nativeDM && pair.target === 'dameng' && pair.source !== 'oscar' && withSchema)">
          <a-checkbox v-model="charInLength">按字符计算长度</a-checkbox>
          <a-checkbox v-model="useNvarchar2">使用 NVARCHAR2</a-checkbox>
        </template>
      </div>
      <CharLengthScale
        v-if="canScaleCharLength"
        v-model:multiplier="charLengthMultiplier"
        v-model:scale-fixed-char="scaleFixedChar"
        :conflict="charInLength || useNvarchar2"
        :invalid="charScaleOptions === null"
        :busy="busy"
      />
      <a-checkbox v-if="canScan" v-model="scanSpecialValues">
        额外扫描{{ pair?.source === 'mysql' ? '零日期' : '无穷日期、NaN 和无穷数值' }}（可能全表扫描）
      </a-checkbox>
      <div v-if="pair?.supports_view_migration && !nativeDM && scope.src" class="views">
        <a-button size="small" :loading="viewsBusy" @click="loadViews">选择附加视图</a-button>
        <a-select v-if="views.length" v-model="viewNames" multiple allow-clear allow-search :max-tag-count="3" placeholder="仅评估所选视图">
          <a-option v-for="v in views" :key="v" :value="v">{{ v }}</a-option>
        </a-select>
        <p v-else>视图需显式选择，正式迁移时单独提交。</p>
      </div>
    </section>
    <a-alert type="warning">评估只读，不写入业务库或安装扩展。报告按表汇总通过结果，单独列出风险和未检查项。部分专用预检和可选的特殊值检查可能扫描表。</a-alert>
    <div class="actions">
      <span>支持 {{ pairs.length }} 个独立评估方向</span>
      <a-button type="primary" :loading="busy" :disabled="!canStart" @click="submit">开始评估</a-button>
    </div>
  </div>
</template>
<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { listConnections, listConnectionDatabases, listConnectionSchemas, listConnectionViews, type Connection } from '@/api/connections'
import { getSupportedPairs, type SupportedPair, type MongoWriteMode } from '@/api/migration'
import type { AssessmentConfig } from '@/api/assessment'
import { getDbTypeColor, getDbTypeLabel } from '@/utils/dbType'
import { assessmentModes, assessmentContents, mongoModes } from '@/utils/assessment'
import { applyTargetMigrationDefaults, charLengthOptions } from '@/utils/migrationOptions'
import { isOracleToPostgresFamily, isPostgresDatabase } from '@/utils/connectionDatabase'
import CharLengthScale from '@/components/CharLengthScale.vue'

defineProps<{ busy: boolean }>()
const emit = defineEmits<{ start: [config: AssessmentConfig] }>()
const sides = ['src', 'dst'] as const
type Side = typeof sides[number]
const loading = ref(false)
const loadError = ref('')
const connections = ref<Connection[]>([])
const pairs = ref<SupportedPair[]>([])
const ids = reactive<Partial<Record<Side, number>>>({})
const schemas = reactive<Record<Side, string[]>>({ src: [], dst: [] })
const scope = reactive({ src: '', dst: '' })
const reading = reactive({ src: false, dst: false })
const errors = reactive({ src: '', dst: '' })
const request = { src: 0, dst: 0 }
const selected = computed(() => ({
  src: connections.value.find(c => c.id === ids.src),
  dst: connections.value.find(c => c.id === ids.dst),
}))
const options = computed(() => ({
  src: connections.value.filter(c => pairs.value.some(p => p.source === c.db_type)),
  dst: connections.value.filter(c => pairs.value.some(p => p.source === selected.value.src?.db_type && p.target === c.db_type)),
}))
const pair = computed(() => pairs.value.find(p => p.source === selected.value.src?.db_type && p.target === selected.value.dst?.db_type))
const nativeDM = computed(() => pair.value?.source === 'dameng' && pair.value.target === 'dameng')
const nativeMySQL = computed(() => pair.value?.source === 'mysql' && pair.value.target === 'mysql')
const pgPair = computed(() => isPostgresDatabase(pair.value?.source ?? '') && isPostgresDatabase(pair.value?.target ?? ''))
const mongo = computed(() => pair.value?.target === 'mongodb')
const mode = ref<AssessmentConfig['migrate_mode']>('all')
const filter = ref('')
const content = ref<AssessmentConfig['migrate_content']>('both')
const writeMode = ref<MongoWriteMode>('protect')
const mapping = reactive({ lowerCaseNames: false, changeOwner: false })
const triggers = ref(false)
const routines = ref(false)
const overwrite = ref(false)
const charInLength = ref(false)
const useNvarchar2 = ref(false)
const distributed = ref(false)
const views = ref<string[]>([])
const viewsBusy = ref(false)
const viewNames = ref<string[]>([])
let viewRequest = 0
const withSchema = computed(() => content.value !== 'data_only')
const charLengthMultiplier = ref('1')
const scaleFixedChar = ref(false)
const canScaleCharLength = computed(() => withSchema.value && isOracleToPostgresFamily(pair.value?.source, pair.value?.target))
const charScaleOptions = computed(() => canScaleCharLength.value
  ? charLengthOptions(charLengthMultiplier.value, scaleFixedChar.value, charInLength.value || useNvarchar2.value)
  : {})
watch([canScaleCharLength, () => ids.src, () => ids.dst], () => {
  charLengthMultiplier.value = '1'
  scaleFixedChar.value = false
}, { flush: 'sync' })
const scanSpecialValues = ref(false)
const canScan = computed(() => content.value !== 'schema_only' && !mongo.value && !nativeMySQL.value &&
  (pair.value?.source === 'mysql' || isPostgresDatabase(pair.value?.source ?? '')))
const allowOwner = computed(() => withSchema.value && !nativeMySQL.value && !nativeDM.value && !!pair.value &&
  !['xugu', 'oracle', 'sqlserver', 'mongodb'].includes(pair.value.target) &&
  !(pair.value.source === 'oscar' && ['mysql', 'dameng'].includes(pair.value.target)))
const canStart = computed(() => !!pair.value && !!scope.src && !!scope.dst && !reading.src && !reading.dst &&
  !viewsBusy.value && charScaleOptions.value !== null && (mode.value === 'all' || filter.value.split(',').every(s => s.trim())))

async function loadConnections() {
  loading.value = true
  loadError.value = ''
  try {
    const [list, supported] = await Promise.all([listConnections(), getSupportedPairs()])
    connections.value = list.data ?? []
    pairs.value = (supported.data ?? []).filter(pair => pair.supports_assessment ?? (pair.target !== 'gbase8a'))
  } catch {
    loadError.value = '无法读取连接或支持的迁移方向'
  } finally {
    loading.value = false
  }
}
onMounted(loadConnections)
function usesCatalog(side: Side) {
  const type = selected.value[side]?.db_type
  return type === 'mysql' || (side === 'src' ? type === 'sqlserver' : type === 'mongodb')
}
async function loadScope(side: Side) {
  const ticket = ++request[side]
  scope[side] = ''
  schemas[side] = []
  errors[side] = ''
  reading[side] = false
  const conn = selected.value[side]
  if (!conn) return
  if (usesCatalog(side)) {
    scope[side] = conn.database
    if (!conn.database) errors[side] = '请先在连接管理中设置数据库'
    return
  }
  reading[side] = true
  try {
    const res = await (side === 'src' ? listConnectionDatabases(conn.id) : listConnectionSchemas(conn.id))
    if (ticket !== request[side]) return
    const values = res.data ?? []
    schemas[side] = values
    if (!values.length) errors[side] = '连接未返回可用的 Schema'
    else if (values.length === 1) scope[side] = values[0]
    else if (conn.db_type === 'sqlserver' && values.includes('dbo')) scope[side] = 'dbo'
  } catch {
    if (ticket === request[side]) errors[side] = '读取 Schema 失败，请检查连接与权限'
  } finally {
    if (ticket === request[side]) reading[side] = false
  }
}
watch(() => ids.src, () => {
  ids.dst = undefined
  void loadScope('src')
})
watch(() => ids.dst, () => { void loadScope('dst') })
watch([() => ids.src, () => scope.src, () => ids.dst], () => {
  viewRequest++
  scanSpecialValues.value = false
  viewsBusy.value = false
  views.value = []
  viewNames.value = []
})
watch([() => ids.src, () => ids.dst], () => {
  if (!pair.value) return
  if (mongo.value || nativeDM.value) content.value = 'both'
  if (nativeDM.value) mode.value = 'all'
  overwrite.value = false
  distributed.value = false
  writeMode.value = 'protect'
  useNvarchar2.value = false
  charInLength.value = !nativeDM.value && ['dameng', 'oracle'].includes(pair.value.target)
  applyTargetMigrationDefaults(mapping, pair.value.target)
  if (nativeDM.value || mongo.value || nativeMySQL.value || pgPair.value) {
    mapping.changeOwner = false
    mapping.lowerCaseNames = false
  }
})
watch([pair, content], () => {
  triggers.value = !!pair.value?.supports_triggers && withSchema.value &&
    (pair.value.source === 'mysql' || pgPair.value || nativeDM.value)
  routines.value = !!pair.value?.supports_routines && withSchema.value && !nativeDM.value
  if (!withSchema.value) overwrite.value = false
})

async function loadViews() {
  if (!ids.src || !scope.src) return
  const ticket = ++viewRequest
  viewsBusy.value = true
  try {
    const res = await listConnectionViews(ids.src, scope.src, pair.value?.target)
    if (ticket !== viewRequest) return
    views.value = res.data ?? []
    viewNames.value = viewNames.value.filter(v => views.value.includes(v))
    if (!views.value.length) Message.info('当前范围没有可选视图')
  } catch {
    if (ticket === viewRequest) Message.error('无法加载视图，请核对目录权限')
  } finally {
    if (ticket === viewRequest) viewsBusy.value = false
  }
}

function submit() {
  if (!canStart.value || !selected.value.src || !selected.value.dst) return
  emit('start', {
    src_conn_id: selected.value.src.id, dst_conn_id: selected.value.dst.id,
    source_catalog: selected.value.src.database, target_catalog: selected.value.dst.database,
    src_database: scope.src, target_schema: mongo.value ? '' : scope.dst,
    migrate_mode: mode.value, table_filter: mode.value === 'all' ? '' : filter.value.trim(),
    migrate_content: content.value, overwrite_existing: overwrite.value,
    lower_case_names: mapping.lowerCaseNames, change_owner: allowOwner.value && mapping.changeOwner,
    char_in_length: charInLength.value, use_nvarchar2: withSchema.value && useNvarchar2.value,
    ...charScaleOptions.value,
    distributed: withSchema.value && distributed.value,
    migrate_triggers: triggers.value, migrate_routines: routines.value,
    mongo_write_mode: mongo.value ? writeMode.value : undefined,
    view_names: viewNames.value.length ? [...viewNames.value] : undefined,
    scan_special_values: canScan.value && scanSpecialValues.value,
  })
}
</script>
<style scoped>
.assessment-form { display: grid; gap: 16px; }
.connections, .fields { display: grid; grid-template-columns: repeat(2,minmax(0,1fr)); gap: 16px; }
.panel { padding: 20px 22px; border: 1px solid var(--color-border-2); border-radius: 8px; background: var(--color-bg-2); display: grid; gap: 16px; align-content: start; }
h3 { display: flex; align-items: center; gap: 10px; margin: 0; font-size: 16px; }
label { display: grid; gap: 8px; min-width: 0; color: var(--color-text-2); }
p, small, .actions { margin: 0; color: var(--color-text-3); font-size: 13px; overflow-wrap: anywhere; }
small { color: rgb(var(--danger-6)); }
.views, .checks, .actions { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.views .arco-select { flex: 1; min-width: 200px; }
.actions { justify-content: space-between; }
@media(max-width:1130px) { .connections { grid-template-columns: 1fr } }
@media(max-width:700px) { .fields { grid-template-columns: 1fr } }
</style>
