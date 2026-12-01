#!/usr/bin/env node
// Real loomd + ptyd + Chromium e2e for usage statistics. A private HOME holds
// fixture Claude/Codex transcripts with known token counts; the page must show
// today's tokens in the status bar and the panel must show the 7-day chart and
// CLI/model/workspace rankings. Screenshots are taken at 1280 and 900 px.
//
//   node web/dev/e2e-usage-stats.mjs [--loomd <path>] [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir, recordOwned, stopOwned, taskFixtureConfig } from './e2e-args.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';
import { disposeAll, finishResources, ownedTempDir, processIdentity, registerDisposer, registerProcess } from './test-resources.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-usage-stats');

const runtime = ownedTempDir('usage-stats-e2e-');
const env = {
  ...runMarker(),
  PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/home`, SHELL: '/bin/bash',
  // loomd runs like on the SG development machine (UTC); the page is in
  // Asia/Shanghai and reports it (US-07).
  LANG: 'C.UTF-8', TZ: 'UTC',
  XDG_CONFIG_HOME: `${runtime}/config`, XDG_STATE_HOME: `${runtime}/state`,
  XDG_DATA_HOME: `${runtime}/data`, XDG_CACHE_HOME: `${runtime}/cache`,
  XDG_RUNTIME_DIR: `${runtime}/run`,
};
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_DATA_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, `${runtime}/bin`, `${runtime}/home/.claude/projects/-work-usage-e2e`, `${runtime}/home/.homecc`, `${runtime}/home/.codex/sessions/2026/11/02`]) {
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
}
provideRipgrep(env.HOME);
// This scenario does not open the editor; satisfy its install probe privately.
const vscodeInstall = `${env.XDG_DATA_HOME}/loom/vscode/openvscode-server-v1.109.5-linux-x64`;
for (const [file, mode] of [[`${vscodeInstall}/bin/openvscode-server`, 0o700], [`${vscodeInstall}/node`, 0o700], [`${vscodeInstall}/out/server-main.js`, 0o600]]) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, '# fixture only: editor is not exercised\n', { mode });
}
fs.writeFileSync(`${runtime}/bin/codex`, '#!/bin/sh\nif [ "$1" = --version ]; then echo "codex-cli 0.116.0"; exit 0; fi\nexit 97\n', { mode: 0o700 });
const projA = `${runtime}/work/project-a`;
const projB = `${runtime}/work/project-b`;
fs.mkdirSync(projA, { recursive: true });
fs.mkdirSync(projB, { recursive: true });
// feat/usage-by-repo: a repository outside every Project, with a linked
// worktree. Only git metadata is written; no git command runs.
const repoMain = `${runtime}/work/repos/loom/main`;
const repoWorktree = `${runtime}/work/repos/loom/worktrees/feat-x`;
const repoAdmin = `${repoMain}/.git/worktrees/feat-x`;
fs.mkdirSync(`${repoMain}/.git/objects`, { recursive: true });
fs.mkdirSync(`${repoMain}/.git/refs`, { recursive: true });
fs.writeFileSync(`${repoMain}/.git/HEAD`, 'ref: refs/heads/main\n');
fs.mkdirSync(repoAdmin, { recursive: true });
fs.writeFileSync(`${repoAdmin}/HEAD`, 'ref: refs/heads/feat-x\n');
fs.writeFileSync(`${repoAdmin}/commondir`, '../..\n');
fs.mkdirSync(`${repoMain}/src`, { recursive: true });
fs.mkdirSync(`${repoWorktree}/web`, { recursive: true });
fs.writeFileSync(`${repoWorktree}/.git`, `gitdir: ${repoAdmin}\n`);

const token = 'c'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const configDir = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(configDir, { recursive: true, mode: 0o700 });
// US-11: alt-codex keeps its own CODEX_HOME; US-04: fake-cc shares ~/.claude
// and declares the models it serves.
fs.writeFileSync(`${runtime}/bin/alt-codex`, '#!/bin/sh\nexport CODEX_HOME="${ALT_CODEX_HOME:-$HOME/.alt-codex}"\nexec codex "$@"\n', { mode: 0o700 });
fs.writeFileSync(`${runtime}/bin/fake-cc`, '#!/bin/sh\nexec claude --model vendor-model "$@"\n', { mode: 0o700 });
fs.writeFileSync(`${runtime}/bin/claude`, '#!/bin/sh\nif [ "$1" = "--version" ]; then echo "2.1.0 (Claude Code)"; exit 0; fi\nsleep 5\n', { mode: 0o700 });
fs.writeFileSync(`${runtime}/bin/sharedcc`, '#!/bin/sh\nexec claude "$@"\n', { mode: 0o700 });
fs.writeFileSync(`${runtime}/bin/homecc`, '#!/bin/sh\nexport CLAUDE_CONFIG_DIR="$HOME/.homecc"\nexec claude "$@"\n', { mode: 0o700 });
fs.writeFileSync(`${configDir}/config.json`, JSON.stringify(taskFixtureConfig({
  profiles: [
    { name: 'Alt Codex', engine: 'codex', command: 'alt-codex' },
    { name: 'fake-cc', engine: 'claude', command: 'fake-cc', models: ['vendor/*'] },
    { name: 'sharedcc', engine: 'claude', command: 'sharedcc' },
    { name: 'Home CC', engine: 'claude', command: 'homecc' },
  ],
  gateway: { listen: '127.0.0.1:0' },
  usage: {
    currency: 'USD',
    pricing: {
      'claude-sonnet-4-5': { input: 3, output: 15, cache_read: 0.3, cache_write: 3.75 },
      'gpt-5-codex': { input: 1, output: 4, cache_read: 0.1 },
    },
  },
})), { mode: 0o600 });

const now = new Date();
const day = (offset) => new Intl.DateTimeFormat('en-CA', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
}).format(new Date(now.getTime() + offset * 86400000));
const today = day(0);
const yesterday = day(-1);
const stamp = (date, hour = 12) => `${date}T${String(hour).padStart(2, '0')}:00:00+08:00`;

const claudeRecord = (id, date, input, output, read, write, cwd = projA, hour = 12) => JSON.stringify({
  type: 'assistant', timestamp: stamp(date, hour), cwd, uuid: 'u-' + id,
  message: {
    id, model: 'claude-sonnet-4-5-20250929',
    usage: { input_tokens: input, output_tokens: output, cache_read_input_tokens: read, cache_creation_input_tokens: write },
  },
}) + '\n';
const codexRecord = (date, input, cached, output) => JSON.stringify({
  type: 'event_msg', timestamp: stamp(date, 13),
  payload: { type: 'token_count', info: { last_token_usage: { input_tokens: input, cached_input_tokens: cached, output_tokens: output, total_tokens: input + output } } },
}) + '\n';

const claudeFile = `${env.HOME}/.claude/projects/-work-usage-e2e/s1.jsonl`;
fs.writeFileSync(claudeFile,
  claudeRecord('msg-1', today, 1000, 500, 3000, 2000) +
  // A duplicated native record must not be counted twice.
  claudeRecord('msg-1', today, 1000, 500, 3000, 2000) +
  // 03:00 in Shanghai is 19:00Z of the day before: the zone decides its day.
  claudeRecord('msg-2', yesterday, 100, 50, 0, 0, `${runtime}/elsewhere`, 3), { mode: 0o600 });
const dayBefore = (date) => new Date(Date.parse(date + 'T00:00:00Z') - 86400000).toISOString().slice(0, 10);
// 20 days back (only in the 30-day range): a vendor reply in a directory below
// HOME that is no Project (UD-10), and a alt-codex call (US-11).
const old = day(-20);
fs.mkdirSync(`${env.HOME}/style_demand`, { recursive: true });
fs.writeFileSync(`${env.HOME}/.claude/projects/-work-usage-e2e/s-old.jsonl`, JSON.stringify({
  type: 'assistant', timestamp: stamp(old), cwd: `${env.HOME}/style_demand`, uuid: 'u-old',
  message: { id: 'msg-old', model: 'vendor/claude-opus-5-5', usage: { input_tokens: 400, output_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } },
}) + '\n', { mode: 0o600 });
fs.mkdirSync(`${env.HOME}/.alt-codex/sessions/2026/10/15`, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${env.HOME}/.alt-codex/sessions/2026/10/15/rollout-alt.jsonl`,
  JSON.stringify({ type: 'turn_context', timestamp: stamp(old), payload: { cwd: projB, model: 'gpt-5-codex' } }) + '\n' + codexRecord(old, 300, 0, 0), { mode: 0o600 });
