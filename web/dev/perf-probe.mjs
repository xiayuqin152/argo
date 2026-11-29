#!/usr/bin/env node
// Main-thread stalls, click→focus latency and resize→reflow under sustained
// TUI output, in Chromium or WebKit, against a real loomd. Run it inside
// sandbox.sh (seeded copy of the live data; HOME/XDG stay private):
//
//   /tmp/argo-feedback-20261101/sandbox.sh DIR --seed-live -- env \
//     BIN=/path/to/loomd OUT=DIR/out BROWSER=chromium|webkit node web/dev/perf-probe.mjs
//
// Load: LOAD_N (default 4) Agent terminals redraw like Claude Code / Codex TUIs
// (web/dev/perf-tui.py, ~250 lines/s each at FPS=20). Half sit in the current
// workspace (one visible, one in a background tab), half in another workspace
// the page has visited, so they are parked in the xterm pool but keep receiving
// output. Phases: steady (STEADY_S seconds idle), clicks (CLICKS human-like
// presses: down, 120 ms, up), resize (RESIZES viewport changes).
//
// Env: BIN OUT BROWSER LOAD(1) LOAD_N(4) FPS(20) STEADY_S(20) CLICKS(20) RESIZES(6)
//      THROTTLE (Chromium CPU slowdown factor) LAT (Chromium extra RTT ms)
//      PROFILE=1 (Chromium: CPU profile of the steady phase, top self time)
//      NATIVE_STUB=1 (pretend to be the Mac shell: count bridge posts, answer browserFrame
//        with the tab list like BrowserTabs.handleFrame, after STUB_DELAY ms (2); STUB_ECHO=0 turns the answer off;
//        STUB_MAX=N stops answering after N frames)
//      EDITOR=none|idle|select|drag (default none): open the real VS Code workbench beside the Agents
//        (the file is EDITOR_FILE inside PROJECT, a private copy registered as an extra project).
//        idle = file open, no selection; select = select-all once (the freeze_s screenshot: lines 1-622);
//        drag = select-all, then the selection is shrunk/extended with Shift+Up/Down at ~25 Hz.
//        PROJECT=<dir> EDITOR_FILE=<relative path> SEL_HZ(25)
//      PLAYWRIGHT_CORE CHROMIUM LABEL
import { createRequire } from 'module';
import { spawn } from 'child_process';
import fs from 'fs';
import path from 'path';
import { fileURLToPath } from 'url';
import { createProjectFixture } from './project-fixture.mjs';

const require = createRequire(import.meta.url);
const DIR = path.dirname(fileURLToPath(import.meta.url));
const pw = require(process.env.PLAYWRIGHT_CORE || '/tmp/loom-integ-tc/pw/node_modules/playwright-core');
const env = (k, d) => (process.env[k] === undefined || process.env[k] === '' ? d : process.env[k]);
const BIN = env('BIN'), OUT = env('OUT');
const BROWSER = env('BROWSER', 'chromium');
const LOAD = env('LOAD', '1') !== '0', LOAD_N = +env('LOAD_N', 4), FPS = +env('FPS', 20);
const STEADY_S = +env('STEADY_S', 20), CLICKS = +env('CLICKS', 20), RESIZES = +env('RESIZES', 6);
const THROTTLE = +env('THROTTLE', 1), LAT = +env('LAT', 0);
const PROFILE = env('PROFILE', '') === '1', NATIVE_STUB = env('NATIVE_STUB', '') === '1', STUB_ECHO = env('STUB_ECHO', '1') !== '0', STUB_DELAY = +env('STUB_DELAY', 2), STUB_MAX = +env('STUB_MAX', 0);
const EDITOR = env('EDITOR', 'none'), PROJECT = env('PROJECT', ''), EDITOR_FILE = env('EDITOR_FILE', 'cmd/modelgw/main_test.go'), SEL_HZ = +env('SEL_HZ', 25);
const LABEL = env('LABEL', `${BROWSER}${THROTTLE > 1 ? `-x${THROTTLE}` : ''}${LOAD ? '' : '-noload'}${EDITOR !== 'none' ? '-editor-' + EDITOR : ''}`);
if (!BIN || !OUT) { console.error('BIN and OUT are required'); process.exit(2); }
fs.mkdirSync(OUT, { recursive: true });

