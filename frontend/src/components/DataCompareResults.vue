<template>
  <section class="results">
    <div class="metrics">
      <div>表总数<strong>{{ report.total }}</strong></div>
      <div>一致<strong class="good">{{ report.passed }}</strong></div>
      <div>差异<strong :class="{ warn: report.mismatch }">{{ report.mismatch }}</strong></div>
      <div>无法比对<strong :class="{ bad: report.incomplete }">{{ report.incomplete }}</strong></div>
      <div>耗时<strong>{{ compareTime(report.duration_ms) }}</strong></div>
    </div>
    <div class="toolbar">
      <a-input v-model="query" placeholder="搜索源表或目标名称" allow-clear aria-label="搜索表名"><template #prefix><icon-search /></template></a-input>
      <a-select v-model="status" aria-label="筛选比对状态">
        <a-option value="all">全部状态</a-option><a-option value="passed">一致</a-option>
        <a-option value="mismatch">差异</a-option><a-option value="incomplete">无法比对</a-option>
      </a-select>
      <span>已筛选 {{ filtered.length }} 张表</span>
    </div>
    <a-table :data="filtered" row-key="source_table" size="small" :pagination="{ current: page, pageSize: 10, showTotal: true }" @page-change="page = $event"
      :scroll="{ x: content ? 1040 : 650 }" :expandable="{ icon: (_, record) => hasDetails(record as CompareTable) ? undefined : null }">
      <template #columns>
        <a-table-column :title="mongo ? '源表 → 目标集合' : '源表 → 目标表'" :width="224">
          <template #cell="{ record }"><code>{{ record.source_table }}</code><div class="muted">→ {{ record.target_table }}</div></template>
        </a-table-column>
        <a-table-column title="状态" :width="110"><template #cell="{ record }"><a-tag :color="compareBadge(record.status).color">{{ compareBadge(record.status).label }}</a-tag></template></a-table-column>
        <a-table-column title="源行数" data-index="source_rows" :width="108" />
        <a-table-column :title="mongo ? '目标文档数' : '目标行数'" :width="116"><template #cell="{ record }"><span :class="{ warn: record.source_rows !== record.target_rows }">{{ record.target_rows }}</span></template></a-table-column>
        <template v-if="content">
          <a-table-column v-for="col in counters" :key="col.key" :title="col.label" :width="94">
            <template #cell="{ record }"><span v-if="compareBadge(record.status).key === 'incomplete'">—</span><b v-else :class="{ warn: record[col.key] }">{{ record[col.key] }}</b></template>
          </a-table-column>
        </template>
        <a-table-column title="耗时"><template #cell="{ record }">{{ compareTime(record.duration_ms) }}</template></a-table-column>
      </template>
      <template #expand-row="{ record }">
        <div class="details">
          <a-alert v-if="record.error" type="error">{{ record.error }}</a-alert>
          <a-alert v-if="record.note">{{ record.note }}</a-alert>
          <details v-if="record.leaves?.length" :open="record.status === 'mismatch'">
            <summary>叶分区行数 · {{ record.leaves.length }} 个</summary>
            <div v-for="leaf in record.leaves" :key="leaf.source" class="leaf" :class="{ warn: leaf.source_rows !== leaf.target_rows }">
              <code>{{ leaf.source }} → {{ leaf.target }}</code><span>{{ leaf.source_rows }} / {{ leaf.target_rows }}</span>
            </div>
          </details>
          <details v-if="content && record.columns">
            <summary>字段映射 · {{ Object.keys(record.columns).length }} 列</summary>
            <code v-for="(name, key) in record.columns" :key="key" class="pair">{{ key }} → {{ name }}</code>
          </details>
          <div v-if="record.ignore_source?.length">忽略源列 · {{ record.ignore_source.join('、') }}</div>
          <div v-if="record.ignore_target?.length">忽略目标列 · {{ record.ignore_target.join('、') }}</div>
          <div v-if="content && record.columns" class="muted">{{ record.primary_key?.length ? '按源主键比对 · ' + record.primary_key.join('、') : '按整行及重复次数比对' }}</div>
          <div v-if="record.samples?.length" class="samples">
            <article v-for="(sample, index) in record.samples" :key="index">
              <div class="sample-title"><b>#{{ index + 1 }} {{ sampleName(sample) }}</b><code>{{ sampleKey(sample) }}</code></div>
              <div v-if="sample.fields?.length" class="field"><b>字段</b><b>源值</b><b>目标值</b></div>
              <div v-for="field in sample.fields" :key="field.column" class="field">
                <code>{{ field.column }}<template v-if="record.columns?.[field.column] !== field.column"> → {{ record.columns?.[field.column] }}</template></code>
                <code class="source">{{ formatDataValidationValue(field.source) }}</code>
                <code class="target">{{ formatDataValidationValue(field.target) }}</code>
              </div>
            </article>
          </div>
        </div>
      </template>
    </a-table>
    <p class="muted">{{ content ? '展开查看差异，每张表最多保留 20 个样例。长文本最多展示 256 个字符，二进制仅展示长度和摘要。' : '数量相等无法证明内容一致。' }}无法比对的表可能只记录了部分行数。</p>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { CompareReport, CompareTable } from '@/api/dataCompare'
