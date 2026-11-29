#!/usr/bin/env node
// The window's one event socket (/api/events) against a real loomd + Chromium:
//
//   1. a page holds exactly one event socket, and none of the five per-workspace
//      sockets (watch, bridge, ui, browser, background) the page used to rebuild
//      on every switch;
//   2. switching workspaces back and forth builds no new event socket; each
//      switch is subscribe frames for the target workspace, and every feed it
//      subscribes starts with its snapshot for that workspace;
//   3. a workspace that changed while it was not shown is fresh when it is back
//      (git status changed on disk while away; loomd's view of which workspace
//      the window shows follows the page);
//   4. after the connection is lost and the network comes back, the page opens
//      one new event socket, subscribes every feed again for the current
//      workspace and every feed gets its snapshot again.
//
//   node web/dev/e2e-window-events.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
//
// Asserts counts and order, never wall-clock time: durations differ under load.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { socketFaultProxy } from './perf/socket-fault.mjs';
import { RawWebSocket } from './raw-ws.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/loom-window-events');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-window-events-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.isAbsolute(d) ? d : path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
});
let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
let BASE = `http://127.0.0.1:${port}`, faultProxy;

fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
const git = (cwd, ...args) => spawnSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.com', ...args], { cwd, env, encoding: 'utf8' });
const projA = path.join(HOME, 'proj-a');
const projB = path.join(HOME, 'proj-b');
for (const p of [projA, projB]) {
  fs.mkdirSync(p, { recursive: true });
  git(p, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(p, 'README.md'), '# ' + path.basename(p) + '\n');
  git(p, 'add', '.');
  git(p, 'commit', '-q', '-m', 'init');
}

let chrome = null;
let host = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const OLD = /\/api\/(watch|bridge|ui\/events|browser\/events|agents\/background\/events)(\?|$)/;

