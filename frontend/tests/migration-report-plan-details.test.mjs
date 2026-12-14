import assert from 'node:assert/strict'
import test from 'node:test'
import { migrationReportPlanUtils } from './helpers/migration-report.mjs'

const { reportPlanDetails } = migrationReportPlanUtils

test('HTML keeps preflight diagnostics and renamed targets without materializing healthy definitions', () => {
  const object = { kind: 'check', table: 'Orders', name: 'positive' }
  const objects = Array.from({ length: 10000 }, (_, i) => ({
    object: { kind: 'table', name: 't' + i }, target: 't' + i,
    get statements() { throw new Error('successful object SQL should not be read') },
  }))
  objects.push({ object, target: 'positive_2', statements: [{ SQL: 'ALTER TABLE Orders\n  ADD CHECK (price > 0)' }] })
  const [preflight] = reportPlanDetails({
    preflight: { issues: [{ reason: 'old plan' }] },
    pg_oracle_preflight: {
      ready: false, can_start: true, objects, excluded: [{ kind: 'view', name: 'ignored' }],
      issues: [{ severity: 'error', object, reason: '检查约束重名', definition: '原始 CHECK', suggestion: '修改名称' }],
    },
  })
  const text = JSON.stringify(preflight)
  assert.equal(preflight.id, 'preflight')
  assert.equal(preflight.tone, 'orange')
  assert.match(preflight.summary, /部分可执行/)
  assert.ok(text.length < 1024)
  assert.doesNotMatch(text, /old plan|t9999/)
  for (const value of ['Orders.positive → positive_2', '原始 CHECK', '检查约束重名', '修改名称', 'ALTER TABLE Orders', 'ignored']) assert.ok(text.includes(value))
})

test('partition evidence preserves zeroes, baseline, ordinal mappings, errors and unpaired leaves', () => {
  const tables = [
    { status: 'succeeded', source_table: 'T', target_table: 't', append_baseline: 7, committed_rows: 0,
      source_rows: { 'SRC.p': 0 }, target_rows: { 1: 7 }, baseline: { 1: 7 },
      plan: { mapping: [{ source_schema: 'SRC', source_name: 'p', target_name: 'dst_part', target_ordinal: 1 }], statements: [{ SQL: 'normal partition DDL' }] } },
    { status: 'incomplete', source_table: 'T2', target_table: 't2', error: '统计超时', source_rows: { unmapped: 71 },
      source: { source_ddl: 'SOURCE DEFINITION' }, plan: { statements: [{ SQL: 'CREATE TABLE t2' }] } },
  ]
  const plan = { tables, ready: true }
  for (const report of [
    { preflight: { partition_preflight: plan } },
    { partition_migration: plan, cross_preflight: { partition_preflight: plan } },
  ]) {
    const sections = reportPlanDetails(report, '分区核验')
    assert.equal(sections.filter(section => section.id === 'partitions').length, 1)
    const section = sections.find(value => value.id === 'partitions')
    assert.equal(section.title, '分区核验')
    const text = JSON.stringify(section)
    for (const value of ['已提交 0 行', '追加前 7 行', '源分区 SRC.p：0 行', 'SRC.p → dst_part · 原生序号 1', '目标原有 1：7 行', '目标分区 1：7 行',
      '统计超时', 'SOURCE DEFINITION', 'CREATE TABLE t2', 'unmapped：71 行']) assert.ok(text.includes(value), value)
    assert.doesNotMatch(text, /normal partition DDL/)
  }
})

test('ordinary tables in the partition plan keep append evidence compact and omit empty records', () => {
  const tables = Array.from({ length: 2525 }, (_, i) => ({
    source_table: 'T' + i, target_table: 't' + i, status: 'ordinary', append_baseline: i, committed_rows: i + 1,
  }))
  const [section] = reportPlanDetails({ partition_migration: { tables } }, '预检')
  assert.equal(section.items.length, 1)
  assert.equal(section.items[0].lines.length, 2525)
  assert.equal(section.items[0].lines.at(-1), 'T2524 → t2524 · 追加前 2524 行 · 已提交 2525 行')
  assert.equal(reportPlanDetails({ partition_migration: { tables: [{ source_table: 'T', target_table: 'T', status: 'ordinary' }] } }).length, 0)
})

