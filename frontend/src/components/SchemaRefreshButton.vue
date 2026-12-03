<template>
  <a-tooltip :content="label" :trigger="['hover', 'focus']">
    <a-button
      class="schema-refresh"
      size="small"
      :aria-label="label"
      :aria-busy="loading"
      :loading="loading"
      :disabled="disabled"
      @click="$emit('refresh')"
    >
      <template #icon><icon-refresh aria-hidden="true" /></template>
    </a-button>
  </a-tooltip>
</template>

<script setup lang="ts">
import { computed } from 'vue'

const props = defineProps<{ side: 'source' | 'target'; loading: boolean; disabled: boolean }>()
defineEmits<{ refresh: [] }>()

const label = computed(() => props.side === 'source' ? '刷新源 Schema 列表' : '刷新目标 Schema 列表')
</script>

<style scoped>
.schema-refresh { flex-shrink: 0; }
.schema-refresh:focus-visible { outline: 2px solid rgb(var(--primary-6)); outline-offset: 2px; }
</style>
