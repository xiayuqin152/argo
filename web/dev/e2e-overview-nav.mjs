#!/usr/bin/env node
// 总览 keyboard and card lines against web/dev/mock.mjs (overview_nav):
//   - EX1-04: j/k, ←/→, ↑/↓ in the drawn grid, e/w jump to 出错/等你回答 (FT171-02:
//     s/u to 卡住/做完未看, counted in the head), 1–9
//     open, typing filters (the first key lands in the field), Esc clears the
//     filter before it closes, focus survives an agents re-render;
//     「运行 N」 and 「疑似卡住」 tick live and cross the 10-minute line in place;
//   - FT36-03: the usage line shows only reported fields, the sort select
//     reorders for this opening only, the card menu opens by keyboard and its
//     Esc does not close the wall;
//   - FT32-05: the empty wall's 「新 Agent…」 opens the ＋ Agent menu, a launch
//     reveals the new terminal; without a context the button is disabled.
//
// GET /api/agents gets fake cards appended (shapes from
// internal/server/agent_view.go agentCard/usageView/busyView/stuckView); one
// real mock Agent is used for opening.
//
//   node web/dev/e2e-overview-nav.mjs [--shots DIR] [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const KEEP = process.argv.includes('--keep');
const SHOTS = process.argv.includes('--shots') ? process.argv[process.argv.indexOf('--shots') + 1] : null;
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-overview-nav-'));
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
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
const VK = { Escape: 27, ArrowDown: 40, ArrowUp: 38, ArrowRight: 39, ArrowLeft: 37, Enter: 13, F10: 121 };
async function key(k, { shift = false } = {}) {
  const char = k.length === 1;
  const vk = char ? k.toUpperCase().charCodeAt(0) : VK[k];
  const code = /^[a-z]$/i.test(k) ? 'Key' + k.toUpperCase() : /^\d$/.test(k) ? 'Digit' + k : k;
  const base = { key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: shift ? 8 : 0 };
  await page.send('Input.dispatchKeyEvent', { ...base, type: char ? 'keyDown' : 'rawKeyDown', text: char ? k : undefined });
  await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyUp' });
  await sleep(40);
}
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
}
const focusedRun = `document.activeElement?.closest?.('.ov-card')?.dataset.run || ''`;
const cardRuns = `[...document.querySelectorAll('#overview .ov-card')].map((c) => c.dataset.run)`;

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'demo', [roots.api]);
  const other = await createProjectFixture(apiPost, 'other', [roots.web]);
  const ctx = 'root:' + roots.api;
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '进入测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(ctx)}`, '上下文就绪');

  // Fake cards, appended to the real list. Times are relative to page load.
  await ev(`(() => {
    const ago = (s) => new Date(Date.now() - s * 1000).toISOString();
    const u = (context, window, percent, compactions, input) => ({ context, window, percent, level: 0, compactions, ...(input ? { telemetry: { inputTokens: input } } : {}) });
    const card = (run, state, attention, extra) => ({ run, ws: ${JSON.stringify(ws.id)}, terminal: 't-' + run, profile: 'codex', title: run, state, stateText: state, attention, activity: '', members: [], usage: u(0, 0, -1, 0), stateStartedAt: '0001-01-01T00:00:00Z', ...extra });
    window.__fakeAgents = [
      card('err-1', 'error', 4, { usage: u(20000, 200000, 10, 0, 9e6) }),
      card('wait-1', 'waiting', 5, { ask: { text: '要继续吗？' } }),
      card('run-40', 'working', 1, { stateStartedAt: ago(40 * 60), usage: u(156000, 200000, 78, 3, 12e6) }),
      card('near-stuck', 'working', 1, { stateStartedAt: ago(596), busy: { tool: 'Bash', activity: 'npm test', since: ago(595), seconds: 595, count: 1 } }),
      card('silent', 'working', 1, { stateStartedAt: ago(900), stuck: { suspected: true, reason: 'silent', since: ago(12 * 60), seconds: 720 } }),
      card('err-2', 'error', 4, {}),
      card('fix api retries', 'done', 0, { activity: '改完了' }),
      card('unseen', 'done', 2, { unread: true, stateStartedAt: ago(5 * 60) }),
      card('done-a', 'done', 0, {}),
      card('done-b', 'done', 0, {}),
      card('done-c', 'done', 0, {}),
    ];
    window.__agentsMode = 'append';
    window.__realFetch = window.fetch;
    window.fetch = async (u, o) => {
      const s = String(u);
      if (!/\\/api\\/agents(\\?|$)/.test(s) || /ws=/.test(s) || (o?.method || 'GET') !== 'GET') return window.__realFetch(u, o);
      if (window.__agentsMode === 'empty') return new Response('[]', { headers: { 'Content-Type': 'application/json' } });
      const list = await (await window.__realFetch(u, o)).json();
      return new Response(JSON.stringify([...list, ...window.__fakeAgents]), { headers: { 'Content-Type': 'application/json' } });
    };
  })()`);

  await ev(`window.loom.command('overview')`);
  await until(`document.querySelectorAll('#overview .ov-card').length === 11`, '总览显示 11 张卡片');
  ok(await ev(`document.activeElement === document.querySelector('#overview')`), '打开后焦点在总览上');
  ok(await ev(`[...document.querySelectorAll('#overview .ov-key')].map((k) => k.textContent).join('') === '123456789'`), '前 9 张卡片带 1–9 的键位');

  // Card lines.
  const line = (run, sel) => `document.querySelector('.ov-card[data-run="${run}"] ${sel}')?.textContent || ''`;
  ok((await ev(line('run-40', '.ov-clock'))).startsWith('运行 40 分'), '运行中的卡片显示「运行 40 分」');
  ok((await ev(line('silent', '.ov-clock'))).startsWith('疑似卡住 · 12 分'), '疑似卡住（静默）的卡片显示卡住文案');
  ok(await ev(`document.querySelector('.ov-card[data-run="silent"]').hasAttribute('data-stuck')`), '卡住的卡片标 data-stuck');
  ok(await ev(line('run-40', '.ov-usage')) === '上下文 78% · 累计未缓存输入 1200万 · 压缩 3 次', '用量行：上下文、累计未缓存输入、压缩');
  ok(await ev(`!document.querySelector('.ov-card[data-run="done-a"] .ov-usage') && !document.querySelector('.ov-card[data-run="done-a"] .ov-clock')`), '没报的用量与非运行状态不显示，不补 0');
  ok(await ev(line('err-1', '.ov-usage')) === '上下文 10% · 累计未缓存输入 900万', '压缩 0 次不显示');
  // Grab the node once the opening renders are over; the tick must change it in place.
  const renders = `__loom.perf.snapshot()['render.overview'] || 0`;
  for (let r = await ev(renders), quiet = 0; quiet < 3; quiet++) { await sleep(150); const now = await ev(renders); if (now !== r) { r = now; quiet = -1; } }
  const r0 = await ev(renders);
  const nearNode = await ev(`(window.__near = document.querySelector('.ov-card[data-run="near-stuck"]'), window.__near.hasAttribute('data-stuck'))`);
  ok(nearNode === false, '还差几秒到 10 分钟的调用先不算卡住');
  await until(`window.__near.hasAttribute('data-stuck') && window.__near.querySelector('.ov-clock').textContent.startsWith('疑似卡住 npm test · 已用 10 分')`, '跨过 10 分钟后原地变成「疑似卡住」', 9000);
  await shot('cards');
  ok(await ev(`window.__near.isConnected`) && await ev(renders) === r0, '计时更新不重建卡片（期间没有重画）');

  // A3 step 3: the pointer rests on a card while another Agent turns waiting
  // and sorts in front of it. The hovered card is the same node at the same
  // place (and the wall keeps its scroll); the order catches up once the
  // pointer leaves. A short window makes the wall scroll.
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 560, deviceScaleFactor: 1, mobile: false });
  const card = (run) => `document.querySelector('#overview .ov-card[data-run="${run}"]')`;
  const at = await ev(`(() => { const c = ${card('done-a')}; c.scrollIntoView({ block: 'center' }); const r = c.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
  const mouse = (x, y) => page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y, button: 'none' });
  await mouse(at.x, at.y - 2); await mouse(at.x, at.y);
  const r1 = await ev(renders);
  await ev(`(() => {
    const body = document.querySelector('#overview .ov-body'), c = ${card('done-a')};
    window.__hov = { node: c, top: c.getBoundingClientRect().top, scroll: body.scrollTop, recs: [] };
    window.__hovMo = new MutationObserver((rs) => window.__hov.recs.push(...rs));
    window.__hovMo.observe(body, { childList: true, attributes: true, characterData: true, subtree: true, attributeOldValue: true });
    Object.assign(window.__fakeAgents.find((a) => a.run === 'done-c'), { state: 'waiting', stateText: 'waiting', attention: 5, ask: { text: '先合哪个？' } });
    __loom.bus.emit('agents');
  })()`);
  // A hand on a mouse is never perfectly still: keep moving within the card
  // until the redraw with the new state has landed.
  for (let i = 0; i < 40; i++) {
    await mouse(at.x + (i % 2), at.y);
    if (await ev(`${card('done-c')}?.dataset.state === 'waiting' && (${renders}) > ${r1}`)) break;
    await sleep(100);
  }
  const held = await ev(`(() => {
    window.__hovMo.disconnect();
    const h = window.__hov, c = h.node, body = document.querySelector('#overview .ov-body');
    const runs = [...document.querySelectorAll('#overview .ov-card')].map((x) => x.dataset.run);
    return {
      redrawn: ${card('done-c')}?.dataset.state === 'waiting',
      same: ${card('done-a')} === c && c.isConnected && c.matches(':hover'),
      moved: c.getBoundingClientRect().top - h.top, scroll: body.scrollTop, scroll0: h.scroll,
      removed: h.recs.some((r) => [...r.removedNodes].some((n) => n.contains(c))),
      stale: h.recs.filter((r) => r.type === 'attributes' && r.target === c && r.oldValue === c.getAttribute(r.attributeName)).map((r) => r.attributeName),
      order: runs.indexOf('done-c') > runs.indexOf('done-a'),
    };
  })()`);
  ok(held.redrawn && held.same && held.moved === 0 && !held.removed, `指针停在卡片上时另一个 Agent 转为等你：被悬停的卡片是同一个节点、仍是 :hover、不移位（${held.moved}px）`);
  ok(held.scroll0 > 0 && held.scroll === held.scroll0, `总览的滚动位置不变（${held.scroll0} → ${held.scroll}）`);
  ok(held.stale.length === 0 && held.order, `被悬停的卡片只写真的变了的属性（多写：${held.stale.join(',') || '无'}），新的等你卡片先排在它后面`);
  await mouse(10, 10);
  await until(`(() => { const runs = [...document.querySelectorAll('#overview .ov-card')].map((x) => x.dataset.run); return runs.indexOf('done-c') < runs.indexOf('done-a'); })()`, '指针离开后等你的卡片排到前面');
  ok(true, '指针离开后等你的卡片排到前面');
  // A redraw of unchanged data writes nothing.
  const morphs = `(() => { const s = __loom.perf.snapshot(); return ['created', 'removed', 'moved', 'patched'].map((k) => s['morph.' + k] || 0); })()`;
  const r2 = await ev(renders), m0 = await ev(morphs);
  await ev(`(() => { window.__still = []; window.__stillMo = new MutationObserver((rs) => window.__still.push(...rs)); window.__stillMo.observe(document.querySelector('#overview .ov-body'), { childList: true, attributes: true, characterData: true, subtree: true }); __loom.bus.emit('agents'); })()`);
  await until(`(${renders}) > ${r2}`, '无变化的 agents 事件重画');
  // The live clocks show seconds; a redraw between two ticks writes their
  // newer text, and that is all it may write.
  const still = await ev(`(() => { window.__stillMo.disconnect(); const inClock = (r) => !!(r.target.nodeType === 3 ? r.target.parentElement : r.target).closest('[data-clock]');
    return { other: window.__still.filter((r) => !inClock(r)).length, clockText: window.__still.filter((r) => inClock(r) && r.type === 'characterData').length }; })()`);
  const m1 = (await ev(morphs)).map((v, i) => v - m0[i]);
  ok(still.other === 0 && m1.slice(0, 3).every((v) => v === 0) && m1[3] === still.clockText, `数据不变的重画只改走动的计时文字（其他变更 ${still.other}，morph 建/删/移/写 ${m1.join('/')}，计时 ${still.clockText}）`);
  // The kept cards' clocks keep ticking after a redraw.
  const clock0 = await ev(`${card('run-40')}.querySelector('.ov-clock').textContent`);
  await until(`${card('run-40')}.querySelector('.ov-clock').textContent !== ${JSON.stringify(clock0)}`, '重画后的卡片计时继续走', 4000);
  ok(true, `重画后保留下来的卡片计时继续走（${clock0} → 下一秒）`);
  await ev(`Object.assign(window.__fakeAgents.find((a) => a.run === 'done-c'), { state: 'done', stateText: 'done', attention: 0, ask: undefined }); __loom.bus.emit('agents')`);
  await until(`${card('done-c')}?.dataset.state === 'done'`, 'done-c 恢复');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  // The real mock Agent (used for opening) joins on the next agents event.
  await ev(`__loom.term.newAgent('claude', ${JSON.stringify(roots.api)})`);
  const real = await until(`(async () => { const j = await (await window.__realFetch('/api/terminals?ws=${ws.id}')).json(); return j.find((t) => t.agent) || null; })()`, '启动一个真实 mock Agent');
  await ev(`document.querySelector('#overview').focus()`);
  await until(`document.querySelectorAll('#overview .ov-card').length === 12`, '真实 Agent 的卡片加入');

  ok(await ev(`document.querySelector('#overview .ov-head button[title="选择要打断的运行中 Agent（可多选）"]')?.checkVisibility()`), '合并后总览保留批量打断入口');

  // Keyboard targets.
  const order = await ev(cardRuns);
  await key('j');
  ok(await ev(focusedRun) === order[0], 'j 从总览进入第一张卡片');
  await key('j'); await key('ArrowRight');
  ok(await ev(focusedRun) === order[2], 'j / → 按画面顺序向后');
  await key('k');
  ok(await ev(focusedRun) === order[1], 'k 向前');
  await key('e');
  const e1 = await ev(focusedRun);
  await key('e');
  const e2 = await ev(focusedRun);
  ok(new Set([e1, e2]).size === 2 && [e1, e2].every((r) => r.startsWith('err-')), `e 依次跳到两张出错的卡片（${e1}、${e2}）`);
  await key('e');
  ok(await ev(focusedRun) === e1, 'e 到最后一张后回到第一张出错的');
  await key('w');
  ok(await ev(focusedRun) === 'wait-1', 'w 跳到等你的卡片');
  // FT171-02: 卡住 is live (near-stuck crossed 10 minutes after the render).
  await key('s');
  const s1 = await ev(focusedRun);
  await key('s');
  const s2 = await ev(focusedRun);
  ok(new Set([s1, s2]).size === 2 && [s1, s2].every((r) => r === 'silent' || r === 'near-stuck'), `s 依次跳到两张卡住的卡片（${s1}、${s2}）`);
  await key('u');
  ok(await ev(focusedRun) === 'unseen', 'u 跳到做完未看的卡片');
  ok(await ev(`[...document.querySelectorAll('#overview .ov-summary .ov-count')].map((x) => x.textContent).join('|')`) === '1 等你回答|2 出错|卡住 2|做完未看 1|共 12 个 Agent', '头部补「卡住 N」「做完未看 N」');
  // FT51-02: 「全部标为已看」 sends seen only for the finished-unseen card (the
  // waiting, failed and stuck ones stay); 「撤销」 brings the mark back in
  // the page although loomd keeps it seen.
  await ev(`(() => {
    window.__seen = [];
    const f = window.fetch;
    window.fetch = async (u, o) => {
      const m = String(u).match(/\\/api\\/agents\\/([^/?]+)\\/seen$/);
      const fa = m && (o?.method || 'GET') === 'POST' ? window.__fakeAgents.find((a) => a.run === decodeURIComponent(m[1])) : null;
      if (!fa) return f(u, o);
      window.__seen.push(fa.run);
      fa.unread = false;
      fa.attention = 0;
      return new Response('{}', { headers: { 'Content-Type': 'application/json' } });
    };
  })()`);
  const seenBox = await ev(`(() => { const b = document.querySelector('#overview .ov-seen'), r = b.getBoundingClientRect(), o = document.querySelector('#overview').getBoundingClientRect(); return { w: r.width, right: r.right, o: o.right, vis: b.checkVisibility() }; })()`);
  ok(seenBox.vis && seenBox.w > 40 && seenBox.right <= seenBox.o, '「全部标为已看」在总览头部完整可见：' + JSON.stringify(seenBox));
  await shot('overview-seen-before');
  await ev(`document.querySelector('#overview .ov-seen').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已标记 1 个'))`, '「全部标为已看」后 toast 写「已标记 1 个」');
  ok(JSON.stringify(await ev('window.__seen')) === '["unseen"]', '只给做完未看的那张发 seen，等你、出错、卡住的不动');
  await until(`!document.querySelector('#overview .ov-count.unread') && !document.querySelector('#overview .ov-seen')`, '头部的「做完未看」和按钮消失');
  await shot('overview-seen');
  await ev(`[...document.querySelectorAll('.toast button')].find((b) => b.textContent === '撤销').click()`);
  await until(`document.querySelector('#overview .ov-count.unread')?.textContent === '做完未看 1'`, '撤销后页面里恢复未读（Argo 那边仍是已看）');
  await ev(`document.querySelector('#overview .ov-card').focus()`);
  const geo = await ev(`(() => { const r = document.activeElement.getBoundingClientRect(); return { top: r.top, bottom: r.bottom, left: r.left }; })()`);
  await key('ArrowDown');
  const below = await ev(`(() => { const r = document.activeElement.getBoundingClientRect(); return { top: r.top, left: r.left }; })()`);
  ok(below.top >= geo.bottom - 1 && Math.abs(below.left - geo.left) < 5, '↓ 到画面上正下方的卡片');
  await key('ArrowUp');
  ok(await ev(focusedRun) === order[0], '↑ 回到原卡片');

  // Typing filters; focus and text survive an agents re-render.
  await key('r');
  ok(await ev(`document.activeElement === document.querySelector('.ov-filter') && document.querySelector('.ov-filter').value === 'r'`), '在卡片上打字：第一个字进筛选框');
  await key('e'); await key('t'); await key('r');
  await until(`document.querySelectorAll('#overview .ov-card').length === 1 && document.querySelector('#overview .ov-card').dataset.run === 'fix api retries'`, '按标题筛选出 1 张卡片');
  await ev(`__loom.bus.emit('agents')`);
  await sleep(600);
  ok(await ev(`document.activeElement === document.querySelector('.ov-filter') && document.querySelector('.ov-filter').value === 'retr' && document.querySelectorAll('#overview .ov-card').length === 1`), 'agents 事件重画后筛选和焦点都保持');
  await key('Escape');
  ok(await ev(`!document.querySelector('#overview').hidden && document.querySelector('.ov-filter').value === '' && document.querySelectorAll('#overview .ov-card').length === 12`), '第一次 Esc 只清筛选，不关总览');

  // Sort for this opening only.
  await ev(`(() => { const s = document.querySelector('.ov-sort'); s.value = 'context'; s.dispatchEvent(new Event('change')); })()`);
  await until(`document.querySelector('#overview .ov-card')?.dataset.run === 'run-40'`, '按上下文占用：最大的排第一');
  await shot('sort-context');
  ok(await ev(`document.querySelectorAll('#overview .ov-group').length === 1 && document.querySelector('.ov-ws-name').textContent === '按上下文占用'`), '按用量排序时不分工作区');

  // Card menu by keyboard; its Esc closes only the menu.
  await ev(`document.querySelector('#overview .ov-card').focus()`);
  await key('F10', { shift: true });
  await until(`!!document.querySelector('.menu')`, '⇧F10 打开卡片菜单');
  const menu = await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].map((b) => b.textContent.trim())`);
  ok(menu.join('|') === '打开|打断|工作区详情…|无状态|待办|进行中|待审|已完成|关闭终端', `菜单项：${menu.join('、')}（含工作区人工状态）`);
  await key('Escape');
  await until(`!document.querySelector('.menu')`, 'Esc 关闭菜单');
  ok(await ev(`!document.querySelector('#overview').hidden`), '菜单的 Esc 不关总览');

  await key('Escape');
  ok(await ev(`document.querySelector('#overview').hidden`), '再按 Esc 关闭总览');
  ok(await ev(`!document.querySelector('#statusbar [data-key="agents"]')`), '底栏移除全项目统计及其右键入口；总览保留前面验证的全部标为已看功能');
  await ev(`window.loom.command('overview')`);
  ok(await ev(`document.querySelector('.ov-sort').value === 'attention' && document.querySelectorAll('#overview .ov-group').length > 0 && document.querySelector('.ov-ws-name').textContent === 'demo'`), '排序只在本次打开内有效，重开回到按注意力');

  // A digit opens the card.
  const n = await ev(`[...document.querySelectorAll('#overview .ov-card')].findIndex((c) => c.dataset.run === ${JSON.stringify(real.agent.run)}) + 1`);
  ok(n >= 1 && n <= 9, `真实 Agent 在第 ${n} 张`);
  await key(String(n));
  await until(`document.querySelector('#overview').hidden && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(real.id)}`, `按 ${n} 打开该 Agent 并聚焦它的终端`);

  // Hand-started CLIs in two workspaces must both appear, with independent
  // keys, correct logos, and no managed-run actions.
  await until(`__loom.app.workspaces.some((w) => w.id === ${JSON.stringify(other.id)})`, '第二个工作区已同步');
  const manualA = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.api, context: ctx });
  const manualB = await apiPost('/api/terminals', { ws: other.id, cwd: roots.web, context: 'root:' + roots.web });
  for (const [t, process, title] of [[manualA, 'codex', 'manual codex'], [manualB, 'claude', 'manual claude']]) {
    await apiPost(`/__mock/terminals/${t.id}/foreground`, { process, title, state: 'working' });
  }
  await ev(`window.loom.command('overview')`);
  const manualCard = (t) => `document.querySelector('#overview .ov-card[data-run="unmanaged:${t.id}"]')`;
  await until(`${manualCard(manualA)} && ${manualCard(manualB)}`, '总览含全部工作区的两个未托管 Agent');
  ok(await ev(`${manualCard(manualA)}.querySelector('.cli-brand').dataset.cli === 'codex' && ${manualCard(manualB)}.querySelector('.cli-brand').dataset.cli === 'claude'`), '未托管卡片具有独立键和对应品牌图标');
  ok(await ev(`!${manualCard(manualA)}.parentElement.querySelector('.ov-stop') && !${manualCard(manualB)}.parentElement.querySelector('.ov-stop') && ${manualCard(manualB)}.textContent.includes('未托管')`), '未托管标记可见，不显示托管打断按钮');
  await ev(`${manualCard(manualB)}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 400, clientY: 300 }))`);
  await until(`!!document.querySelector('.menu')`, '未托管卡片菜单打开');
  ok(await ev(`![...document.querySelectorAll('.menu [role^="menuitem"]')].some((x) => x.textContent === '打断')`), '未托管菜单没有托管打断动作');
  await key('Escape');
  await ev(`${manualCard(manualB)}.click()`);
  await until(`document.querySelector('#overview').hidden && __loom.app.wsId === ${JSON.stringify(other.id)} && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(manualB.id)}`, '跨工作区未托管卡片直接打开原终端');
  for (const t of [manualA, manualB]) await apiPost(`/api/terminals/${t.id}`, {}, 'DELETE');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify(ctx)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && __loom.app.ui.ctx === ${JSON.stringify(ctx)}`, '回到原工作区');

  // FT32-05 empty wall.
  await ev(`window.__agentsMode = 'empty'`);
  await ev(`window.loom.command('overview')`);
  await until(`!!document.querySelector('#overview .ov-empty button')`, '空态带「新 Agent…」按钮');
  const termsBefore = await ev(`document.querySelectorAll('#center .pane[data-term]').length`);
  await ev(`document.querySelector('#overview .ov-empty button').click()`);
  await until(`!!document.querySelector('.menu')`, '空态按钮打开 ＋ 的 Agent 菜单');
  ok(!(await ev(`document.querySelector('.menu').textContent.includes('新终端')`)), '菜单只列 Agent');
  await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.textContent.includes('Codex')).click()`);
  await until(`document.querySelector('#overview').hidden && document.querySelectorAll('#center .pane[data-term]').length > ${termsBefore}`, '启动后总览让开，新终端可见');
  await ev(`(() => { window.__ctx = __loom.app.ui.ctx; __loom.app.ui.ctx = null; })()`);
  await ev(`window.loom.command('overview')`);
  await until(`document.querySelector('#overview .ov-empty button')?.disabled === true`, '没有当前工作区时按钮置灰');
  await shot('empty-disabled');
  ok((await ev(`document.querySelector('#ov-new-why')?.textContent || ''`)).includes('先在侧栏选一个工作区'), '置灰时写明原因');
  await ev(`__loom.app.ui.ctx = window.__ctx`);
  await key('Escape');

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch { /* ignore */ }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed ? 'E2E（overview nav）失败' : `E2E（overview nav）通过（${results.length} 项断言）`);
  process.exit(failed ? 1 : 0);
}
