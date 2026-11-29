#!/usr/bin/env node
// The page side of the keyboard hand-back between a native browser view and Argo's page (LD
// item of mac_perf round 4), against a stand-in for the Mac shell.
//
// The native view and Argo's page share one first responder. A view that holds the keyboard and
// goes out of sight (pane closed, tab switched, a popup opened over it) must not keep it, or typing
// goes nowhere until the user clicks the page. The shell hands the keyboard to the page; this
// script checks what the page owes it:
//
//   1. `browserOverlay` says whether a popup covering a pane holds the page's focus (a menu's
//      first item, the palette's input: the shell hands the keyboard over) or not (a toast: the
//      user keeps typing into the page behind it), and, once the popups are gone, whether the
//      page's focus is back on a view's placeholder (the shell gives the keyboard back).
//   2. `focusReturn` (the shell took the keyboard from a view that went away): DOM focus on
//      nothing, on an element that is gone or hidden, or on a view's placeholder moves to the current
//      pane (a terminal just split off); focus on anything that takes keys stays where it is.
//
//   node web/dev/e2e-browser-focus.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a throwaway HOME and a random
// port. window.webkit.messageHandlers.loom records every post in full and plays the shell's side of
// the test plays the shell's `zoom` events and seeds the tab catalog the server owns. Never touches a real Loom server.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-focus-home-'));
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

// The shell's side of the exchange, installed before any page script runs: every post is kept whole.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__posts = [];
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', links: { '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11': { connection: 'live' } } };
  // The new shell announces its native capabilities before page scripts (D49).
  window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update'] } };
  window.__overlayPosts = () => window.__posts.filter((m) => m.type === 'browserOverlay').map((m) => ({ n: m.rects.length, focus: m.focus, view: m.view }));
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push(JSON.parse(JSON.stringify(m)));
  } } } };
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
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}

