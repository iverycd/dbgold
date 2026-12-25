<template>
  <section ref="browser" class="failure-browser" aria-label="失败明细">
    <div :inert="!!selected" :class="{ 'object-view': !grouped, 'behind-detail': selected && inline }">
      <div class="toolbar">
        <div class="modes" role="group" aria-label="查看方式">
          <button type="button" :aria-pressed="grouped" @click="changeView(true)">按错误原因</button>
          <button type="button" :aria-pressed="!grouped" @click="changeView(false)">按失败对象</button>
        </div>
        <div class="filters">
          <select v-if="categories.length > 1" v-model="category" aria-label="对象类型">
            <option value="">全部类型</option>
            <option v-for="name in categories" :key="name" :value="name">{{ name }}</option>
          </select>
          <a-input v-model="query" allow-clear size="small" aria-label="搜索对象或报错" placeholder="搜索对象或报错">
            <template #prefix><icon-search /></template>
          </a-input>
        </div>
      </div>
      <div v-if="currentGroup" class="scope">
        <button type="button" class="link" @click="changeView(true)">‹ 返回分组</button>
        <span class="trim" :title="currentGroup.reason">{{ currentGroup.reason }}</span>
      </div>
      <div v-if="result.missing.length" class="missing" role="status">
        <div v-for="entry in result.missing" :key="entry.key">{{ entry.category }}：另有 {{ entry.missing }} 项未保存错误明细，请查看任务执行日志。</div>
      </div>
      <div v-if="total" ref="list" class="table-scroll">
        <table>
          <thead>
            <tr>
              <th class="category">对象类型</th>
              <th class="stage">失败阶段</th>
              <th>{{ grouped ? '错误原因' : '失败对象' }}</th>
              <th v-if="grouped" class="count">失败项数</th>
              <th class="action">操作</th>
            </tr>
          </thead>
          <tbody v-if="grouped">
            <tr v-for="group in shownGroups" :key="group.key">
              <td class="category">{{ group.category }}</td>
              <td class="stage">{{ group.stageLabel }}</td>
              <td>
                <div class="mobile-context">{{ group.category }} · {{ group.stageLabel }}</div>
                <div class="trim" :title="group.reason">{{ group.reason }}</div>
              </td>
              <td class="count"><strong>{{ group.entries.length }}</strong></td>
              <td class="action">
                <button type="button" class="link" @click="showGroup(group)">查看对象</button>
              </td>
            </tr>
          </tbody>
          <tbody v-else>
            <tr v-for="record in shownRecords" :key="record.key">
              <td class="category">{{ record.category }}</td>
              <td class="stage">{{ record.stageLabel }}</td>
              <td>
                <div class="mobile-context">{{ record.category }} · {{ record.stageLabel }}</div>
                <strong class="trim" :title="record.name">{{ record.name }}</strong>
                <div class="trim message">{{ record.item.error || record.item.driver_error?.message || '未保存报错原文' }}</div>
              </td>
              <td class="action">
                <button type="button" class="link" :aria-label="'查看 ' + record.name + ' 详情'" @click="showDetail(record, $event)">详情</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div v-else class="empty">{{ query ? '未找到匹配的失败记录' : '暂无可查看的失败明细' }}</div>
      <div class="pager">
        <span role="status">{{ grouped ? total + ' 组 · ' + result.records.length + ' 项失败' : '共 ' + total + ' 项失败' }}</span>
        <template v-if="total > 5">
          <a-pagination v-if="total > pageSize" :current="page" :total="total" :page-size="pageSize"
            :simple="narrow" size="small" @change="changePage" />
          <select v-model.number="pageSize" aria-label="每页条数">
            <option v-for="size in [5, 10, 20, 50]" :key="size" :value="size">{{ size }} 条/页</option>
          </select>
        </template>
      </div>
    </div>
    <MigrationFailureDetail v-if="selected" :entry="selected" :inline="inline" :repairable="!disableRepair && !!selected.item.repairKind"
      @close="closeDetail" @repair="repair" />
  </section>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import type { ObjectResult } from '@/api/migration'
