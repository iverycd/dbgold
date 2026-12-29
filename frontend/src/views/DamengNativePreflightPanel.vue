<template>
  <section class="native-preview" aria-label="达梦 Schema 全对象迁移预检">
    <div class="native-heading"><h3>达梦 Schema 全对象迁移</h3><a-button v-if="!readonly" :loading="busy" :disabled="disabled" @click="$emit('check')">{{ result ? '重新预检' : '预检并查看对象计划' }}</a-button></div>
    <p>迁移所选 Schema 的全部对象和数据，保留对象名称与达梦原生定义。迁移期间请保持源库停写，并提前创建目标 Schema。</p>
    <template v-if="result">
      <a-alert :type="!preflightCanStart(result) ? 'error' : result.ready ? 'success' : 'warning'">{{ !preflightCanStart(result) ? '预检未通过，请先处理下方问题。' : result.ready ? '预检通过。启动任务时将重新核对源库和目标库。' : '部分可执行。将跳过受影响表及其依赖对象，其余对象继续迁移。启动任务时将重新核对源库和目标库。' }}</a-alert>
      <p>源：{{ result.source.schema }} · {{ result.source.version }} → 目标：{{ result.target.schema }} · {{ result.target.version }}</p>
      <p>发现 {{ result.objects?.length || 0 }} 个对象，同名冲突 {{ result.conflicts?.length || 0 }} 个，计划删除重建 {{ result.drops?.length || 0 }} 个。</p>
      <a-alert v-if="result.drops?.length" type="warning">覆盖已启用，以下对象将删除后重建，已有对象及数据会被替换。请核对删除清单。</a-alert>
      <details v-if="result.drops?.length" :open="result.drops.length <= 5">
        <summary>删除重建清单（{{ result.drops.length }}）</summary>
        <a-table :data="result.drops" row-key="id" :pagination="pagination" :scroll="scroll" size="small">
          <template #columns>
            <a-table-column title="类型" data-index="kind" :width="110" />
            <a-table-column title="Schema" data-index="schema" :width="140" />
            <a-table-column title="将删除的对象" data-index="name" :width="180" />
            <a-table-column title="删除语句">
              <template #cell="{ record }">
                <div class="native-sql">
                  <pre tabindex="0">{{ record.drop_sql }}</pre>
                  <SqlCopyButton :text="record.drop_sql" label="复制删除语句" />
                </div>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </details>
    </template>
    <details v-if="issues.length" open>
      <summary>检查问题（{{ issues.length }}）<span class="native-errors">阻止 {{ errorCount }}</span> 告警 {{ issues.length - errorCount }}</summary>
      <a-table :data="issues" :pagination="pagination" :scroll="scroll" size="small">
        <template #columns>
          <a-table-column title="级别" :width="90"><template #cell="{ record }"><a-tag :color="record.severity === 'warning' ? 'orange' : 'red'">{{ record.severity === 'warning' ? '告警' : '阻止项' }}</a-tag></template></a-table-column>
          <a-table-column title="对象" data-index="name" :width="200" />
          <a-table-column title="原因" data-index="reason" />
        </template>
      </a-table>
    </details>
    <details v-if="objects.length" :open="objects.length <= 5">
      <summary>对象清单（{{ objects.length }}）</summary>
      <a-table :data="objects" row-key="id" :pagination="pagination" :scroll="scroll" size="small" :expandable="{ icon: (_, record) => record.units?.length ? undefined : null }">
        <template #columns>
          <a-table-column title="对象类型" data-index="kind" />
          <a-table-column title="Schema" data-index="schema" />
          <a-table-column title="对象名" data-index="name" />
          <a-table-column title="所属表" data-index="table" />
          <a-table-column title="状态"><template #cell="{ record }">{{ statusLabel(record.status, record.managed) }}</template></a-table-column>
        </template>
        <template #expand-row="{ record }">
          <div class="native-sql">
            <pre tabindex="0">{{ plannedSQL(record.units) }}</pre>
            <SqlCopyButton :text="plannedSQL(record.units)" label="复制计划 SQL" />
          </div>
        </template>
      </a-table>
    </details>
  </section>
</template>
<script setup lang="ts">
import { computed } from 'vue'
import SqlCopyButton from '@/components/SqlCopyButton.vue'
import type { DamengNativePreflight, DamengNativeObject, DamengNativeIssue } from '@/api/migration'
import { preflightCanStart } from '@/utils/migrationReport'
const props = withDefaults(defineProps<{ result?: DamengNativePreflight | null; inventory?: DamengNativeObject[]; verification?: DamengNativeIssue[]; busy?: boolean; disabled?: boolean; readonly?: boolean }>(), { inventory: () => [], verification: () => [] })
defineEmits<{ check: [] }>()
const pagination = { pageSize: 10, simple: true, hideOnSinglePage: true }
const scroll = { x: 740, maxHeight: 'min(480px, 50vh)' }
const objects = computed(() => props.inventory?.length ? props.inventory : props.result?.objects ?? [])
const issues = computed(() => [...(props.result?.issues ?? []), ...(props.verification ?? [])]
  .sort((a, b) => Number(a.severity === 'warning') - Number(b.severity === 'warning')))
const errorCount = computed(() => issues.value.filter(issue => issue.severity !== 'warning').length)
function plannedSQL(units: DamengNativeObject['units']) {
  return units?.map(unit => unit.sql).join('\n\n')
}
function statusLabel(status?: string, managed?: boolean) {
  return ({ succeeded: '已完成', failed: '失败', pending: '待执行', blocked: '已跳过（依赖阻塞）', skipped: '已跳过', unknown: '结果未知', cancelled: '已取消', VALID: '源端有效', INVALID: '源端无效', Y: '源端有效', N: '源端无效' } as Record<string, string>)[status ?? ''] || status || (managed ? '随所属对象创建' : '待执行')
}
</script>
<style scoped>
.native-preview { min-width: 0; overflow-wrap: anywhere; padding: 20px; border: 1px solid var(--color-border-2); border-radius: 12px; margin: 16px 0; }
.native-preview :deep(.arco-table-cell) { overflow-wrap: anywhere; }
.native-heading { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 12px; }
h3 { margin: 0; }
p { color: var(--color-text-2); line-height: 1.7; }
details { margin-top: 12px; border-top: 1px solid var(--color-border-2); }
summary { cursor: pointer; padding: 12px 0; font-weight: 500; }
.native-errors { margin-inline: 8px; color: var(--destructive); }
.native-sql { display: flex; align-items: flex-start; flex-wrap: wrap; gap: 4px 12px; }
.native-sql pre { flex: 1 1 160px; min-width: 0; margin: 0; white-space: pre-wrap; overflow-wrap: anywhere; max-height: min(300px, 35vh); overflow: auto; }
</style>
