import { createProjectFixture } from './project-fixture.mjs';
// Real terminal xterm link -> page bridge -> loomd VS Code bridge, with a fake
// local extension host and fake Agent CLI. No user's services or browsers are used.
//   node web/dev/e2e-file-links.mjs [--loomd <path>]
// LOOM_VSCODE_TARBALL=/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz is
// installed into this run's private XDG data dir (never the user's install).
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import http from 'node:http';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, installVSCode, loomdBinary } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const binary = loomdBinary(process.argv.slice(2));
const base = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-path-e2e-'));
const env = { ...runMarker(), SHELL: '/bin/bash', LANG: 'C.UTF-8' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime', XDG_CONFIG_DIRS: 'config-dirs', XDG_DATA_DIRS: 'data-dirs' })) {
  env[key] = path.join(base, dir); await fs.mkdir(env[key], { mode: 0o700 });
}
trackTestEnv(env);
const fakebin = path.join(base, 'fakebin'); await fs.mkdir(fakebin);
for (const name of 'claude codex gemcc mycc gemini dscc altcc dcc traexcc trae-claude codex-alt traecodex trae-codex agy traex coco extcli env-test-cli chat-cli gh'.split(' ')) {
  await fs.writeFile(path.join(fakebin, name), '#!/bin/sh\nexit 127\n', { mode: 0o700 });
}
await fs.writeFile(path.join(fakebin, 'loom-path-fake'), '#!/bin/sh\nprintf "fake Agent ready\\n"\nexec sleep 600\n', { mode: 0o700 });
env.PATH = safePath(fakebin);
const config = path.join(env.XDG_CONFIG_HOME, 'loom'); await fs.mkdir(config);
await fs.writeFile(path.join(config, 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'PathFake', engine: 'claude', command: 'loom-path-fake' }] }));
installVSCode(binary, env);

