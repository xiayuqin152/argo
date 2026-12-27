#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// E2E for "fork an agent" (docs/api.md v1.20) against dev/mock.mjs in
// headless Chromium: the dialog (CLI groups, modes, placement, read-only),
// the pane button, the command palette, the drawer, where the new terminal
// goes, and forks as children of their source in the sidebar and the drawer.
// FT36-02: the same CLI with only the summary; FT34-01: a source whose CLI
// exited, and a history session's 「换 CLI 接着做…」. FT44-03: the composer's
// 「缓存已过期…会重读」 line beside the send button opens the summary fork.
// ⌃⌘F is not a fork shortcut any more: it belongs to the Mac menu's full
// screen (BH2-05), so pressing it must not open the dialog.
// Same rules as e2e.mjs: real key/mouse events, assertions on DOM, the mock's
// bridge log and terminal input, screenshots, and any Loom page exception or
// console.error fails the run.
//
//   node web/dev/e2e-fork.mjs [--shots /tmp/loom-fork] [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-fork';
const W = 1440, H = 900;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-fork-'));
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
async function key(k, { ctrl, meta, shift, alt } = {}) {
  const modifiers = (ctrl ? MODS.ctrl : 0) | (meta ? MODS.meta : 0) | (shift ? MODS.shift : 0) | (alt ? MODS.alt : 0);
  let code, keyName = k, vk;
  if (k === ' ') { code = 'Space'; vk = 32; }
  else if (/^[a-z]$/i.test(k)) { code = 'Key' + k.toUpperCase(); vk = k.toUpperCase().charCodeAt(0); keyName = shift ? k.toUpperCase() : k.toLowerCase(); }
  else { code = k; vk = KEYS[k]; }
  const text = !ctrl && !meta && !alt && keyName.length === 1 ? keyName : k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
}
const type = (s) => page.send('Input.insertText', { text: s });
// A real CJK candidate confirm: a marked keydown while composing, the commit,
// then the browser's final unmarked Enter (the WebKit ordering).
async function imeConfirm(preedit, committed) {
  await page.send('Input.imeSetComposition', { text: preedit, selectionStart: preedit.length, selectionEnd: preedit.length });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Process', code: 'Enter', windowsVirtualKeyCode: 229 });
  await page.send('Input.insertText', { text: committed });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
}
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
const ctxRow = (key) => `document.querySelector('.t-row[data-ctx=' + CSS.escape(${JSON.stringify(key)}) + ']')`;
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web, tools: 'root:' + roots.tools, task: 'task:feat-billing', container: 'root:' + roots.container, webWt: 'root:' + roots.webWt, apiWt: 'root:' + roots.apiWt };
let wsId;
const blog = async () => (await apiGet(`/__mock/bridge/log?ws=${wsId}`)).log;
// wait for a delivered bridge message (page → loomd) matching fn, after index `from`
const delivered = (from, fn, msg) => untilNode(async () => (await blog()).slice(from).find((m) => m.delivered && fn(m)), msg);
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
const inject = (msg) => apiPost('/__mock/bridge/inject', { ws: wsId, msg });
async function menuOn(key) {
  await click(ctxRow(key), { button: 'right' });
  await until(q('.menu'), '右键菜单打开');
  return ev(`[...document.querySelectorAll('.menu [role=menuitem]')].map((b) => b.textContent)`);
}

// the split node holding terminal `id` directly: {d, first: bool} or null
const splitOf = (id) => ev(`(() => {
  const tab = __loom.term.tabOfPane('terminal:' + ${JSON.stringify(id)});
  const walk = (n) => { if (!n || n.k) return null; for (const [x, first] of [[n.a, true], [n.b, false]]) { if (x.k === 'terminal' && x.id === ${JSON.stringify(id)}) return { d: n.d, first, other: n[first ? 'b' : 'a'] }; const r = walk(x); if (r) return r; } return null; };
  return tab ? { tab: tab.id, ...walk(tab.tree) } : null;
})()`);
const forkLog = async () => (await apiGet('/__mock/fork/log')).log;
const optgroups = () => ev(`[...document.querySelectorAll('#fork-cli optgroup')].map((g) => ({ label: g.label, opts: [...g.children].map((o) => ({ v: o.value, t: o.textContent, d: o.disabled })) }))`);
async function choose(sel, value) {
  await ev(`(() => { const s = document.querySelector(${JSON.stringify(sel)}); s.value = ${JSON.stringify(value)}; s.dispatchEvent(new Event('change')); })()`);
}

