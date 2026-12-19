#!/usr/bin/env node
// Real loomd + private ptyd + headless Chromium for quick commands (docs/api.md
// v1.29). Private HOME/XDG, a fake Agent CLI, random loopback port, real PTY.
// Creates one shell command and one Agent launch preset through the API, then
// runs them from the terminal ＋ menu and the command palette, asserting the
// terminal received the shell text and the Agent started with the right cwd,
// launch arguments and opening prompt. Screenshots the ＋ menu, the command
// palette and the settings section at 1280 and 900 px. The settings footer's
// 导出配置… / 导入配置… (FT28-01) run through a real download and file chooser:
// export, change the host, preview, a host change after the preview (409),
// then the confirmed import and its backup.
// FT6-01..03: a 「发给当前 Agent」 message from the palette and from ; in the
// Agent composer, one message to two Agents (each its own delivery: a
// question hold queues, a failed one retries alone, a target gone between
// picking and sending fails visibly) and ↑ / ⌥↑ history; every check reads
// the bytes the fake CLIs got on their real PTYs.
// BG196-01..03 (D69): the page never types into an Agent's dialog for the
// user — a raw page write into an Agent terminal, the self-heal card's 「续跑」
// and a command block's 「发给 Agent」 at a permission dialog write nothing
// (续跑 is refused, the block is queued); 「续跑」 at an empty input box pastes
// 继续 and presses Enter as a second write. FT173-01: the pane head's
// 「停止巡视」 delivers its fixed text the same way, only when clicked.
//
//   node web/dev/e2e-quick-commands.mjs [--loomd <path>] [--shots <dir>]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-quick-commands');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'qc-ui-'));
const env = { ...runMarker(), PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
for (const d of [...new Set(Object.values(env).filter((p) => p.startsWith(runtime) && !p.includes(':')))]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
fs.mkdirSync(`${runtime}/bin`, { recursive: true, mode: 0o700 });

const token = 'a'.repeat(64); // throwaway auth token, never written to evidence
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const mark = 'QC' + Math.random().toString(16).slice(2, 10).toUpperCase();
const promptMark = 'PROMPT-' + mark;
const shellMark = 'SHELL-' + mark;
const agentLog = `${runtime}/agent.log`;
env.QUICK_AGENT_LOG = agentLog;

// A fake Codex-compatible CLI: prints the composer glyph so loomd's readiness
// check fires quickly, records argv/cwd/run, and echoes every pasted line.
fs.writeFileSync(`${runtime}/bin/quick-agent`, `#!/bin/sh
{
  printf 'cwd=%s\\n' "$PWD"
  printf 'args=%s\\n' "$*"
  printf 'run=%s\\n' "\${LOOM_RUN_ID:-}"
} >> "$QUICK_AGENT_LOG"
printf '› '
while IFS= read -r line; do
  printf 'GOT:%s\\n' "$line" >> "$QUICK_AGENT_LOG"
  printf 'ECHO:%s\\n' "$line"
done
`, { mode: 0o700 });
// The composer Agents (FT6): Claude-engine runs whose every pasted line is
// logged with its run id; loomd's "agents --json" probe gets nothing.
fs.writeFileSync(`${runtime}/bin/quick-claude`, `#!/bin/sh
[ "$1" = agents ] && exit 0
printf '> '
while IFS= read -r line; do
  printf 'GOT@%s:%s\\n' "\${LOOM_RUN_ID:-}" "$line" >> "$QUICK_AGENT_LOG"
done
`, { mode: 0o700 });
// A Gemini-like TUI typed by hand: raw tty, one JSON line per read, so the
// log shows whether the paste and its Enter came in one write (ED-1). It
// draws Gemini CLI 0.59's input box (the rows loomd reads before it types
// into a CLI without hooks, BG57-02): the placeholder while empty, the draft
// after a paste, the cursor on that row.
const geminiLog = `${runtime}/gemini.log`;
fs.writeFileSync(`${runtime}/bin/gemini`, `#!/usr/bin/python3
import json, os, re, sys, tty
tty.setraw(0)
log = open(os.environ.get('GEMINI_LOG', ${JSON.stringify(geminiLog)}), 'a')
def box(text):
    row = ' > ' + text if text else ' >   Type your message or @path/to/file'
    sys.stdout.write('\\x1b[2J\\x1b[H' + '\\u2584' * 40 + '\\r\\n' + row + '\\r\\n' + '\\u2580' * 40 + '\\x1b[2;%dH' % (len(' > ' + text) + 1 if text else 4))
    sys.stdout.flush()
if os.environ.get('GEMINI_DIALOG'):  # Gemini CLI 0.59's approval rows in the box's place (cli_more r3)
    sys.stdout.write('\\r\\n│ Allow execution of [Shell]?  │\\r\\n│ ● 1. Allow once              │\\r\\n│   2. Allow for this session  │\\r\\n'); sys.stdout.flush()
else:
    box('')
log.write('ready\\n'); log.flush()
while True:
    b = os.read(0, 4096)
    if not b: break
    s = b.decode('utf-8', 'replace')
    log.write(json.dumps(s) + '\\n'); log.flush()
    m = re.search('\\x1b\\[200~(.*?)\\x1b\\[201~', s, re.S)
    if m: box(m.group(1))
    if '\\r' in s: box('')
`, { mode: 0o700 });
// BG196: a Claude-engine TUI at its input box (prompt-claude) or with a
// permission dialog under it (dialog-claude); raw tty, one JSON line per read
// into $HOME/<name>.log.
const tuiSource = `#!/usr/bin/python3
import json, os, sys, tty
if sys.argv[1:2] == ['agents']: sys.exit(0)
name = os.path.basename(sys.argv[0])
sys.stdout.write('\\r\\n❯ ')
if name == 'dialog-claude':
    sys.stdout.write('\\r\\n Do you want to proceed?\\r\\n ❯ 1. Yes\\r\\n   2. No\\r\\n')
sys.stdout.flush()
tty.setraw(0)
log = open(os.path.join(os.environ['HOME'], name + '.log'), 'a')
log.write('ready\\n'); log.flush()
while True:
    b = os.read(0, 4096)
    if not b: break
    log.write(json.dumps(b.decode('utf-8', 'replace')) + '\\n'); log.flush()
`;
for (const name of ['dialog-claude', 'prompt-claude']) fs.writeFileSync(`${runtime}/bin/${name}`, tuiSource, { mode: 0o700 });
fs.mkdirSync(`${runtime}/hand`, { mode: 0o700 });
fs.writeFileSync(`${runtime}/hand/claude`, tuiSource, { mode: 0o700 }); // started by hand: no run, no queue
for (const name of ['claude', 'gemcc', 'altcc', 'dscc', 'mycc']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, '#!/bin/sh\nexit 127\n', { mode: 0o700 });
}
const config = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(config, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${config}/config.json`, JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'Quick Codex', engine: 'codex', command: `${runtime}/bin/quick-agent` },
    { name: 'Quick Claude', engine: 'claude', command: `${runtime}/bin/quick-claude` },
    { name: 'Dialog Claude', engine: 'claude', command: `${runtime}/bin/dialog-claude` },
    { name: 'Prompt Claude', engine: 'claude', command: `${runtime}/bin/prompt-claude` }],
}), { mode: 0o600 });

const root = `${env.HOME}/repo`;
const sub = `${root}/sub dir`;
fs.mkdirSync(sub, { recursive: true });
const port = await freePort();
const base = `http://127.0.0.1:${port}`;
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const children = [];
const allPids = new Set();
const checks = [];
const errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let serve, ptyd, chrome, page;

const ok = (cond, label) => { assert.ok(cond, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 20000) => {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
trackTestEnv(env);
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log); children.push(child); allPids.add(child.pid); return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await wait(() => child.exitCode !== null || child.signalCode !== null, 'process stops', 10000);
}
const ev = (js) => page.evaluate(js);
const until = (js, label, ms = 20000) => wait(async () => !!(await ev(js)), label, ms);
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find(e => e.textContent.includes(${JSON.stringify(text)}))`;
async function click(expr) {
  const r = await ev(`(() => { const el = ${expr}; if (!el) throw new Error('missing click target'); el.scrollIntoView({block:'nearest'}); const b = el.getBoundingClientRect(); return {x:b.x + Math.min(b.width/2, 40), y:b.y + b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', button: 'left', clickCount: 1, ...r });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', button: 'left', clickCount: 1, ...r });
  await sleep(100);
}
const MODS = { alt: 1, ctrl: 2, meta: 4, shift: 8 };
async function key(k, { ctrl = false, shift = false, alt = false } = {}) {
  const modifiers = (ctrl ? MODS.ctrl : 0) | (shift ? MODS.shift : 0) | (alt ? MODS.alt : 0);
  const special = { Enter: ['Enter', 'Enter', 13, '\r'], Escape: ['Escape', 'Escape', 27, undefined], Comma: [',', 'Comma', 188, undefined] };
  const [keyName, code, vk, text] = special[k] || [k, /^[A-Z]$/.test(k) ? 'Key' + k : k, k.toUpperCase().charCodeAt(0), ctrl || alt ? undefined : k];
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: keyName, code, windowsVirtualKeyCode: vk, modifiers, ...(text ? { text } : {}) });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, modifiers });
  await sleep(80);
}
const type = (text) => page.send('Input.insertText', { text });
const snapshot = async (name) => {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(out, name + '.png');
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('📷 ' + file);
  return file;
};
const termText = (id) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); if (!p || !p.term) return ''; const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`;
const terminalList = () => api('GET', `/api/terminals?ws=${wsId}`);
const agentTerminal = () => wait(async () => {
  const list = await terminalList();
  return list.find((t) => t.agent?.profile === 'Quick Codex' && t.cwd === sub) || false;
}, 'agent terminal started in the preset cwd');
const projectList2 = async () => (await api('GET', `/api/quick-commands?projectId=${pid2}`)).project;
let pid2 = '';
const readAgentLog = () => { try { return fs.readFileSync(agentLog, 'utf8'); } catch { return ''; } };

let wsId, projectId;
try {
  ptyd = start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  serve = start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { return await api('GET', '/api/health'); } catch { return false; } }, 'private daemon');

  const project = await api('POST', '/api/projects', { name: '快速命令项目', path: root });
  wsId = project.workspace.id;
  projectId = project.project.id;

  const shell = await api('POST', '/api/quick-commands', {
    scope: 'project', projectId, name: '打印标记', kind: 'shell', command: `printf '${shellMark}\\n'`, appendEnter: true,
    cwd: { kind: 'project' }, target: 'new',
  });
  const preset = await api('POST', '/api/quick-commands', {
    scope: 'project', projectId, name: 'Agent 预设 Quick', kind: 'agent', cli: 'Quick Codex', prompt: promptMark,
    cwd: { kind: 'path', path: sub }, target: 'new',
  });
  for (let i = 1; i <= 4; i++) {
    await api('POST', '/api/quick-commands', { scope: 'project', projectId, name: `额外命令 ${i}`, kind: 'shell', command: 'true', cwd: { kind: 'project' }, target: 'new' });
  }
  ok(shell.id && preset.id, 'shell command and Agent preset created through the API');

  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push(p.args.map((a) => a.value || a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push(p.entry.text); });
  await page.send('Network.enable');
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  await until('document.documentElement.dataset.ready==="1"', 'page ready');
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)} && __loom.app.ui.ctx === ${JSON.stringify('root:' + root)}`, 'project context ready');

  // ---- ＋ menu: current Project presets, 4 visible + 更多… ----
  await click(q('.tab-new'));
  await until(q('.menu'), 'terminal + menu');
  // The menu paints immediately from the cached catalog; the quick-command
  // provider settles just after and updates it in place (F4/F5).
  await until(byText('.menu .mh', '常用命令'), 'quick commands in menu');
  ok(await ev(`${byText('.menu .mh', '常用命令')} && ${byText('.menu [role=menuitem]', '打印标记')} && ${byText('.menu [role=menuitem]', 'Agent 预设 Quick')}`), '＋ menu lists the Project quick commands under 常用命令');
  ok(await ev(`!!${byText('.menu [role=menuitem]', '更多常用命令…')}`), '＋ menu folds commands beyond four into 更多常用命令…');
  await snapshot('plus-menu-1280');
  const before = new Set((await terminalList()).map((t) => t.id));
  await click(byText('.menu [role=menuitem]', '打印标记'));
  const shellTerm = await wait(async () => (await terminalList()).find((t) => !before.has(t.id) && t.cwd === root) || false, 'new terminal from the shell preset');
  await wait(async () => (await ev(termText(shellTerm.id))).includes(shellMark), 'shell terminal received the command text');
  ok(true, '＋ menu shell preset created a terminal in the Project directory and typed the command');
  ok(await ev(`${termText(shellTerm.id)}.includes(${JSON.stringify(shellMark)})`), 'terminal output contains the shell marker');

  // Shell integration keeps the newest command block in the browser, so an
  // idle shell needs neither a dialog nor a terminal-info round trip.
  const currentMark = 'CURRENT-' + mark;
  const currentCommand = { kind: 'shell', target: 'current', cwd: { kind: 'project' }, command: `printf '${currentMark}\\n'`, appendEnter: true };
  const latestBlock = `(() => { const r = __loom.term.paneOf(${JSON.stringify(shellTerm.id)})?.blocks?.recs; return r?.size ? [...r.entries()].sort((a,b) => b[0]-a[0])[0][1].b : null; })()`;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shellTerm.id)})`);
  await until(`${latestBlock} && ['prompt', 'done'].includes(${latestBlock}.state)`, 'idle shell block');
  const idle = await ev(`(async () => { const original = window.fetch; let count = 0; const attempts = []; window.fetch = (url, opts) => { const path = new URL(typeof url === 'string' ? url : url.url, location.href).pathname; if (path === ${JSON.stringify(`/api/terminals/${shellTerm.id}`)} && (!opts?.method || opts.method.toUpperCase() === 'GET')) count++; if (path === ${JSON.stringify(`/api/terminals/${shellTerm.id}/input`)}) attempts.push(new Headers(opts?.headers).get('X-Loom-Attempt') || ''); return original(url, opts); }; try { const result = await (await import('/js/quickcommands.js')).runQuickCommand(${JSON.stringify(currentCommand)}); return { result, count, attempts, dialog: !!document.querySelector('[role=dialog]') }; } finally { window.fetch = original; } })()`);
  ok(idle.result && !idle.dialog && idle.count === 0, 'idle shell runs without confirmation or terminal-info request');
  ok(idle.attempts.length === 1 && idle.attempts[0] === '', 'a shell command (one write with its newline) needs no attempt id');
  await wait(async () => (await ev(termText(shellTerm.id))).includes(currentMark), 'current command reaches idle shell');
  await api('POST', `/api/terminals/${shellTerm.id}/input`, { data: 'sleep 30\n' });
  await until(`${latestBlock}?.state === 'running' && ${latestBlock}.command.includes('sleep 30')`, 'sleep running block');
  await ev(`void import('/js/quickcommands.js').then(m => m.runQuickCommand(${JSON.stringify(currentCommand)}))`);
  await until(`document.querySelector('[role=dialog]')?.textContent.includes('当前终端正在运行 sleep 30')`, 'running program confirmation');
  ok(await ev(`!!${byText('[role=dialog] button', '仍然发送')} && !!${byText('[role=dialog] button', '取消')} && !!${byText('[role=dialog] button', '新终端里运行')}`), 'running confirmation offers all three choices');
  const beforeNew = new Set((await terminalList()).map((t) => t.id));
  await click(byText('[role=dialog] footer button', '新终端里运行'));
  const fresh = await wait(async () => (await terminalList()).find((t) => !beforeNew.has(t.id)), 'new terminal from confirmation');
  await wait(async () => (await ev(termText(fresh.id))).includes(currentMark), 'command reaches new terminal');
  ok(true, 'running sleep is named and command executes in the new terminal');

  // ED-1: into an Agent TUI the paste and its Enter are two writes, the
  // Enter after loomd's wait for that CLI (Gemini: 400 ms).
  await api('POST', `/api/terminals/${fresh.id}/input`, { data: `${runtime}/bin/gemini\n` });
  await wait(() => fs.existsSync(geminiLog) && fs.readFileSync(geminiLog, 'utf8').startsWith('ready'), 'fake gemini raw');
  // Typed through the API, so refresh the pane the way a typed command does.
  await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(fresh.id)}); p.refreshCwd(); return p.info?.unmanaged?.engine === 'other'; })()`, 'page sees the unmanaged gemini');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(fresh.id)})`);
  // FT37-01 × FT142-02 (merge 6081c8bd): a whole command goes through quickSend with one attempt id.
  await ev(`(() => { const original = window.fetch; window.__qcAttempts = []; window.__qcFetch = original; window.fetch = (url, opts) => { if (new URL(typeof url === 'string' ? url : url.url, location.href).pathname === ${JSON.stringify(`/api/terminals/${fresh.id}/input`)}) window.__qcAttempts.push(new Headers(opts?.headers).get('X-Loom-Attempt') || ''); return original(url, opts); }; return true; })()`);
  await ev(`void import('/js/quickcommands.js').then(m => m.runQuickCommand(${JSON.stringify(currentCommand)}))`);
  await until(`document.querySelector('[role=dialog]')?.textContent.includes('当前是 Agent 会话')`, 'Agent session confirmation');
  await click(byText('[role=dialog] footer button', '发送'));
  const reads = await wait(() => { const r = fs.readFileSync(geminiLog, 'utf8').trim().split('\n').slice(1).map((l) => JSON.parse(l)); return r.join('').endsWith('\r') ? r : false; }, 'gemini got the Enter');
  ok(reads.length === 2 && reads[0] === `\x1b[200~${currentCommand.command}\x1b[201~` && reads[1] === '\r', `Agent TUI gets the paste, then its Enter as a separate write (${JSON.stringify(reads)})`);
  const attempts = await ev(`(() => { window.fetch = window.__qcFetch; return window.__qcAttempts; })()`);
  ok(attempts.length === 1 && /\S/.test(attempts[0]), `the whole command carries its attempt id (${JSON.stringify(attempts)})`);
  // The terminal goes away while the confirmation is open: sending fails
  // visibly instead of typing into nothing.
  await ev(`void (window.__qcGone = import('/js/quickcommands.js').then(m => m.runQuickCommand(${JSON.stringify(currentCommand)})))`);
  await until(`document.querySelector('[role=dialog]')?.textContent.includes('当前是 Agent 会话')`, 'second Agent session confirmation');
  const errorsBefore = errors.length;
  await api('DELETE', `/api/terminals/${fresh.id}`);
  await click(byText('[role=dialog] footer button', '发送'));
  const gone = await ev(`(async () => await window.__qcGone)()`);
  ok(gone === false && await ev(`!!${byText('.toast', '写入终端失败')}`), 'a terminal closed during the confirmation reports 写入终端失败');
  // That one failed request is the expected 404, not a page error.
  errors.splice(errorsBefore, Infinity, ...errors.slice(errorsBefore).filter((e) => !e.includes('status of 404')));

  // BG20-03: the page recognises the hand-started CLI before asking to send.
  // Its approval dialog is still owned by the CLI. Sending
  // anyway goes through loomd, which reads the screen and refuses: the
  // Enter would have run the tool.
  const dialogLog = `${runtime}/gemini-dialog.log`;
  const dialogTerm = await ev(`__loom.term.newTerminal(${JSON.stringify(root)}).then((i) => i.id)`);
  await until(`${termText(dialogTerm)}.includes('$')`, 'shell prompt in the dialog terminal');
  await api('POST', `/api/terminals/${dialogTerm}/input`, { data: `GEMINI_DIALOG=1 GEMINI_LOG=${dialogLog} ${runtime}/bin/gemini\n` });
  await wait(() => fs.existsSync(dialogLog), 'fake gemini dialog raw');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(dialogTerm)})`);
  await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(dialogTerm)}); p.refreshCwd(); return p.info?.unmanaged?.engine === 'other'; })()`, 'page recognises the hand-started CLI');
  await ev(`void (window.__qcDialog = import('/js/quickcommands.js').then(m => m.runQuickCommand(${JSON.stringify(currentCommand)})))`);
  await until(`document.querySelector('[role=dialog]')?.textContent.includes('当前是 Agent 会话')`, 'hand-started Agent confirmation');
  await click(byText('[role=dialog] footer button', '发送'));
  const refused = await ev(`(async () => await window.__qcDialog)()`);
  await sleep(300);
  ok(refused === false && fs.readFileSync(dialogLog, 'utf8') === 'ready\n',
    `a dialog the page did not recognise is never typed into (log ${JSON.stringify(fs.readFileSync(dialogLog, 'utf8'))})`);
  // FT142-02: no run to queue for (typed by hand): the toast leads to the dialog.
  const handToast = byText('.toast', `常用命令「${currentCommand.command}」：`);
  // The Gemini CLI has no hooks: loomd words it from its own screen check
  // (fix/cli-more); whatever it says, the page shows it after the command.
  const handText = await ev(`${handToast}?.querySelector('.toast-text')?.textContent || ''`);
  ok(handText.startsWith(`常用命令「${currentCommand.command}」：`) && handText.includes('常用命令没有发送'), `the refusal toast carries Argo's own reason (BG205-01): ${handText}`);
  ok(await ev(`${handToast}?.querySelector('.toast-action')?.textContent === '去处理'`), 'a CLI typed by hand: the refusal toast offers 去处理');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shellTerm.id)})`);
  await click(`${handToast}.querySelector('.toast-action')`);
  ok(await ev(`__loom.term.focusedPane()?.id === ${JSON.stringify(dialogTerm)}`), '去处理 focuses the terminal with the dialog');
  errors.splice(errorsBefore, Infinity, ...errors.slice(errorsBefore).filter((e) => !e.includes('status of 409')));

  // ---- F4: a delayed provider refresh keeps the keyboard selection ----
  // The cached quick commands are in the first frame; the network read is
  // held for 300 ms, the user presses ↓↓, and the in-place update must keep
  // focus on the third item, so Enter executes that same item. The refresh
  // must actually change the list, so add one more command first (removed
  // again before the settings section asserts the original six).
  const extraCommand = await api('POST', '/api/quick-commands', { scope: 'project', projectId, name: '刷新时新增', kind: 'shell', command: 'true', cwd: { kind: 'project' }, target: 'new' });
  await ev(`(() => { window.__realFetch = window.fetch;
    window.__releaseProvider = false;
    window.fetch = async (u, o) => {
      if (String(u).includes('/api/quick-commands')) {
        await new Promise((r) => setTimeout(r, 300));
        while (!window.__releaseProvider) await new Promise((r) => setTimeout(r, 20));
      }
      return window.__realFetch(u, o);
    };
    window.__menuPick = null;
    window.__menuPickFn = (e) => { const b = e.target.closest && e.target.closest('button'); if (b) { window.__menuPick = b.dataset.itemLabel; e.preventDefault(); e.stopPropagation(); } };
    document.addEventListener('click', window.__menuPickFn, true); })()`);
  await ev(`__loom.term.openAddMenu()`);
  await until(q('.menu'), 'cached + menu');
  ok(await ev(`!!${byText('.menu [role=menuitem]', '打印标记')}`), '首帧同步带出缓存的常用命令（不必等 provider）');
  const arrowDown = async () => {
    await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'ArrowDown', code: 'ArrowDown', windowsVirtualKeyCode: 40 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'ArrowDown', code: 'ArrowDown', windowsVirtualKeyCode: 40 });
    await sleep(60);
  };
  await ev(`window.__menuEl = document.querySelector('.menu')`);
  await arrowDown();
  await arrowDown();
  const third = await ev(`document.activeElement && document.activeElement.dataset.itemLabel`);
  ok(!!third, '↓↓ 后焦点在第三个可执行项上');
  // Release the provider that has already been delayed 300 ms: the update now
  // arrives strictly after the keyboard interaction.
  await ev(`window.__releaseProvider = true`);
  await until(`document.querySelector('.menu')?.textContent.includes('（3）')`, 'delayed provider updates the menu', 5000);
  ok(true, '延迟刷新确实改变了菜单（更多常用命令 3）');
  ok(await ev(`window.__menuEl === document.querySelector('.menu')`), '刷新在原菜单上就地更新，不重建');
  const still = await ev(`document.activeElement && document.activeElement.dataset.itemLabel`);
  ok(still === third, `刷新回来后焦点仍在同一项（${third}）`);
  await key('Enter');
  const picked = await ev(`window.__menuPick`);
  ok(picked === third, `回车执行的是第三项（${picked}）`);
  await ev(`document.removeEventListener('click', window.__menuPickFn, true); window.fetch = window.__realFetch;`);
  await ev(`__loom.term.closeAddMenu()`);
  await api('DELETE', `/api/quick-commands/${extraCommand.id}`);

  // F5/F4: a failed quick-command refresh must keep the rows already painted
  // from the snapshot, not silently remove the feature.
  await ev(`(() => { window.__realFetch2 = window.fetch;
    window.fetch = (u, o) => String(u).includes('/api/quick-commands') ? Promise.reject(new Error('offline')) : window.__realFetch2(u, o); })()`);
  await ev(`__loom.term.openAddMenu()`);
  await until(`document.querySelector('.menu')?.textContent.includes('打印标记')`, 'cached quick commands in the first frame', 5000);
  await sleep(400);
  ok(await ev(`document.querySelector('.menu')?.textContent.includes('打印标记')`), '常用命令刷新失败时保留已缓存的菜单行');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`window.fetch = window.__realFetch2`);

  // ---- command palette → 运行常用命令… → Agent preset ----
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'command palette');
  await type('运行常用命令');
  await until(`${byText('.palette li', '运行常用命令…')}`, 'the 运行常用命令 command');
  await key('Enter');
  await until(q('#qc-pal-list'), 'quick command palette');
  ok(await ev(`${byText('#qc-pal-list li', 'Agent 预设 Quick')} && ${byText('#qc-pal-list li', '打印标记')}`), 'command palette lists both the shell command and the Agent preset');
  await snapshot('quick-palette-1280');
  await type('Quick');
  await until(`${byText('#qc-pal-list li', 'Agent 预设 Quick')}`, 'filtered Agent preset');
  await key('Enter');
  const agentTerm = await agentTerminal();
  ok(agentTerm.agent?.profile === 'Quick Codex', 'Agent preset launched the configured CLI profile');
  const log = await wait(() => { const s = readAgentLog(); return s.includes('GOT:') && s.includes(promptMark) ? s : false; }, 'opening prompt reached the Agent');
  ok(log.includes(`cwd=${sub}`), 'Agent started in the preset explicit directory');
  ok(/args=.*-c .*projects=/.test(log), 'Agent launch kept the existing Codex trust arguments');
  ok(log.includes('run=') && !log.includes('run=\n'), 'Agent launch went through the managed run wrapper');
  ok(log.includes(`GOT:`) && log.includes(promptMark), 'opening prompt used the existing first-message path (bracketed paste + Enter)');
  ok(await wait(async () => (await ev(termText(agentTerm.id))).includes(promptMark), 'prompt visible in the Agent terminal'), 'prompt visible in the Agent terminal');

  // ---- FT6: messages for running Agents ----
  const msgMark = 'MSG-' + mark;
  await api('POST', '/api/quick-commands', { scope: 'project', projectId, name: '自检汇报', kind: 'message', text: `${msgMark} 先跑相关单测，贴出结果再下结论` });
  const launch = () => api('POST', '/api/agents', { ws: wsId, cwd: root, context: 'root:' + root, profile: 'Quick Claude' });
  const A = await launch(), B = await launch();
  const runA = A.agent.run, runB = B.agent.run;
  const got = (run, text) => readAgentLog().split('\n').filter((l) => l.startsWith(`GOT@${run}:`) && l.includes(text)).length;
  const hook = (run, name, extra = {}) => {
    const m = JSON.parse(fs.readFileSync(`${env.XDG_STATE_HOME}/loom/sessions/${run}/manifest.json`, 'utf8'));
    const r = spawnSync(binary, ['hook'], { env: { ...env, LOOM_RUN_ID: run, LOOM_LAUNCH_ID: m.launch_id }, input: JSON.stringify({ hook_event_name: name, session_id: m.root_session_id, ...extra }), encoding: 'utf8', timeout: 10000 });
    assert.equal(r.status, 0, r.stderr);
  };
  const stateOf = async (run) => (await api('GET', `/api/agents/${run}/queue`)).state;
  // What a real CLI's hooks report for a message it worked on; without it
  // loomd holds the next message for a minute (「上一条刚发出」).
  const turn = (...runs) => { for (const run of runs) { hook(run, 'UserPromptSubmit', { prompt: 'fixture turn' }); hook(run, 'Stop'); } };
  for (const run of [runA, runB]) hook(run, 'SessionStart', { source: 'startup' });
  // Agents started through the API open in the page the way a restored tab does.
  await until(`__loom.app.agents.has(${JSON.stringify(runA)}) && __loom.app.agents.has(${JSON.stringify(runB)})`, 'two Agent cards');
  for (const t of [A, B]) await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(t)}, { placement: 'tab' })`);
  await until(`__loom.term.paneOf(${JSON.stringify(A.id)})?.agent && __loom.term.paneOf(${JSON.stringify(B.id)})?.agent`, 'two Agent panes');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A.id)})`);
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'palette for a message');
  await type('运行常用命令');
  await until(`${byText('.palette li', '运行常用命令…')}`, 'quick command entry');
  await key('Enter');
  await until(q('#qc-pal-list'), 'quick palette with the message');
  await type('自检');
  await until(`${byText('#qc-pal-list li', '自检汇报')}`, 'message command listed');
  ok(true, 'the palette refreshes the list it read earlier: a command created through the API shows up');
  await key('Enter');
  await wait(() => got(runA, msgMark) === 1, 'palette message reached Agent A');
  await sleep(300);
  ok(got(runA, msgMark) === 1 && got(runB, msgMark) === 0, 'palette 「发给当前 Agent」 reaches only the focused Agent, once');
  turn(runA);
  await ev(`__loom.term.openAddMenu()`);
  await until(`${byText('.menu [role=menuitem]', '打印标记')}`, '+ menu with quick commands');
  await sleep(300);
  // Six launches: four rows and 更多…（2）; the message would make it 3.
  ok(await ev(`!document.querySelector('.menu').textContent.includes('自检汇报') && !!${byText('.menu [role=menuitem]', '更多常用命令…（2）')}`), 'the ＋ menu only lists launches, not messages');
  await ev(`__loom.term.closeAddMenu()`);

  const ta = (id) => `document.querySelector('[data-term="${id}"] .dq-input')`;
  const status = (id) => `document.querySelector('[data-term="${id}"] .dq-status')?.textContent || ''`;
  const openComposer = async (id) => {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
    await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(id)}, true, { focus: true }))`);
    await until(`document.activeElement === ${ta(id)}`, 'composer focused');
  };
  const clearBox = (id) => ev(`(() => { const t = ${ta(id)}; t.value = ''; t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  const arrow = async (k, alt = false) => {
    const vk = k === 'ArrowUp' ? 38 : 40;
    await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code: k, windowsVirtualKeyCode: vk, modifiers: alt ? MODS.alt : 0 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code: k, windowsVirtualKeyCode: vk, modifiers: alt ? MODS.alt : 0 });
    await sleep(60);
  };
  await openComposer(A.id);
  await type(';自检');
  await until(`${byText(`[data-term="${A.id}"] .ms-snippets li`, '自检汇报')}`, '; snippet list');
  await snapshot('composer-snippets-1280');
  await key('Enter');
  ok(await ev(`${ta(A.id)}.value === ${JSON.stringify(`${msgMark} 先跑相关单测，贴出结果再下结论`)} && document.querySelector('[data-term="${A.id}"] .ms-snippets').hidden`), '; in the composer inserts the message text without sending');
  ok(got(runA, msgMark) === 1, 'picking a ; snippet sends nothing');

  // One message to A alone, then A and B.
  await clearBox(A.id);
  await type('SOLO-' + mark);
  await key('Enter');
  await wait(() => got(runA, 'SOLO-' + mark) === 1, 'solo message');
  turn(runA);
  ok(await ev(`!document.querySelector('[data-term="${A.id}"] .ms-to').hidden`), 'the 发送对象 chip shows while another Agent can take the message');
  await click(`document.querySelector('[data-term="${A.id}"] .ms-to')`);
  await until(`${byText('.menu [role=menuitemcheckbox]', '本 Agent')}`, 'target menu');
  // Rows follow the workspace's Agent order (the preset's Codex Agent too).
  const rowB = await ev(`1 + [...__loom.app.agents.values()].filter((a) => a.run !== ${JSON.stringify(runA)}).map((a) => a.run).indexOf(${JSON.stringify(runB)})`);
  // U12: a CLI typed by hand in a terminal of this workspace is a target too
  // (its row is run:terminal:<id>, never checked by default); the managed
  // rows are what this scenario counts.
  const managedRows = `[...document.querySelectorAll('.menu [role=menuitemcheckbox]')].filter((r) => !r.dataset.itemKey.startsWith('run:terminal:'))`;
  ok(await ev(`(() => { const rows = ${managedRows}; return rows.length === 3 && rows.map((r) => r.getAttribute('aria-checked')).join() === 'true,false,false'; })()`), 'target menu: own Agent checked, the other two offered');
  ok(await ev(`(() => { const manual = [...document.querySelectorAll('.menu [role=menuitemcheckbox]')].filter((r) => r.dataset.itemKey.startsWith('run:terminal:')); return manual.length === __loom.term.unmanagedAgents().length && manual.every((r) => r.getAttribute('aria-checked') === 'false'); })()`), 'U12: every hand-started CLI of the workspace is offered, unchecked');
  // FT137-02: every menu row reads exactly like the Agent's sidebar row
  // (title plus the shared same-name suffix), never a numbering of its own.
  // Whether a suffix shows depends on the start minutes, so only equality is
  // asserted here; the suffix rule itself is sidebar-model.test.mjs.
  const named = await ev(`${managedRows}.map((b) => {
    const run = b.dataset.itemKey.slice(4), term = __loom.app.agents.get(run)?.terminal;
    const side = document.querySelector('#sidebar [data-id="agent:' + term + '"]');
    return { menu: b.dataset.itemLabel.replace('（本 Agent）', ''), side: (side?.title || '').split('\\n')[0] };
  })`);
  ok(named.length === 3 && named.every((x) => x.side && x.menu === x.side) && !named.some((x) => / #\d+$/.test(x.menu)), 'FT137-02: the multi-send menu names each Agent as its sidebar row does: ' + JSON.stringify(named));
  await click(`[...document.querySelectorAll('.menu [role=menuitemcheckbox]')][${rowB}]`);
  await until(`document.querySelector('[data-term="${A.id}"] .ms-to').textContent.includes('发给 2 个')`, 'chip counts two');
  const inA = (sel) => `document.querySelector('[data-term="${A.id}"] ${sel}')`;
  ok(await ev(`${inA('.dq-send')}.textContent.trim() === '发送给 2 个' && !${inA('.ms-clear')}.hidden`), 'FT102-01: the send button says 发送给 2 个 and the choice has a one-click clear');
  await snapshot('composer-targets-1280');
  await key('Escape');
  await until('!document.querySelector(".menu")', 'target menu closed');
  await openComposer(A.id);
  await type('MULTI-' + mark);
  await key('Enter');
  await wait(() => got(runA, 'MULTI-' + mark) === 1 && got(runB, 'MULTI-' + mark) === 1, 'both Agents got the message');
  await until(`(${status(A.id)}).includes('已发给 2 个')`, 'summary for two');
  ok(true, 'one Enter delivers to both Agents, each once; the summary says 已发给 2 个');
  ok(await ev(`${inA('.ms-to')}.textContent === '多发' && ${inA('.dq-send')}.textContent.trim() === '发送' && ${inA('.ms-clear')}.hidden && !${inA('.ms-again')}.hidden`), 'FT102-01: after the multi-send the composer is back to this Agent and offers 再发给同一组（⌥↩）');
  ok(await ev(`${inA('.ms-detail-toggle')}.textContent === '明细（2）' && ${inA('.ms-detail')}.hidden && ${inA('.ms-detail')}.children.length === 2`), 'FT102-02: 明细 lists both targets, folded when nothing failed');
  turn(runA, runB);

  // History: B keeps what it got, ⌥↑ walks every Agent's.
  await openComposer(B.id);
  await arrow('ArrowUp');
  ok(await ev(`${ta(B.id)}.value === ${JSON.stringify('MULTI-' + mark)}`), '↑ in an empty composer recalls this Agent\'s last message');
  await arrow('ArrowUp');
  ok(await ev(`${ta(B.id)}.value === ${JSON.stringify('MULTI-' + mark)}`), '↑ stops at this Agent\'s oldest message');
  await ev(`(() => { const t = ${ta(B.id)}; t.setSelectionRange(t.value.length, t.value.length); })()`);
  await arrow('ArrowDown');
  ok(await ev(`${ta(B.id)}.value === ''`), '↓ at the end walks back to the empty box');
  await arrow('ArrowUp', true);
  await arrow('ArrowUp', true);
  ok(await ev(`${ta(B.id)}.value === ${JSON.stringify('SOLO-' + mark)}`), '⌥↑ walks every Agent\'s sent messages');
  const hostIdent = () => ev(`(async () => (await import('/js/state.js')).hostIdentity())()`);
  // In the real-daemon (non-shell) browser the per-host identity is the
  // health host name in app.pageHostName; rewriting it simulates BG22-01's
  // reused tunnel port: another machine behind the same origin, with no change
  // to the network route. Product reads it through hostIdentity().
  const setHostName = (h) => ev(`__loom.app.pageHostName = ${JSON.stringify(h)}`);
  const historyKey = 'loom.sentHistory:' + encodeURIComponent(await hostIdent());
  ok(await ev(`JSON.parse(localStorage.getItem(${JSON.stringify(historyKey)}))[${JSON.stringify(runB)}].map((e) => e.text).join() === ${JSON.stringify('MULTI-' + mark)} && !localStorage.getItem('loom.sentHistory')`), 'history is kept per host and Agent in localStorage');
  // BG22-01: another host served from this origin (a reused tunnel port)
  // gets none of it; back on this host it is all there.
  const realHost = await hostIdent();
  await clearBox(B.id);
  await setHostName('other-host-' + mark);
  await arrow('ArrowUp', true);
  ok(await ev(`${ta(B.id)}.value === ''`), '⌥↑ on another host behind the same origin recalls nothing');
  await setHostName(realHost);
  await arrow('ArrowUp', true);
  ok(await ev(`${ta(B.id)}.value === ${JSON.stringify('MULTI-' + mark)}`), 'back on this host ⌥↑ recalls its messages');

  await clearBox(B.id);

  // B waits on a permission question: it queues there (D69), A gets it now.
  hook(runB, 'PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'cat README.md' } });
  await wait(async () => (await stateOf(runB)) === 'waiting', 'B waits');
  await openComposer(A.id);
  await type('HOLD-' + mark);
  await key('Enter', { alt: true }); // ⌥↩: once more to the last group
  await until(`(${status(A.id)}).includes('1 个在等你回答')`, 'summary names the waiting Agent');
  // FT102-02: who queued, and that one's queue (not this Agent's).
  await click(inA('.ms-detail-toggle'));
  await until(`!${inA('.ms-detail')}.hidden`, 'detail open');
  const holdRows = await ev(`[...${inA('.ms-detail')}.children].map((li) => ({ run: li.dataset.run, kind: li.dataset.kind, text: li.textContent, queue: !!li.querySelector('.dq-last-act') }))`);
  ok(holdRows.length === 2 && holdRows.find((r) => r.run === runB)?.kind === 'queued' && /已排队（Agent 在等你回答/.test(holdRows.find((r) => r.run === runB).text) && holdRows.find((r) => r.run === runB).queue
    && holdRows.find((r) => r.run === runA)?.kind === 'delivered' && !holdRows.find((r) => r.run === runA).queue, 'FT102-02: the rows say A 已送达 and B 已排队（在等你回答）, with 查看队列 on B');
  ok(await ev(`${inA('.dq-queue-open')}.hidden`), 'the composer\'s own 查看队列 (this Agent\'s queue) is not offered for a multi-send');
  await snapshot('composer-detail-1280');
  await click(`${inA(`.ms-detail li[data-run="${runB}"] .dq-last-act`)}`);
  await until(`document.querySelector('.dialog')?.textContent.includes(${JSON.stringify('HOLD-' + mark)})`, 'B\'s queue dialog');
  ok(true, '查看队列 on B\'s row opens B\'s queue with the held message');
  await key('Escape');
  await until('!document.querySelector(".dialog")', 'queue dialog closed');
  await wait(() => got(runA, 'HOLD-' + mark) === 1, 'A got the held message', 5000);
  await sleep(1200); // one more queue tick for B
  ok(got(runA, 'HOLD-' + mark) === 1 && got(runB, 'HOLD-' + mark) === 0, 'a waiting Agent gets nothing typed into its question; the other one gets it');
  hook(runB, 'PostToolUse', { tool_name: 'Bash' }); hook(runB, 'Stop');
  turn(runA);
  await wait(() => got(runB, 'HOLD-' + mark) === 1, 'queued message delivered after the question');
  turn(runB);
  ok(true, 'the queued message reaches B once it is done');

  // B's request fails once: retry re-sends to B only.
  await ev(`(() => { window.__plainFetch = window.fetch; window.fetch = (u, o) => { if (o?.method === 'POST' && String(u).includes(${JSON.stringify(`/api/agents/${runB}/queue`)})) { window.fetch = window.__plainFetch; return Promise.resolve(new Response(JSON.stringify({ error: '服务暂时不可用', notSent: true }), { status: 503, headers: { 'Content-Type': 'application/json' } })); } return window.__plainFetch(u, o); }; })()`);
  await openComposer(A.id);
  await click(inA('.ms-again')); // 再发给同一组: back in the picker for one send
  await until(`${inA('.ms-to')}.textContent.includes('发给 2 个')`, 'group taken again');
  await ev(`${ta(A.id)}.focus()`);
  await type('RETRY-' + mark);
  await key('Enter');
  await until(`(${status(A.id)}).includes('1 个失败') && !document.querySelector('[data-term="${A.id}"] .dq-retry').hidden`, 'partial failure with retry');
  ok(await ev(`(() => { const r = ${inA('.dq-retry')}.textContent, d = ${inA('.ms-detail')}; return /^重试 1 个（.+）$/.test(r) && !d.hidden && d.querySelector('li[data-kind="failed"]')?.dataset.run === ${JSON.stringify(runB)}; })()`), 'FT102-02: the retry says 重试 1 个（B）and 明细 opens on its own with B failed');
  await click(`document.querySelector('[data-term="${A.id}"] .dq-retry')`);
  await wait(() => got(runB, 'RETRY-' + mark) === 1 && got(runA, 'RETRY-' + mark) === 1, 'retry reached B', 5000);
  await until(`(${status(A.id)}).includes('已发给 2 个')`, 'summary after retry');
  await sleep(300);
  ok(got(runA, 'RETRY-' + mark) === 1 && (await api('GET', `/api/agents/${runA}/queue`)).items.every((it) => !it.text.includes('RETRY-')), 'retry re-sends only to the failed Agent; A got it once and has no second copy queued');
  turn(runA, runB);

  // FT102-01, the reported case: the next message after a multi-send goes
  // to this Agent only.
  await ev(`${ta(A.id)}.focus()`);
  await type('ALONE-' + mark);
  await key('Enter');
  await wait(() => got(runA, 'ALONE-' + mark) === 1, 'A got the next message', 5000);
  await sleep(1200);
  ok(got(runB, 'ALONE-' + mark) === 0 && await ev(`${inA('.ms-again')}.hidden && ${inA('.ms-detail-toggle')}.hidden`), 'FT102-01: the message after a multi-send reaches this Agent only; the group offer is gone');
  turn(runA);

  // B is closed after it was picked: the send reports it, then drops it.
  await click(inA('.ms-to'));
  await until(`${byText('.menu [role=menuitemcheckbox]', '本 Agent')}`, 'target menu again');
  await click(`[...document.querySelectorAll('.menu [role=menuitemcheckbox]')][${rowB}]`);
  await key('Escape');
  await until(`${inA('.ms-to')}.textContent.includes('发给 2 个')`, 'B picked again');
  await api('DELETE', `/api/terminals/${B.id}`);
  const errorsBeforeGone = errors.length;
  await openComposer(A.id);
  await type('GONE-' + mark);
  await key('Enter');
  await until(`(${status(A.id)}).includes('1 个失败')`, 'gone target reported');
  // loomd may still hold it for A's just-finished turn: at most one tick.
  await wait(() => got(runA, 'GONE-' + mark) === 1, 'the remaining Agent still gets the message', 5000);
  await until(`document.querySelector('[data-term="${A.id}"] .ms-to').textContent === '多发'`, 'gone target leaves the selection');
  ok(true, 'an Agent closed between picking and sending fails visibly once, then leaves the selection');
  // The send to the closed Agent is the 404 Chromium logs; nothing else.
  const goneErrors = errors.splice(errorsBeforeGone);
  ok(goneErrors.length <= 1 && goneErrors.every((e) => e.includes('404')), 'the only page error of that send is the refused request');
  // FT137-04: a sentence sent to two Agents five times this week becomes a
  // 「存为常用话术」 suggestion while no message command exists. The real
  // sends above recorded their send times; the repeated sentence is seeded
  // under another host so this page reads it fresh.
  const realHistoryKey = 'loom.sentHistory:' + encodeURIComponent(await hostIdent());
  ok(await ev(`JSON.parse(localStorage.getItem(${JSON.stringify(realHistoryKey)}))[${JSON.stringify(runA)}].every((e) => Array.isArray(e.times) && e.times.length >= 1 && e.times.at(-1) === e.at)`), 'each sent message keeps when it was sent');
  const say = 'SAY-' + mark + ' 按 P7 自检后再汇报';
  const sayHost = 'say-host-' + mark;
  await ev(`(() => { const now = Date.now(); localStorage.setItem('loom.sentHistory:' + encodeURIComponent(${JSON.stringify(sayHost)}), JSON.stringify({
    r1: [{ at: now - 1000, text: ${JSON.stringify(say)}, times: [now - 3000, now - 2000, now - 1000] }],
    r2: [{ at: now - 1500, text: ${JSON.stringify(say)}, times: [now - 2500, now - 1500] }] })); })()`);
  await setHostName(sayHost);
  const messages = (await api('GET', `/api/quick-commands?projectId=${projectId}`)).project.filter((x) => x.kind === 'message');
  for (const m of messages) await api('DELETE', `/api/quick-commands/${m.id}`);
  // A composer reads the message list when it opens.
  await clearBox(A.id);
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(A.id)}, false))`);
  await openComposer(A.id);
  await until(`(async () => (await import('/js/quickcommands.js')).messageCommands(__loom.app.ws.projectId)?.length === 0)()`, 'message list read anew');
  await type(';');
  await until(`${byText(`[data-term="${A.id}"] .ms-snippets li`, '存为常用话术')}`, '; offers the repeated sentence');
  ok(await ev(`document.querySelector('[data-term="${A.id}"] .ms-snippets').textContent.includes('近 7 天 5 次')`), '; with no message command lists the sentence sent five times');
  await key('Enter');
  await until(q('.qc-dialog'), 'message form from ;');
  ok(await ev(`document.querySelector('.qc-dialog select[aria-label="类型"]').value === 'message' && document.querySelector('.qc-dialog textarea[aria-label="消息内容"]').value === ${JSON.stringify(say)} && ${ta(A.id)}.value === ''`), 'picking it opens the message form with the text; the ; is gone and nothing is sent');
  await key('Escape');
  await until('!document.querySelector(".qc-dialog")', 'form cancelled');
  ok(got(runA, say) === 0, 'a suggestion never sends');
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'palette for sentence suggestions');
  await type('运行常用命令');
  await until(`${byText('.palette li', '运行常用命令…')}`, 'quick command entry');
  await key('Enter');
  await until(`${byText('#qc-pal-list li', '存为常用话术')}`, 'palette sentence suggestion');
  ok(await ev(`${byText('#qc-pal-list li', '存为常用话术')}.textContent.includes('近 7 天发给 2 个 Agent，共 5 次')`), 'the palette lists the sentence under 这几天常运行的命令');
  await click(byText('#qc-pal-list li', '存为常用话术'));
  await until(q('.qc-dialog'), 'message form from the palette');
  ok(await ev(`document.querySelector('.qc-dialog textarea[aria-label="消息内容"]').value === ${JSON.stringify(say)}`), 'the palette opens the same message form');
  await key('Escape');
  await until('!document.querySelector(".qc-dialog")', 'form cancelled');
  await setHostName(realHost);
  for (const m of messages) await api('POST', '/api/quick-commands', { scope: 'project', projectId, name: m.name, kind: 'message', text: m.text });
  await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(A.id)}, false))`);

  // ---- FT142-02: a quick command the dialog guard refused goes to A's queue ----
  // A waits on a permission prompt; the shell command typed into it would
  // answer the prompt, so loomd refuses it. 答完后自动发 queues it, held
  // while A waits and works, delivered once A's turn is done.
  const qcMark = 'QCQ-' + mark;
  const qcCommand = { kind: 'shell', target: 'current', cwd: { kind: 'project' }, command: qcMark, appendEnter: true };
  hook(runA, 'UserPromptSubmit', { prompt: 'fixture turn' });
  hook(runA, 'PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'rm -rf build' } });
  await until(`__loom.term.paneOf(${JSON.stringify(A.id)})?.card()?.state === 'waiting'`, 'A waits on a permission');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(A.id)})`);
  const errorsBeforeQueue = errors.length;
  await ev(`void (window.__qcQueue = import('/js/quickcommands.js').then(m => m.runQuickCommand(${JSON.stringify(qcCommand)})))`);
  await until(`document.querySelector('[role=dialog]:not([hidden])')?.textContent.includes('当前是 Agent 会话')`, 'Agent session confirmation for A');
  await click(byText('[role=dialog]:not([hidden]) footer button', '发送'));
  ok(await ev(`(async () => await window.__qcQueue)()`) === false && got(runA, qcMark) === 0, 'the guard refused the command: A got nothing');
  const queueToast = byText('.toast', `常用命令「${qcMark}」：`);
  await until(`${queueToast}?.querySelector('.toast-action')?.textContent === '答完后自动发'`, 'the refusal toast offers the queue');
  await click(`${queueToast}.querySelector('.toast-action')`);
  await wait(async () => (await api('GET', `/api/agents/${runA}/queue`)).items.some((it) => it.text === qcMark && it.source === 'quick-command' && it.submit), 'queued for A with its Enter');
  await sleep(300);
  ok(got(runA, qcMark) === 0, 'held in the queue while the permission prompt is open');
  hook(runA, 'PostToolUse', { tool_name: 'Bash', tool_input: { command: 'rm -rf build' }, tool_response: { stdout: '' } });
  hook(runA, 'Stop');
  await wait(() => got(runA, qcMark) === 1, 'delivered once the turn is done', 10000);
  ok(true, 'after the dialog the queue delivers the command once');
  errors.splice(errorsBeforeQueue, Infinity, ...errors.slice(errorsBeforeQueue).filter((e) => !e.includes('status of 409')));

  // ---- FT32-04 suggestions, FT43-04 recently used: a second Project ----
  // with no commands; real bash blocks (OSC 133) are the only input.
  const root2 = `${env.HOME}/repo2`, sub2 = `${root2}/sub*[dir]?`;
  fs.mkdirSync(sub2, { recursive: true });
  const project2 = await api('POST', '/api/projects', { name: '建议项目', path: root2 });
  const ws2 = project2.workspace.id;
  pid2 = project2.project.id;
  const sugMark = 'SUG-' + mark;
  const sugCommand = `printf '%s\\n' ${sugMark}`;
  // The page reads its Project list at boot.
  await page.send('Page.reload', {});
  await until('document.documentElement.dataset.ready==="1" && __loom.app.workspaces.length === 2', 'page reloaded with two Projects');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2)} && __loom.app.ui.ctx`, 'second workspace');
  const shell2 = await ev(`__loom.term.newTerminal(${JSON.stringify(root2)}).then((i) => i.id)`);
  const blocksOf = `[...(__loom.term.paneOf(${JSON.stringify(shell2)})?.blocks?.recs?.values() || [])].map((r) => r.b)`;
  await until(`${blocksOf}.some((b) => b.state === 'prompt')`, 'shell integration prompt');
  await api('POST', `/api/terminals/${shell2}/input`, { data: `cd '${sub2}'\n` });
  for (const c of [sugCommand, sugCommand, sugCommand, 'false', 'false', 'false', 'true', 'true']) {
    await api('POST', `/api/terminals/${shell2}/input`, { data: c + '\n' });
  }
  await until(`${blocksOf}.filter((b) => b.state === 'done').length >= 9`, 'nine finished blocks');
  ok(await ev(`${blocksOf}.filter((b) => b.command === ${JSON.stringify(sugCommand)} && b.exit === 0 && b.cwd === ${JSON.stringify(sub2)} && b.started).length === 3`), 'real bash reports the command, exit 0, cwd and start time in its blocks');

  // ＋ menu: the suggestion and 新建常用命令…, not the failing or twice-run ones.
  await ev(`__loom.term.openAddMenu()`);
  await until(`${byText('.menu [role=menuitem]', '存为常用命令：' + sugCommand)}`, '+ menu suggestion');
  ok(await ev(`(() => { const t = document.querySelector('.menu').textContent; return t.includes('近 7 天运行 3 次') && t.includes('新建常用命令…') && !t.includes('存为常用命令：false') && !t.includes('存为常用命令：true'); })()`), '＋ menu suggests the command run three times with exit 0, and offers 新建常用命令…');
  await snapshot('plus-menu-suggest-1280');
  await click(byText('.menu [role=menuitem]', '存为常用命令：' + sugCommand));
  await until(q('.qc-dialog'), 'prefilled dialog from the ＋ menu');
  const draft = await ev(`(() => { const d = document.querySelector('.qc-dialog'); return { command: d.querySelector('textarea[aria-label="命令内容"]').value, name: d.querySelector('input[aria-label="名称"]').value,
    cwd: d.querySelector('select[aria-label="运行目录"]').value, path: d.querySelector('input[aria-label="具体目录路径"]').value, scope: d.querySelector('select[aria-label="作用域"]').value }; })()`);
  ok(draft.command === sugCommand && draft.name === sugCommand && draft.cwd === 'path' && draft.path === sub2 && draft.scope === pid2, 'the form is filled with the exact command text, its directory and this Project');
  ok(readAgentLog().indexOf(sugMark) === -1 && (await projectList2()).length === 0, 'nothing ran and nothing was saved yet');
  // The directory goes away before Save: the form shows why and keeps
  // everything; switching to the Project root saves exactly one command.
  fs.rmSync(sub2, { recursive: true });
  const errorsBeforeMissing = errors.length;
  await click(byText('.dialog footer .btn', '保存'));
  await until(`document.querySelector('.qc-dialog .error-text')?.textContent.includes('目录不存在')`, 'missing directory refused');
  ok((await projectList2()).length === 0, 'a refused save leaves nothing behind');
  const missingErrors = errors.splice(errorsBeforeMissing);
  ok(missingErrors.length <= 1 && missingErrors.every((e) => e.includes('400')), 'the only page error of that save is the refused request');
  await ev(`(() => { const k = document.querySelector('.qc-dialog select[aria-label="运行目录"]'); k.value = 'project'; k.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await click(byText('.dialog footer .btn', '保存'));
  await until('!document.querySelector(".qc-dialog")', 'suggestion saved');
  const saved2 = await projectList2();
  ok(saved2.length === 1 && saved2[0].command === sugCommand && saved2[0].cwd.kind === 'project', 'after the fix one save stores one command');

  // Palette: the saved one is no longer suggested; 新建常用命令… stays while
  // there are fewer than three. Then use it and see it under 最近用过.
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'palette in the second Project');
  await type('运行常用命令');
  await until(`${byText('.palette li', '运行常用命令…')}`, 'quick command entry');
  await key('Enter');
  await until(`${byText('#qc-pal-list li', '新建常用命令…')}`, 'palette 新建常用命令…');
  ok(await ev(`!document.querySelector('#qc-pal-list').textContent.includes('存为常用命令') && !document.querySelector('#qc-pal-list').textContent.includes('最近用过')`), 'palette: a saved command is not suggested again; nothing used yet');
  await key('Enter'); // the saved command is the first option
  await wait(async () => (await ev(termText(shell2))).split(sugMark).length - 1 >= 7, 'command typed into the shell');
  await until(`Number.isFinite(JSON.parse(localStorage.getItem('loom.quickCommands.recent.self') || '{}')[${JSON.stringify(saved2[0].id)}])`, 'successful command receipt recorded before reopening the palette');
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'palette again');
  await type('运行常用命令');
  await until(`${byText('.palette li', '运行常用命令…')}`, 'quick command entry');
  await key('Enter');
  await until(`${byText('#qc-pal-list li.qc-sec', '最近用过')}`, '最近用过 section');
  ok(await ev(`(() => { const li = [...document.querySelectorAll('#qc-pal-list li')]; const t = li.map((x) => x.className === 'qc-sec' ? '#' + x.textContent : x.getAttribute('aria-label')?.split('，')[0]); return t[0] === '#最近用过' && t[1] === '最近用过' && t[2] === '#全部常用命令' && t[3] === ${JSON.stringify(sugCommand)}; })()`), 'palette: 最近用过 on top, the full list below in its order');
  ok(await ev(`(() => { const raw = localStorage.getItem('loom.quickCommands.recent.self'), v = JSON.parse(raw); return Object.keys(v)[0] === ${JSON.stringify(saved2[0].id)} && Object.values(v).every(Number.isFinite) && !raw.includes(${JSON.stringify(sugMark)}); })()`), 'only command ids and times are stored, newest first');
  await snapshot('palette-recent-1280');
  await key('Escape');

  // Settings shows suggestions too: one more command run three times.
  // FT144-02: in two directories, so the draft runs in the current terminal.
  await api('POST', `/api/terminals/${shell2}/input`, { data: `cd '${root2}'\n` });
  for (let i = 0; i < 3; i++) {
    if (i === 2) await api('POST', `/api/terminals/${shell2}/input`, { data: `mkdir -p other && cd other\n` });
    await api('POST', `/api/terminals/${shell2}/input`, { data: `printf 'B-%s\\n' ${mark}\n` });
  }
  await until(`${blocksOf}.filter((b) => b.command === ${JSON.stringify(`printf 'B-%s\\n' ${mark}`)} && b.state === 'done').length === 3`, 'three more blocks');
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'palette for settings');
  await type('打开设置');
  await until(`${byText('.palette li', '打开设置')}`, 'settings command');
  await key('Enter');
  await until(q('.settings-page'), 'settings page');
  await click(byText('.settings-tab', '常用命令'));
  await until(q('.qc-suggest'), 'settings suggestions');
  ok(await ev(`(() => { const b = document.querySelector('.qc-suggest'); return b.textContent.includes(${JSON.stringify(`printf 'B-%s\\n' ${mark}`)}) && !b.textContent.includes(${JSON.stringify(sugCommand)}); })()`), 'settings suggests only commands that are not saved yet');
  await snapshot('settings-suggest-1280');
  await click(`document.querySelector('.qc-suggest button')`);
  await until(q('.qc-dialog'), 'settings opens the prefilled form');
  ok(await ev(`document.querySelector('.qc-dialog textarea[aria-label="命令内容"]').value === ${JSON.stringify(`printf 'B-%s\\n' ${mark}`)}`), 'settings 存为常用命令 fills the form');
  ok(await ev(`document.querySelector('.qc-dialog select[aria-label="运行目录"]').value === 'current' && document.querySelector('.qc-dialog .qc-dirs')?.textContent === '这条命令在 2 个目录里跑过：repo2、other'`), 'FT144-02: a command run in two directories is saved to run in the current terminal, and the form says where it ran');
  await key('Escape');
  await until('!document.querySelector(".qc-dialog")', 'form cancelled');
  ok((await projectList2()).length === 1, 'cancelling saves nothing');
  // FT144-02 with the page's task list: both directories are inside one
  // task worktree, so the form names that worktree once.
  await ev(`__loom.app.ws.tasks = [...(__loom.app.ws.tasks || []), { name: 'probe', roots: [${JSON.stringify(root2)}] }]`);
  await click(`document.querySelector('.qc-suggest button')`);
  await until(q('.qc-dialog'), 'settings form again');
  ok(await ev(`document.querySelector('.qc-dialog .qc-dirs')?.textContent === '这条命令在 1 个目录里跑过：repo2'`), 'FT144-02: runs inside a task worktree are named by that worktree');
  await key('Escape');
  await until('!document.querySelector(".qc-dialog")', 'form cancelled again');
  await ev(`__loom.app.ws.tasks = __loom.app.ws.tasks.filter((t) => t.name !== 'probe')`);
  await click(q('.settings-back'));
  await until('document.querySelector("#settings")?.hidden', 'settings closed');
  await api('DELETE', `/api/quick-commands/${saved2[0].id}`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)}`, 'first workspace again');

  // ---- settings section ----
  // Plain Ctrl+, is intentionally left to a focused terminal on non-Mac, so
  // reach the settings command through the palette like a terminal user does.
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'command palette for settings');
  await type('打开设置');
  await until(`${byText('.palette li', '打开设置')}`, 'settings command');
  await key('Enter');
  await until(q('.settings-page'), 'settings page');
  await click(byText('.settings-tab', '常用命令'));
  await until(q('.qc-row'), 'quick command rows');
  ok(await ev(`document.querySelectorAll('.qc-row').length === 7 && document.querySelector('.settings-content').textContent.includes('快速命令项目')`), 'settings lists all seven Project commands with their scope');
  ok(await ev(`(() => { const r = [...document.querySelectorAll('.qc-row')].find((x) => x.textContent.includes('自检汇报')); return !!r && r.querySelector('.qc-badge').textContent === '消息' && r.textContent.includes('发给当前 Agent'); })()`), 'settings shows the message command as 消息 · 发给当前 Agent');

  // Settings CRUD and ordering through the real dialog.
  const rowOf = (name) => `[...document.querySelectorAll('.qc-row')].find((r) => r.textContent.includes(${JSON.stringify(name)}))`;
  const projectList = async () => (await api('GET', `/api/quick-commands?projectId=${projectId}`)).project;
  await click(byText('.qc-toolbar button', '新建常用命令'));
  await until(q('.qc-dialog'), 'new quick command dialog');
  await ev(`(() => {
    const i = document.querySelector('.qc-dialog input[aria-label="名称"]'); i.value = 'UI 新建命令'; i.dispatchEvent(new Event('input', { bubbles: true }));
    const t = document.querySelector('.qc-dialog textarea[aria-label="命令内容"]'); t.value = 'echo UI-MARK'; t.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await click(byText('.dialog footer .btn', '保存'));
  await until('!document.querySelector(".qc-dialog")', 'new command saved');
  await wait(async () => (await projectList()).some((x) => x.name === 'UI 新建命令'), 'API created the settings command');
  ok(true, 'settings dialog created a Project shell command');

  await click(byText('.qc-toolbar button', '新建常用命令'));
  await until(q('.qc-dialog'), 'new message dialog');
  await ev(`(() => {
    const i = document.querySelector('.qc-dialog input[aria-label="名称"]'); i.value = 'UI 新建话术'; i.dispatchEvent(new Event('input', { bubbles: true }));
    const k = document.querySelector('.qc-dialog select[aria-label="类型"]'); k.value = 'message'; k.dispatchEvent(new Event('change', { bubbles: true }));
    const t = document.querySelector('.qc-dialog textarea[aria-label="消息内容"]'); t.value = '按 review 意见改完自检'; t.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  ok(await ev(`document.querySelector('.qc-dialog textarea[aria-label="命令内容"]').closest('.form-row').hidden && document.querySelector('.qc-dialog select[aria-label="运行目录"]').closest('.form-row').hidden`), 'message dialog hides the shell and directory fields');
  await snapshot('message-dialog-1280');
  await click(byText('.dialog footer .btn', '保存'));
  await until('!document.querySelector(".qc-dialog")', 'message saved');
  const savedMessage = await wait(async () => (await projectList()).find((x) => x.name === 'UI 新建话术'), 'API created the message');
  ok(savedMessage.kind === 'message' && savedMessage.text === '按 review 意见改完自检' && savedMessage.target === 'current', 'settings dialog created a message command');
  await api('DELETE', `/api/quick-commands/${savedMessage.id}`);
  // The list re-reads after each save (「正在读取…」 replaces the rows), so
  // the next click waits for that read to finish, not only for the API.
  await until(`${rowOf('UI 新建命令')} && !document.querySelector('.qc-list').textContent.includes('正在读取')`, 'settings list re-read after the message save');
  await click(`${rowOf('UI 新建命令')}.querySelector('button[title="编辑"]')`);
  await until(q('.qc-dialog'), 'edit quick command dialog');
  await ev(`(() => { const i = document.querySelector('.qc-dialog input[aria-label="名称"]'); i.value = 'UI 改名命令'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(byText('.dialog footer .btn', '保存'));
  await until('!document.querySelector(".qc-dialog")', 'command renamed');
  await wait(async () => (await projectList()).some((x) => x.name === 'UI 改名命令'), 'API renamed the settings command');
  await until(rowOf('UI 改名命令'), 'settings list shows the renamed command');
  ok(true, 'settings dialog edited the command name');

  const beforeOrder = await projectList();
  const editedIndex = beforeOrder.findIndex((x) => x.name === 'UI 改名命令');
  await click(`${rowOf('UI 改名命令')}.querySelector('button[title="上移"]')`);
  await wait(async () => (await projectList()).findIndex((x) => x.name === 'UI 改名命令') === editedIndex - 1, 'API persisted the new order');
  const movedOrder = (await projectList()).map((x) => x.name);
  await until(`(() => { const names = ${JSON.stringify(movedOrder)}; const shown = [...document.querySelectorAll('.qc-row .qc-title')].map((t) => t.textContent).filter((n) => names.includes(n)); return shown.join('\\n') === names.join('\\n'); })()`, 'settings list shows the new order');
  ok(true, 'settings up/down buttons persist the command order');

  // FT141-01: delete at once, 撤销 puts the same id back in the same place.
  const undoToast = (name) => `[...document.querySelectorAll('.toast.has-action')].find((t) => t.textContent.includes(${JSON.stringify('已删除「' + name + '」')}))`;
  const listed = await projectList();
  const deleted = listed.find((x) => x.name === 'UI 改名命令');
  await click(`${rowOf('UI 改名命令')}.querySelector('button[title="删除"]')`);
  await wait(async () => !(await projectList()).some((x) => x.id === deleted.id), 'API deleted the settings command');
  ok(!(await ev(q('.dialog'))) && await ev(`!!(${undoToast('UI 改名命令')})`), 'settings delete removes at once (no confirm) and offers 撤销');
  await click(`${undoToast('UI 改名命令')}.querySelector('.toast-action')`);
  await wait(async () => (await projectList()).map((x) => x.id).join() === listed.map((x) => x.id).join(), 'API restored the command in place');
  const back = (await projectList()).find((x) => x.id === deleted.id);
  ok(JSON.stringify({ ...back }) === JSON.stringify({ ...deleted }), '撤销 restores the same id, fields and position');
  await until(`${rowOf('UI 改名命令')} && !document.querySelector('.qc-list').textContent.includes('正在读取')`, 'settings list shows the restored command');
  // Restored elsewhere (another window) between the delete and the click: 撤销 says so and adds nothing.
  await click(`${rowOf('UI 改名命令')}.querySelector('button[title="删除"]')`);
  await wait(async () => !(await projectList()).some((x) => x.id === deleted.id), 'API deleted the command again');
  await api('POST', '/api/quick-commands/restore', { ...deleted, scope: 'project', projectId, index: listed.findIndex((x) => x.id === deleted.id) });
  const errorsBeforeTwice = errors.length;
  await click(`${undoToast('UI 改名命令')}.querySelector('.toast-action')`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已经恢复过'))`, '撤销 after another restore says it is back already');
  const twiceErrors = errors.splice(errorsBeforeTwice);
  ok(twiceErrors.length <= 1 && twiceErrors.every((e) => e.includes('409')), 'the only page error of that 撤销 is the refused (409) request');
  ok((await projectList()).filter((x) => x.id === deleted.id).length === 1, 'a second 撤销 adds no copy');
  await click(`${rowOf('UI 改名命令')}.querySelector('button[title="删除"]')`);
  await wait(async () => !(await projectList()).some((x) => x.name === 'UI 改名命令'), 'API deleted the settings command');
  ok(true, 'settings delete removed the command');
  await snapshot('settings-1280');

  // ---- 导出配置 / 导入配置 (FT28-01) at the settings footer ----
  const dl = `${runtime}/dl`;
  fs.mkdirSync(dl, { recursive: true });
  await page.send('Page.setDownloadBehavior', { behavior: 'allow', downloadPath: dl });
  // The last delete's 撤销 toast sits over the footer's buttons until it times out.
  await until(`!(${undoToast('UI 改名命令')})`, 'the delete\'s 撤销 toast is gone', 20000);
  await click(byText('.settings-foot button', '导出配置…'));
  const exported = await wait(() => fs.readdirSync(dl).find((f) => /^argo-config-\d{4}-\d\d-\d\d\.json$/.test(f)) || false, 'export file downloaded');
  const fileText = fs.readFileSync(`${dl}/${exported}`, 'utf8');
  const file = JSON.parse(fileText);
  ok(file.format === 'argo-config' && file.machines[0].sections.quickCommands.some((e) => e.label.endsWith('打印标记')) && file.page.settings.termFont === 14,
    '导出配置… saved one file with this host\'s quick commands and the page settings');
  ok(!fileText.includes(token) && fileText.includes('凭据需重新填写'), 'the export carries no token and says credentials must be filled in again');

  // Another host's state: the command is gone, the font differs.
  await api('DELETE', `/api/quick-commands/${shell.id}`);
  await ev('__loom.app.settings.termFont = 18');
  await page.send('Page.setInterceptFileChooserDialog', { enabled: true });
  const chooseExport = () => new Promise((resolve) => {
    const off = page.on('Page.fileChooserOpened', async (p) => {
      off?.();
      await page.send('DOM.setFileInputFiles', { files: [`${dl}/${exported}`], backendNodeId: p.backendNodeId });
      resolve();
    });
  });
  const sec = (label) => `[...document.querySelectorAll('.ct-sec')].find((x) => x.querySelector('.ct-head')?.textContent.includes(${JSON.stringify(label)}))`;
  // Dismiss the export confirmation toast sitting over .settings-foot before clicking 导入配置….
  await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove())`);
  const chosen = chooseExport();
  await click(byText('.settings-foot button', '导入配置…'));
  await chosen;
  await until(byText('.dialog h2', '导入配置'), 'import preview dialog');
  ok(await ev(`${sec('常用命令')}.querySelector('.ct-counts').textContent.includes('新增 1') && ${sec('页面设置')}.querySelector('.ct-counts').textContent.includes('不同 1')`),
    'the preview lists the missing command as 新增 and the font as 不同');
  // BG58-01: the command it would run is shown whole; the category starts unchecked.
  const quickBox = `${sec('常用命令')}.querySelector('input[type=checkbox]')`;
  ok(await ev(`!${quickBox}.checked && ${sec('常用命令')}.querySelector('.ct-runs').textContent.includes('会执行') && [...${sec('常用命令')}.querySelectorAll('pre.ct-code')].some((p) => p.textContent === ${JSON.stringify(`printf '${shellMark}\\n'`)})`),
    'a category that runs commands starts unchecked and shows each command whole');
  ok(await ev(`!document.querySelector('.ct-warn')`), 'nothing to run is announced while it is unchecked');
  await click(quickBox);
  ok(await ev(`document.querySelector('.ct-warn')?.textContent.includes('会在本地执行以下命令') && [...document.querySelectorAll('.ct-exec pre')].some((p) => p.textContent.includes(${JSON.stringify(shellMark)}))`),
    'checking it lists the command next to the confirm button');
  await snapshot('config-import-1280');
  // The host changes after the preview: the import is refused and re-previewed.
  await api('POST', '/api/quick-commands', { scope: 'global', name: '预览后新增', kind: 'shell', command: 'true', cwd: { kind: 'project' }, target: 'current' });
  await ev(`(() => { const s = ${sec('页面设置')}.querySelector('select.ct-over'); s.value = 'overwrite'; s.dispatchEvent(new Event('change')); })()`);
  await click(byText('.dialog footer .btn', '导入所选'));
  await until(`${byText('.dialog .error-text', '预览之后')}`, 'changed host refused');
  ok(!(await projectList()).some((x) => x.name === '打印标记'), 'nothing was written after the host changed under the preview');
  // Chromium logs the refused request; that 409 is the behaviour under test.
  const conflict409 = errors.findIndex((e) => e.includes('status of 409'));
  if (conflict409 >= 0) errors.splice(conflict409, 1);
  await click(byText('.dialog footer .btn', '导入所选'));
  await until(byText('.dialog h2', '导入完成'), 'import result');
  ok((await projectList()).some((x) => x.name === '打印标记') && await ev('__loom.app.settings.termFont === 14'), 'the confirmed import wrote the command and the page setting');
  const backup = await ev(`document.querySelector('.ct-note code')?.textContent || ''`);
  ok(backup.startsWith(`${env.XDG_STATE_HOME}/loom/config-backups/`) && fs.existsSync(`${backup}/quick-commands.json`), 'the result names the backup taken before the write');
  await click(byText('.dialog footer .btn', '完成'));
  await until('!document.querySelector(".dialog")', 'result closed');
  await until(q('.settings-page'), 'settings page after import');

  // ---- 900px: same three surfaces ----
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  await snapshot('settings-900');
  await click(q('.settings-back'));
  await until('document.querySelector("#settings")?.hidden', 'settings closed');
  await click(q('.tab-new'));
  await until(q('.menu'), 'narrow + menu');
  await snapshot('plus-menu-900');
  await key('Escape');
  await until('!document.querySelector(".menu")', 'menu closed');
  await key('P', { ctrl: true, shift: true });
  await until(q('.palette'), 'narrow command palette');
  await type('运行常用命令');
  await until(`${byText('.palette li', '运行常用命令…')}`, 'narrow command entry');
  await key('Enter');
  await until(q('#qc-pal-list'), 'narrow quick palette');
  await snapshot('quick-palette-900');
  await key('Escape');

  // ---- BG196-01..03 (D69): page writes never answer an Agent's dialog ----
  const tuiLog = (name) => { try { return fs.readFileSync(`${env.HOME}/${name}.log`, 'utf8'); } catch { return ''; } };
  const tuiReads = (name) => tuiLog(name).trim().split('\n').slice(1).map((l) => JSON.parse(l));
  const tui = async (profile, name) => {
    const t = await api('POST', '/api/agents', { ws: wsId, cwd: root, context: 'root:' + root, profile });
    await wait(() => tuiLog(name).startsWith('ready'), `${name} raw`);
    await until(`__loom.app.agents.has(${JSON.stringify(t.agent.run)})`, `${name} card`);
    await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(t)}, { placement: 'tab' })`);
    await until(`__loom.term.paneOf(${JSON.stringify(t.id)})?.agent`, `${name} pane`);
    return t;
  };
  const dialogAgent = await tui('Dialog Claude', 'dialog-claude');
  const promptAgent = await tui('Prompt Claude', 'prompt-claude');
  const bgErrors = errors.length;
  // BG196-03: the page's raw write is refused by loomd, whatever the page thinks.
  ok(await ev(`__loom.term.writeTo(${JSON.stringify(dialogAgent.id)}, 'y\\r')`) === false && await ev(`!!${byText('.toast', 'Agent 终端不接受页面直接写入')}`),
    'a raw page write into an Agent terminal is refused (BG196-03)');
  // BG196-01: the self-heal card after a finished rule, rendered for each run.
  // BG222-02/BG234-02: its 「续跑」 claims the error through /resume like the
  // drawer's button, so each run is put in a real upstream error first.
  await api('PUT', '/api/heal/rules', { rules: [{ id: 'bg196', match: '429', command: ['true'] }] });
  const failed = async (agentTerm) => {
    hook(agentTerm.agent.run, 'UserPromptSubmit', { prompt: 'fixture turn' });
    hook(agentTerm.agent.run, 'StopFailure', { error: 'rate_limit', last_assistant_message: 'API Error: 429 all eligible upstream accounts are rate limited' });
    return wait(() => ev(`(() => { const a = __loom.app.agents.get(${JSON.stringify(agentTerm.agent.run)}); return a?.state === 'error' && a.resumeText ? a.resumeText : false; })()`), 'upstream error card');
  };
  const healContinue = async (agentTerm) => {
    await api('POST', '/api/heal/run', { rule: 'bg196', run: agentTerm.agent.run });
    await ev(`import('/js/heal.js').then((m) => { document.querySelector('#bg196-heal')?.remove(); const box = m.healCard(__loom.app.agents.get(${JSON.stringify(agentTerm.agent.run)})); box.id = 'bg196-heal'; document.body.append(box); })`);
    await until(`document.querySelector('#bg196-heal .heal-actions .btn.primary')`, '续跑 on the heal card');
    await click(`document.querySelector('#bg196-heal .heal-actions .btn.primary')`);
  };
  await failed(dialogAgent);
  await healContinue(dialogAgent);
  await until(byText('.toast', '画面上有对话框'), '续跑 refused at the dialog');
  await sleep(500);
  ok(tuiLog('dialog-claude') === 'ready\n', `续跑 writes nothing into a permission dialog (log ${JSON.stringify(tuiLog('dialog-claude'))})`);
  const sentence = await failed(promptAgent);
  await healContinue(promptAgent);
  await until(byText('.toast', '发送续跑'), '续跑 names its Agent');
  const contReads = await wait(() => { const r = tuiReads('prompt-claude'); return r.join('').endsWith('\r') ? r : false; }, 'prompt-claude got the Enter');
  ok(contReads.length === 2 && contReads[0] === '\x1b[200~' + sentence + '\x1b[201~' && contReads[1] === '\r', `续跑 at the input box: Argo's sentence pasted, then Enter as a second write (${JSON.stringify(contReads)})`);
  // The same error claimed again (a second window, or after loomd's own
  // automatic resume): loomd says it was continued and types nothing.
  await click(`document.querySelector('#bg196-heal .heal-actions .btn.primary')`);
  await until(byText('.toast', '这个错误已经续跑过了'), 'a second 续跑 of the error is refused');
  await sleep(500);
  ok(tuiReads('prompt-claude').length === 2, `the error was continued once (${JSON.stringify(tuiReads('prompt-claude'))})`);
  for (const t of [dialogAgent, promptAgent]) { hook(t.agent.run, 'UserPromptSubmit', { prompt: 'fixture turn' }); hook(t.agent.run, 'Stop'); }
  await ev(`document.querySelector('#bg196-heal')?.remove()`);
  // FT173-01: 「停止巡视」 in the pane head, shown for a card with a patrol,
  // goes through the same delivery: nothing at a dialog, paste then Enter at
  // the input box, only on the click.
  const patrolStop = async (agentTerm) => {
    const before = tuiLog(agentTerm.name);
    // The button must be on screen: 续跑 through /resume focuses nothing.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm.id)})`);
    await until(`__loom.term.paneOf(${JSON.stringify(agentTerm.id)})?.el.getClientRects().length > 0`, `${agentTerm.name} pane shown`);
    // Only toasts from this click count.
    await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove())`);
    // The pane reads its card on every 'agents' event; loomd's own card
    // updates replace the object, so the patrol is laid over the pane's read.
    await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agentTerm.id)}); const card = p.card.bind(p); const patrol = { waits: 6, since: new Date(Date.now() - 1830e3).toISOString(), seconds: 1830 }; p._card = card; p.card = () => ({ ...card(), state: 'working', stuck: null, busy: null, patrol }); __loom.bus.emit('agents'); })()`);
    const chip = `__loom.term.paneOf(${JSON.stringify(agentTerm.id)})?.el.querySelector('.pane-patrol:not([hidden])')`;
    await until(`${chip}?.querySelector('button').getClientRects()[0]?.width > 0`, `${agentTerm.name} patrol chip`);
    await sleep(300);
    ok(await ev(`${chip}.firstChild.textContent`) === '巡视中 · 第 6 次等待 · 已 30 分' && tuiLog(agentTerm.name) === before,
      `${agentTerm.name}: the pane head shows the patrol and sends nothing on its own`);
    if (agentTerm === promptAgent) await snapshot('patrol-pane-head');
    await click(`${chip}.querySelector('button')`);
    await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agentTerm.id)}); p.card = p._card; __loom.bus.emit('agents'); })()`);
  };
  dialogAgent.name = 'dialog-claude';
  promptAgent.name = 'prompt-claude';
  const contCount = tuiReads('prompt-claude').length;
  await patrolStop(dialogAgent);
  await until(byText('.toast', '画面上有对话框'), '停止巡视 refused at the dialog');
  await sleep(500);
  const patrolQueue = await api('GET', `/api/agents/${dialogAgent.agent.run}/queue`);
  ok(tuiLog('dialog-claude') === 'ready\n' && patrolQueue.items.length === 0,
    `停止巡视 writes nothing into a permission dialog and leaves nothing queued (log ${JSON.stringify(tuiLog('dialog-claude'))}, queue ${patrolQueue.items.length})`);
  await patrolStop(promptAgent);
  await until(byText('.toast', '发送「停止巡视」'), '停止巡视 names its Agent');
  const stopReads = await wait(() => { const r = tuiReads('prompt-claude').slice(contCount); return r.join('').endsWith('\r') ? r : false; }, 'prompt-claude got the patrol Enter');
  ok(stopReads.length === 2 && stopReads[0] === '\x1b[200~停止轮询监控，等任务结束或我来找你再继续\x1b[201~' && stopReads[1] === '\r',
    `停止巡视 at the input box: the fixed text pasted, then Enter (${JSON.stringify(stopReads)})`);
  // deliver focuses the Agent it wrote to; let that land before the next
  // section picks 「the last focused Agent」.
  await until(`__loom.term.contextTerminals(__loom.term.paneOf(${JSON.stringify(promptAgent.id)}).ctx)[0]?.id === ${JSON.stringify(promptAgent.id)}`, 'focus settled on prompt-claude');
  // BG196-02: 「发给 Agent」 of the shell's latest block to the last focused Agent.
  // focusTerminal focuses on the next frame, and only a pane that took the
  // focus enters the recent order: let dialog-claude land before the shell.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(dialogAgent.id)})`);
  await until(`__loom.term.contextTerminals(__loom.term.paneOf(${JSON.stringify(dialogAgent.id)}).ctx)[0]?.id === ${JSON.stringify(dialogAgent.id)}`, 'focus settled on dialog-claude');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shellTerm.id)})`);
  await until(`${latestBlock}`, 'shell command block');
  await ev(`import('/js/commands.js').then((m) => m.run('sendCommandToAgent'))`);
  await until(byText('.toast', '已排队，第 1 条（Agent 在等你确认（画面上有对话框），处理后送达）'), '发给 Agent queued at the dialog, saying why');
  const queued = await api('GET', `/api/agents/${dialogAgent.agent.run}/queue`);
  await sleep(300);
  ok(queued.items.length === 1 && queued.items[0].source === 'command-block' && tuiLog('dialog-claude') === 'ready\n',
    `发给 Agent at a dialog is queued and nothing is typed (${JSON.stringify(queued.items.map((i) => i.source))}, log ${JSON.stringify(tuiLog('dialog-claude'))})`);
  await api('DELETE', `/api/agents/${dialogAgent.agent.run}/queue`, { ids: queued.items.map((i) => i.id) }); // BG76-02: only the listed ones
  // A CLI started by hand has no queue: deliver uses loomd's checked quick
  // write (paste, then Enter), not the raw write loomd refuses.
  const handTerm = await ev(`__loom.term.newTerminal(${JSON.stringify(root)}).then((i) => i.id)`);
  await until(`${termText(handTerm)}.includes('$')`, 'shell prompt for the hand-started CLI');
  await api('POST', `/api/terminals/${handTerm}/input`, { data: `${runtime}/hand/claude\n` });
  await wait(() => tuiLog('claude').startsWith('ready'), 'hand-started claude raw');
  await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(handTerm)}); p.refreshCwd(); return p.info?.unmanaged?.engine === 'claude'; })()`, 'page sees the hand-started claude');
  const handSent = await ev(`import('/js/delivery.js').then((m) => m.deliver({ terminal: ${JSON.stringify(handTerm)}, text: '你好', submit: true })).then((r) => r.delivered)`);
  const handReads = await wait(() => { const r = tuiReads('claude'); return r.join('').endsWith('\r') ? r : false; }, 'hand-started claude got the Enter');
  ok(handSent && handReads.length === 2 && handReads[0] === '\x1b[200~你好\x1b[201~' && handReads[1] === '\r', `deliver to a hand-started CLI: checked paste, then Enter (${JSON.stringify(handReads)})`);
  errors.splice(bgErrors, Infinity, ...errors.slice(bgErrors).filter((e) => !e.includes('status of 409')));

  assert.deepEqual(errors, []);
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, count: checks.length, mark }, null, 2));
  console.log(`PASS ${checks.length} quick-command assertions; Chromium errors 0`);
} catch (e) {
  console.error(e.stack);
  if (page) {
    try { await snapshot('failure'); fs.writeFileSync(`${out}/failure-dom.txt`, await ev('document.body.innerText')); } catch {}
  }
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, failure: String(e), count: checks.length }, null, 2));
  process.exitCode = 1;
} finally {
  if (page) page.close();
  if (chrome) await chrome.close();
  try {
    if (fs.existsSync(socket)) {
      const conn = net.createConnection(socket);
      const frame = (obj) => { const data = Buffer.from(JSON.stringify(obj)); const head = Buffer.alloc(5); head[0] = 74; head.writeUInt32BE(data.length, 1); return Buffer.concat([head, data]); };
      let buf = Buffer.alloc(0), phase = 0;
      await new Promise((resolve) => {
        conn.on('error', resolve);
        conn.on('connect', () => conn.write(frame({ op: 'hello', version: 1 })));
        conn.on('data', (d) => {
          buf = Buffer.concat([buf, d]);
          while (buf.length >= 5 && buf.length >= 5 + buf.readUInt32BE(1)) {
            const n = buf.readUInt32BE(1); const obj = JSON.parse(buf.subarray(5, n + 5)); buf = buf.subarray(n + 5);
            if (phase++ === 0) conn.write(frame({ op: 'list' }));
            else { for (const t of obj.terminals || []) { allPids.add(t.pid); conn.write(frame({ op: 'kill', id: t.id })); } conn.end(); resolve(); }
          }
        });
        setTimeout(() => { try { conn.end(); } catch {} resolve(); }, 3000);
      });
    }
  } catch {}
  await sleep(3300);
  for (const child of children.reverse()) { try { await stop(child); } catch { try { process.kill(-child.pid, 'SIGKILL'); } catch {} } }
  await sleep(350);
  for (const pid of allPids) { try { process.kill(pid, 'SIGTERM'); } catch {} }
  await sleep(400);
  const alive = [];
  for (const pid of allPids) {
    try { process.kill(pid, 0); const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8'); if (!stat.includes(') Z ')) alive.push(pid); } catch {}
  }
  fs.rmSync(runtime, { recursive: true, force: true });
  const cleanup = { runtimeRemoved: !fs.existsSync(runtime), remainingPids: alive, profilesRemoved: !chrome || !fs.existsSync(chrome.profile) };
  fs.writeFileSync(`${out}/cleanup.json`, JSON.stringify(cleanup, null, 2));
  console.log('CLEANUP ' + JSON.stringify(cleanup));
  if (alive.length) process.exitCode = 1;
}
