<template>
  <div v-if="rows.length" class="result-grid-wrap">
    <table class="result-grid">
      <thead><tr>
        <th class="row-number" scope="col"><input type="checkbox" aria-label="全选本页" :disabled="disabled"
          :indeterminate="count > 0 && count < rows.length" :checked="count > 0 && count === rows.length" @change="toggleAll" />#</th>
        <th v-for="(column, i) in columns" :key="i" scope="col">{{ column.name }}<small>{{ column.type }}</small></th>
      </tr></thead>
      <tbody>
        <tr v-for="(row, rowIndex) in rows" :key="rowIndex" :class="{ selected: selectedRows.has(rowIndex) }">
          <th class="row-number" scope="row">
            <input type="checkbox" :aria-label="'选择第 ' + (offset + rowIndex + 1) + ' 行'" :disabled="disabled"
              :checked="selectedRows.has(rowIndex)" @change="toggleRow(rowIndex)" />{{ offset + rowIndex + 1 }}
          </th>
          <td v-for="(value, i) in row" :key="i">
            <button class="result-cell" :class="{ 'null-value': value === null }"
              @click="emit('detail', { title: columns[i]?.name || '单元格', text: displayValue(value) })">{{ displayValue(value) }}</button>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
  <slot v-else name="empty" />
  <div class="grid-footer">
    <a-button size="mini" :disabled="disabled || !rows.length" title="带列名复制本页" @click="copyRows(false)">
      <template #icon><icon-copy /></template>复制本页
    </a-button>
    <a-button size="mini" :disabled="disabled || !count" title="带列名复制勾选行" @click="copyRows(true)">复制已选 {{ count }} 行</a-button>
    <slot />
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Message } from '@arco-design/web-vue'
import type { QueryResult } from '@/api/query'
import { copyText } from '@/utils/clipboard'

const props = defineProps<{
  columns: QueryResult['columns']
  rows: unknown[][]
  selectedRows: Set<number>
  offset: number
  disabled: boolean
}>()
const emit = defineEmits<{
  'update:selectedRows': [selection: Set<number>]
  detail: [detail: { title: string; text: string }]
}>()
const count = computed(() => props.selectedRows.size)

function toggleAll() {
  const next = count.value === props.rows.length ? new Set<number>() : new Set(props.rows.keys())
  emit('update:selectedRows', next)
}
function toggleRow(index: number) {
  const next = new Set(props.selectedRows)
  if (!next.delete(index)) next.add(index)
  emit('update:selectedRows', next)
}
function displayValue(value: unknown): string {
  return value === null ? 'NULL' : typeof value === 'object' ? JSON.stringify(value) : String(value)
}

// Keep the single-cell viewer raw. Only the tabular clipboard format needs spreadsheet escaping.
function tabularValue(value: unknown): string {
  let text = displayValue(value)
  if (typeof value === 'string' && /^\s*[=+@-]/.test(text) && !/^[+-]?\d+(?:\.\d+)?$/.test(text)) text = "'" + text
  return /[\t\n\r"]/.test(text) ? '"' + text.replace(/"/g, '""') + '"' : text
}
async function copyRows(selected: boolean) {
  if (props.disabled) return
  const rows = selected ? props.rows.filter((_, i) => props.selectedRows.has(i)) : props.rows
  if (!rows.length) return
  try {
    const header = props.columns.map(column => tabularValue(column.name)).join('\t')
    const lines = rows.map(row => row.map(tabularValue).join('\t'))
    await copyText([header, ...lines].join('\n'))
    Message.success('已复制 ' + rows.length + ' 行（含列名）')
  } catch {
    Message.error('复制失败，请检查剪贴板权限或减少所选行数')
  }
}
</script>

<style scoped>
.result-grid-wrap { flex: 1; min-height: 84px; overflow: auto; }
.result-grid { width: max-content; min-width: 100%; border-collapse: separate; border-spacing: 0; color: var(--fg-primary); font: 12px var(--font-mono); }
.result-grid th, .result-grid td { min-width: 108px; max-width: 300px; border-right: 1px solid var(--border); border-bottom: 1px solid var(--border); white-space: nowrap; text-align: left; }
.result-grid th { overflow: hidden; text-overflow: ellipsis; padding: 6px 10px; }
.result-grid td { padding: 0; }
.result-grid thead th { position: sticky; top: 0; z-index: 2; background: var(--bg-surface2); color: var(--fg-secondary); font-family: var(--font-sans); }
.result-grid th small { display: block; margin-top: 2px; color: var(--fg-muted); font-size: 10px; font-weight: 400; }
.result-grid .row-number { position: sticky; left: 0; z-index: 1; min-width: 68px; width: 68px; color: var(--fg-muted); text-align: right; background: var(--bg-surface2); font-weight: 500; }
.result-grid thead .row-number { z-index: 3; }
.result-grid tbody tr:nth-child(even) td { background: var(--bg-surface2); }
.result-grid tbody tr:hover td { background: var(--accent-indigo-dim); }
.result-cell { display: block; width: 100%; min-height: 30px; padding: 5px 10px; border: 0; background: transparent; color: inherit; font: inherit; text-align: left; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; cursor: pointer; }
.result-cell:hover { color: var(--accent-indigo); }
.result-cell:focus-visible { outline: 2px solid var(--accent-indigo); outline-offset: -2px; }
.result-cell.null-value { color: var(--fg-muted); font-style: italic; }
.result-grid .row-number input { margin: 0 7px 0 0; vertical-align: middle; accent-color: #15803d; cursor: pointer; }
.result-grid tbody tr.selected > * { background: var(--accent-indigo-dim); }
.grid-footer { flex-shrink: 0; display: flex; align-items: center; flex-wrap: wrap; gap: 6px; padding: 5px 10px; border-top: 1px solid var(--border); }
</style>
