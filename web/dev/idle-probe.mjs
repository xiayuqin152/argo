#!/usr/bin/env node
// Does an idle Argo page keep its renderer busy? (freeze_s: the user's Mac showed the page's
// WebContent process at 100 % CPU for 53 minutes.) Real loomd, real page, WebKit or Chromium;
// the Mac shell is a stand-in (see perf-probe.mjs NATIVE_STUB). Run inside sandbox.sh:
//
//   /tmp/argo-feedback-20261101/sandbox.sh DIR --seed-live -- env BIN=/path/to/loomd OUT=DIR/out \
//     BROWSER=webkit PROJECT=/private/copy/of/a/repo node web/dev/idle-probe.mjs
//
// After the page settles, nothing is touched for IDLE_S seconds. Measured over that window:
//   cpu       the browser's renderer / web-content processes, from /proc/<pid>/stat (% of one core)
//   timerLate a 10 ms timer's lateness, summed = how much of the window the main thread was blocked
//   census    every rAF / timeout / interval / MutationObserver / ResizeObserver callback, counted
//             and timed by the line that scheduled it: the top rows name who keeps the page awake
// Env: BIN OUT PROJECT BROWSER(webkit) LABEL IDLE_S(60) SETTLE_S(12) AGENTS(4) OUTPUT(0|1: TUI redraws)
//      EDITOR(none|idle) PANE(none|empty|tab) PANE_WIDTH(wide|narrow) CATALOG(0|1: the shell pushes
//      its tab list; 0 = a host socket that never connected) TAB_LOADING(0|1) NATIVE(1|0: pretend to be the Mac app)
//      PANE_VISIBLE(1: the browser pane is the focused one; 0: it sits in a background tab, toolbar width 0)
//      TICK(1: the 10 ms timer; 0 leaves the page without any probe timer, cpu only)
//      PLAYWRIGHT_CORE CHROMIUM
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
const BIN = env('BIN'), OUT = env('OUT'), PROJECT = env('PROJECT');
const BROWSER = env('BROWSER', 'webkit');
const IDLE_S = +env('IDLE_S', 60), SETTLE_S = +env('SETTLE_S', 12), AGENTS = +env('AGENTS', 4), OUTPUT = env('OUTPUT', '0') === '1';
const EDITOR = env('EDITOR', 'none'), PANE = env('PANE', 'none'), PANE_WIDTH = env('PANE_WIDTH', 'wide');
const PANE_VISIBLE = env('PANE_VISIBLE', '1') === '1', TICK_ON = env('TICK', '1') === '1', CATALOG = env('CATALOG', '1') === '1', TAB_LOADING = env('TAB_LOADING', '0') === '1', NATIVE = env('NATIVE', '1') === '1';
const LABEL = env('LABEL', `${BROWSER}-agents${AGENTS}${OUTPUT ? 'out' : ''}-ed-${EDITOR}-pane-${PANE}${PANE === 'none' ? '' : '-' + PANE_WIDTH}${CATALOG ? '' : '-nocat'}${PANE_VISIBLE ? '' : '-bg'}`);
if (!BIN || !OUT || !PROJECT) { console.error('BIN, OUT and PROJECT are required'); process.exit(2); }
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
const round = (x, d = 1) => (x == null ? null : Math.round(x * 10 ** d) / 10 ** d);