try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  faultProxy = await socketFaultProxy(port); BASE = faultProxy.url;
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const request = (p, body, method) => api(method || (body === undefined ? 'GET' : 'POST'), p, body);
  const wsA = await createProjectFixture(request, 'events-a', [projA]);
  const wsB = await createProjectFixture(request, 'events-b', [projB]);
  // which workspaces loomd believes have a page (loomd ui status)
  const uiPages = () => { const o = run('ui', 'status', '--json'); try { return JSON.parse(o.stdout).pages.map((p) => p.ws).sort(); } catch { return null; } };

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Network.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  // Count every WebSocket the page builds; for the event socket record what the
  // page sends and what loomd sends, with page time stamps.
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsA.id))});
      const originalFetch = window.fetch.bind(window);
      window.fetch = (input, init) => {
        const request = new Request(input, init), url = new URL(request.url);
        if (url.origin !== location.origin) return originalFetch(request);
        url.searchParams.set('__argo_e2e_fault', 'b');
        return originalFetch(new Request(url, request));
      };
      window.__ws = [];
      const Orig = window.WebSocket;
      window.WebSocket = new Proxy(Orig, { construct(T, a) {
        const url = new URL(a[0], location.href); url.searchParams.set('__argo_e2e_fault','b'); a[0] = url.href;
        const ws = new T(...a);
        const rec = { url: String(a[0]).replace(/^wss?:\\/\\/[^/]+/, ''), t: performance.now(), sent: [], frames: [], ws };
        window.__ws.push(rec);
        if (/\\/api\\/events(\\?|$)/.test(rec.url)) {
          const send = ws.send.bind(ws);
          ws.send = (d) => { try { rec.sent.push({ t: performance.now(), m: JSON.parse(d) }); } catch { /* binary */ } return send(d); };
          ws.addEventListener('message', (e) => { try { const f = JSON.parse(e.data); rec.frames.push({ t: performance.now(), src: f.src, ws: f.ws, sub: f.sub, type: f.type, dt: f.data && f.data.type, root: f.data && f.data.root }); } catch { /* not JSON */ } });
        }
        return ws;
      } });`,
  });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  const until = async (js, msg, timeout = 20000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(60);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  const now = () => ev('performance.now()');
  const waitFor = async (fn, msg, timeout = 15000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) { last = await fn(); if (last) return last; await sleep(100); }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  // loomd's view: the workspaces that have a page subscribed to ui events
  const pagesAre = (ids, msg) => waitFor(() => JSON.stringify(uiPages()) === JSON.stringify([...ids].sort()), msg).then(() => ok(true, msg));
  // sockets the page built, by kind
  const sockets = () => ev(`window.__ws.map((r) => ({ url: r.url, t: r.t }))`);
  const eventSockets = async () => (await sockets()).filter((s) => /^\/api\/events(\?|$)/.test(s.url));
  const oldSockets = async () => (await sockets()).filter((s) => OLD.test(s.url));
  // subscribe frames the page sent on any event socket after time t
  const subscribesSince = (t) => ev(`window.__ws.filter((r) => /\\/api\\/events/.test(r.url)).flatMap((r) => r.sent).filter((s) => s.t >= ${t} && s.m.type === 'subscribe').map((s) => s.m)`);
  const unsubscribesSince = (t) => ev(`window.__ws.filter((r) => /\\/api\\/events/.test(r.url)).flatMap((r) => r.sent).filter((s) => s.t >= ${t} && s.m.type === 'unsubscribe').map((s) => s.m)`);
  const framesSince = (t) => ev(`window.__ws.flatMap((r) => r.frames).filter((f) => f.t >= ${t})`);
  // How long each feed took from its subscribe frame to its first frame for that workspace (page time, ms).
  const snapshotLatency = (t, ws) => ev(`(() => {
    const recs = window.__ws.filter((r) => /\\/api\\/events/.test(r.url));
    const out = {};
    for (const s of recs.flatMap((r) => r.sent).filter((x) => x.t >= ${t} && x.m.type === 'subscribe' && x.m.ws === ${JSON.stringify(ws)})) {
      const f = recs.flatMap((r) => r.frames).find((x) => x.t >= s.t && x.src === s.m.src && x.sub === s.m.sub && x.type !== 'error');
      out[s.m.src] = f ? Math.round((f.t - s.t) * 10) / 10 : null;
    }
    return out; })()`);
  // Every feed subscribed after time t has delivered a frame for its workspace
  // after its subscribe, tagged with that subscribe's sub.
  const snapshotsArrived = async (t, ws) => {
    const subs = (await subscribesSince(t)).filter((m) => m.ws === ws);
    const frames = await framesSince(t);
    return subs.length > 0 && subs.every((m) => frames.some((f) => f.src === m.src && f.ws === ws && f.sub === m.sub && f.type !== 'error'));
  };

  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '从工作区 A 启动');
  await until(`window.__ws.some((r) => /\\/api\\/events/.test(r.url) && r.ws.readyState === 1)`, '事件连接已打开');
  await until(`__loom.app.git && __loom.app.git.get(${JSON.stringify(projA)})`, '工作区 A 的 git 状态已读到');

  console.log('1. 每个窗口一条事件连接，没有按工作区划分的旧连接');
  ok((await eventSockets()).length === 1, '页面启动后恰好 1 条 /api/events');
  ok((await oldSockets()).length === 0, '没有 watch / bridge / ui / browser / background 的按工作区连接');
  const feeds = [...new Set((await subscribesSince(0)).map((m) => m.src))].sort();
  console.log('  订阅的 feed：' + feeds.join(', '));
  ok(feeds.includes('watch') && feeds.includes('ui'), '至少订阅了 watch 与 ui');
  // agents (OR-014) and scm (BG464-01, while ext is on) are window feeds:
  // one subscription without ws; their own e2e are e2e-agent-events.mjs and
  // e2e-task-scm.mjs.
  const windowFeeds = ['agents', 'scm', 'agent-approvals', 'review-debates'];
  const wsFeeds = feeds.filter((src) => !windowFeeds.includes(src));
  ok(feeds.includes('agents') && (await subscribesSince(0)).filter((m) => windowFeeds.includes(m.src)).every((m) => !m.ws), 'agents（以及 scm）订阅不带 ws');
  await until(`(${JSON.stringify(wsFeeds)}).every((src) => window.__ws.flatMap((r) => r.frames).some((f) => f.src === src && f.ws === ${JSON.stringify(wsA.id)} && f.type !== 'error'))`, '每路 feed 都收到工作区 A 的快照');
  await pagesAre([wsA.id], 'Argo 看到的页面订阅只有工作区 A');

  console.log('2. 来回切换工作区：不新建连接，只发 subscribe，每路都从快照开始');
  const wsTotal = (await sockets()).length;
  let target = wsB;
  for (let i = 0; i < 6; i++, target = target === wsB ? wsA : wsB) {
    const t = await now();
    await ev(`__loom.switchWorkspace(${JSON.stringify(target.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(target.id)}`, `切到 ${target.name}`);
    const deadline = Date.now() + 15000;
    while (!(await snapshotsArrived(t, target.id))) {
      if (Date.now() > deadline) throw new Error(`第 ${i + 1} 次切换后有 feed 没有收到 ${target.name} 的快照：${JSON.stringify({ subs: await subscribesSince(t), frames: (await framesSince(t)).filter((f) => f.ws === target.id) })}`);
      await sleep(60);
    }
    console.log(`  第 ${i + 1} 次切换，subscribe → 第一条快照（ms）：${JSON.stringify(await snapshotLatency(t, target.id))}`);
    const subs = await subscribesSince(t);
    ok(subs.length > 0 && subs.every((m) => m.ws === target.id), `第 ${i + 1} 次切换发出的 subscribe 都指向 ${target.name}（${subs.map((m) => m.src).join(',')}）`);
    ok(new Set(subs.map((m) => m.src)).size === subs.length, `每路 feed 每次切换只订阅一次（${subs.length} 个 subscribe）`);
    ok((await unsubscribesSince(t)).every((m) => feeds.includes(m.src)), '切换期间只有已订阅的 feed 会收到 unsubscribe（没有握手、没有关闭连接）');
    ok((await eventSockets()).length === 1, `第 ${i + 1} 次切换后仍是 1 条 /api/events`);
    ok((await oldSockets()).length === 0, `第 ${i + 1} 次切换没有新建旧的按工作区连接`);
  }
  const wsAfter = (await sockets()).length;
  console.log(`  6 次切换期间新建 WebSocket：${wsAfter - wsTotal}（其中 /api/events：0）`);
  await pagesAre([wsA.id], '切换结束在工作区 A，Argo 看到的页面订阅只有 A');

  // A fake native browser host over the real authenticated host socket: it can
  // adopt a tab into any workspace, shown or not.
  host = new RawWebSocket(BASE.replace('http:', 'ws:') + '/api/browser/host', { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
  const hostMessages = [];
  host.onmessage = (m) => { try { hostMessages.push(JSON.parse(m.data)); } catch { /* not JSON */ } };
  const hello = await waitFor(() => hostMessages.find((m) => m.type === 'hello'), '浏览器 host 收到 hello');
  host.send(JSON.stringify({ type: 'ready', protocol: 1, epoch: hello.epoch, revision: hello.revision }));

  console.log('3. 切走期间变化的状态，切回来是新的');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsB.id)}`, '切到 B');
  await pagesAre([wsB.id], '页面在 B 时 Argo 看到的订阅是 B');
  ok(await ev(`!__loom.app.git.get(${JSON.stringify(projA)})?.dirty`), '切走前 A 的仓库是干净的');
  fs.writeFileSync(path.join(projA, 'changed-while-away.txt'), 'x\n');
  host.send(JSON.stringify({ type: 'adopt', epoch: hello.epoch, requestId: 'e2e-a1', provisional: 'e2e-p1', ws: wsA.id, url: 'https://fresh.example/', user: true }));
  const adopted = await waitFor(() => hostMessages.find((m) => m.type === 'adopted'), '浏览器 host 在 A 里新增了标签');
  const tabId = adopted.tab.id;
  ok(await ev(`!__loom.browser._debug.tabs.some((t) => t.id === ${JSON.stringify(tabId)})`), '页面在 B 时看不到 A 的新标签');
  await sleep(400);
  const tBack = await now();
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '切回 A');
  await until(`window.__ws.flatMap((r) => r.frames).some((f) => f.t >= ${tBack} && f.src === 'watch' && f.ws === ${JSON.stringify(wsA.id)} && f.dt === 'git' && f.root === ${JSON.stringify(projA)})`, '切回后 watch 订阅先发 A 仓库的 git 快照');
  await until(`__loom.app.git.get(${JSON.stringify(projA)})?.dirty === true`, '切回后 A 的 git 状态是新的（有未提交文件）');
  ok(true, '切回 A 后看到切走期间产生的 git 改动');
  await until(`__loom.browser._debug.tabs.some((t) => t.id === ${JSON.stringify(tabId)})`, '切回 A 后浏览器目录里有切走期间新增的标签');
  ok(true, '切回 A 后看到切走期间新增的浏览器标签');
  await pagesAre([wsA.id], '切回后 Argo 看到的订阅是 A');
  ok((await eventSockets()).length === 1, '整个过程仍是 1 条 /api/events');

  console.log('4. 断开后网络恢复：重新建立一条事件连接，每路重新订阅并重新拿快照');
  const tCut = await now();
  ok(faultProxy.block(true) >= 1, '私有代理真实切断事件连接');
  await until(`window.__ws.some(r=>r.t>=${tCut}&&r.ws.readyState===3)`, '断网时的新连接真实失败');
  faultProxy.block(false);
  await until(`window.__ws.filter((r) => /\\/api\\/events/.test(r.url) && r.t >= ${tCut}).some((r) => r.ws.readyState === 1)`, '网络恢复后事件连接重新打开', 30000);
  const deadline = Date.now() + 20000;
  const wantFeeds = JSON.stringify(wsFeeds);
  await until(`(${wantFeeds}).every((src) => window.__ws.filter((r) => r.t >= ${tCut}).flatMap((r) => r.sent).some((s) => s.m.type === 'subscribe' && s.m.src === src && s.m.ws === ${JSON.stringify(wsA.id)}))`, '重连后每路 feed 都重新订阅了当前工作区', 20000);
  while (!(await snapshotsArrived(tCut, wsA.id))) {
    if (Date.now() > deadline) throw new Error('重连后有 feed 没有重新收到快照：' + JSON.stringify(await framesSince(tCut)));
    await sleep(60);
  }
  ok(true, `重连后每路（${wsFeeds.join(', ')}）重新订阅并收到快照`);
  await until(`window.__ws.filter((r) => r.t >= ${tCut}).flatMap((r) => r.sent).some((s) => s.m.type === 'subscribe' && s.m.src === 'agents' && !s.m.ws)`, '重连后 agents 重新订阅（不带 ws）');
  ok((await oldSockets()).length === 0, '重连没有重建旧的按工作区连接');
  await until(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '状态栏回到「已连接」');
  await pagesAre([wsA.id], '重连后 Argo 看到恰好一个页面订阅（旧连接的订阅已释放）');
  const recovered = (await eventSockets()).length;
  ok(recovered === 2 || recovered === 3, `重连只新建了 1–2 条 /api/events（离线期间的失败尝试也算；共 ${recovered} 条）`);
  // and the switch still works on the new socket
  const tAfter = await now();
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsB.id)}`, '重连后切到 B');
  while (!(await snapshotsArrived(tAfter, wsB.id))) {
    if (Date.now() > deadline + 15000) throw new Error('重连后切换，有 feed 没有收到 B 的快照');
    await sleep(60);
  }
  ok((await eventSockets()).length === recovered, '重连后继续切换仍不新建连接');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
  if (SHOTS) { fs.mkdirSync(SHOTS, { recursive: true }); fs.writeFileSync(path.join(SHOTS, 'window-events-sockets.json'), JSON.stringify(await sockets(), null, 1)); }
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  host?.close();
  if (chrome) await chrome.close?.();
  await faultProxy?.close();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（窗口事件连接，真实 Argo）通过');
