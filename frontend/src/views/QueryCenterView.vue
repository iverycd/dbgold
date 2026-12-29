<template>
  <div v-if="!loginExpired" ref="workbenchRef" class="query-center" :class="{ 'sidebar-open': sidebarOpen }">
    <aside id="query-object-panel" class="object-panel" aria-label="对象浏览器" tabindex="-1">
      <div class="panel-heading">
        <strong class="panel-title">对象浏览器</strong>
        <a-button aria-label="刷新对象" title="刷新对象" size="mini" :loading="metadataState === 'loading'" @click="refreshBrowser">
          <template #icon><icon-refresh /></template>
        </a-button>
      </div>
      <div class="connection-controls">
        <a-select v-model="envFilter" placeholder="全部环境" allow-clear size="small">
          <a-option v-for="env in environments" :key="env" :value="env">{{ env }}</a-option>
        </a-select>
        <a-select :model-value="activeConnection?.id" placeholder="选择数据库连接" allow-search size="small"
          :disabled="run.closing" @change="changeConnection">
          <a-option v-for="conn in filteredConnections" :key="conn.id" :value="conn.id">{{ conn.name }} · {{ getDbTypeLabel(conn.db_type) }}</a-option>
        </a-select>
        <a-select v-if="capability?.catalog_mode === 'list'" :model-value="tab.catalog || undefined" placeholder="选择数据库"
          allow-search size="small" :disabled="run.closing || metadataState === 'loading'" @change="changeCatalog">
          <a-option v-for="name in catalogs" :key="name" :value="name">{{ name }}</a-option>
        </a-select>
        <div v-else-if="capability?.catalog_mode === 'manual'" class="catalog-input">
          <a-input v-model="manualCatalog" aria-label="数据库名" placeholder="输入数据库名" size="small" @press-enter="changeCatalog(manualCatalog)" />
          <a-button size="mini" :disabled="manualCatalog.trim() === tab.catalog || run.closing" @click="changeCatalog(manualCatalog)">切换</a-button>
        </div>
        <a-select v-if="capability && capability.namespace_mode !== 'database'" :model-value="tab.namespace || undefined"
          placeholder="选择 Schema" allow-search size="small" :disabled="run.closing || metadataState !== 'ready'" @change="changeNamespace">
          <a-option v-for="name in namespaces" :key="name" :value="name">{{ name }}</a-option>
        </a-select>
        <a-input v-model="searchText" size="small" allow-clear placeholder="搜索对象或字段" aria-label="搜索对象或字段">
          <template #prefix><icon-search /></template>
        </a-input>
        <small v-if="capability?.namespace_mode === 'qualify'">SQL Server 的 Schema 仅用于浏览和补全，请使用限定名执行 SQL。</small>
      </div>
      <div ref="objectTree" class="object-tree">
        <a-alert v-if="startupError || metadataError" type="error">{{ startupError || metadataError }}</a-alert>
        <a-spin v-if="booting || metadataState === 'loading' || loadingObjects" />
        <a-empty v-else-if="!activeConnection" description="请选择可用于查询的连接" />
        <a-empty v-else-if="!objectGroups.length && !metadataError" description="没有匹配的数据库对象" />
        <div v-for="group in objectGroups" :key="group.type" class="object-group">
          <button type="button" class="group-title" :disabled="!group.count" :aria-expanded="group.isOpen" @click="toggleGroup(group.type, $event)">
            <icon-right class="group-arrow" aria-hidden="true" />
            <component :is="groupIcons[group.type] ?? 'icon-folder'" class="group-icon" aria-hidden="true" />
            <span>{{ group.label }}</span>
            <span class="group-count">{{ group.count }}</span>
          </button>
          <div v-if="group.isOpen" class="group-items">
            <div v-for="obj in group.items" :key="queryObjectKey(obj)" class="object-entry">
              <div class="object-line">
                <button class="object-row" :title="objectLabel(obj)" @click="hasColumns(obj) && toggleObject(obj)"
                  :aria-expanded="hasColumns(obj) ? expanded.has(queryObjectKey(obj)) : undefined" @dblclick="insertObject(obj)">
                  <icon-down v-if="hasColumns(obj) && expanded.has(queryObjectKey(obj))" /><icon-right v-else-if="hasColumns(obj)" />
                  <span>{{ objectLabel(obj) }}</span>
                </button>
                <button class="object-definition" :aria-label="'查看 ' + objectLabel(obj) + ' 的定义'" title="查看定义" @click="showDefinition(obj)"><icon-code /></button>
                <button class="object-definition" :aria-label="'插入 ' + objectLabel(obj)" title="插入限定名" @click="insertObject(obj)"><icon-plus /></button>
              </div>
              <small v-if="obj.matched_columns?.length" class="matches">{{ obj.matched_columns.join(' · ') }}</small>
              <div v-if="expanded.has(queryObjectKey(obj))" class="column-list">
                <a-spin v-if="loadingColumns.has(queryObjectKey(obj))" :size="14" />
                <button v-for="column in columns[queryObjectKey(obj)]" :key="column.name" class="column-row"
                  :title="'插入字段 ' + column.name" @dblclick="insertName(column.name)" @keydown.enter.prevent="insertName(column.name)">
                  <span class="column-name">{{ column.name }}</span>
                  <span v-if="column.primary_key" class="pk-icon" title="主键">PK</span>
                  <span class="column-type" :title="column.data_type">{{ column.data_type }}</span>
                </button>
              </div>
            </div>
            <button v-if="group.items.length < group.count" ref="groupEnds" class="group-more" :data-type="group.type"
              type="button" @click="loadMore(group.type)">加载更多{{ group.label }}（{{ group.items.length }} / {{ group.count }}）</button>
          </div>
        </div>
      </div>
    </aside>
    <div class="object-panel-backdrop" aria-hidden="true" @click="toggleSidebar"></div>
    <section ref="workspaceRef" class="workspace" :style="{ '--query-editor-height': editorHeight }">
      <div id="query-editor-panel" class="editor-card">
        <div class="tab-strip" aria-label="查询标签">
          <div v-for="item in tabs" :key="item.id" class="query-tab" :class="{ active: item.id === tab.id }">
            <button class="tab-label" @click="activeId = item.id"><span class="status-mark" :class="{ dirty: item.sql.trim() }"></span>
              {{ item.title }}<icon-loading v-if="runs[item.id] && isRunning(runs[item.id])" />
            </button>
            <button class="tab-close plain" :aria-label="'关闭' + item.title" @click="askClose(item)"><icon-close /></button>
          </div>
          <button class="add-tab" title="新建查询" aria-label="新建查询" @click="newTab"><icon-plus /></button>
        </div>
        <div class="query-toolbar">
          <div class="connection-summary">
            <a-button aria-label="对象浏览器" :aria-expanded="sidebarOpen" aria-controls="query-object-panel" size="mini" @click="toggleSidebar"><icon-storage /></a-button>
            <span class="connection-name" :title="contextLabel">{{ contextLabel }}</span>
            <a-tag v-if="activeConnection?.env" :color="isProd ? 'red' : undefined" size="small">{{ activeConnection.env }}</a-tag>
          </div>
          <div class="query-actions">
            <a-button size="small" :disabled="!!startupError || booting" @click="historyVisible = true">
              <template #icon><icon-history /></template>执行历史
            </a-button>
            <a-button size="small" type="primary" class="execute-button" :disabled="!canExecute" title="Ctrl / ⌘ + Enter" @mousedown.prevent @click="executeCurrent">
              {{ hasSelection ? '执行选区' : '执行当前语句' }}
            </a-button>
            <a-button size="small" :disabled="!canExecute" @mousedown.prevent @click="executeScript">执行脚本</a-button>
            <a-button v-if="isRunning(run)" size="small" status="danger" :loading="run.cancelRequested" @click="requestCancel(run)">取消执行</a-button>
          </div>
        </div>
        <a-alert v-if="sessionOutdated" type="warning">连接配置已变更，请先关闭旧会话，再核对执行目标。</a-alert>
        <a-alert v-else-if="sessionTargetUncertain" type="warning">SQL 可能已更改当前会话的数据库或 Schema。上方显示建会话时的目标，重新打开时请核对。</a-alert>
        <a-alert v-else-if="targetCheck.state !== 'ready' && !booting" type="warning">
          {{ targetCheck.reason }}
          <a-button v-if="targetCheck.state === 'blocked' && !sidebarOpen" size="mini" @click="toggleSidebar">选择目标</a-button>
        </a-alert>
        <div class="editor-area">
          <SqlEditor :key="tab.id" ref="editor" v-model="tab.sql" execution-mode="session" show-copy :dialect="capability?.dialect ?? ''"
            :format-db-type="activeConnection?.db_type" :completion-schema="completionSchema" :default-schema="tab.namespace"
            @selection-change="hasSelection = $event" @execute="executeCurrent" />
        </div>
      </div>
      <div class="workspace-divider" role="separator" tabindex="0" aria-label="调整编辑器和结果区高度" aria-controls="query-editor-panel"
        aria-orientation="horizontal" :aria-valuemin="separatorMin" :aria-valuemax="separatorMax" :aria-valuenow="separatorValue"
        @pointerdown="resizeOnPointer" @keydown="resizeOnKey"></div>
      <div class="result-card">
        <div class="result-tabs">
          <a-tag v-if="run.submissionState === 'rejected'" color="red">本次提交失败</a-tag>
          <strong>{{ run.previousResult ? '上次执行结果' : '执行结果' }}</strong>
          <span v-if="run.report && !run.previousResult">{{ statusLabel(run.report.status) }}</span>
          <a-tag v-if="run.report?.transaction === 'active'" color="orange" size="small">事务进行中</a-tag>
          <a-tag v-if="run.report?.transaction === 'unknown'" color="red" size="small">事务状态未知</a-tag>
          <span class="result-source" v-if="run.session" title="建会话时的执行目标">{{ sessionLabel }}</span>
          <a-button v-if="run.session" size="mini" :loading="run.closing" @click="disconnect">关闭会话</a-button>
        </div>
        <div class="result-content">
          <a-alert v-if="run.error" type="error" closable @close="run.error = ''">{{ run.error }}</a-alert>
          <a-alert v-if="run.uncertainInput" type="warning">
            {{ run.lookupMessage }}
            <div v-if="!['replaced', 'unavailable'].includes(run.lookupState)" class="lookup-actions">
              <a-button size="small" :disabled="run.starting || run.closing" :loading="run.lookupState === 'checking'"
                @click="checkSubmission(run)">查询执行状态</a-button>
              <a-button v-if="run.lookupState === 'not_found'" size="small" :disabled="run.closing || sessionOutdated"
                @click="reviewRetry">核对并重试</a-button>
            </div>
          </a-alert>
          <a-alert v-if="run.statusError" type="warning">{{ run.statusError }}</a-alert>
          <a-alert v-if="run.report?.session_lost" type="warning">数据库会话已断开。请核实事务状态，再次执行将创建新会话。</a-alert>
          <div v-if="run.report?.steps?.length" class="steps" aria-label="执行步骤">
            <div v-for="(step, i) in run.report.steps" :key="i" class="step">
              <span>第 {{ i + 1 }} 步 · 行 {{ run.lineOffset + step.line }}<template v-if="step.end_line !== step.line">–{{ run.lineOffset + step.end_line }}</template></span>
              <strong>{{ step.statement_type?.toUpperCase() }}</strong><span>{{ statusLabel(step.status) }} · {{ step.duration_ms }} ms</span>
              <span v-if="step.error && !(interruption && selectedChoice?.stepIndex === i)" class="step-error">{{ step.error }}</span>
            </div>
          </div>
          <div v-if="resultChoices.length" class="result-choice">
            <a-select :model-value="run.resultId" size="small" aria-label="选择结果集" @change="chooseResult">
              <a-option v-for="choice in resultChoices" :key="choice.result.id" :value="choice.result.id">
                第 {{ choice.stepIndex + 1 }} 步 · {{ choice.result.kind === 'rows' ? '结果集' : '执行结果' }} {{ choice.resultIndex + 1 }}
              </a-option>
            </a-select>
            <span v-if="result?.kind === 'rows' && !interruption">{{ result.row_count }} 行 · {{ result.complete ? '已读取' : '读取中' }}</span>
          </div>
          <a-alert v-if="interruption" type="warning" class="result-interruption">
            <strong>{{ interruption.counts }}</strong><div><span>中断原因</span> {{ interruption.reason }}</div>
          </a-alert>
          <a-alert v-if="run.pageError" type="error">{{ run.pageError }} <a-button size="mini" @click="loadPage(run)">重试</a-button></a-alert>
          <QueryResultGrid v-if="result?.kind === 'rows' && (result.row_count > 0 || run.rows.length)" :key="tab.id + run.resultId + '-' + run.page"
            v-model:selected-rows="run.selectedRows" :columns="result.columns" :rows="run.rows" :offset="(run.page - 1) * run.pageSize"
            :disabled="run.starting || run.pageLoading || !!run.pageError || run.closing" @detail="detail = $event">
            <template #empty>
              <div class="result-empty"><a-spin v-if="run.pageLoading" /><span v-else-if="!run.pageError">本页暂无数据</span></div>
            </template>
            <div class="result-pagination">
              <a-pagination :current="run.page" :page-size="run.pageSize" :total="result.row_count" :page-size-options="[10,25,50,100]"
                show-page-size size="small" :disabled="run.starting || run.closing"
                @change="switchPage(run, $event)" @page-size-change="switchPage(run, 1, $event)" />
            </div>
          </QueryResultGrid>
          <div v-else-if="result?.kind === 'command'" class="command-result"><icon-check-circle-fill /><span>影响 {{ result.affected_rows }} 行</span></div>
          <div v-else-if="result?.kind === 'rows' && !run.pageError" class="result-empty">{{ interruption ? '没有可查看的行' : result.complete ? '此结果集没有数据' : '等待读取数据' }}</div>
          <div v-else-if="isRunning(run)" class="result-empty"><a-spin tip="正在执行 SQL…" /></div>
          <div v-else-if="!run.report && !run.error && !run.uncertainInput" class="result-empty"><icon-code-square />执行 SQL 后，结果会显示在这里</div>
        </div>
      </div>
    </section>
    <QueryHistoryDrawer v-model:visible="historyVisible" :connections="connections" @open="openHistory" />
    <QuerySubmissionReview v-if="review" :review="review" @cancel="review = undefined" @confirm="submitReview" />
    <a-modal :visible="Boolean(run.confirmation)" title="确认执行风险 SQL" :mask-closable="false" :footer="false" @cancel="cancelSQL">
      <template v-if="run.confirmation">
        <a-alert v-if="sessionOutdated" type="error">连接已变更，请取消本次确认并关闭旧会话。</a-alert>
        <a-alert v-else :type="run.confirmation.required.risk_level === 'dangerous' ? 'error' : 'warning'">{{ sessionLabel }} · {{ run.confirmation.required.statement_type }} · {{ run.sessionConnection?.env }}</a-alert>
        <p v-if="run.confirmation.required.first_line" class="confirm-context">
          原文行 {{ (run.confirmation.input.lineOffset ?? 0) + run.confirmation.required.first_line }}
          <template v-if="run.confirmation.required.end_line && run.confirmation.required.end_line !== run.confirmation.required.first_line">–{{ (run.confirmation.input.lineOffset ?? 0) + run.confirmation.required.end_line }}</template>
        </p>
        <pre class="confirm-sql">{{ run.confirmation.required.preview_sql ?? run.confirmation.input.sql }}</pre>
        <label v-if="run.confirmation.required.confirmation_mode === 'type_connection_name'" class="typed-confirm">请输入连接名称 {{ run.confirmation.required.connection_name }}
          <a-input v-model="confirmationText" placeholder="连接名称" />
        </label>
        <div class="modal-actions"><a-button @click="cancelSQL">取消</a-button><a-button status="danger" type="primary" :disabled="!canConfirm" @click="confirmSQL">确认执行</a-button></div>
      </template>
    </a-modal>
    <a-modal :visible="Boolean(detail)" :title="detail?.title" :footer="false" @cancel="detail = null">
      <pre v-if="detail?.text" class="query-detail-content">{{ detail.text }}</pre><a-empty v-else description="空字符串" />
      <div class="modal-actions"><a-button @click="detail = null">关闭</a-button><a-button @click="copyDetail">复制内容</a-button></div>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch, watchEffect, watchPostEffect } from 'vue'
