<template>
  <section class="comparison" aria-label="表结构对照">
    <div class="summary">
      <div class="counts" aria-label="按表状态筛选">
        <button type="button" class="total" :aria-pressed="filter === 'all'" @click="filter = 'all'">
          <icon-layers /><span>全部表</span><b>{{ tables.length }}</b>
        </button>
        <button
          v-for="item in counts" :key="item.status" type="button"
          :title="item.status === 'missing' ? '包含需人工核查的缺表' : undefined"
          :aria-pressed="filter === item.status" :disabled="!item.count"
          @click="filter = filter === item.status ? 'changes' : item.status"
        >
          <i class="dot" :class="item.status" /><span>{{ item.label }}</span><b>{{ item.count }}</b>
        </button>
      </div>
      <button v-if="totalChanges" class="changes-button" type="button" @click="emit('changes', active?.table)">
        <icon-list />变更清单 <span>{{ selectedCount ? '已选 ' + selectedCount : totalChanges }}</span>
      </button>
    </div>
    <div class="panes">
      <aside aria-label="表目录">
        <div class="directory-controls">
          <div class="directory-heading"><b>表目录</b><span>{{ visibleTables.length }}</span></div>
          <a-select v-model="filter" size="small" aria-label="筛选表状态">
            <a-option value="changes">仅差异表</a-option>
            <a-option value="all">全部表</a-option>
            <a-option v-for="item in counts" :key="item.status" :value="item.status">{{ item.label }}</a-option>
          </a-select>
          <a-input v-model="search" placeholder="搜索表、字段或键名" allow-clear aria-label="搜索表、字段或键名">
            <template #prefix><icon-search /></template>
          </a-input>
          <div v-if="visibleTables.length" class="compact-selector">
            <a-select :model-value="active?.index" :options="compactOptions" allow-search aria-label="选择对照表"
              :virtual-list-props="visibleTables.length > pageSize ? { height: 220 } : undefined"
              @change="value => selectTable(Number(value))" />
          </div>
        </div>
        <div v-if="visibleTables.length > pageSize" class="directory-pages">
          <a-pagination :current="directoryPage" :total="visibleTables.length" :page-size="pageSize"
            simple size="small" @change="selectPage" />
        </div>
        <nav :key="directoryPage" class="table-list" aria-label="选择对照表">
          <button
            v-for="item in directoryRows" :key="item.index" type="button" :title="item.title"
            :aria-current="active === item ? 'true' : undefined" @click="selectTable(item.index)"
          >
            <icon-storage />
            <span class="table-name">{{ item.name }}</span>
            <span class="state" :class="item.table.status">{{ shortNames[item.table.status] }}</span>
            <span class="quantity" :title="'变更清单中有 ' + (item.table.change_ids?.length || 0) + ' 项'">{{ item.table.change_ids?.length || 0 }}</span>
          </button>
        </nav>
      </aside>
      <div v-if="active && !detail" class="empty" aria-live="polite">
        <a-alert v-if="detailError" type="error">
          {{ detailError }}
          <a-button type="text" @click="retry++">重新加载</a-button>
        </a-alert>
        <a-spin v-else :tip="'正在读取 ' + active.name + ' 的结构'" />
      </div>
      <div v-else-if="active && detail" class="detail">
        <div class="table-title">
          <h2><icon-storage aria-hidden="true" />{{ active.title }}</h2>
          <span v-if="showTableStatus" class="state" :class="active.table.status">
            <i class="dot" />{{ statusNames[active.table.status] }}
          </span>
          <span v-if="tab === 'columns' || targetMissing" class="column-counts">
            <template v-if="tab === 'columns'">源库 {{ columnCounts.source }} <icon-arrow-right /></template>
            <span v-if="targetMissing" class="state missing"><i class="dot" />目标表不存在</span>
            <template v-else>目标库 {{ columnCounts.target }}</template>
          </span>
          <span v-if="tab !== 'columns' && showReviewLegend" class="review-legend"><SchemaReviewIcon />展开标记项查看核查原因</span>
        </div>
        <a-alert v-if="tableNotice || (tab === 'columns' && showReviewLegend)" class="reason" type="warning" :show-icon="!!tableNotice">
          <div class="reason-content">
            <span v-if="tableNotice">{{ tableNotice }}</span>
            <span v-if="tab === 'columns' && showReviewLegend" class="review-legend"><SchemaReviewIcon />展开标记字段查看核查原因</span>
          </div>
        </a-alert>
        <div class="tools">
          <div class="tabs" role="group" aria-label="结构分类">
            <button
              v-for="item in tabs" :key="item.key" type="button" :aria-pressed="tab === item.key" :title="item.count + ' 个差异对象'"
              @click="chooseTab(item.key)"
            >
              {{ item.label }} <span>{{ item.count }}</span>
            </button>
          </div>
          <div class="view-controls">
            <div class="modes" role="group" aria-label="筛选对象">
              <button type="button" :aria-pressed="mode === 'changes'" @click="mode = 'changes'">仅看差异</button>
              <button type="button" :aria-pressed="mode === 'all'" @click="mode = 'all'">{{ tab === 'columns' ? '全部字段' : '全部' }}</button>
              <button v-if="tab === 'columns'" type="button" :aria-pressed="mode === 'type'" @click="mode = 'type'">
                仅类型差异 <b>{{ typeCount }}</b>
              </button>
            </div>
            <button v-if="visibleRows.length" type="button" class="toggle-all" @click="toggleAll">
              <icon-shrink v-if="allExpanded" /><icon-expand v-else />
              {{ allExpanded ? '全部收起' : '全部展开' }}
            </button>
          </div>
        </div>
        <SchemaDefinitionGrid
          v-if="visibleRows.length" :key="[active.index, tab, mode, needle].join(':')"
          :rows="visibleRows" :tab="tab" :show-all="mode === 'all'" :source-label="sourceLabel" :target-label="targetLabel"
          :expanded="expanded" :manual-reasons="manualReasons" @toggle="toggleRow"
          :table="detail" @locate="ids => emit('changes', active?.table, ids)"
        />
        <div v-else class="empty">
          <a-empty :description="emptyText" />
          <a-button v-if="mode !== 'all' && currentRows.length" type="text" @click="mode = 'all'">查看全部</a-button>
        </div>
      </div>
      <div v-else class="empty">
        <a-empty :description="!hasChanges && !needle ? '所选范围内未发现表结构差异' : '没有符合条件的表'" />
        <a-button type="text" @click="search = ''; filter = 'all'">查看全部表</a-button>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, shallowReactive, shallowRef, watch } from 'vue'
