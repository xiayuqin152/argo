#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// End-to-end check of the v2 Orca-style sidebar, the in-tab Agent session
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
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; }` });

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
  // A coordinate click can land before the overview settles under load; the
  // observable completion is the overlay closing.
  for (let i = 0; i < 30; i++) {
    await click(card);
    await sleep(100);
    if (await ev(`document.querySelector('#overview').hidden`)) return;
  }
  throw new Error('总览 Agent 卡片点击后没有关闭总览');
}
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web, tools: 'root:' + roots.tools, task: 'task:feat-billing', container: 'root:' + roots.container };
const tabEl = (id) => `document.querySelector(${JSON.stringify(`.tab[data-tab="tab-${id}"]`)})`;
const tabLabel = (id) => q(`.tab[data-tab="tab-${id}"] .label`);
const renameInput = '.tab-rename';
const paneFor = (run, view) => q(`.agent-session-pane[data-run="${run}"][data-view="${view}"]`);
const paneVisible = (run, view) => `(() => { const e = ${paneFor(run, view)}; return !!e && e.offsetParent !== null; })()`;
const paneReady = (run, view) => `(() => { const e = ${paneFor(run, view)}; return !!e && e.offsetParent !== null && !!e.querySelector('.asp-title, .asp-empty'); })()`;
const reveal = (key) => ev(`__loom.term.revealPane(${JSON.stringify(key)}, { focus: true })`);
const sessionKey = (run, view) => `agent-session:${run}@${view}`;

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
  ok(await ev(`document.querySelector('.sb-head .count-pill')?.textContent === '3'`), '项目头显示 Project 数量');
  ok(await ev(`document.querySelectorAll('#sidebar .project-row').length===3 && document.querySelectorAll('#sidebar .ws-row').length===3 && !document.querySelector('#sidebar [data-ctx]')`), '主侧栏只有 Project → Workspace，不展开 roots/tasks');
  ok(await ev(`(() => {const r=document.querySelector('.project-row'),s=getComputedStyle(r);return s.fontSize==='14px'&&s.fontWeight==='600'&&r.getBoundingClientRect().height===28;})()`), '项目名增至 14px/600，保留 28px 行高');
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
  ok(await ev(`(() => {const r=document.querySelector('.ws-row[aria-selected="true"]'); const card=r.closest('.ws-card'); const cs=getComputedStyle(card); return card.dataset.active==='true' && cs.transform==='none' && cs.boxShadow!=='none' && !cs.boxShadow.includes('inset');})()`), '选中 Workspace 整张卡片无位移，使用 Orca 卡片的低位软阴影');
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

  console.log('2. 会话团队标签：没有第四栏，没有 history 记录页');
  await ev(`__loom.switchContext(${JSON.stringify(K.web)})`);
  const had = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newAgent('claude')`);
  const run1 = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}')).json(); return j.find((t) => t.agent && !${JSON.stringify([...had])}.includes(t.id))?.agent.run; })()`, 'Agent One 终端');
  const term1 = (await ev(`(() => { for (const [id, t] of __loom.app.terms) if (t.agent && t.agent.run === ${JSON.stringify(run1)}) return id; })()`));
  await ev(`__loom.term.newAgent('codex')`);
  const run2 = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}')).json(); return [...new Set(j.filter((t) => t.agent && !${JSON.stringify([...had])}.includes(t.id)).map((t) => t.agent.run))].find((r) => r !== ${JSON.stringify(run1)}); })()`, 'Agent Two 终端');
  const term2 = (await ev(`(() => { for (const [id, t] of __loom.app.terms) if (t.agent && t.agent.run === ${JSON.stringify(run2)}) return id; })()`));
  ok(await until(`document.querySelector('.agent-row .logo[data-cli="claude"] path[fill="#D97757"]') && document.querySelector('.agent-row .logo[data-cli="codex"] path[fill="currentColor"]')`, 'Claude/Codex 图标'), '侧边栏使用 Orca 的 Claude 放射花和单色 OpenAI 图标');
  ok(await ev(`(async () => { await document.fonts.load('14px Geist'); return document.fonts.check('14px Geist') && getComputedStyle(document.querySelector('.project-row')).fontFamily.startsWith('Geist'); })()`), 'Geist 本地字体加载成功，项目与 Tab 共用 Orca 字体');
  ok(await ev(`(() => { const logo=document.querySelector('.tab .logo[data-cli="codex"]'); return logo && getComputedStyle(logo).width==='12px' && getComputedStyle(document.querySelector('.tab')).letterSpacing==='0.12px'; })()`), 'Tab 的 Codex 图标为 12px，字间距为 .01em');
  ok(await ev(`(() => { const card=document.querySelector('.ws-card[data-active="true"]'); return card.querySelectorAll('.agent-row').length===2 && card.querySelector('.ws-host-pill')?.textContent==='本地'; })()`), '选中卡片包含工作区、主机徽章和两个 Agent');
  // Orca geometry, measured on its capture at 2x (CSS px; the card is 10px round, an Agent row 6px):
  // workspace icon and meta chip start together with the title 18px to their right; the Agent list is
  // inset to the content area (rows 30px from the card's left edge, 9px from its right); 「N agents」
  // starts 8px into that list, and each row is dot 10 + 4 + logo 13 + 4 + title, 24px high.
  ok(await ev(`(() => {
    const card = document.querySelector('.ws-card[data-active="true"]'), cr = card.getBoundingClientRect();
    const box = (s) => card.querySelector(s).getBoundingClientRect();
    const center = (r) => r.y + r.height / 2;
    const title = box('.ws-row .nm'), meta = box('.ws-meta'), host = box('.ws-row > .ic');
    return Math.abs(host.x - meta.x) <= 2 && Math.abs(title.x - meta.x - 18) <= 2
      && Math.abs(card.querySelector('.ws-row > .ic').getBoundingClientRect().width - 12) <= .01
      && Math.abs(card.querySelector('.ws-host-pill').getBoundingClientRect().x - meta.x) <= .01;
  })()`), '按 Orca 层级对齐：主机图标与元信息同起点，工作区标题在其右 18px');
  ok(await ev(`(() => {
    const card = document.querySelector('.ws-card[data-active="true"]'), cr = card.getBoundingClientRect();
    const box = (s) => card.querySelector(s).getBoundingClientRect();
    const center = (r) => r.y + r.height / 2;
    const row = box('.agent-row'), st = box('.agent-row > .st'), logo = box('.agent-row .logo'), label = box('.agent-row .agent-title');
    const count = box('.ws-agents-toggle span'), toggle = box('.ws-agents-toggle');
    return Math.abs(row.x - cr.x - 30) <= 1 && Math.abs(cr.right - row.right - 9) <= 1 && row.height === 24
      && Math.abs(toggle.x - row.x) <= .01 && Math.abs(toggle.right - row.right) <= .01
      && Math.abs(count.x - row.x - 8) <= 1
      && Math.abs(st.x - row.x - 3) <= .5 && st.width === 10 && Math.abs(logo.x - st.right - 4) <= .5 && logo.width === 13 && logo.height === 13
      && Math.abs(center(logo) - center(label)) <= 1;
  })()`), 'Agent 行缩进到内容区（距卡片左 30px、右 9px），「N agents」与行同左缘；状态点 10px + 4 + 图标 13px，24px 行中图标与文字同中线');
  ok(await ev(`(() => {
    const card = document.querySelector('.ws-card[data-active="true"]');
    const radius = (e) => parseFloat(getComputedStyle(e).borderTopLeftRadius);
    return radius(card) === 10 && radius(card.querySelector('.agent-row')) === 6;
  })()`), '卡片圆角 10px，Agent 行圆角 6px（Orca rounded-lg / rounded-sm）');
  ok(await ev(`(() => {
    const card = document.querySelector('.ws-card[data-active="true"]'), cr = card.getBoundingClientRect(), tree = document.querySelector('.sb-tree');
    return Math.abs(card.querySelector('.ws-row').getBoundingClientRect().x - cr.x - 7) <= .01
      && Math.abs(tree.getBoundingClientRect().left + tree.clientWidth - cr.right - 4) <= .01;
  })()`), '卡片右缘距树区内缘 4px；工作区行从卡片内 7px 起');
  const pillStyle = await ev(`(() => { const s = getComputedStyle(document.querySelector('.ws-card[data-active="true"] .ws-host-pill')); return { h: s.height, bw: s.borderTopWidth, pl: s.paddingLeft, pr: s.paddingRight, fs: s.fontSize, fw: s.fontWeight, r: s.borderTopLeftRadius }; })()`);
  ok(pillStyle.h === '16px' && pillStyle.bw === '1px' && pillStyle.pl === '6px' && pillStyle.pr === '6px' && pillStyle.fs === '10px' && pillStyle.fw === '500' && pillStyle.r === '4px', `meta 芯片：高 16、1px 边框、左右 6px、10px/500、圆角 4（${JSON.stringify(pillStyle)}）`);
  await ev(`document.querySelector('.ws-card[data-active="true"] .ws-agents-toggle').click()`);
  ok(await until(`document.querySelector('.ws-card[data-active="true"] .ws-agents-toggle[aria-expanded="false"]') && !document.querySelector('.ws-card[data-active="true"] .agent-row')`, '折叠 Agent'), 'Agent 计数行可独立折叠列表');
  await ev(`document.querySelector('.ws-card[data-active="true"] .ws-agents-toggle').click()`);
  ok(await until(`document.querySelector('.ws-card[data-active="true"]').querySelectorAll('.agent-row').length===2`, '展开 Agent'), '再次展开保留两个 Agent');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: H, deviceScaleFactor: 1, mobile: false });
  await ev(`document.querySelector('#sidebar').style.width = '220px'`);
  ok(await ev(`(() => {
    const sb = document.querySelector('#sidebar'), card = document.querySelector('.ws-card[data-active="true"]');
    const x = (s) => card.querySelector(s).getBoundingClientRect().x;
    return sb.scrollWidth <= sb.clientWidth && Math.abs(x('.ws-row > .ic')-x('.ws-meta')) <= 2
      && Math.abs(x('.ws-agents-toggle span') - x('.ws-meta') - 3) <= 1.5
      && [...card.querySelectorAll('.agent-row')].every((r) => r.getBoundingClientRect().right <= sb.getBoundingClientRect().right);
  })()`), '220px 窄侧栏仍保持 Orca 层级对齐（元信息与图标同起点，「N agents」文字在其右 3px），Agent 行没有横向溢出');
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
  ok(await ev(`document.querySelectorAll('.pane-term .pane-head [aria-label="向右拆分"], .pane-term .pane-head [aria-label="向下拆分"], .pane-term .pane-head [aria-label="关闭终端"]').length === 0 && !!document.querySelector('.tabbar [aria-label="窗格布局"]') && !!document.querySelector('.tab button.close')`), '终端标题栏移除重复的拆分与关闭按钮，顶部布局与标签关闭入口保留');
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
  ok(await ev(`(()=>{const r=document.querySelector('.agent-row[data-id="agent:${term1}"]');return !!r&&!!r.querySelector('.st')&&!!r.querySelector('.nm')&&/^(now|\\d+[mhd])$/.test(r.querySelector('.agent-time')?.textContent||'');})()`), 'Agent 行包含状态、标题与右侧的相对时间（now / 5m / 3h / 2d）');
  // OR-006: a completed, unseen Agent is pinned; opening it marks it seen and
  // must keep its row in place instead of dropping it below running rows.
  const sidebarAgentOrder = () => ev(`[...document.querySelectorAll('#sidebar .agent-row')].map(r=>r.dataset.id).join(',')`);
  await ev(`Object.assign(window.__extra[${JSON.stringify(run1)}], { state: 'done', stateText: '已完成', stateStartedAt: new Date().toISOString(), unread: true }); __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`!!document.querySelector(${JSON.stringify('.agent-row[data-id="agent:' + term1 + '"].unread')})`, '完成未读 Agent 标为未读');
  // Orca WorktreeTitleInlineRename: a read Workspace title is regular at foreground/80, one with an unread Agent semibold and full.
  const wsTitleStyle = (sel) => ev(`(() => { const r = document.querySelector(${JSON.stringify(sel)}); const s = getComputedStyle(r.querySelector('.nm')); return { unread: r.classList.contains('unread'), weight: s.fontWeight, lh: s.lineHeight, color: s.color }; })()`);
  const unreadTitle = await wsTitleStyle('.ws-card[data-active="true"] .ws-row');
  const readTitle = await wsTitleStyle(`.ws-row[data-id="ws:${twin.id}"]`);
  ok(unreadTitle.unread && unreadTitle.weight === '600' && unreadTitle.lh === '20px' && unreadTitle.color === 'rgb(250, 250, 250)', `有未读 Agent 的工作区标题：600、行高 20px、foreground 不透明（${JSON.stringify(unreadTitle)}）`);
  ok(!readTitle.unread && readTitle.weight === '400' && readTitle.lh === '20px' && /\/ 0\.8\)$/.test(readTitle.color), `已读工作区标题：400、行高 20px、foreground/80（${JSON.stringify(readTitle)}）`);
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
  const debug = await ev(`({ terms: [...__loom.app.terms.values()].filter(t=>t.agent).map(t=>({id:t.id,created:t.created,ws:t.ws})), extra: window.__extra, cards: [...__loom.app.agents.values()].map(a=>({run:a.run,terminal:a.terminal,state:a.state,unread:a.unread,updated:a.updated,stateStartedAt:a.stateStartedAt})) })`);
  ok(afterOrder === pinnedOrder, `OR-006：点击查看已完成的 Agent 不改变侧栏顺序（${pinnedOrder} -> ${afterOrder}; ${JSON.stringify(debug)}）`);
  await ev(`window.__extra[${JSON.stringify(run1)}].state='working'; window.__extra[${JSON.stringify(run1)}].queued=2; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`document.querySelector('.ws-row[data-id="ws:${wsId}"]').getAttribute('aria-label').includes('运行中')`, 'Workspace 运行聚合');
  ok(await ev(`document.querySelector('.project-row[data-id="project:${ws.projectId}"]').getAttribute('aria-label').includes('2 排队') && !!document.querySelector('.ws-row[data-id="ws:${wsId}"] .st.active')`), 'Project/Workspace 聚合运行与队列状态，读屏可读');
  await ev(`__loom.sidebar.openActivities(__loom.app.ws)`, { await: false });
  await until(`!!document.querySelector('.dialog [data-run="${run1}"] .dq-badge')`, '活动会话保留 delivery 队列徽标');
  ok(await ev(`document.querySelectorAll('.dialog .activity-entry').length<=3 && document.querySelectorAll('#sidebar .agent-row').length===2`), '活动会话按需显示少量 Agent，主导航 Agent 行不重复');
  await key('Escape');
  await ev(`window.__extra[${JSON.stringify(run1)}].state='waiting'; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`!!document.querySelector('.ws-row[data-id="ws:${wsId}"] .needs-you')`, '等你回答聚合');
  ok(await ev(`!!document.querySelector('.project-row[data-id="project:${ws.projectId}"] .needs-you')`), 'Project/Workspace 都汇总等待状态');
  await ev(`window.__extra[${JSON.stringify(run1)}].state='complete'; window.__extra[${JSON.stringify(run1)}].queued=0; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  ok(await ev(`document.querySelector('.tab[data-tab="tab-${term1}"] .st-btn')?.getAttribute('aria-label')?.includes('Agent 会话信息') && !document.querySelector('.tab[data-tab="tab-${term1}"] .st-btn')?.getAttribute('aria-label')?.includes('团队')`), '普通 Agent 的终端状态按钮写会话信息');
  ok(await ev(`document.querySelector('.tab[data-tab="tab-${term2}"] .st-btn')?.getAttribute('aria-label')?.includes('团队会话')`), '显式 Leader 的终端状态按钮写团队会话');
  // ordinary sidebar click focuses the terminal and opens no other surface
  await focusAgent(run1);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(term1)}`, '总览选择 Agent 聚焦其终端');
  ok(await ev(`!document.querySelector('#drawer') && !document.querySelector('aside#drawer') && document.querySelectorAll('.agent-session-pane').length === 0`), '默认点击不创建旧第四栏或会话标签');
  // open team; second identical event must reuse the tab
  await ev(`__emitSession(${JSON.stringify(run1)}, 'team')`);
  await until(paneReady(run1, 'team'), 'Agent One 团队/信息标签打开');
  await ev(`__emitSession(${JSON.stringify(run1)}, 'team')`);
  await sleep(400);
  ok(await ev(`__countSessionTabs(${JSON.stringify(run1)}, 'team') === 1`), '同一 run+view 复用已开标签');
  ok(await ev(`!document.querySelector('#drawer') && !document.querySelector('aside#drawer')`), '没有 aside#drawer，也没有第四栏');
  ok(await ev(`document.querySelector('.agent-session-pane[data-run="${run1}"] .asp-title')?.textContent === '会话信息'`), '普通 Agent 的入口叫「会话信息」，不冒充团队');
  ok(await ev(`!document.querySelector('.agent-session-pane[data-run="${run1}"]').textContent.includes('主 Agent')`), '缺省 leader 不显示「主 Agent」');
  // A history event from an older caller must not open a transcript page;
  // the live team view remains the only session surface.
  await ev(`__emitSession(${JSON.stringify(run1)}, 'history')`);
  await sleep(300);
  ok(await ev(`__countSessionTabs(${JSON.stringify(run1)}, 'history') === 0 && !document.querySelector('.agent-session-pane[data-view="history"]')`), 'history 事件不创建会话记录标签');
  ok(await ev(`__countSessionTabs(${JSON.stringify(run1)}, 'team') === 1`), 'team 标签保持唯一会话视图');
  // explicit Leader can use team wording
  await ev(`__emitSession(${JSON.stringify(run2)}, 'team')`);
  await until(paneReady(run2, 'team'), 'Lead Two 团队标签打开');
  ok(await ev(`document.querySelector('.agent-session-pane[data-run="${run2}"] .asp-title')?.textContent === '团队'`), 'leader===true 才用「团队」');
  await until(`!!${byText(`.agent-session-pane[data-run="${run2}"] .agent-list .list-row`, '主 Agent')}`, 'Leader 成员列表加载');
  ok(true, '显式 Leader 才显示「主 Agent」');
  await shot('agent-leader');

  console.log('2b. 团队标签与主 Agent 同名：双击/菜单入口、IME 与实时刷新');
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
  await dblclick(q('.tab[aria-selected="true"] .label'));
  await until(`${q(renameInput)} && document.activeElement === ${q(renameInput)}`, '团队标签双击进入重命名');
  ok(await ev(`${q(renameInput)}.value === 'Lead Two'`), '团队重命名只编辑主 Agent 的会话名，不带团队前缀');
  await ev(`(() => {
    const i = ${q(renameInput)};
    window.__teamRenameInput = i;
    i.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true, data: '' }));
    i.value = '中文团队';
    i.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: true, data: '中文团队' }));
    i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
  })()`);
  ok(await ev(`!!${q(renameInput)} && ${q(renameInput)}.value === '中文团队'`), '组字 Escape 只取消候选，不退出团队重命名');
  await ev(`${q(renameInput)}.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }))`);
  await ev(`window.__extra[${JSON.stringify(run2)}].activity = '实时刷新'; __loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  await until(`__loom.app.agents.get(${JSON.stringify(run2)})?.activity === '实时刷新'`, '组字中的 Agent 实时推送');
  await ev(`__loom.term.refreshAgentState()`);
  await sleep(250);
  ok(await ev(`${q(renameInput)} === window.__teamRenameInput && ${q(renameInput)}.isConnected && document.activeElement === ${q(renameInput)} && ${q(renameInput)}.value === '中文团队'`), '实时刷新不替换组字输入框、不吞焦点或草稿');
  ok(await ev(`window.__extra[${JSON.stringify(run2)}].title === 'Lead Two'`), '选字 Enter 与刷新都没有提交旧名之外的标题');
  await ev(`(() => {
    const i = ${q(renameInput)};
    i.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '中文团队' }));
    window.__teamRedispatchPrevented = !i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 13, isComposing: false, bubbles: true, cancelable: true }));
  })()`);
  ok(await ev(`window.__teamRedispatchPrevented && ${q(renameInput)} === window.__teamRenameInput`), 'WebKit compositionend 后的裸 Enter 重派发被吞掉');
  await key('Enter');
  await until(`!${q(renameInput)} && __loom.app.agents.get(${JSON.stringify(run2)})?.title === '中文团队'`, '候选结束后正常 Enter 保存团队会话名');
  await until(`__loom.term.paneOf(${JSON.stringify(term2)})?.label() === '中文团队'`, '主 Agent 标签同步为同一个中文名');
  ok(await ev(`document.querySelector('.tab[aria-selected="true"] .label')?.textContent.includes('中文团队')`), '团队标签显示同一个中文名');

  const teamMenuRename = async () => {
    await ev(`(() => { const t = document.querySelector('.tab[aria-selected="true"]'); const r = t.getBoundingClientRect(); t.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: r.left + 30, clientY: r.top + 10 })); })()`);
    await until(`!!document.querySelector('.menu')`, '团队标签右键菜单');
    ok(await ev(`!!${byText('.menu [role=menuitem]', '重命名')}`), '团队标签菜单有明确的重命名入口');
    await click(byText('.menu [role=menuitem]', '重命名'));
    await until(`!!${q(renameInput)}`, '菜单进入团队重命名');
  };
  await teamMenuRename();
  await ev(`(() => { const i = ${q(renameInput)}; i.value = '不应保存'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await key('Escape');
  await until(`!${q(renameInput)}`, '普通 Escape 取消团队重命名');
  ok(await ev(`__loom.app.agents.get(${JSON.stringify(run2)})?.title === '中文团队'`), '普通 Escape 保留已经保存的中文名');
  await teamMenuRename();
  await ev(`(() => { const i = ${q(renameInput)}; i.value = 'Lead Two'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await key('Enter');
  await until(`!${q(renameInput)} && __loom.app.agents.get(${JSON.stringify(run2)})?.title === 'Lead Two'`, '普通 Enter 保存并恢复夹具原名');
  await click(q(`.agent-session-pane[data-run="${run2}"] button[title="重命名这个 Agent"]`));
  await until(`!!document.querySelector('.dialog input.text')`, '团队内重命名按钮打开共享对话框');
  ok(await ev(`document.querySelector('.dialog input.text').value === 'Lead Two'`), '团队内对话框也使用主 Agent 会话名');
  await ev(`(() => {
    const i = document.querySelector('.dialog input.text');
    i.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    i.value = '对话中文名';
    i.dispatchEvent(new InputEvent('input', { bubbles: true, isComposing: true, data: '对话中文名' }));
    for (const key of ['Escape', 'Enter']) i.dispatchEvent(new KeyboardEvent('keydown', { key, keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
  })()`);
  ok(await ev(`!!document.querySelector('.dialog input.text') && __loom.app.agents.get(${JSON.stringify(run2)})?.title === 'Lead Two'`), '共享重命名对话框的组字 Escape/Enter 不取消也不提交');
  await ev(`(() => {
    const i = document.querySelector('.dialog input.text');
    i.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '对话中文名' }));
    window.__dialogRedispatchPrevented = !i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 13, isComposing: false, bubbles: true, cancelable: true }));
  })()`);
  ok(await ev(`window.__dialogRedispatchPrevented && !!document.querySelector('.dialog input.text')`), '共享对话框吞掉 WebKit 裸 Enter 重派发');
  await key('Enter');
  await until(`!document.querySelector('.dialog') && __loom.app.agents.get(${JSON.stringify(run2)})?.title === '对话中文名'`, '共享对话框候选结束后正常 Enter 保存');
  await click(q(`.agent-session-pane[data-run="${run2}"] button[title="重命名这个 Agent"]`));
  await until(`!!document.querySelector('.dialog input.text')`, '再次打开共享重命名对话框');
  await ev(`(() => { const i = document.querySelector('.dialog input.text'); i.value = 'Lead Two'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await key('Enter');
  await until(`!document.querySelector('.dialog') && __loom.app.agents.get(${JSON.stringify(run2)})?.title === 'Lead Two'`, '共享对话框普通 Enter 保存并恢复夹具原名');
  await click(q(`.agent-session-pane[data-run="${run2}"] button[title="重命名这个 Agent"]`));
  await until(`!!document.querySelector('.dialog input.text')`, '普通 Escape 用例打开共享对话框');
  await key('Escape');
  await until(`!document.querySelector('.dialog')`, '共享重命名对话框普通 Escape 正常取消');
  await ev(`window.fetch = window.__realTeamRenameFetch`);

  // member detail + back, with two panes kept separate
  await reveal(sessionKey(run1, 'team'));
  await click(`${byText(`.agent-session-pane[data-run="${run1}"][data-view="team"] .agent-list .list-row`, '子任务 A')}`);
  await until(`!!document.querySelector('.agent-session-pane[data-run="${run1}"] .asp-back-row')`, '成员详情在标签内打开');
  ok(await ev(`document.querySelector('.agent-session-pane[data-run="${run1}"][data-view="team"]').textContent.includes('子任务 A')`), '成员详情显示真实成员信息');
  ok(await ev(`document.querySelector('.agent-session-pane[data-run="${run1}"][data-view="team"]').querySelectorAll('.timeline,.tl-msg,.tl-step').length === 0`), '成员详情不复制原生回复/skill/工具日志');
  await until(`!![...document.querySelectorAll('.agent-session-pane[data-run="${run1}"][data-view="team"] .list-row')].find((b) => b.textContent.includes('app.js') && b.querySelector('.plus'))`, '成员改动以结构化列表显示');
  ok(true, '成员改动仍以结构化列表保留');
  await reveal(sessionKey(run2, 'team'));
  ok(await ev(`!document.querySelector('.agent-session-pane[data-run="${run2}"] .asp-back-row')`), '另一个 run 的标签不串成员详情');
  await reveal(sessionKey(run1, 'team'));
  ok(await ev(`!!document.querySelector('.agent-session-pane[data-run="${run1}"] .asp-back-row')`), '切回原 run 后详情状态仍在');
  await click(`document.querySelector('.agent-session-pane[data-run="${run1}"][data-view="team"] .asp-back-row button')`);
  await until(`!!${byText(`.agent-session-pane[data-run="${run1}"][data-view="team"] .agent-list .list-row`, '子任务 A')}`, '返回成员列表');
  // AG-19: an Agent without members still lists its own changes.
  await ev(`window.__details[${JSON.stringify(run1)}] = { ...window.__details[${JSON.stringify(run1)}], members: [] }; __loom.agents.refreshWs(${JSON.stringify(wsId)}); __emitSession(${JSON.stringify(run1)}, 'team')`);
  await until(`(() => { const p = document.querySelector('.agent-session-pane[data-run="${run1}"][data-view="team"]'); return !!p && !p.querySelector('.agent-list') && !![...p.querySelectorAll('.list-row')].find((b) => b.textContent.includes('app.js') && b.querySelector('.plus')); })()`, '无子 Agent 时显示自己的改动');
  ok(true, 'AG-19：没有子 Agent 时，会话信息里列出这个 Agent 自己的改动');
  await ev(`window.__details[${JSON.stringify(run1)}] = ${JSON.stringify(detail1)}; __loom.agents.refreshWs(${JSON.stringify(wsId)}); __emitSession(${JSON.stringify(run1)}, 'team')`);
  await until(`!!${byText(`.agent-session-pane[data-run="${run1}"][data-view="team"] .agent-list .list-row`, '子任务 A')}`, '恢复成员列表');
  console.log('3. 终端标签原位重命名：保存/取消/空值/IME/刷新与 blur 焦点');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  const beforeShells = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newTerminal()`);
  const shell1 = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}')).json(); return j.find((t) => !t.agent && !${JSON.stringify([...beforeShells])}.includes(t.id))?.id; })()`, 'shell 1');
  await until(`${tabEl(shell1)} && !!${tabEl(shell1)}.querySelector('.label')`, '标签 1');
  const before2 = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newTerminal()`);
  const shell2 = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}')).json(); return j.find((t) => !t.agent && !${JSON.stringify([...before2])}.includes(t.id))?.id; })()`, 'shell 2');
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
  await until(`(async () => (await (await fetch('/api/terminals/${shell1}')).json()).title === 'invoice review')()`, '服务端保存新标题');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)}`, '再次编辑');
  await type('cancelled title');
  await key('Escape');
  await until(`!${q(renameInput)}`, 'Esc 取消');
  ok((await ev(`(async () => (await (await fetch('/api/terminals/${shell1}')).json()).title)()`)) === 'invoice review', 'Esc 保留原名');
  // empty value is an explicit clear: it restores the automatic title
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell1)})`);
  await dblclick(tabLabel(shell1));
  await until(`${q(renameInput)}`, '空值用例进入编辑');
  await ev(`(() => { const i = document.querySelector('.tab-rename'); i.value = ''; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await key('Enter');
  await until(`!${q(renameInput)}`, '空值 Enter 退出编辑');
  await until(`(async () => { const j = await (await fetch('/api/terminals/${shell1}')).json(); return j.pinned === false && !j.title.includes('invoice review'); })()`, '空值清空保存为自动标题');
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
  await reveal('terminal:' + shell1);
  await until(`${q(renameInput)}`, '切回后 draft 仍在');
  ok(await ev(`${q(renameInput)}.value === 'blur failed' && ${q(renameInput)}.getAttribute('aria-invalid') === 'true'`), '失败后 draft 可恢复且标记错误');
  await click(q(renameInput));
  await key('Enter');
  await until(`(async () => (await (await fetch('/api/terminals/${shell1}')).json()).title === 'blur failed')()`, '修复后再次 Enter 保存');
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
  ok(await ev(`document.querySelector('.settings-title')?.textContent === '设置' && document.querySelector('.settings-sub')?.textContent.includes('Argo 设置') && !document.body.textContent.includes('工作区设置')`), '标题是「设置」（与命令、菜单同名），不暗示只影响当前工作区');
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
  ok(await ev(`!document.querySelector('.switch[data-key="confirmAgentEdits"]') && document.querySelector('.set-row.edit-confirm')?.textContent.includes('不在编辑器里替你接受')`), 'Agent 类别：改文件确认只说明由 Claude 自己的权限模式决定，没有开关（BG169-01）');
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
      && boxes.every((r,i)=>r.height===24 && (!i || Math.abs(r.top-boxes[i-1].bottom-2)<=1))
      && rows.every((r)=>{const t=r.querySelector('.agent-title');return t.scrollWidth<=t.clientWidth+1 && getComputedStyle(t.querySelector('.agent-title-topic')).textOverflow==='ellipsis';});
  })()`), '密集 Agent 列表保持 24px 行高、2px 行距，长标题省略且保留状态列');

  // Orca's compact row (WorktreeCard CompactAgentRow): dot, logo, 「标题 - 摘要」, the running model and a
  // right-aligned relative time; the focused row is only one step lighter than its card.
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 900, y: 600 });
  const rowOf = (t) => `([...document.querySelectorAll('.ws-card[data-active="true"] .agent-row')].find((r) => r.textContent.includes(${JSON.stringify(t)})))`;
  const timeOf = (t) => ev(`${rowOf(t)}?.querySelector('.agent-time')?.textContent ?? null`);
  ok(await timeOf('整理项目技术方案') === '5m' && await timeOf('侧边栏布局') === '20h' && await timeOf('Mac 机器资源监控') === '9d' && await timeOf('一段超过侧边栏宽度') === '3d',
    '手动 Agent 行右侧的相对时间取自它最近一次状态信号：5m / 20h / 9d / 3d');
  ok(await ev(`(() => { const r = ${rowOf('整理项目技术方案')}; return r.querySelector('.agent-model')?.textContent === 'gpt-6.1-sol' && [...document.querySelectorAll('.ws-card[data-active="true"] .agent-row .agent-model')].length === 1; })()`), '只有运行中的行显示模型名（gpt-6.1-sol）');
  const col = await ev(`(() => {
    const row = ${rowOf('整理项目技术方案')}, rb = row.getBoundingClientRect();
    const time = row.querySelector('.agent-time').getBoundingClientRect(), model = row.querySelector('.agent-model').getBoundingClientRect();
    const long = ${rowOf('一段超过侧边栏宽度')}, lb = long.getBoundingClientRect();
    const lt = long.querySelector('.agent-time'), ltb = lt.getBoundingClientRect(), topic = long.querySelector('.agent-title-topic');
    const ts = getComputedStyle(row.querySelector('.agent-time')), ms = getComputedStyle(row.querySelector('.agent-model'));
    return { timeRightGap: rb.right - time.right, modelToTime: time.left - model.right, longRightGap: lb.right - ltb.right, longTimeW: ltb.width,
      timeClipped: lt.scrollWidth > lt.clientWidth, titleTruncated: topic.scrollWidth > topic.clientWidth,
      timeFont: ts.fontSize, tabular: ts.fontVariantNumeric, modelFont: ms.fontSize, modelFamily: ms.fontFamily.slice(0, 40) };
  })()`);
  ok(Math.abs(col.timeRightGap - 3.5) <= .5 && Math.abs(col.modelToTime - 4) <= .5 && Math.abs(col.longRightGap - 3.5) <= .5 && col.longTimeW >= 12 && !col.timeClipped && col.titleTruncated
    && col.timeFont === '10px' && col.tabular.includes('tabular-nums') && col.modelFont === '10px' && /mono/i.test(col.modelFamily),
    `时间列贴右（行内右 3.5px）、模型在其左 4px；长标题被省略而时间列不被挤掉；10px、数字等宽、模型用等宽字体（${JSON.stringify(col)}）`);
  ok(await ev(`(() => {
    const alpha = (e) => { const m = getComputedStyle(e).color.match(/\\/\\s*([\\d.]+)\\)/); return m ? +m[1] : 1; };
    const row = ${rowOf('整理项目技术方案')};
    const lead = row.querySelector('.agent-title-lead'), tail = row.querySelector('.agent-title-tail');
    return lead.textContent === '整理项目技术方案与实施进度' && tail.textContent === ' - 已完成设计与测试'
      && Math.abs(alpha(lead) - .9) <= .01 && Math.abs(alpha(tail) - .65) <= .01
      && Math.abs(alpha(row.querySelector('.agent-time')) - .6) <= .01 && Math.abs(alpha(row.querySelector('.agent-model')) - .7) <= .01;
  })()`), '标题文字色阶：标题 muted/90，「 - 摘要」 muted/65；时间 muted/60，模型 muted/70');
  ok(await ev(`(() => {
    const px = (e, pseudo) => getComputedStyle(e, pseudo);
    const done = ${rowOf('Mac 机器资源监控')}.querySelector('.st'), run = ${rowOf('整理项目技术方案')}.querySelector('.st'), ask = ${rowOf('侧边栏布局')}.querySelector('.st');
    const ring = px(run, '::before');
    return done.classList.contains('complete') && px(done).width === '10px' && px(done).color === 'rgb(0, 188, 125)'
        && !!done.querySelector('svg circle[r="10"]') && !!done.querySelector('svg path[d="m9 12 2 2 4-4"]') && px(done.querySelector('svg')).strokeWidth === '2px'
      && run.classList.contains('active') && px(run).width === '10px' && ring.width === '6px' && ring.height === '6px' && ring.borderTopWidth === '2px' && ring.borderLeftColor === 'rgb(240, 177, 0)' && ring.borderTopColor === 'rgba(0, 0, 0, 0)'
      && ask.classList.contains('waiting') && ask.querySelector('svg path').getAttribute('d').startsWith('M2.992 16.342');
  })()`), '状态点：已完成 = 10px 圆环对勾（#00bc7d）；运行中 = 外盒 10px、6px 黄环（2px #f0b100，顶边透明）；等你回答 = 气泡问号');
  ok(await ev(`(() => { const st = document.querySelector('.ws-card[data-active="true"] .ws-row > .st'); return getComputedStyle(st).width === '12px'; })()`), '工作区行状态点用 Orca 的 12px 外盒（环 8px）');
  // Single click selects (11-08: 侧栏点击跳转默认关闭); the focused row is one step above its card, not a dark band.
  await clickAt(rowOf('Mac 机器资源监控'));
  await until(`${rowOf('Mac 机器资源监控')}?.getAttribute('aria-selected') === 'true'`, '单击选中一行 Agent');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 900, y: 600 });
  ok(await ev(`(() => {
    const parse = (c) => { const m = c.match(/color\\(srgb ([\\d.]+) ([\\d.]+) ([\\d.]+)(?: \\/ ([\\d.]+))?\\)/) || c.match(/rgba?\\((\\d+), (\\d+), (\\d+)(?:, ([\\d.]+))?\\)/); const k = c.startsWith('color(') ? 255 : 1; return { v: +m[1] * k, a: m[4] === undefined ? 1 : +m[4] }; };
    const over = (top, under) => top.a * top.v + (1 - top.a) * under;
    const side = parse(getComputedStyle(document.querySelector('#sidebar')).backgroundColor).v;
    const card = over(parse(getComputedStyle(document.querySelector('.ws-card[data-active="true"]')).backgroundColor), side);
    const row = ${rowOf('Mac 机器资源监控')};
    const sel = over(parse(getComputedStyle(row).backgroundColor), card);
    const lead = getComputedStyle(row.querySelector('.agent-title-lead')).color;
    return row.getAttribute('aria-selected') === 'true' && sel >= card && sel - card <= 3 && getComputedStyle(row, '::before').display === 'none' && lead === 'rgb(250, 250, 250)'
      && getComputedStyle(row.querySelector('.agent-time')).color.includes('0.7)');
  })()`), 'Agent 选中行：底色只比卡片亮 0~3 级（不再是 #353535 暗带），靠标题变亮（foreground）表示，无左轨');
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