import { onBeforeRouteLeave } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import SqlEditor from '@/components/SqlEditor.vue'
import QueryHistoryDrawer from '@/components/QueryHistoryDrawer.vue'
import QueryResultGrid from '@/components/QueryResultGrid.vue'
import QuerySubmissionReview, { type SubmissionReview } from '@/components/QuerySubmissionReview.vue'
import { listConnections, type Connection } from '@/api/connections'
import { listQueryCapabilities, type QueryCapability, type QueryHistoryEntry, type QueryObject } from '@/api/query'
import { getDbTypeLabel } from '@/utils/dbType'
import { copyText } from '@/utils/clipboard'
import { releaseQueryTab } from '@/utils/queryTab'
import { useAuthStore } from '@/stores/auth'
import { useQueryWorkspace } from '@/composables/useQueryWorkspace'
import { confirmQueryTarget, draftContext, hasColumns, invalidateQueryTarget, queryObjectKey, quoteQueryName, resetQueryTarget,
  restoreQueryTarget, useQueryBrowser, type QueryDraft } from '@/composables/useQueryBrowser'
import { abandonRun, checkSubmission, closeRun, confirmSubmission, dismissConfirmation, executeInput, interruptedResult,
  isRunning, loadPage, needsLeaveWarning, newQueryRun, queryError, requestCancel, resultsFor, retrySubmission,
  switchPage, switchResult, type EditorInput, type QueryRun } from '@/composables/useQueryExecution'

