#!/usr/bin/env node
// a11y_more against web/dev/mock.mjs in a private HOME and headless Chromium,
// with the Mac shell's page-side entry points simulated (navigator.platform,
// window.loomNative, window.webkit):
//   A-01  F6 / ⇧F6 cycle sidebar → tab strip → pane → status bar from a
//         terminal; a full-screen program keeps F6; ⌃⌘S reaches the sidebar
//         (and shows a collapsed one); focusTabs / focusStatusbar commands.
//   A-02  ⇧F10 on a tab opens the tab menu, Esc returns to the tab; F2 and
//         the renameTerminal command start the in-place rename.
//   A-03  the ports popover takes the keyboard however it opens, keeps it on
//         the same row across a refresh, and gives it back to the status-bar
//         item when it closes from inside.
//   A-04  closing the overview gives the keyboard back to the terminal; the
//         overview holds program focus without a ring (WOW-02).
//   A-05  the usage panel starts on its time range (WOW-02); Tab stays inside.
//   A-06  sidebar rows' inline buttons are not Tab stops.
//   A-07  a clickable toast is a button (Tab + Enter), with a palette entry
//         for the last scheduled notice.
//   R-03  toasts: errors in role=alert, others in role=status, close button,
//         hover holds the timer.
//   R-04  the error indicator is a glyph; idle stays a dot.
//   R-06/R-07  terminal minimum contrast 4.5 by default, Option-as-Meta off;
//         both follow the settings switches live.
//   R-08  a status-bar item with a tooltip-only detail is a button that shows
//         the detail; Esc returns.
//   K-04  an editor-only menu id outside the editor answers with a hint.
//   K-05  ⌥⌘I hands over to browserInspect when that command is enabled.
//
//   node web/dev/e2e-a11y-more.mjs [--shots DIR]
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
const SHOTS = opt('--shots') || '';
const W = 1440, H = 900;
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-a11y-more-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  if (window !== window.top) return;
  Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', connection: 'live', rtt: 38 };
  window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history'] } };
  window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } };
})()` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 15000) {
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
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
// CDP modifier bits: Alt 1, Ctrl 2, Meta 4, Shift 8.
const KEYS = { F6: ['F6', 117], F10: ['F10', 121], F2: ['F2', 113], Tab: ['Tab', 9], Escape: ['Escape', 27], Enter: ['Enter', 13], s: ['KeyS', 83], i: ['KeyI', 73] };
async function press(k, modifiers = 0) {
  const [code, vk] = KEYS[k];
  const text = k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text, modifiers });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await sleep(120);
}
const pane = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
const active = `(() => { const a = document.activeElement; if (!a || a === document.body) return 'body';
  if (a.closest('.xterm')) return 'xterm:' + a.closest('.pane')?.dataset.pane;
  if (a.closest('#sidebar .sb-tree .t-row')) return 'row:' + a.closest('.t-row').dataset.id;
  if (a.matches('.tab')) return 'tab:' + a.dataset.tab;
  if (a.closest('#statusbar')) return 'status:' + (a.dataset.key || a.textContent);
  return a.tagName + '.' + a.className; })()`;
const region = async () => (await ev(active)).split(':')[0];

let failed = null;
let shell, ws;
try {
  ws = await createProjectFixture(apiPost, 'a11y', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const ctx = 'root:' + roots.web;
  shell = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.web, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'plain', context: ctx });
  await apiPost('/__mock/ports', { ports: [
    { port: 5173, address: '127.0.0.1', loopback: true, pid: 4242, process: 'node', title: 'vite' },
    { port: 8080, address: '0.0.0.0', pid: 4343, process: 'python3', title: 'http.server' },
  ] });

  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  await until(`!!${pane(shell.id)}?.el?.isConnected && !!${pane(shell.id)}.term`, '终端窗格挂载');
  ok(await ev(`__loom.isMac`), '模拟 Mac 平台');
  const termKey = await ev(`${pane(shell.id)}.key`);
  const focusShell = async () => {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await until(`${active} === ${JSON.stringify('xterm:' + termKey)}`, '焦点在终端');
  };

  console.log('A-01 F6 区域轮转');
  await focusShell();
  await press('F6');
  ok(await region() === 'status', 'F6：窗格（终端）→ 状态栏');
  await press('F6');
  ok(await region() === 'row', 'F6：状态栏 → 侧栏（回绕）');
  ok(await ev(`document.activeElement.tabIndex === 0`), '侧栏落在树的 roving tabindex=0 那一行');
  await shot('f6-sidebar');
  await press('F6');
  ok(await region() === 'tab', 'F6：侧栏 → 标签栏的当前标签');
  ok(await ev(`document.activeElement.getAttribute('aria-selected') === 'true'`), '落在 aria-selected 的标签上');
  await press('F6');
  await until(`${active}.startsWith('xterm:')`, 'F6：标签栏 → 当前窗格（终端）');
  await press('F6', 8);
  await until(`${active}.startsWith('tab:')`, '⇧F6：窗格 → 标签栏');
  await press('F6', 8);
  ok(await region() === 'row', '⇧F6：标签栏 → 侧栏');
  await press('F6', 8);
  ok(await region() === 'status', '⇧F6：侧栏 → 状态栏（反向回绕）');

  console.log('A-01 全屏程序保留 F6');
  await apiPost(`/__mock/terminals/${shell.id}/output`, { data: '\x1b[?1049hFULLSCREEN' });
  await until(`${pane(shell.id)}.term.buffer.active.type === 'alternate'`, '终端进入备用屏');
  await focusShell();
  const before = (await apiGet(`/__mock/terminals/${shell.id}/input-log`)).data.length;
  await press('F6');
  ok(await region() === 'xterm', '备用屏里按 F6：焦点不离开终端');
  await until(`fetch('/__mock/terminals/${shell.id}/input-log', { headers: { Authorization: 'Bearer ${info.token}' } }).then((r) => r.json()).then((j) => j.data.slice(${before}).includes('\\x1b[17~'))`, 'F6 作为 ESC[17~ 发给程序');
  await apiPost(`/__mock/terminals/${shell.id}/output`, { data: '\x1b[?1049l' });
  await until(`${pane(shell.id)}.term.buffer.active.type === 'normal'`, '终端回到主屏');

  console.log('A-01 聚焦命令');
  await focusShell();
  await press('s', 6); // ⌃⌘S
  ok(await region() === 'row', '⌃⌘S：终端里直接聚焦侧栏');
  await ev(`window.loom.command('toggleSidebar')`);
  await until(`document.getElementById('sidebar').classList.contains('collapsed')`, '侧栏收起');
  await focusShell();
  await press('F6', 8); await press('F6', 8); // pane → tabs → (sidebar skipped) → status
  ok(await region() === 'status', '侧栏收起后 ⇧F6 跳过侧栏');
  await focusShell();
  await press('s', 6);
  await until(`!document.getElementById('sidebar').classList.contains('collapsed')`, '⌃⌘S 先展开收起的侧栏');
  ok(await region() === 'row', '展开后焦点在侧栏行');
  ok(await ev(`window.loom.command('focusTabs')`) === true && await region() === 'tab', 'focusTabs 命令聚焦标签栏');
  ok(await ev(`window.loom.command('focusStatusbar')`) === true && await region() === 'status', 'focusStatusbar 命令聚焦状态栏');
  ok(await ev(`(() => { const c = __loom.app && window.loom.commands(); return ['focusSidebar', 'focusTabs', 'focusStatusbar', 'focusNextRegion', 'focusPrevRegion'].every((id) => c.includes(id)); })()`), '五条区域命令都已注册（命令面板可用）');

  console.log('A-02 标签栏菜单与重命名');
  ev(`window.loom.command('focusTabs')`);
  await sleep(100);
  const tabId = (await ev(active)).slice(4);
  // Chromium turns a real ⇧F10 into a native contextmenu event (the mouse
  // handler would answer); WebKit does not. A dispatched keydown has no such
  // default, so it exercises the page's own key handling as WKWebView needs it.
  const keyOnTab = (init) => ev(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...${JSON.stringify(init)} }))`);
  await keyOnTab({ key: 'F10', code: 'F10', shiftKey: true });
  await until(`document.querySelector('.menu[aria-label="标签菜单"]') && document.activeElement.closest('.menu')`, '⇧F10 打开标签菜单且焦点进入菜单');
  ok(await ev(`[...document.querySelectorAll('.menu button')].some((b) => b.textContent.includes('重命名'))`), '菜单里有「重命名」');
  await shot('tab-menu');
  await press('Escape');
  ok(await ev(active) === 'tab:' + tabId, 'Esc 关闭菜单，焦点回到标签');
  await keyOnTab({ key: 'ContextMenu', code: 'ContextMenu' });
  await until(`document.querySelector('.menu[aria-label="标签菜单"]') && document.activeElement.closest('.menu')`, '菜单键（ContextMenu）同样打开标签菜单');
  await press('Escape');
  ok(await ev(active) === 'tab:' + tabId, '再次 Esc 回到标签');
  await press('F2');
  await until(`document.activeElement?.matches('.tab-rename')`, 'F2 开始就地重命名');
  await press('Escape');
  await until(`!document.querySelector('.tab-rename') && ${active} === ${JSON.stringify('tab:' + tabId)}`, 'Esc 取消重命名并回到标签');
  await focusShell();
  ok(await ev(`window.loom.command('renameTerminal')`) === true, 'renameTerminal 命令可用');
  await until(`document.activeElement?.matches('.tab-rename')`, '命令面板入口同样开始重命名');
  await press('Escape');
  ok(await ev(`window.loom.commands().includes('resetAgentState')`), 'resetAgentState 已注册');
  ok(await ev(`window.loom.command('resetAgentState')`) === false, '普通终端上 resetAgentState 不可用');

  console.log('A-03 端口浮层');
  await until(`!!document.querySelector('#statusbar .ports:not([hidden])')`, '状态栏显示端口项');
  await ev(`document.querySelector('#statusbar .ports').focus()`);
  await press('Enter');
  await until(`document.activeElement?.closest('.ports-pop') && document.activeElement.tagName === 'BUTTON'`, 'Enter 打开浮层，焦点进第一个按钮');
  const portStops = await ev(`(() => {
    window.__portStops = [...document.querySelectorAll('.ports-pop button, .ports-pop input, .ports-pop select, .ports-pop summary')].filter((b) => !b.disabled && b.offsetParent);
    return window.__portStops.map((b) => ({ key: b.closest('.ports-row')?.dataset.key, text: b.textContent }));
  })()`);
  ok(portStops.some((b) => b.key === '0.0.0.0:8080' && b.text === 'Argo'), '第二个端口的 Argo 操作可通过键盘到达');
  for (let i = 1; i <= portStops.length; i++) {
    await press('Tab');
    ok(await ev(`document.activeElement === window.__portStops[${i % portStops.length}]`), `Tab 按可见操作的顺序遍历并留在浮层（${i}/${portStops.length}）`);
  }
  const secondArgo = portStops.findIndex((b) => b.key === '0.0.0.0:8080' && b.text === 'Argo');
  for (let i = 0; i < secondArgo; i++) await press('Tab');
  const kept = await ev(`[document.activeElement.closest('.ports-row')?.dataset.key, document.activeElement.textContent]`);
  // A refresh with a changed list rebuilds the rows; the same row's button keeps the keyboard.
  await apiPost('/__mock/ports', { ports: [
    { port: 3000, address: '127.0.0.1', loopback: true, pid: 4141, process: 'node', title: 'next' },
    { port: 5173, address: '127.0.0.1', loopback: true, pid: 4242, process: 'node', title: 'vite' },
    { port: 8080, address: '0.0.0.0', pid: 4343, process: 'python3', title: 'http.server' },
  ] });
  await until(`document.querySelectorAll('.ports-pop .ports-row').length === 3`, '浮层刷新出新行', 20000);
  ok(JSON.stringify(await ev(`[document.activeElement.closest('.ports-row')?.dataset.key, document.activeElement.textContent]`)) === JSON.stringify(kept), `刷新重建后焦点仍在同一行的同一按钮（${kept.join(' ')}）`);
  await shot('ports-pop');
  // The focused row goes away with the data: the keyboard stays in the popover.
  await apiPost('/__mock/ports', { ports: [
    { port: 3000, address: '127.0.0.1', loopback: true, pid: 4141, process: 'node', title: 'next' },
    { port: 5173, address: '127.0.0.1', loopback: true, pid: 4242, process: 'node', title: 'vite' },
    { port: 8080, address: '0.0.0.0', pid: 4343, process: 'python3', title: 'http.server' },
  ].filter((p) => `${p.address}:${p.port}` !== kept[0]) });
  await until(`document.querySelectorAll('.ports-pop .ports-row').length === 2`, '浮层刷新掉焦点所在的行', 20000);
  ok(await ev(`document.activeElement?.closest('.ports-pop')?.matches('.ports-pop') && document.activeElement.tagName === 'BUTTON'`), '焦点所在的行没了，焦点留在浮层的按钮上');
  // Closing from inside (system browser action) returns to the status-bar item, not <body>.
  await ev(`[...document.querySelectorAll('.ports-pop button')].find((b) => b.textContent === '系统').click()`);
  await until(`!document.querySelector('.ports-pop')`, '浮层关闭');
  ok(await ev(`document.activeElement?.matches('#statusbar .ports')`), '从浮层里关闭后焦点回到状态栏的端口项');
  // FT57-03's fold of unattributed ports: a refresh keeps the keyboard on its summary too.
  await apiPost('/__mock/ports', { ports: [{ port: 5173, address: '127.0.0.1', loopback: true, pid: 4242, process: 'node', title: 'vite' }], unowned: [{ port: 9999, process: 'sleep' }] });
  ok(await ev(`window.loom.command('openPorts')`) === true, '再打开端口浮层');
  await until(`!!document.querySelector('.ports-pop .ports-unowned summary')`, '浮层里有「无法归属的端口」折叠');
  await ev(`document.querySelector('.ports-pop .ports-unowned summary').focus()`);
  await apiPost('/__mock/ports', { ports: [{ port: 5174, address: '127.0.0.1', loopback: true, pid: 4243, process: 'node', title: 'vite2' }], unowned: [{ port: 9999, process: 'sleep' }] });
  await until(`[...document.querySelectorAll('.ports-pop .ports-row')].some((r) => r.dataset.key === '127.0.0.1:5174')`, '浮层刷新', 20000);
  ok(await ev(`document.activeElement?.matches('.ports-pop .ports-unowned summary')`), '刷新后焦点仍在折叠的标题上');
  await press('Escape');
  await until(`!document.querySelector('.ports-pop')`, 'Esc 关闭');
  ok(await ev(`window.loom.command('openPorts')`) === true, 'openPorts 命令');
  await until(`document.activeElement?.closest('.ports-pop')`, '命令面板打开时焦点同样进浮层');
  await press('Escape');
  await until(`!document.querySelector('.ports-pop')`, 'Esc 关闭');

  console.log('A-04 总览关闭后焦点回到终端');
  await focusShell();
  ok(await ev(`window.loom.command('overview')`) === true, '打开总览');
  await until(`!document.getElementById('overview').hidden && document.activeElement?.id === 'overview'`, '焦点在总览');
  ok(await ev(`(() => { const o = document.getElementById('overview'); return o.matches(':focus-visible') && getComputedStyle(o).outlineStyle === 'none'; })()`), 'WOW-02 总览只接程序焦点：不画整块白框');
  await press('Escape');
  await until(`document.getElementById('overview').hidden`, 'Esc 关闭总览');
  await until(`${active} === ${JSON.stringify('xterm:' + termKey)}`, '焦点回到打开前的终端');
  await ev(`window.loom.command('overview')`);
  await until(`!document.getElementById('overview').hidden`, '再次打开');
  await ev(`document.querySelector('#overview button[aria-label="关闭总览"]').click()`);
  await until(`${active} === ${JSON.stringify('xterm:' + termKey)}`, '点关闭按钮也回到终端');

  console.log('A-05 用量面板困住 Tab');
  await ev(`window.loom.command('usageStats')`);
  await until(`!!document.querySelector('.usage-panel')`, '用量面板打开');
  await until(`document.activeElement?.matches('.us-range-btn.on')`, 'WOW-02 用量面板的初始焦点在当前时间范围，不在 ×');
  ok(await ev(`document.querySelector('.usage-panel').getAttribute('aria-modal')`) === 'true', 'aria-modal=true');
  for (let n = 0; n < 6; n++) await press('Tab');
  ok(await ev(`!!document.activeElement.closest('.usage-panel')`), 'Tab 6 次仍在面板里');
  for (let n = 0; n < 6; n++) await press('Tab', 8);
  ok(await ev(`!!document.activeElement.closest('.usage-panel')`), '⇧Tab 6 次仍在面板里');
  await press('Escape');
  await until(`!document.querySelector('.usage-panel')`, 'Esc 关闭面板');

  console.log('A-06 侧栏行内按钮不是 Tab 停靠点');
  ok(await ev(`document.querySelectorAll('.sb-tree .t-row button').length > 0`), '侧栏行里有内嵌按钮');
  ok(await ev(`[...document.querySelectorAll('.sb-tree .t-row button')].every((b) => b.tabIndex === -1)`), '行内按钮全部 tabindex=-1');
  ok(await ev(`[...document.querySelectorAll('.sb-tree .t-row .row-more')].every((b) => /F10/.test(b.title))`), '「更多」按钮的提示写明 ⇧F10');
  await press('s', 6);
  ok(await region() === 'row', '回到侧栏树');
  await press('Tab');
  ok(await ev(`!document.activeElement.closest('.sb-tree')`), '在树上按一次 Tab 就离开树');

  console.log('R-03 / A-07 通知');
  // Toasts live in two regions (undo-toast FT61-06/FT73): errors in role=alert, the rest in role=status.
  const toastBy = (text) => `[...document.querySelectorAll('.toasts .toast')].find((t) => (t.querySelector('.toast-text') || t).textContent === ${JSON.stringify(text)})`;
  await ev(`import('/js/ui.js').then((m) => { m.toast('出错通知 R03', 'err'); m.toast('普通通知 R03'); })`);
  await until(`${toastBy('出错通知 R03')}?.closest('[role=alert]')?.matches('.toasts-alert')`, '错误进 role=alert 区域');
  await until(`${toastBy('普通通知 R03')}?.closest('[aria-live=polite]')?.matches('.toasts-status')`, '普通通知进 role=status 区域');
  ok(await ev(`!!${toastBy('出错通知 R03')}.querySelector('button.toast-close[aria-label="关闭提示"]')`), '错误通知有关闭按钮');
  await shot('toasts');
  await ev(`${toastBy('出错通知 R03')}.querySelector('.toast-close').click()`);
  ok(await ev(`!${toastBy('出错通知 R03')}`), '× 关闭通知');
  await ev(`import('/js/ui.js').then((m) => m.toast('键盘关闭 R03', 'warn', 7000))`);
  await ev(`window.loom.command('focusSidebar')`);
  const fromRow = await ev(active);
  await ev(`${toastBy('键盘关闭 R03')}.querySelector('.toast-close').focus()`);
  await press('Enter');
  ok(await ev(`!${toastBy('键盘关闭 R03')}`) && await ev(active) === fromRow, '键盘关闭通知后焦点回到原来的位置');
  await ev(`import('/js/ui.js').then((m) => { window.__held = m.toast('悬停暂停 R03', '', 500); })`);
  await ev(`window.__held.dispatchEvent(new MouseEvent('mouseenter'))`);
  await sleep(900);
  ok(await ev(`window.__held.isConnected`), '普通通知悬停时超过显示时长也不消失');
  await ev(`window.__held.dispatchEvent(new MouseEvent('mouseleave'))`);
  await until(`!window.__held.isConnected`, '移开后按时消失', 3000);
  await ev(`import('/js/ui.js').then((m) => { window.__clicked = 0; m.toast('可点击通知 A07', '', { ms: 7000, open: () => { window.__clicked++; } }); })`);
  await until(`!!document.querySelector('.toasts .toast.link button.toast-open')`, '可点击通知的正文是按钮');
  await ev(`document.querySelector('.toasts .toast.link button.toast-open').focus()`);
  await press('Enter');
  ok(await ev(`window.__clicked === 1 && !document.querySelector('.toasts .toast.link')`), '键盘 Enter 触发通知动作并关闭它');
  await ev(`import('/js/ui.js').then((m) => m.toast('整条可点 A07', '', { ms: 7000, open: () => { window.__clicked++; } }))`);
  await ev(`document.querySelector('.toasts .toast.link').click()`);
  ok(await ev(`window.__clicked === 2 && !document.querySelector('.toasts .toast.link')`), '点通知空白处（不只是正文）同样触发，和以前一样');
  ok(await ev(`window.loom.commands().includes('openLastNotice') && window.loom.command('openLastNotice') === false`), 'openLastNotice 已注册（还没有通知时不可用）');

  console.log('R-04 出错状态是三角形');
  ok(await ev(`(() => { const e = __loom.term.statusEl('error', { sm: true }); document.body.append(e);
    const r = !!e.querySelector('svg') && getComputedStyle(e, '::before').content === 'none'; e.remove(); return r; })()`), 'error：图标，没有圆点');
  ok(await ev(`(() => { const e = __loom.term.statusEl('idle', { sm: true }); document.body.append(e);
    const r = !e.querySelector('svg') && getComputedStyle(e, '::before').content !== 'none'; e.remove(); return r; })()`), 'idle：仍是圆点');
  ok(await ev(`getComputedStyle(document.documentElement).getPropertyValue('--ring').trim()`) === '#a1a1a1', 'R-05 --ring 是 #a1a1a1');

  console.log('R-06 / R-07 终端对比度与 Option');
  ok(await ev(`${pane(shell.id)}.term.options.minimumContrastRatio`) === 4.5, '默认最小对比度 4.5');
  ok(await ev(`${pane(shell.id)}.term.options.macOptionIsMeta`) === false, '默认 Option 不当 Meta');
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!!document.querySelector('.switch[data-key="termMinContrast"]')`, '设置「终端」页有对比度开关');
  ok(await ev(`!!document.querySelector('[data-key="termOptionMeta:both"]')`), 'Mac 上有 Option 当 Meta 的选项（TM-09：关 / 左 Option / 两侧）');
  await shot('settings-terminal');
  await ev(`document.querySelector('.switch[data-key="termMinContrast"]').click(); document.querySelector('[data-key="termOptionMeta:both"]').click()`);
  await until(`${pane(shell.id)}.term.options.minimumContrastRatio === 1 && ${pane(shell.id)}.term.options.macOptionIsMeta === true`, '开关立即作用于打开的终端');
  await ev(`document.querySelector('.switch[data-key="termMinContrast"]').click(); document.querySelector('[data-key="termOptionMeta:off"]').click()`);
  await until(`${pane(shell.id)}.term.options.minimumContrastRatio === 4.5 && ${pane(shell.id)}.term.options.macOptionIsMeta === false`, '再切回');
  // FT61-04 ①: 读屏模式 — off by default; on, every open pane and every new one gets xterm's accessibility tree.
  const srOn = (id) => `${pane(id)}.term.options.screenReaderMode === true && !!${pane(id)}.el.querySelector('.xterm-accessibility-tree')`;
  const srOff = (id) => `${pane(id)}.term.options.screenReaderMode === false && !${pane(id)}.el.querySelector('.xterm-accessibility-tree')`;
  ok(await ev(srOff(shell.id)), '读屏模式默认关（没有无障碍树，TUI 转圈不刷读屏）');
  ok(await ev(`!!document.querySelector('.switch[data-key="termScreenReader"]')`), '设置「终端」页有读屏模式开关');
  await ev(`document.querySelector('.switch[data-key="termScreenReader"]').click()`);
  await until(srOn(shell.id), '打开后已打开的终端立即有无障碍树');
  const leaveSettings = async () => { if (await ev(`!!__loom.app && document.getElementById('settings') && !document.getElementById('settings').hidden`)) await ev(`window.loom.command('settingsPanel')`); await ev(`document.querySelector('.settings-back, [aria-label="返回工作区"]')?.click()`); await until(`document.getElementById('settings').hidden`, '回到工作区'); };
  await leaveSettings();
  await apiPost(`/__mock/terminals/${shell.id}/output`, { data: 'FT61-04 读屏可读的一行\r\n' });
  await until(`${pane(shell.id)}.el.querySelector('.xterm-accessibility-tree').textContent.includes('FT61-04 读屏可读的一行')`, '终端输出进了无障碍树');
  const termsBefore = await ev(`[...__loom.app.terms.keys()]`);
  await ev(`__loom.term.newTerminal()`);
  await until(`[...__loom.app.terms.keys()].some((k) => !${JSON.stringify(termsBefore)}.includes(k))`, '页面新开了一个终端');
  const shell2 = { id: await ev(`[...__loom.app.terms.keys()].find((k) => !${JSON.stringify(termsBefore)}.includes(k))`) };
  await until(`!!${pane(shell2.id)}?.term && ${srOn(shell2.id)}`, '读屏模式打开后新开的窗格也生效');
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!!document.querySelector('.switch[data-key="termScreenReader"]')`, '回到设置');
  await ev(`document.querySelector('.switch[data-key="termScreenReader"]').click()`);
  await until(`${srOff(shell.id)} && ${srOff(shell2.id)}`, '关掉后所有窗格都去掉无障碍树');
  await leaveSettings();
  await apiPost(`/api/terminals/${shell2.id}`, {}, 'DELETE');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);

  console.log('R-08 状态栏只在 tooltip 里的详情');
  await ev(`__loom.bus.emit('index', [{ root: '/x', state: 'error', error: '索引进程退出：code 2\\n磁盘空间不足' }])`);
  await until(`!!document.querySelector('#statusbar button[data-key="index-error"]')`, '「索引出错」是按钮');
  ok(await ev(`document.querySelector('#statusbar button[data-key="index-error"]').getAttribute('aria-label').includes('磁盘空间不足')`), '按钮的名字带详情');
  await ev(`document.querySelector('#statusbar button[data-key="index-error"]').focus()`);
  await press('Enter');
  await until(`[...document.querySelectorAll('.menu .mh')].map((x) => x.textContent).join('|') === '索引进程退出：code 2|磁盘空间不足'`, 'Enter 显示完整详情');
  ok(await ev(`document.activeElement?.matches('.menu')`), '纯文字菜单拿到焦点');
  await press('Escape');
  await until(`!document.querySelector('.menu') && document.activeElement?.dataset.key === 'index-error'`, 'Esc 关闭并回到按钮');
  await ev(`__loom.bus.emit('index', [])`);

  console.log('K-04 快速打开文件（不依赖编辑器能力）');
  await focusShell();
  const k4 = await ev(`window.loom.command('quickOpen')`);
  ok(k4 === true, 'quickOpen 被页面处理');
  await until(`document.querySelector('.quick-open-dialog input[aria-label="快速打开文件"]') === document.activeElement`, '快速打开搜索框获得焦点');
  await press('Escape');
  await until(`!document.querySelector('.quick-open-dialog')`, 'Esc 关闭快速打开');
  ok(await region() === 'xterm', '关闭后焦点回到终端');

  console.log('K-05 ⌥⌘I 交给浏览器检查器');
  await ev(`import('/js/commands.js').then((m) => { const c = m.get('browserInspect'); window.__inspect = c; c.__en = c.enabled; c.__run = c.run; window.__insp = 0;
    c.enabled = () => true; c.run = () => { window.__insp++; return true; }; })`);
  await focusShell();
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'i', code: 'KeyI', windowsVirtualKeyCode: 73, modifiers: 5 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'i', code: 'KeyI', windowsVirtualKeyCode: 73, modifiers: 5 });
  await sleep(150);
  ok(await ev(`window.__insp`) === 1, '浏览器检查器可用时 ⌥⌘I 去检查器');
  ok(await ev(`window.loom.command('broadcastInput')`) === true && await ev(`window.__insp`) === 2, '菜单入口（Mac 壳 ⌥⌘I）同样去检查器');
  await ev(`window.__inspect.enabled = () => false`);
  ok(await ev(`window.loom.command('broadcastInput')`) === false && await ev(`window.__insp`) === 2, '不可用时回到广播（单终端标签：不可用）');
  await ev(`(() => { const c = window.__inspect; c.enabled = c.__en; c.run = c.__run; })()`);

  console.log('UN-L 计划 chip 用键盘到达');
  ok((await fetch(`${BASE}/__mock/agents/nope/plan`, { method: 'POST', headers: AUTH, body: '{"plan":null}' })).status === 404, 'mock 计划钩子：未知 run 返回 404');
  await ev(`__loom.term.newAgent('claude')`);
  await until(`[...__loom.app.terms.values()].some((t) => t.agent)`, 'Agent 终端');
  const ag = await ev(`(() => { const [id, t] = [...__loom.app.terms].find(([, t]) => t.agent); return { id, run: t.agent.run }; })()`);
  const badPlan = await fetch(`${BASE}/__mock/agents/${ag.run}/plan`, { method: 'POST', headers: AUTH, body: JSON.stringify({ plan: { items: [{ text: 'x', status: 'doing' }], done: 0, total: 1 } }) });
  ok(badPlan.status === 400, 'mock 计划钩子：拒绝 Argo 不会给出的状态值');
  await apiPost(`/__mock/agents/${ag.run}/plan`, { plan: { items: [{ text: '读代码', status: 'done' }, { text: '写测试', status: 'in_progress' }, { text: '修复', status: 'pending' }], done: 1, total: 3 } });
  const rowSel = `.agent-row[data-id="agent:${ag.id}"]`;
  await until(`!!document.querySelector(${JSON.stringify(rowSel + ' .plan-chip')}) && !!document.querySelector('.tab .plan-chip')`, '侧栏行与标签上的计划 chip');
  ok(await ev(`document.querySelector(${JSON.stringify(rowSel)}).getAttribute('aria-label').includes('计划 1/3，当前：写测试')`), '侧栏 Agent 行的名字带计划进度');
  const planOpenFrom = async (what, opener) => {
    await opener();
    await until(`document.querySelector('.plan-pop') && document.activeElement === document.querySelector('.plan-pop')`, `${what}：计划弹层打开，焦点进弹层`);
    ok(await ev(`document.querySelector('.plan-pop').textContent.includes('写测试')`), `${what}：弹层列出步骤`);
  };
  const keyOn = (init) => ev(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...${JSON.stringify(init)} }))`);
  const pickMenu = (label) => ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.startsWith(${JSON.stringify(label)}))?.click() ?? false`);
  // Sidebar row: ⇧F10 → 「查看计划」.
  await ev(`document.querySelector(${JSON.stringify(rowSel)}).focus()`);
  await keyOn({ key: 'F10', code: 'F10', shiftKey: true });
  await until(`[...document.querySelectorAll('.menu button')].some((b) => b.textContent.startsWith('查看计划（1/3）'))`, '侧栏 Agent 行菜单有「查看计划（1/3）」');
  await planOpenFrom('侧栏行', () => pickMenu('查看计划'));
  await press('Escape');
  await until(`!document.querySelector('.plan-pop') && document.activeElement?.matches(${JSON.stringify(rowSel)})`, 'Esc 关闭弹层，焦点回到侧栏行');
  // Tab strip: the Agent's tab menu.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(ag.id)})`);
  await sleep(150);
  await ev(`window.loom.command('focusTabs')`);
  const agentTab = await ev(active);
  await keyOn({ key: 'ContextMenu', code: 'ContextMenu' });
  await until(`[...document.querySelectorAll('.menu[aria-label="标签菜单"] button')].some((b) => b.textContent.startsWith('查看计划（1/3）'))`, '标签菜单有「查看计划（1/3）」');
  await planOpenFrom('标签', () => pickMenu('查看计划'));
  await press('Escape');
  await until(`!document.querySelector('.plan-pop') && ${active} === ${JSON.stringify(agentTab)}`, 'Esc 后焦点回到标签');
  // Palette command from the Agent's terminal.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(ag.id)})`);
  await until(`${active}.startsWith('xterm:')`, '焦点在 Agent 终端');
  const agentTerm = await ev(active);
  await planOpenFrom('命令 showAgentPlan', () => ev(`window.loom.command('showAgentPlan')`));
  await press('Escape');
  await until(`!document.querySelector('.plan-pop') && ${active} === ${JSON.stringify(agentTerm)}`, 'Esc 后焦点回到终端');
  // Drawer: the chip is an ordinary Tab stop; Enter opens with focus inside.
  await ev(`__loom.agents.openDrawer(${JSON.stringify(ag.run)})`);
  await until(`!!document.querySelector('.dr-meta .plan-chip')`, '会话信息里的计划 chip');
  ok(await ev(`document.querySelector('.dr-meta .plan-chip').tabIndex === 0`), '会话信息里的计划 chip 是 Tab 停靠点');
  await ev(`document.querySelector('.dr-meta .plan-chip').focus()`);
  // An Agent event rebuilds the session pane's body; the keyboard stays on the chip.
  await ev(`__loom.term.allPanes().find((x) => x.kind === 'agent-session').render()`);
  ok(await ev(`document.activeElement?.matches('.dr-meta .plan-chip')`), '会话信息重绘后焦点仍在计划 chip 上');
  await ev(`document.querySelector('.asp-actions button').focus(); __loom.term.allPanes().find((x) => x.kind === 'agent-session').render()`);
  ok(await ev(`document.activeElement?.matches('.asp-actions button') && document.activeElement.textContent.includes('切到终端')`), '会话信息重绘后焦点仍在原来的按钮上');
  await ev(`document.querySelector('.dr-meta .plan-chip').focus()`);
  await planOpenFrom('会话信息 chip', () => press('Enter'));
  await press('Escape');
  await until(`!document.querySelector('.plan-pop') && document.activeElement?.matches('.dr-meta .plan-chip')`, 'Esc 后焦点回到 chip');
  ok(await ev(`[...document.querySelectorAll('.sb-tree .plan-chip, .tabs .plan-chip')].every((c) => c.tabIndex === -1)`), '侧栏行、标签里的 chip 仍不是 Tab 停靠点（A-06 / 标签栏 roving）');
  // A mouse click keeps the old behaviour: the popover opens, the focus stays put.
  const chipBox = await ev(`(() => { const r = document.querySelector('.tab .plan-chip').getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
  await ev(`document.activeElement?.blur()`);
  for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: chipBox.x, y: chipBox.y, button: 'left', clickCount: 1 });
  await until(`!!document.querySelector('.plan-pop')`, '鼠标点 chip 打开弹层');
  ok(await ev(`document.activeElement !== document.querySelector('.plan-pop')`), '鼠标点击不把焦点移进弹层（行为不变）');
  await press('Escape');
  await until(`!document.querySelector('.plan-pop')`, 'Esc 关闭');
  // The plan ends between the menu opening and the pick: nothing opens, nothing breaks.
  await ev(`document.querySelector(${JSON.stringify(rowSel)}).focus()`);
  await keyOn({ key: 'F10', code: 'F10', shiftKey: true });
  await until(`[...document.querySelectorAll('.menu button')].some((b) => b.textContent.startsWith('查看计划'))`, '菜单里有「查看计划」');
  await apiPost(`/__mock/agents/${ag.run}/plan`, { plan: null });
  await until(`!document.querySelector(${JSON.stringify(rowSel + ' .plan-chip')})`, '菜单开着时计划被清空');
  await pickMenu('查看计划');
  await sleep(200);
  ok(await ev(`!document.querySelector('.plan-pop') && document.activeElement?.matches(${JSON.stringify(rowSel)})`), '计划已消失时点「查看计划」不打开空弹层，焦点留在行上');
  await apiPost(`/__mock/agents/${ag.run}/plan`, { plan: { items: [{ text: '读代码', status: 'done' }, { text: '写测试', status: 'in_progress' }, { text: '修复', status: 'pending' }], done: 1, total: 3 } });
  await until(`!!document.querySelector(${JSON.stringify(rowSel + ' .plan-chip')})`, '计划恢复');
  // A plan that goes away closes the menu entry with it.
  await apiPost(`/__mock/agents/${ag.run}/plan`, { plan: null });
  await until(`!document.querySelector(${JSON.stringify(rowSel + ' .plan-chip')})`, '计划清空后 chip 消失');
  await ev(`document.querySelector(${JSON.stringify(rowSel)}).focus()`);
  await keyOn({ key: 'F10', code: 'F10', shiftKey: true });
  await until(`!!document.querySelector('.menu')`, '侧栏行菜单');
  ok(await ev(`![...document.querySelectorAll('.menu button')].some((b) => b.textContent.startsWith('查看计划'))`), '没有计划时菜单不出现「查看计划」');
  await press('Escape');
  ok(await ev(`window.loom.command('showAgentPlan')`) === false, '没有计划时 showAgentPlan 不可用');

  console.log('FT61-02 会话信息：别的 Agent 的事件不重建、不丢焦点、问题不重念');
  await ev(`__loom.term.newAgent('claude')`);
  await until(`[...__loom.app.terms.values()].filter((t) => t.agent).length >= 2`, '第二个 Agent');
  const [agA, agB] = await ev(`[...__loom.app.terms].filter(([, t]) => t.agent).map(([id, t]) => ({ id, run: t.agent.run }))`);
  ok((await fetch(`${BASE}/__mock/agents/${agA.run}/state`, { method: 'POST', headers: AUTH, body: JSON.stringify({ state: 'waiting', ask: { text: 7, options: [] } }) })).status === 400, 'mock 状态钩子拒绝形状不对的 ask');
  await apiPost(`/__mock/agents/${agA.run}/member`, { status: 'active', name: '子任务甲' });
  await ev(`__loom.agents.openDrawer(${JSON.stringify(agA.run)})`);
  const paneA = `document.querySelector('.agent-session-pane[data-run="${agA.run}"]')`;
  const memberRow = `[...${paneA}.querySelectorAll('.list-row[role=listitem]')].find((r) => r.textContent.includes('子任务甲'))`;
  await until(`${paneA}?.querySelector('.asp-actions button') && ${memberRow}`, 'A 的会话信息（含成员行）');
  const bump = async (run, state) => { await apiPost(`/__mock/agents/${run}/state`, { state }); await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === ${JSON.stringify(state)}`, `${run} → ${state}`); await sleep(250); };
  // Let A's own pending reload (member event, 500 ms debounce) finish first.
  const quiet = () => until(`(() => { const p = __loom.term.allPanes().find((x) => x.kind === 'agent-session' && x.run === ${JSON.stringify(agA.run)}); return p && !p.loading; })()`, 'A 的会话信息读取完毕');
  await sleep(700); await quiet();
  await ev(`window.__m = ${paneA}.querySelector('.asp-actions button'); window.__m.focus()`);
  await bump(agB.run, 'working');
  await bump(agB.run, 'done');
  ok(await ev(`window.__m.isConnected && document.activeElement === window.__m`), '别的 Agent 有事件：会话信息不重建，焦点仍是同一个按钮');
  // A's own event rebuilds; the member row keeps the keyboard by its key even though the question block now sits above it.
  await ev(`${memberRow}.focus()`);
  await ev(`window.__spoken = []; new MutationObserver(() => { const t = document.getElementById('sb-live').textContent; if (t) window.__spoken.push(t); }).observe(document.getElementById('sb-live'), { childList: true, characterData: true, subtree: true })`);
  await apiPost(`/__mock/agents/${agA.run}/state`, { state: 'waiting', ask: { text: '要把改动也应用到其他仓库吗？', options: ['是', '否'] } });
  await until(`!!${paneA}.querySelector('.ask')`, 'A 的问题出现在会话信息里');
  await until(`document.activeElement === ${memberRow} && !!document.activeElement.dataset.key`, '问题块插到上方后焦点仍在同一成员行（按 data-key，不按位置）');
  ok(await ev(`(() => { const q = ${paneA}.querySelector('.ask'); return q.getAttribute('role') === 'group' && !q.closest('[role=alert], [aria-live]') && q.getAttribute('aria-label') === '等你回答'; })()`), '问题块不再是 role=alert（播报交给状态栏旁的播报区）');
  ok(await ev(`[...${paneA}.querySelectorAll('.ask .opts button')].every((b) => /^ask[:-]/.test(b.dataset.key || ''))`), '问题选项按钮带 data-key');
  await until(`window.__spoken.some((t) => t.endsWith('等你回答：要把改动也应用到其他仓库吗？'))`, '播报区念出问题');
  await sleep(700); await quiet();
  await ev(`window.__ask = ${paneA}.querySelector('.ask')`);
  await bump(agB.run, 'working');
  await bump(agB.run, 'done');
  ok(await ev(`window.__ask.isConnected`), '别的 Agent 有事件：问题块不重插');
  ok(await ev(`window.__spoken.filter((t) => t.includes('要把改动也应用到其他仓库吗')).length === 1`), '问题只念了一次');
  await apiPost(`/__mock/agents/${agA.run}/state`, { state: 'waiting', ask: { text: '还要跑一遍测试吗？', options: ['跑', '不跑'] } });
  await until(`window.__spoken.some((t) => t.endsWith('等你回答：还要跑一遍测试吗？'))`, '新问题念一次');
  await apiPost(`/__mock/agents/${agA.run}/state`, { state: 'done', ask: null });
  // Another run that this pane does show (a fork of A) still updates it.
  await sleep(700); await quiet();
  ok(await ev(`!${paneA}.querySelector('.fork-sec')`), 'A 还没有分叉');
  await apiPost('/__mock/fork/self', { run: agA.run, prompt: '换个思路' });
  await until(`!!${paneA}.querySelector('.fork-sec .agent-list .list-row')`, 'A 的分叉（另一个 run 的事件）仍会更新 A 的会话信息');
  const forkTerm = await ev(`[...__loom.app.agents.values()].find((x) => x.fork?.run === ${JSON.stringify(agA.run)})?.terminal`);
  await apiPost(`/api/terminals/${forkTerm}`, {}, 'DELETE');
  await until(`!${paneA}.querySelector('.fork-sec')`, '分叉被删掉后（它已不在列表里）A 的会话信息也去掉这一行');

  ok(!errors.length, '页面没有异常：' + errors.join('; '));
} catch (e) {
  failed = e;
  console.error('FAIL', e.message);
  if (errors.length) console.error(errors.join('\n'));
  await shot('failure').catch(() => {});
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
}
console.log(failed ? `E2E（a11y-more）失败（${checks.length} 项通过后）` : `E2E（a11y-more）通过（${checks.length} 项断言）`);
process.exit(failed ? 1 : 0);
