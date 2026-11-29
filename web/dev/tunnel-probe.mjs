#!/usr/bin/env node
// What a click costs when the page reaches loomd through the Mac's gateway
// tunnel. Every earlier probe dialed loomd's loopback port directly, so none of
// them saw the tunnel's cost: one TCP + TLS 1.3 + header handshake (three round
// trips) per local connection, and one such stream per WebSocket.
//
// The probe starts a real loomd (remote mode, so it has a gateway) on private
// ports, pairs a simulated Mac (tools/macsim: the Mac's Tunnel protocol in Go)
// and puts a network model with a chosen RTT between the two, then loads the page
// in Chromium or WebKit through the simulated Mac's local port. It measures:
//   cold     navigation -> ready -> first agent row, WebSocket open timeline, streams opened
//   switch   click on an agent row in the other workspace -> focus lands (the U134 path)
//   recover  every connection reset at once -> all sockets back open
// Run it inside sandbox.sh (a seeded copy of the live data; HOME/XDG stay private):
//
//   /tmp/argo-feedback-20261101/sandbox.sh DIR --seed-live -- env \
//     BIN=/path/to/loomd MACSIM=/path/to/macsim OUT=DIR/out BROWSER=chromium|webkit \
//     RTT=0,100,250 node web/dev/tunnel-probe.mjs
//
// Env: BIN MACSIM OUT BROWSER(chromium) RTT(list of ms; "direct" is always measured first)
//      JITTER_PCT(20, jitter as % of RTT) POOL(0) POOLPAR(4) TFO(0|1) AGENTS(4 per workspace) COLD(3) SWITCH(8)
//      RECOVER(3) RECONNECT(0) RELAUNCH(0: navigations to the page URL again in the same context) NATIVE(1: tell the page "unknown"/"live" like the Mac shell) LABEL PLAYWRIGHT_CORE CHROMIUM LOOMD_PORT(3432) GATEWAY_PORT(6791)
import { createRequire } from 'module';
import { spawn, spawnSync } from 'child_process';
import fs from 'fs';
import path from 'path';
import { fileURLToPath } from 'url';
import { fakeCLI } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const require = createRequire(import.meta.url);
const DIR = path.dirname(fileURLToPath(import.meta.url));
const pw = require(process.env.PLAYWRIGHT_CORE || '/tmp/loom-integ-tc/pw/node_modules/playwright-core');
const env = (k, d) => (process.env[k] === undefined || process.env[k] === '' ? d : process.env[k]);
const BIN = env('BIN'), MACSIM = env('MACSIM'), OUT = env('OUT');
const BROWSER = env('BROWSER', 'chromium');
const RTTS = env('RTT', '0,100,250').split(',').map(Number);
const JITTER_PCT = +env('JITTER_PCT', 20);
const POOL = +env('POOL', 0), AGENTS = +env('AGENTS', 4), COLD = +env('COLD', 3), SWITCH = +env('SWITCH', 8), RECOVER = +env('RECOVER', 3), RECONNECT = +env('RECONNECT', 0), RELAUNCH = +env('RELAUNCH', 0), POOLPAR = +env('POOLPAR', 0), TFO = env('TFO', '0') === '1', NATIVE = env('NATIVE', '1') !== '0';
const PORT = +env('LOOMD_PORT', 3432), GWPORT = +env('GATEWAY_PORT', 6791);
const LABEL = env('LABEL', `${BROWSER}-pool${POOL}`);
if (!BIN || !MACSIM || !OUT) { console.error('BIN, MACSIM and OUT are required'); process.exit(2); }
fs.mkdirSync(OUT, { recursive: true });

