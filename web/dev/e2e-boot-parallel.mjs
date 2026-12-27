#!/usr/bin/env node
// Boot critical path (W5): health, the workspace/project list and the terminal
// list for the workspace the page is about to enter must go out together.
// The first screen and its navigation should be ready while health is held.
//
// The mock health answer is held by CDP Fetch for 650 ms. Resource timing then
// shows whether the list and terminal reads started while health was still in
// flight: with the fix they overlap it; if any of them is awaited first, they
// start only after the held health response ends.
//
//   node web/dev/e2e-boot-parallel.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a throwaway
// HOME and a random port. Never touches a real Loom/Orca server.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { nativeShellScript } from './native-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || null;
const KEEP = argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-boot-parallel-'));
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
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });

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

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.web]);
  // Restore that workspace at boot, as a real page does.
  // store.get JSON-parses values, so the id is stored as a JSON string.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});` });
  // The page loads more files than the default resource-timing buffer (250)
  // holds; without room the API reads this test times are never recorded.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `performance.setResourceTimingBufferSize(5000);` });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    const rec = window.__bootRec = { readyAt: null, rowAt: null, sigs: [] };
    const shown = (el) => !!el && !!el.offsetParent;
    const step = () => {
      const now = performance.now();
      if (rec.readyAt == null && document.documentElement.dataset.ready === '1') rec.readyAt = now;
      if (rec.rowAt == null && shown(document.querySelector('#sidebar [role=treeitem]'))) rec.rowAt = now;
      const s = JSON.stringify({ tools: shown(document.querySelector('.tabbar .workspace-tools')) });
      if (rec.sigs.at(-1)?.s !== s) rec.sigs.push({ t: now, s });
      if (now < 6000) requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  })();` });
  // FS-1, BG102-01: the status bar's connection item, every text it shows
  // during boot in order (the item is the one with the connection dot).
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__connTexts = [];
    new MutationObserver(() => { const t = document.querySelector('#statusbar .conn-dot')?.parentElement.textContent;
      if (t && window.__connTexts.at(-1) !== t) window.__connTexts.push(t); }).observe(document, { childList: true, subtree: true, characterData: true });` });

  // WebKit ResourceTiming starts after Playwright's route is released.
  // Observe each fetch at the page boundary so the intentionally held time
  // is included on both engines. The original fetch and response are intact.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    window.__bootFetch = []; const original = window.fetch;
    window.fetch = function(input, ...args) {
      const name = new URL(typeof input === 'string' ? input : input.url, location.href).href;
      const entry = { name, startTime: performance.now(), responseEnd: null };
      if (new URL(name).pathname.startsWith('/api/')) window.__bootFetch.push(entry);
      return original.call(this, input, ...args).then((response) => { entry.responseEnd = performance.now(); return response; });
    };
  })();` });

  // Hold /api/health for 650 ms; every other request flows normally.
  const HEALTH_HOLD_MS = 650;
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/health*', requestStage: 'Request' }] });
  // TST-FS3: on the native-shell reload below main.js is also held, so the
  // page's modules finish well after a fixed wait would have sent `live`.
  const MODULE_HOLD_MS = 1500;
  const LIST_HOLD_MS = 1000;
  const holdFor = (url) => (url.includes('/js/main.js') ? MODULE_HOLD_MS : url.includes('/api/workspaces') ? LIST_HOLD_MS : HEALTH_HOLD_MS);
  page.on('Fetch.requestPaused', async (p) => {
    try {
      await sleep(holdFor(p.request.url));
      await page.send('Fetch.continueRequest', { requestId: p.requestId });
    }
    catch { /* page closed */ }
  });

  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  // B2: ready no longer waits for health; its timing entry exists once it answered.
  await until(`window.__bootFetch.filter((e) => e.responseEnd !== null).some((e) => new URL(e.name).pathname === '/api/health')`, 'health 返回', 10000);
  // Until every core socket is open, i.e. the moment the old code flipped to 「已断开」 is over.
  await until(`[...document.querySelectorAll('#statusbar .sb-item')].some((e) => e.textContent === '已连接')`, '状态栏显示已连接', 15000);
  const connTexts = await ev('window.__connTexts');
  // The bar is drawn before boot's first request can be answered.
  ok(connTexts.join() === '正在连接…,已连接', `正常启动时连接项从「正在连接…」直接到「已连接」，没有断开/重连（${JSON.stringify(connTexts)}）`);
  const timing = await ev(`(() => { const out = {};
    for (const e of window.__bootFetch.filter((e) => e.responseEnd !== null)) {
      if (!e.name.includes('/api/')) continue;
      const k = new URL(e.name).pathname;
      if (!out[k] || e.startTime < out[k].start) out[k] = { start: e.startTime, end: e.responseEnd };
    }
    return out; })()`);
  await shot('boot');
  ok(await ev(`performance.getEntriesByType('resource').length`) < 5000, '资源计时缓冲没有写满');

  const health = timing['/api/health'];
  const workspaces = timing['/api/workspaces'];
  const projects = timing['/api/projects'];
  const terminals = timing['/api/terminals'];
  ok(!!health && health.end - health.start >= HEALTH_HOLD_MS - 100, `health 被 CDP 持有 ${Math.round(health.end - health.start)}ms`);
  ok(!!workspaces && !!terminals, '工作区列表和终端列表都发出了请求');
  // The page must not serialize on health: the reads never wait for its
  // answer. With the old order they start after health's responseEnd.
  ok(workspaces.start < health.end - 300, `工作区列表不等 health（${Math.round(workspaces.start)} < ${Math.round(health.end)}）`);
  ok(projects.start < health.end - 300, `项目列表不等 health（${Math.round(projects.start)} < ${Math.round(health.end)}）`);
  ok(terminals.start < health.end - 300, `终端列表不等 health（${Math.round(terminals.start)} < ${Math.round(health.end)}）`);
  // Prefetching the terminal list is what removes the third serial hop.
  ok(terminals.start < workspaces.end, `终端列表在等待工作区列表之前就发出（${Math.round(terminals.start)} < ${Math.round(workspaces.end)}）`);
  const spread = Math.max(workspaces.start, projects.start, terminals.start) - Math.min(workspaces.start, projects.start, terminals.start);
  ok(spread < 300, `三个启动请求几乎同时发出（相差 ${Math.round(spread)}ms）`);

  // B2: the first screen does not wait for health.
  await sleep(300); // frames after health's answer
  const rec = await ev(`window.__bootRec`);
  const healthReads = await ev(`window.__bootFetch.filter((e) => e.responseEnd !== null).filter((e) => new URL(e.name).pathname === '/api/health').length`);
  ok(rec.readyAt != null && rec.readyAt < health.end - 300, `health 返回前页面已就绪（${Math.round(rec.readyAt)} < ${Math.round(health.end)}）`);
  ok(rec.rowAt != null && rec.rowAt < health.end - 300, `health 返回前侧栏已有行（${Math.round(rec.rowAt)} < ${Math.round(health.end)}）`);
  const at = (t) => rec.sigs.filter((x) => x.t <= t).at(-1)?.s;
  ok(JSON.parse(at(rec.readyAt) || '{}').tools, '就绪时可从工作区工具打开文件');
  ok(rec.sigs.every(x => x.t <= rec.readyAt || x.s === at(rec.readyAt)), 'health 返回后工具入口保持稳定');
  ok(healthReads === 1, `启动只请求一次 health（${healthReads} 次）`);
  // It still goes out with the lists (version, ptyd, warnings), it is only not waited for.
  ok(Math.abs(health.start - workspaces.start) < 300, `health 与列表一起发出（相差 ${Math.round(health.start - workspaces.start)}ms）`);

  // FS-1 neighbour: a slow workspace list is not an empty one. The sidebar
  // must not say 「暂无项目」 before the first list read answered.
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/health*', requestStage: 'Request' }, { urlPattern: '*/api/workspaces*', requestStage: 'Request' }] });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__emptyShown = false; new MutationObserver(() => { if ([...document.querySelectorAll('#sidebar .sb-empty')].some((e) => e.textContent === '暂无项目')) window.__emptyShown = true; }).observe(document, { childList: true, subtree: true });` });
  await ev('window.__oldDocument = true');
  await page.send('Page.reload', {});
  await until(`!window.__oldDocument && document.documentElement.dataset.ready === '1'`, '列表慢时页面就绪', 30000);
  ok(!(await ev('window.__emptyShown')), '工作区列表还没回来时侧栏不显示「暂无项目」');
  // Back to holding health only, as the phases below expect.
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/health*', requestStage: 'Request' }] });

  // Upgrade a saved layout from the previous embedded editor release.
  const editorLayoutKey = 'loom.ws.' + await ev('__loom.activeHostID()') + '.' + ws.id;
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    const key = ${JSON.stringify(editorLayoutKey)};
    const ui = JSON.parse(localStorage.getItem(key) || '{}');
    const ctx = ui.ctx || 'root:' + ${JSON.stringify(roots.container)};
    ui.ctx = ctx; ui.codeHidden = false; ui.editorState = 1;
    const settings = JSON.parse(localStorage.getItem('loom.settings') || '{}');
    settings.rightPanel = 'editor'; localStorage.setItem('loom.settings', JSON.stringify(settings));
    ui.editorTabs = { tabs: [{ id: 'e2e-boot-editor', title: 'demo', context: ctx, roots: [${JSON.stringify(roots.container)}] }], active: 'e2e-boot-editor', manual: true };
    localStorage.setItem(key, JSON.stringify(ui));
  })();` });
  await ev('window.__oldDocument = true');
  await page.send('Page.reload', {});
  await until(`!window.__oldDocument && window.__bootFetch.some(e => e.responseEnd !== null && new URL(e.name).pathname === '/api/health')`, '旧布局启动后 health 返回', 10000);
  await until(`!window.__oldDocument && document.documentElement.dataset.ready === '1' && document.querySelector('#files')?.offsetWidth > 0`, '旧布局恢复为文件面板');
  ok(await ev(`!('editorTabs' in __loom.app.ui) && !document.querySelector('.code-frame')`), '系统不再保留旧的内嵌编辑器标签');
  const editorBootHealth = await ev(`window.__bootFetch.filter((e) => e.responseEnd !== null).filter((e) => new URL(e.name).pathname === '/api/health').length`);
  ok(editorBootHealth === 1, `旧布局启动也只请求一次 health（${editorBootHealth} 次）`);
  const term = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.container, cols: 80, rows: 24 });
  await apiPost('/__mock/io-delay', { ms: 0, ids: { [term.id]: 400 } });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__ioOpen = null; { const O = WebSocket; window.WebSocket = new Proxy(O, { construct(t, a) { const w = Reflect.construct(t, a); if (new URL(String(a[0])).pathname.endsWith('/io')) w.addEventListener('open', () => { window.__ioOpen ??= performance.now(); }); return w; } }); }` });
  await ev('window.__oldDocument = true');
  await page.send('Page.reload', {});
  await until(`!window.__oldDocument && window.__ioOpen != null && document.documentElement.dataset.ready === '1'`, '延迟终端正常恢复');
  ok(await ev(`!window.__bootFetch.some(e => /\\/(vscode|editor)(\\/|$)/.test(new URL(e.name).pathname)) &&
    !performance.getEntriesByType('resource').some(e => e.name.includes('/code-editor/'))`), '启动和终端连接不请求旧编辑器或预加载源码编辑资源');
  await apiPost('/__mock/io-delay', { ms: 0, ids: {} });

  // F6: a native shell whose link is unknown must not prefetch the terminal
  // list; that answer would be consumed after the outage wait. The normal
  // switch reads it once the link is live.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: nativeShellScript({ hostID: 'test-host', state: { links: { 'test-host': { connection: 'unknown' } } } }) });
  await ev(`window.__beforeReload = true`);
  // TST-FS3: main.js is held on this reload, so the page's modules finish
  // well after the moment a fixed wait would have sent `live`.
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/health*', requestStage: 'Request' }, { urlPattern: '*/js/main.js*', requestStage: 'Request' }] });
  await page.send('Page.reload', { ignoreCache: true });
  // Boot asks for health right after the prefetch decision, and health is
  // held 650 ms: once it has answered, a prefetch would have answered too.
  // The live signal must reach the new page's listener, not the old page.
  await until(`!window.__beforeReload && !!window.loomNative && window.__bootFetch.filter((e) => e.responseEnd !== null).some((e) => new URL(e.name).pathname === '/api/health')`, '刷新后的启动读到了 health', 30000);
  const prefetched = await ev(`window.__bootFetch.filter((e) => e.responseEnd !== null).filter((e) => e.name.includes('/api/terminals?') && new URL(e.name).searchParams.has('ws')).length`);
  ok(prefetched === 0, `链路未知时不预取终端列表（${prefetched} 个请求）`);
  // As the shell does (mac Connection.script): the value is stored on
  // window.loomNative before the event, so a page whose modules load after the
  // push still reads it.
  await ev(`(() => { const m = { type: 'connection', hostID: 'test-host', state: 'live' }; window.loomNative.links['test-host'].connection = m.state; window.dispatchEvent(new CustomEvent('loom:native', { detail: m })); })()`);
  await until(`document.documentElement.dataset.ready === '1'`, '链路恢复后页面就绪', 30000);
  const afterLive = await ev(`window.__bootFetch.filter((e) => e.responseEnd !== null).filter((e) => e.name.includes('/api/terminals?') && new URL(e.name).searchParams.has('ws')).length`);
  ok(afterLive > 0, `链路恢复后正常读取终端列表（${afterLive} 个请求）`);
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
  console.log(failed || errors.length ? 'E2E（boot-parallel）失败' : `E2E（boot-parallel）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
