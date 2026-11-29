// Tiny Chrome DevTools Protocol client for the Loom e2e driver (Node 22, no deps).
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import { instrumentCdp } from './appearance-probe.mjs';
// Importing it drops the agent CLIs' accounts from process.env (see safe-path.mjs).
import './safe-path.mjs';
import { processIdentity, signalIdentity, recordOwned, stopOwned, trackTestEnv, registerProcess, registerDisposer, disposeAll } from './test-resources.mjs';

export const CHROME = process.env.LOOM_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');

// A DevTools endpoint that accepts the connection but never answers used to
// hang a test until its outer timeout. Every HTTP call and WebSocket open has
// its own deadline and names the endpoint that failed.
const HTTP_TIMEOUT_MS = 5000;
const WS_TIMEOUT_MS = 10000;

function timeoutError(what, ms) {
  return new Error(`${what}：${ms} ms 内无响应`);
}

async function devtoolsJSON(url, what, init = {}) {
  let res;
  try {
    res = await fetch(url, { ...init, signal: AbortSignal.timeout(HTTP_TIMEOUT_MS) });
  } catch (e) {
    if (e?.name === 'TimeoutError' || e?.name === 'AbortError') throw timeoutError(what, HTTP_TIMEOUT_MS);
    throw new Error(`${what}：${e.message}`);
  }
  if (!res.ok) throw new Error(`${what}：HTTP ${res.status}`);
  try {
    return await res.json();
  } catch (e) {
    if (e?.name === 'TimeoutError' || e?.name === 'AbortError') throw timeoutError(what, HTTP_TIMEOUT_MS);
    throw new Error(`${what}：响应不是 JSON（${e.message}）`);
  }
}

function waitOpen(ws, what) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      ws.onopen = ws.onerror = null;
      try { ws.close(); } catch { /* never opened */ }
      reject(timeoutError(what, WS_TIMEOUT_MS));
    }, WS_TIMEOUT_MS);
    ws.onopen = () => { clearTimeout(timer); resolve(); };
    ws.onerror = (e) => {
      clearTimeout(timer);
      reject(new Error(`${what}：WebSocket 连接失败（${e?.message || '握手未完成'}）`));
    };
  });
}

// processStart is the kernel start time of pid (/proc/<pid>/stat field 22).
// Comparing it before a delayed kill prevents a reused PID (another concurrent
// suite's Chromium, for example) from being killed by a stale cleanup.
export function processStart(pid) { return processIdentity(pid)?.start || null; }

export function killStarted(pid, start, signal = 'SIGKILL', { group = false } = {}) {
  const identity = processIdentity(pid);
  if (!start || identity?.start !== start) return false;
  // Snapshot and revalidate every member; never broadcast to a numeric PGID.
  const identities = [identity];
  if (group && identity.pgid === identity.pid) {
    for (const name of fs.readdirSync('/proc')) {
      const member = processIdentity(Number(name));
      if (member && member.pid !== pid && member.pgid === pid) identities.push(member);
    }
  }
  for (const member of identities.reverse()) signalIdentity(member, signal);
  return true;
}

// run-e2e.sh gives every script its own 8-port block below the kernel's
// ephemeral range (ARGO_E2E_PORT_BASE/COUNT). A block is disjoint from every
// other script in the suite, so a port chosen here cannot be handed to another
// script between this probe and the daemon's bind (the old :0 race that made
// `serve --daemon` fail with "port already in use" under -j). Outside the
// harness the block is empty and this behaves as before.
const PORT_BASE = Number(process.env.ARGO_E2E_PORT_BASE || 0);
const PORT_COUNT = Number(process.env.ARGO_E2E_PORT_COUNT || 0);
let portNext = 0;
// Ports the Fetch standard blocks ("bad ports"): Chromium, WebKit and Node's
// fetch all refuse them, so a daemon listening there cannot be reached by the
// browser under test (cookie_s: a block starting at 6000 failed soak-web with
// "bad port"). Only the ones inside the harness range need listing.
const BAD_PORTS = new Set([2049, 3659, 4045, 4190, 5060, 5061, 6000, 6566, 6665, 6666, 6667, 6668, 6669, 6679, 6697]);

