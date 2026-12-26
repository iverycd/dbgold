import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'

const source = readFileSync(new URL('../src/utils/incrementalJob.ts', import.meta.url), 'utf8')
const context = { exports: {} }
vm.runInNewContext(ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText, context)
const { resumable, legacyIncrementalSchema, completable, cutoverContentNeedsAcknowledgment } = context.exports

test('old incremental jobs cannot resume without a current source schema', () => {
  const job = { dst_db_type: 'dameng', status: 'paused_restart', locator_strategy_version: 1 }
  for (const version of [undefined, 0, 2]) {
    assert.equal(legacyIncrementalSchema({ ...job, source_schema_version: version }), true)
    assert.equal(resumable({ ...job, source_schema_version: version }), false)
  }
  assert.equal(resumable({ ...job, source_schema_version: 1 }), true)
  assert.equal(resumable({ ...job, dst_db_type: 'postgres', source_schema_version: 0 }), false)
  assert.equal(resumable({ ...job, dst_db_type: 'postgres', source_schema_version: 1 }), true)
  for (const status of ['aborted', 'stopped', 'paused_ddl', 'running']) {
    assert.equal(resumable({ ...job, status, source_schema_version: 1 }), false)
  }
})

test('cutover requires current content results and passing hard checks', () => {
  const job = { status: 'ready_with_warnings', validation_state: 'passed' }
  assert.equal(completable(job), false)
  assert.equal(completable({ ...job, content_validation_state: 'running' }), false)
  assert.equal(completable({ ...job, content_validation_state: 'passed' }), true)
  const issue = { ...job, content_validation_state: 'needs_acknowledgment' }
  assert.equal(completable(issue), true)
  assert.equal(cutoverContentNeedsAcknowledgment(issue), true)
  assert.equal(completable({ ...issue, validation_state: 'mismatch' }), false)
  assert.equal(completable({ ...issue, status: 'cutover_blocked' }), false)
})

test('stale probe, reconnection and interrupted history never imply zero lag', () => {
  const { syncProgress, confirmCutoverText } = context.exports
  const now = Date.parse('2026-11-14T10:00:00Z')
  const running = { status: 'running', caught_up: true, last_probe_at: new Date(now).toISOString() }
  assert.equal(syncProgress(running, now), '已追平')
  assert.equal(syncProgress(running, now + 16000), '同步进度未知')
  assert.equal(syncProgress({ ...running, status: 'reconnecting' }, now), '正在重连')
  assert.equal(syncProgress({ ...running, phase: 'checking_history' }, now), '核验历史日志')
  assert.equal(resumable({ status: 'failed', source_schema_version: 1, locator_strategy_version: 1, bootstrap_state: 'history_failed' }), false)
  assert.match(confirmCutoverText({ cutover_scope: 'tables' }), /有效表及关联写入/)
  assert.match(confirmCutoverText({}), /源 MySQL 实例/)
})

test('incremental detail distinguishes absent coordinates and unreadable dependency lists', () => {
  const { positionText, cutoverDependencyText } = context.exports
  assert.equal(positionText('', 0, 'source:1-2'), 'GTID source:1-2')
  assert.equal(positionText('bin.1', 4, ''), 'bin.1:4')
  assert.equal(positionText('', 0, ''), '—')
  assert.equal(cutoverDependencyText('["other.parent","sales.orders"]'), 'other.parent、sales.orders')
  for (const raw of ['null', '[]']) assert.equal(cutoverDependencyText(raw), '无')
  assert.equal(cutoverDependencyText(), '未记录')
  for (const raw of ['bad', '[123]', '{}']) assert.match(cutoverDependencyText(raw), /重新核对/)
})
