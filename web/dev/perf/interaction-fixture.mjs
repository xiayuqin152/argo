// uxload1 环境：私有 HOME 的 argo serve + 近似真实负载的夹具。
// Shared by e2e-interaction-perf.mjs: the uxload1 workload, with private state only.
//
// 负载（全部私有，不碰 127.0.0.1:3432、真实终端、用户 Mac）：
//   工作区 A：4 个持续输出的假 Agent（20/40/60/120 行/秒，含 300–900 字符长行、ANSI 颜色、CR 进度行、CJK），
//             + 20 个 bash 终端（其中 4 个慢速滴答输出）= 24 个终端标签
//   工作区 B：2 个等待授权的 Agent、2 个出错的 Agent（额度用尽/服务端错误）、1 个 Agent 浏览器 agent（3 个页面）+ 3 个 shell
//   工作区 C：4 个 shell（切工作区用）
//   侧栏「其他会话」：N_LIVE 个存活外部 Claude CLI（registry + 进程，状态 busy/waiting/idle 轮换）
//                    + N_ENDED 个 30 分钟内结束的外部会话（transcript mtime 保持新鲜）
//   历史会话/用量：另有 N_OLD 个更早的 transcript（含 3 个大文件），assistant 记录带 usage
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { randomUUID } from 'node:crypto';
import { safePath, provideRipgrep } from '../safe-path.mjs';
import { ownedTempDir, registerProcess, registerDisposer, disposeAll } from '../test-resources.mjs';
import { fileURLToPath } from 'node:url';

const REPO = fileURLToPath(new URL('../../../', import.meta.url));
const DEV = path.join(REPO, 'web/dev');
const { freePort, processStart } = await import(path.join(DEV, 'cdp.mjs'));
const { recordOwned, stopOwned, trackTestEnv, runMarker, installVSCode } = await import(path.join(DEV, 'e2e-args.mjs'));
const { createProjectFixture } = await import(path.join(DEV, 'project-fixture.mjs'));

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const write = (p, s, mode = 0o644) => { fs.mkdirSync(path.dirname(p), { recursive: true }); fs.writeFileSync(p, s, { mode }); };