const { workbenchRef, workspaceRef, sidebarOpen, editorHeight, separatorValue, separatorMin, separatorMax,
  toggleSidebar, resizeOnPointer, resizeOnKey } = useQueryWorkspace()
const auth = useAuthStore()
const loginToken = auth.token ?? ''
const loginExpired = ref(false)
const previousTitle = document.title
const storageKey = computed(() => auth.user?.id ? 'dbgold-query-center-drafts-' + auth.user.id : undefined)
const connections = ref<Connection[]>([]), capabilities = ref<QueryCapability[]>([])
const booting = ref(false), startupError = ref('')
const historyVisible = ref(false), review = shallowRef<SubmissionReview>()
const envFilter = ref<string>(), manualCatalog = ref(''), confirmationText = ref('')
const detail = ref<{ title: string; text: string } | null>(null)
const editor = ref<InstanceType<typeof SqlEditor> | null>(null), hasSelection = ref(false)
let seq = 0, disposed = false, detailVersion = 0
const blankDraft = (): QueryDraft => ({ id: 'tab-' + ++seq, title: '查询 ' + seq, catalog: '', namespace: '', sql: '' })
const tabs = ref<QueryDraft[]>([blankDraft()])
const activeId = ref(tabs.value[0].id)
const runs = reactive<Record<string, QueryRun>>({ [activeId.value]: newQueryRun() })
const tab = computed(() => tabs.value.find(t => t.id === activeId.value) ?? tabs.value[0])
const run = computed(() => runs[tab.value.id])
const activeConnection = computed(() => connections.value.find(c => c.id === tab.value.connectionId))
const capability = computed(() => capabilities.value.find(c => c.db_type === activeConnection.value?.db_type))
const environments = computed(() => Array.from(new Set(connections.value.map(c => c.env).filter(Boolean))).sort())
const filteredConnections = computed(() => connections.value.filter(c => !envFilter.value || c.env === envFilter.value))
function labelFor(connection?: Connection) {
  return [connection?.name || '未选择连接', tab.value.catalog,
    tab.value.namespace === tab.value.catalog ? '' : tab.value.namespace].filter(Boolean).join(' / ')
}
const contextLabel = computed(() => labelFor(activeConnection.value))
const sessionLabel = computed(() => labelFor(run.value.sessionConnection))
const sessionOutdated = computed(() => !!run.value.session && (run.value.targetChanged ||
  run.value.sessionConnection?.target_token !== activeConnection.value?.target_token))
