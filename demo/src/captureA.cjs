/**
 * Capture the repository's Vue application from frontend/dist. Every network
 * request is intercepted, including uploads. Nothing is sent to a DBGold server.
 * Run from demo with Node and Playwright available (Chrome channel).
 */
const { chromium } = require('playwright')
const fs = require('node:fs')
const path = require('node:path')
const dist = path.resolve(__dirname, '../../frontend/dist')
const output = path.resolve(__dirname, '../assets/ui')
const drafts = path.resolve(__dirname, '../build/A')
for (const dir of [output, drafts]) fs.mkdirSync(dir, { recursive: true })

const origin = 'http://dbgold.invalid'
const date = '2026-12-18T09:15:00+08:00'
const me = { id: 1, username: '演示管理员', role: 'admin', enabled: true, created_at: date }
const connections = [
  ['商城源库',   'mysql',    'shop.demo', 3306, 'shop_demo',  'demo_reader', '演示'],
  ['达梦目标库', 'dameng',   'dm.demo',   5236, 'DAMENG',     'SHOP_DEMO', '演示'],
  ['会员中心',   'postgres', 'crm.demo',  5432, 'members',    'crm_reader', '测试'],
  ['财务系统',   'oracle',   'fin.demo',  1521, 'FINANCE',    'fin_reader', '测试'],
  ['分析平台',   'gaussdb',  'bi.demo',   8000, 'analytics',  'bi_writer', '仿真'],
  ['库存管理',   'sqlserver','wms.demo',  1433, 'inventory',  'wms_reader', '测试'],
  ['报告中心',   'kingbase', 'rpt.demo',  54321,'reports',    'rpt_writer', '仿真'],
  ['历史归档',   'highgo',   'arc.demo',  5866, 'archive',    'arc_writer', '仿真'],
].map(([name, db_type, host, port, database, username, env], i) => ({
  id: i + 1, name, db_type, host, port, database, username, env,
  owner_username: me.username, created_at: date, target_token: 'demo-' + (i + 1),
}))

