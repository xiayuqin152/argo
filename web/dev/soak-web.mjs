#!/usr/bin/env node
// Web UI soak: a real loomd + ptyd + Chromium page under repeated workspace,
// terminal, browser pane, palette, settings, reconnect and Agent-event churn.
// It samples the page itself, not the daemon:
//
//   JS heap (CDP Runtime.getHeapUsage), DOM nodes and JS event listeners
//   (Performance.getMetrics), detached nodes (Runtime.queryObjects over
//   Node.prototype), every bus event's listener count (__loom.bus.m), live
//   xterm instances (__loom.term.termPool), open WebSockets and pending
//   setTimeout/setInterval timers (instrumented before the app loads).
//
// Usage:
//   node web/dev/soak-web.mjs --loomd /path/to/loomd [--rounds 50] [--out DIR]
//
// --inject-leak row|detached is a mutation check for the trend gate: it adds
// one never-removed sidebar row (attached) or one JS-held detached subtree per
// round, and the run must go red. Never use it for a normal soak.
//
// Exit status 1 when any tracked count grew past the round-1 baseline, the
// page stopped answering, or processes were left behind. --smoke is the short
// CI profile (12 rounds, sample every 3).
import { spawn, spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { fakeCLI } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { trendVerdict } from './soak-web-trend.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const has = (k) => argv.includes(k);
const opt = (k, d) => (has(k) ? argv[argv.indexOf(k) + 1] : d);
const int = (k, d) => {
  const v = Number(opt(k, d));
  if (!Number.isSafeInteger(v) || v < 0) throw new Error(`${k} 需要非负整数`);
  return v;
};
const SMOKE = has('--smoke');
const cfg = {
  bin: opt('--loomd', opt('--bin')),
  out: path.resolve(opt('--out', path.join(os.tmpdir(), `loom-web-soak-${new Date().toISOString().replace(/[:.]/g, '-')}`))),
  rounds: int('--rounds', SMOKE ? 12 : 50),
  sampleEvery: int('--sample-every', SMOKE ? 3 : 5),
  keep: has('--keep'),
  // Mutation checks for the trend gate. row: append one sidebar row per
  // round and never remove it (attached leak). detached: create and detach a
  // subtree per round and keep a JS reference (detached leak).
  injectLeak: opt('--inject-leak', ''),
};
if (!cfg.bin) { console.error('需要 --loomd <Argo 可执行文件>'); process.exit(2); }
if (cfg.rounds < 2 || cfg.sampleEvery < 1) throw new Error('rounds 至少 2，sample-every 至少 1');
if (cfg.injectLeak && !['row', 'detached'].includes(cfg.injectLeak)) throw new Error('--inject-leak 只支持 row 或 detached');
cfg.bin = fs.realpathSync(cfg.bin);
fs.mkdirSync(cfg.out, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const now = () => Date.now();
const runId = crypto.randomBytes(4).toString('hex');
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `loom-web-soak-${runId}-`)));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const STATE = path.join(base, 'state');
const DATA = path.join(base, 'data');
const CONFIG = path.join(base, 'config');
const CACHE = path.join(base, 'cache');
const RUNTIME = path.join(base, 'run');
for (const d of [HOME, BIN, STATE, DATA, path.join(CONFIG, 'loom'), CACHE, RUNTIME]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {
  PATH: safePath(BIN), HOME, LANG: 'C.UTF-8', TZ: process.env.TZ || 'UTC',
  TERM: 'xterm-256color', SHELL: '/bin/bash',
  XDG_STATE_HOME: STATE, XDG_DATA_HOME: DATA, XDG_CONFIG_HOME: CONFIG, XDG_CACHE_HOME: CACHE, XDG_RUNTIME_DIR: RUNTIME,
  LOOM_CLI_PATH: BIN, SOAK_MARK: runId,
};

const logFile = fs.openSync(path.join(cfg.out, 'events.log'), 'a');
const log = (msg) => {
  const line = `${new Date().toISOString()} ${msg}`;
  fs.writeSync(logFile, line + '\n');
  console.log(line);
};
const problems = [];
const problem = (msg) => { problems.push(msg); log('问题：' + msg); };

// ---------------------------------------------------------------- fixtures

fs.symlinkSync(cfg.bin, path.join(BIN, 'argo'));
// A Claude stand-in: writes hook events and transcript records, so the page
// gets real Agent state over the window socket's "agents" feed. No model, no network.
const agentScript = fakeCLI(path.resolve(cfg.bin), `#!/bin/sh
if [ "$1" = --version ]; then echo 'soak fixture (Claude Code)'; exit 0; fi
if [ "$1" = agents ]; then printf '[]\\n'; exit 0; fi
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
P="$HOME/.claude/projects/$(printf %s "$PWD" | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$P"
T="$P/$sid.jsonl"
seq=0
now() { date -u +%Y-%m-%dT%H:%M:%S.000Z; }
hook() { printf '{"hook_event_name":"%s","session_id":"%s","transcript_path":"%s","cwd":"%s"%s}' "$1" "$sid" "$T" "$PWD" "$2" | "$LOOMD" hook; }
rec() { seq=$((seq+1)); printf '{"type":"%s","sessionId":"%s","cwd":"%s","timestamp":"%s","uuid":"%s-%s","message":%s}\\n' "$1" "$sid" "$PWD" "$(now)" "$sid" "$seq" "$2" >> "$T"; }
hook SessionStart ',"source":"startup"'
echo "web soak agent ready"
i=0
while :; do
  i=$((i+1))
  rec user '{"role":"user","content":"turn '$i' please run the checks"}'
  hook UserPromptSubmit ',"prompt":"turn '$i'"'
  printf '\\033[36msoak agent turn %s: working\\033[0m\\n' "$i"
  hook PreToolUse ',"tool_name":"Bash","tool_use_id":"tu'$i'","tool_input":{"command":"echo '$i'"}'
  rec assistant '{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu'$i'","name":"Bash","input":{"command":"echo '$i'"}}]}'
  sleep 1
  hook PostToolUse ',"tool_name":"Bash","tool_use_id":"tu'$i'","tool_response":{"stdout":"'$i'"}'
  rec assistant '{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"turn '$i' done"}]}'
  hook Stop ''
  sleep 1
done
`);
fs.writeFileSync(path.join(BIN, 'soakagent'), agentScript, { mode: 0o755 });
fs.writeFileSync(path.join(CONFIG, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'SoakAgent', engine: 'claude', command: 'soakagent' }],
}), { mode: 0o600 });

