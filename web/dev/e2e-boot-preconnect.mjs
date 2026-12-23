#!/usr/bin/env node
// N2: the boot opens the visible terminals' io streams at t0, beside the
// list reads. Real loomd + ptyd + Chromium, private HOME/XDG.
//
//   * the visible terminal's io stream is created before the terminal list
//     has answered, and it is the stream the pane uses (one handshake);
//   * what the pane got over it is byte for byte what a fresh stream brings
//     (same messages, same screen cells);
//   * streams for terminals the list does not have (a terminal of another
//     workspace, one that no longer exists) are closed once the list is in,
//     and ptyd ends up with as many attachments as after a plain boot.
//
//   node web/dev/e2e-boot-preconnect.mjs [--loomd <path>] [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-boot-preconnect');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'lbp-'));
const env = { PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
if (process.env.ARGO_E2E_RUN) env.ARGO_E2E_RUN = process.env.ARGO_E2E_RUN;
for (const d of ['h', 'c', 's', 'd', 'k', 'r', 'bin']) fs.mkdirSync(`${runtime}/${d}`, { recursive: true, mode: 0o700 });
for (const name of ['claude', 'codex', 'gemcc', 'altcc', 'extcli', 'traexcc', 'code', 'openvscode-server']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, '#!/bin/sh\nif [ "$1" = agents ]; then echo "[]"; exit; fi\necho "fake"\nexit 0\n', { mode: 0o700 });
}
fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }), { mode: 0o600 });
const root = `${env.HOME}/proj`;
fs.mkdirSync(root, { recursive: true });
const token = 'f'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;