// ---- 假 CLI ---------------------------------------------------------------
// 每个假 Agent：SessionStart + UserPromptSubmit 钩子（让服务端认它是「运行中」的托管 Agent），再按模式输出/等待/报错。
function pyAgent({ mode, rate = 20, burst = false, argo }) {
  return `#!/usr/bin/env python3
import json, os, subprocess, sys, time, random
ARGO = ${JSON.stringify(argo)}
sid = None
args = sys.argv[1:]
i = 0
while i < len(args):
    a = args[i]
    if a == '--session-id' and i + 1 < len(args): sid = args[i + 1]; i += 2; continue
    if a.startswith('--session-id='): sid = a.split('=', 1)[1]
    i += 1
def hook(ev):
    if not sid: return
    ev.setdefault('session_id', sid)
    try:
        subprocess.run([ARGO, 'hook'], input=json.dumps(ev).encode(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=3)
    except Exception: pass
hook({'hook_event_name': 'SessionStart', 'source': 'startup'})
hook({'hook_event_name': 'UserPromptSubmit', 'prompt': 'ux load fixture'})
mode = ${JSON.stringify(mode)}
out = sys.stdout
if mode == 'wait':
    out.write('\\x1b[33m● 需要授权：Bash(rm -rf build)\\x1b[0m\\n'); out.flush()
    hook({'hook_event_name': 'PermissionRequest', 'tool_name': 'Bash', 'tool_input': {'command': 'rm -rf build && make all'}})
    while True: time.sleep(3600)
if mode == 'error':
    out.write('\\x1b[31m✗ API Error: 429 rate_limit\\x1b[0m\\n'); out.flush()
    hook({'hook_event_name': 'StopFailure', 'error': ${JSON.stringify(rate === 2 ? 'server_error' : 'rate_limit')}, 'error_details': 'fixture: usage limit reached'})
    while True: time.sleep(3600)
if mode == 'idle':
    out.write('fake agent ready\\n'); out.flush()
    while True: time.sleep(3600)
# stream
rate = ${rate}          # 行/秒
burst = ${burst ? 'True' : 'False'}
CJK = '读取文件并分析调用链：这一行包含中文字符用来测试宽字符换行与渲染性能，'
LONG = 'x' * 40
tick = 0
n = 0
last_hook = time.time()
while True:
    per = max(1, rate // 50)
    extra = 0
    if burst and (tick % 750) < 100: extra = 40
    for _ in range(per + extra):
        k = n % 9
        if k == 0:
            out.write('\\x1b[36m•\\x1b[0m \\x1b[2mReading\\x1b[0m internal/server/roles.go:%d \\x1b[2m(stream) chunk-%d\\x1b[0m\\n' % (n % 900, n))
        elif k == 1:
            out.write('\\x1b[36m⏺\\x1b[0m Bash(git status --short) \\x1b[2m[%02d/3]\\x1b[0m\\r' % (n % 3))
        elif k == 2:
            out.write('\\x1b[33m  ⎿  running checks: go test ./internal/server/... (%d)\\x1b[0m\\n' % n)
        elif k == 3:
            out.write('\\x1b[36m✻\\x1b[0m Thinking… \\x1b[2mtoken-stream-%d-%s\\x1b[0m\\n' % (n, 'a' * random.randint(250, 700)))
        elif k == 4:
            out.write('\\x1b[32m+ func getRoles(w http.ResponseWriter, r *http.Request) {\\x1b[0m\\n')
        elif k == 5:
            out.write('\\x1b[31m- roles, custom, err := providers.LoadRoles()\\x1b[0m\\n')
        elif k == 6:
            out.write('\\x1b[1;35m%s\\x1b[0m%s\\n' % (CJK * random.randint(2, 8), n))
        elif k == 7:
            out.write('\\x1b[2K\\x1b[3%dm progress %3d%% %s\\x1b[0m\\r' % (1 + n % 6, n % 101, '#' * (n % 60)))
        else:
            out.write('\\x1b[36m⏺\\x1b[0m Update(internal/server/roles.go) %d \\x1b[90m%s\\x1b[0m\\n' % (n, 'z' * random.randint(100, 400)))
        n += 1
    out.flush()
    tick += 1
    if time.time() - last_hook > 7:
        last_hook = time.time()
        hook({'hook_event_name': 'PreToolUse', 'tool_name': 'Bash', 'tool_input': {'command': 'go test ./...'}})
    time.sleep(0.02)
`;
}

// 浏览器 Agent：保持存活；$HOME/cmd-<run> 里的脚本在 Agent 进程树内执行（argo browser 只认进程树内的 LOOM_RUN_ID）。
const browserAgent = (argo) => `#!/bin/sh
echo "fake browser agent ready"
me=$$
cmd="$HOME/cmd-$LOOM_RUN_ID"
printf '{"hook_event_name":"SessionStart","source":"startup","session_id":"%s"}' "$(cat /proc/sys/kernel/random/uuid)" | ${argo} hook >/dev/null 2>&1
( while kill -0 $me 2>/dev/null; do
    if [ -f "$cmd" ]; then sh "$cmd" > "$cmd.tmp" 2>&1; echo "rc=$?" >> "$cmd.tmp"; rm -f "$cmd"; mv "$cmd.tmp" "$cmd.out"; fi
    sleep 0.05
  done ) &
while IFS= read -r l; do :; done
`;

