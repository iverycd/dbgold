<template>
  <div class="original-error" :class="{ 'original-error-compact': compact }">
    <template v-if="summaryText">
      <div class="original-error-heading">
        <span>
          <svg v-if="compact" width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true">
            <circle cx="12" cy="12" r="9" /><path d="M12 7v6m0 4v-.4" />
          </svg>
          {{ heading || '原始报错' }}
        </span>
        <a-button type="text" size="mini" @click="emit('copy', summaryText)">复制报错</a-button>
      </div>
      <pre class="original-error-text" tabindex="0" :aria-label="heading || '原始报错内容'">{{ summaryText }}</pre>
    </template>
    <details v-if="compact && driverText" :key="driverText" class="driver-error-details">
      <summary>数据库驱动异常详情</summary>
      <div class="driver-error-content">
        <pre class="original-error-text" tabindex="0" aria-label="数据库驱动异常内容">{{ driverText }}</pre>
        <a-button type="text" size="mini" @click="emit('copy', driverText)">复制驱动异常</a-button>
      </div>
    </details>
    <template v-else-if="driverText">
      <div class="original-error-heading driver-error-heading">
        <span>数据库驱动异常</span>
        <a-button type="text" size="mini" @click="emit('copy', driverText)">复制驱动异常</a-button>
      </div>
      <pre class="original-error-text" tabindex="0" aria-label="数据库驱动异常内容">{{ driverText }}</pre>
    </template>
    <p v-else-if="!summaryText" class="original-error-empty">报告未保存该对象的错误原文，请查看任务执行日志。</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { MigrationDriverError } from '@/api/migration'
import { formatDriverError } from '@/utils/migrationDataIssues'

const props = defineProps<{ error?: string; heading?: string; driverError?: MigrationDriverError; compact?: boolean }>()
const emit = defineEmits<{ copy: [error: string] }>()
const driverText = computed(() => formatDriverError(props.driverError))
const summaryText = computed(() => {
  const error = props.error?.trim() ? props.error : ''
  if (!driverText.value) return error
  const message = props.driverError?.message || ''
  if (props.compact) return error || message
  return error === message ? '' : error
})
</script>

<style scoped>
.original-error {
  margin: 8px 0;
  padding: 8px 12px;
  border: 1px solid rgba(var(--red-6), .18);
  border-radius: 6px;
  background: var(--color-danger-light-1);
  color: var(--color-text-1);
}
.original-error-heading {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  color: rgb(var(--red-7));
  font-weight: 600;
  font-size: 12px;
}
.original-error-text {
  margin: 4px 0 0;
  max-height: 200px;
  overflow: auto;
  overflow-wrap: anywhere;
  white-space: pre-wrap;
  font: 12px/1.65 var(--font-mono, monospace);
}
.original-error-empty { margin: 4px 0 0; color: var(--color-text-2); font-size: 13px; }
.original-error-text + .driver-error-heading { margin-top: 8px; padding-top: 7px; border-top: 1px solid rgba(var(--red-6), .15); }
.original-error-compact {
  min-width: 0;
  margin: 0;
  padding: 8px 13px 10px;
  border: 0;
  border-left: 3px solid rgba(var(--red-6), .7);
  background: rgba(var(--red-6), .05);
}
.original-error-compact .original-error-heading { font-size: 13px; }
.original-error-compact .original-error-heading span { display: inline-flex; align-items: center; gap: 6px; }
.original-error-compact .original-error-text { min-width: 0; margin: 0; font-size: 13px; }
.driver-error-details summary {
  width: fit-content;
  padding-top: 5px;
  color: var(--color-text-2);
  font-size: 12px;
  line-height: 20px;
  cursor: pointer;
}
.driver-error-details summary:hover { color: var(--color-text-1); }
.driver-error-content {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  align-items: flex-start;
  gap: 4px 12px;
  margin-top: 6px;
  padding-top: 6px;
  border-top: 1px solid rgba(var(--red-6), .12);
}
.driver-error-content pre { flex: 1 1 240px; }
</style>
