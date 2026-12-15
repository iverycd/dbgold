<template>
  <section class="monitor" ref="board" :class="{ expanded }">
    <header class="board-header">
      <div class="brand"><span class="pulse"><icon-dashboard /></span>DBGold 数据迁移监控中心<small v-if="data" class="scope">{{ data.global ? '全局' : '本人' }}</small></div>
      <div class="board-actions">
        <span class="live" :class="{ stale: error }"><i />{{ error ? '更新中断' : data ? '每 5 秒更新' : '正在连接' }}</span>
        <time>{{ clock.toLocaleString('zh-CN', {hour12:false}) }}</time>
        <button aria-label="刷新监控" :disabled="loading" @click="refresh"><icon-refresh /></button>
        <button :aria-label="expanded ? '退出全屏' : '全屏展示'" @click="fullscreen"><icon-fullscreen-exit v-if="expanded" /><icon-fullscreen v-else /></button>
      </div>
    </header>
    <div v-if="error" role="alert" class="notice">{{ error }}<span v-if="data"> · 上次更新于 {{ atTime(data.at) }}</span></div>
    <div v-if="!data" class="pending">{{ error ? '等待重新连接' : '正在加载监控数据…' }}</div>
    <template v-else>
      <div class="board-numbers">
        <article v-for="k in kpis" :key="k.text" :style="{'--tint':k.color}">
          <div><span>{{ k.text }}</span><strong>{{ k.value }}</strong></div>
          <component :is="k.icon" />
        </article>
      </div>
      <div class="board-grid">
        <article class="surface speed">
          <div class="heading">
            <h2>迁移速度</h2>
            <button v-if="filterID" class="filter" aria-label="取消任务筛选" @click="selectTrend('')">{{ filterID.slice(0,8) }} <icon-close /></button>
            <div class="ranges" role="group" aria-label="统计时间范围">
              <button v-for="w in windows" :key="w.key" :aria-pressed="range === w.key" @click="range = w.key">{{ w.label }}</button>
            </div>
          </div>
          <div class="rates" title="按已确认提交的业务行和数据值估算，每 MB 为 1,000,000 字节。只读扫描不计入。">
            <span class="legend"><i class="teal"/>{{ latestBytes }} MB/s（估）</span>
            <span class="legend"><i class="blue"/>{{ latestRows }} 行/秒</span>
            <span v-if="filterID" class="total-rows">本任务 {{ trends?.task?.rows.toLocaleString() ?? '—' }} 行 · {{ scaledBytes(trends?.task?.bytes ?? null) }}（估）</span>
            <span v-else class="total-rows">累计 {{ data.has_metrics ? data.rows.toLocaleString() : '—' }} 行</span>
          </div>
          <MonitorChart v-if="trends" :trends="trends" />
          <div v-else class="empty">正在获取趋势</div>
        </article>
        <article class="surface overview">
          <div class="heading"><h2>今日任务状态</h2></div>
          <div class="distribution">
            <div class="ring" :style="{background: ring}"><span><b>{{ data.today }}</b>任务</span></div>
            <div class="distribution-labels">
              <div v-for="item in statuses" :key="item.key">
                <i :style="{background:item.color}"/>{{ item.label }}<b>{{ data.today_statuses[item.key] || 0 }}</b>
              </div>
            </div>
          </div>
        </article>
        <article class="surface products">
          <div class="heading"><h2>今日目标库分布</h2></div>
          <div v-if="targets.length" class="scroll stack">
            <div class="product" v-for="[name,n] in targets" :key="name">
              <span :title="getDbTypeLabel(name)">{{ getDbTypeLabel(name) }}</span>
              <span class="meter"><i :style="{width: n * 100 / targets[0][1] + '%'}" /></span><b>{{ n }}</b>
            </div>
          </div>
          <div v-else class="empty">今日暂无任务</div>
        </article>
        <article class="surface running">
          <div class="heading"><h2>正在运行 <em>{{ data.active.length }}</em></h2><small>点击任务查看详情</small></div>
          <div class="scroll">
            <table>
              <thead><tr><th>任务 / 迁移方向</th><th>阶段</th><th>当前 / 最近表</th><th>进度</th><th>已提交行数</th><th>累计量（估）</th><th>速度（估）</th><th title="仅在总行数已知时，按最近一分钟的有效速度估算">预计剩余</th><th>趋势</th></tr></thead>
              <tbody>
                <tr v-for="task in data.active" :key="task.job_id">
                  <td><router-link :to="taskPath(task)"><span class="type">{{ kindNames[task.kind] }}</span>{{ routeName(task) }} <small>#{{ task.job_id.slice(0,6) }}</small></router-link></td>
                  <td class="stage">{{ taskStatus(task,true) }}</td>
                  <td><span class="table-name" :title="task.current_table">{{ task.current_table || '—' }}</span></td>
                  <td><template v-if="progress(task)"><span>{{ progress(task)?.text }}</span><span class="meter"><i :style="{width: progress(task)?.percent + '%'}"/></span></template>
                    <template v-else-if="task.kind==='incremental' && task.lag_seconds != null">延迟 {{ task.lag_seconds }} 秒</template><template v-else>—</template></td>
                  <td>{{ task.rows?.toLocaleString() ?? '—' }}</td>
                  <td>{{ scaledBytes(task.bytes) }}</td>
                  <td :title="task.rows_per_sec != null ? task.rows_per_sec + ' 行/秒' : undefined">{{ task.bytes_per_sec == null ? '—' : scaledBytes(task.bytes_per_sec) + '/s' }}</td>
                  <td>{{ duration(task.remaining_seconds) }}</td>
                  <td><button v-if="task.kind==='data'||task.kind==='incremental'" class="trend-btn" :aria-pressed="filterID === task.job_id" aria-label="仅看此任务趋势" @click="selectTrend(task.job_id)"><icon-bar-chart /></button><template v-else>—</template></td>
                </tr>
              </tbody>
            </table>
          </div>
          <div v-if="!data.active.length" class="empty">当前没有运行中的任务</div>
        </article>
        <article class="surface cdc">
          <div class="heading"><h2>CDC 延迟{{ filterID ? " · 本任务" : "" }}</h2><small>最大值 · 秒</small></div>
          <MonitorChart v-if="trends" :trends="trends" lag />
        </article>
        <article class="surface alerts">
          <div class="heading"><h2>最近异常与待处理</h2><router-link to="/history">任务中心 <icon-right /></router-link></div>
          <div v-if="data.attention.length" class="scroll">
            <router-link v-for="task in data.attention" :key="task.job_id" :to="taskPath(task)" class="entry">
              <span class="type">{{ kindNames[task.kind] }}</span><span class="entry-text">{{ routeName(task) }}</span>
              <span class="warn">{{ taskStatus(task) }}</span><small>{{ atTime(task.created_at) }}</small>
            </router-link>
          </div>
          <div v-else class="empty">暂无异常或待处理任务</div>
        </article>
        <article class="surface batches">
          <div class="heading"><h2>批量迁移进度</h2><small>已结束 / 总任务</small></div>
          <div v-if="data.batches.length" class="scroll">
            <router-link v-for="b in data.batches" :key="b.batch_id" class="entry"
              :to="{path:'/history',query:{origin:'batch',q:b.batch_id}}">
              <span>#{{ b.batch_id.slice(0,8) }}</span>
              <span class="meter"><i :style="{width: 100 * b.done / Math.max(b.total,1) + '%'}"/></span>
              <span>{{ b.done }} / {{ b.total }}</span>
              <span :class="{warn:b.failed}">{{ b.failed ? b.failed + ' 失败' : b.status === 'cancelled' ? '已取消' : b.status === 'done' ? '已结束' : '进行中' }}</span>
            </router-link>
          </div>
          <div v-else class="empty">暂无批量迁移</div>
        </article>
        <article class="surface slow">
          <div class="heading">
            <h2>表复制 TOP 10</h2>
            <div class="ranges" role="group" aria-label="表复制排行">
              <button v-for="(label,key) in copyModes" :key="key" type="button"
                :aria-pressed="copyRank === key" @click="copyRank = key">{{ label }}</button>
            </div>
            <small>近 24 小时</small>
          </div>
          <div v-if="rankedCopies.length" :key="copyRank" class="scroll">
            <table aria-label="近 24 小时表复制 TOP 10">
              <thead>
                <tr>
                  <th>排名</th><th>表名</th>
                  <th :aria-sort="copyRank === 'largest' ? 'descending' : undefined"
                    title="按本次复制已确认提交的业务数据估算，不含磁盘存储开销">表大小（估）</th>
                  <th :aria-sort="copyRank === 'most_rows' ? 'descending' : undefined">已提交行数</th>
                  <th :aria-sort="copyRank === 'slow' ? 'descending' : undefined">复制耗时</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(t,i) in rankedCopies" :key="t.copy_id || i">
                  <td class="rank">{{ String(i+1).padStart(2,'0') }}</td>
                  <td>
                    <router-link :to="taskPath(t)" class="copy-name" :title="t.table + ' · #' + t.job_id">
                      <span class="entry-text">{{ t.table }}</span><small>#{{ t.job_id.slice(0,6) }}</small>
                    </router-link>
                  </td>
                  <td>{{ scaledBytes(t.bytes ?? null) }}</td>
                  <td>{{ t.rows?.toLocaleString('zh-CN') ?? '—' }}</td>
                  <td>{{ duration(t.duration_ms/1000) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div v-else class="empty">暂无{{ copyModes[copyRank] }}记录</div>
        </article>
      </div>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import MonitorChart from '@/components/MonitorChart.vue'
import { getDashboard, getTrends, type Dashboard, type TrendRange, type Trends } from '@/api/dashboard'
import { getDbTypeLabel } from '@/utils/dbType'
import { duration, kindNames, progress, routeName, scaledBytes, taskPath, taskStatus } from '@/utils/dashboard'

const board = ref<HTMLElement>()
const data = shallowRef<Dashboard>()
const trends = shallowRef<Trends>()
const clock = ref(new Date())
const error = ref('')
const expanded = ref(false)
const loading = ref(false)
const range = ref<TrendRange>('1h')
const copyModes = { slow: '复制耗时', largest: '表大小', most_rows: '表行数' }
const copyRank = ref<keyof typeof copyModes>('slow')
const rankedCopies = computed(() => data.value?.[copyRank.value] ?? [])
const route = useRoute()
const router = useRouter()
const filterID = computed(() => {
  const id = route.query.job_id
  return typeof id === 'string' && /^[a-f0-9-]{36}$/i.test(id) ? id : ''
})
function selectTrend(id: string) {
  void router.replace({ path: '/dashboard', query: id && filterID.value !== id ? {job_id:id} : {} })
}
const windows = [
  { key:'1m', label:'1 分钟' }, { key:'5m', label:'5 分钟' },
  { key:'1h', label:'1 小时' }, { key:'24h', label:'24 小时' },
  { key:'7d', label:'7 天' }, { key:'30d', label:'30 天' },
] as const
const statuses = [
  { key:'running', label:'运行中', color:'#639efc' },
  { key:'completed', label:'已完成', color:'#29d8c5' },
  { key:'attention', label:'需关注', color:'#f5ad62' },
  { key:'cancelled', label:'已取消', color:'#738aa4' },
]
const kpis = computed(() => [
  {text:'今日任务',value:data.value?.today,icon:'icon-list',color:'#6bb9ff'},
  {text:'运行中',value:data.value?.active.length,icon:'icon-sync',color:'#ab9bff'},
  {text:'今日已完成',value:data.value?.today_statuses.completed ?? 0,icon:'icon-check-circle',color:'#2dd9bb'},
  {text:'今日需关注',value:data.value?.today_statuses.attention ?? 0,icon:'icon-exclamation-circle',color:'#f5ad62'},
  {text:'累计传输量（估）',value:scaledBytes(data.value?.has_metrics ? data.value.bytes : null),icon:'icon-swap',color:'#54cef3'},
])
const targets = computed(() => Object.entries(data.value?.targets ?? {}).sort((a,b) => b[1]-a[1]))
const ring = computed(() => {
  if (!data.value?.today) return '#22364b'
  let percent = 0
  const stops = statuses.map(s => {
    const start = percent
    percent += (data.value!.today_statuses[s.key] || 0) * 100 / data.value!.today
    return `${s.color} ${start}% ${percent}%`
  })
  return 'conic-gradient(' + stops.join(',') + ')'
})
function atTime(date: string) { return new Date(date).toLocaleTimeString('zh-CN',{hour12:false}) }
function speed(metric: 'rows_per_sec' | 'bytes_per_sec', base: number) {
  const active = data.value?.active.filter(t => (!filterID.value || t.job_id === filterID.value) && t[metric] != null) || []
  if (!active.length) return '—'
  const n = active.reduce((sum,t)=>sum+(t[metric] || 0),0) / base
  return n > 0 && n < 0.01 ? '<0.01' : n.toLocaleString('zh-CN',{maximumFractionDigits:2})
}
const latestRows = computed(() => speed('rows_per_sec',1))
const latestBytes = computed(() => speed('bytes_per_sec',1000000))
let timer: number | undefined
let tick: number | undefined
let request: AbortController | undefined
function stop() {
  window.clearTimeout(timer)
  request?.abort()
  request = undefined
  loading.value = false
}
async function refresh() {
  if (document.hidden || loading.value) return
  window.clearTimeout(timer)
  const current = new AbortController()
  request = current
  loading.value = true
  try {
    const [snapshot, series] = await Promise.all([getDashboard(current.signal), getTrends(range.value, filterID.value, current.signal)])
    if (request !== current) return
    data.value = snapshot.data
    trends.value = series.data
    error.value = ''
  } catch {
    if (request === current) {
      current.abort()
      error.value = '监控数据暂时无法刷新，将自动重试'
    }
  } finally {
    if (request === current) {
      loading.value = false
      timer = window.setTimeout(refresh,5000)
    }
  }
}
watch([range,filterID], () => { stop(); trends.value = undefined; void refresh() })
function visibility() { if (document.hidden) stop(); else void refresh() }
function syncScreen() { expanded.value = document.fullscreenElement === board.value }
function key(e: KeyboardEvent) { if (e.key === 'Escape' && !document.fullscreenElement) expanded.value = false }
async function fullscreen() {
  if (document.fullscreenElement) { await document.exitFullscreen(); return }
  if (expanded.value) { expanded.value = false; return }
  try { await board.value!.requestFullscreen() } catch { expanded.value = true }
}
onMounted(() => {
  void refresh()
  tick = window.setInterval(() => { clock.value = new Date() },1000)
  document.addEventListener('visibilitychange',visibility)
  document.addEventListener('fullscreenchange',syncScreen)
  document.addEventListener('keydown',key)
})
onBeforeUnmount(() => {
  stop()
  window.clearInterval(tick)
  document.removeEventListener('visibilitychange',visibility)
  document.removeEventListener('fullscreenchange',syncScreen)
  document.removeEventListener('keydown',key)
})
</script>

<style scoped src="../styles/dashboard.css"></style>
