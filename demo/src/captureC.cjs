// DBGold product tour: capture the Vue app with a disposable in-memory demonstration.
// Deliberately no route.continue(), browser profile, live database or localhost backend.
const { chromium } = require('playwright')
const fs = require('node:fs')
const path = require('node:path')
const root = path.resolve(__dirname, '..')
const dist = path.resolve(root, '../frontend/dist')
const origin = 'https://dbgold.invalid'
const timestamp = (day, hm) => '2026-12-' + String(day).padStart(2, '0') + 'T' + hm + ':00+08:00'
const users = [
  '演示管理员', '数据运营', '商城研发', '测试工程师', '平台运维', '迁移专员', '数据分析', '项目管理', '质量保障', '临时演示'
].map((username,i) => ({
  username, id: i+1, role: [0,4].includes(i) ? 'admin':'user', enabled: i !== 9,
  created_at: timestamp(4 + i, ['09:23','11:04','14:26','15:05'][i%4])
}))
const history = [0,1,2,3,4,2,6,5,7,3,8,1].map((i,ix) => ({
  id: 186-ix, username: users[i].username, success: ix!==5,
  client_ip: '192.0.2.'+(i+21), // TEST-NET-1, reserved for documentation
  created_at: timestamp(18, ['16:42','16:15','15:26','14:55','14:36','13:42','12:06','11:20','10:05','09:55','09:33','09:15'][ix])
}))
const tickets = [
  ['数据运营', 'sales', 'mysql', 'dameng', '16:32'],
  ['质量保障', 'test', 'postgres', 'mysql', '15:17'],
  ['商城研发', 'shop_demo', 'mysql', 'dameng', '14:46'],
  ['平台运维', 'stock', 'oracle', 'gaussdb', '14:05'],
  ['迁移专员', 'item', 'mysql', 'postgres', '13:30'],
  ['数据分析', 'report', 'sqlserver', 'dameng', '11:52'],
  ['测试工程师', 'shop_qa', 'mysql', 'dameng', '10:54'],
  ['项目管理', 'project', 'postgres', 'mysql', '10:07'],
  ['商城研发', 'mall', 'mysql', 'oracle', '09:49'],
  ['数据运营', 'order', 'mysql', 'dameng', '09:24']
].map(([applicant, name, src_db_type, dst_db_type, hm],i) => {
  const ports = {dameng:5236, mysql:3306, oracle:1521, postgres:5432, sqlserver:1433, gaussdb:8000}
  return {
    id:52-i, applicant, src_db_type, dst_db_type, src_host:i===2?'shop':'src', src_port:ports[src_db_type], src_database:name,
    dst_host:i===2?'dm':'dst', dst_port:ports[dst_db_type], dst_database:i===2?'DAMENG':dst_db_type==='dameng'?name.toUpperCase():name,
    status: i<2?'pending':'processed', created_at:timestamp(18,hm)
  }
})
const sql = `SELECT
    order_id     AS 订单号,
    customer_id  AS 客户编号,
    total_amount AS 订单金额,
    status       AS 订单状态,
    created_at   AS 下单时间
FROM shop_demo.orders
ORDER BY order_id DESC
LIMIT 8;`
const orderFields = [
  ['order_id','BIGINT','订单号'],['customer_id','INT','客户编号'],['total_amount','DECIMAL(12,2)','订单金额'],
  ['status','VARCHAR(24)','订单状态'],['created_at','DATETIME','下单时间']
]
const allFields = [...orderFields.slice(0,2), ['product_id','INT'], ...orderFields.slice(2), ['paid_at','DATETIME']]
const rows = [
  [108,'399.00','已支付','14:19:36'],[35,'199.00','已发货','13:50:11'],[90,'128.60','已支付','12:08:20'],
  [62,'89.00','已发货','11:30:18'],[16,'269.00','已支付','10:52:09'],[75,'59.80','已发货','10:16:35'],
  [8,'640.00','已完成','09:47:03'],[51,'135.00','已完成','09:28:57']
].map(([customer,amount,status,time],i) => [350-i, customer, amount, status, '2026-12-18 '+time])
const queryResult = {
  id:'demo-result', kind:'rows', columns:orderFields.map(([,type,name])=>({type,name})),
  row_count:rows.length, read_count:rows.length, affected_rows:0, complete:true
}
const queryTarget = {connection_id:1, catalog:'shop_demo', namespace:'shop_demo', target_token:'example'}
const fixtures = {
  '/api/auth/me':users[0], '/api/version':null, '/api/admin/users':users, '/api/admin/login-history':history, '/api/admin/tickets':tickets,
  '/api/connections':[{id:1, name:'商城源库', db_type:'mysql', database:'shop_demo', env:'演示', target_token:'example'},
                      {id:2, name:'达梦目标库', db_type:'dameng', database:'DAMENG', env:'演示', target_token:'example2'}],
  '/api/query/capabilities':[
    {db_type:'mysql',dialect:'mysql',catalog_mode:'list',namespace_mode:'database',object_types:['table','view','index','function','procedure','trigger']},
    {db_type:'dameng',dialect:'oracle',catalog_mode:'fixed',namespace_mode:'schema',object_types:['table','view','index','function','procedure','trigger']}
  ],
  '/api/query/connections/1/catalogs':['shop_demo'],
  '/api/query/connections/1/objects':['customers','orders','products'].map(name=>({type:'table',name})).concat([
    {type:'view',name:'daily_sales'},{type:'index',name:'idx_created_at',parent:'orders'}
  ]),
  '/api/query/connections/1/columns':allFields.map(([name,data_type],i)=>({name,data_type,nullable:name==='paid_at',primary_key:i===0})),
  '/api/query/sessions':{id:'demo'},
  '/api/query/sessions/demo':{},
  '/api/query/sessions/demo/executions':{id:'example'},
  '/api/query/sessions/demo/executions/example':{id:'example',status:'success',transaction:'idle',session_lost:false,steps:[
    {line:1,end_line:9,statement_type:'SELECT',status:'success',duration_ms:12,results:[queryResult]}
  ]},
  '/api/query/sessions/demo/executions/example/results/demo-result':{rows,row_count:rows.length,complete:true}
}
async function serve(route) {
  const {origin:host, pathname} = new URL(route.request().url())
  if (origin !== host) return route.abort()
  if (Object.hasOwn(fixtures,pathname)) return route.fulfill({json:fixtures[pathname]})
  if (/^\/(assets\/[\w.-]+|favicon(-16|-32)?\.png)$/.test(pathname))
    return route.fulfill({path:path.join(dist,pathname)})
  if (['/query','/tickets','/login-history','/users'].includes(pathname)) return route.fulfill({path:path.join(dist,'index.html')})
  console.warn('Blocked unrecognized path', pathname)
  return route.abort()
}
async function prepareQuery(page) {
  await page.locator('.group-title').filter({hasText:'数据表'}).click()
  await page.locator('.object-row').filter({hasText:'orders'}).click()
  await page.locator('.column-name').filter({hasText:'order_id'}).waitFor()
  await page.mouse.move(1,1)
  await page.evaluate(()=> document.activeElement?.blur())
  await page.waitForTimeout(320)
  await page.screenshot({path:path.join(root,'assets/ui/queryready.png'),animations:'disabled',caret:'hide'})
  await page.locator('.execute-button').click()
  await page.getByText('399.00',{exact:true}).first().waitFor()
  await page.mouse.move(1,1)
  await page.evaluate(()=> document.activeElement?.blur())
}
async function main() {
  const browser = await chromium.launch({channel:'chrome',headless:true, args:['--disable-background-networking']})
  try {
    const context = await browser.newContext({viewport:{width:1440,height:900},deviceScaleFactor:2,locale:'zh-CN',timezoneId:'Asia/Shanghai',serviceWorkers:'block'})
    await context.route('**/*',serve)
    await context.addInitScript(({sql,queryTarget}) => {
      localStorage.setItem('token','demo')
      sessionStorage.setItem('dbgold-query-center-drafts-1',JSON.stringify({activeIndex:0,tabs:[
        {connectionId:1,title:'查询 1',sql,target:queryTarget}
      ]}))
    },{sql,queryTarget})
    fs.mkdirSync(path.join(root,'assets/ui'),{recursive:true})
    for(const scene of ['tickets','users','login-history','query']) {
      const name = scene.replace('-','')
      if (process.argv.length>2 && !process.argv.slice(2).includes(name)) continue
      const page=await context.newPage()
      page.setDefaultTimeout(5500)
      page.on('pageerror', error=>console.warn(error.message))
      try {
        await page.goto(origin+'/'+scene)
        await page.addStyleTag({content:'.logo-subtitle, .version-info {display:none !important} .cm-cursor {visibility:hidden !important} .cm-editor {font-size:18px !important}'})
        if(scene==='query') await prepareQuery(page)
        else await page.locator('tbody tr').nth(7).waitFor()
        await page.evaluate(()=>document.fonts.ready)
        await page.waitForTimeout(325)
        await page.screenshot({path:path.join(root,'assets/ui',name+'.png'),animations:'disabled',caret:'hide'})
        console.log('Captured', name)
      } catch(error) {
        console.error((await page.locator('body').innerText()).slice(0,1200))
        throw error
      } finally { await page.close() }
    }
  } finally {await browser.close()}
}
main().catch(error=>{console.error(error);process.exitCode=1})
