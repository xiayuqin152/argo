// Real Chromium integration experiment. No production browser or service used.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import http from 'node:http';
import { execFileSync } from 'node:child_process';
import { setTimeout as sleep } from 'node:timers/promises';
import { startServer } from './server.mjs';
import { startFixture } from './fixture.mjs';
import { launchChromium, evaluate } from './chromium.mjs';

process.umask(0o077);
const root=path.resolve(new URL('.',import.meta.url).pathname), evidence=path.join(root,'evidence');
fs.mkdirSync(evidence,{recursive:true});
const runDir=fs.mkdtempSync(path.join(root,'.runs/verify-'));
const stateDir=path.join(runDir,'server');
const result={ at:new Date().toISOString(), revision:execFileSync('git',['rev-parse','HEAD'],{encoding:'utf8'}).trim(),
  environment:{platform:process.platform,arch:process.arch,node:process.version}, runDir, checks:[], measurements:{}, cleanup:[] };
const record=(name,detail={}) => { result.checks.push({name,status:'pass',...detail}); console.log(`PASS ${name}`); };
const check=(name,condition,detail={}) => { if (!condition) result.checks.push({name,status:'fail',...detail}); assert.ok(condition,name); record(name,detail); };
async function until(f,timeout=10000) { const start=Date.now(); let v; while (!(v=await f())) { if (Date.now()-start>timeout) throw new Error('Condition timed out'); await sleep(40); } return v; }
const protect=() => execFileSync('ss',['-ltnp'],{encoding:'utf8'}).split('\n').filter(l => /:(3432|6780|6768)\s/.test(l));
const beforeProtected=protect();
const fixture=await startFixture();
let backend, ui, ui2;
const allBrowsers=[];
async function start() { backend=await startServer({stateDir,fixtureURL:fixture.url}); for (const [w,b] of backend.browsers) allBrowsers.push({workspace:w,pid:b.proc.pid,profile:b.profile}); }
async function api(w,role,route,b,status=200,extra={}) {
  const c=backend.credentials[w]; const auth=role === 'viewer' ? c.viewer : c.agents[role].token;
  const r=await fetch(`${backend.origin}/w/${w}/${route}`,{method:b === undefined?'GET':'POST',headers:{Authorization:`Bearer ${auth}`,'Content-Type':'application/json',...extra},body:b === undefined?undefined:JSON.stringify(b)});
  assert.equal(r.status,status,`${w}/${route}: ${await (r.status === status ? Promise.resolve('') : r.text())}`); return r;
}
const agent=async(w,op,args={},tab,who='first',status=200) => (await api(w,who,'agent',{op,args,...(tab?{tab}:{})},status)).json();
const remote=async(t,script) => evaluate(backend.browsers.get(t.workspace).cdp,t.sessionId,script);
async function frame(w,session,ack,name) {
  const r=await api(w,'viewer','frame',{session,ack}); const png=Buffer.from(await r.arrayBuffer());
  assert.equal(png.subarray(0,8).toString('hex'),'89504e470d0a1a0a');
  if (name) fs.writeFileSync(path.join(evidence,name),png);
  return {sequence:Number(r.headers.get('X-Frame-Id')),bytes:png.length,width:png.readUInt32BE(16),height:png.readUInt32BE(20),dpr:Number(r.headers.get('X-DPR')),captureMs:Number(r.headers.get('X-Capture-Ms'))};
}
async function launchUI(name) {
  const b=await launchChromium({profile:path.join(runDir,name),logDir:runDir,name});
  allBrowsers.push({workspace:name,pid:b.proc.pid,profile:b.profile});
  const targets=await b.cdp.send('Target.getTargets'), targetId=targets.targetInfos.find(t => t.type==='page').targetId;
  const {sessionId}=await b.cdp.send('Target.attachToTarget',{targetId,flatten:true});
  const send=(m,p={}) => b.cdp.send(m,p,sessionId);
  const ev=s => evaluate(b.cdp,sessionId,s);
  await send('Page.enable');
  await send('Emulation.setDeviceMetricsOverride',{width:1100,height:900,deviceScaleFactor:2,mobile:false});
  await send('Page.navigate',{url:`${backend.origin}/w/alpha/?t=${backend.credentials.alpha.viewer}`});
  await until(() => ev('window.__viewer?.frames >= 3'));
  return {b,targetId,sessionId,send,ev};
}
async function mouse(driver,x,y) { for (const type of ['mousePressed','mouseReleased']) await driver.send('Input.dispatchMouseEvent',{type,x,y,button:'left',clickCount:1}); }
async function key(driver,key,code,vk) { for (const type of ['keyDown','keyUp']) await driver.send('Input.dispatchKeyEvent',{type,key,code,windowsVirtualKeyCode:vk}); }