import { getSchemaTable, type SchemaComparisonStatus, type SchemaTableComparison } from '@/api/schema'
import { isTargetTableMissing, needsRowReview, objectReviewReason } from '@/utils/schemaObjectReview'
import SchemaDefinitionGrid from './SchemaDefinitionGrid.vue'
import SchemaReviewIcon from './SchemaReviewIcon.vue'

const props = defineProps<{
  tables: SchemaTableComparison[]
  jobId?: string
  sourceLabel: string
  targetLabel: string
  totalChanges: number
  manualReasons?: ReadonlyMap<string, string>
  selectedCount: number
}>()
const emit = defineEmits<{
  changes: [table?: SchemaTableComparison, ids?: string[]]
  unavailable: [message: string]
}>()
const statusNames = {
  different: '结构不同', missing: '目标缺表', extra: '目标独有', review: '需人工核查', same: '一致',
}
const shortNames = { different: '不同', missing: '缺表', extra: '独有', review: '核查', same: '一致' }
const categories = [
  { key: 'columns', label: '字段' },
  { key: 'keys', label: '索引与约束' },
  { key: 'properties', label: '表属性与注释' },
] as const
type Tab = typeof categories[number]['key']
type Row = SchemaTableComparison[Tab][number]

const hasChanges = computed(() => props.tables.some(table => table.status !== 'same'))
const filter = ref<SchemaComparisonStatus | 'all' | 'changes'>(hasChanges.value ? 'changes' : 'all')
const search = ref('')
const needle = computed(() => search.value.trim().toLocaleLowerCase())
const selectedIndex = ref<number>()
const tab = ref<Tab>('columns')
const mode = ref<'changes' | 'all' | 'type'>('changes')
function matchesStatus(table: SchemaTableComparison, status: SchemaComparisonStatus) {
  return status === 'missing' ? isTargetTableMissing(table) : table.status === status
}
const counts = computed(() => (Object.keys(statusNames) as SchemaComparisonStatus[]).map(status => ({
  status, label: statusNames[status], count: props.tables.filter(table => matchesStatus(table, status)).length,
})))