const tableNames = ['customers', 'orders', 'products']
const findings = [{
  group: '字段与类型', kind: 'values', name: '零日期', status: 'warning', table: 'orders',
  column: 'paid_at', target: 'ORDERS.PAID_AT', reason: '发现 MySQL 零日期值', suggestion: '迁移前核对日期字段和业务规则',
}]
for (const [group, kind, name, reason] of [
  ['环境与权限', 'version', '数据库版本', '已识别两端数据库版本'],
  ['环境与权限', 'schema', '目标 Schema', '目标 Schema 已存在'],
  ['环境与权限', 'metadata', '源库元数据', '可读取源库表定义'],
]) findings.push({group, kind, name, reason, status: 'passed'})
for (const table of tableNames) {
  for (const [group, kind, name, reason] of [
    ['表结构', 'table', table, '已读取表结构'],
    ['字段与类型', 'type', table === 'orders' ? 'order_id' : 'id', '字段类型可映射'],
    ['字段与类型', 'column', {customers:'email', orders:'created_at', products:'price'}[table], '字段类型可映射'],
    ['主键与索引', 'primary_key', 'PRIMARY', '已读取主键定义'],
    ['主键与索引', 'column', table === 'orders' ? 'order_id' : 'id', '主键字段定义完整'],
    ['表结构', 'name', table, '名称映射无冲突'],
  ]) findings.push({group, kind, name, reason, status: 'passed', table, target: table.toUpperCase()})
}
const assessment = {
  job_id: 'shop-1218', kind: 'assessment', owner_id: me.id, created_at: date, status: 'done',
  source_name: connections[0].name, target_name: connections[1].name, source_type: 'mysql', target_type: 'dameng',
  config: {
    src_conn_id: 1, dst_conn_id: 2, src_database: 'shop_demo', source_catalog: 'shop_demo',
    target_catalog: 'DAMENG', target_schema: 'SHOP_DEMO', migrate_mode: 'include',
    table_filter: tableNames.join(', '), migrate_content: 'both', scan_special_values: true,
    lower_case_names: false, char_in_length: false, use_nvarchar2: false, distributed: false,
    migrate_triggers: true, overwrite_existing: false,
  },
  report: {
    report_version: 2, task_impact: 'clear', table_summary: { total: 3, affected: 1, blocked: 0 },
    counts: { total: findings.length, passed: findings.length - 1, warning: 1, blocked: 0, unchecked: 0 },
    items: findings, notes: [],
  },
}
const rows = [[1, 2, 'SHOP_DEMO'], [4, 5, 'finance'], [6, 3, 'inventory'], [1, 7, 'shop'], [4, 8, 'archive']].map(([s, d, target_schema], i) => {
  const src = connections[s-1], dst = connections[d-1]
  return {
    row_num: i + 2, src_db_type: src.db_type, src_host: src.host, src_port: src.port, src_database: src.database,
    dst_db_type: dst.db_type, dst_host: dst.host, dst_port: dst.port, dst_database: dst.database, target_schema, supported: true,
  }
})
const jobId = '8cb2ad94-0a31-4c64-8b72-7a309148b018'
const tableRows = { customers: 120, orders: 350, products: 80 }
const logs = [
  '[INFO] MySQL → 达梦 自动预检完成，可执行 3 张表，阻止 0 张表',
  '[INFO] === Phase 1: 创建表结构 ===',
  ...tableNames.map(table => '[DDL ] 创建表 ' + table + ' ... OK'),
  '[INFO] === Phase 2: 迁移数据 ===',
  ...tableNames.map(table => '[DATA] 迁移 ' + table + ': 第 1 页 (' + tableRows[table] + ' 行) ... OK'),
  '[INFO] === Phase 3: 创建序列、索引、外键、视图 ===',
  '[INFO] === Phase 4: 行数对比 ===',
  ...tableNames.map(table => '[DATA] 行数校验 [' + table + ']: 源=' + tableRows[table] + ' 目标=' + tableRows[table] + ' ... OK'),
  '[DONE] 迁移完成：成功 3 张，失败 0 张，耗时 6s',
  '[STREAM_END]',
]
const responses = {
  '/api/auth/me': me,
  '/api/version': null,
  '/api/connections': connections,
  '/api/connections/1/catalogs': ['shop_demo'],
  '/api/connections/2/catalogs': ['DAMENG'],
  '/api/connections/2/schemas': ['SHOP_DEMO'],
  '/api/connections/1/test': { message: '连接成功' },
  '/api/connections/2/test': { message: '连接成功' },
  '/api/assessment/jobs/shop-1218': assessment,
  '/api/migration/data-migrate/supported-pairs': [{ source:'mysql', target:'dameng', supports_triggers:true, supports_assessment:true }],
  '/api/migration/batch/validate': { rows, supported_count: rows.length, unsupported_count: 0 },
  '/api/migration/data-migrate': { job_id: jobId },
  ['/api/migration/data-migrate/jobs/' + jobId]: {job_id: jobId, status: 'done', created_at: '2026-12-18T14:30:10+08:00', finished_at: '2026-12-18T14:30:16+08:00'},
  ['/api/migration/data-migrate/' + jobId + '/report']: null,
  '/api/migration/incremental/preflight': {
    ok: true, log_bin: true, binlog_format: 'ROW', binlog_row_image: 'FULL', gtid_mode: 'ON',
    binlog_retention_seconds: 604800, tables: tableNames.map(name => ({name, engine: 'InnoDB', locator_strategy: 'primary_key'})),
    no_primary_key_tables: [], missing_target_tables: [], excluded_tables: [], warnings: [], errors: [],
  },
}
async function intercept(route) {
  const url = new URL(route.request().url())
  const key = url.pathname
  if (url.origin !== origin) return route.abort()
  if (key === '/api/migration/data-migrate/stream') {
    return route.fulfill({contentType:'text/event-stream', body:logs.map(msg => 'data: ' + msg + '\n\n').join('')})
  }
  if (Object.hasOwn(responses, key)) return route.fulfill({json: responses[key]})
  if (key.startsWith('/api/')) {
    console.warn('No fixture:', key)
    return route.fulfill({status: 404, json: {error: 'Unknown fixture'}})
  }
  if (route.request().resourceType() === 'document') return route.fulfill({path: path.join(dist, 'index.html')})
  if (/^\/(assets\/)?[a-zA-Z0-9_.-]+\.(css|js|png|woff2?)$/.test(key)) return route.fulfill({path: path.join(dist, key)})
  return route.abort()
}

