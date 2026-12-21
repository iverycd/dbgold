<template>
  <div class="char-length-scale">
    <div class="fields">
      <label>
        字段长度放大倍数
        <a-input
          v-model="multiplier"
          :disabled="conflict || busy"
          :error="invalid"
          :input-attrs="{ inputmode: 'decimal', 'aria-label': '字段长度放大倍数' }"
          style="width: 92px"
        >
          <template #suffix>倍</template>
        </a-input>
      </label>
      <a-checkbox v-model="scaleFixedChar" :disabled="conflict || busy || invalid || Number(multiplier) === 1">
        同时放大定长 CHAR
      </a-checkbox>
    </div>
    <div v-if="conflict">已启用按字符计长或使用 NVARCHAR2，长度放大已停用。取消勾选这两项后可设置倍数。</div>
    <div v-else-if="invalid" role="alert">请输入 1～10 的倍数，最多一位小数。</div>
    <template v-else>
      <div>1～10 倍，最多一位小数。建表长度向上取整，1 倍保持原样。</div>
      <div v-if="Number(multiplier) === 1">例如设置为 4 倍时，<code>varchar(5) → varchar(20)</code>。</div>
      <div v-else aria-live="polite">
        示例 <code>varchar(5) → varchar({{ exampleLength(5) }})</code>
        <span v-if="scaleFixedChar">，<code>char(2) → char({{ exampleLength(2) }})</code>，定长列可能补更多空格。</span>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
const multiplier = defineModel<string>('multiplier', { required: true })
const scaleFixedChar = defineModel<boolean>('scaleFixedChar', { required: true })
defineProps<{ conflict: boolean; invalid: boolean; busy?: boolean }>()

function exampleLength(length: number) {
  return Math.ceil(length * Math.round(Number(multiplier.value) * 10) / 10)
}
</script>

<style scoped>
.char-length-scale { display: grid; gap: 4px; margin: 4px 0 12px; font-size: 12px; color: var(--color-text-3); line-height: 1.5; }
.fields, label { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 16px; }
label { column-gap: 8px; font-size: 14px; color: var(--color-text-1); }
code { color: var(--color-text-2); }
[role="alert"] { color: rgb(var(--danger-6)); }
</style>