// Three projects, each with two roots so switching workspace *and* context is
// real. Six repositories in total.
const WORK = path.join(HOME, 'work');
const repoOf = (i) => path.join(WORK, `repo-${i}`);
for (let i = 0; i < 6; i++) {
  const r = repoOf(i);
  fs.mkdirSync(path.join(r, 'pkg'), { recursive: true });
  fs.writeFileSync(path.join(r, 'pkg', 'main.go'), `package pkg\n\nfunc Soak${i}() int { return ${i} }\n`);
  const git = (...a) => spawnSync('git', ['-c', 'user.name=soak', '-c', 'user.email=soak@example.com', ...a], { cwd: r, env, encoding: 'utf8' });
  git('init', '-q', '-b', 'main'); git('add', '.'); git('commit', '-qm', 'init');
}

// ---------------------------------------------------------------- loomd

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
const tokenRun = spawnSync(cfg.bin, ['token'], { env, encoding: 'utf8' });
const token = tokenRun.stdout.trim();
if (!/^[0-9a-f]{64}$/.test(token)) { console.error('取不到 token：' + tokenRun.stderr); process.exit(2); }
const AUTH = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
async function api(method, p, body, ok = [200]) {
  const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(20000) });
  const text = await res.text();
  if (!ok.includes(res.status)) throw new Error(`${method} ${p}: HTTP ${res.status} ${text.slice(0, 200)}`);
  return text ? JSON.parse(text) : null;
}
const until = async (fn, msg, ms = 20000) => {
  const end = now() + ms;
  let last;
  while (now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw new Error(`等待超时：${msg}（${JSON.stringify(last)}）`);
};

let serve = null;
let chrome = null;
let page = null;
const pids = { loomd: 0, ptyd: 0 };
let logFd = 0;
function startServe() {
  serve = spawn(cfg.bin, ['serve', '--local', '--port', String(port)], { env, stdio: ['ignore', logFd, logFd], detached: true });
  pids.loomd = serve.pid;
  return serve;
}

function readProc(pid, name) {
  try { return fs.readFileSync(`/proc/${pid}/${name}`); } catch { return null; }
}
function runProcesses() {
  const out = [];
  const markers = [`SOAK_MARK=${runId}\0`, `HOME=${HOME}\0`, `XDG_STATE_HOME=${STATE}\0`];
  for (const e of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(e)) continue;
    const environ = readProc(e, 'environ');
    if (!environ || !markers.some((m) => environ.includes(m))) continue;
    if (readProc(e, 'stat')?.toString().split(') ')[1]?.startsWith('Z ')) continue;
    const args = (readProc(e, 'cmdline') || Buffer.alloc(0)).toString().split('\0').filter(Boolean);
    out.push({ pid: Number(e), args });
  }
  return out;
}

// ---------------------------------------------------------------- page instrumentation

// Runs before any app module. A subclassed WebSocket and wrapped timers keep
// an exact count of what is still open/pending; nothing in the app is changed.
const INSTRUMENT = `(() => {
  const W = window;
  const rec = W.__soakCounts = { wsOpen: 0, wsTotal: 0, wsByKind: {}, sockets: new Set(), timeouts: new Set(), intervals: new Set(), intervalInfo: new Map() };
  const NativeWS = W.WebSocket;
  W.WebSocket = class SoakWebSocket extends NativeWS {
    constructor(url, protocols) {
      super(url, protocols);
      const u = String(url);
      const kind = (u.match(/\\/api\\/([^/?]+)/) || [])[1] || 'other';
      rec.wsOpen++; rec.wsTotal++; rec.sockets.add(this);
      rec.wsByKind[kind] = (rec.wsByKind[kind] || 0) + 1;
      this.addEventListener('close', () => {
        rec.wsOpen--; rec.sockets.delete(this);
        rec.wsByKind[kind] = (rec.wsByKind[kind] || 0) - 1;
      });
    }
  };
  // A transport loss as the page sees it: every socket closes, then the app's
  // own reconnect policy brings them back. Chromium's offline emulation does
  // not tear down existing WebSockets, so this is the deterministic form.
  W.__soakDropSockets = () => {
    const open = [...rec.sockets];
    for (const ws of open) { try { ws.close(); } catch {} }
    return open.length;
  };
  const st = W.setTimeout.bind(W), ct = W.clearTimeout.bind(W);
  W.setTimeout = (fn, ms, ...a) => {
    if (typeof fn !== 'function') return st(fn, ms, ...a);
    let id;
    const run = (...x) => { rec.timeouts.delete(id); fn(...x); };
    id = st(run, ms, ...a);
    rec.timeouts.add(id);
    return id;
  };
  W.clearTimeout = (id) => { rec.timeouts.delete(id); return ct(id); };
  const si = W.setInterval.bind(W), ci = W.clearInterval.bind(W);
  W.setInterval = (fn, ms, ...a) => {
    if (typeof fn !== 'function') return si(fn, ms, ...a);
    const id = si(fn, ms, ...a);
    rec.intervals.add(id);
    rec.intervalInfo.set(id, { ms, stack: String(new Error().stack || '').split('\\n').slice(2, 6).join(' <- ') });
    return id;
  };
  W.clearInterval = (id) => { rec.intervals.delete(id); rec.intervalInfo.delete(id); return ci(id); };
})()`;

