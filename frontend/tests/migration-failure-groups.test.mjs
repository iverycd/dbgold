import assert from 'node:assert/strict'
import test from 'node:test'
import { failureGroupUtils, migrationReportUtils } from './helpers/migration-report.mjs'

const { groupFailures } = failureGroupUtils
const { reportCategories, originalFailureDetails } = migrationReportUtils
const details = report => originalFailureDetails(reportCategories(report))
const failed = items => ({ total: items.length, success: 0, failed: items.length, items })
const names = records => Array.from(records, record => record.name)
function entry(name, error, extra = {}, category = '表') {
  return { key: category + ':' + name, name, category, stageLabel: 'DDL 执行失败',
    item: { name, error, ddl: 'CREATE TABLE "' + name + '" (id INT)', stage: 'execute', ...extra } }
}

test('a full report of repeated failures groups by cause while preserving every original record', () => {
  const counts = { tables: 139, primaryKeys: 139, indexes: 453, constraints: 5, sequences: 106, comments: 1985 }
  const error = 'pq: ud_recyclebin does not support DROP CASCADE'
  const driver = { message: error.slice(4), sql_state: '0A000', hint: 'disable ud_recyclebin to skip.' }
  const report = {}
  for (const [kind, count] of Object.entries(counts)) {
    report[kind] = failed(Array.from({ length: count }, (_, i) => ({
      name: kind + '_' + i, stage: 'execute', error, driver_error: driver, ddl: 'DDL ' + i,
    })))
  }
  const source = details(report)
  const { groups, records } = groupFailures(source)
  assert.equal(records.length, 2827)
  assert.deepEqual(Array.from(groups, group => group.entries.length), [1985, 453, 139, 139, 106, 5])
  assert.equal(new Set(groups.flatMap(group => group.entries)).size, 2827)
  for (const [i, record] of records.entries()) assert.equal(record, source[i])
  assert.equal(groups[0].entries.at(-1).item.ddl, 'DDL 1984')
  assert.equal(groupFailures(source, '不支持 DROP CASCADE', '表').records.length, 139)
  assert.equal(groupFailures(source, 'does not support', '表').records.length, 139)
  assert.equal(groupFailures(source, '  RECYCLEBIN ', '索引').records.length, 453)
  assert.deepEqual(names(groupFailures(source, 'COMMENTS_1984').records), ['comments_1984'])
  assert.equal(groupFailures(source, '0a000', '表').records.length, 139)
  assert.equal(groupFailures(source, 'disable ud', '表').records.length, 139)
})

test('distinct failures at all page boundaries remain independent even after a long identical prefix', () => {
  const prefix = 'long detail '.repeat(50)
  for (const count of [0, 5, 6, 350, 2827]) {
    const source = Array.from({ length: count }, (_, i) => entry('view_' + i, prefix + i, {}, '视图'))
    const { groups, records } = groupFailures(source)
    assert.equal(groups.length, count)
    assert.equal(new Set(groups.map(group => group.key)).size, count)
    assert.deepEqual(names(groups.flatMap(group => group.entries)), names(source))
    assert.deepEqual(names(records), names(source))
  }
})

test('only verified object names in known messages are omitted from a group identity', () => {
  const entries = Array.from({ length: 100 }, (_, i) => {
    const name = '订单_' + i
    const message = 'relation "' + name + '" already exists'
    const row = entry(name, 'pq: ' + message, { driver_error: { sql_state: '42P07', message } })
    Object.freeze(row.item.driver_error)
    Object.freeze(row.item)
    return Object.freeze(row)
  })
  const { groups } = groupFailures(Object.freeze(entries))
  assert.equal(groups.length, 1)
  assert.equal(groups[0].reason, '目标表已存在')
  assert.equal(groupFailures(entries, '目标表已存在').records.length, 100)
  assert.equal(groups[0].entries[99], entries[99])
  assert.equal(entries[99].item.error, 'pq: relation "订单_99" already exists')
  assert.equal(entries[99].item.driver_error.message, 'relation "订单_99" already exists')

  for (const [category, message] of [
    ['表', x => "Table '" + x + "' already exists"],
    ['索引', x => "Duplicate key name '" + x + "'"],
    ['视图', x => 'relation "' + x + '" already exists'],
    ['表', x => '目标表 ' + x + ' 已存在，未启用覆盖重建'],
    ['数据迁移', x => '表 ' + x + ' 第 3 页写入失败: bad date'],
  ]) {
    const rows = ['A', 'B'].map(name => entry(name, message(name), {}, category))
    assert.equal(groupFailures(rows).groups.length, 1, message('A'))
    const wrong = rows.map(row => ({ ...row, item: { ...row.item, name: '' } }))
    assert.equal(groupFailures(wrong).groups.length, 2, 'a display name alone cannot prove identity')
  }
})