const tokenFile = `${process.env.HOME}/.local/state/loom/token`;
const token = fs.readFileSync(tokenFile, 'utf8').trim();
const base = 'http://127.0.0.1:3432';
const T0 = Date.now();
const say = (m) => console.log(`[${((Date.now() - T0) / 1000).toFixed(1)}s] ${m}`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const api = async (route, body, method) => {
  const r = await fetch(base + route, { method: method || (body ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
  const t = await r.text();
  try { return JSON.parse(t); } catch { return t; }
};
const q = (a, p) => { if (!a.length) return null; const s = [...a].sort((x, y) => x - y); return s[Math.min(s.length - 1, Math.floor(p * s.length))]; };
const round = (x) => (x == null ? null : Math.round(x * 10) / 10);
const stats = (a) => ({ n: a.length, p50: round(q(a, 0.5)), p95: round(q(a, 0.95)), p99: round(q(a, 0.99)), max: round(a.length ? Math.max(...a) : null) });

// ------------------------------------------------------------------ loomd
const serveLog = fs.openSync(`${OUT}/serve.log`, 'a');
const serve = spawn(BIN, ['serve', '--port', '3432', '--token-file', tokenFile], {
  stdio: ['ignore', serveLog, serveLog],
  env: { ...process.env, PERF_LOOMD: BIN, PERF_TUI: path.join(DIR, 'perf-tui.py'), PERF_TUI_FPS: String(FPS) },
});
let browser;
const cleanup = async () => { try { await browser?.close(); } catch { /* gone */ } try { serve.kill('SIGTERM'); } catch { /* gone */ } };
process.on('SIGTERM', async () => { await cleanup(); process.exit(143); });
for (let i = 0; i < 120; i++) { try { if ((await fetch(base + '/api/health', { headers: { Authorization: `Bearer ${token}` } })).ok) break; } catch { /* starting */ } await sleep(500); }
for (const ws of await api('/api/workspaces')) await api('/api/restore', { ws: ws.id });

// ------------------------------------------------------------------ load
let editorWs = null;
if (EDITOR !== 'none' && !PROJECT) { console.error('EDITOR needs PROJECT=<private copy of a repo>'); process.exit(2); }
if (PROJECT) { // also for EDITOR=none, so the control group has the same projects and Agents
  editorWs = await createProjectFixture(api, 'freeze-editor', [PROJECT]);
  if (!editorWs?.id) { console.error('project create failed', JSON.stringify(editorWs)); process.exit(1); }
}
const workspaces = await api('/api/workspaces');
if (editorWs) workspaces.sort((a, b) => (b.id === editorWs.id) - (a.id === editorWs.id));
const loaded = []; // {id, ws, run}
if (LOAD) {
  const added = await api('/api/agents/profiles', { action: 'add', name: 'PerfTUI', engine: 'claude', command: path.join(DIR, 'perf-agent.sh') });
  if (added?.error) console.log('profile add:', JSON.stringify(added));
  const A = workspaces[0], B = workspaces[1] || workspaces[0];
  const spots = [A, A, B, B, A, B].slice(0, LOAD_N);
  for (const w of spots) {
    const cwd = w.roots?.[0]?.path || w.path;
    const t = await api('/api/agents', { ws: w.id, cwd, profile: 'PerfTUI', context: `root:${cwd}`, cols: 120, rows: 30 });
    if (!t?.id) { console.error('agent create failed', JSON.stringify(t)); await cleanup(); process.exit(1); }
    loaded.push({ id: t.id, ws: w.id, run: t.agent?.run });
  }
  console.log('load agents:', JSON.stringify(loaded.map((l) => `${l.ws.slice(0, 4)}:${l.id}`)));
}

// ------------------------------------------------------------------ page
const INSTRUMENT = `(() => {
  const P = window.__perf = { buckets: {}, cur: null, focus: [], resize: [], posts: {} };
  const wall = () => performance.timeOrigin + performance.now();
  P.wall = wall;
  P.start = (name) => { P.cur = P.buckets[name] = { name, t0: wall(), late: [], raf: [], long: [] }; };
  P.stop = () => { const c = P.cur; P.cur = null; return c; };
  const WANT = 10; let last = performance.now();
  (function tick() { setTimeout(() => { const n = performance.now(); if (P.cur) P.cur.late.push(Math.round((n - last - WANT) * 10) / 10); last = n; tick(); }, WANT); })();
  let lr = 0;
  requestAnimationFrame(function f(ts) { if (lr && P.cur) P.cur.raf.push(Math.round((ts - lr) * 10) / 10); lr = ts; requestAnimationFrame(f); });
  try { new PerformanceObserver((l) => { if (P.cur) for (const e of l.getEntries()) P.cur.long.push(Math.round(e.duration)); }).observe({ entryTypes: ['longtask'] }); } catch { /* WebKit has none */ }
  document.addEventListener('focusin', (e) => { P.focus.push({ t: wall(), pane: e.target.closest?.('[data-pane]')?.dataset.pane || null }); }, true);
  window.addEventListener('resize', () => P.resize.push({ t: wall(), kind: 'resize', w: innerWidth, h: innerHeight }));
  // what Argo's bridge feed delivers to the page (on the window's event socket), by message type
  P.bridge = {};
  const NativeWS = window.WebSocket;
  window.WebSocket = function (url, protocols) {
    const ws = protocols === undefined ? new NativeWS(url) : new NativeWS(url, protocols);
    if (String(url).includes('/api/events')) ws.addEventListener('message', (e) => {
      try { const m = JSON.parse(e.data); if (m.src !== 'bridge' || !m.data) return; const t = m.data.type, b = P.bridge[t] || (P.bridge[t] = { n: 0, bytes: 0 }); b.n++; b.bytes += e.data.length; b.last = e.data.slice(0, 300); (b.seq || (b.seq = [])).push(e.data.includes('hasSelection') ? 'S' : '-'); } catch { /* not JSON */ }
    });
    return ws;
  };
  Object.setPrototypeOf(window.WebSocket, NativeWS); window.WebSocket.prototype = NativeWS.prototype;
  for (const k of ['CONNECTING', 'OPEN', 'CLOSING', 'CLOSED']) window.WebSocket[k] = NativeWS[k];
  P.terms = {};
  P.watchTerms = () => { for (const p of window.__loom.term.termPool.panes.values()) if (p.term && !p.__perfWatch) { p.__perfWatch = 1; const c = P.terms[p.key] = { renders: 0, writes: 0, rows: 0 }; p.term.onResize(({ cols, rows }) => P.resize.push({ t: wall(), kind: 'term', key: p.key, cols, rows })); p.term.onRender(({ start, end }) => { c.renders++; c.rows += end - start + 1; }); p.term.onWriteParsed(() => { c.writes++; }); } };
  P.termSnap = () => JSON.parse(JSON.stringify(P.terms));
  ${NATIVE_STUB ? `
  // A stand-in for the Mac shell (mac/Sources/Argo): the bridge handler counts
  // every message, and a browserFrame is answered the way BrowserTabs.handleFrame
  // does, with the full tab list pushed back through window.loom.browser().
  const SHELL = P.shell = { echo: ${STUB_ECHO}, max: ${STUB_MAX}, echoed: 0, busyMs: 0, first: 0, last: 0, tabs: [], revision: 1, active: null };
  window.loomNative = { hostID: '8E1B6A44-6F0F-4C2E-9D3B-5A1F0C7D9E11', connection: 'live' };
  const tabsEvent = (ws) => ({ type: 'tabs', hostID: window.loomNative?.hostID || 'self', ws, tabs: SHELL.tabs.filter((t) => t.ws === ws), revision: SHELL.revision, active: SHELL.active });
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    P.posts[m.type] = (P.posts[m.type] || 0) + 1;
    if (m.type === 'browserFrame' || m.type === 'layoutSave') { const k = m.type + ' <- ' + new Error().stack.split('\\n').slice(2, 7).map((l) => l.trim().replace(/^at /, '').replace(/https?:\\/\\/[^/]+/, '')).join(' < '); (P.stacks = P.stacks || {})[k] = ((P.stacks || {})[k] || 0) + 1; }
    if (m.type === 'browserFrame' && SHELL.echo && SHELL.tabs.length && (!SHELL.max || SHELL.echoed < SHELL.max)) {
      SHELL.echoed++;
      setTimeout(() => { const a = performance.now(); if (!SHELL.first) SHELL.first = wall(); window.loom?.browser?.(tabsEvent(m.ws)); SHELL.busyMs += performance.now() - a; SHELL.last = wall(); }, ${STUB_DELAY});
    }
  } } } };
  P.tabsEvent = tabsEvent;` : ''}
})();`;

