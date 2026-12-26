<template>
  <SchemaComparisonRows
    :item="item" :table="table" :expanded="expanded" :name="name" :other-name="otherName"
    :lines="lines" :definitions="expanded ? definitions : []"
    @toggle="emit('toggle')" @locate="emit('locate', $event)"
  />
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { SchemaColumn, SchemaTableComparison } from '@/api/schema'
import { isTargetTableMissing } from '@/utils/schemaObjectReview'
import { schemaTypeDiff } from '@/utils/schemaTypeDiff'
import SchemaComparisonRows from './SchemaComparisonRows.vue'

const props = defineProps<{
  item: SchemaTableComparison['columns'][number]
  table: SchemaTableComparison
  expanded: boolean
  showAll?: boolean
}>()
const emit = defineEmits<{ locate: [ids: string[]], toggle: [] }>()

const labels: Record<string, string> = {
  type: '类型', nullable: '可空性', default: '默认值', comment: '注释', identity: '自增',
  generated: '生成表达式', extra: '附加属性', charset: '字符集', collation: '排序规则',
}
const name = computed(() => props.item.source?.name || props.item.target?.name || props.item.expected?.name || '—')
const otherName = computed(() => {
  const other = props.item.target?.name
  return other?.toLowerCase() !== name.value.toLowerCase() ? other : undefined
})

function format(column: SchemaColumn, field: string) {
  switch (field) {
    case 'nullable': return column.nullable ? 'NULL' : 'NOT NULL'
    case 'default': return column.default === '' ? "''" : column.default ?? '无'
    case 'identity': {
      const id = column.identity
      return id === 'a' ? 'ALWAYS' : id === 'd' ? 'BY DEFAULT' : id?.replace(/^identity\(/i, 'IDENTITY(') || '无'
    }
    default: return String(column[field as keyof SchemaColumn] || '无')
  }
}

function statusLabel() {
  switch (props.item.status) {
    case 'missing': return isTargetTableMissing(props.table) ? '' : '目标缺列'
    case 'extra': return '目标独有'
    case 'same': return '一致'
    case 'different': return '定义不同'
    case 'review': return ''
  }
}

// The backend compares the projected definition with the actual target. Show that
// intermediate value only when the raw pair alone would obscure the difference.
function needsMapping(field: string, source: SchemaColumn, expected: SchemaColumn, target: SchemaColumn) {
  const key = field as keyof SchemaColumn
  if (field === 'type') {
    return source.type.toLowerCase() === target.type.toLowerCase() && expected.type.toLowerCase() !== source.type.toLowerCase()
  }
  return source[key] !== expected[key] && (source[key] == null || source[key] === target[key])
}

const lines = computed(() => {
  const { source, target, expected, changed_fields = [] } = props.item
  const changes = new Set(changed_fields)
  const fields = [...changes]
  // Review-only rows still need a visible definition, even without a confirmed change.
  if (!fields.length || (props.showAll && !changes.has('type'))) fields.unshift('type')
  return fields.map(field => {
    const changed = changes.has(field)
    const mapped = changed && source && expected && target && needsMapping(field, source, expected, target)
    const left = mapped ? expected : source
    const mappedFrom = mapped ? format(source, field) : undefined
    if (field === 'type' && changed && left && target) {
      return { field, mappedFrom, ...schemaTypeDiff(left.type, target.type, expected?.type) }
    }
    const parts = (column?: SchemaColumn) => column ? [{ text: format(column, field), changed }] : []
    return {
      field, mappedFrom, source: parts(left), target: parts(target),
      label: changed ? (labels[field] || field) + '不同' : changed_fields.length ? '' : statusLabel(),
    }
  })
})

const definitions = computed(() => {
  const { source, expected, target, changed_fields } = props.item
  const entries = [{ title: '源库定义', column: source }]
  if (expected) entries.push({ title: '映射后（预期）', column: expected })
  entries.push({ title: '目标库定义', column: target })
  const fields = Object.keys(labels).filter(field =>
    field !== 'type' && field !== 'nullable' && (changed_fields?.includes(field) ||
      entries.some(({ column }) => column && column[field as keyof SchemaColumn] != null)),
  )
  return entries.map(({ title, column }) => column ? {
    title, name: column.name, value: column.type + ' ' + format(column, 'nullable'),
    attributes: fields.map(field => ({ label: labels[field], value: format(column, field) })),
  } : { title })
})
</script>
