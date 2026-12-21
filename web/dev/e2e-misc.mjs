#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// End-to-end check of the v1.10 web "misc" features against dev/mock.mjs
// (+ mock-misc.mjs) in headless Chromium over CDP: ptyd stream protocol
// (ack / snapshot / since / gap), hidden terminals and the xterm LRU,
// bracketed and image paste, alt-screen wheel coalescing, the agent state
// model (attention, unread, notifications, reset, 上游出错, 未托管 Agent),
// multi-repo tasks, loomd ui events and link state / RTT.
// Fails on any page exception / console error. Screenshots: <prefix>-*.png.
//
//   node web/dev/e2e-misc.mjs [--shots /tmp/loom-misc] [--keep]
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
const SHOTS = opt('--shots') || '/tmp/loom-misc';
const W = 1440, H = 900;

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-misc-home-'));
const roots = seed(home);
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
let requests = [];
page.on('Network.requestWillBeSent', (p) => requests.push(p.request.url));
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Network.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
// stand-in for the Mac shell bridge so notify/badge can be asserted
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.__posts = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } }; }` });

// Status-bar elements painted in the Agent waiting orange (text or fill), split
// into the 「N 等你回答」 count and everything else (OR-008).
const statusbarOrange = `(() => {
  const orange = new Set(['rgb(254, 110, 0)', 'rgb(255, 185, 109)']);
  const out = { wait: null, outside: [] };
  for (const el of document.querySelectorAll('#statusbar *')) {
    const cs = getComputedStyle(el);
    const hit = [cs.color, cs.backgroundColor, cs.borderTopColor].some((c) => orange.has(c));
    if (el.matches('.sb-item .wait')) out.wait = cs.color;
    else if (hit && !el.closest('.sb-item .wait')) out.outside.push(el.className || el.tagName);
  }
  return out;
})()`;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
let step = 0;
const results = [];
const numbers = {};
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push('✓ ' + msg);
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
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${String(++step).padStart(2, '0')}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
const KEYS = { Enter: 13, Escape: 27 };
async function key(k, { ctrl = false } = {}) {
  const vk = KEYS[k] || k.toUpperCase().charCodeAt(0);
  const code = KEYS[k] ? k : 'Key' + k.toUpperCase();
  const text = !ctrl && k.length === 1 ? k : k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: ctrl ? 2 : 0, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: ctrl ? 2 : 0 });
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
// Checkout presets resize task dialogs after repository selection. Activate
// the current footer control atomically instead of retaining stale pointer
// coordinates across separate driver commands.
const press = (selector) => until(`(() => { const b = ${selector}; if (!b || b.disabled || !b.getClientRects().length) return false; b.click(); return true; })()`, '对话框按钮可操作');
// v2 navigation (8124a2a): contexts are no longer permanent sidebar rows; the
// same rows (and their right-click menus) live in the on-demand directory
// picker. The tests below keep the user's intent and only open that picker.
const ctxRow = (k) => `document.querySelector('.dialog .directory-option[data-ctx=' + CSS.escape(${JSON.stringify(k)}) + ']')`;
async function openDirs() {
  if (await ev(`!!document.querySelector('.dialog .directory-option[data-ctx]')`)) return;
  await click(q('#sidebar .sb-more'));
  await click(byText('.menu [role=menuitem]', '选择工作目录'));
  await until(q('.dialog .directory-option[data-ctx]'), '工作目录选择器打开');
}
async function closeDirs() {
  await ev(`(() => { const d = document.querySelector('.dialog .directory-list')?.closest('.dialog'); d?.querySelector('header .icon-btn')?.click(); })()`);
  await until(`!document.querySelector('.dialog .directory-list')`, '关闭工作目录选择器');
}
async function ctxMenu(k) {
  await openDirs();
  await click(ctxRow(k), { button: 'right' });
  await until(q('.menu'), '右键菜单打开');
}
// Creating a task adds worktree roots to the Project but does not silently
// change the Workspace's followed set (docs/api.md v1.33). Follow them, just
// as 「管理关注仓库…」 would, so the new task context is reachable in the picker.
async function focusAllRoots() {
  const w = (await apiGet('/api/workspaces')).find((x) => x.id === wsId);
  await apiPost(`/api/workspaces/${wsId}`, { focus: w.roots.map((r) => r.path) }, 'PUT');
  await ev(`(async () => { __loom.app.workspaces = await __loom.hostApi(__loom.activeHostID()).workspaces(); })()`);
}
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
const termText = (id) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`;
const flowStats = (id) => apiGet(`/__mock/terminals/${id}/flow`);
const pageFlow = (id) => ev(`JSON.stringify(__loom.term.paneOf(${JSON.stringify(id)}).flow.stats)`).then(JSON.parse);
const K = { api: 'root:' + roots.api, web: 'root:' + roots.web, tools: 'root:' + roots.tools, task: 'task:feat-billing', container: 'root:' + roots.container };
const out = (id, data) => apiPost(`/__mock/terminals/${id}/output`, { data });
const posts = (type) => ev(`window.__posts.filter((m) => m.type === ${JSON.stringify(type)})`);
async function newShell(ctx) {
  await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  const had = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newTerminal()`);
  const list = await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.length > ${had.size} && j; })()`, '新终端');
  const t = list.find((x) => !had.has(x.id));
  await until(`${termText(t.id)}.includes('@mock:')`, '提示符出现');
  return t.id;
}
async function focusTerm(id) {
  await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(id)}`, '终端获得焦点');
}
const pngBytes = Buffer.from('89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d4944415478da63f8ffff3f0005fe02fea7d6a4d60000000049454e44ae426082', 'hex');

let failed = null;
let wsId;
try {
  console.log('1. 启动');
  const setup = await apiGet('/api/worktree-setup?repo=' + encodeURIComponent(roots.api));
  ok(setup.supported === true && Object.keys(setup.config).length === 0, '真实夹具仓库返回空检出预设，不是路由 404');
  // The v2 directory picker only lists followed roots. Follow every repo the
  // mock scenario uses so its rows (and right-click task menus) are reachable.
  const ws = await createProjectFixture(apiPost, 'demo', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools],
    { focus: [roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools] });
  wsId = ws.id;
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');

  console.log('2. 终端流控：snapshot、每 ~5000 字节 ack、回放一次 write');
  const sh1 = await newShell(K.api);
  let fs1 = await flowStats(sh1);
  ok(fs1.attaches === 1 && fs1.snapshots === 1 && fs1.sinceSeen[0] === null, 'attach 用 ?flow=1，首帧 snapshot（新终端不带 since）');
  await focusTerm(sh1);
  await type('flood 4');
  await key('Enter');
  await until(`${termText(sh1)}.includes('flood done')`, '4 MiB 输出处理完', 20000);
  fs1 = await flowStats(sh1);
  numbers.acked = fs1.acked; numbers.maxUnacked = fs1.maxUnacked;
  numbers.floodGaps = fs1.gaps;
  // the mock writes without PTY back-pressure, so a slow page falls behind the 1 MiB buffer and gets gaps (tail kept)
  ok(fs1.acked > 1 << 20 && fs1.maxUnacked <= (100 << 10) + (64 << 10), `页面回 ack（共 ${(fs1.acked / 1048576).toFixed(1)} MiB，gap ${fs1.gaps} 次），未确认量最高 ${(fs1.maxUnacked / 1024).toFixed(0)} KiB（服务端 100 KiB 停发）`);
  let pf = await pageFlow(sh1);
  ok(pf.acks > 0 && pf.ackedBytes / pf.acks >= 5000 && pf.ackedBytes / pf.acks < 70000, `处理满 5000 字节就 ack（平均每 ${(pf.ackedBytes / pf.acks).toFixed(0)} 字节一个：xterm 每处理完一帧回调一次）`);

  console.log('3. 断线重连带 since：不 reset、不重放');
  await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).term.clear()`);
  await type('echo MARK-ONE');
  await key('Enter');
  await until(`${termText(sh1)}.includes('MARK-ONE\\n')`, 'MARK-ONE 输出');
  const before = await pageFlow(sh1);
  await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).sock.ws.close()`);
  await until(`(async () => (await (await fetch('/__mock/terminals/${sh1}/flow', { headers: ${JSON.stringify(AUTH)} })).json()).attaches === 2)()`, '自动重连');
  fs1 = await flowStats(sh1);
  ok(fs1.resumes === 1 && fs1.sinceSeen[1] > 0, `重连带 since=${fs1.sinceSeen[1]}，服务端 resume:true`);
  await type('echo MARK-TWO');
  await key('Enter');
  await until(`${termText(sh1)}.includes('MARK-TWO\\n')`, 'MARK-TWO 输出');
  pf = await pageFlow(sh1);
  // A resume starts at the client's processed offset; bytes the server already
  // produced beyond it are backlog delivered as a replay window. That is not a
  // duplicate: the contract is no reset, resume:true, and no repeated screen
  // lines (next assertion). Only bytes before `since` would be a real replay.
  ok(pf.resets === before.resets && pf.resumes === 1 && pf.replayBytes >= before.replayBytes, '重连后没有 reset，服务端 resume，未处理积压按 replay 补齐');
  ok(await ev(`${termText(sh1)}.split('\\n').filter((l) => l.trimEnd() === 'MARK-ONE').length === 1`), '屏幕上 MARK-ONE 只出现一次（没有重复回放）');

  console.log('4. gap：静默重新拿快照');
  await apiPost(`/__mock/terminals/${sh1}/gap`);
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).flow.stats.gaps === ${pf.gaps + 1}`, '页面收到 gap');
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).flow.stats.replays === ${pf.replays + 1}`, 'gap 后的快照回放');
  // replays increments before xterm's asynchronous write/parser callback.
  // Wait for the restored screen before reading the same stats/content.
  await until(`!__loom.term.paneOf(${JSON.stringify(sh1)}).syncing && ${termText(sh1)}.includes('MARK-TWO')`, 'gap 回放已解析到最新屏幕');
  pf = await pageFlow(sh1);
  ok(pf.resets === before.resets + 1 && await ev(`${termText(sh1)}.includes('MARK-TWO')`), 'gap → reset 一次 + 一次 write 回放，画面仍是最新内容');
  ok(await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).banner.hidden`), 'gap 不显示任何提示（静默）');

  console.log('5. 刷新页面：新 xterm 实例回放只用一次 write');
  await page.send('Page.reload', {});
  await until(`document.documentElement.dataset.ready === '1' && !!__loom.term.paneOf(${JSON.stringify(sh1)})`, '刷新后就绪');
  await until(`${termText(sh1)}.includes('MARK-TWO')`, '画面回放');
  pf = await pageFlow(sh1);
  ok(pf.replays === 1 && pf.writes === 1 && pf.resets === 0, `回放 ${(pf.replayBytes / 1024).toFixed(0)} KiB，一次 write`);

  console.log('6. 隐藏终端照常接收输出；xterm LRU 淘汰与恢复');
  const sh2 = await newShell(K.web);
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await out(sh2, 'HIDDEN-OUTPUT-1\r\n');
  await until(`${termText(sh2)}.includes('HIDDEN-OUTPUT-1')`, '隐藏的 svc-web 终端收到输出');
  ok(await ev(`document.querySelector('[data-pane="terminal:${sh2}"]').closest('.ctx-space').hidden`), '它确实不可见，且 xterm 实例和 socket 都在');
  const sh3 = await newShell(K.tools);
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  // Showing svc-api again must make sh1 the most recently used pane; only
  // then is sh2 (created earlier and hidden since) the deterministic LRU.
  // Wait for that observable pool order instead of assuming the touch landed
  // before the next page evaluation.
  // The pool is keyed by host + terminal id (the page's own daemon is `self`).
  const poolKey = (id) => `self\u0000terminal\u0000${id}`;
  await until(`__loom.term.termPool.live()[0] === ${JSON.stringify(poolKey(sh1))}`, 'svc-api terminal becomes the most recently used pane');
  const live0 = await ev(`__loom.term.termPool.live()`);
  await ev(`__loom.term.termPool.setMax(2)`);
  ok(await ev(`__loom.term.termPool.live().length === 2 && ${JSON.stringify(live0.at(-1))} === ${JSON.stringify(poolKey(sh2))} && __loom.term.paneOf(${JSON.stringify(sh2)}).released && __loom.term.paneOf(${JSON.stringify(sh2)}).term === null`), `预算 2：${live0.length} 个实例里最久没用的 svc-web 终端被释放（xterm 与 socket）`);
  ok(await ev(`!__loom.term.paneOf(${JSON.stringify(sh1)}).released`), '正在看的终端不会被淘汰');
  // Restore the budget before reviving sh2. Reviving calls pool.touch(); with
  // max=2 that touch evicts another LRU pane (sh1 or sh3 depending on focus
  // order), which made this test flaky under load. The replay assertions below
  // only need sh2 to come back, not a 2-pane budget.
  await ev(`__loom.term.termPool.setMax(40)`);
  await out(sh2, 'WHILE-RELEASED\r\n');
  await ev(`__loom.switchContext(${JSON.stringify(K.web)})`);
  await until(`!__loom.term.paneOf(${JSON.stringify(sh2)}).released && ${termText(sh2)}.includes('WHILE-RELEASED')`, '切回来：重建 xterm 并回放（含释放期间的输出）');
  pf = await pageFlow(sh2);
  // The stream contract writes one replay per geometry segment (xterm must be
  // resized between them), so the expected number of writes is 1 + the number
  // of size changes inside the replayed range. Whether a segment exists
  // depends on when the pane settled its geometry; that is not duplication.
  const sz = await apiGet(`/__mock/terminals/${sh2}/sizes`);
  const segments = sz.sizes.filter((g) => g.offset > 0 && g.offset < sz.total).length;
  ok(pf.replays === 1 && pf.writes === 1 + segments && pf.replayBytes === sz.total,
    `被淘汰的终端切回来时一次回放（${segments} 个几何段 → ${1 + segments} 次 write，${pf.replayBytes} 字节）`);

  console.log('7. 切工作区不释放 xterm：回来时不重放');
  const ws2 = await createProjectFixture(apiPost, 'notes', [roots.notes]);
  await ev(`(async () => { __loom.app.workspaces = await __loom.hostApi(__loom.activeHostID()).workspaces(); })()`);
  await ev(`void (window.__keep = __loom.term.paneOf(${JSON.stringify(sh1)}))`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '切到 notes 工作区');
  // Condition-based wait: a workspace switch must keep the old pane's xterm and
  // its io socket alive. Under load the switch can still be settling when the
  // first output arrives, so wait for the socket first, then for the bytes.
  // The thrown reason makes a real regression (released xterm/closed socket)
  // distinguishable from a slow run.
  await until(`(() => {
    const p = window.__keep;
    if (!p) throw new Error('pane missing');
    if (!p.term) throw new Error('xterm missing; released=' + p.released);
    if (p.released) throw new Error('xterm released');
    if (!p.sock) throw new Error('socket missing');
    if (!p.sock.open) throw new Error('socket ' + p.sock.state);
    if (p.syncing) throw new Error('flow syncing');
    return true;
  })()`, '别的工作区终端连接仍在', 20000);
  await out(sh1, 'WHILE-AWAY\r\n');
  await until(`(() => {
    const p = window.__keep;
    if (!p) throw new Error('pane missing');
    if (!p.term) throw new Error('xterm released=' + p.released);
    if (!p.sock?.open) throw new Error('socket ' + (p.sock?.state || 'none'));
    const b = p.term.buffer.active;
    let s = '';
    for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true);
    if (s.includes('WHILE-AWAY')) return true;
    throw new Error('output missing; released=' + p.released + '; sock=' + (p.sock?.state || 'none') + '; tail=' + s.slice(-160));
  })()`, '别的工作区的终端仍在接收输出', 30000);
  ok(true, '别的工作区的终端仍在接收输出（xterm 没释放）');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)} && __loom.term.paneOf(${JSON.stringify(sh1)}) === window.__keep`, '切回 demo：同一个窗格对象');
  pf = await pageFlow(sh1);
  ok(pf.replays === 1 && pf.writes > 1, '切回来没有再回放');

  console.log('8. 粘贴：Agent 多行一律 bracketed；截图粘贴；普通 shell 未开 2004 时多行先确认');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`__loom.term.newAgent('claude')`);
  const agentTerm = (await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.find((t) => t.agent); })()`, 'Agent 终端')).id;
  const run = (await apiGet(`/api/terminals/${agentTerm}`)).agent.run;
  await until(`${termText(agentTerm)}.includes('mock agent')`, 'Agent 启动');
  await out(agentTerm, '\x1b[?2004l'); // this CLI did not turn on bracketed paste
  await until(`__loom.term.paneOf(${JSON.stringify(agentTerm)}).bracketedMode === false`, '2004 关闭');
  const paste = (id, js) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const dt = new DataTransfer(); ${js}; p.term.textarea.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
  let b0 = (await inputLog(agentTerm)).length;
  await paste(agentTerm, `dt.setData('text/plain', 'line one\\nline two')`);
  await sleep(300);
  ok((await inputLog(agentTerm)).slice(b0) === '\x1b[200~line one\rline two\x1b[201~', 'Agent 终端（未开 2004）多行粘贴 → bracketed paste');
  // FT59-01: a plain shell without 2004 asks before a multi-line paste.
  const pasteDlg = byText('.dialog h2', '行到终端');
  const pasted1 = async (text, label) => {
    const b = (await inputLog(sh1)).length;
    await paste(sh1, `dt.setData('text/plain', ${JSON.stringify(text)})`);
    if (label) { await until(pasteDlg, '粘贴确认框'); await click(byText('.dialog footer .btn', label)); await until(`!${pasteDlg}`, '确认框关闭'); }
    await sleep(300);
    return (await inputLog(sh1)).slice(b);
  };
  b0 = (await inputLog(sh1)).length;
  await paste(sh1, `dt.setData('text/plain', 'echo a\\necho b\\n')`);
  await until(byText('.dialog h2', '粘贴 2 行到终端？'), '多行粘贴先确认');
  ok(await ev(`document.querySelector('.dialog .paste-preview').textContent === 'echo a\\necho b' && !!${byText('.dialog p', '共 2 行，会逐行执行')}`), '确认框写明行数并预览前几行');
  ok((await inputLog(sh1)).slice(b0) === '', '回答之前一个字节都没写进终端');
  await click(byText('.dialog footer .btn', '逐行执行'));
  await sleep(300);
  ok((await inputLog(sh1)).slice(b0) === 'echo a\recho b\r', '「逐行执行」= xterm 原样粘贴（CR 行尾、不加括号）');
  ok(await pasted1('cd /srv \\\n  && make\n', '作为一行粘贴') === 'cd /srv && make', '「作为一行粘贴」：续行合并、不带回车');
  ok(await pasted1('x\ny', '取消') === '', '「取消」什么都不写');
  ok(await pasted1('echo t\n') === 'echo t' && !(await ev(pasteDlg)), '只有末尾换行：不问，去掉换行再粘贴');
  // The answer applies to the pane as it is then: 2004 turned on while the
  // dialog was open brackets the paste instead of running it.
  b0 = (await inputLog(sh1)).length;
  await paste(sh1, `dt.setData('text/plain', 'p\\nq')`);
  await until(pasteDlg, '粘贴确认框');
  await out(sh1, '\x1b[?2004h');
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).bracketedMode === true`, '确认期间程序开启 2004');
  await click(byText('.dialog footer .btn', '逐行执行'));
  await sleep(300);
  ok((await inputLog(sh1)).slice(b0) === '\x1b[200~p\rq\x1b[201~', '确认期间开了 2004：按当时的模式括起来，不逐行执行');
  ok(await pasted1('r\ns') === '\x1b[200~r\rs\x1b[201~', '开着 2004 的终端照旧不拦');
  await out(sh1, '\x1b[?2004l');
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).bracketedMode === false`, '2004 关闭');
  // The pane menu's 「粘贴」 is the other entry point.
  await ev(`Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { readText: async () => 'm1\\nm2' } })`);
  await focusTerm(sh1);
  await click(`__loom.term.paneOf(${JSON.stringify(sh1)}).host`, { button: 'right' });
  await until(byText('.menu button', '粘贴'), '终端右键菜单');
  b0 = (await inputLog(sh1)).length;
  await click(byText('.menu button', '粘贴'));
  await until(byText('.dialog h2', '粘贴 2 行到终端？'), '菜单「粘贴」同样先确认');
  await click(byText('.dialog footer .btn', '取消'));
  await until(`!${pasteDlg}`, '确认框关闭');
  ok((await inputLog(sh1)).slice(b0) === '', '菜单「粘贴」取消后没有写入');
  await focusTerm(agentTerm);
  await ev(`__loom.app.settings.pasteGuard = false`);
  ok(await pasted1('k1\nk2') === 'k1\rk2' && !(await ev(pasteDlg)), '设置关闭：照 xterm 原样粘贴，不问');
  await ev(`__loom.app.settings.pasteGuard = true`);
  // FT59-07: a Mac path pasted into a remote host's terminal. A fake Mac
  // shell checks every message it gets (wrong ones are recorded and answered
  // "not found") and answers like FileTransferCenter does.
  const macPath = '/Users/x/Downloads/crash 1.log';
  await ev(`(() => { window.__savedWebkit = window.webkit; window.__shellBad = []; window.__shellPosts = []; window.__shellAnswer = { found: true, name: 'crash 1.log', size: 1234, max: 52428800 };
    window.loom = { ...(window.loom || {}), shell: { build: 1, caps: ['paste.path'] } };
    const uuid = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/;
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
      if (m.type !== 'pastedPath' && m.type !== 'pastedPathUpload') return window.__savedWebkit?.messageHandlers?.loom?.postMessage(m);
      window.__shellPosts.push(m);
      const ok = uuid.test(m.id) && m.path === ${JSON.stringify(macPath)};
      if (!ok) window.__shellBad.push(m);
      const reply = m.type === 'pastedPath' ? (ok ? { phase: 'stat', ...window.__shellAnswer } : { phase: 'stat', found: false })
        : ok ? window.__shellUpload : { phase: 'error', error: 'bad request' };
      setTimeout(() => window.loomFileTransfer.receive({ id: m.id, ...reply }));
    } } } }; return true; })()`);
  const macToast = byText('.toasts .toast', '这是 Mac 上的文件「crash 1.log」');
  b0 = (await inputLog(sh1)).length;
  await paste(sh1, `dt.setData('text/plain', ${JSON.stringify(macPath)})`);
  await until(macToast, 'Mac 路径提示');
  ok((await inputLog(sh1)).slice(b0) === macPath, 'Mac 路径原样粘贴，提示不挡输入');
  ok(await ev(`${macToast}.textContent.includes('1 KiB') && !!${macToast}.querySelector('.toast-action')`), '提示写明大小并给「上传到远程并插入路径」');
  await ev(`window.__shellUpload = { phase: 'done', file: { path: '/run/u/ab/crash 1.log', name: 'crash 1.log', size: 1234 } }`);
  await click(`${macToast}.querySelector('.toast-action')`);
  const expectedPaste = macPath + "'/run/u/ab/crash 1.log' ";
  for (let i = 0; i < 50 && (await inputLog(sh1)).length < b0 + expectedPaste.length; i++) await sleep(100);
  const pastedPath = (await inputLog(sh1)).slice(b0);
  ok(pastedPath === expectedPaste, '点了才上传，插入引号包好的开发机路径' + (pastedPath === expectedPaste ? '' : JSON.stringify(pastedPath)));
  ok(await ev(`__shellPosts.map((m) => m.type).join() === 'pastedPath,pastedPathUpload' && __shellBad.length === 0`), '壳收到一次查询、一次上传，参数正确');
  // The shell refuses (clipboard changed since the paste, cancelled on the Mac): nothing is inserted.
  for (const [answer, says] of [[{ phase: 'error', error: '剪贴板里已经不是这个文件的路径，或 Mac 上没有这个文件；没有上传' }, '剪贴板里已经不是这个文件的路径'], [{ phase: 'cancelled' }, '已取消上传']]) {
    b0 = (await inputLog(sh1)).length;
    await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove()); window.__shellUpload = ${JSON.stringify(answer)}`);
    await paste(sh1, `dt.setData('text/plain', ${JSON.stringify(macPath)})`);
    await until(macToast, 'Mac 路径提示');
    await click(`${macToast}.querySelector('.toast-action')`);
    await until(byText('.toasts .toast', says), '如实提示：' + says);
    ok((await inputLog(sh1)).slice(b0) === macPath, '没有上传时只有原文：' + says);
  }
  // Not a file on this Mac (or a local host: the shell answers found:false), or too big.
  for (const [answer, check] of [[{ found: false }, 'no toast'], [{ found: true, name: 'big.bin', size: 60 << 20, max: 52428800 }, '超过 50 MiB']]) {
    await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove()); window.__shellAnswer = ${JSON.stringify(answer)}; __shellPosts.length = 0`);
    await paste(sh1, `dt.setData('text/plain', ${JSON.stringify(macPath)})`);
    await until(`__shellPosts.length === 1`, '壳收到查询');
    await sleep(300);
    if (check === 'no toast') ok(!(await ev(`!!${macToast}`)) && !(await ev(`!!document.querySelector('.toasts .toast-action')`)), '壳说不是 Mac 上的文件：不提示');
    else ok(await ev(`!!${byText('.toasts .toast', '超过 50 MiB')} && !document.querySelector('.toasts .toast-action')`), '太大：只提示，不给上传');
  }
  // A dev-machine path, two lines, or an old shell without the capability: the shell is not asked.
  await ev(`__shellPosts.length = 0`);
  for (const text of ['/home/x/a.log', '/Users/x/a.log\n/Users/x/b.log']) await paste(sh1, `dt.setData('text/plain', ${JSON.stringify(text)})`);
  await ev(`window.loom.shell = { build: 1, caps: [] }`);
  await paste(sh1, `dt.setData('text/plain', ${JSON.stringify(macPath)})`);
  await sleep(300);
  ok(await ev(`__shellPosts.length === 0`), '非 Mac 路径、多行、旧壳：不问壳');
  await ev(`document.querySelectorAll('.dialog footer .btn').forEach((b) => { if (b.textContent === '取消') b.click(); }); document.querySelectorAll('.toasts .toast').forEach((t) => t.remove()); if (window.__savedWebkit) window.webkit = window.__savedWebkit; else delete window.webkit; delete window.loom.shell; void 0`);
  await until(`!document.querySelector('.dialog')`, '多行确认框已关');
  // FT59-06: a 200 KiB bracketed paste over the HTTP fallback (socket
  // unusable), the 2nd of its 4 requests refused: the rest is dropped, the
  // paste is closed with ESC[201~ and the toast says how much went out.
  await out(sh1, '\x1b[?2004h');
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).bracketedMode === true`, '2004 开启');
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(sh1)}); window.__plainSend = p.sock.sendInput; p.sock.sendInput = () => false;
    window.__fetch0 = window.fetch; window.__inputPosts = 0;
    window.fetch = (u, init) => { if (init?.method === 'POST' && String(u).includes('/api/terminals/') && String(u).endsWith('/input') && ++window.__inputPosts === 2) return Promise.resolve(new Response(JSON.stringify({ error: 'fixture down' }), { status: 503, headers: { 'Content-Type': 'application/json' } })); return window.__fetch0(u, init); };
    return true; })()`);
  b0 = (await inputLog(sh1)).length;
  await paste(sh1, `dt.setData('text/plain', 'x'.repeat(200 * 1024))`);
  await until(byText('.toasts .toast', '粘贴只发出了前 64 KiB / 共 200 KiB'), '分片中断如实提示');
  await sleep(300);
  const cut = (await inputLog(sh1)).slice(b0);
  ok(cut === '\x1b[200~' + 'x'.repeat((64 << 10) - 6) + '\x1b[201~', `只到达第 1 片并补发 ESC[201~（${cut.length} 字符），后面的片不再发出`);
  ok(await ev(`window.__inputPosts === 3`), '第 2 片失败后只再发了补的结束标记');
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(sh1)}); p.sock.sendInput = window.__plainSend; window.fetch = window.__fetch0; document.querySelectorAll('.toasts .toast').forEach((t) => t.remove()); return true; })()`);
  await out(sh1, '\x1b[?2004l');
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).bracketedMode === false`, '2004 关闭');
  b0 = (await inputLog(agentTerm)).length;
  await paste(agentTerm, `dt.items.add(new File([new Uint8Array(${JSON.stringify([...pngBytes])})], 'shot.png', { type: 'image/png' }))`);
  const pasted = await until(`(async () => { const j = await (await fetch('/__mock/terminals/${agentTerm}/input-log', { headers: ${JSON.stringify(AUTH)} })).json(); const s = j.data.slice(${b0}); return s.includes('.png ') && s; })()`, '截图路径贴进终端');
  // BG222-01: an Agent gets the path through deliver() (one bracketed paste,
  // queued behind a dialog), never as bare keys.
  const imgPath = pasted.replace(/^\x1b\[200~/, '').replace(/\x1b\[201~$/, '').trim();
  ok(pasted === `\x1b[200~${imgPath} \x1b[201~` && imgPath.includes('/paste/paste-') && fs.readFileSync(imgPath).equals(pngBytes), `截图粘贴：POST /api/paste-image → ${path.basename(imgPath)} 内容一致，路径作为一次粘贴发给 Agent`);
  b0 = (await inputLog(sh1)).length;
  await paste(sh1, `dt.items.add(new File([new Uint8Array(${JSON.stringify([...pngBytes])})], 'shot.png', { type: 'image/png' }))`);
  const shPasted = await until(`(async () => { const j = await (await fetch('/__mock/terminals/${sh1}/input-log', { headers: ${JSON.stringify(AUTH)} })).json(); const s = j.data.slice(${b0}); return s.includes('.png ') && s; })()`, '截图路径贴进普通 shell');
  ok(/^\/\S+\/paste\/paste-\S+\.png $/.test(shPasted), `普通 shell 截图粘贴：路径原样写入（${JSON.stringify(shPasted)}）`);

  console.log('9. alt-screen 下滚轮按动画帧合并');
  await out(sh1, '\x1b[?1049h\x1b[?1000h\x1b[?1006h');
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).term.buffer.active.type === 'alternate'`, '进入备用屏');
  b0 = (await inputLog(sh1)).length;
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(sh1)}); p.wheel.events = 0; p.wheel.sends = 0; const el = p.host.querySelector('.xterm-screen') || p.host; const box = el.getBoundingClientRect(); for (let i = 0; i < 8; i++) el.dispatchEvent(new WheelEvent('wheel', { clientX: box.x + 20, clientY: box.y + 20, deltaY: 120, deltaMode: 0, bubbles: true, cancelable: true })); })()`);
  await sleep(200);
  const wh = JSON.parse(await ev(`JSON.stringify(__loom.term.paneOf(${JSON.stringify(sh1)}).wheel)`));
  const sent = (await inputLog(sh1)).slice(b0);
  ok(wh.events === 8 && wh.sends === 1 && sent.length > 0, `8 次滚轮 → 1 帧发送（${JSON.stringify(sent).slice(0, 40)}…）`);
  await out(sh1, '\x1b[?1006l\x1b[?1000l\x1b[?1049l');

  console.log('10. Agent 状态：注意力顺序、上游出错、通知、未读、角标、重置');
  await ev(`__loom.switchContext(${JSON.stringify(K.web)})`); // look elsewhere
  await ev(`window.__posts.length = 0`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'working'`, 'working');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'error', upstream: true });
  await until(`!!document.querySelector('.t-row.agent-row .st.error') && !!document.querySelector('.ws-row .st.error')`, '侧栏 Agent 行显示红色状态点，工作区汇总错误');
  ok(await ev(`document.querySelector('.t-row.agent-row').getAttribute('aria-label').includes('上游出错')`), 'error 显示「上游出错」（不是黄色「等你回答」）');
  const projectRow = `document.querySelector('.project-row.contains-active')`;
  ok(await ev(`${projectRow}.getAttribute('aria-label').includes('1 出错') && !${projectRow}.querySelector('.st.error')`), '项目展开时保留错误计数的无障碍描述，不重复显示状态点');
  await ev(`${projectRow}.click()`);
  await until(`${projectRow}.querySelector('.st.error')`, '折叠后项目行接替显示错误状态');
  await ev(`${projectRow}.click()`);
  await until(`document.querySelector('.agent-row .st.error')`, '重新展开恢复会话错误状态');
  // OR-002/D54: the error reaches the shell through /api/attention; the page
  // itself no longer posts an Agent notification.
  await sleep(200);
  ok(await ev(`window.__posts.every((m) => m.type !== 'notify')`), '页面不再直接发 Agent 通知（D54：通知由壳产生）');
  await shot('upstream-error');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting' });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'waiting'`, 'waiting');
  ok(await ev(`window.__posts.filter((m) => m.type === 'badge').at(-1).count === 1`), 'Dock 角标 = 1（waiting 数）');
  // The removed all-project Agent summary stays absent, including at narrow widths.
  const sbAgents = `document.querySelector('#statusbar [data-key="agents"]')`;
  ok(await ev(`!${sbAgents} && !document.querySelector('#statusbar').textContent.includes('全项目')`), '底栏不再显示全项目 Agent 统计入口');
  const waitColors = JSON.parse(await ev(`JSON.stringify(${statusbarOrange})`));
  ok(waitColors.outside.length === 0, 'Agent 等待不会把其他底栏项染成橙色');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: H, deviceScaleFactor: 1, mobile: false });
  await sleep(100);
  ok(await ev(`!${sbAgents}`), '900 px 窄窗口下不再出现全项目统计入口');
  await shot('statusbar-compact-900');
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  await ev(`document.querySelector('#sidebar .sb-more').click()`);
  await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find(n => n.textContent.trim() === '总览').click()`);
  await until(`!document.querySelector('#overview').hidden && !!document.querySelector('#overview .ov-card[data-run="${run}"]')`, '左栏总览仍可打开并显示等你的 Agent');
  await ev(`import('/js/overview.js').then((m) => m.closeOverview())`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'working'`, '回到 working');
  ok(await ev(`window.__posts.filter((m) => m.type === 'badge').at(-1).count === 0`), '不再等待：角标清零');
  await ev(`window.__posts.length = 0`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'done'`, 'done');
  await until(`!!document.querySelector('.t-row.agent-row.unread')`, '侧栏 Agent 行未读加粗');
  ok(await ev(`getComputedStyle(document.querySelector('.t-row.agent-row.unread .nm')).fontWeight === '600'`), '未读 = 加粗');
  // 8124a2a removed permanent context rows, so "completed-unread before idle"
  // ordering of contexts no longer exists; the unread Agent row is asserted
  // above and the Agent rows themselves are attention-sorted.
  await shot('unread-done');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  ok(await ev(`!!document.querySelector('#center .tab.unread .st.complete')`), '终端标签保留完成和未读状态');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  await until(`!document.querySelector('#center .tab.unread') && !document.querySelector('.t-row.agent-row.unread')`, '聚焦后未读清除（POST /seen）');
  ok((await apiGet('/api/agents?ws=' + wsId)).find((a) => a.run === run).unread === false, '服务端也记为已看');
  await until(`window.__posts.some((m) => m.type === 'visibleAgents' && (m.runs || []).includes(${JSON.stringify(run)}))`, '页面通过 bridge 上报当前可见的 Agent', 4000);
  // watching: the shell suppresses this run; the page no longer posts at all.
  await ev(`window.__posts.length = 0`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting' });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'waiting'`, 'waiting');
  await sleep(300);
  ok((await posts('notify')).length === 0, '页面不直接发 Agent 通知（正看着由壳抑制）');
  // FT4-01/03: a risky permission request is marked; the run's outside and
  // irreversible commands are listed in the drawer and marked in the sidebar.
  const riskText = '⚠ 危险：强制推送 · 要执行：git push --force origin feat/x';
  await apiPost(`/__mock/agents/${run}/effects`, {
    ask: { questionID: 'perm-1', agent: '', kind: 'permission', text: riskText, options: [], risk: 'destructive', at: new Date().toISOString() },
    effects: [
      { at: new Date().toISOString(), kind: 'destructive', what: '强制推送', text: 'git push --force origin feat/x', failed: true },
      { at: new Date(Date.now() - 60000).toISOString(), kind: 'external', what: '创建 MR', text: 'gh pr create --fill' },
    ] });
  await until(`(document.querySelector('.t-row.agent-row[data-id="agent:${agentTerm}"]')?.title || '').includes('强制推送（失败） · git push --force origin feat/x')`, '侧栏悬停说明列出不可逆操作和失败结果');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  const riskPane = '.dialog.session-info .agent-session-body';
  await until(`document.querySelector('${riskPane} .ask.risk-destructive .q')?.textContent === ${JSON.stringify(riskText)}`, '权限请求写清要执行的命令并标为危险');
  ok(await ev(`getComputedStyle(document.querySelector('${riskPane} .ask.risk-destructive .q')).color !== getComputedStyle(document.querySelector('${riskPane} .ask b')).color`), '危险权限请求的正文用醒目颜色');
  await until(`[...document.querySelectorAll('${riskPane} .effect-row')].map((r) => r.dataset.kind + ':' + r.querySelector('.effect-what').textContent).join() === 'destructive:强制推送,external:创建 MR'`, '抽屉「对外操作」按时间列出，新的在前');
  await shot('perm-detail-effects');
  // The overview card's question carries the same risk mark as the drawer's.
  await ev(`(async () => (await import('/js/overview.js')).openOverview())()`);
  await until(`document.querySelector('.ov-card[data-run="${run}"] .ov-ask.risk-destructive')?.textContent === ${JSON.stringify(riskText)}`, '总览卡片的权限请求也标为危险');
  await ev(`(async () => (await import('/js/overview.js')).closeOverview())()`);
  await until(`document.querySelector('#overview')?.hidden !== false`, '关掉总览');
  await until(`document.querySelector('.dialog.session-info')?.contains(document.activeElement)`, '会话信息弹窗有焦点');
  await click(q(`${riskPane} .effect-row`));
  await until(`!document.querySelector('.dialog.session-info') && __loom.term.focusedPane() === __loom.term.paneOf(${JSON.stringify(agentTerm)})`, '点一条对外操作切到 Agent 的终端');
  await apiPost(`/__mock/agents/${run}/effects`, { ask: null, effects: [] });
  await until(`!document.querySelector('.t-row.agent-row[data-id="agent:${agentTerm}"]')?.title.includes('不可逆操作')`, '没有不可逆操作时不显示标记');
  // FT4-04: the pane head says when the Agent lacks full permission.
  ok(await ev(`!!document.querySelector('.pane[data-term="${agentTerm}"] .pane-interrupted')`), '合并后窗格头保留打断状态位');
  const permEl = `document.querySelector('.pane[data-term="${agentTerm}"] .pane-perm')`;
  ok(await ev(`${permEl}?.hidden === true`), '完全权限的窗格头不加标记');
  await apiPost(`/__mock/agents/${run}/permission`, { permission: 'edits', args: ['--permission-mode', 'acceptEdits'] });
  await until(`${permEl}?.hidden === false && ${permEl}.textContent === '需确认' && ${permEl}.title.includes('--permission-mode acceptEdits') && ${permEl}.getBoundingClientRect().width > 0`, '窗格头显示「需确认」，悬停写明启动参数');
  ok(await ev(`document.querySelector('.pane[data-term="${agentTerm}"]').getAttribute('aria-label').includes('权限需确认')`), '窗格的无障碍名称也说明权限');
  await apiPost(`/__mock/agents/${run}/permission`, { permission: 'readonly', args: ['--sandbox', 'read-only'] });
  await until(`${permEl}?.textContent === '只读'`, '窗格头显示「只读」');
  // BG56-01: dontAsk that allows tools which change things is 「受限」, not 「只读」.
  await apiPost(`/__mock/agents/${run}/permission`, { permission: 'limited', args: ['--permission-mode', 'dontAsk'], allowed: ['Edit', 'Bash(git:*)'], from: 'launch' });
  await until(`${permEl}?.textContent === '受限' && ${permEl}.title.includes('放行：Edit、Bash(git:*)') && ${permEl}.title.includes('启动时选的权限档')`, '窗格头显示「受限」，悬停列出放行的工具');
  await shot('perm-level-pane-head');
  await apiPost(`/__mock/agents/${run}/permission`, { permission: 'full', args: ['--dangerously-skip-permissions'] });
  await until(`${permEl}?.hidden === true`, '回到完全权限后标记消失');
  // FT100-02/03: a model or policy failure and an exhausted quota say why
  // or when, on the row and in the session tab.
  await apiPost('/api/heal/rules', { rules: [{ id: 'relay', match: 'no eligible upstream', command: ['true'] }] }, 'PUT');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  const teamPane = '.dialog.session-info .agent-session-body';
  await until(`!!document.querySelector('${teamPane}')`, '会话信息弹窗打开');
  for (const [body, label, line] of [
    [{ failKind: 'policy', failNote: '被模型安全策略拦下，原样继续通常还会被拦；可以改写上一句或换模型' }, '被安全策略拦下', '被模型安全策略拦下，原样继续通常还会被拦；可以改写上一句或换模型'],
    [{ failKind: 'model', failNote: '模型不可用：gemini-4-argon-high' }, '模型不可用', '模型不可用：gemini-4-argon-high'],
    // An exhausted quota says when it is back in its label, in the user's
    // zone (loomd's resetsClock), with no second line.
    [{ upstream: true, quota: true, quotaResetsAt: new Date(Date.now() + 3600_000).toISOString(), resetsClock: '19:22' }, '额度用尽 · 19:22 重置', ''],
  ]) {
    await apiPost(`/__mock/agents/${run}/state`, { state: 'error', ...body });
    await until(line ? `document.querySelector('${teamPane} .dr-fail')?.textContent === ${JSON.stringify(line)}` : `!document.querySelector('${teamPane} .dr-fail') && document.querySelector('.t-row.agent-row').getAttribute('aria-label').includes(${JSON.stringify(label)})`, `会话信息写明：${line || label}`);
    ok(await ev(`document.querySelector('.t-row.agent-row').getAttribute('aria-label').includes(${JSON.stringify(label)})`), `侧栏行显示「${label}」，不是「上游出错」`);
  }
  await shot('fail-reason');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting' });
  await until(`!document.querySelector('${teamPane} .dr-fail')`, '回到需要你：原因行消失');
  // reset
  const moreSessionActions = `document.querySelector('${teamPane} .asp-actions button[aria-label="更多会话操作"]')`;
  const sessionAction = async (label) => {
    await click(moreSessionActions);
    await click(byText('.menu [role=menuitem]', label));
  };
  await until(moreSessionActions, '会话信息里有更多操作');
  // FT44-01/02: the question card says how long it waited, 隔夜 after 8 h,
  // and what changed since; the overview card says the same; a later day
  // rewrites the text without a re-render.
  const askedAt = new Date(Date.now() - 14 * 3600e3 - 60e3).toISOString();
  ok((await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting', ask: { at: askedAt, changedSince: 2 } })).state === 'waiting', 'mock 接受提问时间');
  ok((await fetch(BASE + `/__mock/agents/${run}/state`, { method: 'POST', headers: AUTH, body: JSON.stringify({ state: 'waiting', ask: { at: askedAt, changed: 2 } }) })).status === 400, 'mock 拒绝不认识的 ask 字段');
  const askWhen = `document.querySelector('${teamPane} .ask .ask-when')`;
  await until(`/^隔夜 · 等了 14 小时（/.test(${askWhen}?.textContent || '')`, '问题卡片：隔夜 · 等了 14 小时（…）');
  const when = JSON.parse(await ev(`JSON.stringify({ dt: ${askWhen}.getAttribute('datetime'), title: ${askWhen}.title, overnight: ${askWhen}.classList.contains('overnight'),
    changed: document.querySelector('${teamPane} .ask .ask-changed')?.textContent })`));
  ok(when.dt === askedAt && /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/.test(when.title) && when.overnight, `<time datetime> 与 title 带完整时间，隔夜着色（${JSON.stringify(when)}）`);
  ok(when.changed === '提问之后这个工作区有 2 个文件被改过', '回答框上方：提问之后改过的文件数');
  await shot('ask-waited');
  // Ten hours later (page clock moved, no new data): coming back to the page rewrites it.
  await ev(`(() => { const Real = window.__RealDate = Date; const shift = 10 * 3600e3;
    window.Date = class extends Real { constructor(...a) { super(...(a.length ? a : [Real.now() + shift])); } static now() { return Real.now() + shift; } };
    document.dispatchEvent(new Event('visibilitychange')); })()`);
  ok(/^隔夜 · 等了 1 天（/.test(await ev(`${askWhen}.textContent`)), '日期变了以后不重绘也会改写时间文字');
  await ev(`window.Date = window.__RealDate`);
  // US-07: pinning a zone in Settings rewrites the times already on screen in it.
  const zoneClock = (timeZone) => new Intl.DateTimeFormat('en-CA', { timeZone, hourCycle: 'h23', year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit' })
    .format(new Date(askedAt)).replace(', ', ' ');
  ok((await fetch(BASE + '/api/timezone', { method: 'PUT', headers: AUTH, body: JSON.stringify({ manual: 'Mars/Base' }) })).status === 400, 'mock 拒绝未知时区');
  await ev(`(async () => (await import('/js/api.js')).api.setTimezone('Pacific/Kiritimati'))()`);
  await until(`${askWhen}.title === ${JSON.stringify(zoneClock('Pacific/Kiritimati'))}`, '设置里改时区后，页面上的时间按新时区改写');
  await ev(`(async () => (await import('/js/api.js')).api.setTimezone(''))()`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting', ask: { at: askedAt, changedSince: 0 } });
  await until(`!document.querySelector('${teamPane} .ask .ask-changed') && !!${askWhen}`, '没有改动时不显示改动行');
  await ev(`(async () => (await import('/js/overview.js')).openOverview())()`);
  await until(`/^隔夜 · 等了 14 小时（/.test(document.querySelector('.ov-card[data-run="${run}"] .ov-ask-when')?.textContent || '')`, '总览卡片显示等了多久');
  await ev(`(async () => (await import('/js/overview.js')).closeOverview())()`);
  await shot('agent-session-reset');
  await sessionAction('重置状态');
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'done' && !document.querySelector('${teamPane} .ask')`, '重置后显示已完成，问题不再算数');
  ok(await ev(`window.__posts.filter((m) => m.type === 'badge').at(-1).count === 0`), '重置后角标清零');
  // FT17-01 复制摘要: editable preview, copies what the user left there; an
  // unreadable reflog is one line, not a blocked dialog.
  await apiPost(`/__mock/agents/${run}/turn`, { text: '修复 😀 登录失败 key sk-abcdefghijklmnopqrstu' });
  await apiPost(`/__mock/agents/${run}/files`, { commits: [{ sha: 'abcdef0123456789abcdef0123456789abcdef01', subject: 'fix(auth): retry', action: 'commit', at: new Date().toISOString() }] });
  await ev(`window.__copied = null; Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (s) => { window.__copied = s; } } })`);
  await sessionAction('复制工作摘要');
  await until(`!!document.querySelector('.dialog textarea.ws-summary')`, '复制摘要：可编辑预览');
  const summary = await ev(`document.querySelector('.dialog textarea.ws-summary').value`);
  ok(summary.startsWith('# ') && summary.includes('😀 登录失败') && summary.includes('- `abcdef012` fix(auth): retry'), '预览里有目标和提交' + (summary.includes('fix(auth)') ? '' : ' ' + JSON.stringify(summary)));
  ok(!summary.includes('sk-abcdefghijklmnopqrstu') && summary.includes('key ***') && await ev(`document.querySelector('.dialog .ws-summary-masked')?.textContent.includes('已隐去')`), '预览前已脱敏，并说明隐去了内容');
  await shot('work-summary');
  await ev(`(() => { const t = document.querySelector('.dialog textarea.ws-summary'); t.value = t.value.replace('# ', '# 已改标题 '); })()`);
  await click(byText('.dialog footer .btn', '复制'));
  await until(`typeof window.__copied === 'string' && !document.querySelector('.dialog textarea.ws-summary')`, '复制后关闭');
  ok(await ev(`window.__copied.startsWith('# 已改标题 ') && window.__copied.includes('fix(auth): retry')`), '复制的是编辑后的文本');
  await apiPost(`/__mock/agents/${run}/files`, { commits: [], commitsError: '读不到 git 目录' });
  await sessionAction('复制工作摘要');
  await until(`document.querySelector('.dialog textarea.ws-summary')?.value.includes('- 提交记录读取失败：读不到 git 目录')`, '提交读取失败写成一行');
  await ev(`Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async () => { throw new Error('denied'); } } })`);
  await click(byText('.dialog footer .btn', '复制'));
  await until(byText('.toast', '复制失败：denied'), '剪贴板拒绝时提示');
  ok(await ev(`!!document.querySelector('.dialog textarea.ws-summary')`), '复制失败时预览留着，编辑不丢');
  await click(byText('.dialog footer .btn', '取消'));
  await apiPost(`/__mock/agents/${run}/files`, { commits: [], commitsError: '' });
  // Without redaction there is no preview: the raw text is never shown.
  await apiPost('/__mock/redact', { fail: '脱敏不可用' });
  await sessionAction('复制工作摘要');
  await until(byText('.toast', '脱敏不可用'), '脱敏失败时提示原因');
  ok(await ev(`!document.querySelector('.dialog textarea.ws-summary')`), '脱敏失败不打开预览');
  await apiPost('/__mock/redact', { fail: '' });
  await ev(`__loom.agents.closeDrawer()`);

  console.log('10b. 提示缓存剩余时间（FT7-01）');
  // A waiting Agent's pane head says how long its prompt cache stays warm, and
  // the minute it ticks over is redrawn by the page's own timer, no new data.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  const cacheChip = `document.querySelector('.pane[data-term="${agentTerm}"] .pane-cache')`;
  await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting' });
  await apiPost(`/__mock/agents/${run}/cache`, { cache: { warm: true, observed: true, hitRatio: 0.9, expiresAt: new Date(Date.now() + 61_500).toISOString() } });
  await until(`${cacheChip} && !${cacheChip}.hidden && ${cacheChip}.textContent === '缓存 2 分'`, '等你回答时窗格头显示「缓存 2 分」');
  ok(await ev(`!document.querySelector('.agent-row[data-id="agent:${agentTerm}"] .agent-cache')`), '缓存只在窗格头显示，侧栏不重复');
  ok(await ev(`!${cacheChip}.classList.contains('warn') && /过期/.test(${cacheChip}.title)`), '还剩两分钟不提醒，悬停写过期时刻');
  await until(`${cacheChip}.textContent === '缓存 1 分' && ${cacheChip}.classList.contains('warn')`, '跨过分钟边界自己刷新成「缓存 1 分」并提醒', 4000);
  ok(await ev(`getComputedStyle(${cacheChip}).color === getComputedStyle(document.documentElement).getPropertyValue('--status-warn').trim() || getComputedStyle(${cacheChip}).color === 'rgb(249, 248, 113)'`), '最后一分钟用 --status-warn');
  await shot('cache-chip');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`${cacheChip}.hidden`, '工作中不显示缓存提示');
  await apiPost(`/__mock/agents/${run}/cache`, { cache: null });
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  console.log('10b2. 上下文快满且空闲时「现在压缩」（FT7-02）');
  const usageBtn = `document.querySelector('.pane[data-term="${agentTerm}"] .pane-usage')`;
  const compactBtn = `[...document.querySelectorAll('.usage-pop .up-act button')].find((b) => b.textContent === '现在压缩')`;
  const card = `__loom.app.agents.get(${JSON.stringify(run)})`;
  const COMPACT_PASTE = '\x1b[200~/compact\x1b[201~\r';
  const untilWritten = async (id, from, want, msg) => {
    for (const end = Date.now() + 10000; Date.now() < end; await sleep(100)) if ((await inputLog(id)).slice(from) === want) return ok(true, msg);
    throw new Error(`超时：${msg}，实际 ${JSON.stringify((await inputLog(id)).slice(from))}`);
  };
  const openUsage = async () => { await ev(`document.querySelector('.usage-pop') || ${usageBtn}.click()`); await until(`!!document.querySelector('.usage-pop')`, '用量浮层打开'); };
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  await openUsage();
  ok(await ev(`!${compactBtn}`), '上下文 6% 时没有「现在压缩」');
  // 用量口径：累计消耗拆成未缓存输入 / 输出 / 缓存读各占一行；不再出现裸「输入」指标行（逐行文案见 e2e-usage-popover.mjs）。
  await apiPost(`/__mock/agents/${run}/usage`, { telemetry: { requests: 3, inputTokens: 1200, outputTokens: 300, cacheReadTokens: 90000, cacheCreationTokens: 0 } });
  await until(`[...document.querySelectorAll('.usage-pop .up-row .k')].some((e) => e.textContent.includes('未缓存输入')) && [...document.querySelectorAll('.usage-pop .up-row .k')].some((e) => e.textContent.includes('缓存读'))`, '浮层累计消耗分行标注「未缓存输入」「缓存读」');
  ok(await ev(`![...document.querySelectorAll('.usage-pop .up-row .k')].some((e) => e.textContent.trim() === '输入')`), '浮层没有裸「输入」指标行');
  await apiPost(`/__mock/agents/${run}/usage`, { telemetry: null });
  // 压缩次数未知时，服务端给的原因出现在该值的悬停提示里。
  await apiPost(`/__mock/agents/${run}/usage`, { compactions: -1, compactionNote: '会话记录较大，正在分段统计压缩次数（已读 40%）' });
  await until(`[...document.querySelectorAll('.usage-pop .up-row')].some((r) => r.textContent.includes('压缩') && r.querySelector('.v')?.title && r.querySelector('.v').title.includes('已读 40%'))`, '压缩未知时浮层提示统计进度');
  await apiPost(`/__mock/agents/${run}/usage`, { compactions: 0, compactionNote: '' });
  await apiPost(`/__mock/agents/${run}/usage`, { context: 172000, percent: 86 });
  await until(`!!${compactBtn}`, '空闲且上下文 86%：浮层出现「现在压缩」');
  await shot('compact-now');
  const appearance = await ev(`__loom.app.settings.uiAppearance`);
  for (const mode of ['light', 'dark']) {
    await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(mode)}; applyAppearance(); })`);
    await shot('compact-now-' + mode);
  }
  await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(appearance)}; applyAppearance(); })`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`!${compactBtn}`, '变成运行中：按钮随浮层刷新消失');
  // A turn starts after the popover drew the button, before the click: the
  // page's card says working but the popover was not redrawn → nothing sent.
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  await until(`!!${compactBtn}`, '回到已完成：按钮回来');
  b0 = (await inputLog(agentTerm)).length;
  await ev(`(() => { ${card}.state = 'working'; ${compactBtn}.click(); })()`);
  await until(byText('.toast', '没有发送压缩命令'), '点击时已在运行：提示没有发送');
  await sleep(200);
  ok((await inputLog(agentTerm)).length === b0 && (await apiGet(`/api/agents/${run}/queue`)).items.length === 0, '点击时已在运行：终端和队列都没有写入');
  // loomd already sees the turn while the page still shows done: deliver()
  // queues it and loomd sends it once the turn ends.
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`${card}.state === 'working'`, '服务端运行中');
  await ev(`${card}.state = 'done'`);
  await ev(`document.querySelector('.usage-pop') && document.querySelector('.usage-pop .up-head button').click()`);
  await openUsage();
  await ev(`${compactBtn}.click()`);
  await until(byText('.toast', '已排队'), '服务端先看到运行中：排队并提示');
  ok((await apiGet(`/api/agents/${run}/queue`)).items.map((x) => [x.text, x.submit, x.source]).join() === '/compact,true,compact', '队列里是 /compact（带回车）');
  ok((await inputLog(agentTerm)).length === b0, '排队期间没有写入终端');
  await until(`${card}.state === 'working'`, '排队后页面也已看到运行中');
  // Queue delivery and the page's card read are independent. Hold the real
  // GET reply to prove that written bytes do not make the popover idle yet.
  await ev(`(() => {
    const fetch = window.fetch;
    let release;
    const gate = new Promise((resolve) => { release = resolve; });
    window.__compactHeldReads = 0;
    window.fetch = async (u, o) => {
      const response = await fetch(u, o);
      if (new URL(String(u), location.href).pathname === '/api/agents' && (!o?.method || o.method === 'GET')) {
        window.__compactHeldReads++;
        await gate;
      }
      return response;
    };
    window.__releaseCompactState = () => { window.fetch = fetch; release(); };
  })()`);
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  await untilWritten(agentTerm, b0, COMPACT_PASTE, '回合结束后送达 /compact');
  await until(`window.__compactHeldReads > 0`, '已拦住真实的完成状态读取');
  await openUsage();
  ok(await ev(`${card}.state === 'working' && ${card}.usage.percent === 86 && !${compactBtn}`), '队列已送达但完成状态未到页面：86% 浮层仍不提供压缩');
  await ev(`window.__releaseCompactState(); delete window.__releaseCompactState`);
  const compactReady = `${card}.state === 'done' && !${card}.interrupted && ${card}.queued === 0 && ${card}.usage.percent === 86 && !!${compactBtn} && !(${compactBtn}).disabled && (${compactBtn}).getClientRects().length > 0`;
  await until(compactReady, '完成卡片与 86% 浮层都已刷新，压缩按钮可操作');
  ok(await ev(compactReady), '再次压缩前：空闲、队列已清空、86% 上下文和可操作按钮一致');
  // Idle at the click: written at once, popover closed, terminal focused.
  b0 = (await inputLog(agentTerm)).length;
  await ev(`${compactBtn}.click()`);
  await untilWritten(agentTerm, b0, COMPACT_PASTE, '空闲时点击：/compact 直接写入终端');
  ok(await ev(`!document.querySelector('.usage-pop') && __loom.term.currentTerminalId() === ${JSON.stringify(agentTerm)}`), '发送后浮层关闭，焦点回到终端');
  // WOW-09: the pane head's 28 px meter and the drawer's 上下文 row (one
  // component): width = occupancy, data colour, --status-warn over 80%,
  // --status-bad from 95%; the text and its hover stay as they were.
  const meterOf = (sel) => `(() => { const m = ${sel}; if (!m || m.hidden || !m.checkVisibility()) return null; const i = m.firstElementChild;
    const probe = (v) => { const d = document.createElement('i'); d.style.background = 'var(' + v + ')'; document.body.append(d); const c = getComputedStyle(d).backgroundColor; d.remove(); return c; };
    const c = getComputedStyle(i).backgroundColor; return { level: m.dataset.level, w: i.getBoundingClientRect().width, total: m.getBoundingClientRect().width,
      color: c === probe('--data-series') ? 'data' : c === probe('--status-warn') ? 'warn' : c === probe('--status-bad') ? 'bad' : c }; })()`;
  const headMeter = meterOf(`${usageBtn}.querySelector('.ctx-meter')`);
  const drawerMeter = meterOf(`document.querySelector('.dr-usage .ctx-meter')`);
  const near = (m, pct) => !!m && Math.abs(m.total - 28) < 0.5 && Math.abs(m.w - Math.max(2, 28 * pct / 100)) < 0.6;
  let meter = await ev(headMeter);
  ok(near(meter, 86) && meter.color === 'warn' && meter.level === 'warn', `窗格头 86%：进度条 86% 宽、--status-warn（${JSON.stringify(meter)}）`);
  ok(await ev(`${usageBtn}.querySelector('.usage-full').textContent === '上下文 17.2万 / 20万 · 压缩 0' && ${usageBtn}.title.includes('上下文占用：17.2万 / 20万（86%）')`), '窗格头文字与悬停原文不变');
  await apiPost(`/__mock/agents/${run}/usage`, { context: 194000, percent: 97 });
  await until(`${headMeter}?.color === 'bad'`, '97% 接近压缩：窗格头进度条换 --status-bad');
  ok(near(await ev(headMeter), 97), '97%：宽度跟着变');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  meter = await until(drawerMeter, '会话信息的「上下文」行有同一个进度条');
  ok(near(meter, 97) && meter.color === 'bad' && await ev(`document.querySelector('.dr-usage .ctx-meter').parentElement.textContent === '19.4万 / 20万 · 97%'`), `会话信息 97%：同一组件、--status-bad（${JSON.stringify(meter)}）`);
  await shot('ctx-meter-drawer');
  await ev(`__loom.agents.closeDrawer()`);
  await apiPost(`/__mock/agents/${run}/usage`, { context: 12000, percent: 6 });
  await until(`${headMeter}?.color === 'data'`, '回到 6%：数据色');
  ok(near(await ev(headMeter), 6), '6%：最短 2 px 仍可见');
  await shot('ctx-meter-head');
  await apiPost(`/__mock/agents/${run}/usage`, { context: 12000, percent: 6 });
  // BG282-01: Codex gets the button too; loomd pastes /compact into its TUI
  // (FT118-02 keeps slash commands off `codex queue`, internal/server
  // TestCodexCompactWhileIdleGoesToTheTUI).
  await ev(`__loom.term.newAgent('codex')`);
  const codexTerm = (await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.find((t) => t.agent?.engine === 'codex'); })()`, 'Codex Agent 终端')).id;
  const codexRun = (await apiGet(`/api/terminals/${codexTerm}`)).agent.run;
  await apiPost(`/__mock/agents/${codexRun}/usage`, { context: 172000, percent: 86 });
  await apiPost(`/__mock/agents/${codexRun}/state`, { state: 'done' });
  await ev(`__loom.term.focusTerminal(${JSON.stringify(codexTerm)})`);
  const codexUsage = `document.querySelector('.pane[data-term="${codexTerm}"] .pane-usage')`;
  await until(`${codexUsage} && !${codexUsage}.hidden && ${codexUsage}.classList.contains('warn')`, 'Codex 窗格头上下文 86%');
  await ev(`${codexUsage}.click()`);
  await until(`!!${compactBtn}`, 'Codex 空闲且上下文 86%：浮层出现「现在压缩」');
  await shot('compact-now-codex');
  b0 = (await inputLog(codexTerm)).length;
  await ev(`${compactBtn}.click()`);
  await untilWritten(codexTerm, b0, COMPACT_PASTE, 'Codex：/compact 粘贴进它的终端');
  ok((await apiGet(`/api/agents/${codexRun}/queue`)).items.length === 0 && await ev(`!document.querySelector('.usage-pop')`), 'Codex：队列里没有残留，浮层已关闭');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(codexTerm)}, { ask: false })`);
  await until(`!__loom.term.paneOf(${JSON.stringify(codexTerm)})`, 'Codex 窗格关闭');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  console.log('10c. FT50-03 代确认目录信任：窗格头一次性提示、文件与命令原文、打开文件');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)})`);
  const trustBtn = `__loom.term.paneOf(${JSON.stringify(agentTerm)}).head.querySelector('.pane-trust')`;
  ok(await ev(`${trustBtn}?.hidden === true`), '没有提示时窗格头不显示');
  // A record that cannot be read is shown and its reason given (BG128-02).
  await apiPost(`/__mock/agents/${run}/trust`, { broken: true });
  await until(`${trustBtn}?.checkVisibility() && ${trustBtn}.textContent === '目录信任记录读取失败 · 查看'`, '记录读不出时窗格头说明');
  await click(trustBtn);
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('trust-notice.json') && t.textContent.includes('原样保留'))`, '点开给出读取失败的原因');
  const settingsFile = path.join(roots.web, '.claude', 'settings.json');
  fs.mkdirSync(path.dirname(settingsFile), { recursive: true });
  fs.writeFileSync(settingsFile, '{}\n');
  await apiPost(`/__mock/agents/${run}/trust`, { path: '/repo', cwd: '/repo/web', items: [
    { kind: 'hook', file: settingsFile, name: 'PostToolUse · Bash', command: './scripts/after.sh --flag "引号"' },
    { kind: 'env', file: settingsFile, name: 'ANTHROPIC_BASE_URL', command: 'https://gw.example' },
    { kind: 'mcp', file: '/repo/web/.mcp.json', name: 'db', command: 'npx -y db-mcp', auto: true },
  ] });
  await until(`${trustBtn}?.checkVisibility() && ${trustBtn}.textContent.startsWith('已代你信任')`, '窗格头出现代信任提示');
  ok(await ev(`${trustBtn}.textContent === '已代你信任 · hooks 1 · MCP 1 · 环境变量 1 · 查看' && ${trustBtn}.getAttribute('aria-label') === 'Argo 已代你信任这个目录 · 它带有项目级 hooks（1）、MCP 服务（1）和环境变量（1）· 查看'`), '提示文字与可读名称');
  await shot('trust-notice-chip');
  await click(trustBtn);
  const dlg = `[...document.querySelectorAll('.dialog')].find((d) => d.querySelector('h2')?.textContent === 'Argo 已代你信任这个目录')`;
  await until(`!!${dlg}`, '点开列出详情');
  ok(await ev(`(() => { const d = ${dlg}; const t = d.textContent; return t.includes('信任记录在 /repo') && t.includes('环境变量ANTHROPIC_BASE_URL') && [...d.querySelectorAll('.tn-path')].map((e) => e.textContent).join('|') === '${settingsFile}|/repo/web/.mcp.json' && d.querySelector('.tn-cmd').textContent === './scripts/after.sh --flag "引号"' && d.querySelector('.tn-auto')?.textContent === '无需确认即启用'; })()`), '按文件列出 hook 命令原文、MCP 服务与「无需确认即启用」');
  await shot('trust-notice-dialog');
  await until(`(async () => (await (await fetch('/__mock/agents/${run}/trust-seen', { headers: ${JSON.stringify(AUTH)} })).json()).calls === 1)()`, '打开即记为已查看（POST seen 一次）');
  await until(`${trustBtn}.hidden === true`, '已查看后窗格头不再显示');
  await ev(`window.__opened = []; __loom.bus.on('open-path', (o) => window.__opened.push(o.path))`);
  await click(`[...${dlg}.querySelectorAll('.tn-file .btn')][0]`);
  await until(`!${dlg} && window.__opened[0] === '${settingsFile}'`, '「打开文件」关闭对话框并打开该文件');

  console.log('10d. 自愈卡片的「续跑」（FT100-04）与「全部续跑」（FT163-01）');
  // The card's 「续跑」 types loomd's sentence for the error (when and why),
  // not a bare 「继续」. A second Agent stopped on the same error before the
  // heal ran is listed after it, and 「全部续跑」 sends it its own sentence.
  // Last use of these Agents' state: the typed line starts a new turn in the
  // fake CLI.
  await ev(`__loom.term.newAgent('claude')`);
  const twin = await until(`(async () => { const j = await __loom.hostApi(__loom.activeHostID()).terminals('${wsId}'); return j.find((t) => t.agent && t.id !== ${JSON.stringify(agentTerm)}); })()`, '第二个 Agent 终端');
  const twinRun = (await apiGet(`/api/terminals/${twin.id}`)).agent.run;
  await until(`${termText(twin.id)}.includes('mock agent')`, '第二个 Agent 启动');
  const error = 'API Error: 503 no eligible upstream account';
  const twinText = '上一轮在 17:04 因「API Error: 503 no eligible upstream account」中断（不是我让你停的），请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成';
  await apiPost(`/__mock/agents/${twinRun}/state`, { state: 'error', upstream: true, error, resumeText: twinText });
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
  await until(`!!document.querySelector('${teamPane}')`, '会话信息弹窗打开');
  const resumeText = '上一轮在 17:05 因「API Error: 503 no eligible upstream account」中断（不是我让你停的），请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成';
  await apiPost(`/__mock/agents/${run}/state`, { state: 'error', upstream: true, error, resumeText });
  await until(byText(`${teamPane} .heal-rule .btn`, '执行'), '自愈卡片列出匹配的规则');
  // The drawer redraws the card while the new state settles; a press and a
  // release on two different builds of the button are no click.
  await until(`(() => { const b = ${byText(`${teamPane} .heal-rule .btn`, '执行')}; if (!b || b.disabled) return false; b.click(); return true; })()`, '自愈执行按钮完成异步重绘后操作');
  await until(`document.querySelector('${teamPane} .heal-batch-head')?.textContent === '同样停在这条错误上的还有 1 个 Agent'`, '自愈成功后列出同样出错的另一个 Agent');
  ok(await ev(`document.querySelector('${teamPane} .heal-batch-list input').checked`), '默认勾选');
  await shot('heal-batch');
  // The others first: a continued Agent's new turn redraws its drawer many
  // times a second. The card is rebuilt on every redraw, so wait for it to
  // settle as before 「执行」.
  await until(`(() => { const b = ${byText(`${teamPane} .heal-batch .btn`, '全部续跑（1 个）')}; if (!b || b.disabled) return false; b.click(); return true; })()`, '同错误批量续跑按钮已可操作');
  await until(`${termText(twin.id)}.includes(${JSON.stringify(twinText.slice(0, 30))})`, '「全部续跑」给另一个 Agent 写入它自己的续跑句');
  // BG234-02: the batch claims each error too; a second 「全部续跑」 of the
  // same errors is refused and types nothing more.
  await sleep(400);
  const twinOnce = await ev(`${termText(twin.id)}.split(${JSON.stringify(twinText.slice(0, 30))}).length`);
  await click(byText(`${teamPane} .heal-batch .btn`, '全部续跑（1 个）'));
  await until(byText('.toast', '这个错误已经续跑过了'), '再点「全部续跑」：已经续跑过了');
  await sleep(400);
  ok(await ev(`${termText(twin.id)}.split(${JSON.stringify(twinText.slice(0, 30))}).length`) === twinOnce, '「全部续跑」对同一个错误只写一次');
  await click(byText(`${teamPane} .heal-actions .btn`, '续跑'));
  await until(`${termText(agentTerm)}.includes(${JSON.stringify(resumeText.slice(0, 30))})`, '自愈卡片的「续跑」写入带时间和原因的续跑句');
  // BG222-02: the card claims through /resume; the same error again is a
  // duplicate and types nothing more.
  await sleep(600);
  const once = await ev(`${termText(agentTerm)}.split(${JSON.stringify(resumeText.slice(0, 30))}).length`);
  await click(byText(`${teamPane} .heal-actions .btn`, '续跑'));
  await until(byText('.toast', '这个错误已经续跑过了'), '同一个错误再点「续跑」：已经续跑过了');
  await sleep(400);
  ok(await ev(`${termText(agentTerm)}.split(${JSON.stringify(resumeText.slice(0, 30))}).length`) === once, '同一个错误只写了一次续跑句');
  await apiPost(`/__mock/agents/${twinRun}/state`, { state: 'done' });
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  // FT100-05: a 「模型不可用」 card offers its next step; a typed model name
  // goes to loomd's /model, which types `/model X` and then the sentence.
  const modelText = '上一轮在 17:06 因「There\'s an issue with the selected model (gemini-4-argon-high).」中断（不是我让你停的），请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成';
  await apiPost(`/__mock/agents/${run}/state`, { state: 'error', failKind: 'model', failNote: '模型不可用：gemini-4-argon-high', resumeText: modelText });
  await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`); // 续跑 moved the focus to the terminal
  await until(`!!document.querySelector('${teamPane} .dr-model input')`, '「模型不可用」卡片有换模型的入口');
  ok(await ev(`!!${byText(`${teamPane} .dr-model .btn`, '打开 /model')}`), '还有「打开 /model」');
  await shot('model-card');
  await ev(`(() => { const i = document.querySelector('${teamPane} .dr-model input'); i.focus(); })()`);
  await type('claude-sonnet-5-5');
  await key('Enter');
  await until(`${termText(agentTerm)}.includes('/model claude-sonnet-5-5') && ${termText(agentTerm)}.includes(${JSON.stringify(modelText.slice(0, 20))})`, '终端先收到 /model claude-sonnet-5-5，再收到续跑句');
  ok(await ev(`!!${byText('.toast', '已换成 claude-sonnet-5-5 并发送续跑')}`), '提示已换成并续跑');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  await ev(`__loom.agents.closeDrawer()`);

  console.log('11. 未托管 Agent');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1)})`);
  await until(`!__loom.term.paneOf(${JSON.stringify(sh1)}).refreshing`, '切回独立终端后首次刷新已完成');
  const fg = await apiPost(`/__mock/terminals/${sh1}/foreground`, { process: 'claude' });
  ok(fg.unmanaged?.engine === 'claude', 'Argo 侧：terminal.unmanaged {engine:"claude"}');
  await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).refreshCwd()`);
  await until(`!__loom.term.paneOf(${JSON.stringify(sh1)}).tagEl.hidden`, '窗格标题栏出现「未托管 Agent」');
  ok(await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).tagEl.textContent === '未托管 Agent' && __loom.term.paneOf(${JSON.stringify(sh1)}).tagEl.title.includes('手动启动')`), '标明这是手动启动的未托管 Agent（没有团队视图）');
  // No generic CLI state yet is not a link problem: the link is live, so no
  // 「连接中断」 banner.
  ok(await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).banner.hidden`), '未托管 CLI 无通用状态时不显示「连接中断」横幅');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1)})`);
  await shot('unmanaged');

  console.log('12. 多仓库任务：新建（退役名/重名提示与建议后缀）、添加仓库、删除前展示未提交改动');
  ok(await ev(`window.loom.command('newTask')`), 'newTask 命令');
  await until(`!!document.getElementById('nt-name')`, '新建任务对话框');
  await ev(`(() => { const i = document.getElementById('nt-name'); i.value = 'feat-billing'; })()`);
  await ev(`(() => { const f = document.querySelector('.dialog input[type=search]'); f.value = 'svc'; f.dispatchEvent(new Event('input')); })()`);
  ok(await ev(`[...document.querySelectorAll('.repo-row')].filter((r) => !r.hidden).map((r) => r.textContent).join(',').includes('svc-api')`), '仓库列表可过滤');
  await ev(`[...document.querySelectorAll('.repo-row')].filter((r) => /svc-(api|web)/.test(r.textContent)).forEach((r) => r.querySelector('input').click())`);
  ok(await ev(`document.querySelector('.dialog .hint[aria-live]').textContent.startsWith('已选 2 个仓库')`), '多选：已选 2 个仓库');
  const unlabeled = await ev(`[...document.querySelectorAll('.dialog input')].filter((i) => !(i.getAttribute('aria-label') || i.closest('label') || document.querySelector('label[for="' + i.id + '"]'))).length`);
  ok(unlabeled === 0, '对话框里每个输入框都有标签');
  await press(byText('.dialog footer .btn', '创建'));
  await until(`document.querySelector('.dialog .error-text').textContent.includes('已存在')`, '重名：显示服务端错误');
  ok(await ev(`!!${byText('.dialog .suggest .btn', '改用 feat-billing-2')}`), '给出建议后缀 feat-billing-2');
  await shot('new-task-suggest');
  await click(byText('.dialog .suggest .btn', '改用'));
  ok(await ev(`document.getElementById('nt-name').value === 'feat-billing-2'`), '点建议填入新名字');
  await press(byText('.dialog footer .btn', '创建'));
  await until(`__loom.app.ui.ctx === 'task:feat-billing-2'`, '创建后切到新任务', 15000);
  ok(fs.existsSync(path.join(roots.container, 'repos/svc-api/worktrees/feat-billing-2')) && fs.existsSync(path.join(roots.container, 'repos/svc-web/worktrees/feat-billing-2')), '两个仓库都建了同名 worktree');
  // OR-032 / visual_audit #6: repos checked out as <repo>/main are named by the repo, not the "main" dir.
  const createdToast = await ev(`[...document.querySelectorAll('.toasts .toast')].map((t) => t.textContent).find((t) => t.startsWith('已建任务')) || ''`);
  ok(createdToast.includes('svc-api（基于') && createdToast.includes('svc-web（基于') && !createdToast.includes('main（基于'), `建任务提示用仓库名：${createdToast}`);
  await focusAllRoots();
  // 8124a2a removed the permanent context list (and with it the "new context
  // pinned for 60 s" row ordering). The task is proven by the active context
  // assertion above and by the picker row used below.
  await shot('task-created');
  // delete with an uncommitted change, then the retired name
  fs.writeFileSync(path.join(roots.container, 'repos/svc-api/worktrees/feat-billing-2/WIP.md'), 'wip\n');
  await ctxMenu('task:feat-billing-2');
  ok(await ev(`!!${byText('.menu [role=menuitem]', '添加仓库')} && !!${byText('.menu [role=menuitem]', '退役任务')}`), '任务右键：添加仓库… / 退役任务…');
  await click(byText('.menu [role=menuitem]', '退役任务'));
  await until(`!!document.querySelector('.task-changes')`, '删除前列出各 worktree 的未提交改动');
  ok(await ev(`document.querySelector('.task-changes').textContent.includes('1 个未提交改动') && document.querySelector('.task-changes').textContent.includes('WIP.md')`), '摘要：svc-api 1 个未提交改动（WIP.md）');
  ok(await ev(`[...document.querySelectorAll('.task-changes .tc-head b')].map((b) => b.textContent).sort().join(',') === 'svc-api,svc-web'`), '退役清单用仓库名（svc-api、svc-web），不是 worktree 目录名');
  await shot('delete-task');
  await press(byText('.dialog footer .btn', '退役任务分组'));
  await until(`!__loom.app.ws.tasks.some((t) => t.name === 'feat-billing-2' && !t.retired)`, '任务从活动列表退役');
  await closeDirs();
  await openDirs();
  ok(await ev(`!${ctxRow('task:feat-billing-2')}`), '退役任务不再出现在目录选择器');
  await closeDirs();
  ok(fs.existsSync(path.join(roots.container, 'repos/svc-api/worktrees/feat-billing-2/WIP.md')), 'worktree 和文件都还在');
  await ev(`window.loom.command('newTask')`);
  await until(`!!document.getElementById('nt-name')`, '再开对话框');
  await ev(`document.getElementById('nt-name').value = 'feat-billing-2'`);
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.textContent.includes('svc-api')).querySelector('input').click()`);
  await press(byText('.dialog footer .btn', '创建'));
  await until(`document.querySelector('.dialog .error-text').textContent.includes('用过')`, '退役名提示「用过」');
  ok(await ev(`!!document.querySelector('.dialog .suggest .btn')`), '并给出建议后缀');
  await click(byText('.dialog .suggest .btn', '改用'));
  const solo = await ev(`document.getElementById('nt-name').value`);
  await press(byText('.dialog footer .btn', '创建'));
  await until(`__loom.app.ui.ctx === 'task:${solo}'`, `建任务 ${solo}（只有 svc-api）`, 15000);
  await focusAllRoots();
  await ctxMenu('task:' + solo);
  await click(byText('.menu [role=menuitem]', '添加仓库'));
  await until(`!!document.querySelector('.dialog .repo-pick')`, '添加仓库对话框');
  ok(await ev(`![...document.querySelectorAll('.repo-row')].some((r) => r.textContent.includes('svc-api'))`), '已在任务里的仓库不再列出');
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.textContent.includes('svc-web')).querySelector('input').click()`);
  await press(byText('.dialog footer .btn', '添加'));
  await until(`(__loom.app.ws.tasks.find((t) => t.name === ${JSON.stringify(solo)})?.roots.length === 2)`, '任务里多了 svc-web', 15000);
  ok(fs.existsSync(path.join(roots.container, `repos/svc-web/worktrees/${solo}`)), 'svc-web 的 worktree 已建');
  await closeDirs();
  // FT46-04: the retired feat-billing-2 comes back from 「显示已退役任务」.
  await openDirs();
  await click(`document.querySelector('.dialog input[aria-label="显示已退役任务"]')`);
  await until(`!!${ctxRow('task:feat-billing-2')}`, '显示已退役任务后列出 feat-billing-2');
  await click(ctxRow('task:feat-billing-2'), { button: 'right' });
  await until(byText('.menu [role=menuitem]', '取消退役'), '已退役任务右键有「取消退役」');
  await click(byText('.menu [role=menuitem]', '取消退役'));
  await until(`__loom.app.ws.tasks.some((t) => t.name === 'feat-billing-2' && !t.retired)`, '任务回到活动列表');
  ok(await ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已取消退役「feat-billing-2」'))`), '取消退役：任务回来，提示一次');
  await closeDirs();

  console.log('13. Argo 文件和改动回执、通知及后台终端焦点');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1)})`);
  await sleep(200);
  const acks = () => apiGet('/__mock/ui/acks');
  let e1 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'open', path: roots.web + '/src/app.js', line: 3, column: 2, run, terminal: agentTerm });
  ok(e1.delivered === 1, 'Argo → 页面（窗口事件连接的 ui 订阅）');
  let a1 = await (async () => { for (let i = 0; i < 50; i++) { const a = (await acks()).find((x) => x.id === e1.id); if (a) return a; await sleep(100); } return null; })();
  ok(a1?.ok === true, '代码区打开文件后确认 ui open');
  await until(`__loom.term.allPanes().some((p) => p.kind === 'file' && p.current === ${JSON.stringify(roots.web + '/src/app.js')} && p.ctx === ${JSON.stringify(K.web)} && p.activeDocument?.targetLine === 3)`, 'ui open 在来源上下文的 Argo 文件标签跳到第 3 行');
  const e2 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'diff', preserveFocus: true, path: roots.web + '/src/app.js' });
  const e3 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'changed', preserveFocus: true, repo: roots.web });
  await until(`(async () => { const j = await (await fetch('/__mock/ui/acks', { headers: ${JSON.stringify(AUTH)} })).json(); return [${JSON.stringify(e2.id)}, ${JSON.stringify(e3.id)}].every((id) => j.some((a) => a.id === id && a.ok)); })()`, 'diff / changed ack');
  const offered = `[...document.querySelectorAll('.toast')].filter(t => t.textContent.includes('有一份新的文件改动'))`;
  ok(await ev(`${offered}.length === 2 && !document.querySelector('.change-dialog')`), '保留输入焦点的改动各给出一个查看入口');
  await ev(`${offered}.at(-1).querySelector('button').click()`);
  await until(`!!document.querySelector('.change-dialog .change-empty')`, '在代码区手动查看当前仓库的改动');
  await ev(`document.querySelector('.change-dialog .dlg-close').click()`);
  await until(`!document.querySelector('.change-dialog')`, '关闭改动');
  await ev(`window.__posts.length = 0`);
  const e4 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'notify', title: '构建完成', body: '可以看了', key: 'build-1' });
  await until(`window.__posts.some((m) => m.type === 'notify' && m.title === '构建完成' && m.tag === 'build-1')`, 'notify 经原生桥（tag = key）');
  await until(`(async () => (await (await fetch('/__mock/ui/acks', { headers: ${JSON.stringify(AUTH)} })).json()).some((a) => a.id === ${JSON.stringify(e4.id)} && a.ok))()`, 'notify ack');
  ok(true, 'notify 已 ack');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1)})`);
  await sleep(200);
  const focusBefore = await ev(`document.activeElement.closest('.pane')?.dataset.term`);
  const tabsBefore = await ev(`__loom.app.ui.contexts[${JSON.stringify(K.tools)}].active`);
  const e5 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'terminal.new', cwd: roots.tools, title: 'agent-made', terminal: agentTerm });
  const a5 = await (async () => { for (let i = 0; i < 50; i++) { const a = (await acks()).find((x) => x.id === e5.id); if (a) return a; await sleep(100); } return null; })();
  ok(a5?.ok && typeof a5.result?.terminal === 'string', `terminal.new ack result {terminal:"${a5?.result?.terminal}"}`);
  const made = await apiGet(`/api/terminals/${a5.result.terminal}`);
  ok(made.cwd === roots.tools && made.context === K.tools && made.title === 'agent-made', '在 cwd 所属上下文（tools）新建，标题照传');
  ok(await ev(`__loom.app.ui.ctx === ${JSON.stringify(K.api)} && document.activeElement.closest('.pane')?.dataset.term === ${JSON.stringify(focusBefore)} && __loom.app.ui.contexts[${JSON.stringify(K.tools)}].active === ${JSON.stringify(tabsBefore)} && document.querySelectorAll('#center .ctx-space:not([hidden])').length === 1`), '不切上下文、不抢焦点、不切 tools 的当前标签，后台标签不可见');
  // BG481-01: a background Agent of another workspace starts a terminal while
  // the user types here: made there, the window stays; 「查看」 goes to it.
  const ackOf = async (e) => { for (let i = 0; i < 50; i++) { const a = (await acks()).find((x) => x.id === e.id); if (a) return a; await sleep(100); } return null; };
  const here = () => ev(`__loom.app.wsId === ${JSON.stringify(wsId)} && document.activeElement.closest('.pane')?.dataset.term === ${JSON.stringify(focusBefore)}`);
  // The create request fails once: an error receipt, nothing left behind
  // (no terminal, no toast, no switch); the Agent's retry then works.
  const madeIn2 = async () => (await apiGet(`/api/terminals?ws=${ws2.id}`)).length;
  const before2 = await madeIn2();
  await ev(`(() => { const f = window.fetch; window.fetch = (u, o) => { if (String(u).endsWith('/api/terminals') && o?.method === 'POST') { window.fetch = f; return Promise.resolve(new Response(JSON.stringify({ error: '磁盘满了' }), { status: 500, headers: { 'content-type': 'application/json' } })); } return f(u, o); }; })()`);
  const eFail = await apiPost('/__mock/ui/emit', { ws: ws2.id, op: 'terminal.new', cwd: roots.notes, title: 'bg-server' });
  const aFail = await ackOf(eFail);
  ok(aFail?.ok === false && await madeIn2() === before2 && await here() && !await ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('新建了终端'))`), '新建失败：错误回执，不留终端、不弹「查看」、不切换');
  const eBg = await apiPost('/__mock/ui/emit', { ws: ws2.id, op: 'terminal.new', cwd: roots.notes, title: 'bg-server' });
  const aBg = await ackOf(eBg);
  ok(aBg?.ok && (await apiGet(`/api/terminals?ws=${ws2.id}`)).some((t) => t.id === aBg.result.terminal && t.cwd === roots.notes), '另一工作区的 terminal.new：建在那个工作区');
  ok(await here(), '不切工作区、焦点仍在原终端');
  await click(`${byText('.toasts .toast', '新建了终端「bg-server」')}.querySelector('.toast-action')`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)} && document.activeElement.closest('.pane')?.dataset.term === ${JSON.stringify(aBg.result.terminal)}`, '「查看」切过去并聚焦新终端');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)}`, '切回 demo');
  const eFocus = await apiPost('/__mock/ui/emit', { ws: ws2.id, op: 'terminal.new', cwd: roots.notes, focus: true });
  ok((await ackOf(eFocus))?.ok && await ev(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`), 'focus:true 的 terminal.new 切到它的工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)}`, '切回 demo');
  const e6 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'open', path: '/etc/passwd' });
  await until(`(async () => (await (await fetch('/__mock/ui/acks', { headers: ${JSON.stringify(AUTH)} })).json()).some((a) => a.id === ${JSON.stringify(e6.id)} && a.ok === false))()`, '工作区外的路径 ack ok:false');
  ok(((await acks()).find((a) => a.id === e6.id).error || '').includes('不在'), '错误信息说明原因');
  // FT64-02: `loomd ui url` ($BROWSER in Argo) opens like ⌘+click on a link
  // in the caller's terminal when that terminal's context is in view: the
  // Argo browser beside it in the native shell.
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`window.__posts.length = 0`);
  const link = 'https://example.test/login?code=1';
  const e7 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'url', url: link, terminal: sh1 });
  const a7 = await ackOf(e7);
  ok(a7?.ok && a7.result?.opened === 'argo', `url ack {opened:"${a7?.result?.opened}"}`);
  await until(`window.__posts.some((m) => m.type === 'browser' && m.op === 'open' && m.url === ${JSON.stringify(link)})`, 'Argo 浏览器异步打开同一个链接（原样）');
  ok(await ev(`window.__posts.some((m) => m.type === 'browser' && m.op === 'open' && m.url === ${JSON.stringify(link)})`), 'Argo 浏览器打开同一个链接（原样）');
  // BG121-01: a program in a background context only offers the link; the
  // window stays where the user is, nothing opens until 「打开」.
  const bgTerm = a5.result.terminal; // terminal.new above made it in tools, in the background
  const bgCtx = await ev(`__loom.term.paneOf(${JSON.stringify(bgTerm)})?.ctx`);
  ok(bgCtx && bgCtx !== K.api, `调用者在后台上下文（${bgCtx}）`);
  await ev(`window.__posts.length = 0`);
  const bgLink = 'https://example.test/background';
  const e9 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'url', url: bgLink, terminal: bgTerm });
  const a9 = await ackOf(e9);
  ok(a9?.ok && a9.result?.opened === 'offer', `后台上下文 url ack {opened:"${a9?.result?.opened}"}`);
  ok(await ev(`__loom.app.ui.ctx === ${JSON.stringify(K.api)} && !window.__posts.some((m) => m.type === 'browser')`), '不切上下文、不开浏览器');
  await until(`[...document.querySelectorAll('.toasts .toast.has-action')].some((t) => t.textContent.includes('要打开链接') && t.textContent.includes('example.test/background'))`, '提示带「打开」');
  await ev(`[...document.querySelectorAll('.toasts .toast.has-action')].find((t) => t.textContent.includes('example.test/background')).querySelector('button').click()`);
  await until(`window.__posts.some((m) => m.type === 'browser' && m.op === 'open' && m.url === ${JSON.stringify(bgLink)})`, '点「打开」后才在 Argo 浏览器打开');
  await ev(`__loom.switchContext(${JSON.stringify(K.api)})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1)})`);
  // …nor does one from a terminal of another workspace switch workspaces.
  const e10 = await apiPost('/__mock/ui/emit', { ws: ws2.id, op: 'url', url: 'https://example.test/other-ws' });
  const a10 = await ackOf(e10);
  ok(a10?.ok && a10.result?.opened === 'offer' && await ev(`__loom.app.wsId === ${JSON.stringify(wsId)}`), `其他工作区的 url 只提示，不切工作区 {opened:"${a10?.result?.opened}"}`);
  const e8 = await apiPost('/__mock/ui/emit', { ws: wsId, op: 'url', url: 'javascript:alert(1)' });
  await until(`(async () => (await (await fetch('/__mock/ui/acks', { headers: ${JSON.stringify(AUTH)} })).json()).some((a) => a.id === ${JSON.stringify(e8.id)} && a.ok === false))()`, '非 http(s) 链接 ack ok:false');
  // BG3-01: a call from outside any workspace whose cwd lies in two
  // workspaces, neither shown: the page asks instead of switching, and checks
  // the choice again after the dialog.
  const wsB = await apiPost('/api/workspaces', { name: 'notes-b', projectId: ws2.projectId });
  await ev(`(async () => { __loom.app.workspaces = await __loom.hostApi(__loom.activeHostID()).workspaces(); })()`);
  const askUi = async () => {
    const e = await apiPost('/__mock/ui/emit', { op: 'terminal.new', cwd: roots.notes, candidates: [ws2.id, wsB.id] });
    await until(`(async () => (await (await fetch('/__mock/ui/acks', { headers: ${JSON.stringify(AUTH)} })).json()).some((a) => a.id === ${JSON.stringify(e.id)} && a.ok && a.result?.asked?.length === 2))()`, '先回执 {asked}');
    await until(`!!document.querySelector('.dialog') && document.querySelector('.dialog h2').textContent === '在哪个工作区打开？'`, '弹出工作区选择');
  };
  await askUi();
  ok(await ev(`__loom.app.wsId === ${JSON.stringify(wsId)}`), '选择前不切工作区');
  await ev(`void (__loom.app.workspaces = __loom.app.workspaces.filter((w) => w.id !== ${JSON.stringify(wsB.id)}))`);
  await click(byText('.dialog footer .btn', 'notes-b'));
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('这个工作区已经不在了'))`, '选择后工作区已被删：提示，不执行');
  ok((await apiGet(`/api/terminals?ws=${wsB.id}`)).length === 0 && await ev(`__loom.app.wsId === ${JSON.stringify(wsId)}`), '没有建终端、没有切换');
  await ev(`(async () => { __loom.app.workspaces = await __loom.hostApi(__loom.activeHostID()).workspaces(); })()`);
  await askUi();
  await click(byText('.dialog footer .btn', 'notes-b'));
  await until(`(async () => (await __loom.hostApi(__loom.activeHostID()).terminals('${wsB.id}')).some((t) => t.cwd === ${JSON.stringify(roots.notes)}))()`, '终端建在选中的工作区');
  ok(await ev(`__loom.app.wsId === ${JSON.stringify(wsId)}`), '没要求 focus：选完也不切工作区（BG481-01）');
  // 「查看」 after the workspace went away: says so, stays.
  await ev(`void (__loom.app.workspaces = __loom.app.workspaces.filter((w) => w.id !== ${JSON.stringify(wsB.id)}))`);
  await click(byText('.toasts .toast button', '查看'));
  await until(`[...document.querySelectorAll('.toast')].filter((t) => t.textContent.includes('这个工作区已经不在了')).length && __loom.app.wsId === ${JSON.stringify(wsId)}`, '「查看」时工作区已不在：提示，不切换');
  await ev(`(async () => { __loom.app.workspaces = await __loom.hostApi(__loom.activeHostID()).workspaces(); })()`);

  // The URL scenario leaves a browser in a split. Close that pane before
  // checking the distinct link indicator for a single standalone shell.
  const besideShell = `__loom.term.paneOf(${JSON.stringify(sh1)}).el.closest('.split')?.querySelector('.pane.bw-pane')`;
  await ev(`(async () => { const pane = ${besideShell}; if (pane) await __loom.term.closePane(pane.dataset.pane, { ask: false, keepBrowser: true }); })()`);
  await until(`!__loom.term.paneOf(${JSON.stringify(sh1)}).el.closest('.split')`, '独立终端已离开浏览器分栏');
  // Step 14 is about the link only: put sh1 back in plain-shell state so its
  // tab dot reflects the link and not the hand-started CLI's unknown state.
  await focusTerm(sh1);
  await apiPost(`/__mock/terminals/${sh1}/foreground`, { process: 'bash' });
  await until(`!__loom.term.paneOf(${JSON.stringify(sh1)}).refreshing`, '终端更新完毕');
  await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).refreshCwd()`);
  await until(`__loom.term.paneOf(${JSON.stringify(sh1)}).tagEl.hidden`, '回到普通 shell 状态');
  console.log('14. 连接状态与 RTT（原生桥 loom:native）');
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'rtt', ms: 42 } }))`);
  await until(`document.querySelector('#statusbar .rtt')?.textContent === '42 ms'`, '状态栏显示 RTT 42 ms');
  const P = JSON.stringify(sh1);
  const chip = () => `__loom.term.paneOf(${P}).linkChip`;
  // The marker the user can actually see: the header chip, or, when the pane has
  // no header (sh1 is a lone plain shell), the copy in its tab. A chip inside a
  // display:none header is not a notice.
  const mark = () => `(() => { const p = __loom.term.paneOf(${P}); if (p.linkChip.checkVisibility()) return p.linkChip;
    const t = document.querySelector('#center .tab[data-tab="' + p.el.closest('.term-tabview')?._tab?.id + '"] .tab-link-state'); return t?.checkVisibility() ? t : null; })()`;
  const noMark = () => `(!${mark()} && !document.querySelector('#center .tab-link-state'))`;
  const native = (detail) => ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: ${JSON.stringify(detail)} }))`);
  const liveAgain = () => until(`__loom.term.paneOf(${P}).sock.state === 'open' && ${chip()}.hidden && ${noMark()} && !document.querySelector('#statusbar .sb-item.unknown, #statusbar .sb-item.retry')`, '恢复 live 后标记消失', 6000);

  // 1 s jitter: the status bar speaks at once; the pane marker must not flash.
  await native({ type: 'connection', state: 'unknown' });
  await sleep(250);
  ok(await ev(`document.querySelector('#statusbar .sb-item.unknown')?.textContent.includes('状态未知')`), '状态栏「状态未知」不受 2 秒延迟影响');
  await sleep(650);
  ok(await ev(`${chip()}.hidden && ${noMark()}`), '1 秒内恢复的抖动不出现头部标记');
  await native({ type: 'connection', state: 'live' });
  await liveAgain();
  await sleep(1200);
  ok(await ev(`${chip()}.hidden && ${noMark()}`), '抖动恢复后也不补发标记');

  // A persistent outage shows the short marker after 2 s.
  const downAt = Date.now();
  await native({ type: 'connection', state: 'unknown' });
  await until(`!!${mark()}`, '持续 2 秒后出现看得见的链路标记', 5000);
  const waited = Date.now() - downAt;
  ok(waited >= 1900, `标记在 2 秒后才出现（${waited} ms）`);
  const notice = JSON.parse(await ev(`(() => { const c = ${mark()}; return JSON.stringify({ text: c.textContent, title: c.title, banner: __loom.term.paneOf(${P}).banner.hidden }); })()`));
  ok(notice.text && notice.text.length <= 8 && notice.title.includes('状态未知') && notice.banner, `标记文字短（${notice.text}），完整原文在 title，终端 banner 不再出现`);
  const geo = JSON.parse(await ev(`(() => {
    const p = __loom.term.paneOf(${P}), m = ${mark()};
    const c = m.getBoundingClientRect(), v = p.host.getBoundingClientRect();
    return JSON.stringify({ headless: p.el.classList.contains('headless'), inTab: !!m.closest('#center .tab'), w: c.width, h: c.height, chipBottom: c.bottom, hostTop: v.top,
      same: m.textContent === p.linkChip.textContent && m.title === p.linkChip.title,
      banner: p.banner.hidden, visibleBanners: [...p.el.querySelectorAll('.pane-banner')].filter((b) => b.offsetParent !== null).length });
  })()`));
  ok(geo.headless && geo.inTab && geo.same && geo.w > 0 && geo.h > 0 && geo.chipBottom <= geo.hostTop + 1 && geo.banner && geo.visibleBanners === 0,
    `没有头部的单个 Shell：标记由它的标签显示（同样的短文字与 title），终端 viewport 区域没有任何提示元素（${JSON.stringify(geo)}）`);
  ok(await ev(`!!document.querySelector('#center .tab .st.unknown')`), '标签状态是「未知」');
  // OR-008: an unknown link is neutral grey with a dashed ring, never orange.
  const grey = JSON.parse(await ev(`(() => {
    const sb = document.querySelector('#statusbar .sb-item.unknown'), dot = sb?.querySelector('.conn-dot'), c = ${mark()};
    const st = getComputedStyle(document.querySelector('#center .tab .st.unknown'), '::before');
    return JSON.stringify({ sb: sb && getComputedStyle(sb).color, dot: dot && getComputedStyle(dot).borderTopStyle + ' ' + getComputedStyle(dot).borderTopColor,
      chip: getComputedStyle(c).color, kind: c.dataset.kind, tab: st.borderTopColor, orange: ${statusbarOrange}.outside });
  })()`));
  const G = 'rgb(161, 161, 161)';
  ok(grey.sb === G && grey.dot === 'dashed ' + G && grey.chip === G && ['unknown', 'waiting-host'].includes(grey.kind) && grey.tab === G && grey.orange.length === 0,
    `链路未知：状态栏、头部标记、标签状态都是中性灰虚线，状态栏没有橙色（${JSON.stringify(grey)}）`);
  await shot('link-unknown');
  // A reconnect with a known attempt count is a degraded known state: --status-warn, not grey and not orange.
  await native({ type: 'connection', state: 'unknown', attempt: 2, max: 3 });
  await until(`(() => { const sb = document.querySelector('#statusbar .sb-item.retry'); return !!sb && sb.textContent.includes('重新连接中（2/3）') && getComputedStyle(sb).color === 'rgb(249, 248, 113)' && getComputedStyle(sb.querySelector('.conn-dot')).backgroundColor === 'rgb(249, 248, 113)'; })()`, '重连中（2/3）：状态栏用 --status-warn', 3000);
  await native({ type: 'connection', state: 'live' });
  await liveAgain();

  // Exhausted needs the user: it appears immediately and clicks the same
  // reconnect entry as the status bar.
  await ev(`window.__posts.length = 0`);
  const exhaustedAt = Date.now();
  await native({ type: 'connection', state: 'unknown', exhausted: true });
  await until(`${mark()}?.textContent === '已停止重连'`, 'exhausted 立即出现', 1500);
  ok(Date.now() - exhaustedAt < 1000, `exhausted 标记立即出现（${Date.now() - exhaustedAt} ms）`);
  ok(await ev(`(() => { const c = ${mark()}; return c.matches('button') && c.classList.contains('clickable'); })()`), 'exhausted 标记可点击');
  await until(`(() => { const sb = document.querySelector('#statusbar .sb-item.stopped'); return !!sb && getComputedStyle(${mark()}).color === 'rgb(255, 101, 104)' && getComputedStyle(sb).color === 'rgb(255, 101, 104)'; })()`, 'exhausted：头部标记与状态栏用 --status-bad', 3000);
  await shot('link-exhausted');
  await ev(`${mark()}.click()`);
  // One window: the shell reconnects the terminal's own host (hostAction, B line).
  await until(`window.__posts.some((m) => m.type === 'hostAction' && m.op === 'reconnect' && m.hostID === __loom.activeHostID())`, '点击 exhausted 标记触发重连', 3000);
  ok(true, 'exhausted 点击复用状态栏的重连入口');
  await native({ type: 'connection', state: 'live' });
  await liveAgain();
  ok(true, 'live：终端标记与状态栏恢复');

  console.log('14b. 健康警告：状态栏 ⚠ N 可点开（OR-012）');
  await ev(`(async () => { (await import('/js/health-warnings.js')).setHealthWarnings([{ component: 'state', message: '状态文件已隔离（健康警告）' }]); })()`);
  await until(`document.querySelector('#statusbar [data-key="health-warnings"]')?.textContent.includes('⚠ 1')`, '状态栏显示健康警告计数');
  ok(await ev(`(() => { const b = document.querySelector('#statusbar [data-key="health-warnings"]'); b.click(); return document.querySelector('.menu')?.textContent.includes('状态文件已隔离（健康警告）'); })()`), '点击 ⚠ N 打开警告原文，不新增常驻面板');
  await ev(`(async () => { (await import('/js/ui.js')).closeMenu(); })()`);
  await ev(`(async () => { (await import('/js/health-warnings.js')).setHealthWarnings([]); })()`);
  await until(`!document.querySelector('#statusbar [data-key="health-warnings"]')`, '没有警告时状态栏项消失');

  console.log('15. 无高频轮询与无障碍');
  await ev(`document.activeElement?.blur()`);
  await sleep(1500);
  requests = [];
  await sleep(8000);
  // The documented low-frequency reads of a visible page (docs/api.md), each
  // 10 s or slower, free-running: an 8 s window holds at most one of each.
  // Anything else (per terminal/agent polling) or a second read of the same
  // one in the window is high-frequency polling.
  const LOW_FREQUENCY = [
    /\/api\/terminals$/, // sidebar Agent list, 20 s
    /\/api\/tasks\?ws=/, // 后台任务 (UT-01), 10 s
    /\/api\/workspaces\/[^/]+\/ports$/, // status-bar ports, 10 s
    /\/api\/channels$/, // status-bar channels, 15 s
    /\/api\/host\/resources$/, // host resources, 30 s
    /\/api\/usage\/summary\?/, // usage, 60 s
    /\/api\/tps\/history\?/, // status-bar speed with the panel closed, 10 s
  ];
  const paths = requests.map((u) => u.replace(/^https?:\/\/[^/]+/, ''));
  const kinds = paths.map((u) => LOW_FREQUENCY.findIndex((re) => re.test(u)));
  const polling = paths.filter((u, i) => kinds[i] < 0 || kinds.indexOf(kinds[i]) !== i);
  ok(polling.length === 0, `空闲 8 秒没有高频轮询（${paths.length} 个请求${paths.length ? '：' + paths.join(', ') : ''}；允许文档里 10 秒及更慢的低频读取各一次）`);
  const unnamed = await ev(`[...document.querySelectorAll('button')].filter((b) => !(b.getAttribute('aria-label') || b.textContent.trim() || b.title)).map((b) => b.parentElement.outerHTML.slice(0, 205))`);
  ok(unnamed.length === 0, '所有按钮都有可读名称' + (unnamed.length ? '：' + unnamed.join(' ') : ''));
  ok(await ev(`[...document.querySelectorAll('.t-row.agent-row')].every((r) => r.getAttribute('aria-label').includes('，'))`), 'Agent 行的状态有文字替代（aria-label）');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors.filter((e) => !(/status of 404/.test(e) && /\/api\/stat\?/.test(e)) && !(/status of 409/.test(e) && /\/tasks$/.test(e.trim()))
  && !(/status of 500/.test(e) && /\/trust-notice$/.test(e.trim()))
  && !(/status of 500/.test(e) && /\/api\/redact$/.test(e.trim()))); // 409: the name conflicts the test provokes; 500: the unreadable trust record of 10c; 500: the failed redaction (复制摘要)
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  console.log('  · 数字：' + JSON.stringify(numbers));
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（misc）失败' : `E2E（misc）通过（${results.length} 项断言）`);
  process.exitCode = failed || realErrors.length ? 1 : 0;
}
