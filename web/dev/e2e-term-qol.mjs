#!/usr/bin/env node
// v1.41 terminal QoL, real Chromium + loomd + ptyd:
//   - a split shell is closed after `cd` and reopened (⌘⇧T / Ctrl+Alt+Shift+T)
//     into the same split slot and the recorded cwd;
//   - a managed Agent is closed and reopened through the native session resume
//     path (the fake CLI must receive `--resume <id>`), never a fresh session;
//   - a workspace switch (batch unload) records nothing;
//   - 复制全部输出 matches the xterm buffer (CJK, a wrapped long line, no
//     trailing whitespace) and 保存输出为文件 writes the same text.
//   - FT46-01: 关闭其他标签 records one batch; 最近关闭 folds it into one row
//     that expands; ⌘⇧T reopens every member into its original tab, order and
//     split (the Agent through resume again);
//   - FT15-02: 收拾这个上下文… preselects shells at their prompt only (not a
//     running shell, not an Agent without a seen result), the user can adjust,
//     a shell that starts a command while the list is open stays open, and the
//     closed batch reopens into the tab it left (split restored); BG219-01
//     rows checked by hand that still run ask 「结束并关闭」 first.
//   - FT110-01: three ⌘D give four equal columns; closing one of an equal row
//     re-equalizes the rest and ⌘⇧T puts it back equal; a dragged row is
//     evened by double-clicking a divider and by the 等分窗格 command;
//   - FT110-02: a plain shell that exited offers 在此重新打开 / 关闭 in its
//     banner; reopening keeps its place, cwd and the old output above.
//   - FT66-01/02/03 + BG145: a real /usr/bin/ssh in a fresh split puts 「→ host」
//     on the tab and pane head without re-creating it, clears it when the
//     link drops, offers 「重新连接」 (failed write keeps it, refused retry
//     offers again), 「拆分并连到 host」, the 「全部重连」 summary with its
//     confirmation list, and nothing for an ssh that runs a remote command.
// Screenshots at 1280 and 900 px width: the recently-closed list and the pane
// menu. Private HOME/XDG, random loopback ports, private Chromium profile; no
// model requests.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-term-qol.mjs [--shots DIR] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/term_qol-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-term-qol-')));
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
  PATH: safePath(BIN), ARGO_QOL_ARGS: path.join(base, 'agent-args.log'),
});

const root = path.join(base, 'project');
const sub = path.join(root, 'sub');
fs.mkdirSync(sub, { recursive: true });
execFileSync('git', ['init', '-q', '-b', 'main'], { cwd: root, env });

// Fake Claude: records every argv and stays alive. The resume assertion reads
// this file, so a fresh session instead of --resume is visible.
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "fakeclaude 9.9.9 (Claude Code)"; exit 0; fi
printf '%s\\n' "$*" >> "$ARGO_QOL_ARGS"
while :; do sleep 1; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'claude'), '#!/bin/sh\nexit 97\n', { mode: 0o700 });
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });

