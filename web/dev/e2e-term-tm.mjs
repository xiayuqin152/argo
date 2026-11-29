#!/usr/bin/env node
// term_tm, real Chromium + loomd + ptyd. A fake CLI (raw tty recorder) logs
// every byte it reads, every SIGWINCH and the PTY size it then reads back:
//   - TM-02: Shift+Enter in a managed Claude-engine Agent pane reaches the CLI
//     as ESC CR; in a plain shell pane it stays CR;
//   - FT69-03: with the Mac platform, Option+drag in a plain shell makes a
//     column (rectangle) selection;
//   - TM-03: with the Mac platform, Option+drag over a mouse-mode program
//     makes a local selection and sends no mouse report; a plain drag still
//     goes to the program;
//   - TM-04: dragging a split divider (and a window resize) gives the child
//     at most 2 SIGWINCH, the final PTY size equals the pane's grid, and a key
//     typed mid-drag reaches the child after the resize for the grid it was
//     typed at.
// Private HOME/XDG, random loopback port, private Chromium profile.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-term-tm.mjs [--loomd BIN] [--shots DIR] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-term-tm-')));
const SHOTS = opt('--shots', path.join(base, 'shots'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const REC = path.join(base, 'rec');
const state = path.join(base, 'state');
fs.mkdirSync(SHOTS, { recursive: true });
for (const d of [HOME, BIN, REC, state, path.join(base, 'config/loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k) || /proxy/i.test(k)) delete env[k];
Object.assign(env, {
  HOME, XDG_STATE_HOME: state, XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN,
  PATH: safePath(BIN), ARGO_TM_REC: REC,
});
if (process.env.LOOM_CHROME) env.LOOM_CHROME = process.env.LOOM_CHROME;

const root = path.join(base, 'project');
fs.mkdirSync(root, { recursive: true });
execFileSync('git', ['init', '-q', '-b', 'main'], { cwd: root, env });

// Raw tty recorder. `fakecc` is the managed Agent's command (engine claude);
// the same file as `rawrec` is typed into plain shells (a name no profile or
// known CLI uses, so the pane stays a plain shell).
const RECORDER = `#!/usr/bin/env python3
import os, sys, json, select, signal, termios, tty, fcntl, struct, time
if '--version' in sys.argv:
    print('fakecc 9.9.9 (Claude Code)'); sys.exit(0)
rec = sys.argv[sys.argv.index('--rec') + 1] if '--rec' in sys.argv else os.path.join(os.environ['ARGO_TM_REC'], 'agent.jsonl')
out = open(rec, 'a', buffering=1)
def size():
    r, c, _, _ = struct.unpack('HHHH', fcntl.ioctl(0, termios.TIOCGWINSZ, b'\\0' * 8)); return c, r
def log(**o):
    o['at'] = time.time(); out.write(json.dumps(o) + '\\n')
pending = []
signal.signal(signal.SIGWINCH, lambda *a: pending.append(1))
tty.setraw(0)
c, r = size(); log(t='start', cols=c, rows=r)
w = sys.stdout.buffer
if '--mouse' in sys.argv: w.write(b'\\x1b[?1000h\\x1b[?1002h\\x1b[?1006h')
w.write(b'\\x1b[2J\\x1b[H')
for i in range(5): w.write(('SELECT-ME row %d\\r\\n' % i).encode())
w.flush()
while True:
    try: rd, _, _ = select.select([0], [], [], 0.1)
    except InterruptedError: rd = []
    while pending:
        pending.pop(); c, r = size(); log(t='winch', cols=c, rows=r)
    if rd:
        d = os.read(0, 4096)
        if not d: break
        log(t='in', hex=d.hex())
`;
fs.writeFileSync(path.join(BIN, 'fakecc'), RECORDER, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'rawrec'), RECORDER, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'claude'), '#!/bin/sh\nexit 97\n', { mode: 0o700 });
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakecc' }],
}), { mode: 0o600 });
const readRec = (file) => {
  try { return fs.readFileSync(path.join(REC, file), 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l)); } catch { return []; }
};
const bytesOf = (lines) => lines.filter((l) => l.t === 'in').map((l) => Buffer.from(l.hex, 'hex').toString('latin1')).join('');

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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'term tm', [root]);
  const CTX = 'root:' + root;
  const agentTerm = await api('POST', '/api/agents', { ws: ws.id, cwd: root, profile: 'FakeClaude', context: CTX, cols: 100, rows: 30 });
  if (!agentTerm?.agent?.run) throw Error('agent missing: ' + JSON.stringify(agentTerm));
  await until(() => readRec('agent.jsonl').some((l) => l.t === 'start'), 'fake agent started');

  chrome = await launchChrome([], env);
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  // Mac platform (TM-03 is Mac-only; util.isMac and xterm both read
  // navigator.platform). Every resize frame the page sends is recorded.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });
    window.__resizeFrames = [];
    const send = WebSocket.prototype.send;
    WebSocket.prototype.send = function (d) {
      if (typeof d === 'string' && d.includes('"resize"')) window.__resizeFrames.push({ at: performance.now(), d, url: this.url });
      return send.call(this, d);
    };
  })();` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  const pane = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
  await until(() => ev(`!!${pane(agentTerm.id)}?.term && ${pane(agentTerm.id)}.opened`), 'agent pane open');
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
  };

  const key = async (k, modifiers = 0) => {
    const e = { key: k, code: k, windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, modifiers, text: '\r', unmodifiedText: '\r' };
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', ...e });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', ...e });
  };
  const typeLine = async (id, rec) => {
    await ev(`${pane(id)}.focus()`);
    await until(() => ev(`document.activeElement === ${pane(id)}.term.textarea`), 'xterm focused');
    await page.send('Input.insertText', { text: 'ab' });
    await until(() => bytesOf(readRec(rec)).endsWith('ab'), 'ab typed');
    await key('Enter', 8); // Shift+Enter
    await sleep(150);
    await page.send('Input.insertText', { text: 'cd' });
    await until(() => bytesOf(readRec(rec)).endsWith('cd'), 'cd typed');
    await key('Enter');
    await until(() => bytesOf(readRec(rec)).endsWith('cd\r'), 'Enter typed');
    return bytesOf(readRec(rec));
  };

  // ---------- TM-02: Shift+Enter ----------
  const agentBytes = await typeLine(agentTerm.id, 'agent.jsonl');
  ok(agentBytes === 'ab\x1b\rcd\r', `Agent 窗格（Claude 引擎）Shift+Enter 发 ESC CR：${JSON.stringify(agentBytes)}`);

  await ev(`window.loom.command('newTerminal')`);
  const leafIds = () => ev(`(() => {
    const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
    const t = c && c.tabs.find((x) => x.id === c.active);
    const out = [];
    const walk = (n) => { if (!n) return; if (n.k) { out.push(n.id); return; } walk(n.a); walk(n.b); };
    walk(t && t.tree);
    return out;
  })()`);
  const [shellA] = await until(async () => { const l = await leafIds(); return l.length === 1 && l[0] !== agentTerm.id && l; }, 'shell tab');
  await until(() => ev(`${pane(shellA)}?.opened && ${pane(shellA)}.term.buffer.active.getLine(0)?.translateToString(true).length > 0`), 'shell prompt');
  await api('POST', `/api/terminals/${shellA}/input`, { data: `${BIN}/rawrec --rec ${REC}/shellA.jsonl\r`, user: true });
  await until(() => readRec('shellA.jsonl').some((l) => l.t === 'start'), 'recorder in shell A').catch(async (e) => {
    console.log(await ev(`(() => { const b = ${pane(shellA)}.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`));
    throw e;
  });
  const shellBytes = await typeLine(shellA, 'shellA.jsonl');
  ok(shellBytes === 'ab\rcd\r', `普通 shell 窗格 Shift+Enter 仍是 CR：${JSON.stringify(shellBytes)}`);

  // ---------- TM-04: divider drag ----------
  await ev(`${pane(shellA)}.focus()`);
  await ev(`window.loom.command('splitTerminal')`);
  const [, shellB] = await until(async () => { const l = await leafIds(); return l.length === 2 && l; }, 'split');
  await until(() => ev(`${pane(shellB)}?.opened`), 'split pane open');
  await sleep(800); // let the split's own refits settle
  const grid = (id) => ev(`(() => { const p = ${pane(id)}; return { cols: p.term.cols, rows: p.term.rows, fit: p.fit.proposeDimensions() }; })()`);
  const winches = (rec, from = 0) => readRec(rec).slice(from).filter((l) => l.t === 'winch');
  const divider = () => ev(`(() => { const d = document.querySelector('.term-tabview:not([hidden]) .pane-divider') || document.querySelector('.pane-divider'); const r = d.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2, w: r.width, h: r.height }; })()`);
  const mouse = (type, x, y, extra = {}) => page.send('Input.dispatchMouseEvent', { type, x, y, button: type === 'mouseMoved' && !extra.down ? 'none' : 'left', buttons: extra.down ? 1 : 0, clickCount: 1, modifiers: extra.modifiers || 0 });
  const drag = async (dx, steps, mid) => {
    const d = await divider();
    await mouse('mousePressed', d.x, d.y, { down: true });
    for (let i = 1; i <= steps; i++) {
      await mouse('mouseMoved', d.x + (dx * i) / steps, d.y, { down: true });
      await sleep(16);
      if (mid && i === Math.floor(steps / 2)) await mid();
    }
    await mouse('mouseReleased', d.x + dx, d.y, { down: false });
  };
  const settle = async () => {
    await sleep(600);
    await until(async () => { const g = await grid(shellA); return g.cols === g.fit.cols && g.rows === g.fit.rows; }, 'grid settled');
  };
  let mark = readRec('shellA.jsonl').length;
  let frames0 = await ev(`window.__resizeFrames.length`);
  const before = await grid(shellA);
  await drag(-120, 40);
  const draggedFrames = await ev(`window.__resizeFrames.length`) - frames0;
  await settle();
  const after = await grid(shellA);
  const w1 = winches('shellA.jsonl', mark);
  ok(after.cols < before.cols - 8, `拖动分隔条改变了宽度：${before.cols} → ${after.cols}`);
  ok(w1.length >= 1 && w1.length <= 2, `拖动 40 帧，子进程收到 SIGWINCH ${w1.length} 次（≤2），拖动中页面发 resize 帧 ${draggedFrames} 次`);
  const last1 = w1[w1.length - 1];
  ok(last1.cols === after.cols && last1.rows === after.rows, `最终 PTY 尺寸 = 窗格网格：${last1.cols}x${last1.rows} vs ${after.cols}x${after.rows}`);
  const bAfter = await grid(shellB);
  ok(bAfter.cols === bAfter.fit.cols && bAfter.rows === bAfter.fit.rows, `另一侧窗格网格与容器一致：${bAfter.cols}x${bAfter.rows}`);
  await shot('01-after-drag');

  // A key typed mid-drag: the resize for the grid the user sees goes first.
  mark = readRec('shellA.jsonl').length;
  let midGrid = null;
  await ev(`${pane(shellA)}.term.focus()`);
  await drag(100, 30, async () => {
    midGrid = await grid(shellA);
    await page.send('Input.insertText', { text: 'z' });
  });
  await settle();
  const seq = readRec('shellA.jsonl').slice(mark);
  const zAt = seq.findIndex((l) => l.t === 'in' && Buffer.from(l.hex, 'hex').toString('latin1').includes('z'));
  const winchBeforeZ = seq.slice(0, zAt).filter((l) => l.t === 'winch').pop();
  ok(zAt > 0 && winchBeforeZ && winchBeforeZ.cols === midGrid.cols, `拖动中打字：按键前先收到当前网格的 resize（${winchBeforeZ?.cols} = ${midGrid?.cols}）`);
  const w2 = seq.filter((l) => l.t === 'winch');
  const after2 = await grid(shellA);
  ok(w2.length <= 2 && w2[w2.length - 1].cols === after2.cols && w2[w2.length - 1].rows === after2.rows, `第二次拖动 SIGWINCH ${w2.length} 次，最终 ${w2[w2.length - 1].cols}x${w2[w2.length - 1].rows} = ${after2.cols}x${after2.rows}`);

  // Window resize: trailing debounce.
  mark = readRec('shellA.jsonl').length;
  frames0 = await ev(`window.__resizeFrames.length`);
  for (let i = 1; i <= 20; i++) {
    await page.send('Emulation.setDeviceMetricsOverride', { width: 1280 - i * 12, height: 900 - i * 6, deviceScaleFactor: 1, mobile: false });
    await sleep(16);
  }
  const duringFrames = await ev(`window.__resizeFrames.length`) - frames0;
  await settle();
  const w3 = winches('shellA.jsonl', mark);
  const after3 = await grid(shellA);
  ok(w3.length >= 1 && w3.length <= 2, `窗口连续缩放 20 步：SIGWINCH ${w3.length} 次（≤2），缩放中页面发 resize 帧 ${duringFrames} 次`);
  ok(w3[w3.length - 1].cols === after3.cols && w3[w3.length - 1].rows === after3.rows, `缩放后 PTY 尺寸 = 网格：${after3.cols}x${after3.rows}`);
  const bAfter3 = await grid(shellB);
  ok(bAfter3.cols === bAfter3.fit.cols && bAfter3.rows === bAfter3.fit.rows, `另一侧窗格缩放后网格正确：${bAfter3.cols}x${bAfter3.rows}`);

  const cell = (col, row, dx = 0.5) => ev(`(() => {
    const p = ${pane(shellB)}; const s = p.host.querySelector('.xterm-screen').getBoundingClientRect();
    return { x: s.left + (${col} + ${dx}) * s.width / p.term.cols, y: s.top + (${row} + 0.5) * s.height / p.term.rows };
  })()`);
  const selDrag = async (modifiers, a0 = [0, 2], b0 = [12, 2], { hover = true } = {}) => {
    const a = await cell(...a0), b = await cell(...b0);
    if (hover) await mouse('mouseMoved', a.x, a.y, { modifiers });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: a.x, y: a.y, button: 'left', buttons: 1, clickCount: 1, modifiers });
    for (let i = 1; i <= 6; i++) { await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: a.x + ((b.x - a.x) * i) / 6, y: a.y + ((b.y - a.y) * i) / 6, button: 'left', buttons: 1, modifiers }); await sleep(16); }
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: b.x, y: b.y, button: 'left', buttons: 0, clickCount: 1, modifiers });
    await sleep(300);
  };
  const columnSelect = () => ev(`${pane(shellB)}.term.element.classList.contains('column-select')`);

  // ---------- FT69-03: Option+drag is a column selection in a plain shell ----------
  await api('POST', `/api/terminals/${shellB}/input`, { data: "clear; printf 'a1 B1 c1\\na2 B2 c2\\n中 BX c3\\n'\r", user: true });
  const tableRow = () => ev(`(() => { const t = ${pane(shellB)}.term, b = t.buffer.active;
    for (let i = 0; i < t.rows; i++) if (b.getLine(b.viewportY + i)?.translateToString(true).startsWith('a1 B1')) return i; return -1; })()`);
  await until(async () => (await tableRow()) >= 0 && ev(`${pane(shellB)}.term.buffer.active.getLine(${pane(shellB)}.term.buffer.active.viewportY + ${await tableRow()} + 2)?.translateToString(true).startsWith('中 BX')`), 'table drawn');
  const tr = await tableRow();
  await selDrag(1, [3, tr, 0.1], [5, tr + 2, 0.1]); // Option, columns 3–4 of three rows
  ok(await columnSelect(), '普通 shell 里按住 ⌥ 移动鼠标：光标显示为按列选择');
  const colSel = await ev(`${pane(shellB)}.term.getSelection()`);
  await shot('02a-option-drag-column');
  ok(colSel === 'B1\nB2\nBX', `⌥+拖动按列选中第二列（含中文宽字符行）：${JSON.stringify(colSel)}`);
  await ev(`${pane(shellB)}.term.clearSelection()`);

  // ---------- TM-03: Option+drag selects over a mouse-mode program ----------
  await api('POST', `/api/terminals/${shellB}/input`, { data: `${BIN}/rawrec --mouse --rec ${REC}/mouse.jsonl\r`, user: true });
  await until(() => readRec('mouse.jsonl').some((l) => l.t === 'start'), 'mouse recorder');
  await until(() => ev(`${pane(shellB)}.term.modes.mouseTrackingMode !== 'none' && ${pane(shellB)}.term.buffer.active.getLine(2)?.translateToString(true).startsWith('SELECT-ME row 2')`), 'mouse mode on + rows drawn');
  mark = readRec('mouse.jsonl').length;
  await selDrag(1, undefined, undefined, { hover: false }); // Option, pressed with no move since mouse mode came on
  const sel = await ev(`${pane(shellB)}.term.getSelection()`);
  const optBytes = bytesOf(readRec('mouse.jsonl').slice(mark));
  await shot('02-option-drag-selection');
  ok(sel.startsWith('SELECT-ME'), `⌥+拖动在鼠标模式程序里选中了本地文字：${JSON.stringify(sel)}`);
  ok(!optBytes.includes('\x1b[<'), `⌥+拖动没有把鼠标事件发给程序：${JSON.stringify(optBytes)}`);
  ok(!(await columnSelect()), '鼠标模式程序里按住 ⌥：不显示按列光标');
  ok((await ev(`${pane(shellB)}.host.title`)).startsWith('⌥ 拖动：强制选中文字'), '鼠标模式下 ⌥ 悬停提示写明是强制选中');
  await ev(`${pane(shellB)}.term.clearSelection()`);
  mark = readRec('mouse.jsonl').length;
  await selDrag(0);
  await until(() => bytesOf(readRec('mouse.jsonl').slice(mark)).includes('\x1b[<'), 'plain drag reported', 5000).catch(() => {});
  const plainBytes = bytesOf(readRec('mouse.jsonl').slice(mark));
  ok(plainBytes.includes('\x1b[<') && !(await ev(`${pane(shellB)}.term.getSelection()`)), `普通拖动仍交给程序（收到 SGR 鼠标上报 ${plainBytes.split('\x1b[<').length - 1} 段），不做本地选择`);

  // FT69-03: once the program turns mouse reporting off, an Option hover
  // (no press) is a column selection again.
  await ev(`${pane(shellB)}.term.write('\\x1b[?1006l\\x1b[?1002l\\x1b[?1000l')`);
  await until(() => ev(`${pane(shellB)}.term.modes.mouseTrackingMode === 'none'`), 'mouse mode off');
  const hover = await cell(4, 3);
  await mouse('mouseMoved', hover.x, hover.y, { modifiers: 1 });
  ok(await columnSelect(), '程序关掉鼠标后按住 ⌥ 悬停：光标回到按列选择');
  ok((await ev(`${pane(shellB)}.host.title`)).startsWith('⌥ 拖动：按列'), '悬停提示同时改回按列选择');

  // FT69-03: Settings › 终端 explains both Option+drag modes.
  await ev(`(async () => (await import('/js/settings.js')).openSettings())()`);
  const note = await until(() => ev(`document.querySelector('#settings-panel-terminal')?.textContent.match(/按列（矩形）选择：按住 ⌥ 拖动[^。]*。[^。]*强制选中文字/)?.[0]`), 'settings note');
  ok(!!note, `设置 › 终端写明 ⌥ 拖动按列与强制选中：${note}`);
  ok(errors.length === 0, '页面无 JS 异常：' + errors.join(' | '));
  fs.writeFileSync(path.join(SHOTS, 'result.json'), JSON.stringify({ checks, winches: { drag: w1, drag2: w2, window: w3 } }, null, 2));
  console.log(`\nterm-tm e2e passed: ${checks.length} checks, evidence in ${SHOTS}`);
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
