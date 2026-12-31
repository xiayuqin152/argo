#!/usr/bin/env node
// What is under the pointer must not be swapped by a redraw that changed nothing.
//
// Sidebar, terminal tabs, status bar and the browser pane's tabs are rebuilt on
// every Agent/terminal event, on the sidebar's 20 s refresh and when the shell
// pushes the tab list. Each rebuild replaced the element under the mouse. In
// WebKit (the Mac WKWebView) the new element has no :hover until WebKit's next
// fake mouse move, so with an Agent working the hovered row/tab blinked
// several times a second (U139 「鼠标经常闪动」); Chromium recomputes hover at
// once and never showed it.
//
//   1. a storm of events that changes nothing keeps every hovered node
//      (same element, still connected, still :hover) on every surface;
//   2. a real change updates only what changed: a second Agent appears (and goes
//      away again): its row and the workspace's count are drawn, the rows around
//      them stay, and nothing is left stale;
//   3. a retained workspace row opens the latest repository data, even when
//      only the picker contents changed;
//   4. keyboard focus stays on the same node through the storm.
//
//   node web/dev/e2e-hover-stability.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a
// throwaway HOME and a random port. The page believes it runs inside the Mac
// shell (window.webkit recorder answering the tab list). The WebKit symptom
// itself (frames without :hover) is asserted in e2e-webkit.mjs.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-hover-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Network.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

