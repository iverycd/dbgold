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
.grid-scroll { min-height: 0; overflow: auto; scroll-padding-top: 42px; }
table { table-layout: fixed; width: 100%; border-collapse: separate; border-spacing: 0; color: var(--fg-secondary); font-size: 13px; }
th { box-sizing: border-box; text-align: left; vertical-align: middle; padding: 0 16px; overflow-wrap: anywhere; line-height: 1.5;
  position: sticky; top: 0; z-index: 1; background: #f6f8fb; border-block: 1px solid var(--border); height: 39px; font-weight: 600; }
thead span { margin-left: 6px; font-size: 12px; color: var(--fg-muted); font-weight: 400; }
.object-col { width: 29%; }
.properties .object-col { width: 20%; }
.diff-col { width: 20%; }
.target { border-left: 1px solid var(--border); }
@container (max-width: 820px) {
  th { padding-inline: 10px; }
  .object-col { width: 28%; }
  .columns .object-col { width: 30%; }
  .diff-col { width: 22%; }
}
@container (min-width: 621px) and (max-width: 820px) {
  .columns .target { width: 27%; }
  thead span { font-size: 11px; margin-left: 3px; }
}
@container (max-width: 620px) {
  table, thead { display: block; }
  thead { position: sticky; top: 0; z-index: 1; }
  thead tr { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .object-col, .diff-col { display: none; }
  th { display: flex; flex-wrap: wrap; align-content: center; height: auto; min-height: 38px; padding-block: 6px; column-gap: 4px; }
  thead span { align-self: center; font-size: 11px; margin-inline: 0; }
}
</style>
