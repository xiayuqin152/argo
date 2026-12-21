// Real loomd + private ptyd/VS Code protocol fixtures + headless Chromium.
// Covers the Agent message composer: compact one-line layout, IME candidate
// Enter, Shift+Enter, duplicate submit, network failure, busy queue, drop
// staging and the delivery-stage timings. No PTY, real Agent CLI, model or
// user service is invoked; HOME/XDG and the loopback port are private.
//
//   node web/dev/e2e-input.mjs [--loomd <path>] [--shots <dir>]
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import net from 'node:net';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

// Default: build loomd from this worktree; --loomd may name a prebuilt binary.
const argv = process.argv.slice(2);
const binary = loomdBinary(argv);
const shots = shotsDir(argv, process.env.LOOM_INPUT_SCRATCH || '/tmp/argo-interaction-input-20261101');
const scratch = process.env.LOOM_INPUT_SCRATCH || '/tmp/argo-interaction-input-20261101';
await fs.mkdir(scratch, { recursive: true });
const base = await fs.mkdtemp(path.join(scratch, 'e2e-'));
const env = { ...runMarker(), PATH: safePath(), SHELL: '/bin/bash', LANG: 'C.UTF-8' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime', XDG_CONFIG_DIRS: 'config-dirs', XDG_DATA_DIRS: 'data-dirs' })) {
  env[key] = path.join(base, dir); await fs.mkdir(env[key], { mode: 0o700 });
}
trackTestEnv(env);
const bin = path.join(base, 'bin'); await fs.mkdir(bin);
for (const name of ['claude', 'codex', 'gemcc', 'dscc', 'altcc', 'context-fixture']) await fs.writeFile(path.join(bin, name), '#!/bin/sh\nexit 127\n', { mode: 0o700 });
env.PATH = bin + ':' + env.PATH;
const state = path.join(env.XDG_STATE_HOME, 'loom'), config = path.join(env.XDG_CONFIG_HOME, 'loom');
await fs.mkdir(path.join(state, 'vscode'), { recursive: true }); await fs.mkdir(config);
await fs.writeFile(path.join(config, 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'Context fixture', engine: 'claude', command: 'context-fixture' }] }));

const inputs = [], terms = new Map(), clients = new Set(), subscribers = new Set(), attachedPeers = new Map(), logs = [], results = [];
const errors = [];
let nextTerm = 0, daemon, chrome, page, vscodeHTTP, ptyFixture, url, api;
// AG-06: the fixture CLI's screen for loomd's composer check. 'busy-until-esc'
// shows a running turn until Esc arrives after screenSince, then the empty
// prompt. null keeps the old behaviour (no screen op).
let screenMode = null, screenSince = 0;
const busyScreen = { cols: 100, rows: 30, lines: ['✻ Working… (esc to interrupt)', '❯ '], cursor_x: 2, cursor_y: 1 };
const idleScreen = { cols: 100, rows: 30, lines: ['', '❯ '], cursor_x: 2, cursor_y: 1 };
// Claude Code 2.1.289's permission dialog (composer report r7).
const permissionScreen = { cols: 80, rows: 30, cursor_x: 1, cursor_y: 3, cursor_hidden: true,
  lines: [' sleep 5; rm -rf build', ' Do you want to proceed?', ' ❯ 1. Yes', '   2. Yes, and always allow access to build from this project', '   4. No', '', ' Esc to cancel · Tab to amend'] };