async function capture() {
  const browser = await chromium.launch({channel:'chrome', headless:true})
  try {
    const context = await browser.newContext({
      viewport: {width:1440, height:900}, deviceScaleFactor:2,
      locale:'zh-CN', timezoneId:'Asia/Shanghai', serviceWorkers:'block', reducedMotion:'reduce',
    })
    await context.route('**/*', intercept)
    await context.addInitScript(() => localStorage.setItem('token','demo-token-only'))
    const page = await context.newPage()
    page.setDefaultTimeout(4200)
    page.on('pageerror', e => console.error(e.message))
    const txt = text => page.getByText(text, {exact:true})
    async function open(url) {
      await page.goto(origin + url)
      await page.addStyleTag({content: '.logo-subtitle,.sider-version{display:none!important} *{caret-color:transparent!important} ::-webkit-scrollbar{display:none!important}'})
      await page.getByText(me.username, {exact:true}).first().waitFor()
    }
    async function snap(name) {
      await page.mouse.move(3, 3)
      await page.evaluate(async () => { document.activeElement?.blur(); await document.fonts.ready })
      await page.waitForTimeout(340)
      const labels = await page.locator('body').innerText()
      if (/基础设施研发部|加载失败|无法带入|不支持该|连接失败/.test(labels)) throw new Error(labels)
      await page.screenshot({ path:path.join(output,name + '.png'), animations:'disabled' })
      console.log('Captured',name)
    }
    async function choose(control, part) {
      await control.click()
      await page.locator('.arco-select-option:visible').filter({hasText:part}).first().click()
    }
    const jobs = {
      async connections() {
        await open('/connections')
        await txt('达梦目标库').waitFor()
        await snap('connections')
        await page.getByRole('button',{name:'测试',exact:true}).first().click()
        await txt('连接成功').waitFor()
        await snap('connection-test')
      },
      async assessment() {
        await open('/assessment/shop-1218')
        await txt('检查结果').first().waitFor()
        await snap('assessment')
      },
      async migration() {
        await open('/migration?assessment=shop-1218')
        await page.locator('input[placeholder*="通配符"]:visible').waitFor()
        await page.locator('.arco-message').first().waitFor({state:'hidden',timeout:5500})
        await snap('migration')
        await page.getByRole('button', {name:'开始迁移', exact:true}).first().click()
        await txt('确认并开始').first().waitFor()
        await snap('migration-confirm')
        await txt('确认并开始').first().click()
        await txt('执行已结束，请查看日志与报告').first().waitFor()
        await txt('执行日志').first().click()
        await page.locator('.log-done:visible').first().waitFor()
        await snap('migration-logs')
      },
      async batch() {
        await open('/batch-migration')
        await page.locator('input[type=file]').first().setInputFiles({
          name:'多库迁移计划.xlsx', mimeType:'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
          buffer: Buffer.from('Fictional workbook; validation uses only the local fixture'),
        })
        await page.getByRole('button',{name:'校验',exact:true}).click()
        await txt('SHOP_DEMO').first().waitFor()
        await snap('batch')
      },
      async incremental() {
        await open('/migration')
        await txt('增量迁移').first().click()
        const panel = page.locator('.incremental-panel:visible')
        const controls = panel.locator('.migration-connection-selectors .arco-select')
        await choose(controls.nth(1), '商城源库')
        await choose(controls.nth(3), '达梦目标库')
        await choose(panel.locator('.migration-schema-select'), 'SHOP_DEMO')
        await choose(panel.locator('.incremental-scope .arco-select'), '仅包含')
        await panel.locator('input[placeholder*="逗号"]').fill(tableNames.join(', '))
        await snap('incremental')
        await panel.getByRole('button',{name:'运行预检',exact:true}).click()
        await panel.locator('.incremental-preflight').waitFor()
        await panel.locator('.incremental-preflight').evaluate(node => node.scrollIntoView({block:'center'}))
        await page.locator('.arco-message').first().waitFor({state:'hidden',timeout:5500})
        await snap('incremental-check')
      },
    }
    const selected = process.argv.slice(2)
    for (const [name, job] of Object.entries(jobs)) {
      if (selected.length && !selected.includes(name)) continue
      try { await job() } catch (err) {
        console.error(name, err.message, await page.locator('body').innerText())
        await page.screenshot({path:path.join(drafts,name+'-check.png')})
        process.exitCode = 1
      }
    }
  } finally {await browser.close()}
}
capture().catch(err => {console.error(err); process.exitCode = 1})
