<template>
  <div class="grid-scroll" tabindex="0" aria-label="左右结构对照">
    <table>
      <thead>
        <tr>
          <th scope="col" class="object-col">{{ tab === 'columns' ? '字段名' : tab === 'keys' ? '对象名' : '属性' }}</th>
          <th scope="col">源库 <span>{{ sourceLabel }}</span></th>
          <th scope="col" class="target">目标库 <span>{{ targetLabel }}</span></th>
          <th scope="col" class="diff-col">差异</th>
        </tr>
      </thead>
      <tbody v-for="(row, i) in displayRows" :key="i" :class="row.item.status">
        <tr class="primary-line">
          <th scope="rowgroup" class="object-col">
            <div class="object">
              <button
                v-if="tab !== 'properties'" type="button" class="disclosure"
                :aria-expanded="expanded.has(row.item)" :aria-label="(expanded.has(row.item) ? '收起 ' : '展开 ') + row.name + ' 的属性'"
                @click="emit('toggle', row.item)"
              ><icon-right /></button>
              <div>
                <strong>{{ row.name }}</strong>
                <div v-if="row.otherName" class="mapped-name">→ {{ row.otherName }}</div>
                <div v-if="tab === 'keys'" class="key-kind">{{ keyLabels[row.item.kind] || row.item.kind }}</div>
              </div>
            </div>
          </th>
          <td v-for="side in sides" :key="side" :class="side">
            <span v-if="row.main[side] === undefined" class="absent" :title="row.absent">
              <span aria-hidden="true">—</span><span class="sr-only">{{ row.absent }}</span>
            </span>
            <template v-else>
              <div class="definition">
                <span v-if="side === 'target' && row.typeParts" class="value main">
                  <span v-for="(part, n) in row.typeParts" :key="n" :class="{ highlight: part.changed }" data-field="type">{{ part.text }}</span>
                </span>
                <span v-else class="value main" :class="{ highlight: side === 'target' && row.main.changed }" :data-field="row.main.field">{{ row.main[side] }}</span>
                <span v-if="row.nullable" class="nullable" :class="{ highlight: side === 'target' && row.nullable.changed }" data-field="nullable">{{ row.nullable[side] }}</span>
              </div>
              <div v-if="side === 'source' && row.main.mapping" class="mapping">映射后 {{ row.main.mapping }}</div>
            </template>
          </td>
          <td class="diff-col" rowspan="0">
            <component
              :is="row.ids.length ? 'button' : 'span'" class="differences"
              :type="row.ids.length ? 'button' : undefined"
              :title="row.ids.length ? '在变更清单中查看' : undefined"
              @click="row.ids.length && emit('locate', row.ids)"
            >
              <span class="tags">
                <span v-for="label in row.labels" :key="label" class="tag">{{ label }}</span>
              </span>
              <icon-right v-if="row.ids.length" />
            </component>
          </td>
        </tr>
        <template v-for="line in row.details" :key="line.field">
          <tr v-if="line.changed || expanded.has(row.item)" class="attribute-line">
            <th scope="row">{{ labels[line.field] }}</th>
            <td v-for="side in sides" :key="side" :class="side">
              <span v-if="line[side] !== undefined" class="value" :class="{ highlight: side === 'target' && line.changed }" :data-field="line.field">{{ line[side] }}</span>
              <span v-else class="absent" :title="row.absent" :aria-label="row.absent">—</span>
              <div v-if="side === 'source' && line.mapping" class="mapping">映射后 {{ line.mapping }}</div>
            </td>
          </tr>
        </template>
        <tr v-if="row.item.reason && row.item.reason !== table.reason" class="reason">
          <td colspan="3">{{ row.item.reason }}</td>
        </tr>
      </tbody>
    </table>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { SchemaColumn, SchemaKey, SchemaTableComparison } from '@/api/schema'

type Row = SchemaTableComparison['columns' | 'keys' | 'properties'][number]
const props = defineProps<{
  rows: Row[]
  tab: 'columns' | 'keys' | 'properties'
  table: SchemaTableComparison
  sourceLabel: string
  targetLabel: string
  expanded: ReadonlySet<Row>
}>()
const emit = defineEmits<{ locate: [ids: string[]], toggle: [row: Row] }>()
const sides = ['source', 'target'] as const
const keyLabels: Record<string, string> = {
  index: '索引', primary: '主键', unique: '唯一约束', foreign: '外键', check: 'CHECK 约束',
}
const labels: Record<string, string> = {
  type: '类型', nullable: '可空性', default: '默认值', comment: '注释', identity: '自增',
  generated: '生成表达式', extra: '附加属性', charset: '字符集', collation: '排序规则', engine: '存储引擎',
  name: '名称', columns: '键列', descending: '排序方向', prefix_lengths: '前缀长度', method: '索引方法',
  ref_namespace: '引用范围', ref_table: '引用表', ref_columns: '引用列',
  on_delete: '删除规则', on_update: '更新规则', definition: '定义', unsupported: '核查原因',
}

