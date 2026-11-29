#!/usr/bin/env node
// End-to-end check of v1.40 「Agent 计划进度」 against a real loomd + ptyd and a
// fake Claude CLI that writes its transcript step by step (no real model):
//   - the plan chip goes 0/3 → 1/3 → 3/3 on the sidebar row, the agent tab and
//     the team members, and turns into the done state at 3/3
//   - hovering or clicking a chip opens the popover: done ✓ dimmed, the current
//     step highlighted, pending normal; Esc / outside click close it
//   - a plan survives a compaction and the agent's exit; a subagent's plan is
//     its own and never the lead's
//   - FT101-01: a WebSearch result with searchCount 0 is marked 「没有真正搜索」
//     on the activity line and counted in the session view; after 3 in a row the ＋ menu
//     says the profile's web search is not working, unless the user turned
//     the hint off
//   - FT35-01, same pane head and drawer: the Agent's env-test-cli calls show
//     「PPE 〈env〉 · 约剩 N 分」 (warning colour under 15 minutes while its press
//     runs), the drawer lists the environment with a copyable query command,
//     and after the Agent exits it lists 「可能还开着的 PPE 环境」
// Screenshots (sidebar+tab, popover from the row and from the tab, team members)
// at 1280 and 900 px width, and the activity-line comparison, go to --shots.
//
//   node web/dev/e2e-agent-plan.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-agent-plan');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-agent-plan-'));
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

