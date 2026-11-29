#!/usr/bin/env node
// U161 「升级前后状态一致」: build a rich user state with the old loomd + page
// (+ the old LoomKit stores), upgrade the way a user does (gateway upgrade
// from a paired device: the old supervisor swaps serve, ptyd keeps running;
// the page reloads; the new LoomKit reads the old Mac preferences), then
// compare a state inventory item by item. Every difference is listed.
//
// Invoke through web/dev/run-upgrade-keep.sh, which builds the binaries and
// runs this inside a private sandbox namespace:
//   node web/dev/upgrade-keep.mjs --old LOOMD --new LOOMD --mac-old BIN --mac-new BIN --sb DIR --out DIR
// Exit 0: no difference; 1: differences (diff.md / result.json); 2: the run
// itself failed (fatal in result.json).
import fs from 'node:fs';
import path from 'node:path';
import tls from 'node:tls';
import { createHash } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, connectNewPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { coverage, diffState, failing, renderDiff } from './upgrade-keep-diff.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k) => { const i = argv.indexOf(k); if (i < 0 || !argv[i + 1]) throw new Error(`missing ${k}`); return argv[i + 1]; };
const OLD = opt('--old'), NEW = opt('--new'), MAC_OLD = opt('--mac-old'), MAC_NEW = opt('--mac-new');
const SB = opt('--sb'), OUT = opt('--out');
const DIR = path.dirname(fileURLToPath(import.meta.url));
const hostNS = process.env.LOOM_KEEP_HOST_PID_NS;
if (!hostNS || fs.readlinkSync('/proc/self/ns/pid') === hostNS) throw new Error('Run through run-upgrade-keep.sh (private namespace required)');

// ------------------------------------------------------------ private world
// Everything lives under SB; HOME and every XDG root are private on top of the
// sandbox's own bind mounts, so `install`, the gateway upgrade and Prune only
// ever touch SB.
const HOME = path.join(SB, 'home');
const BIN = path.join(SB, 'bin');
const CTL = path.join(SB, 'ctl');
for (const d of [HOME, BIN, CTL, 'state', 'config/loom', 'cache', 'data', 'run', 'mac'].map((d) => path.isAbsolute(d) ? d : path.join(SB, d))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|XDG_)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|no_proxy|NO_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(SB, 'state'), XDG_CONFIG_HOME: path.join(SB, 'config'), XDG_CACHE_HOME: path.join(SB, 'cache'),
  XDG_DATA_HOME: path.join(SB, 'data'), XDG_RUNTIME_DIR: path.join(SB, 'run'), LOOM_CLI_PATH: BIN,
  PATH: safePath(BIN, path.join(HOME, '.local/bin')), SHELL: '/bin/bash', TZ: 'Asia/Shanghai',
  FAKE_CTL: CTL, FAKE_LEDGER: path.join(SB, 'fake-ledger.jsonl'),
  // fake-agent reports hooks through this absolute sandbox install path: the
  // link the old version installs. The upgrade retires it (no live terminal
  // has it in its command line), so these fake Agents report hooks before the
  // upgrade only.
  FAKE_LOOMD: path.join(HOME, '.local/bin/loomd'),
  GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid',
});
const STATE = path.join(SB, 'state', 'loom');
// The old version installs the loomd link; the upgrade moves the machine to
// the argo link and retires the old one.
const OLD_LINK = path.join(HOME, '.local/bin/loomd');
const LINK = path.join(HOME, '.local/bin/argo');
for (const name of ['fakeask', 'fakeplain']) {
  fs.writeFileSync(path.join(BIN, name), `#!/bin/sh\nFAKE_NAME=${name} exec node ${JSON.stringify(path.join(DIR, 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
}
// A fixed gateway port, as a real install has (6779): the Mac reconnects to
// the address it saved when pairing.
const GATEWAY_PORT = await freePort();
fs.writeFileSync(path.join(SB, 'config/loom/config.json'), JSON.stringify({
  gateway: { listen: `127.0.0.1:${GATEWAY_PORT}` },
  profiles: [
    { name: 'FakeAsk', engine: 'claude', command: 'fakeask' },
    { name: 'FakePlain', engine: 'claude', command: 'fakeplain' },
  ],
}), { mode: 0o600 });

const result = { started: new Date().toISOString(), old: OLD, new: NEW, steps: [], checks: [] };
const save = () => fs.writeFileSync(path.join(OUT, 'result.json'), JSON.stringify(result, null, 2));
const note = (k, v) => { result[k] = v; save(); console.log(k, JSON.stringify(v).slice(0, 400)); };
const stepLog = (s) => { result.steps.push({ at: new Date().toISOString(), step: s }); save(); console.log('\n==', s); };
const check = (name, ok, detail) => { result.checks.push({ name, ok: !!ok, detail }); save(); console.log(ok ? 'PASS' : 'FAIL', name); if (!ok) throw new Error(`${name}: ${JSON.stringify(detail).slice(0, 2000)}`); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, what, timeout = 30000) {
  const end = Date.now() + timeout; let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = 'error: ' + e.message; }
    await sleep(150);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 600)}）`);
}
const cli = (exe, args, extra = {}) => {
  const r = spawnSync(exe, args, { env: { ...env, ...extra }, encoding: 'utf8', timeout: 90000, maxBuffer: 32 << 20 });
  return { status: r.status, stdout: r.stdout || '', stderr: r.stderr || '', error: r.error?.message };
};
const must = (r, what) => { if (r.status !== 0) throw new Error(`${what}: ${r.stdout}${r.stderr}${r.error || ''}`); return r.stdout; };
const sha = (b) => createHash('sha256').update(b).digest('hex');
const gitIn = (cwd, ...a) => must(cli('git', ['-C', cwd, ...a]), `git ${a.join(' ')}`).trim();

