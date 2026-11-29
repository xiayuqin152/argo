#!/usr/bin/env node
// Integration bug hunt (2026-11-02): real loomd + real Chromium checks for the
// interaction bugs fixed on fix/bughunt-web.
//
//   A. terminal pane/tab menu copy actions report a clipboard failure instead
//      of leaving an unhandled promise rejection (copyText vs raw writeText).
//   B. 通知目标保存失败时对话框不关闭、错误留在表单里、输入不丢；成功后才关闭.
//      The dialog body must not overflow horizontally at 1280 or 900 px.
//   C. 设置 › 自动化与团队 must not overflow horizontally at 900 px
//      (the Agent CLI rows wrap and the command ellipsizes).
//
// Private HOME/XDG, random loopback ports, a private Chromium profile, a fake
// Claude CLI; no model requests. Screenshots at 1280 and 900 go to --shots.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-bughunt-web.mjs \
//     [--shots DIR] [--loomd PATH] [--only a,b] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { freePort, launchChrome, connectPage, connectNewPage } from './cdp.mjs';
import { socketFaultProxy } from './perf/socket-fault.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { trackPageErrors } from './page-errors.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/bughunt_web-evidence');
const ONLY = opt('--only') ? new Set(opt('--only').toLowerCase().split(',')) : null;
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-bughunt-web-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.isAbsolute(d) ? d : path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), NO_PROXY: '127.0.0.1',
});

// A long-lived fake Claude: it only has to exist so loomd discovers a CLI (the
// settings CLI list) and so an Agent pane exists.
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do [ "$1" = "--session-id" ] && sid="$2"; shift; done
echo "FAKE-READY"
while IFS= read -r line; do echo "FAKE-$line"; done
`, { mode: 0o755 });
// A scheduled Agent task must finish on its own so the run ledger gets a task
// id and the "任务详情" dialog can be opened.
fs.writeFileSync(path.join(BIN, 'schedfake'), `#!/bin/sh
[ "$1" = "--version" ] && { echo "schedfake 1.0 (Claude Code)"; exit 0; }
echo "SCHED-FAKE-DONE"
exit 0
`, { mode: 0o755 });
for (const name of ['racea', 'raceb']) {
  fs.writeFileSync(path.join(BIN, name), `#!/bin/sh
