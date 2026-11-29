#!/usr/bin/env node
// Agent browser tabs against a real loomd + ptyd (OR-025, OR-016):
//   * Closing an Agent terminal closes the tabs its run owned; a tab the user
//     took over becomes a user tab and survives (U154).
//   * An `open` whose page cannot load fails with the shell's reason
//     (`load_failed`) and leaves no tab behind.
// The Mac's WKWebView is replaced by a protocol-faithful fake host: it answers
// browser commands and reports the state the real shell would report. Private
// HOME, random ports, fake CLI only (no model). Exits 1 on any failed check.
//
//   node web/dev/e2e-browser-agent-tabs.mjs [--loomd <prebuilt loomd>] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-tabs-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN) });
let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// A Claude stand-in: stays alive while its terminal exists. A script dropped
// at $HOME/cmd-<run> runs inside the Agent's own process tree, the way the
// real Agent's Bash tool runs \`loomd browser\` (BG9-01: loomd only accepts
// LOOM_RUN_ID from inside that tree).
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
echo "FAKE-READY"
me=$$
cmd="$HOME/cmd-$LOOM_RUN_ID"
( while kill -0 $me 2>/dev/null; do
    if [ -f "$cmd" ]; then sh "$cmd" > "$cmd.tmp" 2>&1; echo "rc=$?" >> "$cmd.tmp"; rm -f "$cmd"; mv "$cmd.tmp" "$cmd.out"; fi
    sleep 0.05
  done ) &
while IFS= read -r l; do :; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

