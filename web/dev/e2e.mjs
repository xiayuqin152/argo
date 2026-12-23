#!/usr/bin/env node
// End-to-end walk-through of the Loom web UI (docs/api.md v1.3/v1.5) against
// dev/mock.mjs in headless Chromium over CDP. Drives the real page with real
// key/mouse events where it matters, asserts on DOM, terminal buffers and the
// mock's record of terminal input and bridge traffic, takes screenshots, and
// fails on any page exception / console error of the Loom page (errors inside
// the VS Code iframe are listed separately and do not fail the run).
//
//   node web/dev/e2e.mjs [--shots /tmp/loom-p2-e2e] [--keep]
//        [--vscode-tar <openvscode tarball> | --vscode-dir <extracted dir>]   (real VS Code on the right)
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { browserScenario } from './e2e-browser.mjs';
import { FIXTURE_HOST, nativeShellScript } from './native-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-p2-e2e';
const W = 1440, H = 900;
const vscodeArgs = opt('--vscode-tar') ? ['--vscode-tar', opt('--vscode-tar')] : opt('--vscode-dir') ? ['--vscode-dir', opt('--vscode-dir')] : [];
const REAL_VSCODE = vscodeArgs.length > 0;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast', ...vscodeArgs], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body) => (await fetch(BASE + p, { method: 'POST', headers: AUTH, body: JSON.stringify(body) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];      // Loom page
const frameErrors = []; // inside the VS Code iframe (reported, not failing)
const ctxFrame = new Map();
let mainFrame = null;
const isVs = (url) => typeof url === 'string' && url.startsWith(BASE + '/vscode');
const route = (frameId, url, msg) => ((frameId && mainFrame && frameId !== mainFrame) || isVs(url) ? frameErrors : errors).push(msg);
page.on('Runtime.executionContextCreated', (p) => ctxFrame.set(p.context.id, p.context.auxData?.frameId));
page.on('Runtime.exceptionThrown', (p) => route(ctxFrame.get(p.exceptionDetails.executionContextId), p.exceptionDetails.url, 'exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') route(ctxFrame.get(p.executionContextId), p.stackTrace?.callFrames?.[0]?.url, 'console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') route(null, p.entry.url, 'log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Performance.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
// stand-in for the Mac shell bridge so notify/badge/setTitle can be asserted
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: nativeShellScript({ hostID: FIXTURE_HOST }) + `if (window === window.top) {
  window.__longtasks = []; window.__focusLog = []; window.addEventListener('blur', () => __focusLog.push(Math.round(performance.now()) + ' blur ' + document.activeElement?.tagName + ' inert=' + [...document.querySelectorAll('iframe')].map((f) => f.inert + ':' + (f.closest('.code-frame')?.dataset.ctx || '').split('/').pop()).join(','))); document.addEventListener('focusin', (e) => __focusLog.push(Math.round(performance.now()) + ' in ' + e.target.tagName + '.' + e.target.className)); try { new PerformanceObserver((l) => { for (const e of l.getEntries()) window.__longtasks.push({ d: e.duration, n: e.name }); }).observe({ type: 'longtask', buffered: true }); } catch {} }` });
mainFrame = (await page.send('Page.getFrameTree')).frameTree.frame.id;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js, options) => page.evaluate(js, options);
let step = 0;
const results = [];
const numbers = {};
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push('✓ ' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 10000) {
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
const MODS = { alt: 1, ctrl: 2, meta: 4, shift: 8 };
const KEYS = { Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, ArrowRight: 39, ArrowLeft: 37, Tab: 9, Home: 36, End: 35 };
async function key(k, { ctrl, shift, alt, meta } = {}) {
  const modifiers = (ctrl ? MODS.ctrl : 0) | (shift ? MODS.shift : 0) | (alt ? MODS.alt : 0) | (meta ? MODS.meta : 0);
  let code, keyName = k, vk;
  if (/^[a-z]$/i.test(k)) { code = 'Key' + k.toUpperCase(); vk = k.toUpperCase().charCodeAt(0); keyName = shift ? k.toUpperCase() : k.toLowerCase(); }
  else if (/^\d$/.test(k)) { code = 'Digit' + k; vk = 48 + +k; }
  else if (k === ']') { code = 'BracketRight'; vk = 221; }
  else if (k === '[') { code = 'BracketLeft'; vk = 219; }
  else { code = k; vk = KEYS[k]; }
  const text = !ctrl && !meta && !alt && keyName.length === 1 ? keyName : k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
}
const type = (s) => page.send('Input.insertText', { text: s });
async function click(selector, { button = 'left', count = 1, modifiers = 0 } = {}) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return {x: b.left + Math.min(b.width/2, 40), y: b.top + b.height/2}; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y, modifiers });
  for (let c = 1; c <= count; c++) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button, clickCount: c, modifiers });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button, clickCount: c, modifiers });
  }
  await sleep(150);
}
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;
const ctxRow = (key) => `document.querySelector('.directory-option[data-ctx=' + CSS.escape(${JSON.stringify(key)}) + ']')`;
async function openDirectories() {
  await ev('void __loom.sidebar.openDirectories(__loom.app.ws)');
  await until(q('.directory-option[data-ctx]'), '按需工作目录选择器打开');
}
async function chooseContext(ctx) {
  await openDirectories();
  await click(ctxRow(ctx));
  await until(`__loom.app.ui.ctx === ${JSON.stringify(ctx)} && !document.querySelector('.dialog')`, '选择工作目录并关闭选择器');
}
// v1.33: a Workspace's directories are the Project's registered roots. The
// old "添加文件夹" item became 「添加仓库…」 (the focus picker), whose 「添加目录…」
// opens the folder browser. Saving follows the new directory in this
// Workspace, which is what the old item achieved for the single directory.
async function addFolder(newRepo, { alsoCheck } = {}) {
  await click(q(`.ws-row[data-ws="${wsId}"]`), { button: 'right' });
  await until(q('.menu'), '工作区菜单');
  await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find((e) => /添加仓库|管理关注仓库/.test(e.textContent))`);
  await until(byText('.dialog .btn', '添加目录'), '关注仓库对话框');
  await click(byText('.dialog .btn', '添加目录'));
  await until(q('input[aria-label="路径"]'), '追加新仓库选择器');
  await until(`document.querySelector('input[aria-label="路径"]').value.length > 0`, '初始目录加载');
  await ev(`document.querySelector('input[aria-label="路径"]').value = ${JSON.stringify(newRepo)}`);
  await click(q('input[aria-label="路径"]')); await key('Enter');
  const tail = newRepo.split('/').filter(Boolean).slice(-3).join('/');
  await until(`document.querySelector('.browse-path').textContent.includes(${JSON.stringify(tail)})`, '进入新仓库目录');
  await click(byText('.dialog footer .btn', '选择此文件夹'));
  if (alsoCheck) {
    await ev(`(() => { const b = document.querySelector('.dialog .focus-row[data-root=${JSON.stringify(alsoCheck)}] input[type=checkbox]'); if (b && !b.checked) { b.checked = true; b.dispatchEvent(new Event('change', { bubbles: true })); } })()`);
  }
  await until(`[...document.querySelectorAll('.dialog .focus-row')].some((r) => r.dataset.root === ${JSON.stringify(newRepo)})`, '新目录出现在关注列表');
  await click(byText('.dialog footer .btn', '保存关注'));
  await until(`!document.querySelector('.dialog')`, '保存关注并关闭');
}
const inputLog = async (termId) => (await apiGet(`/__mock/terminals/${termId}/input-log`)).data;
const bridgeLog = async (wsId) => (await apiGet(`/__mock/bridge/log?ws=${wsId}`));
// The same context can have several real scope connections over time (explicit
// reload/recreation). Positive injection must use the scope of the iframe that
// is actually visible; a context-wide first match would be an old connection
// the page correctly rejects.
const visibleScopeExpression = (ctx) => `(() => {
  const f = [...document.querySelectorAll('.code-frame')].find((x) => x.dataset.ctx === ${JSON.stringify(ctx)} && !x.hidden);
  const src = f?.querySelector('iframe')?.src || '';
  return src ? new URL(src).searchParams.get('workspace') : null;
})()`;
const visibleScope = (ctx) => ev(visibleScopeExpression(ctx));
const visibleWindow = async (wsId, ctx) => {
  const scope = await visibleScope(ctx);
  const all = (await bridgeLog(wsId)).windows.filter((x) => x.context === ctx);
  const w = all.find((x) => x.workspaceFile === scope);
  console.log(`  · window id: ctx=${ctx} visibleScope=${scope || 'none'} selected=${w?.window || 'none'} candidates=${all.map((x) => `${x.window}:${x.online === false ? 'offline' : 'online'}`).join(',')}`);
  return w;
};
const windowOf = async (wsId, ctx) => {
  console.log(`  · waiting native scope: ctx=${ctx} visibleScope=${await visibleScope(ctx) || 'pending'}`);
  const w = await until(`(async()=>{
    const scope=${visibleScopeExpression(ctx)};
    if(!scope)return false;
    const j=await (await fetch('/__mock/bridge/log?ws='+${JSON.stringify(wsId)})).json();
    return j.windows.find(w=>w.context===${JSON.stringify(ctx)}&&w.workspaceFile===scope&&w.online!==false)||false;
  })()`, `${ctx} 当前可见 iframe 的 native row 上线`, 20000);
  console.log(`  · native ready: scope=${w.workspaceFile} window=${w.window}`);
  return w;
};
const injectWindow = async (wsId, ctx, msg) => {
  const w = await windowOf(wsId, ctx);
  const r = await apiPost('/__mock/bridge/inject', { ws: wsId, msg: { ...msg, window: w.window, folders: w.folders } });
  if (!r.delivered) throw new Error(`注入没有页面连接：${JSON.stringify(r)}`);
  return r;
};
const setWindowOnline = async (wsId, ctx, online) => {
  const w = await visibleWindow(wsId, ctx);
  if (!w) throw new Error(`没有 ${ctx} 的编辑器窗口`);
  return apiPost('/__mock/bridge/windows', { ws: wsId, context: ctx, window: w.window, folders: w.folders, online });
};
const termText = (id) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`;
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web, tools: 'root:' + roots.tools, task: 'task:feat-billing', container: 'root:' + roots.container };
const termsIn = async (wsId, ctx) => apiGet(`/api/terminals?ws=${wsId}&context=${encodeURIComponent(ctx)}`);
async function newTerminalVia(menuLabel = '新建终端') {
  await click(q('.tab-new'));
  await until(q('.menu'), '＋ 菜单打开');
  await click(byText('.menu [role^=menuitem]', menuLabel));
}
const vsLoaded = (ctx) => `(() => { const f = document.querySelector('.code-frame[data-ctx=' + CSS.escape(${JSON.stringify(ctx)}) + ']'); const d = f && !f.hidden && f.querySelector('iframe').contentDocument; return !!(d && d.querySelector('.monaco-workbench')); })()`;