// Split only simple numeric arguments. The backend alone decides whether the type differs.
function changedTypeParts(source?: string, target?: string) {
  const pattern = /^([a-z][\w ]*\()\s*(-?\d+(?:\s*,\s*-?\d+)?)\s*\)([a-z ]*)$/i
  const a = source?.match(pattern)
  const b = target?.match(pattern)
  if (!a || !b || a[1].toLowerCase() !== b[1].toLowerCase() || a[3].toLowerCase() !== b[3].toLowerCase()) return
  const original = a[2].split(/\s*,\s*/)
  const numbers = b[2].split(/\s*,\s*/)
  if (numbers.length !== original.length || numbers.every((value, i) => value === original[i])) return
  const offset = b[0].indexOf(b[2], b[1].length)
  return [
    { text: b[0].slice(0, offset), changed: false },
    ...b[2].split(/(\s*,\s*)/).map((text, i) => ({ text, changed: i % 2 === 0 && text !== original[i / 2] })),
    { text: b[0].slice(offset + b[2].length), changed: false },
  ]
}

function columnAttributes(col: SchemaColumn): Record<string, string | undefined> {
  return {
    type: col.type,
    nullable: col.nullable ? 'NULL' : 'NOT NULL',
    default: col.default === '' ? "''" : col.default ?? '无',
    identity: col.identity === 'a' ? 'ALWAYS' : col.identity === 'd' ? 'BY DEFAULT' : col.identity,
    generated: col.generated, extra: col.extra, charset: col.charset, collation: col.collation, comment: col.comment || '无',
  }
}

function keyAttributes(key: SchemaKey): Record<string, string | undefined> {
  return {
    columns: key.columns?.join(', '),
    descending: key.descending?.some(Boolean) ? key.columns?.map((_, i) => key.descending?.[i] ? 'DESC' : 'ASC').join(', ') : undefined,
    prefix_lengths: key.prefix_lengths?.some(Boolean) ? key.columns?.map((_, i) => key.prefix_lengths?.[i] || '—').join(', ') : undefined,
    method: key.method, ref_namespace: key.ref_namespace, ref_table: key.ref_table, ref_columns: key.ref_columns?.join(', '),
    on_update: key.on_update, on_delete: key.on_delete,
    definition: key.definition || (key.kind === 'check' ? '定义不可见' : undefined), unsupported: key.unsupported,
    name: key.name,
  }
}

function attributes(kind: string, value: Row['source']) {
  if (value == null) return undefined
  if (typeof value === 'string') return { [kind]: value }
  return 'type' in value ? columnAttributes(value) : keyAttributes(value)
}

function nameOf(value: Row['source']) {
  return typeof value === 'object' ? value.name : undefined
}

function differenceLabels(row: Row) {
  if (row.status === 'same') return ['一致']
  if (row.status === 'missing') return [props.table.status === 'missing' ? '目标缺表' : row.kind === 'column' ? '目标缺列' : '目标缺少']
  if (row.status === 'extra') return ['目标独有']
  const result = (row.changed_fields ?? []).map(field => (labels[field] || field) + '不同')
  if (row.status === 'review') result.push('需人工核查')
  return result.length ? result : ['定义不同']
}

const displayRows = computed(() => props.rows.map(item => {
  const source = attributes(item.kind, item.source)
  const expected = attributes(item.kind, item.expected)
  const target = attributes(item.kind, item.target)
  const name = nameOf(item.source) || nameOf(item.target) || (item.kind === 'comment' ? '表注释' : labels[item.kind] || item.kind)
  const other = nameOf(item.target) || nameOf(item.expected)
  const isColumn = props.tab === 'columns'
  const mainField = isColumn ? 'type' : props.tab === 'properties' ? item.kind : item.kind === 'check' ? 'definition' : 'columns'
  function line(field: string) {
    const empty = field === 'descending' ? 'ASC' : field === 'columns' ? '定义不可见' : '无'
    return {
      field,
      source: source && (source[field] || empty),
      target: target && (target[field] || empty),
      mapping: expected?.[field] && expected[field] !== source?.[field] ? expected[field] : undefined,
      changed: !!item.changed_fields?.includes(field) || props.tab === 'properties' && item.status === 'different',
    }
  }
  const main = line(mainField)
  const details = Object.keys(source ?? target ?? {}).filter(field =>
    field !== mainField && field !== 'nullable' && (source?.[field] || target?.[field] || item.changed_fields?.includes(field)),
  ).map(line)
  return {
    item, name, otherName: other !== name ? other : undefined, main, details,
    nullable: isColumn ? line('nullable') : undefined,
    typeParts: isColumn && main.changed ? changedTypeParts(expected?.type ?? main.source, main.target) : undefined,
    absent: item.status === 'review' ? '未匹配' : '不存在',
    labels: differenceLabels(item),
    ids: item.change_ids?.length ? item.change_ids : item.status === 'same' ? [] : props.table.change_ids,
  }
}))
</script>