let daemon, chrome, page, ptydPID, api, fakeVS;
const terminals = [], peers = [], opened = [], logs = [];
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(label, fn, timeout = 15000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { const r = await fn(); if (r) return r; await pause(50); }
  throw new Error('Timed out: ' + label);
}
const ev = (js) => page.evaluate(js);
const waitDOM = (js) => until(js, () => ev(js));
async function click(selector) {
  const point = await ev(`(() => { const e=${selector}; e.scrollIntoView({block:'center'}); const b=e.getBoundingClientRect(); return {x:b.x+b.width/2,y:b.y+b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', ...point });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', ...point, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', ...point, button: 'left', clickCount: 1 });
}
function frame(obj) { const b = Buffer.from(JSON.stringify(obj)), h = Buffer.alloc(5); h[0] = 74; h.writeUInt32BE(b.length, 1); return Buffer.concat([h, b]); }

try {
  const port = await freePort(), url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  for (const stream of [daemon.stdout, daemon.stderr]) stream.on('data', (b) => logs.push(b.toString()));
  const token = await until('private token', async () => { try { return (await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); } catch { return false; } });
  api = async (p, method = 'GET', body) => {
    const r = await fetch(url + p, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const result = await r.json(); assert.ok(r.ok, `${p}: ${JSON.stringify(result)}`); return result;
  };
  await until('argo health', async () => { try { return await api('/api/health'); } catch { return false; } });
  await api('/api/timezone', 'PUT', { manual: 'Asia/Shanghai' }); // FT91-01 below reads times in it
  const state = path.join(env.XDG_STATE_HOME, 'loom');
  // Discover only the ptyd belonging to the newly created private socket.
  await new Promise((resolve, reject) => {
    const socket = net.connect(path.join(state, 'ptyd-v1.sock')); peers.push(socket);
    socket.once('error', reject); socket.once('connect', () => socket.write(frame({ op: 'hello', version: 1 })));
    let buffer = Buffer.alloc(0);
    socket.on('data', (b) => { buffer = Buffer.concat([buffer, b]); if (buffer.length >= 5 && buffer.length >= 5 + buffer.readUInt32BE(1)) {
      ptydPID = JSON.parse(buffer.subarray(5, 5 + buffer.readUInt32BE(1))).pid; socket.end(); resolve();
    } });
  });
  fakeVS = http.createServer((req, res) => { res.setHeader('Content-Type', 'text/html'); res.end('<!doctype html><p>Isolated fake VS Code extension host</p>'); });
  await new Promise((r) => fakeVS.listen(path.join(state, 'vscode/server.sock'), r));
  const rootA = path.join(env.HOME, 'a'), rootB = path.join(env.HOME, 'b');
  await fs.mkdir(rootA, { recursive: true }); await fs.mkdir(rootB, { recursive: true });
  const cwd = path.join(rootA, 'sub');
  await fs.mkdir(cwd, { recursive: true });
  const source = path.join(cwd, 'src/中文 file.js');
  await fs.mkdir(path.dirname(source)); await fs.writeFile(source, '// line\n'.repeat(30));
  const png = path.join(cwd, '图 a.png'), pdf = path.join(cwd, 'paper.pdf');
  await fs.writeFile(png, Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=', 'base64'));
  await fs.writeFile(pdf, '%PDF-1.4\n% isolated preview route fixture\n');
  // FT3-01: reports an Agent writes preview like the team card's artifacts.
  const html = path.join(cwd, 'report.html'), md = path.join(cwd, 'notes.md'), xlsx = path.join(cwd, 'out.xlsx'), big = path.join(cwd, 'big.html');
  const html2 = path.join(cwd, 'mac.html'), xlsx2 = path.join(cwd, 'mac.xlsx');
  await fs.writeFile(html2, '<!doctype html><p>mac</p>'); await fs.writeFile(xlsx2, 'PK\x03\x04 fixture');
  await fs.writeFile(big, Buffer.alloc(21 << 20, 'a')); // over the viewer's 20 MiB: still a link, to the editor
  await fs.writeFile(html, '<!doctype html><p id=r>report</p>'); await fs.writeFile(md, '# notes\n'); await fs.writeFile(xlsx, 'PK\x03\x04 fixture');
  // FT3-04: a csv opens as a table, a log as its last 2000 lines.
  const csv = path.join(cwd, 'out.csv'), log = path.join(cwd, 'app.log'), bin = path.join(cwd, 'blob.bin'), json = path.join(cwd, 'resp.json');
  await fs.writeFile(json, JSON.stringify({ data: { ads: [{ style_id: 7 }] } }));
  await fs.writeFile(bin, Buffer.from([0x7f, 0x45, 0x4c, 0x46, 0, 1, 10, 0, 2, 10]));
  await fs.writeFile(csv, '组,CTR,备注\r\nB,1.05%,"含,逗号"\r\nA,1.35%,"跨\n行"\r\n');
  await fs.writeFile(log, Array.from({ length: 2500 }, (_, i) => `2026-11-06 第 ${i + 1} 行 INFO 日志`).join('\n') + '\n');
  const ws = await createProjectFixture((p,b,m)=>api(p,m,b), 'path acceptance', [rootA, rootB]);
  const connections = new Map();
  async function connectVisible(ctx) {
    const workspaceFile = await until('actual visible iframe scope', () => ev(`(() => {
      const f=[...document.querySelectorAll('.code-frame')].find(f=>!f.hidden&&f.dataset.ctx===${JSON.stringify(ctx)});
      const src=f?.querySelector('iframe')?.src;return src&&new URL(src).searchParams.get('workspace');
    })()`));
    if (!connections.has(workspaceFile)) {
      const folders = JSON.parse(await fs.readFile(workspaceFile, 'utf8')).folders.map((f) => f.path);
      const root = folders.join(','); assert.ok(folders.length === 1 ? [rootA, rootB].includes(root) : ctx.startsWith('task:'), 'only a task window has several folders');
      const peer = net.connect(path.join(state, 'vscode/bridge.sock')); peers.push(peer); await once(peer, 'connect');
      let buffer = ''; peer.setEncoding('utf8'); peer.on('data', (b) => { buffer += b; let i; while ((i = buffer.indexOf('\n')) >= 0) {
        const msg = JSON.parse(buffer.slice(0, i)); buffer = buffer.slice(i + 1);
        if (msg.type === 'open') opened.push({ root, ...msg });
        if (msg.id) peer.write(JSON.stringify({ id: msg.id, result: msg.type === 'editor_status' ? { dirty: 0, appearance: msg.appearance } : {} }) + '\n');
      } });
      peer.write(JSON.stringify({ type: 'hello', workspaceFile, folders }) + '\n');
      connections.set(workspaceFile, peer);
    }
    await until('visible frame server connection id', () => ev(`pathBridge.expectedWindowID(${JSON.stringify(ctx)})`));
  }
  const lead = await api('/api/agents', 'POST', { ws: ws.id, cwd, context: 'root:' + rootA, profile: 'PathFake' }); terminals.push(lead);
  const other = await api('/api/agents', 'POST', { ws: ws.id, cwd: rootB, context: 'root:' + rootB, profile: 'PathFake' }); terminals.push(other);
  chrome = await launchChrome(['--headless=new', '--window-size=1440,1000'], env); page = await connectPage(chrome.port);
  const errors = []; page.on('Runtime.exceptionThrown', (p) => { const message = p.exceptionDetails.exception?.description || p.exceptionDetails.text; errors.push(message); logs.push(message); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') logs.push(p.args.map((a) => a.value || a.description).join(' ')); });
  await page.send('Runtime.enable'); await page.send('Page.enable'); await page.send('Page.navigate', { url: url + '/?t=' + token });
  await waitDOM('document.documentElement?.dataset.ready === "1"');
  await ev("(async()=>{window.pathBridge=await import('/js/vsbridge.js');window.pathBus=(await import('/js/util.js')).bus})()");
  // The right panel opens on 「文件」 by default (Argo's own tree and tabs); this suite drives the VS Code bridge, so it asks for the editor panel.
  await ev("(async()=>{const f=await import('/js/file-explorer.js'); f.setRightPanel('editor');})()");
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootB)});pathBus.emit('editor-show',{ctx:${JSON.stringify('root:' + rootB)},root:${JSON.stringify(rootB)}});__loom.term.focusTerminal(${JSON.stringify(other.id)})`);
  await connectVisible('root:' + rootB);
  // Actual xterm link provider, fed a line in its own rendered buffer.
  await ev(`__loom.agents.closeDrawer(); __loom.switchContext(${JSON.stringify('root:' + rootA)}); window.pane=__loom.term.paneOf(${JSON.stringify(lead.id)}); void 0`);
  assert.equal(await ev('__loom.code.source()?.context'), 'root:' + rootB, 'switching the left terminal context retains the independently selected editor tab');
  await ev(`new Promise(r=>pane.term.write('\\r\\n'+${JSON.stringify('`' + png + '` ' + pdf + ' ' + source.replace('中文 file.js', 'plain.js') + ':9:4' + '\r\n' + [html, md, xlsx, csv, log, json, bin + ':2'].join(' '))}+'\\r\\n',r))`);
  await fs.writeFile(path.join(cwd, 'src/plain.js'), Array.from({ length: 30 }, (_, i) => `// line ${i + 1}`).join('\n') + '\n');
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  assert.ok(await ev(`links.some(l=>l.text.includes(${JSON.stringify(pdf)}))`));
  // FT3-02: a plain click opens the file menu (like a URL link); ⌘/Ctrl+click stays the default action.
  const menuItems = () => ev(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].map((x) => x.textContent.trim())`);
  // ⌘/Ctrl+click is the default action: the file opens read-only in an Argo tab (U23), whatever its kind;
  // VS Code is one menu entry away (the bridge below is what 「在 VS Code 中打开」 drives).
  const filePane = (p) => `[...document.querySelectorAll('.file-view-pane')].find((e) => e.dataset.file === ${JSON.stringify(p)})`;
  const ctrlClick = (p) => ev(`links.find(l=>l.text===${JSON.stringify(p)}).activate(new MouseEvent('click',{ctrlKey:true,metaKey:true}))`);
  const closeFile = async (p) => { await ev(`__loom.term.closePane(${JSON.stringify(`file:${ws.id}@${p}`)}, { ask: false })`); await waitDOM(`!${filePane(p)}`); };
  const openFile = async (p, ready) => { await ctrlClick(p); await waitDOM(`!!${filePane(p)} && (${ready})`); };
  const viaMenu = async (p, label) => {
    await until('no menu left open', () => ev(`!document.querySelector('[role=menu]')`));
    await ev(`links.find(l=>l.text===${JSON.stringify(p)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
    await until('menu item ' + label, async () => (await menuItems()).some((x) => x.replace(/(Ctrl|⌘)\+点击$/, '') === label));
    await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim().replace(/(Ctrl|⌘)\\+点击$/, '') === ${JSON.stringify(label)})`);
  };
  await ev(`pane.focus(); links.find(l=>l.text===${JSON.stringify(pdf)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
  assert.equal(await ev('!!document.querySelector(".artifact-frame")'), false, 'a plain click does not preview');
  const items = await until('file menu', async () => { const m = await menuItems(); return m.length ? m : false; });
  assert.deepEqual(items.map((x) => x.replace(/(Ctrl|⌘)\+点击$/, '')), ['在 Argo 标签页打开', '在文件树中定位', '预览', '在 VS Code 中打开', '下载', '在所在目录新建终端', '复制路径', '复制相对路径'], 'file menu: ' + items.join('|'));
  // WebKit may focus a background editor as it finishes loading. Exercise
  // the focus transfer explicitly even if this particular load was fast.
  await ev(`document.querySelector('.code-frame:not([hidden]) iframe').focus()`);
  await until('file menu retains focus over a late editor load', () => ev(`!!document.activeElement?.closest('[role=menu]')`));
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until('menu closed, keys back in the terminal', () => ev(`!document.querySelector('[role=menu]') && document.activeElement === pane.term.textarea`));
  // 复制相对路径 is relative to the deepest workspace root.
  await ev(`window.__copied=null; Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (s) => { window.__copied = s; } } }); links.find(l=>l.text===${JSON.stringify(pdf)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
  await until('menu', async () => (await menuItems()).length);
  await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === '复制相对路径')`);
  await until('relative path copied', () => ev('window.__copied === "sub/paper.pdf"'));
  // 下载 in a plain browser is the browser's own download of /api/download.
  const downloads = path.join(base, 'browser-downloads'); await fs.mkdir(downloads);
  await page.send('Page.setDownloadBehavior', { behavior: 'allow', downloadPath: downloads });
  await ev(`links.find(l=>l.text===${JSON.stringify(pdf)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
  await until('menu', async () => (await menuItems()).length);
  await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === '下载')`);
  await until('browser download', async () => { try { return (await fs.readFile(path.join(downloads, 'paper.pdf'), 'utf8')).startsWith('%PDF-1.4'); } catch { return false; } });
  // FT131-03: a directory link offers 打包下载 (no single-file 下载); the zip
  // holds the files inside and the toast counts the link that leaves it.
  const folder = path.join(cwd, '报告 [1]');
  await fs.mkdir(folder); await fs.writeFile(path.join(folder, 'a.txt'), 'inside'); await fs.symlink(env.HOME, path.join(folder, 'home'));
  await fs.symlink(path.join(env.HOME, '.bashrc-missing'), path.join(folder, 'gone'));
  await fs.writeFile(path.join(env.HOME, 'secret.txt'), 'secret'); await fs.symlink(path.join(env.HOME, 'secret.txt'), path.join(folder, 'escape.txt'));
  await ev(`new Promise(r=>pane.term.write('\\r\\n'+${JSON.stringify('`' + folder + '`')}+'\\r\\n',r))`);
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  await until('directory link', () => ev(`links.some(l=>l.text===${JSON.stringify(folder)})`));
  const openFolderMenu = async (label) => {
    await ev(`links.find(l=>l.text===${JSON.stringify(folder)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
    const m = await until('directory menu', async () => { const m = await menuItems(); return m.length ? m : false; });
    assert.ok(m.includes(label) && !m.includes('下载') && !m.includes('下载到 Mac'), 'directory menu: ' + m.join('|'));
    await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === ${JSON.stringify(label)})`);
  };
  await openFolderMenu('打包下载');
  const zip = await until('browser zip', async () => { try { const b = await fs.readFile(path.join(downloads, '报告 [1].zip')); return b.subarray(-22, -18).equals(Buffer.from('PK\x05\x06', 'latin1')) && b; } catch { return false; } });
  assert.ok(zip.includes(Buffer.from('报告 [1]/a.txt')) && !zip.includes(Buffer.from('escape.txt')) && !zip.includes(Buffer.from('secret')), 'zip entries');
  await waitDOM(`document.querySelector('.toasts')?.textContent.includes('正在下载 报告 [1].zip：1 个文件；跳过 3 项')`);
  // FT3-04: a csv, a log and a JSON file are plain read-only text in their Argo tab (the whole file when it is small).
  const lineTexts = (p) => ev(`[...${filePane(p)}.querySelectorAll('.file-line code')].map((c) => c.textContent)`);
  await openFile(csv, `${filePane(csv)}.querySelector('.file-line')`);
  assert.deepEqual((await lineTexts(csv)).slice(0, 2).map((t) => t.replace(/\r$/, '')), ['组,CTR,备注', 'B,1.05%,"含,逗号"'], 'csv rows stay as written');
  await closeFile(csv);
  await openFile(log, `${filePane(log)}.querySelectorAll('.file-line').length === 2500`);
  const logLines = await lineTexts(log);
  assert.deepEqual([logLines.length, logLines[0], logLines.at(-1)], [2500, '2026-11-06 第 1 行 INFO 日志', '2026-11-06 第 2500 行 INFO 日志'], 'the whole small log is shown');
  assert.equal(await ev(`${filePane(log)}.querySelector('.file-status').textContent`), '', 'a complete file has no 「显示文件开头部分」 note');
  await closeFile(log);
  await openFile(json, `${filePane(json)}.querySelector('.file-line')`);
  assert.equal(JSON.parse((await lineTexts(json))[0]).data.ads[0].style_id, 7, 'JSON shows its source text');
  await closeFile(json);
  // FT31-02: hovering a path with a line shows the lines around it, with 打开.
  const plainLine = path.join(cwd, 'src/plain.js') + ':9:4';
  await ev(`links.find(l=>l.text===${JSON.stringify(plainLine)}).hover(new MouseEvent('mousemove',{clientX:300,clientY:300}))`);
  const peekView = await until('code peek', () => ev(`(() => { const p = document.querySelector('.code-peek'); return p && { on: p.querySelector('.peek-line.on')?.textContent, lines: [...p.querySelectorAll('.peek-no')].map((n) => +n.textContent), acts: [...p.querySelectorAll('button')].map((b) => b.textContent), title: pane.host.title }; })()`));
  assert.deepEqual(peekView, { on: '9// line 9', lines: [4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14], acts: ['打开', '引用给 Agent…'], title: '' }, JSON.stringify(peekView));
  await ev(`links.find(l=>l.text===${JSON.stringify(plainLine)}).leave()`);
  await until('peek hidden after leaving', () => ev(`!document.querySelector('.code-peek')`));
  await ev(`links.find(l=>l.text===${JSON.stringify(bin + ':2')}).hover(new MouseEvent('mousemove',{clientX:300,clientY:300}))`);
  await pause(1200);
  assert.equal(await ev(`!!document.querySelector('.code-peek')`), false, 'a binary file gets no peek');
  await ev(`links.find(l=>l.text===${JSON.stringify(bin + ':2')}).leave()`);
  await openFile(pdf, `${filePane(pdf)}.querySelector('iframe.file-pdf')`); await closeFile(pdf);
  await openFile(png, `${filePane(png)}.querySelector('img.file-image')?.naturalWidth === 1`); await closeFile(png);
  // FT91-01: a zoned time hovers in the user's zone (usertz, set above) with no
  // underline or pointer and the screen text untouched; one already written
  // in +08:00 gets nothing.
  await until('page has the user zone', () => ev(`import('/js/time-hints.js').then((m) => m.userZone() === 'Asia/Shanghai')`));
  await ev(`new Promise(r=>pane.term.write('\\r\\n重置于2026-11-03T17:45:00Z 日志 2026-11-03T17:45:00+08:00\\r\\n',r))`);
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  const zoned = await until('zoned time link', () => ev(`(() => { const l = links.find((x) => x.text === '2026-11-03T17:45:00Z'); return l && (l.hover(new MouseEvent('mousemove')), { deco: l.decorations, title: pane.host.title, same: links.some((x) => x.text.includes('+08:00')) }); })()`));
  assert.deepEqual(zoned.deco, { underline: false, pointerCursor: false });
  assert.match(zoned.title, /^= 11-04 01:45 周三（Asia\/Shanghai，用户时区）· \d+ 天前$/);
  assert.equal(zoned.same, false, 'a time already in the user offset gets no hint');
  assert.ok(await ev(`(() => { const b = pane.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes('重置于2026-11-03T17:45:00Z 日志')) return true; return false; })()`), 'screen text unchanged');
  await ev(`links.find((x) => x.text === '2026-11-03T17:45:00Z').leave()`);
  assert.equal(await ev('pane.host.title'), '');
  // FT3-01 routes outside the Mac client: every local file opens in an Argo
  // tab; Markdown and previewable files say 预览, the rest say 在 Argo 标签页打开.
  const hover = (p) => ev(`(links.find(l=>l.text===${JSON.stringify(p)}).hover(new MouseEvent('mousemove')), pane.host.title)`);
  assert.match(await hover(md), /点击预览 /); assert.match(await hover(html), /点击在 Argo 标签页打开 /); assert.match(await hover(xlsx), /点击在 Argo 标签页打开 /);
  // ⌘/Ctrl+click opens an Argo tab for every kind. The Markdown editor opens
  // source first; its explicit preview still renders the original heading.
  await openFile(md, `${filePane(md)}.querySelector('.file-source-input')`);
  await ev(`[...${filePane(md)}.querySelectorAll('.file-actions button')].find(b=>b.textContent==='预览 Markdown').click()`);
  await waitDOM(`${filePane(md)}.querySelector('article.file-markdown .fmd-h1')?.textContent === 'notes'`);
  await closeFile(md);
  await openFile(html, `${filePane(html)}.querySelector('iframe.file-html')`); await closeFile(html);
  await openFile(xlsx, `${filePane(xlsx)}.querySelector('.file-empty, .file-line')`); await closeFile(xlsx);
  // 「在 VS Code 中打开」 is the explicit editor route, with the same bridge messages as before.
  const plain = path.join(cwd, 'src/plain.js');
  await ev(`window.savedLink = links.find(l=>l.text===${JSON.stringify(plain + ':9:4')}); void 0`);
  await viaMenu(plain + ':9:4', '在 VS Code 中打开');
  // The explicit link shows root A's retained editor tab; that window becomes
  // visible only now, so its extension connection has to come online before
  // the queued open can be delivered.
  await connectVisible('root:' + rootA);
  await until('terminal code route', () => opened.some((m) => m.path === plain && m.root === rootA && m.line === 9 && m.column === 4));
  assert.equal(await ev('__loom.code.source()?.context'), 'root:' + rootA, 'the explicit terminal file link activates its matching retained editor tab');
  await viaMenu(md, '在 VS Code 中打开');
  await until('markdown editor route', () => opened.some((m) => m.path === md));
  await viaMenu(xlsx, '在 VS Code 中打开');
  await until('office editor route outside the Mac client', () => opened.some((m) => m.path === xlsx && !m.markdown));
  // In the Mac client the link opens the same Argo tab (no Quick Look round trip to the shell); the hover still
  // names the route, and a file over 20 MiB stays a link that reads as code.
  await ev(`window.__posts=[]; window.webkit={messageHandlers:{loom:{postMessage:(m)=>{__posts.push(m); if (m.type==='artifact') setTimeout(()=>dispatchEvent(new CustomEvent('loom:artifact-result',{detail:{id:m.id,ok:true}})))}}}}; void 0`);
  await ev(`new Promise(r=>pane.term.write('\\r\\n'+${JSON.stringify([html2, xlsx2, big].join(' '))}+'\\r\\n',r))`);
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  await until('Mac client links', () => ev(`[${JSON.stringify(html2)},${JSON.stringify(xlsx2)},${JSON.stringify(big)}].every(p=>links.some(l=>l.text===p))`));
  assert.match(await hover(html2), /点击预览 /); assert.match(await hover(xlsx2), /点击预览 /); assert.match(await hover(big), /点击在 Argo 标签页打开 /);
  for (const p of [html2, xlsx2]) { await openFile(p, `${filePane(p)}.querySelector('iframe.file-html, .file-empty, .file-line')`); await closeFile(p); }
  assert.ok(await ev(`!__posts.some((m) => m.type === 'artifact')`), 'the Mac shell is not asked to preview: the file opens in its Argo tab');
  // FT3-02 in the Mac client: 下载到 Mac goes to the shell with this window's file identity;
  // a shell without the capability is asked to upgrade, nothing is posted.
  await ev(`window.loom = { ...(window.loom || {}), shell: { build: 1, caps: ['file.download'] } }; window.__posts = []; window.webkit.messageHandlers.loom.postMessage = (m) => { __posts.push(m); if (m.type === 'fileDownload') setTimeout(() => window.loomFileTransfer.receive({ id: m.id, ...window.__answer })); }; window.__answer = { phase: 'done', name: 'mac 2.html', revealed: true }; void 0`);
  await ev(`links.find(l=>l.text===${JSON.stringify(html2)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
  await until('menu', async () => (await menuItems()).includes('下载到 Mac'));
  await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === '下载到 Mac')`);
  await until('fileDownload posted', () => ev(`__posts.some((m) => m.type === 'fileDownload' && m.file.path === ${JSON.stringify(html2)} && m.file.ws === ${JSON.stringify(ws.id)} && m.file.terminal === ${JSON.stringify(lead.id)})`));
  await waitDOM(`document.querySelector('.toasts')?.textContent.includes('已下载到「下载」：mac 2.html')`);
  // BG75-01: the shell asks on the Mac first; a cancel and an executable (not selected in Finder) read as such.
  const macDownload = async (answer, text) => {
    await ev(`window.__answer = ${JSON.stringify(answer)}; links.find(l=>l.text===${JSON.stringify(html2)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
    await until('menu', async () => (await menuItems()).includes('下载到 Mac'));
    await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === '下载到 Mac')`);
    await waitDOM(`document.querySelector('.toasts')?.textContent.includes(${JSON.stringify(text)})`);
  };
  await macDownload({ phase: 'cancelled' }, '已取消下载 mac.html');
  await macDownload({ phase: 'done', name: 'x.command', revealed: false }, '已下载到「下载」：x.command（可执行文件，没有在 Finder 中选中');
  // FT131-03 in the Mac client: the directory goes as fileDownload with the planned numbers.
  await ev(`window.loom.shell = { build: 1, caps: ['file.download', 'file.download.dir'] }; window.__posts = []; window.__answer = { phase: 'done', name: '报告 [1].zip', revealed: true, skipped: 3 }; void 0`);
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  await until('directory link', () => ev(`links.some(l=>l.text===${JSON.stringify(folder)})`));
  await openFolderMenu('打包下载到 Mac');
  await until('directory fileDownload posted', () => ev(`__posts.some((m) => m.type === 'fileDownload' && m.file.path === ${JSON.stringify(folder)} && m.file.terminal === ${JSON.stringify(lead.id)} && m.dir?.files === 1 && m.dir?.bytes === 6)`));
  await waitDOM(`document.querySelector('.toasts')?.textContent.includes('已下载到「下载」：报告 [1].zip（已在 Finder 中选中）；跳过 3 项')`);
  await ev(`window.loom.shell = { build: 1, caps: ['file.download'] }; window.__posts = []; void 0`);
  await openFolderMenu('打包下载到 Mac');
  await waitDOM(`document.querySelector('.toasts')?.textContent.includes('才能使用「打包下载到 Mac」')`);
  assert.ok(await ev(`!__posts.some((m) => m.type === 'fileDownload')`), 'a shell without file.download.dir gets no directory fileDownload');
  await ev(`window.loom.shell = { build: 1, caps: [] }; window.__posts = []; links.find(l=>l.text===${JSON.stringify(html2)}).activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
  await until('menu', async () => (await menuItems()).includes('下载到 Mac'));
  await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === '下载到 Mac')`);
  await waitDOM(`document.querySelector('.toasts')?.textContent.includes('需要把 Mac 上的 Argo 升级到新版本才能使用「下载到 Mac」')`);
  assert.ok(await ev(`!__posts.some((m) => m.type === 'fileDownload')`), 'an old shell gets no fileDownload');
  await ev('delete window.webkit; delete window.loom.shell');
  // FT131-02: a directory path offers a terminal or an Agent there (a file:
  // a terminal in its directory), as the sidebar's 新建终端 / 新建 Agent… do;
  // another repo's directory opens in that repo's context. A directory outside
  // the workspace is no link at all (loomd stats only inside it).
  const pkgB = path.join(rootB, 'pkg'), srcDir = path.join(cwd, 'src'), outside = path.join(base, 'outside');
  await fs.mkdir(pkgB); await fs.mkdir(outside);
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)}); window.pane=__loom.term.paneOf(${JSON.stringify(lead.id)}); void 0`);
  await ev(`new Promise(r=>pane.term.write('\\r\\n'+${JSON.stringify([pkgB, srcDir, outside].join(' '))}+'\\r\\n',r))`);
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  const linkAt = (p) => `links.find(l=>l.text===${JSON.stringify(p)})`;
  await until('directory links', () => ev(`!!${linkAt(pkgB)} && !!${linkAt(srcDir)}`));
  assert.ok(!(await ev(`!!${linkAt(outside)}`)), 'a directory outside the workspace is not a link');
  const known = new Set(terminals.map((t) => t.id));
  const newAt = (dir) => until('a new terminal in ' + dir, async () => (await api('/api/terminals?ws=' + ws.id)).find((t) => t.cwd === dir && !known.has(t.id)));
  const pick = async (link, label) => {
    await ev(`${link}.activate(new MouseEvent('click',{clientX:200,clientY:200}))`);
    await until('menu item ' + label, async () => (await menuItems()).includes(label));
    await click(`[...document.querySelectorAll('[role=menu] [role=menuitem]')].find((x) => x.textContent.trim() === ${JSON.stringify(label)})`);
  };
  await pick(linkAt(pkgB), '在这里新建终端');
  const atPkg = await newAt(pkgB); terminals.push(atPkg); known.add(atPkg.id);
  assert.equal(atPkg.context, 'root:' + rootB, 'another repo\'s directory gets its terminal in that repo\'s context');
  await until('the page shows that context', () => ev(`__loom.app.ui.ctx === ${JSON.stringify('root:' + rootB)}`));
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)}); void 0`);
  await pick(linkAt(srcDir), '在这里新建 Agent…');
  await until('Agent menu', () => ev(`[...document.querySelectorAll('.menu [role^=menuitem]')].some((b) => /PathFake/.test(b.textContent))`));
  await ev(`[...document.querySelectorAll('.menu [role^=menuitem]')].find((b) => /PathFake/.test(b.textContent)).click()`);
  const agentHere = await newAt(srcDir); terminals.push(agentHere); known.add(agentHere.id);
  assert.ok(agentHere.agent, 'the Agent starts in that directory: ' + JSON.stringify(agentHere));
  await pick(linkAt(pdf), '在所在目录新建终端');
  const atFile = await newAt(cwd); terminals.push(atFile); known.add(atFile.id);
  // WF-11: a task terminal's file link, sent to VS Code, opens in the task's multi-root editor
  // (cross-repo search keeps every task folder), never a new one-repo tab.
  const repos = [path.join(env.HOME, 'repo-x'), path.join(env.HOME, 'repo-y')];
  for (const directory of repos) {
    await fs.mkdir(directory); await fs.writeFile(path.join(directory, 'x.go'), 'package x\n'.repeat(20));
    const g = (...args) => execFileSync('/usr/bin/git', ['-c', 'user.name=fixture', '-c', 'user.email=fixture@example.com', ...args], { cwd: directory, env, stdio: 'pipe' });
    g('init', '-qb', 'main'); g('add', '.'); g('commit', '-qm', 'fixture');
    await api('/api/projects/' + ws.projectId + '/roots', 'POST', { path: directory });
  }
  const taskContext = 'task:wf11';
  const task = await api('/api/workspaces/' + ws.id + '/tasks', 'POST', { name: 'wf11', repos });
  const taskRoots = task.repos.map((r) => r.path), taskFile = path.join(taskRoots[0], 'x.go');
  const taskTerm = await api('/api/agents', 'POST', { ws: ws.id, cwd: taskRoots[0], context: taskContext, profile: 'PathFake' }); terminals.push(taskTerm);
  await ev("__loom.bus.emit('transport-reconnect')"); // re-read workspaces and terminals created over the API
  await until('task context in the page', () => ev(`(__loom.app.ws.tasks||[]).some(t=>t.name==='wf11'&&t.roots.length===2)`));
  await ev(`__loom.switchContext(${JSON.stringify(taskContext)})`);
  await until('task terminal pane', () => ev(`!!__loom.term.paneOf(${JSON.stringify(taskTerm.id)})`));
  await ev(`window.pane=__loom.term.paneOf(${JSON.stringify(taskTerm.id)}); void 0`);
  await ev(`new Promise(r=>pane.term.write('\\r\\n'+${JSON.stringify(taskFile + ':7:2')}+'\\r\\n',r))`);
  await ev(`window.links=[]; (async()=>{const b=pane.term.buffer.active;for(let y=1;y<=b.length;y++)links.push(...await pane.linksOf(y));})() `);
  await until('task file link', () => ev(`links.some(l=>l.text===${JSON.stringify(taskFile + ':7:2')})`));
  await viaMenu(taskFile + ':7:2', '在 VS Code 中打开');
  await connectVisible(taskContext);
  await until('task link opened in the multi-root window', () => opened.some((m) => m.path === taskFile && m.root === [...taskRoots].sort().join(',') && m.line === 7 && m.column === 2));
  const taskSource = await ev('__loom.code.source()');
  assert.equal(taskSource.context, taskContext, 'the task link activates the task editor');
  assert.deepEqual([...taskSource.folders].sort(), [...taskRoots].sort(), 'the task editor keeps every task folder');
  assert.equal(await ev(`__loom.app.ui.editorTabs.tabs.filter(t=>t.roots.length===1&&t.roots[0]===${JSON.stringify(taskRoots[0])}).length`), 0, 'no single-repo tab was opened for the task file');
  const secondWS = await createProjectFixture((p,b,m)=>api(p,m,b), 'another workspace', [rootB]);
  await ev(`__loom.switchWorkspace(${JSON.stringify(secondWS.id)})`);
  const count = opened.length; await ev('savedLink.activate(new MouseEvent("click",{ctrlKey:true,metaKey:true}))');
  await waitDOM('document.querySelector(".toasts")?.textContent.includes("来源工作区或上下文已关闭")');
  assert.equal(opened.length, count, 'a stale source cannot open in another workspace');
  assert.deepEqual(errors, []);
  console.log('PASS terminal real xterm link provider: ⌘/Ctrl+click opens an Argo file tab (code/image/PDF/HTML/Markdown/Office/csv/log/JSON), the file menu offers the Argo tab, VS Code (editor bridge), download (browser and Mac), terminal/Agent here, copy; code peek; stale workspace rejected; no page exceptions');
} catch (error) {
  console.error(logs.join('').slice(-5000));
  console.error('Bridge opens:', JSON.stringify(opened));
  if (page) console.error(await ev('document.body.innerText').catch(() => 'page unavailable'));
  throw error;
} finally {
  page?.close(); await chrome?.close();
  for (const terminal of terminals) { try { await api(`/api/terminals/${terminal.id}`, 'DELETE'); } catch { /* own daemon exited */ } }
  if (ptydPID) {
    const vars = await fs.readFile(`/proc/${ptydPID}/environ`, 'utf8').catch(() => '');
    if (vars.split('\0').includes('XDG_STATE_HOME=' + env.XDG_STATE_HOME)) { try { process.kill(ptydPID, 'SIGTERM'); } catch { /* exited */ } }
  }
  if (daemon) { const ended = daemon.exitCode !== null || daemon.signalCode !== null ? Promise.resolve() : once(daemon, 'exit'); try { process.kill(-daemon.pid, 'SIGKILL'); } catch { /* exited */ } await ended; }
  for (const peer of peers) peer.destroy();
  if (fakeVS) await new Promise((r) => fakeVS.close(r));
  await fs.rm(base, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
}