// ------------------------------------------------------------------ cpu of the browser's web processes
const TICK = 100; // sysconf(_SC_CLK_TCK) is 100 on Linux
function webProcs() {
  const out = new Map();
  for (const pid of fs.readdirSync('/proc').filter((x) => /^\d+$/.test(x))) {
    try {
      const cmd = fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8').split('\0')[0];
      const web = /WPEWebProcess|WebKitWebProcess/.test(cmd) || (BROWSER !== 'webkit' && /chrome-headless-shell|chrome$/.test(cmd) && fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8').includes('--type=renderer'));
      if (!web) continue;
      const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8');
      const f = stat.slice(stat.lastIndexOf(')') + 2).split(' ');
      out.set(pid, { name: path.basename(cmd), ticks: +f[11] + +f[12], threads: +f[17] });
    } catch { /* exited */ }
  }
  return out;
}
const cpuBetween = (a, b, seconds) => [...b].map(([pid, x]) => ({ pid, name: x.name, threads: x.threads, cpuPct: round(((x.ticks - (a.get(pid)?.ticks ?? x.ticks)) / TICK / seconds) * 100) })).sort((x, y) => y.cpuPct - x.cpuPct);

// ------------------------------------------------------------------ loomd
const serveLog = fs.openSync(`${OUT}/serve.log`, 'a');
const serve = spawn(BIN, ['serve', '--port', '3432', '--token-file', tokenFile], {
  stdio: ['ignore', serveLog, serveLog],
  env: { ...process.env, PERF_LOOMD: BIN, PERF_TUI: path.join(DIR, 'perf-tui.py'), PERF_TUI_FPS: '20', ...(OUTPUT ? {} : { PERF_QUIET: '1' }) },
});
let browser;
const cleanup = async () => { try { await browser?.close(); } catch { /* gone */ } try { serve.kill('SIGTERM'); } catch { /* gone */ } };
process.on('SIGTERM', async () => { await cleanup(); process.exit(143); });
for (let i = 0; i < 120; i++) { try { if ((await fetch(base + '/api/health', { headers: { Authorization: `Bearer ${token}` } })).ok) break; } catch { /* starting */ } await sleep(500); }
for (const ws of await api('/api/workspaces')) await api('/api/restore', { ws: ws.id });
const editorWs = await createProjectFixture(api, 'idle-project', [PROJECT]);
if (!editorWs?.id) { console.error('project create failed', JSON.stringify(editorWs)); await cleanup(); process.exit(1); }
const workspaces = await api('/api/workspaces');
workspaces.sort((a, b) => (b.id === editorWs.id) - (a.id === editorWs.id));
const loaded = [];
if (AGENTS > 0) {
  const added = await api('/api/agents/profiles', { action: 'add', name: 'PerfTUI', engine: 'claude', command: path.join(DIR, 'perf-agent.sh') });
  if (added?.error) console.log('profile add:', JSON.stringify(added));
  const A = workspaces[0], B = workspaces.find((w) => w.id !== A.id) || A;
  for (const w of [A, A, B, B, A, B].slice(0, AGENTS)) {
    const cwd = w.roots?.[0]?.path || w.path;
    const t = await api('/api/agents', { ws: w.id, cwd, profile: 'PerfTUI', context: `root:${cwd}`, cols: 120, rows: 30 });
    if (!t?.id) { console.error('agent create failed', JSON.stringify(t)); await cleanup(); process.exit(1); }
    loaded.push({ id: t.id, ws: w.id });
  }
}

// ------------------------------------------------------------------ page instrumentation
const INSTRUMENT = `(() => {
  const P = window.__perf = { cur: null, late: [], posts: {} };
  const wall = () => performance.timeOrigin + performance.now();
  // 1. 10 ms timer lateness (the main thread's blocked time)
  let last = performance.now();
  if (${TICK_ON}) (function tick() { setTimeout(() => { const n = performance.now(); if (P.cur) P.late.push(Math.round((n - last - 10) * 10) / 10); last = n; tick(); }, 10); })();
  // 2. who wakes the page: every scheduled callback counted and timed by the line that scheduled it
  const C = P.census = { raf: {}, timeout: {}, interval: {}, mo: {}, ro: {}, io: {} };
  const site = () => {
    const lines = new Error().stack.split('\\n').map((l) => l.trim());
    // the first frame that has a URL: the page's own module (the wrappers are injected scripts without one)
    for (const l of lines.slice(1)) if (/https?:\\/\\//.test(l)) return l.replace(/https?:\\/\\/[^/]+/, '').replace(/^at /, '');
    return '?';
  };
  const bump = (kind, where, ms, n = 1) => { const e = C[kind][where] || (C[kind][where] = { n: 0, ms: 0 }); e.n += n; e.ms += ms; };
  const timed = (kind, where, fn, self, args, n) => { const a = performance.now(); try { return fn.apply(self, args); } finally { bump(kind, where, performance.now() - a, n); } };
  const raf = window.requestAnimationFrame.bind(window);
  window.requestAnimationFrame = (cb) => { const w = site(); return raf((t) => timed('raf', w, cb, window, [t])); };
  const st = window.setTimeout.bind(window);
  window.setTimeout = (cb, ms, ...rest) => { if (typeof cb !== 'function') return st(cb, ms, ...rest); const w = site(); return st(function () { return timed('timeout', w, cb, this, arguments); }, ms, ...rest); };
  const si = window.setInterval.bind(window);
  window.setInterval = (cb, ms, ...rest) => { if (typeof cb !== 'function') return si(cb, ms, ...rest); const w = site(); return si(function () { return timed('interval', w, cb, this, arguments); }, ms, ...rest); };
  for (const [name, kind] of [['MutationObserver', 'mo'], ['ResizeObserver', 'ro'], ['IntersectionObserver', 'io']]) {
    const Native = window[name];
    if (!Native) continue;
    window[name] = function (cb, opts) { const w = site(); return new Native(function (recs) { return timed(kind, w, cb, this, arguments, recs ? recs.length : 1); }, opts); };
    window[name].prototype = Native.prototype;
  }
  P.snap = () => JSON.parse(JSON.stringify(C));
  ${NATIVE ? `
  // Stand-in for the Mac shell: counts bridge posts; a browserFrame is answered with the tab list
  // (BrowserTabs.handleFrame) unless the catalogue is meant to be unreachable.
  const SHELL = P.shell = { echo: ${CATALOG}, tabs: [], revision: 1, active: null, echoed: 0 };
  window.loomNative = { hostID: '8E1B6A44-6F0F-4C2E-9D3B-5A1F0C7D9E11', connection: 'live' };
  const tabsEvent = (ws) => ({ type: 'tabs', hostID: window.loomNative?.hostID || 'self', ws, tabs: SHELL.tabs.filter((t) => t.ws === ws), revision: SHELL.revision, active: SHELL.active });
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    P.posts[m.type] = (P.posts[m.type] || 0) + 1;
    if (m.type === 'browserFrame' && SHELL.echo && SHELL.tabs.length) { SHELL.echoed++; setTimeout(() => window.loom?.browser?.(tabsEvent(m.ws)), 2); }
  } } } };
  P.tabsEvent = tabsEvent;` : ''}
})();`;