// Keep source identities distinct even when two names map to the same target.
const directory = computed(() => props.tables.map((table, index) => {
  const name = table.source_name || table.target_name || table.expected_name || ''
  const mapped = table.target_name || table.expected_name
  return { index: table.table_index ?? index, table, name, title: mapped && mapped !== name ? name + ' → ' + mapped : name }
}))
const matches = (name?: string) => name?.toLocaleLowerCase().includes(needle.value)
const matchesTable = (table: SchemaTableComparison) =>
  matches(table.source_name) || matches(table.expected_name) || matches(table.target_name)
function matchesObject(row: SchemaTableComparison['columns' | 'keys'][number]) {
  return matches(row.source?.name) || matches(row.expected?.name) || matches(row.target?.name)
}
const visibleTables = computed(() => directory.value.filter(({ table }) => {
  if (filter.value === 'changes' ? table.status === 'same' : filter.value !== 'all' && !matchesStatus(table, filter.value)) return false
  return !needle.value || matchesTable(table) || (table.search_names?.some(matches)
    ?? (table.columns.some(matchesObject) || table.keys.some(matchesObject)))
}))
const active = computed(() => visibleTables.value.find(item => item.index === selectedIndex.value) ?? visibleTables.value[0])
const pageSize = 50
const directoryPage = computed(() => Math.floor(Math.max(0, visibleTables.value.findIndex(item => item === active.value)) / pageSize) + 1)
const directoryRows = computed(() => visibleTables.value.slice((directoryPage.value - 1) * pageSize, directoryPage.value * pageSize))
const compactOptions = computed(() => visibleTables.value.map(item => ({
  value: item.index, label: item.title + ' · ' + statusNames[item.table.status],
})))

function selectPage(page: number) {
  const first = visibleTables.value[(page - 1) * pageSize]
  if (first) selectTable(first.index)
}

// The directory is searchable without loading definitions for every table.
const detail = shallowRef<SchemaTableComparison>()
const detailError = ref('')
const retry = ref(0)
watch([active, () => props.jobId, retry], async ([item, jobId], _, onCleanup) => {
  detail.value = undefined
  detailError.value = ''
  if (!item) return
  if (!jobId) {
    detail.value = item.table
    return
  }
  const request = new AbortController()
  onCleanup(() => request.abort())
  try {
    const { data } = await getSchemaTable(jobId, item.index, request.signal)
    if (!request.signal.aborted) detail.value = data
  } catch (error: any) {
    if (request.signal.aborted) return
    const message = error.response?.data?.error || '读取表结构失败'
    if ([401, 403, 404].includes(error.response?.status)) emit('unavailable', message)
    else detailError.value = message
  }
}, { immediate: true })

