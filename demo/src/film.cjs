// Local deterministic render. Run from demo, or use build.sh.
const fs=require('node:fs')
const path=require('node:path')
const {spawn,spawnSync}=require('node:child_process')
const {once}=require('node:events')
process.chdir(path.join(__dirname,'..'))
const ff=process.env.FFMPEG||'node_modules/@ffmpeg-installer/darwin-arm64/ffmpeg'
const fps=30, duration=150, total=fps*duration
const output='output/DBGold.mp4', web='output/DBGold-web.mp4'
const script=JSON.parse(fs.readFileSync('src/script.json'))
for(let p of ['build','build/render','output'])fs.mkdirSync(p,{recursive:true})
function run(args,quiet=false){
 const ret=spawnSync(ff,['-y','-hide_banner','-loglevel',quiet?'info':'error',...args],{encoding:'utf8'})
 if(ret.error||ret.status)throw ret.error||Error(ret.stderr)
 return ret.stderr
}
const fargs=(inp,outp)=>['-i',inp,'-map','0:v','-an','-c:v','copy',outp]
async function segment(start,end,outfile){
 const {setup,edit,canvas}=require('./draw.cjs')
 await setup()
 const av=spawn(ff,['-loglevel','error','-y','-f','rawvideo','-pix_fmt','rgba','-s','1920x1080','-r',String(fps),'-i','pipe:0','-an','-vf','scale=in_range=pc:out_range=tv:out_color_matrix=bt709,format=yuv420p','-color_primaries','bt709','-colorspace','bt709','-color_trc','bt709','-c:v','libx264','-crf','16','-preset','fast','-profile:v','high','-threads','4','-g','60','-keyint_min','15','-video_track_timescale','30000',outfile],{stdio:['pipe','inherit','inherit']})
 const complete=once(av,'close')
 for(let i=start;i<end;i++){
  edit(i/fps)
  // Wait for the pipe to consume the native buffer before rendering its next frame.
  if(!av.stdin.write(canvas.data()))await once(av.stdin,'drain')
 }
 av.stdin.end()
 let [status]=await complete
 if(status!==0)throw Error('Video encoder stopped at '+start+'/'+end)
}
async function render(){
 const jobs=Math.max(1,Math.min(8,+process.env.JOBS||5))
 const files=[]
 await Promise.all(Array.from({length:jobs},async(_,i)=>{
  const start=Math.round(i*total/jobs),end=Math.round((i+1)*total/jobs)
  const file='shot-'+i+'.mp4'
  files[i]="file '"+file+"'"
  const job=spawn(process.execPath,[__filename,'segment',start,end,'build/render/'+file],{stdio:'inherit'})
  let [code]=await once(job,'close')
  if(code!==0)throw Error('Render failed for '+file)
  console.log('完成画面',start/fps,'–',end/fps,'秒')
 }))
 fs.writeFileSync('build/render/index.txt',files.join('\n')+'\n')
 run(['-f','concat','-safe','1',...fargs('build/render/index.txt','build/video.mp4')])
}
function timing(s){
 const ms=Math.round(s*1000)
 return new Date(ms).toISOString().slice(11,23).replace('.',',')
}
function subtitles(){
 fs.writeFileSync('output/DBGold.zh-CN.srt',script.map(([a,b,str],i)=>[i+1,timing(a)+' --> '+timing(b),str,''].join('\n')).join('\n'))
}
async function artwork(){
 const {setup,edit,canvas}=require('./draw.cjs')
 await setup()
 edit(3.84,false)
 fs.writeFileSync('output/DBGold-cover.jpg',canvas.toBuffer('image/jpeg',97))
}
function webPicture(){
 run(['-i','build/video.mp4','-an','-c:v','libx264','-preset','slow','-crf','22','-threads','12','-maxrate','3700k','-bufsize','5800k','-g','60','-pix_fmt','yuv420p','-profile:v','high','-level:v','4.1','-video_track_timescale','30000','build/web.mp4'])
}
function mix(){
 // Keep the music underneath the narration, then measure the stereo mix.
 const filter='[0:a]pan=stereo|c0=c0|c1=c0,volume=-0.3dB[v];[1:a]volume=-8.5dB,afade=t=in:d=0.35,afade=t=out:st=149.20:d=0.8[m];[v][m]amix=inputs=2:normalize=0:duration=first[mix]'
 run(['-i','assets/audio/Narration.wav','-i','assets/audio/Undercurrent.wav','-filter_complex',filter,'-map','[mix]','-ar','48000','-c:a','pcm_f32le','build/mix.wav'])
 let probe=run(['-i','build/mix.wav','-af','loudnorm=I=-16:TP=-1.6:LRA=8:print_format=json','-f','null','-'],true)
 const loud=JSON.parse(probe.slice(probe.lastIndexOf('{'),probe.lastIndexOf('}')+1))
 const line='loudnorm=I=-16:TP=-1.6:LRA=8:linear=true:measured_I='+loud.input_i+':measured_TP='+loud.input_tp+':measured_LRA='+loud.input_lra+':measured_thresh='+loud.input_thresh+':offset='+loud.target_offset
 run(['-i','build/mix.wav','-af',line,'-ar','48000','-c:a','pcm_s24le','build/master.wav'])
}
function finish(){
 mix();subtitles()
 const chapters=JSON.parse(fs.readFileSync('src/chapters.json'))
 let data=[';FFMETADATA1']
 for(const [i,[start,label]] of chapters.entries()){
  const end=chapters[i+1]?.[0]??duration
  data.push('[CHAPTER]','TIMEBASE=1/1000','START='+Math.round(start*1000),'END='+Math.round(end*1000),'title='+label)
 }
 fs.writeFileSync('build/chapters.txt',data.join('\n')+'\n')
 if(!fs.existsSync('build/web.mp4')||fs.statSync('build/web.mp4').mtimeMs<fs.statSync('build/video.mp4').mtimeMs)webPicture()
 for(const [video,audioRate,destination] of [['build/video.mp4','224k',output],['build/web.mp4','160k',web]]){
  run(['-i',video,'-i','build/master.wav','-f','ffmetadata','-i','build/chapters.txt',
   '-map','0:v:0','-map','1:a:0','-map_chapters','2','-c:v','copy','-c:a','aac',
   '-b:a',audioRate,'-ar','48000','-metadata','title=DBGold ｜ 数据库迁移，结果看得见',
   '-metadata:s:a:0','language=zho','-movflags','+faststart','-t',String(duration),'build/delivery.mp4'])
  fs.renameSync('build/delivery.mp4',destination)
  console.log(destination)
 }
}
function verify(file){
 const info=run(['-nostats','-i',file,'-af','ebur128=peak=true:framelog=verbose','-f','null','-'],true)
 const stats=info.split('Summary:').pop()
 fs.writeFileSync('build/verify-'+path.basename(file)+'.txt',info)
 if(!/1920x1080/.test(info)||!/30 fps/.test(info)||!/frame=\s*4500/.test(info)||!/48000 Hz, stereo/.test(info)||!/00:02:30.0/.test(info))throw Error('请检查成片的媒体参数。')
 console.log('通过整片解码检查。1920 × 1080，4500 帧，48 kHz。',stats)
}
async function main(){
 const cmd=process.argv[2]||'all'
 if(cmd==='segment')return segment(+process.argv[3],+process.argv[4],process.argv[5])
 if(cmd==='art'||cmd==='all'||cmd==='render'){await artwork();subtitles()}
 if(cmd==='render'||cmd==='all')await render()
 if(cmd==='finish'||cmd==='all')finish()
 if(cmd==='verify'||cmd==='all'){ verify(output);verify(web) }
 if(cmd==='web-picture')webPicture()
 if(!['render','finish','art','verify','all','web-picture'].includes(cmd))throw Error('Use all, render, art, finish or verify.')
}
main().catch(e=>{console.error(e);process.exit(1)})
