// One real SSE regression: owner Agent closes an attached, non-takeover tab.
import assert from 'node:assert/strict';
import { createHook } from 'node:async_hooks';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { startServer } from './server.mjs';
import { startFixture } from './fixture.mjs';

process.umask(0o077);
const root=path.resolve(new URL('.',import.meta.url).pathname);
fs.mkdirSync(path.join(root,'.runs'),{recursive:true,mode:0o700});
const runDir=fs.mkdtempSync(path.join(root,'.runs/presence-close-'));
const result={at:new Date().toISOString(),command:'node prototypes/browser-server/verify-presence-close.mjs',scope:'one real SSE; no DPR/input/full-matrix or user browser access'};
const timers=new WeakMap(), destroyed=new Set();
const hook=createHook({
  init(id,type,_parent,resource) { if (type === 'Timeout') timers.set(resource,id); },
  destroy(id) { destroyed.add(id); },
});
async function until(f) {
  const start=performance.now();
  while (!f()) { if (performance.now()-start>5000) throw new Error('SSE close condition timed out'); await sleep(20); }
}
let backend, fixture, presenceRequest, serverPresence;
try {
  fixture=await startFixture();
  backend=await startServer({stateDir:runDir,fixtureURL:fixture.url});
  const t=[...backend.tabs.values()].find(t=>t.workspace==='alpha');
  const c=backend.credentials.alpha;
  const api=async(route,credential,value) => {
    const r=await fetch(`${backend.origin}/w/alpha/${route}`,{
      method:value === undefined?'GET':'POST',
      headers:{Authorization:`Bearer ${credential}`,'Content-Type':'application/json'},
      body:value === undefined?undefined:JSON.stringify(value),
    });
    assert.equal(r.status,200,`${route}: HTTP ${r.status}`); return r.json();
  };
  const {session}=await api('attach',c.viewer,{tab:t.saved.id,viewport:{width:960,height:640,dpr:1}});
  const owner=backend.sessions.get(session);
  assert.equal(owner.takeover,false);
  let received='', eof=false, closed=false;
  hook.enable();
  await new Promise((resolve,reject) => {
    presenceRequest=http.get(`${backend.origin}/w/alpha/presence?session=${session}`,{headers:{Authorization:`Bearer ${c.viewer}`}},res=>{
      if (res.statusCode !== 200) { res.resume(); reject(new Error(`presence: HTTP ${res.statusCode}`)); return; }
      res.setEncoding('utf8');
      res.on('data',chunk=>{received+=chunk;});
      res.once('end',()=>{eof=true;}); res.once('close',()=>{closed=true;});
      res.once('error',reject); resolve();
    });
    presenceRequest.once('error',reject);
  });
  await until(()=>received.includes(': connected\n\n') && received.includes(': presence\n\n'));
  serverPresence=owner.presence;
  const heartbeat=timers.get(owner.heartbeat);
  assert.notEqual(heartbeat,undefined);
  const count=()=>received.split(': presence\n\n').length-1;
  const before=count();
  await api('agent',c.agents.first.token,{op:'close',tab:t.saved.id,args:{}});
  await until(()=>eof && closed && destroyed.has(heartbeat));
  assert.equal(serverPresence.writableEnded,true);
  assert.equal(serverPresence.destroyed,true);
  assert.equal(backend.sessions.has(session),false);
  assert.equal(t.viewer,null);
  assert.equal(owner.presence,null); assert.equal(owner.heartbeat,null);
  assert.equal(owner.visible,false); assert.equal(owner.takeover,false);
  assert.equal(backend.tabs.has(t.saved.id),false);
  assert.ok(!(await api('tabs',c.viewer)).tabs.some(tab=>tab.id===t.saved.id));
  const saved=JSON.parse(fs.readFileSync(path.join(runDir,'tabs.json'))).workspaces.alpha;
  assert.ok(!saved.tabs.some(tab=>tab.id===t.saved.id));
  assert.ok(!Object.values(saved.current).includes(t.saved.id));
  const targets=await backend.browsers.get('alpha').cdp.send('Target.getTargets');
  assert.ok(!targets.targetInfos.some(target=>target.targetId===t.targetId));
  await sleep(2100);
  assert.equal(count(),before);
  result.receipt={presenceConnected:true,heartbeatsBeforeClose:before,agentCloseHTTP:200,
    sseEOF:eof,sseClose:closed,serverResponseEnded:serverPresence.writableEnded,
    heartbeatTimerDestroyed:destroyed.has(heartbeat),quietWindowMs:2100,heartbeatsAfterQuietWindow:count(),
    sessionRemoved:true,ownerReferencesCleared:true,tabRemovedFromAPIStateAndCDP:true,runCurrentTabCleared:true};
  console.log('PASS owner Agent close: SSE EOF/close, heartbeat destroyed, session/owner/tab removed, no later heartbeat');
} catch(e) { result.failure={message:e.message}; process.exitCode=1; console.error(e.stack); }
finally {
  // Cleanup only this test's recorded HTTP connection, processes and profiles.
  presenceRequest?.destroy();
  if (backend) {
    const receipts=await backend.close();
    result.cleanup=receipts.map(({pid,code,signal})=>({pid,code,signal}));
    assert.ok(receipts.every(r=>r.code===0 && !fs.existsSync(`/proc/${r.pid}`)));
  }
  if (fixture) await fixture.close();
  fs.rmSync(path.join(runDir,'profiles'),{recursive:true,force:true});
  hook.disable();
  result.cleanupComplete=true; result.privateTestProfilesRemoved=true;
  result.status=result.failure?'fail':'pass';
  fs.writeFileSync(path.join(runDir,'presence-close.json'),JSON.stringify(result,null,2));
  fs.writeFileSync(path.join(root,'evidence/presence-close.json'),JSON.stringify(result,null,2));
  console.log(`${result.status.toUpperCase()} evidence/presence-close.json; own processes/profiles cleaned`);
}
