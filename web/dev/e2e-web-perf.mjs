#!/usr/bin/env node
// 页面性能修复（W1 + W3）的端到端断言，跑在 web/dev/mock.mjs 上。
//
// W1（第 2 轮）：切到一个有 8 个终端的工作区时，先连可见 tab 的终端；它进入
// live 之后，才在后台把隐藏终端逐个连上（同时最多 2 个）；用户在打字时后台连接
// 暂停；一个终端在一次页面加载里只连一次，来回切换工作区不新建任何终端 WS，
// 切到隐藏 tab 时它已经连好、标题照常更新。通知、命令块、退出这些功能不依赖
// 隐藏终端是否已连上。
//
// W3：一次 Agent 事件最多 1 轮请求、1 次侧栏重建。事件只触发
// GET /api/agents?ws=…；侧栏不再顺带全量 GET /api/terminals；同一 URL 在途
// 时去重（dedupe 的请求数断言在 web/dev/test/web-perf.test.mjs）。
//
//   node web/dev/e2e-web-perf.mjs [--shots DIR] [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || null;
const KEEP = argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-web-perf-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});

const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const api = async (p, body, method = body === undefined ? 'GET' : 'POST') => {
  const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const t = await res.text();
  if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
  return t ? JSON.parse(t) : null;
};
const request = (p, body, method) => api(p, body, method);

// Three workspaces. B has eight terminals in different tabs so a switch has
// one visible and seven hidden panes; A (3) and C (6) are plain shells.
const wsA = await createProjectFixture(request, 'perf-a', [roots.web], { focus: [roots.web] });
const wsB = await createProjectFixture(request, 'perf-b', [roots.api], { focus: [roots.api] });
const wsC = await createProjectFixture(request, 'perf-c', [roots.tools], { focus: [roots.tools] });
const ctxA = 'root:' + roots.web;
const ctxB = 'root:' + roots.api;
const ctxC = 'root:' + roots.tools;
const shell = (ws, cwd, context) => api('/api/terminals', { ws: ws.id, cwd, context, cols: 120, rows: 30 });
const termsA = [await shell(wsA, roots.web, ctxA), await shell(wsA, roots.web, ctxA), await shell(wsA, roots.web, ctxA)];
const termsC = [];
for (let i = 0; i < 6; i++) termsC.push(await shell(wsC, roots.tools, ctxC));
const wsD = await createProjectFixture(request, 'perf-d', [roots.notes], { focus: [roots.notes] });
const ctxD = 'root:' + roots.notes;
const termsD = [];
for (let i = 0; i < 5; i++) termsD.push(await shell(wsD, roots.notes, ctxD));
const plain1 = await shell(wsB, roots.api, ctxB);
const plain2 = await shell(wsB, roots.api, ctxB);
const plain3 = await shell(wsB, roots.api, ctxB);
// plain2 is a hand-started CLI in the fixture. No generic state yet: the page
// must learn about a later waiting transition over /api/terminals, not io.
await api(`/__mock/terminals/${plain2.id}/foreground`, { process: 'claude', title: '手工 CLI' });
const agents = [];
for (let i = 0; i < 5; i++) agents.push(await api('/api/agents', { ws: wsB.id, cwd: roots.api, profile: 'claude', context: ctxB, cols: 120, rows: 30 }));
const allTerminals = await api(`/api/terminals?ws=${encodeURIComponent(wsB.id)}`);
if (allTerminals.length !== 8) throw new Error(`fixture 期望 8 个终端，实际 ${allTerminals.length}`);

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
const wsLog = []; // every WebSocket the page opens: {rid, url, created, opened}
page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Network.webSocketCreated', (p) => wsLog.push({ rid: p.requestId, url: p.url, created: Date.now(), opened: null }));
page.on('Network.webSocketHandshakeResponseReceived', (p) => { const w = wsLog.find((x) => x.rid === p.requestId); if (w) w.opened = Date.now(); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Network.enable');
await page.send('Page.addScriptToEvaluateOnNewDocument', {
  source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsA.id))});
    // The Mac shell side of the notification bridge: notifications are
    // recorded where the product sends them.
    window.__native = [];
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => { try { window.__native.push(m); } catch {} } } } };
    // Every HTTP request the page issues, at issue time (dedupe/debounce is
    // about what the page asks for, not what the network eventually opens).
    window.__req = [];
    const origFetch = window.fetch;
    window.fetch = function (input, init) {
      try { const u = new URL(typeof input === 'string' ? input : (input && input.url) || '', location.href); window.__req.push(u.pathname + u.search); } catch {}
      return origFetch.apply(this, arguments);
    };`,
});

const ev = (js) => page.evaluate(js);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 20000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(60);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}
const counters = () => ev(`__loom.perf.snapshot()`);
const ioUrl = (u) => { try { return /^\/api\/terminals\/([^/]+)\/io$/.exec(new URL(u).pathname); } catch { return null; } };
// terminal io sockets, in creation order: {id, created, opened}
const ioLog = () => wsLog.filter((w) => ioUrl(w.url)).map((w) => ({ id: decodeURIComponent(ioUrl(w.url)[1]), created: w.created, opened: w.opened }));
const ioIds = () => ioLog().map((w) => w.id);
const resetLog = () => { wsLog.length = 0; };
const names = new Map([[plain1.id, 'plain1'], [plain2.id, 'plain2(手工CLI)'], [plain3.id, 'plain3'], ...agents.map((a, i) => [a.id, `agent${i}`]), ...termsA.map((t, i) => [t.id, `A${i}`]), ...termsC.map((t, i) => [t.id, `C${i}`]), ...termsD.map((t, i) => [t.id, `D${i}`])]);
const nameOf = (id) => names.get(id) || id.slice(0, 4);
// Every pane of the workspaces the page knows has an open, replayed stream and
// the queue is empty.
const allConnected = `(() => { const c = __loom.term.backgroundConnections(); const ps = [...__loom.term.termPool.panes.values()]; return c.queued === 0 && c.inflight === 0 && ps.length > 0 && ps.every((p) => p.sock && p.sock.open && !p.syncing); })()`;
const switchTo = async (ws) => {
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && __loom.term.workspaceStatus() === 'ready'`, `切到工作区 ${ws.name || ws.id}`);
};

