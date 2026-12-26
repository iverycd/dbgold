<template>
  <div class="grid-scroll" tabindex="0" aria-label="左右结构对照">
    <table :class="tab">
      <thead>
        <tr>
          <th scope="col" class="object-col">{{ tab === 'columns' ? '字段名' : tab === 'keys' ? '对象名' : '属性' }}</th>
          <th scope="col">源库 <span>{{ sourceLabel }}</span></th>
          <th scope="col" class="target">目标库 <span>{{ targetLabel }}</span></th>
          <th scope="col" class="diff-col">差异</th>
        </tr>
      </thead>
      <template v-if="tab === 'columns'">
        <SchemaColumnRows
          v-for="(item, i) in columnRows" :key="i" :item="item" :table="table"
          :expanded="expanded.has(item)" :show-all="showAll"
          @toggle="emit('toggle', item)" @locate="emit('locate', $event)"
        />
      </template>
      <template v-else>
        <SchemaObjectRows
          v-for="(item, i) in objectRows" :key="i" :item="item" :table="table" :tab="tab"
          :expanded="expanded.has(item)" :manual-reasons="manualReasons"
          @toggle="emit('toggle', item)" @locate="emit('locate', $event)"
        />
      </template>
    </table>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { SchemaTableComparison } from '@/api/schema'
import SchemaColumnRows from './SchemaColumnRows.vue'
import SchemaObjectRows from './SchemaObjectRows.vue'

type ObjectRow = SchemaTableComparison['keys' | 'properties'][number]
type Row = SchemaTableComparison['columns'][number] | ObjectRow
const props = defineProps<{
  rows: Row[]
  tab: 'columns' | 'keys' | 'properties'
  showAll?: boolean
  table: SchemaTableComparison
  sourceLabel: string
  targetLabel: string
  expanded: ReadonlySet<Row>
  manualReasons?: ReadonlyMap<string, string>
}>()
const emit = defineEmits<{ locate: [ids: string[]], toggle: [row: Row] }>()
const columnRows = computed(() => props.rows as SchemaTableComparison['columns'])
const objectRows = computed(() => props.rows as ObjectRow[])
</script>

<style scoped>
.grid-scroll {
  --cell-pad: 14px;
  --grid-line: #e9eef3;
  min-height: 0;
  overflow: auto;
  scroll-padding-top: 40px;
}
.grid-scroll:focus-visible { outline: 2px solid var(--accent-indigo); outline-offset: -2px; }
table { table-layout: fixed; width: 100%; border-collapse: separate; border-spacing: 0; color: var(--fg-secondary); font-size: 13px; }
th {
  box-sizing: border-box;
  text-align: left;
  vertical-align: middle;
  padding: 5px var(--cell-pad);
  overflow-wrap: anywhere;
  line-height: 1.5;
  position: sticky;
  top: 0;
  z-index: 2;
  background: var(--bg-surface2);
  border-block: 1px solid var(--grid-line);
  height: 35px;
  font-size: 12px;
  font-weight: 600;
  color: #475569;
}
thead span { margin-left: 4px; color: var(--fg-muted); font-weight: 400; }
.object-col { width: 29%; }
.properties .object-col { width: 20%; }
.diff-col { width: clamp(146px, 19cqi, 230px); text-align: right; }
@container (max-width: 820px) {
  .grid-scroll { --cell-pad: 10px; }
  .object-col { width: 28%; }
  thead span { font-size: 11px; margin-left: 2px; }
}
@container (max-width: 620px) {
  .grid-scroll { scroll-padding-top: 58px; }
  table, thead { display: block; }
  thead { position: sticky; top: 0; z-index: 2; }
  thead tr { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .object-col, .diff-col { display: none; }
  th { position: static; display: flex; flex-wrap: wrap; align-content: center; height: auto; min-height: 36px; column-gap: 4px; }
  .target { border-left: 1px solid var(--grid-line); }
  thead span { align-self: center; margin-inline: 0; }
}
</style>
