#!/usr/bin/env node
// Real xterm + loomd/ptyd regression for terminal geometry ownership.
//
// One PTY has one grid for every view of it (Mac shell + browser, two browser
// windows, a restored page). A background or unfocused view must never resize
// that PTY away from the width the focused view is reading, and the focused
// view must re-claim its own fitted width on focus, reveal, layout change and
// typing. The fixture TUI records the width the kernel gave it on start and on
// every SIGWINCH; no model request is made.
//
// Private HOME/XDG, random loopback ports, private Chromium profiles. Artifacts
// stay in ARGO_TERMINAL_GEOMETRY_ARTIFACTS.
//   node web/dev/e2e-terminal-geometry.mjs [variant] [--loomd <path>]
//
// Focus coverage is deliberately split:
//  * The visible-but-unfocused window case uses a controlled document.hasFocus/
//    visibilityState seam (FOCUS_SEAM). That is not a real OS focus test.
//  * A headful Chromium under a private Xvfb exercises genuine
//    visibilitychange/window focus via Page.bringToFront, with no overrides.
//    It is still Linux Chromium; a physical Mac/WKWebView remains unverified.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { fileURLToPath } from 'node:url';
import { freePort, connectPage, CHROME } from './cdp.mjs';
import { trackTestEnv, loomdBinary } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

// A full headful Chromium (not the headless shell) for the real focus phase:
// the headless shell reports every target as focused/visible even after
// Page.bringToFront, while a headful build under a private Xvfb gives real
// visibilitychange/window focus events.
const FULL_CHROME = process.env.LOOM_FULL_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome');

const DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(DIR, '../..');
const scratch = process.env.ARGO_TERMINAL_GEOMETRY_ARTIFACTS || fs.mkdtempSync(path.join(os.tmpdir(), 'argo-terminal-geometry-'));
fs.mkdirSync(scratch, { recursive: true });
const variant = process.argv[2] || 'candidate';
const base = path.join(scratch, variant + '-' + Date.now());
fs.mkdirSync(base, { recursive: true });
const env = { ...process.env, PATH: safePath(), HOME: base + '/home', XDG_CONFIG_HOME: base + '/config', XDG_STATE_HOME: base + '/state', XDG_CACHE_HOME: base + '/cache', XDG_RUNTIME_DIR: base + '/runtime' };
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const k of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[k], { recursive: true, mode: 0o700 });
fs.mkdirSync(env.XDG_CONFIG_HOME + '/loom', { recursive: true });
const tui = path.join(DIR, 'terminal-geometry-tui.py');
fs.chmodSync(tui, 0o755);
fs.writeFileSync(env.XDG_CONFIG_HOME + '/loom/config.json', JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'Geom Agent', engine: 'other', command: tui, args: [base + '/tui'] }],
}));
// The binary must be named `loomd`: `loomd stop` verifies the supervisor's identity by
// executable name and refuses a renamed one (e.g. loomd-candidate), which left the
// supervisor running after the script (audit round 2).
const bin = loomdBinary(process.argv.slice(2), path.join(scratch, 'bin-' + variant));
fs.mkdirSync(path.dirname(bin), { recursive: true });
const buildEnv = { ...env, GOCACHE: path.join(scratch, 'go-cache'), GOMODCACHE: process.env.GOMODCACHE || execFileSync('go', ['env', 'GOMODCACHE'], { encoding: 'utf8' }).trim(), GOPROXY: 'off', GOSUMDB: 'off', GOTOOLCHAIN: 'local', GOFLAGS: '-mod=readonly' };

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const port = await freePort();
const out = fs.openSync(base + '/server.log', 'w');
trackTestEnv(env);
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', out, out] });
let chrome = null;
let token = null;
let ws = null;
let ctx = null;
const root = base + '/project';
const checks = [];
const errors = [];
const ownedPIDs = new Set([serve.pid]);
const ok = (v, s) => { checks.push({ pass: !!v, assertion: s }); console.log(v ? 'PASS' : 'FAIL', s); if (!v) throw Error(s); };
async function until(fn, label, ms = 30000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { const v = await fn(); if (v) return v; } catch (e) { last = e; }
    await sleep(100);
  }
  throw Error('timeout: ' + label + (last?.message ? ': ' + last.message : ''));
}
let auth;
const api = async (method, p, b) => {
  const r = await fetch(`http://127.0.0.1:${port}` + p, { method, headers: auth, body: b === undefined ? undefined : JSON.stringify(b) });
  if (!r.ok) throw Error(`${method} ${p} ${r.status} ${await r.text()}`);
  const t = await r.text();
  return t ? JSON.parse(t) : null;
};