import { groupFailures, type FailureEntry, type FailureGroup, type FailureRecord } from '@/utils/migrationFailureGroups'
import { describeFailure } from '@/utils/migrationReport'
import MigrationFailureDetail from './MigrationFailureDetail.vue'

const props = defineProps<{ entries?: FailureEntry[]; views?: ObjectResult[]; initialCategory?: string; disableRepair?: boolean }>()
const emit = defineEmits<{ repair: [kind: string, item: ObjectResult] }>()
const browser = ref<HTMLElement>()
const list = ref<HTMLElement>()
const narrow = ref(false)
const inline = ref(false)
const selected = shallowRef<FailureRecord>()
let trigger: HTMLElement | null = null
let observer: ResizeObserver | undefined

const entries = computed<FailureEntry[]>(() => props.entries ?? (props.views ?? []).flatMap((view, index) => {
  if (!view.error && !view.driver_error?.message) return []
  const item = { ...view, ...describeFailure(view, 'views') }
  return [{ key: 'view:' + index, kind: 'views', name: view.name, category: '视图', stageLabel: item.stageLabel, item }]
}))
const categories = computed(() => Array.from(new Set(entries.value.map(entry => entry.category))))
const category = ref(props.initialCategory ?? '')
const query = ref('')
const grouped = ref(true)
const currentGroup = shallowRef<FailureGroup>()
const result = computed(() => groupFailures(currentGroup.value?.entries ?? entries.value, query.value, category.value))
const records = computed(() => result.value.records)
const total = computed(() => grouped.value ? result.value.groups.length : records.value.length)
const pageSize = ref(10)
const page = ref(1)
const start = computed(() => (page.value - 1) * pageSize.value)
const shownGroups = computed(() => result.value.groups.slice(start.value, start.value + pageSize.value))
const shownRecords = computed(() => records.value.slice(start.value, start.value + pageSize.value))
let groupPage = 1
let groupOffset = 0
let groupQuery = ''
let groupIndex = 0

function changePage(number: number) {
  page.value = number
  if (list.value) list.value.scrollTop = 0
}
function changeView(byReason: boolean) {
  const returning = byReason && currentGroup.value
  if (byReason === grouped.value && !currentGroup.value) return
  currentGroup.value = undefined
  grouped.value = byReason
  if (returning) query.value = groupQuery
  changePage(returning ? groupPage : 1)
  if (returning) nextTick(() => {
    if (!list.value) return
    list.value.scrollTop = groupOffset
    list.value.querySelectorAll<HTMLButtonElement>('tbody button')[groupIndex]?.focus({ preventScroll: true })
  })
}
function showGroup(group: FailureGroup) {
  groupPage = page.value
  groupOffset = list.value?.scrollTop ?? 0
  groupQuery = query.value
  groupIndex = shownGroups.value.indexOf(group)
  // Clearing an object search inside a group must reveal all its members.
  currentGroup.value = groupQuery.trim()
    ? groupFailures(entries.value, '', category.value).groups.find(g => g.entries.includes(group.entries[0])) ?? group
    : group
  grouped.value = false
  changePage(1)
  nextTick(() => browser.value?.querySelector<HTMLButtonElement>('.scope button')?.focus({ preventScroll: true }))
}
function showDetail(entry: FailureRecord, event: MouseEvent) {
  trigger = event.currentTarget as HTMLElement
  inline.value = (browser.value?.clientWidth ?? 0) < 760
  selected.value = entry
}
function closeDetail() {
  selected.value = undefined
  const button = trigger
  trigger = null
  nextTick(() => button?.focus({ preventScroll: true }))
}
function repair() {
  const item = selected.value?.item
  if (!item?.repairKind) return
  selected.value = undefined
  trigger = null
  emit('repair', item.repairKind, item)
}

