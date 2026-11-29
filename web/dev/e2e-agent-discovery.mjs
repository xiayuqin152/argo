#!/usr/bin/env node
// End-to-end check of the v1.21 revision against a real loomd + ptyd (not the
// mock): a private PATH with a fake public `opencode` and a custom wrapper
// around `claude`.
//   - GET /api/agents/profiles lists both with the right source (PATH/wrapper)
//   - the ＋ menu shows both with compact source labels
//   - launching opencode from ＋ makes an Agent run (cli_more 缺口 6) whose
//     OSC 9 turns the card into waiting, a sidebar/statusbar prompt and an
//     /api/attention entry; typed by hand it is an unmanaged Agent whose OSC 9
//     becomes one terminalSignal to the shell
//   - 设置 → Agent CLI: 备用模型 only on the wrapper's row, saved to config.json
// Screenshots at 1280 and 900 px width go to --shots.
//
//   node web/dev/e2e-agent-discovery.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const SIGNAL_FIXTURE = JSON.parse(fs.readFileSync(new URL('../../mac/Tests/LoomKitTests/Fixtures/terminal-signal.json', import.meta.url), 'utf8'));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-agent-discovery');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-agent-discovery-'));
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
  // Alias discovery must not read the developer's rc files in this test.
  SHELL: '/bin/false',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// A public other-engine CLI: emits one OSC 9 notification, then stays alive.