const HOME = process.env.HOME;
const stateDir = `${HOME}/.local/state/loom`, configDir = `${HOME}/.config/loom`;
const T0 = Date.now();
const say = (m) => console.log(`[${((Date.now() - T0) / 1000).toFixed(1)}s] ${m}`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const q = (a, p) => { if (!a.length) return null; const s = [...a].sort((x, y) => x - y); return s[Math.min(s.length - 1, Math.floor(p * s.length))]; };
const r1 = (x) => (x == null ? null : Math.round(x * 10) / 10);
const macStats = async (mac) => {
  const st = await (await fetch(mac.ctl + '/stats')).json();
  const t = st.tunnel;
  t.opens ||= []; t.serves ||= []; t.events ||= [];
  return st;
};
// What the Mac's side did in a window: streams opened, how many failed, how long a local connection waited for its stream.
const digest = (st) => {
  const t = st.tunnel, http = t.opens.filter((o) => o.op === 'http');
  const waits = t.serves.map((v) => v.waitMs);
  return { opened: t.opens.length, http: http.length, failed: t.opens.filter((o) => o.err).length, peakOpening: t.peakOpening,
    served: t.serves.length, pooled: t.serves.filter((v) => v.pooled).length, waitMs: stats(waits), waitSumMs: r1(waits.reduce((a, b) => a + b, 0)),
    poolHits: t.poolHits, poolMisses: t.poolMisses, poolDiscarded: t.poolDiscarded, controlUps: t.controlUps, events: t.events.length };
};
const stats = (a) => ({ n: a.length, p50: r1(q(a, 0.5)), p95: r1(q(a, 0.95)), max: r1(a.length ? Math.max(...a) : null) });

// ------------------------------------------------------------------ loomd
// The seed carries the live serve's runtime records; in this PID namespace those
// pids are invisible, so drop the records (never the data) and point the
// gateway at a private port.
for (const f of ['loomd.pid', 'loomd.exec', 'control.sock', 'supervise/supervisor.pid', 'supervise/supervisor.start', 'supervise/supervisor.exec', 'supervise/events.jsonl']) {
  try { fs.rmSync(`${stateDir}/${f}`, { force: true }); } catch { /* absent */ }
}
fs.mkdirSync(configDir, { recursive: true });
const cfgPath = `${configDir}/config.json`;
const cfg = fs.existsSync(cfgPath) ? JSON.parse(fs.readFileSync(cfgPath, 'utf8')) : {};
cfg.gateway = { ...(cfg.gateway || {}), listen: `127.0.0.1:${GWPORT}` };
cfg.profiles = [...(cfg.profiles || []).filter((p) => p.name !== 'FakeClaude'), { name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }];
fs.writeFileSync(cfgPath, JSON.stringify(cfg), { mode: 0o600 });
const bindir = `${OUT}/bin`;
fs.mkdirSync(bindir, { recursive: true });
fs.writeFileSync(`${bindir}/fakeclaude`, fakeCLI(fs.realpathSync(BIN), `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read l
`), { mode: 0o755 });
try { fs.rmSync(`${bindir}/argo`, { force: true }); } catch { /* absent */ }
fs.symlinkSync(fs.realpathSync(BIN), `${bindir}/argo`);
const childEnv = { ...process.env, PATH: safePath(bindir), LOOM_CLI_PATH: bindir };
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']) delete childEnv[k];
const tokenFile = `${stateDir}/token`;
const serveLog = fs.openSync(`${OUT}/serve.log`, 'a');
const serve = spawn(BIN, ['serve', '--port', String(PORT), '--token-file', tokenFile], { stdio: ['ignore', serveLog, serveLog], env: childEnv });
const children = [serve];
let browser;
const cleanup = async () => {
  try { await browser?.close(); } catch { /* gone */ }
  for (const c of children) { try { c.kill('SIGTERM'); } catch { /* gone */ } }
};
process.on('SIGTERM', async () => { await cleanup(); process.exit(143); });
const token = () => fs.readFileSync(tokenFile, 'utf8').trim();
const direct = `http://127.0.0.1:${PORT}`;
const api = async (route, body, method) => {
  const r = await fetch(direct + route, { method: method || (body ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token()}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
  const t = await r.text();
  try { return JSON.parse(t); } catch { return t; }
};
for (let i = 0; i < 120; i++) { try { if ((await fetch(direct + '/api/health', { headers: { Authorization: `Bearer ${token()}` } })).ok) break; } catch { /* starting */ } await sleep(500); }
say('argo up');

// ------------------------------------------------------------------ fixture
// Two projects with AGENTS fake agents each: a page with the sidebar, one
// workspace's terminals attached and the other one a click away.
const projects = [];
for (const name of ['tp-a', 'tp-b']) {
  const dir = `${OUT}/${name}`;
  fs.mkdirSync(dir, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: dir });
  const ws = await createProjectFixture((p, body, method) => api(p, body, method), name, [dir]);
  const agents = [];
  for (let i = 0; i < AGENTS; i++) {
    const t = await api('/api/agents', { ws: ws.id, cwd: dir, profile: 'FakeClaude', context: `root:${dir}`, cols: 120, rows: 30 });
    if (!t?.id) { console.error('agent create failed', JSON.stringify(t)); await cleanup(); process.exit(1); }
    agents.push(t.id);
  }
  projects.push({ name, dir, ws: ws.id, agents });
}
say(`fixture: ${projects.map((p) => `${p.name}:${p.agents.length}`).join(' ')}`);

// ------------------------------------------------------------------ simulated Mac
async function startMac(rtt) {
  const pairing = spawnSync(BIN, ['pair', '--no-qr', '--host', '127.0.0.1'], { env: childEnv, encoding: 'utf8', timeout: 30000 });
  const code = (pairing.stdout + pairing.stderr).match(/(?:argo1|loom1):\S+/)?.[0];
  if (!code) throw new Error('no pairing code: ' + pairing.stdout + pairing.stderr);
  const args = ['--code', code, '--rtt', `${rtt}ms`, '--jitter', `${Math.round(rtt * JITTER_PCT / 100)}ms`, '--pool', String(POOL), '--pool-parallel', String(POOLPAR), ...(TFO ? ['--tfo'] : [])];
  const log = fs.openSync(`${OUT}/macsim-${rtt}.log`, 'a');
  const p = spawn(MACSIM, args, { stdio: ['ignore', 'pipe', log], env: childEnv });
  children.push(p);
  const line = await new Promise((resolve, reject) => {
    let buf = '';
    p.stdout.on('data', (d) => { buf += d; const m = buf.match(/macsim tunnel=(\S+) ctl=(\S+)/); if (m) resolve(m); });
    p.on('exit', (c) => reject(new Error('macsim exited ' + c)));
    setTimeout(() => reject(new Error('macsim did not start')), 30000);
  });
  const ctl = `http://${line[2]}`;
  const info = await (await fetch(ctl + '/info')).json();
  return { tunnel: `http://${info.tunnel}`, token: info.token, ctl, stop: () => { p.kill('SIGTERM'); } };
}

// ------------------------------------------------------------------ page
const INSTRUMENT = `(() => {
  const T = window.__tp = { ws: [], http: [], ready: null, row: null, focus: [] };
  const wall = () => performance.timeOrigin + performance.now();
  T.wall = wall;
  const Orig = window.WebSocket;
  function WS(url, protocols) {
    const rec = { path: String(url).replace(/^wss?:\\/\\/[^/]+/, '').replace(/([?&])(t|token)=[^&]*/, '$1').slice(0, 90), create: wall(), open: null, close: null };
    T.ws.push(rec);
    const ws = protocols === undefined ? new Orig(url) : new Orig(url, protocols);
    ws.addEventListener('open', () => { rec.open = wall(); });
    ws.addEventListener('close', (e) => { rec.close = wall(); rec.code = e.code; });
    return ws;
  }
  WS.prototype = Orig.prototype;
  for (const k of ['CONNECTING', 'OPEN', 'CLOSING', 'CLOSED']) WS[k] = Orig[k];
  window.WebSocket = WS;
  const of = window.fetch;
  window.fetch = function (input, init) {
    const rec = { url: String(typeof input === 'string' ? input : (input && input.url) || '').replace(/^https?:\\/\\/[^/]+/, '').slice(0, 90), start: wall(), end: null, status: null };
    T.http.push(rec);
    return of.apply(this, arguments).then((r) => { rec.end = wall(); rec.status = r.status; return r; }, (e) => { rec.end = wall(); rec.status = 'err'; throw e; });
  };
  document.addEventListener('focusin', (e) => { T.focus.push({ t: wall(), pane: e.target.closest?.('[data-pane]')?.dataset.pane || null }); }, true);
  new MutationObserver(() => {
    if (T.ready == null && document.documentElement.dataset.ready === '1') T.ready = wall();
    if (T.row == null && document.querySelector('.agent-row')) T.row = wall();
  }).observe(document, { subtree: true, childList: true, attributes: true });
})();`;

async function launch() {
  if (BROWSER === 'webkit') return pw.webkit.launch();
  return pw.chromium.launch({ executablePath: process.env.CHROMIUM || `${HOME}/.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell`, args: ['--no-sandbox', '--no-proxy-server'] });
}
const within = (p, ms) => Promise.race([p, sleep(ms).then(() => 'timeout')]);

async function newPage(url) {
  const ctx = await browser.newContext({ viewport: { width: 1600, height: 1000 } });
  const page = await ctx.newPage();
  await page.addInitScript(INSTRUMENT);
  await page.addInitScript(`localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(projects[0].ws))});`);
  return { ctx, page, url };
}
const get = (page, fn, arg) => page.evaluate(fn, arg);

// Waits until `fn` is true in the page, polling cheaply.
async function until(page, fn, timeout, arg) {
  const end = Date.now() + timeout;
  while (Date.now() < end) {
    const v = await within(page.evaluate(fn, arg), 5000);
    if (v && v !== 'timeout') return v;
    await sleep(25);
  }
  return null;
}

async function settled(page, timeout = 60000) {
  const end = Date.now() + timeout;
  let stable = 0, seen = -1;
  while (Date.now() < end) {
    const [created, open] = await within(page.evaluate(() => [window.__tp.ws.length, window.__tp.ws.filter((w) => w.open != null || w.close != null).length]), 5000).then((v) => (v === 'timeout' ? [0, -1] : v));
    if (created === open && created === seen) { if (++stable >= 6) return true; } else stable = 0;
    seen = created;
    await sleep(250);
  }
  return false;
}

async function cold(base, tokenValue, mac) {
  const { ctx, page } = await newPage();
  if (mac) await fetch(mac.ctl + '/reset');
  const t0 = Date.now();
  await page.goto(`${base}/?t=${encodeURIComponent(tokenValue)}`, { waitUntil: 'commit', timeout: 120000 });
  const ready = await until(page, () => window.__tp.ready != null && window.__tp.row != null, 120000);
  const res = { ok: !!ready };
  if (ready) {
    // Ready is not the end: sockets keep opening one at a time behind it. Wait until every
    // created socket is open and nothing new was created for 1.5 s, then read the timeline.
    await settled(page);
    const t = await get(page, () => JSON.parse(JSON.stringify(window.__tp)));
    const origin = t0;
    const opens = t.ws.filter((w) => w.open != null);
    res.readyMs = r1(t.ready - origin);
    res.rowMs = r1(t.row - origin);
    res.ws = { created: t.ws.length, opened: opens.length, failedOrClosed: t.ws.filter((w) => w.open == null).length, allOpenMs: r1(Math.max(0, ...opens.map((w) => w.open - origin))), lastOpenMs: r1(Math.max(0, ...opens.map((w) => w.open - origin))), connectMs: stats(opens.map((w) => w.open - w.create)) };
    // Serial wait: how long sockets sat in CONNECTING behind another one.
    const spans = opens.map((w) => [w.create - origin, w.open - origin]).sort((a, b) => a[0] - b[0]);
    res.ws.maxConcurrentConnecting = Math.max(0, ...spans.map(([s], i) => spans.filter(([a, b]) => a <= s && b > s).length));
    res.http = { n: t.http.length, failed: t.http.filter((h) => h.status === 'err' || (typeof h.status === 'number' && h.status >= 500)).length, ms: stats(t.http.filter((h) => h.end).map((h) => h.end - h.start)) };
    const rs = await get(page, () => performance.getEntriesByType('resource').map((e) => ({ t: e.initiatorType, d: e.duration, s: e.responseEnd, b: e.transferSize || e.encodedBodySize || 0 })));
    const endOf = (types) => r1(Math.max(0, ...rs.filter((e) => types.includes(e.t)).map((e) => e.s)));
    res.resources = { n: rs.length, kb: Math.round(rs.reduce((a, e) => a + e.b, 0) / 1024), lastEndMs: r1(Math.max(0, ...rs.map((e) => e.s))), staticEndMs: endOf(['script', 'link', 'css', 'img']), fetchEndMs: endOf(['fetch']), byType: rs.reduce((m, e) => ((m[e.t] = (m[e.t] || 0) + 1), m), {}) };
    res.wsTimeline = t.ws.map((w) => ({ path: w.path, createMs: r1(w.create - origin), openMs: w.open == null ? null : r1(w.open - origin) }));
  }
  if (mac) { const st = await macStats(mac); res.mac = digest(st); res.macRaw = st; }
  return { res, ctx, page };
}

// The page again with the HTTP cache the first load filled. `url` set: a navigation to the page URL
// (what opening the Mac app again does, with the persistent WKWebView cache); unset: a reload (F5).
async function reload(page, mac, url) {
  if (mac) await fetch(mac.ctl + '/reset');
  const t0 = Date.now();
  if (url) await page.goto(url, { waitUntil: 'commit', timeout: 120000 });
  else await page.reload({ waitUntil: 'commit', timeout: 120000 });
  const ready = await until(page, () => window.__tp.ready != null && window.__tp.row != null, 120000);
  if (!ready) return { ok: false };
  await settled(page);
  const t = await get(page, () => JSON.parse(JSON.stringify(window.__tp)));
  const opens = t.ws.filter((w) => w.open != null);
  const res = { ok: true, readyMs: r1(t.ready - t0), rowMs: r1(t.row - t0), ws: { created: t.ws.length, opened: opens.length, allOpenMs: r1(Math.max(0, ...opens.map((w) => w.open - t0))) } };
  if (mac) res.mac = digest(await macStats(mac));
  return res;
}

async function clickRow(page, id) {
  const box = await get(page, (sel) => { const e = document.querySelector(sel); if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.x + Math.min(60, b.width / 2), y: b.y + b.height / 2 }; }, `.agent-row[data-id="agent:${id}"]`).catch(() => null);
  if (!box) return null;
  await page.mouse.move(box.x, box.y);
  await page.mouse.down();
  await sleep(100);
  const t0 = Date.now();
  await page.mouse.up();
  return t0;
}

async function switches(page, mac, n) {
  const out = [], streams = [], waits = [];
  const [A, B] = projects;
  // Park on A's first agent, then alternate to B and back; each landing is one sample.
  for (let i = 0; i < n; i++) {
    const target = i % 2 === 0 ? B.agents[0] : A.agents[0];
    if (mac) await fetch(mac.ctl + '/reset');
    const t0 = await clickRow(page, target);
    if (t0 == null) { out.push(null); continue; }
    const hit = await until(page, ([pane, t]) => window.__tp.focus.find((f) => f.t >= t && f.pane === pane)?.t ?? null, 20000, ['terminal:' + target, t0]);
    out.push(hit == null ? null : Math.round(hit - t0));
    await sleep(1500);
    if (mac) { const d = digest(await macStats(mac)); streams.push(d.http); waits.push(d.waitSumMs); }
  }
  return { ms: out, landed: stats(out.filter((x) => x != null)), failed: out.filter((x) => x == null).length, streamsPerSwitch: streams, serialWaitMsPerSwitch: waits };
}

async function recover(page, mac, n) {
  const out = [];
  for (let i = 0; i < n; i++) {
    const before = await get(page, () => window.__tp.ws.filter((w) => w.open != null && w.close == null).length);
    if (mac) await fetch(mac.ctl + '/reset');
    const killAt = Date.now();
    const k = await (await fetch(mac.ctl + '/kill')).json();
    // Back when as many sockets are open again as before, all opened after the reset.
    const back = await until(page, ([n0, t]) => {
      const live = window.__tp.ws.filter((w) => w.open != null && w.close == null);
      return live.length >= n0 && live.every((w) => w.open >= t) ? Math.max(...live.map((w) => w.open)) : null;
    }, 90000, [before, killAt]);
    const st = await macStats(mac);
    out.push({ before, killed: k.killed, recoverMs: back == null ? null : Math.round(back - killAt), mac: digest(st), events: st.tunnel.events });
    // The Mac and the page each stop after three consecutive failures unless the
    // link stayed up 30 s; wait that out so every sample starts with a full budget.
    if (i < n - 1) await sleep(33000);
  }
  return out;
}

// A Mac reconnect with the page still open: the control stream drops (the shell tells the
// page "unknown", which pauses its sockets), HostSession starts a new tunnel on the same port,
// and at the new control stream's hello the shell tells the page "live" (every paused socket
// retries at once) while HostSession fetches the token and polls /api/health for up to 20 s.
const native = (page, state) => page.evaluate((st) => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'connection', state: st } })), state);
async function reconnect(page, mac, n) {
  const out = [];
  for (let i = 0; i < n; i++) {
    const before = await get(page, () => window.__tp.ws.filter((w) => w.open != null && w.close == null).length);
    await fetch(mac.ctl + '/reset');
    const t0 = Date.now();
    await fetch(mac.ctl + '/restart');
    if (NATIVE) await native(page, 'unknown');
    await fetch(mac.ctl + '/hello');
    const helloMs = Date.now() - t0;
    if (NATIVE) await native(page, 'live');
    const h = await (await fetch(mac.ctl + '/health?total=20&each=3')).json();
    const healthMs = Date.now() - t0;
    const back = await until(page, ([n0, t]) => {
      const live = window.__tp.ws.filter((w) => w.open != null && w.close == null);
      return live.length >= n0 && live.every((w) => w.open >= t) ? Math.max(...live.map((w) => w.open)) : null;
    }, 90000, [before, t0]);
    const st = await macStats(mac);
    out.push({ before, helloMs, healthOk: h.ok, healthMs, probes: h.attempts.map((a) => (a.err ? `fail ${Math.round(a.ms)}ms: ${a.err.slice(0, 50)}` : `ok ${Math.round(a.ms)}ms`)),
      pageBackMs: back == null ? null : Math.round(back - t0), mac: digest(st), failures: st.tunnel.opens.filter((o) => o.err).map((o) => `${o.op}@${Math.round(o.atMs)}: ${o.err.slice(0, 60)}`).slice(0, 12) });
    if (i < n - 1) await sleep(33000);
  }
  return out;
}

