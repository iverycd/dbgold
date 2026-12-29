<template>
  <a-button type="text" size="mini" class="sql-copy-button" :disabled="!text?.trim()"
    @mousedown.prevent @click.stop="copy">
    <template #icon><icon-copy aria-hidden="true" /></template>
    {{ label }}
  </a-button>
</template>

<script setup lang="ts">
import { Message } from '@arco-design/web-vue'
import { copyText } from '@/utils/clipboard'

const props = withDefaults(defineProps<{ text?: string | null; label?: string }>(), {
  label: '复制 SQL',
})

async function copy() {
  const { text, label } = props
  if (!text?.trim()) return
  try {
    await copyText(text)
    Message.success(label === '复制 SQL' ? 'SQL 已复制' : `已${label}`)
  } catch {
    Message.error(`${label}${label.endsWith('SQL') || label.endsWith('DDL') ? ' ' : ''}失败`)
  }
}
</script>

<style scoped>
.sql-copy-button {
  flex-shrink: 0;
  white-space: nowrap;
}
</style>
