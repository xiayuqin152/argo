#!/usr/bin/env node
// v1.46 每日回顾 end-to-end: real private loomd + ptyd + Chromium, fake CLIs,
// a real race, a scheduled round and a local fake webhook. It checks:
//   - the command-palette overlay groups by workspace, puts waiting first and
//     shows completed/error/waiting Agents, background tasks, race and schedule
//   - 复制为 Markdown copies the exact review and 下载 .md produces a file
//   - FT24-01: a run's requirement ledger becomes a 需求 section; the done item
//     opens the task that completed it; the off-machine send has counts only
//   - FT24-02: 最近 7 天 has a 合入 section per repository; an unticked subject
//     leaves the copy; 换分支 switches to the integration branch
//   - FT32-05: an empty 今天 offers 看昨天 / 看近 7 天
//   - FT4-05: 「提交与对外操作」 lists an Agent's push; its row opens the
//     Agent; the off-machine send keeps the count only
//   - FT24-03: per-Agent output tokens, 「最多的 5 个 Agent」 and 「其他」
//   - FT44-04: 「给自己留一句…」 on an Agent row and a task row, the review's
//     「留给自己的话」, and both notes cleared when they retire
//   - the internal scheduler sends one digest to the selected target, a missed
//     plan is noted and not re-sent, and settings show the result
// Screenshots at 1280 and 900 px, plus the settings group.
//
//   LOOM_CHROME=/path/to/chrome-headless-shell \
//     node web/dev/e2e-daily-digest.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { fakeCLI, loomdBinary, recordOwned, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/daily_digest-evidence');
const KEEP = argv.includes('--keep');
const CHROME = process.env.LOOM_CHROME;
if (!CHROME) {
  console.error('需要 LOOM_CHROME=<chrome-headless-shell>');
  process.exit(2);
}
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-digest-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.join(base, d), { recursive: true, mode: 0o700 });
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
  LOOM_DIGEST_TEST_HOOK: '1', SHELL: '/bin/false',
  GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid',
  GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) { fs.mkdirSync(BIN, { recursive: true }); fs.symlinkSync(loomd, path.join(BIN, 'argo')); }
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });

// A fake Claude that writes its own native transcript (one TodoWrite plan and
// one priced-less usage record), reports Stop and stays alive. This gives the
// digest a completed Agent with 2/3 plan progress and a usage line, plus
// one push for 「提交与对外操作」 (FT4-05).
fs.writeFileSync(path.join(BIN, 'plancc'), fakeCLI(loomd, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
sid=""
while [ $# -gt 0 ]; do [ "$1" = "--session-id" ] && sid="$2"; shift; done
[ -n "$sid" ] || exit 0
proj=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
dir="$HOME/.claude/projects/$proj"
mkdir -p "$dir"
# Milliseconds, as real Claude writes them: a second-truncated stamp falls
# before the launch and leaves the run without state evidence (空闲).
now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
cat > "$dir/$sid.jsonl" <<JSON
{"type":"user","timestamp":"$now","uuid":"u1","cwd":"$PWD","message":{"role":"user","content":"实现登录"}}
{"type":"assistant","timestamp":"$now","uuid":"u2","cwd":"$PWD","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"todo-1","name":"TodoWrite","input":{"todos":[{"content":"梳理流程","status":"completed","activeForm":"正在梳理流程"},{"content":"实现表单","status":"completed","activeForm":"正在实现表单"},{"content":"补测试","status":"in_progress","activeForm":"正在补测试"}]}},{"type":"tool_use","id":"push-1","name":"Bash","input":{"command":"git push origin feat-digest"}}]}}
{"type":"assistant","timestamp":"$now","uuid":"u3","cwd":"$PWD","message":{"id":"msg-e2e","model":"claude-sonnet-4-5-20250929","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":3000,"cache_creation_input_tokens":200},"content":[{"type":"text","text":"完成了"}]}}
{"type":"result","timestamp":"$now","uuid":"u4","cwd":"$PWD","is_error":false,"result":"done"}
JSON
printf '{"hook_event_name":"SessionStart","source":"startup","session_id":"%s"}\\n' "$sid" | "$LOOMD" hook
printf '{"hook_event_name":"UserPromptSubmit","session_id":"%s","prompt":"实现登录"}\\n' "$sid" | "$LOOMD" hook
sleep 2
printf '{"hook_event_name":"Stop","session_id":"%s"}\\n' "$sid" | "$LOOMD" hook
echo "PLAN-FAKE-READY"
while :; do sleep 1; done
`), { mode: 0o755 });

const hookFake = (name, body) => fs.writeFileSync(path.join(BIN, name), fakeCLI(loomd, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
sid=""
while [ $# -gt 0 ]; do [ "$1" = "--session-id" ] && sid="$2"; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
${body}
while :; do sleep 1; done
`), { mode: 0o755 });
hookFake('waitcc', `sleep 0.4
hook "{\\"hook_event_name\\":\\"PermissionRequest\\",\\"session_id\\":\\"$sid\\",\\"tool_name\\":\\"Bash\\",\\"tool_input\\":{\\"command\\":\\"make test\\"}}"
echo WAIT-FAKE-READY`);
hookFake('badcc', `sleep 0.4
hook "{\\"hook_event_name\\":\\"StopFailure\\",\\"session_id\\":\\"$sid\\",\\"error\\":\\"upstream 529\\"}"
echo BAD-FAKE-READY`);

// Race members: read the task prompt, write one file, commit it and report
// done with a fenced argo-task frame.
const report = { status: 'done', summary: '已实现', changed: [], commits: [], verified: [{ cmd: 'fake', ok: true }], assumptions: [], blockers: [] };
const frame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';
const claudeEvents = JSON.stringify({ type: 'assistant', message: { content: [{ type: 'text', text: frame }] } }) + '\n' +
  JSON.stringify({ type: 'result', is_error: false, result: frame }) + '\n';
const codexEvents = JSON.stringify({ type: 'thread.started', thread_id: 'native-codex' }) + '\n' +
  JSON.stringify({ type: 'item.completed', item: { type: 'agent_message', id: 'answer', text: frame } }) + '\n' +
  JSON.stringify({ type: 'turn.completed' }) + '\n';
const raceFake = (name, file, events) => fs.writeFileSync(path.join(BIN, name), `#!/bin/sh
cat >/dev/null
printf '${file}\\n' > ${file}
git add -A && git -c user.name=fake -c user.email=fake@invalid commit -qm "${name} change"
cat <<'LOOM_EVENTS'
${events}LOOM_EVENTS
`, { mode: 0o755 });
raceFake('racecc', 'cc.txt', claudeEvents);
raceFake('racecx', 'cx.txt', codexEvents);
// A normal background task: writes one file, commits it and reports done.
const taskReport = { status: 'done', summary: '已导出', changed: ['out.txt'], commits: ['abc1234'], verified: [{ cmd: 'fake', ok: true }], assumptions: [], blockers: [] };
const taskFrame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report: taskReport }) + '\n```';
const taskEvents = JSON.stringify({ type: 'assistant', message: { content: [{ type: 'text', text: taskFrame }] } }) + '\n' +
  JSON.stringify({ type: 'result', is_error: false, result: taskFrame }) + '\n';