// The focus/visibility seam models another OS window (Mac shell beside a
// browser) without touching the user's real windows: the page's own
// document.hasFocus()/visibilityState are then exactly what the product reads.
const FOCUS_SEAM = (focused, visibility) => `
  window.__geomFocus = ${focused};
  window.__geomVisibility = ${JSON.stringify(visibility)};
  Object.defineProperty(document, 'hasFocus', { configurable: true, value: () => window.__geomFocus });
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => window.__geomVisibility });
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => window.__geomVisibility !== 'visible' });
`;

async function launchViewer({ width, height, focused = true, visibility = 'visible' }) {
  const debug = await freePort();
  const proc = spawn(CHROME, ['--no-sandbox', '--no-proxy-server', '--disable-gpu', `--remote-debugging-port=${debug}`, `--user-data-dir=${base}/profile-${debug}`, '--no-first-run', '--hide-scrollbars', 'about:blank'], { env, stdio: 'ignore', detached: true });
  ownedPIDs.add(proc.pid);
  const page = await (async () => {
    await until(async () => (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok, 'chrome ' + debug);
    return connectPage(debug);
  })();
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: FOCUS_SEAM(focused, visibility) });
  await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
  await until(() => page.evaluate('!!window.__loom'), 'app');
  await settleApp(page);
  await page.evaluate(`window.__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(() => page.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), 'workspace');
  await settleApp(page);
  await page.evaluate(`window.__loom.switchContext(${JSON.stringify(ctx)})`);
  await until(() => page.evaluate(`__loom.app.ui.ctx===${JSON.stringify(ctx)}`), 'context');
  return { page, proc, debug };
}

const paneRef = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
function paneState(page, id) {
  return page.evaluate(`(()=>{const p=${paneRef(id)},t=p?.term,h=p?.host;if(!t||!h)return null;const r=h.getBoundingClientRect();let proposed=null;try{proposed=p.fit.proposeDimensions()||null}catch{}return {hostW:r.width,hostH:r.height,cols:t.cols,rows:t.rows,proposed,opened:p.opened,syncing:p.syncing,focus:document.hasFocus(),vis:document.visibilityState,cell:t._core._renderService.dimensions.css.cell,flow:p.flow.stats}})()`);
}
function paneReady(page, id) { return until(() => page.evaluate(`!!${paneRef(id)}?.opened && !${paneRef(id)}?.syncing`), 'pane ready'); }
// Background/second pages can restore tabs and the editor across frames; keep
// asking the product to show the pane until its host has a layout.
function paneReadyByReveal(page, id, label) {
  return until(async () => {
    try { await reveal(page, id); } catch { /* page still settling */ }
    return page.evaluate(`!!${paneRef(id)}?.opened && !${paneRef(id)}?.syncing`);
  }, label || 'pane ready');
}
function reveal(page, id) { return page.evaluate(`(()=>{const p=${paneRef(id)};if(!p)return {pane:false};__loom.term.revealPane(p.key,{focus:false});p.ensureOpen();p.refit();return {pane:true,opened:p.opened,connected:p.el.isConnected,hostW:p.host.offsetWidth,hidden:p.el.closest('[hidden]')?.getAttribute('hidden')!==null,ctx:p.ctx,cur:__loom.app.ui.ctx}})()`); }
function readPty(id) { return api('GET', '/api/terminals/' + id); }
function tuiSizes() {
  const f = base + '/tui/sizes.jsonl';
  return fs.existsSync(f) ? fs.readFileSync(f, 'utf8').trim().split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
}
// The fixture records the kernel grid at the moment each input arrives, so a
// resize that only follows the key cannot pass the assertion.
function tuiInputs() {
  const f = base + '/tui/inputs.jsonl';
  return fs.existsSync(f) ? fs.readFileSync(f, 'utf8').trim().split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
}
// Minimal CDP client for a target whose webSocketDebuggerUrl we already have.
function connectWs(url) {
  return new Promise((resolve, reject) => {
    const socket = new WebSocket(url);
    let id = 0;
    const pending = new Map();
    const listeners = new Map();
    socket.onmessage = (e) => {
      const m = JSON.parse(e.data);
      if (m.id && pending.has(m.id)) {
        const { resolve: res, reject: rej } = pending.get(m.id);
        pending.delete(m.id);
        m.error ? rej(Error(m.error.message)) : res(m.result);
      } else if (m.method) (listeners.get(m.method) || []).forEach((fn) => fn(m.params));
    };
    socket.onopen = () => resolve({
      send: (method, params = {}) => new Promise((res, rej) => { const i = ++id; pending.set(i, { resolve: res, reject: rej }); socket.send(JSON.stringify({ id: i, method, params })); }),
      on: (method, fn) => { if (!listeners.has(method)) listeners.set(method, []); listeners.get(method).push(fn); },
      evaluate: async (expression) => {
        const r = await (async () => {
          const i = ++id;
          return new Promise((res, rej) => { pending.set(i, { resolve: res, reject: rej }); socket.send(JSON.stringify({ id: i, method: 'Runtime.evaluate', params: { expression, awaitPromise: true, returnByValue: true, userGesture: true } })); });
        })();
        if (r.exceptionDetails) throw Error('page eval: ' + (r.exceptionDetails.exception?.description || r.exceptionDetails.text));
        return r.result.value;
      },
      close: () => { try { socket.close(); } catch { /* gone */ } },
    });
    socket.onerror = reject;
  });
}
// The page bootstraps its own workspace and terminal list; switching before
// that settles can reconcile terminals before a context exists.
async function settleApp(page, label = '') {
  await until(() => page.evaluate('!!__loom.app.wsId'), `${label} workspace loaded`.trim());
  await until(() => page.evaluate(`__loom.term.workspaceStatus() === 'ready'`), `${label} terminal list ready`.trim());
}

// A page opened after the terminal exists can reconcile it before the saved
// context is restored (termCtx missing => no tab). Reload once with the saved
// workspace/context, which is also what a returning browser tab does.
async function ensurePaneContext(page, id, label) {
  const state = () => page.evaluate(`(()=>{const p=${paneRef(id)};return p?{ctx:p.ctx||null,key:p.key}:null})()`);
  await until(async () => !!(await state()), `${label} pane exists`.trim(), 60000);
  let s = await state();
  if (s.ctx === ctx) return;
  await page.send('Page.reload');
  await until(() => page.evaluate('!!window.__loom'), `${label} app reload`.trim());
  await until(() => page.evaluate(`__loom.term.workspaceStatus() === 'ready'`), `${label} list after reload`.trim(), 60000);
  await until(async () => !!(await state()), `${label} pane after reload`.trim(), 60000);
  s = await state();
  if (s.ctx !== ctx) {
    await page.evaluate(`window.__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(() => page.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), `${label} workspace after reload`.trim());
    await page.evaluate(`window.__loom.switchContext(${JSON.stringify(ctx)})`);
    await sleep(500);
    s = await state();
  }
  if (s.ctx !== ctx) throw Error(`${label}: pane context ${s.ctx} != ${ctx}`);
}

