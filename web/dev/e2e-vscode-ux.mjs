#!/usr/bin/env node
// UD-07 and N13 on the page, against web/dev/mock.mjs in headless Chromium.
//
//   1. UD-07: loomd's bridge count of files VS Code could not save shows as
//      one line in the header of every Agent pane of that workspace (never on
//      a plain shell, never as a toast) and goes away when the count is 0.
//   2. N13: opening an editor frame reads no /api/health of its own; boot's
//      answer is enough (one round trip less before the iframe loads).
//   3. N13: when the URL reply says the editor is not ready (removed after
//      boot), the frame shows the same install view as before.
//
//   node web/dev/e2e-vscode-ux.mjs [--shots DIR]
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
const SHOTS = opt('--shots');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-vscode-ux-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const api = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const j = await r.json();
  if (!r.ok) throw new Error(p + ': ' + JSON.stringify(j));
  return j;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error' && !/\/vscode\//.test(p.entry.url || '')) errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
const healthReads = [];
page.on('Network.requestWillBeSent', (p) => {
  try { if (new URL(p.request.url).pathname === '/api/health') healthReads.push(Date.now()); } catch { /* not a URL */ }
});
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Network.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
// Every toast text the page shows (UD-07 must not use one).
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__toasts = [];
  new MutationObserver((ms) => { for (const m of ms) for (const n of m.addedNodes) if (n.nodeType === 1 && n.parentElement?.classList.contains('toasts')) __toasts.push(n.textContent); })
    .observe(document, { childList: true, subtree: true });` });
const ev = (js) => page.evaluate(js);
const results = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 15000) {
  const end = Date.now() + timeout;
  let last;
  while (Date.now() < end) { try { last = await ev(js); if (last) return last; } catch (e) { last = String(e); } await sleep(80); }
  throw new Error('等待超时：' + msg + '（' + JSON.stringify(last) + '）');
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}
const hint = (id) => `(() => { const el = __loom.term.paneOf(${JSON.stringify(id)})?.el.querySelector('.pane-unsaved'); return el ? { hidden: el.hidden, text: el.textContent, visible: !el.hidden && el.getBoundingClientRect().width > 0 } : null; })()`;
const inject = (ws, msg) => api('/__mock/bridge/inject', { ws, msg });
async function untilNode(fn, msg, timeout = 15000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { if (await fn()) return; await sleep(80); }
  throw new Error('等待超时：' + msg);
}

let failed = null;
try {
  // FT65-01 / BG103 need 16 editor roots: plain directories beside the seeded repos.
  const extra = Array.from({ length: 11 }, (_, i) => { const d = path.join(home, `dir${i + 1}`); fs.mkdirSync(d, { recursive: true }); return fs.realpathSync(d); });
  const wsA = await createProjectFixture(api, 'vscode-ux', [roots.api, roots.web, roots.tools, roots.webWt, roots.apiWt, ...extra], { focus: [roots.api] });
  const agent = await api('/api/agents', { ws: wsA.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  const agent2 = await api('/api/agents', { ws: wsA.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  const shell = await api('/api/terminals', { ws: wsA.id, cwd: roots.api, context: 'root:' + roots.api, command: ['/bin/bash'] });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', JSON.stringify(${JSON.stringify(wsA.id)}));` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  // This scenario uses VS Code; the normal startup panel is now files.
  await ev(`__loom.bus.emit('toggle-code', true); true`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '进入工作区');

  console.log('1. UD-07：保存失败只在 Agent 窗格头部提示');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})`, '普通终端窗格');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(agent.id)})`, 'Agent 窗格');
  ok((await ev(hint(agent.id)))?.hidden === true, '没有失败时 Agent 窗格不显示提示');
  const toastsBefore = await ev(`__toasts.length`);
  await inject(wsA.id, { type: 'unsaved', count: 2 });
  await until(`${hint(agent.id)}?.visible`, 'Agent 窗格头部出现提示');
  const h2 = await ev(hint(agent.id));
  ok(h2.text === '2 个文件未保存，Agent 读到的是旧内容', `提示文字：${h2.text}`);
  ok(await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agent.id)}); return p.head.contains(p.el.querySelector('.pane-unsaved')) && p.head.getBoundingClientRect().height <= 31; })()`), '提示在窗格头部这一行里，头部高度不变');
  ok((await ev(hint(shell.id)))?.hidden === true, '普通终端不显示');
  await shot('unsaved-hint');
  // Every Agent pane of the workspace says it, not only the focused one.
  await until(`(__loom.term.focusTerminal(${JSON.stringify(agent2.id)}), !!__loom.term.paneOf(${JSON.stringify(agent2.id)}))`, '新 Agent 窗格', 20000);
  await until(`${hint(agent2.id)}?.visible`, '同一工作区的另一个 Agent 窗格同样显示');
  await inject(wsA.id, { type: 'unsaved', count: 0 });
  await until(`${hint(agent2.id)}?.hidden === true && ${hint(agent.id)}?.hidden === true`, '保存成功后提示消失');
  ok((await ev(`__toasts.length`)) === toastsBefore, '整个过程没有弹 toast');

  console.log('2. N13：打开编辑器不再读第二次 health');
  await sleep(300);
  const before = healthReads.length;
  ok(before >= 1, `boot 读过 health（${before} 次）`);
  const framesBefore = await ev(`__loom.code.frameCount()`);
  const t0 = Date.now();
  await ev(`(() => { __loom.app.ui.codeHidden = false; __loom.code.selectRoot('root:' + ${JSON.stringify(roots.web)}, ${JSON.stringify(roots.web)}); __loom.code.show(); })()`);
  await until(`[...document.querySelectorAll('.code-frame:not([hidden])')].some((f) => f.dataset.root === ${JSON.stringify(roots.web)} && f.querySelector('iframe')?.src.includes('/vscode/'))`, '新编辑器标签的 iframe 开始加载');
  const opened = Date.now() - t0;
  ok((await ev(`__loom.code.frameCount()`)) === framesBefore + 1, '打开的是一个新的编辑器窗口');
  ok(healthReads.length === before, `打开编辑器期间 health 请求数 ${healthReads.length - before}（应为 0），到 iframe 开始加载 ${opened} ms`);

  console.log('3. N13：URL 回复 ready:false 时显示与原来相同的安装视图');
  await api('/__mock/vscode/ready', { ready: false });
  await ev(`(() => { __loom.code.selectRoot('root:' + ${JSON.stringify(roots.tools)}, ${JSON.stringify(roots.tools)}); __loom.code.show(); })()`);
  try { await until(`!!document.querySelector('.code-frame:not([hidden]) .vscode-missing .dependency-install')`, '安装视图'); } catch (e) {
    console.error(await ev(`JSON.stringify({ctx: __loom.app.ui.ctx, frames: [...document.querySelectorAll('.code-frame')].map((f) => ({ctx: f.dataset.ctx, hidden: f.hidden, html: f.innerHTML.slice(0, 200)}))})`));
    throw e;
  }
  ok(await ev(`!document.querySelector('.code-frame:not([hidden]) iframe')`), '没有加载 VS Code iframe');
  ok(/VS Code/.test(await ev(`document.querySelector('.code-frame:not([hidden]) .vscode-missing').textContent`)), '安装视图提示 VS Code');
  await shot('not-ready');
  await api('/__mock/vscode/ready', { ready: true });
  await ev(`(__loom.code.setEditorHealth({ vscode: true }), __loom.code.reload())`); // as the install view does once health says installed
  await until(`[...document.querySelectorAll('.code-frame:not([hidden]) iframe')].some((f) => f.src.includes('/vscode/'))`, 'tools 重新打开');

  console.log('3b. ERR-#3：打开失败时骨架里就有「重试」');
  await api('/__mock/vscode/url-error', { error: '写入工作区文件失败：no space left on device' });
  await ev(`(() => { __loom.code.selectRoot('root:' + ${JSON.stringify(roots.apiWt)}, ${JSON.stringify(roots.apiWt)}); __loom.code.show(); })()`);
  await until(`!!document.querySelector('.code-frame:not([hidden]) .skeleton .code-retry')`, '骨架里出现「重试」');
  ok((await ev(`document.querySelector('.code-frame:not([hidden]) .skeleton .msg').textContent`)).startsWith('打开 VS Code 失败：'), '骨架说明失败原因');
  ok(await ev(`[...document.querySelectorAll('.toast .err-summary')].some((x) => x.textContent.startsWith('打开 VS Code 失败：'))`), '提示条用统一的错误视图（摘要 + 可展开的详情）');
  await api('/__mock/vscode/url-error', { error: '' });
  await ev(`document.querySelector('.code-frame:not([hidden]) .skeleton .code-retry').click()`);
  await until(`[...document.querySelectorAll('.code-frame:not([hidden]) iframe')].some((f) => f.src.includes('/vscode/'))`, '点「重试」后编辑器打开');
  ok(true, '点「重试」重新打开同一个标签');

  console.log('4. E-02 / FT65-01：隐藏的编辑器空闲后卸载、隐藏的干净编辑器最多 3 个，有未保存内容的保留，再显示时重开');
  // Short policy for the test; production is 10 minutes and 3.
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 1500, maxHidden: 3 })`);
  const liveRoots = `[...document.querySelectorAll('.code-frame')].filter((w) => w.querySelector('iframe')?.src.includes('/vscode/')).map((w) => w.dataset.root).sort()`;
  const showRoot = (r) => ev(`(() => { __loom.code.selectRoot('root:' + ${JSON.stringify(r)}, ${JSON.stringify(r)}); __loom.code.show(); })()`);
  // A frame can load before its extension connects; close/status need that connection.
  const loaded = (r) => `[...document.querySelectorAll('.code-frame:not([hidden])')].some((w) => w.dataset.root === ${JSON.stringify(r)} && w.querySelector('iframe')?.src.includes('/vscode/')) && !!__loom.code.source()?.window`;
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 3 })`); // the cap alone first
  for (const r of [roots.api, roots.web, roots.tools, roots.webWt, roots.apiWt]) { await showRoot(r); await until(loaded(r), '显示 ' + path.basename(r)); }
  await until(`${liveRoots}.length === 4`, '第 5 个显示后只剩显示中的 + 3 个隐藏的');
  ok(!(await ev(liveRoots)).includes(roots.api), '隐藏的干净编辑器超过 3 个时卸载最久没看的那个（api）');
  // web's buffer is unsaved: it must survive the idle sweep.
  const wins = (await (await fetch(`${BASE}/__mock/bridge/log?ws=${wsA.id}`, { headers: AUTH })).json()).windows;
  const webWin = wins.find((w) => w.context === 'root:' + roots.web);
  await inject(wsA.id, { type: 'code_context', context: 'root:' + roots.web, window: webWin.window, folders: webWin.folders, path: path.join(roots.web, 'README.md'), version: 2, dirty: true, language: 'markdown' });
  await showRoot(roots.api);
  await until(loaded(roots.api), 'api 重新显示');
  ok((await ev(`__loom.code.frameCount()`)) <= 5, '重新显示 api 时按同一个标签重开');
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 1500, maxHidden: 3 })`);
  await until(`JSON.stringify(${liveRoots}) === ${JSON.stringify(JSON.stringify([roots.api, roots.web].sort()))}`, '空闲后只剩 api 和有未保存内容的 web', 15000);
  ok(JSON.stringify(await ev(liveRoots)) === JSON.stringify([roots.api, roots.web].sort()), '空闲 1.5 s 后卸载隐藏的干净编辑器；有未保存内容的 web 保留');
  ok((await ev(`__loom.code.editorTab()?.roots[0]`)) === roots.api, '显示中的标签不受影响');
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 3 })`);

  console.log('5. E-03：关光编辑器标签后，一键打开当前上下文的全部仓库，不改项目目录');
  const TASK = 'task:feat-billing';
  await ev(`__loom.switchContext(${JSON.stringify(TASK)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(TASK)}`, '切到任务上下文');
  const rootsBefore = (await (await fetch(`${BASE}/api/workspaces`, { headers: AUTH })).json()).find((w) => w.id === wsA.id).roots.length;
  // Section 4's web buffer was unsaved; saved now, so its tab can close.
  await inject(wsA.id, { type: 'code_context', context: 'root:' + roots.web, window: webWin.window, folders: webWin.folders, path: path.join(roots.web, 'README.md'), version: 3, dirty: false, language: 'markdown' });
  async function closeAllTabs() {
    for (const id of await ev(`__loom.app.ui.editorTabs.tabs.map((t) => t.id)`)) {
      await ev(`__loom.code.activateTab(${JSON.stringify(id)})`);
      await until(`__loom.code.source()?.tabID === ${JSON.stringify(id)} && !!__loom.code.source()?.window`, '关闭前编辑器连接就绪');
      ok(await ev(`__loom.code.closeTab(${JSON.stringify(id)})`), '关闭已连接的编辑器标签');
    }
  }
  await closeAllTabs();
  await until(`__loom.app.ui.editorTabs.tabs.length === 0`, '标签全部关闭');
  await ev(`__loom.bus.emit('toggle-code', true)`);
  await until(`!document.querySelector('.code-off').hidden && document.querySelectorAll('.code-off .code-open button').length > 0`, '空态');
  const empty = await ev(`[...document.querySelectorAll('.code-off .code-open button')].map((b) => b.textContent)`);
  ok(empty[0] === '打开 feat-billing（2 个仓库）', `空态第一项：${empty[0]}`);
  ok(empty.length === 4 && empty[3] === '其他目录…（加入项目共享目录）', `空态依次是上下文、2 个仓库、其他目录：${empty.join(' / ')}`);
  await shot('editor-empty');
  // 「＋」 offers the same list.
  await ev(`document.querySelector('.code-add').click()`);
  await until(`!!document.querySelector('.menu[aria-label="打开编辑器标签"]')`, '「＋」菜单');
  const menu = await ev(`[...document.querySelectorAll('.menu[aria-label="打开编辑器标签"] [role=menuitem]')].map((b) => b.textContent)`);
  ok(JSON.stringify(menu) === JSON.stringify(empty), `「＋」第一项同样是「打开当前上下文」：${menu[0]}`);
  await ev(`document.querySelector('.menu[aria-label="打开编辑器标签"] [role=menuitem]').click()`);
  await until(`__loom.code.editorTab()?.context === ${JSON.stringify(TASK)} && __loom.code.editorTab()?.roots.length === 2`, '打开任务的多根标签');
  await until(`[...document.querySelectorAll('.code-frame:not([hidden]) iframe')].some((f) => f.src.includes('/vscode/'))`, '多根编辑器加载');
  const rootsAfter = (await (await fetch(`${BASE}/api/workspaces`, { headers: AUTH })).json()).find((w) => w.id === wsA.id).roots.length;
  ok(rootsAfter === rootsBefore, `项目目录没有变化（${rootsBefore} → ${rootsAfter}）`);

  console.log('6. E-04：终端换上下文时编辑器不自动切，给「切到」按钮；跨上下文引用发送前提示一次');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, '终端切到 api');
  await sleep(300);
  ok((await ev(`__loom.code.editorTab()?.context`)) === TASK, '编辑器仍是任务标签（不自动切）');
  const follow = await until(`document.querySelector('.code-follow')?.textContent`, '「切到」按钮');
  ok(/^切到 /.test(follow), `编辑器栏显示「${follow}」`);
  await shot('editor-follow');
  // ⌘L from the task's editor into the api Agent: the file is in the task's
  // worktree, not in api's directory.
  const taskWin = (await (await fetch(`${BASE}/__mock/bridge/log?ws=${wsA.id}`, { headers: AUTH })).json()).windows.find((w) => w.context === TASK && w.online !== false);
  const refFile = path.join(roots.apiWt, 'cmd/server/main.go');
  const inputLog = async (id) => (await (await fetch(`${BASE}/__mock/terminals/${id}/input-log`, { headers: AUTH })).json()).data;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
  const stage = (v) => inject(wsA.id, { type: 'send', context: TASK, window: taskWin.window, folders: taskWin.folders, path: refFile, version: v,
    hasSelection: true, startLine: 1, endLine: 1, selectionEndLine: 1, startCharacter: 0, endCharacter: 7, text: 'package', language: 'go' });
  const chip = `document.querySelector('[data-term="${agent.id}"] .ac-chip')`;
  const input = `document.querySelector('[data-term="${agent.id}"] .dq-input')`;
  const sendBtn = `document.querySelector('[data-term="${agent.id}"] .dq-send')`;
  const noticeEl = `document.querySelector('[data-term="${agent.id}"] .dq-notice')`;
  await stage(1);
  await until(`!!${chip}`, '引用挂到 api 的 Agent');
  const sent0 = (await inputLog(agent.id)).length;
  await ev(`(${input}.value = '看看这个', ${sendBtn}.click())`);
  await until(`${noticeEl}?.textContent.includes('再按一次发送')`, '第一次发送只提示');
  ok((await ev(`${noticeEl}.textContent`)).includes('不在'), `提示：${await ev(`${noticeEl}.textContent`)}`);
  ok((await inputLog(agent.id)).length === sent0 && await ev(`!!${chip}`), '没有发出，引用和草稿都还在');
  await ev(`${sendBtn}.click()`);
  ok(!await ev(`${noticeEl}.textContent.includes('再按一次发送')`), '确认后的发送不再重复跨上下文提醒');
  await untilNode(async () => (await inputLog(agent.id)).length > sent0, '再按一次才发送');
  ok((await inputLog(agent.id)).slice(sent0).includes('看看这个'), '第二次发送送达 Agent');
  await until(`!${chip} && !${sendBtn}.disabled && ${input}.closest('.dq-composer').getAttribute('aria-busy') === 'false'`, '第一条引用已消费且发送完成');
  // The first instruction makes the mock ask a question. Answer it and wait
  // for its real idle transition before testing another immediate delivery;
  // an accepted queued message is intentionally absent from the PTY log.
  const queuePath = '/api/agents/' + agent.agent.run + '/queue';
  await untilNode(async () => (await api(queuePath, undefined, 'GET')).state === 'waiting', '前一轮进入等回答状态');
  await api('/api/terminals/' + agent.id + '/input', { data: '否\r' });
  await untilNode(async () => { const q = await api(queuePath, undefined, 'GET'); return q.state === 'done' && q.items.length === 0; }, '回答后回合完成且没有待发消息');
  await until(`__loom.app.agents.get(${JSON.stringify(agent.agent.run)})?.state === 'done' && !${sendBtn}.disabled`, '页面确认 Agent 空闲、发送可操作');
  await stage(2);
  await until(`!!${chip}`, '第二个跨上下文引用');
  const before2 = (await inputLog(agent.id)).length;
  await ev(`(${input}.value = '再看一个', ${sendBtn}.click())`);
  ok(!await ev(`${noticeEl}.textContent.includes('再按一次发送')`), '同一对上下文第二条引用不再要求确认');
  await untilNode(async () => (await inputLog(agent.id)).slice(before2).includes('再看一个'), '同一对上下文不再提示，直接发送');
  ok(true, '同一对上下文第二次直接发送（只提示一次）');
  await ev(`document.querySelector('.code-follow').click()`);
  await until(`__loom.code.editorTab()?.context === ${JSON.stringify('root:' + roots.api)}`, '点「切到」后编辑器换到 api 的标签');
  await until(`!document.querySelector('.code-follow')`, '切过去后按钮消失');
  ok(true, '点「切到」激活该上下文已有的编辑器标签，按钮随之消失');

  console.log('7. FT12-03：资源管理器里「在此目录开终端 / 新建 Agent」');
  const shownSrc = await until(`__loom.code.source()?.window && __loom.code.source()`, '编辑器连接');
  const here = (p, agent) => inject(wsA.id, { type: 'openHere', context: shownSrc.context, window: shownSrc.window, folders: shownSrc.folders, path: p, agent });
  const sub = path.join(roots.api, 'cmd');
  await here(sub, false);
  await untilNode(async () => (await (await fetch(`${BASE}/api/terminals?ws=${wsA.id}`, { headers: AUTH })).json()).some((t) => t.cwd === sub), '在 cmd 目录新建终端');
  ok(true, '「在 Argo 终端打开此目录」在那个目录开终端');
  await here(sub, true);
  await until(`!!document.querySelector('.menu') && [...document.querySelectorAll('.menu [role^=menuitem]')].some((b) => /Claude Code/.test(b.textContent))`, 'Agent 菜单');
  ok(!(await ev(`document.querySelector('.menu').textContent.includes('在哪个仓库')`)), '「在此目录新建 Agent…」直接列 Agent，不再问仓库');
  await ev(`[...document.querySelectorAll('.menu [role^=menuitem]')].find((b) => /Claude Code/.test(b.textContent)).click()`);
  await untilNode(async () => (await (await fetch(`${BASE}/api/terminals?ws=${wsA.id}`, { headers: AUTH })).json()).some((t) => t.agent && t.cwd === sub), 'Agent 在 cmd 目录启动');
  ok(true, '选中的 Agent 在那个目录启动');
  await here(roots.web, false);
  await until(`[...document.querySelectorAll('.toasts > *')].some((t) => t.textContent.includes('不在当前上下文'))`, '不在当前上下文时提示');
  ok(true, '目录不在当前上下文时只提示，不开终端');

  console.log('8. BG61-02：编辑器连接换了，旧连接报的冲突不留在编辑器栏');
  const src8 = await until(`__loom.code.source()?.window && __loom.code.source()`, '编辑器连接');
  await inject(wsA.id, { type: 'conflict', context: src8.context, window: src8.window, folders: src8.folders, path: path.join(roots.api, 'go.mod'), on: true });
  await until(`!!document.querySelector('.code-bar .code-conflict')`, '冲突提示出现');
  // The extension host restarts: its old connection goes, a new one comes.
  await api('/__mock/bridge/windows', { ws: wsA.id, context: src8.context, window: src8.window, folders: src8.folders, online: false });
  await api('/__mock/bridge/windows', { ws: wsA.id, context: src8.context, window: 'window-restarted', folders: src8.folders, workspaceFile: src8.scope });
  await until(`__loom.code.source()?.window === 'window-restarted'`, '页面认出新连接');
  await until(`!document.querySelector('.code-bar .code-conflict')`, '旧连接的冲突提示消失');
  ok(true, '连接换了以后旧冲突提示消失（新连接会重新报还在的冲突）');

  console.log('9. FT65-01：12 个编辑器标签已满时，先关掉最久没看的干净那个，而不是只弹提示');
  await closeAllTabs();
  await until(`__loom.app.ui.editorTabs.tabs.length === 0`, '先关掉之前的标签');
  await ev(`(__loom.bus.emit('toggle-code', true), __loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 12 }))`);
  const all = [roots.api, roots.web, roots.tools, roots.webWt, roots.apiWt, ...extra];
  for (const r of all.slice(0, 12)) { await showRoot(r); await until(loaded(r), '显示 ' + path.basename(r)); }
  ok((await ev(`__loom.app.ui.editorTabs.tabs.length`)) === 12, '已有 12 个编辑器标签');
  const toastsAtCap = await ev(`__toasts.length`);
  await showRoot(all[12]);
  await until(loaded(all[12]), '第 13 个目录打开了');
  const after = await ev(`__loom.app.ui.editorTabs.tabs.map((t) => t.roots[0])`);
  ok(after.length === 12 && !after.includes(all[0]) && after.includes(all[12]), `关掉的是最久没看的那个（${path.basename(all[0])}）`);
  ok(!(await ev(`__toasts.slice(${toastsAtCap}).some((t) => t.includes('最多保留'))`)), '没有再弹「最多保留 12 个」');

  console.log('10. BG103：满 12 个时，重载后没加载的标签不算干净；后台关闭走 VS Code 的关闭确认');
  const nm = (r) => path.relative(home, r); // two worktrees share a basename
  // After a reload only the shown tab is loaded; the others may hold VS
  // Code's backup of unsaved edits, so none of them is closed.
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready === '1'`, '重载后页面就绪', 30000);
  await until(`__loom.app.ui.editorTabs?.tabs.length === 12`, '重载后 12 个标签还在');
  await ev(`(__loom.bus.emit('toggle-code', true), __loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 12 }))`);
  const tabsNow = () => ev(`__loom.app.ui.editorTabs.tabs.map((t) => t.roots[0])`);
  const loadedNow = [all[12], all[2], all[3], all[4]];
  const notLoaded = (await tabsNow()).filter((r) => !loadedNow.includes(r));
  let win12;
  for (const r of loadedNow) {
    await showRoot(r); await until(loaded(r), '显示 ' + nm(r));
    if (r === all[12]) win12 = await ev('__loom.code.source()');
  }
  // Inject into the connection this frame adopted, rather than a pre-reload orphan.
  // all[12] is loaded with an unsaved buffer: asked, never closed unseen.
  await inject(wsA.id, { type: 'code_context', context: 'root:' + all[12], window: win12.window, folders: win12.folders, path: path.join(all[12], 'x.txt'), version: 2, dirty: true, language: 'plaintext' });
  const askedFor = async (r, since) => (await api('/__mock/editor/actions', undefined, 'GET')).slice(since).filter((x) => x.folders.includes(r)).map((x) => x.action);
  let since = (await api('/__mock/editor/actions', undefined, 'GET')).length;
  await showRoot(all[13]); await until(loaded(all[13]), '第 13 个目录打开了');
  let tabs = await tabsNow();
  ok(tabs.length === 12 && notLoaded.every((r) => tabs.includes(r)), `重载后没加载过的 ${notLoaded.length} 个标签都没被关`);
  ok(tabs.includes(all[12]) && !(await askedFor(all[12], since)).includes('close') && !tabs.includes(all[2]),
    `有未保存改动的 ${nm(all[12])} 只问了状态、没让它关（不在后台弹保存框），关的是下一个干净的 ${nm(all[2])}`);
  // all[3] says clean on status but not when VS Code closes it: kept, and
  // the next one (all[4]) goes instead.
  await api('/__mock/editor/close-refuse', { root: all[3] });
  since = (await api('/__mock/editor/actions', undefined, 'GET')).length;
  await showRoot(all[14]); await until(loaded(all[14]), '再开一个目录');
  tabs = await tabsNow();
  ok((await askedFor(all[3], since)).join(' → ') === 'status → close', '后台关闭也让 VS Code 自己关一次（status → close）');
  ok(tabs.includes(all[3]) && !tabs.includes(all[4]) && tabs.includes(all[14]), `关闭时又有未保存改动的 ${nm(all[3])} 留下，换成关 ${nm(all[4])}`);
  // A tab this page unloaded after its window said clean can still go.
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 0, maxHidden: 12 })`);
  await until(`[...document.querySelectorAll('.code-frame[hidden]')].filter((w) => w.querySelector('iframe')?.src.includes('/vscode/')).map((w) => w.dataset.root).join() === ${JSON.stringify(all[12])}`, '隐藏的干净编辑器都卸载了，有未保存改动的留着');
  await showRoot(all[15]); await until(loaded(all[15]), '第 16 个目录打开了');
  tabs = await tabsNow();
  ok(!tabs.includes(all[3]) && tabs.includes(all[12]) && tabs.includes(all[13]) && notLoaded.every((r) => tabs.includes(r)), `本页卸载时确认过干净的 ${nm(all[3])} 被关，重载后没加载过的仍不动`);
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 3 })`);

  if (errors.length) throw new Error('页面错误：' + errors.slice(0, 3).join(' | '));
  console.log(`E2E（vscode ux）通过（${results.length} 项断言）`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  try { page.close(); } catch {}
  try { await chrome.close(); } catch {}
  mock.kill('SIGTERM');
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
  if (failed) process.exit(1);
}
