#!/usr/bin/env node
// UT-03/UT-04/UT-07 acceptance against a real loomd + real Chromium: a task
// family of three rounds (start, send, send --family) is one line in the
// team with 「第 3 轮」 and an expandable history; a task started with
// --adopt-worktree on an existing linked worktree has 查看改动; a writer is
// refused beside the live lead; `loomd task board` and the 「审阅台」 dialog
// show one row per family with rounds, commits and +/- lines; 「依次打开改动」
// opens the selected changes one after another (the palette continues);
// 「合并预检」 (FT30-02) finds the two branches conflicting with each other
// (git merge-tree) and the member cards show it; `loomd task preflight`
// reports the same and exits 1; `loomd task review` shows on the board
// (UT-09) and 「合并到…」 merges a family into an integration worktree (UT-10);
// a member's 「换 CLI 接手」 starts a handoff round in its worktree (UT-11).
// Private HOME, random ports, no real model: each fake round commits a file.
//
//   node web/dev/e2e-team-board.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/team_board-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-team-board-'));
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
  GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });
const runIn = (extra, ...args) => spawnSync(loomd, args, { env: { ...env, ...extra }, encoding: 'utf8', timeout: 60000 });

// Every headless round writes r<n>.txt (its checkout's name, one line) in its
// checkout, so the two families' r0.txt conflict; it commits it
// and reports done; the interactive leader stays alive reading nothing.
const report = { status: 'done', summary: '已完成这一轮', changed: [], commits: [], verified: [{ cmd: 'fake', ok: true }], assumptions: [], blockers: [] };
const frame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';
const events = [
  { type: 'assistant', message: { content: [{ type: 'text', text: frame }] } },
  { type: 'result', is_error: false, result: frame },
].map((x) => JSON.stringify(x)).join('\n') + '\n';
const eventsPath = path.join(base, 'task-events.jsonl');
fs.writeFileSync(eventsPath, events);
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
case " $* " in
  *" --print "*)
    n=$(ls | grep -c '^r[0-9]*\\.txt$')
    basename "$PWD" > "r$n.txt"
    git add -A && git commit -qm "round $n"
    cat ${JSON.stringify(eventsPath)}; exit 0;;
esac
exec cat >/dev/null
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' },
  // native_home also covers the declared-home task continuation path (send).
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude', native_home: path.join(HOME, '.claude') }],
  tasks: { limits: { fakeclaude: 3 }, keepFull: ['fakeclaude'] }, // FT89-01
})), { mode: 0o600 });

