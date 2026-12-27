// Recreate the DBGold monitoring and verification shots from the local production UI.
// Run from demo/ with Playwright on NODE_PATH. No server, login or DB is required.
'use strict';
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');
const dist = path.resolve(__dirname, '../../frontend/dist');
const out = path.resolve(__dirname, '../assets/ui');
const work = path.resolve(__dirname, '../build/B');
for (const dir of [out, work]) fs.mkdirSync(dir, { recursive: true });
const origin = 'https://dbgold.example.invalid';
const stamp = time => '2026-12-18T' + time + '+08:00';
const now = stamp('14:36:00');
const id = prefix => prefix.padEnd(8, '0') + '-0a31-4c64-8b72-7a309148b018';
const source = { id: 1, db_type: 'mysql', name: '商城源库', database: 'shop_demo',
  host: 'shop.demo', port: 3306, username: 'demo_reader' };
const target = { id: 2, db_type: 'dameng', name: '达梦目标库', database: 'DAMENG',
  host: 'dm.demo', port: 5236, username: 'SHOP_DEMO' };
const counts = { customers: 120, orders: 350, products: 80 };
const names = Object.keys(counts);
const rowCounts = names.map(table => ({table, src: counts[table], dst: counts[table], match: true}));
const mapping = {
  customers: [['id','INT'], ['name','VARCHAR(64)','VARCHAR2(64)'], ['email','VARCHAR(128)','VARCHAR2(128)']],
  orders: [['order_id','BIGINT'], ['customer_id','INT'], ['product_id','INT'], ['total_amount','DECIMAL(12,2)','NUMBER(12,2)'],
    ['status','VARCHAR(24)','VARCHAR2(24)'], ['created_at','DATETIME','TIMESTAMP(6)'], ['paid_at','DATETIME','TIMESTAMP(6)']],
  products: [['id','INT'], ['name','VARCHAR(64)','VARCHAR2(64)'], ['price','DECIMAL(12,2)','NUMBER(12,2)']]
};
const tables = names.map((name, i) => ({
  source_table: name, target_table: name.toUpperCase(), source_rows: counts[name], target_rows: counts[name],
  status: 'passed', missing_rows: 0, extra_rows: 0, changed_rows: 0, duplicate_keys: 0,
  duration_ms: [121, 158, 107][i], primary_key: [mapping[name][0][0]],
  columns: Object.fromEntries(mapping[name].map(([c]) => [c, c.toUpperCase()]))
}));
const job = {
  id: 7, job_id: id('8cb2ad94'), src_db_type: source.db_type, dst_db_type: target.db_type,
  src_conn: source, dst_conn: target, src_conn_id: source.id, dst_conn_id: target.id,
  source_database: source.database, dst_schema: 'SHOP_DEMO', migrate_mode: 'include',
  table_filter: names.join(','), migrate_content: 'both', status: 'done', validate_data: true,
  summary: '已完成 3 张表的结构与数据迁移，源端与目标端共核对 550 行，数据内容一致。',
  max_parallel: 4, intra_table_parallel: 2, page_size: 1000, estimated_transfer_bytes: 63600,
  created_at: stamp('14:30:10'), finished_at: stamp('14:30:16')
};
const history = [
  job,
  ...[
    ['db641cab','14:18:51','14:19:22','订单源库','orders_demo','postgres','订单目标库','orders_demo','public'],
    ['5a45d807','14:15:11','14:15:51','商品源库','catalog_demo','dameng','商品目标库','DAMENG','CATALOG'],
    ['b5617d13','13:45:31','13:46:57','仓储源库','warehouse','gaussdb','仓储目标库','warehouse','public'],
    ['3dbcf27a','13:31:07','13:31:49','配送源库','delivery','dameng','配送目标库','DAMENG','DELIVERY'],
    ['2781ccde','12:46:09','12:46:18','营销源库','campaign','postgres','营销目标库','campaign','public'],
    ['de5f218b','12:40:01','12:40:58','会员源库','members','dameng','会员目标库','DAMENG','MEMBERS']
  ].map(([prefix,start,end,a,db,kind,b,dst,schema], i) => ({
    id: 6-i, job_id: id(prefix), src_db_type: 'mysql', dst_db_type: kind, migrate_mode: 'all',
    src_conn: { name: a, database: db }, dst_conn: { name: b, database: dst }, dst_schema: schema,
    created_at: stamp(start), finished_at: stamp(end), status: 'done', batch_id: i < 2 ? id('41ac10ca') : undefined
  }))
];
const category = (objects = []) => ({ total: objects.length, success: objects.length, failed: 0,
  items: [] }); // Category items contain failure details only.
