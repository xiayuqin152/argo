#!/usr/bin/env node
// BH-05: terminal operations must never write page state after the workspace
// changed while their request was in flight.
//
//   A. new terminal: the create response is held until the page has switched
//      to workspace B. The server-side terminal belongs to A; B's app.terms,
//      panes and persisted contexts must stay untouched, and A's next list
//      read shows the terminal.
//   B. reopen (⌘⇧T / 最近关闭): pressing it twice while the first create is
//      still running creates exactly one shell.
//   D. A→B→A: the same workspace comes back and its page was rebuilt. A late
//      create reply belongs to this workspace and is applied; it must show the
//      terminal exactly once whether the rebuilt list already has it (D) or the
//      list was read before it existed (D-b). Same for a fork reply (E-b).
//   D2. addTab/placeReopened focus a terminal that is already shown instead of
//      adding a second pane/tab.
//   F. create during a loading list read: the list returns first without the
//      terminal and the create reply arrives after it; the page must still show
//      the terminal (the reply is not a stale page).
//   E. fork reply after a switch to B: B's page stays untouched; A's next list
//      read shows the fork.
//
// The create call is held by replacing api.createTerminal (reopen) and
// api.createTerminalIO (new/split, N8) in the page module (terminals.js
// imports the same object), so both races are deterministic;
// no request interception and no wall-clock tolerance are involved.
//
// Private HOME/XDG, random loopback ports, private Chromium profile.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-term-scope.mjs \
//     [--loomd PATH] [--shots DIR] [--keep]
import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { fakeCLI, loomdBinary, recordOwned, stopOwned, trackTestEnv, flag, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/argo-feedback-20261101/term_scope-evidence');
const KEEP = flag(argv, '--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-term-scope-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const state = path.join(base, 'state');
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
const loomd = fs.realpathSync(loomdBinary(argv, BIN));
// The fake CLI calls this binary by absolute path (fakeCLI); PATH's `loomd`
// also names it, so nothing in the private tree reaches a user install.
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));

