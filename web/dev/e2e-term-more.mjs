#!/usr/bin/env node
// term_more, real Chromium + loomd + ptyd + bash:
//   - TM-11: a failed command puts a red mark on the scrollbar (overview ruler,
//     switched on at the first failure without changing the grid); 「跳到上/下
//     一条失败的命令」 stop only at failed commands;
//   - TM-08: reading scrollback while output arrives shows 「新输出」; its
//     click goes back to the bottom; never on the alternate screen;
//   - TM-07: a multi-line paste into bash with bracketed paste off asks first
//     (cancel sends nothing, 粘贴 runs it, 「不再提示」 sticks); bracketed on
//     does not ask; over 1 MiB always asks;
//   - TM-10: 回看行数 applies to every open xterm at once;
//   - TM-09 (Mac platform emulated): 「左 Option」 sends ESC b for left ⌥B and
//     ∫ for right ⌥B; 「两侧」 is xterm's own switch;
//   - TM-06: 18 terminals shown in turn keep at most 12 WebGL contexts, the
//     browser takes none (terminal.webglLost 0), and a terminal shown again
//     gets WebGL back with text on every painted frame (CDP screencast);
//   - FT69-01/02: a double-click on Chinese selects a word; a plain shell copies as is;
//   - FT60-03: after a gap the pane says 「已重新同步」 (how much was skipped) for
//     10 s; a reader of the scrollback lands on the replay's first line;
//   - EX1-06: a ≥30 s command ending in a hidden plain shell marks its tab
//     (green ok / red failed) and posts the D58 done signal; the shown one does not.
// Private HOME/XDG, random loopback port, private Chromium profile.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-term-more.mjs [--loomd BIN] [--shots DIR] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const TERMINALS = 18; // more than the 16 WebGL contexts a page gets

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-term-more-')));
const SHOTS = opt('--shots', path.join(base, 'shots'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const state = path.join(base, 'state');
fs.mkdirSync(SHOTS, { recursive: true });
for (const d of [HOME, BIN, state, path.join(base, 'config/loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k) || /proxy/i.test(k)) delete env[k];
Object.assign(env, {
  HOME, XDG_STATE_HOME: state, XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN,
  PATH: safePath(BIN),
});
if (process.env.LOOM_CHROME) env.LOOM_CHROME = process.env.LOOM_CHROME;
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const root = path.join(base, 'project');
fs.mkdirSync(root, { recursive: true });
execFileSync('git', ['init', '-q', '-b', 'main'], { cwd: root, env });
for (let i = 1; i <= 8; i++) fs.writeFileSync(path.join(root, `f${i}.go`), 'package f\n'); // TM-14 path tokens

// Minimal PNG reader for CDP screencast frames (8-bit RGB/RGBA, not interlaced).
function readPng(buf) {
  let pos = 8, w = 0, h = 0, type = 0;
  const idat = [];
  while (pos < buf.length) {
    const len = buf.readUInt32BE(pos); const kind = buf.toString('latin1', pos + 4, pos + 8);
    const data = buf.subarray(pos + 8, pos + 8 + len);
    if (kind === 'IHDR') { w = data.readUInt32BE(0); h = data.readUInt32BE(4); type = data[9]; if (data[8] !== 8 || data[12] !== 0) throw new Error('unsupported PNG'); }
    if (kind === 'IDAT') idat.push(data);
    pos += 12 + len;
  }
  const bpp = type === 6 ? 4 : type === 2 ? 3 : 0;
  if (!bpp) throw new Error('unsupported PNG colour type ' + type);
  const raw = zlib.inflateSync(Buffer.concat(idat));
  const px = Buffer.alloc(w * h * bpp); const stride = w * bpp;
  for (let y = 0; y < h; y++) {
    const f = raw[y * (stride + 1)]; const src = raw.subarray(y * (stride + 1) + 1, (y + 1) * (stride + 1));
    for (let x = 0; x < stride; x++) {
      const a = x >= bpp ? px[y * stride + x - bpp] : 0; const b = y ? px[(y - 1) * stride + x] : 0; const c = x >= bpp && y ? px[(y - 1) * stride + x - bpp] : 0;
      let v = src[x];
      if (f === 1) v += a; else if (f === 2) v += b; else if (f === 3) v += (a + b) >> 1;
      else if (f === 4) { const p = a + b - c, pa = Math.abs(p - a), pb = Math.abs(p - b), pc = Math.abs(p - c); v += pa <= pb && pa <= pc ? a : pb <= pc ? b : c; }
      px[y * stride + x] = v & 255;
    }
  }
  return { w, h, bpp, px };
}
// Pixels in the rectangle that differ from its most common colour: text on a terminal background.
function inkPixels(img, r) {
  const counts = new Map(); const keys = [];
  for (let y = Math.max(0, r.y); y < Math.min(img.h, r.y + r.h); y++) {
    for (let x = Math.max(0, r.x); x < Math.min(img.w, r.x + r.w); x++) {
      const i = (y * img.w + x) * img.bpp; const k = (img.px[i] << 16) | (img.px[i + 1] << 8) | img.px[i + 2];
      keys.push(k); counts.set(k, (counts.get(k) || 0) + 1);
    }
  }
  let bg = 0, most = -1;
  for (const [k, n] of counts) if (n > most) { most = n; bg = k; }
  return keys.filter((k) => k !== bg).length;
}

const loomd = loomdBinary(argv, BIN);
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
trackTestEnv(env);
const serve = spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
serve.stdout.on('data', () => {});
serve.stderr.on('data', (d) => process.stderr.write(d));
let chrome = null;
const checks = [];
const ok = (v, s) => { checks.push({ pass: !!v, assertion: s }); console.log(v ? 'PASS' : 'FAIL', s); if (!v) throw Error(s); };
async function until(fn, label, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw Error(`timeout ${label} (last ${JSON.stringify(last)})`);
}
try {
  await until(() => fs.existsSync(path.join(state, 'loom/token')), 'token');
  const token = execFileSync(loomd, ['token'], { env, encoding: 'utf8' }).trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(async () => (await fetch(BASE + '/api/health', { headers: AUTH })).ok, 'health');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'term more', [root]);
  const CTX = 'root:' + root;
  const ids = [];
  for (let i = 0; i < TERMINALS; i++) ids.push((await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: CTX, cols: 100, rows: 30, title: 'tm ' + i })).id);
  const A = ids[0];
  // FT13-03: a shell that ends while the rerun confirmation is open.
  const C = (await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: CTX, cols: 100, rows: 30, title: 'tm rerun' })).id;

  chrome = await launchChrome([], env);
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  // Mac platform: TM-09 is Mac-only (util.isMac and xterm both read navigator.platform).
  // TM-14: every existence check the page makes, with an optional delay;
  // FT38-03: every resize frame the page sends.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });
    window.__statReqs = []; window.__statDelay = 0; window.__resizeFrames = 0; window.__copied = [];
    // FT60-06: what the page downloads (Blob + <a download>).
    window.__blobs = []; const blobURL = URL.createObjectURL; URL.createObjectURL = (b) => { window.__blobs.push(b); return blobURL(b); };
    // FT60-01: what the page copies (headless Chromium has no clipboard grant).
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (t) => { window.__copied.push(t); } } });
    const f = window.fetch;
    window.fetch = async function (input, init) {
      const u = String(input?.url || input);
      if (/\\/api\\/stats?\\?/.test(u)) { window.__statReqs.push(u); if (window.__statDelay) await new Promise((r) => setTimeout(r, window.__statDelay)); }
      return f.call(this, input, init);
    };
    const send = WebSocket.prototype.send;
    // FT60-03: acks held back make ptyd's replay buffer run past the page.
    window.__holdAcks = false; window.__heldAcks = [];
    WebSocket.prototype.send = function (d) {
      if (typeof d === 'string' && d.includes('"resize"')) window.__resizeFrames++;
      if (window.__holdAcks && typeof d === 'string' && d.includes('"ack"')) { window.__heldAcks.push([this, d]); return; }
      return send.call(this, d);
    };
  })();` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(() => ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').length >= ${TERMINALS}`), 'all terminal panes');
  const pane = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
  const counter = (name) => ev(`__loom.perf.snapshot()[${JSON.stringify(name)}] || 0`);
  const lost0 = await counter('terminal.webglLost');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A)})`);
  await until(() => ev(`${pane(A)}?.opened && ${pane(A)}.term.buffer.active.getLine(0)?.translateToString(true).length > 0`), 'shell A prompt');
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
  };
  const text = (id) => ev(`(() => { const b = ${pane(id)}.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`);
  const lines = async (id) => (await text(id)).split('\n');
  const input = (id, data) => api('POST', `/api/terminals/${id}/input`, { data, user: true });
  const prompted = async (id, marker) => {
    await input(id, `echo ${marker}\r`);
    await until(async () => (await lines(id)).some((l) => l === marker), 'echo ' + marker);
  };
  const mouseClick = async (x, y) => {
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y, button: 'none' });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', buttons: 1, clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', buttons: 0, clickCount: 1 });
  };
  const clickSel = async (sel) => {
    const r = await until(() => ev(`(() => { const e = document.querySelector(${JSON.stringify(sel)}); if (!e || !e.checkVisibility()) return null; const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`), 'visible ' + sel);
    await mouseClick(r.x, r.y);
  };
  const keyEv = async (type, k) => page.send('Input.dispatchKeyEvent', { type, ...k });
  const press = async (k) => { await keyEv(k.text ? 'keyDown' : 'rawKeyDown', k); await keyEv('keyUp', k); };
  const ENTER = { key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r', unmodifiedText: '\r' };

  // ---------- TM-11: failed commands on the scrollbar ----------
  const cols0 = await ev(`${pane(A)}.term.cols`);
  ok(await ev(`!${pane(A)}.term.options.overviewRuler?.width && !${pane(A)}.host.querySelector('.xterm-decoration-overview-ruler')`), 'TM-11 还没有失败命令时不开 overview ruler');
  await input(A, 'true\r');
  await until(() => ev(`${pane(A)}.blocks.targets().length >= 1`), 'first command block');
  await input(A, 'false\r');
  await until(() => ev(`${pane(A)}.blocks.targets({ failed: true }).length === 1`), 'failed block');
  await input(A, 'true\r');
  await until(() => ev(`${pane(A)}.blocks.targets().length >= 3`), 'third command block');
  ok(await ev(`${pane(A)}.term.options.overviewRuler?.width === 14`), 'TM-11 第一条失败命令打开 overview ruler（宽 14 = xterm 滚动条宽）');
  ok((await ev(`${pane(A)}.term.cols`)) === cols0, `TM-11 打开 ruler 不改变网格：${cols0} 列`);
  const ruler = await until(() => ev(`(() => {
    const p = ${pane(A)}; const c = p.host.querySelector('canvas.xterm-decoration-overview-ruler');
    const sb = p.host.querySelector('.xterm-scrollable-element > .scrollbar.vertical');
    if (!c || !sb) return null;
    const d = c.getContext('2d').getImageData(0, 0, c.width, c.height).data;
    let red = 0, other = 0;
    for (let i = 0; i < d.length; i += 4) { if (!d[i + 3]) continue; if (d[i] > 180 && d[i + 1] < 120 && d[i + 2] < 120) red++; else other++; }
    if (!red) return null;
    const a = c.getBoundingClientRect(), b = sb.getBoundingClientRect();
    return { red, other, ruler: [a.left, a.top, a.right, a.bottom].map(Math.round), bar: [b.left, b.top, b.right, b.bottom].map(Math.round) };
  })()`), 'red ruler mark');
  ok(ruler.red > 0, `TM-11 滚动条上画出失败命令的红色标记（${ruler.red} 个像素）`);
  ok(ruler.other === 0, `TM-11 ruler 没有画别的东西（无边框线；非红像素 ${ruler.other}）`);
  ok(Math.abs(ruler.ruler[2] - ruler.bar[2]) <= 1 && Math.abs(ruler.ruler[1] - ruler.bar[1]) <= 1 && Math.abs(ruler.ruler[3] - ruler.bar[3]) <= 1, `TM-11 ruler 与滚动条重合：ruler ${ruler.ruler} / 滚动条 ${ruler.bar}`);
  await shot('11-ruler');
  const failSeq = await ev(`${pane(A)}.blocks.targets({ failed: true })[0].b.seq`);
  await ev(`${pane(A)}.focus()`);
  ok(await ev(`window.loom.command('prevFailedCommand')`) !== false, 'TM-11 命令面板「跳到上一条失败的命令」可用');
  ok(await ev(`${pane(A)}.blocks.sel === ${failSeq}`), 'TM-11 跳到失败的那条命令（跳过成功的）');
  await ev(`window.loom.command('nextFailedCommand')`);
  ok(await ev(`${pane(A)}.blocks.sel === ${failSeq}`), 'TM-11 下面没有更多失败命令：停在原处，不跳到成功命令');
  await ev(`${pane(A)}.blocks.clearSelection(); ${pane(A)}.term.scrollToBottom()`);

  // ---------- TM-08: 「新输出」 while reading scrollback ----------
  const newOut = (id) => ev(`(() => { const b = ${pane(id)}.newOut; return { hidden: b.hidden, visible: b.checkVisibility() }; })()`);
  const atBottom = (id) => ev(`(() => { const b = ${pane(id)}.term.buffer.active; return b.viewportY === b.baseY; })()`);
  await input(A, 'seq 1 400\r');
  await until(async () => (await lines(A)).includes('400'), 'seq output');
  await prompted(A, 'SEQ-DONE');
  ok((await newOut(A)).hidden, 'TM-08 在底部时没有「新输出」');
  await ev(`${pane(A)}.term.scrollLines(-40)`);
  await sleep(200);
  ok((await newOut(A)).hidden && !(await atBottom(A)), 'TM-08 只是往上翻、没有新输出时不显示');
  await input(A, 'echo NEWOUT-1\r');
  await until(async () => (await lines(A)).includes('NEWOUT-1'), 'new output');
  await until(async () => (await newOut(A)).visible, '新输出 button');
  ok(!(await atBottom(A)), 'TM-08 新输出进来时视口不动');
  await shot('08-new-output');
  await clickSel(`[data-term="${A}"] .term-newout`);
  await until(() => atBottom(A), 'back at the bottom');
  ok((await newOut(A)).hidden, 'TM-08 点「新输出」回到底部，按钮消失');
  ok(await ev(`document.activeElement === ${pane(A)}.term.textarea`), 'TM-08 点击后焦点回到终端');
  await prompted(A, 'AT-BOTTOM');
  ok((await newOut(A)).hidden, 'TM-08 在底部时有输出也不显示');
  // FT60-02: 「滚到最底部」 from the palette and its key (⌘End on the Mac).
  await ev(`${pane(A)}.term.scrollLines(-30)`);
  await input(A, 'echo NEWOUT-2\r');
  await until(async () => (await newOut(A)).visible, '新输出 again');
  ok(await ev(`${pane(A)}.newOut.title`) === '回到底部 (⌘End)', `FT60-02 按钮提示写出快捷键（${await ev(`${pane(A)}.newOut.title`)}）`);
  await ev(`${pane(A)}.focus()`);
  await press({ key: 'End', code: 'End', windowsVirtualKeyCode: 35, modifiers: 4 });
  await until(() => atBottom(A), 'End key back at the bottom');
  ok((await newOut(A)).hidden, 'FT60-02 ⌘End 回到底部，按钮消失');
  await ev(`${pane(A)}.term.scrollLines(-30)`);
  ok(!(await atBottom(A)) && await ev(`window.loom.command('scrollTerminalBottom')`), 'FT60-02 命令面板「滚到最底部」可用');
  await until(() => atBottom(A), 'palette back at the bottom');
  ok(true, 'FT60-02 命令面板「滚到最底部」回到底部');
  await ev(`${pane(A)}.term.scrollLines(-20)`);
  await input(A, `printf '\\033[?1049h'; sleep 2; printf '\\033[?1049l'\r`);
  await until(() => ev(`${pane(A)}.term.buffer.active.type === 'alternate'`), 'alternate screen');
  await sleep(300);
  ok((await newOut(A)).hidden, 'TM-08 alternate screen 里不显示');
  await until(() => ev(`${pane(A)}.term.buffer.active.type === 'normal'`), 'normal screen again');
  await ev(`${pane(A)}.term.scrollToBottom()`);
  await until(async () => (await newOut(A)).hidden, 'hidden at the bottom');

  // ---------- TM-07: multi-line / large paste ----------
  const paste = (id, t) => ev(`(() => { const dt = new DataTransfer(); dt.setData('text/plain', ${JSON.stringify(t)});
    ${pane(id)}.term.textarea.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
  const dialog = () => ev(`(() => { const d = document.querySelector('#overlays .dialog'); return d ? { title: d.querySelector('h2').textContent, body: d.querySelector('.body').textContent } : null; })()`);
  const dialogButton = (label) => ev(`[...document.querySelectorAll('#overlays .dialog footer button')].find((b) => b.textContent === ${JSON.stringify(label)}).click()`);
  await ev(`${pane(A)}.focus()`);
  await until(() => ev(`${pane(A)}.bracketedMode`), 'bash bracketed paste on');
  await paste(A, 'echo P-ONE\necho P-TWO\n');
  await sleep(300);
  ok(!(await dialog()), 'TM-07 bash 开着括号粘贴：多行粘贴不确认');
  ok(!(await lines(A)).includes('P-ONE'), 'TM-07 括号粘贴：文本进了 readline 的编辑行，没有逐行执行');
  await input(A, '\r'); // bracketed text waits for the user's Enter
  await until(async () => { const l = await lines(A); return l.includes('P-ONE') && l.includes('P-TWO'); }, 'bracketed paste ran');
  await input(A, `bind 'set enable-bracketed-paste off'\r`);
  await prompted(A, 'BIND-OFF');
  await until(() => ev(`!${pane(A)}.bracketedMode`), 'bracketed paste off');
  await paste(A, 'echo Q-ONE\necho Q-TWO');
  const d1 = await until(() => dialog(), 'paste dialog');
  ok(d1.title === '粘贴 2 行到终端？' && d1.body.includes('echo Q-ONE') && d1.body.includes('会逐行执行'), `TM-07/FT59-01 关了括号粘贴：弹确认，带行数与预览（${d1.title}）`);
  await shot('07-paste-confirm');
  await sleep(300);
  ok(!(await text(A)).includes('Q-ONE'), 'TM-07 确认前什么都没发给终端');
  await dialogButton('取消');
  await until(async () => !(await dialog()), 'dialog closed');
  await sleep(300);
  ok(!(await text(A)).includes('Q-ONE'), 'TM-07 取消后什么都没发');
  ok(await ev(`document.activeElement === ${pane(A)}.term.textarea`), 'TM-07 关掉确认框后焦点回到终端');
  await paste(A, 'echo R-ONE\necho R-TWO\n');
  await until(() => dialog(), 'paste dialog 2');
  await dialogButton('逐行执行');
  await until(async () => { const l = await lines(A); return l.includes('R-ONE') && l.includes('R-TWO'); }, 'confirmed paste ran');
  ok(true, 'TM-07/FT59-01 点「逐行执行」后逐行执行');
  // The switch is FT59-01's 「多行粘贴前确认」 (pasteGuard), TM-07's own one merged into it.
  await ev(`__loom.app.settings.pasteGuard = false; true`);
  await paste(A, 'echo T-ONE\necho T-TWO\n');
  await until(async () => (await lines(A)).includes('T-TWO'), 'paste 4 ran');
  ok(!(await dialog()), 'TM-07 关掉「多行粘贴前确认」后多行粘贴直接发送');
  await ev(`(() => { const s = 'x'.repeat((1 << 20) + 4096); const dt = new DataTransfer(); dt.setData('text/plain', s);
    ${pane(A)}.term.textarea.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true })); })()`);
  const d2 = await until(() => dialog(), 'large paste dialog');
  ok(/^粘贴 1\.0 MiB 文本？$/.test(d2.title), `TM-07 超过 1 MiB 总是确认（${d2.title}）`);
  await dialogButton('取消');
  await until(async () => !(await dialog()), 'large dialog closed');
  await sleep(300);
  ok(!(await text(A)).includes('xxxxxxxxxxxxxxxx'), 'TM-07 取消大粘贴什么都没发（「多行粘贴前确认」关着也问）');
  await ev(`__loom.app.settings.pasteGuard = true; true`);
  await input(A, `bind 'set enable-bracketed-paste on'\r`);

  // ---------- TM-10 / TM-09: settings ----------
  // The page re-renders after its async loomd reads; click in one evaluation
  // and retry until the setting took (a CDP click can land on a replaced node).
  const pick = (key, value) => until(() => ev(`(() => { const b = document.querySelector('[data-key="${key}:${value}"]'); b?.click(); return __loom.app.settings.${key} === ${JSON.stringify(value)}; })()`), `${key}=${value}`, 5000);
  await ev(`(async () => { (await import('/js/settings.js')).openSettings('terminal'); })()`);
  await pick('termScrollback', 20000);
  const sb = await until(() => ev(`(() => { const v = [__loom.app.settings.termScrollback, ...__loom.term.allPanes().filter((p) => p.term).map((p) => p.term.options.scrollback)]; return v.every((x) => x === 20000) ? v : null; })()`), 'scrollback 20000', 3000).catch(async () => ev(`JSON.stringify([__loom.app.settings.termScrollback, ...__loom.term.allPanes().filter((p) => p.term).map((p) => p.term.options.scrollback)])`));
  ok(Array.isArray(sb), `TM-10 回看行数 2 万：所有已打开的 xterm 立即生效（${sb}）`);
  await shot('10-settings');
  // Merge with FT154-03: a terminal choice other than the default is marked and resets like the others.
  ok(await ev(`!!document.querySelector('[data-key="termScrollback"]')?.closest('.set-row').querySelector('.set-changed')`), 'FT154-03 回看行数不是默认值时行上有「已改」标记');
  await until(() => ev(`(() => { document.querySelector('[data-key="reset:termScrollback"]')?.click(); return __loom.app.settings.termScrollback === 5000; })()`), 'reset scrollback', 5000);
  ok(await ev(`__loom.term.allPanes().filter((p) => p.term).every((p) => p.term.options.scrollback === 5000)`), 'TM-10 「恢复默认」改回 5000，已打开的 xterm 跟着变');
  ok(await ev(`!!document.querySelector('[data-key="termOptionMeta:left"]')`), 'TM-09 Mac 上有「Option 作为 Meta 键」');
  await pick('termOptionMeta', 'both');
  ok(await ev(`__loom.term.allPanes().filter((p) => p.term).every((p) => p.term.options.macOptionIsMeta === true)`), 'TM-09 「两侧」：所有终端 macOptionIsMeta');
  await pick('termOptionMeta', 'left');
  ok(await ev(`__loom.term.allPanes().filter((p) => p.term).every((p) => p.term.options.macOptionIsMeta === false)`), 'TM-09 「左 Option」：先不开，等按下的是哪个 Option');
  await ev(`(async () => { (await import('/js/settings.js')).closeSettings(); })()`);
  await ev(`${pane(A)}.focus()`);
  await until(() => ev(`document.activeElement === ${pane(A)}.term.textarea`), 'A focused');
  await input(A, 'clear; cat -v\r');
  await sleep(500);
  const optB = async (code) => {
    const alt = { key: 'Alt', code, windowsVirtualKeyCode: 18, modifiers: 1, location: code === 'AltLeft' ? 1 : 2 };
    await keyEv('rawKeyDown', alt);
    await press({ key: '∫', code: 'KeyB', windowsVirtualKeyCode: 66, modifiers: 1, text: '∫', unmodifiedText: 'b' });
    await keyEv('keyUp', { ...alt, modifiers: 0 });
    await press(ENTER);
  };
  await optB('AltLeft');
  await until(async () => (await lines(A)).some((l) => l === '^[b'), 'left Option meta');
  ok(true, 'TM-09 「左 Option」：左 ⌥B 发 ESC b（cat -v 显示 ^[b）');
  await optB('AltRight');
  await until(async () => (await lines(A)).some((l) => l === 'M-bM-^HM-+'), 'right Option char');
  ok(true, 'TM-09 「左 Option」：右 ⌥B 仍输入 ∫（cat -v 显示 M-bM-^HM-+）');
  await input(A, '\x03');
  await ev(`(async () => { (await import('/js/settings.js')).openSettings('terminal'); })()`);
  await pick('termOptionMeta', 'off');
  const metaOff = `JSON.stringify([__loom.app.settings.termOptionMeta, ...__loom.term.allPanes().filter((p) => p.term).map((p) => p.term.options.macOptionIsMeta)])`;
  const off = await until(async () => { const v = JSON.parse(await ev(metaOff)); return v[0] === 'off' && v.slice(1).every((x) => x === false); }, 'meta off', 3000).catch(() => false);
  ok(off, `TM-09 关：默认行为（${await ev(metaOff)}）`);
  await ev(`(async () => { (await import('/js/settings.js')).closeSettings(); })()`);
  await prompted(A, 'META-DONE');

  // ---------- FT18-03: Argo's ⌥ shortcuts still come first with Option as Meta ----------
  await ev(`${pane(A)}.focus()`);
  await ev(`window.loom.command('splitTerminal')`);
  const tabLeaves = () => ev(`(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; const t = c && c.tabs.find((x) => x.id === c.active); const out = []; const walk = (n) => { if (!n) return; if (n.k) { out.push(n.id); return; } walk(n.a); walk(n.b); }; walk(t && t.tree); return out; })()`);
  const [, B] = await until(async () => { const l = await tabLeaves(); return l.length === 2 && l; }, 'split');
  await until(() => ev(`${pane(B)}?.opened`), 'split pane open');
  await ev(`(async () => { __loom.app.settings.termOptionMeta = 'both'; (await import('/js/state.js')).saveSettings(); })()`);
  await ev(`${pane(A)}.focus()`);
  await until(() => ev(`document.activeElement === ${pane(A)}.term.textarea && ${pane(A)}.term.options.macOptionIsMeta`), 'A focused, Meta on');
  const optI = { key: 'ˆ', code: 'KeyI', windowsVirtualKeyCode: 73, modifiers: 1 | 4 };
  await input(A, 'clear; cat -v\r');
  await sleep(400);
  await press(optI);
  await until(() => ev(`document.querySelectorAll('.pane.bcast').length === 2`), 'broadcast on', 4000);
  ok(true, 'FT18-03 Option 当 Meta 时 ⌘⌥I（广播输入）仍由 Argo 处理');
  await press(ENTER);
  await sleep(400);
  ok(!(await lines(A)).some((l) => l.includes('^[')), 'FT18-03 ⌘⌥I 没有作为 Meta 键发进终端（cat -v 没收到 ESC）');
  await press(optI);
  await until(() => ev(`document.querySelectorAll('.pane.bcast').length === 0`), 'broadcast off', 4000);
  await input(A, '\x03');
  await ev(`(async () => { __loom.app.settings.termOptionMeta = 'off'; (await import('/js/state.js')).saveSettings(); })()`);
  await ev(`__loom.term.closePane(${JSON.stringify('terminal:' + B)})`);
  await until(async () => (await tabLeaves()).length === 1, 'split closed');

  // ---------- FT18-02: font family ----------
  ok(await ev(`${pane(A)}.term.options.fontFamily.endsWith('"Symbols Nerd Font Mono", monospace')`), 'FT18-02 默认字体列表末尾带 Symbols Nerd Font Mono');
  await ev(`(async () => { (await import('/js/settings.js')).openSettings('terminal'); })()`);
  const setFont = (v) => ev(`(() => { const i = document.querySelector('[data-key="termFontFamily"]'); i.value = ${JSON.stringify(v)}; i.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await setFont('MesloLGS NF');
  ok(await ev(`__loom.app.settings.termFontFamily === '"MesloLGS NF"' && __loom.term.allPanes().filter((p) => p.term).every((p) => p.term.options.fontFamily.startsWith('"MesloLGS NF", "SF Mono"'))`), 'FT18-02 改字体：所有已打开终端立即用新字体，默认列表在后面兜底');
  ok(await ev(`!!document.querySelector('#set-term-fonts option[value="FiraCode Nerd Font"]')`), 'FT18-02 有常见 Nerd Font 选项');
  ok(await ev(`!!document.querySelector('[data-key="reset:termFontFamily"]')`), 'FT154-03 改过的字体行有「恢复默认」');
  await setFont('Menlo; color: red');
  ok(await ev(`__loom.app.settings.termFontFamily === '"MesloLGS NF"' && document.querySelector('[data-key="termFontFamily"]').value === '"MesloLGS NF"'`), 'FT18-02 不是字体名的输入被拒，保留原值');
  await setFont('');
  ok(await ev(`__loom.app.settings.termFontFamily === '' && ${pane(A)}.term.options.fontFamily.startsWith('"SF Mono"')`), 'FT18-02 清空回到默认');
  await ev(`(async () => { (await import('/js/settings.js')).closeSettings(); })()`);

  // ---------- FT38-03: ⌘= / ⌘- / ⌘0 and pinch ----------
  await ev(`${pane(A)}.focus()`);
  await until(() => ev(`document.activeElement === ${pane(A)}.term.textarea`), 'A focused');
  const sizes = () => ev(`[...new Set(__loom.term.allPanes().filter((p) => p.term).map((p) => p.term.options.fontSize))].join(',')`);
  const hint = () => ev(`(() => { const e = ${pane(A)}.hintEl; return e && !e.hidden ? e.textContent : ''; })()`);
  const KEY = { '=': ['Equal', 187], '-': ['Minus', 189], '0': ['Digit0', 48] };
  const cmd = (k) => press({ key: k, code: KEY[k][0], windowsVirtualKeyCode: KEY[k][1], modifiers: 4 });
  await sleep(400);
  const frames0 = await ev(`window.__resizeFrames`);
  const storedFont = await ev(`JSON.parse(localStorage.getItem('loom.settings')).termFont`);
  await cmd('='); await cmd('='); await cmd('=');
  ok((await sizes()) === '17', `FT38-03 ⌘= 三次：所有终端字号 17（${await sizes()}）`);
  ok((await hint()) === '字号 17（设置值 14）· ⌘0 还原', `FT38-03 窗格角落提示：${await hint()}`);
  const keyFrames = (await ev(`window.__resizeFrames`)) - frames0;
  ok(keyFrames >= 3, `FT38-03 每按一次立即 resize PTY（三次 ${keyFrames} 帧），shell 不会停在旧宽度`);
  ok(await ev(`__loom.app.settings.termFont === 14 && JSON.parse(localStorage.getItem('loom.settings')).termFont === ${JSON.stringify(storedFont) ?? 'undefined'}`), 'FT38-03 不写回设置');
  await cmd('-');
  ok((await sizes()) === '16', 'FT38-03 ⌘- 小一号');
  await cmd('0');
  ok((await sizes()) === '14' && (await hint()) === '字号 14（设置值）', 'FT38-03 ⌘0 回到设置值');
  for (let i = 0; i < 14; i++) await cmd('=');
  ok((await sizes()) === '24', 'FT38-03 上限 24');
  await cmd('0');
  const hostAt = await ev(`(() => { const r = ${pane(A)}.host.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', x: hostAt.x, y: hostAt.y, deltaX: 0, deltaY: -60, modifiers: 2 });
  await until(async () => (await sizes()) === '17', 'pinch (ctrl+wheel)', 3000);
  ok(true, 'FT38-03 触控板捏合（Chromium：ctrl+wheel）放大三号');
  await sleep(400);
  const pinch0 = await ev(`window.__resizeFrames`);
  // One step per animation frame or so, as a real pinch arrives.
  await ev(`(async () => { const host = ${pane(A)}.host; const g = (type, scale) => host.dispatchEvent(Object.assign(new Event(type, { cancelable: true }), { scale })); const tick = () => new Promise((r) => setTimeout(r, 30)); g('gesturestart', 1); for (let k = 1; k <= 10; k++) { g('gesturechange', 1 + k * 0.05); await tick(); if (k === 5) { await new Promise(r=>setTimeout(r,220)); window.__midPinchFrames = window.__resizeFrames; } } g('gesturechange', 0.5); await tick(); g('gestureend', 0.5); })()`);
  ok((await sizes()) === '10', `FT38-03 WebKit 捏合手势按比例、取整、下限 10（${await sizes()}）`);
  await sleep(600);
  ok(await ev(`window.__midPinchFrames`) === pinch0, 'FT38-03 手势尚未结束，即使事件间隔超过 debounce 也不发 PTY resize');
  const pinchFrames = (await ev(`window.__resizeFrames`)) - pinch0;
  ok(pinchFrames >= 1 && pinchFrames <= 2, `FT38-03 捏合 11 步只发 ${pinchFrames} 次 PTY resize（等手势停下）`);
  await cmd('0');
  ok((await sizes()) === '14', 'FT38-03 ⌘0 还原');
  await sleep(600); // the last pinch's held PTY resize goes out

  // ---------- TM-14: one existence check per hovered line, URLs at once ----------
  await input(A, 'clear; echo f1.go f2.go f3.go f4.go f5.go f6.go f7.go f8.go https://example.com/tm14; echo see https://example.com/two\r');
  await until(async () => (await lines(A)).some((l) => l.startsWith('see https://example.com/two')), 'link lines');
  const cellOf = (needle, start = 'f1.go') => ev(`(() => { const p = ${pane(A)}, b = p.term.buffer.active; for (let i = b.viewportY; i < b.viewportY + p.term.rows; i++) { const s = b.getLine(i).translateToString(true); const c = s.indexOf(${JSON.stringify(needle)}); if (s.startsWith(${JSON.stringify(start)}) && c >= 0) { const r = p.host.querySelector('.xterm-screen').getBoundingClientRect(); return { x: r.left + (c + 1.5) * r.width / p.term.cols, y: r.top + (i - b.viewportY + 0.5) * r.height / p.term.rows }; } } return null; })()`);
  const hovered = () => ev(`${pane(A)}.term._core.linkifier?.currentLink?.link?.text || null`);
  // From outside the terminal onto the cell, so xterm asks for that line's links afresh.
  const move = async (c) => page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: c.x, y: c.y, button: 'none' });
  const hover = async (needle) => { const c = await cellOf(needle); await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 5, y: 5, button: 'none' }); await sleep(50); await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: c.x, y: c.y, button: 'none' }); await sleep(30); await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: c.x + 1, y: c.y, button: 'none' }); };
  await ev(`window.__statReqs = []; window.__statDelay = 4000`);
  const t0 = Date.now();
  await hover('https://');
  await until(async () => (await hovered()) === 'https://example.com/tm14', 'URL link', 3000);
  ok(Date.now() - t0 < 3000, `TM-14 URL 下划线不等路径检查（${Date.now() - t0} ms，路径检查人为延迟 4000 ms）`);
  await until(async () => (await ev(`window.__statReqs.length`)) > 0, 'stat request');
  // Off to the next line (on a cell without a link) while the check is still
  // out; its late answer must not replace that line's own links.
  await move(await cellOf('see', 'see'));
  await sleep(4300);
  await move(await cellOf('example.com/two', 'see'));
  await until(async () => (await hovered()) === 'https://example.com/two', 'second line URL', 3000).catch(() => {});
  ok((await hovered()) === 'https://example.com/two', `TM-14 指针已移到下一行：迟到的路径结果不覆盖那一行的链接（${await hovered()}）`);
  await hover('f3.go');
  await until(async () => (await hovered()) === 'f3.go', 'path link', 5000);
  const reqs = await ev(`window.__statReqs`);
  ok(reqs.length === 1 && /\/api\/stats\?/.test(reqs[0]) && (reqs[0].match(/[?&]path=/g) || []).length === 8, `TM-14 一行 8 个路径只发 1 个请求（${reqs.length} 个：${reqs.map((u) => u.split('?')[0]).join(',')}）`);
  await ev(`window.__statDelay = 0`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 5, y: 5, button: 'none' });

  // ---------- TM-13: search count follows new output; ⌘G after the bar closes ----------
  await input(A, 'clear; echo NEEDLE-1\r');
  await until(async () => (await lines(A)).includes('NEEDLE-1'), 'needle 1');
  await ev(`${pane(A)}.focus(); window.loom.command('terminalSearch')`);
  await until(() => ev(`document.activeElement?.classList.contains('ts-input')`), 'search input');
  await page.send('Input.insertText', { text: 'NEEDLE' });
  // On logical lines, like the search addon: a match may cross a wrapped row.
  const occurrences = () => ev(`(() => { const b = ${pane(A)}.term.buffer.active; const out = []; for (let i = 0; i < b.length; i++) { const l = b.getLine(i); const t = l.translateToString(true); if (l.isWrapped && out.length) out[out.length - 1] += t; else out.push(t); } return out.reduce((n, t) => n + (t.match(/NEEDLE/g) || []).length, 0); })()`);
  const countText = () => ev(`document.querySelector('[data-term="${A}"] .ts-count')?.textContent || ''`);
  await until(async () => (await countText()).endsWith('/' + (await occurrences())), 'first count');
  await input(A, 'echo NEEDLE-2; echo NEEDLE-3\r');
  await until(async () => (await lines(A)).includes('NEEDLE-3'), 'needle 3');
  const n = await occurrences();
  await until(async () => (await countText()).endsWith('/' + n), 'count after new output', 3000).catch(() => {});
  ok((await countText()).endsWith('/' + n), `TM-13 搜索框开着时新输出的匹配计入（${await countText()}，缓冲里 ${n} 处）`);
  await press({ key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(() => ev(`document.activeElement === ${pane(A)}.term.textarea`), 'focus back in the terminal');
  const selRow = () => ev(`(() => { const t = ${pane(A)}.term; const p = t.getSelectionPosition(); return t.getSelection() === 'NEEDLE' && p ? p.start.y : -1; })()`);
  const g = (shift) => press({ key: 'g', code: 'KeyG', windowsVirtualKeyCode: 71, modifiers: 4 | (shift ? 8 : 0) });
  const r0 = await selRow();
  await g(false);
  const r1 = await selRow();
  ok(r1 >= 0 && r1 !== r0, `TM-13 关掉搜索框后 ⌘G 跳到下一处（行 ${r0} → ${r1}）`);
  await g(true);
  ok((await selRow()) === r0, 'TM-13 ⇧⌘G 回到上一处');
  ok(!(await lines(A)).some((l) => /\$ \S*g$/.test(l)), 'TM-13 ⌘G 没有输入到 shell');
  await ev(`${pane(A)}.term.blur()`);
  await ev(`${pane(A)}.focus()`);
  ok(!(await ev(`window.loom.command('browserFindNext')`)), 'TM-13 终端失去过焦点后 ⌘G 不再接着搜（⇧⌘G 还给 git 面板）');

  // ---------- FT60-05: more than the addon's 1000 matches ----------
  await input(A, "clear; seq -f 'STYLE_%g' 1 1500\r");
  await until(async () => (await lines(A)).includes('STYLE_1500'), 'seq 1500');
  await ev(`${pane(A)}.focus(); window.loom.command('terminalSearch')`);
  await until(() => ev(`document.activeElement?.classList.contains('ts-input')`), 'search input (FT60-05)');
  await ev(`document.activeElement.select()`);
  await page.send('Input.insertText', { text: 'STYLE_' });
  const many = await until(async () => { const t = await countText(); return /\/1000\+$/.test(t) && t; }, 'count at the limit');
  ok(/^(\?|\d+)\/1000\+$/.test(many), `FT60-05 超过 1000 处：计数标「1000+」，不在前 1000 处的序号是「?」：${many}`);
  await ev(`document.activeElement.select()`);
  await page.send('Input.insertText', { text: 'NO_SUCH_ZZZ' });
  await until(async () => (await countText()) === '无匹配', 'no match');
  ok(await ev(`document.querySelector('[data-term="${A}"] .ts-all')?.checkVisibility()`), 'FT60-05 无匹配时显示「在全部终端里搜」');
  await ev(`document.querySelector('[data-term="${A}"] .ts-all').click()`);
  await until(() => ev(`document.querySelector('.ts-global .ts-input')?.value === 'NO_SUCH_ZZZ'`), 'workspace search with the query');
  ok(!(await ev(`!!document.querySelector('[data-term="${A}"] .term-search')`)), 'FT60-05 点击后打开全部终端搜索并带上关键词，本终端的搜索框关闭');
  await press({ key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(() => ev(`!document.querySelector('.ts-global')`), 'workspace search closed');

  // ---------- FT13-03: 重新运行 ----------
  await input(A, 'clear\r');
  await input(A, 'echo RERUN-MARK\r');
  await until(async () => (await lines(A)).filter((l) => l === 'RERUN-MARK').length === 1, 'first run');
  await until(() => ev(`${pane(A)}.blocks.targets().some((r) => r.b.command === 'echo RERUN-MARK' && r.b.state === 'done')`), 'block done');
  const marks = async () => (await lines(A)).filter((l) => l === 'RERUN-MARK').length;
  const rerunMenu = async () => {
    await ev(`(() => { const p = ${pane(A)}; const r = p.blocks.targets().filter((x) => x.b.command === 'echo RERUN-MARK').pop(); p.menu(r.b.seq, 300, 300); })()`);
    await clickSel('.menu [role^="menuitem"][data-item-label="重新运行"]');
  };
  await rerunMenu();
  await until(async () => (await marks()) === 2, 'rerun at the prompt');
  ok(!(await dialog()), 'FT13-03 在提示符时「重新运行」直接执行，不确认');
  ok(await ev(`document.activeElement === ${pane(A)}.term.textarea`), 'FT13-03 重新运行后焦点在这个终端');
  await input(A, 'sleep 2\r');
  await until(() => ev(`${pane(A)}.blocks.targets().some((r) => r.b.command === 'sleep 2' && r.b.state === 'running')`), 'sleep running');
  await rerunMenu();
  const busy = await until(() => dialog(), 'busy dialog');
  ok(busy.title === '当前终端正在运行 sleep 2', `FT13-03 前台在跑时沿用常用命令的确认（${busy.title}）`);
  await until(() => ev(`!${pane(A)}.blocks.targets().some((r) => r.b.state === 'running')`), 'sleep ended while the dialog is open', 8000);
  await clickSel('#overlays .dialog footer button:nth-child(2)');
  await until(async () => (await marks()) === 3, 'sent after the program ended');
  await sleep(500);
  ok((await marks()) === 3, 'FT13-03 确认期间程序已结束：「仍然发送」只执行一次');
  await input(A, 'sleep 2\r');
  await until(() => ev(`${pane(A)}.blocks.targets().some((r) => r.b.command === 'sleep 2' && r.b.state === 'running')`), 'sleep running 2');
  await rerunMenu();
  await until(() => dialog(), 'busy dialog 2');
  await clickSel('#overlays .dialog footer button:nth-child(1)');
  await until(() => ev(`!${pane(A)}.blocks.targets().some((r) => r.b.state === 'running')`), 'sleep 2 ended', 8000);
  await sleep(500);
  ok((await marks()) === 3, 'FT13-03 取消后什么都没发');
  // The terminal ends while the dialog is open: 「仍然发送」 types nothing anywhere.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(C)})`);
  await until(() => ev(`${pane(C)}?.opened && ${pane(C)}.term.buffer.active.getLine(0)?.translateToString(true).length > 0`), 'C prompt');
  await input(C, 'echo C-MARK\r');
  await until(() => ev(`${pane(C)}.blocks.targets().some((r) => r.b.command === 'echo C-MARK' && r.b.state === 'done')`), 'C block');
  await input(C, 'sleep 30\r');
  await until(() => ev(`${pane(C)}.blocks.targets().some((r) => r.b.command === 'sleep 30' && r.b.state === 'running')`), 'C sleep');
  await ev(`(() => { const p = ${pane(C)}; const r = p.blocks.targets().find((x) => x.b.command === 'echo C-MARK'); p.menu(r.b.seq, 300, 300); })()`);
  await clickSel('.menu [role^="menuitem"][data-item-label="重新运行"]');
  await until(() => dialog(), 'C busy dialog');
  await input(C, '\x03');
  await until(() => ev(`!${pane(C)}.blocks.targets().some((r) => r.b.state === 'running')`), 'C sleep interrupted');
  await input(C, 'exit\r');
  await until(() => ev(`${pane(C)}?.info?.alive === false || !${pane(C)}`), 'C ended', 10000);
  await ev(`window.__toasts = []; new MutationObserver(() => { for (const t of document.querySelectorAll('.toast')) window.__toasts.push(t.textContent); }).observe(document.body, { subtree: true, childList: true })`);
  await clickSel('#overlays .dialog footer button:nth-child(2)');
  await until(() => ev(`window.__toasts.some((t) => t.includes('这个终端已退出，命令没有发送'))`), 'ended toast', 4000);
  ok(true, 'FT13-03 确认期间终端已退出：「仍然发送」什么都不发，并说明原因');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A)})`);
  await ev(`${pane(A)}.focus()`);

  // ---------- FT126-01 / D80: handing the user's own failures to an Agent ----------
  const settings = await api('PUT', '/api/automation/settings', { failureFeedback: true });
  ok(settings.failureFeedback === true, 'FT126-01 「失败自动回传」打开');
  // The page reads the switch at start; the old document answers until it unloads.
  await ev(`window.__beforeReload = 1`);
  await page.send('Page.reload');
  await until(() => ev(`!window.__beforeReload && document.documentElement.dataset.ready === '1' && !!window.__loom?.term.paneOf(${JSON.stringify(A)})`), 'reloaded', 30000);
  // Merge with palette-ia (addSettingsSection): the switches still sit in 设置 › 自动化.
  await ev(`(async () => { (await import('/js/settings.js')).openSettings('automation'); })()`);
  await until(() => ev(`document.querySelector('.switch[data-key="failureFeedback"]')?.getAttribute('aria-checked') === 'true' && !!document.querySelector('.switch[data-key="crossReview"]')`), 'automation switches in settings', 8000);
  ok(true, 'FT126-01 设置 › 自动化 里有「失败自动回传」，显示为开');
  await ev(`(async () => { (await import('/js/settings.js')).closeSettings(); })()`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A)})`);
  const notices0 = (await api('GET', '/api/automation/settings')).notices?.length || 0;
  await input(A, 'sleep 8; echo HANDOFF-OUT; false\r');
  await until(() => ev(`${pane(A)}.blocks.targets().some((r) => r.b.command === 'sleep 8; echo HANDOFF-OUT; false' && r.b.state === 'running')`), 'handoff block running');
  const hseq = await ev(`[...${pane(A)}.blocks.recs.values()].find((r) => r.b.command === 'sleep 8; echo HANDOFF-OUT; false').b.seq`);
  await ev(`${pane(A)}.menu(${hseq}, 300, 300)`);
  await clickSel('.menu [role^="menuitem"][data-item-label="失败时交给 Agent"]');
  await until(async () => (await api('GET', `/api/automation/handoff?terminal=${A}`)).blocks?.includes(hseq), 'block handed off');
  ok(true, 'FT126-01 命令块菜单「失败时交给 Agent」交给 Argo');
  await ev(`${pane(A)}.menu(${hseq}, 300, 300)`);
  ok(await until(() => ev(`document.querySelector('.menu [data-item-label="失败时交给 Agent"]')?.getAttribute('aria-checked') === 'true'`), 'checked'), 'FT126-01 再打开菜单时显示已勾选');
  await clickSel('.menu [role^="menuitem"][data-item-label="这个终端的失败都交给 Agent"]');
  await until(async () => (await api('GET', `/api/automation/handoff?terminal=${A}`)).all === true, 'terminal handed off');
  ok(true, 'FT126-01 「这个终端的失败都交给 Agent」交给 Argo');
  await until(() => ev(`[...${pane(A)}.blocks.recs.values()].find((r) => r.b.seq === ${hseq}).b.state === 'done'`), 'handoff block failed', 15000);
  await sleep(800);
  ok(((await api('GET', '/api/automation/settings')).notices?.length || 0) === notices0, 'FT126-01 没有负责 Agent 时不产生通知（不弹 toast）');
  ok(!(await api('GET', `/api/automation/handoff?terminal=${A}`)).blocks?.includes(hseq), 'FT126-01 单条交接用过一次就清掉');
  await api('PUT', '/api/automation/handoff', { terminal: A, on: false });
  // BG184-01: the command ends while its menu is open; the click follows the real result.
  await ev(`window.__bgToasts = []; new MutationObserver(() => { for (const t of document.querySelectorAll('.toast')) if (!window.__bgToasts.includes(t.textContent)) window.__bgToasts.push(t.textContent); }).observe(document.body, { subtree: true, childList: true, characterData: true })`);
  const endsWhileOpen = async (command) => {
    await input(A, command + '\r');
    await until(() => ev(`[...${pane(A)}.blocks.recs.values()].some((r) => r.b.command === ${JSON.stringify(command)} && r.b.state === 'running')`), 'running ' + command);
    const seq = await ev(`[...${pane(A)}.blocks.recs.values()].find((r) => r.b.command === ${JSON.stringify(command)}).b.seq`);
    await ev(`${pane(A)}.menu(${seq}, 300, 300)`);
    await until(() => ev(`!!document.querySelector('.menu [data-item-label="失败时交给 Agent"]')`), 'menu open');
    await until(() => ev(`[...${pane(A)}.blocks.recs.values()].find((r) => r.b.seq === ${seq}).b.state === 'done'`), 'ended with the menu open', 10000);
    await sleep(500); // the failure event reaches loomd's automation
    await ev(`document.querySelector('.menu [data-item-label="失败时交给 Agent"]').click()`);
    return seq;
  };
  const okSeq = await endsWhileOpen('sleep 1; true');
  await until(() => ev(`window.__bgToasts.includes('这条命令已经成功结束，不需要交给 Agent')`), 'success toast');
  ok(!(await api('GET', `/api/automation/handoff?terminal=${A}`)).blocks?.includes(okSeq), 'BG184-01 菜单开着时命令成功结束：提示不需要，什么都不记');
  const badSeq = await endsWhileOpen('sleep 1; echo LATE-FAIL; false');
  await until(() => ev(`window.__bgToasts.some((t) => t.startsWith('这条命令已经失败，但这个分支没有唯一的负责 Agent'))`), 'failed toast');
  ok(!(await api('GET', `/api/automation/handoff?terminal=${A}`)).blocks?.includes(badSeq), 'BG184-01 菜单开着时命令失败：按已失败处理（这里没有负责 Agent，提示用「发给 Agent」），不留下等不到的记录');
  // BG208-01: it failed without any output: nothing to hand off, said as such, nothing recorded.
  const silentSeq = await endsWhileOpen('sleep 1; false');
  await until(() => ev(`window.__bgToasts.some((t) => t.startsWith('这条命令没有可交出的内容（') && t.includes('没有输出片段'))`), 'nothing-to-send toast');
  ok(!(await api('GET', `/api/automation/handoff?terminal=${A}`)).blocks?.includes(silentSeq), 'BG208-01 没有输出的失败：提示没有可交出的内容（带原因），不占登记格');
  ok(((await api('GET', '/api/automation/settings')).notices?.length || 0) === notices0, 'BG208-01 自己终端里没有输出的失败也不产生通知');
  await api('PUT', '/api/automation/settings', { failureFeedback: false });

  // ---------- FT18-04: the top of a full scrollback ----------
  const topNote = () => ev(`${pane(A)}.topNote.checkVisibility()`);
  await ev(`${pane(A)}.term.scrollToTop()`);
  await sleep(200);
  ok(!(await topNote()), 'FT18-04 回看没满时翻到顶不提示');
  await input(A, 'seq 1 6000\r');
  await until(async () => (await lines(A)).includes('6000'), 'seq 6000');
  await prompted(A, 'SEQ6000-DONE');
  await ev(`${pane(A)}.term.scrollToTop()`);
  await until(() => topNote(), 'top note');
  ok(true, 'FT18-04 回看满了（5000 行）翻到最早处：顶部提示更早的输出已不在终端里');
  await shot('18-04-top-note');
  await clickSel(`[data-term="${A}"] .term-topnote`);
  await until(() => ev(`!!document.querySelector('.ts-global')`), 'workspace search');
  ok(true, 'FT18-04 点提示打开「在全部终端中搜索」');
  await press({ key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(() => ev(`!document.querySelector('.ts-global')`), 'workspace search closed');
  await ev(`${pane(A)}.term.scrollToBottom()`);
  await until(async () => !(await topNote()), 'top note hidden');

  // ---------- FT60-01: a command whose output start scrolled out ----------
  const toastLog = `(() => { if (!window.__toastSeen) { window.__toastSeen = []; new MutationObserver(() => { for (const t of document.querySelectorAll('.toast')) if (!window.__toastSeen.includes(t.textContent)) window.__toastSeen.push(t.textContent); }).observe(document.body, { subtree: true, childList: true, characterData: true }); } })()`;
  await ev(toastLog);
  const seqBlock = `[...${pane(A)}.blocks.recs.values()].filter((x) => x.b.command === 'seq 1 6000').pop()`;
  ok(await ev(`(() => { const r = ${seqBlock}; return r.b.state === 'done' && (!r.marks.start || r.marks.start.marker.isDisposed) && !!r.marks.end && !r.marks.end.marker.isDisposed; })()`), 'FT60-01 seq 1 6000：开头已滚出缓冲，结尾还在');
  // Its bar scrolled out with the start: the palette entry is the way in
  // (on the selected block, else the newest; the SEQ6000-DONE echo came after it).
  await ev(`window.__copied = []; window.__toastSeen = []`);
  await ev(`${pane(A)}.focus(); ${pane(A)}.blocks.select(${seqBlock}.b.seq)`);
  ok(await ev(`window.loom.command('copyCommandOutput')`), 'FT60-01 命令面板「复制命令输出」可用');
  const copied = await until(() => ev(`window.__copied[0]`), 'copied');
  const kept = copied.split('\n');
  ok(kept.at(-1) === '6000' && Number(kept[0]) > 1 && kept.every((l, i) => i === 0 || Number(l) === Number(kept[i - 1]) + 1), `FT60-01 复制了缓冲里还在的部分（${kept[0]}…${kept.at(-1)}，${kept.length} 行，连续）`);
  await until(() => ev(`window.__toastSeen.includes('开头已不在终端里，复制了剩下的 ${kept.length} 行')`), 'partial toast');
  ok(true, `FT60-01 toast：开头已不在终端里，复制了剩下的 ${kept.length} 行`);
  // Still running: from the top of the buffer to the cursor.
  await input(A, 'seq 1 6000; echo RUN-TAIL; sleep 30\r');
  await until(async () => (await lines(A)).includes('RUN-TAIL'), 'run tail');
  await until(() => ev(`[...${pane(A)}.blocks.recs.values()].some((x) => x.b.command === 'seq 1 6000; echo RUN-TAIL; sleep 30' && x.b.state === 'running')`), 'running block');
  await ev(`window.__copied = []; window.__toastSeen = []; ${pane(A)}.blocks.clearSelection()`); // the newest command: the running one
  await ev(`window.loom.command('copyCommandOutput')`);
  const running = await until(() => ev(`window.__copied[0]`), 'copied running');
  ok(await ev(`${pane(A)}.blocks.current().b.state === 'running'`), 'FT60-01 复制时命令仍在运行');
  ok(running.endsWith('6000\nRUN-TAIL') && !running.startsWith('1\n') && (await ev(`window.__toastSeen.some((t) => t.startsWith('开头已不在终端里'))`)), 'FT60-01 运行中的命令：从缓冲顶到光标，开头标为已丢失');
  await input(A, '\x03');
  await until(() => ev(`[...${pane(A)}.blocks.recs.values()].every((x) => x.b.state !== 'running')`), 'sleep done', 10000);
  // Its end is gone too (the next 6000 lines pushed it out): the old refusal stays.
  ok(await ev(`(() => { const r = [...${pane(A)}.blocks.recs.values()].find((x) => x.b.command === 'seq 1 6000'); return !r.marks.end || r.marks.end.marker.isDisposed; })()`), 'FT60-01 第一条 seq 的结尾也滚出去了');
  await ev(`window.__copied = []; window.__toastSeen = []`);
  await ev(`(() => { const p = ${pane(A)}; const r = [...p.blocks.recs.values()].find((x) => x.b.command === 'seq 1 6000'); p.menu(r.b.seq, 300, 300); })()`);
  await clickSel(`.menu [role^="menuitem"][data-item-label="复制输出"]`);
  // A warning toast carries its own buttons (「展开」), so match the message.
  await until(() => ev(`window.__toastSeen.some((t) => t.startsWith('这条命令的输出已不在终端缓冲里'))`), 'refusal toast');
  ok(await ev(`window.__copied.length === 0`), 'FT60-01 结尾也不在了：保持原提示，什么都不复制');
  await input(A, 'clear\r');
  await prompted(A, 'R3-DONE');

  // ---------- FT60-06: copy / save all output of a full buffer ----------
  await ev(`window.__copied = []; window.__toastSeen = []; window.__blobs = []`);
  await input(A, 'seq 1 6000\r');
  await prompted(A, 'FULL-AGAIN');
  const paneMenu = async (label) => {
    const c = await ev(`(() => { const b = ${pane(A)}.host.getBoundingClientRect(); return { x: b.left + 60, y: b.top + 60 }; })()`);
    for (const t of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type: t, x: c.x, y: c.y, button: 'right', buttons: t === 'mousePressed' ? 2 : 0, clickCount: 1 });
    await clickSel(`.menu [role^="menuitem"][data-item-label="${label}"]`);
  };
  await paneMenu('复制全部输出');
  const all = await until(() => ev(`window.__copied[0]`), 'copied all');
  const left = all.split('\n').length;
  await until(() => ev(`window.__toastSeen.some((t) => t.startsWith('已复制，仅含最近 ${left} 行，更早的已不在终端里'))`), 'cut toast on copy');
  ok(!all.startsWith('1\n'), `FT60-06 缓冲满了：复制全部输出的提示说明只含最近 ${left} 行`);
  await paneMenu('保存输出为文件…');
  const file = await until(() => ev(`window.__blobs[0]?.text()`), 'saved blob');
  ok(file.startsWith(`[仅含最近 ${left} 行，更早的已不在终端里]\n`), 'FT60-06 保存的文件首行写明只含最近 N 行：' + file.split('\n')[0]);
  await until(() => ev(`window.__toastSeen.some((t) => t.includes('仅含最近 ${left} 行'))`), 'cut toast on save');
  await ev(`window.__blobs = []; window.__toastSeen = []`);
  await ev(`(() => { const p = ${pane(A)}; const r = [...p.blocks.recs.values()].filter((x) => x.b.command === 'seq 1 6000').pop(); p.menu(r.b.seq, 300, 300); })()`);
  await clickSel(`.menu [role^="menuitem"][data-item-label="保存这条命令的输出…"]`);
  const one = await until(() => ev(`window.__blobs[0]?.text()`), 'block blob');
  ok(/^\[开头已不在终端里，只有最后 \d+ 行\]\n/.test(one) && one.endsWith('\n6000'), 'FT60-06 命令块菜单「保存这条命令的输出…」：开头滚出时首行说明 ' + one.split('\n')[0]);
  // The question for a very long copy can come now (scrollback 2 万 > 10000 lines).
  await ev(`${pane(A)}.term.options.scrollback = 20000; window.__copied = []`);
  await input(A, 'seq 1 12000\r');
  await prompted(A, 'LONG-DONE');
  await paneMenu('复制全部输出');
  const q = await until(() => ev(`document.querySelector('#overlays .dialog')?.textContent || null`), 'long output question');
  ok(q.includes('输出很长') && /共 1\d{4} 行/.test(q), 'FT60-06 超过 1 万行时复制先确认（回看 2 万行时能弹出）');
  await clickSel('#overlays .dialog footer button:nth-child(1)');
  await sleep(200);
  ok(await ev(`window.__copied.length === 0`), 'FT60-06 取消后什么都不复制');
  await ev(`${pane(A)}.term.options.scrollback = __loom.app.settings.termScrollback`);
  await input(A, 'clear\r');
  await prompted(A, 'R11-DONE');

  // ---------- TM-06: WebGL budget ----------
  const wgl = () => ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal' && p.webgl).length`);
  ok(await ev(`${pane(A)}.webgl`), 'TM-06 这个 Chromium 有 WebGL：终端用 WebGL 渲染');
  for (const id of ids.slice(1)) {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
    await until(() => ev(`!!${pane(id)}?.opened && ${pane(id)}.webgl`), 'terminal shown with WebGL ' + id);
    await sleep(60);
    const n = await wgl();
    if (n > 12) ok(false, `TM-06 WebGL 上下文超过 12：${n}`);
  }
  await sleep(1500); // a context the browser takes is reported asynchronously
  const shown12 = ids.slice(-12);
  ok((await wgl()) === 12, `TM-06 ${TERMINALS} 个终端轮流显示后只有 12 个 WebGL 上下文（${await wgl()}）`);
  ok(await ev(`${JSON.stringify(shown12)}.every((id) => __loom.term.paneOf(id).webgl)`), 'TM-06 最近显示的 12 个是 WebGL');
  ok(!(await ev(`${pane(A)}.webgl`)) && !(await ev(`${pane(ids[1])}.webgl`)), 'TM-06 最久未显示的退回 DOM 渲染器（主动释放）');
  ok((await counter('terminal.webglLost')) === lost0, `TM-06 浏览器没有收回任何上下文（terminal.webglLost +${(await counter('terminal.webglLost')) - lost0}）`);
  ok(await ev(`!${pane(ids[1])}.host.querySelector('.xterm-decoration-overview-ruler')`), 'TM-11 没有失败命令的终端不开 ruler');

  const frames = [];
  page.on('Page.screencastFrame', (p) => { frames.push(Buffer.from(p.data, 'base64')); page.send('Page.screencastFrameAck', { sessionId: p.sessionId }).catch(() => {}); });
  await page.send('Page.startScreencast', { format: 'png', everyNthFrame: 1 });
  await sleep(400);
  const att0 = await counter('terminal.webglAttached');
  frames.length = 0;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A)})`);
  await until(() => ev(`${pane(A)}.webgl`), 'A gets WebGL back', 8000);
  await sleep(600);
  await page.send('Page.stopScreencast');
  ok((await counter('terminal.webglAttached')) === att0 + 1, 'TM-06 切回久未显示的终端补挂一次 WebGL（terminal.webglAttached +1）');
  ok((await wgl()) === 12, 'TM-06 补挂后仍是 12 个（释放了最久未显示的那个）');
  ok(!(await ev(`${pane(ids[6])}.webgl`)) && (await ev(`${pane(ids[7])}.webgl`)), 'TM-06 被释放的是最久未显示的那个');
  // The pane shows the last lines of `cat -v` output; frames before the switch show another pane.
  const rect = await ev(`(() => { const b = ${pane(A)}.host.getBoundingClientRect(); return { x: Math.round(b.x) + 2, y: Math.round(b.y) + 2, w: Math.round(b.width / 2), h: 60 }; })()`);
  const ink = frames.map((f) => inkPixels(readPng(f), rect));
  ok(frames.length >= 2, `录到 ${frames.length} 帧`);
  ok(ink.every((n) => n > 20), `TM-06 换回 WebGL 的过程中每一帧终端区域都有文字（各帧文字像素：${ink.join(',')}）`);
  await shot('06-webgl-back');
  // The empty frame showed on the first switch back only (DOM renderer taken
  // over while hidden); later rounds guard the steady state.
  for (let round = 2; round <= 3; round++) {
    for (const id of ids.slice(-12)) {
      await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
      await until(() => ev(`${pane(id)}.webgl`), 'shown with WebGL ' + id);
      await sleep(40);
    }
    await until(() => ev(`!${pane(A)}.webgl`), 'A gave its context back');
    frames.length = 0;
    await page.send('Page.startScreencast', { format: 'png', everyNthFrame: 1 });
    await sleep(300);
    frames.length = 0;
    await ev(`__loom.term.focusTerminal(${JSON.stringify(A)})`);
    await until(() => ev(`${pane(A)}.webgl`), 'A gets WebGL back ' + round, 8000);
    await sleep(500);
    await page.send('Page.stopScreencast');
    const inks = frames.map((f) => inkPixels(readPng(f), rect));
    ok(inks.length >= 2 && inks.every((n) => n > 20), `TM-06 第 ${round} 轮切回：每一帧都有文字（${inks.join(',')}）`);
  }
  ok((await counter('terminal.webglLost')) === lost0, 'TM-06 全程 terminal.webglLost 为 0');

  // ---------- FT69-01/02 in a plain shell ----------
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A)})`);
  await input(A, `printf '  中文结论：缓存命中率偏低   \\n  第二行 foo，bar\\n'\r`);
  await until(async () => (await lines(A)).includes('  第二行 foo，bar'), 'Chinese rows');
  const zh = await ev(`(() => { const t = ${pane(A)}.term, b = t.buffer.active; t.scrollToBottom();
    let row = -1; for (let y = b.length - 1; y >= 0; y--) if (b.getLine(y).translateToString(true).startsWith('  中文结论')) { row = y; break; }
    const r = ${pane(A)}.host.querySelector('.xterm-screen').getBoundingClientRect(), w = r.width / t.cols, h = r.height / t.rows;
    return { row, x: r.left + (2 + 2 * 5 + 0.5) * w, y: r.top + (row - b.viewportY + 0.5) * h, ascii: r.left + (10 + 0.5) * w, y2: r.top + (row + 1 - b.viewportY + 0.5) * h }; })()`);
  const dbl = async (x, y) => {
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y, button: 'none' });
    for (const n of [1, 2]) {
      await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', buttons: 1, clickCount: n });
      await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', buttons: 0, clickCount: n });
    }
    return ev(`${pane(A)}.term.getSelection()`);
  };
  const zhWord = await dbl(zh.x, zh.y);
  ok(zhWord.length >= 1 && zhWord.length <= 3 && '缓存命中率偏低'.includes(zhWord), `FT69-01 普通终端双击中文选中一个词：「${zhWord}」`);
  const asciiWord = await dbl(zh.ascii, zh.y2);
  ok(asciiWord === 'foo', `FT69-01 中文逗号也是分隔符：双击 foo 停在「，」前：「${asciiWord}」`);
  await ev(`${pane(A)}.term.selectLines(${zh.row}, ${zh.row + 1})`);
  const shellCopy = await ev(`(() => { const dt = new DataTransfer(); ${pane(A)}.term.textarea.dispatchEvent(new ClipboardEvent('copy', { clipboardData: dt, bubbles: true, cancelable: true })); return dt.getData('text/plain'); })()`);
  ok(shellCopy === '  中文结论：缓存命中率偏低   \n  第二行 foo，bar', 'FT69-02 普通 shell 复制多行保持原样：' + JSON.stringify(shellCopy));
  await ev(`${pane(A)}.term.clearSelection(); true`);
  // FT69-04: 「选中后自动复制」, off by default; on, a mouse selection is copied on release.
  await ev(`window.__copied = []; window.__toastSeen = window.__toastSeen || []`);
  const drag = async () => {
    const c = await ev(`(() => { const t = ${pane(A)}.term, b = t.buffer.active, r = ${pane(A)}.host.querySelector('.xterm-screen').getBoundingClientRect(), w = r.width / t.cols, h = r.height / t.rows;
      return { x0: r.left + 2.5 * w, x1: r.left + 9.5 * w, y: r.top + (${zh.row} + 1 - b.viewportY + 0.5) * h }; })()`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: c.x0, y: c.y, button: 'none' });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: c.x0, y: c.y, button: 'left', buttons: 1, clickCount: 1 });
    for (let i = 1; i <= 4; i++) await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: c.x0 + (c.x1 - c.x0) * i / 4, y: c.y, button: 'left', buttons: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: c.x1, y: c.y, button: 'left', buttons: 0, clickCount: 1 });
    await sleep(150);
  };
  await drag();
  ok(await ev(`${pane(A)}.term.hasSelection() && window.__copied.length === 0`), 'FT69-04 默认关：拖选不写剪贴板');
  await ev(`(async () => { (await import('/js/settings.js')).openSettings('terminal'); })()`);
  await until(() => ev(`(() => { const b = document.querySelector('[role=switch][data-key="termCopyOnSelect"]'); if (b?.getAttribute('aria-checked') === 'false') b.click(); return __loom.app.settings.termCopyOnSelect === true; })()`), 'copy on select on', 5000);
  await press({ key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await sleep(300);
  await ev(`window.__toastAdds = []; new MutationObserver((ms) => { for (const m of ms) for (const n of m.addedNodes) if (n.classList?.contains('toast')) window.__toastAdds.push(n.textContent); }).observe(document.body, { subtree: true, childList: true }); true`);
  await drag();
  const sel1 = await ev(`${pane(A)}.term.getSelection()`);
  ok(sel1.length > 0 && (await ev(`window.__copied.at(-1)`)) === sel1, `FT69-04 打开后松开鼠标即复制选区：「${sel1}」`);
  // The same text on screen is reused by the toast layer: wait for it to go first.
  await until(() => ev(`![...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已复制选中内容'))`), 'first toast gone', 15000);
  await drag();
  ok((await ev(`window.__copied.length`)) === 2 && (await ev(`window.__toastAdds.filter((t) => t.startsWith('已复制选中内容')).length`)) === 1, 'FT69-04 每次都复制，提示只出现第一次');
  await ev(`__loom.app.settings.termCopyOnSelect = false; ${pane(A)}.term.clearSelection(); window.__copied = []; true`);

  // ---------- FT124-03: credentials covered while presenting ----------
  const present = (on) => ev(`(() => { window.loomNative = { ...(window.loomNative || {}), presentation: ${on} }; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'presentation', on: ${on} } })); return true; })()`);
  await input(A, "clear; echo 'export ARK_API_KEY=abcd1234'; seq 1 80\r");
  await until(async () => (await lines(A)).includes('80'), 'secret scrolled into the scrollback');
  const covers = () => ev(`[...${pane(A)}.host.querySelectorAll('.term-mask')].map((e) => e.textContent)`);
  ok((await covers()).length === 0, 'FT124-03 不在演示中：不遮');
  // What each cover hides, read back from the buffer, and what it shows on
  // screen (null when scrolled off). The prompt shows this run's mkdtemp dir,
  // which D79 masks when its random suffix mixes case and digits, so the
  // checks name the covered value instead of counting covers.
  const hidden = () => ev(`(() => { const p = ${pane(A)}; const b = p.term.buffer.active;
    return [...p.mask.decos].map((d) => ({ under: b.getLine(d.marker.line)?.translateToString(true, d.options.x, d.options.x + d.options.width),
      shown: d.element?.style.display === 'block' ? d.element.textContent : null })); })()`);
  const over = async (value) => (await hidden()).filter((h) => h.under === value);
  await present(true);
  await until(async () => (await over('abcd1234')).length === 1, 'the scrollback secret is covered', 5000);
  await input(A, "echo 'curl -H \"Authorization: Bearer x.y-zz\" https://bam'\r");
  await until(async () => (await over('x.y-zz')).length >= 2, 'new output covered', 5000);
  await ev(`${pane(A)}.term.scrollToBottom()`);
  const bearer = async () => {
    const all = await hidden(), shown = all.filter((h) => h.under === 'x.y-zz').map((h) => h.shown);
    return { shown, ok: shown.length >= 2 && shown.every((t) => t === '••••••') && !all.some((h) => h.under?.includes('Bearer')) };
  };
  await until(async () => (await bearer()).ok, 'Bearer token covered, prefix visible', 5000);
  const seen = await bearer();
  ok(seen.ok, `FT124-03 演示中新输出里的 Authorization 值盖成「••••」，Bearer 前缀不盖：${JSON.stringify(seen.shown)}`);
  // BG270-01: loomd's answer held back; every frame that draws the new line already has its cover.
  await ev(`(async () => { const { apiFor } = await import('/js/api.js'); const p = ${pane(A)}; const hostApi = apiFor(p.hostID); const real = hostApi.redactSpans; window.__release = () => { hostApi.redactSpans = real; for (const f of held.splice(0)) f(); };
    const held = []; hostApi.redactSpans = (l) => new Promise((r) => held.push(() => r(real.call(hostApi, l))));
    window.__frames = { seen: 0, bare: 0 };
    window.__onr = p.term.onRender(() => { const b = p.term.buffer.active; let at = -1;
      for (let y = b.baseY; y < b.length; y++) if (b.getLine(y)?.translateToString(true).startsWith('TOKEN=hold5678')) at = y;
      if (at < 0) return; window.__frames.seen++; if (![...p.mask.decos].some((d) => d.marker.line === at)) window.__frames.bare++; });
    return true; })()`);
  await input(A, 'echo TOKEN=hold5678\r');
  await until(() => ev(`window.__frames.seen >= 1`), 'the new line drawn', 5000);
  await sleep(300);
  const drawn = await ev(`window.__frames`);
  ok(drawn.bare === 0, `BG270-01 Argo 还没回答时，新输出里的密钥行一画出来就已盖住（${drawn.seen} 帧，裸露 ${drawn.bare} 帧）`);
  await ev(`window.__onr.dispose(); window.__release(); true`);
  await until(() => ev(`[...${pane(A)}.mask.decos].some((d) => d.text?.startsWith('TOKEN=hold5678') && !d.rough)`), 'narrowed to the value', 5000);
  ok(true, 'BG270-01 Argo 回答后换成只盖值的精确遮挡');
  await ev(`${pane(A)}.term.scrollLines(-${await ev(`${pane(A)}.term.buffer.active.baseY`)})`);
  await sleep(150);
  ok((await covers()).includes('••••••••'), 'FT124-03 回滚区里开始演示前的 ARK_API_KEY 值也盖住（8 格）');
  ok((await text(A)).includes('ARK_API_KEY=abcd1234'), 'FT124-03 缓冲区内容不变（复制、发给 Agent 仍是原文）');
  await present(false);
  await until(async () => (await covers()).length === 0 && (await ev(`${pane(A)}.mask.decos.size`)) === 0, 'covers gone', 3000);
  ok(true, 'FT124-03 退出演示立即恢复显示');
  await ev(`${pane(A)}.term.scrollToBottom()`);

  // ---------- FT60-03: the page fell behind; ptyd sends a gap and a new replay ----------
  const vp = (id) => ev(`(() => { const b = ${pane(id)}.term.buffer.active; return { y: b.viewportY, base: b.baseY, top: b.getLine(b.viewportY).translateToString(true) }; })()`);
  const fallBehind = async (marker, readBack) => {
    const gaps0 = await ev(`${pane(A)}.flow.stats.gaps`);
    await ev(`window.__heldAcks = []; window.__holdAcks = true`);
    await input(A, `seq 1 300000; echo ${marker}\r`); // ~2 MB, past 480 KiB unacked + the 1 MiB buffer
    await sleep(8000); // ptyd holds the PTY at most 5 s, then reads on into its buffer
    if (readBack) await ev(`${pane(A)}.term.scrollLines(-200)`);
    const before = await vp(A);
    await ev(`window.__holdAcks = false; for (const [ws, d] of window.__heldAcks) ws.send(d); true`);
    await until(async () => (await ev(`${pane(A)}.flow.stats.gaps > ${gaps0} && !${pane(A)}.syncing`)) && (await lines(A)).includes(marker), 'gap and replay ' + marker, 30000);
    await sleep(100);
    return { before, after: await vp(A), note: await ev(`(() => { const p = ${pane(A)}, n = p.linkCurrent, c = [p.linkChip, ...document.querySelectorAll('.tab-link-state')].find((e) => e.checkVisibility()); return { kind: n?.kind, title: n?.title, shown: c?.textContent, live: p.blocks.live.textContent }; })()`) };
  };
  const g1 = await fallBehind('GAP-ONE', false);
  ok(g1.note.kind === 'resync' && g1.note.shown === '已重新同步' && /^终端没跟上，跳过了 \d+(\.\d MB| KB) 输出，已重新同步$/.test(g1.note.title) && g1.note.live === g1.note.title,
    `FT60-03 重放后在链接状态位置显示「已重新同步」，悬停/读屏说明跳过了多少：${JSON.stringify(g1.note)}`);
  ok(g1.after.y === g1.after.base, `FT60-03 原本在底部：重放后仍在底部（${JSON.stringify(g1.after)}）`);
  const g2 = await fallBehind('GAP-TWO', true);
  ok(g2.before.y < g2.before.base && g2.after.y === 0 && Number(g2.after.top) > Number(g2.before.top),
    `FT60-03 往上翻看时：停在重放的第一行（跳过之后最早的输出 ${g2.after.top}，原来看的是 ${g2.before.top}），不跳到底`);
  await shot('ft60-03-resync');
  await until(() => ev(`!${pane(A)}.linkCurrent`), 'resync marker leaves after 10 s', 13000);
  ok(true, 'FT60-03 10 秒后标记消失');
  await ev(`${pane(A)}.term.scrollToBottom(); true`);

  // ---------- EX1-06: a long command in a plain shell ends out of sight ----------
  // Last, as it waits 31 s of real ptyd time. The Mac shell's bridge is a
  // recorder from here on (native mode is read per call).
  await ev(`window.__sig = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => { if (m.type === 'terminalSignal') window.__sig.push(m); } } } }; true`);
  const [OK1, BAD] = ids.slice(-2);
  const tabEl = (id) => `document.querySelector('.tab[data-tab="' + __loom.term.tabOfPane(${pane(id)}.key).id + '"]')`;
  await input(OK1, 'sleep 31; true\r');
  await input(BAD, 'sleep 31; false\r');
  await input(A, 'sleep 31\r'); // the one on screen
  const longDone = (id) => ev(`[...${pane(id)}.blocks.recs.values()].some((r) => r.b.command?.startsWith('sleep 31') && r.b.state === 'done' && r.b.durationMs >= 30000)`);
  for (const id of [OK1, BAD, A]) await until(() => longDone(id), 'long command done ' + id, 60000);
  await sleep(200);
  const news = await ev(`[${[OK1, BAD, A].map((id) => tabEl(id)).join(',')}].map((t) => [t.className, t.getAttribute('aria-label'), getComputedStyle(t).getPropertyValue('--tab-news').trim(), !!t.querySelector('.bell')])`);
  const tok = await ev(`['--status-ok', '--status-bad'].map((v) => getComputedStyle(document.documentElement).getPropertyValue(v).trim())`);
  ok(news[0][0].includes('unread') && news[0][0].includes('cmd-ok') && news[0][2] === tok[0] && news[0][3] && news[0][1].includes('，命令完成未查看'), `EX1-06 不可见的终端里 ≥30 s 的命令成功结束：标签未读铃铛为绿色（${news[0].join(' / ')}）`);
  ok(news[1][0].includes('cmd-fail') && news[1][2] === tok[1] && news[1][1].includes('，命令失败未查看'), `EX1-06 失败结束：红色（${news[1].join(' / ')}）`);
  ok(!news[2][0].includes('unread'), 'EX1-06 正看着的终端不标未读');
  const sig = await ev(`window.__sig`);
  ok(sig.length === 2 && sig.find((m) => m.terminal === OK1)?.title === '命令完成：sleep 31; true' && /^命令失败（退出码 1）：sleep 31; false$/.test(sig.find((m) => m.terminal === BAD)?.title) && sig.every((m) => m.kind === 'done' && /用时 3\d\.\d s$/.test(m.body)),
    'EX1-06 经 terminalSignal 交给壳的「完成时通知」：两条，正看着的那个不发 ' + JSON.stringify(sig));
  await shot('ex1-06-tabs');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(BAD)})`);
  await until(() => ev(`!${tabEl(BAD)}.className.includes('unread')`), 'focus clears the mark');
  ok(await ev(`${tabEl(OK1)}.className.includes('cmd-ok')`), 'EX1-06 聚焦后清掉自己的未读，别的终端的保留');
  await ev(`delete window.webkit; true`);

  ok(errors.length === 0, '页面无 JS 异常：' + errors.join(' | '));
  fs.writeFileSync(path.join(SHOTS, 'result.json'), JSON.stringify({ checks, ruler, ink }, null, 2));
  console.log(`\nterm-more e2e passed: ${checks.length} checks, evidence in ${SHOTS}`);
} catch (e) {
  console.error('FAILED:', e.message);
  process.exitCode = 1;
} finally {
  try { await chrome?.close?.(); } catch {}
  const runOwned = recordOwned(env);
  await stopOwned(runOwned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  else console.log('kept scratch:', base);
}
