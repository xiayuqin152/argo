#!/usr/bin/env node
// 用户真实的一天（docs: bughunt 方向 6）：真实 loomd + ptyd + Chromium，
// 仓库里的 fake CLI（web/dev/fake-agent.mjs），按时间顺序走完一天，中途重启
// loomd（升级）、重启 ptyd、让页面的 websocket 断开 20 秒（Mac 睡眠）。
// 每一步都核对「界面 / API / 磁盘」三者是否一致，不一致就是 bug，失败时输出
// 三方各自的值。
//
//   1 新建 Project（两个 git 仓库 + 一个普通目录），打开 Workspace
//   2 开 LD leader，`loomd task start --worktree` 外派 6 个任务（其中 2 个 --after 串起来）
//   3 同一个问题 race（3 个成员，--check）
//   4 一个 Agent 等你回答（界面回答）、一个额度用完、leader 输入「继续」同时有排队消息
//   5 重启 loomd → 重启 ptyd → websocket 断开 20 秒
//   6 race 选出胜者并合并、退役任务、⌘⇧T 重开两个终端、历史会话全文搜索 resume
//   7 今日用量统计、通知外发（本地假 webhook）
//
//   node web/dev/e2e-user-day.mjs [--shots DIR] [--loomd PATH] [--keep] [--sleep SECONDS] [--until STEP]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/user_day-evidence');
const KEEP = argv.includes('--keep');
const SLEEP_SECONDS = Number(opt('--sleep', '20'));
const UNTIL = Number(opt('--until', '99'));
const HOLD = argv.includes('--hold'); // after the last step, keep the world up until $base/release exists (debugging)
fs.mkdirSync(SHOTS, { recursive: true });
for (const f of fs.readdirSync(SHOTS)) if (/^(\d\d-\d+-.*|failure)\.png$/.test(f)) fs.rmSync(path.join(SHOTS, f)); // the previous run's pictures

// ------------------------------------------------------------ private world
const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-user-day-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const CTL = path.join(base, 'ctl');
const LEDGER = path.join(base, 'fake-ledger.jsonl');
for (const d of ['home', 'bin', 'ctl', 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.join(base, d), { recursive: true, mode: 0o700 });
provideRipgrep(HOME); // the conversation search runs ripgrep; the daemon must not download one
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
  LOOM_NOTIFY_TEST_HOOK: '1', SHELL: '/bin/bash', TZ: 'Asia/Shanghai',
  FAKE_CTL: CTL, FAKE_LEDGER: LEDGER,
  GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid',
});

let loomd = loomdBinary(argv, BIN);
if (opt('--loomd')) {
  fs.symlinkSync(loomd, path.join(BIN, 'argo'));
  loomd = path.join(BIN, 'argo');
}
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 90000 });
const runAs = (extra, ...args) => spawnSync(loomd, args, { env: { ...env, ...extra }, encoding: 'utf8', timeout: 90000 });

// One wrapper per profile command; they all are fake-agent.mjs.
const FAKES = ['fakelead', 'fakeask', 'fakequota', 'fakeplain', 'fakecc', 'fakecd', 'fakecx', 'fakeds', 'fakegm'];
for (const name of FAKES) {
  fs.writeFileSync(path.join(BIN, name), `#!/bin/sh\nFAKE_NAME=${name} FAKE_LOOMD=${JSON.stringify(loomd)} exec node ${JSON.stringify(path.join(DIR, 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
}
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [
    { name: 'FakeLead', engine: 'claude', command: 'fakelead' },
    { name: 'FakeAsk', engine: 'claude', command: 'fakeask' },
    { name: 'FakeQuota', engine: 'claude', command: 'fakequota' },
    { name: 'FakePlain', engine: 'claude', command: 'fakeplain' },
    { name: 'FakeCC', engine: 'claude', command: 'fakecc' },
    { name: 'FakeCD', engine: 'claude', command: 'fakecd', native_home: path.join(HOME, '.claude') }, // declared-home task continuation is covered explicitly
    { name: 'FakeCX', engine: 'codex', command: 'fakecx' },
    { name: 'DSCC', engine: 'claude', command: 'fakeds' },
    { name: 'GemCC', engine: 'claude', command: 'fakegm' },
  ],
})), { mode: 0o600 });

// -------------------------------------------------------------- fixtures
const REPOS = path.join(HOME, 'repos');
const orders = path.join(REPOS, 'orders', 'main');
const billing = path.join(REPOS, 'billing', 'main');
const notes = path.join(HOME, 'notes');
const gitIn = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error(`git ${args.join(' ')} (${cwd}): ${r.stderr}`);
  return r.stdout.trim();
};
for (const [dir, file] of [[orders, 'orders.go'], [billing, 'billing.go']]) {
  fs.mkdirSync(dir, { recursive: true });
  gitIn(dir, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(dir, file), `package ${path.basename(path.dirname(dir))}\n`);
  gitIn(dir, 'add', '-A');
  gitIn(dir, 'commit', '-qm', 'base');
}
fs.mkdirSync(notes, { recursive: true });
fs.writeFileSync(path.join(notes, 'todo.md'), '- 今天的事\n');

// ------------------------------------------------------- loopback "network"
// The page talks to loomd through this proxy, so a Mac sleeping (every
// connection drops, new ones fail for a while) and a loomd restart look to the
// page exactly as they do on a real machine.
function startProxy(targetPort) {
  const sockets = new Set();
  let down = false;
  const server = net.createServer((client) => {
    if (down) { client.destroy(); return; }
    const upstream = net.connect(targetPort, '127.0.0.1');
    sockets.add(client); sockets.add(upstream);
    const drop = () => { client.destroy(); upstream.destroy(); sockets.delete(client); sockets.delete(upstream); };
    client.on('error', drop); upstream.on('error', drop); client.on('close', drop); upstream.on('close', drop);
    client.pipe(upstream); upstream.pipe(client);
  });
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve({
    port: server.address().port,
    cut() { down = true; for (const s of sockets) s.destroy(); sockets.clear(); },
    restore() { down = false; },
    close() { down = true; for (const s of sockets) s.destroy(); server.close(); },
  })));
}

// ----------------------------------------------------------- fake webhook
const received = [];
const webhook = http.createServer((req, res) => {
  if (req.url !== '/argo-notify') { res.writeHead(404); res.end(); return; }
  let body = '';
  req.setEncoding('utf8');
  req.on('data', (c) => { body += c; });
  req.on('end', () => {
    let json = null;
    try { json = JSON.parse(body); } catch { /* keep raw */ }
    received.push({ at: Date.now(), method: req.method, json, body });
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end('{"ok":true}');
  });
});
await new Promise((resolve) => webhook.listen(0, '127.0.0.1', resolve));
const webhookURL = `http://127.0.0.1:${webhook.address().port}/argo-notify`;

// ---------------------------------------------------------------- harness
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
const proxy = await startProxy(port);
const PBASE = `http://127.0.0.1:${proxy.port}`;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let chrome = null;
let page = null;
let token = '';
let failed = null;
let stepNo = 0;
let stepName = '';
let shotNo = 0;
const errors = [];
let outage = false; // true while loomd restarts or the network is cut
let outageErrors = 0;
const expectedErrors = []; // regexps for console/log errors a step provokes on purpose
const checks = [];


const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); };
const step = (name) => { stepNo++; stepName = name; console.log(`\n${stepNo}. ${name}`); return stepNo <= UNTIL; };
const AUTH = () => ({ Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' });
async function api(method, p, body, { allow = [] } = {}) {
  const res = await fetch(BASE + p, { method, headers: AUTH(), body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await res.text();
  let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { json = text; }
  if (!res.ok && !allow.includes(res.status)) throw new Error(`${method} ${p}: ${res.status} ${text}`);
  return allow.length ? { status: res.status, body: json } : json;
}
const ev = (js) => page.evaluate(js);
async function until(fn, msg, timeout = 20000, interval = 100) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await fn(); if (last) return last; } catch (e) { last = 'error: ' + e.message; }
    await sleep(interval);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
const untilUI = (js, msg, timeout) => until(() => ev(js), msg, timeout);
// Key order never matters for agreement: compare canonical JSON.
const canon = (v) => JSON.stringify(v, (_, x) => (x && typeof x === 'object' && !Array.isArray(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => (a < b ? -1 : 1))) : x));
const deepEq = (a, b) => canon(a) === canon(b);

// Sources that are plain objects are compared key by key, and only where both
// sides know the key (the disk can show a percent but not a dot colour).
function agreed(sources) {
  const present = Object.values(sources).filter((v) => v !== undefined);
  if (!present.length) return false;
  if (!present.every((v) => v && typeof v === 'object' && !Array.isArray(v))) return present.every((v) => deepEq(v, present[0]));
  const keys = new Set(present.flatMap((v) => Object.keys(v)));
  for (const k of keys) {
    const vals = present.map((v) => v[k]).filter((v) => v !== undefined);
    if (!vals.every((v) => deepEq(v, vals[0]))) return false;
  }
  return true;
}
// agree polls `sample()` until every defined source ({ui, api, disk}) has the
// same value; on timeout it throws with the three values, so a mismatch is
// visible without re-running.
async function agree(label, sample, { timeout = 20000, interval = 200, debug = null } = {}) {
  const t0 = Date.now();
  let last = {};
  while (Date.now() - t0 < timeout) {
    try {
      last = await sample();
      if (agreed(last)) { checks.push(label); console.log('  ✓ 三方一致：' + label); return last; }
    } catch (e) { last = { error: e.message }; }
    await sleep(interval);
  }
  const lines = Object.entries(last).map(([k, v]) => `    ${k.padEnd(5)}= ${JSON.stringify(v)}`).join('\n');
  let extra = '';
  if (debug) { try { extra = '\n    诊断：' + JSON.stringify(await debug()); } catch (e) { extra = '\n    诊断失败：' + e.message; } }
  throw new Error(`三方不一致：${label}（第 ${stepNo} 步「${stepName}」）\n${lines}${extra}`);
}
async function shot(name, widths = [1280, 900]) {
  for (const w of widths) {
    await page.send('Emulation.setDeviceMetricsOverride', { width: w, height: w === 900 ? 820 : 900, deviceScaleFactor: 1, mobile: false });
    await sleep(350);
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++shotNo).padStart(2, '0')}-${w}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', path.basename(file));
  }
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(200);
}
const git = gitIn;
const worktrees = (repo) => git(repo, 'worktree', 'list', '--porcelain').split('\n').filter((l) => l.startsWith('worktree ')).map((l) => fs.realpathSync(l.slice(9))).sort();

