// Private native-CLI fixtures and daemon: bounded conditions, no user terminals.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';
import { freePort } from './cdp.mjs';
import { ownedTempDir, registerProcess, registerDisposer, disposeAll } from './test-resources.mjs';
const argv=process.argv.slice(2),shots=opt(argv,'--shots','/tmp/argo-conditional-wakes');
const engine=opt(argv,'--engine','chromium');
if(!['chromium','webkit'].includes(engine))throw Error('--engine must be chromium or webkit');
fs.mkdirSync(shots,{recursive:true});
const base=ownedTempDir('argo-conditional-e2e-'),env={...process.env};
for(const k of Object.keys(env))if(/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|http_proxy$|https_proxy$|all_proxy$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$)/.test(k))delete env[k];
Object.assign(env,{HOME:`${base}/home`,XDG_CONFIG_HOME:`${base}/config`,XDG_STATE_HOME:`${base}/state`,XDG_CACHE_HOME:`${base}/cache`,XDG_DATA_HOME:`${base}/data`,XDG_RUNTIME_DIR:`${base}/runtime`,SHELL:'/bin/bash',LANG:'C.UTF-8',PATH:safePath(`${base}/bin`),LOOM_CLI_PATH:`${base}/bin`});
for(const d of [env.HOME,env.XDG_CONFIG_HOME,env.XDG_STATE_HOME,env.XDG_CACHE_HOME,env.XDG_DATA_HOME,env.XDG_RUNTIME_DIR,`${base}/bin`,`${base}/transcripts`,`${env.XDG_CONFIG_HOME}/loom`])fs.mkdirSync(d,{recursive:true});
trackTestEnv(env);
const bin=loomdBinary(argv,base),root=`${base}/project`;fs.mkdirSync(root);
const q=(s)=>`'${String(s).replaceAll("'","'\\''")}'`;
let auth,browser,closeBrowser=()=>{};
const checks=[],errors=[],sleep=(ms)=>new Promise(r=>setTimeout(r,ms));
async function until(fn,label,timeout=30000){let last;const end=Date.now()+timeout;while(Date.now()<end){try{last=await fn();if(last)return last;}catch(e){last=e.message;}await sleep(50);}throw Error(`${label}: ${JSON.stringify(last)}`);}
const api=async(method,p,body)=>{const r=await fetch(`http://127.0.0.1:${port}${p}`,{method,headers:auth,body:body===undefined?undefined:JSON.stringify(body)});if(!r.ok)throw Error(`${method} ${p}: ${r.status} ${await r.text()}`);return r.json();};
const ok=(v,label)=>{assert.ok(v,label);checks.push(label);console.log('PASS',label);};
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`,JSON.stringify({ext:false,gateway:{listen:'127.0.0.1:0'}}));
const port=await freePort(),daemonLog=fs.openSync(`${base}/daemon.log`,'a');
const start=()=>{const child=spawn(bin,['serve','--daemon','--port',String(port)],{env,stdio:['ignore',daemonLog,daemonLog]});registerProcess(child,env);return child;};
try{
 start();
 await until(()=>fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`),'private token');
 const token=execFileSync(bin,['token'],{env,encoding:'utf8'}).trim();auth={Authorization:`Bearer ${token}`,'Content-Type':'application/json'};
 await until(()=>api('GET','/api/health'),'private daemon');
 const ws=await createProjectFixture((p,b,m)=>api(m,p,b),'Conditional project',[root]);
 const exitTarget=await api('POST','/api/terminals',{ws:ws.id,cwd:root,command:['/bin/sh','-c','echo TARGET_READY; read x; exit 7']});
 const idleTarget=await api('POST','/api/terminals',{ws:ws.id,cwd:root,cols:100,rows:30});
 const source=await api('POST','/api/terminals',{ws:ws.id,cwd:root,cols:100,rows:30});
 for(const [engine,sid]of[['claude','33333333-4444-4555-8666-777777777777'],['codex','11111111-2222-4333-8444-555555555555']]){
  const transcript=`${base}/transcripts/${sid}.jsonl`;
  fs.writeFileSync(transcript,JSON.stringify(engine==='claude'?{type:'ai-title',sessionId:sid,cwd:root,aiTitle:'Conditional target'}:{type:'session_meta',payload:{id:sid,cwd:root}})+'\n');
  fs.writeFileSync(`${base}/bin/${engine}`,`#!/bin/bash
if [[ "$1" != --fixture-native ]]; then echo 'Conditional fixture 1.0'; exit 0; fi
stty -echo
exec 3>>${q(transcript)}
mark=${engine==='claude'?'❯':'›'}
st() { printf '\\033]7501;state=%s:app=${engine==='claude'?'claude-code':'codex'}\\033\\\\' "$1"; }
draw() { printf '\\033[2J\\033[HConditional fixture\\r\\n%s ' "$mark"; }
draw; st done
while IFS= read -r line; do
 printf '%s\\n' "$line" >> ${q(`${base}/${engine}-input.log`)}
 case "$line" in
 register-exit) st working; ${q(bin)} agent wake --when ${q(`terminal:${exitTarget.id} exit`)} --max 2h '复查退出' > ${q(`${base}/exit.json`)}; draw; st done ;;
 register-idle) st working; ${q(bin)} agent wake --when ${q(`terminal:${idleTarget.id} idle`)} --max 2h '复查空闲' > ${q(`${base}/idle.json`)}; draw; st done ;;
 register-timeout) st working; ${q(bin)} agent wake --when ${q(`terminal:${idleTarget.id} exit`)} --max 1s '复查超时' > ${q(`${base}/timeout.json`)}; draw; st done ;;
 register-text) st working; ${q(bin)} agent wake --when ${q(`terminal:${idleTarget.id} text:HISTORICAL_MATCH|partition registered`)} --max 2h '复查文本' > ${q(`${base}/text.json`)}; draw; st done ;;
 history) printf 'HISTORICAL_MATCH\\r\\n'; printf done > ${q(`${base}/history-output`)} ;;
 emit) printf 'partition registered\\r\\n' ;;
 work) draw; st working ;;
 ask) draw; st blocked ;;
 done) draw; st done ;;
 list) ${q(bin)} agent wake list > ${q(`${base}/list.json`)} ;;
 esac
done
`,{mode:0o755});
 }
 await api('POST',`/api/terminals/${idleTarget.id}/input`,{data:`${q(`${base}/bin/claude`)} --fixture-native\n`});
 await api('POST',`/api/terminals/${source.id}/input`,{data:`${q(`${base}/bin/codex`)} --fixture-native\n`});
 await until(async()=>['done'].includes((await api('GET',`/api/terminals/${source.id}`)).unmanaged?.state),'source native session');
 await until(async()=>(await api('GET',`/api/terminals/${idleTarget.id}`)).unmanaged?.session,'target native session');
 const input=(t,data)=>api('POST',`/api/terminals/${t.id}/input`,{data:data+'\n'});
 const receipt=async(name)=>until(()=>fs.existsSync(`${base}/${name}.json`)&&fs.statSync(`${base}/${name}.json`).size&&JSON.parse(fs.readFileSync(`${base}/${name}.json`,'utf8')),name+' receipt');
 const getWake=async(id)=>(await api('GET',`/api/terminals/${source.id}/wakes`)).items.find(it=>it.id===id);
 await input(idleTarget,'work');await until(async()=>(await api('GET',`/api/terminals/${idleTarget.id}`)).unmanaged?.state==='working','target works');
 await input(source,'register-exit');const exit=await receipt('exit');ok(exit.status==='observing'&&exit.condition.kind==='exit','CLI registration returns immediately with persisted observing record');
 await input(source,'list');const listed=await receipt('list');ok(listed.items.some(it=>it.id===exit.id),'CLI list includes conditional wake');
 const pw=await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT||'/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
 browser=await(pw.default||pw)[engine].launch({headless:true,env,...(engine==='chromium'?{executablePath:chromePath(),args:['--no-sandbox','--disable-gpu']}:{})});
 closeBrowser=registerDisposer(()=>browser.close());
 const page=await browser.newPage({viewport:{width:1440,height:1000}});page.on('pageerror',e=>errors.push(e.message));
 await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);await page.waitForFunction(()=>document.documentElement.dataset.ready==='1');await page.evaluate(id=>__loom.switchWorkspace(id),ws.id);
 await page.locator('.agent-scheduled').filter({hasText:'等待条件 1 条'}).first().click();
 const dialog=page.getByRole('dialog');await dialog.getByText(`terminal:${exitTarget.id} exit`,{exact:false}).waitFor();await dialog.getByRole('button',{name:'取消',exact:true}).click();
 await until(async()=>(await getWake(exit.id))?.status==='cancelled','cancel persisted');ok(true,'page shows the target/deadline and cancels observation');
 await dialog.getByRole('button',{name:'关闭',exact:true}).last().click();
 await input(source,'register-idle');const idle=await receipt('idle');
 await input(idleTarget,'ask');await until(async()=>(await api('GET',`/api/terminals/${idleTarget.id}`)).unmanaged?.state==='waiting','target waits for user');await sleep(1200);
 ok((await getWake(idle.id)).status==='observing','waiting for the user does not satisfy idle');
 await input(idleTarget,'done');await until(async()=>(await getWake(idle.id)).status==='delivered','idle delivery');
 ok(fs.readFileSync(`${base}/codex-input.log`,'utf8').includes('[Argo 条件] 条件已满足'),'idle event wakes the original native source with a status prefix');
 // Cooldown is shared with ordinary terminal input; the bounded result waits safely.
 await input(source,'register-timeout');const timeout=await receipt('timeout');
 const result=await until(async()=>{const v=await getWake(timeout.id);return v?.condition?.outcome==='timeout'&&v;},'bounded timeout');
 ok(['pending','delivered'].includes(result.status),'deadline creates one timeout result even when delivery is settling');
 if(result.status==='pending')await api('DELETE',`/api/terminals/${source.id}/wakes/${timeout.id}`);
 await input(idleTarget,'history');await until(()=>fs.existsSync(`${base}/history-output`),'historical target output');
 await input(source,'register-text');const text=await receipt('text');
 ok(text.condition.kind==='text'&&text.condition.since>0,'CLI accepts RE2 with spaces and records the registration boundary');
 execFileSync(bin,['stop'],{env,timeout:15000,stdio:'pipe'});start();await until(()=>api('GET','/api/health'),'daemon restored');
 await until(async()=>(await getWake(text.id))?.status==='observing','text observation restored');
 await sleep(1100);ok((await getWake(text.id)).status==='observing','restart never matches historical output');
 await input(idleTarget,'emit');
 await until(async()=>(await getWake(text.id))?.condition?.outcome==='met','new output matches RE2');
 ok(true,'output subscription resumes after daemon restart and matches later output');
 await page.reload();await page.waitForFunction(()=>document.documentElement.dataset.ready==='1');await page.evaluate(id=>__loom.switchWorkspace(id),ws.id);
 await page.screenshot({path:`${shots}/conditions.png`});ok(errors.length===0,`${engine} has no runtime errors`);
}catch(e){errors.push(e.stack);console.error(e.stack);process.exitCode=1;if(browser)await browser.contexts()[0]?.pages()[0]?.screenshot({path:`${shots}/failure.png`});}
finally{
 await disposeAll([
  ()=>closeBrowser(),
  ()=>fs.writeFileSync(`${shots}/result.json`,JSON.stringify({engine,checks,errors},null,2)),
  async()=>{
   const owned=recordOwned(env);
   try{execFileSync(bin,['stop'],{env,timeout:10000,stdio:'pipe'});}catch{/* exact private owner cleanup follows */}
   const residual=await stopOwned(owned,env);
   fs.writeFileSync(`${shots}/cleanup.json`,JSON.stringify({privateHome:env.HOME,residualPIDs:residual},null,2));
   if(residual.length)process.exitCode=1;
  },
  ()=>fs.closeSync(daemonLog),
  ()=>{if(process.exitCode)fs.copyFileSync(`${base}/daemon.log`,`${shots}/daemon-failure.log`);else if(!argv.includes('--keep'))fs.rmSync(base,{recursive:true,force:true});},
 ]);
}
