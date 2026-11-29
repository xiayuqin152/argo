import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
const driver = new URL('../cdp.mjs', import.meta.url).href;
test('Chromium startup failure reaps its process and private profile, including signal exits',()=>{
 const dir=fs.mkdtempSync(path.join(os.tmpdir(),'loom-chrome-failure-'));
 try {
  for(const script of ['exit 9','kill -TERM $$']){
   const fake=path.join(dir,'chrome');fs.writeFileSync(fake,'#!/bin/sh\n'+script+'\n',{mode:0o700});
   const run=spawnSync(process.execPath,['--input-type=module','-e',`const {launchChrome}=await import(${JSON.stringify(driver)});try{await launchChrome();process.exitCode=1}catch(e){if(!e.message.includes('Chromium 未就绪'))throw e}`],{env:{...process.env,LOOM_CHROME:fake,TMPDIR:dir},encoding:'utf8',timeout:10000});
   assert.equal(run.status,0,run.stderr);assert.deepEqual(fs.readdirSync(dir),['chrome']);
  }
 }finally{fs.rmSync(dir,{recursive:true,force:true})}
});

test('closing a CDP target rejects in-flight commands before the WebSocket close handshake', async t => {
 const previous=globalThis.WebSocket;
 class Socket {
  constructor(){queueMicrotask(()=>this.onopen?.())}
  send(){}
  close(){} // A destroyed Chromium target may never answer the close handshake.
 }
 globalThis.WebSocket=Socket;
 t.mock.timers.enable({apis:['setTimeout']});
 const requests=[];
 try {
  const {connectTarget}=await import(driver);
  const client=await connectTarget('ws://private-test/target');
  let rejected;
  requests.push(client.send('Input.dispatchMouseEvent',{type:'mouseReleased'}).catch(e=>{rejected=e}));
  client.close();await Promise.resolve();
  assert.match(rejected?.message||'',/CDP 连接已关闭/);
  let later;requests.push(client.send('Runtime.evaluate').catch(e=>{later=e}));await Promise.resolve();
  assert.match(later?.message||'',/CDP 连接已关闭/);
 }finally{
  t.mock.timers.tick(120000);await Promise.all(requests);globalThis.WebSocket=previous;
 }
});