let host = null;
let beat = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'browser-tabs', [proj]);
  const CTX = 'root:' + proj;

  // ---------- the fake Mac browser host ----------
  host = new WebSocket(`ws://127.0.0.1:${port}/api/browser/host`, { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
  const inbox = [];
  host.onmessage = (e) => { const m = JSON.parse(e.data); inbox.push(m); };
  await new Promise((resolve, reject) => { host.onopen = resolve; host.onerror = () => reject(new Error('host WS 连接失败')); });
  const next = async (type, pred = () => true) => {
    for (let i = 0; i < 400; i++) {
      const at = inbox.findIndex((m) => m.type === type && pred(m));
      if (at >= 0) return inbox.splice(at, 1)[0];
      await sleep(25);
    }
    throw new Error('宿主没收到 ' + type);
  };
  const hello = await next('hello');
  const send = (m) => host.send(JSON.stringify({ ...m, epoch: hello.epoch }));
  send({ type: 'ready', protocol: 1, revision: hello.revision });
  send({ type: 'grant', token: 'g_e2e_tabs', workspace: ws.id });
  ok((await next('grantState', (m) => m.active === true)).active === true, '宿主授权本 workspace');
  let seq = 0;
  const failURL = 'http://fail.example/loading';
  host.onmessage = async (e) => {
    const m = JSON.parse(e.data);
    if (m.type !== 'command') { inbox.push(m); return; }
    const url = String(m.args?.url || '');
    if ((m.op === 'open' || m.op === 'goto') && url === failURL) {
      send({ type: 'reply', id: m.id, ok: false, code: 'load_failed', error: '连不上 fail.example' });
      return;
    }
    if (m.op === 'open' || m.op === 'goto') {
      seq += 1;
      send({ type: 'reply', id: m.id, ok: true, result: m.op === 'open'
        ? { tabState: { url, title: 'Fake', loading: false, canGoBack: false, canGoForward: false, takeover: false, seq } }
        : { page: { url, title: 'Fake', navigated: true } } });
      return;
    }
    send({ type: 'reply', id: m.id, ok: true, result: {} });
  };
  const beatTimer = setInterval(() => send({ type: 'heartbeat', token: 'g_e2e_tabs', workspace: ws.id }), 4000);
  beat = beatTimer;

  // ---------- the Agent opens two tabs ----------
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: CTX, cols: 120, rows: 30 });
  const runID = agent.agent.run;
  ok(!!runID && !!agent.id, `Agent 启动：run=${runID} terminal=${agent.id}`);
  const q = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
  const cmdFile = path.join(HOME, 'cmd-' + runID);
  const cli = async (...args) => {
    fs.rmSync(cmdFile + '.out', { force: true });
    fs.writeFileSync(cmdFile + '.new', [loomd, 'browser', '--workspace', ws.id, ...args].map(q).join(' ') + '\n');
    fs.renameSync(cmdFile + '.new', cmdFile);
    for (const t0 = Date.now(); Date.now() - t0 < 60000; await new Promise((r) => setTimeout(r, 50))) {
      if (!fs.existsSync(cmdFile + '.out')) continue;
      const text = fs.readFileSync(cmdFile + '.out', 'utf8');
      const m = text.match(/\nrc=(\d+)\n$|^rc=(\d+)\n$/);
      return { code: Number(m?.[1] ?? m?.[2]), out: text.replace(/\n?rc=\d+\n$/, '') };
    }
    throw new Error('Agent 里的 argo browser 没有返回：' + args.join(' '));
  };
  // BG9-01: the same run claimed from outside the Agent's process tree is refused.
  const forged = spawnSync(loomd, ['browser', '--workspace', ws.id, 'tabs'], { env: { ...env, LOOM_RUN_ID: runID, LOOM_TERMINAL_ID: agent.id }, encoding: 'utf8' });
  ok(forged.status === 2 && /不属于发起调用的进程/.test(forged.stdout + forged.stderr), '进程树外冒用这个 run 的 LOOM_RUN_ID 被拒绝');
  const tabs = async () => (await api('GET', `/api/browser/tabs?ws=${encodeURIComponent(ws.id)}`)).tabs.filter((t) => t.ws === ws.id);
  const first = await cli('open', 'http://a.example/one');
  const second = await cli('open', 'http://b.example/two', '--new');
  ok(first.code === 0 && second.code === 0, 'Agent 打开两个标签');
  let list = await tabs();
  ok(list.length === 2 && list.every((t) => t.owner === `agent:${runID}`), '两个标签都属于该 run');
  const [keep, close] = list.map((t) => t.id);

  // ---------- OR-016: a page that cannot load is a failure, not a tab ----------
  const bad = await cli('open', failURL, '--new');
  ok(bad.code !== 0 && bad.out.includes('连不上 fail.example'), `加载失败显式报错：${bad.out.trim().split('\n').pop()}`);
  ok((await tabs()).length === 2 && !(await tabs()).some((t) => t.url === failURL), '加载失败不留下标签');

  // ---------- the user takes over one tab ----------
  send({ type: 'ui', requestId: 'take-1', ws: ws.id, tab: keep, action: 'takeover', active: true });
  const taken = await next('uiResult', (m) => m.requestId === 'take-1');
  ok(taken.ok === true, '用户接管第一个标签');
  list = await tabs();
  ok(list.find((t) => t.id === keep)?.takeover === true, '接管状态写进目录');

  // ---------- UD-04: the Agent asks for the tab the user holds ----------
  // The user is still on it (no idle report): refused at once, and the tab
  // says the Agent is waiting.
  let t0 = Date.now();
  const refused = await cli('--tab', keep, 'click', '@e1');
  const refusedMs = Date.now() - t0;
  ok(refused.code !== 0 && refused.out.includes('用户已接管这个标签'), `用户在用：Agent 写操作被拒（${refusedMs} ms）`);
  ok((await tabs()).find((t) => t.id === keep)?.agentWaiting === true, '目录标出「Agent 在等这个标签」');
  // The Mac reports 5 minutes without input; the next write gets the tab.
  send({ type: 'takeoverIdle', tab: keep, idle: true });
  // The host socket is read in order: the resync's catalog means the report is in.
  inbox.length = 0;
  send({ type: 'resync', revision: 0 });
  await next('catalog');
  t0 = Date.now();
  const handed = await cli('--tab', keep, 'click', '@e1');
  const handedMs = Date.now() - t0;
  ok(handed.code === 0, `用户 5 分钟没操作：Agent 写操作直接拿回标签并执行（${handedMs} ms）：${handed.out.trim().split('\n').pop()}`);
  const back = (await tabs()).find((t) => t.id === keep);
  ok(back?.takeover === false && !back?.agentWaiting, '交还后目录不再是接管/等待');
  ok(inbox.some((m) => m.type === 'catalog' && m.catalog?.tabs?.some((t) => t.id === keep && t.takeover === false)), 'Mac 收到交还后的目录');
  console.log(JSON.stringify({ ud04: { refusedMs, handedMs } }));
  // The user takes it again for the terminal-close check below.
  send({ type: 'ui', requestId: 'take-2', ws: ws.id, tab: keep, action: 'takeover', active: true });
  ok((await next('uiResult', (m) => m.requestId === 'take-2')).ok === true, '用户再次接管');

  // ---------- closing the Agent terminal closes its tabs ----------
  await api('DELETE', `/api/terminals/${agent.id}`);
  let after = [];
  for (let i = 0; i < 100; i++) {
    after = await tabs();
    if (after.length === 1) break;
    await sleep(50);
  }
  ok(after.length === 1 && after[0].id === keep, '关闭 Agent 终端后，未被接管的标签消失');
  ok(after[0].owner === 'user' && after[0].takeover === false, '被用户接管的标签转为「我的」并保留');
  const saved = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'browser', 'tabs.json'), 'utf8'));
  ok(saved.tabs.length === 1 && saved.tabs[0].id === keep && saved.tabs[0].owner === 'user' && saved.tabs[0].takeover === false,
     '目录文件同样只剩用户标签');

  clearInterval(beatTimer);
  ok(true, 'E2E（真实 Argo）通过');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (beat) clearInterval(beat);
  try { host?.close(); } catch { /* already closed */ }
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
