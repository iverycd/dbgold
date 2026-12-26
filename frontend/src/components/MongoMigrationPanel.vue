<template>
  <section class="mongo-panel" :aria-label="report ? 'MongoDB 集合迁移报告' : 'MongoDB 迁移预检'">
    <header>
      <h3>{{ report ? '集合迁移与数量核对' : 'MongoDB 迁移预检' }}</h3>
      <a-tag v-if="result" :color="result.ready ? 'green' : result.error ? 'red' : 'orange'">{{ summary.preflight }}</a-tag>
      <span v-if="report && job?.status !== 'running'" class="transfer">预估传输量 <strong>{{ formatEstimatedTransfer(job) }}</strong></span>
    </header>
    <p class="settings">{{ summary.settings.join(' · ') }}</p>
    <p>{{ summary.summary }}</p>
    <p v-if="report && result?.write_mode === 'overwrite'" class="settings">已提交数包含临时集合的写入。预估传输量只统计已发布到正式集合的数据。请以新增文档数和迁移状态核对正式集合。</p>
    <a-alert v-if="report && !result" type="warning">本次任务未记录集合明细，请查看任务日志。</a-alert>
    <MigrationWarningsTable v-if="report && summary.warningSummary.detailCount" :summary="summary.warningSummary" show-summary />
    <a-alert v-else-if="!report && summary.warningDetails.length" type="warning" :title="`迁移告警（${summary.warningDetails.length}）`">
      <ul><li v-for="warning in summary.warningDetails" :key="warning.mongoText">{{ warning.mongoText }}</li></ul>
    </a-alert>
    <a-table v-if="summary.tables.length" :data="summary.tables" row-key="table" size="small"
      :scroll="{ x: report ? 1080 : 750 }" :pagination="{ pageSize: 10, showTotal: true }">
      <template #columns>
        <a-table-column title="源表 → 集合" :width="220">
          <template #cell="{ record }">
            <strong>{{ record.table }}</strong> → {{ record.collection || '—' }}
            <div v-if="record.temporary_collection" class="temporary">临时集合 {{ record.temporary_collection }}</div>
          </template>
        </a-table-column>
        <a-table-column title="_id 来源" data-index="idSource" />
        <a-table-column title="源行数" data-index="source" :width="100" />
        <a-table-column v-if="result?.write_mode === 'append'" title="追加前文档" data-index="before" :width="110" />
        <a-table-column v-if="report" title="已提交" data-index="written" :width="100" />
        <a-table-column v-if="report" title="新增文档" data-index="increase" :width="100" />
        <a-table-column v-if="report" title="数量核对" :width="130">
          <template #cell="{ record }">
            <span :class="{ mismatch: record.mismatch }">{{ record.verification }}</span>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="115">
          <template #cell="{ record }">
            <a-tag :color="statusColor[record.status as MongoTableResult['status']]">{{ record.state }}</a-tag>
            <div v-if="record.failed_batch" class="mismatch">失败批次 {{ record.failed_batch }}</div>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <a-list v-if="summary.errors.length" :data="summary.errors" :pagination-props="summary.errors.length > 5 ? { pageSize: 5 } : undefined" :bordered="false" size="small">
      <template #header>错误明细（{{ summary.errors.length }}）</template>
      <template #item="{ item }">
        <a-list-item>
          <MigrationOriginalError :heading="item.table" :error="item.message" @copy="copyError" />
        </a-list-item>
      </template>
    </a-list>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Message } from '@arco-design/web-vue'
import type { DataMigrationJob, MigrationReport, MongoPreflight, MongoTableResult } from '@/api/migration'
import { formatEstimatedTransfer, mongoMigrationSummary } from '@/utils/migrationReport'
import { copyText } from '@/utils/clipboard'
import MigrationOriginalError from './MigrationOriginalError.vue'
import MigrationWarningsTable from './MigrationWarningsTable.vue'

const props = defineProps<{ result?: MongoPreflight; report?: MigrationReport; job?: DataMigrationJob | null }>()
const summary = computed(() => mongoMigrationSummary(props.result, props.report, props.job))
const statusColor: Record<MongoTableResult['status'], string> = {
  ready: 'green', blocked: 'red', running: 'blue', done: 'green', failed: 'red', cancelled: 'gray',
}
async function copyError(value: string) {
  try {
    await copyText(value)
    Message.success('报错已复制')
  } catch {
    Message.error('复制失败')
  }
}
</script>

<style scoped>
.mongo-panel { min-width: 0; padding: 18px; margin-top: 16px; background: var(--color-bg-2); border: 1px solid var(--color-border-2); border-radius: 10px; overflow-wrap: anywhere; }
header { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
.transfer { margin-left: auto; color: var(--color-text-2); }
.transfer strong { margin-left: 6px; color: var(--color-text-1); font-variant-numeric: tabular-nums; }
h3 { margin: 0; }
p { margin: 8px 0 12px; line-height: 1.6; }
.settings, .temporary { color: var(--color-text-2); font-size: 13px; }
.mismatch { color: rgb(var(--danger-6)); }
ul { max-height: 180px; overflow: auto; margin: 4px 0 0; padding-left: 18px; }
.arco-alert { margin-bottom: 12px; }
</style>