const tabOf = (id) => ({ id, owner: 'user', url: `https://console.example.com/${id}`, title: `控制台 ${id}` });
const pane = `__loom.browser._debug.panes.values().next().value`;
const overlays = () => ev('window.__overlayPosts()');
const last = async () => (await overlays()).at(-1);
// Where DOM focus is, in words the assertions can read.
const where = () => ev(`(() => { const a = document.activeElement; if (!a || a === document.body) return 'body'; if (a.classList.contains('bw-view')) return 'view'; if (a.classList.contains('bw-addr')) return 'addr';
  if (a.closest('.menu')) return 'menu'; const p = a.closest('.pane')?.dataset.pane; return p ? p.split(':')[0] : a.tagName.toLowerCase() + '.' + a.className; })()`);

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'focus', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const shell = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.web, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'plain', context: 'root:' + roots.web });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})?.el?.isConnected`, '终端窗格挂载');
  await until(`__loom.browser._debug.revision >= 1`, '页面读完了服务端的初始标签目录');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: [tabOf('tab-a'), tabOf('tab-b')], active: 'tab-a' });
  await until(`__loom.browser._debug.tabs.length === 2`, '页面收到播种的两个标签');
  // The browser pane is split off the terminal (a link opened in Argo), so both are on screen.
  await ev(`__loom.bus.emit('open-url', { url: 'https://console.example.com/tab-a', force: 'argo', ctx: ${JSON.stringify('root:' + roots.web)}, key: ${JSON.stringify('terminal:' + shell.id)} })`);
  await until(`!!__loom.browser._debug.panes.size`, '浏览器窗格出现在终端旁边');
  await ev(`${pane}.show('tab-a', { quiet: true })`);
  await until(`${pane}?.cur()?.id === 'tab-a' && ${pane}.view.getBoundingClientRect().width > 0`, '窗格显示 tab-a');
  await sleep(300);
  const view = `${pane}.view`;
  const zoom = (level) => ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'zoom', ws: __loom.app.wsId, tab: 'tab-a', level: ${level}, mode: 'adaptive' })`);
  const closeMenuByKey = () => ev(`document.querySelector('.menu')?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);

  console.log('1. 浏览器视图上方的弹层：是否占着页面的键盘焦点');
  await ev(`${view}.focus()`);
  ok(await where() === 'view', 'DOM 焦点在浏览器视图的占位元素上（键盘属于原生视图）');
  await zoom(0.67);
  await ev(`${pane}.zoomBtn.click()`);
  await until(`!!document.querySelector('.menu') && document.activeElement?.closest('.menu')`, '菜单打开、第一项拿到焦点');
  await until(`window.__overlayPosts().at(-1)?.focus === true`, '壳收到「弹层占着页面焦点」');
  let o = await last();
  ok(o.n >= 1 && o.focus === true && o.view === null, `菜单盖住视图且占着焦点：${JSON.stringify(o)}（壳据此把键盘交给页面）`);
  await shot('menu-over-pane');
  await closeMenuByKey();
  await until(`!document.querySelector('.menu')`, 'Esc 关闭菜单');
  await until(`window.__overlayPosts().at(-1)?.n === 0`, '壳收到「弹层没了」');
  o = await last();
  ok(o.n === 0 && o.focus === false && o.view === 'tab-a', `菜单关了、焦点回到 tab-a 的占位元素：${JSON.stringify(o)}（壳据此把键盘还给视图）`);
  ok(await where() === 'view', '菜单关闭后 DOM 焦点确实回到占位元素');

  console.log('   toast 盖住视图：没有焦点，用户可以继续往页面里打字');
  const before = (await overlays()).length;
  await ev(`(() => { const r = ${view}.getBoundingClientRect(); const t = document.createElement('div'); t.className = 'toast'; t.id = 'e2e-toast'; t.setAttribute('data-native-overlay', '');
    Object.assign(t.style, { position: 'fixed', left: (r.left + 20) + 'px', top: (r.top + 20) + 'px', width: '160px', height: '40px' }); document.body.append(t); })()`);
  await until(`window.__overlayPosts().length > ${before}`, '壳收到 toast 的矩形');
  o = await last();
  ok(o.n >= 1 && o.focus === false && o.view === 'tab-a', `toast 盖住视图但没有占焦点：${JSON.stringify(o)}（壳不会抢走键盘）`);
  ok(await where() === 'view', 'toast 出现后 DOM 焦点仍在占位元素上');
  await ev(`document.getElementById('e2e-toast').remove()`);
  await until(`window.__overlayPosts().at(-1)?.n === 0`, 'toast 消失');

  console.log('   命令面板盖住视图：输入框拿到焦点，关闭后焦点回到原处');
  ok(await ev(`window.loom.command('commandPalette')`), '打开命令面板');
  await until(`document.activeElement?.tagName === 'INPUT' && !!document.activeElement.closest('.backdrop, #overlays, .palette')`, '面板的输入框拿到焦点');
  await until(`window.__overlayPosts().at(-1)?.focus === true`, '壳收到面板占着页面焦点');
  o = await last();
  ok(o.n >= 1 && o.focus === true, `面板盖住视图且占着焦点：${JSON.stringify(o)}`);
  await ev(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.backdrop')`, 'Esc 关闭面板');
  await until(`window.__overlayPosts().at(-1)?.n === 0`, '壳收到「面板没了」');
  o = await last();
  console.log(`    面板关闭后的消息：${JSON.stringify(o)}；DOM 焦点：${await where()}`);
  ok(o.n === 0 && o.focus === false, '面板关闭：壳收到没有弹层、没有焦点');

  console.log('2. 壳从离开的视图收回键盘（focusReturn）：页面把焦点放到有意义的地方');
  const focusTerminal = async (msg) => {
    await until(`(() => { const a = document.activeElement; return a?.closest('.pane')?.dataset.pane?.startsWith('terminal:') && a.tagName !== 'BODY'; })()`, msg);
    ok(true, msg);
  };
  const returnFocus = () => ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'focusReturn', tab: 'tab-a' })`);
  // The pane the focus belongs to is the terminal split off beside the browser.
  await ev(`__loom.term.revealPane('terminal:' + ${JSON.stringify(shell.id)}, { focus: true }); 0`);
  await focusTerminal('终端窗格有焦点');
  await ev(`document.activeElement.blur()`);
  ok(await where() === 'body', '焦点无处可去（body）');
  ok(await returnFocus(), '页面处理 focusReturn');
  await focusTerminal('焦点回到当前窗格的终端');
  // L4 (review_bmerge): the host the page just left parks its view and hands the
  // keyboard back under its own hostID; the page's focus still lands somewhere.
  await ev(`document.activeElement.blur()`);
  ok(await where() === 'body', '焦点无处可去（body）');
  ok(await ev(`window.loom.browser({ hostID: 'aaaaaaaa-0000-4000-8000-00000000000a', type: 'focusReturn', tab: 'tab-a' })`), '刚离开的主机发来的 focusReturn 也被处理');
  await focusTerminal('焦点回到当前窗格的终端（离开的主机交还键盘）');
  console.log('   焦点在已经不在 DOM 里的元素上');
  await ev(`(() => { const i = document.createElement('input'); i.id = 'e2e-gone'; document.body.append(i); i.focus(); i.remove(); })()`);
  await ev(`document.activeElement?.blur?.()`);
  await returnFocus();
  await focusTerminal('焦点回到当前窗格的终端（原来的元素已不在 DOM）');
  console.log('   焦点在浏览器视图的占位元素上（视图被收走键盘），而当前窗格是旁边的终端');
  await ev(`${view}.focus()`);
  await ev(`__loom.term.notePaneFocus('terminal:' + ${JSON.stringify(shell.id)})`);
  ok(await where() === 'view', '焦点在占位元素上');
  await returnFocus();
  await focusTerminal('焦点从占位元素移到了当前窗格的终端');
  console.log('   焦点在能收键盘的地方：不动');
  for (const [name, setup] of [
    ['地址栏', `${pane}.addr.focus()`],
    ['终端', `__loom.term.paneOf(${JSON.stringify(shell.id)}).focus()`],
  ]) {
    await ev(setup);
    await sleep(100);
    const was = await where();
    await returnFocus();
    await sleep(250);
    ok(await where() === was, `焦点在${name}上：focusReturn 不动它（${was}）`);
  }
  await ev(`window.loom.command('commandPalette')`);
  await until(`document.activeElement?.tagName === 'INPUT' && !!document.activeElement.closest('.backdrop, #overlays, .palette')`, '面板的输入框拿到焦点');
  await returnFocus();
  await sleep(250);
  ok(await ev(`document.activeElement?.tagName === 'INPUT' && !!document.activeElement.closest('.backdrop, #overlays, .palette')`), '焦点在面板的输入框里：focusReturn 不抢它');
  await ev(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.backdrop')`, '关闭面板');

  console.log('   关掉浏览器窗格后，旁边的终端有焦点，focusReturn 之后仍然有');
  await ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).focus()`);
  await until(`document.activeElement === __loom.term.paneOf(${JSON.stringify(shell.id)}).term.textarea`, '页面终端拥有 DOM 焦点');
  ok(await ev(`window.loom.browser({type:'focus',hostID:__loom.activeHostID(),ws:${JSON.stringify(ws.id)},tab:${pane}.cur().id,pane:${pane}.key})`), '壳确认原生网页接管键盘');
  ok(await ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(shell.id)}).term.textarea && __loom.term.focusedPane()?.key === ${pane}.key`), '原生网页拥有命令焦点，保留页面终端的 DOM 焦点');
  await ev(`window.loom.command('closeTab')`);
  await until(`!document.querySelector('.pane.bw-pane')`, '浏览器窗格关闭');
  await focusTerminal('关掉浏览器窗格后旁边的终端拿到焦点');
  const termKey = await ev(`document.activeElement.closest('.pane').dataset.pane`);
  await returnFocus();
  await sleep(250);
  ok(await ev(`document.activeElement.closest('.pane')?.dataset.pane`) === termKey, `焦点仍在刚才的终端 ${termKey}`);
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
  console.log(failed || realErrors.length ? 'E2E（browser-focus）失败' : `E2E（browser-focus）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
