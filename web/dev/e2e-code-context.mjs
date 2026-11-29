import { createProjectFixture } from './project-fixture.mjs';
// Real loomd + browser/xterm + isolated ptyd/VS Code protocol fixtures.
// No PTY, real Agent CLI, model, credentials, or user's service is invoked.
//   node web/dev/e2e-code-context.mjs [--loomd <path>] [--shots <dir>]
// LOOM_VSCODE_TARBALL=/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz is
// installed into this run's private XDG data dir (never the user's install).
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import net from 'node:net';
import http from 'node:http';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import codeContext from '../../vscode-ext/loom-bridge/code-context.js';
import { runMarker, trackTestEnv, installVSCode, loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const binary = loomdBinary(argv);
const scratch = process.env.LOOM_CONTEXT_SCRATCH || '/tmp/argo-agent-code-context-20261101';
await fs.mkdir(scratch, { recursive: true });
const shots = shotsDir(argv, scratch);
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
// /api/health reports vscode:true only for an installed editor; the private
// fake server socket below still serves the page through loomd's proxy.
installVSCode(binary, env);

const inputs = [], terms = new Map(), clients = new Set(), subscribers = new Set(), attachedPeers = new Map(), logs = [], requests = [], results = [], actionShots = {}, errors = [];
let nextTerm = 0, daemon, chrome, page, vscodeHTTP, ptyFixture, httpOrigin, api, heldReply, holdNext = false, rejectNextInput = false;
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(label, fn, timeout = 15000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { const r = await fn(); if (r) return r; await pause(40); }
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
      if (attached) { if (kind === 'D') inputs.push({ id: attached, text: body.toString(), source: 'terminal' }); continue; }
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
      else if (req.op === 'input') {
        if (rejectNextInput) { rejectNextInput = false; reply({ ok: false, error: 'fixture rejected write' }); continue; }
        const text = Buffer.from(req.data, 'base64').toString();
        inputs.push({ id: req.id, text, source: 'delivery' }); reply({ ok: true });
        // The private input fixture displays received paste text as a native
        // prompt would; product code never synthesizes terminal output.
        const visible = text.replace(/\x1b\[(?:200|201)~/g, '').replace(/\r?\n/g, '\r\n');
        for (const [peer, id] of attachedPeers) if (id === req.id) peer.write(frame('D', visible));
      }
      else if (req.op === 'attach') {
        attached = req.id; attachedPeers.set(socket, attached); reply({ ok: true, terminal: term });
        reply({ type: 'snapshot', cols: term.cols, rows: term.rows, modes: { '2004': true }, offset: 0, prefix: 0, resume: false });
        socket.write(frame('D', '\x1b[?2004hIsolated Agent input fixture\r\n> '));
      } else if (req.op === 'rename') { term.title = req.title; reply({ ok: true }); }
      else if (req.op === 'resize') reply({ ok: true });
      else if (req.op === 'kill') { terms.delete(req.id); reply({ ok: true }); }
      else reply({ ok: true, allowed: false });
    }
  });
}

