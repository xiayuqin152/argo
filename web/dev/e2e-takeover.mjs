#!/usr/bin/env node
// FT81-01 end to end against a real loomd + ptyd (not the mock): a claude
// typed by hand into a plain terminal, its session bound by --session-id, is
// handed to Argo from the pane head's 「未托管」 tag.
//   - the one-time hint toast offers 「转为托管」 (setting default on)
//   - the tag's menu: 「交给 Argo 托管（在这里续接这个会话）」, a confirmation
//   - loomd types /exit (then Enter), the CLI exits, the same session resumes
//     as a managed Agent in the same tab and split position; the old shell
//     terminal is gone
//   - a claude without a bound session gets the disabled 「没认出它的会话」 entry
//
//   node web/dev/e2e-takeover.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-takeover');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-takeover-'));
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
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
  SHELL: '/bin/false',
});
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// A Claude Code stand-in: draws its prompt "❯ " (cursor after it), logs its
// raw input and exits on "/exit" + Enter, as Claude Code 2.1.289 does
// (measured, cli_more r8). Its argv goes first into the log.
const LOG = path.join(base, 'claude-in.log');
fs.writeFileSync(path.join(BIN, 'claude'), `#!/usr/bin/python3
import os, sys, tty
if sys.argv[1:] == ['--version']:
    print('2.1.289 (Claude Code)'); sys.exit(0)
log = open(${JSON.stringify(LOG)}, 'a')
log.write('ARGV ' + ' '.join(sys.argv[1:]) + '\\n'); log.flush()
tty.setraw(0)
# Real shells with integration mark the running command (OSC 133 E;<cmd> then C);
# ptyd learns lastCommand from it and adopt's typedProfile resolves the CLI that
# way (bd6101a13 no longer guesses an engine's CLI). The stand-in emits the same
# marks a shell would for the claude command it is running.
sys.stdout.write('\\x1b]133;E;claude\\x07\\x1b]133;C\\x07')
sys.stdout.write('\\x1b[2J\\x1b[Hready\\r\\n❯ '); sys.stdout.flush()
seen = ''
while True:
    b = os.read(0, 4096)
    if not b: break
    s = b.decode('utf-8', 'replace')
    log.write(s); log.flush()
    seen += s
    if seen.endswith('/exit\\r'): sys.exit(0)
`, { mode: 0o755 });
// The hand-typed CLI must be a configured profile: since bd6101a13 a takeover
// resume never guesses an engine's CLI. typedProfile matches the typed command
// to a profile; with a single claude profile the origin fallback
// (originProfile: the engine's one configured CLI) also resolves the mycc
// wrapper, whose own step keeps running after the inner claude exits (BG133).
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'Claude Code', engine: 'claude', command: 'claude' },
] }), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });
const SID = '6a0c6a7e-4444-4000-8000-000000000004';
const tdir = path.join(HOME, '.claude', 'projects', proj.replace(/[^A-Za-z0-9]/g, '-'));
fs.mkdirSync(tdir, { recursive: true });
const SID2 = '6a0c6a7e-4444-4000-8000-000000000005'; // run by a wrapper (BG133-02)
for (const id of [SID, SID2]) {
  fs.writeFileSync(path.join(tdir, id + '.jsonl'),
    JSON.stringify({ type: 'user', sessionId: id, cwd: proj, timestamp: '2026-11-06T09:00:00Z', message: { role: 'user', content: '排查登录失败' } }) + '\n' +
    JSON.stringify({ type: 'assistant', sessionId: id, cwd: proj, timestamp: '2026-11-06T09:00:01Z', message: { role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '好' }] } }) + '\n');
}
// A wrapper whose next step runs after its claude exits.
fs.writeFileSync(path.join(BIN, 'mycc'), `#!/bin/sh\nclaude --session-id ${SID2}\necho WRAPPER-NEXT-STEP\nsleep 60\n`, { mode: 0o755 });

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null;
let failed = null;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw Object.assign(new Error(`${method} ${p}: ${res.status} ${t}`), { status: res.status });
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'takeover', [proj]);
  const CTX = 'root:' + proj;

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  async function until(js, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  let step = 0;
  const shot = async (name) => {
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
    console.log('  📷', file);
  };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到测试工作区');

  // Two panes in one tab: the hand-typed claude on the right of a shell.
  const left = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, context: CTX, command: ['/bin/sh'] });
  await ev(`void __loom.term.addTab(${JSON.stringify(left)}, ${JSON.stringify(CTX)})`);
  const handInfo = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, context: CTX, command: ['/bin/sh'] });
  const hand = handInfo.id;
  await ev(`void __loom.term.adoptTerminal(${JSON.stringify(handInfo)}, { nextTo: ${JSON.stringify(left.id)} })`);
  const treeOf = (id) => `JSON.stringify(__loom.term.tabOfPane(__loom.term.allPanes().find(p => p.id === ${JSON.stringify(id)})?.key)?.tree)`;
  const tabBefore = await ev(treeOf(hand));
  ok(tabBefore && tabBefore.includes(left.id) && tabBefore.includes(hand), `同一标签两个窗格：${tabBefore}`);

  await sleep(300);
  await api('POST', `/api/terminals/${hand}/input`, { data: `claude --session-id ${SID}\r` });
  for (let i = 0; i < 100 && !(await api('GET', `/api/terminals/${hand}`)).unmanaged?.session; i++) await sleep(100);
  await ev(`__loom.term.allPanes().find(p => p.id === ${JSON.stringify(hand)})?.refreshCwd()`);
  const tagSel = `__loom.term.allPanes().find(p => p.id === ${JSON.stringify(hand)})?.tagEl`;
  await until(`${tagSel}?.textContent.includes('未托管') && ${tagSel}.getAttribute('role') === 'button'`, '窗格头「未托管」可点');
  await until(`[...document.querySelectorAll('.toast')].some(t => t.textContent.includes('可以交给 Argo 托管') && t.textContent.includes('转为托管'))`, '一次性提示可转托管');
  ok(true, '认出手敲的 claude 后提示一次「转为托管」');
  await shot('hint-1280');

  // The split pane is narrower than 420 px: the tag gives way (pane-head
  // CSS), the 「会话操作」 button carries the same entry.
  const paneSel = `__loom.term.allPanes().find(p => p.id === ${JSON.stringify(hand)})`;
  ok(await ev(`getComputedStyle(${tagSel}).display === 'none' && !${paneSel}.moreBtn.hidden && ${paneSel}.moreBtn.getBoundingClientRect().width > 0`), '窄窗格隐藏标签，「会话操作」按钮可见');
  await ev(`${paneSel}.moreBtn.click()`);
  await until(`document.querySelector('.menu')?.textContent.includes('交给 Argo 托管（在这里续接这个会话）')`, '菜单项');
  const menuAt = await ev(`(() => { const m = document.querySelector('.menu').getBoundingClientRect(), b = ${paneSel}.moreBtn.getBoundingClientRect(); return { m: [m.left, m.top], b: [b.left, b.bottom] }; })()`);
  ok(menuAt.m[1] >= menuAt.b[1], `菜单在按钮下方：${JSON.stringify(menuAt)}`);
  await shot('menu-1280');
  await ev(`[...document.querySelectorAll('.menu button')].find(b => b.textContent.includes('交给 Argo 托管')).click()`);
  await until(`document.querySelector('.dialog')?.textContent.includes('/exit')`, '确认框说明 /exit');
  ok(await ev(`document.querySelector('.dialog').textContent.includes('不会强制结束') && document.querySelector('.dialog').textContent.includes('不沿用你手敲时的权限参数')`), '确认框说明不会强制结束、托管后的权限');
  await shot('confirm-1280');
  await ev(`[...document.querySelectorAll('.dialog button')].find(b => b.textContent.trim() === '转为托管').click()`);

  const adopted = await until(`(() => { const p = __loom.term.allPanes().find(p => p.agent && p.agent.engine === 'claude'); return p ? p.id : null; })()`, '原位换成托管 Agent', 20000);
  ok(adopted !== hand, '新终端是托管 Agent');
  const view = await api('GET', `/api/terminals/${adopted}`);
  ok(view.agent?.session === SID, `续接同一个会话：${JSON.stringify(view.agent)}`);
  const tabAfter = await ev(treeOf(adopted));
  ok(tabAfter === tabBefore.replace(hand, adopted), `同一标签、同一位置：${tabAfter}`);
  ok(!(await ev(`__loom.term.allPanes().some(p => p.id === ${JSON.stringify(hand)})`)), '旧窗格已移除');
  ok(!(await ev(`[...document.querySelectorAll('.toast')].some(t => t.textContent.includes('可以交给 Argo 托管'))`)), '转托管后提示收起');
  let gone = false;
  for (let i = 0; i < 50 && !gone; i++) { try { await api('GET', `/api/terminals/${hand}`); await sleep(100); } catch (e) { gone = e.status === 404; } }
  ok(gone, '旧 shell 终端已结束');
  const log = fs.readFileSync(LOG, 'utf8');
  ok(log.includes(`ARGV --session-id ${SID}\n/exit\r`), `手敲的 claude 只收到 /exit 和回车：${JSON.stringify(log.slice(0, 200))}`);
  ok(log.includes('--resume ' + SID), '托管的 claude 以 --resume 续接');
  await shot('adopted-1280');

  // BG133-02: under a wrapper the old terminal keeps running its next step:
  // it is not ended, it moves to a tab of its own.
  const wrapped = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, context: CTX, command: ['/bin/sh'] });
  await ev(`void __loom.term.addTab(${JSON.stringify(wrapped)}, ${JSON.stringify(CTX)})`);
  await sleep(300);
  await api('POST', `/api/terminals/${wrapped.id}/input`, { data: 'mycc\r' });
  for (let i = 0; i < 100 && !(await api('GET', `/api/terminals/${wrapped.id}`)).unmanaged?.session; i++) await sleep(100);
  await ev(`__loom.term.allPanes().find(p => p.id === ${JSON.stringify(wrapped.id)})?.refreshCwd()`);
  const wrappedTag = `__loom.term.allPanes().find(p => p.id === ${JSON.stringify(wrapped.id)})?.tagEl`;
  await until(`${wrappedTag}?.getAttribute('role') === 'button'`, '包装脚本里的 claude 被认出');
  await ev(`${wrappedTag}.click()`);
  await until(`document.querySelector('.menu')?.textContent.includes('交给 Argo 托管')`, '包装脚本：菜单项');
  await ev(`[...document.querySelectorAll('.menu button')].find(b => b.textContent.includes('交给 Argo 托管')).click()`);
  await until(`document.querySelector('.dialog')?.textContent.includes('/exit')`, '包装脚本：确认框');
  await ev(`[...document.querySelectorAll('.dialog button')].find(b => b.textContent.trim() === '转为托管').click()`);
  await until(`__loom.term.allPanes().some(p => p.agent?.session === ${JSON.stringify(SID2)})`, '包装脚本：续接为托管 Agent', 20000);
  await until(`[...document.querySelectorAll('.toast')].some(t => t.textContent.includes('原终端里还有程序在运行，未关闭'))`, '提示原终端未关闭');
  await sleep(1000);
  const kept = await api('GET', `/api/terminals/${wrapped.id}`);
  const keptTab = await ev(`(() => { const p = __loom.term.allPanes().find(p => p.id === ${JSON.stringify(wrapped.id)}); const t = p && __loom.term.tabOfPane(p.key); return t ? __loom.term.leafKeysOf(t).length : 0; })()`);
  ok(kept.alive && keptTab === 1, `包装脚本的终端仍在运行，独占一个标签：${JSON.stringify({ alive: kept.alive, keptTab })}`);

  // Without a bound session the entry says why and does nothing.
  const bare = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, context: CTX, command: ['/bin/sh'] });
  await ev(`void __loom.term.addTab(${JSON.stringify(bare)}, ${JSON.stringify(CTX)})`);
  await sleep(300);
  await api('POST', `/api/terminals/${bare.id}/input`, { data: 'claude\r' });
  for (let i = 0; i < 100 && !(await api('GET', `/api/terminals/${bare.id}`)).unmanaged; i++) await sleep(100);
  await ev(`__loom.term.allPanes().find(p => p.id === ${JSON.stringify(bare.id)})?.refreshCwd()`);
  const bareTag = `__loom.term.allPanes().find(p => p.id === ${JSON.stringify(bare.id)})?.tagEl`;
  await until(`${bareTag}?.getAttribute('role') === 'button'`, '无会话的「未托管」也可点');
  ok(await ev(`getComputedStyle(${bareTag}).display !== 'none' && ${bareTag}.getBoundingClientRect().width > 0`), '宽窗格显示「未托管」标签');
  await ev(`${bareTag}.click()`);
  await until(`[...document.querySelectorAll('.menu [aria-disabled="true"]')].some(b => b.textContent.includes('没认出它的会话，无法转托管'))`, '无会话时菜单项不可用');
  ok(true, '没认出会话时给出原因，不可点');
  await shot('no-session-1280');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo）通过');
