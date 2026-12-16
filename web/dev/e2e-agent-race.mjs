#!/usr/bin/env node
// v1.36 same-task race acceptance against a real loomd + real Chromium:
// 「同题对比…」 from the command palette starts a race of three fake CLIs, the
// team card groups its members, the comparison dialog shows one line per
// member, 「选它」 confirms exactly what it will remove, and the worktrees and
// branches on disk match. Private HOME, random ports, no real model: each fake
// CLI writes a different file in its own worktree and commits it. At the
// end a workspace-tier task's repository default check waits for, and runs
// after, the user's confirmation (D76).
//
// FT56-01/02: a role race N times from a typed base, and two ticked members
// compared with each other. FT135-03: a start finished in the background
// only toasts 「打开对比」.
//
//   node web/dev/e2e-agent-race.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/agent_race-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-race-'));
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

// The first race's check command; the second race offers it under 「最近」.
const CHECK = 'test -f cc.txt || test -f cd.txt || { echo 缺少 cc.txt; exit 1; }';
// Three fake CLIs. Each writes a different file in its own worktree (its cwd)
// and commits it, then reports done. fakecx (Codex) also leaves an untracked
// scratch file, so the first attempt to pick another member is refused.
const report = { status: 'done', summary: '已实现导出', changed: [], commits: [], verified: [{ cmd: 'fake', ok: true }], assumptions: [], blockers: [] };
const frame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';
// The Claude fakes ran their one verified command (FT29-02 finds it); the
// Codex fake's stream has no tool records, so its claim reads 「无法核对」.
const claudeEvents = [
  { type: 'assistant', message: { content: [{ type: 'tool_use', id: 'toolu_1', name: 'Bash', input: { command: 'fake' } }] } },
  { type: 'user', message: { content: [{ type: 'tool_result', tool_use_id: 'toolu_1', is_error: false, content: 'ok' }] } },
  { type: 'assistant', message: { content: [{ type: 'text', text: frame }] } },
  { type: 'result', is_error: false, result: frame },
].map((x) => JSON.stringify(x)).join('\n') + '\n';
const codexEvents = [
  { type: 'thread.started', thread_id: 'native-codex' },
  { type: 'item.completed', item: { type: 'agent_message', id: 'answer', text: frame } },
  { type: 'turn.completed' },
].map((x) => JSON.stringify(x)).join('\n') + '\n';
// FT56-04: fakecc also writes its native session transcript (one model call
// per run, appended), where Claude Code would: ~/.claude/projects/…/<session>.jsonl.
const NATIVE = `sid=""; prev=""; for a in "$@"; do if [ "$prev" = "--session-id" ] || [ "$prev" = "--resume" ]; then sid="$a"; fi; prev="$a"; done
if [ -n "$sid" ]; then mkdir -p "$HOME/.claude/projects/fake"; printf '{"type":"assistant","cwd":"%s","message":{"id":"m-%s","model":"fake-model","usage":{"input_tokens":12000,"output_tokens":3000,"cache_read_input_tokens":900000}}}\\n' "$PWD" "$$" >> "$HOME/.claude/projects/fake/$sid.jsonl"; fi`;
const fake = (name, effect, events) => fs.writeFileSync(path.join(BIN, name), `#!/bin/sh
cat >/dev/null
${effect}
git add -A && git -c user.name=fake -c user.email=fake@invalid commit -qm "${name} change"
${name === 'fakecx' ? "printf 's1\\ns2\\n' > scratch.txt" : ''}
${name === 'fakecc' ? NATIVE : ''}
cat <<'LOOM_EVENTS'
${events}LOOM_EVENTS
`, { mode: 0o755 });
fake('fakecc', "printf 'a\\nb\\nc\\n' > cc.txt", claudeEvents);
fake('fakecx', "printf 'x\\n' > cx.txt", codexEvents);
// fakecd also commits a skipped test: FT29-04 flags it on its card.
fake('fakecd', `printf 'p\\nq\\n' > cd.txt; printf 'package x\\n\\nfunc TestCD(t *testing.T) {\\n\\tt.Skip("flaky")\\n}\\n' > cd_test.go`, claudeEvents);
// The team leader: a Claude-engine process that stays alive reading nothing.
fs.writeFileSync(path.join(BIN, 'fakelead'), '#!/bin/sh\nexec cat >/dev/null\n', { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' },
  usage: { currency: 'USD', pricing: { 'fake-model': { input: 3, output: 15 } } },
  profiles: [
    { name: 'FakeLead', engine: 'claude', command: 'fakelead' },
    // native_home also covers declared-home task send (FT56-05 sends to fakecc).
    { name: 'FakeCC', engine: 'claude', command: 'fakecc', native_home: path.join(HOME, '.claude') },
    { name: 'FakeCX', engine: 'codex', command: 'fakecx' },
    { name: 'FakeCD', engine: 'claude', command: 'fakecd' },
  ],
})), { mode: 0o600 });

