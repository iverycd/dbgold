<template>
  <div class="original-error">
    <template v-if="error?.trim() && (!driverText || error !== driverError?.message)">
      <div class="original-error-heading">
        <span>{{ heading || '原始报错' }}</span>
        <a-button type="text" size="mini" @click="emit('copy', error)">复制报错</a-button>
      </div>
      <pre class="original-error-text" tabindex="0" :aria-label="heading || '原始报错内容'">{{ error }}</pre>
    </template>
    <template v-if="driverText">
      <div class="original-error-heading driver-error-heading">
        <span>数据库驱动异常</span>
        <a-button type="text" size="mini" @click="emit('copy', driverText)">复制驱动异常</a-button>
      </div>
      <pre class="original-error-text" tabindex="0" aria-label="数据库驱动异常内容">{{ driverText }}</pre>
    </template>
    <p v-else-if="!error?.trim()" class="original-error-empty">报告未保存该对象的错误原文，请查看任务执行日志。</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { MigrationDriverError } from '@/api/migration'
import { formatDriverError } from '@/utils/migrationDataIssues'

const props = defineProps<{ error?: string; heading?: string; driverError?: MigrationDriverError }>()
const emit = defineEmits<{ copy: [error: string] }>()
const driverText = computed(() => formatDriverError(props.driverError))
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
</style>