// ---------------------------------------------------------------- fixtures
const REPOS = path.join(HOME, 'repos');
const ORDERS = path.join(REPOS, 'orders', 'main');
const BILLING = path.join(REPOS, 'billing', 'main');
const DOCS = path.join(REPOS, 'docs', 'main');
const NOTES = path.join(HOME, 'notes');
for (const [dir, file] of [[ORDERS, 'orders.go'], [BILLING, 'billing.go'], [DOCS, 'README.md']]) {
  fs.mkdirSync(dir, { recursive: true });
  gitIn(dir, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(dir, file), file.endsWith('.go') ? `package ${path.basename(path.dirname(dir))}\n\nfunc Total() int { return 1 }\n` : '# docs\n');
  gitIn(dir, 'add', '-A');
  gitIn(dir, 'commit', '-qm', 'base');
}
fs.mkdirSync(NOTES, { recursive: true });
fs.writeFileSync(path.join(NOTES, 'todo.md'), '- 升级前的待办\n');

// ------------------------------------------------------------------ loomd
const PORT = await freePort();
const BASE = `http://127.0.0.1:${PORT}`;
let token = '';
async function api(method, p, body, { allow = false } = {}) {
  const r = await fetch(BASE + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(45000) });
  const text = await r.text(); let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { json = text; }
  if (!r.ok && !allow) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return allow ? { status: r.status, body: json } : json;
}
const servePID = () => Number(fs.readFileSync(path.join(STATE, 'loomd.pid'), 'utf8').split(' ')[0]);
const procStart = (pid) => { try { const s = fs.readFileSync(`/proc/${pid}/stat`, 'utf8'); return s.slice(s.lastIndexOf(')') + 2).split(' ')[19]; } catch { return null; } };
function ptydProcess() {
  for (const p of fs.readdirSync('/proc').filter((n) => /^\d+$/.test(n))) {
    try {
      const cmd = fs.readFileSync(`/proc/${p}/cmdline`, 'utf8').split('\0');
      if (cmd[1] === 'ptyd') return { pid: +p, start: procStart(+p), exe: fs.readlinkSync(`/proc/${p}/exe`) };
    } catch { /* gone */ }
  }
  return null;
}

// --------------------------------------------------------- gateway client
// A paired device, exactly as the Mac's Tunnel uses it (v1 JSON header line,
// TLS 1.3 pinned to the pairing code's certificate fingerprint).
let gw = null; // {port, fingerprint, device, credential}
async function gateway(header, bytes) {
  const s = tls.connect({ host: '127.0.0.1', port: gw.port, rejectUnauthorized: false, minVersion: 'TLSv1.3' });
  let buffer = Buffer.alloc(0), ended = false, fault, wake;
  s.on('data', (b) => { buffer = Buffer.concat([buffer, b]); wake?.(); });
  s.on('error', (e) => { fault = e; wake?.(); });
  s.on('close', () => { ended = true; wake?.(); });
  s.setTimeout(60000, () => s.destroy(new Error('gateway timeout')));
  await new Promise((resolve, reject) => { s.once('secureConnect', resolve); s.once('error', reject); });
  if (createHash('sha256').update(s.getPeerCertificate().raw).digest('base64url') !== gw.fingerprint) { s.destroy(); throw new Error('gateway certificate fingerprint mismatch'); }
  const next = async () => {
    for (;;) {
      const i = buffer.indexOf(10);
      if (i >= 0) { const line = buffer.subarray(0, i); buffer = buffer.subarray(i + 1); return JSON.parse(line.toString()); }
      if (fault) throw fault;
      if (ended) throw new Error('gateway ended before reply');
      await new Promise((r) => { wake = r; }); wake = undefined;
    }
  };
  s.write(JSON.stringify({ v: 1, ...(gw.device ? { device: gw.device, token: gw.credential } : {}), ...header }) + '\n');
  if (bytes) s.write(bytes);
  const reply = await next();
  if (!reply.ok) { s.destroy(); throw new Error(`gateway ${header.op}: ${JSON.stringify(reply)}`); }
  return { s, reply, next };
}
async function pair(exe) {
  const out = must(cli(exe, ['pair', '--host', '127.0.0.1', '--no-qr']), 'argo pair');
  const code = out.split('\n').find((l) => /^(?:argo1|loom1):/.test(l));
  if (!code) throw new Error('no pairing code: ' + out);
  const f = code.split(':');
  gw = { port: Number(f.at(-3)), fingerprint: f.at(-2) };
  const g = await gateway({ op: 'pair', secret: f.at(-1), name: 'upgrade-keep Mac' });
  gw.device = g.reply.device; gw.credential = g.reply.token; g.s.destroy();
  return gw;
}

