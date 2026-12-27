#!/usr/bin/env node
// Workspace focus + Agent sidebar + editor focus mode, against the real
// web/dev/mock.mjs in a private HOME and a headless Chromium over CDP.
// Never touches a real Loom/Orca server, the user's HOME or live sessions.
//
//   node web/dev/e2e-workspace-focus.mjs [--shots /tmp/loom-workspace-focus]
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
const SHOTS = opt('--shots') || '/tmp/loom-workspace-focus';
const W = 1440, H = 900;
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-ws-focus-home-'));
const roots = seed(home);
// A manual nested, non-Git folder: added through the picker, never scanned.
const nested = path.join(home, 'nested', 'pkg');
fs.mkdirSync(path.join(nested, 'child'), { recursive: true });
fs.writeFileSync(path.join(nested, 'README.md'), '# nested package\n');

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
async function createProject(name, rootPaths) {
  const { project, workspace } = await api('/api/projects', { name, path: rootPaths[0] });
  for (const p of rootPaths.slice(1)) await api(`/api/projects/${project.id}/roots`, { path: p });
  return { project, workspace };
}

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; }` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
let step = 0;
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 12000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function shot(name, width, height) {
  if (width) await page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${String(++step).padStart(2, '0')}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  if (width) await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
}
const KEYS = { Enter: 13, Escape: 27 };
async function key(k) {
  const vk = KEYS[k] || k.toUpperCase().charCodeAt(0);
  const code = KEYS[k] ? k : 'Key' + k.toUpperCase();
  const text = k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  await sleep(100);
}
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;
async function click(expr, count = 1) {
  const r = await ev(`(() => { const e = ${expr}; if (!e) throw new Error('missing click target'); e.scrollIntoView({block:'nearest'}); const b = e.getBoundingClientRect(); return {x:b.left + Math.min(b.width/2,40), y:b.top + b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  for (let clickCount = 1; clickCount <= count; clickCount++) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount });
  }
  await sleep(120);
}
const fill = (selector, text) => ev(`(() => {const i=document.querySelector(${JSON.stringify(selector)}); if(!i) throw new Error('missing input'); i.value=${JSON.stringify(text)}; i.dispatchEvent(new Event('input',{bubbles:true})); i.focus();})()`);
let failed = null;

