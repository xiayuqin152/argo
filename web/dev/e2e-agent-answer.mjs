#!/usr/bin/env node
// FT2-01/02: 「本轮回答」 and 「复制回答 Markdown」 on real loomd + ptyd with a
// fake Claude and a fake Codex that write native transcripts, on Chromium and
// Playwright WebKit (the Mac shell's engine). No model call.
//   - the pane's 会话操作 menu opens the layer with its final content at once
//     (no loading state, path links already in place), the answer past the
//     12000-character entry cap, the turn before it folded into one line,
//     javascript: links left as text; Esc closes it;
//   - 「复制 Markdown」 copies the native Markdown byte for byte;
//   - an answer path link closes the layer and previews the file;
//   - the sidebar Agent row menu and the command palette copy without opening
//     anything, through ClipboardItem inside the click (WebKit refuses a
//     clipboard write after an await);
//   - both CLI implementations (Claude record uuid, Codex message id);
//   - FT41-01: 「查看回答里的表格」 from the terminal menu: sticky header,
//     right-aligned numbers, header sort, TSV in the shown order, Markdown;
//   - FT40-01/02: 「实例上执行的命令…」 in the session pane: repeats grouped,
//     「+1 行」 and the compare view, Chinese failure text, masked credential;
//   - FT40-03/04: a terminal `--job-id` link opens the job's calls by time with
//     Agent names; a row copies its Bash command verbatim and puts it into a
//     new bash terminal without Enter (nothing runs until the user presses it);
//   - FT17-03/FT31-02: a terminal path's menu and code peek copy its Codebase link;
//   - FT80-01: commit ids loomd confirms are links in the layer and the
//     terminal (others stay text); the menu reviews, copies and opens Codebase;
//   - FT69-01/02: a double-click on Chinese selects a word; copying several
//     rows of the Agent pane drops the TUI marks, indent and trailing spaces,
//     「复制原样」 keeps them.
//   - FT76-01: a plan waiting for approval: 「批准计划：<标题>」, 「查看计划」
//     in the same layer, copy, and only 「去终端批准」.
//   - FT10-02: the all-terminal search's 「Agent 对话（更早）」 opens the layer
//     at the hit (an earlier turn's answer, a folded process message); a
//     history body hit of a running session says 转到 and focuses it;
//   - FT17-02: 导出会话 from the session pane and a history row: preview,
//     range, masking, the saved file is the preview; the Mac path;
//   - FT93-01: 上一轮/下一轮 (button and ←/→, no blank or loading frame), 记为结论
//     for a whole turn and for a selected part, the session pane's 「结论」 list,
//     复制全部 as a Markdown list, a row jumps back to its turn, delete + 撤销; stored
//     in the run's state directory, the transcript and the repository untouched.
//
//   node web/dev/e2e-agent-answer.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots <dir>] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import { randomBytes } from 'node:crypto';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const engineArg = opt('--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['webkit', 'chromium'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt('--shots', fs.mkdtempSync(path.join(os.tmpdir(), 'loom-agent-answer-shots-'))));
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Each engine runs in its own process, so with its own loomd, HOME and
// workspace: the scenario is a workspace with these two Agents, and an
// earlier round's Agents (still running) would show in its menus, sidebar,
// history and transcript directories.
if (ENGINES.length > 1) {
  const shared = [...argv];
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  if (!argv.includes('--loomd')) shared.push('--loomd', loomdBinary(argv)); // built once for both
  let code = 0;
  for (const engine of ENGINES) {
    const args = shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a));
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}

const base = path.join(os.tmpdir(), 'loom-agent-answer-' + randomBytes(12).toString('hex'));
fs.mkdirSync(base, { mode: 0o700 });
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const claudeCwd = path.join(HOME, 'claude-case');
const codexCwd = path.join(HOME, 'codex-case');
for (const d of [HOME, BIN, claudeCwd, codexCwd, path.join(base, 'state'), path.join(base, 'config', 'loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}
const report = path.join(claudeCwd, '图 chart.png'.replace(' ', '-'));
fs.writeFileSync(report, Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=', 'base64'));
// FT17-03: the Claude case is a checkout with a Codebase remote. FT80-01: its
// root commit and HEAD are named in the answer, next to an id that is no commit.
fs.mkdirSync(path.join(claudeCwd, 'src'));
fs.writeFileSync(path.join(claudeCwd, 'src/rate.go'), 'package rate\n\nfunc Limit() int { return 429 }\n');
// The checkout's history predates the Agents (its HEAD reflog takes the
// committer date): a commit within the Codex run's busy time would make this
// a repository the Codex worked in (FT175-01) and link its commit ids.
const git = (...a) => execFileSync('git', ['-c', 'user.name=fixture', '-c', 'user.email=fixture@example.com', ...a], { cwd: claudeCwd, encoding: 'utf8', env: { ...process.env, GIT_COMMITTER_DATE: '2026-11-01T00:00:00Z' } }).trim();
git('init', '-q', '-b', 'main'); git('add', '-A'); git('commit', '-q', '-m', 'init'); git('remote', 'add', 'origin', 'git@code.example.com:ad/acme.git');
const ROOT = git('rev-parse', 'HEAD');
fs.writeFileSync(path.join(claudeCwd, 'NOTES.md'), '退避\n');
git('add', 'NOTES.md'); git('commit', '-q', '-m', '修复：限流退避');
const SHA = git('rev-parse', 'HEAD');
const FAKE_SHA = 'deadbee1234567';
// FT40-04: the Bash command the fake Claude ran, as its transcript has it.
const MULTI = 'extcli --site i18n-tt --json gpcp sdp command execute --job-id 1605069 --command \'grep -n "style id" /var/log/a.log\nhead -1 /var/log/b.log\'\ntouch "$HOME/ran-mark"';
// The native answers: longer than the 12000-character entry cap, with the
// Markdown a TUI would hard-wrap, a local path, a javascript: link and a
// table (FT41-01).
const TABLE = ['| 实验组 | CTR | 收入 |', '|---|---:|---|', '| 对照 | 1.20% | 1,000 |', '| 实验 A | 1.35% | 980 |', '| 实验 B | 1.05% | 1,250 |'];
const answer = (who) => ['# 结论', '', `${who} 根因是 **限流**，额度于2026-11-03T17:45:00Z重置，曲线在 ${report} ，[恶意](javascript:alert(1))。`, '', `要 revert 的是 \`${SHA.slice(0, 9)}\`、${ROOT.slice(0, 7)}，\`${FAKE_SHA}\` 不是提交。`, '', '要我 push 到 !1651 跑 CI 吗？', '', '```go', 'if n > limit { return 429 }', '```', '', ...TABLE, '',
  ...Array.from({ length: 700 }, (_, i) => `- 第 ${i} 条：上游 \`rate.go:${i}\` 返回 429，需要退避重试`)].join('\n');
const MD = { claude: answer('Claude'), codex: answer('Codex') };
fs.writeFileSync(path.join(HOME, 'claude.md'), MD.claude);
fs.writeFileSync(path.join(HOME, 'codex.md'), MD.codex);

// Fake CLIs write the records their real counterparts write (compact JSON,
// as the CLIs do: the history index classifies records by '"type":"user"'), then idle.
const FAKE_CLAUDE = `#!/usr/bin/env python3
import datetime, json, os, sys, time, uuid, re
args = sys.argv[1:]
if args in [['--version'], ['-v']]:
  print('FakeClaude 1.0.0'); sys.exit(0)
sid = args[args.index('--session-id') + 1] if '--session-id' in args else str(uuid.uuid4())
d = os.path.join(os.environ['HOME'], '.claude', 'projects', re.sub(r'[^A-Za-z0-9]', '-', os.getcwd()))
os.makedirs(d, exist_ok=True)
now = lambda: datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')  # native ms resolution
md = open(os.path.join(os.environ['HOME'], 'claude.md')).read()
# An earlier turn ran instance commands (FT40-01/02/03/04): one command twice with
# a new line the second time, a timeout, and one carrying a credential.
sdp = 'extcli --site i18n-tt --json gpcp sdp command execute --job-id 1605069 --command '
tail = sdp + '"tail -n 3 /var/log/tiger/app/ad.inspire.log | grep style_id"'
def call(i, bash, result):
  return [{'type': 'assistant', 'uuid': 'c' + i, 'message': {'role': 'assistant', 'content': [{'type': 'tool_use', 'id': 'sdp-' + i, 'name': 'Bash', 'input': {'command': bash}}]}},
          {'type': 'user', 'uuid': 'r' + i, 'message': {'role': 'user', 'content': [{'type': 'tool_result', 'tool_use_id': 'sdp-' + i, 'content': json.dumps(result, ensure_ascii=False)}]}}]
ok = lambda out: {'status': 'success', 'data': {'jobId': '1605069', 'region': 'SG', 'output': out, 'durationMs': 840, 'truncated': False}}
recs = [{'type': 'user', 'uuid': 'u0', 'message': {'role': 'user', 'content': '看看实例日志'}}]
# FT40-04: a multi-line Bash command with nested quotes, whose second line
# would leave a mark if anything ran it.
multi = sdp + '\\'grep -n "style id" /var/log/a.log\\nhead -1 /var/log/b.log\\'\\ntouch "$HOME/ran-mark"'
recs += call('0', multi, ok('a.log:1 style id\\n'))
recs += call('1', tail, ok('style_id=1 a\\nstyle_id=2 b\\n'))
recs += call('2', sdp + '"uptime"', {'status': 'error', 'error': {'code': 'SDP_WEBSHELL_COMMAND_TIMEOUT', 'message': 'timeout'}})
recs += call('3', sdp + '"curl -s \\'http://127.0.0.1:9/x?token=SECRETVALUE42\\'"', ok('ok\\n'))
recs += call('4', tail, ok('style_id=1 a\\nstyle_id=2 b\\nstyle_id=7 新出现\\n'))
recs += [{'type': 'assistant', 'uuid': 'a0', 'message': {'role': 'assistant', 'content': [{'type': 'text', 'text': '看完了'}]}}]
recs += [
  {'type': 'user', 'uuid': 'u1', 'message': {'role': 'user', 'content': '查一下 429'}},
  {'type': 'assistant', 'uuid': 'a-mid', 'message': {'role': 'assistant', 'content': [{'type': 'text', 'text': '我先看看日志'}]}},
  {'type': 'assistant', 'uuid': 'a-tool', 'message': {'role': 'assistant', 'content': [{'type': 'tool_use', 'id': 'call-1', 'name': 'Bash', 'input': {'command': 'rg 429 logs'}}]}},
  {'type': 'user', 'uuid': 'r1', 'parentUuid': 'a-tool', 'message': {'role': 'user', 'content': [{'type': 'tool_result', 'tool_use_id': 'call-1', 'content': 'a-final 429'}]}},
  {'type': 'assistant', 'uuid': 'a-final', 'message': {'role': 'assistant', 'content': [{'type': 'text', 'text': md}]}},
  {'type': 'system', 'subtype': 'turn_duration', 'uuid': 's1'},
]
with open(os.path.join(d, sid + '.jsonl'), 'a') as f:
  for r in recs:
    r.update({'sessionId': sid, 'cwd': os.getcwd(), 'timestamp': now()})
    f.write(json.dumps(r, ensure_ascii=False, separators=(',', ':')) + '\\n')
    f.flush(); time.sleep(0.01)
sys.stdout.write('\\x1b[2J\\x1b[H✻ Fake Claude Code\\r\\n❯ 查一下 429\\r\\n⏺ 结论 …\\r\\n'); sys.stdout.flush()
time.sleep(600)
`;
const FAKE_CODEX = `#!/usr/bin/env python3
import datetime, json, os, sys, time, uuid
rid = str(uuid.uuid4())
d = os.path.join(os.environ['HOME'], '.codex', 'sessions', '2026', '11', '05')
os.makedirs(d, exist_ok=True)
now = lambda: datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')  # native ms resolution
md = open(os.path.join(os.environ['HOME'], 'codex.md')).read()
f = open(os.path.join(d, 'rollout-' + rid + '.jsonl'), 'a')
def put(t, p):
  f.write(json.dumps({'timestamp': now(), 'type': t, 'payload': p}, ensure_ascii=False, separators=(',', ':')) + '\\n'); f.flush(); time.sleep(0.01)
put('session_meta', {'id': rid, 'cwd': os.getcwd()})
put('event_msg', {'type': 'task_started', 'turn_id': 't1'})
put('response_item', {'type': 'message', 'role': 'user', 'id': 'cu1', 'content': [{'type': 'input_text', 'text': '查一下 429'}]})
put('response_item', {'type': 'message', 'role': 'assistant', 'id': 'cm1', 'phase': 'final_answer', 'content': [{'type': 'output_text', 'text': md}]})
put('event_msg', {'type': 'task_complete', 'last_agent_message': 'done'})
sys.stdout.write('\\x1b[2J\\x1b[H⌨ Fake Codex\\r\\n› 查一下 429\\r\\n• 结论 …\\r\\n'); sys.stdout.flush()
time.sleep(600)
`;
// FT76-01: Claude in plan mode, as Claude Code 2.1.289 records it (measured,
// plan_mode-evidence): the plan file Write, then ExitPlanMode whose input
// carries the plan; hooks PreToolUse (with tool_use_id), PermissionRequest
// (without) and the permission Notification. It then waits for approval.
const PLAN = '# 修复限流退避\n\n1. 改 `src/rate.go:3`，429 时退避重试\n2. 补 handler 的测试\n';
fs.writeFileSync(path.join(HOME, 'plan.md'), PLAN);
const FAKE_PLAN = `#!/usr/bin/env python3
import datetime, json, os, re, subprocess, sys, time
args = sys.argv[1:]
if args in [['--version'], ['-v']]:
  print('FakeClaude 1.0.0'); sys.exit(0)
sid = args[args.index('--session-id') + 1]
d = os.path.join(os.environ['HOME'], '.claude', 'projects', re.sub(r'[^A-Za-z0-9]', '-', os.getcwd()))
os.makedirs(d, exist_ok=True)
transcript = os.path.join(d, sid + '.jsonl')
now = lambda: datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')
plan = open(os.path.join(os.environ['HOME'], 'plan.md')).read()
pf = os.path.join(os.environ['HOME'], '.claude', 'plans', 'fix-rate.md')
inp = {'plan': plan, 'planFilePath': pf}
recs = [{'type': 'user', 'uuid': 'pu1', 'message': {'role': 'user', 'content': '先出方案'}},
  {'type': 'assistant', 'uuid': 'pa1', 'message': {'role': 'assistant', 'content': [{'type': 'tool_use', 'id': 'toolu_w1', 'name': 'Write', 'input': {'file_path': pf, 'content': plan}}]}},
  {'type': 'user', 'uuid': 'pr1', 'message': {'role': 'user', 'content': [{'type': 'tool_result', 'tool_use_id': 'toolu_w1', 'content': 'File created successfully'}]}},
  {'type': 'assistant', 'uuid': 'pa2', 'message': {'role': 'assistant', 'content': [{'type': 'tool_use', 'id': 'toolu_plan', 'name': 'ExitPlanMode', 'input': inp}]}}]
with open(transcript, 'a') as f:
  for r in recs:
    r.update({'sessionId': sid, 'cwd': os.getcwd(), 'timestamp': now()})
    f.write(json.dumps(r, ensure_ascii=False, separators=(',', ':')) + '\\n'); f.flush(); time.sleep(0.01)
def hook(event, **extra):
  p = dict(hook_event_name=event, session_id=sid, transcript_path=transcript, cwd=os.getcwd(), permission_mode='plan', **extra)
  subprocess.run([os.environ['FAKE_LOOMD'], 'hook'], input=json.dumps(p, ensure_ascii=False), text=True, timeout=10)
time.sleep(0.05)
hook('PreToolUse', tool_name='ExitPlanMode', tool_input=inp, tool_use_id='toolu_plan')
hook('PermissionRequest', tool_name='ExitPlanMode', tool_input=inp)
sys.stdout.write('\\x1b[2J\\x1b[HClaude has written up a plan and is ready to execute. Would you like to proceed?\\r\\n'); sys.stdout.flush()
time.sleep(0.5)
hook('Notification', message='Claude Code needs your approval for the plan', notification_type='permission_prompt')
time.sleep(600)
`;
// The fake Claude's transcript (FT93-01 checks it is never written); the
// plan Agent (FT76-01) writes another one in the same project directory.
const claudeTranscript = () => {
  const dir = path.join(HOME, '.claude', 'projects', claudeCwd.replace(/[^A-Za-z0-9]/g, '-'));
  return path.join(dir, fs.readdirSync(dir).find((f) => f.endsWith('.jsonl') && fs.readFileSync(path.join(dir, f), 'utf8').includes('"a-final"')));
};
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|CLAUDE_CONFIG_DIR|CODEX_HOME)/.test(k) || /proxy/i.test(k)) delete env[k];
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/bash',
});
fs.writeFileSync(path.join(BIN, 'fakecc'), FAKE_CLAUDE, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'fakecx'), FAKE_CODEX, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'fakecp'), FAKE_PLAN, { mode: 0o755 });
// The ext switch shows 「实例命令」; Argo reads only the transcript, never extcli.
fs.writeFileSync(path.join(BIN, 'extcli'), '#!/bin/sh\nexit 127\n', { mode: 0o755 });
// FT10-02: keep rg in the private HOME, where the daemon finds it without downloading.
provideRipgrep(HOME);
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: true,
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakecc' }, { name: 'FakeCodex', engine: 'codex', command: 'fakecx' }, { name: 'FakePlan', engine: 'claude', command: 'fakecp' }],
}), { mode: 0o600 });
// Optional editor dependencies are outside this scenario; fail downloads locally.
Object.assign(env, { HTTP_PROXY: 'http://127.0.0.1:1', HTTPS_PROXY: 'http://127.0.0.1:1', NO_PROXY: '127.0.0.1,localhost,::1' });
trackTestEnv(env);

