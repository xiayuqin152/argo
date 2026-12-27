#!/usr/bin/env node
// FT68-01 + FT70-03 against a real loomd + ptyd. A fake Claude Code writes,
// like Claude Code 2.1.289 does, a hook_non_blocking_error record for the
// exact hook command the run's observer plugin registered (read from its
// --plugin-dir), one for a user hook, and a finished subagent whose last
// reply is 25 lines with ANSI. Checked in the page: the sidebar row and the
// session pane say 「状态钩子失败，状态可能不准」, the user hook is only
// counted, the member detail shows 「交回的结果」 folded to 20 lines (open
// stays open across re-renders), 「复制」 and 「引用到输入框」 (the lead's
// draft); FT70-01 member durations and FT70-02 task descriptions /
// 「查看成员」 / 「交代的任务」; 「重启这个 Agent（保留会话）」 resumes the same session in the old
// pane's place and the warning is gone. BG99-01/02: with the session also
// held by a `claude --resume` outside Argo, the restart fails at once (only
// the closed run is waited for) and 「再次恢复会话」 resumes it once that CLI
// is gone. Private HOME, random ports.
//
//   node web/dev/e2e-agent-insight.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/loom-agent-insight');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-agent-insight-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN) });
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// hookcc: every start appends {args, at} to $HOME/hookcc.log, and its exit
// after a hangup {exit, at}: it exits 600 ms after SIGHUP, like a CLI flushing
// its session. A first start (--session-id) writes the transcript below; a
// --resume writes nothing.
const RESULT = Array.from({ length: 25 }, (_, i) => `\x1b[1m第 ${i + 1} 行\x1b[0m 结论`).join('\n');
fs.writeFileSync(path.join(BIN, 'hookcc'), `#!/usr/bin/env node
const fs = require('fs'), path = require('path');
const args = process.argv.slice(2);
const val = (f) => { const i = args.indexOf(f); return i >= 0 ? args[i + 1] : ''; };
const log = (o) => fs.appendFileSync(path.join(process.env.HOME, 'hookcc.log'), JSON.stringify({ ...o, at: Date.now() }) + '\\n');
log({ args });
const sid = val('--session-id');
if (sid) {
  const cwd = process.cwd();
  const dir = path.join(process.env.HOME, '.claude', 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'));
  fs.mkdirSync(path.join(dir, sid, 'subagents'), { recursive: true });
  const hooks = JSON.parse(fs.readFileSync(path.join(val('--plugin-dir'), 'hooks', 'hooks.json'), 'utf8')).hooks;
  const argo = hooks.Stop[0].hooks[0].command;
  let n = 0;
  const at = () => new Date(Date.now() + n++).toISOString();
  const rec = (o) => JSON.stringify({ parentUuid: null, isSidechain: false, cwd, sessionId: sid, uuid: 'u' + n, timestamp: at(), ...o }) + '\\n';
  const fail = (event, command) => rec({ type: 'attachment', attachment: { type: 'hook_non_blocking_error', hookName: event, toolUseID: 't', hookEvent: event,
    stderr: 'Failed with non-blocking status code: /bin/sh: 1: ' + command + ': not found', stdout: '', exitCode: '127', command, durationMs: '20' } });
  fs.writeFileSync(path.join(dir, sid, 'subagents', 'agent-sub1.jsonl'),
    rec({ type: 'user', isSidechain: true, message: { role: 'user', content: '调研缓存命中率' } }) +
    rec({ type: 'assistant', isSidechain: true, message: { id: 'm1', role: 'assistant', content: [{ type: 'text', text: '先看看指标' }] } }) +
    rec({ type: 'assistant', isSidechain: true, message: { id: 'm2', role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: ${JSON.stringify(RESULT)} }] } }));
  fs.writeFileSync(path.join(dir, sid + '.jsonl'),
    rec({ type: 'user', message: { role: 'user', content: '查一下缓存命中率' } }) +
    rec({ type: 'assistant', message: { id: 'a1', role: 'assistant', content: [{ type: 'tool_use', id: 'call1', name: 'Agent', input: { description: '调研缓存', prompt: '调研缓存命中率', subagent_type: 'general-purpose' } }] } }) +
    rec({ type: 'user', message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'call1', content: 'ok' }] }, toolUseResult: { agentId: 'sub1', status: 'completed' } }) +
    rec({ type: 'assistant', message: { id: 'a2', role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '已确认无问题' }] } }) +
    fail('Stop', '~/.orca/hook.sh') + fail('Stop', argo));
}
process.on('SIGHUP', () => setTimeout(() => { log({ exit: true }); process.exit(0); }, 600));
console.log(sid ? 'HOOKCC READY' : 'HOOKCC RESUMED ' + val('--resume'));
setInterval(() => {}, 1 << 30);
`, { mode: 0o755 });
// wfcc (FT97-01, FT99-01): a lead that said something this turn and keeps
// working after starting a Workflow run in the background; the run's files
// follow Claude Code 2.1.289's (journal, agent meta, transcripts).
const WF_RUN = 'wf_e2e0001-abc';
fs.writeFileSync(path.join(BIN, 'wfcc'), `#!/usr/bin/env node
const fs = require('fs'), path = require('path');
const args = process.argv.slice(2);
const sid = args[args.indexOf('--session-id') + 1];
const cwd = process.cwd();
const dir = path.join(process.env.HOME, '.claude', 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'));
const wf = path.join(dir, sid, 'subagents', 'workflows', '${WF_RUN}');
fs.mkdirSync(wf, { recursive: true });
let n = 0;
const at = () => new Date(Date.now() + n++).toISOString();
const rec = (o) => JSON.stringify({ parentUuid: null, isSidechain: false, cwd, sessionId: sid, uuid: 'w' + n, timestamp: at(), ...o }) + '\\n';
const say = (id, text, tool) => rec({ type: 'assistant', message: { id, role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'text', text }, tool] } });
const bash = (id) => ({ type: 'tool_use', id, name: 'Bash', input: { command: 'go test ./...' } });
const script = "export const meta = {\\n  name: 'empty-trace',\\n  phases: [{ title: 'Facts' }, { title: 'Simulate' }],\\n}\\n";
const agent = (id, label, phase, lines) => {
  fs.writeFileSync(path.join(wf, 'agent-' + id + '.meta.json'), JSON.stringify({ agentType: 'workflow-subagent', description: label, workflowPhase: phase }));
  const prompt = rec({ type: 'user', isSidechain: true, agentId: id, message: { role: 'user', content: '查' } });
  fs.writeFileSync(path.join(wf, 'agent-' + id + '.jsonl'), prompt + lines());
};
agent('f1', 'facts:dynamic', 'Facts', () => rec({ type: 'assistant', isSidechain: true, agentId: 'f1', message: { id: 'f1m', role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '链路已理清' }] } }));
agent('f2', 'facts:scale', 'Facts', () => '');
agent('s1', 'sim:python', 'Simulate', () => rec({ type: 'assistant', isSidechain: true, agentId: 's1', message: { id: 's1m', role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'text', text: '模拟脚本已跑通一半' }, bash('sb1')] } }));
fs.writeFileSync(path.join(wf, 'journal.jsonl'), [{ type: 'launched' },
  { type: 'started', agentId: 'f1', label: 'facts:dynamic', phase: 'Facts' }, { type: 'started', agentId: 'f2', label: 'facts:scale', phase: 'Facts' },
  { type: 'result', agentId: 'f1', result: { ok: true } }, { type: 'failed', agentId: 'f2' },
  { type: 'started', agentId: 's1', label: 'sim:python', phase: 'Simulate' }].map((o) => JSON.stringify(o)).join('\\n') + '\\n');
fs.writeFileSync(path.join(dir, sid + '.jsonl'),
  rec({ type: 'user', message: { role: 'user', content: '分析空候选' } }) +
  say('a1', '根因已确认，接下来补测试\\n细节见下', { type: 'tool_use', id: 'wf1', name: 'Workflow', input: { script } }) +
  rec({ type: 'user', message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'wf1', content: 'Workflow launched in background. Task ID: t1\\nRun ID: ${WF_RUN}\\n' }] } }) +
  rec({ type: 'assistant', message: { id: 'a2', role: 'assistant', stop_reason: 'tool_use', content: [bash('b1')] } }));
console.log('WFCC READY');
setInterval(() => {}, 1 << 30);
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'HookCC', engine: 'claude', command: 'hookcc' }, { name: 'WfCC', engine: 'claude', command: 'wfcc' }],
}), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

let chrome = null;
let outside = null; // a `claude --resume` outside Argo (BG99-01/02)
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function waitFor(fn, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    last = await fn();
    if (last) return last;
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'insight', [proj]);
  const CTX = 'root:' + proj;
  const first = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'HookCC', context: CTX, cols: 100, rows: 30 });
  const RUN = first.agent.run;
  let lastDetail = null;
  const detail = await waitFor(async () => { const d = lastDetail = await api('GET', `/api/agents/${RUN}`); return d.hookFailure && d.members?.[0]?.status === 'complete' ? d : null; }, 'Argo 读出钩子失败和已完成的子 Agent').catch((e) => { console.error(JSON.stringify(lastDetail).slice(0, 1500)); throw e; });
  ok(detail.hookFailure.event === 'Stop' && detail.hookFailure.stderr.includes(path.basename(loomd)) && detail.userHookFailures === 1, 'Argo 钩子失败进 hookFailure，用户钩子只计数 1 次');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Browser.grantPermissions', { origin: BASE, permissions: ['clipboardReadWrite', 'clipboardSanitizedWrite'] });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  const until = (js, msg, timeout = 15000) => waitFor(async () => { try { return await ev(js); } catch { return false; } }, msg, timeout);
  const shot = async (name) => { const s = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(SHOTS, `${name}.png`), Buffer.from(s.data, 'base64')); };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);

  console.log('FT68-01：侧栏行和会话信息');
  const firstRow = `document.querySelector('.t-row[data-id="agent:${first.id}"]')`;
  await until(`${firstRow}?.title.includes('状态钩子失败，状态可能不准')`, '侧栏行提示「状态可能不准」');
  ok(await ev(`${firstRow}.getAttribute('aria-label').includes('状态钩子失败，状态可能不准')`), '侧栏行的读屏标签写明状态钩子失败');
  // One restart entry in the row menu: the hook-failure one (FT13-02's is the same action).
  await ev(`${firstRow}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 60, clientY: 200 }))`);
  const restarts = await until(`(() => { const m = document.querySelector('.menu[role="menu"]'); return m && [...m.querySelectorAll('[role^="menuitem"]')].map((b) => b.textContent.trim()).filter((l) => l.includes('重启')); })()`, '侧栏行右键菜单');
  ok(restarts.join('|') === '重启这个 Agent（保留会话）', `侧栏菜单只有一个重启项：${restarts.join('、')}`);
  await ev(`document.querySelector('.menu[role="menu"]').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.menu[role="menu"]')`, '关闭菜单');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(RUN)})`);
  await until(`document.querySelector('.agent-session-body .dr-hookfail')?.textContent.includes('状态钩子失败，状态可能不准')`, '会话信息显示钩子失败');
  ok(await ev(`[...document.querySelectorAll('.agent-session-body .dr-hookfail button')].some((b) => b.textContent === '重启这个 Agent（保留会话）')`), '会话信息带「重启这个 Agent（保留会话）」');
  await until(`document.querySelector('.agent-session-body .dr-hookfail-user')?.textContent === '你的钩子失败 1 次'`, '用户自己的钩子只计数');
  ok(true, '用户自己的钩子只在会话信息里计数');
  await shot('01-hook-failure');

  console.log('FT70-01 + FT70-02：成员时长和任务说明');
  const pane1 = `document.querySelector('.agent-session-body')`;
  const memberRow = `[...${pane1}.querySelectorAll('.agent-list .list-row')].find((r) => r.textContent.includes('调研缓存'))`;
  await until(`${memberRow}?.querySelector('.member-dur')?.textContent === '用时 不到 1 分钟'`, '结束的成员行显示用时');
  ok(true, '结束的成员行显示「用时 …」');
  const taskRow = `${pane1}.querySelector('.task-row')`;
  ok(await ev(`${taskRow}.getAttribute('aria-expanded') === 'false' && ${taskRow}.getAttribute('role') === 'button'`), '任务行默认收起、可展开');
  await ev(`${taskRow}.focus(); ${taskRow}.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))`);
  await until(`${pane1}.querySelector('.dr-fold .dr-result-text')?.textContent === '调研缓存命中率'`, '回车展开派活原文');
  ok(true, '任务行回车展开主 Agent 交代的原文');
  await ev(`${taskRow}.querySelector('.task-member').click()`);
  await until(`${pane1}.querySelector('.dr-assigned .dr-result-text')?.textContent === '调研缓存命中率'`, '「查看成员」打开成员详情');
  ok(await ev(`(() => { const a = ${pane1}.querySelector('.dr-assigned'), r = ${pane1}.querySelector('.dr-result'); return !!r && !!(a.compareDocumentPosition(r) & Node.DOCUMENT_POSITION_FOLLOWING); })()`), '「查看成员」打开成员详情：顶部是交代的任务，下方是交回的结果');
  await shot('07-assigned');
  await ev(`${pane1}.querySelector('.asp-back-row button').click()`);

  console.log('FT70-03：交回的结果');
  await ev(`document.querySelector('.agent-session-body .agent-list .list-row[aria-label*="调研缓存"]').click()`);
  const text = `document.querySelector('.agent-session-body .dr-result .dr-result-text')`;
  await until(`${text}?.textContent.split('\\n').length === 20`, '默认折叠到 20 行');
  ok(await ev(`!/\\x1b/.test(${text}.textContent) && ${text}.textContent.startsWith('第 1 行 结论')`), '去掉了 ANSI');
  ok(await ev(`document.querySelector('.agent-session-body .dr-result-more').textContent === '展开其余 5 行'`), '提示还有 5 行');
  await ev(`document.querySelector('.agent-session-body .dr-result-more').click()`);
  await until(`${text}.textContent.split('\\n').length === 25`, '展开后 25 行');
  await ev(`__loom.bus.emit('agents-changed')`);
  await sleep(1200); // the pane reloads 500 ms after the event
  ok(await ev(`${text}.textContent.split('\\n').length === 25`), '重新渲染后仍是展开的');
  await shot('02-result');
  const copyPoint = await ev(`(() => { const b = [...document.querySelectorAll('.agent-session-body .dr-result-acts button')].find((b) => b.textContent === '复制'); b.scrollIntoView({ block: 'nearest' }); const r = b.getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; })()`);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...copyPoint, button: 'left', clickCount: 1 });
  const copied = await until(`navigator.clipboard.readText().then((t) => t.includes('第 25 行') && !t.includes('\\x1b'))`, '复制得到全文');
  ok(copied, '「复制」得到去 ANSI 的全文');
  await ev(`[...document.querySelectorAll('.agent-session-body .dr-result-acts button')].find((b) => b.textContent === '引用到输入框').click()`);
  const draft = `document.querySelector('.pane[data-pane="terminal:${first.id}"] .dq-input')`;
  await until(`${draft}?.value.startsWith('子 Agent「调研缓存」交回的结果：\\n> 第 1 行 结论') && ${draft}.value.includes('> 第 25 行 结论')`, '引用块放进主 Agent 的输入框');
  await until(`!document.querySelector('.dialog.session-info') && document.activeElement === ${draft}`, '会话信息模态框自动关闭并把焦点交给主 Agent 输入框');
  ok(true, '「引用到输入框」默认放进主 Agent 的输入框并关闭会话信息模态框');
  await shot('03-quoted');

  console.log('FT68-01：重启这个 Agent（保留会话）');
  const tabsBefore = await ev(`document.querySelectorAll('div.tab').length`);
  await ev(`__loom.bus.emit('agent-restart-keep', ${JSON.stringify(RUN)})`);
  await until(`[...document.querySelectorAll('.dialog .btn')].some((b) => b.textContent === '重启')`, '重启前先确认');
  await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '重启').click()`);
  const next = await waitFor(async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).find((t) => t.alive && t.agent && t.id !== first.id), '新终端起来');
  // Launches carry the observer plugin; loomd also probes the CLI.
  const records = () => fs.readFileSync(path.join(HOME, 'hookcc.log'), 'utf8').trim().split('\n').map((l) => JSON.parse(l));
  const log = await waitFor(() => { const l = records().filter((r) => r.args?.includes('--plugin-dir')); return l.length >= 2 ? l : null; }, '新进程启动');
  const args = log[1].args;
  ok(log.length === 2 && args[args.indexOf('--resume') + 1] === detail.session, `新进程 --resume 同一个会话 ${detail.session}`);
  const exited = records().find((r) => r.exit);
  ok(exited && log[1].at >= exited.at, `旧进程退出后才启动新进程（间隔 ${exited ? log[1].at - exited.at : '?'} ms），同一会话不会同时有两个写入者`);
  ok(!(await api('GET', `/api/terminals?ws=${ws.id}`)).some((t) => t.id === first.id && t.alive), '旧终端已结束');
  await until(`!!document.querySelector('.pane[data-pane="terminal:${next.id}"]') && !document.querySelector('.pane[data-pane="terminal:${first.id}"]')`, '新终端顶替旧窗格');
  ok(await ev(`(document.querySelectorAll('div.tab').length) === ${tabsBefore}`), '标签数不变（原位顶替）');
  await until(`!!document.querySelector('.t-row[data-id="agent:${next.id}"]') && !document.querySelector('.t-row[data-id="agent:${next.id}"]').title.includes('状态钩子失败，状态可能不准')`, '新 run 没有钩子失败提示');
  ok(true, '重启后侧栏不再提示状态可能不准');

  console.log('BG99-01/02：会话同时被 Argo 之外的 CLI 占着');
  // Outside Argo and outside LOOM_CLI_PATH, so it is no Argo profile.
  const extBin = path.join(base, 'ext', 'claude');
  fs.mkdirSync(path.dirname(extBin), { recursive: true });
  fs.writeFileSync(extBin, '#!/bin/sh\nsleep 120\n', { mode: 0o755 });
  outside = spawn(extBin, ['--resume', detail.session], { cwd: proj, env, stdio: 'ignore' });
  await ev(`__loom.bus.emit('agent-restart-keep', ${JSON.stringify(next.agent.run)})`);
  await until(`[...document.querySelectorAll('.dialog .btn')].some((b) => b.textContent === '重启')`, '第二次重启前确认');
  const t1 = Date.now();
  await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '重启').click()`);
  const failToast = `[...document.querySelectorAll('.toast.has-action')].find((t) => t.textContent.includes('旧终端已结束') || t.textContent.includes('Agent 已结束，会话还在'))`;
  await until(`!!${failToast}`, '失败提示带下一步', 12000);
  const waited = Date.now() - t1;
  ok(waited < 5000, `外部占用不白等 10 s：${waited} ms 就报失败（旧进程退出约 600 ms）`);
  ok(await ev(`${failToast}.textContent.includes('Argo 之外') || ${failToast}.textContent.includes('Orca') || ${failToast}.textContent.includes('进程')`), '失败原因写明被别的进程占着');
  await shot('05-restart-blocked');
  outside.kill('SIGKILL');
  await new Promise((r) => outside.once('exit', r));
  outside = null;
  await ev(`${failToast}.querySelector('.toast-action').click()`);
  const third = await waitFor(async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).find((t) => t.alive && t.agent && t.id !== first.id && t.id !== next.id), '「再次恢复会话」起了新终端');
  await until(`!!document.querySelector('.pane[data-pane="terminal:${third.id}"]')`, '恢复的终端显示出来');
  ok(true, '「再次恢复会话」接着同一个会话打开终端');
  await shot('04-restarted');
  console.log('FT97-01 + FT99-01：工作中的「说」和 Workflow 成员');
  const wfAgent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'WfCC', context: CTX, cols: 100, rows: 30 });
  const WRUN = wfAgent.agent.run;
  const wd = await waitFor(async () => { const d = await api('GET', `/api/agents/${WRUN}`); return d.workflows?.[0]?.phase === 2 && d.said && d.members?.length === 3 ? d : null; }, 'Argo 读出工作流和「说」');
  ok(wd.said.text === '根因已确认，接下来补测试' && wd.status === 'active', '主 Agent 工作中，「说」取本轮最后一段文字的首行');
  ok(wd.workflows[0].name === 'empty-trace' && wd.workflows[0].done === 1 && wd.workflows[0].failed === 1 && wd.workflows[0].agents === 3, '工作流进度：3 个 Agent，1 完成 1 出错');
  await ev(`__loom.app.settings.workspaceMode = 'terminal'; __loom.bus.emit('settings', __loom.app.settings); __loom.sidebar.render()`);
  const wrow = `document.querySelector('.t-row[data-id="agent:${wfAgent.id}"]')`;
  await until(`${wrow}?.title.includes('empty-trace · 运行中 · 阶段 2/2 Simulate')`, '侧栏行悬停显示工作流阶段 2/2');
  ok(await ev(`${wrow}.title.includes('说：根因已确认，接下来补测试') && ${wrow}.title.includes('empty-trace · 运行中 · 阶段 2/2 Simulate')`), '侧栏悬停写出「说」和工作流阶段');
  ok(await ev(`${wrow}.title.split('\\n').includes('sim:python · 已 不到 1 分钟')`), '侧栏悬停逐个列出运行中的子 Agent 和各自时长（FT70-04）');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(WRUN)})`);
  const wpane = `document.querySelector('.agent-session-body[data-run="${WRUN}"]')`;
  await until(`${wpane}?.querySelector('.dr-said-text')?.textContent === '说：根因已确认，接下来补测试'`, '会话信息显示「说：…」');
  ok(await ev(`${wpane}.querySelector('.dr-said-ago').textContent === '刚刚'`), '「说」带「刚刚」');
  await until(`${wpane}.querySelector('.dr-workflow-text')?.textContent === '工作流 · 阶段 2/2 Simulate'`, '会话信息显示工作流阶段');
  const heads = `[...${wpane}.querySelectorAll('.wf-group-head')]`;
  await until(`${heads}.length === 2`, '按阶段分两组');
  ok(await ev(`${heads}[0].textContent.includes('阶段 1/2 Facts') && ${heads}[0].getAttribute('aria-expanded') === 'false' && ${heads}[1].getAttribute('aria-expanded') === 'true'`), '结束的 Facts 默认收起，当前 Simulate 展开');
  const rowOf = (name) => `[...${wpane}.querySelectorAll('.list-row')].find((r) => r.textContent.includes(${JSON.stringify(name)}))`;
  ok(await ev(`${rowOf('facts:dynamic')}.offsetParent === null && ${rowOf('sim:python')}.offsetParent !== null`), '收起的阶段不显示成员，展开的显示');
  ok(await ev(`[...${wpane}.querySelectorAll('.agent-list .dr-said-text')].some((x) => x.textContent === '说：模拟脚本已跑通一半')`), '工作中的成员行下面有「说」');
  ok(await ev(`${rowOf('sim:python')}.querySelector('.member-dur.warn')?.textContent === '已 不到 1 分钟'`), '运行中的成员显示「已 …」，超过已完成成员中位用时 3 倍时变警告色');
  await ev(`${heads}[0].click()`);
  await until(`${rowOf('facts:dynamic')}?.offsetParent !== null`, '点开 Facts 阶段');
  await ev(`__loom.bus.emit('agents-changed')`);
  await sleep(1200);
  ok(await ev(`${rowOf('facts:dynamic')}.offsetParent !== null`), '重新渲染后展开状态保持');
  await shot('06-workflow');
  // The run is killed: its summary appears; the chip goes, sim:python stops.
  const wsDir = path.join(HOME, '.claude', 'projects', proj.replace(/[^A-Za-z0-9]/g, '-'), wd.session, 'workflows');
  fs.mkdirSync(wsDir, { recursive: true });
  fs.writeFileSync(path.join(wsDir, WF_RUN + '.json'), JSON.stringify({ runId: WF_RUN, workflowName: 'empty-trace', status: 'killed', phases: [{ title: 'Facts' }, { title: 'Simulate' }],
    workflowProgress: [{ type: 'workflow_agent', agentId: 'f1', label: 'facts:dynamic', phaseTitle: 'Facts', state: 'done' }, { type: 'workflow_agent', agentId: 'f2', label: 'facts:scale', phaseTitle: 'Facts', state: 'error' },
      { type: 'workflow_agent', agentId: 's1', label: 'sim:python', phaseTitle: 'Simulate', state: 'progress' }] }));
  await waitFor(async () => (await api('GET', `/api/agents/${WRUN}`)).members.find((m) => m.id === 's1')?.status === 'stopped', '被停掉的工作流成员为「已停止」');
  ok(true, '工作流 killed：运行中的成员记为已停止，不算出错');
  await until(`!${wrow}?.title.includes('empty-trace · 运行中')`, '侧栏的工作流标记消失');
  ok(true, '工作流结束后侧栏不再显示工作流标记');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  outside?.kill('SIGKILL');
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（FT68-01 钩子失败 + FT70-03 交回的结果，真实 Argo）通过');
