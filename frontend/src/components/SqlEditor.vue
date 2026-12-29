<template>
  <div class="sql-editor" :class="{ 'sql-editor-auto-height': autoHeight }">
    <div v-if="formatDbType || showCopy || clearable" class="sql-format-toolbar">
      <a-button v-if="formatDbType" type="text" size="mini" :title="formatHint"
        :disabled="formatDisabled || readOnly || !modelValue.trim()" @mousedown.prevent @click="formatSQL">
        <template #icon><icon-align-left aria-hidden="true" /></template>格式化 SQL
      </a-button>
      <SqlCopyButton v-if="showCopy" :text="modelValue" />
      <a-button v-if="clearable" type="text" size="mini" class="sql-clear" :disabled="formatDisabled || readOnly || !modelValue"
        @mousedown.prevent @click="clearSQL">
        <template #icon><icon-eraser aria-hidden="true" /></template>清空编辑器
      </a-button>
      <span v-if="clearable && justCleared" class="sql-cleared" role="status">
        已清空
        <a-button type="text" size="mini" :disabled="formatDisabled || readOnly" @mousedown.prevent @click="undoClear">撤销</a-button>
        <span>Ctrl / ⌘ + Z</span>
      </span>
      <span v-else-if="formatDbType" class="sql-format-hint">{{ formatHint }}</span>
    </div>
    <div ref="editorHost" class="sql-editor-host"></div>
  </div>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { basicSetup } from 'codemirror'
import { isolateHistory, undo } from '@codemirror/commands'
import { EditorState, Compartment, Prec } from '@codemirror/state'
import { EditorView, keymap } from '@codemirror/view'
import { sql, MSSQL, MySQL, PLSQL, PostgreSQL, StandardSQL, type SQLNamespace } from '@codemirror/lang-sql'
import { Message } from '@arco-design/web-vue'
import { createSQLFormatTransaction } from '@/utils/sqlFormatting'
import SqlCopyButton from './SqlCopyButton.vue'

const props = defineProps<{
  modelValue: string
  dialect: string
  completionSchema?: SQLNamespace
  defaultSchema?: string
  executionMode?: 'statement' | 'document' | 'session'
  formatDbType?: string
  formatDisabled?: boolean
  showCopy?: boolean
  clearable?: boolean
  autoHeight?: boolean
  readOnly?: boolean
}>()

const emit = defineEmits<{
  'update:modelValue': [value: string]
  'selection-change': [hasSelection: boolean]
  execute: [sql: string]
}>()

const editorHost = ref<HTMLElement | null>(null)
const formatHint = 'Ctrl / ⌘ + Shift + F · 选中时格式化选区，否则格式化全文'
const justCleared = ref(false)
const dialectCompartment = new Compartment()
const readOnlyCompartment = new Compartment()
const lineSeparatorCompartment = new Compartment()
let view: EditorView | null = null

function languageExtension() {
  const dialects: Record<string, typeof StandardSQL> = {
    mysql: MySQL, postgres: PostgreSQL, postgresql: PostgreSQL, gaussdb: PostgreSQL,
    sqlserver: MSSQL, tsql: MSSQL, mssql: MSSQL, oracle: PLSQL, plsql: PLSQL, dameng: PLSQL,
  }
  return sql({ dialect: dialects[props.dialect] ?? StandardSQL, schema: props.completionSchema, defaultSchema: props.defaultSchema })
}

function selectedSQL(state: EditorState): string {
  const { from, to } = state.selection.main
  return from === to ? '' : state.sliceDoc(from, to).trim()
}

