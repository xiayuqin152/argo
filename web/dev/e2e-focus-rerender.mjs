#!/usr/bin/env node
// Focus across a live re-render: a surface that rebuilds its DOM from events
// must put keyboard focus back on the *logical* target (same data-id/data-tab/
// data-key), not drop it because the node object changed.
//
// Each scenario focuses a control, synchronously triggers the render that
// replaces it, and asserts focus is on the replacement. The same file runs on
// the mock only and never touches a real Loom/Orca server.
//
//   node web/dev/e2e-focus-rerender.mjs [--keep]
//   node web/dev/e2e-focus-rerender.mjs --webkit [--keep]   # same scenarios, Playwright WebKit
//
// --webkit needs the private Playwright/WPE tree from mac_perf:
//   source /tmp/mac_perf-wk/wk-env.sh
//   LOOM_PLAYWRIGHT=/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL, fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const KEEP = process.argv.includes('--keep');
const WEBKIT = process.argv.includes('--webkit');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-focus-rerender-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

const errors = [];
let chrome, page;
if (WEBKIT) {
  ({ chrome, page } = await launchWebKit());
} else {
  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
  try { await page.send('Emulation.setEmulatedMedia', { features: [{ name: 'hover', value: 'hover' }, { name: 'pointer', value: 'fine' }] }); } catch { /* older headless */ }
}

