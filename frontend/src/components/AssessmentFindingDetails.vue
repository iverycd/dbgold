<template>
  <section class="finding-details" aria-label="整改详情">
    <article v-for="({ detail, template }, index) in entries" :key="index">
      <div class="row">
        <a-tag :color="state(detail).tag">{{ state(detail).name }}</a-tag>
        <strong>{{ detail.reason }}</strong>
        <code v-if="detail.rule_id">{{ detail.rule_id }}</code>
      </div>
      <div v-if="detail.source_type || detail.target_type" class="row definitions">
        <span>源列 <b>{{ detail.source_type || '未确认' }}</b></span>
        <span>目标列 <b>{{ detail.target_type || '未确认' }}</b></span>
        <span>依据列定义评估，未核实实际超限行数。</span>
      </div>
      <p v-if="detail.suggestion">{{ detail.suggestion }}</p>
      <details v-if="template">
        <summary>{{ getDbTypeLabel(target) }} 整改 SQL 模板</summary>
        <p>{{ template.guidance }}{{ template.note }}</p>
        <p>请替换所有双花括号占位符，核实能保留原有属性后自行审核、执行。本页只提供模板。</p>
        <pre tabindex="0">{{ template.sql }}</pre>
        <div class="row">
          <a-button size="small" @click="copy(template.sql, index)">复制 SQL 模板</a-button>
          <span v-if="feedback?.index === index" role="status">{{ feedback.message }}</span>
        </div>
      </details>
    </article>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import type { AssessmentDetail } from '@/api/assessment'
import { assessmentStates } from '@/utils/assessment'
import { assessmentTemplate } from '@/utils/assessmentTemplate'
import { copyText } from '@/utils/clipboard'
import { getDbTypeLabel } from '@/utils/dbType'

const props = defineProps<{ details: AssessmentDetail[]; target: string; version?: number }>()
const state = (detail: AssessmentDetail) => assessmentStates.find(s => s.key === detail.status)!
const entries = computed(() => props.details.map(detail => ({
  detail, template: assessmentTemplate(props.version, props.target, detail),
})))
const feedback = ref<{ index: number; message: string }>()
async function copy(sql: string, index: number) {
  try {
    await copyText(sql)
    feedback.value = { index, message: '模板已复制，请替换占位符后自行审核' }
  } catch {
    feedback.value = { index, message: '复制失败，请手动选择上方模板并复制' }
  }
}
</script>

<style scoped>
.finding-details { padding: 0 14px; background: var(--bg-surface2); }
article { padding: 14px 0; }
article + article { border-top: 1px solid var(--border); }
.row { display: flex; align-items: center; gap: 8px 14px; flex-wrap: wrap; }
code, .definitions { font-size: 12px; color: var(--fg-muted); }
.definitions, p, details { margin: 8px 0 0; }
.definitions b { color: var(--fg-primary); font-family: var(--font-mono); }
summary { width: fit-content; cursor: pointer; color: var(--color-link, #165dff); }
pre { white-space: pre-wrap; overflow-wrap: anywhere; user-select: text; margin: 10px 0; padding: 12px; border: 1px solid var(--border); border-radius: 6px; background: var(--bg-surface); }
</style>