[ "$1" = "--version" ] && { echo "${name} 1.0 (Claude Code)"; exit 0; }
echo "RACE-FAKE-DONE"
exit 0
`, { mode: 0o755 });
}
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }, { name: 'SchedFake', engine: 'claude', command: 'schedfake' },
    { name: 'RaceA', engine: 'claude', command: 'racea' }, { name: 'RaceB', engine: 'claude', command: 'raceb' }],
})), { mode: 0o600 });
const repoA = path.join(HOME, 'proj', 'svc');
fs.mkdirSync(repoA, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: repoA, env });
fs.writeFileSync(path.join(repoA, 'README.md'), 'hi\n');
spawnSync('git', ['add', '.'], { cwd: repoA, env });
spawnSync('git', ['-c', 'user.email=a@b', '-c', 'user.name=t', 'commit', '-qm', 'init'], { cwd: repoA, env });

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const checks = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); };
let chrome = null, faultProxy = null;
try {
  const port = await freePort();
  faultProxy = await socketFaultProxy(port);
  const BASE = faultProxy.url;
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const proj = await api('POST', '/api/projects', { name: 'Bughunt', path: repoA });
  const ws = proj.workspace;
  await api('PUT', `/api/workspaces/${ws.id}`, { focus: [repoA] });
  const ws2 = await api('POST', '/api/workspaces', { projectId: proj.project.id, name: 'other' });
  await api('PUT', `/api/workspaces/${ws2.id}`, { focus: [repoA] });
  const CTX = 'root:' + repoA;
  const shell = await api('POST', '/api/terminals', { ws: ws.id, cwd: repoA, context: CTX, cols: 100, rows: 30, title: 'shell' });
  // A native session with no live terminal: the recently-closed reopen path can
  // resume it later (Leader/race/fork checks).
  const nativeProject = path.join(HOME, '.claude', 'projects', repoA.replace(/[^\p{L}\p{N}]/gu, '-'));
  fs.mkdirSync(nativeProject, { recursive: true, mode: 0o700 });
  const writeNative = (sid, text = 'recently closed reopen fixture') => {
    const at = new Date().toISOString();
    fs.writeFileSync(path.join(nativeProject, sid + '.jsonl'), [
      { type: 'user', uuid: crypto.randomUUID(), timestamp: at, cwd: repoA, sessionId: sid, message: { role: 'user', content: text } },
      { type: 'assistant', uuid: crypto.randomUUID(), timestamp: at, cwd: repoA, sessionId: sid, message: { role: 'assistant', content: [{ type: 'text', text: '好' }] } },
    ].map((x) => JSON.stringify(x)).join('\n') + '\n');
  };
  const freeSid = crypto.randomUUID();
  writeNative(freeSid);
  const comboSid = crypto.randomUUID();
  writeNative(comboSid, 'COMBO_NEEDLE session for resume/fork × recently closed');
  const nativeSessionOf = async (term) => {
    const manifestPath = path.join(env.XDG_STATE_HOME, 'loom/sessions', term.agent.run, 'manifest.json');
    for (let i = 0; i < 100 && !fs.existsSync(manifestPath); i++) await sleep(100);
    const sid = JSON.parse(fs.readFileSync(manifestPath, 'utf8')).root_session_id;
    writeNative(sid);
    return sid;
  };
  // A real team Leader, created before the page so its pane is in the layout.
  const leaderTerm = await api('POST', '/api/agents', { ws: ws.id, cwd: repoA, profile: 'FakeClaude', context: CTX, cols: 100, rows: 30, leader: true });
  const leaderSid = await nativeSessionOf(leaderTerm);

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const pageErrors = trackPageErrors(page);
  const errors = pageErrors.errors;
  const watchErrors = (on) => { if (on) pageErrors.clear(); };
  await pageErrors.enable();
  const ev = (js) => page.evaluate(js);
  const resize = (w, h = 800) => page.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
  let shotN = 0;
  const shot = async (name) => {
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    const f = path.join(SHOTS, `${String(++shotN).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(f, Buffer.from(s.data, 'base64'));
    console.log('  📷', f);
    return f;
  };
  const until = async (js, msg, timeout = 15000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(80);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  const untilOn = async (evalFn, js, msg, timeout = 15000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await evalFn(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(80);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  const paneText = (evFn, id) => evFn(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); if (!p?.term) return ''; const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += (b.getLine(i)?.translateToString(true) || '') + String.fromCharCode(10); return s; })()`);
  const terminalIds = async () => (await api('GET', `/api/terminals?ws=${encodeURIComponent(ws.id)}`)).map((t) => t.id).sort();
  const tabCount = (evFn) => evFn(`(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; return c?.tabs?.length || 0; })()`);
  const layoutTerminalIds = (evFn) => evFn(`(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; const out = []; const walk = (n) => { if (!n) return; if (n.k) { if (n.k === 'terminal') out.push(n.id); return; } walk(n.a); walk(n.b); }; for (const t of c?.tabs || []) walk(t.tree); return out.sort(); })()`);
  // A second page in the same Chrome profile (shared localStorage/cookies) is
  // the web half of a Mac-client + web pair for the section 5 concurrency
  // checks. It is created lazily so single-scenario runs do not pay for it.
  let pageB = null, evB = null, untilB = null, resizeB = null, shotB = null;
  const ensurePageB = async () => {
    if (pageB) return pageB;
    pageB = await connectNewPage(chrome.port);
    evB = (js) => pageB.evaluate(js);
    untilB = (js, msg, timeout) => untilOn(evB, js, msg, timeout);
    resizeB = (w, h = 800) => pageB.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
    shotB = async (name) => {
      const st = await pageB.send('Page.captureScreenshot', { format: 'png' });
      const f = path.join(SHOTS, `${String(++shotN).padStart(2, '0')}-${name}.png`);
      fs.writeFileSync(f, Buffer.from(st.data, 'base64'));
      console.log('  📷', f);
      return f;
    };
    await pageB.send('Runtime.enable');
    await pageB.send('Page.enable');
    await pageB.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__argoFaultClient = 'b';` + SOCKET_REGISTRY });
    await resizeB(900, 760);
    await pageB.send('Page.navigate', { url: `${BASE}/?t=${token}` });
    await untilB(`document.documentElement.dataset.ready === '1'`, '第二页面就绪', 30000);
    if (await evB(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await evB(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await untilB(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '第二页面工作区', 20000);
    await page.send('Page.bringToFront'); // A is the focused client until a test says otherwise
    await sleep(400);
    return pageB;
  };
  const key = async (k) => {
    const vk = k === 'Escape' ? 27 : k.toUpperCase().charCodeAt(0);
    await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code: k === 'Escape' ? 'Escape' : 'Key' + k.toUpperCase(), windowsVirtualKeyCode: vk });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code: k === 'Escape' ? 'Escape' : 'Key' + k.toUpperCase(), windowsVirtualKeyCode: vk });
    await sleep(120);
  };
  const keyMod = async (k, { ctrl = false, shift = false, alt = false } = {}) => {
    const mods = (alt ? 1 : 0) | (ctrl ? 2 : 0) | (shift ? 8 : 0);
    const code = 'Key' + k.toUpperCase();
    const vk = k.toUpperCase().charCodeAt(0);
    await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: mods });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: mods });
    await sleep(150);
  };
  const contextMenuAt = (sel) => ev(`(() => { const el = document.querySelector(${JSON.stringify(sel)}); if (!el) return false; const r = el.getBoundingClientRect(); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: r.left + 40, clientY: r.top + 40 })); return true; })()`);
  const menuItem = (text) => ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes(${JSON.stringify(text)}))?.click()`);
  const want = (id) => !ONLY || ONLY.has(id);

  // Test-only socket registry: let a scenario simulate a transport drop (all
  // page sockets close at once) without touching product code. `Page.addScript`
  // re-runs on every navigation, including reloads.
  const SOCKET_REGISTRY = `(() => { const Orig = window.WebSocket; window.__testWS = new Set(); window.__testWSCount = 0;
    const fetch = window.fetch.bind(window);
    window.fetch = (input, init) => {
      if (window.__argoFaultClient !== 'b') return fetch(input, init);
      const request = new Request(input, init), url = new URL(request.url);
      if (url.origin !== location.origin) return fetch(request);
      url.searchParams.set('__argo_e2e_fault', 'b');
      return fetch(new Request(url, request));
    };
    window.WebSocket = class extends Orig { constructor(...a) { if (window.__argoFaultClient === 'b') { const url = new URL(a[0], location.href); url.searchParams.set('__argo_e2e_fault','b'); a[0] = url.href; } super(...a); window.__testWSCount += 1; window.__testWS.add(this); this.addEventListener('close', () => window.__testWS.delete(this)); } };
  })()`;
  const socketCount = (evFn) => evFn(`window.__testWSCount || 0`);
  const stoppedButton = `[...document.querySelectorAll('#statusbar .sb-item.stopped')].find((el) => el.textContent.includes('自动重连已停止')) || null`;
  const allSocketsStopped = `__loom.events().state === 'exhausted' && __loom.term.allPanes().filter(p=>p.kind==='terminal').every(p=>!p.sock || p.sock.closed || ['exhausted','gone','unavailable'].includes(p.sock.state))`;
  const wakePassive = (evFn) => evFn(`window.dispatchEvent(new Event('online')); window.dispatchEvent(new Event('focus'))`);
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: SOCKET_REGISTRY });

  await resize(1280, 900);
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '工作区');
  await until(`!!document.querySelector('.pane[data-term="${shell.id}"] .xterm')`, '终端窗格');
  await sleep(500);

  // ---------- A. clipboard failure in the unified terminal menu ----------
  if (want('a')) {
    console.log('A. 终端/标签菜单复制失败不产生未捕获异常');
    watchErrors(true);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await sleep(250);
    await ev(`Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: () => Promise.reject(new Error('clipboard denied')) } })`);
    ok(await contextMenuAt(`.pane[data-term="${shell.id}"] .xterm-host`), '窗格右键菜单打开');
    await shot('pane-menu-1280');
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    await menuItem('复制当前目录');
    await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('复制失败'))`, '窗格菜单复制失败提示', 5000);
    await shot('pane-menu-copy-failure-1280');
    await sleep(400);
    ok(errors.length === 0, '窗格菜单复制失败：没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
    await key('Escape');

    ok(await contextMenuAt('.tab[aria-selected="true"]'), '标签右键菜单打开');
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    await menuItem('复制当前目录');
    await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('复制失败'))`, '标签菜单复制失败提示', 5000);
    await sleep(400);
    ok(errors.length === 0, '标签菜单复制失败：没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
    await key('Escape');
    await resize(900, 760); await sleep(200);
    await contextMenuAt(`.pane[data-term="${shell.id}"] .xterm-host`);
    await shot('pane-menu-900');
    await key('Escape');
    await resize(1280, 900); await sleep(200);
  }

  // ---------- B. notification target dialog ----------
  if (want('b')) {
    console.log('B. 通知目标保存失败：对话框保留、错误内联、无横向溢出');
    watchErrors(true);
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页');
    await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
    await sleep(500);
    await ev(`[...document.querySelectorAll('.nw-head button')].find((b) => b.textContent.includes('新建通知目标'))?.click()`);
    await until(`!!document.querySelector('.nw-dialog')`, '新建通知目标对话框');
    const metrics = () => ev(`(() => { const d = document.querySelector('.dialog'); const b = d?.querySelector('.body'); const n = document.querySelector('.nw-dialog'); return { dialog: d?.clientWidth || 0, body: b?.clientWidth || 0, bodyScroll: b?.scrollWidth || 0, nw: n?.clientWidth || 0, nwScroll: n?.scrollWidth || 0 }; })()`);
    const m1280 = await metrics();
    await shot('notify-dialog-1280');
    ok(m1280.bodyScroll <= m1280.body + 1, `1280：通知对话框没有横向溢出（${m1280.bodyScroll}/${m1280.body}）`);
    // Generic webhooks have no signing secret: no orphan label. Every
    // 「内容」 checkbox sits in the value column, none in the label column.
    const layout = await ev(`(() => {
      const d = document.querySelector('.nw-dialog');
      const labels = [...d.querySelectorAll('.nw-field > label')].filter((l) => l.offsetParent).map((l) => l.textContent);
      const col = d.querySelector('input[aria-label="名称"]').getBoundingClientRect().left;
      const checks = [...d.querySelectorAll('.nw-check')].filter((c) => c.offsetParent).map((c) => ({ t: c.textContent, left: c.getBoundingClientRect().left }));
      return { labels, misplaced: checks.filter((c) => c.left < col - 1).map((c) => c.t) };
    })()`);
    ok(!layout.labels.includes('签名密钥'), '通用 Webhook 不显示「签名密钥」空标签：' + layout.labels.join('/'));
    ok(layout.misplaced.length === 0, '「内容」复选框都在右侧一列：' + layout.misplaced.join('/'));
    await resize(900, 760); await sleep(300);
    const m900 = await metrics();
    await shot('notify-dialog-900');
    ok(m900.bodyScroll <= m900.body + 1, `900：通知对话框没有横向溢出（${m900.bodyScroll}/${m900.body}）`);
    await resize(1280, 900); await sleep(200);

    await ev(`document.querySelector('.nw-dialog input[aria-label="名称"]').value = '测试目标'`);
    await ev(`document.querySelector('.nw-dialog input[aria-label="Webhook 地址"]').value = 'ftp://example.com/hook'`);
    await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '保存').click()`);
    await until(`((document.querySelector('.nw-dialog .error-text') || document.querySelector('.settings-panel:not([hidden]) .error-text'))?.textContent || '').includes('https')`, '保存失败提示（对话框或设置分组）', 8000);
    const failed = await ev(`(() => ({ open: !!document.querySelector('.nw-dialog'), error: document.querySelector('.nw-dialog .error-text')?.textContent || '', url: document.querySelector('.nw-dialog input[aria-label="Webhook 地址"]')?.value || '', groupError: document.querySelector('.settings-panel:not([hidden]) .error-text')?.textContent || '' }))()`);
    await shot('notify-dialog-error-1280');
    await resize(900, 760); await sleep(250);
    await shot('notify-dialog-error-900');
    await resize(1280, 900); await sleep(200);
    ok(failed.open, '保存失败后对话框仍然打开（错误位置：' + (failed.groupError || '对话框内') + '）');
    ok(failed.url === 'ftp://example.com/hook', '保存失败后 Webhook 地址输入仍保留：' + failed.url);
    ok(/URL 只接受 https/.test(failed.error), '错误显示在对话框里：' + failed.error);

    await ev(`document.querySelector('.nw-dialog input[aria-label="Webhook 地址"]').value = 'http://127.0.0.1:1/hook'`);
    await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '保存').click()`);
    await until(`!document.querySelector('.nw-dialog')`, '保存成功后关闭', 8000);
    await until(`[...document.querySelectorAll('.nw-row')].some((r) => r.textContent.includes('测试目标'))`, '保存成功后列表刷新', 8000);
    ok(true, '合法地址保存成功后对话框关闭且列表出现目标');
    ok(errors.length === 0, '通知目标流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
    await ev(`document.querySelector('.settings-back')?.click()`);
    await sleep(300);
  }

  // ---------- C. settings › Agent (team roles, Agent CLI) at 900 ----------
  if (want('c')) {
    console.log('C. 设置 › Agent（团队角色、Agent CLI）在 900 px 不横向溢出');
    watchErrors(true);
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页（布局）');
    await ev(`document.querySelector('.settings-tab[data-cat="agent"]').click()`);
    await sleep(500);
    await until(`!!document.querySelector('.settings-panel:not([hidden]) .cli-row')`, 'Agent CLI 设置行', 15000);
    const layoutAt = (w) => ev(`(() => {
      const wrap = document.querySelector('.settings-content-wrap');
      const panel = document.querySelector('.settings-panel:not([hidden])');
      const ext = panel.querySelector('.settings-ext-sections');
      const row = panel.querySelector('.cli-row');
      return {
        w: ${w},
        wrap: wrap.clientWidth, wrapScroll: wrap.scrollWidth,
        ext: ext ? ext.clientWidth : 0, extScroll: ext ? ext.scrollWidth : 0,
        row: row ? row.clientWidth : 0, rowScroll: row ? row.scrollWidth : 0,
        rowRight: row ? Math.round(row.getBoundingClientRect().right) : 0,
        contentRight: Math.round(panel.getBoundingClientRect().right),
      };
    })()`);
    const wide = await layoutAt(1280);
    await shot('settings-more-1280');
    ok(wide.wrapScroll <= wide.wrap + 1 && wide.extScroll <= wide.ext + 1 && wide.rowScroll <= wide.row + 1,
      `1280：设置布局没有横向溢出（内容 ${wide.wrapScroll}/${wide.wrap}，分组 ${wide.extScroll}/${wide.ext}，CLI 行 ${wide.rowScroll}/${wide.row}）`);
    await resize(900, 760); await sleep(250);
    const layout = await layoutAt(900);
    await shot('settings-more-900');
    await ev(`document.querySelector('.settings-panel:not([hidden]) .cli-row')?.scrollIntoView({ block: 'center' })`);
    await sleep(200);
    await shot('settings-more-cli-900');
    ok(layout.wrapScroll <= layout.wrap + 1, `900：设置内容不横向溢出（${layout.wrapScroll}/${layout.wrap}）`);
    ok(layout.extScroll <= layout.ext + 1, `900：Agent 类别的扩展分组不横向溢出（${layout.extScroll}/${layout.ext}）`);
    ok(layout.rowScroll <= layout.row + 1, `900：Agent CLI 行不横向溢出（${layout.rowScroll}/${layout.row}）`);
    ok(layout.rowRight <= layout.contentRight + 1, `900：Agent CLI 行在设置栏内（${layout.rowRight}/${layout.contentRight}）`);
    ok(errors.length === 0, '设置布局检查没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
    await ev(`document.querySelector('.settings-back')?.click()`);
  }

  // ---------- D. every registered command's enabled() is safe ----------
  if (want('d')) {
    console.log('D. 命令注册表的 enabled() 不抛异常');
    watchErrors(true);
    const bad = await ev(`(async () => {
      const m = await import('/js/commands.js');
      const out = [];
      for (const c of m.all()) {
        if (!c.enabled) continue;
        try { c.enabled(); } catch (e) { out.push(c.id + ': ' + (e.message || e)); }
      }
      return out;
    })()`);
    ok(bad.length === 0, '所有命令的 enabled() 都安全' + (bad.length ? '：' + bad.join(' | ') : ''));
  }


  // ---------- G. recently closed Leader resumes as Leader ----------
  if (want('g')) {
    console.log('G. 最近关闭的 Leader 按 Leader 恢复');
    watchErrors(true);
    const closePaneUI = async (id) => {
      await ev(`(() => { const p = document.querySelector('.pane[data-term="${id}"] .xterm-host'); const r = p.getBoundingClientRect(); p.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, shiftKey: true, clientX: r.left + 40, clientY: r.top + 40 })); })()`);
      await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((b) => b.textContent.includes('关闭终端')).click()`);
      await sleep(200);
      if (await ev(`!!document.querySelector('.dialog')`)) await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent.includes('结束并关闭'))?.click()`);
      await until(`!document.querySelector('.pane[data-term="${id}"]')`, '关闭窗格 ' + id);
    };
    await ev(`__loom.term.focusTerminal(${JSON.stringify(leaderTerm.id)})`);
    await until(`!!document.querySelector('.pane[data-term="${leaderTerm.id}"]')`, 'Leader 窗格');
    await closePaneUI(leaderTerm.id);
    const rec = await ev(`JSON.parse(localStorage.getItem('loom.closed.self.' + __loom.app.wsId) || '[]')[0] || null`);
    ok(rec && rec.kind === 'agent' && rec.session === leaderSid && rec.leader === true, '关闭记录带 leader:true 与原生会话：' + JSON.stringify(rec && { session: rec.session, leader: rec.leader }));
    const before = new Set((await api('GET', `/api/terminals?ws=${encodeURIComponent(ws.id)}`)).map((t) => t.id));
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await keyMod('T', { ctrl: true, shift: true }); // non-Mac reopen shortcut
    const reopened = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json(); return j.find((t) => !${JSON.stringify([...before])}.includes(t.id)) || null; })()`, 'Leader 恢复终端', 15000);
    ok(reopened.agent?.leader === true, '恢复后的 terminal.agent.leader === true');
    await shot('leader-reopened-1280');
    await resize(900, 760); await sleep(250); await shot('leader-reopened-900'); await resize(1280, 900); await sleep(200);
    ok(errors.length === 0, 'Leader 恢复流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- H. a race/fork member reopens as a standalone Agent, with a notice ----------
  if (want('h')) {
    console.log('H. race/fork 成员恢复为独立 Agent 并提示');
    watchErrors(true);
    const record = {
      kind: 'agent', context: CTX, cwd: repoA, title: 'race member', engine: 'claude', profile: 'FakeClaude',
      session: freeSid, run: '', leader: false, fork: 'parent-run', race: 'race-demo', tabId: null, placement: null,
      closedAt: new Date().toISOString(),
    };
    await ev(`localStorage.setItem('loom.closed.self.' + __loom.app.wsId, JSON.stringify([${JSON.stringify(record)}]))`);
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    const before = new Set((await api('GET', `/api/terminals?ws=${encodeURIComponent(ws.id)}`)).map((t) => t.id));
    await ev(`window.loom.command('reopenClosedTerminal')`);
    await until(`(async () => (await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json()).some((t) => !${JSON.stringify([...before])}.includes(t.id)))()`, '独立 Agent 恢复终端', 15000);
    await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已作为独立 Agent 恢复，不再属于同题比较/分叉'))`, '独立恢复提示', 5000);
    ok(true, 'race/fork 记录恢复后提示「已作为独立 Agent 恢复，不再属于同题比较/分叉」');
    ok(await ev(`JSON.parse(localStorage.getItem('loom.closed.self.' + __loom.app.wsId) || '[]').length === 0`), '恢复后记录被消费');
    await shot('reopen-race-fork-toast-1280');
    await resize(900, 760); await sleep(250); await shot('reopen-race-fork-toast-900'); await resize(1280, 900); await sleep(200);
    ok(errors.length === 0, '独立恢复流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- F. scheduled run detail dialog width (real run record) ----------
  if (want('f')) {
    console.log('F. 定时任务运行详情在 1280/900 不横向溢出');
    watchErrors(true);
    const item = await api('POST', '/api/scheduled/tasks', {
      name: 'Bughunt 定时运行', cron: '0 9 * * *', projectId: proj.project.id, workspaceId: ws.id, dir: repoA,
      mode: 'agent', cli: 'SchedFake', autonomy: 'readonly', prompt: '只运行一次',
    });
    await api('POST', `/api/scheduled/tasks/${item.id}/run`);
    let run = null;
    for (let i = 0; i < 150; i++) {
      const r = await api('GET', `/api/scheduled/tasks/${item.id}/runs?limit=10`);
      run = (r.runs || []).find((x) => x.taskId);
      if (run && run.status !== 'running') break;
      await sleep(200);
    }
    ok(run && run.taskId, '定时任务产生了带 taskId 的运行记录（' + (run ? run.status : 'none') + '）');
    await ev(`window.loom.command('scheduledTasks')`);
    await until(`(() => { const row = [...document.querySelectorAll('.sched-item')].find((r) => r.textContent.includes('Bughunt 定时运行')); const button = row && [...row.querySelectorAll('button')].find((b) => b.textContent.trim() === '记录'); if (!button || button.disabled) return false; button.click(); return true; })()`, '本场景定时任务记录按钮已呈现且可操作');
    await until(`!!document.querySelector('.sched-run')`, '运行记录');
    await ev(`document.querySelector('.sched-run').click()`);
    await until(`!!document.querySelector('.sched-task')`, '任务详情对话框');
    const metrics = () => ev(`(() => { const b = document.querySelector('.dialog .body'); const t = document.querySelector('.sched-task'); return { body: b?.clientWidth || 0, bodyScroll: b?.scrollWidth || 0, task: t?.clientWidth || 0, taskScroll: t?.scrollWidth || 0 }; })()`);
    const m1280 = await metrics();
    await shot('sched-task-1280');
    ok(m1280.bodyScroll <= m1280.body + 1, `1280：定时任务详情不横向溢出（${m1280.bodyScroll}/${m1280.body}）`);
    await resize(900, 760); await sleep(250);
    const m900 = await metrics();
    await shot('sched-task-900');
    ok(m900.bodyScroll <= m900.body + 1, `900：定时任务详情不横向溢出（${m900.bodyScroll}/${m900.body}）`);
    await resize(1280, 900); await sleep(200);
    await key('Escape'); await sleep(200);
    await ev(`document.querySelector('.settings-back')?.click()`); await sleep(300);
    ok(errors.length === 0, '定时任务详情流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- I. notification list ignores a stale reload ----------
  if (want('i')) {
    console.log('I. 通知目标列表丢弃过期的 reload 响应');
    watchErrors(true);
    await api('PUT', '/api/notify/targets', { publicUrl: '', targets: [{
      name: '现有目标', kind: 'json', url: 'http://127.0.0.1:1/now', events: ['agent.error'],
      includeBody: false, onlyWhenAway: false, enabled: true,
    }] });
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页（通知时序）');
    await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
    await until(`!!document.querySelector('.nw-head')`, '通知设置');
    await sleep(500);
    const staleRow = { id: 'stale', name: '旧目标', kind: 'json', url: 'http://127.0.0.1:1/old', events: ['agent.error'], includeBody: false, onlyWhenAway: false, enabled: true, hasSecret: false };
    await ev(`(() => {
      const orig = window.fetch;
      window.__notifyStale = 0;
      window.fetch = (input, init) => {
        const url = String(input && input.url ? input.url : input);
        if (url.includes('/api/notify/targets') && !window.__notifyStale) {
          window.__notifyStale = 1;
          return new Promise((resolve) => setTimeout(() => resolve(new Response(JSON.stringify({ publicUrl: '', targets: [${JSON.stringify(staleRow)}] }), { status: 200, headers: { 'content-type': 'application/json' } })), 1200));
        }
        return orig(input, init);
      };
    })()`);
    await ev(`document.visibilityState === 'visible' && document.dispatchEvent(new Event('visibilitychange'))`);
    await sleep(80);
    await ev(`document.visibilityState === 'visible' && document.dispatchEvent(new Event('visibilitychange'))`);
    await sleep(1800);
    await shot('notify-stale-reload-result-1280');
    const names = await ev(`[...document.querySelectorAll('.nw-row .nw-name')].map((e) => e.textContent)`);
    ok(!names.includes('旧目标'), '迟到的旧响应没有覆盖列表：' + JSON.stringify(names));
    ok(names.includes('现有目标'), '现有目标仍在列表里：' + JSON.stringify(names));
    await resize(900, 760); await sleep(250); await shot('notify-stale-reload-result-900'); await resize(1280, 900); await sleep(200);
    await ev(`document.querySelector('.settings-back')?.click()`); await sleep(300);
    ok(errors.length === 0, '通知 reload 时序流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- J. real keyboard shortcuts vs xterm focus ----------
  if (want('j')) {
    console.log('J. 快捷键与终端焦点不冲突');
    watchErrors(true);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await sleep(250);
    // Plain Ctrl+K belongs to the shell on non-Mac: it must not open the
    // context palette. Ctrl+Alt+K is the displayed alias and must open it.
    // (A synthetic raw keydown cannot prove the byte reached the PTY, so the
    // assertion is about who owns the chord, not about terminal input.)
    await keyMod('k', { ctrl: true });
    await sleep(200);
    ok(!(await ev(`!!document.querySelector('.palette')`)), '终端内 Ctrl+K 不打开命令面板（留给 shell）');
    await keyMod('k', { ctrl: true, alt: true });
    await until(`!!document.querySelector('.palette')`, 'Ctrl+Alt+K 打开切换上下文', 4000);
    await key('Escape');
    // Non-Mac search is Ctrl+Shift+F; plain Ctrl+F stays with the terminal.
    await keyMod('f', { ctrl: true });
    await sleep(200);
    ok(!(await ev(`!!document.querySelector('.term-search')`)), '终端内 Ctrl+F 不打开终端搜索');
    await keyMod('f', { ctrl: true, shift: true });
    await until(`!!document.querySelector('.term-search')`, 'Ctrl+Shift+F 打开终端搜索', 4000);
    await key('Escape');
    // Broadcast toggle is Ctrl+Alt+I on non-Mac. The chord is handled by the
    // focused terminal's key handler, so wait for the split pane and for focus
    // to be inside a terminal instead of a fixed delay; after it turns on,
    // wait for the state bar and focus before sending the closing chord.
    await ev(`window.loom.command('splitTerminal')`);
    // The chord is handled by xterm's key handler and the command is only
    // enabled with two plain shells in the active tab. Wait for exactly that
    // state: focus inside an xterm, and the product's own enabled() predicate
    // (the split creates its terminal asynchronously), not a global pane count
    // or a fixed delay.
    await until(`(async () => {
      const a = document.activeElement;
      if (!a || !a.closest('.xterm')) return false;
      const c = await import('/js/commands.js');
      const cmd = c.get('broadcastInput');
      return !!cmd && (!cmd.enabled || cmd.enabled());
    })()`, '同一标签内两个普通终端、广播命令可用、焦点在 xterm', 15000);
    await keyMod('i', { ctrl: true, alt: true });
    await until(`!!document.querySelector('.sb-item.bcast')`, 'Ctrl+Alt+I 开启广播（状态栏出现广播条目）', 15000);
    ok(true, 'Ctrl+Alt+I 开启广播，且没有落成终端输入');
    await until(`!!document.querySelector('.sb-item.bcast') && !!document.activeElement?.closest?.('[data-pane]')`, '广播开启且焦点仍在终端', 15000);
    await keyMod('i', { ctrl: true, alt: true });
    await until(`!document.querySelector('.sb-item.bcast')`, 'Ctrl+Alt+I 关闭广播（状态栏广播条目消失）', 15000);
    await shot('shortcuts-1280');
    ok(errors.length === 0, '快捷键流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- K. two clients, one PTY: only the visible/focused view owns the size ----------
  if (want('k')) {
    console.log('K. 同终端两种尺寸：可见方拥有 PTY 尺寸，隐藏方不抢');
    watchErrors(true);
    await ensurePageB();
    await resize(1400, 900);
    await page.send('Page.bringToFront');
    await sleep(300);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await until(`!!document.querySelector('.pane[data-term="${shell.id}"] .xterm')`, 'A 终端');
    await until(`document.hasFocus() && document.visibilityState === 'visible'`, 'A 页面可见且聚焦', 5000);
    const colsA = await ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.cols`);
    const serverCols = async () => (await api('GET', `/api/terminals/${shell.id}`)).cols;
    const waitCols = async (want, msg) => {
      for (let i = 0; i < 100; i++) { if (await serverCols() === want) return true; await sleep(100); }
      throw new Error(`等待超时：${msg}（server=${await serverCols()} want=${want}）`);
    };
    await waitCols(colsA, 'A 拥有尺寸');
    await shot('two-clients-size-a-1400');

    await resizeB(900, 760);
    await pageB.send('Page.bringToFront');
    await sleep(300);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await untilB(`!!document.querySelector('.pane[data-term="${shell.id}"] .xterm')`, 'B 终端');
    await untilB(`document.hasFocus() && document.visibilityState === 'visible'`, 'B 页面可见且聚焦', 5000);
    const colsB = await untilB(`(() => { const c = __loom.term.paneOf(${JSON.stringify(shell.id)}).term.cols; return c !== ${colsA} ? c : 0; })()`, 'B 按自己的宽度布局', 8000);
    await waitCols(colsB, 'B 拥有尺寸');
    const stable = [];
    for (let i = 0; i < 6; i++) { stable.push(await serverCols()); await sleep(200); }
    ok(stable.every((c) => c === colsB), `B 可见时 PTY 尺寸稳定为 ${colsB}，隐藏的 A 没有抢回（${stable.join('/')}）`);
    await shotB('two-clients-size-b-900');

    await page.send('Page.bringToFront');
    await sleep(300);
    await until(`document.hasFocus() && document.visibilityState === 'visible'`, 'A 重新聚焦', 5000);
    // headless-shell's Page.bringToFront changes visibility/focus state but does
    // not dispatch the DOM events a real tab activation emits. Dispatch them
    // here: this is exactly the code path a user's tab switch runs.
    await ev(`document.dispatchEvent(new Event('visibilitychange')); window.dispatchEvent(new Event('focus'))`);
    await waitCols(colsA, 'A 重新拥有尺寸');
    const stableA = [];
    for (let i = 0; i < 6; i++) { stableA.push(await serverCols()); await sleep(200); }
    ok(stableA.every((c) => c === colsA), `A 回来时 PTY 尺寸恢复为 ${colsA} 并稳定（${stableA.join('/')}）`);
    await shot('two-clients-size-a-back-1280');
    ok(errors.length === 0, '双客户端尺寸流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- L. two clients edit the layout concurrently, then both reload ----------
  if (want('l')) {
    console.log('L. 两边同时改布局后刷新：只有最后写入者保留自己的改动，终端不丢');
    watchErrors(true);
    await ensurePageB();
    const beforeSplit = await terminalIds();
    await resize(1400, 900);
    await page.send('Page.bringToFront');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await ev(`window.loom.command('splitTerminal')`); // A adds a pane to the shell tab
    // Wait for the new terminal id, not just a pane count: the shell tab may
    // already contain panes from earlier scenarios and the async create would
    // otherwise be sampled before it exists.
    let afterSplit = beforeSplit;
    for (let i = 0; i < 100 && afterSplit.length === beforeSplit.length; i++) { await sleep(100); afterSplit = await terminalIds(); }
    const addedByA = afterSplit.find((id) => !beforeSplit.includes(id));
    ok(!!addedByA, 'A 的拆分创建了终端 ' + addedByA);

    await resizeB(900, 760);
    await pageB.send('Page.bringToFront');
    await sleep(300);
    // B still has its pre-split in-memory layout. It creates and then closes a
    // terminal, so its next layout save is the last write and does not contain
    // A's split terminal.
    const beforeBNew = new Set(await terminalIds());
    await evB(`window.loom.command('newTerminal')`);
    const bNew = await untilB(`(async () => { const j = await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}')).json(); return j.map((t) => t.id).find((id) => !${JSON.stringify([...beforeBNew])}.includes(id)) || null; })()`, 'B 新终端', 10000);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(bNew)})`);
    await untilB(`!!document.querySelector('.pane[data-term="${bNew}"]')`, 'B 新终端窗格');
    await evB(`window.loom.command('closeTab')`);
    await sleep(250);
    if (await evB(`!!document.querySelector('.dialog')`)) await evB(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent.includes('结束并关闭'))?.click()`);
    await untilB(`!document.querySelector('.pane[data-term="${bNew}"]')`, 'B 关闭自己的新终端', 8000);
    const shared = await evB(`JSON.parse(localStorage.getItem('loom.ws.self.' + __loom.app.wsId) || '{}')`);
    const savedTree = JSON.stringify(shared);
    ok(!savedTree.includes(addedByA), 'B 的最后一次布局保存不包含 A 的拆分终端（最后写入者胜出）');
    ok(!savedTree.includes(bNew), 'B 已关闭的终端不在它最后写入的布局里');
    await shotB('two-clients-layout-b-900');

    // Both pages reload from the same localStorage. Every live server terminal
    // must still be reachable in each page's layout after reconcile; no page may
    // keep a dead terminal id.
    await page.send('Page.reload'); await pageB.send('Page.reload');
    await until(`document.documentElement.dataset.ready === '1'`, 'A 刷新就绪', 30000);
    await untilB(`document.documentElement.dataset.ready === '1'`, 'B 刷新就绪', 30000);
    await sleep(1200);
    const live = await terminalIds();
    const aIds = await layoutTerminalIds(ev);
    const bIds = await layoutTerminalIds(evB);
    ok(aIds.join() === bIds.join(), `刷新后两页布局一致（${aIds.length} 个终端）`);
    ok(live.every((id) => aIds.includes(id)), 'A 刷新后每个存活终端都在布局里：' + JSON.stringify(live.filter((id) => !aIds.includes(id))));
    ok(live.every((id) => bIds.includes(id)), 'B 刷新后每个存活终端都在布局里：' + JSON.stringify(live.filter((id) => !bIds.includes(id))));
    ok(!aIds.includes(bNew) && !bIds.includes(bNew), '已关闭的 B 终端没有在刷新后复活');
    // The terminal A split is not lost as a terminal: reconcile gives it its
    // own tab because B's last layout did not reference it.
    ok(aIds.includes(addedByA) && bIds.includes(addedByA), 'A 拆分出的终端刷新后仍可用（以独立标签补回）');
    await shot('two-clients-layout-a-1280');
    ok(errors.length === 0, '双客户端布局流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- M. broadcast on one client, typing on the other ----------
  if (want('m')) {
    console.log('M. 一边广播、一边在另一页面打字：广播状态是页面本地的');
    watchErrors(true);
    await ensurePageB();
    await resize(1400, 900);
    await page.send('Page.bringToFront');
    await sleep(250);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    const leaves = await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane('terminal:${shell.id}'))`);
    if (leaves.length < 2) { await ev(`window.loom.command('splitTerminal')`); await sleep(800); }
    const shells = await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane('terminal:${shell.id}')).map((k) => k.split(':').slice(1).join(':'))`);
    ok(shells.length >= 2, '广播标签内有至少两个普通 shell：' + shells.join(','));
    await ev(`window.loom.command('broadcastInput')`);
    await until(`!!document.querySelector('.sb-item.bcast')`, 'A 开启广播');
    // Search bar input is not terminal input and must not be broadcast.
    await ev(`window.loom.command('terminalSearch')`);
    await until(`!!document.querySelector('.term-search input')`, '终端搜索框');
    await page.send('Input.insertText', { text: 'SEARCH_ONLY_MARK' });
    await sleep(300);
    await key('Escape');
    await sleep(300);
    const searchLeaks = [];
    for (const id of shells) if ((await paneText(ev, id)).includes('SEARCH_ONLY_MARK')) searchLeaks.push(id);
    ok(searchLeaks.length === 0, '在搜索框输入不会进入终端/广播：' + searchLeaks.join(','));
    // Opening the terminal menu must not turn the broadcast off.
    await contextMenuAt(`.pane[data-term="${shell.id}"] .xterm-host`);
    ok(await ev(`!!document.querySelector('.menu') && !!document.querySelector('.sb-item.bcast')`), '终端右键菜单打开时广播仍开启');
    await key('Escape');

    await resizeB(900, 760);
    // B loaded before A's split in this run; reload it from the shared layout
    // so it can focus the second shell by terminal id.
    await pageB.send('Page.reload');
    await untilB(`document.documentElement.dataset.ready === '1'`, 'B 刷新就绪', 30000);
    await untilB(`!!document.querySelector('.pane[data-term="${shells.find((id) => id !== shell.id)}"]')`, 'B 看到第二个 shell', 15000);
    await pageB.send('Page.bringToFront');
    await sleep(300);
    const other = shells.find((id) => id !== shell.id);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(other)})`);
    await untilB(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(other)}`, 'B 聚焦另一个 shell', 8000);
    ok(!(await evB(`!!document.querySelector('.sb-item.bcast') || !!document.querySelector('.tab .bcast-badge')`)), 'B 页面不显示 A 的广播徽标（状态是页面本地的）');
    await pageB.send('Input.insertText', { text: 'echo BCLIENT_MARK' });
    await pageB.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
    await pageB.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 });
    // paneText uses A's copy of the shared PTY; poll it directly.
    let bSeen = false;
    for (let i = 0; i < 100 && !bSeen; i++) { bSeen = (await paneText(ev, other)).includes('BCLIENT_MARK'); if (!bSeen) await sleep(100); }
    ok(bSeen, 'B 页面键入的标记出现在目标 shell');
    ok(!(await paneText(ev, shell.id)).includes('BCLIENT_MARK'), 'B 的键入没有因为 A 的广播而复制到另一个 shell');
    ok(await ev(`!!document.querySelector('.sb-item.bcast')`), 'A 的广播状态没有被 B 的输入改变');
    await shot('two-clients-broadcast-a-1280');
    await shotB('two-clients-broadcast-b-900');
    await ev(`window.loom.command('stopBroadcast')`);
    ok(errors.length === 0, '广播 × 另一页面键入没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- N. one client opens a browser/review pane; the other stays put ----------
  if (want('n')) {
    console.log('N. 一边打开浏览器/审阅窗格，另一边的状态不被实时改写');
    watchErrors(true);
    await ensurePageB();
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(300);
    const bTabs = await tabCount(evB);
    ok(!(await evB(`!!document.querySelector('.bw-pane')`)), 'B 初始没有浏览器窗格');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await ev(`window.loom.command('newBrowser')`);
    await until(`!!document.querySelector('.bw-pane')`, 'A 打开浏览器窗格');
    ok((await evB(`!!document.querySelector('.bw-pane')`)) === false, 'A 打开浏览器窗格后 B 的页面没有实时出现该窗格');
    ok((await tabCount(evB)) === bTabs, 'A 的浏览器窗格没有实时改写 B 的标签数');
    ok(await ev(`document.querySelector('.bw-pane').innerText.includes('本机 Argo 客户端') || document.querySelector('.bw-pane').innerText.includes('新标签页')`), 'A 的浏览器窗格是 plain Web 的明确提示');
    // Review is a local VS Code bridge action; it must not create a dialog or
    // tab on B either. (Real VS Code is not installed in this fixture, so only
    // the page-side command path is checked.)
    const review = await ev(`(() => { try { return { ran: !!window.loom.command('reviewChanges'), dialog: !!document.querySelector('.dialog') }; } catch (e) { return { error: String(e) }; } })()`);
    ok(!review.error && !review.dialog, '审阅命令在 A 页面执行且不弹错误对话框：' + JSON.stringify(review));
    ok((await tabCount(evB)) === bTabs && !(await evB(`!!document.querySelector('.dialog')`)), 'A 的审阅操作没有改变 B 的标签/弹层状态');
    await shot('two-clients-browser-review-a-1280');
    await shotB('two-clients-browser-review-b-900');
    // A refresh on B picks up A's saved layout; there is no live cross-client
    // layout channel (two tabs share only localStorage).
    await pageB.send('Page.reload');
    await untilB(`document.documentElement.dataset.ready === '1'`, 'B 刷新就绪', 30000);
    await sleep(600);
    await shotB('two-clients-layout-b-after-reload-900');
    await untilB(`!!document.querySelector('.bw-pane')`, 'B 刷新后读到浏览器窗格', 10000);
    ok(true, 'B 刷新后从共享布局读到 A 的浏览器窗格（跨客户端布局不是实时同步）');
    ok(errors.length === 0, '浏览器/审阅跨客户端流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- O. offline 20 s: three failures stop; manual retry catches up ----------
  if (want('o')) {
    console.log('O. 断网 20 秒：3 次失败后停止，online 不复活，手动重连补齐输出');
    watchErrors(true);
    await ensurePageB();
    await resizeB(900, 760);
    await pageB.send('Page.bringToFront');
    await sleep(300);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await untilB(`!!document.querySelector('.pane[data-term="${shell.id}"] .xterm')`, 'B 终端');
    await pageB.send('Network.enable');
    let disconnected = faultProxy.block(true);
    // The private proxy closes the actual B transports and rejects its HTTP fallback.
    const dropped = disconnected;
    ok(dropped >= 2, `断网时页面持有多个连接，全部进入重试（${dropped} 个）`);
    await untilB(`__loom.term.paneOf(${JSON.stringify(shell.id)})?.sock?.open === false`, '终端已观察到真实传输断开');
    // Typing while both the socket and the HTTP fallback are unreachable must
    // say "not sent" instead of silently dropping it or replaying later.
    await evB(`__loom.term.paneOf(${JSON.stringify(shell.id)})?.term?.paste('ROUND4LOST')`);
    await untilB(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('输入没有发送'))`, '断线输入明确提示没有发送', 6000);
    ok(true, '断线期间输入没有静默丢失：界面明确提示未发送');
    // Server-side output while B cannot receive it; the ptyd replay buffer keeps it.
    await api('POST', `/api/terminals/${shell.id}/input`, {
      data: "printf '\\x52\\x45\\x43\\x4f\\x4e\\x4e\\x45\\x43\\x54\\x45\\x44\\n'\r", user: true,
    });
    // WebKit reports a failed native socket after its connection timeout;
    // observe the same three-failure stop instead of assuming Chrome timing.
    await untilB(`!!(${stoppedButton}) && (${allSocketsStopped})`, '全部连接三次失败后停止自动重连', 90000).catch(async e => { console.log('OFFLINE_DIAGNOSTIC', await evB(`({online:navigator.onLine,status:document.querySelector('#statusbar')?.textContent,sockets:[...(window.__testWS||[])].map(s=>({url:s.url,state:s.readyState}))})`));throw e; });
    const offlineState = await evB(`({ status: document.querySelector('#statusbar').innerText.split(String.fromCharCode(10)).join(' '), stopped: !!(${stoppedButton}), banner: document.querySelector('.pane[data-term="${shell.id}"] .pane-banner')?.textContent || '' })`);
    ok(offlineState.stopped && offlineState.status.includes('自动重连已停止（3/3）'), '断网后显示「自动重连已停止（3/3）」：' + JSON.stringify(offlineState));
    ok(!/已断开 · \d+ 秒后重连/.test(offlineState.status), '停止后不再显示自动倒计时');
    await shotB('two-clients-offline-stopped-900');
    faultProxy.block(false);
    // U049: online/visible/focus must not restart an exhausted cycle.
    const beforeWake = await socketCount(evB);
    await wakePassive(evB);
    await sleep(1500);
    ok((await socketCount(evB)) === beforeWake, 'online/focus 不会在 3/3 后新建连接');
    ok(await evB(`!!(${stoppedButton})`), '网络恢复后仍停在「自动重连已停止」');
    // Manual retry is the only recovery.
    await evB(`(${stoppedButton})?.click()`);
    await untilB(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '手动重连后状态栏恢复已连接', 15000);
    let got = false;
    for (let i = 0; i < 200 && !got; i++) {
      const s = await paneText(evB, shell.id);
      if (s.includes('RECONNECTED')) got = true;
      else await sleep(100);
    }
    ok(got, '手动重连后自动补上断网期间输出');
    const text = await paneText(evB, shell.id);
    ok((text.match(/RECONNECTED/g) || []).length === 1, '断网期间的输出只回放一次（不重复）');
    ok(!text.includes('ROUND4LOST'), '断网期间未发送的输入没有被自动重放（不重复）');
    await resizeB(1280, 900);
    await sleep(500);
    await shotB('two-clients-reconnected-1280');
    ok((await api('GET', `/api/terminals/${shell.id}`)).alive === true, '重连后终端仍在运行');
    ok(errors.length === 0, '断网重连流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- P. broadcast x recently-closed terminal ----------
  if (want('p')) {
    console.log('P. 广播输入 × 最近关闭：关闭/重开窗格后参与集合自动重算');
    watchErrors(true);
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(250);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    let leaves = await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane('terminal:${shell.id}'))`);
    while (leaves.length < 3) { await ev(`window.loom.command('splitTerminal')`); await sleep(800); leaves = await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane('terminal:${shell.id}'))`); }
    await ev(`window.loom.command('broadcastInput')`);
    await until(`document.querySelector('.sb-item.bcast')?.innerText.includes('广播 3/3 个终端')`, '广播 3/3 个终端');
    const victim = leaves.find((k) => k !== 'terminal:' + shell.id).split(':').slice(1).join(':');
    await ev(`(() => { const p = document.querySelector('.pane[data-term="${victim}"] .xterm-host'); const r = p.getBoundingClientRect(); p.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, shiftKey: true, clientX: r.left + 40, clientY: r.top + 40 })); })()`);
    await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((b) => b.textContent.includes('关闭终端')).click()`);
    await sleep(200);
    if (await ev(`!!document.querySelector('.dialog')`)) await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent.includes('结束并关闭'))?.click()`);
    await until(`!document.querySelector('.pane[data-term="${victim}"]')`, '关闭参与广播的窗格');
    await until(`document.querySelector('.sb-item.bcast')?.innerText.includes('广播 2/2 个终端')`, '广播参与集合自动变为 2/2', 8000);
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    await ev(`window.loom.command('reopenClosedTerminal')`);
    await until(`[...document.querySelectorAll('.pane[data-term]')].length >= 3`, '最近关闭的窗格重开', 12000);
    await until(`document.querySelector('.sb-item.bcast')?.innerText.includes('广播 3/3 个终端')`, '重开的 shell 自动加入广播 3/3', 8000);
    ok(await ev(`!!document.querySelector('.tab .bcast-badge')`), '重开后广播徽标仍在');
    await shot('broadcast-reopen-1280');
    await resize(900, 760); await sleep(250); await shot('broadcast-reopen-900'); await resize(1280, 900); await sleep(200);
    ok(errors.length === 0, '广播 × 最近关闭没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
    await ev(`window.loom.command('stopBroadcast')`);
  }

  // ---------- Q. session resume x recently closed x fork ----------
  if (want('q')) {
    console.log('Q. 会话搜索 resume/fork × 最近关闭：409 时切到已有终端并消费记录');
    watchErrors(true);
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(250);
    const record = {
      kind: 'agent', context: CTX, cwd: repoA, title: 'combo session', engine: 'claude', profile: 'FakeClaude',
      session: comboSid, run: '', leader: false, fork: '', race: '', tabId: null, placement: null,
      closedAt: new Date().toISOString(),
    };
    await ev(`localStorage.setItem('loom.closed.self.' + __loom.app.wsId, JSON.stringify([${JSON.stringify(record)}]))`);
    const before = await terminalIds();
    // The history command opens the sidebar; Q uses the full-page vault.
    await ev(`import('/js/session-vault.js').then(m => m.openSessionVault())`);
    await until(`!!document.querySelector('.vault-search')`, '历史会话标签');
    const selectCombo = async () => {
      await ev(`(() => { const i = document.querySelector('.vault-search'); i.value = 'COMBO_NEEDLE'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
      await until(`!!document.querySelector('.vault-row[data-session="${comboSid}"]')`, '搜索到原生 fixture 会话', 10000);
      await ev(`document.querySelector('.vault-row[data-session="${comboSid}"]').click()`);
      await until(`document.querySelector('.vault-details .session-cli') && document.querySelector('.vault-details').textContent.includes('${comboSid}')`, '原生会话详情');
    };
    await selectCombo();
    ok(await ev(`document.querySelector('.vault-details .session-cli').value === ''`), '没有 run 的会话不预选 CLI');
    await ev(`(() => { const s = document.querySelector('.vault-details .session-cli'); s.value = 'FakeClaude'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
    await until(`document.querySelector('.vault-details .session-cli')?.value === 'FakeClaude'`, '所选 CLI 的详情已读完');
    await ev(`[...document.querySelectorAll('.vault-details button')].find(b => b.textContent === '在原 worktree 恢复').click()`);
    const afterResume = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json(); return j.length > ${before.length} ? j.map((t) => t.id) : null; })()`, '历史会话恢复终端', 15000);
    const resumed = afterResume.find((id) => !before.includes(id));
    ok(!!resumed, '历史会话「恢复」创建了终端 ' + resumed);
    await sleep(300);
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    await ev(`window.loom.command('reopenClosedTerminal')`);
    await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('这个会话已在运行'))`, '409 切到已有终端提示', 10000);
    ok((await terminalIds()).length === afterResume.length, '最近关闭的 409 路径没有创建第二个终端');
    ok((await ev(`JSON.parse(localStorage.getItem('loom.closed.self.' + __loom.app.wsId) || '[]').length`)) === 0, '409 后关闭记录被消费');
    // Fork from the same history row: allowed while the parent session runs,
    // and creates a distinct native session.
    await ev(`import('/js/session-vault.js').then(m => m.openSessionVault())`);
    await until(`!!document.querySelector('.vault-search')`, '历史会话标签（fork）');
    await selectCombo();
    await until(`document.querySelector('.vault-details .session-cli')?.value === 'FakeClaude'`, '恢复过的会话默认用原 CLI', 10000);
    await ev(`[...document.querySelectorAll('.vault-details button')].find(b => b.textContent === '更多操作').click()`);
    await until(`[...document.querySelectorAll('.menu [role=menuitem]')].some(b => b.textContent === '分叉' && !b.disabled)`, '详情可分叉运行中的会话');
    await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].find(b => b.textContent === '分叉').click()`);
    const afterFork = await until(`(async () => { const j = await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json(); return j.length > ${afterResume.length} ? j.map((t) => t.id) : null; })()`, '历史会话分叉终端', 15000);
    const forked = afterFork.find((id) => !afterResume.includes(id));
    const forkInfo = forked && await api('GET', `/api/terminals/${forked}`);
    ok(!!forked && forkInfo.agent?.session && forkInfo.agent.session !== comboSid, '分叉创建了新的原生会话（' + forkInfo?.agent?.session + '）');
    await shot('session-resume-fork-closed-1280');
    ok(errors.length === 0, '会话搜索 × 最近关闭 × fork 没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- R. worktree manager x same-task race ----------
  if (want('r')) {
    console.log('R. 工作树管理 × 同题比较：race 成员工作树可见，选定后败者消失、分支保留');
    watchErrors(true);
    const raceId = 'race-r3';
    const view0 = await api('POST', '/api/tasks/race', {
      workspace: ws.id, repo: repoA, name: raceId, prompt: '只用于工作树管理 × race 的集成检查',
      clis: ['RaceA', 'RaceB'], autonomy: 'readonly',
    });
    ok(view0.members?.length === 2, '同题比较启动了两个成员');
    let view = view0;
    for (let i = 0; i < 150; i++) { view = await api('GET', `/api/tasks/race/${raceId}`); if (view.settled) break; await sleep(200); }
    ok(view.settled, '比较已结束（两个 fake CLI 都退出）');
    const paths = view.members.map((m) => m.path);
    const wtApi = await api('GET', `/api/worktrees?project=${encodeURIComponent(proj.project.id)}`);
    const raceEntries = (wtApi.worktrees || []).filter((w) => paths.includes(w.path));
    ok(raceEntries.length === 2 && raceEntries.every((w) => (w.associations || []).length > 0), 'API 为 race 工作树返回关联任务：' + JSON.stringify(raceEntries.map((w) => w.associations)));
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await ev(`window.loom.command('manageWorktrees')`);
    await until(`!!document.querySelector('.wt-dialog')`, '管理工作树弹层');
    await until(`document.querySelectorAll('.wt-table tbody tr[data-path]').length >= 2`, '工作树列表有数据', 15000);
    const rows = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((r) => r.dataset.path)`);
    ok(paths.every((p) => rows.includes(p)), 'race 成员的工作树都在管理列表里：' + JSON.stringify(rows));
    const assocText = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].filter((r) => ${JSON.stringify(paths)}.includes(r.dataset.path)).map((r) => r.querySelector('.wt-assoc')?.textContent || '')`);
    ok(assocText.every((x) => x && x !== '—'), '管理列表显示 race 工作树的关联对象：' + JSON.stringify(assocText));
    await shot('worktrees-race-1280');
    await resize(900, 760); await sleep(250); await shot('worktrees-race-900'); await resize(1280, 900); await sleep(200);
    // Checkpoints snapshot the workspace's focus repositories, not the race's
    // transient worktrees; verify the two features do not share those paths.
    const cp = await api('POST', `/api/checkpoints?ws=${encodeURIComponent(ws.id)}`, {});
    const cpRoots = (cp?.checkpoint?.repos || []).map((r) => r.root);
    ok(cpRoots.length > 0 && paths.every((p) => !cpRoots.includes(p)), '检查点不包含 race 工作树（只按工作区关注仓库）：' + JSON.stringify(cpRoots));
    const winner = view.members[0].name;
    const loser = view.members[1];
    await api('POST', `/api/tasks/race/${raceId}/pick`, { member: winner });
    const picked = await api('GET', `/api/tasks/race/${raceId}`);
    ok(picked.winner === winner && picked.members.find((m) => m.name === loser.name)?.worktreeRemoved === true, '选定胜者后败者工作树被标记删除');
    ok(!fs.existsSync(loser.path), '磁盘上败者工作树已删除');
    await ev(`document.querySelector('.wt-dialog button[aria-label="刷新工作树列表"]')?.click()`);
    await sleep(800);
    const after = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((r) => r.dataset.path)`);
    ok(!after.includes(loser.path), '刷新后管理工作树不再列出败者');
    ok(after.includes(view.members.find((m) => m.name === winner).path), '胜者工作树仍在管理列表');
    const branches = await Promise.all(view.members.map((m) => spawnSync('git', ['-C', repoA, 'branch', '--list', m.branch], { encoding: 'utf8' }).stdout.trim()));
    ok(branches.every((b) => b.length > 0), '所有 race 分支都保留：' + JSON.stringify(branches));
    await key('Escape'); await sleep(200);
    ok(errors.length === 0, '工作树管理 × race 没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- S. daily digest: stale range response + 900px layout ----------
  if (want('s')) {
    console.log('S. 今日回顾：过期时间范围响应不覆盖新范围；900px 不溢出');
    watchErrors(true);
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(250);
    const stale = {
      from: new Date(new Date().setHours(0, 0, 0, 0)).toISOString(), to: new Date().toISOString(), timezone: 'CST', generatedAt: new Date().toISOString(),
      workspaces: [{ id: 'stale', name: 'STALE_DIGEST', agents: [], tasks: [], races: [], schedules: [] }],
      usage: { hasData: false }, todos: [], notes: [], warnings: [], markdown: '# STALE',
    };
    await ev(`(() => {
      const orig = window.fetch;
      window.__digestStale = 0;
      window.__digestNewReadDone = 0;
      window.__digestStaleAnswered = false;
      window.fetch = (input, init) => {
        const url = String(input && input.url ? input.url : input);
        if (url.includes('/api/digest?')) {
          if (!window.__digestStale && !new URL(url, location.href).searchParams.has('to') && document.querySelector('.dg-range[data-range="today"].on')) {
            window.__digestStale = 1;
            return new Promise((resolve) => {
              window.__releaseDigestStale = () => resolve(new Response(JSON.stringify(${JSON.stringify(stale)}), { status: 200, headers: { 'content-type': 'application/json' } }));
            }).then(response => { window.__digestStaleAnswered = true; return response; });
          }
          return orig(input, init).then(response => { window.__digestNewReadDone++; return response; });
        }
        return orig(input, init);
      };
    })()`);
    await ev(`window.loom.command('dailyDigest')`);
    await until(`!!document.querySelector('.dg-dialog')`, '每日回顾弹层');
    // The dialog mounts before its timezone read completes. Hold today's
    // actual digest request before switching, otherwise the first intercepted
    // request can already be yesterday's legitimate response.
    await until(`window.__digestStale === 1 && typeof window.__releaseDigestStale === 'function'`, '今天的回顾请求已挂起');
    await ev(`document.querySelector('.dg-range[data-range="yesterday"]')?.click()`);
    await until(`window.__digestNewReadDone >= 1 && !!document.querySelector('.dg-range[data-range="yesterday"].on') && !document.querySelector('.dg-status')?.textContent.includes('正在读取')`, '昨天的真实回顾响应已绘制');
    await ev(`window.__releaseDigestStale()`);
    await until(`window.__digestStaleAnswered`, '迟到的今天响应已释放');
    await ev(`new Promise(resolve => requestAnimationFrame(() => resolve(true)))`);
    await shot('digest-stale-range-result-1280');
    ok(!(await ev(`document.querySelector('.dg-body')?.innerText.includes('STALE_DIGEST')`)), '迟到的“今天”响应没有覆盖已切换的“昨天”');
    const m = await ev(`(() => { const d = document.querySelector('.dialog.dg-dialog'); const b = d.querySelector('.body'); const w = d.querySelector('.dg-wrap'); return { dialog: d.clientWidth, body: b.clientWidth, bodyScroll: b.scrollWidth, wrap: w.clientWidth, wrapScroll: w.scrollWidth }; })()`);
    await shot('digest-1280');
    await resize(900, 760); await sleep(250);
    const m900 = await ev(`(() => { const d = document.querySelector('.dialog.dg-dialog'); const b = d.querySelector('.body'); const w = d.querySelector('.dg-wrap'); return { body: b.clientWidth, bodyScroll: b.scrollWidth, wrap: w.clientWidth, wrapScroll: w.scrollWidth }; })()`);
    await shot('digest-900');
    ok(m900.bodyScroll <= m900.body + 1 && m900.wrapScroll <= m900.wrap + 1, `900：今日回顾不横向溢出（body ${m900.bodyScroll}/${m900.body}，wrap ${m900.wrapScroll}/${m900.wrap}）`);
    await resize(1280, 900); await sleep(200);
    await key('Escape'); await sleep(200);
    // Digest settings under 通知外发 at 900.
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页（digest）');
    await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
    await until(`!!document.querySelector('.dg-settings')`, '每日回顾设置分组', 10000);
    await sleep(400);
    await resize(900, 760); await sleep(250);
    const sm = await ev(`(() => { const w = document.querySelector('.settings-content-wrap'); const g = document.querySelector('.dg-settings'); const t = document.querySelector('.dg-targets'); return { wrap: w.clientWidth, wrapScroll: w.scrollWidth, g: g.clientWidth, gScroll: g.scrollWidth, t: t.clientWidth, tScroll: t.scrollWidth }; })()`);
    await shot('digest-settings-900');
    ok(sm.wrapScroll <= sm.wrap + 1 && sm.gScroll <= sm.g + 1 && sm.tScroll <= sm.t + 1, `900：每日回顾设置不横向溢出（wrap ${sm.wrapScroll}/${sm.wrap}，group ${sm.gScroll}/${sm.g}）`);
    await resize(1280, 900); await sleep(200);
    await ev(`document.querySelector('.settings-back')?.click()`); await sleep(300);
    ok(errors.length === 0, '每日回顾流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- T. 通知外发 × 每日回顾：同一设置分组里的目标列表同步 ----------
  if (want('t')) {
    console.log('T. 新建/删除通知目标后，每日回顾的目标列表立即同步');
    watchErrors(true);
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(250);
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页（target sync）');
    await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
    await until(`!!document.querySelector('.dg-targets') && !!document.querySelector('.nw-head')`, '通知与回顾分组');
    await sleep(500);
    const targetName = 'Digest 新目标';
    await ev(`[...document.querySelectorAll('.nw-head button')].find((b) => b.textContent.includes('新建通知目标'))?.click()`);
    await until(`!!document.querySelector('.nw-dialog')`, '新建通知目标对话框');
    await ev(`document.querySelector('.nw-dialog input[aria-label="名称"]').value = ${JSON.stringify(targetName)}`);
    await ev(`document.querySelector('.nw-dialog input[aria-label="Webhook 地址"]').value = 'http://127.0.0.1:1/digest'`);
    await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '保存').click()`);
    await until(`!document.querySelector('.nw-dialog')`, '保存通知目标');
    await sleep(400);
    await shot('digest-target-sync-saved-1280');
    await until(`document.querySelector('.dg-targets')?.innerText.includes(${JSON.stringify(targetName)})`, '每日回顾目标列表立即出现新目标', 8000);
    ok(true, '新建通知目标后每日回顾目标列表立即刷新');
    await shot('digest-target-sync-1280');
    await resize(900, 760); await sleep(250); await shot('digest-target-sync-900'); await resize(1280, 900); await sleep(200);
    // Deleting the target must remove it from the digest picker too.
    await ev(`(() => { const row = [...document.querySelectorAll('.nw-row')].find((r) => r.textContent.includes(${JSON.stringify(targetName)})); row?.querySelector('button[aria-label^="删除 "]')?.click(); })()`);
    await until(`!document.querySelector('.nw-row') || ![...document.querySelectorAll('.nw-row')].some((r) => r.textContent.includes(${JSON.stringify(targetName)}))`, '通知目标已删除', 8000);
    await sleep(400);
    await shot('digest-target-sync-deleted-1280');
    await until(`!document.querySelector('.dg-targets')?.innerText.includes(${JSON.stringify(targetName)})`, '每日回顾目标列表立即移除被删目标', 8000);
    ok(true, '删除通知目标后每日回顾目标列表立即刷新');
    await ev(`document.querySelector('.settings-back')?.click()`); await sleep(300);
    ok(errors.length === 0, '通知外发 × 每日回顾目标同步没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- E. broadcast switch survives tab-object rebuilds, closes only when the tab is gone ----------
  if (want('e')) {
    console.log('E. 广播开关按标签 id 保留，标签不存在才关闭并提示');
    watchErrors(true);
    // Use a fresh terminal in its own tab: earlier scenarios have added panes
    // to the shared shell tab, and the prune assertion needs this tab to
    // consist only of the terminals this scenario creates.
    const beforeE = await terminalIds();
    await ev(`__loom.term.newTerminal()`);
    const shellId = await until(`(async () => (await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json()).map((t) => t.id).find((id) => !${JSON.stringify(beforeE)}.includes(id)) || null)()`, '广播测试新终端', 15000);
    await until(`!!document.querySelector('.pane[data-term="${shellId}"]')`, '广播测试新窗格', 15000);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shellId)})`);
    await sleep(200);
    // Wait for each split's terminal to exist before the next one. Fixed
    // sleeps made the final `leaves` snapshot miss a slow create under load,
    // so one live pane remained, reconcile kept the tab and the prune toast
    // never appeared (the assertion was right, the fixture was racy).
    const baseLeaves = await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane('terminal:${shellId}')).filter((k) => k.startsWith('terminal:')).length`);
    let beforeSplit = baseLeaves;
    for (const want of [baseLeaves + 1, baseLeaves + 2]) {
      await ev(`window.loom.command('splitTerminal')`);
      await until(`(() => { const t = __loom.term.tabOfPane('terminal:${shellId}'); return t && __loom.term.leafKeysOf(t).filter((k) => k.startsWith('terminal:')).length >= ${want}; })()`, `广播标签 ${want} 个终端窗格`, 10000);
      beforeSplit = want;
    }
    await ev(`window.loom.command('broadcastInput')`);
    await until(`!!document.querySelector('.sb-item.bcast')`, '广播开启');
    const tabId = await ev(`__loom.term.tabOfPane('terminal:${shellId}')?.id || null`);
    await shot('broadcast-before-switch-1280');
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)} && __loom.term.workspaceStatus() === 'ready'`, '切到 other 并读取终端列表');
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && __loom.term.workspaceStatus() === 'ready'`, '切回 Bughunt 并读取终端列表');
    await until(`!!__loom.term.tabOfPane('terminal:${shellId}')`, 'shell 标签回来');
    await shot('broadcast-after-switch-1280');
    ok(await ev(`document.querySelector('.tab[data-tab="${tabId}"] .bcast-badge')?.textContent === '广播' && !!document.querySelector('.sb-item.bcast')`), '切工作区回来后广播徽标与状态栏仍在（同一个标签 id）');
    await resize(900, 760); await sleep(250); await shot('broadcast-after-switch-900'); await resize(1280, 900); await sleep(200);
    // Delete every terminal of that tab on the server, then force a layout
    // reconcile by switching away and back. The switch must stop and say so.
    // The stop notice is a transient 3.5 s toast; under load it can appear and
    // be removed between two polling evaluations. Record every toast as it is
    // inserted, so the assertion observes the event rather than the current
    // DOM at an arbitrary instant.
    await ev(`(() => {
      window.__toastLog = [];
      const seen = new Set();
      new MutationObserver((ms) => {
        for (const m of ms) for (const n of m.addedNodes) {
          if (n.nodeType !== 1) continue;
          const t = n.matches?.('.toast') ? n : n.querySelector?.('.toast');
          if (t && !seen.has(t)) { seen.add(t); window.__toastLog.push(t.textContent); }
        }
      }).observe(document.body, { childList: true, subtree: true });
    })()`);
    const leaves = await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane('terminal:${shellId}')).filter((k) => k.startsWith('terminal:'))`);
    if (leaves.length !== beforeSplit) throw new Error(`广播标签终端窗格数 ${leaves.length} != ${beforeSplit}`);
    const deleting = leaves.map((key) => key.split(':').slice(1).join(':'));
    for (const id of deleting) await api('DELETE', '/api/terminals/' + id);
    // The tab must really have no live terminal before the reconcile switch.
    for (let i = 0; i < 100; i++) {
      const left = (await api('GET', `/api/terminals?ws=${encodeURIComponent(ws.id)}`)).filter((t) => deleting.includes(t.id));
      if (!left.length) break;
      await sleep(50);
    }
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)} && __loom.term.workspaceStatus() === 'ready'`, '切到 other 并读取终端列表（清理）');
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && __loom.term.workspaceStatus() === 'ready'`, '切回 Bughunt 并读取终端列表（清理）');
    // Two legitimate stop reasons race when the whole tab's terminals are
    // deleted: the tab-prune path, or the earlier "no receivers left" path.
    // Both are visible notices; the contract under test is a visible stop.
    await until(`window.__toastLog.some((t) => /广播已停止：原来的标签已不存在|没有可接收广播的其它终端，已停止广播/.test(t))`, '广播停止提示', 10000);
    await until(`!document.querySelector('.sb-item.bcast')`, '广播停止状态已绘入状态栏').catch(async e => {
      console.error('BROADCAST_STOP_DIAGNOSTIC', JSON.stringify(await ev(`({summary:__loom.term.broadcastSummary(),tabs:__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.map(t=>({id:t.id,broadcast:__loom.term.broadcasting(t)})),indicator:document.querySelector('.sb-item.bcast')?.outerHTML})`))); throw e;
    });
    ok(!(await ev(`!!document.querySelector('.sb-item.bcast')`)), '没有接收终端后广播关闭');
    await shot('broadcast-pruned-toast-1280');
    ok(errors.length === 0, '广播状态流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- U. active-cycle wake, then >1 minute stopped; manual catch-up ----------
  if (want('u')) {
    console.log('U. 周期内 online 立即重试；3/3 后长期不再自动重连，手动恢复');
    watchErrors(true);
    await ensurePageB();
    await resizeB(900, 760);
    await pageB.send('Page.bringToFront');
    await sleep(300);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await untilB(`!!document.querySelector('.pane[data-term="${shell.id}"] .xterm')`, 'B 终端');
    await pageB.send('Network.enable');
    // Cycle 1: one failure while offline, then online wakes the waiting socket
    // before the 1 s timer fires. This must still connect (cycle not exhausted).
    let disconnected = faultProxy.block(true);
    ok(disconnected >= 2, 'B 的全部 socket 进入断线重试');
    await sleep(600);
    faultProxy.block(false);
    const wakeAt = Date.now();
    await wakePassive(evB);
    await untilB(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '周期内 online 立即恢复', 4000);
    ok(Date.now() - wakeAt < 4000, `周期内 online 没有等待退避（${Date.now() - wakeAt} ms 内恢复）`);
    await untilB(`__loom.term.paneOf(${JSON.stringify(shell.id)})?.sock?.open === true`, '终端 IO 恢复', 10000);
    await sleep(5500); // stable connection starts a fresh cycle
    // Cycle 2: let all three automatic attempts fail, then stay offline for
    // 65 s. The UI must remain in the explicit stopped state.
    disconnected = faultProxy.block(true);
    ok(disconnected >= 2, '真实断开 B 的多个连接');
    await sleep(65000);
    const longOffline = await evB(`({ status: document.querySelector('#statusbar').innerText.split(String.fromCharCode(10)).join(' '), stopped: !!(${stoppedButton}), link: document.querySelector('.pane[data-term="${shell.id}"] .pane-link-state')?.textContent || '' })`);
    ok(longOffline.stopped && longOffline.status.includes('自动重连已停止（3/3）'), '离线 65 秒后仍停在「自动重连已停止（3/3）」');
    ok(longOffline.link === '已停止重连', `终端头部标记也说明已停止重连（实际：${JSON.stringify(longOffline.link)}）`);
    await shotB('round5-offline-65s-stopped-900');
    // Restore the network and fire both passive triggers: neither may start a
    // fourth automatic attempt.
    faultProxy.block(false);
    const beforeWake = await socketCount(evB);
    await wakePassive(evB);
    await pageB.send('Page.bringToFront');
    await sleep(2000);
    ok((await socketCount(evB)) === beforeWake, '3/3 后 online/可见/focus 都不会新建连接');
    ok(await evB(`!!(${stoppedButton})`), '网络恢复后仍需要手动重连');
    // Manual recovery, then background-tab output catch-up.
    await evB(`(${stoppedButton})?.click()`);
    await untilB(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '手动重连恢复', 15000);
    await untilB(`__loom.term.paneOf(${JSON.stringify(shell.id)})?.sock?.open === true`, '手动重连后终端 IO 恢复', 10000);
    await page.send('Page.bringToFront');
    await sleep(400);
    await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\x48\\x49\\x44\\x44\\x45\\x4e\\x4f\\x55\\x54\\n'\r", user: true });
    await sleep(1500);
    await pageB.send('Page.bringToFront'); // return to the page
    await untilB(`(() => { const p = __loom.term.paneOf(${JSON.stringify(shell.id)}); const b = p?.term?.buffer.active; if (!b) return false; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i)?.translateToString(true) || ''; return s.includes('HIDDENOUT'); })()`, '回到前台后补上后台期间的输出', 10000);
    const hiddenText = await paneText(evB, shell.id);
    ok((hiddenText.match(/HIDDENOUT/g) || []).length === 1, '后台期间的输出只出现一次');
    await shotB('round5-visible-recovered-1280');
    ok(errors.length === 0, '长时间断线流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- V. loomd restart: page and panes recover without a reload ----------
  if (want('v')) {
    console.log('V. Argo 重启：页面自动接回布局、终端与浏览器窗格');
    watchErrors(true);
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(300);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await ev(`window.loom.command('newBrowser')`);
    await until(`!!document.querySelector('.bw-pane')`, '重启前打开浏览器窗格');
    const idsBefore = await terminalIds();
    const browserBefore = await ev(`!!document.querySelector('.bw-pane') && document.querySelectorAll('.tab').length`);
    await run('stop');
    // All page sockets exhaust after three automatic attempts.
    await until(`document.querySelector('#statusbar')?.innerText.includes('已断开')`, 'Argo 停止后页面进入重连', 15000);
    await sleep(5000);
    const down = await ev(`({ status: document.querySelector('#statusbar').innerText.split(String.fromCharCode(10)).join(' '), stopped: !!(${stoppedButton}) })`);
    ok(down.stopped && down.status.includes('自动重连已停止（3/3）'), 'Argo 停机 3 次失败后停止自动重连：' + JSON.stringify(down));
    await shot('round5-loomd-down-1280');
    const restarted = run('serve', '--daemon', '--port', String(port));
    ok(restarted.status === 0, 'Argo 重新 serve：' + (restarted.stderr || ''));
    // Network/server recovery alone must not revive the exhausted cycle.
    await sleep(2000);
    ok(await ev(`!!(${stoppedButton})`), 'Argo 恢复后仍等待手动重连');
    await ev(`(${stoppedButton})?.click()`);
    await until(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '手动重连恢复连接', 30000);
    await until(`__loom.term.workspaceStatus() === 'ready'`, '重连后重新读取终端列表', 15000);
    await sleep(500);
    const idsAfter = await terminalIds();
    ok(idsAfter.join(',') === idsBefore.join(','), '重启后接回相同终端 ID，没有新建/丢失');
    ok(await ev(`!!document.querySelector('.pane[data-term="${shell.id}"] .xterm')`), '终端窗格仍在');
    ok(await ev(`!!document.querySelector('.bw-pane') && document.querySelectorAll('.tab').length === ${browserBefore}`), '浏览器窗格与标签数仍在');
    await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\x52\\x45\\x53\\x54\\x41\\x52\\x54\\x45\\x44\\n'\r", user: true });
    await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(shell.id)}); const b = p?.term?.buffer.active; if (!b) return false; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i)?.translateToString(true) || ''; return s.includes('RESTARTED'); })()`, '重启后终端输出继续', 10000);
    ok(true, '重启后终端输出继续（PTY 未被结束）');
    await until(`__loom.app.agents.size > 0`, '重连后 Agent 状态重新拉取', 20000);
    ok(await ev(`[...__loom.app.agents.values()].some((a) => a.leader)`), '重连后 Leader Agent 状态仍在');
    await shot('round4-loomd-restarted-1280');
    ok(errors.length === 0, 'Argo 重启流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- W. another client changes the terminal set while this one is offline ----------
  if (want('w')) {
    console.log('W. 断线期间另一客户端关闭/新建终端，重连后页面状态追平');
    watchErrors(true);
    await ensurePageB();
    await resizeB(1280, 900);
    await pageB.send('Page.bringToFront');
    await sleep(300);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    // The preceding daemon restart also exhausted B's sockets. Recover this
    // client explicitly before starting a second, independent network fault.
    await evB(`(${stoppedButton})?.click()`);
    await untilB(`document.querySelector('#statusbar')?.innerText.includes('已连接') && __loom.term.paneOf(${JSON.stringify(shell.id)})?.sock?.open === true`, 'B 在新断网场景开始前已手动恢复连接', 15000);
    const beforeW = await terminalIds();
    await evB(`__loom.term.newTerminal()`);
    const victim = await untilOn(evB, `(async () => (await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json()).map((t) => t.id).find((id) => !${JSON.stringify(beforeW)}.includes(id)) || null)()`, 'B 新建待关闭终端', 10000);
    await untilB(`__loom.term.paneOf(${JSON.stringify(victim)})?.sock?.open === true`, 'B 待关闭终端已连接真实 IO', 10000);
    await pageB.send('Network.enable');
    let disconnected = faultProxy.block(true);
    ok(disconnected >= 2, '真实断开 B 的多个连接');
    // The other client (Node uses the same daemon) closes one terminal and
    // creates another while B is disconnected.
    await api('DELETE', '/api/terminals/' + victim);
    const fresh = await api('POST', '/api/terminals', { ws: ws.id, cwd: repoA, context: CTX, cols: 100, rows: 30, title: 'offline-fresh' });
    await untilB(`!!(${stoppedButton}) && (${allSocketsStopped})`, '全部连接三次失败后进入明确停止状态', 30000).catch(async e => {
      console.error('STOPPED_SOCKET_DIAGNOSTIC', await evB(`({events:__loom.events(),panes:__loom.term.allPanes().filter(p=>p.kind==='terminal').map(p=>({id:p.id,state:p.sock?.state,closed:p.sock?.closed,failures:p.sock?.cycle?.failures}))})`)); throw e;
    });
    ok(await evB(`!!(${stoppedButton})`), '断线 3 次后停在自动重连已停止');
    faultProxy.block(false);
    const beforeWake = await socketCount(evB);
    await wakePassive(evB);
    await sleep(1000);
    ok((await socketCount(evB)) === beforeWake, 'online/可见不会在 3/3 后重连');
    await evB(`(${stoppedButton})?.click()`);
    await untilB(`document.querySelector('#statusbar')?.innerText.includes('已连接')`, '手动重连恢复', 15000);
    await untilB(`__loom.term.workspaceStatus() === 'ready' && !!document.querySelector('.pane[data-term="${fresh.id}"]')`, '重连后出现另一客户端新建的终端', 15000);
    await untilB(`!document.querySelector('.pane[data-term="${victim}"]')`, '重连后移除另一客户端关闭的终端', 10000);
    ok(await evB(`__loom.app.terms.has(${JSON.stringify(fresh.id)}) && !__loom.app.terms.has(${JSON.stringify(victim)})`), '页面终端集合与服务器一致');
    await shotB('round4-reconnect-state-catchup-1280');
    ok(errors.length === 0, '断线状态追平流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  // ---------- X. IME / keyboard / clipboard on the front-end ----------
  if (want('x')) {
    console.log('X. 中文输入法、键盘与剪贴板：组字键不被提交/快捷键抢走，终端宽度与粘贴正确');
    watchErrors(true);
    await resize(1280, 900);
    await page.send('Page.bringToFront');
    await sleep(300);
    const imeStart = (pg, text) => pg.send('Input.imeSetComposition', { text, selectionStart: text.length, selectionEnd: text.length });
    const imeCommit = (pg, text) => pg.send('Input.insertText', { text });
    const keyOn = async (pg, key, code, keyCode, modifiers = 0, text) => {
      await pg.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key, code, windowsVirtualKeyCode: keyCode, nativeVirtualKeyCode: keyCode, modifiers, text });
      await pg.send('Input.dispatchKeyEvent', { type: 'keyUp', key, code, windowsVirtualKeyCode: keyCode, nativeVirtualKeyCode: keyCode, modifiers });
    };
    const markedImeKey = (pg) => keyOn(pg, 'Process', '', 229);
    const markedImeDown = (pg) => pg.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Process', code: '', windowsVirtualKeyCode: 229, nativeVirtualKeyCode: 229 });
    const enter = (pg) => keyOn(pg, 'Enter', 'Enter', 13, 0, '\r');
    const enterNoText = (pg) => keyOn(pg, 'Enter', 'Enter', 13);
    // One synchronous WebKit-style IME cycle: marked confirm Enter,
    // compositionend, committed value, then the unmarked redispatch Enter.
    // `prevented=true` means the guard swallowed the redispatch, not the user.
    const imeCycleOn = (selector, value, { input = true } = {}) => ev(`(() => {
      const el = document.querySelector(${JSON.stringify(selector)});
      if (!el) return null;
      el.focus();
      el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
      el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
      el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
      ${value === undefined ? '' : `el.value = ${JSON.stringify(value)};` + (input ? ` el.dispatchEvent(new Event('input', { bubbles: true }));` : '')}
      const red = new KeyboardEvent('keydown', { key: 'Enter', keyCode: 13, bubbles: true, cancelable: true });
      const notPrevented = el.dispatchEvent(red);
      return { prevented: !notPrevented, value: el.value, connected: el.isConnected };
    })()`);
    const nextFrame = () => ev('new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))');
    // A deliberate Enter after the IME cycle. Dispatch it as a DOM key event so
    // the test does not depend on Chromium's internal IME state left behind by
    // Input.imeSetComposition under load.
    const pressEnter = (selector) => ev(`(() => {
      const el = document.querySelector(${JSON.stringify(selector)});
      if (!el) return false;
      el.focus();
      return el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', keyCode: 13, bubbles: true, cancelable: true }));
    })()`);
    const plain = (id) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const b = p?.term?.buffer.active; if (!b) return ''; let s = ''; for (let i = 0; i < b.length; i++) s += (b.getLine(i)?.translateToString(true) || '') + String.fromCharCode(10); return s; })()`;
    const focusShell = async () => { await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`); await until(`document.activeElement?.closest?.('.pane')?.dataset.term === ${JSON.stringify(shell.id)}`, '终端获得焦点'); };

    // --- terminal IME: no intermediate bytes, final compose once ---
    await focusShell();
    await ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.clear()`);
    await ev(`window.__imeKeys = []; window.addEventListener('keydown', (e) => __imeKeys.push({ key: e.key, code: e.code, isComposing: e.isComposing, keyCode: e.keyCode }), true)`);
    await imeStart(page, 'ZHONG');
    await sleep(300);
    const anchor = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(shell.id)}); const ta = p?.term?.textarea; if (!ta) return null; const r = ta.getBoundingClientRect(), pr = p.el.getBoundingClientRect(); return { w: r.width, h: r.height, inside: r.left >= pr.left - 2 && r.top >= pr.top - 2 && r.right <= pr.right + 2 && r.bottom <= pr.bottom + 2 }; })()`);
    ok(anchor && anchor.w > 0 && anchor.h > 0 && anchor.inside, '组字输入锚点（候选窗跟随的 textarea）在终端内可见：' + JSON.stringify(anchor));
    await markedImeKey(page);
    await sleep(300);
    const composingKeys = await ev(`window.__imeKeys`);
    ok(composingKeys.some((k) => k.isComposing || k.keyCode === 229), '组字期间 CDP Enter 带 IME 标记：' + JSON.stringify(composingKeys));
    await imeCommit(page, '中文');
    await sleep(400);
    let termNow = await ev(plain(shell.id));
    ok(!termNow.includes('ZHONG'), '组字中间态 ZHONG 没有发送到终端');
    await enterNoText(page);
    await until(`(${plain(shell.id)}).includes('中文')`, '组字结束后确认文本发送到终端', 8000);
    termNow = await ev(plain(shell.id));
    ok((termNow.match(/ZHONG/g) || []).length === 0, '确认后只有最终中文，没有中间态重复');
    ok((termNow.match(/中文/g) || []).length >= 1, '最终中文进入 shell');
    await shot('round5-ime-terminal-1280');
    await sleep(500);

    // --- CJK / emoji / fullwidth cell widths, normal and alternate screen ---
    await ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.clear()`);
    await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\n中文🙂Ａ\\n'\r", user: true });
    const widthOf = async () => ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(shell.id)})?.term?.buffer.active; if (!b) return null; for (let y = 0; y < b.length; y++) { const line = b.getLine(y); if (!line) continue; if (line.translateToString(true) === '中文🙂Ａ') { const cells = []; for (let x = 0; x < 12; x++) { const c = line.getCell(x); cells.push(c ? { ch: c.getChars(), w: c.getWidth() } : null); } return { type: b.type, cells }; } } return null; })()`);
    let normalWidth = null;
    for (let i = 0; i < 100 && !normalWidth; i++) { normalWidth = await widthOf(); if (!normalWidth) await sleep(100); }
    if (!normalWidth) throw new Error('等待超时：CJK/emoji 输出行');
    ok(normalWidth.type === 'normal' || normalWidth.type === 'alternate', '找到中文/emoji 输出行');
    ok(normalWidth.cells.slice(0, 8).map((c) => c?.w).join(',') === '2,0,2,0,2,0,2,0', '中文/🙂/全角Ａ各占 2 格，宽字符的后续格为 0：' + JSON.stringify(normalWidth.cells));
    await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\033[?1049h\\n中文🙂Ａ'\r", user: true });
    let altWidth = null, altDebug = null;
    for (let i = 0; i < 100 && !altWidth; i++) {
      altDebug = await ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(shell.id)})?.term?.buffer.active; if (!b) return null; const lines = []; for (let y = 0; y < Math.min(b.length, 12); y++) lines.push(b.getLine(y)?.translateToString(true) || ''); return { type: b.type, lines }; })()`);
      if (altDebug?.type === 'alternate') {
        altWidth = await ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(shell.id)})?.term?.buffer.active; if (!b || b.type !== 'alternate') return null; for (let y = 0; y < b.length; y++) { const line = b.getLine(y); if (!line || !line.translateToString(true).startsWith('中文🙂Ａ')) continue; const cells = []; for (let x = 0; x < 8; x++) { const c = line.getCell(x); cells.push(c ? c.getWidth() : null); } return { type: b.type, cells }; } return null; })()`);
      }
      if (!altWidth) await sleep(100);
    }
    if (!altWidth) throw new Error('等待超时：alt-screen 中文宽度；最后状态 ' + JSON.stringify(altDebug));
    ok(altWidth.type === 'alternate' && altWidth.cells.slice(0, 8).join(',') === '2,0,2,0,2,0,2,0', 'alt-screen 里中文/emoji 宽度仍正确：' + JSON.stringify(altWidth.cells));
    await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\033[?1049l'\r", user: true });

    // --- bracketed multi-line paste: no execution before Enter ---
    await sleep(500);
    await focusShell();
    const pasteA = path.join(base, 'ime-paste-a'), pasteB = path.join(base, 'ime-paste-b');
    try { fs.rmSync(pasteA, { force: true }); fs.rmSync(pasteB, { force: true }); } catch { /* scratch */ }
    const bracketed = await ev(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})?.bracketedMode`);
    ok(bracketed, '交互 shell 已开启 bracketed paste');
    await ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.paste(${JSON.stringify(`touch ${JSON.stringify(pasteA)}\ntouch ${JSON.stringify(pasteB)}`)})`);
    await sleep(700);
    ok(!fs.existsSync(pasteA) && !fs.existsSync(pasteB), '多行粘贴在按 Enter 前没有执行任何一行');
    await enterNoText(page);
    for (let i = 0; i < 100 && !(fs.existsSync(pasteA) && fs.existsSync(pasteB)); i++) await sleep(100);
    ok(fs.existsSync(pasteA) && fs.existsSync(pasteB), 'bracketed paste 在确认后执行完整两行');

    // --- large paste through xterm into cat: byte-exact, no loss/duplication ---
    await focusShell();
    const bigFile = path.join(base, 'ime-big-paste.txt');
    const bigText = Array.from({ length: 3000 }, (_, i) => `第${i}行 中文🙂Ａ abcdefghijklmnopqrstuvwxyz`).join('\n') + '\n';
    await api('POST', `/api/terminals/${shell.id}/input`, { data: `printf '\\033[?2004l'; cat > ${JSON.stringify(bigFile)}\r`, user: true });
    await sleep(400);
    await ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.paste(${JSON.stringify(bigText)})`);
    for (let i = 0; i < 120 && (!fs.existsSync(bigFile) || fs.statSync(bigFile).size < Buffer.byteLength(bigText)); i++) await sleep(100);
    const gotSize = fs.existsSync(bigFile) ? fs.statSync(bigFile).size : -1;
    ok(gotSize === Buffer.byteLength(bigText), `大段粘贴按字节完整写入（${gotSize}/${Buffer.byteLength(bigText)}）`);
    await api('POST', `/api/terminals/${shell.id}/input`, { data: '\x04', user: true });
    await sleep(300);
    ok(fs.existsSync(bigFile) && fs.readFileSync(bigFile, 'utf8') === bigText, '大段多行粘贴内容无丢失/重复');
    await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\033[?2004h'\r", user: true });
    await sleep(300);

    // --- Agent composer: composition Enter neither sends nor queues ---
    const leaderTerm = await ev(`[...__loom.app.agents.values()].find((a) => a.leader)?.terminal || null`);
    ok(!!leaderTerm, '找到 Leader Agent 终端');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(leaderTerm)})`);
    await until(`!!document.querySelector('.pane[data-term="${leaderTerm}"]')`, 'Leader 窗格', 10000);
    await ev(`document.querySelector('.pane[data-term="${leaderTerm}"] .dq-toggle')?.click()`);
    await until(`!!document.querySelector('.pane[data-term="${leaderTerm}"] textarea.dq-input')`, 'Agent 多行输入框', 8000);
    await ev(`document.querySelector('.pane[data-term="${leaderTerm}"] textarea.dq-input').focus()`);
    await page.send('Input.insertText', { text: '第一行\n第二行' });
    const multiline = await ev(`document.querySelector('.pane[data-term="${leaderTerm}"] textarea.dq-input')?.value || ''`);
    ok(multiline.includes('\n') && !/已发送|已送达|已排队/.test(await ev(`document.querySelector('.pane[data-term="${leaderTerm}"] .dq-status')?.textContent || ''`)), '输入框多行文本保留换行且不自动发送');
    await ev(`(() => { const t = document.querySelector('.pane[data-term="${leaderTerm}"] textarea.dq-input'); t.value = ''; t.dispatchEvent(new Event('input', { bubbles: true })); })()`);
    const agentCycle = await imeCycleOn(`.pane[data-term="${leaderTerm}"] textarea.dq-input`, 'AGENTIME');
    ok(agentCycle?.prevented && agentCycle.value.includes('AGENTIME') && !/已发送|已送达|已排队/.test(await ev(`document.querySelector('.pane[data-term="${leaderTerm}"] .dq-status')?.textContent || ''`)), 'Agent 输入框组字 redispatch Enter 被吞掉且不发送');
    await nextFrame();
    await pressEnter(`.pane[data-term="${leaderTerm}"] textarea.dq-input`); // user Enter sends
    await until(`document.querySelector('.pane[data-term="${leaderTerm}"] textarea.dq-input')?.value === ''`, '第二次 Enter 发送 Agent 消息', 10000);
    await until(`/已发送|已送达|已排队/.test(document.querySelector('.pane[data-term="${leaderTerm}"] .dq-status')?.textContent || '')`, 'Agent 消息发送状态', 10000);
    ok(true, 'Agent 输入框第二次 Enter 正常发送');

    // --- quick command palette: IME Enter must not choose a command ---
    const qc = await api('POST', '/api/quick-commands', { scope: 'global', name: 'QC_IME', kind: 'shell', command: 'echo QC_IME_RAN', appendEnter: true, target: 'current', cwd: { kind: 'current' } });
    // The page caches the command list; refresh it through the settings page
    // (the same fetch) so a full-suite run sees the command created above.
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页（刷新常用命令缓存）');
    await ev(`(() => { const b = [...document.querySelectorAll('.settings-nav button')].find((x) => x.textContent.includes('常用命令')); b?.click(); })()`);
    await until(`!!document.querySelector('.qc-list')`, '常用命令设置分组', 10000);
    await sleep(500);
    await ev(`document.querySelector('.settings-back')?.click()`);
    await sleep(300);
    await ev(`document.querySelector('.toasts')?.replaceChildren()`);
    await focusShell();
    await ev(`window.loom.command('quickCommands')`);
    await until(`!!document.querySelector('.palette input') && [...document.querySelectorAll('.palette li[role="option"]')].some((li) => li.textContent.includes('QC_IME'))`, '常用命令面板列出命令', 10000);
    await ev(`document.querySelector('.palette input').focus()`);
    await imeStart(page, 'Q');
    await markedImeDown(page);
    ok(await ev(`!!document.querySelector('.palette')`), '组字中的 Enter 不选择常用命令');
    await imeCommit(page, 'QC_IME');
    const qcCycle = await imeCycleOn('.palette input', 'QC_IME');
    ok(qcCycle?.prevented, 'compositionend 后的无标记 redispatch Enter 被 IME 守卫吞掉');
    ok(await ev(`!!document.querySelector('.palette')`), 'redispatch 后面板仍然打开');
    ok(!(await ev(plain(shell.id))).includes('QC_IME_RAN'), '常用命令尚未执行');
    await nextFrame();
    await pressEnter('.palette input'); // the user's real Enter
    await until(`!document.querySelector('.palette')`, '第二次用户 Enter 才选择命令', 8000);
    await until(`(${plain(shell.id)}).includes('QC_IME_RAN')`, '常用命令执行', 8000);
    ok(true, '第二次 Enter 正常执行常用命令');
    // Escape during a fresh composition also belongs to the IME.
    await ev(`window.loom.command('quickCommands')`);
    await until(`!!document.querySelector('.palette input')`, '再次打开常用命令面板', 8000);
    await ev(`document.querySelector('.palette input').focus()`);
    await imeStart(page, 'Q');
    await markedImeDown(page);
    await keyOn(page, 'Escape', 'Escape', 27);
    await sleep(150);
    ok(await ev(`!!document.querySelector('.palette')`), '组字中的 Escape 不关闭常用命令面板');
    await imeCommit(page, 'Q');
    await nextFrame();
    await keyOn(page, 'Escape', 'Escape', 27);
    await until(`!document.querySelector('.palette')`, '组字结束后 Escape 关闭面板', 8000);
    // Tab and command chords during a fresh composition: no shortcut, no text loss.
    await ev(`window.loom.command('quickCommands')`);
    await until(`!!document.querySelector('.palette input')`, '第三次打开常用命令面板', 8000);
    await ev(`document.querySelector('.palette input').focus()`);
    await imeStart(page, 'TABTEST');
    const palettesBefore = await ev(`document.querySelectorAll('.backdrop .palette').length`);
    await keyOn(page, 'k', 'KeyK', 75, 2); // Ctrl+K (non-Mac Mod): command shortcut must not fire while composing
    await sleep(150);
    ok((await ev(`document.querySelectorAll('.backdrop .palette').length`)) === palettesBefore, '组字中的快捷键不额外打开命令面板');
    await keyOn(page, 'Tab', 'Tab', 9);
    await sleep(150);
    ok((await ev(`document.querySelector('.palette input')?.value || ''`)).includes('TABTEST'), '组字中的 Tab 不丢字');
    ok(await ev(`document.activeElement === document.querySelector('.palette input')`), '组字中的 Tab 不把焦点移出输入框');
    await imeCommit(page, 'TABTEST');
    await ev(`document.querySelector('.backdrop')?.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))`);
    await sleep(200);
    await api('DELETE', '/api/quick-commands/' + qc.id);

    // --- terminal search input: composition Enter/Escape and Ctrl+T focus rules ---
    await focusShell();
    await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(shell.id)}); const o = p.searchAddon.findNext.bind(p.searchAddon); window.__searchNext = 0; p.searchAddon.findNext = (...a) => { window.__searchNext += 1; return o(...a); }; })()`);
    await ev(`window.loom.command('terminalSearch')`);
    await until(`!!document.querySelector('.term-search input.ts-input')`, '终端搜索框');
    await ev(`document.querySelector('.term-search input.ts-input').focus()`);
    await ev(`(() => { const i = document.querySelector('.term-search input.ts-input'); i.value = 'NEEDLE'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
    await sleep(200);
    await imeStart(page, 'PA');
    await markedImeDown(page);
    ok(await ev(`!!document.querySelector('.term-search')`), '搜索框组字 Enter 不关闭搜索');
    await imeCommit(page, 'PA');
    const searchCalls = await ev(`window.__searchNext`);
    const searchCycle = await imeCycleOn('.term-search input.ts-input', 'PA', { input: false });
    ok(searchCycle?.prevented, '搜索框无标记 redispatch Enter 被吞掉');
    ok((await ev(`window.__searchNext`)) === searchCalls, 'redispatch 不触发“下一个结果”');
    ok(await ev(`!!document.querySelector('.term-search')`), '搜索框无标记 redispatch 不关闭搜索');
    await nextFrame();
    await pressEnter('.term-search input.ts-input');
    await until(`window.__searchNext > ${searchCalls}`, '用户的 Enter 正常触发搜索', 5000);
    // Non-Mac: plain Ctrl+T goes to a terminal, but from an input it is a command.
    const beforeShortcut = (await terminalIds()).length;
    await focusShell();
    await keyOn(page, 't', 'KeyT', 84, 2); // Ctrl+T in terminal
    await sleep(500);
    ok((await terminalIds()).length === beforeShortcut, '终端内普通 Ctrl+T 留给 shell，不新建终端');
    await ev(`document.querySelector('.term-search input.ts-input').focus()`);
    await keyOn(page, 't', 'KeyT', 84, 2); // Ctrl+T in input
    await until(`(async () => (await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json()).length > ${beforeShortcut})()`, '输入框内 Ctrl+T 新建终端', 10000);
    ok(true, '输入框内 Ctrl+T 触发新建终端（非 Mac 映射）');
    // Fresh composition: Escape belongs to the IME, then closes after it ends.
    await ev(`document.querySelector('.term-search input.ts-input')?.focus()`);
    await imeStart(page, 'PA');
    await markedImeDown(page);
    await keyOn(page, 'Escape', 'Escape', 27);
    await sleep(150);
    ok(await ev(`!!document.querySelector('.term-search')`), '搜索框组字 Escape 不关闭搜索');
    await imeCommit(page, '');
    await ev(`document.querySelector('.term-search .ts-close')?.click()`);
    await until(`!document.querySelector('.term-search')`, '关闭终端搜索', 8000);

    // --- browser address: IME Enter must not navigate ---
    await ev(`window.loom.command('newBrowser')`);
    await until(`!!document.querySelector('.bw-pane input.bw-addr')`, '浏览器地址栏');
    await ev(`window.__opened = []; window.open = (u) => { window.__opened.push(u); return null; }`);
    await ev(`document.querySelector('.bw-pane input.bw-addr').focus()`);
    await imeStart(page, 'exam');
    await markedImeDown(page);
    ok((await ev(`window.__opened`)).length === 0, '地址栏组字 Enter 不导航');
    await imeCommit(page, 'https://example.com/');
    const addrCycle = await imeCycleOn('.bw-pane input.bw-addr', 'https://example.com/');
    ok(addrCycle?.prevented, '地址栏 compositionend 后的 redispatch 被吞掉');
    await sleep(300);
    ok((await ev(`window.__opened`)).length === 0, '地址栏 redispatch 不导航');
    await nextFrame();
    await pressEnter('.bw-pane input.bw-addr');
    await until(`window.__opened.length === 1`, '用户第二次 Enter 打开地址', 8000);
    ok((await ev(`window.__opened`))[0] === 'https://example.com/', '第二次 Enter 使用确定后的地址');

    // --- tab rename: IME confirm must not save ---
    const tabTitle = await ev(`__loom.term.tabOfPane('terminal:${shell.id}')?.title || ''`);
    await ev(`(() => { const t = __loom.term.tabOfPane('terminal:${shell.id}'); const el = [...document.querySelectorAll('.tab')].find((x) => x.dataset.tab === t.id); el.dispatchEvent(new MouseEvent('dblclick', { bubbles: true })); })()`);
    await until(`!!document.querySelector('.tab-rename')`, '标签重命名输入框', 8000);
    const tabCycle = await imeCycleOn('.tab-rename', '中文标签');
    ok(tabCycle?.prevented && tabCycle.connected, '标签重命名 redispatch Enter 被吞掉且不保存');
    await nextFrame();
    await pressEnter('.tab-rename');
    await until(`!document.querySelector('.tab-rename')`, '第二次 Enter 保存标签名', 8000);
    await until(`__loom.app.terms.get(${JSON.stringify(shell.id)})?.title === '中文标签'`, '标签名更新为中文', 8000);
    ok((await api('GET', `/api/terminals/${shell.id}`)).title === '中文标签', '标签名已保存到服务端');
    await shot('round5-ime-tab-rename-1280');

    // --- editor tab rename: IME carry must not finish the edit ---
    // The right panel defaults to files. Show the editor before acting on its
    // toolbar; hidden buttons may still belong to the previous workspace UI.
    await ev(`__loom.bus.emit('toggle-code', true)`);
    await until(`[...document.querySelectorAll('.code-tab')].some(b=>b.checkVisibility() && __loom.app.ui.editorTabs.tabs.some(t=>t.id===b.dataset.editorTab))`, '当前工作区的编辑器标签真实可见');
    const codeTabCount = await ev(`document.querySelectorAll('.code-tab').length`);
    if (codeTabCount) {
      await ev(`[...document.querySelectorAll('.code-tab')].find(b=>b.checkVisibility()).dispatchEvent(new MouseEvent('dblclick', { bubbles: true }))`);
      await until(`!!document.querySelector('.code-tab-rename')`, '编辑器标签重命名输入框', 8000);
      const editorCycle = await imeCycleOn('.code-tab-rename', '中文编辑器');
      ok(editorCycle?.prevented && editorCycle.connected, '编辑器标签 redispatch Enter 被吞掉且不保存');
      await nextFrame();
      await pressEnter('.code-tab-rename');
      await until(`!document.querySelector('.code-tab-rename')`, '第二次 Enter 保存编辑器标签', 8000);
      await until(`[...document.querySelectorAll('.code-tab')].some((x) => x.textContent.includes('中文编辑器'))`, '编辑器标签最终保存中文名（待未结束的指针按压释放并重绘）').catch(async e => {
        console.error('EDITOR_RENAME_DIAGNOSTIC', JSON.stringify(await ev(`({ui:__loom.app.ui.editorTabs,ctx:__loom.app.ui.ctx,tabs:[...document.querySelectorAll('.code-tab')].map(x=>({text:x.textContent,visible:x.checkVisibility()})),input:document.querySelector('.code-tab-rename')?.value})`))); throw e;
      });
      ok(true, '编辑器标签最终保存中文名');
    } else {
      console.log('  · fixture 没有编辑器标签，编辑器标签 IME 分支由同一 ime 守卫覆盖');
    }

    // --- sidebar workspace rename: same IME carry (menu only; no double-click) ---
    await ev(`(() => { const el = document.querySelector('.ws-row[data-ws="${ws.id}"]'); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 40, clientY: 200 })); })()`);
    await until(`!!document.querySelector('.menu')`, '工作区菜单', 8000);
    await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.includes('重命名工作区…'))?.click()`);
    await until(`!!document.querySelector('.ws-rename')`, '工作区重命名输入框', 8000);
    const wsCycle = await imeCycleOn('.ws-rename', '中文工作区');
    ok(wsCycle?.prevented && wsCycle.connected, '工作区重命名 redispatch Enter 被吞掉且不保存');
    await nextFrame();
    await pressEnter('.ws-rename');
    await until(`!document.querySelector('.ws-rename')`, '第二次 Enter 保存工作区名', 8000);
    await until(`document.querySelector('.ws-row[data-ws="${ws.id}"]')?.textContent.includes('中文工作区')`, '工作区名更新', 8000);
    ok(true, '工作区重命名最终保存中文名');

    // --- modal forms (notification target / new project): IME keys do not submit/close ---
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页');
    await ev(`(() => { const b = [...document.querySelectorAll('.settings-nav button')].find((x) => x.textContent.includes('通知')); b?.click(); })()`);
    await until(`[...document.querySelectorAll('.nw-head button')].some((b) => b.textContent.includes('新建通知目标'))`, '通知设置', 10000);
    await ev(`[...document.querySelectorAll('.nw-head button')].find((b) => b.textContent.includes('新建通知目标'))?.click()`);
    await until(`!!document.querySelector('.nw-dialog input[aria-label="名称"]')`, '通知目标对话框');
    await ev(`document.querySelector('.nw-dialog input[aria-label="名称"]').focus()`);
    await imeStart(page, '通知目标');
    await markedImeDown(page);
    ok(await ev(`!!document.querySelector('.nw-dialog')`), '通知目标表单组字 Enter 不提交');
    await imeCommit(page, '通知目标A');
    const nwCycle = await imeCycleOn('.nw-dialog input[aria-label="名称"]', '通知目标A');
    ok(nwCycle?.prevented, '通知目标表单 redispatch Enter 被吞掉');
    await sleep(150);
    ok(await ev(`!!document.querySelector('.nw-dialog')`), '通知目标表单 redispatch 后仍未提交');
    await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '取消')?.click()`);
    await until(`!document.querySelector('.nw-dialog')`, '关闭通知目标对话框');
    await ev(`document.querySelector('.settings-back')?.click()`);
    await sleep(300);
    await ev(`window.loom.command('newProject')`);
    await until(`!!document.querySelector('#np-name')`, '新建项目对话框');
    await ev(`document.querySelector('#np-name').focus()`);
    await imeStart(page, '项目');
    await markedImeDown(page);
    await imeCommit(page, '项目A');
    const npCycle = await imeCycleOn('#np-name', '项目A');
    ok(npCycle?.prevented, '新建项目表单 redispatch Enter 被吞掉');
    await sleep(150);
    ok(await ev(`!!document.querySelector('#np-name')`), '新建项目表单 redispatch 后仍未提交');
    await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '取消')?.click()`);
    await until(`!document.querySelector('#np-name')`, '关闭新建项目对话框');

    // --- worktree setup dialog: composition Escape must not close it ---
    await ev(`window.loom.command('worktreeSetup')`);
    let wtOpen = false;
    for (let i = 0; i < 40 && !wtOpen; i++) { wtOpen = await ev(`!!document.querySelector('.wt-setup')`); if (!wtOpen) await sleep(100); }
    if (wtOpen) {
      await ev(`document.querySelector('.wt-setup textarea, .wt-setup input')?.focus()`);
      await imeStart(page, '初始化');
      await keyOn(page, 'Escape', 'Escape', 27); // IME owns Escape while composing
      await sleep(150);
      ok(await ev(`!!document.querySelector('.wt-setup')`), '工作树初始化对话框组字 Escape 不关闭');
      await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '取消')?.click()`);
      await until(`!document.querySelector('.wt-setup')`, '关闭工作树初始化对话框');
    } else {
      console.log('  · 当前 fixture 没有工作树初始化入口，跳过该对话框（与通知/新建项目共用 modal IME 守卫）');
    }

    // --- Mac mapping on a fresh page: Cmd+K / Cmd+T work from a terminal ---
    await ensurePageB();
    await pageB.send('Emulation.setUserAgentOverride', { userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15', platform: 'MacIntel', acceptLanguage: 'zh-CN' });
    const macLoaded = new Promise((resolve) => pageB.on('Page.loadEventFired', resolve));
    await pageB.send('Page.reload');
    await macLoaded;
    await untilB(`document.documentElement.dataset.ready === '1' && !!window.__loom`, 'Mac 平台页面就绪', 30000);
    ok(await evB(`__loom.isMac === true`), '页面按 MacIntel 识别为 Mac 快捷键');
    await resizeB(900, 760);
    await evB(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await sleep(300);
    const beforeMac = (await terminalIds()).length;
    await keyOn(pageB, 't', 'KeyT', 84, 4); // Cmd+T
    await until(`(async () => (await (await fetch('/api/terminals?ws=${encodeURIComponent(ws.id)}', { headers: ${JSON.stringify(AUTH)} })).json()).length > ${beforeMac})()`, 'Mac Cmd+T 新建终端', 10000);
    ok(true, 'Mac 映射：终端内 Cmd+T 仍然新建终端');
    await keyOn(pageB, 'k', 'KeyK', 75, 4); // Cmd+K
    await untilB(`!!document.querySelector('.palette')`, 'Mac Cmd+K 打开命令面板', 8000);
    ok(true, 'Mac 映射：Cmd+K 从终端打开命令面板');
    await evB(`document.querySelector('.backdrop .palette') && [...document.querySelectorAll('.backdrop')].at(-1)?.remove()`);
    await sleep(300);
    ok(errors.length === 0, 'IME/键盘/剪贴板流程没有未捕获异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  }

  ok(errors.length === 0, '整个流程没有未捕获异常/console error' + (errors.length ? '：' + errors.join(' | ') : ''));
  console.log(`\nbughunt web e2e passed: ${checks.length} checks, screenshots in ${SHOTS}`);
} catch (e) {
  console.error('FAILED:', e.stack || e);
  process.exitCode = 1;
} finally {
  const owned = recordOwned(env);
  try { await chrome?.close?.(); } catch { /* scratch */ }
  await faultProxy?.close();
  try { run('stop'); } catch { /* already stopped */ }
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5 });
}
