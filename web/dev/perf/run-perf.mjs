#!/usr/bin/env node
// The perf bench: a repeatable, measured run of the interactions the user
// actually does, under a stream of terminal output, in Chromium and WebKit, on
// three network models.
//
//   node web/dev/perf/run-perf.mjs --bin /path/to/loomd --out /tmp/perf-out
//        [--engines chromium,webkit] [--nets 0,85,jitter] [--iters 30]
//        [--soak-minutes 0] [--phase interact|soak|all]
//        [--cold 30] [--skip-cold] [--only interaction,names] [--tab-loads 12]
//        [--warm] [--hold-health MS] [--warm-starts 20] [--click-timing]
//
// --warm loads the page once in a browser context and takes the cold samples
// as reloads in that context (HTTP cache warm, loomd already running).
// --hold-health MS answers every GET /api/health MS late (delay-proxy --hold),
// also on net 0.
// --only warm runs the first-screen warm-start scenario (--warm-starts N
// reloads and N reopens in one context, with the boot flash probe);
// --only cold,warm (startup scenarios only) skips the interaction page.
// --click-timing (off by default) splits every click of the interaction run
// into input delay / processing / presentation (web/js/clicktiming.js, N6):
// Event Timing where the engine has it, the page's own marks always.
//
// Everything runs inside sandbox.sh with a seeded, private HOME; this script
// starts its own loomd on a free loopback port and creates its own fixture.
// It never restores live terminals (that would resume real native sessions).
//
// Output: <out>/combo-<engine>-<net>.json per combination, plus summary.json
// and summary.md. Every timing is measured in the page from the input event to
// the visible effect, never from the protocol round trip.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from '../cdp.mjs';
import { setupFixture, setupManyTerminals, writeFakeCLIs, linkLoomd, installProfiles } from './fixtures.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(DIR, '..', '..', '..');
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const has = (k) => argv.includes(k);
const BIN = opt('--bin');
const OUT = path.resolve(opt('--out', path.join(os.tmpdir(), 'loom-perf-' + Date.now())));
const ENGINES = (opt('--engines', 'chromium,webkit') || '').split(',').filter(Boolean);
const NETS = (opt('--nets', '0,85,jitter') || '').split(',').filter(Boolean);
const ITERS = Number(opt('--iters', '30'));
const COLD = Number(opt('--cold', '30'));
const TAB_LOADS = Number(opt('--tab-loads', '12'));
// tabAt: the same tab is opened at a fixed time after the switch click (per
// net, e.g. "0:700,85:1300,jitter:2000"), so two builds whose first screen
// arrives at different times are compared on a click at the same moment.
const TAB_AT = Object.fromEntries((opt('--tab-at', '0:700,85:1300,jitter:2000') || '').split(',').filter(Boolean).map((x) => x.split(':')).map(([k, v]) => [k, Number(v)]));
const WARM = has('--warm');
const HOLD_HEALTH = Number(opt('--hold-health', '0'));
const WARM_STARTS = Number(opt('--warm-starts', '20'));
const WARM_EDITOR = opt('--warm-editor', 'shown'); // shown | hidden
const SOAK_MIN = Number(opt('--soak-minutes', '0'));
const PHASE = opt('--phase', SOAK_MIN > 0 ? 'all' : 'interact');
const ONLY = opt('--only') ? new Set(opt('--only').split(',')) : null;
const LABEL = opt('--label', '');
const SKIP_ENDPOINTS = has('--skip-endpoints');
const SKIP_PROFILE = has('--skip-profile');
const STORM_TRACE = has('--storm-trace');
const CLICK_TIMING = has('--click-timing');
// Pause between Agent row clicks; a longer one lets the previous switch's
// trailing work (list read, sidebar/agent refresh) finish before the next click.
const AGENT_GAP = Number(opt('--agent-gap', '150'));
const CHROMIUM = process.env.LOOM_CHROME || process.env.CHROMIUM || path.join(process.env.HOME || '', '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');

if (!BIN) { console.error('--bin <argo> is required'); process.exit(2); }
fs.mkdirSync(OUT, { recursive: true });