function bindable(port) {
  return new Promise((resolve) => {
    const s = net.createServer();
    s.once('error', () => resolve(false));
    s.listen(port, '127.0.0.1', () => s.close(() => resolve(true)));
  });
}

export async function freePort() {
  while (PORT_BASE > 0 && PORT_COUNT > 0 && portNext < PORT_COUNT) {
    const port = PORT_BASE + portNext++;
    if (!BAD_PORTS.has(port) && await bindable(port)) return port;
  }
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.listen(0, '127.0.0.1', () => { const p = s.address().port; s.close(() => resolve(p)); });
    s.on('error', reject);
  });
}

const activeBrowsers = new Set();
export async function launchChrome(extraArgs = [], launchEnv = process.env) {
  const port = await freePort();
  // Reject an over-budget scenario before spawning another native browser.
  if (activeBrowsers.size >= 2) throw new Error('E2E browser limit: at most 2 browsers per scenario');
  const profile = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-chrome-'));
  const env = { ...launchEnv, HOME: profile, XDG_STATE_HOME: path.join(profile, 'state'), XDG_CONFIG_HOME: path.join(profile, 'config'), XDG_CACHE_HOME: path.join(profile, 'cache'), XDG_DATA_HOME: path.join(profile, 'data'), XDG_RUNTIME_DIR: path.join(profile, 'run') };
  trackTestEnv(env, { root: profile });
  for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']) delete env[k];
  // own process group, so close() also ends the renderer/GPU children
  const proc = spawn(CHROME, ['--no-proxy-server', '--no-sandbox', '--disable-gpu', `--remote-debugging-port=${port}`, `--user-data-dir=${profile}`, '--no-first-run', '--hide-scrollbars', ...extraArgs, 'about:blank'], { env, stdio: 'ignore', detached: true });
  activeBrowsers.add(proc);
  const identity = registerProcess(proc, env);
  proc.unref();
  let spawnError = null;
  proc.once('error', e => { spawnError = e; });
  const close = registerDisposer(async () => {
    const stopped = proc.exitCode !== null || proc.signalCode !== null || proc.pid === undefined;
    const exited = stopped ? Promise.resolve() : new Promise(resolve => proc.once('exit', resolve));
    let cleaned = false;
    await disposeAll([
      async () => { await stopOwned(new Map(identity ? [[identity.pid, identity]] : []), env); cleaned = true; },
      async () => {
        let timer;
        try {
          await Promise.race([exited, new Promise((_, reject) => { timer = setTimeout(() => reject(new Error('Chromium did not exit after cleanup')), 10000); })]);
        } finally { clearTimeout(timer); activeBrowsers.delete(proc); }
      },
      () => {
        if (!cleaned || recordOwned(env).size) throw new Error('Chromium still owns its private profile');
        fs.rmSync(profile, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
      },
    ]);
  });
  let ready = false;
  // 60 s deadline, checked before every probe: on a loaded machine Chromium
  // can take far longer than the old 10 s, and an endpoint that accepts but
  // never answers must not stretch the loop past the deadline.
  for (const deadline = Date.now() + 60000; Date.now() < deadline;) {
    if (spawnError || proc.exitCode !== null || proc.signalCode !== null) break;
    try { const r = await fetch(`http://127.0.0.1:${port}/json/version`, { signal: AbortSignal.timeout(2000) }); if (r.ok) { ready = true; break; } } catch { /* starting */ }
    await new Promise(r => setTimeout(r, 100));
  }
  if (!ready) {
    // Snapshot before close(): close() SIGKILLs our own child, and reporting
    // that signal afterwards made a startup timeout look like an external kill.
    const exit = proc.exitCode, signal = proc.signalCode;
    const detail = spawnError?.message || (exit !== null ? `exit=${exit}` : signal ? `signal=${signal}` : '60s 内 DevTools 未启动');
    await close();
    throw new Error(`Chromium 未就绪：${detail}`);
  }
  return { port, proc, profile, close };
}

export async function connectPage(port) {
  const list = await devtoolsJSON(`http://127.0.0.1:${port}/json/list`, 'Chrome 调试目标列表');
  const page = list.find((t) => t.type === 'page');
  if (!page?.webSocketDebuggerUrl) throw new Error('Chrome 没有可用的 page 调试目标');
  return connectTarget(page.webSocketDebuggerUrl);
}

// Create a second page/target in the same Chrome profile (same localStorage
// and cookies) and return the same CDP surface as connectPage.
export async function connectNewPage(port, url = 'about:blank') {
  const target = await devtoolsJSON(`http://127.0.0.1:${port}/json/new?${encodeURIComponent(url)}`, '新建页面', { method: 'PUT' });
  if (!target?.webSocketDebuggerUrl) throw new Error('新建页面没有调试地址');
  return connectTarget(target.webSocketDebuggerUrl);
}

async function connectTarget(wsUrl) {
  const ws = new WebSocket(wsUrl);
  let id = 0;
  const pend = new Map();
  const listeners = new Map();
  ws.onmessage = (e) => {
    const m = JSON.parse(e.data);
    if (m.id && pend.has(m.id)) { const { resolve, reject, timer } = pend.get(m.id); pend.delete(m.id); clearTimeout(timer); m.error ? reject(new Error(m.error.message)) : resolve(m.result); }
    else if (m.method) for (const fn of listeners.get(m.method) || []) fn(m.params);
  };
  await waitOpen(ws, `CDP 连接 ${wsUrl}`);
  // A CDP call that gets no answer (renderer stuck, Chrome gone) must fail by
  // name instead of hanging the script until its outer timeout.
  const CALL_TIMEOUT_MS = 120000;
  let targetClosed = false;
  const rejectPending = () => {
    targetClosed = true;
    for (const [i, { reject, timer }] of pend) { clearTimeout(timer); reject(new Error('CDP 连接已关闭')); pend.delete(i); }
  };
  ws.onclose = rejectPending;
  const send = (method, params = {}) => new Promise((resolve, reject) => {
    if (targetClosed) { reject(new Error('CDP 连接已关闭')); return; }
    const i = ++id;
    const timer = setTimeout(() => { pend.delete(i); reject(new Error(`CDP ${method} ${CALL_TIMEOUT_MS / 1000}s 无响应`)); }, CALL_TIMEOUT_MS);
    pend.set(i, { resolve, reject, timer });
    ws.send(JSON.stringify({ id: i, method, params }));
  });
  const on = (method, fn) => {
    if (!listeners.has(method)) listeners.set(method, []);
    listeners.get(method).push(fn);
    // Returning the unsubscribe lets a one-shot wait (a reload, a single load
    // event) remove itself instead of accumulating listeners across navigations.
    return () => {
      const list = listeners.get(method);
      if (!list) return;
      const i = list.indexOf(fn);
      if (i >= 0) list.splice(i, 1);
    };
  };
  const evaluate = async (expression, { await: aw = true } = {}) => {
    const r = await send('Runtime.evaluate', { expression, awaitPromise: aw, returnByValue: true, userGesture: true });
    if (r.exceptionDetails) throw new Error('page eval: ' + (r.exceptionDetails.exception?.description || r.exceptionDetails.text));
    return r.result.value;
  };
  // E2E_CPU_THROTTLE=<n>: the page's main thread runs n times slower. It shows how a
  // script's page waits behave on a busy host without loading the shared machine.
  if (Number(process.env.E2E_CPU_THROTTLE) > 1) await send('Emulation.setCPUThrottlingRate', { rate: Number(process.env.E2E_CPU_THROTTLE) });
  // LOOM_E2E_APPEARANCE: the page starts in that 界面外观 and a light run is scanned (appearance-probe.mjs).
  return instrumentCdp({ send, on, evaluate, close: () => { rejectPending(); ws.close(); } });
}

export { connectTarget };
