#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// End-to-end check of the Agent user-message rail against the real page
// renderer (xterm.js) and an isolated fixture backend:
//   - only native user prompts become ticks; skills/compaction/tool records and
//     assistant output do not; identical text stays two turns by native id
//   - the compact fixed-pitch window is centred, bounded, paged by wheel and
//     keyboard; hover/focus expands exactly one preview without focus theft
//   - a click/Enter scrolls this terminal to the prompt's rendered line and
//     flashes it; identical prompts stay distinct by native id; full-screen
//     and reflowed buffers are handled honestly (no guessed row)
//   - the old 会话记录 pane is gone and its saved leaf is dropped; LD team
//     remains, without duplicated native replies/tool logs
//
//   node web/dev/e2e-agent-rail.mjs [--shots /tmp/loom-agent-rail] [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-agent-rail';
const W = 1440, H = 900;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-agent-rail-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const TOKEN = info.token;
const AUTH = { Authorization: 'Bearer ' + TOKEN, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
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
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
let step = 0;
const results = [];
const numbers = {};
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push('✓ ' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 12000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${String(++step).padStart(2, '0')}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  return file;
}
const KEYS = { Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, Home: 36, End: 35, PageDown: 34, PageUp: 33, Tab: 9 };
async function key(k) {
  const vk = KEYS[k];
  const text = k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  await sleep(120);
}
// prevCommand/nextCommand's key: ⌘↑/⌘↓ on macOS, Ctrl+Shift+↑/↓ elsewhere.
async function navKey(k) {
  const modifiers = (await ev(`/Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent)`)) ? 4 : 2 | 8;
  const vk = KEYS[k];
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await sleep(160);
}
async function move(x, y) { await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y, button: 'none' }); await sleep(220); }
async function clickAt(x, y) {
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount: 1 });
  await sleep(220);
}
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web };
const pane = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
const rail = (id) => `${pane(id)}?.rail`;
const addOut = (id, data) => apiPost(`/__mock/terminals/${id}/output`, { data });
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
const stateExpr = (id) => `(() => { const p = ${pane(id)}; const b = p?.term?.buffer.active; return b ? { type: b.type, baseY: b.baseY, viewportY: b.viewportY, length: b.length, rows: p.term.rows, active: document.activeElement === p.term.textarea, tab: __loom.app.ui.contexts[${JSON.stringify(K.api)}].active } : null; })()`;
const railState = (id) => `(() => { const r = ${rail(id)}; return r ? { state: r.el.dataset.state, ticks: r.el.querySelectorAll('.agent-rail-tick').length, cap: r.cap, hidden: r.el.hidden,
  turns: r.turns.length, shown: r.shown.slice(), windowStart: r.windowStart, focusIndex: r.focusIndex, activeIndex: r.activeIndex, height: r.el.getBoundingClientRect().height,
  label: r.el.getAttribute('aria-label') } : null; })()`;
const viewportText = (id) => `(() => { const p = ${pane(id)}, b = p.term.buffer.active; const out = [];
  for (let y = b.viewportY; y < Math.min(b.length, b.viewportY + p.term.rows); y++) out.push(b.getLine(y)?.translateToString(true) || '');
  return out.join('\\n'); })()`;
