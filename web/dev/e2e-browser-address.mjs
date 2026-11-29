#!/usr/bin/env node
// Address-bar completion (feature 2) on the Mac shell's engine: Playwright
// WebKit, MacIntel, and the WKScriptMessageHandler bridge standing in for
// BrowserTabsController. The shell side of this fixture implements the D47/F6
// contract: the page sends only `query`, and the shell matches open tabs and
// its bounded history and returns at most 8 rows (title, url, source).
//
//   1. Focusing the address never requests or opens a list (F1).
//   2. Typing lists candidates: prefix first, tabs before history, at most 8,
//      each with a title and a domain; no candidate is preselected (F2).
//   3. A direct Enter uses the typed text (URL or search), not a candidate.
//   4. ↑/↓ then Enter/Tab takes a candidate; Esc closes; a click works; after
//      a chosen candidate the keyboard is handed back to the page (F9).
//   5. A catalog refresh preserves the selected row by URL and does not redraw
//      unchanged content (F14).
//   6. The standard IME order (last input isComposing:true, then only
//      compositionend) refreshes immediately (F3).
//   7. A late answer after Esc never opens the list (F1).
//   8. The list reports its rectangle and clears it when closed (U144).
//   9. Settings › 浏览器 › 清除这台远程在本地的浏览历史 sends clear only
//      from that click; the shell confirms; the page never pulls the history.
//
// WebKit is required; missing Playwright/WebKit exits 3 with
// 「WebKit 环境不可用」, never a silent skip.
//
//   node web/dev/e2e-browser-address.mjs [--shots DIR] [--keep] [--engine chromium]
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

const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
let mock = null, browser = null, context = null, page = null, runHome = null;
let failed = null;
let shotSeq = 0;
const shot = async (name) => {
  if (!page) return;
  try { await page.screenshot({ path: path.join(SHOTS, `${String(++shotSeq).padStart(2, '0')}-${name}.png`) }); } catch {}
};

