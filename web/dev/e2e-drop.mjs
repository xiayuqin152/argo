#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// E2E for dragging files to agents and saving VS Code before an agent gets
// the focus (docs/api.md v1.17), against dev/mock.mjs with a REAL
// openvscode-server in the right-hand iframe, in headless Chromium over CDP.
// Drags are real: CDP intercepts the drag VS Code's explorer starts
// (Input.setInterceptDrags) and replays its DataTransfer on Loom's targets with
// Input.dispatchDragEvent; Mac files are dropped as real File objects.
// Any Loom page exception or console.error fails the run.
//
//   node web/dev/e2e-drop.mjs --vscode-tar /tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz [--shots /tmp/loom-drop] [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-drop';
const TAR = opt('--vscode-tar') || '/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz';
const W = 1440, H = 900;
// Full Chromium in headless mode (the headless shell has no drag and drop).
process.env.LOOM_CHROME ||= path.join(os.homedir(), '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome');
const { launchChrome, connectPage } = await import('./cdp.mjs');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-drop-'));
const roots = seed(home);
fs.writeFileSync(path.join(roots.api, 'my notes.md'), '# notes\n'); // a name with a space
const macDir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-mac-')); // "Finder" files
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast', '--vscode-tar', TAR], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH, signal: AbortSignal.timeout(30000) })).json();
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body), signal: AbortSignal.timeout(30000) })).json();