// The shell's side of the tab exchange, installed before any page script runs.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__nativeTabs = []; window.__nativeRev = 1;
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', connection: 'live' };
  window.__tabsEvent = (ws) => ({ type: 'tabs', hostID: window.loomNative.hostID, ws, tabs: window.__nativeTabs, revision: window.__nativeRev, active: window.__nativeTabs[0]?.id ?? null });
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    if (m.type === 'browserFrame' && window.__nativeTabs.length) setTimeout(() => window.loom?.browser?.(window.__tabsEvent(m.ws)), 0);
  } } } };
  // Nodes under test are remembered by identity; a rebuilt surface shows up as a disconnected node.
  window.__marks = {};
  window.__mark = (targets) => { window.__marks = {}; for (const [k, sel] of Object.entries(targets)) { const el = document.querySelector(sel); if (el) window.__marks[k] = { el, sel, sig: el._sig ?? null, selected: el.getAttribute('aria-selected') }; } return Object.keys(window.__marks); };
  window.__kept = () => Object.fromEntries(Object.entries(window.__marks).map(([k, m]) => [k, m.el.isConnected && document.querySelector(m.sel) === m.el]));
  // Why a marked node stopped matching: the captured signature against the
  // live node's, field by field (a data change, or a rebuild with equal data).
  window.__sigDiff = (k) => {
    const m = window.__marks[k];
    const now = m && document.querySelector(m.sel);
    if (!m || !m.sig || !now || !now._sig) return null;
    const a = JSON.parse(m.sig), b = JSON.parse(now._sig), out = [];
    const walk = (x, y, p) => {
      if (out.length >= 12) return;
      if (x === y) return;
      if (typeof x !== 'object' || typeof y !== 'object' || x === null || y === null) { out.push(p + ': ' + JSON.stringify(x) + ' -> ' + JSON.stringify(y)); return; }
      const keys = new Set([...Object.keys(x), ...Object.keys(y)]);
      for (const key of keys) walk(x[key], y[key], p ? p + '.' + key : key);
    };
    walk(a, b, '');
    return { sameNode: now === m.el, connected: m.el.isConnected, diff: out };
  };
})()` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
// The sidebar renders on a 16 ms tick (`soon`); under -j10 that tick can land
// after the DOM state the test just awaited. Wait until the render counter has
// stopped moving instead of sleeping a fixed amount and hoping.
async function settleSidebar(quietMs = 150, timeout = 4000) {
  const end = Date.now() + timeout;
  let last = null;
  let quietSince = 0;
  while (Date.now() < end) {
    const n = (await counters())['render.sidebar'] || 0;
    if (n === last) {
      if (Date.now() - quietSince >= quietMs) return;
    } else {
      last = n;
      quietSince = Date.now();
    }
    await sleep(40);
  }
}
let step = 0;async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}
const counters = () => ev(`__loom.perf.snapshot()`);
const delta = (a, b, k) => (b[k] || 0) - (a[k] || 0);
const move = (x, y) => page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
const centre = (sel) => ev(`(() => { const el = document.querySelector(${JSON.stringify(sel)}); if (!el) return null; const r = el.getBoundingClientRect(); return { x: Math.round(r.x + Math.min(r.width / 2, 60)), y: Math.round(r.y + r.height / 2) }; })()`);

// Live data sources answer on their own timetable (usage 60 s, hostres 30 s,
// the sidebar's terminal list 20 s, ports/hosts on events). A read that lands
// while a storm is running is a real data change, and patchChildren is right to
// swap the row it changed; the assertion is about redraws that changed
// nothing. Quiesce the page before the measured window and hold /api/* inside
// it, so the window can only contain redraws of the same data.
//
// Reproduced deterministically: holding the first /api/usage/summary answer
// until a storm makes that status-bar item swap mid-window (patch.swapped +1,
// 31 kept + 4 same — the same counts the historical -j 10 --all --webkit
// failure printed). The evidence line below then names the node.
const inflight = new Set();
page.on('Network.requestWillBeSent', (p) => {
  try {
    if (new URL(p.request.url).pathname.startsWith('/api/') && !['WebSocket', 'EventSource'].includes(p.type)) inflight.add(p.requestId);
  } catch { /* not a URL */ }
});
page.on('Network.loadingFinished', (p) => inflight.delete(p.requestId));
page.on('Network.loadingFailed', (p) => inflight.delete(p.requestId));
async function settleLive(quietMs = 500, timeout = 20000) {
  const end = Date.now() + timeout;
  let quietSince = 0;
  while (Date.now() < end) {
    if (!inflight.size) {
      if (!quietSince) quietSince = Date.now();
      else if (Date.now() - quietSince >= quietMs) return;
    } else quietSince = 0;
    await sleep(50);
  }
  console.error('提示：页面在 20 s 内没有安静下来，继续测量');
}
let holding = false;
const paused = [];
page.on('Fetch.requestPaused', (p) => {
  if (holding) paused.push(p);
  else page.send('Fetch.continueRequest', { requestId: p.requestId }).catch(() => {});
});
async function freezeLive() {
  paused.length = 0;
  holding = true;
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/*', requestStage: 'Request' }] });
}
async function releaseLive() {
  holding = false;
  const held = paused.splice(0);
  for (const p of held) await page.send('Fetch.continueRequest', { requestId: p.requestId }).catch(() => {});
  await page.send('Fetch.disable');
}
// What a storm actually replaced, and whether the replacement shows the same
// thing (a no-change swap, i.e. the regression) or a different one (a real
// data change). This is the evidence when the counter assertion fails.
const SURFACES = [['sidebar', '#sidebar .sb-tree'], ['statusbar', '#statusbar'], ['tabs', '.tabbar .tabs'],
  ['browserTabs', '.bw-pane .bw-tabs'], ['browserAgents', '.bw-pane .bw-agents'], ['browserReload', '.bw-pane [data-op]']];
const markSurfaces = () => ev(`(() => { window.__storm = ${JSON.stringify(SURFACES)}.map(([name, sel]) => { const p = document.querySelector(sel); return p ? { name, parent: p, kids: [...p.childNodes] } : null; }).filter(Boolean); })()`);
const swappedNodes = () => ev(`(() => {
  const desc = (n) => {
    if (!n || n.nodeType !== 1) return { text: String(n?.textContent ?? n) };
    return { tag: n.tagName.toLowerCase(), cls: String(n.className || ''), id: n.dataset?.id || '', key: n.dataset?.key || '',
      tab: n.dataset?.tab || '', sig: n._sig ?? null, text: (n.textContent || '').replace(/\\s+/g, ' ').trim().slice(0, 100),
      stateful: n.matches('input, textarea, select, canvas, video, iframe, [contenteditable]') || !!n.querySelector('input, textarea, select, canvas, video, iframe, [contenteditable]') };
  };
  const out = [];
  for (const s of window.__storm || []) {
    const now = [...s.parent.childNodes];
    const live = new Set(now);
    for (const old of s.kids) {
      if (live.has(old)) continue;
      const twin = now.find((n) => n !== old && !desc(n).stateful && n._sig === old._sig && n.isEqualNode(old));
      out.push({ surface: s.name, old: desc(old), noChange: !!twin });
    }
  }
  delete window.__storm;
  return out;
})()`);
const swapText = (list) => list.map((s) => `${s.surface}:${s.old.id || s.old.key || s.old.tab || s.old.cls || s.old.tag || 'text'}=${JSON.stringify(s.old.text)}${s.noChange ? '(无变化)' : '(数据变了)'}`).join(', ');
// One event burst that changes no data, then the sidebar's debounced list read lands too.
const idleStorm = async (n = 20) => {
  await ev(`(() => { for (let i = 0; i < ${n}; i++) { __loom.bus.emit('agents'); __loom.bus.emit('terminals-changed'); } })()`);
  await sleep(900);
};

const TAB = { id: 'tab-h1', order: 0, active: true, url: 'https://example.com/', title: 'Example Domain', name: '', context: '', loading: false, canGoBack: false, canGoForward: false, owner: 'user', favicon: null, takeover: false };

let failed = null;
try {
  const wsA = await createProjectFixture(apiPost, 'hover-a', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const wsB = await createProjectFixture(apiPost, 'hover-b', [roots.tools]);
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  // B5: this scenario exercises opt-in navigation from a single press.
  await ev(`__loom.app.settings.sidebarFollowOnPress = true; true`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '当前是工作区 A');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  const agent1 = await apiPost('/api/agents', { ws: wsA.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  // The unchanged-row assertion needs distinct titles. Two unnamed Claude
  // Agents started across a minute boundary legitimately add HH:MM name tags
  // to both rows (FT67-02), changing the first row's DOM.
  await apiPost('/api/agents/' + agent1.agent.run, { title: 'hover-primary' }, 'PUT');
  await ev(`__loom.agents.refreshWs(${JSON.stringify(wsA.id)})`);
  await until(`document.querySelector('#sidebar .agent-row .agent-title-lead')?.textContent === 'hover-primary'`, '侧栏显示标题独立的 Agent 行');
  await ev(`__loom.term.newTerminal()`);
  await until(`__loom.term.allPanes().some((p) => p.kind === 'terminal')`, '终端窗格');
  await ev(`window.__nativeTabs = [{ ...${JSON.stringify(TAB)}, ws: __loom.app.wsId }, { ...${JSON.stringify(TAB)}, id: 'tab-h2', order: 1, active: false, title: 'Second', url: 'https://example.com/second', ws: __loom.app.wsId }]`);
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-h1' })`), '创建浏览器窗格');
  await ev(`window.loom.browser(window.__tabsEvent(__loom.app.wsId))`);
  await until(`!!document.querySelector('.bw-pane .bw-tab')`, '浏览器窗格显示壳推来的标签');
  await sleep(800);
  await shot('surfaces');

  const TARGETS = {
    项目行: '#sidebar .t-row.project-row',
    工作区A行: `#sidebar .t-row.ws-row[data-ws="${wsA.id}"]`,
    工作区B行: `#sidebar .t-row.ws-row[data-ws="${wsB.id}"]`,
    Agent行: `#sidebar .agent-row[data-id="agent:${agent1.id}"]`,
    终端标签: '.tabbar .tab',
    浏览器标签: '.bw-pane .bw-tab',
    浏览器刷新图标: '.bw-pane [data-op="reload"] svg',
    状态栏上下文: '#statusbar [data-key="context"]',
    状态栏监控: '#statusbar [data-key="hostmon"]',
  };
  const marked = await ev(`__mark(${JSON.stringify(TARGETS)})`);
  ok(marked.length === Object.keys(TARGETS).length, `九个悬停目标都在页面上（${marked.join('、')}）`);

  console.log('1. 没有数据变化的事件风暴：被悬停的节点原样保留');
  for (const [name, sel] of Object.entries(TARGETS)) {
    const c = await centre(sel);
    await move(c.x - 2, c.y); await move(c.x, c.y);
    await sleep(60);
    const before = await ev(`document.querySelector(${JSON.stringify(sel)}).matches(':hover')`);
    ok(before, `指针放到「${name}」上，它处于 :hover`);
    // Nothing is being read when the window opens, nothing can answer inside it.
    await settleLive();
    await freezeLive();
    const c0 = await counters();
    await markSurfaces();
    await idleStorm();
    const c1 = await counters();
    const kept = await ev(`__kept()`);
    const swapped = await swappedNodes();
    await releaseLive();
    ok(delta(c0, c1, 'render.sidebar') >= 1 && delta(c0, c1, 'render.statusbar') >= 1 && delta(c0, c1, 'render.tabs') >= 1 && delta(c0, c1, 'render.browser') >= 1,
      `风暴确实触发了四个界面的重绘（侧栏+${delta(c0, c1, 'render.sidebar')} 状态栏+${delta(c0, c1, 'render.statusbar')} 标签+${delta(c0, c1, 'render.tabs')} 浏览器+${delta(c0, c1, 'render.browser')}）`);
    ok(kept[name] === true, `「${name}」还是同一个节点`);
    ok(await ev(`document.querySelector(${JSON.stringify(sel)}).matches(':hover')`), `「${name}」风暴之后仍然 :hover`);
    ok(delta(c0, c1, 'patch.swapped') === 0, `风暴没有换掉任何节点（patch.swapped +${delta(c0, c1, 'patch.swapped')}，保留 ${delta(c0, c1, 'patch.kept')} + ${delta(c0, c1, 'patch.same')}${swapped.length ? `；被换掉的节点：${swapText(swapped)}` : ''}）`);
  }
  ok(Object.values(await ev(`__kept()`)).every(Boolean), '九个目标节点在整个风暴过程中一个都没被换掉');

  console.log('2. 真实变化只更新变化的部分');
  const agentRows = () => ev(`document.querySelectorAll('#sidebar .agent-row').length`);
  const waitForCount = async (n) => {
    const toggle = `document.querySelector(${JSON.stringify(TARGETS.工作区A行)})?.closest('.ws-card')?.querySelector('.ws-agents-toggle')`;
    await until(`${toggle}?.querySelector('span')?.textContent === '${n}' && ${toggle}.getAttribute('aria-label').includes(' ${n} 个 Agent')`, `工作区 A 行显示 ${n} 个 Agent`);
    await settleSidebar();
  };
  const c2 = await counters();
  const agent2 = await apiPost('/api/agents', { ws: wsA.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  await ev(`__loom.agents.refreshWs(${JSON.stringify(wsA.id)}); __loom.bus.emit('terminals-changed')`);
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 2`, '第二个 Agent 行显示出来');
  await waitForCount(2);
  const kept2 = await ev(`__kept()`);
  ok(kept2['工作区A行'] === false, '计数变了的工作区 A 行被重建（没有残留旧节点）');
  for (const k of ['项目行', '工作区B行', 'Agent行', '终端标签', '浏览器标签', '浏览器刷新图标', '状态栏上下文']) ok(kept2[k] === true, `没变的「${k}」仍是同一个节点；签名差异 ${JSON.stringify(await ev(`__sigDiff(${JSON.stringify(k)})`))}`);
  const c3 = await counters();
  ok(delta(c2, c3, 'patch.swapped') >= 2 && delta(c2, c3, 'patch.kept') >= 1, `这次换了变化的节点并保留了其余（换 ${delta(c2, c3, 'patch.swapped')} 保留 ${delta(c2, c3, 'patch.kept')}）`);
  ok(await ev(`(() => { const ids = [...document.querySelectorAll('#sidebar .t-row')].map((r) => r.dataset.id); return ids.length === new Set(ids).size; })()`), '侧栏行 id 唯一，没有重复行');
  // Both rows are live: the new one and the one that was kept act on their own data.
  // (The page builds a pane for a new terminal when the workspace is entered.)
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsB.id)}`, '切到工作区 B');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.allPanes().filter((p) => p.kind === 'terminal').length >= 3`, '回到工作区 A，两个 Agent 终端都成了窗格');
  await sleep(600);
  await ev(`__mark(${JSON.stringify(TARGETS)})`);
  await idleStorm();
  ok((await ev(`__kept()`)).Agent行 === true, '往返之后 Agent 行仍被事件风暴保留');
  await ev(`document.querySelector('#sidebar .agent-row[data-id="agent:${agent2.id}"]').click()`);
  await until(`__loom.term.focusedPane()?.id === ${JSON.stringify(agent2.id)}`, '点击第二个 Agent 行聚焦它的终端');
  await ev(`document.querySelector(${JSON.stringify(TARGETS.Agent行)}).click()`);
  await until(`__loom.term.focusedPane()?.id === ${JSON.stringify(agent1.id)}`, '点击保留下来的 Agent 行聚焦它自己的终端');
  // The focus is painted on the sidebar's 16 ms `soon` tick: aria-selected
  // flips on that render. Marking before it lands captured a node the delete
  // render then replaced for a selection change (same data, different
  // aria-selected) — the occasional -j10 failure. Wait for the selection first.
  await until(`document.querySelector(${JSON.stringify(TARGETS.Agent行)})?.getAttribute('aria-selected') === 'true'`, '焦点行的选中状态已渲染到侧栏');
  await ev(`__mark(${JSON.stringify(TARGETS)})`);
  await apiPost(`/api/terminals/${agent2.id}`, {}, 'DELETE');
  await ev(`__loom.bus.emit('terminals-changed'); __loom.agents.refreshWs(${JSON.stringify(wsA.id)})`);
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 1`, '第二个 Agent 行消失');
  await waitForCount(1);
  const kept2b = await ev(`__kept()`);
  // Evidence for the occasional -j10 failure: which captured identity stopped
  // matching, and what the remaining Agent's data looked like at that moment.
  const agentNow = await ev(`JSON.stringify([...__loom.app.agentsByWs.values()].flat().map((a) => ({ run: a.run, state: a.state, status: a.status, at: a.at, title: a.title })))`);
  const countersNow = await counters();
  const sigDiff = await ev(`JSON.stringify(__sigDiff('Agent行'))`);
  const selectedNow = await ev(`JSON.stringify({ old: __marks['Agent行']?.selected ?? null, now: document.querySelector(${JSON.stringify(TARGETS.Agent行)})?.getAttribute('aria-selected') ?? null })`);
  console.log(`  证据：A行=${kept2b['工作区A行']} Agent行=${kept2b['Agent行']} 项目行=${kept2b['项目行']} render.sidebar=${countersNow['render.sidebar']} selected=${selectedNow} agents=${agentNow} sigDiff=${sigDiff}`);
  ok(kept2b['工作区A行'] === false, 'Agent 走了：A 行重建（计数变了）');
  ok(kept2b['Agent行'] === true, 'Agent 走了：剩下的 Agent 行保留');
  ok(kept2b['项目行'] === true, 'Agent 走了：项目行保留');
  ok(await agentRows() === 1, '侧栏只剩一个 Agent 行');
  await sleep(300);

  console.log('3. 复用的工作区行在点击时读取最新仓库信息');
  await ev(`__mark(${JSON.stringify({ 工作区A行: TARGETS.工作区A行, Agent行: TARGETS.Agent行 })})`);
  // Replace the snapshot, not a field on the old object held by the handler.
  await ev(`(() => {
    const app = __loom.app;
    app.workspaces = app.workspaces.map(w => w.id !== ${JSON.stringify(wsA.id)} ? w : {
      ...w, roots: w.roots.map(r => r.path === ${JSON.stringify(roots.api)} ? { ...r, name: 'hover-renamed' } : r)
    });
    __loom.sidebar.render();
  })()`);
  const kept3 = await ev(`__kept()`);
  ok(kept3['工作区A行'] && kept3['Agent行'], '只改仓库显示名，工作区行和 Agent 行都保留');
  await ev(`__marks['工作区A行'].el.querySelector('.ws-focus').click()`);
  await until(`!!document.querySelector('.focus-row')`, '打开关注仓库');
  ok(await ev(`[...document.querySelectorAll('.focus-row')].some(row => row.dataset.root === ${JSON.stringify(roots.api)} && row.textContent.includes('hover-renamed'))`), '旧按钮打开的是最新仓库名');
  await ev(`document.querySelector('.dialog footer .btn:not(.primary)').click()`);
  await until(`!document.querySelector('.focus-row')`, '关闭关注仓库');

  console.log('4. 键盘焦点留在同一个节点上');
  await ev(`document.querySelector(${JSON.stringify(TARGETS.Agent行)}).focus()`);
  await ev(`__mark(${JSON.stringify({ 焦点行: TARGETS.Agent行 })}); window.__focused = document.activeElement`);
  await idleStorm();
  ok(await ev(`document.activeElement === window.__focused && window.__focused.isConnected`), '风暴之后键盘焦点还在原来的 Agent 行节点上');
  await ev(`document.activeElement.blur()`);
  await shot('final');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  if (errors.length) console.error('页面错误：\n' + errors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（hover-stability）失败' : `E2E（hover-stability）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