const logFile = fs.createWriteStream(path.join(OUT, 'run.log'), { flags: 'a' });
const say = (m) => { const line = `[${new Date().toISOString().slice(11, 19)}] ${m}`; console.log(line); logFile.write(line + '\n'); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const r1 = (x) => (x == null || Number.isNaN(x) ? null : Math.round(x * 10) / 10);
const q = (a, p) => { if (!a.length) return null; const s = [...a].sort((x, y) => x - y); return s[Math.min(s.length - 1, Math.floor(p * s.length))]; };
const stats = (a) => {
  const v = a.filter((x) => typeof x === 'number' && !Number.isNaN(x));
  return { n: v.length, p50: r1(q(v, 0.5)), p95: r1(q(v, 0.95)), max: r1(v.length ? Math.max(...v) : null), mean: r1(v.length ? v.reduce((s, x) => s + x, 0) / v.length : null) };
};
const percentileList = (a, ps) => Object.fromEntries(ps.map((p) => ['p' + Math.round(p * 100), r1(q(a.filter(Number.isFinite), p))]));

// ---------------------------------------------------------------- loomd
const env = { ...process.env };
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY', 'NO_COLOR', 'LOOM_CLI_PATH']) delete env[k];
const BINDIR = path.join(OUT, 'bin');
fs.mkdirSync(BINDIR, { recursive: true });
const tokenFile = path.join(env.HOME, '.local/state/loom/token');
const stateDir = path.join(env.HOME, '.local/state/loom');
// The seeded live tree carries the old serve's pids, locks and socket. They
// must not make the new serve think it is running already.
for (const f of ['loomd.pid', 'loomd.exec', 'control.sock', 'supervise/supervisor.pid', 'supervise/supervisor.start', 'supervise/supervisor.exec', 'supervise/events.jsonl', 'ptyd-v1.sock', 'ptyd-v1.sock.lock', 'ptyd-v1-restore.lock']) {
  try { fs.rmSync(path.join(stateDir, f), { force: true }); } catch { /* absent */ }
}
// Private CLI detection cache: the seeded HOME shares ~/.cache otherwise.
env.XDG_CACHE_HOME = path.join(OUT, 'cache');
fs.mkdirSync(path.join(env.XDG_CACHE_HOME, 'loom'), { recursive: true });
try { fs.copyFileSync(path.join(process.env.HOME, '.cache/loom/clis.json'), path.join(env.XDG_CACHE_HOME, 'loom/clis.json')); } catch { /* no live cache */ }
writeFakeCLIs(BINDIR, fs.realpathSync(BIN));
linkLoomd(BINDIR, fs.realpathSync(BIN));
env.PATH = BINDIR + ':' + (env.PATH || '');
env.TERM = 'xterm-256color';
installProfiles(path.join(env.HOME, '.config/loom/config.json'));

const PORT = await freePort();
const BASE = `http://127.0.0.1:${PORT}`;
const serveLog = fs.openSync(path.join(OUT, 'loomd.log'), 'a');
const loomd = spawn(BIN, ['serve', '--local', '--port', String(PORT), '--token-file', tokenFile], { env, stdio: ['ignore', serveLog, serveLog] });
const token = () => fs.readFileSync(tokenFile, 'utf8').trim();
let TOKEN = '';
for (let i = 0; i < 240; i++) {
  try {
    TOKEN = token();
    const r = await fetch(BASE + '/api/health', { headers: { Authorization: 'Bearer ' + TOKEN } });
    if (r.ok) break;
  } catch { /* starting */ }
  await sleep(250);
}
if (!TOKEN) { console.error('argo did not start; see ' + path.join(OUT, 'loomd.log')); process.exit(1); }
const AUTH = { Authorization: 'Bearer ' + TOKEN, 'Content-Type': 'application/json' };
const api = async (method, p, body) => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const t = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${t.slice(0, 300)}`);
  return t ? JSON.parse(t) : null;
};
say(`Argo ${BIN} on ${BASE}`);

let fixture;
try {
  fixture = await setupFixture({ api, outDir: OUT, log: say });
  if (ONLY?.has('webgl')) fixture.many = await setupManyTerminals({ api, outDir: OUT, log: say });
} catch (e) {
  console.error('fixture failed: ' + e.stack);
  try { loomd.kill('SIGTERM'); } catch { /* gone */ }
  process.exit(1);
}

// The page's cold-start URL always opens the first workspace; the sidebar
// still shows the seeded workspaces, so the list has the user's real shape.
const pageURL = (base, t) => `${base}/?t=${encodeURIComponent(t)}&ws=${encodeURIComponent(fixture.wsA)}`;
const dirOf = (wsId) => (wsId === fixture.wsA ? fixture.dirs[0] : wsId === fixture.wsB ? fixture.dirs[1] : fixture.dirs[2]);

// ---------------------------------------------------------------- CPU
const CLK_TCK = 100;
function ticks(pid) {
  try {
    const s = fs.readFileSync(`/proc/${pid}/stat`, 'utf8');
    const r = s.slice(s.lastIndexOf(')') + 2).split(' ');
    return Number(r[11]) + Number(r[12]); // utime + stime
  } catch { return null; }
}
function processTable() {
  const t = new Map();
  for (const name of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(name)) continue;
    try {
      const s = fs.readFileSync(`/proc/${name}/stat`, 'utf8');
      const r = s.slice(s.lastIndexOf(')') + 2).split(' ');
      t.set(Number(name), { ppid: Number(r[1]), state: r[0] });
    } catch { /* gone */ }
  }
  return t;
}
function cmdline(pid) {
  try { return fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8').replace(/\0/g, ' ').trim(); } catch { return ''; }
}
function descendants(table, root) {
  const out = new Set([root]);
  for (let changed = true; changed;) {
    changed = false;
    for (const [pid, p] of table) if (!out.has(pid) && out.has(p.ppid)) { out.add(pid); changed = true; }
  }
  return out;
}
function findPid(pattern) {
  for (const name of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(name)) continue;
    if (cmdline(Number(name)).includes(pattern)) return Number(name);
  }
  return null;
}
class Cpu {
  constructor() { this.ptyd = null; this.samples = []; this.timer = null; }
  start() {
    this.ptyd = findPid('ptyd');
    this.prev = null;
    this.t0 = performance.now();
    this.timer = setInterval(() => this.sample(), 500);
  }
  sample() {
    const table = processTable();
    if (!this.ptyd || !table.has(this.ptyd)) this.ptyd = findPid('ptyd');
    const loom = ticks(loomd.pid);
    let ptydTicks = null;
    if (this.ptyd && table.has(this.ptyd)) {
      ptydTicks = 0;
      for (const pid of descendants(table, this.ptyd)) { const v = ticks(pid); if (v != null) ptydTicks += v; }
    }
    const now = performance.now();
    if (this.prev) {
      const dt = (now - this.prev.at) / 1000;
      const dLoom = loom != null && this.prev.loom != null ? loom - this.prev.loom : 0;
      const dPtyd = ptydTicks != null && this.prev.ptyd != null ? ptydTicks - this.prev.ptyd : 0;
      this.samples.push({ at: now - this.t0, loomd: (dLoom / CLK_TCK / dt) * 100, ptyd: (dPtyd / CLK_TCK / dt) * 100, ptydPid: this.ptyd });
    }
    this.prev = { at: now, loom, ptyd: ptydTicks };
  }
  stop() { clearInterval(this.timer); this.sample(); const loom = this.samples.map((s) => s.loomd); const ptyd = this.samples.map((s) => s.ptyd); return { loomdPct: stats(loom), ptydPct: stats(ptyd), samples: this.samples.length }; }
}

// ---------------------------------------------------------------- page instrument
const INSTRUMENT = `(() => {
  const P = window.__perf = {
    nav: performance.now(), longtasks: [], ws: { msgs: 0, bytes: 0, sockets: 0, recs: [] },
    input: { down: 0, up: 0, key: 0, keyCount: 0 }, timerLateness: [], echoes: {}, echoSeq: 0,
    marker: null, markerArrival: null, outs: {},
  };
  try {
    new PerformanceObserver((list) => { for (const e of list.getEntries()) P.longtasks.push({ t: e.startTime, d: e.duration }); }).observe({ entryTypes: ['longtask'] });
    P.longtaskSupported = true;
  } catch { P.longtaskSupported = false; }
  const OWS = window.WebSocket;
  if (OWS) {
    window.WebSocket = new Proxy(OWS, {
      construct(t, args) {
        const w = Reflect.construct(t, args);
        const rec = { url: String(args[0]).replace(/^ws(s?):\\/\\/[^/]+/, ''), n: 0, bytes: 0, create: performance.now(), open: null };
        P.ws.recs.push(rec); P.ws.sockets++;
        w.addEventListener('open', () => { rec.open = performance.now(); });
        w.addEventListener('message', (e) => {
          const d = e.data;
          const b = typeof d === 'string' ? d.length : (d.byteLength || 0);
          if (rec.first == null) rec.first = performance.now();
          rec.n++; rec.bytes += b; P.ws.msgs++; P.ws.bytes += b;
          // perf_storm: output latency is measured from the page receiving the
          // bytes to the renderer drawing the marker row. Only decode while a
          // marker is armed (one short window per sample).
          if (P.marker && !P.markerArrival && typeof d !== 'string') {
            let s = '';
            try { s = new TextDecoder().decode(d); } catch { s = ''; }
            rec.tail = ((rec.tail || '') + s).slice(-512);
            if (rec.tail.includes(P.marker)) P.markerArrival = { marker: P.marker, t: performance.now(), url: rec.url };
          }
        });
        return w;
      },
    });
  }
  // N4: every time the terminal area's loading notice («正在读取终端…») is
  // inserted. A switch sample counts it when it lands after the click.
  P.notice = { n: 0, at: 0 };
  new MutationObserver((list) => {
    for (const m of list) for (const n of m.addedNodes) {
      if (n.nodeType === 1 && (n.matches('.ws-notice') || n.querySelector('.ws-notice'))) { P.notice.n++; P.notice.at = performance.now(); }
    }
  }).observe(document, { childList: true, subtree: true });
  addEventListener('pointerdown', () => { P.input.down = performance.now(); }, true);
  // N7: frames from pointerdown until a condition holds, polled from a rAF
  // chain the listener itself starts (a waiter started by a separate
  // evaluate can run after the press and misses its first frame).
  P.press = null; // { cond, arg } armed by the bench, then { ..., ms }
  addEventListener('pointerdown', () => {
    const w = P.press;
    if (!w || w.armed !== true) return;
    w.armed = false;
    const t0 = performance.now();
    const step = () => {
      let ok = false; try { ok = !!C[w.cond](w.arg); } catch { ok = false; }
      if (ok) { w.ms = performance.now() - t0; return; }
      if (performance.now() - t0 > 5000) { w.ms = null; return; }
      requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  }, true);
  addEventListener('pointerup', () => { P.input.up = performance.now(); }, true);
  addEventListener('keydown', () => { P.input.key = performance.now(); P.input.keyCount++; }, true);
  P.keys = [];
  addEventListener('keydown', (e) => { if (P.keys.length < 30) P.keys.push({ key: e.key, code: e.code, ctrl: e.ctrlKey, shift: e.shiftKey, alt: e.altKey, meta: e.metaKey, target: (e.target?.className || e.target?.tagName || '').toString().slice(0, 30) }); }, true);
  addEventListener('keydown', (e) => { const k = P.keys[P.keys.length - 1]; if (k && k.key === e.key) k.prevented = e.defaultPrevented; });

  // The page runs under a CSP without 'unsafe-eval', so conditions are a
  // fixed registry, never generated code. Args are plain JSON values.
  const paneCount = () => document.querySelectorAll('.term-tabview:not([hidden]) .pane[data-term]').length;
  const tabCount = () => document.querySelectorAll('.tab[data-tab]').length;
  const drawerPane = () => document.querySelector('.agent-session-pane');
  const browserPanes = () => [...document.querySelectorAll('.pane[data-pane]')].filter((e) => (e.dataset.pane || '').startsWith('browser:'));
  const C = P.C = {
    ready: () => document.documentElement.dataset.ready === '1',
    sbRow: () => !!document.querySelector('#sidebar [role=treeitem]'),
    row: () => !!document.querySelector('.agent-row'),
    // OR-014 first badges: the Agent lists of n workspaces have arrived and
    // their sidebar rows show the Agent count
    badges: (n) => [...__loom.app.agentsByWs.values()].filter((l) => l.length).length >= n && document.querySelectorAll('.ws-row .count-pill').length >= n,
    pane: () => [...document.querySelectorAll('.pane[data-term] .xterm-helper-textarea')].some((t) => !!t.offsetParent),
    focus: () => !!document.activeElement?.classList?.contains('xterm-helper-textarea'),
    palette: () => !!document.querySelector('.palette'),
    noPalette: () => !document.querySelector('.palette'),
    settings: () => !!document.querySelector('#settings:not([hidden]) .settings-tab'),
    roles: () => !!document.querySelector('#settings:not([hidden]) .role-table'),
    settingsHidden: () => !!document.getElementById('settings')?.hidden,
    sessionDialog: () => !!document.querySelector('.dialog .session-list'),
    sessionRow: () => !!document.querySelector('.dialog .session-row') || !!document.querySelector('.dialog .session-list .none'),
    noDialog: () => !document.querySelector('.dialog'),
    drawer: () => { const p = drawerPane(); return !!p && !!p.offsetParent; },
    noDrawer: () => { const p = drawerPane(); return !p || !p.offsetParent; },
    browser: () => browserPanes().some((e) => !!e.offsetParent),
    noBrowser: () => !browserPanes().some((e) => !!e.offsetParent),
    panes: paneCount,
    paneGt: (n) => paneCount() > n,
    paneGtFocus: (n) => paneCount() > n && C.focus(),
    paneEq: (n) => paneCount() === n,
    tabs: tabCount,
    tabGt: (n) => tabCount() > n,
    tabGtFocus: (n) => tabCount() > n && C.focus(),
    tabEq: (n) => tabCount() === n,
    wsPane: (id) => __loom.app.wsId === id && C.pane(),
    // N7: the pressed Agent row is the sidebar's current row.
    rowCurrent: (id) => document.querySelector('.agent-row[data-id="agent:' + id + '"]')?.getAttribute('aria-selected') === 'true',
    agentFocused: (a) => __loom.app.wsId === a[1] && document.activeElement?.closest?.('[data-pane]')?.dataset.pane === 'terminal:' + a[0],
    tabSelected: (id) => !!document.querySelector('.tab[data-tab="' + id + '"][aria-selected="true"]') && C.pane(),
    bufferHasAny: (m) => __loom.term.allPanes().some((p) => p.term && P.bufferText(p.term, 200).replace(/\\n/g, '').includes(m)),
    focusedTerm: (id) => document.activeElement?.closest?.('.pane[data-term]')?.dataset.term === id,
    // Typing reaches the PTY: workspace current, keyboard focus in a terminal
    // whose io stream is open and has replayed its snapshot.
    inputReady: (id) => {
      if (__loom.app.wsId !== id || !C.focus()) return false;
      const t = document.activeElement.closest('.pane[data-term]')?.dataset.term;
      const p = t && __loom.term.paneOf(t);
      return !!p && p.sock?.state === 'open' && !p.syncing;
    },
    // The same for a pane that was not there before (new terminal, split; N8).
    newPaneReady: (oldKeys) => {
      if (!C.focus()) return false;
      const t = document.activeElement.closest('.pane[data-term]')?.dataset.term;
      const p = t && __loom.term.paneOf(t);
      return !!p && !oldKeys.includes(p.key) && p.sock?.state === 'open' && !p.syncing;
    },
  };
  // Boot timeline (cap_gates B2): from navigation, one UI signature per frame,
  // stored only when it changes. It names what a first paint can get wrong
  // before /api/health answers: the editor column and its button, the ext
  // marker, the status bar's item set, and the loading/empty notices.
  const shown = (el) => !!el && !!el.offsetParent && el.getBoundingClientRect().width > 0;
  P.bootSig = () => {
    const sb = document.getElementById('statusbar');
    return {
      sbRow: !!document.querySelector('#sidebar [role=treeitem]'),
      term: [...document.querySelectorAll('.pane[data-term] .xterm-screen')].some(shown),
      code: shown(document.getElementById('code')),
      codeBtn: shown(document.querySelector('.tabbar .tools [aria-label="VS Code"]')),
      ext: document.documentElement.dataset.ext || '',
      status: sb ? [...sb.querySelectorAll('.sb-item')].map((e) => e.dataset.key || e.className).join('|') : '',
      loading: !!document.querySelector('.ws-notice'),
    };
  };
  P.boot = { changes: [], on: true };
  const bootStep = () => {
    if (!P.boot.on) return;
    let sig = null; try { sig = P.bootSig(); } catch { sig = null; }
    const key = sig && JSON.stringify(sig);
    if (key && key !== P.boot.last) { P.boot.last = key; if (P.boot.changes.length < 400) P.boot.changes.push({ t: Math.round(performance.now() - P.nav), sig }); }
    requestAnimationFrame(bootStep);
  };
  requestAnimationFrame(bootStep);
  P.waitCond = (name, arg, timeout, since) => new Promise((res) => {
    const t0 = since ?? performance.now(); const fn = C[name];
    if (!fn) return res(null);
    const step = () => {
      let ok = false; try { ok = !!fn(arg); } catch { ok = false; }
      if (ok) return res(performance.now() - t0);
      if (performance.now() - t0 > timeout) return res(null);
      requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  });
  P.lastWait = null;
  P.waitAfterInput = (kind, name, arg, timeout, after) => new Promise((res) => {
    const start = performance.now(); const fn = C[name];
    if (!fn) return res(null);
    const step = () => {
      const inp = P.input[kind];
      P.lastWait = { kind, name, inp, after, started: start, now: performance.now(), settleMs: performance.now() - inp };
      if (inp >= after && inp > 0) {
        let ok = false; try { ok = !!fn(arg); } catch { ok = false; }
        if (ok) return res(performance.now() - inp);
      }
      if (performance.now() - start > timeout) return res(null);
      requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  });
  P.longtasksIn = (a, b) => P.longtasks.filter((x) => x.t >= a && x.t < b);
  P.reset = () => {
    P.longtasks.length = 0; P.ws.msgs = 0; P.ws.bytes = 0;
    for (const r of P.ws.recs) { r.n = 0; r.bytes = 0; }
    P.timerLateness.length = 0;
  };
  P.startTimers = () => {
    P.timerLateness.length = 0; P.timerOn = true;
    let exp = performance.now() + 20;
    const tick = () => {
      const n = performance.now(); P.timerLateness.push(Math.max(0, n - exp)); exp = n + 20;
      if (P.timerOn) setTimeout(tick, 20);
    };
    setTimeout(tick, 20);
  };
  P.stopTimers = () => { P.timerOn = false; return P.timerLateness.slice(); };
  P.frameWindow = (ms) => new Promise((res) => {
    const deltas = []; let last = 0; const t0 = performance.now();
    const f = (now) => { if (last) deltas.push(now - last); last = now; if (now - t0 < ms) requestAnimationFrame(f); else res(deltas); };
    requestAnimationFrame(f);
  });
  P.bufferText = (term, rows) => {
    const b = term.buffer.active; const y = b.baseY + b.cursorY; let s = '';
    for (let i = Math.max(0, y - (rows || 6)); i <= y; i++) s += (b.getLine(i)?.translateToString(true) || '') + '\\n';
    return s;
  };
  P.count = (s, ch) => { let n = 0; for (const c of s) if (c === ch) n++; return n; };
  P.echoPrepare = (termId, ch) => {
    const pane = (__loom.term.paneOf && __loom.term.paneOf(termId)) || __loom.term.allPanes().find((p) => p.kind === 'terminal' && (p.id === termId || p.key === 'terminal:' + termId));
    if (!pane || !pane.term) return { error: 'terminal pane not found' };
    if (pane.term.cols < 20) return { error: 'terminal too narrow: ' + pane.term.cols + ' cols' };
    // The caller focused this terminal and waited for it; focusing again here
    // re-renders its tab and drops the textarea for a frame.
    const activeTerm = document.activeElement?.closest?.('.pane[data-term]')?.dataset.term || null;
    if (activeTerm !== termId) return { error: 'focus is on ' + (activeTerm || 'no terminal') + ', want ' + termId };
    const term = pane.term;
    const before = P.bufferText(term, 12).replace(/\\n/g, '').includes(ch);
    const token = ++P.echoSeq;
    const e = { token, t0: null, at: null, timeout: false, before, termId, ch };
    P.echoes[token] = e;
    const kd = () => { e.t0 = performance.now(); }; // measure the last typed character
    addEventListener('keydown', kd, true);
    let sub = null;
    const fin = (ms) => {
      if (e.at != null || e.timeout) return;
      e.at = ms;
      try { sub?.dispose(); } catch {}
      removeEventListener('keydown', kd, true);
    };
    const check = () => {
      if (e.t0 == null) return false;
      if (!P.bufferText(term, 12).replace(/\\n/g, '').includes(ch)) return false;
      requestAnimationFrame(() => fin(performance.now() - e.t0));
      return true;
    };
    try { sub = term.onWriteParsed(() => { check(); }); } catch {}
    const start = performance.now();
    const poll = () => {
      check();
      if (e.at != null || e.timeout) return;
      if (performance.now() - start > 6000) {
        e.timeout = true;
        e.diag = { active: document.activeElement?.className || document.activeElement?.tagName, activeTerm: document.activeElement?.closest?.('.pane[data-term]')?.dataset.term || null, focusedPane: __loom.term.focusedPane?.()?.key || null, keys: P.input.keyCount, text: P.bufferText(term, 4), termId, ch };
        try { sub?.dispose(); } catch {} removeEventListener('keydown', kd, true); return;
      }
      requestAnimationFrame(poll);
    };
    poll();
    return { token, before };
  };
  P.echoResult = (token) => new Promise((res) => {
    const e = P.echoes[token];
    const start = performance.now();
    const step = () => {
      if (e.at != null) return res({ ms: e.at, timeout: false });
      if (e.timeout) return res({ ms: null, timeout: true, diag: e.diag });
      if (performance.now() - start > 7000) return res({ ms: null, timeout: true });
      setTimeout(step, 5);
    };
    step();
  });
  // Output latency: the marker is echoed by the terminal's own line discipline,
  // so its bytes take the normal PTY → ptyd → WebSocket path. arrival is
  // stamped in the WebSocket listener above, parsed when xterm reports the
  // write, painted when the renderer draws the row that holds it.
  P.outLatencyPrepare = (termId, marker) => {
    const pane = (__loom.term.paneOf && __loom.term.paneOf(termId)) || __loom.term.allPanes().find((p) => p.kind === 'terminal' && (p.id === termId || p.key === 'terminal:' + termId));
    if (!pane || !pane.term) return { error: 'terminal pane not found' };
    if (!pane.el.offsetParent) return { error: 'terminal not on screen' };
    const term = pane.term;
    const e = { marker, parsed: null, painted: null, offs: [] };
    P.marker = marker; P.markerArrival = null; P.outs[marker] = e;
    const has = () => P.bufferText(term, 60).replace(/\\n/g, '').includes(marker);
    e.offs.push(term.onWriteParsed(() => {
      if (e.parsed != null || !has()) return;
      e.parsed = performance.now();
      // WebKit's renderer does not always expose the dirty range through
      // onRender; the next animation frame is the frame the row is drawn in.
      requestAnimationFrame(() => { if (e.painted == null) e.painted = performance.now(); });
    }));
    e.offs.push(term.onRender(({ start, end }) => {
      if (e.painted != null || e.parsed == null) return;
      const b = term.buffer.active;
      for (let i = b.baseY; i < b.baseY + term.rows; i++) {
        if ((b.getLine(i)?.translateToString(true) || '').includes(marker)) {
          const row = i - b.baseY;
          if (row >= start && row <= end) e.painted = performance.now();
          break;
        }
      }
    }));
    return { token: marker, before: has() };
  };
  P.outLatencyClear = (marker) => {
    const e = P.outs[marker];
    if (e) for (const off of e.offs) { try { off.dispose(); } catch {} }
    delete P.outs[marker];
    if (P.marker === marker) P.marker = null;
  };
  P.outLatencyResult = (marker) => new Promise((res) => {
    const e = P.outs[marker];
    const start = performance.now();
    const done = (timeout) => {
      const arrival = P.markerArrival?.marker === marker ? P.markerArrival.t : null;
      P.outLatencyClear(marker);
      res({
        marker, arrival, parsed: e.parsed, painted: e.painted, timeout,
        parseMs: arrival != null && e.parsed != null ? e.parsed - arrival : null,
        paintMs: e.parsed != null && e.painted != null ? e.painted - e.parsed : null,
        ms: arrival != null && e.painted != null ? e.painted - arrival : null,
      });
    };
    const step = () => {
      if (e.painted != null && P.markerArrival?.marker === marker) return done(false);
      if (performance.now() - start > 4000) return done(true);
      setTimeout(step, 5);
    };
    step();
  });
  P.dom = () => document.getElementsByTagName('*').length;
  P.heap = () => (performance.memory ? { used: performance.memory.usedJSHeapSize, total: performance.memory.totalJSHeapSize } : null);
})();`;

// ---------------------------------------------------------------- boot probe
// Installed (with INSTRUMENT) only on warm-start pages. From document start it
// stamps the first moment each startup milestone is on screen, and records
// what a user would see flash by on the way: loading/empty texts, sidebar
// rows, tabs and panes removed after they were shown, focus moves, layout
// shift. Every time is performance.now(), i.e. ms since navigation start.
// It only reads the page; the WebSocket records come from INSTRUMENT.
function bootProbe() {
  const B = window.__boot = {
    marks: {}, texts: [], removed: { rows: 0, tabs: 0, panes: 0 }, paneGone: 0,
    focus: [], cls: null, stopped: false,
  };
  const now = () => performance.now();
  const mark = (k, t = now()) => { if (B.marks[k] == null) B.marks[k] = t; };
  try {
    new PerformanceObserver((l) => { for (const e of l.getEntries()) mark(e.name, e.startTime); }).observe({ type: 'paint', buffered: true });
  } catch { /* no paint timing */ }
  // WebKit has no layout-shift entries (observe() ignores the type silently).
  if (PerformanceObserver.supportedEntryTypes?.includes('layout-shift')) {
    B.cls = 0;
    new PerformanceObserver((l) => { for (const e of l.getEntries()) if (!e.hadRecentInput) B.cls += e.value; }).observe({ type: 'layout-shift', buffered: true });
  }
  // A loading or empty text that appeared at all. Classes first (the terminal
  // area's notice, sidebar/context empty states), then any added text that
  // reads like a wait.
  const NOTICE = '.ws-notice, .sb-empty, .ctx-empty:not(.ws-state), .project-empty'; // .ws-state is the notice's own body
  const WAIT = /正在|加载|读取|连接中|等待|暂无|同步中/;
  const seenText = new Set();
  const noteText = (kind, text) => {
    text = (text || '').replace(/\s+/g, ' ').trim().slice(0, 80);
    const key = kind + '|' + text;
    if (!text || seenText.has(key)) return;
    seenText.add(key);
    B.texts.push({ t: Math.round(now()), kind, text });
  };
  const added = (n) => {
    if (n.nodeType === 3) { if (WAIT.test(n.data)) noteText('text', n.data); return; }
    if (n.nodeType !== 1) return;
    const hits = n.matches(NOTICE) ? [n] : [...n.querySelectorAll(NOTICE)];
    for (const e of hits) noteText(e.className.split(' ')[0], e.textContent);
    if (!hits.length && n.closest && !n.closest('.xterm') && WAIT.test(n.textContent || '') && (n.textContent || '').length < 200) noteText('text', n.textContent);
  };
  // Removal of something already shown. A pane that is still detached on the
  // next frame was missing from at least one painted frame.
  const removed = (n) => {
    if (n.nodeType !== 1) return;
    const count = (sel, k) => { const c = (n.matches(sel) ? 1 : 0) + n.querySelectorAll(sel).length; B.removed[k] += c; return c; };
    count('.t-row', 'rows');
    count('.tab[data-tab]', 'tabs');
    if (count('.pane[data-term]', 'panes')) {
      const panes = n.matches('.pane[data-term]') ? [n] : [...n.querySelectorAll('.pane[data-term]')];
      requestAnimationFrame(() => { for (const p of panes) if (!p.isConnected && !document.querySelector(`.pane[data-term="${CSS.escape(p.dataset.term)}"]`)) B.paneGone++; });
    }
  };
  const mo = new MutationObserver((recs) => {
    if (B.stopped) return;
    for (const r of recs) {
      if (r.type === 'characterData') { if (WAIT.test(r.target.data || '')) noteText('text', r.target.data); continue; }
      for (const n of r.addedNodes) added(n);
      for (const n of r.removedNodes) removed(n);
    }
  });
  mo.observe(document, { childList: true, subtree: true, characterData: true });
  let lastFocus = null;
  const visible = (e) => !!e && !!e.offsetParent;
  const visiblePanes = () => [...document.querySelectorAll('.term-tabview:not([hidden]) .pane[data-term]')].filter(visible);
  const ioOpen = (id) => (window.__perf?.ws.recs || []).some((r) => r.open != null && r.url.startsWith(`/api/terminals/${encodeURIComponent(id)}/io`));
  const hasText = (id) => {
    const p = window.__loom?.term?.paneOf?.(id);
    const b = p?.term?.buffer?.active;
    if (!b) return false;
    for (let i = b.viewportY; i < b.viewportY + p.term.rows; i++) if ((b.getLine(i)?.translateToString(true) || '').trim()) return true;
    return false;
  };
  const step = () => {
    if (B.stopped) return;
    const t = now();
    if (document.body) mark('frame', t);
    const a = document.activeElement;
    if (a !== lastFocus) { lastFocus = a; B.focus.push({ t: Math.round(t), el: a ? (a.className || a.tagName || '').toString().slice(0, 40) : null }); }
    if (document.querySelector('#sidebar .t-row')) mark('row', t);
    const panes = visiblePanes();
    if (panes.length) mark('pane', t);
    if (panes.some((p) => hasText(p.dataset.term))) mark('content', t);
    if (panes.some((p) => ioOpen(p.dataset.term) && visible(p.querySelector('.xterm-helper-textarea')))) mark('interactive', t);
    const L = window.__loom;
    if (L && document.documentElement.dataset.ready === '1' && panes.length && panes.every((p) => ioOpen(p.dataset.term))) {
      // OR-014: one "agents" feed of the window socket carries every
      // workspace's Agent events (no per-workspace /api/agents/events).
      const allEvents = L.app.workspaces.length > 0 && (L.events?.().feeds || []).some((f) => f.src === 'agents' && f.state === 'open');
      const allAgents = L.app.workspaces.every((w) => L.app.agentsByWs.has(w.id));
      const unknown = document.querySelector('#sidebar .agent-row:not(.unmanaged) .st.unknown');
      if (allEvents && allAgents && !unknown) mark('live', t);
    }
    // The visible editor frame finished loading (its skeleton is gone).
    const frame = document.querySelector('.code-frame:not([hidden])');
    if (frame && frame.querySelector('iframe') && !frame.querySelector('.skeleton') && visible(frame)) mark('editor', t);
    requestAnimationFrame(step);
  };
  requestAnimationFrame(step);
  B.stop = () => { B.stopped = true; mo.disconnect(); };
}

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) if (fs.existsSync(c)) { const m = await import(pathToFileURL(c).href); return m.default?.chromium ? m.default : m; }
  const { createRequire } = await import('node:module');
  return createRequire(import.meta.url)('playwright-core');
}
const pw = await loadPlaywright();

async function launch(engine) {
  if (engine === 'webkit') return pw.webkit.launch({ headless: true, timeout: 60000 });
  return pw.chromium.launch({ executablePath: CHROMIUM, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'] });
}

// ---------------------------------------------------------------- proxies
function startProxy(net) {
  if (net === '0' && !HOLD_HEALTH) return null;
  const args = [path.join(DIR, 'delay-proxy.mjs'), '--target', `127.0.0.1:${PORT}`];
  if (HOLD_HEALTH) args.push('--hold', `/api/health=${HOLD_HEALTH}`);
  if (net === '0') args.push('--rtt', '0');
  else if (net === '85') args.push('--rtt', '85');
  else if (net === 'jitter') args.push('--rtt-min', '40', '--rtt-max', '280');
  else {
    const n = Number(net);
    if (!Number.isFinite(n) || n < 0) throw new Error('unknown net model: ' + net);
    args.push('--rtt', String(n));
  }
  const p = spawn(process.execPath, args, { stdio: ['ignore', 'pipe', 'inherit'] });
  return new Promise((resolve, reject) => {
    let buf = '';
    p.stdout.on('data', (d) => {
      buf += d;
      const m = buf.match(/\{"proxy":"([^"]+)".*\}/);
      if (m) resolve({ proc: p, addr: 'http://' + m[1], stop: () => { try { p.kill('SIGTERM'); } catch {} } });
    });
    p.on('exit', (c) => reject(new Error('proxy exited ' + c)));
    setTimeout(() => reject(new Error('proxy did not start')), 10000);
  });
}

// ---------------------------------------------------------------- page helpers
async function measureCommand(page, id, cond, arg = null, timeout = 20000) {
  return page.evaluate(([id, cond, arg, timeout]) => {
    const P = window.__perf;
    const dispatched = window.loom.command(id);
    if (!dispatched) return { ms: null, dispatched: false };
    return P.waitCond(cond, arg, timeout).then((ms) => ({ ms, dispatched: true }));
  }, [id, cond, arg, timeout]);
}

async function clickAndMeasure(page, sel, cond, arg = null, { hold = 120, timeout = 20000, press = null } = {}) {
  const box = await page.evaluate((sel) => {
    const e = document.querySelector(sel);
    if (!e) return null;
    e.scrollIntoView({ block: 'nearest' });
    // The strip may have scrolled this frame; measure after layout settles so
    // the pointer lands on the node the user would see.
    return new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => {
      if (!e.isConnected) return resolve(null);
      const b = e.getBoundingClientRect();
      if (!b.width || !b.height) return resolve(null);
      resolve({ x: b.x + Math.min(80, b.width / 2), y: b.y + b.height / 2 });
    })));
  }, sel).catch(() => null);
  if (!box) return { ms: null, error: 'element not visible: ' + sel };
  await page.mouse.move(box.x, box.y);
  // Capture the clock before the press: input events may be processed before
  // the evaluate below returns under load, and their timestamp is the one we
  // measure from. with `>=`, a fast click is not mistaken for a stale one.
  const start = await page.evaluate(() => performance.now());
  const p = page.evaluate(([cond, arg, timeout, start]) => window.__perf.waitAfterInput('up', cond, arg, timeout, start), [cond, arg, timeout, start]);
  // press: [cond, arg] timed from pointerdown (what the press itself shows).
  if (press) await page.evaluate(([cond, arg]) => { window.__perf.press = { cond, arg, armed: true, ms: undefined }; }, press);
  await page.mouse.down();
  await sleep(hold);
  await page.mouse.up();
  const ms = await p;
  const pressMs = press ? await page.evaluate(() => new Promise((res) => {
    const end = performance.now() + 6000;
    const step = () => { const w = window.__perf.press; if (w.ms !== undefined || performance.now() > end) res(w.ms ?? null); else setTimeout(step, 20); };
    step();
  })) : undefined;
  return { ms, ...(press ? { pressMs } : {}), error: ms == null ? 'condition not met: ' + cond.slice(0, 80) : null };
}

async function clickCenter(page, sel, { hold = 60 } = {}) {
  const box = await page.evaluate((sel) => {
    const e = document.querySelector(sel);
    if (!e) return null;
    const b = e.getBoundingClientRect();
    if (!b.width || !b.height) return null;
    return { x: b.x + b.width / 2, y: b.y + b.height / 2 };
  }, sel).catch(() => null);
  if (!box) return false;
  await page.mouse.move(box.x, box.y);
  await page.mouse.down();
  await sleep(hold);
  await page.mouse.up();
  return true;
}

async function settle(page) {
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
}

// Put the page back on a known workspace/context without timing it. The
// measured click below is the user's, not this setup.
async function ensureWs(page, wsId, ctx) {
  await page.evaluate(([ws, ctx]) => __loom.switchWorkspace(ws, ctx), [wsId, ctx]);
  await waitCond(page, 'wsPane', wsId, 15000);
  await settle(page);
}

// Close exactly the pane a split/new-terminal created, whatever got focus.
async function closeNewPane(page, beforeKeys) {
  return page.evaluate(async (before) => {
    const set = new Set(before);
    const p = __loom.term.allPanes().find((x) => !set.has(x.key));
    if (!p) return false;
    __loom.term.revealPane(p.key, { focus: true });
    // The user's close action asks before ending a live terminal; the bench
    // cleanup must not leave that dialog open (it would swallow every later
    // key and pin focus to BODY).
    await __loom.term.closePane(p.key, { ask: false });
    return true;
  }, beforeKeys);
}

async function paneKeys(page) {
  return page.evaluate(() => __loom.term.allPanes().map((p) => p.key));
}

async function focusTerminal(page, id) {
  const ok = await page.evaluate((id) => __loom.term.focusTerminal(id), id);
  const ms = await waitCond(page, 'focusedTerm', id, 5000);
  await settle(page);
  return { ok, focused: ms != null };
}

async function waitCond(page, name, arg = null, timeout = 20000) {
  return page.evaluate(([name, arg, timeout]) => window.__perf.waitCond(name, arg, timeout), [name, arg, timeout]);
}

async function counter(page, name) {
  return page.evaluate((n) => __loom.perf.snapshot()[n] || 0, name);
}

// Inclusive CPU per source file: a sample counts once for every file on its
// stack, so "sidebar.js" is everything the sidebar's own functions called.
function inclusiveByFile(profile) {
  const nodes = new Map((profile.nodes || []).map((n) => [n.id, n]));
  const parent = new Map();
  for (const n of profile.nodes || []) for (const c of n.children || []) parent.set(c, n.id);
  const filesOf = new Map();
  const files = (id) => {
    if (filesOf.has(id)) return filesOf.get(id);
    const set = new Set(id === undefined ? [] : files(parent.get(id)));
    const url = nodes.get(id)?.callFrame?.url || '';
    const f = url.split('?')[0].split('/').pop();
    if (f) set.add(f);
    filesOf.set(id, set);
    return set;
  };
  const us = new Map();
  const deltas = profile.timeDeltas || [];
  (profile.samples || []).forEach((id, i) => { for (const f of files(id)) us.set(f, (us.get(f) || 0) + (deltas[i] || 0)); });
  return Object.fromEntries([...us].filter(([, v]) => v >= 1000).sort((a, b) => b[1] - a[1]).slice(0, 20).map(([k, v]) => [k, r1(v / 1000)]));
}

// One idle window with the Agents streaming: counter rates, frame and timer
// health, and (Chromium) inclusive CPU ms per file.
const cdpOf = new WeakMap();
async function backgroundWindow(page, ms) {
  const chromium = page.context().browser()?.browserType().name() === 'chromium';
  let cdp = cdpOf.get(page);
  if (chromium && !cdp) {
    cdp = await page.context().newCDPSession(page);
    await cdp.send('Profiler.enable');
    await cdp.send('Profiler.setSamplingInterval', { interval: 200 });
    cdpOf.set(page, cdp);
  }
  const c0 = await page.evaluate(() => __loom.perf.snapshot());
  if (cdp) await cdp.send('Profiler.start');
  const w = await page.evaluate((ms) => new Promise((res) => {
    const frames = []; const late = []; let last = 0; const t0 = performance.now();
    let exp = t0 + 20;
    const tick = () => { const n = performance.now(); late.push(Math.max(0, n - exp)); exp = n + 20; if (n - t0 < ms) setTimeout(tick, 20); };
    setTimeout(tick, 20);
    const f = (now) => { if (last) frames.push(now - last); last = now; if (now - t0 < ms) requestAnimationFrame(f); else res({ frames, late }); };
    requestAnimationFrame(f);
  }), ms);
  const prof = cdp ? (await cdp.send('Profiler.stop')).profile : null;
  const c1 = await page.evaluate(() => __loom.perf.snapshot());
  const rate = (k) => r1(((c1[k] || 0) - (c0[k] || 0)) / (ms / 1000));
  const keys = ['render.sidebar', 'patch.same', 'patch.kept', 'patch.swapped', 'patch.removed', 'browser.mutation', 'browser.flushFrames', 'terminal.webglLost'];
  const mean = w.frames.length ? w.frames.reduce((a, b) => a + b, 0) / w.frames.length : null;
  return {
    ms, perSec: Object.fromEntries(keys.map((k) => [k, rate(k)])),
    fps: r1(mean ? 1000 / mean : null), frameP95: r1(q(w.frames, 0.95)), dropped: w.frames.filter((x) => x > 25).length,
    timerP50: r1(q(w.late, 0.5)), timerP95: r1(q(w.late, 0.95)),
    cpuMsByFile: prof ? inclusiveByFile(prof) : null,
  };
}

// ---------------------------------------------------------------- interactions
async function openInteractPage(browser, base) {
  const ctx = await browser.newContext({ viewport: { width: 1600, height: 1000 } });
  const page = await ctx.newPage();
  await page.addInitScript(INSTRUMENT);
  await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
  if ((await waitCond(page, 'ready', null, 90000)) == null) throw new Error('page not ready');
  await waitCond(page, 'row', null, 90000);
  await waitCond(page, 'pane', null, 30000);
  await settle(page);
  return { ctx, page };
}

async function coldSamples(browser, base, n) {
  const out = [];
  const newCtx = () => browser.newContext({ viewport: { width: 1600, height: 1000 } });
  const warm = WARM ? await newCtx() : null;
  if (warm) {
    const page = await warm.newPage();
    await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 90000 });
    await sleep(1500);
    await page.close();
  }
  for (let i = 0; i < n; i++) {
    const ctx = warm || await newCtx();
    const page = await ctx.newPage();
    await page.addInitScript(INSTRUMENT);
    const t0 = Date.now();
    try {
      await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
      const r = await page.evaluate(() => {
        const P = window.__perf;
        const since = performance.now();
        return (async () => {
          // watched from the start, alongside the others
          const badgesP = P.waitCond('badges', 3, 60000, P.nav);
          const ready = await P.waitCond('ready', null, 90000, P.nav);
          const row = await P.waitCond('row', null, 90000, P.nav);
          let interactive = await P.waitCond('pane', null, 60000, P.nav);
          if (interactive != null) {
            __loom.term.focusCurrent();
            const f = await P.waitCond('focus', null, 5000);
            if (f != null) interactive = performance.now() - P.nav;
          }
          const badges = await badgesP;
          // Keep sampling a while after the first full screen: a late health
          // answer that changes the screen shows up as a change here.
          const healthIn = () => performance.getEntriesByType('resource').some((e) => e.name.includes('/api/health'));
          for (let t = 0; t < 100 && !healthIn(); t++) await new Promise((r) => setTimeout(r, 100));
          await new Promise((r) => setTimeout(r, 1500));
          P.boot.on = false;
          const sbRow = P.boot.changes.find((c) => c.sig.sbRow)?.t ?? null;
          const term = P.boot.changes.find((c) => c.sig.term)?.t ?? null;
          // The boot read is the first health request the page issued.
          const health = performance.getEntriesByType('resource').filter((e) => e.name.includes('/api/health')).sort((x, y) => x.startTime - y.startTime)[0];
          const ws = P.ws.recs.map((w) => ({ url: w.url, create: Math.round(w.create - P.nav), open: w.open == null ? null : Math.round(w.open - P.nav), first: w.first == null ? null : Math.round(w.first - P.nav) }));
          const nv = performance.getEntriesByType('navigation')[0];
          const navT = nv && { responseStart: Math.round(nv.responseStart), responseEnd: Math.round(nv.responseEnd), domInteractive: Math.round(nv.domInteractive), domContentLoaded: Math.round(nv.domContentLoadedEventEnd), transfer: nv.transferSize };
          return { readyMs: ready, rowMs: row, badgesMs: badges, interactiveMs: interactive, sbRowMs: sbRow, termMs: term, navT,
            healthEndMs: health ? Math.round(health.responseEnd) : null, boot: P.boot.changes, ws, http: performance.getEntriesByType('resource').map((e) => ({ t: e.initiatorType, d: Math.round(e.duration), s: Math.round(e.startTime), b: e.transferSize || e.encodedBodySize || 0, ...(e.name.includes('/api/') ? { n: new URL(e.name).pathname, e: Math.round(e.responseEnd) } : {}) })) };
        })();
      });
      out.push({ ok: r.readyMs != null, wall: Date.now() - t0, ...r });
    } catch (e) {
      out.push({ ok: false, error: e.message.split('\n')[0] });
    } finally {
      await (warm ? page.close() : ctx.close()).catch(() => {});
    }
    if ((i + 1) % 10 === 0) say(`  cold ${i + 1}/${n}`);
  }
  await warm?.close().catch(() => {});
  return out;
}

function lateFlips(samples) {
  const out = { code: 0, codeBtn: 0, ext: 0, status: 0, loading: 0, samplesWithAny: 0 };
  for (const s of samples) {
    const ch = s.boot || [];
    const i = ch.findIndex((c) => c.sig.sbRow && c.sig.term);
    if (i < 0) continue;
    let any = false;
    for (let k = i + 1; k < ch.length; k++) {
      for (const f of ['code', 'codeBtn', 'ext', 'status', 'loading']) if (ch[k].sig[f] !== ch[k - 1].sig[f]) { out[f]++; any = true; }
    }
    if (any) out.samplesWithAny++;
  }
  return out;
}

// D59: the first visit of a workspace with 8 tabs on a fresh page, and a tab
// opened the moment the visible screen appears (the background connections
// are still running). Every load measures one tab: the 3rd and the 4th
// alternate. firstVisit is the click -> visible screen of the same switch.
async function tabWindowSamples(browser, base, n, clickAt = null) {
  const key = (idx) => (clickAt == null ? 'tab' : 'tabAt') + (idx + 1);
  const out = clickAt == null ? { firstVisit: [], tab3: [], tab4: [] } : { tabAt3: [], tabAt4: [], tabAtAbs3: [], tabAtAbs4: [] };
  for (let i = 0; i < n; i++) {
    const idx = i % 2 === 0 ? 2 : 3;
    const ctx = await browser.newContext({ viewport: { width: 1600, height: 1000 } });
    const page = await ctx.newPage();
    await page.addInitScript(INSTRUMENT);
    try {
      await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
      if ((await waitCond(page, 'ready', null, 90000)) == null) throw new Error('page not ready');
      if ((await waitCond(page, 'wsPane', fixture.wsA, 60000)) == null) throw new Error('workspace A not shown');
      // The editor pane would add its own sockets to the switch; the probe
      // this reproduces (e2e-term-connect.mjs --probe) closes it too.
      await page.evaluate(() => { const b = document.querySelector('.tabbar .tools [aria-label="VS Code"]'); if (b && b.getAttribute('aria-pressed') === 'true') b.click(); });
      // Start from a page whose own connections are done.
      await page.evaluate(() => new Promise((res) => {
        const t0 = performance.now();
        const tick = () => {
          const ps = __loom.term.allPanes();
          const c = __loom.term.backgroundConnections?.();
          if ((ps.length && ps.every((p) => p.sock && p.sock.open && !p.syncing) && (!c || (c.queued === 0 && c.inflight === 0))) || performance.now() - t0 > 20000) res();
          else setTimeout(tick, 25);
        };
        tick();
      }));
      const r = await page.evaluate(([ws, vis, vmark, tgt, tmark, clickAt]) => {
        const paneOf = (id) => __loom.term.paneOf(id) || __loom.term.termPool.get(id);
        const has = (id, m) => { const b = paneOf(id)?.term?.buffer?.active; if (!b) return false; for (let k = b.length - 1; k >= Math.max(0, b.length - 60); k--) if (b.getLine(k)?.translateToString(true).includes(m)) return true; return false; };
        const wait = (id, m, limit = 20000) => new Promise((res) => { const t = performance.now(); const tick = () => { if (has(id, m)) res(performance.now()); else if (performance.now() - t > limit) res(null); else requestAnimationFrame(tick); }; tick(); });
        return (async () => {
          const t0 = performance.now();
          __loom.switchWorkspace(ws);
          const tv = await wait(vis, vmark);
          if (tv == null) return { visible: null };
          if (clickAt != null && performance.now() - t0 < clickAt) await new Promise((r) => setTimeout(r, clickAt - (performance.now() - t0)));
          const t1 = performance.now();
          const sock = paneOf(tgt)?.sock?.state || 'none';
          __loom.term.focusTerminal(tgt);
          const th = await wait(tgt, tmark);
          return { visible: tv - t0, tab: th == null ? null : th - t1, at: t1 - t0, sock };
        })();
      }, [fixture.wsD, fixture.dTerms[0], fixture.dMarks[0], fixture.dTerms[idx], fixture.dMarks[idx], clickAt]);
      const err = r.visible == null ? 'no visible screen' : r.tab == null ? 'tab screen timeout' : null;
      if (clickAt == null) out.firstVisit.push({ ms: r.visible, i });
      else out['tabAtAbs' + (idx + 1)].push({ ms: r.tab == null ? null : r.at + r.tab, visible: r.visible, i, error: err });
      out[key(idx)].push({ ms: r.tab ?? null, at: r.at, sock: r.sock, i, error: err });
      // Leave D on its first tab for the next load's visible screen.
      await page.evaluate((id) => __loom.term.focusTerminal(id), fixture.dTerms[0]);
      await sleep(300);
    } catch (e) {
      out[key(idx)].push({ ms: null, i, error: e.message.split('\n')[0] });
    } finally {
      await ctx.close().catch(() => {});
    }
  }
  return out;
}

// Warm start (backlog row 1, 「缓存命中冷启动」): one browser context keeps
// localStorage and the HTTP cache. One unmeasured load warms both; then n
// window reloads (page.reload) and n app reopens (close the page, open a new
// one at the same URL). Times are ms since the measured navigation started.
const WARM_MARKS = ['frame', 'first-contentful-paint', 'row', 'pane', 'content', 'interactive', 'live', 'editor'];
async function warmSamples(browser, base, n) {
  const ctx = await browser.newContext({ viewport: { width: 1600, height: 1000 } });
  await ctx.addInitScript(INSTRUMENT);
  await ctx.addInitScript(bootProbe);
  const out = { reload: [], reopen: [] };
  const collect = async (page) => page.evaluate(async () => {
    const B = window.__boot;
    const t0 = performance.now();
    while (B.marks.live == null && performance.now() - t0 < 60000) await new Promise((r) => setTimeout(r, 50));
    // Keep watching a little past live: a late replacement still counts.
    await new Promise((r) => setTimeout(r, 1000));
    B.stop();
    const res = performance.getEntriesByType('resource');
    return {
      marks: Object.fromEntries(Object.entries(B.marks).map(([k, v]) => [k, Math.round(v)])),
      texts: B.texts, removed: B.removed, paneGone: B.paneGone, focus: B.focus, cls: B.cls,
      ws: window.__perf.ws.recs.map((w) => ({ url: w.url.replace(/\?.*$/, ''), create: Math.round(w.create), open: w.open == null ? null : Math.round(w.open) })),
      // The editor iframe's own navigation (its subresources are in the
      // frame's timeline, not here) and when it started.
      editor: (() => { const f = res.filter((e) => e.initiatorType === 'iframe'); return { n: f.length, start: f.length ? Math.round(Math.min(...f.map((e) => e.startTime))) : null }; })(),
      http: { n: res.length, cached: res.filter((e) => e.transferSize === 0 && e.decodedBodySize > 0).length, kb: Math.round(res.reduce((a, e) => a + (e.transferSize || 0), 0) / 1024) },
      nav: (() => { const e = performance.getEntriesByType('navigation')[0]; return e ? { transfer: e.transferSize, responseEnd: Math.round(e.responseEnd), domContentLoaded: Math.round(e.domContentLoadedEventEnd) } : null; })(),
      bootWrites: window.__loom?.bootSnapshot?.stats?.() || null,
    };
  });
  let page = await ctx.newPage();
  try {
    await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
    const warm = await collect(page);
    if (warm.marks.live == null) say('  warm: warm-up load never reached live: ' + JSON.stringify(warm.marks));
    // A write-behind store (the boot snapshot from step 1 on) gets its
    // coalescing window before the first measured start.
    // --warm-editor hidden: the measured starts open with the editor column
    // closed (the layout is saved per workspace), the upper bound of what
    // deferring the editor could give the terminal.
    if (WARM_EDITOR === 'hidden') { await page.evaluate(() => window.__loom.bus.emit('toggle-code', false)); await sleep(300); }
    await sleep(2500);
    for (const mode of ['reload', 'reopen']) {
      for (let i = 0; i < n; i++) {
        const t0 = Date.now();
        try {
          if (mode === 'reload') {
            await page.reload({ waitUntil: 'commit', timeout: 120000 });
          } else {
            await page.close();
            page = await ctx.newPage();
            await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
          }
          const r = await collect(page);
          out[mode].push({ ok: r.marks.live != null, wall: Date.now() - t0, ...r });
        } catch (e) {
          out[mode].push({ ok: false, error: e.message.split('\n')[0] });
        }
        if ((i + 1) % 10 === 0) say(`  warm ${mode} ${i + 1}/${n}`);
        await sleep(300);
      }
    }
  } finally {
    await ctx.close().catch(() => {});
  }
  return out;
}

function summarizeWarm(samples) {
  const ok = samples.filter((s) => s.ok);
  const marks = Object.fromEntries(WARM_MARKS.map((k) => [k, stats(ok.map((s) => s.marks[k]))]));
  const sum = (f) => stats(ok.map(f));
  // Which sockets were created before the first visible terminal's io.
  const before = ok.map((s) => {
    const i = s.ws.findIndex((w) => /^\/api\/terminals\/[^/]+\/io/.test(w.url));
    return i < 0 ? null : i;
  });
  const texts = new Map();
  for (const s of ok) for (const t of s.texts) { const k = `${t.kind}: ${t.text}`; texts.set(k, (texts.get(k) || 0) + 1); }
  return {
    n: samples.length, ok: ok.length, failed: samples.length - ok.length,
    marks,
    flash: {
      texts: sum((s) => s.texts.length), rowsRemoved: sum((s) => s.removed.rows), tabsRemoved: sum((s) => s.removed.tabs),
      panesRemoved: sum((s) => s.removed.panes), panesMissingAFrame: sum((s) => s.paneGone), focusMoves: sum((s) => s.focus.length),
      cls: ok.some((s) => s.cls != null) ? sum((s) => s.cls) : null,
      textsSeen: [...texts.entries()].sort((a, b) => b[1] - a[1]).map(([text, count]) => ({ text, count })),
    },
    wsSockets: sum((s) => s.ws.length),
    wsBeforeFirstIo: stats(before),
    wsOrder: ok[0]?.ws.map((w) => w.url.replace(/[0-9a-f]{8,}/g, '…')) || [],
    httpCached: sum((s) => s.http.cached), httpKB: sum((s) => s.http.kb),
  };
}

function summarizeCold(samples) {
  const ok = samples.filter((s) => s.ok);
  const wsCreates = ok.flatMap((s) => s.ws.map((w) => w.create));
  const wsOpens = ok.flatMap((s) => s.ws.filter((w) => w.open != null).map((w) => w.open));
  const opens = ok.map((s) => s.ws.filter((w) => w.open != null).map((w) => w.open));
  let maxConcurrent = 0;
  for (const s of ok) {
    const spans = s.ws.filter((w) => w.open != null).map((w) => [w.create, w.open]).sort((a, b) => a[0] - b[0]);
    for (const [start] of spans) maxConcurrent = Math.max(maxConcurrent, spans.filter(([a, b]) => a <= start && b > start).length);
  }
  return {
    n: samples.length, ok: ok.length, failed: samples.length - ok.length,
    ready: stats(ok.map((s) => s.readyMs)), row: stats(ok.map((s) => s.rowMs)), badges: stats(ok.map((s) => s.badgesMs)), interactive: stats(ok.map((s) => s.interactiveMs)),
    sbRow: stats(ok.map((s) => s.sbRowMs)), term: stats(ok.map((s) => s.termMs)), healthEnd: stats(ok.map((s) => s.healthEndMs)),
    // Screen changes after the first frame that has both a sidebar row and a
    // terminal, per field (a flip back and forth counts twice), and samples
    // that showed a loading notice at all.
    lateFlips: lateFlips(ok),
    loadingSamples: ok.filter((s) => (s.boot || []).some((c) => c.sig.loading)).length,
    wsSockets: stats(ok.map((s) => s.ws.length)),
    wsConnect: stats(ok.flatMap((s) => s.ws.filter((w) => w.open != null).map((w) => w.open - w.create))),
    wsAllOpen: stats(opens.map((a) => (a.length ? Math.max(...a) : null))),
    wsMaxConcurrentConnecting: maxConcurrent,
    lastWsOpen: stats(wsOpens),
    wsCreate: stats(wsCreates),
    httpResources: stats(ok.flatMap((s) => s.http).map((e) => e.d)),
    httpKB: stats(ok.map((s) => Math.round(s.http.reduce((a, e) => a + e.b, 0) / 1024))),
  };
}

async function interactionSamples(page) {
  const res = {};
  const rec = (name, obj) => { (res[name] ||= []).push(obj); };
  const ts = Date.now();
  const names = ONLY;

  // --- workspace switch, until the terminal is focusable/input-ready
  if (!names || names.has('switchWs')) {
    for (let i = 0; i < ITERS; i++) {
      const target = i % 2 === 0 ? fixture.wsB : fixture.wsC;
      const sel = `.ws-row[data-id="ws:${target}"]`;
      const notices = await page.evaluate(() => window.__perf.notice.n);
      const r = await clickAndMeasure(page, sel, 'wsPane', target);
      // The first visit to B and C reads their list; later ones come back to a
      // visited workspace (N4).
      r.revisit = i >= 2;
      if (r.ms != null) {
        // inputMs: click (pointerup) → the visible terminal has focus and its
        // io stream is open, i.e. a typed key reaches the PTY.
        const inp = await page.evaluate((target) => {
          const P = window.__perf;
          __loom.term.focusCurrent();
          return P.waitCond('inputReady', target, 5000).then((ms) => (ms == null ? null : performance.now() - P.input.up));
        }, target);
        r.focused = inp != null;
        r.inputMs = inp;
      }
      // Wait out the list read so a late notice is still attributed to this switch.
      await sleep(400);
      r.notice = (await page.evaluate(() => window.__perf.notice.n)) - notices;
      rec('switchWorkspace', r);
      await sleep(150);
    }
    // park back in A
    await clickAndMeasure(page, `.ws-row[data-id="ws:${fixture.wsA}"]`, 'wsPane', fixture.wsA);
    await sleep(300);
  }

  // --- first visit of a workspace (N4 keeps it on the list read): each
  // sample is a fresh page that boots in A and clicks B once.
  if (names?.has('switchWsFirst')) {
    const origin = new URL(page.url()).origin;
    for (let i = 0; i < ITERS; i++) {
      let fresh = null;
      try {
        fresh = await openInteractPage(page.context().browser(), origin);
        const notices = await fresh.page.evaluate(() => window.__perf.notice.n);
        const r = await clickAndMeasure(fresh.page, `.ws-row[data-id="ws:${fixture.wsB}"]`, 'wsPane', fixture.wsB);
        if (r.ms != null) {
          r.inputMs = await fresh.page.evaluate((target) => {
            const P = window.__perf;
            __loom.term.focusCurrent();
            return P.waitCond('inputReady', target, 8000).then((ms) => (ms == null ? null : performance.now() - P.input.up));
          }, fixture.wsB);
        }
        await sleep(400);
        r.notice = (await fresh.page.evaluate(() => window.__perf.notice.n)) - notices;
        rec('switchWsFirst', r);
      } catch (e) {
        rec('switchWsFirst', { ms: null, error: e.message.split('\n')[0] });
      } finally {
        await fresh?.ctx.close().catch(() => {});
      }
    }
  }

  // --- sidebar Agent row click, until its terminal has focus
  if (!names || names.has('agentRow')) {
    const rows = [
      ...fixture.agents.map((id) => ({ id, ws: fixture.wsA })),
      { id: fixture.bAgent, ws: fixture.wsB }, { id: fixture.cAgent, ws: fixture.wsC },
    ];
    for (let i = 0; i < ITERS; i++) {
      const row = rows[i % rows.length];
      const sel = `.agent-row[data-id="agent:${row.id}"]`;
      // Agent rows in another workspace are visible in the sidebar already.
      // settling: the page is still confirming a revisited workspace's list
      // (N4; a same-workspace click then waits for it, like a loading one).
      const [from, settling] = await page.evaluate(() => [__loom.app.wsId, __loom.term.workspaceStatus?.() === 'loading']);
      if (CLICK_TIMING) await page.evaluate(() => window.__clickTiming.take());
      const r = await clickAndMeasure(page, sel, 'agentFocused', [row.id, row.ws], { press: ['rowCurrent', row.id] });
      r.cross = from !== row.ws;
      r.settling = settling;
      // The click's own records: each lands at the frame after its event.
      if (CLICK_TIMING) {
        r.parts = await page.evaluate(() => new Promise((res) => {
          const end = performance.now() + 3000;
          const step = () => (window.__clickTiming.pending() && performance.now() < end ? setTimeout(step, 20) : res(window.__clickTiming.take()));
          step();
        }));
      }
      rec('clickAgentRow', r);
      await sleep(AGENT_GAP);
    }
  }

  // --- frame rate while the output storm runs, with no user input
  if (!names || names.has('outputFps')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    const d = await page.evaluate(() => window.__perf.frameWindow(2000));
    const mean = d.length ? d.reduce((a, b) => a + b, 0) / d.length : null;
    res.outputFps = { frames: d.length, meanMs: r1(mean), fps: r1(mean ? 1000 / mean : null), p95: r1(q(d, 0.95)), max: r1(d.length ? Math.max(...d) : null), dropped: d.filter((x) => x > 25).length };
  }

  // --- output end-to-end: page receives the bytes -> renderer draws the row
  if (!names || names.has('outLatency')) {
    const termId = fixture.idle; // a plain shell that echoes what is typed
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, termId);
    for (let i = 0; i < Math.min(ITERS, 20); i++) {
      const marker = 'zqlat' + (Date.now() % 10000000).toString(36) + i.toString(36);
      const prep = await page.evaluate(([id, m]) => window.__perf.outLatencyPrepare(id, m), [termId, marker]);
      if (prep?.error) { rec('outLatency', { ms: null, error: prep.error }); continue; }
      try {
        await api('POST', `/api/terminals/${termId}/input`, { data: marker, user: true });
        const r = await page.evaluate((m) => window.__perf.outLatencyResult(m), marker);
        rec('outLatency', r);
      } catch (e) {
        rec('outLatency', { ms: null, error: e.message.split('\n')[0] });
      } finally {
        await page.evaluate((m) => window.__perf.outLatencyClear(m), marker).catch(() => {});
      }
      await api('POST', `/api/terminals/${termId}/input`, { data: '\u0015', user: true }); // Ctrl+U
      await sleep(60);
    }
  }

  // --- terminal echo: keydown to the frame that shows the character
  if (!names || names.has('echo')) {
    const termId = fixture.idle;
    // Distinct markers: the streaming output never contains "zq…", so a
    // match after the keydown is our echo, not a coincidental letter.
    const markers = Array.from({ length: 40 }, (_, i) => 'zq' + String.fromCharCode(97 + (i % 26)));
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    const focusResult = await focusTerminal(page, termId);
    // Control probe: send the marker server-side. If this echoes but the
    // keyboard does not, the gap is input routing, not the PTY.
    const probeMarker = 'zqprobe' + (Date.now() % 997);
    await api('POST', `/api/terminals/${termId}/input`, { data: probeMarker, user: true });
    res.echoProbe = { ms: await waitCond(page, 'bufferHasAny', probeMarker, 5000), marker: probeMarker, focus: focusResult };
    await page.keyboard.press('Control+U').catch(() => {});
    for (let i = 0; i < ITERS; i++) {
      const marker = markers[i % markers.length];
      await focusTerminal(page, termId);
      let r = null;
      for (let attempt = 0; attempt < 2; attempt++) {
        const m = attempt === 0 ? marker : marker + 'r';
        const prep = await page.evaluate(([id, m]) => window.__perf.echoPrepare(id, m), [termId, m]);
        if (prep?.error) { r = { ms: null, error: prep.error }; break; }
        await page.keyboard.type(m, { delay: 15 });
        r = await page.evaluate((t) => window.__perf.echoResult(t), prep.token);
        if (r.ms != null) { r.attempt = attempt + 1; break; }
      }
      rec('echo', r);
      await sleep(60);
    }
    await page.keyboard.press('Control+U').catch(() => {}); // clear the typed line
  }

  // --- scrolling a terminal during the output storm: frame time per 1 s window
  if (!names || names.has('scroll')) {
    const termId = fixture.agents[2];
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, termId);
    const box = await page.evaluate((id) => {
      const p = document.querySelector(`.pane[data-term="${id}"] .xterm-screen`) || document.querySelector('.pane[data-term] .xterm-screen');
      if (!p) return null;
      p.scrollIntoView({ block: 'center' });
      const b = p.getBoundingClientRect();
      return { x: b.x + b.width / 2, y: b.y + b.height / 2 };
    }, termId);
    if (!box) rec('scrollStorm', { ms: null, error: 'no terminal on screen' });
    else {
      await page.mouse.move(box.x, box.y);
      for (let i = 0; i < ITERS; i++) {
        const frames = page.evaluate(() => window.__perf.frameWindow(1000));
        await page.evaluate(() => window.__perf.startTimers());
        const end = Date.now() + 1000;
        while (Date.now() < end) { await page.mouse.wheel(0, i % 2 ? -240 : 240).catch(() => {}); await sleep(16); }
        const deltas = await frames;
        const lateness = await page.evaluate(() => window.__perf.stopTimers());
        const long = await page.evaluate(() => window.__perf.longtasksIn(performance.now() - 1000, performance.now()));
        rec('scrollStorm', {
          ms: r1(deltas.length ? deltas.reduce((a, b) => a + b, 0) / deltas.length : null),
          frames: deltas.length,
          fps: r1(deltas.length ? 1000 / (deltas.reduce((a, b) => a + b, 0) / deltas.length) : null),
          p95: r1(q(deltas, 0.95)), max: r1(deltas.length ? Math.max(...deltas) : null),
          dropped: deltas.filter((d) => d > 25).length,
          timers: stats(lateness), longMs: r1(long.reduce((a, e) => a + e.d, 0)),
        });
        await sleep(60);
      }
    }
  }

  // --- tab switch
  if (!names || names.has('switchTab')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, fixture.agents[0]);
    for (let i = 0; i < ITERS; i++) {
      const tabs = await page.evaluate(() => [...document.querySelectorAll('.tab[data-tab]')].map((t) => {
        const b = t.getBoundingClientRect();
        return { id: t.dataset.tab, active: t.getAttribute('aria-selected') === 'true', visible: b.width > 0 && b.left >= 0 && b.right <= innerWidth };
      }));
      const target = tabs.find((t) => !t.active && t.visible);
      if (!target) { rec('switchTab', { ms: null, error: 'no visible other tab' }); continue; }
      const r = await clickAndMeasure(page, `.tab[data-tab="${target.id}"]`, 'tabSelected', target.id);
      if (r.ms == null) r.diag = await page.evaluate((id) => ({ id, active: document.querySelector('.tab[aria-selected="true"]')?.dataset.tab || null, exists: !!document.querySelector('.tab[data-tab="' + CSS.escape(id) + '"]'), tabVisible: document.querySelector('.tab[data-tab="' + CSS.escape(id) + '"]')?.getBoundingClientRect().toJSON() || null, pane: !!document.querySelector('.pane[data-term] .xterm-helper-textarea'), lastWait: window.__perf.lastWait }), target.id).catch(() => null);
      rec('switchTab', r);
      await sleep(100);
    }
  }

  // --- split (and close the new pane, untimed)
  if (!names || names.has('split')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    for (let i = 0; i < ITERS; i++) {
      const focusBefore = await focusTerminal(page, fixture.agents[0]);
      if (!focusBefore.ok || !focusBefore.focused) { rec('split', { ms: null, error: 'no terminal to split', focusBefore }); continue; }
      const before = await page.evaluate(() => window.__perf.C.panes());
      const keys = await paneKeys(page);
      const r = await clickAndMeasure(page, 'button[aria-label="向右拆分终端"]', 'paneGt', before);
      r.before = before; r.focusBefore = focusBefore;
      if (r.ms != null) {
        const f = await waitCond(page, 'focus', null, 3000);
        r.focusMs = f;
        r.focused = f != null;
        // From the same pointerup: typing reaches the new shell.
        r.readyMs = await page.evaluate((keys) => window.__perf.waitCond('newPaneReady', keys, 8000, window.__perf.input.up), keys);
      }
      if (r.ms == null) r.diag = await page.evaluate(() => ({ panes: window.__perf.C.panes(), focus: window.__perf.C.focus(), active: document.activeElement?.className || document.activeElement?.tagName, activeTerm: document.activeElement?.closest?.('.pane[data-term]')?.dataset.term || null, lastWait: window.__perf.lastWait })).catch(() => null);
      rec('split', r);
      r.closed = await closeNewPane(page, keys);
      r.panesAfter = await waitCond(page, 'paneEq', before, 8000);
      r.panesNow = await page.evaluate(() => window.__perf.C.panes());
      await sleep(100);
    }
  }

  // --- new terminal (command path: same one the shortcut runs), then close
  if (!names || names.has('newTerminal')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    for (let i = 0; i < ITERS; i++) {
      const before = await page.evaluate(() => window.__perf.C.tabs());
      const keys = await paneKeys(page);
      const r = await page.evaluate(async ([before, keys]) => {
        const P = window.__perf;
        const t0 = performance.now();
        if (!window.loom.command('newTerminal')) return { ms: null, dispatched: false };
        const ms = await P.waitCond('tabGtFocus', before, 20000, t0);
        // From the same dispatch: typing reaches the new shell (N8).
        return { ms, dispatched: true, readyMs: ms == null ? null : await P.waitCond('newPaneReady', keys, 20000, t0) };
      }, [before, keys]);
      rec('newTerminal', r);
      await closeNewPane(page, keys);
      await waitCond(page, 'tabEq', before, 8000);
      await sleep(100);
    }
  }

  // --- command palette. The shortcut handler and window.loom.command run the
  // same function; this measures the command so a headless keyboard quirk
  // cannot turn the sample into a miss. The shortcut itself is smoke-checked
  // once before the loop and recorded as combo.keyboardPalette.
  if (!names || names.has('palette')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, fixture.agents[0]);
    await page.evaluate(() => { window.__perf.keys = []; });
    const start = await page.evaluate(() => performance.now());
    const keysBefore = await page.evaluate(() => window.__perf.input.keyCount);
    const kp = page.evaluate(([start]) => window.__perf.waitAfterInput('key', 'palette', null, 5000, start), [start]);
    await page.keyboard.press('Control+Shift+P');
    const km = await kp;
    const keysAfter = await page.evaluate(() => window.__perf.input.keyCount);
    res.keyboardPalette = { ms: km, keys: keysAfter - keysBefore, events: await page.evaluate(() => window.__perf.keys.splice(0)), palette: await page.evaluate(() => !!document.querySelector('.palette')) };
    await page.keyboard.press('Escape');
    await waitCond(page, 'noPalette', null, 5000);
    for (let i = 0; i < ITERS; i++) {
      const r = await measureCommand(page, 'commandPalette', 'palette');
      rec('commandPalette', r);
      await page.keyboard.press('Escape');
      await waitCond(page, 'noPalette', null, 5000);
      await sleep(50);
    }
  }

  // --- settings, and the roles table inside it (the /api/roles path)
  if (!names || names.has('settings')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    for (let i = 0; i < ITERS; i++) {
      // Both waits start at the same command; the roles table is the part the
      // user waits for (it calls GET /api/roles), the panel itself is instant.
      const r = await page.evaluate(() => {
        const t0 = performance.now();
        const dispatched = window.loom.command('settingsPanel');
        if (!dispatched) return { ms: null, rolesMs: null, dispatched: false };
        const panel = window.__perf.waitCond('settings', null, 15000, t0);
        const roles = window.__perf.waitCond('roles', null, 30000, t0);
        return Promise.all([panel, roles]).then(([ms, rolesMs]) => ({ ms, rolesMs, dispatched: true }));
      });
      rec('settingsPanel', r);
      await clickCenter(page, '.settings-back');
      await waitCond(page, 'settingsHidden', null, 8000);
      await sleep(80);
    }
  }

  // --- history session search dialog, and its first row
  if (!names || names.has('sessions')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    for (let i = 0; i < ITERS; i++) {
      const r = await page.evaluate(() => {
        const t0 = performance.now();
        const dispatched = window.loom.command('sessionLibrary');
        if (!dispatched) return { ms: null, rowsMs: null, dispatched: false };
        const open = window.__perf.waitCond('sessionDialog', null, 15000, t0);
        const rows = window.__perf.waitCond('sessionRow', null, 30000, t0);
        return Promise.all([open, rows]).then(([ms, rowsMs]) => ({ ms, rowsMs, dispatched: true }));
      });
      rec('sessionSearch', r);
      await page.keyboard.press('Escape');
      await waitCond(page, 'noDialog', null, 8000);
      await sleep(80);
    }
  }

  // --- team drawer for the current Agent
  if (!names || names.has('drawer')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, fixture.agents[0]);
    for (let i = 0; i < ITERS; i++) {
      const r = await measureCommand(page, 'agentsPanel', 'drawer');
      rec('teamDrawer', r);
      await page.evaluate(() => window.loom.command('agentsPanel'));
      await waitCond(page, 'noDrawer', null, 8000);
      await sleep(80);
    }
  }

  // --- browser pane
  if (!names || names.has('browser')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, fixture.agents[0]);
    for (let i = 0; i < ITERS; i++) {
      const keys = await paneKeys(page);
      const r = await measureCommand(page, 'newBrowser', 'browser');
      rec('browserPane', r);
      await closeNewPane(page, keys);
      await waitCond(page, 'noBrowser', null, 8000);
      await sleep(80);
    }
  }

  // --- opt-in (--only bg): what the page spends in the background while the
  // Agents stream and nobody touches it: sidebar renders (W8) and the browser
  // module's #main observer (W9), as counter rates, frame/timer health and,
  // in Chromium, inclusive CPU per module.
  if (names?.has('bg')) {
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    await focusTerminal(page, fixture.agents[0]);
    await sleep(1000);
    res.background = [];
    for (let i = 0; i < Math.max(3, Math.min(10, Math.round(ITERS / 3))); i++) res.background.push(await backgroundWindow(page, 5000));
    // Sidebar renders caused by one Agent-row click (same and other workspace).
    {
      const rows = [...fixture.agents.map((id) => [id, fixture.wsA]), [fixture.bAgent, fixture.wsB], [fixture.cAgent, fixture.wsC]];
      const r0 = await counter(page, 'render.sidebar');
      const n = 12;
      for (let i = 0; i < n; i++) { const [id, ws] = rows[i % rows.length]; await clickAndMeasure(page, `.agent-row[data-id="agent:${id}"]`, 'agentFocused', [id, ws]); await sleep(400); }
      res.sidebarRendersPerClick = r1(((await counter(page, 'render.sidebar')) - r0) / n);
      await ensureWs(page, fixture.wsA, fixture.ctx[0]);
    }
    res.sidebarRenderCost = await page.evaluate(() => {
      const N = 60; const t0 = performance.now();
      for (let i = 0; i < N; i++) __loom.sidebar.render();
      return { n: N, msPerRender: (performance.now() - t0) / N, rows: document.querySelectorAll('.sb-tree .t-row').length };
    });
    // W9: how many mutation records #main produces per second, and what one
    // xterm-DOM-renderer-like row rewrite costs inside #main (observed by
    // browser.js) versus outside it (not observed), callbacks included.
    res.mainMutations = await page.evaluate(() => new Promise((resolve) => {
      let records = 0;
      const mo = new MutationObserver((r) => { records += r.length; });
      mo.observe(document.getElementById('main'), { attributes: true, attributeFilter: ['class', 'hidden'], childList: true, subtree: true });
      setTimeout(() => {
        mo.disconnect();
        const row = (host) => { const d = document.createElement('div'); d.style.cssText = 'position:absolute;left:-9999px;top:0;width:800px'; host.append(d); return d; };
        const html = Array.from({ length: 12 }, (_, i) => `<span class="xterm-fg-${i}">token ${i} </span>`).join('');
        // One "frame" of a DOM-rendered terminal: 30 rows rewritten, then the
        // microtask checkpoint where MutationObserver callbacks run.
        const time = async (host, n) => {
          const rows = Array.from({ length: 30 }, () => row(host)); const t0 = performance.now();
          for (let i = 0; i < n; i++) { for (const d of rows) { d.innerHTML = html; d.className = i % 2 ? 'a' : 'b'; } await Promise.resolve(); }
          const ms = performance.now() - t0; for (const d of rows) d.remove(); return ms;
        };
        (async () => {
          const main = document.querySelector('#main .term-tabview:not([hidden])') || document.getElementById('main');
          const N = 200; const out = { inMain: [], outside: [] };
          for (let k = 0; k < 5; k++) { out.inMain.push(await time(main, N)); out.outside.push(await time(document.body, N)); }
          const med = (a) => [...a].sort((x, y) => x - y)[2];
          const P = 2000; const t1 = performance.now();
          for (let i = 0; i < P; i++) __loom.browser.publishOverlay();
          resolve({ recordsPerSec: records / 3, usPerFrameInMain: (med(out.inMain) / N) * 1000, usPerFrameOutside: (med(out.outside) / N) * 1000, usPerPublishOverlay: ((performance.now() - t1) / P) * 1000 });
        })();
      }, 3000);
    }));
  }

  // --- opt-in (--only webgl): more terminals shown than the page has WebGL
  // contexts (W7). Every terminal of workspace D is shown once; then the
  // first streaming terminal (the oldest context) and the last one shown are
  // compared: tab switch, output frame rate, scrolling and echo.
  if (names?.has('webgl') && fixture.many) {
    const M = fixture.many;
    await ensureWs(page, M.ws, M.ctx);
    const lost0 = await counter(page, 'terminal.webglLost');
    const tabOf = {};
    for (const id of M.ids) {
      await focusTerminal(page, id);
      tabOf[id] = await page.evaluate(() => document.querySelector('.tab[aria-selected="true"]')?.dataset.tab || null);
      await sleep(120);
    }
    await sleep(3500); // xterm reports a lost context after its 3 s restore wait
    const glState = () => page.evaluate((ids) => ids.map((id) => { const p = __loom.term.allPanes().find((x) => x.kind === 'terminal' && x.id === id); return p ? (p.webgl ? 'g' : 'd') : '-'; }).join(''), M.ids);
    res.webglState = { lost: (await counter(page, 'terminal.webglLost')) - lost0, afterShowAll: await glState() };
    const oldest = M.streaming[0];
    const newest = M.ids[M.ids.length - 1];
    const targets = { oldest, newest };
    for (let i = 0; i < ITERS; i++) {
      for (const [name, id] of Object.entries(targets)) {
        const tab = tabOf[id];
        const r = tab ? await clickAndMeasure(page, `.tab[data-tab="${tab}"]`, 'tabSelected', tab) : { ms: null, error: 'no tab' };
        rec('webglSwitchTo_' + name, r);
        await sleep(80);
      }
    }
    res.webglState.afterSwitches = await glState();
    // Output frame rate and scrolling on the oldest streaming terminal (the one
    // that lost its context in A2), then on the second streaming one.
    for (const [name, id] of [['oldest', oldest], ['second', M.streaming[1]]]) {
      await focusTerminal(page, id);
      await sleep(300);
      res['webglFps_' + name] = await page.evaluate(() => window.__perf.frameWindow(2000)).then((d) => ({ frames: d.length, fps: r1(d.length ? 1000 / (d.reduce((a, b) => a + b, 0) / d.length) : null), p95: r1(q(d, 0.95)), dropped: d.filter((x) => x > 25).length }));
      const box = await page.evaluate((id) => { const p = document.querySelector(`.pane[data-term="${id}"] .xterm-screen`); if (!p || !p.offsetParent) return null; const b = p.getBoundingClientRect(); return { x: b.x + b.width / 2, y: b.y + b.height / 2 }; }, id);
      if (box) {
        await page.mouse.move(box.x, box.y);
        for (let i = 0; i < Math.max(3, Math.round(ITERS / 3)); i++) {
          const frames = page.evaluate(() => window.__perf.frameWindow(1000));
          const end = Date.now() + 1000;
          while (Date.now() < end) { await page.mouse.wheel(0, i % 2 ? -240 : 240).catch(() => {}); await sleep(16); }
          const d = await frames;
          rec('webglScroll_' + name, { ms: r1(d.length ? d.reduce((a, b) => a + b, 0) / d.length : null), fps: r1(d.length ? 1000 / (d.reduce((a, b) => a + b, 0) / d.length) : null), dropped: d.filter((x) => x > 25).length });
        }
      }
    }
    res.webglState.final = await glState();
    await ensureWs(page, fixture.wsA, fixture.ctx[0]);
  }

  const layout = await page.evaluate(() => __loom.term.allPanes().map((p) => ({ key: p.key, cols: p.term?.cols || null, w: p.el?.offsetWidth || null }))).catch(() => null);
  return { samples: res, layout, elapsedMs: Date.now() - ts };
}

// ---------------------------------------------------------------- endpoints under load
const GETS = (fx) => [
  ['/api/health'], ['/api/workspaces'], ['/api/projects'],
  [`/api/terminals?ws=${fx.wsA}`], [`/api/terminals?ws=${fx.wsB}`],
  [`/api/agents?ws=${fx.wsA}`], ['/api/agents/profiles'], ['/api/roles'],
  [`/api/sessions?ws=${fx.wsA}`], [`/api/attention?ws=${fx.wsA}`],
  [`/api/restore?ws=${fx.wsA}`], [`/api/index/status?ws=${fx.wsA}`],
  [`/api/worktree-setup/status?ws=${fx.wsA}`],
];

async function endpointTimings(n) {
  const out = {};
  for (const [p] of GETS(fixture)) {
    const arr = [];
    for (let i = 0; i < n; i++) {
      const t = performance.now();
      try {
        const r = await fetch(BASE + p, { headers: AUTH });
        await r.arrayBuffer();
        arr.push({ ms: performance.now() - t, status: r.status });
      } catch (e) { arr.push({ ms: performance.now() - t, status: 'err', error: e.message }); }
      await sleep(20);
    }
    out[p] = { ms: stats(arr.map((x) => x.ms)), errors: arr.filter((x) => x.status === 'err' || (typeof x.status === 'number' && x.status >= 500)).length, statuses: [...new Set(arr.map((x) => x.status))] };
  }
  return out;
}

// ---------------------------------------------------------------- profiling
// --storm-trace: collect one trace over the scrollStorm phase, so the report
// can name where style/layout and frame time go instead of guessing from the
// top of the CPU profile.
async function traceDuring(cdp, fn) {
  const events = [];
  const onData = ({ value }) => events.push(...value);
  cdp.on('Tracing.dataCollected', onData);
  const done = new Promise((resolve) => cdp.once('Tracing.tracingComplete', resolve));
  let result;
  try {
    await cdp.send('Tracing.start', {
      categories: 'devtools.timeline,blink,disabled-by-default-devtools.timeline,disabled-by-default-devtools.timeline.stack',
      transferMode: 'ReportEvents',
    });
    result = await fn();
    await cdp.send('Tracing.end');
    await Promise.race([done, sleep(20000)]);
  } finally {
    cdp.off('Tracing.dataCollected', onData);
  }
  const by = new Map();
  for (const e of events) {
    if (!(e.dur > 0)) continue;
    const v = by.get(e.name) || { name: e.name, us: 0, n: 0, max: 0 };
    v.us += e.dur; v.n++; v.max = Math.max(v.max, e.dur); by.set(e.name, v);
  }
  const top = [...by.values()].sort((a, b) => b.us - a.us).slice(0, 25)
    .map((x) => ({ name: x.name, us: Math.round(x.us), n: x.n, max: Math.round(x.max) }));
  return { result, events: events.length, top };
}

async function profileChromium(browser, base) {
  const ctx = await browser.newContext({ viewport: { width: 1600, height: 1000 } });
  const page = await ctx.newPage();
  await page.addInitScript(INSTRUMENT);
  await page.goto(pageURL(base, TOKEN), { waitUntil: 'commit', timeout: 120000 });
  await waitCond(page, 'ready', null, 90000);
  await waitCond(page, 'row', null, 90000);
  await settle(page);
  const cdp = await ctx.newCDPSession(page);
  await cdp.send('Performance.enable');
  await cdp.send('Profiler.enable');
  await cdp.send('Profiler.setSamplingInterval', { interval: 100 });

  const topSelf = (profile) => {
    const nodes = new Map((profile.nodes || []).map((n) => [n.id, n]));
    const self = new Map();
    const deltas = profile.timeDeltas || [];
    (profile.samples || []).forEach((id, i) => self.set(id, (self.get(id) || 0) + (deltas[i] || 0)));
    return [...self.entries()].map(([id, us]) => {
      const n = nodes.get(id); const f = n?.callFrame || {};
      return { us: Math.round(us), fn: f.functionName || '(anonymous)', url: (f.url || '').replace(BASE, ''), line: (f.lineNumber ?? 0) + 1, hits: n?.hitCount || 0 };
    }).filter((x) => x.us > 0).sort((a, b) => b.us - a.us).slice(0, 15);
  };
  const metricMap = (metrics) => Object.fromEntries(metrics.map((m) => [m.name, m.value]));
  const phase = async (name, fn) => {
    const m0 = metricMap((await cdp.send('Performance.getMetrics')).metrics);
    const lt0 = await page.evaluate(() => window.__perf.longtasks.length);
    await cdp.send('Profiler.start');
    const detail = await fn();
    const { profile } = await cdp.send('Profiler.stop');
    const m1 = metricMap((await cdp.send('Performance.getMetrics')).metrics);
    const lt1 = await page.evaluate((n) => window.__perf.longtasks.slice(n), lt0);
    const d = (k) => r1(((m1[k] || 0) - (m0[k] || 0)) * 1000);
    return { name, detail, js: topSelf(profile), metrics: { taskMs: d('TaskDuration'), scriptMs: d('ScriptDuration'), layoutMs: d('LayoutDuration'), recalcStyleMs: d('RecalcStyleDuration') }, longtasks: { n: lt1.length, totalMs: r1(lt1.reduce((a, e) => a + e.d, 0)), maxMs: r1(lt1.length ? Math.max(...lt1.map((e) => e.d)) : 0) } };
  };

  const phases = [];
  let stormTrace = null;
  const reps = Math.max(4, Math.min(8, ITERS));
  phases.push(await phase('switchWorkspace', async () => {
    const out = [];
    for (let i = 0; i < reps; i++) {
      const target = i % 2 === 0 ? fixture.wsB : fixture.wsC;
      const r = await clickAndMeasure(page, `.ws-row[data-id="ws:${target}"]`, 'wsPane', target);
      out.push(r.ms);
      await clickAndMeasure(page, `.ws-row[data-id="ws:${fixture.wsA}"]`, 'wsPane', fixture.wsA);
      await sleep(80);
    }
    return out;
  }));
  phases.push(await phase('clickAgentRow', async () => {
    const rows = [...fixture.agents.map((id) => [id, fixture.wsA]), [fixture.bAgent, fixture.wsB], [fixture.cAgent, fixture.wsC]];
    const out = [];
    for (let i = 0; i < reps; i++) {
      const [id, ws] = rows[i % rows.length];
      const r = await clickAndMeasure(page, `.agent-row[data-id="agent:${id}"]`, 'agentFocused', [id, ws]);
      out.push(r.ms);
      await sleep(60);
    }
    return out;
  }));
  await ensureWs(page, fixture.wsA, fixture.ctx[0]);
  phases.push(await phase('split', async () => {
    const out = [];
    for (let i = 0; i < Math.min(4, reps); i++) {
      await focusTerminal(page, fixture.agents[0]);
      const before = await page.evaluate(() => window.__perf.C.panes());
      const keys = await paneKeys(page);
      const r = await clickAndMeasure(page, 'button[aria-label="向右拆分终端"]', 'paneGt', before);
      out.push(r.ms);
      await closeNewPane(page, keys);
      await waitCond(page, 'paneEq', before, 8000);
    }
    return out;
  }));
  phases.push(await phase('scrollStorm', async () => {
    const run = async () => {
      const out = [];
      await focusTerminal(page, fixture.agents[2]);
      const box = await page.evaluate(() => { const p = document.querySelector('.pane[data-term] .xterm-screen'); if (!p) return null; const b = p.getBoundingClientRect(); return { x: b.x + b.width / 2, y: b.y + b.height / 2 }; });
      if (box) {
        await page.mouse.move(box.x, box.y);
        for (let i = 0; i < 3; i++) {
          const frames = page.evaluate(() => window.__perf.frameWindow(1000));
          const end = Date.now() + 1000;
          while (Date.now() < end) { await page.mouse.wheel(0, i % 2 ? -240 : 240).catch(() => {}); await sleep(16); }
          const d = await frames; out.push(r1(d.length ? 1000 / (d.reduce((a, b) => a + b, 0) / d.length) : null));
        }
      }
      return out;
    };
    if (!STORM_TRACE) return run();
    const t = await traceDuring(cdp, run);
    stormTrace = { events: t.events, top: t.top };
    return t.result;
  }));
  phases.push(await phase('commandPalette', async () => {
    const out = [];
    for (let i = 0; i < reps; i++) { const r = await measureCommand(page, 'commandPalette', 'palette'); out.push(r.ms); await page.keyboard.press('Escape'); await waitCond(page, 'noPalette', null, 5000); }
    return out;
  }));
  phases.push(await phase('settingsRoles', async () => {
    const r = await page.evaluate(() => { const t0 = performance.now(); window.loom.command('settingsPanel'); return window.__perf.waitCond('roles', null, 30000, t0); });
    await clickCenter(page, '.settings-back');
    await waitCond(page, 'settingsHidden', null, 8000);
    return [r];
  }));

  // CDP tracing, best effort: if the headless shell yields no events this says
  // so instead of pretending a trace exists.
  let trace = { supported: false, events: 0, top: [] };
  try {
    const events = [];
    cdp.on('Tracing.dataCollected', ({ value }) => events.push(...value));
    const done = new Promise((resolve) => cdp.once('Tracing.tracingComplete', resolve));
    await cdp.send('Tracing.start', { categories: 'devtools.timeline,blink,v8,disabled-by-default-devtools.timeline', transferMode: 'ReportEvents' });
    await clickAndMeasure(page, `.tab[data-tab]`, 'tabSelected', await page.evaluate(() => document.querySelector('.tab[data-tab]')?.dataset.tab));
    await page.keyboard.press('Escape');
    await cdp.send('Tracing.end');
    await Promise.race([done, sleep(10000)]);
    const by = new Map();
    for (const e of events) {
      if (e.ph !== 'X' || !(e.dur > 0)) continue;
      const v = by.get(e.name) || { name: e.name, us: 0, n: 0, max: 0 };
      v.us += e.dur; v.n++; v.max = Math.max(v.max, e.dur); by.set(e.name, v);
    }
    trace = { supported: events.length > 0, events: events.length, top: [...by.values()].sort((a, b) => b.us - a.us).slice(0, 20).map((x) => ({ name: x.name, us: Math.round(x.us), n: x.n, max: Math.round(x.max) })) };
  } catch (e) {
    trace = { supported: false, error: e.message.split('\n')[0], events: 0, top: [] };
  }
  await ctx.close();
  return { engine: 'chromium', phases, trace, stormTrace };
}

// ---------------------------------------------------------------- soak
async function soak(browser, base, minutes, engine) {
  const { ctx, page } = await openInteractPage(browser, base);
  const samples = [];
  const cpu = new Cpu(); cpu.start();
  const end = Date.now() + minutes * 60000;
  const termId = fixture.agents[3];
  while (Date.now() < end) {
    const s = await page.evaluate(([termId]) => {
      const P = window.__perf;
      const ws = P.ws.recs.reduce((a, r) => ({ n: a.n + r.n, bytes: a.bytes + r.bytes }), { n: 0, bytes: 0 });
      return { at: Math.round(performance.now()), nodes: P.dom(), heap: P.heap(), ws, longtasks: P.longtasks.length, sockets: P.ws.recs.length };
    }, [termId]);
    samples.push({ t: Math.round((Date.now() - (end - minutes * 60000)) / 1000), ...s });
    // Keep the page in use: scroll the terminal and type one harmless key.
    const box = await page.evaluate((id) => {
      const p = document.querySelector(`.pane[data-term="${id}"] .xterm-screen`) || document.querySelector('.pane[data-term] .xterm-screen');
      if (!p) return null; const b = p.getBoundingClientRect(); return { x: b.x + b.width / 2, y: b.y + b.height / 2 };
    }, termId);
    if (box) { await page.mouse.move(box.x, box.y); await page.mouse.wheel(0, 240).catch(() => {}); }
    await page.keyboard.press('Control+U').catch(() => {});
    await sleep(10000);
  }
  const cpuRes = cpu.stop();
  await ctx.close();
  const first = samples[0] || {}; const last = samples.at(-1) || {};
  return {
    engine, minutes, samples,
    domDelta: (last.nodes || 0) - (first.nodes || 0), domStart: first.nodes, domEnd: last.nodes,
    heapStartMB: first.heap ? r1(first.heap.used / 1048576) : null, heapEndMB: last.heap ? r1(last.heap.used / 1048576) : null,
    wsAtEnd: last.ws, cpu: cpuRes,
  };
}

// ---------------------------------------------------------------- one combination
async function runCombo(engine, net) {
  say(`== ${engine} / net ${net}`);
  const proxy = await startProxy(net);
  const base = proxy ? proxy.addr : BASE;
  const cpu = new Cpu();
  let browser = null;
  let loadavg = '';
  try { loadavg = fs.readFileSync('/proc/loadavg', 'utf8').trim(); } catch { /* no proc */ }
  const combo = { engine, net, base, iters: ITERS, coldN: COLD, warm: WARM, holdHealthMs: HOLD_HEALTH, warmStartsN: WARM_STARTS, warmEditor: WARM_EDITOR, loadBefore: loadavg, startedAt: new Date().toISOString() };
  try {
    browser = await launch(engine);
    say(`  browser ${engine} ready (${base})`);
    cpu.start();
    if (!ONLY || ONLY.has('cold')) {
      combo.cold = { samples: await coldSamples(browser, base, COLD) };
      combo.cold.summary = summarizeCold(combo.cold.samples);
      const s = combo.cold.summary;
      say(`  cold: ready p50 ${s.ready.p50} p95 ${s.ready.p95}, badges p50 ${s.badges.p50} p95 ${s.badges.p95}, ws ${s.wsSockets.p50}, interactive p50 ${s.interactive.p50} p95 ${s.interactive.p95}, ws connect p50 ${s.wsConnect.p50}, all-open p50 ${s.wsAllOpen.p50}`);
    }
    if (ONLY?.has('warm')) {
      combo.warmStarts = await warmSamples(browser, base, WARM_STARTS);
      combo.warmStarts.summary = { reload: summarizeWarm(combo.warmStarts.reload), reopen: summarizeWarm(combo.warmStarts.reopen) };
      for (const mode of ['reload', 'reopen']) {
        const s = combo.warmStarts.summary[mode];
        say(`  warm ${mode}: ok ${s.ok}/${s.n}, row p50 ${s.marks.row.p50}, content p50 ${s.marks.content.p50}, interactive p50 ${s.marks.interactive.p50}, live p50 ${s.marks.live.p50}`);
      }
    }
    const startupOnly = ONLY && [...ONLY].every((n) => n === 'cold' || n === 'warm');
    if (PHASE !== 'soak' && !startupOnly) {
      const { ctx, page } = await openInteractPage(browser, base);
      await page.evaluate(() => { window.__perf.reset(); window.__perf.startTimers(); });
      if (CLICK_TIMING) await page.evaluate(async () => { window.__clickTiming = (await import('/js/clicktiming.js')).start(); });
      const wall0 = Date.now();
      combo.interactions = await interactionSamples(page);
      // Clicks of every other scenario (the Agent row samples took theirs).
      if (CLICK_TIMING) combo.clickTiming = await page.evaluate(() => window.__clickTiming.stop());
      const timers = await page.evaluate(() => window.__perf.stopTimers());
      const pageStats = await page.evaluate(() => ({
        ws: { msgs: window.__perf.ws.msgs, bytes: window.__perf.ws.bytes, sockets: window.__perf.ws.sockets, recs: window.__perf.ws.recs.map((r) => ({ url: r.url, n: r.n, bytes: r.bytes })) },
        longtasks: window.__perf.longtasks.slice(),
        longtaskSupported: window.__perf.longtaskSupported,
        batch: (() => { try { return __loom.term.termBatchStats(); } catch { return null; } })(),
        bootWrites: (() => { try { return __loom.bootSnapshot?.stats() || null; } catch { return null; } })(),
      }));
      combo.elapsedMs = Date.now() - wall0;
      combo.page = {
        ws: { msgs: pageStats.ws.msgs, bytes: pageStats.ws.bytes, sockets: pageStats.ws.sockets, recs: pageStats.ws.recs, msgPerSec: r1(pageStats.ws.msgs / (combo.elapsedMs / 1000)), kbPerSec: r1(pageStats.ws.bytes / 1024 / (combo.elapsedMs / 1000)) },
        longtasks: { supported: pageStats.longtaskSupported, n: pageStats.longtasks.length, totalMs: r1(pageStats.longtasks.reduce((a, e) => a + e.d, 0)), maxMs: r1(pageStats.longtasks.length ? Math.max(...pageStats.longtasks.map((e) => e.d)) : 0), msPerSec: r1(pageStats.longtasks.reduce((a, e) => a + e.d, 0) / (combo.elapsedMs / 1000)) },
        timers: { ...stats(timers), over16: timers.filter((x) => x > 16).length, ratioOver16: r1(timers.length ? (timers.filter((x) => x > 16).length / timers.length) * 100 : 0) },
        batch: pageStats.batch,
        // Boot snapshot writes during the interactions (step 1 on): count and
        // the cost of one collect + serialize + setItem.
        bootWrites: pageStats.bootWrites ? { ...pageStats.bootWrites, ms: stats(pageStats.bootWrites.ms) } : null,
      };
      say(`  longtasks ${combo.page.longtasks.n} (${combo.page.longtasks.totalMs} ms), timer p95 ${combo.page.timers.p95} ms, ws ${combo.page.ws.msgPerSec} msg/s ${combo.page.ws.kbPerSec} KB/s`);
      if (!SKIP_ENDPOINTS) {
        combo.endpoints = await endpointTimings(Math.max(ITERS, 30));
        const role = combo.endpoints['/api/roles'];
        say(`  /api/roles p50 ${role.ms.p50} p95 ${role.ms.p95} max ${role.ms.max} ms`);
      }
      if (engine === 'chromium' && !SKIP_PROFILE) {
        try { combo.profile = await profileChromium(browser, base); say('  chromium profile collected'); }
        catch (e) { combo.profile = { error: e.message.split('\n')[0] }; say('  profile failed: ' + combo.profile.error); }
      } else {
        combo.profile = { engine: 'webkit', supported: false, reason: 'Playwright WebKit 没有 CDP tracing 与 longtask；以帧时间和 timer 迟到代替' };
      }
      await ctx.close();
      if (ONLY?.has('tabWindow')) {
        const tw = await tabWindowSamples(browser, base, TAB_LOADS);
        Object.assign((combo.interactions ||= { samples: {} }).samples, tw);
        say(`  tabWindow: firstVisit p50 ${stats(tw.firstVisit.map((x) => x.ms)).p50}, tab3 p50 ${stats(tw.tab3.map((x) => x.ms)).p50}, tab4 p50 ${stats(tw.tab4.map((x) => x.ms)).p50}`);
      }
      if (ONLY?.has('tabAt') && TAB_AT[net] != null) {
        const ta = await tabWindowSamples(browser, base, TAB_LOADS, TAB_AT[net]);
        Object.assign((combo.interactions ||= { samples: {} }).samples, ta);
        say(`  tabAt ${TAB_AT[net]} ms: tab3 p50 ${stats(ta.tabAt3.map((x) => x.ms)).p50}, tab4 p50 ${stats(ta.tabAt4.map((x) => x.ms)).p50}`);
      }
    }
    if (PHASE !== 'interact' && SOAK_MIN > 0 && net === '0') {
      combo.soak = await soak(browser, base, SOAK_MIN, engine);
      say(`  soak ${SOAK_MIN} min: DOM ${combo.soak.domStart}→${combo.soak.domEnd}, heap ${combo.soak.heapStartMB}→${combo.soak.heapEndMB} MB`);
    }
    combo.cpu = cpu.stop();
    try { combo.loadAfter = fs.readFileSync('/proc/loadavg', 'utf8').trim(); } catch { /* no proc */ }
    say(`  CPU Argo ${combo.cpu.loomdPct.p50}% ptyd ${combo.cpu.ptydPct.p50}%`);
  } catch (e) {
    combo.error = e.stack || e.message;
    say(`  ERROR: ${e.message}`);
  } finally {
    try { await browser?.close(); } catch {}
    proxy?.stop();
  }
  const file = path.join(OUT, `combo-${engine}-${net}.json`);
  fs.writeFileSync(file, JSON.stringify(combo, null, 1));
  say(`  -> ${file}`);
  return combo;
}

// ---------------------------------------------------------------- summary
function mdTable(headers, rows) {
  return ['| ' + headers.join(' | ') + ' |', '|' + headers.map(() => '---').join('|') + '|', ...rows.map((r) => '| ' + r.join(' | ') + ' |')].join('\n');
}
function writeSummary(combos) {
  const interactions = new Set();
  for (const c of combos) for (const [k, v] of Object.entries(c.interactions?.samples || {})) if (Array.isArray(v)) interactions.add(k);
  const order = ['switchWorkspace', 'clickAgentRow', 'firstVisit', 'tab3', 'tab4', 'tabAt3', 'tabAt4', 'tabAtAbs3', 'tabAtAbs4', 'switchTab', 'split', 'newTerminal', 'commandPalette', 'settingsPanel', 'sessionSearch', 'teamDrawer', 'browserPane', 'outLatency', 'echo', 'scrollStorm'];
  const names = [...order.filter((n) => interactions.has(n)), ...[...interactions].filter((n) => !order.includes(n))];
  const rows = [];
  for (const c of combos) {
    for (const name of names) {
      const fps = name === 'scrollStorm' || name.startsWith('webglScroll');
      const arr = (c.interactions?.samples?.[name] || []).map((s) => (fps ? s.fps : s.ms)).filter(Number.isFinite);
      const st = stats(arr);
      rows.push([`${c.engine}/${c.net}`, name, st.n, st.p50, st.p95, st.max, fps ? 'fps' : 'ms']);
    }
  }
  // Secondary metrics that are part of the same user-visible action.
  const secondary = [];
  for (const c of combos) {
    const S = c.interactions?.samples || {};
    const add = (name, metric, arr) => {
      const st = stats((arr || []).filter(Number.isFinite));
      if (st.n) secondary.push([`${c.engine}/${c.net}`, name, metric, st.n, st.p50, st.p95, st.max]);
    };
    add('settingsPanel', 'roles table loaded', (S.settingsPanel || []).map((x) => x.rolesMs));
    add('sessionSearch', 'first session row', (S.sessionSearch || []).map((x) => x.rowsMs));
    add('split', 'focus in new pane', (S.split || []).map((x) => x.focusMs));
    add('split', 'input ready in new pane', (S.split || []).map((x) => x.readyMs));
    add('newTerminal', 'input ready in new pane', (S.newTerminal || []).map((x) => x.readyMs));
    const sw = S.switchWorkspace || [];
    add('switchWorkspace', 'revisit: pane visible', sw.filter((x) => x.revisit).map((x) => x.ms));
    add('switchWorkspace', 'revisit: input ready', sw.filter((x) => x.revisit).map((x) => x.inputMs));
    add('switchWorkspace', 'revisit: loading notice shown (count per switch)', sw.filter((x) => x.revisit).map((x) => x.notice));
    add('switchWorkspace', 'first visit: pane visible', sw.filter((x) => !x.revisit).map((x) => x.ms));
    add('switchWorkspace', 'first visit: input ready', sw.filter((x) => !x.revisit).map((x) => x.inputMs));
    add('switchWsFirst', 'first visit: input ready', (S.switchWsFirst || []).map((x) => x.inputMs));
    add('switchWsFirst', 'first visit: loading notice shown (count)', (S.switchWsFirst || []).map((x) => x.notice));
    add('clickAgentRow', 'cross-workspace: focused', (S.clickAgentRow || []).filter((x) => x.cross).map((x) => x.ms));
    add('clickAgentRow', 'same workspace: focused', (S.clickAgentRow || []).filter((x) => !x.cross).map((x) => x.ms));
    add('clickAgentRow', 'same workspace: pointerdown → row current', (S.clickAgentRow || []).filter((x) => !x.cross).map((x) => x.pressMs));
    add('clickAgentRow', 'cross-workspace: pointerdown → row current', (S.clickAgentRow || []).filter((x) => x.cross).map((x) => x.pressMs));
    add('outputFps', 'fps (no input)', [S.outputFps?.fps]);
    add('outputFps', 'dropped frames in 2 s', [S.outputFps?.dropped]);
    add('scrollStorm', 'fps', (S.scrollStorm || []).map((x) => x.fps));
    add('scrollStorm', 'dropped frames / s', (S.scrollStorm || []).map((x) => x.dropped));
    add('scrollStorm', 'long task ms / s', (S.scrollStorm || []).map((x) => x.longMs));
    add('outLatency', 'arrival → parsed', (S.outLatency || []).map((x) => x.parseMs));
    add('outLatency', 'parsed → painted', (S.outLatency || []).map((x) => x.paintMs));
    add('outLatency', 'arrival → painted', (S.outLatency || []).map((x) => x.ms));
    add('echo', 'attempts', (S.echo || []).map((x) => x.attempt));
  }
  // N6: the Agent row click split into its parts, per event type and source.
  const clickRows = [];
  for (const c of combos) {
    const samples = c.interactions?.samples?.clickAgentRow || [];
    for (const [scope, pick] of [['same workspace', (x) => !x.cross], ['cross-workspace', (x) => x.cross]]) {
      const recs = samples.filter(pick).flatMap((x) => x.parts || []);
      const groups = new Map();
      for (const r of recs) { const k = r.source + ' ' + r.type; if (!groups.has(k)) groups.set(k, []); groups.get(k).push(r); }
      for (const [k, rs] of groups) {
        const cell = (part) => { const st = stats(rs.map((r) => r[part]).filter(Number.isFinite)); return st.n ? `${st.p50} / ${st.p95}` : '-'; };
        clickRows.push([`${c.engine}/${c.net}`, scope, k, rs.length, cell('inputDelay'), cell('processing'), cell('presentation'), cell('total')]);
      }
    }
  }
  const keyboardRows = combos.map((c) => {
    const k = c.interactions?.samples?.keyboardPalette;
    return [`${c.engine}/${c.net}`, k ? (k.ms == null ? 'miss' : r1(k.ms)) : '-', k?.events?.length ?? '-', k?.palette];
  });
  const endpointRows = [];
  for (const c of combos) for (const [p, v] of Object.entries(c.endpoints || {})) endpointRows.push([`${c.engine}/${c.net}`, p, v.ms.n, v.ms.p50, v.ms.p95, v.ms.max, v.errors]);
  const coldRows = combos.filter((c) => c.cold).map((c) => {
    const s = c.cold.summary;
    return [`${c.engine}/${c.net}`, s.ok + '/' + s.n, s.ready.p50, s.ready.p95, s.badges?.p50, s.badges?.p95, s.wsSockets?.p50, s.interactive.p50, s.interactive.p95, s.wsConnect.p50, s.wsConnect.p95, s.wsAllOpen.p50, s.lastWsOpen.p50, s.wsMaxConcurrentConnecting,
      s.sbRow?.p50, s.sbRow?.p95, s.term?.p50, s.term?.p95, s.healthEnd?.p50, s.lateFlips ? JSON.stringify(s.lateFlips) : '', s.loadingSamples];
  });
  const bootRows = combos.filter((c) => c.page?.bootWrites).map((c) => { const w = c.page.bootWrites; return [`${c.engine}/${c.net}`, w.writes, w.unchanged, w.skipped, w.removed, w.ms.n, w.ms.p50, w.ms.p95, w.ms.max]; });
  const cpuRows = combos.map((c) => [`${c.engine}/${c.net}`, c.cpu?.loomdPct?.p50, c.cpu?.ptydPct?.p50, c.page?.longtasks?.n, c.page?.longtasks?.totalMs, c.page?.timers?.p95, c.page?.ws?.msgPerSec, c.page?.ws?.kbPerSec]);
  const parts = [];
  parts.push('# Perf bench summary\n');
  parts.push(`- generated: ${new Date().toISOString()}`);
  parts.push(`- argo: ${BIN}`);
  parts.push(`- iterations: ${ITERS}, cold: ${COLD}, phase: ${PHASE}, soak: ${SOAK_MIN} min`);
  parts.push(`- load: 4 fake Agent CLIs streaming ANSI (50/100/150 lines/s, one 40-line burst every 15 s) + 2 shells in workspace A, 2 terminals in B and C\n`);
  parts.push('## Interactions (p50 / p95 / max)');
  parts.push(mdTable(['engine/net', 'interaction', 'n', 'p50', 'p95', 'max', 'unit'], rows));
  parts.push('\n## Cold start');
  parts.push(mdTable(['engine/net', 'ok', 'ready p50', 'ready p95', 'badges p50', 'badges p95', 'ws sockets p50', 'interactive p50', 'interactive p95', 'ws connect p50', 'ws connect p95', 'all ws open p50', 'last ws open p50', 'max concurrent connecting',
    'sidebar row p50', 'sidebar row p95', 'terminal p50', 'terminal p95', 'health end p50', 'late flips', 'samples with loading notice'], coldRows));
  const warmRows = [], flashRows = [];
  for (const c of combos) for (const mode of ['reload', 'reopen']) {
    const s = c.warmStarts?.summary?.[mode];
    if (!s) continue;
    const m = s.marks;
    const pp = (x) => (x?.n ? `${x.p50} / ${x.p95}` : '-');
    warmRows.push([`${c.engine}/${c.net}`, mode, s.ok + '/' + s.n, pp(m.frame), pp(m['first-contentful-paint']), pp(m.row), pp(m.content), pp(m.interactive), pp(m.live), pp(s.wsBeforeFirstIo)]);
    const f = s.flash;
    flashRows.push([`${c.engine}/${c.net}`, mode, pp(f.texts), pp(f.rowsRemoved), pp(f.tabsRemoved), pp(f.panesRemoved), pp(f.panesMissingAFrame), pp(f.focusMoves), f.cls ? pp(f.cls) : 'n/a', f.textsSeen.slice(0, 4).map((t) => `${t.text}×${t.count}`).join('; ').replace(/\|/g, '/')]);
  }
  if (warmRows.length) {
    parts.push('\n## Warm start (same context: localStorage + HTTP cache), ms since navigation, p50 / p95');
    parts.push(mdTable(['engine/net', 'mode', 'ok', 'first frame', 'FCP', 'first sidebar row', 'first visible terminal content', 'interactive', 'all live', 'WS before first io'], warmRows));
    parts.push('\n## Warm start flash probe (per start, p50 / p95)');
    parts.push(mdTable(['engine/net', 'mode', 'loading/empty texts', 'sidebar rows removed', 'tabs removed', 'panes removed', 'panes missing ≥1 frame', 'focus moves', 'CLS', 'texts seen'], flashRows));
  }
  parts.push('\n## Secondary metrics (ms unless noted)');
  parts.push(mdTable(['engine/net', 'interaction', 'metric', 'n', 'p50', 'p95', 'max'], secondary));
  if (CLICK_TIMING) {
    parts.push('\n## Agent row click parts (--click-timing; p50 / p95 ms)');
    parts.push(`Event Timing: ${combos.map((c) => `${c.engine} ${c.clickTiming?.eventTiming?.supported ? 'supported' : 'not supported'}`).join(', ')}. "marks" = event.timeStamp → first capture listener → last bubble listener → next frame's rAF callback (presentation is a lower bound: the paint follows).\n`);
    parts.push(mdTable(['engine/net', 'scope', 'source event', 'n', 'input delay', 'processing', 'presentation', 'total'], clickRows));
  }
  parts.push('\n## Command palette from the real Ctrl+Shift+P shortcut');
  parts.push(mdTable(['engine/net', 'first open ms', 'keydown events', 'opened'], keyboardRows));
  parts.push('\n## GET endpoints under load (ms)');
  parts.push(mdTable(['engine/net', 'endpoint', 'n', 'p50', 'p95', 'max', 'errors'], endpointRows));
  if (bootRows.length) {
    parts.push('\n## Boot snapshot writes during the interactions');
    parts.push(mdTable(['engine/net', 'writes', 'unchanged (skipped)', 'unconfirmed (skipped)', 'removed', 'n timed', 'p50 ms', 'p95 ms', 'max ms'], bootRows));
  }
  parts.push('\n## Page / CPU');
  parts.push(mdTable(['engine/net', 'argo CPU p50 %', 'ptyd tree CPU p50 %', 'long tasks', 'long task ms', 'timer p95 ms', 'WS msg/s', 'WS KB/s'], cpuRows));
  parts.push('\n## Soak');
  const soakRows = combos.filter((c) => c.soak).map((c) => [`${c.engine}/${c.net}`, c.soak.minutes, c.soak.domStart, c.soak.domEnd, c.soak.domDelta, c.soak.heapStartMB, c.soak.heapEndMB, c.soak.cpu?.loomdPct?.p50, c.soak.cpu?.ptydPct?.p50]);
  parts.push(soakRows.length ? mdTable(['engine/net', 'minutes', 'DOM start', 'DOM end', 'DOM delta', 'heap start MB', 'heap end MB', 'argo CPU p50', 'ptyd CPU p50'], soakRows) : '（本次未运行 soak）');
  const md = parts.join('\n') + '\n';
  fs.writeFileSync(path.join(OUT, 'summary.md'), md);
  fs.writeFileSync(path.join(OUT, 'summary.json'), JSON.stringify(combos, null, 1));
  say('summary -> ' + path.join(OUT, 'summary.md'));
}

// ---------------------------------------------------------------- main
const combos = [];
try {
  for (const engine of ENGINES) {
    for (const net of NETS) {
      combos.push(await runCombo(engine, net));
    }
  }
} finally {
  writeSummary(combos);
  try { loomd.kill('SIGTERM'); } catch { /* gone */ }
  await sleep(300);
  try { loomd.kill('SIGKILL'); } catch { /* gone */ }
}
say('done');
// Playwright/runtime handles and the ptyd tree must not keep this process (and
// the sandbox's PID namespace) alive after the run.
process.exit(0);
