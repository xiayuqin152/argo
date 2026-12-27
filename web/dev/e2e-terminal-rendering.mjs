#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// Real xterm + loomd/ptyd geometry replay and terminal line-height regression.
// Private HOME/XDG, fake TUI (no model calls), random loopback ports and a
// private Chromium profile. Artifacts remain in ARGO_TERMINAL_ARTIFACTS.
//   node web/dev/e2e-terminal-rendering.mjs [variant] [--loomd <path>]
import {spawn,execFileSync} from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { fileURLToPath } from 'node:url';
import {freePort,connectPage,CHROME,killStarted,processStart} from './cdp.mjs';
import { trackTestEnv, loomdBinary } from './e2e-args.mjs';
const DIR=path.dirname(fileURLToPath(import.meta.url));
const REPO=path.resolve(DIR,'../..');
const scratch=process.env.ARGO_TERMINAL_ARTIFACTS || fs.mkdtempSync(path.join(os.tmpdir(),'argo-terminal-rendering-'));
fs.mkdirSync(scratch,{recursive:true});
const variant=process.argv[2]||'candidate';
const base=path.join(scratch,variant+'-'+Date.now()); fs.mkdirSync(base,{recursive:true});
const env={...process.env,HOME:base+'/home',XDG_CONFIG_HOME:base+'/config',XDG_STATE_HOME:base+'/state',XDG_CACHE_HOME:base+'/cache',XDG_RUNTIME_DIR:base+'/runtime'};
for(const k of ['http_proxy','https_proxy','HTTP_PROXY','HTTPS_PROXY','ALL_PROXY','all_proxy']) delete env[k];
for(const k of ['HOME','XDG_CONFIG_HOME','XDG_STATE_HOME','XDG_CACHE_HOME','XDG_RUNTIME_DIR']) fs.mkdirSync(env[k],{recursive:true,mode:0o700});
fs.mkdirSync(env.XDG_CONFIG_HOME+'/loom',{recursive:true}); fs.writeFileSync(env.XDG_CONFIG_HOME+'/loom/config.json','{"gateway":{"listen":"127.0.0.1:0"}}');
const bin=loomdBinary(process.argv.slice(2));
const buildEnv={...env,GOCACHE:path.join(scratch,'go-cache'),GOMODCACHE:process.env.GOMODCACHE || execFileSync('go',['env','GOMODCACHE'],{encoding:'utf8'}).trim(),GOPROXY:'off',GOSUMDB:'off',GOTOOLCHAIN:'local',GOFLAGS:'-mod=readonly'};
 const sleep=ms=>new Promise(r=>setTimeout(r,ms));
