<template>
  <a-drawer :visible="visible" title="我的执行历史" width="min(540px, 96vw)" :footer="false"
    @cancel="emit('update:visible', false)">
    <div class="filters">
      <a-select v-model="connectionId" aria-label="按连接筛选" placeholder="全部连接" allow-search allow-clear>
        <a-option v-for="connection in connections" :key="connection.id" :value="connection.id">{{ connection.name }}</a-option>
      </a-select>
      <a-select v-model="status" aria-label="按执行状态筛选" placeholder="全部状态" allow-clear>
        <a-option v-for="(label, key) in labels" :key="key" :value="key">{{ label }}</a-option>
      </a-select>
      <a-button aria-label="刷新执行历史" title="刷新执行历史" :loading="loading" @click="load(false)">
        <template #icon><icon-refresh /></template>
      </a-button>
    </div>
    <p class="hint">仅打开所选步骤，请核对脚本片段和分隔符。目标为建会话时的库和 Schema，原事务和后续切库操作不会恢复。</p>
    <a-empty v-if="!loading && !error && !entries.length" description="暂无匹配的执行记录" />
    <article v-for="item in entries" :key="item.id">
      <div class="meta">
        <a-tag size="small" :color="colors[item.status]">{{ labels[item.status] ?? item.status }}</a-tag>
        <time :datetime="item.created_at">{{ new Date(item.created_at).toLocaleString() }}</time>
        <span>{{ item.duration_ms }} ms</span>
      </div>
      <div class="target">
        <strong>{{ item.connection_name }}</strong>
        <span>{{ getDbTypeLabel(item.db_type) }}</span>
        <span>{{ [item.catalog, item.namespace !== item.catalog && item.namespace].filter(Boolean).join(' / ') }}</span>
      </div>
      <pre class="preview" :class="{ compact: expanded !== item.id }">{{ expanded === item.id || item.sql.length <= 240 ? item.sql : item.sql.slice(0, 240) + '…' }}</pre>
      <div v-if="expanded === item.id" class="meta">
        <span>读取 {{ item.row_count }} 行 · 影响 {{ item.affected_rows }} 行</span>
        <span v-if="item.truncated">结果已截断</span>
      </div>
      <pre v-if="item.error" class="error" :class="{ compact: expanded !== item.id }">{{ item.error }}</pre>
      <div class="actions">
        <a-button size="mini" type="text" @click="expanded = expanded === item.id ? undefined : item.id">
          {{ expanded === item.id ? '收起' : '查看详情' }}
        </a-button>
        <SqlCopyButton :text="item.sql" />
        <a-button size="small" @click="emit('open', item)">
          <template #icon><icon-plus /></template>在新标签打开
        </a-button>
      </div>
    </article>
    <a-alert v-if="error" type="error">{{ error }} <a-button size="mini" @click="load(entries.length > 0)">重试</a-button></a-alert>
    <div v-else-if="loading || more" class="load">
      <a-spin v-if="loading" />
      <a-button v-else long @click="load(true)">加载更早记录</a-button>
    </div>
  </a-drawer>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import type { Connection } from '@/api/connections'
import { listQueryHistory, type QueryHistoryEntry } from '@/api/query'
import { queryError } from '@/composables/useQueryExecution'
import { getDbTypeLabel } from '@/utils/dbType'
import SqlCopyButton from './SqlCopyButton.vue'

const props = defineProps<{ visible: boolean; connections: Connection[] }>()
const emit = defineEmits<{ 'update:visible': [visible: boolean]; open: [entry: QueryHistoryEntry] }>()
const labels: Record<string, string> = { success: '成功', failed: '失败', cancelled: '已取消', unknown: '状态未知' }
const colors: Record<string, string> = { success: 'green', failed: 'red', cancelled: 'gray', unknown: 'orange' }
const connectionId = ref<number>(), status = ref<string>(), expanded = ref<number>()
const entries = shallowRef<QueryHistoryEntry[]>([])
const loading = ref(false), more = ref(false), error = ref('')
const pageSize = 20
let version = 0

async function load(append: boolean) {
  if (append && loading.value) return
  const current = ++version
  if (!append) {
    entries.value = []
    expanded.value = undefined
    more.value = false
  }
  error.value = ''
  loading.value = true
  try {
    // One extra entry tells us whether the cursor can advance, without a separate count.
    const { data } = await listQueryHistory({
      connection_id: connectionId.value || undefined, status: status.value || undefined,
      before_id: entries.value[entries.value.length - 1]?.id, limit: pageSize + 1,
    })
    if (current !== version) return
    more.value = (data?.length ?? 0) > pageSize
    entries.value = entries.value.concat((data ?? []).slice(0, pageSize))
  } catch (cause) {
    if (current === version) error.value = queryError(cause, '读取执行历史失败')
  } finally {
    if (current === version) loading.value = false
  }
}

watch([() => props.visible, connectionId, status], () => {
  if (props.visible) void load(false)
  else { ++version; entries.value = []; loading.value = false }
}, { immediate: true })
onBeforeUnmount(() => { ++version })
</script>

<style scoped>
.filters { display: grid; grid-template-columns: minmax(0, 1fr) minmax(100px, 0.64fr) auto; gap: 8px; }
.hint, .meta, .target span { color: var(--fg-muted); font-size: 12px; line-height: 1.6; }
.hint { margin: 10px 0 16px; }
article { padding: 14px 0; border-top: 1px solid var(--border); }
.meta, .target, .actions { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
.target { margin: 7px 0; overflow-wrap: anywhere; color: var(--fg-primary); }
.meta span:last-child, .actions > :last-child { margin-left: auto; }
.actions { justify-content: space-between; margin-top: 8px; }
pre { margin: 0; padding: 8px 10px; max-height: 32vh; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; font: 12px/1.6 var(--font-mono); }
.preview { background: var(--bg-surface2); border-radius: var(--radius-sm); color: var(--fg-primary); }
.compact { max-height: 72px; }
.error { color: var(--destructive); }
.load { text-align: center; margin-top: 12px; }
</style>
