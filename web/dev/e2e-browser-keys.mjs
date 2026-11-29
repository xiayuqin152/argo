#!/usr/bin/env node
// Browser-pane keyboard and in-page find (feature 1), on the Mac shell's engine:
// Playwright WebKit with a stand-in for the WKScriptMessageHandler bridge.
//
//   1. ⌘F with an Argo browser pane focused opens the compact find bar; typing
//      posts one `find` browser op. WKWebView.find has no count or index, so
//      the bar says only 有匹配 or 没有匹配 (D47).
//   2. Enter / ⇧Enter / ⌘G / ⇧⌘G step next/previous; Esc closes the bar and
//      gives the keyboard back to the page view (`keyboard` target tab).
//   3. The same works while the native page view holds the first responder
//      (the Mac menu injects the pane's focus event, then runs `find`).
//   4. ⌘L focuses+selects the address, ⌘R/⌘[/⌘] reload/back/forward — only on
//      a focused browser pane.
//   5. With a terminal focused, ⌘F is still the terminal search and ⌘L does
//      not touch the address bar.
//   6. A standard CJK composition order (last input isComposing:true, then
//      compositionend and no input) searches on compositionend.
//   7. A same-URL refresh clears the old verdict; a covered page view answers
//      「网页被浮层遮住」; ⌘R always reloads; DOM focus outside the pane (with
//      the pane still the tab's last focus) leaves the new keys inert.
//  13. Delete on a focused tab moves the keyboard to its right neighbour, else
//      its left one, else the address bar (FT61-05, like terminal tabs).
//
// WebKit is required (the Mac uses WKWebView): when Playwright/WebKit is not
// installed the script fails with 「WebKit 环境不可用」 and exit 3, never a
// silent skip. Source /tmp/mac_perf-wk/wk-env.sh for the WPE EGL/lib paths.
//
//   node web/dev/e2e-browser-keys.mjs [--shots DIR] [--keep] [--engine chromium]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/browser_keys-evidence');
const KEEP = argv.includes('--keep');
const ENGINE = opt('--engine', 'webkit');
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  try {
    const { createRequire } = await import('node:module');
    return createRequire(import.meta.url)('playwright-core');
  } catch {
    throw Object.assign(new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`), { kind: 'unavailable' });
  }
}

async function launch(pw) {
  if (ENGINE === 'chromium') {
    const exec = process.env.LOOM_CHROME;
    if (!exec || !fs.existsSync(exec)) throw Object.assign(new Error('LOOM_CHROME 没有指向 Chromium'), { kind: 'unavailable' });
    return pw.chromium.launch({ executablePath: exec, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
  }
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
  if (!fs.existsSync(cache) || !fs.readdirSync(cache).some((n) => /^webkit/.test(n))) {
    throw Object.assign(new Error(`没有找到 Playwright WebKit（${cache}）`), { kind: 'unavailable' });
  }
  try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
  catch (e) { throw Object.assign(new Error(`Playwright WebKit 启动失败：${e.message.split('\n')[0]}`), { kind: 'unavailable' }); }
}

async function startMock(home) {
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
  let out = '', err = '';
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => {
      out += d;
      const m = out.match(/LOOM_MOCK (.*)/);
      if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); }
    });
    proc.stderr.on('data', (d) => { err += d; });
    proc.once('exit', (c) => { clearTimeout(timer); reject(new Error(`mock 退出 ${c}: ${err}`)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const api = async (method, route, body) => {
    const r = await fetch(base + route, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw new Error(`${method} ${route}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const stop = async () => {
    if (proc.exitCode !== null || proc.signalCode !== null) return;
    const exited = new Promise((r) => proc.once('exit', r));
    proc.kill('SIGKILL');
    await Promise.race([exited, sleep(3000)]);
  };
  return { roots, info, base, api, stop };
}

let mock = null, browser = null, context = null, page = null, runHome = null;
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
let failed = null;
let shotSeq = 0;
const shot = async (name) => {
  if (!page) return;
  try { await page.screenshot({ path: path.join(SHOTS, `${String(++shotSeq).padStart(2, '0')}-${name}.png`) }); } catch { /* evidence only */ }
};

try {
  runHome = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-keys-'));
  mock = await startMock(runHome);
  const { roots, info, api } = mock;
  const { project, workspace } = await api('POST', '/api/projects', { name: 'Keys', path: roots.container });
  for (const p of [roots.api, roots.web]) await api('POST', `/api/projects/${project.id}/roots`, { path: p });
  const ws = await api('PUT', `/api/workspaces/${workspace.id}`, { focus: [roots.api, roots.web] });
  const term = await api('POST', '/api/terminals', {
    ws: ws.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'keys', context: 'root:' + roots.api,
  });
  const tabs = [
    { id: 'tab-a', owner: 'user', url: 'https://console.example.com/a', title: '控制台 A' },
    { id: 'tab-b', owner: 'user', url: 'https://console.example.com/b', title: '控制台 B' },
  ];
  await api('POST', `/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs, active: 'tab-a' });

  const pw = await loadPlaywright();
  browser = await launch(pw);
  context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
  await context.addInitScript(() => {
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.__nativeMessages = [];
    window.__kbAt = [];
    window.webkit = { messageHandlers: { loom: { postMessage(m) {
      window.__nativeMessages.push(JSON.parse(JSON.stringify(m)));
      // BH-NEXT-06: what the page looked like at the moment it asked the shell
      // for the keyboard. The shell's makeFirstResponder runs after this.
      if (m?.type === 'browser' && m.op === 'keyboard') {
        window.__kbAt.push({ target: m.target, find: !!document.querySelector('.bw-find'), active: document.activeElement?.className || '' });
      }
      try { window.__toHost?.(m); } catch {}
    } } } };
    window.loomNative = { hostID: 'keys-fixture' };
    // The new shell announces its native capabilities before page scripts (D49).
    window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update'] } };
  });
  // The shell's half of the test: browsers ops are recorded, and find/history
  // answers are pushed back as `window.loom.browser` events (what BrowserTabs
  // does after WKWebView.find and a visit commit).
  let catalog = tabs, activeTab = 'tab-a', holdClose = false, heldClose = null;
  const setCatalog = (next, active) => api('POST', `/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: next, active });
  // The shell answers as the host the request named (one window, every host).
  const push = (event) => { void page?.evaluate((e) => window.loom?.browser?.(e), event).catch(() => {}); };
  await context.exposeBinding('__toHost', async (_src, m) => {
    if (!m || m.type !== 'browser') return;
    if (m.op === 'find') {
      // WKWebView.find would highlight here; the fixture reports only whether
      // there is a match (the real API has no count or index).
      const found = !String(m.query || '').includes('不存在');
      push({ type: 'find', hostID: m.hostID, ws: m.ws, tab: m.tab, query: m.query, found });
      return;
    }
    if (m.op === 'browserHistory') {
      // The address completion is exercised by e2e-browser-address.mjs.
      return;
    }
    if (m.op === 'keyboard') return;
    if (m.op === 'activate') { activeTab = m.tab; await setCatalog(catalog, activeTab); return; }
    if (m.op === 'navigate') { catalog = catalog.map((t) => (t.id === m.tab ? { ...t, url: m.url, title: m.url } : t)); await setCatalog(catalog, activeTab); return; }
    if (m.op === 'open') { const id = 'n' + (catalog.length + 1); catalog = [...catalog, { id, owner: 'user', url: m.url, title: m.url }]; activeTab = id; await setCatalog(catalog, activeTab); return; }
    if (m.op === 'close' && holdClose) { heldClose = m.tab; return; }
    if (m.op === 'close') { catalog = catalog.filter((t) => t.id !== m.tab); activeTab = catalog[0]?.id || null; await setCatalog(catalog, activeTab); }
  });

  page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', (e) => pageErrors.push(String(e)));
  page.on('console', (m) => {
    const text = m.text();
    // WebKit reports a websocket that the page itself closes while a terminal
    // tab is going away; the same transient is filtered by e2e-focus-rerender.
    if (m.type() === 'error' && !/WebSocket connection to .* failed: WebSocket is closed before the connection is established/.test(text)) pageErrors.push('console: ' + text);
    else if (m.type() === 'warning') console.log('    [console.warn]', text);
  });
  const ev = (js) => page.evaluate(js);
  const until = async (js, what, timeout = 15000) => {
    const end = Date.now() + timeout;
    let last;
    while (Date.now() < end) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(50);
    }
    throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 300)}）`);
  };
  const posts = (op) => ev(`window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === ${JSON.stringify(op)})`);
  const findPosts = () => posts('find');
  const keyDown = (key, code, extra = {}) => ev(`window.dispatchEvent(new KeyboardEvent('keydown', Object.assign({ key: ${JSON.stringify(key)}, code: ${JSON.stringify(code)}, bubbles: true, cancelable: true }, ${JSON.stringify(extra)})))`);
  const focusBrowser = async () => {
    const id = await ev(`__loom.browser._debug.panes.keys().next().value`);
    await ev(`__loom.term.revealPane('browser:' + ${JSON.stringify(id)}, { focus: true }); 0`);
    await until(`__loom.term.focusedPane()?.kind === 'browser'`, '焦点在浏览器窗格');
    return 'browser:' + id;
  };
  const focusNativeView = async (paneKey) => {
    // What BrowserTabs posts when the user clicks into the native WKWebView.
    await ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'focus', ws: __loom.app.wsId, pane: ${JSON.stringify(paneKey)}, tab: 'tab-a' })`);
  };

  await page.goto(info.url);
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await until(`__loom.browser._debug.tabs.length === 2`, '目录里的两个标签');
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-a' })`), '创建浏览器窗格');
  await until(`document.querySelector('.bw-pane .bw-tab')`, '浏览器窗格显示标签');
  await until(`__loom.term.paneOf(${JSON.stringify(term.id)})`, '终端挂载');

  console.log('1. 浏览器窗格获得焦点：⌘F 打开页内查找条');
  const paneKey = await focusBrowser();
  let kbFrom = await ev(`window.__kbAt.length`);
  await keyDown('f', 'KeyF', { metaKey: true });
  await until(`!!document.querySelector('.bw-find')`, '⌘F 打开查找条');
  ok(await ev(`document.activeElement?.classList.contains('bw-find-input')`), '焦点在查找条输入框');
  let kb = await posts('keyboard');
  ok(kb.at(-1)?.target === 'page' && kb.at(-1)?.tab === 'tab-a', '键盘交给 Argo 页面（target=page）');
  // Every request ⌘F made, not only the last: one sent before the bar was in
  // the DOM would hand the shell's first responder to a page with no input.
  const kbAt = await ev(`window.__kbAt.slice(${kbFrom})`);
  ok(kbAt.length > 0 && kbAt.every((k) => k.target === 'page' && k.find && /bw-find-input/.test(k.active)),
    `要键盘时查找条已插入 DOM、DOM 焦点已在输入框（BH-NEXT-06）：${JSON.stringify(kbAt)}`);
  await shot('find-open');

  console.log('2. 输入与 Enter / ⇧Enter / ⌘G');
  await page.keyboard.type('客户');
  await until(`window.__nativeMessages.some((m) => m.op === 'find' && m.query === '客户')`, '输入后发出 find');
  let fp = await findPosts();
  ok(fp.at(-1).query === '客户' && fp.at(-1).direction === 'next', `发出 find：${JSON.stringify(fp.at(-1))}`);
  ok(!('count' in fp.at(-1)), '页面不再请求计数（WKWebView.find 没有计数）');
  await until(`document.querySelector('.bw-find-count')?.textContent === '有匹配'`, '壳回答后只说有匹配');
  const n = (await findPosts()).length;
  await page.keyboard.press('Enter');
  await until(`window.__nativeMessages.filter((m) => m.op === 'find').length === ${n + 1}`, 'Enter 发下一条');
  fp = await findPosts();
  ok(fp.at(-1).direction === 'next', 'Enter 是 next');
  ok(await ev(`document.querySelector('.bw-find-count')?.textContent === '有匹配'`), '步进后仍只有有匹配/没有匹配');
  await page.keyboard.press('Shift+Enter');
  await until(`window.__nativeMessages.filter((m) => m.op === 'find').at(-1)?.direction === 'prev'`, '⇧Enter 是 prev');
  await keyDown('g', 'KeyG', { metaKey: true });
  await until(`window.__nativeMessages.filter((m) => m.op === 'find').at(-1)?.direction === 'next'`, '⌘G 是 next');
  await keyDown('g', 'KeyG', { metaKey: true, shiftKey: true });
  await until(`window.__nativeMessages.filter((m) => m.op === 'find').at(-1)?.direction === 'prev'`, '⇧⌘G 是 prev');
  await shot('find-verdict');

  console.log('3. 输入法：标准顺序（最后一个 input 仍是 isComposing:true，之后只有 compositionend）');
  const before = (await findPosts()).length;
  await ev(`(() => {
    const el = document.querySelector('.bw-find-input');
    el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    el.value = '客户列表';
    el.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: true, data: '客户列表' }));
  })()`);
  await sleep(250);
  ok((await findPosts()).length === before, '组合中（isComposing）不发出 find');
  await ev(`document.querySelector('.bw-find-input').dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }))`);
  await until(`window.__nativeMessages.some((m) => m.op === 'find' && m.query === '客户列表')`, 'compositionend 后立刻用上屏文字查找');

  console.log('4. Esc 关闭查找条并把键盘交还网页视图');
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('.bw-find')`, 'Esc 关闭查找条');
  kb = await posts('keyboard');
  ok(kb.at(-1)?.target === 'tab' && kb.at(-1)?.tab === 'tab-a', '键盘交还标签的网页视图（target=tab）');

  console.log('5. 原生 WKWebView 持有 first responder 时，菜单的 ⌘F 同样有效');
  await focusNativeView(paneKey);
  kbFrom = await ev(`window.__kbAt.length`);
  const beforeFind = await ev(`JSON.stringify({ kind: __loom.term.focusedPane()?.kind, key: __loom.term.focusedPane()?.key, native: __loom.term.focusedPane()?.native, cur: __loom.term.focusedPane()?.cur()?.id, open: __loom.term.focusedPane()?.findUI?.state?.open })`);
  ok(await ev(`window.loom.command('find') === true`), '菜单命令 find 被页面处理；现场 ' + beforeFind);
  await until(`!!document.querySelector('.bw-find')`, '原生视图焦点下查找条也打开');
  const kbNative = await ev(`window.__kbAt.slice(${kbFrom})`);
  ok(kbNative.length > 0 && kbNative.every((k) => k.target === 'page' && k.find && /bw-find-input/.test(k.active)),
    `原生视图持有键盘时，向壳要键盘也在 DOM 插入与 focus 之后（BH-NEXT-06）：${JSON.stringify(kbNative)}`);
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('.bw-find')`, '关闭');

  console.log('5b. 查找结果的边界');
  await focusBrowser();
  await keyDown('f', 'KeyF', { metaKey: true });
  await until(`document.querySelector('.bw-find-input')?.value === '客户列表' && document.querySelector('.bw-find-count')?.textContent === '有匹配'`, '重新打开并得到有匹配');
  // A same-URL document commit (⌘R, form re-post) resets the old verdict.
  await ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'findReset', ws: __loom.app.wsId, tab: 'tab-a' })`);
  await until(`document.querySelector('.bw-find-count')?.textContent === ''`, '同 URL 刷新清空旧查找结果');
  // A covered page view cannot run WKWebView.find; the shell says so.
  await ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'find', ws: __loom.app.wsId, tab: 'tab-a', query: '客户列表', found: false, unavailable: true })`);
  await until(`document.querySelector('.bw-find-count')?.textContent === '网页被浮层遮住'`, '被浮层遮住时给出提示');
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('.bw-find')`, '关闭');

  console.log('6. ⌘L / ⌘R / ⌘[ / ⌘] 只在浏览器窗格有焦点时生效');
  await focusBrowser();
  await keyDown('l', 'KeyL', { metaKey: true });
  await until(`document.activeElement === document.querySelector('.bw-addr')`, '⌘L 聚焦地址栏');
  ok(await ev(`(() => { const a = document.querySelector('.bw-addr'); return a.selectionStart === 0 && a.selectionEnd === a.value.length && a.value.length > 0; })()`), '⌘L 全选地址');
  ok((await posts('keyboard')).at(-1)?.target === 'page', '⌘L 也把键盘交给 Argo 页面');
  ok(await ev(`window.loom.command('browserFocusAddress') === true`), 'browserFocusAddress 命令被处理');
  const r0 = (await posts('reload')).length, b0 = (await posts('back')).length, f0 = (await posts('forward')).length;
  await keyDown('r', 'KeyR', { metaKey: true });
  await until(`window.__nativeMessages.filter((m) => m.op === 'reload').length === ${r0 + 1}`, '⌘R 刷新');
  await keyDown('[', 'BracketLeft', { metaKey: true });
  await until(`window.__nativeMessages.filter((m) => m.op === 'back').length === ${b0 + 1}`, '⌘[ 后退');
  await keyDown(']', 'BracketRight', { metaKey: true });
  await until(`window.__nativeMessages.filter((m) => m.op === 'forward').length === ${f0 + 1}`, '⌘] 前进');
  ok((await posts('reload')).at(-1).tab === 'tab-a' && (await posts('back')).at(-1).tab === 'tab-a', '导航操作指向当前标签');
  // F8: ⌘R is always reload, even while the page is loading (the old code
  // turned the second press into stop).
  await setCatalog([{ ...tabs[0], loading: true }, tabs[1]], 'tab-a');
  await until(`__loom.browser._debug.tabs.find((t) => t.id === 'tab-a')?.loading === true`, '标签处于加载中');
  const r1 = (await posts('reload')).length, s1 = (await posts('stop')).length;
  await keyDown('r', 'KeyR', { metaKey: true });
  await keyDown('r', 'KeyR', { metaKey: true });
  await sleep(150);
  ok((await posts('reload')).length === r1 + 2 && (await posts('stop')).length === s1, '连按两次 ⌘R 都发 reload，没有 stop');
  await shot('address-focused');

  console.log('7. 终端获得焦点：⌘F 仍是终端搜索，⌘L 不动地址栏');
  await ev(`__loom.term.newTerminal()`);
  await until(`__loom.term.focusedPane()?.kind === 'terminal'`, '焦点在终端窗格');
  await keyDown('f', 'KeyF', { metaKey: true });
  await until(`!!document.querySelector('.term-search')`, '⌘F 打开终端搜索');
  ok(await ev(`!document.querySelector('.bw-find')`), '浏览器查找条没有打开');
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('.term-search')`, 'Esc 关闭终端搜索');
  await ev(`document.querySelector('.bw-addr').blur()`);
  const addrBeforeL = await ev(`document.querySelector('.bw-addr').value`);
  const l0 = (await posts('keyboard')).length;
  await keyDown('l', 'KeyL', { metaKey: true });
  await sleep(150);
  ok(await ev(`document.activeElement !== document.querySelector('.bw-addr')`), '⌘L 没有聚焦浏览器地址栏');
  ok(await ev(`window.loom.command('browserFocusAddress') === false`), 'browserFocusAddress 在终端焦点下不处理');
  ok((await posts('keyboard')).length === l0, '也没有向壳要键盘');
  ok(await ev(`window.loom.command('browserReload') === false && window.loom.command('browserBack') === false && window.loom.command('browserForward') === false`), '⌘R ⌘[ ⌘] 在终端焦点下都不处理');
  ok(await ev(`document.querySelector('.bw-addr').value === ${JSON.stringify(addrBeforeL)} && document.activeElement !== document.querySelector('.bw-addr')`),
    '终端焦点按 ⌘L 不改变 DOM 焦点、不改地址');
  await shot('terminal-focus');

  console.log('8. DOM 焦点在窗格之外的输入框时，新键位不生效');
  await focusBrowser();
  await ev(`(() => {
    let i = document.getElementById('__focus_probe');
    // Keep the probe outside panes in a stable container. The status bar is
    // rebuilt on live metric events and would remove an artificial child.
    if (!i) { i = document.createElement('input'); i.id = '__focus_probe'; document.getElementById('sidebar').append(i); }
    i.focus();
  })()`);
  await until(`document.activeElement?.id === '__focus_probe'`, '焦点在窗格外的输入框');
  ok(await ev(`__loom.term.focusedPane()?.kind === 'browser'`), '窗格仍是标签的最后焦点（旧判定会误判）');
  const b1 = (await posts('back')).length;
  await keyDown('[', 'BracketLeft', { metaKey: true });
  await sleep(150);
  ok((await posts('back')).length === b1, '⌘[ 不让隐藏的网页后退');
  ok(await ev(`window.loom.command('browserBack') === false && window.loom.command('browserReload') === false && window.loom.command('browserFocusAddress') === false`),
    '窗格外 DOM 焦点时 ⌘L/⌘R/⌘[ 都不处理');
  // The review's exact case: a settings-page input has the DOM focus while the
  // browser pane is still the tab's last-focused pane.
  await ev(`window.loom.command('settingsPanel')`);
  await until(`document.querySelector('.settings-content')`, '设置页打开');
  await ev(`(() => {
    let i = document.getElementById('__settings_probe');
    if (!i) { i = document.createElement('input'); i.id = '__settings_probe'; document.querySelector('.settings-content').append(i); }
    i.focus();
  })()`);
  await until(`document.activeElement?.id === '__settings_probe'`, '焦点在设置页输入框');
  const b2 = (await posts('back')).length;
  await keyDown('[', 'BracketLeft', { metaKey: true });
  await sleep(150);
  ok((await posts('back')).length === b2, '设置页输入框获得焦点时 ⌘[ 不让网页后退');
  ok(await ev(`window.loom.command('browserBack') === false`), '设置页输入框焦点下 browserBack 不处理');

  console.log('9. 点击窗格头部的空白处后，新键位仍生效（B-3）');
  await page.getByRole('button', { name: '返回工作区' }).click();
  await until(`!document.querySelector('.settings-nav')?.offsetParent`, '设置页关闭');
  await ev(`__loom.term.revealPane(${JSON.stringify(paneKey)}, { focus: true }); 0`);
  await until(`document.querySelector('.bw-head .bw-globe')?.offsetParent !== null`, '浏览器窗格可见');
  // The globe is a non-focusable decorative part of the pane header: a real
  // click there is the "blank area of the pane" case.
  await page.locator('.bw-head .bw-globe').click();
  await until(`document.activeElement === document.body || document.activeElement === document.documentElement`, '点击空白处后 DOM 焦点在 body');
  ok(await ev(`__loom.term.focusedPane()?.kind === 'browser'`), '点击后窗格仍是 tab.focus');
  await keyDown('l', 'KeyL', { metaKey: true });
  await until(`document.activeElement === document.querySelector('.bw-addr')`, '点空白后 ⌘L 生效');
  const b3 = (await posts('reload')).length;
  await keyDown('r', 'KeyR', { metaKey: true });
  await until(`window.__nativeMessages.filter((m) => m.op === 'reload').length === ${b3 + 1}`, '点空白后 ⌘R 生效');

  console.log('10. 目录推送换标签时关闭查找栏与地址补全（C1-06）');
  await focusBrowser();
  await keyDown('f', 'KeyF', { metaKey: true });
  await until(`!!document.querySelector('.bw-find')`, '查找栏打开');
  await page.keyboard.type('客户');
  await until(`window.__nativeMessages.some((m) => m.op === 'find' && m.query === '客户')`, '查找请求已发出');
  // Suggestions come from the shell in a real window; here feed the pane the
  // same candidate list so the list is open when the catalog changes. Focus the
  // address the way ⌘L does: an implicit focus is bounced back to the open find
  // query, and the address's blur timer would then close the list again 120 ms
  // later (under load the poll below could miss that window).
  await ev(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; p.focusAddress(); })()`);
  await ev(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; p.applyCandidates([{ url: 'https://console.example.com/b', title: '控制台 B' }]); })()`);
  await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !p.addrDrop.hidden && p.findUI.state.open; })()`,
    '查找栏与地址补全同时打开');
  // An Agent closed tab-a; the directory move puts the pane on tab-b.
  await setCatalog([{ id: 'tab-b', owner: 'user', url: 'https://console.example.com/b', title: '控制台 B' }], 'tab-b');
  await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return p.st.tab === 'tab-b'; })()`,
    '目录推送把窗格换到 tab-b');
  ok(await ev(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return p.findUI.state.open === false && p.addrDrop.hidden === true; })()`),
    '换标签后查找栏与地址补全一起关闭');
  ok(!(await ev(`!!document.querySelector('.bw-find')`)), '查找栏的 DOM 也移除');
  await shot('catalog-switch-closes-find');

  console.log('11. 关闭开着查找条的窗格：全局查找条与待发的查找一起清掉（BH-NEXT-05）');
  const firstKey = await focusBrowser();
  await keyDown('f', 'KeyF', { metaKey: true });
  await until(`!!document.querySelector('.bw-find')`, '查找条打开');
  ok(await ev(`__loom.browser._debug.findBar === __loom.term.focusedPane()?.findUI`), '全局 findBar 指向这个窗格的查找条');
  const findsBeforeClose = (await findPosts()).length;
  // Type (the search is debounced 120 ms) and close the pane in the same task,
  // so the debounced search is still pending when the pane goes away.
  await ev(`(() => {
    const i = document.querySelector('.bw-find-input');
    i.value = '关闭前输入'; i.dispatchEvent(new InputEvent('input', { bubbles: true }));
    __loom.term.closePane(${JSON.stringify(firstKey)}, { ask: false });
  })()`);
  await until(`!document.querySelector('.bw-find') && !__loom.browser._debug.panes.size`, '窗格与查找条都已移除');
  await sleep(400);
  ok(await ev(`__loom.browser._debug.findBar === null`), '窗格关闭后全局 findBar 清空');
  ok((await findPosts()).length === findsBeforeClose, '关闭前排队的查找没有在窗格关闭后发出');
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-b' })`), '新建另一个浏览器窗格');
  await until(`document.querySelector('.bw-pane .bw-tab')`, '新窗格显示标签');
  await focusBrowser();
  await keyDown('f', 'KeyF', { metaKey: true });
  await until(`document.querySelectorAll('.bw-find').length === 1`, '新窗格的 ⌘F 打开查找条');
  ok(await ev(`document.activeElement?.classList.contains('bw-find-input') && __loom.browser._debug.findBar === __loom.term.focusedPane()?.findUI`),
    '新窗格查找条获得焦点并成为全局 findBar');
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('.bw-find')`, '关闭');

  console.log('12. 地址栏输入法组合：浮层焦点只在真实浮层里为真（BH-NEXT-11）');
  await focusBrowser();
  await keyDown('l', 'KeyL', { metaKey: true });
  await until(`document.activeElement === document.querySelector('.bw-addr')`, '⌘L 聚焦地址栏');
  const overlays = () => ev(`window.__nativeMessages.filter((m) => m.type === 'browserOverlay')`);
  const o0 = (await overlays()).length;
  await ev(`(() => {
    const a = document.querySelector('.bw-addr');
    a.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    a.value = 'kehu';
    a.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: true, data: 'kehu' }));
    a.value = '客户';
    a.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '客户' }));
  })()`);
  await sleep(200);
  ok((await overlays()).slice(o0).every((m) => m.focus === false && m.rects.length === 0),
    '组合期间与上屏后，没有浮层也没有浮层焦点（输入法候选窗不是 DOM 浮层）');
  // The shell answers the completion: the dropdown is a real popup over the page.
  await ev(`(() => { const p = __loom.term.focusedPane(); p.applyCandidates([{ url: 'https://console.example.com/b', title: '控制台 B' }]); })()`);
  await until(`window.__nativeMessages.filter((m) => m.type === 'browserOverlay').slice(${o0}).some((m) => m.rects.length > 0)`, '补全列表作为浮层报给壳');
  const shownOverlay = (await overlays()).slice(o0).find((m) => m.rects.length > 0);
  ok(shownOverlay.focus === false, `补全列表打开时焦点仍在地址栏而非浮层：focus=${shownOverlay.focus}`);
  await page.keyboard.press('Escape');
  await until(`window.__nativeMessages.filter((m) => m.type === 'browserOverlay').at(-1)?.rects.length === 0`, 'Esc 收起列表后浮层清空');
  const last = (await overlays()).at(-1);
  ok(last.focus === false, '列表收起后壳收到 focus=false，不再遮挡');

  console.log('13. Delete 关掉标签：后台标签只移焦点，显示的标签跟随接替者，一个不剩时到地址栏（FT61-05, BG160-01）');
  const extra = (id) => ({ id, owner: 'user', url: `https://console.example.com/${id}`, title: id });
  catalog = [...catalog.filter((t) => t.id.startsWith('tab-')), extra('tab-c'), extra('tab-d')];
  await setCatalog(catalog, activeTab);
  await until(`document.querySelectorAll('.bw-pane [role=tab]').length === 4`, '四个标签');
  const tabKey = async (id) => {
    await ev(`document.querySelector('.bw-pane [role=tab][data-tab="${id}"]').focus()`);
    await page.keyboard.press('Delete');
  };
  const focusedTab = `document.activeElement?.closest?.('.bw-pane [role=tab]')?.dataset.tab`;
  const shown = `__loom.term.focusedPane()?.cur()?.id`;
  await ev(`__loom.term.focusedPane().show('tab-b'); 0`);
  await until(`${shown} === 'tab-b'`, '显示 tab-b');
  // BG160-01: a demo is being recorded on the shown tab.
  push({ type: 'demo', hostID: 'keys-fixture', ws: ws.id, tab: 'tab-b', active: true, count: 3 });
  await until(`__loom.browser._debug.recording?.tab === 'tab-b'`, '正在录 tab-b 的演示');
  const rec0 = (await posts('record')).length;
  await tabKey('tab-c');
  await until(`!document.querySelector('.bw-pane [data-tab="tab-c"]') && ${focusedTab} === 'tab-d'`, '关掉后台标签后焦点在右邻 tab-d');
  ok(await ev(`${shown} === 'tab-b'`), '关后台标签不切走正在看的 tab-b（BG160-01）');
  ok((await posts('record')).length === rec0 && await ev(`__loom.browser._debug.recording?.tab === 'tab-b'`), '演示录制没有被打断');
  await tabKey('tab-d');
  await until(`!document.querySelector('.bw-pane [data-tab="tab-d"]') && ${focusedTab} === 'tab-b'`, '最右的后台标签关掉后焦点在左邻 tab-b');
  // Switching away by hand while recording asks first; 继续录制 keeps everything.
  const dialogButton = (label) => `[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === ${JSON.stringify(label)})`;
  await ev(`document.querySelector('.bw-pane [role=tab][data-tab="tab-a"]').click()`);
  await until(`${dialogButton('继续录制')}`, '切换标签前先问');
  ok(await ev(`document.querySelector('.dialog').textContent.includes('已录 3 步')`), '提示说明已录几步');
  await ev(`${dialogButton('继续录制')}.click()`);
  await until(`!document.querySelector('.dialog')`, '关掉提示');
  ok(await ev(`${shown} === 'tab-b'`) && (await posts('record')).length === rec0, '继续录制：不切换、不结束录制');
  await ev(`document.querySelector('.bw-pane [role=tab][data-tab="tab-a"]').click()`);
  await until(`${dialogButton('结束录制并切换标签')}`, '再问一次');
  await ev(`${dialogButton('结束录制并切换标签')}.click()`);
  await until(`${shown} === 'tab-a'`, '确认后切到 tab-a');
  ok((await posts('record')).at(-1)?.on === false, '确认后才结束录制');
  push({ type: 'demo', hostID: 'keys-fixture', ws: ws.id, tab: 'tab-b', active: false });
  await until(`!__loom.browser._debug.recording`, '演示结束');
  await ev(`__loom.term.focusedPane().show('tab-b'); 0`);
  catalog = [...catalog, extra('tab-e')];
  await setCatalog(catalog, 'tab-b');
  await until(`document.querySelectorAll('.bw-pane [role=tab]').length === 3`, '再加 tab-e');
  await tabKey('tab-b');
  // The shown tab's successor is the pane's own choice (nextTabFor); the keyboard follows it.
  await until(`!document.querySelector('.bw-pane [data-tab="tab-b"]') && ${shown} && ${focusedTab} === ${shown}`, '关掉显示的标签后焦点在接替它的标签上');
  ok(await ev(`${shown} === 'tab-e'`), '接替的是右边同归属的 tab-e');
  await tabKey('tab-e');
  // One tab left: the strip folds into the single row, so the address bar.
  await until(`!document.querySelector('.bw-pane [data-tab="tab-e"]') && document.activeElement === document.querySelector('.bw-pane .bw-addr')`, '只剩一个标签时焦点在地址栏');
  ok(await ev(`${shown} === 'tab-a'`), '剩下的 tab-a 成为显示的标签');
  // Only a keyboard close moves focus: a tab closed elsewhere (another
  // window, the Agent) leaves the keyboard where the user put it.
  catalog = [extra('tab-x'), extra('tab-y'), extra('tab-z')];
  await setCatalog(catalog, 'tab-x');
  await until(`document.querySelectorAll('.bw-pane [role=tab]').length === 3`, '三个新标签');
  await ev(`document.querySelector('.bw-pane [role=tab][data-tab="tab-y"]').focus()`);
  catalog = catalog.filter((t) => t.id !== 'tab-x');
  await setCatalog(catalog, 'tab-y');
  await until(`!document.querySelector('.bw-pane [data-tab="tab-x"]')`, '别处关掉 tab-x');
  await sleep(200);
  ok(await ev(`${focusedTab} === 'tab-y'`), '非键盘关闭不挪焦点');
  // A close still pending when the user moves on does not pull them back.
  catalog = [...catalog, extra('tab-w')];
  await setCatalog(catalog, 'tab-y');
  await until(`document.querySelectorAll('.bw-pane [role=tab]').length === 3`, '再加 tab-w');
  holdClose = true;
  await tabKey('tab-y');
  for (let i = 0; i < 40 && !heldClose; i++) await sleep(50);
  ok(heldClose === 'tab-y', '关闭请求已发出、壳还没关');
  // A catalog push meanwhile renders the strip with tab-y still in it.
  catalog = catalog.map((t) => (t.id === 'tab-w' ? { ...t, title: 'W 已改名' } : t));
  await setCatalog(catalog, 'tab-y');
  await until(`document.querySelector('.bw-pane [data-tab="tab-w"]')?.textContent.includes('W 已改名')`, '壳还没关时目录重绘');
  ok(await ev(`${focusedTab} === 'tab-y'`), '壳还没关时焦点留在原标签');
  // The user moves on inside the same pane: the late close leaves them there.
  await ev(`document.querySelector('.bw-pane .bw-addr').focus()`);
  catalog = catalog.filter((t) => t.id !== 'tab-y');
  holdClose = false;
  await setCatalog(catalog, 'tab-z');
  await until(`!document.querySelector('.bw-pane [data-tab="tab-y"]')`, '壳随后关掉 tab-y');
  await sleep(200);
  ok(await ev(`document.activeElement === document.querySelector('.bw-pane .bw-addr')`), '迟到的关闭不把焦点从地址栏拉走');
  await shot('delete-focus');

  console.log('14. 一次关掉一组标签（FT51-03）');
  const agentTab = (id, extraFields = {}) => ({ id, owner: 'agent:r1', url: `https://docs.example.com/${id}`, title: id, ...extraFields });
  catalog = [extra('tab-m1'), extra('tab-m2'), extra('tab-m3'), agentTab('tab-g1'), agentTab('tab-g2'), agentTab('tab-g3', { takeover: true }), agentTab('tab-g4')];
  await setCatalog(catalog, 'tab-m1');
  await until(`document.querySelectorAll('.bw-pane [role=tab]').length === 3 && !document.querySelector('.bw-pane .bw-agents')?.hidden`, '三个我的标签和 Agent 的四个');
  const closes = async () => (await posts('close')).map((m) => m.tab);
  const c0 = (await closes()).length;
  const menuButton = (label) => `[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes(${JSON.stringify(label)}))`;
  await ev(`document.querySelector('.bw-pane [role=tab][data-tab="tab-m1"]').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 300, clientY: 60 }))`);
  await until(`${menuButton('关闭右侧标签')}`, '标签右键菜单');
  ok(await ev(`!!${menuButton('关闭其他标签')} && !!${menuButton('打开的全部')}`), '菜单里有关闭其他、关闭右侧、关闭 Agent 打开的全部');
  await ev(`${menuButton('关闭右侧标签')}.click()`);
  await until(`!document.querySelector('.bw-pane [data-tab="tab-m3"]')`, '右侧标签关掉');
  ok(JSON.stringify((await closes()).slice(c0)) === JSON.stringify(['tab-m2', 'tab-m3']), '只关右侧的两个，每个都走壳的 close（进最近关闭）');
  ok(await ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('最近关闭'))`), '提示可在最近关闭找回');
  // The Agent is operating tab-g2 right now; tab-g3 is taken over by the user.
  await ev(`__loom.browser._debug.activity.set('r1', { run: 'r1', tab: 'tab-g2', op: 'click', seen: Date.now() }); 0`);
  await ev(`document.querySelector('.bw-pane .bw-agents').click()`);
  await until(`${menuButton('关闭这 2 个')}`, 'Agent 分组下的关闭这组');
  ok(await ev(`${menuButton('关闭这 2 个')}.textContent.includes('保留你接管的 1 个') && ${menuButton('关闭这 2 个')}.textContent.includes('保留正在操作的 1 个')`), '写明保留接管的和正在操作的');
  const c1 = (await closes()).length;
  await ev(`${menuButton('关闭这 2 个')}.click()`);
  for (let i = 0; i < 40 && (await closes()).length < c1 + 2; i++) await sleep(50);
  ok(JSON.stringify((await closes()).slice(c1).sort()) === JSON.stringify(['tab-g1', 'tab-g4']), '只关 g1、g4，接管的 g3 和正在操作的 g2 留下');

  ok(pageErrors.length === 0, 'Argo 页面无异常、无 console.error' + (pageErrors.length ? '：' + pageErrors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch {}
} finally {
  try { await page?.close(); } catch {}
  try { await mock?.stop(); } catch {}
  try { await browser?.close(); } catch {}
  if (!KEEP && runHome) { try { fs.rmSync(runHome, { recursive: true, force: true, maxRetries: 5 }); } catch {} }
  const failedAny = failed || results.length === 0;
  console.log(failedAny ? 'E2E（browser-keys）失败' : `E2E（browser-keys）通过（${results.length} 项断言）`);
  process.exit(failedAny ? 1 : 0);
}