const sessionTargetUncertain = computed(() => run.value.report?.target_uncertain && !run.value.report.session_lost)
const isProd = computed(() => /生产|prod/i.test(activeConnection.value?.env ?? ''))
const { catalogs, namespaces, columns, expanded, loadingColumns, query: searchText, state: metadataState, loadingObjects, targetCheck,
  error: metadataError, groups: objectGroups, toggleGroup: toggleGroupState, loadMore, completionSchema, refresh, toggle: toggleObject, definition, invalidate } =
  useQueryBrowser(tab, activeConnection, capability, () => Boolean(run.value.session))
const groupIcons: Record<string, string> = {
  table: 'icon-storage', view: 'icon-eye', materialized_view: 'icon-layers', sequence: 'icon-ordered-list',
  trigger: 'icon-thunderbolt', function: 'icon-code', procedure: 'icon-code-square', index: 'icon-search', constraint: 'icon-safe',
}
const objectTree = ref<HTMLElement>()
const groupEnds = ref<HTMLButtonElement[]>([])
async function toggleGroup(type: string, event: MouseEvent) {
  const heading = event.currentTarget as HTMLElement
  toggleGroupState(type)
  // A collapsed sticky heading can otherwise jump far above the next open group.
  await nextTick()
  heading.scrollIntoView({ block: 'nearest' })
}

watchPostEffect(onCleanup => {
  if (!objectTree.value || !groupEnds.value.length || typeof IntersectionObserver === 'undefined') return
  const observer = new IntersectionObserver(entries => {
    for (const entry of entries) {
      const type = entry.target.getAttribute('data-type')
      if (type && entry.isIntersecting && entry.target.isConnected) loadMore(type)
    }
  }, { root: objectTree.value, rootMargin: '0px 0px 200px' })
  for (const button of groupEnds.value) observer.observe(button)
  onCleanup(() => observer.disconnect())
})
const canExecute = computed(() => !booting.value && !startupError.value && !review.value && !sessionOutdated.value &&
  targetCheck.value.state !== 'blocked' && capability.value && metadataState.value === 'ready' && !isRunning(run.value)
  && !run.value.closing && !run.value.confirmation && !run.value.uncertainInput && !!tab.value.sql.trim())
const resultChoices = computed(() => resultsFor(run.value))
const selectedChoice = computed(() => resultChoices.value.find(item => item.result.id === run.value.resultId))
const result = computed(() => selectedChoice.value?.result)
const interruption = computed(() => interruptedResult(result.value, selectedChoice.value?.step))
const canConfirm = computed(() => !sessionOutdated.value && (run.value.confirmation?.required.confirmation_mode !== 'type_connection_name' ||
  run.value.confirmation.required.connection_name === confirmationText.value))