try {
  await start();
  const alpha=[...backend.tabs.values()].find(t => t.workspace==='alpha'), beta=[...backend.tabs.values()].find(t => t.workspace==='beta');
  await until(() => remote(alpha,'Boolean(window.boot && window.networkResult)'));
  const browser=backend.browsers.get('alpha');
  result.environment.chromium=await browser.cdp.send('Browser.getVersion');
  check('sandbox remains enabled',!browser.args.includes('--no-sandbox'));
  const {targetId:sandboxTarget}=await browser.cdp.send('Target.createTarget',{url:'chrome://sandbox/'});
  const {sessionId:sandboxSession}=await browser.cdp.send('Target.attachToTarget',{targetId:sandboxTarget,flatten:true});
  const sandboxText=await until(async () => { const t=await evaluate(browser.cdp,sandboxSession,'document.body?.innerText'); return t?.includes('Seccomp')?t:false; });
  result.measurements.sandbox=sandboxText;
  check('Chromium sandbox diagnostic',sandboxText.includes('Yes'),{text:sandboxText});
  await browser.cdp.send('Target.closeTarget',{targetId:sandboxTarget});

  for (const [name,url,headers,status] of [
    ['missing token',`${backend.origin}/w/alpha/tabs`,{},401],
    ['wrong token',`${backend.origin}/w/alpha/tabs`,{Authorization:'Bearer '+'0'.repeat(64)},401],
    ['cross workspace token',`${backend.origin}/w/beta/tabs`,{Authorization:`Bearer ${backend.credentials.alpha.viewer}`},401],
    ['cross origin',`${backend.origin}/w/alpha/tabs`,{Authorization:`Bearer ${backend.credentials.alpha.viewer}`,Origin:'http://evil.example'},403],
  ]) { const r=await fetch(url,{headers}); check(name,r.status===status,{httpStatus:r.status}); }
  const foreignHost=await new Promise((resolve,reject) => {
    http.get(`${backend.origin}/w/alpha/tabs`,{headers:{Host:'evil.example',Authorization:`Bearer ${backend.credentials.alpha.viewer}`}},r=>{r.resume(); resolve(r.statusCode);}).on('error',reject);
  });
  check('foreign Host',foreignHost===403,{httpStatus:foreignHost});
  await api('alpha','viewer','agent',{op:'tabs'},403); record('viewer cannot invoke Agent eval/CDP');
  for (const op of ['Network.getCookies','cdp','cookies','headers']) await agent('alpha',op,{},alpha.saved.id,'first',400);
  record('unknown browser ops rejected');
  await api('alpha','viewer','attach',{tab:beta.saved.id,viewport:{width:960,height:640,dpr:2}},404); record('cross workspace tab rejected');
  await agent('alpha','eval',{script:'42',method:'Network.getCookies'},alpha.saved.id,'first',400); record('unknown Agent argument rejected');
  await agent('alpha','open',{url:'file:///etc/passwd'},undefined,'first',400); record('file URL rejected');
  const badHTTP=http.createServer(req=>req.socket.destroy());
  await new Promise(resolve=>badHTTP.listen(0,'127.0.0.1',resolve));
  try {
    const beforePages=(await browser.cdp.send('Target.getTargets')).targetInfos.filter(t=>t.type==='page').length;
    const beforeTabs=backend.tabs.size;
    await agent('alpha','open',{url:`http://127.0.0.1:${badHTTP.address().port}/`},undefined,'first',500);
    const afterPages=(await browser.cdp.send('Target.getTargets')).targetInfos.filter(t=>t.type==='page').length;
    check('failed navigation closes its own target without a ghost tab',beforePages===afterPages && backend.tabs.size===beforeTabs);
  } finally { await new Promise(resolve=>badHTTP.close(resolve)); }

  const second=(await agent('alpha','open',{url:fixture.url},undefined,'second')).tab;
  await until(() => remote(backend.tabs.get(second.id),'Boolean(window.boot)'));
  await agent('alpha','eval',{script:'history.pushState({},"","/fixture?second=1"); true'},second.id,'second');
  await until(() => JSON.parse(fs.readFileSync(path.join(stateDir,'tabs.json'))).workspaces.alpha.tabs.find(t=>t.id===second.id).url.endsWith('?second=1'));
  record('same-document navigation URL persists');
  await agent('alpha','eval',{script:'document.body.dataset.second="owned"'},alpha.saved.id,'second',403);
  await agent('alpha','close',{},alpha.saved.id,'second',403);
  const firstTabs=await agent('alpha','tabs'), secondTabs=await agent('alpha','tabs',{},undefined,'second');
  check('Agent run ownership and current-tab isolation',firstTabs.current===alpha.saved.id && secondTabs.current===second.id && firstTabs.tabs.length===1 && secondTabs.tabs.length===1);
  await agent('alpha','eval',{script:'localStorage.setItem("isolation","alpha"); localStorage.setItem("durable","persisted"); document.cookie="durable=private-test; Max-Age=3600; SameSite=Strict; path=/"; true'},alpha.saved.id);
  await agent('alpha','eval',{script:'new Promise((resolve,reject)=>{const r=indexedDB.open("fixture",1);r.onsuccess=()=>{const db=r.result;const tx=db.transaction("values","readwrite");tx.objectStore("values").put("durable-alpha","durable");tx.oncomplete=()=>{db.close();resolve(true)};tx.onerror=()=>reject(tx.error)}})'},alpha.saved.id);
  check('workspace storage isolation',await remote(beta,'localStorage.getItem("isolation")')===null);
  await api('alpha','viewer','order',{tabs:[second.id,alpha.saved.id],active:alpha.saved.id});
  const persisted=JSON.parse(fs.readFileSync(path.join(stateDir,'tabs.json')));
  check('tab id/order/url/active/workspace persisted',persisted.workspaces.alpha.tabs[0].id===second.id && persisted.workspaces.alpha.active===alpha.saved.id && persisted.workspaces.beta.tabs[0].id===beta.saved.id);

  const attach=async(dpr,tab=alpha.saved.id) => (await (await api('alpha','viewer','attach',{tab,viewport:{width:960,height:640,dpr}})).json()).session;
  let session=await attach(1);
  const one=await frame('alpha',session,0);
  session=await attach(2);
  const two=await frame('alpha',session,0,'retina-2x.png');
  const documentMetrics=await remote(alpha,'({width:innerWidth,height:innerHeight,dpr:devicePixelRatio,font:document.fonts.check(\'11px "Noto Sans CJK SC"\'),small:getComputedStyle(document.querySelector(".small")).fontSize})');
  check('real DPR1/DPR2 PNG pixels',one.width===960 && one.height===640 && two.width===1920 && two.height===1280 && documentMetrics.dpr===2,{one,two,documentMetrics});
  result.measurements.retina={one,two,documentMetrics};
  const blocked=await api('alpha','viewer','frame',{session,ack:0},409);
  const frames=backend.metrics.frames;
  await sleep(350);
  check('no ACK means no more encoded frames',backend.metrics.frames===frames,{httpStatus:blocked.status,framesBefore:frames,framesAfter:backend.metrics.frames});
  await api('alpha','viewer','visibility',{session,visible:false});
  const beforeTick=await remote(alpha,'ticks');
  await api('alpha','viewer','frame',{session,ack:two.sequence},204);
  await sleep(450);
  const afterTick=await remote(alpha,'ticks');
  check('hidden frame endpoint stops while timer continues',backend.metrics.frames===frames && afterTick>beforeTick,{beforeTick,afterTick,frames});
  await api('alpha','viewer','visibility',{session,visible:true});
  const again=await frame('alpha',session,two.sequence);
  check('ACK resumes frames',again.sequence===two.sequence+1);
  const old=session; session=await attach(2);
  await api('alpha','viewer','input',{session:old,kind:'text',text:'stale',inputId:1},409); record('replaced viewer cannot send stale-tab input');
  await api('beta','viewer','input',{session,kind:'text',text:'wrong workspace',inputId:1},409); record('cross workspace viewer session rejected');
  await api('alpha','viewer','detach',{session});

  ui=await launchUI('viewer-one');
  const entry=await remote(alpha,'(()=>{const r=document.querySelector("#entry").getBoundingClientRect();return {x:r.x+50,y:r.y+10}})()');
  const canvasRect=await ui.ev('(()=>{const r=document.querySelector("canvas").getBoundingClientRect();return {x:r.x,y:r.y}})()');
  await mouse(ui,canvasRect.x+entry.x,canvasRect.y+entry.y);
  await ui.send('Input.insertText',{text:'Latin '});
  await until(() => remote(alpha,'document.querySelector("#entry").value === "Latin "'));
  await ui.send('Input.imeSetComposition',{text:'中文输入',selectionStart:4,selectionEnd:4});
  await ui.send('Input.insertText',{text:'中文输入'});
  await until(() => remote(alpha,'document.querySelector("#entry").value === "Latin 中文输入" && inputEvents.some(e=>e.type === "compositionend")'));
  const events=await remote(alpha,'inputEvents');
  check('viewer forwards CDP Chinese composition and commits once',events.some(e=>e.type==='compositionstart') && events.some(e=>e.type==='compositionend') && events.filter(e=>e.type==='input').every(e=>e.trusted),{events,scope:'Linux Chromium CDP-generated composition; physical Mac IME untested'});
  await key(ui,'Backspace','Backspace',8);
  await until(() => remote(alpha,'document.querySelector("#entry").value === "Latin 中文输"'));
  await key(ui,'Enter','Enter',13);
  await until(() => remote(alpha,'document.querySelector("#result").textContent === "Latin 中文输"'));
  record('viewer ASCII/backspace/Enter/form');
  await agent('alpha','eval',{script:'42'},alpha.saved.id,'first',409); record('viewer takeover blocks Agent mutations');
  await until(() => ui.ev('window.__viewer.latencies.length >= 6'));
  const latency=await ui.ev('window.__viewer');
  result.measurements.viewer=latency;
  check('viewer pixel backing matches CSS x DPR',latency.pixelWidth===latency.viewport.width*2 && latency.pixelHeight===latency.viewport.height*2,{viewport:latency.viewport,width:latency.pixelWidth,height:latency.pixelHeight});
  result.measurements.scrollBefore=await remote(alpha,'({scrollY,hidden:document.hidden,focus:document.hasFocus(),height:innerHeight,dpr:devicePixelRatio,scale:visualViewport.scale,scrollHeight:document.documentElement.scrollHeight})');
  await ui.ev('window.__wheel=[]; document.addEventListener("wheel",e=>window.__wheel.push({target:e.target.id,x:e.clientX,y:e.clientY,dy:e.deltaY}),{passive:true})');
  await ui.send('Input.dispatchMouseEvent',{type:'mouseWheel',x:canvasRect.x+500,y:canvasRect.y+450,deltaX:0,deltaY:400});
  await until(() => remote(alpha,'scrollY>0'));
  const scroll={injectedCDPDeltaY:400,viewerEvents:await ui.ev('window.__wheel'),remoteEvents:await remote(alpha,'wheelEvents'),scrollY:await remote(alpha,'scrollY')};
  result.measurements.scroll=scroll; record('viewer scroll',scroll);
  await ui.ev('document.querySelector("#zoom").value="1.5"; document.querySelector("#zoom").dispatchEvent(new Event("change"))');
  await until(() => remote(alpha,'visualViewport.scale===1.5'));
  const zoomMetrics=await remote(alpha,'({dpr:devicePixelRatio,scale:visualViewport.scale,width:innerWidth,height:innerHeight})');
  check('page scale zoom retains DPR2',zoomMetrics.dpr===2,{zoomMetrics});
  await sleep(250);
  fs.writeFileSync(path.join(evidence,'viewer-2x.png'),Buffer.from((await ui.send('Page.captureScreenshot',{format:'png',fromSurface:true})).data,'base64'));
  await ui.ev('document.querySelector("#zoom").value="1"; document.querySelector("#zoom").dispatchEvent(new Event("change"))');
  await until(() => remote(alpha,'visualViewport.scale===1'));
  const uiVersion=await ui.b.cdp.send('Browser.getVersion'); result.environment.viewerChromium=uiVersion.product;

  const {targetId:cover}=await ui.b.cdp.send('Target.createTarget',{url:'about:blank'});
  const {sessionId:coverSession}=await ui.b.cdp.send('Target.attachToTarget',{targetId:cover,flatten:true});
  await ui.b.cdp.send('Page.bringToFront',{},coverSession);
  await until(() => ui.ev('document.hidden && !window.__viewer.visible'));
  await sleep(300); const hiddenFrames=backend.metrics.frames, hiddenTick=await remote(alpha,'ticks');
  await sleep(450); const laterTick=await remote(alpha,'ticks');
  check('real viewer visibilitychange stops captures while server timer runs',backend.metrics.frames===hiddenFrames && laterTick>hiddenTick,{hiddenFrames,framesAfter:backend.metrics.frames,hiddenTick,laterTick});
  await ui.send('Page.bringToFront');
  await until(() => ui.ev('!document.hidden && window.__viewer.visible'));
  await until(() => backend.metrics.frames>hiddenFrames); record('visible viewer resumes');
  await ui.b.cdp.send('Target.closeTarget',{targetId:cover});

  // Real bundled DevTools front end attaches to the exact same page target.
  const devtoolsURL=`devtools://devtools/bundled/inspector.html?ws=127.0.0.1:${browser.port}/devtools/page/${alpha.targetId}`;
  const {targetId:inspector}=await browser.cdp.send('Target.createTarget',{url:devtoolsURL});
  const {sessionId:inspectorSession}=await browser.cdp.send('Target.attachToTarget',{targetId:inspector,flatten:true});
  const devtools=await until(async () => {
    try { return await evaluate(browser.cdp,inspectorSession,'(async()=>{const SDK=await import("./core/sdk/sdk.js");const target=SDK.TargetManager.TargetManager.instance().primaryPageTarget();if(!target)return false;const info=await target.targetAgent().invoke_getTargetInfo({});const page=await target.runtimeAgent().invoke_evaluate({expression:"window.boot",returnByValue:true});return {id:info.targetInfo.targetId,frontendAlias:target.id(),boot:page.result.value,url:target.inspectedURL(),title:document.title,hasHost:!!globalThis.InspectorFrontendHost}})()'); }
    catch { return false; }
  });
  check('bundled DevTools attaches to same target',devtools.id===alpha.targetId && devtools.boot===await remote(alpha,'boot'),{devtools,serverTarget:alpha.targetId,entry:devtoolsURL});
  result.measurements.devtools={...devtools,targetId:alpha.targetId,entry:devtoolsURL};
  fs.writeFileSync(path.join(evidence,'devtools-same-target.png'),Buffer.from((await browser.cdp.send('Page.captureScreenshot',{format:'png',fromSurface:true},inspectorSession)).data,'base64'));
  await browser.cdp.send('Target.closeTarget',{targetId:inspector});

  const beforeDisconnect={boot:await remote(alpha,'boot'),ticks:await remote(alpha,'ticks'),target:alpha.targetId,profile:browser.profile,pid:browser.proc.pid};
  await api('alpha','viewer','takeover',{session:await ui.ev('window.__viewer.session'),active:true});
  result.cleanup.push(await ui.b.stop()); ui=null;
  await until(() => !alpha.viewer);
  const noViewerFrames=backend.metrics.frames;
  await agent('alpha','eval',{script:'document.querySelector("#agent").textContent="changed while viewer disconnected"; scrollTo(0,0); true'},alpha.saved.id);
  await sleep(400);
  check('disconnected viewer leaves same browser/target running and Agent can mutate DOM',await remote(alpha,'ticks')>beforeDisconnect.ticks && await remote(alpha,'boot')===beforeDisconnect.boot && backend.metrics.frames===noViewerFrames,{beforeDisconnect,afterTicks:await remote(alpha,'ticks'),frames:noViewerFrames});
  ui2=await launchUI('viewer-two');
  check('reconnect observes same target/profile and disconnected DOM changes',alpha.targetId===beforeDisconnect.target && browser.profile===beforeDisconnect.profile && browser.proc.pid===beforeDisconnect.pid && await remote(alpha,'boot')===beforeDisconnect.boot && await remote(alpha,'document.querySelector("#agent").textContent')==='changed while viewer disconnected');
  fs.writeFileSync(path.join(evidence,'reconnected-viewer.png'),Buffer.from((await ui2.send('Page.captureScreenshot',{format:'png',fromSurface:true})).data,'base64'));
  result.cleanup.push(await ui2.b.stop()); ui2=null;
  await until(() => !alpha.viewer);
  await Promise.all([
    agent('alpha','eval',{script:'document.querySelector("#entry").value=""; document.querySelector("#entry").focus(); true'},alpha.saved.id),
    agent('alpha','eval',{script:'document.querySelector("#entry").value=""; document.querySelector("#entry").focus(); true'},second.id,'second'),
  ]);
  await Promise.all([agent('alpha','type',{text:'alpha-first'},alpha.saved.id),agent('alpha','type',{text:'alpha-second'},second.id,'second')]);
  check('concurrent Agent runs type into their own exact targets',await remote(alpha,'document.querySelector("#entry").value')==='alpha-first' && await remote(backend.tabs.get(second.id),'document.querySelector("#entry").value')==='alpha-second');

  const networkRequests=fixture.requests.filter(r => r.url.includes('source=browser'));
  const addresses=execFileSync('ss',['-ltnp'],{encoding:'utf8'}).split('\n');
  const ownPorts=[Number(new URL(backend.origin).port),fixture.port,...[...backend.browsers.values()].map(b=>b.port)];
  const listeners=addresses.filter(l=>ownPorts.some(p=>new RegExp(`:${p}\\s`).test(l)));
  check('all own HTTP/CDP listeners are loopback',listeners.length===ownPorts.length && listeners.every(l=>l.includes('127.0.0.1:')),{listeners});
  check('browser network goes directly to server-side fixture',networkRequests.length>=2 && networkRequests.every(r=>r.remoteAddress==='127.0.0.1') && browser.args.includes('--no-proxy-server'),{requests:networkRequests.length,peer:'127.0.0.1',browserFlag:'--no-proxy-server'});
  result.measurements.network={requests:networkRequests,listeners,publicSite:'not exercised; no special internal-site routing'};
  result.measurements.streaming={...backend.metrics};
  const beforeRestart=JSON.parse(fs.readFileSync(path.join(stateDir,'tabs.json')));
  const oldTarget=alpha.targetId, oldBoot=await remote(alpha,'boot'), oldBrowserPid=browser.proc.pid;
  result.cleanup.push(...await backend.close()); backend=null;
  await start();
  const restored=backend.tabs.get(alpha.saved.id);
  await until(() => remote(restored,'Boolean(window.boot && window.networkResult)'));
  const afterRestart=JSON.parse(fs.readFileSync(path.join(stateDir,'tabs.json')));
  check('server restart explicitly restores tab ids/order/urls/active/workspaces',JSON.stringify(beforeRestart)===JSON.stringify(afterRestart),{tabs:afterRestart});
  check('restart reuses profile/storage and creates new JS process',backend.browsers.get('alpha').profile===browser.profile && await remote(restored,'localStorage.getItem("durable")')==='persisted' && await remote(restored,'document.cookie.includes("durable=private-test")') && restored.targetId!==oldTarget && await remote(restored,'boot')!==oldBoot && backend.browsers.get('alpha').proc.pid!==oldBrowserPid,{oldTarget,newTarget:restored.targetId,oldBoot,newBoot:await remote(restored,'boot'),profile:browser.profile});
  const durableIDB=await remote(restored,'new Promise((resolve,reject)=>{const r=indexedDB.open("fixture",1);r.onsuccess=()=>{const db=r.result;const q=db.transaction("values").objectStore("values").get("durable");q.onsuccess=()=>{db.close();resolve(q.result)};q.onerror=()=>reject(q.error)}})');
  check('restart retains server profile IndexedDB',durableIDB==='durable-alpha',{value:durableIDB});
  result.measurements.restart={tabs:afterRestart,oldTarget,newTarget:restored.targetId,oldBoot,newBoot:await remote(restored,'boot'),profile:browser.profile};
  result.uncovered=['Physical Mac Retina display quality and WAN latency','Physical macOS Chinese IME/candidate positioning, native shortcuts and accessibility','Actual gateway TLS/pinning/pairing integration','Production operational sandbox/profile hardening, popup adoption and browser crash recovery','Public internet/site compatibility; fixture is a server-side generic HTTP site'];
} catch(e) {
  result.failure={message:e.message,stack:e.stack}; console.error(e.stack); process.exitCode=1;
  const t=backend && [...backend.tabs.values()].find(t=>t.workspace==='alpha');
  if (t) result.failure.remote=await remote(t,'({value:document.querySelector("#entry")?.value,active:document.activeElement?.id,events:window.inputEvents,scrollY,hidden:document.hidden,focus:document.hasFocus(),wheel:window.wheelEvents})').catch(e=>e.message);
  if (ui) result.failure.viewer=await ui.ev('({error:document.querySelector("#error").textContent,value:document.querySelector("#ime").value,active:document.activeElement?.id,wheel:window.__wheel,stats:window.__viewer})').catch(e=>e.message);
} finally {
  if (ui) result.cleanup.push(await ui.b.stop());
  if (ui2) result.cleanup.push(await ui2.b.stop());
  if (backend) result.cleanup.push(...await backend.close());
  await fixture.close();
  await sleep(300);
  const alive=allBrowsers.filter(b=>fs.existsSync(`/proc/${b.pid}`));
  check('all recorded own browser parent PIDs exited',alive.length===0,{pids:allBrowsers.map(b=>b.pid),alive});
  check('protected service listeners unchanged',JSON.stringify(protect())===JSON.stringify(beforeProtected),{before:beforeProtected,after:protect()});
  result.cleanup.push({allRecordedBrowsers:allBrowsers,alive,fixturePort:fixture.port,fixtureClosed:!fixture.server.listening});
  for (const p of [path.join(stateDir,'profiles'),path.join(runDir,'viewer-one'),path.join(runDir,'viewer-two')]) fs.rmSync(p,{recursive:true,force:true});
  result.cleanup.push({privateTestProfilesRemoved:true,retained:'Only own logs/state/measurement receipts; no real credentials'});
  result.status=result.failure?'fail':'pass';
  fs.writeFileSync(path.join(runDir,'measurements.json'),JSON.stringify(result,null,2));
  fs.writeFileSync(path.join(evidence,'measurements.json'),JSON.stringify(result,null,2));
  console.log(`${result.status.toUpperCase()} ${result.checks.length} checks; ${path.join(evidence,'measurements.json')}`);
}