const children = [];
const allPids = new Set();
let chrome, page, base = '';
const checks = [];
const errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 30000) => {
  const end = Date.now() + ms; let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(100); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const ev = (js) => page.evaluate(js);
const until = (js, label, ms) => wait(() => ev(`!!(${js})`), label, ms);
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/${name}.png`, Buffer.from(r.data, 'base64'));
}
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log); children.push(child); allPids.add(child.pid); return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await wait(() => child.exitCode !== null || child.signalCode !== null, 'process stops', 10000);
}

// Before the page's modules: every io WebSocket with its creation time, every
// message it delivered (hashed later) and whether the page closed it.
const PROBE = `(() => {
  const P = window.__pc = { socks: [] };
  const WS = window.WebSocket;
  window.WebSocket = function (url, protocols) {
    const ws = protocols === undefined ? new WS(url) : new WS(url, protocols);
    const m = String(url).match(/\\/api\\/terminals\\/([^/]+)\\/io/);
    if (m) {
      const rec = { id: decodeURIComponent(m[1]), url: String(url).replace(/[?&]t(oken)?=[^&]*/g, ''), at: performance.now(), msgs: [], closedByPage: false, closeCode: null, ws };
      P.socks.push(rec);
      ws.addEventListener('message', (e) => { rec.firstAt ??= performance.now(); }, { once: true });
      ws.addEventListener('message', (e) => rec.msgs.push(typeof e.data === 'string' ? 's:' + e.data : 'b:' + Array.from(new Uint8Array(e.data)).join(',')));
      ws.addEventListener('close', (e) => { rec.closeCode = e.code; });
      const close = ws.close.bind(ws);
      ws.close = (...a) => { rec.closedByPage = true; return close(...a); };
    }
    return ws;
  };
  window.WebSocket.prototype = WS.prototype;
  for (const k of ['CONNECTING', 'OPEN', 'CLOSING', 'CLOSED']) window.WebSocket[k] = WS[k];
  performance.setResourceTimingBufferSize(2000);
  // A layout planted for this document only, after the old one flushed its own.
  const plant = sessionStorage.getItem('__pcPlant');
  if (plant) { sessionStorage.removeItem('__pcPlant'); const { key, tree } = JSON.parse(plant); const ui = JSON.parse(localStorage.getItem(key)); const c = ui.contexts[ui.ctx]; const tab = c.tabs.find((t) => t.id === c.active); tab.tree = { d: 'h', r: 0.5, a: tab.tree, b: tree }; localStorage.setItem(key, JSON.stringify(ui)); }
})();`;
async function reload() {
  await ev('window.__oldDocument = true');
  await page.send('Page.reload', {});
  await until('!window.__oldDocument && !!window.__pc', 'new document');
}
// Every cell of both buffers: characters and attributes, plus the cursor.
const screen = (id) => ev(`(() => {
  const p = __loom.term.allPanes().find((x) => x.id === ${JSON.stringify(id)});
  const t = p?.term; if (!t) return null;
  const dump = (b) => { const rows = []; const cell = b.getNullCell(); for (let y = 0; y < b.length; y++) { const l = b.getLine(y); if (!l) continue; let s = ''; for (let x = 0; x < l.length; x++) { l.getCell(x, cell); s += cell.getChars() + '|' + cell.getFgColorMode() + ':' + cell.getFgColor() + ':' + cell.getBgColorMode() + ':' + cell.getBgColor() + ':' + (cell.isBold() ? 1 : 0) + (cell.isUnderline() ? 1 : 0) + ';'; } rows.push(s); } return rows; };
  return JSON.stringify({ type: t.buffer.active.type, cols: t.cols, rows: t.rows, x: t.buffer.active.cursorX, y: t.buffer.active.cursorY, normal: dump(t.buffer.normal), alt: dump(t.buffer.alternate) });
})()`);
const ioSocks = () => ev(`JSON.stringify(__pc.socks.map((s) => ({ id: s.id, url: s.url, at: s.at, n: s.msgs.length, state: s.ws.readyState, closedByPage: s.closedByPage, closeCode: s.closeCode })))`).then(JSON.parse);
const listEnd = (wsId) => ev(`(() => { const e = performance.getEntriesByType('resource').find((r) => r.name.includes('/api/terminals?') && r.name.includes('ws=' + encodeURIComponent(${JSON.stringify(wsId)}))); return e ? e.responseEnd : null; })()`);
const ready = (label) => until(`document.documentElement.dataset.ready === '1' && __loom.term.workspaceStatus() === 'ready'`, label);
const ptydSockets = () => fs.readdirSync(`/proc/${children[0].pid}/fd`).filter((fd) => { try { return fs.readlinkSync(`/proc/${children[0].pid}/fd/${fd}`).startsWith('socket:'); } catch { return false; } }).length;
const stats = () => ev(`(async () => JSON.stringify((await import('/js/api.js')).earlySocketStats()))()`).then(JSON.parse);

try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  const port = await freePort();
  base = `http://127.0.0.1:${port}`;
  start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 60000);

  const p = await api('POST', '/api/projects', { name: '预连项目', path: root });
  const ws = p.workspace;
  const ctx = 'root:' + ws.path;
  const sh = (w, c) => api('POST', '/api/terminals', { ws: w.id, cwd: w.path, context: c, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 100, rows: 30 });
  const t1 = await sh(ws, ctx); allPids.add(t1.pid);
  const t2 = await sh(ws, ctx); allPids.add(t2.pid);
  const ws2 = await api('POST', '/api/workspaces', { projectId: p.project.id, name: '别的工作区' });
  const other = await sh(ws2, 'root:' + ws2.path); allPids.add(other.pid);

  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (e) => errors.push('exception: ' + (e.exceptionDetails.exception?.description || e.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (e) => { if (e.type === 'error') errors.push('console: ' + e.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1400, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: PROBE });
  await page.send('Page.navigate', { url: `${base}/?t=${token}&ws=${ws.id}` });
  await ready('first boot');
  // The visible tab is t1's; give it colour, a wide line and a cursor mid-line.
  const shownId = await ev(`__loom.term.currentTerminalId()`);
  assert.ok(shownId === t1.id || shownId === t2.id, `visible terminal ${shownId}`);
  await api('POST', `/api/terminals/${shownId}/input`, { data: `for i in 1 2 3 4 5; do printf '\\033[1;3%dm行 %d 中文宽字符\\033[0m\\n' $i $i; done; printf '光标停在这里'\r` });
  await until(`(() => { const p = __loom.term.allPanes().find((x) => x.id === ${JSON.stringify(shownId)}); const b = p?.term?.buffer.active; if (!b) return false; for (let i = 0; i < b.length; i++) if ((b.getLine(i)?.translateToString(true) || '').includes('行 5 中文宽字符')) return true; return false; })()`, 'output on screen');
  await sleep(800);

  // 1. Reload with the terminal list held (a slow list read): the visible
  // stream starts before the list answered, its first screen is already in
  // when it does, and the pane takes that stream with what it brought.
  const LIST_HOLD_MS = 700;
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/terminals?*', requestStage: 'Request' }] });
  page.on('Fetch.requestPaused', async (q) => {
    try { await sleep(LIST_HOLD_MS); await page.send('Fetch.continueRequest', { requestId: q.requestId }); } catch { /* page closed */ }
  });
  await reload();
  await ready('reload');
  await page.send('Fetch.disable');
  await until(`__loom.term.allPanes().find((x) => x.id === ${JSON.stringify(shownId)})?.sock?.open`, 'visible stream open');
  await sleep(600);
  let socks = await ioSocks();
  const vis = socks.filter((s) => s.id === shownId);
  const end = await listEnd(ws.id);
  ok(vis.length === 1, `可见终端只握手一次（${vis.length} 条 io 连接）`);
  ok(end !== null && vis[0].at < end, `io 连接在终端列表返回前已发起（建连 ${Math.round(vis[0].at)} ms，列表返回 ${Math.round(end)} ms）`);
  const firstAt = await ev(`__pc.socks.find((s) => s.id === ${JSON.stringify(shownId)}).firstAt`);
  ok(firstAt < end, `列表返回前首屏已到（首条消息 ${Math.round(firstAt)} ms），由页面按序交给窗格`);
  ok(await ev(`__loom.term.allPanes().find((x) => x.id === ${JSON.stringify(shownId)}).sock.ws === __pc.socks.find((s) => s.id === ${JSON.stringify(shownId)}).ws`), '窗格用的就是预连的那条连接');
  const editorRequests = await ev(`performance.getEntriesByType('resource')
    .map((r) => new URL(r.name).pathname)
    .filter((p) => p.startsWith('/api/vscode/') || p.endsWith('/js/code-view.js') || p.includes('/vendor/code-editor/'))`);
  ok(!editorRequests.length, `终端首屏无需启动 IDE 或加载代码编辑器（${editorRequests.join(', ')}）`);
  let st = await stats();
  ok(st.pending === 0 && st.adopted >= 1, `没有留下未认领的预连（${JSON.stringify(st)}）`);

  // 2. Byte for byte what a fresh stream brings: a new stream without a
  // replay offset (a released pane revived) replays the same terminal.
  const preScreen = await screen(shownId);
  const preMsgs = await ev(`JSON.stringify(__pc.socks.find((s) => s.id === ${JSON.stringify(shownId)}).msgs)`);
  await ev(`(() => { const p = __loom.term.allPanes().find((x) => x.id === ${JSON.stringify(shownId)}); p.release(); p.ensureOpen(); })()`);
  await until(`__pc.socks.filter((s) => s.id === ${JSON.stringify(shownId)}).length === 2 && __loom.term.allPanes().find((x) => x.id === ${JSON.stringify(shownId)})?.sock?.open`, 'fresh stream open');
  await sleep(800);
  const freshMsgs = await ev(`JSON.stringify(__pc.socks.filter((s) => s.id === ${JSON.stringify(shownId)})[1].msgs)`);
  const freshScreen = await screen(shownId);
  ok(JSON.parse(preMsgs).length > 0 && preMsgs === freshMsgs, `预连收到的消息与新连接逐字节一致（${JSON.parse(preMsgs).length} 条，${preMsgs.length} 字符）`);
  ok(preScreen && preScreen === freshScreen, '终端屏幕（字符、颜色、光标）与不预连时一致');
  await shot('01-adopted');

  // 3. The saved layout shows terminals the list does not have: one of
  // another workspace (loomd would keep its stream) and one that is gone.
  const key = 'loom.ws.' + await ev('__loom.activeHostID()') + '.' + ws.id;
  await sleep(1000);
  const baseline = await wait(async () => { const n = ptydSockets(); await sleep(400); return n === ptydSockets() && n; }, 'ptyd sockets settle');
  const extra = { d: 'v', r: 0.5, a: { k: 'terminal', id: other.id }, b: { k: 'terminal', id: 'tGONE0000' } };
  await ev(`sessionStorage.setItem('__pcPlant', ${JSON.stringify(JSON.stringify({ key, tree: extra }))})`);
  await reload();
  await ready('reload with stale layout');
  await sleep(1000);
  socks = await ioSocks();
  const foreign = socks.filter((s) => s.id === other.id);
  const gone = socks.filter((s) => s.id === 'tGONE0000');
  ok(foreign.length === 1 && gone.length === 1, '布局里的另一个工作区终端和已不存在的终端在启动时也被预连');
  ok(foreign[0].state === 3 && foreign[0].closedByPage, `另一个工作区终端的预连在列表返回后由页面关闭（readyState ${foreign[0].state}）`);
  ok(gone[0].state === 3, `已不存在终端的预连已关闭（close ${gone[0].closeCode}）`);
  st = await stats();
  ok(st.pending === 0 && st.dropped >= 2, `预连表为空（${JSON.stringify(st)}）`);
  ok(!(await ev(`__loom.term.allPanes().some((x) => x.id === ${JSON.stringify(other.id)} || x.id === 'tGONE0000')`)), '没有为它们建窗格');
  ok((await ev(`__loom.term.allPanes().find((x) => x.id === ${JSON.stringify(shownId)})?.sock?.open`)), '列表里的可见终端照常连接');
  // loomd side: every io stream is one ptyd attachment (a unix socket into
  // ptyd). The stale layout leaves ptyd with exactly as many as a plain boot.
  const attached = await wait(async () => { const n = ptydSockets(); await sleep(400); return n === ptydSockets() && n; }, 'ptyd sockets settle');
  ok(attached === baseline, `ptyd 上的连接数与普通启动一致（${attached} / ${baseline}），没有残留的流`);
  await shot('02-stale-layout');

  assert.deepEqual(errors, []);
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} boot preconnect assertions; Chromium errors 0`);
} catch (e) {
  console.error(e.stack);
  if (page) { try { await shot('failure'); } catch {} }
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, failure: String(e), count: checks.length }, null, 2));
  process.exitCode = 1;
} finally {
  if (page) page.close();
  if (chrome) await chrome.close();
  for (const child of children.reverse()) { try { await stop(child); } catch { try { process.kill(-child.pid, 'SIGKILL'); } catch {} } }
  await sleep(350);
  for (const pid of allPids) { try { process.kill(pid, 'SIGTERM'); } catch {} }
  await sleep(400);
  const alive = [];
  for (const pid of allPids) { try { process.kill(pid, 0); const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8'); if (!stat.includes(') Z ')) alive.push(pid); } catch {} }
  fs.rmSync(runtime, { recursive: true, force: true });
  const cleanup = { runtimePath: runtime, runtimeRemoved: !fs.existsSync(runtime), checkedPids: [...allPids], remainingPids: alive };
  fs.writeFileSync(`${out}/cleanup.json`, JSON.stringify(cleanup, null, 2));
  console.log('CLEANUP ' + JSON.stringify(cleanup));
  if (alive.length) process.exitCode = 1;
}