let launch;
if (BROWSER === 'webkit') launch = () => pw.webkit.launch();
else launch = () => pw.chromium.launch({ executablePath: process.env.CHROMIUM || `${process.env.HOME}/.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell`, args: ['--no-sandbox'] });
say('launching ' + BROWSER);
browser = await launch();
const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } });
let cdp = null;
if (BROWSER !== 'webkit') {
  cdp = await page.context().newCDPSession(page);
  if (THROTTLE > 1) await cdp.send('Emulation.setCPUThrottlingRate', { rate: THROTTLE });
  if (LAT) { await cdp.send('Network.enable'); await cdp.send('Network.emulateNetworkConditions', { offline: false, latency: LAT, downloadThroughput: -1, uploadThroughput: -1 }); }
}
const errors = [];
page.on('pageerror', (e) => errors.push(String(e.message || e).slice(0, 200)));
await page.addInitScript(INSTRUMENT);
say('goto');
await page.goto(`${base}/?t=${encodeURIComponent(token)}${editorWs ? '&ws=' + encodeURIComponent(editorWs.id) : ''}`);
await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 90000 });
await page.waitForSelector('.agent-row', { timeout: 30000 });
say('page ready');

// A page that is stuck in a main-thread storm never answers evaluate(); every
// call below is bounded so the probe can report "unresponsive" instead of hanging.
const TIMEOUT = Symbol('timeout');
const within = (p, ms) => { p.catch?.(() => {}); return Promise.race([p, sleep(ms).then(() => TIMEOUT)]); };
const ev = (fn, arg, ms = 8000) => within(page.evaluate(fn, arg), ms);
const alive = async () => (await ev(() => 1, null, 3000)) !== TIMEOUT;
function startPing() {
  const lat = [];
  let stop = false;
  const run = (async () => { while (!stop) { const t = Date.now(); const r = await ev(() => 1, null, 4000); lat.push(r === TIMEOUT ? 4000 : Date.now() - t); await sleep(150); } })();
  return async () => { stop = true; await run; return lat; };
}
const pingSummary = (lat) => ({ ...stats(lat), frozen: lat.filter((x) => x >= 1000).length });