const codexFile = `${env.HOME}/.codex/sessions/2026/11/02/rollout-usage.jsonl`;
fs.writeFileSync(codexFile,
  JSON.stringify({ type: 'session_meta', timestamp: stamp(today), payload: { id: 'codex-usage', cwd: projB } }) + '\n' +
  JSON.stringify({ type: 'turn_context', timestamp: stamp(today), payload: { cwd: projB, model: 'gpt-5-codex' } }) + '\n' +
  codexRecord(today, 2000, 500, 300) +
  codexRecord(yesterday, 200, 0, 20) +
  JSON.stringify({ type: 'event_msg', timestamp: now.toISOString(), payload: { type: 'task_complete', turn_id: 'turn-upstream-429', error: { message: 'exceeded retry limit, last status: 429 Too Many Requests' } } }) + '\n', { mode: 0o600 });

// The repository's main checkout and its linked worktree: the 30-day view
// must merge them into one 「loom」 row and keep each worktree as a child.
fs.writeFileSync(`${env.HOME}/.claude/projects/-work-usage-e2e/s-repo.jsonl`,
  claudeRecord('msg-repo-main', old, 600, 0, 0, 0, `${repoMain}/src`) +
  claudeRecord('msg-repo-wt-1', old, 300, 0, 0, 0, `${repoWorktree}/web`) +
  claudeRecord('msg-repo-wt-2', old, 100, 0, 0, 0, repoWorktree), { mode: 0o600 });
// Three external Claude sessions hit the same bounded upstream category. Two
// errors per session form a burst; the duplicated native id is counted once.
// The initial errors are 30 s old: the default 10 m hint sees them, while a
// later 4 s gate window must not reuse them.
const upstreamError = (id, stamp = now.toISOString()) => JSON.stringify({
  type: 'assistant', timestamp: stamp, cwd: projA, uuid: 'u-' + id, isApiErrorMessage: true,
  message: { id, model: 'vendor/model-a', role: 'assistant', content: [{ type: 'text', text: 'API Error: 503 no eligible upstream account' }] },
}) + '\n';
const initialUpstream = new Date(now.getTime() - 30000).toISOString();
for (const sid of ['aaaaaaaa-0000-0000-0000-000000000001', 'aaaaaaaa-0000-0000-0000-000000000002', 'aaaaaaaa-0000-0000-0000-000000000003']) {
  fs.writeFileSync(`${env.HOME}/.claude/projects/-work-usage-e2e/${sid}.jsonl`, upstreamError(`msg-${sid}-a`, initialUpstream) + upstreamError(`msg-${sid}-b`, initialUpstream), { mode: 0o600 });
}
fs.appendFileSync(`${env.HOME}/.claude/projects/-work-usage-e2e/aaaaaaaa-0000-0000-0000-000000000001.jsonl`, upstreamError('msg-aaaaaaaa-0000-0000-0000-000000000001-a'));

