#!/usr/bin/env node
// OR-014: the Agent events of every workspace are one subscription of the
// window socket, against a real loomd + Chromium. A recording TCP proxy sits
// between the page and loomd and reads what loomd receives: every WebSocket
// upgrade and every subscribe frame on /api/events.
//
//   1. with three workspaces, each with an Agent, loomd sees one /api/events
//      upgrade, no /api/agents/events upgrade and exactly one "agents"
//      subscription (without ws); every workspace's Agent reaches the page;
//   2. the proxy cuts every connection and refuses new ones; meanwhile each
//      of the three Agents asks a question. When the network is back the page
//      subscribes "agents" once more, hears one 'transport-reconnect', reads
//      the workspace list once, and every workspace row shows 「1 等你回答」;
//   3. the status bar is back at 「已连接」.
//
//   node web/dev/e2e-agent-events.mjs [--loomd <prebuilt loomd>] [--measure] [--keep]
//
// Asserts counts, never wall-clock time. It prints the counts before
// asserting, so a run against an older loomd (--loomd) gives the "before"
// numbers of the report.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const KEEP = argv.includes('--keep');
const DIR = path.dirname(fileURLToPath(import.meta.url));

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-agent-events-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const CTL = path.join(base, 'fake-ctl');
for (const d of [HOME, BIN, CTL, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.isAbsolute(d) ? d : path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
  FAKE_CTL: CTL,
});
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
// fake-agent.mjs reports hooks to the loomd under test by absolute path (FAKE_LOOMD), never via PATH.
fs.writeFileSync(path.join(BIN, 'fakeask'), `#!/bin/sh\nFAKE_NAME=fakeask FAKE_LOOMD=${JSON.stringify(loomd)} exec node ${JSON.stringify(path.join(DIR, 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'FakeAsk', engine: 'claude', command: 'fakeask' }],
}), { mode: 0o600 });
const git = (cwd, ...args) => spawnSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.com', ...args], { cwd, env, encoding: 'utf8' });
const projects = ['a', 'b', 'c'].map((n) => path.join(HOME, 'proj-' + n));
for (const p of projects) {
  fs.mkdirSync(p, { recursive: true });
  git(p, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(p, 'README.md'), '# ' + path.basename(p) + '\n');
  git(p, 'add', '.');
  git(p, 'commit', '-q', '-m', 'init');
}

// What loomd receives through the proxy: upgrades by path, and the page's
// subscribe frames on /api/events (client frames are masked; unmask them).
const seen = { upgrades: [], subscribes: [] };
const live = new Set();
let refusing = false;
function wsFrames(buf, onText) {
  let off = 0;
  for (;;) {
    if (buf.length - off < 2) break;
    const b0 = buf[off], b1 = buf[off + 1];
    let len = b1 & 0x7f, p = off + 2;
    if (len === 126) { if (buf.length - p < 2) break; len = buf.readUInt16BE(p); p += 2; }
    else if (len === 127) { if (buf.length - p < 8) break; len = Number(buf.readBigUInt64BE(p)); p += 8; }
    const masked = (b1 & 0x80) !== 0;
    if (buf.length - p < (masked ? 4 : 0) + len) break;
    const key = masked ? buf.subarray(p, p + 4) : null;
    if (masked) p += 4;
    const data = Buffer.from(buf.subarray(p, p + len));
    if (key) for (let i = 0; i < data.length; i++) data[i] ^= key[i & 3];
    if ((b0 & 0x0f) === 1) onText(data.toString('utf8'));
    off = p + len;
  }
  return buf.subarray(off);
}
function proxy(target) {
  return net.createServer((client) => {
    if (refusing) { client.destroy(); return; }
    const up = net.connect(target, '127.0.0.1');
    live.add(client); live.add(up);
    const drop = () => { client.destroy(); up.destroy(); live.delete(client); live.delete(up); };
    client.on('error', drop); up.on('error', drop); client.on('close', drop); up.on('close', drop);
    let head = Buffer.alloc(0), ws = null, rest = Buffer.alloc(0);
    client.on('data', (chunk) => {
      up.write(chunk);
      if (ws === false) return;
      if (ws) { rest = wsFrames(Buffer.concat([rest, chunk]), (text) => { try { const m = JSON.parse(text); if (m.type === 'subscribe') seen.subscribes.push({ src: m.src, ws: m.ws ?? null, t: Date.now() }); } catch { /* not JSON */ } }); return; }
      head = Buffer.concat([head, chunk]);
      const end = head.indexOf('\r\n\r\n');
      if (end < 0) return;
      const text = head.subarray(0, end).toString('latin1');
      const [, url] = text.match(/^GET (\S+) HTTP/) || [];
      if (url && /\r\nupgrade: websocket/i.test(text)) {
        const p = url.split('?')[0];
        seen.upgrades.push({ path: p, t: Date.now() });
        ws = p === '/api/events';
        if (ws) rest = wsFrames(head.subarray(end + 4), () => {});
        else ws = false;
      } else ws = false; // a plain HTTP connection: nothing to read here
    });
    up.on('data', (chunk) => client.write(chunk));
  });
}
const cut = () => { refusing = true; for (const s of [...live]) s.destroy(); live.clear(); };

let chrome = null;
let failed = null;
let server = null;
// --measure: report a failed assertion and go on (the "before" numbers of an older loomd)
const MEASURE = argv.includes('--measure');
let missed = 0;
const ok = (cond, msg) => {
  if (cond) { console.log('  ✓', msg); return; }
  if (!MEASURE) throw new Error('断言失败：' + msg);
  missed++; console.log('  ✗', msg);
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const upgrades = (p) => seen.upgrades.filter((u) => u.path === p).length;
const agentSubs = () => seen.subscribes.filter((s) => s.src === 'agents');

try {
  const port = await freePort();
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const DIRECT = `http://127.0.0.1:${port}`;
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(DIRECT + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const request = (p, body, method) => api(method || (body === undefined ? 'GET' : 'POST'), p, body);
  const ws = [];
  for (const [i, p] of projects.entries()) ws.push(await createProjectFixture(request, 'agents-' + 'abc'[i], [p]));
  const agents = [];
  for (const [i, w] of ws.entries()) {
    const t = await api('POST', '/api/agents', { ws: w.id, cwd: projects[i], profile: 'FakeAsk', cols: 100, rows: 30 });
    agents.push({ ws: w.id, term: t.id, run: t.agent.run });
  }
  const waitFor = async (fn, msg, timeout = 20000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(100); }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  server = proxy(port);
  await new Promise((res) => server.listen(0, '127.0.0.1', res));
  const BASE = `http://127.0.0.1:${server.address().port}`;

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  // Page-side counts: workspace list reads and every WebSocket it builds.
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws[0].id))});
      window.__reads = 0; window.__wsBuilt = [];
      const f = window.fetch.bind(window);
      window.fetch = (u, o) => { const s = String(u && u.url || u); if (/\\/api\\/workspaces(\\?|$)/.test(s) && (!o || !o.method || o.method === 'GET')) window.__reads++; return f(u, o); };
      const Orig = window.WebSocket;
      window.WebSocket = new Proxy(Orig, { construct(T, a) { window.__wsBuilt.push(String(a[0]).replace(/^wss?:\\/\\/[^/]+/, '').split('?')[0]); return new T(...a); } });`,
  });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  const until = (js, msg, timeout) => waitFor(() => ev(js), msg, timeout);
  const badges = () => ev(`(${JSON.stringify(ws.map((w) => w.id))}).map((id) => document.querySelector('.t-row.ws-row[data-ws="' + id + '"] .needs-you')?.textContent || '')`);

  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`(${JSON.stringify(agents)}).every((a) => (__loom.app.agentsByWs.get(a.ws) || []).some((x) => x.run === a.run))`, '三个工作区的 Agent 都到了页面');
  await sleep(1500); // anything late (a second socket, a duplicate subscribe) would show up by now

  console.log('1. 冷启动：三个工作区，一条 Agent 事件流');
  const coldWS = seen.upgrades.map((u) => u.path);
  console.log(`  冷启动 Argo 收到的 WebSocket 升级：${coldWS.length} 条 ${JSON.stringify(coldWS)}`);
  console.log(`  页面新建的 WebSocket：${JSON.stringify(await ev('window.__wsBuilt'))}`);
  console.log(`  Argo 收到的 agents 订阅：${JSON.stringify(agentSubs())}`);
  ok(upgrades('/api/agents/events') === 0, 'Argo 没有收到任何 /api/agents/events 升级');
  ok(upgrades('/api/events') === 1, 'Argo 只收到 1 条 /api/events 升级');
  ok(agentSubs().length === 1 && !agentSubs()[0].ws, 'Argo 只看到 1 个 agents 订阅，且不带 ws');

  console.log('2. 断开期间三个 Agent 都提问；恢复后只重读一次、所有徽标更新');
  ok((await badges()).every((b) => !b), '断开前三个工作区都没有「等你回答」');
  await ev(`window.__reconnects = 0; __loom.bus.on('transport-reconnect', () => window.__reconnects++); true`);
  const readsBefore = await ev('window.__reads');
  const subsBefore = agentSubs().length;
  cut();
  for (const a of agents) await api('POST', `/api/terminals/${a.term}/input`, { data: `选哪个 [fake {"ask":{"text":"选哪个？","options":["A","B"]}}]\r` });
  await waitFor(async () => {
    for (const a of agents) { const cards = await api('GET', `/api/agents?ws=${a.ws}`); if (!cards.some((c) => c.run === a.run && c.ask)) return false; }
    return true;
  }, 'Argo 上三个 Agent 都在等回答');
  await until(`!document.querySelector('#statusbar')?.innerText.includes('已连接')`, '状态栏离开「已连接」');
  await sleep(300);
  refusing = false;
  await until(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '网络恢复后状态栏回到「已连接」', 30000);
  await waitFor(async () => (await badges()).every((b) => b.includes('1 等你回答')), '三个工作区的徽标都显示「1 等你回答」', 20000);
  await sleep(3000); // a late second reconnect or re-read would land here
  const reads = (await ev('window.__reads')) - readsBefore;
  const reconnects = await ev('window.__reconnects');
  const newSubs = agentSubs().length - subsBefore;
  console.log(`  恢复后：readWorkspaces ${reads} 次，transport-reconnect ${reconnects} 次，新的 agents 订阅 ${newSubs} 个，徽标 ${JSON.stringify(await badges())}`);
  console.log(`  全程 Argo 收到的 WebSocket 升级：${JSON.stringify(seen.upgrades.map((u) => u.path))}`);
  ok(reconnects === 1, '一次断线只发一次 transport-reconnect');
  ok(reads === 1, '断开恢复后 readWorkspaces 只执行一次');
  ok(newSubs === 1, '恢复后 agents 只重新订阅一次');
  ok(upgrades('/api/agents/events') === 0, '全程没有 /api/agents/events 升级');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  fs.writeFileSync(path.join(CTL, '_die'), '');
  if (chrome) await chrome.close?.();
  server?.close();
  for (const s of live) s.destroy();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed || missed) process.exit(1);
console.log('E2E（Agent 事件一条连接，真实 Argo）通过');
