#!/usr/bin/env node
// v1.33 LD orchestration UI acceptance against a real loomd + real Chromium:
// the team card's 待办 pill and compact ledger popup, and the member card's
// 查看改动 entry (the existing review bridge is not itself re-rendered here).
// Private HOME, random ports, no real model: a fake Claude becomes the team
// leader, and a real `loomd task start --worktree` becomes its member.
//
//   node web/dev/e2e-ld-orchestration.mjs [--engine chromium|webkit] [--shots DIR] [--loomd PATH] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { ownedTempDir, registerProcess, registerDisposer, disposeAll } from './test-resources.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/ld_orchestration-evidence');
const KEEP = argv.includes('--keep');
const ENGINE = opt('--engine', 'chromium');
fs.mkdirSync(SHOTS, { recursive: true });

const base = ownedTempDir('loom-ld-orch-');
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of ['home', 'bin', 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.join(base, d), { recursive: true, mode: 0o700 });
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
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env, { root: base });
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });
const runIn = (extra, ...args) => spawnSync(loomd, args, { env: { ...env, ...extra }, encoding: 'utf8', timeout: 60000 });

// Headless tasks emit one valid reported_done frame; the interactive leader
// stays alive without reading a native transcript (the test writes it).
const report = { status: 'done', summary: '已实现导出', changed: ['export.go'], commits: [], verified: [{ cmd: 'go test ./...', ok: true }], assumptions: [], blockers: [] };
const frame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';
const events = [
  { type: 'assistant', message: { content: [{ type: 'text', text: frame }] } },
  { type: 'result', is_error: false, result: frame },
].map((x) => JSON.stringify(x)).join('\n') + '\n';
const eventsPath = path.join(base, 'task-events.jsonl');
fs.writeFileSync(eventsPath, events);
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
case " $* " in
  *" --print "*) cat ${JSON.stringify(eventsPath)}; exit 0;;
esac
exec cat >/dev/null
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
})), { mode: 0o600 });