trackTestEnv(env);
const children = [];
function own(child, label) {
  let error;
  child.once('error', value => { error = String(value); });
  const entry = { label, closed: new Promise(resolve => child.once('close', (code, signal) => resolve({ code, signal, ...(error ? { error } : {}) }))) };
  children.push(entry);
  entry.identity = registerProcess(child, env);
  assert.ok(entry.identity, `private ${label} process identity`);
  return entry;
}
async function command(args) {
  const child = spawn(binary, args, { env, stdio: ['ignore', 'pipe', 'pipe'] });
  const entry = own(child, args.join(' '));
  let stdout = '', stderr = '';
  child.stdout.on('data', data => { stdout += data; });
  child.stderr.on('data', data => { stderr += data; });
  const exit = await entry.closed;
  if (exit.error) throw new Error(exit.error);
  return { status: exit.code, signal: exit.signal, stdout, stderr };
}
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log);
  own(child, name);
  return child;
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const port = await freePort();
const base = `http://127.0.0.1:${port}`;
const headers = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
async function api(method, url, body) {
  const r = await fetch(base + url, { method, headers, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, 200, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
}
async function wait(fn, label, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${label}（${JSON.stringify(last)}）`);
}

let chrome, page;
let failed = null;
const closePage = registerDisposer(() => page?.close());
const closeBrowser = registerDisposer(() => chrome?.close());
const closeChildren = registerDisposer(async () => {
  assert.deepEqual(await stopOwned(new Map([...recordOwned(env), ...children.filter(entry => entry.identity).map(entry => [entry.identity.pid, entry.identity])]), env), [], 'all private fixture processes exited');
  const exits = await Promise.all(children.map(async entry => {
    const exit = await entry.closed, current = processIdentity(entry.identity?.pid);
    const alive = current && ['pid', 'uid', 'start', 'boot'].every(key => current[key] === entry.identity[key]);
    return { label: entry.label, identity: entry.identity, exit, alive: !!alive };
  }));
  fs.writeFileSync(`${out}/fixture-processes.json`, JSON.stringify(exits, null, 2));
  assert.equal(exits.filter(entry => entry.exit.error || entry.alive).length, 0, 'all registered private children closed');
});
try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), '私有 ptyd socket');
  start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => {
    try { return (await fetch(base + '/api/health', { headers })).ok; } catch { return false; }
  }, 'Argo 健康检查');

  await api('POST', '/api/projects', { name: '项目 A', path: projA });
  await api('POST', '/api/projects', { name: '项目 B', path: projB });

  // The first scan started at serve launch (before the fixtures/projects were
  // written); an explicit refresh picks them up without waiting 30 seconds.
  // Without a page zone, loomd cuts days in its own zone (UTC).
  await api('GET', '/api/usage/summary?days=7&refresh=1');
  const utc = await wait(async () => {
    const s = await api('GET', '/api/usage/summary?days=7');
    return !s.scanning && s.daily.find((d) => d.date === dayBefore(yesterday))?.total === 150 ? s : null;
  }, 'UTC 下的扫描');
  assert.equal(utc.timezone, 'UTC');
  assert.deepEqual(await api('GET', '/api/timezone'), { timezone: 'UTC', source: 'host', host: 'UTC' });

  // US-07: the page reports Asia/Shanghai; loomd re-cuts every day there, and
  // the review and the scheduled send read the same zone.
  const switched = await api('GET', '/api/usage/summary?days=7&tz=Asia%2FShanghai');
  assert.equal(switched.timezone, 'Asia/Shanghai');
  const summary = await wait(async () => {
    const s = await api('GET', '/api/usage/summary?days=7');
    return !s.scanning && s.today?.total === 8800 ? s : null;
  }, '按 Asia/Shanghai 重建');
  assert.equal(summary.timezone, 'Asia/Shanghai');
  assert.equal(summary.daily.find((d) => d.date === dayBefore(yesterday))?.total || 0, 0, '03:00 的调用回到上海时区的昨天');
  assert.deepEqual(await api('GET', '/api/timezone'), { timezone: 'Asia/Shanghai', source: 'page', observed: 'Asia/Shanghai', host: 'UTC' });
  assert.equal((await api('GET', '/api/digest/settings')).timezone, 'Asia/Shanghai');
  const digest = await api('GET', '/api/digest');
  assert.ok(digest.from.startsWith(today + 'T00:00:00+08:00'), `回顾的今天从上海 0 点开始：${digest.from}`);
  assert.equal(JSON.parse(fs.readFileSync(`${configDir}/timezone.json`, 'utf8')).observed, 'Asia/Shanghai');

  assert.equal(summary.today.input, 2500);
  assert.equal(summary.today.output, 800);
  assert.equal(summary.today.cacheRead, 3500);
  assert.equal(summary.today.cacheWrite, 2000);
  assert.equal(summary.today.requests, 2);
  assert.equal(summary.daily.length, 7);
  assert.equal(summary.daily[summary.daily.length - 1].date, today);
  assert.equal(summary.daily[summary.daily.length - 2].total, 370);
  // fake-cc shares ~/.claude, so a session Argo did not start and whose model
  // no wrapper declared is 「未区分」 (US-04).
  assert.equal(summary.byCli[0].name, 'Claude 系（未区分）');
  assert.equal(summary.byCli[0].total, 6650);
  assert.equal(summary.byCli[1].name, 'Codex');
  assert.equal(summary.byCli[1].total, 2520);
  assert.ok(Math.abs(summary.today.cost - 0.02165) < 1e-9, `cost ${summary.today.cost}`);
  const ws = Object.fromEntries(summary.byWorkspace.map((r) => [r.name, r.total]));
  assert.equal(ws['项目 A'], 6500);
  assert.equal(ws['项目 B'], 2520);
  assert.equal(ws['其他'], 150);
  fs.writeFileSync(`${out}/usage-stats-api.json`, JSON.stringify(summary, null, 2) + '\n', { mode: 0o600 });

  const upstream = await wait(async () => {
    const h = await api('GET', '/api/usage/upstream?days=7&refresh=1');
    return h.errors === 7 && h.burst ? h : null;
  }, 'Claude 与 Codex 上游错误聚合');
  const kindCounts = Object.fromEntries(upstream.byKind.map((r) => [r.name, r.errors]));
  assert.deepEqual(kindCounts, { no_eligible_upstream: 6, rate_limit: 1 });
  assert.equal(upstream.burst.sessions, 3);
  assert.equal(upstream.burst.errors, 6);
  assert.ok(upstream.byModel.some((r) => r.name === 'vendor/model-a' && r.errors === 6 && r.sessions === 3));
  assert.ok(upstream.byModel.some((r) => r.name === 'gpt-5-codex' && r.errors === 1));
  assert.ok(upstream.byCli.length > 0);
  const attention = await api('GET', '/api/attention');
  assert.ok(attention.upstream?.text.includes('3 个会话'), JSON.stringify(attention.upstream));
  const cliUpstreamReply = await command(['upstream', 'status', '--json']);
  assert.equal(cliUpstreamReply.status, 0, cliUpstreamReply.stderr || cliUpstreamReply.stdout);
  const cliUpstream = JSON.parse(cliUpstreamReply.stdout);
  assert.equal(cliUpstream.errors, 7);
  assert.equal(cliUpstream.burst.sessions, 3);
  fs.writeFileSync(`${out}/usage-upstream-api.json`, JSON.stringify(upstream, null, 2) + '\n', { mode: 0o600 });

  // Default is advisory only. Opting in holds new tasks, then recovery allows
  // one at a time before the normal pool opens again.
  const initiallyOpen = await api('GET', '/api/upstream/gate');
  assert.equal(initiallyOpen.allowed, true);
  const setLimits = async (patch) => {
    const cap = await api('GET', '/api/tasks/capacity');
    const baseLimits = {
      limit: cap.total, limits: Object.fromEntries(cap.rows.map((r) => [r.key, r.limit])),
      maxLoad: cap.maxLoad, maxCPU: cap.maxCPU, maxMem: cap.maxMem,
      upstream: cap.upstream, upstreamErrors: cap.upstreamErrors, upstreamSessions: cap.upstreamSessions, upstreamHold: cap.upstreamHold,
    };
    await api('PUT', '/api/tasks/limits', { base: baseLimits, next: { ...baseLimits, ...patch } });
  };
  await setLimits({ upstream: true, upstreamHold: '10m', maxCPU: 1, maxMem: 1 });
  const held = await wait(async () => {
    const gate = await api('GET', '/api/upstream/gate');
    return gate.mode === 'hold' ? gate : null;
  }, '开启上游暂缓');
  assert.equal(held.allowed, false);
  assert.ok(held.reason.includes('上游异常，暂缓'));
  assert.equal(held.burst?.windowSec, 600);
  assert.ok(held.burst?.text.includes('10 分钟'), JSON.stringify(held.burst));
  const startTask = async (cwd) => {
    const r = await command(['task', 'start', '--cli', 'sharedcc', '-w', cwd, 'fixture']);
    assert.equal(r.status, 0, r.stderr || r.stdout);
    const lines = r.stdout.trim().split('\n');
    assert.ok(lines[1]?.includes('上游'), r.stdout);
    return lines[0];
  };
  const taskStatus = async (id) => {
    const r = await command(['task', 'status', id, '--json']);
    assert.equal(r.status, 0, r.stderr || r.stdout);
    return JSON.parse(r.stdout);
  };
  // Changing the window must not carry the 10 m burst into a short recovery.
  await setLimits({ upstreamHold: '4s' });
  await wait(async () => (await api('GET', '/api/upstream/gate')).mode === 'open', '改窗口后旧 burst 不复用');
  await setLimits({ upstreamHold: '10s' });
  const freshUpstream = new Date().toISOString();
  for (const sid of ['aaaaaaaa-0000-0000-0000-000000000001', 'aaaaaaaa-0000-0000-0000-000000000002', 'aaaaaaaa-0000-0000-0000-000000000003']) {
    fs.appendFileSync(`${env.HOME}/.claude/projects/-work-usage-e2e/${sid}.jsonl`, upstreamError(`msg-${sid}-fresh-a`, freshUpstream) + upstreamError(`msg-${sid}-fresh-b`, freshUpstream));
  }
  await wait(async () => {
    const h = await api('GET', '/api/usage/upstream?days=7&refresh=1');
    return h.errors >= 13 ? h : null;
  }, '新 burst 写入');
  const held10 = await wait(async () => {
    const gate = await api('GET', '/api/upstream/gate');
    return gate.mode === 'hold' && gate.burst?.windowSec === 10 ? gate : null;
  }, '10 秒窗口下的上游暂缓');
  assert.ok(held10.burst?.text.includes('10 秒'), JSON.stringify(held10.burst));

  const taskIDs = [await startTask(projA), await startTask(projB)];
  for (const id of taskIDs) assert.equal((await taskStatus(id)).queue_reason, 'upstream');
  const blocked = await command(['upstream', 'gate', '--wait', '1s', '--json']);
  assert.equal(blocked.status, 1, blocked.stderr || blocked.stdout);
  assert.equal(JSON.parse(blocked.stdout).allowed, false);
  assert.ok(JSON.parse(blocked.stdout).reason.includes('上游异常'));

  await wait(async () => (await api('GET', '/api/upstream/gate')).mode === 'recovery', '进入上游恢复期', 60000);
  await wait(async () => (await taskStatus(taskIDs[0])).queue_reason !== 'upstream', '恢复期第一个任务放行', 60000).catch(async (e) => {
    throw new Error(`${e.message}：${JSON.stringify({ gate: await api('GET', '/api/upstream/gate'), first: await taskStatus(taskIDs[0]), second: await taskStatus(taskIDs[1]) })}`);
  });
  assert.equal((await taskStatus(taskIDs[1])).queue_reason, 'upstream', '恢复期第二个任务仍限 1 个并发');
  await wait(async () => (await api('GET', '/api/upstream/gate')).mode === 'open', '上游恢复开放名额', 60000);
  await wait(async () => (await taskStatus(taskIDs[1])).queue_reason !== 'upstream', '恢复后第二个任务放行', 60000);
  const gateTimeline = await api('GET', '/api/activity?type=upstream');
  const modes = gateTimeline.items.map((e) => e.kind);
  assert.ok(modes.includes('hold') && modes.includes('recovery') && modes.includes('open'), JSON.stringify(modes));
  for (const id of taskIDs) await command(['task', 'stop', id]);

  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text); });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  await page.send('Emulation.setTimezoneOverride', { timezoneId: 'Asia/Shanghai' });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  const ev = (js) => page.evaluate(js);
  const capture = async (name) => {
    const shot = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(`${out}/${name}`, Buffer.from(shot.data, 'base64'));
  };
  const revealUsageDetails = () => ev(`[...document.querySelectorAll('.us-summary > details')].forEach((d) => { if (!d.open) d.querySelector('summary').click(); })`);
  async function themeShots(stem) {
    await wait(() => ev(`!document.querySelector('.toasts .toast')`), '截图前提示收起');
    const original = await ev(`document.documentElement.getAttribute('data-theme')`);
    for (const theme of ['light', 'dark']) {
      await ev(`document.documentElement.setAttribute('data-theme', ${JSON.stringify(theme)})`);
      await sleep(150);
      const shot = await page.send('Page.captureScreenshot', { format: 'png' });
      fs.writeFileSync(`${out}/${stem}-${theme}.png`, Buffer.from(shot.data, 'base64'));
    }
    await ev(original ? `document.documentElement.setAttribute('data-theme', ${JSON.stringify(original)})` : `document.documentElement.removeAttribute('data-theme')`);
  }
  await wait(() => ev(`document.documentElement.dataset.ready === '1'`), '页面就绪');

  // usage_label-2: the status bar includes all four counters (8800); the panel defaults to fresh tokens (5300).
  // the hit share is 3500 of the 8000-token prompt.
  const statusText = () => ev(`document.querySelector('.sb-item.usage').textContent.trim()`);
  const liveHistoryURL = '/api/tps/history?range=1h&step=60s';
  const idleText = '今日 8800 · 缓存 44%';
  await wait(() => ev(`document.querySelector('.sb-item.usage')?.textContent.includes('今日 8800')`), '状态栏今日');
  assert.match(await ev(`document.querySelector('.sb-item.usage').textContent.trim()`), /^今日 8800 · 缓存 44%/);
  assert.equal(await statusText(), idleText, 'historical transcripts have no live speed');
  const idleBefore = await api('GET', liveHistoryURL);
  assert.equal(idleBefore.rate.rate, 0);
  assert.equal(idleBefore.rate.estimated, 0);

  // Move the existing 500-output-token call into a controlled one-second
  // dispatch/completion interval. Rotate the private native file so the real
  // tail reader reopens it; the four usage counters and duplicate ID stay
  // unchanged. Nothing is mocked in the page or the TPS API.
  const liveAt = Date.now();
  const liveCall = JSON.parse(claudeRecord('msg-1', today, 1000, 500, 3000, 2000));
  liveCall.timestamp = new Date(liveAt).toISOString();
  const dispatch = { type: 'user', timestamp: new Date(liveAt - 1000).toISOString(), cwd: projA, message: { role: 'user', content: 'private live sample' } };
  fs.writeFileSync(claudeFile + '.next',
    claudeRecord('msg-2', yesterday, 100, 50, 0, 0, `${runtime}/elsewhere`, 3) +
    [dispatch, liveCall, liveCall].map((r) => JSON.stringify(r)).join('\n') + '\n', { mode: 0o600 });
  fs.renameSync(claudeFile + '.next', claudeFile);

  await ev(`document.querySelector('.sb-item.usage').click()`);
  await wait(() => ev(`!!document.querySelector('.usage-panel')`), '用量面板');
  // Capture the rendered text and its actual history in the same JS turn.
  // A separate API read can cross a minute boundary before the page polls.
  const readHeadlineSample = () => ev(`(async () => {
    const { subscribe } = await import('/js/tps-live.js');
    let sample;
    const unsubscribe = subscribe((history, error) => {
      sample = { history, error, text: document.querySelector('.us-speed-value').textContent,
        label: document.querySelector('.us-speed-label').textContent };
    });
    unsubscribe();
    return sample;
  })()`);
  function checkHeadlineSample(sample) {
    assert.equal(sample.error, '', '页面实时读数无错误');
    const { history } = sample;
    assert.equal(history.step, 60, '主读数使用页面的 60 秒桶');
    const sampledAt = Date.parse(history.now);
    assert.ok(sampledAt >= liveAt, '页面采样已包含受控调用');
    const lastStart = Date.parse(history.start) + (history.total.length - 1) * 60000;
    assert.equal(lastStart, Math.floor(sampledAt / 60000) * 60000, '末桶对应页面采样时刻');
    // Fixed native fixture: 1000 input + 500 output + 3000 read + 2000 write.
    // After a minute rollover this completed call is in the preceding bucket.
    const expected = lastStart === Math.floor(liveAt / 60000) * 60000 ? '6500 tok/分' : '0 tok/分';
    assert.equal(sample.text, expected, '主读数使用同一次采样的当前分钟固定记账量');
    assert.equal(sample.label, '本分钟总吞吐量（含缓存）');
  }
  // Opening the real panel requests a fresh sample using its normal API and
  // 5 s cadence. The 10 s window must contain exactly 500/10 = 50 tok/s.
  const active = await api('GET', liveHistoryURL);
  assert.equal(active.rate.rate, 50, 'controlled live sample must reach the real TPS meter');
  assert.equal(active.rate.estimated, 0);
  await wait(async () => (await statusText()) === idleText + ' · 50 tok/s', 'exact active speed: 50 tok/s', 15000);
  assert.equal(await statusText(), idleText + ' · 50 tok/s');
  const activeView = await readHeadlineSample();
  checkHeadlineSample(activeView);
  const evidence = { idleBefore: { text: idleText, history: idleBefore }, liveAt, active: { text: await statusText(), history: active, view: activeView } };
  const evidenceFile = `${out}/usage-stats-tps.json`;
  fs.writeFileSync(evidenceFile, JSON.stringify(evidence, null, 2) + '\n', { mode: 0o600 });
  const activeShot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/usage-stats-tps-active.png`, Buffer.from(activeShot.data, 'base64'));
  // Let the real window expire and the existing ticker read it. No paused
  // timers, manufactured idle event or optional speed assertion.
  await wait(async () => (await statusText()) === idleText, 'idle hides the live speed', 25000);
  const idleAfter = await api('GET', liveHistoryURL);
  assert.equal(idleAfter.rate.rate, 0);
  assert.equal(idleAfter.rate.estimated, 0);
  const idleView = await readHeadlineSample();
  checkHeadlineSample(idleView);
  evidence.idleAfter = { text: await statusText(), history: idleAfter, view: idleView };
  fs.writeFileSync(evidenceFile, JSON.stringify(evidence, null, 2) + '\n', { mode: 0o600 });
  await api('GET', '/api/usage/summary?days=7&refresh=1');
  const afterLive = await wait(async () => {
    const s = await api('GET', '/api/usage/summary?days=7');
    return !s.scanning ? s : null;
  }, 'live sample keeps the recorded usage');
  assert.deepEqual(['input', 'output', 'cacheRead', 'cacheWrite', 'requests', 'total'].map((key) => afterLive.today[key]), [2500, 800, 3500, 2000, 2, 8800]);
  console.log('✓ private native sample: idle → exact 50 tok/s → idle; counters 2500/800/3500/2000, total 8800');
  const defaultView = await ev(`({
    charts: [...document.querySelectorAll('.usage-panel .chart')].filter((e) => !e.closest('details:not([open]), [hidden]') && e.getClientRects().length).length,
    openDetails: document.querySelectorAll('.usage-panel .us-details[open]').length,
    fits: document.querySelector('.usage-body').scrollHeight <= document.querySelector('.usage-body').clientHeight,
    burstCount: document.querySelectorAll('.us-up-burst').length,
    burstVisible: !!document.querySelector('.us-up-burst')?.getClientRects().length && !document.querySelector('.us-up-burst')?.closest('details:not([open]), [hidden]'),
  })`);
  assert.equal(defaultView.charts, 1, '默认只展示一张实时吞吐图');
  assert.equal(defaultView.openDetails, 0, '统计和延迟详情默认收起');
  assert.equal(defaultView.fits, true, '默认视图一屏内完整展示');
  checkHeadlineSample(await readHeadlineSample());
  assert.equal(defaultView.burstCount, 1, '当前上游异常提示只有一条');
  assert.equal(defaultView.burstVisible, true, '当前多会话上游异常默认可见');
  await themeShots('usage-focus-default');

  // Native disclosure keyboard access, focus/open state across a summary
  // refresh, and the live chart's node and pointer readout all stay intact.
  await ev(`document.querySelector('[data-key="usage-totals"] > summary').focus()`);
  assert.equal(await ev(`document.activeElement === document.querySelector('[data-key="usage-totals"] > summary')`), true, '原生详情可获得键盘焦点');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  assert.equal(await ev(`document.querySelector('[data-key="usage-totals"]').open`), true, 'Enter 展开原生详情');
  await ev(`(() => {
    window.__usageChart = document.querySelector('.us-live-primary .chart');
    window.__usageFold = document.querySelector('[data-key="usage-totals"]');
    window.__liveDetached = false;
    window.__usageSummaryDone = false;
    const origFetch = window.fetch;
    let pending = 0, sawSummary = false;
    window.__restoreUsageFetch = () => { if (window.fetch !== origFetch) window.fetch = origFetch; };
    window.fetch = function(input) {
      const url = String(input);
      const track = url.includes('/api/usage/summary') || url.includes('/api/usage/upstream');
      if (url.includes('/api/usage/summary')) sawSummary = true;
      const p = origFetch.apply(this, arguments);
      if (!track) return p;
      pending++;
      const finish = () => {
        pending--;
        if (sawSummary && pending === 0) {
          window.__restoreUsageFetch();
          setTimeout(() => { window.__usageSummaryDone = true; }, 50);
        }
      };
      return p.then((res) => { res.clone().text().finally(finish); return res; }, (err) => { finish(); throw err; });
    };
    window.__usageObserver = new MutationObserver((records) => {
      if (records.some((r) => [...r.removedNodes].some((n) => n === window.__usageChart || n.contains?.(window.__usageChart)))) window.__liveDetached = true;
    });
    window.__usageObserver.observe(document.querySelector('.usage-body'), { childList: true, subtree: true });
    const plot = window.__usageChart.querySelector('.chart-plot'), r = plot.getBoundingClientRect();
    plot.dispatchEvent(new PointerEvent('pointermove', { clientX: r.left + r.width - 2, clientY: r.top + r.height / 2, bubbles: true }));
    document.querySelector('.usage-head .btn').click();
  })()`);
  await wait(() => ev(`window.__usageSummaryDone`), '刷新统计详情');
  assert.equal(await ev(`window.__usageFold.isConnected === true && window.__usageFold === document.querySelector('[data-key="usage-totals"]')`), true, '刷新原位保留统计详情节点');
  assert.equal(await ev(`document.querySelector('[data-key="usage-totals"]').open`), true, '刷新保留展开状态');
  assert.equal(await ev(`document.activeElement === document.querySelector('[data-key="usage-totals"] > summary')`), true, '刷新保留详情键盘焦点');
  assert.equal(await ev(`window.__usageChart === document.querySelector('.us-live-primary .chart') && !window.__liveDetached && !window.__usageChart.querySelector('.chart-tip').hidden`), true, '刷新不移除实时图或丢悬停读数');
  await ev(`window.__restoreUsageFetch?.(); window.__usageObserver.disconnect(); delete window.__restoreUsageFetch; delete window.__usageSummaryDone; delete window.__usageObserver; delete window.__usageChart; delete window.__usageFold; delete window.__liveDetached;`);
  await revealUsageDetails();
  const panelText = await ev(`document.querySelector('.usage-panel').textContent`);
  for (const text of ['用量统计', '今日 Token（不含缓存读）', '5300', '近 7 天', '排行', '按 CLI', '按模型', '按工作区', 'Claude 系（未区分）', 'gpt-5-codex', '按 Agent', '外部', '$0.022', '上游健康', 'no eligible upstream account', '按 CLI（错误率）', 'vendor/model-a']) {
    assert.ok(panelText.includes(text), `面板缺少：${text}`);
  }
  assert.equal(await ev(`document.querySelectorAll('.us-day').length`), 7);
  const metrics = await ev(`[...document.querySelectorAll('.us-metric')].map((e) => e.textContent)`);
  assert.deepEqual(metrics, ['未缓存输入2500', '输出800', '缓存读3500', '缓存写2000', '命中率44%', '请求2']);
  const rankNames = await ev(`[...document.querySelectorAll('.us-rank-row .us-rank-name')].map((e) => e.textContent)`);
  assert.ok(rankNames.includes('Claude 系（未区分）') && rankNames.includes('Codex') && rankNames.includes('项目 A'));

  await ev(`document.documentElement.setAttribute('data-theme', 'dark')`);
  await capture('usage-stats-dark.png');
  await ev(`document.documentElement.setAttribute('data-theme', 'light')`);
  await capture('usage-stats-light.png');
  await ev(`document.documentElement.setAttribute('data-theme', 'dark')`);
  await capture('usage-stats-1280.png');

  // 「含缓存读」 switches the big figure and the rankings to the four-counter
  // total, survives a reopen, and leaves the status bar on its own figure.
  const big = () => ev(`document.querySelector('.us-big')?.textContent`);
  const toggle = `document.querySelector('.us-toggle input')`;
  assert.equal(await ev(`${toggle}.checked`), false);
  await ev(`${toggle}.click()`);
  await wait(async () => (await big()) === '8800', '含缓存读大数字');
  assert.ok((await ev(`document.querySelector('.us-cap').textContent`)).includes('含缓存读'));
  assert.equal(await ev(`document.activeElement === ${toggle}`), true, '切换后焦点留在开关上');
  await capture('usage-stats-with-cache-1280.png');
  await ev(`document.querySelector('.usage-head .icon-btn').click()`);
  await ev(`document.querySelector('.sb-item.usage').click()`);
  await wait(async () => (await big()) === '8800', '重开后仍含缓存读');
  assert.equal(await ev(`document.querySelectorAll('.us-details[open]').length`), 0, '新面板重新默认收起详情');
  await revealUsageDetails();
  assert.match(await ev(`document.querySelector('.sb-item.usage').textContent.trim()`), /^今日 8800 · 缓存 44%/);
  assert.equal(await statusText(), idleText);
  await ev(`${toggle}.click()`);
  await wait(async () => (await big()) === '5300', '切回不含缓存读');

  // 未区分行的一键认领：Top 模型带桶内占比。先让另一个 wrapper 在私有
  // config.json 里认领同名模型，页面保存必须显示 409；解除后再保存成功。
  const claimedModel = 'claude-sonnet-4-5-20250929';
  await ev(`document.querySelector('.us-claim-open').click()`);
  await wait(() => ev(`document.querySelector('.us-claim-cli') && [...document.querySelector('.us-claim-cli').options].some((o) => o.value === 'sharedcc')`), '认领面板读取 wrapper');
  assert.equal(await ev(`[...document.querySelector('.us-claim-cli').options].some((o) => o.value === 'homecc')`), false, '自带 home 的 wrapper 不在候选里');
  const ownHomeReply = await fetch(`${base}/api/agents/profiles`, { method: 'POST', headers, body: JSON.stringify({ action: 'models', command: 'homecc', models: [claimedModel] }) });
  const ownHomeError = await ownHomeReply.text();
  assert.equal(ownHomeReply.status, 400, ownHomeError);
  assert.ok(ownHomeError.includes('自己的目录'));
  assert.equal(JSON.parse(fs.readFileSync(`${configDir}/config.json`, 'utf8')).profiles.find((p) => p.command === 'homecc').models, undefined);
  assert.equal(await ev(`document.querySelector('.us-claim-model-name').textContent`), claimedModel);
  assert.equal(await ev(`document.querySelector('.us-claim-share').textContent`), '100%');
  await ev(`(() => { const s = document.querySelector('.us-claim-cli'); s.value = 'sharedcc'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await api('POST', '/api/agents/profiles', { action: 'models', command: 'fake-cc', models: ['vendor/*', claimedModel] });
  await ev(`document.querySelector('.us-claim-save').click()`);
  await wait(() => ev(`document.querySelector('.us-claim-error')?.textContent.includes('模型归属冲突')`), '行内显示模型归属冲突').catch(async (e) => {
    const debug = await ev(`({ panel: document.querySelector('.usage-panel')?.textContent, save: document.querySelector('.us-claim-save')?.outerHTML })`);
    throw new Error(`${e.message}：${JSON.stringify({ debug, profiles: await api('GET', '/api/agents/profiles') })}`);
  });
  const conflictText = await ev(`document.querySelector('.us-claim-error').textContent`);
  assert.ok(conflictText.includes(claimedModel) && conflictText.includes('fake-cc'), conflictText);
  await capture('usage-stats-claim-conflict-1280.png');
  await api('POST', '/api/agents/profiles', { action: 'models', command: 'fake-cc', models: ['vendor/*'] });
  await ev(`document.querySelector('.us-claim-save').click()`);
  await wait(async () => {
    const s = await api('GET', '/api/usage/summary?days=7');
    return s.byCli.some((r) => r.name === 'sharedcc' && r.total === 6650 && r.declared) && !s.byCli.some((r) => r.name === 'Claude 系（未区分）');
  }, '认领后按 sharedcc 归属');
  await wait(() => ev(`[...document.querySelectorAll('.us-rank-row')].some((row) => row.textContent.includes('sharedcc') && row.textContent.includes('按模型声明'))`), 'CLI 排行直接出现 sharedcc').catch(async (e) => {
    const panel = await ev(`document.querySelector('.usage-panel')?.textContent`);
    const current = await api('GET', '/api/usage/summary?days=7');
    throw new Error(`${e.message}：${JSON.stringify({ panel, byCli: current.byCli, errors })}`);
  });
  const claimedConfig = JSON.parse(fs.readFileSync(`${configDir}/config.json`, 'utf8'));
  assert.deepEqual(claimedConfig.profiles.find((p) => p.command === 'sharedcc')?.models, [claimedModel]);
  assert.deepEqual(claimedConfig.profiles.find((p) => p.command === 'fake-cc')?.models, ['vendor/*']);
  await ev(`[...document.querySelectorAll('.us-rank-row')].find((row) => row.querySelector('.us-rank-name')?.textContent === 'sharedcc').querySelector('.us-claim-remove').click()`);
  await wait(async () => {
    const s = await api('GET', '/api/usage/summary?days=7');
    return s.byCli.some((r) => r.name === 'Claude 系（未区分）' && r.total === 6650) && !s.byCli.some((r) => r.name === 'sharedcc' && r.declared);
  }, '移除归属后恢复未区分');
  assert.equal(JSON.parse(fs.readFileSync(`${configDir}/config.json`, 'utf8')).profiles.find((p) => p.command === 'sharedcc').models, undefined);

  // US-10: 30 天 shows the older calls; US-04/US-11: fake-cc by its declared
  // models, alt-codex from its own home; UD-10: 「其他」 opens per top-level
  // directory and a directory below HOME becomes a Project in one click.
  const month = await api('GET', '/api/usage/summary?days=30');
  const cli30 = Object.fromEntries(month.byCli.map((r) => [r.name, r]));
  assert.equal(cli30['fake-cc']?.input, 400);
  assert.equal(cli30['fake-cc']?.declared, true);
  assert.equal(cli30['Alt Codex']?.input, 300);
  assert.ok(month.coverage.sources.some((src) => src.label === 'Alt Codex' && src.home.endsWith('/.alt-codex')), JSON.stringify(month.coverage.sources));
  const other = month.byOther.find((r) => r.name === '~/style_demand');
  assert.ok(other?.addable && other.input === 400, JSON.stringify(month.byOther));
  // feat/usage-by-repo: the main checkout and its linked worktree merge into
  // one repository row named after repos/<name>/main's parent.
  const repoRow = month.byOther.find((r) => r.repo);
  assert.ok(repoRow, `byOther 缺少仓库行：${JSON.stringify(month.byOther)}`);
  assert.equal(repoRow.name, 'loom');
  assert.equal(repoRow.path, repoMain);
  assert.equal(repoRow.input, 1000);
  // P2-2: expansion keeps one row per actual cwd (the two worktree cwds stay
  // separate); the repository parent still totals every checkout at 1000.
  const repoChildren = Object.fromEntries((repoRow.children || []).map((c) => [c.path, c]));
  assert.equal(repoRow.children.length, 3, JSON.stringify(repoRow.children));
  assert.equal(repoChildren[`${repoMain}/src`]?.input, 600, JSON.stringify(repoRow.children));
  assert.equal(repoChildren[`${repoWorktree}/web`]?.input, 300, JSON.stringify(repoRow.children));
  assert.equal(repoChildren[repoWorktree]?.input, 100, JSON.stringify(repoRow.children));
  assert.equal(repoChildren[repoWorktree]?.lastDay, old);
  assert.ok(month.pricing.unpricedModels.includes('vendor/claude-opus-5-5'), JSON.stringify(month.pricing));
  await ev(`[...document.querySelectorAll('.us-range-btn')].find((b) => b.textContent === '30 天').click()`);
  await wait(() => ev(`document.querySelectorAll('.us-day').length === 30 && [...document.querySelectorAll('.us-rank-name')].some((e) => e.textContent === 'fake-cc')`), '30 天范围');
  assert.ok(await ev(`[...document.querySelectorAll('.us-rank-row')].some((row) => row.textContent.includes('fake-cc') && row.textContent.includes('按模型声明'))`), 'fake-cc 行标「按模型声明」');
  await ev(`[...document.querySelectorAll('.us-rank-open')].find((b) => b.querySelector('.us-rank-name')?.textContent === '其他').click()`);
  await wait(() => ev(`[...document.querySelectorAll('.us-other-row')].some((row) => row.textContent.includes('~/style_demand'))`), '展开「其他」');
  await wait(() => ev(`document.querySelector('.us-other-title')?.textContent === '按仓库'`), '「其他」按仓库列出');
  assert.ok(await ev(`[...document.querySelectorAll('.us-other-row')].some((row) => row.textContent.includes('loom'))`), '仓库行出现');
  await ev(`[...document.querySelectorAll('.us-other-open')].find((b) => b.dataset.path === ${JSON.stringify(repoMain)}).click()`);
  await wait(() => ev(`[...document.querySelectorAll('.us-other-child')].some((row) => row.textContent.includes('worktrees/feat-x') && row.textContent.includes('最后活动'))`), '展开仓库的工作树');
  assert.ok(await ev(`[...document.querySelectorAll('.us-other-child .us-rank-name')].every((name) => name.scrollWidth <= name.clientWidth + 1)`), '工作树名称完整换行显示');
  await ev(`document.querySelector('.us-other').scrollIntoView({ block: 'center' })`);
  await themeShots('usage-repository');
  await capture('usage-stats-30d-other-1280.png');
  await ev(`[...document.querySelectorAll('.us-other-row')].find((row) => row.textContent.includes('~/style_demand')).querySelector('.us-add').click()`);
  await wait(async () => (await api('GET', '/api/projects')).some((p) => p.name === 'style_demand'), '添加为项目');
  await wait(async () => (await api('GET', '/api/usage/summary?days=30')).byWorkspace.some((r) => r.name === 'style_demand' && r.input === 400), '新项目单独成行');
  // The repository row adds the repository itself, under its displayed name.
  await ev(`[...document.querySelectorAll('.us-other-row')].find((row) => row.textContent.includes('loom')).querySelector('.us-add').click()`);
  await wait(async () => (await api('GET', '/api/projects')).some((p) => p.name === 'loom' && p.path === repoMain), '仓库添加为项目');
  await wait(async () => (await api('GET', '/api/usage/summary?days=30')).byWorkspace.some((r) => r.name === 'loom' && r.input === 1000), '仓库及工作树完整归入项目');
  assert.equal((await api('GET', '/api/usage/summary?days=30')).byOther.some((r) => r.path === repoMain), false, '添加仓库后工作树不留在其他');

  // feat/usage-by-repo #5: 未定价模型 → 列表 → 复制行 → 填单价 → 保存后金额出现。
  await ev(`document.querySelector('.usage-body').scrollTop = 1e9`);
  await wait(() => ev(`[...document.querySelectorAll('.us-pricing-open')].some((b) => b.textContent.includes('未定价模型 1 个'))`), '未定价模型入口');
  // A failed read must offer retry without exposing an empty-table save.
  const pricingBeforeError = fs.readFileSync(`${configDir}/config.json`, 'utf8');
  await ev(`(() => {
    const original = window.fetch;
    let fail = true;
    window.fetch = function(input, init) {
      if (String(input).includes('/api/usage/pricing') && (!init?.method || init.method === 'GET') && fail) {
        fail = false;
        return Promise.reject(new Error('测试：价格表读取失败'));
      }
      return original.apply(this, arguments);
    };
  })()`);
  await ev(`document.querySelector('.us-pricing-open').click()`);
  await wait(() => ev(`!!document.querySelector('.us-pricing-retry')`), '读取失败可重试');
  assert.equal(await ev(`!!document.querySelector('.us-pricing-save')`), false, '读取失败没有保存按钮');
  assert.equal(fs.readFileSync(`${configDir}/config.json`, 'utf8'), pricingBeforeError, '读取失败不改已有配置');
  await ev(`document.querySelector('.us-pricing-retry').click()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length === 3`), '价格表列表');
  await ev(`(() => {
    const row = [...document.querySelectorAll('.us-pricing-row')].find((r) => r.querySelector('.us-pricing-model').value === 'claude-sonnet-4-5');
    row.querySelector('.us-pricing-copy').click();
  })()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length === 4`), '复制一行');
  const copied = await ev(`(() => {
    const rows = [...document.querySelectorAll('.us-pricing-row')];
    const last = rows[rows.length - 1];
    return { model: last.querySelector('.us-pricing-model').value, values: [...last.querySelectorAll('.us-pricing-input')].map((i) => i.value) };
  })()`);
  assert.equal(copied.model, '', '复制出的行模型名留空');
  assert.deepEqual(copied.values, ['3', '15', '0.3', '3.75'], '复制出的行带上原单价');
  await ev(`(() => { const rows = [...document.querySelectorAll('.us-pricing-row')]; rows[rows.length - 1].querySelector('.us-pricing-remove').click(); })()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length === 3`), '移除复制的行');
  await ev(`(() => {
    const row = [...document.querySelectorAll('.us-pricing-row')].find((r) => r.querySelector('.us-pricing-model').value === 'vendor/claude-opus-5-5');
    const set = (el, v) => { el.value = v; el.dispatchEvent(new Event('input', { bubbles: true })); };
    const inputs = row.querySelectorAll('.us-pricing-input');
    set(inputs[0], '-1'); set(inputs[1], '2'); set(inputs[2], '0.1'); set(inputs[3], '0.2');
  })()`);
  await ev(`document.querySelector('.us-pricing-save').click()`);
  await wait(() => ev(`document.querySelector('.us-pricing-error')?.textContent.includes('单价必须是 0 或正数')`), '负单价留在编辑器内提示');
  assert.equal(fs.readFileSync(`${configDir}/config.json`, 'utf8'), pricingBeforeError, '校验失败不改价格表');
  await ev(`(() => {
    const row = [...document.querySelectorAll('.us-pricing-row')].find((r) => r.querySelector('.us-pricing-model').value === 'vendor/claude-opus-5-5');
    const input = row.querySelector('.us-pricing-input');
    input.value = '1'; input.dispatchEvent(new Event('input', { bubbles: true }));
    const currency = document.querySelector('.us-pricing-currency');
    currency.value = 'CNY'; currency.dispatchEvent(new Event('input', { bubbles: true }));
    input.focus(); window.__pricingInput = input;
    window.__pricingSummaryDone = false;
    const origFetch = window.fetch;
    let pending = 0, sawSummary = false;
    window.__restorePricingFetch = () => { if (window.fetch !== origFetch) window.fetch = origFetch; };
    window.fetch = function(url) {
      const s = String(url);
      const track = s.includes('/api/usage/summary') || s.includes('/api/usage/upstream');
      if (s.includes('/api/usage/summary')) sawSummary = true;
      const p = origFetch.apply(this, arguments);
      if (!track) return p;
      pending++;
      const finish = () => {
        pending--;
        if (sawSummary && pending === 0) {
          window.__restorePricingFetch();
          setTimeout(() => { window.__pricingSummaryDone = true; }, 50);
        }
      };
      return p.then((res) => { res.clone().text().finally(finish); return res; }, (err) => { finish(); throw err; });
    };
    document.querySelector('.usage-head .btn').click();
  })()`);
  await wait(() => ev(`window.__pricingSummaryDone`), '价格编辑期间刷新用量');
  assert.equal(await ev(`window.__pricingInput.isConnected === true && document.activeElement === window.__pricingInput`), true, '价格编辑期间刷新原位保留输入节点');
  assert.equal(await ev(`document.activeElement.matches('.us-pricing-input') && document.activeElement.value === '1'`), true, '刷新后保留输入值和焦点');
  await ev(`window.__restorePricingFetch?.(); delete window.__restorePricingFetch; delete window.__pricingSummaryDone; delete window.__pricingInput;`);
  await themeShots('usage-pricing');
  await capture('usage-stats-pricing-1280.png');
  await ev(`document.querySelector('.us-pricing-save').click()`);
  await wait(() => ev(`!document.querySelector('.us-pricing')`), '保存后关闭价格表');
  await wait(async () => {
    const s = await api('GET', '/api/usage/summary?days=30');
    return !(s.pricing.unpricedModels || []).length && s.byModel.some((r) => r.name === 'vendor/claude-opus-5-5' && r.cost != null);
  }, '保存后金额出现');
  const pricedConfig = JSON.parse(fs.readFileSync(`${configDir}/config.json`, 'utf8'));
  assert.equal(pricedConfig.usage.pricing['vendor/claude-opus-5-5'].input, 1);
  assert.equal(pricedConfig.usage.pricing['vendor/claude-opus-5-5'].cache_read, 0.1);
  assert.equal(pricedConfig.usage.currency, 'CNY');
  assert.ok(pricedConfig.gateway && pricedConfig.profiles?.length === 4, 'config.json 的其它键必须保留');
  await wait(() => ev(`[...document.querySelectorAll('.us-pricing-open')].some((b) => b.textContent.includes('编辑价格表'))`), '保存后入口变为编辑价格表');
  await wait(() => ev(`document.querySelector('.us-cost-note')?.textContent.includes('按你填的单价估算')`), '金额旁标注估算口径');
  assert.ok(await ev(`document.querySelector('.us-cost').textContent.includes('CNY')`), '保存后页面立即使用填写的币种');

  // Starting without any prices still lists the models that need pricing.
  await api('PUT', '/api/usage/pricing', { currency: 'CNY', pricing: {} });
  await ev(`document.querySelector('.usage-head .btn').click()`);
  await wait(() => ev(`document.querySelector('.us-pricing-open')?.textContent === '未定价模型 3 个' && !document.querySelector('.us-cost')`), '空价格表列出全部未定价模型');
  await ev(`document.querySelector('.us-pricing-open').click()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length === 3`), '空价格表列出模型输入行');
  assert.ok(await ev(`[...document.querySelectorAll('.us-pricing-input')].every((el) => el.value === '')`), '空价格表没有内置单价');
  await ev(`document.querySelector('.us-pricing-open').click()`);
  await api('PUT', '/api/usage/pricing', { currency: pricedConfig.usage.currency, pricing: pricedConfig.usage.pricing });
  await ev(`document.querySelector('.usage-head .btn').click()`);
  await wait(() => ev(`!!document.querySelector('.us-cost-note')`), '恢复测试中填写的单价');

  // P2-5: deleting rows and a failed PUT must keep keyboard focus inside the
  // pricing editor instead of jumping to the time range. Self-contained: it
  // cancels without saving and restores window.fetch, so later checks are intact.
  await ev(`document.querySelector('.us-pricing-open').click()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length > 0`), '焦点测试打开价格表');
  // Removing the last row focuses the remove button of the row that replaced it.
  await ev(`(() => {
    const rows = [...document.querySelectorAll('.us-pricing-row')];
    rows[rows.length - 1].querySelector('.us-pricing-remove').focus();
    rows[rows.length - 1].querySelector('.us-pricing-remove').click();
  })()`);
  await wait(() => ev(`document.activeElement.matches('.us-pricing-remove')`), '删除末行后焦点留在相邻价格行');
  // Removing every remaining row lands on the add-model button, not the range.
  await ev(`(() => {
    let guard = 0;
    const tick = () => {
      const rows = [...document.querySelectorAll('.us-pricing-row')];
      if (!rows.length || guard++ > 20) return;
      rows[rows.length - 1].querySelector('.us-pricing-remove').click();
      setTimeout(tick, 0);
    };
    tick();
  })()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length === 0 && document.activeElement.matches('.us-pricing-add')`), '删除唯一行后焦点落到添加模型');
  await ev(`[...document.querySelectorAll('.us-pricing-actions button')].find((b) => b.textContent.includes('取消')).click()`);
  await wait(() => ev(`!document.querySelector('.us-pricing')`), '取消且不保存焦点测试的删除');
  // A failed PUT re-enables the editor and hands focus back to Save, keeping
  // the draft rows and the error; the time range must not take focus.
  await ev(`document.querySelector('.us-pricing-open').click()`);
  await wait(() => ev(`document.querySelectorAll('.us-pricing-row').length > 0`), '失败测试重新打开价格表');
  await ev(`(() => {
    const original = window.fetch;
    window.__restoreFetch = original;
    window.fetch = function(input, init) {
      if (String(input).includes('/api/usage/pricing') && init?.method === 'PUT') {
        return Promise.reject(new Error('测试：价格表保存失败'));
      }
      return original.apply(this, arguments);
    };
  })()`);
  await ev(`document.querySelector('.us-pricing-save').click()`);
  await wait(() => ev(`!!document.querySelector('.us-pricing-error')?.textContent`), 'PUT 500 后显示错误并保留草稿');
  assert.equal(await ev(`document.activeElement.matches('.us-pricing-save')`), true, 'PUT 失败后焦点回到保存按钮');
  assert.ok(await ev(`document.querySelectorAll('.us-pricing-row').length > 0`), 'PUT 失败后草稿行仍在');
  await ev(`window.fetch = window.__restoreFetch; delete window.__restoreFetch;`);
  await ev(`[...document.querySelectorAll('.us-pricing-actions button')].find((b) => b.textContent.includes('取消')).click()`);
  await wait(() => ev(`!document.querySelector('.us-pricing')`), '关闭焦点测试价格表');

  // The same panel in the light and dark looks (screenshots for review).
  const originalTheme = await ev(`document.documentElement.getAttribute('data-theme')`);
  await ev(`document.querySelector('.usage-body').scrollTop = 0`);
  await ev(`document.documentElement.setAttribute('data-theme','light')`);
  await sleep(150);
  await capture('usage-stats-light-1280.png');
  await ev(`document.documentElement.setAttribute('data-theme','dark')`);
  await sleep(150);
  await capture('usage-stats-dark-1280.png');
  await ev(originalTheme ? `document.documentElement.setAttribute('data-theme', ${JSON.stringify(originalTheme)})` : `document.documentElement.removeAttribute('data-theme')`);

  await ev(`[...document.querySelectorAll('.us-range-btn')].find((b) => b.textContent === '7 天').click()`);
  await wait(() => ev(`document.querySelectorAll('.us-day').length === 7`), '回到 7 天');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 800, deviceScaleFactor: 1, mobile: false });
  await sleep(400);
  await capture('usage-stats-900.png');
  assert.ok(await ev(`document.querySelector('.usage-panel').getBoundingClientRect().width <= window.innerWidth`), '窄屏面板不溢出');
  await ev(`[...document.querySelectorAll('.usage-panel .us-details[open]')].forEach((d) => d.querySelector('summary').click())`);
  await page.send('Emulation.setDeviceMetricsOverride', { width: 390, height: 800, deviceScaleFactor: 1, mobile: false });
  await themeShots('usage-focus-narrow');
  assert.equal(await ev(`document.querySelector('.usage-panel').scrollWidth <= document.querySelector('.usage-panel').clientWidth`), true, '窄屏默认内容无横向溢出');
  assert.equal(await ev(`[...document.querySelectorAll('.usage-panel .chart')].filter((e) => !e.closest('details:not([open]), [hidden]') && e.getClientRects().length).length`), 1, '窄屏默认仍是一张图');
  await ev(`document.querySelector('.us-live-details > summary').focus()`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Tab', code: 'Tab', windowsVirtualKeyCode: 9 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Tab', code: 'Tab', windowsVirtualKeyCode: 9 });
  assert.equal(await ev(`document.activeElement === document.querySelector('[data-key="usage-totals"] > summary')`), true, '窄屏 Tab 跳过收起详情里的图表和控件');

  // Settings switch: hide the status-bar indicator, then restore it.
  await ev(`document.querySelector('.usage-head .icon-btn').click()`);
  await ev(`window.loom.command('settingsPanel')`);
  await wait(() => ev(`!!document.querySelector('.settings-page')`), '设置页');
  await ev(`[...document.querySelectorAll('.settings-tab')].find((e) => e.textContent.includes('终端与显示')).click()`);
  await wait(() => ev(`!!document.querySelector('[data-key="usageIndicator"]')`), '用量开关');
  await ev(`document.querySelector('[data-key="usageIndicator"]').click()`);
  await wait(() => ev(`!document.querySelector('.sb-item.usage')`), '开关关闭状态栏');
  await ev(`document.querySelector('[data-key="usageIndicator"]').click()`);
  await wait(() => ev(`!!document.querySelector('.sb-item.usage')`), '开关恢复状态栏');
  await ev(`document.querySelector('.settings-back').click()`);

  const expectedConflict = 'log: Failed to load resource: the server responded with a status of 409 (Conflict)';
  const conflictIndex = errors.indexOf(expectedConflict);
  assert.ok(conflictIndex >= 0, '冲突测试应产生一次预期 409');
  errors.splice(conflictIndex, 1);
  if (errors.length) throw new Error('页面错误：' + errors.join(' | '));
  console.log('✓ 用量统计 e2e 通过');
  console.log('  API:', `${out}/usage-stats-api.json`);
  console.log('  截图:', `${out}/usage-stats-1280.png`, `${out}/usage-stats-900.png`);
} catch (e) {
  failed = e;
  console.error(e.stack || e.message);
} finally {
  try { await disposeAll([closePage, closeBrowser, closeChildren]); } catch (e) { failed ||= e; console.error(e.stack || e); }
  try { await finishResources(); } catch (e) { failed ||= e; console.error(e.stack || e); }
  fs.writeFileSync(`${out}/result.json`, JSON.stringify({ pass: !failed, error: failed?.message }, null, 2));
}
if (failed) process.exitCode = 1;
