#!/usr/bin/env node
// Click-loss regression: a live render that lands between pointerdown and
// pointerup must not drop the click. Every surface below is rebuilt from
// live events (agents, terminals-changed, browser state, race polling,
// async palette providers, ports and restore reads); the test holds the
// button, injects the repaint, then releases and asserts the click ran and
// the surface shows the data that arrived during the press.
//
//   node web/dev/e2e-click-loss.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a
// throwaway HOME, a random port and fake CLIs. Never touches a real
// Loom/Orca server or the user's configuration.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-click-loss-home-'));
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
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
try { await page.send('Emulation.setEmulatedMedia', { features: [{ name: 'hover', value: 'hover' }, { name: 'pointer', value: 'fine' }] }); } catch { /* older headless */ }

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
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}

// Hold the primary button on `selector`, run `during` while it is down, then
// release. The target node is captured before pointerdown so a test can prove
// it survived the press, and that the post-click render replaced it.
async function press(selector, during, { hold = 120 } = {}) {
  const box = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + Math.min(b.width / 2, 60), y: b.top + b.height / 2 }; })()`);
  if (!box) throw new Error('找不到可点击元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: box.x, y: box.y });
  await sleep(30);
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: box.x, y: box.y, button: 'left', clickCount: 1 });
  await sleep(40);
  // Capture the node the guard actually saw at pointerdown; a render between
  // the rect read and the press is not a click-loss case.
  await ev(`(async () => { window.__pressTarget = (await import('/js/press.js')).pressTarget(); window.__pressTop = window.__pressTarget?.getBoundingClientRect().top; })()`);
  if (during) await during();
  const survived = await ev('!!window.__pressTarget && window.__pressTarget.isConnected');
  // How far the pressed node moved while the data changed (0 = held in place).
  await ev(`window.__pressMoved = Math.round(window.__pressTarget.getBoundingClientRect().top - window.__pressTop)`);
  await sleep(hold);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: box.x, y: box.y, button: 'left', clickCount: 1 });
  await sleep(300); // click dispatch + deferred render flush
  return survived;
}

const CTX = { api: 'root:' + roots.api, web: 'root:' + roots.web, task: 'task:feat-billing' };
let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'click', [roots.api, roots.web, roots.apiWt], { focus: [roots.api, roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  // B5: this click/focus scenario explicitly exercises opt-in sidebar follow.
  await ev(`__loom.app.settings.sidebarFollowOnPress = true`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify(CTX.web)})`);

  // One fetch shim drives every "new data arrived during the press" case:
  // title suffix for agents, a plan for the chip test, one race view, and
  // extra user turns for the rail. Everything else passes through untouched.
  await ev(`(() => {
    if (window.__clickLossShim) return; window.__clickLossShim = true;
    window.__agentTitleSuffix = '';
    window.__planRun = null; window.__agentPlan = null;
    window.__extraTurns = null; window.__raceView = null;
    const real = window.fetch.bind(window);
    const json = (v) => new Response(JSON.stringify(v), { status: 200, headers: { 'Content-Type': 'application/json' } });
    window.fetch = async (u, o) => {
      const req = String(u), method = (o && o.method) || 'GET', p = req.split('?')[0];
      if (method === 'GET' && req.startsWith('/api/tasks/race/race-click')) return window.__raceFail ? new Response(JSON.stringify({ error: '轮询失败' }), { status: 500, headers: { 'Content-Type': 'application/json' } }) : json(window.__raceView);
      const r = await real(u, o);
      if (method === 'GET' && (p === '/api/agents' || p === '/api/agents/')) {
        const j = await r.json().catch(() => null);
        if (!Array.isArray(j)) return r;
        return json(j.map((a) => ({
          ...a,
          ...(window.__agentTitleSuffix ? { title: (a.title || a.label) + window.__agentTitleSuffix } : {}),
          ...(window.__planRun === a.run && window.__agentPlan ? { plan: window.__agentPlan } : {}),
        })));
      }
      if (method === 'GET' && p.startsWith('/api/agents/')) {
        const run = decodeURIComponent(p.slice('/api/agents/'.length));
        if (window.__extraTurns && window.__extraTurns.run === run) {
          const j = await r.json().catch(() => null);
          if (j) return json({ ...j, userTurns: window.__extraTurns.turns });
        }
      }
      return r;
    };
  })()`);

  console.log('1. 侧栏 Agent 行：按压期间重绘不丢 click');
  await ev(`__loom.term.newAgent('claude')`);
  await sleep(300);
  await ev(`__loom.term.newAgent('claude')`);
  await until(`__loom.app.agents.size === 2`, '两个 Agent');
  const agents = await ev(`[...__loom.app.terms].filter(([, t]) => t.agent).map(([id, t]) => ({ id, run: t.agent.run, ctx: t.ctx }))`);
  ok(agents.length === 2, '两个 Agent 终端已经建好');
  const a1 = agents[0];
  await ev(`__loom.agents.refreshWs(__loom.app.wsId)`);
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 2`, '侧栏 Agent 行');
  const rowSel = `.agent-row[data-id="agent:${a1.id}"]`;
  const survivedRow = await press(`document.querySelector(${JSON.stringify(rowSel)})`, async () => {
    await ev(`window.__agentTitleSuffix = ' · 新数据'; undefined`);
    await ev(`__loom.agents.refreshWs(__loom.app.wsId)`);
  }, { hold: 160 });
  ok(survivedRow, '按压期间数据更新后，指针下的 Agent 行仍在 DOM 中');
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && document.activeElement?.closest('[data-pane]')?.dataset.pane === 'terminal:${a1.id}'`, 'Agent 行 click 送达并聚焦终端');
  await until(`document.querySelector(${JSON.stringify(rowSel)})?.textContent.includes('新数据')`, 'click 之后的重绘显示按压期间到达的新数据');
  ok(await ev(`document.querySelector(${JSON.stringify(rowSel)}) !== window.__pressTarget`), '重绘发生在 click 之后（行节点已替换）');

  console.log('2. 终端标签栏：按压期间重绘不丢 click');
  const other = await until(`(() => { const t = [...document.querySelectorAll('.tab')].find((x) => x.getAttribute('aria-selected') !== 'true'); return t && t.dataset.tab; })()`, '一个未选中的终端标签');
  const otherTerm = other.replace(/^tab-/, '');
  const survivedTab = await press(`document.querySelector('.tab[data-tab=${JSON.stringify(other)}]')`, async () => {
    await ev(`window.__agentTitleSuffix = ' · 标签新'; undefined`);
    await ev(`__loom.agents.refreshWs(__loom.app.wsId)`);
  }, { hold: 160 });
  ok(survivedTab, '按压期间 Agent 事件重绘后，指针下的标签仍在 DOM 中');
  await until(`document.querySelector('.tab[data-tab=${JSON.stringify(other)}]').getAttribute('aria-selected') === 'true'`, '标签 click 送达并切换');
  await until(`document.activeElement?.closest('[data-pane]')?.dataset.term === ${JSON.stringify(otherTerm)}`, '切换后的标签聚焦其终端');
  await until(`document.querySelector('.tab[data-tab=${JSON.stringify(other)}] .label')?.textContent.includes('标签新')`, '点击后的重绘显示新的标签名');

  console.log('3. Agent 栏：会话重载不丢 tick 的 click');
  const pane = `__loom.term.paneOf(${JSON.stringify(otherTerm)})`;
  await until(`!!${pane}?.rail`, 'Agent 栏实例');
  const rail = `${pane}.rail`;
  await ev(`window.__extraTurns = { run: ${JSON.stringify(agents.find((a) => a.id === otherTerm)?.run)}, turns: [{ nativeId: 'u1', text: '第一条' }, { nativeId: 'u2', text: '第二条' }] }; ${rail}.loadTurns()`);
  await until(`${rail}.el.querySelectorAll('.agent-rail-tick').length === 2 && !!${rail}.el.querySelector('.agent-rail-tick')?.offsetParent`, '两条用户消息 tick');
  // The reload puts an earlier message in front, so every index shifts: the
  // click must still go to the message that was pressed (u1), not to whatever
  // now sits at its old index.
  await ev(`(() => { const r = ${rail}, real = r.activate; window.__activated = []; r.activate = function (i) { window.__activated.push(this.turns[i]?.nativeId); return real.call(this, i); }; })()`);
  const survivedTick = await press(`${rail}.el.querySelector('.agent-rail-tick[data-native-id="u1"]')`, async () => {
    await ev(`window.__extraTurns.turns = [{ nativeId: 'u0', text: '更早的一条' }, { nativeId: 'u1', text: '第一条' }, { nativeId: 'u2', text: '第二条' }]; ${rail}.loadTurns()`);
    await until(`${rail}.turns.length === 3`, '按压期间会话重载完成');
    globalThis.__railPreview = await ev(`${rail}.preview.querySelector('.txt')?.textContent || ''`);
  }, { hold: 140 });
  ok(survivedTick, '按压期间会话重载后，指针下的 tick 仍在 DOM 中');
  await until(`${rail}.el.querySelectorAll('.agent-rail-tick').length === 3`, 'click 之后显示重载带来的消息');
  ok(await ev(`JSON.stringify(window.__activated)`) === '["u1"]', `tick 的 click 跳到按下的那条消息 u1（实际：${await ev('JSON.stringify(window.__activated)')}）`);
  ok(await ev(`window.__pressTarget.closest('.agent-rail-tick') === ${rail}.el.querySelector('.agent-rail-tick[data-native-id="u1"]')`), '被按的 tick 原位更新，没有换节点');
  ok(globalThis.__railPreview === '第一条', `按压期间重载后，预览仍是指针下那条消息（${globalThis.__railPreview}）`);
  await ev(`delete ${rail}.activate`);

  console.log('4. 总览：agents 事件重绘不丢卡片 click');
  await ev(`(async () => (await import('/js/overview.js')).openOverview())()`);
  await until(`!document.querySelector('#overview').hidden && document.querySelectorAll('.ov-card').length === 2`, '总览卡片');
  const survivedCard = await press(`document.querySelector('.ov-card[data-run=${JSON.stringify(a1.run)}]')`, async () => {
    await ev(`(async () => { const u = await import('/js/util.js'); u.bus.emit('agents'); })()`);
    await sleep(260); // debounced load + fetch + render
  }, { hold: 100 });
  ok(survivedCard, '按压期间总览重绘后，指针下的卡片仍在 DOM 中');
  await until(`document.querySelector('#overview').hidden`, '卡片 click 送达并关闭总览');
  ok(await ev(`window.__pressTarget.closest('.ov-card') === document.querySelector('.ov-card[data-run=${JSON.stringify(a1.run)}]')`), '被按的卡片原位更新，没有换节点');
  await until(`document.activeElement?.closest('[data-pane]')?.dataset.term === ${JSON.stringify(a1.id)}`, '总览 click 聚焦 Agent 终端');

  console.log('5. ⌘K 切换器：异步结果重绘不丢 click');
  await ev(`(async () => { const p = await import('/js/palette.js'); p.addContextProvider(({ q }) => (!q || !q.includes('svc')) ? [] : new Promise((resolve) => setTimeout(() => resolve([{ aria: '迟到的结果', render: () => '迟到的结果', run: () => { window.__late = (window.__late || 0) + 1; } }]), 120))); })()`);
  await ev(`(async () => (await import('/js/palette.js')).openPalette('contexts', 'svc-api'))()`);
  const optSel = `[...document.querySelectorAll('.palette li[role=option]')].find((li) => li.textContent.includes('svc-api') && !li.textContent.includes('feat-billing'))`;
  await until(`!!${optSel}`, 'svc-api 结果');
  const survivedOption = await press(optSel, async () => { await sleep(200); }, { hold: 40 });
  ok(survivedOption, '按压期间异步结果到达后，指针下的结果项仍在 DOM 中');
  await until(`!document.querySelector('.palette')`, '结果项的 click 送达并关闭切换器');
  await until(`__loom.app.ui.ctx === ${JSON.stringify(CTX.api)}`, '点击仍按用户看到的那一项切换上下文');
  ok((await ev(`window.__late || 0`)) === 0, '迟到追加的项没有被同一次点击误选');

  console.log('6. 浏览器标签目录：状态推送重绘不丢 click');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: [{ id: 't1', owner: 'user', url: 'https://example.test/one', title: 'One' }, { id: 't2', owner: 'user', url: 'https://example.test/two', title: 'Two' }], active: 't1', host: { connected: true, ready: true, stale: false, available: false, leaseActive: false, leaseWorkspace: '', leaseExpiresAt: null, reason: 'denied' } });
  await until(`__loom.browser._debug.tabs.length === 2`, '浏览器目录');
  await ev(`__loom.browser.newBrowserPane()`);
  await until(`!!document.querySelector('.bw-tab[data-tab="t2"]')`, '浏览器标签');
  const bpane = `[...__loom.browser._debug.panes.values()][0]`;
  const survivedBrowserTab = await press(`document.querySelector('.bw-tab[data-tab="t2"]')`, async () => {
    await ev(`__loom.browser._debug.tabs.find((t) => t.id === 't2').title = 'Two 新'; __loom.browser._debug.renderAll()`);
  }, { hold: 120 });
  ok(survivedBrowserTab, '按压期间状态重绘后，指针下的浏览器标签仍在 DOM 中');
  await until(`${bpane}.st.tab === 't2'`, '浏览器标签 click 送达并切换');
  await until(`document.querySelector('.bw-tab[data-tab="t2"] .label')?.textContent === 'Two 新'`, '点击后的重绘显示新标题');

  console.log('7. 计划 chip：侧栏重绘不丢 chip 的 click');
  await ev(`window.__planRun = ${JSON.stringify(a1.run)}; window.__agentPlan = { items: [{ text: '梳理流程', status: 'in_progress' }, { text: '补测试', status: 'pending' }], done: 0, total: 2, updated: new Date().toISOString() }; undefined`);
  await ev(`__loom.agents.refreshWs(__loom.app.wsId)`);
  const chipSel = `.agent-row[data-id="agent:${a1.id}"] .plan-chip`;
  await until(`!!document.querySelector(${JSON.stringify(chipSel)})`, '侧栏计划 chip');
  const survivedChip = await press(`document.querySelector(${JSON.stringify(chipSel)})`, async () => {
    await ev(`window.__agentTitleSuffix = ' · 计划新'; undefined`);
    await ev(`__loom.agents.refreshWs(__loom.app.wsId)`);
  }, { hold: 140 });
  ok(survivedChip, '按压期间侧栏重绘后，指针下的计划 chip 仍在 DOM 中');
  await until(`!!document.querySelector('.plan-pop')`, 'plan chip click 送达并打开计划弹层');
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.plan-pop')`, '计划弹层关闭');

  console.log('8. 竞赛面板：2s 轮询重绘不丢 click');
  await ev(`(() => {
    const turn = { name: 'cc', cli: 'claude', state: 'done', outcome: 'reported_done', durationSec: 12, commits: 1,
      total: { files: 1, added: 2, deleted: 1 }, committed: { files: 1, added: 2, deleted: 1 }, uncommitted: { files: 0, added: 0, deleted: 0 },
      worktreeRemoved: false, check: { state: 'none' }, summary: '完成', branch: 'race/x/cc', path: '/tmp/race/cc' };
    window.__raceView = { id: 'race-click', repo: '/not/in/this/workspace', base: 'main', baseCommit: '0123456789abcdef', check: '', winner: '', merged: null, settled: false,
      members: [turn, { ...turn, name: 'cx', cli: 'codex', branch: 'race/x/cx', path: '/tmp/race/cx' }] };
    // The comparison polls every 2 s; shorten it so a repaint is guaranteed
    // inside the press window instead of relying on timer alignment.
    window.__realSetTimeout = window.setTimeout;
    window.setTimeout = (fn, ms, ...a) => window.__realSetTimeout(fn, ms === 2000 ? 150 : ms, ...a);
  })()`);
  await ev(`(async () => (await import('/js/race.js')).openRaceCompare('race-click'))()`);
  await until(`document.querySelectorAll('.race-dialog .race-table tbody tr').length === 2`, '竞赛对比表');
  const survivedRace = await press(`document.querySelector('.race-table tbody tr .acts button')`, async () => {
    await ev(`window.__raceView = { ...window.__raceView, members: window.__raceView.members.map((m) => ({ ...m, summary: '完成 · 新' })) }; undefined`);
    await sleep(200);
    // A failed poll then adds an error line under the table: the dialog is
    // centred, so that moves the pressed row unless the structure is held.
    await ev(`window.__raceFail = true; undefined`);
    await sleep(200);
  }, { hold: 60 });
  ok(survivedRace, '按压期间轮询重绘后，指针下的竞赛按钮仍在 DOM 中');
  ok(await ev(`window.__pressMoved`) === 0, '按压期间竞赛按钮没有移位（居中的对话框结构被按住）');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('不在当前工作区'))`, '竞赛按钮 click 送达（提示仓库不在工作区）');
  await until(`document.querySelector('.race-table tbody tr .sum')?.textContent === '完成 · 新' && !!document.querySelector('.race-dialog .race-body > .error-text')`, '竞赛表显示按压期间到达的新汇报和读取失败');
  await ev(`window.__raceFail = false; undefined`);
  ok(await ev(`document.querySelector('.race-table tbody tr .acts button') === window.__pressTarget`), '竞赛按钮原位更新（节点没被替换）');
  await ev(`window.setTimeout = window.__realSetTimeout`);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });

  console.log('9. 状态栏：agents 事件重绘不丢按钮 click');
  const survivedStatus = await press(`document.querySelector('.sb-item[data-key="context"]')`, async () => {
    await ev(`(async () => { const u = await import('/js/util.js'); u.bus.emit('agents'); })()`);
  }, { hold: 120 });
  ok(survivedStatus, '按压期间状态栏重绘后，指针下的按钮仍在 DOM 中');
  await until(`!!document.querySelector('.palette')`, '状态栏按钮 click 送达并打开切换器');
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });

  // The focus guard used to compare DOM node identity. A sidebar render that
  // lands between scheduling the focus frame and that frame replaces the
  // clicked row with a fresh node carrying the same data-id; the copy was
  // treated as "the user chose another element" and the focus was dropped.
  // This is the same window a real click sees, built synchronously so it is
  // deterministic: schedule → render → next frame.
  console.log('10. 焦点守卫：重渲染替换行节点后仍聚焦；用户改点其它控件时不抢焦点');
  const focusId = a1.id;
  const guard = await ev(`(async () => {
    const twoFrames = () => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
    const row = () => document.querySelector('.agent-row[data-id="agent:${focusId}"]');
    const old = row();
    old.focus();                                        // focusin sets the sidebar's focusKey
    __loom.term.focusTerminal(${JSON.stringify(focusId)}); // schedules the focus frame
    // A redraw that changed nothing keeps the row (e2e-hover-stability); the
    // path under test replaces it, as a real change of the row does.
    old.setAttribute('data-stale', '1');
    __loom.sidebar.render();                            // same task, before the frame: replaces the row
    const replacement = row();
    const replaced = !!replacement && replacement !== old && !old.isConnected;
    await twoFrames();
    const kept = document.activeElement;
    const keptPane = kept?.closest?.('[data-pane]')?.dataset.pane || null;

    // Same timing, but the user really chooses another control: that must win.
    row().focus();
    __loom.term.focusTerminal(${JSON.stringify(focusId)});
    row().setAttribute('data-stale', '1');
    __loom.sidebar.render();
    const input = document.createElement('input');
    input.id = '__focus_other';
    input.setAttribute('aria-label', '其它控件');
    document.body.append(input);
    input.focus();
    await twoFrames();
    const other = document.activeElement;
    const otherStayed = other === input;
    const otherName = other?.id || other?.tagName || null;
    input.remove();
    return { replaced, keptPane, otherStayed, otherName };
  })()`);
  ok(guard.replaced, '焦点调度后、下一帧前侧栏重绘确实替换了行节点');
  ok(guard.keptPane === 'terminal:' + focusId, '行节点被替换后，焦点仍落在目标终端');
  ok(guard.otherStayed, `同一时间窗内用户改点其它控件时，焦点留在该控件（实际：${guard.otherName}）`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(focusId)})`);

  console.log('11. 端口弹层：按压期间刷新出新端口不丢 click');
  const port = (n, title) => ({ port: n, address: '127.0.0.1', loopback: true, pid: n, process: 'node', title });
  await apiPost('/__mock/ports', { ports: [port(5173, 'vite'), port(8080, 'api')] });
  await ev(`(() => { window.__copied = []; Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (t) => { window.__copied.push(t); } } }); })()`);
  ok(await ev(`window.loom.command('openPorts')`) === true, '打开端口弹层');
  const copyBtn = `document.querySelector('.ports-pop .ports-row[data-key="127.0.0.1:5173"] button[title="复制地址"]')`;
  await until(`document.querySelectorAll('.ports-pop .ports-row').length === 2 && !!${copyBtn}`, '弹层列出两个端口');
  // FT57-02 tells about a port on its second scan; take that toast out of the
  // way first (it lands over the popover's right edge).
  await ev(`document.dispatchEvent(new Event('visibilitychange'))`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes(':5173'))`, '新端口提示');
  await ev(`document.querySelectorAll('.toast').forEach((t) => t.remove())`);
  const survivedPort = await press(copyBtn, async () => {
    // Ports on both sides of the pressed row (the popover grows upwards from
    // the status bar, so one below it moves it too) and new text on it.
    await apiPost('/__mock/ports', { ports: [port(3000, 'next'), port(5173, 'vite 新'), port(6000, 'docs'), port(8080, 'api')] });
    await ev(`document.dispatchEvent(new Event('visibilitychange'))`);
    await sleep(200);
  }, { hold: 60 });
  ok(survivedPort, '按压期间刷新后，指针下的端口按钮仍在 DOM 中');
  ok(await ev(`window.__pressMoved`) === 0, '按压期间端口按钮没有移位（向上长的弹层结构被按住）');
  await until(`window.__copied.length === 1`, '复制按钮 click 送达');
  ok(await ev(`window.__copied[0]`) === 'http://localhost:5173/', '复制的是按下的那一行（:5173），不是挪到指针下的另一行');
  await until(`[...document.querySelectorAll('.ports-pop .ports-row')].map((r) => r.dataset.key).join() === '127.0.0.1:3000,127.0.0.1:5173,127.0.0.1:6000,127.0.0.1:8080' && ${copyBtn}.closest('.ports-row').textContent.includes('vite 新')`, '松开后弹层显示新端口和新标题');
  ok(await ev(`${copyBtn} === window.__pressTarget`), '端口按钮原位更新（节点没被替换）');
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.ports-pop')`, '端口弹层关闭');

  console.log('12. 恢复条：按压期间重读不丢 click');
  const entry = (id) => ({ id, ws: ws.id, kind: 'shell', cwd: roots.web, context: CTX.web, created: new Date().toISOString() });
  const restoreBar = `document.querySelector('.restore-bar')`;
  const restoreRefresh = () => ev(`(async () => { await (await import('/js/restore.js')).refresh(); return true; })()`);
  await apiPost('/__mock/restore', { terminals: [entry('r1'), entry('r2')] });
  await restoreRefresh();
  await until(`${restoreBar}?.querySelector('.nm')?.textContent === '上次有 2 个终端/Agent'`, '恢复条出现');
  const survivedRestore = await press(`${restoreBar}.querySelector('.restore-choose')`, async () => {
    await apiPost('/__mock/restore', { terminals: [entry('r1'), entry('r2'), entry('r3')] });
    await restoreRefresh();
  }, { hold: 60 });
  ok(survivedRestore, '按压期间重读后，指针下的「选择…」仍在 DOM 中');
  ok(await ev(`window.__pressMoved`) === 0, '按压期间「选择…」没有移位');
  await until(`${restoreBar}?.querySelectorAll('.restore-pick input[type=checkbox]').length === 3`, '「选择…」click 送达，列表是按压期间到达的 3 项');
  ok(await ev(`${restoreBar}.querySelector('.nm').textContent === '上次有 3 个终端/Agent' && ${restoreBar}.querySelector('.restore-choose') === window.__pressTarget`), '恢复条显示新数据且按钮原位更新（节点没被替换）');
  // The open list sits above the bar and grows upwards: a row the reread adds
  // below the pressed 「全不选」 must not move it.
  const noneBtn = `[...${restoreBar}.querySelectorAll('.restore-pick-head button')].find((b) => b.textContent === '全不选')`;
  const survivedPick = await press(noneBtn, async () => {
    await apiPost('/__mock/restore', { terminals: [entry('r1'), entry('r2'), entry('r3'), entry('r4')] });
    await restoreRefresh();
  }, { hold: 60 });
  ok(survivedPick && await ev(`window.__pressMoved`) === 0, '按压期间重读加了一行，「全不选」仍在原位');
  await until(`(() => { const b = [...${restoreBar}.querySelectorAll('.restore-pick input[type=checkbox]')]; return b.length === 4 && b.slice(0, 3).every((x) => !x.checked) && b[3].checked; })()`, '「全不选」click 送达；松开后新行出现且默认勾选');
  // A row the reread drops while 「恢复所选」 is held stays as a shell; the
  // click must not send it (the server would refuse the whole reopen).
  await ev(`[...${restoreBar}.querySelectorAll('.restore-pick-head button')].find((b) => b.textContent === '全选').click()`);
  const restoreChosen = `[...${restoreBar}.querySelectorAll('.restore-pick-foot button')].find((b) => b.textContent === '恢复所选')`;
  await press(restoreChosen, async () => {
    await apiPost('/__mock/restore', { terminals: [entry('r1'), entry('r3'), entry('r4')] });
    await restoreRefresh();
  }, { hold: 60 });
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已恢复 3 个'))`, '「恢复所选」只发仍在列表里的 3 项');
  await until(`!${restoreBar}`, '全部恢复后恢复条消失');

  await shot('final');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors;
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（click-loss）失败' : `E2E（click-loss）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