const report = {
  tables: category(names), data: category(names), primaryKeys: category(names.map(n => 'PK_' + n.toUpperCase())),
  indexes: category(['IDX_CUSTOMER_ID','IDX_PRODUCT_ID','IDX_CREATED_AT']), constraints: category(['FK_ORDER_CUSTOMER','FK_ORDER_PRODUCT']),
  sequences: category(), comments: category(), views: category(), triggers: category(),
  rowCounts, dataValidation: {status: 'passed', tables}
};
const comparison = {
  owner_id: 1, parent_id: '', source_name: source.name, target_name: target.name,
  source_type: source.db_type, target_type: target.db_type, stage: '', status: 'done', outcome: 'passed',
  done: 3, total: 3, summary: '完成 3 张表的比对，结果一致。'
};
const scope = {
  source: {connection_id: source.id, catalog: source.database, namespace: source.database},
  target: {connection_id: target.id, namespace: job.dst_schema}, tables: names
};
const schema = {
  ...comparison, job_id: id('7ea3ae2c'), kind: 'schema-compare',
  created_at: stamp('14:32:01'), finished_at: stamp('14:32:03'), config: scope,
  report: {plan_id: id('b3457a04'), can_apply: true, expires_at: stamp('14:47:03'), changes: [],
    tables: names.map((table, i) => ({
      table_index: i, source_name: table, expected_name: table.toUpperCase(), target_name: table.toUpperCase(),
      status: 'same', change_ids: [], properties: [], keys: [],
      columns: mapping[table].map(([name,type,translated]) => {
        const source = { name, type, nullable: name === 'paid_at', default: null };
        const target = { ...source, name: name.toUpperCase(), type: translated || type };
        return { kind: 'column', source, expected: target, target, status: 'same', changed_fields: [] };
      })
    }))
  }
};
const compare = {
  ...comparison, job_id: id('efe69332'), kind: 'data-compare',
  created_at: stamp('14:34:01'), finished_at: stamp('14:34:01.413'),
  config: {...scope, mode: 'content', scope: 'include', mappings: []},
  report: { total: 3, passed: 3, mismatch: 0, incomplete: 0, duration_ms: 413, tables }
};