function newTab() {
  const old = tab.value, draft = { ...blankDraft(), connectionId: old.connectionId, catalog: old.catalog, namespace: old.namespace }
  if (old.target) restoreQueryTarget(draft, old)
  addTab(draft)
}

function openHistory(entry: QueryHistoryEntry) {
  historyVisible.value = false
  envFilter.value = undefined
  const draft = blankDraft()
  draft.sql = entry.sql
  restoreQueryTarget(draft, entry)
  addTab(draft)
}

function addTab(draft: QueryDraft) {
  runs[draft.id] = newQueryRun()
  tabs.value.push(draft)
  activeId.value = draft.id
}

function ask(message: string): Promise<boolean> {
  return new Promise(resolve => {
    Modal.confirm({ title: '确认关闭数据库会话', content: message, okText: '继续', cancelText: '取消',
      onOk: () => resolve(true), onCancel: () => resolve(false), onClose: () => resolve(false) })
  })
}

function closeMessage(r: QueryRun) {
  if (r.uncertainInput || r.report?.transaction === 'unknown' || r.report?.status === 'unknown')
    return '执行或事务状态尚未核实。关闭会话后将无法继续核实，已提交的写入不会撤销。'
  if (isRunning(r)) return '将取消正在执行的 SQL，回滚未提交事务并清除本次结果。'
  return '将关闭会话，回滚未提交事务并清除本次结果。'
}

async function disconnect() {
  const r = run.value
  if (!r.closing && await ask(closeMessage(r)) && await closeRun(r) && run.value === r) await refresh()
}

async function askClose(draft: QueryDraft) {
  const r = runs[draft.id]
  if (r.closing) return
  const warn = r.session || needsLeaveWarning(r)
  if ((draft.sql.trim() || warn) && !await ask('关闭标签将清除草稿。' + (warn ? closeMessage(r) : ''))) return
  if (!runs[draft.id] || !await closeRun(r)) return
  const index = tabs.value.findIndex(t => t.id === draft.id)
  if (index < 0) return
  if (tabs.value.length === 1) newTab()
  tabs.value.splice(index, 1)
  if (activeId.value === draft.id) activeId.value = tabs.value[Math.max(0, index - 1)].id
  delete runs[draft.id]
}

async function changeContext(update: Partial<QueryDraft>, namespaceOnly = false) {
  const draft = tab.value, r = run.value
  if (r.closing) return
  if ((r.session || needsLeaveWarning(r)) && !await ask(closeMessage(r))) return
  if (draft !== tab.value || !await closeRun(r)) return
  if (draft !== tab.value) return
  resetQueryTarget(draft, update, activeConnection.value)
  Object.assign(draft, update)
  ++detailVersion
  detail.value = null
  await refresh(namespaceOnly)
}

function changeConnection(value: unknown) {
  if (typeof value === 'number' && value !== tab.value.connectionId) void changeContext({ connectionId: value, catalog: '', namespace: '' })
}
function changeCatalog(value: unknown) {
  if (typeof value === 'string' && value.trim() !== tab.value.catalog) void changeContext({ catalog: value.trim(), namespace: '' })
}
function changeNamespace(value: unknown) {
  if (typeof value === 'string' && value !== tab.value.namespace) void changeContext({ namespace: value }, true)
}
function refreshBrowser() {
  if (startupError.value || targetCheck.value.state === 'blocked') void boot()
  else void refresh()
}
function objectLabel(obj: QueryObject) {
  return (obj.parent ? obj.parent + ' · ' : '') + obj.name + (obj.signature ? ' ' + obj.signature : '')
}
function insertName(name: string) {
  editor.value?.insertIdentifier(quoteQueryName(name, capability.value?.dialect ?? ''))
}
function insertObject(obj: QueryObject) {
  const parts = [tab.value.namespace, obj.name].filter(Boolean)
  editor.value?.insertIdentifier(parts.map(name => quoteQueryName(name, capability.value?.dialect ?? '')).join('.'))
}
async function showDefinition(obj: QueryObject) {
  const version = ++detailVersion
  const data = await definition(obj)
  if (version === detailVersion && data) detail.value = { title: objectLabel(obj) + (data.format === 'catalog' ? ' · 目录属性' : ' · 定义'), text: data.definition }
}
function statusLabel(status: string) {
  const labels: Record<string, string> = { running: '执行中', success: '成功', failed: '失败', cancelled: '已取消', unknown: '执行状态未知' }
  return labels[status] ?? status
}
async function copyDetail() {
  if (!detail.value) return
  try { await copyText(detail.value.text); Message.success('已复制内容') }
  catch { Message.error('复制失败') }
}
function chooseResult(id: unknown) {
  if (typeof id === 'string') switchResult(run.value, id)
}
function submit(input?: EditorInput) {
  const connection = activeConnection.value
  if (!canExecute.value || !input?.sql.trim() || !connection) return
  const requestId = Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('')
  const request: SubmissionReview = { kind: 'target', tabId: tab.value.id, connection,
    context: draftContext(tab.value, connection), input: { ...input, request_id: requestId }, reason: targetCheck.value.reason }
  if (targetCheck.value.state === 'confirm' && !sessionTargetUncertain.value) review.value = request
  else sendRequest(request)
}
function executeCurrent() { submit(editor.value?.getQueryInput()) }
function executeScript() { submit({ mode: 'script', sql: tab.value.sql }) }
function reviewRetry() {
  const { uncertainInput: input, uncertainContext: context, sessionConnection: connection, lookupState } = run.value
  if (!input || !context || !connection || lookupState !== 'not_found' || sessionOutdated.value) return
  review.value = { kind: 'retry', tabId: tab.value.id, connection, context, input,
    reason: '尚未确认原请求是否到达。若请求未到达，重试将执行下方 SQL。编辑器中的后续修改不会提交。' }
}
function submitReview() {
  const pending = review.value
  review.value = undefined
  if (!pending || pending.tabId !== tab.value.id) return
  const { connection, context, input } = pending
  if (pending.kind === 'retry') {
    if (input === run.value.uncertainInput && !sessionOutdated.value)
      void handleSubmission(tab.value, run.value, retrySubmission(run.value))
    return
  }
  if (!canExecute.value || connection !== activeConnection.value || context.connection_id !== tab.value.connectionId ||
    context.target_token !== connection.target_token || context.catalog !== tab.value.catalog || context.namespace !== tab.value.namespace) {
    Message.warning('执行目标已变化，请重新核对')
    return
  }
  confirmQueryTarget(tab.value, connection)
  sendRequest(pending)
}
function sendRequest({ input, context, connection }: SubmissionReview) {
  confirmationText.value = ''
  const r = run.value
  if (!r.session || r.report?.session_lost) r.sessionConnection = connection
  void handleSubmission(tab.value, r, executeInput(r, context, input))
}
async function handleSubmission(draft: QueryDraft, r: QueryRun, request: Promise<void>) {
  await request
  if (!disposed && r.targetChanged && r === runs[draft.id]) {
    invalidateQueryTarget(draft)
    await boot()
  }
}
function cancelSQL() { dismissConfirmation(run.value); confirmationText.value = '' }
function confirmSQL() {
  if (!run.value.confirmation || !canConfirm.value) return
  void handleSubmission(tab.value, run.value, confirmSubmission(run.value, confirmationText.value))
  confirmationText.value = ''
}

