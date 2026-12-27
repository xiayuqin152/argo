#!/usr/bin/env node
// Real loomd + private ptyd + headless Chromium for the new-task flow
// (WF-01/02/03/05). Private HOME/XDG, a fake Agent CLI, random loopback port.
// Four repos: a and d have an origin that moved on after the clone, b has no
// origin, c's origin is unreachable. Asserts:
//   - an empty base fetches origin's default branch per repo, the dialog shows
//     each repo's progress and git's own failure text; nothing is created until
//     the user chooses 「用本地分支继续」;
//   - the created worktrees start at origin/master (a) and the local branch (b, c);
//   - 「为每个仓库启动一个 Agent」 starts one Agent per worktree in the task
//     context, each first message naming the sibling worktrees and the request;
//   - the Agents share one tab as equal columns (WF-01);
//   - 「添加仓库…」 fetches too, the added worktree is listed right away, and
//     「同样启动一个 Agent」 starts one there naming the task's other worktrees;
//   - FT156-02: the task row menu and the tab menu tile the task's Agents;
//   - unchecked + explicit base: no fetch request and no Agent (as before);
//   - a task branch checked out in another worktree is named as such in the
//     dialog, git's text behind 「详情」 (err_proto, no longer 「目标已存在」).
//   - FT54-04: one CLI row per repo: rows follow the first until changed by
//     hand, a team role starts its CLI, a lower-level role cannot be picked,
//     「不启动」 leaves a repo without an Agent but still named as a sibling;
//   - FT54-03: 「后台继续」 while creating: a 409 toasts with 「打开」, the
//     reopened dialog's retry switches to the task and starts the ticked
//     Agent; FT135-01: a held create / add-repo that succeeds in the background
//     starts it without moving the user, the toast offers 「打开任务」;
//     FT134-01: finished after the user went to another workspace, the toast
//     says how many Agents did not start and 「切过去并启动」 starts them;
//   - FT144-01: retiring a task lists its live Agents; 「先去看看」, 「先结束这些
//     Agent 再退役」 (one gone meanwhile) and keeping them (toast to the list).
//
//   node web/dev/e2e-task-flow.mjs [--loomd <path>] [--shots <dir>]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-task-flow');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'tf-ui-'));
const env = { ...runMarker(), PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
for (const d of [...new Set(Object.values(env).filter((p) => p.startsWith(runtime) && !p.includes(':')))]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
fs.mkdirSync(`${runtime}/bin`, { recursive: true, mode: 0o700 });

const token = 'a'.repeat(64); // throwaway auth token, never written to evidence
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const logs = `${runtime}/agent-logs`;
fs.mkdirSync(logs, { recursive: true });
env.TASK_AGENT_LOGS = logs;

// A fake Codex-compatible CLI: prints the composer glyph so loomd's readiness
// check fires, records its cwd and every pasted line in a log named after the
// repo (…/repos/<repo>/worktrees/<task>).
fs.writeFileSync(`${runtime}/bin/task-agent`, `#!/bin/sh
log="$TASK_AGENT_LOGS/$(basename "$(dirname "$(dirname "$PWD")")").log"
printf 'cwd=%s\\n' "$PWD" >> "$log"
printf '› '
while IFS= read -r line; do
  printf 'GOT:%s\\n' "$line" >> "$log"
done
`, { mode: 0o700 });
fs.copyFileSync(`${runtime}/bin/task-agent`, `${runtime}/bin/mix-agent`); // a second CLI for FT54-04
for (const name of ['claude', 'gemcc', 'altcc', 'dscc', 'mycc', 'codex']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, '#!/bin/sh\nexit 127\n', { mode: 0o700 });
}
const config = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(config, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${config}/config.json`, JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' }, ext: false, 'git.fastForwardLocalMain': true,
  profiles: [{ name: 'Task Agent', engine: 'codex', command: `${runtime}/bin/task-agent` }, { name: 'Mix Agent', engine: 'codex', command: `${runtime}/bin/mix-agent` }],
})), { mode: 0o600 });

// ---- repositories ----
const gitEnv = { ...env, GIT_AUTHOR_NAME: 't', GIT_AUTHOR_EMAIL: 't@invalid', GIT_COMMITTER_NAME: 't', GIT_COMMITTER_EMAIL: 't@invalid' };
const git = (cwd, ...a) => execFileSync('git', a, { cwd, env: gitEnv, encoding: 'utf8' }).trim();
const container = `${env.HOME}/ws`;
const repo = (n) => `${container}/repos/${n}/main`;
const wt = (n, task) => `${container}/repos/${n}/worktrees/${task}`;
const newer = {};
for (const n of ['a', 'b', 'c', 'd']) {
  fs.mkdirSync(repo(n), { recursive: true });
  git(repo(n), 'init', '-q', '-b', 'master');
  fs.writeFileSync(`${repo(n)}/README`, n + '\n');
  git(repo(n), 'add', '-A');
  git(repo(n), 'commit', '-qm', 'init');
}
for (const n of ['a', 'd']) { // origin moved on after the clone
  const bare = `${runtime}/origin-${n}.git`;
  git(runtime, 'clone', '-q', '--bare', repo(n), bare);
  git(repo(n), 'remote', 'add', 'origin', bare);
  git(repo(n), 'fetch', '-q', 'origin');
  git(repo(n), 'remote', 'set-head', 'origin', 'master');
  const other = `${runtime}/other-${n}`;
  git(runtime, 'clone', '-q', bare, other);
  fs.writeFileSync(`${other}/later`, 'x\n');
  git(other, 'add', '-A');
  git(other, 'commit', '-qm', 'someone else merged');
  git(other, 'push', '-q', 'origin', 'master');
  newer[n] = git(other, 'rev-parse', 'HEAD');
}
const gone = `${runtime}/gone-origin.git`;
git(repo('c'), 'remote', 'add', 'origin', gone);
const localHead = Object.fromEntries(['a', 'b', 'c', 'd'].map((n) => [n, git(repo(n), 'rev-parse', 'HEAD')]));

const port = await freePort();
const base = `http://127.0.0.1:${port}`;
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const children = [];
const allPids = new Set();
const checks = [];
const errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let serve, ptyd, chrome, page;

const ok = (cond, label) => { assert.ok(cond, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 20000) => {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
trackTestEnv(env);
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log); children.push(child); allPids.add(child.pid); return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await wait(() => child.exitCode !== null || child.signalCode !== null, 'process stops', 10000);
}
const ev = (js) => page.evaluate(js);
const until = (js, label, ms = 20000) => wait(() => ev(`!!(${js})`), label, ms);
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find(e => e.textContent.includes(${JSON.stringify(text)}))`;
// The dialogs fill in asynchronously (checkout presets, role lists), which moves
// what is below them. A click lands where the target was last measured, so measure
// until the target holds still and is the element under that point.
async function click(expr) {
  const measure = () => ev(`(async () => { const el = ${expr}; if (!el) throw new Error('missing click target; ' + [...document.querySelectorAll('.dialog')].map(d => d.textContent).join(' | ')); el.scrollIntoView({block:'nearest'}); await document.fonts.ready; await new Promise(requestAnimationFrame); const b = el.getBoundingClientRect(); const x = b.x + Math.min(b.width/2, 40), y = b.y + b.height/2; const top = document.elementFromPoint(x, y); return {x, y, hit: !!top && (el === top || el.contains(top) || top.contains(el))}; })()`);
  let r = await measure();
  for (let i = 0; i < 40; i++) {
    await sleep(60);
    const next = await measure();
    const settled = next.hit && Math.abs(next.x - r.x) < 0.5 && Math.abs(next.y - r.y) < 0.5;
    r = next;
    if (settled) {
      await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', button: 'left', clickCount: 1, x: r.x, y: r.y });
      await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', button: 'left', clickCount: 1, x: r.x, y: r.y });
      await sleep(100);
      return;
    }
  }
  throw new Error(`click target did not settle: ${expr}; last position ${JSON.stringify(r)}`);
}
const snapshot = async (name) => {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(out, name + '.png');
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('📷 ' + file);
  return file;
};
const rowStatus = (p) => `(document.querySelector('.nt-fetch li[data-path=' + CSS.escape(${JSON.stringify(p)}) + '] .nt-st')?.textContent || '')`;
const agentLog = (n) => { try { return fs.readFileSync(`${logs}/${n}.log`, 'utf8'); } catch { return ''; } };
const terminalList = () => api('GET', `/api/terminals?ws=${wsId}`);
// Count the page's own requests by path.
const countRequests = `(() => { if (window.__tfReq) return; window.__tfReq = []; const f = window.fetch; window.fetch = (u, o) => { window.__tfReq.push([(o?.method || 'GET').toUpperCase(), new URL(typeof u === 'string' ? u : u.url, location.href).pathname]); return f(u, o); }; })()`;
const requests = (re) => ev(`(window.__tfReq || []).filter(([m, p]) => ${re}.test(m + ' ' + p)).length`);
const openDirs = async () => {
  await click(q('.sb-nav .sb-more'));
  await click(byText('.menu [role=menuitem]', '选择工作目录'));
};
const dirRow = (k) => `document.querySelector('.dialog .directory-option[data-ctx=' + CSS.escape(${JSON.stringify(k)}) + ']')`;

let wsId;
try {
  ptyd = start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  serve = start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { return await api('GET', '/api/health'); } catch { return false; } }, 'private daemon');
  const project = await api('POST', '/api/projects', { name: '多仓库需求', path: container });
  wsId = project.workspace.id;
  for (const n of ['a', 'b', 'c', 'd']) await api('POST', `/api/projects/${project.project.id}/roots`, { path: repo(n) });
  await api('PUT', `/api/workspaces/${wsId}`, { focus: ['a', 'b', 'c', 'd'].map(repo) });
  await api('PUT', '/api/roles', { roles: [{ name: 'mixer', cli: 'Mix Agent', autonomy: 'full', desc: '' }, { name: 'checker', cli: 'Task Agent', autonomy: 'readonly', desc: '' }] });

  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push(p.args.map((a) => a.value || a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  await until('document.documentElement.dataset.ready==="1"', 'page ready');
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)} && __loom.app.ws?.roots?.filter((r) => r.git).length === 4`, 'workspace with four repos');
  await ev(countRequests);

  // ---- 1. new task, empty base, one Agent per repo ----
  ok(await ev(`window.loom.command('newTask')`), 'newTask 命令');
  await until(q('#nt-name'), '新建任务对话框');
  ok(await ev(`document.getElementById('nt-base').placeholder.includes('origin')`), '基线默认写明是 origin 的默认分支');
  ok(await ev(`document.querySelector('.nt-agent-fields').hidden && document.querySelector('.nt-fetch').hidden`), '未勾选时对话框和以前一样（Agent 字段与进度列表都不显示）');
  await ev(`document.getElementById('nt-name').value = 'wf-a'`);
  await ev(`[...document.querySelectorAll('.repo-row')].filter((r) => ${JSON.stringify(['a', 'b', 'c'].map(repo))}.includes(r.title)).forEach((r) => r.querySelector('input').click())`);
  await click(q('#nt-agents'));
  ok(await ev(`!document.querySelector('.nt-agent-fields').hidden`), '勾选后出现 CLI 和需求');
  await until(`[...document.getElementById('nt-cli').options].some((o) => o.value === 'Task Agent' && !o.disabled)`, 'CLI 列表复用 profile 列表');
  await ev(`document.getElementById('nt-cli').value = 'Task Agent'`);
  const request = '给订单接口加一个 currency 字段';
  await ev(`document.getElementById('nt-prompt').value = ${JSON.stringify(request)}`);
  // FT39-01: the task remembers what it is for.
  const prd = 'https://examplecorp.docs.example.com/docx/Prd123';
  await ev(`document.getElementById('nt-req').value = ${JSON.stringify('订单币种需求 ' + prd)}`);
  const unlabeled = await ev(`[...document.querySelectorAll('.dialog input, .dialog select, .dialog textarea')].filter((i) => !(i.getAttribute('aria-label') || i.closest('label') || document.querySelector('label[for="' + i.id + '"]'))).length`);
  ok(unlabeled === 0, '对话框里每个输入框都有标签');
  await click(byText('.dialog footer .btn', '创建'));
  await until(`${rowStatus(repo('c'))}.startsWith('获取失败') && !${rowStatus(repo('a'))}.startsWith('正在获取') && !!document.querySelector('.dialog .suggest:not([hidden]) .btn')`, '三个仓库都有结果，c 的远端失败');
  { const at = await ev(rowStatus(repo('a'))); ok(at === 'origin/master（已获取）', `a：origin/master（已获取）（实际：${at}）`); }
  ok((await ev(rowStatus(repo('b')))) === '没有 origin 远端，用本地 master', 'b：没有 origin，用本地 master');
  const cText = await ev(rowStatus(repo('c')));
  ok(cText.startsWith('获取失败：读取 origin 的默认分支失败：fatal:') && cText.includes(gone) && cText.includes('does not appear to be a git repository'), `c：原样转述 git 的失败信息（${cText.slice(0, 80)}…）`);
  ok(git(repo('a'), 'rev-parse', 'refs/remotes/origin/master') === newer.a, 'a 的 origin/master 已更新到远端最新');
  ok(!fs.existsSync(wt('a', 'wf-a')) && !fs.existsSync(wt('b', 'wf-a')), '有仓库获取失败时不创建任何 worktree');
  ok(await requests('/^POST .*\\/task-base$/') === 3, '每个仓库一个 task-base 请求（并行，逐行显示进度）');
  const choice = byText('.dialog .suggest .btn', '用本地分支继续');
  ok(await ev(`(() => { const b = ${choice}; if (!b || !b.textContent.includes('c') || !b.textContent.includes('master')) return false; const r = b.getBoundingClientRect(), body = b.closest('.body').getBoundingClientRect(); return r.top >= body.top && r.bottom <= body.bottom; })()`), '「用本地分支继续（c: master）」出现在可见区域，不用滚动去找');
  await snapshot('fetch-failed');
  await click(byText('.dialog .suggest .btn', '用本地分支继续'));
  await until(`__loom.app.ui.ctx === 'task:wf-a'`, '创建后切到任务', 30000);
  ok(await requests('/^POST .*\\/task-base$/') === 3, '选「用本地分支继续」后不再请求远端，直接创建');
  ok(git(wt('a', 'wf-a'), 'rev-parse', 'HEAD') === newer.a, 'a 的 worktree 基于远端最新提交');
  ok(git(repo('a'), 'rev-parse', 'master') === newer.a, 'a 的本地 master 已安全快进到 origin/master');
  const ffToast = `[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('本地 master 已快进到 origin/master'))`;
  await until(ffToast, '创建完成提示显示本地分支的快进结果');
  ok(await ev(ffToast), '创建完成提示显示本地分支的快进结果');
  ok(git(wt('b', 'wf-a'), 'rev-parse', 'HEAD') === localHead.b && git(wt('c', 'wf-a'), 'rev-parse', 'HEAD') === localHead.c, 'b、c 的 worktree 基于本地分支');
  const agents = await wait(async () => { const l = (await terminalList()).filter((t) => t.agent?.profile === 'Task Agent'); return l.length === 3 ? l : false; }, '三个 Agent', 30000);
  ok(['a', 'b', 'c'].every((n) => agents.some((t) => t.cwd === wt(n, 'wf-a'))), '每个 worktree 一个 Agent');
  ok(agents.every((t) => t.context === 'task:wf-a'), 'Agent 都在任务上下文里');
  ok(await ev(`JSON.stringify(__loom.app.ws.tasks.find((t) => t.name === 'wf-a')?.requirement) === ${JSON.stringify(JSON.stringify({ text: '订单币种需求 ' + prd, url: prd }))}`), '任务记住了需求文字和链接');
  for (const n of ['a', 'b', 'c']) {
    const log = await wait(() => { const s = agentLog(n); return s.includes(request) ? s : false; }, `${n} 收到需求`, 30000);
    ok(log.indexOf(prd) >= 0 && log.indexOf(prd) < log.indexOf(request), `${n} 的首条消息先带任务需求，再带给 Agent 的说明`);
    const others = ['a', 'b', 'c'].filter((x) => x !== n);
    ok(log.includes(`cwd=${wt(n, 'wf-a')}`) && log.includes(`你负责 ${wt(n, 'wf-a')}`) && others.every((x) => log.includes(`- ${x}: ${wt(x, 'wf-a')}`)) && !log.includes(`- ${n}: `), `${n} 的首条消息：自己的路径 + 兄弟 worktree + 需求`);
  }
  // WF-01: the three Agents share one tab as equal columns, the first focused.
  const layout = await wait(() => ev(`(() => { const c = __loom.app.ui.contexts['task:wf-a']; const ids = ${JSON.stringify(agents.map((t) => t.id))};
    const tabs = c.tabs.filter((t) => JSON.stringify(t.tree).match(/"id":"[^"]+"/g)?.some((m) => ids.some((id) => m.includes(id))));
    const panes = ids.map((id) => document.querySelector('.pane[data-term="' + id + '"]')).filter((el) => el && el.offsetWidth);
    return tabs.length === 1 && panes.length === 3 ? { tabs: tabs.length, widths: panes.map((el) => el.getBoundingClientRect().width) } : false; })()`), '三个 Agent 在同一个标签里并排', 20000);
  ok(Math.max(...layout.widths) - Math.min(...layout.widths) <= 4, `三个 Agent 同一标签、等宽并排（${layout.widths.map(Math.round).join(' / ')} px）`);
  await snapshot('task-agents');

  // ---- 2. add a repo to the task: fetched, and listed at once (WF-05) ----
  await ev(`import('/js/tasks.js').then((m) => { window.__tfAdd = m.addRepoDialog(__loom.app.ws, 'wf-a'); })`);
  await until(q('.dialog .repo-pick'), '添加仓库对话框');
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(repo('d'))}).querySelector('input').click()`);
  // WF-01: 「同样启动一个 Agent」 in the add-repo dialog.
  await click(q('#nt-agents'));
  await until(`[...document.getElementById('nt-cli').options].some((o) => o.value === 'Task Agent' && !o.disabled)`, '添加仓库对话框的 CLI 列表');
  await ev(`document.getElementById('nt-cli').value = 'Task Agent'; document.getElementById('nt-prompt').value = ${JSON.stringify(request + '（d）')}`);
  await click(byText('.dialog footer .btn', '添加'));
  await until(`__loom.app.ws.tasks.find((t) => t.name === 'wf-a')?.roots.length === 4`, '任务里多了 d', 30000);
  {
    const d = await wait(async () => (await terminalList()).find((t) => t.agent?.profile === 'Task Agent' && t.cwd === wt('d', 'wf-a')) || false, 'd 的 Agent', 30000);
    ok(d.context === 'task:wf-a', '添加仓库时启动的 Agent 在任务上下文里');
    const log = await wait(() => { const s = agentLog('d'); return s.includes(request + '（d）') ? s : false; }, 'd 收到需求', 30000);
    ok(log.includes(`你负责 ${wt('d', 'wf-a')}`) && ['a', 'b', 'c'].every((x) => log.includes(`- ${x}: ${wt(x, 'wf-a')}`)), 'd 的首条消息带上任务里另外三个 worktree');
  }
  ok(git(wt('d', 'wf-a'), 'rev-parse', 'HEAD') === newer.d, 'd 的 worktree 也基于 fetch 后的 origin/master');
  ok(await ev(`__loom.app.ws.focus.includes(${JSON.stringify(wt('d', 'wf-a'))})`), '新加的仓库进入当前工作区的关注列表');
  await openDirs();
  await until(q('.dialog .directory-option[data-ctx]'), '工作目录选择器');
  ok(await ev(`!!${dirRow('root:' + wt('d', 'wf-a'))}`), '不用手动关注，侧栏/目录选择器里立刻有 d · wf-a');
  // FT39-01: hover and menu show the requirement; the link opens through the
  // link routing; editing replaces it.
  ok(await ev(`${dirRow('task:wf-a')}.title.startsWith('需求：订单币种需求')`), '任务行悬停写出需求');
  await ev(`window.__tfUrls = []; __loom.bus.on('open-url', (o) => window.__tfUrls.push(o.url))`);
  await ev(`${dirRow('task:wf-a')}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 200, clientY: 200 }))`);
  await until(byText('.menu [role=menuitem]', '打开需求链接'), '任务右键有「打开需求链接」');
  ok(await ev(`[...document.querySelectorAll('.menu .mh')].some((m) => m.textContent.startsWith('需求：订单币种需求'))`), '右键菜单第一行是需求');
  await ev(`${byText('.menu [role=menuitem]', '打开需求链接')}.click()`);
  ok(await ev(`JSON.stringify(window.__tfUrls) === ${JSON.stringify(JSON.stringify([prd]))}`), '点「打开需求链接」交给链接路由打开');
  await ev(`${dirRow('task:wf-a')}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 200, clientY: 200 }))`);
  await until(byText('.menu [role=menuitem]', '编辑需求…'), '任务右键有「编辑需求…」');
  await ev(`${byText('.menu [role=menuitem]', '编辑需求…')}.click()`);
  await until(q('#tr-req'), '编辑需求对话框');
  await ev(`document.getElementById('tr-req').value = 'https://tracker.example/story/7'`);
  await click(byText('.dialog footer .btn', '保存'));
  await until(`__loom.app.ws.tasks.find((t) => t.name === 'wf-a')?.requirement?.url === 'https://tracker.example/story/7'`, '需求已替换为新链接');
  ok(true, '编辑需求：保存后任务的需求换成新链接');
  await snapshot('added-repo-listed');
  await ev(`document.querySelector('.dialog .directory-list')?.closest('.dialog')?.querySelector('header .icon-btn')?.click()`);

  // ---- 2a. FT156-02: tile the task's Agents from the task row and from the tab menu ----
  // Start from another context: the task row's entry switches to the task.
  await ev(`__loom.switchContext('root:' + ${JSON.stringify(wt('d', 'wf-a'))})`);
  ok(await ev(`__loom.app.ui.ctx !== 'task:wf-a'`), 'FT156-02 夹具：当前不在任务上下文');
  const tileTab = () => ev(`(() => { const c = __loom.app.ui.contexts['task:wf-a']; const t = c?.tabs.find((x) => x.tile); return t ? { id: t.id, n: JSON.stringify(t.tree).match(/"k":"terminal"/g).length, active: c.active === t.id, ctx: __loom.app.ui.ctx } : null; })()`);
  await openDirs();
  await until(q('.dialog .directory-option[data-ctx]'), '工作目录选择器（平铺）');
  await ev(`${dirRow('task:wf-a')}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 200, clientY: 200 }))`);
  await until(byText('.menu [role=menuitem]', '平铺这个任务的 Agent'), '任务右键有「平铺这个任务的 Agent」');
  ok(await ev(`${byText('.menu [role=menuitem]', '平铺这个任务的 Agent')}.getAttribute('aria-disabled') !== 'true'`), '任务里有 4 个 Agent：可用');
  await ev(`${byText('.menu [role=menuitem]', '平铺这个任务的 Agent')}.click()`);
  const t1 = await wait(tileTab, '从任务行平铺', 10000);
  ok(t1.n === 4 && t1.active && t1.ctx === 'task:wf-a', `任务行菜单：切到任务并把 4 个 Agent 平铺（${JSON.stringify(t1)}）`);
  await ev(`document.querySelector('.dialog .directory-list')?.closest('.dialog')?.querySelector('header .icon-btn')?.click()`);
  await snapshot('task-tiled');
  const tabMenu = async (label) => {
    await ev(`(() => { const el = document.querySelector('#center .tab[aria-selected="true"]'); const r = el.getBoundingClientRect(); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: r.left + 10, clientY: r.top + 5 })); })()`);
    await until(byText('.menu [role=menuitem]', label), '标签菜单：' + label);
    await ev(`${byText('.menu [role=menuitem]', label)}.click()`);
  };
  await tabMenu('放回原处');
  await wait(async () => !(await tileTab()), '放回原处', 10000);
  await tabMenu('平铺这个任务的 Agent');
  const t2 = await wait(tileTab, '从标签菜单平铺', 10000);
  ok(t2.n === 4 && t2.active, '标签菜单「平铺这个任务的 Agent」同样平铺 4 个');
  await tabMenu('放回原处');
  await wait(async () => !(await tileTab()), '再放回原处', 10000);

  // ---- 2b. FT39-02 任务进度: one row per repo, 「还差」, cells open the place ----
  git(wt('a', 'wf-a'), '-c', 'user.email=t@x', '-c', 'user.name=t', 'commit', '-q', '--allow-empty', '-m', 'a work');
  fs.writeFileSync(path.join(wt('b', 'wf-a'), 'wip.txt'), 'x');
  // FT136-03: a worker task in a's worktree reported done, Argo's check failed
  // (the record as the task runner writes it; shape locked by TestListTasksCarriesCheck).
  const taskDirA = `${env.XDG_STATE_HOME}/loom/tasks/chk-a`;
  fs.mkdirSync(taskDirA, { recursive: true });
  const at = new Date().toISOString();
  fs.writeFileSync(`${taskDirA}/meta.json`, JSON.stringify({ id: 'chk-a', protocol_version: 1, name: '改卡片', cli: 'claude', engine: 'claude', autonomy: 'full', workdir: wt('a', 'wf-a'),
    status: 'done', outcome: 'reported_done', created: at, finished: at, check_spec: { command: 'make test', source: 'task' },
    check: { command: 'make test', state: 'failed', exit_code: 3, started: at, finished: at, duration_ms: 10, tail: ['FAIL'], log: '' },
    report: { status: 'done', summary: 'ok', changed: [], commits: [], verified: [{ cmd: 'make test', ok: true }], assumptions: [], blockers: [] },
    coordination: { sequence: 0, acked_through: 0, messages: [], native_complete: true } }));
  fs.writeFileSync(`${taskDirA}/events.jsonl`, '');
  await ev(`__loom.switchContext('task:wf-a')`);
  // FT103-02: what each checkout's Agent does. The fake CLI's own states are
  // not chosen by the test, so the real cards get them on the page (the
  // dialog reads nothing else): b works for 3 minutes, c waits, a and d done.
  const agentStates = { a: 'done', b: 'working', c: 'waiting', d: 'done' };
  // A card refresh (refreshWs) replaces the cards with loomd's: the page's
  // api.agents applies the same states to every fresh list too.
  const setStates = () => ev(`import('/js/api.js').then(({ api }) => { const st = ${JSON.stringify(Object.fromEntries(Object.entries(agentStates).map(([n, v]) => [wt(n, 'wf-a'), v])))};
    const since = new Date(Date.now() - 3 * 60000 - 5000).toISOString();
    const put = (c) => { if (!st[c.cwd]) return false; c.state = st[c.cwd]; c.interrupted = false; c.stateStartedAt = since; return true; };
    if (!api.__tfAgents) { const real = api.__tfAgents = api.agents; api.agents = async (...a) => { const l = await real(...a); if (Array.isArray(l)) l.forEach(put); return l; }; }
    // The dialog reads cards after its taskChanges await. A live socket
    // may have refreshed them while that request was pending. Apply the
    // scenario's chosen states at that read boundary as well.
    if (!api.__tfChanges) { const real = api.__tfChanges = api.taskChanges; api.taskChanges = async (...a) => { const v = await real(...a); for (const c of __loom.app.agents.values()) put(c); return v; }; }
    let n = 0; for (const c of __loom.app.agents.values()) if (put(c)) n++; return n; })`);
  await wait(async () => (await setStates()) === 4, '四个仓库的 Agent 卡片');
  ok(await ev(`window.loom.command('taskProgress')`), '命令「任务进度…」');
  await until(q('.dialog .tp-rows'), '任务进度弹层');
  ok(await ev(`document.activeElement === document.querySelector('.dialog .tp-rows button.tp-cell')`), 'WOW-02 初始焦点在第一个可点的格子，不在标题栏 ×');
  const tp = await ev(`(() => { const out = {}; for (const r of document.querySelectorAll('.tp-row')) out[r.querySelector('.tp-name').title] = [...r.querySelectorAll('.tp-cell')].map((c) => c.textContent); return { rows: out, summary: document.querySelector('.tp-summary').textContent }; })()`);
  ok(JSON.stringify(tp.rows[wt('a', 'wf-a')]) === JSON.stringify(['完成', '已提交', '领先基线 1', '未推送 1', '复核失败']), 'a：完成 → 已提交 → 领先基线 1 → 未推送 1 → 复核失败：' + JSON.stringify(tp.rows[wt('a', 'wf-a')]));
  ok(JSON.stringify(tp.rows[wt('b', 'wf-a')]) === JSON.stringify(['工作中 · 3 分钟', '未提交 1', '领先基线 0', '没有远端']), 'b：工作中 · 3 分钟 → 未提交 1 → 领先基线 0 → 没有远端：' + JSON.stringify(tp.rows[wt('b', 'wf-a')]));
  ok(tp.summary.startsWith('c 的 Agent 在等你回答。还差：') && tp.summary.includes('a 推送和复核') && !tp.summary.includes('b 提交') && tp.summary.includes('b 的 Agent 还在改'),
    '总结：等你回答在最前；b 的 Agent 还在改，不算「还差：b 提交」：' + tp.summary + '（b 没跑过后台任务，没有复核格）');
  ok(await ev(`(document.querySelector('.tp-cell[data-key=check]')?.title || '').includes('退出码 3')`), '复核格悬停：任务和退出码');
  await ev(`document.querySelector('.tp-cell[data-key=check]').click()`);
  await until(`!document.querySelector('.dialog .tp-rows') && !!document.querySelector('.pane[data-pane="transcript:chk-a"]')`, '点「复核失败」：弹层关闭，打开这个任务的只读过程窗格');
  await setStates();
  await ev(`window.loom.command('taskProgress')`);
  await until(q('.dialog .tp-rows'), '再开任务进度');
  await snapshot('task-progress');
  const cAgent = await ev(`[...__loom.app.agents.values()].find((c) => c.cwd === ${JSON.stringify(wt('c', 'wf-a'))}).terminal`);
  await ev(`[...document.querySelectorAll('.tp-row')].find((r) => r.querySelector('.tp-name').title === ${JSON.stringify(wt('c', 'wf-a'))}).querySelector('.tp-cell[data-key=agent]').click()`);
  await until(`!document.querySelector('.dialog .tp-rows')`, '点「等你回答」：弹层关闭');
  await wait(async () => (await ev(`import('/js/terminals.js').then((m) => m.currentTerminalId())`)) === cAgent, '切到 c 的 Agent 终端');
  ok(true, '点「等你回答」：切到 c 的 Agent 终端');
  await ev(`window.loom.command('taskProgress')`);
  await until(q('.dialog .tp-rows'), '第三次打开任务进度');
  const beforeTerms = new Set((await terminalList()).map((t) => t.id));
  await ev(`[...document.querySelectorAll('.tp-row')].find((r) => r.textContent.includes('未推送 1')).querySelector('.tp-cell[data-key=push]').click()`);
  const pushTerm = await wait(async () => (await terminalList()).find((t) => !beforeTerms.has(t.id)) || false, '点「未推送」开终端', 15000);
  ok(pushTerm.cwd === wt('a', 'wf-a') && !(await ev(`!!document.querySelector('.dialog .tp-rows')`)), '点「未推送 1」：弹层关闭，在 a 的 worktree 开一个终端去推送');

  // ---- 3. unchecked, explicit base: exactly as before ----
  const before = (await terminalList()).length;
  const baseCalls = await requests('/^POST .*\\/task-base$/');
  const profileCalls = await requests('/^GET \\/api\\/agents\\/profiles$/');
  await ev(`window.loom.command('newTask')`);
  await until(q('#nt-name'), '再开对话框');
  await ev(`document.getElementById('nt-name').value = 'wf-b'; document.getElementById('nt-base').value = 'master'`);
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(repo('a'))}).querySelector('input').click()`);
  await click(byText('.dialog footer .btn', '创建'));
  await until(`__loom.app.ui.ctx === 'task:wf-b'`, '建任务 wf-b', 30000);
  ok(await requests('/^POST .*\\/task-base$/') === baseCalls, '显式基线：不 fetch');
  ok(await requests('/^GET \\/api\\/agents\\/profiles$/') === profileCalls, '不勾选：对话框不额外读取 Agent 列表');
  ok(git(wt('a', 'wf-b'), 'rev-parse', 'HEAD') === newer.a, '显式基线 master 照用（本地 master 已被快进）');
  await sleep(1500);
  ok((await terminalList()).length === before, '不勾选：不启动 Agent');

  // ---- 4. FT43-02: the base typed for wf-b is offered for repo a only ----
  await ev(`window.loom.command('newTask')`);
  await until(q('#nt-name'), '第三次打开新建任务');
  ok(await ev(`document.querySelector('.dialog .recent-chips').hidden`), '还没选仓库：不显示最近基线');
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(repo('a'))}).querySelector('input').click()`);
  ok(await ev(`(() => { const c = document.querySelector('.dialog .recent-chips'); return !c.hidden && [...c.querySelectorAll('button')].map((b) => b.textContent).join('|') === 'master' && document.getElementById('nt-base').value === ''; })()`), '选了 a：基线框下有「最近：master」，不自动填');
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(repo('b'))}).querySelector('input').click()`);
  ok(await ev(`document.querySelector('.dialog .recent-chips').hidden`), '再选 b（没用过 master）：两个仓库没有共同的最近基线，不显示');
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(repo('b'))}).querySelector('input').click()`);
  await ev(`document.querySelector('.dialog .recent-chips button').click()`);
  ok(await ev(`document.getElementById('nt-base').value === 'master'`), '点「最近：master」填入基线');
  // Repos were ticked, so × would ask 「放弃已填的内容？」 (FT54-01): leave by 「取消」.
  await ev(`${byText('.dialog footer .btn', '取消')}.click()`);
  await until(`!document.querySelector('#overlays .dialog')`, '取消关掉对话框');

  // ---- 4b. FT54-04: a CLI per repo ----
  {
    const ROLE = '\u0001role:', SKIP = '\u0001skip';
    const rowSel = (n) => `[...document.querySelectorAll('.nt-cli-row')].find((r) => r.querySelector('.nm').title === ${JSON.stringify(repo(n))})?.querySelector('select')`;
    const pick = (n, v) => ev(`(() => { const s = ${rowSel(n)}; s.value = ${JSON.stringify(v)}; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
    const shown = () => ev(`[...document.querySelectorAll('.nt-cli-row select')].map((s) => s.value)`);
    await ev(`window.loom.command('newTask')`);
    await until(q('#nt-name'), 'FT54-04：新建任务');
    await ev(`document.getElementById('nt-name').value = 'wf-mix'; document.getElementById('nt-base').value = 'master'`);
    await ev(`[...document.querySelectorAll('.repo-row')].forEach((r) => { const i = r.querySelector('input'); if (!i.checked) i.click(); })`);
    await ev(`document.getElementById('nt-agents').click()`);
    await until(`document.querySelectorAll('.nt-cli-row').length === 4 && [...document.getElementById('nt-cli').options].some((o) => o.value === ${JSON.stringify(ROLE + 'mixer')} && !o.disabled)`, '每个仓库一行 CLI，团队角色在下拉里');
    ok(await ev(`document.getElementById('nt-cli') === ${rowSel('a')} && [...document.getElementById('nt-cli').options].find((o) => o.value === ${JSON.stringify(ROLE + 'checker')})?.disabled === true`), '第一行是 #nt-cli；只读角色 checker 不可选');
    await pick('a', 'Task Agent');
    ok((await shown()).every((v) => v === 'Task Agent'), '默认：各行跟着第一行');
    await pick('b', 'Task Agent'); await pick('c', SKIP);
    await pick('a', ROLE + 'mixer');
    ok(JSON.stringify(await shown()) === JSON.stringify([ROLE + 'mixer', 'Task Agent', SKIP, ROLE + 'mixer']), '改第一行：没单独改过的 d 跟着变，b、c 保持');
    const lastLine = '核对混选的启动目录。';
    await ev(`document.getElementById('nt-prompt').value = ${JSON.stringify(lastLine)}`);
    await snapshot('cli-rows');
    await ev(`${byText('.dialog footer .btn', '创建')}.click()`);
    await until(`__loom.app.ui.ctx === 'task:wf-mix'`, '建任务 wf-mix', 30000);
    const mix = await wait(async () => { const l = (await terminalList()).filter((t) => t.context === 'task:wf-mix'); return l.length === 3 ? l : false; }, 'wf-mix 三个 Agent', 30000);
    const by = Object.fromEntries(mix.map((t) => [t.cwd, t.agent?.profile]));
    ok(by[wt('a', 'wf-mix')] === 'Mix Agent' && by[wt('b', 'wf-mix')] === 'Task Agent' && by[wt('d', 'wf-mix')] === 'Mix Agent' && !(wt('c', 'wf-mix') in by), `混选：a、d 按角色 mixer 用 Mix Agent，b 用 Task Agent，c 不启动（${JSON.stringify(by)}）`);
    ok(fs.existsSync(wt('c', 'wf-mix')), '不启动的仓库照样建 worktree');
    // The fixture appends one line at a time. Wait for the end of this
    // message before asserting anything about its list of sibling roots.
    const blog = await wait(() => { const s = agentLog('b'); return s.includes(lastLine) ? s : false; }, 'b 的完整首条消息', 30000);
    const prompt = blog.slice(blog.indexOf(`你负责 ${wt('b', 'wf-mix')}`));
    ok(prompt.includes(`- c: ${wt('c', 'wf-mix')}`) && prompt.includes('只读参考') && !blog.includes('每个仓库一个 Agent'),
      '首条消息保留只读兄弟目录，不推定所有仓库都启动了 Agent');
    await sleep(1000);
    ok(!agentLog('c').includes(`cwd=${wt('c', 'wf-mix')}`), 'c 没有启动 CLI');
  }

  // ---- 5. FT54-03: 「后台继续」 while creating; a 409 then a retry ----
  // The page's own create request is held until the user has left the dialog.
  // 「创建」 is clicked from script: earlier toasts sit over the dialog's bottom right.
  const pickOnly = (p) => ev(`[...document.querySelectorAll('.repo-row')].forEach((r) => { const i = r.querySelector('input'); if (i.checked !== (r.title === ${JSON.stringify(p)})) i.click(); })`);
  await ev(`(() => {
    window.__gate = new Promise((r) => { window.__release = r; });
    window.__rf = window.fetch;
    window.fetch = async (u, o) => { if (window.__gate && o?.method === 'POST' && /\\/tasks(\\/[^/]+\\/repos)?$/.test(String(u))) await window.__gate; return window.__rf(u, o); };
  })()`);
  await ev(`window.loom.command('newTask')`);
  await until(q('#nt-name'), '后台继续：对话框');
  await ev(`document.getElementById('nt-name').value = 'wf-b'; document.getElementById('nt-base').value = 'master'`); // taken by step 3
  await pickOnly(repo('d')); // the dialog may preselect the current task's repos
  await ev(`document.getElementById('nt-agents').click()`);
  await until(`document.getElementById('nt-agents').checked && [...document.getElementById('nt-cli').options].some((o) => o.value === 'Task Agent' && !o.disabled)`, '勾选启动 Agent，CLI 列表');
  await ev(`document.getElementById('nt-cli').value = 'Task Agent'`);
  await ev(`${byText('.dialog footer .btn', '创建')}.click()`);
  await until(`document.querySelector('.dialog .dlg-close')?.textContent === '后台继续'`, '× 变「后台继续」');
  await click(q('.dialog .dlg-close'));
  await until(`!document.querySelector('#overlays .dialog')`, '「后台继续」关掉对话框'); // the click lands after CDP replies under load
  ok(true, '「后台继续」关掉对话框');
  await ev(`window.__release(); window.__gate = null`);
  const failToast = await wait(() => ev(`[...document.querySelectorAll('.toast')].find((t) => t.textContent.includes('没有完成'))?.textContent || false`), '撞名的失败提示');
  ok(failToast.includes('「新建任务」没有完成：任务 wf-b 已存在'), `后台失败时提示原因（${failToast}）`);
  ok(!fs.existsSync(wt('d', 'wf-b')), '失败没有留下 worktree');
  await click(byText('.toast .toast-action', '打开'));
  await until(byText('.dialog .suggest .btn', '改用'), '「打开」带回对话框和建议名');
  const retry = await ev(`${byText('.dialog .suggest .btn', '改用')}.textContent.replace('改用 ', '')`);
  await click(byText('.dialog .suggest .btn', '改用'));
  const launched = (await terminalList()).length;
  await ev(`${byText('.dialog footer .btn', '创建')}.click()`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('task:' + retry)}`, `重开后建成 ${retry} 并切过去`, 30000);
  const lateAgents = await wait(async () => { const l = (await terminalList()).filter((t) => t.cwd === wt('d', retry)); return l.length === 1 ? l : false; }, '重开后照样启动 Agent', 30000);
  ok(lateAgents[0].context === 'task:' + retry && (await terminalList()).length === launched + 1, `重开后：切到 ${retry}，勾选的 Agent 照常启动（一个）`);
  // The held request itself succeeds after 「后台继续」: onLate does what the
  // dialog would have, except moving the user (FT135-01): the terminal area
  // stays where the user went; the toast offers 「打开任务」.
  const holdThenBackground = async (open, fill) => {
    await ev(`void (window.__gate = new Promise((r) => { window.__release = r; }))`); // void: evaluate would await the gate
    await ev(open);
    await until(q('.dialog .repo-pick'), '再开对话框');
    await ev(fill);
    await ev(`document.getElementById('nt-agents').click()`);
    await until(`document.getElementById('nt-agents').checked && [...document.getElementById('nt-cli').options].some((o) => o.value === 'Task Agent' && !o.disabled)`, '勾选启动 Agent，CLI 列表');
    await ev(`document.getElementById('nt-cli').value = 'Task Agent'`);
    await ev(`(${byText('.dialog footer .btn', '创建')} || ${byText('.dialog footer .btn', '添加')}).click()`);
    await until(`document.querySelector('.dialog .dlg-close')?.textContent === '后台继续'`, '× 变「后台继续」');
    await click(q('.dialog .dlg-close'));
    await until(`!document.querySelector('#overlays .dialog')`, '「后台继续」关掉对话框');
  };
  const toastWith = (text) => `[...document.querySelectorAll('.toast')].find((t) => t.textContent.includes(${JSON.stringify(text)}))`;
  const agentsIn = async (dir) => (await terminalList()).filter((t) => t.cwd === dir);
  const newTaskOpen = `window.loom.command('newTask')`;
  const newTaskFill = (name, r) => `document.getElementById('nt-name').value = ${JSON.stringify(name)}; document.getElementById('nt-base').value = 'master'; [...document.querySelectorAll('.repo-row')].forEach((row) => { const i = row.querySelector('input'); if (i.checked !== (row.title === ${JSON.stringify(repo(r))})) i.click(); })`;
  const addRepoOpen = (task) => `import('/js/tasks.js').then((m) => { void m.addRepoDialog(__loom.app.ws, ${JSON.stringify(task)}); })`;
  const addRepoFill = (r) => `document.getElementById('ar-base').value = 'master'; [...document.querySelectorAll('.repo-row')].find((row) => row.title === ${JSON.stringify(repo(r))}).querySelector('input').click()`;
  const here = await ev(`__loom.app.ui.ctx`);
  const bgItem = `document.querySelector('#statusbar [data-key=background]')`;
  for (const [what, open, fill, dir, made, job] of [
    ['新建任务', newTaskOpen, newTaskFill('wf-late', 'b'), wt('b', 'wf-late'), '已建任务「wf-late」', '后台 1 项：新建任务 wf-late…'],
    ['添加仓库', addRepoOpen('wf-late'), addRepoFill('d'), wt('d', 'wf-late'), '加入任务「wf-late」', '后台 1 项：给任务 wf-late 添加仓库…'],
  ]) {
    await holdThenBackground(open, fill);
    // FT134-02: while it runs the status bar says so, with its name.
    await until(`${bgItem}?.textContent === ${JSON.stringify(job)}`, `${what}：状态栏「${job}」`);
    ok(true, `${what}：后台进行时状态栏显示「${job}」`);
    await ev(`window.__release(); window.__gate = null`);
    await until(toastWith(made), `${what}：后台建成后照常 toast`, 30000);
    const bgAgent = await wait(async () => { const l = await agentsIn(dir); return l.length === 1 ? l : false; }, `${what}：后台建成后启动 Agent`, 30000);
    ok(bgAgent[0].context === 'task:wf-late', `${what}：后台建成后勾选的 Agent 照常启动，在任务上下文里`);
    await until(`!${bgItem}`, `${what}：后台完成状态已渲染`);
    ok(await ev(`!${bgItem}`), `${what}：完成后状态栏那一项消失`);
    ok(await ev(`__loom.app.ui.ctx === ${JSON.stringify(here)} && !!${toastWith(made)}.querySelector('.toast-action')?.textContent.includes('打开任务')`), `${what}：后台完成不切终端区上下文（仍是 ${here}），toast 带「打开任务」`);
    await ev(`${toastWith(made)}.querySelector('.toast-action').click()`);
    await until(`__loom.app.ui.ctx === ${JSON.stringify(what === '新建任务' ? 'task:wf-late' : 'root:' + wt('d', 'wf-late'))}`, `${what}：点「打开任务」才切过去`);
    await ev(`__loom.switchContext(${JSON.stringify(here)})`);
    await until(`__loom.app.ui.ctx === ${JSON.stringify(here)}`, '回到原上下文');
  }
  // FT134-01: the user went to another workspace before it finished: the
  // Agents are not started there; the toast says so and starts them on request.
  const other = await api('POST', '/api/workspaces', { projectId: project.project.id, name: '旁边' });
  await ev(`import('/js/state.js').then((m) => m.refreshProjectViews())`);
  for (const [what, open, fill, dir, made, ctx] of [
    ['新建任务', newTaskOpen, newTaskFill('wf-away', 'c'), wt('c', 'wf-away'), '已建任务「wf-away」', 'task:wf-away'],
    ['添加仓库', addRepoOpen('wf-away'), addRepoFill('a'), wt('a', 'wf-away'), '加入任务「wf-away」', 'root:' + wt('a', 'wf-away')],
  ]) {
    await holdThenBackground(open, fill);
    await ev(`__loom.switchWorkspace(${JSON.stringify(other.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(other.id)}`, `${what}：切到别的工作区`);
    await ev(`window.__release(); window.__gate = null`);
    await until(`${toastWith(made)}?.textContent.includes('还有 1 个 Agent 没启动')`, `${what}：toast 写明「还有 1 个 Agent 没启动」`, 30000);
    ok(await ev(`(() => { const t = ${toastWith(made)}; return t.classList.contains('err') && t.querySelector('.toast-action')?.textContent === '切过去并启动'; })()`), `${what}：按错误级别保留，带「切过去并启动」`);
    await sleep(500);
    ok((await agentsIn(dir)).length === 0, `${what}：不在原工作区时没有偷偷起 Agent`);
    await ev(`${toastWith(made)}.querySelector('.toast-action').click()`);
    await until(`__loom.app.wsId === ${JSON.stringify(wsId)} && __loom.app.ui.ctx === ${JSON.stringify(ctx)}`, `${what}：点「切过去并启动」先切回原工作区`, 30000);
    const started = await wait(async () => { const l = await agentsIn(dir); return l.length === 1 ? l : false; }, `${what}：切过去后启动 Agent`, 30000);
    ok(started[0].context === 'task:wf-away', `${what}：切过去后在任务上下文里启动勾选的那个 Agent`);
  }
  await ev(`window.fetch = window.__rf`);

  // ---- 6. FT144-01: retiring a task says what still runs in it ----
  const retireOpen = (task) => ev(`import('/js/tasks.js').then((m) => { void m.deleteTaskDialog(__loom.app.ws, ${JSON.stringify(task)}); })`);
  const cardsOf = (task) => `[...__loom.app.agents.values()].filter((a) => a.context === 'task:${task}')`;
  // The fake CLI never asks for permission: one real card is set to waiting
  // on the page, the only thing the dialog reads.
  // Keep the explicit waiting fixture when real idle card pushes replace the map
  // during the dialog's repository-status read.
  const askOn = (task) => ev(`(() => {
    const c = ${cardsOf(task)}[0]; window.__retireWaitingRun = c.run; c.state = 'waiting';
    if (!window.__retireStateKeeper) {
      window.__retireStateKeeper = __loom.bus.on('agents', () => {
        const card = __loom.app.agents.get(window.__retireWaitingRun); if (card) card.state = 'waiting';
      });
    }
    return c.terminal;
  })()`);
  const liveOf = async (ids) => (await terminalList()).filter((t) => ids.includes(t.id) && t.alive !== false).map((t) => t.id);
  const retireDialog = () => ev(`({ note: document.querySelector('.dialog .retire-running')?.textContent || '', rows: [...document.querySelectorAll('.dialog .retire-running li')].map((l) => l.textContent), btns: [...document.querySelectorAll('.dialog footer .btn')].map((b) => b.textContent), focus: document.activeElement?.textContent })`);
  await until(`${cardsOf('wf-away')}.length === 2`, '页面上有 wf-away 的两个 Agent 卡片');
  const awayIds = await ev(`${cardsOf('wf-away')}.map((a) => a.terminal)`);
  await askOn('wf-away');
  await retireOpen('wf-away');
  await until(q('.dialog .retire-running'), '退役确认框');
  let rd = await retireDialog();
  ok(rd.rows.length === 2 && rd.rows[0].includes('等你确认') && rd.note.includes('退役后它们继续运行，侧栏默认不再显示'), '列出还在运行的 2 个 Agent（等你确认的在前），写明退役后继续运行、侧栏不再显示：' + JSON.stringify(rd));
  ok(JSON.stringify(rd.btns) === JSON.stringify(['取消', '先去看看', '先结束这 2 个 Agent 再退役', '退役（保留 Agent）']) && rd.focus === '取消', '按钮：先去看看 / 先结束这些 Agent / 保留；默认焦点在「取消」：' + JSON.stringify(rd.btns));
  await click(byText('.dialog footer .btn', '先去看看'));
  await until(`!document.querySelector('#overlays .dialog') && __loom.app.ui.ctx === 'task:wf-away'`, '「先去看看」切到任务，不退役');
  ok(await ev(`__loom.app.ws.tasks.find((t) => t.name === 'wf-away')?.retired !== true`), '「先去看看」没有退役');
  // Ending fails (loomd refuses the close): nothing is retired, the toast says
  // which Agents are left; the next try works.
  await askOn('wf-away');
  await retireOpen('wf-away');
  await until(q('.dialog .retire-running'), '退役确认框（结束会失败）');
  await ev(`(() => { window.__rf2 = window.fetch; window.fetch = (u, o) => (o?.method === 'DELETE' && /\\/api\\/terminals\\//.test(String(u)) ? Promise.resolve(new Response(JSON.stringify({ error: '测试：关不掉' }), { status: 500 })) : window.__rf2(u, o)); })()`);
  await click(byText('.dialog footer .btn', '先结束这 2 个 Agent 再退役'));
  await until(toastWith('没有退役：'), '结束失败：toast「没有退役」');
  await ev(`window.fetch = window.__rf2`);
  ok(await ev(`__loom.app.ws.tasks.find((t) => t.name === 'wf-away')?.retired !== true`) && (await liveOf(awayIds)).length === 2, '结束失败：任务没有退役，两个 Agent 都还在');
  // One Agent ends between opening the dialog and choosing: the other is still
  // ended, the gone one counts as ended, then the task is retired.
  await askOn('wf-away');
  await retireOpen('wf-away');
  await until(q('.dialog .retire-running'), '再开退役确认框');
  await api('DELETE', `/api/terminals/${awayIds[1]}`);
  await click(byText('.dialog footer .btn', '先结束这 2 个 Agent 再退役'));
  await until(`__loom.app.ws.tasks.find((t) => t.name === 'wf-away')?.retired === true`, '结束 Agent 后退役', 30000);
  ok((await wait(async () => ((await liveOf(awayIds)).length === 0 ? 'none' : false), '两个 Agent 都结束了', 15000)) === 'none', '「先结束」：两个 Agent 都结束（中途已退出的那个也算），然后退役');
  // FT136-02: the retire toast undoes it through the 取消退役 request.
  const awayToast = toastWith('已退役项目任务「wf-away」');
  ok(await ev(`[...${awayToast}.querySelectorAll('.toast-action')].map((b) => b.textContent).join() === '撤销'`), '退役提示带「撤销」');
  await ev(`${awayToast}.querySelector('.toast-action').click()`);
  await until(`__loom.app.ws.tasks.find((t) => t.name === 'wf-away')?.retired === false && !!${toastWith('已撤销退役「wf-away」')}`, '点「撤销」：任务回到活动列表，提示已撤销');
  // Keep them: retired, they keep running; the toast leads to the retired list.
  await until(`${cardsOf('wf-late')}.length === 2`, '页面上有 wf-late 的两个 Agent 卡片');
  const lateIds = await ev(`${cardsOf('wf-late')}.map((a) => a.terminal)`);
  await askOn('wf-late');
  await retireOpen('wf-late');
  await until(q('.dialog .retire-running'), 'wf-late 的退役确认框');
  await click(byText('.dialog footer .btn', '退役（保留 Agent）'));
  await until(`__loom.app.ws.tasks.find((t) => t.name === 'wf-late')?.retired === true`, '保留 Agent 退役');
  ok((await liveOf(lateIds)).length === 2, '保留：两个 Agent 都还在运行');
  const keptToast = toastWith('已退役项目任务「wf-late」，2 个 Agent 仍在运行');
  ok(await ev(`[...${keptToast}.querySelectorAll('.toast-action')].map((b) => b.textContent).join() === '撤销,显示已退役任务'`), 'toast 写明仍在运行，带「撤销」和「显示已退役任务」');
  await ev(`[...${keptToast}.querySelectorAll('.toast-action')].find((b) => b.textContent === '显示已退役任务').click()`);
  await until(`document.querySelector('.dialog input[aria-label="显示已退役任务"]')?.checked && !!${dirRow('task:wf-late')}`, '点了打开目录选择器，已勾「显示已退役任务」，列出 wf-late');
  await ev(`document.querySelector('.dialog .dlg-close').click()`);

  // ---- 7. FT134-02: a reload while 「后台继续」 waits ----
  // (a) loomd created the task, the page reloaded before it saw the answer:
  // the reloaded page says it was created and starts the ticked Agent.
  await ev(`(() => { window.__rf3 = window.fetch; window.fetch = async (u, o) => { const r = await window.__rf3(u, o); if (o?.method === 'POST' && /\\/tasks$/.test(String(u))) await new Promise(() => {}); return r; }; })()`);
  await ev(newTaskOpen);
  await until(q('.dialog .repo-pick'), '对话框（会在等结果时重新载入）');
  await ev(newTaskFill('wf-reload', 'c'));
  await ev(`document.getElementById('nt-agents').click()`);
  await until(`[...document.getElementById('nt-cli').options].some((o) => o.value === 'Task Agent' && !o.disabled)`, 'CLI 列表');
  await ev(`document.getElementById('nt-cli').value = 'Task Agent'; ${byText('.dialog footer .btn', '创建')}.click()`);
  await until(`document.querySelector('.dialog .dlg-close')?.textContent === '后台继续'`, '× 变「后台继续」');
  await click(q('.dialog .dlg-close'));
  await wait(async () => (await api('GET', '/api/workspaces')).find((w) => w.id === wsId)?.tasks?.some((t) => t.name === 'wf-reload'), 'Argo 已建好 wf-reload', 30000);
  // (c) BG251-01: a create loomd refuses for the name (wf-late is retired),
  // its 409 held from the page too: after the reload the same-named task is
  // not claimed as this request's, nothing starts in it.
  const lateBefore = (await agentsIn(wt('b', 'wf-late'))).length;
  await ev(newTaskOpen);
  await until(q('.dialog .repo-pick'), '对话框（同名会被拒）');
  await ev(newTaskFill('wf-late', 'b'));
  await ev(`document.getElementById('nt-agents').click()`);
  await until(`[...document.getElementById('nt-cli').options].some((o) => o.value === 'Task Agent' && !o.disabled)`, 'CLI 列表（同名）');
  await ev(`document.getElementById('nt-cli').value = 'Task Agent'; ${byText('.dialog footer .btn', '创建')}.click()`);
  await until(`document.querySelector('.dialog .dlg-close')?.textContent === '后台继续'`, '× 变「后台继续」（同名）');
  await click(q('.dialog .dlg-close'));
  await sleep(1000); // loomd answers the refused create at once
  // (b) and one whose request never left the page.
  await ev(`void (window.__gate = new Promise(() => {}))`);
  await ev(`window.fetch = ((f) => async (u, o) => { if (window.__gate && o?.method === 'POST' && /\\/tasks$/.test(String(u))) await window.__gate; return f(u, o); })(window.fetch)`);
  await ev(newTaskOpen);
  await until(q('.dialog .repo-pick'), '对话框（请求不会发出）');
  await ev(newTaskFill('wf-lost', 'c'));
  await ev(`${byText('.dialog footer .btn', '创建')}.click()`);
  await until(`document.querySelector('.dialog .dlg-close')?.textContent === '后台继续'`, '× 变「后台继续」');
  await click(q('.dialog .dlg-close'));
  ok(await ev(`${bgItem}?.textContent === '后台 3 项…'`), '状态栏：后台 3 项');
  await page.send('Page.reload');
  await until('document.documentElement.dataset.ready==="1"', '重新载入后页面就绪');
  await until(`!!${toastWith('已建任务「wf-reload」（页面重新载入前已在后台建好）')}`, '重新载入后补一条「已建任务」');
  ok(await ev(`${toastWith('已建任务「wf-reload」')}.querySelector('.toast-action')?.textContent === '打开任务'`), '补的提示带「打开任务」');
  const reloadAgent = await wait(async () => { const l = await agentsIn(wt('c', 'wf-reload')); return l.length === 1 ? l : false; }, '重新载入后启动勾选的 Agent', 30000);
  ok(reloadAgent[0].context === 'task:wf-reload', '重新载入后：勾选的 Agent 在任务上下文里启动（一个）');
  await until(`!!${toastWith('「新建任务 wf-lost」没有结果')}`, '没发出去的那个：说没有结果');
  await until(`!!${toastWith('「新建任务 wf-late」没有结果')}`, '因重名被拒的那个：说没有结果');
  ok(await ev(`${toastWith('「新建任务 wf-late」没有结果')}.textContent.includes('已有的同名任务不是这次建的')`), '被拒的：写明同名任务不是这次建的');
  ok(!(await api('GET', '/api/workspaces')).find((w) => w.id === wsId)?.tasks?.some((t) => t.name === 'wf-lost'), 'wf-lost 确实没建');
  ok(await ev(`!${toastWith('已建任务「wf-late」')} && !${toastWith('已建任务「wf-away」')} && !${bgItem}`), '已经收尾的不再补提示；新页面没有后台项');
  await sleep(1500);
  ok((await agentsIn(wt('c', 'wf-reload'))).length === 1, '不重复启动 Agent');
  ok((await agentsIn(wt('b', 'wf-late'))).length === lateBefore, '被拒的：没有在已有的同名任务里启动 Agent');

  // ---- 5. the task branch is checked out elsewhere (err_proto, audit S3) ----
  const elsewhere = `${runtime}/elsewhere-b`;
  git(repo('b'), 'worktree', 'add', '-q', '-b', 'wf-c', elsewhere);
  await ev(`window.loom.command('newTask')`);
  await until(q('#nt-name'), '第四次开对话框');
  await ev(`document.getElementById('nt-name').value = 'wf-c'; document.getElementById('nt-base').value = 'master'`);
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(repo('b'))}).querySelector('input').click()`);
  // The reload step's 「已建任务」 toast (it has an action, so it stays) sits
  // over the dialog footer: a mouse click would land on it.
  await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove())`);
  await click(byText('.dialog footer .btn', '创建'));
  await until(q('.dialog .error-text .err-summary'), '对话框里的错误');
  const shown = await ev(`(() => { const box = document.querySelector('.dialog .error-text'); const d = box.querySelector('details.err-detail'); return { line: box.querySelector('.err-summary').textContent, open: d?.open, label: d?.querySelector('summary')?.textContent, raw: d?.querySelector('pre.err-raw')?.textContent || '' }; })()`);
  ok(shown.line === `为 ${repo('b')} 创建 worktree 失败，已回滚本次创建的 worktree 和分支：分支 wf-c 已经在另一个工作树 ${elsewhere} 里用着`, `摘要说清是分支被占用（${shown.line}）`);
  ok(!shown.line.includes('目标已存在') && !shown.line.includes('fatal:'), '不再归为「目标已存在」，git 原文不在摘要里');
  ok(shown.open === false && shown.label === '详情' && shown.raw.includes('fatal:') && shown.raw.includes('wf-c'), 'git 的原文在折叠的「详情」里');
  ok(!fs.existsSync(wt('b', 'wf-c')), '没有留下 worktree');
  await snapshot('branch-in-use');
  await click(byText('.dialog footer .btn', '取消'));

  // FT105-01: worktrees made outside Argo whose directory names carry the
  // repository but share a branch are one task; 「移出任务」 / 「归入任务…」 on a
  // worktree row change only the grouping.
  const sdB = wt('b', 'sd-trace-b'), sdC = wt('c', 'sd-trace-c');
  git(repo('b'), 'worktree', 'add', '-q', '-b', 'trace/sd', sdB);
  git(repo('c'), 'worktree', 'add', '-q', '-b', 'trace/sd', sdC);
  await until(`(__loom.app.ws.tasks.find((t) => t.name === 'sd')?.roots || []).length === 2`, '同一分支的两个 worktree 归成任务 sd', 30000);
  // The chooser is opened fresh each time; a single-repository task is one
  // row (W-04) keyed by the task.
  const rowMenu = async (key, item) => {
    while (await ev(`!!document.querySelector('.dialog .dlg-close')`)) { await ev(`document.querySelector('.dialog .dlg-close').click()`); await sleep(100); }
    await openDirs();
    await until(dirRow(key), '目录选择器里有 ' + key);
    await ev(`${dirRow(key)}.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 200, clientY: 200 }))`);
    await until(byText('.menu [role=menuitem]', item), `${key} 右键有「${item}」`);
    await ev(`${byText('.menu [role=menuitem]', item)}.click()`);
  };
  await rowMenu('root:' + sdC, '移出任务');
  await until(`__loom.app.ws.tasks.some((t) => t.name === 'sd-trace-c' && t.roots.length === 1) && !__loom.app.ws.tasks.some((t) => t.name === 'sd')`, '移出后 c 单独成任务');
  await rowMenu('task:sd-trace-c', '归入任务…');
  await until(`[...(document.getElementById('task-of-target')?.options || [])].some((o) => o.value === 'sd-trace-b')`, '归入任务对话框列出 sd-trace-b');
  await ev(`document.getElementById('task-of-target').value = 'sd-trace-b'`);
  await snapshot('ft105-task-of');
  await click(byText('.dialog footer .btn', '归入'));
  await until(`__loom.app.ws.tasks.find((t) => t.name === 'sd-trace-b')?.roots.length === 2`, '归入后两个 worktree 在任务 sd-trace-b');
  ok(git(sdC, 'rev-parse', '--abbrev-ref', 'HEAD') === 'trace/sd' && fs.existsSync(sdB) && fs.existsSync(sdC), '分组只改显示：目录与分支不变');

  assert.deepEqual(errors, []);
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} task-flow assertions; Chromium errors 0`);
} catch (e) {
  console.error(e.stack);
  if (page) {
    try { await snapshot('failure'); fs.writeFileSync(`${out}/failure-dom.txt`, await ev('document.body.innerText')); } catch {}
  }
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, failure: String(e), count: checks.length }, null, 2));
  process.exitCode = 1;
} finally {
  if (page) page.close();
  if (chrome) await chrome.close();
  try {
    if (fs.existsSync(socket)) {
      const conn = net.createConnection(socket);
      const frame = (obj) => { const data = Buffer.from(JSON.stringify(obj)); const head = Buffer.alloc(5); head[0] = 74; head.writeUInt32BE(data.length, 1); return Buffer.concat([head, data]); };
      let buf = Buffer.alloc(0), phase = 0;
      await new Promise((resolve) => {
        conn.on('error', resolve);
        conn.on('connect', () => conn.write(frame({ op: 'hello', version: 1 })));
        conn.on('data', (d) => {
          buf = Buffer.concat([buf, d]);
          while (buf.length >= 5 && buf.length >= 5 + buf.readUInt32BE(1)) {
            const n = buf.readUInt32BE(1); const obj = JSON.parse(buf.subarray(5, n + 5)); buf = buf.subarray(n + 5);
            if (phase++ === 0) conn.write(frame({ op: 'list' }));
            else { for (const t of obj.terminals || []) { allPids.add(t.pid); conn.write(frame({ op: 'kill', id: t.id })); } conn.end(); resolve(); }
          }
        });
        setTimeout(() => { try { conn.end(); } catch {} resolve(); }, 3000);
      });
    }
  } catch {}
  await sleep(3300);
  for (const child of children.reverse()) { try { await stop(child); } catch { try { process.kill(-child.pid, 'SIGKILL'); } catch {} } }
  await sleep(350);
  for (const pid of allPids) { try { process.kill(pid, 'SIGTERM'); } catch {} }
  await sleep(400);
  const alive = [];
  for (const pid of allPids) {
    try { process.kill(pid, 0); const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8'); if (!stat.includes(') Z ')) alive.push(pid); } catch {}
  }
  fs.rmSync(runtime, { recursive: true, force: true });
  const cleanup = { runtimeRemoved: !fs.existsSync(runtime), remainingPids: alive, profilesRemoved: !chrome || !fs.existsSync(chrome.profile) };
  fs.writeFileSync(`${out}/cleanup.json`, JSON.stringify(cleanup, null, 2));
  console.log('CLEANUP ' + JSON.stringify(cleanup));
  if (alive.length) process.exitCode = 1;
}