test('renamed objects match their target and not an owning table, dependency, constraint, or arbitrary text', () => {
  const rows = ['A', 'B'].map(name => entry(name, "Error 1050 (42S01): Table 'dst_" + name + "' already exists", {
    source_name: name, target_name: 'dst_' + name,
    driver_error: { message: "Table 'dst_" + name + "' already exists", code: '1050', sql_state: '42S01' },
  }))
  assert.equal(groupFailures(rows).groups.length, 1)
  const wrongTarget = rows.map(row => ({ ...row, item: { ...row.item, target_name: 'other' } }))
  assert.equal(groupFailures(wrongTarget).groups.length, 2)
  for (const message of [
    x => 'relation "dependency_' + x + '" already exists',
    x => 'duplicate key value violates unique constraint "' + x + '"',
    x => 'column "' + x + '" does not exist',
    x => 'relation "' + x + '" already exists in a note',
    x => '目标表 ' + x + ' 不存在或缺少列 ' + x,
  ]) {
    assert.equal(groupFailures(['A', 'B'].map(name => entry(name, message(name)))).groups.length, 2, message('A'))
  }
  const indexes = ['A', 'B'].map(name => entry('ix_' + name, 'relation "' + name + '" already exists', {
    table: name, target_table: name, target_schema: 'warehouse',
  }, '索引'))
  assert.equal(groupFailures(indexes).groups.length, 2)
  assert.equal(groupFailures(indexes, 'warehouse').records.length, 2)
})

test('category, stage, failure page, outer context and full driver diagnostics distinguish groups', () => {
  const msg = 'write rejected'
  const driver = { message: 'bad data', sql_state: '22003' }
  const baseline = entry('first', msg, { driver_error: driver })
  const variations = [
    { ...baseline, category: '索引' }, { ...baseline, stageLabel: '行数不一致' }, { ...baseline, kind: 'native:table' },
    ...[{ stage: 'task' }, { object_kind: 'trigger' }, { failed_page: 3 }, { error: 'read failed' },
      ...['message', 'detail', 'code', 'column', 'context', 'hint', 'sql_state'].map(field => (
        { driver_error: { ...driver, [field]: 'different' } }
      )),
    ].map(extra => entry('second', msg, { driver_error: driver, ...extra })),
  ]
  const rows = [baseline, ...variations]
  assert.equal(groupFailures(rows).groups.length, rows.length)
  assert.equal(groupFailures(rows, 'BAD DATA').records.length, rows.length - 1)
})

test('old reports retain missing counts and keys, and success records never enter failure groups', () => {
  const rows = details({
    tables: { total: 3, failed: 3, success: 0, items: [] },
    views: { total: 3, failed: 2, success: 1, items: [
      { name: 'success', ddl: 'SELECT 1' },
      { name: 'failure', driver_error: { message: 'syntax error' } },
    ] },
  })
  const { records, groups, missing } = groupFailures(rows)
  assert.deepEqual(names(records), ['failure'])
  assert.equal(groups[0].reason, 'syntax error')
  assert.deepEqual(Array.from(missing, row => [row.key, row.missing]), [['tables:missing', 3], ['views:missing', 1]])
  const result = groupFailures(rows, 'something', '表')
  assert.equal(result.records.length, 0)
  assert.equal(result.missing[0], missing[0])
  assert.equal(result.missing.length, 1)
})
