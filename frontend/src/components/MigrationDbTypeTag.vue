<template>
  <a-tag v-if="dbType" class="migration-db-type" :color="getDbTypeColor(dbType)" size="small">
    <span class="type-name">{{ getDbTypeLabel(dbType) }}</span>
    <svg class="type-highlight" aria-hidden="true" focusable="false" width="100%" height="100%">
      <!-- 各段共用同一个亮点，向后逐渐变淡，长度按标签周长的百分比计算。 -->
      <rect width="100%" height="100%" pathLength="100" stroke-dasharray="0 70 30 0" opacity=".2" />
      <rect width="100%" height="100%" pathLength="100" stroke-dasharray="0 78 22 0" opacity=".4" />
      <rect width="100%" height="100%" pathLength="100" stroke-dasharray="0 85 15 0" opacity=".7" />
      <rect width="100%" height="100%" pathLength="100" stroke-dasharray="0 92 8 0" />
    </svg>
  </a-tag>
</template>

<script setup lang="ts">
import { getDbTypeColor, getDbTypeLabel } from '@/utils/dbType'

defineProps<{ dbType?: string }>()
</script>

<style scoped>
.migration-db-type {
  position: relative;
  max-width: 100%;
  height: auto;
  min-height: 20px;
  white-space: normal;
  overflow-wrap: anywhere;
  overflow: visible;
}
.type-name {
  color: color-mix(in srgb, currentColor 62%, var(--color-text-1));
}
.type-highlight {
  position: absolute;
  inset: 0;
  pointer-events: none;
  overflow: visible;
  fill: none;
  stroke: currentColor;
  stroke-width: 1.6;
  stroke-linecap: round;
  filter: drop-shadow(0 0 2px currentColor);
  opacity: 0;
}
.type-highlight rect { rx: var(--radius-sm); }
@media (prefers-reduced-motion: no-preference) {
  .type-highlight { animation: trace-border 3s linear infinite; }
}
/* 前 2 秒顺时针走完一圈，最后 1 秒停顿。 */
@keyframes trace-border {
  0% { stroke-dashoffset: 0; opacity: 0; }
  5%, 60% { opacity: 1; }
  66.6667%, 100% { stroke-dashoffset: -100; opacity: 0; }
}
</style>