let launch;
if (BROWSER === 'webkit') launch = () => pw.webkit.launch();
else launch = () => pw.chromium.launch({ executablePath: process.env.CHROMIUM || `${process.env.HOME}/.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell`, args: ['--no-sandbox'] });
say('launching ' + BROWSER);
browser = await launch();
const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } });
const errors = [];
page.on('pageerror', (e) => errors.push(String(e.message || e).slice(0, 200)));
await page.addInitScript(INSTRUMENT);
await page.goto(`${base}/?t=${encodeURIComponent(token)}&ws=${encodeURIComponent(editorWs.id)}`);
await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 90000 });
await page.waitForSelector('.agent-row', { timeout: 30000 });
say('page ready');

const TIMEOUT = Symbol('timeout');
const within = (p, ms) => { p.catch?.(() => {}); return Promise.race([p, sleep(ms).then(() => TIMEOUT)]); };
const ev = (fn, arg, ms = 8000) => within(page.evaluate(fn, arg), ms);

// ------------------------------------------------------------------ layout under test
if (EDITOR !== 'none') {
  say('opening editor');
  await ev((file) => { const a = window.__loom.app; window.__loom.bus.emit('open-path', { ctx: a.ui.ctx, path: file }); }, path.join(PROJECT, 'cmd/modelgw/main_test.go'), 20000);
  const end = Date.now() + 120000;
  let frame = null;
  while (Date.now() < end && !frame) { frame = page.frames().find((f) => f !== page.mainFrame() && /vscode/.test(f.url())) || null; if (!frame) await sleep(500); }
  if (!frame) { console.error('editor iframe never appeared'); await cleanup(); process.exit(1); }
  if ((await within(frame.waitForSelector('.monaco-editor .view-line', { timeout: 120000 }), 125000)) === TIMEOUT) { console.error('workbench never showed a file'); await cleanup(); process.exit(1); }
  say('editor ready');
}
if (PANE !== 'none') {
  await ev(async ([mode, loading, focus]) => {
    const ws = window.__loom.app.wsId, S = window.__perf.shell;
    let tab = null;
    if (mode === 'tab' && S) {
      S.tabs = [{ id: 'tab-g1', ws, order: 0, active: true, url: 'https://accounts.google.com/v3/signin/identifier', title: '登录 - Google 账号', name: '', context: '', loading, canGoBack: false, canGoForward: false, owner: 'user', favicon: null, takeover: false }];
      S.active = 'tab-g1'; tab = 'tab-g1';
    }
    const m = await import('/js/browser.js');
    m.newBrowserPane({ tab, focus });
    if (S && S.echo && S.tabs.length) window.loom.browser(window.__perf.tabsEvent(ws));
  }, [PANE, TAB_LOADING, PANE_VISIBLE], 20000);
  await sleep(1500);
  // narrow = the toolbar is under 460 px (the width at which sendFrame hides the inspect/open buttons)
  if (PANE_WIDTH === 'narrow') {
    for (let i = 0; i < 4; i++) {
      const w = await ev(() => Math.min(...[...window.__loom.browser._debug.panes.values()].map((p) => p.bar.clientWidth)), null, 5000);
      if (typeof w === 'number' && w < 440) break;
      const vp = page.viewportSize();
      await within(page.setViewportSize({ width: Math.max(700, vp.width - Math.max(120, (w - 400) * 2)), height: vp.height }), 15000);
      await sleep(800);
    }
  }
}
const layout = await ev(() => ({ viewport: [innerWidth, innerHeight], browserBarWidths: [...(window.__loom.browser?._debug?.panes?.values() || [])].map((p) => p.bar.clientWidth), dom: document.getElementsByTagName('*').length, panes: window.__loom.term.allPanes().length }), null, 8000);
say('layout ' + JSON.stringify(layout));