function restoreDrafts() {
  if (!storageKey.value) return
  try {
    const saved = JSON.parse(sessionStorage.getItem(storageKey.value) ?? 'null')
    if (!Array.isArray(saved?.tabs)) return
    const restored: QueryDraft[] = []
    for (const item of saved.tabs) {
      if (!item || typeof item.sql !== 'string') continue
      const draft = blankDraft()
      draft.sql = item.sql
      if (typeof item.title === 'string') draft.title = item.title
      if (item.connectionId || item.target || item.sql.trim()) restoreQueryTarget(draft, item)
      runs[draft.id] = newQueryRun()
      restored.push(draft)
    }
    if (restored.length) { tabs.value = restored; activeId.value = restored[saved.activeIndex]?.id ?? restored[0].id }
  } catch { /* Storage may be unavailable in a private browser. */ }
}
let initialized = false
async function boot() {
  if (booting.value) return
  booting.value = true
  startupError.value = ''
  try {
    const [conns, caps] = await Promise.all([listConnections(), listQueryCapabilities()])
    if (!auth.user && auth.token) await auth.fetchMe()
    if (disposed) return
    capabilities.value = caps.data ?? []
    connections.value = (conns.data ?? []).filter(c => capabilities.value.some(cap => cap.db_type === c.db_type))
    if (!initialized) restoreDrafts()
    if (!tab.value.target && !tab.value.connectionId && !tab.value.sql.trim()) tab.value.connectionId = connections.value[0]?.id
    initialized = true
    await refresh()
  } catch (error) {
    if (!disposed) startupError.value = queryError(error, '加载连接与查询能力失败')
  } finally { booting.value = false }
}

watch(activeId, () => {
  review.value = undefined
  hasSelection.value = false
  confirmationText.value = ''
  ++detailVersion
  detail.value = null
  searchText.value = ''
  if (initialized) void refresh()
}, { flush: 'sync' })
watch(() => [tab.value.id, tab.value.catalog], () => { manualCatalog.value = tab.value.catalog }, { immediate: true })
watch(() => [run.value.session, run.value.execution], () => { detail.value = null })
// A step can switch databases while a different tab is active. A restored draft
// cannot assume that the initial target was still in use at the end of the session.
watchEffect(() => {
  for (const draft of tabs.value) {
    if (runs[draft.id]?.report?.target_uncertain && draft.target?.target_token) invalidateQueryTarget(draft)
  }
})
watch([tabs, activeId], () => {
  if (!initialized || !storageKey.value) return
  try { sessionStorage.setItem(storageKey.value, JSON.stringify({ tabs: tabs.value, activeIndex: tabs.value.findIndex(t => t.id === activeId.value) })) }
  catch { /* Draft storage is optional. */ }
}, { deep: true })

function depart() {
  Object.values(runs).forEach(r => abandonRun(r, loginToken))
}
function checkLogin(event?: Event) {
  if (disposed || (loginToken && auth.token === loginToken && localStorage.getItem('token') === loginToken)) return
  if (event?.type === 'dbgold:session-expired') event.preventDefault()
  // An account change in another tab bypasses the router leave guard.
  disposed = true
  loginExpired.value = true
  depart()
  releaseQueryTab()
  window.location.replace('/login')
}
watch(() => auth.token, () => checkLogin())
function beforeUnload(event: BeforeUnloadEvent) {
  if (Object.values(runs).some(needsLeaveWarning)) {
    event.preventDefault()
    event.returnValue = ''
  }
}
onBeforeRouteLeave(async () => {
  const all = Object.values(runs)
  if (!all.some(r => r.session || needsLeaveWarning(r))) return true
  if (all.some(r => r.uncertainInput || r.report?.transaction === 'unknown' || r.report?.status === 'unknown'))
    return ask('仍有未核实的提交或事务。离开将关闭全部会话，之后无法继续核实，已提交的写入不会撤销。')
  return ask('离开查询中心将关闭全部标签的数据库会话，取消执行并回滚未提交事务。')
})
onMounted(() => {
  document.title = '查询中心 · DBGold'
  window.addEventListener('dbgold:session-expired', checkLogin)
  window.addEventListener('storage', checkLogin)
  window.addEventListener('pageshow', checkLogin)
  window.addEventListener('focus', checkLogin)
  window.addEventListener('pagehide', depart)
  window.addEventListener('beforeunload', beforeUnload)
  checkLogin()
  if (!disposed) void boot()
})
onBeforeUnmount(() => {
  disposed = true
  document.title = previousTitle
  releaseQueryTab()
  invalidate()
  ++detailVersion
  window.removeEventListener('dbgold:session-expired', checkLogin)
  window.removeEventListener('storage', checkLogin)
  window.removeEventListener('pageshow', checkLogin)
  window.removeEventListener('focus', checkLogin)
  window.removeEventListener('pagehide', depart)
  window.removeEventListener('beforeunload', beforeUnload)
  depart()
})
</script>