import type { DataValidationDifference } from '@/api/migration'
import { compareBadge, compareTime, filterComparisons } from '@/utils/dataCompare'
import { formatDataValidationValue } from '@/utils/migrationReport'

const props = defineProps<{ report: CompareReport; content: boolean; mongo: boolean }>()
const counters = [
  { key: 'missing_rows', label: '目标缺失' }, { key: 'extra_rows', label: '目标多余' },
  { key: 'changed_rows', label: '字段变化行' }, { key: 'duplicate_keys', label: '重复主键' },
] as const
const query = ref('')
const status = ref('all')
const page = ref(1)
const filtered = computed(() => filterComparisons(props.report.tables, query.value, status.value))
watch([status, query], () => { page.value = 1 })
const hasDetails = (t: CompareTable) => t.error || t.note || t.leaves?.length || t.samples?.length || t.columns || t.ignore_source?.length || t.ignore_target?.length
const sampleName = (s: DataValidationDifference) => ({ missing: '目标缺失', extra: '目标多余', changed: '字段变化', duplicate_key: '重复主键' }[s.type])
const sampleKey = (s: DataValidationDifference) => Object.entries(s.key || {}).map(([key, value]) => key + '=' + formatDataValidationValue(value)).join('，')
</script>

<style scoped>
.results { container-type:inline-size; min-width:0; background:var(--bg-surface); border:1px solid var(--border); border-radius:var(--radius-md); padding:18px; }
.metrics { display:grid; grid-template-columns:repeat(auto-fit,minmax(108px,1fr)); gap:12px; margin-bottom:18px; }
.metrics div { border-left:2px solid var(--border); padding-left:12px; }
.metrics,.toolbar,.muted { color:var(--fg-muted); font-size:12px; }
.metrics strong { display:block; font-size:22px; font-weight:600; color:var(--fg-primary); margin-top:6px; font-variant-numeric:tabular-nums; }
.good { color:#15803d !important; }
.warn { color:#ad5700 !important; }
.bad { color:var(--destructive) !important; }
.toolbar,.sample-title,.leaf { display:flex; align-items:center; flex-wrap:wrap; gap:10px; margin-bottom:12px; }
.toolbar :deep(.arco-input-wrapper) { max-width:280px; }
.toolbar :deep(.arco-select) { width:148px; }
.details { max-width:calc(100cqi - 32px); display:grid; gap:10px; grid-template-columns:minmax(0,1fr); font-size:13px; }
.samples { max-height:420px; overflow:auto; }
article { padding:12px; background:var(--bg-surface); border:1px solid var(--border); border-radius:6px; margin-bottom:8px; }
.field { display:grid; grid-template-columns:1fr 2fr 2fr; border-top:1px solid var(--border); }
.field > * { padding:8px; min-width:0; white-space:pre-wrap; }
.source { background:#ecfdf3; color:#185b3a; }
.target { background:#fff5e9; color:#934310; }
.leaf { justify-content:space-between; margin:6px 0; }
.pair { display:inline-block; padding:4px 12px 4px 0; }
code,.details,.muted { overflow-wrap:anywhere; }
summary { cursor:pointer; }
p { margin-bottom:0; line-height:1.6; }
</style>