async function detachedNodes() {
  const proto = await page.send('Runtime.evaluate', { expression: 'Node.prototype', objectGroup: 'soak-detached', returnByValue: false });
  const q = await page.send('Runtime.queryObjects', { prototypeObjectId: proto.result.objectId, objectGroup: 'soak-detached' });
  const r = await page.send('Runtime.callFunctionOn', {
    objectId: q.objects.objectId,
    // The queried objects include the prototype itself and cross-realm
    // wrappers whose Node getters throw "Illegal invocation"; skip those.
    functionDeclaration: `function(){
      let all = 0, detached = 0, tabs = 0; const tally = new Map(); const panes = [];
      for (const n of this) {
        try {
          if (!(n instanceof Node)) continue;
          all++;
          if (n.isConnected) continue;
          detached++;
          let k = '#' + n.nodeName;
          if (n.nodeType === 1) {
            const cls = String(n.className || '').split(/\\s+/).filter(Boolean).slice(0, 3).join('.');
            k = n.tagName.toLowerCase() + (cls ? '.' + cls : '');
            if (n.classList.contains('tab') && n.hasAttribute('data-tab')) tabs++;
            if (n.classList.contains('pane')) panes.push(n.dataset.pane || ('kind:' + n.dataset.term));
          }
          tally.set(k, (tally.get(k) || 0) + 1);
        } catch {}
      }
      return { all, detached, tabs, top: [...tally].sort((a, b) => b[1] - a[1]).slice(0, 10), panes: panes.slice(0, 30) };
    }`,
    returnByValue: true,
  });
  await page.send('Runtime.releaseObjectGroup', { objectGroup: 'soak-detached' });
  return r.result.value;
}

const busCounts = () => page.evaluate(`(() => {
  const out = {};
  for (const [ev, set] of __loom.bus.m) out[ev] = set.size;
  return out;
})()`);

const pageCounts = () => page.evaluate(`(() => ({
  xtermLive: __loom.term.termPool.live().length,
  xtermPanes: __loom.term.termPool.panes.size,
  xtermLines: [...__loom.term.termPool.panes.values()].reduce((n, p) => n + (p.term?.buffer?.active?.length || 0), 0),
  xtermDom: document.querySelectorAll('.xterm').length,
  panes: __loom.term.allPanes().length,
  browserPanes: __loom.browser._debug.panes.size,
  workspace: __loom.app.wsId,
  agentsByWs: __loom.app.agentsByWs.size,
  terms: __loom.app.terms.size,
  visibility: document.visibilityState,
  focused: document.hasFocus(),
}))()`);

const timerAndWs = () => page.evaluate(`(() => {
  const c = window.__soakCounts;
  return { wsOpen: c.wsOpen, wsTotal: c.wsTotal, wsByKind: { ...c.wsByKind }, timeouts: c.timeouts.size, intervals: c.intervals.size };
})()`);

// Attached DOM grouped by the page's top-level containers. A leak must show up
// in one of these; a transient panel/toast shows up in overlays/sidebar and
// then disappears when the page settles.
const attachedDom = () => page.evaluate(`(() => {
  const size = (el) => el ? el.querySelectorAll('*').length : 0;
  const id = (x) => document.getElementById(x);
  const classes = {};
  for (const sel of ['.toast', '.toasts', '.palette', '.menu', '.dialog', '.backdrop',
    '.pane', '.pane.bw-pane', '.agent-card', '.agent-row', '.ws-card', '.code-frame',
    '.settings-panel', '.settings-tab', '.settings-section-body', '.xterm',
    '.tab', '.bw-tab', '.pane-term']) classes[sel] = document.querySelectorAll(sel).length;
  return {
    total: document.querySelectorAll('*').length,
    titlebar: size(id('titlebar')), sidebar: size(id('sidebar')), center: size(id('center')),
    code: size(id('code')), settings: size(id('settings')), statusbar: size(id('statusbar')), overlays: size(id('overlays')),
    bodyExtra: [...document.body.children].filter((e) => e.id !== 'app' && e.id !== 'overlays')
      .map((e) => (e.id ? '#' + e.id : '.' + String(e.className).split(/\\s+/)[0]) + '=' + size(e)),
    classes,
  };
})()`);

