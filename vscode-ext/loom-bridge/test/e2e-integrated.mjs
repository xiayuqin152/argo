// Focused acceptance against a real loomd: terminal blocks, workspace
// diagnostics/navigation and Markdown PDF export through the local browser
// host protocol (internal/browser/PROTOCOL.md v2: hello/ready/grant/commands).
// LOOM_DIAG_LOOMD=/tmp/isolated/loomd LOOM_CHROME=/absolute/chrome node test/e2e-integrated.mjs
// LOOM_VSCODE_TARBALL defaults to /tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz.
// The supplied binary is run only with private HOME/XDG paths and random loopback ports.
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
const base = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-diag-real-'));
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

const logs = [], tabs = new Map(), browserOps = [], exportURLs = [];
let api, terminal, ptydPID, host, heartbeat;
try {
  const binary = process.env.LOOM_DIAG_LOOMD, chrome = process.env.LOOM_CHROME;
  assert.ok(binary && path.isAbsolute(binary), 'Set LOOM_DIAG_LOOMD to an isolated integration binary');
  assert.ok(chrome && path.isAbsolute(chrome), 'Set LOOM_CHROME to Chromium');
  const env = { ...process.env, SHELL: '/bin/bash', GOTOOLCHAIN: 'local', GOFLAGS: '-mod=mod', GOPROXY: 'off' };
  for (const k of Object.keys(env)) if (/^(https?|all)_proxy$/i.test(k)) delete env[k];
  for (const [key, name] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
    env[key] = path.join(base, name); await fs.mkdir(env[key], { recursive: true, mode: 0o700 });
  }
  const fakebin = path.join(base, 'fakebin'); await fs.mkdir(fakebin);
  for (const name of 'claude codex gemcc mycc dscc altcc dcc traexcc trae-claude codex-alt traecodex trae-codex agy gemini traex coco extcli env-test-cli chat-cli gh'.split(' ')) {
    await fs.writeFile(path.join(fakebin, name), '#!/bin/sh\nexit 127\n', { mode: 0o700 });
  }
  env.PATH = safePath(fakebin);
  const config = path.join(env.XDG_CONFIG_HOME, 'loom'); await fs.mkdir(config);
  await fs.writeFile(path.join(config, 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }));
  const daemonPort = await freePort(), daemonURL = `http://127.0.0.1:${daemonPort}`;
  launch(binary, ['serve', '--port', String(daemonPort)], env, logs);
  const token = await until('private loomd token', async () => { try { return (await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); } catch { return false; } });
  api = async (url, method = 'GET', body) => {
    const response = await fetch(daemonURL + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const result = await response.json(); assert.ok(response.ok, JSON.stringify(result)); return result;
  };
  await until('loomd health', async () => { try { return await api('/api/health'); } catch { return false; } });
  const root = path.join(env.HOME, 'proj'); await fs.mkdir(root);
  const scope = (await api('/api/projects', 'POST', { name: 'diagnostics acceptance', path: root })).workspace;
  const vscodeWindow = await api(`/api/vscode/url?ws=${scope.id}&context=${encodeURIComponent('root:' + root)}&roots=${encodeURIComponent(root)}`);
  env.LOOM_PTYD_SOCKET = path.join(env.XDG_STATE_HOME, 'loom/ptyd-v1.sock');
  env.LOOM_BRIDGE_SOCKET = path.join(env.XDG_STATE_HOME, 'loom/vscode/bridge.sock');
  env.LOOM_CONTROL_SOCKET = path.join(env.XDG_STATE_HOME, 'loom/control.sock');
  env.LOOM_TEST_SOCKET = path.join(base, 'probe.sock');
  await fs.writeFile(path.join(root, 'go.mod'), 'module fixture\n\ngo 1.24\n');
  await fs.writeFile(path.join(root, 'main.go'), 'package fixture\n\nfunc Broken() {\n  missing()\n}\n');
  await fs.writeFile(path.join(env.HOME, 'private.go'), 'private fixture\n');
  await fs.symlink(env.HOME, path.join(root, 'escape'));
  const docDir = path.join(root, 'docs/guide 中文'); await fs.mkdir(docDir, { recursive: true });
  const imageDir = path.join(root, 'docs/img'); await fs.mkdir(imageDir);
  const image = '<svg xmlns="http://www.w3.org/2000/svg" width="80" height="40"><rect width="80" height="40" fill="red"/></svg>';
  await fs.writeFile(path.join(imageDir, 'up.svg'), image); await fs.writeFile(path.join(docDir, 'here.svg'), image);
  const docPath = path.join(docDir, 'design.md');
  const markdown = '# PDF acceptance\n\n```mermaid\nflowchart LR\n A[Input] --> B[Output]\n```\n\n![parent](../img/up.svg)\n\n![local](here.svg)\n';
  await fs.writeFile(docPath, markdown);
  const tarball = process.env.LOOM_VSCODE_TARBALL || '/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz';
  execFileSync('tar', ['-xf', tarball, '-C', base], { env });
  const install = path.join(base, 'openvscode-server-v1.109.5-linux-x64'), extensions = path.join(base, 'extensions'); await fs.mkdir(extensions);
  await fs.cp(path.dirname(here), path.join(extensions, 'loom.loom-bridge-0.1.0'), { recursive: true, filter: (p) => path.basename(p) !== 'test' });
  const probe = path.join(extensions, 'loom.preview-probe-1.0.0'); await fs.mkdir(probe);
  await fs.writeFile(path.join(probe, 'package.json'), JSON.stringify({ name: 'preview-probe', publisher: 'loom', version: '1.0.0', engines: { vscode: '^1.90.0' }, main: './extension.js', extensionKind: ['workspace'], activationEvents: ['onStartupFinished'], extensionDependencies: ['loom.loom-bridge'] }));
  await fs.copyFile(path.join(here, 'preview-probe.js'), path.join(probe, 'extension.js'));
  let probeSocket, nextID = 0; const requests = new Map();
  await listen('probe.sock', (socket) => { probeSocket = socket; lines(socket, (r) => {
    const p = requests.get(r.id); if (!p) return; requests.delete(r.id); clearTimeout(p.timer);
    r.error ? p.reject(new Error(r.error)) : p.resolve(r.result);
  }); });
  const ask = (op, body = {}) => new Promise((resolve, reject) => {
    const id = ++nextID, timer = setTimeout(() => { requests.delete(id); reject(new Error('probe timeout: ' + op)); }, 120000);
    requests.set(id, { resolve, reject, timer }); probeSocket.write(JSON.stringify({ id, op, ...body }) + '\n');
  });
  const port = await freePort(), chromePort = await freePort();
  launch(path.join(install, 'node'), [path.join(install, 'out/server-main.js'), '--host', '127.0.0.1', '--port', String(port), '--without-connection-token', '--server-data-dir', path.join(base, 'server'), '--user-data-dir', path.join(base, 'user'), '--extensions-dir', extensions, '--accept-server-license-terms', '--telemetry-level', 'off', '--disable-workspace-trust'], env, logs);
  await until('OpenVSCode', async () => { try { return (await fetch(`http://127.0.0.1:${port}/`)).ok; } catch { return false; } });
  launch(chrome, ['--headless=new', '--no-sandbox', '--no-proxy-server', '--disable-gpu', '--disable-site-isolation-trials', '--no-first-run', `--remote-debugging-port=${chromePort}`, `--user-data-dir=${path.join(base, 'chrome')}`, '--window-size=1500,1000', 'about:blank'], env, logs);
  cdp = await connectCDP(chromePort);
  const { targetInfos } = await cdp.send('Target.getTargets');
  const { sessionId: session } = await cdp.send('Target.attachToTarget', { targetId: targetInfos.find((t) => t.type === 'page').targetId, flatten: true });
  await cdp.send('Page.navigate', { url: `http://127.0.0.1:${port}/?workspace=${encodeURIComponent(vscodeWindow.scope)}` }, session);
  await until('extension host probe', () => probeSocket);

  // A real new bash terminal: the raw ptyd snapshot omits offset=0. Its
  // HTTP representation adds 0, which is why a mocked HTTP stream missed it.
  terminal = await api('/api/terminals', 'POST', { ws: scope.id, cwd: root, cols: 100, rows: 30 });
  const done = [], peer = net.createConnection(env.LOOM_PTYD_SOCKET); sockets.add(peer);
  let buffer = Buffer.alloc(0), stage = 0, snapshot;
  peer.on('connect', () => peer.write(frame({ op: 'hello', version: 1 })));
  peer.on('data', (data) => { buffer = Buffer.concat([buffer, data]); while (buffer.length >= 5 && buffer.length >= buffer.readUInt32BE(1) + 5) {
    const n = buffer.readUInt32BE(1), kind = buffer[0], payload = buffer.subarray(5, n + 5); buffer = buffer.subarray(n + 5);
    if (kind !== 74) continue;
    const r = JSON.parse(payload);
    if (stage++ === 0) { ptydPID = r.pid; peer.write(frame({ op: 'attach', id: terminal.id })); }
    if (r.type === 'snapshot') snapshot = r;
    if (r.type === 'block' && r.block.state === 'done') done.push(r.block);
  } });
  await until('raw ptyd snapshot', () => snapshot);
  assert.equal(Object.hasOwn(snapshot, 'offset'), false, 'fresh ptyd snapshot must exercise omitempty');
  const run = async (command) => {
    const count = done.length;
    await api(`/api/terminals/${terminal.id}/input`, 'POST', { data: command + '\n' });
    const block = await until(command, () => done[count], 120000);
    assert.equal(block.command, command); return block;
  };
  const build = await run("go build ./... 2>&1 | tee build.log; printf 'main.go:3:1: warning: fixture warning\\n../private.go:1:1: error: outside root\\nescape/private.go:1:1: error: symlink escape\\n'");
  assert.equal(build.exit, 0);
  const diagnostics = await until('build diagnostics', async () => { const d = (await ask('diagnostics')).filter((x) => x.source === 'Loom'); return d.length === 2 && d; });
  assert.ok(diagnostics.every((d) => d.path === path.join(root, 'main.go')));
  assert.ok(diagnostics.some((d) => d.message === 'undefined: missing' && d.line === 3 && d.column === 2));
  await ask('command', { command: 'workbench.actions.view.problems' });
  await until('Problems shows compiler error', () => cdp.evaluate(`!!document.querySelector('.markers-panel') && document.querySelector('.markers-panel').textContent.includes('undefined: missing')`, session));
  const point = await cdp.evaluate(`(() => { const row=[...document.querySelectorAll('.markers-panel .monaco-list-row')].find(e=>e.textContent.includes('undefined: missing')); const r=(row.querySelector('.marker-message')||row).getBoundingClientRect(); return {x:r.x+Math.min(100,r.width/2),y:r.y+r.height/2}; })()`, session);
  for (const clickCount of [1, 2]) for (const type of ['mousePressed', 'mouseReleased']) await cdp.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount }, session);
  await until('source navigation', async () => { const p = await ask('position'); return p?.line === 3 && p.column === 2; });
  console.log('PASS real ptyd omitted offset, zero-exit compile pipeline, Problems/getDiagnostics, source navigation and workspace boundaries');
  assert.equal((await run('go vet ./...')).exit, 1);
  await until('go vet prefix resolves to real source', async () => (await ask('diagnostics')).some((d) => d.source === 'Loom' && d.path === path.join(root, 'main.go') && d.message.includes('undefined: missing')));
  await fs.writeFile(path.join(root, 'main.go'), 'package fixture\nfunc Broken() {}\n');
  const testPath = path.join(root, 'main_test.go');
  await fs.writeFile(testPath, 'package fixture\nimport "testing"\nfunc TestFixture(t *testing.T) { t.Fatal("fixture test failure") }\n');
  assert.equal((await run('go test ./...')).exit, 1);
  await until('test failure enters native diagnostics', async () => (await ask('diagnostics')).some((d) => d.source === 'Loom' && d.path === testPath && d.message.includes('fixture test failure')));
  await fs.writeFile(testPath, 'package fixture\nimport "testing"\nfunc TestFixture(t *testing.T) {}\n');
  assert.equal((await run('go test ./...')).exit, 0);
  await until('successful check clears old diagnostics', async () => !(await ask('diagnostics')).some((d) => d.source === 'Loom'));
  console.log('PASS real go vet/test failure diagnostics and successful rerun cleanup');

  await ask('preview', { path: docPath });
  const previewState = async () => {
    for (const c of cdp.contexts.values()) try {
      const result = await cdp.evaluate(`(() => { const hint=document.querySelector('.loom-mermaid-count'); if(!hint)return null; return {hint:hint.textContent,svg:document.querySelectorAll('pre.loom-mermaid svg').length,errors:document.querySelectorAll('.loom-mermaid-error').length,images:[...document.images].filter(i=>i.naturalWidth>0).length}; })()`, c.sessionId, c.contextId);
      if (result) return result;
    } catch { /* preview frame replaced */ }
  };
  await until('native preview renders Mermaid and relative images', async () => { const p = await previewState(); return p?.svg === 1 && p.images === 2 && p.hint.startsWith('1 个'); });
  // Only the Mac renderer is replaced. This fake host speaks the current
  // internal/browser/PROTOCOL.md v2: server hello carries the epoch/revision,
  // the host answers ready then grant, and every command (open/wait/eval/pdf/
  // close) is executed through the CDP page session and answered with a
  // typed reply carrying the same id/epoch. The extension itself uses the
  // real loomd control socket, broker validation and authenticated WS.
  const GRANT = 'g_e2e_integrated';
  let hostEpoch = '';
  const sendHost = (message) => host.send(JSON.stringify({ ...message, epoch: hostEpoch }));
  host = new WebSocket(daemonURL.replace('http:', 'ws:') + '/api/browser/host', { headers: { Authorization: `Bearer ${token}`, Origin: daemonURL } });
  host.onmessage = async ({ data }) => {
    const r = JSON.parse(data);
    if (r.type === 'hello') {
      hostEpoch = r.epoch;
      sendHost({ type: 'ready', protocol: 1, revision: r.revision });
      sendHost({ type: 'grant', token: GRANT, workspace: scope.id });
      heartbeat = setInterval(() => sendHost({ type: 'heartbeat', token: GRANT, workspace: scope.id }), 5000);
      return;
    }
    if (r.type !== 'command') return; // catalog/grantState/heartbeatAck/replaced
    browserOps.push(r.op);
    const reply = (body) => host.send(JSON.stringify({ type: 'reply', id: r.id, epoch: r.epoch, ...body }));
    try {
      let result;
      if (r.op === 'open') {
        const target = await cdp.send('Target.createTarget', { url: r.args.url });
        const attached = await cdp.send('Target.attachToTarget', { targetId: target.targetId, flatten: true });
        tabs.set(r.tab, { ...target, ...attached, id: r.tab, url: r.args.url }); exportURLs.push(r.args.url);
        // open is preallocated: the reply's tabState is the authoritative
        // initial page state the broker commits.
        result = { tabState: { url: r.args.url, title: '', loading: false, canGoBack: false, canGoForward: false, takeover: false, seq: 1 } };
      } else if (r.op === 'wait') {
        await until('PDF page load', () => cdp.evaluate(`document.readyState === 'complete' && !!globalThis.loomMarkdownReady`, tabs.get(r.tab).sessionId));
        result = { loaded: true };
      } else if (r.op === 'eval') result = { value: await cdp.evaluate(r.args.script, tabs.get(r.tab).sessionId) };
      else if (r.op === 'pdf') {
        const rendered = await cdp.evaluate(`({svg:document.querySelectorAll('pre.loom-mermaid svg').length,images:[...document.images].filter(i=>i.naturalWidth>0).length,hidden:getComputedStyle(document.querySelector('.loom-mermaid-count')).display==='none'})`, tabs.get(r.tab).sessionId);
        assert.deepEqual(rendered, { svg: 1, images: 2, hidden: true });
        const pdf = await cdp.send('Page.printToPDF', { printBackground: true }, tabs.get(r.tab).sessionId); result = { pdf: pdf.data };
      } else if (r.op === 'close') { await cdp.send('Target.closeTarget', { targetId: tabs.get(r.tab).targetId }); tabs.delete(r.tab); result = { closed: true }; }
      else throw new Error('unexpected browser operation: ' + r.op);
      reply({ ok: true, result });
    } catch (e) { reply({ ok: false, code: 'failed', error: e.message }); }
  };
  await once(host, 'open');
  await until('authenticated browser host', async () => (await api('/api/browser/tabs?ws=' + encodeURIComponent(scope.id))).host.connected);
  await until('browser host ready and granted', async () => { const t = await api('/api/browser/tabs?ws=' + encodeURIComponent(scope.id)); return t.host.ready && t.host.available; });
  const exportPDF = async () => {
    const result = ask('export', { path: docPath });
    await until('PDF save dialog', () => cdp.evaluate(`(() => { const i=document.querySelector('.quick-input-widget:not([style*="display: none"]) input'); return !!i && i.value.endsWith('design.pdf'); })()`, session));
    for (const type of ['keyDown', 'keyUp']) await cdp.send('Input.dispatchKeyEvent', { type, key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 }, session);
    return await result;
  };
  await exportPDF();
  const pdfPath = path.join(docDir, 'design.pdf'), pdf = await fs.readFile(pdfPath);
  assert.equal(pdf.subarray(0, 5).toString(), '%PDF-'); assert.ok(pdf.length > 2000);
  assert.deepEqual(browserOps, ['open', 'wait', 'eval', 'pdf', 'close']); assert.equal(tabs.size, 0);
  await assert.rejects(fetch(exportURLs.at(-1)));
  await until('PDF success visible', () => cdp.evaluate(`document.body.textContent.includes('PDF 已导出')`, session));
  console.log(`PASS PDF export command via real loomd open/wait/eval/pdf/close: ${pdf.length} bytes, Mermaid + ../ and local images, hint hidden, resources closed`);
  await fs.unlink(pdfPath); await fs.unlink(path.join(imageDir, 'up.svg'));
  const start = browserOps.length;
  await exportPDF();
  await until('missing image error visible', () => cdp.evaluate(`document.body.textContent.includes('图片加载失败')`, session));
  assert.deepEqual(browserOps.slice(start), ['open', 'wait', 'eval', 'close']); assert.equal(tabs.size, 0);
  await assert.rejects(fs.stat(pdfPath)); await assert.rejects(fetch(exportURLs.at(-1)));
  await ask('update', { path: docPath, content: '# Broken\n```mermaid\ninvalid diagram\n```\n' });
  await until('Mermaid parse error visible', async () => (await previewState())?.errors === 1);
  console.log('PASS image and Mermaid errors visible; failed export leaves no PDF, tab or HTTP listener');
} catch (error) {
  console.error(logs.join('').slice(-8000)); throw error;
} finally {
  clearInterval(heartbeat);
  host?.close();
  if (terminal && api) { try { await api(`/api/terminals/${terminal.id}`, 'DELETE'); } catch { /* own daemon may have exited */ } }
  if (ptydPID) { try { process.kill(ptydPID, 'SIGTERM'); } catch { /* exited */ } }
  cdp?.close();
  for (const child of children) { try { process.kill(-child.pid, 'SIGKILL'); } catch { /* exited */ } }
  await Promise.all(children.map((p) => p.exitCode !== null || p.signalCode !== null ? undefined : once(p, 'exit').catch(() => {})));
  for (const socket of sockets) socket.destroy();
  await Promise.all(servers.map((s) => new Promise((r) => s.close(r))));
  await fs.rm(base, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
}
