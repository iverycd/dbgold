<template>
  <section class="execution-summary" aria-label="本次迁移配置">
    <a-popover position="bottom" trigger="click">
      <button type="button" class="execution-overview" aria-label="查看本次任务的配置明细">
        <span class="execution-connection">
          <a-tag color="orange" size="small">{{ sourceType ? getDbTypeLabel(sourceType) : '源库' }}</a-tag>
          <strong>{{ source }}</strong>
        </span>
        <icon-arrow-right class="execution-arrow" aria-hidden="true" />
        <span class="execution-connection">
          <a-tag color="blue" size="small">{{ targetType ? getDbTypeLabel(targetType) : '目标库' }}</a-tag>
          <strong>{{ target }}</strong>
        </span>
        <span class="execution-options">
          <span>{{ scope }}</span><span>{{ content }}</span>
          <icon-info-circle aria-hidden="true" />
        </span>
      </button>
      <template #content>
        <dl class="execution-details" tabindex="0" aria-label="本次任务提交的配置">
          <dt>源库</dt><dd>{{ sourceDetail || source }}</dd>
          <dt>目标库</dt><dd>{{ targetDetail || target }}</dd>
          <dt>迁移范围</dt><dd>{{ scopeDetail || scope }}</dd>
          <dt>迁移内容</dt><dd>{{ contentDetail || content }}</dd>
        </dl>
      </template>
    </a-popover>
    <div class="execution-actions">
      <slot />
      <button type="button" class="execution-toggle" :aria-expanded="expanded" @click="$emit('update:expanded', !expanded)">
        {{ expanded ? '收起配置' : '展开配置' }}
        <icon-up v-if="expanded" aria-hidden="true" />
        <icon-down v-else aria-hidden="true" />
      </button>
    </div>
  </section>
</template>

<script setup lang="ts">
import { getDbTypeLabel } from '@/utils/dbType'

defineProps<{
  expanded: boolean
  source: string
  target: string
  scope: string
  content: string
  sourceType?: string
  targetType?: string
  sourceDetail?: string
  targetDetail?: string
  scopeDetail?: string
  contentDetail?: string
}>()
defineEmits<{ 'update:expanded': [expanded: boolean] }>()
</script>

<style scoped>
.execution-summary {
  display: flex;
  align-items: center;
  gap: 16px;
  margin-bottom: var(--migration-gap, 14px);
  padding: 10px 16px;
  background: var(--color-bg-1);
  border: 1px solid var(--color-border-2);
  border-radius: 10px;
}
.execution-summary button {
  padding: 4px 0;
  border: none;
  background: transparent;
  color: var(--color-text-2);
  font: inherit;
  font-size: 13px;
  text-align: left;
  cursor: pointer;
}
.execution-overview {
  flex: 1;
  min-width: 0;
  display: grid;
  align-items: center;
  grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr) minmax(0, 1.2fr);
  gap: 14px;
}
.execution-connection, .execution-options, .execution-actions, .execution-toggle {
  display: flex;
  align-items: center;
  min-width: 0;
  gap: 8px;
}
.execution-connection strong { font-weight: 600; }
.execution-connection strong, .execution-options span, .execution-connection :deep(.arco-tag) {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.execution-connection :deep(.arco-tag) { flex-shrink: 0; max-width: 52%; }
.execution-options {
  color: var(--color-text-3);
  padding-left: 16px;
  border-left: 1px solid var(--color-border-2);
}
.execution-options span + span::before { content: '·'; margin-right: 8px; }
.execution-arrow, .execution-overview:hover .arco-icon, .execution-summary .execution-toggle {
  color: var(--color-primary-7);
}
.execution-arrow { font-size: 18px; }
.execution-options .arco-icon { flex-shrink: 0; color: var(--color-text-4); }
.execution-actions { flex-shrink: 0; flex-wrap: wrap; justify-content: flex-end; }
.execution-summary .execution-toggle { font-weight: 600; white-space: nowrap; }
.execution-toggle:hover { text-decoration: underline; }
.execution-details {
  display: grid;
  grid-template-columns: auto minmax(0, 1fr);
  gap: 8px 12px;
  margin: 0;
  max-width: min(460px, 72vw);
  max-height: min(360px, 50vh);
  overflow: auto;
  font-size: 13px;
  line-height: 1.6;
}
.execution-details dt { color: var(--color-text-3); }
.execution-details dd { margin: 0; overflow-wrap: anywhere; white-space: pre-line; }
@container (max-width: 1023px) {
  .execution-overview { grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr); row-gap: 8px; }
  .execution-options { grid-column: 1 / -1; border-left: 0; padding-left: 0; }
}
@container (max-width: 640px) {
  .execution-summary { flex-direction: column; align-items: stretch; gap: 4px; padding: 8px 12px; }
  .execution-overview { gap: 6px; }
  .execution-connection { flex-direction: column; align-items: flex-start; gap: 4px; }
  .execution-connection strong, .execution-connection :deep(.arco-tag) { max-width: 100%; }
  .execution-actions { justify-content: space-between; }
  .execution-toggle { margin-left: auto; }
}
</style>