<style scoped>
.grid-scroll { min-height: 0; overflow: auto; }
table { table-layout: fixed; width: 100%; border-collapse: separate; border-spacing: 0; color: var(--fg-secondary); font-size: 13px; }
th, td { box-sizing: border-box; text-align: left; vertical-align: middle; padding: 0 14px; overflow-wrap: anywhere; line-height: 1.5; }
thead th { position: sticky; top: 0; z-index: 1; background: #f6f8fb; border-block: 1px solid var(--border); height: 39px; font-weight: 600; }
thead span { margin-left: 6px; font-size: 12px; color: var(--fg-muted); font-weight: 400; }
.object-col { width: 27%; }
.diff-col { width: 17%; }
.target { border-left: 1px solid var(--border); }
tbody { --ink: #a44c08; --wash: #fff2d9; --tint: #fff; }
.same { --ink: #517366; --wash: #edf5f0; }
.missing { --ink: #b4232b; --wash: #ffe6e8; --tint: #fff8f8; }
.extra { --ink: #1d5cbc; --wash: #e2edff; --tint: #f6faff; }
.review { --ink: #7040b8; --wash: #f2ebff; }
tbody > tr > * { background: var(--tint); }
tbody:hover, tbody:focus-within { --tint: #edf6f2; }
tbody > tr:last-child > *, tbody .diff-col { border-bottom: 1px solid var(--border); }
.primary-line > * { height: 46px; padding-block: 8px; }
td.diff-col { vertical-align: top; padding-block: 11px; }
.object, .definition, .differences, .tags { display: flex; align-items: center; gap: 7px; }
.definition, .tags { flex-wrap: wrap; row-gap: 4px; }
.object > div, .definition > span { min-width: 0; }
.object strong, .mapped-name, .value, .nullable { font-family: var(--font-mono); white-space: pre-wrap; }
.object strong { color: var(--fg-primary); font-size: 13px; font-weight: 600; }
button { border: 0; border-radius: 4px; padding: 0; background: none; cursor: pointer; font: inherit; }
button:focus-visible { outline: 2px solid var(--accent-indigo); outline-offset: 2px; }
.disclosure { display: grid; place-items: center; flex: none; width: 22px; height: 24px; margin-inline: -6px -2px; color: var(--fg-muted); }
.disclosure:hover, .disclosure[aria-expanded=true] { color: #15803d; background: #dcfce7; }
.disclosure[aria-expanded=true] :deep(svg) { transform: rotate(90deg); }
.main { color: #1e293b; font-weight: 500; }
.nullable { font-size: 12px; color: #637287; white-space: nowrap; }
.highlight { background: #ffe9ad; color: #853b05; border-radius: 3px; box-shadow: 0 0 0 2px #ffe9ad; font-weight: 650; }
.absent { color: #94a3b8; }
.sr-only { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; }
.differences { max-width: 100%; gap: 4px; font: 500 12px/1.5 var(--font-sans); color: var(--ink); }
.differences :deep(svg) { flex: none; }
.tags { gap: 4px; }
.tag { background: var(--wash); padding: 2px 7px; border-radius: 5px; }
button.differences:hover .tag { text-decoration: underline; }
.mapping, .mapped-name, .key-kind { margin-top: 3px; color: var(--fg-muted); font-size: 12px; font-weight: 400; }
.reason td, .attribute-line > * { padding-block: 3px; font-size: 12px; }
.attribute-line th, .reason td { padding-left: 36px; color: var(--fg-muted); font-weight: 400; }
.review .reason td { color: var(--ink); }
.attribute-line:last-child > *, .reason td { padding-bottom: 10px; }
@container (max-width: 820px) {
  th, td { padding-inline: 10px; }
  .object-col { width: 28%; }
  .attribute-line th, .reason td { padding-left: 31px; }
}
@container (max-width: 620px) {
  table, thead, tbody { display: block; }
  thead { position: sticky; top: 0; z-index: 1; }
  tbody, thead tr { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  tbody tr { display: contents; }
  thead .object-col, thead .diff-col { display: none; }
  thead th { display: flex; flex-wrap: wrap; align-content: center; height: auto; min-height: 38px; padding-block: 6px; }
  thead span { margin-left: 4px; align-self: center; }
  tbody > tr:last-child > *, tbody .diff-col { border-bottom: none; }
  tbody { border-bottom: 1px solid var(--border); }
  .primary-line > * { height: auto; padding-block: 6px 9px; }
  tbody .object-col, tbody .diff-col { width: auto; order: -1; padding-block: 8px 3px; }
  tbody .object-col { grid-column: 1 / -1; padding-right: 105px; grid-row: 1; }
  tbody .diff-col { grid-column: 2; grid-row: 1; justify-self: end; max-width: 105px; background: none; }
  .object, .differences { height: 100%; }
  .differences, .tags { justify-content: flex-end; gap: 2px; }
  .tag { padding-inline: 4px; }
  .definition { column-gap: 6px; }
  .attribute-line th, .reason td { grid-column: 1 / -1; padding: 5px 10px 0; }
  .attribute-line:last-child th { padding-bottom: 0; }
  .reason td { padding-bottom: 8px; }
}
</style>
