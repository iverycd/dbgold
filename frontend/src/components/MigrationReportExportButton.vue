<template>
  <a-button-group type="outline" :size="size">
    <a-button :disabled="unavailable" :loading="loading" title="导出 HTML 报告" @click="download('html')">
      <template #icon><icon-download aria-hidden="true" /></template>
      导出报告
    </a-button>
    <a-dropdown v-model:popup-visible="open" position="br" trigger="click">
      <a-button ref="trigger" :disabled="unavailable" aria-label="选择导出格式" :aria-expanded="open"
        @keydown.down.prevent="open = true">
        <template #icon><icon-down aria-hidden="true" /></template>
      </a-button>
      <template #content>
        <a-doption v-for="(option, index) in options" :key="option.format" ref="choices"
          :value="option.format" :disabled="unavailable" role="button" tabindex="0"
          @click="download(option.format)" @keydown.enter.space.prevent="download(option.format)"
          @keydown.up.down.prevent="focusChoice(1 - index)"
          @keydown.esc.prevent.stop="closeMenu" @keydown.tab="closeMenu">
          {{ option.label }}
        </a-doption>
      </template>
    </a-dropdown>
  </a-button-group>
</template>

<script setup lang="ts">
import { computed, ref, watch, type ComponentPublicInstance } from 'vue'
import type { MigrationReportExportFormat } from '@/utils/migrationReportExport'

const props = defineProps<{ size?: 'small' | 'medium'; disabled?: boolean; loading?: boolean }>()
const emit = defineEmits<{ export: [format: MigrationReportExportFormat] }>()
const options = [
  { format: 'html', label: 'HTML（默认）' },
  { format: 'txt', label: 'TXT' },
] as const
const unavailable = computed(() => props.disabled || props.loading)
const open = ref(false)
const trigger = ref<ComponentPublicInstance>()
const choices = ref<ComponentPublicInstance[]>([])

function focusChoice(index: number) {
  choices.value[index]?.$el.focus({ preventScroll: true })
}

watch(open, visible => {
  if (visible) focusChoice(0)
}, { flush: 'post' })
watch(unavailable, value => { if (value) open.value = false })

function closeMenu() {
  open.value = false
  trigger.value?.$el.focus({ preventScroll: true })
}

function download(format: MigrationReportExportFormat) {
  if (unavailable.value) return
  if (open.value) closeMenu()
  emit('export', format)
}
</script>