// Simulated global monitoring, including the independent CDC and batch tasks.
const active = [
  {job_id: id('bf04cb'), kind: 'incremental', source_type: 'mysql', target_type: 'dameng',
   status: 'running', stage: 'running', current_table: 'orders', done: 0, total: 0, total_rows: 0, rows: 551,
   bytes: 63756, rows_per_sec: 1, bytes_per_sec: 156, lag_seconds: 1, remaining_seconds: null},
  {job_id: id('1c2e8d'), kind: 'data', source_type: 'mysql', target_type: 'postgres',
   status: 'running', stage: 'data', current_table: 'inventory', done: 6, total: 8, total_rows: 480000,
   rows: 364800, bytes: 98966000, rows_per_sec: 3200, bytes_per_sec: 897000, lag_seconds: null, remaining_seconds: 36}
];
const copies = [
  {table: 'shipments', job_id: history[4].job_id, rows: 120956, bytes: 28396650, duration_ms: 30239},
  {table: 'members', job_id: history[6].job_id, rows: 86700, bytes: 17340000, duration_ms: 22421}
].map((t, i) => ({...t, kind: 'data', copy_id: 'copy-' + i}));
const dashboard = {
  global: true, at: now, today: 18, today_statuses: {running: 2, completed: 14, attention: 2, cancelled: 0},
  targets: {dameng: 8, postgres: 5, gaussdb: 3, kingbase: 2}, active,
  attention: [
    {job_id: id('b417ad'), kind: 'assessment', source_type: 'oracle', target_type: 'postgres',
      status: 'done', outcome: 'warning', created_at: stamp('14:12:11')},
    {job_id: id('462a2d'), kind: 'schema-compare', source_type: 'mysql', target_type: 'gaussdb',
      status: 'done', outcome: 'mismatch', created_at: stamp('13:49:33')}
  ],
  batches: [
    {batch_id:id('518d72cb'), job_id:active[1].job_id, total:4, done:3, failed:0, status:'running'},
    {batch_id:id('41ac10ca'), job_id:history[1].job_id, total:2, done:2, failed:0, status:'done'}
  ],
  slow: copies, largest: copies, most_rows: copies,
  rows: 12578716, bytes: 3832100000, has_metrics: true
};
const to = Date.parse(now)/1000;
const trends = {
  from: to-3600, to, step: 60, task: null,
  points: Array.from({length:61}, (_,i) => {
    const secs = i===60 ? 5 : 60;
    const rowRate = i===60 ? 3201 : Math.round(2420 + 850*Math.sin(i*.47) + 321*Math.cos(i*1.25) + 17*i);
    const byteRate = i===60 ? 897156 : Math.round(625000 + 248000*Math.sin(i*.46+1.3) + 96000*Math.sin(i*1.9) + 7800*i);
    const lag = i===60 ? 1 : Math.round(2+Math.sin(i*.5)+.7*Math.cos(i*1.37)) + (i===23 || i===48 ? 2 : 0);
    return {bucket:to-3600+i*60, rows:rowRate*secs, bytes:byteRate*secs, lag_seconds:lag};
  })
};

const migration = '/api/migration/data-migrate';
const responses = {
  '/api/auth/me': {id:1, username:'演示管理员', role:'admin', enabled:true, created_at:stamp('09:00:00')},
  '/api/version': null,
  '/api/connections': [source, target],
  '/api/migration/dashboard': dashboard,
  '/api/migration/dashboard/trends': trends,
  [migration + '/jobs']: {items:history, total:history.length, page:1, page_size:20},
  [migration + '/jobs/' + job.job_id]: job,
  [migration + '/' + job.job_id + '/report']: report,
  [migration + '/' + job.job_id + '/repairs']: {objects:[],binding:{configured:true, legacy:false}},
  [migration + '/' + job.job_id + '/repair-attempts']: {items:[]},
  '/api/schema/compare/supported-pairs': [{source:'mysql',target:'dameng'}],
  ['/api/schema/compare/jobs/' + schema.job_id]: schema,
  ['/api/data-compare/jobs/' + compare.job_id]: compare
};
for (const table of schema.report.tables) {
  responses['/api/schema/compare/jobs/' + schema.job_id + '/tables/' + table.table_index] = table;
}
async function routeLocal(route) {
  const request = route.request();
  const url = new URL(request.url());
  if (url.origin !== origin || request.method() !== 'GET') return route.abort();
  if (Object.hasOwn(responses, url.pathname)) {
    return route.fulfill({contentType: 'application/json', body: JSON.stringify(responses[url.pathname])});
  }
  if (request.isNavigationRequest()) return route.fulfill({path:path.join(dist,'index.html')});
  if (/^\/(assets\/[\w.-]+|favicon[\w.-]*\.png)$/.test(url.pathname)) {
    return route.fulfill({path:path.join(dist, url.pathname)});
  }
  throw new Error('Unrepresented request: ' + url.pathname);
}

