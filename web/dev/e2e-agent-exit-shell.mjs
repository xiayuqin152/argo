#!/usr/bin/env node
// Real loomd + ptyd + Chromium: /exit in a managed Agent returns the same tab
// to a shell, preserving its output and the exited Agent card.
//   node web/dev/e2e-agent-exit-shell.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/loom-agent-exit-shell');
const KEEP = argv.includes('--keep');
const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-agent-exit-shell-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => path.isAbsolute(d) ? d : path.join(base, d))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN) });
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
fs.writeFileSync(path.join(BIN, 'fake-cc'), `#!/bin/sh
printf 'FAKE-CLI-READY\\n'
printf 'Resume this session with: fake-cc --resume 123\\n'
read line
[ "$line" = /exit ] && exit 0
exit 9
`, { mode: 0o755 });
// A Claude-engine fake for the restart step: --resume starts a resumed session.
fs.writeFileSync(path.join(BIN, 'fake-resume'), `#!/bin/sh
case " $* " in *" --resume "*) echo RESUMED-SESSION; exec sleep 60;; esac
printf 'FAKE-RESUME-READY\\n'
read line
exit 0
`, { mode: 0o755 });
const CLAUDE_HOME = path.join(base, 'claude-home');
fs.mkdirSync(CLAUDE_HOME, { recursive: true, mode: 0o700 });
env.CLAUDE_CONFIG_DIR = CLAUDE_HOME;
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake', engine: 'other', command: 'fake-cc' }, { name: 'Fake Claude', engine: 'claude', command: 'fake-resume' }],
}), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });

let chrome = null;
let page = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function waitFor(fn, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    last = await fn();
    if (last) return last;
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'exit-shell', [proj]);
  const CTX = 'root:' + proj;
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'Fake', context: CTX, cols: 100, rows: 30 });

  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  const until = (js, msg, timeout = 15000) => waitFor(async () => { try { return await ev(js); } catch { return false; } }, msg, timeout);
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到测试工作区');
  await ev(`void __loom.term.addTab(${JSON.stringify(agent)}, ${JSON.stringify(CTX)})`);
  const pane = `document.querySelector('.pane[data-term="${agent.id}"]')`;
  const termText = () => ev(`(() => { const p = __loom.term.allPanes().find(p => p.id === ${JSON.stringify(agent.id)}); const b = p?.term?.buffer?.active; if (!b) return ''; const lines = []; for (let i = 0; i < b.length; i++) lines.push(b.getLine(i)?.translateToString(true) || ''); return lines.join('\\n'); })()`);
  await until(`!!${pane}?.querySelector('.xterm-helper-textarea')`, 'Agent 标签与 xterm 已打开');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
  await waitFor(async () => (await api('GET', `/api/terminals/search?ws=${ws.id}&id=${agent.id}&q=FAKE-CLI-READY`)).terminals.some((t) => t.id === agent.id), 'CLI 已就绪');
  await ev(`${pane}.querySelector('.xterm-helper-textarea').focus()`);
  await page.send('Input.insertText', { text: '/exit' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 });
  await waitFor(async () => { const t = await api('GET', `/api/terminals/${agent.id}`); return t.alive && !t.agent ? t : null; }, '同一终端已转为 shell');
  await until(`__loom.term.allPanes().some(p => p.id === ${JSON.stringify(agent.id)} && p.info.alive && !p.agent)`, '页面中的同一 pane 不再是 Agent');
  await until(`!${pane}.querySelector('.agent-rail')`, 'Agent 用户消息 rail 已移除');
  await ev(`${pane}.querySelector('.xterm-helper-textarea').focus()`);
  await page.send('Input.insertText', { text: 'echo PAGE-SHELL-$((20+22))' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 });
  await waitFor(async () => (await termText()).includes('PAGE-SHELL-42'), '同一标签执行 shell 命令');
  ok((await termText()).includes('FAKE-CLI-READY'), '原 CLI 输出仍在滚动历史中');
  const cards = await api('GET', `/api/agents?ws=${ws.id}`);
  ok(cards.some((a) => a.run === agent.agent.run && a.terminal === agent.id && a.exitCode === 0 && a.endReason === 'exit'), '退出卡片仍记录 exit/0 和同一终端');
  await until(`__loom.app.agents.get(${JSON.stringify(agent.agent.run)})?.exitCode === 0`, '侧栏卡片同步退出码');
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, 'agent-exit-shell.png'), Buffer.from(shot.data, 'base64'));

  // Restarting a Claude Agent whose CLI already exited: the shell left in its
  // tab stays where it is, and the resumed Agent opens in a new tab.
  const cc = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'Fake Claude', context: CTX, cols: 100, rows: 30 });
  await ev(`void __loom.term.addTab(${JSON.stringify(cc)}, ${JSON.stringify(CTX)})`);
  await waitFor(async () => (await api('GET', `/api/terminals/search?ws=${ws.id}&id=${cc.id}&q=FAKE-RESUME-READY`)).terminals.some((t) => t.id === cc.id), 'Claude 类 CLI 已就绪');
  const manifest = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', cc.agent.run, 'manifest.json'), 'utf8'));
  ok(!!manifest.root_session_id, '托管 Claude 有原生会话 id');
  const projDir = proj.replace(/[^0-9A-Za-z]/g, '-');
  fs.mkdirSync(path.join(CLAUDE_HOME, 'projects', projDir), { recursive: true });
  fs.writeFileSync(path.join(CLAUDE_HOME, 'projects', projDir, manifest.root_session_id + '.jsonl'), JSON.stringify({ type: 'user', cwd: proj }) + '\n');
  await api('POST', `/api/terminals/${cc.id}/input`, { data: '\n' });
  await waitFor(async () => { const t = await api('GET', `/api/terminals/${cc.id}`); return t.alive && !t.agent ? t : null; }, 'Claude 终端已转为 shell');
  await until(`__loom.term.allPanes().some(p => p.id === ${JSON.stringify(cc.id)} && !p.agent)`, '页面中 Claude 的 pane 已是 shell');
  await until(`__loom.app.agents.get(${JSON.stringify(cc.agent.run)})?.terminal === ${JSON.stringify(cc.id)}`, '侧栏卡片仍指向这个终端');
  const restarted = await ev(`(async () => { const { restartAgent } = await import('/js/restart.js'); return restartAgent(__loom.app.agents.get(${JSON.stringify(cc.agent.run)})); })()`);
  ok(restarted !== null, '页面接受重启请求');
  const fresh = await waitFor(async () => (await api('GET', `/api/agents?ws=${ws.id}`)).find((a) => a.run === cc.agent.run && a.terminal && a.terminal !== cc.id), '重启后的 Agent 有新终端');
  await until(`__loom.term.allPanes().some(p => p.id === ${JSON.stringify(fresh.terminal)})`, '重启后的 Agent 在页面上打开');
  ok(await ev(`__loom.term.allPanes().some(p => p.id === ${JSON.stringify(cc.id)} && p.info.alive)`), '退出后留下的 shell 仍在原来的标签里');
  const kept = await api('GET', `/api/terminals/${cc.id}`);
  ok(kept.alive && !kept.agent, 'shell 进程仍在、不再是 Agent');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  if (page) {
    try {
      console.error('页面终端：', await page.evaluate(`__loom.term.allPanes().map(p => { const b = p.term?.buffer?.active, lines = []; if (b) for (let i = 0; i < b.length; i++) lines.push(b.getLine(i)?.translateToString(true) || ''); return { id: p.id, text: lines.join('\\n') }; })`));
      const shot = await page.send('Page.captureScreenshot', { format: 'png' });
      fs.writeFileSync(path.join(SHOTS, 'failure.png'), Buffer.from(shot.data, 'base64'));
    } catch { /* the original failure is authoritative */ }
  }
} finally {
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（Agent /exit 后同标签返回 shell）通过');