let failed = null;
let wsId;
try {
  console.log('1. 鉴权与首次打开');
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  ok(await ev(`location.pathname === '/' && !location.search`), '口令只出现在第一次请求，303 后地址栏不含口令');
  ok(await ev(`!document.cookie.includes('${info.token}')`), `loom_${info.port} cookie 是 HttpOnly，脚本读不到`);
  ok(await ev(`document.documentElement.classList.contains('loom-mac') === /Mac/.test(navigator.platform)`), 'loom-mac 类只在 Mac 壳里出现');
  await until(byText('.sb-empty', '新建的项目会列在这里'), '无项目时侧栏显示指向主区的空状态');
  await until(byText('.no-project', '还没有项目'), '无项目时中间区显示「还没有项目」引导');
  // WOW-04: brand mark, 新建项目 + 使用说明 (连接开发机 needs a shell that
  // announces hosts.manage; the bridge stub here lists no caps), then a kbd row.
  await until(`!!${q('.no-project .brand-mark')} && ${q('.no-project .brand-mark')}.getAttribute('src').endsWith('/favicon.svg')`, '首屏空态带 Argo 标志');
  ok(await ev(`[...document.querySelectorAll('.no-project .row .btn')].map((b) => b.textContent.trim())`).then((t) => JSON.stringify(t) === JSON.stringify(['新建项目', '使用说明'])), '首屏空态两个无项目也能用的动作（连接开发机在旧壳/浏览器中隐藏）');
  ok(await ev(`${q('.no-project .kbd-row')}?.querySelectorAll('kbd').length === 2`), '首屏空态带一行快捷键提示');

  // WOW-08: the mock's default summary has no token in range — the usage
  // panel shows one explanatory block, not zero figures and empty charts.
  await ev(`window.loom.command('usageStats')`);
  await until(`!!${q('.usage-panel .us-empty')}`, '无数据时用量面板只显示空态块');
  ok(await ev(`!!${q('.us-empty h3')}?.textContent.includes('Token 记录') && !${q('.usage-panel .us-big')} && !${q('.usage-panel .us-ranks')}`), '空态块说明原因并隐藏大数字与排行');
  await apiPost('/__mock/usage', { today: { input: 100, output: 20, cacheRead: 30, cacheWrite: 4, requests: 2 }, sources: [{ home: home + '/.claude', engine: 'claude', label: 'Claude Code', files: 1 }] });
  await click(q('.usage-panel button[title="重新读取 transcript"]'));
  await until(`!!${q('.usage-panel .us-big')} && !${q('.usage-panel .us-empty')}`, '读到 Token 后恢复完整布局');
  ok(await ev(`(() => { const w = document.createTreeWalker(${q('.usage-panel')}, NodeFilter.SHOW_TEXT); let n; while ((n = w.nextNode())) if (n.textContent.trim() === 'null') return false; return true; })()`), '有数据布局不渲染裸 null（空的按 Agent 段被丢弃）');
  await key('Escape');
  await until(`!${q('.usage-panel')}`, 'Esc 关闭用量面板');

  console.log('2. 手动工作区：父目录仅加入自身，再明确添加仓库与 worktree');
  await click(byText('.ctx-empty .no-project .btn', '新建项目'));
  await until(q('.dialog'), '对话框打开');
  ok(await ev(`!!document.querySelector('#np-path') && !document.querySelector('.mode-pick') && !document.querySelector('#nw-wt')`), '项目明确选择默认目录，不自动创建 worktree');
  await ev(`document.querySelector('#np-name').value='Demo'`);
  await click(byText('.dialog .btn', '选择…'));
  await until(`document.querySelectorAll('.dialog').length === 2 && document.querySelectorAll('.dialog')[1].querySelector('.browse-list [role=option]')`, '目录选择器打开');
  await ev(`(() => { const i = document.querySelectorAll('.dialog')[1].querySelector('input.text'); i.value = ${JSON.stringify(roots.container)}; i.focus(); })()`);
  await key('Enter');
  await until(`document.querySelectorAll('.dialog')[1].querySelector('.browse-path').textContent.includes('demo')`, '进入容器目录');
  await click(`[...document.querySelectorAll('.dialog')[1].querySelectorAll('footer .btn')].find((b) => b.textContent.includes('选择此文件夹'))`);
  await until(`document.querySelectorAll('.dialog').length === 1`, '目录选择器关闭');
  ok(await ev(`document.getElementById('np-path').value === ${JSON.stringify(roots.container)}`), '项目路径保留明确选中的父目录');
  await shot('new-workspace');
  await click(byText('.dialog footer .btn', '创建'));
  await until(`__loom.app.ws?.roots.length === 1`, '只加入所选父目录');
  wsId = await ev('__loom.app.wsId');
  ok(await ev(`__loom.app.ws.roots[0].path === ${JSON.stringify(roots.container)}`), '父目录中的子仓库没有被导入');
  for (const folder of [roots.api, roots.web, roots.tools, roots.apiWt, roots.webWt]) {
    await addFolder(folder, { alsoCheck: roots.container });
    await until(`__loom.app.ws.roots.some(r => r.path === ${JSON.stringify(folder)})`, '只追加所选目录');
  }
  await openDirectories();
  const rowNames = await until(`(() => { const r = [...document.querySelectorAll('.directory-option[data-ctx]')].map((x) => x.dataset.ctx); return r.length >= 7 && r; })()`, '按需入口列出全部上下文');
  ok(JSON.stringify(rowNames) === JSON.stringify([K.container, K.api, K.web, K.tools, K.task, 'root:' + roots.apiWt, 'root:' + roots.webWt]),
    '目录选择器：手选父目录 → svc-api/svc-web/tools → 任务 feat-billing → 两个 worktree');
  ok(await ev(`${ctxRow(K.api)}.textContent.includes('master') && ${ctxRow(K.tools)}.textContent.includes('dev')`), '仓库行显示分支');
  ok(await ev(`!document.querySelector('#sidebar [data-ctx]') && !${ctxRow(K.api)}.querySelector('.dirty')`), '主侧栏只保留 Project → Workspace，目录无文件 dirty 点');
  await click(ctxRow(K.api));
  await openDirectories();
  ok(await ev(`__loom.app.ui.ctx === ${JSON.stringify(K.api)} && ${ctxRow(K.api)}.getAttribute('aria-pressed') === 'true'`), '目录入口标明当前上下文');
  await key('Escape');
  await shot('manual-workspace');

  console.log('3. 每个上下文自己的终端标签；＋ 新终端 cwd 就是上下文目录');
  await newTerminalVia();
  let apiTerms = await until(`(async () => { const r = await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.api)})); const j = await r.json(); return j.length === 1 && j; })()`, 'svc-api 里有一个终端');
  ok(apiTerms[0].cwd === roots.api && apiTerms[0].context === K.api, `＋ 新终端：cwd=${apiTerms[0].cwd}，context=${apiTerms[0].context}`);
  const apiShell = apiTerms[0].id;
  await until(`${termText(apiShell)}.includes('@mock:')`, '提示符出现');
  await until(`document.activeElement?.classList.contains('xterm-helper-textarea')`, '新终端获得焦点');
  await chooseContext(K.tools);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.tools)}`, '切到 tools');
  ok(await ev(`document.querySelectorAll('#center .tab').length === 0 && !!document.querySelector('#center .ctx-space:not([hidden]) .ctx-empty')`), 'tools 自己的终端区是空的（不显示 svc-api 的标签）');
  await click(byText('#center .ctx-space:not([hidden]) .ctx-empty .btn', '新建终端'));
  const toolsTerms = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.tools)}))).json(); return j.length === 1 && j; })()`, 'tools 里有一个终端');
  ok(toolsTerms[0].cwd === roots.tools, 'tools 的终端 cwd 是 tools 目录');
  const toolsShell = toolsTerms[0].id;
  await chooseContext(K.api);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.api)}`, '切回 svc-api');
  ok(await ev(`document.querySelectorAll('#center .tab').length === 1 && document.querySelector('#center .ctx-space:not([hidden]) .pane').dataset.term === ${JSON.stringify(apiShell)}`), '切回 svc-api：只有它自己的那个标签，终端没有重建');
  numbers.switchMs = await ev('window.__loomLastSwitchMs');
  ok(numbers.switchMs < 100, `同工作区切换上下文耗时 ${numbers.switchMs.toFixed(1)} ms（< 100 ms）`);

  console.log('4. 任务上下文：＋ 菜单列出任务里的仓库，默认上次用的');
  await chooseContext(K.task);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.task)}`, '切到任务 feat-billing');
  await click(q('.tab-new'));
  await until(q('.menu'), '＋ 菜单');
  const radios = await ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].map((b) => b.textContent + '|' + b.getAttribute('aria-checked')).filter((t) => t.startsWith('svc-'))`);
  ok(radios.length === 2 && radios[0].startsWith('svc-api') && radios[0].endsWith('true') && radios[1].startsWith('svc-web'), '菜单列出 svc-api / svc-web，默认第一个：' + radios.join(', '));
  ok(await ev(`!![...document.querySelectorAll('.menu [role=menuitem][aria-disabled=true]')].find((b) => /doubao/i.test(b.textContent))`), '配置了但没装的 Agent CLI 置灰');
  ok(await ev(`(() => { const s = [...document.querySelectorAll('.menu .sub')]; return s.length > 0 && s.some((e) => e.scrollWidth > e.clientWidth) && s.every((e) => e.title === e.textContent); })()`), '菜单里被省略号截断的说明（如「团队 Leader」）悬停可看全文');
  await shot('task-plus-menu');
  await click(byText('.menu [role=menuitemradio]', 'svc-web'));
  ok(await ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].find((b) => b.textContent.includes('svc-web')).getAttribute('aria-checked') === 'true'`), '选中 svc-web，菜单保持打开');
  await click(byText('.menu [role^=menuitem]', '新建终端'));
  const taskTerms = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.task)}))).json(); return j.length === 1 && j; })()`, '任务里有一个终端');
  ok(taskTerms[0].cwd === roots.webWt, '终端在 svc-web 的 worktree 里启动');
  await click(q('.tab-new'));
  await until(q('.menu'), '再次打开 ＋ 菜单');
  ok(await ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].find((b) => b.textContent.includes('svc-web')).getAttribute('aria-checked') === 'true'`), '再次打开时默认是上次用的 svc-web');
  await key('Escape');
  await until(`!document.querySelector('.menu')`, 'Esc 关闭菜单');
  await click(q('.tab-new'), { modifiers: MODS.alt });
  await until(q('.menu'), 'Alt+点击 ＋');
  ok(await ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].filter((b) => !b.textContent.startsWith('团队')).length === ${await ev('__loom.app.ws.roots.length')}`), 'Alt+点击 ＋ 列出工作区的全部根目录');
  await key('Escape');

  console.log('5. 拆分继承聚焦终端此刻的目录（cwdNow）');
  await chooseContext(K.api);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(apiShell)})`);
  await sleep(200);
  await type('cd internal/billing');
  await key('Enter');
  await until(`${termText(apiShell)}.includes('svc-api/main/internal/billing$')`, 'shell 里 cd 到 internal/billing');
  await click(`document.querySelector('#center .tabbar .tools button')`); // 窗格布局
  await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.startsWith('向右拆分'))`);
  apiTerms = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.api)}))).json(); return j.length === 2 && j; })()`, '拆分出第二个终端');
  const splitTerm = apiTerms.find((t) => t.id !== apiShell);
  ok(splitTerm.cwd === roots.api + '/internal/billing', `新窗格 cwd = 聚焦终端的 cwdNow（${splitTerm.cwd}）`);
  await until(`document.querySelectorAll('#center .ctx-space:not([hidden]) .term-tabview:not([hidden]) .pane').length === 2`, '一个标签里两个窗格');
  ok(await ev(`[...document.querySelectorAll('#center .ctx-space:not([hidden]) .pane-head .dir')].map((d) => d.textContent).every((t) => t.startsWith('svc-api'))`), '窗格标题栏显示目录（相对仓库名）');

  console.log('6. 右侧 VS Code');
  await ev(`__loom.bus.emit('toggle-code', true); true`);
  await ev(`__loom.code.selectRoot(${JSON.stringify(K.api)},${JSON.stringify(roots.api)})`);
  if (REAL_VSCODE) {
    await until(vsLoaded(K.api), '右侧 iframe 里真 VS Code 工作台加载完成', 60000);
    await until(`(async () => { const r = await fetch('/__mock/bridge/log?ws=${wsId}'); const j = await r.json(); return j.windows.some((w) => w.context === ${JSON.stringify(K.api)}); })()`, 'svc-api 的 VS Code 窗口上线（windows 推送）', 20000);
    await sleep(2500);
  } else {
    await until(`!!document.querySelector('.code-frame[data-ctx=' + CSS.escape(${JSON.stringify(K.api)}) + '] iframe').contentDocument?.querySelector('.monaco-workbench')`, '右侧 iframe 加载（mock 占位页）');
  }
  ok(await ev(`!document.querySelector('.code-frame:not([hidden]) .skeleton')`), '加载完成后骨架移除');
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.windows.some((w) => w.context === ${JSON.stringify(K.api)} && w.online !== false); })()`, 'svc-api 的 VS Code 窗口上线（windows 推送）', 20000);
  await shot('vscode');

  console.log('7. 联动：VS Code 发送到 Agent');
  await newTerminalVia('Claude Code');
  const agentTerm = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.api)}))).json(); const a = j.find((t) => t.agent); return a && a.id; })()`, 'svc-api 里启动 Claude Code Agent');
  // FT8-03: the first full-permission Agent says so once, over the terminal.
  const permNote = `[data-term="${agentTerm}"] .pane-note`;
  await until(`${q(permNote)}?.textContent.includes('完全自主') && ${q(permNote)}.textContent.includes('启动权限')`, '第一次启动 Agent：窗格头下方说明「以完全自主启动」');
  await shot('perm-note');
  await click(q(permNote + ' button'));
  await until(`!${q(permNote)}`, '点「知道了」关闭说明');
  ok(await ev(`JSON.parse(localStorage.getItem('loom.seen'))['agent-full-permission'] === true`), '说明记入 loom.seen，只出现一次');
  await until(`__loom.term.paneOf(${JSON.stringify(agentTerm)})?.bracketedMode === true`, 'Agent CLI 打开了 bracketed paste（2004）');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  const code = 'func handleHealth(w http.ResponseWriter, r *http.Request) {\n\tfmt.Fprintln(w, "ok")\n}';
  let b0 = (await inputLog(agentTerm)).length;
  const shellBeforeReference = await inputLog(apiShell);
  await injectWindow(wsId, K.api, { type: 'send', context: K.api, path: roots.api + '/cmd/server/main.go', version: 1,
    hasSelection: true, startLine: 9, endLine: 11, selectionEndLine: 11, startCharacter: 0, endCharacter: 1, text: code, language: 'go' });
  const contextChip = `[data-term="${agentTerm}"] .ac-chip`;
  const agentRun = (await apiGet(`/api/terminals/${agentTerm}`)).agent.run;
  const submitQuestion = async (text) => {
    await apiPost(`/api/agents/${agentRun}/reset`);
    await ev(`${q(`[data-term="${agentTerm}"] .dq-input`)}.value=${JSON.stringify(text)};${q(`[data-term="${agentTerm}"] .dq-input`)}.focus()`);
    await key('Enter');
  };
  const finishMockTurn = async () => {
    await until(`(async()=> (await (await fetch('/api/agents/${agentRun}/queue')).json()).state==='waiting')()`, '假 Agent 完成当前修改并提问');
    await apiPost(`/api/terminals/${agentTerm}/input`, { data: '是\r' });
    await until(`(async()=> (await (await fetch('/api/agents/${agentRun}/queue')).json()).state==='done')()`, '假 Agent 收到回答后完成当前回合');
  };
  await until(`${q(contextChip + ' .ac-name')}?.textContent === '@cmd/server/main.go#9-11'`, '选区自动关联可见 Agent，显示 compact 行号引用');
  ok((await inputLog(agentTerm)).length === b0 && await inputLog(apiShell) === shellBeforeReference, '选区只更新草稿，Agent 与 shell 都没有收到输入');
  ok(await ev(`!document.querySelector('.ac-add') && !!document.querySelector('[data-term="${agentTerm}"] .dq-compact') && ${q(contextChip + ' .ac-name')}.title.includes(${JSON.stringify(roots.api + '/cmd/server/main.go')})`), '紧凑输入区自动出现且无额外引用按钮，保留完整来源');
  await submitQuestion('检查选区');
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length > ${b0})()`, 'Agent 终端收到显式问题');
  await sleep(500);
  const sent = (await inputLog(agentTerm)).slice(b0);
  ok(sent === '\x1b[200~检查选区\n\n@cmd/server/main.go#9-11\x1b[201~\r', '显式发送只包含问题和 compact @path#行号，无 fenced code');
  ok(await inputLog(apiShell) === shellBeforeReference, '问题只进入绑定的 Agent');
  await until(`${q(contextChip)} === null`, '成功发送后消费待附加引用');
  await finishMockTurn();
  await chooseContext(K.tools);
  ok(await ev(`__loom.code.source()?.context === ${JSON.stringify(K.api)}`), '切左侧 tools 不改变 api 编辑器');
  await ev(`__loom.code.selectRoot(${JSON.stringify(K.tools)},${JSON.stringify(roots.tools)})`);
  await until(vsLoaded(K.tools), 'tools 的 VS Code 加载完成', 20000);
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.windows.some((w) => w.context === ${JSON.stringify(K.tools)} && w.online !== false); })()`, 'tools 的 VS Code 窗口上线', 20000);
  b0 = (await inputLog(agentTerm)).length;
  const toolsBeforeReference = await inputLog(toolsShell);
  await injectWindow(wsId, K.tools, { type: 'send', context: K.tools, path: roots.tools + '/deploy.sh', hasSelection: true, startLine: 2, endLine: 2, text: 'echo deploy', language: 'shellscript' });
  await until(`document.body.innerText.includes('请先选择一个可见的 Agent 窗格')`, '只有 shell 时明确提示先选 Agent');
  ok(await ev(`${q(contextChip)} === null`) && (await inputLog(agentTerm)).length === b0 && await inputLog(toolsShell) === toolsBeforeReference, '新引用不绑定隐藏 Agent，也不写入 shell');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  await injectWindow(wsId, K.tools, { type: 'send', context: K.tools, path: roots.tools + '/deploy.sh', hasSelection: true, startLine: 2, endLine: 2, text: 'echo deploy', language: 'shellscript' });
  await until(`${q(contextChip + ' .ac-name')}?.textContent === ${JSON.stringify('@'+roots.tools+'/deploy.sh#2')}`, 'tools 选区自动关联可见 api Agent');
  await submitQuestion('跨目录选区');
  // E-04: a reference from outside the Agent's directories asks once first.
  await until(`${q(`[data-term="${agentTerm}"] .dq-notice`)}?.textContent.includes('再按一次发送')`, '跨目录引用第一次发送只提示');
  ok((await inputLog(agentTerm)).length === b0, '提示时没有发出');
  await ev(`${q(`[data-term="${agentTerm}"] .dq-input`)}.focus()`);
  await key('Enter');
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length > ${b0})()`, 'api Agent 收到 tools 选区引用');
  await sleep(500);
  ok((await inputLog(agentTerm)).slice(b0) === '\x1b[200~跨目录选区\n\n@' + roots.tools + '/deploy.sh#2\x1b[201~\r', '跨根目录使用精确绝对路径与单行#N');
  await finishMockTurn();
  b0 = (await inputLog(agentTerm)).length;
  await injectWindow(wsId, K.tools, { type: 'send', context: K.tools, path: roots.tools + '/deploy.sh' });
  await until(`${q(contextChip + ' .ac-name')}?.textContent === ${JSON.stringify('@'+roots.tools+'/deploy.sh')}`, '整个文件引用无行号后缀');
  await submitQuestion('整个文件');
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length > ${b0})()`, '整个文件引用写入同一 Agent');
  await sleep(500);
  ok((await inputLog(agentTerm)).slice(b0) === '\x1b[200~整个文件\n\n@' + roots.tools + '/deploy.sh\x1b[201~\r' && await inputLog(toolsShell) === toolsBeforeReference, '整个文件 compact 路径进入绑定 Agent，tools shell 输入保持原值');
  await finishMockTurn();

  console.log('8. 复制即引用：粘贴判定');
  await chooseContext(K.api);
  await ev(`__loom.code.selectRoot(${JSON.stringify(K.api)},${JSON.stringify(roots.api)})`);
  const sel = { type: 'selection', context: K.api, path: roots.api + '/internal/billing/invoice.go', startLine: 10, endLine: 12, text: 'func Total(items []Invoice) int64 {\n\tvar sum int64\n', language: 'go' };
  await injectWindow(wsId, K.api, sel);
  await sleep(200);
  const paste = (id, text) => ev(`(() => { const ta = document.querySelector('.pane[data-term="${id}"] textarea'); ta.focus(); const dt = new DataTransfer(); dt.setData('text/plain', ${JSON.stringify(text)}); ta.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  await sleep(150);
  b0 = (await inputLog(agentTerm)).length;
  await paste(agentTerm, '\n  func Total(items []Invoice) int64 {\r\n\tvar sum int64  \n');
  await sleep(300);
  ok((await inputLog(agentTerm)).slice(b0) === '\x1b[200~internal/billing/invoice.go:10-12\n```go\nfunc Total(items []Invoice) int64 {\n\tvar sum int64\n```\n\x1b[201~', '剪贴板与最近选区一致（忽略首尾空白、CRLF）→ 粘贴成引用');
  b0 = (await inputLog(agentTerm)).length;
  await paste(agentTerm, 'something else');
  await sleep(300);
  ok((await inputLog(agentTerm)).slice(b0) === '\x1b[200~something else\x1b[201~', '不一致 → 原样粘贴（xterm 按 2004 自己包裹）');
  b0 = (await inputLog(apiShell)).length;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(apiShell)})`);
  await sleep(150);
  await paste(apiShell, 'func Total(items []Invoice) int64 {\n\tvar sum int64');
  // FT59-01: this shell has no 2004, so a two-line paste asks first; 逐行执行
  // then pastes it as xterm would.
  await until(byText('.dialog h2', '粘贴 2 行到终端'), '普通 shell 多行粘贴先确认');
  await click(byText('.dialog footer .btn', '逐行执行'));
  await sleep(300);
  ok((await inputLog(apiShell)).slice(b0) === 'func Total(items []Invoice) int64 {\r\tvar sum int64', '粘贴到普通 shell 终端时（确认后）原样粘贴');
  await key('c', { ctrl: true });

  console.log('9. 终端路径链接 Ctrl+点击 → VS Code open（窗口不在线时等 windows 后重发）');
  await type('echo see cmd/server/main.go:14 for details');
  await key('Enter');
  await until(`${termText(apiShell)}.split('\\n').some((l) => l.startsWith('see cmd/server'))`, '终端输出路径');
  // the shell is in internal/billing now; use a path relative to it
  await type('cd ../..');
  await key('Enter');
  await sleep(300);
  await type('echo see cmd/server/main.go:14 for details');
  await key('Enter');
  await sleep(300);
  await ev(`__loom.term.paneOf(${JSON.stringify(apiShell)}).refreshCwd()`);
  await setWindowOnline(wsId, K.api, false); // simulate the extension being away
  const nLog = (await bridgeLog(wsId)).log.length;
  const pos = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(apiShell)}); const b = p.term.buffer.active; let y = -1; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).startsWith('see cmd/server')) y = i; const screen = p.el.querySelector('.xterm-screen').getBoundingClientRect(); const cw = screen.width / p.term.cols, ch = screen.height / p.term.rows; const row = y - b.viewportY; return { x: screen.left + 8 * cw + cw / 2, y: screen.top + row * ch + ch / 2 }; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: pos.x, y: pos.y });
  await sleep(700);
  // Quick Open/file tabs made the primary modified click open an Argo tab.
  // This test owns the VS Code queue, so choose its explicit file-menu action.
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: pos.x, y: pos.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: pos.x, y: pos.y, button: 'left', clickCount: 1 });
  const openInEditor = `[...document.querySelectorAll('.menu [role=menuitem]')].find(b => b.textContent.startsWith('在 VS Code 中打开'))`;
  await until(openInEditor, '路径菜单明确选择 VS Code');
  await click(openInEditor);
  await sleep(800);
  let log = (await bridgeLog(wsId)).log.slice(nLog);
  ok(log.length === 0 || (log.length === 1 && !log[0].delivered), '窗口不在线：消息先排队（或收到 error）');
  await setWindowOnline(wsId, K.api, true);
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.log.slice(${nLog}).some((m) => m.delivered); })()`, '窗口上线后重发');
  log = (await bridgeLog(wsId)).log.slice(nLog).filter((m) => m.delivered);
  ok(log.length === 1 && log[0].type === 'open' && log[0].context === K.api && log[0].path === roots.api + '/cmd/server/main.go' && log[0].line === 14, `路径菜单的 VS Code → {type:"open", context, path, line:14} 送达`);

  console.log('10. Agent 会话标签：等你回答、选项、改动 → diff、跟随、Esc');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  const postsBeforeWait = await ev('window.__posts.length');
  await sleep(150);
  await key('c', { ctrl: true });
  await type('把账单金额改成分');
  await key('Enter');
  await until(`!!document.querySelector('.ws-row[data-ws="${wsId}"] .needs-you')`, 'Workspace 行出现「等你回答」徽标', 15000);
  ok(await ev(`document.querySelector('.project-row').getAttribute('aria-label').includes('1 等你回答')`), 'Project 汇总等你回答的会话');
  ok(await ev(`!!document.querySelector('#center .tab .st.waiting')`), '终端标签上是橙色问号');
  ok(await ev(`!window.__posts.slice(${postsBeforeWait}).some((m) => m.type === 'notify') && window.__posts.some((m) => m.type === 'badge' && m.count === 1 && m.waiting === 1 && m.error === 0)`), '原生桥 badge(1)；正看着这个 Agent 终端，当前提问不弹通知（v1.10）');
  await shot('needs-you');
  const run = (await apiGet(`/api/terminals/${agentTerm}`)).agent.run;
  await until(`window.__posts.some((m) => m.type === 'visibleAgents' && (m.runs || []).includes(${JSON.stringify(run)}))`, '页面通过 bridge 上报当前可见的 Agent', 4000);
  const team = `.agent-session-pane[data-run="${run}"][data-view="team"]`;
  await ev(`__loom.sidebar.openActivities(__loom.app.ws)`, { await: false });
  await until(q(`.activity-entry[data-run="${run}"] .directory-option`), '活动会话入口');
  await click(q(`.activity-entry[data-run="${run}"] .directory-option`));
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentTerm)}`, '活动会话入口聚焦 Agent 终端');
  ok(await ev(`!document.querySelector('${team}')`), '聚焦会话不自动打开信息视图');
  await click(`document.querySelector('#center .tab[data-tab="tab-${agentTerm}"] .st-btn')`);
  await until(`!!document.querySelector('${team} .ask')`, '主动详情按钮打开会话标签，显示等你回答');
  ok(await ev(`[...document.querySelectorAll('${team} .ask .ask-opt-label')].map((b) => b.textContent).join(',') === '是,否' && document.querySelector('${team} .ask .btn:last-child').textContent === '去终端回答'`), '问题带选项按钮');
  // FT76-02: the note under an option is on its button, the options stack.
  ok(await ev(`(() => { const notes = [...document.querySelectorAll('${team} .ask .ask-opt')].map((b) => b.querySelector('.ask-opt-note')?.textContent || ''); const box = document.querySelector('${team} .ask .opts'); return notes.join('|') === '把这次改动同步到 web 和 tools|' && getComputedStyle(box).flexDirection === 'column'; })()`), '选项下方显示说明，竖排');
  // FT76-04: a request with several questions names the one shown.
  await apiPost(`/__mock/agents/${run}/ask`, { index: 1, count: 3 });
  await until(`document.querySelector('${team} .ask .ask-step')?.textContent === '第 2/3 题'`, '多题时显示「第 2/3 题」');
  await apiPost(`/__mock/agents/${run}/ask`, { index: null, count: null });
  await until(`!document.querySelector('${team} .ask .ask-step')`, '单题不显示题号');
  await shot('agent-session');
  // The old 会话记录 history pane was removed in 193708d (its saved leaves are
  // dropped on restore). The same change list now lives in the team pane's
  // member detail: open the main Agent's row, then its change row.
  const memberRow = `${team} .agent-list .list-row[role=listitem]`;
  await until(`!!document.querySelector('${memberRow}')`, '团队成员行');
  await click(`document.querySelector('${memberRow}')`);
  await until(`document.querySelectorAll('${team} .list-row[role=button]').length >= 1`, '会话信息里有改动列表');
  const nLog2 = (await bridgeLog(wsId)).log.length;
  await click(`document.querySelector('${team} .list-row[role=button]')`);
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.log.slice(${nLog2}).some((m) => m.type === 'diff' && m.delivered); })()`, '改动点开 → bridge diff');
  // FT84-01: a report outside the checkout and a new file open as themselves
  // (Markdown as preview) under 检出外 / in the list; 「对比 HEAD」 only where HEAD has the file.
  const cwdOfRun = (await apiGet(`/api/agents/${run}`)).cwd;
  // The report lies in the workspace container (a root, in no repository), like LD's /tmp/argo-feedback root.
  const report = `${roots.container}/memory/${run}-report.md`, fresh = `${cwdOfRun}/brand-new.go`;
  fs.mkdirSync(path.dirname(report), { recursive: true });
  fs.writeFileSync(report, '# E2E report receipt\n\nOutside checkout report content.\n');
  const contentPath = '/api/files/content?' + new URLSearchParams({ ws: wsId, path: report });
  const reportSnapshot = await apiGet(contentPath);
  ok(reportSnapshot.text === fs.readFileSync(report, 'utf8') && /^[a-f0-9]{64}$/.test(reportSnapshot.revision), 'Markdown mock snapshot carries real bytes and a content revision');
  const saveReport = body => fetch(BASE + contentPath, { method: 'PUT', headers: AUTH, body: JSON.stringify(body) });
  ok((await saveReport(reportSnapshot)).status === 200, 'Markdown mock accepts a save at the observed revision');
  ok((await saveReport({ text: 'stale overwrite', revision: '0'.repeat(64) })).status === 409 && fs.readFileSync(report, 'utf8') === reportSnapshot.text, 'Markdown mock rejects a stale save and preserves the original bytes');
  const amended = 'b'.repeat(40);
  await apiPost(`/__mock/agents/${run}/files`, { changes: [{ path: report, kind: 'add' }, { path: fresh, kind: 'add' }],
    commits: [{ sha: amended, subject: '修复：金额改成分', at: new Date().toISOString(), action: 'amend', replaced: 'a'.repeat(40), others: [{ run: 'run-x', title: '别的 Agent' }] }] });
  await until(`!!${byText(`${team} .ch-group`, '检出外')}`, '改动分出「检出外」一段');
  ok(await ev(`(() => { const rows = [...document.querySelectorAll('${team} .list-row[role=button][data-loom-path]')]; const at = (p) => rows.find((r) => r.dataset.loomPath === p);
    const out = document.querySelector('${team} .ch-group'); const r = at(${JSON.stringify(report)}), f = at(${JSON.stringify(fresh)});
    return r && f && r.dataset.open === 'markdown' && f.dataset.open === 'open' && !!(out.compareDocumentPosition(r) & Node.DOCUMENT_POSITION_FOLLOWING) && !(out.compareDocumentPosition(f) & Node.DOCUMENT_POSITION_FOLLOWING)
      && !r.closest('.ch-line') && !f.closest('.ch-line') && rows.filter((x) => x.closest('.ch-line')?.querySelector('.ch-diff')).every((x) => x.dataset.open === 'diff'); })()`),
    '报告在检出外、新文件在检出内，二者都直接打开且没有「对比 HEAD」；有按钮的都是 HEAD 里的文件');
  let nLog4 = (await bridgeLog(wsId)).log.length;
  await click(`[...document.querySelectorAll('${team} .list-row[role=button]')].find((r) => r.dataset.loomPath === ${JSON.stringify(report)})`);
  const reportPane = `[...document.querySelectorAll('.file-view-pane')].find((p) => p.dataset.file ===${JSON.stringify(report)})`;
  await until(`${reportPane}?.querySelector('.file-source-input')?.value.includes('Outside checkout report content.')`, '点检出外报告：Argo 文件标签加载真实 Markdown 源文');
  await ev(`[...${reportPane}.querySelectorAll('.file-actions button')].find(b=>b.textContent==='预览 Markdown').click()`);
  await until(`${reportPane}?.querySelector('.file-markdown')?.textContent.includes('Outside checkout report content.')`, '检出外报告显式预览仍显示真实 Markdown 正文');
  ok(!(await bridgeLog(wsId)).log.slice(nLog4).some(m=>m.type==='diff' && m.path===report), '报告没有发为 diff');
  await ev(`__loom.term.closePane(${JSON.stringify('file:'+wsId+'@'+report)}, {ask:false})`);
  await ev(`__loom.term.revealPane(document.querySelector('${team}').dataset.pane, {focus:true})`);
  // A checkout file's explicit diff still goes to its own editor.
  nLog4 = (await bridgeLog(wsId)).log.length;
  await click(`document.querySelector('${team} .ch-line .ch-diff')`);
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.log.slice(${nLog4}).some((m) => m.type === 'diff' && m.delivered && m.context === ${JSON.stringify(K.api)}); })()`, '「对比 HEAD」→ 检出里的 diff');
  await click(`document.querySelector('${team} .asp-back-row .btn')`);
  await until(`!!document.querySelector('${team} .switch')`, '回到团队视图');
  // FT87-01: the run's commits, amend and shared-time marks, a menu of 复制 / 审阅.
  await until(`!!${byText(`${team} .cm-row`, '修复：金额改成分')}`, '团队视图出现「提交」');
  ok(await ev(`(() => { const r = ${byText(`${team} .cm-row`, '修复：金额改成分')}; return r.textContent.includes('已修改提交') && r.textContent.includes('可能是 别的 Agent 的') && r.title.includes('替换了 aaaaaaaaa'); })()`), '提交行标「已修改提交」「可能是 别的 Agent 的」，悬停给被替换的旧号');
  await click(byText(`${team} .cm-row`, '修复：金额改成分'));
  await until(`[...document.querySelectorAll('.menu [role=menuitem]')].map((b) => b.textContent).join(',') === '复制完整提交号,审阅这个提交'`, '提交菜单只有「复制完整提交号」「审阅这个提交」');
  nLog4 = (await bridgeLog(wsId)).log.length;
  await click(byText('.menu [role=menuitem]', '审阅这个提交'));
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.log.slice(${nLog4}).some((m) => m.type === 'review' && m.mode === 'refs' && m.base === '${amended}^' && m.head === '${amended}'); })()`, '审阅这个提交 → refs 模式 base=<sha>^ head=<sha>');
  // Follow lives in the team view; turning it on opens the latest change as a preview.
  let nLog3 = (await bridgeLog(wsId)).log.length;
  await click(`document.querySelector('${team} .switch')`);
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.log.slice(${nLog3}).some((m) => m.type === 'open' && m.preview === true && m.delivered); })()`, '开启跟随 → open preview 当前改动');
  nLog3 = (await bridgeLog(wsId)).log.length;
  b0 = (await inputLog(agentTerm)).length;
  await click(byText(`${team} .ask .btn`, '否'));
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length > ${b0})()`, '回答写进 Agent 终端', 4000);
  // WF-09: the CLI's dialog picks an option by its number key; the label +
  // Enter would submit the highlighted first option instead.
  ok((await inputLog(agentTerm)).slice(b0) === '2', `点选项经 /reply 发选项序号（${JSON.stringify((await inputLog(agentTerm)).slice(b0))}）`);
  await until(`(async () => { const j = await (await fetch('/__mock/bridge/log?ws=${wsId}')).json(); return j.log.slice(${nLog3}).some((m) => m.type === 'open' && m.preview === true && m.path.endsWith('/main.go')); })()`, 'Agent 又改了 main.go → 跟随自动 open preview');
  ok(true, '跟随：Agent 新改动的文件自动以预览打开');
  ok(await ev(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentTerm)} && !!document.querySelector('${team}')`), '回答后焦点回到 Agent 终端，会话标签仍存在');
  await key('Escape'); // Esc in a terminal belongs to the program
  ok(await ev(`!!document.querySelector('${team}')`), '终端里按 Esc 不关会话标签（交给终端程序）');
  await ev(`__loom.agents.openAgentSession(${JSON.stringify(run)}, 'team')`);
  await until(`!!document.querySelector('${team}') && document.querySelector('${team}').offsetParent !== null`, '重新显示团队标签');
  await ev(`document.querySelector('${team} .agent-session-body').focus()`);
  await key('Escape');
  await until(`!document.querySelector('${team}')`, '会话标签里按 Esc 关闭该视图');
  await click(`document.querySelector('#center .tab .st-btn')`);
  await until(`!!document.querySelector('${team}')`, '点终端标签上的状态点打开会话标签');
  ok(true, '终端标签状态点 → 会话标签');
  await ev(`window.loom.command('agentsPanel')`);
  await until(`!document.querySelector('${team}')`, 'agentsPanel 命令关闭会话标签');

  console.log('10b. 总览：所有工作区的 Agent 卡片墙 → 点卡片回到上下文与终端');
  ok(await ev(`window.loom.command('overview') === true && !document.querySelector('#overview').hidden`), 'overview 命令打开总览');
  await until(`document.querySelectorAll('#overview .ov-card').length >= 1`, '总览显示 Agent 卡片');
  ok(await ev(`document.querySelector('#overview .ov-card').dataset.run.length > 0 && document.querySelector('#overview .ov-summary').textContent.includes('个 Agent')`), '卡片带 run，顶部有汇总');
  await ev(`__loom.switchContext(${JSON.stringify(K.tools)})`);
  await sleep(200);
  await click(`document.querySelector('#overview .ov-card')`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.api)}`, '点卡片切回 Agent 所在的上下文');
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentTerm)}`, '点卡片聚焦该 Agent 的终端');
  ok(await ev(`document.querySelector('#overview').hidden`), '跳转后总览关闭');
  // FT47-03: the shell's grouped error notice opens the overview on the
  // failed Agents (none here), with one click back to all of them.
  ok(await ev(`window.loom.attention({ hostID: ${JSON.stringify(FIXTURE_HOST)}, ws: '', run: '', terminal: '', view: 'errors' })`) === true, '「N 个 Agent 同时出错」通知打开总览');
  await until(`!document.querySelector('#overview').hidden && !!document.querySelector('#overview .ov-only')`, '总览只看出错');
  // The card click leaves the pointer resting on the wall: with morph's
  // hold:'hover' the dropped card stays as an inert shell (its grid cell gets
  // [inert]) until HOVER_IDLE passes and the release replay removes it. Wait
  // for that real render before asserting the full DOM — do not count shells.
  const noErrorWall = `document.querySelectorAll('#overview .ov-card').length === 0 && document.querySelector('#overview .ov-empty').textContent.includes('没有出错')`;
  await until(noErrorWall, '没有出错的 Agent 时空态渲染完成（hover 暂留卡片已释放）');
  ok(await ev(noErrorWall), '没有出错的 Agent 时说明并给出「显示全部」');
  await click(`document.querySelector('#overview .ov-only')`);
  await until(`document.querySelectorAll('#overview .ov-card').length >= 1 && !document.querySelector('#overview .ov-only')`, '点「显示全部」回到所有 Agent');
  await ev(`window.loom.command('overview')`);

  console.log('11. Cmd/Ctrl+K 上下文切换器，Ctrl+Cmd+] 循环');
  await ev(`document.activeElement.blur()`);
  await key('k', { ctrl: true });
  await until(q('.palette'), 'Ctrl+K 打开上下文切换器');
  await type('tools');
  await sleep(150);
  ok(await ev(`document.querySelector('.palette li[aria-selected=true]').textContent.includes('tools')`), '模糊搜索仓库名');
  await shot('switcher');
  await key('Enter');
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.tools)} && !document.querySelector('.palette') && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(toolsShell)}`, '回车切到 tools 并完成终端聚焦');
  await ev(`document.activeElement.blur()`);
  await key('k', { ctrl: true });
  await until(q('.palette'), '再次打开');
  await type('feat-bil');
  await sleep(150);
  ok(await ev(`document.querySelector('.palette li[aria-selected=true]').textContent.includes('feat-billing')`), '按任务名搜到任务');
  await key('Escape');
  await until(`!document.querySelector('.palette')`, 'Esc 关闭');
  ok(await ev(`window.loom.command('nextWorkspace') && __loom.app.ui.ctx === ${JSON.stringify(K.task)}`), 'Ctrl+Cmd+] (nextWorkspace) 切到下一个上下文');
  ok(await ev(`window.loom.command('prevWorkspace') && __loom.app.ui.ctx === ${JSON.stringify(K.tools)}`), 'Ctrl+Cmd+[ (prevWorkspace) 切回');
  ok(await ev(`window.loom.command('noSuchCommand') === false`), '没处理的命令返回 false（交给 Mac 原生菜单）');
  // U23: Quick Open is a workspace file picker, available outside VS Code.
  await ev(`window.loom.command('quickOpen')`);
  await until(`!!document.querySelector('input[aria-label="快速打开文件"]')`, '快速打开文件在编辑器外可用');
  ok(true, '快捷打开显示工作区文件搜索框');
  await key('Escape');
  await until(`!document.querySelector('input[aria-label="快速打开文件"]')`, '关闭快捷打开');

  console.log('12. 键盘操作侧栏树');
  await ev(`document.querySelector('.ws-row[data-ws="${wsId}"]').focus()`);
  await key('ArrowUp');
  ok(await ev(`document.activeElement.classList.contains('project-row')`), '↑ 从工作区移到所属项目');
  await key('ArrowLeft');
  await until(`document.querySelector('.project-row').getAttribute('aria-expanded') === 'false' && !document.querySelector('.ws-row')`, '← 折叠项目');
  await key('ArrowRight');
  await until(`document.querySelector('.project-row').getAttribute('aria-expanded') === 'true' && !!document.querySelector('.ws-row')`, '→ 展开项目');
  await openDirectories();
  await ev(`${ctxRow(K.tools)}.focus()`);
  await key('ArrowUp');
  ok(await ev(`document.activeElement === ${ctxRow(K.web)}`), '目录选择器 ↑ 移到上一项');
  await key('Enter');
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.web)} && !document.querySelector('.dialog')`, '目录选择器回车切换上下文');

  console.log('12b. 右键菜单与手动添加文件夹');
  await openDirectories();
  await click(ctxRow(K.tools), { button: 'right' });
  await until(q('.menu'), '右键菜单');
  const items = await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].map((b) => b.textContent)`);
  ok(['新建终端', '新建 Agent', '在 VS Code 中打开', '复制路径'].every((x) => items.some((i) => i.startsWith(x))), '右键菜单：' + items.join(' / '));
  await shot('context-menu');
  const newRepo = path.join(roots.container, 'repos', 'newsvc', 'main');
  fs.mkdirSync(newRepo, { recursive: true });
  execFileSync('git', ['init', '-q', '-b', 'main'], { cwd: newRepo });
  ok(!items.some(i => i.includes('重新扫描')), '右键菜单没有重新扫描入口');
  await key('Escape');
  await key('Escape');
  ok(await ev(`!__loom.app.ws.roots.some(r => r.path === ${JSON.stringify(newRepo)})`), '磁盘上新增仓库不会自动导入');
  await addFolder(newRepo);
  await until(`__loom.app.ws.roots.some(r => r.path === ${JSON.stringify(newRepo)})`, '手动追加后新仓库出现');
  await openDirectories();
  ok(await ev(`!!${ctxRow('root:' + newRepo)}`), '新增仓库出现在按需目录入口');
  await click(ctxRow(K.web), { button: 'right' });
  await until(q('.menu'), '右键菜单');
  await click(byText('.menu [role=menuitem]', '新建终端'));
  if (await ev(`!!document.querySelector('.dialog')`)) await key('Escape');
  await until(`(async () => (await (await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.web)}))).json()).length === 1)()`, '右键「新建终端」在 svc-web 里新建终端');
  ok(await ev(`__loom.app.ui.ctx === ${JSON.stringify(K.web)}`), '并切到 svc-web');

  console.log('13. 工作区编辑器保留所有显式标签与原生身份');
  for (const [ctx, root] of [[K.api, roots.api], [K.tools, roots.tools], [K.web, roots.web]]) {
    await ev(`__loom.code.selectRoot(${JSON.stringify(ctx)},${JSON.stringify(root)})`);
    await until(vsLoaded(ctx), '显式编辑器目录加载', 60000);
  }
  const retainedFrames = await ev(`[...document.querySelectorAll('.code-frame iframe')].map(f=>f.src)`);
  const editorBeforeContextSwitch = await ev('JSON.stringify(__loom.app.ui.editorTabs)');
  for (const k of [K.api, K.tools, K.web]) { await ev(`__loom.switchContext(${JSON.stringify(k)})`); }
  ok(await ev('__loom.code.frameCount() >= 3') && JSON.stringify(await ev(`[...document.querySelectorAll('.code-frame iframe')].map(f=>f.src)`)) === JSON.stringify(retainedFrames) && await ev('JSON.stringify(__loom.app.ui.editorTabs)') === editorBeforeContextSwitch,
    '切左侧上下文保留至少三个编辑器 iframe、scope、标签和当前编辑器');
  ok(await ev(`window.loom.command('toggleCode') && document.getElementById('code').classList.contains('collapsed')`), 'toggleCode 收起右侧');
  ok(await ev(`window.loom.command('toggleCode') && !document.getElementById('code').classList.contains('collapsed')`), '再次 toggleCode 展开');

  console.log('14. 刷新后布局恢复');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await sleep(300);
  const layout = `JSON.stringify({ ctx: __loom.app.ui.ctx, editorTabs: __loom.app.ui.editorTabs, tabs: Object.fromEntries(Object.entries(__loom.app.ui.contexts).filter(([, c]) => c.tabs.length).map(([k, c]) => [k, c.tabs.map((t) => t.tree)])) })`;
  const before = await ev(layout);
  await page.send('Page.reload', {});
  await sleep(500);
  await until(`document.documentElement.dataset.ready === '1'`, '刷新后就绪');
  // 3 panes: the two terminals plus the live team view. The separate
  // 会话记录 history pane was removed in 193708d, so it is no longer restored.
  await until(`document.querySelectorAll('#center .ctx-space:not([hidden]) .pane').length === 3`, 'svc-api 的拆分、终端标签与 Agent 记录恢复');
  ok((await ev(layout)) === before, '刷新后上下文、终端拆分树与编辑器逻辑标签/顺序/激活项完全一致');
  await until(`${termText(apiShell)}.includes('see cmd/server')`, '终端画面回放');
  await shot('restored');

  console.log('16. 浏览器窗格（v1.8，假的原生桥）');
  await browserScenario({ page, ev, ok, until, click, key, type, sleep, apiPost, apiGet, shot, K, MODS, q, byText, ctxRow, termText, apiShell, agentTerm, files: [] });

  console.log('15a. ＋ 菜单「启动权限」：默认完全自主，可按次降档（FT8-03）');
  await chooseContext(K.task);
  await ev(`(() => { window.__agentPosts = []; if (window.__agentPostsHook) return; window.__agentPostsHook = true; const f = window.fetch; window.fetch = (u, o) => { if (String(u).endsWith('/api/agents') && o?.method === 'POST') window.__agentPosts.push(JSON.parse(o.body)); return f(u, o); }; })()`);
  const permRow = byText('.menu [role=menuitem]', '启动权限');
  const rowOf = (label) => byText('.menu [role^=menuitem]', label);
  await click(q('.tab-new'));
  await until(permRow, '＋ 菜单有「启动权限」一行');
  ok(await ev(`${permRow}.querySelector('.sub').textContent === '完全自主 · 不逐条确认' && !${byText('.menu [role=menuitemradio]', '只读')}`), '默认写明完全自主，低档收起');
  await click(permRow);
  await until(`${byText('.menu [role=menuitemradio]', '只读')} && document.activeElement === ${permRow}`, '点开后列出四档，焦点留在原行');
  ok(await ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].filter((b) => ['完全自主', '改文件 + 跑命令', '只改文件', '只读'].includes(b.querySelector('span:not(.check):not(.sub)')?.textContent)).length === 4`), '四档与团队角色同名');
  await shot('perm-levels');
  await click(byText('.menu [role=menuitemradio]', '只读'));
  await until(`${permRow}.querySelector('.sub').textContent === '只读 · 不能改文件' && !${byText('.menu [role=menuitemradio]', '只读')}`, '选「只读」后收起，行内显示当前档');
  ok(await ev(`${rowOf('dscc')}.getAttribute('aria-disabled') === 'true' && ${rowOf('dscc')}.querySelector('.sub').textContent === '不支持此权限档' && ${rowOf('dscc')}.title.includes('--dangerously-skip-permissions')`), '自带绕过参数的包装 CLI 在低档下置灰并说明原因');
  ok(await ev(`${rowOf('团队 Leader')}.getAttribute('aria-disabled') === 'true' && ${rowOf('Gemini CLI')}.getAttribute('aria-disabled') === 'true'`), '低档下 Leader 与其他引擎置灰');
  const taskAgents = `(async () => (await (await fetch('/api/terminals?ws=${wsId}&context=' + encodeURIComponent(${JSON.stringify(K.task)}))).json()).filter((t) => t.agent))()`;
  const before15a = (await ev(taskAgents)).length;
  await click(rowOf('Claude Code'));
  await until(`window.__agentPosts.length === 1 && window.__agentPosts[0].autonomy === 'readonly'`, '启动请求带 autonomy=readonly');
  const lowTerm = (await until(`(async () => { const a = await ${taskAgents}; return a.length === ${before15a + 1} && a; })()`, '任务里启动了只读 Agent')).at(-1).id;
  await sleep(300);
  ok(await ev(`!document.querySelector('[data-term="${lowTerm}"] .pane-note')`), '低档启动不显示完全自主说明');
  await click(q('.tab-new'));
  await until(`${permRow}?.querySelector('.sub').textContent === '完全自主 · 不逐条确认'`, '再次打开 ＋ 菜单回到完全自主（只对一次启动生效）');
  await click(rowOf('Codex'));
  await until(`window.__agentPosts.length === 2 && !('autonomy' in window.__agentPosts[1])`, '完全自主启动不带 autonomy');
  const fullTerm = (await until(`(async () => { const a = await ${taskAgents}; return a.length === ${before15a + 2} && a; })()`, '任务里又启动了 Codex')).at(-1).id;
  await sleep(300);
  ok(await ev(`!document.querySelector('[data-term="${fullTerm}"] .pane-note')`), '说明已看过，第二个完全自主 Agent 不再显示');

  console.log('15. 无障碍与输出洪泛');
  const unnamed = await ev(`[...document.querySelectorAll('button')].filter((b) => !(b.getAttribute('aria-label') || b.textContent.trim() || b.title)).map((b) => b.outerHTML.slice(0, 80))`);
  ok(unnamed.length === 0, '所有按钮都有可读名称' + (unnamed.length ? '：' + unnamed.join(' ') : ''));
  ok(await ev(`document.querySelector('.sb-tree').getAttribute('role') === 'tree' && [...document.querySelectorAll('.t-row')].every((r) => r.getAttribute('role') === 'treeitem' && r.hasAttribute('aria-level'))`), '侧栏是 ARIA tree');
  await ev(`__loom.switchContext(${JSON.stringify(K.tools)})`);
  // a booting workbench focuses itself once; Loom hands focus back, but keys typed in that
  // instant land in VS Code (known limit), so let it boot before typing
  await ev(`__loom.term.focusTerminal(${JSON.stringify(toolsShell)})`);
  await sleep(200);
  await key('c', { ctrl: true }); // drop the references still sitting on the prompt line
  await sleep(200);
  await ev(`window.__longtasks.length = 0`);
  await type('flood 16');
  await key('Enter');
  const t0 = Date.now();
  let maxRtt = 0;
  while (Date.now() - t0 < 30000) {
    const s = Date.now();
    const done = await ev(`${termText(toolsShell)}.includes('flood done')`);
    maxRtt = Math.max(maxRtt, Date.now() - s);
    if (done) break;
    await sleep(100);
  }
  numbers.floodMs = Date.now() - t0;
  numbers.floodLongestTask = await ev(`Math.max(0, ...window.__longtasks.filter((t) => t.n === 'self').map((t) => t.d))`); // Loom's own page
  numbers.floodLongestTaskVsCode = await ev(`Math.max(0, ...window.__longtasks.filter((t) => t.n !== 'self').map((t) => t.d))`); // same-origin VS Code iframes
  numbers.floodMaxEvalRtt = maxRtt;
  ok(await ev(`${termText(toolsShell)}.includes('flood done')`), `16 MiB 输出洪泛处理完（${numbers.floodMs} ms，最长任务 ${numbers.floodLongestTask.toFixed(0)} ms，页面响应最慢 ${maxRtt} ms）`);
  const m = Object.fromEntries((await page.send('Performance.getMetrics')).metrics.map((x) => [x.name, x.value]));
  numbers.jsHeapMB = +(m.JSHeapUsedSize / 1048576).toFixed(1);
  // v1.7 idle: no polling. Busy time of the renderer (Loom page + same-process VS Code iframes) over 10 s.
  await ev(`document.activeElement?.blur()`);
  await sleep(2000);
  const m0 = Object.fromEntries((await page.send('Performance.getMetrics')).metrics.map((x) => [x.name, x.value]));
  await sleep(10000);
  const m1 = Object.fromEntries((await page.send('Performance.getMetrics')).metrics.map((x) => [x.name, x.value]));
  numbers.idleCpuPct = +(((m1.TaskDuration - m0.TaskDuration) / (m1.Timestamp - m0.Timestamp)) * 100).toFixed(2);
  ok(true, `空闲 10 秒渲染进程忙碌 ${numbers.idleCpuPct}%（含同进程的 VS Code iframe）`);
  numbers.webgl = await ev(`__loom.term.allPanes().filter((p) => p.webgl).length + '/' + __loom.term.allPanes().length`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { console.error('focus log:', (await ev('window.__focusLog.slice(-12).join(" | ")'))); console.error('active:', await ev('document.activeElement?.tagName + "." + document.activeElement?.className')); } catch { /* ignore */ }
  try { console.error('windows:', JSON.stringify((await bridgeLog(wsId)).windows)); console.error('frames:', await ev(`[...document.querySelectorAll('.code-frame')].map((f) => f.dataset.ctx + '|' + f.dataset.root + '|hidden=' + f.hidden)`)); } catch { /* ignore */ }
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  // Chrome logs every non-2xx fetch as a console error; 404s from /api/stat
  // are expected while the terminal link provider checks path candidates.
  const realErrors = errors.filter((e) => !(/status of 404/.test(e) && /\/api\/stat\?/.test(e)));
  if (frameErrors.length) console.log(`  · VS Code iframe 内部的报错 ${frameErrors.length} 条（不计入失败）：\n    ` + [...new Set(frameErrors.map((e) => e.slice(0, 200)))].slice(0, 15).join('\n    '));
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  console.log('  · 数字：' + JSON.stringify(numbers));
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E 失败' : `E2E 通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