const repo = path.join(HOME, 'repo');
fs.mkdirSync(repo, { recursive: true });
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};
git(repo, 'init', '-q', '-b', 'main');
git(repo, 'commit', '--allow-empty', '-qm', 'base');

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null;
let failed = null;
const errors = [];
let expectedRefusals = 0;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
async function shot(page, name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(SHOTS, `${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  return file;
}
try {
  const served = run('serve', '--daemon', '--port', String(port));
  if (served.status !== 0) throw new Error('serve --daemon: ' + served.stdout + served.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };

  const ws = await createProjectFixture((p, b, m = 'GET') => api(m, p, b), 'race', [repo]);
  const lead = await api('POST', '/api/agents', { ws: ws.id, cwd: repo, profile: 'FakeLead', leader: true });
  const runID = lead?.agent?.run;
  if (!runID) throw new Error('leader run 缺失：' + JSON.stringify(lead));
  const baseCommit = git(repo, 'rev-parse', 'main');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => {
    // The optional embedded VS Code server is not part of this feature.
    if (p.entry.level !== 'error' || (p.entry.url || '').includes('/vscode/')) return;
    // The one 409 the test provokes on purpose: picking while a loser is dirty.
    if (expectedRefusals > 0 && /status of 409/.test(p.entry.text) && /\/pick$/.test(p.entry.url || '')) { expectedRefusals--; return; }
    errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  // What the page shows right now, for a failed wait: which dialogs are open,
  // the comparison's own status line, and whether each 选它 is enabled.
  async function pageSnapshot() {
    const js = `(() => {
      const q = (s) => document.querySelector(s);
      const picks = ['fakecc', 'fakecx', 'fakecd'].map((n) => {
        const b = q('.race-table tr[data-member="' + n + '"] button[aria-label^="选"]');
        return n + '=' + (b ? (b.disabled ? '禁用(' + b.title + ')' : '可点') : '缺失');
      });
      return JSON.stringify({
        dialogs: [...document.querySelectorAll('.dialog')].map((d) => d.className + ':' + (d.querySelector('h2')?.textContent || '')),
        status: q('.race-status')?.textContent || '',
        error: q('.dialog .error-text')?.textContent || '',
        picks,
      });
    })()`;
    try {
      return await Promise.race([ev(js), new Promise((r) => setTimeout(() => r('读取超时'), 2000))]);
    } catch (e) { return '读取失败：' + e.message; }
  }
  async function until(js, msg, timeout = 20000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）\n页面状态：${await pageSnapshot()}`);
  }
  const setWidth = async (w, h) => {
    await page.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
    await sleep(450);
  };
  const MODS = { ctrl: 2, shift: 8 };
  async function key(k, { ctrl = false, shift = false } = {}) {
    const modifiers = (ctrl ? MODS.ctrl : 0) | (shift ? MODS.shift : 0);
    const special = { Enter: ['Enter', 'Enter', 13, '\r'] };
    const [keyName, code, vk, text] = special[k] || [k, /^[A-Z]$/.test(k) ? 'Key' + k : k, k.toUpperCase().charCodeAt(0), ctrl ? undefined : k];
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: keyName, code, windowsVirtualKeyCode: vk, modifiers, ...(text ? { text } : {}) });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, modifiers });
    await sleep(80);
  }
  const type = (text) => page.send('Input.insertText', { text });
  const click = (sel) => ev(`document.querySelector(${JSON.stringify(sel)}).click()`);
  const closeDialog = async () => { await ev('document.querySelector(".dialog header button")?.click()'); await sleep(250); };
  const fill = (sel, value) => ev(`(() => { const el = document.querySelector(${JSON.stringify(sel)}); el.value = ${JSON.stringify(value)}; el.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  const tick = (value) => ev(`(() => { const el = document.querySelector('.race-start-dialog input[type=checkbox][value=${JSON.stringify(value).slice(1, -1)}]'); el.checked = true; el.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  const rowText = (member) => ev(`document.querySelector('.race-table tr[data-member="${member}"]')?.textContent || ''`);
  // `选它` is disabled until the rendered comparison knows every member ended:
  // the dialog only refetches every 2s while unsettled, so the API can be
  // settled while this button still says 「等所有成员结束…」, and clicking a
  // disabled button is a silent no-op. Wait for the state the click needs.
  async function pickRow(member, what = `选 ${member} 的确认对话框`) {
    const btn = `document.querySelector('.race-table tr[data-member=${JSON.stringify(member)}] button[aria-label=${JSON.stringify('选 ' + member)}]')`;
    await until(`${btn} && !${btn}.disabled`, `${what}：页面显示「选它」可点击`);
    await ev(`${btn}.click()`);
    await until(`document.querySelector('.dialog.race-pick-dialog')`, what);
  }
  const paneExpr = `__loom.term.allPanes().find((p) => p.kind === 'agent-session' && p.run === ${JSON.stringify(runID)})`;
  const raceStatus = (id) => api('GET', `/api/tasks/race/${id}`);

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
  await sleep(600);
  await ev(`__loom.agents.refreshWs(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.agents.get(${JSON.stringify(runID)})?.leader === true`, '页面看到团队主 Agent');
  await ev(`__loom.agents.openAgentSession(${JSON.stringify(runID)})`);
  await until(`document.querySelector('.asp-title-row')`, '团队卡片打开');
  await setWidth(1280, 900);

  // ---- command palette → 同题对比… ----
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板打开');
  await type('同题对比');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('同题对比…'))`, '面板里有「同题对比…」');
  await key('Enter');
  await until(`document.querySelector('.dialog.race-start-dialog #race-prompt')`, '同题对比对话框');
  const dlg = await ev(`(() => {
    const d = document.querySelector('.race-start-dialog');
    return {
      repos: [...d.querySelectorAll('#race-repo option')].map((o) => o.value),
      clis: [...d.querySelectorAll('.race-cli input')].map((i) => i.value),
      autonomy: d.querySelector('#race-autonomy').value,
      hasCheck: !!d.querySelector('#race-check'),
      noLast: d.querySelector('.autonomy-last').hidden,
    };
  })()`);
  ok(dlg.repos.length === 1 && dlg.repos[0] === repo, '仓库选择器只列当前工作区的根目录');
  ok(['FakeCC', 'FakeCX', 'FakeCD'].every((n) => dlg.clis.includes(n)), 'CLI 多选来自自动发现的 profile 列表');
  ok(dlg.autonomy === 'full' && dlg.noLast && dlg.hasCheck, '权限级别默认与 task start 一致（完全自主，没有「上次选的」），带可选检查命令');
  ok(await ev(`document.querySelector('.race-start-dialog .recent-chips[aria-label="最近用过的检查命令"]').hidden`), '第一次没有用过的检查命令：不显示「最近」');
  await shot(page, '01-1280-start-dialog');

  // At least two CLIs: one is refused in the dialog, nothing is started.
  await fill('#race-prompt', '实现订单导出');
  await tick('FakeCC');
  await click('.race-start-dialog footer .btn.primary');
  await until(`document.querySelector('.race-start-dialog .error-text')?.textContent.includes('至少选 2')`, '只选一个 CLI 时对话框提示至少 2 个');
  ok((await api('GET', '/api/agents/' + runID)).members.every((m) => !m.task?.race), '被拒绝的请求没有启动任何成员');

  await tick('FakeCX');
  await tick('FakeCD');
  await fill('#race-check', CHECK);
  await click('.race-start-dialog footer .btn.primary');
  await until(`document.querySelector('.dialog.race-dialog .race-table tbody tr')`, '启动后自动打开对比弹层');
  const started = await until(`(() => { const t = document.querySelector('.dialog.race-dialog .dialog-title, .dialog.race-dialog h2'); return t && t.textContent; })()`, '对比弹层标题');
  const raceID = started.replace('同题对比', '').trim();
  ok(/^race-\d{4}-\d{6}$/.test(raceID), `对比弹层标题带比较名（${raceID}）`);
  const members = (await raceStatus(raceID)).members;
  ok(members.length === 3 && members.every((m) => m.branch === `race/${raceID}/${m.name}`), '三个成员，分支为 race/<名>/<成员>');

  // Wait for the three fake CLIs and their checks.
  let view;
  for (let i = 0; i < 200; i++) {
    view = await raceStatus(raceID);
    if (view.settled) break;
    await sleep(150);
  }
  ok(view.settled, '三个成员结束且检查跑完');
  const row = (n) => view.members.find((m) => m.name === n);
  ok(row('fakecc').check.state === 'passed' && row('fakecd').check.state === 'passed' && row('fakecx').check.state === 'failed', '检查：两个通过、fakecx 失败（任务结果不受影响）');
  ok(view.members.every((m) => m.outcome === 'reported_done'), '失败的检查不改变任务结果');
  ok(row('fakecc').total.added === 3 && row('fakecx').uncommitted.files === 1 && row('fakecx').total.files === 2, '统计：fakecc +3，fakecx 含未提交的 scratch.txt');

  // The default timeline is grouped by execution state. The List view
  // groups members of a race together and opens their detail cards.
  await closeDialog();
  await click('.team-layout-switch [data-layout="list"]');
  await until(`document.querySelector('.team-layout-switch [data-layout="list"][aria-pressed="true"]')`, '切换团队列表');
  await ev(`${paneExpr}.load()`);
  await until(`document.querySelector('.team-history-toggle')`, '已完成的任务进入历史');
  await click('.team-history-toggle');
  await until(`document.querySelectorAll('.team-race').length === 1 && document.querySelectorAll('.team-race .team-task').length === 3`, '三个成员在一个同题对比分组里');
  const group = await ev(`(() => { const g = document.querySelector('.team-race'); return { label: g.getAttribute('aria-label'), head: g.querySelector('.team-race-head').textContent, id: g.querySelector('.team-race-id').textContent }; })()`);
  ok(group.label === '同题对比 ' + raceID && group.id === raceID && group.head.includes('3 人') && group.head.includes('对比'), '分组标题显示比较名、成员数和「对比」按钮');
  ok((await api('GET', '/api/agents/' + runID)).members.filter((m) => m.task?.race?.id === raceID).length === 3, '成员属于主 Agent 的团队');

  // FT29-01/02 on the member cards: Argo's check badge (its log tail opens
  // inside the card) and what each card's process says about its ✓.
  // UT-13: the list shows one line per member; the check log and the
  // crosscheck notes are in the member's detail card.
  const card = (n) => `document.querySelector('.agent-session-body .task-card.detail[aria-label="任务 ${row(n).task} 的状态与汇报"]')`;
  const line = (n) => `document.querySelector('.team-race .team-task[data-key="member:task:${row(n).task}"]')`;
  const openDetail = async (n) => {
    await ev(`${line(n)}.click()`);
    await until(`${card(n)}`, `${n} 的成员详情`);
  };
  await openDetail('fakecc');
  const cardInfo = (n) => until(`(() => { const c = ${card(n)}; if (!c?.querySelector('.tc-check')) return null; return { check: c.querySelector('.tc-check')?.textContent || '', disagree: [...c.querySelectorAll('.tc-attention .tc-badge')].some((b) => b.textContent === '与复核不一致'), note: c.querySelector('.tc-v .tc-vx')?.textContent || '', expanded: c.querySelector('.tc-check')?.getAttribute('aria-expanded'), log: c.querySelector('.tc-check-log pre')?.textContent ?? null }; })()`, n + ' 的成员详情内容');
  const cc = await cardInfo('fakecc');
  ok(cc.check === 'Argo 复核：通过' && !cc.disagree && cc.note === '过程里找到 · 成功', 'fakecc 卡片：Argo 复核通过，✓ fake 后面是「过程里找到 · 成功」');
  await ev(`${paneExpr}.back()`);
  await openDetail('fakecx');
  let cx = await cardInfo('fakecx');
  ok(cx.check === 'Argo 复核：失败' && cx.disagree && cx.note === '无法核对' && cx.expanded === 'false' && cx.log === null, 'fakecx 卡片：Argo 复核失败、「与复核不一致」，Codex 过程没有工具记录时写「无法核对」，日志默认收起');
  await until(`(() => { const b = ${card('fakecx')}?.querySelector('.tc-check'); if (!b) return false; b.click(); return true; })()`, 'fakecx 的复核按钮可操作');
  cx = await cardInfo('fakecx');
  ok(cx.expanded === 'true' && cx.log === '缺少 cc.txt', '点 Argo 复核徽标在卡片里展开 check.log 尾部（「缺少 cc.txt」）');
  await shot(page, '02-1280-check-log');
  await until(`(() => { const b = ${card('fakecx')}?.querySelector('.tc-check'); if (!b) return false; b.click(); return true; })()`, 'fakecx 的复核按钮可操作');
  cx = await cardInfo('fakecx');
  ok(cx.expanded === 'false' && cx.log === null, '再点一次收起');
  // Keep mutation actions in details; its verdict also appears on the outline.
  await openDetail('fakecc');
  await ev(`${card('fakecc')}.querySelector('.tc-more').click()`);
  await until(`document.querySelector('.menu [data-item-label="变异验证"]:not([aria-disabled])')`, '成员详情里的「更多」菜单有可用的「变异验证」');
  ok(await ev(`${paneExpr}.selected === 'task:${row('fakecc').task}'`), '菜单保持当前成员');
  await ev(`document.querySelector('.menu [data-item-label="变异验证"]').click()`);
  const mutationDialog = await until(`(() => { const d = [...document.querySelectorAll('.dialog')].find((x) => x.textContent.includes('去掉修复再跑 check')); return d && d.querySelector('pre')?.textContent; })()`, '变异验证确认框写出 check 命令');
  ok(mutationDialog === CHECK, '确认框里是这个任务的 check 命令');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '开始').click()`);
  const mutated = await until(`${card('fakecc')}?.querySelector('.tc-mutation')?.textContent.includes('测试有效') && ${card('fakecc')}.querySelector('.tc-mutation').textContent`, '详情里写出变异验证结果', 20000);
  ok(mutated === '变异验证：去掉修复后测试失败 ✓（测试有效）', 'fakecc 去掉修复后测试失败，测试有效');
  await until(`${line('fakecc')}.textContent.includes(${JSON.stringify(mutated)})`, '列表里同样写出变异验证结果');
  await shot(page, '02-1280-mutation');
  // FT29-04: the skipped test fakecd committed, on its row and card only;
  // the detail card lists the lines.
  await ev(`${paneExpr}.back()`);
  await until(`document.querySelectorAll('.team-race .team-task').length === 3`, '回到团队列表');
  const guardText = '累计工作树：待复核文本匹配';
  const guardIn = (n) => ev(`${line(n)}.textContent.includes(${JSON.stringify(guardText)})`);
  ok(await guardIn('fakecd') && !(await guardIn('fakecc')), 'fakecd 一行提示累计工作树待复核，fakecc 没有');
  await openDetail('fakecd');
  await ev(`[...${card('fakecd')}.querySelectorAll('.tc-attention .tc-badge')].find((x) => x.textContent === ${JSON.stringify(guardText)}).click()`);
  const rows = await ev(`[...${card('fakecd')}.querySelectorAll('.tc-guard-list .list-row')].map((r) => r.textContent)`);
  ok(rows.length === 1 && rows[0].startsWith('cd_test.go:4') && rows[0].includes('t.Skip("flaky")'), `详情里点开逐条列出文件:行号和那一行（${JSON.stringify(rows)}）`);
  await shot(page, '02-1280-guard-list');
  await ev(`${paneExpr}.back()`);
  await until(`document.querySelectorAll('.team-race .team-task').length === 3`, '回到团队列表');

  for (const width of [1280, 900]) {
    await setWidth(width, width === 900 ? 820 : 900);
    const layout = await ev(`(() => {
      const bar = document.querySelector('.team-toolbar');
      const bounds = bar.getBoundingClientRect();
      const controls = [...bar.querySelectorAll('button, input, select, h2, .team-count')].map(el => el.getBoundingClientRect()).filter(r => r.width);
      const collision = controls.some((a, i) => controls.slice(i + 1).some(b =>
        Math.min(a.right, b.right) > Math.max(a.left, b.left) + 1 && Math.min(a.bottom, b.bottom) > Math.max(a.top, b.top) + 1));
      return { collision, clipped: controls.some(r => r.left < bounds.left - 1 || r.right > bounds.right + 1),
        search: bar.querySelector('input').getBoundingClientRect().width };
    })()`);
    ok(!layout.collision && !layout.clipped && layout.search >= 90, `${width}px 标题、筛选项和搜索框完整且不重叠 ${JSON.stringify(layout)}`);
    if (width === 1280) await shot(page, '02-1280-team-group');
    else await shot(page, '02-900-team-group');
    await click('.team-race .team-compare');
    await until(`document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length === 3`, `${width}px 对比弹层三行`);
    await until(`!document.querySelector('.dialog.race-dialog .race-status')?.textContent.includes('等所有成员')`, '对比弹层刷新到结束状态', 15000);
    const cmp = await ev(`(() => {
      const d = document.querySelector('.dialog.race-dialog');
      const rows = [...d.querySelectorAll('tbody tr')];
      const box = d.getBoundingClientRect();
      const scroll = d.querySelector('.race-scroll');
      return {
        heads: [...d.querySelectorAll('thead th')].map((t) => t.textContent),
        lines: rows.map((r) => Math.round(r.getBoundingClientRect().height)),
        fits: box.right <= window.innerWidth && box.left >= 0,
        overflow: scroll.scrollWidth > scroll.clientWidth,
        pick: rows.map((r) => [...r.querySelectorAll('button')].map((b) => b.textContent + (b.disabled ? '(禁用)' : ''))),
      };
    })()`);
    ok(['两两对比', '成员', '状态', '用时', 'Token / 费用', '提交', '文件', '+/−', '已提交', '未提交', '检查', '汇报', '操作'].every((h, i) => cmp.heads[i] === h), `${width}px 对比表列：勾选/成员/状态/用时/Token/提交/文件/+−/已提交/未提交/检查/汇报/操作`);
    ok(cmp.lines.every((h) => h <= 40), `${width}px 每个成员一行（行高 ${cmp.lines.join('/')}）`);
    ok(cmp.fits, `${width}px 弹层不超出窗口（表格横向滚动：${cmp.overflow}）`);
    ok(cmp.pick.every((b) => b.some((t) => t.startsWith('查看改动')) && b.some((t) => t.startsWith('选它') && !t.includes('禁用'))), `${width}px 每行有「查看改动」和可点的「选它」`);
    const cc = await rowText('fakecc');
    const cx = await rowText('fakecx');
    ok(cc.includes('通过') && cc.includes('+3 −0') && cc.includes('已实现导出'), `${width}px fakecc 行：检查通过、+3 −0、worker 汇报摘要`);
    // FT56-04: 12000 input + 3000 output (cache reads apart) at 3/15 per million.
    const tokens = await ev(`(() => { const td = document.querySelector('.race-table tr[data-member="fakecc"] td:nth-child(5)'); const x = document.querySelector('.race-table tr[data-member="fakecx"] td:nth-child(5)'); return { cc: td.textContent, title: td.title, cx: x.textContent, cxTitle: x.title }; })()`);
    ok(tokens.cc === '1.5万 · $0.081' && tokens.title.includes('缓存读 90万') && tokens.title.includes('1 次请求'), `${width}px fakecc 的「Token / 费用」读自它自己的会话：${tokens.cc}`);
    ok(tokens.cx === '—' && tokens.cxTitle.includes('还没有会话记录'), `${width}px 没有本地会话记录的成员显示「—」`);
    ok(cx.includes('失败 exit 1') && cx.includes('+2 −0'), `${width}px fakecx 行：检查失败 exit 1、未提交 +2`);
    await shot(page, `03-${width}-compare`);
    if (width === 1280) {
      // FT56-02: tick two members → 「对比这两个」 opens refs between their
      // branches; ticking never moves the table, a third tick drops the oldest.
      const pairState = () => ev(`(() => { const b = document.querySelector('.race-dialog .race-pair'); const r = document.querySelector('.race-table tbody tr').getBoundingClientRect(); return { off: b.classList.contains('off'), disabled: b.disabled, visible: getComputedStyle(b).visibility, top: Math.round(r.top), ticked: [...document.querySelectorAll('.race-table td.pk input')].filter((i) => i.checked).map((i) => i.closest('tr').dataset.member) }; })()`);
      // A real (trusted) click, as the user's: draft tracking ignores synthetic events.
      const tickRow = async (n) => {
        const r = await ev(`(() => { const b = document.querySelector('.race-table tr[data-member="${n}"] td.pk input').getBoundingClientRect(); return { x: b.x + b.width / 2, y: b.y + b.height / 2 }; })()`);
        for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: r.x, y: r.y, button: 'left', clickCount: 1 });
        await sleep(50);
      };
      const p0 = await pairState();
      ok(p0.off && p0.disabled && p0.visible === 'hidden' && p0.ticked.length === 0, '没勾选时「对比这两个」不显示（占位不可见）');
      await tickRow('fakecc');
      const p1 = await pairState();
      ok(p1.off && p1.ticked.join() === 'fakecc', '只勾一个：仍不显示，行内「查看改动」照旧');
      await tickRow('fakecd');
      const p2 = await pairState();
      ok(!p2.off && !p2.disabled && p2.visible === 'visible' && p2.top === p0.top, `勾两个：「对比这两个」出现，表格不移动（首行 top ${p0.top}→${p2.top}）`);
      await tickRow('fakecx');
      ok((await pairState()).ticked.join() === 'fakecx,fakecd', '勾第三个时最早勾的那个自动取消，始终最多两个');
      await tickRow('fakecx');
      await tickRow('fakecc');
      await shot(page, '03b-1280-pair');
      // Review opens only after a usable editor URL. The fixture serves
      // Argo without a VS Code installation, so supply just the frame.
      await ev(`(() => {
        __loom.code.setEditorHealth({ vscode: true });
        const fetch = window.fetch;
        window.fetch = (url, opts) => {
          if (new URL(url.url || url, location.href).pathname !== '/api/vscode/url') return fetch(url, opts);
          window.fetch = fetch;
          return Promise.resolve(Response.json({ url: 'about:blank', scope: '/fixture/race.code-workspace', folders: [${JSON.stringify(repo)}], ready: true }));
        };
      })()`);
      await ev(`window.__pairLabel = null; __loom.bus.on('review-open', (e) => { window.__pairLabel = e.label; })`);
      await click('.race-dialog .race-pair');
      const label = await until('window.__pairLabel', '点「对比这两个」打开引用对比');
      ok(label.endsWith(`race/${raceID}/fakecc ↔ race/${raceID}/fakecd`), `打开的是成员之间的对比，按表格顺序（${label}）`);
      // The ticks steer the view; they are not unsaved content (FT54-01 guard).
      await tickRow('fakecx');
      await closeDialog();
      ok(await ev(`!document.querySelector('.dialog')`), '勾过成员后关闭对比框不问「放弃已填的内容？」');
      await click('.team-race .team-compare');
      await until(`document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length === 3`, `${width}px 重新打开对比弹层`);
    }

    await pickRow('fakecc', `${width}px 点「选它」打开确认对话框`);
    const plan = await ev(`(() => {
      const d = document.querySelector('.race-pick-dialog');
      return { removes: [...d.querySelectorAll('.race-plan li')].map((li) => li.textContent), merge: d.querySelector('#race-merge').checked, note: d.querySelector('.race-merge-note').textContent, text: d.textContent };
    })()`);
    ok(plan.removes.length === 2 && plan.removes.some((t) => t.includes('race-' + raceID + '-fakecx') && t.includes('有未提交改动')) && plan.removes.some((t) => t.includes('race-' + raceID + '-fakecd')), `${width}px 确认框精确列出将删除的两个败者工作树，并标出有未提交改动的那个`);
    ok(!plan.removes.some((t) => t.includes('/fakecc')), `${width}px 胜者的工作树不在删除列表里`);
    ok(plan.merge === false && plan.note.includes('不合并'), `${width}px 合并复选框默认关闭，并明说不合并`);
    ok(plan.text.includes('所有分支都保留'), `${width}px 确认框说明分支全部保留`);
    await shot(page, `04-${width}-pick-confirm`);
    await ev(`[...document.querySelectorAll('.dialog.race-pick-dialog footer button')].find((b) => b.textContent === '取消').click()`);
    await sleep(250);
    await closeDialog();
  }
  // Cancelling the confirmation changed nothing on disk.
  ok(view.members.every((m) => fs.existsSync(m.path)), '取消确认框后三个工作树都在');

  // ---- pick: first refused (fakecx is dirty), then accepted ----
  await setWidth(1280, 900);
  await click('.team-race .team-compare');
  await until(`document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length === 3`, '重新打开对比弹层');
  await pickRow('fakecc', '确认对话框');
  expectedRefusals = 1;
  await click('.race-pick-dialog footer .btn.primary');
  await until(`document.querySelector('.race-pick-dialog .error-text')?.textContent.includes('未提交改动')`, '败者有未提交改动时选择被拒绝并在对话框里说明');
  ok(view.members.every((m) => fs.existsSync(m.path)) && !(await raceStatus(raceID)).winner, '被拒绝的选择没有删除任何工作树，也没有记录胜者');
  await shot(page, '05-1280-pick-refused');
  fs.rmSync(path.join(row('fakecx').path, 'scratch.txt'));
  await click('.race-pick-dialog footer .btn.primary');
  await until(`!document.querySelector('.dialog.race-pick-dialog')`, '清掉 scratch.txt 后选择成功，确认框关闭');
  await until(`document.querySelector('.race-status')?.textContent.includes('已选择 fakecc')`, '对比弹层显示已选择 fakecc');
  ok(await ev(`document.querySelector('.race-table tr.winner')?.dataset.member === 'fakecc'`), '胜者行高亮');
  ok(await ev(`[...document.querySelectorAll('.race-table button[aria-label^="选"]')].every((b) => b.disabled)`), '选定之后「选它」全部禁用');
  await shot(page, '06-1280-picked');

  // State on disk: loser worktrees removed, winner kept, every branch kept, main checkout untouched.
  ok(fs.existsSync(row('fakecc').path), '磁盘：胜者工作树保留');
  ok(!fs.existsSync(row('fakecx').path) && !fs.existsSync(row('fakecd').path), '磁盘：两个败者工作树已删除');
  const branches = git(repo, 'for-each-ref', '--format=%(refname:short)', `refs/heads/race/${raceID}/`).split('\n').filter(Boolean).sort();
  ok(branches.join(',') === ['fakecc', 'fakecd', 'fakecx'].map((n) => `race/${raceID}/${n}`).join(','), '磁盘：三个分支全部保留');
  ok(git(repo, 'rev-parse', 'HEAD') === baseCommit && git(repo, 'status', '--porcelain') === '' && git(repo, 'rev-parse', '--abbrev-ref', 'HEAD') === 'main', '磁盘：没勾选合并时，用户仓库的检出没有被动过');
  ok(git(repo, 'worktree', 'list', '--porcelain').split('\n').filter((l) => l.startsWith('worktree ')).length === 2, '磁盘：git worktree 只剩主检出和胜者');

  // ---- FT56-05: a loser's changes to the winner, after its worktree is gone ----
  await until(`document.querySelector('.race-table tr[data-member="fakecd"] button[aria-label^="把 fakecd"]')`, '败者行有「参考…」');
  await ev(`document.querySelector('.race-table tr[data-member="fakecd"] button[aria-label^="把 fakecd"]').click()`);
  await until(`document.querySelector('.dialog.race-share-dialog .race-share-files li')`, '「参考…」弹窗读出败者分支的改动');
  ok(await ev(`document.getElementById('race-share-to').value === 'fakecc'`), '已选胜者时默认发给胜者');
  await fill('#race-share-paths', '*.md');
  await until(`document.querySelector('.race-share-note').textContent.includes('没有改动')`, '范围里没有改动时预览这样说');
  await fill('#race-share-paths', 'cd.txt');
  await until(`(() => { const li = [...document.querySelectorAll('.race-share-files li')].map((x) => x.textContent); return li.length === 1 && li[0] === 'cd.txt' && document.querySelector('.race-share-note').textContent.includes('原样附上'); })()`, '按路径筛选后只剩 cd.txt，diff 原样附上');
  await shot(page, '06b-1280-share-preview');
  const ccTask = row('fakecc').task;
  await click('.race-share-dialog footer .btn.primary');
  await until(`!document.querySelector('.dialog.race-share-dialog')`, '发送后弹窗关闭');
  const sent = (await api('GET', '/api/tasks?ws=' + encodeURIComponent(ws.id))).tasks.find((x) => x.prev === ccTask);
  ok(!!sent, '胜者多了一轮 task send（prev 是它的任务）');
  const prompt = fs.readFileSync(path.join(base, 'state', 'loom', 'tasks', sent.id, 'prompt.md'), 'utf8');
  ok(prompt.includes('只作参考') && prompt.includes('race/' + raceID + '/fakecd') && prompt.includes('+++ b/cd.txt') && !prompt.includes('cc.txt'), '发出的是败者分支里 cd.txt 的 diff，带「只作参考」说明（败者工作树已删，引用来自保留的分支）');
  for (let i = 0; i < 100 && !(await api('GET', '/api/tasks?ws=' + encodeURIComponent(ws.id))).tasks.find((x) => x.id === sent.id && x.state === 'done'); i++) await sleep(150);
  await closeDialog();

  // ---- second race from the palette (two CLIs, no check), picked with 合并 ticked ----
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板再次打开');
  await type('同题对比');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('同题对比…'))`, '面板里有「同题对比…」');
  await key('Enter');
  await until(`document.querySelector('.dialog.race-start-dialog #race-prompt')`, '同题对比对话框（第二次）');
  // FT43-03: the level of the last race is preselected and says so.
  const lastNote = `!document.querySelector('.race-start-dialog .autonomy-last').hidden`;
  ok(await ev(`document.querySelector('#race-autonomy').value === 'full' && ${lastNote}`), '第二次打开预选上次的权限级别，写「上次选的」');
  await ev(`(() => { const s = document.querySelector('#race-autonomy'); s.value = 'workspace-shell'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  ok(await ev(`!(${lastNote})`), '改选其它档位后「上次选的」消失');
  // FT43-02: the first race's check command is offered for this repo, not filled in.
  ok(await ev(`(() => { const c = document.querySelector('.race-start-dialog .recent-chips[aria-label="最近用过的检查命令"]'); return !c.hidden && [...c.querySelectorAll('button')].map((b) => b.textContent).join('|') === ${JSON.stringify(CHECK)} && document.getElementById('race-check').value === ''; })()`), '第二次：检查命令框下有「最近：上次的命令」，不自动填');
  await ev(`document.querySelector('.race-start-dialog .recent-chips[aria-label="最近用过的检查命令"] button').click()`);
  ok(await ev(`document.getElementById('race-check').value === ${JSON.stringify(CHECK)}`), '点「最近」里的命令填入检查命令');
  await fill('#race-check', '');
  await fill('#race-prompt', '实现订单导出');
  await tick('FakeCC');
  await tick('FakeCD');
  await click('.race-start-dialog footer .btn.primary');
  await until(`document.querySelector('.dialog.race-dialog .race-table tbody tr')`, '第二个比较的对比弹层');
  const raceID2 = (await ev(`document.querySelector('.dialog.race-dialog h2').textContent`)).replace('同题对比', '').trim();
  ok(raceID2 !== raceID, `第二个比较 ${raceID2}`);
  for (let i = 0; i < 200; i++) {
    view = await raceStatus(raceID2);
    if (view.settled) break;
    await sleep(150);
  }
  ok(view.settled && view.members.length === 2 && view.members.every((m) => m.check.state === 'none'), '第二个比较（两个成员、没设检查）结束，检查列是「未设置检查」');
  await until(`document.querySelector('.race-table tr[data-member="fakecc"]')?.textContent.includes('未设置检查')`, '对比弹层显示「未设置检查」');
  await closeDialog();
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板第三次打开');
  await type('同题对比');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('同题对比…'))`, '面板里有「同题对比…」');
  await key('Enter');
  await until(`[...document.querySelectorAll('.race-recent button')].find((b) => b.textContent === ${JSON.stringify(raceID2)})`, '对话框里的「最近」列出第二个比较');
  await ev(`[...document.querySelectorAll('.race-recent button')].find((b) => b.textContent === ${JSON.stringify(raceID2)}).click()`);
  await until(`document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length === 2`, '从「最近」重新打开对比');
  await pickRow('fakecd', '第二个比较的确认对话框');
  await ev(`(() => { const c = document.querySelector('#race-merge'); c.checked = true; c.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  ok((await ev(`document.querySelector('.race-merge-note').textContent`)).includes('会合并到 main'), '勾选后确认框明说会合并到 main');
  await shot(page, '07-1280-pick-with-merge');
  await click('.race-pick-dialog footer .btn.primary');
  await until(`document.querySelector('.race-status')?.textContent.includes('已合并到 main')`, '对比弹层显示已合并到 main');
  const parents = git(repo, 'log', '-1', '--format=%P').split(' ');
  ok(parents.length === 2 && fs.existsSync(path.join(repo, 'cd.txt')) && !fs.existsSync(path.join(repo, 'cc.txt')), '磁盘：main 上多了一个 --no-ff 合并提交，只带进胜者 fakecd 的文件');
  ok(git(repo, 'status', '--porcelain') === '' && !fs.existsSync(view.members.find((m) => m.name === 'fakecc').path) && fs.existsSync(view.members.find((m) => m.name === 'fakecd').path), '磁盘：主检出干净；败者工作树删除，胜者保留');
  await closeDialog();

  // ---- third race: a loser holds files matched by .gitignore ----
  // The project must be clean and have the ignore rule before the members
  // branch; otherwise the rule would not exist in their checkouts.
  fs.writeFileSync(path.join(repo, '.gitignore'), '.env.local\n');
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'ignore local env');
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板第四次打开');
  await type('同题对比');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('同题对比…'))`, '面板里有「同题对比…」');
  await key('Enter');
  await until(`document.querySelector('.dialog.race-start-dialog #race-prompt')`, '同题对比对话框（第三次）');
  ok(await ev(`document.querySelector('#race-autonomy').value === 'workspace-shell' && ${lastNote}`), '第三次打开预选第二次启动时选的「改文件 + 跑命令」');
  await fill('#race-prompt', '实现订单导出');
  await tick('FakeCC');
  await tick('FakeCD');
  await click('.race-start-dialog footer .btn.primary');
  await until(`document.querySelector('.dialog.race-dialog .race-table tbody tr')`, '第三个比较的对比弹层');
  const raceID3 = (await ev(`document.querySelector('.dialog.race-dialog h2').textContent`)).replace('同题对比', '').trim();
  for (let i = 0; i < 200; i++) {
    view = await raceStatus(raceID3);
    if (view.settled) break;
    await sleep(150);
  }
  ok(view.settled && view.members.length === 2, `第三个比较 ${raceID3} 结束`);
  const winner3 = view.members.find((m) => m.name === 'fakecc');
  const loser3 = view.members.find((m) => m.name === 'fakecd');
  fs.writeFileSync(path.join(loser3.path, '.env.local'), 'secret\n');

  await pickRow('fakecc', '第三个比较的确认对话框');
  expectedRefusals = 2; // the refused attempt, then the forced retry
  await click('.race-pick-dialog footer .btn.primary');
  await until(`document.querySelector('.dialog.race-ignored-dialog')`, '败者工作树含忽略文件时打开第二次确认');
  const ignoredText = await ev(`document.querySelector('.dialog.race-ignored-dialog').textContent`);
  ok(ignoredText.includes('败者工作树 fakecd') && ignoredText.includes('被 .gitignore 忽略的文件') && ignoredText.includes('.env.local') && ignoredText.includes('删除后无法恢复'), '第二次确认逐条写明哪个败者、几个忽略文件、删除后无法恢复');
  ok(!(await raceStatus(raceID3)).winner && fs.existsSync(loser3.path), '第一次被拒：没有记录胜者，工作树和忽略文件都在');
  await shot(page, '08-1280-ignored-confirm');

  await ev(`[...document.querySelectorAll('.dialog.race-ignored-dialog footer button')].find((b) => b.textContent === '取消').click()`);
  await until(`!document.querySelector('.dialog.race-ignored-dialog')`, '取消第二次确认');
  await until(`document.querySelector('.race-pick-dialog .race-pick-note')?.textContent.includes('没有记录胜者')`, '取消后提示工作树保留、什么都没有改');
  ok(!(await raceStatus(raceID3)).winner && fs.existsSync(path.join(loser3.path, '.env.local')), '取消后工作树和忽略文件都保留');

  await click('.race-pick-dialog footer .btn.primary');
  await until(`document.querySelector('.dialog.race-ignored-dialog')`, '再次打开忽略文件确认');
  await ev(`[...document.querySelectorAll('.dialog.race-ignored-dialog footer button')].find((b) => b.textContent === '删除并选定').click()`);
  await until(`!document.querySelector('.dialog.race-pick-dialog') && !document.querySelector('.dialog.race-ignored-dialog')`, '确认后带 force 重试成功，两个对话框关闭');
  await until(`document.querySelector('.race-status')?.textContent.includes('已选择 fakecc')`, '对比弹层显示已选择 fakecc');
  ok(!fs.existsSync(loser3.path) && fs.existsSync(winner3.path), '磁盘：确认后删除含忽略文件的败者工作树，胜者保留');
  const branches3 = git(repo, 'for-each-ref', '--format=%(refname:short)', `refs/heads/race/${raceID3}/`).split('\n').filter(Boolean);
  ok(branches3.length === 2, '磁盘：含忽略文件的工作树删除后，分支仍然全部保留');
  await shot(page, '09-1280-ignored-picked');
  await closeDialog();

  // ---- FT56-01: the same role N times, from a chosen base ----
  git(repo, 'branch', 'integrate/next', 'HEAD~1');
  const nextCommit = git(repo, 'rev-parse', 'integrate/next');
  await api('PUT', '/api/roles', { roles: [{ name: 'coder', cli: 'FakeCC', autonomy: 'workspace', desc: '写代码' }] });
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板第五次打开');
  await type('同题对比');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('同题对比…'))`, '面板里有「同题对比…」');
  await key('Enter');
  await until(`document.querySelector('.dialog.race-start-dialog #race-prompt')`, '同题对比对话框（第五次）');
  ok(await ev(`document.querySelector('.race-role').hidden && !document.querySelector('.race-clis').closest('.form-row').hidden`), '默认是「不同 CLI 各一份」，角色行隐藏');
  ok(await ev(`document.querySelector('.race-start-dialog .recent-chips[aria-label="最近用过的基线"]').hidden && document.getElementById('race-base').value === ''`), '基线默认空（现状），没用过时不显示「最近」');
  const startLevel = await ev(`document.getElementById('race-autonomy').value`);
  const noteOf = `!document.querySelector('.race-start-dialog .autonomy-last').hidden`;
  const roleMode = async () => {
    await ev(`(() => { const r = document.querySelector('.race-modes input[value=role]'); r.click(); })()`);
    await until(`[...document.querySelectorAll('#race-role option')].map((o) => o.value).join() === 'coder'`, '角色下拉来自团队角色表');
  };
  await roleMode();
  ok(await ev(`!document.querySelector('.race-role').hidden && document.querySelector('.race-clis').closest('.form-row').hidden && document.getElementById('race-autonomy').value === 'workspace' && ${startLevel === 'workspace' ? 'true' : `!(${noteOf})`}`), '切到「同一个角色跑 N 份」：显示角色和份数，权限级别取角色的，「上次选的」随之消失');
  // FT43-03 × FT56-01: back to one member per CLI is back to the starting
  // (remembered) level, said again.
  await ev(`document.querySelector('.race-modes input[value=clis]').click()`);
  ok(await ev(`document.getElementById('race-autonomy').value === ${JSON.stringify(startLevel)} && ${startLevel === 'workspace' ? 'true' : noteOf}`), `切回「不同 CLI 各一份」回到起始的权限级别（${startLevel}），写「上次选的」`);
  await roleMode();
  ok(await ev(`(() => { const d = document.querySelector('.race-start-dialog').getBoundingClientRect(); return [...document.querySelectorAll('.race-start-dialog input, .race-start-dialog select, .race-start-dialog .recent-chips button')].filter((e) => e.offsetParent).every((e) => e.getBoundingClientRect().right <= d.right); })()`), '长的「最近」检查命令不把权限级别挤出对话框');
  await shot(page, '11-1280-start-role');
  await fill('#race-prompt', '实现订单导出');
  await fill('#race-count', '6');
  await click('.race-start-dialog footer .btn.primary');
  await until(`document.querySelector('.race-start-dialog .error-text')?.textContent.includes('2–5')`, '份数超出 2–5 时对话框里拒绝');
  await fill('#race-count', '2');
  await fill('#race-base', 'integrate/next');
  // FT135-03: the start is slow, the user picks 「后台继续」 and goes back to
  // typing. Finishing later must not pop the comparison over the screen: one
  // toast with 「打开对比」 instead.
  await ev(`(() => { const f = window.fetch; window.__raceFetch = f; window.fetch = async (u, o) => { const r = f(u, o); if (String(u).endsWith('/api/tasks/race') && o?.method === 'POST') await new Promise((ok) => setTimeout(ok, 1500)); return r; }; })()`);
  await click('.race-start-dialog footer .btn.primary');
  await until(`document.querySelector('.race-start-dialog .dlg-close')?.textContent === '后台继续'`, '启动慢时 × 变成「后台继续」');
  await click('.race-start-dialog .dlg-close');
  await until(`!document.querySelector('.dialog')`, '「后台继续」关掉对话框');
  const lateToast = `[...document.querySelectorAll('.toast.has-action')].find((t) => t.textContent.includes('已启动同题对比'))`;
  await until(lateToast, '后台启动完成后出现「已启动同题对比」提示');
  await sleep(500);
  ok(await ev(`!document.querySelector('.dialog') && !document.activeElement?.closest('.dialog')`), '后台启动完成时不弹对比对话框，焦点不被抢走');
  const late = await ev(`(() => { const t = ${lateToast}; return { text: t.querySelector('.toast-text').textContent, button: t.querySelector('.toast-action').textContent, same: document.querySelectorAll('.toast').length }; })()`);
  ok(/^已启动同题对比 race-\d{4}-\d{6}：2 个成员$/.test(late.text) && late.button === '打开对比', `提示「${late.text}」带「打开对比」`);
  const startToasts = await ev(`[...document.querySelectorAll('.toast')].filter((t) => t.textContent.includes('已启动同题对比')).map((t) => t.className + '|' + t.textContent)`);
  ok(startToasts.filter((t) => t.includes(late.text)).length === 1, '这次启动只有一条提示：' + JSON.stringify(startToasts));
  await shot(page, '12-1280-late-start-toast');
  await ev(`window.fetch = window.__raceFetch`);
  await ev(`${lateToast}.querySelector('.toast-action').click()`);
  await until(`document.querySelector('.dialog.race-dialog .race-table tbody tr')`, '点「打开对比」打开角色比较的对比弹层');
  const raceID4 = (await ev(`document.querySelector('.dialog.race-dialog h2').textContent`)).replace('同题对比', '').trim();
  ok(late.text.includes(raceID4), '「打开对比」打开的就是提示里的那个比较');
  const v4 = await raceStatus(raceID4);
  ok(v4.members.map((m) => m.name).join() === 'coder-1,coder-2' && v4.members.every((m) => m.role === 'coder' && m.cli === 'FakeCC'), '两个成员都是 coder 角色（coder-1、coder-2）');
  ok(v4.base === 'integrate/next' && v4.baseCommit === nextCommit, `基线用填的 integrate/next（${nextCommit.slice(0, 8)}），不是当前分支`);
  await closeDialog();
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板第六次打开');
  await type('同题对比');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('同题对比…'))`, '面板里有「同题对比…」');
  await key('Enter');
  await until(`document.querySelector('.dialog.race-start-dialog #race-prompt')`, '同题对比对话框（第六次）');
  ok(await ev(`(() => { const c = document.querySelector('.race-start-dialog .recent-chips[aria-label="最近用过的基线"]'); return !c.hidden && c.querySelector('button').textContent === 'integrate/next' && document.getElementById('race-base').value === ''; })()`), '再次打开：基线下有「最近：integrate/next」（与新建任务共用），不自动填');
  await closeDialog();
  for (let i = 0; i < 200 && !(await raceStatus(raceID4)).settled; i++) await sleep(150);
  // FT56-03: the off-machine summary links ?ws=…&race=<id>; the page opens that comparison after boot.
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}&ws=${encodeURIComponent(ws.id)}&race=${raceID4}` });
  await until(`document.querySelector('.dialog.race-dialog h2')?.textContent === ${JSON.stringify('同题对比 ' + raceID4)} && document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length === 2`, '外发链接 ?race= 打开该对比');
  ok(true, '通知外发的链接 ?ws=&race= 在页面启动后打开对应的对比弹层');
  await closeDialog();
  await ev(`__loom.agents.openAgentSession(${JSON.stringify(runID)})`);
  await until(`document.querySelector('.asp-title-row')`, '团队卡片重新打开');


  const confirmCmd = 'printf confirmed > confirmed.txt';
  await api('PUT', '/api/worktree-setup', { repo, check: confirmCmd });
  const plain = spawnSync(loomd, ['task', 'start', '--cli', 'FakeCD', '--autonomy', 'workspace', '-w', repo, '改文档'], { env: { ...env, LOOM_RUN_ID: runID }, encoding: 'utf8', timeout: 60000 });
  const plainID = (plain.stdout || '').trim().split(/\s+/)[0];
  ok(plain.status === 0 && !!plainID, `只改文件档的任务 ${plainID} 已派出`);
  ok(run('task', 'wait', plainID, '--timeout', '30').status === 0, 'task wait 不等未复核的默认命令就返回');
  await click('.team-layout-switch [data-layout="list"]');
  await until(`document.querySelector('.team-history-toggle')`, '含有历史的团队列表');
  if (await ev(`document.querySelector('.team-history-toggle').getAttribute('aria-expanded') === 'false'`)) await click('.team-history-toggle');
  const plainRow = '.team-task[data-key="member:task:' + plainID + '"]';
  await until(`document.querySelector(${JSON.stringify(plainRow)})`, '默认复核任务进入列表');
  await click(plainRow);
  const plainCard = `document.querySelector('.task-card[aria-label="任务 ${plainID} 的状态与汇报"]')`;
  const badge = async () => { await ev(`${paneExpr}.load()`); await sleep(250); return ev(`${plainCard}?.querySelector('.tc-check')?.textContent || ''`); };
  let text = '';
  for (let i = 0; i < 60 && !text.startsWith('未复核'); i++) text = await badge();
  ok(text === '未复核（这一档不允许执行命令）' && !fs.existsSync(path.join(repo, 'confirmed.txt')), '卡片显示「未复核（这一档不允许执行命令）」，默认命令没有自己跑');
  await ev(`${plainCard}.querySelector('.tc-check').click()`);
  const dialog = await until(`(() => { const d = document.querySelector('.dialog .tc-confirm'); return d && { cmd: d.querySelector('pre').textContent, text: d.textContent }; })()`, '点「未复核」打开确认框');
  ok(dialog.cmd === confirmCmd && dialog.text.includes('以你的身份') && dialog.text.includes(repo), '确认框写明要运行的命令、目录和「以你的身份」');
  await shot(page, '10-1280-confirm-check');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '运行复核').click()`);
  for (let i = 0; i < 60 && text !== 'Argo 复核：通过'; i++) text = await badge();
  ok(text === 'Argo 复核：通过' && fs.readFileSync(path.join(repo, 'confirmed.txt'), 'utf8') === 'confirmed', '确认后以用户身份运行一次，卡片变成「Argo 复核：通过」');

  ok(errors.length === 0, '页面无异常/console error/log error' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close();
  const residual = await stopOwned(recordOwned(env), env);
  if (residual.length) throw new Error('private fixture processes remain: ' + residual.join(', '));
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('agent race UI acceptance passed');