// Keys: ⌘ is Meta (modifier bit 4), Shift is 8, Ctrl 2.
async function key(k, mods = {}) {
  const modifiers = (mods.alt ? 1 : 0) | (mods.ctrl ? 2 : 0) | (mods.meta ? 4 : 0) | (mods.shift ? 8 : 0);
  const special = { Enter: ['Enter', 'Enter', 13, '\r'], Escape: ['Escape', 'Escape', 27] };
  const [name, code, vk, text] = special[k] || [k, /^[A-Za-z]$/.test(k) ? 'Key' + k.toUpperCase() : k === ',' ? 'Comma' : k, k === ',' ? 188 : k.toUpperCase().charCodeAt(0), modifiers & 6 || modifiers & 4 ? undefined : k];
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: name, code, windowsVirtualKeyCode: vk, modifiers, ...(text ? { text } : {}) });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: name, code, windowsVirtualKeyCode: vk, modifiers });
  await sleep(80);
}
async function clickEl(expr) {
  const r = await ev(`(() => { const el = ${expr}; if (!el) return null; el.scrollIntoView({ block: 'center' }); const b = el.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('点不到：' + expr);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await sleep(150);
}
async function rightClickEl(expr) {
  const r = await ev(`(() => { const el = ${expr}; if (!el) return null; el.scrollIntoView({ block: 'center' }); const b = el.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('点不到：' + expr);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'right', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'right', clickCount: 1 });
  await sleep(250);
}
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;

// ------------------------------------------------------- shared samplers
// What the sidebar shows for each agent terminal: the status dot class and the
// state label from the row's aria-label.
const uiAgentRows = () => ev(`[...document.querySelectorAll('.t-row.agent-row:not(.bg-row)')].map((r) => ({ terminal: r.dataset.id.replace(/^agent:/, ''), dot: [...r.querySelector('.st').classList].filter((c) => !['st', 'sm', 'unread-done'].includes(c)).map((c) => c === 'seen' ? 'complete' : c).join(''), label: r.getAttribute('aria-label') }))`);
// The status dot class a card state must render as (docs/api.md「Agent 状态」).
// A done card without a start time (a relaunched CLI nobody has talked to yet) is drawn as idle (web/js/agentstate.js uiStatus).
const dotOf = (card) => card.interrupted ? 'interrupted' : card.state === 'done' && !(Date.parse(card.stateStartedAt) > Date.UTC(2000, 0, 1)) ? 'idle' : ({ working: 'active', waiting: 'waiting', error: 'error', done: 'complete' }[card.state] || 'idle');
const stateTextOf = (card) => card.stateText;

// A key a source does not have is a value too (「无」), never a reason to skip the comparison.
const pick = (obj, keys) => Object.fromEntries(keys.map((k) => [k, k in obj ? obj[k] : '（无）']));
const PROC = { '排队中': 'queued', '启动中': 'starting', '运行中': 'running', '已完成': 'done', '失败': 'failed', '已取消': 'cancelled', '崩溃': 'crashed' };
const sessionInfo = `document.querySelector('.session-info .agent-session-body')`;
const reloadSession = run => ev(`__loom.agents.closeDrawer(); __loom.agents.openDrawer(${JSON.stringify(run)})`);
const uiTaskStates = async () => Object.fromEntries((await ev(`[...${sessionInfo}.querySelectorAll('.task-card')].map((c) => ({ id: c.querySelector('.tc-badge[title="任务 id"]')?.textContent, proc: c.querySelector('.tc-badge[title="进程状态"]')?.textContent.replace('进程：', '') }))`)).map((c) => [c.id, PROC[c.proc] || c.proc]));
const apiTaskStates = async () => Object.fromEntries((await api('GET', '/api/agents/' + leaderRun)).members.filter((m) => m.task).map((m) => [m.task.id, m.task.state]));
const cliTaskStates = () => Object.fromEntries(listTasks().map((t) => [t.id, t.status]));

// Bring a terminal's pane in front: switch to its context, focus it, and wait for its xterm.
async function showTerminal(id, ctx) {
  await ev(`__loom.agents.closeDrawer()`);
  if (await ev('__loom.app.ui.ctx') !== ctx) await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  await untilUI(`!!document.querySelector('.pane[data-term="${id}"]')`, '终端窗格出现', 10000);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
  await untilUI(`document.activeElement?.closest?.('.pane')?.dataset?.term === ${JSON.stringify(id)}`, '终端窗格拿到焦点', 10000);
}
// Open an Agent's session page (the team card), once the page knows the card.
async function openSession(run) {
  await ev(`__loom.agents.refreshWs(${JSON.stringify(ws.id)})`);
  await untilUI(`__loom.app.agents.has(${JSON.stringify(run)})`, '页面有这个 Agent 的卡片', 15000);
  await reloadSession(run);
  await untilUI(`!!${sessionInfo}`, '当前会话信息打开', 10000);
}
// Start an Agent the way the user does: 「新 Agent」 in the page, in the given context.
async function newAgentUI(profile, cwd, ctx, opts = {}) {
  await ev(`__loom.agents.closeDrawer()`);
  if (await ev('__loom.app.ui.ctx') !== ctx) await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  const before = new Set((await api('GET', `/api/terminals?ws=${ws.id}`)).map((t) => t.id));
  const added = await ev(`(async () => { const r = await __loom.term.newAgent(${JSON.stringify(profile)}, ${JSON.stringify(cwd)}, ${JSON.stringify(opts)}); return !!r; })()`);
  if (!added) throw new Error('新 Agent 失败：' + profile);
  const term = (await api('GET', `/api/terminals?ws=${ws.id}`)).find((t) => !before.has(t.id) && t.agent);
  if (!term) throw new Error('页面没有创建出 Agent 终端：' + profile);
  await untilUI(`!!document.querySelector('.pane[data-term="${term.id}"]')`, '新 Agent 的终端窗格出现', 10000);
  return { term: term.id, run: term.agent.run };
}
const agentCards = () => api('GET', `/api/agents?ws=${ws.id}`);
const raceStatusCLI = (id = 'day-race') => {
  const r = run('task', 'race', 'status', id, '--json');
  if (r.status !== 0) throw new Error('race status: ' + r.stdout + r.stderr);
  return JSON.parse(r.stdout);
};
const STATE_OF = { '排队中': 'queued', '启动中': 'starting', '运行中': 'running', '已完成': 'done', '失败': 'failed', '已取消': 'cancelled', '崩溃': 'crashed', '任务丢失': 'missing' };
const raceStates = (view) => Object.fromEntries(view.members.map((m) => [m.name, { state: m.state, outcome: m.outcome || '', check: m.check.state }]));
const CHECK_OF = { '未设置检查': 'none', '等待完成': 'waiting', '检查中': 'checking', '通过': 'passed', '超时': 'timeout', '未运行': 'skipped', '出错': 'error' };
const OUTCOME_OF = { '汇报完成': 'reported_done', '部分完成': 'partial', '受阻': 'blocked', '缺汇报': 'unreported', '协议错误': 'protocol_error', '不支持': 'unsupported' };
// The comparison dialog of the team card, read as {member: {state, outcome, check}}.
// Columns are located by the live header text, not a fixed index: the
// pair-compare checkbox column and the Token/费用 column shift every index.
const raceColExpr = (names) => `[...document.querySelector('.dialog.race-dialog .race-table thead').rows[0].cells].map((c) => c.textContent.trim()).findIndex((t) => ${Array.isArray(names) ? names.map((n) => `t === ${JSON.stringify(n)}`).join(' || ') : `t === ${JSON.stringify(names)}`})`;
async function uiRaceStates(id = 'day-race') {
  const opened = await ev(`!!document.querySelector('.dialog.race-dialog')`);
  if (!opened) {
    await ev(`${sessionInfo}.querySelector('.team-group .race-group-head button')?.click()`);
    await untilUI(`document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length > 0`, '对比弹层', 10000);
  }
  const rows = await ev(`(() => { const s = ${raceColExpr('状态')}, k = ${raceColExpr('检查')};
    return [...document.querySelectorAll('.dialog.race-dialog .race-table tbody tr')].map((r) => ({ member: r.dataset.member, state: r.cells[s].textContent, check: r.cells[k].textContent })); })()`);
  if (!opened) { await ev(`document.querySelector('.dialog header button')?.click()`); await sleep(250); }
  return Object.fromEntries(rows.map((r) => {
    const [base, out] = r.state.split(' · ');
    const check = r.check.startsWith('失败') ? 'failed' : CHECK_OF[r.check] || r.check;
    const state = STATE_OF[base] || base;
    // the dialog prints no outcome while the member still works (outcome running)
    return [r.member, { state, outcome: out ? OUTCOME_OF[out] || out : base === '失败' ? 'failed' : ['queued', 'starting', 'running'].includes(state) ? 'running' : '', check }];
  }));
}
// The run's native transcript on disk.
function transcriptRecords(run) {
  const m = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', run, 'manifest.json'), 'utf8'));
  const dir = path.join(m.native_home || path.join(HOME, '.claude'), 'projects', m.cwd.replace(/[^\p{L}\p{N}]/gu, '-'));
  const file = path.join(dir, (fs.existsSync(path.join(base, 'state', 'loom', 'sessions', run, 'binding.json')) ? JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', run, 'binding.json'), 'utf8')).session_id : m.root_session_id) + '.jsonl');
  return fs.existsSync(file) ? fs.readFileSync(file, 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
}
// An AskUserQuestion the transcript has not answered yet: its question text.
function transcriptOpenAsk(run) {
  const recs = transcriptRecords(run);
  const asks = new Map();
  for (const r of recs) {
    for (const c of Array.isArray(r.message?.content) ? r.message.content : []) {
      if (c.type === 'tool_use' && c.name === 'AskUserQuestion') asks.set(c.id, c.input.questions[0].question);
      if (c.type === 'tool_result') asks.delete(c.tool_use_id);
    }
  }
  return [...asks.values()].pop() || '';
}
const userPrompts = (run) => transcriptRecords(run).filter((r) => r.type === 'user' && typeof r.message?.content === 'string').map((r) => r.message.content);
const transcriptAnswers = (run) => transcriptRecords(run).flatMap((r) => (Array.isArray(r.message?.content) ? r.message.content : []).filter((c) => c.type === 'tool_result' && String(c.content).startsWith('User has answered:')).map((c) => String(c.content).replace('User has answered: ', '')));

const listTasks = (extra = {}) => {
  const r = runAs(extra, 'task', 'list', '--json');
  if (r.status !== 0) throw new Error('task list: ' + r.stdout + r.stderr);
  return JSON.parse(r.stdout || '[]');
};

async function cleanup() {
  // every fake ends itself on _die; anything else of this world is found by its private path
  try { fs.writeFileSync(path.join(CTL, '_die'), ''); } catch { /* gone */ }
  const chromeDir = chrome?.profile; // Chromium's private profile dir: its processes carry it in their command line
  if (chrome) { try { await chrome.close(); } catch { /* gone */ } }
  proxy.close();
  await new Promise((resolve) => webhook.close(resolve));
  let ptydPID = 0;
  try { const m = run('status').stdout.match(/ptyd:\s*[^\n]*pid\s+(\d+)/); if (m) ptydPID = +m[1]; } catch { /* no ptyd */ }
  try { run('stop'); } catch { /* already gone */ }
  if (ptydPID > 1) { try { process.kill(ptydPID, 'SIGTERM'); } catch { /* gone */ } }
  await sleep(600);
  // residual processes: anything whose command line mentions this run's private dirs (never a name pattern)
  const left = [];
  if (chromeDir && fs.existsSync(chromeDir)) left.push(`-: Chromium 的私有目录没删掉 ${chromeDir}`);
  for (const d of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(d) || +d === process.pid) continue;
    try {
      const cmd = fs.readFileSync(`/proc/${d}/cmdline`, 'utf8').split('\0').join(' ');
      if ((cmd.includes(base) || (chromeDir && cmd.includes(chromeDir))) && !fs.readFileSync(`/proc/${d}/stat`, 'utf8').split(') ')[1].startsWith('Z')) left.push(`${d}: ${cmd.slice(0, 160)}`);
    } catch { /* gone */ }
  }
  for (const l of left) { const pid = +l.split(':')[0]; if (pid > 1) { try { process.kill(pid, 'SIGKILL'); } catch { /* gone */ } } }
  return left;
}

// ====================================================================== day
let ws = null; // the Workspace view
let TASKS = {};
let RACE = {};
// The race's checkouts on disk, whatever loomd names them (FT111-01 made them
// flat): the worktrees of orders that appeared with the race, each named by
// the member whose path it is.
let RACE_BEFORE = [], RACE_MEMBERS = [];
const raceWorktrees = (repo) => worktrees(repo).filter((p) => !RACE_BEFORE.includes(p));
// A removed loser's path no longer resolves; it can only fail to match.
const raceMemberOf = (p) => RACE_MEMBERS.find((m) => fs.existsSync(m.path) && fs.realpathSync(m.path) === p)?.name || p;
const AGENTS = {};
let leaderRun = '';
let leaderTerm = '';
let workingAtKill = [];
let titlesAtKill = {};
try {
  // loomd serve --daemon starts (or finds) ptyd itself.
  const served = run('serve', '--daemon', '--port', String(port));
  if (served.status !== 0) throw new Error('serve --daemon: ' + served.stdout + served.stderr);
  token = run('token').stdout.trim();
  const health = await api('GET', '/api/health');

  chrome = await launchChrome();
  fs.writeFileSync(path.join(SHOTS, 'run.json'), JSON.stringify({ base, scriptPID: process.pid, chromePID: chrome.proc.pid, chromeProfile: chrome.profile }));
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push(`[${stepNo}] exception: ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push(`[${stepNo}] console.${p.type}: ` + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => {
    if (p.entry.level !== 'error') return;
    const text = p.entry.text + ' ' + (p.entry.url || '');
    if (expectedErrors.some((re) => re.test(text))) return;
    // While loomd restarts or the network is cut, failed requests and sockets are the point.
    // A pane that asks for the detail of a terminal the dead ptyd took with it gets the server's 404 (the pane says so itself).
    if (outage && /net::ERR_|Failed to load resource: (?:Error receiving data: Connection reset by peer|Connection terminated unexpectedly)|WebSocket connection to .* failed|status of (?:404|503) .*\/api\/(?:agents|terminals)\//.test(text)) { outageErrors++; return; }
    errors.push(`[${stepNo}] log: ` + text);
  });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Network.enable');
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  await page.send('Emulation.setTimezoneOverride', { timezoneId: 'Asia/Shanghai' });
  // ⌘⇧T is the Mac shortcut; the page decides by navigator.platform.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });` });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  // ------------------------------------------------------------ 1. Project
  if (step('新建 Project（两个 git 仓库 + 一个普通目录），打开 Workspace')) {
    const created = await api('POST', '/api/projects', { name: '订单项目', path: orders });
    await api('POST', `/api/projects/${created.project.id}/roots`, { path: billing });
    await api('POST', `/api/projects/${created.project.id}/roots`, { path: notes });
    ws = await api('PUT', `/api/workspaces/${created.workspace.id}`, { name: '导出需求' });

    await page.send('Page.navigate', { url: `${PBASE}/?t=${token}` });
    await untilUI(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + orders)})`);
    await untilUI(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到 Workspace');
    const roots = [orders, billing, notes].sort();
    await agree('Project 的三个目录', async () => ({
      api: (await api('GET', '/api/workspaces')).find((w) => w.id === ws.id).roots.map((r) => r.path).sort(),
      ui: (await ev(`(__loom.app.ws?.roots || []).map((r) => r.path)`)).sort(),
      disk: roots.filter((p) => fs.statSync(p).isDirectory()),
    }));
    const kinds = (await api('GET', '/api/workspaces')).find((w) => w.id === ws.id).roots;
    await agree('仓库根识别为 git，普通目录不是', async () => ({
      api: Object.fromEntries(kinds.map((r) => [r.path, !!r.repo])),
      disk: Object.fromEntries(roots.map((p) => [p, fs.existsSync(path.join(p, '.git'))])),
    }));
    await shot('01-project-opened');

    // Notifications go to a local fake webhook, only while the user is away
    // (the Mac asleep, the phone in hand). The away flag is the test hook's.
    await api('PUT', '/api/notify/targets', { targets: [{ name: '研发群', kind: 'json', url: webhookURL, events: ['agent.question', 'agent.error', 'task.done', 'task.failed', 'schedule.result'], includeBody: true, onlyWhenAway: true, enabled: true }] });
    await api('POST', '/api/notify/_test/away');
    ok((await api('GET', '/api/notify/status')).away === true, '通知外发：目标已配置，用户置为离开');
  }

  // ------------------------------------------------------ 2. LD + 6 tasks
  if (step('LD leader 外派 6 个任务（不同 CLI，2 个用 --after 串起来）')) {
    // The leader works through the whole dispatch phase (held until the day's step 4).
    const lead = await newAgentUI('FakeLead', orders, 'root:' + orders, { leader: true });
    leaderRun = lead.run;
    leaderTerm = lead.term;
    await untilUI(`__loom.app.agents.get(${JSON.stringify(leaderRun)})?.leader === true`, '页面看到 leader');
    await api('POST', `/api/terminals/${leaderTerm}/input`, { data: '按计划外派导出需求，等所有成员回报 [fake {"hold":"lead","todo":[["拆任务","x"],["外派","x"],["验收","x"]]}]\r' });

    const start = (cli, repo, branch, prompt, ...more) => {
      const r = runAs({ LOOM_RUN_ID: leaderRun }, 'task', 'start', '--cli', cli, '--autonomy', 'full', '-w', repo, '--worktree', branch, '--base', 'main', ...more, prompt);
      if (r.status !== 0) throw new Error(`task start ${branch}: ${r.stdout}${r.stderr}`);
      return r.stdout.trim().split('\n')[0].trim();
    };
    const T = {};
    T.t1 = start('DSCC', orders, 'feat/export', '实现订单导出 [fake {"write":["export.txt","orders\\n"],"hold":"g1"}]');
    T.t2 = start('GemCC', orders, 'feat/export-docs', '补导出文档 [fake {"write":["docs.txt","doc\\n"]}]', '--after', T.t1);
    T.t3 = start('FakeCC', billing, 'feat/invoice', '实现发票 [fake {"write":["invoice.txt","inv\\n"],"hold":"g3"}]');
    T.t4 = start('FakeCX', billing, 'feat/tax', '实现税率 [fake {"write":["tax.txt","tax\\n"]}]');
    T.t5 = start('DSCC', orders, 'feat/limit', '实现限额 [fake {"quota":' + (Math.floor(Date.now() / 1000) + 7200) + '}]');
    T.t6 = start('GemCC', billing, 'feat/refund', '实现退款 [fake {"write":["refund.txt","r\\n"],"sleep":2}]');
    TASKS = T;
    console.log('  任务：' + JSON.stringify(T));
    ok(Object.values(T).every((id) => /\S/.test(id)), '六个任务都拿到了 id');

    await openSession(leaderRun);
    await untilUI(`${sessionInfo}?.querySelector('.asp-actions')`, '团队卡片打开');
    const expected = { [T.t1]: 'running', [T.t2]: 'queued', [T.t3]: 'running', [T.t4]: 'done', [T.t5]: 'failed', [T.t6]: 'done' };
    await agree('6 个任务的进程状态（期望 / argo task list / API / 界面）', async () => ({
      script: expected,
      cli: pick(cliTaskStates(), Object.keys(expected)),
      api: pick(await apiTaskStates(), Object.keys(expected)),
      ui: pick(await uiTaskStates(), Object.keys(expected)),
    }), { timeout: 60000 });
    const metas = listTasks();
    const mine = metas.filter((t) => Object.values(T).includes(t.id));
    await agree('任务的汇报结果（outcome）与失败原因', async () => {
      const cards = (await api('GET', '/api/agents/' + leaderRun)).members.filter((m) => m.task && Object.values(T).includes(m.task.id));
      return {
        script: { [T.t1]: 'running', [T.t2]: 'running', [T.t3]: 'running', [T.t4]: 'reported_done', [T.t5]: 'failed', [T.t6]: 'reported_done' },
        cli: Object.fromEntries(listTasks().filter((t) => Object.values(T).includes(t.id)).map((t) => [t.id, t.outcome])),
        api: Object.fromEntries(cards.map((m) => [m.task.id, m.task.outcome])),
      };
    });
    // worktrees: every task has its own checkout, git and the task record agree
    for (const [repo, ids] of [[orders, [T.t1, T.t2, T.t5]], [billing, [T.t3, T.t4, T.t6]]]) {
      await agree(`${path.basename(path.dirname(repo))} 仓库的 worktree（任务记录 / API / git worktree list）`, async () => {
        const cards = (await api('GET', '/api/agents/' + leaderRun)).members.filter((m) => m.task && ids.includes(m.task.id));
        return {
          cli: [repo, ...mine.filter((t) => ids.includes(t.id)).map((t) => t.worktree.path)].map((p) => fs.realpathSync(p)).sort(),
          api: [repo, ...cards.map((m) => m.task.worktree.path)].map((p) => fs.realpathSync(p)).sort(),
          disk: worktrees(repo),
        };
      });
    }
    await shot('02-tasks-dispatched');
  }

  // ------------------------------------------------------------- 3. race
  if (step('同一个问题发起 race（3 个成员，带 --check）')) {
    const prompt = '实现订单导出，给出你的版本 [fake {"write":["$NAME.txt","by $NAME\\n"],"hold":"race"}]';
    RACE_BEFORE = worktrees(orders);
    const r = runAs({ LOOM_RUN_ID: leaderRun }, 'task', 'race', 'start', '--name', 'day-race', '--cli', 'FakeCC,FakeCD,FakeCX', '-w', orders, '--autonomy', 'full', '--check', 'test -f fakecc.txt || test -f fakecd.txt', prompt);
    if (r.status !== 0) throw new Error('race start: ' + r.stdout + r.stderr);
    const view = raceStatusCLI();
    RACE = Object.fromEntries(view.members.map((m) => [m.name, m.task]));
    RACE_MEMBERS = view.members;
    ok(Object.keys(RACE).sort().join() === 'fakecc,fakecd,fakecx', `race 三个成员：${JSON.stringify(RACE)}`);
    await reloadSession(leaderRun);
    await agree('race 成员状态（argo task race status / API / 团队卡片里的对比弹层）', async () => ({
      cli: raceStates(raceStatusCLI()),
      api: raceStates(await api('GET', '/api/tasks/race/day-race')),
      ui: await uiRaceStates(),
    }), { timeout: 30000 });
    await agree('race 成员的 worktree 与分支（race status / git worktree list / git branch）', async () => {
      const v = await api('GET', '/api/tasks/race/day-race');
      return {
        api: { wt: [orders, ...v.members.map((m) => m.path)].map((p) => fs.realpathSync(p)).sort(), br: v.members.map((m) => m.branch).sort() },
        disk: { wt: [fs.realpathSync(orders), ...raceWorktrees(orders)].sort(), br: git(orders, 'for-each-ref', '--format=%(refname:short)', 'refs/heads/race/day-race/').split('\n').filter(Boolean).sort() },
      };
    });
    await shot('03-race-running');
  }

  // ------------------------------------- 4. ask / quota / continue + queue
  if (step('一个 Agent 等你回答、一个额度用完、leader 输入「继续」同时有排队消息')) {
    // (a) an Agent asks a question; the user answers from the page
    const asker = await newAgentUI('FakeAsk', notes, 'root:' + notes);
    AGENTS.asker = { run: asker.run, term: asker.term };
    await api('POST', `/api/terminals/${asker.term}/input`, { data: '导出用什么格式 [fake {"ask":{"text":"导出用哪个格式？","options":["CSV","JSON"]}}]\r' });
    await agree('asker 进入「等你回答」（API 状态 / 界面状态点 / 磁盘 transcript 里的待答问题）', async () => {
      const card = (await agentCards()).find((c) => c.run === AGENTS.asker.run);
      const rows = await uiAgentRows();
      const row = rows.find((r) => r.terminal === AGENTS.asker.term);
      return {
        script: { state: 'waiting', dot: 'waiting', ask: '导出用哪个格式？' },
        api: { state: card?.state, dot: card && dotOf(card), ask: card?.ask?.text },
        ui: { state: card?.state, dot: row?.dot, ask: card?.ask?.text },
        disk: { state: transcriptOpenAsk(AGENTS.asker.run) ? 'waiting' : 'not-waiting', dot: transcriptOpenAsk(AGENTS.asker.run) ? 'waiting' : 'x', ask: transcriptOpenAsk(AGENTS.asker.run) },
      };
    }, { timeout: 30000 });
    await openSession(AGENTS.asker.run);
    await untilUI(`${sessionInfo}?.querySelector('.ask .opts button')`, '会话页出现回答按钮');
    // FT76-02: an option button holds its label in .ask-opt-label and its
    // description (here equal to the label) in a separate note span; read the
    // label, not the button's whole text.
    ok((await ev(`[...${sessionInfo}.querySelectorAll('.ask .opts button')].map((b) => b.querySelector('.ask-opt-label')?.textContent || b.textContent)`)).join() === 'CSV,JSON,去终端回答', '回答按钮：CSV / JSON / 去终端回答');
    await shot('04-asker-waiting');
    await clickEl(`${sessionInfo}.querySelector('.ask .opts button')`);
    await agree('回答之后：Agent 继续并完成（API / 界面 / 磁盘 transcript 里的答案）', async () => {
      const card = (await agentCards()).find((c) => c.run === AGENTS.asker.run);
      const row = (await uiAgentRows()).find((r) => r.terminal === AGENTS.asker.term);
      const ans = transcriptAnswers(AGENTS.asker.run);
      return {
        script: { state: 'done', dot: 'complete', answers: ['CSV'] },
        api: { state: card?.state, dot: card && dotOf(card), answers: ans },
        ui: { state: card?.state, dot: row?.dot, answers: ans },
      };
    }, { timeout: 30000 });
  }

  if (step('额度用完：出错状态、额度与 resets_at，用户点「续跑」')) {
    const tomorrow = new Date(Date.now() + 86400000).toLocaleDateString('sv-SE', { timeZone: 'Asia/Shanghai' });
    const resetsAt = Math.floor(Date.parse(tomorrow + 'T08:05:00+08:00') / 1000);
    const quota = await newAgentUI('FakeQuota', billing, 'root:' + billing);
    AGENTS.quota = { run: quota.run, term: quota.term, resetsAt };
    await api('POST', `/api/terminals/${quota.term}/input`, { data: `跑全量测试 [fake {"quota":${resetsAt}}]\r` });
    const sessionDir = path.join(base, 'state', 'loom', 'sessions', AGENTS.quota.run);
    // cli_gaps 缺口 4: a status-line window at 100% is the subscription quota,
    // not a gateway error: 「额度用尽」 with the window's reset.
    await agree('额度用完：状态「额度用尽」、5 小时额度 100% 与重置时间（API / 界面 / 磁盘 statusline.json）', async () => {
      const card = (await agentCards()).find((c) => c.run === AGENTS.quota.run);
      const row = (await uiAgentRows()).find((r) => r.terminal === AGENTS.quota.term);
      const limit = card?.usage?.limits?.find((l) => l.kind === 'five_hour');
      let disk;
      try { disk = JSON.parse(fs.readFileSync(path.join(sessionDir, 'statusline.json'), 'utf8')).limits.find((l) => l.kind === 'five_hour'); } catch { /* not yet */ }
      return {
        script: { state: 'error', text: '额度用尽', dot: 'error', percent: 100, resetsAt, quotaResetsAt: resetsAt },
        api: { state: card?.state, text: card?.stateText, dot: card && dotOf(card), percent: limit?.percent, resetsAt: limit && Math.floor(Date.parse(limit.resetsAt) / 1000), quotaResetsAt: card?.quotaResetsAt && Math.floor(Date.parse(card.quotaResetsAt) / 1000) },
        ui: { state: card?.state, text: row?.label?.includes('额度用尽 · ') && row.label.includes('08:05 重置') ? '额度用尽' : row?.label, dot: row?.dot, percent: card?.usage?.limits?.[0]?.percent, resetsAt: limit && Math.floor(Date.parse(limit.resetsAt) / 1000), quotaResetsAt: card?.quotaResetsAt && Math.floor(Date.parse(card.quotaResetsAt) / 1000) },
        disk: { state: undefined, text: undefined, dot: undefined, percent: disk?.percent, resetsAt: disk && Math.floor(Date.parse(disk.resets_at) / 1000), quotaResetsAt: undefined },
      };
    }, { timeout: 30000 });
    await openSession(AGENTS.quota.run);
    await untilUI(`${sessionInfo}?.querySelector('.dr-resume button')`, '出错卡片有「续跑」');
    // The pane paints as soon as it opens and repaints when the page's Agent
    // list or the pane's own detail read catches up; under load the error
    // card can be painted before the usage block has the quota.
    await untilUI(`${sessionInfo}?.textContent.includes('5 小时额度100%')`, '会话页显示 5 小时额度 100%');
    ok(true, '会话页显示 5 小时额度 100%');
    const quotaValue = `${sessionInfo}?.querySelector('.dr-usage') && [...${sessionInfo}.querySelectorAll('.dr-usage .ur')].find((r) => r.querySelector('.k')?.textContent === '5 小时额度')?.querySelector('.v')`;
    await agree('额度耗尽标签直接显示本地跨天重置时间', async () => ({
      script: { text: '100% · 明天 08:05 重置', title: '100% · 明天 08:05 重置' },
      ui: await ev(`(() => { const e = ${quotaValue}; return { text: e?.textContent, title: e?.title }; })()`),
    }));
    await shot('04-quota-error');
    await clickEl(`${sessionInfo}.querySelector('.dr-resume button')`);
    await agree('续跑之后：续跑句只写了一次，Agent 完成（transcript / API / 界面 / attention.json）', async () => {
      const card = (await agentCards()).find((c) => c.run === AGENTS.quota.run);
      const row = (await uiAgentRows()).find((r) => r.terminal === AGENTS.quota.term);
      const prompts = userPrompts(AGENTS.quota.run);
      let mark;
      try { mark = JSON.parse(fs.readFileSync(path.join(sessionDir, 'attention.json'), 'utf8')).resume; } catch { /* absent */ }
      return {
        script: { state: 'done', dot: 'complete', continues: 1, sent: true },
        api: { state: card?.state, dot: card && dotOf(card), continues: prompts.filter((t) => t.startsWith('上一轮在 ')).length, sent: mark?.sent },
        ui: { state: card?.state, dot: row?.dot, continues: prompts.filter((t) => t.startsWith('上一轮在 ')).length, sent: mark?.sent },
      };
    }, { timeout: 30000 });
    await api('POST', `/api/terminals/${quota.term}/input`, { data: `检查剩余额度 [fake {"limits":{"five_hour":{"used_percentage":75,"resets_at":${resetsAt}}}}]\r` });
    await openSession(quota.run);
    await agree('未耗尽的额度仅在悬停提示显示重置时间', async () => ({
      script: { percent: 75, text: '75%', title: '75% · 明天 08:05 重置' },
      api: { percent: (await agentCards()).find((c) => c.run === quota.run)?.usage?.limits?.find((l) => l.kind === 'five_hour')?.percent },
      ui: await ev(`(() => { const e = ${quotaValue}; return { text: e?.textContent, title: e?.title }; })()`),
    }), { timeout: 30000 });
  }

  const queueRows = async (run, term) => {
    const card = (await agentCards()).find((c) => c.run === run);
    const badge = await ev(`document.querySelector('.pane[data-term="${term}"] .dq-badge')?.textContent || ''`);
    let disk = 0;
    try { disk = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', run, 'queue.json'), 'utf8')).items.length; } catch { /* absent */ }
    const n = (await api('GET', `/api/agents/${run}/queue`)).items.length;
    return { api: n, ui: (badge.match(/排队 (\d+) 条/) || [0, 0])[1] * 1, disk, card: card?.queued || 0 };
  };
  const stateRows = async (run, term, script) => {
    const card = (await agentCards()).find((c) => c.run === run);
    const row = (await uiAgentRows()).find((r) => r.terminal === term);
    return { script, api: { state: card?.state, dot: card && dotOf(card) }, ui: { state: card?.state, dot: row?.dot } };
  };
  const plain = (t) => t.replace(/ \[fake .*$/, '');

  if (step('用户在 Agent 里输入「继续」，同时有排队消息（按顺序送达，不丢不重）')) {
    const planner = await newAgentUI('FakePlain', notes, 'root:' + notes);
    AGENTS.planner = { run: planner.run, term: planner.term };
    AGENTS.plannerFirst = { run: planner.run }; // the run that dies with ptyd (a reopen later is a new run)
    await api('POST', `/api/terminals/${planner.term}/input`, { data: '整理今天的待办 [fake {"hold":"plan"}]\r' });
    await agree('planner 在工作中', () => stateRows(planner.run, planner.term, { state: 'working', dot: 'active' }), { timeout: 30000 });
    // the user types 「继续」 into the terminal while a message waits in Argo's queue
    await showTerminal(planner.term, 'root:' + notes);
    await page.send('Input.insertText', { text: '继续' });
    await key('Enter');
    const queued = await api('POST', `/api/agents/${planner.run}/queue`, { text: '排队消息：先看最紧急的', submit: true, source: 'e2e' });
    // On failure: what loomd saw (once red in fix/int45, 1 of 8 rounds, not reproduced since).
    const seen = queued.delivered === false && queued.queue.items.length === 1 ? '' : '：' + JSON.stringify({ delivered: queued.delivered, items: queued.queue?.items?.length, hold: queued.queue?.hold,
      card: await agentCards().then((cs) => cs.find((c) => c.run === planner.run)).then((c) => c && { state: c.state, text: c.stateText, at: c.stateStartedAt }) });
    ok(!seen, '工作中的 Agent：消息进了队列，没有直接写终端' + seen);
    await agree('排队条数（API 队列 / 卡片 queued / 界面角标 / queue.json）', async () => ({ script: { n: 1 }, ...Object.fromEntries(Object.entries(await queueRows(planner.run, planner.term)).map(([k, v]) => [k, { n: v }])) }));
    await shot('06-planner-queued');
    fs.writeFileSync(path.join(CTL, 'plan'), '');
    await agree('Agent 收到的用户消息：原提示、继续、排队消息各一次（transcript / API userTurns）', async () => {
      const team = await api('GET', '/api/agents/' + planner.run);
      return {
        script: ['整理今天的待办', '继续', '排队消息：先看最紧急的'],
        disk: userPrompts(planner.run).map(plain),
        api: (team.userTurns || []).map((t) => plain(t.text)),
      };
    }, { timeout: 60000 });
    await agree('排队消息送达后：队列清空，角标消失', async () => ({ script: { n: 0 }, ...Object.fromEntries(Object.entries(await queueRows(planner.run, planner.term)).map(([k, v]) => [k, { n: v }])) }), { timeout: 30000 });
    await agree('planner 回到完成状态', () => stateRows(planner.run, planner.term, { state: 'done', dot: 'complete' }), { timeout: 30000 });
  }

  if (step('LD leader 的队列只等自己的 CLI，成员继续跑且卡片继续显示')) {
    await agree('leader 自己的 CLI 在工作中', () => stateRows(leaderRun, leaderTerm, { state: 'working', dot: 'active' }));
    await showTerminal(leaderTerm, 'root:' + orders);
    await page.send('Input.insertText', { text: '继续' });
    await key('Enter');
    const queued = await api('POST', `/api/agents/${leaderRun}/queue`, { text: '排队消息：验收标准补一条', submit: true, source: 'e2e' });
    ok(queued.delivered === false && queued.queue.items.length === 1, 'leader 自己的 CLI 工作时，消息按顺序排队');
    fs.writeFileSync(path.join(CTL, 'lead'), ''); // the leader's own turn ends; its members keep running
    await agree('leader 的用户消息：原提示、继续（transcript / API userTurns）', async () => ({
      script: ['按计划外派导出需求，等所有成员回报', '继续', '排队消息：验收标准补一条'],
      disk: userPrompts(leaderRun).map(plain),
      api: ((await api('GET', '/api/agents/' + leaderRun)).userTurns || []).map((t) => plain(t.text)),
    }), { timeout: 60000 });
    await agree('leader 的排队消息不等 task 成员，已送达且队列清空', async () => ({ script: { n: 0 }, ...Object.fromEntries(Object.entries(await queueRows(leaderRun, leaderTerm)).map(([k, v]) => [k, { n: v }])) }));
    await agree('leader CLI 完成，后台 task 成员继续在跑', () => stateRows(leaderRun, leaderTerm, { state: 'done', dot: 'complete' }), { timeout: 30000 });
    await openSession(leaderRun);
    await agree('task 成员仍显示运行中（CLI / API / 团队卡片）', async () => ({
      script: { [TASKS.t1]: 'running', [TASKS.t3]: 'running' },
      cli: pick(cliTaskStates(), [TASKS.t1, TASKS.t3]),
      api: pick(await apiTaskStates(), [TASKS.t1, TASKS.t3]),
      ui: pick(await uiTaskStates(), [TASKS.t1, TASKS.t3]),
    }));
    await shot('06-leader-queued');
  }

  // -------------------------------------------- 5. loomd restart (upgrade)
  const world = async () => {
    const cards = await agentCards();
    const q = {};
    for (const c of cards) q[c.run] = (await api('GET', `/api/agents/${c.run}/queue`)).items.map((i) => i.id);
    return {
      agents: Object.fromEntries(cards.map((c) => [c.run, { state: c.state, interrupted: !!c.interrupted, queued: c.queued || 0, leader: !!c.leader, alive: c.alive }])),
      tasks: cliTaskStates(),
      race: raceStates(raceStatusCLI()),
      queues: q,
      worktrees: { orders: worktrees(orders), billing: worktrees(billing) },
      terminals: Object.fromEntries((await api('GET', `/api/terminals?ws=${ws.id}`)).map((t) => [t.id, t.alive])),
    };
  };
  const connText = () => ev(`(() => { const el = document.querySelector('.sb-item .conn-dot')?.parentElement; return el ? el.textContent.trim() : ''; })()`);
  const ptydPid = () => +(run('status').stdout.match(/ptyd:\s*[^\n]*pid\s+(\d+)/)?.[1] || 0);
  const alivePid = (pid) => { try { process.kill(pid, 0); return true; } catch { return false; } };

  if (step('中途重启 Argo（模拟升级）')) {
    const before = await world();
    outage = true;
    const pty = ptydPid();
    ok(pty > 1 && alivePid(pty), `ptyd 在跑（pid ${pty}）`);
    const stopped = run('stop');
    ok(stopped.status === 0, 'argo stop');
    await until(async () => { try { await fetch(BASE + '/api/health'); return false; } catch { return true; } }, 'Argo 已停', 15000);
    await sleep(1500);
    // the page saw its sockets die; ptyd (and the agents and task runners) did not
    ok(alivePid(pty) && ptydPid() === pty, 'Argo 停了之后 ptyd 与终端里的 Agent 还在');
    const up = run('serve', '--daemon', '--port', String(port));
    if (up.status !== 0) throw new Error('serve --daemon: ' + up.stdout + up.stderr);
    ok(ptydPid() === pty, '新的 Argo 复用同一个 ptyd');
    token = run('token').stdout.trim();
    await api('POST', '/api/notify/_test/away'); // presence is in-memory: a fresh loomd starts from nothing
    await agree('重启后世界没变：Agent 状态 / 任务 / race / 队列 / worktree / 终端', async () => ({ before, after: await world() }).after && { script: before, api: await world() }, { timeout: 30000 });
    await agree('重启后页面恢复连接，界面与 API 一致', async () => {
      const rows = await uiAgentRows();
      const cards = await agentCards();
      return {
        script: { conn: '已连接' },
        ui: { conn: await connText() },
        agents: Object.fromEntries(cards.map((c) => [c.terminal, dotOf(c)])),
        uiAgents: Object.fromEntries(rows.map((r) => [r.terminal, r.dot])),
      };
    }, { timeout: 60000 });
    await sleep(1500);
    outage = false;
    console.log(`  重启期间页面记录了 ${outageErrors} 条预期的网络错误`);
    const targets = await api('GET', '/api/notify/targets');
    ok(targets.targets.length === 1 && targets.targets[0].url === webhookURL, '通知目标是持久化的，重启后还在');
    await shot('05-after-loomd-restart');
  }

  // ---------------------------------------------------- 6. ptyd restart
  if (step('再重启 ptyd（所有终端和 Agent 进程都没了），页面提示恢复')) {
    // the planner is in the middle of a turn when ptyd goes away
    await api('POST', `/api/terminals/${AGENTS.planner.term}/input`, { data: '再整理一遍 [fake {"hold":"p2"}]\r' });
    await agree('planner 又在工作中', () => stateRows(AGENTS.planner.run, AGENTS.planner.term, { state: 'working', dot: 'active' }), { timeout: 30000 });
    await api('POST', `/api/terminals/${leaderTerm}/input`, { data: '验收前整理 [fake {"hold":"lead-again"}]\r' });
    await agree('leader 自己的新回合在工作', () => stateRows(leaderRun, leaderTerm, { state: 'working', dot: 'active' }), { timeout: 30000 });
    workingAtKill = [AGENTS.planner.run, leaderRun].sort();
    titlesAtKill = Object.fromEntries((await agentCards()).filter((c) => workingAtKill.includes(c.run)).map((c) => [c.run, c.title]));
    await agree('ptyd 被杀之前：planner 与 leader 自己的 CLI 在工作', async () => ({
      script: { working: workingAtKill },
      api: { working: (await agentCards()).filter((c) => c.state === 'working').map((c) => c.run).sort() },
    }), { timeout: 30000 });
    const before = await world();
    const pty = ptydPid();
    outage = true;
    console.log('  中断前卡片：' + JSON.stringify((await agentCards()).map((c) => ({ run: c.run, state: c.state, native: c.status, interrupted: c.interrupted }))));
    process.kill(pty, 'SIGTERM');
    await until(() => ptydPid() > 1 && ptydPid() !== pty, '看护进程拉起新的 ptyd', 30000);
    ok(true, `ptyd 重启：${pty} → ${ptydPid()}`);
    await agree('ptyd 重启后，旧终端都不在了，但磁盘记录着它们（API 终端列表 / GET /api/restore）', async () => ({
      script: { terminals: 0, offered: 4 },
      api: { terminals: (await api('GET', `/api/terminals?ws=${ws.id}`)).length, offered: (await api('GET', `/api/restore?ws=${ws.id}`)).count },
    }), { timeout: 30000 });
    // The page is still open. It must offer the restore without a reload.
    await untilUI(`!!document.querySelector('.restore-bar')`, 'ptyd 重启后页面出现「恢复」提示条（不用刷新页面）', 20000);
    ok((await ev(`document.querySelector('.restore-bar').textContent`)).includes('4 个 Agent'), '提示条写明 4 个 Agent');
    await shot('07-ptyd-restart-restore-bar');
    await clickEl(`document.querySelector('.restore-bar .btn.primary')`);
    await untilUI(`!document.querySelector('.restore-bar')`, '点「恢复」后提示条消失', 30000);
    outage = false;
    const strip = (w) => ({ agents: w.agents, tasks: w.tasks, race: w.race, queues: w.queues, worktrees: w.worktrees });
    // The resumed CLI retains the interrupted mark for the turn killed with ptyd.
    const expected = strip(before);
    for (const run of workingAtKill) expected.agents[run] = { ...expected.agents[run], state: 'done', interrupted: true };
    await agree('恢复之后：被打断的 planner 显示已中断，其余 Agent 状态不变，任务/race/worktree 没变，leader 已投递的消息不重发', async () => ({ script: expected, api: strip(await world()) }), { timeout: 60000 });
    await agree('恢复之后界面与 API 一致', async () => {
      const cards = await agentCards();
      const rows = await uiAgentRows();
      return { api: Object.fromEntries(cards.map((c) => [c.terminal, dotOf(c)])), ui: Object.fromEntries(rows.map((r) => [r.terminal, r.dot])) };
    }, { timeout: 30000 });
    await agree('恢复后 planner 的中断标记与中文标签（API / 侧栏）', async () => {
      const card = (await agentCards()).find((c) => c.run === AGENTS.planner.run);
      const row = (await uiAgentRows()).find((r) => r.terminal === card?.terminal);
      return { script: { text: '已中断', interrupted: true, dot: 'interrupted' },
        api: { text: card?.stateText, interrupted: card?.interrupted, dot: card && dotOf(card) },
        ui: { text: row?.label?.includes('已中断') ? '已中断' : row?.label, dot: row?.dot } };
    });
    // The restore gave every Agent a new terminal; the run ids are the same.
    const cardsNow = await agentCards();
    const termOf = (run) => cardsNow.find((c) => c.run === run)?.terminal;
    leaderTerm = termOf(leaderRun);
    for (const a of Object.values(AGENTS)) a.term = termOf(a.run) || a.term;
    ok(!!leaderTerm && Object.values(AGENTS).every((a) => !!termOf(a.run)), '恢复后每个 Agent 有了新的终端，run id 不变');
    await shot('07-after-ptyd-restore');
  }

  // ---------------------------------------- 7. Mac sleep: websocket cut
  const tokens = (n) => ev(`import('/js/usage.js').then((m) => m.formatTokens(${Number(n) || 0}) || '0')`);
  // 「今日 N · 缓存 P%」 computed from the API bucket (US-03): N leaves cache
  // reads out, P is cache reads over the whole prompt.
  const indicatorLabel = async (t) => {
    const prompt = t.input + t.cacheRead + t.cacheWrite;
    return '今日 ' + await tokens(t.input + t.output + t.cacheWrite) + (prompt > 0 ? ` · 缓存 ${Math.round((t.cacheRead * 100) / prompt)}%` : '');
  };
  const termText = (term) => ev(`(() => { const p = __loom.term.allPanes().find((x) => x.id === ${JSON.stringify(term)}); if (!p?.term) return ''; const b = p.term.buffer.active; const out = []; for (let i = 0; i < b.length; i++) out.push(b.getLine(i)?.translateToString(true) || ''); return out.join('\\n'); })()`);
  // A lost link is a compact marker in the pane header, or in the tab when the
  // pane has no header (OR-021); never a banner over the terminal output.
  const linkNotices = () => ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal' && p.linkCurrent).map((p) => p.id)`);
  const visibleLinkMark = (term) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(term)}); if (!p) return null;
    const tab = document.querySelector('#center .tab[data-tab="' + p.el.closest('.term-tabview')?._tab?.id + '"] .tab-link-state');
    const m = [p.linkChip, tab].find((e) => e?.checkVisibility());
    const banners = [...p.el.querySelectorAll('.pane-banner')].filter((b) => b.checkVisibility() && b.textContent).length;
    return m ? { text: m.textContent, title: m.title, banners } : { text: '', title: '', banners }; })()`);
  if (step(`页面的 websocket 断开 ${SLEEP_SECONDS} 秒（Mac 睡眠），期间世界在变；醒来后点「重连」`)) {
    const T = TASKS;
    const six = Object.values(T);
    await openSession(leaderRun);
    const channelBefore = await ev(`(() => { const e = document.querySelector('.sb-item.channels'); return { text: e?.textContent, hidden: e?.hidden }; })()`);
    const asleep = Date.now();
    outage = true;
    proxy.cut();
    // While the Mac sleeps: t1 finishes, t2 (--after t1) runs and finishes, t3 finishes.
    fs.writeFileSync(path.join(CTL, 'g1'), '');
    fs.writeFileSync(path.join(CTL, 'g3'), '');
    await until(() => { const st = cliTaskStates(); return st[T.t1] === 'done' && st[T.t2] === 'done' && st[T.t3] === 'done'; }, '睡眠期间 t1 / t2 / t3 在 Argo 里完成', 60000);
    await untilUI(`/断开|重连|连接中|等待开发机/.test(document.querySelector('.sb-item .conn-dot')?.parentElement?.textContent || '')`, '连接指示明确显示断开或重连中', 30000);
    ok(/断开|重连|连接中|等待开发机/.test(await connText()), '断线期间连接指示明确显示断开或重连中');
    await agree('Argo 断线时通道保持上次状态，不冒充通道异常或连接指示', async () => ({
      script: { ...channelBefore, stopped: false, fault: false },
      ui: await ev(`(() => { const e = document.querySelector('.sb-item.channels'); return { text: e?.textContent, hidden: e?.hidden, stopped: e?.classList.contains('stopped'), fault: e?.classList.contains('channel-fault') }; })()`),
    }));
    await agree('断线期间每个终端窗格都有链路提示（页面里所有终端）', async () => ({
      script: (await ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id).sort()`)),
      ui: (await linkNotices()).sort(),
    }), { timeout: 15000 });
    // The minute timer fires while the Mac sleeps: the read fails and the status bar says so.
    await ev(`import('/js/usagestats.js').then((m) => m.load(true))`);
    await agree('断线期间状态栏「今日」明说读取失败（界面）', async () => ({ script: { failed: true }, ui: { failed: (await ev(`document.querySelector('.sb-item.usage')?.textContent || ''`)).includes('—') } }), { timeout: 15000 });
    await shot('08-websocket-cut');
    // Session details reload on Agent events. Explicitly read during the outage,
    // as above for usage, instead of relying on an event arriving after the cut.
    await reloadSession(leaderRun);
    // A failed team-card read clears task states and shows its connection error.
    await agree('断线期间团队卡片明说「无法连接 Argo」，不显示可能过期的任务状态', async () => ({
      script: { error: true, tasks: 0 },
      ui: { error: (await ev(`${sessionInfo}?.textContent || ''`)).includes('无法连接 Argo'), tasks: Object.keys(await uiTaskStates()).length },
    }), { timeout: 15000 });
    // What the user sees on the terminal itself: a visible marker that says the link is down, nothing over the output.
    await showTerminal(AGENTS.planner.term, 'root:' + notes);
    await agree('断线期间看着终端：窗格头部（或标签）提示连接中断，终端内容上没有浮层（界面）', async () => {
      const m = await visibleLinkMark(AGENTS.planner.term);
      return { script: { down: true, title: true, banners: 0 }, ui: { down: /重连|等待开发机|状态未知/.test(m?.text || ''), title: /连接中断|状态未知/.test(m?.title || ''), banners: m?.banners } };
    }, { timeout: 15000 });
    await shot('08-websocket-cut-terminal');
    await sleep(Math.max(0, SLEEP_SECONDS * 1000 - (Date.now() - asleep)));
    proxy.restore();
    await sleep(3000);
    const reconnect = `document.querySelector('.sb-item[data-key="reconnect"], .sb-item .conn-dot')?.closest('button')`;
    if (await ev(`!!(${reconnect})`)) await clickEl(reconnect);
    await agree('醒来后手动或自动重连：状态栏回到已连接', async () => {
      if (await ev(`!!document.querySelector('.sb-item.stopped[data-key="reconnect"]')`)) {
        await clickEl(`document.querySelector('.sb-item.stopped[data-key="reconnect"]')`);
      }
      return { script: { conn: '已连接' }, ui: { conn: await connText() } };
    }, { timeout: 40000 });
    outage = false;
    await agree('醒来后：状态栏「今日」不再停在读取失败，与用量接口一致（API / 界面）', async () => ({
      api: { label: await indicatorLabel((await api('GET', '/api/usage/summary?days=7')).today) },
      ui: { label: (await ev(`document.querySelector('.sb-item.usage')?.textContent || ''`)).trim() },
    }), { timeout: 15000 });
    await openSession(leaderRun);
    await agree('醒来后：任务进程状态（argo task list / API / 团队卡片）', async () => ({
      cli: pick(cliTaskStates(), six),
      api: pick(await apiTaskStates(), six),
      ui: pick(await uiTaskStates(), six),
    }), { timeout: 30000 });
    await agree('醒来后：Agent 状态点（API 卡片 / 侧栏）', async () => {
      const cards = await agentCards();
      const rows = await uiAgentRows();
      return { api: Object.fromEntries(cards.map((c) => [c.terminal, dotOf(c)])), ui: Object.fromEntries(rows.map((r) => [r.terminal, r.dot])) };
    }, { timeout: 30000 });
    await agree('醒来后：终端窗格不再显示连接中断', async () => ({ script: { notices: [], mark: '' }, ui: { notices: await linkNotices(), mark: (await visibleLinkMark(AGENTS.planner.term))?.text } }), { timeout: 30000 });
    // the terminal streams are live again: input typed in the page reaches the Agent
    await showTerminal(AGENTS.planner.term, 'root:' + notes);
    await page.send('Input.insertText', { text: '睡醒后继续' });
    await key('Enter');
    await agree('醒来后在终端里输入：Agent 收到（终端画面 / API userTurns / transcript）', async () => {
      const team = await api('GET', '/api/agents/' + AGENTS.planner.run);
      const last = (arr) => arr[arr.length - 1];
      return {
        script: '睡醒后继续',
        ui: (await termText(AGENTS.planner.term)).includes('睡醒后继续') ? '睡醒后继续' : 'not on screen',
        api: last((team.userTurns || []).map((t) => plain(t.text))),
        disk: last(userPrompts(AGENTS.planner.run).map(plain)),
      };
    }, { timeout: 30000 });
    await shot('08-after-wake');
  }

  // ------------------------------------ 8. race: results, pick, merge
  const raceNumbersUI = () => ev(`(() => { const h = [...document.querySelector('.dialog.race-dialog .race-table thead').rows[0].cells].map((c) => c.textContent.trim());
    const col = (t) => h.indexOf(t);
    return Object.fromEntries([...document.querySelectorAll('.dialog.race-dialog .race-table tbody tr')].map((r) => [r.dataset.member, { commits: +r.cells[col('提交')].textContent, files: +r.cells[col('文件')].textContent, change: r.cells[col('+/−')].textContent }])); })()`);
  const raceNumbersDisk = (view) => Object.fromEntries(view.members.map((m) => {
    const lines = git(orders, 'diff', '--numstat', `${view.baseCommit}..${m.branch}`).split('\n').filter(Boolean).map((l) => l.split('\t'));
    return [m.name, { commits: +git(orders, 'rev-list', '--count', `${view.baseCommit}..${m.branch}`), files: lines.length, change: `+${lines.reduce((n, l) => n + +l[0], 0)} −${lines.reduce((n, l) => n + +l[1], 0)}` }];
  }));
  const raceStatusText = () => ev(`document.querySelector('.dialog.race-dialog .race-status')?.textContent || ''`);
  if (step('race：成员做完、检查出结果；选胜者先被后继任务挡住，修好后选定并合并')) {
    fs.writeFileSync(path.join(CTL, 'race'), '');
    await openSession(leaderRun);
    await untilUI(`!!${sessionInfo}?.querySelector('.team-group .race-group-head button')`, '对比按钮加载', 10000);
    await ev(`${sessionInfo}.querySelector('.team-group .race-group-head button').click()`);
    await untilUI(`document.querySelectorAll('.dialog.race-dialog .race-table tbody tr').length === 3`, '对比弹层打开', 10000);
    const done = (check) => ({ state: 'done', outcome: 'reported_done', check });
    await agree('race 成员结束、检查出结果：cc、cd 通过，cx 没有它们的文件所以失败（race status / API / 对比弹层）', async () => ({
      script: { fakecc: done('passed'), fakecd: done('passed'), fakecx: done('failed') },
      cli: raceStates(raceStatusCLI()),
      api: raceStates(await api('GET', '/api/tasks/race/day-race')),
      ui: await uiRaceStates(),
    }), { timeout: 90000 });
    const view = await api('GET', '/api/tasks/race/day-race');
    const one = { commits: 1, files: 1, change: '+1 −0' };
    await agree('race 每个成员的提交数 / 文件数 / +−（API / 对比弹层 / git 磁盘）', async () => ({
      script: { fakecc: one, fakecd: one, fakecx: one },
      api: Object.fromEntries(view.members.map((m) => [m.name, { commits: m.commits, files: m.total.files, change: `+${m.total.added} −${m.total.deleted}` }])),
      ui: await raceNumbersUI(),
      disk: raceNumbersDisk(view),
    }));
    await shot('09-race-settled');

    // The user asked fakecd for one more thing: its follow-up task still uses the worktree.
    const sent = runAs({ LOOM_RUN_ID: leaderRun }, 'task', 'send', RACE.fakecd, '-t', '再补一个单测 [fake {"hold":"s1"}]');
    if (sent.status !== 0) throw new Error('task send: ' + sent.stdout + sent.stderr);
    const follow = sent.stdout.trim().split('\n')[0].trim();
    await until(() => listTasks().find((t) => t.id === follow)?.status === 'running', 'fakecd 的后继任务在跑', 30000);
    ok(listTasks().find((t) => t.id === follow).worktree.path === view.members.find((m) => m.name === 'fakecd').path, '后继任务用的是 fakecd 的同一个 worktree');
    ok(git(orders, 'status', '--porcelain') === '', '合并前：orders 主检出是干净的');
    const head0 = git(orders, 'rev-parse', 'main');
    expectedErrors.push(/status of 409 .*\/api\/tasks\/race\/day-race\/pick$/); // the refusal this step provokes (the browser logs every non-2xx)

    await clickEl(`document.querySelector('.dialog.race-dialog tr[data-member="fakecc"] button[aria-label="选 fakecc"]')`);
    await untilUI(`!!document.querySelector('.race-pick-dialog')`, '「选它」确认框', 10000);
    await agree('确认框列出将删除的败者 worktree，合并默认不勾（API / 界面 / git worktree list）', async () => ({
      script: { remove: view.members.filter((m) => m.name !== 'fakecc').map((m) => fs.realpathSync(m.path)).sort(), merge: false, note: '不合并：不会动你的仓库检出' },
      ui: await ev(`({ remove: [...document.querySelectorAll('.race-pick-dialog .race-plan code')].map((c) => c.textContent).sort(), merge: document.getElementById('race-merge').checked, note: document.querySelector('.race-merge-note').textContent })`).then((u) => ({ ...u, remove: u.remove.map((x) => fs.realpathSync(x)).sort() })),
      disk: { remove: raceWorktrees(orders).filter((x) => raceMemberOf(x) !== 'fakecc') },
    }));
    await clickEl(`document.getElementById('race-merge')`);
    ok((await ev(`document.querySelector('.race-merge-note').textContent`)).includes('会合并到 main'), '勾上合并之后说明「会合并到 main」');
    await shot('09-race-pick-dialog');
    await clickEl(`[...document.querySelectorAll('.race-pick-dialog button')].find((b) => b.textContent.trim() === '选它')`);
    await untilUI(`!!document.querySelector('.race-pick-dialog .error-text')?.textContent`, '被后继任务挡住时，错误留在确认框里', 15000);
    const refusal = await ev(`document.querySelector('.race-pick-dialog .error-text').textContent`);
    ok(refusal.includes('fakecd'), '拒绝原因点名 fakecd：' + refusal.slice(0, 160));
    const cliRefused = run('task', 'race', 'pick', 'day-race', 'fakecc', '--merge');
    const apiRefused = await api('POST', '/api/tasks/race/day-race/pick', { member: 'fakecc', merge: true }, { allow: [409] });
    await shot('09-race-pick-refused');
    await agree('被拒绝的 pick 什么都没改（race status / API / 对比弹层 / git）', async () => {
      const v = raceStatusCLI(), a = await api('GET', '/api/tasks/race/day-race');
      return {
        script: { cliExit: 1, apiStatus: 409, winner: '', worktrees: 4, head: head0, branches: 3 },
        cli: { cliExit: cliRefused.status, apiStatus: apiRefused.status, winner: v.winner || '', worktrees: raceWorktrees(orders).length + 1, head: git(orders, 'rev-parse', 'main'), branches: v.members.length },
        api: { winner: a.winner || '' },
        ui: { winner: /已选择/.test(await raceStatusText()) ? 'picked' : '' },
        disk: { head: git(orders, 'rev-parse', 'main'), worktrees: raceWorktrees(orders).length + 1, branches: git(orders, 'for-each-ref', 'refs/heads/race/day-race/').split('\n').filter(Boolean).length },
      };
    });

    // The follow-up ends; the same dialog, one more click.
    fs.writeFileSync(path.join(CTL, 's1'), '');
    await until(() => listTasks().find((t) => t.id === follow)?.status === 'done', 'fakecd 的后继任务结束', 30000);
    await clickEl(`[...document.querySelectorAll('.race-pick-dialog button')].find((b) => b.textContent.trim() === '选它')`);
    await untilUI(`!document.querySelector('.race-pick-dialog')`, '选定后确认框关闭', 30000);
    await agree('选定并合并：胜者与合并提交（race status / API / 对比弹层 / git）', async () => {
      const v = raceStatusCLI(), a = await api('GET', '/api/tasks/race/day-race');
      const text = await raceStatusText();
      const head = git(orders, 'rev-parse', 'main');
      const parents = git(orders, 'rev-list', '--parents', '-n1', 'main').split(' ').slice(1);
      return {
        script: { winner: 'fakecc', merged: true },
        cli: { winner: v.winner, merged: !!v.merged?.commit && v.merged.commit === head },
        api: { winner: a.winner, merged: !!a.merged?.commit && a.merged.commit === head },
        ui: { winner: text.match(/已选择 (\S+?)，/)?.[1], merged: text.includes(`已合并到 main（${head.slice(0, 8)}）`) },
        disk: { winner: parents.length === 2 && git(orders, 'rev-parse', 'race/day-race/fakecc') === parents[1] ? 'fakecc' : 'other:' + parents.join(','), merged: fs.existsSync(path.join(orders, 'fakecc.txt')) && fs.readFileSync(path.join(orders, 'fakecc.txt'), 'utf8') === 'by fakecc\n' },
      };
    }, { timeout: 30000 });
    await agree('选定之后的 worktree 与分支：败者的 worktree 删了，三个分支都在（race status / 对比弹层 / git）', async () => {
      const a = await api('GET', '/api/tasks/race/day-race');
      return {
        script: { worktrees: ['fakecc'], branches: ['race/day-race/fakecc', 'race/day-race/fakecd', 'race/day-race/fakecx'] },
        api: { worktrees: a.members.filter((m) => !m.worktreeRemoved).map((m) => m.name).sort(), branches: a.members.map((m) => m.branch).sort() },
        ui: { worktrees: await ev(`(() => { const h = [...document.querySelector('.dialog.race-dialog .race-table thead').rows[0].cells].map((c) => c.textContent.trim()); const k = h.indexOf('未提交');
          return [...document.querySelectorAll('.dialog.race-dialog .race-table tbody tr')].filter((r) => r.cells[k].textContent.trim() !== '—').map((r) => r.dataset.member).sort(); })()`) },
        disk: { worktrees: raceWorktrees(orders).map(raceMemberOf), branches: git(orders, 'for-each-ref', '--format=%(refname:short)', 'refs/heads/race/day-race/').split('\n').filter(Boolean).sort() },
      };
    }, { timeout: 30000 });
    await shot('09-race-picked');
    await ev(`document.querySelector('.dialog.race-dialog header button')?.click()`);
    await untilUI(`!document.querySelector('.dialog.race-dialog')`, '关闭对比弹层', 5000);
  }

  // --------------------------- 9. Project task: focus, create, retire
  const wsRecord = async () => (await api('GET', '/api/workspaces')).find((w) => w.id === ws.id);
  const storeFile = () => JSON.parse(fs.readFileSync(path.join(base, 'config', 'loom', 'workspaces.json'), 'utf8'));
  const topDialog = `[...document.querySelectorAll('.dialog')].pop()`;
  const dialogButton = (label) => `[...${topDialog}.querySelectorAll('button')].find((b) => b.textContent.trim() === ${JSON.stringify(label)})`;
  const focusPicker = async (extra) => {
    await ev(`__loom.agents.closeDrawer()`);
    await rightClickEl(`document.querySelector('.ws-row[data-ws=${JSON.stringify(ws.id)}]')`);
    await untilUI(`!!document.querySelector('.menu')`, '工作区菜单', 10000);
    await clickEl(`[...document.querySelectorAll('.menu [role=menuitem]')].find((e) => /添加仓库|管理关注仓库/.test(e.textContent))`);
    await untilUI(`!!document.querySelector('.dialog .focus-row')`, '「关注仓库」对话框', 10000);
    for (const root of extra) await clickEl(`document.querySelector('.dialog .focus-row[data-root=${JSON.stringify(root)}] input')`);
    await clickEl(dialogButton('保存关注'));
    await untilUI(`!document.querySelector('.dialog')`, '关注仓库对话框关闭', 10000);
  };
  if (step('Project 任务：Workspace 关注目录、命令面板新建任务、有未提交改动时从目录窗口退役')) {
    // 9a. the Workspace picks the directories it works in
    const mains = [orders, billing, notes];
    await focusPicker(mains);
    await agree('Workspace 关注的三个目录（API / 界面 / 磁盘 workspaces.json）', async () => ({
      script: [...mains].sort(),
      api: [...((await wsRecord()).focus || [])].sort(),
      ui: [...(await ev(`__loom.app.ws.focus || []`))].sort(),
      disk: [...(storeFile().workspaces.find((w) => w.id === ws.id)?.focus || [])].sort(),
    }));

    // 9b. 「新建任务…」 from the command palette: one name, one worktree per repo
    await key('P', { meta: true, shift: true });
    await untilUI(`!!document.querySelector('#overlays input')`, '命令面板', 10000);
    await page.send('Input.insertText', { text: '新建任务' });
    await sleep(400);
    await key('Enter');
    await untilUI(`!!document.getElementById('nt-name')`, '「新建任务」对话框', 10000);
    await agree('新建任务对话框的仓库名按当前 Git 状态推导', async () => ({
      script: { [orders]: 'orders', [billing]: 'billing' },
      api: Object.fromEntries((await wsRecord()).roots.filter((r) => mains.includes(r.path) && r.repo).map((r) => [r.path, r.name])),
      ui: await ev(`Object.fromEntries([...document.querySelectorAll('.dialog .repo-row')].map((r) => [r.querySelector('input').value, r.querySelector('.nm').textContent]))`),
    }));
    await ev(`document.getElementById('nt-name').focus()`);
    await page.send('Input.insertText', { text: 'revamp' });
    for (const repo of [orders, billing]) await clickEl(`document.querySelector('.dialog .repo-pick input[value=${JSON.stringify(repo)}]')`);
    await clickEl(dialogButton('创建'));
    await untilUI(`!document.querySelector('.dialog')`, '新建任务对话框关闭', 30000);
    const taskRoots = [path.join(path.dirname(orders), 'worktrees', 'revamp'), path.join(path.dirname(billing), 'worktrees', 'revamp')];
    await agree('Project 任务 revamp：两个 worktree 和同名分支（API / 界面 / git）', async () => {
      const task = ((await wsRecord()).tasks || []).find((t) => t.name === 'revamp');
      const uiTask = (await ev(`__loom.app.ws.tasks || []`)).find((t) => t.name === 'revamp');
      return {
        script: { roots: [...taskRoots].sort(), retired: false, branches: ['revamp', 'revamp'] },
        api: { roots: [...(task?.roots || [])].sort(), retired: !!task?.retired },
        ui: { roots: [...(uiTask?.roots || [])].sort(), retired: !!uiTask?.retired },
        disk: { roots: [orders, billing].map((r) => path.join(path.dirname(r), 'worktrees', 'revamp')).filter((p) => fs.existsSync(path.join(p, '.git'))).sort(), branches: [orders, billing].map((r) => git(r, 'rev-parse', '--abbrev-ref', 'revamp')) },
      };
    }, { timeout: 30000 });

    // 9c. creation already focuses the task in this workspace; no picker step.
    await agree('新任务自动关注：API / 页面 / 磁盘立即包含两个 worktree', async () => ({
      script: [...mains, ...taskRoots].sort(),
      api: [...((await wsRecord()).focus || [])].sort(),
      ui: [...(await ev(`__loom.app.ws.focus || []`))].sort(),
      disk: [...(storeFile().workspaces.find((w) => w.id === ws.id)?.focus || [])].sort(),
    }));
    fs.writeFileSync(path.join(taskRoots[0], 'wip.txt'), '还没提交\n');
    await ev('void __loom.sidebar.openDirectories(__loom.app.ws)');
    await untilUI(`!!document.querySelector('.dialog .directory-entry')`, '「选择工作目录」窗口', 10000);
    const rowsOf = () => ev(`[...document.querySelectorAll('.dialog .directory-list .directory-entry')].map((e) => e.querySelector('.directory-label span')?.textContent + ' | ' + e.querySelector('.directory-label small')?.textContent)`);
    const taskRows = async () => Object.fromEntries((await rowsOf()).map((r) => r.split(' | ')).filter(([name, detail]) => name === 'revamp' || ['orders', 'billing'].includes(name) && detail === 'revamp'));
    await agree('目录窗口里的任务行：任务和它的两个仓库，都在 revamp 分支上（工作区 tasks / 界面）', async () => ({
      script: { revamp: 'revamp', orders: 'revamp', billing: 'revamp' },
      ui: await taskRows(),
    }));
    // D65: the repositories' other linked worktrees (earlier tasks) are listed
    // too, so count the rows on the main checkout and on the revamp branch.
    await agree('同一仓库在主检出与任务子行同名', async () => {
      const rows = (await rowsOf()).map((r) => r.split(' | '));
      const on = (name) => rows.filter(([n, d]) => n === name && (d === 'main' || d === 'revamp')).map(([, d]) => d).sort();
      return { script: { orders: ['main', 'revamp'], billing: ['main', 'revamp'] }, ui: { orders: on('orders'), billing: on('billing') } };
    });
    await shot('10-directories-with-task');
    await rightClickEl(`[...document.querySelectorAll('.dialog .directory-entry')].find((e) => e.querySelector('.directory-label span')?.textContent === 'revamp')`);
    await untilUI(`!!document.querySelector('.menu')`, '任务的右键菜单', 5000);
    await clickEl(`[...document.querySelectorAll('.menu [role=menuitem], .menu button')].find((b) => b.textContent.includes('退役任务'))`);
    await untilUI(`document.querySelectorAll('.dialog').length === 2`, '退役确认框', 10000);
    const dirtyOnDisk = [orders, billing].map((r) => path.join(path.dirname(r), 'worktrees', 'revamp')).map((p) => git(p, 'status', '--porcelain').split('\n').filter(Boolean).length);
    await agree('退役确认框列出的未提交改动（读改动接口 / 界面 / git status）', async () => {
      const ch = await api('GET', `/api/workspaces/${ws.id}/tasks/revamp/changes`);
      const text = await ev(`${topDialog}.innerText`);
      return {
        script: { dirty: 1, files: ['wip.txt'] },
        api: { dirty: ch.worktrees.filter((w) => w.count > 0).length, files: ch.worktrees.flatMap((w) => (w.files || []).map((f) => path.basename(f.path))) },
        ui: { dirty: +(text.match(/(\d+) 个 worktree 还有未提交/)?.[1] || 0), files: text.includes('wip.txt') ? ['wip.txt'] : [] },
        disk: { dirty: dirtyOnDisk.filter((n) => n > 0).length, files: git(taskRoots[0], 'status', '--porcelain').split('\n').filter(Boolean).map((l) => l.slice(3)) },
      };
    });
    await shot('10-retire-confirm');
    await clickEl(dialogButton('退役任务分组'));
    await untilUI(`document.querySelectorAll('.dialog').length === 1`, '确认框关闭', 15000);
    await agree('退役之后：任务标 retired，目录窗口不再列它（API / 界面）', async () => {
      const task = ((await wsRecord()).tasks || []).find((t) => t.name === 'revamp');
      const hidden = storeFile().projects.find((p) => p.id === ws.projectId)?.hiddenTasks || [];
      const listed = (await rowsOf()).some((r) => r.startsWith('revamp | '));
      return {
        script: { retired: true, listed: false },
        api: { retired: !!task?.retired, listed: false },
        ui: { retired: !!(await ev(`__loom.app.ws.tasks.find((t) => t.name === 'revamp')?.retired`)), listed },
        disk: { retired: hidden.includes('revamp') },
      };
    });
    await clickEl(`document.querySelector('.dialog .directory-retired input')`);
    await agree('「显示已退役任务」：任务回到目录窗口，并看得出它已退役', async () => ({
      script: { revamp: '已退役' },
      ui: { revamp: (await rowsOf()).find((r) => r.startsWith('revamp | '))?.includes('已退役') ? '已退役' : (await rowsOf()).find((r) => r.startsWith('revamp | ')) },
    }));
    await shot('10-task-retired');
    await agree('退役不删任何东西：worktree、分支、未提交文件还在（git worktree list / 分支 / 磁盘）', async () => ({
      script: { worktrees: [true, true], branches: [true, true], wip: '还没提交\n', nameUsed: true },
      disk: {
        worktrees: [orders, billing].map((r) => worktrees(r).includes(fs.realpathSync(path.join(path.dirname(r), 'worktrees', 'revamp')))),
        branches: [orders, billing].map((r) => git(r, 'branch', '--list', 'revamp') !== ''),
        wip: fs.readFileSync(path.join(taskRoots[0], 'wip.txt'), 'utf8'),
        nameUsed: JSON.stringify(JSON.parse(fs.readFileSync(path.join(base, 'config', 'loom', 'retired-tasks.json'), 'utf8'))).includes('revamp'),
      },
    }));
    const again = await api('POST', `/api/workspaces/${ws.id}/tasks`, { name: 'revamp', repos: [orders] }, { allow: [409] });
    ok(again.status === 409 && typeof again.body?.suggestion === 'string' && again.body.suggestion !== 'revamp', '同名再建：409 并给出新名字 ' + again.body?.suggestion);
    const twice = await api('DELETE', `/api/workspaces/${ws.id}/tasks/revamp`, undefined, { allow: [404] });
    ok(twice.status === 404, '再退役一次：404');
    await ev(`document.querySelector('.dialog header button')?.click()`);
    await untilUI(`!document.querySelector('.dialog')`, '关闭目录窗口', 5000);
  }

  // -------------------------- 10. close two terminals, ⌘⇧T; history search
  const termsAPI = async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).filter((t) => t.alive);
  const paneIds = () => ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id)`);
  const closedList = () => ev(`JSON.parse(localStorage.getItem('loom.closed.self.' + __loom.app.wsId) || '[]')`);
  const manifestIds = () => { try { return JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'ptyd-v1-terminals.json'), 'utf8')).terminals.map((t) => t.id); } catch { return []; } };
  const nativeSession = (run) => { try { return JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', run, 'binding.json'), 'utf8')).session_id; } catch { return ''; } };
  const confirmButton = (label) => `[...document.querySelectorAll('.dialog button')].find((b) => b.textContent.trim() === ${JSON.stringify(label)})`;
  // ST-09: an Agent asks before it closes; an idle Shell closes at once.
  async function closeViaUI(term, ctx, { asks }) {
    await showTerminal(term, ctx);
    await ev(`(() => { const p = document.querySelector('.pane[data-term="${term}"] .xterm-host'); const r = p.getBoundingClientRect(); p.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, shiftKey: true, clientX: r.left + 40, clientY: r.top + 40 })); })()`);
    await clickEl(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((b) => b.textContent.includes('关闭终端'))`);
    if (asks) {
      await untilUI(`!!${confirmButton('结束并关闭')}`, '关闭确认框', 5000);
      await clickEl(confirmButton('结束并关闭'));
    }
    await untilUI(`!document.querySelector('.pane[data-term="${term}"]')`, '关闭后窗格消失', 10000);
    if (!asks) ok(!(await ev(`!!${confirmButton('结束并关闭')}`)), '空闲 Shell 直接关闭，不弹确认框');
  }
  const focusedTerm = () => ev(`document.activeElement?.closest?.('.pane')?.dataset?.term || ''`);
  if (step('关掉两个终端（一个 Shell、一个 Agent），⌘⇧T 依次重开')) {
    if (await ev('__loom.app.ui.ctx') !== 'root:' + notes) await ev(`__loom.switchContext(${JSON.stringify('root:' + notes)})`);
    const before = new Set((await termsAPI()).map((t) => t.id));
    ok(await ev(`(async () => !!(await __loom.term.newTerminal(${JSON.stringify(notes)})))()`), '页面新建了一个 Shell');
    const shell = (await termsAPI()).find((t) => !before.has(t.id) && !t.agent);
    ok(!!shell, 'Shell 终端建好：' + shell?.id);
    const planner = AGENTS.planner;
    const sid = nativeSession(planner.run);
    ok(/^[0-9a-f-]{36}$/.test(sid), 'planner 的原生会话 id（磁盘 binding.json）：' + sid);
    const turnsBefore = userPrompts(planner.run).map(plain);

    await closeViaUI(planner.term, 'root:' + notes, { asks: true });
    await closeViaUI(shell.id, 'root:' + notes, { asks: false });
    await agree('关掉两个终端：终端列表 / 窗格 / ptyd 清单都没有了，「最近关闭」按新旧记下两条（API / 界面 / 磁盘）', async () => ({
      script: { gone: true, recorded: ['shell', 'agent'], agentSession: sid },
      api: { gone: !(await termsAPI()).some((t) => [planner.term, shell.id].includes(t.id)), agentSession: nativeSession(planner.run) },
      ui: { gone: !(await paneIds()).some((id) => [planner.term, shell.id].includes(id)), recorded: (await closedList()).map((r) => r.kind), agentSession: (await closedList()).find((r) => r.kind === 'agent')?.session },
      disk: { gone: !manifestIds().some((id) => [planner.term, shell.id].includes(id)), agentSession: transcriptRecords(planner.run).length ? sid : '' },
    }), { timeout: 15000 });
    // the list the user can open
    await key('P', { meta: true, shift: true });
    await untilUI(`!!document.querySelector('#overlays input')`, '命令面板', 10000);
    await page.send('Input.insertText', { text: '最近关闭' });
    await sleep(400);
    await key('Enter');
    await untilUI(`document.querySelectorAll('.dialog .closed-row').length === 2`, '「最近关闭的终端」两行', 10000);
    await agree('「最近关闭的终端」窗口：两行，新的在前（界面 / 记录）', async () => ({
      script: ['终端', 'Agent'],
      ui: (await ev(`[...document.querySelectorAll('.dialog .closed-row .sub')].map((e) => e.textContent)`)).map((t) => (t.startsWith('终端') ? '终端' : 'Agent')),
      disk: (await closedList()).map((r) => (r.kind === 'shell' ? '终端' : 'Agent')),
    }));
    await shot('11-recently-closed');
    await key('Escape');
    await untilUI(`!document.querySelector('.dialog')`, '关闭窗口', 5000);

    // ⌘⇧T: the newest first (the Shell), then the Agent resumes its native session
    await key('T', { meta: true, shift: true });
    await agree('⌘⇧T 第一次：重开 Shell，在原来的目录，窗格拿到焦点（API / 界面）', async () => {
      const t = (await termsAPI()).find((x) => !before.has(x.id) && !x.agent && x.id !== shell.id);
      return {
        script: { reopened: true, cwd: notes, left: ['agent'] },
        api: { reopened: !!t, cwd: t?.cwd, left: (await closedList()).map((r) => r.kind) },
        ui: { reopened: !!t && (await paneIds()).includes(t.id) && (await focusedTerm()) === t.id, cwd: t?.cwd, left: (await closedList()).map((r) => r.kind) },
      };
    }, { timeout: 20000 });
    await key('T', { meta: true, shift: true });
    await agree('⌘⇧T 第二次：Agent 在原生会话上恢复，之前的对话都在（API / 界面 / transcript）', async () => {
      const t = (await termsAPI()).find((x) => x.agent?.session === sid || x.agent?.run === planner.run);
      const team = t ? await api('GET', '/api/agents/' + t.agent.run, undefined, { allow: [404] }) : null;
      return {
        script: { reopened: true, sameSession: true, turns: turnsBefore, left: [] },
        api: { reopened: !!t, sameSession: !!t && nativeSession(t.agent.run) === sid, turns: team?.body ? (team.body.userTurns || []).map((u) => plain(u.text)) : [], left: (await closedList()).map((r) => r.kind) },
        ui: { reopened: !!t && (await paneIds()).includes(t.id), left: (await closedList()).map((r) => r.kind) },
        disk: { turns: t ? userPrompts(t.agent.run).map(plain) : [] },
      };
    }, { timeout: 40000 });
    const back = (await termsAPI()).find((x) => x.agent?.session === sid || x.agent?.run === planner.run);
    AGENTS.planner = { run: back.agent.run, term: back.id };
    await key('T', { meta: true, shift: true });
    await sleep(600);
    ok((await closedList()).length === 0, '再按 ⌘⇧T：没有可重开的了，列表仍是空的');
    await shot('11-reopened');
  }

  if (step('历史会话：正文全文搜索，恢复已结束的 Agent；再按 ⌘⇧T 不会重复启动')) {
    const asker = AGENTS.asker;
    const sid = nativeSession(asker.run);
    ok(/^[0-9a-f-]{36}$/.test(sid), 'asker 的原生会话 id：' + sid);
    await closeViaUI(asker.term, 'root:' + notes, { asks: true });
    await agree('asker 的终端关掉了，会话留在历史里（API 终端 / 记录 / 磁盘 transcript）', async () => ({
      script: { alive: false, recorded: true, transcript: true },
      api: { alive: (await termsAPI()).some((t) => t.id === asker.term) },
      ui: { alive: (await paneIds()).includes(asker.term), recorded: (await closedList()).some((r) => r.session === sid), transcript: true },
      disk: { alive: manifestIds().includes(asker.term), recorded: true, transcript: transcriptRecords(asker.run).length > 0 },
    }), { timeout: 15000 });

    // The shortcut opens the history sidebar; this scenario exercises the
    // full-page vault's search, details and resume flow.
    await ev(`import('/js/session-vault.js').then(m => m.openSessionVault())`);
    await untilUI(`!!document.querySelector('.vault-search')`, '历史会话标签', 10000);
    await ev(`(()=>{const i=document.querySelector('.vault-search');i.value='';i.focus();const m=document.querySelector('select[aria-label="搜索范围"]');m.value='body';m.dispatchEvent(new Event('change',{bubbles:true}));})()`);
    const needle = '收到：CSV';
    await page.send('Input.insertText', { text: needle });
    await untilUI(`!!document.querySelector('.vault-row')`, '正文匹配出现', 20000);
    const hit = (await api('GET', '/api/sessions/search?' + new URLSearchParams({ q: needle, limit: '50' }))).sessions;
    const files = fs.readdirSync(path.join(HOME, '.claude', 'projects'), { recursive: true }).filter((f) => String(f).endsWith('.jsonl')).map((f) => path.join(HOME, '.claude', 'projects', String(f))).filter((f) => fs.readFileSync(f, 'utf8').includes(needle));
    await agree('正文搜索「收到：CSV」命中同一个会话（搜索接口 / 界面 / 磁盘 transcript）', async () => ({
      script: { ids: [sid], snippet: true },
      api: { ids: hit.map((x) => x.id), snippet: hit.some((x) => x.matches.some((m) => m.snippet.includes(needle))) },
      ui: { ids: await ev(`[...document.querySelectorAll('.vault-row')].map((r) => r.dataset.session)`), snippet: (await ev(`[...document.querySelectorAll('.vault-row mark')].map((m) => m.textContent).join('')`)).length > 0 },
      disk: { ids: files.map((f) => path.basename(f, '.jsonl')), snippet: true },
    }));
    await shot('12-history-search');
    // sessions_ux S2: the row's primary button is 「查看」 (read-only); resume is explicit.
    await clickEl(`document.querySelector('.vault-row')`);
    await untilUI(`document.querySelector('.vault-details .session-cli') && document.querySelector('.vault-details').textContent.includes(${JSON.stringify(sid)})`, '命中会话的详情', 10000);
    await clickEl(`[...document.querySelectorAll('.vault-details button')].find((b) => b.textContent === '在原 worktree 恢复')`);
    await untilUI(`!document.querySelector('.session-vault-pane')?.offsetParent`, '恢复后显示原生终端', 20000);
    await agree('恢复：同一个原生会话在新终端里跑起来，原来的对话还在（API / 界面 / transcript）', async () => {
      const live = (await termsAPI()).filter((x) => x.agent?.session === sid || (x.agent && nativeSession(x.agent.run) === sid));
      const t = live[0];
      const team = t ? await api('GET', '/api/agents/' + t.agent.run, undefined, { allow: [404] }) : null;
      return {
        script: { live: 1, turns: ['导出用什么格式'], focused: true },
        api: { live: live.length, turns: team?.body ? (team.body.userTurns || []).map((u) => plain(u.text)) : [] },
        ui: { live: t ? (await paneIds()).filter((id) => id === t.id).length : 0, turns: t ? userPrompts(t.agent.run).map(plain).filter((x) => x !== '') : [], focused: !!t && (await focusedTerm()) === t.id },
      };
    }, { timeout: 40000 });
    const resumed = (await termsAPI()).find((x) => x.agent?.session === sid || (x.agent && nativeSession(x.agent.run) === sid));
    AGENTS.askerOrig = AGENTS.asker; // the run that asked the question (a resume from history is a new run on the same native session)
    AGENTS.asker = { run: resumed.agent.run, term: resumed.id };
    await shot('12-history-resumed');

    // the same Agent is also in 最近关闭: reopening it must not start a second CLI
    const turnsBefore = userPrompts(AGENTS.asker.run).length;
    expectedErrors.push(/status of 409 .*\/api\/sessions\/[\w-]+\/resume$/); // the "already running" answer the page turns into a jump to that terminal
    await key('T', { meta: true, shift: true });
    await agree('⌘⇧T：这个会话已在运行，不再起第二个 CLI，最近关闭的记录清掉（API / 界面 / transcript）', async () => {
      const live = (await termsAPI()).filter((x) => x.agent && nativeSession(x.agent.run) === sid);
      return {
        script: { live: 1, left: 0, focused: true, turns: turnsBefore },
        api: { live: live.length, left: (await closedList()).length, turns: userPrompts(AGENTS.asker.run).length },
        ui: { live: (await paneIds()).filter((id) => live.some((x) => x.id === id)).length, left: (await closedList()).length, focused: (await focusedTerm()) === AGENTS.asker.term },
      };
    }, { timeout: 20000 });
  }

  // ------------------------------------------------------------ 11. usage
  const dayKey = (d) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
  if (step('今日用量统计：状态栏与面板，对账 fake CLI 自己的台账')) {
    const rows = fs.readFileSync(LEDGER, 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l)).filter((r) => r.model !== 'gpt-5-codex' && dayKey(new Date(r.at)) === dayKey(new Date()));
    const sum = (k) => rows.reduce((n, r) => n + r[k], 0);
    const ledgerToday = { input: sum('input'), output: sum('output'), cacheRead: sum('cacheRead'), cacheWrite: sum('cacheWrite'), requests: rows.length };
    ledgerToday.total = ledgerToday.input + ledgerToday.output + ledgerToday.cacheRead + ledgerToday.cacheWrite;
    ok(rows.length > 20, `台账里今天有 ${rows.length} 次 Claude 请求，合计 ${ledgerToday.total} token`);
    const fresh = async () => (await api('GET', '/api/usage/summary?days=7&refresh=1'));
    await until(async () => !(await fresh()).scanning, '用量扫描完成', 60000);
    // the status bar never shows a read failure while the API answers
    await agree('状态栏「今日」没有读取失败', async () => ({ script: { failed: false }, ui: { failed: (await ev(`document.querySelector('.sb-item.usage')?.textContent || ''`)).includes('—'), diag: undefined } }), { timeout: 70000, debug: async () => ev(`document.querySelector('.sb-item.usage')?.title`) });
    await clickEl(`document.querySelector('.sb-item.usage')`);
    await untilUI(`!!document.querySelector('.usage-panel .us-big')`, '用量面板', 15000);
    await clickEl(`[...document.querySelectorAll('.usage-panel button')].find((b) => b.textContent.trim() === '刷新')`);
    // The panel's big figure leaves cache reads out (US-03).
    const shape = async (t) => ({ total: await tokens(t.input + t.output + t.cacheWrite), input: await tokens(t.input), output: await tokens(t.output), cacheRead: await tokens(t.cacheRead), cacheWrite: await tokens(t.cacheWrite), requests: String(t.requests) });
    await agree('今日用量：合计 / 未缓存输入 / 输出 / 缓存读写 / 请求（fake CLI 台账 / API / 面板）', async () => {
      const metrics = await ev(`Object.fromEntries([...document.querySelectorAll('.us-metric')].map((e) => [e.children[0].textContent, e.children[1].textContent]))`);
      const apiToday = (await fresh()).today;
      return {
        script: await shape(ledgerToday),
        disk: await shape(ledgerToday),
        api: await shape(apiToday),
        ui: { total: await ev(`document.querySelector('.us-big')?.textContent`), input: metrics['未缓存输入'], output: metrics['输出'], cacheRead: metrics['缓存读'], cacheWrite: metrics['缓存写'], requests: metrics['请求'] },
      };
    }, { timeout: 40000 });
    await agree('状态栏「今日 N」与面板合计一致（API / 状态栏）', async () => ({
      api: { label: await indicatorLabel((await fresh()).today) },
      ui: { label: (await ev(`document.querySelector('.sb-item.usage')?.textContent || ''`)).trim() },
    }), { timeout: 70000 });
    await agree('今日按模型：全部是 fake 的 sonnet 模型（API / 面板排行）', async () => {
      const by = (await fresh()).byModel;
      return {
        script: { models: ['claude-sonnet-4-5-20250929'] },
        api: { models: by.map((r) => r.name) },
        ui: { models: await ev(`[...document.querySelectorAll('.us-rank')].find((c) => c.querySelector('h4')?.textContent === '按模型')?.querySelectorAll('.us-rank-name') && [...[...document.querySelectorAll('.us-rank')].find((c) => c.querySelector('h4')?.textContent === '按模型').querySelectorAll('.us-rank-name')].map((e) => e.textContent)`) },
      };
    });
    await shot('13-usage-today');
    await key('Escape');
    await untilUI(`!document.querySelector('.usage-panel')`, '关闭用量面板', 5000);
  }

  // ------------------------------------------------------- 12. webhook
  if (step('通知外发：本地假 webhook 收到的数量与内容')) {
    const evs = () => received.map((r) => r.json).filter(Boolean);
    const all = listTasks();
    const doneIds = all.filter((t) => t.status === 'done').map((t) => t.id).sort();
    const failedIds = all.filter((t) => t.status === 'failed').map((t) => t.id).sort();
    const individualDoneIds = all.filter((t) => t.status === 'done' && !t.race).map((t) => t.id).sort();
    const asks = transcriptRecords(AGENTS.asker.run).flatMap((r) => (Array.isArray(r.message?.content) ? r.message.content : [])).filter((c) => c.type === 'tool_use' && c.name === 'AskUserQuestion').length;
    const errs = transcriptRecords(AGENTS.quota.run).filter((r) => r.isApiErrorMessage).length;
    console.log('  通知（agent.*）：' + JSON.stringify(evs().filter((e) => e.event.startsWith('agent.')).map((e) => ({ event: e.event, run: e.run, at: e.at }))));
    ok(doneIds.length === 9 && failedIds.length === 1, `任务记录：${doneIds.length} 个完成、${failedIds.length} 个失败（t1 t2 t3 t4 t6 + 3 个 race 成员 + 1 个后继；t5 额度用完）`);
    // A PTY generation change notifies each interrupted working CLI exactly once.
    const errorsOf = (run) => evs().filter((e) => e.event === 'agent.error' && e.run === run).length;
    await agree('通知数量：task.done / task.failed / agent.question / 额度用完的 agent.error（任务记录与 transcript / 假 webhook 收到的请求）；ptyd 被杀时的 agent.error 恰好一次，只给当时在工作的 Agent', async () => ({
      script: { done: 7, failed: 1, question: 1, quotaError: 1, strangers: 0, interrupted: workingAtKill, restartBody: true, other: 0 },
      cli: { done: individualDoneIds.length + 1, failed: failedIds.length, question: asks, quotaError: errs },
      webhook: {
        done: evs().filter((e) => e.event === 'task.done').length, failed: evs().filter((e) => e.event === 'task.failed').length,
        question: evs().filter((e) => e.event === 'agent.question').length, quotaError: errorsOf(AGENTS.quota.run),
        strangers: evs().filter((e) => e.event === 'agent.error' && e.run !== AGENTS.quota.run && !workingAtKill.includes(e.run)).length,
        interrupted: evs().filter((e) => e.event === 'agent.error' && workingAtKill.includes(e.run)).map((e) => e.run).sort(),
        restartBody: evs().filter((e) => e.event === 'agent.error' && workingAtKill.includes(e.run)).every((e) => e.body === 'ptyd 已重启，Agent 被中断，可在页面恢复'),
        other: evs().filter((e) => !['task.done', 'task.failed', 'agent.question', 'agent.error'].includes(e.event)).length,
      },
    }), { timeout: 60000, debug: async () => evs().filter((e) => e.event.startsWith('agent.')).map((e) => ({ event: e.event, run: e.run, title: e.title, at: e.at, body: (e.body || '').slice(0, 80) })) });
    await agree('两条 ptyd 重启通知的标题均含工作区名和对应 Agent 名，与中断前卡片一致', async () => ({
      script: workingAtKill.map((run) => ({ run, title: `Argo · ${ws.name} · ${titlesAtKill[run]} 出错` })),
      webhook: evs().filter((e) => e.event === 'agent.error' && workingAtKill.includes(e.run))
        .sort((a, b) => a.run.localeCompare(b.run)).map((e) => ({ run: e.run, title: e.title })),
    }));
    await agree('独立任务恰好通知一次（race 成员由整组汇总替代）', async () => ({
      cli: { done: individualDoneIds, failed: failedIds },
      webhook: { done: evs().filter((e) => e.event === 'task.done' && e.taskId).map((e) => e.taskId).sort(), failed: evs().filter((e) => e.event === 'task.failed').map((e) => e.taskId).sort() },
    }));
    await agree('同题比较整组恰好一次汇总，包含三个成员及真实检查结果', async () => {
      const summaries = evs().filter((e) => e.event === 'task.done' && !e.taskId && e.title.includes('day-race'));
      return { script: { count: 1, members: true, checks: true }, webhook: {
        count: summaries.length, members: summaries[0]?.body?.includes('3 个成员：3 完成，0 失败') === true,
        // Passed checks live in the headline; the body lists the non-passing ones.
        checks: summaries[0]?.title?.includes('2 个检查通过') === true && summaries[0]?.body?.includes('检查：失败 1') === true,
      } };
    });
    const one = (event) => evs().find((e) => e.event === event);
    const quest = one('agent.question'), error = evs().find((e) => e.event === 'agent.error' && e.run === AGENTS.quota.run), done = one('task.done'), failed = one('task.failed');
    await agree('通知内容：工作区 / Agent / 标题 / 正文', async () => ({
      script: { ws: ws.id, questionRun: (AGENTS.askerOrig || AGENTS.asker).run, errorRun: AGENTS.quota.run, questionBody: true, errorBody: true, doneTitle: true, doneBody: true, failedBody: true },
      webhook: {
        ws: quest?.ws, questionRun: quest?.run, errorRun: error?.run,
        questionBody: !!quest?.body?.includes('导出用哪个格式？'),
        errorBody: !!error?.body?.includes('usage limit'),
        doneTitle: !!done?.title?.includes('导出需求') && done.title.includes('完成了'),
        doneBody: !!done?.body?.includes('已实现导出'),
        failedBody: !!failed?.body?.includes('usage limit') && !!failed?.title?.includes('失败'),
      },
    }));
    ok(evs().every((e) => typeof e.at === 'string' && !Number.isNaN(Date.parse(e.at))), '每条通知都有 RFC3339 的 at');
    ok(received.every((r) => r.method === 'POST'), '全是 POST');
    // the settings row shows what the server recorded
    const st = (await api('GET', '/api/notify/status')).targets[0];
    await key(',', { meta: true });
    await untilUI(`!!document.querySelector('.settings-host:not([hidden]) .settings-tab')`, '设置页', 10000);
    await clickEl(`[...document.querySelectorAll('.settings-tab')].find((b) => b.textContent.trim() === '通知')`);
    await untilUI(`!!document.querySelector('.nw-row')`, '通知外发的目标行', 10000);
    await agree('设置页「最近一次」：服务端记的最近一次（API / 界面 / 假 webhook 最后一个请求）', async () => {
      const text = await ev(`document.querySelector('.nw-row .nw-last')?.textContent || ''`);
      const lastAt = Date.parse((await api('GET', '/api/notify/status')).targets[0].lastAt);
      const last = received[received.length - 1];
      return {
        script: { ok: true, suppressed: 0, lastFresh: true },
        api: { ok: st.lastOk === true, suppressed: st.suppressed || 0 },
        ui: { ok: text.includes('成功') },
        webhook: { lastFresh: Math.abs(lastAt - last.at) < 3000 },
      };
    });
    await shot('14-notify-settings');
    await key('Escape');
  }

  // --------------------------------------------- 13. nothing written into the user's directories
  if (step('收尾：没有往业务目录里写过配置文件')) {
    const found = [];
    const walk = (dir) => {
      for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
        if (e.name === '.git') continue;
        const full = path.join(dir, e.name);
        if (['.claude', '.codex', '.mcp.json', 'CLAUDE.md', 'AGENTS.md', '.loom', '.workspacekit'].includes(e.name)) found.push(full);
        if (e.isDirectory()) walk(full);
      }
    };
    const roots = [orders, billing, notes, path.join(path.dirname(orders), 'worktrees'), path.join(path.dirname(billing), 'worktrees'), path.join(base, 'data', 'loom', 'worktrees')].filter((d) => fs.existsSync(d));
    for (const r of roots) walk(r);
    await agree('业务目录与任务 worktree 里没有 Agent/Argo 的配置文件，两个主检出是干净的（磁盘）', async () => ({
      script: { found: [], dirty: [] },
      disk: { found, dirty: [orders, billing].filter((r) => git(r, 'status', '--porcelain') !== '') },
    }));
  }
  if (HOLD) {
    console.log(`HOLD base=${base} chrome=${chrome.port} Argo=${BASE} page=${PBASE} token=${token}`);
    while (!fs.existsSync(path.join(base, 'release'))) await sleep(500);
  }
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, 'failure.png'), Buffer.from(r.data, 'base64'));
  } catch { /* no page */ }
} finally {
  if (HOLD && failed) {
    console.log(`HOLD(failed) base=${base} chrome=${chrome?.port} Argo=${BASE} page=${PBASE} token=${token}`);
    while (!fs.existsSync(path.join(base, 'release'))) await sleep(500);
  }
  fs.writeFileSync(path.join(SHOTS, 'notifications.json'), JSON.stringify(received, null, 2));
  const left = await cleanup();
  if (errors.length && !failed) failed = new Error('页面有错误：\n' + errors.join('\n'));
  if (errors.length && failed) console.error('页面错误：\n' + errors.join('\n'));
  console.log(left.length ? '残留进程：\n' + left.join('\n') : '残留进程：无');
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
  else console.log('保留：' + base);
  if (left.length && !failed) failed = new Error('有残留进程');
}
if (failed) process.exit(1);
console.log(`用户的一天 e2e 通过，${checks.length} 项核对`);
