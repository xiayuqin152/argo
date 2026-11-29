#!/usr/bin/env node
// DOM/clipboard/drag smoke in our own Chromium, random loopback port and
// private profile. No agent CLI, external service, or user's browser is used.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage } from './cdp.mjs';

const web = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=';
let reads = 0, chrome, page;
const server = http.createServer((req, res) => {
  const u = new URL(req.url, 'http://localhost');
  if (u.pathname === '/') { res.setHeader('Content-Type', 'text/html'); res.end('<!doctype html><link rel="stylesheet" href="/css/app.css"><link rel="stylesheet" href="/css/images.css"><div id="app"></div><div id="overlays"></div>'); return; }
  if (u.pathname === '/favicon.ico') { res.writeHead(204); res.end(); return; }
  if (u.pathname === '/api/image' || /^\/api\/hosts\/[A-Za-z0-9_-]+\/image$/.test(u.pathname) || /^\/api\/hosts\/[A-Za-z0-9_-]+\/artifact$/.test(u.pathname)) {
    reads++;
    res.setHeader('X-Content-Type-Options', 'nosniff');
    if (u.searchParams.get('path')?.endsWith('.svg')) {
      res.setHeader('Content-Type', 'image/svg+xml'); res.setHeader('Content-Security-Policy', "sandbox; default-src 'none'");
      res.end('<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><script>parent.svgExecuted=true</script><rect width="10" height="10" fill="red"/></svg>');
    } else { res.setHeader('Content-Type', 'image/png'); res.end(Buffer.from(png, 'base64')); }
    return;
  }
  const file = path.resolve(web, '.' + u.pathname);
  if (!file.startsWith(web + path.sep) || !fs.existsSync(file)) { res.writeHead(404); res.end(); return; }
  res.setHeader('Content-Type', /\.m?js$/.test(file) ? 'text/javascript' : file.endsWith('.css') ? 'text/css' : 'application/octet-stream');
  res.end(fs.readFileSync(file));
});
await new Promise((r) => server.listen(0, '127.0.0.1', r));
const base = 'http://127.0.0.1:' + server.address().port;
const until = async (expression) => {
  const end = Date.now() + 5000;
  while (Date.now() < end) { if (await page.evaluate(expression)) return; await new Promise((r) => setTimeout(r, 25)); }
  throw new Error('Timed out: ' + expression);
};
try {
  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Page.navigate', { url: base });
  await until('document.querySelector("#app")');
  await page.evaluate(`(async()=>{
    window.images = await import('/js/images.js');
    window.bus = (await import('/js/util.js')).bus;
    window.posts=[]; window.opened=[];
    bus.on('open-path',x=>opened.push(x)); bus.on('code-image',x=>opened.push(x)); bus.on('code-markdown',x=>opened.push(x));
    window.imageData = ${JSON.stringify(png)};
    document.querySelector('#app').append(images.messageImages('/repo/a.png',[{type:'image/png',data:imageData}],{ws:'w',cwd:'/repo',ctx:'c',terminal:'t'}));
  })()`);
  await until('[...document.querySelectorAll(".image-thumb img")].every(i=>i.naturalWidth===1)');
  assert.equal(await page.evaluate('document.querySelectorAll(".image-thumb").length'), 2);
  await page.evaluate('document.querySelector(".image-thumb").click()');
  await until('document.querySelector(".image-full")?.naturalWidth===1');
  await page.evaluate('[...document.querySelectorAll(".image-tools button")].find(b=>b.textContent==="+").click()');
  assert.equal(await page.evaluate('document.querySelector(".image-tools output").textContent'), '125%');
  await page.evaluate(`Object.defineProperty(navigator,'clipboard',{configurable:true,value:{write:async(items)=>{window.copied=await items[0].getType('image/png')}}});
    [...document.querySelectorAll('.image-tools button')].find(b=>b.textContent==='复制图片').click()`);
  await until('window.copied?.type==="image/png"');
  await page.evaluate('[...document.querySelectorAll(".image-tools button")].find(b=>b.textContent==="在 VS Code 打开").click()');
  assert.deepEqual(await page.evaluate('opened.at(-1)'), { ctx: 'c', path: '/repo/a.png', terminal: 't' });
  await page.evaluate('document.querySelector(".dialog header button").click()');
  await page.evaluate('document.querySelectorAll(".image-thumb")[1].click()');
  await until('document.querySelector(".image-full")?.naturalWidth===1');
  await page.evaluate('[...document.querySelectorAll(".image-tools button")].find(b=>b.textContent==="在 VS Code 打开").click()');
  assert.equal(await page.evaluate('opened.at(-1).image.startsWith("data:image/png;base64,")'), true);
  await page.evaluate('document.querySelector(".dialog header button").click()');
  await page.evaluate(`images.hoverImage(new MouseEvent('mousemove',{clientX:30,clientY:30}),{ws:'w',path:'/repo/a.png',terminal:'t'})`);
  assert.equal(await page.evaluate('!!document.querySelector(".image-hover")'), false);
  await until('document.querySelector(".image-hover img")?.naturalWidth===1');
  await page.evaluate('images.leaveImage()');
  assert.equal(await page.evaluate('!!document.querySelector(".image-hover")'), false);
  await page.evaluate(`window.webkit={messageHandlers:{loom:{postMessage:m=>{posts.push(m);if(m.id)setTimeout(()=>dispatchEvent(new CustomEvent('loom:artifact-result',{detail:{id:m.id,ok:true}})),0)}}}};
    document.querySelector('.image-thumb').click()`);
  await until('document.querySelector(".image-full")?.naturalWidth===1');
  const before = reads;
  await page.evaluate('document.querySelector(".image-full").dispatchEvent(new DragEvent("dragstart",{bubbles:true,cancelable:true,dataTransfer:new DataTransfer()}))');
  assert.equal(await page.evaluate('posts.at(-1).op'), 'drag'); assert.equal(reads, before, 'promised drag must not fetch until the destination requests data');
  await page.evaluate('document.querySelector(".dialog header button").click()');
  await page.evaluate(`images.viewImage({ws:'w',path:'/repo/test.svg'})`, { await: false });
  await until('document.querySelector(".image-full")?.naturalWidth===10');
  assert.equal(await page.evaluate('window.svgExecuted===true'), false);
  await page.evaluate('document.querySelector(".dialog header button").click()');
  await page.evaluate(`(async()=>{for(const path of ['/repo/a.png','/repo/a.pdf','/repo/a.html','/repo/a.docx','/repo/a.md'])await images.previewArtifact({ws:'w',path,ctx:'c'})})()`);
  // Every non-Office artifact opens in Argo's own file tab (a bare page has no
  // workspace, so those calls stop at the workspace guard); only Office has a
  // native Quick Look preview.
  assert.deepEqual(await page.evaluate('posts.filter(p=>["preview","quickLook"].includes(p.op)).map(p=>p.op)'), ['quickLook']);
  assert.equal(await page.evaluate(`opened.some((o) => o.path === '/repo/a.md')`), false);

  // ---- H2: a native artifact message names the file's host and carries the leaf path ----
  // A dev machine's file is loaded by the page through /api/hosts/<id>/…, but the
  // Mac shell only accepts `/api/image` / `/api/artifact` and routes the request
  // by the message's hostID. A routed URL was refused for every remote host.
  const REMOTE = '22222222-2222-4222-8222-222222222222';
  await page.evaluate(`(async()=>{ const { setHostDirectory } = await import('/js/host-client.js'); setHostDirectory([{ id: '${REMOTE}', name: '远端开发机', kind: 'remote', state: 'online', capabilities: [] }]); })()`);
  await page.evaluate(`posts.length = 0`);
  await page.evaluate(`(async()=>{ await images.previewArtifact({ ws: 'w', path: '/repo/a.png', ctx: 'c', hostID: '${REMOTE}' }); await images.previewArtifact({ ws: 'w', path: '/repo/a.docx', ctx: 'c', hostID: '${REMOTE}' }); })()`);
  const remoteArtifacts = await page.evaluate(`posts.filter((p) => p.type === 'artifact').map((p) => ({ op: p.op, hostID: p.hostID, url: p.url }))`);
  assert.equal(remoteArtifacts.length, 1);
  assert.deepEqual(remoteArtifacts.map((p) => p.op), ['quickLook']);
  assert.ok(remoteArtifacts.every((p) => p.hostID === REMOTE), 'each message names the file\'s host');
  assert.ok(remoteArtifacts[0].url.startsWith('/api/artifact?'), 'the shell gets the leaf path, not the router path');
  assert.ok(remoteArtifacts.every((p) => !p.url.includes('/api/hosts/')));
  // Copy and drag-out go through the same form.
  await page.evaluate(`images.viewImage({ ws: 'w', path: '/repo/a.png', ctx: 'c', hostID: '${REMOTE}' })`, { await: false });
  await until('document.querySelector(".image-full")?.naturalWidth===1');
  await page.evaluate(`posts.length = 0; [...document.querySelectorAll('.image-tools button')].find(b=>b.textContent==='复制图片').click()`);
  await until(`posts.some((p) => p.type === 'artifact' && p.op === 'copy')`);
  assert.ok(await page.evaluate(`(() => { const p = posts.find((x) => x.type === 'artifact' && x.op === 'copy'); return p.hostID === '${REMOTE}' && p.url.startsWith('/api/image?') && !p.url.includes('/api/hosts/'); })()`), 'copy names the host and uses the leaf URL');
  await page.evaluate(`posts.length = 0; document.querySelector(".image-full").dispatchEvent(new DragEvent("dragstart",{bubbles:true,cancelable:true,dataTransfer:new DataTransfer()}))`);
  assert.ok(await page.evaluate(`(() => { const p = posts.find((x) => x.type === 'artifact' && x.op === 'drag'); return !!p && p.hostID === '${REMOTE}' && p.url.startsWith('/api/image?') && !p.url.includes('/api/hosts/'); })()`), 'drag-out names the host and uses the leaf URL');
  await page.evaluate('document.querySelector(".dialog header button").click()');
  assert.deepEqual(errors, []);
  console.log('Image DOM smoke passed: thumbnails, path/base64 viewers, zoom, clipboard, VS Code, hover, sandbox, lazy native drag and artifact routing.');
} finally {
  page?.close();
  await chrome?.close();
  await new Promise((r) => server.close(r));
}
