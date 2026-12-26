import assert from 'node:assert/strict'
import test from 'node:test'
import { migrationReportUtils } from './helpers/migration-report.mjs'

const { summarizeMigrationWarnings, formatReportWarnings, formatMongoMigrationReport } = migrationReportUtils
const gbase = { src_db_type: 'mysql', dst_db_type: 'gbase8a' }
const hashIndex = '普通 BTREE 索引改为 HASH 索引，不保留排序能力'

test('GBase groups preserve raw evidence and count warning records independently of skipped rows', () => {
  const issue = { severity: 'warning', object: { table: 'orders', name: 'ix with spaces' }, reason: '新的索引处理方式' }
  const report = {
    partition_migration: { source_type: 'mysql', target_type: 'gbase8a', issues: [issue, { ...issue, reason: '仅预检' }] },
    warnings: [
      { table: 'orders', column: '', reason: 'ix old ' + hashIndex, count: 1 },
      { table: 'orders', column: '', reason: 'ix with spaces 新的索引处理方式', source_ddl: 'CREATE TABLE orders (...)', count: 1 },
      { table: 'orders', reason: '整数值超出目标范围，已跳过 2 行，数据不完整。目标表已有自增列 id，后续写入前请核对下一编号，避免重用已跳过的 ID', count: 2 },
    ],
  }
  const original = structuredClone(report)
  const summary = summarizeMigrationWarnings(report)
  assert.equal(summary.tableCount, 1)
  assert.equal(summary.detailCount, 3)
  assert.deepEqual(Array.from(summary.groups, group => group.level), ['high', 'review', 'info'])
  const [high, review, info] = summary.groups
  assert.equal(high.items[0].count, 2)
  assert.equal(summary.levels[0].detailCount, 1)
  assert.equal(review.items[0].column, 'ix with spaces')
  assert.equal(review.items[0].reason, report.warnings[1].reason)
  assert.equal(review.items[0].source_ddl, report.warnings[1].source_ddl)
  assert.equal(info.items[0].column, 'ix old')
  assert.deepEqual(report, original)
})

test('GBase 8a reports group source constraint and index warnings for both schema sources', () => {
  for (const source of ['postgres', 'oracle']) {
    const summary = summarizeMigrationWarnings({
      partition_migration: {
        source_type: source, target_type: 'gbase8a',
        issues: [{ severity: 'warning', reason: hashIndex, object: { table: 'orders', name: 'idx id' } }],
      },
      warnings: [{ table: 'orders', reason: 'idx id ' + hashIndex }, { table: 'orders', reason: '目标库无法等价执行源表 CHECK 约束，未创建' }],
    })
    assert.equal(summary.groups.find(group => group.key === 'indexes').items[0].column, 'idx id')
    assert.equal(summary.groups.find(group => group.key === 'constraints').items.length, 1)
  }
})

test('only known ordinary index changes for the correct pair qualify as compatibility notices', () => {
  const warnings = [
    { table: 'A', reason: hashIndex, count: 1 },
    { table: 'B', reason: hashIndex, count: 1 },
    { table: 'A', reason: '索引 ix 的前缀列 c(5) 按整列创建，唯一性按完整键值判断', count: 1 },
    { table: 'A', reason: hashIndex + '，唯一性变化', count: 1 },
  ]
  for (const job of [undefined, { ...gbase, dst_db_type: 'oracle' }, { ...gbase, src_db_type: 'sqlserver' }]) {
    const summary = summarizeMigrationWarnings({ warnings }, job)
    assert.equal(summary.groups.length, 3)
    assert.equal(summary.groups[0].items.length, 2)
    assert.equal(summary.levels[1].detailCount, 4)
    assert.equal(summary.levels[2].detailCount, 0)
  }
  const summary = summarizeMigrationWarnings({ warnings }, gbase)
  assert.equal(summary.levels[2].detailCount, 2)
  assert.equal(summary.levels[1].detailCount, 2)
  assert.equal(summary.groups[0].title, warnings[2].reason)
})

test('GBase groups generated values, defaults and permission changes separately from field conversions', () => {
  const warnings = [
    '列 id 的默认值 256 超出 TINYINT 可用范围，未设置目标默认值',
    '列 changed 的 ON UPDATE 行为未保留',
    '生成列 subtotal 仅保留当前值，后续写入不再自动计算',
    '列 id 使用 INT，不保留 UNSIGNED 属性和 ZEROFILL 补零格式',
    '列 created 按 UTC 写入，GBase 8a 按原时间文本返回，查询 UNIX_TIMESTAMP 时请使用 UTC 会话',
    '目标视图使用迁移账号作为定义者，请核对访问权限',
  ].map(reason => ({ table: 'T', reason, count: 1 }))
  const summary = summarizeMigrationWarnings({ warnings }, gbase)
  assert.deepEqual(Array.from(summary.groups, group => [group.key, group.items.length]), [
    ['columns', 2], ['defaults', 3], ['permissions', 1],
  ])
  assert.equal(summary.levels[1].detailCount, warnings.length)
})

test('MongoDB keeps the historic line identity, collection scope, partial writes and DDL', () => {
  const partial = '已提交的数据不会回滚，请核对目标集合后再重试'
  const report = {
    mongo_preflight: { tables: [{ table: 'T', collection: 'sales', status: 'failed', warnings: [partial, '需确认'] }] },
    warnings: [
      { table: 'T', reason: '需确认', source_ddl: 'CREATE TABLE T (...)' },
      { table: 'T', column: 'price', reason: '需确认', count: 40 },
    ],
  }
  const summary = summarizeMigrationWarnings(report)
  assert.equal(summary.mongo, true)
  assert.equal(summary.tableCount, 1)
  assert.equal(summary.detailCount, 3)
  assert.equal(summary.levels[0].detailCount, 1)
  assert.equal(summary.groups[1].items[0].collection, 'sales')
  assert.equal(summary.groups[1].items[1].count, 40)
  const text = formatMongoMigrationReport(report).join('\n')
  assert.equal(text.split('告警 · T · 需确认').length, 2)
  assert.ok(text.includes('告警 · T · 需确认\n  源端 DDL\nCREATE TABLE T (...)\n告警 · T.price · 需确认（40）'))
})

test('missing fields in old reports do not create warnings or produce undefined counts', () => {
  assert.equal(summarizeMigrationWarnings(null).detailCount, 0)
  assert.equal(summarizeMigrationWarnings({ partition_migration: { issues: [{ severity: 'warning' }] } }, gbase).detailCount, 0)
  const warnings = [{}, { table: 'T', reason: '空字符串转 NULL', count: 0 }]
  const summary = summarizeMigrationWarnings({ warnings }, gbase)
  assert.equal(summary.tableCount, 1)
  assert.equal(summary.groups[0].items[0].reason, '未记录告警原因')
  assert.deepEqual(Array.from(formatReportWarnings(warnings)), ['=== 迁移告警 ===', '未记录告警原因', 'T: 空字符串转 NULL（0）', ''])
})