browser = await launch();
say('browser ' + BROWSER);
const results = { label: LABEL, browser: BROWSER, pool: POOL, agents: AGENTS, conditions: [] };
for (const rtt of ['direct', ...RTTS]) {
  say(`== ${rtt === 'direct' ? 'direct (no tunnel)' : `RTT ${rtt} ms`}`);
  const mac = rtt === 'direct' ? null : await startMac(rtt);
  const base = mac ? mac.tunnel : direct;
  const tok = mac ? mac.token : token();
  const cond = { rtt, cold: [], switch: null, recover: null };
  let last = null;
  for (let i = 0; i < COLD; i++) {
    const c = await cold(base, tok, mac);
    cond.cold.push(c.res);
    say(`cold #${i + 1}: ready ${c.res.readyMs} ms, first row ${c.res.rowMs} ms, ws ${c.res.ws?.opened}/${c.res.ws?.created}, last ws ${c.res.ws?.lastOpenMs} ms` + `, all ws ${c.res.ws?.allOpenMs} ms` + (mac ? `, streams ${c.res.mac.opened} (http ${c.res.mac.http}, failed ${c.res.mac.failed}, peak ${c.res.mac.peakOpening}), pool ${c.res.mac.poolHits}/${c.res.mac.poolHits + c.res.mac.poolMisses}, serial wait ${c.res.mac.waitSumMs} ms` : ''));
    if (i < COLD - 1) await c.ctx.close(); else last = c;
  }
  if (last && cond.cold[COLD - 1].ok) {
    cond.reload = [];
    for (let i = 0; i < 2; i++) { cond.reload.push(await reload(last.page, mac)); say(`reload (warm cache) #${i + 1}: ready ${cond.reload[i].readyMs} ms, first row ${cond.reload[i].rowMs} ms, all ws ${cond.reload[i].ws?.allOpenMs} ms` + (mac ? `, streams ${cond.reload[i].mac.opened}, pool ${cond.reload[i].mac.poolHits}/${cond.reload[i].mac.poolHits + cond.reload[i].mac.poolMisses}, serial wait ${cond.reload[i].mac.waitSumMs} ms` : '')); }
    if (RELAUNCH) {
      cond.relaunch = [];
      for (let i = 0; i < RELAUNCH; i++) { cond.relaunch.push(await reload(last.page, mac, `${base}/?t=${encodeURIComponent(tok)}`)); say(`relaunch (navigate, warm cache) #${i + 1}: ready ${cond.relaunch[i].readyMs} ms, first row ${cond.relaunch[i].rowMs} ms, all ws ${cond.relaunch[i].ws?.allOpenMs} ms` + (mac ? `, streams ${cond.relaunch[i].mac.opened}` : '')); }
    }
    cond.switch = await switches(last.page, mac, SWITCH);
    say(`switch: p50 ${cond.switch.landed.p50} ms, p95 ${cond.switch.landed.p95} ms, max ${cond.switch.landed.max} ms, missed ${cond.switch.failed}, http streams per switch ${JSON.stringify(cond.switch.streamsPerSwitch)}`);
    if (mac && RECONNECT) {
      cond.reconnect = await reconnect(last.page, mac, RECONNECT);
      for (const r of cond.reconnect) say(`reconnect: hello ${r.helloMs} ms, health ${r.healthOk ? 'ok' : 'FAILED'} after ${r.healthMs} ms (${r.probes.length} probes: ${r.probes.join('; ')}), page back ${r.pageBackMs} ms, streams ${r.mac.opened} failed ${r.mac.failed}`);
      await sleep(33000);
    }
    if (mac && RECOVER) {
      cond.recover = await recover(last.page, mac, RECOVER);
      say(`recover: ${cond.recover.map((r) => r.recoverMs).join(', ')} ms`);
    }
  }
  if (last) await last.ctx.close();
  mac?.stop();
  results.conditions.push(cond);
  fs.writeFileSync(`${OUT}/tunnel-${LABEL}.json`, JSON.stringify(results, null, 1));
  await sleep(500);
}
fs.writeFileSync(`${OUT}/tunnel-${LABEL}.json`, JSON.stringify(results, null, 1));
await cleanup();
say('done -> ' + `${OUT}/tunnel-${LABEL}.json`);
process.exit(0);