const targetMissing = computed(() => isTargetTableMissing(detail.value))
const columnCounts = computed(() => {
  const table = detail.value
  function count(side: 'source' | 'target', name?: string) {
    if (!table || !name) return table?.status === 'review' ? '未匹配' : '无此表'
    const n = table.columns.filter(row => row[side]).length
    return n ? n + ' 列' : '列定义不可见'
  }
  return { source: count('source', table?.source_name), target: count('target', table?.target_name) }
})
const tabs = computed(() => categories.map(item => ({
  ...item, count: detail.value?.[item.key].filter(row => row.status !== 'same').length ?? 0,
})))
const searchObjects = computed(() => !!needle.value && !!active.value && !matchesTable(active.value.table))
const currentRows = computed(() => {
  const table = detail.value
  if (!table) return []
  return tab.value !== 'properties' && searchObjects.value ? table[tab.value].filter(matchesObject) : table[tab.value]
})
const typeCount = computed(() => currentRows.value.filter(row => row.changed_fields?.includes('type')).length)
const visibleRows = computed(() => currentRows.value.filter(row => {
  if (mode.value === 'type') return row.changed_fields?.includes('type')
  return mode.value === 'all' || row.status !== 'same'
}))
const showReviewLegend = computed(() => {
  const table = detail.value
  return !!table && visibleRows.value.some(row =>
    needsRowReview(row, table, tab.value === 'columns' ? undefined : objectReviewReason(row, props.manualReasons)),
  )
})
const showTableStatus = computed(() => {
  if (targetMissing.value) return false
  const status = active.value?.table.status
  if (status === 'review') return !showReviewLegend.value && (tab.value === 'columns' || !!tableNotice.value)
  return tab.value === 'columns' || status !== 'different'
})
const tableNotice = computed(() => {
  const reason = active.value?.table.reason
  // A table summary may repeat one object's reason. Keep it with that
  // object instead of showing it on unrelated tabs, even after filtering.
  if (!reason || tab.value === 'columns') return reason
  const table = detail.value
  if (table?.columns.some(row => row.reason === reason) ||
      table?.keys.some(row => objectReviewReason(row) === reason) ||
      table?.properties.some(row => objectReviewReason(row, props.manualReasons) === reason)) return
  return reason
})
// Preserve expansion across local filters, even if the displayed row indices change.
const expanded = shallowReactive(new Set<Row>())
const allExpanded = computed(() => visibleRows.value.length > 0 && visibleRows.value.every(row => expanded.has(row)))

function toggleRow(row: Row) {
  if (!expanded.delete(row)) expanded.add(row)
}

function toggleAll() {
  const collapse = allExpanded.value
  for (const row of visibleRows.value) {
    if (collapse) expanded.delete(row)
    else expanded.add(row)
  }
}

watch(active, () => expanded.clear())
const emptyText = computed(() => {
  if (!currentRows.value.length) return '本表没有可展示的' + tabs.value.find(item => item.key === tab.value)?.label
  return mode.value === 'type' ? '没有类型差异' : '此分类没有差异'
})

function chooseTab(key: Tab) {
  tab.value = key
  mode.value = currentRows.value.some(row => row.status !== 'same') ? 'changes' : 'all'
}

function selectTable(index: number) {
  selectedIndex.value = index
}

watch([detail, needle], () => {
  if (searchObjects.value) chooseTab(detail.value?.columns.some(matchesObject) ? 'columns' : 'keys')
  else chooseTab(tabs.value.find(item => item.count)?.key ?? 'columns')
}, { immediate: true })
</script>

