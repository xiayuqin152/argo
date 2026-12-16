#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// End-to-end check of the unified sidebar, the in-tab Agent session
// views (live team only; no fourth column and no history transcript), inline tab rename focus semantics
// and the full-page settings module. Runs against web/dev/mock.mjs in
// headless Chromium over CDP with a throwaway HOME, random port and fake CLIs.
// Never touches a real Loom/Orca server or the user's configuration.
//
//   node web/dev/e2e-orca-sidebar.mjs [--shots /tmp/loom-orca-sidebar] [--keep]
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
const SHOTS = opt('--shots') || '/tmp/loom-orca-sidebar';
const W = 1440, H = 900;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-orca-sidebar-home-'));
const roots = seed(home);
// A second workspace with more than the fold threshold, to verify the real count.
const manyDirs = Array.from({ length: 10 }, (_, i) => path.join(home, 'many', `repo${i}`));
for (const d of manyDirs) fs.mkdirSync(d, { recursive: true });
const reportPath = path.join(roots.web, 'report.md');
fs.writeFileSync(reportPath, '# report\n\nagent artifact\n');
fs.mkdirSync(path.join(roots.web, 'images'), { recursive: true });
const pngBytes = Buffer.from('89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d4944415478da63f8ffff3f0005fe02fea7d6a4d60000000049454e44ae426082', 'hex');
fs.writeFileSync(path.join(roots.web, 'images', 'shot.png'), pngBytes);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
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
await page.send('Network.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
try { await page.send('Emulation.setEmulatedMedia', { features: [{ name: 'hover', value: 'hover' }, { name: 'pointer', value: 'fine' }] }); } catch { /* older headless: media emulation is unavailable */ }
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { localStorage.setItem('argo.sidebar.style', 'classic'); window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; }` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js, options) => page.evaluate(js, options);
let step = 0;
const results = [];
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push('✓ ' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 12000) {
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
}
const KEYS = { Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, ArrowLeft: 37, ArrowRight: 39 };
async function key(k, { ctrl = false } = {}) {
  const vk = KEYS[k] || k.toUpperCase().charCodeAt(0);
  const code = KEYS[k] ? k : 'Key' + k.toUpperCase();
  const text = !ctrl && k.length === 1 ? k : k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: ctrl ? 2 : 0, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: ctrl ? 2 : 0 });
  await sleep(120);
}
const type = async (s) => { await page.send('Input.insertText', { text: s }); await sleep(80); };
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;
async function clickAt(selector, dx = null) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return {x: b.left + ${dx === null ? 'Math.min(b.width/2, 40)' : dx}, y: b.top + b.height/2}; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await sleep(160);
}
const click = (selector) => clickAt(selector);
async function dblclick(selector) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return {x: b.left + Math.min(b.width/2, 40), y: b.top + b.height/2}; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  for (const count of [1, 2]) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: count });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: count });
  }
  await sleep(160);
}
async function focusAgent(run) {
  await ev(`(async()=> (await import('/js/overview.js')).openOverview())()`);
  const card = `document.querySelector('.ov-card[data-run="${run}"]')`;
  await until(`!!${card}`, '总览 Agent 入口');
  // A fresh overview paints its cached order first. Focus the exact card
  // and use its keyboard action so a resort can't aim at a different run.
  await ev(`${card}.focus()`);
  await until(`document.activeElement === ${card}`, '总览目标卡片获得焦点');
  await key('Enter');
  await until(`document.querySelector('#overview').hidden`, '总览选择后关闭');
}
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web, tools: 'root:' + roots.tools, task: 'task:feat-billing', container: 'root:' + roots.container };
const tabEl = (id) => `document.querySelector(${JSON.stringify(`.tab[data-tab="tab-${id}"]`)})`;
const tabLabel = (id) => q(`.tab[data-tab="tab-${id}"] .label`);
const renameInput = '.tab-rename';
let failed = null;
let wsId;
try {
  console.log('1. Project → Workspace 主导航与按需目录');
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools]);
  wsId = ws.id;
  await apiPost(`/api/workspaces/${ws.id}`, { focus: [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools] }, 'PUT');
  const many = await createProjectFixture(apiPost, 'many', manyDirs);
  await apiPost(`/api/workspaces/${many.id}`, { focus: manyDirs }, 'PUT');
  const twin = await createProjectFixture(apiPost, 'twin', [roots.api, roots.web]);
  await apiPost(`/api/workspaces/${twin.id}`, { focus: [roots.api, roots.web] }, 'PUT');
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  ok(await ev(`document.querySelector('.sb-head .sb-title')?.textContent === '项目' && document.querySelectorAll('.project-row').length === 3`), '项目标题下列出三个项目');
  ok(await ev(`document.querySelectorAll('#sidebar .project-row').length===3 && document.querySelectorAll('#sidebar .ws-row').length===3 && !document.querySelector('#sidebar [data-ctx]')`), '主侧栏只有 Project → Workspace，不展开 roots/tasks');
  ok(await ev(`(() => {
    const p = document.querySelector('.project-row'), style = getComputedStyle(p);
    return !document.querySelector('#sidebar[data-sidebar-style], .sb-style-toggle, .project-ico')
      && parseFloat(style.fontSize) > parseFloat(getComputedStyle(document.querySelector('.ws-row .nm')).fontSize)
      && parseFloat(style.fontWeight) >= 600 && p.getBoundingClientRect().height >= 28
      && getComputedStyle(p.querySelector('.tw')).opacity === '1';
  })()`), '旧侧栏偏好自动进入统一布局，项目名单行显示');
  await ev(`document.querySelector('.col-sash[aria-label^="调整侧栏"]').focus()`);
  await key('ArrowRight');
  const sharedSidebarWidth = await ev(`document.querySelector('#sidebar').getBoundingClientRect().width`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(many.id)})`);
  await ev(`__loom.app.ui.sizes.sidebar=448; import('/js/state.js').then(m=>m.saveUiNow())`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(many.id)})`);
  ok(await ev(`document.querySelector('#sidebar').getBoundingClientRect().width===${sharedSidebarWidth}`), '不同工作区的旧宽度不会改变全局侧栏宽度');
  await ev(`document.documentElement.dataset.ready='0'`);
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready==='1' && __loom.app.wsId===${JSON.stringify(many.id)} && !!document.querySelector('#sidebar')`, '重载恢复工作区');
  ok(await ev(`document.querySelector('#sidebar').getBoundingClientRect().width===${sharedSidebarWidth}`), '侧栏宽度重载后保持，独立于工作区布局');
  // A second window of the same origin: a width it changes reaches this window
  // through the storage event and is redrawn at once; a settings save here
  // afterwards writes only its own field, so the shared width stays.
  const page2 = await connectNewPage(chrome.port, `${BASE}/?t=${encodeURIComponent(info.token)}`);
  await page2.send('Runtime.enable');
  await page2.send('Page.enable');
  await page2.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  const ev2 = (js) => page2.evaluate(js);
  const until2 = async (js, msg, timeout = 15000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev2(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时（第二窗口）：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  await until2(`document.documentElement.dataset.ready === '1' && !!document.querySelector('#sidebar')`, '第二窗口就绪');
  ok(await ev2(`document.querySelector('#sidebar').getBoundingClientRect().width === ${sharedSidebarWidth}`), '第二窗口打开时就是同一全局宽度');
  await ev2(`document.querySelector('.col-sash[aria-label^="调整侧栏"]').dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }))`);
  const widenedSidebar = sharedSidebarWidth + 16;
  await until(`document.querySelector('#sidebar').getBoundingClientRect().width === ${widenedSidebar}`, '另一窗口加宽后本窗口立即重绘');
  ok(true, '另一窗口改宽度：本窗口经 storage 事件立即重绘');
  await ev(`__loom.app.settings.termFont = 15; import('/js/state.js').then((m) => m.saveSettings())`);
  await ev(`document.documentElement.dataset.ready='0'`);
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready === '1' && !!document.querySelector('#sidebar')`, '本窗口重载');
  ok(await ev(`document.querySelector('#sidebar').getBoundingClientRect().width === ${widenedSidebar}`), '保存其他设置没有回滚全局侧栏宽度');
  ok(await ev2(`document.querySelector('#sidebar').getBoundingClientRect().width === ${widenedSidebar}`), '第二窗口的宽度也还在');
  page2.close();
  await shot('sidebar-cross-window');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').focus()`);
  await key('Enter');
  ok(await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').getAttribute('aria-expanded')==='false' && __loom.app.wsId===${JSON.stringify(wsId)}`), 'Project Enter 只折叠、不切换 Workspace');
  await key('ArrowRight'); await key('ArrowDown'); await key('Enter');
  await ev(`__loom.sidebar.openDirectories(__loom.app.ws)`, { await: false });
  await until(`!!document.querySelector('.directory-option')`, '按需目录入口');
  ok(await ev(`document.querySelectorAll('.directory-option').length===7 && !!document.querySelector('.directory-option[data-ctx="${K.task}"]')`), '保留全部 roots 和 task: context');
  ok(await ev(`document.querySelector('.directory-option[data-ctx="${K.api}"]').textContent.includes('master')`), '选择目录时保留 Git branch');
  await click(`document.querySelector('.directory-option[data-ctx="${K.api}"]').nextElementSibling`);
  await until(q('.menu'), '目录操作菜单');
  ok(await ev(`!!${byText('.menu [role=menuitem]', '新建终端')} && !!${byText('.menu [role=menuitem]', '在 VS Code 中打开')}`), '旧上下文菜单能力保留于按需入口');
  await key('Escape');
  await click(`document.querySelector('.directory-option[data-ctx="${K.api}"]')`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K.api)}`, '选中原 root: context');
  ok(await ev(`(() => {const r=document.querySelector('.ws-row[aria-selected="true"]'); const card=r.closest('.ws-card'); const cs=getComputedStyle(card); return card.dataset.active==='true' && cs.transform==='none' && cs.boxShadow.includes('inset') && getComputedStyle(r).backgroundColor !== 'rgba(0, 0, 0, 0)';})()`), '选择工作区用行底色，整组保留内边线，不挪动布局');
  await ev(`__loom.switchWorkspace(${JSON.stringify(many.id)})`);
  ok(await ev(`!document.querySelector('#sidebar .more-row') && !document.querySelector('#sidebar .t-group') && document.querySelectorAll('#sidebar .ws-row').length===3`), '10 roots 的 Workspace 在主导航仍是一行');
  ok(await ev(`document.querySelector('.ws-row[data-id="ws:${many.id}"]').getAttribute('aria-selected')==='true' && document.querySelector('.ws-row[data-id="ws:${wsId}"]').getAttribute('aria-selected')==='false'`), '切换 Workspace 后选中行跟着变');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  // W8: a render with nothing changed keeps every project's rows as they are;
  // a changed workspace still rebuilds its project's rows.
  // Data the switch fetched may still land between two renders; the claim is
  // that once it has, a render with nothing new rebuilds nothing.
  ok(await until(`(() => { const n = (k) => __loom.perf.snapshot()[k] || 0; __loom.sidebar.render();
    const k0 = n('patch.sidebarGroupKept'), s0 = n('patch.swapped'); __loom.sidebar.render();
    return n('patch.sidebarGroupKept') - k0 === 3 && n('patch.swapped') === s0; })()`, '数据没变的 render 保留全部项目的行'), '数据没变的一次 render 保留 3 个项目的行，不重建、不替换');
  await ev(`(() => { const w = __loom.app.workspaces.find((x) => x.id === ${JSON.stringify(many.id)}); w.name = 'many 改名'; __loom.sidebar.render(); })()`);
  ok(await ev(`document.querySelector('.ws-row[data-id="ws:${many.id}"] .nm')?.textContent === 'many 改名'`), 'Workspace 数据变化后它所在项目的行照常重建');
  await ev(`(() => { __loom.app.workspaces.find((x) => x.id === ${JSON.stringify(many.id)}).name = 'many'; __loom.sidebar.render(); })()`);
  // W8: the rows a render replaced are garbage once it is done. A kept
  // group's handlers once held the previous render's rows (int45 soak-web:
  // +4 detached rows per switch, never freed).
  const detachedRows = async () => {
    await page.send('HeapProfiler.collectGarbage');
    const proto = await page.send('Runtime.evaluate', { expression: 'Node.prototype', objectGroup: 'w8', returnByValue: false });
    const q = await page.send('Runtime.queryObjects', { prototypeObjectId: proto.result.objectId, objectGroup: 'w8' });
    const r = await page.send('Runtime.callFunctionOn', { objectId: q.objects.objectId, returnByValue: true,
      functionDeclaration: `function(){ let n = 0; for (const x of this) { try { if (x instanceof Element && !x.isConnected && x.classList.contains('t-row')) n++; } catch {} } return n; }` });
    await page.send('Runtime.releaseObjectGroup', { objectGroup: 'w8' });
    return r.result.value;
  };
  const rows0 = await detachedRows();
  // Round the three projects' workspaces: each switch rebuilds two groups and
  // keeps a different third, which is what chained the renders.
  const cycle = [many.id, twin.id, wsId];
  for (let i = 0; i < 12; i++) { await ev(`__loom.switchWorkspace(${JSON.stringify(cycle[i % 3])})`); await sleep(100); }
  const rows1 = await detachedRows();
  ok(rows1 - rows0 <= 2, `12 次轮流切换 Workspace 后没有留住被替换的侧栏行（脱离文档的行 ${rows0} → ${rows1}）`);
  await shot('project-workspaces');

  console.log('2. 按需查看会话信息，团队不占标签');
  await ev(`__loom.switchContext(${JSON.stringify(K.web)})`);
  const had = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newAgent('claude')`);
  const run1 = await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.find((t) => t.agent && !${JSON.stringify([...had])}.includes(t.id))?.agent.run; })()`, 'Agent One 终端');
  const term1 = (await ev(`(() => { for (const [id, t] of __loom.app.terms) if (t.agent && t.agent.run === ${JSON.stringify(run1)}) return id; })()`));
  await ev(`__loom.term.newAgent('codex')`);
  const run2 = await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return [...new Set(j.filter((t) => t.agent && !${JSON.stringify([...had])}.includes(t.id)).map((t) => t.agent.run))].find((r) => r !== ${JSON.stringify(run1)}); })()`, 'Agent Two 终端');
  const term2 = (await ev(`(() => { for (const [id, t] of __loom.app.terms) if (t.agent && t.agent.run === ${JSON.stringify(run2)}) return id; })()`));
  ok(await until(`document.querySelectorAll('.agent-row > .st').length === 2 &&
    ['codex','claude'].every(name => document.querySelector('.agent-row > .logo[data-cli="' + name + '"] path'))`, '两行会话状态与标志'), '终端模式保留 CLI 身份与独立的会话状态');
  ok(await ev(`(async () => { await document.fonts.load('14px Geist'); return document.fonts.check('14px Geist') && getComputedStyle(document.querySelector('.project-row')).fontFamily.startsWith('Geist'); })()`), 'Geist 本地字体加载成功，项目与 Tab 共用字体');
  ok(await ev(`(() => {
    const tab = document.querySelector('.tab[data-tab="tab-${term2}"]');
    const style = getComputedStyle(tab);
    return tab.querySelector('.st-btn') && !tab.querySelector('.logo')
      && Math.abs(parseFloat(style.letterSpacing) / parseFloat(style.fontSize) - .01) < .001;
  })()`), 'Agent 标签保留可操作的状态，省略重复图标并保留 .01em 字间距');
  ok(await ev(`(() => {
    const card = document.querySelector('.ws-card[data-active="true"]');
    const rows = [...card.querySelectorAll('.agent-row')];
    return rows.length === 2 && !card.querySelector('.ws-host-pill, .ws-row > .ic')
      && card.querySelector('.ws-agents-toggle span').textContent === '2'
      && new Set(rows.map(r => r.dataset.id)).size === 2;
  })()`), '已选工作区包含两个不同会话，数量显示一次，单主机不重复标位置');
  const alignedRows = `(() => {
    const sidebar = document.querySelector('#sidebar'), card = sidebar.querySelector('.ws-card[data-active="true"]');
    const box = s => card.querySelector(s).getBoundingClientRect();
    const middle = r => r.y + r.height / 2;
    const title = box('.ws-row .nm'), count = box('.ws-agents-toggle'), first = box('.agent-row .agent-title');
    return sidebar.scrollWidth <= sidebar.clientWidth && title.right <= count.left + 1
      && Math.abs(middle(title) - middle(count)) < 2 && first.left > title.left
      && [...card.querySelectorAll('.agent-row')].every(r => {
        const row = r.getBoundingClientRect(), st = r.querySelector('.st').getBoundingClientRect();
        const name = r.querySelector('.agent-title').getBoundingClientRect();
        const logo = r.querySelector('.logo').getBoundingClientRect();
        return row.right <= sidebar.getBoundingClientRect().right && row.height >= 28
          && logo.right <= name.left && name.right <= st.left && st.right <= row.right
          && Math.abs(middle(logo) - middle(name)) <= 1
          && Math.abs(middle(st) - middle(name)) <= 1 && Math.abs(name.left - first.left) <= 1
          && parseFloat(getComputedStyle(r).borderRadius) >= 8;
      });
  })()`;
  ok(await ev(alignedRows), '工作区与数量同高，左侧标志、标题和右侧状态对齐，行间层级清晰');
  await ev(`document.querySelector('.ws-card[data-active="true"] .ws-agents-toggle').click()`);
  ok(await until(`document.querySelector('.ws-card[data-active="true"] .ws-agents-toggle[aria-expanded="false"]') && !document.querySelector('.ws-card[data-active="true"] .agent-row')`, '折叠 Agent'), 'Agent 计数行可独立折叠列表');
  await ev(`document.querySelector('.ws-card[data-active="true"] .ws-agents-toggle').click()`);
  ok(await until(`document.querySelector('.ws-card[data-active="true"]').querySelectorAll('.agent-row').length===2`, '展开 Agent'), '再次展开保留两个 Agent');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: H, deviceScaleFactor: 1, mobile: false });
  await ev(`document.querySelector('#sidebar').style.width = '220px'`);
  ok(await ev(alignedRows), '220px 窄侧栏仍对齐，无横向溢出');
  await shot('orca-sidebar-narrow');
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  await ev(`document.querySelector('#sidebar').style.removeProperty('width')`);

  const manual = await apiPost('/api/terminals', { ws: many.id, cwd: manyDirs[0] });
  const manualState = await apiPost(`/__mock/terminals/${manual.id}/foreground`, { process: 'codex', state: 'waiting', title: '手动 Codex' });
  ok(manualState.unmanaged?.state === 'waiting', '后端已记录手动 Codex 的等待状态');
  await ev(`__loom.sidebar.refreshAgentTerminals()`);
  ok(await until(`document.querySelector('.ws-card[data-ws-card="${many.id}"] .needs-you')?.textContent === '1 等你回答'`, '手动 Agent 等待提示'), '另一个工作区的手动 Codex 计入工作区等待状态');
  ok(await ev(`!document.querySelector('#statusbar .sb-item.agents')`), '手动 Agent 的等待提示保留在工作区，底栏不再显示全项目统计');
  await apiPost(`/__mock/terminals/${manual.id}/foreground`, { process: '' });
  await ev(`__loom.sidebar.refreshAgentTerminals()`);
  ok(await until(`!document.querySelector('.ws-card[data-ws-card="${many.id}"] .needs-you')`, '手动 Agent 清除'), '退出手动 CLI 后工作区等待提示清除');
  ok(await ev(`document.querySelectorAll('.pane-term .pane-head [aria-label="向右拆分"], .pane-term .pane-head [aria-label="向下拆分"], .pane-term .pane-head [aria-label="关闭终端"]').length === 0 && !!document.querySelector('.tabbar [aria-label="工作区工具与窗格布局"]') && !!document.querySelector('.tab button.close')`), '终端标题栏移除重复的拆分与关闭按钮，顶部布局与标签关闭入口保留');
  await shot('orca-icons-and-spacing');
  const now = new Date().toISOString();
  const pngBase64 = pngBytes.toString('base64');
  const usage1 = { context: 43000, window: 1000000, percent: 4, compactions: 0, cache: { requests: 3, misses: 0 } };
  const changes = [{ path: path.join(roots.web, 'src', 'app.js'), added: 2, removed: 1, at: now }];
  const child = { id: 'm1', name: '子任务 A', depth: 1, status: 'complete', cli: 'claude', now: '完成调研', usage: { context: 3000, window: 200000, percent: 1 }, changes: 1 };
  const childDetail = { ...child, cwd: roots.web, dispatch: '调研 src/app.js', changes,
    process: [
      { role: 'assistant', text: '子记录 shared part0', at: now, nativeId: 'shared' },
      { role: 'assistant', text: '子记录 shared part2', at: now, nativeId: 'shared' },
      { role: 'assistant', text: '子 Agent 答案：看 `src/app.js:3:2`', images: [{ type: 'image/png', data: pngBase64 }], at: now, nativeId: 'n2' },
    ] };
  const child2 = { id: 'm2', name: '子任务 B', depth: 1, status: 'complete', cli: 'claude', now: '完成新任务', usage: { context: 1000, window: 200000, percent: 0 }, changes: 0 };
  const child2Detail = { ...child2, cwd: roots.web, dispatch: '新成员任务', changes: [], process: [{ role: 'assistant', text: '新成员答案', at: now, nativeId: 'm2-native' }] };
  const detail1 = { id: 'lead-1', name: 'Agent One', status: 'complete', now: '待命', cwd: roots.web, usage: usage1, leader: false,
    process: [{ role: 'user', text: '请检查 src/app.js', at: now },
      { role: 'assistant', text: '主记录 shared part0', at: now, nativeId: 'shared' },
      { role: 'assistant', text: '答案在 `src/app.js:3:2`。', at: now, nativeId: 'n1' }],
    changes, members: [child], tasks: [] };
  const detail2 = { id: 'lead-2', name: 'Lead Two', status: 'complete', now: '待命', cwd: roots.web, usage: usage1, leader: true,
    process: [{ role: 'assistant', text: 'Lead Two 的独立记录', at: now, nativeId: 'lead-two' }], changes: [], members: [], tasks: [] };
  await ev(`(async () => {
    const u = await import('/js/util.js');
    u.bus.on('open-path', (o) => (window.__codeOpens ||= []).push(o)); u.bus.on('code-open', (o) => (window.__codeOpens ||= []).push(o));
    window.__extra = { ${JSON.stringify(run1)}: { title: 'Agent One' }, ${JSON.stringify(run2)}: { title: 'Lead Two', leader: true } };
    window.__details = ${JSON.stringify({ [run1]: detail1, [run2]: detail2 })};
    window.__members = ${JSON.stringify({ [run1]: { m1: childDetail } })};
    window.__detailHold = null; window.__detailRelease = null; window.__detailCalls = 0; window.__detailRequests = 0;
    window.__memberHoldOnce = false; window.__memberRelease = null; window.__memberCalls = 0; window.__memberRequests = 0;
    window.__holdWs = []; window.__waiters = {}; window.__releaseWs = (ws) => { for (const r of (window.__waiters[ws] || [])) r(); window.__waiters[ws] = []; };
    window.__resumeCalls = 0; window.__followCalls = 0; window.__termDeletes = 0;
    window.__realFetch = window.fetch;
    const json = (v, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
    window.fetch = async (u, o) => {
      const p = new URL(String(u), location.origin).pathname + new URL(String(u), location.origin).search, m = (o && o.method) || 'GET';
      if (m === 'GET' && p.startsWith('/api/agents?')) {
        const r = await window.__realFetch(u, o); const j = await r.json();
        return json(j.map((a) => ({ ...a, ...(window.__extra[a.run] || {}) })));
      }
      let mm;
      if (m === 'GET' && (mm = p.match(/^\\/api\\/agents\\/([^/?]+)(?:\\?.*)?$/))) {
        const run = decodeURIComponent(mm[1]);
        if (window.__details[run]) window.__detailRequests++;
        const snap = window.__details[run];
        if (snap && window.__detailHold === run) { window.__detailCalls++; await new Promise((r) => { window.__detailRelease = r; }); }
        if (snap) return json(snap);
      }
      if (m === 'GET' && (mm = p.match(/^\\/api\\/agents\\/([^/?]+)\\/members\\/([^/?]+)$/))) {
        const run = decodeURIComponent(mm[1]), id = decodeURIComponent(mm[2]);
        const snap = window.__members[run] && window.__members[run][id];
        if (snap) window.__memberRequests++;
        if (snap && window.__memberHoldOnce) { window.__memberHoldOnce = false; window.__memberCalls++; await new Promise((r) => { window.__memberRelease = r; }); }
        if (snap) return json(snap);
        if (window.__details[run]) return json({ error: '成员不存在' }, 404);
      }
      if (m === 'GET' && p.startsWith('/api/terminals?ws=')) {
        const ws = new URL(p, location.origin).searchParams.get('ws');
        if (window.__holdWs.includes(ws)) await new Promise((r) => { (window.__waiters[ws] ||= []).push(r); });
      }
      if (m === 'GET' && p.startsWith('/api/image')) return new Response(new Uint8Array(${JSON.stringify([...pngBytes])}), { status: 200, headers: { 'Content-Type': 'image/png' } });
      if (m === 'POST' && /\\/api\\/agents\\/[^/]+\\/resume$/.test(p)) { window.__resumeCalls++; return json({ sent: true }); }
      if (m === 'PUT' && /\\/api\\/agents\\/[^/]+\\/follow$/.test(p)) { window.__followCalls++; return json({}); }
      if (m === 'DELETE' && p.startsWith('/api/terminals/')) window.__termDeletes++;
      return window.__realFetch(u, o);
    };
    window.__emitSession = (run, view) => u.bus.emit('agent-session-view', { run, view });
    window.__emitSessionView = (payload) => u.bus.emit('agent-session-view', payload);
    window.__countSessionTabs = (run, view) => {
      const leaves = (n) => !n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)];
      const c = __loom.app.ui.contexts[${JSON.stringify(K.web)}];
      return ((c && c.tabs) || []).filter((t) => leaves(t.tree).some((l) => l.k === 'agent-session' && l.run === run && l.view === view)).length;
    };
  })()`);
  await ev(`__loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`__loom.app.agents.size === 2`, '两个 Agent 会话');
  // The sidebar gets terminal creation times from its independent all-terminal
  // request; wait for that read before comparing creation-order stability.
  await ev(`import('/js/sidebar.js').then((m) => m.refreshAgentTerminals())`);
  await until(`document.querySelectorAll('#sidebar .agent-row').length===2`, '主导航显示两个已打开 Agent');
  ok(await ev(`[...document.querySelectorAll('#sidebar .agent-row')].map(r=>r.dataset.id).sort().join(',')===${JSON.stringify(['agent:'+term1,'agent:'+term2].sort().join(','))}`), 'Agent 行按 terminal ID 去重，不混入普通 shell');
  ok(await ev(`(()=>{const r=document.querySelector('.agent-row[data-id="agent:${term1}"]');return !!r&&!!r.querySelector('.st')&&!!r.querySelector('.nm')&&/^(刚刚|\\d+[mhd])$/.test(r.querySelector('.agent-trailing')?.textContent||'');})()`), 'Agent 行包含状态、标题与右侧的相对时间（刚刚 / 5m / 3h / 2d）');
  // OR-006: a completed, unseen Agent is pinned; opening it marks it seen and
  // must keep its row in place instead of dropping it below running rows.
  const sidebarAgentOrder = () => ev(`[...document.querySelectorAll('#sidebar .agent-row')].map(r=>r.dataset.id).join(',')`);
  await ev(`Object.assign(window.__extra[${JSON.stringify(run1)}], { state: 'done', stateText: '已完成', stateStartedAt: new Date().toISOString(), unread: true }); __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`!!document.querySelector(${JSON.stringify('.agent-row[data-id="agent:' + term1 + '"].unread')})`, '完成未读 Agent 标为未读');
  // Unread workspaces keep more emphasis than read ones.
  const wsTitleStyle = (sel) => ev(`(() => { const r = document.querySelector(${JSON.stringify(sel)}); const s = getComputedStyle(r.querySelector('.nm')); return { unread: r.classList.contains('unread'), weight: s.fontWeight, lh: s.lineHeight, color: s.color }; })()`);
  const unreadTitle = await wsTitleStyle('.ws-card[data-active="true"] .ws-row');
  const readTitle = await wsTitleStyle(`.ws-row[data-id="ws:${twin.id}"]`);
  ok(unreadTitle.unread && unreadTitle.weight === '600' && unreadTitle.lh === '22px' && unreadTitle.color === 'rgb(250, 250, 250)', `有未读 Agent 的工作区标题：600、行高 22px、foreground 不透明（${JSON.stringify(unreadTitle)}）`);
  ok(!readTitle.unread && readTitle.weight === '500' && readTitle.lh === '22px' && readTitle.color !== unreadTitle.color, `已读工作区标题：500、行高 22px、与未读有区分（${JSON.stringify(readTitle)}）`);
  ok(await ev(`(() => {
    const unread = document.querySelector('.agent-row.is-unread-done .st.unread-done');
    const label = document.querySelector('.agent-row.is-unread-done .agent-trailing[data-tone=unseen]');
    const read = document.querySelector('.agent-row > .st.seen');
    const color = el => el && getComputedStyle(el).color;
    return unread && label && color(unread) === color(label) && color(unread) !== color(read) &&
      color(unread) !== getComputedStyle(document.querySelector('.sb-title')).color;
  })()`), '未读圆点与未看文字同色，区别于已读和次要文字');
  ok(await ev(`!document.querySelector('.sb-filter-hint') && !!document.querySelector('.sb-scope [data-filter=working]')?.getClientRects().length`), '未读落在对应会话，运行中无需先打开菜单');
  await shot('project-scope-unread');
  for (const width of [200, 208, 237, 238, 256, 272, 280, 320, 480]) {
    const metrics = await ev(`(() => {
      const sidebar = document.querySelector('#sidebar');
      const old = sidebar.style.getPropertyValue('--sb-w');
      sidebar.style.setProperty('--sb-w', '${width}px');
      const header = sidebar.querySelector('.sb-head');
      const buttons = [...header.querySelectorAll('.sb-scope button')];
      const texts = buttons.map(b => b.innerText.trim());
      const add = header.querySelector(':scope > button').getBoundingClientRect();
      const title = header.querySelector('.sb-filter-extra:not([hidden]) summary, .sb-title');
      const fits = buttons.every(b => b.scrollWidth <= b.clientWidth + 1 && b.getBoundingClientRect().height >= 22)
        && title.getBoundingClientRect().right <= buttons[0].getBoundingClientRect().left
        && buttons.at(-1).getBoundingClientRect().right < add.left && add.right <= header.getBoundingClientRect().right
        && header.scrollWidth <= header.clientWidth + 1;
      const actual = sidebar.offsetWidth;
      sidebar.style.setProperty('--sb-w', old);
      return { texts, fits, actual };
    })()`);
    ok(metrics.fits && metrics.actual === width && metrics.texts.length === 4, `${width} px 单行筛选与新建项目互不遮挡 · ${JSON.stringify(metrics)}`);
    if (width >= 280) ok(metrics.texts.join(' ') === '全部 运行中 需要你 完成未看', '正常宽度用完整标签');
  }
  await click(q('.sb-scope [data-filter="unseen"]'));
  await until(`__loom.sidebar.getStatusFilter() === 'unseen' && !!document.querySelector('.agent-row.is-unread-done') && !document.querySelector('.agent-row:not(.is-unread-done)')`, '单击完成未看');
  await click(q('.sb-scope [data-filter="attention"]'));
  await until(`__loom.sidebar.getStatusFilter() === 'attention' && !document.querySelector('.agent-row.is-unread-done')`, '单击需要你');
  await click(q('.sb-scope [data-filter="all"]'));

  const pinnedOrder = await sidebarAgentOrder();
  await ev(`__loom.app.settings.sidebarFollowOnPress=false; __loom.term.focusTerminal(${JSON.stringify(term2)})`);
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(term2)}`, '先打开另一 Agent');
  await click(q(`.agent-row[data-id="agent:${term1}"]`));
  ok(await ev(`__loom.term.currentTerminalId() === ${JSON.stringify(term2)} && document.querySelector('.agent-row[data-id="agent:${term1}"]').getAttribute('aria-selected') === 'true'`), '关闭跟随后单击只选中，终端保持原 Agent');
  await dblclick(q(`.agent-row[data-id="agent:${term1}"]`));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(term1)}`, '关闭跟随后双击打开 Agent');
  await click(q(`.agent-row[data-id="agent:${term2}"]`));
  await key('Enter');
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(term2)}`, '关闭跟随后 Enter 打开选中 Agent');
  await ev(`__loom.app.settings.sidebarFollowOnPress=true`);
  await click(q(`.agent-row[data-id="agent:${term1}"]`));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(term1)}`, '开启跟随后单击直接打开 Agent');
  await ev(`__loom.app.settings.sidebarFollowOnPress=false`);
  await sleep(400);
  const afterOrder = await sidebarAgentOrder();
  ok(afterOrder === pinnedOrder, `OR-006：点击查看已完成的 Agent 不改变侧栏顺序（${pinnedOrder} -> ${afterOrder}）`);
  await ev(`Object.assign(window.__extra[${JSON.stringify(run1)}], { state:'working', stateText:'运行中' }); window.__extra[${JSON.stringify(run1)}].queued=2; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`document.querySelector('.ws-row[data-id="ws:${wsId}"]').getAttribute('aria-label').includes('运行中')`, 'Workspace 运行聚合');
  await ev(`__loom.app.settings.sidebarFollowOnPress=true; __loom.term.focusTerminal(${JSON.stringify(term2)})`);
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(term2)}`, '切换到非运行会话');
  await click(q('.sb-scope [data-filter="working"]'));
  await until(`!!document.querySelector('.agent-row[data-id="agent:${term1}"]') && !document.querySelector('.agent-row[data-id="agent:${term2}"]')`, '单击运行中只保留活动会话');
  await click(q(`.agent-row[data-id="agent:${term1}"]`));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(term1)}`, '打开筛选中的会话');
  ok(await ev(`__loom.sidebar.getStatusFilter() === 'working' && document.querySelector('.sb-scope [data-filter="working"]').getAttribute('aria-pressed') === 'true' && !document.querySelector('.agent-row[data-id="agent:${term2}"]')`), '打开会话仍保持运行中筛选');
  await shot('project-scope-working');
  await click(q('.sb-scope [data-filter="all"]'));
  await until(`!!document.querySelector('.agent-row[data-id="agent:${term2}"]')`, '单击全部恢复其余会话');
  await ev(`__loom.app.settings.sidebarFollowOnPress=false`);
  ok(await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').getAttribute('aria-label').includes('2 排队') && !!document.querySelector('.ws-row[data-id="ws:${wsId}"] .st.active')`), 'Project/Workspace 聚合运行与队列状态，读屏可读');
  await ev(`__loom.sidebar.openActivities(__loom.app.ws)`, { await: false });
  await until(`!!document.querySelector('.dialog [data-run="${run1}"] .dq-badge')`, '活动会话保留 delivery 队列徽标');
  ok(await ev(`document.querySelectorAll('.dialog .activity-entry').length<=3 && document.querySelectorAll('#sidebar .agent-row').length===2`), '活动会话按需显示少量 Agent，主导航 Agent 行不重复');
  await key('Escape');
  await ev(`Object.assign(window.__extra[${JSON.stringify(run1)}], { state:'waiting', stateText:'等你回答' }); __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`!!document.querySelector('.ws-row[data-id="ws:${wsId}"] .needs-you')`, '等你回答聚合');
  ok(await ev(`!document.querySelector('.project-row[data-id="project:${ws.projectId}"] .needs-you')`), '项目展开后不重复工作区的等待徽标');
  ok(await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').getAttribute('aria-label').includes('1 等你回答')`), '项目在读屏标签中汇总待回答会话');
  await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').click()`);
  ok(await until(`!!document.querySelector('.project-row[data-id="project:${ws.projectId}"] .needs-you')`, '折叠项目'), '项目收起后待回答提示仍在');
  await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').click()`);
  await ev(`Object.assign(window.__extra[${JSON.stringify(run1)}], { state:'done', stateText:'已完成' }); window.__extra[${JSON.stringify(run1)}].queued=0; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  ok(await ev(`document.querySelector('.tab[data-tab="tab-${term1}"] .st-btn')?.getAttribute('aria-label')?.includes('Agent 会话信息') && !document.querySelector('.tab[data-tab="tab-${term1}"] .st-btn')?.getAttribute('aria-label')?.includes('团队')`), '普通 Agent 的终端状态按钮写会话信息');
  ok(await ev(`document.querySelector('.tab[data-tab="tab-${term2}"] .st-btn')?.getAttribute('aria-label')?.includes('Agent 会话信息')`), 'Leader 和普通 Agent 共用会话信息入口');
  // ordinary sidebar click focuses the terminal and opens no other surface
  await focusAgent(run1);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(term1)}`, '总览选择 Agent 聚焦其终端');
  ok(await ev(`!document.querySelector('#drawer') && !document.querySelector('aside#drawer') && document.querySelectorAll('.agent-session-pane').length === 0`), '默认点击不创建旧第四栏或会话标签');
  const infoDialog = '.dialog.session-info';
  const infoTitle = (title) => `document.querySelector('.dialog.session-info header > h2')?.textContent.includes('${title}')`;
  const noTabs = `!document.querySelector('.agent-session-pane') && !__countSessionTabs('${run1}', 'team') && !__countSessionTabs('${run2}', 'team')`;
  await click(`${tabEl(term1)}.querySelector('.st-btn')`);
  await until(infoTitle('Agent One'), '从状态按钮打开会话信息');
  await ev(`__emitSession('${run1}', 'team')`);
  await until(`!!document.querySelector('.session-info .agent-list')`, '显示子代理记录');
  ok(await ev(`${noTabs} && document.querySelectorAll('${infoDialog}').length === 1`), '重复打开会复用对话框，不产生团队标签');
  await click(byText('.session-info .agent-list .list-row', '子任务 A'));
  await until(`!!document.querySelector('.session-info .asp-back-row')`, '按需打开子任务');
  await until(`[...document.querySelectorAll('.session-info .list-row')].some(e => e.textContent.includes('app.js') && e.querySelector('.plus'))`, '成员改动以结构化列表显示');
  ok(await ev(`!document.querySelector('.session-info .timeline, .session-info .tl-msg, .session-info .tl-step')`), '成员详情不复制工具和消息日志');
  await click(q('.session-info .asp-back-row button'));
  await until(`!!${byText('.session-info .agent-list .list-row', '子任务 A')}`, '返回成员列表');
  await ev(`__emitSession('${run2}', 'team')`);
  await until(infoTitle('Lead Two'), '切换到 Leader');
  ok(await ev(`${noTabs} && document.querySelectorAll('${infoDialog}').length === 1 && !document.querySelector('.session-info .asp-back-row')`), '切换时关闭前一个会话的信息，不串成员选择');
  await shot('agent-leader');

  console.log('2b. 从会话信息重命名主 Agent，保留中文输入与实时刷新');
  // Keep the fixture's pushed card in step with the real PUT, as the production
  // socket would, so a stale read cannot overwrite the optimistic local title.
  await ev(`(() => {
    window.__realTeamRenameFetch = window.fetch;
    window.fetch = async (u, o) => {
      const path = new URL(String(u), location.origin).pathname;
      if (o?.method === 'PUT' && path === ${JSON.stringify('/api/agents/' + run2)}) {
        window.__extra[${JSON.stringify(run2)}].title = JSON.parse(o.body).title;
      }
      return window.__realTeamRenameFetch(u, o);
    };
  })()`);
  await click(q(`.session-info button[title="重命名这个 Agent"]`));
  await until(`!!document.querySelector('.dialog:not(.session-info) input.text')`, '会话信息重命名按钮打开共享对话框');
  ok(await ev(`document.querySelector('.dialog:not(.session-info) input.text').value === 'Lead Two'`), '会话信息对话框也使用主 Agent 会话名');
  await ev(`(() => {
    const i = document.querySelector('.dialog:not(.session-info) input.text');
    i.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    i.value = '对话中文名';
    i.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: true, data: '对话中文名' }));
    for (const key of ['Escape', 'Enter']) i.dispatchEvent(new KeyboardEvent('keydown', { key, keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
  })()`);
  ok(await ev(`!!document.querySelector('.dialog:not(.session-info) input.text') && __loom.app.agents.get(${JSON.stringify(run2)})?.title === 'Lead Two'`), '共享重命名对话框的组字 Escape/Enter 不取消也不提交');
  await ev(`(() => {
    const i = document.querySelector('.dialog:not(.session-info) input.text');
    i.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '对话中文名' }));
    window.__dialogRedispatchPrevented = !i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 13, isComposing: false, bubbles: true, cancelable: true }));
  })()`);
  ok(await ev(`window.__dialogRedispatchPrevented && !!document.querySelector('.dialog:not(.session-info) input.text')`), '共享对话框吞掉 WebKit 裸 Enter 重派发');
  await key('Enter');
  await until(`!document.querySelector('.dialog:not(.session-info)') && __loom.app.agents.get(${JSON.stringify(run2)})?.title === '对话中文名'`, '共享对话框候选结束后正常 Enter 保存');
  await click(q(`.session-info button[title="重命名这个 Agent"]`));
  await until(`!!document.querySelector('.dialog:not(.session-info) input.text')`, '再次打开共享重命名对话框');
  await ev(`(() => { const i = document.querySelector('.dialog:not(.session-info) input.text'); i.value = 'Lead Two'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await key('Enter');
  await until(`!document.querySelector('.dialog:not(.session-info)') && __loom.app.agents.get(${JSON.stringify(run2)})?.title === 'Lead Two'`, '共享对话框普通 Enter 保存并恢复夹具原名');
  await click(q(`.session-info button[title="重命名这个 Agent"]`));
  await until(`!!document.querySelector('.dialog:not(.session-info) input.text')`, '普通 Escape 用例打开共享对话框');
  await key('Escape');
  await until(`!document.querySelector('.dialog:not(.session-info)')`, '共享重命名对话框普通 Escape 正常取消');
  await ev(`window.fetch = window.__realTeamRenameFetch`);

  await key('Escape');
  await until(`!document.querySelector('${infoDialog}')`, '关闭会话信息');
  await ev(`window.__details['${run1}'] = { ...window.__details['${run1}'], members: [] }; __emitSession('${run1}', 'team')`);
  await until(`!document.querySelector('.session-info .agent-list') && [...document.querySelectorAll('.session-info .list-row')].some(e => e.textContent.includes('app.js') && e.querySelector('.plus'))`, '没有子代理时显示自己的改动');
  await ev(`document.querySelector('.session-info [data-loom-path$="app.js"]').click()`);
  await until(`!document.querySelector('${infoDialog}')`, '打开文件时会话信息让出工作区');
  await ev(`window.__details['${run1}'] = ${JSON.stringify(detail1)}`);
  ok(await ev(noTabs), '反复打开和关闭不改变标签布局');
  console.log('3. 终端标签原位重命名：保存/取消/空值/IME/刷新与 blur 焦点');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  const beforeShells = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newTerminal()`);
  const shell1 = await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.find((t) => !t.agent && !${JSON.stringify([...beforeShells])}.includes(t.id))?.id; })()`, 'shell 1');
  await until(`${tabEl(shell1)} && !!${tabEl(shell1)}.querySelector('.label')`, '标签 1');
  const before2 = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newTerminal()`);
  const shell2 = await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.find((t) => !t.agent && !${JSON.stringify([...before2])}.includes(t.id))?.id; })()`, 'shell 2');
  await until(`!!${tabEl(shell2)}`, '标签 2');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  const original = await ev(`__loom.term.paneOf(${JSON.stringify(shell1)}).label()`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)} && document.activeElement === ${q(renameInput)}`, '双击在原标签位置出现输入框');
  ok(await ev(`${q(renameInput)}.value === ${JSON.stringify(original)}`), '输入框带原名');
  await type('invoice review');
  await ev(`window.__renameBeforeRefresh = ${q(renameInput)}`);
  await ev(`__loom.term.refreshAgentState()`);
  ok(await ev(`${q(renameInput)}.value === 'invoice review'`), '终端重渲染后 draft 不丢');
  ok(await ev(`${q(renameInput)} === window.__renameBeforeRefresh && document.activeElement === ${q(renameInput)}`), '终端重渲染保留同一个输入框与焦点');
  await ev(`${q(renameInput)}.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))`);
  await ev(`${q(renameInput)}.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }))`);
  // A real IME confirm also emits the matching keyup; the carry that protects
  // WebKit's unmarked redispatch is released on the next frame after it.
  await ev(`${q(renameInput)}.dispatchEvent(new KeyboardEvent('keyup', { key: 'Process', keyCode: 229, isComposing: true, bubbles: true }))`);
  await sleep(250);
  ok(await ev(`!!${q(renameInput)} && ${q(renameInput)}.value === 'invoice review'`), 'IME 组合中的 Enter 不提交');
  await ev(`${q(renameInput)}.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }))`);
  await key('Enter');
  await until(`!${q(renameInput)}`, 'Enter 保存');
  await until(`(async () => (await __loom.hostApi(__loom.activeHostID()).terminal('${shell1}')).title === 'invoice review')()`, '服务端保存新标题');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)}`, '再次编辑');
  await type('cancelled title');
  await key('Escape');
  await until(`!${q(renameInput)}`, 'Esc 取消');
  ok((await ev(`(async () => (await __loom.hostApi(__loom.activeHostID()).terminal('${shell1}')).title)()`)) === 'invoice review', 'Esc 保留原名');
  // empty value is an explicit clear: it restores the automatic title
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)}`, '空值用例进入编辑');
  await ev(`(() => { const i = document.querySelector('.tab-rename'); i.value = ''; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await key('Enter');
  await until(`!${q(renameInput)}`, '空值 Enter 退出编辑');
  await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminal('${shell1}'); return j.pinned === false && !j.title.includes('invoice review'); })()`, '空值清空保存为自动标题');
  ok((await ev(`__loom.term.paneOf(${JSON.stringify(shell1)}).label()`)) !== 'invoice review', '空值回到自动标题');
  // blur save in the background must not steal focus from the newly clicked tab
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)}`, '焦点用例进入编辑');
  await type('focus safe');
  await ev(`(() => {
    window.__realFetchRename = window.fetch;
    window.__releaseRename = null;
    window.fetch = async (u, o) => {
      if (String(u) === '/api/terminals/${shell1}' && o && o.method === 'PUT') {
        await new Promise((r) => { window.__releaseRename = r; });
        // Let the real mock persist the successful rename too. A fabricated
        // 200 changes only the pane and is lost on the next terminal-list read.
        return window.__realFetchRename(u, o);
      }
      return window.__realFetchRename(u, o);
    };
  })()`);
  await click(tabLabel(shell2));
  await until(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].active === 'tab-${shell2}' && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(shell2)}`, '点另一个标签后焦点在它的终端');
  await ev(`window.__releaseRename()`);
  await until(`__loom.term.paneOf(${JSON.stringify(shell1)}).label() === 'focus safe'`, 'blur 后台保存成功');
  ok(await ev(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].active === 'tab-${shell2}' && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(shell2)} && !document.activeElement?.classList.contains('tab-rename')`), '响应回来后不抢走新标签/终端焦点');
  await ev(`window.fetch = window.__realFetchRename`);
  // failed background save keeps the draft and never steals focus
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)}`, '失败用例进入编辑');
  await type('blur failed');
  await ev(`(() => {
    window.__realFetchRename = window.fetch;
    window.fetch = async (u, o) => (String(u) === '/api/terminals/${shell1}' && o && o.method === 'PUT')
      ? new Response('{"error":"磁盘只读"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
      : window.__realFetchRename(u, o);
  })()`);
  // The blur-save failure repaints the tab strip; a single coordinate click
  // can be swallowed if that repaint lands between pointerdown and click.
  // Retry until the intended tab is observably active.
  for (let i = 0; i < 20; i++) {
    await click(tabLabel(shell2));
    if (await ev(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].active === 'tab-${shell2}'`)) break;
    await sleep(100);
  }
  await until(`!!${byText('.toast', '重命名失败')}`, '后台保存失败有可见反馈');
  await until(`__loom.app.ui.contexts[${JSON.stringify(K.api)}].active === 'tab-${shell2}' && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(shell2)}`, '失败也不抢走当前标签焦点');
  ok(true, '失败也不抢走当前标签焦点');
  ok((await ev(`__loom.term.paneOf(${JSON.stringify(shell1)}).label()`)) === 'focus safe', '原名直到成功才更新');
  await ev(`window.fetch = window.__realFetchRename`);
  await ev(`__loom.term.revealPane('terminal:' + ${JSON.stringify(shell1)}, { focus: true })`);
  await until(`${q(renameInput)}`, '切回后 draft 仍在');
  ok(await ev(`${q(renameInput)}.value === 'blur failed' && ${q(renameInput)}.getAttribute('aria-invalid') === 'true'`), '失败后 draft 可恢复且标记错误');
  await click(q(renameInput));
  await key('Enter');
  await until(`(async () => (await __loom.hostApi(__loom.activeHostID()).terminal('${shell1}')).title === 'blur failed')()`, '修复后再次 Enter 保存');
  await shot('tab-rename');
  // Agent 标签仍使用 Agent 标题
  await ev(`__loom.switchContext(${JSON.stringify(K.web)})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(term1)})`);
  await ev(`(() => { window.__realFetchAgent = window.fetch; window.fetch = async (u, o) => (String(u) === '/api/agents/${run1}' && o && o.method === 'PUT') ? new Response(JSON.stringify({ title: JSON.parse(o.body).title }), { status: 200, headers: { 'Content-Type': 'application/json' } }) : window.__realFetchAgent(u, o); })()`);
  await dblclick(tabLabel(term1));
  await until(`${q(renameInput)}`, 'Agent 标签进入编辑');
  await type('Agent Renamed');
  await key('Enter');
  await ev(`window.__extra[${JSON.stringify(run1)}].title = 'Agent Renamed'; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`__loom.app.agents.get(${JSON.stringify(run1)})?.title === 'Agent Renamed'`, 'Agent 标题更新');
  await ev(`window.fetch = window.__realFetchAgent`);

  console.log('4. 设置页：Argo 偏好、扩展节点与返回不销毁会话');
  // The settings test needs a visible editor as its precondition. Contexts
  // without an editor window legitimately start with codeHidden=true, so open
  // one through the real command instead of assuming a default.
  await ev(`(async () => { if (__loom.app.ui.codeHidden) window.loom.command('toggleCode'); })()`);
  await until(`!__loom.app.ui.codeHidden && getComputedStyle(document.getElementById('code')).display !== 'none'`, '编辑器可见');
  // A loomd-owned switch (default on) set off behind the page's back.
  await fetch(BASE + '/api/browser/settings', { method: 'PUT', headers: AUTH, body: JSON.stringify({ agentTools: false }) });
  const ctxBefore = await ev(`JSON.stringify({ tabs: __loom.app.ui.contexts[${JSON.stringify(K.web)}].tabs.map((t) => t.id), active: __loom.app.ui.contexts[${JSON.stringify(K.web)}].active })`);
  await ev(`(async () => {
    const util = await import('/js/util.js');
    window.__vis = [];
    util.bus.on('settings-visibility', (v) => window.__vis.push(v));
    window.__before = document.querySelector('#sidebar .sb-foot button[aria-label="设置"]');
    window.__before.focus();
    window.__origFetch = window.fetch;
    window.fetch = async (u, o) => {
      const p = String(u);
      if (p.includes('/api/browser/settings') && o?.method === 'PUT') return new Response('{"error":"mock failure"}', { status: 500, headers: { 'Content-Type': 'application/json' } });
      return window.__origFetch(u, o);
    };
  })()`);
  await click(q('#sidebar .sb-foot button[aria-label="设置"]'));
  await until(`!document.querySelector('#settings').hidden && document.querySelector('#main').classList.contains('settings-active')`, '设置整页打开');
  ok(await ev(`!document.querySelector('.backdrop') && !document.querySelector('.dialog')`), '不是居中大对话框/遮罩');
  ok(await ev(`!!document.getElementById('sidebar').offsetParent && !!document.querySelector('#settings .settings-page') && getComputedStyle(document.getElementById('center')).display === 'none' && getComputedStyle(document.getElementById('code')).display === 'none'`), '侧栏保留，设置占内容区，终端与编辑器让位');

  ok(await ev(`document.querySelector('.settings-title')?.textContent === '设置' && document.querySelector('.settings-sub')?.textContent === '本地' && !document.querySelector('.settings-page').innerText.includes('工作区设置')`), '设置标题标出所选主机，区分工作区范围');
  ok(await ev(`window.__vis.join(',') === 'true'`), 'settings-visibility=true');
  ok(await ev(`document.querySelector('.settings-tab[aria-selected="true"]').textContent.includes('终端')`), '默认终端类别');
  await until(`document.querySelector('.switch[data-key="browserAgentTools"]')?.getAttribute('aria-checked') === 'false'`, '异步读回浏览器工具开关');
  await ev(`window.__extNode = document.querySelector('.settings-ext-sections .set-group')`);
  await click(byText('.settings-nav .settings-tab', 'Agent'));
  ok(await ev(`!!window.__extNode && window.__extNode.isConnected`), '切换类别不重建扩展节点');
  await until(`!document.querySelector('.toast')`, '等旧错误提示自然消失后拍设置页');
  await shot('settings-page');
  await click(byText('.settings-nav .settings-tab', '出错与续跑'));
  await click(byText('.settings-nav .settings-tab', 'Agent'));
  ok(await ev(`document.querySelector('.settings-ext-sections .set-group') === window.__extNode && window.__extNode.isConnected`), 'Agent 类别仍保留同一团队角色分组');
  await click(byText('.settings-nav .settings-tab', '终端'));
  await ev(`(() => { const i = document.querySelector('.settings-panel:not([hidden]) input.num'); i.value = '18'; i.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  ok(await ev(`__loom.app.settings.termFont === 18 && JSON.parse(localStorage.getItem('loom.settings')).termFont === 18`), '字号保存到应用状态与 localStorage');
  await click(byText('.settings-nav .settings-tab', 'Agent'));
  ok(await ev(`!document.querySelector('.switch[data-key="confirmAgentEdits"]') && document.querySelector('.set-row.edit-confirm')?.textContent.includes('Claude 按自身权限模式处理改动')`), 'Agent 类别：改文件确认只说明由 Claude 自己的权限模式决定，没有开关（BG169-01）');
  await click(byText('.settings-nav .settings-tab', '浏览器'));
  await click(q('.switch[data-key="browserAgentTools"]'));
  await until(`!!${byText('.toast', '没有保存')}`, '保存失败有可见反馈');
  ok(await ev(`document.querySelector('.switch[data-key="browserAgentTools"]').getAttribute('aria-checked') === 'false'`), '失败后恢复真实状态');
  ok(await ev(`document.querySelector('.settings-ext-sections .set-group') === window.__extNode && window.__extNode.isConnected`), '重新渲染不重建扩展分组');
  await ev(`window.fetch = window.__origFetch`);
  await fetch(BASE + '/api/browser/settings', { method: 'PUT', headers: AUTH, body: JSON.stringify({ agentTools: true }) });
  await shot('settings-preferences');
  await click(q('.settings-back'));
  await until(`document.querySelector('#settings').hidden && !document.querySelector('#main').classList.contains('settings-active')`, '返回工作区');
  ok(await ev(`window.__vis.join(',') === 'true,false' && document.activeElement === window.__before`), '关闭发出 false 并归还焦点');
  const layoutAfter = await ev(`JSON.stringify({ codeHidden: __loom.app.ui.codeHidden, codeClass: document.getElementById('code').className, codeDisplay: getComputedStyle(document.getElementById('code')).display, center: getComputedStyle(document.getElementById('center')).display, sash: [...document.querySelectorAll('#main > .col-sash')].map((e) => ({ hidden: e.hidden, display: getComputedStyle(e).display })) })`);
  ok(await ev(`getComputedStyle(document.getElementById('center')).display !== 'none' && getComputedStyle(document.getElementById('code')).display !== 'none' && [...document.querySelectorAll('#main > .col-sash')].filter((e) => !e.hidden).every((e) => getComputedStyle(e).display !== 'none') && document.getElementById('files').hidden`), '返回后终端、编辑器与分栏恢复（' + layoutAfter + '）');
  const ctxAfter = await ev(`JSON.stringify({ tabs: __loom.app.ui.contexts[${JSON.stringify(K.web)}].tabs.map((t) => t.id), active: __loom.app.ui.contexts[${JSON.stringify(K.web)}].active })`);
  ok(ctxAfter === ctxBefore, '设置开关/返回不销毁会话标签与活动标签');
  await until(`!document.querySelector('.toast')`, '等设置失败提示自然消失后拍返回状态');
  await shot('sidebar-return');
  ok(await ev(`window.loom.command('settingsPanel') === true`), '真实 settingsPanel 命令再次打开设置');
  await until(`!document.querySelector('#settings').hidden && document.querySelector('#main').classList.contains('settings-active')`, '设置页再次显示');
  await key('Escape');
  await until(`document.querySelector('#settings').hidden && !document.querySelector('#main').classList.contains('settings-active')`, 'Esc 从设置返回工作区');
  ok(await ev(`window.__vis.join(',') === 'true,false,true,false'`), '设置可见性事件成对发出');
  const ctxAfterEsc = await ev(`JSON.stringify({ tabs: __loom.app.ui.contexts[${JSON.stringify(K.web)}].tabs.map((t) => t.id), active: __loom.app.ui.contexts[${JSON.stringify(K.web)}].active })`);
  ok(ctxAfterEsc === ctxBefore, '第二次关闭设置仍不销毁会话标签');

  console.log('5. 总览跨 Workspace/context 精确定位；主导航保持两层');
  await ev(`__loom.switchWorkspace(${JSON.stringify(twin.id)},${JSON.stringify(K.api)})`);
  await focusAgent(run1);
  await until(`__loom.app.wsId===${JSON.stringify(wsId)} && __loom.app.ui.ctx===${JSON.stringify(K.web)} && document.activeElement?.closest('.pane')?.dataset.term===${JSON.stringify(term1)}`, '总览按 Agent 原 ws/context 定位终端');
  ok(await ev(`!document.querySelector('#sidebar [data-ctx]') && document.querySelectorAll('#sidebar .agent-row').length===2`), '跨 Workspace 导航只显示当前工作区的 Agent，不恢复旧根目录树');

  const MIN5 = 5 * 60e3, H20 = 20 * 3600e3, D3 = 3 * 86400e3, D9 = 9 * 86400e3;
  const dense = [
    ['codex', 'working', '整理项目技术方案与实施进度 - 已完成设计与测试', MIN5, 'gpt-6.1-sol'],
    ['claude', 'waiting', '侧边栏布局与交互调整', H20],
    ['codex', 'done', 'Mac 机器资源监控', D9],
    ['claude', 'done', '一段超过侧边栏宽度的标题，用来检查省略和状态位置 - 这是后面的摘要，也一样很长很长很长', D3],
  ];
  for (const [process, state, title, age, model] of dense) {
    const t = await apiPost('/api/terminals', { ws: wsId, cwd: roots.web });
    await apiPost(`/__mock/terminals/${t.id}/foreground`, { process, state, title, stateAt: new Date(Date.now() - age).toISOString(), ...(model ? { model } : {}) });
  }
  await ev(`__loom.sidebar.refreshAgentTerminals()`);
  await until(`document.querySelector('.ws-card[data-active="true"]')?.querySelectorAll('.agent-row').length===6`, '六个 Agent 的密集侧栏');
  ok(await ev(`(() => {
    const card=document.querySelector('.ws-card[data-active="true"]'), rows=[...card.querySelectorAll('.agent-row')];
    const boxes=rows.map((r)=>r.getBoundingClientRect());
    return card.querySelector('.ws-row .nm').getBoundingClientRect().width >= 32
      && boxes.every((r,i)=>r.height===30 && (!i || Math.abs(r.top-boxes[i-1].bottom-2)<=1))
      && rows.every((r)=>{const t=r.querySelector('.agent-title');return t.scrollWidth<=t.clientWidth+1 && getComputedStyle(t.querySelector('.agent-title-topic')).textOverflow==='ellipsis';});
  })()`), '密集 Agent 列表保持 30px 行高、2px 行距，长标题省略且保留状态列');

  // In a dense list the status and time stay visible as the topic shrinks.
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 900, y: 600 });
  const rowOf = (t) => `([...document.querySelectorAll('.ws-card[data-active="true"] .agent-row')].find((r) => r.textContent.includes(${JSON.stringify(t)})))`;
  const timeOf = (t) => ev(`${rowOf(t)}?.querySelector('.agent-trailing')?.title.split(' · ').at(-1) ?? null`);
  ok(await timeOf('整理项目技术方案') === '5m' && await timeOf('侧边栏布局') === '20h' && await timeOf('Mac 机器资源监控') === '9d' && await timeOf('一段超过侧边栏宽度') === '3d',
    '手动 Agent 行右侧的相对时间取自它最近一次状态信号：5m / 20h / 9d / 3d');
  ok(await ev(`(() => { const r = ${rowOf('整理项目技术方案')}; return r.querySelector('.agent-model')?.textContent === '6.1 sol' && r.querySelector('.agent-model')?.title === 'gpt-6.1-sol' && [...document.querySelectorAll('.ws-card[data-active="true"] .agent-row .agent-model')].length === 1; })()`), '只有运行中的行显示模型名（gpt-6.1-sol）');
  const col = await ev(`(() => {
    const row = ${rowOf('整理项目技术方案')}, rb = row.getBoundingClientRect();
    const time = row.querySelector('.agent-trailing').getBoundingClientRect();
    const long = ${rowOf('一段超过侧边栏宽度')}, lb = long.getBoundingClientRect();
    const lt = long.querySelector('.agent-trailing'), ltb = lt.getBoundingClientRect(), topic = long.querySelector('.agent-title-topic');
    const ts = getComputedStyle(row.querySelector('.agent-trailing')), ms = getComputedStyle(row.querySelector('.agent-model'));
    const status = row.querySelector('.st').getBoundingClientRect(), longStatus = long.querySelector('.st').getBoundingClientRect();
    return { timeRightGap: status.left - time.right, longRightGap: longStatus.left - ltb.right,
      statusInset: rb.right - status.right, longStatusInset: lb.right - longStatus.right, longTimeW: ltb.width,
      timeClipped: lt.scrollWidth > lt.clientWidth, titleTruncated: topic.scrollWidth > topic.clientWidth,
      timeFont: ts.fontSize, tabular: ts.fontVariantNumeric, modelFont: ms.fontSize, modelFamily: ms.fontFamily.slice(0, 40) };
  })()`);
  ok(Math.abs(col.statusInset - col.longStatusInset) <= 1 && col.statusInset >= 0 && col.statusInset <= 9
    && Math.abs(col.timeRightGap - col.longRightGap) <= 1 && col.timeRightGap > 0 && col.timeRightGap <= 9
    && col.longTimeW >= 12 && !col.timeClipped && col.titleTruncated
    && col.tabular.includes('tabular-nums') && /mono/i.test(col.modelFamily),
    `长标题省略，末列仍对齐且数字等宽。${JSON.stringify(col)}`);
  ok(await ev(`(() => {
    const row = ${rowOf('整理项目技术方案')};
    const lead = row.querySelector('.agent-title-lead'), tail = row.querySelector('.agent-title-tail');
    return lead.textContent === '整理项目技术方案与实施进度' && tail.textContent === ' - 已完成设计与测试'
      && getComputedStyle(lead).color !== getComputedStyle(tail).color;
  })()`), '会话标题和摘要有不同的文字色阶');
  ok(await ev(`(() => {
    const done = ${rowOf('Mac 机器资源监控')}.querySelector('.st'), run = ${rowOf('整理项目技术方案')}.querySelector('.st'), ask = ${rowOf('侧边栏布局')}.querySelector('.st');
    return done.classList.contains('seen') && run.classList.contains('active') && ask.classList.contains('waiting')
      && [done, run, ask].every(st => st.getBoundingClientRect().width >= 8)
      && new Set([done, run, ask].map(st => getComputedStyle(st).color)).size > 1;
  })()`), '已完成、运行、等候三种状态均可辨认');
  ok(await ev(`!document.querySelector('.ws-card[data-active="true"] .ws-row > .st').checkVisibility()`), '工作区展开时不重复展示子会话状态');
  // Single click selects (11-08: 侧栏点击跳转默认关闭); the focused row is one step above its card, not a dark band.
  await clickAt(rowOf('Mac 机器资源监控'));
  await until(`${rowOf('Mac 机器资源监控')}?.getAttribute('aria-selected') === 'true'`, '单击选中一行 Agent');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 900, y: 600 });
  ok(await ev(`(() => {
    const row = ${rowOf('Mac 机器资源监控')}, idle = ${rowOf('侧边栏布局')};
    return row.getAttribute('aria-selected') === 'true' && getComputedStyle(row, '::before').display === 'none'
      && getComputedStyle(row).backgroundColor !== getComputedStyle(idle).backgroundColor
      && row.querySelector('.agent-trailing').checkVisibility();
  })()`), '选中会话有独立底色，保留末列，无额外竖线');
  await shot('dense-sidebar');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  console.error('Sidebar state:', JSON.stringify(await ev(`(() => ({
    ws: __loom.app.wsId,
    rows: [...document.querySelectorAll('.ws-card')].map((c) => ({ id: c.dataset.wsCard, text: c.textContent,
      title: c.querySelector('.ws-row .nm')?.getBoundingClientRect().toJSON(),
      identity: c.querySelector('.ws-identity')?.getBoundingClientRect().toJSON(),
      row: c.querySelector('.ws-row')?.outerHTML }))
  }))()`)));
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors;
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（orca-sidebar v2）失败' : `E2E（orca-sidebar v2）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
