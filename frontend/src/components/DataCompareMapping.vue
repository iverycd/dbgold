<template>
  <a-drawer :visible="true" title="表与字段映射" width="min(800px, 96vw)" :mask-closable="false" @cancel="emit('close')" :footer="false">
    <div class="editor">
      <a-alert v-if="error" type="error">{{ error }} <a-button size="mini" @click="retry">重试</a-button></a-alert>
      <div class="pair">
        <div><label>源表</label>
          <a-select :model-value="draft.source_table || undefined" :options="sourceNames" placeholder="选择需要调整的表" :loading="loadingNames" allow-search @change="changeSource(String($event))" />
        </div>
        <div><label>{{ mongo ? '目标集合' : '目标表' }}</label>
          <a-select :model-value="draft.target_table || undefined" :options="targetNames" :disabled="!draft.source_table" :loading="loadingNames" allow-search placeholder="选择对应的目标" @change="changeTarget(String($event))" />
        </div>
      </div>
      <template v-if="config.mode === 'content' && draft.source_table && draft.target_table">
        <div class="line"><strong>字段对应关系</strong><span>按列名精确匹配，主键必须保留</span></div>
        <a-table :data="sourceColumns" row-key="name" :loading="loadingColumns" size="small" :pagination="{ pageSize: 10 }" :scroll="{ x: 500 }">
          <template #columns>
            <a-table-column title="源列" :width="226">
              <template #cell="{ record }">
                <code>{{ record.name }}</code> <a-tag v-if="record.primary_key" size="small" color="blue">主键</a-tag>
                <small>{{ record.data_type }}</small>
              </template>
            </a-table-column>
            <a-table-column title="目标列" :width="264">
              <template #cell="{ record }">
                <a-select v-model="pairs[record.name]" :disabled="draft.ignore_source?.includes(record.name)" allow-search size="small">
                  <a-option v-for="col in targetColumns" :key="col.name" :value="col.name" :disabled="draft.ignore_target?.includes(col.name)">
                    {{ col.name }} · {{ col.data_type }} {{ col.primary_key ? '（主键）' : '' }}
                  </a-option>
                </a-select>
              </template>
            </a-table-column>
            <a-table-column title="忽略源列" :width="96" align="center">
              <template #cell="{ record }">
                <a-checkbox :disabled="record.primary_key" :model-value="draft.ignore_source?.includes(record.name)" @change="toggleSource(record.name, $event === true)" />
              </template>
            </a-table-column>
          </template>
        </a-table>
        <div>
          <label>忽略的目标列</label>
          <a-select v-model="draft.ignore_target" multiple allow-clear allow-search placeholder="选择目标端无需核对的非主键列">
            <a-option v-for="col in targetColumns" :key="col.name" :value="col.name" :disabled="col.primary_key">{{ col.name }}</a-option>
          </a-select>
        </div>
      </template>
      <a-alert v-if="issue && draft.source_table && !error && !loadingColumns && !loadingNames" type="warning">{{ issue }}</a-alert>
      <div class="line">
        <span>未单独配置的表仍按同名比对。</span>
        <a-button type="primary" :disabled="!!issue || loadingColumns || loadingNames || !!error" @click="save">保存映射</a-button>
      </div>
      <div class="line"><strong>已配置 {{ config.mappings.length }} 张表</strong><a-button @click="emit('close')">完成</a-button></div>
      <a-table v-if="config.mappings.length" :data="config.mappings" row-key="source_table" :pagination="{ pageSize: 8 }" size="small" :scroll="{ x: 450 }">
        <template #columns>
          <a-table-column title="源表" data-index="source_table" />
          <a-table-column title="目标" data-index="target_table" />
          <a-table-column title="操作" :width="140">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="changeSource(record.source_table)">编辑</a-button>
              <a-button type="text" size="small" status="danger" @click="remove(record.source_table)">移除</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>
  </a-drawer>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { listQueryColumns, type QueryColumn } from '@/api/query'
import { listCompareTables, type CompareConfig, type CompareMapping } from '@/api/dataCompare'
import { inCompareScope, mappingIssue } from '@/utils/dataCompare'

const props = defineProps<{ config: CompareConfig; mongo: boolean }>()
const emit = defineEmits<{ close: []; update: [rows: CompareMapping[]] }>()
const sourceNames = ref<string[]>([])
const targetNames = ref<string[]>([])
const sourceColumns = ref<QueryColumn[]>([])
const targetColumns = ref<QueryColumn[]>([])
const pairs = ref<Record<string, string>>(Object.create(null))
const empty = (): CompareMapping => ({ source_table: '', target_table: '', ignore_source: [], ignore_target: [] })
const draft = ref<CompareMapping>(empty())
const loadingNames = ref(false)
const loadingColumns = ref(false)
const error = ref('')
let serial = 0