// ---- 外部会话 ---------------------------------------------------------------
const slug = (cwd) => cwd.replace(/[^A-Za-z0-9]/g, '-');
const uuid = () => randomUUID();
function transcript(file, { id, cwd, msgs, at, big = false }) {
  const lines = [];
  const t0 = at - msgs * 20000;
  for (let i = 0; i < msgs; i++) {
    const ts = new Date(t0 + i * 20000).toISOString();
    if (i % 2 === 0) {
      lines.push({ type: 'user', sessionId: id, cwd, timestamp: ts, uuid: `u${i}`, message: { role: 'user', content: `问题 ${i / 2}：请检查 internal/server 里第 ${i} 个处理函数的错误路径，并说明修改方案。${big ? '附带一大段上下文 ' + 'lorem ipsum dolor sit amet '.repeat(30) : ''}` } });
    } else {
      lines.push({ type: 'assistant', sessionId: id, cwd, timestamp: ts, uuid: `a${i}`,
        message: { role: 'assistant', model: 'claude-sonnet-4-5', content: [{ type: 'text', text: `回答 ${i}：先看调用链，再改共享位置。${big ? ' 详细分析 '.repeat(120) : ''}` }],
          usage: { input_tokens: 1200 + i * 3, output_tokens: 300 + (i % 17) * 20, cache_read_input_tokens: 40000 + i * 50, cache_creation_input_tokens: i % 5 === 0 ? 6000 : 0 } } });
    }
  }
  write(file, lines.map((l) => JSON.stringify(l)).join('\n') + '\n', 0o600);
}

