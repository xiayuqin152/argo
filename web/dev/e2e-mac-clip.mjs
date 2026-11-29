#!/usr/bin/env node
// Mac clipboard in terminal panes, page side, against dev/mock.mjs in headless
// Chromium with a stand-in Mac shell (window.webkit handler + window.loom.shell
// caps clipboard.write / clipboard.image):
//
//   MAC-01 OSC 52: a focused, visible terminal's write posts `clipboardWrite`;
//     a query gets no answer on the PTY; > 1 MiB is dropped with one note at
//     the top of the pane; a background tab, an unfocused split pane, an
//     inactive window and the replay after a reload never write.
//   MAC-02 ⌃V: a plain shell gets 0x16 without asking the shell; an Agent
//     terminal asks first — no image → 0x16 (keys typed meanwhile stay
//     and a Shift+Enter newline behind it), image → /api/paste-image and its path typed (like ⌘V), too
//     large → toast, no answer → 0x16 after the bound.
//
//   node web/dev/e2e-mac-clip.mjs [--keep]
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-mac-clip-home-'));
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
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
// The stand-in shell answers clipboardImage with window.__clipAnswer after
// 80 ms (null: never), so input typed during the round trip is observable.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) {
  window.__posts = [];
  window.__clipAnswer = { none: true };
  window.loom = { shell: { build: 1, caps: ['agent.notify', 'clipboard.write', 'clipboard.image', 'screen.capture'] } };
  // screenCapture is answered by the test (the user framing a region takes
  // as long as it takes): __answerShot(fields) answers the latest request.
  window.__answerShot = (fields) => {
    const m = window.__posts.filter((x) => x.type === 'screenCapture').at(-1);
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'screenCapture', id: m.id, ...fields } }));
  };
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push(JSON.parse(JSON.stringify(m)));
    if (m.type !== 'clipboardImage' || window.__clipAnswer === null) return;
    const detail = { type: 'clipboardImage', id: m.id, ...window.__clipAnswer };
    setTimeout(() => window.dispatchEvent(new CustomEvent('loom:native', { detail })), 80);
  } } } };
}` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 10000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function ctrlV() {
  const k = { key: 'v', code: 'KeyV', windowsVirtualKeyCode: 86, nativeVirtualKeyCode: 86, modifiers: 2 };
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', ...k });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', ...k });
}
async function click(selector) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await sleep(120);
}
async function shiftEnter() {
  const k = { key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, modifiers: 8 };
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', text: '\r', ...k });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', ...k });
}
const type = (s) => page.send('Input.insertText', { text: s });
const termText = (id) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) { const l = b.getLine(i); s += (l.isWrapped ? '' : '\\n') + l.translateToString(true); } return s; })()`;
const inputLog = async (id) => (await apiGet(`/__mock/terminals/${id}/input-log`)).data;
// The paths behind a composer's image chips (FT22-01), in chip order.
const chipsOf = (id) => `[...document.querySelectorAll('.pane[data-term="${id}"] .dq-image .ac-name')].map((e) => e.title)`;
const out = (id, data) => apiPost(`/__mock/terminals/${id}/output`, { data });
const posts = (t) => ev(`window.__posts.filter((m) => m.type === ${JSON.stringify(t)})`);
const clearPosts = () => ev('void (window.__posts.length = 0)');
const osc52 = (text) => `\x1b]52;c;${Buffer.from(text, 'utf8').toString('base64')}\x07`;
// A marker printed after the sequence: once it is on screen, xterm has parsed
// the OSC before it.
let seq = 0;
async function emit(id, data) {
  const mark = `MARK-${++seq}`;
  await out(id, data + mark + '\r\n');
  await until(`${termText(id)}.includes(${JSON.stringify(mark)})`, `终端处理完 ${mark}`);
}
// A sequence larger than the mock's 1 MiB ring goes out in pieces, each after
// the page has received the previous one (a real PTY blocks the writer the
// same way); one oversized write would otherwise become a gap.
async function emitBig(id, data) {
  const mark = `MARK-${++seq}`;
  const all = data + mark + '\r\n';
  for (let i = 0; i < all.length; i += 128 << 10) {
    const { total } = await out(id, all.slice(i, i + (128 << 10)));
    await until(`__loom.term.paneOf(${JSON.stringify(id)}).flow.offset >= ${total}`, '页面收到分段');
  }
  await until(`${termText(id)}.includes(${JSON.stringify(mark)})`, `终端处理完 ${mark}`);
}
async function newShell(ctx, wsId) {
  await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  const had = new Set((await apiGet(`/api/terminals?ws=${wsId}`)).map((t) => t.id));
  await ev(`__loom.term.newTerminal()`);
  const list = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${wsId}')).json(); return j.length > ${had.size} && j; })()`, '新终端');
  const t = list.find((x) => !had.has(x.id));
  await until(`${termText(t.id)}.includes('@mock:')`, '提示符出现');
  return t.id;
}
async function focusTerm(id) {
  await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(id)} && document.hasFocus()`, '终端获得焦点');
}
const gifBytes = Buffer.from('47494638396101000100800000000000ffffff21f90401000000002c00000000010001000002024401003b', 'hex');
const webpBytes = Buffer.from('524946461a000000574542505650384c0d0000002f0000001007101111888888fe0700', 'hex');
const pngBytes = Buffer.from('89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d4944415478da63f8ffff3f0005fe02fea7d6a4d60000000049454e44ae426082', 'hex');

let failed = null;
try {
  const K = { api: 'root:' + roots.api };
  const ws = await createProjectFixture(apiPost, 'demo', [roots.api], { focus: [roots.api] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');

  console.log('1. OSC 52 写入：聚焦、可见的终端经 bridge 写剪贴板');
  const sh1 = await newShell(K.api, ws.id);
  await focusTerm(sh1);
  await clearPosts();
  await emit(sh1, osc52('hello 剪贴板'));
  ok(JSON.stringify(await posts('clipboardWrite')) === JSON.stringify([{ hostID: await ev('__loom.activeHostID()'), type: 'clipboardWrite', text: 'hello 剪贴板' }]), 'ESC]52;c;<base64> → clipboardWrite「hello 剪贴板」并标识来源主机');

  console.log('2. 查询不回应');
  await clearPosts();
  let b0 = (await inputLog(sh1)).length;
  await emit(sh1, '\x1b]52;c;?\x07');
  await emit(sh1, '\x1b]52;c;\x07');
  await sleep(200);
  ok((await posts('clipboardWrite')).length === 0, 'ESC]52;c;? 与清空都不写剪贴板');
  ok(!(await inputLog(sh1)).slice(b0).includes('52;'), '终端没有收到任何 OSC 52 回应（不读 Mac 剪贴板）');

  console.log('3. 超过 1 MiB：忽略，窗格顶部提示一次');
  await emitBig(sh1, osc52('a'.repeat((1 << 20) + 1)));
  ok((await posts('clipboardWrite')).length === 0, '1 MiB + 1 字节不写');
  ok(await until(`document.querySelectorAll('[data-term=${JSON.stringify(sh1)}] .pane-clip-note').length === 1 && document.querySelector('[data-term=${JSON.stringify(sh1)}] .pane-clip-note').textContent`, '提示出现') === '要复制的内容超过 1 MiB，没有写入剪贴板', '窗格顶部提示「要复制的内容超过 1 MiB，没有写入剪贴板」');
  const rowsBefore = await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).term.rows`);
  await emitBig(sh1, osc52('b'.repeat((1 << 20) + 1)));
  ok(await ev(`document.querySelectorAll('[data-term=${JSON.stringify(sh1)}] .pane-clip-note').length`) === 1, '第二次超限不再叠加提示');
  ok(await ev(`__loom.term.paneOf(${JSON.stringify(sh1)}).term.rows`) === rowsBefore, '提示浮在终端上，不改变行数');
  await emitBig(sh1, osc52('a'.repeat(1 << 20)));
  ok((await posts('clipboardWrite')).at(-1)?.text.length === 1 << 20, '恰好 1 MiB 照常写入');

  console.log('4. 窗口不在前台：不写');
  await clearPosts();
  await ev(`window.__realHasFocus = document.hasFocus; document.hasFocus = () => false; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'windowFocus', key: false } }))`);
  await emit(sh1, osc52('while away'));
  ok((await posts('clipboardWrite')).length === 0, '窗口失焦（页面失焦且壳报告非 key）时丢弃');
  // In the shell a native browser pane can hold the first responder; the
  // shell's key state still says this window is the active one.
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'windowFocus', key: true } }))`);
  await emit(sh1, osc52('native key'));
  ok((await posts('clipboardWrite')).at(-1)?.text === 'native key', '页面失焦但壳窗口是 key（原生浏览器窗格持有焦点）时照常写');
  await ev(`document.hasFocus = window.__realHasFocus; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'windowFocus', key: null } }))`);

  console.log('5. 拆分窗格里没有聚焦的那个：不写');
  await clearPosts();
  const had = new Set((await apiGet(`/api/terminals?ws=${ws.id}`)).map((t) => t.id));
  await ev(`__loom.term.splitPane(${JSON.stringify('terminal:' + sh1)}, 'h')`);
  const sh2 = (await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${ws.id}')).json(); return j.find((t) => !${JSON.stringify([...had])}.includes(t.id)); })()`, '拆分出的终端')).id;
  await until(`${termText(sh2)}.includes('@mock:')`, '拆分终端提示符');
  await focusTerm(sh2);
  await emit(sh1, osc52('from the other split'));
  ok((await posts('clipboardWrite')).length === 0, '同一标签里没聚焦的拆分窗格写入被丢弃');
  await emit(sh2, osc52('focused split'));
  ok((await posts('clipboardWrite')).at(-1)?.text === 'focused split', '聚焦的拆分窗格可以写');

  console.log('6. 后台标签：不写');
  await clearPosts();
  const sh3 = await newShell(K.api, ws.id); // a new tab, now the active one
  await focusTerm(sh3);
  // sh2 is still the focused pane of its own tab; only the tab is hidden.
  ok(!(await ev(`__loom.term.visiblePane(${JSON.stringify('terminal:' + sh2)})`)) && await ev(`__loom.term.tabOfPane(${JSON.stringify('terminal:' + sh2)})?.focus === ${JSON.stringify('terminal:' + sh2)}`), 'sh2 所在标签已转到后台（它仍是该标签的聚焦窗格）');
  await out(sh2, osc52('from a background tab') + 'BG-DONE\r\n');
  await until(`${termText(sh2)}.includes('BG-DONE')`, '后台终端处理完输出');
  ok((await posts('clipboardWrite')).length === 0, '后台标签里的程序写剪贴板被丢弃');

  console.log('7. 刷新页面：回放旧输出里的 OSC 52 不写');
  await focusTerm(sh2);
  await clearPosts();
  await page.send('Page.reload', {});
  await until(`document.documentElement.dataset.ready === '1' && !!__loom.term.paneOf(${JSON.stringify(sh2)})`, '刷新后就绪');
  await until(`${termText(sh2)}.includes('MARK-')`, 'sh2 回放完成');
  await focusTerm(sh2);
  await until(`!__loom.term.paneOf(${JSON.stringify(sh2)}).syncing`, '回放结束');
  await sleep(300);
  ok((await posts('clipboardWrite')).length === 0, `回放里有 OSC 52（${(await apiGet(`/__mock/terminals/${sh2}/input-log`)).output.includes('\x1b]52;') ? '已确认' : '未找到'}），刷新后没有任何 clipboardWrite`);
  ok((await apiGet(`/__mock/terminals/${sh2}/input-log`)).output.includes('\x1b]52;c;'), 'sh2 的输出缓冲里确实带着 OSC 52');
  await emit(sh2, osc52('after reload'));
  ok((await posts('clipboardWrite')).at(-1)?.text === 'after reload', '回放之后的新写入照常生效');

  console.log('8. ⌃V：普通 shell 原样发 0x16，不问壳');
  await clearPosts();
  b0 = (await inputLog(sh2)).length;
  await ctrlV();
  await until(`(async () => (await (await fetch('/__mock/terminals/${sh2}/input-log')).json()).data.length > ${b0})()`, 'shell 收到输入');
  ok((await inputLog(sh2)).slice(b0) === '\x16', '普通 shell 收到 0x16');
  ok((await posts('clipboardImage')).length === 0, '普通 shell 的 ⌃V 不读 Mac 剪贴板');

  console.log('9. ⌃V：Agent 终端先问壳；没有图片 → 0x16，期间的按键排在后面');
  await ev(`__loom.term.newAgent('claude')`);
  const agentTerm = (await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${ws.id}')).json(); return j.find((t) => t.agent); })()`, 'Agent 终端')).id;
  await until(`${termText(agentTerm)}.includes('mock agent')`, 'Agent 启动');
  await focusTerm(agentTerm);
  await clearPosts();
  b0 = (await inputLog(agentTerm)).length;
  await ctrlV();
  await type('xy');
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length >= ${b0 + 3})()`, 'Agent 终端收到输入');
  ok((await inputLog(agentTerm)).slice(b0) === '\x16xy', `没有图片：先 0x16 再 xy（${JSON.stringify((await inputLog(agentTerm)).slice(b0))}）`);
  ok((await posts('clipboardImage')).length === 1, 'Agent 终端的 ⌃V 问了一次壳');
  // term_tm: Shift+Enter is the Agent's newline (ESC CR), sent through the
  // same onData path, so it waits behind a pending ⌃V too; early_input's
  // ordered queue comes after the hold.
  b0 = (await inputLog(agentTerm)).length;
  await ctrlV();
  await shiftEnter();
  await type('z');
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length >= ${b0 + 4})()`, 'Agent 终端收到 ⌃V、换行、z');
  ok((await inputLog(agentTerm)).slice(b0) === '\x16\x1b\rz', `⌃V 等待期间的 Shift+Enter 换行与按键按顺序排在 0x16 之后（${JSON.stringify((await inputLog(agentTerm)).slice(b0))}）`);
  // FT34-04: an Agent handed to a fork asks before typed input goes out. The
  // 0x16 of a ⌃V without an image and the keys held behind it are typed
  // input too: one confirm, then all of it in order.
  const run9 = (await apiGet(`/api/terminals/${agentTerm}`)).agent.run;
  await apiPost(`/api/agents/${run9}/handed`, { run: 'other' }, 'PUT');
  await until(`!!__loom.app.agents.get(${JSON.stringify(run9)})?.handedTo`, '标为已交接');
  b0 = (await inputLog(agentTerm)).length;
  await ctrlV();
  await type('q');
  const sendAnyway = `[...document.querySelectorAll('.dialog footer .btn')].find((e) => e.textContent.includes('仍要发送'))`;
  await until(sendAnyway, '已交接的 Agent 先确认');
  await sleep(200);
  ok((await inputLog(agentTerm)).length === b0, '已交接：确认前 0x16 和按键都没有发出');
  await click(sendAnyway);
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length >= ${b0 + 2})()`, '确认后发出');
  ok((await inputLog(agentTerm)).slice(b0) === '\x16q' && !(await ev(`!!__loom.app.agents.get(${JSON.stringify(run9)}).handedTo`)), `确认「仍要发送」后按顺序发出 0x16 和 q，并收回已交接（${JSON.stringify((await inputLog(agentTerm)).slice(b0))}）`);

  console.log('10. ⌃V：有图片 → /api/paste-image，路径经 deliver 发给 Agent（与 ⌘V 一致）；对话框期间只排队');
  const run = (await apiGet(`/api/terminals/${agentTerm}`)).agent.run;
  await ev(`window.__clipAnswer = { png: ${JSON.stringify(pngBytes.toString('base64'))} }`);
  // BG287-01 / BG222-01: a dialog is on the Agent's screen when the upload
  // finishes. The path is queued (D69), never typed as keys that pick an option.
  await apiPost(`/__mock/agents/${run}/state`, { state: 'waiting' });
  b0 = (await inputLog(agentTerm)).length;
  await ctrlV();
  const queued = await until(`(async () => { const q = await (await fetch('/api/agents/${run}/queue')).json(); return q.items.find((x) => x.source === 'paste-image'); })()`, '截图路径进了排队');
  await sleep(300);
  ok((await inputLog(agentTerm)).length === b0 && queued.text.endsWith('.png ') && !queued.submit, `对话框在时 ⌃V 图片没有写进终端，排队等它（${JSON.stringify(queued.text)}）`);
  // The dialog is answered and the turn ends (the mock card was still busy
  // from step 9's Enter): loomd delivers the queue.
  await apiPost(`/__mock/agents/${run}/state`, { state: 'done' });
  const pasted = await until(`(async () => { const s = (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.slice(${b0}); return s.includes('.png ') && s; })()`, '对话框结束后路径进终端');
  ok(pasted === `\x1b[200~${queued.text}\x1b[201~`, `对话框结束后作为一次粘贴进了输入行，没有 0x16、没有自动发送（${JSON.stringify(pasted)}）`);
  ok(fs.readFileSync(queued.text.trim()).equals(pngBytes), `POST /api/paste-image → ${path.basename(queued.text.trim())}，内容一致`);
  // The Agent stays idle (done) through step 12 so its pastes go out at once.

  console.log('11. ⌃V：图片过大 → 提示，不发 0x16；壳不回答 → 超时后照常 0x16');
  await ev(`window.__clipAnswer = { tooLarge: true }`);
  b0 = (await inputLog(agentTerm)).length;
  await ctrlV();
  await until(`[...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '图片超过 10 MiB，没有粘贴')`, '过大提示');
  await sleep(200);
  ok((await inputLog(agentTerm)).length === b0, '过大：toast「图片超过 10 MiB，没有粘贴」，终端没有收到输入');
  await ev(`window.__clipAnswer = null`);
  b0 = (await inputLog(agentTerm)).length;
  const t0 = Date.now();
  await ctrlV();
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.length > ${b0})()`, '超时后的 0x16', 6000);
  ok((await inputLog(agentTerm)).slice(b0) === '\x16' && Date.now() - t0 >= 1900, `壳没有回答：${Date.now() - t0} ms 后照常发 0x16`);

  console.log('12. ⌘V 图片（FT22-02）：GIF/WebP 也能贴，多张按顺序逐张贴，最多 20 张，不支持的类型有提示');
  await ev(`__loom.term.paneOf(${JSON.stringify(agentTerm)}).focus()`);
  // A paste event as WebKit/Chromium deliver it: one DataTransfer with files.
  const pasteFiles = (selector, files, text = '') => ev(`(() => {
    const dt = new DataTransfer();
    dt.setData('text/plain', ${JSON.stringify(text)});
    for (const [name, type, hex] of ${JSON.stringify(files)}) dt.items.add(new File([new Uint8Array(hex.match(/../g).map((x) => parseInt(x, 16)))], name, { type }));
    document.querySelector(${JSON.stringify(selector)}).dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true }));
  })()`);
  const termTa = `.pane[data-term="${agentTerm}"] .xterm-helper-textarea`;
  const PNG = ['a.png', 'image/png', pngBytes.toString('hex')], GIF = ['b.gif', 'image/gif', gifBytes.toString('hex')], WEBP = ['c.webp', 'image/webp', webpBytes.toString('hex')];
  // An Agent gets each path as its own bracketed paste (deliver); the markers
  // are stripped to read the paths.
  const unbracket = (s) => s.replaceAll('\x1b[200~', '').replaceAll('\x1b[201~', '');
  const pathsAfter = async (b, n, term = agentTerm) => {
    const s = await until(`(async () => { const s = (await (await fetch('/__mock/terminals/${term}/input-log')).json()).data.slice(${b}).replaceAll('\\x1b[200~', '').replaceAll('\\x1b[201~', ''); return s.split(' ').filter(Boolean).length >= ${n} && s; })()`, `${n} 个路径贴进终端`, 20000);
    return s.split(' ').filter(Boolean);
  };
  b0 = (await inputLog(agentTerm)).length;
  await pasteFiles(termTa, [PNG, GIF, WEBP]);
  let got = await pathsAfter(b0, 3);
  ok(got.length === 3 && fs.readFileSync(got[0]).equals(pngBytes) && fs.readFileSync(got[1]).equals(gifBytes) && fs.readFileSync(got[2]).equals(webpBytes),
    `一次粘 PNG+GIF+WebP：3 个路径按粘贴顺序进终端（${got.map((x) => path.extname(x)).join(' ')}）`);
  ok((await inputLog(agentTerm)).slice(b0) === got.map((x) => `\x1b[200~${x} \x1b[201~`).join(''), 'Agent 窗格：每张图的路径各自作为一次粘贴发出（deliver），不是裸按键');
  // A plain shell gets the paths as loomd's program write, raw and in order.
  const shB = (await inputLog(sh2)).length;
  await pasteFiles(`.pane[data-term="${sh2}"] .xterm-helper-textarea`, [GIF, PNG]);
  const shGot = await pathsAfter(shB, 2, sh2);
  ok((await inputLog(sh2)).slice(shB) === shGot.map((x) => x + ' ').join('') && shGot[0].endsWith('.gif') && shGot[1].endsWith('.png'), `普通 shell 粘两张：路径原样按顺序写入（${shGot.map((x) => path.extname(x)).join(' ')}）`);
  // A failure in the middle (loomd refuses bytes that are not the PNG they
  // claim): that one is reported, the others still go in, in order.
  b0 = (await inputLog(agentTerm)).length;
  await pasteFiles(termTa, [PNG, ['bad.png', 'image/png', '00112233'], GIF]);
  got = await pathsAfter(b0, 2);
  await until(`[...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent.startsWith('粘贴图片失败：只支持 PNG、JPEG、GIF 或 WebP 图片'))`, '中间那张的失败提示');
  ok(got.length === 2 && got[0].endsWith('.png') && got[1].endsWith('.gif'), `中间一张被 Argo 拒收：提示失败，其余两张照常按顺序贴入（${got.map((x) => path.extname(x)).join(' ')}）`);
  b0 = (await inputLog(agentTerm)).length;
  await pasteFiles(termTa, Array.from({ length: 21 }, (_, i) => [`s${i}.png`, 'image/png', pngBytes.toString('hex')]));
  // The toast comes with the paste; the 20 uploads take longer than it stays.
  await until(`[...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '一次最多粘贴 20 张图片，其余 1 张没有粘贴')`, '超过 20 张的提示');
  got = await pathsAfter(b0, 20);
  await sleep(300);
  ok(unbracket((await inputLog(agentTerm)).slice(b0)).split(' ').filter(Boolean).length === 20, '一次粘 21 张：只贴前 20 张，并提示其余 1 张没有粘贴');
  b0 = (await inputLog(agentTerm)).length;
  await pasteFiles(termTa, [['x.bmp', 'image/bmp', '424d']]);
  // AG-18's hint, naming the format; the list is FT22-02's.
  await until(`[...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '只支持粘贴 PNG/JPEG/GIF/WebP 图片（剪贴板里是 BMP）；其他格式可以拖进来作为文件')`, '不支持类型的提示');
  await sleep(200);
  ok((await inputLog(agentTerm)).length === b0, '只有不支持的图片（BMP）：toast「只支持粘贴 PNG/JPEG/GIF/WebP 图片（剪贴板里是 BMP）；其他格式可以拖进来作为文件」，终端没有收到输入');
  // FT59-03: a mixed clipboard keeps its text after the uploaded path.
  b0 = (await inputLog(agentTerm)).length;
  await pasteFiles(termTa, [PNG], '表格说明');
  await until(`(async () => (await (await fetch('/__mock/terminals/${agentTerm}/input-log')).json()).data.slice(${b0}).includes('表格说明'))()`, '混合剪贴板文字贴进终端');
  const mixed = unbracket((await inputLog(agentTerm)).slice(b0));
  ok(mixed.endsWith('.png 表格说明') && fs.readFileSync(mixed.slice(0, -' 表格说明'.length)).equals(pngBytes), '终端混合粘贴：图片先上传并贴路径，随后保留文字');
  await apiPost(`/__mock/agents/${run}/state`, {});
  await ev(`window.loom.command('agentComposer')`);
  const composerTa = `.pane[data-term="${agentTerm}"] textarea.dq-input`;
  await until(`!!document.querySelector(${JSON.stringify(composerTa)})`, 'Agent 输入框打开');
  await pasteFiles(composerTa, [GIF, WEBP]);
  // FT22-01: they become image chips in paste order, not text in the draft.
  const dp = await until(`(() => { const c = ${chipsOf(agentTerm)}; return c.length >= 2 && c; })()`, '输入框出现两张图的 chip', 20000);
  ok(dp.length === 2 && dp[0].endsWith('.gif') && dp[1].endsWith('.webp') && !(await ev(`document.querySelector(${JSON.stringify(composerTa)}).value`)).includes('/paste/'),
    `输入框粘 GIF+WebP：两张图按顺序成为 chip，正文里没有路径（${dp.map((x) => path.extname(x)).join(' ')}）`);
  await ev(`document.querySelectorAll('.pane[data-term="${agentTerm}"] .dq-image .ac-clear').forEach((b) => b.click())`);
  await until(`${chipsOf(agentTerm)}.length === 0`, '去掉这两张 chip');
  await ev(`(() => { const ta = document.querySelector(${JSON.stringify(composerTa)}); ta.value = '前后'; ta.setSelectionRange(1, 1); })()`);
  await pasteFiles(composerTa, [PNG], '表格说明');
  await until(`${chipsOf(agentTerm)}.length === 1`, '混合粘贴图片 chip');
  ok(await ev(`document.querySelector(${JSON.stringify(composerTa)}).value`) === '前表格说明后', 'Agent 输入框混合粘贴：保留光标处文字和图片 chip');
  await ev(`document.querySelector('.pane[data-term="${agentTerm}"] .dq-image .ac-clear').click(); document.querySelector(${JSON.stringify(composerTa)}).value = ''`);
  await ev(`window.loom.command('agentComposer')`);

  console.log('13. 截图发给当前 Agent（FT22-03）：壳框选截图 → 上传 → 放进这个 Agent 的输入框，不发送');
  const draftOf = (id) => `document.querySelector('.pane[data-term="${id}"] textarea.dq-input')?.value ?? null`;
  const toastSeen = (text) => until(`[...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === ${JSON.stringify(text)})`, text);
  const shots = async () => (await posts('screenCapture')).length;
  const esc = async () => {
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  };
  // ⌘K lists it under Agent.
  await ev(`__loom.term.paneOf(${JSON.stringify(agentTerm)}).focus()`);
  await ev(`window.loom.command('commandPalette')`);
  await type('截图发给');
  await ev(`[...document.querySelectorAll('.palette li[role=option]')].find((li) => li.querySelector('.base')?.textContent === '截图发给当前 Agent…').dispatchEvent(new MouseEvent('mousemove', { bubbles: true }))`);
  ok(!!(await until(`[...document.querySelectorAll('.palette [role=option], .palette li')].find((e) => e.textContent.includes('截图发给当前 Agent…'))?.textContent`, '命令面板列出截图命令')), '⌘K 命令面板里有「截图发给当前 Agent…」');
  await esc();
  await ev(`__loom.term.paneOf(${JSON.stringify(agentTerm)}).focus()`);
  b0 = (await inputLog(agentTerm)).length;
  let n0 = await shots();
  ok(await ev(`window.loom.command('agentScreenshot')`) === true && await shots() === n0 + 1, '命令（Mac 菜单「Agent」也调这个 id）向壳请求一次截图');
  // The user moves focus to another Agent while framing: the image still
  // goes to the Agent the command was run for.
  await ev(`__loom.term.newAgent('claude')`);
  const agent2 = (await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${ws.id}')).json(); return j.find((t) => t.agent && t.id !== ${JSON.stringify(agentTerm)}); })()`, '第二个 Agent')).id;
  await until(`${termText(agent2)}.includes('mock agent')`, '第二个 Agent 启动');
  await focusTerm(agent2);
  await ev(`__answerShot({ png: ${JSON.stringify(pngBytes.toString('base64'))} })`);
  // FT22-03 as specified: the screenshot is an image chip (FT22-01) in that Agent's composer.
  const [shotPath] = await until(`(() => { const c = ${chipsOf(agentTerm)}; return c.length && c; })()`, '截图 chip 进 Agent 输入框', 15000);
  ok(fs.readFileSync(shotPath).equals(pngBytes) && await ev(draftOf(agent2)) === null, `截图期间焦点换到另一个 Agent：图片作为 chip 仍进发起命令的 Agent 输入框（${path.basename(shotPath)}），另一个 Agent 没有收到`);
  await ev(`document.querySelectorAll('.pane[data-term="${agentTerm}"] .dq-image .ac-clear').forEach((b) => b.click())`);
  await sleep(200);
  ok((await inputLog(agentTerm)).length === b0, '只放进输入框，不发送');
  await focusTerm(agentTerm);
  await ev(`window.loom.command('agentComposer')`);
  await until(`${draftOf(agentTerm)} === null`, '关掉这个 Agent 的输入框');
  // Header menu entry, then Esc in screencapture: nothing at all.
  await focusTerm(agentTerm);
  await click(`document.querySelector('.pane[data-term="${agentTerm}"] .pane-more')`);
  const menuItem = `[...document.querySelectorAll('.menu [role^=menuitem]')].find((e) => e.textContent.includes('截图发给这个 Agent…'))`;
  await until(`!!${menuItem}`, '窗格头菜单里的截图项');
  n0 = await shots();
  await click(menuItem);
  ok(await shots() === n0 + 1, '窗格头「会话操作」菜单的「截图发给这个 Agent…」向壳请求截图');
  // Toasts added from here on (older ones may expire meanwhile).
  await ev(`(() => { window.__newToasts = []; new MutationObserver((ms) => { for (const m of ms) for (const n of m.addedNodes) if (n.classList?.contains('toast')) window.__newToasts.push((n.querySelector('.toast-text') || n).textContent); }).observe(document.body, { childList: true, subtree: true }); })()`);
  await ev(`__answerShot({ cancelled: true })`);
  await sleep(300);
  const newToasts = await ev(`window.__newToasts`);
  ok(await ev(draftOf(agentTerm)) === null && newToasts.length === 0, 'Esc 取消：什么都不做（不开输入框、不提示）' + (newToasts.length ? '：' + newToasts.join('|') : ''));
  // Denied, too large, failed: one sentence each.
  for (const [fields, text] of [
    [{ denied: true }, '需要在「系统设置 › 隐私与安全性 › 屏幕与系统录音」里允许 Argo 录制屏幕，然后再试一次'],
    [{ tooLarge: true }, '截图超过 10 MiB，没有发送；请框选小一点的区域'],
    [{ failed: '无法启动 screencapture' }, '截图失败：无法启动 screencapture'],
  ]) {
    await ev(`window.loom.command('agentScreenshot')`);
    await ev(`__answerShot(${JSON.stringify(fields)})`);
    await toastSeen(text);
    ok(await ev(draftOf(agentTerm)) === null, `${Object.keys(fields)[0]}：提示「${text}」，不放进输入框`);
  }
  // The Agent closes while the user frames: nothing is uploaded.
  await ev(`window.loom.command('agentScreenshot')`);
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agentTerm)}); p.info.alive = false; p.update(); })()`);
  const uploadsBefore = fs.readdirSync(path.join(home, '.local', 'state', 'loom', 'paste')).length;
  await ev(`__answerShot({ png: ${JSON.stringify(pngBytes.toString('base64'))} })`);
  await toastSeen('截图期间这个 Agent 已经结束，截图没有放进输入框');
  ok(fs.readdirSync(path.join(home, '.local', 'state', 'loom', 'paste')).length === uploadsBefore && await ev(draftOf(agentTerm)) === null, '截图期间 Agent 结束：提示，不上传、不开输入框');
  // No live Agent here: ⌘K still lists it, with its own reason.
  const setAlive = (id, alive) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); p.info.alive = ${alive}; p.update(); })()`);
  await setAlive(agent2, false);
  await ev(`window.loom.command('commandPalette')`);
  await type('截图发给');
  await ev(`[...document.querySelectorAll('.palette li[role=option]')].find((li) => li.querySelector('.base')?.textContent === '截图发给当前 Agent…').dispatchEvent(new MouseEvent('mousemove', { bubbles: true }))`);
  ok(await until(`!document.getElementById('pal-why')?.hidden && document.getElementById('pal-why').textContent`, '不可用原因') === '当前上下文里没有运行中的 Agent', '没有运行中的 Agent：命令面板说明「当前上下文里没有运行中的 Agent」');
  await esc();
  await setAlive(agent2, true);
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agentTerm)}); p.info.alive = true; p.update(); })()`);
  // An old shell (no screen.capture): ask for an upgrade, post nothing.
  await ev(`window.loom.shell.caps.pop()`);
  n0 = await shots();
  await ev(`window.loom.command('agentScreenshot')`);
  await toastSeen('需要把 Mac 上的 Argo 升级到新版本才能使用截图发给 Agent');
  ok(await shots() === n0, '旧壳没有 screen.capture：提示升级，不向壳发请求');
  await ev(`window.loom.shell.caps.push('screen.capture')`);

  ok(errors.length === 0, '页面没有异常或 console.error' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
}

console.log(`\n${results.length} 项通过${failed ? '，失败：' + failed.message : ''}`);
if (errors.length) console.log('页面错误：', errors.slice(0, 5));
try { page.close(); } catch { /* gone */ }
try { mock.kill('SIGTERM'); } catch { /* already gone */ }
try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true });
process.exit(failed ? 1 : 0);
