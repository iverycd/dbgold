<template>
  <dialog ref="panel" class="failure-detail" :class="{ 'inline-detail': inline }" :open="inline"
    :aria-label="entry.category + ' · ' + entry.name" @cancel.prevent="emit('close')" @keydown.esc.prevent="emit('close')"
    @click.self="!inline && emit('close')">
    <div class="detail-frame">
      <header>
        <div>
          <div class="eyebrow">{{ entry.category }} · 失败详情</div>
          <h3>{{ item.nameLabel }}{{ entry.name }}</h3>
        </div>
        <a-button size="small" @click="emit('close')">{{ inline ? '返回列表' : '关闭' }}</a-button>
      </header>
      <div class="detail-body" tabindex="0">
        <div class="context">
          <template v-if="entry.kind === 'indexes'">
            <span v-if="item.source_name">源索引名称：{{ item.source_name }}</span>
            <span v-if="item.target_name">{{ item.targetNameLabel }}{{ item.target_name }}</span>
            <span v-if="item.targetTableLabel">目标表：{{ item.targetTableLabel }}</span>
          </template>
          <span v-if="item.table">所属表：{{ item.table }}</span>
          <span>失败阶段：{{ entry.stageLabel }}</span>
          <span v-if="item.copyProgress">{{ item.copyProgress }}</span>
        </div>
        <MigrationOriginalError :error="item.error" :driver-error="item.driver_error" @copy="copyReportText($event, '报错')" />
        <template v-if="item.ddl?.trim()">
          <div class="ddl-header">
            <strong>目标 DDL</strong>
            <a-button size="mini" type="text" @click="copyDDL(item.ddl)">复制 DDL</a-button>
          </div>
          <pre tabindex="0">{{ item.ddl }}</pre>
        </template>
        <p v-else-if="item.showTargetDDL" class="context">目标 DDL：{{ item.emptyDDLMessage }}</p>
        <template v-if="item.source_ddl?.trim()">
          <template v-if="item.sourceIndexDDL">
            <div class="ddl-header">
              <strong>源端失败索引定义（仅供参考，需适配目标库）</strong>
              <a-button size="mini" type="text" @click="copyDDL(item.sourceIndexDDL)">复制源端索引定义</a-button>
            </div>
            <pre tabindex="0">{{ item.sourceIndexDDL }}</pre>
          </template>
          <component :is="item.sourceIndexDDL ? 'details' : 'div'">
            <summary v-if="item.sourceIndexDDL">查看完整源端表定义</summary>
            <div class="ddl-header">
              <strong>{{ item.sourceDDLLabel || '源端定义' }}</strong>
              <a-button size="mini" type="text" @click="copyDDL(item.source_ddl)">{{ item.sourceDDLCopyLabel || '复制源端定义' }}</a-button>
            </div>
            <pre tabindex="0">{{ item.source_ddl }}</pre>
          </component>
        </template>
        <template v-if="item.suggestion || item.suggested_ddl || item.column_renames?.length">
          <div class="ddl-header">
            <strong>{{ item.suggested_ddl || item.column_renames?.length ? (item.suggestedDDLLabel || '建议 DDL（手动创建）') : '处理建议' }}</strong>
            <a-button v-if="item.suggested_ddl?.trim()" size="mini" type="text" @click="copyDDL(item.suggested_ddl)">复制建议 DDL</a-button>
          </div>
          <a-alert v-if="item.suggestion" type="warning">{{ item.suggestion }}</a-alert>
          <ul v-if="item.column_renames?.length" class="column-renames">
            <li v-for="(rename, index) in item.column_renames" :key="index">
              <code>{{ rename.source }}</code> → <code>{{ rename.target }}</code>
            </li>
          </ul>
          <pre v-if="item.suggested_ddl?.trim()" tabindex="0">{{ item.suggested_ddl }}</pre>
        </template>
        <div v-if="feedback" role="status" class="copy-status">{{ feedback }}</div>
      </div>
      <footer v-if="repairable">
        <a-button type="primary" size="small" @click="emit('repair')">去修复</a-button>
      </footer>
    </div>
  </dialog>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import type { FailureRecord } from '@/utils/migrationFailureGroups'
import { copyText } from '@/utils/clipboard'
import MigrationOriginalError from './MigrationOriginalError.vue'

const props = defineProps<{ entry: FailureRecord; inline: boolean; repairable: boolean }>()
const emit = defineEmits<{ close: []; repair: [] }>()
const panel = ref<HTMLDialogElement>()
const item = computed(() => props.entry.item)
const feedback = ref('')
let timer: ReturnType<typeof setTimeout>

onMounted(() => {
  if (props.inline) panel.value?.scrollIntoView({ block: 'nearest' })
  else panel.value?.showModal()
  panel.value?.querySelector('button')?.focus({ preventScroll: true })
})
onUnmounted(() => clearTimeout(timer))

async function copyReportText(value: string, label: string) {
  try {
    await copyText(value)
    feedback.value = label + '已复制'
  } catch {
    feedback.value = '复制失败，请手动选择文本'
  }
  clearTimeout(timer)
  timer = setTimeout(() => { feedback.value = '' }, 2000)
}

function copyDDL(ddl: string) { return copyReportText(ddl, 'DDL') }
</script>

<style scoped>
.failure-detail {
  position: fixed;
  inset: 0 0 0 auto;
  width: min(680px, 92vw);
  height: 100%;
  max-height: none;
  max-width: 100%;
  margin: 0;
  border: 0;
  padding: 0;
  color: var(--color-text-1);
  background: var(--color-bg-2);
  box-shadow: -4px 0 20px rgb(15 23 42 / 10%);
  font-size: 14px;
  line-height: 1.6;
  overflow-wrap: anywhere;
}
.failure-detail::backdrop { background: rgb(15 23 42 / 36%); }
.inline-detail {
  position: absolute;
  inset: 0;
  width: 100%;
  scroll-margin-block: 12px 104px;
  box-shadow: none;
  border: 1px solid var(--color-border-2);
  border-radius: 8px;
  box-sizing: border-box;
}
.detail-frame { display: flex; height: 100%; flex-direction: column; }
header, footer, .ddl-header { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
header { padding: 16px 20px; border-bottom: 1px solid var(--color-border-2); }
header > div { min-width: 0; }
h3 { margin: 2px 0 0; font-size: 17px; line-height: 1.4; max-height: 4.2em; overflow: auto; }
.eyebrow { color: var(--color-text-3); font-size: 12px; }
footer { justify-content: flex-end; border-top: 1px solid var(--color-border-2); padding: 10px 20px; }
.detail-body { padding: 16px 20px; flex: 1; overflow: auto; overscroll-behavior: contain; }
.inline-detail :is(header, footer, .detail-body) { padding: 10px 12px; }
.context { display: grid; gap: 3px; color: var(--color-text-2); font-size: 13px; }
.column-renames { padding-left: 20px; }
.ddl-header { flex-wrap: wrap; margin: 16px 0 6px; font-size: 13px; }
details { margin: 12px 0; }
summary { cursor: pointer; color: var(--color-text-2); }
pre {
  padding: 12px 14px;
  margin: 6px 0 0;
  border-radius: 6px;
  background: #17212b;
  color: #e0ebf5;
  font: 12px/1.7 var(--font-mono, monospace);
  overflow: auto;
  white-space: pre-wrap;
  tab-size: 2;
}
.detail-body :deep(.original-error-text) { max-height: none; }
.copy-status { position: sticky; bottom: 0; width: fit-content; margin: 0 auto; background: var(--color-text-1); color: var(--color-bg-1); padding: 4px 10px; border-radius: 5px; }
</style>
