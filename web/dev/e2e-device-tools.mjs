#!/usr/bin/env node
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
const pw = (await import(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs')).default;

const dir=path.dirname(fileURLToPath(import.meta.url));
const engineAt=process.argv.indexOf('--engine');
const engines=process.argv.includes('--both')?['chromium','webkit']:[engineAt<0?'chromium':process.argv[engineAt+1]];
if(!engines.every(e=>['chromium','webkit'].includes(e)))throw Error('--engine requires chromium|webkit');
for(const engine of engines){
 const home=fs.mkdtempSync(path.join(os.tmpdir(),'argo-tools-e2e-'));const roots=seed(home);
 const proc=spawn(process.execPath,[path.join(dir,'mock.mjs'),'--home',home,'--fast'],{stdio:['ignore','pipe','inherit']});
 let browser;
 try{
  const info=await new Promise((resolve,reject)=>{let output='';const timer=setTimeout(()=>reject(new Error('mock timeout')),15000);proc.stdout.on('data',d=>{output+=d;const m=output.match(/LOOM_MOCK (.*)/);if(m){clearTimeout(timer);resolve(JSON.parse(m[1]));}});proc.on('exit',c=>reject(new Error('mock exit '+c)));});
  await fetch(`http://127.0.0.1:${info.port}/api/projects`,{method:'POST',headers:{Authorization:'Bearer '+info.token,'Content-Type':'application/json'},body:JSON.stringify({name:'Tools',path:roots.container})});
  browser=engine==='webkit'?await pw.webkit.launch({headless:true}):await pw.chromium.launch({headless:true,executablePath:process.env.LOOM_CHROME||path.join(os.homedir(),'.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),args:['--no-sandbox']});
  const context=await browser.newContext();
  await context.addInitScript(()=>{
   window.__toolPosts=[];
   window.webkit={messageHandlers:{loom:{postMessage(message){if(message.type==='deviceTools'){window.__toolPosts.push(message);window.__deviceReply(message);}}}}};
   window.loom={shell:{build:3700,caps:['device.tools']}};
  });
  const page=await context.newPage();const errors=[];let remoteRequests=0;let failCheck=false;let failRemoteInstall=false;const remoteWrites=[];
  page.on('pageerror',e=>errors.push(String(e)));
  page.on('request',r=>{if(new URL(r.url()).pathname.startsWith('/api/device-tools'))remoteRequests++;});
  const remoteTool={id:'ios-screenshot',platform:'ios',version:'11.52.1',source:'missing',enabled:true,configuredPath:''};
  await page.route('**/api/device-tools**',async route=>{
   const request=route.request();const method=request.method();
   if(method!=='GET'){
    const body=request.postDataJSON();remoteWrites.push({method,body});
    if(body?.id!=='ios-screenshot'){await route.fulfill({status:400,json:{error:'wrong execution host tool'}});return;}
    if(method==='POST'){
     if(failRemoteInstall){await route.fulfill({status:502,json:{error:'截图依赖下载失败，原环境保留'}});return;}
     remoteTool.source='managed';remoteTool.path='/private/host/pymobiledevice3/bin/python3';
    }else{remoteTool.enabled=body.enabled;remoteTool.configuredPath=body.path;remoteTool.source=body.path?'configured':'managed';remoteTool.path=body.path||'/private/host/pymobiledevice3/bin/python3';}
   }
   await route.fulfill({json:{tools:[remoteTool]}});
  });
  const tools=[{id:'adb',platform:'android',version:'37.0.1',source:'bundled',path:'/Applications/Argo.app/Contents/Resources/device-tools/platform-tools/adb',enabled:true,configuredPath:'',updateAvailable:false},{id:'usbmux',platform:'ios',version:'0.1.0',source:'builtin',enabled:true}];
  await context.exposeBinding('__deviceReply',async(_source,m)=>{
   let error,result;
   if(m.op==='check'&&failCheck)error='官方清单不可达';
   else{
    if(m.op==='check'){tools[0].latestVersion='37.0.3';tools[0].updateAvailable=tools[0].version!=='37.0.3';}
    if(m.op==='update'){tools[0].version='37.0.3';tools[0].source='managed';tools[0].updateAvailable=false;}
    if(m.op==='configure'){const t=tools.find(t=>t.id===m.config.id);t.enabled=m.config.enabled;t.configuredPath=m.config.path;}
    result={tools,checked:m.op==='check',checkError:''};
   }
   await page.evaluate(detail=>window.dispatchEvent(new CustomEvent('loom:native',{detail})),{type:'deviceTools',id:m.id,result,error});
  });
  await page.goto(info.url);await page.waitForFunction(()=>document.documentElement.dataset.ready==='1');
  await page.evaluate(()=>window.loom.command('settingsPanel'));
  await page.locator('.settings-nav [data-cat="browser"]').click();
  const adb=page.locator('[data-tool="adb"]');
  await adb.getByText(/随 App 内置/).waitFor();
  await page.locator('.device-tools').getByRole('button',{name:'检查更新',exact:true}).click();
  await adb.getByRole('button',{name:'更新并重启 ADB'}).click();
  await adb.getByText(/Argo 托管 · 37.0.3/).waitFor();
  await adb.getByRole('button',{name:'已启用 · 点此禁用'}).click();
  await adb.getByRole('button',{name:'启用',exact:true}).waitFor();
  await adb.getByRole('button',{name:'启用',exact:true}).click();
  await adb.getByRole('button',{name:'已启用 · 点此禁用'}).waitFor();
  await adb.getByRole('textbox').fill('/custom/adb');
  await adb.getByRole('button',{name:'保存路径'}).click();
  await page.waitForFunction(()=>window.__toolPosts.some(m=>m.op==='configure'&&m.config.path==='/custom/adb'));
  failCheck=true;
  await page.locator('.device-tools').getByRole('button',{name:'检查更新',exact:true}).click();
  await page.locator('.device-tools [role="status"]').getByText(/官方清单不可达/).waitFor();
  assert.equal(await page.locator('.device-tools').getByRole('button',{name:'检查更新',exact:true}).isEnabled(),true);
  assert.equal(remoteWrites.length,0,'Mac ADB/USB actions must never write the execution host');
  const executor=page.locator('.ios-screenshot-tools');
  await executor.getByRole('button',{name:'安装截图工具',exact:true}).waitFor();
  const nativeBefore=await page.evaluate(()=>window.__toolPosts.length);
  await executor.getByRole('button',{name:'安装截图工具',exact:true}).click();
  await executor.getByText(/Argo 托管 · 11.52.1/).waitFor();
  assert.equal(await page.evaluate(()=>window.__toolPosts.length),nativeBefore,'execution host install must not use the Mac bridge');
  assert.deepEqual(remoteWrites[0],{method:'POST',body:{id:'ios-screenshot'}});
  await executor.getByRole('textbox').fill('/private/host/custom-python');
  await executor.getByRole('button',{name:'保存路径',exact:true}).click();
  await executor.getByText(/自定义环境 · 11.52.1/).waitFor();
  assert.ok(remoteWrites.some(r=>r.method==='PUT'&&r.body.path==='/private/host/custom-python'));
  failRemoteInstall=true;
  await executor.getByRole('button',{name:'重新安装截图工具',exact:true}).click();
  await executor.locator('[role="status"]').getByText(/原环境保留/).waitFor();
  assert.equal(await executor.getByRole('button',{name:'重新安装截图工具',exact:true}).isEnabled(),true);
  assert.ok(remoteRequests>0);
  assert.deepEqual(errors,[]);
  console.log(`${engine}: native ADB/USB authority, host screenshot install/configure, independent paths and error recovery passed`);
 }finally{await browser?.close();await new Promise(resolve=>{if(proc.exitCode!==null||proc.signalCode!==null)resolve();else{proc.once('exit',resolve);proc.kill('SIGKILL');}});fs.rmSync(home,{recursive:true,force:true});}
}