// ------------------------------------------------- fake Mac browser host
// The Mac shell's WKWebView host on /api/browser/host, protocol-faithful
// enough for opening, takeover and the catalog (e2e-browser-agent-tabs.mjs).
let host = null;
const hostLog = [];
// The shell grants one workspace at a time (host.go grant); the Agent tabs live in it.
async function connectHost(grantWs) {
  const sock = new WebSocket(`ws://127.0.0.1:${PORT}/api/browser/host`, { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
  const inbox = [];
  let seq = 0, epoch = 0;
  const send = (m) => sock.send(JSON.stringify({ ...m, epoch }));
  sock.onmessage = (e) => {
    const m = JSON.parse(e.data);
    hostLog.push({ at: Date.now(), type: m.type, op: m.op, active: m.active, reason: m.reason });
    if (m.type !== 'command') { inbox.push(m); return; }
    const url = String(m.args?.url || '');
    if (m.op === 'open' || m.op === 'goto') {
      seq += 1;
      const title = 'Page ' + new URL(url).pathname;
      send({ type: 'reply', id: m.id, ok: true, result: m.op === 'open'
        ? { tabState: { url, title, loading: false, canGoBack: false, canGoForward: false, takeover: false, seq } }
        : { page: { url, title, navigated: true } } });
      return;
    }
    send({ type: 'reply', id: m.id, ok: true, result: {} });
  };
  await new Promise((resolve, reject) => { sock.onopen = resolve; sock.onerror = () => reject(new Error('browser host WS failed')); });
  const next = async (type, pred = () => true) => {
    for (let i = 0; i < 600; i++) {
      const at = inbox.findIndex((m) => m.type === type && pred(m));
      if (at >= 0) return inbox.splice(at, 1)[0];
      await sleep(25);
    }
    throw new Error('browser host got no ' + type);
  };
  const hello = await next('hello');
  epoch = hello.epoch;
  send({ type: 'ready', protocol: 1, revision: hello.revision });
  send({ type: 'grant', token: 'g_keep_grant', workspace: grantWs });
  await next('grantState', (m) => m.active === true);
  const beat = setInterval(() => send({ type: 'heartbeat', token: 'g_keep_grant', workspace: grantWs }), 4000);
  host = { sock, send, next, hello, close: () => { clearInterval(beat); try { sock.close(); } catch { /* closed */ } } };
  return host;
}

// ------------------------------------------------------------------ page
// Page-side probes. They read the page's own state (`__loom`, localStorage)
// and the DOM; seed steps call the page's own modules, as its UI does.
const PAGE_HELPERS = `window.__keep = {
  api: () => import('/js/api.js').then((m) => m.api),
  storage() { const o = {}; for (let i = 0; i < localStorage.length; i++) { const k = localStorage.key(i); o[k] = localStorage.getItem(k); } return o; },
  // What the user sees right now: sidebar rows, the terminal tab strip, the
  // panes of the shown tab and the editor tab strip.
  view() {
    const L = window.__loom;
    const vis = (e) => !!e && e.checkVisibility?.() !== false && e.getClientRects().length > 0;
    return {
      hostID: L.app.hostId || window.loomNative?.hostID || null,
      ws: L.app.wsId, ctx: L.app.ui.ctx,
      sidebar: [...document.querySelectorAll('.sb-tree .t-row')].map((r) => ({ id: r.dataset.id, label: r.getAttribute('aria-label') || r.textContent.trim(), expanded: r.getAttribute('aria-expanded'), selected: r.getAttribute('aria-selected') })),
      tabs: [...document.querySelectorAll('.tabs [role=tab]')].map((t) => ({ label: t.querySelector('.label')?.textContent ?? '', panes: Number((t.querySelector('.n')?.textContent || '×1').slice(1)), selected: t.getAttribute('aria-selected') === 'true' })),
      panes: L.term.allPanes().filter((p) => p.ctx === L.app.ui.ctx && vis(p.el)).map((p) => ({ kind: p.kind, label: p.label() })),
      editorTabs: [...document.querySelectorAll('.code-tabs [role=tab]')].map((t) => ({ label: t.textContent.trim(), selected: t.getAttribute('aria-selected') === 'true' })),
      sidebarHidden: !!L.app.ui.sidebarHidden,
      settings: { ...L.app.settings },
    };
  },
  async layoutKey(ws) {
    const host = window.__loom.app.hostId;
    if (!host) return 'loom.ws.' + ws; // old single-host page
    const s = await import('/js/host-storage.js');
    return s.storageSlot(s.LAYOUT_WS, host, ws);
  },
  // The page's own native-layout snapshot (native-layout.js publishNativeLayout,
  // full seed): what the Mac shell receives in layoutSave and stores. A
  // host-aware page (host-storage.js, Argo 1.0.9) keeps one slot per host and
  // workspace, loom.ws.<host>.<id>, as canonicalLayout reads them; the single-host
  // page before it keeps loom.ws.<id> and exports the timestamp keys itself.
  async nativeSnapshot(hostID) {
    const m = await import('/js/layout-model.js');
    const hs = await import('/js/host-storage.js').catch(() => null);
    const pageHost = window.__loom.app.hostId;
    const aware = !!(hs && pageHost);
    const at = (key) => Number(localStorage.getItem(key) || 0);
    const workspaces = {};
    let savedAt = at(aware ? hs.storageSlot(hs.LAYOUT_LAST_WS_SAVED_AT, pageHost) : m.LAYOUT_LAST_WS_SAVED_AT);
    for (let i = 0; i < localStorage.length; i++) {
      const k = localStorage.key(i);
      let id, saved;
      if (aware) {
        const hit = hs.parseSlot(k, hs.LAYOUT_WS);
        if (!hit || hit.hostID !== pageHost) continue;
        id = hit.id; saved = at(hs.storageSlot(hs.LAYOUT_SAVED_AT, pageHost, id));
      } else {
        if (!k.startsWith('loom.ws.')) continue;
        id = k.slice(8); saved = at(m.LAYOUT_SAVED_AT_PREFIX + id);
      }
      const one = m.snapshotWorkspace(JSON.parse(localStorage.getItem(k)), saved);
      if (one) { workspaces[id] = one; savedAt = Math.max(savedAt, one.savedAt); }
    }
    const lastKey = aware ? hs.storageSlot(hs.LAYOUT_LAST_WS, pageHost) : 'loom.lastWs';
    return m.makeNativeLayout({ hostID, lastWs: JSON.parse(localStorage.getItem(lastKey)), workspaces, savedAt });
  },
};`;
let chrome = null, page = null;
const ev = (js) => page.evaluate(js);
const errors = [];
async function openPage(target, url, { preload = '' } = {}) {
  await target.send('Page.enable');
  await target.send('Runtime.enable');
  target.on('Runtime.exceptionThrown', (e) => errors.push({ url, text: e.exceptionDetails?.exception?.description || e.exceptionDetails?.text }));
  await target.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  // WKWebView's atDocumentStart runs after the document element exists;
  // Chrome's new-document scripts may run before it. Wait for it (a
  // microtask, long before the page's module scripts).
  if (preload) await target.send('Page.addScriptToEvaluateOnNewDocument', { source: `(function boot() {
    if (!document.documentElement) { new MutationObserver((_, o) => { if (document.documentElement) { o.disconnect(); boot(); } }).observe(document, { childList: true }); return; }
    ${preload}
    window.__preloadDone = true;
  })();` });
  await target.send('Page.addScriptToEvaluateOnNewDocument', { source: `addEventListener('DOMContentLoaded', () => { ${PAGE_HELPERS} });` });
  await target.send('Page.navigate', { url });
  await until(() => target.evaluate("document.documentElement.dataset.ready === '1' && !!window.__keep && !!window.__loom"), 'page ready ' + url, 60000);
}
async function reloadPage() {
  await ev('window.__oldDocument = true');
  await page.send('Page.reload', { ignoreCache: true });
  await until(() => ev("!window.__oldDocument && document.documentElement.dataset.ready === '1' && !!window.__keep"), 'reloaded page ready', 60000);
}
// Put localStorage back exactly as dumped, with no app page alive to flush its
// in-memory layout over it: a same-origin static file is the only document.
async function restoreStorage(storage) {
  await page.send('Page.navigate', { url: `${BASE}/css/app.css` });
  await until(() => ev("location.pathname === '/css/app.css' && document.readyState === 'complete'"), 'static same-origin document');
  await ev(`(() => { localStorage.clear(); for (const [k, v] of Object.entries(${JSON.stringify(storage)})) localStorage.setItem(k, v); return localStorage.length; })()`);
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev("document.documentElement.dataset.ready === '1' && !!window.__keep && !!window.__loom"), 'page ready after restore', 60000);
}
// Settled: the page has the workspace's terminals and the tab strip drawn.
async function settle(label) {
  await until(() => ev(`(() => { const L = __loom; const c = L.app.ui.contexts[L.app.ui.ctx]; return !c || !c.tabs.length || document.querySelectorAll('.tabs [role=tab]').length > 0; })()`), 'tab strip ' + label, 30000);
  await sleep(800);
}
async function goto(ws, ctx) {
  if (await ev('__loom.app.wsId') !== ws) {
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws)})`);
    await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws)}`), 'switch workspace');
  }
  if (ctx && await ev('__loom.app.ui.ctx') !== ctx) {
    await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
    await until(() => ev(`__loom.app.ui.ctx === ${JSON.stringify(ctx)}`), 'switch context ' + ctx);
  }
  await settle(ws + ' ' + ctx);
}
async function newTerminal() {
  const before = await ev('__loom.term.allPanes().length');
  const info = await ev('__loom.term.newTerminal().then((r) => r && r.id)');
  if (!info) throw new Error('newTerminal failed');
  await until(() => ev(`__loom.term.allPanes().length > ${before}`), 'terminal pane');
  return info;
}
async function split(dir) {
  const before = new Set(await ev("__loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id)"));
  if (!await ev(`Promise.resolve(__loom.term.splitFocused(${JSON.stringify(dir)})).then((r) => !!r)`)) throw new Error('split failed');
  return until(async () => (await ev("__loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id)")).find((id) => !before.has(id)), 'split pane');
}
async function newAgent(profile, cwd, wsId) {
  const before = new Set((await api('GET', `/api/terminals?ws=${wsId}`)).map((t) => t.id));
  if (!await ev(`__loom.term.newAgent(${JSON.stringify(profile)}, ${JSON.stringify(cwd)}).then((r) => !!r)`)) throw new Error('newAgent failed: ' + profile);
  const t = await until(async () => (await api('GET', `/api/terminals?ws=${wsId}`)).find((x) => !before.has(x.id) && x.agent), 'agent terminal');
  return { term: t.id, run: t.agent.run };
}
const agentCard = async (wsId, run) => (await api('GET', `/api/agents?ws=${wsId}`)).find((a) => a.run === run);
// A finished turn, not the idle state a fresh CLI starts in (no start time).
const finished = (c) => c?.state === 'done' && Date.parse(c.stateStartedAt) > Date.UTC(2000, 0, 1);
const pageApi = (call) => ev(`window.__keep.api().then((api) => api.${call})`);

