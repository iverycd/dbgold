<template>
  <section class="comparison" aria-label="表结构对照">
    <div class="summary">
      <div class="counts" aria-label="按表状态筛选">
        <button type="button" class="total" :aria-pressed="filter === 'all'" @click="filter = 'all'">
          <span>全部表</span><b>{{ tables.length.toLocaleString('zh-CN') }}</b>
        </button>
        <button
          v-for="item in counts" :key="item.status" type="button"
          :title="item.status === 'missing' ? '包含需人工核查的缺表' : undefined"
          :aria-pressed="filter === item.status" :disabled="!item.count"
          @click="filter = filter === item.status ? 'changes' : item.status"
        >
          <span>{{ item.label }}</span><b>{{ item.count.toLocaleString('zh-CN') }}</b>
        </button>
      </div>
      <button class="changes-button" type="button" :disabled="!totalChanges" @click="emit('changes', active?.table)">
        <icon-list />变更清单 <b>{{ totalChanges.toLocaleString('zh-CN') }}</b>
        <span v-if="selectedCount">已选 {{ selectedCount.toLocaleString('zh-CN') }}</span>
      </button>
    </div>
    <div class="panes">
      <aside aria-label="表目录">
        <div class="directory-controls">
          <div class="directory-heading"><b>表目录</b><span>{{ visibleTables.length.toLocaleString('zh-CN') }}</span></div>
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
        <nav :key="directoryPage" class="table-list" aria-label="选择对照表">
          <button
            v-for="item in directoryRows" :key="item.index" type="button" :title="item.title"
            :aria-current="active === item ? 'true' : undefined" @click="selectTable(item.index)"
          >
            <span class="table-name">{{ item.name }}</span>
            <span class="state">{{ shortNames[item.table.status] }}</span>
            <span class="quantity" :title="'变更清单中有 ' + (item.table.change_ids?.length || 0) + ' 项'">{{ item.table.change_ids?.length || 0 }}</span>
          </button>
        </nav>
        <div v-if="visibleTables.length > pageSize" class="directory-pages">
          <a-pagination :current="directoryPage" :total="visibleTables.length" :page-size="pageSize"
            simple size="small" @change="selectPage" />
        </div>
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
          <h2>{{ active.title }}</h2>
          <span v-if="showTableStatus" class="state" :class="active.table.status">
            {{ statusNames[active.table.status] }}
          </span>
          <span v-if="tab === 'columns' || targetMissing" class="column-counts">
            <template v-if="tab === 'columns'">源库 {{ columnCounts.source }} <icon-arrow-right /></template>
            <span v-if="targetMissing" class="state missing">目标表不存在</span>
            <template v-else>目标库 {{ columnCounts.target }}</template>
          </span>
          <span v-if="tab !== 'columns' && showReviewLegend" class="review-legend"><SchemaReviewIcon />展开标记项查看核查原因</span>
        </div>
        <div v-if="tableNotice || (tab === 'columns' && showReviewLegend)" class="reason-content">
          <span v-if="tableNotice"><SchemaReviewIcon />{{ tableNotice }}</span>
          <span v-else class="review-legend">
            <SchemaReviewIcon />展开标记字段查看核查原因
          </span>
        </div>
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
  display: flex;
  flex-direction: column;
  flex: 1 0 auto;
  min-width: 0;
  background: var(--bg-surface);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  overflow: hidden;
  color: var(--fg-secondary);
}
button:where(:not(.arco-btn)) { cursor: pointer; background: none; border: 0; padding: 0; color: inherit; font: inherit; }
button:focus-visible { outline: 2px solid var(--green); outline-offset: -2px; }
.summary, .counts, .counts button, .changes-button, .directory-heading, .table-title, .column-counts,
.tools, .tabs, .view-controls, .modes, .toggle-all { display: flex; align-items: center; gap: 8px; }
.summary, .tools, .tabs, .table-title, .view-controls, .modes { flex-wrap: wrap; }
.summary, .tools { justify-content: space-between; }
.summary, .table-title, .tools, .reason-content { flex: none; }

