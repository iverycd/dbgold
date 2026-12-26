<template>
  <div class="schema-workspace">
    <section v-if="jobId && !job" class="schema-surface schema-actions">
      <a-spin v-if="loading" tip="正在读取比对任务" />
      <router-link to="/history?tab=schema-compare">比对历史</router-link>
      <router-link to="/schema-compare">新建比对</router-link>
    </section>
    <section v-else-if="job && !editingScope" class="schema-surface route-summary" aria-label="当前比对范围">
      <div class="route-path">
        <template v-for="side in sides" :key="side.key">
          <icon-arrow-right v-if="side.key === 'target'" class="route-arrow" aria-hidden="true" />
          <div class="endpoint">
            <span class="muted">{{ side.title }} · {{ getDbTypeLabel(jobTypes[side.key]) }}</span>
            <strong>{{ jobNames[side.key] }}</strong>
            <code>{{ scopeName(side.key) }}</code>
          </div>
        </template>
      </div>
      <div class="schema-actions route-controls">
        <router-link to="/history?tab=schema-compare"><icon-history />比对历史</router-link>
        <a-button v-if="running" status="danger" :disabled="cancelling" :loading="busy" @click="cancelJob">
          {{ cancelling ? '正在取消' : '取消比对' }}
        </a-button>
        <a-button v-if="!running" :disabled="busy || initializing" @click="editScope">
          <template #icon><icon-settings /></template>
          调整范围
        </a-button>
        <a-button v-if="!running" type="primary" :disabled="!canRecheck" :loading="submitting" @click="recheck">
          <template #icon><icon-refresh /></template>
          重新比对
        </a-button>
      </div>
      <div class="job-bar">
        <div class="job-status" role="status">
          <strong class="job-state" :class="job.status">
            <icon-check-circle v-if="job.status === 'done'" />
            <a-spin v-else-if="running && !job.total" :size="14" />
            {{ jobStatus[job.status] }}
          </strong>
          <template v-if="running">
            <span v-if="job.stage">{{ job.stage }}</span>
            <template v-if="job.total > 0">
              <a-progress class="job-progress" :percent="Math.min(1, job.done / job.total)" :show-text="false" />
              <span>{{ job.done }} / {{ job.total }}</span>
            </template>
            <span>耗时 {{ elapsed }}</span>
            <span class="muted">可离开页面，稍后从比对历史查看进度。</span>
          </template>
          <span v-else-if="job.status !== 'done' && job.summary" :class="{ failure: job.status === 'failed' }">{{ job.summary }}</span>
          <span v-if="previewNotice" class="preview-notice" :class="{ pending: !planUsed }">
            <icon-info-circle />{{ previewNotice }}
          </span>
        </div>
        <button class="details-toggle" type="button" :aria-expanded="showJobDetails" aria-controls="job-details"
          @click="showJobDetails = !showJobDetails">
          任务详情 <icon-down />
        </button>
      </div>
      <div v-show="showJobDetails" id="job-details" class="job-details">
        <span>任务编号 <code>{{ job.job_id }}</code></span>
        <span v-if="!running">耗时 {{ elapsed }}</span>
        <span>{{ form.tables.length ? '指定 ' + selectedTableCount + ' 张表' : '全部表' }}</span>
        <span v-if="caseModeLabel">{{ caseModeLabel }}</span>
        <span v-if="job.status === 'done' && job.summary">{{ job.summary }}</span>
      </div>
    </section>
    <section v-else class="schema-surface scope-form" aria-label="比对范围">
      <div class="schema-heading scope-heading">
        <h2>{{ job ? '调整比对范围' : '新建比对' }}</h2>
        <router-link to="/history?tab=schema-compare"><icon-history />比对历史</router-link>
      </div>
      <a-alert v-if="setupError" type="error" class="schema-notice">
        {{ setupError }}
        <a-button type="text" size="small" @click="loadSetup">重新加载</a-button>
      </a-alert>
      <a-form :model="form" layout="vertical" :disabled="busy || initializing" @submit="runCompare">
        <div class="schema-route">
          <div v-for="side in sides" :key="side.key" class="schema-side">
            <header class="side-heading">
              <h2><icon-storage aria-hidden="true" />{{ side.title }}</h2>
              <span v-if="chosenConnections[side.key]" class="muted">
                {{ getDbTypeLabel(chosenConnections[side.key]!.db_type) }}
              </span>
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
                  v-model:popup-visible="lists[side.key].schemas.open"
                  :model-value="selectedNamespace(side.key)"
                  :options="lists[side.key].schemas.names"
                  :loading="lists[side.key].schemas.loading"
                  :disabled="!schemaListReady(side.key)"
                  :placeholder="hasDatabase(side.key) ? '搜索并选择 Schema' : '请先选择数据库'"
                  :fallback-option="false"
                  allow-search allow-clear
                  @blur="lists[side.key].schemas.open = false"
                  @keydown.enter="!$event.isComposing && $event.preventDefault()"
                  @change="form[side.key].namespace = String($event || '')"
                >
                  <template #empty>暂无匹配的 Schema</template>
                </a-select>
                <template v-if="schemaListReady(side.key) && form[side.key].namespace && !selectedNamespace(side.key)" #extra>
                  原 Schema 不在当前列表中，请重新选择
                </template>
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
            :disabled="!selectedNamespace('source')"
            :allow-search="{ retainInputValue: true }"
            :max-tag-count="8"
            :virtual-list-props="tableList.names.length > 100 ? { height: 220 } : undefined"
            :placeholder="selectedNamespace('source') ? '留空比对全部表，搜索或输入表名后按回车添加' : '请先选择源库范围'"
            multiple allow-clear allow-create
            @change="form.tableInput = ''"
            @blur="commitTableInput"
          />
          <template v-if="tableList.error" #extra>
            {{ tableList.error }}
            <a-button type="text" size="small" @click="loadTables">重试</a-button>
          </template>
        </a-form-item>
        <a-form-item v-if="preserveCaseAllowed || damengMapping" label="结构映射">
          <a-space wrap>
            <a-checkbox v-if="preserveCaseAllowed" v-model="form.preserveCase">
              {{ damengPG ? '严格区分大小写' : '保留源对象名称大小写' }}
            </a-checkbox>
            <template v-if="damengMapping">
              <a-checkbox v-model="form.charInLength">字符长度使用 CHAR 单位</a-checkbox>
              <a-checkbox v-model="form.useNvarchar2">使用 NVARCHAR</a-checkbox>
              <span v-if="!damengPG" class="muted">达梦对象名称按大写比对。</span>
            </template>
          </a-space>
          <template v-if="caseModeHint" #extra>{{ caseModeHint }}</template>
        </a-form-item>

        <div class="schema-actions scope-actions">
          <span v-if="sameScope" class="pending">请选择不同的源端和目标端范围。</span>
          <span v-else class="muted">{{ selectedTableCount ? '已指定 ' + selectedTableCount + ' 张表' : '未指定表时比对全部表' }}</span>
          <a-button v-if="job" :disabled="busy" @click="restoreJob">返回原任务</a-button>
          <a-button type="primary" html-type="submit" :loading="submitting" :disabled="!canCompare">
            <template #icon><icon-search /></template>
            {{ plan || applyResults.length ? '重新比对' : '开始比对' }}
          </a-button>
        </div>
      </a-form>
    </section>

    <a-alert v-if="compareError" type="error">
      {{ compareError }}
      <a-button v-if="jobId && !editingScope" type="text" :disabled="busy || loading" @click="refresh">重新加载</a-button>
    </a-alert>

    <a-alert v-if="editingScope && previewNotice" :type="planUsed ? 'info' : 'warning'">{{ previewNotice }}</a-alert>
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
      <a-table class="schema-table record-table" :bordered="false" table-layout-fixed :data="applyResults" row-key="id"
        :pagination="{ pageSize: 10, showPageSize: false, showTotal: true }" size="small">
        <template #columns>
          <a-table-column title="表" :width="168" body-cell-class="record-table-name">
            <template #cell="{ record }"><code>{{ record.table }}</code></template>
          </a-table-column>
          <a-table-column title="对象" :width="164" body-cell-class="record-object">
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
          <a-table-column title="原因" data-index="error" body-cell-class="record-note" />
        </template>
      </a-table>
    </section>

    <SchemaComparison
      v-if="plan?.tables?.length && job"
      :key="job.job_id"
      :job-id="job.job_id"
      :tables="plan.tables"
      :source-label="getDbTypeLabel(job.source_type)"
      :target-label="getDbTypeLabel(job.target_type)"
      :total-changes="rows.length"
      :manual-reasons="manualReasons"
      :selected-count="selectedChanges.length"
      @changes="openChangeList"
      @unavailable="clearJob"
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
          <h2>全部变更 {{ rows.length.toLocaleString('zh-CN') }} 项</h2>
          <span class="success">{{ readOnly ? '可自动处理' : '可应用' }} <b>{{ applicableCount.toLocaleString('zh-CN') }}</b></span>
          <span class="pending">需人工处理 <b>{{ (rows.length - applicableCount).toLocaleString('zh-CN') }}</b></span>
        </div>
        <div v-if="applicableCount && !readOnly" class="schema-actions">
          <span class="muted">跨表已选 <b>{{ selectedChanges.length.toLocaleString('zh-CN') }}</b> 项</span>
          <a-button type="primary" :disabled="!canPreview" @click="openPreview">
            <template #icon><icon-eye /></template>
            预览并应用（{{ selectedChanges.length }}）
          </a-button>
        </div>
      </div>
      <a-alert v-if="planUsed" type="info" class="schema-notice">本次预览已提交。重新比对可查看目标库的最新结构。</a-alert>
      <a-alert v-else-if="readOnly" type="warning" class="schema-notice">{{ readOnlyMessage }}</a-alert>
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
          <span class="muted">当前显示 {{ visibleRows.length.toLocaleString('zh-CN') }} 项</span>
        </div>
        <a-alert v-if="missingDependencies.length && !readOnly" type="warning" class="schema-notice">
          还需选择 <strong>{{ missingDependencies.length }} 项前置差异</strong>。可在差异详情中核对前置项。
          <a-button size="small" :disabled="busy" @click="selectDependencies">一并选中前置差异</a-button>
        </a-alert>
        <a-table
          class="schema-table record-table"
          :bordered="false"
          table-layout-fixed
          v-model:selected-keys="selectedKeys"
          :row-selection="readOnly ? undefined : { type: 'checkbox', onlyCurrent: false, showCheckedAll: true }"
          :data="visibleRows"
          row-key="id"
          :pagination="{ current: page, pageSize: 10, showPageSize: false, showTotal: true }"
          size="small"
          @page-change="page = $event"
        >
          <template #columns>
            <a-table-column title="表" :width="184" body-cell-class="record-table-name">
              <template #cell="{ record }"><code>{{ record.table }}</code></template>
            </a-table-column>
            <a-table-column title="对象" :width="172" body-cell-class="record-object">
              <template #cell="{ record }"><code>{{ record.object || '—' }}</code></template>
            </a-table-column>
            <a-table-column title="差异类型" :width="126">
              <template #cell="{ record }">{{ kindLabel(record.kind) }}</template>
            </a-table-column>
            <a-table-column title="处理方式" :width="115">
              <template #cell="{ record }">
                <span :class="record.status === 'applicable' ? 'success' : 'pending'">{{ record.status === 'applicable' ? (readOnly ? '可自动处理' : '可应用') : '需人工处理' }}</span>
              </template>
            </a-table-column>
            <a-table-column title="说明" data-index="reason" body-cell-class="record-note" />
            <a-table-column title="操作" :width="74" body-cell-class="record-action" align="center">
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
        <a-spin v-if="loadingChange" tip="正在读取差异详情" />
        <a-alert v-else-if="changeError" type="error">
          {{ changeError }}
          <a-button type="text" @click="openDetails(activeChange)">重试</a-button>
        </a-alert>
        <div v-else class="schema-definitions">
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
          <pre class="ddl">{{ sqlText(activeChange.sql) }}</pre>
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
      :modal-style="{ display: 'inline-flex', flexDirection: 'column', maxHeight: 'calc(100dvh - 32px)', overflow: 'hidden' }"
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
        <span v-if="caseModeLabel" class="muted">{{ toMySQL ? caseModeHint : caseModeLabel }}</span>
      </div>
      <p class="notice-detail">将按下列顺序执行 <strong>{{ selectedChanges.length }} 项差异</strong>。请核对目标库及 DDL。</p>
      <a-table class="schema-table sql-preview" :bordered="false" table-layout-fixed :data="selectedChanges" row-key="id"
        :pagination="{ pageSize: 10, showPageSize: false, showTotal: true }" size="small">
        <template #columns>
          <a-table-column title="差异">
            <template #cell="{ record }">
              <div class="muted">{{ kindLabel(record.kind) }}</div>
              <strong class="list-name">{{ record.table }}</strong>
              <code v-if="record.object">{{ record.object }}</code>
            </template>
          </a-table-column>
          <a-table-column title="执行 SQL">
            <template #cell="{ record }"><pre>{{ sqlText(record.sql) }}</pre></template>
          </a-table-column>
        </template>
      </a-table>
      <template #footer>
        <a-alert v-if="readOnly" type="warning" class="schema-notice">{{ readOnlyMessage }}</a-alert>
        <div class="preview-actions">
          <a-button type="text" :disabled="applying" @click="copySQL(selectedChanges.flatMap(change => change.sql ?? []))"><template #icon><icon-copy /></template>复制全部 SQL</a-button>
          <div class="schema-actions">
            <a-button :disabled="applying" @click="previewVisible = false">取消</a-button>
            <a-button type="primary" :loading="applying" :disabled="!canPreview" @click="runApply">确认应用</a-button>
          </div>
        </div>
      </template>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import SchemaComparison from '@/components/SchemaComparison.vue'