const report0 = {};
const vis = await ev(() => document.visibilityState);
const rowSel = (id) => `.agent-row[data-id="agent:${id}"]`;
async function press(id) {
  const box = await ev((sel) => { const e = document.querySelector(sel); if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.x + Math.min(80, b.width / 2), y: b.y + b.height / 2 }; }, rowSel(id));
  if (!box || box === TIMEOUT) return null;
  if ((await within(page.mouse.move(box.x, box.y), 8000)) === TIMEOUT) return null;
  if ((await within(page.mouse.down(), 8000)) === TIMEOUT) return null;
  await sleep(120);
  const t0 = Date.now();
  if ((await within(page.mouse.up(), 8000)) === TIMEOUT) return null;
  return t0;
}
async function landed(id, t0, timeout = 5000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) {
    const hit = await ev(([pane, t]) => window.__perf.focus.find((f) => f.t >= t && f.pane === pane)?.t ?? null, ['terminal:' + id, t0], 3000);
    if (hit != null && hit !== TIMEOUT) return Math.max(0, Math.round(hit - t0));
    await sleep(25);
  }
  return null;
}

// Visit the other workspace so its terminals are opened (parked afterwards),
// then come back to the first.
if (LOAD) {
  const home = loaded[0];
  const away = loaded.find((l) => l.ws !== home.ws);
  if (away) { const t0 = await press(away.id); await landed(away.id, t0, 15000); await sleep(4000); }
  { const t0 = await press(home.id); await landed(home.id, t0, 15000); await sleep(2000); }
}
await ev(() => window.__perf.watchTerms());
const topology = await ev(() => ({
  ws: window.__loom.app.wsId,
  panes: [...window.__loom.term.termPool.panes.values()].map((p) => ({ key: p.key, live: !!p.term, inDom: p.el.isConnected, shown: !!p.el.offsetParent })),
  poolLive: window.__loom.term.termPool.live().length,
  dom: document.getElementsByTagName('*').length,
}));
console.log('topology', JSON.stringify({ vis, ...topology }));

