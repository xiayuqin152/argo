#!/usr/bin/env node
// The page side of the browser's page zoom (U148, D42), against a stand-in for the Mac shell:
//
//   1. The toolbar's pill: none at the plain 100% of adaptive mode, "67%" when the shell says so,
//      accented when the user chose the level (also at 100%), following the tab, ignoring events
//      that are not a zoom or belong to another workspace.
//   2. The pill's menu: Adaptive / 100% / zoom in / zoom out, the current choice marked; each entry
//      posts one `zoom` browser op for the tab and closes the menu.
//   3. ⌘= ⌘- ⌘0 (window.loom.command, as the Mac menu calls it) act on the focused browser pane and
//      decline everywhere else.
//   4. An Agent's terminal and the browser opened beside it split 40 : 60; a split the user makes
//      stays 50 : 50, and so does a browser opened beside a plain shell.
//
//   node web/dev/e2e-browser-zoom.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a throwaway HOME and a random
// port. window.webkit.messageHandlers.loom records every post in full and plays the shell's side of
// the test plays the shell's `zoom` events and seeds the tab catalog the server owns. Never touches a real Loom server.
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
const SHOTS = opt('--shots') || null;
const KEEP = argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-zoom-home-'));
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
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

// The shell's side of the exchange, installed before any page script runs: every post is kept whole.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__posts = [];
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', links: { '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11': { connection: 'live' } } };
  window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update'] } };
  window.__zoomPosts = () => window.__posts.filter((m) => m.type === 'browser' && m.op === 'zoom').map((m) => ({ tab: m.tab, action: m.action, ws: m.ws }));
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push(JSON.parse(JSON.stringify(m)));
  } } } };
})()` });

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

const tabOf = (id, extra = {}) => ({ id, owner: 'user', url: `https://console.example.com/${id}`, title: `控制台 ${id}`, ...extra });
const zoomEvent = (tab, level, mode, ws = '__loom.app.wsId') => ev(`window.loom.browser({ hostID: window.loomNative.hostID, type: 'zoom', ws: ${ws}, tab: ${JSON.stringify(tab)}, level: ${level}, mode: ${JSON.stringify(mode)} })`);
const pill = () => ev(`(() => { const b = document.querySelector('.bw-pane .bw-zoom'); return b ? { hidden: b.hidden, text: b.textContent, title: b.title, manual: b.classList.contains('manual'), aria: b.getAttribute('aria-label') } : null; })()`);
const menu = () => ev(`(() => { const m = document.querySelector('.menu[aria-label="网页缩放"]'); if (!m) return null;
  return [...m.children].map((c) => c.matches('hr') ? '-' : c.classList.contains('mh') ? { header: c.textContent } : { text: c.textContent, role: c.getAttribute('role'), checked: c.getAttribute('aria-checked') }); })()`);