fs.writeFileSync(path.join(BIN, 'opencode'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "opencode 1.2.0"; exit 0; fi
echo OPENCODE-READY
sleep 1
printf '\\033]9;need your input\\007'
while :; do sleep 1; done
`, { mode: 0o755 });
// The official CLI is a shell script here (never probed): a wrapper around it
// is recognised only by reading the wrapper's content.
fs.writeFileSync(path.join(BIN, 'claude'), `#!/bin/sh
echo "2.1.0 (Claude Code)"
exec sleep 60
`, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'myagent'), `#!/bin/sh
exec claude "$@"
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'codex-alt', engine: 'codex', command: 'codex-alt', native_home: path.join(HOME, '.codex-alt') },
] }), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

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
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'discovery', [proj]);
  const CTX = 'root:' + proj;

  // Detection refreshes in the background; wait for both sources.
  let profiles = [];
  for (let i = 0; i < 200; i++) {
    profiles = await api('GET', '/api/agents/profiles');
    if (profiles.some((p) => p.command === 'opencode') && profiles.some((p) => p.command === 'myagent')) break;
    await sleep(50);
  }
  const opencode = profiles.find((p) => p.command === 'opencode');
  const wrapper = profiles.find((p) => p.command === 'myagent');
  ok(opencode && opencode.name === 'OpenCode' && opencode.source === 'path' && opencode.available, `PATH 发现公开 CLI：${JSON.stringify(opencode)}`);
  ok(wrapper && wrapper.name === 'myagent' && wrapper.source === 'wrapper' && wrapper.engine === 'claude' && wrapper.available, `包装发现自定义命令：${JSON.stringify(wrapper)}`);
  const alt = profiles.find((p) => p.command === 'codex-alt');
  ok(wrapper.sessionHome === path.join(HOME, '.claude') && wrapper.sessionHomeSource === 'default', 'wrapper API 返回引擎默认会话目录');
  ok(alt?.sessionHome === path.join(HOME, '.codex-alt') && alt.sessionHomeSource === 'declared', 'codex-alt API 返回已声明会话目录');
  ok(opencode.sessionHome === '' && opencode.sessionHomeSource === '', 'other 引擎没有默认会话目录');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.__posts = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } }; }` });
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
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到测试工作区');

  // ＋ menu: both discovered CLIs with their source labels.
  await ev(`__loom.term.openAddMenu()`);
  // The menu paints from the cached catalog first and refreshes in the
  // background (W2); wait for the real Agent rows, not the loading row.
  await until(`(() => { const m = document.querySelector('.menu'); return !!m && !m.textContent.includes('正在读取 Agent 列表'); })()`, '＋ 菜单读取完成');
  // OR-007: where a CLI was found is in the row's hover title, not its text.
  const menuRows = await ev(`[...document.querySelectorAll('.menu [title]')].map(e => ({ text: e.textContent, title: e.title }))`);
  const row = (name) => menuRows.find((r) => r.text.includes(name)) || { title: '' };
  ok(row('OpenCode').title.includes('PATH'), `＋ 菜单列出 OpenCode 并标 PATH：${JSON.stringify(row('OpenCode'))}`);
  ok(row('myagent').title.includes('包装'), `＋ 菜单列出自定义包装并标「包装」：${JSON.stringify(row('myagent'))}`);
  await shot('add-menu-1280');
  await ev(`__loom.term.closeAddMenu()`);

  // FT150-01: 设置 → Agent CLI → 备用模型, only on the Claude-engine row.
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!!document.getElementById('team-cli-h')`, '设置里有 Agent CLI 一节');
  const cliRow = (cmd) => `[...document.querySelectorAll('.cli-row')].find((r) => r.querySelector('.cmd')?.textContent === ${JSON.stringify(cmd)})`;
  await until(`!!${cliRow('myagent')} && !!${cliRow('opencode')} && !!${cliRow('codex-alt')}`, 'Agent CLI 列表画出');
  ok((await ev(`${cliRow('myagent')}.textContent`)).includes(`会话目录：${path.join(HOME, '.claude')}（默认）`), '设置显示 wrapper 的默认会话目录');
  ok((await ev(`${cliRow('codex-alt')}.textContent`)).includes(`会话目录：${path.join(HOME, '.codex-alt')}（已声明）`), '设置显示 codex-alt 的已声明目录');
  ok((await ev(`${cliRow('opencode')}.textContent`)).includes('会话目录：无法确定（请声明 native_home）'), 'other 引擎显示无法确定');
  ok((await ev(`document.querySelector('#team-cli-h').parentElement.textContent`)).includes('wrapper 把会话写到 ~/.my-claude，就填 ~/.my-claude'), '设置说明 wrapper 改写环境时填写 native_home');
  ok(await ev(`!${cliRow('opencode')}.querySelector('[aria-label$="的备用模型"]') && !!${cliRow('myagent')}.querySelector('[aria-label$="的备用模型"]')`), '只有 Claude 系行有「备用模型」');
  const saveFallback = async (text) => {
    await ev(`${cliRow('myagent')}.querySelector('[aria-label$="的备用模型"]').click()`);
    await until(`!!document.querySelector('.dialog input[aria-label="备用模型"]')`, '备用模型对话框打开');
    await ev(`(() => { const i = document.querySelector('.dialog input[aria-label="备用模型"]'); i.value = ${JSON.stringify(text)}; document.querySelector('.dialog footer .btn.primary').click(); })()`);
  };
  const configFallback = () => JSON.parse(fs.readFileSync(path.join(base, 'config', 'loom', 'config.json'), 'utf8')).profiles?.find((p) => p.command === 'myagent')?.fallback_models;
  await saveFallback('-x');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('未保存：备用模型无效'))`, '以 - 开头的名字被拒并提示');
  ok(configFallback() === undefined, '被拒的名字没有写进 config.json');
  await saveFallback('sonnet， haiku ');
  await until(`${cliRow('myagent')}?.textContent.includes('备用：sonnet, haiku')`, '行上显示已设的备用模型');
  ok(JSON.stringify(configFallback()) === '["sonnet","haiku"]', `config.json 记下 fallback_models：${JSON.stringify(configFallback())}`);
  await ev(`document.querySelector('.settings-nav .settings-tab[data-cat="agent"]').click()`);
  await ev(`document.getElementById('team-cli-h').scrollIntoView({ block: 'start' })`);
  await shot('fallback-model-1280');
  await ev(`document.querySelector('.settings-back')?.click()`);
  await until(`document.getElementById('settings').hidden`, '设置关闭');

  // W2: a later open paints from the last catalog without waiting for the
  // network. With /api/agents/profiles hanging, a menu built only after the
  // response would not appear at all.
  await ev(`(() => { window.__loomRealFetch = window.fetch; window.fetch = (u, o) => String(u).includes('/api/agents/profiles') ? new Promise(() => {}) : window.__loomRealFetch(u, o); })()`);
  // Do not await the returned promise: with the catalog request hanging, the
  // menu must already be painted, and openAddMenu's promise settles only after
  // its background refresh.
  await ev(`void __loom.term.openAddMenu()`);
  await until(`(() => { const m = document.querySelector('.menu'); return !!m && m.textContent.includes('OpenCode'); })()`, '缓存立即画出 ＋ 菜单', 2000);
  ok(true, '＋ 菜单用上一次的 profiles 立即画出（不等待网络）');
  await ev(`window.fetch = window.__loomRealFetch`);
  await ev(`__loom.term.closeAddMenu()`);

  // cli_more 缺口 6: the public other-engine CLI launched from ＋ is an Agent
  // run (card, drawer, review, fork source); its state is the generic one.
  // Focus moves to a shell tab so "you are already watching" does not apply.
  const launched = await ev(`(async () => {
    const info = await __loom.term.newAgent('OpenCode', ${JSON.stringify(proj)});
    return { id: info.id, run: info.agent?.run || '', engine: info.agent?.engine || '' };
  })()`);
  ok(launched.run && launched.engine === 'other', `＋ 启动的 OpenCode 是 Agent run：${JSON.stringify(launched)}`);
  await ev(`__loom.term.newTerminal(${JSON.stringify(proj)})`);
  let card = null;
  for (let i = 0; i < 200 && card?.state !== 'waiting'; i++) {
    card = (await api('GET', `/api/agents?ws=${encodeURIComponent(ws.id)}`)).find((a) => a.run === launched.run);
    if (card?.state !== 'waiting') await sleep(100);
  }
  ok(card?.state === 'waiting' && card.stateText === '等你回答' && card.terminal === launched.id, `OSC 9 → 卡片「等你回答」：${JSON.stringify(card && { state: card.state, stateText: card.stateText })}`);
  const attention = await api('GET', '/api/attention');
  ok((attention.agents || []).some((a) => a.run === launched.run && a.state === 'waiting'), '壳读取的 /api/attention 带上这个 run（系统通知由壳产生）');
  ok(await ev(`!document.querySelector('#statusbar [data-key="agents"]')`), '底栏不再显示全项目 Agent 统计入口');
  await until(`[...document.querySelectorAll('.agent-row:not(.unmanaged)')].some(r => r.getAttribute('aria-label')?.includes('等你回答'))`, '侧栏 Agent 行带上「等你回答」', 8000);
  ok(true, '侧栏 Agent 行标出「等你回答」');
  ok(await ev(`__loom.term.allPanes().some(p => p.id === ${JSON.stringify(launched.id)} && p.agent?.run === ${JSON.stringify(launched.run)} && !p.changeBtn.hidden)`), 'pane 头有「改动」（按 Agent 审阅）');

  // The same CLI typed by hand into a plain terminal is an unmanaged Agent;
  // its OSC 9 is reported to the shell as a terminal signal (D58, R4-3).
  // SHELL is /bin/false here (no rc files): the plain terminal runs sh.
  const hand = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, context: CTX, command: ['/bin/sh'] });
  await ev(`__loom.term.addTab(${JSON.stringify(hand)}, ${JSON.stringify(CTX)})`);
  ok(hand.id, '新开一个普通终端');
  await sleep(500);
  await api('POST', `/api/terminals/${hand.id}/input`, { data: 'opencode\r' });
  // Typed through the API, not xterm: the page learns of the CLI on its next
  // read of the terminal, which a keyboard Enter would have scheduled.
  for (let i = 0; i < 100 && !(await api('GET', `/api/terminals/${hand.id}`)).unmanaged; i++) await sleep(100);
  await ev(`__loom.term.allPanes().find(p => p.id === ${JSON.stringify(hand.id)})?.refreshCwd()`);
  await until(`__loom.term.unmanagedAgents().some(a => a.terminal === ${JSON.stringify(hand.id)})`, '手敲的 OpenCode 作为未托管 Agent 出现');
  await ev(`__loom.term.newTerminal(${JSON.stringify(proj)})`);
  await until(`__loom.term.unmanagedAgents().some(a => a.terminal === ${JSON.stringify(hand.id)} && a.state === 'waiting')`, 'OSC 9 → waiting', 20000);
  const view = await api('GET', `/api/terminals/${hand.id}`);
  ok(view.unmanaged?.state === 'waiting' && view.unmanaged?.attention === 5 && view.unmanaged?.name === 'OpenCode', `终端视图：${JSON.stringify(view.unmanaged)}`);
  ok(view.unmanaged?.stateText === '等你回答', '状态文案为「等你回答」');
  await until(`document.querySelector('.agent-row.unmanaged')?.getAttribute('aria-label')?.includes('等你回答')`, '侧栏未托管行带上「等你回答」', 8000);
  ok(true, '侧栏未托管行标出「等你回答」');
  await until(`(window.__posts || []).some(p => p.type === 'terminalSignal' && p.kind === 'waiting' && String(p.title).includes('OpenCode'))`, '终端信号已上报给壳', 10000);
  const signal = await ev(`(window.__posts || []).filter(p => p.type === 'terminalSignal')`);
  ok(signal.some((n) => n.kind === 'waiting' && n.title === 'OpenCode 在等你回答'), `终端信号内容：${JSON.stringify(signal)}`);
  // R4-3: the real page posts the same shape the shell's tests decode.
  const sample = SIGNAL_FIXTURE.cases.find((c) => c.message.kind === 'waiting').message;
  const posted = signal.find((n) => n.kind === 'waiting');
  ok(JSON.stringify(Object.keys(posted).sort()) === JSON.stringify([...Object.keys(sample), 'hostID'].sort()) && posted.hostID === await ev('__loom.activeHostID()'), `终端信号字段与壳侧样例一致且标识来源主机：${JSON.stringify(Object.keys(posted))}`);
  ok(posted.terminal === hand.id && posted.body === `${path.basename(proj)} · 手动启动`, `终端信号指向本终端：${JSON.stringify(posted)}`);
  ok(!signal.some((n) => n.terminal === launched.id), '＋ 启动的 Agent 不再走终端信号（它是 run，由壳按 /api/attention 通知）');
  await shot('attention-1280');

  // Narrow width: the same row and prompt must stay readable, no new panel.
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 800, deviceScaleFactor: 1, mobile: false });
  await sleep(400);
  ok(await ev(`[...document.querySelectorAll('.agent-row:not(.unmanaged)')].some((r) => r.getAttribute('aria-label')?.includes('等你回答')) && !document.querySelector('#statusbar [data-key="agents"]')`), '窄宽度下侧栏保留等待提示，底栏不显示全项目统计');
  await shot('attention-900');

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