if (NATIVE_STUB) {
  say('creating browser pane');
  await ev(async () => {
    const S = window.__perf.shell, ws = window.__loom.app.wsId;
    S.tabs = [{ id: 'tab-g1', ws, order: 0, active: true, url: 'https://accounts.google.com/v3/signin/identifier', title: '登录 - Google 账号', name: '', context: '', loading: true, canGoBack: false, canGoForward: false, owner: 'user', favicon: null, takeover: false }];
    S.active = 'tab-g1';
    const m = await import('/js/browser.js');
    m.newBrowserPane({ tab: 'tab-g1' });
    window.loom.browser(window.__perf.tabsEvent(ws));
  }, null, 20000);
  await sleep(1500);
}
const report = { ...report0, label: LABEL, browser: BROWSER, bin: BIN, load: LOAD ? { n: LOAD_N, fps: FPS } : null, native: NATIVE_STUB ? { echo: STUB_ECHO, delayMs: STUB_DELAY, max: STUB_MAX } : null, throttle: THROTTLE, vis, topology, phases: {} };
const summarize = (b) => (!b || b === TIMEOUT ? { unresponsive: true } : { ms: Math.round(b.late.length ? b.late.reduce((a, c) => a + 10 + Math.max(0, c), 0) : 0), timerLate: stats(b.late), over50: b.late.filter((x) => x > 50).length, over100: b.late.filter((x) => x > 100).length, rafInterval: stats(b.raf), longTasks: { ...stats(b.long), total: b.long.reduce((a, c) => a + c, 0) } });

