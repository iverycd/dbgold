<template>
  <tbody :class="[item.status, variant, { expanded, prose: item.kind === 'comment' }]">
    <tr v-for="(line, index) in lines" :key="line.field" class="comparison-line">
      <th v-if="!index" :rowspan="lines.length" scope="rowgroup">
        <button
          type="button" class="field-name" :aria-expanded="expanded" :aria-label="action + name + ' 的属性'"
          @click="toggle"
        >
          <icon-right aria-hidden="true" />
          <span>{{ name }}<span v-if="otherName" class="other-name"> → {{ otherName }}</span></span>
          <small v-if="kindLabel">{{ kindLabel }}</small>
        </button>
      </th>
      <td v-for="side in sides" :key="side" :class="side">
        <template v-if="item[side] == null && !(side === 'source' && line.expectedOnly)">
          <span v-if="unmatched" class="unmatched">未匹配</span>
          <span v-else class="absent" aria-label="不存在">—</span>
        </template>
        <template v-else>
          <span v-if="side === 'source' && (line.mappedFrom || line.expectedOnly)" class="caption projection">
            <template v-if="line.mappedFrom"><span class="value">{{ line.mappedFrom }}</span> → </template>预期目标
          </span>
          <span class="value">
            <span v-for="(part, n) in line[side]" :key="n" :class="{ highlight: part.changed }" :data-field="line.field">{{ part.text }}</span>
          </span>
        </template>
      </td>
      <td class="difference">
        <div class="actions">
          <span v-if="line.label">{{ line.label }}</span>
          <button
            v-if="!index && review" type="button" class="warning"
            :aria-label="'需人工核查，' + action + name + ' 的核查原因'" :aria-expanded="expanded"
            @click="toggle"
          >
            <SchemaReviewIcon />
            <span v-if="!line.label">需核查</span>
          </button>
          <button
            v-if="!index && ids.length" type="button" class="locate"
            title="在变更清单中查看" :aria-label="name + ' ' + line.label + '，在变更清单中查看'"
            @click="emit('locate', ids)"
          >
            <span v-if="!line.label && !review">查看变更</span>
            <icon-right aria-hidden="true" />
          </button>
        </div>
      </td>
    </tr>
    <tr v-if="expanded" ref="details" class="details">
      <td colspan="4">
        <div class="definitions">
          <div v-for="entry in definitions" :key="entry.title">
            <div class="caption">{{ entry.title }}</div>
            <template v-if="entry.value != null">
              <strong v-if="entry.name">{{ entry.name }}</strong>
              <div class="value">{{ entry.value }}</div>
              <div v-for="attr in entry.attributes" :key="attr.label">
                <span class="caption">{{ attr.label }}</span> <span class="value">{{ attr.value }}</span>
              </div>
            </template>
            <span v-else-if="targetMissing" class="absent" aria-label="不存在">—</span>
            <span v-else :class="{ unmatched }">{{ unmatched ? '未匹配' : '不存在' }}</span>
          </div>
        </div>
        <div v-if="review" class="reason">
          <SchemaReviewIcon />
          <b>{{ reason ? '核查原因' : table.reason ? '表级提示' : '需人工核查' }}</b>
          <span>{{ reason || table.reason || '请核查两侧定义' }}</span>
        </div>
      </td>
    </tr>
    <tr v-if="!review && (!variant || expanded) && item.reason && item.reason !== table.reason" class="note">
      <td colspan="4">{{ item.reason }}</td>
    </tr>
  </tbody>
</template>

<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import type { SchemaComparisonRow, SchemaTableComparison } from '@/api/schema'
import { isTargetTableMissing, needsRowReview } from '@/utils/schemaObjectReview'
import SchemaReviewIcon from './SchemaReviewIcon.vue'

interface ValuePart { text: string, changed?: boolean }
interface Line {
  field: string
  label: string
  source: ValuePart[]
  target: ValuePart[]
  mappedFrom?: string
  expectedOnly?: boolean
}
interface Definition {
  title: string
  name?: string
  value?: string
  attributes?: { label: string, value: string }[]
}

const props = defineProps<{
  item: SchemaComparisonRow<unknown>
  table: SchemaTableComparison
  name: string
  otherName?: string
  kindLabel?: string
  lines: Line[]
  definitions: Definition[]
  expanded: boolean
  reviewReason?: string
  variant?: 'keys' | 'properties'
}>()
const emit = defineEmits<{ locate: [ids: string[]], toggle: [] }>()
const details = ref<HTMLTableRowElement>()

async function toggle() {
  emit('toggle')
  // Reveal details when opening an individual row near the bottom of the grid.
  await nextTick()
  details.value?.scrollIntoView({ block: 'nearest' })
}

const sides = ['source', 'target'] as const
const action = computed(() => props.expanded ? '收起 ' : '展开 ')
const targetMissing = computed(() => isTargetTableMissing(props.table))
const unmatched = computed(() => !targetMissing.value && props.item.status === 'review')
const review = computed(() => needsRowReview(props.item, props.table, props.reviewReason))
const reason = computed(() => props.reviewReason || props.item.reason)
const ids = computed(() => {
  const { change_ids, status } = props.item
  if (status === 'same') return []
  return change_ids?.length ? change_ids : props.table.change_ids ?? []
})
</script>

