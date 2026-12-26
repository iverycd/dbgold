<template>
  <a-modal v-model:visible="visible" title="准备切换" width="min(560px, 94vw)" ok-text="已停写，开始核验"
    :ok-button-props="{ disabled: !confirmed || !scope || loading }" :mask-closable="false"
    :on-before-ok="submit" @cancel="invalidate">
    <a-radio-group v-model="mode" type="button" @change="refreshScope">
      <a-radio value="instance">实例级停写</a-radio>
      <a-radio value="tables">指定表级停写</a-radio>
    </a-radio-group>
    <p v-if="mode === 'tables'">无关业务可以继续写入。dbgold 通过 binlog 核验，不对业务表额外加锁。关联表仅参与核验，不加入迁移。</p>
    <p v-else>整个 MySQL 实例必须停止写入。无关表产生新事务也会阻止完成切换。</p>
    <a-spin v-if="loading" tip="正在读取目标检查点…" />
    <a-alert v-if="error" type="error">{{ error }}</a-alert>
    <dl v-if="scope" class="scope">
      <dt>有效表（{{ scope.effective_tables.length }}）</dt><dd>{{ scope.effective_tables.join('、') }}</dd>
      <dt>已排除</dt><dd>{{ scope.excluded_tables?.join('、') || '无' }}</dd>
      <template v-if="mode === 'tables'">
        <dt>关联表</dt><dd>{{ scope.dependencies?.join('、') || '无' }}</dd>
      </template>
    </dl>
    <a-alert type="warning">请业务方排空在途事务，并保持停写直至流量切换完成。源日志无法发现目标独立写入、绕过 binlog 的操作和最后取样后的写入。</a-alert>
    <a-checkbox v-model="confirmed" class="confirm" :disabled="!scope || loading">
      已停止{{ mode === 'instance' ? '整个源实例的写入' : '对有效表的直接和间接写入' }}，目标表也无业务写入
    </a-checkbox>
  </a-modal>
</template>
<script setup lang="ts">
import { ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { previewIncrementalCutover, prepareIncrementalCutover, type CutoverScope, type CutoverPreview } from '@/api/migration'

const emit = defineEmits<{ prepared: [] }>()
const visible = ref(false)
const mode = ref<CutoverScope>('instance')
const scope = ref<CutoverPreview>()
const error = ref('')
const loading = ref(false)
const confirmed = ref(false)
let jobID = ''
let version = 0

function invalidate() {
  version++
  scope.value = undefined
  confirmed.value = false
  error.value = ''
}
async function refreshScope() {
  invalidate()
  const current = version
  loading.value = true
  try {
    const { data } = await previewIncrementalCutover(jobID, mode.value)
    if (current === version) scope.value = data
  } catch (e: any) {
    if (current === version) error.value = e.response?.data?.error || '无法读取停写范围'
  } finally {
    if (current === version) loading.value = false
  }
}
function open(id: string) {
  jobID = id
  mode.value = 'instance'
  visible.value = true
  void refreshScope()
}
async function submit() {
  if (!scope.value || !confirmed.value || loading.value) return false
  const current = version
  loading.value = true
  try {
    await prepareIncrementalCutover(jobID, mode.value, scope.value.scope_hash)
    Message.success('已锁定切换边界，正在追赶和校验')
    emit('prepared')
    return true
  } catch (e: any) {
    if (current === version) {
      error.value = e.response?.data?.error || '准备切换失败，请刷新重试'
      confirmed.value = false
    }
    return false
  } finally {
    if (current === version) loading.value = false
  }
}
defineExpose({ open })
</script>
<style scoped>
p, .confirm { margin: 16px 0 4px; line-height: 1.6; }
.scope { max-height: 220px; overflow: auto; background: var(--color-fill-1); padding: 12px; }
dt { font-weight: 600; }
dd { margin: 4px 0 10px; overflow-wrap: anywhere; color: var(--color-text-2); }
</style>
