<template>
  <div class="schema-workspace">
    <section v-if="plan && !editingScope" class="schema-surface route-summary" aria-label="当前比对范围">
      <div class="route-path">
        <template v-for="side in sides" :key="side.key">
          <icon-arrow-right v-if="side.key === 'target'" class="route-arrow" aria-hidden="true" />
          <div v-if="chosenConnections[side.key]" class="route-end">
            <span class="muted">{{ side.title }}</span>
            <a-tag :color="getDbTypeColor(chosenConnections[side.key]!.db_type)" size="small">
              {{ getDbTypeLabel(chosenConnections[side.key]!.db_type) }}
            </a-tag>
            <strong :title="chosenConnections[side.key]?.name">{{ chosenConnections[side.key]?.name }}</strong>
            <span class="separator">/</span>
            <code :title="scopeName(side.key)">{{ scopeName(side.key) }}</code>
          </div>
        </template>
      </div>
      <div class="schema-actions route-controls">
        <span v-if="damengVastbase" class="muted">{{ caseModeLabel }}</span>
        <span class="muted">{{ form.tables.length ? '指定 ' + selectedTableCount + ' 张表' : '全部表' }}</span>
        <a-button :disabled="busy" @click="editingScope = true">
          <template #icon><icon-settings /></template>
          调整范围
        </a-button>
        <a-button type="primary" :disabled="!canCompare" @click="runCompare">
          <template #icon><icon-refresh /></template>
          重新比对
        </a-button>
      </div>
    </section>
    <section v-else class="schema-surface scope-form" aria-label="比对范围">
      <a-alert v-if="setupError" type="error" class="schema-notice">
        {{ setupError }}
        <a-button type="text" size="small" @click="loadSetup">重新加载</a-button>
      </a-alert>
      <a-form :model="form" layout="vertical" :disabled="busy || initializing" @submit="runCompare">
        <div class="schema-route">
          <div v-for="side in sides" :key="side.key" class="schema-side">
            <header class="side-heading">
              <h2><icon-storage aria-hidden="true" />{{ side.title }}</h2>
              <a-tag v-if="chosenConnections[side.key]" :color="getDbTypeColor(chosenConnections[side.key]!.db_type)" size="small">
                {{ getDbTypeLabel(chosenConnections[side.key]!.db_type) }}
              </a-tag>
            </header>
            <a-form-item label="连接" required>
              <a-select
                :model-value="form[side.key].connectionId || undefined"
                :disabled="side.key === 'target' && !sourceConnection"
                :loading="initializing"
                :placeholder="side.key === 'target' && !sourceConnection ? '请先选择源库连接' : '选择数据库连接'"
                allow-search
                allow-clear
                @change="value => selectConnection(side.key, typeof value === 'number' ? value : undefined)"
              >
                <a-option v-for="conn in sideConnections[side.key]" :key="conn.id" :value="conn.id" :label="conn.name">
                  <a-tag :color="getDbTypeColor(conn.db_type)" size="small">{{ getDbTypeLabel(conn.db_type) }}</a-tag>
                  {{ conn.name }}<span v-if="conn.env" class="connection-env"> · {{ conn.env }}</span>
                </a-option>
              </a-select>
            </a-form-item>
            <div class="scope-fields">
              <a-form-item v-if="!isDameng(side.key)" label="数据库" required>
                <a-select
                  :model-value="form[side.key].catalog || undefined"
                  :options="lists[side.key].catalogs.names"
                  :loading="lists[side.key].catalogs.loading"
                  :disabled="!chosenConnections[side.key]"
                  :placeholder="chosenConnections[side.key] ? '选择或输入数据库' : '请先选择连接'"
                  allow-search allow-clear allow-create
                  @change="selectCatalog(side.key, String($event || ''))"
                />
              </a-form-item>
              <a-form-item v-if="!isMySQL(side.key)" label="Schema" required>
                <a-select
                  :model-value="form[side.key].namespace || undefined"
                  :options="lists[side.key].schemas.names"
                  :loading="lists[side.key].schemas.loading"
                  :disabled="!hasDatabase(side.key)"
                  :placeholder="hasDatabase(side.key) ? '选择或输入 Schema' : '请先选择数据库'"
                  allow-search allow-clear allow-create
                  @change="form[side.key].namespace = String($event || '')"
                />
              </a-form-item>
            </div>
            <p v-if="chosenConnections[side.key]" class="connection-meta">
              <span>{{ chosenConnections[side.key]?.host }}:{{ chosenConnections[side.key]?.port }}</span>
              <span>{{ chosenConnections[side.key]?.username }}</span>
            </p>
            <a-alert v-if="lists[side.key].catalogs.error" type="warning">
              {{ lists[side.key].catalogs.error }}
              <a-button type="text" size="small" @click="loadCatalogs(side.key)">重试</a-button>
            </a-alert>
            <a-alert v-if="lists[side.key].schemas.error" type="warning">
              {{ lists[side.key].schemas.error }}
              <a-button type="text" size="small" @click="loadNamespaces(side.key)">重试</a-button>
            </a-alert>
          </div>
          <span class="direction" aria-hidden="true"><icon-arrow-right /></span>
        </div>

        <a-form-item label="指定表">
          <a-select
            v-model="form.tables"
            v-model:input-value="form.tableInput"
            :options="tableList.names"
            :loading="tableList.loading"
            :disabled="!form.source.namespace"
            :allow-search="{ retainInputValue: true }"
            :max-tag-count="8"
            :virtual-list-props="tableList.names.length > 100 ? { height: 220 } : undefined"
            :placeholder="form.source.namespace ? '留空比对全部表，搜索或输入表名后按回车添加' : '请先选择源库范围'"
            multiple allow-clear allow-create
            @change="form.tableInput = ''"
            @blur="commitTableInput"
          />
          <template v-if="tableList.error" #extra>
            {{ tableList.error }}
            <a-button type="text" size="small" @click="loadTables">重试</a-button>
          </template>
        </a-form-item>
        <a-form-item v-if="preserveCaseAllowed || damengTarget" label="结构映射">
          <a-space wrap>
            <a-checkbox v-if="preserveCaseAllowed" v-model="form.preserveCase">
              {{ damengVastbase ? '严格区分大小写' : '保留源对象名称大小写' }}
            </a-checkbox>
            <template v-if="damengTarget">
              <a-checkbox v-model="form.charInLength">字符长度使用 CHAR 单位</a-checkbox>
              <a-checkbox v-model="form.useNvarchar2">使用 NVARCHAR</a-checkbox>
              <span v-if="!damengVastbase" class="muted">达梦对象名称按大写比对。</span>
            </template>
          </a-space>
          <template v-if="damengVastbase" #extra>{{ caseModeHint }}</template>
        </a-form-item>

        <div class="schema-actions scope-actions">
          <span v-if="sameScope" class="muted">请选择不同的源端和目标端范围。</span>
          <a-button v-if="plan" :disabled="busy" @click="editingScope = false">收起配置</a-button>
          <a-button type="primary" html-type="submit" :loading="comparing" :disabled="!canCompare">
            <template #icon><icon-search /></template>
            {{ plan || applyResults.length ? '重新比对' : '开始比对' }}
          </a-button>
        </div>
      </a-form>
    </section>

    <a-alert v-if="compareError" type="error">{{ compareError }}</a-alert>

    <a-alert v-if="planUsed" type="info">本次预览已提交。下方为应用前的结构，重新比对可查看目标库的最新结构。</a-alert>
    <a-alert v-else-if="expired" type="warning">比对结果已过期，请重新比对。</a-alert>
    <a-alert v-if="applyError" type="error">{{ applyError }}</a-alert>

    <section v-if="applyResults.length" class="schema-surface" aria-label="应用结果">
      <div class="schema-heading">
        <h2>应用结果</h2>
        <div class="status-counts">
          <span class="success">成功 <b>{{ appliedCount }}</b></span>
          <span :class="{ failure: failedCount }">失败 <b>{{ failedCount }}</b></span>
          <span>跳过 <b>{{ skippedCount }}</b></span>
          <span :class="{ pending: unknownCount }">待核实 <b>{{ unknownCount }}</b></span>
        </div>
      </div>
      <a-table :data="applyResults" row-key="id" :pagination="{ pageSize: 10, showPageSize: false, showTotal: true }" :scroll="{ x: 680 }" size="small">
        <template #columns>
          <a-table-column title="表" :width="160">
            <template #cell="{ record }"><code>{{ record.table }}</code></template>
          </a-table-column>
          <a-table-column title="对象" :width="140">
            <template #cell="{ record }"><code>{{ record.object || '—' }}</code></template>
          </a-table-column>
          <a-table-column title="差异类型" :width="140">
            <template #cell="{ record }">{{ kindLabel(record.kind) }}</template>
          </a-table-column>
          <a-table-column title="执行状态" :width="100">
            <template #cell="{ record }">
              <a-tag size="small" :color="resultBadge(record.status).color">{{ resultBadge(record.status).label }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="原因" data-index="error" />
        </template>
      </a-table>
    </section>

    <SchemaComparison
      v-if="plan?.tables?.length"
      :tables="plan.tables"
      :source-label="getDbTypeLabel(sourceConnection?.db_type ?? '')"
      :target-label="getDbTypeLabel(targetConnection?.db_type ?? '')"
      :total-changes="rows.length"
      :selected-count="selectedChanges.length"
      @changes="openChangeList"
    />
    <section v-else-if="plan" class="schema-surface">
      <a-button v-if="rows.length" @click="openChangeList()">变更清单（{{ rows.length }}）</a-button>
      <a-empty v-else description="所选范围内没有可比对的表" />
    </section>

    <a-drawer
      v-model:visible="listVisible"
      width="min(1080px, 96vw)"
      title="变更清单"
      :footer="false"
    >
      <div class="schema-heading list-summary">
        <div class="status-counts">
          <h2>全部变更 {{ rows.length }} 项</h2>
          <span class="success">可应用 <b>{{ applicableCount }}</b></span>
          <span class="pending">需人工处理 <b>{{ rows.length - applicableCount }}</b></span>
        </div>
        <div v-if="applicableCount" class="schema-actions">
          <span class="muted">跨表已选 <b>{{ selectedChanges.length }}</b> 项</span>
          <a-button type="primary" :disabled="!canPreview" @click="openPreview">
            <template #icon><icon-eye /></template>
            预览并应用（{{ selectedChanges.length }}）
          </a-button>
        </div>
      </div>
      <a-alert v-if="planUsed" type="info" class="schema-notice">本次预览已提交。重新比对可查看目标库的最新结构。</a-alert>
      <a-alert v-else-if="expired" type="warning" class="schema-notice">比对结果已过期，请重新比对。</a-alert>
      <a-empty v-if="!rows.length" description="所选范围内未发现表结构差异" />
      <template v-else>
        <div class="schema-filters">
          <a-radio-group v-if="listTable" v-model="listScope" type="button" aria-label="变更范围" @change="clearListFilters">
            <a-radio value="current">当前表</a-radio>
            <a-radio value="all">全部表</a-radio>
          </a-radio-group>
          <a-input v-model="search" placeholder="搜索表名或对象名" allow-clear aria-label="搜索表名或对象名">
            <template #prefix><icon-search /></template>
          </a-input>
          <a-select v-model="statusFilter" aria-label="筛选差异状态">
            <a-option value="all">全部状态</a-option>
            <a-option value="applicable">可应用</a-option>
            <a-option value="manual">需人工处理</a-option>
          </a-select>
          <a-button v-if="selectedKeys.length" size="small" :disabled="busy" @click="selectedKeys = []">清除选择</a-button>
        </div>
        <div v-if="listTable && listScope === 'current'" class="schema-filters list-focus">
          <strong class="list-name"><icon-storage aria-hidden="true" />{{ listTable.source_name || listTable.target_name || listTable.expected_name }}</strong>
          <template v-if="focusedIDs.length">
            <a-tag color="arcoblue" size="small">仅显示关联变更</a-tag>
            <a-button type="text" size="small" @click="clearListFilters">查看本表全部</a-button>
          </template>
          <span class="muted">当前显示 {{ visibleRows.length }} 项</span>
        </div>
        <a-alert v-if="missingDependencies.length" type="warning" class="schema-notice">
          还需选择 <strong>{{ missingDependencies.length }} 项前置差异</strong>。可在差异详情中核对前置项。
          <a-button size="small" :disabled="busy" @click="selectDependencies">一并选中前置差异</a-button>
        </a-alert>
        <a-table
          v-model:selected-keys="selectedKeys"
          :row-selection="planUsed || expired ? undefined : { type: 'checkbox', onlyCurrent: false, showCheckedAll: true }"
          :data="visibleRows"
          row-key="id"
          :pagination="{ current: page, pageSize: 10, showPageSize: false, showTotal: true }"
          :scroll="{ x: 840 }"
          size="small"
          @page-change="page = $event"
        >
          <template #columns>
            <a-table-column title="表" :width="180">
              <template #cell="{ record }"><code>{{ record.table }}</code></template>
            </a-table-column>
            <a-table-column title="对象" :width="150">
              <template #cell="{ record }"><code>{{ record.object || '—' }}</code></template>
            </a-table-column>
            <a-table-column title="差异类型" :width="140">
              <template #cell="{ record }">{{ kindLabel(record.kind) }}</template>
            </a-table-column>
            <a-table-column title="处理方式" :width="130">
              <template #cell="{ record }">
                <a-tag size="small" :color="record.status === 'applicable' ? 'green' : 'orange'">{{ record.status === 'applicable' ? '可应用' : '需人工处理' }}</a-tag>
              </template>
            </a-table-column>
            <a-table-column title="说明" data-index="reason" />
            <a-table-column title="操作" :width="85">
              <template #cell="{ record }">
                <a-button type="text" size="small" @click="openDetails(record)">详情</a-button>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>
    </a-drawer>

    <a-drawer
      v-model:visible="detailVisible"
      :width="detailWidth"
      title="差异详情"
      :footer="false"
      @close="activeChange = null"
    >
      <template v-if="activeChange">
        <div class="schema-heading">
          <h2 class="list-name">{{ changeTitle(activeChange) }}</h2>
          <a-tag size="small" :color="activeChange.status === 'applicable' ? 'green' : 'orange'">{{ kindLabel(activeChange.kind) }}</a-tag>
        </div>
        <a-alert v-if="activeChange.reason" :type="activeChange.status === 'manual' ? 'warning' : 'info'" class="schema-notice">{{ activeChange.reason }}</a-alert>
        <p v-if="activeChange.depends_on?.length" class="notice-detail">依赖 <code>{{ activeChange.depends_on.map(dependencyLabel).join('、') }}</code></p>
        <div class="schema-definitions">
          <div v-for="definition in definitions" :key="definition.label">
            <h3>{{ definition.label }}</h3>
            <pre>{{ definition.value }}</pre>
          </div>
        </div>
        <template v-if="activeChange.sql?.length">
          <div class="schema-heading sql-heading">
            <h3><icon-code aria-hidden="true" />目标库 DDL</h3>
            <a-button size="small" @click="copySQL(activeChange.sql)"><template #icon><icon-copy /></template>复制 SQL</a-button>
          </div>
          <pre>{{ sqlText(activeChange.sql) }}</pre>
        </template>
      </template>
    </a-drawer>

    <a-modal
      v-model:visible="previewVisible"
      :width="detailWidth"
      title="确认应用到目标库"
      :mask-closable="false"
      :closable="!applying"
      :esc-to-close="!applying"
      :footer="false"
    >
      <div v-if="targetConnection" class="preview-target">
        <div class="route-end">
          <icon-storage aria-hidden="true" />
          <strong>{{ targetConnection.name }}</strong>
          <a-tag size="small" :color="getDbTypeColor(targetConnection.db_type)">{{ getDbTypeLabel(targetConnection.db_type) }}</a-tag>
          <a-tag v-if="targetConnection.env" size="small">{{ targetConnection.env }}</a-tag>
        </div>
        <code>{{ targetConnection.host }}:{{ targetConnection.port }}</code>
        <code>{{ scopeName('target') }}</code>
        <span v-if="damengVastbase" class="muted">{{ caseModeLabel }}</span>
      </div>
      <p class="notice-detail">将按下列顺序执行 <strong>{{ selectedChanges.length }} 项差异</strong>。请核对目标库及 DDL。</p>
      <a-alert v-if="expired" type="warning" class="schema-notice">比对结果已过期，请重新比对。</a-alert>
      <a-table class="sql-preview" table-layout-fixed :data="selectedChanges" row-key="id" :pagination="{ pageSize: 10, showPageSize: false, showTotal: true }" size="small">
        <template #columns>
          <a-table-column title="差异">
            <template #cell="{ record }">
              <strong class="list-name">{{ changeTitle(record) }}</strong>
              <div class="muted">{{ kindLabel(record.kind) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="执行 SQL">
            <template #cell="{ record }"><pre>{{ sqlText(record.sql) }}</pre></template>
          </a-table-column>
        </template>
      </a-table>
      <div class="preview-actions">
        <a-button type="text" :disabled="applying" @click="copySQL(selectedChanges.flatMap(change => change.sql ?? []))"><template #icon><icon-copy /></template>复制全部 SQL</a-button>
        <div class="schema-actions">
          <a-button :disabled="applying" @click="previewVisible = false">取消</a-button>
          <a-button type="primary" :loading="applying" :disabled="!canPreview" @click="runApply">确认应用</a-button>
        </div>
      </div>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import SchemaComparison from '@/components/SchemaComparison.vue'
import { listConnections, type Connection } from '@/api/connections'
import { listQueryCatalogs, listQueryNamespaces } from '@/api/query'
import {
  applySchemaChanges, compareSchema, getSchemaComparePairs, listSchemaCompareTables,
  type SchemaApplyResult, type SchemaChange, type SchemaComparePair, type SchemaComparePlan, type SchemaTableComparison,
} from '@/api/schema'
import { copyText } from '@/utils/clipboard'
import { isPostgresDatabase } from '@/utils/connectionDatabase'
import { getDbTypeColor, getDbTypeLabel } from '@/utils/dbType'

const sides = [{ key: 'source', title: '源库' }, { key: 'target', title: '目标库' }] as const
type Side = typeof sides[number]['key']
const emptyScope = () => ({ connectionId: 0, catalog: '', namespace: '' })
const form = reactive({
  source: emptyScope(),
  target: emptyScope(),
  tables: [] as string[],
  tableInput: '',
  preserveCase: false,
  charInLength: false,
  useNvarchar2: false,
})
const nameList = () => ({ names: [] as string[], loading: false, error: '' })
const scopeLists = () => ({ catalogs: nameList(), schemas: nameList() })
const lists = reactive({ source: scopeLists(), target: scopeLists() })
const tableList = ref(nameList())
const connections = ref<Connection[]>([])
const pairs = ref<SchemaComparePair[]>([])
const initializing = ref(false)
const setupError = ref('')
const compareError = ref('')
const applyError = ref('')
const comparing = ref(false)
const applying = ref(false)
const activeChange = ref<SchemaChange | null>(null)
const detailVisible = ref(false)
const plan = shallowRef<SchemaComparePlan | null>(null)
const editingScope = ref(false)
const listVisible = ref(false)
const listTable = shallowRef<SchemaTableComparison>()
const listScope = ref<'current' | 'all'>('all')
const focusedIDs = ref<string[]>([])
const planUsed = ref(false)
const clock = ref(Date.now())
const selectedKeys = ref<(number | string)[]>([])
const search = ref('')
const statusFilter = ref('all')
const page = ref(1)
const previewVisible = ref(false)
const applyResults = ref<SchemaApplyResult[]>([])
const detailWidth = 'min(860px, 96vw)'

const sourceConnection = computed(() => connections.value.find(conn => conn.id === form.source.connectionId))
const targetConnection = computed(() => connections.value.find(conn => conn.id === form.target.connectionId))
const chosenConnections = computed(() => ({ source: sourceConnection.value, target: targetConnection.value }))
const sideConnections = computed(() => ({
  source: connections.value.filter(conn => pairs.value.some(pair => pair.source === conn.db_type)),
  target: connections.value.filter(conn => pairs.value.some(pair => pair.source === sourceConnection.value?.db_type && pair.target === conn.db_type)),
}))
const isDameng = (side: Side) => chosenConnections.value[side]?.db_type === 'dameng'
const isMySQL = (side: Side) => chosenConnections.value[side]?.db_type === 'mysql'
const hasDatabase = (side: Side) => isDameng(side) || !!form[side].catalog
function scopeName(side: Side) {
  const { catalog, namespace } = form[side]
  return isMySQL(side) || isDameng(side) ? namespace : `${catalog} / ${namespace}`
}
function endpoint(side: Side) {
  const { connectionId, catalog, namespace } = form[side]
  return { connection_id: connectionId, catalog: catalog || undefined, namespace }
}
const damengTarget = computed(() => isDameng('target'))
const damengVastbase = computed(() =>
  (sourceConnection.value?.db_type === 'dameng' && targetConnection.value?.db_type === 'vastbase') ||
  (sourceConnection.value?.db_type === 'vastbase' && damengTarget.value))
const preserveCaseAllowed = computed(() => damengVastbase.value ||
  (sourceConnection.value?.db_type === 'mysql' && isPostgresDatabase(targetConnection.value?.db_type ?? '')))
const selectedTableCount = computed(() => {
  if (!damengVastbase.value || form.preserveCase) return form.tables.length
  return new Set(form.tables.map(name => damengTarget.value ? name.toUpperCase() : name.toLowerCase())).size
})
const caseModeLabel = computed(() => form.preserveCase ? '表名和字段名区分大小写' : '表名和字段名忽略大小写')
const caseModeHint = computed(() => {
  const naming = form.preserveCase ? '保留源库原名' : damengTarget.value ? '使用大写' : '使用小写'
  return `${caseModeLabel.value}。新建表和字段${naming}，已有表和字段使用目标库中的实际名称。`
})
const sameScope = computed(() => !!form.source.namespace && form.source.connectionId === form.target.connectionId &&
  form.source.catalog === form.target.catalog && form.source.namespace === form.target.namespace)
const busy = computed(() => comparing.value || applying.value)
const canCompare = computed(() => !!sourceConnection.value && sideConnections.value.target.some(conn => conn.id === form.target.connectionId) &&
  sides.every(({ key }) => hasDatabase(key) && form[key].namespace) && !sameScope.value && !busy.value)
const rows = computed(() => (plan.value?.changes ?? []).map(change => ({ ...change, disabled: change.status !== 'applicable' })))
const applicableCount = computed(() => rows.value.filter(row => !row.disabled).length)
const changeById = computed(() => new Map(rows.value.map(row => [row.id, row])))
const expired = computed(() => !!plan.value && Date.parse(plan.value.expires_at) <= clock.value)
const visibleRows = computed(() => {
  const needle = search.value.trim().toLocaleLowerCase()
  const ids = listScope.value === 'current' && listTable.value
    ? new Set(focusedIDs.value.length ? focusedIDs.value : listTable.value.change_ids)
    : null
  return rows.value.filter(row => (!ids || ids.has(row.id)) && (statusFilter.value === 'all' || row.status === statusFilter.value)
    && (row.table.toLocaleLowerCase().includes(needle) || row.object?.toLocaleLowerCase().includes(needle)))
})
const selectedChanges = computed(() => {
  const selected = new Set(selectedKeys.value)
  return rows.value.filter(row => !row.disabled && selected.has(row.id))
    .sort((left, right) => executionOrder(left) - executionOrder(right))
})
const missingDependencies = computed(() => {
  const selected = new Set(selectedChanges.value.map(change => change.id))
  const missing = new Set<string>()
  const pending = selectedChanges.value.flatMap(change => change.depends_on ?? [])
  for (const id of pending) {
    if (selected.has(id) || missing.has(id)) continue
    missing.add(id)
    pending.push(...(changeById.value.get(id)?.depends_on ?? []))
  }
  return [...missing]
})
const canPreview = computed(() => !!plan.value?.plan_id && !!selectedChanges.value.length && !missingDependencies.value.length && !busy.value && !expired.value && !planUsed.value)
const definitions = computed(() => [
  { label: '源库定义', value: formatDefinition(activeChange.value?.source) },
  { label: '预期目标定义', value: formatDefinition(activeChange.value?.expected) },
  { label: '当前目标定义', value: formatDefinition(activeChange.value?.target) },
])
const appliedCount = computed(() => applyResults.value.filter(result => result.status === 'applied').length)
const failedCount = computed(() => applyResults.value.filter(result => result.status === 'failed').length)
const skippedCount = computed(() => applyResults.value.filter(result => result.status === 'skipped').length)
const unknownCount = computed(() => applyResults.value.length - appliedCount.value - failedCount.value - skippedCount.value)

watch([search, statusFilter, focusedIDs], () => { page.value = 1 })
watch(damengVastbase, () => { form.preserveCase = false }, { flush: 'sync' })
watch(form, invalidatePlan, { flush: 'sync' })
watch(() => form.source, () => {
  if (form.tables.length || form.tableInput) {
    form.tables = []
    form.tableInput = ''
    Message.info('已清空指定表，当前将比对全部表')
  }
  tableList.value = nameList()
  if (form.source.namespace) void loadTables()
}, { deep: true, flush: 'sync' })

let timer: ReturnType<typeof setInterval>
onMounted(() => {
  void loadSetup()
  timer = setInterval(() => { clock.value = Date.now() }, 1000)
})
onBeforeUnmount(() => clearInterval(timer))

async function loadSetup() {
  initializing.value = true
  setupError.value = ''
  try {
    const [connectionResponse, pairResponse] = await Promise.all([listConnections(), getSchemaComparePairs()])
    connections.value = connectionResponse.data ?? []
    pairs.value = pairResponse.data ?? []
    if (!sideConnections.value.source.length) setupError.value = '没有可用于结构比对的源库连接，请先在连接管理中添加受支持的连接。'
  } catch (error) {
    setupError.value = messageFor(error, '加载连接或支持的组合失败')
  } finally {
    initializing.value = false
  }
}

async function selectConnection(side: Side, id = 0) {
  if (form[side].connectionId === id) return
  const conn = connections.value.find(item => item.id === id)
  const catalog = conn?.db_type === 'dameng' ? '' : conn?.database || ''
  form[side] = { connectionId: id, catalog, namespace: conn?.db_type === 'mysql' ? catalog : '' }
  lists[side] = scopeLists()
  if (side === 'source' && !sideConnections.value.target.some(conn => conn.id === form.target.connectionId)) {
    void selectConnection('target')
  }
  if (conn) await Promise.all([loadCatalogs(side), loadNamespaces(side)])
}

// Each scope owns its lists. Replacing a list detaches any pending response for the old scope.
async function loadNames(list: ReturnType<typeof nameList>, label: string, fetch: () => Promise<{ data: string[] }>) {
  if (list.loading) return
  list.loading = true
  list.error = ''
  try {
    const { data } = await fetch()
    list.names = data ?? []
  } catch (error) {
    list.error = messageFor(error, `${label}列表加载失败`) + '，可手动输入'
  } finally {
    list.loading = false
  }
}

async function loadCatalogs(side: Side) {
  if (isDameng(side)) return
  const scope = form[side]
  const list = lists[side].catalogs
  await loadNames(list, '数据库', () => listQueryCatalogs(scope.connectionId))
  if (form[side] === scope && !scope.catalog && list.names.length === 1) {
    await selectCatalog(side, list.names[0])
  }
}

async function selectCatalog(side: Side, catalog: string) {
  if (catalog === form[side].catalog) return
  form[side] = { ...form[side], catalog, namespace: isMySQL(side) ? catalog : '' }
  lists[side].schemas = nameList()
  await loadNamespaces(side)
}

async function loadNamespaces(side: Side) {
  if (isMySQL(side) || !hasDatabase(side)) return
  const list = lists[side].schemas
  const { connectionId, catalog } = form[side]
  await loadNames(list, 'Schema', () => listQueryNamespaces(connectionId, catalog, 'schema_compare'))
  if (lists[side].schemas === list && !form[side].namespace && list.names.length === 1) {
    form[side].namespace = list.names[0]
  }
}

function loadTables() {
  return loadNames(tableList.value, '表', () => listSchemaCompareTables(endpoint('source')))
}

function clearListFilters() {
  focusedIDs.value = []
  search.value = ''
  statusFilter.value = 'all'
  page.value = 1
}

function openChangeList(table?: SchemaTableComparison, ids?: string[]) {
  clearListFilters()
  listTable.value = table
  listScope.value = table?.change_ids.length ? 'current' : 'all'
  focusedIDs.value = ids ?? []
  listVisible.value = true
}

let comparisonVersion = 0
function invalidatePlan() {
  comparisonVersion++
  plan.value = null
  planUsed.value = false
  editingScope.value = false
  listVisible.value = false
  listTable.value = undefined
  selectedKeys.value = []
  clearListFilters()
  activeChange.value = null
  detailVisible.value = false
  previewVisible.value = false
  applyResults.value = []
  compareError.value = ''
  applyError.value = ''
}

async function runCompare() {
  if (!canCompare.value || !sourceConnection.value || !targetConnection.value) return
  commitTableInput()
  const request = {
    source: endpoint('source'),
    target: endpoint('target'),
    tables: form.tables.length ? [...form.tables] : undefined,
    preserve_case: preserveCaseAllowed.value && form.preserveCase,
    char_in_length: damengTarget.value && form.charInLength,
    use_nvarchar2: damengTarget.value && form.useNvarchar2,
  }
  invalidatePlan()
  const version = comparisonVersion
  comparing.value = true
  try {
    const { data } = await compareSchema(request)
    if (version !== comparisonVersion) return
    clock.value = Date.now()
    plan.value = data
  } catch (error) {
    if (version === comparisonVersion) compareError.value = messageFor(error, '表结构比对失败')
  } finally {
    comparing.value = false
  }
}

function commitTableInput() {
  const name = form.tableInput
  if (name && !form.tables.includes(name)) form.tables.push(name)
  form.tableInput = ''
}

function selectDependencies() {
  const dependencies = missingDependencies.value.filter(id => changeById.value.get(id)?.status === 'applicable')
  selectedKeys.value = [...new Set([...selectedKeys.value, ...dependencies])]
}

function executionOrder(change: SchemaChange) {
  return change.execution_order ?? change.order ?? 0
}

function openDetails(change: SchemaChange) {
  activeChange.value = change
  detailVisible.value = true
}

function openPreview() {
  clock.value = Date.now()
  if (canPreview.value) previewVisible.value = true
}

async function runApply() {
  clock.value = Date.now()
  if (!canPreview.value || !plan.value || !previewVisible.value) return
  applying.value = true
  applyError.value = ''
  try {
    const { data } = await applySchemaChanges(plan.value.plan_id, selectedChanges.value.map(change => change.id))
    applyResults.value = data.results ?? []
  } catch (error) {
    applyError.value = messageFor(error, '应用请求未返回执行结果，请重新比对确认目标库结构')
  } finally {
    planUsed.value = true
    listVisible.value = false
    selectedKeys.value = []
    previewVisible.value = false
    applying.value = false
  }
}

const kindLabels: Record<string, string> = {
  table_missing: '目标缺表', table_extra: '目标额外表', table_unsupported: '结构待核查', table_definition: '表定义不同',
  column_missing: '目标缺列', column_extra: '目标额外列', column_definition: '列定义不同',
  primary: '主键不同', unique: '唯一约束不同', foreign: '外键不同', index: '索引不同', check: '检查约束待核查',
  table_comment: '表注释不同', column_comment: '列注释不同',
}

function kindLabel(kind: string) {
  return kindLabels[kind] ?? kind
}

function changeTitle(change: SchemaChange) {
  return change.object ? `${change.table} · ${change.object}` : change.table
}

function dependencyLabel(id: string) {
  const change = changeById.value.get(id)
  return change ? `${changeTitle(change)}（${kindLabel(change.kind)}）` : id
}

function formatDefinition(value: unknown) {
  if (value == null || value === '') return '—'
  return typeof value === 'string' ? value : JSON.stringify(value, null, 2)
}

function resultBadge(status: SchemaApplyResult['status']) {
  return {
    applied: { label: '已应用', color: 'green' },
    failed: { label: '失败', color: 'red' },
    skipped: { label: '已跳过', color: 'gray' },
    unknown: { label: '待核实', color: 'orange' },
  }[status]
}

function sqlText(statements?: string[]) {
  return (statements ?? []).map(statement => statement.trimEnd().endsWith(';') ? statement : `${statement};`).join('\n\n')
}

async function copySQL(statements?: string[]) {
  try {
    await copyText(sqlText(statements))
    Message.success('SQL 已复制')
  } catch {
    Message.error('复制 SQL 失败')
  }
}

function messageFor(error: unknown, fallback: string) {
  const response = (error as { response?: { data?: { error?: unknown } } } | undefined)?.response
  return typeof response?.data?.error === 'string' ? response.data.error : fallback
}
</script>

<style scoped>
.schema-workspace {
  display: grid; grid-template-columns: minmax(0, 1fr); gap: 12px; align-content: start;
  --font-mono: 'Fira Code', 'JetBrains Mono', ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace;
}
.schema-surface { padding: 18px; background: var(--bg-surface); border: 1px solid var(--border); border-radius: var(--radius-md); box-shadow: var(--shadow-sm); min-width: 0; }
.schema-actions, .preview-actions, .schema-heading, .schema-filters, .preview-target, .status-counts, .side-heading {
  display: flex; align-items: center; flex-wrap: wrap; gap: 10px;
}
.schema-heading, .preview-actions, .side-heading { justify-content: space-between; }
.schema-heading, .schema-filters, .schema-notice { margin-bottom: 12px; }
h2, h3 { margin: 0; font-size: 15px; line-height: 1.5; color: var(--fg-primary); overflow-wrap: anywhere; }
h3 { font-size: 13px; }
.muted, .connection-meta, .connection-env { color: var(--fg-muted); font-size: 12px; }
code, .list-name { font: 13px/1.55 var(--font-mono); overflow-wrap: anywhere; }
.list-name { font-weight: 600; }
.schema-actions :deep(.arco-btn) { font-size: 13px; border-radius: var(--radius-sm); padding-inline: 12px; }
.schema-actions :deep(.arco-btn-primary) {
  background: #15803d !important; border-color: #15803d !important; box-shadow: var(--shadow-sm) !important;
}
.schema-actions :deep(.arco-btn-primary:hover:not(:disabled)) { background: #166534 !important; }
.schema-actions :deep(.arco-btn-primary:disabled) {
  color: var(--fg-muted) !important; background: var(--bg-muted) !important; border-color: var(--border) !important; box-shadow: none !important;
}

/* Keep both endpoints readable when a connection or schema name is long. */
.route-summary, .route-path, .route-end { display: flex; align-items: center; min-width: 0; gap: 8px; }
.route-summary { container-type: inline-size; flex-wrap: wrap; gap: 10px 16px; padding: 10px 16px; }
.route-path { flex: 1 1 420px; gap: 14px; }
.route-end { color: var(--fg-primary); font-size: 13px; }
.route-path .route-end > :not(strong, code) { flex: none; }
.route-path strong, .route-path code { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.route-path code { color: var(--fg-secondary); }
.route-arrow { flex: none; font-size: 17px; color: #15803d; }
.separator { color: var(--border-strong); }
.route-controls { margin-left: auto; gap: 8px; }
.route-controls .muted { margin-right: 4px; }

/* Connection form */
.schema-route { position: relative; display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 24px; margin-bottom: 16px; }
.schema-side { min-width: 0; padding: 16px 18px; background: var(--bg-surface2); border: 1px solid var(--border); border-radius: 8px; }
.side-heading { margin-bottom: 12px; }
.side-heading h2, .sql-heading h3 { display: inline-flex; align-items: center; gap: 7px; }
.side-heading :deep(svg), .preview-target :deep(svg), .sql-heading h3 :deep(svg), .list-focus :deep(svg) { color: #15803d; font-size: 16px; }
.direction {
  position: absolute; top: 50%; left: 50%; transform: translate(-50%, -50%); display: grid; place-items: center;
  width: 30px; height: 30px; color: #15803d; background: white; border: 1px solid var(--border); border-radius: 50%;
}
.scope-form :deep(.arco-form-item) { margin-bottom: 14px; }
.scope-form :deep(.arco-form-item-label-col) { margin-bottom: 5px; }
.scope-form :deep(.arco-form-label-text) { font-size: 13px !important; }
.scope-fields { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 180px), 1fr)); gap: 0 12px; }
.scope-fields :deep(.arco-form-item) { min-width: 0; }
.connection-meta {
  display: flex; flex-wrap: wrap; gap: 4px 12px; margin: 0; padding-top: 10px;
  border-top: 1px solid var(--border); font-family: var(--font-mono); overflow-wrap: anywhere;
}
.schema-side :deep(.arco-alert) { margin-top: 10px; }
.scope-actions { justify-content: flex-end; padding-top: 14px; border-top: 1px solid var(--border); }

/* Changes, results and SQL preview */
.status-counts { gap: 8px 16px; color: var(--fg-muted); font-size: 13px; }
.status-counts span { white-space: nowrap; }
.status-counts b, .list-summary b { font-variant-numeric: tabular-nums; font-size: 14px; }
.success, .list-summary .muted b { color: #15803d; }
.pending { color: #92400e; }
.failure { color: var(--destructive); }
.list-summary { padding-bottom: 14px; border-bottom: 1px solid var(--border); }
.schema-filters :deep(.arco-input-wrapper) { flex: 0 1 300px; min-width: 180px; }
.schema-filters :deep(.arco-select) { width: 140px; }
.schema-filters :deep(.arco-radio-button.arco-radio-checked) { color: #15803d; background: white; font-weight: 600; }
.list-focus, .preview-target { padding: 10px 12px; background: var(--bg-surface2); border: 1px solid var(--border); border-radius: var(--radius-sm); }
.list-focus .muted { margin-left: auto; }
.list-focus .list-name :deep(svg) { vertical-align: middle; margin-right: 7px; }
.schema-notice :deep(.arco-btn) { margin-inline-start: 8px; border-radius: var(--radius-sm); }
.notice-detail { margin: 12px 0; font-size: 13px; color: var(--fg-secondary); line-height: 1.6; overflow-wrap: anywhere; }
.schema-definitions { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; }
.schema-definitions > div { overflow: hidden; border-radius: var(--radius-sm); border: 1px solid var(--border); }
.schema-definitions h3 { background: var(--bg-surface2); border-bottom: 1px solid var(--border); padding: 8px 12px; }
pre {
  box-sizing: border-box; max-height: 320px; overflow: auto; margin: 0; padding: 10px 12px;
  border: 1px solid var(--border); border-radius: var(--radius-sm); background: var(--bg-surface2);
  color: var(--fg-secondary); font: 12px/1.6 var(--font-mono); white-space: pre-wrap; word-break: normal; overflow-wrap: anywhere;
}
.schema-definitions pre { background: white; border: none; }
.sql-heading { margin-top: 18px; margin-bottom: 8px; }
.preview-target { overflow-wrap: anywhere; color: var(--fg-secondary); }
.preview-target .route-end { flex-wrap: wrap; }
.sql-preview :deep(col:first-child) { width: 28%; }
.preview-actions { margin-top: 16px; padding-top: 12px; border-top: 1px solid var(--border); }

@container (max-width: 860px) {
  .route-path { flex-direction: column; align-items: stretch; gap: 6px; flex-basis: 300px; }
  .route-arrow { display: none; }
}
@container (max-width: 580px) {
  .route-controls { width: 100%; justify-content: flex-end; }
  .route-controls .muted { margin-right: auto; }
  .route-controls :deep(.arco-btn) { padding-inline: 8px; }
}
@media (max-width: 960px) {
  .schema-definitions { grid-template-columns: 1fr; gap: 8px; }
}
@media (max-width: 660px) {
  .schema-surface { padding: 12px; }
  .direction { display: none; }
  .schema-route { grid-template-columns: 1fr; gap: 10px; }
  .schema-side { padding: 12px; }
  .scope-form :deep(.arco-form-item) { margin-bottom: 10px; }
  .sql-preview :deep(thead), .sql-preview :deep(colgroup) { display: none; }
  .sql-preview :deep(tbody), .sql-preview :deep(tr), .sql-preview :deep(td) { display: block; }
  .sql-preview :deep(td:first-child) { border-bottom: none; }
  .sql-preview .muted { display: inline-block; margin-left: 8px; }
  .preview-actions .schema-actions { margin-left: auto; }
}
@media (max-width: 360px) {
  .route-end { gap: 4px; }
  .route-end, .route-end code { font-size: 12px; }
  .route-controls :deep(.arco-btn-icon) { display: none; }
}
</style>