async function makeShots() {
  const browser = await chromium.launch({channel:'chrome', headless:true,
    args:['--disable-background-networking','--no-first-run','--host-resolver-rules=MAP * ~NOTFOUND']});
  try {
    const context = await browser.newContext({ viewport:{width:1440, height:900}, deviceScaleFactor:2,
      locale:'zh-CN', timezoneId:'Asia/Shanghai', serviceWorkers:'block', reducedMotion:'reduce'});
    const errors = [];
    await context.route('**/*', route => routeLocal(route).catch(err => {
      errors.push(err.message);
      return route.abort();
    }));
    await context.routeWebSocket(/.*/, ws => ws.close());
    await context.addInitScript(() => {
      localStorage.setItem('token', 'sample-offline-session');
      // Use the app's fallback fullscreen mode to keep the exact capture viewport.
      Object.defineProperty(Element.prototype, 'requestFullscreen', {value: undefined});
    });
    const page = await context.newPage();
    page.on('pageerror', e => errors.push(e.message));
    page.setDefaultTimeout(5000);
    await page.clock.setFixedTime(new Date(now));
    async function go(url, ready) {
      await page.goto(origin + url);
      await page.addStyleTag({content:'.logo-subtitle, .sider-version {display:none!important} *{transition:none!important;animation:none!important}'});
      await page.locator(ready).first().waitFor();
      await page.evaluate(() => document.fonts.ready);
    }
    async function save(name) {
      await page.mouse.move(1439,899);
      await page.waitForTimeout(180);
      const text = await page.locator('body').innerText();
      if (/基础设施研发部|连接已删除|NaN|undefined|加载.+失败|暂不可用|正在加载|\b(?:\d+\.){3}\d+\b/.test(text)) {
        errors.push('Unexpected content on ' + name);
      }
      if (name === 'rows' && (!text.includes('已核对 3 张表') || /失败对象\s*[1-9]/.test(text))) {
        errors.push('Row count summary disagrees with the successful sample job');
      }
      if (name === 'rows' || name === 'compare') {
        const rows = await page.locator(name === 'rows' ? '.row-count-panel tbody tr' : '.results tbody tr').allInnerTexts();
        const valid = Object.entries(counts).every(([table, n]) =>
          rows.some(row => row.includes(table) && row.includes('一致') && row.split(/\s+/).filter(part => part === String(n)).length === 2));
        if (!valid) errors.push('The rendered row counts differ from the sample records');
      }
      if (process.env.DEMO_PROOFS) {
        fs.writeFileSync(path.join(work, name + '.txt'), text);
        await page.screenshot({path:path.join(work, name + '.png'), scale:'css'});
      }
      if (errors.length) throw new Error(errors.join('; '));
      const image = await page.screenshot({animations:'disabled'});
      const file = path.join(out,name+'.png');
      if (!fs.existsSync(file) || !image.equals(fs.readFileSync(file))) {
        const tmp = path.join(work, name+'.pending.png');
        fs.writeFileSync(tmp, image);
        fs.renameSync(tmp, file);
      }
      console.log('Captured', name);
    }
    try {
      await go('/dashboard', '.speed .series');
      await page.locator('button[aria-label="全屏展示"]').evaluate(node => node.click());
      await page.locator('.monitor.expanded').waitFor();
      await save('dashboard');
      await go('/history', '.task-table .job-link');
      await save('history');
      await go('/history/data/' + job.job_id, '.detail-tabs-surface .arco-table-tr');
      await save('report');
      await page.locator('.arco-tabs-tab').filter({hasText:'行数对比'}).click();
      await page.locator('.row-count-panel [data-count-name]').first().waitFor();
      await page.locator('.row-count-panel').evaluate(el => el.scrollIntoView({block:'end'}));
      await save('rows');
      await go('/schema-compare/' + schema.job_id, '.comparison .grid-scroll');
      await page.locator('.table-list button').filter({hasText:'orders'}).click();
      await page.locator('.grid-scroll').getByText('total_amount', {exact:true}).waitFor();
      await save('schema');
      await go('/data-compare/' + compare.job_id, '.results .arco-table-tr');
      await save('compare');
    } catch (error) {
      console.error(errors, await page.locator('body').innerText());
      throw error;
    }
  } finally { await browser.close(); }
}
makeShots().catch(e => {console.error(e);process.exitCode=1;});