function selectedOrCurrentSQL(state: EditorState): string {
  const selection = selectedSQL(state)
  if (selection) return selection
  const text = state.doc.toString()
  const cursor = state.selection.main.head
  let start = 0
  let previousStatement = ''
  let hasContent = false
  let quote = ''
  let lineComment = false
  let blockComment = false
  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i]
    const next = text[i + 1]
    if (lineComment) {
      if (ch === '\n') lineComment = false
      continue
    }
    if (blockComment) {
      if (ch === '*' && next === '/') {
        blockComment = false
        i += 1
      }
      continue
    }
    if (quote) {
      if (ch === quote && next === quote) {
        i += 1
      } else if (ch === quote && text[i - 1] !== '\\') {
        quote = ''
      }
      continue
    }
    if ((ch === '-' && next === '-') || ch === '#') {
      lineComment = true
      if (ch === '-') i += 1
      continue
    }
    if (ch === '/' && next === '*') {
      blockComment = true
      i += 1
      continue
    }
    if (ch === "'" || ch === '"' || ch === '`') {
      quote = ch
      hasContent = true
      continue
    }
    if (ch === ';') {
      const statement = hasContent ? text.slice(start, i + 1).trim() : ''
      if (i >= cursor) return statement
      if (statement) previousStatement = statement
      start = i + 1
      hasContent = false
    } else if (!hasContent && !/\s/.test(ch)) {
      hasContent = true
    }
  }
  return hasContent ? text.slice(start).trim() : previousStatement
}

function documentSeparator(value: string): string {
  // CodeMirror splits on this separator and uses it to serialize the document.
  // Using LF for mixed endings also preserves carriage returns in CRLF lines.
  return value.includes('\r\n') && !/(^|[^\r])\n|\r(?!\n)/.test(value) ? '\r\n' : '\n'
}
function getExecutableSQL(): string {
  if (props.executionMode === 'document') return view ? view.state.sliceDoc() : props.modelValue
  return view ? selectedOrCurrentSQL(view.state) : props.modelValue.trim()
}

function formatSQL(): void {
  if (!view || !props.formatDbType || props.formatDisabled || props.readOnly) return
  try {
    const transaction = createSQLFormatTransaction(view.state, props.formatDbType)
    if (transaction) view.dispatch(transaction)
    view.focus()
  } catch {
    Message.warning('格式化失败，请检查 SQL 或目标数据库语法')
  }
}

function clearSQL(): void {
  if (!view || !props.clearable || props.formatDisabled || props.readOnly || !view.state.doc.length) return
  view.dispatch({
    changes: { from: 0, to: view.state.doc.length },
    selection: { anchor: 0 },
    annotations: isolateHistory.of('full'),
    userEvent: 'delete.clear',
    scrollIntoView: true,
  })
  justCleared.value = true
  view.focus()
}

function undoClear(): void {
  if (!view || !justCleared.value || props.formatDisabled || props.readOnly) return
  undo(view)
  view.focus()
}

function getQueryInput() {
  const state = view?.state
  if (!state) return { mode: 'current' as const, sql: props.modelValue, cursor: 0 }
  const selected = selectedSQL(state)
  return selected
    ? { mode: 'selection' as const, sql: state.sliceDoc(state.selection.main.from, state.selection.main.to),
      lineOffset: state.doc.lineAt(state.selection.main.from).number - 1 }
    : { mode: 'current' as const, sql: state.sliceDoc(), cursor: state.selection.main.head }
}

function insertIdentifier(value: string) {
  if (!view || props.readOnly) return
  const transaction = view.state.replaceSelection(value)
  view.dispatch({ ...transaction, scrollIntoView: true, userEvent: 'input' })
  view.focus()
}

defineExpose({ getExecutableSQL, getQueryInput, insertIdentifier })