try {
  console.log('1. 同项目多工作区：不同关注集合');
  const side = await createProject('side-services', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools]);
  const wsA = side.workspace;
  const wsB = await api('/api/workspaces', { projectId: side.project.id, name: '服务 B · 独立关注' });
  const wsC = await api('/api/workspaces', { projectId: side.project.id, name: '服务 C · 尚未选择关注仓库的账单与风控服务' });
  const other = await createProject('nested-project', [roots.notes]);
  const wsOther = other.workspace;
  await api(`/api/workspaces/${wsA.id}`, { focus: [roots.api, roots.web] }, 'PUT');
  await api(`/api/workspaces/${wsB.id}`, { focus: [roots.webWt] }, 'PUT');
  ok((await apiGet('/api/workspaces')).filter((w) => w.projectId === side.project.id).map((w) => w.focus.length).join(',') === '2,1,0', '关注集合按工作区独立持久化，空关注真实返回 []');

  const managedA = await api('/api/agents', { ws: wsA.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  await api(`/api/terminals/${managedA.id}/input`, { data: '修复 | 账单链路灰度核对\r' });
  await api(`/api/terminals/${managedA.id}`, { title: '修复 | 账单链路灰度核对' }, 'PUT');
  const runA = managedA.agent.run;
  await api(`/__mock/agents/${runA}/state`, { state: 'waiting' });
  const managedB = await api('/api/agents', { ws: wsB.id, cwd: roots.webWt, profile: 'codex', context: 'root:' + roots.webWt });
  await api(`/api/terminals/${managedB.id}/input`, { data: '优化 | 服务 B 灰度核对\r' });
  const runB = managedB.agent.run;
  await api(`/__mock/agents/${runB}/state`, { state: 'working' });
  const manual = await api('/api/terminals', { ws: wsA.id, cwd: roots.web, context: 'root:' + roots.web, command: ['/bin/bash'] });
  await api(`/__mock/terminals/${manual.id}/foreground`, { process: 'claude', title: '1101 | 研究 | 手动会话原生标题' });
  const plain = await api('/api/terminals', { ws: wsA.id, cwd: roots.web, context: 'root:' + roots.web, command: ['/bin/bash'] });
  await api(`/__mock/terminals/${plain.id}/foreground`, { process: 'bash' });

  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs.self', ${JSON.stringify(JSON.stringify(wsA.id))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  ok(await ev(`__loom.app.wsId===${JSON.stringify(wsA.id)} && __loom.app.ui.ctx===${JSON.stringify('root:' + roots.api)}`), '工作区首个上下文来自关注集合，而非项目第一个目录');

  console.log('2. 项目 → 工作区 → N 个 Agent 层次');
  ok(await ev(`document.querySelectorAll('#sidebar .project-row').length===2 && document.querySelectorAll('#sidebar .ws-row').length===4`), '项目与工作区层级保留');
  await until(`document.querySelectorAll('#sidebar .agent-row').length===3`, '三个已打开 Agent（跨工作区）');
  // Rows are siblings in the tree; scope by the preceding workspace row.
  const rowsA = await ev(`(() => { const all=[...document.querySelectorAll('#sidebar .t-row')]; const start=all.findIndex(r=>r.dataset.id==='ws:${wsA.id}'); const out=[]; for(let i=start+1;i<all.length&&all[i].classList.contains('agent-row');i++) out.push(all[i].dataset.id); return out; })()`);
  ok(rowsA.sort().join(',') === [`agent:${managedA.id}`, `agent:${manual.id}`].sort().join(','), '工作区 A 只显示其托管与手动 Agent，普通 shell 不冒充 Agent');
  ok(!rowsA.includes('agent:' + plain.id), '普通 shell 终端不出现为 Agent');
  ok(await ev(`document.querySelector('.agent-row[data-id="agent:${manual.id}"]')?.classList.contains('unmanaged') && !!document.querySelector('.agent-row[data-id="agent:${manual.id}"] .st.unknown')`), '手动 Codex/Claude 明确标为未托管、状态未知');
  ok(await ev(`document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .nm.agent-title')?.textContent==='修复 | 账单链路灰度核对'`), 'Agent 标题精确显示 类型 | 主题，时间不混入标题');
  ok(await ev(`!!document.querySelector('.agent-row[data-id="agent:${manual.id}"] .agent-trailing[data-tone="age"]') && !!document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .agent-trailing[data-tone="waiting"]')`), '时间独立成列，待回答时同列优先显示状态');
  ok(await ev(`(() => { const r=document.querySelector('.agent-row[data-id="agent:${managedA.id}"]'); return r.querySelectorAll('.agent-title-field').length===1 && r.querySelector('.agent-title-field')?.textContent==='修复' && r.querySelector('.agent-title-topic')?.textContent==='账单链路灰度核对'; })()`), '类型与主题分开布局，主题优先占用宽度');
  ok(await ev(`!document.querySelector('#sidebar .agent-summary-row') && document.querySelector('.ws-row[data-id="ws:${wsA.id}"]')?.closest('.ws-card').querySelector('.ws-agents-toggle')?.textContent==='2'`), '不再有「N 个 Agent」分组头，数量只在工作区卡片出现一次');
  await click(q(`[data-ws-card="${wsA.id}"] .ws-agents-toggle`));
  await until(`document.querySelectorAll('#sidebar .agent-row').length===1`, '折叠工作区 A 的 Agent 列表');
  ok(await ev(`document.querySelector('.ws-row[data-id="ws:${wsA.id}"]')?.getAttribute('aria-expanded')==='false' && !!JSON.parse(localStorage.getItem('loom.sidebar.workspaces.collapsed.self')||'[]').includes(${JSON.stringify(wsA.id)})`), '折叠状态可持久化');
  await click(q(`[data-ws-card="${wsA.id}"] .ws-agents-toggle`));
  await until(`document.querySelectorAll('#sidebar .agent-row').length===3`, '重新展开 Agent 列表');
  const rowsB = await ev(`(() => { const all=[...document.querySelectorAll('#sidebar .t-row')]; const start=all.findIndex(r=>r.dataset.id==='ws:${wsB.id}'); const out=[]; for(let i=start+1;i<all.length&&all[i].classList.contains('agent-row');i++) out.push(all[i].dataset.id); return out; })()`);
  ok(rowsB.join(',') === `agent:${managedB.id}`, '跨工作区 Agent 列表不串');

  console.log('2b. 根完成但子 Agent 运行中 → 归属 Agent 继续转圈；结束/等待状态不伪造');
  await api(`/__mock/agents/${runA}/state`, { state: 'done' });
  await api(`/__mock/agents/${runA}/member`, { status: 'active', name: '账单核对子任务' });
  await ev(`__loom.agents.refreshWs(${JSON.stringify(wsA.id)})`);
  await until(`!!document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .st.active')`, '子 Agent 运行中保持 spinner');
  ok(await ev(`document.querySelector('.agent-row[data-id="agent:${managedA.id}"]').getAttribute('aria-label').includes('子 Agent 运行中') && !document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .st.waiting')`), '运行状态有可读标签且不是假 waiting');
  ok(await ev(`document.querySelector('.ws-row[data-id="ws:${wsA.id}"]')?.getAttribute('aria-label').includes('运行中') && !!document.querySelector('.ws-row[data-id="ws:${wsA.id}"] .st.active')`), '工作区聚合反映真实 busy 子 Agent');
  await shot('workspace-sidebar-1440', W, H);
  await api(`/__mock/agents/${runA}/member`, { status: 'complete' });
  await ev(`__loom.agents.refreshWs(${JSON.stringify(wsA.id)})`);
  await until(`!document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .st.active')`, '子 Agent 结束后 spinner 停止');
  ok(await ev(`!document.querySelector('.ws-row[data-id="ws:${wsA.id}"] .st.active')`), '工作区不再虚报运行中');
  await api(`/__mock/agents/${runA}/state`, { state: 'waiting' });
  await api(`/__mock/agents/${runA}/member`, { status: 'active' });
  await ev(`__loom.agents.refreshWs(${JSON.stringify(wsA.id)})`);
  await until(`!!document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .st.waiting')`, '等待用户保持显式');
  ok(await ev(`!document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .st.active')`), '等待用户不会被误显示为忙碌');

  console.log('3. 点击精确回到原 terminal');
  const tabsBefore = await ev(`(() => { const leaves=n=>!n?[]:n.k?[n]:[...leaves(n.a),...leaves(n.b)]; return Object.values(__loom.app.ui.contexts).flatMap(c=>c.tabs).flatMap(t=>leaves(t.tree)).length; })()`);
  await click(q(`.agent-row[data-id="agent:${manual.id}"]`), 2);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(manual.id)}`, '手动 Agent 聚焦原终端');
  ok(await ev(`__loom.app.wsId===${JSON.stringify(wsA.id)} && __loom.app.ui.ctx===${JSON.stringify('root:' + roots.web)}`), '点击手动 Agent 切到其原工作区/上下文');
  ok(await ev(`(() => { const leaves=n=>!n?[]:n.k?[n]:[...leaves(n.a),...leaves(n.b)]; return Object.values(__loom.app.ui.contexts).flatMap(c=>c.tabs).flatMap(t=>leaves(t.tree)).length; })()===${tabsBefore} && !document.querySelector('.agent-session-pane')`), '点击不再新开会话页/标签');
  await click(q(`.agent-row[data-id="agent:${managedB.id}"]`), 2);
  await until(`__loom.app.wsId===${JSON.stringify(wsB.id)} && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(managedB.id)}`, '托管 Agent 跨工作区精确聚焦');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(`__loom.app.wsId===${JSON.stringify(wsA.id)}`, '回到 A');
  await ev(`document.querySelector('.agent-row[data-id="agent:${managedA.id}"]').focus()`);
  await key('Enter');
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(managedA.id)}`, '键盘 Enter 仍精确选中原终端');

  console.log('4. 搜索项目 / 工作区 / Agent 标题');
  await fill('.sb-search input', 'nested-project');
  await sleep(120);
  ok(await ev(`document.querySelectorAll('#sidebar .project-row').length===1 && document.querySelectorAll('#sidebar .ws-row').length===1`), '搜索项目只保留命中项目');
  await fill('.sb-search input', '账单链路');
  await sleep(120);
  ok(await ev(`document.querySelectorAll('#sidebar .ws-row').length===1 && document.querySelectorAll('#sidebar .agent-row').length===1 && document.querySelector('.agent-row').dataset.id==='agent:${managedA.id}'`), '搜索 Agent 标题只保留命中 Agent');
  await fill('.sb-search input', '不存在的标题');
  await sleep(120);
  ok(await ev(`document.querySelector('#sidebar .sb-empty')?.textContent.includes('没有匹配')`), '无匹配显示明确空状态');
  await fill('.sb-search input', '');
  await sleep(120);

  console.log('5. 关注仓库筛选目录/快捷打开；空关注仍可在项目目录开 Agent');
  ok(await ev(`__loom.allContexts(__loom.sidebar.currentTree(__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsA.id)}))).map(x=>x.key).sort().join(',')===${JSON.stringify(['root:' + roots.api, 'root:' + roots.web].sort().join(','))}`), '关注集合筛选需求/上下文视图');
  await ev(`(async()=>{__loom.sidebar.openDirectories(__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsA.id)}));})()`);
  await until(q('.directory-option'), '目录面板');
  ok(await ev(`document.querySelectorAll('.directory-option').length===2`), '目录选择只列关注仓库');
  await key('Escape');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsC.id)})`);
  await until(`__loom.app.wsId===${JSON.stringify(wsC.id)} && __loom.app.ui.ctx===${JSON.stringify('root:' + roots.container)}`, '空关注仍打开项目默认目录');
  ok(await ev(`!document.querySelector('.no-focus') && !!document.querySelector('#center .ctx-empty') && !!${byText('#center .ctx-empty .btn', '添加仓库')}`), '空关注不阻塞终端且有明确添加仓库入口');
  ok(await ev(`document.querySelector('.ws-row[data-ws="${wsC.id}"] .ws-focus')?.getAttribute('aria-label')?.includes('添加仓库')`), '当前选中工作区常驻简洁添加仓库按钮');
  const agentInfo = await ev(`__loom.term.newAgent('claude')`);
  await until(`[...__loom.app.terms.values()].some(t=>t.id===${JSON.stringify(agentInfo.id)}&&t.agent&&t.cwd===${JSON.stringify(roots.container)})`, '空关注下新 Agent 可用');
  ok(agentInfo.cwd === roots.container && agentInfo.context === ('root:' + roots.container), '新 Agent 使用项目共享目录，不要求先选关注仓库');
  await until(`document.querySelectorAll('#sidebar .agent-row[data-id="agent:${agentInfo.id}"]').length===1`, '空关注下新 Agent 出现在侧栏');
  await click(q(`.ws-row[data-ws="${wsC.id}"] .row-more`));
  await until(q('.menu'), '工作区菜单');
  await click(byText('.menu [role=menuitem]', '添加仓库'));
  await until(q('.focus-row'), '关注面板打开');
  ok(await ev(`document.querySelectorAll('.focus-row').length===6 && document.querySelector('.dialog').textContent.includes('选择这个工作区使用的仓库') && !document.querySelector('.dialog').textContent.includes('不会扫描')`), '关注面板列出项目目录池并使用简短文案');
  await key('Escape');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(`__loom.app.wsId===${JSON.stringify(wsA.id)}`, '回到 A');

  console.log('6. 手动添加 nested / non-Git 目录并只加入当前工作区');
  await ev(`(async()=>{__loom.sidebar.openFocusPicker(__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsA.id)}));})()`);
  await until(q('.focus-row'), '关注面板');
  await click(byText('.dialog button', '添加目录'));
  await until(q('input[aria-label="路径"]'), '目录选择器');
  await fill('input[aria-label="路径"]', nested);
  await key('Enter');
  await until(`document.querySelector('.browse-path')?.textContent.includes('nested')`, '浏览到 nested');
  await click(byText('.dialog footer .btn', '选择此文件夹'));
  await until(q(`.focus-row[data-root=${JSON.stringify(nested)}]`), 'nested 目录进入项目池');
  const rootsAtNested = await ev(`__loom.app.projects.find(p=>p.id===${JSON.stringify(side.project.id)}).roots.map(r=>r.path)`);
  ok(rootsAtNested.includes(nested) && !rootsAtNested.includes(path.join(nested, 'child')), '只加入手工选择的目录，不扫描子目录');
  ok(await ev(`document.querySelector(${JSON.stringify(`.focus-row[data-root=${JSON.stringify(nested)}] input`)}).checked`), '手工加入项目池的目录默认选入当前工作区的关注集合');
  await click(byText('.dialog footer .btn', '保存关注'));
  await until(`!document.querySelector('.dialog')`, '关注保存');
  const saved = await apiGet('/api/workspaces');
  const focusNow = saved.find(w => w.id === wsA.id).focus;
  ok(focusNow.includes(nested) && focusNow.length === 3, '关注集合服务端持久化并包含手动 nested 目录');
  const bFocus = saved.find(w => w.id === wsB.id).focus;
  ok(bFocus.join(',') === roots.webWt, '其他工作区关注集合保持不变');
  // Removing a directory from focus is navigation-only: the open PTY, its
  // Agent row and the current context must survive.
  const ctxBeforeCancel = await ev('__loom.app.ui.ctx');
  await api(`/api/workspaces/${wsA.id}`, { focus: [roots.api] }, 'PUT');
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  await until(`__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsA.id)}).focus.length===1`, '取消关注服务端刷新');
  ok(await ev(`[...__loom.app.terms.keys()].includes(${JSON.stringify(manual.id)}) && !!document.querySelector('.agent-row[data-id="agent:${manual.id}"]') && __loom.app.ui.ctx===${JSON.stringify(ctxBeforeCancel)}`), '取消 focus 不移除已有 PTY/Agent/当前上下文');
  ok((await apiGet(`/api/terminals/${manual.id}`)).alive === true, '取消 focus 后原终端仍在开发机运行');
  await api(`/api/workspaces/${wsA.id}`, { focus: [roots.api, roots.web, nested] }, 'PUT');
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  await until(`__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsA.id)}).focus.length===3`, '恢复关注集合');

  console.log('7. 代码区按工作区保留预览、草稿和终端焦点');
  const nestedFile = JSON.stringify(path.join(nested, 'README.md'));
  const group = '__loom.term.focusedPane()';
  const source = group + '?.activeDocument';
  const manualID = JSON.stringify(manual.id);
  await ev(`__loom.term.focusTerminal(${manualID})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${manualID}`, '手动终端获得焦点');
  await ev(`__loom.bus.emit('open-path', {ws: __loom.app.wsId, path: ${nestedFile}})`);
  await until(`${source}?.file.path===${nestedFile} && ${source}.sourceInput?.isConnected`, '聚焦嵌套目录中的源码');
  await ev(`${source}.sourceInput.focus()`);
  await page.send('Input.insertText', { text: 'unsaved ' });
  await until(`${source}.edit.dirty && ${source}.edit.draft.includes('unsaved ')`, '代码区草稿');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)})`);
  await until(`__loom.app.wsId===${JSON.stringify(wsB.id)} && document.querySelector('.agent-row[data-id="agent:${managedB.id}"]')`, '切换到第二个工作区');
  ok(await ev(`![...document.querySelectorAll('.file-source-input')].some(e=>e.getClientRects().length && e.value.includes('unsaved ')) && !__loom.term.allPanes().some(p=>p.activeDocument?.file.path===${nestedFile})`), '其他工作区没有上一个工作区的代码区与草稿');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(`__loom.app.wsId===${JSON.stringify(wsA.id)} && ${source}?.file.path===${nestedFile}`, '返回时重新激活原文件');
  ok(await ev(`${source}.edit.dirty && ${source}.edit.draft.includes('unsaved ') && ${group}.files.size===1`)
    && fs.readFileSync(path.join(nested, 'README.md'), 'utf8') === '# nested package\n', '草稿仍在，磁盘文件未改');
  await ev(`document.querySelector('.reader-open').click()`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${manualID}`, '返回手动终端，跳过同目录的其他标签');
  await ev(`document.querySelector('.reader-open').click()`);
  await until(`${source}?.file.path===${nestedFile} && ${source}.edit.dirty`, '再次打开保留原草稿');
  await ev(`document.querySelector('.reader-close').click()`);
  await click(byText('.dialog footer button', '放弃修改'));
  await until(`!document.querySelector('.file-group') && document.activeElement?.closest('.pane')?.dataset.term === ${manualID}`, '关闭代码区后重新聚焦原终端');
  ok((await apiGet(`/api/terminals/${manual.id}`)).alive, '切换和编辑保留原终端');
  // The original Agent remains reachable after focus changes and free editor
  // directory selection; opening the third directory never re-bound it.
  await click(q(`.agent-row[data-id="agent:${managedA.id}"]`), 2);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(managedA.id)}`, '原 Agent 仍可打开');
  ok(await ev(`__loom.app.ui.ctx===${JSON.stringify('root:' + roots.api)} && !!document.querySelector('.agent-row[data-id="agent:${managedA.id}"]')`), '关注/编辑器切换后原 Agent 与原终端保留');

  console.log('8. 窄屏：单行名称、无橙色常驻提示、Agent 结构保留');
  const sidebarRows = await ev(`document.querySelectorAll('#sidebar .agent-row').length`);
  if (!sidebarRows) await until(`document.querySelectorAll('#sidebar .agent-row').length>0`, 'Agent 行存在');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 700, deviceScaleFactor: 1, mobile: false });
  await sleep(150);
  await ev(`document.querySelector('#sidebar').style.setProperty('--sb-w','210px')`);
  await sleep(200);
  ok(await ev(`(() => { const times=[...document.querySelectorAll('.agent-row .agent-trailing[data-tone="age"]')];return times.length>0 && times.every(t=>{const r=t.getBoundingClientRect(),row=t.closest('.agent-row').getBoundingClientRect();return !!t.textContent && r.width>0 && r.right<=row.right+1;}); })()`), '窄侧栏保留批准的右侧相对时间列，不被长标题挤掉');
  ok(await ev(`!!document.querySelector('.agent-row .nm') && !!document.querySelector('.agent-row.unmanaged') && !!document.querySelector('.agent-row:not(.unmanaged)')`), '窄侧栏保留 managed+manual Agent 标题与层次');
  ok(await ev(`(() => { const r=document.querySelector('.agent-row[data-id="agent:${managedA.id}"]'); const fields=[...r.querySelectorAll('.agent-title-field')]; return fields.length===1 && fields[0].textContent==='修复' && getComputedStyle(r.querySelector('.agent-title-sep')).display==='none'; })()`), '窄侧栏保留类型并隐藏分隔符');
  ok(await ev(`(() => { const t=document.querySelector('.agent-row[data-id="agent:${managedA.id}"] .agent-title-topic'); return getComputedStyle(t).textOverflow==='ellipsis' && t.scrollWidth>t.clientWidth && document.querySelector('.agent-row[data-id="agent:${managedA.id}"]').getAttribute('title').includes('修复 | 账单链路灰度核对'); })()`), '窄侧栏主题单行省略且完整标题仍在 tooltip/aria');
  ok(await ev(`[...document.querySelectorAll('.ws-row .nm,.project-row .nm')].every(el=>getComputedStyle(el).whiteSpace==='nowrap') && !document.querySelector('.focus-empty-btn')`), '所有项目/工作区名称单行省略且无橙色常驻提示');
  // Compact scheme: name first, one status glyph, one menu; counts and the
  // second row action yield at 210px. The current row may be an Agent, so the
  // Workspace row's actions are revealed by focus here (hover does the same).
  await ev(`document.querySelector('.ws-row[data-ws="${wsA.id}"]').focus()`);
  await until(`getComputedStyle(document.querySelector('.ws-row[data-ws="${wsA.id}"] > .row-actions')).opacity==='1'`, '工作区菜单完成焦点显现');
  ok(await ev(`(() => { const r=document.querySelector('.ws-row[data-ws="${wsA.id}"]'); return getComputedStyle(r.querySelector(':scope > .row-actions')).opacity==='1' && getComputedStyle(r.querySelector('.ws-focus')).display==='none'; })()`), '窄侧栏只保留一个可见工作区菜单入口');
  ok(await ev(`(() => { const r=document.querySelector('.ws-row[data-ws="${wsA.id}"]'); const c=r.closest('.ws-card'),b=c.querySelector('.ws-agents-toggle'),br=b.getBoundingClientRect(),cr=c.getBoundingClientRect();return br.width>0 && br.left>=cr.left && br.right<=cr.right && b.getAttribute('aria-label').includes('个 Agent'); })()`), '窄侧栏保留可读且未溢出的 Agent 数量与折叠按钮');
  ok(await ev(`(() => { const n=document.querySelector('.ws-row[data-ws="${wsA.id}"] .nm'); return n.textContent==='default' && n.scrollWidth<=n.clientWidth; })()`), '普通短工作区名在 210px 完整可读');
  ok(await ev(`(() => { const n=[...document.querySelectorAll('.ws-row .nm')].find(e=>e.textContent.includes('服务 C')); return !!n && getComputedStyle(n).textOverflow==='ellipsis' && n.scrollWidth>n.clientWidth; })()`), '长工作区名单行省略');
  await click(q(`.ws-row[data-ws="${wsA.id}"] .row-more`));
  await until(q('.menu'), '窄侧栏工作区菜单');
  ok(await ev(`!!${byText('.menu [role=menuitem]', '管理关注仓库')}`), '窄侧栏仍可从一条菜单进入关注仓库管理');
  await key('Escape');
  ok(await ev(`!document.body.innerText.includes('终端服务不支持尺寸回放')`), 'mock 终端 snapshot 符合 end/sizes 契约，无协议横幅');
  {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = `${SHOTS}-${String(++step).padStart(2, '0')}-sidebar-narrow.png`;
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
  }
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  await sleep(150);

  console.log('9. 重连后服务端关注集合仍一致');
  const persisted = await apiGet('/api/workspaces');
  const byId = new Map(persisted.map((w) => [w.id, w]));
  ok(byId.get(wsA.id).focus.length === 3 && byId.get(wsB.id).focus.join(',') === roots.webWt && byId.get(wsC.id).focus.length === 0, '刷新前关注集合来自服务端');
  await ev('window.__beforeReload = true');
  await page.send('Page.reload');
  await until(`!window.__beforeReload && window.__loom?.app.workspaces.length > 0 && document.documentElement.dataset.ready === '1'`, '重连后页面就绪');
  const afterMap = new Map(await ev(`__loom.app.workspaces.map(w => [w.id,w.focus])`));
  ok(afterMap.get(wsA.id).length === 3 && afterMap.get(wsB.id).join(',') === roots.webWt && afterMap.get(wsC.id).length === 0, '同客户端重连后关注集合一致');
  ok(errors.length === 0, '无页面异常/console.error' + (errors.length ? ' ' + errors.join(' | ') : ''));
  fs.writeFileSync(`${SHOTS}-assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} workspace focus/sidebar assertions; Chromium errors 0`);
} catch (e) {
  failed = e;
  console.error(e.stack);
  try { await shot('failure'); fs.writeFileSync(`${SHOTS}-failure-dom.txt`, await ev('document.body.innerText')); } catch { /* ignore */ }
  process.exitCode = 1;
} finally {
  try { page?.close(); } catch { /* ignore */ }
  try { await chrome?.close(); } catch { /* ignore */ }
  try { mock.kill('SIGTERM'); } catch { /* ignore */ }
  await sleep(300);
  fs.rmSync(home, { recursive: true, force: true });
  if (failed) console.error('CLEANUP private HOME removed; no real user state touched');
}
