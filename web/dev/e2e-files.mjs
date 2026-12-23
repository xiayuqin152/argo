#!/usr/bin/env node
// Real daemon + Chromium acceptance in private HOME/XDG: files, search, tabs, rename.
import {spawn,execFileSync} from 'node:child_process';
import fs from 'node:fs';import os from 'node:os';import path from 'node:path';
import {freePort,connectPage} from './cdp.mjs';
import {recordOwned,stopOwned,trackTestEnv,loomdBinary,chromePath,shotsDir} from './e2e-args.mjs';
import {createProjectFixture} from './project-fixture.mjs';
const argv=process.argv.slice(2),shots=shotsDir(argv,'/tmp/argo-files-shots');
const root=fs.mkdtempSync('/tmp/argo-files-e2e-'), env={...process.env,HOME:root+'/home',XDG_CONFIG_HOME:root+'/config',XDG_STATE_HOME:root+'/state',XDG_CACHE_HOME:root+'/cache',XDG_RUNTIME_DIR:root+'/runtime'};
for(const p of ['home','config','state','cache','runtime','project/docs','other','project/.claude'])fs.mkdirSync(root+'/'+p,{recursive:true});
for(const k of Object.keys(env))if(/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$|http_proxy$|https_proxy$|all_proxy$)/.test(k))delete env[k];
trackTestEnv(env);
fs.writeFileSync(root+'/project/README.md','# File panel test\n\nMarkdown opens in an Argo tab.\n');fs.writeFileSync(root+'/project/docs/test.go','package demo\n// 找到资源 NEEDLE_123\n');fs.writeFileSync(root+'/project/.claude/config.json','{}');fs.writeFileSync(root+'/other/other.txt','other-workspace');
const port=await freePort(),debug=await freePort(),bin=loomdBinary(argv,root),log=fs.openSync(root+'/server.log','w');const serve=spawn(bin,['serve','--local','--daemon','--port',String(port)],{env,stdio:['ignore',log,log]});
let page,chrome;const errors=[],requests=[];const sleep=ms=>new Promise(r=>setTimeout(r,ms));const until=async(fn,msg)=>{for(let i=0;i<200;i++){try{const v=await fn();if(v)return v;}catch{}await sleep(60);}throw Error('timeout '+msg)};const ok=(x,msg)=>{if(!x)throw Error(msg);console.log('PASS',msg)};
try{
 await until(()=>fs.existsSync(root+'/state/loom/token'),'token');const token=fs.readFileSync(root+'/state/loom/token','utf8').trim(),headers={Authorization:'Bearer '+token,'Content-Type':'application/json'};const api=async(p,b,method='POST')=>{const r=await fetch('http://127.0.0.1:'+port+p,{method,headers,body:JSON.stringify(b)});if(!r.ok)throw Error(await r.text());return r.json()};
 await until(async()=>{try{return(await fetch('http://127.0.0.1:'+port+'/api/health',{headers})).ok}catch{return false}},'serve ready');
 const ws=await createProjectFixture(api,'files',[root+'/project']),other=await createProjectFixture(api,'other',[root+'/other']);
 chrome=spawn(chromePath(),['--no-sandbox','--no-proxy-server','--disable-gpu','--remote-debugging-port='+debug,'--user-data-dir='+root+'/profile','about:blank'],{env,stdio:'ignore'});await until(async()=>{try{return(await fetch('http://127.0.0.1:'+debug+'/json/version')).ok}catch{return false}},'chrome');page=await connectPage(debug);await page.send('Runtime.enable');await page.send('Page.enable');await page.send('Network.enable');page.on('Runtime.exceptionThrown',x=>errors.push(x.exceptionDetails.exception?.description||x.exceptionDetails.text));page.on('Network.requestWillBeSent',x=>requests.push(x.request.url));
 await page.send('Emulation.setDeviceMetricsOverride',{width:1440,height:900,deviceScaleFactor:1,mobile:false});await page.send('Page.navigate',{url:'http://127.0.0.1:'+port+'/?t='+token});const ev=s=>page.evaluate(s);
 await until(()=>ev("document.documentElement.dataset.ready==='1'"),'app ready');await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);await until(()=>ev("!!document.querySelector('#files .files-row')"),'file rows');
 ok(await ev("!document.querySelector('#files').hidden && !document.querySelector('#code iframe')"),'default files panel does not launch VS Code');
 ok(await ev("[...document.querySelectorAll('.files-row')].some(e=>e.textContent.includes('.claude'))"),'hidden project directories visible');
 // The Markdown editor opens source first (the rich-editor requirement).
 // Select its preview explicitly; keep the rendered-content assertion below.
 await ev("[...document.querySelectorAll('.files-row')].find(e=>e.textContent.includes('README.md')).click()");
 await until(()=>ev("!!document.querySelector('.file-source-input')"),'markdown source');
 await ev("[...document.querySelectorAll('.file-actions button')].find(b=>b.textContent==='预览 Markdown').click()");
 await until(()=>ev("!!document.querySelector('.file-markdown')"),'markdown');
 ok(await ev("document.querySelector('.file-markdown').textContent.includes('Markdown opens') && !document.querySelector('#code iframe')"),'Markdown in tab without VS Code');
 await ev("[...document.querySelectorAll('.files-row')].find(e=>e.textContent.includes('README.md')).click()");ok(await ev("document.querySelectorAll('.file-view-pane').length===1"),'reopen focuses same file tab');
 await ev("[...document.querySelectorAll('.files-row')].find(e=>e.textContent.trim()==='docs').click()");await until(()=>ev("[...document.querySelectorAll('.files-row')].some(e=>e.textContent.includes('test.go'))"),'expand docs');
 await ev("[...document.querySelectorAll('.files-row')].find(e=>e.textContent.includes('test.go')).click()");await until(()=>ev("[...document.querySelectorAll('.file-view-pane')].some(e=>e.textContent.includes('找到资源'))"),'source tab');
 await ev("document.querySelector('.files-search').value='test.go';document.querySelector('.files-search').dispatchEvent(new Event('input'))");await until(()=>ev("document.querySelectorAll('.files-hit').length===1"),'name search');ok(true,'name search works');
 await ev("document.querySelectorAll('.files-mode button')[1].click();document.querySelector('.files-search').value='NEEDLE_123';document.querySelector('.files-search').dispatchEvent(new Event('input'))");await until(()=>ev("!!document.querySelector('.files-snippet')"),'body search');ok(await ev("document.querySelector('.files-snippet').textContent.includes('找到资源')"),'content search and Chinese snippet');await ev("document.querySelector('.files-hit').click()");
 const reader = '__loom.term.focusedPane()';
 const current = reader + '?.activeDocument?.code';
 await until(()=>ev(`${current}?.location().line===2 && ${current}.pane.file.path.endsWith('/docs/test.go')`),'body match positioned on line 2');
 ok(await ev(`${reader}.files.size===1 && document.querySelectorAll('.file-view-pane').length===1`),'search result reuses the preview');
 await ev('window.__beforeFileReload = true');
 await page.send('Page.reload');
 await until(()=>ev(`!window.__beforeFileReload && document.documentElement.dataset.ready==='1' && ${current}?.pane.file.path.endsWith('/docs/test.go')`),'restore file preview');
 ok(await ev(`${reader}.files.size===1`),'only the most recent preview restored after reload');
 await ev(`__loom.switchWorkspace(${JSON.stringify(other.id)})`);await until(()=>ev("[...document.querySelectorAll('.files-row')].some(e=>e.textContent.includes('other.txt'))"),'switch scope');ok(await ev("![...document.querySelectorAll('.files-row')].some(e=>e.textContent.includes('README.md'))"),'workspace switch changes file scope');
 await ev("[...document.querySelectorAll('.sb-nav-item')].find(e=>e.textContent.includes('历史会话')).click()");await until(()=>ev("!!document.querySelector('.ahp-search') && document.querySelector('.right-panel-tab[data-panel=\"history\"]')?.getAttribute('aria-selected')==='true'"),'history nav');ok(true,'history search has sidebar entry');await ev("document.querySelector('#files button[aria-label=\"收起右侧面板\"]').click()");
 await page.send('Emulation.setDeviceMetricsOverride',{width:1000,height:780,deviceScaleFactor:1,mobile:false});await sleep(150);ok(await ev("document.documentElement.scrollWidth<=innerWidth"),'1000px no horizontal overflow');
 await page.send('Emulation.setDeviceMetricsOverride',{width:1440,height:900,deviceScaleFactor:1,mobile:false});await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);await sleep(200);const shot=await page.send('Page.captureScreenshot',{format:'png'});fs.writeFileSync(path.join(shots,'files.png'),Buffer.from(shot.data,'base64'));
 
 // Double-click the visible workspace label, commit, then cancel another edit.
 const doubleName = async (id) => {
   for (let clickCount=1;clickCount<=2;clickCount++) {
     const box=await ev(`(() => {const r=document.querySelector('.ws-row[data-ws="${id}"] .ws-identity');const b=r.getBoundingClientRect();return{x:b.x+Math.min(30,b.width/2),y:b.y+b.height/2};})()`);
     await page.send('Input.dispatchMouseEvent',{type:'mousePressed',button:'left',clickCount,...box});
     await page.send('Input.dispatchMouseEvent',{type:'mouseReleased',button:'left',clickCount,...box});
     await sleep(80);
   }
 };
 await doubleName(ws.id);
 await until(()=>ev("!!document.querySelector('.ws-rename')"),'double-click current workspace');
 await ev("document.querySelector('.ws-rename').value='中文改名';document.querySelector('.ws-rename').dispatchEvent(new Event('input',{bubbles:true}));document.querySelector('.ws-rename').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}))");
 await until(()=>ev(`__loom.app.workspaces.find(w=>w.id===${JSON.stringify(ws.id)}).name==='中文改名' && !document.querySelector('.ws-rename')`),'rename saved');
 ok(true,'double-click workspace saves Chinese name');
 await doubleName(other.id);
 await until(()=>ev("!!document.querySelector('.ws-rename')"),'double-click inactive workspace');
 await ev("document.querySelector('.ws-rename').value='cancelled';document.querySelector('.ws-rename').dispatchEvent(new Event('input',{bubbles:true}));document.querySelector('.ws-rename').dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}))");
 await until(()=>ev("!document.querySelector('.ws-rename')"),'rename cancelled');
 ok(await ev(`__loom.app.workspaces.find(w=>w.id===${JSON.stringify(other.id)}).name==='other'`),'inactive workspace double-click and Escape cancel');
 await page.send('Page.reload');await sleep(150);await until(()=>ev("document.documentElement.dataset.ready==='1'"),'rename reload');
 ok(await ev(`__loom.app.workspaces.find(w=>w.id===${JSON.stringify(ws.id)}).name==='中文改名'`),'workspace name persists after reload');
 // The CLI's ui open command must use a file tab without booting VS Code.
 await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
 const cliOpen=new Promise((resolve,reject)=>{const p=spawn(bin,['cli','ui','open',root+'/project/docs/test.go:2'],{env,stdio:['ignore','pipe','pipe']});let out='';p.stdout.on('data',d=>out+=d);p.stderr.on('data',d=>out+=d);p.on('exit',c=>c===0?resolve(out):reject(Error('ui open '+c+' '+out)));p.on('error',reject);});
 await cliOpen;
 await until(()=>ev(`${current}?.location().line===2 && ${current}.pane.file.path.endsWith('/docs/test.go')`),'CLI opens file tab');
 ok(true,'argo-cli ui open uses Argo file tab');
 ok(!requests.some(u=>u.includes('/api/vscode/url')),'no VS Code boot API while using files');ok(errors.length===0,'no JavaScript errors '+JSON.stringify(errors));console.log('ALL FILE CHECKS PASSED',root);
 ok(await ev("document.querySelectorAll('#statusbar .ports, #statusbar > .channels').length===1"),'one combined port and channel status entry');
} finally {try{page?.close()}catch{};await stopOwned(recordOwned(env),env);try{serve.kill()}catch{};try{chrome?.kill()}catch{};if(!argv.includes('--keep'))fs.rmSync(root,{recursive:true,force:true});}