try {
  runHome = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-addr-'));
  mock = await startMock(runHome);
  const { roots, info, api } = mock;
  const { project, workspace } = await api('POST', '/api/projects', { name: 'Addr', path: roots.container });
  for (const p of [roots.api, roots.web]) await api('POST', `/api/projects/${project.id}/roots`, { path: p });
  const ws = await api('PUT', `/api/workspaces/${workspace.id}`, { focus: [roots.api, roots.web] });
  await api('POST', '/api/terminals', {
    ws: ws.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'addr', context: 'root:' + roots.api,
  });
  let catalog = [
    { id: 'tab-a', owner: 'user', url: 'https://console.example.com/a', title: '控制台 A' },
    { id: 'tab-b', owner: 'user', url: 'https://console.example.com/b', title: '控制台 B' },
    { id: 'tab-c', owner: 'user', url: 'https://react.dev/', title: 'React hooks 文档' },
  ];
  let activeTab = 'tab-a';
  await api('POST', `/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: catalog, active: activeTab });

  const pw = await loadPlaywright();
  browser = await launch(pw);
  context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
  await context.addInitScript(() => {
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.__nativeMessages = [];
    window.webkit = { messageHandlers: { loom: { postMessage(m) {
      window.__nativeMessages.push(JSON.parse(JSON.stringify(m)));
      try { window.__toHost?.(m); } catch {}
    } } } };
    window.loomNative = { hostID: 'addr-fixture' };
    // This page runs inside the new shell: it announces the native
    // capabilities the page gates on (D49). Without the object it would be
    // an old shell and the history entry would correctly toast instead.
    window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update'] } };
  });

  // What BrowserVisitPrefs holds on this Mac. The shell matches it; the page
  // only ever sees the result rows.
  let history = [
    { url: 'https://console.example.com/docs', title: '控制台文档', visits: 9, lastVisited: 500 },
    { url: 'https://console.example.com/api', title: 'API 控制台', visits: 3, lastVisited: 900 },
    { url: 'https://other.example.com/console', title: '其他控制台', visits: 1, lastVisited: 1000 },
    { url: 'https://other.example.com/unrelated', title: '无关页面', visits: 99, lastVisited: 2000 },
    { url: 'https://prefix.example.com/alpha', title: '前缀命中', visits: 1, lastVisited: 1 },
    { url: 'https://other.example.com/x-prefix', title: '包含命中', visits: 999, lastVisited: 9999 },
    { url: 'http://localhost:3000/login', title: '登录页', visits: 5, lastVisited: 5000 },
    { url: 'https://slow.example.com/', title: '慢查询页', visits: 1, lastVisited: 2 },
    ...Array.from({ length: 3 }, (_, i) => ({
      url: `https://console.example.com/page-${i}`, title: `控制台页面 ${i}`, visits: 20 - i, lastVisited: 100 + i,
    })),
  ];
  const normalize = (s) => String(s || '').trim().toLowerCase().replace(/^https?:\/\//, '').replace(/^www\./, '');
  const isHttp = (u) => /^https?:\/\//i.test(String(u || ''));
  const suggest = (query) => {
    const q = normalize(query);
    if (!q) return [];
    const seen = new Set();
    const pool = [];
    for (const t of catalog) {
      if (!isHttp(t.url) || seen.has(t.url)) continue;
      seen.add(t.url);
      pool.push({ url: t.url, title: t.title || '', source: 'tab', visits: 0, lastVisited: 0, order: pool.length });
    }
    for (const h of history) {
      if (!isHttp(h.url) || seen.has(h.url)) continue;
      seen.add(h.url);
      pool.push({ ...h, source: 'history', order: pool.length });
    }
    const ranked = [];
    for (const item of pool) {
      const u = normalize(item.url), title = String(item.title).toLowerCase();
      const prefix = u.startsWith(q) || title.startsWith(q);
      const contains = u.includes(q) || title.includes(q);
      if (prefix || contains) ranked.push({ ...item, group: prefix ? 0 : 1 });
    }
    ranked.sort((a, b) => a.group - b.group
      || (a.source === b.source ? 0 : a.source === 'tab' ? -1 : 1)
      || b.visits - a.visits || b.lastVisited - a.lastVisited || a.order - b.order);
    return ranked.slice(0, 8).map(({ url, title, source }) => ({ url, title, source }));
  };
  const setCatalog = (next, active) => api('POST', `/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: next, active });
  // The shell answers as the host the request named (one window, every host).
  const push = (event) => { void page?.evaluate((e) => window.loom?.browser?.(e), event).catch(() => {}); };
  await context.exposeBinding('__toHost', async (_src, m) => {
    if (!m || m.type !== 'browser') return;
    if (m.op === 'browserHistory') {
      if (m.action === 'clear') { history = []; push({ type: 'browserHistory', hostID: m.hostID, ws: m.ws, cleared: true }); return; }
      // A slow answer lets the test close the list before it arrives (F1).
      const event = { type: 'browserHistory', hostID: m.hostID, ws: m.ws, query: m.query, candidates: suggest(m.query) };
      if (String(m.query) === 'slow') setTimeout(() => push(event), 400);
      else push(event);
      return;
    }
    if (m.op === 'keyboard' || m.op === 'find' || m.op === 'zoom') return;
    if (m.op === 'activate') { activeTab = m.tab; await setCatalog(catalog, activeTab); return; }
    if (m.op === 'navigate') { catalog = catalog.map((t) => (t.id === m.tab ? { ...t, url: m.url, title: m.url } : t)); activeTab = m.tab; await setCatalog(catalog, activeTab); return; }
    if (m.op === 'open') { const id = 'n' + (catalog.length + 1); catalog = [...catalog, { id, owner: 'user', url: m.url, title: m.url }]; activeTab = id; await setCatalog(catalog, activeTab); return; }
    if (m.op === 'close') { catalog = catalog.filter((t) => t.id !== m.tab); activeTab = catalog[0]?.id || null; await setCatalog(catalog, activeTab); }
  });

  page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', (e) => pageErrors.push(String(e)));
  page.on('console', (m) => {
    const text = m.text();
    if (m.type() === 'error' && !/WebSocket connection to .* failed: WebSocket is closed before the connection is established/.test(text)) pageErrors.push('console: ' + text);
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
  const addr = () => page.locator('.bw-addr').first();
  const rows = () => ev(`[...document.querySelectorAll('.bw-suggest-row')].map((r) => ({ title: r.querySelector('.bw-suggest-title')?.textContent, domain: r.querySelector('.bw-suggest-domain')?.textContent, selected: r.getAttribute('aria-selected') === 'true', url: r.title }))`);
  const DROP_OPEN_JS = `(() => { const d = document.querySelector('.bw-suggest'); return !!d && !d.hidden && d.children.length > 0; })()`;
  const dropOpen = () => ev(DROP_OPEN_JS);
  const posts = (op) => ev(`window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === ${JSON.stringify(op)})`);
  const historyPosts = () => posts('browserHistory');
  const focusAddress = async () => {
    await addr().click();
    await until(`document.activeElement === document.querySelector('.bw-addr')`, '地址栏获得焦点');
  };
  const selectAll = () => ev(`(() => { const a = document.querySelector('.bw-addr'); a.focus(); a.select(); })()`);
  const replaceAddress = async (text) => {
    await focusAddress();
    await selectAll();
    await page.keyboard.type(text);
    await until(DROP_OPEN_JS, `输入 ${text} 后出现下拉框`);
  };
  const navCount = () => ev(`window.__nativeMessages.filter((m) => m.op === 'navigate').length`);
  const lastNav = async () => (await ev(`window.__nativeMessages.filter((m) => m.op === 'navigate')`)).at(-1);

  await page.goto(info.url);
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await until(`__loom.browser._debug.tabs.length === 3`, '目录里的三个标签');
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-a' })`), '创建浏览器窗格');
  await until(`document.querySelector('.bw-addr')`, '地址栏出现');
  const paneId = await ev(`__loom.browser._debug.panes.keys().next().value`);
  await ev(`__loom.term.revealPane('browser:' + ${JSON.stringify(paneId)}, { focus: true }); 0`);
  await until(`__loom.term.focusedPane()?.kind === 'browser'`, '焦点在浏览器窗格');

  console.log('1. 聚焦地址栏不请求、不弹层（F1）');
  const focusOps = (await historyPosts()).length;
  await focusAddress();
  await sleep(250);
  ok((await historyPosts()).length === focusOps, '聚焦不向壳要候选');
  ok(!(await dropOpen()), '聚焦不弹出下拉');

  console.log('2. 候选来源与排序');
  await replaceAddress('con');
  let list = await rows();
  ok(list.length === 8, `最多 8 条：${list.length}`);
  ok(list[0].url === 'https://console.example.com/a' && !list[0].selected, `打开着的标签排第一且不预选：${list[0].url}`);
  ok(list.every((r) => r.title && r.domain), '每条都有标题和域名');
  ok(list.slice(0, 7).every((r) => r.domain === 'console.example.com') && list.at(-1).url === 'https://other.example.com/console',
    '前缀命中全部排在包含命中（other…/console）之前');
  ok(list.some((r) => r.url === 'https://console.example.com/docs') && list.some((r) => r.url === 'https://console.example.com/api'),
    '访问过的网址进入候选');
  ok(!list.some((r) => r.url.includes('unrelated')), '不匹配的历史不出现');
  ok((await historyPosts()).every((m) => m.action === 'suggest'), '页面只发 query，不拉整批历史（F6）');
  await shot('suggest-prefix');

  console.log('3. 直接 Enter 用原文（F2）');
  await page.keyboard.press('Escape');
  await replaceAddress('http://localhost:3000');
  const n0 = await navCount();
  await page.keyboard.press('Enter');
  await until(`window.__nativeMessages.filter((m) => m.op === 'navigate').length === ${n0 + 1}`, '直接 Enter 导航');
  let nav = await lastNav();
  ok(nav.url === 'http://localhost:3000', `完整网址直接去根路径，不被 /login 候选劫持：${nav.url}`);
  await replaceAddress('react hooks');
  const n1 = await navCount();
  await page.keyboard.press('Enter');
  await until(`window.__nativeMessages.filter((m) => m.op === 'navigate').length === ${n1 + 1}`, '搜索词直接 Enter');
  nav = await lastNav();
  ok(nav.url === 'https://www.google.com/search?q=react%20hooks', `搜索词直接执行搜索：${nav.url}`);

  console.log('4. ↑↓ 之后 Enter/Tab 才取候选；Esc、鼠标、键盘交接（F9）');
  await replaceAddress('con');
  await page.keyboard.press('ArrowDown');
  let sel = await rows();
  ok(sel[0].selected, '↓ 选中第一条');
  const tabPick = sel[0].url;
  await page.keyboard.press('Tab');
  ok(await ev(`document.querySelector('.bw-addr').value === ${JSON.stringify(tabPick)}`), `Tab 补全到选中项：${tabPick}`);
  ok(!(await dropOpen()), 'Tab 补全后收起下拉框');
  await replaceAddress('con');
  await page.keyboard.press('ArrowDown');
  const enterPick = (await rows())[0].url;
  const n2 = await navCount();
  await page.keyboard.press('Enter');
  await until(`window.__nativeMessages.filter((m) => m.op === 'navigate').length === ${n2 + 1}`, 'Enter 打开选中项');
  nav = await lastNav();
  ok(nav.url === enterPick, `Enter 导航到选中项：${nav.url}`);
  ok((await posts('keyboard')).at(-1)?.target === 'tab', '选中候选后把键盘交还网页视图');
  // B-4: moving DOM focus out of the address/find bar cancels a pending handoff.
  await ev(`(() => { let i = document.getElementById('__outside'); if (!i) { i = document.createElement('input'); i.id = '__outside'; document.getElementById('statusbar').append(i); } i.focus(); })()`);
  await until(`window.__nativeMessages.some((m) => m.op === 'keyboard' && m.target === 'cancel')`, '焦点离开地址栏后取消待交还的键盘');
  await replaceAddress('con');
  const clickPick = (await rows())[2].url;
  const n3 = await navCount();
  await page.locator('.bw-suggest-row').nth(2).click();
  await until(`window.__nativeMessages.filter((m) => m.op === 'navigate').length === ${n3 + 1}`, '鼠标点击打开');
  nav = await lastNav();
  ok(nav.url === clickPick, `鼠标点击也打开候选：${nav.url}`);
  ok((await posts('keyboard')).at(-1)?.target === 'tab', '鼠标选中后也交还键盘');
  const currentAddress = await ev(`document.querySelector('.bw-addr').value`);
  await replaceAddress('con');
  await page.keyboard.press('Escape');
  ok(!(await dropOpen()), 'Esc 收起下拉框');
  ok(await ev(`document.querySelector('.bw-addr').value === 'con'`), '第一次 Esc 只收下拉框');
  await page.keyboard.press('Escape');
  ok(await ev(`document.querySelector('.bw-addr').value === ${JSON.stringify(currentAddress)}`), '没有下拉框时 Esc 恢复当前地址');

  console.log('5. 目录刷新按 URL 保留选中项，内容不变不重绘（F14）');
  const addressBeforeDocs = await ev(`document.querySelector('.bw-addr').value`);
  await replaceAddress('docs');
  await page.keyboard.press('ArrowDown');
  const docsPick = (await rows())[0].url;
  ok((await rows())[0].selected, '选中 docs 候选');
  await ev(`window.__suggestMutations = 0; window.__suggestObs = new MutationObserver((rs) => { window.__suggestMutations += rs.length; }); window.__suggestObs.observe(document.querySelector('.bw-suggest'), { childList: true });`);
  const query0 = (await historyPosts()).filter((m) => m.action === 'suggest').length;
  catalog = [...catalog, { id: 'tab-d', owner: 'user', url: 'https://unrelated.example.com/new', title: '无关新标签' }];
  await setCatalog(catalog, activeTab);
  await sleep(500);
  ok((await historyPosts()).filter((m) => m.action === 'suggest').length > query0, '目录推送触发一次重新查询（F14）');
  ok(await ev(`window.__suggestMutations === 0`), '候选内容没变时不重绘');
  sel = await rows();
  ok(sel[0].selected && sel[0].url === docsPick, '刷新后仍按 URL 选中同一条');
  await ev(`window.__suggestObs.disconnect()`);
  await page.keyboard.press('Escape');
  ok(!(await dropOpen()) && await ev(`document.querySelector('.bw-addr').value === 'docs'`), '第一次 Esc 只收下拉框');
  await page.keyboard.press('Escape');
  ok(await ev(`document.querySelector('.bw-addr').value === ${JSON.stringify(addressBeforeDocs)}`), '再按 Esc 恢复原地址');

  console.log('6. 标准输入法顺序：compositionend 后立刻刷新（F3）');
  await selectAll();
  await ev(`(() => { const a = document.querySelector('.bw-addr'); a.value = ''; })()`);
  const imeOps = (await historyPosts()).length;
  await ev(`(() => {
    const a = document.querySelector('.bw-addr');
    a.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    a.value = 'con';
    a.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: true, data: 'con' }));
  })()`);
  await sleep(200);
  ok(!(await dropOpen()) && (await historyPosts()).length === imeOps, '组合中不弹出、不请求');
  await ev(`document.querySelector('.bw-addr').dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }))`);
  await until(`window.__nativeMessages.some((m) => m.op === 'browserHistory' && m.query === 'con')`, 'compositionend 后立刻请求候选');
  await until(DROP_OPEN_JS, '上屏后弹出下拉框');

  console.log('7. Esc 取消在途查询，迟到的回包不自动弹层（B-1/F1）');
  await page.keyboard.press('Escape');
  await selectAll();
  await ev(`(() => { const a = document.querySelector('.bw-addr'); a.value = ''; })()`);
  // One input event, then Esc before the fixture's delayed answer; the answer
  // is non-empty (https://slow.example.com/), so only clearing addrPending can
  // keep the list closed.
  await ev(`(() => {
    const a = document.querySelector('.bw-addr');
    a.value = 'slow';
    a.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: false, data: 'slow' }));
  })()`);
  await until(`window.__nativeMessages.some((m) => m.op === 'browserHistory' && m.query === 'slow' && m.action === 'suggest')`, '发出 slow 查询');
  await page.keyboard.press('Escape');
  await sleep(700);
  ok(!(await dropOpen()), '迟到且非空的候选回包没有重新打开下拉框');

  console.log('8. 下拉框是 U144 浮层');
  await replaceAddress('con');
  await until(`window.__nativeMessages.some((m) => m.type === 'browserOverlay' && Array.isArray(m.rects) && m.rects.length > 0)`, '下拉框矩形上报');
  await page.keyboard.press('Escape');
  await until(`(() => { const m = window.__nativeMessages.filter((x) => x.type === 'browserOverlay').at(-1); return !!m && Array.isArray(m.rects) && m.rects.length === 0; })()`, '关闭后浮层矩形清空');
  await shot('suggest-overlay');

  console.log('9. 设置页清除这台远程在本地的浏览历史');
  ok((await historyPosts()).filter((m) => m.action === 'clear').length === 0, '打开设置前没有清除请求');
  await ev(`window.loom.command('settingsPanel')`);
  await until(`document.querySelector('.settings-nav')`, '设置页打开');
  await page.locator('.settings-nav').getByText('浏览器与手机', { exact: true }).click();
  await until(`[...document.querySelectorAll('button')].some((b) => b.textContent === '清除这台远程在本地的浏览历史')`, '浏览器设置里的清除按钮');
  await page.getByRole('button', { name: '清除这台远程在本地的浏览历史' }).click();
  await until(`window.__nativeMessages.filter((m) => m.op === 'browserHistory' && m.action === 'clear').length === 1`, '清除请求来自这次点击');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已清除这台远程在本地的浏览历史'))`, '壳确认后页面提示（只有一台主机时不写主机名）');
  ok((await historyPosts()).filter((m) => m.action === 'clear').at(-1)?.hostID === 'addr-fixture', '清除请求带本机 hostID');
  // D50 Q3: with a second host each host has its own row; the request and the
  // shell's answer name that host, and the page says which one was cleared.
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hosts', hosts: [
    { id: 'addr-fixture', name: '本机', kind: 'local', state: 'online' },
    { id: 'addr-remote', name: 'SG', kind: 'remote', state: 'offline' } ] } })); 0`);
  await page.getByRole('button', { name: '返回工作区' }).click();
  await ev(`window.loom.command('settingsPanel')`);
  await page.locator('.settings-nav').getByText('浏览器与手机', { exact: true }).click();
  await until(`[...document.querySelectorAll('.set-row .lbl')].map((l) => l.firstChild?.textContent).filter((t) => t?.startsWith('浏览历史')).join('|') === '浏览历史 · 本机|浏览历史 · SG'`, '两台主机各一行浏览历史');
  await page.getByRole('button', { name: '清除「SG」在本地的浏览历史' }).click();
  await until(`window.__nativeMessages.filter((m) => m.op === 'browserHistory' && m.action === 'clear').at(-1)?.hostID === 'addr-remote'`, 'SG 那一行的清除请求带 SG 的 hostID');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已清除「SG」在本地的浏览历史'))`, '回执写明清除的是 SG');
  // The shell reports an explicit error when it cannot show the confirmation.
  await ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'browserHistory', ws: __loom.app.wsId, cleared: false, error: '窗口不可用，没能确认清除浏览历史；稍后再试' })`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('窗口不可用'))`, '无法确认时页面有明确提示');
  await shot('settings-clear');
  await page.getByRole('button', { name: '返回工作区' }).click();
  await until(`!document.querySelector('.settings-nav')?.offsetParent`, '设置页关闭');
  await ev(`__loom.term.revealPane('browser:' + ${JSON.stringify(paneId)}, { focus: true }); 0`);
  await until(`document.querySelector('.bw-addr')?.offsetParent !== null`, '浏览器地址栏重新可见');
  await focusAddress();
  await selectAll();
  await page.keyboard.type('docs');
  await sleep(350);
  ok(!(await dropOpen()), '清除后历史候选不再出现（打开着的标签不受影响）');
  ok((await historyPosts()).every((m) => m.action === 'suggest' || m.action === 'clear'), '页面从不使用 list 拉取整批历史（F6）');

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
  console.log(failedAny ? 'E2E（browser-address）失败' : `E2E（browser-address）通过（${results.length} 项断言）`);
  process.exit(failedAny ? 1 : 0);
}
