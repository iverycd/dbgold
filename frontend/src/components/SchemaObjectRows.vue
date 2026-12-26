<template>
  <SchemaComparisonRows
    :item="item" :table="table" :variant="tab" :name="name" :kind-label="kindLabel"
    :expanded="expanded" :lines="lines" :definitions="expanded ? definitions : []"
    :review-reason="objectReviewReason(item, manualReasons)"
    @toggle="emit('toggle')" @locate="emit('locate', $event)"
  />
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { SchemaTableComparison } from '@/api/schema'
import { schemaKeyDefinition, schemaKeyLines } from '@/utils/schemaKeyDiff'
import { schemaTextDiff } from '@/utils/schemaTextDiff'
import { isTargetTableMissing, objectReviewReason } from '@/utils/schemaObjectReview'
import SchemaComparisonRows from './SchemaComparisonRows.vue'

type KeyRow = SchemaTableComparison['keys'][number]
type PropertyRow = SchemaTableComparison['properties'][number]
const props = defineProps<{
  item: KeyRow | PropertyRow
  tab: 'keys' | 'properties'
  table: SchemaTableComparison
  expanded: boolean
  manualReasons?: ReadonlyMap<string, string>
}>()
const emit = defineEmits<{ locate: [ids: string[]], toggle: [] }>()
const keyLabels: Record<string, string> = {
  index: '索引', primary: '主键', unique: '唯一约束', foreign: '外键', check: '检查约束',
}
const properties: Record<string, { name: string, label: string }> = {
  comment: { name: '表注释', label: '文本不同' },
  engine: { name: '存储引擎', label: '引擎不同' },
  charset: { name: '字符集', label: '字符集不同' },
  collation: { name: '排序规则', label: '规则不同' },
}
const name = computed(() => {
  if (props.tab === 'properties') return properties[props.item.kind]?.name || props.item.kind
  const { source, expected, target } = props.item as KeyRow
  return source?.name || target?.name || expected?.name || '未命名'
})
const kindLabel = computed(() => props.tab === 'keys' ? keyLabels[props.item.kind] || props.item.kind : undefined)

function propertyValue(value: string) {
  return value || (props.item.kind === 'comment' ? '无注释' : '未设置')
}

function propertyLine(row: PropertyRow) {
  const { kind, source, expected, target } = row
  const changed = row.status === 'different' || !!row.changed_fields?.includes(kind)
  // MySQL can inherit defaults that have no corresponding source attribute.
  const expectedOnly = source == null && expected != null
  const mapped = changed && expected != null && source === target && source !== expected
  const left = expectedOnly || mapped ? expected : source
  const parts = (value?: string) => value == null ? [] : [{ text: propertyValue(value), changed }]
  const values = changed && left && target
    ? schemaTextDiff(left, target, kind)
    : { source: parts(left), target: parts(target) }
  return {
    field: kind, label: changed ? properties[kind]?.label || '值不同' : '',
    expectedOnly, mappedFrom: mapped && source != null ? propertyValue(source) : undefined,
    ...values,
  }
}

const lines = computed(() => {
  const rows = props.tab === 'keys'
    ? schemaKeyLines(props.item as KeyRow, props.table.columns)
    : [propertyLine(props.item as PropertyRow)]
  switch (props.item.status) {
    case 'missing': rows[0].label = isTargetTableMissing(props.table) ? '' : '目标缺少'; break
    case 'extra': rows[0].label = '目标独有'; break
    case 'same': rows[0].label = '一致'; break
  }
  return rows
})

function definition(title: string, side: 'source' | 'expected' | 'target') {
  const value = props.item[side]
  if (value == null) return { title }
  if (typeof value !== 'string') return { title, name: value.name, value: schemaKeyDefinition(value) }
  if (value && props.item.kind === 'collation') {
    const charset = props.table.properties.find(row => row.kind === 'charset')?.[side]
    if (charset) return { title, value: 'DEFAULT CHARSET=' + charset + '\nCOLLATE=' + value }
  }
  return { title, value: propertyValue(value) }
}

const definitions = computed(() => {
  const { source, expected, kind } = props.item
  const suffix = kind === 'comment' ? '完整注释' : '定义'
  const left = definition('源库' + suffix, 'source')
  const right = definition('目标库' + suffix, 'target')
  if (source == null && expected != null) return [definition('预期目标', 'expected'), right]
  if (expected != null) {
    const mapped = definition('映射后（预期）', 'expected')
    if (mapped.name !== left.name || mapped.value !== left.value) return [left, mapped, right]
  }
  return [left, right]
})
</script>