const zoomPosts = () => ev('window.__zoomPosts()');

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'zoom', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  // A second workspace exists before the page loads, so switching is a real switch.
  const ws2 = await apiPost('/api/workspaces', { projectId: ws.projectId, name: 'other' });
  // An Agent's terminal and a plain shell, in two contexts, ready before the page loads.
  const agent = await apiPost('/api/agents', { ws: ws.id, cwd: roots.web, profile: 'claude', context: 'root:' + roots.web });
  const plain = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'plain', context: 'root:' + roots.api });
  const second = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  // The server owns the tab catalog: seed it with two tabs, as the Mac client would have registered them,
  // once the page has read the directory it starts with (a late first read would replace the seed).
  await until(`__loom.browser._debug.revision >= 1`, '页面读完了服务端的初始标签目录');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: [tabOf('tab-a'), tabOf('tab-b')], active: 'tab-a' });
  await until(`__loom.browser._debug.tabs.length === 2`, '页面收到播种的两个标签');
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-a' })`), '创建浏览器窗格');
  await until(`__loom.browser._debug.panes.values().next().value?.cur()?.id === 'tab-a' && !!document.querySelector('.bw-pane .bw-tab')`, '窗格显示服务端目录里的 tab-a');
  await sleep(300);

  console.log('1. 工具栏上的缩放药丸');
  let p = await pill();
  ok(p && p.hidden, '壳还没报缩放：没有药丸');
  await zoomEvent('tab-a', 1, 'adaptive');
  ok((await pill()).hidden, '自适应、100%：没有药丸（不缩放就没有东西可说）');
  await zoomEvent('tab-a', 0.67, 'adaptive');
  p = await pill();
  ok(!p.hidden && p.text === '67%' && !p.manual, `壳报 67% 自适应：药丸写 ${p.text}，不是手动样式`);
  ok(p.title.includes('自动适应') && p.aria === p.title, '提示与无障碍名称说明这是自动适应');
  await shot('pill-adaptive');
  await zoomEvent('tab-a', 1.1, 'manual');
  p = await pill();
  ok(!p.hidden && p.text === '110%' && p.manual && p.title.includes('手动'), '用户手动设的 110%：药丸写 110%，手动样式，提示写明手动');
  await zoomEvent('tab-a', 1, 'manual');
  p = await pill();
  ok(!p.hidden && p.text === '100%' && p.manual, '手动的 100% 仍有药丸（回到自适应的入口）');
  await zoomEvent('tab-a', 0.8, 'adaptive');
  await zoomEvent('tab-b', 0.75, 'manual');
  ok((await pill()).text === '80%', '另一个标签的缩放不改当前标签的药丸');
  await ev(`__loom.browser._debug.panes.values().next().value.show('tab-b')`);
  await until(`document.querySelector('.bw-pane .bw-zoom')?.textContent === '75%'`, '切到 tab-b：药丸跟着标签变成 75%');
  ok((await pill()).manual, 'tab-b 是手动缩放');
  await ev(`__loom.browser._debug.panes.values().next().value.show('tab-a')`);
  await until(`document.querySelector('.bw-pane .bw-zoom')?.textContent === '80%'`, '切回 tab-a：80%');
  const before = await pill();
  for (const bad of [
    `{ type: 'zoom', ws: __loom.app.wsId, tab: 'tab-a', level: 0, mode: 'adaptive' }`,
    `{ type: 'zoom', ws: __loom.app.wsId, tab: 'tab-a', level: 'x', mode: 'manual' }`,
    `{ type: 'zoom', ws: __loom.app.wsId, tab: 'tab-a', level: null }`,
    `{ type: 'zoom', ws: __loom.app.wsId, level: 0.5, mode: 'manual' }`,
    `{ type: 'zoom', ws: 'other-workspace', tab: 'tab-a', level: 0.5, mode: 'manual' }`,
  ]) await ev(`window.loom.browser(${bad})`);
  await sleep(100);
  ok(JSON.stringify(await pill()) === JSON.stringify(before), '不是缩放的事件、没有标签的事件、别的工作区的事件都被忽略');

  console.log('2. 药丸的菜单');
  await zoomEvent('tab-a', 0.67, 'adaptive');
  await ev(`document.querySelector('.bw-pane .bw-zoom').click()`);
  await until(`!!document.querySelector('.menu[aria-label="网页缩放"]')`, '点药丸打开菜单');
  let m = await menu();
  ok(m[0].header === '网页缩放 67%', `菜单头写着当前缩放：${m[0].header}`);
  ok(m.length === 6 && m[3] === '-', '菜单：头、自适应、100%、分隔线、放大、缩小');
  ok(m[1].text.startsWith('自适应') && m[1].role === 'menuitemradio' && m[1].checked === 'true', '「自适应」是单选项，当前选中');
  ok(m[2].text.startsWith('100%') && m[2].role === 'menuitemradio' && m[2].checked === 'false', '「100%」是单选项，没有选中');
  ok(m[4].text.startsWith('放大') && m[5].text.startsWith('缩小') && m[4].role === 'menuitem' && m[5].role === 'menuitem', '「放大」「缩小」是普通菜单项');
  ok([1, 4, 5].every((i) => /\S/.test(m[i].text.replace(/^(自适应|放大|缩小)/, ''))), '三项旁边显示各自的快捷键');
  await shot('pill-menu');
  const p0 = (await zoomPosts()).length;
  await ev(`[...document.querySelectorAll('.menu[aria-label="网页缩放"] [role^=menuitem]')].find((b) => b.textContent.startsWith('放大')).click()`);
  await until(`!document.querySelector('.menu[aria-label="网页缩放"]')`, '选一项后菜单关闭');
  let posts = await zoomPosts();
  ok(posts.length === p0 + 1 && posts.at(-1).action === 'in' && posts.at(-1).tab === 'tab-a', `「放大」只发出一条 zoom 操作：${JSON.stringify(posts.at(-1))}`);
  ok(posts.at(-1).ws === ws.id, '操作带着工作区');
  await zoomEvent('tab-a', 0.75, 'manual');
  await ev(`document.querySelector('.bw-pane .bw-zoom').click()`);
  await until(`!!document.querySelector('.menu[aria-label="网页缩放"]')`, '手动之后再开菜单');
  m = await menu();
  ok(m[0].header === '网页缩放 75%' && m[1].checked === 'false' && m[2].checked === 'false', '手动 75%：自适应与 100% 都不是当前选项');
  for (const [label, action] of [['100%', 'actual'], ['自适应', 'adaptive'], ['缩小', 'out']]) {
    if (!(await menu())) await ev(`document.querySelector('.bw-pane .bw-zoom').click()`);
    await until(`!!document.querySelector('.menu[aria-label="网页缩放"]')`, `菜单打开（${label}）`);
    await ev(`[...document.querySelectorAll('.menu[aria-label="网页缩放"] [role^=menuitem]')].find((b) => b.textContent.startsWith(${JSON.stringify(label)})).click()`);
    await until(`!document.querySelector('.menu[aria-label="网页缩放"]')`, `「${label}」后菜单关闭`);
    posts = await zoomPosts();
    ok(posts.at(-1).action === action && posts.at(-1).tab === 'tab-a', `「${label}」发出 ${action}`);
  }
  await zoomEvent('tab-a', 1, 'manual');
  await ev(`document.querySelector('.bw-pane .bw-zoom').click()`);
  await until(`!!document.querySelector('.menu[aria-label="网页缩放"]')`, '手动 100% 时打开菜单');
  m = await menu();
  ok(m[1].checked === 'false' && m[2].checked === 'true', '手动 100%：选中的是「100%」');
  await ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await ev(`document.querySelector('.menu[aria-label="网页缩放"]')?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.menu[aria-label="网页缩放"]')`, 'Esc 关闭菜单');
  ok((await zoomPosts()).length === posts.length, 'Esc 关闭菜单不发操作');

  console.log('3. ⌘= ⌘- ⌘0：只作用于有焦点的浏览器窗格');
  const n0 = (await zoomPosts()).length;
  await ev(`__loom.term.newTerminal()`);
  await until(`__loom.term.focusedPane()?.kind === 'terminal'`, '焦点在终端窗格');
  ok(await ev(`[window.loom.command('browserZoomIn'), window.loom.command('browserZoomOut'), window.loom.command('browserZoomReset')].every((r) => r === false)`),
    '焦点在终端：三个命令都不处理（返回 false，按键不被吞）');
  ok((await zoomPosts()).length === n0, '也没有发给壳');
  await ev(`__loom.term.revealPane('browser:' + __loom.browser._debug.panes.keys().next().value, { focus: true }); 0`);
  await until(`__loom.term.focusedPane()?.kind === 'browser'`, '焦点回到浏览器窗格');
  ok(await ev(`window.loom.command('browserZoomIn') === true`), '焦点在浏览器窗格：⌘= 被处理');
  ok(await ev(`window.loom.command('browserZoomOut') === true && window.loom.command('browserZoomReset') === true`), '⌘- 与 ⌘0 也被处理');
  posts = (await zoomPosts()).slice(n0);
  ok(JSON.stringify(posts.map((x) => x.action)) === JSON.stringify(['in', 'out', 'adaptive']), `发给壳的是 in / out / adaptive：${JSON.stringify(posts.map((x) => x.action))}`);
  ok(posts.every((x) => x.tab === 'tab-a'), '都指向这个窗格显示的标签');
  ok(await ev(`['browserZoomIn', 'browserZoomOut', 'browserZoomReset'].every((id) => window.loom.commands().includes(id))`), '三个命令在命令清单里（命令面板可见）');

  console.log('4. 与 Agent 终端并排打开浏览器：浏览器 60%、终端 40%');
  const run = agent.agent.run;
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(agent.id)})?.el?.isConnected`, 'Agent 的终端窗格挂载');
  // A split is `.split > .split-child (flex r) + .sash + .split-child (flex 1-r)`: the children's widths are the ratio.
  const pair = (el) => ev(`(() => { const split = (${el}).closest('.split'); const [a, b] = split ? [...split.children].filter((c) => c.classList.contains('split-child')) : []; return a && b ? [a.getBoundingClientRect().width, b.getBoundingClientRect().width] : null; })()`);
  const share = (w) => w[1] / (w[0] + w[1]);
  const agentEl = `__loom.term.paneOf(${JSON.stringify(agent.id)}).el`;
  await ev(`__loom.term.revealPane('terminal:' + ${JSON.stringify(agent.id)}, { focus: true }); 0`);
  await sleep(300);
  ok(await ev(`__loom.browser.openAgentTab(${JSON.stringify(run)}, { focus: false })`), '为 Agent 打开浏览器窗格');
  await until(`(() => { const a = ${agentEl}, split = a.closest('.split'); return !!split && !!split.querySelector(':scope > .split-child .pane.bw-pane') && !!a.offsetParent; })()`, '浏览器窗格与 Agent 终端并排显示');
  await sleep(300);
  let w = await pair(agentEl);
  console.log(`    终端 ${w[0].toFixed(1)} px，浏览器 ${w[1].toFixed(1)} px，浏览器占 ${(share(w) * 100).toFixed(1)}%`);
  ok(Math.abs(share(w) - 0.6) < 0.01, `浏览器占 60%（${(share(w) * 100).toFixed(1)}%）`);
  await shot('agent-split-60-40');
  console.log('   用户自己从浏览器窗格拆出终端：仍然对半');
  const sideBrowser = `${agentEl}.closest('.split').querySelector(':scope > .split-child .pane.bw-pane')`;
  await ev(`__loom.term.splitPane((${sideBrowser}).dataset.pane, 'h')`);
  await until(`(${sideBrowser}).closest('.split').querySelector(':scope > .split-child .pane[data-term]')`, '浏览器窗格向右拆出了新终端');
  await sleep(300);
  w = await pair(sideBrowser);
  ok(w && Math.abs(share(w) - 0.5) < 0.02, `手动拆分仍是 50 : 50（新终端占 ${w ? (share(w) * 100).toFixed(1) : '?'}%）`);
  ok(Math.abs(share(await pair(agentEl)) - 0.6) < 0.01, 'Agent 终端与这一组浏览器的 40 : 60 没有被动');
  console.log('   在 Agent 终端里点链接用 Argo 打开：60%；在普通终端里点：对半');
  const openBeside = async (id, label) => {
    const el = `__loom.term.paneOf(${JSON.stringify(id)}).el`;
    await until(`!!(${el})?.offsetParent`, `${label}显示`);
    await ev(`__loom.bus.emit('open-url', { url: 'https://console.example.com/x', force: 'argo', ctx: ${JSON.stringify('root:' + roots.api)}, key: ${JSON.stringify('terminal:' + id)} })`);
    await until(`!!(${el}).closest('.split')?.querySelector(':scope > .split-child .pane.bw-pane')`, `${label}旁边出现浏览器窗格`);
    await sleep(300);
    return pair(el);
  };
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(second.id)})?.el?.isConnected && !!__loom.term.paneOf(${JSON.stringify(plain.id)})?.el?.isConnected`, 'root:api 的两个终端挂载');
  await ev(`__loom.term.revealPane('terminal:' + ${JSON.stringify(second.id)}, { focus: false }); 0`);
  w = await openBeside(second.id, 'Agent 终端');
  ok(Math.abs(share(w) - 0.6) < 0.01, `Agent 终端旁边的浏览器占 60%（${(share(w) * 100).toFixed(1)}%）`);
  await shot('open-url-agent-60-40');
  await ev(`(async () => { const p = document.querySelector('.pane.bw-pane[data-pane]'); const el = ${`__loom.term.paneOf(${JSON.stringify(second.id)}).el`}.closest('.split').querySelector(':scope > .split-child .pane.bw-pane'); await __loom.term.closePane(el.dataset.pane, { ask: false }); })()`);
  await until(`!(${`__loom.term.paneOf(${JSON.stringify(second.id)}).el`}).closest('.split')`, '关掉这个浏览器窗格');
  await ev(`__loom.term.revealPane('terminal:' + ${JSON.stringify(plain.id)}, { focus: false }); 0`);
  w = await openBeside(plain.id, '普通终端');
  ok(Math.abs(share(w) - 0.5) < 0.01, `普通终端旁边的浏览器占 50%（${(share(w) * 100).toFixed(1)}%）`);
  await shot('open-url-plain-50-50');

  console.log('5. 切工作区再切回、页面重载后，药丸和菜单勾选状态还在');
  const showTabA = `__loom.browser.showTab('tab-a', { focus: true })`;
  const somePill = (text) => `[...document.querySelectorAll('.bw-pane .bw-zoom')].some((b) => b.offsetParent && b.textContent === ${JSON.stringify(text)})`;
  await until(showTabA, '目标页面已进入目录且所属浏览器窗格可见');
  await zoomEvent('tab-a', 0.67, 'adaptive');
  await until(somePill('67%'), '切换前药丸是 67%');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '切到第二个工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切回第一个工作区');
  await until(showTabA, '目标页面已进入目录且所属浏览器窗格可见');
  // The page cleared its zoom map on the workspace switch; the shell re-sends every tab's
  // zoom on the first browserFrame after the switch (handleFrame, finding 1). The e2e plays
  // that side now that the page knows its workspace.
  await zoomEvent('tab-a', 0.67, 'adaptive');
  await until(somePill('67%'), '切回后药丸恢复');
  await ev(`[...document.querySelectorAll('.bw-pane .bw-zoom')].find((b) => b.offsetParent && b.textContent === '67%').click()`);
  await until(`!!document.querySelector('.menu[aria-label="网页缩放"]')`, '切回后菜单打开');
  m = await menu();
  ok(m[1].checked === 'true' && m[2].checked === 'false', '切回后「自适应」仍是选中项');
  await ev(`document.querySelector('.menu[aria-label="网页缩放"]')?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.menu[aria-label="网页缩放"]')`, '关闭菜单');

  console.log('   页面重载后');
  await page.send('Page.reload', {});
  await until(`document.documentElement.dataset.ready === '1'`, '重载后页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '重载后仍在第一个工作区');
  await until(`__loom.browser._debug.tabs.length === 2`, '重载后读到标签目录');
  if (!(await ev(`__loom.browser._debug.panes.size`))) await ev(`__loom.browser.newBrowserPane({ tab: 'tab-a' })`);
  await until(showTabA, '目标页面已进入目录且所属浏览器窗格可见');
  await until(`!!document.querySelector('.bw-pane .bw-zoom')`, '重载后浏览器窗格在');
  // The shell pushes the zooms once the reloaded page knows its workspace (push + first frame).
  await zoomEvent('tab-a', 0.67, 'adaptive');
  await until(somePill('67%'), '重载后药丸恢复');

} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors;
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（browser-zoom）失败' : `E2E（browser-zoom）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
