<template>
  <a-modal visible :title="retry ? '确认重试原请求' : '核对执行目标'" :mask-closable="false" :footer="false" @cancel="emit('cancel')">
    <a-alert :type="production ? 'error' : 'warning'">{{ review.reason }}</a-alert>
    <p v-if="retry">本次沿用原会话。下方列出建会话时的目标，之前的 SQL 可能已切换数据库或 Schema。</p>
    <dl>
      <dt>环境</dt><dd><a-tag :color="production ? 'red' : undefined">{{ connection.env || '未标记' }}</a-tag></dd>
      <dt>连接</dt><dd>{{ connection.name }} · {{ getDbTypeLabel(connection.db_type) }}</dd>
      <dt>地址</dt><dd>{{ connection.host }} · 端口 {{ connection.port }}</dd>
      <dt>账号</dt><dd>{{ connection.username }}</dd>
      <dt>数据库</dt><dd>{{ context.catalog || '默认数据库' }}</dd>
      <dt>Schema</dt><dd>{{ context.namespace || '默认上下文' }}{{ connection.db_type === 'sqlserver' ? '（仅用于浏览和补全）' : '' }}</dd>
      <dt>执行范围</dt><dd>{{ scope }}</dd>
    </dl>
    <pre>{{ input.sql }}</pre>
    <div class="actions">
      <a-button @click="emit('cancel')">取消</a-button>
      <a-button type="primary" :class="{ danger: production || retry }" :status="production || retry ? 'danger' : 'normal'" @click="emit('confirm')">
        {{ retry ? '确认重试原请求' : '确认目标并执行' }}
      </a-button>
    </div>
  </a-modal>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { Connection } from '@/api/connections'
import type { QueryContext, QueryInput } from '@/api/query'
import type { EditorInput } from '@/composables/useQueryExecution'
import { getDbTypeLabel } from '@/utils/dbType'

export interface SubmissionReview {
  kind: 'target' | 'retry'
  tabId: string
  context: QueryContext
  connection: Connection
  input: EditorInput & QueryInput
  reason: string
}

// The parent mounts a fresh review for each request. Always preview the submitted snapshot.
const { review } = defineProps<{ review: SubmissionReview }>()
const emit = defineEmits<{ cancel: []; confirm: [] }>()
const { connection, context, input } = review
const retry = review.kind === 'retry'
const production = /生产|prod/i.test(connection.env)
const scope = computed(() => {
  if (input.mode === 'script') return '完整脚本'
  if (input.mode === 'selection') return '选区 · 从第 ' + ((input.lineOffset ?? 0) + 1) + ' 行开始'
  const lines = input.sql.slice(0, input.cursor ?? 0).split('\n')
  return '当前语句 · 光标位于第 ' + lines.length + ' 行，第 ' + (lines[lines.length - 1].length + 1) + ' 列'
})
</script>

<style scoped>
dl { display: grid; grid-template-columns: 85px 1fr; gap: 6px; align-items: center; }
dt { color: var(--fg-muted); }
p { color: var(--fg-secondary); font-size: 13px; }
.actions .danger { background: #b91c1c !important; border-color: #b91c1c !important; }
dd { margin: 0; overflow-wrap: anywhere; }
pre { margin: 0; padding: 12px; max-height: 24vh; overflow: auto; background: var(--bg-surface2); border: 1px solid var(--border); border-radius: var(--radius-sm); white-space: pre-wrap; overflow-wrap: anywhere; font: 12px/1.6 var(--font-mono); }
.actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 18px; }
</style>