<style scoped>
tbody { --row-bg: var(--bg-surface); }
tbody:hover { --row-bg: #f7faf9; }
tbody.expanded { --row-bg: #eff9f4; }
th, td { box-sizing: border-box; text-align: left; vertical-align: middle; padding: 4px var(--cell-pad); overflow-wrap: anywhere; font-weight: 400; line-height: 1.5; }
.comparison-line > * { height: 39px; background: var(--row-bg); }
.comparison-line th:not([rowspan="1"]) { vertical-align: top; }
tbody + tbody .comparison-line:first-child > * { border-top: 1px solid var(--grid-line); }
button { display: flex; align-items: center; border: 0; border-radius: 4px; background: none; color: inherit; cursor: pointer; text-align: left; padding: 0; font: inherit; }
button:focus-visible { outline: 2px solid var(--accent-indigo); outline-offset: 1px; }
button :deep(svg), .reason > svg { flex: none; }
.field-name { gap: 7px; max-width: 100%; min-height: 30px; font: 600 13px/1.5 var(--font-mono); color: var(--fg-primary); }
.field-name > span { min-width: 0; overflow-wrap: anywhere; }
.field-name small { color: var(--fg-muted); font: 400 12px/1.5 var(--font-sans); flex: none; }
.properties .field-name, .prose .value { font-family: var(--font-sans); }
.field-name :deep(svg), .absent { color: var(--fg-muted); }
.expanded .field-name, .field-name:hover, .expanded .field-name :deep(svg) { color: var(--green, #15794c); }
.expanded .field-name :deep(svg) { transform: rotate(90deg); }
.other-name { color: var(--fg-muted); font-weight: 400; }
.value, .definitions strong { white-space: pre-wrap; font-family: var(--font-mono); }
.same:is(.keys, .properties) .comparison-line .value { color: var(--fg-muted); }
.highlight { color: #854309; background: #fff0c8; font-weight: 600; border-radius: 3px; padding: 1px 2px; box-decoration-break: clone; }
.unmatched { font-size: 12px; font-weight: 500; color: #76509e; }
.actions { display: flex; align-items: center; justify-content: flex-end; position: relative; isolation: isolate; font-size: 12px; font-weight: 500; }
.actions > span { min-width: 0; text-align: right; }
.missing .actions { color: #b4232b; }
.extra .actions { color: #1d5cbc; }
.same .actions { color: var(--fg-muted); }
.locate, .warning { flex: none; gap: 4px; min-width: 26px; min-height: 28px; justify-content: center; }
.locate { color: var(--fg-muted); justify-content: flex-end; }
.locate:hover, .locate:focus-visible { color: var(--green, #15794c); }
/* Keep the label clickable without nesting the independent review button. */
.actions > span ~ .locate::before { content: ''; position: absolute; inset: 0; }
.actions:has(.locate:hover) > span { text-decoration: underline; }
.warning { z-index: 1; padding-inline: 4px; color: #99500a; }
.warning:hover, .expanded .warning { background: #fff2d6; }
.details td { background: var(--bg-surface2); border-top: 1px solid var(--grid-line); padding: 12px var(--cell-pad) 14px calc(var(--cell-pad) + 20px); font-size: 13px; line-height: 1.65; }
.definitions { display: grid; grid-auto-flow: column; grid-auto-columns: minmax(0, 1fr); gap: 16px; }
.definitions > div + div { padding-left: 16px; border-left: 1px solid var(--border); }
.caption { color: var(--fg-muted); font-size: 12px; }
.projection { margin-right: 5px; }
div.caption { margin-bottom: 4px; font-weight: 600; }
.reason { display: flex; align-items: flex-start; gap: 6px; border-top: 1px solid var(--border); padding-top: 9px; margin-top: 10px; font-size: 12px; }
.reason > svg { margin-top: 2px; }
.reason b { flex: none; color: #99500a; }
.note td { padding-top: 0; padding-bottom: 8px; color: var(--fg-muted); font-size: 12px; }
@container (max-width: 820px) {
  .field-name { gap: 5px; font-size: 12px; }
  .value { font-size: 12px; }
  .details td { padding-left: var(--cell-pad); }
  .definitions { gap: 9px; }
  .definitions > div + div { padding-left: 10px; }
}
@container (max-width: 620px) {
  tbody { display: block; }
  .comparison-line { display: grid; grid-template-columns: 50% minmax(0, 1fr) fit-content(50%); align-items: center; background: var(--row-bg); padding-bottom: 6px; }
  .comparison-line > * { height: auto; min-width: 0; padding-block: 2px; }
  tbody + tbody .comparison-line:first-child { border-top: 1px solid var(--grid-line); }
  tbody + tbody .comparison-line:first-child > * { border-top: none; }
  .comparison-line th { grid-area: 1 / 1 / 2 / 3; padding-right: 4px; }
  .source, .target { grid-row: 2; align-self: stretch; }
  .target { grid-column: 2 / -1; border-left: 1px solid var(--grid-line); }
  .difference { grid-area: 1 / 3; justify-self: end; max-width: 100%; padding-left: 0; }
  .comparison-line:not(:first-child) .difference { grid-column: 1 / -1; justify-self: start; padding-left: var(--cell-pad); }
  .details, .note, .details td, .note td { display: block; }
  .definitions { grid-auto-flow: row; }
  .definitions > div + div { padding: 7px 0 0; border: 0; border-top: 1px solid var(--border); }
}
</style>