<style scoped>
.comparison {
  container-type: inline-size;
  min-width: 0;
  background: var(--bg-surface);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  box-shadow: var(--shadow-sm);
  overflow: hidden;
  color: var(--fg-secondary);
  --green: #15803d;
  --green-light: #ebfaf1;
}
.same { --tone: #547562; --marker: #57b787; }
.different { --tone: #a44c08; --marker: #f59e0b; }
.missing { --tone: #b4232b; --marker: #ef626a; }
.extra { --tone: #1d5cbc; --marker: #4287ef; }
.review { --tone: #7040b8; --marker: #9665d6; }
.dot { width: 7px; height: 7px; flex: none; background: var(--marker); border-radius: 50%; }
.state { color: var(--tone); font-size: 12px; }
button:where(:not(.arco-btn)) { cursor: pointer; background: none; border: 0; padding: 0; color: inherit; font: inherit; }
button:focus-visible { outline: 2px solid var(--accent-indigo); outline-offset: -2px; }
.summary, .counts, .counts button, .changes-button, .directory-heading, .table-title, .state, .column-counts,
.tools, .tabs, .view-controls, .modes, .toggle-all { display: flex; align-items: center; gap: 8px; }
.summary, .tools, .tabs, .table-title, .view-controls, .modes { flex-wrap: wrap; }
.summary, .tools { justify-content: space-between; }
.summary { padding: 10px 16px; border-bottom: 1px solid var(--border); }
.counts { flex: 1; flex-wrap: wrap; gap: 4px clamp(4px, 1.2cqi, 18px); }
.counts button { justify-content: center; font-size: 13px; border-radius: var(--radius-sm); padding: 5px 8px; gap: 7px; }
.counts b { color: var(--fg-primary); font-size: 18px; line-height: 24px; font-variant-numeric: tabular-nums; }
.total :deep(svg) { font-size: 16px; color: var(--green); }
.counts button:disabled { cursor: default; color: var(--fg-muted); }
.counts button:disabled b { color: #94a3b8; font-weight: 500; }
.counts button:disabled .dot { background: var(--border-strong); }
.counts button:hover:not(:disabled) { background: var(--bg-muted); }
.counts button[aria-pressed=true] { color: #166534; background: var(--green-light); box-shadow: inset 0 0 0 1px #a7e4bf; }
.changes-button { height: 32px; padding-inline: 12px; color: #166534; font-size: 13px; font-weight: 600; background: #f4fcf7; border: 1px solid #a7dbbb; border-radius: var(--radius-sm); }
.changes-button:hover { background: #e1f8e9; border-color: #69c091; }
.changes-button span { font-size: 12px; background: #d8f5e3; padding: 2px 6px; border-radius: 5px; }
.panes { display: grid; grid-template-columns: clamp(244px, 22%, 298px) minmax(0, 1fr); height: max(510px, calc(100dvh - 250px)); }
aside, .detail { display: flex; min-width: 0; min-height: 0; flex-direction: column; }
.detail { container-type: inline-size; }
aside { border-right: 1px solid var(--border); background: #fcfdfe; }
.directory-controls { display: grid; align-items: center; grid-template-columns: minmax(0, 1fr) 106px; gap: 10px; padding: 13px 12px 12px; }
.directory-heading { color: var(--fg-primary); font-size: 14px; gap: 6px; }
.directory-heading span, .tabs span { color: var(--fg-muted); font-size: 12px; background: var(--bg-muted); border-radius: 5px; padding: 2px 6px; font-variant-numeric: tabular-nums; }
.directory-controls :deep(.arco-input-wrapper) { grid-column: 1 / -1; }
.directory-controls :deep(.arco-input), .directory-controls :deep(.arco-select-view) { font-size: 13px; }
.directory-controls .compact-selector { display: none; min-width: 0; }
.table-list { overflow-y: auto; padding: 8px; border-top: 1px solid var(--border); }
.directory-pages { display: flex; justify-content: center; padding: 0 8px 8px; }
.table-list button { display: grid; align-items: center; grid-template-columns: 15px minmax(0, 1fr) auto minmax(22px, auto); gap: 7px; width: 100%; padding: 10px 8px; margin-bottom: 2px; border-radius: var(--radius-sm); }
.table-list button:hover { background: var(--bg-muted); }
.table-list button[aria-current=true] { background: #e6f7ed; color: #166534; box-shadow: inset 3px 0 #16a34a; }
.table-list button :deep(svg) { color: #8392a7; }
.table-list button[aria-current=true] :deep(svg) { color: var(--green); }
.table-name { text-align: left; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; font: 13px/1.55 var(--font-mono); }
.table-list button[aria-current=true] .table-name { font-weight: 600; }
.quantity { color: var(--fg-secondary); font: 600 12px/20px var(--font-sans); font-variant-numeric: tabular-nums; background: var(--bg-muted); padding-inline: 4px; border-radius: 5px; }
[aria-current=true] .quantity { background: #fff; color: #166534; }
.table-title { padding: 14px 18px 6px; }
h2 { display: flex; align-items: flex-start; gap: 8px; min-width: 0; margin: 0; font: 600 16px/1.5 var(--font-mono); color: var(--fg-primary); overflow-wrap: anywhere; }
h2 :deep(.arco-icon) { flex: none; margin-top: 3px; font-size: 18px; color: var(--green); }
.table-title .state { gap: 5px; margin-left: 5px; }
.column-counts { margin-left: auto; color: var(--fg-muted); font-size: 12px; }
.reason { margin: 4px 16px; width: auto; overflow-wrap: anywhere; flex: none; }
.reason-content { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; }
.review-legend { display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: #854d0e; }
.table-title .review-legend { margin-left: auto; }
.tools { padding: 0 16px; gap: 0 12px; }
.tabs { gap: 18px; }
.tabs button { display: flex; align-items: center; gap: 6px; font-size: 13px; padding: 12px 0; border-bottom: 2px solid transparent; }
.tabs button:hover, .toggle-all:hover { color: var(--green); }
.tabs button[aria-pressed=true] { color: var(--green); border-color: #16a34a; font-weight: 600; }
.tabs button[aria-pressed=true] span { background: #dcfce7; color: #166534; }
.view-controls { margin: 5px 0 8px; gap: 12px; }
.modes { background: #f0f3f7; border-radius: 7px; gap: 1px; padding: 3px; }
.modes button, .toggle-all { font-size: 12px; padding: 5px 8px; border-radius: 5px; line-height: 16px; }
.modes button:hover { color: var(--green); }
.modes button[aria-pressed=true] { color: #166534; font-weight: 600; background: white; box-shadow: 0 1px 3px #0f172a1a; }
.toggle-all { gap: 5px; padding-inline: 0; }
.toggle-all :deep(svg) { font-size: 14px; }
.empty { align-self: center; margin: auto; text-align: center; padding: 30px 0; }
@container (max-width: 915px) {
  .panes { grid-template-columns: minmax(0, 1fr); grid-template-rows: auto minmax(0, 1fr); height: auto; }
  aside { border-right: none; border-bottom: 1px solid var(--border); }
  .directory-controls { grid-template-columns: minmax(0, 1fr) 118px minmax(0, 1fr); }
  .directory-controls :deep(.arco-input-wrapper) { grid-column: 1; grid-row: 1; }
  .directory-controls .compact-selector { display: block; }
  .table-list, .directory-heading, .directory-pages { display: none; }
  .detail { max-height: max(540px, 74dvh); }
  .counts { gap: 4px; }
  .counts button { font-size: 12px; padding-inline: 6px; gap: 4px; }
  .counts b { font-size: 15px; }
}
@container (max-width: 700px) {
  .summary { padding: 8px 10px; }
  .counts { display: grid; flex: 1 0 100%; grid-template-columns: repeat(3, minmax(0,1fr)); }
  .counts button { padding: 2px 1px; }
  .changes-button { margin-left: auto; }
  .directory-controls { grid-template-columns: minmax(0, 1fr) 111px; gap: 6px; padding: 10px; }
  .compact-selector { grid-column: 1 / -1; }
  .table-title { padding: 10px; }
  .table-title h2 { font-size: 14px; }
  .reason { margin-inline: 10px; padding-inline: 10px; }
  .tools { padding: 0 10px; }
  .tabs { gap: 12px; }
  .tabs button { gap: 4px; font-size: 12px; padding: 8px 0; }
  .view-controls { width: 100%; justify-content: space-between; margin-block: 8px; gap: 6px; }
  .modes button { padding: 5px 6px; }
}
@container (max-width: 410px) {
  .counts { grid-template-columns: repeat(2, minmax(0,1fr)); }
}
@container (max-width: 365px) {
  .tabs { gap: 8px; }
  .tabs span { padding-inline: 4px; }
  .modes button { padding-inline: 4px; }
  .toggle-all { margin-left: auto; }
}
@container (max-width: 320px) {
  .counts .dot, .total :deep(svg) { display: none; }
  .table-title h2 { font-size: 12px; gap: 4px; }
  .reason { font-size: 12px; padding: 6px 8px; }
  .modes button, .toggle-all { font-size: 11px; }
  .toggle-all { gap: 2px; }
  .modes button { padding-inline: 3px; }
}
</style>