const hitCount = `document.querySelectorAll('.xterm-decoration.agent-rail-hit').length`;
const turnList = (id) => `${rail(id)}.turns.map((t) => ({ nativeId: t.nativeId, text: t.text }))`;
const tickInfo = (id, nativeId) => `(() => {
  const r = ${rail(id)}, i = r.turns.findIndex((t) => t.nativeId === ${JSON.stringify(nativeId)});
  const btn = i < 0 ? null : r.tickEls.get(i);
  const b = btn?.getBoundingClientRect();
  return btn ? { index: i, text: r.turns[i].text, locatable: btn.dataset.locatable === '1',
    aria: btn.getAttribute('aria-label'), x: b.left + b.width / 2, y: b.top + b.height / 2 } : null;
})()`;
async function showTurn(id, nativeId) {
  const shown = await ev(`(() => { const r = ${rail(id)}, i = r.turns.findIndex((t) => t.nativeId === ${JSON.stringify(nativeId)});
    if (i < 0) return false; r.windowStart = Math.max(0, Math.min(Math.max(0, r.turns.length - r.cap), i - Math.floor(r.cap / 2))); r.renderTicks(); return true; })()`);
  if (!shown) return null;
  await sleep(80);
  return ev(tickInfo(id, nativeId));
}
// Click the tick and return what the same pane now shows. The click must not
// open a history pane or move input focus; the caller asserts those.
async function clickTurn(id, nativeId) {
  const t = await showTurn(id, nativeId);
  if (!t) return null;
  await clickAt(t.x, t.y);
  await sleep(160);
  const located = await ev(`(() => {
    const p = ${pane(id)}, r = ${rail(id)}, b = p.term.buffer.active;
    const i = r.turns.findIndex((x) => x.nativeId === ${JSON.stringify(nativeId)});
    const row = i < 0 ? null : r.locate(i);
    let next = row === null ? b.length : row + 1;
    while (next < b.length && b.getLine(next)?.isWrapped) next++;
    let nextText = b.getLine(next)?.translateToString(true) || '';
    for (let n = next + 1; n < b.length && b.getLine(n)?.isWrapped; n++) nextText += b.getLine(n)?.translateToString(true) || '';
    return { row, rows: p.term.rows, viewportY: b.viewportY,
      rowText: row === null ? '' : (b.getLine(row)?.translateToString(true) || ''),
      nextText };
  })()`);
  return {
    tick: t,
    ...located,
    visible: await ev(viewportText(id)),
    hits: await ev(hitCount),
    status: await ev(`${rail(id)}.status.textContent`),
    act: await ev(`${rail(id)}.preview.querySelector('.act')?.textContent || ''`),
    panes: await ev(`document.querySelectorAll('.agent-session-pane').length`),
    focus: await ev(`document.activeElement === ${pane(id)}.term.textarea`),
  };
}
async function focusTerm(id) {
  await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(id)}`, '终端获得焦点');
}
async function waitRail(id, count) {
  await until(`${rail(id)} && ${rail(id)}.el.dataset.state === 'available' && ${rail(id)}.turns.length === ${count}`, `rail 显示 ${count} 条用户消息`, 15000);
  await until(`${rail(id)}.el.querySelectorAll('.agent-rail-tick').length > 0`, 'rail 有可见刻度');
}
async function turn(run, text, nativeId, reply = '') {
  return apiPost(`/__mock/agents/${run}/turn`, { text, nativeId, reply });
}
async function say(run, body) { return apiPost(`/__mock/agents/${run}/say`, body); }
function pad(n, w = 3) { return String(n).padStart(w, '0'); }

let failed = null;
let wsId, runA, termA, runB, termB;
try {
  console.log('1. 只有原生用户消息才有刻度；初始没有假 tick');
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools]);
  wsId = ws.id;
  await page.send('Page.navigate', { url: `${BASE}/?t=${TOKEN}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  const a = await ev(`(async () => await __loom.term.newAgent('claude', ${JSON.stringify(roots.api)}))()`);
  termA = a.id;
  runA = (await apiGet(`/api/terminals/${termA}`)).agent.run;
  await until(`!!${rail(termA)} && ${rail(termA)}.visible`, 'Agent 窗格创建 rail');
  await until(`${rail(termA)}.turnsLoaded === true`, 'rail 读取原生用户消息');
  const empty = await ev(`${railState(termA)}`);
  ok(empty.state === 'empty' && empty.ticks === 0 && empty.hidden, '没有用户消息：rail 隐藏、0 个假刻度');
  ok(await ev(`getComputedStyle(${pane(termA)}.host.querySelector('.xterm')).paddingLeft === '4px'`), '终端首列只留 4px，导航轨道也落在这条边距内');
  // Rail metadata can finish before ResizeObserver applies the new layout.
  // Wait for the actual terminal grid to fit, keeping the exact-width assertion.
  await until(`(() => {const p=${pane(termA)};return p.term.cols===p.fit.proposeDimensions().cols;})()`, 'Agent 终端尺寸已追平布局').catch(async error => {
    console.error('WIDTH_FIT_DIAGNOSTIC', JSON.stringify(await ev(`(() => {const p=${pane(termA)};return {cols:p.term.cols,proposed:p.fit.proposeDimensions(),width:p.host.clientWidth,height:p.host.clientHeight,fonts:document.fonts.status,sock:p.sock?.state,syncing:p.syncing};})()`)));
    throw error;
  });
  ok(await ev(`(() => {const p=${pane(termA)};return p.term.cols===p.fit.proposeDimensions().cols;})()`), 'Agent 终端使用容器可容纳的全部列');
  await shot('empty-no-fake-ticks');

  console.log('2. 3 个真实用户输入 + 多段 AI 输出仍是 3 ticks；注入/压缩/工具/assistant 不产生刻度');
  await apiPost(`/api/agents/${runA}/queue`, { text: 'bootstrap task', submit: true });
  await waitRail(termA, 1);
  await until(`(async () => (await (await fetch('/api/agents/${runA}', { headers: ${JSON.stringify(AUTH)} })).json()).members.length > 0)()`, 'mock 团队出现子 Agent');
  await turn(runA, 'first controlled prompt', 't1', 'AI-REPLY-ONE ' + 'detail '.repeat(20));
  await addOut(termA, Array.from({ length: 35 }, (_, i) => `AI-OUTPUT-ONE-${pad(i)} 第一段输出 ${i}`).join('\r\n') + '\r\n');
  await turn(runA, 'second controlled prompt', 't2', 'AI-REPLY-TWO ' + 'detail '.repeat(20));
  await addOut(termA, Array.from({ length: 35 }, (_, i) => `AI-OUTPUT-TWO-${pad(i)} 第二段输出 ${i}`).join('\r\n') + '\r\n');
  await say(runA, { role: 'assistant', text: 'assistant record that must never become a tick' });
  await say(runA, { role: 'user', text: '<command-name>/skill-name</command-name>', nativeId: 'skill-1' });
  await say(runA, { role: 'user', text: 'This session is being continued from a previous conversation', nativeId: 'compact-1', compact: true });
  await say(runA, { role: 'user', text: 'tool result body', nativeId: 'tool-1', tool: true });
  await addOut(termA, Array.from({ length: 20 }, (_, i) => `AI-OUTPUT-THREE-${pad(i)} 第三段输出 ${i}`).join('\r\n') + '\r\n');
  await waitRail(termA, 3);
  const three = await ev(railState(termA));
  const threeTurns = await ev(turnList(termA));
  ok(threeTurns.length === 3 && threeTurns.map((t) => t.text).join('|') === 'bootstrap task|first controlled prompt|second controlled prompt', '只有 3 条真实用户消息；技能/压缩/工具/assistant 均未进入 rail');
  ok(three.ticks === 3 && three.state === 'available', '多段 AI 输出没有增加刻度（仍 3）');
  ok(await ev(`[...${pane(termA)}.el.querySelectorAll('.agent-rail-tick .bar')].every((b) => { const w = Math.round(b.getBoundingClientRect().width); return w >= 1 && w <= 2; })`), '静止时所有刻度都收在 4px 边距内（1–2px）');
  ok(await ev(`(() => { const p=${pane(termA)},left=p.host.querySelector('.xterm-screen').getBoundingClientRect().left; return [...p.el.querySelectorAll('.agent-rail-tick')].every((b) => b.getBoundingClientRect().right <= left + 0.01); })()`), '轨道点击区不覆盖终端首列');
  ok(await ev(`[...${pane(termA)}.el.querySelectorAll('.agent-rail-tick')].every((b) => !b.getAttribute('aria-label').includes('仅预览') && !b.getAttribute('aria-label').includes('暂不支持'))`), '刻度不再声称「仅预览 / 暂不支持跳转」');
  await shot('three-user-turns-only');

  console.log('3. hover/focus 只展开一条；点击把同一个终端滚到该消息并短暂高亮，不抢输入焦点');
  await focusTerm(termA);
  const t1Tick = await showTurn(termA, 't1');
  ok(!!t1Tick && t1Tick.text === 'first controlled prompt', '第一条用户消息存在');
  const inputBefore = await inputLog(termA);
  // Hover populates the shared buffer-revision map at most once per revision,
  // so hovering additional ticks without buffer changes reuses the cache (0 scans).
  const scansBefore = await ev(`__loom.perf.snapshot()['agentrail.scan'] || 0`);
  await move(t1Tick.x, t1Tick.y);
  const scansAfterFirstHover = await ev(`__loom.perf.snapshot()['agentrail.scan'] || 0`);
  const hov = await ev(`(() => { const p = ${pane(termA)}; const bars = [...p.el.querySelectorAll('.agent-rail-tick .bar')]; return {
    on: p.el.querySelectorAll('.agent-rail-tick.on').length,
    longs: bars.filter((b) => b.getBoundingClientRect().width > 2).length,
    preview: !p.rail.preview.hidden, text: p.rail.preview.querySelector('.txt')?.textContent || '',
    act: p.rail.preview.querySelector('.act')?.textContent || '',
    focus: document.activeElement === p.term.textarea,
    locatable: p.el.querySelector('.agent-rail-tick.on')?.dataset.locatable || '',
    aria: p.el.querySelector('.agent-rail-tick.on')?.getAttribute('aria-label') || '',
    point: { x: ${t1Tick.x}, y: ${t1Tick.y}, hit: document.elementFromPoint(${t1Tick.x}, ${t1Tick.y})?.outerHTML.slice(0, 180) || '' },
  }; })()`);
  ok(hov.on === 1 && hov.longs === 1 && hov.preview, `hover 仅一条变长并显示 preview（${JSON.stringify(hov)}）`);
  ok(hov.text === 'first controlled prompt' && hov.act.includes('点击跳到终端') && hov.focus, 'preview 来自原生用户消息、说明点击可跳到终端，且不抢终端焦点');
  ok(hov.locatable === '1' && hov.aria.includes('用户消息') && hov.aria.includes('点击跳到终端') && !hov.aria.includes('会话记录'), '匹配到后 tick 无障碍名称说明可跳到终端');
  const t2SameRev = await showTurn(termA, 't2');
  await move(t2SameRev.x, t2SameRev.y);
  const scansAfterCachedHover = await ev(`__loom.perf.snapshot()['agentrail.scan'] || 0`);
  ok(scansAfterFirstHover <= scansBefore + 1 && scansAfterCachedHover === scansAfterFirstHover,
    `同一缓冲版本内悬停多个刻度共用一次扫描（${scansBefore} → ${scansAfterFirstHover} → ${scansAfterCachedHover}）`);
  await addOut(termA, 'HOVER-OUTPUT-1 after the first hover\r\n');
  await sleep(150);
  const t2Tick = await showTurn(termA, 't2');
  await move(t2Tick.x, t2Tick.y);
  const scansAfterHover = await ev(`__loom.perf.snapshot()['agentrail.scan'] || 0`);
  ok(scansAfterHover <= scansAfterCachedHover + 1, `输出增长后重新悬停最多补扫一次（全量扫描 ${scansAfterCachedHover} → ${scansAfterHover}）`);
  const afterClick = await clickTurn(termA, 't1');
  ok(afterClick.row !== null && afterClick.row >= afterClick.viewportY && afterClick.row < afterClick.viewportY + afterClick.rows,
    '点击后这条消息所在行就在同一个终端的可视区内');
  ok(afterClick.rowText.includes('first controlled prompt') && afterClick.nextText.includes('AI-REPLY-ONE'), '可视的那一行确实渲染的是这条用户消息，下一行是它的回复');
  ok(afterClick.hits >= 1, '跳到的那一行被短暂高亮');
  ok(afterClick.panes === 0 && afterClick.focus, '点击不打开会话记录页、不抢终端输入焦点');
  ok(afterClick.status.includes('已跳到') && await inputLog(termA) === inputBefore, '点击只滚动原终端，不发送 PTY 输入');
  await shot('jump-to-real-terminal-row');

  console.log('4. 重复文本保留两个 native id，并按从底部数的顺序各自跳到自己那一行');
  await turn(runA, 'duplicate prompt', 'dup-1', 'DUP-REPLY-ONE');
  await addOut(termA, Array.from({ length: 20 }, (_, i) => `DUP-FILL-ONE-${pad(i)}`).join('\r\n') + '\r\n');
  await turn(runA, 'duplicate prompt', 'dup-2', 'DUP-REPLY-TWO');
  await addOut(termA, Array.from({ length: 20 }, (_, i) => `DUP-FILL-TWO-${pad(i)}`).join('\r\n') + '\r\n');
  await waitRail(termA, 5);
  const dupTurns = (await ev(turnList(termA))).filter((t) => t.text === 'duplicate prompt');
  ok(dupTurns.length === 2 && dupTurns[0].nativeId !== dupTurns[1].nativeId, '同文本两次保留为两个不同 nativeId 的用户消息');
  const d1 = await clickTurn(termA, 'dup-1');
  ok(d1 && d1.rowText.includes('duplicate prompt') && d1.nextText.includes('DUP-REPLY-ONE'), '较早的同文本消息跳到上方那一次渲染');
  const d2 = await clickTurn(termA, 'dup-2');
  ok(d2 && d2.rowText.includes('duplicate prompt') && d2.nextText.includes('DUP-REPLY-TWO'), '较新的同文本消息跳到下方那一次渲染');
  ok(d1.row !== d2.row, '两个 native id 落在不同的终端行，没有合并成一个位置');
  ok(d1.hits >= 1 && d2.hits >= 1 && d1.panes === 0 && d2.panes === 0, '两次跳转都高亮原行，且不打开会话记录页');
  await shot('duplicate-native-ids-jump-distinct');

  console.log('5. 紧凑中段窗口：固定间距、有界、滚动/键盘分页、窄 pane');
  for (let i = 0; i < 22; i++) {
    await turn(runA, `compact message ${pad(i)} ${'内容'.repeat(12)}`, `c${i}`, `compact reply ${i}`);
    if (i % 6 === 5) await addOut(termA, Array.from({ length: 12 }, (_, j) => `COMPACT-FILL-${pad(i)}-${j}`).join('\r\n') + '\r\n');
  }
  await waitRail(termA, 27);
  const compact = await ev(railState(termA));
  const hostH = await ev(`(() => { const r = ${pane(termA)}.host.getBoundingClientRect(); const rail = ${rail(termA)}.el.getBoundingClientRect(); return { host: r.height, rail: rail.height, top: rail.top, bottom: rail.bottom, hostTop: r.top, hostBottom: r.bottom }; })()`);
  ok(compact.ticks === compact.cap && compact.ticks <= 12 && compact.turns === 27, `紧凑窗口只渲染 ${compact.ticks}/${compact.turns} 条（≤12）`);
  ok(compact.shown[0] > 0 && compact.height < hostH.host * 0.6, `窗口集中在最新消息，rail 高 ${Math.round(compact.height)}px < pane 的 60%`);
  ok(hostH.top > hostH.hostTop + 20 && hostH.bottom < hostH.hostBottom - 20, 'rail 垂直居中，上下都有留白');
  ok(await ev(`(() => { const r = ${rail(termA)}; const ys = r.shown.map((i) => r.tickEls.get(i).getBoundingClientRect().top).sort((a, b) => a - b);
    let gap = Infinity; for (let i = 1; i < ys.length; i++) gap = Math.min(gap, ys[i] - ys[i - 1]); return gap >= 10; })()`), '刻度固定间距 ≥10px，不按 viewport 比例散布');
  const wheelRect = await ev(`(() => { const r = ${rail(termA)}.el.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
  const beforeWheel = (await ev(railState(termA))).shown[0];
  await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', x: wheelRect.x, y: wheelRect.y, deltaX: 0, deltaY: -120 });
  await sleep(200);
  const afterWheel = await ev(railState(termA));
  ok(afterWheel.shown[0] < beforeWheel && afterWheel.ticks === compact.ticks, '滚轮向上分页到更早的紧凑段，刻度数不变');
  await focusTerm(termA);
  await ev(`window.loom.command('focusAgentRail')`);
  await key('Home');
  const homeWin = await ev(railState(termA));
  ok(homeWin.shown[0] === 0 && await ev(`${rail(termA)}.preview.hidden === false`), 'Home 把窗口移到最早消息并显示 preview');
  await key('End');
  const endWin = await ev(railState(termA));
  ok(endWin.shown[endWin.shown.length - 1] === 26, 'End 把窗口移到最新消息');
  await key('ArrowUp');
  ok(await ev(`document.activeElement?.classList.contains('agent-rail-tick') && ${rail(termA)}.el.querySelectorAll('.agent-rail-tick.on').length === 1`), '键盘方向键只聚焦一条');
  await key('Enter');
  const enterState = await ev(`(() => { const p = ${pane(termA)}, b = p.term.buffer.active, out = [];
    for (let y = b.viewportY; y < Math.min(b.length, b.viewportY + p.term.rows); y++) out.push(b.getLine(y)?.translateToString(true) || '');
    return { status: ${rail(termA)}.status.textContent, text: out.join('\\n'), panes: document.querySelectorAll('.agent-session-pane').length,
      focus: document.activeElement === p.term.textarea }; })()`);
  ok(enterState.status.includes('已跳到') && enterState.text.includes('compact message 020'),
    `Enter 跳到这一条用户消息在终端里的行（status=${JSON.stringify(enterState.status)}）`);
  ok(enterState.panes === 0 && enterState.focus, 'Enter 不打开 history，并把输入焦点交回终端');
  await shot('compact-centred-window');

  console.log('5b. 窄 pane：cap 收束、无重叠');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 240, deviceScaleFactor: 1, mobile: false });
  await sleep(600);
  await ev(`__loom.term.splitFocused('v')`);
  const splitB = await until(`(() => { const c = __loom.app.ui.contexts[${JSON.stringify(K.api)}]; const t = c.tabs.find((x) => x.id === c.active); const ks = __loom.term.leafKeysOf(t); return ks.length === 2 && ks.map((k) => k.slice(9)).find((id) => id !== ${JSON.stringify(termA)}); })()`, '竖向拆分出 shell');
  await until(`(() => { const r = ${rail(termA)}; const h = ${pane(termA)}.host.getBoundingClientRect().height; return r.cap >= 1 && r.el.getBoundingClientRect().height <= h; })()`, '窄 pane rail 收束到 pane 内', 5000);
  const narrow = await ev(`(() => { const r = ${rail(termA)}; const host = ${pane(termA)}.host.getBoundingClientRect(); const rr = r.el.getBoundingClientRect();
    const ys = r.shown.map((i) => r.tickEls.get(i).getBoundingClientRect().top).sort((a, b) => a - b); let gap = Infinity;
    for (let i = 1; i < ys.length; i++) gap = Math.min(gap, ys[i] - ys[i - 1]);
    return { cap: r.cap, ticks: ys.length, gap, rail: rr.height, host: host.height }; })()`);
  ok(narrow.cap < 12 && narrow.ticks === narrow.cap && (narrow.ticks === 1 || narrow.gap >= 10) && narrow.rail <= narrow.host, `窄 pane cap=${narrow.cap}、间距 ${narrow.gap?.toFixed?.(1)}px、rail ${Math.round(narrow.rail)}/${Math.round(narrow.host)}px`);
  await ev(`__loom.term.closePane(${JSON.stringify('terminal:' + splitB)}, { ask: false })`);
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  await sleep(700);
  await waitRail(termA, 27);

  console.log('6. reflow 后仍跳到正确行；alternate buffer 明确说不在回滚里');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1160, height: 720, deviceScaleFactor: 1, mobile: false });
  await sleep(700);
  const afterResize = await clickTurn(termA, 'c21');
  ok(afterResize.rowText.includes('compact message 021') && afterResize.row >= afterResize.viewportY && afterResize.row < afterResize.viewportY + afterResize.rows,
    '宽度改变、缓冲区重排后，点击仍落到这条消息重新换行后的那一行');
  ok(afterResize.hits >= 1 && afterResize.panes === 0, 'reflow 后仍高亮原行且不打开 history');
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  await sleep(500);
  await ev(`${pane(termA)}.term.scrollToBottom()`);
  await addOut(termA, `\x1b[?1049h\x1b[H\x1b[2JALT-SCREEN-ONLY\r\n`);
  await until(`${stateExpr(termA)}.type === 'alternate'`, '进入 alternate buffer');
  await sleep(250);
  const altBefore = await ev(stateExpr(termA));
  const alt = await clickTurn(termA, 'c21');
  const altAfter = await ev(`({ type: (${stateExpr(termA)}).type, y: (${stateExpr(termA)}).viewportY })`);
  ok(alt.row === null && altAfter.type === 'alternate' && altAfter.y === altBefore.viewportY, 'alternate 下没有可匹配的回滚行，点击不滚动');
  ok(alt.status.includes('全屏界面') && alt.act.includes('全屏界面') && alt.panes === 0,
    'alternate 下明确说明终端当前是全屏界面、无法定位，只保留预览，不打开 history');
  await addOut(termA, '\x1b[?1049l');
  await until(`${stateExpr(termA)}.type === 'normal'`, '回到 normal buffer');
  await shot('reflow-jump-and-alt-not-found');

  console.log('A3-4. 键盘焦点在刻度上时会话重载：焦点留在同一个刻度上，不变的重载不改 DOM');
  {
    await focusTerm(termA);
    await ev(`window.loom.command('focusAgentRail')`);
    await key('End');
    await key('ArrowUp');
    const n0 = await ev(`${rail(termA)}.turns.length`);
    const was = await ev(`(() => { const r = ${rail(termA)}, t = document.activeElement; window.__ft = t; window.__ftFocus = 0;
      t.addEventListener('focus', () => window.__ftFocus++); return t.classList.contains('agent-rail-tick') ? t.dataset.nativeId : null; })()`);
    ok(!!was, `键盘聚焦到刻度 ${was}`);
    await turn(runA, 'a3 reload while focused', 'a3-focus', 'A3-REPLY');
    await ev(`(() => { const r = ${rail(termA)}; r.turnsStale = true; r.loadTurns(); })()`);
    await waitRail(termA, n0 + 1);
    const kept = await ev(`(() => { const t = window.__ft; return { same: document.activeElement === t && t.isConnected, id: t.dataset.nativeId,
      ticks: ${rail(termA)}.el.querySelectorAll('.agent-rail-tick[data-native-id="a3-focus"]').length, refocus: window.__ftFocus }; })()`);
    ok(kept.same && kept.id === was && kept.ticks === 1 && kept.refocus === 0, `重载带来新消息后，焦点仍在同一个刻度节点上（${kept.id}，重新聚焦 ${kept.refocus} 次）`);
    const recs = await ev(`(async () => { const r = ${rail(termA)}; const out = []; const mo = new MutationObserver((rs) => out.push(...rs));
      mo.observe(r.el, { childList: true, attributes: true, subtree: true, characterData: true });
      r.turnsStale = true; await r.loadTurns(); mo.disconnect(); return out.map((x) => x.type + ':' + (x.attributeName || x.target.className || x.target.nodeName)); })()`);
    ok(recs.length === 0 && await ev(`document.activeElement === window.__ft`), `转录本没变的重载不改刻度的 DOM（变更：${recs.join(',') || '无'}）`);
    await focusTerm(termA);
  }

  console.log('7. 页面重载：原生用户消息与各 nativeId 恢复；旧 history leaf 被清理');
  const expectedTurns = (await ev(turnList(termA))).length;
  await ev(`(async () => {
    const c = __loom.app.ui.contexts[${JSON.stringify(K.api)}];
    const id = ${JSON.stringify(runA)} + '@history';
    c.tabs.push({ id: 'tab-agent-session-' + id, tree: { k: 'agent-session', id, run: ${JSON.stringify(runA)}, view: 'history' }, focus: 'agent-session:' + id });
    const s = await import('/js/state.js'); s.saveUiNow();
  })()`);
  await page.send('Page.navigate', { url: `${BASE}/?t=${TOKEN}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面重载完成');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(termA)})?.rail`, '重载后同一 Agent 终端恢复');
  await until(`${rail(termA)}.turnsLoaded === true && ${rail(termA)}.turns.length === ${expectedTurns}`, '重载后恢复全部原生用户消息', 20000);
  await waitRail(termA, expectedTurns);
  const reloadState = await ev(`({ history: document.querySelectorAll('.agent-session-pane[data-view="history"]').length,
    saved: (() => { try { const u = JSON.parse(localStorage.getItem('loom.ws.self.' + __loom.app.wsId)); return JSON.stringify(u).includes('@history'); } catch { return null; } })(),
    dupes: ${rail(termA)}.turns.filter((t) => t.text === 'duplicate prompt').map((t) => t.nativeId) })`);
  ok(reloadState.history === 0 && reloadState.saved === false, '旧保存布局里的 history leaf 经 restore 清理，不再出现');
  ok(reloadState.dupes.length === 2 && reloadState.dupes[0] !== reloadState.dupes[1], '重载后重复文本仍是两个不同 nativeId');
  await shot('reload-native-ids-preview-only');

  console.log('7b. 慢旧响应期间的新 revision：旧响应落地后自动合并再读，无需额外事件/resize');
  const beforeSlow = await ev(`${rail(termA)}.turns.length`);
  await ev(`(() => {
    window.__railOld = { held: false, released: false, release: null };
    window.__railRealFetch = window.fetch;
    window.fetch = async (u, o) => {
      const p = String(u);
      if (new URL(p, location.origin).pathname === '/api/terminals/' + ${JSON.stringify(termA)} + '/user-turns' && (!o || !o.method || o.method === 'GET') && !window.__railOld.released) {
        const r = await window.__railRealFetch(u, o);
        const j = await r.json();
        window.__railOld.held = true;
        await new Promise((res) => { window.__railOld.release = res; });
        window.__railOld.released = true;
        return new Response(JSON.stringify(j), { status: 200, headers: { 'Content-Type': 'application/json' } });
      }
      return window.__railRealFetch(u, o);
    };
    const r = ${rail(termA)};
    r.turnsStale = true;
    r.windowStart = null;
    r.scheduleLoad(0);
  })()`);
  await until(`window.__railOld?.held === true`, '旧 userTurns 响应已挂起');
  await turn(runA, 'slow response new turn', 'slow-new', 'SLOW-NEW-REPLY');
  await sleep(150); // let the new revision event reach the loading rail
  await ev(`window.__railOld.release()`);
  await until(`${rail(termA)}.turns.some((t) => t.nativeId === 'slow-new')`, '释放旧响应后自动再读并显示新 turn', 10000);
  await ev(`window.fetch = window.__railRealFetch`);
  const slowCount = await ev(`${rail(termA)}.turns.length`);
  ok(slowCount === beforeSlow + 1, `慢旧响应落地后自动合并读取（${beforeSlow}→${slowCount}），未依赖额外事件或 resize`);
  await shot('slow-response-auto-refetch');

  console.log('7c. LRU release 时 rail 丢掉 termRef、hooks 和定位缓存');
  const detached = await ev(`(() => { const r = ${rail(termA)}; r.locate(0);
    r.releaseTerm(); return { ref: r.termRef, hooks: r.termHooks.length, map: r.rowByTurn.size, key: r.locateKey }; })()`);
  ok(detached.ref === null && detached.hooks === 0 && detached.map === 0 && detached.key === '', 'releaseTerm 释放了对已销毁 xterm 和回滚缓存的引用');
  const reattached = await ev(`(() => { const r = ${rail(termA)}; r.locate(0); return { term: !!r.termRef, hooks: r.termHooks.length }; })()`);
  ok(reattached.term && reattached.hooks === 5, '再次定位时重新挂上 onWriteParsed/onResize/onBufferChange/onScroll/onData');

  console.log('7d. 转录本换了而缓冲区没变：定位不复用旧转录本的缓存（BH-NEXT-03）');
  // The transcript reloads with t1 under a new native id while the terminal
  // buffer stays exactly as it was. A cache keyed only by the buffer state
  // would still answer from the old map, which has no entry for the new id.
  const before03 = await ev(`(() => { const r = ${rail(termA)}; r.locateAll();
    return { key: r.locateKey, row: r.rowByTurn.get('t1') ?? null, seq: r.writeSeq }; })()`);
  ok(before03.row !== null && before03.key !== '', `旧转录本的定位缓存已建立（t1 在第 ${before03.row} 行）`);
  await ev(`(() => {
    window.__railRealFetch = window.fetch;
    window.fetch = async (u, o) => {
      const r = await window.__railRealFetch(u, o);
      if (new URL(String(u), location.origin).pathname !== '/api/terminals/' + ${JSON.stringify(termA)} + '/user-turns' || (o?.method && o.method !== 'GET')) return r;
      const j = await r.json();
      j.userTurns = (j.userTurns || []).map((t) => (t.nativeId === 't1' ? { ...t, nativeId: 't1-reloaded' } : t));
      return new Response(JSON.stringify(j), { status: 200, headers: { 'Content-Type': 'application/json' } });
    };
    const r = ${rail(termA)};
    r.turnsStale = true;
    r.scheduleLoad(0);
  })()`);
  await until(`${rail(termA)}.turns.some((t) => t.nativeId === 't1-reloaded')`, '转录本以新 nativeId 重新读入');
  const after03 = await ev(`(() => { const r = ${rail(termA)}; const i = r.turns.findIndex((t) => t.nativeId === 't1-reloaded');
    return { seq: r.writeSeq, staleKey: r.locateKey === ${JSON.stringify(before03.key)}, one: r.locateOne(i), all: r.locate(i) }; })()`);
  ok(after03.seq === before03.seq && after03.staleKey, '前提成立：重新读入期间终端缓冲区没有任何写入，旧缓存键仍在');
  ok(after03.one === before03.row && after03.all === before03.row,
    `新转录本的悬停与点击都定位到同一行（locateOne=${after03.one}，locate=${after03.all}，应为 ${before03.row}）`);
  await ev(`(() => { window.fetch = window.__railRealFetch; const r = ${rail(termA)}; r.turnsStale = true; r.scheduleLoad(0); })()`);
  await until(`${rail(termA)}.turns.some((t) => t.nativeId === 't1')`, '恢复真实转录本');

  console.log('7e. Argo 自动续跑的「继续」是灰色小标签，不是用户消息（FT50-01）');
  // The server marks the turn from the run's record (by: 'argo'); the page
  // must render that mark in the rail and the drawer, in a real browser.
  await ev(`(() => {
    window.__railRealFetch = window.fetch;
    window.fetch = async (u, o) => {
      const r = await window.__railRealFetch(u, o);
      const path = new URL(String(u), location.origin).pathname;
      if (o?.method && o.method !== 'GET') return r;
      if (path === '/api/terminals/' + ${JSON.stringify(termA)} + '/user-turns') {
        const j = await r.json();
        j.userTurns = (j.userTurns || []).map((t) => (t.nativeId === 't2' ? { ...t, by: 'argo', reason: 'error_resume', error: 'API Error: 503 Service Unavailable' } : t));
        return new Response(JSON.stringify(j), { status: 200, headers: { 'Content-Type': 'application/json' } });
      }
      if (path === '/api/agents/' + ${JSON.stringify(runA)}) {
        const j = await r.json();
        j.autoInputs = [{ at: new Date().toISOString(), text: '继续', reason: 'error_resume', error: 'API Error: 503 Service Unavailable' }];
        j.autoInputCount = 51; // BG87-01: the view carries the newest records and the count of all
        return new Response(JSON.stringify(j), { status: 200, headers: { 'Content-Type': 'application/json' } });
      }
      return r;
    };
    const r = ${rail(termA)};
    r.turnsStale = true;
    r.scheduleLoad(0);
  })()`);
  await until(`${rail(termA)}.turns.some((t) => t.nativeId === 't2' && t.by === 'argo')`, 'rail 读到 by:argo 标记');
  const argoTick = await showTurn(termA, 't2');
  ok(argoTick && argoTick.aria.startsWith('Argo 自动续跑 · 因 503（不是你发的）'), `自动续跑刻度的读屏文字不说「用户消息」（${argoTick?.aria}）`);
  ok(await ev(`${rail(termA)}.tickEls.get(${argoTick.index}).classList.contains('argo') && Math.round(${rail(termA)}.tickEls.get(${argoTick.index}).querySelector('.bar').getBoundingClientRect().width) === 1`), '自动续跑刻度是 1px 灰色短刻度');
  await move(argoTick.x, argoTick.y);
  const argoPreview = await ev(`(() => { const p = ${rail(termA)}.preview; const tag = p.querySelector('.argo-tag'); return { hidden: p.hidden, tag: tag?.textContent || '', text: p.querySelector('.txt')?.textContent || '' }; })()`);
  ok(!argoPreview.hidden && argoPreview.tag === 'Argo 自动续跑 · 因 503' && argoPreview.text === argoPreview.tag, `悬停预览只显示灰色标签，不显示成用户原话（${argoPreview.text}）`);
  const argoJump = await clickTurn(termA, 't2');
  ok(argoJump && argoJump.rowText.includes('second controlled prompt'), '点击仍跳到终端里的那一行');
  await shot('argo-continue-rail');
  await ev(`${pane(termA)}.moreBtn.click()`);
  await until(`!!document.querySelector('#overlays .menu')`, '会话操作菜单打开');
  await ev(`[...document.querySelectorAll('#overlays .menu button')].find((b) => /子任务|团队/.test(b.textContent))?.click()`);
  await until(`document.querySelector('.agent-session-pane .dc-auto')?.textContent === 'Argo 替你续跑过 51 次'`, '抽屉显示全部次数「Argo 替你续跑过 51 次」');
  ok(await ev(`(() => { const b = document.querySelector('.agent-session-pane .dc-auto'); return b.getAttribute('aria-expanded') === 'false' && b.nextElementSibling.hidden; })()`), '记录默认收起');
  await ev(`document.querySelector('.agent-session-pane .dc-auto').click()`);
  const records = await ev(`(() => { const b = document.querySelector('.agent-session-pane .dc-auto'); return { open: b.getAttribute('aria-expanded'), rows: [...b.nextElementSibling.querySelectorAll('li')].map((li) => li.textContent) }; })()`);
  ok(records.open === 'true' && records.rows.length === 2 && /^\d\d:\d\dArgo 自动续跑 · 因 503$/.test(records.rows[0]), `点开是续跑记录（${records.rows[0]}）`);
  ok(records.rows[1] === '只列出最近 1 次', `只带了最近几条时写明（${records.rows[1]}）`);
  await shot('argo-continue-drawer');
  await ev(`__loom.term.closePane(document.querySelector('.agent-session-pane').dataset.pane)`);
  await until(`!document.querySelector('.agent-session-pane')`, '关闭会话信息');
  await ev(`(() => { window.fetch = window.__railRealFetch; const r = ${rail(termA)}; r.turnsStale = true; r.scheduleLoad(0); })()`);
  await until(`${rail(termA)}.turns.every((t) => !t.by)`, '恢复真实转录本');

  console.log('8. 团队入口仍在；会话信息不复制原生回复/skill/工具日志');
  const memberCount = (await apiGet(`/api/agents/${runA}`)).members.length;
  ok(memberCount > 0, 'LD 团队/子任务仍有真实成员');
  await apiPost(`/__mock/agents/${runA}/env`, { env: { summary: '少了：GOPATH；不同：PATH（少了 /home/u/go/bin）', missing: ['GOPATH'], changed: [{ key: 'PATH', detail: '少了 /home/u/go/bin' }] } });
  await ev(`${pane(termA)}.moreBtn.click()`);
  await until(`!!document.querySelector('#overlays .menu')`, '会话操作菜单打开');
  const menuText = await ev(`document.querySelector('#overlays .menu')?.textContent || ''`);
  ok(!menuText.includes('会话记录'), '终端菜单不再有「会话记录」入口');
  ok(menuText.includes('子任务') || menuText.includes('团队'), '团队/子任务入口保留');
  const teamLabel = menuText.includes('子任务') ? '子任务' : '团队';
  await ev(`[...document.querySelectorAll('#overlays .menu button')].find((b) => b.textContent.includes(${JSON.stringify(teamLabel)}))?.click()`);
  await until(`!!document.querySelector('.agent-session-pane')`, '团队/会话信息标签打开');
  // FT64-04: the launch's environment against the login shell, one line that opens into the list.
  await until(`document.querySelector('.agent-session-pane details.dr-env summary')?.textContent === '环境与登录 shell 不同：少了：GOPATH；不同：PATH（少了 /home/u/go/bin）'`, '会话信息有环境差异一行', 8000);
  ok(await ev(`[...document.querySelectorAll('.agent-session-pane details.dr-env li')].map((l) => l.textContent).join('|') === '少了 GOPATH（登录 shell 里有，这个 Agent 没有）|不同 PATH：少了 /home/u/go/bin'`), '展开后逐项列出，可复制');
  await sleep(300);
  const teamPane = await ev(`(() => { const p = document.querySelector('.agent-session-pane'); return p ? { timeline: p.querySelectorAll('.timeline,.tl-msg,.tl-step').length, history: p.dataset.view } : null; })()`);
  ok(teamPane && teamPane.history === 'team' && teamPane.timeline === 0, '团队 pane 不渲染原生回复/timeline/工具日志');
  // FT150-01: the CLI's switch to a fallback model shows here until the primary answers again.
  await apiPost(`/__mock/agents/${runA}/fallback`, { fallback: { from: 'opus', to: 'sonnet', trigger: 'overloaded', at: new Date().toISOString() } });
  await until(`document.querySelector('.agent-session-pane .dr-fallback')?.textContent.includes('已改用备用模型 sonnet（opus 过载）')`, '会话信息显示已改用备用模型');
  await apiPost(`/__mock/agents/${runA}/fallback`, { fallback: null });
  await until(`!document.querySelector('.agent-session-pane .dr-fallback')`, '主模型恢复后这一行消失');
  await ev(`__loom.term.closePane(document.querySelector('.agent-session-pane').dataset.pane)`);
  await until(`!document.querySelector('.agent-session-pane')`, '关闭团队 pane');
  await shot('team-pane-retained');

  console.log('9. Codex Agent 隔离：自己的用户消息也能跳，互不串台');
  const b = await ev(`(async () => await __loom.term.newAgent('codex', ${JSON.stringify(roots.api)}))()`);
  termB = b.id;
  runB = (await apiGet(`/api/terminals/${termB}`)).agent.run;
  await until(`!!${rail(termB)} && ${rail(termB)}.visible`, 'Codex rail 可见');
  await turn(runB, 'codex first prompt', 'codex-1', 'CODEX-REPLY-ONE');
  await turn(runB, 'codex second prompt', 'codex-2', 'CODEX-REPLY-TWO');
  await addOut(termB, Array.from({ length: 40 }, (_, i) => `CODEX-FILL-${pad(i)} 第二个 Agent 输出 ${i}`).join('\r\n') + '\r\n');
  await waitRail(termB, 2);
  const codexTurns = await ev(turnList(termB));
  ok(codexTurns.length === 2, 'Codex 自己的两条用户消息保留');
  await focusTerm(termB);
  const cb1 = await clickTurn(termB, 'codex-1');
  ok(cb1 && cb1.rowText.includes('codex first prompt') && cb1.nextText.includes('CODEX-REPLY-ONE'), 'Codex 点击跳到它自己终端里的那一行');
  ok(cb1.panes === 0 && cb1.focus, 'Codex 点击不打开 history、不抢输入焦点');
  await focusTerm(termA);
  const aStill = await clickTurn(termA, 't1');
  ok(aStill && aStill.rowText.includes('first controlled prompt'), 'Codex 操作不改变 Claude Agent 的 rail 定位');
  await shot('codex-user-rail-jump');

  console.log('9b. FT2-04 Agent 窗格里 ⌘↑/⌘↓ 跳上一条/下一条用户消息，最后一条之后回底部');
  await addOut(termB, Array.from({ length: 60 }, (_, i) => `CODEX-MORE-${pad(i)} 回滚 ${i}`).join('\r\n') + '\r\n');
  await focusTerm(termB);
  await ev(`${pane(termB)}.term.scrollToBottom()`);
  await sleep(100);
  const toasts = `[...document.querySelectorAll('.toast')].map((t) => (t.querySelector('.toast-text') || t).textContent)`;
  // Which turn's row is the top row of the viewport, and is it flashed.
  const atTop = (id) => ev(`(() => { const p = ${pane(id)}, r = ${rail(id)}, b = p.term.buffer.active; r.locateAll();
    const hit = r.turns.find((t) => r.rowByTurn.get(t.nativeId) === b.viewportY);
    return { top: hit?.nativeId || null, bottom: b.viewportY === b.baseY, hits: ${hitCount}, status: r.status.textContent }; })()`);
  const inputBeforeNav = await inputLog(termB);
  await ev(`${rail(termB)}.announce('')`);
  await navKey('ArrowUp');
  const up1 = await atTop(termB);
  ok(up1.top === 'codex-2' && up1.hits >= 1 && up1.status.includes('已跳到'), `从底部按上一问：跳到最近一条用户消息并高亮（${JSON.stringify(up1)}）`);
  await navKey('ArrowUp');
  ok((await atTop(termB)).top === 'codex-1', '再按：跳到更早的一条');
  await navKey('ArrowUp');
  ok((await atTop(termB)).top === 'codex-1' && (await ev(toasts)).includes('已经是第一条用户消息'), '到第一条再按：原地不动并提示');
  await navKey('ArrowDown');
  ok((await atTop(termB)).top === 'codex-2', '下一问：跳到下一条用户消息');
  await navKey('ArrowDown');
  ok((await atTop(termB)).bottom, '最后一条之后再按下一问：回到底部');
  ok(await inputLog(termB) === inputBeforeNav && await ev(`document.activeElement === ${pane(termB)}.term.textarea`), '跳转不往 PTY 写输入、输入焦点仍在终端');
  await addOut(termB, `\x1b[?1049h\x1b[H\x1b[2JCODEX-FULLSCREEN\r\n`);
  await until(`${stateExpr(termB)}.type === 'alternate'`, 'Codex 进入全屏界面');
  await navKey('ArrowUp');
  ok((await ev(toasts)).includes('终端当前是全屏界面，无法定位这条消息'), '全屏界面下按上一问：沿用 rail 的提示，不猜行');
  await addOut(termB, '\x1b[?1049l');
  await until(`${stateExpr(termB)}.type === 'normal'`, 'Codex 回到 normal buffer');

  console.log('9c. FT2-05 打开做完待看的 Agent：最后一条用户消息在可视区之上时给「↑ 从本轮开头读」');
  // Real Claude Code and Codex turn on focus reporting at start (CSI ?1004h,
  // probed in a PTY): focusing the pane then sends CSI I, which is not input.
  await addOut(termB, '\x1b[?1004h');
  await turn(runB, 'codex long question', 'codex-3', 'CODEX-LONG-ANSWER');
  await addOut(termB, Array.from({ length: 80 }, (_, i) => `CODEX-LONG-${pad(i)} 长回答 ${i}`).join('\r\n') + '\r\n');
  await waitRail(termB, 3);
  const hint = (id) => `${pane(id)}.el.querySelector('.agent-read-hint')`;
  const hintShown = (id) => `(() => { const b = ${hint(id)}; return !!b && b.checkVisibility(); })()`;
  // Leave the Agent (another tab), let it finish unseen, come back.
  const reopenDone = async () => {
    await focusTerm(termA);
    await until(`!${rail(termB)}.visible`, 'Codex 窗格不在屏幕上');
    await apiPost(`/__mock/agents/${runB}/state`, { state: 'working' });
    await until(`__loom.app.agents.get(${JSON.stringify(runB)})?.state === 'working'`, '卡片在工作');
    await apiPost(`/__mock/agents/${runB}/state`, { state: 'done' });
    await until(`(() => { const a = __loom.app.agents.get(${JSON.stringify(runB)}); return a?.state === 'done' && a.unread === true; })()`, '卡片做完且未读');
    await focusTerm(termB);
    await until(`${rail(termB)}.visible`, 'Codex 窗格回到屏幕上');
  };
  await ev(`${pane(termB)}.term.scrollToBottom()`);
  await reopenDone();
  await until(hintShown(termB), '出现「从本轮开头读」');
  const hintState = await ev(`(() => { const b = ${hint(termB)}.getBoundingClientRect(), p = ${pane(termB)}.host.getBoundingClientRect();
    return { text: ${hint(termB)}.textContent, right: p.right - b.right, bottom: p.bottom - b.bottom }; })()`);
  ok(hintState.text === '↑ 从本轮开头读' && hintState.right >= 0 && hintState.right < 40 && hintState.bottom >= 0 && hintState.bottom < 40, `按钮在窗格右下角（${JSON.stringify(hintState)}）`);
  ok((await atTop(termB)).bottom, '只是提示：画面仍停在底部，没有自动滚动');
  await ev(`document.querySelectorAll('.toast').forEach((t) => t.remove())`); // earlier steps' toasts sit in the same corner
  await shot('read-from-turn-start-hint');
  // Focus leaves the pane and comes back: the CLI gets CSI O / CSI I, the hint stays.
  const inputBeforeFocus = (await inputLog(termB)).length;
  await ev(`document.querySelector('.sb-search input').focus()`);
  await focusTerm(termB);
  await sleep(200);
  const focusInput = (await inputLog(termB)).slice(inputBeforeFocus);
  ok(focusInput.includes('\x1b[I') && await ev(hintShown(termB)), `焦点离开再回来（终端收到 ${JSON.stringify(focusInput)}）：提示还在`);
  await ev(`${hint(termB)}.click()`);
  await sleep(160);
  const clicked = await atTop(termB);
  ok(clicked.top === 'codex-3' && clicked.hits >= 1 && !(await ev(hintShown(termB))), `点击后跳到本轮开头并高亮，按钮消失（${JSON.stringify(clicked)}）`);
  ok(await ev(`document.activeElement === ${pane(termB)}.term.textarea`), '点击不抢终端输入焦点');
  for (const [how, act] of [
    ['⌘↑', async () => { await navKey('ArrowUp'); }],
    ['滚动', async () => { const r = await ev(`(() => { const b = ${pane(termB)}.host.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
      await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', x: r.x, y: r.y, deltaX: 0, deltaY: -120 }); await sleep(200); }],
    ['输入', async () => { await page.send('Input.insertText', { text: 'x' }); await sleep(200); }],
  ]) {
    await ev(`${pane(termB)}.term.scrollToBottom()`);
    await reopenDone();
    await until(hintShown(termB), `${how}前出现提示`);
    await act();
    ok(!(await ev(hintShown(termB))), `${how}之后提示消失`);
    if (how === '⌘↑') ok((await atTop(termB)).top === 'codex-3', '⌘↑ 跳到的正是本轮开头');
  }
  // The turn leaves the buffer between showing the hint and the click.
  await ev(`${pane(termB)}.term.scrollToBottom()`);
  await reopenDone();
  await until(hintShown(termB), '清屏前出现提示');
  await addOut(termB, '\x1b[3J\x1b[H\x1b[2JCODEX-AFTER-CLEAR\r\n');
  await until(`(() => { const b = ${pane(termB)}.term.buffer.active; return b.length <= ${pane(termB)}.term.rows; })()`, '回滚被清空');
  await ev(`${hint(termB)}.click()`);
  await sleep(160);
  const cleared = await atTop(termB);
  ok(cleared.status === '这条用户消息已不在终端的回滚记录中' && cleared.bottom && !(await ev(hintShown(termB))), `点击时那条消息已不在：沿用 rail 提示，不滚动（${JSON.stringify(cleared)}）`);
  await turn(runB, 'codex after clear', 'codex-4', 'CODEX-AFTER');
  await addOut(termB, Array.from({ length: 80 }, (_, i) => `CODEX-AFTER-${pad(i)}`).join('\r\n') + '\r\n');
  await waitRail(termB, 4);
  // The transcript already has the newest message when the Agent is opened;
  // its echo reaches the terminal a moment later (a replay still streaming).
  await ev(`${pane(termB)}.term.scrollToBottom()`);
  await say(runB, { role: 'user', text: 'codex late echo', nativeId: 'codex-5' });
  await reopenDone();
  await until(`${rail(termB)}.turns.some((t) => t.nativeId === 'codex-5')`, 'rail 先读到新消息');
  ok(!(await ev(hintShown(termB))), '终端里还没有这条消息时不提示');
  await addOut(termB, '\r\n\x1b[35m❯\x1b[0m codex late echo\r\n' + Array.from({ length: 80 }, (_, i) => `CODEX-LATE-${pad(i)}`).join('\r\n') + '\r\n');
  await until(hintShown(termB), '回放到了之后出现提示');
  await ev(`${hint(termB)}.click()`);
  await sleep(160);
  ok((await atTop(termB)).top === 'codex-5', '晚到的那一条就是本轮开头');
  await ev(`${pane(termB)}.term.scrollToBottom()`);
  await reopenDone();
  await until(hintShown(termB), '再次出现提示');
  await apiPost(`/api/agents/${runB}/seen`, {});
  await focusTerm(termA);
  await until(`!${rail(termB)}.visible`, 'Codex 窗格不在屏幕上');
  ok(!(await ev(hintShown(termB))), '离开窗格时提示一起收起');
  await until(`__loom.app.agents.get(${JSON.stringify(runB)})?.unread === false`, '卡片已读');
  await focusTerm(termB);
  await sleep(600);
  ok(!(await ev(hintShown(termB))), '已读的 Agent 再打开不提示');

  console.log('10. 首次读取失败不自动重试；失败期间的新 revision 至多补读一次');
  await ev(`(() => {
    const r = ${rail(termB)};
    r.turns = []; r.turnsLoaded = false; r.turnsStale = true; r.reloadAfterLoad = false;
    r.loading = false; clearTimeout(r.loadTimer); r.loadTimer = null;
    window.__railRealFetch = window.fetch;
    window.__failReads = 0;
    window.fetch = async (u, o) => {
      if (new URL(String(u), location.origin).pathname === '/api/terminals/' + r.pane.id + '/user-turns') { window.__failReads++; throw new TypeError('offline'); }
      return window.__railRealFetch(u, o);
    };
    window.__failLoad = r.loadTurns();
  })()`);
  await until(`window.__failReads === 1`, '首次失败请求完成');
  await sleep(300);
  const firstFailure = await ev(`(() => { const r = ${rail(termB)}; return { reads: window.__failReads, stale: r.turnsStale, timer: r.loadTimer, loading: r.loading }; })()`);
  ok(firstFailure.reads === 1 && firstFailure.stale === true && firstFailure.timer === null && firstFailure.loading === false,
    `首次 GET 连续失败只读一次，不产生 0ms 自激循环（${JSON.stringify(firstFailure)}）`);
  await ev(`(() => {
    const r = ${rail(termB)};
    window.__failReads = 0;
    window.__failReject = null;
    window.fetch = (u, o) => {
      if (new URL(String(u), location.origin).pathname === '/api/terminals/' + r.pane.id + '/user-turns') return new Promise((_, reject) => { window.__failReads++; window.__failReject = reject; });
      return window.__railRealFetch(u, o);
    };
    r.turnsStale = true;
    window.__failLoad = r.loadTurns();
  })()`);
  await until(`window.__failReads === 1 && typeof window.__failReject === 'function'`, '失败请求已挂起');
  await ev(`(() => { const r = ${rail(termB)}; r.onAgentEvent({ ws: r.ws, run: r.run, revision: 'dirty-revision' }); window.__failReject(new TypeError('offline during dirty')); })()`);
  await until(`window.__failReads === 2 && typeof window.__failReject === 'function'`, 'dirty revision 只触发一次补读');
  await ev(`window.__failReject(new TypeError('offline retry'))`);
  await sleep(300);
  const dirtyFailure = await ev(`(() => { const r = ${rail(termB)}; return { reads: window.__failReads, stale: r.turnsStale, timer: r.loadTimer, loading: r.loading, reload: r.reloadAfterLoad }; })()`);
  ok(dirtyFailure.reads === 2 && dirtyFailure.stale === true && dirtyFailure.timer === null && dirtyFailure.loading === false && dirtyFailure.reload === false,
    '失败期间的新 revision 仅补读一次；补读再失败后停下等待新外部触发');
  await ev(`window.fetch = window.__railRealFetch`);
  await shot('first-load-failure-bounded');

  console.log('FT164-01. 长消息：预览里「复制全文」「放进输入框」，键盘 C / I 同样可用，找不到原话的格子也能用');
  {
    const long = Array.from({ length: 40 }, (_, i) => `派活说明第 ${i + 1} 行：只改 handler，别动 proto`).join('\n');
    await focusTerm(termA);
    const n0 = await ev(`${rail(termA)}.turns.length`);
    await turn(runA, long, 'long-1', 'LONG-REPLY');
    await ev(`(() => { const r = ${rail(termA)}; r.turnsStale = true; r.loadTurns(); })()`); // step 10 left its reads paused
    await waitRail(termA, n0 + 1);
    // Whether or not its row is still in the terminal, the whole message is
    // on the page.
    await page.send('Browser.grantPermissions', { origin: BASE, permissions: ['clipboardReadWrite', 'clipboardSanitizedWrite'] });
    const lt = await showTurn(termA, 'long-1');
    await move(W / 2, H / 2);
    await move(lt.x, lt.y);
    await until(`!${rail(termA)}.preview.hidden`, 'long message preview');
    const pv = await ev(`(() => { const r = ${rail(termA)}; return { txt: r.preview.querySelector('.txt')?.textContent.length || 0, btns: [...r.preview.querySelectorAll('.agent-rail-act')].map((b) => b.textContent)}; })()`);
    ok(pv.btns.join() === '复制全文,放进输入框' && pv.txt <= 221, `预览只显示开头（${pv.txt} 字），带两个按钮：${pv.btns.join('、')}`);
    const btnAt = (label) => ev(`(() => { const b = [...${rail(termA)}.preview.querySelectorAll('.agent-rail-act')].find((x) => x.textContent === ${JSON.stringify(label)}).getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
    let at = await btnAt('复制全文');
    // Through the gap between the rail and its preview (outside both), then
    // onto the button: the preview waits a moment instead of closing.
    const gap = await ev(`(() => { const r = ${rail(termA)}, p = r.preview.getBoundingClientRect(), y = ${at.y};
      for (let x = r.el.getBoundingClientRect().left; x < p.left; x++) { const e = document.elementFromPoint(x, y); if (e && !r.el.contains(e)) return { x, y, out: true }; }
      return { out: false }; })()`);
    ok(gap.out, '按钮那一行，刻度和预览之间确有一段不属于侧条的空隙');
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: gap.x, y: gap.y, button: 'none' });
    await sleep(60);
    ok(await ev(`!${rail(termA)}.preview.hidden`), '指针经过空隙时预览还在');
    await clickAt(at.x, at.y);
    await until(`navigator.clipboard.readText().then((t) => t === ${JSON.stringify(long)})`, '剪贴板里是整条消息');
    ok(true, `「复制全文」复制了整条 ${long.length} 字的消息`);
    const inputBefore = await inputLog(termA);
    await move(W / 2, H / 2);
    await move(lt.x, lt.y);
    await until(`!${rail(termA)}.preview.hidden`, 'preview again');
    at = await btnAt('放进输入框');
    await clickAt(at.x, at.y);
    await until(`${pane(termA)}.el.querySelector('.dq-input')?.value === ${JSON.stringify(long)}`, '整条消息进了输入框');
    ok(await ev(`document.activeElement === ${pane(termA)}.el.querySelector('.dq-input')`) && await inputLog(termA) === inputBefore,
      '「放进输入框」把全文放进这个 Agent 的输入框、焦点在输入框，没有发出任何输入');
    await ev(`(() => { const t = ${pane(termA)}.el.querySelector('.dq-input'); t.value = ''; t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
    // Keyboard: a focused tick takes C and I.
    await ev(`navigator.clipboard.writeText('')`);
    await ev(`${rail(termA)}.tickEls.get(${rail(termA)}.turns.findIndex((t) => t.nativeId === 'long-1')).focus()`);
    await ev(`(() => { const r = ${rail(termA)}; r.focusIndex = r.turns.findIndex((t) => t.nativeId === 'long-1'); })()`);
    await key('c');
    await until(`navigator.clipboard.readText().then((t) => t === ${JSON.stringify(long)})`, '键盘 C 复制全文');
    ok(await ev(`${rail(termA)}.tickEls.get(${rail(termA)}.focusIndex).getAttribute('aria-label').includes('按 C 复制全文，I 放进输入框')`), '刻度的无障碍名称说明 C / I');
    await ev(`${rail(termA)}.tickEls.get(${rail(termA)}.focusIndex).focus()`);
    await key('i');
    await until(`${pane(termA)}.el.querySelector('.dq-input')?.value === ${JSON.stringify(long)}`, '键盘 I 放进输入框');
    ok(true, '键盘聚焦到刻度时 C 复制全文、I 放进输入框');
    await ev(`(() => { const t = ${pane(termA)}.el.querySelector('.dq-input'); t.value = ''; t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
    await shot('long-message-actions');
  }

  console.log('11. rail 销毁：终端事件钩子与跳转高亮当场释放（BH-NEXT-15 / BH-NEXT-04）');
  const gone = await ev(`(() => {
    const r = ${rail(termA)};
    const i = r.turns.findIndex((t) => t.nativeId === 't1');
    const jumped = r.activate(i);
    const deco = r.highlight?.deco || null;
    const hooksBefore = r.termHooks.length;
    window.__deadRail = r;
    window.__deadSeq = r.writeSeq;
    r.dispose();
    return { jumped, hadDeco: !!deco, hooksBefore, hooks: r.termHooks.length, refGone: r.termRef === null, highlightGone: r.highlight === null, decoDisposed: deco?.isDisposed === true };
  })()`);
  ok(gone.jumped && gone.hadDeco && gone.hooksBefore === 5, '销毁前：刚跳转过、高亮在、五个终端钩子都挂着');
  ok(gone.hooks === 0 && gone.refGone, 'dispose 当场释放全部终端钩子和 xterm 引用');
  ok(gone.highlightGone && gone.decoDisposed, 'dispose 当场清掉高亮装饰与它的计时器（不等 1200ms）');
  await addOut(termA, 'AFTER-RAIL-DISPOSE output\r\n');
  // The jump scrolled the viewport up; look through the whole buffer.
  await until(`(() => { const b = ${pane(termA)}.term.buffer.active;
    for (let y = 0; y < b.length; y++) if ((b.getLine(y)?.translateToString(true) || '').includes('AFTER-RAIL-DISPOSE')) return true;
    return false; })()`, '终端继续输出');
  ok(await ev(`window.__deadRail.writeSeq === window.__deadSeq && window.__deadRail.termHooks.length === 0`),
    '销毁后的终端输出不再触发 rail 的回调（writeSeq 不变）');

  numbers.turnsA = slowCount;
  numbers.ticksCompact = compact.ticks;
  numbers.capNarrow = narrow.cap;
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  if (errors.length) console.error('页面错误：\n' + errors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  console.log('  · 数字：' + JSON.stringify(numbers));
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（agent user rail）失败' : `E2E（agent user rail）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