test('Dameng retains conflicting and failed SQL plus verification evidence, omitting healthy bodies', () => {
  const healthy = { id: 'healthy', status: 'succeeded', name: 'ordinary', units: [{ sql: 'unneeded DDL' }] }
  const enabled = { id: 'enabled', kind: 'constraint', status: 'ENABLED', name: 'ordinary_pk', units: [{ sql: 'unneeded DDL' }] }
  const failed = { id: 'invalid', status: 'failed', name: 'bad_view', units: [{ sql: 'CREATE VIEW bad_view' }] }
  const suspect = { id: 'suspect', status: 'succeeded', name: 'suspect_view', units: [{ sql: 'CREATE VIEW suspect_view' }] }
  const native_schema = {
    inventory: [healthy, enabled, failed, suspect],
    preflight: { ready: false, conflicts: [failed], issues: [{ severity: 'error', object_id: 'invalid', reason: '同名阻止' }] },
    verification: [{ object_id: 'suspect', severity: 'error', reason: '目标缺少依赖' }],
  }
  const [section] = reportPlanDetails({ native_schema })
  assert.equal(section.id, 'native')
  assert.equal(section.tone, 'red')
  const text = JSON.stringify(section)
  for (const message of ['同名阻止', 'CREATE VIEW bad_view', '目标缺少依赖', 'CREATE VIEW suspect_view']) assert.ok(text.includes(message))
  assert.doesNotMatch(text, /unneeded DDL/)
})

test('legacy preflight refusals remain visible even when individual issues were not saved', () => {
  const sections = reportPlanDetails({
    preflight: { can_start: false }, partition_migration: { ready: false }, native_schema: { preflight: { ready: false } },
  }, '分区核验')
  assert.deepEqual(Array.from(sections, section => section.id), ['preflight', 'partitions', 'native'])
  for (const section of sections) {
    assert.equal(section.tone, 'red')
    assert.match(section.summary, /预检未通过/)
  }
})

test('compatibility sections and auto increment conversion only keep anomalies', () => {
  const ok = { name: 'created', status: 'created', ddl: 'omit healthy SQL' }
  const conversion = { trigger: 'ordinary_trigger', conversion_status: 'converted', calibration_status: 'succeeded' }
  const report = {
    compatibility_functions: { total: 1, created: 1, reused: 0, failed: 0, success: 1, items: [ok] },
    trigger_adaptation: { mode: 'mysql_auto_increment', items: [conversion] },
    native_schema: { inventory: [], verification: [] },
  }
  assert.equal(reportPlanDetails(report).length, 0)
  report.compatibility_functions.items.push({ name: 'proc', status: 'failed', kind: 'procedure', ddl: 'CREATE PROCEDURE proc',
    driver_error: { code: '111', message: '驱动错误' }, stage: 'execute', source_ddl: 'source proc', suggestion: '修复建议', suggested_ddl: 'new proc' })
  report.compatibility_functions.extensions = [{ name: 'extension', status: 'rolled_back', sql: 'CREATE EXTENSION extension' }]
  report.trigger_adaptation.items.push({ ...conversion, trigger: 'bad_trigger', calibration_status: 'failed', error: '校准异常' })
  report.trigger_adaptation.items.push({ ...conversion, trigger: 'shared_trigger', shared_sequence: true })
  const text = JSON.stringify(reportPlanDetails(report))
  for (const value of ['CREATE PROCEDURE proc', '驱动错误', '111', 'DDL 执行失败', 'source proc', '修复建议', 'new proc',
    '已回滚', 'CREATE EXTENSION extension', 'bad_trigger', '校准异常', 'shared_trigger', '共享序列']) assert.ok(text.includes(value), value)
  assert.doesNotMatch(text, /omit healthy SQL|ordinary_trigger/)
})