// The scenarios below only use page.evaluate and the CDP send/on surface.
// Playwright WebKit has no CDP, so this adapter answers the few methods the
// file needs; console/page errors feed the same `errors` list.
async function launchWebKit() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  let pw = null;
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    pw = await import(pathToFileURL(c).href);
    break;
  }
  if (!pw) throw new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ') || '无'}）`);
  pw = pw.default?.webkit ? pw.default : pw;
  const browser = await pw.webkit.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
  const wk = await context.newPage();
  wk.on('pageerror', (e) => errors.push('exception: ' + (e.stack || e.message)));
  // WebKit reports a watch socket that the page itself closes mid-connect
  // (context switch, or teardown) as a console error. The same transition is
  // silent on Chromium and is not a product failure; keep every other error.
  wk.on('console', (m) => {
    const text = m.text();
    if (m.type() === 'error' && !/WebSocket connection to .* failed: WebSocket is closed before the connection is established/.test(text)) errors.push('console.error: ' + text);
  });
  let pendingKey = null;
  const page = {
    on() { /* errors are captured above */ },
    async send(method, params = {}) {
      if (method === 'Page.navigate') await wk.goto(params.url, { waitUntil: 'load' });
      else if (method === 'Input.dispatchKeyEvent') {
        if (params.type === 'rawKeyDown') pendingKey = params.key;
        else if (params.type === 'keyUp' && pendingKey) { const key = pendingKey; pendingKey = null; await wk.keyboard.press(key); }
      }
      // Runtime/Log/Page enables and Emulation overrides are set at context creation.
    },
    evaluate: (js) => wk.evaluate(js),
    close: () => wk.close(),
  };
  return { page, chrome: { close: () => browser.close() } };
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const failures = [];
const ok = (cond, msg) => { if (!cond) { failures.push(msg); console.error('  ✗', msg); return; } results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'focus', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.term.newAgent('claude')`);
  await until(`__loom.app.agents.size === 1 && document.querySelectorAll('.tab').length > 0`, '一个 Agent 和终端标签');

  console.log('1. 终端标签：agents 事件重绘后焦点仍在同一逻辑标签');
  const tabRes = await ev(`(() => {
    const t = document.querySelector('.tab[data-tab]'); if (!t) return null;
    const id = t.dataset.tab;
    t.focus();
    const before = document.activeElement === t;
    // A redraw that changed nothing keeps the node (e2e-hover-stability); the
    // path under test is the one that replaces it, as a real change does.
    t.setAttribute('aria-selected', t.getAttribute('aria-selected') === 'true' ? 'false' : 'true');
    __loom.term.refreshTabs();
    const again = document.querySelector('.tab[data-tab=' + JSON.stringify(id) + ']');
    return { id, before, replaced: again !== t, after: document.activeElement?.dataset?.tab || '' };
  })()`);
  ok(tabRes?.before, '重绘前焦点在终端标签');
  ok(tabRes?.replaced, '标签已被重绘换成新节点');
  ok(tabRes?.after === tabRes?.id, `重绘把标签换成新节点后，焦点按 data-tab 回到同一标签（实际：${tabRes?.after}）`);

  console.log('2. 状态栏：agents 事件重绘后焦点仍在同一逻辑按钮');
  const sbRes = await ev(`(() => {
    const e = document.querySelector('#statusbar .sb-item[data-key="context"]');
    if (!e) return null;
    e.focus();
    const before = document.activeElement === e;
    __loom.bus.emit('agents');
    const active = document.activeElement;
    return { before, after: active?.closest?.('#statusbar') ? (active.dataset?.key || active.getAttribute('title') || '') : '' };
  })()`);
  ok(sbRes?.before, '状态栏上下文按钮存在并已获得焦点');
  ok(sbRes?.after === 'context', `重绘后焦点按 data-key 回到上下文按钮（实际：${sbRes?.after}）`);

  console.log('3. 总览：agents 事件重绘后焦点仍在同一 Agent 卡片');
  await ev(`(async () => { const u = await import('/js/util.js'); u.bus.emit('run', 'overview'); })()`);
  const run = await until(`(() => { const c = document.querySelector('.ov-card'); if (!c) return null; window.__oldCard = c; c.focus(); return document.activeElement === c ? c.dataset.run : null; })()`, '总览卡片');
  ok(await ev(`!!window.__oldCard`), '总览卡片存在并获得焦点');
  // A3: the wall morphs in place, so the focused card is never replaced.
  const ovRenders = await ev(`__loom.perf.snapshot()['render.overview'] || 0`);
  await ev(`(async () => { const u = await import('/js/util.js'); u.bus.emit('agents'); })()`);
  await until(`(__loom.perf.snapshot()['render.overview'] || 0) > ${ovRenders}`, '总览重绘');
  const cardFocus = await ev(`document.activeElement === window.__oldCard && window.__oldCard.isConnected ? window.__oldCard.dataset.run : 'replaced:' + (document.activeElement?.dataset?.run || '')`);
  ok(cardFocus === run, `重绘后焦点仍在同一个卡片节点上（实际：${cardFocus}）`);
  // The card's 「打断」 button (FT13-01) keeps focus too while the Agent
  // works; morph keeps the same node instead of rebuilding it. Mock control
  // goes with the token: a page fetch has no page key (sec-auth).
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await ev(`(async () => { const u = await import('/js/util.js'); u.bus.emit('agents'); })()`);
  const stopSel = `document.querySelector('.ov-card[data-run=${JSON.stringify(run)}]')?.parentElement.querySelector('.ov-stop')`;
  await until(`(() => { const b = ${stopSel}; if (!b) return false; window.__oldStop = b; b.focus(); return document.activeElement === b; })()`, '「打断」按钮获得焦点');
  await ev(`(async () => { const u = await import('/js/util.js'); u.bus.emit('agents'); })()`);
  await until(`!!${stopSel}`, '「打断」按钮仍在');
  ok(await ev(`document.activeElement === ${stopSel} && ${stopSel} === window.__oldStop`), '重绘后焦点仍在同一个「打断」节点上');
  // Pressing it stops the Agent: the button goes away and focus stays on the card.
  await ev(`${stopSel}.click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已打断'))`, '打断提示');
  await until(`!${stopSel} && document.activeElement?.dataset?.run === ${JSON.stringify(run)}`, '打断后焦点落在同一卡片');
  await apiPost(`/__mock/agents/${run}/state`, {});
  await ev(`(async () => { const o = await import('/js/overview.js'); o.closeOverview(); })()`);

  console.log('4. 侧栏工作区菜单：菜单打开期间侧栏重绘，关闭后焦点回到同一行的操作按钮');
  const wsRow = `.ws-row[data-ws=${JSON.stringify(ws.id)}]`;
  const moreLabel = await ev(`(() => { const b = document.querySelector(${JSON.stringify(wsRow)} + ' .row-more'); b.focus(); b.click(); return b.getAttribute('aria-label'); })()`);
  await until(`!!document.querySelector('.menu')`, '工作区菜单');
  const menuFocus = await ev(`!!document.activeElement?.closest?.('.menu')`);
  ok(menuFocus, '焦点在菜单内');
  await ev(`__loom.sidebar.render()`);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.menu')`, '菜单关闭');
  // The sidebar refresh (agents/terminals debounce, soon(), or a deferred
  // render) can land right after the menu restored focus. Force that redraw
  // here so the race is deterministic instead of load-dependent.
  await ev(`__loom.sidebar.render()`);
  const restored = await ev(`document.activeElement?.getAttribute?.('aria-label') || ''`);
  ok(restored === moreLabel, `关闭菜单后焦点回到同一行的 more 按钮（实际：${restored}）`);

  // A refresh that changes the row's own data replaces the row element (a
  // catalog read recreates the objects the row's signature is built from).
  // Focus must land on the same button inside the new row, not move up to the
  // row itself: the menu/dialog restored it to the button, and this render is
  // not the user's request to leave it.
  console.log('4b. 行元素被重建时，焦点仍在同一行的 more 按钮');
  const wsRowState = await ev(`(() => {
    const b = document.querySelector(${JSON.stringify(wsRow)} + ' .row-more'); b.focus();
    window.__oldWs = __loom.app.workspaces;
    __loom.app.workspaces = __loom.app.workspaces.map((w) => ({ ...w, name: w.name + '·' })); // the row's data changed: it is rebuilt
    __loom.sidebar.render();
    const el = document.activeElement;
    const out = el?.classList?.contains('row-more') && el.closest('.ws-row')?.dataset.ws === ${JSON.stringify(ws.id)};
    __loom.app.workspaces = window.__oldWs; delete window.__oldWs; __loom.sidebar.render();
    return !!out;
  })()`);
  ok(wsRowState, '行重建后焦点仍在同一行的 more 按钮');

  console.log('5. 选择工作目录：workspace-updated 重绘后焦点仍在同一目录项');
  await ev(`(async () => { const s = await import('/js/sidebar.js'); s.openDirectories(__loom.app.ws); })()`);
  await until(`!!document.querySelector('.dialog .directory-option[data-ctx]')`, '工作目录对话框');
  const dirRes = await ev(`(() => {
    const e = document.querySelector('.dialog .directory-option[data-ctx]'); if (!e) return null;
    const id = e.dataset.ctx;
    e.focus();
    const before = document.activeElement === e;
    __loom.bus.emit('workspace-updated', { ws: __loom.app.ws });
    return { id, before, after: document.activeElement?.dataset?.ctx || '' };
  })()`);
  ok(dirRes?.before, '目录项存在并获得焦点');
  ok(dirRes?.after === dirRes?.id, `重绘后焦点按 data-ctx 回到同一目录项（实际：${dirRes?.after}）`);
  await ev(`document.querySelector('.dialog')?.querySelector('[aria-label="关闭"]')?.click()`);
  await until(`!document.querySelector('.dialog')`, '工作目录对话框关闭');

  console.log('6. 对话框：打开期间侧栏重绘，关闭后焦点回到同一行的打开按钮');
  const openLabel = await ev(`(() => { const b = document.querySelector(${JSON.stringify(wsRow)} + ' .ws-focus'); b.focus(); b.click(); return b.getAttribute('aria-label'); })()`);
  await until(`!!document.querySelector('.dialog .focus-row')`, '关注仓库对话框');
  await ev(`__loom.sidebar.render()`);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.dialog')`, '关注仓库对话框关闭');
  await ev(`__loom.sidebar.render()`);
  const dlgFocus = await ev(`document.activeElement?.getAttribute?.('aria-label') || ''`);
  ok(dlgFocus === openLabel, `关闭对话框后焦点回到同一行的打开按钮（实际：${dlgFocus}）`);

  console.log('7. ⌘K 切换器：状态栏重绘后关闭，焦点回到同一逻辑按钮');
  const palOpen = await ev(`(() => { const b = document.querySelector('#statusbar [data-key="context"]'); b.focus(); b.click(); return !!document.querySelector('.palette'); })()`);
  ok(palOpen, '切换器打开且窗体持有焦点');
  await ev(`__loom.bus.emit('agents')`);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.palette')`, '切换器关闭');
  const palFocus = await ev(`document.activeElement?.dataset?.key || ''`);
  ok(palFocus === 'context', `切换器关闭后焦点按 data-key 回到切换上下文按钮（实际：${palFocus}）`);

  console.log('8. 用量面板：状态栏重绘后关闭，焦点回到同一逻辑按钮');
  const usageOpen = await ev(`(() => { const b = document.querySelector('#statusbar [data-key="usage"]'); if (!b) return false; b.focus(); b.click(); return !!document.querySelector('.usage-panel'); })()`);
  ok(usageOpen, '用量面板打开且窗体持有焦点');
  await ev(`__loom.bus.emit('agents')`);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.usage-panel')`, '用量面板关闭');
  const usageFocus = await ev(`document.activeElement?.dataset?.key || ''`);
  ok(usageFocus === 'usage', `用量面板关闭后焦点按 data-key 回到今日 Token 按钮（实际：${usageFocus}）`);

  console.log('9. 打开代码区和重新绘制标签后回到原终端');
  const focusPath = path.join(roots.api, 'focus.md');
  fs.writeFileSync(focusPath, 'focus sample');
  const codeTab = await ev(`__loom.term.focusedPane().id`);
  await ev(`__loom.bus.emit('open-path', {ws:__loom.app.wsId, path:${JSON.stringify(focusPath)}})`);
  await until(`__loom.term.focusedPane()?.activeDocument?.sourceInput?.isConnected`, '打开原生文件');
  await ev(`__loom.term.refreshTabs()`);
  await ev(`document.querySelector('.reader-open').click()`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term===${JSON.stringify(codeTab)}`, '回到终端的输入区');
  ok(await ev(`__loom.term.focusedPane().id===${JSON.stringify(codeTab)} && !document.querySelector('#code iframe')`), '切回之前的终端并保留键盘焦点');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (errors.length) console.error('页面错误：\n' + errors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || failures.length || errors.length ? 'E2E（focus-rerender）失败' : `E2E（focus-rerender）通过（${results.length} 项断言）`);
  if (failures.length) for (const f of failures) console.error('失败：' + f);
  process.exit(failed || failures.length || errors.length ? 1 : 0);
}
