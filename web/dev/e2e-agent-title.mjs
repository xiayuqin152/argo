#!/usr/bin/env node
// End-to-end check of U137: one Agent title without a date, renamed only from
// the terminal tab, shared by the tab, sidebar and overview, persisted on the
// server, cleared back to the automatic title, IME-safe, and pushed to a second
// window; FT67-02 same-title suffixes in the sidebar and tabs; FT67-03
// 「用最近一条指令」 in the rename box. Runs against web/dev/mock.mjs in a
// private HOME and headless Chromium over CDP. Never touches a real Loom/Orca
// server or the user's configuration.
//
//   node web/dev/e2e-agent-title.mjs [--shots /tmp/loom-agent-title] [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage, connectNewPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-agent-title';
const W = 1440, H = 900;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-agent-title-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const api = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
const watch = (p, name) => {
  p.on('Runtime.exceptionThrown', (x) => errors.push(`${name} exception: ` + (x.exceptionDetails.exception?.description || x.exceptionDetails.text)));
  p.on('Runtime.consoleAPICalled', (x) => { if (x.type === 'error' || x.type === 'assert') errors.push(`${name} console.${x.type}: ` + x.args.map((a) => a.value ?? a.description).join(' ')); });
  p.on('Log.entryAdded', (x) => { if (x.entry.level === 'error') errors.push(`${name} log: ` + x.entry.text + ' ' + (x.entry.url || '')); });
};
async function prepare(p, name) {
  watch(p, name);
  await p.send('Runtime.enable');
  await p.send('Log.enable');
  await p.send('Page.enable');
  await p.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  await p.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; }` });
}
await prepare(page, 'page1');

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
let step = 0;
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 15000) {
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
const KEYS = { Enter: 13, Escape: 27 };
async function key(k) {
  const vk = KEYS[k] || k.toUpperCase().charCodeAt(0);
  const code = KEYS[k] ? k : 'Key' + k.toUpperCase();
  const text = k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  await sleep(120);
}
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;
const tabEl = (id) => q(`.tab[data-tab="tab-${id}"]`);
const tabLabel = (id) => q(`.tab[data-tab="tab-${id}"] .label`);
const renameInput = '.tab-rename';
async function click(expr) {
  const r = await ev(`(() => { const e = ${expr}; if (!e) throw new Error('missing click target'); e.scrollIntoView({block:'nearest'}); const b = e.getBoundingClientRect(); return {x:b.left + Math.min(b.width/2,40), y:b.top + b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await sleep(140);
}
async function dblclick(expr) {
  const r = await ev(`(() => { const e = ${expr}; if (!e) throw new Error('missing dblclick target'); e.scrollIntoView({block:'nearest'}); const b = e.getBoundingClientRect(); return {x:b.left + Math.min(b.width/2,40), y:b.top + b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  for (const count of [1, 2]) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: count });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: count });
  }
  await sleep(160);
}
async function rightClick(expr) {
  const r = await ev(`(() => { const e = ${expr}; if (!e) throw new Error('missing right-click target'); e.scrollIntoView({block:'nearest'}); const b = e.getBoundingClientRect(); return {x:b.left + Math.min(b.width/2,40), y:b.top + b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'right', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'right', clickCount: 1 });
  await sleep(250);
}
async function setRename(value) {
  await ev(`(() => { const i=document.querySelector('.tab-rename'); if(!i) throw new Error('rename input missing'); i.value=${JSON.stringify(value)}; i.dispatchEvent(new Event('input',{bubbles:true})); })()`);
}
const sidebarTitle = (term) => `document.querySelector('.agent-row[data-id="agent:${term}"] .nm.agent-title')?.textContent || ''`;
const paneLabel = (term) => `__loom.term.paneOf(${JSON.stringify(term)})?.label() || ''`;

let failed = null;
let page2 = null;
try {
  console.log('0. 准备：托管 Agent + 手动启动的 CLI');
  const { project, workspace } = await api('/api/projects', { name: 'title-project', path: roots.api });
  await api(`/api/projects/${project.id}/roots`, { path: roots.web });
  const ws = workspace.id;
  const managed = await api('/api/agents', { ws, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  await api(`/api/terminals/${managed.id}/input`, { data: '修复 | 登录失败\r' });
  const manual = await api('/api/terminals', { ws, cwd: roots.web, context: 'root:' + roots.web, command: ['/bin/bash'] });
  // A legacy CLI-native title keeps its old MMDD prefix on the server and must
  // lose it on display.
  await api(`/__mock/terminals/${manual.id}/foreground`, { process: 'claude', title: '1101 | 研究 | 原生标题' });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs.self', ${JSON.stringify(JSON.stringify(ws))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 2`, '侧栏显示两个 Agent');

  console.log('1. 自动标题去掉日期，标签与侧栏同名');
  await until(`(${sidebarTitle(managed.id)}) === '修复 | 登录失败' && (${sidebarTitle(manual.id)}) === '研究 | 原生标题'`, '原生标题推送已到达');
  ok(await ev(`(${sidebarTitle(managed.id)}) === '修复 | 登录失败'`), `托管 Agent 自动标题没有日期：${await ev(sidebarTitle(managed.id))}`);
  ok(await ev(`(${sidebarTitle(manual.id)}) === '研究 | 原生标题'`), `CLI 原生 MMDD 前缀显示时去掉：${await ev(sidebarTitle(manual.id))}`);
  ok(await ev(`(${paneLabel(managed.id)}) === (${sidebarTitle(managed.id)}) && (${paneLabel(manual.id)}) === (${sidebarTitle(manual.id)})`), '标签与侧栏使用同一字符串');

  console.log('2. 第二个窗口通过现有推送跟随');
  page2 = await connectNewPage(chrome.port, `${BASE}/?t=${info.token}`);
  await prepare(page2, 'page2');
  const ev2 = (js) => page2.evaluate(js);
  const until2 = async (js, msg, timeout = 15000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) {
      try { if (await ev2(js)) return true; } catch { /* loading */ }
      await sleep(100);
    }
    throw new Error(`等待超时（第二窗口）：${msg}`);
  };
  await until2(`document.documentElement.dataset.ready === '1' && document.querySelectorAll('#sidebar .agent-row').length === 2`, '第二窗口就绪');

  console.log('3. 托管 Agent：标签改名 → 侧栏、总览、第二窗口');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(managed.id)})`);
  await until(`${tabEl(managed.id)} && !!${tabLabel(managed.id)}`, '托管 Agent 标签');
  await dblclick(tabLabel(managed.id));
  await until(`!!${q(renameInput)} && document.activeElement === ${q(renameInput)}`, '标签原位改名输入框');
  await setRename('账单排查');
  await key('Enter');
  await until(`!${q(renameInput)}`, '托管 Agent 改名保存');
  await until(`(${sidebarTitle(managed.id)}) === '账单排查'`, '侧栏立即更新');
  ok(await ev(`(${paneLabel(managed.id)}) === '账单排查'`), '标签显示同一个名字');
  await ev(`(async () => (await import('/js/overview.js')).openOverview())()`);
  await until(`document.querySelector('.ov-card[data-run="${managed.agent.run}"] .ov-card-title')?.textContent === '账单排查'`, '总览显示同一个名字');
  await ev(`(async () => (await import('/js/overview.js')).closeOverview())()`);
  await until2(`document.querySelector('.agent-row[data-id="agent:${managed.id}"] .nm.agent-title')?.textContent === '账单排查'`, '第二窗口经推送更新');

  console.log('4. 手动启动的 CLI：标签改名 → 侧栏、第二窗口');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(manual.id)})`);
  await until(`${tabEl(manual.id)} && !!${tabLabel(manual.id)}`, 'CLI 标签');
  await dblclick(tabLabel(manual.id));
  await until(`!!${q(renameInput)}`, 'CLI 标签进入改名');
  await setRename('手动账单');
  await key('Enter');
  await until(`!${q(renameInput)}`, 'CLI 改名保存');
  await until(`(${sidebarTitle(manual.id)}) === '手动账单'`, 'CLI 改完侧栏立即更新');
  ok(await ev(`(${paneLabel(manual.id)}) === '手动账单'`), 'CLI 标签显示同一个名字');
  const saved = await apiGet(`/api/terminals/${manual.id}`);
  ok(saved.pinned === true && saved.title === '手动账单', '手动 CLI 名字存在服务端终端上');
  await until2(`document.querySelector('.agent-row[data-id="agent:${manual.id}"] .nm.agent-title')?.textContent === '手动账单'`, '第二窗口收到 CLI 改名推送');
  await shot('sidebar-and-tabs');

  console.log('5. Agent 行双击打开；工作区名称双击与菜单都可改名');
  await ev(`(async () => { (await import('/js/ui.js')).closeMenu?.(); })()`).catch(() => {});
  await dblclick(q(`.agent-row[data-id="agent:${managed.id}"]`));
  await sleep(200);
  ok(await ev(`!${q(renameInput)} && !${q('.ws-rename')}`), 'Agent 行双击不进入任何改名');
  await rightClick(q(`.agent-row[data-id="agent:${manual.id}"]`));
  ok(await ev(`!document.querySelector('.menu') || !document.body.innerText.includes('重命名工作区')`), 'Agent 行右键没有改名菜单');
  await key('Escape');
  await dblclick(q(`.ws-row[data-id="ws:${ws}"] .nm`));
  await sleep(200);
  await until(`!!${q('.ws-rename')}`, '工作区名双击进入原位改名');
  await key('Escape');
  await until(`!${q('.ws-rename')}`, '工作区名双击改名可取消');
  await click(q(`.ws-row[data-id="ws:${ws}"] .row-more`));
  await until(`!!document.querySelector('.menu')`, '工作区右键菜单');
  ok(await ev(`!!${byText('.menu [role=menuitem]', '重命名工作区…')}`), '工作区菜单仍保留「重命名工作区…」');
  await click(byText('.menu [role=menuitem]', '重命名工作区…'));
  await until(`!!${q('.ws-rename')}`, '菜单入口进入工作区改名');
  await key('Escape');
  await until(`!${q('.ws-rename')}`, '工作区改名可取消');

  console.log('6. 刷新页面后名字仍在');
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready === '1'`, '刷新后页面就绪');
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 2`, '刷新后侧栏 Agent');
  await until(`(${sidebarTitle(managed.id)}) === '账单排查' && (${sidebarTitle(manual.id)}) === '手动账单'`, '刷新后的托管与手动标题已到达');
  ok(await ev(`(${sidebarTitle(managed.id)}) === '账单排查' && (${sidebarTitle(manual.id)}) === '手动账单'`), '刷新后两个名字都还在');
  ok(await ev(`(${paneLabel(managed.id)}) === '账单排查' && (${paneLabel(manual.id)}) === '手动账单'`), '刷新后标签与侧栏仍同名');

  console.log('7. 清空名字回到自动标题');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(managed.id)})`);
  await dblclick(tabLabel(managed.id));
  await until(`!!${q(renameInput)}`, '托管 Agent 再次改名');
  await setRename('');
  await key('Enter');
  await until(`!${q(renameInput)}`, '托管 Agent 清空保存');
  await until(`(${sidebarTitle(managed.id)}) === '修复 | 登录失败'`, '托管 Agent 回到自动标题');
  ok(await ev(`(${paneLabel(managed.id)}) === '修复 | 登录失败'`), '清空后标签也是自动标题');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(manual.id)})`);
  await dblclick(tabLabel(manual.id));
  await until(`!!${q(renameInput)}`, 'CLI 再次改名');
  await setRename('');
  await key('Enter');
  await until(`!${q(renameInput)}`, 'CLI 清空保存');
  await until(`(${sidebarTitle(manual.id)}) === '研究 | 原生标题'`, 'CLI 回到原生自动标题');
  const cleared = await apiGet(`/api/terminals/${manual.id}`);
  ok(cleared.pinned === false && cleared.title !== '手动账单', '清空后服务端不再保留手动标题');

  console.log('8. 输入法组字时 Enter 选词不提前提交');
  await dblclick(tabLabel(manual.id));
  await until(`!!${q(renameInput)}`, 'IME 用例进入改名');
  await setRename('中文账单');
  await ev(`(() => { const i=document.querySelector('.tab-rename'); i.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true })); i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true })); })()`);
  // The IME confirm also emits the matching keyup; the carry that protects
  // WebKit's unmarked redispatch is released on the next frame after it.
  await ev(`(() => { const i=document.querySelector('.tab-rename'); i.dispatchEvent(new KeyboardEvent('keyup', { key: 'Process', keyCode: 229, isComposing: true, bubbles: true })); })()`);
  await sleep(250);
  ok(await ev(`!!${q(renameInput)} && ${q(renameInput)}.value === '中文账单'`), '组字中的 Enter 不提交');
  ok(await ev(`(${paneLabel(manual.id)}) === '研究 | 原生标题'`), '组字中名字未写回服务端');
  await ev(`(() => { const i=document.querySelector('.tab-rename'); i.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true })); })()`);
  await key('Enter');
  await until(`!${q(renameInput)}`, '组字结束后 Enter 保存');
  await until(`(${sidebarTitle(manual.id)}) === '中文账单'`, '组字结束后名字生效');
  await until2(`document.querySelector('.agent-row[data-id="agent:${manual.id}"] .nm.agent-title')?.textContent === '中文账单'`, '第二窗口收到 IME 改名推送');

  console.log('9. FT67-02：同一工作区同名 Agent 在侧栏与标签加区分后缀，存储的标题不变');
  // Both roots end in …/main, so the worktree says nothing and the CLI is the suffix.
  const twin = await api('/api/agents', { ws, cwd: roots.web, profile: 'codex', context: 'root:' + roots.web });
  await api(`/api/terminals/${twin.id}/input`, { data: '修复 | 登录失败\r' });
  const tagOf = (term) => `document.querySelector('.agent-row[data-id="agent:${term}"] .agent-title-tag')?.textContent || ''`;
  await until(`(${tagOf(managed.id)}) === '· Claude Code' && (${tagOf(twin.id)}) === '· Codex'`, '两个同名 Agent 的侧栏后缀');
  ok(await ev(`(${sidebarTitle(twin.id)}) === '修复 | 登录失败· Codex'`), '后缀接在原标题之后，标题文字不变');
  ok(await ev(`(${tagOf(manual.id)}) === ''`), '标题唯一的 Agent 不加后缀');
  ok(await ev(`(() => { const r = document.querySelector('.agent-row[data-id="agent:${twin.id}"]'); const t = r.querySelector('.agent-title-tag').getBoundingClientRect(); return t.width > 0 && t.right <= r.getBoundingClientRect().right; })()`), '侧栏默认宽度下后缀可见');
  // A terminal created from outside gets its tab when the page loads the list.
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready === '1' && document.querySelectorAll('#sidebar .agent-row').length === 3`, '刷新后三个 Agent');
  await until(`__loom.term.focusTerminal(${JSON.stringify(twin.id)}) !== false && !!${tabEl(twin.id)}`, '同名 Agent 的标签');
  await until(`${q(`.tab[data-tab="tab-${twin.id}"] .label-tag`)}?.textContent === '· Codex'`, '标签显示同一后缀');
  ok(await ev(`${tabEl(twin.id)}.getAttribute('aria-label').startsWith('修复 | 登录失败 · Codex')`), '标签读屏名带后缀');
  const cards = await apiGet(`/api/agents?ws=${ws}`);
  ok(cards.filter((c) => c.title === '修复 | 登录失败').length === 2, '服务端两个标题仍是原文');
  await shot('same-title-tags');

  console.log('10. FT67-03：复用会话派第二件活，标题不自动改；改名框给出「用最近一条指令」');
  const card = async () => (await apiGet(`/api/agents?ws=${ws}`)).find((c) => c.run === managed.agent.run);
  const poll = async (fn, msg) => { const t0 = Date.now(); while (!(await fn())) { if (Date.now() - t0 > 15000) throw new Error('等待超时：' + msg); await sleep(100); } };
  await api(`/api/terminals/${managed.id}/input`, { data: '是\r' }); // answers the first task's question
  await poll(async () => (await card())?.status === 'complete', '第一件活结束');
  await api(`/api/terminals/${managed.id}/input`, { data: '功能 | 导出账单\r' });
  await poll(async () => (await card())?.latestTitle === '功能 | 导出账单', '服务端给出最近一条指令的标题');
  await until(`__loom.app.agents.get(${JSON.stringify(managed.agent.run)})?.latestTitle === '功能 | 导出账单'`, '页面收到最近一条指令的标题');
  ok(await ev(`(${sidebarTitle(managed.id)}).startsWith('修复 | 登录失败')`), '标题不自动换成第二件活');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(managed.id)})`);
  await dblclick(tabLabel(managed.id));
  await until(`!!${q(renameInput)} && !!${q('.tab-rename-latest')}`, '改名框下方出现「用最近一条指令」');
  ok(await ev(`(() => { const i = ${q(renameInput)}.getBoundingClientRect(), b = ${q('.tab-rename-latest')}.getBoundingClientRect(); return b.top >= i.bottom && b.bottom <= innerHeight && b.width > 0; })()`), '按钮在改名框下方且可见（不被标签栏裁掉）');
  await shot('latest-offer');
  await key('ArrowDown');
  ok(await ev(`${q(renameInput)}.value === '功能 | 导出账单'`), '↓ 填入最近一条指令的标题');
  await key('Escape');
  await until(`!${q(renameInput)} && !${q('.tab-rename-latest')}`, 'Esc 取消，按钮随之消失');
  ok(await ev(`(${sidebarTitle(managed.id)}).startsWith('修复 | 登录失败')`), '取消后标题不变');
  // The session pane's 「重命名」 dialog offers the same title.
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(managed.agent.run)})`);
  await until(`!!document.querySelector('button[title="重命名这个 Agent"]')`, '会话信息的重命名按钮');
  await click(q('button[title="重命名这个 Agent"]'));
  await until(`!!${q('.prompt-suggest')}`, '重命名对话框给出「用最近一条指令」');
  await click(q('.prompt-suggest'));
  ok(await ev(`document.activeElement?.value === '功能 | 导出账单'`), '对话框里点按钮填入，焦点回到输入框');
  await key('Escape');
  await until(`!${q('.prompt-suggest')}`, '对话框取消');
  // FT130-03: a CLI with /rename gets 「同时让 CLI 记住这个名字」, off by default.
  await ev(`(() => { window.__renames = []; window.__plainFetch ??= window.fetch; window.fetch = (u, o) => { if (o?.method === 'PUT' && /\\/api\\/agents\\/[\\w-]+$/.test(String(u))) window.__renames.push(JSON.parse(o.body)); return window.__plainFetch(u, o); }; })()`);
  for (const [checked, title] of [[false, '修复 | 只在 Argo 里'], [true, '修复 | 让 CLI 也记住']]) {
    await click(q('button[title="重命名这个 Agent"]'));
    await until(`!!${q('.prompt-check input')}`, '重命名对话框有「同时让 CLI 记住这个名字」');
    ok(await ev(`${q('.prompt-check input')}.checked === false && ${q('.prompt-check')}.textContent === '同时让 CLI 记住这个名字'`), '选项默认不勾');
    await ev(`(() => { const d = document.querySelector('.dialog'); d.querySelector('input.text').value = ${JSON.stringify(title)}; if (${checked}) d.querySelector('.prompt-check input').click(); d.querySelector('footer .btn.primary').click(); })()`);
    await until(`window.__renames.length === ${checked ? 2 : 1}`, '改名请求发出');
  }
  const sent = await ev('window.__renames');
  ok(sent[0].native === undefined && sent[1].native === true && sent[1].title === '修复 | 让 CLI 也记住', `只有勾选时才请 Argo 发 /rename（${JSON.stringify(sent)}）`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已重命名；已发给 CLI'))`, '提示已发给 CLI');
  ok(true, '改名后提示「已重命名；已发给 CLI」');
  await ev(`window.fetch = window.__plainFetch`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(managed.id)})`);
  await until(`!!${tabLabel(managed.id)}`, '回到 Agent 标签');
  await dblclick(tabLabel(managed.id));
  await until(`!!${q('.tab-rename-latest')}`, '再次改名');
  await click(q('.tab-rename-latest'));
  ok(await ev(`!!${q(renameInput)} && document.activeElement === ${q(renameInput)} && ${q(renameInput)}.value === '功能 | 导出账单'`), '点按钮填入且改名框仍在、焦点不丢（不提前保存）');
  // A newer instruction arrives between filling and confirming: the offer
  // follows it, the user's draft does not change, Enter saves the draft.
  await api(`/api/terminals/${managed.id}/input`, { data: '是\r' });
  await poll(async () => (await card())?.status === 'complete', '第二件活结束');
  await api(`/api/terminals/${managed.id}/input`, { data: '文档 | 更新说明\r' });
  await until(`${q('.tab-rename-latest')}?.title === '文档 | 更新说明'`, '改名中收到更新的指令，按钮跟着变');
  ok(await ev(`!!${q(renameInput)} && ${q(renameInput)}.value === '功能 | 导出账单'`), '已填入的草稿不被新指令覆盖');
  await key('Enter');
  await until(`!${q(renameInput)} && (${sidebarTitle(managed.id)}).startsWith('功能 | 导出账单')`, '回车保存的是确认时的草稿');
  ok(await ev(`!${q('.tab-rename-latest')}`), '保存后按钮消失');

  ok(errors.length === 0, `无页面异常/console.error：${errors.join(' | ')}`);
  fs.writeFileSync(`${SHOTS}-assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} agent-title assertions; Chromium errors 0`);
} catch (e) {
  failed = e;
  console.error(e.stack);
  try {
    await shot('failure');
    fs.writeFileSync(`${SHOTS}-failure-dom.txt`, await ev('document.body.innerText'));
  } catch { /* ignore */ }
  process.exitCode = 1;
} finally {
  try { page2?.close(); } catch { /* ignore */ }
  try { page?.close(); } catch { /* ignore */ }
  try { await chrome?.close(); } catch { /* ignore */ }
  try { mock.kill('SIGTERM'); } catch { /* ignore */ }
  await sleep(300);
  fs.rmSync(home, { recursive: true, force: true });
  if (failed) console.error('FAILED:', failed.message);
}