const chrome = await launchChrome(['--headless=new', '--disable-gpu']);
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
// Page-side order log: every saveAll the page sends and every focus that lands in a terminal.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.__order = [];
  const send = WebSocket.prototype.send;
  WebSocket.prototype.send = function (d) { if (typeof d === 'string' && d.includes('"saveAll"')) __order.push({ ev: 'saveAll', t: performance.now() }); return send.call(this, d); };
  document.addEventListener('focusin', (e) => { const p = e.target.closest && e.target.closest('.pane[data-term]'); if (p && e.target.closest('.xterm')) __order.push({ ev: 'focus', term: p.dataset.term, t: performance.now() }); }, true); }` });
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
const focused = (id) => `document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(id)}`;
// An Agent drop is delivered through the server and the page then focuses that
// terminal when the reply arrives. The input log only proves the PTY got the
// text, so wait for that focus before the next UI step; otherwise the late
// focus switches the tab back under it (seen when the machine is loaded).
const droppedInto = (id) => until(focused(id), `投递后焦点切到终端 ${id}`);
// focusTerminal answers false while the page has not built that terminal's
// pane yet, and that call is then lost; keep asking until the page accepts it.
const focusTerm = (id) => until(`__loom.term.focusTerminal(${JSON.stringify(id)}) === true`, `聚焦终端 ${id}`);
// Focus the terminal and wait for its pane (xterm mounted). The focus is asked
// again on every poll: a call made before the page has built the pane, or
// overtaken by a late focus change, is lost. A timeout names what the page
// actually had, so a slow page and a missing pane can be told apart.
async function termPaneReady(id, timeout = 30000) {
  try {
    await until(`__loom.term.focusTerminal(${JSON.stringify(id)}) === true && !!document.querySelector('.pane[data-term="${id}"] .xterm')`, `终端 ${id} 的窗格可见`, timeout);
  } catch (e) {
    const state = await ev(`JSON.stringify({ctx: __loom.app.ui.ctx, panes: [...document.querySelectorAll('.pane[data-term]')].map((p) => [p.dataset.term, !!p.querySelector('.xterm'), p.offsetParent !== null]), tabs: [...document.querySelectorAll('.tab[data-tab]')].map((t) => [t.dataset.tab, t.className])})`).catch((x) => x.message);
    throw new Error(`${e.message}；页面状态 ${state}`);
  }
}
const shots = [];
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  shots.push(file);
  console.log('  📷', file);
}
const center = (sel) => ev(`(() => { const e = ${sel}; if (!e) return null; const b = e.getBoundingClientRect(); return { x: Math.round(b.left + b.width / 2), y: Math.round(b.top + b.height / 2) }; })()`);
async function click(sel) {
  const r = await center(sel);
  if (!r) throw new Error('找不到元素：' + sel);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await sleep(150);
}
const paneSel = (id) => `document.querySelector('.pane[data-term="${id}"] .xterm-host')`;
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
const frame = (ctx) => `document.querySelector('.code-frame[data-ctx=' + CSS.escape(${JSON.stringify(ctx)}) + '] iframe')`;

// Start a real drag on a VS Code explorer row and capture its DataTransfer.
let intercepted = null;
page.on('Input.dragIntercepted', (p) => { intercepted = p.data; });
async function dragFromExplorer(ctx, label) {
  const at = await ev(`(() => { const f = ${frame(ctx)}; const fr = f.getBoundingClientRect();
    const row = [...f.contentDocument.querySelectorAll('.explorer-folders-view .monaco-list-row')].find((r) => r.querySelector('.label-name')?.textContent.trim() === ${JSON.stringify(label)});
    if (!row) return null; const b = row.getBoundingClientRect(); return { x: Math.round(fr.left + b.left + 40), y: Math.round(fr.top + b.top + b.height / 2) }; })()`);
  if (!at) throw new Error('资源管理器里找不到 ' + label);
  intercepted = null;
  await page.send('Input.setInterceptDrags', { enabled: true });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: at.x, y: at.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: at.x, y: at.y, button: 'left', buttons: 1, clickCount: 1 });
  for (let i = 1; i <= 8; i++) { await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: at.x - i * 30, y: at.y, button: 'left', buttons: 1 }); await sleep(30); }
  const data = await untilNode(async () => intercepted, `VS Code 资源管理器开始拖动 ${label}`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: at.x - 240, y: at.y, button: 'left', buttons: 0, clickCount: 1 });
  await page.send('Input.setInterceptDrags', { enabled: false });
  return data;
}
// Hover (dragEnter + dragOver) at the center of `sel`; returns the overlay text.
async function hover(sel, data) {
  // The target may still be in a hidden tab while focusTerminal() settles (or
  // during a layout rebuild); a 0x0 rect sends the drag events to (0,0) and
  // the page has no target, which used to surface as an empty overlay text.
  await until(`(() => { const e = ${sel}; if (!e || e.offsetParent === null) return false; const b = e.getBoundingClientRect(); return b.width > 0 && b.height > 0; })()`, `投放目标可见（${sel}）`, 5000);
  const r = await center(sel);
  if (!r) throw new Error('找不到投放目标：' + sel);
  await page.send('Input.dispatchDragEvent', { type: 'dragEnter', x: r.x, y: r.y, data });
  await page.send('Input.dispatchDragEvent', { type: 'dragOver', x: r.x, y: r.y, data });
  // The overlay is rendered by the page's dragover handler; under load the
  // label can appear a tick after the CDP event returns. Wait for the text
  // instead of reading once (an empty label is what made this test flaky).
  const text = await until(`document.querySelector('.drop-overlay:not([hidden]) .drop-label')?.textContent || ''`, `投放覆盖层（${sel}）`, 5000);
  return { r, text };
}
async function drop(sel, data, { shotName } = {}) {
  const h = await hover(sel, data);
  if (shotName) await shot(shotName);
  await page.send('Input.dispatchDragEvent', { type: 'dragOver', x: h.r.x, y: h.r.y, data });
  await page.send('Input.dispatchDragEvent', { type: 'drop', x: h.r.x, y: h.r.y, data });
  return h.text;
}
const toastHas = (s) => `[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes(${JSON.stringify(s)}))`;
const PS = '\x1b[200~', PE = '\x1b[201~';

let failed = null;
try {
  console.log('0. 准备：svc-api 上下文里一个 Agent 和一个 shell，真 VS Code 打开');
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools], { focus: [roots.api] });
  const K = 'root:' + roots.api;
  const agentT = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: K });
  const agent2T = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: K });
  const shellT = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.api, context: K, cols: 80, rows: 24 });
  const run = agentT.agent.run;
  const run2 = agent2T.agent.run;
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  // This scenario uses VS Code; the normal startup panel is now files.
  await ev(`__loom.bus.emit('toggle-code', true); true`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K)}`, '在 svc-api 上下文');
  await until(`!!${frame(K)}?.contentDocument?.querySelector('.explorer-folders-view .monaco-list-row .label-name')`, '真 VS Code 资源管理器加载', 120000);
  await until(`[...${frame(K)}.contentDocument.querySelectorAll('.explorer-folders-view .label-name')].some((e) => e.textContent.trim() === 'my notes.md')`, '资源管理器列出 my notes.md', 30000);
  // agent pane on the left, shell on the right of the same tab
  await termPaneReady(agentT.id);
  await sleep(500);

  console.log('1. 实测 VS Code 拖拽的 DataTransfer 类型');
  const data = await dragFromExplorer(K, 'go.mod');
  const types = data.items.map((i) => i.mimeType);
  console.log('    实测类型：' + types.join(', '));
  ok(types.includes('resourceurls') && types.includes('text/uri-list') && types.includes('codeeditors'), `VS Code 拖拽带 resourceurls / text/uri-list / codeeditors（共 ${types.length} 种）`);
  ok(!data.files?.length, 'VS Code 拖拽里没有 File 对象');
  ok(/^vscode-remote:\/\//.test(data.items.find((i) => i.mimeType === 'text/uri-list').data), 'uri 是 vscode-remote://');
  fs.writeFileSync(`${SHOTS}-datatransfer.json`, JSON.stringify(data, null, 2));

  console.log('2. 资源管理器 → Agent 终端：@<相对 cwd 的路径>，bracketed paste，不回车');
  let before = await inputLog(agentT.id);
  const text = await drop(paneSel(agentT.id), data, { shotName: 'hover-vscode' });
  ok(text === '松开发送给 Claude Code', `悬停覆盖层：「${text}」`);
  let got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, 'Agent 终端收到插入');
  ok(got === `${PS}@go.mod ${PE}`, `Agent 终端收到 ${JSON.stringify(got)}`);
  ok(!/[\r\n]/.test(got), '没有回车');
  ok(await ev(`!document.querySelector('.drop-overlay:not([hidden])') && !document.querySelector('.drop-target')`), '松开后覆盖层消失');
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentT.id)}`, '焦点切到该 Agent 终端');
  await shot('dropped-vscode');

  console.log('3. 含空格的文件与目录');
  const spaced = await dragFromExplorer(K, 'my notes.md');
  before = await inputLog(agentT.id);
  await drop(paneSel(agentT.id), spaced);
  got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, '插入含空格的路径');
  ok(got === `${PS}@"my notes.md" ${PE}`, `含空格加引号：${JSON.stringify(got)}`);
  const dir = await dragFromExplorer(K, 'cmd');
  before = await inputLog(agentT.id);
  await drop(paneSel(agentT.id), dir);
  got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, '插入目录');
  ok(got === `${PS}@cmd ${PE}`, `拖目录插目录路径：${JSON.stringify(got)}`);
  await droppedInto(agentT.id);

  console.log('4. 普通 shell 终端：同样插 @路径（shell 没开 2004 时不包裹）');
  await termPaneReady(shellT.id);
  before = await inputLog(shellT.id);
  const shellText = await drop(paneSel(shellT.id), data);
  ok(shellText.startsWith('松开发送给 终端「'), `shell 的覆盖层：「${shellText}」`);
  got = await untilNode(async () => { const s = (await inputLog(shellT.id)).slice(before.length); return s.includes('@go.mod') && s; }, 'shell 收到插入');
  ok(got === '@go.mod ', `shell 收到 ${JSON.stringify(got)}`);

  console.log('5. 拖到侧栏 Agent 行与 team 会话标签 = 精确投给该标签的 Agent');
  // Agent rows are keyed by terminal id (agent:<terminal>), not by run id.
  const rowSel = `document.querySelector('.t-row.agent-row[data-id="agent:${agentT.id}"]')`;
  await until(`!!${rowSel}`, '侧栏有 Agent 行');
  before = await inputLog(agentT.id);
  const rowText = await drop(rowSel, data, { shotName: 'hover-agent-row' });
  ok(rowText === '松开发送给 Claude Code', `Agent 行覆盖层：「${rowText}」`);
  got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, '经侧栏行插入');
  ok(got === `${PS}@go.mod ${PE}`, `侧栏 Agent 行 → Agent 终端收到 ${JSON.stringify(got)}`);
  await droppedInto(agentT.id);
  const sessionSel = (r, view) => `document.querySelector('.agent-session-pane[data-run="${r}"][data-view="${view}"]')`;
  const openView = async (r, view) => {
    // openAgentSession needs the run's summary card; the page loads it from
    // /api/agents asynchronously after the first paint. Under load this can
    // arrive later than the drag test's next step, which used to time out with
    // "会话标签可见" even though nothing was wrong.
    await until(`__loom.app.agents.has(${JSON.stringify(r)})`, `${view} 的 Agent 卡片已加载`);
    await ev(`__loom.agents.openAgentSession(${JSON.stringify(r)}, ${JSON.stringify(view)})`);
    await until(`!!${sessionSel(r, view)} && ${sessionSel(r, view)}.offsetParent !== null`, `${view} 会话标签可见`);
  };
  const dropOnView = async (r, termId, view, shotName) => {
    await openView(r, view);
    const b1 = (await inputLog(agentT.id)).length;
    const b2 = (await inputLog(agent2T.id)).length;
    const text = await drop(sessionSel(r, view), data, { shotName });
    const target = termId === agentT.id ? agentT.id : agent2T.id;
    const other = target === agentT.id ? agent2T.id : agentT.id;
    const got = await untilNode(async () => { const s = (await inputLog(target)).slice(target === agentT.id ? b1 : b2); return s.includes(PE) && s; }, `${view}/${r} 投递到正确终端`);
    ok(got === `${PS}@go.mod ${PE}`, `${view} 标签（${r}）→ ${target} 收到 ${JSON.stringify(got)}`);
    await droppedInto(target);
    await sleep(200);
    const otherLog = await inputLog(other);
    ok(otherLog.length === (other === agentT.id ? b1 : b2), `${view} 标签没有投给另一个 run`);
    ok(text === '松开发送给 Claude Code', `${view} 标签覆盖层：「${text}」`);
  };
  await dropOnView(run, agentT.id, 'team', 'hover-agent-team');
  await dropOnView(run2, agent2T.id, 'team', 'hover-agent2-team');
  // Closing the team view keeps the Agent's PTY alive.
  await openView(run2, 'team');
  await ev(`__loom.term.closePane(${sessionSel(run2, 'team')}.dataset.pane)`);
  await until(`!${sessionSel(run2, 'team')}`, '关闭 team 会话标签');
  ok((await apiGet(`/api/terminals/${agent2T.id}`)).alive === true, '关闭会话标签不结束 Agent terminal');
  await ev(`[...document.querySelectorAll('.agent-session-pane')].forEach((e) => __loom.term.closePane(e.dataset.pane))`);
  await until(`!document.querySelector('.agent-session-pane')`, '清理其余会话标签，避免挤占标签条');

  console.log('6. 从 Mac 拖入文件：上传后插入开发机路径');
  const png = Buffer.concat([Buffer.from('89504e470d0a1a0a', 'hex'), Buffer.alloc(2048, 7)]);
  const shotPng = path.join(macDir, 'Screen Shot 2026-10-31.png');
  const notes = path.join(macDir, 'notes.txt');
  fs.writeFileSync(shotPng, png);
  fs.writeFileSync(notes, 'hello from the Mac\n');
  // A Mac drag also lists Mac file:// URIs; they must be ignored.
  const macDrag = { items: [{ mimeType: 'text/uri-list', data: 'file://' + shotPng }], files: [shotPng, notes], dragOperationsMask: 1 };
  await focusTerm(agentT.id);
  await sleep(300);
  before = await inputLog(agentT.id);
  const upText = await drop(paneSel(agentT.id), macDrag, { shotName: 'hover-upload' });
  ok(upText === '松开发送给 Claude Code（上传 2 个文件）', `悬停覆盖层：「${upText}」`);
  const up = await untilNode(async () => (await apiGet('/__mock/uploads')).log.at(-1), 'POST /api/upload');
  ok(up.path === '/api/upload' && up.files.length === 2 && up.files[0].name === 'Screen Shot 2026-10-31.png' && up.files[0].size === png.length && up.files[1].name === 'notes.txt', `上传 2 个文件：${up.files.map((f) => f.name + ' ' + f.size + 'B').join('，')}`);
  ok(fs.readFileSync(up.files[1].path, 'utf8') === 'hello from the Mac\n', '开发机上的内容一致');
  got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, '上传后插入');
  ok(got === `${PS}@"${up.files[0].path}" @${up.files[1].path} ${PE}`, `插入返回的开发机路径：${JSON.stringify(got)}`);
  ok(!got.includes(macDir), '没有插入 Mac 上的路径');
  await droppedInto(agentT.id);
  await shot('dropped-upload');

  console.log('7. 上传失败给出原因');
  const fake = path.join(macDir, 'fake.png');
  fs.writeFileSync(fake, '#!/bin/sh\necho not an image\n');
  before = await inputLog(agentT.id);
  await drop(paneSel(agentT.id), { items: [], files: [fake], dragOperationsMask: 1 });
  await until(toastHas('上传失败：「fake.png」不是有效的图片'), '服务端拒绝伪造的图片，显示原因');
  await shot('upload-failed');
  const big = path.join(macDir, 'big.bin');
  fs.writeFileSync(big, '');
  fs.truncateSync(big, (50 << 20) + 1);
  await drop(paneSel(agentT.id), { items: [], files: [big], dragOperationsMask: 1 });
  await until(toastHas('「big.bin」超过 50 MiB'), '超过 50 MiB 的文件在页面上就被拦下');
  await sleep(500);
  ok((await inputLog(agentT.id)) === before, '失败时终端没有收到任何输入');
  ok((await apiGet('/__mock/uploads')).log.length === 1, '超限文件没有发出上传请求');

  console.log('8. Agent 终端获得焦点前经 bridge 发 saveAll');
  const tabSel = (id) => `document.querySelector('.tab[data-tab="tab-${id}"]')`;
  const savesNow = async () => (await apiGet(`/__mock/bridge/log?ws=${ws.id}`)).log.filter((x) => x.type === 'saveAll');
  const order = async () => ev('window.__order');
  const savedBeforeFocus = (o, id) => { const a = o.findIndex((x) => x.ev === 'saveAll'), b = o.findIndex((x) => x.ev === 'focus' && x.term === id); return a >= 0 && b >= 0 && a < b; };
  await focusTerm(shellT.id);
  await until(focused(shellT.id), '焦点在普通 shell 终端');
  await ev(`__loom.term.revealPane('terminal:${agentT.id}', { focus: false })`);
  await until(`document.querySelector('.pane[data-term="${agentT.id}"]')?.offsetParent !== null`, 'Agent 窗格可见');
  await sleep(500);
  await ev(`window.__order.length = 0`);
  let n = (await savesNow()).length;
  await click(paneSel(agentT.id));
  await until(focused(agentT.id), '点 Agent 窗格，焦点切到 Agent 终端');
  let o = await order();
  ok(savedBeforeFocus(o, agentT.id), `点窗格切到 Agent：saveAll 在焦点之前发出（${o.map((x) => x.ev).join(' → ')}）`);
  const saves = await savesNow();
  ok(saves.length === n + 1 && saves.at(-1).context === K, `Argo 收到 {type:"saveAll", context}（共 ${saves.length} 次）`);
  await click(`document.querySelector('.sb-search input')`);
  await until(`document.activeElement?.matches('.sb-search input')`, '焦点移到侧栏搜索框');
  await sleep(500);
  await ev(`window.__order.length = 0`);
  await click(paneSel(agentT.id));
  await until(focused(agentT.id), '点击 Agent 终端窗格');
  o = await order();
  ok(savedBeforeFocus(o, agentT.id), `点击窗格聚焦 Agent：saveAll 在焦点之前（${o.map((x) => x.ev).join(' → ')}）`);
  await sleep(500);
  await ev(`window.__order.length = 0`);
  await click(paneSel(agentT.id));
  await sleep(300);
  ok(!(await order()).some((x) => x.ev === 'saveAll'), '已经聚焦时再点不重复发');
  await focusTerm(shellT.id);
  await until(focused(shellT.id), '切回 shell');
  await sleep(500);
  ok(!(await order()).some((x) => x.ev === 'saveAll'), '聚焦普通 shell 不发 saveAll');
  await ev(`window.__order.length = 0`);
  await focusTerm(agentT.id); // programmatic, e.g. after 发送到 Agent
  await until(focused(agentT.id), '程序切换焦点到 Agent');
  o = await order();
  ok(savedBeforeFocus(o, agentT.id), `程序切换焦点同样先 saveAll（${o.map((x) => x.ev).join(' → ')}）`);
  await shot('saveall-focus');
  ok(!(await ev(toastHas('VS Code：'))), 'saveAll 不产生「VS Code：…」错误提示');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors.filter((e) => !(/status of 404/.test(e) && /\/api\/stat\?/.test(e)) && !/status of 400 \(Bad Request\).*\/api\/upload/.test(e));
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) { fs.rmSync(home, { recursive: true, force: true }); fs.rmSync(macDir, { recursive: true, force: true }); }
  console.log(failed || realErrors.length ? 'E2E（拖文件）失败' : `E2E（拖文件）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