function fixtureScreen(id) {
  if (screenMode === 'permission') return permissionScreen;
  const esc = inputs.some((x) => x.id === id && x.text === '\x1b' && x.at >= screenSince);
  return screenMode === 'busy-until-esc' && !esc ? busyScreen : idleScreen;
}
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(label, fn, timeout = 15000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { const r = await fn(); if (r) return r; await pause(20); }
  throw new Error('Timed out: ' + label);
}
function frame(kind, payload) {
  const body = kind === 'J' ? Buffer.from(JSON.stringify(payload)) : Buffer.from(payload), head = Buffer.alloc(5);
  head[0] = kind.charCodeAt(0); head.writeUInt32BE(body.length, 1); return Buffer.concat([head, body]);
}
function fixturePTY(socket) {
  clients.add(socket); socket.on('close', () => { clients.delete(socket); subscribers.delete(socket); attachedPeers.delete(socket); });
  // loomd may drop a connection while a reply is on its way (a request it
  // gave up on, its own shutdown): an EPIPE then is its business, and an
  // unhandled one would kill this script before its cleanup (int44).
  socket.on('error', (e) => logs.push(`fixture ptyd socket: ${e.code || e.message}\n`));
  let buffer = Buffer.alloc(0), attached;
  const reply = (v) => socket.write(frame('J', v));
  socket.on('data', (chunk) => {
    buffer = Buffer.concat([buffer, chunk]);
    while (buffer.length >= 5 && buffer.length >= 5 + buffer.readUInt32BE(1)) {
      const kind = String.fromCharCode(buffer[0]), size = buffer.readUInt32BE(1), body = buffer.subarray(5, 5 + size); buffer = buffer.subarray(5 + size);
      if (attached) { if (kind === 'D') inputs.push({ id: attached, text: body.toString(), source: 'terminal', at: performance.now() }); continue; }
      const req = JSON.parse(body);
      if (req.op === 'hello') { reply({ ok: true, version: 1, pid: process.pid }); continue; }
      if (req.op === 'subscribe') { subscribers.add(socket); reply({ ok: true }); continue; }
      if (req.op === 'list') { reply({ ok: true, terminals: [...terms.values()] }); continue; }
      if (req.op === 'create') {
        const s = req.spec, info = { id: 'context-fixture-' + ++nextTerm, ws: s.ws, cwd: s.cwd, cwdNow: s.cwd, context: s.context,
          command: s.command || ['/bin/bash'], title: s.title || 'Shell fixture', agent: s.agent, cols: s.cols || 100, rows: s.rows || 30, alive: true, pid: 0, created: new Date().toISOString() };
        terms.set(info.id, info); reply({ ok: true, terminal: info });
        for (const sub of subscribers) sub.write(frame('J', { type: 'created', id: info.id }));
        continue;
      }
      const term = terms.get(req.id);
      if (!term) { reply({ ok: false, error: 'fixture terminal not found' }); continue; }
      if (req.op === 'get') reply({ ok: true, terminal: term });
      else if (req.op === 'input' || req.op === 'input-agent') {
        if (req.op === 'input-agent') {
          assert.equal(req.run, term.agent.run);
          assert.equal(req.launch, term.agent.launch);
        }
        const text = Buffer.from(req.data, 'base64').toString();
        inputs.push({ id: req.id, text, source: 'delivery', at: performance.now() }); reply({ ok: true });
        // Echo what a terminal would show: paste markers and lone keys such as
        // the Esc of 打断并发送 are not drawn.
        const visible = text.replace(/\x1b\[(?:200|201)~/g, '').replace(/\x1b/g, '').replace(/\r?\n/g, '\r\n');
        for (const [peer, id] of attachedPeers) if (id === req.id) peer.write(frame('D', visible));
      } else if (req.op === 'attach') {
        attached = req.id; attachedPeers.set(socket, attached); reply({ ok: true, terminal: term });
        // `end` is the replay boundary current pages require (termflow.js);
        // without it the page refuses the stream and nothing is drawn.
        reply({ type: 'snapshot', cols: term.cols, rows: term.rows, modes: { '2004': true }, offset: 0, end: 0, prefix: 0, resume: false });
        socket.write(frame('D', '\x1b[?2004hIsolated Agent input fixture\r\n> '));
      } else if (req.op === 'rename') { term.title = req.title; reply({ ok: true }); }
      else if (req.op === 'resize') reply({ ok: true });
      else if (req.op === 'screen' && screenMode) reply({ ok: true, screen: fixtureScreen(req.id) });
      else if (req.op === 'kill') { terms.delete(req.id); reply({ ok: true }); }
      else reply({ ok: true, allowed: false });
    }
  });
}

const ev = (js) => page.evaluate(js);
const selector = (id, child = '') => `[data-term="${id}"] ${child}`.trim();
const dom = (id, child) => `document.querySelector(${JSON.stringify(selector(id, child))})`;
async function untilDom(js, label, timeout = 15000) { return until(label, () => ev(js), timeout); }
async function key(key, code, number, text, modifiers = 0) {
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key, code, windowsVirtualKeyCode: number, nativeVirtualKeyCode: number, modifiers, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key, code, windowsVirtualKeyCode: number, nativeVirtualKeyCode: number, modifiers });
}
async function click(query) {
  const point = await ev(`(() => { const e=${query}; if(!e) throw Error('missing click target'); const b=e.getBoundingClientRect(); return {x:b.x+b.width/2,y:b.y+b.height/2}; })()`);
  for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount: 1 });
}
async function doubleClick(query) {
  const point = await ev(`(() => { const e=${query}; if(!e) throw Error('missing click target'); const b=e.getBoundingClientRect(); return {x:b.x+b.width/2,y:b.y+b.height/2}; })()`);
  for (const clickCount of [1, 2]) {
    for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount });
  }
}
async function screenshot(name) {
  const { data } = await page.send('Page.captureScreenshot', { format: 'png' });
  const output = path.join(shots, name + '.png'); await fs.writeFile(output, Buffer.from(data, 'base64')); return output;
}
async function reset() { await api('/api/agents/' + a.agent.run + '/reset', 'POST'); }
// DELETE /queue takes the ids it withdraws (BG76-02).
async function clearQueue() {
  const v = await api('/api/agents/' + a.agent.run + '/queue');
  await api('/api/agents/' + a.agent.run + '/queue', 'DELETE', { ids: [...v.items, ...(v.later || [])].map((x) => x.id) });
}
// The composer's status is the only place the user sees the stage; poll it.
async function waitStatus(want, timeout = 5000) {
  await untilDom(`${dom(a.id, '.dq-status')}?.textContent.includes(${JSON.stringify(want)})`, 'status ' + want, timeout);
  return performance.now();
}
// A real CJK candidate confirm: marked keydown while composing, the commit,
// then the browser's final unmarked Enter (the WebKit ordering).
async function imeConfirm(preedit, committed) {
  await page.send('Input.imeSetComposition', { text: preedit, selectionStart: preedit.length, selectionEnd: preedit.length });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Process', code: 'Enter', windowsVirtualKeyCode: 229, nativeVirtualKeyCode: 229 });
  await page.send('Input.insertText', { text: committed });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 });
}
// holdQueue holds the page's queue POST after loomd answered it: the paste
// and its Enter are in the PTY, the page has not heard back. A test can look
// at an in-flight send however fast loomd answers. The gate is a fetch wrapper
// in the page (CDP Fetch interception missed a request now and then).
async function holdQueue() {
  await ev(`(() => { window.__plainFetch ??= window.fetch; window.__held = 0; let open; const gate = new Promise((r) => { open = r; });
    window.__openQueue = () => { open(); window.fetch = window.__plainFetch; return true; };
    window.fetch = async (input, init = {}) => { const res = await window.__plainFetch(input, init);
      if (init.method === 'POST' && /\\/api\\/agents\\/[^/]+\\/queue$/.test(new URL(input, location.origin).pathname)) { window.__held++; await gate; } return res; };
    return true; })()`);
  return { held: () => ev('window.__held'), release: () => ev('window.__openQueue()') };
}
async function focusInput() {
  await ev(`${dom(a.id, '.dq-input')}.focus()`);
  await untilDom(`document.activeElement === ${dom(a.id, '.dq-input')}`, 'composer focused');
}
async function fill(value) {
  await ev(`(() => { const t=${dom(a.id, '.dq-input')}; t.value=${JSON.stringify(value)}; t.setSelectionRange(t.value.length, t.value.length); t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
}

let a, b, otherWsId, subCtx, subTermId;
try {
  ptyFixture = net.createServer(fixturePTY); await new Promise((r) => ptyFixture.listen(path.join(state, 'ptyd-v1.sock'), r));
  const port = await freePort(); url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  for (const stream of [daemon.stdout, daemon.stderr]) stream.on('data', (b) => logs.push(b.toString()));
  const token = await until('private fixture token', async () => { try { return (await fs.readFile(path.join(state, 'token'), 'utf8')).trim(); } catch { return false; } });
  api = async (p, method = 'GET', body) => {
    const r = await fetch(url + p, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const data = await r.json(); assert.ok(r.ok, `${p}: ${r.status} ${JSON.stringify(data)}`); return data;
  };
  await until('argo ready', async () => { try { return await api('/api/health'); } catch { return false; } });
  vscodeHTTP = net.createServer((_req, res) => { res.end('<!doctype html>'); });
  await new Promise((r) => vscodeHTTP.listen(path.join(state, 'vscode/server.sock'), r));
  const rootA = path.join(env.HOME, 'repo-a'), rootB = path.join(env.HOME, 'repo-b');
  await fs.mkdir(rootA); await fs.mkdir(rootB);
  subCtx = 'root:' + rootB;
  const { project: projectA, workspace: workspaceA } = await api('/api/projects', 'POST', { name: 'Input acceptance', path: rootA });
  const ws = await api('/api/workspaces/' + workspaceA.id, 'PUT', { name: 'Input acceptance' });
  await api('/api/projects/' + projectA.id + '/roots', 'POST', { path: rootB });
  const otherWs = await createProjectFixture((p, b, m) => api(p, m, b), 'Focus other', [rootB]);
  otherWsId = otherWs.id;
  a = await api('/api/agents', 'POST', { ws: ws.id, cwd: rootA, context: 'root:' + rootA, profile: 'Context fixture' });
  b = await api('/api/agents', 'POST', { ws: otherWs.id, cwd: rootB, context: 'root:' + rootB, profile: 'Context fixture' });
  const subTerm = await api('/api/terminals', 'POST', { ws: ws.id, cwd: rootB, context: subCtx });
  subTermId = subTerm.id;
  await api('/api/agents/' + b.agent.run + '/reset', 'POST');
  await reset();

  chrome = await launchChrome(['--headless=new', '--window-size=1160,820'], env); page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push(p.args.map((x) => x.value ?? x.description).join(' ')); });
  await page.send('Runtime.enable'); await page.send('Page.enable'); await page.send('Network.enable');
  const netLog = new Map();
  const replies = [], cancels = [];
  page.on('Network.requestWillBeSent', (p) => {
    if (p.request.method === 'POST' && /\/api\/agents\/[^/]+\/queue$/.test(new URL(p.request.url).pathname)) netLog.set(p.requestId, { start: performance.now(), body: p.request.postData, attempt: p.request.headers['X-Loom-Attempt'] });
    if (p.request.method === 'POST' && /\/api\/agents\/[^/]+\/reply$/.test(p.request.url)) replies.push({ id: p.requestId, body: JSON.parse(p.request.postData || '{}') });
    if (p.request.method === 'POST' && /\/continue\/cancel$/.test(p.request.url)) cancels.push(p.request.url);
  });
  page.on('Network.responseReceived', (p) => { const r = replies.find((x) => x.id === p.requestId); if (r) r.status = p.response.status; });
  page.on('Network.responseReceived', (p) => { const r = netLog.get(p.requestId); if (r) r.response = performance.now(); });
  await page.send('Page.navigate', { url: `${url}/?t=${token}` });
  await untilDom('document.documentElement?.dataset.ready === "1"', 'page ready');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await untilDom(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, 'workspace A');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)});__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await untilDom(`!!${dom(a.id, '.xterm-screen')}`, 'agent terminal visible');

  // ---- compact composer ----
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, true, { focus: false }))`);
  await untilDom(`!!${dom(a.id, '.dq-composer.dq-compact')}`, 'compact composer');
  const layout = await ev(`(() => { const c=${dom(a.id, '.dq-composer')}, t=${dom(a.id, '.xterm-host')}, ta=${dom(a.id, '.dq-input')};
    const box=${dom(a.id, '.dq-box')}, close=${dom(a.id, '.dq-close')};
    const buttons=[...c.querySelectorAll('button')].filter((b) => !b.hidden).map((b) => ({ cls: b.className, text: b.textContent.trim(), title: b.title, aria: b.getAttribute('aria-label'), icons: b.querySelectorAll('svg').length }));
    const br=box.getBoundingClientRect(), cr=close.getBoundingClientRect();
    return { height: c.getBoundingClientRect().height, inputHeight: ta.getBoundingClientRect().height, terminalBottom: t.getBoundingClientRect().bottom, top: c.getBoundingClientRect().top,
      placeholder: ta.placeholder, title: ta.title, rows: +ta.rows, helper: !!${dom(a.id, '.xterm-helper-textarea')}, buttons,
      closeInBox: close.parentElement === box, closeTopRight: cr.top < br.top + br.height / 2 && cr.right > br.left + br.width / 2 }; })()`);
  assert.ok(layout.height < 100, 'composer is one compact entry, got ' + layout.height);
  assert.ok(layout.terminalBottom <= layout.top, 'the native terminal input is not covered');
  assert.match(layout.placeholder, /^发给 .+：Enter 发送/);
  assert.match(layout.title, /Context fixture/);
  assert.doesNotMatch(layout.placeholder, /可粘贴图片|自动排队/);
  assert.equal(layout.rows, 1);
  assert.equal(layout.helper, true);
  const primaries = layout.buttons.filter((b) => /primary/.test(b.cls));
  assert.equal(primaries.length, 1, 'only one primary send button');
  assert.match(primaries[0].text, /发送/);
  const queue = layout.buttons.find((b) => /dq-queue/.test(b.cls));
  assert.equal(queue.text, '排队', 'queue is a text action, not a second send icon');
  assert.equal(queue.icons, 0);
  for (const b of layout.buttons) { assert.ok(b.title.trim(), 'button has a title: ' + b.cls); assert.ok((b.aria || '').trim(), 'button has an aria-label: ' + b.cls); }
  assert.equal(layout.closeInBox, true, 'close is inside the input box');
  assert.equal(layout.closeTopRight, true, 'close sits at the input box top-right');
  assert.equal(await ev(`!!${dom(a.id, '.dq-to')}`), false, 'the target line is merged into the placeholder');
  results.push(`compact composer ${layout.height.toFixed(1)}px, target in the placeholder, one primary send button, text queue action, close at the input top-right, native terminal input visible`);

  // grows with a multi-line draft, still one field; Shift+Enter never sends
  await focusInput();
  const beforeGrow = inputs.length;
  await fill('第一行');
  await key('Enter', 'Enter', 13, '\r', 8); // Shift+Enter
  await ev(`document.execCommand('insertText', false, '第二行')`);
  await untilDom(`${dom(a.id, '.dq-input')}.getBoundingClientRect().height > ${layout.inputHeight}`, 'multi-line input auto-resizes');
  const grown = await ev(`${dom(a.id, '.dq-input')}.getBoundingClientRect().height`);
  assert.ok(grown > layout.inputHeight, 'the single-line editor grows with its content');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '第一行\n第二行');
  assert.equal(inputs.length, beforeGrow, 'Shift+Enter does not send');
  await fill('');
  results.push(`Shift+Enter keeps the draft multi-line and the compact editor grows (${grown.toFixed(1)}px)`);

  // ---- deferred terminal focus ownership ----
  // A focus request may land in the terminal only if no newer control claimed
  // the keyboard in the same task. These are the actual DOM races reported by
  // the command palette/dialog/composer, without manually refocusing them.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'terminal focus request');
  results.push('a deferred focus still lands in the terminal when nothing else claimed the keyboard');

  await ev(`(() => { __loom.term.focusTerminal(${JSON.stringify(a.id)}); import('/js/palette.js').then((m) => m.openPalette('commands')); })()`);
  await untilDom(`!!document.activeElement?.closest?.('.palette')`, 'palette input');
  await pause(80);
  assert.equal(await ev(`document.activeElement?.getAttribute('role') === 'combobox' && !!document.activeElement.closest('.palette')`), true, 'a stale terminal focus must not steal from the palette');
  const focusPaletteShot = await screenshot('focus-palette');
  await ev(`import('/js/palette.js').then((m) => m.closePalette())`);
  await untilDom(`!document.querySelector('.palette')`, 'palette closed');

  await ev(`(() => { __loom.term.focusTerminal(${JSON.stringify(a.id)}); import('/js/ui.js').then((m) => m.promptDialog('焦点测试')); })()`);
  await untilDom(`!!document.querySelector('.dialog input.text')`, 'dialog input');
  await pause(80);
  assert.equal(await ev(`document.activeElement === document.querySelector('.dialog input.text')`), true, 'a stale terminal focus must not steal from a dialog');
  const focusDialogShot = await screenshot('focus-dialog');
  await key('Escape', 'Escape', 27);
  await untilDom(`!document.querySelector('.dialog')`, 'dialog closed');

  await ev(`(() => { __loom.term.focusTerminal(${JSON.stringify(a.id)}); return import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, true, { focus: true })); })()`);
  await pause(80);
  assert.equal(await ev(`document.activeElement === ${dom(a.id, '.dq-input')}`), true, 'a stale terminal focus must not steal from the composer');
  const focusComposerShot = await screenshot('focus-composer');

  const headPoint = await ev(`(() => { const e=${dom(a.id, '.xterm-screen')}; const b=e.getBoundingClientRect(); return { x: b.x + 20, y: b.y + 20 }; })()`);
  for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...headPoint, button: 'left', clickCount: 1 });
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'pointer focus');
  await pause(80);
  assert.equal(await ev(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`), true, 'no late callback steals focus back after a terminal click');
  results.push('palette/dialog/composer win over a stale terminal focus; terminal pointer focus still works');

  // ---- delayed rename save: owner captured before the async wait ----
  // Start a real Agent tab rename, hold the PUT at the Fetch layer, focus the
  // composer during the wait, then let the save finish. The save must not
  // reclaim focus from that newer owner.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'terminal before rename');
  const tabId = await ev(`__loom.term.tabOfPane('terminal:' + ${JSON.stringify(a.id)}).id`);
  let renameHold = true, heldRename = null;
  const holdRename = async (p) => {
    if (!renameHold) return;
    if (!heldRename && p.request.method === 'PUT' && /\/api\/agents\/[^/]+$/.test(p.request.url)) { heldRename = p; return; }
    await page.send('Fetch.continueRequest', { requestId: p.requestId });
  };
  page.on('Fetch.requestPaused', holdRename);
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/agents/*', requestStage: 'Request' }] });
  await doubleClick(`document.querySelector('.tab[data-tab="${tabId}"]')`);
  await untilDom(`!!document.querySelector('.tab-rename')`, 'terminal rename input');
  await ev(`(() => { const i=document.querySelector('.tab-rename'); i.value='Saved later'; i.dispatchEvent(new Event('input', { bubbles: true })); i.focus(); })()`);
  await key('Enter', 'Enter', 13, '\r');
  await until('rename PUT held', () => heldRename, 5000);
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, true, { focus: true }))`);
  await untilDom(`document.activeElement === ${dom(a.id, '.dq-input')}`, 'composer during rename save');
  await page.send('Fetch.continueRequest', { requestId: heldRename.requestId }); heldRename = null;
  await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.title === 'Saved later'`, 'rename applied');
  await pause(150);
  assert.equal(await ev(`document.activeElement === ${dom(a.id, '.dq-input')}`), true, 'delayed rename save must not steal focus from the composer');
  renameHold = false;
  await page.send('Fetch.disable');
  results.push('delayed rename save keeps the newer composer focus (owner captured before the await)');

  // ---- old workspace / detached pane: stale callback must not run ----
  await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await pause(60);
  await ev(`(() => { const p=__loom.term.paneOf(${JSON.stringify(a.id)}); window.__oldPaneFocus=0; window.__oldPaneEl=p.el; const orig=p.focus.bind(p); p.focus=()=>{ window.__oldPaneFocus++; orig(); }; })()`);
  await ev(`(async () => { __loom.term.focusTerminal(${JSON.stringify(a.id)}); await __loom.switchWorkspace(${JSON.stringify(otherWsId)}); })()`);
  await untilDom(`__loom.app.wsId === ${JSON.stringify(otherWsId)}`, 'workspace B');
  await ev(`import('/js/palette.js').then((m) => m.openPalette('commands'))`);
  await untilDom(`!!document.activeElement?.closest?.('.palette')`, 'palette in workspace B');
  await pause(120);
  assert.equal(await ev('window.__oldPaneFocus'), 0, 'a stale focus request for the old workspace pane must not run');
  assert.equal(await ev('window.__oldPaneEl.isConnected'), false, 'the old workspace pane is detached');
  assert.equal(await ev(`!!document.activeElement?.closest?.('.palette')`), true, 'workspace B keeps its palette focus');
  await ev(`import('/js/palette.js').then((m) => m.closePalette())`);
  results.push('a pending focus for a pane removed by a workspace switch cannot focus the detached pane');

  // ---- hidden context: target lifecycle, not only activeElement equality ----
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await untilDom(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, 'workspace A again');
  await untilDom(`__loom.app.terms.has(${JSON.stringify(subTermId)})`, 'sub-context terminal loaded');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)}); __loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'terminal in root context');
  await ev(`(() => { const p=__loom.term.paneOf(${JSON.stringify(a.id)}); window.__ctxPaneFocus=0; const orig=p.focus.bind(p); p.focus=()=>{ window.__ctxPaneFocus++; orig(); }; })()`);
  await ev(`(() => { __loom.term.focusTerminal(${JSON.stringify(a.id)}); __loom.switchContext(${JSON.stringify(subCtx)}); })()`);
  const ctxState = await ev(`JSON.stringify({ ctx: __loom.app.ui.ctx, contexts: Object.keys(__loom.app.ui.contexts || {}), terms: [...__loom.app.terms.keys()] })`);
  await untilDom(`__loom.app.ui.ctx === ${JSON.stringify(subCtx)}`, 'sub context ' + ctxState);
  await ev(`import('/js/palette.js').then((m) => m.openPalette('commands'))`);
  await untilDom(`!!document.activeElement?.closest?.('.palette')`, 'palette in sub context');
  await pause(120);
  assert.equal(await ev('window.__ctxPaneFocus'), 0, 'a stale focus for a pane in the hidden context must not run');
  assert.equal(await ev(`!!document.activeElement?.closest?.('.palette')`), true, 'the sub-context palette keeps focus');
  await ev(`import('/js/palette.js').then((m) => m.closePalette())`);
  results.push('a pending focus for a pane hidden by a context switch respects the target context lifecycle');

  // ---- normal explicit tab click still focuses the terminal ----
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)}); __loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'terminal before tab click');
  await click(`document.querySelector('.tab[data-tab="${tabId}"]')`);
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'tab click focus');
  await pause(80);
  assert.equal(await ev(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`), true, 'an explicit tab click still focuses the terminal');
  results.push('explicit terminal tab click focus still works');
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, true, { focus: false }))`);

  // ---- IME candidate confirm, then an explicit Enter + stage timings ----
  await reset();
  await focusInput();
  await ev(`document.execCommand('insertText', false, '问题 ')`);
  const before = inputs.length;
  // Observe the app's effect on the real keydown defaults. The listener is
  // added after the composer's, so it sees whether the app cancelled them.
  await ev(`(() => { const t=${dom(a.id, '.dq-input')}; window.__imeKeys = [];
    t.addEventListener('keydown', (e) => window.__imeKeys.push({ key: e.key, keyCode: e.keyCode, isComposing: e.isComposing, prevented: e.defaultPrevented })); })()`);
  await imeConfirm('zhongwen', '中文');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '问题 中文', 'the IME confirm only commits text');
  assert.equal(inputs.length, before, 'the IME confirm Enter does not send');
  const imeKeys = await ev('window.__imeKeys');
  assert.deepEqual(imeKeys, [
    { key: 'Process', keyCode: 229, isComposing: true, prevented: false },
    { key: 'Enter', keyCode: 13, isComposing: false, prevented: true },
  ], 'the marked confirm keydown keeps the IME default; only the unmarked redispatch is prevented');
  const imeHold = await holdQueue();
  await key('Enter', 'Enter', 13, '\r');
  const sendKeys = await ev('window.__imeKeys');
  assert.equal(sendKeys.length, 3, 'the deliberate Enter reached the composer instead of being swallowed');
  assert.equal(sendKeys.at(-1).key, 'Enter');
  await waitStatus('正在发送…');
  // loomd answered (paste and Enter are in the PTY) but the page has not
  // heard back: the draft must stay until it does.
  await until('queue response held', () => imeHold.held(), 5000);
  await until('one paste and one Enter', () => inputs.length >= before + 2, 5000);
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '问题 中文', 'the draft stays while the send is in flight');
  assert.equal(await ev(`${dom(a.id, '.dq-status')}.textContent`), '正在发送…');
  await imeHold.release();
  await waitStatus('已送达');
  const responseAt = await until('http response', () => netLog.get([...netLog.keys()].at(-1))?.response, 3000);
  const paste = inputs[before], enter = inputs[before + 1];
  assert.equal(paste.text, '\x1b[200~问题 中文\x1b[201~');
  assert.equal(enter.text, '\r');
  assert.ok(responseAt >= enter.at, 'delivered is returned only after paste and Enter both reached the PTY');
  assert.equal(netLog.size, 1, 'one POST for one explicit send');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '', 'the sent text is cleared only after PTY acceptance');
  const summary = await ev(`(() => { const l=${dom(a.id, '.dq-last')}; return { hidden: l.hidden,
    time: ${dom(a.id, '.dq-last-time')}.textContent, status: ${dom(a.id, '.dq-status')}.textContent,
    text: ${dom(a.id, '.dq-last-text')}.textContent, refHidden: ${dom(a.id, '.dq-last-ref')}.hidden,
    retryHidden: ${dom(a.id, '.dq-retry')}?.hidden ?? true }; })()`);
  assert.equal(summary.hidden, false, 'the last sent summary is visible');
  assert.equal(summary.status, '已送达', 'the summary shows the real delivery result');
  assert.match(summary.time, /^\d{2}:\d{2}$/, 'the summary keeps the send time');
  assert.equal(summary.text, '问题 中文', 'the summary keeps the sent text');
  assert.equal(summary.refHidden, true, 'no reference was sent with this message');
  assert.equal(summary.retryHidden, true, 'a delivered message offers no retry');
  await pause(2400);
  assert.equal(await ev(`${dom(a.id, '.dq-last')}.hidden`), false, '已送达 stays visible instead of disappearing after two seconds');
  assert.equal(await ev(`${dom(a.id, '.dq-status')}.textContent`), '已送达');
  await click(dom(a.id, '.dq-last-hide'));
  await untilDom(`${dom(a.id, '.dq-last')}.hidden === true`, 'manual collapse');
  results.push('the last sent summary (time, text, 已送达) persists until the next send and can be collapsed by hand');
  results.push('CDP-simulated IME 中文 Enter sent the committed text once (insertText bypasses the OS IME default); 发送中 is shown immediately with the draft kept, 已送达 only after the synchronous PTY paste+Enter');
  const imeShot = await screenshot('composer-ime-delivered');

  // ---- delivery stage timings: one plain send, nothing intercepted ----
  await reset();
  await focusInput();
  await fill('计时');
  // The page stamps its own keydown and every status text, so a stage that
  // lasts less than one poll is still seen.
  await ev(`(() => { const t=${dom(a.id, '.dq-input')}, st=${dom(a.id, '.dq-status')}; window.__stages = [];
    t.addEventListener('keydown', (e) => { if (e.key === 'Enter') window.__stages.push({ text: 'keydown', at: performance.now() }); }, { capture: true, once: true });
    new MutationObserver(() => window.__stages.push({ text: st.textContent, at: performance.now() })).observe(st, { childList: true, characterData: true, subtree: true }); })()`);
  const beforeTiming = inputs.length, requestsTiming = netLog.size;
  const t0 = performance.now();
  await key('Enter', 'Enter', 13, '\r');
  await waitStatus('已送达');
  await until('timed paste and Enter', () => inputs.length >= beforeTiming + 2, 5000);
  const timedResponse = await until('timed http response', () => netLog.size > requestsTiming && netLog.get([...netLog.keys()].at(-1))?.response, 3000);
  const stages = await ev('window.__stages');
  const stageAt = (text) => stages.find((x) => x.text.includes(text))?.at;
  const keyAt = stageAt('keydown');
  assert.ok(keyAt != null && stageAt('正在发送…') != null && stageAt('已送达') != null, 'the page showed 正在发送… then 已送达: ' + JSON.stringify(stages));
  const tp = inputs[beforeTiming], te = inputs[beforeTiming + 1];
  assert.equal(tp.text, '\x1b[200~计时\x1b[201~');
  assert.equal(te.text, '\r');
  const timing = { keySubmitToHttp: +(timedResponse - t0).toFixed(1), pasteInput: +(tp.at - t0).toFixed(1), enterInput: +(te.at - t0).toFixed(1),
    sendingFeedback: +(stageAt('正在发送…') - keyAt).toFixed(1), deliveredFeedback: +(stageAt('已送达') - keyAt).toFixed(1), pasteToEnter: +(te.at - tp.at).toFixed(1) };
  results.push('a plain send to a Claude run goes 正在发送… → 已送达 with one paste and its Enter (stage timings in TIMING)');

  // ---- duplicate submit ----
  await reset();
  await focusInput();
  await fill('只发一次');
  const beforeDup = inputs.length, requestsDup = netLog.size;
  // The second Enter lands while the first send is still in flight.
  const dupHold = await holdQueue();
  await key('Enter', 'Enter', 13, '\r');
  await until('first send in flight', () => dupHold.held(), 5000);
  await key('Enter', 'Enter', 13, '\r');
  await pause(100);
  await dupHold.release();
  await until('one duplicate send delivered', () => inputs.length === beforeDup + 2, 5000);
  await pause(250);
  assert.equal(inputs.length, beforeDup + 2, 'double Enter does not double-send');
  assert.equal(netLog.size, requestsDup + 1, 'double Enter does not double-POST');
  assert.equal(inputs[beforeDup].text, '\x1b[200~只发一次\x1b[201~');
  results.push('double Enter during the pending Enter sends exactly one paste and one request');

  // ---- network failure keeps the draft ----
  await reset();
  let failNext = true;
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/agents/*/queue?bounded=1', requestStage: 'Request' }] });
  const onPaused = async (p) => {
    if (failNext && p.request.method === 'POST') { failNext = false; await page.send('Fetch.fulfillRequest', { requestId: p.requestId, responseCode: 503, responseHeaders: [{ name: 'Content-Type', value: 'application/json' }], body: Buffer.from(JSON.stringify({ error: 'fixture offline', notSent: true })).toString('base64') }); }
    else await page.send('Fetch.continueRequest', { requestId: p.requestId });
  };
  page.on('Fetch.requestPaused', onPaused);
  await focusInput(); await fill('断网也不丢');
  const beforeFail = inputs.length;
  await key('Enter', 'Enter', 13, '\r');
  await waitStatus('发送失败');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '断网也不丢');
  assert.equal(inputs.length, beforeFail, 'a failed request writes nothing to the PTY');
  const failedSummary = await ev(`(() => { const l=${dom(a.id, '.dq-last')}; return { hidden: l.hidden,
    status: ${dom(a.id, '.dq-status')}.textContent, text: ${dom(a.id, '.dq-last-text')}.textContent,
    retry: !!${dom(a.id, '.dq-retry')} && !${dom(a.id, '.dq-retry')}.hidden }; })()`);
  assert.equal(failedSummary.hidden, false, 'a failed send keeps its summary');
  assert.match(failedSummary.status, /发送失败.*fixture offline/, 'the failure carries the real reason');
  assert.equal(failedSummary.text, '断网也不丢', 'the failure summary keeps the sent text');
  assert.equal(failedSummary.retry, true, 'a failed send offers retry');
  // Retry sends the exact failed payload, not whatever the user typed after.
  await ev(`(() => { const t=${dom(a.id, '.dq-input')}; t.value='改过的草稿'; t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(dom(a.id, '.dq-retry'));
  await until('retry delivered', () => inputs.length === beforeFail + 2, 5000);
  assert.equal(inputs[beforeFail].text, '\x1b[200~断网也不丢\x1b[201~', 'retry resends the failed text once');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '改过的草稿', 'retry never overwrites a newer draft');
  await waitStatus('已送达');
  await page.send('Fetch.disable');
  results.push('HTTP failure keeps the exact draft and summary, shows the reason with a retry action, and the retry delivers the failed text once without touching a newer draft');

  // ---- busy Agent: accurate queued status, then fast delivery on reset ----
  const manifest = JSON.parse(await fs.readFile(path.join(state, 'sessions', a.agent.run, 'manifest.json')));
  execFileSync(binary, ['hook'], { env: { ...env, LOOM_RUN_ID: a.agent.run, LOOM_LAUNCH_ID: manifest.launch_id }, input: JSON.stringify({ hook_event_name: 'UserPromptSubmit', session_id: manifest.root_session_id, prompt: 'private busy fixture' }) });
  await until('agent working', async () => (await api('/api/agents/' + a.agent.run + '/queue')).state === 'working');
  const beforeBusy = inputs.length;
  await focusInput(); await fill('等你忙完');
  await key('Enter', 'Enter', 13, '\r');
  await waitStatus('已排队');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '', 'a queued message leaves the composer');
  const queuedView = await ev(`(() => { const l=${dom(a.id, '.dq-last')}; return { hidden: l.hidden,
    status: ${dom(a.id, '.dq-status')}.textContent, text: ${dom(a.id, '.dq-last-text')}.textContent,
    openQueue: !!${dom(a.id, '.dq-queue-open')} && !${dom(a.id, '.dq-queue-open')}.hidden }; })()`);
  assert.equal(queuedView.hidden, false, 'a queued send keeps its summary');
  assert.equal(queuedView.status, '已排队（第 1 条）', 'the summary names the real queue position');
  assert.equal(queuedView.text, '等你忙完');
  assert.equal(queuedView.openQueue, true, 'a queued send can open the queue');
  await click(dom(a.id, '.dq-queue-open'));
  await untilDom(`document.querySelector('.dialog')?.textContent.includes('等你忙完')`, 'queue dialog with the message');
  await key('Escape', 'Escape', 27);
  await untilDom(`!document.querySelector('.dialog')`, 'queue dialog closed');
  const queued = await api('/api/agents/' + a.agent.run + '/queue');
  assert.equal(queued.items.length, 1);
  assert.equal(queued.items[0].text, '等你忙完');
  assert.equal(inputs.length, beforeBusy, 'a queued message writes nothing to the PTY');
  const kickAt = performance.now();
  await reset();
  await until('queued message delivered after reset', () => inputs.length === beforeBusy + 2, 3000);
  const kickLatency = +(inputs[beforeBusy].at - kickAt).toFixed(1);
  assert.equal(inputs[beforeBusy].text, '\x1b[200~等你忙完\x1b[201~');
  assert.equal(inputs[beforeBusy + 1].text, '\r');
  results.push(`busy Agent shows 已排队 with no PTY write; reset delivered it in ${kickLatency}ms (event-driven, not the 1s tick)`);

  // ---- drop stages a reference, never sends ----
  await reset();
  const beforeDrop = inputs.length;
  const staged = await ev(`(() => {
    const ta=${dom(a.id, '.dq-input')}; ta.focus(); ta.value=''; ta.dispatchEvent(new Event('input', { bubbles: true }));
    const dt = new DataTransfer();
    dt.setData('resourceurls', JSON.stringify(['vscode-remote://fixture${rootA}/drop.js']));
    dt.setData('text/uri-list', 'vscode-remote://fixture${rootA}/drop.js');
    for (const type of ['dragenter','dragover','drop']) ${dom(a.id, '.dq-composer')}.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
    return ta.value;
  })()`);
  assert.equal(staged, '@drop.js ');
  assert.equal(inputs.length, beforeDrop, 'a dropped file stages a reference without writing the PTY');
  await untilDom(`${dom(a.id, '.dq-notice')}?.textContent.includes('不会自动发送')`, 'drop staged status');
  results.push('a file dropped on the composer becomes an @path draft with no automatic send');

  // ---- composer round 2: 「引用给 Agent」 (U158 terminal output, B-05 web) ----
  {
    await reset();
    const P = `__loom.term.allPanes().find((p) => p.id === ${JSON.stringify(a.id)})`;
    await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
    await until('agent terminal attached', () => [...attachedPeers.values()].includes(a.id), 8000);
    await untilDom(`${P}.term.buffer.active.getLine(0)?.translateToString(true).includes('Isolated Agent input fixture') || ${P}.term.buffer.active.length > 1`, 'terminal content restored');
    const echo = (text) => { for (const [peer, id] of attachedPeers) if (id === a.id) peer.write(frame('D', text)); };
    const cols = await ev(`${P}.term.cols`);
    // Output with a wide-character line, an indented continuation, a long
    // line xterm wraps with a space exactly at the wrap point, and a CJK line
    // longer than the width.
    const wrapLine = 'W'.repeat(cols - 1) + ' tail-after-wrap';
    // One narrow character first: on an even width the wide character at the
    // row end does not fit and xterm leaves that last cell empty.
    const cjkLine = 'x' + '宽'.repeat(Math.ceil(cols / 2) + 3);
    const out = ['⏺ 结果：全部通过，一共 3 项', '  第二行 second line', wrapLine, cjkLine, 'END-OF-QUOTE'];
    // The user's prompt of this turn is on screen above the output; the rail
    // knows it as the native turn (stubbed here: the fixture has no transcript).
    const turnAt = new Date(Date.now() - 5 * 60e3);
    await ev(`(() => { const r=${P}.rail; r.turns = [{ nativeId: 'n0', text: '更早的问题', at: '' }, { nativeId: 'n1', text: '帮我跑一下测试', at: ${JSON.stringify(turnAt.toISOString())} }]; r.turnsLoaded = true; r.turnsStale = false; })()`);
    echo('\r\n❯ 帮我跑一下测试\r\n' + out.join('\r\n') + '\r\n');
    const rowOf = (needle) => ev(`(() => { const b=${P}.term.buffer.active; for (let y=b.length-1; y>=0; y--) if (b.getLine(y)?.translateToString(true).includes(${JSON.stringify(needle)})) return y; return -1; })()`);
    await until('quoted output on screen', async () => (await rowOf('END-OF-QUOTE')) >= 0, 5000);
    const first = await rowOf('⏺ 结果'), last = await rowOf('END-OF-QUOTE');
    assert.ok(await ev(`${P}.term.buffer.active.getLine(${first + 3})?.isWrapped === true`), 'the long line is wrapped by xterm');
    await ev(`${P}.term.selectLines(${first}, ${last})`);
    // Right-click → 「引用给 Agent」.
    const at = await ev(`(() => { const r=${dom(a.id, '.xterm-screen')}.getBoundingClientRect(); return { x: r.x + 40, y: r.y + 20 }; })()`);
    await ev(`${dom(a.id, '.xterm-screen')}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: ${at.x}, clientY: ${at.y} }))`);
    await untilDom(`[...document.querySelectorAll('.menu button')].some((b) => b.textContent.includes('引用给 Agent'))`, 'terminal menu offers 引用给 Agent');
    await click(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('引用给 Agent'))`);
    await untilDom(`${dom(a.id, '.dq-box-main .ac-quote')}?.textContent.includes('5 行')`, 'quote chip in the composer');
    assert.equal(await ev(`document.activeElement === ${dom(a.id, '.dq-input')}`), true, 'the composer takes the keyboard for the question');
    const chipTitle = await ev(`${dom(a.id, '.ac-quote .ac-name')}.title`);
    const turnClock = `${String(turnAt.getHours()).padStart(2, '0')}:${String(turnAt.getMinutes()).padStart(2, '0')}`;
    assert.ok(chipTitle.includes(`· 第 2 轮（${turnClock}）`), 'the chip names the source Agent and the turn the output answered: ' + chipTitle);
    // ⇧Mod+L on another selection adds a second quote; the ⌘K command a third.
    await ev(`${P}.term.selectLines(${first}, ${first}); __loom.term.focusTerminal(${JSON.stringify(a.id)})`);
    await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'terminal focused for the shortcut');
    await key('L', 'KeyL', 76, undefined, 2 | 8); // Ctrl+Shift on Linux (Mod is Ctrl)
    await untilDom(`${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-quote').length === 2`, 'shortcut quote');
    await ev(`${P}.term.selectLines(${last}, ${last}); import('/js/commands.js').then((c) => c.run('quoteSelection'))`);
    await untilDom(`${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-quote').length === 3`, '⌘K command quote');
    // B-05: the shell's page quotes go into the same chips.
    await ev(`import('/js/browser.js').then((b) => b.onNativeBrowser({ type: 'quote', hostID: __loom.activeHostID(), ws: __loom.app.wsId, tab: 't9', kind: 'selection', text: '网页里的\\n两行字', title: '构建日志', url: 'https://ci.example/1' }))`);
    await untilDom(`[...${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-quote')].some((c) => c.textContent.includes('网页引用 · 2 行'))`, 'web selection chip');
    await ev(`import('/js/browser.js').then((b) => b.onNativeBrowser({ type: 'quote', hostID: __loom.activeHostID(), ws: __loom.app.wsId, tab: 't9', kind: 'page', title: '文档', url: 'https://docs.example/a' }))`);
    await untilDom(`${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-quote').length === 5`, 'page chip');
    // Remove the shortcut quote and the ⌘K one on their own, then send.
    for (const i of [2, 1]) await click(`${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-quote')[${i}].querySelector('.ac-clear')`);
    await untilDom(`${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-quote').length === 3`, 'two chips removed');
    const beforeQuote = inputs.length;
    await focusInput(); await fill('解释一下这些');
    await key('Enter', 'Enter', 13, '\r');
    await until('quote message delivered', () => inputs.length >= beforeQuote + 2, 5000);
    const sent = inputs[beforeQuote].text.replace(/^\x1b\[200~|\x1b\[201~$/g, '');
    const body = out.join('\n');
    assert.match(sent, new RegExp('^解释一下这些\\n\\n以下引用自 Context fixture(「[^」]*」)? · 第 2 轮（' + turnClock + '） 的输出：\\n```text\\n'));
    assert.ok(sent.includes('```text\n' + body + '\n```\n'), 'the full selection as plain text: wide characters once, wrapped lines rejoined with the wrap-point space kept');
    assert.ok(sent.endsWith('\n以下引用自网页「构建日志」（https://ci.example/1，Argo 浏览器标签 t9）：\n```text\n网页里的\n两行字\n```\n引用此页：「文档」https://docs.example/a（Argo 浏览器标签 t9，可以用 `argo browser --tab t9` 操作它）'), 'web quotes follow in order');
    assert.equal((sent.match(/以下引用自 Context fixture/g) || []).length, 1, 'removed chips are not sent');
    await untilDom(`!${dom(a.id, '.dq-box-main .ac-quote')}`, 'sent quotes leave the composer');
    // The default target is the output's own Agent; 改发给 moves a quote.
    {
    const before = await ev(`__loom.term.allPanes().filter((p) => p.agent).map((p) => p.id)`);
    await ev(`__loom.term.newAgent('Context fixture', ${JSON.stringify(rootA)})`);
    const other = { id: await until('second Agent pane', () => ev(`__loom.term.allPanes().find((p) => p.agent && !${JSON.stringify(before)}.includes(p.id))?.id || null`), 8000) };
    await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
    await untilDom(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(a.id)}`, 'back on the first Agent');
    await ev(`${P}.term.selectLines(${first}, ${first}); import('/js/commands.js').then((c) => c.run('quoteSelection'))`);
    await untilDom(`!!${dom(a.id, '.dq-box-main .ac-quote')}`, 'quote for the move');
    await click(`${dom(a.id, '.ac-quote .ac-to')}`);
    await untilDom(`[...document.querySelectorAll('.menu button')].some((b) => b.textContent.includes('Context fixture'))`, '改发给 menu');
    await click(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('Context fixture'))`);
    await untilDom(`!${dom(a.id, '.dq-box-main .ac-quote')}`, 'quote left the first Agent');
    const moved = await ev(`import('/js/code-context.js').then((c) => c.pinnedCodeContexts(${JSON.stringify(other.id)}).map((x) => x.quote?.kind))`);
    assert.deepEqual(moved, ['terminal'], 'the quote now goes with the other Agent');
    await api('/api/terminals/' + other.id, 'DELETE').catch(() => {});
    }
    // AG-08: with two Agents side by side, 取消自动续跑 stops the one the user
    // is on (the focused terminal), not the first visible one.
    {
      const side = await api('/api/agents', 'POST', { ws: ws.id, cwd: rootA, context: 'root:' + rootA, profile: 'Context fixture' });
      await untilDom(`__loom.app.agents.has(${JSON.stringify(side.agent.run)})`, 'side Agent card');
      await ev(`void __loom.term.adoptTerminal(${JSON.stringify(side)}, { nextTo: ${JSON.stringify(a.id)}, placement: 'right', focus: true })`);
      await untilDom(`__loom.term.visiblePane('terminal:' + ${JSON.stringify(a.id)}) && __loom.term.visiblePane('terminal:' + ${JSON.stringify(side.id)})`, 'two Agents visible');
      await ev(`__loom.term.focusTerminal(${JSON.stringify(side.id)})`);
      await untilDom(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(side.id)}`, 'second Agent focused');
      await ev(`import('/js/commands.js').then((c) => c.run('cancelAutoContinue'))`);
      await until('cancel posted', () => cancels.length > 0, 5000);
      assert.ok(cancels.at(-1).includes(side.agent.run), 'cancel went to the focused Agent: ' + cancels.at(-1));
      await untilDom(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已取消「'))`, 'toast names the Agent');
      await api('/api/terminals/' + side.id, 'DELETE').catch(() => {});
      await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
    }
    results.push('U158/B-05: terminal selection → 引用给 Agent via the pane menu, ⇧Mod+L and the command; plain text with wide characters, wrapped lines rejoined (wrap-point space kept), source Agent + time; web selection/page quotes share the chips; chips removable one by one, 改发给 moves a quote');
  }

  // Keep the two terminal headers wide enough for their visible composer
  // buttons; the normal files panel otherwise folds them into the ⋯ menu.
  await ev(`import('/js/file-explorer.js').then((m) => m.setRightPanel('none'))`);

  // ---- composer round (fix/composer AG-01/02/03/06/07) ----
  const hook = (event, extra = {}) => execFileSync(binary, ['hook'], { env: { ...env, LOOM_RUN_ID: a.agent.run, LOOM_LAUNCH_ID: manifest.launch_id },
    input: JSON.stringify({ hook_event_name: event, session_id: manifest.root_session_id, ...extra }) });
  const queueState = async () => (await api('/api/agents/' + a.agent.run + '/queue')).state;
  const lastPost = () => JSON.parse([...netLog.values()].at(-1).body);
  const visible = (q) => ev(`(() => { const e=${q}; return !!e && e.checkVisibility(); })()`);

  // AG-01: the 排队 button queues (when=queue), like ⌘Enter.
  await reset();
  await focusInput(); await fill('点排队按钮');
  const beforeQueueBtn = netLog.size;
  await click(dom(a.id, '.dq-queue'));
  await until('排队 click posted', () => netLog.size === beforeQueueBtn + 1, 5000);
  assert.deepEqual((({ text, submit, when, source }) => ({ text, submit, when, source }))(lastPost()), { text: '点排队按钮', submit: true, when: 'queue', source: 'composer' });
  await untilDom(`${dom(a.id, '.dq-input')}.value === ''`, 'queued text leaves the composer');
  results.push('AG-01: clicking 排队 posts when=queue with the draft (it did nothing before)');

  // AG-02: Esc keeps the draft — closing, reopening and a reload bring it
  // back; only a successful send clears it. Earlier toasts stack over the
  // composer's corner; the clicks below wait until they are gone.
  await reset();
  await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
  await focusInput(); await fill('多行草稿\n第二行');
  // FT83-01: a reference already cut and the caret come back too.
  await ev(`import('/js/code-context.js').then((m) => m.addQuote(${JSON.stringify(a.id)}, { kind: 'terminal', label: '引用 lock.go · 2 行', title: 'lock.go', text: 'mu.Lock()\\ndefer mu.Unlock()' }))`);
  await untilDom(`[...document.querySelectorAll(${JSON.stringify(selector(a.id, '.ac-chip .ac-path'))})].some((c) => c.textContent === '引用 lock.go · 2 行')`, 'quote chip');
  await ev(`(() => { const t = ${dom(a.id, '.dq-input')}; t.focus(); t.setSelectionRange(4, 4); })()`);
  const beforeEsc = inputs.length;
  await key('Escape', 'Escape', 27);
  await untilDom(`!${dom(a.id, '.dq-composer')}`, 'Esc collapses the composer');
  assert.equal(inputs.length, beforeEsc, 'Esc in the composer never reaches the Agent');
  assert.equal(await ev(`${dom(a.id, '.pane-head .dq-toggle')}.classList.contains('has-draft')`), true, 'the toggle marks the kept draft');
  await click(dom(a.id, '.pane-head .dq-toggle'));
  await untilDom(`${dom(a.id, '.dq-input')}?.value === ${JSON.stringify('多行草稿\n第二行')}`, 'reopened composer has the draft');
  await click(dom(a.id, '.dq-close'));
  await untilDom(`!${dom(a.id, '.dq-composer')}`, '× collapses too');
  await ev('window.__beforeReload = true');
  await page.send('Page.navigate', { url: `${url}/?t=${token}` });
  await untilDom('!window.__beforeReload && document.documentElement?.dataset.ready === "1" && !!window.__loom', 'page ready after reload');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await untilDom(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, 'workspace A after reload');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)});__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await untilDom(`!!${dom(a.id, '.pane-head .dq-toggle')}`, 'agent pane after reload');
  await click(dom(a.id, '.pane-head .dq-toggle'));
  await untilDom(`${dom(a.id, '.dq-input')}?.value === ${JSON.stringify('多行草稿\n第二行')}`, 'the draft survives a reload');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.selectionStart`), 4, 'the caret where it was');
  await untilDom(`[...document.querySelectorAll(${JSON.stringify(selector(a.id, '.ac-chip .ac-path'))})].some((c) => c.textContent === '引用 lock.go · 2 行')`, 'the cut reference survives a reload');
  assert.match(await ev(`${dom(a.id, '.dq-notice')}.textContent`), /^恢复了 \d\d:\d\d 没发的草稿$/);
  const beforeDraftSend = inputs.length;
  await focusInput(); await key('Enter', 'Enter', 13, '\r');
  await until('draft delivered', () => inputs.length === beforeDraftSend + 2, 5000);
  assert.ok(inputs[beforeDraftSend].text.includes('mu.Lock()\ndefer mu.Unlock()'), 'the restored reference went out with the message');
  await untilDom(`${dom(a.id, '.dq-input')}.value === '' && !${dom(a.id, '.pane-head .dq-toggle')}.classList.contains('has-draft')`, 'sent draft cleared');
  assert.equal(await ev(`Object.keys(localStorage).filter((k) => k.startsWith('loom.drafts:')).some((k) => ${JSON.stringify(a.agent.run)} in JSON.parse(localStorage.getItem(k)))`), false, 'a sent draft is gone from storage');
  results.push('AG-02/FT83-01: Esc/× collapse without deleting; text, caret and the cut reference come back on reopen and after a reload (「恢复了 HH:MM 没发的草稿」, localStorage per host and run); a successful send clears it');

  // AG-03 + AG-06 while the Agent waits on a permission prompt: the composer
  // queues, every immediate write is disabled with loomd's words, and the
  // queue dialog offers 去回答.
  hook('UserPromptSubmit', { prompt: 'private busy fixture' });
  hook('PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'rm -rf build' } });
  await until('agent waiting', async () => (await queueState()) === 'waiting');
  await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.state === 'waiting'`, 'page sees waiting');
  const beforeWait = inputs.length;
  await focusInput(); await fill('等你回答时的消息');
  await untilDom(`!${dom(a.id, '.dq-now')}.hidden`, 'interject actions shown while waiting');
  const waitBtns = await ev(`(() => { const n=${dom(a.id, '.dq-now')}, i=${dom(a.id, '.dq-interrupt')}; return { now: n.disabled, interrupt: i.disabled, title: n.title }; })()`);
  assert.deepEqual(waitBtns, { now: true, interrupt: true, title: 'Agent 正在等你回答，请先回答或改为排队' });
  await key('Enter', 'Enter', 13, '\r');
  await waitStatus('已排队');
  await click(dom(a.id, '.dq-queue-open'));
  await untilDom(`document.querySelector('.dialog .dq-send-now')?.disabled === true`, 'send-now disabled while waiting');
  const dlg = await ev(`(() => { const d=document.querySelector('.dialog'); const flush=[...d.querySelectorAll('footer .btn')].find(b=>b.textContent==='全部立即发送');
    return { item: d.querySelector('.dq-send-now').title, flush: flush.disabled, answer: !!d.querySelector('.dq-answer') }; })()`);
  assert.deepEqual(dlg, { item: 'Agent 正在等你回答，请先回答或改为排队', flush: true, answer: true });
  // A stale page that still sends now is refused by loomd (409), nothing typed.
  const stale = await fetch(url + '/api/agents/' + a.agent.run + '/queue/flush', { method: 'POST', headers: { Authorization: `Bearer ${(await fs.readFile(path.join(state, 'token'), 'utf8')).trim()}` } });
  assert.equal(stale.status, 409);
  assert.equal((await stale.json()).error, 'Agent 正在等你回答，请先回答或改为排队');
  await click(`document.querySelector('.dialog .dq-answer')`);
  await untilDom(`!document.querySelector('.dialog')`, '去回答 closes the dialog');
  await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, '去回答 focuses the terminal', 3000);
  assert.equal(inputs.length, beforeWait, 'nothing was pasted into the permission prompt');
  await clearQueue();
  results.push('AG-03: while waiting, 立即发送/全部立即发送/插话/打断并发送 are disabled with Argo\'s reason, 去回答 focuses the terminal, a stale flush gets 409 and nothing is typed');

  // AG-06 while working: 插话 writes at once; 打断并发送 sends Esc first and
  // the message once the CLI is back at its prompt.
  hook('PostToolUse', { tool_name: 'Bash' });
  await until('agent working', async () => (await queueState()) === 'working');
  await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.state === 'working' && !${dom(a.id, '.dq-now')}.disabled`, 'interject enabled while working');
  const beforeNow = inputs.length, postsNow = netLog.size;
  await focusInput(); await fill('插一句');
  await click(dom(a.id, '.dq-now'));
  // The CDP request event can arrive after the PTY write: wait for both.
  await until('插话 delivered while working', () => inputs.length === beforeNow + 2 && netLog.size === postsNow + 1, 5000);
  assert.equal(lastPost().when, 'steer', 'for Claude 插话 is steer (FT75-01)');
  assert.deepEqual(inputs.slice(beforeNow).map((x) => x.text), ['\x1b[200~插一句\x1b[201~', '\r']);
  await waitStatus('已插话');
  screenMode = 'busy-until-esc'; screenSince = performance.now();
  await fill('停，改用 X');
  const beforeInt = inputs.length, postsInt = netLog.size;
  await click(dom(a.id, '.dq-interrupt'));
  await until('打断并发送 delivered', () => inputs.length === beforeInt + 3 && netLog.size === postsInt + 1, 8000);
  assert.equal(lastPost().when, 'interrupt');
  assert.deepEqual(inputs.slice(beforeInt).map((x) => x.text), ['\x1b', '\x1b[200~停，改用 X\x1b[201~', '\r']);
  await waitStatus('已送达');
  screenMode = null;
  results.push('AG-06: 插话 pastes while working (when=steer for Claude); 打断并发送 writes Esc, waits for the empty prompt, then the message (when=interrupt)');

  // FT37-01: an unknown link makes the composer wait (with 取消) instead of
  // failing; a send whose answer was lost is retried with the same attempt
  // id and typed once.
  {
    await reset();
    // A link transition re-attaches the pane; the composer comes back on its
    // own (with its text) — wait for it before typing.
    const linkState = async (state) => {
      await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'connection', state: ${JSON.stringify(state)}, attempt: 1, max: 3 } }))`);
      await pause(200);
      await untilDom(`!!${dom(a.id, '.dq-input')}`, 'composer after the link changed', 5000);
    };
    await linkState('unknown');
    await focusInput(); await fill('等连接恢复再发');
    const posts = netLog.size, typed = inputs.length;
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('等连接恢复后发送（最多 20 秒）');
    assert.equal(await visible(dom(a.id, '.dq-cancel')), true, 'the wait can be cancelled');
    await pause(300);
    assert.equal(netLog.size, posts, 'nothing is sent while the link is unknown');
    await linkState('live');
    await waitStatus('已送达');
    assert.deepEqual(inputs.slice(typed).map((x) => x.text), ['\x1b[200~等连接恢复再发\x1b[201~', '\r']);
    // Cancel: nothing goes out, the draft stays for 重试.
    await linkState('unknown');
    await focusInput();
    await fill('取消这次');
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('等连接恢复后发送');
    await click(dom(a.id, '.dq-cancel'));
    await waitStatus('已取消，没有发送');
    assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '取消这次');
    await linkState('live');
    // The live link re-attaches the pane; the composer comes back with its text.
    await untilDom(`${dom(a.id, '.dq-input')}?.value === '取消这次' && document.querySelector('[data-term="${a.id}"]')?.isConnected`, 'composer back after the link');
    await pause(300);
    // A lost receipt is ambiguous. Never expose the same retry action as
    // for a confirmed notSent result, even if the server once knew its id.
    await ev(`(() => { const real = window.fetch; window.__loseNext = true; window.fetch = async (u, i) => { const r = await real(u, i);
      if (window.__loseNext && i?.method === 'POST' && new URL(u, location.origin).pathname.endsWith('/queue')) { window.__loseNext = false; return new Response(JSON.stringify({ error: 'fixture lost the answer' }), { status: 503, headers: { 'Content-Type': 'application/json' } }); }
      return r; }; })()`);
    await reset(); // a fresh turn: the earlier submit no longer holds the queue
    const typed2 = inputs.length, posts2 = netLog.size;
    await focusInput();
    await fill('只送一次');
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('接收结果未知');
    await until('first try typed', () => inputs.length === typed2 + 2, 5000);
    assert.equal(await ev(`!!${dom(a.id, '.dq-retry')}?.getClientRects().length`), false, 'a lost receipt cannot offer a second send');
    await pause(200);
    const tries = [...netLog.values()].slice(posts2);
    assert.equal(tries.length, 1, 'one request after a lost receipt');
    assert.ok(tries[0].attempt, 'the sent request carries its attempt id');
    assert.equal(inputs.length, typed2 + 2, 'the message is typed once');
    results.push('FT37-01: waits for link recovery, delivers once and offers no retry after an ambiguous receipt');
  }

  // FT22-01: pasted screenshots are chips (thumbnail, name, size, ×), not
  // paths in the text; the send appends the paths in chip order.
  {
    await reset();
    await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
    await focusInput(); await fill('看下这两张');
    const paste = (w, hh, color) => ev(`(async () => { const cv = document.createElement('canvas'); cv.width = ${w}; cv.height = ${hh};
      const g = cv.getContext('2d'); g.fillStyle = ${JSON.stringify(color)}; g.fillRect(0, 0, ${w}, ${hh});
      const dt = new DataTransfer(); dt.items.add(new File([await new Promise((r) => cv.toBlob(r, 'image/png'))], 'image.png', { type: 'image/png' }));
      ${dom(a.id, '.dq-input')}.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
    const chips = () => ev(`[...document.querySelectorAll(${JSON.stringify(selector(a.id, '.dq-image'))})].map((c) => ({ name: c.querySelector('.ac-path').textContent, size: c.querySelector('.ac-range')?.textContent.trim(), thumb: !!c.querySelector('img.dq-thumb')?.src.startsWith('data:image/jpeg') }))`);
    for (const [w, hh, color] of [[64, 40, 'red'], [30, 20, 'blue'], [12, 12, 'green']]) {
      const n = (await chips()).length;
      await paste(w, hh, color);
      await untilDom(`document.querySelectorAll(${JSON.stringify(selector(a.id, '.dq-image'))}).length === ${n + 1}`, 'image chip ' + (n + 1));
    }
    const got = await chips();
    assert.deepEqual(got.map(({ size, thumb }) => ({ size, thumb })), [64, 30, 12].map((w, i) => ({ size: `${w}×${[40, 20, 12][i]}`, thumb: true })));
    for (const c of got) assert.match(c.name, /^paste-\d{8}-\d{6}\.png$/, 'the uploaded file name, not the long path');
    assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '看下这两张', 'no path in the text');
    await screenshot('composer-image-chips');
    await click(`document.querySelectorAll(${JSON.stringify(selector(a.id, '.dq-image .ac-clear'))})[1]`);
    await untilDom(`document.querySelectorAll(${JSON.stringify(selector(a.id, '.dq-image'))}).length === 2`, '× removes one chip');
    const kept = (await api('/api/agents/' + a.agent.run + '/queue')).items.length;
    assert.equal(kept, 0);
    const beforeImages = inputs.length;
    await focusInput(); await key('Enter', 'Enter', 13, '\r');
    await until('images delivered', () => inputs.length === beforeImages + 2, 5000);
    const sent = inputs[beforeImages].text;
    const paths = sent.match(/\/\S+\/paste-\S+\.png/g) || [];
    assert.match(sent, /^\x1b\[200~看下这两张 \/\S+\.png \/\S+\.png\x1b\[201~$/);
    assert.equal(new Set(paths).size, 2, 'two different uploads');
    await waitStatus('已送达');
    assert.equal(await ev(`${dom(a.id, '.dq-last-ref')}.textContent`), '附图 2 张');
    await untilDom(`!document.querySelector(${JSON.stringify(selector(a.id, '.dq-image'))}) && !sessionStorage.getItem('loom.composerImages')?.includes(${JSON.stringify(a.id)})`, 'sent chips cleared');
    results.push('FT22-01: three pasted PNGs became chips (thumbnail, file name, W×H) with the text untouched; × removed the middle one; the send was 「text path1 path3」 and the summary says 附图 2 张');
  }

  // FT23-02: 「稍后 ▾」 schedules in loomd; the queue dialog shows the time and
  // cancels it. FT16-02: closing with it pending says so.
  {
    await reset();
    await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
    await focusInput(); await fill('7 点跑全量');
    const beforeLater = netLog.size, typed = inputs.length;
    await click(dom(a.id, '.dq-later-btn'));
    await untilDom(`!!document.querySelector('.menu [data-item-label="30 分钟后"]')`, 'later menu');
    assert.equal(await ev(`document.querySelector('.menu [data-item-label="额度重置后"]').getAttribute('aria-disabled')`), 'true', 'no reset time known: disabled');
    await screenshot('composer-later-menu');
    const clickedAt = Date.now();
    await click(`document.querySelector('.menu [data-item-label="30 分钟后"]')`);
    await until('later posted', () => netLog.size === beforeLater + 1, 5000);
    const at = Date.parse(lastPost().notBefore);
    assert.ok(Math.abs(at - clickedAt - 30 * 60e3) < 10e3, 'about 30 minutes ahead');
    await waitStatus('已定时 · ');
    const clock = await ev(`${dom(a.id, '.dq-status')}.textContent.replace('已定时 · ', '')`);
    await untilDom(`${dom(a.id, '.dq-input')}.value === ''`, 'scheduled text leaves the composer');
    assert.equal(inputs.length, typed, 'nothing typed now');
    // Closing the Agent asks with the pending message named; cancel keeps it.
    await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.queued === 1`, 'card counts the scheduled message');
    await ev(`void __loom.term.closeTerminal(${JSON.stringify(a.id)})`);
    await untilDom(`document.querySelector('.dialog')?.textContent.includes('还有 1 条排队消息没送达，续接后会继续送达：「7 点跑全量」。')`, 'close question names the queued message');
    await click(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent === '取消')`);
    await untilDom(`!document.querySelector('.dialog')`, 'close cancelled');
    await click(dom(a.id, '.dq-queue-open'));
    await untilDom(`document.querySelector('.dialog .dq-later .dq-at')?.textContent === ${JSON.stringify(clock)}`, 'dialog lists the scheduled row with its time');
    await click(`document.querySelector('.dialog .dq-later .btn.danger')`);
    await untilDom(`document.querySelector('.dialog .dq-empty')?.textContent === '没有排队的消息'`, 'scheduled message cancelled');
    assert.deepEqual((await api('/api/agents/' + a.agent.run + '/queue')).later, []);
    await click(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent === '关闭')`);
    await untilDom(`!document.querySelector('.dialog')`, 'queue dialog closed');
    assert.equal(inputs.length, typed, 'a cancelled scheduled message is never typed');
    results.push(`FT23-02/FT16-02: 稍后 ▾ → 30 分钟后 posted notBefore (+30 min), status 「已定时 · ${clock}」, nothing typed; closing asked with 「还有 1 条排队消息…「7 点跑全量」」; the dialog row 「${clock}」 cancelled it`);
  }

  // AG-15..18: withdraw from the summary, ↓ and a confirmed 清空, no
  // question-less Enter, a hint for unsupported pasted images.
  {
    await reset();
    await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
    // Mac checklist V11: rich styling without links goes through the engine's
    // clipboard as plain text (FT59-04 preserves actual links as Markdown); nothing is
    // uploaded, hinted or sent.
    const edit = (k, code, n, command) => page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code, windowsVirtualKeyCode: n, modifiers: 2, commands: [command] });
    await ev(`(() => { const s = document.createElement('div'); s.id = 'v11-src'; s.contentEditable = 'true';
      s.innerHTML = '<b>粗体</b> <span style="color:red">样式</span>'; document.body.append(s); s.focus();
      const r = document.createRange(); r.selectNodeContents(s); getSelection().removeAllRanges(); getSelection().addRange(r); })()`);
    await edit('c', 'KeyC', 67, 'copy');
    await ev(`document.getElementById('v11-src').remove()`);
    await focusInput(); await fill('');
    const richPosts = netLog.size, richTyped = inputs.length;
    await edit('v', 'KeyV', 86, 'paste');
    await untilDom(`${dom(a.id, '.dq-input')}.value === '粗体 样式'`, 'rich text pasted as plain text');
    assert.equal(await ev(`!!${dom(a.id, '.dq-image')} || ${dom(a.id, '.dq-notice')}.textContent !== ''`), false, 'no image chip, no hint');
    assert.ok(netLog.size === richPosts && inputs.length === richTyped, 'a paste sends nothing');
    await fill('');
    // A copied link is retained as Markdown (FT59-04), alongside the plain-style case above.
    await ev(`(() => { const s = document.createElement('div'); s.id = 'v11-src'; s.contentEditable = 'true';
      s.innerHTML = '<b>粗体</b> <a href="https://example.test/x">链接</a>'; document.body.append(s); s.focus();
      const r = document.createRange(); r.selectNodeContents(s); getSelection().removeAllRanges(); getSelection().addRange(r); })()`);
    await edit('c', 'KeyC', 67, 'copy');
    await ev(`document.getElementById('v11-src').remove()`);
    await focusInput(); await edit('v', 'KeyV', 86, 'paste');
    await untilDom(`${dom(a.id, '.dq-input')}.value === '粗体 [链接](https://example.test/x)'`, 'rich text pasted with its link preserved');
    assert.ok(netLog.size === richPosts && inputs.length === richTyped, 'a paste sends nothing');
    await fill('');
    // AG-18: a TIFF alone on the clipboard says what is supported; nothing is uploaded.
    await ev(`(() => { const dt = new DataTransfer(); dt.items.add(new File([new Uint8Array([73, 73, 42, 0])], 'a.tiff', { type: 'image/tiff' }));
      ${dom(a.id, '.dq-input')}.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
    await untilDom(`${dom(a.id, '.dq-notice')}.textContent === '只支持粘贴 PNG/JPEG/GIF/WebP 图片（剪贴板里是 TIFF）；其他格式可以拖进来作为文件'`, 'unsupported image hint');
    // AG-17: an image without a question: Enter only explains; 只粘贴 pastes without Enter.
    await ev(`(async () => { const cv = document.createElement('canvas'); cv.width = 8; cv.height = 8;
      const dt = new DataTransfer(); dt.items.add(new File([await new Promise((r) => cv.toBlob(r, 'image/png'))], 'image.png', { type: 'image/png' }));
      ${dom(a.id, '.dq-input')}.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
    await untilDom(`!!${dom(a.id, '.dq-image')}`, 'image chip');
    const posts = netLog.size, typed = inputs.length;
    await focusInput(); await key('Enter', 'Enter', 13, '\r');
    await untilDom(`${dom(a.id, '.dq-notice')}.textContent.startsWith('写个问题再发送')`, 'question hint');
    await pause(150);
    assert.equal(netLog.size, posts, 'Enter without a question sends nothing');
    await click(dom(a.id, '.dq-paste-only'));
    await until('paste-only delivered', () => inputs.length === typed + 1 && netLog.size === posts + 1, 5000);
    assert.equal(lastPost().submit, false);
    assert.match(inputs[typed].text, /^\x1b\[200~\/\S+\.png\x1b\[201~$/, 'pasted, no Enter');
    // AG-15: queued while working; 撤回 brings the text back.
    hook('SessionStart', { source: 'startup' });
    hook('UserPromptSubmit', { prompt: 'private busy fixture' });
    await until('agent working', async () => (await queueState()) === 'working');
    await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.state === 'working'`, 'page sees working');
    await focusInput(); await fill('先别发这条');
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('已排队');
    await click(dom(a.id, '.dq-withdraw'));
    await waitStatus('已撤回');
    assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '先别发这条');
    assert.equal((await api('/api/agents/' + a.agent.run + '/queue')).items.length, 0);
    // BG76-01: once loomd delivered it, 撤回 says so (loomd's delivered mark).
    await fill('这条会先送达');
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('已排队');
    const beforeDone = inputs.length;
    hook('Stop', {});
    await until('queued message delivered', () => inputs.length === beforeDone + 2, 5000);
    await click(dom(a.id, '.dq-withdraw'));
    await waitStatus('已送达，无法撤回');
    hook('UserPromptSubmit', { prompt: 'private busy fixture' });
    await until('agent working again', async () => (await queueState()) === 'working');
    // AG-16: ↓ reorders; 清空 asks with the count and leaves a message queued after the question.
    for (const text of ['一', '二']) await api('/api/agents/' + a.agent.run + '/queue', 'POST', { text, submit: true, when: 'queue' });
    await untilDom(`${dom(a.id, '.pane-head .dq-badge')}?.textContent.includes('排队 2 条')`, 'badge shows two');
    await click(dom(a.id, '.pane-head .dq-badge'));
    await untilDom(`document.querySelectorAll('.dialog .dq-item').length === 2`, 'two queued');
    await click(`document.querySelector('.dialog .dq-item [aria-label="下移"]')`);
    await until('reordered', async () => (await api('/api/agents/' + a.agent.run + '/queue')).items.map((x) => x.text).join() === '二,一');
    await untilDom(`document.querySelector('.dialog .dq-item summary.dq-text')?.textContent === '二'`, 'dialog shows the new order');
    await click(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent === '清空')`);
    await untilDom(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('撤回这 2 条排队消息？它们不会送达。'))`, 'clear asks with the count');
    await api('/api/agents/' + a.agent.run + '/queue', 'POST', { text: '三（问完之后才排进来）', submit: true, when: 'queue' });
    await click(`[...document.querySelectorAll('.dialog footer .btn.danger')].find((b) => b.textContent === '清空' && b.closest('.dialog').textContent.includes('撤回这'))`);
    await until('confirmed clear', async () => (await api('/api/agents/' + a.agent.run + '/queue')).items.map((x) => x.text).join() === '三（问完之后才排进来）');
    // 清空 is done once the dialog shows what is left: Escape while its
    // click is still running only shakes the dialog (modal-draft).
    await untilDom(`[...document.querySelectorAll('.dialog .dq-item summary.dq-text')].map((x) => x.textContent).join() === '三（问完之后才排进来）'`, 'dialog shows what clear left');
    await new Promise((r) => setTimeout(r, 0));
    await key('Escape', 'Escape', 27);
    await untilDom(`!document.querySelector('.dialog')`, 'queue dialog closed');
    await clearQueue();
    hook('Stop', {});
    results.push('V11/FT59-04: copied rich text preserves its link as Markdown, nothing uploaded or sent; AG-15..18 + BG76-01: TIFF paste → 「只支持粘贴 PNG/JPEG/GIF/WebP…」 (FT22-02 takes WebP); image without a question: Enter only hints, 只粘贴 pastes without Enter; 撤回 from 已排队 restores the text, after delivery it says 已送达，无法撤回; ↓ reorders; 清空 asks 「撤回这 2 条…」 and keeps the one queued after the question');
  }

  // FT75-01: Mod+Shift+Enter is 「插话」: when "steer" into the working
  // Claude, then 「它已看到」 once its transcript shows the queued command.
  {
    await reset();
    await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
    hook('SessionStart', { source: 'startup' });
    hook('UserPromptSubmit', { prompt: 'private busy fixture' });
    await until('agent working', async () => (await queueState()) === 'working');
    await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.state === 'working'`, 'page sees working');
    // FT94-01: while it works the placeholder says where Enter goes.
    await untilDom(`${dom(a.id, '.dq-input')}.placeholder.endsWith('：Enter 排到这一轮之后 · Ctrl+Shift+Enter 现在插话')`, 'working placeholder');
    // The send dropdown has the same item, enabled while Claude works.
    await click(dom(a.id, '.dq-later-btn'));
    await untilDom(`document.querySelector('.menu [data-item-label="插话"]')?.getAttribute('aria-disabled') === null`, '插话 in the send dropdown');
    await key('Escape', 'Escape', 27);
    await untilDom(`!document.querySelector('.menu')`, 'menu closed');
    await focusInput(); await fill('别动 proto，只改 handler');
    const typed = inputs.length, posts = netLog.size;
    await key('Enter', 'Enter', 13, '\r', 2 | 8); // Ctrl+Shift (the page is not on a Mac here)
    await until('steer typed', () => inputs.length === typed + 2 && netLog.size === posts + 1, 5000);
    assert.equal(lastPost().when, 'steer');
    assert.deepEqual(inputs.slice(typed).map((x) => x.text), ['\x1b[200~别动 proto，只改 handler\x1b[201~', '\r']);
    await waitStatus('已插话，等它下一步看到');
    // Claude hands it to the model mid-turn: the real attachment shape (providers testdata).
    const fixture = await fs.readFile(fileURLToPath(new URL('../../internal/agent/providers/testdata/claude-steer-queued.jsonl', import.meta.url)), 'utf8');
    const projects = path.join(env.HOME, '.claude', 'projects', rootA.replace(/[^A-Za-z0-9]/g, '-')); // Claude Code's own directory naming
    await fs.mkdir(projects, { recursive: true });
    await fs.appendFile(path.join(projects, manifest.root_session_id + '.jsonl'), fixture.replaceAll('STEER-7f3a do not touch proto, only the handler', '别动 proto，只改 handler'));
    await waitStatus('它已看到', 8000);
    results.push('FT75-01: Ctrl/⌘+Shift+Enter posted when=steer while Claude worked, typed paste+Enter at once, said 「已插话，等它下一步看到」 and 「它已看到」 once the transcript had the queued_command');
  }

  // BG86-01: a permission dialog on screen that loomd has not heard of yet
  // (its hook is still on its way): 插话 queues and types nothing.
  {
    await reset();
    await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
    hook('UserPromptSubmit', { prompt: 'private busy fixture' });
    await until('agent working', async () => (await queueState()) === 'working');
    await untilDom(`__loom.app.agents.get(${JSON.stringify(a.agent.run)})?.state === 'working'`, 'page sees working');
    screenMode = 'permission';
    await focusInput(); await fill('先别删');
    const typed = inputs.length, posts = netLog.size;
    await key('Enter', 'Enter', 13, '\r', 2 | 8);
    await until('steer posted', () => netLog.size === posts + 1, 5000);
    await waitStatus('没有插话：终端里有权限框还没回答，已排队');
    await pause(150);
    assert.equal(inputs.length, typed, 'nothing typed onto the dialog');
    screenMode = null;
    await clearQueue();
    results.push('BG86-01: with Claude\'s permission dialog on screen (no hook yet), ⌘⇧Enter queued 「先别删」 with 「没有插话：终端里有权限框还没回答，已排队」 and typed nothing');
  }

  // FT76-03: Enter answers a plain single-choice question through /reply; a
  // stale question keeps the text; a permission request is the terminal's.
  {
    await reset();
    await untilDom(`!document.querySelector('.toast')`, 'earlier toasts gone', 10000);
    const ask = (id, question, labels) => hook('PreToolUse', { tool_use_id: id, tool_name: 'AskUserQuestion', tool_input: { questions: [{ question, options: labels.map((label) => ({ label })) }] } });
    hook('UserPromptSubmit', { prompt: 'private question fixture' });
    ask('ft76-1', '要不要顺便改测试？', ['要', '不要']);
    await until('agent asks', async () => (await queueState()) === 'waiting');
    await untilDom(`${dom(a.id, '.dq-answer-to')}?.textContent === '将作为对「要不要顺便改测试？」的回答'`, 'composer says it answers the question');
    await screenshot('composer-answer-to');
    await focusInput(); await fill('不要');
    const before = inputs.length, nReplies = replies.length;
    await key('Enter', 'Enter', 13, '\r');
    await until('answer posted', () => replies.length === nReplies + 1 && replies.at(-1).status === 200, 5000);
    assert.equal(replies.at(-1).body.text, '不要');
    await until('answer typed', () => inputs.length > before, 5000);
    assert.equal(inputs.slice(before).map((x) => x.text).join(''), '2', 'the option by its number');
    await waitStatus('已回答');
    assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '');
    // Answered elsewhere first: the composer's answer is refused and stays.
    hook('PostToolUse', { tool_use_id: 'ft76-1', tool_name: 'AskUserQuestion' });
    ask('ft76-2', '用哪个方案？', ['方案 A', '方案 B']);
    await untilDom(`${dom(a.id, '.dq-answer-to')}?.textContent === '将作为对「用哪个方案？」的回答'`, 'second question');
    const qid = (await api('/api/agents?ws=' + ws.id)).find((c) => c.run === a.agent.run).ask.questionID;
    await api('/api/agents/' + a.agent.run + '/reply', 'POST', { terminal: a.id, agent: '', questionID: qid, text: '方案 A' });
    const afterMac = inputs.length;
    await focusInput(); await fill('方案 B，顺便补测试');
    await key('Enter', 'Enter', 13, '\r');
    await until('stale answer refused', () => replies.at(-1)?.status === 409, 5000);
    await waitStatus('文字留在输入框');
    assert.equal(await ev(`${dom(a.id, '.dq-retry')}.hidden`), true, 'a stale answer must not turn into an ordinary message on retry');
    assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '方案 B，顺便补测试');
    await pause(150);
    assert.equal(inputs.length, afterMac, 'nothing typed for the stale answer');
    // A permission request: the terminal's, with /reply's own reason (BG1-21
    // terminalOnly); Enter queues as before.
    hook('PostToolUse', { tool_use_id: 'ft76-2', tool_name: 'AskUserQuestion' });
    hook('PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'rm -rf build' } });
    await untilDom(`${dom(a.id, '.dq-answer-to')}?.textContent === '这是权限请求，不接受远程回答：请在终端里批准或拒绝去终端'`, 'permission: answer in the terminal');
    const posts = netLog.size, nReplies2 = replies.length;
    await focusInput(); await key('Enter', 'Enter', 13, '\r');
    await until('queued instead', () => netLog.size === posts + 1, 5000);
    assert.equal(replies.length, nReplies2, 'no /reply for a permission request');
    await click(dom(a.id, '.dq-to-terminal'));
    await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, '去终端 focuses the terminal', 3000);
    await clearQueue();
    hook('PostToolUse', { tool_name: 'Bash' });
    results.push('FT76-03: a plain question shows 「将作为对「…」的回答」, Enter went through /reply (option typed as its number), a question answered elsewhere got 409 with the text kept, a permission request says 请在终端里回答 with 去终端 and Enter queues');
  }

  // AG-07: the drawer's option goes through /reply; once the Mac (or anyone)
  // answered, the stale drawer button is refused and types nothing.
  await reset();
  const askArgs = { questions: [{ question: '用哪个方案？', options: [{ label: '方案 A' }, { label: '方案 B' }] }] };
  hook('UserPromptSubmit', { prompt: 'private question fixture' });
  hook('PreToolUse', { tool_use_id: 'ask-1', tool_name: 'AskUserQuestion', tool_input: askArgs });
  await until('agent asks', async () => (await queueState()) === 'waiting');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(a.agent.run)})`);
  await untilDom(`[...document.querySelectorAll('.ask .opts .btn')].some((b) => b.textContent === '方案 B')`, 'question with options in the drawer');
  const card = (await api('/api/agents?ws=' + ws.id)).find((c) => c.run === a.agent.run);
  const qid = card.ask.questionID;
  assert.ok(qid, 'the card carries the question identity');
  // The Mac answers first, through the same claim.
  const beforeMac = inputs.length;
  await api('/api/agents/' + a.agent.run + '/reply', 'POST', { terminal: a.id, agent: '', questionID: qid, text: '方案 A' });
  await until('mac reply written', () => inputs.length > beforeMac, 5000);
  const afterMac = inputs.length, nDrawer = replies.length;
  await click(`[...document.querySelectorAll('.ask .opts .btn')].find((b) => b.textContent === '方案 B')`);
  await until('drawer reply refused', () => replies.length > nDrawer && replies.at(-1)?.status === 409, 5000);
  assert.deepEqual(replies.at(-1).body, { terminal: a.id, agent: '', questionID: qid, text: '方案 B' });
  await untilDom(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已在别处回答'))`, 'answered-elsewhere notice');
  await pause(200);
  assert.equal(inputs.length, afterMac, 'a question answered on the Mac gets no second answer from the drawer');
  // A new question: the free-form reply box answers it through /reply too.
  hook('PostToolUse', { tool_use_id: 'ask-1', tool_name: 'AskUserQuestion' });
  hook('PreToolUse', { tool_use_id: 'ask-2', tool_name: 'AskUserQuestion', tool_input: { questions: [{ question: '还有别的要求吗？', options: [{ label: '没有' }] }] } });
  await untilDom(`document.querySelector('.ask .q')?.textContent.includes('还有别的要求') && !!document.querySelector('.ask .ask-reply')`, 'second question with a reply box');
  const beforeFree = inputs.length;
  await ev(`(() => { const i=document.querySelector('.ask .ask-reply'); i.focus(); i.value='加上单元测试'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  // Detail updates re-render the inspector while the user types. The reply box
  // keeps its text and the keyboard.
  await ev(`(() => {
    const i = window.__oldReply = document.querySelector('.ask .ask-reply');
    i.setSelectionRange(1, 4);
    document.querySelector('.ask .q').textContent = '正在刷新';
    __loom.agents.patchSessionDetail(${JSON.stringify(a.agent.run)}, {});
  })()`);
  await untilDom(`(() => {
    const i = document.querySelector('.ask .ask-reply');
    return document.querySelector('.ask .q')?.textContent.includes('还有别的要求')
      && i === window.__oldReply && document.activeElement === i
      && i.value === '加上单元测试' && i.selectionStart === 1 && i.selectionEnd === 4;
  })()`, 'reply box, focus and selection survive a re-render', 3000);
  await key('Enter', 'Enter', 13, '\r');
  await until('free-form reply posted', () => replies.at(-1)?.body.text === '加上单元测试' && replies.at(-1)?.status === 200, 5000);
  await until('free-form reply written', () => inputs.length > beforeFree, 5000);
  assert.ok(inputs.slice(beforeFree).map((x) => x.text).join('').includes('加上单元测试'));
  await ev('void __loom.agents.closeDrawer()');
  await reset();
  results.push('AG-07: drawer options and the free-form reply go through /reply with the questionID; after the Mac answered, the drawer gets 409, says 已在别处回答 and types nothing');
  // FT118-01: "/" first completes Claude's own commands from loomd's table;
  // a command says it runs in the terminal; a picker command, once sent,
  // hands the focus to the terminal to choose there.
  {
    await focusInput();
    await fill('/co');
    const lb = `document.getElementById(${JSON.stringify('dq-lb-' + a.id)})`;
    const listed = `[...${lb}.querySelectorAll('li .dq-slash')].map((x) => x.textContent).join()`;
    await untilDom(`${listed} === '/compact,/usage,/context,/resume'`, 'slash commands listed (names and aliases)');
    assert.equal(await ev(`${lb}.getAttribute('aria-label')`), '命令补全');
    await key('Enter', 'Enter', 13, '\r');
    assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '/compact ');
    await untilDom(`${dom(a.id, '.dq-notice')}.textContent.includes('作为命令发给') && !${dom(a.id, '.dq-notice')}.textContent.includes('在终端里选')`, 'command note');
    await fill('/model');
    await untilDom(`${listed} === '/model'`, 'model listed');
    await key('Escape', 'Escape', 27);
    await untilDom(`${dom(a.id, '.dq-notice')}.textContent.includes('发出后在终端里选')`, 'picker note');
    const before = inputs.length;
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('在终端里选');
    await untilDom(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`, 'terminal focused for the picker');
    assert.equal(inputs.slice(before).filter((x) => x.source === 'delivery').map((x) => x.text).join(''), '\x1b[200~/model\x1b[201~\r');
    await reset();
    results.push('FT118-01: "/co" lists /compact, /usage (/cost), /context, /resume (/continue) from Argo\'s table, Enter completes "/compact " with 作为命令发给 note; "/model" is pasted with its Enter and the terminal gets the focus (在终端里选)');
  }
  // FT177-01: @ also lists the workspace's sessions (real loomd index): the
  // user's own first, workers behind one folded row, not this Agent's own;
  // a pick puts a folded reference chip in, × drops it, a send carries it.
  {
    const projects = path.join(env.HOME, '.claude', 'projects', rootA.replace(/[^A-Za-z0-9]/g, '-'));
    await fs.mkdir(projects, { recursive: true });
    const rec = (id, entry, prompt) => JSON.stringify({ type: 'user', entrypoint: entry, sessionId: id, cwd: rootA, timestamp: new Date().toISOString(), message: { role: 'user', content: prompt } }) + '\n';
    const ref = '5f0c6a7e-1770-4000-8000-0000000000e1', worker = '5f0c6a7e-1770-4000-8000-0000000000e2';
    await fs.writeFile(path.join(projects, ref + '.jsonl'), rec(ref, 'cli', '定好 PPE 环境和引流参数') +
      JSON.stringify({ type: 'assistant', message: { content: [{ type: 'tool_use', id: 'e1', name: 'Edit', input: { file_path: path.join(rootA, 'ppe.yaml'), old_string: 'a', new_string: 'b' } }] } }) + '\n' +
      JSON.stringify({ type: 'user', message: { content: [{ type: 'tool_result', tool_use_id: 'e1', is_error: false, content: 'ok' }] } }) + '\n' +
      JSON.stringify({ type: 'assistant', message: { content: [{ type: 'text', text: '对话正文：引流比例 5%' }] } }) + '\n');
    await fs.writeFile(path.join(projects, worker + '.jsonl'), rec(worker, 'sdk-cli', '你在为 Argo 开发 PPE 分支'));
    const lb = `document.getElementById(${JSON.stringify('dq-lb-' + a.id)})`;
    const rows = `[...${lb}.querySelectorAll('li[role=option]')].map((x) => x.textContent)`;
    await focusInput();
    await fill('@PPE');
    await untilDom(`${lb}.querySelector('.dq-group')?.textContent.includes('会话') && ${rows}.some((t) => t.includes('定好 PPE')) && ${rows}.some((t) => t === 'worker 会话 1 个')`, 'sessions group with the worker row folded');
    assert.ok(!(await ev(`${rows}.some((t) => t.includes('Argo 开发'))`)), 'the worker session stays folded');
    // Arrow down to the row with text, from a list loomd has just answered.
    const choose = async (text) => {
      await fill(''); await untilDom(`${lb}.hidden`, 'list closed');
      await fill('@PPE'); await untilDom(`!${lb}.hidden && ${rows}.some((t) => t.includes(${JSON.stringify(text)}))`, 'listed: ' + text);
      const i = await ev(`${rows}.findIndex((t) => t.includes(${JSON.stringify(text)}))`);
      for (let n = 0; n < i; n++) await key('ArrowDown', 'ArrowDown', 40);
      await untilDom(`${lb}.querySelectorAll('li[role=option]')[${i}]?.getAttribute('aria-selected') === 'true'`, 'row selected');
      await key('Enter', 'Enter', 13, '\r');
    };
    await choose('worker 会话');
    await untilDom(`${rows}.some((t) => t.includes('Argo 开发'))`, 'worker rows unfolded');
    await screenshot('ft177-sessions-list');
    await choose('定好 PPE');
    const chip = `${dom(a.id, '.dq-box-main')}.querySelector('.ac-quote')`;
    await untilDom(`${chip}?.textContent.includes('会话 ') && ${dom(a.id, '.dq-input')}.value === ''`, 'reference chip in, @word out');
    const block = (await ev(`${chip}.querySelector('.ac-name').title`)).split('\n\n→ ')[0]; // the hover adds where it goes
    assert.match(block, /^参考会话：.*定好 PPE.*（Claude Code · .*）· 记录 .*\.jsonl · 只读，以工作区现状为准\n改过的文件：\n- .*ppe\.yaml/);
    assert.ok(!block.includes('引流比例'), 'no conversation text in the block');
    await screenshot('ft177-session-chip');
    await ev(`${chip}.querySelector('.ac-clear').click()`);
    await untilDom(`!${chip}`, '× removes the reference');
    await choose('定好 PPE');
    await untilDom(`!!${chip}`, 'chip back');
    await fill('看下这个');
    const before = inputs.length;
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('已送达');
    const sent = inputs.slice(before).filter((x) => x.source === 'delivery').map((x) => x.text).join('');
    assert.equal(sent, '\x1b[200~看下这个\n\n' + block + '\x1b[201~\r');
    await reset();
    results.push('FT177-01: @PPE lists 会话 from Argo\'s index (worker folded, unfolds on Enter); a pick puts a 会话 chip with the read-only block (record path, ppe.yaml) and drops the @word; × removes it; a send carries 看下这个 + the block');
  }
  // FT172-01: 「只讨论」 puts loomd's sentence in front of each message, shows
  // 讨论中 on the pane head, is kept for the Agent across a closed composer,
  // and stops once turned off.
  {
    const PREFIX = '只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。';
    const tag = `${dom(a.id, '.pane-head .dq-discuss-tag')}`;
    assert.equal(await ev(`${tag}.hidden`), true, '讨论中 hidden while off');
    await ev(`${dom(a.id, '.dq-discuss input')}.click()`); // a toast may cover the row
    await untilDom(`!${tag}.hidden && ${dom(a.id, '.dq-discuss input')}.checked`, '讨论中 on the pane head');
    assert.equal(await ev(`${dom(a.id, '.dq-discuss input')}.getAttribute('role')`), 'switch');
    await focusInput();
    await fill('两个 key 行不行');
    let before = inputs.length;
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('已送达');
    assert.equal(inputs.slice(before).filter((x) => x.source === 'delivery').map((x) => x.text).join(''), '\x1b[200~' + PREFIX + '两个 key 行不行\x1b[201~\r');
    await reset();
    // Closed and reopened, the composer still has it on for this Agent.
    await key('Escape', 'Escape', 27);
    await untilDom(`!${dom(a.id, '.dq-input')}`, 'composer closed');
    await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, true, { focus: false }))`);
    await untilDom(`${dom(a.id, '.dq-discuss input')}?.checked === true && !${tag}.hidden`, 'still on after reopening');
    await ev(`${dom(a.id, '.dq-discuss input')}.click()`); // a toast may cover the row
    await untilDom(`${tag}.hidden`, '讨论中 gone once off');
    await focusInput();
    await fill('拉分支改吧');
    before = inputs.length;
    await key('Enter', 'Enter', 13, '\r');
    await waitStatus('已送达');
    assert.equal(inputs.slice(before).filter((x) => x.source === 'delivery').map((x) => x.text).join(''), '\x1b[200~拉分支改吧\x1b[201~\r');
    await reset();
    results.push('FT172-01: 只讨论 on → the message goes with Argo\'s prefix and the pane head shows 讨论中; kept after closing the composer; off → plain message, tag gone');
  }
  // The fixture is a Claude engine: its Enter follows the paste after
  // KnownEnterDelay (10 ms), not the 400 ms other CLIs keep (U100(10)). The
  // gap is stamped when this process reads each write, so a busy machine
  // only adds to it (int44, load 120); the smallest gap over every send
  // above is the delay loomd used, and 400 ms would make every gap ≥ 400.
  const gaps = inputs.flatMap((x, i) => (x.source === 'delivery' && x.text.startsWith('\x1b[200~') && inputs[i + 1]?.source === 'delivery' && inputs[i + 1].id === x.id && inputs[i + 1].text === '\r' ? [+(inputs[i + 1].at - x.at).toFixed(1)] : []));
  assert.ok(gaps.length >= 4 && Math.min(...gaps) < 200, 'a Claude run gets its Enter right behind the paste: ' + JSON.stringify(gaps) + ' ms');
  results.push(`a Claude run gets its Enter right behind the paste (smallest of ${gaps.length} sends: ${Math.min(...gaps)} ms)`);

  // ---- FT59-02: a big draft shows its size; over 256 KiB it goes as a file ----
  await reset();
  // A page-side gate on POST /api/upload: 'fail' answers 503 once, 'hold'
  // waits for __openUpload() (so the draft can change mid-upload).
  await ev(`(() => { window.__plainFetch ??= window.fetch; window.__up = { mode: '', n: 0 };
    window.fetch = async (input, init = {}) => {
      if (init.method === 'POST' && String(input).endsWith('/api/upload')) {
        window.__up.n++;
        if (window.__up.mode === 'fail') { window.__up.mode = ''; return new Response(JSON.stringify({ error: 'fixture upload down' }), { status: 503, headers: { 'Content-Type': 'application/json' } }); }
        if (window.__up.mode === 'hold') { window.__up.mode = ''; await new Promise((r) => { window.__openUpload = r; }); }
      }
      return window.__plainFetch(input, init); };
    return true; })()`);
  // Earlier failures leave toasts over the button row's right end.
  await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove())`);
  const sizeView = () => ev(`(() => { const s=${dom(a.id, '.dq-size')}, b=${dom(a.id, '.dq-as-file')}; return { size: s.hidden ? '' : s.textContent, warn: s.dataset.kind === 'warn', asFile: !b.hidden }; })()`);
  await focusInput(); await fill('行\n'.repeat(20));
  await until('show draft size', async () => !!(await sizeView()).size);
  assert.deepEqual(await sizeView(), { size: '21 行 · 80 B', warn: false, asFile: false }, '21 lines show the size, no attachment offer');
  await fill('短消息');
  await until('hide size for a short draft', async () => !(await sizeView()).size);
  assert.deepEqual(await sizeView(), { size: '', warn: false, asFile: false }, 'a short draft shows nothing');
  const logLine = (i) => `2026-11-06 10:00:${String(i % 60).padStart(2, '0')} INFO step ${i} 中文 ${'x'.repeat(70)}`;
  const bigText = Array.from({ length: 4000 }, (_, i) => logLine(i)).join('\n');
  const bigBytes = Buffer.byteLength(bigText);
  assert.ok(bigBytes > 256 << 10, 'fixture is over 256 KiB');
  await fill(bigText);
  await until('offer attachment', async () => (await sizeView()).asFile);
  assert.deepEqual(await sizeView(), { size: `4000 行 · ${Math.round(bigBytes / 1024)} KiB`, warn: true, asFile: true }, 'over the limit: warn and offer the attachment');
  const beforeBig = inputs.length, postsBig = netLog.size;
  await key('Enter', 'Enter', 13, '\r');
  await untilDom(`${dom(a.id, '.dq-notice')}?.textContent.includes('超过单条消息 256 KiB 的上限，没有发送')`, 'refused before sending');
  await pause(200);
  assert.equal(netLog.size, postsBig, 'no queue request for an over-limit draft');
  assert.equal(inputs.length, beforeBig);
  const sizeShot = await screenshot('composer-size');
  // Upload fails: the draft stays, nothing is sent, nothing was stored.
  const uploadRoot = path.join(state, 'uploads'); // BG7-01: <state>/uploads
  const stored = async () => { const out = []; const walk = async (d) => { for (const e of await fs.readdir(d, { withFileTypes: true }).catch(() => [])) e.isDirectory() ? await walk(path.join(d, e.name)) : out.push(path.join(d, e.name)); }; await walk(uploadRoot); return out; };
  const storedBefore = (await stored()).length;
  await ev(`window.__up.mode = 'fail'`);
  await click(dom(a.id, '.dq-as-file'));
  await untilDom(`${dom(a.id, '.dq-notice')}?.textContent.includes('存为附件失败') && ${dom(a.id, '.dq-notice')}.textContent.includes('fixture upload down')`, 'upload failure shown');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value === ${JSON.stringify(bigText)} && !${dom(a.id, '.dq-input')}.readOnly`), true, 'a failed upload keeps the draft, editable');
  assert.equal((await stored()).length, storedBefore, 'a failed upload stores nothing');
  assert.equal(inputs.length, beforeBig);
  // The draft changes while the upload is in flight: it is not overwritten
  // and nothing is sent.
  await ev(`window.__up.mode = 'hold'`);
  await click(dom(a.id, '.dq-as-file'));
  await untilDom(`!!window.__openUpload && ${dom(a.id, '.dq-input')}.readOnly`, 'upload in flight, draft read-only');
  await ev(`(() => { const t=${dom(a.id, '.dq-input')}; t.value='上传时改了'; window.__openUpload(); })()`);
  await untilDom(`${dom(a.id, '.dq-notice')}?.textContent.includes('正文在上传时改了，没有发送')`, 'changed draft kept');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '上传时改了');
  await pause(200);
  assert.equal(inputs.length, beforeBig, 'a draft changed mid-upload sends nothing');
  // Success: the file holds the draft byte for byte, the Agent gets @path + one line.
  await fill(bigText);
  const upsBefore = await ev('window.__up.n');
  await click(dom(a.id, '.dq-as-file'));
  await until('attachment note delivered', () => inputs.length === beforeBig + 2, 10000);
  const note = inputs[beforeBig].text;
  const filePath = /@(\S+\.txt)/.exec(note)?.[1];
  assert.ok(filePath?.startsWith(uploadRoot + '/') && filePath.endsWith('.txt'), 'the note mentions the uploaded file: ' + note.slice(0, 200));
  assert.equal(await fs.readFile(filePath, 'utf8'), bigText, 'the uploaded file is the draft, byte for byte');
  assert.ok(note.includes('正文共 4000 行') && note.includes('超过单条消息 256 KiB 的上限，已存为附件'), 'one line says why');
  assert.equal(inputs[beforeBig + 1].text, '\r', 'sent with Enter like any composer message');
  assert.equal(await ev('window.__up.n') - upsBefore, 1, 'one upload for one attachment send');
  await waitStatus('已送达');
  await until('hide size for a short draft', async () => !(await sizeView()).size);
  assert.deepEqual(await sizeView(), { size: '', warn: false, asFile: false }, 'the cleared composer shows no size');
  results.push(`size label from 21 lines; a ${Math.round(bigBytes / 1024)} KiB draft is refused before sending, a failed upload keeps it and stores nothing, a mid-upload edit is kept, and 存为附件发送 delivers @path + one line with the file byte-identical`);

  // ---- FT59-04: rich text keeps links, tables and lists as Markdown ----
  // The clipboard is real: Chromium copies a rendered block (its own text/html
  // serialization with inline styles and tbody), then real Ctrl+V and
  // Ctrl+Shift+V paste it into the composer.
  await page.send('Browser.grantPermissions', { permissions: ['clipboardReadWrite', 'clipboardSanitizedWrite'], origin: url });
  await ev(`(() => { const d = document.createElement('div'); d.id = 'rich-src';
    d.innerHTML = '<p>见 <a href="https://x.test/doc?a=1">实验配置</a>，字段如下表</p><table><tr><th>字段</th><th>含义</th></tr><tr><td>ab_id</td><td>实验 <b>ID</b> | 主键</td></tr></table><ul><li>一</li><li>二 <code>*.log</code></li></ul>';
    document.body.append(d); const r = document.createRange(); r.selectNodeContents(d); getSelection().removeAllRanges(); getSelection().addRange(r);
    return true; })()`);
  assert.equal((await page.send('Runtime.evaluate', { expression: `document.execCommand('copy')`, userGesture: true, returnByValue: true })).result.value, true, 'Chromium copied the rendered block');
  await ev(`document.getElementById('rich-src').remove()`);
  const richMd = '见 [实验配置](https://x.test/doc?a=1)，字段如下表\n\n| 字段 | 含义 |\n| --- | --- |\n| ab_id | 实验 ID \\| 主键 |\n\n- 一\n- 二 `*.log`';
  // Both keys run the plain `paste` command, so the clipboard HTML reaches the
  // composer either way and only its Mod+Shift+V rule can keep the paste
  // plain (Chromium's pasteAndMatchStyle drops the HTML by itself).
  const pasteKey = (shift) => page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'v', code: 'KeyV', windowsVirtualKeyCode: 86, modifiers: 2 | (shift ? 8 : 0), commands: ['paste'] })
    .then(() => page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'v', code: 'KeyV', windowsVirtualKeyCode: 86, modifiers: 2 | (shift ? 8 : 0) }));
  await focusInput(); await fill('前文 ');
  await pasteKey(false);
  await untilDom(`${dom(a.id, '.dq-input')}.value.length > 10`, 'rich paste inserted');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), '前文 ' + richMd, 'links, the table (pipe escaped) and the list arrive as Markdown at the caret');
  assert.equal(await ev(`${dom(a.id, '.dq-rich')}.hidden ? '' : ${dom(a.id, '.dq-rich')}.textContent`), '已保留 1 个链接、1 张表、1 个列表 · 改为纯文本');
  const richShot = await screenshot('composer-rich-paste');
  // 改为纯文本 swaps exactly the pasted part back to the browser's text/plain.
  await click(dom(a.id, '.dq-rich button'));
  const plainNow = await ev(`${dom(a.id, '.dq-input')}.value`);
  assert.ok(plainNow.startsWith('前文 见 实验配置，字段如下表') && !plainNow.includes('](') && !plainNow.includes('| ---'), 'undo gives the plain text back: ' + JSON.stringify(plainNow.slice(0, 80)));
  assert.equal(await ev(`${dom(a.id, '.dq-rich')}.hidden`), true);
  // Edited after the paste: the undo goes away instead of replacing the wrong text.
  await fill(''); await pasteKey(false);
  await untilDom(`!${dom(a.id, '.dq-rich')}.hidden`, 'rich paste again');
  await ev(`(() => { const t=${dom(a.id, '.dq-input')}; t.setRangeText('X', 3, 4); t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  assert.equal(await ev(`${dom(a.id, '.dq-rich')}.hidden`), true, 'an edit inside the pasted Markdown drops the undo');
  // Ctrl+Shift+V is always plain.
  await fill(''); await pasteKey(true);
  await untilDom(`${dom(a.id, '.dq-input')}.value.length > 10`, 'plain paste inserted');
  const matchStyle = await ev(`${dom(a.id, '.dq-input')}.value`);
  assert.ok(matchStyle.startsWith('见 实验配置，字段如下表') && !matchStyle.includes(']('), 'Ctrl+Shift+V pastes the plain text: ' + JSON.stringify(matchStyle.slice(0, 80)));
  assert.equal(await ev(`${dom(a.id, '.dq-rich')}.hidden`), true);
  await fill('');
  results.push('rich paste from Chromium\'s real clipboard keeps the link, table and list as Markdown at the caret; 改为纯文本 restores text/plain; an edit drops the undo; Ctrl+Shift+V stays plain');

  // ---- FT59-05: a pasted terminal log loses colour codes and progress redraws ----
  // A real clipboard write and a real Ctrl+V: the textarea itself would turn
  // each lone \r into a line, so the composer cleans the paste on the way in.
  await reset();
  const termLog = '\x1b[0;32mINFO\x1b[0m start\r\n 10%|#  |\r 55%|## |\r100%|###|\r\nDone \x1b[1;31mFAIL\x1b[m 中文';
  const clean = 'INFO start\n100%|###|\nDone FAIL 中文';
  assert.equal((await page.send('Runtime.evaluate', { expression: `navigator.clipboard.writeText(${JSON.stringify(termLog)}).then(() => true)`, userGesture: true, awaitPromise: true, returnByValue: true })).result.value, true, 'clipboard written');
  await focusInput(); await fill('');
  await pasteKey(false);
  await untilDom(`${dom(a.id, '.dq-input')}.value.length > 0`, 'log pasted');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), clean, 'colours gone whole, the progress bar at its last state');
  assert.equal(await ev(`${dom(a.id, '.dq-notice')}.textContent`), '已去掉终端控制码，进度条只留最后状态');
  const beforeLog = inputs.length;
  await key('Enter', 'Enter', 13, '\r');
  await until('cleaned log delivered', () => inputs.length === beforeLog + 2, 5000);
  assert.equal(inputs[beforeLog].text, '\x1b[200~' + clean + '\x1b[201~', 'argo delivers exactly the cleaned text');
  results.push('a pasted coloured log with a \\r progress bar arrives cleaned in the composer and is delivered as such');

  // ---- FT37-02: a slow link points at the composer once ----
  // The Mac shell reports the RTT; typing goes into the terminal itself.
  const rtt = (...ms) => ev(`(() => { for (const v of ${JSON.stringify(ms)}) window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'rtt', ms: v } })); return true; })()`);
  const hint = (id) => ev(`(() => { const n=${dom(id, '.latency-hint')}; return n ? n.textContent : null; })()`);
  const typeIn = async (id, text) => {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
    await untilDom(`document.activeElement === ${dom(id, '.xterm-helper-textarea')}`, 'terminal focused');
    for (const ch of text) await page.send('Input.insertText', { text: ch });
  };
  const loadPage = async () => {
    await ev('window.__oldDocument = true');
    await page.send('Page.reload', {});
    // An evaluate during the navigation fails ("target navigated"): keep polling.
    await until('page ready again', () => ev('!window.__oldDocument && document.documentElement?.dataset.ready === "1" && !!window.__loom').catch(() => false));
    await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)})`);
    await untilDom(`!!${dom(a.id, '.xterm-screen')}`, 'agent terminal visible again');
  };
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, false))`);
  await untilDom(`!${dom(a.id, '.dq-composer')}`, 'composer closed');
  await ev(`document.querySelector('.toasts')?.replaceChildren()`); // the failure toast above would cover the hint's buttons
  await rtt(120);
  await typeIn(a.id, 'abcdefghijkl');
  assert.equal(await hint(a.id), null, 'no hint at 120 ms');
  await rtt(250, 260, 240); // median with the 120 still in the window: 245
  await ev(`__loom.switchContext(${JSON.stringify(subCtx)})`);
  await untilDom(`!!${dom(subTermId, '.xterm-screen')}`, 'plain terminal visible');
  await typeIn(subTermId, 'abcdefghijkl');
  assert.equal(await hint(subTermId), null, 'no hint in a terminal without an Agent');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)})`);
  const beforeHint = inputs.length;
  await typeIn(a.id, '一二三四五六七八九');
  assert.equal(await hint(a.id), null, '9 characters: no hint yet');
  await typeIn(a.id, '十');
  const shown = await untilDom(`${dom(a.id, '.latency-hint')}?.textContent`, 'latency hint');
  assert.match(shown, /网络延迟较高（约 250 ms），可以用输入框在本地写完再发/);
  await until('every typed key reached the PTY unchanged', () => inputs.slice(beforeHint).filter((x) => x.id === a.id).map((x) => x.text).join('') === '一二三四五六七八九十', 3000);
  assert.equal(await ev(`document.activeElement === ${dom(a.id, '.xterm-helper-textarea')}`), true, 'the hint takes no focus');
  assert.equal(await ev(`${dom(a.id, '.latency-hint')}.getAttribute('role')`), 'status');
  await click(`[...${dom(a.id, '.latency-hint')}.querySelectorAll('button')].find((b) => b.textContent.startsWith('打开输入框'))`);
  await untilDom(`document.activeElement === ${dom(a.id, '.dq-input')}`, 'composer opened and focused');
  assert.equal(await hint(a.id), null, 'opening the composer ends the hint');
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(a.id)}, false))`);
  await typeIn(a.id, 'abcdefghijkl');
  assert.equal(await hint(a.id), null, 'once per session');
  await loadPage();
  await rtt(250);
  await typeIn(a.id, 'abcdefghij');
  await untilDom(`!!${dom(a.id, '.latency-hint')}`, 'latency hint in a new session');
  await click(`[...${dom(a.id, '.latency-hint')}.querySelectorAll('button')].find((b) => b.textContent === '不再提示')`);
  await untilDom(`!${dom(a.id, '.latency-hint')}`, 'hint closed');
  await loadPage();
  await rtt(250);
  await typeIn(a.id, 'abcdefghijkl');
  assert.equal(await hint(a.id), null, '不再提示 holds across sessions');
  results.push('FT37-02: above 200 ms median RTT the 10th visible character typed into an Agent terminal shows one status hint (not below, not in a plain shell, keys not intercepted, no focus taken); 打开输入框 opens the composer; once per session; 不再提示 persists');

  assert.deepEqual(errors, []);
  await fs.writeFile(path.join(scratch, 'latest-e2e.json'), JSON.stringify({ base, results, timing, inputs, imeShot, focusShots: { palette: focusPaletteShot, dialog: focusDialogShot, composer: focusComposerShot }, sizeShot, richShot, pageErrors: errors }, null, 2));
  console.log('PASS\n' + results.map((r) => '  ✓ ' + r).join('\n'));
  console.log('TIMING ' + JSON.stringify(timing));
  console.log('Screenshot: ' + imeShot);
} catch (e) {
  console.error('Fixture evidence: ' + base);
  console.error('Page errors: ' + JSON.stringify(errors));
  await fs.writeFile(path.join(base, 'daemon.log'), logs.join(''));
  await fs.writeFile(path.join(base, 'fixture-inputs.json'), JSON.stringify(inputs, null, 2));
  if (page) await screenshot('failure').catch(() => {});
  throw e;
} finally {
  page?.close(); await chrome?.close();
  if (daemon) { const ended = daemon.exitCode !== null || daemon.signalCode !== null ? Promise.resolve() : once(daemon, 'exit'); try { process.kill(-daemon.pid, 'SIGTERM'); } catch { /* own process exited */ } await ended; }
  for (const socket of clients) socket.destroy();
  await Promise.all([ptyFixture, vscodeHTTP].filter(Boolean).map((s) => new Promise((r) => { s.close(r); s.closeAllConnections?.(); })));
}
