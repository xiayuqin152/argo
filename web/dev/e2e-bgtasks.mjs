#!/usr/bin/env node
// End-to-end check of UT-01 「后台任务」 against a real loomd and a fake Claude
// CLI (no real model): tasks started with `loomd task start` outside any
// leader run show in the current workspace's sidebar.
//   - GET /api/tasks?ws= lists the workspace's tasks with their --team and
//     leaves out a task whose directory is outside the workspace
//   - only actionable tasks stay in the sidebar, including after a reload
//   - the paged history can find groups, completed runs and worktree distance
//   - opening a task shows its read-only transcript without creating a terminal
// Screenshots at 1280 and 900 px width go to --shots.
//
//   node web/dev/e2e-bgtasks.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-bgtasks');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-bgtasks-'));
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
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/false',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// The fake Claude: a "慢" task waits for $HOME/release; every task ends with
// one argo-task result frame.
const report = { status: 'done', summary: 'fixture complete', changed: [], commits: [], verified: [{ cmd: 'fixture check', ok: true }], assumptions: [], blockers: [] };
const frame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';
const events = [
  { type: 'assistant', message: { content: [{ type: 'text', text: frame }] } },
  { type: 'result', is_error: false, result: frame },
].map((e) => JSON.stringify(e)).join('\n');
// A "问我" task ends its round with a blocking question (FT20-05).
const qframe = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'question', summary: '需要决定', question: { text: '要不要改公共接口？', blocking: true } }) + '\n```';
const qevents = [
  { type: 'assistant', message: { content: [{ type: 'text', text: qframe }] } },
  { type: 'result', is_error: false, result: qframe },
].map((e) => JSON.stringify(e)).join('\n');
fs.writeFileSync(path.join(BIN, 'fakecc'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
input=$(cat)
case "$input" in *慢*) while [ ! -f "$HOME/release" ]; do sleep 0.05; done;; esac
case "$input" in *问我*) cat <<'EOF'
${qevents}
EOF
exit 0;; esac
cat <<'EOF'
${events}
EOF
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake', engine: 'claude', command: 'fakecc' }] })), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
const outside = path.join(HOME, 'outside');
for (const dir of [proj, outside]) {
  fs.mkdirSync(dir, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: dir, env });
}

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const task = (...args) => {
  const r = run('task', 'start', '--cli', 'Fake', '--autonomy', 'readonly', ...args);
  if (r.status !== 0) throw new Error('task start: ' + r.stdout + r.stderr);
  return r.stdout.split('\n')[0].trim();
};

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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'bgtasks', [proj]);

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) { const e = p.exceptionDetails.exception?.description || p.exceptionDetails.text; errors.push(e); console.error('  ! 页面异常：' + e); } });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') { const e = 'console.error: ' + p.args.map((a) => a.value ?? a.description).join(' '); errors.push(e); console.error('  ! ' + e); } });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  const size = (w) => page.send('Emulation.setDeviceMetricsOverride', { width: w, height: 800, deviceScaleFactor: 1, mobile: false });
  await size(1280);
  async function until(js, msg, timeout = 20000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    const state = await ev(`JSON.stringify({ready: document.documentElement.dataset.ready, body: document.body?.innerText?.slice(0, 300)})`).catch((e) => e.message);
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}；页面：${state}；异常：${errors.join(' | ') || '无'}）`);
  }
  let step = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
  };
  const open = async () => {
    await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
    if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到测试工作区');
  };
  const taskRows = `[...document.querySelectorAll('.t-row.session-task:not(.task-more)')]`;
  const taskRow = id => `document.querySelector('.session-task[data-id="task:${id}"]')`;
  const historyEntry = id => `document.querySelector('.history-entry[data-execution="${id}"]')`;
  const openHistory = () => ev(`document.querySelector('.sb-nav-item[title="后台任务"]').click()`);
  await open();
  ok(await ev(`${taskRows}.length === 0`), '空工作区没有任务占位行');

  const slow = task('--team', 'nightly', '--name', '慢任务', '-w', proj, '慢任务');
  const fast = task('--name', '快任务', '-w', proj, '快任务');
  const far = task('--name', '目录外', '-w', outside, '目录外');
  ok(run('task', 'wait', fast, far, '--timeout', '20').status === 0, '快任务和目录外任务完成');

  const list = await api('GET', `/api/tasks?ws=${ws.id}`);
  const byId = Object.fromEntries(list.tasks.map((t) => [t.id, t]));
  ok(list.tasks.length === 2 && byId[slow]?.team === 'nightly' && byId[fast] && !byId[far], 'GET /api/tasks 只列工作区内的任务并带 team');
  ok(byId[slow].state === 'running' && byId[fast].outcome === 'reported_done', 'GET /api/tasks 带状态与 outcome');

  await until(`${taskRow(slow)}?.querySelector('.task-state')?.textContent === '运行中'`, '后台启动任务直接显示在侧栏', 25000);
  ok(await ev(`${taskRows}.length === 1 && ${taskRow(slow)}.title.includes('nightly')`), '运行中的任务标明分组，已完成和目录外任务不占侧栏');
  await shot('1280-live');
  await openHistory();
  await until(`!!${historyEntry(slow)} && !!${historyEntry(fast)}`, '历史包含正在执行和已完成的任务');
  ok(await ev(`document.querySelectorAll('.history-entry').length === 2 && ${historyEntry(slow)}.textContent.includes('nightly') && ${historyEntry(fast)}.textContent.includes('汇报完成')`), '历史区分分组和完成状态');
  await shot('1280-history');
  await size(900);
  await ev(`(() => { const s = document.querySelector('.history-search input'); s.value = 'nightly'; s.dispatchEvent(new Event('input')); })()`);
  await until(`document.querySelectorAll('.history-entry').length === 1 && !!${historyEntry(slow)}`, '按分组检索任务');
  await shot('900-group');
  await size(1280);
  await open();
  await until(`${taskRows}.length === 1 && !!${taskRow(slow)}`, '刷新后恢复执行中的任务', 25000);

  const terminals = async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).length;
  const before = await terminals();
  await ev(`${taskRow(slow)}.click()`);
  await until(`!!document.querySelector('[data-pane="transcript:${slow}"]')`, '点击任务打开只读过程窗格');
  ok(await ev(`document.querySelector('[data-pane="transcript:${slow}"] .ro')?.textContent === '只读'`), '过程窗格标注只读');
  ok((await terminals()) === before, '点击任务不新建终端');

  fs.writeFileSync(path.join(HOME, 'release'), '');
  ok(run('task', 'wait', slow, '--timeout', '20').status === 0, '慢任务完成');
  await until(`${taskRows}.length === 0`, '完成后任务退出侧栏', 25000);

  // FT30-03: the branch has no upstream; the row compares it with its base.
  const g = (...a) => { const r = spawnSync('git', ['-c', 'user.name=f', '-c', 'user.email=f@example.com', ...a], { cwd: proj, env, encoding: 'utf8' }); if (r.status !== 0) throw new Error(`git ${a.join(' ')}: ${r.stderr}`); };
  g('commit', '-q', '--allow-empty', '-m', 'base');
  const wt = task('--name', '基线任务', '-w', proj, '--worktree', 'fix/x', '--base', 'main', '基线任务');
  ok(run('task', 'wait', wt, '--timeout', '20').status === 0, '工作树任务完成');
  g('commit', '-q', '--allow-empty', '-m', 'main 1');
  g('commit', '-q', '--allow-empty', '-m', 'main 2');
  await openHistory();
  const branch = `${historyEntry(wt)}?.querySelector('.history-branch')`;
  await until(`${branch}?.textContent === '落后 main 2'`, '在历史里显示已完成任务相对主分支的进度', 25000);
  ok(await ev(`${branch}.title.includes('落后 main 2') && document.querySelectorAll('.history-branch:not([hidden])').length === 1`), '没有工作树的任务不显示基线');
  await ev(`${historyEntry(wt)}.querySelector('.history-open').click()`);
  await until(`!!document.querySelector('[data-pane="transcript:${wt}"]')`, '历史条目打开对应轮次');

  // FT20-05: a task without a lead that asks reaches the status bar.
  const asking = task('--team', 'nightly', '-w', proj, '--name', '提问', '问我一个问题');
  ok(run('task', 'wait', asking, '--timeout', '20').status === 3, '提问的任务结束本轮（wait 退出码 3）');
  const waitingItem = `document.querySelector('[data-key="bgtasks-waiting"]')`;
  await until(`${waitingItem}?.textContent === '1 个后台任务等你回答'`, '状态栏显示 1 个后台任务等你回答', 25000);
  ok(await ev(`${waitingItem}.title.includes('提问：要不要改公共接口？')`), '悬停写出任务名和问题');
  ok(await ev(`${taskRows}.length === 1 && ${taskRow(asking)}.title.includes('要不要改公共接口？')`), '需回答的任务留在侧栏并提供问题原文');
  await shot('1280-statusbar-waiting');
  await ev(`${waitingItem}.click()`);
  await until(`!!document.querySelector('[data-pane="transcript:${asking}"]')`, '点状态栏打开提问任务的过程窗格');

  ok(errors.length === 0, '页面没有 JS 异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  console.log('全部通过');
  if (KEEP) console.log('保留目录：' + base);
} finally {
  try { fs.writeFileSync(path.join(HOME, 'release'), ''); } catch { /* ignore */ }
  const owned = recordOwned(env);
  try { run('stop'); } catch { /* ignore */ }
  await stopOwned(owned, env);
  if (chrome) await chrome.close();
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
}