const bin = loomdBinary(argv, BIN);
env.FAKE_LOOMD = bin; // the plan fake reports its hooks to the loomd under test
const port = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
const owned = new Map();
let token = '', auth = null, ws = null;

async function until(fn, what, timeout = 30000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}）`);
}
const api = async (method, p, body) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

async function loadPlaywright() {
  for (const c of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}
async function launchEngine(pw, engine) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw new Error('WebKit 环境不可用：' + e.message.split('\n')[0]); }
  }
  const home = os.homedir();
  const chrome = process.env.LOOM_CHROME || path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  return pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

let failed = null;
const results = [], errors = [];
let step = 0;
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push(msg);
  console.log('  ✓', msg);
}

// The clipboard spy records how each copy reached the clipboard, then hands
// it to the browser's real clipboard and records whether that accepted it.
const CLIPBOARD_SPY = `(() => {
  const real = navigator.clipboard;
  window.__clip = [];
  const spy = {
    writeText: (t) => { const rec = { how: 'writeText', text: t }; __clip.push(rec); return real.writeText(t).then(() => { rec.real = 'ok'; }, (e) => { rec.real = e.name; }); },
    write: (items) => { const rec = { how: 'write' }; __clip.push(rec);
      const p = real.write(items).then(() => { rec.real = 'ok'; }, (e) => { rec.real = e.name; });
      return items[0].getType('text/plain').then((b) => b.text()).then((t) => { rec.text = t; return p; }); },
    readText: () => real.readText(),
  };
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: spy });
  return true;
})()`;

async function runEngine(pw, engine) {
  console.log(`\n===== ${engine} =====`);
  const browser = await launchEngine(pw, engine);
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 1, acceptDownloads: true });
  if (engine === 'chromium') await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: `http://127.0.0.1:${port}` });
  const page = await context.newPage();
  page.on('pageerror', (e) => errors.push(`${engine}: ${e.stack || e.message}`));
  // A path probe for a file that does not exist is a 404 by design (rate.go here).
  // The MR badge of the Codebase checkout answers 409 by design: the fixture's
  // extcli is not logged in (and is never run for real).
  const probe = (url) => /\/api\/stat\?|\/api\/ext\/mr\/badge\?/.test(url || '');
  page.on('response', (r) => { if (r.status() >= 400 && !probe(r.url())) errors.push(`${engine} ${r.status()} ${r.url()}`); });
  page.on('console', (m) => { if (m.type() === 'error' && !/WebSocket/.test(m.text()) && !probe(m.location()?.url)) errors.push(`${engine} console: ${m.text()}`); });
  const ev = (js) => page.evaluate(js);
  const shot = async (name) => { const file = path.join(SHOTS, `${engine}-${String(++step).padStart(2, '0')}-${name}.png`); await page.screenshot({ path: file }); console.log('  📷', file); };
  const clickEl = async (js) => {
    const b = await ev(`(() => { const e = ${js}; if (!e) return null; e.scrollIntoView({ block: 'center' }); const r = e.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
    if (!b) throw new Error('找不到元素：' + js);
    await page.mouse.click(b.x, b.y);
  };
  const lastClip = () => ev('window.__clip[window.__clip.length - 1] || null');
  try {
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`, { waitUntil: 'load' });
    await until(() => ev(`document.documentElement?.dataset.ready === '1'`), '页面就绪', 40000);
    if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, null, { focus: true })`);
    await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws.id)}`), '测试工作区');
    await ev(CLIPBOARD_SPY);
    const agent = (profile, cwd) => ev(`(async () => { const i = await __loom.term.newAgent(${JSON.stringify(profile)}, ${JSON.stringify(cwd)}); return { id: i.id, run: i.agent?.run }; })()`);
    const claude = await agent('FakeClaude', claudeCwd);
    const codex = await agent('FakeCodex', codexCwd);
    for (const [a, name] of [[claude, 'Claude'], [codex, 'Codex']]) {
      await until(async () => (await api('GET', `/api/agents/${a.run}/answer`)).text.length > 12000, `${name} 回答已写入会话记录`);
      await until(() => ev(`__loom.app.agents.get(${JSON.stringify(a.run)})?.engine`), `${name} 卡片到页面`);
    }

    const caps = (await api('GET', '/api/health')).capabilities || [];
    const hasExtensions = caps.includes('ext');
    // FT80-02 needs the checkout's Codebase repository from the sidebar badge.
    if (hasExtensions) await until(() => ev(`import('/js/ext/mr.js').then((m) => m.codebaseRoots().some((r) => r.repo === 'ad/acme'))`), '侧栏徽标读到 Codebase 仓库');
    // 1. Pane menu → layer. The first DOM state of the dialog is recorded.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await ev(`(() => { window.__first = null; new MutationObserver((ms, o) => { const d = document.querySelector('.answer-dialog'); if (!d) return; o.disconnect();
      window.__first = { body: !!d.querySelector('.answer-body'), paths: d.querySelectorAll('.answer-path').length, commits: d.querySelectorAll('.answer-commit').length, times: d.querySelectorAll('.zoned-time').length, loading: !!d.querySelector('.loading, .spinner') }; }).observe(document.body, { childList: true, subtree: true }); return true; })()`);
    await until(() => ev(`import('/js/time-hints.js').then((m) => m.userZone() === 'Asia/Shanghai')`), '页面拿到用户时区');
    await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
    await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog')`), '本轮回答层打开');
    const first = await ev('window.__first');
    ok(first?.body && first.paths >= 1 && first.commits === 2 && first.times === 1 && !first.loading, `层第一次出现就是最终内容（回答、${first?.paths} 个路径链接、${first?.commits} 个提交链接、${first?.times} 个时间提示，无加载态）`);
    // FT91-01: the UTC time is underlined (dotted) and hovers in the user's zone; its text is the original.
    const time = await ev(`(() => { const t = document.querySelector('.answer-dialog .zoned-time'); t.dispatchEvent(new MouseEvent('mouseenter')); const cs = getComputedStyle(t);
      return { text: t.textContent, style: cs.textDecorationStyle, line: cs.textDecorationLine, title: t.title, around: t.parentElement.textContent.includes('额度于2026-11-03T17:45:00Z重置') }; })()`);
    ok(time.text === '2026-11-03T17:45:00Z' && time.around && time.style === 'dotted' && time.line.includes('underline'), `回答里的 UTC 时间虚线下划线、原文不变（${JSON.stringify(time)}）`);
    ok(/^= 11-04 01:45 周三（Asia\/Shanghai，用户时区）· \d+ 天前$/.test(time.title), `悬停换算成用户时区：${time.title}`);
    const view = await ev(`(() => { const d = document.querySelector('.answer-dialog');
      return { title: d.querySelector('h2').textContent, prompt: d.querySelector('.answer-prompt').textContent, summary: d.querySelector('.answer-process summary')?.textContent,
        open: d.querySelector('.answer-process').open, len: d.querySelector('.answer-body').textContent.length, last: d.querySelector('.answer-body li:last-child')?.textContent,
        heading: !!d.querySelector('.answer-body [role=heading]'), code: d.querySelector('.answer-body pre code')?.textContent,
        js: d.querySelectorAll('a[href^="javascript:" i]').length, note: !!d.querySelector('.answer-note'), tables: d.querySelectorAll('.answer-body .md-table-box .md-table-tools').length }; })()`);
    ok(view.prompt.includes('查一下 429') && view.title.startsWith('本轮回答'), '层顶部是本轮用户消息');
    ok(view.summary === '过程 · 1 条消息 · 1 个工具调用' && view.open === false, `本轮之前的过程折叠成一行：${view.summary}`);
    ok(view.len > 12000 && view.last === '第 699 条：上游 rate.go:699 返回 429，需要退避重试', `回答超过 12000 字符截断仍完整（${view.len} 字符，最后一条在）`);
    ok(view.heading && view.code === 'if n > limit { return 429 }', 'Markdown 标题和代码块按结构渲染');
    ok(view.js === 0 && !view.note, 'javascript: 链接保持文本；回答已结束不提示「还在继续」');
    ok(view.tables === 1, '回答里的表格在本轮回答层里也带复制按钮（FT41-01）');
    // FT80-02: the bare !1651 is completed with the checkout's repository and opens the MR menu.
    const mrLinks = await ev(`[...document.querySelectorAll('.answer-dialog .answer-link')].map((a) => [a.textContent, a.title])`);
    if (hasExtensions) {
      ok(JSON.stringify(mrLinks) === JSON.stringify([['!1651', '查看 MR ad/acme!1651']]), `回答里的「!1651」按仓库补全成链接（${JSON.stringify(mrLinks)}）`);
      await page.locator('.answer-dialog .answer-link').first().click();
      const mrMenu = await until(() => ev(`(() => { const m = document.querySelector('.menu'); return m && { header: m.querySelector('.mh')?.textContent, first: m.querySelector('[role^="menuitem"] .lbl')?.textContent }; })()`), 'MR 菜单');
      ok(mrMenu.header === 'ad/acme!1651' && mrMenu.first === '在 Argo 查看 MR !1651', `点开是现有 MR 菜单（${JSON.stringify(mrMenu)}）`);
      await page.keyboard.press('Escape');
      await until(() => ev(`!document.querySelector('.menu') && !!document.querySelector('.answer-dialog')`), 'Esc 只关菜单');
    } else {
      ok(!mrLinks.length && await ev(`document.querySelector('.answer-body').textContent.includes('!1651')`), '未加载代码托管扩展时，MR 编号保留原文');
    }
    await shot('answer-layer');

    // 2. 复制 Markdown inside the layer: the native text, byte for byte.
    await page.locator('.answer-dialog .answer-copy').click();
    await until(async () => (await lastClip())?.real, '层内复制完成');
    const inLayer = await lastClip();
    ok(inLayer.text === MD.claude, '层内「复制 Markdown」得到原文 Markdown（不是 TUI 渲染文字）');
    ok(inLayer.real === 'ok', `浏览器真实剪贴板接受了层内复制（${inLayer.real}）`);
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog')`), 'Esc 关闭本轮回答层');
    ok(true, 'Esc 关闭，界面上不留常驻面板');

    // 3. A path in the answer previews through the terminal's route.
    await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
    await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-path')`), '路径链接');
    ok(await ev(`document.querySelector('.answer-dialog .answer-path').title`) === `预览 ${report}`, '路径链接悬停写明会预览');
    await page.locator('.answer-dialog .answer-path').first().click();
    await until(() => ev(`!document.querySelector('.answer-dialog') && document.querySelector('.file-view-pane .file-image')?.naturalWidth === 1`), '点路径：层关闭、文件标签打开');
    ok(true, '回答里的路径在只读文件标签预览（和终端路径同一路由）');
    await ev(`window.loom.command('closeTab')`);
    await until(() => ev(`!document.querySelector('.file-view-pane .file-image')`), '关闭文件标签');

    // 4. Sidebar Agent row menu copies without opening anything.
    await page.locator(`[data-id="agent:${claude.id}"]`).click({ button: 'right' });
    await page.getByRole('menuitem', { name: '复制回答 Markdown' }).click();
    await until(async () => (await lastClip())?.real && (await lastClip()) !== null && (await ev('window.__clip.length')) === 2, '侧栏复制完成');
    const fromRow = await lastClip();
    ok(fromRow.how === 'write' && fromRow.text === MD.claude, '侧栏 Agent 行右键「复制回答 Markdown」：ClipboardItem 在点击内交出原文');
    ok(fromRow.real === 'ok', `浏览器真实剪贴板接受了先取数后写入的复制（${fromRow.real}）`);
    ok(await ev(`!document.querySelector('.answer-dialog')`), '侧栏复制不打开任何层');

    // 5. Command palette on the Codex pane (the other implementation).
    await ev(`__loom.term.focusTerminal(${JSON.stringify(codex.id)})`);
    await until(() => ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(codex.id)}).term.textarea`), 'Codex 终端获得焦点');
    await page.keyboard.press('Control+Shift+P');
    await until(() => ev(`!!document.querySelector('.palette input')`), '命令面板');
    await page.keyboard.type('复制 Agent 最后的回答');
    await until(() => ev(`[...document.querySelectorAll('.palette [role=option]')].some((o) => o.textContent.includes('复制 Agent 最后的回答'))`), '命令面板里有「复制 Agent 最后的回答」');
    await page.keyboard.press('Enter');
    await until(async () => (await ev('window.__clip.length')) === 3 && (await lastClip())?.real, '命令面板复制完成');
    const fromPalette = await lastClip();
    ok(fromPalette.text === MD.codex && fromPalette.real === 'ok', `命令面板复制 Codex 的回答原文（${fromPalette.real}）`);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(codex.id)})`);
    await clickEl(`__loom.term.paneOf(${JSON.stringify(codex.id)}).moreBtn`);
    await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-body')`), 'Codex 本轮回答层');
    ok(await ev(`!document.querySelector('.answer-dialog .answer-process') && document.querySelector('.answer-dialog .answer-body li:last-child')?.textContent.includes('第 699 条')`), 'Codex 回答完整、没有中间过程');
    ok(await ev(`document.querySelectorAll('.answer-dialog .answer-commit').length === 0`), 'Codex 的目录不是 git 仓库：同样的提交号不成链接');
    ok(await ev(`!document.querySelector('.answer-dialog .answer-link')`), 'Codex 的目录不在 Codebase 仓库里：「!1651」保持文本（FT80-02）');
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog')`), '关闭 Codex 回答层');

    // 5b. FT2-03: 「转给其他 Agent…」 from the layer and from the sidebar row:
    // a target menu (the other Agent, 默认), then one reference chip in that
    // Agent's composer with the native Markdown and 「〈A〉· 最后回答」; nothing sent.
    {
      const chip = (id) => `${'__loom.term.paneOf(' + JSON.stringify(id) + ')'}.el.querySelector('.dq-box-main .ac-quote')`;
      const sent = async (run) => (await api('GET', `/api/agents/${run}/queue`)).items?.length || 0;
      const before = await sent(codex.run);
      await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
      await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
      await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
      await until(() => ev(`!!document.querySelector('.answer-dialog .answer-forward:not(:disabled)')`), '层里的「转给其他 Agent…」');
      await page.locator('.answer-dialog .answer-forward').click();
      const menu = await until(() => ev(`(() => { const m = document.querySelector('.menu'); return m && { head: m.querySelector('.mh')?.textContent, rows: [...m.querySelectorAll('[role=menuitem]')].map((b) => b.dataset.itemKey + '|' + b.textContent) }; })()`), '目标菜单');
      ok(!(await ev(`!!document.querySelector('.answer-dialog')`)) && menu.head === '转给哪个 Agent' && menu.rows.length === 1 && menu.rows[0].startsWith('quote-to:' + codex.id) && menu.rows[0].includes('默认 · 最近交互'), `目标菜单只列另一个 Agent、标默认，层已关（${JSON.stringify(menu)}）`);
      await page.locator('.menu [role=menuitem]').first().click();
      await until(() => ev(`!!${chip(codex.id)}`), 'Codex 输入框里的引用块');
      const got = await ev(`(() => { const c = ${chip(codex.id)}; return { label: c.textContent, title: c.querySelector('.ac-name').title }; })()`);
      ok(got.label.includes('回答 · ') && got.title.includes('· 最后回答'), `引用块来源「〈A〉· 最后回答」（${got.label}）`);
      const text = await ev(`import('/js/code-context.js').then((m) => m.pinnedCodeContexts(${JSON.stringify(codex.id)}).map((e) => e.text))`);
      ok(text.length === 1 && text[0].startsWith('以下引用自「') && text[0].includes(MD.claude), '引用块内容是 Claude 回答的原文 Markdown（FT2-02）');
      await sleep(300);
      ok(await sent(codex.run) === before, '没有自动发送（Codex 的队列不变）');
      await ev(`${chip(codex.id)}.querySelector('.ac-clear').click()`);
      await until(() => ev(`!${chip(codex.id)}`), '× 删掉引用块');
      // The sidebar row: the Codex answer to Claude.
      await page.locator(`[data-id="agent:${codex.id}"]`).click({ button: 'right' });
      await page.getByRole('menuitem', { name: '转给其他 Agent…' }).click();
      await until(() => ev(`!!document.querySelector('.menu [data-item-key="quote-to:${claude.id}"]')`), '侧栏右键的目标菜单');
      await page.locator(`.menu [data-item-key="quote-to:${claude.id}"]`).click();
      await until(() => ev(`!!${chip(claude.id)}`), 'Claude 输入框里的引用块');
      const back = await ev(`import('/js/code-context.js').then((m) => m.pinnedCodeContexts(${JSON.stringify(claude.id)}).map((e) => e.text))`);
      ok(back.length === 1 && back[0].includes(MD.codex), '侧栏 Agent 行右键「转给其他 Agent…」把 Codex 的回答放进 Claude 的输入框');
      await shot('forward-answer');
      await ev(`${chip(claude.id)}.querySelector('.ac-clear').click()`);
      await until(() => ev(`!${chip(claude.id)}`), '清掉引用块');
    }

    // 6. FT41-01: the terminal menu's 「查看回答里的表格」 renders the answer's
    // table from the native text; a header click sorts; TSV keeps that order.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    const screen = await ev(`(() => { const r = __loom.term.paneOf(${JSON.stringify(claude.id)}).term.element.getBoundingClientRect(); return { x: r.left + 40, y: r.top + 40 }; })()`);
    await page.mouse.click(screen.x, screen.y, { button: 'right' });
    await page.getByRole('menuitem', { name: '查看回答里的表格' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .md-table table')`), '表格层打开');
    const table = await ev(`(() => { const d = document.querySelector('.answer-dialog'), th = d.querySelector('.md-table th'), num = d.querySelectorAll('.md-table th')[1];
      return { title: d.querySelector('h2').textContent, n: d.querySelectorAll('.md-table-box').length, sticky: getComputedStyle(th).position,
        align: getComputedStyle(d.querySelector('.md-table td.num') || th).textAlign, numHead: num.classList.contains('num'), list: !!d.querySelector('.answer-body') }; })()`);
    ok(table.n === 1 && !table.list && table.title.startsWith('回答里的表格（1）'), `只列出回答里的表格：${table.title}`);
    ok(table.sticky === 'sticky' && table.align === 'right' && table.numHead, '表头固定，数字列右对齐');
    await page.locator('.answer-dialog .md-table th').nth(1).locator('button').click();
    ok(await ev(`[...document.querySelectorAll('.answer-dialog .md-table tbody tr td:first-child')].map((td) => td.textContent).join(',')`) === '实验 B,对照,实验 A', '点 CTR 表头按数值升序（只在本层内）');
    await page.getByRole('button', { name: '复制为表格（TSV）' }).click();
    await until(async () => (await lastClip())?.text?.startsWith('实验组'), '复制 TSV');
    ok((await lastClip()).text === '实验组\tCTR\t收入\n实验 B\t1.05%\t1,250\n对照\t1.20%\t1,000\n实验 A\t1.35%\t980', '「复制为表格（TSV）」按当前排序给出制表符分隔的单元格');
    await page.getByRole('button', { name: '复制 Markdown' }).click();
    await until(async () => (await lastClip())?.text?.startsWith('|'), '复制表格 Markdown');
    ok((await lastClip()).text === TABLE.join('\n'), '「复制 Markdown」是表格原文');
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog')`), '关闭表格层');

    if (hasExtensions) {
      // 7. FT40-01/02: the session pane's 「实例上执行的命令…」 lists the calls,
      // groups the repeated one, compares it with the run before, masks the credential.
      await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(claude.run)})`);
      await until(() => ev(`[...document.querySelectorAll('.ic-open')].some((b) => b.offsetParent)`), '会话页里的「实例上执行的命令…」');
      await page.locator('.ic-open:visible').first().click();
      await until(() => ev(`!!document.querySelector('.ic-dialog .ic-run')`), '实例命令层');
      const ic = await ev(`(() => { const d = document.querySelector('.ic-dialog');
        return { title: d.querySelector('h2').textContent, text: d.textContent, groups: [...d.querySelectorAll('.ic-group-head')].map((g) => g.textContent),
          runs: d.querySelectorAll('.ic-run').length, on: d.querySelector('.ic-run.on')?.textContent, out: d.querySelector('.ic-text')?.textContent,
          note: d.querySelector('.ic-note')?.textContent || '', bad: [...d.querySelectorAll('.ic-run.bad .ic-state')].map((x) => x.textContent) }; })()`);
      ok(ic.title.includes('（5）') && ic.runs === 5, `五次调用都在：${ic.title}`);
      ok(ic.groups.length === 1 && /重复 2 次 · 首次 .+ · 最近 /.test(ic.groups[0]) && ic.groups[0].includes('tail -n 3'), `同一条命令归成一组：${ic.groups[0]}`);
      ok(ic.on.includes('+1 行') && ic.out === 'style_id=1 a\nstyle_id=2 b\nstyle_id=7 新出现\n', '默认选中最近一次：解转义后的输出，标「+1 行」');
      ok(ic.bad.includes('命令超时'), '失败码显示中文（命令超时）');
      ok(!ic.text.includes('SECRETVALUE42') && ic.note.includes('已隐去 1 条'), '命令里的 token 在 Argo 里就被隐去，层上写明');
      await page.getByRole('button', { name: '对比上次' }).click();
      ok(await ev(`[...document.querySelectorAll('.ic-dialog .ic-line.new')].map((l) => l.textContent).join('|')`) === 'style_id=7 新出现', '对比上次：只高亮新增的那一行');
      await page.getByRole('button', { name: '输出', exact: true }).click();
      await page.locator('.ic-dialog .ic-filter').fill('STYLE_ID=2');
      ok(await ev(`document.querySelector('.ic-dialog .ic-text').textContent`) === 'style_id=2 b', '过滤输出（不区分大小写）');
      await shot('instance-commands');
      await page.keyboard.press('Escape');
      await until(() => ev(`!document.querySelector('.ic-dialog')`), '关闭实例命令层');

      // 7b. FT40-03: a job id on a `gpcp sdp` terminal line is a link; its menu
      // lists that job's calls of the workspace's Agents by time, each with its
      // Agent. FT40-04: a row copies its Bash command verbatim and puts it into
      // a new shell terminal without running it (bash: bracketed paste).
      await ev(`__loom.agents.closeDrawer(false); __loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
      fs.rmSync(path.join(HOME, 'ran-mark'), { force: true });
      await ev(`new Promise((r) => __loom.term.paneOf(${JSON.stringify(claude.id)}).term.write('\\r\\n$ extcli gpcp sdp command execute --job-id 1605069 --command uptime\\r\\n', r))`);
      await until(() => ev(`(async () => { const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active, all = [];
        for (let y = 1; y <= b.length; y++) await new Promise((r) => p.provideLinks(y, (x) => { all.push(...(x || [])); r(); }));
        window.__job = all.find((l) => l.text === '1605069'); return !!window.__job; })()`), '--job-id 1605069 是链接');
      await ev(`window.__job.activate(new MouseEvent('click', { clientX: 300, clientY: 300 }))`);
      await page.getByRole('menuitem', { name: '看这个诊断任务的命令记录' }).click();
      await until(() => ev(`!!document.querySelector('.ic-dialog .ic-run')`), '诊断任务的命令记录层');
      const job = await ev(`(() => { const d = document.querySelector('.ic-dialog');
        return { title: d.querySelector('h2').textContent, agents: [...d.querySelectorAll('.ic-run .ic-agent')].map((x) => x.textContent),
          cmds: [...d.querySelectorAll('.ic-run .ic-cmd')].map((x) => x.textContent), note: d.querySelector('.ic-note')?.textContent || '',
          on: d.querySelector('.ic-run.on .ic-cmd')?.textContent }; })()`);
      const agentName = await ev(`__loom.app.agents.get(${JSON.stringify(claude.run)}).title`);
      ok(job.title === '诊断任务 1605069 的命令记录（5）' && job.agents.length === 5 && job.agents.every((a) => a === agentName),
        `这个工作区的调用都在，每行带 Agent 名「${agentName}」：${job.title}`);
      ok(job.cmds[0].startsWith('grep -n "style id"') && job.cmds.at(-1).startsWith('tail -n 3') && job.on === job.cmds.at(-1), '按时间从早到晚排，默认选中最近一条');
      // The Codex is counted, not listed.
      ok(/读了这个工作区 1 个 Agent/.test(job.note) && /；1 个不是 Claude 的 Agent 没有读/.test(job.note), `写明读了哪些：${job.note}`);
      await shot('job-commands');
      await page.locator('.ic-dialog .ic-run').first().click({ button: 'right' });
      await page.getByRole('menuitem', { name: '复制命令原文' }).click();
      await until(async () => (await lastClip())?.text === MULTI && (await lastClip()).real, '复制命令原文');
      ok((await lastClip()).real === 'ok', '「复制命令原文」是会话记录里的 input.command，一字不改（多行、嵌套引号）');
      await page.locator('.ic-dialog .ic-run').first().click({ button: 'right' });
      await page.getByRole('menuitem', { name: '放进新终端（不执行）' }).click();
      await until(() => ev(`!document.querySelector('.ic-dialog')`), '放进新终端时关掉记录层');
      await until(() => ev(`document.querySelector('.toasts')?.textContent.includes('已放进新终端，没有执行')`), '命令已放进新终端', 15000);
      const fresh = await until(() => ev(`(() => { const p = __loom.term.focusedPane(); const b = p.term.buffer.active, lines = [];
        for (let y = 0; y < b.length; y++) lines.push(b.getLine(y).translateToString(true));
        const text = lines.join('\\n');
        return text.includes('head -1 /var/log/b.log') && text.includes('touch \"$HOME/ran-mark\"') ? { id: p.id, agent: !!p.agent, text } : null; })()`), '新终端收到整条命令的回显');
      ok(fresh.id !== claude.id && !fresh.agent && fresh.text.includes('head -1 /var/log/b.log') && fresh.text.includes('touch "$HOME/ran-mark"'), '新开的 shell 终端里有整条命令（三行）');
      await sleep(800);
      ok(!fs.existsSync(path.join(HOME, 'ran-mark')), '没有按回车：命令一行都没执行');
      await page.keyboard.press('Enter');
      await until(() => fs.existsSync(path.join(HOME, 'ran-mark')), '用户自己按回车后命令执行');
      ok(true, '用户按回车后整条命令才执行（第二行留下了标记文件）');
      await shot('job-command-in-terminal');
      // The shell can go away between the click and the write: nothing is
      // written and the toast says so. The new bash waits in its rc file while
      // the test removes that terminal.
      const known = new Set((await api('GET', `/api/terminals?ws=${ws.id}`)).map((t) => t.id));
      for (const rc of ['.bashrc', '.bash_profile']) fs.writeFileSync(path.join(HOME, rc), 'sleep 2\n');
      await ev(`window.__job.activate(new MouseEvent('click', { clientX: 300, clientY: 300 }))`);
      await page.getByRole('menuitem', { name: '看这个诊断任务的命令记录' }).click();
      await until(() => ev(`!!document.querySelector('.ic-dialog .ic-run')`), '再次打开命令记录层');
      await page.getByRole('button', { name: '放进新终端（不执行）' }).click();
      const gone = await until(async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).find((t) => !known.has(t.id) && !t.agent), '第二个新终端');
      for (const rc of ['.bashrc', '.bash_profile']) fs.rmSync(path.join(HOME, rc));
      await api('DELETE', `/api/terminals/${gone.id}`);
      await until(() => ev(`document.querySelector('.toasts')?.textContent.includes('新终端已经关闭，命令没有写入')`), '终端在写入前关掉', 15000);
      ok(true, '写入前新终端已关闭：不写入，提示「新终端已经关闭，命令没有写入」');
      await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(codex.run)})`);
      await sleep(500);
      ok(await ev(`![...document.querySelectorAll('.ic-open')].some((b) => b.offsetParent)`), 'Codex Agent 的会话页没有这个入口（只读 Claude 记录）');
    } else {
      await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(claude.run)})`);
      await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(claude.id)})`), '可打开普通会话');
      ok(!await ev(`!!document.querySelector('.ic-open')`), '无扩展时会话面板没有实例命令入口');
    }

    // 8. FT17-03: a terminal path's menu and peek copy its Codebase link (loomd builds it).
    await ev(`__loom.agents.closeDrawer(false); __loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await ev(`new Promise((r) => __loom.term.paneOf(${JSON.stringify(claude.id)}).term.write('\\r\\n问题在 src/rate.go:3\\r\\n', r))`);
    const linkOf = async () => until(() => ev(`(async () => { const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active, all = [];
      for (let y = 1; y <= b.length; y++) all.push(...await p.linksOf(y));
      window.__rate = all.find((l) => l.text === 'src/rate.go:3'); return !!window.__rate; })()`), 'src/rate.go:3 是链接');
    await linkOf();
    await ev(`window.__rate.activate(new MouseEvent('click', { clientX: 300, clientY: 300 }))`);
    if (hasExtensions) {
      await page.getByRole('menuitem', { name: '复制 Codebase 链接' }).click();
      await until(async () => (await lastClip())?.text?.startsWith('https://'), '复制 Codebase 链接');
      const want = `https://code.example.com/ad/acme/blob/${SHA}/src/rate.go#L3`;
      ok((await lastClip()).text === want && (await lastClip()).how === 'write', '文件菜单「复制 Codebase 链接」：固定 HEAD 的 blob 链接带行号，点击内交给剪贴板');
      ok((await lastClip()).real === 'ok', `浏览器真实剪贴板接受了先取数后写入的链接（${(await lastClip()).real}）`);
      await until(() => ev(`document.querySelector('.toasts')?.textContent.includes('这个提交还没有推送')`), '未推送提醒');
      ok(true, '提交未推送时写明链接打不开');
    } else {
      await page.getByRole('menuitem', { name: '复制路径', exact: true }).click();
      await until(async () => (await lastClip())?.text === path.join(claudeCwd, 'src/rate.go'), '本地检出可以复制文件的绝对路径');
    }
    await ev(`window.__rate.hover(new MouseEvent('mousemove', { clientX: 300, clientY: 300 }))`);
    await until(() => ev(`!!document.querySelector('.code-peek .peek-line.on')`), '显示路径速览');
    if (hasExtensions) await until(() => ev(`[...document.querySelectorAll('.code-peek button')].some((b) => b.textContent === '复制 Codebase 链接')`), '速览里的 Codebase 链接');
    ok(await ev(`document.querySelector('.code-peek .peek-line.on')?.textContent`) === '3func Limit() int { return 429 }', '速览标出第 3 行');
    // FT131-01: 「引用给 Agent…」 on the same path: menu and peek; the path's own
    // Agent is the default, another one can be picked; path:line + the
    // peek's 11 lines without numbers, from that Agent's reply; nothing sent.
    {
      const chipText = (id) => ev(`import('/js/code-context.js').then((m) => m.pinnedCodeContexts(${JSON.stringify(id)}).map((e) => e.text))`);
      const peekCode = await ev(`[...document.querySelectorAll('.code-peek .peek-tx')].map((x) => x.textContent === ' ' ? '' : x.textContent).join('\\n')`);
      await ev(`[...document.querySelectorAll('.code-peek button')].find((b) => b.textContent === '引用给 Agent…').click()`);
      const menu = await until(() => ev(`(() => { const m = document.querySelector('.menu'); return m && [...m.querySelectorAll('[role=menuitem]')].map((b) => b.dataset.itemKey + '|' + b.textContent); })()`), '速览「引用给 Agent…」的目标菜单');
      ok(menu.length === 2 && menu[0].startsWith('quote-to:' + claude.id) && menu[0].includes('默认 · 路径所在的 Agent') && menu[1].startsWith('quote-to:' + codex.id), `默认是路径所在终端的 Agent，可改选（${JSON.stringify(menu)}）`);
      await page.locator(`.menu [data-item-key="quote-to:${codex.id}"]`).click();
      await until(async () => (await chipText(codex.id)).length === 1, 'Codex 输入框里的代码引用');
      const [text] = await chipText(codex.id);
      ok(/^以下引用自 FakeClaude「.+」 的回复 提到的 /.test(text) && text.includes(`的回复 提到的 ${claudeCwd}/src/rate.go:3：`) && text.includes('\n' + peekCode + '\n') && !/^\s*\d+func/m.test(text), `内容是 路径:行号 + 速览那几行（无行号列）：${text.split('\n')[0]}`);
      ok(peekCode.split('\n').length <= 11, `速览最多 11 行（${peekCode.split('\n').length}）`);
      await ev(`__loom.term.paneOf(${JSON.stringify(codex.id)}).el.querySelector('.dq-box-main .ac-quote .ac-clear').click()`);
      await ev(`window.__rate.activate(new MouseEvent('click', { clientX: 300, clientY: 300 }))`);
      await page.getByRole('menuitem', { name: '引用给 Agent…' }).click();
      await until(() => ev(`!!document.querySelector('.menu [data-item-key="quote-to:${claude.id}"]')`), '文件菜单「引用给 Agent…」的目标菜单');
      await page.keyboard.press('Enter'); // the default, focused first
      await until(async () => (await chipText(claude.id)).length === 1, '默认目标：路径所在的 Claude');
      ok(true, '文件菜单「引用给 Agent…」回车即放进路径所在 Agent 的输入框');
      await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).el.querySelector('.dq-box-main .ac-quote .ac-clear').click()`);
    }
    // 9. FT80-01: commit ids loomd confirms are links in the answer and the
    // terminal; the menu reviews (refs <sha>^ → <sha>), copies, opens Codebase.
    await ev(`(() => { window.__opened = []; window.open = (u) => { __opened.push(u); return null; }; return true; })()`);
    // The off-line fixture has no editor distribution. Review now waits for
    // a ready frame before emitting review-open. Exercise the real tab routing.
    await ev(`import('/js/vscode.js').then(m => m.setEditorHealth({ vscode: true }))`);
    await page.route('**/api/vscode/url?*', route => route.fulfill({ json: {
      url: '/vscode/?fixture=review', scope: '/fixture/review.code-workspace', folders: [claudeCwd], ready: true,
    } }));
    await page.route(/\/vscode\/.*\?fixture=review$/, route => route.fulfill({ contentType: 'text/html', body: '<title>Review fixture</title>' }));
    await ev(`(async () => { (await import('/js/caps.js')).setCaps(${JSON.stringify([...new Set([...caps, 'editor'])])}); window.__review = []; __loom.bus.on('review-open', (x) => __review.push(x)); return true; })()`);
    await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
    await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-commit')`), '回答里的提交链接');
    const links = await ev(`[...document.querySelectorAll('.answer-dialog .answer-commit')].map((a) => ({ text: a.textContent, title: a.title }))`);
    ok(links.length === 2 && links[0].text === SHA.slice(0, 9) && links[1].text === ROOT.slice(0, 7), `只有存在的两个提交成链接，${FAKE_SHA} 保持文本`);
    ok(new RegExp(`^${SHA.slice(0, 9)} 修复：限流退避 · fixture · \\d{2}:\\d{2}，`).test(links[0].title), `悬停写短号、标题、作者和时间（今天只写钟点）：${links[0].title}`);
    await page.locator('.answer-dialog .answer-commit').first().click();
    const items = await until(() => ev(`(() => { const m = document.querySelector('.menu[aria-label="提交操作"]'); return m && [...m.querySelectorAll('[role^=menuitem]')].map((b) => b.textContent.trim()); })()`), '提交菜单');
    ok(items.join('|') === '审阅这个提交|复制完整提交号' + (hasExtensions ? '|在 Codebase 打开' : ''), `提交菜单：${items.join('、')}`);
    await page.getByRole('menuitem', { name: '复制完整提交号' }).click();
    await until(async () => (await lastClip())?.text === SHA && (await lastClip()).real, '复制完整提交号');
    ok((await lastClip()).real === 'ok', '「复制完整提交号」得到 40 位提交号');
    for (const [i, base] of [[1, '4b825dc642cb6eb9a060e54bf8d69288fbee4904'], [0, ROOT]]) {
      if (!(await ev(`!!document.querySelector('.answer-dialog')`))) {
        await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
        await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
        await until(() => ev(`!!document.querySelector('.answer-dialog .answer-commit')`), '回答里的提交链接');
      }
      await page.locator('.answer-dialog .answer-commit').nth(i).click();
      await page.getByRole('menuitem', { name: '审阅这个提交' }).click();
      const r = await until(() => ev(`window.__review.pop()`), '审阅请求');
      const head = i ? ROOT : SHA;
      ok(r.repo === claudeCwd && r.label === `引用对比 · ${path.basename(claudeCwd)} · ${base} ↔ ${head}` && !(await ev(`!!document.querySelector('.answer-dialog')`)),
        `「审阅这个提交」关闭回答层，refs 审阅 ${i ? '空树（根提交）' : '父提交'} → 提交：${r.label}`);
    }
    await ev(`(async () => { (await import('/js/caps.js')).setCaps(${JSON.stringify(caps)}); return true; })()`);
    // The terminal: one batch check for the row, only the real one underlined.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await ev(`new Promise((r) => __loom.term.paneOf(${JSON.stringify(claude.id)}).term.write('\\r\\n回滚 ${SHA.slice(0, 7)}，${FAKE_SHA} 不存在\\r\\n', r))`);
    const term = await until(() => ev(`(async () => { const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active, all = [];
      for (let y = 1; y <= b.length; y++) all.push(...await p.linksOf(y));
      window.__commit = all.find((l) => l.text === ${JSON.stringify(SHA.slice(0, 7))}); return window.__commit ? all.map((l) => l.text) : null; })()`), '终端里的提交链接');
    ok(!term.includes(FAKE_SHA), `终端里只有存在的提交成链接（${term.filter((t) => /^[0-9a-f]+$/.test(t)).join('、')}）`);
    await ev(`window.__commit.hover()`);
    ok((await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).host.title`)).startsWith(`${SHA.slice(0, 9)} 修复：限流退避 · fixture`), '终端提交链接悬停写短号和标题');
    await ev(`window.__commit.leave(); window.__commit.activate(new MouseEvent('click', { clientX: 300, clientY: 300 }))`);
    if (hasExtensions) {
      await page.getByRole('menuitem', { name: '在 Codebase 打开' }).click();
      ok((await ev('window.__opened')).join() === `https://code.example.com/ad/acme/commit/${SHA}`, '「在 Codebase 打开」打开该提交的 Codebase 页面');
    } else {
      await page.getByRole('menuitem', { name: '复制完整提交号' }).click();
      await until(async () => (await lastClip())?.text === SHA, '终端提交菜单复制完整提交号');
    }
    await until(() => ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(claude.id)}).term.textarea`), '菜单操作后焦点回到终端');
    ok(true, '菜单操作后焦点回到终端');

    // FT69-01/02 in the Agent pane: Chinese double-click, tidy copy, 「复制原样」.
    const CP = `__loom.term.paneOf(${JSON.stringify(claude.id)})`;
    await ev(`new Promise((r) => ${CP}.term.write('\\r\\n⏺ 问题出在广告请求的缓存命中率，建议先看指标   \\r\\n  第二行 see web/a.go   \\r\\n  ⎿  Read 3 files\\r\\n', r))`);
    const at = await ev(`(() => { const t = ${CP}.term, b = t.buffer.active;
      let row = -1; for (let y = b.length - 1; y >= 0; y--) if (b.getLine(y).translateToString(true).startsWith('⏺ 问题')) { row = y; break; }
      t.scrollToLine(Math.max(0, row - 2));
      const r = ${CP}.host.querySelector('.xterm-screen').getBoundingClientRect(), w = r.width / t.cols, h = r.height / t.rows;
      const xy = (col, dy = 0) => ({ x: r.left + (col + 0.5) * w, y: r.top + (row - b.viewportY + dy + 0.5) * h });
      const line = b.getLine(row), cell = b.getNullCell(); let col = -1;
      for (let x = 0; x < t.cols; x++) if (line.getCell(x, cell).getChars() === '命') { col = x; break; }
      return { row, han: xy(col + 1), path: xy(13, 1) };
    })()`);
    await page.mouse.dblclick(at.han.x, at.han.y);
    const word = await until(() => ev(`${CP}.term.getSelection() || null`), '双击中文选中');
    ok(['命中率', '命中'].includes(word), `FT69-01 双击中文选中一个词，不是整句：「${word}」`);
    await page.mouse.dblclick(at.path.x, at.path.y);
    ok((await ev(`${CP}.term.getSelection()`)) === 'web/a.go', `FT69-01 ASCII 路径仍按 xterm 的规则整段选中：「${await ev(`${CP}.term.getSelection()`)}」`);
    // ⌘C reaches xterm's textarea as a copy event; this one carries its own DataTransfer.
    const copyEvent = () => ev(`(() => { const dt = new DataTransfer(); ${CP}.term.textarea.dispatchEvent(new ClipboardEvent('copy', { clipboardData: dt, bubbles: true, cancelable: true })); return dt.getData('text/plain'); })()`);
    await ev(`${CP}.term.selectLines(${at.row}, ${at.row + 2})`);
    const tidy = await copyEvent();
    ok(tidy === '问题出在广告请求的缓存命中率，建议先看指标\n第二行 see web/a.go\n   Read 3 files', `FT69-02 Agent 终端复制多行：去掉 ⏺/⎿、共同缩进和行尾空格：${JSON.stringify(tidy)}`);
    await ev(`${CP}.term.select(2, ${at.row}, 6)`);
    ok((await copyEvent()) === '问题出', 'FT69-02 单行选区原样复制（xterm 自己的复制）');
    await ev(`${CP}.term.selectLines(${at.row}, ${at.row + 2})`);
    const box = await ev(`(() => { const r = ${CP}.host.getBoundingClientRect(); return { x: r.left + 40, y: r.top + 40 }; })()`);
    await page.mouse.click(box.x, box.y, { button: 'right' });
    await ev('window.__clip.length = 0');
    await page.getByRole('menuitem', { name: '复制原样' }).click();
    const raw = await until(() => ev('window.__clip[0]?.text'), '复制原样');
    ok(raw.startsWith('⏺ 问题出在') && raw.includes('\n  ⎿  Read 3 files'), `FT69-02 右键「复制原样」保留 TUI 原样：${JSON.stringify(raw)}`);
    await ev(`${CP}.term.selectLines(${at.row}, ${at.row + 2})`);
    await page.mouse.click(box.x, box.y, { button: 'right' });
    await ev('window.__clip.length = 0');
    await page.getByRole('menuitem', { name: '复制选中内容' }).click();
    ok((await until(() => ev('window.__clip[0]?.text'), '复制选中内容')) === tidy, 'FT69-02 右键「复制选中内容」和 ⌘C 一样是整理后的文字');
    // FT124-03 ③: the composer shows dots while presenting when it holds a credential.
    const present = (on) => ev(`(() => { window.loomNative = { ...(window.loomNative || {}), presentation: ${on} }; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'presentation', on: ${on} } })); return true; })()`);
    const taSel = `document.querySelector('[data-term="${claude.id}"] .dq-input')`;
    const typeIn = (v) => ev(`(() => { const t = ${taSel}; t.value = ${JSON.stringify(v)}; t.dispatchEvent(new Event('input', { bubbles: true })); return true; })()`);
    await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(claude.id)}, true, { focus: false }))`);
    await until(() => ev(`!!${taSel}`), 'composer open');
    await present(true);
    await typeIn('curl -H "Authorization: Bearer abcdef123456" https://bam');
    await until(() => ev(`${taSel}.classList.contains('mask-secret')`), '输入框里的密钥遮住', 5000);
    ok((await ev(`getComputedStyle(${taSel}).webkitTextSecurity`)) === 'disc' && (await ev(`${taSel}.value`)).includes('abcdef123456'), 'FT124-03 演示中输入框含密钥时整段显示为圆点，内容不变');
    await typeIn('普通消息');
    await until(() => ev(`!${taSel}.classList.contains('mask-secret')`), '不含密钥时恢复', 5000);
    await typeIn('token=abcdef123456');
    await until(() => ev(`${taSel}.classList.contains('mask-secret')`), 'again', 5000);
    await present(false);
    await until(() => ev(`!${taSel}.classList.contains('mask-secret')`), '退出演示恢复', 3000);
    ok(true, 'FT124-03 输入框：不含密钥不遮，退出演示立即恢复');
    await typeIn('');
    // 10. FT76-01: Claude waits for its plan to be approved. The session pane
    // names the plan, 「查看计划」 shows it in the same Markdown layer read
    // from the record, copies it, and only leads to the terminal (D69).
    const planner = await agent('FakePlan', claudeCwd);
    await until(() => ev(`__loom.app.agents.get(${JSON.stringify(planner.run)})?.ask?.plan === 'toolu_plan'`), '计划等待批准');
    await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(planner.run)})`);
    const askBox = await until(() => ev(`(() => { const b = [...document.querySelectorAll('.ask')].find((x) => x.offsetParent); return b && { title: b.querySelector('b').textContent, q: b.querySelector('.q').textContent, note: b.querySelector('.ask-note')?.textContent, buttons: [...b.querySelectorAll('button')].map((x) => x.textContent) }; })()`), '会话面板「等你回答」');
    ok(/^等你批准(?:等了 .+)?$/.test(askBox.title) && askBox.q === '批准计划：修复限流退避' && askBox.buttons.join('|') === '查看计划|去终端批准', `「等你批准」（FT62-02）写计划标题，只有「查看计划」「去终端批准」：${JSON.stringify(askBox)}`);
    // FT137-02: with a same-titled Agent the layer names it as the sidebar row does.
    const twin = '修复限流（同名）';
    for (const a of [claude, planner]) await api('PUT', `/api/agents/${a.run}`, { title: twin });
    const rowNames = await until(() => ev(`(() => { const t = [...document.querySelectorAll('.agent-row')].map((r) => (r.title || '').split('\\n')[0]).filter((t) => t.startsWith(${JSON.stringify(twin + ' · ')}));
      return t.length === 2 ? t : null; })()`), '同名 Agent 在侧栏带后缀');
    await page.locator('.ask:visible').getByRole('button', { name: '查看计划' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-body')`), '计划层打开');
    const planView = await ev(`(() => { const d = document.querySelector('.answer-dialog');
      return { title: d.querySelector('h2').textContent, heading: d.querySelector('.answer-body [role=heading]')?.textContent, items: [...d.querySelectorAll('.answer-body li')].map((li) => li.textContent),
        path: d.querySelector('.answer-body .answer-path')?.textContent, foot: [...d.querySelectorAll('footer button')].map((b) => b.textContent) }; })()`);
    ok(planView.title.startsWith('计划') && planView.heading === '修复限流退避' && planView.items.length === 2 && planView.path === 'src/rate.go:3', `计划按 Markdown 渲染，路径成链接：${JSON.stringify(planView)}`);
    ok(rowNames.includes(planView.title.slice('计划 · '.length)), `计划层标题和侧栏同名后缀一致：${planView.title} / ${rowNames.join(' | ')}`);
    ok(planView.foot.join('|') === '去终端批准', '弹层底部只有「去终端批准」，没有批准按钮');
    await shot('plan-layer');
    await page.locator('.answer-dialog .answer-copy').click();
    await until(async () => (await lastClip())?.text === PLAN && (await lastClip()).real, '复制计划');
    ok((await lastClip()).real === 'ok', '「复制 Markdown」得到计划原文');
    await page.locator('.answer-dialog footer').getByRole('button', { name: '去终端批准' }).click();
    await until(() => ev(`!document.querySelector('.answer-dialog') && document.activeElement === __loom.term.paneOf(${JSON.stringify(planner.id)}).term.textarea`), '去终端批准：层关闭、焦点到 Agent 终端');
    ok(true, '「去终端批准」关闭层并切到这个 Agent 的终端');

    // 11. FT93-01: step back through the turns, mark conclusions (one only the
    // selected part), list them in the session pane, copy all, jump back.
    const transcriptBefore = fs.readFileSync(claudeTranscript(), 'utf8');
    await ev(`__loom.agents.closeDrawer(false); __loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
    await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-nav')`), '回答层有上一轮/下一轮');
    const navOf = () => ev(`(() => { const d = document.querySelector('.answer-dialog');
      return { title: d.querySelector('h2').textContent, turn: d.querySelector('.answer-turn')?.textContent, prompt: d.querySelector('.answer-prompt').textContent,
        body: d.querySelector('.answer-body')?.textContent || '', stray: [...d.querySelector('.answer').childNodes].some((n) => n.nodeType !== 1), prev: d.querySelector('[data-nav=prev]').disabled, next: d.querySelector('[data-nav=next]').disabled }; })()`);
    let nav = await navOf();
    ok(nav.turn === '2/2' && !nav.prev && nav.next && nav.title.startsWith('本轮回答'), `打开时是最近一轮（${nav.turn}），「下一轮」不可用`);
    await ev(`(() => { window.__swaps = []; const d = document.querySelector('.answer-dialog .body');
      new MutationObserver(() => window.__swaps.push({ head: !!d.querySelector('.answer-head'), empty: !!d.querySelector('.answer-empty, .loading, .spinner') })).observe(d, { childList: true, subtree: true }); return true; })()`);
    await page.getByRole('button', { name: '上一轮', exact: true }).click();
    await until(async () => (await navOf()).turn === '1/2', '切到第 1 轮');
    nav = await navOf();
    const swaps = await ev('window.__swaps');
    ok(nav.prompt.includes('看看实例日志') && nav.body === '看完了' && !nav.stray && nav.prev && rowNames.some((n) => nav.title === `第 1 轮回答 · ${n}`), `上一轮：第 1 轮的问题和回答，标题和侧栏同名后缀一致（${nav.title}）`);
    ok(swaps.length > 0 && swaps.every((x) => x.head && !x.empty), `切换时没有空白或加载态（${swaps.length} 次变更）`);
    await shot('answer-earlier-turn');
    await page.keyboard.press('ArrowRight');
    await until(async () => (await navOf()).turn === '2/2', '→ 回到第 2 轮');
    ok(await ev(`document.activeElement?.dataset.nav === 'prev'`), '→ 切换后焦点仍在回合按钮上');
    await page.locator('.answer-dialog .answer-keep').click();
    await until(() => ev(`document.querySelector('.toasts')?.textContent.includes('已记为结论（共 1 条）')`), '记为结论（整轮）');
    await page.keyboard.press('ArrowLeft');
    await until(async () => (await navOf()).turn === '1/2', '← 回到第 1 轮');
    await ev(`(() => { const t = document.querySelector('.answer-dialog .answer-body p').firstChild, r = document.createRange(); r.setStart(t, 0); r.setEnd(t, 2);
      getSelection().removeAllRanges(); getSelection().addRange(r); return true; })()`);
    await until(() => ev(`document.querySelector('.answer-dialog .answer-keep').textContent === '记选中部分'`), '选中文字后按钮写明只记选中部分');
    await page.locator('.answer-dialog .answer-keep').click();
    await until(() => ev(`document.querySelector('.toasts')?.textContent.includes('已把选中部分记为结论（共 2 条）')`), '记为结论（选中部分）');
    ok(true, '「记为结论」：整轮一条、选中部分一条');
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog')`), '关闭回答层');

    await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(claude.run)})`);
    await until(() => ev(`[...document.querySelectorAll('.cc-sec')].some((x) => x.offsetParent)`), '会话页的「结论」');
    const ccRows = () => ev(`[...document.querySelectorAll('.cc-sec')].find((x) => x.offsetParent) && [...[...document.querySelectorAll('.cc-sec')].find((x) => x.offsetParent).querySelectorAll('.cc-row')].map((r) => r.querySelector('.cc-q').textContent + '|' + r.querySelector('.cc-a').textContent)`);
    const listed = await ccRows();
    ok(listed.length === 2 && listed[0] === '看看实例日志|节选：看完' && listed[1].startsWith('查一下 429|结论 Claude 根因是 限流'), `结论按对话顺序列出，节选写明，回答去掉 Markdown 标记：${listed[1].slice(0, 30)}`);
    ok(await ev(`[...document.querySelectorAll('.cc-sec')].find((x) => x.offsetParent).querySelector('.count-pill').textContent`) === '2', '「结论」计数 2');
    await shot('conclusions');
    await page.locator('.cc-sec:visible .cc-copy').click();
    await until(async () => (await lastClip())?.text?.startsWith('- 问：'), '复制全部');
    const all = (await lastClip()).text;
    ok(all.startsWith('- 问：看看实例日志\n  答：看完\n- 问：查一下 429\n  答：# 结论\n') && all.endsWith('  - 第 699 条：上游 `rate.go:699` 返回 429，需要退避重试'), '「复制全部」是「- 问：… 答：…」Markdown 列表，回答原文缩进在条目里');
    await page.locator('.cc-sec:visible .cc-row').nth(0).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-body')`), '点结论打开回答层');
    nav = await navOf();
    ok(nav.turn === '1/2' && nav.body === '看完了', '点一条结论跳到那一轮的回答层');
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog')`), '关闭回答层');
    await page.locator('.cc-sec:visible .cc-row').nth(0).hover();
    await page.locator('.cc-sec:visible .cc-row').nth(0).locator('.cc-del').click();
    await until(async () => (await ccRows())?.length === 1, '删除一条结论');
    await page.locator('.toast .toast-action', { hasText: '撤销' }).click();
    await until(async () => (await ccRows())?.[0] === '看看实例日志|节选：看完', '撤销删除：放回原位');
    ok(true, '删除结论后可从提示里撤销，放回原来的位置');
    await page.locator('.cc-sec:visible .cc-row').nth(0).hover();
    await page.locator('.cc-sec:visible .cc-row').nth(0).locator('.cc-del').click();
    await until(async () => (await ccRows())?.length === 1, '再删一次');
    const stored = JSON.parse(fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom', 'sessions', claude.run, 'conclusions.json'), 'utf8'));
    ok(stored.items.length === 1 && stored.items[0].prompt === 'u1', '结论存在这个 run 的 Argo 状态目录里');
    ok(fs.readFileSync(claudeTranscript(), 'utf8') === transcriptBefore && git('status', '--porcelain') === '', '不改 CLI 会话记录，不写仓库');
    await page.locator('.cc-sec:visible .cc-row .cc-del').click();
    await until(() => ev(`![...document.querySelectorAll('.cc-sec')].some((x) => x.offsetParent)`), '没有结论时不显示这一段');
    ok(true, '删光后「结论」一段消失');
    // BG122-01: a broken conclusions file is set aside with a notice; marking works again at once.
    const ccFile = path.join(env.XDG_STATE_HOME, 'loom', 'sessions', claude.run, 'conclusions.json');
    fs.writeFileSync(ccFile, '{broken');
    await ev(`__loom.agents.closeDrawer(); __loom.agents.openDrawer(${JSON.stringify(claude.run)})`);
    await until(() => ev(`[...document.querySelectorAll('.cc-notice')].some((x) => x.offsetParent && x.textContent.includes('已隔离') && x.textContent.includes('argo state'))`), '结论文件坏了：提示已隔离与恢复办法');
    ok(fs.readdirSync(path.dirname(ccFile)).some((f) => f.startsWith('conclusions.json.invalid-')), '坏文件原样隔离在旁边');
    await shot('conclusions-notice');
    await ev(`__loom.agents.closeDrawer(false); __loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await clickEl(`__loom.term.paneOf(${JSON.stringify(claude.id)}).moreBtn`);
    await page.getByRole('menuitem', { name: '查看本轮回答' }).click();
    await until(() => ev(`!!document.querySelector('.answer-dialog .answer-keep')`), '回答层');
    await page.locator('.answer-dialog .answer-keep').click();
    await until(() => ev(`document.querySelector('.toasts')?.textContent.includes('已记为结论（共 1 条）')`), '隔离后照常记为结论');
    await page.keyboard.press('Escape');
    await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(claude.run)})`);
    await until(async () => (await ccRows())?.length === 1 && await ev(`![...document.querySelectorAll('.cc-notice')].some((x) => x.offsetParent)`), '新列表出现、提示消失');
    ok(true, '结论文件坏了不会卡住：隔离、提示、之后照常记');
    await page.keyboard.press('Escape');
    // FT36-01 / FT48-03: a compaction grows the card's Usage.Compactions, Claude
    // (compact_boundary) and Codex (ContextCompaction) alike, no hook; the pane
    // head says so once; the list holds the user's own words, newest first;
    // the ticked ones go in as one chip; a pinned one comes ticked next time.
    {
      const card = (a) => ev(`__loom.app.agents.get(${JSON.stringify(a.run)})?.usage?.compactions ?? -1`);
      const hint = (a) => `__loom.term.paneOf(${JSON.stringify(a.id)}).el.querySelector('.pane-head .pane-recall')`;
      const at = () => new Date().toISOString();
      const compactClaude = () => fs.appendFileSync(claudeTranscript(), JSON.stringify({ type: 'system', subtype: 'compact_boundary', uuid: 'cb' + Date.now(), compactMetadata: { trigger: 'auto' }, timestamp: at() }) + '\n');
      const rolloutDir = path.join(HOME, '.codex', 'sessions', '2026', '11', '05');
      const rollout = path.join(rolloutDir, fs.readdirSync(rolloutDir).find((f) => f.startsWith('rollout-')));
      const compactCodex = () => fs.appendFileSync(rollout, JSON.stringify({ timestamp: at(), type: 'event_msg', payload: { type: 'item_completed', item: { type: 'ContextCompaction' } } }) + '\n');
      await until(async () => (await card(claude)) >= 0 && (await card(codex)) >= 0, '卡片带压缩次数');
      ok(await ev(`${hint(claude)}.hidden && ${hint(codex)}.hidden`), '页面打开时不提示已有的压缩');
      const n0 = await card(claude);
      compactClaude();
      await until(async () => (await card(claude)) === n0 + 1, 'Claude 压缩次数加一');
      await until(() => ev(`!${hint(claude)}.hidden && ${hint(claude)}.textContent.includes('刚压缩过（第 ${n0 + 1} 次）· 回顾我的要求')`), 'Claude 窗格头的一次性提示');
      ok(await ev(`!document.querySelector('.modal, .dlg') && ${hint(codex)}.hidden`), '不弹窗，也不提示别的 Agent');
      const queued = async (run) => (await api('GET', `/api/agents/${run}/queue`)).items?.length || 0;
      const q0 = await queued(claude.run);
      await ev(`${hint(claude)}.querySelector('.pane-link').click()`);
      await until(() => ev(`!!document.querySelector('.recall-dialog .recall-row')`), '回顾我的要求');
      const rows = await ev(`[...document.querySelectorAll('.recall-dialog .recall-row')].map((r) => r.dataset.key + '|' + r.textContent)`);
      ok(rows.length === 2 && rows[0].includes('查一下 429') && rows[1].includes('看看实例日志'), `列出用户原话，最新在上（${JSON.stringify(rows)}）`);
      ok(await ev(`${hint(claude)}.hidden`), '提示点开后就消失（一次性）');
      await ev(`(() => { const r = document.querySelectorAll('.recall-dialog .recall-row')[1]; r.querySelector('input').click(); r.querySelector('.recall-pin').click(); return true; })()`);
      await page.getByRole('button', { name: '重新发给它' }).click();
      const chipOf = () => ev(`import('/js/code-context.js').then((m) => m.pinnedCodeContexts(${JSON.stringify(claude.id)}).map((e) => e.text))`);
      await until(async () => (await chipOf()).length === 1, '引用块进 Claude 的输入框');
      ok((await chipOf())[0] === '以下是我之前提过的要求，压缩后再发一遍，请继续遵守：\n1. 看看实例日志', '勾选的原话作为一个引用块');
      await sleep(300);
      ok(await queued(claude.run) === q0, '不自动发送');
      await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).el.querySelector('.dq-box-main .ac-quote .ac-clear').click()`);
      // The next compaction: the pinned one comes ticked.
      compactClaude();
      await until(() => ev(`!${hint(claude)}.hidden && ${hint(claude)}.textContent.includes('第 ${n0 + 2} 次')`), '第二次压缩的提示');
      await ev(`${hint(claude)}.querySelector('.pane-link').click()`);
      await until(() => ev(`!!document.querySelector('.recall-dialog .recall-row')`), '再次回顾');
      ok(JSON.stringify(await ev(`[...document.querySelectorAll('.recall-dialog .recall-row input')].map((i) => i.checked)`)) === '[false,true]', '钉住的那条默认勾上');
      await shot('compact-recall');
      await page.keyboard.press('Escape');
      await until(() => ev(`!document.querySelector('.recall-dialog')`), '关闭回顾');
      // Codex: no hook, the same card rule.
      const c0 = await card(codex);
      compactCodex();
      await until(async () => (await card(codex)) === c0 + 1, 'Codex 压缩次数加一');
      await until(() => ev(`!${hint(codex)}.hidden && ${hint(codex)}.textContent.includes('第 ${c0 + 1} 次')`), 'Codex 窗格头也出提示（不依赖 PostCompact）');
      await ev(`${hint(codex)}.querySelector('.pane-recall-x').click()`);
      ok(await ev(`${hint(codex)}.hidden`), '× 关掉提示');
    }

    // 12. FT10-02: the all-terminal search also lists the running Agents'
    // native sessions as 「Agent 对话（更早）」; a row opens the answer layer
    // on its turn, scrolled to the hit (an earlier turn's answer, a process
    // message of the latest turn). History rows of a running session say 转到.
    const convoSearch = async (q) => {
      if (!await ev(`!!document.querySelector('.ts-global')`)) await ev(`import('/js/termsrch.js').then((m) => m.openWorkspaceSearch())`);
      await ev(`(() => { const i = document.querySelector('.ts-global .ts-input'); i.value = ${JSON.stringify(q)}; i.dispatchEvent(new Event('input', { bubbles: true })); return true; })()`);
      return until(() => ev(`(() => { const rows = [...document.querySelectorAll('.ts-convo-row')]; if (!rows.length || !rows[0].textContent.includes(${JSON.stringify(q)})) return null;
        return { head: document.querySelector('.ts-convo')?.textContent, rows: rows.map((r) => r.textContent), group: document.querySelector('.ts-convo ~ .ts-group .ts-group-title')?.textContent,
          noTerm: document.querySelector('.ts-results').textContent.includes('终端里没有匹配'), foot: document.querySelector('.ts-foot-text').textContent, copy: document.querySelector('.ts-foot .ts-act').disabled }; })()`), `「${q}」的 Agent 对话结果`);
    };
    const hitState = () => ev(`(() => { const d = document.querySelector('.answer-dialog'); const el = d?.querySelector('.answer-hit'); if (!el) return null;
      const b = d.querySelector('.body').getBoundingClientRect(), r = el.getBoundingClientRect(), hl = globalThis.CSS?.highlights?.get('answer-hit');
      return { part: el.className, open: !!el.closest('details')?.open, visible: r.top >= b.top - 1 && r.top < b.bottom, hasHl: !!globalThis.CSS?.highlights, mark: hl ? [...hl][0].toString() : null }; })()`);
    let found = await convoSearch('看完了');
    ok(found.head === 'Agent 对话（更早）' && found.rows.length === 1 && found.rows[0].startsWith('Agent看完了') && found.noTerm && rowNames.includes(found.group),
      `终端里没有的话在「Agent 对话（更早）」里找到，按 Agent 名分组（${found.group}）：${found.rows[0]}`);
    ok(found.foot.includes('0 条结果') && found.foot.includes('Agent 对话 1 条') && found.copy, `底栏分开计数，复制/发给 Agent 只带终端结果（${found.foot}）`);
    await shot('convo-results');
    await page.keyboard.press('Enter');
    await until(hitState, '回答层打开到命中');
    nav = await navOf();
    let hit = await hitState();
    ok(nav.turn === '1/2' && nav.body === '看完了' && hit.part.includes('answer-body') && hit.visible, `Enter 打开命中所在的第 1 轮回答，命中在可视区（${nav.turn}）`);
    ok(hit.hasHl ? hit.mark === '看完了' : hit.mark === null, `命中文字高亮（${hit.mark ?? '此引擎无 CSS Highlight，只描边'}）`);
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog') && !globalThis.CSS?.highlights?.has('answer-hit')`), '关闭回答层并清掉高亮');
    found = await convoSearch('我先看看');
    await page.locator('.ts-convo-row').first().click();
    await until(hitState, '回答层打开到过程里的消息');
    nav = await navOf();
    hit = await hitState();
    ok(nav.turn === '2/2' && hit.part.includes('answer-msg') && hit.open && hit.visible, `过程里的消息：展开折叠的过程并滚到那条（${nav.turn}）`);
    await shot('convo-hit-process');
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.answer-dialog')`), '关闭回答层');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(codex.id)})`);
    // feat/agent-history-panel: the default history command opens the right
    // panel; the full-page filters live in its management view.
    await ev(`window.loom.command('sessionLibraryManage')`);
    await page.locator('.vault-toolbar select[aria-label="搜索范围"]').selectOption('body');
    await page.locator('.vault-filters select[aria-label="工作区"]').selectOption(ws.id);
    const historyHits = async (q) => {
      await until(() => ev(`!!document.querySelector('.vault-search')`), '历史会话标签搜索框');
      await ev(`(() => { const i = document.querySelector('.vault-search'); i.value = ${JSON.stringify(q)}; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
      const rows = await until(() => ev(`(() => { const rs = [...document.querySelectorAll('.vault-row')].filter(r=>r.querySelector('.vault-snippet')?.textContent.includes(${JSON.stringify(q)}));return rs.length ? rs.map(r=>({id:r.dataset.session,text:r.textContent})) : null; })()`), `历史会话正文命中「${q}」`, 8000);
      await page.locator(`.vault-row[data-session="${rows[0].id}"] .vault-row-title`).click();
      await until(() => ev(`!!document.querySelector('.vault-details .session-cli') && [...document.querySelectorAll('.vault-details button')].some(b=>b.textContent==='跳到原窗格')`), '运行中会话显示「跳到原窗格」');
      return rows;
    };
    let hits = await historyHits('看完了');
    ok(hits.length === 1, '运行中会话的正文命中只列一次，详情提供「跳到原窗格」');
    hits = await historyHits('看看实例日志');
    ok(hits.length === 1 && hits[0].text.includes('看看实例日志'), '标题和正文都匹配时仍只列同一个会话');
    await page.getByRole('button', { name: '跳到原窗格', exact: true }).click();
    await until(() => ev(`!document.querySelector('.session-vault-pane')?.offsetParent && __loom.term.currentTerminalId() === ${JSON.stringify(claude.id)}`), '跳到原 Agent 终端');
    ok(true, '「跳到原窗格」聚焦原终端，历史会话保留为后台标签');

    // 13. FT17-02: 「导出会话…」 from the session pane and a history row:
    // summary first, user quoted, Agent text whole, tool calls one line each,
    // credentials masked, the range picks turns; the saved file is the
    // preview even when the session grows after it opened; the Mac path
    // writes the file, posts fileDownload and deletes the file afterwards.
    const preview = () => ev(`document.querySelector('.export-preview')?.value || ''`);
    const openExportFromPane = async () => {
      await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(claude.run)})`);
      await page.locator('.session-info .asp-actions').getByRole('button', { name: '更多会话操作' }).click();
      await page.getByRole('menuitem', { name: '导出会话…' }).click();
      await until(preview, '导出预览');
    };
    await openExportFromPane();
    let md = await preview();
    const notes = await ev(`({ risk: document.querySelector('.export-risk')?.textContent || '', masked: !!document.querySelector('.export-masked'), save: [...document.querySelectorAll('.dialog footer button')].map((b) => b.textContent) })`);
    ok(md.startsWith('# ') && md.indexOf('## 工作摘要') < md.indexOf('## 第 1 轮') && md.includes('> 看看实例日志') && md.includes('**Agent**：\n\n看完了') && md.includes('> 查一下 429'),
      '导出：开头是工作摘要，用户消息引用，助手原文');
    ok(md.includes('第 699 条：上游 `rate.go:699` 返回 429') && /\n- .+ — 成功\n/.test(md), '超过 12000 字的回答整段导出；工具调用一行一条带成败');
    ok(!md.includes('SECRETVALUE42') && md.includes('token=***') && notes.masked && notes.risk.includes('内部信息') && notes.save.includes('下载'), '导出前已脱敏，并提示内部信息风险');
    await shot('export-preview');
    await page.locator('.export-range button', { hasText: '最近 N 轮' }).click();
    await page.locator('.export-n').fill('1');
    await until(async () => { const t = await preview(); return t.includes('## 第 2 轮') && !t.includes('## 第 1 轮'); }, '最近 1 轮');
    await page.locator('.export-range button', { hasText: '从某条起' }).click();
    await until(async () => (await preview()).includes('## 第 1 轮'), '从第 1 条起');
    ok(await ev(`[...document.querySelectorAll('.export-start option')].map((o) => o.textContent).join('|')`) === '第 1 轮 · 看看实例日志|第 2 轮 · 查一下 429', '「从某条起」列出每一轮的用户消息');
    md = await preview();
    // The session grows after the preview opened: the file is still the preview.
    const tr = claudeTranscript();
    const lastRec = JSON.parse(fs.readFileSync(tr, 'utf8').trim().split('\n').pop());
    fs.appendFileSync(tr, JSON.stringify({ type: 'user', uuid: 'late', sessionId: lastRec.sessionId, cwd: lastRec.cwd, timestamp: new Date().toISOString(), message: { role: 'user', content: '预览之后才说的话' } }) + '\n');
    const [dl] = await Promise.all([page.waitForEvent('download'), page.locator('.dialog footer button', { hasText: '下载' }).click()]);
    const saved = fs.readFileSync(await dl.path(), 'utf8');
    ok(saved === md && !saved.includes('预览之后才说的话') && /会话 \d{4}-\d{2}-\d{2}\.md$/.test(dl.suggestedFilename()), `保存的就是预览的内容（预览后会话又多了一条也不带进去）：${dl.suggestedFilename()}`);
    // The Mac client: loomd writes the masked file, the shell fetches it, the page deletes it.
    await ev(`window.__posts = []; window.loom = { ...(window.loom || {}), shell: { build: 1, caps: ['file.download'] } };
      window.webkit = { messageHandlers: { loom: { postMessage: (m) => { __posts.push(m); } } } }; void 0`);
    await openExportFromPane();
    await page.locator('.export-preview').fill('# 改过的导出\n\ntoken=SECRETVALUE42\n');
    await page.locator('.dialog footer button', { hasText: '下载到 Mac' }).click();
    const posted = await until(() => ev(`__posts.find((m) => m.type === 'fileDownload')`), 'fileDownload 发给 Mac');
    ok(posted.file.ws === ws.id && fs.readFileSync(posted.file.path, 'utf8') === '# 改过的导出\n\ntoken=***\n', 'Mac：Argo 写下改过的预览，并再过一遍脱敏');
    await ev(`window.loomFileTransfer.receive({ id: ${JSON.stringify(posted.id)}, phase: 'done', name: 'x.md', revealed: true })`);
    await until(() => !fs.existsSync(posted.file.path), 'Mac 拿到后删掉 Argo 上的文件');
    ok(true, 'Mac 拿到文件后 Argo 上的副本删掉');
    await ev(`delete window.webkit; delete window.loom.shell; void 0`);
    // A history row exports the same way.
    await page.keyboard.press('Escape');
    await until(() => ev(`!document.querySelector('.dialog.session-info')`), '关闭会话信息，回到工作区');
    await ev(`import('/js/sessions.js').then((m) => m.openSessionsPage({ focus: true }))`);
    await historyHits('看看实例日志');
    await page.locator('.vault-details').getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '导出对话', exact: true }).click();
    await until(async () => (await preview()).includes('预览之后才说的话'), '历史会话导出');
    ok(true, '历史会话的「导出…」读到整个会话（含刚才追加的一条）');
    await page.locator('.dialog footer button', { hasText: '取消' }).click();
  } finally {
    await context.close().catch(() => {});
    await browser.close().catch(() => {});
  }
}

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')), 'argo token', 30000);
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8', timeout: 30000 }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 30000);
  await api('PUT', '/api/timezone', { manual: 'Asia/Shanghai' }); // FT91-01: the answer's UTC time is hinted in it
  for (const [pid, start] of recordOwned(env)) owned.set(pid, start);
  try { for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 1) owned.set(+m[1], ''); } catch { /* ptyd not listed yet */ }
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Agent answer', [claudeCwd, codexCwd], { focus: [claudeCwd, codexCwd] });
  const pw = await loadPlaywright();
  for (const engine of ENGINES) await runEngine(pw, engine);
  ok(errors.length === 0, '没有页面异常' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  const leftover = await stopOwned(owned, env);
  try { execFileSync(bin, ['stop'], { env, encoding: 'utf8', timeout: 30000 }); } catch { /* already gone */ }
  try { fs.closeSync(serverLog); } catch { /* ignore */ }
  if (failed) console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').slice(-3000));
  console.log(leftover.length ? '残留进程：' + leftover.join(',') : '残留进程：无');
  if (leftover.length) failed = failed || new Error('残留进程');
  if (!argv.includes('--keep') && !leftover.length) fs.rmSync(base, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（Agent answer）失败' : `E2E（Agent answer）通过（${ENGINES.join('、')}，${results.length} 项）`);
  process.exit(failed || errors.length ? 1 : 0);
}