// ------------------------------------------------------------------ seed
// The user's state, built with the old version. W = workspaces, T = terminals,
// A = Agent runs; their ids are recorded in result.fixture.
const W = {}, T = {}, A = {}, B = {};
const HOST_LOCAL = '0f1e2d3c-4b5a-4968-8776-655443322110';
const HOST_DEV = '1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d';
const HOST_OTHER = '2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e';
async function seed() {
  stepLog('seed: projects, workspaces, task context (API, before the page loads)');
  const req = (p, b, m) => api(m, p, b);
  const w1 = await createProjectFixture(req, '订单', [ORDERS, BILLING], { focus: [ORDERS, BILLING] });
  W.orders = w1.id;
  const p1 = w1.projectId;
  const w1b = await api('POST', '/api/workspaces', { projectId: p1, name: '订单-评审' });
  W.review = (await api('PUT', `/api/workspaces/${w1b.id}`, { focus: [BILLING] })).id;
  const w2 = await createProjectFixture(req, '笔记', [NOTES, DOCS], { focus: [NOTES, DOCS] });
  W.notes = w2.id;
  await api('PUT', `/api/workspaces/${W.notes}`, { name: '读书笔记' });
  await api('POST', `/api/workspaces/${W.orders}/tasks`, { name: 'fix-login', repos: [ORDERS] });
  note('fixture', { W, repos: { ORDERS, BILLING, DOCS, NOTES } });

  stepLog('seed: page (old version)');
  chrome = await launchChrome([], { ...env, LOOM_CHROME: process.env.LOOM_CHROME });
  page = await connectPage(chrome.port);
  await openPage(page, `${BASE}/?t=${token}`);
  await connectHost(W.orders);

  // 订单 › orders: a split tab, a renamed tab, an Agent waiting for an answer.
  await goto(W.orders, 'root:' + ORDERS);
  T.ordersA = await newTerminal();
  T.ordersB = await split('h');
  T.ordersLog = await newTerminal();
  await pageApi(`renameTerminal(${JSON.stringify(T.ordersLog)}, '构建日志')`);
  Object.assign(A, { ask: await newAgent('FakeAsk', ORDERS, W.orders) });
  await api('POST', `/api/terminals/${A.ask.term}/input`, { data: '导出用什么格式 [fake {"ask":{"text":"导出用哪个格式？","options":["CSV","JSON"]}}]\r' });
  await until(async () => (await agentCard(W.orders, A.ask.run))?.state === 'waiting', 'Agent waiting for an answer', 45000);
  // The editor tab of the orders repository.
  await ev(`__loom.code.selectRoot(${JSON.stringify('root:' + ORDERS)}, ${JSON.stringify(ORDERS)})`);

  // 订单 › billing: a finished, renamed Agent; its browser tabs, one taken over.
  await goto(W.orders, 'root:' + BILLING);
  T.billing = await newTerminal();
  A.done = await newAgent('FakePlain', BILLING, W.orders);
  await api('POST', `/api/terminals/${A.done.term}/input`, { data: '核对账单 [fake {"sleep":1}]\r' });
  await until(async () => finished(await agentCard(W.orders, A.done.run)), 'Agent done', 45000);
  await pageApi(`renameAgent(${JSON.stringify(A.done.run)}, '账单修复')`);
  for (const url of ['http://billing.example/invoices', 'http://billing.example/report']) {
    // The Agent runs the command in its own terminal: serve takes the caller from the
    // process tree (control gate), so a claim of LOOM_RUN_ID from outside is refused.
    const open = { run: [OLD_LINK, 'browser', '--workspace', W.orders, 'open', url] };
    await api('POST', `/api/terminals/${A.done.term}/input`, { data: `打开 ${url} [fake ${JSON.stringify(open)}]\r` });
    await until(async () => (await api('GET', `/api/browser/tabs?ws=${W.orders}`)).tabs.some((t) => t.ws === W.orders && t.url === url), 'browser tab ' + url, 45000);
    await until(async () => finished(await agentCard(W.orders, A.done.run)), 'Agent done after browser open', 45000);
  }
  const tabs = (await api('GET', `/api/browser/tabs?ws=${W.orders}`)).tabs.filter((t) => t.ws === W.orders);
  check('seed: two Agent browser tabs', tabs.length === 2, tabs);
  B.taken = tabs[0].id; B.agent = tabs[1].id;
  host.send({ type: 'ui', requestId: 'take-1', ws: W.orders, tab: B.taken, action: 'takeover', active: true });
  check('seed: user took over a tab', (await host.next('uiResult', (m) => m.requestId === 'take-1')).ok === true, B);
  await ev(`__loom.browser.newBrowserPane({ tab: ${JSON.stringify(B.taken)}, focus: false })`);
  // A terminal closed by the user (⌘⇧T history).
  T.closed = await newTerminal();
  await ev('__loom.term.closeFocused()');
  // An idle fresh shell closes without asking; one with a foreground process asks first.
  await until(async () => (await ev(`(() => { const b = [...document.querySelectorAll('.dialog button')].find((x) => x.textContent.includes('结束并关闭')); if (b) b.click(); return !!b; })()`))
    || !(await api('GET', `/api/terminals?ws=${W.orders}`)).some((t) => t.id === T.closed && t.alive), 'close confirmation');
  await until(async () => !(await api('GET', `/api/terminals?ws=${W.orders}`)).some((t) => t.id === T.closed && t.alive), 'closed terminal gone');

  // 订单 › task fix-login: a vertical split.
  await goto(W.orders, 'task:fix-login');
  T.task = await newTerminal();
  T.taskB = await split('v');

  // 订单: sidebar pins, collapsed task in the context list, wider sidebar.
  await ev(`(() => { const u = __loom.app.ui; u.selected = [${JSON.stringify(BILLING)}]; u.collapsed = ['task:fix-login']; u.sizes.sidebar = 312; })()`);
  await ev("import('/js/state.js').then((m) => m.saveUiNow())");

  // 读书笔记: three panes in one tab and a finished Agent in docs.
  await goto(W.notes, 'root:' + NOTES);
  T.notes = await newTerminal();
  T.notesB = await split('v');
  T.notesC = await split('h');
  await goto(W.notes, 'root:' + DOCS);
  A.docs = await newAgent('FakePlain', DOCS, W.notes);
  await api('POST', `/api/terminals/${A.docs.term}/input`, { data: '整理目录 [fake {"sleep":1}]\r' });
  await until(async () => finished(await agentCard(W.notes, A.docs.run)), 'docs Agent done', 45000);

  // 订单-评审: one shell.
  await goto(W.review, 'root:' + BILLING);
  T.review = await newTerminal();

  stepLog('seed: settings (page-owned and argo-owned, through the page modules)');
  await ev(`(async () => {
    const s = __loom.app.settings;
    Object.assign(s, { termFont: 16, notify: false, usageIndicator: false, browserLinkSwap: true, continuePlanLimit: 5 });
    (await import('/js/state.js')).saveSettings();
  })()`);
  await pageApi('setContinueSettings({ planLimit: 5 })');
  await pageApi('updateCheckpointSettings({ keep: 12 })');
  await pageApi('setPhoneSettings({ agentTools: false })');
  await pageApi(`createQuickCommand({ scope: 'global', name: '跑测试', kind: 'shell', command: 'go test ./...' })`);
  // An outbound notification target, disabled (the sandbox has no network anyway).
  await api('PUT', '/api/notify/targets', { targets: [{ name: '研发群', kind: 'json', url: 'http://127.0.0.1:9/argo-notify', events: ['agent.question', 'task.done'], includeBody: true, onlyWhenAway: true, enabled: false }] });

  stepLog('seed: checkpoint and review comment');
  await pageApi(`createCheckpoint(${JSON.stringify(W.orders)}, { note: '升级前' })`);
  await api('POST', '/api/review/notes', { ws: W.orders, repo: ORDERS, path: 'orders.go', side: 'new', startLine: 3, endLine: 3, body: '这里为什么固定返回 1？' });

  note('fixture', { W, T, A, B, repos: { ORDERS, BILLING, DOCS, NOTES } });
}
// The last things the user did before the upgrade. Runs after the
// before-walk: opening a workspace reveals (un-collapses) its project row.
async function finalize() {
  stepLog('seed: sidebar collapse and the final view');
  // Collapse the 笔记 project by clicking its row, as the user does.
  await ev(`(() => { const r = [...document.querySelectorAll('.sb-tree .t-row.project-row')].find((x) => x.textContent.includes('笔记')); r.click(); return true; })()`);
  await until(() => ev(`[...document.querySelectorAll('.sb-tree .t-row.project-row')].find((x) => x.textContent.includes('笔记'))?.getAttribute('aria-expanded') === 'false'`), 'project collapsed');
  await goto(W.orders, 'root:' + BILLING);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(T.billing)})`);
  await ev("import('/js/state.js').then((m) => m.saveUiNow())");
}

// --------------------------------------------------------------- snapshot
// loomd's view of the user's data. Raw responses; upgrade-keep-diff.mjs picks
// the user-visible fields.
async function apiState() {
  const s = { projects: await api('GET', '/api/projects'), workspaces: await api('GET', '/api/workspaces'), terminals: await api('GET', '/api/terminals'), perWs: {} };
  for (const ws of s.workspaces) {
    const q = `?ws=${encodeURIComponent(ws.id)}`;
    const notes = {};
    for (const r of ws.roots || []) if (r.git) notes[r.path] = await api('GET', `/api/review/notes${q}&repo=${encodeURIComponent(r.path)}`);
    s.perWs[ws.id] = {
      agents: await api('GET', '/api/agents' + q),
      browser: await api('GET', '/api/browser/tabs' + q),
      checkpoints: await api('GET', '/api/checkpoints' + q),
      sessions: await api('GET', '/api/sessions' + q),
      notes,
    };
  }
  s.settings = {
    continue: await api('GET', '/api/agents/continue/settings'),
    checkpoints: await api('GET', '/api/checkpoints/settings'),
    phone: await api('GET', '/api/phone/settings'),
    quickCommands: await api('GET', '/api/quick-commands'),
    notifyTargets: await api('GET', '/api/notify/targets'),
  };
  return s;
}
// The page: the first screen as loaded, every key of localStorage, then each
// stored context of each workspace (the walk restores the original
// selection; it runs after the storage dump so it cannot change it).
async function pageState(label) {
  await settle(label);
  const png = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(OUT, `screen-${label}.png`), Buffer.from(png.data, 'base64'));
  return { first: await ev('window.__keep.view()'), storage: await ev('window.__keep.storage()') };
}
// Each stored context of each workspace, opened the way the user switches.
// Switching saves (current context, MRU, revealed project rows), so the
// before-walk runs before finalize() and the after-walk after the dumps.
async function walkAll() {
  stepLog('walk every stored context');
  const first = await ev('window.__keep.view()');
  const storage = await ev('window.__keep.storage()');
  const walk = [];
  const lastWs = first.ws;
  const workspaces = await ev('__loom.app.workspaces.map((w) => w.id)');
  for (const ws of workspaces) {
    const key = await ev('window.__keep.layoutKey(' + JSON.stringify(ws) + ')');
    const saved = JSON.parse(storage[key] || 'null');
    if (!saved) continue;
    for (const ctx of Object.keys(saved.contexts || {}).sort()) {
      if (!saved.contexts[ctx]?.tabs?.length) continue;
      await goto(ws, ctx);
      walk.push({ ws, ctx, view: await ev('window.__keep.view()') });
    }
    if (saved.ctx) await goto(ws, saved.ctx);
  }
  await goto(lastWs, first.ctx);
  return walk;
}
async function snapshot(label, walk) {
  stepLog('snapshot ' + label);
  const s = { api: await apiState(), page: await pageState(label) };
  s.page.walk = walk ?? await walkAll();
  fs.writeFileSync(path.join(OUT, `snapshot-${label}.json`), JSON.stringify(s, null, 2));
  return s;
}

// ------------------------------------------------------------------- Mac
function macSpec(extra = {}) {
  return {
    suite: 'loom.upgrade-keep', layoutDir: path.join(SB, 'mac', 'layouts'),
    // pair() completed against this sandbox gateway; the two other saved
    // hosts have no live connection and must not be advertised as online.
    connectedHosts: [HOST_DEV],
    hosts: [
      { id: HOST_LOCAL, name: '本机', address: '', gatewayPort: 0, fingerprint: '', deviceID: '', local: true },
      { id: HOST_DEV, name: '开发机（沙箱）', address: '127.0.0.1', gatewayPort: gw.port, fingerprint: gw.fingerprint, deviceID: gw.device, localPort: PORT, socksPort: PORT + 1, autoInstall: true },
      { id: HOST_OTHER, name: '备用开发机', address: '192.0.2.9', gatewayPort: 6779, fingerprint: gw.fingerprint, deviceID: 'dev-other', localPort: 3555, autoInstall: false, browserViaDevMachine: false },
    ],
    ...extra,
  };
}
function mac(bin, cmd, spec) {
  const file = path.join(SB, 'mac', `spec-${cmd}-${bin === MAC_OLD ? 'old' : 'new'}.json`);
  fs.writeFileSync(file, JSON.stringify(spec, null, 2));
  // Foundation on Linux keeps the suite under HOME/.config.
  const out = must(spawnSync(bin, [cmd, file], { env: { ...env, HOME: path.join(SB, 'mac', 'home'), XDG_CONFIG_HOME: path.join(SB, 'mac', 'home', '.config') }, encoding: 'utf8', timeout: 60000 }), `mac ${cmd}`);
  return JSON.parse(out);
}

// --------------------------------------------------------------- upgrade
// Same path as the Mac's Tunnel.upgrade: a v1 `upgrade` with sha256/size from
// the paired device; the running (old) supervisor installs it and swaps serve.
async function upgrade() {
  stepLog('upgrade: gateway upload of the new argo (old supervisor swaps serve, ptyd stays)');
  const bytes = fs.readFileSync(NEW), before = servePID(), ptyd = ptydProcess();
  const takeover = (tabs) => tabs.filter((t) => t.ws === W.orders).map((t) => ({ id: t.id, owner: t.owner, takeover: t.takeover }));
  note('browserTakeoverBeforeUpgrade', { file: takeover(JSON.parse(fs.readFileSync(path.join(STATE, 'browser/tabs.json'), 'utf8')).tabs), api: takeover((await api('GET', `/api/browser/tabs?ws=${W.orders}`)).tabs) });
  const g = await gateway({ op: 'upgrade', sha256: sha(bytes), size: bytes.length }, bytes);
  g.s.destroy();
  note('upgradeReply', g.reply);
  const installed = fs.realpathSync(g.reply.path);
  await until(async () => {
    const pid = servePID();
    if (pid === before) return false;
    if (fs.readlinkSync(`/proc/${pid}/exe`) !== installed) return false;
    return (await api('GET', '/api/health', undefined, { allow: true })).status === 200;
  }, 'new serve healthy', 60000);
  const health = await api('GET', '/api/health');
  const newVersion = JSON.parse(must(cli(NEW, ['version', '--json']), 'new version'));
  check('upgrade: new serve reports the new version', health.version === newVersion.version && health.commit === newVersion.commit, { health: { version: health.version, commit: health.commit }, newVersion });
  const after = ptydProcess();
  check('upgrade: ptyd kept (same pid and start)', after && ptyd && after.pid === ptyd.pid && after.start === ptyd.start, { before: ptyd, after });
  // The old serve installs the pushed file as <version>/loomd and switches the
  // loomd link, the one link the old supervisor rolls back. While that
  // supervisor runs the daemon, argo and argo-cli are aliases of the loomd
  // link: whatever it does to the link, all three follow.
  const aliasOf = (name) => { try { return fs.readlinkSync(path.join(HOME, '.local/bin', name)); } catch { return null; } };
  check('upgrade: the loomd link names the new binary and argo and argo-cli follow it', fs.realpathSync(OLD_LINK) === installed && aliasOf('argo') === 'loomd' && aliasOf('argo-cli') === 'loomd' && fs.realpathSync(LINK) === installed, { loomd: fs.readlinkSync(OLD_LINK), argo: aliasOf('argo'), argoCLI: aliasOf('argo-cli'), installed });
  note('upgraded', { serve: { before, after: servePID() }, ptyd: after, installed, events: fs.existsSync(path.join(STATE, 'supervise/events.jsonl')) ? fs.readFileSync(path.join(STATE, 'supervise/events.jsonl'), 'utf8').trim().split('\n') : [] });
  // The new CLI must recognise the processes the old supervisor runs
  // (upgrade_rehearsal: an older supervisor lacked its identity records).
  const status = JSON.parse(must(cli(NEW, ['status', '--json']), 'new status'));
  note('statusAfterUpgrade', status);
  check('upgrade: new CLI verifies serve, supervisor and ptyd', status.serve?.verified && status.supervisor?.verified && status.ptyd?.verified !== false, { serve: status.serve, supervisor: status.supervisor, ptyd: status.ptyd });
  // Before the (fake) Mac browser host reconnects: what the new serve loaded.
  note('browserTakeoverAfterUpgrade', { file: takeover(JSON.parse(fs.readFileSync(path.join(STATE, 'browser/tabs.json'), 'utf8')).tabs), api: takeover((await api('GET', `/api/browser/tabs?ws=${W.orders}`)).tabs) });
  // The Mac reconnects with the device credential it paired with before.
  const g2 = await gateway({ op: 'control' });
  const hello = await g2.next(); g2.s.destroy();
  check('upgrade: the paired Mac device reconnects without re-pairing', hello.version === newVersion.version, { device: gw.device, hello: { version: hello.version, commit: hello.commit } });
  // The Mac shell's browser host reconnects to the new serve.
  host?.close();
  await connectHost(W.orders);
}

// The Mac mirror: a page whose origin has no localStorage (the tunnel's local
// port changed) gets its layout only from the shell's HostLayoutStore record,
// injected by the new LoomKit's own bootstrap script.
async function mirrorState(bootstrapScript) {
  stepLog('Mac layout mirror: fresh origin, layout from the new LoomKit bootstrap');
  const target = await connectNewPage(chrome.port);
  try {
    await openPage(target, `http://localhost:${PORT}/?t=${token}`, { preload: bootstrapScript });
    await until(() => target.evaluate(`(() => { const L = __loom; const c = L.app.ui.contexts[L.app.ui.ctx]; return !c || !c.tabs.length || document.querySelectorAll('.tabs [role=tab]').length > 0; })()`), 'mirror tab strip', 30000);
    await sleep(800);
    return {
      first: await target.evaluate('window.__keep.view()'), storage: await target.evaluate('window.__keep.storage()'),
      probe: await target.evaluate("({ native: typeof window.loomNative, hostID: window.loomNative?.hostID ?? null, layout: !!window.loomNative?.hostLayout, mac: document.documentElement.classList.contains('loom-mac'), origin: location.origin, done: window.__preloadDone ?? null })"),
    };
  } finally { target.close(); }
}