import { useAnalysis } from '@/composables/useAnalysis'
import { listConnections, type Connection } from '@/api/connections'
import { listQueryCatalogs, listQueryNamespaces } from '@/api/query'
import {
  applySchemaChanges, getSchemaChange, getSchemaComparePairs, listSchemaCompareTables,
  type SchemaApplyResult, type SchemaChange, type SchemaComparePair, type SchemaComparePlan, type SchemaCompareRequest, type SchemaTableComparison,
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
const schemaList = () => ({ ...nameList(), open: false })
const scopeLists = () => ({ catalogs: nameList(), schemas: schemaList() })
const lists = reactive({ source: scopeLists(), target: scopeLists() })
const tableList = ref(nameList())
const connections = ref<Connection[]>([])
const pairs = ref<SchemaComparePair[]>([])
const initializing = ref(false)
const setupError = ref('')
const route = useRoute()
const jobId = computed(() => String(route.params.jobId || ''))
const { job, loading, busy: submitting, error: compareError, start, cancel, recheck: recheckJob, refresh, clearJob } =
  useAnalysis<SchemaComparePlan, SchemaCompareRequest>('schema-compare')
const jobStatus = { running: '比对中', done: '已完成', failed: '比对失败', cancelled: '已取消', interrupted: '已中断' }
const running = computed(() => job.value?.status === 'running')
const showJobDetails = ref(false)
const cancelling = ref(false)
const jobNames = computed(() => ({ source: job.value?.source_name || '', target: job.value?.target_name || '' }))
const jobTypes = computed(() => ({ source: job.value?.source_type || '', target: job.value?.target_type || '' }))
const applyError = ref('')
const applying = ref(false)
const activeChange = shallowRef<SchemaChange | null>(null)
const loadingChange = ref(false)
const changeError = ref('')
let changeRequest: AbortController | undefined
const detailVisible = ref(false)
const plan = shallowRef<SchemaComparePlan | null>(null)
const editingScope = ref(false)
const listVisible = ref(false)
const listTable = shallowRef<SchemaTableComparison>()
const listScope = ref<'current' | 'all'>('all')
const focusedIDs = ref<string[]>([])
const planUsed = ref(false)
const clock = ref(Date.now())
const elapsed = computed(() => {
  const task = job.value
  if (!task) return '—'
  const end = task.finished_at ? Date.parse(task.finished_at) : clock.value
  const seconds = Math.max(0, Math.floor((end - Date.parse(task.created_at)) / 1000))
  if (!Number.isFinite(seconds)) return '—'
  return seconds < 60 ? `${seconds} 秒` : `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`
})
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
// A saved comparison keeps its original naming rules even if a connection was edited or removed.
const changedJobConnections = computed(() => sides.filter(({ key }) => {
  const connection = chosenConnections.value[key]
  return connection && connection.id === job.value?.config?.[key]?.connection_id && connection.db_type !== jobTypes.value[key]
}))
const connectionTypeChanged = computed(() => !editingScope.value && changedJobConnections.value.length > 0)
const scopeTypes = computed(() => job.value && !editingScope.value ? jobTypes.value : {
  source: sourceConnection.value?.db_type ?? '',
  target: targetConnection.value?.db_type ?? '',
})
const isDameng = (side: Side) => scopeTypes.value[side] === 'dameng'
const isMySQL = (side: Side) => scopeTypes.value[side] === 'mysql'
const isPG = (side: Side) => isPostgresDatabase(scopeTypes.value[side])
const hasDatabase = (side: Side) => isDameng(side) || !!form[side].catalog

function schemaListReady(side: Side) {
  const { loading, error } = lists[side].schemas
  return !!chosenConnections.value[side] && hasDatabase(side) && !loading && !error
}

// Keep the saved name for retries without offering it as an unverified option.
function selectedNamespace(side: Side) {
  const { catalog, namespace } = form[side]
  if (!namespace) return
  if (isMySQL(side)) return namespace === catalog ? namespace : undefined
  if (schemaListReady(side) && lists[side].schemas.names.includes(namespace)) return namespace
}

function scopeName(side: Side) {
  const { catalog, namespace } = form[side]
  return !catalog || isMySQL(side) || isDameng(side) ? namespace : `${catalog} / ${namespace}`
}
function endpoint(side: Side) {
  const { connectionId, catalog, namespace } = form[side]
  return { connection_id: connectionId, catalog: catalog || undefined, namespace }
}
const damengMapping = computed(() => isDameng('target') && (isMySQL('source') || isPG('source')))
const damengPG = computed(() => isDameng('source') && isPG('target') || isPG('source') && isDameng('target'))
const toMySQL = computed(() => isMySQL('target') && (isDameng('source') || isPG('source')))
const preserveCaseAllowed = computed(() => damengPG.value || toMySQL.value || isMySQL('source') && isPG('target'))
const selectedTableCount = computed(() => {
  // MySQL name mapping applies to the destination only. Distinct source names can collide there.
  if (!damengPG.value || form.preserveCase) return form.tables.length
  return new Set(form.tables.map(name => isDameng('target') ? name.toUpperCase() : name.toLowerCase())).size
})
const caseModeLabel = computed(() => {
  if (damengPG.value) return form.preserveCase ? '表名和字段名区分大小写' : '表名和字段名忽略大小写'
  if (toMySQL.value) return form.preserveCase ? '新建表和字段保留源库原名' : '新建表和字段使用小写'
  return ''
})
const caseModeHint = computed(() => {
  if (toMySQL.value) {
    return `${caseModeLabel.value}。如果 MySQL 强制表名小写，建表时仍使用小写表名。已有表和字段使用目标库中的实际名称。`
  }
  if (!damengPG.value) return ''
  const naming = form.preserveCase ? '保留源库原名' : isDameng('target') ? '使用大写' : '使用小写'
  return `${caseModeLabel.value}。新建表和字段${naming}，已有表和字段使用目标库中的实际名称。`
})
const sameScope = computed(() => !!form.source.namespace && form.source.connectionId === form.target.connectionId &&
  form.source.catalog === form.target.catalog && form.source.namespace === form.target.namespace)
const busy = computed(() => submitting.value || applying.value)
const canRecheck = computed(() => !!job.value && !running.value && !editingScope.value && !busy.value && !initializing.value && !connectionTypeChanged.value)
const canCompare = computed(() => !!sourceConnection.value && sideConnections.value.target.some(conn => conn.id === form.target.connectionId) &&
  sides.every(({ key }) => selectedNamespace(key)) && !sameScope.value && !busy.value && !running.value && !connectionTypeChanged.value)
const rows = computed(() => (plan.value?.changes ?? []).map(change => ({ ...change, disabled: change.status !== 'applicable' })))
const manualReasons = computed(() => {
  const reasons = new Map<string, string>()
  for (const change of rows.value) {
    if (change.status === 'manual' && change.reason && (change.kind === 'table_definition' || change.kind === 'table_comment')) {
      reasons.set(change.id, change.reason)
    }
  }
  return reasons
})
const applicableCount = computed(() => rows.value.filter(row => !row.disabled).length)
const changeById = computed(() => new Map(rows.value.map(row => [row.id, row])))
const expired = computed(() => !!plan.value?.expires_at && Date.parse(plan.value.expires_at) <= clock.value)
const readOnly = computed(() => !!plan.value && (planUsed.value || expired.value || connectionTypeChanged.value || !plan.value.can_apply ||
  !plan.value.plan_id || !Number.isFinite(Date.parse(plan.value.expires_at)) || !sourceConnection.value || !targetConnection.value))
const readOnlyMessage = computed(() => {
  if (connectionTypeChanged.value) {
    return changedJobConnections.value.map(side => side.title).join('、') + '连接的数据库类型已变更。原任务仅供查看，请在「调整范围」中重新选择连接后再比对。'
  }
  return expired.value
    ? '本次预览已过期，仍可查看历史结果。请重新比对后再应用变更。'
    : '本次比对结果仅供查看。请重新比对并确认新的预览后再应用变更。'
})
const previewNotice = computed(() => {
  if (planUsed.value) return '本次预览已提交。下方为应用前的结构，重新比对可查看目标库的最新结构。'
  if (readOnly.value || connectionTypeChanged.value) return readOnlyMessage.value
  return ''
})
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
const canPreview = computed(() => !!plan.value?.plan_id && !!selectedChanges.value.length && !missingDependencies.value.length && !busy.value && !readOnly.value)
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
let restoring = false
watch(form, () => {
  if (restoring) return
  invalidatePlan()
  editingScope.value = !!job.value
  compareError.value = ''
}, { flush: 'sync' })
watch(() => form.source, () => {
  if (restoring) return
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
onBeforeUnmount(() => {
  clearInterval(timer)
  changeRequest?.abort()
})

async function loadSetup() {
  initializing.value = true
  setupError.value = ''
  try {
    const [connectionResponse, pairResponse] = await Promise.all([listConnections(), getSchemaComparePairs()])
    connections.value = connectionResponse.data ?? []
    pairs.value = pairResponse.data ?? []
    if (editingScope.value) clearChangedConnections()
    if (!sideConnections.value.source.length) setupError.value = '没有可用于结构比对的源库连接，请先在连接管理中添加受支持的连接。'
  } catch (error) {
    setupError.value = messageFor(error, '加载连接或支持的组合失败')
  } finally {
    initializing.value = false
  }
}

function resetMapping() {
  form.preserveCase = false
  form.charInLength = false
  form.useNvarchar2 = false
}

async function selectConnection(side: Side, id = 0) {
  if (form[side].connectionId === id) return
  const conn = connections.value.find(item => item.id === id)
  if (conn?.db_type !== chosenConnections.value[side]?.db_type) resetMapping()
  const catalog = conn?.db_type === 'dameng' ? '' : conn?.database || ''
  form[side] = { connectionId: id, catalog, namespace: conn?.db_type === 'mysql' ? catalog : '' }
  lists[side] = scopeLists()
  if (side === 'source' && !sideConnections.value.target.some(conn => conn.id === form.target.connectionId)) {
    void selectConnection('target')
  }
  if (conn) await Promise.all([loadCatalogs(side), loadNamespaces(side)])
}

// Each scope owns its lists. Replacing a list detaches any pending response for the old scope.
async function loadNames(
  list: ReturnType<typeof nameList>, label: string, fetch: () => Promise<{ data: string[] }>,
  { allowManual = true } = {},
) {
  if (list.loading) return
  list.loading = true
  list.error = ''
  try {
    const { data } = await fetch()
    list.names = data ?? []
  } catch (error) {
    list.error = messageFor(error, `${label}列表加载失败`) + (allowManual ? '，可手动输入' : '')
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
  lists[side].schemas = schemaList()
  await loadNamespaces(side)
}

async function loadNamespaces(side: Side) {
  if (isMySQL(side) || !hasDatabase(side)) return
  const list = lists[side].schemas
  const { connectionId, catalog } = form[side]
  await loadNames(list, 'Schema', () => listQueryNamespaces(connectionId, catalog, 'schema_compare'), { allowManual: false })
  if (lists[side].schemas !== list || list.loading || list.error) return
  if (!form[side].namespace && list.names.length === 1) {
    form[side].namespace = list.names[0]
  } else if (side === 'source' && form.source.namespace) {
    // Restoring a saved selection doesn't trigger the source change watcher.
    void loadTables()
  }
}

function loadTables() {
  if (!selectedNamespace('source')) return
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
  listVisible.value = false
  listTable.value = undefined
  selectedKeys.value = []
  clearListFilters()
  changeRequest?.abort()
  activeChange.value = null
  detailVisible.value = false
  previewVisible.value = false
  applyResults.value = []
  applyError.value = ''
}

// Restore a job snapshot without clearing the selected tables or querying the live databases.
function setScope(config?: SchemaCompareRequest) {
  restoring = true
  try {
    for (const { key } of sides) {
      const endpoint = config?.[key]
      form[key] = endpoint ? {
        connectionId: endpoint.connection_id,
        catalog: endpoint.catalog || (jobTypes.value[key] === 'mysql' ? endpoint.namespace : ''),
        namespace: endpoint.namespace,
      } : emptyScope()
      lists[key] = scopeLists()
    }
    tableList.value = nameList()
    form.tables = [...(config?.tables ?? [])]
    form.tableInput = ''
    form.preserveCase = !!config?.preserve_case
    form.charInLength = !!config?.char_in_length
    form.useNvarchar2 = !!config?.use_nvarchar2
  } finally {
    restoring = false
  }
}

function restoreJob() {
  invalidatePlan()
  editingScope.value = false
  clock.value = Date.now()
  setScope(job.value?.config)
  if (job.value?.status === 'done') plan.value = job.value.report ?? null
}

watch(job, (next, previous) => {
  if (next?.job_id !== previous?.job_id) showJobDetails.value = false
  if (next?.status !== 'running' || next.job_id !== previous?.job_id) cancelling.value = false
  if (next && next.job_id === previous?.job_id && next.status === 'running') return
  restoreJob()
}, { flush: 'sync' })

function clearChangedConnections() {
  for (const { key } of changedJobConnections.value) {
    form[key] = emptyScope()
    lists[key] = scopeLists()
    resetMapping()
  }
}

function editScope() {
  editingScope.value = true
  clearChangedConnections()
  for (const { key } of sides) {
    if (!chosenConnections.value[key]) continue
    void loadCatalogs(key)
    if (hasDatabase(key)) void loadNamespaces(key)
  }
  if (isMySQL('source')) void loadTables()
}

function recheck() {
  if (canRecheck.value) return recheckJob()
}

async function cancelJob() {
  if (!running.value || busy.value || cancelling.value) return
  const id = jobId.value
  cancelling.value = true
  await cancel()
  if (id === jobId.value && (compareError.value || !running.value)) cancelling.value = false
}

async function runCompare() {
  if (!canCompare.value || !sourceConnection.value || !targetConnection.value) return
  commitTableInput()
  const request = {
    source: endpoint('source'),
    target: endpoint('target'),
    tables: form.tables.length ? [...form.tables] : undefined,
    preserve_case: preserveCaseAllowed.value && form.preserveCase,
    char_in_length: damengMapping.value && form.charInLength,
    use_nvarchar2: damengMapping.value && form.useNvarchar2,
  }
  invalidatePlan()
  const version = comparisonVersion
  await start(request, () => version === comparisonVersion)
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

async function openDetails(change: SchemaChange) {
  if (!job.value) return
  changeRequest?.abort()
  const request = changeRequest = new AbortController()
  activeChange.value = change
  detailVisible.value = true
  loadingChange.value = true
  changeError.value = ''
  try {
    const { data } = await getSchemaChange(job.value.job_id, change.id, request.signal)
    if (!request.signal.aborted) activeChange.value = data
  } catch (error: any) {
    if (request.signal.aborted) return
    const message = messageFor(error, '读取差异详情失败')
    if ([401, 403, 404].includes(error.response?.status)) clearJob(message)
    else changeError.value = message
  } finally {
    if (!request.signal.aborted) loadingChange.value = false
  }
}

watch(detailVisible, visible => { if (!visible) changeRequest?.abort() })

function openPreview() {
  clock.value = Date.now()
  if (canPreview.value) previewVisible.value = true
}

async function runApply() {
  clock.value = Date.now()
  if (!canPreview.value || !plan.value || !previewVisible.value) return
  applying.value = true
  applyError.value = ''
  const preview = plan.value
  try {
    const { data } = await applySchemaChanges(preview.plan_id, selectedChanges.value.map(change => change.id))
    if (plan.value === preview) applyResults.value = data.results ?? []
  } catch (error: any) {
    if (plan.value !== preview) return
    const message = messageFor(error, '应用请求未返回执行结果，请重新比对确认目标库结构')
    if ([401, 403, 404].includes(error.response?.status)) clearJob(message)
    else applyError.value = message
  } finally {
    preview.can_apply = false
    if (plan.value === preview) {
      planUsed.value = true
      listVisible.value = false
      selectedKeys.value = []
      previewVisible.value = false
    }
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
  display: flex; flex-direction: column; gap: 12px; height: 100%; min-width: 0;
  --green: #127448;
  --green-light: #e6f5ed;
  --shadow-sm: none;
}
.schema-workspace, code, pre, .list-name {
  --font-mono: 'Fira Code', 'JetBrains Mono', ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace;
}
.schema-surface { flex: none; padding: 16px; background: var(--bg-surface); border: 1px solid var(--border); border-radius: var(--radius-md); min-width: 0; }
.schema-workspace > :deep(.arco-alert) { flex: none; overflow-wrap: anywhere; }
.schema-actions, .preview-actions, .schema-heading, .schema-filters, .preview-target, .status-counts, .side-heading,
.job-bar, .job-status, .job-details {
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
  background: #127448 !important; border-color: #127448 !important; box-shadow: none !important;
}
.schema-actions :deep(.arco-btn-primary:hover:not(:disabled)) { background: #0c603b !important; }
.schema-actions :deep(.arco-btn-primary:disabled) {
  color: var(--fg-muted) !important; background: var(--bg-muted) !important; border-color: var(--border) !important; box-shadow: none !important;
}

.schema-workspace a, .details-toggle {
  display: inline-flex; align-items: center; gap: 6px; color: var(--fg-secondary);
  font: 13px/1.5 var(--font-sans); text-decoration: none; white-space: nowrap;
}
.schema-workspace a:hover, .details-toggle:hover, .details-toggle[aria-expanded=true] { color: var(--green); }
.schema-workspace a :deep(svg) { font-size: 15px; }
.schema-workspace :focus-visible { outline-color: var(--green); }

/* Always keep the direction, current task state and read-only reason in view. */
.route-summary, .route-path, .route-end { display: flex; align-items: center; min-width: 0; gap: 8px; }
.route-summary { container-type: inline-size; flex-wrap: wrap; gap: 0 18px; padding: 12px 16px 0; }
.route-path, .route-controls { margin-bottom: 10px; }
.route-path { flex: 1 1 450px; gap: clamp(12px, 1.6cqi, 24px); }
.endpoint { min-width: 0; overflow-wrap: anywhere; line-height: 1.4; }
.endpoint .muted { margin-right: 8px; }
.endpoint strong { display: inline-block; max-width: 100%; color: var(--fg-primary); font-size: 14px; font-weight: 600; vertical-align: top; }
.endpoint code { display: block; margin-top: 2px; font-size: 12px; color: var(--fg-secondary); }
.route-arrow { flex: none; font-size: 18px; color: var(--green); }
.route-controls { margin-left: auto; gap: 8px; }
.route-controls a { margin-right: 8px; }
.job-bar, .job-details {
  flex-basis: 100%; min-width: 0; color: var(--fg-secondary); font-size: 13px; line-height: 1.6;
  border-top: 1px solid #edf1f5; font-variant-numeric: tabular-nums; overflow-wrap: anywhere;
}
.job-bar { padding-block: 5px; flex-wrap: nowrap; justify-content: space-between; }
.job-status { gap: 4px 14px; min-width: 0; }
.job-state, .preview-notice { display: inline-flex; align-items: baseline; gap: 5px; }
.job-state { font-weight: 600; }
.job-state.done { color: var(--green); }
.job-state.running { color: #245fae; }
.job-state:is(.failed, .interrupted) { color: var(--destructive); }
.job-state :deep(svg), .preview-notice :deep(svg) { flex: none; font-size: 15px; align-self: flex-start; margin-top: 3px; }
.job-status .job-progress { width: min(140px, 45cqi); }
.preview-notice { font-size: 12px; }
.details-toggle { cursor: pointer; background: none; padding: 5px 0 5px 6px; border: none; font-size: 12px; align-self: flex-start; }
.details-toggle[aria-expanded=true] :deep(svg) { transform: rotate(180deg); }
.job-details { padding: 9px 0; gap: 4px 16px; font-size: 12px; }
.job-details code { font-size: 12px; }

/* Connection form */
.scope-form { padding: 20px 24px; }
.scope-heading { margin-bottom: 18px; }
.scope-heading h2 { font-size: 17px; }
.schema-route { position: relative; display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 20px; margin-bottom: 18px; }
.schema-side { min-width: 0; padding: 16px 20px; background: var(--bg-surface2); border-radius: 8px; }
.side-heading { margin-bottom: 12px; }
.side-heading h2, .sql-heading h3 { display: inline-flex; align-items: center; gap: 7px; }
.side-heading :deep(svg), .preview-target :deep(svg), .sql-heading h3 :deep(svg), .list-focus :deep(svg) { color: #127448; font-size: 16px; }
.direction {
  position: absolute; top: 50%; left: 50%; transform: translate(-50%, -50%); display: grid; place-items: center;
  width: 34px; height: 34px; color: var(--green); background: white; border: 1px solid var(--border); border-radius: 50%;
}
.scope-form :deep(.arco-form-item) { margin-bottom: 14px; }
.scope-form :deep(.arco-form-item-label-col) { margin-bottom: 5px; }
.scope-form :deep(.arco-form-label-text) { font-size: 13px !important; }
.scope-form :deep(.arco-select-view), .schema-filters :deep(.arco-select-view) { border-radius: var(--radius-sm); }
.scope-form :deep(.arco-select-view-disabled) { background: #f1f4f7 !important; color: var(--fg-muted) !important; }
.scope-fields { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 180px), 1fr)); gap: 0 12px; }
.scope-fields :deep(.arco-form-item) { min-width: 0; margin-bottom: 0; }
.connection-meta {
  display: flex; flex-wrap: wrap; gap: 4px 12px; margin: 10px 0 0;
  font-family: var(--font-mono); overflow-wrap: anywhere;
}
.schema-side :deep(.arco-alert) { margin-top: 10px; }
.scope-actions { justify-content: flex-end; padding-top: 14px; border-top: 1px solid var(--border); }
.scope-actions > span { margin-right: auto; font-size: 13px; }

/* Changes, results and SQL preview */
.status-counts { gap: 8px 16px; color: var(--fg-muted); font-size: 13px; }
.status-counts span { white-space: nowrap; }
.status-counts b, .list-summary b { font-variant-numeric: tabular-nums; font-size: 14px; }
.success, .list-summary .muted b { color: #127448; }
.pending { color: #92400e; }
.failure { color: var(--destructive); }
.list-summary { padding-bottom: 16px; margin-bottom: 16px; border-bottom: 1px solid var(--border); }
.schema-filters { --shadow-sm: none; }
.schema-filters :deep(.arco-input-wrapper) { flex: 1 1 240px; min-width: 0; max-width: 360px; }
.schema-filters :deep(.arco-select) { width: 140px; }
.schema-filters :deep(.arco-radio-button.arco-radio-checked) { color: #127448; background: white; font-weight: 600; }
.list-focus, .preview-target { padding: 10px 12px; background: var(--bg-surface2); border-radius: var(--radius-sm); }
.schema-table { --shadow-sm: none; }
.schema-table :deep(.arco-table-container) { border: 1px solid var(--border); border-radius: 8px; overflow: hidden; }
.schema-table :deep(.arco-table-td) { font-size: 13px; line-height: 1.55; overflow-wrap: anywhere; word-break: normal; }
.schema-table :deep(.arco-table-tr:hover .arco-table-td) { background: var(--bg-surface2) !important; }
.schema-table :deep(.arco-table-cell) { padding-inline: 12px; }
.schema-table :deep(.arco-table-operation .arco-table-cell) { padding-inline: 8px; }
.schema-table :deep(.arco-table-th) { letter-spacing: normal !important; border-bottom-color: var(--border) !important; }
.schema-table :deep(.arco-table-tr:last-child .arco-table-td) { border-bottom: none !important; }
.schema-table :deep(.arco-btn-text), .sql-heading :deep(.arco-btn), .preview-actions > :deep(.arco-btn-text) { color: #127448; }
.schema-table :deep(.arco-table-pagination) { margin-top: 12px; flex-wrap: wrap; }
.list-focus .muted { margin-left: auto; }
.list-focus .list-name :deep(svg) { vertical-align: middle; margin-right: 7px; }
.schema-notice { text-align: left; }
.schema-notice :deep(.arco-btn) { margin-inline-start: 8px; border-radius: var(--radius-sm); }
.notice-detail { margin: 12px 0; font-size: 13px; color: var(--fg-secondary); line-height: 1.6; overflow-wrap: anywhere; }
.schema-definitions { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); border-radius: 8px; border: 1px solid var(--border); overflow: hidden; }
.schema-definitions > div + div { border-left: 1px solid var(--border); }
.schema-definitions h3 { background: var(--bg-surface2); color: var(--fg-secondary); padding: 9px 12px; }
pre {
  box-sizing: border-box; max-height: 320px; overflow: auto; margin: 0; padding: 10px 12px;
  border: 1px solid var(--border); border-radius: var(--radius-sm); background: var(--bg-surface2);
  color: var(--fg-secondary); font: 12px/1.6 var(--font-mono); white-space: pre-wrap; word-break: normal; overflow-wrap: anywhere;
}
.schema-definitions pre { background: white; border: none; }
.ddl { padding: 14px 16px; font-size: 13px; }
.sql-heading { margin-top: 18px; margin-bottom: 8px; }
.preview-target { overflow-wrap: anywhere; color: var(--fg-secondary); border-left: 3px solid #127448; }
.preview-target .route-end { flex-wrap: wrap; color: var(--fg-primary); font-size: 14px; }
.sql-preview :deep(col:first-child) { width: 28%; }
.sql-preview code { display: block; }
.sql-preview pre { background: transparent; padding: 2px 0; border: 0; }
.record-table { container-type: inline-size; }
@container (max-width: 870px) {
  .record-table :deep(colgroup) { display: none; }
  .record-table :deep(.arco-table-element), .record-table :deep(tbody) { display: block; }
  .record-table :deep(.arco-table-th:not(.arco-table-checkbox)) {
    position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(100%);
  }
  .record-table :deep(thead:has(.arco-table-checkbox)), .record-table :deep(thead .arco-table-tr),
  .record-table :deep(.arco-table-checkbox.arco-table-th) { display: block; text-align: left; }
  .record-table :deep(.arco-table-checkbox.arco-table-th .arco-table-cell) { padding-left: 12px; justify-content: flex-start; }
  .record-table :deep(.arco-table-checkbox.arco-table-th .arco-table-cell::after) { content: '全选'; margin-left: 8px; }
  .record-table :deep(tbody .arco-table-tr:not(.arco-table-tr-empty)) {
    display: grid; grid-template-columns: 16px minmax(0, 1fr) auto; align-items: center;
    gap: 4px 8px; padding: 10px 12px;
  }
  .record-table :deep(tbody .arco-table-tr:hover) { background: var(--bg-surface2); }
  .record-table :deep(tbody .arco-table-tr + .arco-table-tr) { border-top: 1px solid var(--border); }
  .record-table :deep(.arco-table-td) { border: none !important; min-width: 0; }
  .record-table :deep(.arco-table-td .arco-table-cell) { padding: 0; }
  .record-table :deep(.arco-table-td.arco-table-checkbox) { grid-area: 1 / 1; }
  .record-table :deep(.record-table-name) { grid-area: 1 / 1 / 2 / 3; }
  .record-table .record-table-name code { font-weight: 600; }
  .record-table :deep(.arco-table-checkbox + .record-table-name) { grid-column: 2; }
  .record-table :deep(.record-action) { grid-area: 1 / 3; }
  .record-table :deep(.record-object) { grid-column: 1 / -1; }
  .record-table :deep(.record-object + td) { grid-column: 1 / 3; }
  .record-table :deep(.record-note) { grid-column: 1 / -1; color: var(--fg-muted) !important; }
}

@container (max-width: 860px) {
  .route-path { flex-basis: 100%; }
  .route-controls { width: 100%; justify-content: flex-end; }
  .route-controls a { margin-right: auto; }
}
@container (max-width: 580px) {
  .route-path { flex-direction: column; align-items: stretch; gap: 8px; }
  .route-arrow { display: none; }
  .endpoint strong { font-size: 13px; }
  .route-controls :deep(.arco-btn) { padding-inline: 8px; }
  .job-bar { align-items: flex-start; }
  .job-status { padding-block: 5px; }
}
@media (max-width: 960px) {
  .schema-definitions { grid-template-columns: 1fr; }
  .schema-definitions > div + div { border: 0; border-top: 1px solid var(--border); }
}
@media (max-width: 660px) {
  .schema-workspace { margin: -12px; height: calc(100% + 24px); gap: 10px; }
  .schema-surface:not(.route-summary) { padding: 12px; }
  .route-summary { padding: 10px 12px 0; }
  .direction { display: none; }
  .schema-route { grid-template-columns: 1fr; gap: 10px; }
  .schema-side { padding: 12px; }
  .scope-actions > span { width: 100%; }
  .schema-filters :deep(.arco-input-wrapper) { flex-basis: 100%; max-width: none; order: 1; }
  .schema-filters :deep(.arco-select) { flex: 1; min-width: 110px; }
  .schema-table :deep(.arco-pagination) { max-width: 100%; flex-wrap: wrap; justify-content: center; row-gap: 5px; }
  .sql-preview :deep(thead), .sql-preview :deep(colgroup) { display: none; }
  .sql-preview :deep(tbody), .sql-preview :deep(tr), .sql-preview :deep(td) { display: block; }
  .sql-preview :deep(.arco-table-tr .arco-table-td:first-child) { border-bottom: none !important; background: var(--bg-surface2); }
  .sql-preview :deep(.arco-table-tr + .arco-table-tr) { border-top: 1px solid var(--border); }
  .sql-preview .muted { display: block; margin-bottom: 2px; }
  .preview-actions > :deep(.arco-btn) { padding-inline: 0; }
  .preview-actions .schema-actions { margin-left: auto; }
}
@media (max-width: 360px) {
  .route-controls :deep(.arco-btn-icon), .route-controls a :deep(svg) { display: none; }
  .preview-actions .schema-actions :deep(.arco-btn) { padding-inline: 8px; }
}
</style>
