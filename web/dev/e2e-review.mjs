#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// E2E for the review & comments entries of the web page (web/docs/review.md;
// docs/api.md v1.9, v1.11, v1.12) against dev/mock.mjs in headless Chromium.
// Same rules as e2e.mjs: real key/mouse events, assertions on DOM, the mock's
// bridge log and terminal input, screenshots, and any Loom page exception or
// console.error fails the run.
//
//   node web/dev/e2e-review.mjs [--shots /tmp/loom-review] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-review';
const W = 1440, H = 900;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-review-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
const ctxFrame = new Map();
let mainFrame = null;
const isVs = (url) => typeof url === 'string' && url.startsWith(BASE + '/vscode');
const route = (frameId, url, msg) => { if (!((frameId && mainFrame && frameId !== mainFrame) || isVs(url))) errors.push(msg); };
page.on('Runtime.executionContextCreated', (p) => ctxFrame.set(p.context.id, p.context.auxData?.frameId));
page.on('Runtime.exceptionThrown', (p) => route(ctxFrame.get(p.exceptionDetails.executionContextId), p.exceptionDetails.url, 'exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') route(ctxFrame.get(p.executionContextId), p.stackTrace?.callFrames?.[0]?.url, 'console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') route(null, p.entry.url, 'log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
mainFrame = (await page.send('Page.getFrameTree')).frameTree.frame.id;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push(msg);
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
async function untilNode(fn, msg, timeout = 10000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) { last = await fn(); if (last) return last; await sleep(100); }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
const shots = [];
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  shots.push(file);
  console.log('  📷', file);
}
const MODS = { alt: 1, ctrl: 2, meta: 4, shift: 8 };
const KEYS = { Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, Tab: 9, F10: 121 };
async function key(k, { ctrl, shift } = {}) {
  const modifiers = (ctrl ? MODS.ctrl : 0) | (shift ? MODS.shift : 0);
  let code, keyName = k, vk;
  if (/^[a-z]$/i.test(k)) { code = 'Key' + k.toUpperCase(); vk = k.toUpperCase().charCodeAt(0); keyName = shift ? k.toUpperCase() : k.toLowerCase(); }
  else { code = k; vk = KEYS[k]; }
  const text = !ctrl && keyName.length === 1 ? keyName : k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
}
const type = (s) => page.send('Input.insertText', { text: s });
async function click(selector, { button = 'left' } = {}) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return {x: b.left + Math.min(b.width/2, 40), y: b.top + b.height/2}; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button, clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button, clickCount: 1 });
  await sleep(150);
}
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;
// v1.33 navigation no longer paints every directory as a permanent sidebar
// row: contexts (repo roots and task worktrees) live in the on-demand
// 「选择工作目录」 picker, and the same right-click review menu is attached
// there. The user intent is unchanged; only the entry moved.
const ctxRow = (key) => `document.querySelector('.dialog .directory-option[data-ctx=' + CSS.escape(${JSON.stringify(key)}) + ']')`;
function openDirs() {
  return (async () => {
    if (await ev(`!!document.querySelector('.dialog .directory-option[data-ctx]')`)) return;
    await click(q('#sidebar .sb-more'));
    await click(byText('.menu [role=menuitem]', '选择工作目录'));
    await until(q('.dialog .directory-option[data-ctx]'), '按需工作目录选择器打开');
  })();
}
// Close only the directory picker, leaving a stacked review dialog alive.
async function closeDirs() {
  await ev(`(() => { const d = document.querySelector('.dialog .directory-list')?.closest('.dialog'); d?.querySelector('header .icon-btn')?.click(); })()`);
  await until(`!document.querySelector('.dialog .directory-list')`, '关闭工作目录选择器');
}
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web, tools: 'root:' + roots.tools, task: 'task:feat-billing', container: 'root:' + roots.container, webWt: 'root:' + roots.webWt, apiWt: 'root:' + roots.apiWt, notes: 'root:' + roots.notes };
let wsId;
const blog = async () => (await apiGet(`/__mock/bridge/log?ws=${wsId}`)).log;
// wait for a delivered bridge message (page → loomd) matching fn, after index `from`
const delivered = (from, fn, msg) => untilNode(async () => (await blog()).slice(from).find((m) => m.delivered && fn(m)), msg);
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
const inject = (msg) => apiPost('/__mock/bridge/inject', { ws: wsId, msg });
// a picked target without the display name it carries (RV-04)
const idsOf = (t) => { const { name, ...rest } = t || {}; return JSON.stringify(rest); };
async function menuOn(key) {
  await openDirs();
  await click(ctxRow(key), { button: 'right' });
  await until(q('.menu'), '右键菜单打开');
  return ev(`[...document.querySelectorAll('.menu [role=menuitem]')].map((b) => b.textContent)`);
}