watch(query, () => changePage(1), { flush: 'sync' })
watch(category, () => {
  currentGroup.value = undefined
  changePage(1)
})
watch(pageSize, () => {
  groupPage = 1
  groupOffset = 0
  groupIndex = 0
  changePage(1)
})
watch(entries, () => {
  selected.value = undefined
  trigger = null
  query.value = ''
  category.value = props.initialCategory ?? ''
  currentGroup.value = undefined
  grouped.value = true
  pageSize.value = 10
  changePage(1)
})
onMounted(() => {
  if (!browser.value || typeof ResizeObserver === 'undefined') return
  observer = new ResizeObserver(([entry]) => { narrow.value = entry.contentRect.width < 620 })
  observer.observe(browser.value)
})
onUnmounted(() => observer?.disconnect())
</script>

<style scoped>
.failure-browser {
  min-width: 0;
  position: relative;
  container: failure-list / inline-size;
  color: var(--color-text-1);
  font-size: 13px;
  line-height: 1.5;
}
.behind-detail { visibility: hidden; }
@container failure-list (width < 760px) {
  .object-view { min-height: min(50vh, 320px); }
}
.toolbar, .filters, .scope, .pager, .modes { display: flex; align-items: center; gap: 10px; }
.toolbar, .pager { flex-wrap: wrap; justify-content: space-between; }
.toolbar { padding: 2px 0 12px; }
.modes { gap: 2px; background: var(--color-fill-2); border-radius: 7px; padding: 3px; }
button, select { cursor: pointer; font: inherit; color: inherit; }
select { height: 30px; border: 1px solid var(--color-border-2); padding: 0 7px; border-radius: 5px; background: var(--color-bg-1); }
.modes button, .link { border: none; background: transparent; color: var(--color-text-2); padding: 5px 12px; border-radius: 5px; }
.modes button[aria-pressed="true"] { background: var(--color-bg-1); color: #15803d; box-shadow: var(--shadow-sm); font-weight: 600; }
.filters { flex: 1 1 300px; max-width: 430px; min-width: 0; }
.filters select { max-width: 42%; }
.filters :deep(.arco-input-wrapper) { flex: 1; min-width: 0; border-radius: 5px; }
.scope { padding: 0 0 8px; }
.scope button { flex: none; }
.missing { margin: 0 0 10px; max-height: 86px; overflow: auto; background: #fff7e6; color: #92400e; padding: 8px 12px; border-radius: 6px; }
.table-scroll { max-height: min(480px, 50vh); border: 1px solid var(--color-border-2); border-radius: 8px; overflow: auto; }
table { width: 100%; border-collapse: separate; border-spacing: 0; table-layout: fixed; text-align: left; }
th, td { padding: 8px 14px; overflow-wrap: anywhere; }
th { position: sticky; top: 0; z-index: 1; color: var(--color-text-3); background: var(--color-bg-2); font-weight: 500; font-size: 12px; }
td { border-top: 1px solid var(--color-border-1); }
tbody tr:hover, tr:focus-within { background: var(--color-fill-1); }
.category { width: 115px; }
.stage { width: 180px; }
.action { width: 86px; text-align: right; }
.link { padding: 3px 0; color: #15803d; font-weight: 500; }
.link:hover { text-decoration: underline; }
.count { width: 92px; text-align: right; font-variant-numeric: tabular-nums; }
.count strong { color: #c73936; }
.trim { display: block; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mobile-context { display: none; }
.message, .pager, .mobile-context, .empty { color: var(--color-text-3); font-size: 12px; }
.pager { padding-top: 10px; justify-content: flex-end; }
.pager > span { margin-right: auto; }
.empty { text-align: center; padding: 28px; background: var(--color-fill-1); border-radius: 6px; }
@container failure-list (max-width: 720px) {
  .category, .stage { display: none; }
  .mobile-context { display: block; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; }
  .filters { max-width: none; }
  th, td { padding: 8px; }
  .action, .count { width: 66px; }
  .count { white-space: nowrap; }
  .pager { gap: 6px; }
}
@container failure-list (max-width: 440px) {
  .pager > span { flex-basis: 100%; }
  .pager { justify-content: space-between; }
  .modes { flex: 1; }
  .modes button { flex: 1; }
}
</style>