const repo = path.join(HOME, 'repo');
fs.mkdirSync(repo, { recursive: true });
const git = (...args) => {
  const r = spawnSync('git', ['-C', repo, ...args], { env: { ...env, GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid' }, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};
git('init', '-q', '-b', 'main');
git('commit', '--allow-empty', '-qm', 'base');

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null, page, daemonClosed, daemonIdentity, residual = null;
const cleanup = registerDisposer(() => disposeAll([
  () => page?.close(),
  () => chrome?.close(),
  async () => {
    const owned = new Map([...recordOwned(env), ...(daemonIdentity ? [[daemonIdentity.pid, daemonIdentity]] : [])]);
    try { run('stop'); } catch { /* exact private owner cleanup follows */ }
    await disposeAll([
      async () => { residual = await stopOwned(owned, env); },
      async () => { await daemonClosed; },
    ]);
  },
]));
let failed = null;
const checks = [], errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); };
let step = 0;
async function shot(page, name) {
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  return file;
}
try {
  const log = fs.openSync(path.join(base, 'daemon.log'), 'a');
  const daemon = spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  daemonClosed = new Promise((resolve, reject) => { daemon.once('close', resolve); daemon.once('error', reject); });
  daemonIdentity = registerProcess(daemon, env);
  fs.closeSync(log);
  if (await daemonClosed !== 0) throw new Error('private daemon launcher failed');
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };

  const ws = await createProjectFixture((p, b, m = 'GET') => api(m, p, b), 'ld', [repo]);
  const lead = await api('POST', '/api/agents', { ws: ws.id, cwd: repo, profile: 'FakeClaude', leader: true });
  const runID = lead?.agent?.run;
  if (!runID) throw new Error('leader run 缺失：' + JSON.stringify(lead));

  // Real task start --worktree, so the member card has a worktree base/branch.
  const started = runIn({ LOOM_RUN_ID: runID }, 'task', 'start', '--cli', 'FakeClaude', '--model', 'claude-sonnet-5-5', '--autonomy', 'full', '-w', repo, '--worktree', 'feat/ld', '--base', 'main', '实现导出');
  if (started.status !== 0) throw new Error('task start: ' + started.stdout + started.stderr);
  const taskID = started.stdout.trim().split('\n')[0].trim();
  const waited = run('task', 'wait', taskID, '--timeout', '30');
  if (waited.status !== 0) throw new Error('task wait: ' + waited.stdout + waited.stderr);

  // Two real user turns in the leader's native transcript. The ledger reuses
  // the provider parser, so no second transcript format is introduced.
  const manifest = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', runID, 'manifest.json'), 'utf8'));
  const nativeHome = manifest.native_home || path.join(HOME, '.claude');
  const projectDir = path.join(nativeHome, 'projects', manifest.cwd.replace(/[^\p{L}\p{N}]/gu, '-'));
  fs.mkdirSync(projectDir, { recursive: true, mode: 0o700 });
  const at = new Date().toISOString();
  const turns = [
    { type: 'user', uuid: 'u1', timestamp: at, cwd: repo, sessionId: manifest.root_session_id, message: { role: 'user', content: '先实现订单导出，再补测试' } },
    { type: 'assistant', uuid: 'a1', timestamp: at, cwd: repo, sessionId: manifest.root_session_id, message: { role: 'assistant', content: [{ type: 'text', text: '好' }] } },
    { type: 'user', uuid: 'u2', timestamp: at, cwd: repo, sessionId: manifest.root_session_id, message: { role: 'user', content: '把帮助文档也更新一下' } },
  ];
  fs.writeFileSync(path.join(projectDir, manifest.root_session_id + '.jsonl'), turns.map((x) => JSON.stringify(x)).join('\n') + '\n');

  let team = null;
  for (let i = 0; i < 100; i++) {
    await sleep(150);
    team = await api('GET', `/api/agents/${runID}`);
    const member = (team.members || []).find((m) => m.task?.id === taskID);
    if (team.ledger?.open === 2 && member?.task?.worktree) break;
  }
  ok(team.ledger?.open === 2, '团队视图自动同步了两条用户要求（待办 2）');
  const member = (team.members || []).find((m) => m.task?.id === taskID);
  ok(!!member?.task?.worktree, '真实工作树任务出现在团队成员卡片里');

  chrome = await launchEngine(ENGINE, [], env);
  page = await chrome.connect();
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  if (ENGINE === 'chromium') {
    page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
    page.on('Log.entryAdded', (p) => {
    // The optional embedded VS Code server is not part of this feature; its
    // 503 is an environment fact, reported by the run but not a UI failure.
    if (p.entry.level === 'error' && !(p.entry.url || '').includes('/vscode/')) errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
    });
    await page.send('Log.enable');
  }
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  async function until(js, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const setWidth = async (w, h) => {
    await page.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
    await sleep(450);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
  await sleep(600);
  await ev(`__loom.agents.refreshWs(${JSON.stringify(ws.id)})`);
  await sleep(300);
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runID)})`);
  await until(`document.querySelector('.ledger-pill')?.textContent.includes('待办 2')`, '团队卡片显示待办 2');

  for (const width of [1280, 900]) {
    await setWidth(width, width === 900 ? 820 : 900);
    await until(`document.querySelector('.ledger-pill')`, '团队卡片待办指示');
    await shot(page, `${width}-team-pill`);
    await ev('document.querySelector(".ledger-pill").click()');
    await until('document.querySelector(".dialog .ledger-list")?.children.length === 2', '台账弹层两条');
    const dialogText = await ev('document.querySelector(".dialog:has(.ledger-list)").textContent');
    ok(dialogText.includes('先实现订单导出，再补测试') && dialogText.includes('待办 2'), `${width}px 台账弹层显示原话摘要与待办数`);
    const compact = await ev(`(() => {
      const rows = [...document.querySelectorAll('.dialog .ledger-row')];
      const sums = rows.map((r) => r.querySelector('.ledger-sum'));
      return {
        lines: rows.filter((r) => r.querySelector('.ledger-line') && r.querySelector('select.ledger-status')).length,
        noCurrent: rows.every((r) => !r.textContent.includes('当前：')),
        noSave: rows.every((r) => ![...r.querySelectorAll('button')].some((b) => b.textContent.includes('保存'))),
        titled: sums.every((s) => (s.getAttribute('title') || '').length > 0),
        ellipsis: sums.every((s) => getComputedStyle(s).textOverflow === 'ellipsis' && getComputedStyle(s).whiteSpace === 'nowrap'),
      };
    })()`);
    ok(compact.lines === 2 && compact.noCurrent && compact.noSave && compact.titled && compact.ellipsis, `${width}px 台账每项单行：序号/摘要省略/状态下拉，无保存按钮与重复状态`);
    await shot(page, `${width}-ledger-popup`);
    await ev('document.querySelector(".dialog:has(.ledger-list) .dlg-close").click()');
    await sleep(250);

    await ev(`__loom.agents.openDrawer(${JSON.stringify(runID)}, { member: ${JSON.stringify('task:' + taskID)} })`);
    await until(`[...document.querySelectorAll('.agent-session-body button')].some((b) => b.textContent.includes('查看登记工作树改动'))`, '成员卡片查看改动入口');
    ok(true, `${width}px 成员卡片可查看登记工作树改动`);
    ok(await ev(`[...document.querySelectorAll('.tc-badge')].some((b) => b.title === '任务选择的模型' && b.textContent === 'claude-sonnet-5-5')`), `${width}px 团队详情显示任务选择的模型`);
    await shot(page, `${width}-member-diff`);
    await ev(`document.querySelector('.session-info [data-key="member-back"]').click()`);
    await sleep(250);
  }
  // Compact editing contract: done needs evidence; empty blur shows an inline
  // hint without saving, Enter saves, and a field-free status change saves at once.
  await ev('document.querySelector(".ledger-pill").click()');
  await until('document.querySelectorAll(".dialog .ledger-row").length === 2', '台账弹层重新打开');
  await ev(`(() => {
    const row = document.querySelector('.dialog .ledger-row');
    const sel = row.querySelector('select.ledger-status');
    sel.value = 'done';
    sel.dispatchEvent(new Event('change'));
  })()`);
  await until('document.querySelector(".dialog .ledger-row .ledger-fields input")', '完成状态出现证据输入');
  await ev(`(() => {
    const input = document.querySelector('.dialog .ledger-row .ledger-fields input');
    input.dispatchEvent(new Event('blur'));
  })()`);
  const emptyHint = await ev('document.querySelector(".dialog .ledger-row .ledger-hint")?.textContent || ""');
  ok(emptyHint.includes('证据'), '必填证据为空时显示行内提示');
  let ledgerNow = await api('GET', `/api/agents/${runID}/ledger`);
  ok(ledgerNow.items.find((x) => x.id === '1')?.status === 'open', '空证据不会保存状态');
  await ev(`(() => {
    const input = document.querySelector('.dialog .ledger-row .ledger-fields input');
    input.value = 'go test ./...';
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
  })()`);
  for (let i = 0; i < 60; i++) {
    await sleep(100);
    ledgerNow = await api('GET', `/api/agents/${runID}/ledger`);
    if (ledgerNow.items.find((x) => x.id === '1')?.status === 'done') break;
  }
  ok(ledgerNow.items.find((x) => x.id === '1')?.status === 'done' && ledgerNow.open === 1, '填写证据后按 Enter 自动保存');
  await ev(`(() => {
    const row = document.querySelector('.dialog .ledger-row');
    const sel = row.querySelector('select.ledger-status');
    sel.value = 'doing';
    sel.dispatchEvent(new Event('change'));
  })()`);
  for (let i = 0; i < 60; i++) {
    await sleep(100);
    ledgerNow = await api('GET', `/api/agents/${runID}/ledger`);
    if (ledgerNow.items.find((x) => x.id === '1')?.status === 'doing') break;
  }
  ok(ledgerNow.items.find((x) => x.id === '1')?.status === 'doing' && ledgerNow.open === 2, '无需附加字段的状态改动立即保存');
  // UD-12: 不是需求 is one choice in the row, saved at once, and leaves 待办.
  await ev(`(() => {
    const sel = document.querySelector('.dialog .ledger-row[data-item="2"] select.ledger-status');
    sel.value = 'dismissed';
    sel.dispatchEvent(new Event('change'));
  })()`);
  for (let i = 0; i < 60; i++) {
    await sleep(100);
    ledgerNow = await api('GET', `/api/agents/${runID}/ledger`);
    if (ledgerNow.items.find((x) => x.id === '2')?.status === 'dismissed') break;
  }
  const dismissed = ledgerNow.items.find((x) => x.id === '2');
  ok(dismissed?.status === 'dismissed' && dismissed.reason && ledgerNow.open === 1, '「不是需求」一步保存并带原因，待办减为 1');
  await until('document.querySelector(".dialog .team-msg")?.textContent.includes("待办 1 项")', '弹层计数更新为待办 1');
  await ev('document.querySelector(".dialog:has(.ledger-list) .dlg-close").click()');

  ok(errors.length === 0, '页面无异常/console error/log error' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  let cleaned = false;
  try { await cleanup(); cleaned = true; }
  finally {
    fs.writeFileSync(path.join(SHOTS, 'result.json'), JSON.stringify({ engine: ENGINE, checks, errors, failure: failed?.stack }, null, 2));
    fs.writeFileSync(path.join(SHOTS, 'cleanup.json'), JSON.stringify({ privateHome: env.HOME, residualPIDs: residual, cleaned }, null, 2));
    if (!cleaned || failed) fs.copyFileSync(path.join(base, 'daemon.log'), path.join(SHOTS, 'daemon-failure.log'));
    if (cleaned && !KEEP) fs.rmSync(base, { recursive: true, force: true });
  }
}
if (failed) process.exit(1);
console.log('LD orchestration UI acceptance passed');