const loomd = loomdBinary(argv, BIN);

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
trackTestEnv(env);
const serve = spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
serve.stdout.on('data', () => {});
serve.stderr.on('data', (d) => process.stderr.write(d));
let chrome = null;
// FT66-01's stand-in sshd: closed in finally, or a failed run never exits.
const held = new Set();
let sshd = null;
const owned = new Set([serve.pid]);
const checks = [];
const ok = (v, s) => { checks.push({ pass: !!v, assertion: s }); console.log(v ? 'PASS' : 'FAIL', s); if (!v) throw Error(s); };
async function until(fn, label, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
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
  for (const m of execFileSync(loomd, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 1) owned.add(+m[1]);
  await until(async () => (await fetch(BASE + '/api/health', { headers: AUTH })).ok, 'health');

  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'term qol', [root]);
  const ws2 = await api('POST', '/api/workspaces', { projectId: ws.projectId, name: 'empty' });
  const CTX = 'root:' + root;

  // A managed Agent whose native transcript exists, so resume can find it.
  const agentTerm = await api('POST', '/api/agents', { ws: ws.id, cwd: root, profile: 'FakeClaude', context: CTX, cols: 100, rows: 30 });
  const agentRun = agentTerm?.agent?.run;
  if (!agentRun) throw Error('agent run missing: ' + JSON.stringify(agentTerm));
  const manifestPath = path.join(state, 'loom/sessions', agentRun, 'manifest.json');
  await until(() => fs.existsSync(manifestPath), 'agent manifest');
  const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
  const sid = manifest.root_session_id;
  const projectDir = path.join(HOME, '.claude/projects', root.replace(/[^\p{L}\p{N}]/gu, '-'));
  fs.mkdirSync(projectDir, { recursive: true, mode: 0o700 });
  const at = new Date().toISOString();
  fs.writeFileSync(path.join(projectDir, sid + '.jsonl'), [
    { type: 'user', uuid: 'u1', timestamp: at, cwd: root, sessionId: sid, message: { role: 'user', content: 'term qol 恢复原会话' } },
    { type: 'assistant', uuid: 'a1', timestamp: at, cwd: root, sessionId: sid, message: { role: 'assistant', content: [{ type: 'text', text: '好' }] } },
  ].map((x) => JSON.stringify(x)).join('\n') + '\n');

  chrome = await launchChrome();
  owned.add(chrome.proc.pid);
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  let shotN = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++shotN).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  };
  const closedList = () => ev(`JSON.parse(localStorage.getItem('loom.closed.self.' + ${JSON.stringify(ws.id)}) || '[]')`);
  const paneCount = () => ev(`document.querySelectorAll('.term-tabview:not([hidden]) .pane').length`);
  // The active tab's visible pane ids, in tree order (the UI is authoritative;
  // /api/terminals may briefly include a terminal not yet placed).
  const leafIds = () => ev(`(() => {
    const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
    const t = c && c.tabs.find((x) => x.id === c.active);
    const out = [];
    const walk = (n) => { if (!n) return; if (n.k) { out.push(n.id); return; } walk(n.a); walk(n.b); };
    walk(t && t.tree);
    return out;
  })()`);
  const terminalIds = async () => (await api('GET', `/api/terminals?ws=${encodeURIComponent(ws.id)}`)).map((t) => t.id);
  const closePaneUI = async (id) => {
    await ev(`(() => { const p = document.querySelector('.pane[data-term="${id}"] .xterm-host'); const r = p.getBoundingClientRect(); p.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, shiftKey: true, clientX: r.left + 40, clientY: r.top + 40 })); })()`);
    await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((b) => b.textContent.includes('关闭终端')).click()`);
    // Closing first awaits the queue note. Observe the actual confirmation
    // instead of assuming it is present immediately after the menu click.
    await until(() => ev(`(() => {
      if (!document.querySelector('.pane[data-term="${id}"]')) return true;
      const confirm=[...document.querySelectorAll('.dialog .btn')].find(b=>b.textContent.includes('结束并关闭'));
      if (confirm && !confirm.disabled) confirm.click();
      return false;
    })()`), 'pane closed ' + id);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(async () => (await paneCount()) === 1, 'agent pane');

  // ---------- 1. Agent close → reopen resumes the native session ----------
  const agentClosed = await ev(`document.querySelector('.pane[data-term="${agentTerm.id}"] .nm')?.textContent`);
  ok(!!agentClosed, 'Agent 终端已显示：' + agentClosed);
  await closePaneUI(agentTerm.id);
  const aRec = (await closedList())[0];
  ok(aRec && aRec.kind === 'agent' && aRec.session === sid && aRec.profile === 'FakeClaude',
    `关闭记录：托管 Agent，engine/profile/原生会话 = ${JSON.stringify({ kind: aRec?.kind, engine: aRec?.engine, profile: aRec?.profile, session: aRec?.session })}`);
  const beforeAgentIds = new Set(await terminalIds());
  await ev(`window.loom.command('reopenClosedTerminal')`);
  await until(async () => (await terminalIds()).some((id) => !beforeAgentIds.has(id)), 'agent resumed');
  const resumedId = (await terminalIds()).find((id) => !beforeAgentIds.has(id));
  await until(() => {
    try { return fs.readFileSync(env.ARGO_QOL_ARGS, 'utf8').includes('--resume ' + sid); } catch { return false; }
  }, 'fake CLI received --resume');
  ok(true, `Agent 重开走 resume：fake CLI 收到 --resume ${sid}`);
  await until(async () => (await closedList()).length === 0, 'agent record consumed');

  // ---------- 2. split shells, cd, close, batch-unload guard, shortcut reopen ----------
  const activeTabId = () => ev(`(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; return c && c.active; })()`);
  const agentTab = await activeTabId();
  await ev(`window.loom.command('newTerminal')`);
  // The Agent tab already has one pane, so wait for the new tab to become
  // active; counting panes alone would race the async newTerminal call.
  await until(async () => (await activeTabId()) !== agentTab && (await paneCount()) === 1, 'shell terminal');
  const [shellA] = await leafIds();
  ok(!!shellA, '新 shell 已创建');
  await ev(`document.querySelector('.tabbar [aria-label="窗格布局"]').click()`);
  await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((b) => b.textContent.includes('向右拆分')).click()`);
  await until(async () => (await leafIds()).length === 2, 'split panes');
  const splitIds = await leafIds();
  const shellB = splitIds.find((id) => id !== shellA);
  ok(splitIds.length === 2 && !!shellB, '拆分出的第二个 shell 已创建');
  await api('POST', `/api/terminals/${shellB}/input`, { data: 'cd ' + sub + '\r', user: true });
  await until(async () => (await api('GET', `/api/terminals/${shellB}`)).cwdNow === sub, 'cwdNow = sub');
  const tabId = await ev(`(() => { const c = __loom.app.ui.contexts[${JSON.stringify(CTX)}]; return (c.tabs.find((t) => JSON.stringify(t.tree).includes('"id":"${shellB}"')) || {}).id; })()`);
  const treeBefore = await ev(`(() => { const c = __loom.app.ui.contexts[${JSON.stringify(CTX)}]; const t = c.tabs.find((x) => x.id === ${JSON.stringify(tabId)}); return t.tree; })()`);
  const idsInTree = treeBefore?.k ? [treeBefore.id] : [treeBefore?.a?.id, treeBefore?.b?.id].sort();
  ok(treeBefore?.d === 'h' && idsInTree.join() === [shellA, shellB].sort().join(), '两个 shell 在同一标签内水平拆分');
  const bSide = treeBefore.a.id === shellB ? 'a' : 'b';
  const otherShell = bSide === 'a' ? treeBefore.b.id : treeBefore.a.id;

  // Batch unload: switching workspace and back must not add a closed record.
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
  await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`), 'switched away');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws.id)} && document.documentElement.dataset.ready === '1'`), 'switched back');
  ok((await closedList()).length === 0, '工作区切换（批量卸载）没有写入关闭记录');

  await closePaneUI(shellB);
  const sRec = (await closedList())[0];
  ok(sRec && sRec.kind === 'shell' && sRec.cwd === sub && sRec.tabId === tabId && sRec.placement?.side === bSide,
    `shell 关闭记录：cwd=${sRec?.cwd} tab=${sRec?.tabId === tabId} side=${sRec?.placement?.side}`);

  // Screenshots: recently-closed list and the pane menu, 1280 and 900 wide.
  const openRecent = async () => { await ev(`window.loom.command('recentlyClosed')`); await until(() => ev(`!!document.querySelector('.dialog .session-list')`), 'recent modal'); };
  const closeDialog = async () => { if (await ev(`!!document.querySelector('.dialog')`)) await ev(`document.querySelector('.dialog button[aria-label="关闭"]')?.click()`); };
  const openMenu = async (id = shellA) => {
    await ev(`(() => { const el = document.querySelector('.pane[data-term="${id}"] .xterm-host'); const r = el.getBoundingClientRect(); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: r.left + 60, clientY: r.top + 80 })); })()`);
    await until(() => ev(`!!document.querySelector('.menu')`), 'pane menu');
  };
  const closeMenuUI = async () => ev(`document.querySelector('.menu')?.remove()`);
  await openRecent(); await shot('recently-closed-1280'); await closeDialog();
  await openMenu(); await shot('context-menu-1280'); await closeMenuUI();
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  await openRecent(); await shot('recently-closed-900'); await closeDialog();
  await openMenu(); await shot('context-menu-900'); await closeMenuUI();
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(300);

  // The shortcut, not the command id: Ctrl+Alt+Shift+T on this Linux host.
  const mods = 2 | 1 | 8; // Ctrl | Alt | Shift
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', modifiers: mods, key: 'T', code: 'KeyT', windowsVirtualKeyCode: 84, nativeVirtualKeyCode: 84 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', modifiers: mods, key: 'T', code: 'KeyT', windowsVirtualKeyCode: 84, nativeVirtualKeyCode: 84 });
  await until(async () => (await paneCount()) === 2, 'shortcut reopened the shell');
  const afterLeafIds = await leafIds();
  const reopenedShell = afterLeafIds.find((id) => !splitIds.includes(id));
  ok(!!reopenedShell, '快捷键重开产生了新 shell');
  await until(async () => (await api('GET', `/api/terminals/${reopenedShell}`)).cwdNow === sub, 'reopened cwd');
  const treeAfter = await ev(`(() => { const c = __loom.app.ui.contexts[${JSON.stringify(CTX)}]; const t = c.tabs.find((x) => x.id === ${JSON.stringify(tabId)}); return t.tree; })()`);
  const reopenedSide = treeAfter?.a?.id === reopenedShell ? 'a' : treeAfter?.b?.id === reopenedShell ? 'b' : '';
  const otherAfter = reopenedSide === 'a' ? treeAfter?.b?.id : treeAfter?.a?.id;
  ok(treeAfter?.d === 'h' && reopenedSide === bSide && otherAfter === otherShell && Math.abs(treeAfter.r - treeBefore.r) < 0.001,
    `重开回到原标签/原拆分位置（side ${reopenedSide}, ratio ${treeAfter?.r}）`);
  ok((await closedList()).length === 0, '重开后从最近关闭列表移除');

  // ---------- 3. copy / save all output ----------
  const longLine = 'L'.repeat(220) + 'END';
  await api('POST', `/api/terminals/${reopenedShell}/input`, {
    data: `printf 'CJK 宽字符：你好世界\\n'\rprintf '%s\\n' '${longLine}'\rprintf 'tail spaces   \\n'\r`, user: true,
  });
  await sleep(1200);
  await ev(`window.__copied = null; Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (s) => { window.__copied = s; } } })`);
  await openMenu(reopenedShell);
  await ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('复制全部输出')).click()`);
  await until(() => ev(`typeof window.__copied === 'string'`), 'clipboard write');
  const copied = await ev(`window.__copied`);
  ok(copied.includes('CJK 宽字符：你好世界'), '复制内容包含 CJK');
  ok(copied.includes(longLine), 'wrapped 长行合并为一行');
  ok(!copied.split('\n').some((l) => /[ \t]+$/.test(l)), '行尾空白已去掉');
  ok(!copied.includes('\n' + 'L'.repeat(220) + '\n'), '长行没有在折行处断成两行');

  await ev(`(() => {
    window.__download = null;
    const orig = URL.createObjectURL.bind(URL);
    URL.createObjectURL = (b) => { window.__blob = b; return orig(b); };
    HTMLAnchorElement.prototype.click = function () { window.__download = { name: this.download, href: this.href }; };
  })()`);
  // The palette command acts on the focused pane; make the output pane the
  // keyboard owner so copy and save read the same buffer.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(reopenedShell)})`);
  await until(() => ev(`document.activeElement?.closest?.('.pane')?.dataset?.term === ${JSON.stringify(reopenedShell)}`), 'reopened shell focused');
  await ev(`window.loom.command('saveTerminalOutput')`);
  await until(() => ev(`!!window.__download`), 'download clicked');
  const download = await ev(`window.__download`);
  const saved = await ev(`window.__blob.text()`);
  if (saved !== copied) {
    let i = 0;
    while (i < saved.length && i < copied.length && saved[i] === copied[i]) i++;
    console.log('saved/copied differ at', i, JSON.stringify(copied.slice(Math.max(0, i - 40), i + 80)), 'vs', JSON.stringify(saved.slice(Math.max(0, i - 40), i + 80)));
  }
  ok(saved === copied, '保存文件内容与剪贴板一致');
  ok(/^.+-\d{8}-\d{6}\.txt$/.test(download.name), '文件名 <标题>-<时间>.txt：' + download.name);

  // 「粘贴」 in the same menu reads the clipboard and types it like ⌘V.
  await ev(`navigator.clipboard.readText = async () => 'echo menu-paste-ok'`);
  await openMenu(reopenedShell);
  await ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent === '粘贴').click()`);
  // The split pane is narrow and the prompt carries the cwd (under TMPDIR), so
  // the typed text may wrap: read the cursor's logical line, not one row.
  await until(() => ev(`(() => {
    const b = __loom.term.paneOf(${JSON.stringify(reopenedShell)}).term.buffer.active;
    let y = b.cursorY + b.baseY, text = b.getLine(y)?.translateToString(true) ?? '';
    while (y > 0 && b.getLine(y)?.isWrapped) text = b.getLine(--y).translateToString(false) + text;
    return text.includes('echo menu-paste-ok');
  })()`), 'menu paste echoed');
  ok(true, '右键「粘贴」把剪贴板文本输入终端');

  // ---------- 4. FT46-01 关闭其他标签 → one batch, ⌘⇧T reopens it whole ----------
  const ctxTabs = () => ev(`__loom.app.ui.contexts[${JSON.stringify(CTX)}].tabs.map((t) => ({ id: t.id, tree: t.tree }))`);
  const leavesOf = (n) => (!n ? [] : n.k ? [n.id] : [...leavesOf(n.a), ...leavesOf(n.b)]);
  const toastText = () => ev(`[...document.querySelectorAll('.toast')].map((t) => t.textContent).join(' | ')`);
  const tabMenuItem = async (tabId, label) => {
    await ev(`(() => { const el = document.querySelector('#center .tab[data-tab="${tabId}"]'); const r = el.getBoundingClientRect(); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: r.left + 10, clientY: r.top + 5 })); })()`);
    await until(() => ev(`!!document.querySelector('.menu')`), 'tab menu');
    await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.textContent.trim() === ${JSON.stringify(label)}).click()`);
  };
  const resumeCount = () => fs.readFileSync(env.ARGO_QOL_ARGS, 'utf8').split('--resume ' + sid).length - 1;
  await ev(`window.loom.command('newTerminal')`);
  await until(async () => (await ctxTabs()).length === 3, 'third tab');
  const tabs4 = await ctxTabs();
  const keepTab = tabs4[2];
  const [keepShell] = leavesOf(keepTab.tree);
  await until(() => ev(`!!document.querySelector('.pane[data-term="${keepShell}"]')`), 'third shell pane');
  const resumesBefore = resumeCount();
  await tabMenuItem(keepTab.id, '关闭其他标签');
  // The Agent is alive, so the one combined question comes first.
  await until(() => ev(`!!document.querySelector('.dialog')`), 'close-others confirm');
  await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent.includes('结束并关闭')).click()`);
  await until(async () => (await ctxTabs()).length === 1, 'others closed');
  const batch = await closedList();
  ok(batch.length === 3 && new Set(batch.map((r) => r.batch)).size === 1 && batch[0].batch && batch.every((r) => r.why === 'others' && r.slot),
    `一次「关闭其他标签」记成一批 3 个：${JSON.stringify(batch.map((r) => [r.kind, r.batch, r.why]))}`);
  ok(new Set(batch.map((r) => r.id)).size === 3, '同一批的每个终端各有独立记录 id');
  ok(/已关闭 3 个终端 · .+ 重新打开这 3 个/.test(await toastText()), '批量关闭提示写清「重新打开这 3 个」：' + await toastText());

  await openRecent();
  const folded = await ev(`[...document.querySelectorAll('.dialog .session-list > [role="listitem"]')].map((r) => r.textContent)`);
  ok(folded.length === 1 && folded[0].includes('3 个终端 · 关闭其他标签'), '最近关闭里这一批折成一行：' + JSON.stringify(folded));
  ok(await ev(`document.querySelector('.closed-members').hidden && document.querySelector('.closed-expand').getAttribute('aria-expanded') === 'false'`), '成员默认收起');
  await shot('batch-folded-1280');
  await ev(`document.querySelector('.closed-expand').click()`);
  ok(await ev(`!document.querySelector('.closed-members').hidden && document.querySelectorAll('.closed-members .closed-row').length === 3 && document.querySelector('.closed-expand').getAttribute('aria-expanded') === 'true'`), '展开后列出 3 个，可单选');
  await shot('batch-expanded-1280');
  await closeDialog();

  // The shortcut, as a user presses it. The Agent's resume fails once
  // (injected 500): the shells come back, the Agent stays listed and named.
  await ev(`(() => {
    window.__failResume = 1;
    const real = window.fetch;
    window.fetch = (u, o) => {
      if (window.__failResume > 0 && String(u).includes('/api/sessions/') && String(u).includes('/resume') && o?.method === 'POST') {
        window.__failResume--;
        return Promise.resolve(new Response(JSON.stringify({ error: 'injected failure' }), { status: 500, headers: { 'Content-Type': 'application/json' } }));
      }
      return real(u, o);
    };
  })()`);
  const shortcutT = async () => {
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', modifiers: mods, key: 'T', code: 'KeyT', windowsVirtualKeyCode: 84, nativeVirtualKeyCode: 84 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', modifiers: mods, key: 'T', code: 'KeyT', windowsVirtualKeyCode: 84, nativeVirtualKeyCode: 84 });
  };
  await shortcutT();
  await until(async () => (await ctxTabs()).length === 2, 'partial batch reopened', 30000);
  ok(await ev(`window.__failResume === 0`), '注入的 resume 失败已触发');
  const partial = await closedList();
  ok(partial.length === 1 && partial[0].kind === 'agent' && partial[0].batch === batch[0].batch, '失败的 Agent 留在最近关闭里，成功的已移除：' + JSON.stringify(partial.map((r) => r.kind)));
  ok(/已重新打开 2 个终端；1 个未能打开（「.+」），仍在「最近关闭」里/.test(await toastText()), '提示点名未能打开的：' + await toastText());
  ok(resumeCount() === resumesBefore, '失败的那次没有启动 CLI');
  // Retry: the one left reopens on its own, back at its recorded tab position.
  await shortcutT();
  await until(async () => (await ctxTabs()).length === 3, 'batch reopened', 30000);
  const tabs5 = await ctxTabs();
  ok(tabs5.map((t) => t.id).join() === tabs4.map((t) => t.id).join(), `整批回来（失败的一个重试后），标签与顺序不变：${tabs5.map((t) => t.id)} vs ${tabs4.map((t) => t.id)}`);
  const splitBack = tabs5[1].tree;
  ok(splitBack.d === tabs4[1].tree.d && splitBack.r === tabs4[1].tree.r && !!splitBack.a?.k && !!splitBack.b?.k, `原分屏按原方向/比例恢复：${JSON.stringify(splitBack)}`);
  await until(() => resumeCount() > resumesBefore, 'batch agent resumed');
  ok(true, '批里的 Agent 走 resume 恢复原会话');
  ok((await closedList()).length === 0, '整批重开后从最近关闭移除');

  // ---------- 5. FT15-02 收拾这个上下文… ----------
  for (const n of [4, 5]) {
    await ev(`window.loom.command('newTerminal')`);
    await until(async () => (await ctxTabs()).length === n, 'tab ' + n);
  }
  const tabs6 = await ctxTabs();
  const [shA, shR] = leavesOf(tabs6[1].tree);
  const [shK] = leavesOf(tabs6[2].tree);
  const [shD] = leavesOf(tabs6[3].tree);
  const [shE] = leavesOf(tabs6[4].tree);
  const [agentPane] = leavesOf(tabs6[0].tree);
  await until(() => ev(`[${JSON.stringify([shA, shR, shK, shD, shE])}].flat().every((id) => !!__loom.term.paneOf(id)?.blocks)`), 'shell panes ready');
  // D70 block state is the page's: mark the newest block per shell (a seq
  // above anything real shell integration sent).
  let seq = 1e6;
  const setBlock = (id, state) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); p.blocks.onBlock({ seq: ${++seq}, state: ${JSON.stringify(state)}, command: 'x', start: p.blocks.pos ?? 1 }); })()`);
  for (const id of [shA, shK, shD, shE]) await setBlock(id, 'done');
  await setBlock(shR, 'running');
  await tabMenuItem(tabs6[2].id, '收拾这个上下文…');
  await until(() => ev(`!!document.querySelector('.dialog .tidy-row')`), 'tidy dialog');
  const tidyRows = () => ev(`[...document.querySelectorAll('.dialog .tidy-row')].map((r) => ({ term: r.dataset.pane.slice(9), on: r.querySelector('input').checked, text: r.querySelector('.session-time').textContent }))`);
  const okLabel = () => ev(`document.querySelector('.dialog footer .btn.danger').textContent`);
  const rows0 = await tidyRows();
  const picked = rows0.filter((r) => r.on).map((r) => r.term).sort();
  ok(rows0.length === 6 && picked.join() === [shA, shK, shD, shE].sort().join(), `预选停在提示符的 4 个终端，不选运行中的终端和 Agent：${JSON.stringify(rows0)}`);
  ok(rows0.find((r) => r.term === shR).text === '运行中' && !rows0.find((r) => r.term === agentPane).on, '运行中的终端标「运行中」，未预选');
  ok(await okLabel() === '关闭 4 个', '按钮写「关闭 4 个」');
  await ev(`document.querySelector('.dialog .tidy-row[data-pane="terminal:${shD}"] input').click()`);
  ok(await okLabel() === '关闭 3 个', '取消勾选后按钮跟着变');
  await ev(`document.querySelector('.dialog .tidy-row[data-pane="terminal:${shD}"] input').click()`);
  await shot('tidy-1280');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  await shot('tidy-900');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  // Between the list and the button the third shell starts a command.
  await setBlock(shK, 'running');
  await ev(`document.querySelector('.dialog footer .btn.danger').click()`);
  await until(() => ev(`[${JSON.stringify([shA, shD, shE])}].flat().every((id) => !document.querySelector('.pane[data-term="' + id + '"]'))`), 'tidy closed');
  ok(await ev(`!!document.querySelector('.pane[data-term="${shK}"]')`), '列表打开期间开始跑命令的终端没有被关');
  ok(/状态有变化，没有关闭；已关闭 3 个/.test(await toastText()), '提示哪个因状态变化没关：' + await toastText());
  const tidyRecs = await closedList();
  ok(tidyRecs.length === 3 && tidyRecs.every((r) => r.why === 'tidy' && r.batch === tidyRecs[0].batch), '收拾关闭的记成一批「收拾上下文」');
  // A, D and E are shells at the same cwd with the same title: one identity.
  // Reopening one member from the expanded row leaves the other two.
  const twins = new Set(tidyRecs.map((r) => [r.context, r.cwd, r.title].join('|'))).size === 1;
  await openRecent();
  await ev(`document.querySelector('.closed-expand').click()`);
  await ev(`document.querySelector('.closed-members .closed-row').click()`);
  await until(async () => (await ctxTabs()).length === 4, 'one member reopened');
  const left = await closedList();
  ok(twins && left.length === 2 && left.every((r) => r.batch === tidyRecs[0].batch), `单独重开一个后，同身份的另外 2 个仍留在这一批（同 cwd/标题：${twins}）`);
  await ev(`window.loom.command('reopenClosedTerminal')`);
  await until(async () => (await ctxTabs()).length === 5 && leavesOf((await ctxTabs())[1].tree).length === 2, 'tidy batch reopened', 30000);
  const tabs7 = await ctxTabs();
  const back = tabs7[1].tree;
  const sideR = tabs6[1].tree.a.id === shR ? 'a' : 'b';
  ok(tabs7.slice(0, 4).map((t) => t.id).join() === tabs6.slice(0, 4).map((t) => t.id).join() && back.d === tabs6[1].tree.d && back.r === tabs6[1].tree.r && back[sideR].id === shR,
    `收拾的其余一批回到原标签：分屏里留着的终端在原侧，新终端回到另一侧，第 4 个标签回到原位（${JSON.stringify(back)}）`);
  ok((await closedList()).length === 0, '整批重开后最近关闭为空');
  // BG219-01: rows checked by hand that are still running ask before they
  // end, naming only those; 取消 closes nothing.
  await setBlock(shK, 'done');
  const allLeaves = async () => (await ctxTabs()).flatMap((t) => leavesOf(t.tree)).sort().join();
  const leavesBefore = await allLeaves();
  await tabMenuItem((await ctxTabs())[2].id, '收拾这个上下文…');
  await until(() => ev(`!!document.querySelector('.dialog .tidy-row')`), 'tidy dialog again');
  const checkRow = (id) => ev(`(() => { const i = document.querySelector('.dialog .tidy-row[data-pane="terminal:${id}"] input'); if (!i.checked) i.click(); })()`);
  await checkRow(shR);
  await checkRow(agentPane);
  const picked2 = (await tidyRows()).filter((r) => r.on).length;
  await ev(`document.querySelector('.dialog footer .btn.danger').click()`);
  await until(() => ev(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('结束并关闭'))`), 'BG219 tidy asks before ending', 5000);
  const ask = await ev(`[...document.querySelectorAll('.dialog')].at(-1).textContent`);
  const names = await ev(`[${JSON.stringify(shR)}, ${JSON.stringify(agentPane)}].map((id) => __loom.term.paneOf(id).label())`);
  ok(names.every((n) => ask.includes(`「${n}」`)) && /Agent 的对话保存在会话库/.test(ask), `勾上的在跑终端和 Agent 关闭前点名确认：${ask.slice(0, 160)}`);
  const askedNames = (ask.match(/「[^」]+」/g) || []).length;
  ok(askedNames === 2, `只点名需要确认的 2 个（勾了 ${picked2} 个）：${askedNames}`);
  await ev(`[...document.querySelectorAll('.dialog')].at(-1).querySelector('button[aria-label="关闭"]').click()`);
  await sleep(300);
  ok(await allLeaves() === leavesBefore && !(await ev(`!!document.querySelector('.dialog')`)), '取消确认后一个都没关');
  ok((await closedList()).length === 0, '取消确认后没有关闭记录');
  // Accept: only the running shell R is checked; 结束并关闭 ends it.
  await tabMenuItem((await ctxTabs())[2].id, '收拾这个上下文…');
  await until(() => ev(`!!document.querySelector('.dialog .tidy-row')`), 'tidy dialog third');
  await ev(`document.querySelectorAll('.dialog .tidy-row input').forEach((i) => { if (i.checked) i.click(); })`);
  await checkRow(shR);
  await ev(`document.querySelector('.dialog footer .btn.danger').click()`);
  await until(() => ev(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('结束并关闭'))`), 'BG219 asks for R');
  ok(/「[^」]+」 还在运行。关闭标签会结束这个终端，无法恢复/.test(await ev(`[...document.querySelectorAll('.dialog')].at(-1).textContent`)), '只勾一个普通终端时用单数文案');
  await ev(`[...[...document.querySelectorAll('.dialog')].at(-1).querySelectorAll('.btn')].find((b) => b.textContent.includes('结束并关闭')).click()`);
  await until(() => ev(`!document.querySelector('.pane[data-term="${shR}"]')`), 'R ended after confirm');
  ok((await closedList()).length === 1, '确认后关闭并记进最近关闭');
  await ev(`window.loom.command('reopenClosedTerminal')`);
  await until(async () => leavesOf((await ctxTabs())[1].tree).length === 2, 'R reopened into its split');
  // BG364-01: a finished Agent with background commands (its card's
  // backgroundCommands, as loomd sends) is not preselected, says so, and asks
  // 「仍然关闭」 naming them. One that starts them after the list opened stays.
  // This seam represents a completed turn; clear interrupted inherited from
  // the earlier close/resume fixture as well as setting state=done.
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agentPane)}); const card = Object.getPrototypeOf(p).card; window.__bg364 = 0;
    p.card = () => ({ ...card.call(p), state: 'done', interrupted: false, stateText: '', stateStartedAt: new Date().toISOString(), unread: false, backgroundCommands: window.__bg364, backgroundNames: ['npm run dev', 'go test ./...'] }); })()`);
  const agentRow = async () => (await tidyRows()).find((r) => r.term === agentPane);
  await tabMenuItem((await ctxTabs())[2].id, '收拾这个上下文…');
  await until(() => ev(`!!document.querySelector('.dialog .tidy-row')`), 'tidy dialog bg');
  await ev(`document.querySelectorAll('.dialog .tidy-row input').forEach((i) => { if (i.checked) i.click(); })`);
  await checkRow(agentPane);
  ok((await agentRow()).text === '已完成', '没有后台命令的完成 Agent 写「已完成」：' + (await agentRow()).text);
  await ev(`window.__bg364 = 2; __loom.term.paneOf(${JSON.stringify(agentPane)}).update()`);
  ok(await ev(`(() => { const e=__loom.term.paneOf(${JSON.stringify(agentPane)}).tagEl; return !e.hidden && e.getAttribute('role')==='button' && e.tabIndex===0 && e.textContent==='后台 2'; })()`), '后台命令标记保留键盘可达的 button 语义');
  await ev(`document.querySelector('.dialog footer .btn.danger').click()`);
  const agentName = await ev(`__loom.term.paneOf(${JSON.stringify(agentPane)}).label()`);
  await until(async () => (await toastText()).includes(`「${agentName}」状态有变化，没有关闭`), 'bg started: kept');
  ok(await ev(`!!document.querySelector('.pane[data-term="${agentPane}"]') && ![...document.querySelectorAll('.dialog')].length`), '列表打开后才启动后台命令的 Agent 没被关，也没弹确认');
  await tabMenuItem((await ctxTabs())[2].id, '收拾这个上下文…');
  await until(() => ev(`!!document.querySelector('.dialog .tidy-row')`), 'tidy dialog bg 2');
  const bgRow = await agentRow();
  ok(!bgRow.on && bgRow.text === '已完成 · 后台 2 个命令', '带后台命令的 Agent 不预选，写「已完成 · 后台 2 个命令」：' + JSON.stringify(bgRow));
  await ev(`document.querySelectorAll('.dialog .tidy-row input').forEach((i) => { if (i.checked) i.click(); })`);
  await checkRow(agentPane);
  await ev(`document.querySelector('.dialog footer .btn.danger').click()`);
  await until(() => ev(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('仍然关闭'))`), 'BG364 asks', 5000);
  ok(/还有 2 个后台命令在跑：npm run dev、go test \.\/\.\.\./.test(await ev(`[...document.querySelectorAll('.dialog')].at(-1).textContent`)), '确认里点名后台命令，按钮写「仍然关闭」');
  await ev(`[...document.querySelectorAll('.dialog')].at(-1).querySelector('button[aria-label="关闭"]').click()`);
  await sleep(300);
  ok(await ev(`!!document.querySelector('.pane[data-term="${agentPane}"]')`), '取消后 Agent 仍在');
  await ev(`delete __loom.term.paneOf(${JSON.stringify(agentPane)}).card`);

  // ---------- 6. FT110-01 equal splits ----------
  await ev(`window.loom.command('newTerminal')`);
  await until(async () => (await ctxTabs()).length === 6, 'split tab');
  const colWidths = () => ev(`(() => {
    const view = document.querySelector('.term-tabview:not([hidden])');
    const ps = [...view.querySelectorAll('.pane')].filter((p) => p.offsetParent);
    const total = ps.reduce((s, p) => s + p.getBoundingClientRect().width, 0);
    return ps.map((p) => Math.round(p.getBoundingClientRect().width / total * 1000) / 1000);
  })()`);
  const evenly = (ws, n) => ws.length === n && ws.every((w) => Math.abs(w - 1 / n) < 0.01);
  for (const n of [2, 3, 4]) {
    await ev(`window.loom.command('splitTerminal')`);
    await until(async () => (await leafIds()).length === n, 'split ' + n);
  }
  await until(async () => evenly(await colWidths(), 4), 'four equal columns', 5000).catch(() => {});
  ok(evenly(await colWidths(), 4), `连按三次 ⌘D 得到 4 个等宽列：${await colWidths()}`);
  const cols = await leafIds();
  await closePaneUI(cols[1]);
  await until(async () => evenly(await colWidths(), 3), 'three equal', 5000).catch(() => {});
  ok(evenly(await colWidths(), 3), `关掉等分行里的一个，剩下的重新等分：${await colWidths()}`);
  await ev(`window.loom.command('reopenClosedTerminal')`);
  await until(async () => (await leafIds()).length === 4, 'column reopened');
  await until(async () => evenly(await colWidths(), 4), 'reopened equal', 5000).catch(() => {});
  ok(evenly(await colWidths(), 4), `⌘⇧T 重开回到等分行里，仍然等分：${await colWidths()}`);
  // Drag-like keyboard steps on the first divider make the row uneven.
  for (let i = 0; i < 5; i++) await ev(`document.querySelector('.term-tabview:not([hidden]) .pane-divider').dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }))`);
  const dragged = await colWidths();
  ok(!evenly(dragged, 4), `拖过分隔条后不再等分：${dragged}`);
  await closePaneUI((await leafIds())[3]);
  const kept = await colWidths();
  ok(kept.length === 3 && !evenly(kept, 3), `拖过的行关掉一个后保持用户的比例：${kept}`);
  // A real double click (pointer down/up twice) on the first divider.
  const sash = await ev(`(() => { const r = document.querySelector('.term-tabview:not([hidden]) .pane-divider').getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
  for (const clickCount of [1, 2]) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: sash.x, y: sash.y, button: 'left', clickCount });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: sash.x, y: sash.y, button: 'left', clickCount });
  }
  await until(async () => evenly(await colWidths(), 3), 'dblclick even', 5000).catch(() => {});
  ok(evenly(await colWidths(), 3), `双击分隔条等分：${await colWidths()}`);
  for (let i = 0; i < 5; i++) await ev(`document.querySelector('.term-tabview:not([hidden]) .pane-divider').dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true }))`);
  ok(!evenly(await colWidths(), 3), '再拖一次');
  ok(await ev(`window.loom.command('equalizePanes')`) !== false, '命令「均分窗格」可执行');
  await until(async () => evenly(await colWidths(), 3), 'command even', 5000).catch(() => {});
  ok(evenly(await colWidths(), 3), `命令「均分窗格」等分当前标签：${await colWidths()}`);
  const savedEven = await ev(`(() => { const c = __loom.app.ui.contexts[${JSON.stringify(CTX)}]; const t = c.tabs.find((x) => x.id === c.active); return t.tree; })()`);
  ok(Math.abs(savedEven.r - 2 / 3) < 1e-6 || Math.abs(savedEven.r - 1 / 3) < 1e-6, '等分写进了布局状态：' + JSON.stringify(savedEven));
  // Closing the whole split tab (its × button) is one batch too; ⌘⇧T brings
  // the tab back with its three equal columns.
  const evenTab = await activeTabId();
  await ev(`document.querySelector('#center .tab[data-tab="${evenTab}"] .close').click()`);
  if (await until(() => ev(`!!document.querySelector('.dialog') || !document.querySelector('#center .tab[data-tab="${evenTab}"]')`), 'tab close')) {
    await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent.includes('结束并关闭'))?.click()`);
  }
  await until(() => ev(`!document.querySelector('#center .tab[data-tab="${evenTab}"]')`), 'split tab closed');
  const tabBatch = await closedList();
  ok(tabBatch.length === 3 && tabBatch.every((r) => r.why === 'tab' && r.batch === tabBatch[0].batch), '关闭一个含 3 个分屏的标签记成一批「关闭标签」');
  await ev(`window.loom.command('reopenClosedTerminal')`);
  await until(() => ev(`!!document.querySelector('#center .tab[data-tab="${evenTab}"]')`), 'split tab reopened', 30000);
  await until(async () => evenly(await colWidths(), 3), 'reopened tab even', 5000).catch(() => {});
  ok(await activeTabId() === evenTab && evenly(await colWidths(), 3), `整个标签按原 id 回来并切过去，3 列仍等分：${await colWidths()}`);

  // ---------- 7. FT110-02 a shell that exited reopens in place ----------
  await ev(`window.loom.command('newTerminal')`);
  await until(async () => (await ctxTabs()).length === 7, 'tab for exit');
  await ev(`window.loom.command('splitTerminal')`);
  await until(async () => leavesOf((await ctxTabs()).at(-1).tree).length === 2, 'split for exit');
  const exitTab = (await ctxTabs()).at(-1);
  const [, shX] = leavesOf(exitTab.tree);
  await api('POST', `/api/terminals/${shX}/input`, { data: `cd ${sub}\recho PREV-MARK-110\rexit\r`, user: true });
  const banner = (id) => ev(`(() => { const b = document.querySelector('.pane[data-term="${id}"] .pane-banner'); return b && !b.hidden ? { text: b.textContent, btns: [...b.querySelectorAll('button')].map((x) => x.textContent) } : null; })()`);
  const b0 = await until(async () => { const b = await banner(shX); return b && b.btns.length ? b : false; }, 'exit banner actions', 10000);
  ok(b0.text.includes('进程已退出') && b0.btns.join('|') === '在此重新打开|关闭', '普通终端退出后横幅给「在此重新打开」「关闭」：' + JSON.stringify(b0));
  await shot('exit-banner');
  // Pressed twice before the create returns: still one new shell.
  const before110 = (await terminalIds()).length;
  await ev(`(() => { const b = [...document.querySelectorAll('.pane[data-term="${shX}"] .pane-banner button')].find((x) => x.textContent === '在此重新打开'); b.click(); b.click(); })()`);
  const shY = await until(async () => { const l = leavesOf((await ctxTabs()).at(-1).tree); return l.length === 2 && !l.includes(shX) && l[1]; }, 'reopened in place', 15000);
  await sleep(800);
  ok((await terminalIds()).length === before110, `连点两次只新开一个（旧的移除、新的一个，共 ${(await terminalIds()).length} / 之前 ${before110}）`);
  const treeY = (await ctxTabs()).at(-1).tree;
  ok(treeY.d === exitTab.tree.d && treeY.r === exitTab.tree.r && treeY.b.id === shY, '在原窗格位置重开（同一标签、同一侧、比例不变）');
  await until(async () => (await api('GET', `/api/terminals/${shY}`)).cwdNow === sub, 'reopened cwd', 10000);
  ok(true, '新终端在退出时的目录 ' + sub);
  ok(!(await terminalIds()).includes(shX), '退出的旧终端已从服务端移除');
  const prev = await ev(`(() => { const el = document.querySelector('.pane[data-term="${shY}"] .pane-prev'); return el && { text: el.querySelector('pre').textContent, label: el.getAttribute('aria-label') }; })()`);
  ok(prev && prev.text.includes('PREV-MARK-110') && prev.label === '上次输出', '旧输出保留在新终端上方的「上次输出」：' + JSON.stringify(prev && { ...prev, text: prev.text.slice(-60) }));
  await shot('prev-output');
  await ev(`document.querySelector('.pane[data-term="${shY}"] .pane-prev button[aria-label="关闭上次输出"]').click()`);
  ok(await ev(`!document.querySelector('.pane[data-term="${shY}"] .pane-prev')`), '「上次输出」可以关掉');
  // Keyboard: the banner takes focus; Enter reopens.
  await api('POST', `/api/terminals/${shY}/input`, { data: 'exit\r', user: true });
  await until(async () => (await banner(shY))?.btns.length, 'second exit banner', 10000);
  await ev(`document.querySelector('.pane[data-term="${shY}"] .pane-banner').focus()`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  const shZ = await until(async () => { const l = leavesOf((await ctxTabs()).at(-1).tree); return l.length === 2 && !l.includes(shY) && l[1]; }, 'Enter reopened', 15000);
  ok(!!shZ, '横幅获得焦点时 Enter 等同「在此重新打开」');
  // 关闭: the pane closes like its × (the split collapses).
  await api('POST', `/api/terminals/${shZ}/input`, { data: 'exit\r', user: true });
  await until(async () => (await banner(shZ))?.btns.length, 'third exit banner', 10000);
  await ev(`[...document.querySelectorAll('.pane[data-term="${shZ}"] .pane-banner button')].find((b) => b.textContent === '关闭').click()`);
  await until(async () => leavesOf((await ctxTabs()).at(-1).tree).length === 1, 'closed from banner', 10000);
  ok(true, '横幅「关闭」关掉这个窗格');
  // A managed Agent that ended keeps its own end entries: no reopen here.
  const agentLeaf = leavesOf((await ctxTabs())[0].tree)[0];
  await api('POST', `/api/terminals/${agentLeaf}/input`, { data: '\x03', user: true }).catch(() => {});
  const ab = await until(async () => { const b = await banner(agentLeaf); return b || false; }, 'agent exit banner', 10000).catch(() => null);
  ok(!ab || !ab.btns.includes('在此重新打开'), 'Agent 窗格退出后不给「在此重新打开」：' + JSON.stringify(ab));

  // ---------- 8. FT66-01 remote mark from the real ssh argv ----------
  // A split tab of its own: the steps above closed and reopened the shells.
  await ev(`window.loom.command('newTerminal')`);
  await until(async () => (await activeTabId()) !== evenTab && (await leafIds()).length === 1, 'remote tab');
  await ev(`window.loom.command('splitTerminal')`);
  await until(async () => (await leafIds()).length === 2, 'remote split');
  const [rA, rB] = await leafIds();
  await until(() => ev(`[${JSON.stringify(rA)}, ${JSON.stringify(rB)}].every((id) => !!__loom.term.paneOf(id)?.blocks && !!document.querySelector('.pane[data-term="' + id + '"] .pane-remote'))`), 'remote panes ready');
  // The listener accepts and never speaks: ssh stays in its handshake until
  // the test drops the connection (a lost link, no keypress in the pane).
  sshd = net.createServer((c) => { held.add(c); c.on('error', () => {}); });
  await new Promise((r) => sshd.listen(0, '127.0.0.1', r));
  const sshPort = sshd.address().port;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(rA)})`);
  await ev(`(() => {
    window.__remoteMut = { add: 0, remove: 0 };
    const hit = (n) => n.nodeType === 1 && (n.matches('.tab-remote') || n.querySelector('.tab-remote'));
    new MutationObserver((ms) => { for (const m of ms) { for (const n of m.addedNodes) if (hit(n)) __remoteMut.add++; for (const n of m.removedNodes) if (hit(n)) __remoteMut.remove++; } })
      .observe(document.querySelector('.tabs') || document.body, { childList: true, subtree: true });
  })()`);
  ok(await ev(`!document.querySelector('.tab-remote') && document.querySelector('.pane[data-term="${rA}"] .pane-remote').hidden`), '本机 shell 没有「→ host」');
  // Typed in the page, as the user does: its Enter is what re-reads the terminal.
  await api('POST', `/api/terminals/${rA}/input`, { data: '\x15', user: true }); // an empty line to type on
  await until(() => ev(`document.activeElement?.closest?.('.pane')?.dataset?.term === ${JSON.stringify(rA)}`), 'remote shell focused');
  await page.send('Input.insertText', { text: `ssh -F /dev/null -o BatchMode=yes -p ${sshPort} deploy@127.0.0.1` });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  const mark = await until(() => ev(`(() => {
    const t = document.querySelector('.tab[aria-selected="true"] .tab-remote');
    const p = document.querySelector('.pane[data-term="${rA}"] .pane-remote');
    return t && p && !p.hidden && p.checkVisibility() ? { tab: t.textContent, tabTitle: t.title, pane: p.textContent, aria: t.closest('.tab').getAttribute('aria-label') } : null;
  })()`), 'remote mark').catch(async (e) => {
    console.log('server remote:', JSON.stringify((await api('GET', `/api/terminals/${rA}`)).remote), 'page remote:', await ev(`JSON.stringify(__loom.term.paneOf(${JSON.stringify(rA)})?.info?.remote)`));
    throw e;
  });
  ok(mark.tab === '→ 127.0.0.1' && mark.pane === '→ 127.0.0.1', `标签与窗格头都标「→ host」：${mark.tab} / ${mark.pane}`);
  ok(mark.tabTitle.includes(`deploy@127.0.0.1:${sshPort}`) && mark.tabTitle.includes('ssh'), 'hover 写完整目标：' + JSON.stringify(mark.tabTitle));
  ok(mark.aria.includes('在 127.0.0.1 上'), '读屏标签名带远端主机');
  await shot('remote-mark-1280');
  // Refresh cycles plus terminal output: the mark is patched in place. The
  // hold also outlasts the 1.6/4/8 s startup probes after Enter, so only the
  // 3 s re-read of a remote terminal can see the link drop below.
  await api('POST', `/api/terminals/${rB}/input`, { data: 'echo tick\r', user: true });
  await sleep(9000);
  ok(await ev(`__remoteMut.add === 1 && __remoteMut.remove === 0 && !!document.querySelector('.tab-remote')`), '连接期间「→ host」不闪：' + JSON.stringify(await ev('__remoteMut')));
  for (const c of held) c.destroy();
  await until(() => ev(`!document.querySelector('.tab-remote') && document.querySelector('.pane[data-term="${rA}"] .pane-remote').hidden`), 'remote mark cleared', 10000);
  ok(true, 'ssh 断开（无按键）后标记消失');
  held.clear();

  // ---------- 9. FT66-02 reconnect banner, FT66-03 split to the same host, BG145 ----------
  const pane = (id) => `.pane[data-term="${id}"]`;
  const dropOf = (id) => ev(`(() => { const el = document.querySelector('${pane(id)} .pane-ssh-drop'); return el && !el.hidden && el.checkVisibility() ? el.textContent : null; })()`);
  const clickReconnect = (id) => ev(`[...document.querySelectorAll('${pane(id)} .pane-ssh-drop button')].find((b) => b.textContent === '重新连接').click()`);
  const marked = (id) => ev(`(() => { const el = document.querySelector('${pane(id)} .pane-remote'); return !!el && !el.hidden; })()`);
  const sshLine = `ssh -F /dev/null -o BatchMode=yes -p ${sshPort} deploy@127.0.0.1`;
  ok((await until(() => dropOf(rA), 'drop banner', 10000)).includes('到 127.0.0.1 的 ssh 已断开'), '断开（退出码 255）后窗格顶部给「重新连接」');
  await shot('ssh-drop-1280');
  // A failed write (socket and HTTP both refuse) keeps the offer; nothing typed.
  await ev(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(rA)});
    window.__sockSend = p.sock.send; p.sock.send = () => false;
    window.__fetch = window.fetch; window.fetch = (u, o) => String(u).includes('/input') ? Promise.reject(new TypeError('offline')) : window.__fetch(u, o);
  })()`);
  await clickReconnect(rA);
  await sleep(800);
  ok(!!(await dropOf(rA)), '写入失败时「重新连接」仍在，可以再点');
  await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(rA)}); p.sock.send = window.__sockSend; window.fetch = window.__fetch; })()`);
  // Still offline (refused): the retry fails at once and is offered again.
  await new Promise((r) => sshd.close(r));
  const echoedRetries = () => ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(rA)}).term.buffer.active; let n = 0, text = ''; for (let y = 0; y < b.length; y++) { const l = b.getLine(y); text += (l.isWrapped ? '' : '\\n') + l.translateToString(true); } return text.split(${JSON.stringify(sshLine)}).length - 1; })()`);
  const before = await echoedRetries();
  await clickReconnect(rA);
  await until(async () => (await echoedRetries()) > before, 'reconnect typed the argv line');
  ok(true, '「重新连接」在本机 shell 里键入断开前 ssh 进程的 argv：' + sshLine);
  await until(() => dropOf(rA), 'drop offered again after a refused retry', 10000);
  ok(true, '仍连不上（立即 255）时再次给出「重新连接」');
  // Back online: the next click reconnects; the mark returns and the banner goes.
  sshd = net.createServer((c) => { held.add(c); c.on('error', () => {}); });
  await new Promise((r) => sshd.listen(sshPort, '127.0.0.1', r));
  await clickReconnect(rA);
  await until(async () => (await marked(rA)) && !(await dropOf(rA)), 'reconnected');
  ok(true, '恢复后点「重新连接」：「→ host」回来，横幅消失');

  // FT66-03: the split menu offers the same host only for a remote pane.
  const menuLabels = async (id) => {
    await ev(`(() => { const el = document.querySelector('${pane(id)} .xterm-host'); const r = el.getBoundingClientRect(); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: r.left + 60, clientY: r.top + 80 })); })()`);
    await until(() => ev(`!!document.querySelector('.menu')`), 'pane menu');
    const labels = await ev(`[...document.querySelectorAll('.menu button')].map((b) => b.textContent)`);
    return labels;
  };
  ok(!(await menuLabels(rB)).some((l) => l.startsWith('拆分并连到')), '本机窗格的菜单没有「拆分并连到」');
  await ev(`document.querySelector('.menu')?.remove()`);
  ok((await menuLabels(rA)).includes('拆分并连到 127.0.0.1'), 'ssh 窗格的右键菜单有「拆分并连到 127.0.0.1」');
  const beforeSplit = new Set(await leafIds());
  await ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent === '拆分并连到 127.0.0.1').click()`);
  const twin = await until(async () => (await leafIds()).find((id) => !beforeSplit.has(id)), 'split pane');
  await until(() => marked(twin), 'split pane connected', 15000);
  ok((await api('GET', `/api/terminals/${twin}`)).remote?.target === `deploy@127.0.0.1:${sshPort}`, '新窗格起本机 shell 后连到同一目标');
  await shot('split-remote-1280');

  // Two panes drop together: one sidebar row, one click reconnects both.
  for (const c of held) c.destroy();
  held.clear();
  const row = () => ev(`(() => { const r = document.querySelector('.ssh-drops-row'); return r ? r.textContent : null; })()`);
  const summary = await until(row, 'sidebar summary', 12000).catch(async (e) => {
    console.log('drops:', await ev(`JSON.stringify(__loom.term.sshDrops?.())`), 'banners:', !!(await dropOf(rA)), !!(await dropOf(twin)), 'sidebar rows:', await ev(`[...document.querySelectorAll('#sidebar .t-row')].map((r) => r.dataset.id).join(' ')`));
    throw e;
  });
  ok(summary.includes('2 个 ssh 已断开'), '两个窗格同时断开：侧栏汇总「2 个 ssh 已断开」');
  await shot('ssh-drops-sidebar-1280');
  await ev(`[...document.querySelectorAll('.ssh-drops-row button')].find((b) => b.textContent === '全部重连').click()`);
  // BG145-01: every command is listed before anything runs.
  const listed = await until(() => ev(`(() => { const d = document.querySelector('.dialog .ssh-reconnect-list'); return d ? [...d.querySelectorAll('code')].map((c) => c.textContent) : null; })()`), 'reconnect-all confirmation');
  ok(listed.length === 2 && listed.every((l) => l === sshLine), '「全部重连」先列出将执行的每条命令：' + JSON.stringify(listed));
  await ev(`[...document.querySelectorAll('.dialog button')].find((b) => b.textContent === '全部重连').click()`);
  await until(async () => (await marked(rA)) && (await marked(twin)) && !(await row()), 'all reconnected', 15000);
  ok(true, '「全部重连」后两个窗格都回到远端，汇总行消失');

  // BG145-01: an ssh that runs a remote command is marked, but is never typed
  // back: no split-to-host entry, no reconnect banner when it drops.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(rB)})`);
  await until(() => ev(`document.activeElement?.closest?.('.pane')?.dataset?.term === ${JSON.stringify(rB)}`), 'other shell focused');
  await page.send('Input.insertText', { text: `${sshLine} ./migrate.sh` });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  await until(() => marked(rB), 'remote-command ssh marked');
  ok(!(await menuLabels(rB)).some((l) => l.startsWith('拆分并连到')), '带远程命令的 ssh：菜单没有「拆分并连到」');
  await ev(`document.querySelector('.menu')?.remove()`);
  for (const c of held) c.destroy();
  held.clear();
  await until(async () => (await dropOf(rA)) && (await dropOf(twin)), 'interactive sessions offered', 12000);
  await until(async () => !(await marked(rB)), 'remote-command ssh ended', 12000);
  ok(!(await dropOf(rB)) && (await row()).includes('2 个 ssh 已断开'), '带远程命令的 ssh 断开后不给「重新连接」，汇总只算交互式会话');

  ok(errors.length === 0, '页面无 JS 异常：' + errors.join(' | '));
  await fs.promises.writeFile(path.join(SHOTS, 'result.json'), JSON.stringify({ checks, agentTerm: agentTerm.id, shellA, shellB, reopenedShell, sid }, null, 2));
  console.log(`\nterm-qol e2e passed: ${checks.length} checks, screenshots in ${SHOTS}`);
} catch (e) {
  console.error('FAILED:', e.message);
  process.exitCode = 1;
} finally {
  for (const c of held) c.destroy();
  sshd?.close();
  try { await chrome?.close?.(); } catch {}
  const runOwned = recordOwned(env);
  await stopOwned(runOwned, env);
  if (!KEEP) {
    fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  } else {
    console.log('kept scratch:', base);
  }
}