let sampleNo = 0;
const samples = [];
const perfMetrics = async () => Object.fromEntries((await page.send('Performance.getMetrics')).metrics.map((m) => [m.name, m.value]));
async function sample(round, phase, { record = true, ensureIdle = true } = {}) {
  const t = performance.now();
  for (let attempt = 0; attempt < 5; attempt++) {
    // Every sample lands on the same settled state: deferred renders get two
    // frames, then the application DOM must be quiet.
    if (ensureIdle) await waitIdle();
    await page.send('HeapProfiler.collectGarbage');
    const heap = await page.send('Runtime.getHeapUsage');
    // Read the DOM metrics on both sides of the (slower) queries. Chromium can
    // run page tasks between two CDP replies, so a render that lands in the
    // middle would otherwise make domNodes and attachedDom describe different
    // states. Agreement means this sample saw one stable state.
    const before = await perfMetrics();
    const dom = await detachedNodes();
    const bus = await busCounts();
    const pageM = await pageCounts();
    const counters = await timerAndWs();
    const attached = await attachedDom();
    const intervalStacks = await page.evaluate(`[...__soakCounts.intervalInfo.values()].map((x) => x.ms + ' ' + x.stack)`);
    const after = await perfMetrics();
    const stable = before.Nodes === after.Nodes && before.JSEventListeners === after.JSEventListeners &&
      attached.classes['.agent-row'] === 0 && attached.classes['.agent-card'] === 0;
    if (!stable && attempt < 4) continue;
    if (!stable) problem('采样期间页面仍在变化：DOM/监听器在两次读取之间发生了变化');
    const busTotal = Object.values(bus).reduce((a, n) => a + n, 0);
    const row = {
      round, phase,
      heapBytes: heap.usedSize,
      domNodes: before.Nodes,
      jsListeners: before.JSEventListeners,
      documents: before.Documents,
      detachedNodes: dom.detached,
      allNodeObjects: dom.all,
      detachedTop: dom.top.map(([k, n]) => `${k}=${n}`).join(';'),
      detachedPanes: dom.panes.join(','),
      attached,
      busEvents: Object.keys(bus).length,
      busListeners: busTotal,
      ...pageM,
      ...counters,
      intervalStacks,
      sampleMs: Math.round(performance.now() - t),
    };
    if (!record) return { ...row, bus };
    samples.push({ ...row, bus });
    sampleNo++;
    log(`采样 #${sampleNo}（第 ${round} 轮）：${JSON.stringify(row)}`);
    return row;
  }
}

// Resolve after `ms` without an application-DOM mutation (capped at 5 s).
// Terminal output continuously touches xterm's canvas/scrollbar DOM; those are
// not app-level renders and must not restart the window, or every quiet wait
// would run to its cap. Condition, not a fixed pre-judgement sleep.
const quiet = (ms = 200) => page.evaluate(`new Promise((resolve) => {
  let timer = 0;
  const done = () => { clearTimeout(timer); clearTimeout(limit); mo.disconnect(); resolve(true); };
  const isTerminal = (n) => {
    const el = n && n.nodeType === 1 ? n : n && n.parentElement;
    return !!el && el.closest && !!el.closest('.xterm, .xterm-host');
  };
  const mo = new MutationObserver((records) => {
    if (!records.some((r) => !isTerminal(r.target))) return;
    clearTimeout(timer); timer = setTimeout(done, ${ms});
  });
  mo.observe(document.body, { subtree: true, childList: true, attributes: true, characterData: true });
  timer = setTimeout(done, ${ms});
  const limit = setTimeout(done, 5000);
})`);

// Let two animation frames run, so requestAnimationFrame-deferred renders
// (palette repaint, sidebar render, terminal fit) land before the next quiet
// window. Chromium can run page tasks between two CDP replies, so sampling
// without this can read a state that is already gone by the next CDP call.
const twoFrames = () => page.evaluate(`new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`);

// Wait for the page to be idle: this round's palette/settings/menus/toasts,
// temporary browser pane and Agent rows are gone, then a quiet window, two
// animation frames, and a second quiet window.
async function waitIdle() {
  await until(() => page.evaluate(`(() => {
    const hiddenSettings = document.getElementById('settings')?.hidden !== false;
    return !document.querySelector('.palette, .menu, .dialog, .backdrop, .toast') &&
      hiddenSettings &&
      __loom.browser._debug.panes.size === 0 &&
      __loom.term.allPanes().length <= 3 &&
      document.querySelectorAll('.agent-row, .agent-card').length === 0;
  })()`), '页面空闲', 20000);
  await quiet();
  await twoFrames();
  await quiet();
}

// Five settled samples, element-wise minimum. Transient DOM (an in-flight
// render, a toast, a card being replaced) cannot win against the minimum; a
// real leak raises every sample.
async function settledMin(phase, count = 5) {
  const rows = [];
  for (let i = 0; i < count; i++) rows.push(await sample(-1, phase, { record: false }));
  const min = {};
  for (const key of Object.keys(rows[0])) {
    if (typeof rows[0][key] === 'number') min[key] = Math.min(...rows.map((r) => r[key]));
  }
  min.bus = {};
  for (const ev of new Set(rows.flatMap((r) => Object.keys(r.bus)))) {
    min.bus[ev] = Math.min(...rows.map((r) => r.bus[ev] ?? 0));
  }
  // Top-level container minima too, so the report can name what moved.
  min.attached = {};
  for (const key of ['total', 'titlebar', 'sidebar', 'center', 'code', 'settings', 'statusbar', 'overlays']) {
    min.attached[key] = Math.min(...rows.map((r) => r.attached[key]));
  }
  min.attached.classes = {};
  for (const sel of Object.keys(rows[0].attached.classes)) min.attached.classes[sel] = Math.min(...rows.map((r) => r.attached.classes[sel]));
  min.attached.bodyExtra = rows[0].attached.bodyExtra;
  return min;
}