const repo = path.join(HOME, 'repo');
const adopted = path.join(HOME, 'worktrees', 'feat-b');
fs.mkdirSync(repo, { recursive: true });
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};
git(repo, 'init', '-q', '-b', 'main');
git(repo, 'commit', '--allow-empty', '-qm', 'base');
git(repo, 'worktree', 'add', '-q', '-b', 'feat/b', adopted);

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null;
let failed = null;
const errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
let step = 0;
async function shot(page, name) {
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  return file;
}
const must = (r, what) => { if (r.status !== 0) throw new Error(`${what}: ${r.stdout}${r.stderr}`); return r.stdout; };
try {
  must(run('serve', '--daemon', '--port', String(port)), 'serve --daemon');
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };

  const ws = await createProjectFixture((p, b, m = 'GET') => api(m, p, b), 'board', [repo]);
  const lead = await api('POST', '/api/agents', { ws: ws.id, cwd: repo, profile: 'FakeClaude', leader: true });
  const runID = lead?.agent?.run;
  if (!runID) throw new Error('leader run 缺失：' + JSON.stringify(lead));
  for (let i = 0; i < 100 && !(await api('GET', `/api/agents/${runID}`).catch(() => null))?.status; i++) await sleep(100);
  const asLead = (...args) => runIn({ LOOM_RUN_ID: runID }, ...args);
  const first = (out) => out.trim().split('\n')[0].trim();

  // UT-04 ③: the live leader works in repo, so a writer from outside the
  // team is refused there, naming it.
  const refused = run('task', 'start', '--cli', 'FakeClaude', '-w', repo, '写主检出');
  ok(refused.status !== 0 && refused.stderr.includes('write_conflict') && refused.stderr.includes(runID) && refused.stderr.includes('--force-shared'), '交互 Agent 所在检出拒绝外来写入者，并点名该 Agent');

  // Family A: a new worktree, then send and send --family (three rounds).
  const a1 = first(must(asLead('task', 'start', '--cli', 'FakeClaude', '--name', '导出', '--autonomy', 'full', '-w', repo, '--worktree', 'feat/a', '--base', 'main', '实现导出'), 'task start A'));
  must(run('task', 'wait', a1, '--timeout', '30'), 'wait A1');
  const a2 = first(must(asLead('task', 'send', a1, '-t', '补测试'), 'send A1'));
  must(run('task', 'wait', a2, '--timeout', '30'), 'wait A2');
  const old = asLead('task', 'send', a1, '-t', '发给旧一轮');
  ok(old.status !== 0 && old.stderr.includes('最新一轮是 ' + a2), '对旧一轮 send 时提示最新一轮 id');
  const a3 = first(must(asLead('task', 'send', '--family', a1, '-t', '再补文档'), 'send --family'));
  ok(a3 !== a2 && a3 !== a1, 'send --family 续到最新一轮之后');
  must(asLead('task', 'wait', '--name', '导出', '--timeout', '30'), 'wait --name');
  const byName = JSON.parse(must(asLead('task', 'status', '--name', '导出', '--json'), 'status --name'));
  ok(byName.id === a3 && byName.task_id === a1, 'status --name 找到任务族的最新一轮');

  // Family B: an existing linked worktree, adopted.
  const b1 = first(must(asLead('task', 'start', '--cli', 'FakeClaude', '--name', '接管', '--autonomy', 'full', '-w', adopted, '--adopt-worktree', '接着做'), 'task start --adopt-worktree'));
  must(run('task', 'wait', b1, '--timeout', '30'), 'wait B1');
  const diffB = JSON.parse(must(run('task', 'diff', b1, '--stat', '--json'), 'task diff B'));
  ok(diffB.branch === 'feat/b' && diffB.repo === repo && diffB.commits.length === 1, '接管的工作树能 task diff（分支 feat/b，1 个提交）');
  const rm = run('task', 'worktree', 'remove', b1);
  ok(rm.status !== 0 && rm.stderr.includes('接管') && fs.existsSync(adopted), 'task worktree remove 不删接管的工作树');

  const board = JSON.parse(must(run('task', 'board', '--run', runID, '--json'), 'task board'));
  const A = board.find((r) => r.family === a1), B = board.find((r) => r.family === b1);
  ok(board.length === 2 && A?.rounds === 3 && A.latest === a3 && A.worktree.commits === 3 && A.worktree.total.added === 3 && A.summary === '已完成这一轮', 'task board：A 一行，3 轮、3 个提交、+3');
  ok(B?.rounds === 1 && B.worktree.adopted && B.worktree.commits === 1, 'task board：B 一行，接管工作树 1 个提交');
  const pre = run('task', 'preflight', '--run', runID, '--json');
  const pf = JSON.parse(pre.stdout);
  ok(pre.status === 1 && pf.supported && pf.rows.length === 2 && pf.rows.every((r) => r.conflicts.length === 0 && r.into === 'main')
    && pf.pairs.length === 1 && pf.pairs[0].files.join() === 'r0.txt', 'task preflight：都能合进 main，两个分支在 r0.txt 互相冲突（退出码 1）');
  ok(git(repo, 'status', '--porcelain') === '' && git(repo, 'rev-parse', 'HEAD') === git(repo, 'rev-parse', 'main'), '预检不动主检出');
  const notesFile = path.join(base, 'review-notes.md');
  fs.writeFileSync(notesFile, '请补边界测试\n');
  must(asLead('task', 'review', b1, '--state', 'changes', '--notes', notesFile), 'task review');
  const integ = path.join(HOME, 'worktrees', 'integ');
  git(repo, 'worktree', 'add', '-q', '-b', 'next', integ, 'main');
  const mainBefore = git(repo, 'rev-parse', 'main');
  const text = must(run('task', 'board', '--run', runID), 'task board text');
  ok(text.includes('任务族') && text.includes(a1) && text.includes('+3/-0'), 'task board 文本表格');

  let team = null;
  for (let i = 0; i < 100; i++) {
    await sleep(150);
    team = await api('GET', `/api/agents/${runID}`);
    if ((team.members || []).filter((m) => m.task).length === 4) break;
  }
  ok((team.members || []).filter((m) => m.task).length === 4, '团队快照里有 4 个执行');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => {
    // The optional embedded VS Code server is not part of this feature.
    if (p.entry.level === 'error' && !(p.entry.url || '').includes('/vscode/')) errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  async function until(js, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    await shot(page, "timeout");
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const setWidth = async (w, h) => {
    await page.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
    await sleep(450);
  };
  async function key(k, { ctrl = false, shift = false } = {}) {
    const modifiers = (ctrl ? 2 : 0) | (shift ? 8 : 0);
    const special = { Enter: ['Enter', 'Enter', 13, '\r'] };
    const [keyName, code, vk, txt] = special[k] || [k, /^[A-Z]$/.test(k) ? 'Key' + k : k, k.toUpperCase().charCodeAt(0), ctrl ? undefined : k];
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: keyName, code, windowsVirtualKeyCode: vk, modifiers, ...(txt ? { text: txt } : {}) });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, modifiers });
    await sleep(80);
  }
  const cards = `document.querySelectorAll('.agent-session-body .agent-list .task-card')`;
  const button = (label) => `[...document.querySelectorAll('.agent-session-body button')].find((b) => b.textContent === ${JSON.stringify(label)})`;

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
  await sleep(600);
  await ev(`__loom.agents.refreshWs(${JSON.stringify(ws.id)})`);
  await sleep(300);
  const opened = `performance.getEntriesByType('resource').map(e => new URL(e.name)).filter(url => url.pathname.endsWith('/api/review/files') && url.searchParams.get('mode') === 'direct')`;
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runID)})`);
  await until(`${cards}.length === 2`, '团队成员：两个任务族各一行');
  await setWidth(1280, 900);
  const list = await ev(`(() => {
    const cs = [...${cards}];
    return { texts: cs.map((c) => c.textContent), labels: cs.map((c) => c.getAttribute('aria-label')), heights: cs.map((c) => Math.round(c.getBoundingClientRect().height)), count: document.querySelector('.agent-session-body .sec .count-pill')?.textContent };
  })()`);
  // The rows' text is printed on failure: this check has failed rarely and
  // never reproduced on a rerun (team_board r15).
  const familiesOk = list.count === '2' && list.texts[0].includes('第 3 轮') && list.labels[0].includes(a3) && !/第 \d+ 轮/.test(list.texts[1]);
  ok(familiesOk, '任务族一行显示最新一轮与「第 3 轮」，计数为两个任务族' + (familiesOk ? '' : '：' + JSON.stringify({ list, a3 })));
  ok(list.heights.every((x) => x === list.heights[0] && x <= 28) && list.texts.every((t) => t.includes('worker 汇报：已完成这一轮')), '成员默认是固定高度的一行：状态、轮次、汇报（UT-13）');
  await ev(`[...${cards}][1].click()`);
  await until(`[...document.querySelectorAll('.agent-session-body button')].some((b) => b.textContent.includes('查看登记工作树改动'))`, '点开一行看到详情：接管工作树的任务有「查看改动」');
  await ev(`document.querySelector('.session-info [data-key="member-back"]').click()`);
  await until(`${cards}.length === 2`, '返回列表');
  await shot(page, '1280-team-families');
  await ev(`${button('历史 2 轮')}.click()`);
  await until(`${cards}.length === 4`, '展开历史后列出更早的两轮');
  const expanded = await ev(`[...${cards}].map((c) => c.getAttribute('aria-label'))`);
  ok(expanded[0].includes(a3) && expanded[1].includes(a2) && expanded[2].includes(a1), '历史按新到旧排在最新一轮下面');
  await shot(page, '1280-team-history');
  await ev(`${button('收起历史')}.click()`);
  await until(`${cards}.length === 2`, '收起历史');

  for (const width of [1280, 900]) {
    await setWidth(width, width === 900 ? 820 : 900);
    await ev(`[...document.querySelectorAll('.ledger-pill')].find((b) => b.textContent === '审阅台').click()`);
    await until(`document.querySelectorAll('.board-dialog tr[data-family]').length === 2`, '审阅台两行');
    const rows = await ev(`[...document.querySelectorAll('.board-dialog tr[data-family]')].map((r) => ({ family: r.dataset.family, cells: [...r.cells].map((c) => c.textContent) }))`);
    ok(rows[0].family === a1 && rows[0].cells[2] === '3' && rows[0].cells[5] === '3' && rows[0].cells[7] === '+3 −0' && rows[0].cells[9] === '已完成这一轮', `${width}px 审阅台：A 行 3 轮、3 提交、+3 −0、汇报`);
    ok(rows[1].family === b1 && rows[1].cells[5] === '1', `${width}px 审阅台：B 行 1 个提交`);
    const fits = await ev(`(() => { const d = document.querySelector('.board-dialog'); const r = d.getBoundingClientRect(); return r.right <= innerWidth && r.left >= 0; })()`);
    ok(fits, `${width}px 审阅台在窗口内`);
    await shot(page, `${width}-board`);
    if (width === 1280) await ev('document.querySelector(".board-dialog .dlg-close").click()');
    await sleep(250);
  }
  const pfb = `[...document.querySelectorAll('.board-dialog button')].find((b) => b.textContent === '合并预检')`;
  await ev(`${pfb}.click()`);
  await until(`[...document.querySelectorAll('.board-dialog th')].some((t) => t.textContent === '合并') && ${pfb}`, '合并预检完成，表格多出「合并」列');
  const merge = await ev(`[...document.querySelectorAll('.board-dialog tr[data-family]')].map((r) => r.cells[11].textContent)`);
  ok(merge.length === 2 && merge.every((t) => t === '与 1 个任务冲突'), '合并列：两行都显示与 1 个任务冲突');
  ok(await ev(`document.querySelector('.board-dialog .board-pairs')?.textContent.includes('r0.txt')`), '冲突对列出 r0.txt');
  await shot(page, '900-board-preflight');
  await ev('document.querySelector(".board-dialog .dlg-close").click()');
  await until(`[...document.querySelectorAll('.agent-session-body .task-card.compact .tc-line')].filter((e) => e.textContent.includes('合并预检：与「')).length === 2`, '成员那一行显示预检结果');
  await ev(`[...document.querySelectorAll('.ledger-pill')].find((b) => b.textContent === '审阅台').click()`);
  await until(`document.querySelectorAll('.board-dialog tr[data-family]').length === 2`, '审阅台重新打开');
  const reviewCells = () => ev(`[...document.querySelectorAll('.board-dialog tr[data-family]')].map((r) => r.querySelector('.board-review .tc-badge').textContent)`);
  ok((await reviewCells()).join() === '待审（无记录）,打回', '审查列：B 显示 task review 记的「打回」');
  await ev(`document.querySelector('.board-dialog tr[data-family=${JSON.stringify(a1)}] button[aria-label^="合并"]').click()`);
  await until(`document.querySelector('#board-merge-into')`, '合并对话框');
  await ev(`(() => { const i = document.querySelector('#board-merge-into'); i.value = ${JSON.stringify(integ)}; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await ev(`[...document.querySelectorAll('.race-pick-dialog footer button')].find((b) => b.textContent === '合并').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已把 feat/a 合并到 next'))`, '合并成功提示');
  await until(`[...document.querySelectorAll('.board-dialog tr[data-family]')].map((r) => r.querySelector('.board-review .tc-badge').textContent).join() === '已合入,打回'`, '审查列：A 变成「已合入」');
  ok(git(integ, 'log', '-1', '--format=%P').split(' ').length === 2 && fs.existsSync(path.join(integ, 'r2.txt')) && git(repo, 'rev-parse', 'main') === mainBefore, '集成工作树里是 --no-ff 合并提交，主检出没动');
  await shot(page, '900-board-merged');
  const qb = `[...document.querySelectorAll('.board-dialog button')].find((b) => b.textContent.includes('依次打开改动'))`;
  ok(await ev(`${qb}.textContent.includes('（2）') && !${qb}.disabled`), '「依次打开改动（2）」默认选中两个');
  await ev(`performance.clearResourceTimings(); ${qb}.click()`);
  await until(`(!!document.querySelector('.change-dialog .change-code') && !document.querySelector('.board-dialog'))`, '打开第一个改动并关闭审阅台');
  ok(await ev(`${opened}.length === 1`), '首个分支对比只读取一次');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('改动 1/2'))`, '提示 1/2 与下一步');
  await ev(`document.querySelector('.change-dialog .dlg-close').click(); __loom.agents.closeDrawer()`);
  await until(`!document.querySelector('.change-dialog, .session-info')`, '返回会话');
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板打开');
  await page.send('Input.insertText', { text: '审阅台' });
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('审阅台：打开下一个改动'))`, '面板里有「审阅台：打开下一个改动」');
  await key('Enter');
  await until(`${opened}.length === 2 && document.querySelector('.change-dialog .change-code')`, '面板打开第二个改动');
  const opens = await ev(`${opened}.map(url => url.searchParams.get('repo'))`);
  ok(opens.length === 2 && opens.every((r) => r === repo), '两次都是这个仓库的分支对比');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('改动 2/2'))`, '提示 2/2（最后一个）');

  await ev(`document.querySelector('.change-dialog .dlg-close').click()`);

  // UT-11 from the member card.
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runID)}, { member: ${JSON.stringify('task:' + b1)} })`);
  await until(`[...document.querySelectorAll('.agent-session-body button')].some((b) => b.textContent === '换 CLI 接手')`, '成员详情有「换 CLI 接手」');
  await ev(`[...document.querySelectorAll('.agent-session-body button')].find((b) => b.textContent === '换 CLI 接手').click()`);
  await until(`document.querySelector('#handoff-cli')`, '接手对话框');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '接手').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已由 fakeclaude 接手'))`, '接手已启动');
  const handed = JSON.parse(must(asLead('task', 'status', '--family', b1, '--json'), 'status of the handoff'));
  must(run('task', 'wait', handed.id, '--timeout', '30'), 'wait handoff');
  const handoffPrompt = fs.readFileSync(path.join(base, 'state', 'loom', 'tasks', handed.id, 'prompt.md'), 'utf8');
  ok(handed.again === b1 && handed.workdir === adopted && handoffPrompt.includes('换 CLI 接手') && handoffPrompt.includes('已完成这一轮'), '接手轮在同一工作树，第一条消息是交接文本');
  // FT115-02: a worker claims done, Argo's check fails; the detail card shows
  // the failing lines and sends the (edited) fixed text with task send.
  const c1 = first(must(asLead('task', 'start', '--cli', 'FakeClaude', '--name', '复核', '--autonomy', 'full', '-w', repo, '--worktree', 'feat/c', '--base', 'main',
    '--check', 'echo ok a; echo "--- FAIL: TestX"; echo "FAIL loom/x"; exit 3', '做复核'), 'task start C'));
  must(run('task', 'wait', c1, '--timeout', '30'), 'wait C1');
  for (let i = 0; i < 150 && JSON.parse(must(run('task', 'status', c1, '--json'), 'status C1')).check?.state !== 'failed'; i++) await sleep(200);
  // The team snapshot picks a new task up on its next load; opening the
  // member before that is a 404 (and a console error), not the card.
  for (let i = 0; i < 100 && !((await api('GET', `/api/agents/${runID}`)).members || []).some((m) => m.id === 'task:' + c1); i++) await sleep(150);
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runID)}, { member: ${JSON.stringify('task:' + c1)} })`);
  await until(`[...document.querySelectorAll('.agent-session-body .task-card.detail .tc-check-fail pre')].some((p) => p.textContent.endsWith('--- FAIL: TestX\\nFAIL loom/x'))`, '详情卡片直接显示复核失败的最后几行');
  await ev(`[...document.querySelectorAll('.agent-session-body button')].find((b) => b.textContent.endsWith('让它按复核结果接着修')).click()`);
  await until(`document.querySelector('#check-fix-text')?.value.startsWith('Argo 在你的目录里跑了')`, '接着修对话框带着固定正文');
  const preview = await ev(`document.querySelector('#check-fix-text').value`);
  ok(preview.includes('退出码 3') && preview.includes('--- FAIL: TestX') && preview.endsWith('请修到这条命令通过再汇报。'), '正文：命令、退出码 3、日志尾部、结尾要求');
  await ev(`(() => { const t = document.querySelector('#check-fix-text'); t.value += '\\n先看 TestX。'; })()`);
  await shot(page, '900-check-fix');
  await ev(`[...document.querySelectorAll('.check-fix-dialog footer button')].find((b) => b.textContent === '发送').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已发给 worker：新一轮'))`, '发送成功提示');
  const c2 = JSON.parse(must(asLead('task', 'status', '--family', c1, '--json'), 'status C2'));
  must(run('task', 'wait', c2.id, '--timeout', '30'), 'wait C2');
  const fixPrompt = fs.readFileSync(path.join(base, 'state', 'loom', 'tasks', c2.id, 'prompt.md'), 'utf8');
  ok(c2.id !== c1 && c2.prev === c1 && fixPrompt.includes('--- FAIL: TestX') && fixPrompt.includes('先看 TestX。'), '新一轮续同一会话（prev），提示词是改过的正文');
  await ev(`document.querySelector('.session-info [data-key="member-back"]').click()`);

  // FT150-02: the Leader's manifest records the lead prompt it started with;
  // after lead.md changes, its team header says the session keeps the old
  // one and sends the new text once on a click.
  const leadManifest = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', runID, 'manifest.json'), 'utf8'));
  ok(/^[0-9a-f]{16}$/.test(leadManifest.lead_prompt_hash || ''), '主 Agent 的 manifest 记下了启动时的提示词哈希');
  await until(`!document.querySelector('.agent-session-body .lead-stale')`, '提示词没变时没有旧版提示');
  fs.writeFileSync(path.join(base, 'config', 'loom', 'lead.md'), '新版主 Agent 提示词：用 {{loom}} 派活。\n{{roles}}\n', { mode: 0o600 });
  await ev(`__loom.agents.refreshWs(${JSON.stringify(ws.id)})`);
  await until(`document.querySelector('.agent-session-body .lead-stale')?.textContent.includes('这个会话仍是旧版')`, '改了 lead.md 后团队头部提示仍是旧版');
  await shot(page, '900-lead-stale');
  await ev(`[...document.querySelectorAll('.agent-session-body .lead-stale-box button')].find((b) => b.textContent === '发一份新版说明').click()`);
  await until(`document.querySelector('.agent-session-body .lead-stale-box')?.textContent.includes('已发送新版说明')`, '新版说明已发出');
  fs.rmSync(path.join(base, 'config', 'loom', 'lead.md'));

  // Task limits remain their own clickable status-bar item and team-header item.
  await until(`document.querySelector('#statusbar .sb-cap')?.textContent === 'fakeclaude 0/3' && !document.querySelector('#statusbar [data-key="agents"]')`, '状态栏保留独立名额徽标 fakeclaude 0/3，移除全项目统计入口');
  await until(`document.querySelector('.agent-session-body .kf-cap')?.textContent === 'fakeclaude 0/3'`, '团队头部显示 fakeclaude 0/3');
  await setWidth(900, 820);
  await ev(`__loom.agents.closeDrawer()`);
  const sb = await ev(`(() => { const b = document.querySelector('#statusbar .sb-cap'), r = b.getBoundingClientRect(); return { right: r.right, inner: innerWidth, title: b.title, text: b.textContent }; })()`);
  ok(sb.right <= sb.inner && sb.text === 'fakeclaude 0/3' && sb.title.includes('后台任务名额（全机）：fakeclaude 0/3'), '900px 状态栏独立名额徽标在窗口内，名额全文在提示里：' + JSON.stringify(sb));
  await ev(`document.querySelector('#statusbar .sb-cap').click()`);
  await until(`!document.querySelector('#overview').hidden && document.activeElement?.closest('.ov-card')?.dataset.run === ${JSON.stringify(runID)}`, '独立名额徽标仍打开总览并聚焦 Agent');
  await ev(`document.querySelector('#statusbar .sb-cap').click()`);
  ok(await ev(`document.querySelector('#overview').hidden`), '再次点击独立名额徽标关闭总览');
  await shot(page, '900-team-capacity');

  // FT176-01: the pill opens the limits form; saving writes config.json's
  // tasks (with a backup) and the header shows the new limit; 「告诉 LD」 on
  // the toast sends the note to the lead.
  const cfgPath = path.join(base, 'config', 'loom', 'config.json');
  const cfgBefore = fs.readFileSync(cfgPath, 'utf8');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runID)})`);
  await until(`document.querySelector('.agent-session-body button.kf-cap')`, '重开会话信息可调整名额');
  await ev(`document.querySelector('.agent-session-body button.kf-cap').click()`);
  await until(`document.querySelector('.limits-dialog [aria-label="fakeclaude 的上限"]')?.value === '3'`, '名额表单列出 fakeclaude 上限 3');
  await ev(`(() => { const set = (l, v) => { const i = document.querySelector('.limits-dialog [aria-label="' + l + '"]'); i.value = v; i.dispatchEvent(new Event('input', { bubbles: true })); };
    set('fakeclaude 的上限', '5'); set('负载门槛（百分比）', '75'); })()`);
  await shot(page, '900-limits-form');
  await ev(`[...document.querySelectorAll('.limits-dialog footer button')].find((b) => b.textContent === '保存').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已保存后台任务名额：fakeclaude 3 → 5；负载门槛 关 → 75%'))`, '保存后 toast 写明改了什么');
  const cfgAfter = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
  // The backup is a D68 snapshot (BG291-01), nothing beside config.json.
  const snapRoot = path.join(base, 'state', 'loom', 'backups');
  const snaps = fs.readdirSync(snapRoot).filter((n) => n.endsWith('-pre-limits'));
  const beside = fs.readdirSync(path.dirname(cfgPath)).filter((n) => n.includes('limits-bak'));
  const savedOk = cfgAfter.tasks.limits.fakeclaude === 5 && cfgAfter.tasks.maxLoad === 0.75 && cfgAfter.tasks.keepFull[0] === 'fakeclaude' && snaps.length === 1 && beside.length === 0 &&
    fs.readFileSync(path.join(snapRoot, snaps[0], 'config', 'config.json'), 'utf8') === cfgBefore;
  ok(savedOk, 'config.json 的 tasks 只改了上限和门槛，旧文件在 pre-limits 滚动备份里' + (savedOk ? '' : '：' + JSON.stringify({ snaps, beside })));
  await until(`document.querySelector('.agent-session-body .kf-cap')?.textContent === 'fakeclaude 0/5'`, '团队头部换成 fakeclaude 0/5');
  await ev(`[...document.querySelectorAll('.toast button')].find((b) => b.textContent === '告诉 LD').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => /^(已告诉 LD|LD 正忙，已排队)$/.test(t.textContent))`, '「告诉 LD」已发出');
  ok(errors.length === 0, '页面无异常/console error/log error' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close();
  // loomd stop leaves ptyd and the fake leader it hosts running by design;
  // reap everything this private env started before removing it.
  const owned = recordOwned(env);
  try { run('stop'); } catch { /* the temp dir is private */ }
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('team board acceptance passed');