// The daemon restarts under a new supervisor (a reboot, a stop and a start, a
// handover): argo becomes a link of its own and argo-cli follows it, because
// nothing rolls back to the old name any more. The Agents this harness started
// before the upgrade have the loomd link in their hooks, so that link is not
// removed: it stays and names the new binary until those Agents end.
async function newSupervisor() {
  stepLog('the daemon restarts under a new supervisor: argo is a link of its own, loomd stays for the live Agents');
  const ptyd = ptydProcess();
  must(cli(LINK, ['stop']), 'argo stop');
  must(cli(LINK, ['serve', '--daemon', '--port', String(PORT)]), 'argo serve --daemon');
  await until(async () => (await api('GET', '/api/health', undefined, { allow: true })).status === 200, 'new serve health', 60000);
  await until(() => fs.readlinkSync(LINK) !== 'loomd', 'argo link of its own', 60000);
  const argoCLI = fs.readlinkSync(path.join(HOME, '.local/bin/argo-cli'));
  check('new supervisor: argo is a link of its own and argo-cli follows it', path.basename(fs.readlinkSync(LINK)) === 'argo' && path.basename(fs.realpathSync(LINK)) === 'argo' && argoCLI === 'argo', { argo: fs.readlinkSync(LINK), argoCLI });
  check('new supervisor: the loomd link stays for the Agents started before and names the new binary', fs.realpathSync(OLD_LINK) === fs.realpathSync(LINK), { loomd: fs.readlinkSync(OLD_LINK), argo: fs.readlinkSync(LINK) });
  const status = JSON.parse(must(cli(LINK, ['status', '--json']), 'status after the restart'));
  const after = ptydProcess();
  check('new supervisor: ptyd kept (same pid and start) and the new CLI verifies serve and supervisor', after && ptyd && after.pid === ptyd.pid && after.start === ptyd.start && status.serve?.verified && status.supervisor?.verified, { before: ptyd, after, serve: status.serve, supervisor: status.supervisor });
}