export async function startEnv({ out, binary, nLive = 60, nEnded = 100, nOld = 80, log = () => {} }) {
  fs.mkdirSync(out, { recursive: true });
  const base = fs.realpathSync(ownedTempDir('uxload1-'));
  const HOME = path.join(base, 'home');
  const BIN = path.join(base, 'bin');
  for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
  const env = {};
  for (const [k, v] of Object.entries(process.env)) {
    if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|ARGO_)/.test(k) && k !== 'LOOM_CHROME' && k !== 'LOOM_PLAYWRIGHT') continue;
    if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME|NO_COLOR)$/.test(k)) continue;
    env[k] = v;
  }
  Object.assign(env, runMarker(), {
    HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
    XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), TERM: 'xterm-256color', LANG: 'C.UTF-8',
    UXLOAD1: base,
  });
  const argo = path.join(BIN, 'argo');
  fs.symlinkSync(fs.realpathSync(binary), argo);
  trackTestEnv(env, { root: base });
  provideRipgrep(HOME);
  const children = [], timers = [];
  let host;
  const stop = registerDisposer(async () => {
    await disposeAll([
      () => { for (const timer of timers) clearInterval(timer); },
      async () => {
        if (!host || host.readyState === WebSocket.CLOSED) return;
        await new Promise((resolve, reject) => {
          const deadline = setTimeout(() => reject(new Error('fixture browser host did not close')), 5000);
          host.addEventListener('close', () => { clearTimeout(deadline); resolve(); }, { once: true });
          host.close();
        });
      },
      async () => {
        await stopOwned(recordOwned(env), env);
        await Promise.all(children.map(child => child.closed));
      },
    ]);
  });
  const own = (child) => {
    registerProcess(child, env);
    const closed = new Promise((resolve, reject) => {
      child.once('close', resolve);
      child.once('error', reject);
    });
    // The disposer consumes rejections even if setup fails before returning.
    closed.catch(() => {});
    children.push({ child, closed });
    return child;
  };
  try {

  const profiles = [];
  const streams = [{ n: 1, rate: 20 }, { n: 2, rate: 40 }, { n: 3, rate: 60 }, { n: 4, rate: 120, burst: true }];
  for (const s of streams) { write(path.join(BIN, `uxstream${s.n}`), pyAgent({ mode: 'stream', rate: s.rate, burst: !!s.burst, argo }), 0o755); profiles.push({ name: `UxStream${s.n}`, engine: 'claude', command: `uxstream${s.n}` }); }
  write(path.join(BIN, 'uxwait'), pyAgent({ mode: 'wait', argo }), 0o755); profiles.push({ name: 'UxWait', engine: 'claude', command: 'uxwait' });
  write(path.join(BIN, 'uxerr1'), pyAgent({ mode: 'error', rate: 1, argo }), 0o755); profiles.push({ name: 'UxErr1', engine: 'claude', command: 'uxerr1' });
  write(path.join(BIN, 'uxerr2'), pyAgent({ mode: 'error', rate: 2, argo }), 0o755); profiles.push({ name: 'UxErr2', engine: 'claude', command: 'uxerr2' });
  write(path.join(BIN, 'uxbrowser'), browserAgent(argo), 0o755); profiles.push({ name: 'UxBrowser', engine: 'claude', command: 'uxbrowser' });
  write(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles }), 0o600);
  // 外部会话用的「假 claude」进程：sleep 的别名，名字叫 claude，让进程分类认它
  write(path.join(BIN, 'claude'), '#!/bin/sh\nif [ "$1" = --version ]; then echo "2.1.289 (Claude Code)"; exit; fi\nexec sleep 100000\n', 0o755);

  installVSCode(argo, env);
  log('vscode installed (private)');
  const port = await freePort();
  const BASE = `http://127.0.0.1:${port}`;
  const token = 'ab'.repeat(32);
  const tokenFile = path.join(base, 'token');
  write(tokenFile, token, 0o600);
  const logFd = fs.openSync(path.join(out, 'loomd.log'), 'a');
  const serve = own(spawn(argo, ['serve', '--port', String(port), '--token-file', tokenFile], { env, stdio: ['ignore', logFd, logFd], detached: true }));
  fs.closeSync(logFd);
  const AUTH = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json', Origin: BASE };
  const api = async (method, p, body, expected) => {
    const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await r.text();
    if (!r.ok && !(expected && expected.includes(r.status))) throw new Error(`${method} ${p}: ${r.status} ${t.slice(0, 300)}`);
    return t ? JSON.parse(t) : null;
  };
  for (let i = 0; i < 240; i++) { try { if ((await fetch(BASE + '/api/health', { headers: AUTH })).ok) break; } catch { /* starting */ } await sleep(250); }
  log(`argo serve ${BASE} (pid ${serve.pid})`);

  // ---- 仓库与工作区 ----
  const dirs = {};
  for (const n of ['a', 'b', 'c']) {
    const d = path.join(HOME, 'proj', n);
    fs.mkdirSync(path.join(d, 'src'), { recursive: true });
    spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: d, env });
    spawnSync('git', ['config', 'user.email', 'ux@example.com'], { cwd: d, env });
    spawnSync('git', ['config', 'user.name', 'ux'], { cwd: d, env });
    for (let i = 0; i < 40; i++) write(path.join(d, 'src', `mod${i}.go`), `package src\n\n${Array.from({ length: 80 }, (_, j) => `func F${i}_${j}() int { return ${i * j} }`).join('\n')}\n`);
    write(path.join(d, 'README.md'), `# ux ${n}\n`);
    spawnSync('git', ['add', '-A'], { cwd: d, env });
    spawnSync('git', ['commit', '-q', '-m', 'init'], { cwd: d, env });
    // 未提交改动：改 10 个文件，新增 3 个
    for (let i = 0; i < 10; i++) write(path.join(d, 'src', `mod${i}.go`), fs.readFileSync(path.join(d, 'src', `mod${i}.go`), 'utf8').replace(/return (\d+) }/g, (m, v) => (Number(v) % 3 === 0 ? `return ${Number(v) + 1} }` : m)));
    for (let i = 0; i < 3; i++) write(path.join(d, 'src', `new${i}.go`), `package src\n\nfunc New${i}() {}\n`);
    dirs[n] = d;
  }
  const req = (p, b, m) => api(m || (b === undefined ? 'GET' : 'POST'), p, b);
  // 切上下文（⌘K）要有真实规模：ux-main 项目挂 13 个仓库根，另有 6 个别的项目（各一个工作区，没有终端）
  const extraRoots = [];
  for (let i = 0; i < 12; i++) {
    const d = path.join(HOME, 'proj', 'extra', `svc-${String(i).padStart(2, '0')}`);
    fs.mkdirSync(d, { recursive: true });
    spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: d, env });
    write(path.join(d, 'README.md'), `# svc ${i}\n`);
    extraRoots.push(d);
  }
  const wsA = await createProjectFixture(req, 'ux-main', [dirs.a, ...extraRoots], { focus: [dirs.a] });
  for (let i = 0; i < 6; i++) {
    const d = path.join(HOME, 'proj', 'others', `proj-${i}`);
    fs.mkdirSync(d, { recursive: true });
    spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: d, env });
    write(path.join(d, 'README.md'), `# proj ${i}\n`);
    await createProjectFixture(req, `other-${i}`, [d], { focus: [d] });
  }
  const wsB = await createProjectFixture(req, 'ux-agents', [dirs.b], { focus: [dirs.b] });
  const wsC = await createProjectFixture(req, 'ux-extra', [dirs.c], { focus: [dirs.c] });
  const ctx = { a: 'root:' + dirs.a, b: 'root:' + dirs.b, c: 'root:' + dirs.c };

  const agent = async (ws, d, c, profile) => {
    const t = await api('POST', '/api/agents', { ws: ws.id, cwd: d, profile, context: c, cols: 120, rows: 30 });
    if (!t?.id) throw new Error('agent create failed ' + JSON.stringify(t));
    return t;
  };
  const shell = async (ws, d, c, title, command) => {
    const t = await api('POST', '/api/terminals', { ws: ws.id, cwd: d, command: command || ['/bin/bash', '--norc', '--noprofile'], context: c, cols: 120, rows: 30, title });
    if (!t?.id) throw new Error('terminal create failed ' + JSON.stringify(t));
    return t;
  };
  const fx = { base, BASE, token, port, dirs, ws: { a: wsA.id, b: wsB.id, c: wsC.id }, ctx, A: { agents: [], shells: [] }, B: { wait: [], err: [], browser: null, shells: [] }, C: { shells: [] } };
  // 慢滴答 shell：每 1.5 秒一行
  write(path.join(BIN, 'uxtick'), `#!/bin/sh\ni=0\nwhile true; do echo "tick $i $(date +%T) build log line with some words"; i=$((i+1)); sleep 1.5; done\n`, 0o755);
  for (let i = 0; i < 4; i++) fx.A.agents.push(await agent(wsA, dirs.a, ctx.a, `UxStream${i + 1}`));
  for (let i = 0; i < 20; i++) {
    const t = await shell(wsA, dirs.a, ctx.a, `sh${String(i).padStart(2, '0')}`, i % 5 === 4 ? [path.join(BIN, 'uxtick')] : undefined);
    fx.A.shells.push(t);
  }
  for (let i = 0; i < 2; i++) fx.B.wait.push(await agent(wsB, dirs.b, ctx.b, 'UxWait'));
  fx.B.err.push(await agent(wsB, dirs.b, ctx.b, 'UxErr1'));
  fx.B.err.push(await agent(wsB, dirs.b, ctx.b, 'UxErr2'));
  fx.B.browser = await agent(wsB, dirs.b, ctx.b, 'UxBrowser');
  for (let i = 0; i < 3; i++) fx.B.shells.push(await shell(wsB, dirs.b, ctx.b, `b-sh${i}`));
  for (let i = 0; i < 4; i++) fx.C.shells.push(await shell(wsC, dirs.c, ctx.c, `c-sh${i}`));
  // 给 A 里的 bash 一点历史输出（滚动回看用）
  for (const [i, t] of fx.A.shells.entries()) if (i % 5 !== 4) await api('POST', `/api/terminals/${t.id}/input`, { data: `PS1='$ '; seq -f "scroll row %05g -- some text to fill the line" 1 4000\r` });
  log('terminals created');

  // ---- 外部会话 ----
  const claudeHome = path.join(HOME, '.claude');
  const now = Date.now();
  const projectDir = (cwd) => path.join(claudeHome, 'projects', slug(cwd));
  const cwdPool = [dirs.a, dirs.b, dirs.c, ...Array.from({ length: 12 }, (_, i) => path.join(HOME, 'other', `repo${i}`))];
  fs.mkdirSync(path.join(claudeHome, 'sessions'), { recursive: true });
  const live = [];
  for (let i = 0; i < nLive; i++) {
    const cwd = cwdPool[i % cwdPool.length];
    fs.mkdirSync(cwd, { recursive: true });
    const id = uuid(1000 + i);
    transcript(path.join(projectDir(cwd), `${id}.jsonl`), { id, cwd, msgs: 20 + (i % 7) * 10, at: now - 60000 });
    const p = own(spawn(path.join(BIN, 'claude'), [], { env, detached: true, stdio: 'ignore' }));
    live.push({ pid: p.pid, id, cwd, i });
  }
  for (const l of live) { for (let k = 0; k < 100 && !processStart(l.pid); k++) await sleep(20); }
  const statuses = ['busy', 'waiting', 'idle'];
  const register = (l, tick) => {
    const status = statuses[(l.i + tick) % 3];
    write(path.join(claudeHome, 'sessions', `${l.pid}.json`), JSON.stringify({ pid: l.pid, procStart: processStart(l.pid), sessionId: l.id, cwd: l.cwd, kind: 'interactive', entrypoint: 'cli', status,
      waitingFor: status === 'waiting' ? 'permission needed' : undefined, statusUpdatedAt: Date.now(), updatedAt: Date.now(), startedAt: now - 600000 }), 0o600);
  };
  let tick = 0;
  for (const l of live) register(l, tick);
  const ended = [];
  for (let i = 0; i < nEnded; i++) {
    const cwd = cwdPool[(i * 5) % cwdPool.length];
    fs.mkdirSync(cwd, { recursive: true });
    const id = uuid(2000 + i);
    const file = path.join(projectDir(cwd), `${id}.jsonl`);
    transcript(file, { id, cwd, msgs: 12 + (i % 9) * 6, at: now - 120000 });
    ended.push(file);
  }
  for (let i = 0; i < nOld; i++) {
    const cwd = cwdPool[(i * 3) % cwdPool.length];
    const id = uuid(3000 + i);
    const file = path.join(projectDir(cwd), `${id}.jsonl`);
    const big = i < 3;
    transcript(file, { id, cwd, msgs: big ? 4000 : 10 + (i % 11) * 8, at: now - (2 + (i % 160)) * 3600 * 1000, big });
    const old = new Date(now - (2 + (i % 160)) * 3600 * 1000);
    fs.utimesSync(file, old, old);
  }
  // 保鲜：每 20 秒让一部分外部会话的状态/mtime 动一下，行不会超过 30 分钟窗口，并制造「状态刷新」
  const keeper = setInterval(() => {
    tick++;
    const t = new Date();
    for (const f of ended) { try { fs.utimesSync(f, t, t); } catch { /* gone */ } }
    for (const l of live) { if ((l.i + tick) % 4 === 0) register(l, tick); }
    for (const l of live.slice(0, 6)) { try { fs.utimesSync(path.join(projectDir(l.cwd), `${l.id}.jsonl`), t, t); } catch { /* gone */ } }
  }, 20000);
  timers.push(keeper);
  log(`external sessions: ${nLive} live, ${nEnded} recently ended, ${nOld} old`);

  // ---- 假 Mac 浏览器 host + Agent 浏览器的 3 个页面 ----
  host = new WebSocket(`ws://127.0.0.1:${port}/api/browser/host`, { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
  const inbox = [];
  const hostLog = [];
  host.onmessage = (e) => inbox.push(JSON.parse(e.data));
  await new Promise((resolve, reject) => { host.onopen = resolve; host.onerror = () => reject(new Error('host WS 连接失败')); });
  const nextMsg = async (type, pred = () => true) => {
    for (let i = 0; i < 400; i++) { const at = inbox.findIndex((m) => m.type === type && pred(m)); if (at >= 0) return inbox.splice(at, 1)[0]; await sleep(25); }
    throw new Error('宿主没收到 ' + type);
  };
  const hello = await nextMsg('hello');
  const hsend = (m) => host.send(JSON.stringify({ ...m, epoch: hello.epoch }));
  hsend({ type: 'ready', protocol: 1, revision: hello.revision });
  hsend({ type: 'grant', token: 'g_uxload', workspace: wsB.id });
  await nextMsg('grantState', (m) => m.active === true);
  let seq = 0;
  host.onmessage = (e) => {
    const m = JSON.parse(e.data);
    if (m.type !== 'command') { inbox.push(m); return; }
    hostLog.push(m);
    const url = String(m.args?.url || '');
    if (m.op === 'open' || m.op === 'goto') {
      seq += 1;
      hsend({ type: 'reply', id: m.id, ok: true, result: m.op === 'open'
        ? { tabState: { url, title: 'Fake ' + url, loading: false, canGoBack: false, canGoForward: false, takeover: false, seq } }
        : { page: { url, title: 'Fake', navigated: true } } });
      return;
    }
    hsend({ type: 'reply', id: m.id, ok: true, result: {} });
  };
  const beat = setInterval(() => { try { hsend({ type: 'heartbeat', token: 'g_uxload', workspace: wsB.id }); } catch { /* closed */ } }, 4000);
  timers.push(beat);
  const runID = fx.B.browser.agent?.run;
  const q = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
  const cmdFile = path.join(HOME, 'cmd-' + runID);
  const cli = async (...args) => {
    fs.rmSync(cmdFile + '.out', { force: true });
    fs.writeFileSync(cmdFile + '.new', [argo, 'browser', '--workspace', wsB.id, ...args].map(q).join(' ') + '\n');
    fs.renameSync(cmdFile + '.new', cmdFile);
    for (const t0 = Date.now(); Date.now() - t0 < 30000; await sleep(50)) {
      if (fs.existsSync(cmdFile + '.out')) return fs.readFileSync(cmdFile + '.out', 'utf8');
    }
    throw new Error('argo browser 无返回 ' + args.join(' '));
  };
  const tabsRes = [];
  tabsRes.push(await cli('open', 'http://docs.example/one'));
  tabsRes.push(await cli('open', 'http://app.example/two', '--new'));
  tabsRes.push(await cli('open', 'http://dash.example/three', '--new'));
  const tabs = (await api('GET', `/api/browser/tabs?ws=${encodeURIComponent(wsB.id)}`)).tabs.filter((t) => t.ws === wsB.id);
  log(`browser tabs: ${tabs.length} ${JSON.stringify(tabsRes.map((s) => s.trim().split('\n').pop()))}`);
  fx.browserTabs = tabs.map((t) => t.id);
  // 页面持续变化：每秒一个标签的 title/loading 状态变化
  let bn = 0;
  const pageTimer = setInterval(() => {
    const id = fx.browserTabs[bn % Math.max(1, fx.browserTabs.length)];
    if (!id) return;
    bn++;
    seq += 1;
    try { hsend({ type: 'state', tab: id, seq, fields: { title: `Fake page ${bn}`, loading: bn % 3 === 0 } }); } catch { /* closed */ }
  }, 1000);

  timers.push(pageTimer);
  return { fx, env, api, BASE, token, port, stop, base, serve, hostLog, counts: { live: nLive, ended: nEnded, old: nOld } };
  } catch (error) {
    try { await stop(); } catch (cleanup) { throw new AggregateError([error, cleanup], 'interaction fixture setup and cleanup failed'); }
    throw error;
  }
}