onMounted(() => {
  if (!editorHost.value) return
  const executeKeymap = keymap.of([{
    key: 'Mod-Enter',
    run: () => {
      emit('execute', props.executionMode === 'session' ? '' : getExecutableSQL())
      return true
    },
  }])
  view = new EditorView({
    parent: editorHost.value,
    state: EditorState.create({
      doc: props.modelValue,
      extensions: [
        basicSetup,
        lineSeparatorCompartment.of(props.executionMode === 'document' ? EditorState.lineSeparator.of(documentSeparator(props.modelValue)) : []),
        dialectCompartment.of(languageExtension()),
        readOnlyCompartment.of([EditorState.readOnly.of(!!props.readOnly), EditorView.editable.of(!props.readOnly)]),
        Prec.highest(keymap.of([{
          key: 'Mod-Shift-f',
          run: () => {
            if (!props.formatDbType) return false
            formatSQL()
            return true
          },
        }])),
        Prec.highest(executeKeymap),
        EditorView.updateListener.of((update) => {
          if (update.docChanged) {
            justCleared.value = false
            emit('update:modelValue', update.state.sliceDoc())
          }
          if (update.docChanged || update.selectionSet) {
            const hasSelection = Boolean(selectedSQL(update.state))
            if (hasSelection !== Boolean(selectedSQL(update.startState))) emit('selection-change', hasSelection)
          }
        }),
        EditorView.theme({
          '&': { height: '100%', fontSize: '13px' },
          '.cm-scroller': { fontFamily: 'var(--font-mono)', overflow: 'auto' },
          '.cm-gutters': { background: '#F8FAFC', borderRight: '1px solid #E2E8F0' },
          '&.cm-focused': { outline: 'none' },
        }),
      ],
    }),
  })
  emit('selection-change', Boolean(selectedSQL(view.state)))
})

watch(() => props.modelValue, (value) => {
  if (!view || value === view.state.sliceDoc()) return
  if (props.executionMode === 'document' && view.state.lineBreak !== documentSeparator(value)) {
    view.dispatch({ effects: lineSeparatorCompartment.reconfigure(EditorState.lineSeparator.of(documentSeparator(value))) })
  }
  view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: value } })
})

watch([() => props.dialect, () => props.completionSchema, () => props.defaultSchema], () => {
  view?.dispatch({ effects: dialectCompartment.reconfigure(languageExtension()) })
})
watch(() => props.readOnly, value => {
  view?.dispatch({ effects: readOnlyCompartment.reconfigure([EditorState.readOnly.of(!!value), EditorView.editable.of(!value)]) })
})

onBeforeUnmount(() => view?.destroy())
</script>

<style scoped>
.sql-editor {
  display: flex;
  flex-direction: column;
  min-width: 0;
  container-type: inline-size;
  height: 100%;
  min-height: 220px;
  background: #fff;
}
.sql-format-toolbar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 4px;
  padding: 5px 8px;
  border-bottom: 1px solid var(--border);
  background: var(--bg-surface2);
  font-size: 12px;
  color: var(--fg-muted);
}
.sql-format-toolbar > .arco-btn {
  flex-shrink: 0;
  border-radius: 5px;
  height: 28px;
  padding-inline: 8px;
}
.sql-format-toolbar > .arco-btn:not(:disabled) {
  color: var(--fg-secondary);
}
.sql-format-toolbar > .sql-clear:not(:disabled) {
  color: #b63b42;
}
.sql-format-toolbar > .sql-clear:not(:disabled):hover {
  background: #fcebec;
}
.sql-format-hint, .sql-cleared {
  margin-left: auto;
  padding-inline: 4px;
}
.sql-cleared {
  display: inline-flex;
  align-items: center;
}
@container (max-width: 680px) {
  .sql-format-hint { display: none; }
}
@container (max-width: 340px) {
  .sql-format-toolbar > .arco-btn { padding-inline: 4px; }
}
.sql-editor-host {
  flex: 1;
  min-height: 0;
  overflow: hidden;
}
.sql-editor :deep(.cm-editor) {
  height: 100%;
}
.sql-editor-auto-height {
  height: auto;
  min-height: 0;
}
.sql-editor-auto-height .sql-editor-host {
  flex: none;
}
.sql-editor-auto-height :deep(.cm-editor) {
  height: auto;
}
.sql-editor-auto-height :deep(.cm-scroller) {
  min-height: 64px;
  max-height: 240px;
  overflow: auto;
}
</style>