// The fake Claude: opens its transcript where Claude Code would (named by the
// --session-id loomd passes) and appends whatever files the test drops into its
// control directory, in name order. main-*.jsonl go to the session itself,
// sub-*.jsonl to a subagent's transcript; an `exit` file ends it.
fs.writeFileSync(path.join(BIN, 'fakecc'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
sid=""
while [ $# -gt 0 ]; do [ "$1" = "--session-id" ] && sid="$2"; shift; done
[ -n "$sid" ] || exit 0
proj=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
dir="$HOME/.claude/projects/$proj"
mkdir -p "$dir/$sid/subagents"
ctl="$HOME/ctl"
mkdir -p "$ctl"
: > "$dir/$sid.jsonl"
echo "fake claude session=$sid"
while :; do
  for f in "$ctl"/main-*.jsonl; do [ -f "$f" ] && cat "$f" >> "$dir/$sid.jsonl" && rm -f "$f"; done
  for f in "$ctl"/sub-*.jsonl; do [ -f "$f" ] && cat "$f" >> "$dir/$sid/subagents/agent-a1.jsonl" && rm -f "$f"; done
  [ -f "$ctl/exit" ] && exit 0
  sleep 0.2
done
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake', engine: 'claude', command: 'fakecc' }] }), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

// ---- transcript records, written from the structure of Claude's native format ----
let seq = 0;
const stamp = () => new Date(Date.now() + seq++ * 5).toISOString();
const rec = (type, message, extra = {}) => JSON.stringify({ type, timestamp: stamp(), uuid: `u-${seq}`, message, ...extra });
const prompt = (text) => rec('user', { role: 'user', content: text });
const todoWrite = (todos, extra) => rec('assistant', { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id: `todo-${seq}`, name: 'TodoWrite', input: { todos: todos.map(([content, status]) => ({ content, status, activeForm: `正在${content}` })) } }] }, extra);
const compact = () => rec('system', undefined, { subtype: 'compact_boundary' });
// Claude Code 2.1.289's WebSearch call and its result when the routed model
// ran no search (the real record shape, see websearch_check-report.md).
const webSearch = (query) => {
  const id = `call_${seq}`;
  return [rec('assistant', { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id, name: 'WebSearch', input: { query } }] }),
    rec('user', { role: 'user', content: [{ tool_use_id: id, type: 'tool_result', content: `Web search results for query: "${query}"` }] },
      { toolUseResult: { query, results: ["I'll search for information on this."], durationSeconds: 2.65, searchCount: 0 } })];
};
const bash = (id, command) => rec('assistant', { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id, name: 'Bash', input: { command } }] });
const bashResult = (id, text) => rec('user', { role: 'user', content: [{ type: 'tool_result', tool_use_id: id, content: text }] });
// env-test-cli's own timestamps: plain UTC "YYYY-MM-DD HH:MM:SS".
const envtoolTime = (ms) => new Date(ms).toISOString().slice(0, 19).replace('T', ' ');
const ctl = path.join(HOME, 'ctl');
let drops = 0;
const drop = (prefix, ...lines) => {
  const name = `${prefix}-${String(++drops).padStart(3, '0')}.jsonl`;
  fs.mkdirSync(ctl, { recursive: true });
  fs.writeFileSync(path.join(ctl, name + '.tmp'), lines.join('\n') + '\n');
  fs.renameSync(path.join(ctl, name + '.tmp'), path.join(ctl, name));
};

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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'plan', [proj]);
  // A second workspace exists before the page loads, so keyboard/programmatic
  // navigation is a real switch (the page knows both workspaces).
  const ws2 = await api('POST', '/api/workspaces', { projectId: ws.projectId, name: 'other' });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  const size = (w) => page.send('Emulation.setDeviceMetricsOverride', { width: w, height: 800, deviceScaleFactor: 1, mobile: false });
  await size(1280);
  async function until(js, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    const cards = await api('GET', `/api/agents?ws=${ws.id}`).then((l) => l.map((a) => ({ run: a.run, state: a.state, plan: a.plan && `${a.plan.done}/${a.plan.total}`, activity: a.activity }))).catch((e) => e.message);
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}；服务端卡片：${JSON.stringify(cards)}；页面 chip：${JSON.stringify(await ev(`[...document.querySelectorAll('.plan-chip')].map((c) => c.dataset.progress)`).catch(() => null))}）`);
  }
  let step = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  };
  const move = async (x, y) => { await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y, button: 'none' }); await sleep(120); };
  const click = async (x, y) => {
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount: 1 });
    await sleep(150);
  };
  const center = (sel) => ev(`(() => { const e = document.querySelector(${JSON.stringify(sel)}); if (!e) return null; const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  const chipText = (sel) => ev(`document.querySelector(${JSON.stringify(sel)} + ' .plan-chip')?.dataset.progress ?? null`);
  const ROW = '.t-row.agent-row';
  const TAB = '.tab';
  const popItems = () => ev(`[...document.querySelectorAll('.plan-pop .pp-item')].map((i) => ({ cls: i.className.replace('pp-item ', ''), mark: i.querySelector('.pp-mark').textContent, text: i.querySelector('.pp-text').textContent, op: +getComputedStyle(i).opacity, bg: getComputedStyle(i).backgroundColor, weight: getComputedStyle(i).fontWeight }))`);
  const closePop = async () => { await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 }); await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 }); await sleep(100); };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到测试工作区');

  console.log('1. 没有计划时没有 chip');
  const term = await ev(`(async () => { const t = await __loom.term.newAgent('Fake', ${JSON.stringify(proj)}); return { id: t.id }; })()`);
  const runId = (await api('GET', `/api/terminals/${term.id}`)).agent.run;
  await until(`!!document.querySelector(${JSON.stringify(ROW)})`, '侧栏出现 Agent 行');
  drop('main', prompt('把登录页改成三步流程'));
  await until(`(async () => (await (await fetch('/api/agents?ws=${ws.id}', { headers: ${JSON.stringify(AUTH)} })).json())[0]?.state === 'working')()`, 'Agent 进入 working');
  ok(await ev(`document.querySelectorAll('.plan-chip').length`) === 0, '没有计划：侧栏、标签页都没有 chip');
  const bare = (await api('GET', `/api/agents?ws=${ws.id}`))[0];
  ok(!('plan' in bare), '没有计划：卡片没有 plan 字段');

  console.log('2. 计划 0/3 → 1/3 → 3/3');
  drop('main', todoWrite([['梳理现有流程', 'pending'], ['实现三步表单', 'pending'], ['补测试', 'pending']]));
  await until(`document.querySelector(${JSON.stringify(ROW + ' .plan-chip')})?.dataset.progress === '0/3'`, '侧栏 chip 0/3');
  ok(await chipText(TAB) === '0/3', '标签页 chip 0/3');
  const card0 = (await api('GET', `/api/agents?ws=${ws.id}`))[0];
  ok(card0.plan.done === 0 && card0.plan.total === 3 && card0.plan.items.length === 3 && card0.plan.items.every((i) => i.status === 'pending') && !!card0.plan.updated, `API 卡片 plan：${JSON.stringify(card0.plan).slice(0, 120)}…`);
  drop('main', todoWrite([['梳理现有流程', 'completed'], ['实现三步表单', 'in_progress'], ['补测试', 'pending']]));
  await until(`document.querySelector(${JSON.stringify(ROW + ' .plan-chip')})?.dataset.progress === '1/3'`, '侧栏 chip 1/3');
  ok(await chipText(TAB) === '1/3', '标签页 chip 1/3');
  ok(await ev(`!document.querySelector(${JSON.stringify(ROW + ' .plan-chip')}).classList.contains('done')`), '1/3 不是完成态');
  // UN-L, against loomd's real card: the row names the plan, and the keyboard entry opens it with the focus inside.
  ok(await ev(`document.querySelector(${JSON.stringify(ROW)}).getAttribute('aria-label').includes('计划 1/3，当前：实现三步表单')`), '侧栏行的名字带真实计划进度');
  ok(await ev(`window.loom.command('showAgentPlan')`) === true && await ev(`document.activeElement === document.querySelector('.plan-pop')`), 'showAgentPlan 打开计划弹层，焦点在弹层');
  await ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.plan-pop')`, 'Esc 关闭');
  await shot('1280-sidebar-and-tab-1of3');

  console.log('3. 悬停打开 popover：已完成淡化 ✓，当前步骤高亮，未开始正常');
  let c = await center(ROW + ' .plan-chip');
  await move(c.x, c.y);
  await until(`!!document.querySelector('.plan-pop')`, '悬停后 popover 出现', 3000);
  let items = await popItems();
  ok(items.length === 3 && items[0].cls === 'done' && items[0].mark === '✓' && items[0].op < 0.8, `已完成：淡化并带 ✓ （${JSON.stringify(items[0])}）`);
  ok(items[1].cls === 'in-progress' && items[1].mark === '▸' && items[1].weight >= 600 && items[1].bg !== 'rgba(0, 0, 0, 0)', `当前步骤：高亮（${JSON.stringify(items[1])}）`);
  ok(items[2].cls === 'pending' && items[2].op === 1 && items[2].mark === '', '未开始：正常显示');
  ok(items.map((i) => i.text).join('|') === '梳理现有流程|实现三步表单|补测试', '步骤文本与顺序正确');
  await shot('1280-popover-from-row');
  await move(700, 400);
  await until(`!document.querySelector('.plan-pop')`, '鼠标移开后 popover 关闭', 3000);

  console.log('4. 点击固定 popover；Esc 关闭；标签页 chip 同样可用，popover 不跳到侧栏');
  c = await center(TAB + ' .plan-chip');
  await click(c.x, c.y);
  await until(`!!document.querySelector('.plan-pop')`, '点击标签页 chip 打开 popover');
  const near = await ev(`(() => { const p = document.querySelector('.plan-pop').getBoundingClientRect(), t = document.querySelector(${JSON.stringify(TAB + ' .plan-chip')}).getBoundingClientRect(); return Math.abs(p.top - t.bottom) < 12 && p.left < t.right + 4; })()`);
  ok(near, 'popover 贴着标签页 chip 出现');
  await move(700, 500);
  await sleep(500);
  ok(await ev(`!!document.querySelector('.plan-pop')`), '点击固定后鼠标移开不关闭');
  await shot('1280-popover-from-tab');
  await closePop();
  ok(await ev(`!document.querySelector('.plan-pop')`), 'Esc 关闭 popover');
  await click(c.x, c.y);
  await until(`!!document.querySelector('.plan-pop')`, '再次点击打开');
  await click(700, 500);
  ok(await ev(`!document.querySelector('.plan-pop')`), '点击外部关闭 popover');

  console.log('5. 打开 popover 后计划更新，popover 跟着刷新；压缩后计划保留');
  c = await center(ROW + ' .plan-chip');
  await click(c.x, c.y);
  await until(`document.querySelectorAll('.plan-pop .pp-item').length === 3`, 'popover 打开');
  drop('main', compact(), prompt('继续'));
  await sleep(1500);
  ok(await chipText(ROW) === '1/3', '压缩后计划仍是 1/3（直到新计划覆盖）');
  drop('main', todoWrite([['梳理现有流程', 'completed'], ['实现三步表单', 'completed'], ['补测试', 'completed']]));
  await until(`document.querySelector(${JSON.stringify(ROW + ' .plan-chip')})?.dataset.progress === '3/3'`, '侧栏 chip 3/3');
  ok(await ev(`document.querySelector(${JSON.stringify(ROW + ' .plan-chip')}).classList.contains('done')`), '3/3：chip 变成完成态');
  ok(await chipText(TAB) === '3/3', '标签页 chip 3/3');
  await until(`document.querySelectorAll('.plan-pop .pp-item.done').length === 3`, '打开着的 popover 跟随计划刷新');
  ok(await ev(`document.querySelector('.plan-pop .pp-count').textContent.includes('全部完成')`), 'popover 头部显示全部完成');
  await shot('1280-popover-all-done');
  await closePop();
  await shot('1280-sidebar-and-tab-3of3');

  console.log('6. 团队成员：主 Agent 与子 Agent 各有自己的计划');
  drop('sub', prompt('子任务'), todoWrite([['读代码', 'completed'], ['写报告', 'in_progress']]));
  drop('main', todoWrite([['梳理现有流程', 'completed'], ['实现三步表单', 'in_progress'], ['补测试', 'pending'], ['收尾', 'pending']]));
  await until(`document.querySelector(${JSON.stringify(ROW + ' .plan-chip')})?.dataset.progress === '1/4'`, '主 Agent 计划更新为 1/4');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runId)})`);
  await until(`document.querySelectorAll('.agent-session-pane .agent-list .list-row .plan-chip').length === 2`, '成员列表里主 Agent 与子 Agent 都有 chip', 20000);
  const rows = await ev(`[...document.querySelectorAll('.agent-session-pane .agent-list .list-row')].map((r) => r.querySelector('.plan-chip')?.dataset.progress)`);
  ok(rows.join(',') === '1/4,1/2', `主 Agent 1/4，子 Agent 1/2，互不相加（${rows.join(',')}）`);
  const lead = (await api('GET', `/api/agents?ws=${ws.id}`))[0];
  ok(lead.plan.total === 4 && lead.members.length === 1 && lead.members[0].plan.total === 2, '卡片：主计划 4 步；子 Agent 的计划在 members[0].plan，不并入主计划');
  ok(await ev(`document.querySelector('.agent-session-pane .dr-step')?.textContent.includes('实现三步表单')`), '会话页补充显示当前步骤，活动行保留');
  await move(700, 600);
  await until(`!document.querySelector('.plan-pop')`, '鼠标移开后没有悬停 popover');
  await shot('1280-team-members');
  c = await center('.agent-session-pane .agent-list .list-row:nth-of-type(2) .plan-chip');
  await click(c.x, c.y);
  await until(`document.querySelectorAll('.plan-pop .pp-item').length === 2`, '成员 chip 的 popover 只列出子 Agent 的 2 步');
  ok((await popItems()).map((i) => i.text).join('|') === '读代码|写报告', '成员 popover 内容是子 Agent 自己的计划');
  await shot('1280-team-member-popover');
  await closePop();
  // Activity line: supplement (what ships) vs replace (simulated by rewriting the line).
  const activity = await ev(`document.querySelector('.agent-session-pane .dr-now')?.textContent || ''`);
  await ev(`(() => { const n = document.querySelector('.agent-session-pane .dr-now'); n.dataset.was = n.textContent; n.textContent = document.querySelector('.agent-session-pane .dr-step').textContent.replace('▸', ''); document.querySelector('.agent-session-pane .dr-step').remove(); })()`);
  await shot('1280-compare-replace-activity-line');
  console.log('  活动行原文：' + JSON.stringify(activity));

  console.log('6b. PPE 环境：窗格头倒数、压测中临近到期变警告色、抽屉列出并可复制查询命令（FT35-01）');
  const ENV = '271999';
  const queried = Date.now();
  drop('main', bash('dep', 'env-test-cli env deploy-env --platform omega --psm a.b --timeout 600 > /tmp/deploy.json'), bashResult('dep', ''),
    bash('life', `env-test-cli env remaining-lifetime --platform omega --env-id ${ENV}`),
    bashResult('life', JSON.stringify({ status: 'success', data: { env_id: ENV, expiration_time: envtoolTime(queried + 12 * 60_000 + 30_000), now: envtoolTime(queried), remaining_seconds: 750, is_expired: false } }, null, 2)),
    bash('press', `env-test-cli omega press --env-id ${ENV} --psm a.b --qps 200 --ttl 30 --report-polls 0`), bashResult('press', '{\n  "status": "success"\n}'));
  await ev(`__loom.term.focusTerminal(${JSON.stringify(term.id)})`);
  const HEAD = `.pane-term[data-term="${term.id}"] .pane-ppe`;
  await until(`(() => { const e = document.querySelector(${JSON.stringify(HEAD)}); return !!e && !e.hidden && e.checkVisibility(); })()`, '窗格头出现 PPE 倒数', 20000);
  const head = await ev(`(() => { const e = document.querySelector(${JSON.stringify(HEAD)}); return { text: e.textContent, title: e.title, warn: e.classList.contains('warn'), color: getComputedStyle(e).color, calm: (() => { e.classList.remove('warn'); const c = getComputedStyle(e).color; e.classList.add('warn'); return c; })() }; })()`);
  ok(/^PPE 271999 · 约剩 1[12] 分$/.test(head.text), `窗格头：${head.text}`);
  ok(head.title.includes('按 Agent 上次查询推算'), `悬停说明是本地推算：${head.title}`);
  ok(head.warn && head.color !== head.calm, `压测中且不到 15 分钟：警告色（${head.color}）`);
  await shot('1280-ppe-pane-head');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runId)})`);
  await until(`[...document.querySelectorAll('.agent-session-pane .ppe-row')].some((r) => r.textContent.includes('PPE ${ENV}'))`, '抽屉列出 PPE 环境', 20000);
  const row = await ev(`(() => { const s = [...document.querySelectorAll('.agent-session-pane .ppe-sec .sec')].map((x) => x.textContent); const r = document.querySelector('.agent-session-pane .ppe-row'); return { sec: s[0], text: r.querySelector('.sub').textContent }; })()`);
  ok(row.sec.startsWith('PPE 环境') && /约剩 1[12] 分（按 \d\d:\d\d 的查询推算） · 压测中/.test(row.text), `运行中：${row.sec} / ${row.text}`);
  await ev(`(() => { window.__copied = null; navigator.clipboard.writeText = async (t) => { window.__copied = t; }; document.querySelector('.agent-session-pane .ppe-copy').click(); })()`);
  await until(`window.__copied === 'env-test-cli env remaining-lifetime --platform omega --env-id ${ENV}'`, '复制的是只读查询命令');
  ok(true, '复制查询命令：env-test-cli env remaining-lifetime --platform omega --env-id ' + ENV);
  await shot('1280-ppe-drawer');

  console.log('7. 窄宽度 900');
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面重载就绪', 30000);
  await size(900);
  await until(`document.querySelector(${JSON.stringify(ROW + ' .plan-chip')})?.dataset.progress === '1/4'`, '900 宽度侧栏 chip', 20000);
  await shot('900-sidebar-and-tab');
  c = await center(ROW + ' .plan-chip');
  await click(c.x, c.y);
  await until(`!!document.querySelector('.plan-pop')`, '900 宽度 popover');
  const inView = await ev(`(() => { const b = document.querySelector('.plan-pop').getBoundingClientRect(); return b.left >= 0 && b.right <= innerWidth && b.top >= 0 && b.bottom <= innerHeight; })()`);
  ok(inView, '900 宽度 popover 完整落在窗口内');
  await shot('900-popover-from-row');
  await closePop();
  await ev(`__loom.term.focusTerminal(${JSON.stringify(term.id)})`);
  await until(`(() => { const b = document.querySelector('.tab[aria-selected="true"] .plan-chip')?.getBoundingClientRect(); return !!b && b.left >= 0 && b.right <= innerWidth; })()`, '900 宽度：当前 Agent 标签页的 chip 在窗口内');
  c = await center('.tab[aria-selected="true"] .plan-chip');
  await click(c.x, c.y);
  await until(`!!document.querySelector('.plan-pop')`, '900 宽度标签页 popover');
  await shot('900-popover-from-tab');
  await closePop();
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runId)})`);
  await until(`document.querySelectorAll('.agent-session-pane .agent-list .list-row .plan-chip').length === 2`, '900 宽度成员 chip', 20000);
  await shot('900-team-members');

  console.log('7b. WebSearch 没有真正搜索（FT101-01）');
  await size(1280);
  drop('main', ...webSearch('orca 最新版本'));
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runId)})`);
  await until(`document.querySelector('.agent-session-pane .dr-now')?.textContent === '搜索 orca 最新版本（没有真正搜索）'`, '会话信息的活动行标出没有真正搜索');
  await until(`document.querySelector('.agent-session-pane .dr-now.warn-text')?.textContent.includes('这一趟有 1 次搜索没执行（共 1 次 WebSearch）')`, '会话信息记一条没执行的搜索');
  const one = (await api('GET', '/api/agents/profiles')).find((p) => p.name === 'Fake')?.webSearch;
  ok(one?.recent === 1 && one.empty === 1 && !one.unavailable, `1 次为 0 还不算不可用（${JSON.stringify(one)}）`);
  drop('main', ...webSearch('orca changelog'), ...webSearch('orca release notes'));
  await until(`document.querySelector('.agent-session-pane .dr-now.warn-text')?.textContent.includes('这一趟有 3 次搜索没执行')`, '会话信息累计 3 次');
  const three = (await api('GET', '/api/agents/profiles')).find((p) => p.name === 'Fake')?.webSearch;
  ok(three?.unavailable && three.empty === 3, `连续 3 次为 0：profile 标为联网搜索不可用（${JSON.stringify(three)}）`);
  const fakeRow = `[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('Fake'))`;
  await ev(`__loom.term.openAddMenu()`);
  await until(`${fakeRow}?.textContent.includes('联网搜索不可用')`, '＋ 菜单的 Fake 行提示联网搜索不可用');
  ok((await ev(`${fakeRow}.title`)).includes('联网搜索不可用（最近 3 次都没执行）'), '悬停标题带上次数');
  ok(await ev(`!${fakeRow}.disabled && ${fakeRow}.getAttribute('aria-disabled') !== 'true'`), '只提示，不拦启动');
  await shot('1280-add-menu-websearch-hint');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`(() => { __loom.app.settings.webSearchHint = false; })()`);
  await ev(`__loom.term.openAddMenu()`);
  await until(`!!${fakeRow}`, '＋ 菜单重新打开');
  await sleep(300); // the profile refresh lands and repaints
  ok(!(await ev(`${fakeRow}.textContent.includes('联网搜索不可用')`)), '用户关闭提示后 ＋ 菜单不再提示');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`(() => { __loom.app.settings.webSearchHint = true; })()`);

  console.log('8. Agent 退出后保留最后状态');
  drop('exit', 'x');
  fs.writeFileSync(path.join(ctl, 'exit'), '');
  // The CLI exiting on its own returns the same tab to a shell (fix/agent-exit-shell):
  // the terminal stays alive but is no longer an Agent, and the card keeps its last state.
  await until(`(async () => { const t = await (await fetch('/api/terminals/${term.id}', { headers: ${JSON.stringify(AUTH)} })).json(); return t.alive === true && !t.agent; })()`, 'Agent 进程退出，同一终端回到 shell', 20000);
  await until(`(async () => (await (await fetch('/api/agents?ws=${ws.id}', { headers: ${JSON.stringify(AUTH)} })).json()).some((a) => a.run === ${JSON.stringify(runId)} && a.state === 'done'))()`, '卡片标为已结束', 20000);
  const after = (await api('GET', `/api/agents?ws=${ws.id}`)).find((a) => a.run === runId);
  ok(after && after.plan?.done === 1 && after.plan?.total === 4, `退出后卡片仍带最后一次计划（${after ? JSON.stringify({ done: after.plan?.done, total: after.plan?.total, state: after.state }) : '卡片消失'}）`);
  ok(after.ppe?.deployed === true && after.ppe.envs[0]?.id === '271999', 'Agent 退出后卡片仍带 PPE 记录');
  await ev(`__loom.agents.openDrawer(${JSON.stringify(runId)})`);
  await until(`[...document.querySelectorAll('.agent-session-pane .ppe-sec .sec')].some((s) => s.textContent.startsWith('可能还开着的 PPE 环境'))`, 'Agent 结束后：可能还开着的 PPE 环境', 20000);
  await shot('1280-ppe-possibly-open');

  console.log('9. 键盘/程序化切换工作区会关闭计划 popover');
  await ev(`document.querySelector('.t-row.agent-row .plan-chip')?.click()`);
  await until(`!!document.querySelector('.plan-pop')`, '计划 popover 打开');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '切到 other 工作区');
  await shot('13-plan-popover-after-workspace-switch');
  ok(!(await ev(`!!document.querySelector('.plan-pop')`)), '切换工作区后旧 popover 已关闭');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切回 plan 工作区');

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