// ---- editor: the real workbench in an iframe of this page, selection driven by real key events
let editorFrame = null, stopSelection = async () => {}, selectionKeys = 0, selPaused = false;
if (EDITOR !== 'none') {
  say('opening editor');
  await ev((file) => { const a = window.__loom.app; window.__loom.bus.emit('open-path', { ctx: a.ui.ctx, path: file }); }, path.join(PROJECT, EDITOR_FILE), 20000);
  const end = Date.now() + 120000;
  while (Date.now() < end && !editorFrame) {
    editorFrame = page.frames().find((f) => f !== page.mainFrame() && /vscode|folder/.test(f.url())) || null;
    if (!editorFrame) await sleep(500);
  }
  if (!editorFrame) { console.error('editor iframe never appeared'); await cleanup(); process.exit(1); }
  say('editor frame ' + editorFrame.url().replace(/\?.*/, ''));
  const lines = path.basename(EDITOR_FILE);
  const ok = await within(editorFrame.waitForSelector('.monaco-editor .view-line', { timeout: 120000 }), 125000);
  if (ok === TIMEOUT || !ok) { console.error('workbench never showed a file'); await cleanup(); process.exit(1); }
  await sleep(4000); // let the bridge connection, SCM and extension host settle
  // timer lateness inside the editor frame itself (same thread, different origin)
  await within(editorFrame.evaluate(() => {
    const P = window.__perfFrame = { late: [], on: false };
    let last = performance.now();
    (function tick() { setTimeout(() => { const n = performance.now(); if (P.on) P.late.push(Math.round((n - last - 10) * 10) / 10); last = n; tick(); }, 10); })();
  }), 8000);
  await within(editorFrame.click('.monaco-editor .view-lines', { timeout: 10000 }), 12000);
  say('editor focused');
  if (EDITOR === 'select' || EDITOR === 'drag') {
    // Playwright's WebKit reports a Macintosh platform, so the workbench binds select-all to Cmd+A (like the user's Mac)
    await within(editorFrame.press('textarea.inputarea', 'Meta+a', { timeout: 4000 }), 5000);
    selectionKeys += 1;
    await sleep(4000); // 150 ms debounce in the extension, then the adoption round trip
  }
  if (EDITOR === 'drag') {
    let run = true, dir = -1, n = 0;
    const loop = (async () => {
      while (run) {
        if (selPaused) { await sleep(20); continue; }
        // 30 presses up (the selection shrinks from the end), then 30 down: a selection that keeps moving.
        // frame.press focuses the editor's input first, so the keys never reach a terminal.
        const key = dir > 0 ? 'Shift+ArrowDown' : 'Shift+ArrowUp';
        await within(editorFrame.press('textarea.inputarea', key, { timeout: 4000 }), 5000);
        selectionKeys++;
        if (++n % 30 === 0) dir = -dir;
        await sleep(Math.max(1, 1000 / SEL_HZ));
      }
    })();
    stopSelection = async () => { run = false; await loop; };
  }
  const status = await within(editorFrame.evaluate(() => (document.querySelector('.part.statusbar')?.innerText || '').replace(/\s+/g, ' ').trim()), 5000);
  say('editor status bar: ' + JSON.stringify(status));
  report0.editorStatus = status;
  await within(page.screenshot({ path: `${OUT}/${LABEL}-editor.png` }), 8000);
  const chips = await ev(() => ({ chip: document.querySelectorAll('.ac-chip').length, text: document.querySelector('.ac-chip')?.textContent || null, toasts: [...document.querySelectorAll('.toast, .toasts > *')].map((t) => t.textContent.slice(0, 80)), bridge: window.__perf.bridge }), null, 5000);
  say('code-context chip: ' + JSON.stringify(chips));
}

// ---- steady
say('steady');
if (editorFrame) await within(editorFrame.evaluate(() => { window.__perfFrame.late.length = 0; window.__perfFrame.on = true; }), 8000);
let profile = null;
const termsBefore = await ev(() => window.__perf.termSnap());
const countersBefore = await ev(() => window.__loom.perf?.snapshot() || null);
await ev(() => window.__perf.start('steady'));
if (PROFILE && cdp) { await cdp.send('Profiler.enable'); await cdp.send('Profiler.setSamplingInterval', { interval: 200 }); await cdp.send('Profiler.start'); }
const endPing = startPing();
await sleep(STEADY_S * 1000);
const pings = await endPing();
if (PROFILE && cdp) profile = (await within(cdp.send('Profiler.stop'), 20000))?.profile || null;
report.phases.steady = { ...summarize(await ev(() => window.__perf.stop(), null, 20000)), ping: pingSummary(pings) };
if (editorFrame) {
  const fl = await within(editorFrame.evaluate(() => { const l = window.__perfFrame.late.slice(); window.__perfFrame.late.length = 0; return l; }), 15000);
  report.phases.steady.editorFrameTimerLate = fl === TIMEOUT ? { unresponsive: true } : { ...stats(fl), over50: fl.filter((x) => x > 50).length, over100: fl.filter((x) => x > 100).length };
}
{
  const after = await ev(() => window.__loom.perf?.snapshot() || null, null, 10000);
  if (after && after !== TIMEOUT && countersBefore && countersBefore !== TIMEOUT) {
    report.phases.steady.counters = Object.fromEntries(Object.keys(after).map((k) => [k, after[k] - (countersBefore[k] || 0)]).filter(([, v]) => v));
    console.log('steady counters', JSON.stringify(report.phases.steady.counters));
  }
}
{
  const after = await ev(() => ({ t: window.__perf.termSnap(), info: [...window.__loom.term.termPool.panes.values()].map((p) => ({ key: p.key, live: !!p.term, webgl: !!p.webgl, shown: !!p.el.offsetParent, inDom: p.el.isConnected, ctx: (p.ctx || '').split('/').pop() })) }), null, 10000);
  if (after !== TIMEOUT && termsBefore !== TIMEOUT) report.phases.steady.terminals = after.info.map((i) => ({ ...i, renders: (after.t[i.key]?.renders || 0) - (termsBefore[i.key]?.renders || 0), rowsPainted: (after.t[i.key]?.rows || 0) - (termsBefore[i.key]?.rows || 0), writes: (after.t[i.key]?.writes || 0) - (termsBefore[i.key]?.writes || 0) }));
  if (report.phases.steady.terminals) console.log('steady terminals', report.phases.steady.terminals.map((t) => `${t.key.slice(9, 15)}${t.shown ? '*' : t.inDom ? '' : '~'} r${t.renders} w${t.writes}`).join(' | '));
}
console.log('steady', JSON.stringify({ ...report.phases.steady, terminals: undefined, counters: undefined }));

