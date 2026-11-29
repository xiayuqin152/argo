// Real OpenVSCode + Chromium acceptance, with a fake read-only ptyd source
// and a v1.24-compatible browser host fixture. No Agent CLI is launched.
// LOOM_CHROME=/absolute/chrome node vscode-ext/loom-bridge/test/e2e-preview.mjs
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { fileURLToPath } from 'node:url';
import { safePath } from '../../../web/dev/safe-path.mjs';

const here = path.dirname(fileURLToPath(import.meta.url));
const base = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-preview-e2e-'));
const children = [], servers = [], sockets = new Set();
let cdp;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(label, fn, timeout = 45000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { const result = await fn(); if (result) return result; await sleep(150); }
  throw new Error('Timed out: ' + label);
}
async function listen(name, handler) {
  const server = net.createServer((socket) => { sockets.add(socket); socket.on('close', () => sockets.delete(socket)); handler(socket); });
  servers.push(server); server.listen(path.join(base, name)); await once(server, 'listening');
  return server;
}
function lines(socket, onLine) {
  socket.setEncoding('utf8'); let buffer = '';
  socket.on('data', (data) => { buffer += data; let end; while ((end = buffer.indexOf('\n')) >= 0) {
    const line = buffer.slice(0, end); buffer = buffer.slice(end + 1); onLine(JSON.parse(line));
  } });
}
function frame(value, kind = 'J') {
  const body = Buffer.isBuffer(value) ? value : Buffer.from(JSON.stringify(value)), header = Buffer.alloc(5);
  header[0] = kind.charCodeAt(0); header.writeUInt32BE(body.length, 1); return Buffer.concat([header, body]);
}
async function freePort() {
  const server = net.createServer(); server.listen(0, '127.0.0.1'); await once(server, 'listening');
  const port = server.address().port; await new Promise((r) => server.close(r)); return port;
}
function launch(command, args, env, log) {
  const proc = spawn(command, args, { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  children.push(proc);
  proc.stdout.on('data', (b) => log.push(b.toString())); proc.stderr.on('data', (b) => log.push(b.toString()));
  proc.on('error', (e) => log.push(e.message)); return proc;
}
async function connectCDP(port) {
  const version = await until('Chrome CDP', async () => { try { return await (await fetch(`http://127.0.0.1:${port}/json/version`)).json(); } catch { return false; } });
  const ws = new WebSocket(version.webSocketDebuggerUrl), pending = new Map(), sessions = new Set(), contexts = new Map();
  let id = 0;
  const send = (method, params = {}, sessionId) => new Promise((resolve, reject) => {
    const key = ++id, timer = setTimeout(() => { pending.delete(key); reject(new Error('CDP timeout: ' + method)); }, 45000);
    pending.set(key, { resolve, reject, timer }); ws.send(JSON.stringify({ id: key, method, params, sessionId }));
  });
  ws.onmessage = ({ data }) => {
    const m = JSON.parse(data);
    if (pending.has(m.id)) { const p = pending.get(m.id); pending.delete(m.id); clearTimeout(p.timer); m.error ? p.reject(new Error(m.error.message)) : p.resolve(m.result); }
    if (m.method === 'Target.attachedToTarget') {
      sessions.add(m.params.sessionId);
      send('Runtime.enable', {}, m.params.sessionId).catch(() => {});
      send('Target.setAutoAttach', { autoAttach: true, waitForDebuggerOnStart: false, flatten: true }, m.params.sessionId).catch(() => {});
    }
    if (m.method === 'Runtime.executionContextCreated') contexts.set(`${m.sessionId}:${m.params.context.id}`, { sessionId: m.sessionId, contextId: m.params.context.id });
    if (m.method === 'Runtime.executionContextDestroyed') contexts.delete(`${m.sessionId}:${m.params.executionContextId}`);
    if (m.method === 'Target.detachedFromTarget') { sessions.delete(m.params.sessionId); for (const [key, value] of contexts) if (value.sessionId === m.params.sessionId) contexts.delete(key); }
  };
  await once(ws, 'open');
  await send('Target.setAutoAttach', { autoAttach: true, waitForDebuggerOnStart: false, flatten: true });
  const evaluate = async (expression, sessionId, contextId) => {
    const result = await send('Runtime.evaluate', { expression, contextId, returnByValue: true, awaitPromise: true, userGesture: true }, sessionId);
    if (result.exceptionDetails) throw new Error(result.exceptionDetails.exception?.description || result.exceptionDetails.text);
    return result.result.value;
  };
  return { send, evaluate, sessions, contexts, close: () => ws.close() };
}

const ovsLog = [], chromeLog = [];
try {
  const env = { ...process.env };
  for (const k of Object.keys(env)) if (/^(https?|all)_proxy$/i.test(k)) delete env[k];
  for (const [key, name] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
    env[key] = path.join(base, name); await fs.mkdir(env[key], { recursive: true, mode: 0o700 });
  }
  const bin = path.join(base, 'bin'); await fs.mkdir(bin);
  for (const name of ['claude', 'codex', 'gemcc', 'mycc', 'dscc', 'altcc', 'extcli']) await fs.writeFile(path.join(bin, name), '#!/bin/sh\nexit 127\n', { mode: 0o700 });
  env.PATH = safePath(bin);
  const tarball = process.env.LOOM_VSCODE_TARBALL || '/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz';
  execFileSync('tar', ['-xf', tarball, '-C', base], { env });
  const install = path.join(base, 'openvscode-server-v1.109.5-linux-x64');
  const extensions = path.join(base, 'extensions'); await fs.mkdir(extensions);
  await fs.cp(path.dirname(here), path.join(extensions, 'loom.loom-bridge-0.1.0'), { recursive: true, filter: (p) => path.basename(p) !== 'test' });
  const probe = path.join(extensions, 'loom.preview-probe-1.0.0'); await fs.mkdir(probe);
  await fs.writeFile(path.join(probe, 'package.json'), JSON.stringify({ name: 'preview-probe', publisher: 'loom', version: '1.0.0', engines: { vscode: '^1.90.0' }, main: './extension.js', extensionKind: ['workspace'], activationEvents: ['onStartupFinished'], extensionDependencies: ['loom.loom-bridge'] }));
  await fs.copyFile(path.join(here, 'preview-probe.js'), path.join(probe, 'extension.js'));
  const root = path.join(base, 'repo'); await fs.mkdir(root);
  await fs.writeFile(path.join(root, 'main.go'), 'package fixture\n\nfunc Broken() {\n  missing()\n}\n');
  const markdown = '# Preview acceptance\n\n```mermaid\nflowchart LR\n A[Input] --> B[Output]\n```\n\n```mermaid\nsequenceDiagram\n Alice->>Bob: hello\n```\n\n````text\n```mermaid\nnot a diagram\n```\n````\n';
  const docPath = path.join(root, 'doc.md'); await fs.writeFile(docPath, markdown);
  env.LOOM_PTYD_SOCKET = path.join(base, 'ptyd.sock'); env.LOOM_BRIDGE_SOCKET = path.join(base, 'bridge.sock');
  env.LOOM_CONTROL_SOCKET = path.join(base, 'control.sock'); env.LOOM_TEST_SOCKET = path.join(base, 'probe.sock');
  // FT85-01: the writer's checkout holds internal/a.go, the editor root does not.
  const wt = path.join(base, 'wt'); await fs.mkdir(path.join(wt, 'internal'), { recursive: true });
  await fs.writeFile(path.join(wt, 'internal', 'a.go'), 'package a\n\nfunc A() {}\n\nfunc B() {}\n');
  const writerAsks = [], opened = new Map();
  let bridge, writerAnswered = 0;
  // FT161-02: the window's index (shape of a real loomd answer); the first
  // lookup fails and must be asked again.
  const symbolAsks = [];
  const def = (name, file, line, container = '') => ({ name, kind: 'function', path: path.join(root, file), line, column: 6, container, root, lang: 'go', score: 900 });
  const symbolTable = { Broken: [def('Broken', 'main.go', 3), def('Broken2', 'main.go', 9)], Many: [1, 2, 3, 4].map((i) => def('Many', `m${i}.go`, i)) };
  await listen('bridge.sock', (socket) => lines(socket, (request) => {
    if (request.type === 'hello') bridge = socket;
    if (request.id === undefined) return;
    if (request.type === undefined && opened.has(request.id)) { opened.get(request.id)(request); return; } // answer to loomd's open
    let result = [];
    if (request.type === 'symbols') {
      symbolAsks.push(request.q);
      if (symbolAsks.length === 1) { socket.write(JSON.stringify({ id: request.id, error: 'index busy' }) + '\n'); return; }
      result = symbolTable[request.q] || [];
    }
    if (request.type === 'review' && request.path.startsWith('/api/files/writer?')) {
      writerAsks.push(new URL(request.path, 'http://x').searchParams.get('path'));
      // A slow answer: Loom's own open must still wait for it (no relink flash).
      setTimeout(() => { writerAnswered = Date.now(); socket.write(JSON.stringify({ id: request.id, result: { run: 'run-e2e', cwd: wt } }) + '\n'); }, 150);
      return;
    }
    socket.write(JSON.stringify({ id: request.id, result }) + '\n');
  }));
  const attaches = new Set(); let seq = 1, offset = 0;
  function output(socket, text, command = 'go test ./...', exit = 1) {
    const bytes = Buffer.from(text), start = offset; offset += bytes.length;
    socket.write(frame({ type: 'block', block: { seq: seq++, state: 'done', start, end: offset, cwd: root, command, exit } }));
    socket.write(frame(bytes, 'D'));
  }
  await listen('ptyd.sock', (socket) => {
    let buffer = Buffer.alloc(0);
    socket.on('data', (data) => { buffer = Buffer.concat([buffer, data]); while (buffer.length >= 5 && buffer.length >= buffer.readUInt32BE(1) + 5) {
      const n = buffer.readUInt32BE(1), r = JSON.parse(buffer.subarray(5, n + 5)); buffer = buffer.subarray(n + 5);
      if (r.op === 'hello') socket.write(frame({ ok: true, version: 1 }));
      else if (r.op === 'subscribe') socket.write(frame({ ok: true }));
      else if (r.op === 'list') socket.write(frame({ ok: true, terminals: [{ id: 'term', cwd: root }] }));
      else if (r.op === 'attach') { attaches.add(socket); socket.on('close', () => attaches.delete(socket)); socket.write(frame({ ok: true })); socket.write(frame({ type: 'snapshot', offset: 0, blocks: [] }));
        output(socket, 'main.go:4:3: undefined: missing\nmain.go:3:1: warning: fixture warning\n../private.go:1:1: error: outside root\n');
      } else throw new Error('Writable ptyd request: ' + r.op);
    } });
  });
  let probeSocket, nextProbeID = 0; const probeRequests = new Map();
  await listen('probe.sock', (socket) => { probeSocket = socket; lines(socket, (r) => { const p = probeRequests.get(r.id); if (p) { probeRequests.delete(r.id); clearTimeout(p.timer); r.error ? p.reject(new Error(r.error)) : p.resolve(r.result); } }); });
  const ask = (op, body = {}) => new Promise((resolve, reject) => { const id = ++nextProbeID;
    const timer = setTimeout(() => { probeRequests.delete(id); reject(new Error('Probe timeout: ' + op)); }, 60000);
    probeRequests.set(id, { resolve, reject, timer }); probeSocket.write(JSON.stringify({ id, op, ...body }) + '\n'); });
  const port = await freePort(), chromePort = await freePort();
  launch(path.join(install, 'node'), [path.join(install, 'out/server-main.js'), '--host', '127.0.0.1', '--port', String(port), '--without-connection-token', '--server-data-dir', path.join(base, 'server'), '--user-data-dir', path.join(base, 'user'), '--extensions-dir', extensions, '--accept-server-license-terms', '--telemetry-level', 'off', '--disable-workspace-trust'], env, ovsLog);
  await until('OpenVSCode HTTP', async () => { try { return (await fetch(`http://127.0.0.1:${port}/`)).ok; } catch { return false; } });
  const chrome = process.env.LOOM_CHROME;
  assert.ok(chrome && path.isAbsolute(chrome), 'Set LOOM_CHROME to an existing Chromium binary');
  launch(chrome, ['--headless=new', '--no-sandbox', '--no-proxy-server', '--disable-gpu', '--disable-site-isolation-trials', '--no-first-run', `--remote-debugging-port=${chromePort}`, `--user-data-dir=${path.join(base, 'chrome')}`, '--window-size=1500,1000', 'about:blank'], env, chromeLog);
  cdp = await connectCDP(chromePort);
  const targets = await cdp.send('Target.getTargets');
  const targetId = targets.targetInfos.find((t) => t.type === 'page').targetId;
  const attached = await cdp.send('Target.attachToTarget', { targetId, flatten: true }), session = attached.sessionId;
  await cdp.send('Page.enable', {}, session);
  await cdp.send('Page.navigate', { url: `http://127.0.0.1:${port}/?folder=${encodeURIComponent(root)}` }, session);
  await until('test extension host probe', () => probeSocket);
  const diagnostics = await until('native getDiagnostics()', async () => { const d = await ask('diagnostics'); return d.filter((x) => x.source === 'Loom').length === 2 && d; });
  assert.equal(diagnostics.find((d) => d.message === 'undefined: missing').line, 3);
  assert.equal(diagnostics.find((d) => d.message === 'undefined: missing').column, 2);
  assert.ok(diagnostics.every((d) => d.path === path.join(root, 'main.go')));
  await ask('command', { command: 'workbench.actions.view.problems' });
  await until('Problems panel renders real markers', () => cdp.evaluate(`!!document.querySelector('.markers-panel') && document.querySelector('.markers-panel').textContent.includes('undefined: missing')`, session));
  const point = await cdp.evaluate(`(() => { const row = [...document.querySelectorAll('.markers-panel .monaco-list-row')].find(x => x.textContent.includes('undefined: missing')); const el=row.querySelector('.marker-message') || row; const r=el.getBoundingClientRect(); return {x:r.x+Math.min(r.width/2,100),y:r.y+r.height/2}; })()`, session);
  for (const clickCount of [1, 2]) for (const type of ['mousePressed', 'mouseReleased']) await cdp.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount }, session);
  await sleep(1000);
  console.log('Navigation position:', await ask('position'));
  await until('Problems opens source at exact line and column', async () => { const p = await ask('position'); return p?.line === 3 && p?.column === 2; });
  console.log('PASS Problems panel + native getDiagnostics + source navigation');

  await ask('preview', { path: docPath });
  async function previewState() {
    for (const context of cdp.contexts.values()) {
      try {
        const result = await cdp.evaluate(`(() => { const banner=document.querySelector('.loom-mermaid-count'); if(!banner)return null; return {banner:banner.textContent,svg:document.querySelectorAll('pre.loom-mermaid svg').length,errors:document.querySelectorAll('.loom-mermaid-error').length,visible:[...document.querySelectorAll('pre.loom-mermaid svg')].every(s=>s.getBoundingClientRect().height>10)}; })()`, context.sessionId, context.contextId);
        if (result) return result;
      } catch { /* destroyed preview frame during content replacement */ }
    }
    return null;
  }
  const preview = await until('two real Mermaid SVG diagrams', async () => { const s = await previewState(); return s?.svg === 2 && s.visible && s; });
  assert.match(preview.banner, /2 个 mermaid 块，发布到飞书后应有 2 个画板/);
  await ask('update', { path: docPath, content: '# Updated\n\n```mermaid\nflowchart LR\n A --> C\n```\n' });
  await until('preview edits update SVG and count', async () => { const s = await previewState(); return s?.svg === 1 && s.banner.startsWith('1 个'); });
  await ask('update', { path: docPath, content: '# Invalid\n\n```mermaid\nthis is invalid mermaid\n```\n' });
  await until('invalid Mermaid shows an explicit error', async () => (await previewState())?.errors === 1);
  await ask('update', { path: docPath, content: markdown });
  await until('preview recovers after an edit', async () => (await previewState())?.svg === 2);
  console.log('PASS native Markdown preview, count, live edits and parse error recovery');

  const reportText = '# Report\n\n- `internal/a.go:5-6` writer checkout\n- `main.go:4` editor root\n- `missing.go:1` and see main.go:3 stay text\n- [`main.go`](main.go) keeps its own link\n';
  async function linkState(title) {
    for (const context of cdp.contexts.values()) {
      try {
        const result = await cdp.evaluate(`(() => { if (document.querySelector('h1')?.textContent !== ${JSON.stringify(title)}) return null; return [...document.querySelectorAll('a.loom-path')].map(a => ({ text: a.textContent, href: a.getAttribute('href'), path: a.dataset.loomPath, line: a.dataset.loomLine, title: a.title, nested: !!a.parentElement.closest('a') })); })()`, context.sessionId, context.contextId);
        if (result) return { result, context };
      } catch { /* destroyed preview frame */ }
    }
    return null;
  }
  const want = [['internal/a.go:5-6', path.join(wt, 'internal', 'a.go'), '5', false], ['main.go:4', path.join(root, 'main.go'), '4', false]];
  // Loom's own open (markdown: true): the first render already knows the writer.
  const reportPath = path.join(root, 'report.md');
  await fs.writeFile(reportPath, reportText.replace('# Report', '# Opened'));
  await until('bridge connected', () => bridge);
  const answer = new Promise((resolve) => opened.set(9001, resolve));
  writerAnswered = 0;
  bridge.write(JSON.stringify({ id: 9001, type: 'open', path: reportPath, markdown: true }) + '\n');
  assert.equal((await answer).error, undefined);
  assert.ok(writerAnswered, 'the open waited for the writer answer');
  const links = await until('report path links on Loom open', async () => { const s = await linkState('Opened'); return s?.result.length === 2 && s; });
  assert.deepEqual(links.result.map((l) => [l.text, l.path, l.line, l.nested]), want);
  assert.match(links.result[0].title, /按 run-e2e 的检出解析/);
  assert.ok(writerAsks.includes(reportPath), 'writer asked for the previewed document');
  await cdp.evaluate(`document.querySelector('a.loom-path').click()`, links.context.sessionId, links.context.contextId);
  await until('click opens the writer checkout file at the start line', async () => { const p = await ask('position'); return p?.path === path.join(wt, 'internal', 'a.go') && p.line === 4; });
  // A preview opened by hand renders before the answer lands, then refreshes.
  const manualPath = path.join(root, 'manual.md');
  await fs.writeFile(manualPath, reportText.replace('# Report', '# Manual'));
  await ask('preview', { path: manualPath });
  const late = await until('report path links after the late writer answer', async () => { const s = await linkState('Manual'); return s?.result.length === 2 && s; });
  assert.deepEqual(late.result.map((l) => [l.text, l.path, l.line, l.nested]), want);
  // FT133-02 / FT161-02: a sibling document name and code symbols link; a
  // failed index lookup is asked again and the preview refreshes.
  await fs.mkdir(path.join(root, 'plans')); await fs.writeFile(path.join(root, 'plans', 'lead.md'), '# Lead\n');
  const symPath = path.join(root, 'plans', 'symbols.md');
  await fs.writeFile(symPath, '# Symbols\n\n见 `lead.md`；根因在 `Broken`，`Many` 太多，`Gone` 没有。\n');
  await ask('preview', { path: symPath });
  const sym = await until('symbol links after the retried lookup', async () => { const s = await linkState('Symbols'); return symbolAsks.length >= 6 && s?.result.length === 2 && s; }, 30000);
  assert.deepEqual(sym.result.map((l) => [l.text, l.path, l.line]), [['lead.md', path.join(root, 'plans', 'lead.md'), '0'], ['Broken', path.join(root, 'main.go'), '3']]);
  assert.match(sym.result[1].title, /^function Broken\n打开 /);
  assert.deepEqual([...new Set(symbolAsks)].sort(), ['Broken', 'Gone', 'Many'], 'bare names asked, file names not');
  assert.ok(await cdp.evaluate(`document.querySelector('.loom-symbol-many')?.title === '4 处同名，按 ⌘T 查'`, sym.context.sessionId, sym.context.contextId));
  await cdp.evaluate(`document.querySelectorAll('a.loom-path')[1].click()`, sym.context.sessionId, sym.context.contextId);
  await until('symbol click opens the definition line', async () => { const p = await ask('position'); return p?.path === path.join(root, 'main.go') && p.line === 2; });
  console.log('PASS FT133-02/FT161-02 sibling document link, symbol links after a failed lookup, click to definition');
  // FT133-01: a report based on an older commit marks the links whose file
  // changed since, and its link menu opens that version read only at the line.
  const rv = path.join(base, 'rv'); await fs.mkdir(rv);
  const rvGit = (...a) => execFileSync('git', ['-c', 'user.name=f', '-c', 'user.email=f@x', ...a], { cwd: rv, env, encoding: 'utf8' }).trim();
  rvGit('init', '-q', '-b', 'main');
  await fs.writeFile(path.join(rv, 'lib.go'), 'package rv\n\nfunc Old() {}\n');
  await fs.writeFile(path.join(rv, 'same.go'), 'package rv\n\nfunc Same() {}\n');
  rvGit('add', '-A'); rvGit('commit', '-q', '-m', 'base');
  const based = rvGit('rev-parse', 'HEAD');
  await fs.writeFile(path.join(rv, 'lib.go'), 'package rv\n\n// moved down\nfunc New() {}\n');
  rvGit('commit', '-q', '-am', 'later');
  const later = rvGit('rev-parse', 'HEAD');
  const basedPath = path.join(root, 'based.md');
  // BG194-01: the line numbers are the reviewed branch's; the integration base after 基于 is not the version.
  await fs.writeFile(basedPath, `# Based\n\n审 fix/rv ${based.slice(0, 8)} · 基于 next ${later.slice(0, 8)}\n\n- \`${path.join(rv, 'lib.go')}:3\` moved\n- \`${path.join(rv, 'same.go')}:3\` same\n- \`main.go:4\` no checkout\n`);
  const basedOpen = new Promise((resolve) => opened.set(9002, resolve));
  bridge.write(JSON.stringify({ id: 9002, type: 'open', path: basedPath, markdown: true }) + '\n');
  assert.equal((await basedOpen).error, undefined);
  const marks = await until('drift marks on Loom open', async () => {
    for (const context of cdp.contexts.values()) {
      try {
        const r = await cdp.evaluate(`(() => { if (document.querySelector('h1')?.textContent !== 'Based') return null; return [...document.querySelectorAll('a.loom-path')].map(a => ({ text: a.querySelector('code').textContent, mark: !!a.querySelector('.loom-drift'), title: a.title, ctx: a.dataset.vscodeContext && JSON.parse(a.dataset.vscodeContext) })); })()`, context.sessionId, context.contextId);
        if (r?.length === 3 && r.every((l) => l.ctx)) return { r, context }; // git may land after the first render under load
      } catch { /* destroyed preview frame */ }
    }
    return null;
  });
  assert.deepEqual(marks.r.map((l) => [l.mark, l.ctx?.loomRevOk]), [[true, true], [false, true], [false, false]]);
  assert.equal(marks.r[0].title.split('\n')[0], `报告的行号基于 ${based.slice(0, 8)}（fix/rv），这个检出在 ${later.slice(0, 8)}，行号可能已变`);
  assert.match(marks.r[2].title, /不在 Git 检出里/);
  // The link's context menu (VS Code's webview/context) has the entry; it opens git show <base>:lib.go at line 3.
  const menuAt = async (index, h1 = 'Based') => {
    const { context } = await until('based preview', async () => { for (const c of cdp.contexts.values()) { try { if (await cdp.evaluate(`document.querySelector('h1')?.textContent === ${JSON.stringify(h1)} && !!document.querySelectorAll('a.loom-path')[${index}]?.dataset.vscodeContext`, c.sessionId, c.contextId)) return { context: c }; } catch { /* gone */ } } return null; });
    await cdp.evaluate(`(() => { const a = document.querySelectorAll('a.loom-path')[${index}], r = a.getBoundingClientRect(); a.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: r.x + 4, clientY: r.y + 4, button: 2 })); })()`, context.sessionId, context.contextId);
    return until(`webview context menu ${h1} #${index}`, () => cdp.evaluate(`(() => { const items = [...document.querySelectorAll('.context-view .monaco-menu .action-item')]; const it = items.find(x => x.textContent.includes('按报告的版本只读打开')); return it ? { disabled: it.classList.contains('disabled') } : null; })()`, session));
  };
  const escapeMenu = () => cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 }, session);
  assert.equal((await menuAt(2)).disabled, true, 'no checkout: the entry is greyed out');
  await escapeMenu();
  assert.equal((await menuAt(0)).disabled, false);
  // The menu takes the keyboard: up wraps to the last entry (ours), Enter runs it.
  const key = (k, code) => cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', key: k, code, windowsVirtualKeyCode: code === 'Enter' ? 13 : 38 }, session).then(() => cdp.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: code === 'Enter' ? 13 : 38 }, session));
  await key('ArrowUp', 'ArrowUp');
  await until('our entry focused', () => cdp.evaluate(`!!document.querySelector('.context-view .monaco-menu .action-item.focused')?.textContent.includes('按报告的版本只读打开')`, session));
  await key('Enter', 'Enter');
  const rev = await until('report version opened read only at its line', async () => { const p = await ask('position'); return p?.scheme === 'loom-rev' && p; });
  assert.deepEqual([rev.path, rev.line, rev.text], [`/${based.slice(0, 8)}/lib.go`, 2, 'func Old() {}']);
  // A report on two branches: the entry asks which version to open.
  const twoPath = path.join(root, 'two.md');
  await fs.writeFile(twoPath, `# Two\n\n审 fix/a ${based.slice(0, 8)}、fix/b ${later.slice(0, 8)}（两个分支）\n\n- \`${path.join(rv, 'lib.go')}:3\` either\n`);
  await ask('preview', { path: twoPath });
  assert.equal((await menuAt(0, 'Two')).disabled, false);
  await key('ArrowUp', 'ArrowUp');
  await until('our entry focused (two versions)', () => cdp.evaluate(`!!document.querySelector('.context-view .monaco-menu .action-item.focused')?.textContent.includes('按报告的版本只读打开')`, session));
  await key('Enter', 'Enter');
  const picks = await until('version picker', () => cdp.evaluate(`(() => { const rows = [...document.querySelectorAll('.quick-input-widget .quick-input-list .monaco-list-row')].map(r => r.textContent); return rows.length === 2 && rows; })()`, session));
  assert.deepEqual(picks.map((x) => x.split(' ')[1]), ['fix/a', 'fix/b']);
  await key('Enter', 'Enter');
  await until('the picked version opened', async () => { const p = await ask('position'); return p?.scheme === 'loom-rev' && p.text === 'func Old() {}' && p.line === 2; });
  // The checkout goes away between the render (entry enabled) and the click:
  // the command checks again and says why, nothing opens.
  await fs.rm(path.join(rv, '.git'), { recursive: true, force: true });
  await ask('preview', { path: basedPath });
  assert.equal((await menuAt(0)).disabled, false, 'the rendered entry is still enabled');
  await key('ArrowUp', 'ArrowUp');
  await until('our entry focused again', () => cdp.evaluate(`!!document.querySelector('.context-view .monaco-menu .action-item.focused')?.textContent.includes('按报告的版本只读打开')`, session));
  await key('Enter', 'Enter');
  await until('the failure is reported', () => cdp.evaluate(`[...document.querySelectorAll('.notification-list-item-message')].some(x => x.textContent.includes('按报告的版本打开失败：这个文件不在 Git 检出里'))`, session));
  console.log('PASS FT133-01/BG194 report version: reviewed-branch marks (not the 基于 base), greyed entry without a checkout, version picker, read-only version at the line');
  console.log('PASS FT85-01 report preview path links: writer checkout, editor root, click to line');

  const tabs = new Map(), browserOps = [];
  await listen('control.sock', (socket) => lines(socket, async (request) => {
    const p = request.params; browserOps.push(p.op);
    try {
      assert.equal(request.method, 'browser'); let result = {};
      if (p.op === 'open') {
        const target = await cdp.send('Target.createTarget', { url: p.args.url });
        const { sessionId } = await cdp.send('Target.attachToTarget', { targetId: target.targetId, flatten: true });
        tabs.set('t9', { ...target, sessionId }); result = { tab: { id: 't9' } };
      } else if (p.op === 'wait') {
        await until('PDF page load', () => cdp.evaluate(`document.readyState === 'complete' && !!globalThis.loomMarkdownReady`, tabs.get(p.tab).sessionId));
      } else if (p.op === 'eval') {
        result = { value: await cdp.evaluate(p.args.script, tabs.get(p.tab).sessionId) };
      } else if (p.op === 'pdf') {
        const response = await cdp.send('Page.printToPDF', { printBackground: true, paperWidth: 8.27, paperHeight: 11.69 }, tabs.get(p.tab).sessionId);
        result = { pdf: response.data };
      } else if (p.op === 'close') { await cdp.send('Target.closeTarget', { targetId: tabs.get(p.tab).targetId }); tabs.delete(p.tab); }
      else throw new Error('Unexpected browser operation: ' + p.op);
      socket.end(JSON.stringify({ id: request.id, result }) + '\n');
    } catch (error) { socket.end(JSON.stringify({ id: request.id, error: error.message }) + '\n'); }
  }));
  const pdf = await ask('pdf', { path: docPath });
  assert.equal(pdf.header, '%PDF-'); assert.ok(pdf.bytes > 2000);
  assert.deepEqual(browserOps, ['open', 'wait', 'eval', 'pdf', 'close']);
  assert.equal(tabs.size, 0);
  console.log(`PASS PDF through v1.24 host fixture: ${pdf.bytes} bytes, rendered Mermaid, tab cleanup`);
  for (const socket of attaches) output(socket, 'ok\tfixture\n', 'go test ./...', 0);
  await until('successful rerun clears diagnostics', async () => !(await ask('diagnostics')).some((d) => d.source === 'Loom'));
  console.log('PASS successful command clears old Problems');
} catch (error) {
  console.error('OpenVSCode tail:', ovsLog.join('').slice(-10000));
  console.error('Chrome tail:', chromeLog.join('').slice(-2000));
  throw error;
} finally {
  cdp?.close();
  for (const child of children) { try { process.kill(-child.pid, 'SIGKILL'); } catch { /* already exited */ } }
  await Promise.all(children.map((p) => p.exitCode !== null || p.signalCode !== null ? undefined : once(p, 'exit').catch(() => {})));
  for (const socket of sockets) socket.destroy();
  await Promise.all(servers.map((s) => new Promise((r) => s.close(r))));
  await fs.rm(base, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
}