/* Status counts are independent filters. A missing table may also need review. */
.summary { padding: 9px 16px 9px 8px; border-bottom: 1px solid var(--border); font-variant-numeric: tabular-nums; }
.counts { flex: 1; flex-wrap: wrap; gap: 4px clamp(0px, 1cqi - 7px, 14px); }
.counts button { justify-content: center; font-size: 13px; border-radius: var(--radius-sm); padding: 4px 9px; gap: 7px; }
.counts b { color: var(--fg-primary); font-size: 15px; line-height: 24px; font-weight: 600; }
.total { position: relative; margin-right: 9px; }
.total::after { content: ''; position: absolute; right: -6px; height: 16px; width: 1px; background: var(--border); }
.counts button:hover:not(:disabled) { background: var(--bg-muted); }
.counts button[aria-pressed=true], .counts button[aria-pressed=true] b { color: var(--green); background: var(--green-light); font-weight: 600; }
.counts button:disabled, .counts button:disabled b, .changes-button:disabled { color: var(--fg-muted); cursor: default; font-weight: 400; }
.changes-button { min-height: 32px; margin-left: auto; padding: 5px 12px; color: var(--green); font-size: 13px; font-weight: 600; border-radius: var(--radius-sm); background: #eff9f4; }
.changes-button:not(:disabled):hover { background: #dbf4e7; }
.changes-button:disabled { background: var(--bg-surface2); }
.changes-button span { border-left: 1px solid #b7decb; padding-left: 8px; font-size: 12px; }

/* Fill the remaining space below the task header as it wraps or expands. */
.panes { display: grid; grid-template-columns: clamp(252px, 23%, 310px) minmax(0, 1fr); grid-template-rows: minmax(0, 1fr); flex: 1 0 380px; min-height: 0; }
aside, .detail { display: flex; min-width: 0; min-height: 0; flex-direction: column; }
aside { border-right: 1px solid var(--border); background: var(--bg-surface2); }
.directory-controls { display: grid; align-items: center; grid-template-columns: minmax(0, 1fr) 110px; gap: 10px; padding: 12px; }
.directory-heading { color: var(--fg-primary); font-size: 14px; }
.directory-heading span { color: var(--fg-muted); font-size: 12px; font-variant-numeric: tabular-nums; }
.directory-controls :deep(.arco-input-wrapper) { grid-column: 1 / -1; }
.directory-controls :deep(.arco-input), .directory-controls :deep(.arco-select-view) { font-size: 13px; }
.directory-controls :deep(.arco-select-view) { border-radius: var(--radius-sm); }
.directory-controls .compact-selector { display: none; min-width: 0; }
.table-list { flex: 1; overflow-y: auto; padding: 0 8px 8px; scrollbar-width: thin; }
.directory-pages { display: flex; justify-content: center; padding: 8px; border-top: 1px solid var(--border); }
.table-list button { display: grid; align-items: center; grid-template-columns: minmax(0, 1fr) auto minmax(20px, auto); gap: 7px; width: 100%; padding: 8px 10px; margin-bottom: 2px; border-radius: var(--radius-sm); }
.table-list button:hover { background: #edf1f5; }
.table-list button[aria-current=true] { background: var(--green-light); color: var(--green); box-shadow: inset 3px 0 var(--green); }
.table-name { text-align: left; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; font: 13px/20px var(--font-mono); }
.table-list .state, .quantity { font-size: 12px; color: var(--fg-muted); }
.quantity { text-align: right; font-variant-numeric: tabular-nums; }
.table-list [aria-current] :is(.table-name, .quantity) { font-weight: 600; color: var(--green); }

/* Table context, review reasons and tools */
.detail { container-type: inline-size; overflow: auto; }
.detail :deep(.grid-scroll) { min-height: 160px; }
.table-title { padding: 13px 16px 5px; gap: 5px 12px; }
h2 { min-width: 0; margin: 0; font: 600 16px/1.5 var(--font-mono); color: var(--fg-primary); overflow-wrap: anywhere; }
.column-counts { margin-left: auto; color: var(--fg-muted); font-size: 12px; flex-wrap: wrap; }
.state { color: var(--green); font-size: 12px; }
.missing { color: #b4232b; }
.extra { color: #245fae; }
.different, .review { color: #99520f; }
.reason-content { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; padding: 0 16px 4px; line-height: 1.55; color: #94500b; font-size: 13px; }
.reason-content span, .review-legend { display: inline-flex; align-items: flex-start; gap: 6px; overflow-wrap: anywhere; }
.reason-content svg, .review-legend svg { flex: none; margin-top: 2px; }
.review-legend { font-size: 12px; color: #875021; line-height: 20px; }
.table-title .review-legend { margin-left: auto; }
.tools { padding: 0 16px; gap: 0 10px; }
.tabs { gap: 18px; }
.tabs button { display: flex; align-items: center; gap: 5px; font-size: 13px; padding: 12px 0; border-bottom: 2px solid transparent; }
.tabs span { font-size: 12px; color: var(--fg-muted); font-variant-numeric: tabular-nums; }
.tabs button:hover, .toggle-all:hover, .modes button:hover { color: var(--green); }
.tabs button[aria-pressed=true] { color: var(--green); border-color: currentColor; font-weight: 600; }
.tabs button[aria-pressed=true] span { color: inherit; }
.view-controls { margin: 4px 0 7px; gap: 12px; }
.modes { background: var(--bg-muted); border-radius: 7px; gap: 1px; padding: 3px; }
.modes button, .toggle-all { font-size: 12px; padding: 5px 8px; border-radius: 5px; line-height: 16px; }
.modes button[aria-pressed=true] { color: var(--green); font-weight: 600; background: white; box-shadow: 0 1px 3px #0f172a19; }
.toggle-all { gap: 5px; padding-inline: 0; }
.empty { align-self: center; text-align: center; margin: auto; padding: 30px 0; min-width: 0; max-width: 100%; overflow-wrap: anywhere; }

@container (max-width: 1060px) {
  .counts { gap: 4px; }
  .counts button { padding-inline: 6px; gap: 5px; }
  .counts b { font-size: 14px; }
}
@container (max-width: 915px) {
  .panes { grid-template-columns: minmax(0, 1fr); grid-template-rows: auto 1fr; flex-basis: auto; }
  .detail { overflow: visible; }
  .detail :deep(.grid-scroll) { max-height: max(340px, 62dvh); }
  aside { border-right: none; border-bottom: 1px solid var(--border); }
  .directory-controls { grid-template-columns: minmax(0, 1fr) 118px minmax(0, 1fr); padding: 10px 12px; }
  .directory-controls :deep(.arco-input-wrapper) { grid-column: 1; grid-row: 1; }
  .directory-controls .compact-selector { display: block; }
  .table-list, .directory-heading, .directory-pages, .total::after { display: none; }
  .total { margin-right: 0; }
  .counts button { font-size: 12px; padding-inline: 4px; gap: 4px; }
}
@container (max-width: 790px) {
  .summary { padding: 8px 10px; }
  .counts { display: grid; grid-template-columns: repeat(3, minmax(0,1fr)); }
  .counts button { padding: 2px 1px; }
}
@container (max-width: 620px) {
  .counts { flex-basis: 100%; }
  .directory-controls { grid-template-columns: minmax(0, 1fr) 111px; gap: 6px; padding: 10px; }
  .compact-selector { grid-column: 1 / -1; }
}
@container (max-width: 700px) {
  .table-title { padding: 10px; }
  .table-title h2 { font-size: 14px; }
  .reason-content { padding-inline: 10px; }
  .tools { padding: 0 10px; }
  .tabs { gap: 12px; }
  .tabs button { gap: 4px; font-size: 12px; padding: 8px 0; }
  .view-controls { width: 100%; justify-content: space-between; margin-block: 8px; gap: 6px; }
  .modes button { padding: 5px 6px; }
}
@container (max-width: 410px) {
  .counts { gap: 2px; }
  .counts button { gap: 3px; }
  .counts b { font-size: 13px; }
  .tabs { gap: 10px; }
  .modes button { padding-inline: 4px; }
  .toggle-all { margin-left: auto; }
}
@container (max-width: 348px) {
  .counts { grid-template-columns: repeat(2, minmax(0,1fr)); }
}
</style>