const port=await freePort(), debug=await freePort();
const out=fs.openSync(base+'/server.log','w');
trackTestEnv(env);
const serve=spawn(bin,['serve','--daemon','--port',String(port)],{env,stdio:['ignore',out,out]});
let chrome,chromeStart,page,token,term; const errors=[];const checks=[];const ownedPIDs=new Set([serve.pid]);
const ok=(v,s)=>{checks.push({pass:!!v,assertion:s});console.log(v?'PASS':'FAIL',s);if(!v)throw Error(s)};
async function until(fn){for(let i=0;i<200;i++){try{const v=await fn();if(v)return v}catch{}await sleep(100)}throw Error('timeout')}
let auth;const api=async(method,p,b)=>{const r=await fetch(`http://127.0.0.1:${port}`+p,{method,headers:auth,body:b===undefined?undefined:JSON.stringify(b)});if(!r.ok)throw Error(`${method} ${p} ${r.status}`);return r.json()};
try{
 await until(()=>fs.existsSync(env.XDG_STATE_HOME+'/loom/token'));
 token=execFileSync(bin,['token'],{env,encoding:'utf8'}).trim();auth={Authorization:'Bearer '+token,'Content-Type':'application/json'};
 await until(()=>api('GET','/api/health'));
 const status=execFileSync(bin,['status'],{env,encoding:'utf8'});for(const m of status.matchAll(/pid\s+(\d+)/g)) ownedPIDs.add(+m[1]);
 const root=base+'/project';fs.mkdirSync(root,{recursive:true});const ws=await createProjectFixture((p,b,m)=>api(m,p,b), 'Terminal private fixture', [root]);
 term=await api('POST','/api/terminals',{ws:ws.id,cwd:root,context:'root:'+root,cols:160,rows:40,command:['python3',path.join(DIR,'terminal-rendering-tui.py'),base]});
 await until(()=>fs.existsSync(base+'/ready'));
 const profile=base+'/profile';const chromeBin=process.env.LOOM_CHROME || CHROME;
 chrome=spawn(chromeBin,['--no-sandbox','--no-proxy-server','--disable-gpu',`--remote-debugging-port=${debug}`,`--user-data-dir=${profile}`,'--no-first-run','about:blank'],{env,stdio:'ignore',detached:true});chromeStart=processStart(chrome.pid);
 ownedPIDs.add(chrome.pid);
 await until(async()=> (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok);page=await connectPage(debug);
 page.on('Runtime.exceptionThrown',p=>errors.push(p.exceptionDetails.text));await page.send('Runtime.enable');await page.send('Page.enable');
 await page.send('Emulation.setDeviceMetricsOverride',{width:960,height:900,deviceScaleFactor:1,mobile:false});
 await page.send('Page.addScriptToEvaluateOnNewDocument',{source:`window.__closed=[];window.__frames=[];window.__sizes=[];const WS=window.WebSocket;window.WebSocket=class extends WS{constructor(...a){super(...a);this.addEventListener('close',e=>window.__closed.push({path:new URL(a[0]).pathname,code:e.code,reason:e.reason}));if(String(a[0]).includes('/io')){this.addEventListener('message',e=>{window.__frames.push(typeof e.data==='string'?JSON.parse(e.data):Array.from(new Uint8Array(e.data)))});const send=this.send.bind(this);this.send=x=>{if(typeof x==='string'){try{const v=JSON.parse(x);if(v.type==='resize')window.__sizes.push(v)}catch{}}return send(x)}}}}`});
 await page.send('Page.navigate',{url:`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`});
 await until(()=>page.evaluate(`!!window.__loom?.term.paneOf(${JSON.stringify(term.id)})?.opened`));await sleep(800);
 const get=()=>page.evaluate(`(()=>{const p=__loom.term.paneOf(${JSON.stringify(term.id)}),t=p.term,b=t.buffer.active;return {cols:t.cols,rows:t.rows,lines:Array.from({length:b.length},(_,i)=>b.getLine(i).translateToString(true)),flow:p.flow.stats,offset:p.flow.offset,frames:__frames,sizes:__sizes,closed:window.__closed||[],cell:t._core._renderService.dimensions.css.cell}})()`);
 const first=await get();fs.writeFileSync(base+'/initial.json',JSON.stringify(first,null,2));
 const png=await page.send('Page.captureScreenshot',{format:'png'});fs.writeFileSync(base+'/initial.png',Buffer.from(png.data,'base64'));
 const copies=first.lines.filter(l=>l.includes('需要我跑一下')).length;console.log('Initial copies',copies,'geometry',first.cols,first.rows,'sizes',first.sizes);
 ok(copies===1,'normal TUI replay has one reply after its two redraws');
 const ev=js=>page.evaluate(js);const P=`__loom.term.paneOf(${JSON.stringify(term.id)})`;
 const snapshot=async name=>{const v=await get();fs.writeFileSync(base+'/'+name+'.json',JSON.stringify(v,null,2));const png=await page.send('Page.captureScreenshot',{format:'png'});fs.writeFileSync(base+'/'+name+'.png',Buffer.from(png.data,'base64'));return v};
 const samePTY=async()=>{const v=await get(),t=await api('GET','/api/terminals/'+term.id);return v.cols===t.cols&&v.rows===t.rows};
 const rawEqual=async()=>{const v=await get();let prefix=0;const bytes=[];for(const f of v.frames){if(!Array.isArray(f)){if(f.type==='snapshot')prefix=f.prefix||0;continue}if(prefix){prefix-=f.length;continue}bytes.push(...f)}return Buffer.from(bytes).equals(fs.readFileSync(base+'/raw.bin'))};
 ok(await rawEqual(),'initial replay equals raw PTY bytes exactly (including all repeated redraws)');
 ok(await samePTY(),'FitAddon geometry equals private PTY');
 // Three actual websocket reconnects of the same pane, retaining its xterm.
 const screen0=(await get()).lines;
 for(let i=1;i<=3;i++){
   await sleep(5100);
   const before=await ev(`${P}.flow.stats.resumes`);
   await ev(`${P}.sock.ws.close()`);
   await until(()=>ev(`${P}.sock.open && ${P}.flow.stats.resumes>${before} && !${P}.syncing`));await sleep(100);
   ok(JSON.stringify((await get()).lines)===JSON.stringify(screen0),'same pane reconnect '+i+' keeps exact screen');
 }
 ok(await rawEqual(),'three resumes deliver no repeated output bytes');
 // Rebuild xterm from history which now includes the initial 160 -> 79 resize.
 await ev(`${P}.release(); ${P}.ensureOpen()`);
 await until(()=>ev(`${P}.opened && !${P}.syncing`));await sleep(200);
 const revived=await snapshot('revived');
 ok(revived.lines.filter(l=>l.includes('需要我跑一下')).length===1,'release/revive replays geometry history without stale copies');
 // Normal-buffer resize reflow preserves the original logical text.
 const logical=lines=>lines.filter(Boolean).join('');const beforeReflow=logical(revived.lines);
 for(const width of [1600,800,1440,960]){
   await page.send('Emulation.setDeviceMetricsOverride',{width,height:900,deviceScaleFactor:1,mobile:false});await sleep(250);
   ok(await samePTY(),'resize '+width+' fits its own PTY');
   ok(logical((await get()).lines)===beforeReflow,'normal buffer reflow '+width+' preserves all content');
 }
 // Native paste contains deliberate repeated lines and blank lines.
 await ev(`(()=>{const p=${P},d=new DataTransfer();d.setData('text/plain',${JSON.stringify('native 中文 paste')});p.term.textarea.dispatchEvent(new ClipboardEvent('paste',{clipboardData:d,bubbles:true,cancelable:true}))})()`);
 await sleep(200);
 ok(fs.readFileSync(base+'/input.bin','utf8').includes('native 中文 paste'),'native xterm paste delivers Chinese/English text to private PTY');
 await api('POST','/api/terminals/'+term.id+'/input',{data:'p'});await sleep(200);
 const pasted=await get();ok(pasted.lines.filter(l=>l==='LEGAL REPEAT').length===2,'legal repeated output lines and blank line are retained');
 ok(pasted.lines.some((l,i)=>l==='LEGAL REPEAT'&&pasted.lines[i+1]===''&&pasted.lines[i+2]==='LEGAL REPEAT'),'CLI blank line is preserved');
 // Alternate-screen resize/reconnect must retain both legal identical lines.
 await api('POST','/api/terminals/'+term.id+'/input',{data:'a'});await sleep(150);
 ok(await ev(`${P}.term.buffer.active.type==='alternate'`),'real alternate buffer entered');
 for(const width of [1200,960]){await page.send('Emulation.setDeviceMetricsOverride',{width,height:900,deviceScaleFactor:1,mobile:false});await sleep(150);ok((await get()).lines.filter(l=>l==='LEGIT REPEAT').length===2,'alternate screen resize '+width+' retains duplicates')}
 await sleep(5100);
 const altResumes=await ev(`${P}.flow.stats.resumes`);await ev(`${P}.sock.ws.close()`);
 await until(()=>ev(`${P}.sock.open && ${P}.flow.stats.resumes>${altResumes} && !${P}.syncing`));
 ok((await get()).lines.filter(l=>l==='LEGIT REPEAT').length===2,'alternate screen reconnect retains both legitimate identical lines');
 await ev(`${P}.release();${P}.ensureOpen()`);await until(()=>ev(`${P}.opened&&!${P}.syncing`));await sleep(150);
 ok(await ev(`${P}.term.buffer.active.type==='alternate'`) && (await get()).lines.filter(l=>l==='LEGIT REPEAT').length===2,'alternate screen release/revive reconstructs the same content');
 await api('POST','/api/terminals/'+term.id+'/input',{data:'n'});await sleep(150);
 ok(await ev(`${P}.term.buffer.active.type==='normal'`),'normal buffer restored');
 // A second real terminal creates a hidden, already open pane.
 await ev(`__loom.term.newTerminal()`);await sleep(300);
 const list=await api('GET','/api/terminals?ws='+ws.id);const shell=list.find(t=>t.id!==term.id);
 ok(!!shell,'second shell is private');
 await api('POST','/api/terminals/'+shell.id+'/input',{data:"printf '\\nSHELL 中文\\nSHELL 中文\\n\\nSHELL END\\n'\r"});await sleep(300);
 ok(await ev(`(()=>{const b=__loom.term.paneOf(${JSON.stringify(shell.id)}).term.buffer.active,l=Array.from({length:b.length},(_,i)=>b.getLine(i).translateToString(true));return l.filter(s=>s==='SHELL 中文').length===2 && l.some((s,i)=>s==='SHELL 中文'&&l[i+1]===''&&l[i+2]==='SHELL END')})()`),'ordinary private shell retains Chinese, repeated lines and blank lines');

 await api('POST','/api/terminals/'+term.id+'/input',{data:'\r\nHIDDEN 中文 output\r\n'});await sleep(200);
 await ev(`(async()=>{(await import('/js/settings.js')).openSettings('terminal')})()`);
 ok(await ev(`__loom.app.settings.termLineHeight===1`),'old settings with no lineHeight use default 1');
 ok(await ev(`(()=>{const i=document.querySelector('[data-key=termLineHeight]');i.focus();return document.activeElement===i && i.min==='0.8' && i.max==='3' && i.step==='0.05' && i.getAttribute('aria-label').includes('终端行距')})()`),'line-height control is keyboard-focusable, labelled, and bounded');
 await page.send('Input.dispatchKeyEvent',{type:'keyDown',key:'ArrowUp',code:'ArrowUp',windowsVirtualKeyCode:38});await page.send('Input.dispatchKeyEvent',{type:'keyUp',key:'ArrowUp',code:'ArrowUp',windowsVirtualKeyCode:38});
 await page.send('Input.dispatchKeyEvent',{type:'keyDown',key:'Tab',code:'Tab',windowsVirtualKeyCode:9});await page.send('Input.dispatchKeyEvent',{type:'keyUp',key:'Tab',code:'Tab',windowsVirtualKeyCode:9});await sleep(100);
 ok(await ev(`__loom.app.settings.termLineHeight===1.05`),'keyboard ArrowUp commits 1.05');
 await ev(`(()=>{const i=document.querySelector('[data-key=termLineHeight]');i.value='1.3';i.dispatchEvent(new Event('change',{bubbles:true}))})()`);
 ok(await ev(`__loom.app.settings.termLineHeight===1.3`),'settings store the requested line height');
 await snapshot('settings');
 await ev(`(async()=>{(await import('/js/settings.js')).closeSettings();__loom.term.focusTerminal(${JSON.stringify(term.id)})})()`);await sleep(300);
 ok(await ev(`${P}.term.options.lineHeight===1.3 && __loom.term.paneOf(${JSON.stringify(shell.id)}).term.options.lineHeight===1.3`),'both panes use the new line height after revealing the parked terminal');
 ok(await until(samePTY),'changed lineHeight fits private PTY after settings page closes');
 ok((await get()).lines.some(l=>l.includes('HIDDEN 中文 output')),'hidden-to-shown retained output');
 await ev(`${P}.term.select(0,0,20)`);await sleep(100);
 const selected=await snapshot('line-height-1.3-selection');
 ok(await ev(`${P}.term.hasSelection() && ${P}.term.getSelection().includes('需要我跑一下')`),'Chinese/English selection remains aligned with text');
 ok(selected.cell.height>=14*1.3,'measured xterm cell applies lineHeight 1.3');
 // Clamp both ends in the real settings control.
 await ev(`(async()=>{(await import('/js/settings.js')).openSettings('terminal')})()`);
 for(const [input,want] of [[0.5,0.8],[4,3],[1.1,1.1]]){
   await ev(`(()=>{const i=document.querySelector('[data-key=termLineHeight]');i.value=${input};i.dispatchEvent(new Event('change',{bubbles:true}))})()`);
   ok(await ev(`__loom.app.settings.termLineHeight===${want}`),'lineHeight '+input+' normalizes to '+want);
 }
 await ev(`(async()=>{(await import('/js/settings.js')).closeSettings()})()`);await sleep(300);
 await ev(`__loom.term.newTerminal()`);await sleep(300);
 const laterList=await api('GET','/api/terminals?ws='+ws.id);const laterTerm=laterList.find(t=>t.id!==term.id&&t.id!==shell.id);
 ok(await ev(`__loom.term.paneOf(${JSON.stringify(laterTerm.id)}).term.options.lineHeight===1.1`),'new terminal uses saved lineHeight');
 await ev(`__loom.term.focusTerminal(${JSON.stringify(term.id)});${P}.release();${P}.ensureOpen()`);await until(()=>ev(`${P}.opened&&!${P}.syncing`));await sleep(300);
 ok(await ev(`${P}.term.options.lineHeight===1.1`),'released terminal restores saved lineHeight');ok(await samePTY(),'revived terminal fits private PTY');
 // Refresh proves global settings restore rather than control-local state.
 // The old page answers until it unloads: mark it, and wait for a page without the mark.
 await ev(`window.__preReload=1`);await page.send('Page.reload');await until(()=>ev(`!window.__preReload && !!window.__loom?.term.paneOf(${JSON.stringify(term.id)})?.opened && !${P}.syncing`));await sleep(300);
 ok(await ev(`__loom.app.settings.termLineHeight===1.1 && ${P}.term.options.lineHeight===1.1`),'refresh restores global lineHeight');
 // Close and reopen the actual browser with the same private profile.
 // The browser may drop the CDP socket before it answers Browser.close; that close is the expected outcome.
 await page.send('Browser.close').catch(e=>{if(e.message!=='CDP 连接已关闭')throw e});page.close();await sleep(500);
 killStarted(chrome.pid,chromeStart,'SIGKILL',{group:true});
 const reopenedDebug=await freePort();
 chrome=spawn(chromeBin,['--no-sandbox','--no-proxy-server','--disable-gpu',`--remote-debugging-port=${reopenedDebug}`,`--user-data-dir=${profile}`,'--no-first-run','about:blank'],{env,stdio:'ignore',detached:true});chromeStart=processStart(chrome.pid);
 ownedPIDs.add(chrome.pid);
 await until(async()=> (await fetch(`http://127.0.0.1:${reopenedDebug}/json/version`)).ok);page=await connectPage(reopenedDebug);
 await page.send('Page.enable');await page.send('Runtime.enable');page.on('Runtime.exceptionThrown',p=>errors.push(p.exceptionDetails.text));
 await page.send('Emulation.setDeviceMetricsOverride',{width:960,height:900,deviceScaleFactor:1,mobile:false});
 await page.send('Page.navigate',{url:`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`});
 await until(()=>ev(`!!window.__loom?.term.paneOf(${JSON.stringify(term.id)})?.opened && !${P}.syncing`));
 await ev('window.__frames=[];window.__sizes=[]');await sleep(300);
 ok(await ev(`__loom.app.settings.termLineHeight===1.1 && ${P}.term.options.lineHeight===1.1`),'browser close/reopen restores the global lineHeight');
 const final=await snapshot('final');ok(final.lines.filter(l=>l.includes('需要我跑一下')).length===1,'all replay/resize/settings transitions retain one TUI reply');
 await snapshot('reopened');
 ok(final.lines.filter(l=>l==='LEGAL REPEAT').length===2,'legal duplicates survive release/revive and refresh');ok(await samePTY(),'final xterm dimensions equal private PTY');
 for(const t of await api('GET','/api/terminals?ws='+ws.id)) if(t.id!==term.id) await api('DELETE','/api/terminals/'+t.id);
 ok(errors.length===0,'no browser runtime exceptions');

} catch(e){errors.push(e.stack);console.error(e.message);try{fs.writeFileSync(base+'/failure-screen.json',JSON.stringify(await page.evaluate(`(()=>{const p=__loom.term.paneOf(${JSON.stringify(term.id)}),b=p.term.buffer.active;return {state:p.sock.state,syncing:p.syncing,offset:p.flow.offset,end:p.flow.replayEnd,lines:Array.from({length:b.length},(_,i)=>b.getLine(i).translateToString(true))}})()`),null,2))}catch{}process.exitCode=1}
finally{
 fs.writeFileSync(base+'/result.json',JSON.stringify({variant,checks,errors},null,2));
 page?.close();if(chrome){killStarted(chrome.pid,chromeStart,'SIGKILL',{group:true});await sleep(300)}
 if(token&&term)try{for(const t of await api('GET','/api/terminals')) await api('DELETE','/api/terminals/'+t.id)}catch{}
 try{execFileSync(bin,['stop'],{env,timeout:10000,stdio:'pipe'})}catch{}
 try{const s=execFileSync(bin,['status'],{env,encoding:'utf8'});const m=s.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);if(m)process.kill(+m[1],'SIGTERM')}catch{}
 await sleep(400);fs.rmSync(base+'/profile',{recursive:true,force:true});const residue=[...ownedPIDs].filter(pid=>{try{return fs.readFileSync('/proc/'+pid+'/stat','utf8').split(') ')[1][0]!=='Z'}catch{return false}});fs.writeFileSync(base+'/cleanup.json',JSON.stringify({ownedPIDs:[...ownedPIDs],liveResidualPIDs:residue,profileRemoved:!fs.existsSync(base+'/profile')},null,2));if(residue.length)process.exitCode=1;
 console.log('Artifacts:',base);
}