// Private Xvfb: display number comes from Xvfb itself, never the user's X.
async function startXvfb() {
  const proc = spawn('/usr/bin/Xvfb', ['-displayfd', '1', '-screen', '0', '1920x1080x24', '-nolisten', 'tcp'], { stdio: ['ignore', 'pipe', 'ignore'] });
  ownedPIDs.add(proc.pid);
  const display = await new Promise((resolve, reject) => {
    let buf = '';
    proc.stdout.on('data', (d) => { buf += d; const m = buf.match(/(\d+)\n/); if (m) resolve(':' + m[1]); });
    proc.once('exit', () => reject(Error('Xvfb exited before choosing a display')));
  });
  return { proc, display };
}
// One real headful Chromium with two pages in the same window: Page.bringToFront
// then produces genuine visibilitychange/window focus, with no DOM overrides.
async function launchHeadful() {
  const xvfb = await startXvfb();
  const debug = await freePort();
  const proc = spawn(FULL_CHROME, ['--no-sandbox', '--disable-dev-shm-usage', '--no-proxy-server', '--disable-gpu', `--remote-debugging-port=${debug}`, `--user-data-dir=${base}/profile-headful`, '--no-first-run', '--hide-scrollbars', '--window-size=1400,900', 'about:blank'], { env: { ...env, DISPLAY: xvfb.display }, stdio: 'ignore', detached: true });
  ownedPIDs.add(proc.pid);
  await until(async () => (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok, 'headful chrome');
  const version = await (await fetch(`http://127.0.0.1:${debug}/json/version`)).json();
  const browser = await connectWs(version.webSocketDebuggerUrl);
  async function openPage({ width, height, background = false }) {
    const { targetId } = await browser.send('Target.createTarget', { url: 'about:blank', background });
    const list = await (await fetch(`http://127.0.0.1:${debug}/json/list`)).json();
    const target = list.find((x) => x.id === targetId);
    const page = await connectWs(target.webSocketDebuggerUrl);
    page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.text));
    await page.send('Runtime.enable');
    await page.send('Page.enable');
    await page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
    await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
    await until(() => page.evaluate('!!window.__loom'), 'headful app');
    await settleApp(page, 'headful');
    await page.evaluate(`window.__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(() => page.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), 'headful workspace');
    await settleApp(page, 'headful');
    await page.evaluate(`window.__loom.switchContext(${JSON.stringify(ctx)})`);
    await until(() => page.evaluate(`__loom.app.ui.ctx===${JSON.stringify(ctx)}`), 'headful context');
    return page;
  }
  return { xvfb, proc, debug, browser, openPage };
}
async function samePTY(page, id, target) {
  const [s, p] = await Promise.all([paneState(page, id), readPty(id)]);
  return !!s && s.cols === p.cols && s.rows === p.rows
    && (!target || (target.cols === p.cols && target.rows === p.rows));
}
// The workspace editor and side panels restore asynchronously; the terminal
// host must be at its final width before geometry ownership is asserted.
async function settleGrid(page, id) {
  let prev = null;
  for (let i = 0; i < 50; i++) {
    const s = await paneState(page, id);
    if (s?.proposed) {
      if (prev && prev.cols === s.proposed.cols && prev.rows === s.proposed.rows) {
        await page.evaluate('__loom.term.refitAll()');
        await until(() => samePTY(page, id, s.proposed), 'settled pane fits its measured grid');
        return s.proposed;
      }
      prev = s.proposed;
    }
    await sleep(250);
  }
  throw Error('terminal grid did not settle');
}
async function stableProposed(page, id) {
  let prev = null;
  for (let i = 0; i < 50; i++) {
    const s = await paneState(page, id);
    if (s?.proposed && prev && prev.cols === s.proposed.cols && prev.rows === s.proposed.rows) return s.proposed;
    prev = s?.proposed || null;
    await sleep(250);
  }
  throw Error('passive view grid did not settle');
}
async function setFocus(page, focused, { dispatch = false } = {}) {
  await page.evaluate(`window.__geomFocus=${focused};${dispatch ? "window.dispatchEvent(new Event('focus'));" : ''}`);
}
async function setVisibility(page, visibility) {
  await page.evaluate(`window.__geomVisibility=${JSON.stringify(visibility)};document.dispatchEvent(new Event('visibilitychange'))`);
}
async function typeKey(page, id) {
  await page.evaluate(`${paneRef(id)}.term.focus()`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', text: 'x', unmodifiedText: 'x', key: 'x', code: 'KeyX', windowsVirtualKeyCode: 88, nativeVirtualKeyCode: 88 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'x', code: 'KeyX', windowsVirtualKeyCode: 88, nativeVirtualKeyCode: 88 });
}

const A = { page: null, proc: null };
let B = null;
let headful = null;
let agent = null;
let shellPane = null;
let sizes = [];
try {
  await until(() => fs.existsSync(env.XDG_STATE_HOME + '/loom/token'), 'token');
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'health');
  const status = execFileSync(bin, ['status'], { env, encoding: 'utf8' });
  for (const m of status.matchAll(/pid\s+(\d+)/g)) ownedPIDs.add(+m[1]);
  fs.mkdirSync(root, { recursive: true });
  const created = await createProjectFixture((p, b, m) => api(m, p, b), 'Geometry private fixture', [root]);
  ws = created;
  ctx = 'root:' + root;

  // ---- 1. Agent spawn starts at the visible pane's fitted grid ----
  Object.assign(A, await launchViewer({ width: 2200, height: 1200 }));
  const shell = await A.page.evaluate('__loom.term.newTerminal()');
  await paneReady(A.page, shell.id);
  const aGrid = await settleGrid(A.page, shell.id);
  shellPane = await paneState(A.page, shell.id);
  ok(shellPane.cols === aGrid.cols && shellPane.cols > 100, `wide pane fitted (${shellPane.cols} cols)`);
  agent = await A.page.evaluate(`__loom.term.newAgent('Geom Agent')`);
  await paneReady(A.page, agent.id);
  sizes = await until(() => tuiSizes().length ? tuiSizes() : null, 'fixture start size');
  await settleGrid(A.page, agent.id);
  await sleep(300);
  const ownerA = await paneState(A.page, agent.id);
  ok(ownerA.cols > 100, `agent pane is wide (${ownerA.cols} cols)`);

  // ---- 2. An unfocused/background view never shrinks the owner's PTY ----
  B = await launchViewer({ width: 900, height: 800, focused: false });
  await ensurePaneContext(B.page, agent.id, 'second view');
  await paneReadyByReveal(B.page, agent.id, 'second view pane ready');
  await stableProposed(B.page, agent.id);
  await sleep(500);
  const passive = await paneState(B.page, agent.id);
  ok(passive.vis === 'visible' && passive.focus === false, 'second view is visible but unfocused');
  ok(passive.proposed.cols < ownerA.cols, `second view proposes a narrower grid (${passive.proposed.cols} < ${ownerA.cols})`);
  ok(passive.cols === ownerA.cols, `unfocused view adopts the owner grid (${passive.cols})`);
  ok((await readPty(agent.id)).cols === ownerA.cols, 'unfocused view did not resize the shared PTY');
  ok((await paneState(A.page, agent.id)).cols === ownerA.cols, 'focused owner stayed wide');

  await B.page.send('Emulation.setDeviceMetricsOverride', { width: 800, height: 800, deviceScaleFactor: 1, mobile: false });
  await sleep(600);
  await B.page.evaluate('__loom.term.refitAll()');
  ok((await readPty(agent.id)).cols === ownerA.cols, 'unfocused layout change did not resize the PTY');
  const bAt800 = await paneState(B.page, agent.id);
  ok(bAt800.proposed && bAt800.proposed.cols < ownerA.cols, `unfocused view proposes its own narrower grid (${bAt800.proposed?.cols})`);
  await setVisibility(B.page, 'hidden');
  await setFocus(B.page, true, { dispatch: true });
  await B.page.evaluate('__loom.term.refitAll()');
  await sleep(300);
  ok((await readPty(agent.id)).cols === ownerA.cols, 'background (hidden document) view did not resize the PTY');
  await setVisibility(B.page, 'visible');

  // ---- 3. The focused view owns the size; focus swaps it back ----
  await B.page.evaluate('window.__geomFocus=true; window.dispatchEvent(new Event("focus"))');
  await until(() => samePTY(B.page, agent.id, bAt800.proposed), 'focused second view claims its grid');
  const ownerB = await paneState(B.page, agent.id);
  ok(ownerB.cols === ownerB.proposed.cols, `focused view claimed its own grid (${ownerB.cols})`);
  await until(async () => (await paneState(A.page, agent.id)).cols === ownerB.cols, 'first view adopts the new owner grid');

  await setFocus(B.page, false);
  await setFocus(A.page, true, { dispatch: true });
  ok(!!await until(async () => (await readPty(agent.id)).cols === ownerA.cols && (await paneState(A.page, agent.id)).cols === ownerA.cols, 'focus back re-claims the first view grid'), 'focus back re-claims the first view grid');
  ok(await until(() => samePTY(B.page, agent.id, ownerA), 'second view reflow'), 'second view adopts the reclaimed owner grid');

  // ---- 4. Typing in an already-focused view re-claims without a focus event,
  //         and the resize must reach the PTY before the key bytes ----
  await B.page.evaluate('window.__geomFocus=true; window.dispatchEvent(new Event("focus"))');
  ok(!!await until(async () => (await readPty(agent.id)).cols === ownerB.cols, 'second view owns again'), 'second view owns again');
  ok(!!await until(async () => (await paneState(A.page, agent.id)).cols === ownerB.cols, 'first view adopted the narrow grid before typing'), 'first view adopted the narrow grid before typing');
  await setFocus(A.page, true);
  const inputsBefore = tuiInputs().length;
  await typeKey(A.page, agent.id);
  const typed = await until(() => { const all = tuiInputs(); return all.length > inputsBefore ? all : null; }, 'fixture received the key');
  ok(typed[inputsBefore].cols === ownerA.cols,
    `the key arrived after the resize: fixture saw ${typed[inputsBefore].cols} columns, expected ${ownerA.cols}`);
  ok(typed[inputsBefore].data.includes('78'), 'fixture received the typed key bytes');
  ok(!!await until(async () => (await readPty(agent.id)).cols === ownerA.cols, 'typing in the focused view restores its grid'), 'typing in the focused view restores its grid');
  ok(await until(() => samePTY(B.page, agent.id, ownerA), 'other view reflow after typing'), 'typing re-claim moved the other view to the owner grid');

  // ---- 5. Reconnect of a passive view must not claim ----
  await setFocus(A.page, false);
  await B.page.evaluate('window.__geomFocus=true; window.dispatchEvent(new Event("focus"))');
  ok(!!await until(async () => (await readPty(agent.id)).cols === ownerB.cols, 'second view owns before first reconnects'), 'second view owns before first reconnects');
  const resumesBefore = await A.page.evaluate(`${paneRef(agent.id)}.flow.stats.resumes`);
  await A.page.evaluate(`${paneRef(agent.id)}.sock.ws.close()`);
  await until(() => A.page.evaluate(`${paneRef(agent.id)}.sock.open && ${paneRef(agent.id)}.flow.stats.resumes > ${resumesBefore} && !${paneRef(agent.id)}.syncing`), 'passive reconnect');
  await sleep(300);
  ok((await readPty(agent.id)).cols === ownerB.cols, 'reconnect of an unfocused view did not resize the PTY');
  ok((await paneState(A.page, agent.id)).cols === ownerB.cols, 'reconnected passive view adopted the owner grid');

  // ---- 6. Replay stays intact and the focused view re-claims ----
  const resumed = await A.page.evaluate(`${paneRef(agent.id)}.flow.stats.resumes`);
  await A.page.evaluate(`${paneRef(agent.id)}.sock.ws.close()`);
  await until(() => A.page.evaluate(`${paneRef(agent.id)}.sock.open && ${paneRef(agent.id)}.flow.stats.resumes > ${resumed} && !${paneRef(agent.id)}.syncing`), 'owner reconnect');
  await setFocus(A.page, true, { dispatch: true });
  ok(!!await until(() => samePTY(A.page, agent.id), 'owner reconnect re-claims its PTY'), 'owner reconnect re-claims its PTY');
  await sleep(300);
  const screen = await A.page.evaluate(`(()=>{const b=${paneRef(agent.id)}.term.buffer.active;return Array.from({length:b.length},(_,i)=>b.getLine(i).translateToString(true))})()`);
  ok(screen.filter((l) => l.includes('START')).length === 1, 'geometry replay does not duplicate replayed output');
  ok((await paneState(A.page, agent.id)).cols === ownerA.cols, 'owner kept its width across replay');

  // ---- 7. Real visibilitychange/window focus (no DOM overrides) ----
  // The headless shell reports every target as focused/visible even after
  // Page.bringToFront; a headful Chromium under a private Xvfb gives genuine
  // events. This proves the production focus/visibility listeners, but it is
  // still Linux Chromium, not a physical Mac/WKWebView.
  if (!fs.existsSync(FULL_CHROME) || !fs.existsSync('/usr/bin/Xvfb')) {
    checks.push({ pass: true, skipped: 'real focus phase: full Chromium or Xvfb unavailable' });
    console.log('SKIP real focus phase: full Chromium or Xvfb unavailable');
  } else {
    headful = await launchHeadful();
    const realA = await headful.openPage({ width: 1800, height: 1000 });
    await ensurePaneContext(realA, agent.id, 'real focus first');
    await realA.send('Page.bringToFront');
    await paneReadyByReveal(realA, agent.id, 'real focus first pane ready');
    const realAGrid = await settleGrid(realA, agent.id);
    const realAState = await paneState(realA, agent.id);
    ok(realAState.focus === true && realAState.vis === 'visible', 'real focus: front page is genuinely focused and visible');
    ok((await readPty(agent.id)).cols === realAGrid.cols, `real focus: front page claimed its grid (${realAGrid.cols})`);

    const claim = `(()=>{const p=${paneRef(agent.id)};return { group:new URL(p.sock.ws.url).searchParams.get('focusGroup'),seq:p.viewClaim?.seq }})()`;
    const claimA = await realA.evaluate(claim);
    const realB = await headful.openPage({ width: 900, height: 800, background: true });
    await ensurePaneContext(realB, agent.id, 'real focus second');
    await realB.send('Page.bringToFront');
    await paneReadyByReveal(realB, agent.id, 'real focus second pane ready');
    const realBGrid = await stableProposed(realB, agent.id);
    const realBState = await paneState(realB, agent.id);
    ok(realBState.focus === true && realBState.vis === 'visible', 'real focus: second page is genuinely focused and visible');
    ok(realBGrid.cols < realAGrid.cols, `real focus: second page is narrower (${realBGrid.cols} < ${realAGrid.cols})`);
    ok(!!await until(async () => (await readPty(agent.id)).cols === realBGrid.cols, 'real focus: newly focused page claims its grid'), 'real focus: newly focused page claims its grid');

    const claimB = await realB.evaluate(claim);
    ok(claimA.group && claimA.group === claimB.group && claimA.seq < claimB.seq, 'real focus: windows order claims across one origin');
    // Deliver A's pre-switch resize late. The next byte on A's stream is a
    // barrier: the private TUI must receive it on B's grid.
    const late = { type: 'resize', cols: realAGrid.cols, rows: realAGrid.rows, focusSeq: claimA.seq };
    const start = tuiInputs().length;
    await realA.evaluate(`(()=>{const s=${paneRef(agent.id)}.sock;s.sendJSON(${JSON.stringify(late)});s.sendInput(new TextEncoder().encode('z'))})()`);
    const received = await until(() => tuiInputs().slice(start).find(e => e.data.includes('7a')), 'late resize barrier');
    ok(received.cols === realBGrid.cols && received.rows === realBGrid.rows, 'real focus: a delayed resize from the hidden tab cannot steal the PTY');
    await realA.send('Page.bringToFront');
    ok(!!await until(async () => (await readPty(agent.id)).cols === realAGrid.cols, 'real focus: returning focus re-claims the first page grid'), 'real focus: returning focus re-claims the first page grid');
    const backA = await paneState(realA, agent.id);
    ok(backA.focus === true && backA.vis === 'visible', 'real focus: first page visible and focused again');
    ok((await paneState(realB, agent.id)).vis === 'hidden', 'real focus: the other page is genuinely hidden');
  }

  // ---- 8. Agent spawn size (checked last so a baseline build reaches the
  //         ownership regressions above first) ----
  ok(agent.cols === shellPane.cols && agent.rows === shellPane.rows,
    `Agent spawn uses visible pane grid ${shellPane.cols}x${shellPane.rows}, got ${agent.cols}x${agent.rows} (ptyd drops 0 to 80x24)`);
  ok(sizes[0].cols === agent.cols, `fixture process started at the requested ${agent.cols} columns`);

  ok(errors.length === 0, 'no browser runtime exceptions');
} catch (e) {
  errors.push(e.stack);
  console.error(e.message);
  try {
    const diag = { A: A.page && agent ? await paneState(A.page, agent.id) : null, B: B && agent ? await paneState(B.page, agent.id) : null, pty: agent ? await readPty(agent.id) : null, sizes: tuiSizes(), checks, errors };
    fs.writeFileSync(base + '/failure.json', JSON.stringify(diag, null, 2));
  } catch { /* diagnostics only */ }
  process.exitCode = 1;
} finally {
  fs.writeFileSync(base + '/result.json', JSON.stringify({ variant, checks, errors }, null, 2));
  try { for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id); } catch { /* gone */ }
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* already stopped */ }
  try {
    const s = execFileSync(bin, ['status'], { env, encoding: 'utf8' });
    const m = s.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) process.kill(+m[1], 'SIGTERM');
  } catch { /* ptyd gone */ }
  await sleep(300);
  for (const viewer of [A, B]) {
    try { viewer?.page?.close(); } catch { /* already gone */ }
    if (viewer?.proc) {
      try { process.kill(-viewer.proc.pid, 'SIGKILL'); } catch { try { viewer.proc.kill('SIGKILL'); } catch { /* gone */ } }
    }
  }
  if (headful) {
    try { headful.browser?.close(); } catch { /* gone */ }
    try { process.kill(-headful.proc.pid, 'SIGKILL'); } catch { try { headful.proc.kill('SIGKILL'); } catch { /* gone */ } }
    try { headful.xvfb.proc.kill('SIGKILL'); } catch { /* gone */ }
  }
  await sleep(400);
  const residue = [...ownedPIDs].filter((pid) => { try { return fs.readFileSync('/proc/' + pid + '/stat', 'utf8').split(') ')[1][0] !== 'Z'; } catch { return false; } });
  const profiles = fs.readdirSync(base).filter((n) => n.startsWith('profile-'));
  for (const p of profiles) fs.rmSync(path.join(base, p), { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
  fs.writeFileSync(base + '/cleanup.json', JSON.stringify({ ownedPIDs: [...ownedPIDs], liveResidualPIDs: residue, profilesRemoved: fs.readdirSync(base).every((n) => !n.startsWith('profile-')) }, null, 2));
  if (residue.length) process.exitCode = 1;
  console.log('Artifacts:', base);
}