// A Claude stand-in so an Agent terminal with a native transcript exists for
// the fork race (E): it reports the session id to loomd, writes the transcript
// file the fork copies, completes one message, then waits.
fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id|--resume) sid="$2"; shift;; esac; shift; done
home="\${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
mkdir -p "$home/projects/fake"
[ -n "$sid" ] && printf '{"type":"user","message":"hi"}\n' > "$home/projects/fake/$sid.jsonl"
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read l
hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"hi\\"}"
hook "{\\"hook_event_name\\":\\"Stop\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-DONE"
while read l; do :; done
`), { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });

// Two separate projects so each workspace has its own context key; the stale
// pane from A would otherwise be hard to tell from B's own layout.
const repoA = path.join(base, 'proj-a');
const repoB = path.join(base, 'proj-b');
for (const r of [repoA, repoB]) {
  fs.mkdirSync(r, { recursive: true });
  execFileSync('git', ['init', '-q', '-b', 'main'], { cwd: r, env });
  fs.writeFileSync(path.join(r, 'README.md'), '# x\n');
  execFileSync('git', ['add', '.'], { cwd: r, env });
  execFileSync('git', ['-c', 'user.email=a@b', '-c', 'user.name=t', 'commit', '-qm', 'init'], { cwd: r, env });
}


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

  const wsA = await createProjectFixture((p, b, m) => api(m, p, b), 'scope A', [repoA]);
  const wsB = await createProjectFixture((p, b, m) => api(m, p, b), 'scope B', [repoB]);
  const ctxA = 'root:' + repoA;
  const serverTerminals = (ws) => api('GET', `/api/terminals?ws=${encodeURIComponent(ws)}`);
  // A live source Agent in A, created before the page boots so the first list
  // read shows it; scenario E forks it.
  const agentT = await api('POST', '/api/agents', { ws: wsA.id, cwd: repoA, profile: 'FakeClaude', context: ctxA, cols: 100, rows: 30 });
  const srcRun = agentT.agent.run;

  chrome = await launchChrome([], env);
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
  const switchTo = async (id) => {
    await ev(`__loom.switchWorkspace(${JSON.stringify(id)})`);
    await until(() => ev(`__loom.app.wsId === ${JSON.stringify(id)} && __loom.term.workspaceStatus() === 'ready'`), 'workspace ' + id);
  };
  await switchTo(wsA.id);

  // Hold create calls under page control. The patch resolves after the
  // server answered (hold) or waits before sending (delay), so the test owns
  // the exact moment the response reaches newTerminal/split/reopenClosed.
  // __sockets lists every WebSocket URL the page opens (N8: one per create).
  await ev(`(async () => {
    // Requests go to the host the action began on (apiFor); the page's api
    // proxy resolves the same per-host table at call time, so patching that
    // table holds both paths.
    const { apiFor } = await import('/js/api.js');
    const api = apiFor(__loom.activeHostID());
    window.__origCreateTerminal = api.createTerminal;
    window.__origTerminal = api.terminal;
    window.__terminalGets = 0;
    api.terminal = (...args) => { window.__terminalGets++; return window.__origTerminal(...args); };
    window.__origDeleteTerminal = api.deleteTerminal;
    window.__createCalls = 0;
    window.__gate = { hold: false, delay: 0, returned: false };
    window.__releaseCreate = null;
    window.__createdInfo = null;
    window.__sendHold = false;
    window.__releaseSend = null;
    window.__releaseDelete = null;
    window.__holdDelete = false;
    window.__sockets = [];
    const WS = window.WebSocket;
    window.WebSocket = function (url, ...rest) { window.__sockets.push(new URL(url).pathname); return new WS(url, ...rest); };
    Object.assign(window.WebSocket, { CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 });
    window.WebSocket.prototype = WS.prototype;
    // info: the terminal in the call's reply (createTerminalIO: {info, handoff}).
    const gated = (orig, info) => async (body) => {
      window.__createCalls += 1;
      if (window.__failCreate) throw new Error('模拟创建失败');
      // Idempotence probe (D2): answer with a terminal the page already shows.
      if (window.__returnExisting) { window.__createdInfo = window.__returnExisting; window.__gate.returned = true; return window.__returnExisting; }
      // D-b/F: hold before the server is asked, so a list read that runs in
      // between is authoritative and does not contain the new terminal.
      if (window.__sendHold) await new Promise((r) => { window.__releaseSend = r; });
      if (window.__gate.delay) await new Promise((r) => setTimeout(r, window.__gate.delay));
      const res = await orig(body);
      window.__createdInfo = info(res);
      if (window.__gate.hold) await new Promise((r) => { window.__releaseCreate = r; });
      window.__gate.returned = true;
      return res;
    };
    api.createTerminal = gated(window.__origCreateTerminal, (r) => r);
    api.createTerminalIO = gated(api.createTerminalIO, (r) => r.info);
    // Hold the fork response after the server created the fork (E).
    window.__origForkAgent = api.forkAgent;
    window.__forkGate = { hold: false, returned: false };
    window.__forkInfo = null;
    window.__releaseFork = null;
    api.forkAgent = async (run, body) => {
      const res = await window.__origForkAgent(run, body);
      window.__forkInfo = res;
      if (window.__forkGate.hold) await new Promise((r) => { window.__releaseFork = r; });
      window.__forkGate.returned = true;
      return res;
    };
    // Hold the close response after the server accepted it, so a workspace
    // switch lands between deleteTerminal and closePane's page writes.
    api.deleteTerminal = async (id) => {
      const r = await window.__origDeleteTerminal(id);
      if (window.__holdDelete) await new Promise((res) => { window.__releaseDelete = res; });
      return r;
    };
  })()`);

  console.log('拆分：占位与创建并行，不额外读取源终端');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)}); window.__terminalGets = 0; window.__sendHold = true; window.__releaseSend = null; window.__createdInfo = null; window.__gate = { hold: false, delay: 0, returned: false };`);
  await ev(`window.loom.command('splitTerminal')`);
  await until(() => ev(`!!window.__releaseSend`), 'split request sent');
  ok((await ev(`window.__terminalGets`)) === 0, '拆分没有额外 GET 源终端');
  ok(await ev(`document.querySelectorAll('.term-tabview:not([hidden]) [role=status][aria-label="正在新建终端"]').length === 1`), '请求未返回时显示一个占位窗格');
  await ev(`window.__pendingSplitBox = document.querySelector('.term-tabview:not([hidden]) [role=status][aria-label="正在新建终端"]').closest('.split')`);
  await ev(`window.__releaseSend(); window.__sendHold = false;`);
  const splitID = await until(() => ev(`window.__createdInfo?.id`), 'split created');
  await until(() => ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(splitID)}]').length === 1`), 'split rendered');
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(splitID)})?.sock?.state === 'open'`), 'split stream open');
  ok(await ev(`window.__sockets.filter((p) => p === '/api/terminals/new/io').length === 1 && !window.__sockets.includes('/api/terminals/' + ${JSON.stringify(splitID)} + '/io')`), 'N8: 拆分的创建与首次连接是同一次升级，没有再开 io');
  ok(await ev(`document.querySelectorAll('.term-tabview:not([hidden]) [role=status][aria-label="正在新建终端"]').length === 0`), '真实终端接替占位窗格');
  ok(await ev(`window.__pendingSplitBox.isConnected && window.__pendingSplitBox.contains(document.querySelector('.pane[data-term=${JSON.stringify(splitID)}]')) && !!window.__pendingSplitBox.querySelector('[role=separator]')`), '占位的拆分容器原位接替并保留可调分隔线');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(splitID)}, { ask: false })`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)}); window.__gate = { hold: true, delay: 0, returned: false }; window.__createdInfo = null; window.__releaseCreate = null; window.loom.command('splitTerminal')`);
  const splitLate = await until(() => ev(`window.__createdInfo?.id`), 'late split created');
  await switchTo(wsB.id);
  await switchTo(wsA.id);
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(splitLate)})`), 'rebuilt workspace has split terminal');
  await ev(`window.__releaseCreate()`);
  await until(() => ev(`window.__gate.returned`), 'late split returned');
  await sleep(200);
  ok(await ev(`__loom.term.allPanes().filter((p) => p.id === ${JSON.stringify(splitLate)}).length === 1 && document.querySelectorAll('.pane[data-term=${JSON.stringify(splitLate)}]').length === 1`), '拆分响应跨工作区重建返回后只保留一个真实窗格');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(splitLate)}, { ask: false }); window.__gate.hold = false`);
  await ev(`window.__failCreate = true; window.loom.command('splitTerminal')`);
  await until(() => ev(`document.body.textContent.includes('拆分失败：模拟创建失败')`), 'split error');
  ok(await ev(`!document.querySelector('[role=status][aria-label="正在新建终端"]')`), '拆分失败移除占位并显示原因');
  await ev(`window.loom.command('newTerminal')`);
  await until(() => ev(`document.body.textContent.includes('新建终端失败：模拟创建失败')`), 'create error');
  ok(await ev(`!document.querySelector('[role=status][aria-label="正在新建终端"]')`), '新建失败移除占位并显示原因');
  await until(() => ev(`document.activeElement?.classList.contains('xterm-helper-textarea')`), 'failure restores terminal focus');
  ok(true, '新建失败后焦点回到原终端');
  await ev(`window.__failCreate = false`);

  // Keys typed while the placeholder holds the keyboard reach the new shell,
  // in order, Enter included; the source terminal gets none of them.
  console.log('新建：占位期间的输入交给新终端');
  const typedFile = path.join(base, 'typed-in-placeholder');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)}); window.__gate = { hold: true, delay: 0, returned: false }; window.__createdInfo = null; window.__releaseCreate = null; window.loom.command('newTerminal')`);
  const typedID = await until(() => ev(`window.__releaseCreate && window.__createdInfo?.id`), 'held create');
  await until(() => ev(`!!document.activeElement?.closest('[aria-label="正在新建终端"]')`), 'placeholder has the keyboard');
  await page.send('Input.insertText', { text: `echo 占位 > ${typedFile}` });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  await ev(`window.__releaseCreate()`);
  await until(() => fs.existsSync(typedFile) && fs.readFileSync(typedFile, 'utf8') === '占位\n', 'typed command ran in the new shell');
  ok(true, '占位期间键入的命令（含回车）在新终端执行');
  ok(!(await ev(`(() => { const b = __loom.term.allPanes().find((p) => p.id === ${JSON.stringify(agentT.id)})?.term?.buffer.active; let t = ''; for (let i = 0; b && i < b.length; i++) t += b.getLine(i)?.translateToString(true) || ''; return t.includes('typed-in-placeholder'); })()`)), '源终端没有收到这些按键');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(typedID)}, { ask: false }); window.__gate.hold = false`);

  // ---------- A. switch workspace while the create response is in flight ----------
  console.log('A. 新建终端返回前切换工作区');
  const beforeA = new Set((await serverTerminals(wsA.id)).map((t) => t.id));
  const beforeB = JSON.stringify(await serverTerminals(wsB.id));
  await ev(`window.__gate = { hold: true, delay: 0, returned: false }; window.__createCalls = 0; window.__releaseCreate = null; window.__createdInfo = null;`);
  await ev(`window.loom.command('newTerminal')`);
  const created = await until(() => ev(`window.__createdInfo && window.__createdInfo.id`), 'server created the terminal');
  ok(!beforeA.has(created), '服务端已为工作区 A 建好终端 ' + created);
  ok(await ev(`document.querySelectorAll('.term-tabview:not([hidden]) [role=status][aria-label="正在新建终端"]').length === 1`), '新建响应未返回时显示一个占位窗格');

  await switchTo(wsB.id);
  await sleep(300); // settle the workspace's own reads
  const snapshot = () => ev(`({ terms: __loom.app.terms.size, ui: JSON.stringify(__loom.app.ui.contexts), panes: document.querySelectorAll('.pane').length })`);
  const before = await snapshot();

  await ev(`window.__releaseCreate()`);
  await until(() => ev(`window.__gate.returned === true`), 'held create returned');
  await sleep(500); // let newTerminal finish its post-await path

  const after = await snapshot();
  ok(after.terms === before.terms, `B 的 app.terms 不变（${before.terms} → ${after.terms}）`);
  ok(after.ui === before.ui, 'B 的持久化布局（app.ui.contexts）不变');
  ok(after.panes === before.panes, `B 的窗格数不变（${before.panes} → ${after.panes}）`);
  ok(JSON.stringify(await serverTerminals(wsB.id)) === beforeB, 'B 的服务端终端列表不变');
  ok((await serverTerminals(wsA.id)).some((t) => t.id === created), 'A 的服务端终端列表包含新建终端（下次进入时读取）');
  await switchTo(wsA.id);
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(created)})`), '回到 A 后列表读到终端');
  ok(true, '回到工作区 A 后，新建终端从列表出现');

  // ---------- D. A→B→A: the same workspace id comes back, the page was
  // rebuilt. The reply belongs to this workspace and must be applied; addTab
  // focuses a terminal the rebuilt list already shows instead of adding a
  // second pane/tab. Two orders:
  //   D     the list already contains the terminal when the reply arrives;
  //   D-b   the list was read before the terminal existed.
  console.log('D. A→B→A 切回后，晚到的创建响应在 A 只出现一次（列表已含）');
  const tabCount = (id) => ev(`Object.values(__loom.app.ui.contexts).flatMap((c) => c.tabs).filter((t) => t.id === 'tab-' + ${JSON.stringify(id)}).length`);
  await sleep(300); // settle A's list read
  await ev(`window.__gate = { hold: true, delay: 0, returned: false }; window.__createCalls = 0; window.__releaseCreate = null; window.__createdInfo = null; window.__sendHold = false; window.__releaseSend = null;`);
  await ev(`window.loom.command('newTerminal')`);
  const createdD = await until(() => ev(`window.__createdInfo && window.__createdInfo.id`), 'server created terminal D');
  await switchTo(wsB.id);
  await switchTo(wsA.id); // page rebuilt, same workspace id; the list has createdD
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(createdD)})`), 'A 重建后的列表已读到终端 D');
  ok(await ev(`!!__loom.term.paneOf(${JSON.stringify(createdD)})`), '列表已把 D 放进一个窗格');
  const beforeD = await snapshot();
  await ev(`window.__releaseCreate()`);
  await until(() => ev(`window.__gate.returned === true`), 'held create D returned');
  await sleep(500);
  const afterD = await snapshot();
  ok(afterD.terms === beforeD.terms, `A 重建后 app.terms 不变（${beforeD.terms} → ${afterD.terms}）`);
  ok(afterD.panes === beforeD.panes, `A 重建后窗格数不变（${beforeD.panes} → ${afterD.panes}）`);
  ok(await ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(createdD)}]').length === 1`), '同一终端只有一个窗格（晚到的响应没有覆盖它）');
  ok((await tabCount(createdD)) === 1, '同一终端只有一个标签');
  ok((await serverTerminals(wsA.id)).filter((t) => t.id === createdD).length === 1, '服务端也只有这一个终端');

  // ---------- F. create while the terminal area is loading ----------
  // A list read starts (beginWorkspace → loading); the user asks for a terminal
  // before it answers. The list wins the race and does not contain the new
  // terminal; the create reply arrives afterwards. The page must still show it
  // (the old page-generation guard dropped exactly this reply).
  console.log('F. loading 期间创建：列表先返回且不含它，创建响应后到仍显示');
  const listF = await serverTerminals(wsA.id);
  await ev(`__loom.term.beginWorkspace({ state: 'loading' })`);
  ok(await ev(`__loom.term.workspaceStatus() === 'loading'`), 'F: 终端区处于 loading');
  await ev(`window.__gate = { hold: true, delay: 0, returned: false }; window.__createCalls = 0; window.__releaseCreate = null; window.__createdInfo = null; window.__sendHold = true; window.__releaseSend = null;`);
  await ev(`window.loom.command('newTerminal')`);
  await until(() => ev(`window.__createCalls >= 1 && !!window.__releaseSend`), 'F: create 已发出但尚未到服务端');
  ok(await ev(`__loom.term.showWorkspace(${JSON.stringify(listF)}) === true`), 'F: 列表先返回，终端区恢复 ready（不含新终端）');
  await ev(`window.__releaseSend()`);
  const createdF = await until(() => ev(`window.__createdInfo && window.__createdInfo.id`), 'F: server created terminal');
  ok(!(await ev(`__loom.app.terms.has(${JSON.stringify(createdF)})`)), 'F: 列表里没有这个终端');
  await ev(`window.__releaseCreate()`);
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(createdF)})`), 'F: 创建响应后到，终端显示在页面上');
  ok(await ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(createdF)}]').length === 1`), 'F: 终端在页面上只有一个窗格');
  ok((await tabCount(createdF)) === 1, 'F: 终端在页面上只有一个标签');
  ok((await snapshot()).terms === listF.length + 1, `F: 页面终端数 = 列表 + 新终端（${listF.length} → ${listF.length + 1}）`);
  await ev(`window.__sendHold = false; window.__releaseSend = null;`);

  console.log('D-b. A→B→A 切回后列表里还没有它，晚到的创建响应必须把它显示出来');
  await sleep(300);
  await ev(`window.__gate = { hold: true, delay: 0, returned: false }; window.__createCalls = 0; window.__releaseCreate = null; window.__createdInfo = null; window.__sendHold = true; window.__releaseSend = null;`);
  const beforeDb = await snapshot();
  await ev(`window.loom.command('newTerminal')`);
  await until(() => ev(`window.__createCalls >= 1 && !!window.__releaseSend`), 'create 已发出但尚未到服务端');
  await switchTo(wsB.id);
  await switchTo(wsA.id); // list read while the terminal does not exist yet
  await ev(`window.__releaseSend()`);
  const createdDb = await until(() => ev(`window.__createdInfo && window.__createdInfo.id`), 'server created terminal D-b');
  ok(!(await ev(`__loom.app.terms.has(${JSON.stringify(createdDb)})`)), '列表返回时页面里还没有这个终端');
  await ev(`window.__releaseCreate()`);
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(createdDb)})`), '晚到的创建响应把终端显示出来');
  ok(await ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(createdDb)}]').length === 1`), 'D-b: 只出现一个窗格');
  ok((await tabCount(createdDb)) === 1, 'D-b: 只出现一个标签');
  ok((await snapshot()).terms === beforeDb.terms + 1, `D-b: 页面正好多一个终端（${beforeDb.terms} → ${beforeDb.terms + 1}）`);

  // ---------- D2. addTab / placeReopened are idempotent by terminal id ----------
  // The same-workspace late reply is applied, so a terminal already shown must
  // be focused, not added a second time (BH2-06).
  console.log('D2. addTab / placeReopened 对已有终端只聚焦，不新增');
  const idem = await snapshot();
  await ev(`(async () => { const { api } = await import('/js/api.js'); __loom.term.addTab(await api.terminal(${JSON.stringify(createdD)}), ${JSON.stringify(ctxA)}); })()`);
  const afterAdd = await snapshot();
  ok(afterAdd.terms === idem.terms && afterAdd.panes === idem.panes, 'addTab 对已有终端不新增窗格');
  ok((await tabCount(createdD)) === 1, 'addTab 对已有终端不新增标签');

  const recordD = { kind: 'shell', context: ctxA, cwd: repoA, title: '重复重开', tabId: null, placement: null, closedAt: new Date().toISOString() };
  await ev(`localStorage.setItem('loom.closed.' + __loom.activeHostID() + '.' + ${JSON.stringify(wsA.id)}, JSON.stringify([${JSON.stringify(recordD)}]))`);
  await ev(`(async () => { const { api } = await import('/js/api.js'); window.__returnExisting = await api.terminal(${JSON.stringify(createdD)}); })()`);
  await ev(`window.loom.command('reopenClosedTerminal')`);
  await until(() => ev(`localStorage.getItem('loom.closed.' + __loom.activeHostID() + '.' + ${JSON.stringify(wsA.id)}) === '[]'`), '重开记录已消费');
  await sleep(200);
  const afterReopenIdem = await snapshot();
  ok(afterReopenIdem.terms === idem.terms && afterReopenIdem.panes === idem.panes, 'placeReopened 对已有终端不新增窗格');
  ok((await tabCount(createdD)) === 1, 'placeReopened 对已有终端不新增标签');
  await ev(`window.__returnExisting = null`);

  // ---------- B. pressing reopen twice creates one shell ----------
  console.log('B. 连按两次重开只建一个终端');
  const record = { kind: 'shell', context: ctxA, cwd: repoA, title: '双按重开', tabId: null, placement: null, closedAt: new Date().toISOString() };
  await ev(`localStorage.setItem('loom.closed.' + __loom.activeHostID() + '.' + ${JSON.stringify(wsA.id)}, JSON.stringify([${JSON.stringify(record)}]))`);
  const beforeReopen = (await serverTerminals(wsA.id)).map((t) => t.id);
  await ev(`window.__gate = { hold: false, delay: 800, returned: false }; window.__createCalls = 0; window.__sendHold = false; window.__releaseSend = null;`);
  await ev(`(() => { window.loom.command('reopenClosedTerminal'); window.loom.command('reopenClosedTerminal'); })()`);
  await until(() => ev(`window.__createCalls >= 1`), 'first reopen started');
  // Wait past the artificial delay plus the window a second (unguarded) call
  // would use; with the guard only one call ever reaches createTerminal.
  await sleep(1600);
  const calls = await ev(`window.__createCalls`);
  ok(calls === 1, `两次命令只调用一次 createTerminal（实际 ${calls}）`);
  const afterReopen = (await serverTerminals(wsA.id)).map((t) => t.id);
  ok(afterReopen.length === beforeReopen.length + 1, `服务端只多出一个终端（${beforeReopen.length} → ${afterReopen.length}）`);
  ok((await ev(`JSON.parse(localStorage.getItem('loom.closed.' + __loom.activeHostID() + '.' + ${JSON.stringify(wsA.id)}) || '[]').length`)) === 0, '重开后关闭记录被消费，只消费一条');
  ok((await ev(`__loom.app.terms.size`)) === beforeReopen.length + 1, '页面只新增一个终端');

  // ---------- E. fork replies after a switch ----------
  // A different workspace drops the reply (B's page stays clean; A's next list
  // read shows the fork). A→B→A keeps it: the rebuilt list already shows the
  // fork, and adoptTerminal focuses it without adding a second pane.
  console.log('E. 分叉返回前切换工作区，B 不收晚到的分叉');
  // Wait for the fake CLI's banner before typing: under -j10 the CLI can start
  // a second after the page does, and input written before its `read` is
  // buffered but the hooks may lag behind the poll below.
  await until(() => ev(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(agentT.id)});
    const b = p?.term?.buffer.active;
    if (!b) return false;
    for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes('FAKE-READY')) return true;
    return false;
  })()`), 'Agent CLI 就绪', 30000);
  // One completed message gives the fork a native transcript to copy.
  await api('POST', `/api/terminals/${agentT.id}/input`, { data: 'hello\r' });
  await until(async () => {
    const list = await api('GET', `/api/agents?ws=${encodeURIComponent(wsA.id)}`);
    return list.find((x) => x.run === srcRun)?.status === 'done';
  }, '源 Agent 完成一条消息', 60000);
  await until(() => ev(`!!__loom.app.agents.get(${JSON.stringify(srcRun)})`), '页面读到源 Agent');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)})`);
  await until(() => ev(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentT.id)}`), '焦点在源 Agent 终端');
  await ev(`window.__forkGate = { hold: true, returned: false }; window.__forkInfo = null; window.__releaseFork = null;`);
  await ev(`window.loom.command('forkAgent')`);
  await until(() => ev(`!!document.querySelector('.dialog #fork-prompt')`), '分叉对话框打开');
  await ev(`document.querySelector('.dialog footer .btn.primary').click()`);
  let forked;
  try {
    forked = await until(() => ev(`window.__forkInfo && window.__forkInfo.id`), '服务端已创建分叉', 15000);
  } catch (e) {
    const dbg = await ev(`({ err: document.querySelector('.dialog .error-text')?.textContent || '', profiles: __loom.app.profiles.map((p) => p.name) })`);
    throw new Error(e.message + ' ' + JSON.stringify(dbg));
  }
  await switchTo(wsB.id);
  await sleep(300);
  const beforeFork = await snapshot();
  await ev(`window.__releaseFork()`);
  await until(() => ev(`window.__forkGate.returned === true`), 'held fork returned');
  await sleep(500);
  const afterFork = await snapshot();
  ok(afterFork.terms === beforeFork.terms && afterFork.panes === beforeFork.panes, `B 的页面不收晚到的分叉（app.terms ${beforeFork.terms} → ${afterFork.terms}，窗格 ${beforeFork.panes} → ${afterFork.panes}）`);
  ok(await ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(forked)}]').length === 0`), 'B 里没有分叉终端的窗格');
  ok(await ev(`!document.querySelector('.dialog')`), '分叉对话框已关闭');
  await switchTo(wsA.id);
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(forked)})`), '回到 A 后列表读到分叉');
  ok(await ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(forked)}]').length === 1`), '分叉在 A 只出现一次');
  ok(await ev(`Object.values(__loom.app.ui.contexts).flatMap((c) => c.tabs).filter((t) => t.id === ${JSON.stringify('tab-' + forked)}).length === 1`), '分叉标签在 A 只有一个');
  ok((await serverTerminals(wsA.id)).some((t) => t.id === forked), '服务端分叉仍在');

  // E-b: A→B→A while a second fork reply is in flight. The rebuilt A list
  // already shows the fork; the late reply focuses it, never a second copy.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentT.id)})`);
  await until(() => ev(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentT.id)}`), 'E-b: 焦点回到源 Agent 终端');
  await ev(`window.__forkGate = { hold: true, returned: false }; window.__forkInfo = null; window.__releaseFork = null;`);
  await ev(`window.loom.command('forkAgent')`);
  await until(() => ev(`!!document.querySelector('.dialog #fork-prompt')`), 'E-b: 分叉对话框打开');
  await ev(`document.querySelector('.dialog footer .btn.primary').click()`);
  const forked2 = await until(() => ev(`window.__forkInfo && window.__forkInfo.id`), 'E-b: 服务端已创建分叉', 15000);
  await switchTo(wsB.id);
  await switchTo(wsA.id);
  await until(() => ev(`__loom.app.terms.has(${JSON.stringify(forked2)})`), 'E-b: 回到 A 后列表读到分叉');
  const beforeFork2 = await snapshot();
  await ev(`window.__releaseFork()`);
  await until(() => ev(`window.__forkGate.returned === true`), 'E-b: held fork returned');
  await sleep(500);
  const afterFork2 = await snapshot();
  ok(afterFork2.terms === beforeFork2.terms && afterFork2.panes === beforeFork2.panes, `E-b: A 的页面不重复（app.terms ${beforeFork2.terms} → ${afterFork2.terms}，窗格 ${beforeFork2.panes} → ${afterFork2.panes}）`);
  ok(await ev(`document.querySelectorAll('.pane[data-term=${JSON.stringify(forked2)}]').length === 1`), 'E-b: 分叉在 A 只有一个窗格');
  ok((await tabCount(forked2)) === 1, 'E-b: 分叉在 A 只有一个标签');

  // ---------- C. close a pane while its delete response is in flight ----------
  console.log('C. 关闭终端返回前切换工作区');
  await ev(`window.__holdDelete = true; window.__releaseDelete = null;`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(created)})`);
  await until(() => ev(`!!document.querySelector('.pane[data-term=${JSON.stringify(created)}]')`), '关闭目标窗格可见');
  await ev(`(() => { const p = document.querySelector('.pane[data-term=${JSON.stringify(created)}] .xterm-host'); const r = p.getBoundingClientRect(); p.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, shiftKey: true, clientX: r.left + 40, clientY: r.top + 40 })); })()`);
  await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((b) => b.textContent.includes('关闭终端')).click()`);
  // The shell is alive, so a confirmation dialog comes first; an already
  // exited pane closes directly. Either way, wait for the delete to be held.
  await until(() => ev(`(() => {
    const b = [...document.querySelectorAll('.dialog .btn')].find((x) => x.textContent.includes('结束并关闭'));
    if (b) { b.click(); return true; }
    return !!window.__releaseDelete;
  })()`), '确认关闭');
  await until(() => ev(`!!window.__releaseDelete`), '服务端已结束终端');
  ok(!(await serverTerminals(wsA.id)).some((t) => t.id === created), '服务端已删除终端 ' + created);
  await switchTo(wsB.id);
  await sleep(300);
  const closeBefore = await snapshot();
  await ev(`window.__releaseDelete()`);
  await sleep(500);
  const closeAfter = await snapshot();
  ok(closeAfter.terms === closeBefore.terms, `B 的 app.terms 不变（${closeBefore.terms} → ${closeAfter.terms}）`);
  ok(closeAfter.ui === closeBefore.ui, 'B 的持久化布局（app.ui.contexts）不变');
  ok(closeAfter.panes === closeBefore.panes, `B 的窗格数不变（${closeBefore.panes} → ${closeAfter.panes}）`);
  const closedRecords = await ev(`JSON.parse(localStorage.getItem('loom.closed.' + __loom.activeHostID() + '.' + ${JSON.stringify(wsA.id)}) || '[]')`);
  ok(closedRecords.length === 1 && closedRecords[0].kind === 'shell' && closedRecords[0].cwd === repoA,
    '关闭记录写在发起时的工作区 A（' + JSON.stringify(closedRecords.map((r) => ({ kind: r.kind, cwd: r.cwd }))) + '）');

  ok(errors.length === 0, '页面无 JS 异常：' + errors.join(' | '));
  await fs.promises.writeFile(path.join(SHOTS, 'result.json'), JSON.stringify({ checks, created }, null, 2));
  console.log(`\nterm-scope e2e passed: ${checks.length} checks`);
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
