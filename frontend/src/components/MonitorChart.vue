<template>
  <div class="plot" :class="{ compact: lag }">
    <div class="scale left"><span>{{ label(leftMax) }}</span><span>{{ label(leftMax / 2) }}</span><span>0</span></div>
    <div class="area" @pointermove="inspect" @pointerleave="hover = undefined">
      <svg viewBox="0 0 1000 100" preserveAspectRatio="none" role="img" :aria-label="lag ? 'CDC 延迟趋势' : '迁移吞吐量趋势'">
        <path v-for="y in [4,28,52,76,100]" :key="y" :d="'M0 '+y+' H1000'" stroke="#243950" stroke-dasharray="3 4" vector-effect="non-scaling-stroke" />
        <path v-for="({ d, isolated },i) in primary" :key="'a'+i" :d="d" :stroke="lag ? '#a892ff' : '#29d8c5'" class="series" :class="{ isolated }" />
        <path v-for="({ d, isolated },i) in secondary" :key="'b'+i" :d="d" stroke="#639efc" class="series" :class="{ isolated }" />
      </svg>
      <div v-if="!primary.length" class="empty">{{ lag ? '所选时段暂无 CDC 延迟记录' : '所选时段暂无传输记录' }}</div>
      <div v-if="hovered" class="cursor" :style="{left: hovered.x+'%'}">
        <div class="hint" :class="{ flip: hovered.x > 55 }">
          {{ time(hovered.t, true) }}
          <strong>{{ label(hovered.value) }} {{ lag ? '秒' : 'MB/s' }}</strong>
          <strong v-if="hovered.rows != null">{{ label(hovered.rows) }} 行/秒</strong>
        </div>
      </div>
      <div class="times">
        <span v-for="n in (lag ? 3 : 5)" :key="n">{{ time(trends.from + (trends.to - trends.from) * (n - 1) / (lag ? 2 : 4)) }}</span>
      </div>
    </div>
    <div v-if="!lag" class="scale right"><span>{{ label(rightMax) }}</span><span>{{ label(rightMax / 2) }}</span><span>0</span></div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { Trends } from '@/api/dashboard'
import { chartPaths, chartSeries } from '@/utils/dashboard'

const props = defineProps<{ trends: Trends; lag?: boolean }>()
const hover = ref<number>()
const left = computed(() => chartSeries(props.trends, props.lag ? 'lag_seconds' : 'bytes'))
const right = computed(() => props.lag ? [] : chartSeries(props.trends, 'rows'))
function ceiling(values: ReturnType<typeof chartSeries>) {
  const highest = Math.max(...values.map(p => p.value ?? 0), 0)
  if (!highest) return 1
  const magnitude = 10 ** Math.floor(Math.log10(highest))
  return Math.ceil(highest / magnitude) * magnitude
}
const leftMax = computed(() => ceiling(left.value))
const rightMax = computed(() => ceiling(right.value))
const primary = computed(() => chartPaths(left.value, props.trends, leftMax.value))
const secondary = computed(() => chartPaths(right.value, props.trends, rightMax.value))
function time(unix: number, full = false) {
  const date = new Date(unix * 1000)
  const showSeconds = full || props.trends.to - props.trends.from <= 5 * 60
  const stamp = date.toLocaleTimeString('zh-CN', {
    hourCycle: 'h23', hour: '2-digit', minute: '2-digit', second: showSeconds ? '2-digit' : undefined,
  })
  const day = (date.getMonth() + 1) + '/' + date.getDate()
  if (full) return day + ' ' + stamp
  return props.trends.step > 60 ? day : stamp
}
function label(n: number) {
  if (n >= 1000000) return +(n / 1000000).toFixed(1) + 'M'
  if (n >= 1000) return +(n / 1000).toFixed(1) + 'k'
  return +n.toPrecision(3)
}
const hovered = computed(() => {
  const i = hover.value
  if (i == null) return
  const p = left.value[i]
  if (p?.value == null) return
  const x = Math.max(0, 100 * (p.t - props.trends.from) / (props.trends.to - props.trends.from))
  return { t: p.t, value: p.value, x, rows: right.value[i]?.value }
})
watch(() => props.trends, () => { hover.value = undefined })
function inspect(e: PointerEvent) {
  const rect = (e.currentTarget as HTMLElement).getBoundingClientRect()
  const { from, to } = props.trends
  const t = from + (to - from) * (e.clientX - rect.left) / rect.width
  let closest = 16 * (to - from) / rect.width
  hover.value = undefined
  left.value.forEach((p, index) => {
    const distance = Math.abs(p.t - t)
    if (p.value !== null && distance <= closest) { hover.value = index; closest = distance }
  })
}
</script>

<style scoped>
.plot { display:flex; gap:10px; padding:5px 0 23px; flex:1; min-height:48px; font-size:11px; color:#8da5bc; font-variant-numeric:tabular-nums }
.scale { display:flex; flex-direction:column; justify-content:space-between; align-items:end; min-width:30px; line-height:1 }
.right { align-items:start }
.area { flex:1; position:relative; min-width:0; container-type:inline-size }
svg { width:100%; height:100%; position:absolute; overflow:visible }
.series { vector-effect:non-scaling-stroke; stroke-width:2.2; fill:none; stroke-linecap:round; stroke-linejoin:round }
.isolated { stroke-width:6 }
.empty { position:absolute; top:46%; left:50%; transform:translate(-50%,-50%); white-space:nowrap; padding:4px 10px; font-size:12px; background:#101f31 }
.cursor { position:absolute; inset-block:0; width:1px; background:#8aaccb8c; pointer-events:none; z-index:1 }
.hint { position:absolute; top:0; left:8px; padding:6px 10px; border:1px solid #354d65; border-radius:6px; background:#071321; white-space:nowrap; line-height:1.65; box-shadow:0 6px 16px #030b1d77 }
.hint.flip { left:auto; right:8px }
.hint strong { display:block; color:#e5f8ff }
.times { position:absolute; top:calc(100% + 8px); width:100%; display:flex; justify-content:space-between }
@container (max-width:285px) {
  .plot:not(.compact) .times span:nth-child(even) { display:none }
}
.compact .scale { min-width:22px }
</style>