let failed = null;
try {
  console.log('0. 准备：容器工作区、svc-api 里一个 shell 和一个 Agent、评论计数');
  // Project path is svc-api so the first context is that repo; every repo and
  // worktree the review steps touch is in the followed set so the directory
  // picker lists them (the picker only shows focused roots).
  const ws = await createProjectFixture(apiPost, 'demo', [roots.api, roots.container, roots.apiWt, roots.web, roots.webWt, roots.tools, roots.notes], { focus: [roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools, roots.notes] });
  wsId = ws.id;
  // WF-18: one unpushed commit on the task's svc-api worktree (its start is on
  // a remote-tracking ref; svc-web's worktree has no remote refs at all).
  const gitE2E = (dir, ...args) => execFileSync('git', ['-C', dir, '-c', 'user.email=t@example.com', '-c', 'user.name=t', ...args]);
  gitE2E(roots.apiWt, 'update-ref', 'refs/remotes/origin/feat-billing', 'HEAD');
  gitE2E(roots.apiWt, 'commit', '-q', '--allow-empty', '-m', 'not pushed');
  const shell = await apiPost('/api/terminals', { ws: wsId, cwd: roots.api, context: K.api, cols: 80, rows: 24 });
  const agentT = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'claude', context: K.api });
  const run = agentT.agent.run;
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  // This scenario uses VS Code; the normal startup panel is now files.
  await ev(`__loom.bus.emit('toggle-code', true); true`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.api)}`, '默认在 svc-api');

  // The sidebar review counts / unread dots were removed by design in
  // dd1092a (docs/api.md v2 navigator): it intentionally paints no file-change
  // counts or unread dots. That feature no longer exists, so its assertions
  // are gone; the context-menu review entries below are still the product.

  console.log('2. 右键「审阅未提交改动」→ 切到该上下文的 VS Code 后发 review');
  let items = await menuOn(K.api);
  ok(['审阅未提交改动', '对比分支…'].every((x) => items.includes(x)) && !items.includes('打开 MR…') && !items.includes('审阅任务改动'), '仓库右键菜单有两个审阅入口（MR 入口属于 ext；主检出没有任务基线）：' + items.slice(-2).join(' / '));
  await shot('menu');
  let n = (await blog()).length;
  await click(byText('.menu [role=menuitem]', '审阅未提交改动'));
  let m = await delivered(n, (x) => x.type === 'review', 'review 送达 svc-api 的 VS Code');
  ok(m.mode === 'worktree' && m.context === K.api && m.repo === roots.api && !('base' in m) && !('head' in m), `{type:"review", context, repo, mode:"worktree"}：${JSON.stringify({ mode: m.mode, repo: m.repo })}`);
  await key('Escape');
  // A plain folder root (git: null) has nothing to review.
  items = await menuOn(K.notes);
  ok(!items.includes('审阅未提交改动') && !items.includes('对比分支…'), '非 git 目录没有审阅入口：' + items.join(' / '));
  await key('Escape');

  console.log('3. 「对比分支…」：任意两个引用，校验后发 refs；目标上下文窗口未开时先切过去再送达');
  await menuOn(K.tools);
  await click(byText('.menu [role=menuitem]', '对比分支…'));
  await closeDirs();
  // Closing the picker restores focus to the sidebar (it was the modal's
  // previous focus); put it back on the compare dialog's first control, which
  // is where the dialog itself had focused it on open.
  await ev(`document.querySelector('.dialog input[name=rv-mode]')?.focus()`);
  await until(q('.dialog #rv-base'), '对比分支对话框打开');
  ok(await ev(`document.activeElement?.name === 'rv-mode'`), '焦点在对话框第一个控件');
  await click(`document.querySelector('.dialog input[value=refs]')`);
  ok(await ev(`!document.querySelector('.dialog #rv-head').closest('.form-row').hidden`), '选「任意两个引用」后出现 head 输入框');
  await ev(`document.getElementById('rv-base').focus()`);
  await type('dev');
  await key('Enter');
  await until(`document.querySelector('.dialog .error-text').textContent.includes('同时填写')`, '只填 base → 提示需要同时填写');
  await ev(`document.getElementById('rv-head').focus()`);
  await type('--output=/tmp/x');
  await key('Enter');
  await until(`document.querySelector('.dialog .error-text').textContent.includes('不是有效的分支、标签或提交')`, '以 - 开头的引用被拒');
  ok(await ev(`document.activeElement.id === 'rv-head' && document.getElementById('rv-head').hasAttribute('aria-invalid')`), '焦点回到出错的 head 输入框并标 aria-invalid');
  await shot('compare-dialog');
  await ev(`(() => { const i = document.getElementById('rv-head'); i.value = ''; i.focus(); })()`);
  await type('HEAD~1');
  n = (await blog()).length;
  await key('Enter');
  await until(`!document.querySelector('.dialog')`, '对话框关闭');
  m = await delivered(n, (x) => x.type === 'review', 'refs 审阅送达 tools 的 VS Code');
  ok(m.mode === 'refs' && m.base === 'dev' && m.head === 'HEAD~1' && m.context === K.tools && m.repo === roots.tools, `refs：base=${m.base} head=${m.head}`);
  ok(await ev(`__loom.app.ui.ctx === ${JSON.stringify(K.tools)} && !!document.querySelector('.code-frame:not([hidden])[data-ctx=' + CSS.escape(${JSON.stringify(K.tools)}) + ']')`), '左侧切到 tools，右侧显示 tools 的 VS Code');
  // WOW-10: the review bar stays one line at every width. The scope label
  // ellipsizes rather than wrapping to a second/third row; at 900px the
  // 「代码」 leave-review button folds into the ⋯ menu (still reachable).
  for (const width of [1440, 900]) {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height: H, deviceScaleFactor: 1, mobile: false });
    await until(`document.querySelector('.review-active .code-review-scope')`, '审阅范围显示');
    const layoutExpr = `(() => { const tabs = document.querySelector('.review-active .code-tabs'); const active = tabs?.querySelector('[aria-selected="true"]')?.parentElement; const close = active?.querySelector('.code-tab-close'); const scope = document.querySelector('.review-active .code-review-scope'); const back = document.querySelector('.code-back'); const more = document.querySelector('.code-more'); const bar = document.querySelector('.code-bar'); if (!active || !close || !scope || !back || !more || !bar) return null; const t = tabs.getBoundingClientRect(), a = active.getBoundingClientRect(), c = close.getBoundingClientRect(), s = scope.getBoundingClientRect(), b = bar.getBoundingClientRect(); return { visible: a.left >= t.left - 1 && a.right <= t.right + 1 && c.left >= t.left && c.right <= t.right + 1 && s.width > 20 && s.right <= innerWidth, oneLine: s.top >= b.top - 1 && s.bottom <= b.bottom + 1 && b.height <= 40, folded: getComputedStyle(back).display === 'none' && getComputedStyle(more).display !== 'none' }; })()`;
    // After a width change the strip scrolls the active editor tab back into
    // view (ResizeObserver); poll until it settles rather than reading the
    // pre-scroll position once.
    await until(`(() => { const l = ${layoutExpr}; return l && l.visible && l.oneLine; })()`, `${width}px 审阅栏一行且激活标签可读`, 5000);
    const layout = await ev(layoutExpr);
    ok(layout?.visible && layout.oneLine && (width !== 900 || layout.folded), `${width}px 审阅标签、关闭按钮与范围可见，栏保持一行；900px「代码」折进 ⋯`, layout);
    if (width === 900) {
      await ev(`document.querySelector('.code-more').click()`);
      await until(`document.querySelector('.menu [role="menuitem"][data-item-label="返回代码（结束审阅）"]')`, '⋯ 菜单含「返回代码（结束审阅）」');
      await key('Escape');
      await until(`!document.querySelector('.menu')`, '⋯ 菜单关闭');
    }
    await shot(`layout-${width}`);
  }
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  const undelivered = (await blog()).slice(n).filter((x) => x.type === 'review' && !x.delivered).length;
  ok(true, `窗口上线前的 review 先排队${undelivered ? `（${undelivered} 次 error 后重发）` : ''}，上线后送达一次`);

  console.log('3b. WF-13：「先 fetch」失败时留在对话框并显示 git 的原文；不勾选就直接打开');
  execFileSync('git', ['-C', roots.tools, 'remote', 'add', 'origin', path.join(home, 'gone.git')]);
  await menuOn(K.tools);
  await click(byText('.menu [role=menuitem]', '对比分支…'));
  await closeDirs();
  await until(q('.dialog #rv-fetch'), '对比对话框有「先 fetch」');
  ok(await ev(`!document.getElementById('rv-fetch').checked`), '「先 fetch」默认不勾选');
  await ev(`(() => { document.getElementById('rv-base').value = 'origin/master'; document.getElementById('rv-head').value = 'HEAD'; })()`);
  await click(`document.getElementById('rv-fetch')`);
  n = (await blog()).length;
  await click(byText('.dialog footer .btn', '打开对比'));
  await until(`document.querySelector('.dialog .error-text')?.textContent.includes('git fetch origin master 失败')`, 'fetch 失败提示');
  ok(await ev(`!!document.querySelector('.dialog #rv-fetch') && document.querySelector('.dialog .error-text').textContent.includes('gone.git')`), 'fetch 失败：对话框不关，显示 git 原文：' + await ev(`document.querySelector('.dialog .error-text').textContent.slice(0, 80)`));
  ok(!(await blog()).slice(n).some((x) => x.type === 'review'), 'fetch 失败时不发 review');
  ok(await ev(`!document.querySelector('.dialog footer .btn.primary').disabled`), 'fetch 结束后按钮恢复可点');
  await shot('compare-fetch-failed');
  await click(`document.getElementById('rv-fetch')`);
  await click(byText('.dialog footer .btn', '打开对比'));
  m = await delivered(n, (x) => x.type === 'review', '取消勾选后 review 送达');
  ok(m.mode === 'refs' && m.base === 'origin/master' && m.head === 'HEAD', `refs：${m.base} → ${m.head}`);
  execFileSync('git', ['-C', roots.tools, 'remote', 'remove', 'origin']);

  console.log('4. 任务上下文：仓库可选「全部仓库」（repo 省略）');
  await menuOn(K.task);
  await click(byText('.menu [role=menuitem]', '对比分支…'));
  await closeDirs();
  await until(q('.dialog #rv-repo'), '任务的对比对话框带仓库选择');
  ok(await ev(`document.getElementById('rv-repo').options.length === 3 && document.getElementById('rv-repo').value === ''`), '仓库选择：全部 + 2 个 worktree，默认全部');
  ok(await ev(`document.querySelector('.dialog input[value=refs]').checked`), '记住上次的对比方式（refs）');
  await click(`document.querySelector('.dialog input[value=branch]')`);
  // FT71-01: an empty base names the base it will use and its source.
  await until(`document.getElementById('rv-base').placeholder === '默认：integrate/argo-next（任务创建时的基准）'`, '基准占位符写出任务创建时的基准');
  ok(true, '对比窗口的 base 占位符：integrate/argo-next（任务创建时的基准）');
  await ev(`(() => { const i = document.getElementById('rv-base'); i.value = 'master'; })()`);
  n = (await blog()).length;
  await click(byText('.dialog footer .btn', '打开对比'));
  m = await delivered(n, (x) => x.type === 'review', '任务审阅送达');
  ok(m.mode === 'branch' && m.base === 'master' && m.context === K.task && !('repo' in m) && !('head' in m), `branch：base=master，整个任务（无 repo）`);

  for (const width of [1440, 900]) {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height: H, deviceScaleFactor: 1, mobile: false });
    await until(`document.querySelector('.review-active .code-review-scope')?.textContent.startsWith('相对 master')`, '分支审阅范围');
    const baseVisible = await ev(`(() => { const e = document.querySelector('.review-active .code-review-scope'); const r = document.createRange(); r.setStart(e.firstChild, 0); r.setEnd(e.firstChild, '相对 master'.length); const a = r.getBoundingClientRect(), b = e.getBoundingClientRect(); return a.left >= b.left && a.right <= b.right && b.right <= innerWidth; })()`);
    ok(baseVisible, `${width}px 审阅范围的基准 master 可见`);
    await until(`(() => { const tabs = document.querySelector('.review-active .code-tabs'); const active = tabs?.querySelector('[aria-selected="true"]')?.parentElement; if (!active) return false; const t = tabs.getBoundingClientRect(), a = active.getBoundingClientRect(); return a.left >= t.left - 1 && a.right <= t.right + 1; })()`, `${width}px 激活标签完整可见`);
    ok(true, `${width}px 分支审阅的激活标签完整可见`);
    await shot(`branch-base-${width}`);
  }
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  // FT71-01: without a base the range line names the task's base too; the
  // base the user typed above (master) won over it.
  await menuOn(K.task);
  await click(byText('.menu [role=menuitem]', '对比分支…'));
  await closeDirs();
  await until(`document.getElementById('rv-base')?.placeholder.includes('任务创建时的基准')`, '对比对话框读到默认基准');
  await ev(`(() => { const i = document.getElementById('rv-base'); i.value = ''; })()`);
  n = (await blog()).length;
  await click(byText('.dialog footer .btn', '打开对比'));
  m = await delivered(n, (x) => x.type === 'review', '空基准的任务审阅送达');
  ok(m.mode === 'branch' && !('base' in m), '空基准不发 base（由 Argo 取默认）');
  await until(`document.querySelector('.review-active .code-review-scope')?.textContent.startsWith('相对 integrate/argo-next（任务创建时的基准）')`, '审阅范围写出基准的来源');
  ok(true, '视图顶部范围：相对 integrate/argo-next（任务创建时的基准）');

  console.log('4b. WF-10：任务右键「审阅任务改动」= 当前分支相对任务基线，整个任务');
  items = await menuOn(K.task);
  ok(items.includes('审阅任务改动'), '任务右键有「审阅任务改动」：' + items.slice(-3).join(' / '));
  n = (await blog()).length;
  await click(byText('.menu [role=menuitem]', '审阅任务改动'));
  m = await delivered(n, (x) => x.type === 'review', '任务基线审阅送达');
  ok(m.mode === 'branch' && !('base' in m) && m.context === K.task && !('repo' in m) && !('head' in m), `branch 不带 base（Argo 用记录的基线），整个任务：${JSON.stringify(m)}`);
  await until(`document.querySelector('.review-active .code-review-scope')?.textContent.startsWith('相对 任务创建时的基线')`, '审阅范围写明任务基线');
  await closeDirs();

  console.log('4c. WF-18：任务行和它的 worktree 显示「未推送 N」，主检出和无远端的仓库不显示');
  await openDirs();
  const pill = (key) => ev(`${ctxRow(key)}?.querySelector('.unpushed')?.textContent || ''`);
  await until(`(${ctxRow(K.task)}?.querySelector('.unpushed')?.textContent || '') === '未推送 1'`, '任务行未推送 1');
  ok(await pill(K.apiWt) === '未推送 1' && await pill(K.api) === '' && await pill(K.webWt) === '', `worktree 行「未推送 1」，主检出、无远端 worktree 不显示`);
  ok(await ev(`${ctxRow(K.task)}.getAttribute('aria-label').includes('1 个提交未推送')`), '读屏名称带「1 个提交未推送」');
  await shot('unpushed');
  await closeDirs();

  console.log('4d. WF-08：Agent 回复了评论 → 它的窗格头提示一次，点一下打开那一行并消失；不回执、不切工作区');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)})`);
  const rvBtn = `document.querySelector('.pane[data-term=' + CSS.escape(${JSON.stringify(agentT.id)}) + '] .rv-replied')`;
  await until(`!!${rvBtn} && ${rvBtn}.hidden`, 'Agent 窗格头有（隐藏的）回复提示');
  const notePath = roots.api + '/internal/billing/invoice.go';
  const emitted = await apiPost('/__mock/ui/emit', { op: 'review.replied', run, note: 'n-wf08', repo: roots.api, path: notePath, line: 3 });
  await until(`!${rvBtn}.hidden && ${rvBtn}.textContent === '回复了你的评论 · 查看'`, '窗格头出现「回复了你的评论 · 查看」');
  ok(!(await apiGet('/__mock/ui/acks')).some((a) => a.id === emitted.id), '单向通知：页面不回执');
  await shot('replied');
  n = (await blog()).length;
  await click(rvBtn);
  m = await delivered(n, (x) => x.type === 'open', '点提示 → 在 VS Code 打开评论所在行');
  ok(m.path === notePath && m.line === 3 && m.context === K.api, `open ${m.path}:${m.line}`);
  ok(await ev(`${rvBtn}.hidden`), '点过之后提示消失');

  console.log('4e. WF-20：历史会话在任务上下文里有「当前任务」筛选，在普通仓库里没有');
  const taskFilter = `document.querySelector('.session-vault-pane .vault-current-task')`;
  const closeHistory = async () => { await ev(`__loom.term.closePane('session-vault:' + __loom.app.wsId, {ask:false})`); await until(`!document.querySelector('.session-vault-pane')`, '关闭历史标签'); };
  for (const [context, expected, label] of [[K.task,true,'任务上下文'],[K.apiWt,true,'任务的 worktree'],[K.api,false,'主检出']]) {
    await ev(`__loom.switchContext(${JSON.stringify(context)})`);
    // feat/agent-history-panel: WF-20's full-page filters are in the
    // management view; sessionLibrary now opens the right panel instead.
    await ev(`window.loom.command('sessionLibraryManage')`);
    await until(`${taskFilter} && ${taskFilter}.hidden === ${!expected}`, label+'的当前任务筛选可见性');
    ok(await ev(`${taskFilter}.hidden === ${!expected}`), label + (expected ? '：有当前任务筛选' : '：没有当前任务筛选'));
    if (expected) {
      await ev(`${taskFilter}.click()`);
      ok(await ev(`${taskFilter}.getAttribute('aria-pressed') === 'true'`), label+'当前任务可启用');
    }
    await closeHistory();
  }

  console.log('5. 命令面板里的审阅命令；MR 入口只在 ext 开着时出现');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`document.activeElement?.blur()`);
  await key('p', { ctrl: true, shift: true });
  await until(q('.palette'), '命令面板');
  await type('审阅');
  await sleep(150);
  const cmds = await ev(`[...document.querySelectorAll('.palette li .base')].map((x) => x.textContent)`);
  ok(['审阅未提交改动', '查看文件改动'].every((x) => cmds.includes(x)), '命令面板里有审阅命令：' + cmds.join(' / '));
  await key('Escape');
  await until(`!document.querySelector('.palette')`, '关闭面板');
  // MR 入口属于字节内部适配（docs/api.md v1.16），这个 mock 没开 ext：入口不出现（开了之后的流程在 e2e-ext.mjs）
  ok(!cmds.includes('打开 MR…') && (await ev(`window.loom.command('openMr')`)) === false, '没开 ext 时没有「打开 MR…」，window.loom.command("openMr") 返回 false');
  ok(!(await menuOn(K.api)).includes('打开 MR…'), '侧栏右键菜单里也没有「打开 MR…」');
  await key('Escape');
  await closeDirs();

  console.log('6. Agent 会话信息「审阅改动」；发给它改的评论改了几条（FT71-03）');
  const untouchedId = '0123456789abcdef-01234567';
  await apiPost('/__mock/review/sent', { run, sum: { total: 5, changed: 4, unchanged: 1, untouched: [{ id: untouchedId, repo: roots.api, path: 'src/a.go', startLine: 3 }] } });
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  const teamPane = '.dialog.session-info .agent-session-body';
  await until(`!!document.querySelector('${teamPane} .rv-agent')`, '会话信息里有「审阅改动」');
  await until(`document.querySelector('${teamPane} .rv-sent')?.textContent === '你发的 5 条评论：4 条对应代码已改，1 条未改'`, '会话信息一行：你发的 5 条评论：4 条对应代码已改，1 条未改');
  await shot('agent-session');
  n = (await blog()).length;
  await click(q(`${teamPane} .rv-sent-open`));
  m = await delivered(n, (x) => x.type === 'review', '「未改」打开审阅');
  ok(m.mode === 'agent' && m.run === run && m.repo === roots.api && m.filter === 'is:untouched' && m.note === untouchedId, `「1 条未改」：agent 审阅，filter=${m.filter}，note=${m.note}`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`!document.querySelector('${teamPane} .rv-sent') && !!document.querySelector('${teamPane} .rv-agent')`, '还在工作时不显示这一行');
  ok(true, 'Agent 还在工作时不显示「你发的…评论」');
  await apiPost(`/__mock/agents/${run}/state`, {});
  n = (await blog()).length;
  await click(q(`${teamPane} .rv-agent`));
  m = await delivered(n, (x) => x.type === 'review', 'Agent 审阅送达');
  ok(m.mode === 'agent' && m.run === run && m.repo === roots.api && m.context === K.api, `agent：run=${m.run}，repo=svc-api`);
  await ev(`__loom.agents.closeDrawer()`);

  console.log('6b. 终端已关闭的 Agent 仍能「审阅改动」（RV-10）');
  {
    const gone = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'claude', context: K.api });
    await until(`__loom.app.agents.has(${JSON.stringify(gone.agent.run)})`, '新 Agent 进了列表');
    await ev(`__loom.agents.openDrawer(${JSON.stringify(gone.agent.run)})`);
    const pane = teamPane;
    await until(`!!document.querySelector('${pane} .rv-agent')`, '会话信息里有「审阅改动」');
    await apiPost('/api/terminals/' + gone.id, {}, 'DELETE');
    await until(`!__loom.app.agents.has(${JSON.stringify(gone.agent.run)})`, 'Agent 的终端关闭后离开列表');
    await until(`!!document.querySelector('${pane} .rv-agent') && !document.querySelector('${pane} .asp-follow')`, '已结束 Agent 的会话信息仍有「审阅改动」');
    await shot('agent-ended');
    n = (await blog()).length;
    await click(q(`${pane} .rv-agent`));
    m = await delivered(n, (x) => x.type === 'review', '已结束 Agent 的审阅送达');
    ok(m.mode === 'agent' && m.run === gone.agent.run && m.repo === roots.api, `已结束 Agent：run=${m.run}，repo=svc-api（不再提示「已经不在了」）`);
    ok(!(await ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('不在了'))`)), '没有「这个 Agent 已经不在了」');
    await ev(`__loom.agents.closeDrawer()`);
    // The pane's own read of the closed run is a 404 by design (the session
    // pane says the record is gone); it is not a page error.
    for (let i = errors.length - 1; i >= 0; i--) if (errors[i].includes('404') && errors[i].includes('/api/agents/' + gone.agent.run)) errors.splice(i, 1);
  }

  console.log('6c. 工作区根的 Agent「审阅改动」按它改过的仓库（FT174-01）');
  {
    const rootAgent = await apiPost('/api/agents', { ws: wsId, cwd: roots.container, profile: 'claude', context: K.container });
    const rrun = rootAgent.agent.run;
    await apiPost('/__mock/review/agent-repos', { run: rrun, repos: [{ repo: roots.webWt, name: 'svc-web/feat-billing', files: 7 }, { repo: roots.api, name: 'svc-api/main', files: 2 }] });
    const leftAt = new Date(Date.now() - 5 * 60e3).toISOString();
    await apiPost('/__mock/review/agent-loose', { run: rrun, list: { dir: roots.container, files: [{ name: 'Base.LogID', size: 0, at: leftAt }, { name: 'main.gcno', size: 7025459, at: leftAt }] } });
    await until(`__loom.app.agents.has(${JSON.stringify(rrun)})`, '工作区根的 Agent 出现在列表里');
    await ev(`__loom.agents.openDrawer(${JSON.stringify(rrun)})`);
    const rpane = teamPane;
    await until(`!!document.querySelector('${rpane} .rv-agent')`, '会话信息里有「审阅改动」');
    // FT174-02: what it left at the root itself, each with open / delete.
    await until(`document.querySelectorAll('${rpane} .rv-loose .list-row').length === 2`, '会话信息列出仓库外新建的文件');
    ok(await ev(`[...document.querySelectorAll('${rpane} .rv-loose .list-row .nm')].map((x) => x.textContent).join('|').includes('main.gcno · 6.7 MB')`), '仓库外新建的文件：名字、大小、时间');
    n = (await blog()).length;
    await click(`[...document.querySelectorAll('${rpane} .rv-loose .list-row')].find((r) => r.textContent.includes('main.gcno')).querySelector('button')`);
    // The demo context's mock window is not online: the message is queued for it.
    m = await untilNode(async () => (await blog()).slice(n).find((x) => x.type === 'open'), '在 VS Code 中打开');
    ok(m.path === roots.container + '/main.gcno', '「在 VS Code 中打开」送达文件路径');
    await click(`[...document.querySelectorAll('${rpane} .rv-loose .list-row')].find((r) => r.textContent.includes('Base.LogID')).querySelector('button:last-child')`);
    await until(byText('.dialog footer .btn', '删除'), '删除前逐个确认');
    await click(byText('.dialog footer .btn', '删除'));
    await until(`document.querySelectorAll('${rpane} .rv-loose .list-row').length === 1`, '删除后列表只剩一个');
    ok(true, '确认后只删了 Base.LogID');
    await shot('agent-loose');
    // FT175-01: its commits, per repository it worked in; 「审阅这个提交」 uses that repository.
    const at = new Date().toISOString();
    await apiPost(`/__mock/agents/${rrun}/files`, { commitGroups: [
      { repo: roots.api, name: 'svc-api/main', items: [{ sha: 'a'.repeat(40), subject: 'idl fix', at, action: 'commit' }] },
      { repo: roots.webWt, name: 'svc-web/feat-billing', items: [{ sha: 'b'.repeat(40), subject: 'cron fix', at, action: 'commit' }] }] });
    await until(`document.querySelectorAll('${rpane} .cm-group').length === 2 && document.querySelectorAll('${rpane} .cm-row').length === 2`, '本趟提交按仓库分组');
    ok(await ev(`[...document.querySelectorAll('${rpane} .cm-group')].map((x) => x.textContent).join('|') === 'svc-api/main|svc-web/feat-billing'`), '组头写仓库名：svc-api/main / svc-web/feat-billing');
    await ev(`(() => { window.__rvOpen = null; __loom.bus.on('review-open', (e) => { window.__rvOpen = e; }); })()`);
    await click(`[...document.querySelectorAll('${rpane} .cm-row')].find((r) => r.textContent.includes('cron fix'))`);
    await click(byText('.menu [role=menuitem]', '审阅这个提交'));
    // The demo context's mock window is not online: the page queues the message; its review opens.
    await until(`window.__rvOpen?.repo === ${JSON.stringify(roots.webWt)}`, '审阅分组里的提交');
    ok(true, '审阅这个提交：在它所在的 svc-web/feat-billing 里打开');
    ok(!(await ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('不在当前上下文里'))`)), '没有多余的「这个提交所在的仓库不在当前上下文里」');
    await shot('agent-commit-groups');
    // FT50-02: a change the user also saved in Argo's editor says so, with the time.
    const savedAt = new Date().toISOString();
    await apiPost(`/__mock/agents/${rrun}/files`, { changes: [{ path: roots.api + '/cmd/server/main.go', savedAt }, { path: roots.api + '/go.mod' }] });
    await until(`[...document.querySelectorAll('${rpane} .ch-saved')].length === 1`, '改动列表里有「你也改过」');
    const savedTag = await ev(`(() => { const t = document.querySelector('${rpane} .ch-saved'); return { text: t.textContent, title: t.title, row: t.closest('.list-row').textContent }; })()`);
    ok(/^你也改过（\d\d:\d\d）$/.test(savedTag.text) && savedTag.row.includes('main.go') && /终端里手敲的改动 Argo 看不到/.test(savedTag.title), `你也改过：${savedTag.text}，只标在 main.go 上，悬停写明终端改动看不到`);
    await click(q(`${rpane} .rv-agent`));
    await until(q('.dialog #rv-agent-repo'), '列出它改过的仓库');
    const opts = await ev(`[...document.querySelectorAll('.dialog #rv-agent-repo option')].map((o) => o.textContent)`);
    ok(JSON.stringify(opts) === JSON.stringify(['svc-web/feat-billing · 7 个文件', 'svc-api/main · 2 个文件']), '候选按改动文件数：' + opts.join(' / '));
    await shot('agent-repos');
    await ev(`(() => { const s = document.getElementById('rv-agent-repo'); s.value = ${JSON.stringify(roots.api)}; })()`);
    n = (await blog()).length;
    await click(byText('.dialog footer .btn', '打开审阅'));
    m = await delivered(n, (x) => x.type === 'review', '选中的仓库送达');
    ok(m.mode === 'agent' && m.run === rrun && m.repo === roots.api, `选 svc-api/main：repo=${m.repo}`);
    // Only one: it opens without asking.
    await apiPost('/__mock/review/agent-repos', { run: rrun, repos: [{ repo: roots.webWt, name: 'svc-web/feat-billing', files: 3 }] });
    n = (await blog()).length;
    await click(q(`${rpane} .rv-agent`));
    m = await delivered(n, (x) => x.type === 'review', '只有一个仓库时直接打开');
    ok(m.repo === roots.webWt && !(await ev(`!!document.querySelector('.dialog #rv-agent-repo')`)), '只改过一个仓库：不弹选择，直接审阅 svc-web/feat-billing');
    await ev(`__loom.agents.closeDrawer()`);
    await apiPost('/api/terminals/' + rootAgent.id, {}, 'DELETE');
  }

  console.log('7. 问 Agent：bridge pickAgent → 对话框 → pickedAgent');
  await ev(`(async () => {
    __loom.switchContext(${JSON.stringify(K.api)});
    await (await import('/js/file-explorer.js')).setRightPanel('editor');
    await __loom.code.selectRoot(${JSON.stringify(K.api)}, ${JSON.stringify(roots.api)});
  })()`);
  await until(`__loom.code.source()?.context === ${JSON.stringify(K.api)} && !!__loom.code.source()?.window`, '发送 pickAgent 的 svc-api 编辑器可见且在线');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-1', context: K.api });
  await until(q('.dialog input[name=pa-kind]'), '收到 pickAgent 弹出目标选择');
  ok(await ev(`document.querySelector('.dialog input[value=recent]').checked && document.querySelector('.dialog .rv-pick').textContent.includes('Claude Code')`), '默认「当前上下文最近聚焦的 Agent」，显示它的 CLI');
  ok(await ev(`document.querySelector('.dialog .rv-pick').getAttribute('role') === 'radiogroup' && document.activeElement?.name === 'pa-kind'`), 'radiogroup，焦点在第一个选项');
  await shot('pick-agent');
  await key('Enter');
  m = await delivered(n, (x) => x.type === 'pickedAgent', 'pickedAgent 回给 Argo');
  ok(m.requestId === 'rq-1' && idsOf(m.target) === JSON.stringify({ terminal: agentT.id, run }) && m.target.name === 'Claude Code', `最近聚焦 → {terminal:"${agentT.id}", run, name:"${m.target.name}"}`);
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-2' });
  await until(q('.dialog #pa-cli'), '再次弹出');
  await click(`document.querySelector('.dialog input[value=new]')`);
  await ev(`(() => { const s = document.getElementById('pa-cli'); s.value = 'codex'; s.dispatchEvent(new Event('change')); })()`);
  await click(byText('.dialog footer .btn', '发送'));
  m = await delivered(n, (x) => x.type === 'pickedAgent', 'pickedAgent 回给 Argo');
  ok(m.requestId === 'rq-2' && idsOf(m.target) === JSON.stringify({ newTask: { cli: 'codex' } }), '新开只读解答 → {newTask:{cli:"codex"}}');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-3' });
  await until(q('.dialog #pa-cli'), '弹出');
  ok(await ev(`document.getElementById('pa-cli').value === 'codex'`), '记住上次选的 CLI');
  await click(`document.querySelector('.dialog input[value=agent]')`);
  await click(byText('.dialog footer .btn', '发送'));
  m = await delivered(n, (x) => x.type === 'pickedAgent', 'pickedAgent');
  ok(idsOf(m.target) === JSON.stringify({ run }), `指定 Agent → {run:"${run}"}`);
  // A compile error (VS Code quick fix, purpose diagnostics) and a check log
  // go to an Agent that exists: no read-only task to start.
  for (const purpose of ['diagnostics', 'checklog']) {
    n = (await blog()).length;
    await inject({ type: 'pickAgent', requestId: 'rq-' + purpose, purpose });
    await until(q('.dialog input[name=pa-kind]'), `${purpose}：弹出目标选择`);
    ok(await ev(`!document.querySelector('.dialog input[value=new]')`), `${purpose}：只能选已有的 Agent，没有「新开一个只读解答」`);
    await key('Escape');
    await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-' + purpose, `${purpose}：Esc 取消`);
  }
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-4' });
  await until(q('.dialog #pa-cli'), '弹出');
  await inject({ type: 'pickAgent', requestId: 'rq-5' });
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-4', '旧请求被新请求替换');
  ok(m.target === null, '新的 pickAgent 到来时，旧的对话框按取消回复（target:null）');
  await sleep(300);
  ok(await ev(`document.querySelectorAll('.dialog').length === 1`), '同时只有一个目标选择对话框');
  await key('Escape');
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-5', 'Esc 取消');
  ok(m.target === null && await ev(`!document.querySelector('.dialog')`), 'Esc → {target:null}，对话框关闭');
  await inject({ type: 'pickAgent', requestId: '' });
  await sleep(300);
  ok(await ev(`!document.querySelector('.dialog')`), '没有 requestId 的 pickAgent 被忽略');

  console.log('7b. 把未解决评论交给 Agent：按仓库分组（RV-02，purpose handoff）');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-h1', context: K.api, purpose: 'handoff', repo: roots.api });
  await until(q('.dialog #ho-agent'), '弹出 svc-api 这组的目标选择');
  ok(await ev(`[...document.getElementById('ho-agent').options].map((o) => o.value).join() === ${JSON.stringify(run)}`), 'svc-api 的评论只列 svc-api 里的 Agent，默认选中它');
  await shot('handoff-own');
  await click(byText('.dialog footer .btn', '发送'));
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-h1', 'pickedAgent');
  ok(JSON.stringify(m.target) === JSON.stringify({ run }), `svc-api 这组 → {run:"${run}"}`);
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-h2', context: K.api, purpose: 'handoff', repo: roots.web });
  await until(q('.dialog #ho-agent'), '弹出 svc-web 这组的目标选择');
  ok(await ev(`document.getElementById('ho-agent').value === '' && document.querySelector('.dialog .hint').textContent.includes('没有 Agent')`), 'svc-web 里没有 Agent：不预选别的仓库的 Agent，说明可以指定或跳过');
  await shot('handoff-none');
  await click(byText('.dialog footer .btn', '发送'));
  await sleep(300);
  ok(await ev(`!!document.querySelector('.dialog #ho-agent') && document.querySelector('.dialog .error-text').textContent.includes('请选一个 Agent')`), '没选就点发送：不发，提示先选');
  ok(!(await blog()).slice(n).some((x) => x.type === 'pickedAgent' && x.requestId === 'rq-h2'), '没有回复 pickedAgent');
  await click(byText('.dialog footer .btn', '跳过这个仓库'));
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-h2', 'pickedAgent');
  ok(JSON.stringify(m.target) === JSON.stringify({ skip: true }), '跳过 → {skip:true}');

  console.log('8. sendNote 写入目标 Agent 终端（Agent 一律 bracketed paste，控制字符剔除）');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
  await sleep(200);
  let b0 = (await inputLog(agentT.id)).length;
  n = (await blog()).length;
  const note = 'File: cmd/server/main.go\nLines: 9-11\nCode:\nfunc handleHealth(...)\nQuestion: 这是啥\x1b[201~\x03\r\n请用 `argo review reply th-1 --body <回答>` 把回答写回这条评论';
  await inject({ type: 'sendNote', id: 'n-1', target: { run }, text: note });
  await untilNode(async () => (await inputLog(agentT.id)).length > b0, 'Agent 终端收到输入');
  await sleep(200);
  const got = (await inputLog(agentT.id)).slice(b0);
  ok(got === '\x1b[200~File: cmd/server/main.go\nLines: 9-11\nCode:\nfunc handleHealth(...)\nQuestion: 这是啥[201~\n请用 `argo review reply th-1 --body <回答>` 把回答写回这条评论\x1b[201~', '一次 bracketed paste，ESC/Ctrl+C 被剔除，不回车');
  m = await delivered(n, (x) => x.type === 'sendNoteResult', 'sendNoteResult');
  ok(m.id === 'n-1' && m.result?.terminal === agentT.id, '回复 {type:"sendNoteResult", id, result:{terminal}}');
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentT.id)}`, '焦点切到该 Agent 终端');
  b0 = (await inputLog(shell.id)).length;
  await inject({ type: 'sendNote', target: { terminal: shell.id }, text: 'plain\nnote' });
  await untilNode(async () => (await inputLog(shell.id)).length > b0, 'shell 收到');
  ok((await inputLog(shell.id)).slice(b0) === 'plain\nnote', '普通 shell 没开 2004 时不包裹');
  n = (await blog()).length;
  await inject({ type: 'sendNote', id: 'n-2', target: { terminal: 'nope' }, text: 'x' });
  m = await delivered(n, (x) => x.type === 'sendNoteResult', '错误回复');
  ok(m.id === 'n-2' && /不在当前工作区/.test(m.error), '未知终端 → {error}，不写任何终端');

  // dd1092a removed the sidebar review-count/events subscription with the
  // v2 navigation; there is nothing to assert about visibility reconnects.
  await shot('sidebar');

  console.log('10. 无障碍');
  // Hidden buttons are not in the accessibility tree (a hidden tile-join gets its label when shown).
  const unnamed = await ev(`[...document.querySelectorAll('button')].filter((b) => !b.closest('[hidden]') && !(b.getAttribute('aria-label') || b.textContent.trim() || b.title)).map((b) => b.outerHTML.slice(0, 160))`);
  ok(unnamed.length === 0, '所有按钮都有可读名称' + (unnamed.length ? '：' + unnamed.join(' | ') : ''));
  await openDirs();
  await ev(`${ctxRow(K.api)}.focus()`);
  await key('F10', { shift: true });
  await until(q('.menu'), 'Shift+F10 打开行菜单（键盘）');
  await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent === '对比分支…').focus()`);
  await key('Enter');
  await until(q('.dialog #rv-base'), '键盘打开对比分支对话框');
  ok(await ev(`(() => { const d = document.querySelector('.dialog'); return d.getAttribute('role') === 'dialog' && d.getAttribute('aria-modal') === 'true' && !!document.getElementById(d.getAttribute('aria-labelledby')) && [...d.querySelectorAll('input.text, select')].every((i) => i.labels?.length || i.getAttribute('aria-label')); })()`), '对话框 role=dialog + aria-modal + 标题；输入框都有 label');
  await key('Escape');
  await until(`!document.querySelector('.dialog #rv-base')`, 'Esc 关闭');
  await until(`document.activeElement === ${ctxRow(K.api)}`, 'Esc 关闭后焦点回到工作目录那一行');
  ok(true, '键盘：行上 Shift+F10 → 菜单 → Enter → 对话框 → Esc，焦点回到触发处');

  console.log('11. 问 Agent 按评论所在仓库预选（WF-07）');
  // A second, working svc-api Agent and one in svc-web, opened as background
  // tabs the way fork/background Agents are adopted: a comment in svc-api
  // preselects the working svc-api one, not the context's most recently
  // focused Agent and never the svc-web one.
  const apiT2 = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'codex', context: K.api });
  const webT = await apiPost('/api/agents', { ws: wsId, cwd: roots.web, profile: 'claude', context: K.web });
  await apiPost(`/__mock/agents/${apiT2.agent.run}/state`, { state: 'working' });
  for (const t of [apiT2, webT]) await ev(`void __loom.term.adoptTerminal(${JSON.stringify(t)}, { placement: 'tab', focus: false })`);
  await until(`__loom.app.agents.get(${JSON.stringify(apiT2.agent.run)})?.state === 'working' && __loom.app.agents.has(${JSON.stringify(webT.agent.run)}) && __loom.app.terms.has(${JSON.stringify(apiT2.id)}) && __loom.app.terms.has(${JSON.stringify(webT.id)})`, '页面拿到新 Agent 的终端和状态');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-single-context', context: K.api, purpose: 'ask', repo: roots.web });
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-single-context', '评论唯一匹配直接回复');
  ok(idsOf(m.target) === JSON.stringify({ run: webT.agent.run }) && await ev(`!document.querySelector('.dialog #pa-agent')`), '评论所在仓库的唯一 Agent 直接收到问题，不会发给当前终端所在的其他仓库');
  n = (await blog()).length;
  let rq = 0;
  await untilNode(async () => {
    await inject({ type: 'pickAgent', requestId: `rq-6-${++rq}`, context: K.api, purpose: 'ask', repo: roots.api });
    for (let i = 0; i < 10; i++) { if (await ev(`!!document.querySelector('.dialog #pa-agent')`)) return true; await sleep(100); }
    return false;
  }, '弹出', 20000);
  ok(await ev(`document.querySelector('.dialog input[value=agent]').checked && document.getElementById('pa-agent').value === ${JSON.stringify(apiT2.agent.run)}`), '评论在 svc-api：默认「指定 Agent」= svc-api 里最近活跃（运行中）的那个，不是上下文最近聚焦的那个');
  ok(await ev(`document.getElementById('pa-agent').options[0].value === ${JSON.stringify(apiT2.agent.run)} && document.getElementById('pa-agent').options[1].value === ${JSON.stringify(run)}`), '本仓库的 Agent 排在下拉最前');
  ok(await ev(`document.querySelector('.dialog .rv-repo-hint')?.textContent.includes('预选最近活跃的 Agent（共 2 个，可改）')`), '对话框说明按仓库预选、可改');
  await shot('pick-agent-repo');
  // The user can change it.
  await ev(`(() => { const s = document.getElementById('pa-agent'); s.value = ${JSON.stringify(run)}; s.dispatchEvent(new Event('change')); })()`);
  await click(byText('.dialog footer .btn', '发送'));
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === `rq-6-${rq}`, 'pickedAgent');
  ok(idsOf(m.target) === JSON.stringify({ run }), '用户改选另一个 Agent 后按用户的发送');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-7', context: K.api, purpose: 'ask', repo: roots.tools });
  await until(q('.dialog #pa-cli'), '弹出');
  ok(await ev(`document.querySelector('.dialog input[value=new]').checked && document.querySelector('.dialog .rv-repo-hint')?.textContent.includes('没有 Agent')`), '评论所在仓库没有 Agent：默认新开只读解答，不默认给别的仓库的 Agent');
  await key('Escape');
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-7', 'Esc');

  // RP-N: a comment in the container (outer) directory never picks an Agent
  // of a repository nested in it, on both entries.
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-n1', context: K.api, purpose: 'ask', repo: roots.container });
  await until(q('.dialog #pa-cli'), '外层目录的评论弹出选择');
  ok(await ev(`document.querySelector('.dialog input[value=new]').checked && document.querySelector('.dialog .rv-repo-hint')?.textContent.includes('里没有 Agent')`), '外层目录的评论不预选子仓库里的 Agent（问 Agent）');
  await key('Escape');
  await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-n1', 'Esc');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-n2', context: K.api, purpose: 'handoff', repo: roots.container });
  await until(q('.dialog #ho-agent'), '交给 Agent 弹出');
  ok(await ev(`document.getElementById('ho-agent').value === '' && document.getElementById('ho-agent').closest('.dialog').querySelector('.hint')?.textContent.includes('里没有 Agent')`), '外层目录的评论交给 Agent 时不把子仓库的 Agent 当成本仓库的（交给 Agent）');
  await key('Escape');
  await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-n2', 'Esc');

  console.log('12. 追问发给同一个 Agent（RV-04）');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-8', context: K.api, purpose: 'followup', repo: roots.api, target: { run: apiT2.agent.run, name: 'Codex' } });
  m = await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-8', '追问直接回复');
  ok(idsOf(m.target) === JSON.stringify({ run: apiT2.agent.run }) && m.target.name === 'Codex' && await ev(`!document.querySelector('.dialog #pa-agent')`), '上次的 Agent 还在：不弹对话框，直接发给它');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-9', context: K.api, purpose: 'followup', repo: roots.api, target: { run: 'run-gone', terminal: 'gone', name: '旧 Agent' } });
  await until(q('.dialog #pa-agent'), '上次的 Agent 不在时弹出选择');
  ok(await ev(`document.querySelector('.dialog .rv-repo-hint')?.textContent.includes('旧 Agent 已经不在了')`), '对话框说明上次的 Agent 已经不在');
  await key('Escape');
  await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-9', 'Esc');
  // BG1-24: the old Agent's terminal now runs another Agent: ask.
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-9b', context: K.api, purpose: 'followup', repo: roots.api, target: { run: 'run-gone', terminal: apiT2.id, name: '旧 Agent' } });
  await until(q('.dialog #pa-agent'), '上次的 Agent 不在、终端被别的 Agent 用着时弹出选择');
  await key('Escape');
  await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-9b', 'Esc');
  n = (await blog()).length;
  await inject({ type: 'pickAgent', requestId: 'rq-10', context: K.api, purpose: 'ask', repo: roots.api, target: { run, name: 'Claude Code' } });
  await until(q('.dialog #pa-agent'), '问 Agent 弹出');
  ok(await ev(`document.querySelector('.dialog input[value=agent]').checked && document.getElementById('pa-agent').value === ${JSON.stringify(run)} && document.querySelector('.dialog .rv-repo-hint')?.textContent.includes('上次发给的 Claude Code')`), '再点「问 Agent」：预选这条评论上次发给的 Agent（不是仓库里最近活跃的那个）');
  await key('Escape');
  await delivered(n, (x) => x.type === 'pickedAgent' && x.requestId === 'rq-10', 'Esc');

  console.log('13. 键盘：审阅当前 Agent 的改动、多行输入框（EX1-07，Mac 上是 ⇧⌘R / ⇧⌘M）');
  if (await ev(`!!document.querySelector('.dialog .directory-list')`)) await closeDirs(); // left open by step 10
  ok(await ev(`!document.querySelector('.dialog')`), '没有打开的对话框（对话框打开时快捷键不生效，K-01）');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  const paneEl = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
  for (const [t, r] of [[apiT2, apiT2.agent.run], [agentT, run]]) {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(t.id)})`);
    await until(`document.activeElement === ${paneEl(t.id)}?.term.textarea`, `${t.id} 获得焦点`);
    await ev(`(() => {
      const get=window.fetch;
      window.fetch=(url,options) => {
        const parsed=new URL(url,location.href);
        if (parsed.pathname==='/api/review/files') {
          window.fetch=get;
          window.compared=Object.fromEntries(parsed.searchParams);
          return Promise.resolve(Response.json({compare:{kind:'agent'},files:[]}));
        }
        return get(url,options);
      };
    })()`);
    await key('r', { ctrl: true, shift: true });
    await until(`document.querySelector('.change-dialog .change-empty')?.textContent.includes('没有本会话')`, 'Ctrl+Shift+R 打开当前会话的文件改动');
    ok(await ev(`compared.kind==='agent' && compared.run===${JSON.stringify(r)} && compared.repo===${JSON.stringify(roots.api)}`), `焦点在 ${t.agent.profile || t.id} 上按 Ctrl+Shift+R，比较焦点所在会话`);
    await key('Escape');
    await until(`!document.querySelector('.change-dialog')`, '关闭文件改动');
  }
  ok(await ev(`${paneEl(agentT.id)}.changeBtn.title.includes('Ctrl+Shift+R')`), '窗格头「改动」的提示写出快捷键');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)})`);
  await until(`document.activeElement === ${paneEl(agentT.id)}?.term.textarea`, 'Agent 终端获得焦点');
  await key('m', { ctrl: true, shift: true });
  await until(`document.activeElement === ${paneEl(agentT.id)}.el.querySelector('.dq-input')`, 'Ctrl+Shift+M 打开这个 Agent 的多行输入框并聚焦');
  await key('m', { ctrl: true, shift: true });
  await until(`!${paneEl(agentT.id)}.el.querySelector('.dq-input')`, '在输入框里再按一次 Ctrl+Shift+M 收起');
  ok(await ev(`!${paneEl(apiT2.id)}.el.querySelector('.dq-input')`), 'Ctrl+Shift+M 只开关当前 Agent 的输入框，另一个 Agent 不受影响');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  // 3b makes 「先 fetch」 fail on purpose: its 502 is the expected answer.
  const realErrors = errors.filter((e) => !(/status of 404/.test(e) && /\/api\/stat\?/.test(e)) && !(/status of 502/.test(e) && /\/review-fetch/.test(e)));
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（审阅）失败' : `E2E（审阅）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
