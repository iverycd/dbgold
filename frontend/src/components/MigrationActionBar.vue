<template>
  <div class="migration-action-bar" role="region" aria-label="迁移操作">
    <div class="migration-action-status" role="status">
      <span class="migration-status-dot" :class="{ 'is-busy': busy }"></span>
      {{ status }}
    </div>
    <a-space wrap><slot /></a-space>
  </div>
</template>

<script setup lang="ts">
defineProps<{ status: string; busy?: boolean }>()
</script>

<style scoped>
.migration-action-bar {
  position: sticky;
  bottom: 0;
  z-index: 10;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: var(--migration-gap, 14px);
  padding: 12px 18px;
  border: 1px solid var(--color-border-2);
  border-radius: 10px;
  background: var(--color-bg-1);
  box-shadow: 0 -3px 16px rgb(15 23 42 / 5%);
}
/* Cover the scroll container's bottom padding while the action bar is sticky. */
.migration-action-bar::after {
  content: '';
  position: absolute;
  inset: calc(100% + 1px) -1px auto;
  height: 24px;
  background: var(--bg-base);
}
.migration-action-status { display: flex; align-items: center; gap: 9px; color: var(--color-text-2); font-size: 13px; overflow-wrap: anywhere; }
.migration-status-dot { width: 7px; height: 7px; flex-shrink: 0; border-radius: 50%; background: var(--color-text-4); }
.migration-status-dot.is-busy { background: #16a34a; box-shadow: 0 0 0 4px rgb(22 163 74 / 10%); }
.migration-action-bar :deep(.arco-space) { max-width: 100%; margin-left: auto; justify-content: flex-end; }
@container (max-width: 640px) {
  .migration-action-bar { gap: 8px; padding: 10px 12px; }
  .migration-action-status { font-size: 12px; }
}
</style>