fs.writeFileSync(path.join(BIN, 'taskcc'), `#!/bin/sh
cat >/dev/null
printf 'out\\n' > out.txt
git add out.txt && git -c user.name=fake -c user.email=fake@invalid commit -qm "task change"
cat <<'LOOM_EVENTS'
${taskEvents}LOOM_EVENTS
`, { mode: 0o755 });

fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [
    { name: 'PlanFake', engine: 'claude', command: 'plancc' },
    { name: 'WaitFake', engine: 'claude', command: 'waitcc' },
    { name: 'BadFake', engine: 'claude', command: 'badcc' },
    { name: 'BadFake2', engine: 'claude', command: 'badcc' },
    { name: 'RaceCC', engine: 'claude', command: 'racecc' },
    { name: 'RaceCX', engine: 'codex', command: 'racecx' },
    { name: 'TaskFake', engine: 'claude', command: 'taskcc' },
  ],
})), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
// US-09: usage outside the reviewed workspace (another directory on the same
// machine): the whole-machine review counts it, the ws-filtered one does not.
{
  const dir = path.join(HOME, '.claude', 'projects', '-elsewhere');
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(dir, 'outside.jsonl'), JSON.stringify({ type: 'assistant', timestamp: new Date().toISOString(), uuid: 'o1', cwd: path.join(HOME, 'elsewhere'),
    message: { id: 'msg-outside', model: 'claude-sonnet-4-5-20250929', usage: { input_tokens: 7, output_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } } }) + '\n', { mode: 0o600 });
}
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });
spawnSync('git', ['-C', proj, 'commit', '--allow-empty', '-qm', 'base'], { cwd: proj, env });
// FT24-02 history: two typed commits on main, one more on an integration branch.
for (const m of ['feat(web): 导出按钮', 'fix(api): 空列表']) spawnSync('git', ['-C', proj, 'commit', '--allow-empty', '-qm', m], { env });
spawnSync('git', ['-C', proj, 'branch', 'integrate/next'], { env });
spawnSync('git', ['-C', proj, 'commit', '--allow-empty', '-qm', 'feat(server): 集成线功能'], { env, cwd: proj });
spawnSync('git', ['-C', proj, 'update-ref', 'refs/heads/integrate/next', 'HEAD'], { env });
spawnSync('git', ['-C', proj, 'reset', '-q', '--hard', 'HEAD~1'], { env });

// Local fake webhook. Never an external service.
const received = [];
const webhook = http.createServer((req, res) => {
  let body = '';
  req.setEncoding('utf8');
  req.on('data', (c) => { body += c; });
  req.on('end', () => {
    let json = null;
    try { json = JSON.parse(body); } catch { /* keep raw */ }
    received.push({ method: req.method, body, json });
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end('{"code":0,"msg":"success"}');
  });
});
await new Promise((resolve) => webhook.listen(0, '127.0.0.1', resolve));
const webhookURL = `http://127.0.0.1:${webhook.address().port}/digest`;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const checks = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); };
const pad = (n) => String(n).padStart(2, '0');