// ---------------------------------------------------------------- page actions


async function switchTo(ws, ctx) {
  await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(ws)})`);
  await until(() => page.evaluate(`__loom.app.wsId === ${JSON.stringify(ws)}`), `切到工作区 ${ws}`);
  if (ctx) {
    await page.evaluate(`__loom.switchContext(${JSON.stringify(ctx)})`);
    await until(() => page.evaluate(`__loom.app.ui.ctx === ${JSON.stringify(ctx)}`), `切到上下文 ${ctx}`);
  }
  // The page loads terminals/agents per workspace; wait until its lists settle.
  await until(() => page.evaluate(`!!__loom.term.workspaceStatus && __loom.term.workspaceStatus() === 'ready'`), '工作区终端列表就绪');
  await sleep(50);
}
// Switching workspaces clears the strip and can hide a reference chain between
// consecutive renders. Keep one tab visible through a burst of title events.
async function checkTabRetention(id) {
  const before = await detachedNodes();
  await page.evaluate(`(() => {
    const id = ${JSON.stringify(id)};
    const { title, pinned } = __loom.app.terms.get(id);
    const host = __loom.activeHostID();
    for (let i = 0; i < 60; i++) __loom.term.applyTerminalTitle(host, id, 'title-update-' + i, true);
    if (!document.querySelector('.tabs [data-tab] .label')?.textContent.includes('title-update-59')) {
      throw new Error('标签标题未更新');
    }
    __loom.term.applyTerminalTitle(host, id, title, !!pinned);
  })()`);
  await twoFrames();
  await page.send('HeapProfiler.collectGarbage');
  const after = await detachedNodes();
  log(`同一标签更新 60 次，已移除的标签仍被引用 ${before.tabs} → ${after.tabs}`);
  if (after.tabs > before.tabs + 1) problem('标签标题更新持续保留已移除的标签');
}
async function openCloseTerminal(cwd) {
  const info = await page.evaluate(`__loom.term.newTerminal(${JSON.stringify(cwd)})`);
  if (!info || !info.id) throw new Error('页面没有新建终端');
  log(`本轮临时终端 ${info.id}`);
  const key = `terminal:${info.id}`;
  await until(() => page.evaluate(`!!__loom.term.paneOf(${JSON.stringify(info.id)})`), '新终端 pane');
  await page.evaluate(`__loom.term.closePane(${JSON.stringify(key)}, { ask: false })`);
  await until(() => page.evaluate(`!__loom.term.paneOf(${JSON.stringify(info.id)})`), '新终端关闭');
  await until(async () => {
    const res = await fetch(`${BASE}/api/terminals/${info.id}`, { headers: AUTH });
    return res.status === 404;
  }, '新终端从 Argo 删除');
}
async function browserPane() {
  const ok = await page.evaluate('__loom.browser.newBrowserPane()');
  if (!ok) throw new Error('页面没有新建浏览器窗格');
  const id = await until(() => page.evaluate(`(() => { const p = [...__loom.browser._debug.panes.values()].filter((x) => !x.st.run).at(-1); return p ? p.key : null; })()`), '浏览器窗格');
  await page.evaluate(`__loom.term.closePane(${JSON.stringify(id)}, { ask: false })`);
  await until(() => page.evaluate(`!__loom.browser._debug.panes.has(${JSON.stringify(id.replace(/^browser:/, ''))})`), '浏览器窗格关闭');
}
async function palette() {
  await page.evaluate(`window.__soakPalette = import('/js/palette.js')`);
  await page.evaluate('__soakPalette.then((m) => m.openPalette("contexts"))');
  await until(() => page.evaluate(`!!document.querySelector('.palette')`), '⌘K 面板打开');
  await page.evaluate('__soakPalette.then((m) => m.closePalette())');
  await until(() => page.evaluate(`!document.querySelector('.palette')`), '⌘K 面板关闭');
}
async function settings() {
  await page.evaluate(`window.__soakSettings = import('/js/settings.js')`);
  await page.evaluate('__soakSettings.then((m) => m.openSettings())');
  await until(() => page.evaluate(`!document.getElementById('settings')?.hidden`), '设置页打开');
  await page.evaluate('__soakSettings.then((m) => m.closeSettings({ focus: false }))');
  await until(() => page.evaluate(`document.getElementById('settings')?.hidden`), '设置页关闭');
}
async function disconnectReconnect() {
  // Chromium's offline emulation does not tear down an already-open
  // WebSocket, and restarting serve races with its supervisor. Close every
  // page socket instead: the app sees a real transport loss and runs its own
  // reconnect policy (LiveSocket/agents/browser/terminal IO) against the same
  // daemon.
  const before = await page.evaluate('({ open: __soakCounts.wsOpen, kinds: { ...__soakCounts.wsByKind } })');
  const closed = await page.evaluate('__soakDropSockets()');
  if (!closed) throw new Error('页面没有可断开的 WebSocket');
  await until(() => page.evaluate(`__soakCounts.wsOpen < ${before.open}`), 'WebSocket 断开');
  // The app's automatic cycle is budgeted (3 attempts). A dev-machine
  // reconnect is exactly the moment the status bar's retry resets it, so do
  // that once; otherwise sockets closed together can exhaust their budget
  // while the browser is still re-opening the others.
  await page.evaluate(`(async () => {
    const api = await import('/js/api.js');
    const util = await import('/js/util.js');
    api.retryAllSockets();
    util.bus.emit('manual-reconnect');
  })()`);
  // The core streams must come back: terminal output, Agent state, UI events
  // and the browser directory. A watch socket may return 4005 (inotify
  // exhausted) and stay closed; that is a documented definitive state, not a
  // lost transport, so it is not required here.
  const need = { terminals: before.kinds.terminals || 0, agents: before.kinds.agents || 0, ui: before.kinds.ui || 0, browser: before.kinds.browser || 0 };
  try {
    await until(() => page.evaluate(`(() => { const k = __soakCounts.wsByKind; const need = ${JSON.stringify(need)}; return Object.keys(need).every((x) => (k[x] || 0) >= need[x]); })()`), '核心 WebSocket 恢复', 40000);
  } catch (e) {
    log(`断线后 WebSocket：${JSON.stringify(await page.evaluate(`({ kinds: { ...__soakCounts.wsByKind }, open: __soakCounts.wsOpen, status: __loom.term.workspaceStatus() })`))}`);
    throw e;
  }
  await until(() => page.evaluate(`__loom.term.workspaceStatus() === 'ready'`), '重连后终端列表就绪', 30000);
  await until(() => page.evaluate(`__loom.hostApi(__loom.activeHostID()).health({ quiet: true }).then(() => true, () => false)`), '重连后页面 HTTP 可用', 20000);
}
async function agentEvent(ws, cwd, ctx) {
  const a = await api('POST', '/api/agents', { ws, cwd, profile: 'SoakAgent', context: ctx, cols: 100, rows: 30 });
  const run = a.agent.run;
  await until(() => page.evaluate(`(__loom.app.agentsByWs.get(${JSON.stringify(ws)}) || []).some((x) => x.run === ${JSON.stringify(run)})`), '页面收到 agents 事件', 15000);
  await fetch(`${BASE}/api/terminals/${a.id}`, { method: 'DELETE', headers: AUTH });
  await until(async () => (await fetch(`${BASE}/api/terminals/${a.id}`, { headers: AUTH })).status === 404, 'Agent 终端删除');
}

// ---------------------------------------------------------------- run

let exitCode = 0;
let tearingDown = null;
const teardown = () => (tearingDown ||= doTeardown());
async function doTeardown() {
  try { page?.close?.(); } catch { /* gone */ }
  if (chrome) { try { await chrome.close(); } catch { /* gone */ } }
  if (serve && serve.exitCode === null && serve.signalCode === null) {
    // serve --local may fork a dev child; kill the process group, then the
    // marked-process sweep below is the final safety net.
    try { process.kill(-serve.pid, 'SIGTERM'); } catch { try { serve.kill('SIGTERM'); } catch { /* gone */ } }
    await Promise.race([new Promise((r) => serve.once('exit', r)), sleep(15000)]);
    if (serve.exitCode === null && serve.signalCode === null) { try { process.kill(-serve.pid, 'SIGKILL'); } catch { serve.kill('SIGKILL'); } problem('Argo 15 秒内没有响应 SIGTERM，已 SIGKILL'); }
  }
  // ptyd outlives loomd by design; only exact PIDs carrying this run's marker.
  for (const p of runProcesses()) {
    if (p.pid === pids.ptyd || p.args.some((a) => a.includes('ptyd')) || p.args.some((a) => a.includes('chrome'))) {
      try { process.kill(p.pid, 'SIGTERM'); } catch { /* gone */ }
    }
  }
  for (let i = 0; i < 100 && runProcesses().length; i++) await sleep(100);
  const left = runProcesses();
  for (const p of left) { try { process.kill(p.pid, 'SIGKILL'); } catch { /* gone */ } }
  await sleep(300);
  const remaining = runProcesses();
  fs.writeFileSync(path.join(cfg.out, 'cleanup.json'), JSON.stringify({ runId, base, pids, chromePid: chrome?.proc.pid, remaining }, null, 2));
  if (!cfg.keep) { try { fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 }); } catch { /* overlay perms */ } }
  return remaining;
}
const onSignal = async (sig) => { log(`收到 ${sig}，清理后退出`); await teardown(); process.exit(130); };
process.on('SIGINT', () => onSignal('SIGINT'));
process.on('SIGTERM', () => onSignal('SIGTERM'));

const growth = [];
try {
  log(`配置：${JSON.stringify({ ...cfg, bin: undefined })}`);
  log(`私有目录 ${base}，端口 ${port}，标记 SOAK_MARK=${runId}`);
  logFd = fs.openSync(path.join(cfg.out, 'loomd.log'), 'a');
  startServe();
  await until(async () => (await fetch(`${BASE}/api/health`, { headers: AUTH })).ok, 'Argo 健康检查', 30000);
  pids.ptyd = (await until(() => runProcesses().find((p) => p.args.includes('ptyd')), 'ptyd 进程', 15000)).pid;
  log(`argo pid ${pids.loomd}，ptyd pid ${pids.ptyd}`);

  // Three workspaces, each a project with two roots (two contexts).
  const projects = [];
  for (let i = 0; i < 3; i++) {
    const roots = [repoOf(i * 2), repoOf(i * 2 + 1)];
    const ws = await createProjectFixture((p, b, m) => api(m, p, b), `soak-web-${i}`, roots);
    projects.push({ ws, roots, ctx: roots.map((r) => `root:${r}`) });
  }
  // Six terminals: two per workspace, one per context. Four keep streaming.
  const terminals = [];
  for (let i = 0; i < 6; i++) {
    const p = projects[Math.floor(i / 2)];
    const cwd = p.roots[i % 2];
    const command = i < 4
      ? ['sh', '-c', i % 2 === 0
        ? `i=0; while :; do i=$((i+1)); printf '\\033[3%dm soak stream ${i} output line\\033[0m\\n' $((i%7)); sleep 0.15; done`
        : `i=0; while :; do i=$((i+1)); echo "soak slow ${i}"; sleep 1; done`]
      : ['cat'];
    const t = await api('POST', '/api/terminals', { ws: p.ws.id, cwd, context: p.ctx[i % 2], command, cols: 100, rows: 30, title: `soak-${i}` });
    terminals.push(t);
  }
  log(`已创建 3 个工作区、6 个终端（4 个持续输出）`);

  chrome = await launchChrome(['--window-size=1280,900'], env);
  page = await connectPage(chrome.port);
  await page.send('Runtime.enable'); await page.send('Page.enable'); await page.send('Performance.enable');
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: INSTRUMENT });
  // This soak covers terminals, Agents, panels and reconnects. Keep the
  // separately served VS Code workbench out of it: loading three workbenches
  // is a one-time, environment-dependent 4k-listener/80 MiB event that would
  // swamp the page measurements. A hidden, empty editor layout makes the
  // baseline deterministic.
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `try {
      for (const id of ${JSON.stringify(projects.map((p) => p.ws.id))}) {
        const k = 'loom.ws.' + id;
        const ui = JSON.parse(localStorage.getItem(k) || '{}');
        ui.codeHidden = true;
        ui.editorTabs = { tabs: [], active: null, manual: true };
        ui.editorState = 1;
        localStorage.setItem(k, JSON.stringify(ui));
      }
    } catch {}`,
  });
  page.on('Runtime.exceptionThrown', (p) => {
    const text = p.exceptionDetails.exception?.description || p.exceptionDetails.text || '';
    // The editor iframe is a separately served VS Code build; a failure there
    // is not this page's leak behavior.
    if (/\/vscode\//.test(text) || /\/vscode\//.test(p.exceptionDetails.url || '')) return;
    problem(`页面异常：${text}`);
  });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => page.evaluate(`document.documentElement.dataset.ready === '1' && !!window.__loom`), '页面就绪', 60000);
  log('Chromium 页面已就绪');

  await switchTo(projects[0].ws.id, projects[0].ctx[0]);
  await checkTabRetention(terminals[0].id);

  // Warm every workspace and context so all six terminals have live xterms,
  // every workspace has its sockets, and palette/settings/terminal catalogs
  // have built their one-time DOM and listeners. Two full cycles plus margin:
  // the first focus/fit of some panes registers its listeners a frame later.
  const WARM_ROUNDS = 10;
  const runRound = async (seq) => {
    const p = projects[((seq - 1) % projects.length + projects.length) % projects.length];
    const ctx = p.ctx[seq % 2];
    const cwd = p.roots[seq % 2];
    await switchTo(p.ws.id, ctx);
    await openCloseTerminal(cwd);
    await browserPane();
    await palette();
    await settings();
    await disconnectReconnect();
    await agentEvent(p.ws.id, cwd, ctx);
    // Mutation checks: one new, never-removed object per round. A real leak
    // must be caught by the settled final check and by the trend gate.
    if (cfg.injectLeak === 'row') {
      await page.evaluate(`(() => {
        const row = document.createElement('div');
        row.className = 'soak-leak';
        for (let i = 0; i < 10; i++) { const s = document.createElement('span'); s.textContent = 'leak'; row.append(s); }
        document.getElementById('sidebar').append(row);
        return true;
      })()`);
    } else if (cfg.injectLeak === 'detached') {
      await page.evaluate(`(() => {
        const box = document.createElement('div');
        for (let i = 0; i < 10; i++) { const s = document.createElement('span'); s.textContent = 'leak'; box.append(s); }
        (window.__soakLeakHeld || (window.__soakLeakHeld = [])).push(box);
        return true;
      })()`);
    }
  };
  for (let i = 0; i < WARM_ROUNDS; i++) await runRound(i);
  await sleep(500);
  await sample(0, 'warm');

  const LEAK_KEYS = ['domNodes', 'detachedNodes', 'jsListeners', 'busListeners', 'xtermLive', 'xtermPanes', 'xtermDom', 'panes', 'browserPanes', 'wsOpen', 'timeouts', 'intervals', 'terms', 'agentsByWs'];
  // Exact for identity/live-object counts; a small constant for DOM/listener
  // snapshots (one frame's decorations may be in flight) and pending timeouts.
  const ALLOWANCE = { domNodes: 50, detachedNodes: 50, jsListeners: 50, timeouts: 10 };
  // Baseline after the page's one-time shape is final. Under load a settings
  // rebuild can add a lazily registered section after the first rounds; taking
  // the baseline there would turn that one-time step into a false growth.
  const BASELINE_ROUND = Math.min(cfg.rounds, Math.max(3, Math.ceil(cfg.rounds / 10)));
  // Contexts mount lazily. The last round may have visited one or both
  // directories. Measure the same two mounted terminals at both endpoints.
  const settledWorkspace = async (phase) => {
    const p = projects[0];
    for (const ctx of p.ctx) await switchTo(p.ws.id, ctx);
    return settledMin(phase);
  };
  let baseline = null;
  for (let round = 1; round <= cfg.rounds; round++) {
    await runRound(WARM_ROUNDS + round);
    if (round % cfg.sampleEvery === 0 || round === 1 || round === cfg.rounds) await sample(round, 'churn');
    if (round === BASELINE_ROUND) baseline = await settledWorkspace('baseline');
    if (round % 10 === 0) log(`第 ${round}/${cfg.rounds} 轮完成`);
  }
  // Final value: let the page settle, then take the minimum of several
  // samples. A panel/menu/toast/card from the last round cannot be counted.
  const last = await settledWorkspace('final');
  const attachedDelta = {};
  for (const key of ['total', 'titlebar', 'sidebar', 'center', 'code', 'settings', 'statusbar', 'overlays']) {
    attachedDelta[key] = last.attached[key] - baseline.attached[key];
  }
  const classDelta = {};
  for (const sel of Object.keys(last.attached.classes)) {
    const d = last.attached.classes[sel] - (baseline.attached.classes[sel] ?? 0);
    if (d !== 0) classDelta[sel] = d;
  }
  log(`最终 attached DOM（基线→最终）：容器 ${JSON.stringify(attachedDelta)}，选择器 ${JSON.stringify(classDelta)}`);

  // Settled final vs settled baseline.
  for (const key of LEAK_KEYS) {
    const a = baseline[key];
    const b = last[key];
    if (typeof a !== 'number' || typeof b !== 'number') continue;
    const limit = a + (ALLOWANCE[key] ?? 0);
    const grew = b > limit;
    growth.push({ key, baseline: a, last: b, limit, grew, delta: b - a });
    if (grew) problem(`${key} 从 ${a} 增长到 ${b}（允许上限 ${limit}）`);
  }
  // Second-half trend on the raw per-round series. The trailing minimum
  // collapses A,B alternation (two valid page states) to the lower state, so
  // alternation cannot look monotone; a real leak still rises in every window.
  const halfStart = Math.max(1, Math.ceil(cfg.rounds / 2));
  const trends = [];
  for (const key of LEAK_KEYS) {
    const part = samples.filter((r) => r.round >= halfStart && Number.isFinite(r[key]));
    if (part.length < 3) continue;
    const verdict = trendVerdict(part.map((r) => r[key]), { allowance: ALLOWANCE[key] ?? 0 });
    trends.push({ key, from: part[0].round, to: part.at(-1).round, ...verdict });
    if (verdict.rising) problem(`${key} 后半段单调增长：${verdict.reason}（${part[0].round}→${part.at(-1).round} 轮）`);
  }
  // Per-event bus listeners: the emitter map must not accumulate entries or
  // listeners for any event.
  const busGrew = [];
  for (const [ev, n] of Object.entries(last.bus)) {
    const before = baseline.bus[ev] ?? 0;
    if (n > before) busGrew.push({ event: ev, baseline: before, last: n });
  }
  for (const [ev, n] of Object.entries(baseline.bus)) {
    if (!(ev in last.bus)) busGrew.push({ event: ev, baseline: n, last: 0, removed: true });
  }
  const busDelta = busGrew.filter((x) => !x.removed);
  for (const x of busDelta) problem(`bus 事件 ${x.event} 的监听器从 ${x.baseline} 增长到 ${x.last}`);

  const perRoundGrowth = LEAK_KEYS.filter((k) => k !== 'domNodes')
    .map((k) => ({ key: k, perRound: (last[k] - baseline[k]) / cfg.rounds }))
    .filter((x) => Math.abs(x.perRound) > 0.001);

  const summary = {
    rounds: cfg.rounds,
    sampleEvery: cfg.sampleEvery,
    baseline,
    last,
    attachedDelta,
    classDelta,
    growth,
    trends,
    busGrew: busDelta,
    perRoundGrowth,
    problems,
  };
  fs.writeFileSync(path.join(cfg.out, 'summary.json'), JSON.stringify(summary, null, 2));
  fs.writeFileSync(path.join(cfg.out, 'samples.json'), JSON.stringify(samples, null, 2));
  const cols = ['round', 'phase', 'heapBytes', 'domNodes', 'detachedNodes', 'jsListeners', 'busEvents', 'busListeners', 'xtermLive', 'xtermPanes', 'xtermLines', 'xtermDom', 'panes', 'browserPanes', 'wsOpen', 'wsTotal', 'timeouts', 'intervals', 'terms', 'agentsByWs', 'sampleMs'];
  fs.writeFileSync(path.join(cfg.out, 'samples.csv'), [cols.join(','), ...samples.map((r) => cols.map((c) => r[c] ?? '').join(','))].join('\n') + '\n');
  log(`总结：${JSON.stringify({ growth: growth.filter((g) => g.grew).map((g) => g.key), trend: trends.filter((t) => t.rising).map((t) => t.key), busGrew: busDelta.length, attachedDelta, problems: problems.length })}`);
  if (problems.length) exitCode = 1;
} catch (e) {
  problem(`压测失败：${e.message}`);
  exitCode = 1;
} finally {
  const remaining = await teardown();
  if (remaining.length) { problem(`残留进程：${remaining.map((p) => p.pid + ' ' + p.args.join(' ')).join('; ')}`); exitCode = 1; }
  else log('残留进程：无');
}
process.exit(exitCode);
