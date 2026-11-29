#!/usr/bin/env node
// Workspace checkpoints end to end against a real loomd (not the web mock):
// two Git repositories in one workspace, create a checkpoint, modify files,
// open the list popup, compare against the current worktree, show the restore
// confirmation including the other-workspace working-Agent warning, untick
// everything but one file (its inline diff shows the change), restore it and
// prove the other files stayed untouched, undo it from the result page; the
// empty list says the automatic switch is off and offers to turn it on, an
// automatic failure shows on top, a row can be pinned and survives 清理, the
// retention count is edited in settings; then an Agent in
// the same workspace commits and stages: the confirmation names the HEAD and
// index drift, 「同时重置暂存区」 resets only the index, 「告诉 Agent」 queues
// the file list for it, and the list shows usage with 清理. 「打断」 (FT13-01):
// an Agent that stops on Esc is interrupted from the overview card, the pane
// head offers 「撤回这一轮的改动…」 on that turn's automatic checkpoint, and
// 「打断多个 Agent…」 stops it again from the palette. Private HOME,
// random port, a fake Claude CLI for the warning state, headless Chromium.
//
//   node web/dev/e2e-checkpoints.mjs [--loomd <binary>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { fakeCLI, loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = shotsDir(argv, '/tmp/argo-feedback-20261101/checkpoints-evidence');
const KEEP = argv.includes('--keep');
const W = 1280, H = 900;

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-checkpoints-e2e-'));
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
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// A Claude stand-in driven by typed lines (same contract as e2e-misc-real).
fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read l
hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"hi\\"}"
echo "FAKE-WORKING"; read l
hook "{\\"hook_event_name\\":\\"PermissionRequest\\",\\"session_id\\":\\"$sid\\",\\"tool_name\\":\\"Bash\\",\\"tool_input\\":{\\"command\\":\\"echo hi\\"}}"
echo "FAKE-ASKING"; read l
hook "{\\"hook_event_name\\":\\"Stop\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-DONE"; read l
`), { mode: 0o755 });
// A Claude stand-in whose turns end only on Esc, like Claude Code's. It logs
// its arguments per launch and keeps a transcript, so 「重启」 can resume it.
fs.writeFileSync(path.join(BIN, 'fakestop'), fakeCLI(loomd, `#!/bin/sh
echo "$*" >> "${path.join(base, 'args.log')}"
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id|--resume) sid="$2"; shift;; esac; shift; done
proj=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
mkdir -p "$HOME/.claude/projects/$proj"
echo '{"type":"user","cwd":"'"$PWD"'"}' >> "$HOME/.claude/projects/$proj/$sid.jsonl"
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"
esc=$(printf '\\033')
while read l; do
  hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"hi\\"}"
  echo "FAKE-WORKING (esc to interrupt)"
  old=$(stty -g); stty raw -echo
  while c=$(dd bs=1 count=1 2>/dev/null); [ "$c" != "$esc" ]; do :; done
  stty "$old"
  hook "{\\"hook_event_name\\":\\"Stop\\",\\"session_id\\":\\"$sid\\"}"
  echo "FAKE-STOPPED"; echo stopped >> "${path.join(base, 'esc.log')}"
done
`), { mode: 0o755 });
// The shared fake CLI (fake-agent.mjs) for an Agent whose record shows a
// real-shaped Write call (D73's one-time prompt).
const CTL = path.join(base, 'ctl');
fs.mkdirSync(CTL, { recursive: true });
fs.writeFileSync(path.join(BIN, 'fakeedit'), `#!/bin/sh\nFAKE_NAME=fakeedit FAKE_CTL=${JSON.stringify(CTL)} FAKE_LOOMD=${JSON.stringify(loomd)} exec node ${JSON.stringify(path.join(path.dirname(new URL(import.meta.url).pathname), 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }, { name: 'FakeStop', engine: 'claude', command: 'fakestop' }, { name: 'FakeEdit', engine: 'claude', command: 'fakeedit' }],
}), { mode: 0o600 });

const api = path.join(base, 'api');
const web = path.join(base, 'web');
const side = path.join(base, 'side'); // its own project: a workspace with no checkpoint
const git = (cwd, args) => spawnSync('git', args, { cwd, env, encoding: 'utf8' });
const write = (p, body) => { fs.mkdirSync(path.dirname(p), { recursive: true }); fs.writeFileSync(p, body); };
for (const [dir, files] of [[api, { 'a.txt': 'api-one\n', 'sub/b.txt': 'api-bee\n' }], [web, { 'w.txt': 'web-one\n' }], [side, { 's.txt': 'side\n' }]]) {
  fs.mkdirSync(dir, { recursive: true });
  git(dir, ['init', '-q', '-b', 'main']);
  git(dir, ['config', 'user.name', 'Test']);
  git(dir, ['config', 'user.email', 'test@example.com']);
  for (const [name, body] of Object.entries(files)) write(path.join(dir, name), body);
  git(dir, ['add', '-A']);
  git(dir, ['commit', '-qm', 'init']);
}

const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const sha = (dir, rev) => git(dir, ['rev-parse', rev]).stdout.trim();
let chrome = null;
let failed = null;