const paneLive = (id) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); return !!(p && p.sock && p.sock.open && !p.syncing); })()`;
const paneOpen = (id) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}) || __loom.term.termPool.get(${JSON.stringify(id)}); return !!(p && p.sock && p.sock.open); })()`);
// The most sockets that were connecting at once among `entries`.
const maxPending = (entries, end = Date.now()) => {
  const marks = entries.flatMap((w) => [[w.created, 1], [w.opened ?? end, -1]]).sort((x, y) => x[0] - y[0] || x[1] - y[1]);
  let n = 0, max = 0;
  for (const [, d] of marks) { n += d; max = Math.max(max, n); }
  return max;
};

let failed = null;
try {
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '从工作区 A 启动');
  await until(`(__loom.app.agentsByWs.get(${JSON.stringify(wsB.id)}) || []).length === ${agents.length}`, '工作区 B 的 Agent 摘要已就绪');
  await until(allConnected, '工作区 A 的 3 个终端都已连上', 20000);

  console.log('W1.1 切到有 8 个终端的工作区：先可见，再后台逐个；通知不等后台连接');
  // plain1 is the visible tab: its stream is slow to open (1.2 s). The hidden
  // ones are 0.3 s each. Hold two real upgrade requests until the explicit
  // release below, so the notification and queue assertions have the same
  // precondition on both engines regardless of their delivery latency.
  await api('/__mock/io-delay', { ms: 300, ids: { [plain1.id]: 1200 }, hold: [plain2.id, plain3.id] });
  resetLog();
  const t0 = Date.now();
  await switchTo(wsB);
  await until(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').length === 8`, '工作区 B 建出 8 个终端 pane');
  const expectOrder = await ev(`(() => {
    const c = __loom.app.ui.contexts[${JSON.stringify(ctxB)}];
    const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
    const at = c.tabs.findIndex((t) => t.id === c.active);
    const out = [];
    for (let k = 0; k < c.tabs.length; k++) for (const l of leaves(c.tabs[(at + k) % c.tabs.length].tree)) out.push(l.id);
    return out;
  })()`);
  ok(expectOrder[0] === plain1.id && expectOrder.length === 8, `工作区 B 的 8 个终端分在 8 个 tab，可见的是 tab 1（${expectOrder.length} 个）`);
  await until(`${paneLive(plain1.id)}`, '可见终端进入 live', 10000);
  const visibleLiveAt = Date.now();
  let log = ioLog();
  ok(log[0]?.id === plain1.id, `第一条 io WS 属于可见 tab 的终端（${log.map((w) => w.id).join(',')}）`);
  // Before the visible stream opened, the only hidden one to start is the next
  // tab's, created in the same task, right behind the visible one.
  const earlyHidden = log.filter((w) => w.id !== plain1.id && w.created < log[0].opened);
  ok(earlyHidden.length === 1 && earlyHidden[0].id === expectOrder[1], `可见终端 live 之前，只有紧跟其后的那个 tab 的终端提前连接（提前开始的 ${earlyHidden.length} 条：${earlyHidden.map((w) => nameOf(w.id)).join(',')}）`);
  ok(log[1]?.id === expectOrder[1] && log[1].created - log[0].created < 50, `它的 WS 紧跟在可见终端之后创建（相隔 ${log[1] ? log[1].created - log[0].created : '?'} ms）`);

  // While plain2 and the last agent are still connecting, their notifications arrive.
  await sleep(600);
  const hiddenAgent = agents[4];
  ok(!(await paneOpen(hiddenAgent.id)) && !(await paneOpen(plain2.id)), '要通知的两个隐藏终端此刻都还没连上 io');
  // D54/D57: the Mac shell posts Agent notifications from its own
  // /api/attention snapshots, independent of the page's io streams; the page
  // itself posts none.
  await api(`/__mock/agents/${encodeURIComponent(hiddenAgent.agent.run)}/state`, { state: 'waiting' });
  await until(`document.querySelector(${JSON.stringify(`[data-id="agent:${hiddenAgent.id}"]`)})?.getAttribute('aria-label')?.includes('等你回答')`, '隐藏 Agent 在侧栏标出「等你回答」', 8000);
  ok(!(await paneOpen(hiddenAgent.id)), '隐藏 Agent 的状态在它的 io 还没连上时到达');
  ok(!(await ev(`window.__native.some((m) => m.type === 'notify')`)), '页面不为 Agent 发系统通知（D57，由壳发出）');
  // D58: a hand-started CLI's signal is reported to the shell as terminalSignal.
  await api(`/__mock/terminals/${plain2.id}/foreground`, { process: 'claude', title: '手工 CLI', state: 'waiting' });
  const unmanaged = await until(`window.__native.find((m) => m.type === 'terminalSignal' && m.terminal === ${JSON.stringify(plain2.id)})`, '隐藏未托管终端的终端信号', 6500);
  ok(unmanaged.kind === 'waiting' && unmanaged.title.includes('在等你回答'), `隐藏未托管终端的信号在它的 io 还没连上时到达（${unmanaged.title}）`);
  ok(!(await paneOpen(plain2.id)), '收到通知时该未托管终端的 io 仍未连上（状态来自 HTTP 轮询）');

  // The user opens a hidden tab the queue has not reached (two slow streams
  // hold both background slots): it connects at once, ahead of the queue.
  // Notification delivery can take longer on WebKit. Select a terminal
  // that is still queued now, and focus it in the same browser task; a fixed
  // fixture index may already have been admitted by the background timer.
  const createdBefore = ioIds();
  const tJump = Date.now();
  const priority = await ev(`(() => {
    const queuedBefore = __loom.term.backgroundConnections().queued;
    const p = __loom.term.allPanes().find((p) => p.kind === 'terminal' && !p.sock);
    if (!p) return null;
    __loom.term.focusTerminal(p.id);
    return { id: p.id, queuedBefore };
  })()`);
  ok(!!priority && priority.queuedBefore > 0 && !createdBefore.includes(priority.id), '还在队列里的隐藏终端没有 io');
  const jumper = { id: priority.id };
  const { queuedBefore } = priority;
  const jumped = await until(`!!__loom.term.paneOf(${JSON.stringify(jumper.id)}).sock`, '插队：被点开的隐藏 tab 建立 io', 3000);
  const queuedAfter = (await ev(`__loom.term.backgroundConnections()`)).queued;
  ok(jumped && Date.now() - tJump < 600, `点开队列里的隐藏 tab 后它立刻连接，不等队列（${Date.now() - tJump} ms）`);
  ok(queuedAfter === queuedBefore - 1, `插队的那个从队列里拿走，其余不受影响（${queuedBefore} → ${queuedAfter}）`);
  await api('/__mock/io-delay', { ms: 300, ids: {} }); // release the two genuine pending handshakes
  await until(allConnected, '后台把 8 个终端都连上', 45000);
  log = ioLog();
  ok(log.length === 8 && new Set(log.map((w) => w.id)).size === 8, `8 个终端各连一次，共 ${log.length} 条 io WS`);
  // The queue is ordered from the tab that is showing: after the jump the tabs
  // that follow the jumped-to one go first.
  const at = expectOrder.indexOf(jumper.id);
  const rotated = [...expectOrder.slice(at + 1), ...expectOrder.slice(0, at)];
  const expectFull = [...createdBefore, jumper.id, ...rotated.filter((id) => id !== jumper.id && !createdBefore.includes(id))];
  ok(JSON.stringify(log.map((w) => w.id)) === JSON.stringify(expectFull), `后台按「当前 tab 之后的 tab 优先」的顺序连接，点开 tab 后从它之后接着连（${log.map((w) => nameOf(w.id)).join(' ')}）`);
  console.log('  · 时间线（相对切换，ms）：' + log.map((w) => `${nameOf(w.id)} ${w.created - t0}→${w.opened === null ? '?' : w.opened - t0}`).join(' | '));
  // The jumped-to tab is the user's own connection, not a background one.
  const hiddenLog = log.slice(1).filter((w) => w.id !== jumper.id);
  ok(maxPending(hiddenLog) <= 2, `后台同时最多 2 个连接在握手（实测最多 ${maxPending(hiddenLog)}）`);
  ok(maxPending(hiddenLog) === 2, '后台确实并发 2 个（不是退化成串行）');
  await api('/__mock/io-delay', { ms: 0, ids: {} });

  console.log('W1.2 后台连接 live 之后，隐藏 tab 的标题照常更新（和每个终端创建时就连一致）');
  ok(await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(plain3.id)}); return !__loom.term.visiblePane(p.key) && p.sock.open; })()`), '要改标题的终端是隐藏的，并且 io 已连上');
  const newTitle = 'osc-title-' + Date.now().toString(36);
  await api(`/__mock/terminals/${plain3.id}/title`, { title: newTitle });
  await until(`[...document.querySelectorAll('.tabbar .tab')].some((el) => el.textContent.includes(${JSON.stringify(newTitle)}))`, '隐藏 tab 的标题更新', 4000);
  ok(true, `隐藏 tab 的标题更新为 ${newTitle}`);

  // The unmanaged-CLI polling scenario above is complete. W3 measures
  // a managed Agent event without that independent one-second poll.
  await api(`/__mock/terminals/${plain2.id}/foreground`, { process: 'bash', title: 'shell' });
  await ev(`import('/js/sidebar.js').then((m) => m.refreshAgentTerminals())`);
  console.log('W3. 一次 Agent 事件 = 1 轮请求 + 1 次侧栏重建');
  const target = agents[2].agent.run; // a hidden agent: its rail is not visible, so no rail read
  const states = ['working', 'error', 'done'];
  let measured = null;
  let lastMeasured = null;
  for (let attempt = 0; attempt < 3 && !measured; attempt++) {
    // Let the page settle so a 20 s sidebar fallback read (or the unmanaged
    // poll) does not land inside the measured window.
    await sleep(1200);
    const base = await ev(`({ req: window.__req.length, render: (__loom.perf.snapshot()['render.sidebar'] || 0) })`);
    await api(`/__mock/agents/${encodeURIComponent(target)}/state`, { state: states[attempt % states.length] });
    const issued = await until(`window.__req.slice(${base.req}).some((p) => p === ${JSON.stringify('/api/agents?ws=' + wsB.id)})`, 'Agent 事件对应的摘要请求', 6000).catch(() => false);
    if (!issued) continue;
    await sleep(700); // sidebar `soon` tick + the debounce/settle
    const slice = await ev(`window.__req.slice(${base.req})`);
    const now = await ev(`__loom.perf.snapshot()['render.sidebar'] || 0`);
    const lists = slice.filter((p) => p === '/api/terminals');
    lastMeasured = {
      agentReads: slice.filter((p) => p === '/api/agents?ws=' + wsB.id).length,
      listReads: lists.length,
      railReads: slice.filter((p) => /^\/api\/agents\/[^/]+$/.test(p.split('?')[0])).length,
      renders: now - base.render,
      all: slice,
    };
    // A 20 s fallback read can land once in a 20 s window; measure again when
    // it did. A regression that refetches the list on every Agent event keeps
    // every window dirty and is reported below with its real counts.
    if (!lists.length) measured = lastMeasured;
  }
  measured ||= lastMeasured;
  if (!measured) throw new Error('三次测量都没有看到 Agent 事件对应的摘要请求');
  ok(measured.agentReads === 1, `一次 Agent 事件只发 1 次 GET /api/agents?ws=（实际 ${measured.agentReads}）`);
  ok(measured.listReads === 0, `不再顺带全量 GET /api/terminals（实际 ${measured.listReads}）`);
  ok(measured.railReads === 0, `隐藏 Agent 的 rail 没有额外轮次请求（实际 ${measured.railReads}）`);
  ok(measured.renders === 1, `一次 Agent 事件只重建侧栏 1 次（实际 ${measured.renders}；请求：${measured.all.join(', ')}）`);

  console.log('W1.3 用户在打字时后台连接暂停，停下后再继续');
  // C: six plain shells, the first one visible. Every stream takes 0.4 s to open.
  await api('/__mock/io-delay', { ms: 400, ids: {} });
  resetLog();
  await ev(`window.__keys = []; window.__typing = setInterval(() => { const p = __loom.term.paneOf(${JSON.stringify(termsC[0].id)}); if (p) { p.sendInput(new TextEncoder().encode('x')); window.__keys.push(Date.now()); } }, 100); 0`);
  await switchTo(wsC);
  // While the queue is held by the typing, a hidden terminal's process exits.
  // The page has no stream for it yet; the background connection that comes
  // later must still learn about the exit (the server replays it on attach).
  await sleep(600);
  await api(`/api/terminals/${termsC[5].id}/input`, { data: 'exit 5\r' });
  ok(!(await ev(`!!__loom.term.paneOf(${JSON.stringify(termsC[5].id)}).sock`)), '退出的隐藏终端此刻还没有 io，页面不知道它已经退出');
  await sleep(2400);
  // (the next tab's terminal is the one hidden stream that starts with the visible one, before the pacing applies)
  const typedHidden = ioLog().filter((w) => w.id !== termsC[0].id && w.id !== termsC[1].id);
  await ev(`clearInterval(window.__typing); 0`);
  const lastKey = (await ev(`window.__keys.at(-1)`));
  ok((await ev(`window.__keys.length`)) >= 25, '打字持续了 3 秒（约 30 次按键）');
  ok(ioLog()[0]?.id === termsC[0].id, '可见终端的 WS 先建立');
  ok(typedHidden.length === 0, `打字的 3 秒里，除了紧跟可见 tab 的那个，没有隐藏终端开始连接（实际 ${typedHidden.length} 个）`);
  await until(allConnected, '停止打字后 5 个隐藏终端都连上', 20000);
  ok(await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(termsC[5].id)}); return p.info.alive === false && p.info.exitCode === 5 && p.status() === 'exited'; })()`), '后台连接上之后，页面得知这个隐藏终端已退出（退出码 5），和创建时就连一致');
  const firstHidden = ioLog().filter((w) => w.id !== termsC[0].id && w.id !== termsC[1].id)[0];
  const gap = firstHidden.created - lastKey;
  ok(gap >= 450 && gap <= 1500, `停止打字约 500 ms 后第一个隐藏终端才开始连（实际 ${gap} ms）`);
  await api('/__mock/io-delay', { ms: 0, ids: {} });

  console.log('W1.3b 可见终端一直有输出时：后台连接暂停，但最多拖 2 s 就放行一个');
  // D: five plain shells. The visible one prints all the time (a working
  // agent's spinner); every stream takes 0.2 s to open. The mock prints from
  // its own 40 ms timer, started before the switch, so the page sees output
  // from the moment the stream is live and no gap comes from HTTP latency.
  await api('/__mock/io-delay', { ms: 200, ids: {} });
  await api(`/__mock/terminals/${termsD[0].id}/output`, { data: '.', every: 40 });
  resetLog();
  await switchTo(wsD);
  await until(`${paneLive(termsD[0].id)}`, 'D 的可见终端进入 live', 10000);
  const outFrom = Date.now();
  await sleep(1000);
  const heldEarly = ioLog().filter((w) => w.id !== termsD[0].id && w.created >= outFrom);
  ok(heldEarly.length === 0, `可见终端每 40 ms 就有输出的前 1 s，隐藏终端一个都没开始连（实际 ${heldEarly.length}）`);
  await sleep(2800);
  const releasedLate = ioLog().filter((w) => w.id !== termsD[0].id && w.created >= outFrom);
  console.log('  · 时间线（相对可见终端 live，ms）：' + ioLog().map((w) => `${nameOf(w.id)} ${w.created - outFrom}→${w.opened === null ? '?' : w.opened - outFrom}`).join(' | '));
  ok(releasedLate.length >= 1, `持续有输出也不会把队列饿死：3.8 s 内放行了 ${releasedLate.length} 个`);
  ok(releasedLate.length <= 2, `放行是一次一个、每次至少隔 2 s（3.8 s 内最多 2 个，实际 ${releasedLate.length}）`);
  await api(`/__mock/terminals/${termsD[0].id}/output`, { every: 0 });
  await until(allConnected, '输出停止后 D 的 4 个隐藏终端很快连上', 20000);
  await api('/__mock/io-delay', { ms: 0, ids: {} });

  console.log('W1.4 来回切换工作区：已连上的终端不重连');
  await switchTo(wsA);
  await until(allConnected, 'A、B、C、D 的 22 个终端都已连上', 20000);
  ok(await ev(`__loom.term.termPool.panes.size === 22`), 'pool 里停放着 A、B、C、D 的 22 个终端');
  await ev(`window.__socks = new Map([...__loom.term.termPool.panes].map(([id, p]) => [id, p.sock])); 0`);
  resetLog();
  const rounds = [];
  for (let i = 0; i < 5; i++) {
    for (const ws of [wsB, wsA, wsC, wsD]) { await switchTo(ws); rounds.push(ws.id); }
  }
  await sleep(1500); // the queue and any frame-late connect would have fired by now
  ok(ioLog().length === 0, `来回切换 ${rounds.length} 次（A/B/C/D），新建的终端 io WS 数为 0（实际 ${ioLog().length}）`);
  ok(await ev(`[...__loom.term.termPool.panes].every(([id, p]) => p.sock === window.__socks.get(id))`), '22 个 pane 的 socket 对象都没有被替换');
  // Showing every hidden tab of every workspace connects nothing either, and
  // the screen is already there when the tab is shown.
  let shown = 0;
  for (const ws of [wsA, wsB, wsC, wsD]) {
    await switchTo(ws);
    const ids = await ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id)`);
    for (const id of ids) {
      const hadScreen = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const b = p.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i)?.translateToString(true).trim()) return true; return false; })()`);
      if (!hadScreen) throw new Error(`终端 ${id} 在被显示之前画面是空的：隐藏终端没有收到输出`);
      await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
      shown++;
    }
  }
  await sleep(500);
  ok(shown === 22, `逐个显示 ${shown} 个终端（含全部隐藏 tab），它们的画面在显示前就已经在 xterm 里`);
  ok(ioLog().length === 0, `显示全部隐藏 tab 之后，新建的 io WS 仍为 0（实际 ${ioLog().length}）`);

  console.log('W1.5 刷新后立刻连续来回切换：每个终端一次页面加载里只连一次');
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  resetLog();
  await until(`document.documentElement.dataset.ready === '1'`, '页面重新就绪', 30000);
  await ev(`(async () => { for (let i = 0; i < 5; i++) { await __loom.switchWorkspace(${JSON.stringify(wsB.id)}); await __loom.switchWorkspace(${JSON.stringify(wsA.id)}); } })()`);
  await until(allConnected, '快速来回切换之后，两个工作区的终端都连上', 30000);
  const counts = {};
  for (const w of ioLog()) counts[w.id] = (counts[w.id] || 0) + 1;
  const ids = Object.keys(counts);
  ok(ids.length >= 11, `两个工作区共 ${ids.length} 个终端连上`);
  ok(ids.every((id) => counts[id] === 1), `10 次切换里每个终端只连了 1 次（${Object.entries(counts).filter(([, n]) => n !== 1).map(([id, n]) => `${id}×${n}`).join(',') || '无重复'}）`);

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
  await shot('final');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  if (errors.length) console.error('页面错误：\n' + errors.join('\n'));
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（web-perf）失败' : `E2E（web-perf）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