// ---- clicks
say('clicks');
await ev(() => window.__perf.start('clicks'));
const rows = await ev(() => [...document.querySelectorAll('.agent-row')].map((r) => r.dataset.id.replace(/^agent:/, '')), null, 5000);
const loadIds = new Set(loaded.map((l) => l.id));
const clicks = [];
let prev = null;
const endPing2 = startPing();
for (let k = 0; k < CLICKS; k++) {
  if (!Array.isArray(rows) || !rows.length) { clicks.push({ k, ok: false, why: 'no rows' }); continue; }
  const candidates = rows.filter((id) => id !== prev);
  const id = candidates[k % candidates.length];
  selPaused = true; // the selection driver would steal the focus the click is about to measure
  const t0 = await press(id);
  if (t0 == null) { selPaused = false; clicks.push({ k, id, ok: false, why: 'press failed or page unresponsive' }); await sleep(500); continue; }
  const ms = await landed(id, t0);
  selPaused = false;
  clicks.push({ k, id, load: loadIds.has(id), ok: ms != null, ms });
  prev = id;
  await sleep(500 + Math.random() * 700);
}
const pings2 = await endPing2();
report.phases.clicks = { ...summarize(await ev(() => window.__perf.stop(), null, 20000)), ping: pingSummary(pings2), attempts: clicks.length, ok: clicks.filter((c) => c.ok).length, latency: stats(clicks.filter((c) => c.ok).map((c) => c.ms)), raw: clicks };
if (editorFrame) {
  const fl = await within(editorFrame.evaluate(() => { const l = window.__perfFrame.late.slice(); window.__perfFrame.on = false; return l; }), 15000);
  report.phases.clicks.editorFrameTimerLate = fl === TIMEOUT ? { unresponsive: true } : { ...stats(fl), over50: fl.filter((x) => x > 50).length, over100: fl.filter((x) => x > 100).length };
}
await stopSelection();
report.selectionKeys = selectionKeys;
console.log('clicks', `${report.phases.clicks.ok}/${report.phases.clicks.attempts}`, JSON.stringify(report.phases.clicks.latency), 'ping', JSON.stringify(report.phases.clicks.ping));

