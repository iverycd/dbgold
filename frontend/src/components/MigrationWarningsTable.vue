<template>
  <section class="warning-panel" aria-label="迁移告警与提示">
    <h4 v-if="showSummary">迁移告警与提示</h4>
    <div v-if="showSummary" class="warning-stats">
      <div v-for="stat in summary.levels" :key="stat.level">
        <span>{{ stat.label }}</span>
        <strong :class="stat.groupCount > 0 && 'warning-' + stat.level">{{ stat.groupCount }} 组</strong>
        <span>{{ stat.detailCount }} 条</span>
      </div>
    </div>
    <div class="warning-toolbar">
      <span>{{ summary.groups.length }} 组 · {{ summary.detailCount }} 条明细<span v-if="summary.tableCount"> · 涉及 {{ summary.tableCount }} {{ unit }}</span></span>
      <a-button v-if="summary.groups.length > 1" type="text" size="small" class="warning-toggle-all" @click="toggleAll">
        {{ allExpanded ? '全部收起' : '全部展开' }}
      </a-button>
    </div>
    <div class="warning-groups">
      <div class="group-grid group-heading" aria-hidden="true">
        <span></span><span>级别</span><span>原因</span><span>{{ summary.mongo ? '涉及集合数' : '涉及表数' }}</span><span>明细条数</span>
      </div>
      <div v-for="group in summary.groups" :key="group.key" class="group-row">
        <button type="button" class="group-grid warning-group" :aria-expanded="expanded.has(group.key)" @click="toggle(group.key)">
          <span class="caret" aria-hidden="true"></span>
          <a-tag :color="tagColor[group.level]">{{ group.label }}</a-tag>
          <span><span class="group-title">{{ group.title }}</span><small>{{ group.impact }}</small></span>
          <span :aria-label="group.tableCount ? group.tableCount + ' ' + unit : '未记录范围'">{{ group.tableCount || '—' }}<span v-if="group.tableCount" class="mobile-unit"> {{ unit }}</span></span>
          <span :aria-label="group.items.length + ' 条明细'">{{ group.items.length }}<span class="mobile-unit"> 条明细</span></span>
        </button>
        <div v-if="expanded.has(group.key)" class="group-content">
          <div :key="pages[group.key]" class="detail-scroll">
            <table :aria-label="group.title + '明细'">
              <thead>
                <tr>
                  <th>{{ summary.mongo ? '源表 → 集合' : '表或 Schema' }}</th>
                  <th>列或对象</th>
                  <th>原因</th>
                  <th>数量</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(record, index) in pageItems(group)" :key="index">
                  <td>
                    {{ record.table || '—' }}
                    <template v-if="record.collection"> → {{ record.collection }}</template>
                  </td>
                  <td><span class="mobile-unit">列或对象 </span>{{ record.column || '—' }}</td>
                  <td>
                    <span class="reason">{{ record.reason }}</span>
                    <details v-if="record.source_ddl?.trim()" class="warning-source">
                      <summary>查看源端 DDL</summary>
                      <a-button size="mini" type="text" @click="copyDDL(record.source_ddl)">复制源端 DDL</a-button>
                      <pre>{{ record.source_ddl }}</pre>
                    </details>
                  </td>
                  <td><span class="mobile-unit">数量 </span>{{ record.count ?? '—' }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <a-pagination v-if="group.items.length > pageSize" size="small" :buffer-size="1"
            :total="group.items.length" :page-size="pageSize" :current="pages[group.key] || 1"
            :aria-label="group.title + '明细分页'" @change="pages[group.key] = $event" />
        </div>
      </div>
    </div>
    <div v-if="summary.groups.length > 1 || !summary.mongo" class="warning-note">
      <span v-if="summary.groups.length > 1">同一{{ unit }}可出现在多组中。</span>
      <span v-if="!summary.mongo">数据转换数量仅统计已提交的分页。</span>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import type { WarningGroup, WarningSummary } from '@/utils/migrationReport'
import { copyText } from '@/utils/clipboard'

const props = defineProps<{ summary: WarningSummary; showSummary?: boolean }>()
const unit = computed(() => props.summary.mongo ? '个集合' : '张表')
const tagColor = { high: 'red', review: 'orange', info: 'blue' }
const expanded = ref(new Set<string>())
const allExpanded = computed(() => expanded.value.size === props.summary.groups.length)
const pageSize = 10
const pages = ref<Record<string, number>>({})

function toggle(key: string) {
  if (expanded.value.has(key)) expanded.value.delete(key)
  else expanded.value.add(key)
}

function toggleAll() {
  expanded.value = new Set(allExpanded.value ? [] : props.summary.groups.map(group => group.key))
}

function pageItems(group: WarningGroup) {
  const start = ((pages.value[group.key] || 1) - 1) * pageSize
  return group.items.slice(start, start + pageSize)
}

watch(() => props.summary, () => {
  expanded.value.clear()
  pages.value = {}
})

async function copyDDL(ddl: string) {
  try {
    await copyText(ddl)
    Message.success('源端 DDL 已复制')
  } catch {
    Message.error('复制失败')
  }
}
</script>

<style scoped>
.warning-panel {
  container: warning-panel / inline-size;
  min-width: 0;
  margin-bottom: 12px;
  color: var(--color-text-1);
  font-size: 13px;
  line-height: 1.55;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
h4 { font-size: 14px; margin: 0 0 8px; }
.warning-stats { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); margin-bottom: 12px; padding: 10px 0; border: 1px solid var(--color-border-2); border-radius: 6px; }
.warning-stats > div { display: grid; gap: 2px; padding: 0 12px; }
.warning-stats > div + div { border-left: 1px solid var(--color-border-2); }
.warning-stats strong { font-size: 18px; }
.warning-stats span, .warning-toolbar, .warning-note, .group-heading, .warning-group small { font-size: 12px; color: var(--color-text-2); }
.warning-high { color: rgb(var(--danger-7)); }
.warning-review { color: rgb(var(--orange-7)); }
.warning-info { color: rgb(var(--arcoblue-7)); }
.warning-toolbar { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 4px 12px; margin-bottom: 8px; }
.warning-note { margin-top: 10px; }
.warning-groups { border: 1px solid var(--color-border-2); border-radius: 6px; overflow: hidden; }
.group-grid { display: grid; grid-template-columns: 14px 78px minmax(0, 1fr) 78px 78px; align-items: center; gap: 8px; padding: 10px 14px; }
.group-grid > span:nth-last-child(-n+2) { text-align: right; }
.group-heading, .group-content { background: var(--color-fill-1); }
.group-row { border-top: 1px solid var(--color-border-2); }
.warning-group {
  width: 100%;
  text-align: left;
  border: 0;
  background: var(--color-bg-2);
  color: inherit;
  font: inherit;
  overflow-wrap: anywhere;
  cursor: pointer;
}
.warning-group:hover, .warning-group[aria-expanded="true"] { background: var(--color-fill-1); }
.warning-group:focus-visible { outline: 2px solid rgb(var(--primary-6)); outline-offset: -2px; }
.warning-group :deep(.arco-tag) { justify-self: start; }
.group-title { display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; overflow: hidden; }
.warning-group small { display: block; margin-top: 2px; }
.caret { width: 7px; height: 7px; border-right: 1.5px solid var(--color-text-2); border-bottom: 1.5px solid var(--color-text-2); transform: rotate(-45deg); }
.warning-group[aria-expanded="true"] .caret { transform: rotate(45deg); }
.group-content { padding: 0 12px 12px; }
.detail-scroll { max-height: min(480px, 50vh); overflow: auto; border: 1px solid var(--color-border-2); border-radius: 4px; background: var(--color-bg-2); }
table { width: 100%; table-layout: fixed; border-collapse: collapse; }
th, td { text-align: left; padding: 8px 12px; vertical-align: top; }
th { position: sticky; top: 0; background: var(--color-bg-2); font-weight: 500; z-index: 1; }
th:nth-child(1), th:nth-child(2) { width: 23%; }
th:last-child, td:last-child { width: 78px; text-align: right; }
td { border-top: 1px solid var(--color-border-2); }
.reason, .warning-source pre { white-space: pre-wrap; }
.warning-source { margin-top: 4px; }
.warning-source summary { cursor: pointer; color: var(--color-text-2); }
.warning-source pre { margin: 4px 0 0; padding: 10px; max-height: 240px; overflow: auto; background: var(--color-fill-1); border-radius: 4px; font: 12px/1.6 var(--font-mono, monospace); }
.group-content :deep(.arco-pagination) { width: fit-content; max-width: 100%; overflow-x: auto; margin: 10px 0 0 auto; }
.mobile-unit { display: none; }
@container warning-panel (max-width: 560px) {
  .warning-stats > div { padding: 0 6px; }
  .group-heading, thead { display: none; }
  .group-heading + .group-row { border-top: 0; }
  .warning-group { grid-template-columns: 10px max-content minmax(0, 1fr); gap: 5px 8px; padding-inline: 10px; }
  .warning-group > span:nth-child(4) { grid-column: 2; }
  .warning-group > span:nth-last-child(-n+2) { text-align: left; font-size: 12px; color: var(--color-text-2); }
  .group-content { padding: 0 8px 8px; }
  .mobile-unit { display: inline; color: var(--color-text-2); }
  table, tbody, td { display: block; }
  tr { display: grid; gap: 4px; padding: 10px; }
  tr + tr { border-top: 1px solid var(--color-border-2); }
  td { border: 0; padding: 0; }
  td:first-child { font-weight: 600; }
  td:last-child { width: auto; text-align: left; }
}
</style>