try {
  const port = await freePort();
  const BASE = `http://127.0.0.1:${port}`;
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const req = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok && res.status !== 207) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const health = await req('GET', '/api/health');
  ok(health.capabilities?.length > 0, 'Argo 就绪');

  // ---- workspace: one project, two explicitly added repositories ----
  const project = (await req('POST', '/api/projects', { name: 'checkpoint-e2e', path: api })).project;
  await req('POST', `/api/projects/${project.id}/roots`, { path: web });
  const wsA = (await req('GET', '/api/workspaces')).find((w) => w.projectId === project.id);
  ok(!!wsA && wsA.focus.length === 0, '默认工作区关注集合为空（使用项目手动添加的目录）');
  const wsB = await req('POST', '/api/workspaces', { projectId: project.id, name: '另一工作区' });
  const sideProject = (await req('POST', '/api/projects', { name: 'side', path: side })).project;
  const wsC = (await req('GET', '/api/workspaces')).find((w) => w.projectId === sideProject.id);
  await req('PUT', `/api/workspaces/${wsB.id}`, { focus: [api] });
  const settings = await req('GET', `/api/checkpoints/settings?ws=${wsA.id}`);
  ok(settings.auto === false, '自动创建检查点默认关闭');

  // ---- another workspace gets a working Agent in the same repo ----
  const agent = await req('POST', '/api/agents', { ws: wsB.id, cwd: api, profile: 'FakeClaude', context: 'root:' + api, cols: 100, rows: 24 });
  const runID = agent.agent.run;
  const agentState = async () => (await req('GET', `/api/agents?ws=${wsB.id}`)).find((a) => a.run === runID)?.state;
  const waitState = async (want, timeout = 20000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) { if (await agentState() === want) return true; await sleep(100); }
    return false;
  };
  await waitState('done');
  await req('POST', `/api/terminals/${agent.id}/input`, { data: 'go\r' });
  ok(await waitState('working'), '另一工作区的 Agent 进入 working');

  // ---- create: user git state must not change ----
  const before = { head: sha(api, 'HEAD'), branch: git(api, ['rev-parse', '--abbrev-ref', 'HEAD']).stdout.trim(), status: git(api, ['status', '--porcelain=v1']).stdout };
  const created = await req('POST', `/api/checkpoints?ws=${wsA.id}`, {});
  const cp1 = created?.checkpoint;
  ok(!!cp1 && cp1.repos.length === 2 && cp1.files === 0, '第一个检查点覆盖两个仓库');
  const after = { head: sha(api, 'HEAD'), branch: git(api, ['rev-parse', '--abbrev-ref', 'HEAD']).stdout.trim(), status: git(api, ['status', '--porcelain=v1']).stdout };
  ok(JSON.stringify(before) === JSON.stringify(after), '创建检查点不改 HEAD、分支和 git status');
  ok(git(api, ['rev-parse', '--verify', `refs/argo/checkpoints/${wsA.id}/${cp1.id}`]).status === 0, '私有引用 refs/argo/checkpoints/<ws>/<id> 已写入');

  // ---- modify working trees ----
  write(path.join(api, 'a.txt'), 'api-two\n');
  write(path.join(api, 'new.txt'), 'brand new\n');
  write(path.join(web, 'w.txt'), 'web-two\n');

  // ---- compare: backend spec, then the page request ----
  const apiCommit = cp1.repos.find((x) => x.path === fs.realpathSync(api)).commit;
  const cmp = await req('POST', `/api/checkpoints/${cp1.id}/compare?ws=${wsA.id}`, { repo: api });
  ok(cmp.spec.kind === 'refs' && cmp.spec.mode === 'direct' && cmp.spec.base === apiCommit, '对比 spec 使用检查点提交作为 base');
  ok(git(api, ['show', `${cmp.spec.head}:a.txt`]).stdout === 'api-two\n', '对比的 head 是当前工作树快照');

  // ---- page ----
  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) { const m = p.exceptionDetails.exception?.description || p.exceptionDetails.text; errors.push(m); console.error('page exception:', m, 'url=', p.exceptionDetails.url, 'line=', p.exceptionDetails.lineNumber, 'col=', p.exceptionDetails.columnNumber); } });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') { const m = p.args.map((a) => a.value ?? a.description).join(' '); errors.push(m); console.error('page console:', m); } });
  // The C-2 step provokes exactly one 409 from a restore on purpose.
  const expected409 = (u, t) => /\/api\/checkpoints\/[^/]+\/restore/.test(u) && t.includes('409');
  page.on('Log.entryAdded', (p) => { const u = p.entry.url || ''; if (p.entry.level === 'error' && !u.includes('/vscode/') && !u.includes('/api/ext/example/') && !expected409(u, p.entry.text)) { console.error('page log:', p.entry.text, u); errors.push(p.entry.text); } });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; }` });
  await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
  const until = async (js, msg, timeout = 15000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(80);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  let step = 0;
  const shot = async (name, width = W) => {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height: H, deviceScaleFactor: 1, mobile: false });
    await sleep(250);
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}-${width}.png`);
    fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
    console.log('  📷', file);
    if (width !== W) await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
    return file;
  };
  const top = `[...document.querySelectorAll('#overlays .dialog')].at(-1)`;
  const topButton = (label) => `[...(${top})?.querySelectorAll('button') || []].filter((b) => b.offsetParent !== null).find((b) => b.textContent.trim() === ${JSON.stringify(label)})`;
  const click = async (expr, msg) => {
    const done = await ev(`(() => { const e = ${expr}; if (!e) return false; e.click(); return true; })()`);
    if (!done) throw new Error('找不到可点击元素：' + msg);
    await sleep(150);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '页面打开默认工作区');
  ok(!!(await ev('!!__loom.checkpoints && typeof __loom.checkpoints.openCheckpoints === "function"')), '页面加载检查点模块');

  // D73/FT16-04: the first Agent that changes a file in a workspace with no
  // checkpoint gets one 「开启自动检查点？」 prompt in its pane head; 「不用」
  // answers it for good (loomd keeps the answer).
  await until(`__loom.app.checkpointSynced === true`, '页面在启动后读到检查点设置');
  const editor = await req('POST', '/api/agents', { ws: wsC.id, cwd: side, profile: 'FakeEdit', context: 'root:' + side, cols: 100, rows: 24 });
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsC.id)}).then(() => true)`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsC.id)} && !!__loom.term.paneOf(${JSON.stringify(editor.id)})`, '切到没有检查点的工作区，Agent 窗格可见', 20000);
  await sleep(1500); // the fake CLI shows its prompt
  ok(!(await ev(`!!document.querySelector('.pane-ck-hint')`)), 'Agent 还没改文件时不提示');
  await req('POST', `/api/terminals/${editor.id}/input`, { data: '[fake {"edit":["d73.txt","from the agent\\n"]}]\r' });
  await until(`document.querySelector('.pane-ck-hint')?.closest('.pane-head')`, 'Agent 改了文件后窗格头提示一次', 30000);
  ok(fs.readFileSync(path.join(side, 'd73.txt'), 'utf8') === 'from the agent\n', 'fake CLI 真的写了文件');
  ok(await ev(`document.querySelectorAll('.pane-ck-hint').length === 1`), '只有一个窗格显示提示');
  await shot('d73-hint', 1280);
  await shot('d73-hint', 900);
  await click(`[...document.querySelector('.pane-ck-hint').querySelectorAll('button')].find((b) => b.textContent === '不用')`, '不用');
  for (const t0 = Date.now(); Date.now() - t0 < 5000 && !(await req('GET', '/api/checkpoints/settings')).hintAnswered; await sleep(100));
  ok((await req('GET', '/api/checkpoints/settings')).hintAnswered === true && (await req('GET', '/api/checkpoints/settings')).auto === false, '「不用」记在 Argo，自动开关仍关');
  await req('POST', `/api/terminals/${editor.id}/input`, { data: '[fake {"edit":["d73b.txt","again\\n"]}]\r' });
  await sleep(2000);
  ok(!(await ev(`!!document.querySelector('.pane-ck-hint')`)), '回答过之后不再提示');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)}).then(() => true)`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '回到默认工作区');

  // C-08: an empty list says the automatic switch is off and can turn it on;
  // an automatic failure is shown on top of the list.
  await ev(`(() => { window.__settingsFetch = window.fetch; window.fetch = async (u, o) => { const r = await window.__settingsFetch(u, o); if (!String(u).includes('/api/checkpoints/settings') || (o?.method || 'GET') !== 'GET') return r; const v = await r.json(); return new Response(JSON.stringify({ ...v, autoError: { at: '2026-11-05T12:00:00Z', message: '模拟自动失败' } }), { status: 200, headers: { 'Content-Type': 'application/json' } }); }; })()`);
  await ev(`(() => { __loom.checkpoints.openCheckpoints(__loom.app.workspaces.find((w) => w.id === ${JSON.stringify(wsB.id)})); return true; })()`);
  await until(`document.querySelector('.ck-empty button[data-auto-on]')`, '空列表提示自动检查点关闭');
  ok(await ev(`document.querySelector('.ck-empty').textContent.includes('自动检查点没有开启，Agent 改文件前不会自动存档') && document.querySelector('.ck-empty').textContent.includes('对所有工作区生效') && !!document.querySelector('.ck-empty button[data-create-now]')`), '空状态写明自动检查点没开、何时创建，并可当场创建（FT32-03）');
  ok(await ev(`!document.querySelector('.ck-auto-error').hidden && document.querySelector('.ck-auto-error').textContent.includes('模拟自动失败')`), '列表顶部显示上次自动失败');
  ok(await ev(`document.querySelector('.ck-dialog > .hint').textContent.includes('.gitignore 忽略的文件')`), '列表说明写明不包含被 .gitignore 忽略的文件');
  await shot('list-empty', 1280);
  await ev(`window.fetch = window.__settingsFetch`);
  // 「现在创建一个」, then the non-empty list still says auto is off.
  await click(`document.querySelector('.ck-empty button[data-create-now]')`, '现在创建一个');
  await until(`document.querySelector('.ck-row') && !document.querySelector('.ck-auto-off').hidden`, '创建后列表顶部仍说明自动检查点没开');
  ok((await req('GET', `/api/checkpoints?ws=${wsB.id}`)).length === 1, '空状态的「现在创建一个」创建了检查点');
  await shot('list-auto-off', 1280);
  await click(`document.querySelector('.ck-auto-off button[data-auto-on]')`, '开启自动检查点');
  await until(`document.querySelector('.ck-auto-off').hidden`, '开启后顶部说明消失');
  ok((await req('GET', `/api/checkpoints/settings?ws=${wsB.id}`)).auto === true, '「开启自动检查点」打开了服务端自动开关');
  await req('PUT', '/api/checkpoints/settings', { auto: false });
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
  await until(`!document.querySelector('#overlays .dialog')`, '空列表关闭');

  // list popup at normal and narrow widths
  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelectorAll('.ck-row').length >= 1`, '检查点列表弹出');
  ok(await ev(`[...document.querySelectorAll('.ck-row')].some((r) => r.textContent.includes('无未提交改动'))`), '没有改动的检查点显示「无未提交改动」');
  await shot('list', 1280);
  await shot('list', 900);

  // compare from the row (assert the exact review message the page queued)
  await click(`[...document.querySelector('.ck-row[data-checkpoint="${cp1.id}"]')?.querySelectorAll('button') || []].find((b) => b.textContent.includes('与当前对比'))`, '与当前对比');
  await until(`(${top})?.querySelector('select')`, '对比仓库选择框');
  await ev(`(() => { const s = (${top}).querySelector('select'); const i = [...s.options].findIndex((o) => o.textContent === 'api'); if (i < 0) throw new Error('没有 api'); s.value = String(i); s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await click(topButton('确定'), '确定对比仓库');
  const pickedCompare = await until(`(() => { const l = __loom.checkpoints.lastComparison(); return l && l.message ? l : null; })()`, '页面发出对比请求');
  const last = pickedCompare.message;
  ok(last.mode === 'refs' && last.base === apiCommit && last.head === pickedCompare.response.headCommit && last.repo === api, '页面交给 VS Code 的对比参数正确');
  ok(git(api, ['show', `${last.head}:a.txt`]).stdout === 'api-two\n', '页面打开的对比 head 指向当前工作树快照');

  // restore confirmation: warning because wsB's Agent is working in api
  await click(`[...document.querySelector('.ck-row[data-checkpoint="${cp1.id}"]')?.querySelectorAll('button') || []].find((b) => b.textContent.includes('恢复'))`, '恢复');
  await until(`${top}?.querySelector('.ck-warning')`, '恢复计划显示其他工作区 Agent 警告', 20000);
  ok(await ev(`(${top}).querySelector('.ck-warning').textContent.includes('另一工作区')`), '警告写明另一个工作区与其仓库');
  await shot('confirm-warning', 1280);

  // the Agent stops working (waiting), then reopen the plan without warning
  await req('POST', `/api/terminals/${agent.id}/input`, { data: 'next\r' });
  ok(await waitState('waiting'), 'Agent 进入 waiting');
  await click(topButton('取消'), '取消恢复计划');
  await until(`!${top}?.querySelector('.ck-repo')`, '恢复计划关闭');
  await click(`[...document.querySelector('.ck-row[data-checkpoint="${cp1.id}"]')?.querySelectorAll('button') || []].find((b) => b.textContent.includes('恢复'))`, '恢复');
  await until(`${top}?.querySelector('.ck-repo') && !${top}?.querySelector('.ck-warning')`, '无警告的恢复计划', 20000);
  await shot('confirm', 900);

  // C-05: untick everything except api/a.txt, look at its diff, restore it
  const fileBox = (rel, repo = api) => `[...(${top}).querySelectorAll('.ck-repo')].find((x) => x.dataset.repo === ${JSON.stringify(repo)})?.querySelector('.ck-file[data-rel="' + ${JSON.stringify(rel)} + '"] input')`;
  ok(await ev(`(${top}).querySelectorAll('.ck-file input[data-path]').length === 3 && [...(${top}).querySelectorAll('.ck-file input[data-path]')].every((b) => b.checked)`), '确认页每个文件都有复选框，默认全选');
  ok(await ev(`(${top}).textContent.includes('.gitignore 忽略的文件')`), '确认页写明不包含被 .gitignore 忽略的文件');
  await click(`(${top}).querySelector('input[data-repo-box="${web}"]')`, '取消勾选 web 仓库');
  await click(fileBox('new.txt'), '取消勾选 new.txt');
  ok(await ev(`(${top}).querySelector('.ck-summary').textContent.includes('已选 1 / 3') && (${top}).querySelector('.ck-summary').textContent.includes('将改写 1 个文件，删除 0 个文件')`), '确认页摘要随勾选更新');
  ok(await ev(`(() => { const b = (${top}).querySelector('input[data-repo-box="${api}"]'); return b.indeterminate && !b.checked; })()`), '仓库复选框在部分勾选时显示半选');
  await click(`${fileBox('a.txt')}.closest('.ck-file').querySelector('.ck-file-name')`, '打开 a.txt 的差异');
  await until(`(${top}).querySelector('.ck-diff pre')`, '单文件差异展开');
  ok(await ev(`(() => { const t = (${top}).querySelector('.ck-diff pre').textContent; return t.includes('-api-one') && t.includes('+api-two'); })()`), '差异显示检查点版本到当前文件的改动（不需要 VS Code）');
  await shot('confirm-select-diff', 1280);
  await shot('confirm-select-diff', 900);
  await click(topButton('恢复'), '恢复选中的文件');
  await until(`[...document.querySelectorAll('#overlays .dialog')].some((d) => d.textContent.includes('恢复完成'))`, '恢复结果', 20000);
  ok(fs.readFileSync(path.join(api, 'a.txt'), 'utf8') === 'api-one\n', '选中的文件内容恢复');
  ok(fs.readFileSync(path.join(web, 'w.txt'), 'utf8') === 'web-two\n', '未勾选的仓库不受影响');
  ok(fs.readFileSync(path.join(api, 'new.txt'), 'utf8') === 'brand new\n', '未勾选的新文件没有被删除');
  await shot('result', 1280);

  // the pre-restore checkpoint is named after its target, not its raw id
  const list = await req('GET', `/api/checkpoints?ws=${wsA.id}`);
  const pre = list.find((cp) => cp.trigger === 'restore' && cp.restoreOf === cp1.id);
  ok(!!pre, '恢复前检查点已记录（可撤销恢复）');
  ok(list[0].id === pre.id, '恢复前检查点排在最前');
  ok(!pre.note, '恢复前检查点的备注不再写原始 ID');

  // 撤销这次恢复: the pre-restore checkpoint, narrowed to what was changed
  await click(topButton('撤销这次恢复'), '撤销这次恢复');
  await until(`(${top})?.querySelector('.ck-repo') && (${top}).querySelector('.dialog h2, header h2')?.textContent === '确认恢复'`, '撤销的确认页', 20000);
  ok(await ev(`(${top}).querySelectorAll('.ck-file input[data-path]').length === 1 && (${top}).querySelector('.ck-file[data-rel="a.txt"]')`), '撤销只涉及这次改动的文件');
  await click(topButton('恢复'), '确认撤销');
  await until(`[...document.querySelectorAll('#overlays .dialog')].some((d) => d.textContent.includes('恢复完成'))`, '撤销结果', 20000);
  ok(fs.readFileSync(path.join(api, 'a.txt'), 'utf8') === 'api-two\n' && fs.readFileSync(path.join(api, 'new.txt'), 'utf8') === 'brand new\n', '撤销把文件改回恢复前');
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
  await until(`!document.querySelector('#overlays .dialog')`, '撤销结果关闭');

  // rows: delta against the previous checkpoint, the pre-restore label
  await req('POST', `/api/checkpoints?ws=${wsA.id}`, { note: '改了三处' });
  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelector('.ck-row .ck-undoes')`, '列表显示恢复前检查点');
  const rowsText = await ev(`[...document.querySelectorAll('.ck-row')].map((r) => r.textContent).join(' | ')`);
  ok(rowsText.includes(`恢复「${await ev(`import('/js/checkpoints-model.js').then((m) => m.timeText(${JSON.stringify(cp1.created)}))`)}」之前`) && !rowsText.includes(cp1.id), '恢复前检查点显示「恢复「目标时间」之前」，不显示原始 ID');
  ok(await ev(`document.querySelector('.ck-row .ck-delta')?.textContent.startsWith('相对上一个检查点')`), '每行显示相对上一个检查点 +a ~m -d');
  await shot('list-rows', 1280);
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  // ---- C-01/C-03: an Agent in this workspace commits and stages ----
  const agent3 = await req('POST', '/api/agents', { ws: wsA.id, cwd: api, profile: 'FakeClaude', context: 'root:' + api, cols: 100, rows: 24 });
  const run3 = agent3.agent.run;
  const stateIn = async (wsId, run) => (await req('GET', `/api/agents?ws=${wsId}`)).find((a) => a.run === run)?.state;
  const waitIn = async (wsId, run, want, timeout = 20000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) { if (await stateIn(wsId, run) === want) return true; await sleep(100); }
    return false;
  };
  await waitIn(wsA.id, run3, 'done');
  await req('POST', `/api/terminals/${agent3.id}/input`, { data: 'go\r' });
  ok(await waitIn(wsA.id, run3, 'working'), '本工作区的 Agent 进入 working');
  write(path.join(api, 'sub/b.txt'), 'agent-commit\n');
  git(api, ['commit', '-qm', 'agent commit', '--', 'sub/b.txt']);
  write(path.join(api, 'a.txt'), 'agent-staged\n');
  git(api, ['add', 'a.txt']);
  const agentHead = sha(api, 'HEAD');
  // The single-file result dialog is still open: close every dialog so the
  // waits below can only match this restore's dialogs.
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
  await until(`!document.querySelector('#overlays .dialog')`, '旧弹窗关闭');
  await until(`__loom.app.agentsByWs.get(${JSON.stringify(wsA.id)})?.some((a) => a.run === ${JSON.stringify(run3)} && a.terminal)`, '页面知道本工作区的 Agent');
  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelector('.ck-row[data-checkpoint="${cp1.id}"]')`, '检查点列表');
  await click(`[...document.querySelector('.ck-row[data-checkpoint="${cp1.id}"]')?.querySelectorAll('button') || []].find((b) => b.textContent.includes('恢复'))`, '恢复');
  await until(`${top}?.querySelector('.ck-drift') && ${top}?.querySelector('li[data-self]')`, '确认页显示本工作区 Agent 与漂移警告', 20000);
  const confirmText = await ev(`(${top}).textContent`);
  ok(confirmText.includes('本工作区有 Agent 正在工作'), '确认页警告本工作区正在工作的 Agent');
  ok(confirmText.includes('前进了 1 个提交') && confirmText.includes('恢复不撤销这些提交'), '确认页写明 HEAD 前进且恢复不撤销提交');
  ok(confirmText.includes('下一次提交会带上这些改动'), '确认页警告下一次提交会带上暂存改动');
  ok(!confirmText.includes('index、HEAD 和分支不变'), '旧的「index、HEAD 和分支不变」说法已移除');
  ok(await ev(`(${top}).querySelector('input[data-reset-index]')?.checked === false`), '「同时重置暂存区」默认不勾选');
  await shot('confirm-drift', 1280);
  await shot('confirm-drift', 900);
  // C-2: the user stages one more file after the dialog listed the index.
  git(api, ['add', 'new.txt']);
  await ev(`(() => { const c = (${top}).querySelector('input[data-reset-index]'); c.click(); })()`);
  await click(topButton('恢复'), '恢复并重置暂存区');
  await until(`document.querySelector('.toast')?.textContent.includes('暂存区在确认后有变化')`, '暂存区变化时停下并提示', 20000);
  await until(`(${top})?.querySelector('.ck-drift')?.textContent.includes('暂存区有 2 个文件') && (${top}).querySelector('input[data-reset-index]')?.checked`, '重新打开的确认页列出新的暂存清单并保留勾选', 20000);
  ok(git(api, ['show', ':a.txt']).stdout === 'agent-staged\n' && fs.existsSync(path.join(api, 'new.txt')), '暂存区在确认后变化时不改任何文件');
  // BG157-01: the Agent creates a file while this (whole-checkpoint)
  // confirmation is open; the restore must not delete what nobody confirmed.
  write(path.join(api, 'late[1].txt'), 'written while the dialog was open\n');
  await click(topButton('恢复'), '重新确认后恢复');
  await until(`(${top})?.textContent.includes('恢复完成') && (${top}).textContent.includes('重置 3 个暂存项')`, '恢复结果（含重置的暂存项）', 20000);
  ok(fs.readFileSync(path.join(api, 'late[1].txt'), 'utf8') === 'written while the dialog was open\n', '确认框打开期间新建的文件没有被删除');
  ok(await ev(`(${top}).querySelector('[data-unconfirmed="1"]')?.textContent.includes('未处理：确认后新出现的文件') && !!(${top}).querySelector('[data-unconfirmed-rel="late[1].txt"]')`), '结果页列出「未处理：确认后新出现的文件」');
  await shot('result-unconfirmed', 1280);
  ok(sha(api, 'HEAD') === agentHead && git(api, ['rev-parse', '--abbrev-ref', 'HEAD']).stdout.trim() === 'main', '重置暂存区不移动 HEAD、不切换分支');
  const stagedNow = [git(api, ['show', ':a.txt']).stdout, git(api, ['show', ':sub/b.txt']).stdout];
  ok(stagedNow[0] === 'api-one\n' && stagedNow[1] === 'api-bee\n', `暂存区回到检查点时的内容（${JSON.stringify(stagedNow)}）`);
  ok(fs.readFileSync(path.join(api, 'a.txt'), 'utf8') === 'api-one\n', '工作树回到检查点');
  ok(git(api, ['ls-files', '--', 'new.txt']).stdout === '' && !fs.existsSync(path.join(api, 'new.txt')), '重新确认的暂存项也被重置（new.txt 移出暂存区并删除）');
  await until(`(${top})?.querySelector('button[data-tell="${run3}"]')`, '结果页提供「告诉 Agent」');
  await shot('result-tell', 1280);
  await click(`(${top}).querySelector('button[data-tell="${run3}"]')`, '告诉 Agent');
  let queued = [];
  for (const t0 = Date.now(); Date.now() - t0 < 10000 && !queued.length; await sleep(100)) queued = (await req('GET', `/api/agents/${run3}/queue`)).items || [];
  const told = queued[0]?.text || '';
  ok(told.includes(path.join(fs.realpathSync(api), 'a.txt')) && told.includes('请重新读取') && told.includes('暂存区已重置'), '「告诉 Agent」把改写、删除和重置的文件清单交给投递队列');
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  // ---- C-04: usage and cleanup ----
  // Two more manual checkpoints, so keep 1 has something to delete.
  for (const note of ['旧一', '旧二']) {
    write(path.join(web, 'w.txt'), `web-${note}\n`);
    await req('POST', `/api/checkpoints?ws=${wsA.id}`, { note });
  }
  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelector('.ck-usage')?.textContent.includes('约占用')`, '列表显示总占用');
  ok(await ev(`document.querySelector('.ck-usage').textContent.includes('git log --all')`), '列表说明引用对 git log --all / push --mirror 可见');
  ok(!(await ev(`document.querySelector('.ck-usage').textContent.includes('null')`)), '占用行没有多余的 null');
  await shot('list-usage', 1280);
  // C-09: pin the oldest row; it survives the cleanup below
  // A repaint keeps the usage line (and its 清理 button) until the new
  // figures arrive: hold the next usage reply back and look in between.
  await ev(`(() => { window.__usageFetch = window.fetch; window.fetch = async (u, o) => { if (String(u).includes('/api/checkpoints/usage')) await new Promise((r) => setTimeout(r, 1500)); return window.__usageFetch(u, o); }; return true; })()`);
  await click(`document.querySelector('.ck-row[data-checkpoint="${cp1.id}"] button[data-pin="0"]')`, '固定 cp1');
  await until(`document.querySelector('.ck-row[data-checkpoint="${cp1.id}"][data-pinned="1"] .ck-pinned')`, '行显示「已固定」');
  ok(await ev(`document.querySelector('.ck-usage').textContent.includes('约占用') && [...document.querySelectorAll('.ck-usage button')].some((b) => b.textContent.includes('清理旧检查点'))`), '列表重绘时占用行和「清理旧检查点」不闪成「正在统计」');
  await ev(`window.fetch = window.__usageFetch`);
  await click(`[...document.querySelectorAll('.ck-usage button')].find((b) => b.textContent.includes('清理旧检查点'))`, '清理旧检查点');
  await until(`${top}?.querySelector('input')`, '清理输入框');
  await ev(`(() => { const i = (${top}).querySelector('input'); i.value = '1'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(topButton('确定'), '确定清理');
  await until(`(${top})?.querySelector('.ck-prune')`, '清理确认框');
  const pruneText = await ev(`(${top}).textContent`);
  ok(/将删除 \d+ 个检查点/.test(pruneText) && pruneText.includes('约可释放') && /\d+ 个「恢复前」检查点不会删除/.test(pruneText) && pruneText.includes('1 个固定的检查点不会删除'), '清理确认框写明删除个数、释放空间并保留恢复前和固定的检查点');
  await shot('prune-confirm', 1280);
  const restoreBefore = (await req('GET', `/api/checkpoints?ws=${wsA.id}`)).filter((c) => c.trigger === 'restore').map((c) => c.id).sort();
  await click(`[...(${top}).querySelectorAll('button')].find((b) => b.textContent.trim().startsWith('删除 ') && b.textContent.trim().endsWith(' 个'))`, '确认删除');
  await until(`!document.querySelector('.ck-prune') && document.querySelector('.ck-row')`, '清理完成');
  let kept = await req('GET', `/api/checkpoints?ws=${wsA.id}`);
  ok(JSON.stringify(kept.filter((c) => c.trigger === 'restore').map((c) => c.id).sort()) === JSON.stringify(restoreBefore), '清理不删「恢复前」检查点');
  ok(kept.filter((c) => c.trigger === 'manual' && !c.pinned).length <= 1 && kept.filter((c) => c.trigger === 'auto' && !c.pinned).length <= 1, '每类只保留最近 1 个（固定的不算）');
  // keep 0 asks a second time; cancelling there deletes nothing.
  await click(`[...document.querySelectorAll('.ck-usage button')].find((b) => b.textContent.includes('清理旧检查点'))`, '清理旧检查点');
  await until(`${top}?.querySelector('input')`, '清理输入框');
  await ev(`(() => { const i = (${top}).querySelector('input'); i.value = '0'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(topButton('确定'), '确定清理');
  await until(`(${top})?.querySelector('.ck-prune')`, '清理确认框');
  await click(`[...(${top}).querySelectorAll('button')].find((b) => b.textContent.trim().startsWith('删除 ') && b.textContent.trim().endsWith(' 个'))`, '确认删除');
  await until(`(${top})?.textContent.includes('保留数为 0')`, 'keep 0 的二次确认');
  await shot('prune-all-confirm', 1280);
  await click(topButton('取消'), '取消全部删除');
  ok((await req('GET', `/api/checkpoints?ws=${wsA.id}`)).length === kept.length, '二次确认取消时什么都不删');
  kept = await req('GET', `/api/checkpoints?ws=${wsA.id}`);
  const apiRefs = git(api, ['for-each-ref', '--format=%(refname)', `refs/argo/checkpoints/${wsA.id}/`]).stdout.trim().split('\n').filter(Boolean);
  ok(apiRefs.length === kept.filter((c) => c.repos.some((r) => r.name === 'api')).length, '清理删掉旧检查点的引用（含对比引用）');
  ok(kept.some((c) => c.id === cp1.id && c.pinned) && apiRefs.includes(`refs/argo/checkpoints/${wsA.id}/${cp1.id}`), '固定的检查点和它的引用在清理后保留');
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  // ---- automatic trigger through the real Agent state event stream ----
  await req('PUT', '/api/checkpoints/settings', { auto: true });
  const agent2 = await req('POST', '/api/agents', { ws: wsB.id, cwd: api, profile: 'FakeClaude', context: 'root:' + api, cols: 100, rows: 24 });
  const run2 = agent2.agent.run;
  const waitRun = async (run, want, timeout = 20000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) {
      const st = (await req('GET', `/api/agents?ws=${wsB.id}`)).find((a) => a.run === run)?.state;
      if (st === want) return true;
      await sleep(100);
    }
    return false;
  };
  await waitRun(run2, 'done');
  await req('POST', `/api/terminals/${agent2.id}/input`, { data: 'go\r' });
  const tAuto = Date.now();
  let autoCp = null;
  while (Date.now() - tAuto < 20000 && !autoCp) {
    autoCp = (await req('GET', `/api/checkpoints?ws=${wsB.id}`)).find((cp) => cp.trigger === 'auto');
    if (!autoCp) await sleep(150);
  }
  ok(!!autoCp && autoCp.repos.length === 1 && autoCp.repos[0].name === 'api', 'Agent 从空闲变为工作时自动创建检查点（后台，不阻塞）');
  ok(autoCp.run === run2, `自动检查点记录触发它的 Agent run（cli=${autoCp.cli || ''}，turn=${autoCp.turn || 0}）`);
  await req('PUT', '/api/checkpoints/settings', { auto: false });

  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
  await ev(`(() => { window.__checkpointFetch = window.fetch; window.__createdRequests = 0; window.fetch = (u, o) => { if (String(u).includes('/api/checkpoints?') && o?.method === 'POST') window.__createdRequests++; return window.__checkpointFetch(u, o); }; })()`);
  await ev(`import('/js/palette.js').then(m => m.openPalette('commands', '创建检查点'))`);
  await until(`document.querySelector('.palette [role=option][aria-label="创建检查点"]')`, '命令面板创建入口');
  await click(`document.querySelector('.palette [role=option][aria-label="创建检查点"]')`, '命令面板创建');
  ok(await ev(`!document.querySelector('#overlays .dialog')`), '命令面板创建不弹框');
  await until(`window.__createdRequests === 1`, '命令面板发送创建请求');
  await click(`document.querySelector('.ws-row[data-ws="${wsA.id}"] .row-more') || document.querySelector('.ws-row .row-more')`, '工作区菜单');
  await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find(b => b.textContent.trim() === '创建检查点')`, '侧栏创建检查点');
  ok(await ev(`!document.querySelector('#overlays .dialog')`), '侧栏创建不弹框');
  await until(`window.__createdRequests === 2`, '侧栏发送创建请求');
  await ev(`window.fetch = window.__checkpointFetch`);

  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelector('.ck-row')`, '检查点列表');
  await click(topButton('创建检查点'), '列表创建检查点');
  ok(await ev(`document.querySelectorAll('#overlays .dialog').length === 1 && !document.querySelector('input[aria-label="备注（可不填）"]')`), '列表创建不弹出备注框');
  await click(`[...document.querySelector('.ck-row').querySelectorAll('button')].find(b => b.textContent.trim() === '备注')`, '备注入口');
  await until(`${top}?.querySelector('input[aria-label="备注（可不填）"]')`, '编辑备注');
  ok(await ev(`(${top}).querySelector('input').maxLength === 200`), '备注输入限制 200 字符');
  await ev(`(() => { const i = (${top}).querySelector('input'); i.value = '改造前'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(topButton('确定'), '保存备注');
  await until(`document.querySelector('.ck-row .ck-user-note')?.textContent === '改造前'`, '列表显示备注');
  const noted = await req('GET', `/api/checkpoints?ws=${wsA.id}`);
  ok(noted.some((cp) => cp.note === '改造前'), '列表备注持久保存');
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  // FT14-03: an untracked secret-like file is not recorded and the row says
  // so; a recorded untracked file can be removed from every checkpoint.
  write(path.join(api, '.env'), 'TOKEN=e2e-secret\n');
  write(path.join(api, 'leak.txt'), 'pasted by mistake\n');
  const leaky = (await req('POST', `/api/checkpoints?ws=${wsA.id}`, { note: '有未跟踪文件' })).checkpoint;
  const leakyApi = leaky.repos.find((r) => r.name === 'api');
  ok(leakyApi.skippedSecrets?.includes('.env') && leakyApi.untracked?.includes('leak.txt'), '检查点不收疑似密钥文件，记录收录的未跟踪文件');
  await until(`!document.querySelector('#overlays .dialog')`, '弹窗关闭');
  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelector('.ck-row[data-checkpoint="${leaky.id}"] .ck-secrets')`, '行内说明未收录的密钥文件');
  await click(`document.querySelector('.ck-row[data-checkpoint="${leaky.id}"] .ck-untracked-toggle')`, '展开收录的未跟踪文件');
  await click(`[...document.querySelector('.ck-row[data-checkpoint="${leaky.id}"] .ck-file[data-untracked="leak.txt"]').querySelectorAll('button')].find((b) => b.textContent.startsWith('移除'))`, '移除 leak.txt');
  await until(`(${top})?.textContent.includes('将改写') && (${top}).textContent.includes('leak.txt')`, '移除前的确认');
  await shot('remove-confirm', 1280);
  await click(topButton('移除'), '确认移除');
  await until(`(${top})?.textContent.includes('已从')`, '移除结果', 20000);
  const rewritten = (await req('GET', `/api/checkpoints/${leaky.id}?ws=${wsA.id}`)).repos.find((r) => r.name === 'api');
  ok(rewritten.tree !== leakyApi.tree && !git(api, ['ls-tree', '-r', '--name-only', rewritten.tree]).stdout.includes('leak.txt') && git(api, ['cat-file', '-e', `${leakyApi.tree}:leak.txt`]).status !== 0, '检查点里不再有 leak.txt，内容也从对象库删除');
  ok(fs.readFileSync(path.join(api, 'leak.txt'), 'utf8') === 'pasted by mistake\n', '工作树里的文件不受影响');
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  // C-05: a directory with several files has its own box
  const aBefore = fs.readFileSync(path.join(api, 'a.txt'), 'utf8');
  write(path.join(api, 'sub/x1.txt'), 'x1\n');
  write(path.join(api, 'sub/x2.txt'), 'x2\n');
  write(path.join(api, 'a.txt'), 'later\n');
  await until(`!document.querySelector('#overlays .dialog')`, '弹窗关闭');
  await ev(`window.loom.command('checkpointList')`);
  await until(`document.querySelector('.ck-row')`, '检查点列表');
  await click(`[...document.querySelector('.ck-row').querySelectorAll('button')].find((b) => b.textContent.includes('恢复'))`, '恢复最新检查点');
  await until(`(${top})?.querySelector('.ck-dir[data-dir="sub"] input')`, '目录复选框', 20000);
  await click(`(${top}).querySelector('.ck-dir[data-dir="sub"] input')`, '取消勾选目录 sub');
  ok(await ev(`[...(${top}).querySelectorAll('.ck-dir-files input[data-path]')].every((b) => !b.checked) && (${top}).querySelector('.ck-file[data-rel="a.txt"] input').checked`), '目录复选框一次取消其下全部文件');
  await shot('confirm-dir', 900);
  await click(topButton('恢复'), '恢复（不含目录 sub）');
  await until(`[...document.querySelectorAll('#overlays .dialog')].some((d) => d.textContent.includes('恢复完成'))`, '恢复结果', 20000);
  ok(fs.readFileSync(path.join(api, 'a.txt'), 'utf8') === aBefore && fs.existsSync(path.join(api, 'sub/x1.txt')) && fs.existsSync(path.join(api, 'sub/x2.txt')), '未勾选的目录保持原样，其余已恢复');

  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  await ev(`(() => { document.querySelectorAll('.toast').forEach(t => t.remove()); window.__checkpointFetch = window.fetch; window.fetch = (u, o) => String(u).includes('/api/checkpoints?') && o?.method === 'POST' ? Promise.resolve(new Response(JSON.stringify({error:'模拟创建失败'}), {status:500, headers:{'Content-Type':'application/json'}})) : window.__checkpointFetch(u, o); })()`);
  await click(`document.querySelector('.ws-row[data-ws="${wsA.id}"] .row-more') || document.querySelector('.ws-row .row-more')`, '工作区菜单');
  await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find(b => b.textContent.trim() === '创建检查点')`, '侧栏创建检查点');
  await until(`document.querySelector('.toast.err')?.textContent.includes('模拟创建失败')`, '失败提示');
  await sleep(300);
  ok(await ev(`[...document.querySelectorAll('.toast.err')].filter(t => t.textContent.includes('创建检查点失败')).length === 1`), '侧栏创建失败只提示一次');
  await ev(`window.fetch = window.__checkpointFetch`);

  // ---- 「打断」 (FT13-01): overview card → pane head undo → batch picker ----
  await req('PUT', '/api/checkpoints/settings', { auto: true });
  write(path.join(api, 'a.txt'), 'before-turn\n');
  const stopT = await ev(`(async () => { const t = await __loom.term.newAgent('FakeStop', ${JSON.stringify(api)}); return t && t.id; })()`);
  ok(!!stopT, '页面新建会响应 Esc 的 Agent');
  const run4 = (await req('GET', `/api/agents?ws=${wsA.id}`)).find((a) => a.terminal === stopT)?.run;
  ok(!!run4 && await waitIn(wsA.id, run4, 'done'), 'Agent 启动');
  const stops = async (want) => {
    let n = 0;
    for (const t0 = Date.now(); Date.now() - t0 < 5000; await sleep(50)) {
      try { n = fs.readFileSync(path.join(base, 'esc.log'), 'utf8').split('\n').filter(Boolean).length; } catch { n = 0; }
      if (n >= want) break;
    }
    return n;
  };
  const turn = async () => {
    await req('POST', `/api/terminals/${stopT}/input`, { data: 'go\r' });
    ok(await waitIn(wsA.id, run4, 'working'), 'Agent 开始一轮');
  };
  await turn();
  let turnCp = null;
  for (const t0 = Date.now(); Date.now() - t0 < 20000 && !turnCp; await sleep(150)) turnCp = (await req('GET', `/api/checkpoints?ws=${wsA.id}`)).find((cp) => cp.trigger === 'auto' && cp.run === run4);
  ok(!!turnCp, '这一轮开始时有自动检查点');
  write(path.join(api, 'a.txt'), 'agent-turn\n'); // what the Agent changed in this turn
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
  await ev(`window.loom.command('overview')`);
  const cell = `document.querySelector('.ov-card[data-run="${run4}"]')?.closest('.ov-cell')`;
  await until(`${cell}?.querySelector('.ov-stop') && !document.querySelector('.ov-head button.btn.sm').hidden`, '总览卡片有「打断」，顶栏有「打断…」');
  await shot('overview-stop', 1280);
  await click(`${cell}.querySelector('.ov-stop')`, '总览卡片「打断」');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已打断'))`, '打断提示');
  ok(await waitIn(wsA.id, run4, 'done'), '真实 Argo 写入 Esc 后这一轮结束');
  ok(await stops(1) === 1, 'CLI 读到一次 Esc 且没有退出');
  await ev(`window.loom.command('overview')`);
  await until(`document.querySelector('#overview').hidden`, '总览关闭');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(stopT)})`);
  const chip = `__loom.term.paneOf(${JSON.stringify(stopT)})?.stopChip`;
  await until(`${chip}?.checkVisibility() && ${chip}.textContent.includes('撤回这一轮的改动')`, '窗格头显示「已打断 · 撤回这一轮的改动…」');
  await shot('pane-interrupted', 1280);
  await click(`${chip}.querySelector('.pane-link')`, '撤回这一轮的改动');
  await until(`${top}?.querySelector('.ck-plan-note')`, '恢复计划');
  const planText = await ev(`(${top}).textContent`);
  ok(planText.includes('这一轮开始时') && !(await ev(`(${top}).querySelector('.ck-plan-note.warn')`)), '恢复计划用的是这一轮开始时的检查点');
  ok(planText.includes('a.txt'), '恢复计划列出这一轮改动的文件');
  await click(topButton('恢复'), '确认撤回');
  await until(`(${top})?.textContent.includes('恢复完成')`, '撤回完成', 20000);
  ok(fs.readFileSync(path.join(api, 'a.txt'), 'utf8') === 'before-turn\n', '工作树回到这一轮开始前');
  await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);

  // Menus offer it only while a turn runs; the palette picker stops several.
  await until(`__loom.app.agents.get(${JSON.stringify(run4)})?.state === 'done'`, '页面看到这一轮已停下');
  await click(`__loom.term.paneOf(${JSON.stringify(stopT)}).moreBtn`, '窗格「会话操作」');
  const stopItem = `[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.trim() === '打断')`;
  await until(stopItem, '窗格菜单有「打断」');
  ok(await ev(`${stopItem}.getAttribute('aria-disabled') === 'true' && ${stopItem}.title === '它没有在运行'`), '停下后窗格菜单的「打断」不可用并写明原因');
  await ev(`document.querySelector('.menu').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.menu')`, '菜单关闭');
  await turn();
  await until(`!${chip}?.checkVisibility()`, '新的一轮开始后「已打断」消失');
  // ST-03 sidebar Agent row menu.
  await until(`__loom.app.agents.get(${JSON.stringify(run4)})?.state === 'working'`, '页面看到这一轮');
  await ev(`document.querySelector('#sidebar .agent-row[data-id="agent:${stopT}"]').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 120, clientY: 160 }))`);
  await until(`${stopItem}?.getAttribute('aria-disabled') === null`, '侧栏 Agent 行菜单有可用的「打断」');
  await click(stopItem, '侧栏「打断」');
  ok(await waitIn(wsA.id, run4, 'done') && await stops(2) === 2, '侧栏菜单打断这一轮');
  await turn();
  await ev(`window.loom.command('interruptAgents')`);
  await until(`${top}?.querySelector('input[data-run="${run4}"]')?.checked`, '「打断多个 Agent」列出运行中的 Agent 并默认勾选');
  await shot('interrupt-picker', 1280);
  // Only this one: the other fake Agents here do not stop on Esc.
  await ev(`(${top}).querySelectorAll('input[type=checkbox]:checked:not([data-run="${run4}"])').forEach((b) => b.click())`);
  await click(`[...(${top}).querySelectorAll('footer button')].find((b) => b.textContent === '打断所选（1）')`, '打断所选（1）');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent === '已打断 1 个 Agent')`, '批量打断的汇总提示');
  ok(await waitIn(wsA.id, run4, 'done'), '批量打断后这一轮结束');
  ok(await stops(3) === 3, 'CLI 读到第三次 Esc');
  // 「打断当前 Agent」 (⌃⌘.) on the focused pane; a failed request says so and marks nothing.
  await turn();
  await until(`__loom.app.agents.get(${JSON.stringify(run4)})?.state === 'working'`, '页面看到新的一轮');
  await until(`!${chip}?.checkVisibility()`, '上一次的「已打断」随新一轮消失');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(stopT)})`);
  await ev(`(() => { document.querySelectorAll('.toast').forEach((t) => t.remove()); window.__interruptFetch = window.fetch; window.fetch = (u, o) => String(u).endsWith('/interrupt') ? Promise.resolve(new Response(JSON.stringify({ error: '模拟写入失败' }), { status: 500, headers: { 'Content-Type': 'application/json' } })) : window.__interruptFetch(u, o); })()`);
  ok(await ev(`window.loom.command('interruptAgent')`), '命令面板「打断当前 Agent」可用');
  await until(`document.querySelector('.toast.err')?.textContent.includes('模拟写入失败')`, '打断失败的提示');
  ok(!(await ev(`${chip}.checkVisibility()`)), '失败时不显示「已打断」');
  const st4 = await stateIn(wsA.id, run4);
  ok(st4 === 'working', `打断失败后 Agent 照常工作（${st4}）`);
  await ev(`window.fetch = window.__interruptFetch`);
  await ev(`window.loom.command('interruptAgent')`);
  ok(await waitIn(wsA.id, run4, 'done') && await stops(4) === 4, '重试后打断成功');

  // ---- 「重启」 (FT13-02): mid-turn asks first, then the same run resumes in the same tab ----
  const launches = () => fs.readFileSync(path.join(base, 'args.log'), 'utf8').trim().split('\n');
  const tabOfTerm = (id) => `Object.values(__loom.app.ui.contexts).flatMap((c) => c.tabs).find((t) => JSON.stringify(t.tree).includes(${JSON.stringify(id)}))?.id || ''`;
  const sid4 = (/--session-id (\S+)/.exec(launches()[0]) || [])[1];
  const tab4 = await ev(tabOfTerm(stopT));
  ok(!!sid4 && !!tab4, 'Agent 有原生会话 id，所在标签已知');
  await turn();
  await until(`__loom.app.agents.get(${JSON.stringify(run4)})?.state === 'working'`, '页面看到这一轮');
  await click(`__loom.term.paneOf(${JSON.stringify(stopT)}).moreBtn`, '窗格「会话操作」');
  await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.trim() === '重启（接着当前会话）')`, '重启');
  await until(`${top}?.textContent.includes('还在运行这一轮')`, '运行中先问打断还是强制');
  await shot('restart-busy', 1280);
  await click(topButton('先打断再重启'), '先打断再重启');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.startsWith('已重启'))`, '重启完成', 20000);
  const newT = await until(`(() => { const t = __loom.app.agents.get(${JSON.stringify(run4)})?.terminal; return t && t !== ${JSON.stringify(stopT)} ? t : ''; })()`, '页面的 Agent 卡片换成新终端');
  ok(await stops(5) === 5 && launches().length === 2 && launches()[1].includes('--resume ' + sid4), '先打断，再用同一个会话 --resume 启动');
  ok(newT && newT !== stopT && await ev(tabOfTerm(newT)) === tab4 && !(await ev(tabOfTerm(stopT))), '同一个 run 的新终端放回原标签，旧终端不在了');
  await until(`__loom.term.paneOf(${JSON.stringify(newT)})?.el.isConnected`, '新窗格在原位置显示');
  await shot('restarted', 1280);
  await ev(`window.loom.command('restartAgents')`);
  await until(`${top}?.querySelector('input[data-run="${run4}"]')?.checked`, '「重启多个 Agent」默认勾选空闲的 Agent');
  await ev(`(${top}).querySelectorAll('input[type=checkbox]:checked:not([data-run="${run4}"])').forEach((b) => b.click())`);
  await click(`[...(${top}).querySelectorAll('footer button')].find((b) => b.textContent === '重启所选（1）')`, '重启所选（1）');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent === '已重启 1 个 Agent，接着原会话')`, '批量重启的汇总提示', 20000);
  // The toast comes when loomd has started the terminal; the CLI logs its
  // arguments a moment later.
  for (let i = 0; i < 100 && launches().length < 3; i++) await new Promise((r) => setTimeout(r, 100));
  ok(launches().length === 3 && launches()[2].includes('--resume ' + sid4), `批量重启也接着同一个会话（第 ${launches().length} 次启动）`);
  await req('PUT', '/api/checkpoints/settings', { auto: false });

  // The settings page states the per-kind retention with the server's keep.
  await req('PUT', '/api/checkpoints/settings', { keep: 12 });
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!document.querySelector('#settings').hidden`, '设置打开');
  await ev(`document.querySelector('#settings .settings-tab[data-cat="automation"]').click()`);
  await until(`document.querySelector('#settings input[data-checkpoint-keep]')?.closest('.set-row')?.textContent.includes('各保留最近 12 个')`, '设置页写明手动、自动各保留 keep 个');
  ok(await ev(`document.querySelector('#settings input[data-checkpoint-keep]').value === '12'`), '保留数量输入框显示服务端的 keep');
  await ev(`(() => { const i = document.querySelector('#settings input[data-checkpoint-keep]'); i.value = '15'; i.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  for (const t0 = Date.now(); Date.now() - t0 < 5000 && (await req('GET', '/api/checkpoints/settings')).keep !== 15; await sleep(100));
  ok((await req('GET', '/api/checkpoints/settings')).keep === 15, '设置页修改保留数量写入 Argo');
  await until(`document.querySelector('#settings input[data-checkpoint-keep]')?.closest('.set-row')?.textContent.includes('各保留最近 15 个')`, '说明随保存后的 keep 更新');
  await shot('settings-keep', 1280);
  await req('PUT', '/api/checkpoints/settings', { keep: 30 });

  // UK-CK: the page caches 15, loomd now says 30. Right after a reload the
  // settings page must not show the cached number; once the post-boot read
  // is in, its first frame already shows loomd's.
  const firstFrame = `(() => { window.loom.command('settingsPanel'); document.querySelector('#settings .settings-tab[data-cat="automation"]').click(); const r = document.querySelector('#settings [data-checkpoint-keep-row]'); return r ? { hidden: getComputedStyle(r).visibility === 'hidden', text: r.textContent } : null; })()`;
  const reload = async (cond, msg) => {
    await ev('window.__oldDocument = true');
    await page.send('Page.reload');
    await until(`!window.__oldDocument && document.documentElement.dataset.ready === '1' && !!window.loom${cond}`, msg, 30000);
  };
  await reload('', '重新加载');
  const early = await ev(firstFrame);
  ok(!!early && (early.hidden || early.text.includes('最近 30 个')) && !(!early.hidden && early.text.includes('最近 15 个')), `刚加载完打开设置不显示缓存的保留数（${JSON.stringify(early)}）`);
  await until(`document.querySelector('#settings [data-checkpoint-keep-row]')?.textContent.includes('最近 30 个') && getComputedStyle(document.querySelector('#settings [data-checkpoint-keep-row]')).visibility !== 'hidden'`, '读到服务端值后显示');
  await ev(`window.loom.command('settingsPanel')`);
  await reload(' && __loom.app.checkpointSynced === true', '重新加载并在启动后读到检查点设置');
  const later = await ev(firstFrame);
  ok(!!later && !later.hidden && later.text.includes('最近 30 个'), `启动后读过设置，第一帧就是服务端的值（${JSON.stringify(later)}）`);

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
