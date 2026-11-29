#!/usr/bin/env node
// Check the shared driver's observable protocol on real Chromium / WebKit.
// Only a private loopback HTTP/WebSocket fixture is used.
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { createHash } from 'node:crypto';
import { launchChrome, connectPage } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';

const sockets = new Set();
const server = http.createServer((req, res) => {
  if (req.url === '/download') { res.writeHead(200, { 'Content-Type':'application/octet-stream', 'Content-Disposition':'attachment; filename=native.txt' }); res.end('native download payload'); return; }
  if (req.url === '/slow') return;
  if (req.url === '/disconnect') { req.socket.destroy(); return; }
  if (req.url === '/conflict') { res.writeHead(409); res.end('handled'); return; }
  res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Content-Security-Policy': `default-src 'self'; script-src 'self' 'unsafe-inline' ${crossOrigin}; connect-src 'self' ws://127.0.0.1:* ${crossOrigin}` });
  res.end(`<!doctype html><title>Driver fixture</title><p>real engine</p>
    <button id="copy" onclick="navigator.clipboard.writeText('native clipboard').then(()=>window.copied=true)">Copy</button>
    <button id="read" onclick="navigator.clipboard.readText().then(t=>window.driverRead=t,e=>window.driverReadError=e.message)">Read clipboard</button>
    <input id="file" type="file" aria-label="Choose fixture"><a id="download" href="/download" download="native.txt">Download</a>
    <p id="description">Native accessibility description</p><button id="accessible" aria-describedby="description">Native action</button>`);
});
server.on('connection', (socket) => { sockets.add(socket); socket.on('close', () => sockets.delete(socket)); });
server.on('upgrade', (req, socket) => {
  const accept = createHash('sha1').update(req.headers['sec-websocket-key'] + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11').digest('base64');
  socket.write('HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ' + accept + '\r\n\r\n');
  socket.on('data', () => socket.end(Buffer.from([0x88, 0])));
});
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
const origin = `http://127.0.0.1:${server.address().port}`;
// A real cross-origin classic script has a trusted, message-only error event
// (no CORS); this is distinct from reportError(new Error()) on this origin.
const crossScript = http.createServer((_req, res) => { res.writeHead(200, {'Content-Type':'application/javascript'}); res.end("throw Error('driver-cross-origin-error')"); });
crossScript.on('connection', socket => { sockets.add(socket); socket.on('close',()=>sockets.delete(socket)); });
await new Promise(resolve=>crossScript.listen(0,'127.0.0.1',resolve));
const crossOrigin = `http://127.0.0.1:${crossScript.address().port}`;

const events = [];
let chrome, page;
const until = async (fn, label) => {
  const deadline = Date.now() + 10000;
  do { if (await fn()) return; await new Promise((r) => setTimeout(r, 30)); } while (Date.now() < deadline);
  throw Error('Driver timeout: ' + label);
};
try {
  chrome = await launchChrome(); page = await connectPage(chrome.port);
  for (const method of ['Runtime.exceptionThrown', 'Runtime.consoleAPICalled', 'Log.entryAdded', 'Network.webSocketCreated', 'Network.webSocketHandshakeResponseReceived', 'Fetch.requestPaused', 'Network.requestWillBeSent', 'Network.responseReceived', 'Network.loadingFinished', 'Network.loadingFailed', 'Page.fileChooserOpened','Runtime.bindingCalled','Runtime.executionContextCreated','Browser.downloadWillBegin','Browser.downloadProgress']) {
    page.on(method, (params) => events.push({ method, params }));
  }
  for (const method of ['Runtime.enable', 'Log.enable', 'Page.enable', 'Network.enable']) await page.send(method);
  await page.send('Page.navigate', { url: origin });
  await until(() => page.evaluate('document.title === "Driver fixture"'), 'navigation');
  await page.evaluate(`window.promiseSettled = false; window.pendingDriverPromise = new Promise(r => {
    window.finishDriverPromise = () => r(7); setTimeout(() => r(8), 10000);
  }).then(value => { window.promiseSettled = true; return value; }); window.pendingDriverPromise`, { await: false });
  assert.equal(await page.evaluate('window.promiseSettled'), false, 'awaitPromise:false returns while the Promise is pending');
  assert.equal(await page.evaluate('window.finishDriverPromise(); window.pendingDriverPromise'), 7);
  await page.evaluate(`fetch('/conflict').then(r=>r.text()).then(()=>console.log('handled-conflict'))`);
  await until(() => events.some((e) => e.method === 'Log.entryAdded' && e.params.entry.url === origin + '/conflict'), 'network error URL');
  assert.equal(events.filter((e) => e.method === 'Runtime.exceptionThrown').length, 0, 'a handled HTTP refusal is a network log');
  await page.evaluate(`console.error('driver-console-error');0`);
  await until(() => events.some((e) => e.method === 'Runtime.consoleAPICalled' && e.params.type === 'error'), 'console.error');
  assert.equal(events.filter((e) => e.method === 'Runtime.exceptionThrown').length, 0, 'console.error is not an uncaught exception');
  await page.evaluate(`setTimeout(()=>{throw Error('driver-uncaught')},0);0`);
  await until(() => events.some((e) => e.method === 'Runtime.exceptionThrown' && JSON.stringify(e.params).includes('driver-uncaught')), 'uncaught exception');
  const before = events.filter((e) => e.method === 'Runtime.exceptionThrown').length;
  assert.equal(await page.evaluate(`fetch('/disconnect').then(()=>false,()=>true)`), true);
  assert.equal(events.filter((e) => e.method === 'Runtime.exceptionThrown').length, before, 'caught network failure is not an uncaught exception');
  assert.equal(await page.evaluate(`(async()=>{const c=new AbortController();const p=fetch('/slow',{signal:c.signal}).catch(e=>e.name);c.abort();return p})()`), 'AbortError');
  await page.evaluate(`new Promise(r=>setTimeout(r,50))`);
  assert.equal(events.filter((e) => e.method === 'Runtime.exceptionThrown').length, before, 'caught cancellation is not an uncaught exception');
  await page.evaluate(`new Promise((resolve,reject)=>{const w=new WebSocket(${JSON.stringify(origin.replace('http:', 'ws:') + '/socket')});w.onopen=()=>{w.close();resolve()};w.onerror=reject})`);
  await until(() => events.some((e) => e.method === 'Network.webSocketHandshakeResponseReceived'), 'WebSocket open');
  const created = events.find((e) => e.method === 'Network.webSocketCreated');
  const opened = events.find((e) => e.method === 'Network.webSocketHandshakeResponseReceived');
  assert.equal(created.params.requestId, opened.params.requestId);
  assert.ok(events.indexOf(created) < events.indexOf(opened), 'WebSocket creation precedes handshake');
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/conflict', requestStage: 'Response' }] });
  await page.evaluate(`window.heldFetch = fetch('/conflict').then(r=>r.status);0`);
  await until(() => events.some((e) => e.method === 'Fetch.requestPaused'), 'held response');
  const paused = events.find((e) => e.method === 'Fetch.requestPaused').params;
  assert.equal(paused.responseStatusCode, 409, 'response interception already has the upstream status');
  await page.send('Fetch.continueRequest', { requestId: paused.requestId });
  assert.equal(await page.evaluate('window.heldFetch'), 409);
  await page.send('Fetch.disable');
  await page.evaluate(`Promise.all([fetch('/repeat'),fetch('/repeat')]).then(rs=>Promise.all(rs.map(r=>r.text())))`);
  await until(() => events.filter(e => e.method === 'Network.requestWillBeSent' && e.params.request.url === origin + '/repeat').length === 2, 'two real same-URL requests');
  const repeats = events.filter(e => e.method === 'Network.requestWillBeSent' && e.params.request.url === origin + '/repeat').map(e => e.params.requestId);
  assert.equal(new Set(repeats).size, 2, 'each request has its own identity even for the same URL');
  for (const requestId of repeats) {
    await until(() => events.some(e => e.method === 'Network.responseReceived' && e.params.requestId === requestId && e.params.response.status === 200), 'native response');
    await until(() => events.some(e => e.method === 'Network.loadingFinished' && e.params.requestId === requestId), 'native completion');
  }
  await page.evaluate(`fetch('/disconnect').catch(()=>null)`);
  await until(() => {
    const r = events.filter(e => e.method === 'Network.requestWillBeSent' && e.params.request.url === origin + '/disconnect').at(-1);
    return r && events.some(e => e.method === 'Network.loadingFailed' && e.params.requestId === r.params.requestId);
  }, 'native request failure');
  await page.evaluate(`reportError(Error('driver-reported-error'));0`);
  await until(() => events.some(e => e.method === 'Runtime.exceptionThrown' && JSON.stringify(e.params).includes('driver-reported-error')), 'window.reportError');
  assert.ok(events.some(e=>e.method==='Runtime.exceptionThrown' && e.params.exceptionDetails.exception?.description.includes('driver-reported-error')), 'exception descriptions preserve the native message as well as stack frames');
  const webkit = process.argv.includes('webkit');
  const beforeCrossError = events.length;
  await page.evaluate(`(() => {
    window.driverCrossError=null;
    window.addEventListener('error',e=>window.driverCrossError={message:e.message,hasError:!!e.error,trusted:e.isTrusted},{once:true});
    const script=document.createElement('script');script.src=${JSON.stringify(crossOrigin+'/error.js')};document.body.append(script);return 0;
  })()`);
  await until(()=>page.evaluate('!!window.driverCrossError'), 'native cross-origin error event');
  const crossError = await page.evaluate('window.driverCrossError');
  assert.equal(crossError.trusted,true,'the browser raised the cross-origin script error');
  assert.equal(crossError.hasError,false,'cross-origin error objects stay private without CORS');
  await until(()=>events.slice(beforeCrossError).some(e=>e.method==='Runtime.exceptionThrown' && JSON.stringify(e.params).includes(webkit?crossError.message:'driver-cross-origin-error')), 'message-only native error reaches the driver');

  if (webkit) await assert.rejects(page.send('Browser.grantPermissions', { origin, permissions:['clipboardReadWrite'] }), /native clipboard read is unavailable/);
  else await page.send('Browser.grantPermissions', { origin, permissions:['clipboardReadWrite', 'clipboardSanitizedWrite'] });
  const point = await page.evaluate(`(()=>{const r=document.querySelector('#copy').getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2}})()`);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount: 1 });
  await until(() => page.evaluate('window.copied === true'), 'trusted copy gesture');
  const readPoint = await page.evaluate(`(()=>{const r=document.querySelector('#read').getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2}})()`);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type,...readPoint,button:'left',clickCount:1 });
  await until(()=>page.evaluate('window.driverRead !== undefined || window.driverReadError'), 'native read gesture');
  console.log('CLIPBOARD_DIAGNOSTIC', await page.evaluate('({text:window.driverRead,error:window.driverReadError,focused:document.hasFocus(),activation:navigator.userActivation.isActive})'));
  if (webkit) assert.ok(await page.evaluate('!!window.driverReadError'), 'this WPE port explicitly reports unavailable native clipboard read');
  else assert.equal(await page.evaluate('window.driverRead'), 'native clipboard');
  await page.send('Emulation.setTimezoneOverride', { timezoneId: 'Pacific/Honolulu' });
  assert.equal(await page.evaluate("Intl.DateTimeFormat().resolvedOptions().timeZone"), 'Pacific/Honolulu', 'the native engine changes timezone');
  const init = await page.send('Page.addScriptToEvaluateOnNewDocument', { source: 'window.driverInit = 7' });
  await page.send('Page.reload');
  await until(() => page.evaluate('window.driverInit === 7'), 'native init script');
  await page.send('Page.removeScriptToEvaluateOnNewDocument', { identifier: init.identifier });
  await page.send('Page.reload');
  await until(() => page.evaluate('document.title === "Driver fixture"'), 'reload after removing init');
  assert.equal(await page.evaluate('typeof window.driverInit'), 'undefined', 'a removed init script never runs on the next document');
  await page.send('DOM.getDocument');
  const axButton = (await page.send('Runtime.evaluate', { expression: "document.querySelector('#accessible')" })).result.objectId;
  const { nodeId } = await page.send('DOM.requestNode', { objectId: axButton });
  const ax = (await page.send('Accessibility.getPartialAXTree', { nodeId, fetchRelatives: false })).nodes[0];
  assert.equal(ax.role.value, 'button'); assert.equal(ax.name.value, 'Native action');
  console.log('AX_DIAGNOSTIC', JSON.stringify({role:ax.role?.value,name:ax.name?.value,description:ax.description?.value}));
  if (!webkit) assert.equal(ax.description.value, 'Native accessibility description');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-driver-file-'));
  try {
    const fixture = path.join(dir, 'fixture.txt'); fs.writeFileSync(fixture, 'real file payload');
    await page.send('Page.setInterceptFileChooserDialog', { enabled: true });
    const q = await page.evaluate(`(()=>{const r=document.querySelector('#file').getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2}})()`);
    for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...q, button: 'left', clickCount: 1 });
    await until(() => events.some(e => e.method === 'Page.fileChooserOpened'), 'native file chooser');
    const chooser = events.find(e => e.method === 'Page.fileChooserOpened').params;
    await page.send('DOM.setFileInputFiles', { files: [fixture], backendNodeId: chooser.backendNodeId });
    assert.equal(await page.evaluate("document.querySelector('#file').files[0].text()"), 'real file payload');
    await page.send('Page.setInterceptFileChooserDialog', { enabled: false });
  } finally { fs.rmSync(dir, { recursive: true, force: true }); }
  // Layout-produced text and physical location are different values. Native
  // Option must also survive intervening pointer events (terminal selection).
  await page.evaluate(`window.driverKeys=[];window.driverMouse=[];
    document.addEventListener('keydown',e=>driverKeys.push({key:e.key,code:e.code,alt:e.altKey,location:e.location,trusted:e.isTrusted}));
    document.addEventListener('keyup',e=>driverKeys.push({key:e.key,code:e.code,up:true}));
    document.addEventListener('mousemove',e=>driverMouse.push({alt:e.altKey,trusted:e.isTrusted}));0`);
  await page.send('Input.dispatchKeyEvent', { type:'rawKeyDown',key:'Alt',code:'AltRight',windowsVirtualKeyCode:18,modifiers:1,location:2 });
  await page.send('Input.dispatchMouseEvent', { type:'mouseMoved',x:700,y:500,modifiers:1 });
  await page.send('Input.dispatchMouseEvent', { type:'mousePressed',x:700,y:500,button:'left',clickCount:1,modifiers:1 });
  await page.send('Input.dispatchMouseEvent', { type:'mouseReleased',x:700,y:500,button:'left',clickCount:1,modifiers:1 });
  await page.send('Input.dispatchKeyEvent', { type:'keyDown',key:'∫',code:'KeyB',windowsVirtualKeyCode:66,modifiers:1,text:'∫',unmodifiedText:'b' });
  await page.send('Input.dispatchKeyEvent', { type:'keyUp',key:'∫',code:'KeyB',windowsVirtualKeyCode:66,modifiers:1 });
  const layoutKeys = await page.evaluate('window.driverKeys');
  console.log('KEY_DIAGNOSTIC', JSON.stringify({keys:layoutKeys,mouse:await page.evaluate('window.driverMouse')}));
  assert.ok(layoutKeys.some(e=>e.key==='Alt'&&e.code==='AltRight'&&e.alt&&e.trusted), 'native right Option retains its physical code');
  assert.ok(layoutKeys.some(e=>e.key==='∫'&&e.code==='KeyB'&&e.alt&&e.trusted), 'layout text preserves the physical B key');
  assert.ok(!layoutKeys.some(e=>e.up&&e.key==='Alt'), 'pointer interaction does not release held Option');
  assert.ok((await page.evaluate('window.driverMouse')).some(e=>e.alt&&e.trusted), 'native pointer events retain Option');
  await page.send('Input.dispatchKeyEvent', { type:'keyUp',key:'Alt',code:'AltRight',windowsVirtualKeyCode:18,modifiers:0,location:2 });
  const downloads = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-driver-download-'));
  try {
    await page.send('Page.setDownloadBehavior', { behavior:'allow', downloadPath:downloads });
    const p = await page.evaluate(`(()=>{const r=document.querySelector('#download').getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2}})()`);
    for (const type of ['mouseMoved','mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent', { type,...p,button:'left',clickCount:1 });
    await until(()=>fs.existsSync(path.join(downloads,'native.txt')), 'native download saved');
    assert.equal(fs.readFileSync(path.join(downloads,'native.txt'),'utf8'),'native download payload');
  } finally { fs.rmSync(downloads,{recursive:true,force:true}); }
  if (webkit) {
    await assert.rejects(page.send('Page.addScriptToEvaluateOnNewDocument',{worldName:'driver-isolated',source:'window.unsafeWorldWrite=1'}),/named-world init scripts/);
    assert.equal(await page.evaluate('typeof unsafeWorldWrite'),'undefined');
  }
  const named = fs.mkdtempSync(path.join(os.tmpdir(),'argo-driver-named-download-'));
  try {
    await page.send('Browser.setDownloadBehavior',{behavior:'allowAndName',downloadPath:named,eventsEnabled:true});
    const start = events.length;
    const p = await page.evaluate(`(()=>{const r=document.querySelector('#download').getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2}})()`);
    for (const type of ['mouseMoved','mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent',{type,...p,button:'left',clickCount:1});
    await until(()=>events.slice(start).some(e=>e.method==='Browser.downloadProgress'&&e.params.state==='completed'),'native download completion event');
    const begin=events.slice(start).find(e=>e.method==='Browser.downloadWillBegin').params;
    const completed=events.slice(start).find(e=>e.method==='Browser.downloadProgress'&&e.params.state==='completed').params;
    assert.equal(begin.guid,completed.guid);assert.equal(begin.suggestedFilename,'native.txt');
    const payload=fs.readFileSync(path.join(named,begin.guid),'utf8');assert.equal(payload,'native download payload');assert.equal(completed.receivedBytes,Buffer.byteLength(payload));
  } finally {fs.rmSync(named,{recursive:true,force:true});}
  if (webkit) {
    await assert.rejects(page.send('Network.emulateNetworkConditions', { offline:true }), /cannot emulate page-scoped offline/);
  } else {
    const secondary = await page.send('Target.createTarget',{url:origin});
    const other = await connectPage(chrome.port,secondary.targetId);
    try {
      await page.send('Network.emulateNetworkConditions',{offline:true,latency:0,downloadThroughput:0,uploadThroughput:0});
      assert.equal(await page.evaluate("fetch('/offline-probe').then(()=>false,()=>true)"),true,'offline fails the selected page HTTP request');
      assert.equal(await other.evaluate("fetch('/other-page-probe').then(r=>r.ok)"),true,'offline on one page leaves another page online');
    } finally {
      await page.send('Network.emulateNetworkConditions',{offline:false,latency:0,downloadThroughput:-1,uploadThroughput:-1});
      await other.send('Page.close'); other.close();
    }
  }
  await page.send('HeapProfiler.collectGarbage');
  // The real-daemon suites use page-engine's separate WebKit adapter. Its
  // exception stream must obey the same boundary as the CDP bridge above.
  page.close();
  await chrome.close();
  page = null; chrome = null;
  chrome = await launchEngine(webkit ? 'webkit' : 'chromium');
  page = await chrome.connect();
  const directErrors = [];
  page.on('Runtime.exceptionThrown', params => directErrors.push(params));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.navigate', { url: origin });
  await until(() => page.evaluate('document.title === "Driver fixture"'), 'direct adapter navigation');
  assert.equal(await page.evaluate(`fetch('/disconnect').then(()=>false,()=>true)`), true);
  assert.equal(await page.evaluate(`fetch('/conflict').then(r=>r.status)`), 409);
  assert.equal(await page.evaluate(`fetch(${JSON.stringify(crossOrigin+'/error.js')}).then(()=>false,()=>true)`), true, 'the browser actually refuses a cross-origin fetch without CORS');
  await page.evaluate(`new Promise(resolve=>setTimeout(resolve,50))`);
  assert.equal(directErrors.length, 0, 'direct adapter: handled network failures are not uncaught exceptions');
  await page.evaluate(`setTimeout(()=>{throw Error('direct-adapter-error')},0);0`);
  await until(() => directErrors.some(e=>JSON.stringify(e).includes('direct-adapter-error')), 'direct adapter actual uncaught error');
  assert.ok(directErrors.some(e=>e.exceptionDetails.exception.description.includes('direct-adapter-error')), 'direct adapter preserves error messages with stack frames');
  const beforeDirectCross = directErrors.length;
  await page.evaluate(`(() => {const script=document.createElement('script');script.src=${JSON.stringify(crossOrigin+'/error.js')};document.body.append(script);return 0;})()`);
  await until(() => directErrors.length > beforeDirectCross, 'direct adapter actual message-only cross-origin error');
  console.log('PASS direct page-engine: handled network diagnostic excluded; native uncaught and cross-origin message-only errors preserved');
  console.log('PASS driver: navigation, Promise/log/error/network semantics, native copy, timezone, init removal, AX role/name, file input/download, physical key codes/modifiers; clipboard read: ' + (webkit ? 'explicit WPE limitation' : 'real text verified'));
} finally {
  page?.close(); await chrome?.close();
  for (const socket of sockets) socket.destroy();
  await Promise.all([new Promise(resolve=>server.close(resolve)),new Promise(resolve=>crossScript.close(resolve))]);
}