let exitCode = 2;
try {
  stepLog('old argo: install into the private layout and start (serve --daemon → supervisor)');
  note('versions', { old: JSON.parse(must(cli(OLD, ['version', '--json']), 'old version')), new: JSON.parse(must(cli(NEW, ['version', '--json']), 'new version')) });
  must(cli(OLD, ['install']), 'old install');
  must(cli(OLD_LINK, ['serve', '--daemon', '--port', String(PORT)]), 'serve --daemon');
  token = must(cli(OLD_LINK, ['token']), 'token').trim();
  await until(async () => (await api('GET', '/api/health', undefined, { allow: true })).status === 200, 'old serve health');
  await pair(OLD_LINK);
  note('pairing', { gatewayPort: gw.port, device: gw.device, fingerprint: gw.fingerprint });

  await seed();
  await finalize();
  const before = await snapshot('before');
  // Undo the walk's own saves, then reload the old page once: what the old
  // version itself does not keep across a reload is the baseline, reported
  // apart from what the upgrade changes.
  await restoreStorage(before.page.storage);
  const baseline = { page: await pageState('baseline') };
  await restoreStorage(before.page.storage);
  // Mac shell state, written by the old LoomKit; the layout record is the old
  // page's own native snapshot.
  const layout = await ev(`window.__keep.nativeSnapshot(${JSON.stringify(HOST_DEV)})`);
  const urls = before.api.perWs[W.orders].browser.tabs.map((t) => t.url);
  const spec = macSpec({
    layout: { [HOST_DEV]: layout },
    cookies: { [HOST_DEV]: false, [HOST_OTHER]: true },
    zoom: { [HOST_DEV]: [{ site: 'billing.example', level: 1.25 }, { site: 'docs.example', level: 0.8 }] },
    history: { [HOST_DEV]: urls.map((url, i) => ({ url, title: 'Page ' + new URL(url).pathname, at: 1_700_000_000 + i })) },
    // The switches the old shell held, if the old LoomKit has the store.
    notify: { [HOST_DEV]: { needsYou: false, done: false } },
  });
  note('macWrite', mac(MAC_OLD, 'write', spec));
  const macBefore = mac(MAC_OLD, 'dump', spec);
  note('macBefore', macBefore);

  await upgrade();
  stepLog('page reload: the new serve\'s web assets');
  await reloadPage();
  const after = await snapshot('after');
  const macAfter = mac(MAC_NEW, 'dump', spec);
  // The new page proposes its (migrated) pair at boot; the shell adopts it
  // only for a host it has no value for (notify-bridge-model.js start()).
  const proposed = { needsYou: !!after.page.first.settings.notifyNeedsYou, done: !!after.page.first.settings.notifyDone };
  const adopted = macAfter.notifyStore ? mac(MAC_NEW, 'adopt', { ...spec, proposal: { [HOST_DEV]: proposed } }).adopted[HOST_DEV] : null;
  note('macAfter', macAfter);
  note('notifyAdopt', { proposed, adopted });
  const mirror = await mirrorState(macAfter.perHost[HOST_DEV].bootstrapScript);
  note('mirror', mirror);
  note('pageExceptions', errors);
  await newSupervisor();

  const diffs = diffState({ before, after, baseline, macBefore, macAfter, notify: { oldPage: before.page.first.settings, oldShell: macBefore.perHost[HOST_DEV].notify, proposed, adopted }, mirror, fixture: { W, T, A, B } });
  note('coverage', coverage({ before, macBefore }));
  note('diffs', diffs);
  fs.writeFileSync(path.join(OUT, 'diff.md'), renderDiff(diffs, { old: result.versions.old, new: result.versions.new }));
  console.log(renderDiff(diffs, { old: result.versions.old, new: result.versions.new }));
  exitCode = diffs.some(failing) ? 1 : 0;
} catch (e) {
  note('fatal', e.stack);
  note('hostLog', hostLog.slice(-60));
  exitCode = 2;
} finally {
  try {
    if (page) { const png = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(OUT, 'screen-final.png'), Buffer.from(png.data, 'base64')); }
  } catch { /* page gone */ }
  host?.close();
  try { page?.close(); } catch { /* closed */ }
  if (chrome) await chrome.close();
  fs.writeFileSync(path.join(CTL, '_die'), '');
  for (const link of [LINK, OLD_LINK]) if (fs.existsSync(link)) { cli(link, ['stop']); break; }
  for (const log of ['loomd.log', 'ptyd.log', 'supervise/events.jsonl']) {
    const f = path.join(STATE, log);
    if (fs.existsSync(f)) fs.copyFileSync(f, path.join(OUT, path.basename(log)));
  }
  note('exitCode', exitCode);
  process.exit(exitCode);
}