const ev = (js) => page.evaluate(js);
const waitDOM = (js) => until(js, () => ev(js));
const selector = (id, child = '') => `[data-term="${id}"] ${child}`.trim();
const dom = (id, child) => `document.querySelector(${JSON.stringify(selector(id, child))})`;
async function click(query, clickCount = 1) {
  const point = await ev(`(() => { const e=${query}; if(!e) throw Error('missing click target'); const b=e.getBoundingClientRect(); return {x:b.x+b.width/2,y:b.y+b.height/2}; })()`);
  for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount });
}
async function key(key, code, number, text, modifiers = 0) {
  for (const type of ['keyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, key, code, windowsVirtualKeyCode: number, text: type === 'keyDown' ? text : undefined, modifiers });
}
async function screenshot(name) {
  const { data } = await page.send('Page.captureScreenshot', { format: 'png' });
  const output = path.join(shots, name + '.png'); await fs.writeFile(output, Buffer.from(data, 'base64')); return output;
}
function editor(file, text, dirty = false) {
  const doc = { uri: { scheme: 'file', fsPath: file }, languageId: 'javascript', version: 1, isDirty: dirty, text,
    getText(range) { if (!range) return this.text; const lines = this.text.split('\n'); const offset = (p) => lines.slice(0, p.line).reduce((n, s) => n + s.length + 1, 0) + p.character; return this.text.slice(offset(range.start), offset(range.end)); } };
  return { document: doc, selection: { isEmpty: false, start: { line: 1, character: 0 }, end: { line: 3, character: 0 } } };
}
async function extension(root, initial, workspaceFile) {
  const host = { window: { activeTextEditor: initial, tabGroups: { all: [{ tabs: [{ get isDirty() { return host.workspace.textDocuments.some(d => d.isDirty); } }] }] } },
    workspace: { textDocuments: [initial.document] }, closeDecision: 'cancel' };
  host.window.tabGroups.close = async (groups, preserveFocus) => {
    assert.equal(groups, host.window.tabGroups.all); assert.equal(preserveFocus, true);
    if (host.closeDecision === 'cancel' && codeContext.editorStatus(host).dirty) return false;
    for (const doc of host.workspace.textDocuments) if (doc.isDirty && host.closeDecision === 'save') await fs.writeFile(doc.uri.fsPath, doc.text);
    for (const doc of host.workspace.textDocuments) doc.isDirty = false;
    host.window.tabGroups.all[0].tabs = []; host.window.activeTextEditor = null; host.workspace.textDocuments = [];
    return true;
  };
  const peer = net.connect(path.join(state, 'vscode/bridge.sock')); clients.add(peer); await once(peer, 'connect');
  peer.on('close', () => clients.delete(peer)); peer.setEncoding('utf8');
  const send = (m) => peer.write(JSON.stringify(m) + '\n');
  let buffer = '';
  peer.on('data', (chunk) => {
    buffer += chunk; let newline;
    while ((newline = buffer.indexOf('\n')) >= 0) {
      const msg = JSON.parse(buffer.slice(0, newline)); buffer = buffer.slice(newline + 1);
      if (!msg.id) continue;
      if (msg.type === 'editor_status') { send({ id: msg.id, result: codeContext.editorStatus(host) }); continue; }
      if (msg.type === 'editor_close') { codeContext.closeEditors(host).then(result => send({ id: msg.id, result }), e => send({ id: msg.id, error: e.message })); continue; }
      let result, error;
      try { result = msg.type === 'context_snapshot' ? codeContext.snapshot(host, msg) : {}; } catch (e) { error = e.message; }
      const respond = () => {
        send(error ? { id: msg.id, error } : { id: msg.id, result });
      };
      if (msg.type === 'context_snapshot') { requests.push({ ...msg, workspaceFile }); if (holdNext) { holdNext = false; heldReply = respond; continue; } }
      respond();
    }
  });
  send({ type: 'hello', workspaceFile, folders: [root] });
  return { peer, host, send, workspaceFile,
    report() {
      const e = host.window.activeTextEditor, meta = codeContext.describe(e);
      send({ type: 'code_context', ...(meta || {}) });
      if (meta?.hasSelection) send({ type: 'selection', ...meta, text: e.document.getText(e.selection) });
    },
    change(e) {
      host.window.activeTextEditor = e;
      host.window.tabGroups.all[0].tabs = e ? [{ get isDirty() { return host.workspace.textDocuments.some(d => d.isDirty); } }] : [];
      if (e) host.workspace.textDocuments = host.workspace.textDocuments.filter((d) => d.uri.fsPath !== e.document.uri.fsPath).concat(e.document);
      this.report();
    },
  };
}

try {
  ptyFixture = net.createServer(fixturePTY); await new Promise((r) => ptyFixture.listen(path.join(state, 'ptyd-v1.sock'), r));
  const port = await freePort(), url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  for (const stream of [daemon.stdout, daemon.stderr]) stream.on('data', (b) => logs.push(b.toString()));
  const token = await until('private fixture token', async () => { try { return (await fs.readFile(path.join(state, 'token'), 'utf8')).trim(); } catch { return false; } });
  api = async (p, method = 'GET', body) => {
    const r = await fetch(url + p, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const data = await r.json(); assert.ok(r.ok, `${p}: ${r.status} ${JSON.stringify(data)}`); return data;
  };
  await until('argo ready', async () => { try { return await api('/api/health'); } catch { return false; } });
  vscodeHTTP = http.createServer((_req, res) => { res.setHeader('Content-Type', 'text/html'); res.end('<!doctype html><p>Isolated VS Code protocol fixture</p>'); });
  await new Promise((r) => vscodeHTTP.listen(path.join(state, 'vscode/server.sock'), r));
  const rootA = path.join(env.HOME, 'repo-a'), rootB = path.join(env.HOME, 'repo-b');
  await fs.mkdir(rootA); await fs.mkdir(rootB);
  const fileA = path.join(rootA, '中文 file.js'), fileB = path.join(rootB, '中文 file.js');
  const source = 'const first = 1;\nconst selected = "α";\nconst last = "β";\n';
  await fs.writeFile(fileA, source); await fs.writeFile(fileB, 'other workspace\n');
  const ws = await createProjectFixture((p,b,m)=>api(p,m,b), 'Code context acceptance', [rootA, rootB]);
  const otherWS = await createProjectFixture((p,b,m)=>api(p,m,b), 'Other workspace', [rootB]);
  const a = await api('/api/agents', 'POST', { ws: ws.id, cwd: rootA, context: 'root:' + rootA, profile: 'Context fixture' });
  const b = await api('/api/agents', 'POST', { ws: ws.id, cwd: rootA, context: 'root:' + rootA, profile: 'Context fixture' });
  const shell = await api('/api/terminals', 'POST', { ws: ws.id, cwd: rootA, context: 'root:' + rootA });
  const shellB = await api('/api/terminals', 'POST', { ws: ws.id, cwd: rootB, context: 'root:' + rootB });
  for (const t of [a, b]) await api('/api/agents/' + t.agent.run + '/reset', 'POST');
  const browserHost = process.env.LOOM_CONTEXT_HTTP_HOST || '127.0.0.1';
  if (browserHost !== '127.0.0.1') {
    // The product remains loopback-only. A private namespace proxy exposes an
    // ordinary HTTP browser origin while preserving the daemon's Host guard.
    const headers = req => ({ ...req.headers, host: `127.0.0.1:${port}`, ...(req.headers.origin ? { origin: url } : {}) });
    httpOrigin = http.createServer((req, res) => {
      const upstream = http.request(url + req.url, { method: req.method, headers: headers(req) }, r => { res.writeHead(r.statusCode, r.headers); r.pipe(res); });
      upstream.on('error', () => { res.writeHead(502); res.end(); }); req.pipe(upstream);
    });
    httpOrigin.on('upgrade', (req, socket, head) => {
      const upstream = net.connect(port, '127.0.0.1'); clients.add(socket); clients.add(upstream);
      socket.on('close', () => { clients.delete(socket); upstream.destroy(); }); upstream.on('close', () => { clients.delete(upstream); socket.destroy(); });
      socket.on('error', () => upstream.destroy()); upstream.on('error', () => socket.destroy());
      upstream.on('connect', () => { upstream.write(`${req.method} ${req.url} HTTP/${req.httpVersion}\r\n${Object.entries(headers(req)).map(([k,v])=>`${k}: ${v}`).join('\r\n')}\r\n\r\n`); if(head.length) upstream.write(head); socket.pipe(upstream); upstream.pipe(socket); });
    });
    await new Promise(r => httpOrigin.listen(port, browserHost, r));
  }
  chrome = await launchChrome(['--headless=new', '--window-size=1160,820'], env); page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails));
  await page.send('Runtime.enable'); await page.send('Page.enable'); await page.send('Page.navigate', { url: `http://${browserHost}:${port}/?t=${token}` });
  await waitDOM('document.documentElement?.dataset.ready === "1"');
  await ev(`__loom.bus.emit('toggle-code', true); true`);
  if (httpOrigin) {
    assert.equal(await ev('isSecureContext'), false, 'ordinary HTTP IP origins use the same editor initialization');
    assert.equal(await ev('typeof crypto.randomUUID'), 'undefined', 'acceptance runs without the secure-context-only UUID API');
    results.push('ordinary HTTP IP origin initializes editor tabs and creates fresh iframe identities with isSecureContext=false and no crypto.randomUUID');
  }
  await ev(`(async()=>{window.contextDelivery=await import('/js/delivery.js');window.contextBridge=await import('/js/vsbridge.js');window.contextBus=(await import('/js/util.js')).bus;await __loom.switchWorkspace(${JSON.stringify(ws.id)})})()`);
  const visibleScope = (ctx) => until('visible iframe private workspace scope', () => ev(`(() => {
    const f=[...document.querySelectorAll('.code-frame')].find(f=>!f.hidden&&f.dataset.ctx===${JSON.stringify(ctx)});
    const src=f?.querySelector('iframe')?.src;return src&&new URL(src).searchParams.get('workspace');
  })()`));
  const windowID = (ctx) => ev(`contextBridge.expectedWindowID(${JSON.stringify(ctx)})`);
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootB)});contextBus.emit('editor-show',{ctx:${JSON.stringify('root:' + rootB)},root:${JSON.stringify(rootB)}})`);
  const extB = await extension(rootB, editor(fileB, 'other workspace\n'), await visibleScope('root:' + rootB));
  await until('root B native connection identity', () => windowID('root:' + rootB));
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootA)});contextBus.emit('editor-show',{ctx:${JSON.stringify('root:' + rootA)},root:${JSON.stringify(rootA)}});__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  await waitDOM(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(a.id)}`);
  await waitDOM(`${dom(a.id, '.xterm-screen')} !== null`);
  let ext = await extension(rootA, editor(fileA, source), await visibleScope('root:' + rootA));
  await until('root A native connection identity', () => windowID('root:' + rootA));
  const mentionA = '@"中文 file.js"#2-3';
  const tabButton = id => `document.querySelector(${JSON.stringify(`[data-editor-tab="${id}"]`)})`;
  const waitVersion = (id, document) => waitDOM(`(async()=>{const e=(await import('/js/code-context.js')).codeContextFor(${JSON.stringify(id)});return e?.ref.path===${JSON.stringify(document.uri.fsPath)}&&e?.ref.version===${document.version};})()`);
  async function question(id, text) {
    // send() ignores an Enter while the previous delivery is still running
    // (sending flag); wait for the composer to be idle instead of racing it.
    await waitDOM(`(() => { const c = ${dom(id, '.dq-composer')}; return !c || c.getAttribute('aria-busy') !== 'true'; })()`);
    await ev(`(() => { const t=${dom(id, '.dq-input')}; t.value=${JSON.stringify(text)}; t.dispatchEvent(new Event('input', { bubbles: true })); t.focus(); })()`);
    await key('Enter', 'Enter', 13, '\r');
  }
  async function delivered(id, text, expected) {
    await api('/api/agents/' + (id === a.id ? a.agent.run : b.agent.run) + '/reset', 'POST');
    const before = inputs.length;
    await question(id, text);
    await until('one explicit submitted question', () => inputs.length === before + 2);
    assert.deepEqual(inputs[before], { id, source: 'delivery', text: '\x1b[200~' + expected + '\x1b[201~' });
    assert.deepEqual(inputs[before + 1], { id, source: 'delivery', text: '\r' });
    await waitDOM(`${dom(id, '.ac-chip')}===null && ${dom(id, '.dq-input')}.value===''`);
    return before;
  }
  const passive = { ...ext.host.window.activeTextEditor, selection: { isEmpty: true, start: { line: 0, character: 0 }, end: { line: 0, character: 0 } } };
  ext.send({ type: 'code_context', ...codeContext.describe(passive) });
  await pause(150);
  assert.equal(await ev('document.querySelectorAll(".ac-chip").length'), 0, 'a file open/focus without a real selection attaches no whole-file draft');
  assert.equal(await ev(`${dom(a.id, '.dq-composer')}`), null, 'a file open/focus without a real selection does not pop a reference composer');
  assert.equal(await ev(`${dom(a.id, '.ac-mode')}`), null, 'the whole-file range dropdown is removed');
  assert.equal(inputs.length, 0);
  results.push('a passive file open/focus with no non-empty selection creates no whole-file reference, no reference row/composer and no PTY/queue writes');
  ext.report();
  await waitDOM(`${dom(a.id, '.ac-name')}?.textContent === ${JSON.stringify(mentionA)}`);
  assert.equal(await ev(`${dom(a.id, '.ac-add')}`), null);
  assert.ok(await ev(`!!${dom(a.id, '.dq-compact')}`));
  assert.equal(inputs.length, 0, 'selection stages without native input or queue writes');
  assert.equal((await api('/api/agents/' + a.agent.run + '/queue')).items.length, 0);
  assert.equal(await ev(`document.activeElement===${dom(a.id, '.xterm-helper-textarea')}`), true, 'automatic draft does not steal editor/terminal focus');
  // A closed composer owns no chip row: the reference is not painted across
  // the pane. Reopening brings the same staged reference back inside the box.
  await click(dom(a.id, '.dq-close'));
  await waitDOM(`${dom(a.id, '.dq-composer')}===null && document.querySelectorAll('.ac-chip').length===0`);
  const paneRows = await ev(`(() => { const p=${dom(a.id)}; return [...p.children].filter(e => e.classList.contains('ac-chip')).length; })()`);
  assert.equal(paneRows, 0, 'no full-width reference row above the native terminal');
  await click(`document.querySelector(${JSON.stringify(`[data-term="${a.id}"] .dq-toggle`)})`);
  await waitDOM(`!!${dom(a.id, '.dq-box-main .ac-chip')}`);
  assert.equal(await ev(`${dom(a.id, '.dq-box-main')}.contains(${dom(a.id, '.ac-chip')})`), true);
  results.push('closing the composer removes the chip entirely (no full-width row); reopening restores it inside the input box');
  const prompt = '  保留的提示\n第二行  ';
  await ev(`${dom(a.id, '.dq-input')}.value=${JSON.stringify(prompt)};${dom(a.id, '.dq-input')}.setSelectionRange(3,3)`);
  actionShots.selectionPending = await screenshot('compact-selection-automatic-draft');
  results.push('native selection automatically creates a compact @path#2-3 draft with no extra reference button, no focus change, no queue and no PTY input');

  await ev(`__loom.term.focusTerminal(${JSON.stringify(b.id)})`); ext.report(); await pause(120);
  assert.ok(await ev(`!!${dom(a.id, '.ac-chip')}`));
  assert.equal(await ev(`${dom(b.id, '.ac-chip')}`), null, 'identical source metadata remains fixed to A after focus moves');
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), prompt);
  assert.deepEqual(await ev(`[${dom(a.id, '.dq-input')}.selectionStart,${dom(a.id, '.dq-input')}.selectionEnd]`), [3, 3]);
  ext.host.window.activeTextEditor.document.version++; ext.report();
  await waitVersion(b.id, ext.host.window.activeTextEditor.document);
  assert.equal(await ev(`${dom(a.id, '.ac-chip')}`), null);
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), prompt, 'source updates do not modify the question text');
  assert.equal(await ev('document.querySelectorAll(".ac-chip").length'), 1);
  assert.equal(inputs.length, 0);
  results.push('same signature keeps its original Agent; changed selection replaces the one reference on the newly visible Agent without accumulating or changing user drafts');

  await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  ext.host.window.activeTextEditor.document.version++; ext.report(); await waitVersion(a.id, ext.host.window.activeTextEditor.document);
  const start = await delivered(a.id, prompt, prompt + '\n\n' + mentionA);
  assert.equal(requests.at(-1).mode, 'selection');
  assert.equal(requests.at(-1).selectionEndLine, 4);
  const sentRef = await ev(`(() => { const l=${dom(a.id, '.dq-last')}; return { hidden: l.hidden,
    status: ${dom(a.id, '.dq-status')}.textContent, ref: ${dom(a.id, '.dq-last-ref')}.textContent }; })()`);
  assert.equal(sentRef.hidden, false);
  assert.equal(sentRef.status, '已送达');
  assert.match(sentRef.ref, /中文 file\.js.*#2-3/, 'the last-sent summary shows the reference it carried');
  ext.report(); await pause(120); assert.equal(await ev(`${dom(a.id, '.ac-chip')}`), null);
  actionShots.selectionInInput = await screenshot('compact-selection-delivered');
  results.push('explicit question sends the exact compact @path#2-3 with its original whitespace once; no fenced code or automatic selection submission');

  // ---- FT136-01: a multi-send writes each reference for the target's directory ----
  // a reads from repo-a, c from repo-b: a keeps @"中文 file.js"#2-3, c gets the
  // absolute file (the file is not in c's directory). Same for a dropped file.
  // c lives only for this step: the steps below expect no Agent in repo-b.
  const c = await api('/api/agents', 'POST', { ws: ws.id, cwd: rootB, context: 'root:' + rootB, profile: 'Context fixture' });
  await api('/api/agents/' + c.agent.run + '/reset', 'POST');
  await waitDOM(`__loom.app.agents.has(${JSON.stringify(c.agent.run)})`);
  // An Agent started elsewhere joins the page the way a restored tab does.
  await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(c)}, { placement: 'tab', focus: false })`);
  await waitDOM(`__loom.app.terms.has(${JSON.stringify(c.id)})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  const pick = async (target) => {
    await click(dom(a.id, '.ms-to'));
    await waitDOM(`!!document.querySelector('.menu [data-item-key="run:${target.agent.run}"]')`);
    await click(`document.querySelector('.menu [data-item-key="run:${target.agent.run}"]')`);
    await key('Escape', 'Escape', 27);
    await waitDOM(`!document.querySelector('.menu') && ${dom(a.id, '.ms-to')}.textContent.includes('发给 2 个')`);
  };
  const multi = async (text) => {
    for (const t of [a, c]) await api('/api/agents/' + t.agent.run + '/reset', 'POST');
    const before = inputs.length;
    await question(a.id, text);
    // Each target gets its paste and then its own Enter.
    await until('both targets got the question and its Enter', () => inputs.length === before + 4);
    const of = (id) => inputs.slice(before).find((x) => x.id === id && x.text !== '\r')?.text;
    return { a: of(a.id), c: of(c.id) };
  };
  ext.host.window.activeTextEditor.document.version++; ext.report(); await waitVersion(a.id, ext.host.window.activeTextEditor.document);
  await pick(c);
  assert.equal(await ev(`!${dom(a.id, '.ms-refnote')}.hidden`), true, 'the composer says references are written per target');
  await ev(`${dom(a.id, '.ms-refnote')}.dispatchEvent(new MouseEvent('mouseenter'))`);
  const note = await ev(`${dom(a.id, '.ms-refnote')}.title`);
  assert.ok(note.includes(mentionA) && note.includes('@' + JSON.stringify(fileA) + '#2-3'), 'the hover lists what each target reads: ' + note);
  const sentCode = await multi('两边都按这个口径改');
  assert.equal(sentCode.a, '\x1b[200~两边都按这个口径改\n\n' + mentionA + '\x1b[201~', 'the sender keeps its relative ⌘L reference');
  assert.equal(sentCode.c, '\x1b[200~两边都按这个口径改\n\n@' + JSON.stringify(fileA) + '#2-3\x1b[201~', 'the Agent in repo-b reads the absolute file');
  results.push('FT136-01 ⌘L: a multi-send gives the sender @"中文 file.js"#2-3 and the Agent in the other directory the absolute file, and the composer hover lists both');
  await waitDOM(`${dom(a.id, '.ms-to')}.textContent === '多发'`);
  await pick(c);
  await ev(`(() => { const ta=${dom(a.id, '.dq-input')}; ta.focus(); ta.value=''; ta.dispatchEvent(new Event('input', { bubbles: true }));
    const dt = new DataTransfer();
    dt.setData('resourceurls', JSON.stringify(['vscode-remote://fixture' + ${JSON.stringify(fileA)}]));
    dt.setData('text/uri-list', 'vscode-remote://fixture' + ${JSON.stringify(fileA)});
    for (const type of ['dragenter','dragover','drop']) ${dom(a.id, '.dq-composer')}.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt })); })()`);
  await waitDOM(`${dom(a.id, '.dq-input')}.value.includes('@"中文 file.js"')`);
  const dropped = await ev(`${dom(a.id, '.dq-input')}.value`);
  const sentDrop = await multi(dropped + '看这个文件');
  assert.equal(sentDrop.a, '\x1b[200~@"中文 file.js" 看这个文件\x1b[201~');
  assert.equal(sentDrop.c, '\x1b[200~@' + JSON.stringify(fileA) + ' 看这个文件\x1b[201~', 'a dropped file is written for the other directory too');
  results.push('FT136-01 drop: the dropped @path is relative for the sender and absolute for the Agent in the other directory');
  await ev(`void __loom.term.closePane('terminal:' + ${JSON.stringify(c.id)}, { ask: false })`);
  await waitDOM(`!__loom.app.terms.has(${JSON.stringify(c.id)}) && !__loom.term.paneOf(${JSON.stringify(c.id)})`);

  // AG-05: ⌘L appends. An explicit reference stays when the next selection
  // replaces the live one; each chip has its own ×; one message carries them
  // all in order.
  {
    const ed = ext.host.window.activeTextEditor;
    const chips = () => ev(`[...${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-chip')].map(c => (c.classList.contains('ac-pin') ? 'pin:' : 'live:') + c.querySelector('.ac-name').textContent + (c.getAttribute('aria-busy') === 'true' ? '…' : ''))`);
    const select = (from, to) => { ed.selection = { isEmpty: false, start: { line: from, character: 0 }, end: { line: to, character: 0 } }; };
    select(1, 3); ext.send({ type: 'send', ...codeContext.describe(ed), text: ed.document.getText(ed.selection) });
    await waitDOM(`(async()=>{const e=(await import('/js/code-context.js')).codeContextFor(${JSON.stringify(a.id)});return e?.active===false&&e.ref.startLine===2;})()`);
    select(0, 1); ext.report();
    await until('first explicit reference kept as a pin', async () => JSON.stringify(await chips()) === JSON.stringify(['pin:' + mentionA, 'live:@"中文 file.js"#1']));
    ext.send({ type: 'send', ...codeContext.describe(ed), text: ed.document.getText(ed.selection) }); await pause(120);
    assert.deepEqual(await chips(), ['pin:' + mentionA, 'live:@"中文 file.js"#1'], '⌘L on the same selection is that reference, not a second copy');
    select(2, 3); ext.report();
    // Assert the exact snapshot observed by the wait, including aria-busy.
    // A second independent read adds no guarantee and can race a later UI update.
    const expectedPins = ['pin:' + mentionA, 'pin:@"中文 file.js"#1', 'live:@"中文 file.js"#3'];
    const settledPins = await until('second explicit reference resolved', async () => {
      const current = await chips();
      return JSON.stringify(current) === JSON.stringify(expectedPins) ? current : false;
    });
    assert.deepEqual(settledPins, expectedPins);
    assert.ok(requests.slice(-2).every((r) => r.mode === 'file' && !r.active), 'a kept reference is checked against its buffer version, not the moved selection');
    const multiShot = await screenshot('compact-multi-reference');
    await click(`${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-pin')[1].querySelector('.ac-clear')`);
    await until('one pin removed on its own', async () => JSON.stringify(await chips()) === JSON.stringify(['pin:' + mentionA, 'live:@"中文 file.js"#3']));
    await delivered(a.id, '两段一起看', '两段一起看\n\n' + mentionA + '\n@"中文 file.js"#3');
    assert.deepEqual(await ev(`[...${dom(a.id, '.dq-box-main')}.querySelectorAll('.ac-chip')].length`), 0);
    ext.report(); await pause(120);
    actionShots.multi = multiShot;
    results.push('AG-05: ⌘L appends — an explicit reference displaced by the next selection stays as its own chip (validated by buffer version), × removes one chip, and one message carries the references in order');
  }

  const dirtyText = 'unsaved first\nunsaved selected α\nunsaved tail β\n';
  const dirty = editor(fileA, dirtyText, true); dirty.document.version = 20;
  ext.change(dirty); await waitVersion(a.id, dirty.document);
  assert.equal(await ev(`${dom(a.id, '.ac-dirty')}.hidden`), false);
  await api('/api/agents/' + a.agent.run + '/reset', 'POST');
  const beforeDirty = inputs.length;
  await question(a.id, '检查未保存选区');
  await until('dirty selection submitted with full buffer file', () => inputs.length === beforeDirty + 2);
  const dirtyPayload = inputs[beforeDirty].text;
  const snapshotPath = JSON.parse(dirtyPayload.match(/未保存快照：@("[^\n]+")#2-3/)[1]);
  assert.equal(await fs.readFile(snapshotPath, 'utf8'), dirtyText, 'the entire actual unsaved buffer keeps the original line numbers');
  assert.equal(await fs.readFile(fileA, 'utf8'), source, 'the source file stays saved on disk');
  assert.equal(dirtyPayload, '\x1b[200~检查未保存选区\n\n' + mentionA + '（未保存快照：@' + JSON.stringify(snapshotPath) + '#2-3）\x1b[201~');
  assert.equal(dirtyPayload.includes('unsaved selected'), false);
  assert.deepEqual(requests.slice(-2).map(r => r.mode), ['selection', 'file']);
  actionShots.dirty = await screenshot('compact-unsaved-snapshot-reference');
  results.push('dirty selection validates its exact native version/positions, uploads the full unchanged buffer, and sends compact original + snapshot references with no source write or fenced code');

  dirty.selection.isEmpty = true; dirty.document.version++; ext.report();
  ext.send({ type: 'send', ...codeContext.describe(dirty) });
  await waitDOM(`(async()=>{const e=(await import('/js/code-context.js')).codeContextFor(${JSON.stringify(a.id)});return e?.mode==='file'&&e?.ref.version===${dirty.document.version};})()`);
  assert.equal(await ev(`${dom(a.id, '.ac-name')}.textContent`), '@"中文 file.js"');
  assert.equal(await ev(`${dom(a.id, '.ac-range')}.textContent`), '');
  assert.equal(await ev(`${dom(a.id, '.ac-mode')}`), null);
  await api('/api/agents/' + a.agent.run + '/reset', 'POST');
  const beforeWhole = inputs.length; await question(a.id, '整个未保存文件');
  await until('dirty whole file sent', () => inputs.length === beforeWhole + 2);
  const fullPath = JSON.parse(inputs[beforeWhole].text.match(/未保存快照：@("[^\n]+")）/)[1]);
  assert.equal(await fs.readFile(fullPath, 'utf8'), dirtyText);
  assert.equal(inputs[beforeWhole].text, '\x1b[200~整个未保存文件\n\n@"中文 file.js"（未保存快照：@' + JSON.stringify(fullPath) + '）\x1b[201~');
  dirty.document.version++; dirty.document.text = ''; dirty.selection.isEmpty = true;
  ext.send({ type: 'send', ...codeContext.describe(dirty) }); await waitVersion(a.id, dirty.document);
  await api('/api/agents/' + a.agent.run + '/reset', 'POST');
  const beforeEmpty = inputs.length; await question(a.id, '空缓冲');
  await until('empty dirty file sent', () => inputs.length === beforeEmpty + 2);
  const emptyPath = JSON.parse(inputs[beforeEmpty].text.match(/未保存快照：@("[^\n]+")）/)[1]);
  assert.equal(await fs.readFile(emptyPath, 'utf8'), '');
  results.push('explicit whole-file send omits line suffix; full dirty and empty buffers are exact controlled file references, never undefined or older disk contents');

  dirty.document.version++; dirty.document.text = 'small\nselection\n' + 'x'.repeat(70000); dirty.selection.isEmpty = false;
  dirty.selection.end = { line: 2, character: 0 }; ext.report(); await waitVersion(a.id, dirty.document);
  const beforeFailure = inputs.length;
  await question(a.id, 'keep draft');
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('先保存')`);
  assert.equal(inputs.length, beforeFailure);
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), 'keep draft');
  assert.ok(await ev(`!!${dom(a.id, '.ac-chip')}`));
  results.push('a small dirty selection in an oversized full buffer reports save-first, preserving the exact draft/reference without truncation or disk fallback');

  dirty.document.version++; dirty.document.text = dirtyText; dirty.selection.end = { line: 3, character: 0 }; ext.report(); await waitVersion(a.id, dirty.document);
  await api('/api/agents/' + a.agent.run + '/reset', 'POST'); rejectNextInput = true;
  await question(a.id, 'retry draft');
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('fixture rejected write')`);
  assert.equal(inputs.length, beforeFailure);
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), 'retry draft');
  assert.ok(await ev(`!!${dom(a.id, '.ac-chip')}`));
  assert.equal(await ev(`${dom(a.id, '.ac-mode')}`), null);
  await question(a.id, 'retry draft'); await until('retry submitted once', () => inputs.length === beforeFailure + 2);
  results.push('delivery errors preserve the question and current reference, release busy state, and allow one explicit retry');

  const manifest = JSON.parse(await fs.readFile(path.join(state, 'sessions', a.agent.run, 'manifest.json')));
  execFileSync(binary, ['hook'], { env: { ...env, LOOM_RUN_ID: a.agent.run, LOOM_LAUNCH_ID: manifest.launch_id }, input: JSON.stringify({ hook_event_name: 'UserPromptSubmit', session_id: manifest.root_session_id, prompt: 'private busy fixture' }) });
  await until('real hook marks fixture working', async () => (await api('/api/agents/' + a.agent.run + '/queue')).state === 'working');
  dirty.document.isDirty = false; dirty.document.text = source; dirty.document.version++; ext.report(); await waitVersion(a.id, dirty.document);
  const beforeBusy = inputs.length;
  await pause(120);
  assert.equal(inputs.length, beforeBusy); assert.equal((await api('/api/agents/' + a.agent.run + '/queue')).items.length, 0);
  await question(a.id, 'busy question');
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('已排队')`);
  assert.match(await ev(`${dom(a.id, '.dq-status')}.textContent`), /已排队（第 1 条）/);
  const queued = await api('/api/agents/' + a.agent.run + '/queue');
  assert.equal(queued.items.length, 1); assert.equal(queued.items[0].submit, true);
  assert.equal(queued.items[0].text, 'busy question\n\n' + mentionA);
  assert.equal(inputs.length, beforeBusy);
  actionShots.queued = await screenshot('compact-draft-explicit-queue');
  await api('/api/agents/' + a.agent.run + '/reset', 'POST');
  await until('queued explicit question delivered after idle', () => inputs.length === beforeBusy + 2);
  results.push('busy Agent selection changes only its draft; an explicit question enters the existing queue once, then delivers after idle');

  dirty.document.version++; ext.report(); await waitVersion(a.id, dirty.document);
  await api('/api/agents/' + a.agent.run + '/reset', 'POST');
  holdNext = true; const beforeStale = inputs.length;
  await question(a.id, 'keep asynchronous draft'); await until('held snapshot', () => !!heldReply);
  await click(dom(a.id, '.ac-clear')); heldReply(); heldReply = null;
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('已变化')`);
  assert.equal(inputs.length, beforeStale); assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), 'keep asynchronous draft');
  ext.report(); await pause(120); assert.equal(await ev(`${dom(a.id, '.ac-chip')}`), null);
  results.push('clearing the one reference during a snapshot rejects its stale completion and preserves the unsent question');

  const initialTabs = await ev('__loom.app.ui.editorTabs.tabs');
  const tabA = initialTabs.find(t => t.roots[0] === rootA), tabB = initialTabs.find(t => t.roots[0] === rootB);
  dirty.document.version++; ext.report(); await waitVersion(a.id, dirty.document);
  holdNext = true; await question(a.id, 'source switch draft'); await until('held source snapshot', () => !!heldReply);
  await click(tabButton(tabB.id)); await click(tabButton(tabA.id)); heldReply(); heldReply = null;
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('已变化')`);
  assert.equal(inputs.length, beforeStale); assert.equal(await ev(`${dom(a.id, '.ac-chip')}`), null);
  assert.equal(await ev(`${dom(a.id, '.dq-input')}.value`), 'source switch draft');
  results.push('source tab A→B→A invalidates an in-flight snapshot even when the original native window returns');

  let heldAdoption;
  page.on('Fetch.requestPaused', p => { heldAdoption = p; });
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/agents/*/ide/manual-context', requestStage: 'Response' }] });
  const lateFile = path.join(rootA, 'late-adoption.js'); await fs.writeFile(lateFile, source);
  ext.change(editor(lateFile, source)); await until('held native adoption', () => heldAdoption);
  assert.equal(heldAdoption.responseStatusCode, 200);
  const oldSource = ext, oldScope = ext.workspaceFile, reloadedWindow = await windowID('root:' + rootA);
  const oldToken = await ev('__loom.code.source()?.token');
  ext.host.closeDecision = 'save'; assert.equal(await ev('__loom.code.reload()'), true);
  // E-01: the rebuilt iframe reopens the same workspace (so VS Code restores
  // its editors); its identity is the new iframe token and the new connection.
  const newScope = await visibleScope('root:' + rootA); assert.equal(newScope, oldScope);
  ext = await extension(rootA, dirty, newScope);
  await until('new native identity', async () => { const w = await windowID('root:' + rootA); return w && w !== reloadedWindow; });
  assert.notEqual(await ev('__loom.code.source()?.token'), oldToken);
  await page.send('Fetch.continueRequest', { requestId: heldAdoption.requestId }); await page.send('Fetch.disable'); await pause(120);
  assert.equal(await ev(`${dom(a.id, '.ac-chip')}`), null); assert.equal(inputs.length, beforeStale);
  oldSource.peer.destroy();
  results.push('source recreation rejects a delayed manual adoption; the rebuilt iframe (same E-01 scope, new iframe token and connection) cannot inherit an old pending reference');

  await click(tabButton(tabB.id));
  const sourceB = 'const b = 1;\nconst cross = "source B";\nconst bTail = 3;\n'; await fs.writeFile(fileB, sourceB);
  const editorB = editor(fileB, sourceB); extB.change(editorB); await waitVersion(a.id, editorB.document);
  const mentionB = '@' + JSON.stringify(fileB) + '#2-3';
  assert.equal(await ev(`${dom(a.id, '.ac-name')}.textContent`), mentionB);
  // E-04: B's file is outside A's directories; the first send only asks.
  const askedBefore = inputs.length;
  await question(a.id, 'cross source');
  await waitDOM(`${dom(a.id, '.dq-notice')}.textContent.includes('再按一次发送')`);
  assert.equal(inputs.length, askedBefore);
  await delivered(a.id, 'cross source', 'cross source\n\n' + mentionB);
  assert.equal(requests.at(-1).workspaceFile, extB.workspaceFile);
  results.push('source B sends an exact absolute compact reference to visible Agent A and validates the snapshot in B’s native window');

  editorB.document.version++; extB.report(); await waitVersion(a.id, editorB.document);
  await ev(`__loom.switchContext(${JSON.stringify('root:' + rootB)})`);
  assert.ok(await ev(`!!${dom(a.id, '.ac-chip')}`));
  editorB.document.version++; extB.report(); await pause(120);
  assert.equal(await ev('document.querySelectorAll(".ac-chip").length'), 0);
  const beforeShell = inputs.length;
  extB.send({ type: 'send', ...codeContext.describe(editorB), text: editorB.document.getText(editorB.selection) });
  await waitDOM(`document.querySelector('.toast.warn')?.textContent.includes('请先选择一个可见的 Agent 窗格')`);
  assert.equal(inputs.length, beforeShell);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(a.id)})`);
  assert.equal(await ev(`${dom(a.id, '.ac-chip')}`), null);
  assert.equal(await ev('__loom.app.ui.editorTabs.active'), tabB.id);
  results.push('shell-only contexts create no hidden Agent drafts or input writes; changed source invalidates the old reference, and returning to A cannot resurrect it');

  editorB.document.version++; extB.report(); await waitVersion(a.id, editorB.document);
  const oldWindow = await windowID('root:' + rootB); extB.peer.destroy(); await waitDOM(`${dom(a.id, '.ac-chip')}===null`);
  const extReconnect = await extension(rootB, editorB, extB.workspaceFile);
  await until('reconnected source window', async () => { const id = await windowID('root:' + rootB); return id && id !== oldWindow; });
  extReconnect.report(); await waitVersion(a.id, editorB.document);
  let heldUpload;
  page.on('Fetch.requestPaused', p => { if (p.request.url.endsWith('/api/upload')) heldUpload = p; });
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/upload', requestStage: 'Response' }] });
  editorB.document.version++; editorB.document.isDirty = true; editorB.document.text = sourceB + '// unsaved full buffer\n';
  extReconnect.report(); await waitVersion(a.id, editorB.document);
  const beforeUpload = inputs.length;
  await question(a.id, 'upload source draft'); await until('upload held after exact snapshot', () => heldUpload);
  assert.equal(heldUpload.responseStatusCode, 200);
  await click(tabButton(tabA.id)); await click(tabButton(tabB.id));
  await page.send('Fetch.continueRequest', { requestId: heldUpload.requestId }); heldUpload = null;
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('已变化')`);
  assert.equal(inputs.length, beforeUpload); assert.equal(await ev(`${dom(a.id,'.dq-input')}.value`), 'upload source draft');
  editorB.document.version++; extReconnect.report(); await waitVersion(a.id, editorB.document);
  await question(a.id, 'upload target draft'); await until('upload held before target replacement', () => heldUpload);
  await ev(`__loom.term.paneOf(${JSON.stringify(a.id)}).info.agent.run='replaced-target-run'`);
  await page.send('Fetch.continueRequest', { requestId: heldUpload.requestId }); heldUpload = null;
  await waitDOM(`${dom(a.id, '.dq-status')}.textContent.includes('已变化')`);
  assert.equal(inputs.length, beforeUpload); assert.equal(await ev(`${dom(a.id,'.dq-input')}.value`), 'upload target draft');
  await ev(`__loom.term.paneOf(${JSON.stringify(a.id)}).info.agent.run=${JSON.stringify(a.agent.run)}`);
  await page.send('Fetch.disable');
  editorB.document.version++; extReconnect.report(); await waitVersion(a.id, editorB.document);
  results.push('source-tab change or target-run replacement while upload is in flight rejects the completed snapshot reference and preserves the question with zero input writes');
  const wideShot = await screenshot('compact-draft-wide');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 560, height: 720, deviceScaleFactor: 1, mobile: false });
  await ev("document.querySelector('#sidebar').classList.add('collapsed');document.querySelector('#code').classList.add('collapsed');document.querySelectorAll('.col-sash').forEach(e=>e.hidden=true);__loom.term.refitAll()");
  await ev(`${dom(a.id)}.style.maxWidth='230px'`);
  const bounds = await ev(`(()=>{const p=${dom(a.id)}.getBoundingClientRect(),c=${dom(a.id,'.dq-composer')}.getBoundingClientRect(),box=${dom(a.id,'.dq-box')},br=box.getBoundingClientRect(),chip=${dom(a.id,'.ac-chip')},cr=chip.getBoundingClientRect(),t=${dom(a.id,'.xterm-host')}.getBoundingClientRect(),ta=${dom(a.id,'.dq-input')}.getBoundingClientRect();const inside=(sel)=>{const e=document.querySelector(sel);if(!e||e.hidden)return false;const b=e.getBoundingClientRect();return b.width>0&&b.left>=p.left&&b.right<=p.right;};return {height:c.height,terminalBottom:t.bottom,top:c.top,chipInBox:chip.closest('.dq-box')===box,chipParent:chip.parentElement.className,chipWithinBox:cr.left>=br.left&&cr.right<=br.right&&cr.width<=br.width,chipRight:cr.right,inputLeft:ta.left,retryVisible:inside('[data-term="${a.id}"] .dq-retry'),hideVisible:inside('[data-term="${a.id}"] .dq-last-hide'),parts:{last:${dom(a.id,'.dq-last')}.getBoundingClientRect().height,box:br.height,main:${dom(a.id,'.dq-box-main')}.getBoundingClientRect().height,chip:cr.height,input:ta.height,row:${dom(a.id,'.dq-row')}.getBoundingClientRect().height},controls:[...${dom(a.id,'.ac-chip')}.children].filter(e=>!e.hidden).map(e=>{const b=e.getBoundingClientRect();return b.width>0&&b.x>=p.x&&b.right<=p.right})};})()`);
  assert.ok(bounds.controls.every(Boolean), `narrow pane controls: ${JSON.stringify(bounds)}`); assert.ok(bounds.terminalBottom <= bounds.top);
  assert.ok(bounds.height < 100, `automatic composer stays compact (${bounds.height}px ${JSON.stringify(bounds.parts)})`);
  assert.equal(bounds.chipInBox, true, 'the reference chip lives inside the input box');
  assert.match(bounds.chipParent, /dq-box-main/, 'the chip shares the textarea first line');
  assert.equal(bounds.chipWithinBox, true, 'the chip never exceeds the input box width');
  assert.equal(bounds.retryVisible, true, 'the failure retry stays reachable in a 230px pane');
  assert.equal(bounds.hideVisible, true, 'the summary can be collapsed in a 230px pane');
  assert.equal(await ev(`${dom(a.id,'.ac-range')}.textContent`), '#2-3');
  assert.equal(await ev(`(()=>{const r=${dom(a.id,'.ac-range')}.getBoundingClientRect(),p=${dom(a.id)}.getBoundingClientRect();return r.width>0&&r.left>=p.left&&r.right<=p.right;})()`), true, 'long cross-cwd path keeps its line range visible');
  const narrowShot = await screenshot('compact-draft-narrow');
  await ev(`${dom(a.id,'.ac-clear')}.focus()`); await key('Enter', 'Enter', 13, '\r'); await waitDOM(`${dom(a.id,'.ac-chip')}===null`);
  assert.equal(await ev(`${dom(a.id,'.dq-input')}.value`), 'upload target draft');
  results.push('disconnect clears stale sources; reconnect uses a new native connection; 230px pane keeps compact reference/range/clear controls reachable above the uncovered terminal');

  await page.send('Emulation.setDeviceMetricsOverride', { width: 1160, height: 820, deviceScaleFactor: 1, mobile: false });
  await ev("document.querySelector('#sidebar').classList.remove('collapsed');document.querySelector('#code').classList.remove('collapsed');document.querySelectorAll('.col-sash').forEach(e=>e.hidden=false);__loom.term.refitAll()");
  await ev(`${dom(a.id)}.style.maxWidth=''`);
  await ev(`${tabButton(tabA.id)}.focus()`); await key('F2', 'F2', 113);
  await waitDOM('!!document.querySelector(".code-tab-rename")');
  // Real macOS/WebKit IME cycle: marked candidate-confirm Enter, composition
  // end, an unmarked redispatch Enter in the same gesture, then keyup; only a
  // later frame's Enter is the user's own submit.
  await ev('(()=>{const i=document.querySelector(".code-tab-rename");i.value="中文候选";i.dispatchEvent(new CompositionEvent("compositionstart"));i.dispatchEvent(new KeyboardEvent("keydown",{key:"Enter",keyCode:229,isComposing:true,bubbles:true,cancelable:true}));})()');
  assert.equal(await ev('document.activeElement.className'), 'code-tab-rename');
  await ev('(()=>{const i=document.querySelector(".code-tab-rename");i.dispatchEvent(new CompositionEvent("compositionend"));i.value="Source A";i.dispatchEvent(new KeyboardEvent("keydown",{key:"Enter",keyCode:13,bubbles:true,cancelable:true}));})()');
  assert.equal(await ev('!!document.querySelector(".code-tab-rename")'), true, 'the WebKit redispatch Enter does not save the rename');
  await ev('(()=>{const i=document.querySelector(".code-tab-rename");i.dispatchEvent(new KeyboardEvent("keyup",{key:"Enter",keyCode:13,bubbles:true}));})()');
  await ev('new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))');
  await key('Enter', 'Enter', 13, '\r');
  await waitDOM(`${tabButton(tabA.id)}?.textContent==='Source A'`);
  const identities = await ev('[...document.querySelectorAll(".code-frame iframe")].map(f=>f.src)');
  await ev(`__loom.switchWorkspace(${JSON.stringify(otherWS.id)})`); ext.report(); extReconnect.report(); await pause(120);
  assert.equal(await ev('document.querySelectorAll(".ac-chip").length'), 0);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await waitDOM(`!!${dom(a.id,'.dq-input')}`);
  assert.equal(await ev(`${dom(a.id,'.dq-input')}.value`), 'upload target draft', 'workspace pane recreation preserves the question draft');
  assert.deepEqual(await ev('[...document.querySelectorAll(".code-frame iframe")].map(f=>f.src)'), identities);
  assert.equal(await ev('__loom.app.ui.editorTabs.active'), tabB.id);
  assert.equal(await ev('__loom.app.ui.editorTabs.tabs.find(t=>t.id===' + JSON.stringify(tabA.id) + ').title'), 'Source A');
  results.push('IME-safe inline tab rename and retained iframe identities survive workspace navigation; another workspace receives no references');
  assert.ok(inputs.every(input => !input.text.includes('```')), 'all new composer deliveries stay compact');
  assert.deepEqual(errors, []);
  await fs.writeFile(path.join(scratch, 'latest-e2e.json'), JSON.stringify({ base, wideShot, narrowShot, actionShots, results, inputs, dirtySnapshot: { path: snapshotPath, text: await fs.readFile(snapshotPath, 'utf8'), originalDisk: await fs.readFile(fileA, 'utf8') }, snapshotRequests: requests.map(({ id, ...r }) => r), pageErrors: errors }, null, 2));
  console.log('PASS ' + results.join('\nPASS '));
  console.log('Screenshots: ' + wideShot + ' ' + narrowShot);
} catch (e) {
  console.error('Page errors: ' + JSON.stringify(errors));
  await fs.writeFile(path.join(base, 'daemon.log'), logs.join(''));
  await fs.writeFile(path.join(base, 'fixture-inputs.json'), JSON.stringify(inputs, null, 2));
  if (page) {
    await screenshot('failure').catch(() => {});
    console.error(await ev('document.body.innerText').catch(() => 'page unavailable'));
    console.error(await ev(`JSON.stringify({ws:__loom.app.wsId,ctx:__loom.app.ui.ctx,target:__loom.term.targetTerminal(__loom.app.ui.ctx),focus:document.activeElement?.closest('.pane')?.dataset.term,active:document.activeElement?.tagName+'.'+document.activeElement?.className,status:document.querySelector('.dq-status')?.textContent,panes:__loom.term.allPanes().map(p=>({id:p.id,ws:p.ws,ctx:p.ctx,agent:p.agent,connected:document.contains(p.el),chip:p.el.querySelector('.ac-chip')?.innerText}))})`).catch(() => 'no diagnostics'));
  }
  console.error('Fixture evidence: ' + base); throw e;
} finally {
  page?.close(); await chrome?.close();
  if (daemon) { const ended = daemon.exitCode !== null || daemon.signalCode !== null ? Promise.resolve() : once(daemon, 'exit'); try { process.kill(-daemon.pid, 'SIGTERM'); } catch { /* own process exited */ } await ended; }
  for (const socket of clients) socket.destroy();
  await Promise.all([ptyFixture, vscodeHTTP, httpOrigin].filter(Boolean).map((s) => new Promise((r) => { s.close(r); s.closeAllConnections?.(); })));
}