<style scoped src="@/styles/query-workspace.css"></style>
<style scoped>
.object-panel,
.editor-card,
.result-card {
  background: var(--bg-surface);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  box-shadow: var(--shadow-sm);
  overflow: hidden;
}
.object-panel { display: flex; flex-direction: column; min-width: 0; }
.panel-heading { display: flex; justify-content: space-between; align-items: center; padding: 14px; border-bottom: 1px solid var(--border); }
.panel-title { font-size: 14px; font-weight: 600; }
.panel-subtitle { margin-top: 3px; color: var(--fg-muted); font-size: 11px; }
.connection-controls { display: grid; gap: 8px; padding: 12px; border-bottom: 1px solid var(--border); background: var(--bg-surface2); }
.object-tree { flex: 1; overflow: auto; padding: 0 8px 8px; scroll-padding-top: 40px; }
.object-tree > .arco-spin, .object-tree > .arco-empty { display: flex; justify-content: center; margin-top: 48px; }
.object-tree button { border: 0; border-radius: var(--radius-sm); background: transparent; color: var(--fg-secondary); cursor: pointer; }
.object-tree button:focus-visible { outline: 2px solid var(--accent-indigo); outline-offset: -2px; }
.object-group { padding-top: 3px; }
.object-group:first-child { padding-top: 8px; }
.object-group .group-title {
  position: sticky;
  top: 0;
  z-index: 1;
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  height: 36px;
  padding: 0 8px 0 6px;
  background: var(--bg-surface);
  font-size: 13px;
  font-weight: 500;
}
.group-title[aria-expanded="false"]:hover:not(:disabled) { background: var(--bg-surface2); color: var(--accent-indigo); }
.group-arrow { font-size: 12px; color: var(--fg-muted); transition: transform 150ms ease; }
.group-icon { font-size: 16px; color: var(--fg-muted); }
.group-count {
  margin-left: auto;
  min-width: 24px;
  padding: 0 7px;
  border-radius: 10px;
  background: var(--bg-muted);
  color: var(--fg-muted);
  font-size: 11px;
  line-height: 20px;
  font-variant-numeric: tabular-nums;
}
.group-title[aria-expanded="true"] {
  background: linear-gradient(var(--accent-indigo-dim), var(--accent-indigo-dim)), var(--bg-surface);
  color: var(--accent-indigo);
  font-weight: 600;
}
.group-title[aria-expanded="true"] .group-arrow { transform: rotate(90deg); }
.group-title[aria-expanded="true"] .group-count { color: inherit; background: var(--bg-surface); }
.group-title:is(:hover, [aria-expanded="true"]) :is(.group-arrow, .group-icon) { color: inherit; }
.group-title:disabled { color: var(--fg-muted); cursor: default; opacity: 0.7; }
.group-title:disabled .group-arrow { visibility: hidden; }
.group-items, .column-list { margin: 3px 0 3px 12px; padding-left: 5px; border-left: 1px solid var(--border); }
.object-line, .object-row, .column-row { display: flex; align-items: center; border-radius: var(--radius-sm); }
.object-line:hover, .object-line:focus-within, .column-row:hover { background: var(--bg-surface2); }
.object-row, .column-row { gap: 5px; padding: 0 6px; text-align: left; }
.object-row { flex: 1; min-width: 0; height: 30px; font-size: 12px; }
.object-row :deep(svg) { flex: none; color: var(--fg-muted); }
.object-row span, .column-name, .column-type { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.object-tree .object-definition { flex: none; display: grid; place-items: center; width: 24px; height: 24px; padding: 0; color: var(--fg-muted); opacity: 0.68; }
.object-line:is(:hover, :focus-within) .object-definition { opacity: 1; }
.object-definition:is(:hover, :focus-visible), .group-more:hover { background: var(--accent-indigo-dim); }
.object-tree button:is(.object-row, .object-definition, .column-row):is(:hover, :focus-visible) { color: var(--accent-indigo); }
.matches { display: block; padding: 0 6px 5px 23px; color: var(--fg-muted); font-size: 11px; overflow-wrap: anywhere; }
.column-row { width: 100%; min-height: 26px; font-size: 11px; }
.column-type { margin-left: auto; max-width: 50%; color: var(--fg-muted); font: 10px var(--font-mono); }
.pk-icon { flex: none; padding: 1px 3px; border-radius: 3px; background: #fef3c7; color: #92400e; font-size: 9px; font-weight: 600; }
.object-tree .group-more { width: 100%; padding: 6px 0; color: var(--accent-indigo); font-size: 12px; }
.editor-card, .result-card { display: flex; flex-direction: column; min-height: 0; }
.tab-strip { flex: 0 0 38px; display: flex; align-items: flex-end; padding: 0 8px; border-bottom: 1px solid var(--border); background: var(--bg-surface2); overflow-x: auto; }
.query-tab, .add-tab { height: 32px; border: 0; background: transparent; color: var(--fg-muted); cursor: pointer; }
.query-tab { display: flex; align-items: center; gap: 7px; min-width: 110px; max-width: 180px; padding: 0 10px; border-radius: 6px 6px 0 0; border: 1px solid transparent; font-size: 12px; }
.query-tab.active { background: #fff; color: var(--fg-primary); border-color: var(--border); border-bottom-color: #fff; font-weight: 500; }
.status-mark { width: 6px; height: 6px; border-radius: 50%; background: var(--border-strong); }
.status-mark.dirty { background: var(--accent); }
.tab-close { margin-left: auto; display: inline-flex; align-items: center; }
.add-tab { flex: 0 0 34px; }
.query-toolbar { flex-shrink: 0; min-height: 44px; display: flex; justify-content: space-between; align-items: center; gap: 10px; padding: 6px 10px; border-bottom: 1px solid var(--border); }
.connection-summary { display: flex; align-items: center; gap: 8px; min-width: 0; color: var(--fg-secondary); font-size: 12px; }
.connection-summary > .arco-tag, .toggle-objects { flex-shrink: 0; }
.connection-name, .namespace-path, .result-source { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.connection-name { font-weight: 600; }
.namespace-path { color: var(--fg-muted); }
.query-environment.arco-tag-red { color: #991b1b; background: #fee2e2; }
.query-actions { display: flex; align-items: center; gap: 10px; flex-shrink: 0; }
.shortcut { color: var(--fg-muted); font-size: 11px; white-space: nowrap; }
.execute-button.arco-btn-primary:not(:disabled) { background: #15803d !important; border-color: #15803d !important; box-shadow: none !important; }
.execute-button.arco-btn-primary:not(:disabled):hover { background: #166534 !important; border-color: #166534 !important; }
.execute-button.arco-btn-primary:disabled,
.confirm-execute-button.arco-btn-primary:disabled { background: var(--bg-muted) !important; border-color: var(--border) !important; color: var(--fg-muted) !important; box-shadow: none !important; }
.confirm-execute-button.arco-btn-primary:not(:disabled) { background: #b91c1c !important; border-color: #b91c1c !important; box-shadow: none !important; }
.confirm-execute-button.arco-btn-primary:not(:disabled):hover { background: #991b1b !important; border-color: #991b1b !important; }
.editor-area { flex: 1; min-height: 0; }
.result-tabs { flex-shrink: 0; min-height: 39px; display: flex; flex-wrap: wrap; align-items: center; column-gap: 12px; padding: 0 10px; border-bottom: 1px solid var(--border); }
.result-tab-buttons { display: flex; align-self: stretch; }
.result-tab-buttons > button { min-height: 39px; padding: 0 12px; border: 0; border-bottom: 2px solid transparent; background: transparent; color: var(--fg-muted); cursor: pointer; white-space: nowrap; }
.result-tab-buttons > button.active { color: var(--accent-indigo); border-bottom-color: var(--accent-indigo); font-weight: 600; }
.result-meta { flex: 1; min-width: min(100%, 245px); min-height: 30px; display: flex; align-items: center; justify-content: flex-end; gap: 8px; color: var(--fg-muted); font-size: 12px; }
.result-meta > :not(.result-source) { flex-shrink: 0; white-space: nowrap; }
.result-source { color: var(--fg-secondary); }
.result-content { flex: 1; min-height: 0; display: flex; flex-direction: column; overflow: auto; }
.lookup-actions { display: flex; gap: 8px; margin-top: 6px; }
.result-content > .arco-alert { flex: 0 0 auto; width: auto; max-height: 65%; overflow: auto; margin: 8px 10px; }
.result-empty { flex: 1; min-height: 0; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 8px; color: var(--fg-muted); }
.result-empty > svg { font-size: 28px; color: var(--fg-muted); }
.result-pagination { margin-left: auto; max-width: 100%; overflow-x: auto; }
.command-result { flex: 1; display: flex; align-items: center; justify-content: center; gap: 14px; color: #15803d; }
.command-result > svg { font-size: 34px; }
.command-result div { display: flex; flex-direction: column; gap: 4px; }
.command-result span { color: var(--fg-muted); font-size: 12px; }
.confirm-context { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; margin: 14px 0 8px; color: var(--fg-secondary); font-size: 12px; overflow-wrap: anywhere; }
.confirm-sql { max-height: 180px; overflow: auto; margin: 0; padding: 12px; border: 1px solid var(--border); border-radius: var(--radius-sm); background: #0F172A; color: #E2E8F0; font: 12px/1.6 var(--font-mono); white-space: pre-wrap; }
.typed-confirm { display: grid; gap: 7px; margin-top: 14px; color: var(--fg-secondary); font-size: 12px; }
.modal-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 18px; }
.query-detail-content { max-height: min(55vh, 480px); overflow: auto; margin: 0; padding: 12px; border: 1px solid var(--border); border-radius: var(--radius-sm); background: var(--bg-surface2); color: var(--fg-primary); font: 12px/1.6 var(--font-mono); white-space: pre-wrap; overflow-wrap: anywhere; }
@media (max-width: 1100px) {
  .shortcut { display: none; }
}
@media (max-width: 700px) {
  .connection-summary > .arco-tag:first-of-type { display: none; }
  .query-toolbar, .query-actions { flex-wrap: wrap; }
  .query-actions { max-width: 100%; gap: 6px; }
}

.tab-label, .plain { border: 0; padding: 0; background: transparent; color: inherit; cursor: pointer; }
.tab-label { display: inline-flex; align-items: center; gap: 6px; font: inherit; }
.catalog-input { display: flex; align-items: center; gap: 6px; }
.steps { flex: 0 1 auto; max-height: 32%; min-height: 32px; overflow: auto; padding: 4px 10px; border-bottom: 1px solid var(--border); }
.step { display: flex; flex-wrap: wrap; gap: 10px; padding: 3px 0; color: var(--fg-secondary); font-size: 12px; }
.step-error { white-space: pre-wrap; overflow-wrap: anywhere; color: #b91c1c; width: 100%; }
.result-choice { flex-shrink: 0; display: grid; grid-template-columns: minmax(0, 230px) max-content; align-items: center; justify-content: space-between; gap: 6px; padding: 4px 10px; color: var(--fg-muted); font-size: 12px; }
.connection-controls small { color: var(--fg-muted); }
</style>
