#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// Intercept real drags from Argo's file tree and search results, then drop
// their DataTransfer on a terminal, sidebar row or draft. Finder drops use
// real File objects. No embedded editor or install archive is used.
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
const W = 1440, H = 900;
// Full Chromium in headless mode (the headless shell has no drag and drop).
process.env.LOOM_CHROME ||= path.join(os.homedir(), '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome');
const { launchChrome, connectPage } = await import('./cdp.mjs');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-drop-'));
const roots = seed(home);
fs.writeFileSync(path.join(roots.api, 'my notes.md'), '# notes\n'); // a name with a space
const macDir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-mac-')); // "Finder" files
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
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
const requests = [];
page.on('Network.requestWillBeSent', p => requests.push(new URL(p.request.url).pathname));
page.on('Runtime.exceptionThrown', p => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
page.on('Runtime.consoleAPICalled', p => { if (p.type === 'error' || p.type === 'assert') errors.push(p.args.map(a => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', p => { if (p.entry.level === 'error') errors.push(p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Network.enable');
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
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
const paneSel = (id) => `document.querySelector('.pane[data-term="${id}"] .xterm-host')`;
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
let intercepted = null;
page.on('Input.dragIntercepted', (p) => { intercepted = p.data; });
async function dragFromExplorer(label, selector = '.files-row') {
  const at = await ev(`(() => {
    const row = [...document.querySelectorAll(${JSON.stringify(selector)})].find(el => el.dataset.path === ${JSON.stringify(path.join(roots.api, label))});
    if (!row) return null;
    row.scrollIntoView({ block: 'nearest' });
    const b = row.getBoundingClientRect();
    return { x: Math.round(b.left + 44), y: Math.round(b.top + b.height / 2) };
  })()`);
  if (!at) throw new Error('资源管理器里找不到 ' + label);
  intercepted = null;
  await page.send('Input.setInterceptDrags', { enabled: true });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: at.x, y: at.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: at.x, y: at.y, button: 'left', buttons: 1, clickCount: 1 });
  for (let i = 1; i <= 8; i++) { await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: at.x - i * 30, y: at.y, button: 'left', buttons: 1 }); await sleep(30); }
  const data = await untilNode(async () => intercepted, `文件面板开始拖动 ${label}`);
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
  console.log('0. 准备：svc-api 上下文里一个 Agent 和一个 shell，原生文件面板打开');
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools], { focus: [roots.api] });
  const K = 'root:' + roots.api;
  const agentT = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: K });
  const agent2T = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: K });
  const shellT = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.api, context: K, cols: 80, rows: 24 });
  const run2 = agent2T.agent.run;
  const host = '00000000-1111-4222-8333-000000000001';
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.loomNative = { hostID: '${host}' }` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify(K)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify(K)}`, '在 svc-api 上下文');
  await ev(`import('/js/file-explorer.js').then(m => m.setRightPanel('files'))`);
  await until(`[...document.querySelectorAll('.files-row')].some(e => e.textContent.includes('my notes.md'))`, '文件树列出 my notes.md');
  await termPaneReady(agentT.id);
  await sleep(500);

  console.log('1. 原生文件树拖拽');
  const data = await dragFromExplorer('go.mod');
  const paths = data.items.find(i => i.mimeType === 'codefiles');
  ok(paths && JSON.parse(paths.data).join() === path.join(roots.api, 'go.mod') && !data.files?.length, '文件树传递本机路径，无需重新上传');
  console.log('2. 资源管理器 → Agent 终端：@<相对 cwd 的路径>，bracketed paste，不回车');
  let before = await inputLog(agentT.id);
  const text = await drop(paneSel(agentT.id), data, { shotName: 'hover-files' });
  ok(text === '松开发送给 Claude Code', `悬停覆盖层：「${text}」`);
  let got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, 'Agent 终端收到插入');
  ok(got === `${PS}@go.mod ${PE}`, `Agent 终端收到 ${JSON.stringify(got)}`);
  ok(!/[\r\n]/.test(got), '没有回车');
  ok(await ev(`!document.querySelector('.drop-overlay:not([hidden])') && !document.querySelector('.drop-target')`), '松开后覆盖层消失');
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentT.id)}`, '焦点切到该 Agent 终端');
  await shot('dropped-files');

  console.log('3. 含空格的文件与目录');
  const spaced = await dragFromExplorer('my notes.md');
  before = await inputLog(agentT.id);
  await drop(paneSel(agentT.id), spaced);
  got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, '插入含空格的路径');
  ok(got === `${PS}@"my notes.md" ${PE}`, `含空格加引号：${JSON.stringify(got)}`);
  const dir = await dragFromExplorer('cmd');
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

  console.log('5. 验证侧栏、终端和 Chat 各自的投递目标');
  // Agent rows are keyed by terminal id (agent:<terminal>), not by run id.
  const rowSel = `document.querySelector('.t-row.agent-row[data-id="agent:${agentT.id}"]')`;
  await until(`!!${rowSel}`, '侧栏有 Agent 行');
  before = await inputLog(agentT.id);
  const rowText = await drop(rowSel, data, { shotName: 'hover-agent-row' });
  ok(rowText === '松开发送给 Claude Code', `Agent 行覆盖层：「${rowText}」`);
  got = await untilNode(async () => { const s = (await inputLog(agentT.id)).slice(before.length); return s.includes(PE) && s; }, '经侧栏行插入');
  ok(got === `${PS}@go.mod ${PE}`, `侧栏 Agent 行 → Agent 终端收到 ${JSON.stringify(got)}`);
  await droppedInto(agentT.id);
  await ev(`(() => {
    const q = document.querySelector('.files-search');
    q.value = 'go.mod'; q.dispatchEvent(new Event('input'));
  })()`);
  await until(`document.querySelector('.files-hit')`, '文件名搜索结果');
  const result = await dragFromExplorer('go.mod', '.files-hit');
  const prior = await inputLog(agentT.id);
  await termPaneReady(agent2T.id);
  before = await inputLog(agent2T.id);
  await drop(paneSel(agent2T.id), result);
  got = await untilNode(async () => { const s = (await inputLog(agent2T.id)).slice(before.length); return s.includes(PE) && s; }, '搜索结果送到第二个会话');
  ok(got === `${PS}@go.mod ${PE}` && await inputLog(agentT.id) === prior, '搜索拖拽只写入目标会话，不发送回车');
  await droppedInto(agent2T.id);
  await ev(`(async () => {
    const pane = __loom.term.paneOf(${JSON.stringify(agent2T.id)}), chat = pane.chat;
    chat.api.terminalChat = async () => ({ identity:{ run:pane.agent.run, session:'draft', engine:'claude' }, alive:true, items:[], start:0, end:0, size:0 });
    chat.setActive(true);
  })()`);
  const chat = `__loom.term.paneOf(${JSON.stringify(agent2T.id)}).chat`;
  await until(`${chat}.identity?.session === 'draft' && ${chat}.composer.checkVisibility()`, 'Chat 草稿可用');
  before = await inputLog(agent2T.id);
  const point = await center(`${chat}.input`);
  for (const type of ['dragEnter', 'dragOver', 'drop']) await page.send('Input.dispatchDragEvent', { type, ...point, data: result });
  await until(`${chat}.attachmentList.querySelector('.chat-attachment')?.title === ${JSON.stringify(path.join(roots.api, 'go.mod'))}`, 'Chat 添加文件引用');
  const withOffer = async (source, payload) => {
    const offer = { v: 1, host: source, drag: 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee' };
    const data = { ...payload, items: [...payload.items, { mimeType: 'application/x-loom-files+json', data: JSON.stringify(offer) }] };
    const pos = await center(`${chat}.input`);
    for (const type of ['dragEnter', 'dragOver', 'drop']) await page.send('Input.dispatchDragEvent', { type, ...pos, data });
  };
  await withOffer(host, spaced);
  await until(`${chat}.attachmentList.querySelectorAll('.chat-attachment')[1]?.title === ${JSON.stringify(path.join(roots.api, 'my notes.md'))}`, '同一主机的传输请求只添加文件引用');
  ok(await ev(`${chat}.empty.checkVisibility() && getComputedStyle(${chat}.empty, '::before').backgroundImage.includes('argo-horizon.svg') && !${chat}.empty.querySelector('p,svg')`), '空白 Chat 只有帆船和标题');
  await shot('draft-reference');
  await withOffer('00000000-1111-4222-8333-000000000002', dir);
  await until(`${chat}.notice.textContent.includes('跨主机')`, '其他主机的同名路径不会进入草稿');
  ok(await ev(`${chat}.attachments.length === 2`), '跨主机拒绝后草稿引用保持原样');
  ok(await inputLog(agent2T.id) === before, '拖入 Chat 只放到草稿里，不改终端');
  await ev(`${chat}.setActive(false)`);
  await ev(`${chat}.setActive(true)`);
  await until(`${chat}.composer.checkVisibility() && ${chat}.attachmentList.querySelectorAll('.chat-attachment').length === 2`, '切回当前 Chat 后两项草稿引用保持原样');
  await ev(`${chat}.setActive(false)`);
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run2)})`);
  await until(`!!document.querySelector('.session-info .agent-session-body')`, '会话信息打开');
  await ev(`__loom.agents.closeDrawer()`);
  ok((await apiGet(`/api/terminals/${agent2T.id}`)).alive === true, '关闭会话信息不结束终端');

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

  ok(!requests.some(url => /\/vscode\/|\/editor$/.test(url)) && !await ev(`!!document.querySelector('.code-frame iframe')`), '启动、切换焦点和文件拖拽均不加载完整 IDE');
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