async function loadNames() {
  loadingNames.value = true
  error.value = ''
  try {
    const [left, right] = await Promise.all([listCompareTables(props.config.source), listCompareTables(props.config.target)])
    sourceNames.value = left.data.filter(inCompareScope(props.config))
    targetNames.value = right.data
    if (sourceNames.value.length === 1) changeSource(sourceNames.value[0])
  } catch (e: any) {
    error.value = e.response?.data?.error || '加载表清单失败'
  } finally { loadingNames.value = false }
}

function changeSource(name: string) {
  const saved = props.config.mappings.find(m => m.source_table === name)
  draft.value = saved ? { ...empty(), ...JSON.parse(JSON.stringify(saved)) } :
    { ...empty(), source_table: name, target_table: targetNames.value.includes(name) ? name : '' }
  void loadColumns()
}
function changeTarget(name: string) {
  draft.value = { ...empty(), source_table: draft.value.source_table, target_table: name }
  void loadColumns()
}
function retry() {
  if (!sourceNames.value.length || !targetNames.value.length) void loadNames()
  else void loadColumns()
}
async function loadColumns() {
  const token = ++serial
  const m = draft.value
  pairs.value = Object.create(null)
  sourceColumns.value = []
  targetColumns.value = []
  loadingColumns.value = false
  error.value = ''
  if (!m.source_table || !m.target_table || props.config.mode === 'count' || !inCompareScope(props.config)(m.source_table)) return
  loadingColumns.value = true
  try {
    const [a, b] = await Promise.all([listQueryColumns(props.config.source, m.source_table), listQueryColumns(props.config.target, m.target_table)])
    if (token !== serial) return
    sourceColumns.value = a.data
    targetColumns.value = b.data
    for (const c of a.data) {
      pairs.value[c.name] = m.columns && Object.prototype.hasOwnProperty.call(m.columns, c.name) ? m.columns[c.name] : c.name
    }
  } catch (e: any) {
    if (token === serial) error.value = e.response?.data?.error || '加载字段失败'
  } finally { if (token === serial) loadingColumns.value = false }
}
function toggleSource(name: string, value: boolean) {
  const m = draft.value
  const update = (list: string[] = [], key: string) => value ? [...new Set([...list, key])] : list.filter(v => v !== key)
  m.ignore_source = update(m.ignore_source, name)
  const match = targetColumns.value.find(c => c.name === pairs.value[name])
  if (match && !match.primary_key) m.ignore_target = update(m.ignore_target, match.name)
}
const candidate = computed<CompareMapping>(() => {
  const m = draft.value
  if (props.config.mode === 'count') return { source_table: m.source_table, target_table: m.target_table, partitions: m.partitions }
  const columns = Object.fromEntries(sourceColumns.value.filter(c => !m.ignore_source?.includes(c.name)).map(c => [c.name, pairs.value[c.name]]))
  return { ...m, columns }
})
const issue = computed(() => {
  const m = candidate.value
  if (!sourceNames.value.includes(m.source_table) || !targetNames.value.includes(m.target_table)) return '请选择可用的源表和目标表或集合'
  if (props.config.mappings.some(other => other.source_table !== m.source_table && other.target_table === m.target_table)) return '目标已被其他源表使用'
  return props.config.mode === 'content' ? mappingIssue(m, sourceColumns.value, targetColumns.value) : ''
})
function remove(name: string) {
  emit('update', props.config.mappings.filter(m => m.source_table !== name))
  if (name === draft.value.source_table) { draft.value = empty(); void loadColumns() }
}
function save() {
  if (issue.value) return
  emit('update', [candidate.value, ...props.config.mappings.filter(m => m.source_table !== candidate.value.source_table)])
  Message.success('已保存当前表映射')
}
onMounted(loadNames)
</script>

<style scoped>
.editor { display:grid; gap:16px; min-width:0; }
.pair { display:grid; grid-template-columns:repeat(2,minmax(0,1fr)); gap:12px; }
label, small { display:block; margin:4px 0; }
small,.line span { color:var(--fg-muted); font-size:12px; }
.line { display:flex; flex-wrap:wrap; align-items:center; gap:8px; justify-content:space-between; }
code { overflow-wrap:anywhere; }
@media(max-width:540px) { .pair { grid-template-columns:1fr; } }
</style>