// ---- resize
say('resize');
await ev(() => { window.__perf.start('resize'); window.__perf.watchTerms(); });
const resizes = [];
for (let k = 0; k < RESIZES; k++) {
  const [w, h] = k % 2 ? [1600, 1000] : [2000, 1255];
  await ev(() => { window.__perf.resize.length = 0; }, null, 3000);
  const t0 = Date.now();
  await within(page.setViewportSize({ width: w, height: h }), 15000);
  const returned = Date.now() - t0;
  const end = Date.now() + 8000;
  let evs = [];
  while (Date.now() < end) {
    evs = await ev(() => window.__perf.resize.slice(), null, 3000);
    if (Array.isArray(evs) && evs.some((e) => e.kind === 'term' || e.kind === 'resize')) break;
    await sleep(25);
  }
  await sleep(600);
  evs = await ev(() => window.__perf.resize.slice(), null, 3000);
  if (!Array.isArray(evs)) { resizes.push({ k, to: `${w}x${h}`, returned, unresponsive: true, filled: false }); continue; }
  const win = evs.find((e) => e.kind === 'resize');
  const terms = evs.filter((e) => e.kind === 'term');
  const fit = await ev(() => ({ iw: innerWidth, ih: innerHeight, bw: Math.round(document.body.getBoundingClientRect().width), bh: Math.round(document.body.getBoundingClientRect().height) }), null, 3000);
  resizes.push({ k, to: `${w}x${h}`, returned, windowEventMs: win ? Math.round(win.t - t0) : null, firstTermMs: terms.length ? Math.round(terms[0].t - t0) : null, lastTermMs: terms.length ? Math.round(terms.at(-1).t - t0) : null, filled: fit !== TIMEOUT && fit.bw === w && fit.bh === h, fit });
}
report.phases.resize = { ...summarize(await ev(() => window.__perf.stop(), null, 20000)), runs: resizes, reflow: stats(resizes.map((r) => r.firstTermMs).filter((x) => x != null)), windowEvent: stats(resizes.map((r) => r.windowEventMs).filter((x) => x != null)), notFilled: resizes.filter((r) => !r.filled).length, unresponsive: resizes.filter((r) => r.unresponsive).length };
console.log('resize', JSON.stringify({ reflow: report.phases.resize.reflow, windowEvent: report.phases.resize.windowEvent, notFilled: report.phases.resize.notFilled, unresponsive: report.phases.resize.unresponsive }));

// ---- counters (in-app, when the build has them) and native stub
report.counters = await ev(() => (window.__loom.perf?.snapshot ? window.__loom.perf.snapshot() : null), null, 5000);
if (report.counters === TIMEOUT) report.counters = 'unresponsive';
if (NATIVE_STUB) {
  const posts = await ev(() => window.__perf.posts, null, 5000);
  const sh = await ev(() => { const S = window.__perf.shell; return { echoed: S.echoed, busyMs: Math.round(S.busyMs), spanMs: Math.round(S.last - S.first) }; }, null, 5000);
  report.bridgePosts = posts === TIMEOUT ? 'unresponsive' : posts;
  report.shell = sh === TIMEOUT ? 'unresponsive' : sh;
  console.log('shell', JSON.stringify(report.shell), JSON.stringify(report.bridgePosts));
  const stacks = await ev(() => window.__perf.stacks || {}, null, 5000);
  if (stacks !== TIMEOUT) { report.stacks = stacks; for (const [k, v] of Object.entries(stacks).sort((a, b) => b[1] - a[1]).slice(0, 6)) console.log(`  ${v}x ${k}`); }
}
report.errors = errors.slice(0, 10);

if (profile) {
  const nodes = new Map(profile.nodes.map((n) => [n.id, n]));
  const self = new Map();
  profile.samples.forEach((id, i) => self.set(id, (self.get(id) || 0) + (profile.timeDeltas[i] || 0)));
  const total = [...self.values()].reduce((a, b) => a + b, 0);
  const byFn = new Map();
  for (const [id, us] of self) { const f = nodes.get(id).callFrame; const key = `${f.functionName || '(anon)'} ${f.url.split('/').slice(-2).join('/')}:${f.lineNumber + 1}`; byFn.set(key, (byFn.get(key) || 0) + us); }
  const idle = (byFn.get('(idle) :1') || 0) + (byFn.get('(program) :1') || 0);
  report.profile = { totalMs: Math.round(total / 1000), idleMs: Math.round(idle / 1000), top: [...byFn.entries()].sort((a, b) => b[1] - a[1]).slice(0, 25).map(([k, us]) => `${(us / 1000).toFixed(0)}ms ${k}`) };
  fs.writeFileSync(`${OUT}/${LABEL}.cpuprofile`, JSON.stringify(profile));
  console.log('PROFILE top self time:\n' + report.profile.top.join('\n'));
}
fs.writeFileSync(`${OUT}/${LABEL}.json`, JSON.stringify(report, null, 1));
await within(page.screenshot({ path: `${OUT}/${LABEL}.png` }), 8000);
await within(cleanup(), 15000);
console.log('done', LABEL);
process.exit(0);