// ------------------------------------------------------------------ idle window
say(`settling ${SETTLE_S}s`);
await sleep(SETTLE_S * 1000);
const before = await ev(() => window.__perf.snap(), null, 15000);
await ev(() => { window.__perf.late = []; window.__perf.cur = true; });
const cpu0 = webProcs(), t0 = Date.now();
say(`idle ${IDLE_S}s (hands off)`);
// cpu per 10 s slice, to tell a steady burn from start-up work that dies down
const series = [];
let prev = cpu0, prevAt = t0;
while (Date.now() - t0 < IDLE_S * 1000) {
  await sleep(Math.min(10000, IDLE_S * 1000 - (Date.now() - t0)));
  const now = webProcs(), at = Date.now();
  series.push(round(cpuBetween(prev, now, (at - prevAt) / 1000).reduce((a, c) => a + c.cpuPct, 0)));
  prev = now; prevAt = at;
}
const cpu1 = webProcs(), seconds = (Date.now() - t0) / 1000;
const late = await ev(() => { window.__perf.cur = null; return window.__perf.late; }, null, 30000);
const after = await ev(() => window.__perf.snap(), null, 30000);
const posts = await ev(() => window.__perf.posts, null, 5000);

const diff = (kind) => {
  const rows = [];
  for (const [where, e] of Object.entries(after?.[kind] || {})) {
    const b = before?.[kind]?.[where] || { n: 0, ms: 0 };
    if (e.n - b.n > 0) rows.push({ kind, where, perSec: round((e.n - b.n) / seconds), msPerSec: round((e.ms - b.ms) / seconds) });
  }
  return rows;
};
const census = ['raf', 'timeout', 'interval', 'mo', 'ro', 'io'].flatMap(diff).sort((a, b) => b.msPerSec - a.msPerSec || b.perSec - a.perSec);
const lateArr = Array.isArray(late) ? late : [];
const blockedMs = lateArr.reduce((a, c) => a + Math.max(0, c), 0);
const cpu = cpuBetween(cpu0, cpu1, seconds);
const report = {
  label: LABEL, browser: BROWSER, bin: BIN, idleSeconds: round(seconds), layout,
  cpu, cpuSeries10s: series, cpuTotalPct: round(cpu.reduce((a, c) => a + c.cpuPct, 0)),
  timerLate: { n: lateArr.length, expected: Math.round(seconds * 100), p50: q(lateArr, 0.5), p95: q(lateArr, 0.95), max: lateArr.length ? Math.max(...lateArr) : null, blockedPct: round((blockedMs / (seconds * 1000)) * 100) },
  callbacksPerSec: round(census.reduce((a, c) => a + c.perSec, 0)), callbackMsPerSec: round(census.reduce((a, c) => a + c.msPerSec, 0)),
  census: census.slice(0, 14), posts, errors: errors.slice(0, 5),
};
fs.writeFileSync(`${OUT}/${LABEL}.json`, JSON.stringify(report, null, 1));
console.log(`RESULT ${LABEL}: cpu ${report.cpuTotalPct}% (${cpu.map((c) => `${c.name}#${c.pid}=${c.cpuPct}%`).join(' ')}) series[${series.join(',')}] | timer blocked ${report.timerLate.blockedPct}% p95 ${report.timerLate.p95}ms max ${report.timerLate.max}ms n=${report.timerLate.n}/${report.timerLate.expected} | callbacks ${report.callbacksPerSec}/s = ${report.callbackMsPerSec} ms/s`);
for (const c of report.census.slice(0, 8)) console.log(`   ${c.kind.padEnd(8)} ${String(c.perSec).padStart(8)}/s ${String(c.msPerSec).padStart(8)} ms/s  ${c.where}`);
await within(page.screenshot({ path: `${OUT}/${LABEL}.png` }), 8000);
await within(cleanup(), 15000);
process.exit(0);