let failed = null;
try {
  console.log('0. 准备：svc-api 里一个正在工作的 Claude Agent');
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools]);
  wsId = ws.id;
  const srcT = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'claude', context: K.api, cols: 100, rows: 30 });
  const run = srcT.agent.run;
  await apiPost(`/api/terminals/${srcT.id}/input`, { data: '修复登录超时\r' });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.api)}`, '默认在 svc-api');
  const srcPane = `document.querySelector('.pane[data-term="${srcT.id}"]')`;
  await until(`${srcPane}?.querySelector('.fork-btn')`, 'Agent 窗格标题栏有「分叉」按钮');
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.title === '修复登录超时'`, '源 Agent 有任务标题');

  console.log('1. 标题栏「分叉」按钮 → 对话框：CLI 分组、模式标注、默认同源、注明上下文范围');
  // FT101-01: mycc's latest WebSearch calls ran no search (the profile record loomd serves).
  const listed = (await apiGet('/api/agents/profiles')).map((p) => (p.name === 'mycc' ? { ...p, webSearch: { recent: 4, empty: 3, unavailable: true } } : p));
  await ev(`__loom.app.profiles = ${JSON.stringify(listed)}`);
  await click(`${srcPane}.querySelector('.fork-btn')`);
  await until(q('.dialog #fork-prompt'), '分叉对话框打开');
  ok(await ev(`document.activeElement?.id === 'fork-prompt'`), '焦点在指令输入框');
  const groups = await optgroups();
  ok(groups.map((g) => g.label).join('/') === 'Claude 系/Codex 系/其他', '按 Claude 系 / Codex 系 / 其他 分组：' + groups.map((g) => `${g.label}(${g.opts.length})`).join('、'));
  ok(groups[0].opts.every((o) => o.t.includes('原生上下文')) && groups[1].opts.every((o) => o.t.includes('交接文本')) && groups[2].opts.every((o) => o.t.includes('交接文本')), '同引擎标「原生上下文」，跨引擎标「交接文本」');
  ok(groups[1].opts.some((o) => o.v === 'codex-alt') && groups[2].opts.map((o) => o.v).join() === 'traex,gemini' && groups[0].opts.some((o) => o.v === 'traexcc'), '列出全部 CLI：包装（traexcc）、codex-alt、其他引擎（traex、gemini）');
  ok(groups[0].opts.find((o) => o.v === 'altcc')?.d === true, '不可用的 CLI 列出但不可选');
  const kiro = groups[0].opts.find((o) => o.v === 'mycc');
  ok(kiro?.t.endsWith('· 联网搜索不可用（最近 3 次都没执行）') && !kiro.d && !groups[0].opts.find((o) => o.v === 'claude').t.includes('联网搜索'), `联网搜索不可用的 CLI 只加提示、仍可选（${kiro?.t}）`);
  ok(await ev(`document.getElementById('fork-cli').value === 'claude' && document.getElementById('fork-place').value === 'right'`), '默认 CLI 同源（claude），位置右侧拆分');
  ok(await ev(`document.querySelector('.dialog').textContent.includes('上下文截至最近一条完成的消息')`), '对话框注明「上下文截至最近一条完成的消息」');
  ok(await ev(`document.getElementById('fork-mode').dataset.mode === 'native'`), '模式说明：原生上下文');
  await choose('#fork-cli', 'codex');
  ok(await ev(`document.getElementById('fork-mode').dataset.mode === 'handoff' && document.getElementById('fork-mode').textContent.includes('交接文本')`), '改选 Codex → 说明变为交接文本');
  await shot('dialog');
  await key('Escape');
  await until(`!document.querySelector('.dialog')`, 'Esc 关闭对话框');
  ok((await forkLog()).length === 0, '取消不分叉');

  console.log('2. ⌃⌘F（非 Mac 为 Ctrl+Alt+F）不再分叉；标题栏按钮打开：多行指令 + CDP 模拟中文 IME 换行不提交，Mod+Enter 分叉 → 右侧拆分，焦点留在源');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(srcT.id)})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(srcT.id)}`, '焦点在源 Agent 终端');
  await key('f', { ctrl: true, alt: true });
  await sleep(150);
  ok(!(await ev(`!!document.querySelector('.dialog #fork-prompt')`)), 'Ctrl+Alt+F（Mac 的 ⌃⌘F，全屏键）不打开分叉对话框');
  await click(`${srcPane}.querySelector('.fork-btn')`);
  await until(q('.dialog #fork-prompt'), '标题栏「分叉」按钮打开分叉对话框');
  await type('第一行');
  await key('Enter');
  await until(`document.getElementById('fork-prompt').value === ${JSON.stringify('第一行\n')} && !!document.querySelector('.dialog')`, '普通 Enter 换行，不提交');
  ok((await forkLog()).length === 0, '普通 Enter 没有分叉');
  await type('第二行');
  await imeConfirm('zhongwen', '中文');
  await until(`document.querySelector('.dialog') !== null`, 'IME 确认 Enter 后对话框仍在');
  ok(await ev(`document.getElementById('fork-prompt').value === ${JSON.stringify('第一行\n第二行中文')}`), 'CDP 模拟 IME 候选确认只提交文字（insertText 绕过系统 IME 默认动作），不追加换行也不分叉');
  ok((await forkLog()).length === 0, 'IME Enter 没有分叉');
  await click(q('.dialog .fork-ro'));
  ok(await ev(`document.querySelector('.fork-ro input').checked`), '只读开关打开');
  await choose('#fork-cli', 'mycc');
  await ev(`document.getElementById('fork-prompt').focus()`);
  await key('Enter', { ctrl: true });
  await until(`!document.querySelector('.dialog')`, 'Mod+Enter 分叉，对话框关闭');
  let log = await untilNode(async () => { const l = await forkLog(); return l.length === 1 && l; }, 'mock 收到分叉');
  ok(log[0].mode === 'native' && log[0].cli === 'mycc' && log[0].placement === 'right' && log[0].source === run, `同引擎原生分叉：${log[0].cli}，${log[0].mode}`);
  ok(log[0].text === '只读调查，不修改文件。第一行\n第二行中文' && log[0].submit, '多行中文指令完整保留，只加只读前缀');
  const f1 = log[0].terminal;
  await until(`!!document.querySelector('.pane[data-term="${f1}"]')`, '新 Agent 窗格出现');
  let sp = await splitOf(f1);
  ok(sp?.d === 'h' && !sp.first && sp.other.id === srcT.id, '新终端在源 Agent 右侧拆分（同一标签）');
  ok(await ev(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(srcT.id)}`), '不抢焦点：焦点仍在源 Agent 终端');
  await untilNode(async () => (await inputLog(f1)).includes('\x1b[200~只读调查，不修改文件。第一行\n第二行中文\x1b[201~\r'), '就绪后指令以 bracketed paste 写入新 Agent 并回车');
  ok(!(await inputLog(srcT.id)).includes('看下日志') && !(await inputLog(srcT.id)).includes('第二行中文'), '源 Agent 没收到任何输入');
  await shot('split-right');

  console.log('3. 会话页：源 Agent 下列出「分叉自 <标题>」的子项');
  const f1run = log[0].run;
  const sourceTeam = `.agent-session-body[data-run="${run}"]`;
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  await until(`document.querySelector('${sourceTeam} .fork-sec [role=listitem]')`, '源 Agent 会话页列出一项分叉');
  ok((await ev(`document.querySelector('${sourceTeam} .fork-sec [role=listitem]').textContent`)).includes('分叉自 修复登录超时'), '子项显示「分叉自 修复登录超时」');
  ok(await ev(`(document.querySelector('${sourceTeam} .fork-sec [role=listitem]').getAttribute('aria-label') || document.querySelector('${sourceTeam} .fork-sec [role=listitem]').textContent).includes('分叉自 修复登录超时')`), '读屏可读出来源');
  await key('Escape');

  console.log('4. 命令面板：分叉到 Codex（交接文本），位置下方');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(srcT.id)})`);
  await key('p', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette input, .qp input, [role=combobox]')`, '命令面板打开');
  // The terminal focus request above and the palette open in the same task:
  // the deferred terminal callback must not steal the palette's focus.
  await sleep(80);
  ok(await ev(`!!document.activeElement?.closest?.('.palette') && document.activeElement?.getAttribute('role') === 'combobox'`), '命令面板打开后焦点留在搜索框');
  await imeConfirm('fencha', '分叉');
  await sleep(120);
  const paletteState = await ev(`JSON.stringify({ active: document.activeElement?.tagName + '.' + document.activeElement?.className, value: document.querySelector('.palette input, .qp input, [role=combobox]')?.value })`);
  ok(await ev(`(document.querySelector('.palette input, .qp input, [role=combobox]')?.value || '').endsWith('分叉')`), '命令面板输入中文，候选确认只提交文字 ' + paletteState);
  await until(byText('[role=option]', '分叉 Agent'), '命令面板里有「分叉 Agent…」');
  await click(byText('[role=option]', '分叉 Agent'));
  await until(q('.dialog #fork-prompt'), '命令面板打开分叉对话框');
  await type('检查错误处理');
  await choose('#fork-cli', 'codex');
  await choose('#fork-place', 'down');
  await click(byText('.dialog footer .btn', '分叉'));
  await until(`!document.querySelector('.dialog')`, '分叉后关闭');
  log = await untilNode(async () => { const l = await forkLog(); return l.length === 2 && l; }, '第二次分叉');
  ok(log[1].mode === 'handoff' && log[1].text.startsWith('以下是另一个 Agent 的工作上下文，以工作区现状为准。') && log[1].text.endsWith('用户的新指令：检查错误处理'), '跨引擎：交接文本开头说明 + 用户新指令');
  const f2 = log[1].terminal;
  await until(`!!document.querySelector('.pane[data-term="${f2}"]')`, 'Codex 窗格出现');
  sp = await splitOf(f2);
  ok(sp?.d === 'v' && !sp.first && sp.other.id === srcT.id, '新终端在源 Agent 下方拆分');
  await untilNode(async () => (await inputLog(f2)).includes('\x1b[200~以下是另一个 Agent'), '交接文本作为第一条消息写入');
  await shot('split-down');

  console.log('5. Agent 会话标签：分叉按钮、分叉列表；其他引擎（traex）放到新标签');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  const team1 = `.agent-session-body[data-run="${run}"]`;
  await until(`document.querySelector('${team1} .fork-drawer-btn')`, '会话标签里有「分叉…」');
  await until(`document.querySelectorAll('${team1} .fork-sec [role=listitem]').length === 2`, '会话标签列出 2 个分叉');
  ok(await ev(`[...document.querySelectorAll('${team1} .fork-sec [role=listitem] .sub')].every((x) => x.textContent === '分叉自 修复登录超时')`), '分叉项显示「分叉自 修复登录超时」');
  await shot('agent-session');
  const tabsBefore = await ev(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].tabs.length`);
  const activeBefore = await ev(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].active`);
  await click(q(`${team1} .fork-drawer-btn`));
  await until(q('.dialog #fork-prompt'), '会话标签打开分叉对话框');
  await choose('#fork-cli', 'traex');
  await choose('#fork-place', 'tab');
  ok(await ev(`document.getElementById('fork-mode').dataset.mode === 'handoff'`), '其他引擎只能交接文本');
  await click(byText('.dialog footer .btn', '分叉'));
  log = await untilNode(async () => { const l = await forkLog(); return l.length === 3 && l; }, '第三次分叉');
  ok(log[2].cli === 'traex' && log[2].mode === 'handoff' && log[2].submit && log[2].text.includes('从以上最新进展和当前工作区继续'), '没有新指令时，从最新状态继续原任务');
  await until(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].tabs.length === ${tabsBefore + 1}`, '放到新标签');
  ok(await ev(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].active === ${JSON.stringify(activeBefore)}`), '新标签不抢当前标签');
  await key('Escape');

  console.log('6. Agent 自己分叉（argo agent fork）：页面把它放到源 Agent 右侧');
  const self = await apiPost('/__mock/fork/self', { run, cli: 'claude', prompt: '自己分叉' });
  await until(`!!document.querySelector('.pane[data-term="${self.id}"]')`, '页面收到 Agent 事件后放置分叉', 8000);
  sp = await splitOf(self.id);
  ok(sp?.d === 'h' && !sp.first, '自分叉放在源 Agent 右侧拆分');

  console.log('7. 分叉的会话标签：「分叉自 <标题>」可回到源 Agent');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(f1run)})`);
  const forkTeam = `.agent-session-body[data-run="${f1run}"]`;
  await until(`document.querySelector('${forkTeam} .fork-src')?.textContent === '分叉自 修复登录超时'`, '分叉的会话标签显示来源');
  await click(q(`${forkTeam} .fork-src`));
  await until(`document.querySelectorAll('${sourceTeam} .fork-sec [role=listitem]').length === 4`, '点来源回到源 Agent 的会话标签（列出 4 个分叉）');
  await key('Escape');
  await shot('sidebar');

  console.log('8. 无障碍');
  // Hidden buttons (an unshown pane-trust mark) are not exposed to anyone.
  const unnamed = await ev(`[...document.querySelectorAll('button')].filter((b) => !b.closest('[hidden]') && !(b.getAttribute('aria-label') || b.textContent.trim() || b.title)).length`);
  ok(unnamed === 0, '所有按钮都有可读名称');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(srcT.id)})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(srcT.id)}`, '源 Agent 终端在前台');
  await page.evaluate(`import('/js/fork.js').then((m) => m.openForkDialog(${JSON.stringify(run)}))`, { await: false });
  await until(q('.dialog #fork-prompt'), '再次打开对话框');
  ok(await ev(`(() => { const d = document.querySelector('.dialog'); return d.getAttribute('role') === 'dialog' && d.getAttribute('aria-modal') === 'true' && [...d.querySelectorAll('textarea, select')].every((i) => i.labels?.length) && d.querySelector('.fork-ro input').getAttribute('role') === 'switch' && !!d.querySelector('.fork-ro input').getAttribute('aria-label'); })()`), '对话框 role=dialog + aria-modal；输入框与选择框都有 label；只读是带名称的 switch');
  await ev(`document.querySelector('.fork-ro input').focus()`);
  await key(' ');
  ok(await ev(`document.querySelector('.fork-ro input').checked`), '键盘空格切换只读');
  await key('Enter'); // back off: an unchanged dialog closes on Esc without 「放弃已填的内容？」
  ok(await ev(`!document.querySelector('.fork-ro input').checked && !!document.querySelector('.dialog')`), '回车也切换只读，不提交');
  ok(await ev(`(() => { const k = document.querySelector('.fork-ro .knob').getBoundingClientRect(); return k.width >= 24 && k.height >= 12; })()`), '开关仍画成开关（knob 有尺寸，不被表单 label 样式压成文字）');
  await shot('fork-ro-keys');
  await key('Escape');
  await until(`!document.querySelector('.dialog')`, 'Esc 关闭');
  await until(`document.activeElement === ${srcPane}.querySelector('.xterm-helper-textarea')`, '焦点回到打开对话框前的 Agent 终端输入');

  console.log('9. 草稿：只读开关一起保留，按源 Agent 区分（BG171-01）');
  const forkOf = (r) => page.evaluate(`import('/js/fork.js').then((m) => m.openForkDialog(${JSON.stringify(r)}))`, { await: false });
  await forkOf(run);
  await until(q('.dialog #fork-prompt'), 'A 的分叉对话框');
  await click(q('.dialog #fork-prompt'));
  await type('只看日志 *?[ 不改');
  await click(q('.dialog .fork-ro'));
  await key('Escape');
  await until(`[...document.querySelectorAll('#overlays .dialog h2')].some((h) => h.textContent === '放弃已填的内容？')`, '放弃确认');
  await click(`[...document.querySelectorAll('#overlays .dialog:last-child footer .btn')].find((b) => b.textContent === '放弃')`);
  await until(`!document.querySelector('#overlays .dialog')`, '放弃后关闭');
  await forkOf(f1run);
  await until(q('.dialog #fork-prompt'), 'B 的分叉对话框');
  ok(!(await ev(`!!document.querySelector('.dialog .draft-restore')`)), 'B 的分叉不提示恢复 A 的草稿');
  await key('Escape');
  await until(`!document.querySelector('#overlays .dialog')`, 'B 关闭');
  await forkOf(run);
  await until(q('.dialog .draft-restore .btn'), 'A 再打开：恢复入口');
  ok(await ev(`!document.querySelector('.dialog .fork-ro input').checked`), '恢复前只读是关的（不自动填回）');
  await click(q('.dialog .draft-restore .btn'));
  await shot('fork-draft-restored');
  ok(await ev(`document.getElementById('fork-prompt').value === '只看日志 *?[ 不改' && document.querySelector('.dialog .fork-ro input').checked && !document.querySelector('.dialog .draft-restore')`), '指令和只读开关都恢复，没有「行已不存在」提示');
  const before9 = (await forkLog()).length;
  await ev(`document.getElementById('fork-prompt').focus()`);
  await key('Enter', { ctrl: true });
  log = await untilNode(async () => { const l = await forkLog(); return l.length === before9 + 1 && l; }, 'mock 收到恢复后的分叉');
  ok(log.at(-1).text === '只读调查，不修改文件。只看日志 *?[ 不改' && log.at(-1).source === run, `恢复的只读真的生效：带只读前缀（${log.at(-1).text}）`);

  console.log('10. 同一个 CLI：选「聚焦交接（新会话）」');
  const openFor = async (r) => { await page.evaluate(`import('/js/fork.js').then((m) => m.openForkDialog(${JSON.stringify(r)}))`, { await: false }); await until(q('.dialog #fork-prompt'), '分叉对话框打开'); };
  await openFor(run);
  ok(await ev(`document.querySelectorAll('.fork-ctx input[type=radio]').length === 2 && document.querySelector('.fork-ctx input[value=native]').checked && !document.querySelector('.fork-ctx').hidden`), '同引擎有两档上下文，默认带完整上下文');
  await choose('#fork-cli', 'codex');
  ok(await ev(`document.querySelector('.fork-ctx').hidden`), '跨引擎不显示上下文两档');
  await choose('#fork-cli', 'claude');
  await click(q('.fork-ctx input[value=handoff]'));
  ok(await ev(`document.getElementById('fork-mode').dataset.mode === 'handoff' && document.getElementById('fork-mode').textContent.includes('原会话记录按需读取')`), '说明改为新会话 + 原记录按需读取');
  await shot('slim');
  const forkAfter = async (msg) => { const n = (await forkLog()).length; await click(byText('.dialog footer .btn', '分叉')); return (await untilNode(async () => { const l = await forkLog(); return l.length === n + 1 && l; }, msg)).at(-1); };
  let flast = await forkAfter('精简分叉');
  ok(flast.cli === 'claude' && flast.mode === 'handoff' && flast.text.startsWith('以下是另一个 Agent 的工作上下文'), '同 CLI 走交接文本（mode=handoff）');

  console.log('11. FT34-01 源 Agent 的 CLI 已退出：照样能分叉');
  await apiPost(`/__mock/terminals/${srcT.id}/exit`, {});
  await until(`__loom.term.paneOf(${JSON.stringify(srcT.id)})?.info?.alive === false`, '页面知道源终端已退出');
  await openFor(run);
  ok(await ev(`document.querySelector('.fork-exited')?.textContent.includes('CLI 已退出')`), '对话框注明源 CLI 已退出、交接来自记录');
  await choose('#fork-cli', 'codex');
  flast = await forkAfter('退出后的分叉');
  ok(flast.mode === 'handoff' && flast.text.includes('原会话仅供只读参考') && !flast.text.includes('## 终端最后'), '退出后跨引擎交接继续引用原记录，不重复粘贴终端');

  console.log('12. 历史会话「换 CLI 接着做…」');
  await apiPost('/__mock/sessions', [{ engine: 'claude', id: 'sess-1', title: '修复登录超时（历史）', cwd: roots.api, context: K.api, updated: new Date().toISOString(), messages: 4 }]);
  await page.evaluate(`import('/js/sessions.js').then((m) => m.openSessions())`, { await: false });
  await until(`!!document.querySelector('.ahp-row[data-session="sess-1"]')`, '历史面板列出原会话');
  await click(`document.querySelector('.ahp-manage')`);
  await until(`!!document.querySelector('.vault-row[data-session="sess-1"]')`, '整页会话库列出原会话');
  await click(`document.querySelector('.vault-row[data-session="sess-1"]')`);
  await until(`document.querySelector('.vault-details h3')?.textContent === '修复登录超时（历史）'`, '会话详情');
  await click(byText('.vault-details button', '更多操作'));
  const handBtn = byText('.menu [role=menuitem]', '换 CLI 接着做…');
  await until(handBtn, '会话操作有「换 CLI 接着做…」');
  await click(handBtn);
  await until(`document.querySelectorAll('.dialog').length === 1 && document.querySelector('#fork-cli')`, '历史标签打开分叉对话框');
  const forkDlg = `document.querySelector('#fork-cli').closest('.dialog')`;
  ok(await ev(`document.getElementById('fork-cli').value === 'codex' && !document.getElementById('fork-place') && ${forkDlg}.querySelector('h2').textContent.includes('换 CLI 接着做')`), '默认另一个引擎的 CLI（codex），没有位置选项，标题「换 CLI 接着做」');
  await click(q('#fork-prompt'));
  await type('从历史接着做');
  await click(`[...${forkDlg}.querySelectorAll('footer .btn')].find((b) => b.textContent === '分叉')`);
  ok((await apiGet('/__mock/sessions/log')).log.some((x) => x.action === 'preview' && x.id === 'sess-1' && x.engine === 'claude' && x.ws === wsId), '会话交接也先预览交接内容');
  const slog = await untilNode(async () => { const l = (await apiGet('/__mock/sessions/log')).log.filter((x) => x.action === 'fork'); return l.length === 1 && l; }, '会话交接请求');
  ok(slog[0].action === 'fork' && slog[0].id === 'sess-1' && slog[0].profile === 'codex' && slog[0].prompt === '从历史接着做' && slog[0].engine === 'claude' && slog[0].ws === wsId, '请求带上 CLI、指令和会话引擎');
  await until(`!document.querySelector('.dialog')`, '成功后分叉对话框关闭');
  await until(`!!document.querySelector('.pane[data-term="${slog[0].terminal}"]')`, '新终端出现在页面');

  console.log('13. 无保存记录时，明确提示有限终端片段并禁用完整模式');
  await openFor((await forkLog()).find((x) => x.cli === 'traex').run);
  await choose('#fork-cli', 'codex');
  await until(`document.querySelector('.fork-context-hint').textContent.includes('未找到已保存的会话记录')`, '无 session 的说明已加载');
  ok(await ev(`document.querySelector('input[name="fork-handoff-context"][value=focused]').checked && document.querySelector('input[name="fork-handoff-context"][value=full]').disabled`), '无保存记录只能聚焦交接');
  ok(await ev(`document.querySelector('.fork-pv-text').textContent.includes('仅提供有界片段')`), '终端片段明确标记来源');
  await key('Escape');
  await until(`!document.querySelector('.dialog')`, '关闭无记录的交接预览');

  console.log('13b. 聚焦交接默认按需读原 session；完整模式预览和实际发送一致');
  const src2 = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'claude', context: K.api, cols: 100, rows: 30 });
  const run2 = src2.agent.run;
  await until(`__loom.app.agents.has(${JSON.stringify(run2)})`, '新的源 Agent 在页面上');
  await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(src2)}, { focus: false })`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(src2.id)})`, '新的源 Agent 有窗格');
  await openFor(run2);
  await choose('#fork-cli', 'codex');
  await until(`/交接内容（约 [\\d,]+ 字）/.test(document.querySelector('.fork-preview summary')?.textContent || '') && !document.querySelector('.fork-preview').hidden`, '预览摘要显示字数');
  await click(q('.fork-preview summary'));
  ok(await ev(`document.querySelector('input[name="fork-handoff-context"][value=focused]').checked && !document.querySelector('input[name="fork-handoff-context"][value=full]').disabled && !document.querySelector('.fork-pv-start')`), '默认聚焦交接，原 session 可读时允许完整模式，不再按轮数拼对话');
  ok(await ev(`document.querySelector('.fork-pv-text').textContent.includes('/mock/sessions/') && document.querySelector('.fork-pv-text').textContent.includes('按需读取') && !document.querySelector('.fork-pv-text').textContent.includes('## 终端最后')`), '默认预览引用原记录路径，不带终端输出');
  ok(await ev(`!document.querySelector('.fork-hand').hidden && document.querySelector('.fork-hand input[value=keep]').checked`), '交接后原 Agent 默认保持不动');
  await click(q('input[name="fork-handoff-context"][value=full]'));
  await until(`document.querySelector('.fork-pv-text').textContent.includes('先读取完整的原会话记录')`, '完整模式预览由服务端重新生成');
  await ev(`document.querySelector('.fork-ro').click()`);
  ok(await ev(`document.querySelector('.fork-hand').hidden`), '只读分叉不提供「标为已交接」');
  await ev(`document.querySelector('.fork-ro').click()`);
  await click(q('.fork-hand input[value=handed]'));
  await shot('preview');
  const shaped = await forkAfter('带预览选择的分叉');
  ok(JSON.stringify(shaped.handoff) === '{"context":"full"}' && shaped.handOff && shaped.text.includes('先读取完整的原会话记录') && !shaped.text.includes('## 终端最后') && shaped.handedOff, '完整模式和主动选择的交接标记传入真实请求，与预览一致');

  console.log('14. FT34-04 已交接的源 Agent：侧栏灰显、窗格头提示、发消息前确认');
  const row2 = `document.querySelector('[data-id="agent:${src2.id}"]')`;
  await until(`(${row2})?.classList.contains('handed') && (${row2}).title.includes('已交接给 codex') && (${row2}).getAttribute('aria-label').includes('已交接给 codex')`, '侧栏行灰显并写「已交接给 codex」');
  const focusSrc2 = async () => {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(src2.id)})`);
    await until(`document.activeElement?.classList.contains('xterm-helper-textarea') && document.activeElement.closest('.pane')?.dataset.term === ${JSON.stringify(src2.id)}`, '源 Agent 终端有焦点');
  };
  await focusSrc2();
  await until(`__loom.term.paneOf(${JSON.stringify(src2.id)}).tagEl.textContent.startsWith('已交接给 codex')`, '窗格头写已交接');
  await shot('handed');
  await type('zz1');
  await until(byText('.dialog footer .btn', '仍要发送'), '在终端里输入先弹确认');
  await click(byText('.dialog footer .btn', '取消'));
  await sleep(300);
  ok(!(await inputLog(src2.id)).includes('zz1'), '取消后输入不发给源 Agent');
  await focusSrc2();
  await type('zz2');
  await until(byText('.dialog footer .btn', '仍要发送'), '再次输入再确认');
  await click(byText('.dialog footer .btn', '仍要发送'));
  await untilNode(async () => (await inputLog(src2.id)).includes('zz2'), '确认后输入送达');
  ok((await apiGet('/__mock/fork/handed')).log.some((x) => x.run === run2 && x.action === 'DELETE'), '确认即收回「已交接」');
  await until(`!(${row2})?.classList.contains('handed') && !__loom.app.agents.get(${JSON.stringify(run2)}).handedTo`, '侧栏恢复正常');
  await fetch(`${BASE}/api/agents/${run2}/handed`, { method: 'PUT', headers: AUTH, body: JSON.stringify({ run: shaped.run }) });
  await until(`!!__loom.app.agents.get(${JSON.stringify(run2)})?.handedTo`, '重新标为已交接');
  const sent = page.evaluate(`import('/js/delivery.js').then((m) => m.deliver({ run: ${JSON.stringify(run2)}, text: 'yy-composer', submit: true })).then((r) => r.ok)`);
  await until(byText('.dialog footer .btn', '仍要发送'), '「发给 Agent」也先确认');
  await click(byText('.dialog footer .btn', '取消'));
  ok((await sent) === false && !(await inputLog(src2.id)).includes('yy-composer'), '取消后消息不发送、不排队');

  console.log('15. FT21-02 自动续跑停下：toast、出错条、通知动作都能「换 CLI 接着做…」');
  const src3 = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'claude', context: K.api, cols: 100, rows: 30 });
  const run3 = src3.agent.run;
  await until(`__loom.app.agents.has(${JSON.stringify(run3)})`, '第三个源 Agent 在页面上');
  await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(src3)}, { focus: false })`);
  // loomd's own automatic 「续跑」 stopped on this error (FT154-01).
  await apiPost(`/__mock/agents/${run3}/state`, { state: 'error', upstream: true, continueError: { status: 'stopped', reason: '已连续自动续跑 3 次仍失败，已停止，请手动处理' } });
  const switchToast = `[...document.querySelectorAll('.toast')].find((t) => t.textContent.includes('已停止'))?.querySelector('.toast-action')`;
  await until(`(${switchToast})?.textContent === '换 CLI 接着做…'`, '停止的 toast 带「换 CLI 接着做…」');
  const handoffPicked = `document.querySelector('.dialog #fork-prompt') && document.querySelector('.fork-ctx input[value=handoff]')?.checked && document.getElementById('fork-mode').dataset.mode === 'handoff'`;
  await click(switchToast);
  await until(handoffPicked, 'toast 打开分叉对话框并预选交接摘要');
  await shot('switch-cli');
  await key('Escape');
  await until(`!document.querySelector('.dialog #fork-prompt')`, '关闭分叉对话框');
  if (await ev(`!!document.querySelector('.dialog')`)) await key('Escape');
  await until(`!document.querySelector('.dialog')`, '关闭对话框');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run3)})`);
  const team3 = `.agent-session-body[data-run="${run3}"]`;
  await until(`[...document.querySelectorAll('${team3} .dr-resume .btn')].map((b) => b.textContent).join('|') === '续跑|换 CLI 接着做…'`, '出错条有「续跑」和「换 CLI 接着做…」');
  await apiPost(`/__mock/terminals/${src3.id}/exit`, {});
  await until(`[...document.querySelectorAll('${team3} .dr-resume .btn')].map((b) => b.textContent).join('|') === '换 CLI 接着做…'`, 'CLI 退出后只剩「换 CLI 接着做…」');
  await click(byText(`${team3} .dr-resume .btn`, '换 CLI 接着做…'));
  await until(handoffPicked, '出错条打开分叉对话框并预选交接摘要');
  await key('Escape');
  await until(`!document.querySelector('.dialog #fork-prompt')`, '关闭分叉对话框');
  await key('Escape');
  await until(`!document.querySelector('.dialog')`, '关闭会话信息对话框');
  const t3 = await apiGet(`/api/terminals/${src3.id}`);
  ok(await ev(`window.loom.attention({ hostID: __loom.activeHostID(), ws: ${JSON.stringify(wsId)}, run: ${JSON.stringify(run3)}, terminal: ${JSON.stringify(src3.id)}, action: 'fork' })`) === true && !!t3, '通知动作（action fork）定位后返回');
  await until(handoffPicked, '通知动作打开分叉对话框并预选交接摘要');
  await key('Escape');
  await until(`!document.querySelector('.dialog #fork-prompt')`, '关闭分叉对话框');
  if (await ev(`!!document.querySelector('.dialog')`)) await key('Escape');
  await until(`!document.querySelector('.dialog')`, '关闭对话框');

  console.log('16. FT44-03 缓存过期的长上下文：发送按钮旁一行提示，每次闲置一次，可「精简重开…」');
  const src4 = await apiPost('/api/agents', { ws: wsId, cwd: roots.api, profile: 'claude', context: K.api, cols: 100, rows: 30 });
  const run4 = src4.agent.run;
  await until(`__loom.app.agents.has(${JSON.stringify(run4)})`, '第四个源 Agent 在页面上');
  await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(src4)}, { focus: false })`);
  await apiPost(`/__mock/agents/${run4}/usage`, { context: 480_000, window: 1_000_000 });
  await apiPost(`/__mock/agents/${run4}/cache`, { cache: { warm: false, observed: true, hitRatio: 0.9, expiresAt: new Date(Date.now() - 20 * 60_000).toISOString() } });
  await apiPost(`/__mock/agents/${run4}/state`, { state: 'done' });
  await until(`__loom.term.focusTerminal(${JSON.stringify(src4.id)})`, '切到第四个 Agent 的终端');
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(src4.id)}, true))`);
  const composer4 = `__loom.term.paneOf(${JSON.stringify(src4.id)}).el.querySelector('.dq-composer')`;
  const coldLine = `(() => { const c = ${composer4}?.querySelector('.dq-cold'); return c && !c.hidden ? c.textContent : ''; })()`;
  await until(`${coldLine} === '缓存已过期，这条消息会重读约 48万 上下文 · 精简重开…'`, '发送按钮旁出现提示，数字来自上下文占用');
  ok(await ev(`(() => { const c = ${composer4}.querySelector('.dq-cold'), b = ${composer4}.querySelector('.dq-send'); const r = c.getBoundingClientRect(), s = b.getBoundingClientRect();
    return c.checkVisibility() && c.parentElement === b.parentElement && r.right <= s.left && s.left - r.right < 80 && Math.abs(r.top + r.height / 2 - (s.top + s.height / 2)) < 4 && !document.querySelector('.dialog'); })()`), '提示在发送按钮左边同一行，不弹窗');
  await shot('cold-send');
  // Shown, then the Agent starts working before the user sends.
  await apiPost(`/__mock/agents/${run4}/state`, { state: 'working' });
  await until(`${coldLine} === ''`, 'Agent 变 working：提示收起');
  await ev(`(() => { const t = ${composer4}.querySelector('.dq-input'); t.focus(); t.value = 'cold-1'; t.dispatchEvent(new Event('input')); })()`);
  await click(`${composer4}.querySelector('.dq-send')`);
  await until(`/已排队|已送达|已插话/.test(${composer4}.querySelector('.dq-status').textContent)`, '发送照常进行，不被拦截');
  ok(true, '发送照常：' + await ev(`${composer4}.querySelector('.dq-status').textContent`));
  // A new idle stint: said again; a send uses it up for that stint.
  await apiPost(`/__mock/agents/${run4}/state`, { state: 'done' });
  await until(`${coldLine}.startsWith('缓存已过期')`, '新一次闲置：再提示一次');
  await ev(`(() => { const t = ${composer4}.querySelector('.dq-input'); t.focus(); t.value = 'cold-2'; t.dispatchEvent(new Event('input')); })()`);
  await click(`${composer4}.querySelector('.dq-send')`);
  await untilNode(async () => (await inputLog(src4.id)).includes('cold-2'), '提示在时发送照常送达');
  await apiPost(`/__mock/agents/${run4}/usage`, { context: 490_000 }); // the card changes, the stint does not
  await sleep(500);
  ok(await ev(coldLine) === '', '同一次闲置发过一次后不再提示');
  await apiPost(`/__mock/agents/${run4}/state`, { state: 'working' });
  await apiPost(`/__mock/agents/${run4}/state`, { state: 'done' });
  await until(`${coldLine}.startsWith('缓存已过期')`, '又一次闲置：再提示');
  await click(`${composer4}.querySelector('.dq-cold-slim')`);
  await until(handoffPicked, '「精简重开…」打开分叉对话框并预选交接摘要');
  ok(await ev(coldLine) === '', '点过「精简重开…」后这次闲置不再提示');
  await key('Escape');
  await until(`!document.querySelector('.dialog')`, '关闭对话框');
  // FT149-03: 会话信息 says what the latest resume re-cached (loomd's usage.recache).
  await apiPost(`/__mock/agents/${run4}/usage`, { recache: { at: new Date().toISOString(), idleSeconds: 7205, tokens: 480240, expired: true, usd: 1.8009 } });
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run4)})`);
  await until(`[...document.querySelectorAll('.agent-session-body[data-run="${run4}"] .dr-usage .ur')].some((r) => r.textContent === '恢复这次恢复约需重新缓存 48万 token（闲置 2 小时，约 $1.80）')`, '会话信息写明这次恢复约需重新缓存多少');
  ok(true, '会话信息：这次恢复约需重新缓存 48万 token（闲置 2 小时，约 $1.80）');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors.filter((e) => !(/status of 404/.test(e) && /\/api\/stat\?/.test(e)));
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（分叉）失败' : `E2E（分叉）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
