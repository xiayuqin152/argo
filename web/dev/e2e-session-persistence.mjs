#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// T11 end-to-end: a real loomd + real Chromium, private HOME/XDG and random
// loopback ports. Proves that closing the browser only detaches the view:
// terminal ids, tabs, split ratio, titles, active context/leaf, code-panel
// state and pagehide-time edits come back with the same profile; failed or
// malformed reads never erase the saved layout; an explicit terminal close is
// not resurrected.
//
//   LOOM_CHROME=/path/to/chrome-headless-shell node web/dev/e2e-session-persistence.mjs
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, connectPage } from './cdp.mjs';
import { loomdBinary, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const CHROME = process.env.LOOM_CHROME;
if (!CHROME) {
  console.error('需要 LOOM_CHROME=<chrome-headless-shell>');
  process.exit(2);
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let step = 0;
const pass = [];
const ok = (cond, msg) => {
  if (!cond) throw new Error('断言失败：' + msg);
  pass.push(msg);
  console.log('  ✓', msg);
};
async function until(evaluate, js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await evaluate(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
function section(name) { step += 1; console.log(`\n${step}. ${name}`); }

const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-t11-'));
const home = path.join(base, 'home');
const env = {
  ...process.env,
  PATH: safePath(),
  HOME: home,
  XDG_STATE_HOME: path.join(base, 'state'),
  XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_RUNTIME_DIR: path.join(base, 'runtime'),
};
for (const key of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']) delete env[key];
for (const p of [home, env.XDG_STATE_HOME, env.XDG_CONFIG_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, path.join(env.XDG_CONFIG_HOME, 'loom')]) fs.mkdirSync(p, { recursive: true, mode: 0o700 });
fs.chmodSync(env.XDG_RUNTIME_DIR, 0o700);
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), '{"gateway":{"listen":"127.0.0.1:0"}}', { mode: 0o600 });

const argv = process.argv.slice(2);
const bin = loomdBinary(argv, path.join(base, 'bin'));
const port = await freePort();
trackTestEnv(env);
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
serve.stdout.on('data', () => {});
serve.stderr.on('data', () => {});
for (let i = 0; i < 150 && !fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')); i++) await sleep(100);
const TOKEN = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
const BASE = `http://127.0.0.1:${port}`;
const AUTH = { Authorization: 'Bearer ' + TOKEN, 'Content-Type': 'application/json' };
const api = async (method, p, body) => {
  const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!res.ok) throw new Error(`${method} ${p}: HTTP ${res.status} ${text}`);
  return data;
};
for (let i = 0; i < 150; i++) {
  try { if ((await fetch(BASE + '/api/health', { headers: AUTH })).ok) break; } catch { /* starting */ }
  await sleep(100);
}

const sidebarSize = 999;
const profile = path.join(base, 'chrome-profile');
let chrome = null;
const pageErrors = [];
const initScript = `(() => {
  if (window.__t11Init) return; window.__t11Init = true;
  window.__t11Calls = [];
  const nativeMode = localStorage.getItem('t11.native') || '';
  if (nativeMode) window.loomNative = { hostID: 'e2e-native', links: { 'e2e-native': { connection: nativeMode, attempt: 1, max: 3 } } };
  const real = window.fetch.bind(window);
  window.fetch = (input, init = {}) => {
    const url = typeof input === 'string' ? input : String(input?.url || input);
    const method = (init.method || input?.method || 'GET').toUpperCase();
    window.__t11Calls.push({ url, method });
    const mode = localStorage.getItem('t11.fail') || '';
    const wsMode = localStorage.getItem('t11.failWorkspaces') || '';
    if (url === '/api/workspaces' && wsMode === '500') {
      const n = Number(localStorage.getItem('t11.wsFailCount') || '0');
      if (n < 1) { localStorage.setItem('t11.wsFailCount', String(n + 1)); return Promise.resolve(new Response(JSON.stringify({ error: 'busy' }), { status: 500, headers: { 'content-type': 'application/json' } })); }
    }
    if (url === '/api/workspaces' && wsMode === '500-always') {
      return Promise.resolve(new Response(JSON.stringify({ error: 'busy' }), { status: 500, headers: { 'content-type': 'application/json' } }));
    }
    if (url.startsWith('/api/terminals?')) {
      const countKey = 't11.failCount';
      const n = Number(localStorage.getItem(countKey) || '0');
      const useCount = () => { localStorage.setItem(countKey, String(n + 1)); };
      if (mode === '403') return Promise.resolve(new Response(JSON.stringify({ error: 'forbidden' }), { status: 403, headers: { 'content-type': 'application/json' } }));
      if (mode === '401') return Promise.resolve(new Response(JSON.stringify({ error: 'unauthorized' }), { status: 401, headers: { 'content-type': 'application/json' } }));
      if (mode === 'bad') return Promise.resolve(new Response('null', { status: 200, headers: { 'content-type': 'application/json' } }));
      if (mode === '500' && n < 2) { useCount(); return Promise.resolve(new Response(JSON.stringify({ error: 'busy' }), { status: 500, headers: { 'content-type': 'application/json' } })); }
      if (mode === '500-always') { useCount(); return Promise.resolve(new Response(JSON.stringify({ error: 'busy' }), { status: 500, headers: { 'content-type': 'application/json' } })); }
      if (mode === 'network' && n < 1) { useCount(); return Promise.reject(new TypeError('offline')); }
      const delayed = localStorage.getItem('t11.delayWs') || '';
      if (mode === 'delay-a' && delayed && url.includes('ws=' + encodeURIComponent(delayed))) return new Promise((resolve) => setTimeout(() => resolve(real(input, init)), 3000));
    }
    return real(input, init);
  };
})();`;

async function launchBrowser() {
  fs.mkdirSync(profile, { recursive: true, mode: 0o700 });
  const debugPort = await freePort();
  const proc = spawn(CHROME, ['--no-proxy-server', '--no-sandbox', '--disable-gpu', `--remote-debugging-port=${debugPort}`,
    `--user-data-dir=${profile}`, '--no-first-run', '--no-default-browser-check', '--hide-scrollbars', 'about:blank'],
  { env, stdio: 'ignore', detached: true });
  for (let i = 0; i < 150; i++) {
    try { if ((await fetch(`http://127.0.0.1:${debugPort}/json/version`)).ok) break; } catch { /* starting */ }
    await sleep(100);
  }
  const page = await connectPage(debugPort);
  page.on('Runtime.exceptionThrown', (p) => pageErrors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') pageErrors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: initScript });
  return { proc, page };
}

async function closeBrowser(br) {
  if (!br) return;
  try { await br.page.send('Browser.close'); } catch { /* already closing */ }
  const exited = br.proc.exitCode !== null ? Promise.resolve() : new Promise((r) => br.proc.once('exit', r));
  await Promise.race([exited, sleep(5000)]);
  try { process.kill(-br.proc.pid, 'SIGKILL'); } catch { /* gone */ }
  await sleep(500);
}

async function openPage(br, { url = `${BASE}/?t=${TOKEN}` } = {}) {
  await br.page.send('Page.navigate', { url });
  await until(br.page.evaluate, `document.documentElement.dataset.ready === '1'`, '页面 ready', 30000);
}

async function reloadPage(br) {
  const loaded = new Promise((resolve) => br.page.on('Page.loadEventFired', resolve));
  await br.page.send('Page.reload', {});
  await Promise.race([loaded, sleep(15000)]);
  await until(br.page.evaluate, `document.documentElement.dataset.ready === '1' && !!window.__loom`, '重载后页面就绪', 30000);
}

async function reloadDocument(br) {
  const loaded = new Promise((resolve) => br.page.on('Page.loadEventFired', resolve));
  await br.page.send('Page.reload', {});
  await Promise.race([loaded, sleep(15000)]);
  await until(br.page.evaluate, `!!window.__loom`, '重载后模块就绪', 30000);
}

async function dispatchLink(br, state, extra = {}) {
  await ev(br, `window.dispatchEvent(new CustomEvent('loom:native',{detail:${JSON.stringify({ type: 'connection', state, ...extra })}}))`);
}

const ev = (br, js) => br.page.evaluate(js);
const layoutJson = (br) => ev(br, `JSON.stringify({ wsId: __loom.app.wsId, ctx: __loom.app.ui.ctx, codeHidden: __loom.app.ui.codeHidden,
  sidebarHidden: __loom.app.ui.sidebarHidden, sizes: __loom.app.ui.sizes, contexts: __loom.app.ui.contexts })`);
const termList = (ws) => api('GET', `/api/terminals?ws=${encodeURIComponent(ws)}`);
async function waitPaneCount(br, n) {
  return until(br.page.evaluate, `(() => { const s = document.querySelector('#center .ctx-space:not([hidden]) .term-tabview:not([hidden])'); return !!s && s.querySelectorAll('.pane').length === ${n}; })()`, `当前标签有 ${n} 个窗格`);
}
async function clickRetry(br) {
  const clicked = await ev(br, `(() => { const b = document.querySelector('.ws-state .btn'); if (!b) return false; b.click(); return true; })()`);
  ok(clicked, '未知状态下有可点的「重试」入口');
  await until(br.page.evaluate, `__loom.term.workspaceStatus() === 'ready'`, '重试后终端列表恢复', 30000);
}

let wsA, wsB;
try {
  section('准备两个工作区（真实 Argo，私有 HOME）');
  const a1 = path.join(home, 'proj-a1'), a2 = path.join(home, 'proj-a2'), b1 = path.join(home, 'proj-b1');
  for (const p of [a1, a2, b1]) fs.mkdirSync(p, { recursive: true });
  wsA = await createProjectFixture((p,b,m)=>api(m,p,b), '会话恢复 A', [a1, a2]);
  wsB = await createProjectFixture((p,b,m)=>api(m,p,b), '会话恢复 B', [b1]);
  const seedA = await api('POST', '/api/terminals', { ws: wsA.id, cwd: a1, context: 'root:' + a1, cols: 100, rows: 30 });
  const seedA2 = await api('POST', '/api/terminals', { ws: wsA.id, cwd: a2, context: 'root:' + a2, cols: 100, rows: 30 });
  const seedB = await api('POST', '/api/terminals', { ws: wsB.id, cwd: b1, context: 'root:' + b1, cols: 100, rows: 30 });
  ok(seedA.id && seedA2.id && seedB.id, '两个工作区各有终端，A 有两个上下文');

  section('首次打开：多标签、分屏、标题、活动 leaf/ctx、代码区状态');
  chrome = await launchBrowser();
  await openPage(chrome);
  await waitPaneCount(chrome, 1);
  await until(chrome.page.evaluate, `__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '默认打开工作区 A');
  await ev(chrome, `__loom.term.newTerminal()`);
  const listA1 = await until(chrome.page.evaluate, `(async () => { const j = await (await fetch('/api/terminals?ws=${wsA.id}')).json(); const a = j.filter(t=>t.context==='root:${a1}'); return a.length === 2 && a; })()`, 'A/a1 第二个终端');
  ok(listA1.length === 2, 'A/a1 有两个标签终端');
  await ev(chrome, `__loom.term.splitFocused('h')`);
  const splitList = await until(chrome.page.evaluate, `(async () => { const j = await (await fetch('/api/terminals?ws=${wsA.id}')).json(); const a = j.filter(t=>t.context==='root:${a1}'); return a.length === 3 && a; })()`, 'A/a1 拆出第三个终端');
  const activeId = splitList.find((t) => t.id !== seedA.id && t.id !== splitList[0].id)?.id || splitList[2].id;
  await ev(chrome, `__loom.term.focusTerminal(${JSON.stringify(activeId)})`);
  await api('PUT', `/api/terminals/${encodeURIComponent(activeId)}`, { title: 'T11 重命名终端' });
  const div = await ev(chrome, `(() => { const s = document.querySelector('#center .ctx-space:not([hidden]) .term-tabview:not([hidden])'); const d = s?.querySelector('.pane-divider'); if (!d) return null; const b = d.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  ok(!!div, '当前标签有可拖动的分屏分隔条');
  await chrome.page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: div.x, y: div.y });
  await chrome.page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: div.x, y: div.y, button: 'left', clickCount: 1 });
  await chrome.page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: div.x + 100, y: div.y, button: 'left' });
  await chrome.page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: div.x + 100, y: div.y, button: 'left', clickCount: 1 });
  await sleep(200);
  const ratio = await ev(chrome, `(() => { const c = __loom.app.ui.contexts['root:${a1}']; const t = c.tabs.find((x) => x.id === c.active); const leaves = []; const walk = (n) => n.k ? leaves.push(n) : (walk(n.a), walk(n.b)); walk(t.tree); return { n: leaves.length, r: t.tree.r }; })()`);
  ok(ratio.n === 2 && ratio.r > 0.5 && ratio.r < 0.95, `分屏树比例已改变并保存（${ratio.r}）`);
  await ev(chrome, `__loom.switchContext('root:${a2}')`);
  await until(chrome.page.evaluate, `__loom.app.ui.ctx === 'root:${a2}'`, '切到 A/a2');
  await ev(chrome, `__loom.term.newTerminal()`);
  await until(chrome.page.evaluate, `(async () => (await (await fetch('/api/terminals?ws=${wsA.id}')).json()).filter(t=>t.context==='root:${a2}').length === 2)()`, 'A/a2 新建终端');
  await ev(chrome, `__loom.switchContext('root:${a1}')`);
  await until(chrome.page.evaluate, `__loom.app.ui.ctx === 'root:${a1}'`, '回到 A/a1');
  if (!(await ev(chrome, `__loom.app.ui.codeHidden`))) await ev(chrome, `window.loom.command('toggleCode')`);
  await sleep(300);
  const beforeLayout = await layoutJson(chrome);
  const beforeParsed = JSON.parse(beforeLayout);
  const beforeListA = await termList(wsA.id);
  ok(beforeParsed.contexts['root:' + a1].tabs.some((t) => t.tree?.d), '布局保存了分屏树');
  ok(beforeParsed.ctx === 'root:' + a1 && beforeParsed.codeHidden === true, '保存了活动 ctx 与收起代码区');
  ok(beforeListA.some((t) => t.title === 'T11 重命名终端'), '终端标题由服务端保存');

  section('关闭浏览器，同 profile 重开：视图断开而不是终端结束');
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'DELETE').length === 0`), '正常关闭前没有 DELETE');
  await closeBrowser(chrome);
  chrome = await launchBrowser();
  await openPage(chrome);
  await waitPaneCount(chrome, 2);
  const afterParsed = JSON.parse(await layoutJson(chrome));
  const afterListA = await termList(wsA.id);
  ok(afterParsed.wsId === beforeParsed.wsId && afterParsed.ctx === beforeParsed.ctx, '重开回到同一工作区与上下文');
  ok(JSON.stringify(afterParsed.contexts) === JSON.stringify(beforeParsed.contexts), '标签顺序、拆分树、比例、active/focus 全部保持');
  ok(afterParsed.codeHidden === beforeParsed.codeHidden && JSON.stringify(afterParsed.sizes) === JSON.stringify(beforeParsed.sizes), '代码区开关与面板尺寸保持');
  ok(afterListA.map((t) => t.id).sort().join(',') === beforeListA.map((t) => t.id).sort().join(','), '终端 ID 集合不变');
  ok(afterListA.length === beforeListA.length, '没有新增/重开终端');
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'DELETE').length === 0`), '重开后没有 DELETE 调用（没有结束终端）');
  ok((await ev(chrome, `document.querySelector('#center .pane.focused .nm')?.textContent || ''`)).length > 0, '活动分屏仍可见');
  ok(await ev(chrome, `__loom.app.agents.size === 0`), '没有新增 Agent');

  section('读取失败不把保存布局清空：403 / 401 / 5xx / 网络 / 坏数据');
  const baseline = beforeLayout;
  await ev(chrome, `localStorage.setItem('t11.fail','403')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1'`, '403 后页面 ready');
  ok((await ev(chrome, `document.querySelector('.ws-state')?.textContent || ''`)).includes('HTTP 403'), '403 显示清晰可恢复错误');
  ok(await layoutJson(chrome) === baseline, '403 后 localStorage 布局逐字节不变');
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'DELETE').length === 0`), '403 不触发 DELETE');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);
  await clickRetry(chrome);
  await waitPaneCount(chrome, 2);
  ok(await layoutJson(chrome) === baseline, '403 恢复后原 split 与 tabs 仍在');

  await ev(chrome, `localStorage.setItem('t11.fail','401')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1'`, '401 后页面 ready');
  ok((await ev(chrome, `document.querySelector('.ws-state')?.textContent || ''`)).includes('口令'), '401 显示授权可恢复错误');
  ok(await layoutJson(chrome) === baseline, '401 后布局不变');
  await ev(chrome, `document.querySelector('.dialog footer .btn')?.click(); localStorage.setItem('t11.fail','')`);
  await clickRetry(chrome);
  await waitPaneCount(chrome, 2);
  ok(await layoutJson(chrome) === baseline, '401 恢复后布局仍在');

  await ev(chrome, `localStorage.setItem('t11.fail','500'); localStorage.setItem('t11.failCount','0')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1'`, '500 重试后 ready', 30000);
  await waitPaneCount(chrome, 2);
  ok(Number(await ev(chrome, `localStorage.getItem('t11.failCount')`)) === 2, '5xx 经过有界退避重试');
  ok(await layoutJson(chrome) === baseline, '5xx 重试成功前后布局一致');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);

  await ev(chrome, `localStorage.setItem('t11.fail','network'); localStorage.setItem('t11.failCount','0')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1'`, '网络失败重试后 ready', 30000);
  await waitPaneCount(chrome, 2);
  ok(Number(await ev(chrome, `localStorage.getItem('t11.failCount')`)) === 1, '网络失败自动重试一次');
  ok(await layoutJson(chrome) === baseline, '网络恢复后布局不变');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);

  await ev(chrome, `localStorage.setItem('t11.fail','bad')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1'`, '坏数据后 ready');
  ok((await ev(chrome, `document.querySelector('.ws-state')?.textContent || ''`)).includes('格式异常'), '成功响应坏数据被识别为格式异常');
  ok(await layoutJson(chrome) === baseline, '坏数据后布局不变');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);
  await clickRetry(chrome);
  await waitPaneCount(chrome, 2);
  ok(await layoutJson(chrome) === baseline, '坏数据恢复后布局仍在');

  section('启动时工作区列表读取失败：不清空布局，自动重试后恢复');
  const wsBaseline = await layoutJson(chrome);
  await ev(chrome, `localStorage.setItem('t11.failWorkspaces','500'); localStorage.setItem('t11.wsFailCount','0')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `__loom.app.workspaces.length === 2 && document.documentElement.dataset.ready === '1'`, '工作区列表 5xx 后自动重试成功', 30000);
  ok(Number(await ev(chrome, `localStorage.getItem('t11.wsFailCount')`)) === 1, '启动工作区列表 5xx 经过有界重试');
  ok(await layoutJson(chrome) === wsBaseline, '工作区列表失败重试期间没有清空已保存布局');
  await ev(chrome, `localStorage.setItem('t11.failWorkspaces','')`);

  section('旧 workspace 的延迟响应不污染新 workspace');
  await ev(chrome, `localStorage.setItem('t11.delayWs',${JSON.stringify(wsA.id)}); localStorage.setItem('t11.fail','delay-a')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `__loom.app.wsId === ${JSON.stringify(wsA.id)}`, 'A 已选中但列表仍在等待');
  await ev(chrome, `__loom.switchWorkspace(${JSON.stringify(wsB.id)})`);
  await until(chrome.page.evaluate, `__loom.app.wsId === ${JSON.stringify(wsB.id)} && __loom.term.workspaceStatus() === 'ready'`, '切换到 B 并读取 B 的列表', 30000);
  await sleep(3400);
  ok(await ev(chrome, `__loom.app.wsId === ${JSON.stringify(wsB.id)}`), '延迟的 A 响应没有切回 A');
  const bPanes = await ev(chrome, `[...document.querySelectorAll('#center .ctx-space:not([hidden]) .term-tabview:not([hidden]) .pane')].map((p) => p.dataset.term)`);
  const bList = await termList(wsB.id);
  ok(bPanes.length > 0 && bPanes.every((id) => bList.some((t) => t.id === id)), '页面显示的是 B 的终端，没有把旧 workspace 的终端当成可操作终端');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);
  await ev(chrome, `__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(chrome.page.evaluate, `__loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.workspaceStatus() === 'ready'`, '切回 A');
  await sleep(800);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`) === 3, 'A→B→A 各周期各一次，旧 A 迟到循环不复活');

  section('250ms 内修改 + pagehide：恢复最新状态，不同 workspace 不互串');
  const bKey = 'loom.ws.self.' + wsB.id;
  const bBefore = await ev(chrome, `localStorage.getItem(${JSON.stringify(bKey)})`);
  const lastState = await ev(chrome, `(() => { __loom.app.ui.sizes.sidebar = ${sidebarSize}; __loom.app.ui.moreOpen = true; window.dispatchEvent(new PageTransitionEvent('pagehide')); const v = JSON.parse(localStorage.getItem('loom.ws.self.${wsA.id}')); return { sidebar: v.sizes.sidebar, moreOpen: v.moreOpen }; })()`);
  ok(lastState.sidebar === sidebarSize && lastState.moreOpen === true, 'pagehide 在 250ms 防抖前保存最新尺寸与开关');
  ok(await ev(chrome, `localStorage.getItem(${JSON.stringify(bKey)})`) === bBefore, 'A 的保存没有写到 B 的键');

  section('终端列表连续失败 3 次后停止自动重连；恢复网络不自动连，手动接回原 IDs');
  const beforeReconnectLayout = await layoutJson(chrome);
  const beforeReconnectList = await termList(wsA.id);
  await ev(chrome, `localStorage.setItem('t11.fail','500-always'); localStorage.setItem('t11.failCount','0')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1' && (document.querySelector('.ws-state')?.textContent || '').includes('自动重连已停止')`, '终端列表 3 次失败后停止', 30000);
  const failedState = await ev(chrome, `document.querySelector('.ws-state')?.textContent || ''`);
  ok(failedState.includes('自动重连已停止') && failedState.includes('3/3'), '列表读取显示已停止（3/3）与手动入口');
  ok(await layoutJson(chrome) === beforeReconnectLayout, '三次失败没有清空标签/分屏布局');
  const attempts = await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`);
  ok(attempts === 3, `连续失败恰好 3 次（实际 ${attempts}）`);
  await sleep(3500);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`) === 3, '任意退避时间后没有第 4 次自动请求');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);
  await sleep(2500);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`) === 3, '网络恢复后也不会自动发起第 4 次');
  await clickRetry(chrome);
  await waitPaneCount(chrome, 2);
  const afterReconnectList = await termList(wsA.id);
  ok(afterReconnectList.map((t) => t.id).sort().join(',') === beforeReconnectList.map((t) => t.id).sort().join(','), '手动重连接回原 terminal IDs');
  ok(afterReconnectList.length === beforeReconnectList.length && afterReconnectList.every((t) => t.alive), '没有新建终端，原 PTY 仍在运行');
  const reconnCalls = await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`);
  ok(reconnCalls === 4, `手动重连只发一次列表请求（实际累计 ${reconnCalls}）`);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'POST' && c.url === '/api/terminals').length === 0`), '没有创建新终端');
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'DELETE' && c.url.startsWith('/api/terminals/')).length === 0`), '没有删除任何终端');
  ok(afterReconnectList.some((t) => t.title === 'T11 重命名终端'), '自定义终端名称仍在');
  ok(await layoutJson(chrome) === beforeReconnectLayout, '手动接回后原标签与分屏布局不变');

  section('启动工作区列表连续失败 3 次：停止、保留布局、手动恢复');
  const wsLayoutBefore = await layoutJson(chrome);
  const wsRawBefore = await ev(chrome, `localStorage.getItem('loom.ws.self.${wsA.id}')`);
  await ev(chrome, `localStorage.setItem('t11.failWorkspaces','500-always')`);
  await reloadPage(chrome);
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1' && (document.querySelector('.sb-empty')?.textContent || '').includes('自动重连已停止')`, '工作区列表 3 次失败后停止', 30000);
  const wsFailText = await ev(chrome, `document.querySelector('.sb-empty')?.textContent || ''`);
  ok(wsFailText.includes('自动重连已停止') && wsFailText.includes('3/3'), '工作区列表显示已停止（3/3）与手动入口');
  const wsFetches = await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`);
  ok(wsFetches === 3, `工作区列表恰好失败 3 次（实际 ${wsFetches}）`);
  ok(await ev(chrome, `localStorage.getItem('loom.ws.self.${wsA.id}')`) === wsRawBefore, '工作区列表失败不清空已保存布局');
  await sleep(3500);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`) === 3, '工作区列表停止后没有第 4 次自动请求');
  await ev(chrome, `localStorage.setItem('t11.failWorkspaces','')`);
  const retryWs = await ev(chrome, `(() => { const b = document.querySelector('.sb-empty .btn'); if (!b) return false; b.click(); return true; })()`);
  ok(retryWs, '工作区列表有手动重试按钮');
  await until(chrome.page.evaluate, `__loom.app.workspaces.length === 2 && __loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.workspaceStatus() === 'ready'`, '手动恢复工作区与终端', 30000);
  await waitPaneCount(chrome, 2);
  ok(await layoutJson(chrome) === wsLayoutBefore, '手动恢复后标签/分屏布局不变');
  const wsIdsAfter = await termList(wsA.id);
  ok(wsIdsAfter.length === beforeReconnectList.length, '手动恢复后终端数量不变');

  section('显式关闭一个终端再重开：不会复活，其他终端和分屏保持');
  const beforeCloseList = await termList(wsA.id);
  const closeId = beforeCloseList.find((t) => t.context === 'root:' + a1)?.id;
  ok(!!closeId, '找到要显式关闭的终端');
  await ev(chrome, `__loom.term.closePane('terminal:${closeId}', { ask: false })`);
  await until(chrome.page.evaluate, `(async () => (await (await fetch('/api/terminals?ws=${wsA.id}')).json()).every((t) => t.id !== ${JSON.stringify(closeId)}))()`, '显式关闭从服务端消失');
  const remaining = await termList(wsA.id);
  const layoutAfterClose = await layoutJson(chrome);
  await closeBrowser(chrome);
  chrome = await launchBrowser();
  await openPage(chrome);
  await until(chrome.page.evaluate, `__loom.term.workspaceStatus() === 'ready'`, '重开后终端列表就绪', 30000);
  const reopened = await termList(wsA.id);
  ok(reopened.map((t) => t.id).sort().join(',') === remaining.map((t) => t.id).sort().join(','), '显式关闭的终端没有复活，其余终端都在');
  ok(!layoutAfterClose.includes(closeId) && !(await layoutJson(chrome)).includes(closeId), '布局里也没有被关闭终端的 leaf');
  ok(await ev(chrome, `JSON.parse(localStorage.getItem('loom.ws.self.${wsA.id}')).sizes.sidebar === ${sidebarSize}`), '重开仍读取 pagehide 保存的最新尺寸');

  section('native unknown: list waits, live continues once, passive cycles never restart exhausted');
  const nativeLayout = await layoutJson(chrome);
  const nativeIds = await termList(wsA.id);
  // The next load is the Mac shell's page: its host is `e2e-native`, and layouts
  // are per host, so this page's saved layout is handed to that host as if it
  // had always been the one using the origin.
  await ev(chrome, `window.dispatchEvent(new PageTransitionEvent('pagehide')); for (const k of Object.keys(localStorage)) { const m = /^(loom\\..*)\\.self(\\..+)?$/.exec(k); if (m) localStorage.setItem(m[1] + '.e2e-native' + (m[2] || ''), localStorage.getItem(k)); }`);
  await ev(chrome, `localStorage.setItem('t11.native','unknown'); localStorage.setItem('t11.fail','500-always'); localStorage.setItem('t11.failWorkspaces',''); localStorage.setItem('t11.failCount','0')`);
  await reloadDocument(chrome);
  await sleep(900);
  const zeroWs = await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`);
  const zeroTerm = await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`);
  ok(zeroWs === 0 && zeroTerm === 0, 'native unknown 初始不独立发列表请求、不消耗预算');
  await dispatchLink(chrome, 'live');
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1' && (document.querySelector('.ws-state')?.textContent || '').includes('自动重连已停止')`, 'live 后列表走完 3 次并停止', 30000);
  const wsAfterLive = await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`);
  const termAfterLive = await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`);
  ok(wsAfterLive === 1 && termAfterLive === 3, `live 继续同一周期（workspace ${wsAfterLive}, terminal ${termAfterLive}）`);
  ok(await layoutJson(chrome) === nativeLayout, 'native unknown/live 过程不清空布局');
  for (let i = 0; i < 3; i++) {
    await dispatchLink(chrome, 'unknown', { attempt: 2, max: 3, exhausted: false, message: 'host down' });
    await dispatchLink(chrome, 'live');
  }
  await ev(chrome, `window.dispatchEvent(new Event('online')); window.dispatchEvent(new Event('focus'))`);
  await sleep(2500);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`) === 3, '被动 unknown/live、online/focus 不重开已耗尽终端列表');
  // A native host reconnect may re-read the workspace list (round-4 state
  // catch-up), but it must not add a terminal-list cycle after 3/3.
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`) >= 1, '工作区列表读取保持可用');
  // A user click while the native host is unknown is remembered for the next live.
  await dispatchLink(chrome, 'unknown', { attempt: 3, max: 3, exhausted: true, message: '自动重连已停止' });
  await sleep(100);
  const clickedStopped = await ev(chrome, `(() => { const b = document.querySelector('.sb-item.stopped'); if (!b) return false; b.click(); b.click(); return true; })()`);
  ok(clickedStopped, '状态栏有停止/手动重连入口');
  await sleep(500);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`) === 3, 'native unknown 时手动意图不提前发请求');
  await ev(chrome, `localStorage.setItem('t11.fail','')`);
  await dispatchLink(chrome, 'live');
  await until(chrome.page.evaluate, `__loom.term.workspaceStatus() === 'ready'`, '手动意图在 live 后只继续一次', 30000);
  const manualCalls = await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`);
  ok(manualCalls === 4, `手动意图只产生一次新列表请求（实际 ${manualCalls}）`);
  const nativeIdsAfter = await termList(wsA.id);
  ok(nativeIdsAfter.map((t) => t.id).sort().join(',') === nativeIds.map((t) => t.id).sort().join(','), 'native 恢复后接回原 terminal IDs');
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'POST' && c.url === '/api/terminals').length === 0`), 'native 恢复不创建新终端');
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.method === 'DELETE' && c.url.startsWith('/api/terminals/')).length === 0`), 'native 恢复不删除终端');
  await sleep(2500);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url.startsWith('/api/terminals?')).length`) === 4, '手动新周期成功后没有被被动事件重复');

  section('native unknown: startup workspace list waits and a single manual intent survives until live');
  const nativeWsLayout = await layoutJson(chrome);
  await ev(chrome, `localStorage.setItem('t11.native','unknown'); localStorage.setItem('t11.failWorkspaces','500-always'); localStorage.setItem('t11.fail','')`);
  await reloadDocument(chrome);
  await sleep(900);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`) === 0, 'native unknown 初始不发工作区请求');
  await dispatchLink(chrome, 'live');
  await until(chrome.page.evaluate, `document.documentElement.dataset.ready === '1' && (document.querySelector('.sb-empty')?.textContent || '').includes('自动重连已停止')`, '工作区列表走完 3 次', 30000);
  const wsCalls = await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`);
  ok(wsCalls === 3, `工作区列表恰好 3 次（实际 ${wsCalls}）`);
  for (let i = 0; i < 2; i++) { await dispatchLink(chrome, 'unknown', { attempt: 2, max: 3, message: 'down' }); await dispatchLink(chrome, 'live'); }
  await sleep(2000);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`) === 3, '被动 live 不重开已耗尽工作区列表');
  await dispatchLink(chrome, 'unknown', { attempt: 3, max: 3, exhausted: true, message: '自动重连已停止' });
  await sleep(100);
  const clickWsStopped = await ev(chrome, `(() => { const b = document.querySelector('.sb-item.stopped'); if (!b) return false; b.click(); b.click(); return true; })()`);
  ok(clickWsStopped, '工作区列表停止有状态栏手动入口');
  await ev(chrome, `localStorage.setItem('t11.failWorkspaces','')`);
  await dispatchLink(chrome, 'live');
  await until(chrome.page.evaluate, `__loom.app.workspaces.length === 2 && __loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.workspaceStatus() === 'ready'`, '工作区列表手动意图在 live 后恢复', 30000);
  ok(await ev(chrome, `window.__t11Calls.filter((c) => c.url === '/api/workspaces').length`) === 4, '工作区手动意图只产生一次新请求');
  const wsIdsAfterNative = await termList(wsA.id);
  ok(wsIdsAfterNative.map((t) => t.id).sort().join(',') === nativeIds.map((t) => t.id).sort().join(','), '工作区恢复后接回原 terminal IDs');
  await waitPaneCount(chrome, 2);
  ok(await layoutJson(chrome) === nativeWsLayout, '工作区手动恢复后布局保持');
  await ev(chrome, `localStorage.setItem('t11.native','')`);

  if (pageErrors.length) throw new Error('页面异常/console error：\n' + pageErrors.join('\n'));
  console.log(`\n通过 ${pass.length} 项断言。`);
} finally {
  await closeBrowser(chrome);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000 }); } catch { /* already stopped */ }
  try {
    const st = execFileSync(bin, ['status'], { env, encoding: 'utf8' });
    const m = st.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) process.kill(Number(m[1]), 'SIGTERM');
  } catch { /* no ptyd */ }
  await sleep(300);
  try { fs.rmSync(base, { recursive: true, force: true, maxRetries: 3 }); } catch { /* scratch */ }
}
