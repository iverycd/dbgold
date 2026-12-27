// 画面采用 1920 × 1080 设计坐标。源网页的裁剪使用 1440 × 900 CSS 坐标。
const fs = require('node:fs'),path=require('node:path')
const {createCanvas,GlobalFonts,loadImage}=require('@napi-rs/canvas')
const W=1920,H=1080,TAU=2*Math.PI, PI=Math.PI
const clip=(v,lo=0,hi=1)=>Math.max(lo,Math.min(hi,v)), mix=(x,y,r)=>x+(y-x)*r
const ramp=(t,a,b)=>clip((t-a)/(b-a)), smooth=f=>f*f*(3-2*f)
const s=(t,a,b)=>smooth(ramp(t,a,b)), enter=(t,a=0,d=.8)=>1-(1-ramp(t,a,a+d))**4
const mixRect=(x,y,k)=>x.map((v,i)=>mix(v,y[i],k))
const C={blue:'#608aff',cyan:'#67e7ff',white:'#f5f9ff',faint:'#91aecf',green:'#5df2ca',orange:'#ffbb69'}
const cn='PingFang SC',en='Helvetica Neue',mono='Menlo'
const input=JSON.parse(fs.readFileSync('src/script.json'))
const art={}, canvas=createCanvas(W,H)
let g=canvas.getContext('2d')
function fontLoad(){
 const dir='/System/Library/AssetsV2'
 if(fs.existsSync(dir))for(const root of fs.readdirSync(dir).filter(x=>x.startsWith('com_apple_MobileAsset_Font'))){
  let p=path.join(dir,root)
  for (let sub of fs.readdirSync(p)){
   let fname=path.join(p,sub,'AssetData/PingFang.ttc')
   if(fs.existsSync(fname))GlobalFonts.registerFromPath(fname,cn)
  }
 }
 if(!GlobalFonts.has(cn))GlobalFonts.registerFromPath('/System/Library/Fonts/Hiragino Sans GB.ttc',cn)
}
function fade(a,fn){if(a<=.001)return; g.save();g.globalAlpha*=clip(a);fn();g.restore()}
function offset(x,y,fn,k=1){g.save();g.translate(x,y);g.scale(k,k);fn();g.restore()}
function grad(x,y,u,v,...colors){
 let z=g.createLinearGradient(x,y,u,v); colors.forEach((c,i)=>Array.isArray(c)?z.addColorStop(...c):z.addColorStop(i/(colors.length-1),c));return z
}
function glow(x,y,r,col){let z=g.createRadialGradient(x,y,0,x,y,r);z.addColorStop(0,col);z.addColorStop(1,col.slice(0,7)+'00');g.fillStyle=z;g.fillRect(x-r,y-r,2*r,2*r)}
function shape(x,y,w,h,r=0){g.beginPath();if(r)g.roundRect(x,y,w,h,r);else g.rect(x,y,w,h)}
function box(x,y,w,h,r,c,b=null,bw=1){shape(x,y,w,h,r); if(c){g.fillStyle=c;g.fill()}if(b){g.lineWidth=bw;g.strokeStyle=b;g.stroke()}}
function line(x,y,u,v,c,l=1){g.beginPath();g.moveTo(x,y);g.lineTo(u,v);g.lineWidth=l;g.strokeStyle=c;g.stroke()}
function oval(x,y,r,h,c,b=null,bw=1,angle=0){g.beginPath();g.ellipse(x,y,r,h,angle,0,TAU);if(c){g.fillStyle=c;g.fill()} if(b){g.strokeStyle=b;g.lineWidth=bw;g.stroke()}}
function txt(str,x,y,size,color=C.white,bold=0,align='left',family=cn,max=1900,spacing=0){
 if(str.includes('迟')&&family===cn)family='Hiragino Sans GB'
 const set=f=>g.font=(bold>1&&family!==cn?'700 ':'400 ')+f+'px "'+family+'","'+cn+'",sans-serif'
 g.save();g.textBaseline='alphabetic';g.textAlign=align
 if(spacing)g.letterSpacing=spacing+'px'
 set(size)
 let w=g.measureText(str).width
 if(w>max){size*=max/w;set(size)}
 if(bold>0){g.lineJoin='round';g.strokeStyle=color;g.lineWidth=size*(family===cn?.012:.012)*bold;g.strokeText(str,x,y)}
 g.fillStyle=color;g.fillText(str,x,y);g.restore()
}
function abc(str,x,y,size,color=C.white,bold=1,align='left',max=1850){txt(str,x,y,size,color,bold,align,en,max)}
function code(str,x,y,size=21,color=C.faint,align='left',max=1850){txt(str,x,y,size,color,0,align,mono,max)}
function accent(x,y,w=380){return grad(x,y,x+w,y,'#91f6ff','#61ceff','#95aaff')}
function check(x,y,r,color=C.green){g.save();g.lineCap='round';g.lineJoin='round';g.strokeStyle=color;g.lineWidth=r*.22;g.beginPath();g.moveTo(x-r*.54,y);g.lineTo(x-r*.17,y+r*.38);g.lineTo(x+r*.57,y-r*.41);g.stroke();g.restore()}
function screen(id,x,y,w,h,paint){
 if(art[id])return art[id]
 const t=createCanvas(w,h),backup=g;g=t.getContext('2d');g.translate(x,y);paint();g=backup;return art[id]=t
}
function background(){
 return screen('back',0,0,W,H,()=>{
  box(0,0,W,H,0,grad(300,0,1600,1080,'#061020','#081834','#08142c','#060e20'))
  glow(1420,298,960,'#194ccc5d');glow(558,987,690,'#0b67cf2a');glow(1810,850,730,'#5924c523')
  for(let i=0;i<=W;i+=64)for(let j=0;j<=H;j+=64)oval(i,j,1,1,'#a3c6ff2b')
  for(let i=0;i<=W;i+=256)line(i,0,i,H,'#c4ddff08')
  for(let j=0;j<=H;j+=256)line(0,j,W,j,'#c4ddff08')
  // One noise plate avoids bands in the navy gradients
  const px=g.getImageData(0,0,W,H);let n=32
  for(let k=0;k<px.data.length;k+=4){n=(n*16807)%2147483647;const d=((n%6)-3)*.55;for(let q=0;q<3;q++)px.data[k+q]+=d}
  g.putImageData(px,0,0)
 })
}
function sky(t,hero=false){
 g.drawImage(background(),0,0)
 const a=t*.27
 for(let n=0;n<(hero?32:13);n++){
  const b=n*.18
  g.beginPath();g.moveTo(-60,770+100*Math.cos(a+b*.4)+n*9)
  g.bezierCurveTo(630,485+260*Math.sin(a+b*.3)+9*n,1050,1370+180*Math.cos(a-b*.25)-8*n,2050,320+290*Math.sin(a*.8-b*.3)+7*n)
  g.strokeStyle=hero?'#4f9bff28':'#548dff17';g.lineWidth=1.2;g.stroke()
 }
 for(let i=0;i<62;i++){
  let x=(i*979+t*(1+i%3)*12)%1990-10,y=50+(i*347)%970+Math.cos(i*.3+a)*30
  fade(.4+.4*Math.sin(i+t),()=>oval(x,y,1+i%2,1+i%2,i%3?C.blue:C.cyan))
 }
}
const rainbow=['#ff9e12','#ff604a','#aa6aff','#537aff','#33d5ff','#46df9c']
function cylinder(x,y,k,t,kind=0){
 offset(x,y,()=>{
  let edge=kind?['#80a5ff','#5c64ff','#9d99ff']:['#8dfbff','#22afff','#58d8ff']
  let w=219,h=72,depth=87
  glow(0,0,384,kind?'#7748ff66':'#12aaff50')
  for(let i=2;i>=0;i--){
   let top=(i-1)*(depth+31+5*Math.sin(t*1.7))-49
   offset(0,top,()=>{
    let base=grad(-w,0,w,0,[0,edge[0]],[.018,edge[1]],[.095,'#1747a8'],[.14,kind?'#44459c':'#1b73d4'],[.38,'#123274'],[.60,'#0d2149'],[.8,'#0b1742'],[.94,'#243f95'],[1,edge[2]])
    g.beginPath();g.ellipse(0,depth,w,h,0,0,PI);g.lineTo(-w,0);g.ellipse(0,0,w,h,0,PI,2*PI);g.closePath()
    g.fillStyle=base;g.fill();g.lineWidth=2.5;g.strokeStyle=edge[0];g.stroke()
    for(let n=1;n<8;n++){g.beginPath();g.ellipse(0,depth-3*n,w,h,0,0,PI);g.lineWidth=1;g.strokeStyle='#a4ecff22';g.stroke()}
    for(let n=0;n<5;n++) {let px=112+n*14,py=depth/2+h*Math.sqrt(1-(px/w)**2);oval(px,py,3.5,4.5,(t*2+n+i)%5<2?edge[0]:'#6794db84')}
    oval(0,0,w,h,grad(-180,-h,80,h,'#aceaff',edge[1],'#1646a6','#102867'),edge[0],2.8)
    oval(0,-1,w-13,h-6,null,'#edfdff80',1.5)
    oval(0,-1,w-25,h-10,grad(-w/2,-h,w/2,h,'#103e85','#144798',edge[1]),'#0d448ccc',1.5)
    if(i===0){
     for(let n=0;n<4;n++) oval(0,0,54+n*29,17+n*9,null,'#ffffff55',1)
     oval(0,0,39,13,edge[0])
     glow(0,0,117,'#b2faff44')
    }
   })
  }
 },k)
}
function orbit(x,y,w,h,tilt,t,i){
 oval(x,y,w,h,null,'#77bbef43',1.7,tilt)
 let a=t*.64+i*2.55
 for(let n=0;n<44;n++){
   const u=a-n*.017;const dx=w*Math.cos(u),dy=h*Math.sin(u),px=x+dx*Math.cos(tilt)-dy*Math.sin(tilt),py=y+dx*Math.sin(tilt)+dy*Math.cos(tilt)
   fade((1-n/44)**1.2,()=>oval(px,py,n===0?6:2,n===0?6:2,n===0?'#fff':rainbow[i+2]))
   if(!n)glow(px,py,35,rainbow[i+2]+'c0')
 }
}
function beams(t,y,k=1){
 for(let i=0;i<6;i++){
   let c=rainbow[i],dy=(i-2.5)*18
   g.beginPath(); g.moveTo(580,y+dy*.58);g.bezierCurveTo(930,y+dy*.4-120*k,1040,y+dy*2+100*k,1340,y+dy*.5)
   g.strokeStyle=c+'60';g.lineWidth=2.5;g.stroke()
   for(let j=0;j<4;j++){
     let p=(j*.25+i*.11+t*.37)%1, q=1-p
     let x=580*q**3+3*930*q*q*p+3*1040*q*p*p+1340*p**3
     let v=y+dy*.58*q**3+3*(dy*.4-120*k)*q*q*p+3*(dy*2+100*k)*q*p*p+dy*.5*p**3
     glow(x,v,28,c+'ad');oval(x,v,6,4,c)
   }
 }
}
function logo(x,y,k){offset(x,y,()=>{g.drawImage(art.mark,0,-36,54,54);abc('DBGold',67,5,39,'#f1f8ff',1.4)},k)}
function eyebrow(str,x,y,width=50){line(x,y-9,x+width,y-9,C.cyan,3);txt(str,x+width+18,y,25,C.cyan,1)}
function header(t,label,idx){
 logo(88,76,.95);line(317,46,317,93,'#7596bf76',1.6)
 txt(label,346,82,26,'#c5dcf8',.7)
 txt('演示数据',1436,80,21,'#97b4d9',.6,'right')
 code('0'+idx+'   /   06',1828,80,22,'#b4ccf2','right')
 for(let i=0;i<6;i++)box(1480+i*30,66,24,5,2,i<idx?C.cyan:'#3f6093')
}
function sub(t) {
 let q=input.find(x=>t>=x[0]-.07&&t<x[1]+.04)
 if(!q||t>144.65)return
 fade(Math.min(s(t,q[0]-.07,q[0]+.04),1-s(t,q[1]-.08,q[1]+.04)),()=>{
  let size=37, w=Math.min(1680,q[2].replace(/[a-z0-9]/ig,'x').split('').reduce((n,x)=>n+(x==='x'?.62:1),0)*size+88)
  box(960-w/2,962,w,78,18,'#020916d9','#8aaee326')
  txt(q[2],960,1014,size,'#fff',1,'center',cn,w-45)
 })
}
function intro(t){
 if(t<5.93){
  const k=enter(t,.05,1.6), delta=1-s(t,5.36,5.97)
  fade(k*delta,()=>{
   offset(1400,490+12*Math.sin(t*1.6),()=>{
    for(let j=0;j<6;j++)oval(0,125,298+j*28,112+j*12,null,'#49bef52a',2)
    cylinder(0,-12,1.26,t)
    for(let j=0;j<3;j++)orbit(0,0,379+28*j,136+j*55,-.46+j*.45,t,j)
   },.8+.23*k+.015*t)
   offset(105,0,()=>{
    fade(enter(t,.18),()=>{g.drawImage(art.mark,0,184,104,104);abc('DBGold',126,269,85,C.white,1.25)})
    let up=enter(t,.45,1)
    fade(up,()=>{txt('数据库迁移',0,471+60*(1-up),123,C.white,2.1);txt('结果看得见',0,624+60*(1-up),123,accent(0,530,694),2.1)})
    fade(enter(t,1.25),()=>{line(4,707,68,707,C.cyan,5);txt('兼容性评估   /   迁移执行   /   数据核对',94,720,33,'#b4cdec',.9)})
   })
  })
 }else{
  let u=t-5.93,k=enter(u,0,.86)
  fade(k,()=>{
   logo(88,76,.95)
   txt('商城数据库迁移',960,222,72,C.white,1.8,'center')
   beams(u,513,.95)
   cylinder(453-180*(1-k),520,.8,u)
   cylinder(1467+180*(1-k),520,.8,u,1)
   abc('MySQL',453,819,58,C.white,1.3,'center')
   txt('达梦',1467,817,56,C.white,1.5,'center')
   ;['客户','订单','商品'].forEach((z,i)=>{
    const b=enter(u,1.05+i*.25,.67)
    fade(b,()=>{let x=756+i*206;code(['120','350','80'][i],x,787+28*(1-b),42,C.cyan,'center');txt(z+'表',x,841,27,'#c9e0ff',1,'center')})
   })
  })
 }
}
function outro(t){
 let u=t-144.65
 fade(enter(u,0,.72),()=>{
  for(let i=0;i<6;i++){
   let r=770-i*30+u*18
   g.beginPath();g.arc(960,1020,r,PI,TAU);g.lineWidth=2.4
   g.strokeStyle=grad(0,330,0,1020,rainbow[i]+'83',rainbow[i]+'00');g.stroke()
  }
  glow(960,510,465,'#215cd158')
  const e=enter(u,.12,1)
  offset(960,497+50*(1-e),()=>{g.drawImage(art.mark,-411,-118,214,214);abc('DBGold',-156,53,172,C.white,1.45)},.94+.06*e)
  fade(enter(u,.58,1),()=>txt('让每一次迁移，都有据可查',960,714,53,'#d2edff',1.3,'center'))
 })
}
// Timeline keys: at, clip name, visible area [left, top, width, height] in the browser.
// The shot's first crop defines the lens ratio. Subsequent ones move its centre and width.
function camera(keys,u){
 let [a,r]=keys[0]
 for(let i=1;i<keys.length;i++){
  let [b,z]=keys[i]
  if(u<=b)return mixRect(r,z,s(u,a,b))
  a=b;r=z
 }
 return r
}
function pointer(x,y,a=1,p=0){
 fade(a,()=>{offset(x,y,()=>{
  if(p>0&&p<1){fade(1-p,()=>{oval(0,0,14+p*55,14+p*55,'#267eff3a','#1672ff',4)})}
  g.beginPath();g.moveTo(0,0);g.lineTo(5,47);g.lineTo(16,35);g.lineTo(26,53);g.lineTo(36,47);g.lineTo(26,30);g.lineTo(43,28);g.closePath()
  g.shadowColor='#06183988';g.shadowBlur=6;g.lineJoin='round';g.strokeStyle='#fff';g.lineWidth=5;g.stroke();g.fillStyle='#0a2e60';g.fill()
 },1-.17*Math.sin(PI*clip(p*2)))})
}
function shot(name,bounds,rect,extras={}){
 const {focus=[],click=[],reveal=1,tint=false,delay=0}=extras
 const [x,y,w,h]=bounds, [cx,cy,cw,ch]=rect
 const scale=w/cw, sh=h/scale
 const vx=clip(cx,0,1440-cw),vy=clip(cy+(ch-sh)/2,0,900-sh)
 const px=a=>x+(a-vx)*scale, py=b=>y+(b-vy)*scale
 // light glints on the outer edge of the display
 box(x-10,y-10,w+20,h+20,30,grad(x,y,x+w,y+h,'#ffffff4d','#7acfff16','#87a3ff26'),'#87cbff44',1.5)
 line(x+20,y-10,x+w*.46,y-10,grad(x,y,x+w*.46,y,'#b3fbff00','#b3fbffe0','#b3fbff00'),2)
 g.save();shape(x,y,w,h,21);g.clip()
 g.imageSmoothingEnabled=true;g.imageSmoothingQuality='high'
 const a=art[name]
 if(!a)throw new Error(name)
 g.drawImage(a,vx*2,vy*2,cw*2,sh*2,x,y,w,h)
 if(reveal<1){
  let dh=(1-reveal)*h
  box(x,y+h-dh,w,dh,0,'#18222c')
 }
 if(tint)box(x,y,w,h,0,tint)
 focus.forEach(([rx,ry,rw,rh,k,c='#1670ed'])=>{
  if(k<=0)return
  fade(k,()=>{
   let ax=px(rx),ay=py(ry),aw=rw*scale,ah=rh*scale
   box(ax,ay,aw,ah,Math.min(8,ah*.2),c+'0b',c,3.6)
   line(ax+9,ay+ah,ax+aw-9,ay+ah,c+'70',5)
  })
 })
 if(click.length){
  const [a,b,z]=click
  let v=s(z,-1,-.05)
  pointer(px(a)-136*(1-v),py(b)+78*(1-v),Math.min(s(z,-1.18,-.85),1-s(z,.26,.82)),ramp(z,-.08,.47))
 }
 g.restore()
}
function split(u,cat,title,desc,foot){
 const a=enter(u,0,.82)
 fade(a,()=>offset(89-45*(1-a),0,()=>{
  eyebrow(cat,2,280)
  title.forEach((v,i)=>{
    let p=enter(u,.04+i*.12,.74)
    fade(p,()=>txt(v,0,405+i*101+25*(1-p),77,i?accent(0,478,392):C.white,1.88,'left',cn,461))
  })
  let p=enter(u,.31,.78)
  fade(p,()=>{desc.forEach((v,i)=>txt(v,3,619+i*55+18*(1-p),34,'#bed1ef',.54,'left',cn,465))})
  if(foot)fade(enter(u,.74,.85),()=>{line(4,771,405,771,'#5782bc80',1.5);code(foot,3,823,25,C.cyan,'left',456)})
 }))
}
function upright(u,main,small){
 const a=enter(u,0,.65)
 fade(a,()=>{txt(main,92,195+25*(1-a),55,C.white,1.85);txt(small,1828,187+25*(1-a),29,'#b6d7fb',.7,'right')})
}
function fly(u,fn){
 let k=enter(u,.04,.8)
 fade(.12+.88*k,()=>offset(0,(1-k)*57,fn))
}
const side=(h=700)=>[590,532-h/2,1239,h]
const wide=(w=1700,h=662)=>[960-w/2,573-h/2,w,h]
const on=(u,a,b,d=.27)=>s(u,a,a+d)*(1-s(u,b-d,b))
function prep(t){
 header(t,'迁移准备',1)
 if(t<21.8){
  let u=t-12
  split(u,'连接管理',['多种数据库','集中管理'],['保存常用连接','迁移前先测试连通性'],'MySQL   →   DAMENG')
  const cam=camera([[0,[0,0,1440,900]],[2.9,[0,0,1440,900]],[4.9,[235,66,1195,688]],[6,[235,66,1195,688]],[7.14,[758,76,682,389]],[7.8,[758,76,682,389]],[8.56,[522,0,916,512]]],u)
  fly(u,()=>shot(u<7.72?'connections':'connection-test',side(740),cam,{
   focus:[[244,218,1168,94,on(u,4.6,6.2)],[1259,221,76,41,on(u,7,7.83)],[659,38,122,46,on(u,8.45,10),'#00a778']],
   click:[1300,241,u-7.57]
  }))
 }else{
  const u=t-21.8
  if(u<8.4){
   split(u,'兼容性评估',['先看风险','再做迁移'],['按对象查看检查结果','定位需要处理的字段'],'03 TABLES   /   22 CHECKS')
   const cam=camera([[0,[232,78,1199,678]],[1.55,[232,78,1199,678]],[3.8,[233,184,775,430]],[5.55,[233,184,775,430]],[7.65,[235,295,1196,680]]],u)
   fly(u,()=>shot('assessment',side(708),cam,{focus:[[439,367,309,40,on(u,3.64,5.65),'#ef8f1e'],[260,680,1139,64,on(u,7.13,8.4),'#ef8f1e']]}))
  }else{
   let d=u-8.4
   upright(d,'找到订单表里的零日期','兼容性评估     /     检查明细')
   fly(d,()=>{shot('assessment',[91,308,1738,296],[241,566,1178,201],{focus:[[260,680,1139,64,on(d,.12,5),'#ee8311']]})
    fade(enter(d,.43),()=>{
     code('orders.paid_at',159,789,45,C.orange)
     line(640,775,801,775,'#b2d1ff',3);line(801,775,782,762,'#b2d1ff',3);line(801,775,782,788,'#b2d1ff',3)
     txt('核对日期字段的转换规则',909,795,47,C.white,1.45)
    })
   })
  }
 }
}
function execute(t){
 header(t,'迁移执行',2)
 if(t<44.32){
  let u=t-35
  upright(u,'只迁移这三张表','迁移生成     /     单次迁移')
  const q=camera([[0,[230,47,1210,632]],[2.28,[230,47,1210,632]],[3.91,[230,335,606,327]],[5.1,[230,335,606,327]],[6.47,[800,274,633,329]],[7.37,[800,274,633,329]],[8.53,[641,329,792,407]]],u)
  fly(u,()=>shot('migration',wide(1305,675),q,{focus:[[256,472,568,81,on(u,2.9,5.28)],[831,405,450,75,on(u,6.3,7.62)]],click:[1353,685,u-9.17]}))
 }else if(t<48.71){
  let u=t-44.32
  split(u,'执行确认',['核对目标','确认范围'],['重建会清除原有数据','请先完成备份'],'SHOP_DEMO')
  fly(u,()=>shot('migration-confirm',[707,173,980,730],[437,239,566,422],{focus:[[452,496,536,69,on(u,.8,3.2),'#f69a14']],click:[930,625,u-4.21]}))
 }else if(t<53.54){
  let u=t-48.71
  split(u,'任务日志',['自动预检','逐表记录'],['可执行 3 张表','受阻 0 张表'],'PRECHECK   /   03 OF 03')
  fly(u,()=>shot('migration-logs',side(710),[264,285,649,374],{reveal:.18+.82*ramp(u,.52,4),focus:[[277,336,405,23,on(u,.78,3.7),'#5cf1ca']]}))
 }else{
  let u=t-53.54
  upright(u,'用一份 Excel 配置多组迁移','批量迁移     /     模板校验')
  const q=camera([[0,[233,86,1195,473]],[1.46,[233,86,1195,473]],[2.93,[242,117,746,350]],[3.89,[242,117,746,350]],[5.9,[241,239,1183,475]],[7.8,[241,239,1183,475]],[9.62,[241,160,965,381]]],u)
  fly(u,()=>shot('batch',wide(1660,672),q,{focus:[[485,207,96,36,on(u,2.11,4.12)],[262,329,1114,36,on(u,5.43,7.31)],[255,249,454,47,on(u,8.15,12),'#00af80']]}))
 }
}
function pulse(t){
 header(t,'增量同步',3)
 if(t<69.7){
  let u=t-65, a=enter(u)
  fade(a,()=>{
   txt('迁移期间，又来了一笔订单',960,235,68,C.white,1.75,'center')
   cylinder(382,545,.79,t);cylinder(1538,545,.79,t,1)
   abc('MySQL',382,848,48,C.white,1.6,'center');txt('达梦',1538,846,48,C.white,1.5,'center')
   beams(u,550,.8)
   const q=enter(u,.68,.88)
   fade(q,()=>offset(960,540+34*(1-q),()=>{
    box(-242,-133,484,266,27,grad(-222,-133,200,133,'#102f59','#08182f'),'#5ce1ff99',2)
    code('orders',-192,-64,29,C.cyan)
    txt('新增',188,-64,28,C.green,1,'right')
    line(-192,-36,192,-36,'#9ddcff36',2)
    abc('350',-192,67,72,C.white,1.5)
    txt('→',0,58,56,C.faint,1,'center')
    abc('351',189,67,72,C.cyan,1.5,'right')
   }))
  })
 }else{
  let u=t-69.7
  split(u,'增量迁移',['先做全量','再同步增量'],['检查源库日志配置','预检通过后启动同步'],'MySQL  /  BINLOG')
  let q=u<6.44?camera([[0,[232,75,1197,700]],[2,[232,75,1197,700]],[3.75,[234,298,663,381]],[4.55,[234,298,663,381]],[5.89,[554,356,886,528]]],u):camera([[6.44,[235,193,1196,696]],[8.0,[235,193,1196,696]],[9.1,[493,345,941,557]]],u)
  fly(u,()=>shot(u<6.44?'incremental':'incremental-check',side(712),q,{focus:[[256,430,180,48,on(u,2.8,4.92)],[249,654,1161,129,on(u,6.7,8.4),'#00a577']],click:u<6.44?[1229,769,u-6.3]:[1331,852,u-10.6]}))
 }
}
function monitor(t){
 header(t,'实时监控',4)
 let u=t-80.6
 if(u<4.45){
  split(u,'监控大屏',['任务进度','实时掌握'],['跟踪运行中的任务','查看传输量和速度'],'LIVE   /   1 HOUR')
  fly(u,()=>shot('dashboard',side(772),camera([[0,[0,0,1440,900]],[1.65,[0,0,1440,900]],[3.78,[0,268,969,607]]],u),{focus:[[28,458,919,38,on(u,2.5,4.4),'#53efde']]}))
 }else{
  let z=u-4.45
  const cam=camera([[0,[4,131,751,311]],[3.73,[4,131,751,311]],[5.3,[11,428,765,304]],[6.97,[11,428,765,304]],[8.28,[630,425,807,320]]],z)
  upright(z,z<4.23?'观察迁移速度的变化':'追踪同步延迟和异常',z<4.23?'速度趋势     /     近一小时':'监控大屏     /     增量任务')
  fly(z,()=>{shot('dashboard',wide(1630,667),cam,{focus:[[13,558,703,152,on(z,5.02,6.99),'#52e9e8'],[720,561,700,153,on(z,8.25,10),'#ffb866']]})
   fade(on(z,.33,3.81,.36),()=>{
    let x=286+ramp(z,.4,3.75)*1301
    line(x,443,x,728,'#95eafa90',2)
    box(x-34,438,34,294,0,grad(x-34,400,x,400,'#87efff00','#87efff19'))
   })
  })
 }
}
function records(u){
 upright(u,'逐表核对迁移前后的行数','单次迁移     /     行数对比')
 let a=enter(u,.04,.67)
 fade(a,()=>{shot('rows',[90,254,1740,431],[245,560,1170,290],{focus:[[265,785,1121,33,on(u,.76,5.4),'#02a680']]})
  let b=enter(u,.14,.7)
  const n=Math.round(350*enter(u,.47,1))
  fade(b,()=>{
   txt('订单表',140,852,51,C.white,1.6)
   code('orders',341,852,35,C.faint)
   txt('源库',623,849,38,'#c9d9f1',1)
   abc(''+n,757,857,78,C.cyan,1.65)
   let y=825
   line(960,y,1088,y,'#acdcff',3);line(1088,y,1068,y-13,'#acdcff',3);line(1088,y,1068,y+13,'#acdcff',3)
   txt('目标库',1158,849,38,'#c9d9f1',1)
   abc(''+n,1333,857,78,C.cyan,1.65)
   fade(enter(u,1.43,.5),()=>{oval(1598,828,35,35,'#16504a','#4ce9b3',2);check(1598,828,30);txt('一致',1654,846,43,C.green,1.2)})
  })
 })
}
function proof(t){
 header(t,'迁移核对',5)
 if(t<99.6){
  let u=t-95
  upright(u,'从任务中心回看执行结果','迁移记录     /     单次迁移')
  fly(u,()=>shot('history',wide(1728,665),camera([[0,[232,76,1202,460]],[2.1,[232,76,1202,460]],[3.58,[688,96,748,286]]],u),{focus:[[245,227,1165,62,on(u,.68,3.05)]],click:[1375,257,u-4.41]}))
 }else if(t<103.88){
  let u=t-99.6
  split(u,'迁移报告',['3 张表','共 550 行'],['查看来源、目标和耗时','核实每项任务的结果'],'shop_demo   →   SHOP_DEMO')
  fly(u,()=>shot('report',side(706),camera([[0,[231,72,1202,680]],[1.44,[231,72,1202,680]],[3.1,[233,335,910,510]]],u),{focus:[[245,558,578,196,on(u,2.44,4.43),'#03a882']]}))
 }else if(t<108.98){records(t-103.88)}
 else if(t<113){
  const u=t-108.98
  fade(enter(u,0,.7),()=>{
   txt('行数一致，金额也一致吗？',960,295,76,C.white,1.77,'center')
   const v=enter(u,.42,1.2)
   ;[516,1404].forEach((x,i)=>offset(x,589,()=>{
    box(-290,-129,580,258,26,grad(-260,-129,205,120,'#153563','#081731'),'#5581c3b8',2)
    code(i?'ORDERS.TOTAL_AMOUNT':'orders.total_amount',0,-43,33,i?'#bcafff':C.cyan,'center')
    line(-235,-5,235,-5,'#d9eeff33',2)
    abc(i?'¥  ?':'¥  399.00',0,89,70,C.white,1.5,'center')
    txt(i?'达梦目标库':'MySQL 商城源库',0,213,32,'#a6bfdf',1,'center')
   },.94+.06*v))
   fade(enter(u,.54),()=>{line(824,576,1096,576,'#7a96bf88',2);oval(960,576,60,60,'#112f5d','#8abfff',2);abc('?',960,602,78,C.cyan,1.1,'center')})
  })
 }else if(t<118.12){
  const u=t-113
  upright(u,'核对金额字段的精度和小数位','结构比对     /     orders')
  const cam=camera([[0,[235,185,1193,463]],[1.36,[235,185,1193,463]],[2.94,[515,323,891,347]]],u)
  fly(u,()=>shot('schema',wide(1723,663),cam,{focus:[[521,492,866,37,on(u,2.09,5.3),'#008d82']]}))
 }else{
  const u=t-118.12
  split(u,'数据比对',['逐行比对','全量内容'],['两端停写后执行','可定位缺失和字段差异'],null)
  fade(enter(u,3.43,.67),()=>{
    line(92,732,506,732,'#5782bc80',1.5)
    txt('订单金额一致',93,788,28,C.green,1)
    abc('¥ 399.00',90,870,63,C.white,1.45)
    oval(428,847,28,28,'#164948','#42eab5',2);check(428,847,23)
  })
  const cam=camera([[0,[224,37,1216,694]],[2.17,[224,37,1216,694]],[4.12,[246,193,829,472]]],u)
  fly(u,()=>shot('compare',side(693),cam,{focus:[[268,395,540,166,on(u,3.81,7),'#009f78']]}))
 }
}
function team(t){
 header(t,'查询与协作',6)
 if(t<133.61){
  const u=t-125
  upright(u,'查看最新订单的金额和状态','查询中心     /     SQL')
  const cam=camera([[0,[268,0,1172,446]],[2.3,[268,0,1172,446]],[3.8,[250,0,1190,465]],[4.3,[250,90,1190,465]],[5.78,[268,373,1172,448]],[7.77,[325,397,891,352]]],u)
  fly(u,()=>shot(u<4.12?'queryready':'query',wide(1720,670),cam,{focus:[[345,562,808,37,on(u,5.7,8.67),'#118571']],click:[1270,68,u-3.96]}))
 }else if(t<138.51){
  const u=t-133.61
  split(u,'工单管理',['提交需求','跟踪处理'],['按工单查看迁移方向','确认当前处理状态'],'MySQL   →   DAMENG')
  fly(u,()=>shot('tickets',side(674),camera([[0,[232,35,1198,652]],[2.01,[232,35,1198,652]],[3.6,[244,116,829,447]]],u),{focus:[[252,269,764,46,on(u,1.6,5.2),'#00a175']]}))
 }else{
  const u=t-138.51
  const showing=u>=3.35
  split(u,'用户管理',['分配角色','查看登录'],['管理账号的启用状态','追溯登录时间与结果'],'DBGold   /   ADMIN')
  const q=showing?[237,30,886,504]:[236,59,906,514]
  fly(u,()=>{shot(showing?'loginhistory':'users',side(694),q,{focus:showing?[[254,123,841,170,on(u,3.55,6.3)]]:[[590,136,253,223,on(u,.8,3.28)]]})})
 }
}
const cuts=[5.93,12,21.8,30.2,35,44.32,48.71,53.54,65,69.7,80.6,85.05,95,99.6,103.88,108.98,113,118.12,125,133.61,138.51,141.86,144.65]
function edit(t,captions=true){
 g.globalAlpha=1;sky(t,t<12||t>144.65||t>=65&&t<69.7)
 if(t<12)intro(t)
 else if(t<35)prep(t)
 else if(t<65)execute(t)
 else if(t<80.6)pulse(t)
 else if(t<95)monitor(t)
 else if(t<125)proof(t)
 else if(t<144.65)team(t)
 else outro(t)
 const cut=cuts.find(x=>Math.abs(x-t)<.5)
 if(cut){
  if([12,35,65,80.6,95,125,144.65].includes(cut)){
   let k=s(t,cut-.46,cut+.46)
   let x=-1410+4740*k
   g.save();g.transform(1,0,-.23,1,120,0)
   box(x-1220,0,2440,H,0,grad(x-1220,0,x+1220,0,[0,'#0a1f4e00'],[.34,'#103e8aef'],[.43,'#082655'],[.59,'#081b3b'],[.80,'#0a3885bf'],[1,'#277aff00']))
   for(let i=0;i<6;i++)line(x-50+i*24,0,x-50+i*24,H,rainbow[i]+'c0',5)
   g.restore()
  }else{
   fade(.62*(1-s(Math.abs(t-cut),0,.18)),()=>box(0,0,W,H,0,'#061327'))
  }
 }
 if(captions)sub(t)
 if(t<.5||t>149.5)fade(Math.max(1-s(t,0,.48),s(t,149.52,150)),()=>box(0,0,W,H,0,'#040a17'))
}
async function setup(){
 fontLoad();art.mark=await loadImage('assets/logo.png')
 for(let f of fs.readdirSync('assets/ui'))if(f.endsWith('.png'))art[f.slice(0,-4)]=await loadImage('assets/ui/'+f)
}
module.exports={setup,edit,canvas}