let chrome = null;
let serve = null;
let failed = null;
try {
  const port = await freePort();
  serve = spawnSync(loomd, ['serve', '--daemon', '--port', String(port)], { env, encoding: 'utf8', timeout: 30000 });
  if (serve.status !== 0) throw new Error('serve --daemon: ' + serve.stdout + serve.stderr);
  for (let i = 0; i < 200 && !fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')); i++) await sleep(50);
  const token = run('token').stdout.trim();
  const BASE = `http://127.0.0.1:${port}`;
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: HTTP ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  for (let i = 0; i < 200; i++) {
    try { if ((await fetch(BASE + '/api/health', { headers: AUTH })).ok) break; } catch { /* starting */ }
    await sleep(50);
  }

  const ws = await createProjectFixture((p, b, m) => api(m, p, b), '回顾', [proj]);
  await api('PUT', `/api/workspaces/${ws.id}`, { name: '演示' });
  const CTX = 'root:' + proj;

  // 1. waiting / error / completed Agents.
  async function launch(profile) {
    const r = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, context: CTX, profile });
    return r?.agent?.run;
  }
  async function rename(runID, title) { await api('PUT', `/api/agents/${encodeURIComponent(runID)}`, { title }); }
  // A launched card reads done (空闲, no evidence yet) before its CLI ran; a
  // finished turn is 「已完成」 and unread.
  async function waitFinished(runID, ms = 20000) {
    for (const t0 = Date.now(); Date.now() - t0 < ms; await sleep(150)) {
      const a = (await api('GET', `/api/agents?ws=${ws.id}`)).find((x) => x.run === runID);
      if (a?.state === 'done' && a.unread) return a;
    }
    throw new Error(`Agent ${runID} 没有完成这一轮`);
  }
  async function waitState(runID, state, ms = 20000) {
    const t0 = Date.now();
    let last = '';
    while (Date.now() - t0 < ms) {
      const list = await api('GET', `/api/agents?ws=${ws.id}`);
      const a = list.find((x) => x.run === runID);
      last = a?.state || 'missing';
      if (last === state) return a;
      await sleep(150);
    }
    throw new Error(`Agent ${runID} 未进入 ${state}（最后 ${last}）`);
  }
  const waitRun = await launch('WaitFake');
  await rename(waitRun, '等待审批');
  await waitState(waitRun, 'waiting');
  const badRun = await launch('BadFake');
  await rename(badRun, '出错任务');
  await waitState(badRun, 'error');
  const planRun = await launch('PlanFake');
  await rename(planRun, '完成登录');
  await waitFinished(planRun);
  ok(true, '构造了等待 / 出错 / 完成三个 Agent');
  // FT143-03: two Agents with one title, told apart only by their CLI.
  const twins = [];
  for (const profile of ['BadFake', 'BadFake2']) {
    const r = await launch(profile);
    await rename(r, '同名出错');
    await waitState(r, 'error');
    twins.push(r);
  }

  // 2. A real same-task race with a passing check.
  const promptFile = path.join(base, 'race-prompt.md');
  fs.writeFileSync(promptFile, '实现一个导出功能。\n');
  const startedRace = run('task', 'race', 'start', '--name', 'digest-race', '--cli', 'RaceCC,RaceCX', '-w', proj, '-f', promptFile, '--check', 'true');
  if (startedRace.status !== 0) throw new Error('race start: ' + startedRace.stdout + startedRace.stderr);
  let race = null;
  for (let i = 0; i < 400; i++) {
    race = await api('GET', '/api/tasks/race/digest-race').catch(() => null);
    if (race?.settled) break;
    await sleep(250);
  }
  ok(race?.settled && race.members.length === 2 && race.members.every((m) => m.state === 'done'), '同题比较两名成员都完成');
  ok(race.members.every((m) => m.check?.state === 'passed'), '同题比较两名成员的检查都通过');

  // 2b. A normal external task (not a race member) with its own report.
  const taskPrompt = path.join(base, 'task-prompt.md');
  fs.writeFileSync(taskPrompt, '导出报表。\n');
  const startedTask = run('task', 'start', '--name', '导出报表', '--cli', 'TaskFake', '-w', proj, '--worktree', 'digest-task', '-f', taskPrompt);
  if (startedTask.status !== 0) throw new Error('task start: ' + startedTask.stdout + startedTask.stderr);
  const taskID = startedTask.stdout.trim().split('\n')[0].trim();
  const waited = run('task', 'wait', taskID, '--timeout', '120');
  if (waited.status !== 0) throw new Error('task wait: ' + waited.stdout + waited.stderr);
  ok(true, '外派任务完成');

  // 3. A scheduled shell round, run once now.
  const item = await api('POST', '/api/scheduled/tasks', {
    name: '清理临时文件', cron: '0 3 * * *', projectId: ws.projectId, workspaceId: ws.id,
    dir: proj, mode: 'shell', command: 'echo digest-ok',
  });
  const manual = await api('POST', `/api/scheduled/tasks/${item.id}/run`);
  for (let i = 0; i < 100; i++) {
    const runOne = await api('GET', `/api/scheduled/runs/${manual.id}`);
    if (runOne.status === 'done' || runOne.status === 'failed') break;
    await sleep(150);
  }
  const finishedRun = await api('GET', `/api/scheduled/runs/${manual.id}`);
  ok(finishedRun.status === 'done', '定时任务执行成功并留下记录');

  // 4. Usage scan sees the fake transcript (and therefore a real token line).
  let usage = null;
  for (let i = 0; i < 100; i++) {
    usage = await api('GET', '/api/usage/summary?days=1&refresh=1').catch(() => null);
    if (usage && !usage.scanning && usage.totals?.total > 0) break;
    await sleep(200);
  }
  ok(usage?.totals?.total > 0, `用量统计读到 fake transcript（${usage?.totals?.total || 0} token）`);

  // 4b. FT24-01: a ledger as `loomd ledger set` leaves it (read as-is).
  // A second back: step 5's window ends at its own new Date(), which can be
  // the same millisecond, and the window end is exclusive.
  const nowISO = new Date(Date.now() - 1000).toISOString(), longAgo = new Date(Date.now() - 3 * 86400000).toISOString();
  const ledgerDir = path.join(env.XDG_STATE_HOME, 'loom', 'ledger');
  fs.mkdirSync(ledgerDir, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(ledgerDir, `${planRun}.json`), JSON.stringify({ run: planRun, next: 5, items: [
    { id: '1', summary: '交付导出', status: 'done', task: taskID, created: longAgo, updated: nowISO },
    { id: '2', summary: '补一个图表', status: 'open', created: nowISO, updated: nowISO },
    { id: '3', summary: '换一套框架', status: 'declined', reason: '成本太高', created: longAgo, updated: nowISO },
    { id: '4', summary: '很早的需求', status: 'open', created: longAgo, updated: longAgo },
  ] }), { mode: 0o600 });

  // FT148-03: an untracked file in the Agents' checkout is 「本地还有」.
  fs.writeFileSync(path.join(proj, 'notes*.txt'), 'local\n');

  // 5. Report API: JSON + Markdown, workspace grouping, waiting first.
  const now = new Date();
  const from = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  const digest = await api('GET', `/api/digest?from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(now.toISOString())}`);
  const wsReport = digest.workspaces.find((w) => w.id === ws.id);
  ok(!!wsReport, '回顾按 Workspace 分组并包含当前工作区');
  ok(wsReport.agents.some((a) => a.title === '等待审批' && a.state === 'waiting'), '等待中的 Agent 被标为 waiting');
  ok(wsReport.agents.some((a) => a.title === '出错任务' && a.state === 'error'), '出错的 Agent 被标为 error');
  const planAgent = wsReport.agents.find((a) => a.title === '完成登录');
  // US-05: plancc reported Stop and keeps running, so its finished turn waits
  // for the user to read the result.
  ok(planAgent?.state === 'idle' && planAgent.statusText === '等你看结果' && planAgent.hasPlan && planAgent.planDone === 2 && planAgent.planTotal === 3, `本轮完成但进程仍在的 Agent 标为 idle「等你看结果」，带计划进度 2/3（实际 ${planAgent?.state}）`);
  const taskAgent = wsReport.tasks.find((t) => t.title === '导出报表');
  ok(taskAgent?.state === 'done' && taskAgent.files === 1 && taskAgent.commits === 1, '外派任务带改动文件数与提交数');
  ok(wsReport.races.length === 1 && wsReport.races[0].members.length === 2, '回顾包含同题比较结果');
  ok(wsReport.schedules.length >= 1 && wsReport.schedules.some((r) => r.status === 'done'), '回顾包含定时任务结果');
  ok(digest.usage.hasData && digest.usage.cacheHitRatio > 0.70 && digest.usage.cacheHitRatio < 0.72, '用量含 71% 缓存命中率（3000 ÷ 4200）');
  ok(digest.usage.cost === undefined, '没有价格配置时不编造成本');
  const wsDigest = await api('GET', `/api/digest?from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(now.toISOString())}&ws=${ws.id}`);
  ok(digest.usage.scope === 'machine' && digest.markdown.includes('## 用量（整机）') && digest.usage.input === 1007, `整机回顾的用量含工作区外的调用（输入 ${digest.usage.input}）`);
  ok(wsDigest.usage.scope === 'workspace' && wsDigest.markdown.includes('## 用量（本工作区）') && wsDigest.usage.input === 1000, `按工作区过滤的回顾只计本工作区的用量（输入 ${wsDigest.usage.input}）`);
  const twinRows = wsReport.agents.filter((a) => a.title === '同名出错');
  ok(twinRows.length === 2 && twinRows.every((a) => a.nameTag) && twinRows[0].nameTag !== twinRows[1].nameTag && wsReport.agents.find((a) => a.title === '完成登录')?.nameTag === undefined,
    `同名 Agent 带侧栏同样的后缀，标题不变，不同名的不带（${twinRows.map((a) => a.nameTag).join(' / ')}）`);
  ok(twinRows.every((a) => digest.markdown.includes(`**同名出错 · ${a.nameTag}**`)), '外发 Markdown 里同名 Agent 写成「标题 · 后缀」');
  ok(digest.todos.some((t) => t.title === '完成登录' && t.planDone === 2 && t.planTotal === 3), '未完成计划进入明天待办');
  ok(digest.markdown.includes('### 等你处理') && digest.markdown.includes('**等待审批**'), 'Markdown 含「等你处理」并把等待项放在前面');
  const mdWait = digest.markdown.indexOf('### 等你处理'), mdIdle = digest.markdown.indexOf('### 等你看结果（1）'), mdBad = digest.markdown.indexOf('### 出错/卡住');
  ok(mdIdle > mdWait && mdBad > mdIdle && digest.markdown.indexOf('**完成登录**') > mdIdle, 'Markdown「等你看结果」紧跟「等你处理」并列出完成登录');
  ok(digest.markdown.includes('估算成本：—'), 'Markdown 缺价格显示「—」');
  ok(!digest.markdown.includes('实现登录') && !digest.markdown.includes('upstream 529'), '正文不含用户提示或错误原文');
  ok((wsReport.requirements || []).map((q) => q.id).join() === '1,2,3' && wsReport.requirements[0].task === taskID, '需求：窗口内变化的台账项按 完成/待办/不做 排列，完成项带任务');
  ok(planAgent?.effects?.length === 1 && planAgent.effects[0].what === '推送到远端' && planAgent.effects[0].command === 'git push origin feat-digest', 'FT4-05：Agent 行带它这段时间的对外操作');
  ok(digest.markdown.includes('### 提交与对外操作') && digest.markdown.includes('**完成登录** · 推送到远端 ×1\n') && / 推送到远端 · git push origin feat-digest\n/.test(digest.markdown), 'FT4-05：本机 Markdown 按 Agent 列出对外操作和命令');
  ok(digest.markdown.includes('### 需求（3）') && digest.markdown.includes('不做 · #3 换一套框架 · 原因：成本太高') && !digest.markdown.includes('很早的需求'), '本机 Markdown 带需求一节，不含窗口外的项');

  // 6. The overlay: command palette entry, content, copy and download.
  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  // East of UTC, so a window starting at local midnight differs from its UTC day.
  await page.send('Emulation.setTimezoneOverride', { timezoneId: 'Asia/Shanghai' });
  const size = (w) => page.send('Emulation.setDeviceMetricsOverride', { width: w, height: 900, deviceScaleFactor: 1, mobile: false });
  let step = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  };
  async function until(js, msg, timeout = 20000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const clickText = async (selector, text) => {
    const r = await ev(`(() => {
      const list = [...document.querySelectorAll(${JSON.stringify(selector)})];
      const el = list.find((b) => b.textContent.trim().includes(${JSON.stringify(text)}));
      if (!el) return null;
      el.scrollIntoView({ block: 'center' });
      const b = el.getBoundingClientRect();
      return { x: b.left + b.width / 2, y: b.top + b.height / 2 };
    })()`);
    if (!r) throw new Error(`找不到按钮：${text}`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await sleep(250);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await size(1280);
  ok(await ev(`window.loom.commands().includes('dailyDigest')`), '命令面板有「每日回顾…」');
  await ev(`window.loom.command('dailyDigest')`);
  await until(`!!document.querySelector('.dg-wrap') && document.querySelector('.dg-wrap').textContent.includes('等你处理')`, '回顾弹层内容');
  const overlay = await ev(`document.querySelector('.dg-wrap').textContent`);
  ok(overlay.includes('等待审批') && overlay.includes('出错任务') && overlay.includes('完成登录'), '弹层显示三类 Agent');
  ok(overlay.includes('导出报表') && overlay.includes('外派'), '弹层显示外派任务');
  ok(twinRows.every((a) => overlay.includes(`同名出错 · ${a.nameTag}`)), '弹层里同名 Agent 带后缀，分得清是哪个');
  // US-07: the page reported its zone with its reads; loomd follows it.
  const tz = await api('GET', '/api/timezone');
  ok(tz.observed === 'Asia/Shanghai' && tz.timezone === 'Asia/Shanghai' && tz.source === 'page', `页面上报了自己的时区，Argo 跟随（${JSON.stringify(tz)}）`);
  ok(overlay.includes('计划 2/3') && overlay.includes('同题比较') && overlay.includes('定时任务'), '弹层显示计划、race、定时任务');
  const sections = await ev(`[...document.querySelectorAll('.dg-wrap .dg-section h4')].map((e) => e.textContent)`);
  ok(sections.indexOf('等你看结果（1）') === sections.indexOf('等你处理（1）') + 1, `弹层「等你看结果」紧跟「等你处理」（${sections.join(' / ')}）`);
  ok(!overlay.includes('实现登录') && !overlay.includes('upstream 529'), '弹层不含提示/错误原文');
  ok(overlay.includes('需求（3）') && overlay.includes('#1 交付导出') && overlay.includes('原因：成本太高') && !overlay.includes('很早的需求'), '弹层显示需求一节');
  await shot('1280-digest-overlay');

  // Copy must equal the API's Markdown.
  await ev(`window.__copied = null; Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (s) => { window.__copied = s; } } })`);
  await clickText('.dialog button', '复制为 Markdown');
  await until(`typeof window.__copied === 'string'`, '复制 Markdown');
  const copied = await ev(`window.__copied`);
  ok(copied.startsWith('# Argo 每日回顾') && copied.includes('**等待审批**') && copied.includes('计划 2/3') && copied.includes('同题比较'), '复制出的 Markdown 内容正确');

  // Download: intercept the anchor, then read the blob.
  await ev(`window.__download = null; window.__blobText = null; const origCreate = URL.createObjectURL; URL.createObjectURL = function (b) { b.text().then((t) => { window.__blobText = t; }); return origCreate.call(URL, b); }; const orig = HTMLAnchorElement.prototype.click; HTMLAnchorElement.prototype.click = function () { if (this.download) { window.__download = { name: this.download, href: this.href }; return; } return orig.call(this); }`);
  await clickText('.dialog button', '下载 .md');
  await until(`!!window.__download`, '下载 .md');
  const dl = await ev(`window.__download`);
  const today = await ev(`(() => { const d = new Date(), p = (n) => String(n).padStart(2, '0'); return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()); })()`);
  ok(dl.name === `argo-digest-${today}.md`, `下载文件名是本地日期 ${today}（实际 ${dl.name}）`);
  const downloaded = await until(`window.__blobText`, '下载内容');
  ok(downloaded === copied, '下载的 Markdown 与复制内容完全一致');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);
  await sleep(200);

  await size(900);
  await ev(`window.loom.command('dailyDigest')`);
  await until(`!!document.querySelector('.dg-wrap') && document.querySelector('.dg-wrap').textContent.includes('等待审批')`, '900 宽度回顾弹层');
  const fits = await ev(`(() => { const b = document.querySelector('.dialog')?.getBoundingClientRect(); return !!b && b.left >= 0 && b.right <= innerWidth; })()`);
  ok(fits, '900 宽度弹层完整落在窗口内');
  await shot('900-digest-overlay');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);

  ok(digest.markdown.includes('本地还有：proj 仓库 1 个未提交文件'), 'FT148-03：Markdown 写出本地未提交的文件数');
  ok(digest.markdown.includes('状态为此刻的状态'), 'FT148-01：回顾写明状态为此刻的状态');

  // 6a. FT142-03: 「看回答」 on an 「等你看结果」 row opens 本轮回答 above the
  // review; Esc goes back to the review.
  await size(1280);
  await ev(`window.loom.command('dailyDigest')`);
  await until(`[...document.querySelectorAll('.dg-row')].some((r) => r.textContent.includes('完成登录') && r.querySelector('.dg-answer'))`, '「等你看结果」行有「看回答」');
  ok(await ev(`!![...document.querySelectorAll('.dg-row')].find((r) => r.textContent.includes('等待审批'))?.querySelector('.dg-answer')`) === false, '「等你处理」行没有「看回答」');
  await clickText('.dg-row .dg-answer', '看回答');
  await until(`document.querySelectorAll('.dialog').length === 2 && document.querySelectorAll('.dialog')[1].querySelector('h2')?.textContent.startsWith('本轮回答')`, '「看回答」在回顾上层打开本轮回答');
  ok(true, '「看回答」在回顾上层打开本轮回答，回顾不关');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`document.querySelectorAll('.dialog').length === 1 && !!document.querySelector('.dg-wrap')`, 'Esc 回到回顾');
  ok(true, 'Esc 关掉本轮回答，回到回顾');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);

  // 6a2. FT4-05 with WF-22: 「提交与对外操作」 groups by Agent; a command row
  // opens that Agent.
  await ev(`window.loom.command('dailyDigest')`);
  await until(`!!document.querySelector('.dg-outgoing .dg-effect')`, '「提交与对外操作」一节');
  const outgoingText = await ev(`document.querySelector('.dg-outgoing').textContent`);
  ok(outgoingText.includes('完成登录') && outgoingText.includes('推送到远端 ×1') && outgoingText.includes('git push origin feat-digest') && outgoingText.includes('导出报表') && outgoingText.includes('1 个提交'),
    `「提交与对外操作」：Agent 的推送和外派任务的提交在同一节（${outgoingText}）`);
  await ev(`document.querySelector('.dg-outgoing').scrollIntoView()`);
  await shot('1280-digest-outgoing');
  const planTerm = (await api('GET', `/api/agents?ws=${ws.id}`)).find((a) => a.run === planRun)?.terminal;
  await clickText('.dg-outgoing .dg-effect', 'git push origin feat-digest');
  await until(`!document.querySelector('.dg-wrap') && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(planTerm)}`, '点一条对外操作：关闭回顾并聚焦这个 Agent 的终端');
  ok(true, '点一条对外操作：关闭回顾并聚焦这个 Agent 的终端');

  // 6b. WF-19: review rows open what they describe.
  const planRow = wsReport.agents.find((a) => a.id === planRun);
  ok(planRow?.engine === 'claude' && typeof planRow.session === 'string' && planRow.session.length > 0, 'Agent 行带原生会话 id 与引擎');
  const cards = await api('GET', `/api/agents?ws=${ws.id}`);
  const waitCard = cards.find((a) => a.run === waitRun), planCard = cards.find((a) => a.run === planRun);
  const openRow = async (text) => {
    await ev(`window.loom.command('dailyDigest')`);
    await until(`[...document.querySelectorAll('.dg-row.dg-link')].some((r) => r.textContent.includes(${JSON.stringify(text)}))`, `回顾行「${text}」可点`);
    await clickText('.dg-row.dg-link', text);
  };
  await openRow('等待审批');
  await until(`!document.querySelector('.dg-wrap') && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(waitCard.terminal)}`, '点仍在运行的 Agent 行：关闭回顾并聚焦它的终端');
  ok(true, '点仍在运行的 Agent 行：关闭回顾并聚焦它的终端');
  await openRow('导出报表');
  await until(`__loom.term.allPanes().some((p) => p.key === ${JSON.stringify('transcript:' + taskID)})`, '点外派任务行：打开任务的只读过程窗格');
  ok(true, '点外派任务行：打开任务的只读过程窗格');
  await ev(`__loom.term.closePane(${JSON.stringify('transcript:' + taskID)})`);
  await until(`!__loom.term.allPanes().some((p) => p.key === ${JSON.stringify('transcript:' + taskID)})`, '关掉任务过程窗格');
  await openRow('交付导出');
  await until(`__loom.term.allPanes().some((p) => p.key === ${JSON.stringify('transcript:' + taskID)})`, '点完成的需求行：打开完成它的任务');
  ok(true, '点完成的需求行：打开完成它的任务');

  // 6d. FT24-02 合入 on 最近 7 天: counts, untick → copy, 换分支.
  await ev(`window.loom.command('dailyDigest')`);
  await until(`!!document.querySelector('.dg-wrap .dg-range')`, '回顾弹层');
  await clickText('.dg-range', '最近 7 天');
  await until(`document.querySelector('.dg-merged')?.textContent.includes('3 个提交')`, '最近 7 天显示合入一节');
  const mergedText = await ev(`document.querySelector('.dg-merged').textContent`);
  ok(await ev(`document.querySelector('.dg-merged .dg-ws-name').textContent`) === 'proj', '合入：仓库显示名字而不是完整路径');
  ok(mergedText.includes('main（默认）') && mergedText.includes('导出按钮') && mergedText.includes('feat 1 · fix 1 · 未分类 1'), '合入：默认分支、按类型计数、feat 列主题');
  await clickText('.dg-merged label.dg-check', '空列表');
  await ev(`window.__copied = null`);
  await clickText('.dialog button', '复制为 Markdown');
  await until(`typeof window.__copied === 'string'`, '复制 Markdown（合入）');
  const copiedMerged = await ev(`window.__copied`);
  ok(copiedMerged.includes('## 合入') && copiedMerged.includes('- web：导出按钮') && !copiedMerged.includes('- api：空列表'), '取消勾选的提交不进复制内容，其它保留');
  await clickText('.dg-merged .dg-branch', 'main');
  await until(`[...document.querySelectorAll('.dialog')].length === 2 && !!document.querySelectorAll('.dialog')[1].querySelector('input')`, '换分支输入框');
  await ev(`(() => { const i = document.querySelectorAll('.dialog')[1].querySelector('input'); i.value = 'integrate/next'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await clickText('.dialog footer button', '确定');
  await until(`document.querySelector('.dg-merged')?.textContent.includes('集成线功能') && document.querySelector('.dg-merged').textContent.includes('4 个提交')`, '换成集成分支后重读');
  ok(!(await ev(`document.querySelector('.dg-merged .dg-branch').textContent`)).includes('默认'), '换分支：显示自定分支并重读该分支的合入');
  await ev(`document.querySelector('.dg-merged').scrollIntoView()`);
  await shot('1280-digest-merged');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);
  const badBranch = await fetch(BASE + '/api/digest/branch', { method: 'PUT', headers: AUTH, body: JSON.stringify({ repo: proj + '/.git', branch: 'nope' }) });
  ok(badBranch.status === 400, '不存在的分支返回 400');

  // 6e. FT32-05: an empty 今天 offers the earlier ranges (stub only the read).
  await ev(`(async () => { const m = await import('/js/api.js'); const table = m.apiFor(__loom.activeHostID()); window.__realDigest = table.digest; table.digest = async (f, t, w) => (new Date(f) >= new Date(new Date().setHours(0, 0, 0, 0)) ? { from: f, to: t, timezone: 'Local', workspaces: [], merged: [], usage: { hasData: false }, todos: [], markdown: '# x' } : window.__realDigest(f, t, w)); })()`);
  await ev(`window.loom.command('dailyDigest')`);
  await until(`!!document.querySelector('.dg-empty-acts')`, '今天为空时出现「看昨天」「看近 7 天」');
  await shot('1280-digest-empty-today');
  await clickText('.dg-empty-acts button', '看近 7 天');
  await until(`document.querySelector('.dg-range.on')?.dataset.range === 'week' && !document.querySelector('.dg-empty-acts') && !!document.querySelector('.dg-merged')`, '点「看近 7 天」切到最近 7 天');
  ok(true, '今天为空：一键换成近 7 天');
  await ev(`(async () => { const m = await import('/js/api.js'); m.apiFor(__loom.activeHostID()).digest = window.__realDigest; })()`);
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);

  // US-04/US-08: plancc's transcript is <session>.jsonl of its run, so the
  // usage goes to the PlanFake CLI and to the run's 按 Agent row, which opens
  // the Agent's terminal like a review row.
  // The row is named in the background (BG101-01): the first read may still
  // show the run id.
  let runUsage, agentRow;
  for (let i = 0; i < 100; i++) {
    runUsage = await api('GET', '/api/usage/summary?days=1');
    agentRow = runUsage.byAgent.find((r) => r.run === planRun);
    if (agentRow?.name === '完成登录') break;
    await sleep(100);
  }
  ok(runUsage.byCli.some((r) => r.name === 'PlanFake' && r.input === 1000) && agentRow?.name === '完成登录' && agentRow.kind === 'agent' && agentRow.input === 1000,
    `用量按 run 归到 PlanFake 和「完成登录」（${JSON.stringify({ cli: runUsage.byCli.map((r) => r.name), agent: agentRow })}）`);
  await ev(`document.querySelector('.sb-item.usage').click()`);
  await until(`[...document.querySelectorAll('.us-agents .us-rank-open')].some((b) => b.textContent.includes('完成登录'))`, '用量面板「按 Agent」有完成登录');
  await ev(`(() => { const d = document.querySelector('details[data-key="usage-totals"]'); if (d && !d.open) d.querySelector('summary')?.click(); })()`);
  await clickText('.us-agents .us-rank-open', '完成登录');
  await until(`!document.querySelector('.usage-panel') && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(planCard.terminal)}`, '点「按 Agent」的行：关闭面板并聚焦它的终端');
  ok(true, '点「按 Agent」的行：关闭面板并聚焦它的终端');
  // 6g. FT24-03: the review's Agent row carries its own output tokens;
  // (the 按 Agent click above read its result: 空闲)
  // 「最多的 5 个 Agent」 lists the run with its state and opens it; the
  // session no run maps to is 「其他」 under its cwd.
  const perAgent = await api('GET', '/api/digest');
  const planUsage = perAgent.workspaces.flatMap((w) => w.agents).find((a) => a.id === planRun);
  const planTop = (perAgent.usage.byAgent || []).find((a) => a.id === planRun);
  ok(planUsage?.outputTokens === 500 && planTop?.name === '完成登录' && planTop.state === 'open' && planTop.total === 4700 && perAgent.usage.other?.dirs?.some((d) => d.name === '~/elsewhere'),
    `回顾 Agent 行带输出 token，用量一节列出 Agent 和「其他」目录（${JSON.stringify({ out: planUsage?.outputTokens, top: planTop, other: perAgent.usage.other })}）`);
  ok(perAgent.markdown.includes('- 最多的 Agent：完成登录 4,700（空闲') && perAgent.markdown.includes('~/elsewhere'), '本机 Markdown 带最多的 Agent（状态）和「其他」目录');
  await ev(`window.loom.command('dailyDigest')`);
  await until(`document.querySelector('.dg-usage-agents')?.textContent.includes('完成登录')`, '用量一节「最多的 5 个 Agent」');
  const topText = await ev(`document.querySelector('.dg-usage-agents').textContent`);
  ok(topText.includes('空闲') && topText.includes('Token 4700') && topText.includes('不是 Argo 启动的会话') && topText.includes('~/elsewhere'), `「最多的 5 个 Agent」带最终状态、Token，「其他」按目录（${topText}）`);
  ok((await ev(`[...document.querySelectorAll('.dg-ws .dg-row')].find((r) => r.textContent.includes('完成登录'))?.textContent || ''`)).includes('输出 500 token'), '弹层 Agent 行带「输出 500 token」');
  await ev(`document.querySelector('.dg-usage-agents').scrollIntoView()`);
  await shot('1280-digest-top-agents');
  await clickText('.dg-usage-agents .dg-row.dg-link', '完成登录');
  await until(`!document.querySelector('.dg-wrap') && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(planCard.terminal)}`, '点「最多的 Agent」的行：关闭回顾并聚焦它的终端');
  ok(true, '点「最多的 Agent」的行：关闭回顾并聚焦它的终端');

  // 6h. FT44-04: 「给自己留一句…」 from the Agent row's menu: a mark at the
  // row's end (full text on hover), the review lists it first with the note,
  // nothing goes to the Agent, and closing its terminal clears it.
  const noteCard = (await api('GET', `/api/agents?ws=${ws.id}`)).find((a) => a.run === twins[0]);
  const NOTE = '等 SCM 编完再跑压测';
  const rowSel = `.t-row.agent-row[data-id="agent:${noteCard.terminal}"]`;
  const rightClick = async (sel) => {
    const r = await until(`(() => { const e = document.querySelector(${JSON.stringify(sel)}); if (!e) return null; e.scrollIntoView({ block: 'center' }); const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`, `可右键：${sel}`);
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'right', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'right', clickCount: 1 });
    await until(`!!document.querySelector('.menu[role="menu"]')`, '右键菜单');
  };
  // The note's own dialog (the directory picker under it has an input too).
  const NOTE_DLG = `[...document.querySelectorAll('.dialog')].find((d) => d.textContent.includes('给自己留一句'))`;
  const fillPrompt = async (text) => {
    await until(`!!${NOTE_DLG}?.querySelector('input.text')`, '留言输入框');
    await ev(`(() => { const d = ${NOTE_DLG}, i = d.querySelector('input.text'); i.value = ${JSON.stringify(text)}; i.dispatchEvent(new Event('input', { bubbles: true })); [...d.querySelectorAll('footer button')].find((b) => b.textContent.includes('确定')).click(); })()`);
    await until(`!${NOTE_DLG}`, '留言对话框关闭');
  };
  const before = (await api('GET', `/api/agents/${encodeURIComponent(twins[0])}`)).queued || 0;
  await rightClick(rowSel);
  await clickText('.menu [role^="menuitem"]', '给自己留一句');
  await fillPrompt(NOTE);
  const notesSlotExpr = `'loom.selfNotes.' + (window.__loom?.activeHostID?.() || 'self')`;
  await until(`document.querySelector(${JSON.stringify(rowSel + ' .self-note')})?.title === ${JSON.stringify(NOTE)}`, 'Agent 行尾出现留言标记，悬停看全文');
  ok(JSON.parse(await ev(`localStorage.getItem(${notesSlotExpr})`)).agents[twins[0]]?.text === NOTE, '留言存在页面用户状态 loom.selfNotes.<host>（按 run）');
  await shot('1280-self-note-row');
  await ev(`window.loom.command('dailyDigest')`);
  await until(`document.querySelector('.dg-body')?.firstElementChild?.classList.contains('dg-self-notes')`, '回顾最前面是「留给自己的话」');
  const notesText = await ev(`document.querySelector('.dg-self-notes').textContent`);
  ok(notesText.includes('留给自己的话（1）') && notesText.includes('同名出错') && notesText.includes(NOTE) && notesText.includes('出错'), `「留给自己的话」带 Agent 状态和留言（${notesText}）`);
  const noteName = `同名出错 · ${wsReport.agents.find((a) => a.id === twins[0]).nameTag}`;
  ok(await ev(`[...document.querySelectorAll('.dg-body .dg-title')].filter((t) => t.textContent === ${JSON.stringify(noteName)}).length`) === 1, `有留言的 Agent（${noteName}）只列一次，不在工作区分组里重复出现`);
  await shot('1280-digest-self-notes');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);
  const after = await api('GET', `/api/agents/${encodeURIComponent(twins[0])}`);
  ok((after.queued || 0) === before && !JSON.stringify(after).includes(NOTE), '留言不发给 Agent（队列和 Agent 记录里都没有）');
  ok(!(await api('GET', '/api/notify/status').then((s) => JSON.stringify(s)).catch(() => '')).includes(NOTE), '留言不进通知');
  await api('DELETE', `/api/terminals/${noteCard.terminal}`);
  await until(`!JSON.parse(localStorage.getItem(${notesSlotExpr}) || '{"agents":{}}').agents[${JSON.stringify(twins[0])}]`, 'Agent 终端关闭（退役）后留言被清掉', 30000);
  ok(true, 'Agent 终端关闭（退役）后留言被清掉');

  // An Agent whose terminal is gone resumes its native session.
  await api('DELETE', `/api/terminals/${planCard.terminal}`);
  for (let i = 0; i < 100 && (await api('GET', `/api/agents?ws=${ws.id}`)).some((a) => a.run === planRun); i++) await sleep(100);
  await openRow('完成登录');
  await until(`document.querySelector('.toasts')?.textContent.includes('已续接会话')`, '点终端已关闭的 Agent 行：续接它的原生会话');
  ok(true, '点终端已关闭的 Agent 行：续接它的原生会话');
  await shot('1280-digest-resumed');

  // 6c. WF-19: once a day, 「昨天 N 项没做完」 in the status bar. The page's
  // own boot check (5 s after ready, then one digest read) must have marked
  // the real today first: on a busy machine it can still be running, and
  // its late mark of today would overwrite the later day marked below.
  const hintSlotExpr = `'loom.digestHintDay.' + (window.__loom?.activeHostID?.() || 'self')`;
  const realDay = await ev(`(() => { const d = new Date(), p = (n) => String(n).padStart(2, '0'); return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()); })()`);
  await until(`localStorage.getItem(${hintSlotExpr}) === ${JSON.stringify(realDay)}`, '页面自己的当天检查已记下今天');
  const hintJS = (days) => `(async () => (await import('/js/digest.js')).checkDigestHint({ now: new Date(Date.now() + ${days} * 86400000) }))()`;
  const n = await ev(hintJS(1));
  ok(n >= 2, `明天打开时，今天的未完成项被计数（${n}：等你处理 + 未完成计划）`);
  await until(`document.querySelector('#statusbar .dg-hint')?.textContent.includes('昨天 ${n} 项没做完')`, '状态栏出现「昨天 N 项没做完」');
  await shot('1280-digest-hint');
  ok(await ev(hintJS(1)) === null, '同一天再次检查不重复提示');
  await clickText('#statusbar .dg-hint button', '看回顾');
  await until(`document.querySelector('.dg-range.on')?.dataset.range === 'custom' && document.querySelector('.dg-range.on').textContent.startsWith('昨天') && !document.querySelector('#statusbar .dg-hint')`, '点提示：打开回顾且默认「昨天」，提示消失');
  ok(true, '点提示：打开回顾且默认「昨天」，提示消失');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);
  const fakeDay = await ev(`(() => { const d = new Date(Date.now() + 86400000), p = (n) => String(n).padStart(2, '0'); return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()); })()`);
  ok(await ev(`localStorage.getItem(${hintSlotExpr})`) === fakeDay, `已读记录按本地日期写入（${fakeDay}），刷新和其它标签页当天不再提示`);
  // The × closes it too (cleared record = a fresh day for this check).
  await ev(`localStorage.removeItem(${hintSlotExpr})`);
  ok((await ev(hintJS(1))) === n, '清掉已读记录后重新到期');
  await until(`!!document.querySelector('#statusbar .dg-hint')`, '提示再次出现');
  await ev(`document.querySelector('#statusbar .dg-hint .dg-hint-close').click()`);
  await until(`!document.querySelector('#statusbar .dg-hint') && !document.querySelector('.dg-wrap')`, '点 × 关闭提示，不打开回顾');
  ok(true, '点 × 关闭提示，不打开回顾');
  // FT148-02: hinted two days before the (injected) day: the window starts
  // on that day and the hint names it.
  const twoBack = await ev(`(async () => { const { addDays } = await import('/js/tz.js'); return addDays(${JSON.stringify(realDay)}, -1); })()`);
  await ev(`localStorage.setItem(${hintSlotExpr}, ${JSON.stringify(twoBack)})`);
  const label = await ev(`(async () => (await import('/js/digest-model.js')).hintRange(${JSON.stringify(twoBack)}, ${JSON.stringify(fakeDay)}).label)()`);
  const n2 = await ev(hintJS(1));
  ok(label.endsWith('以来') && n2 >= 1, `上次提示在两天前：窗口从那天开始（${label} ${n2} 项）`);
  await until(`document.querySelector('#statusbar .dg-hint')?.textContent.includes(${JSON.stringify(label)})`, '状态栏写「周X以来 N 项没做完」');
  await clickText('#statusbar .dg-hint button', '看回顾');
  await until(`document.querySelector('.dg-range.on')?.dataset.range === 'custom' && document.querySelector('.dg-range.on').textContent.includes(${JSON.stringify(label)})`, '点提示：回顾打开同一段日期');
  ok(true, '「周X以来」提示打开同一段日期的回顾');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);

  // 6f. FT148-01: an Agent whose result was read folds into 「另有 N 个空闲 Agent」.
  // Its push still shows under 「提交与对外操作」 (FT4-05), not as a status row.
  const seenRun = await launch('PlanFake');
  await rename(seenRun, '看过的');
  await waitFinished(seenRun);
  await api('POST', `/api/agents/${encodeURIComponent(seenRun)}/seen`);
  const afterSeen = await api('GET', `/api/digest`);
  const seenRow = afterSeen.workspaces.flatMap((w) => w.agents).find((a) => a.id === seenRun);
  ok(seenRow?.state === 'open' && !afterSeen.todos.some((t) => t.id === seenRun) && /另有 \d+ 个空闲 Agent/.test(afterSeen.markdown) && !afterSeen.markdown.replace(/### 提交与对外操作[^]*?\n\n/, '').includes('**看过的**'),
    `看过结果的空闲 Agent 记为 open、不进待办、Markdown 折叠成一行（${seenRow?.state}）`);
  await ev(`window.loom.command('dailyDigest')`);
  await until(`/另有 \\d+ 个空闲 Agent/.test(document.querySelector('.dg-open summary')?.textContent || '')`, '弹层折叠「另有 N 个空闲 Agent」');
  ok(true, '弹层把看过结果的空闲 Agent 折叠成一行');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);

  // 7. Scheduled send to the v1.39 target, exactly once, then a missed plan.
  // The review Markdown goes only to a target that includes the summary
  // (FT14-01); the others get the counts.
  const target = await api('PUT', '/api/notify/targets', {
    publicUrl: '', targets: [{ name: '回顾群', kind: 'json', url: webhookURL, events: ['task.done'], includeBody: true, onlyWhenAway: false, enabled: true }],
  });
  const targetID = target.targets[0].id;
  const planAt = new Date(Date.now() + 70_000);
  planAt.setSeconds(0, 0);
  const settings = await api('PUT', '/api/digest/settings', {
    enabled: true, time: `${pad(planAt.getHours())}:${pad(planAt.getMinutes())}`, targets: [targetID], onlyWhenContent: true,
  });
  ok(settings.enabled && settings.nextPlan, '每日回顾设置保存并算出下次计划');
  ok(new Date(settings.nextPlan).getTime() === planAt.getTime(), `下次计划是 ${planAt.toISOString()}`);
  await api('POST', '/api/digest/_test/tick', { at: settings.nextPlan });
  for (let i = 0; i < 100 && !received.some((r) => r.json?.event === 'notify.digest'); i++) await sleep(100);
  const pushed = received.filter((r) => r.json?.event === 'notify.digest');
  ok(pushed.length === 1, '到点发送一次每日回顾');
  ok(typeof pushed[0]?.json?.markdown === 'string' && pushed[0].json.markdown.includes('# Argo 每日回顾'), 'Webhook 收到 JSON + markdown');
  ok(pushed[0].json.markdown.includes('**完成登录** · 推送到远端 ×1') && !pushed[0].json.markdown.includes('git push'), '外发的「提交与对外操作」只有计数，不带命令');
  ok(pushed[0].json.markdown.includes('- 完成 1 · 待办 1 · 不做 1') && !/交付导出|补一个图表|成本太高/.test(pushed[0].json.markdown), '外发的需求一节只有计数，不带原话、证据和原因');
  const afterSend = await api('GET', '/api/digest/settings');
  ok(afterSend.lastOk && afterSend.lastResults?.[0]?.ok && afterSend.lastSentPlan, '发送结果可见且计划已记录');

  // The same plan is never sent twice (a restart-equivalent tick).
  await api('POST', '/api/digest/_test/tick', { at: settings.nextPlan });
  await sleep(400);
  ok(received.filter((r) => r.json?.event === 'notify.digest').length === 1, '同一计划重复 tick 不重发');

  // A plan missed past the grace window is skipped and noted next time.
  const nextPlan = afterSend.nextPlan;
  const late = new Date(new Date(nextPlan).getTime() + 60 * 60 * 1000);
  await api('POST', '/api/digest/_test/tick', { at: late.toISOString() });
  await sleep(300);
  ok(received.filter((r) => r.json?.event === 'notify.digest').length === 1, '错过宽限的计划不补发');
  const noted = await api('GET', `/api/digest?from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(now.toISOString())}`);
  ok((noted.notes || []).some((n) => n.includes('因 Argo 未运行已跳过')), '下次回顾注明错过的计划');

  // 8a. FT44-04 on a task: 「给自己留一句…」 from its row's menu in 选择工作目录
  // marks the row; the review lists it under its workspace's name; a task
  // retired elsewhere (here: the API, then the page's own re-read) clears it.
  const TASK_NOTE = 'B 的方案还没看，先别合';
  await api('POST', `/api/workspaces/${ws.id}/tasks`, { name: 'note-task', repos: [proj] });
  await ev(`(async () => (await import('/js/state.js')).refreshProjectViews())()`);
  await ev(`void __loom.sidebar.openDirectories(__loom.app.ws)`);
  await until(`!!document.querySelector('.dialog .directory-option')`, '工作目录选择器打开');
  const taskSel = `.directory-option[aria-label^="note-task"]`;
  await rightClick(taskSel);
  await clickText('.menu [role^="menuitem"]', '给自己留一句');
  await fillPrompt(TASK_NOTE);
  await until(`document.querySelector(${JSON.stringify(taskSel + ' .self-note')})?.title === ${JSON.stringify(TASK_NOTE)}`, '任务行出现留言标记（对话框不关也会重画）');
  ok(JSON.parse(await ev(`localStorage.getItem(${notesSlotExpr})`)).tasks[ws.id]?.['note-task']?.text === TASK_NOTE, '任务留言按 工作区 + 任务名 存');
  await shot('1280-self-note-task');
  await clickText('.dialog footer button', '关闭');
  await ev(`window.loom.command('dailyDigest')`);
  await until(`document.querySelector('.dg-self-notes')?.textContent.includes(${JSON.stringify(TASK_NOTE)})`, '回顾列出任务留言');
  ok((await ev(`document.querySelector('.dg-self-notes').textContent`)).includes('note-task') && (await ev(`document.querySelector('.dg-self-notes').textContent`)).includes('演示'), '任务留言带任务名和工作区名');
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);
  await api('DELETE', `/api/workspaces/${ws.id}/tasks/note-task`);
  await ev(`(async () => (await import('/js/state.js')).refreshProjectViews())()`);
  await until(`!JSON.parse(localStorage.getItem(${notesSlotExpr}) || '{"tasks":{}}').tasks[${JSON.stringify(ws.id)}]`, '任务退役后留言被清掉');
  ok(true, '任务退役后留言被清掉');

  // 8. Settings page shows the group and the last result.
  await size(1280);
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!!document.querySelector('.settings-tabs, .settings-nav')`, '设置页打开');
  await clickText('.settings-nav button', '通知');
  await until(`document.querySelector('.settings-content')?.textContent.includes('每日回顾')`, '设置页出现每日回顾');
  const settingsText = await ev(`document.querySelector('.settings-content').textContent`);
  ok(settingsText.includes('发送到') && settingsText.includes('上次发送') && settingsText.includes('回顾群'), '设置页显示目标与最近一次结果');
  ok(settingsText.includes('发送日') && (await api('GET', '/api/digest/settings')).days === 'daily', 'FT148-04：设置页有「发送日」，默认每天');
  await shot('1280-digest-settings');

  await size(900);
  await shot('900-digest-settings');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  webhook.close();
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo + Chromium）通过');
