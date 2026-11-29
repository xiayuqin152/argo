#!/usr/bin/env node
// F3: the git status cache must never answer with something the uncached read
// would not. Against a real loomd + ptyd:
//   - `git commit --allow-empty` moves only the branch ref: ahead becomes 1;
//   - `git push` moves only the remote-tracking ref: ahead returns to 0 through
//     the cached endpoint without waiting for a watch event;
//   - a file edited in a worktree that is focused but not the current context
//     (so the hub does not watch it) is dirty after a page reload;
//   - FT30-01: a rebase stopped on a conflict shows 「rebase 中 2/3 · 1 个冲突」
//     on the workspace row, the status bar and a shell's pane head without a
//     reload; 在终端里继续 types the command without running it; an abort
//     confirmed after the rebase ended elsewhere runs nothing; 中止 rebase
//     returns the branch and every badge goes away;
//   - BG35-01: a merge whose resolution was staged with `git add -A` together
//     with the user's readme.md edit: the confirm lists readme.md (asking
//     again when another file got staged under it), the abort backs it up,
//     and 恢复这些改动 brings it back unstaged.
//
//   node web/dev/e2e-git-cache.mjs [--loomd <path>] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { fakeCLI, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-git-cache-'));
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', GIT_CONFIG_NOSYSTEM: '1' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir);
  fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
}
env.PATH = safePath(path.join(base, 'bin'));
fs.mkdirSync(path.join(base, 'bin'));
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'));
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }] }), { mode: 0o600 });
const binary = loomdBinary(argv);
env.LOOM_CLI_PATH = path.join(base, 'bin');
// A Claude stand-in that reports working after its first line (e2e-checkpoints).
fs.writeFileSync(path.join(base, 'bin', 'fakeclaude'), fakeCLI(fs.realpathSync(binary), `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read l
hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"hi\\"}"
echo "FAKE-WORKING"; read l
`), { mode: 0o755 });
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-c', 'user.name=fixture', '-c', 'user.email=fixture@example.com', ...args], { cwd, env, stdio: 'pipe' });
  if (r.status !== 0) throw new Error(`git ${args.join(' ')}: ${r.stderr}`);
  return r.stdout.toString();
};

const main = path.join(env.HOME, 'repo-main');
const wt = path.join(env.HOME, 'repo-wt');
const remote = path.join(env.HOME, 'remote.git');
fs.mkdirSync(main, { recursive: true });
git(main, 'init', '-q', '-b', 'main');
fs.writeFileSync(path.join(main, 'readme.md'), '# fixture\n');
git(main, 'add', '.');
git(main, 'commit', '-qm', 'base');
spawnSync('git', ['init', '-q', '--bare', remote], { env });
git(main, 'remote', 'add', 'origin', remote);
git(main, 'push', '-q', '-u', 'origin', 'main');
git(main, 'worktree', 'add', '-q', '-b', 'feat', wt, 'main');

let daemon = null, chrome = null, failed = null, wsId = null;
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await page.evaluate(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}

let page;
try {
  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  let token = '';
  for (let i = 0; i < 300 && !token; i++) {
    try { token = fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8').trim(); } catch { await sleep(100); }
  }
  ok(!!token, 'Argo 写出 token');
  const api = async (p, body, method) => {
    const r = await fetch(url + p, { method: method || (body ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
    const text = await r.text();
    if (!r.ok) throw new Error(`${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  for (let i = 0; i < 100; i++) { try { await api('/api/health'); break; } catch { await sleep(100); } }

  const ws = await createProjectFixture(api, 'gitcache', [main, wt]);
  wsId = ws.id;
  await api(`/api/workspaces/${wsId}`, { focus: [main, wt] }, 'PUT');
  const status = (roots) => api(`/api/git/status?ws=${encodeURIComponent(wsId)}&roots=${encodeURIComponent(roots.join(','))}`);

  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsId))});` });
  await page.send('Page.navigate', { url: `${url}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)}`, '进入测试工作区');
  await page.evaluate(`__loom.switchContext(${JSON.stringify('root:' + main)})`);
  // The subscription pushes a git read per root; let the first one settle.
  await until(`(async () => (await (await fetch('/api/git/status?ws=${encodeURIComponent(wsId)}&roots=${encodeURIComponent(main)}')).json())[0]?.ahead === 0)()`, '初始 ahead 为 0');

  console.log('1. 只移动分支 ref 的提交（commit --allow-empty）');
  const before = (await status([main]))[0];
  ok(before.ahead === 0, '提交前 ahead 为 0');
  git(main, 'commit', '-q', '--allow-empty', '-m', 'empty');
  await until(`(async () => (await (await fetch('/api/git/status?ws=${encodeURIComponent(wsId)}&roots=${encodeURIComponent(main)}')).json())[0]?.ahead === 1)()`, 'ahead 变为 1', 10000);
  ok(true, '只更新分支 ref 后 ahead 为 1（缓存已失效）');
  // Let the hub's debounced git event for the commit arrive and settle before
  // warming the cache for the push-only case; otherwise that late event would
  // invalidate the cache during step 2 and hide a missing upstream stamp.
  await sleep(700);

  console.log('2. 只移动 remote ref 的 push');
  // Warm the cache at ahead=1, then push: only refs/remotes/origin/main changes.
  const warmed = (await status([main]))[0];
  ok(warmed.ahead === 1, 'push 前缓存中的 ahead 为 1');
  git(main, 'push', '-q', 'origin', 'main');
  await until(`(async () => (await (await fetch('/api/git/status?ws=${encodeURIComponent(wsId)}&roots=${encodeURIComponent(main)}')).json())[0]?.ahead === 0)()`, 'push 后 ahead 回到 0', 10000);
  ok(true, '只更新 remote ref 的 push 后 ahead 为 0（stamp 覆盖 upstream ref）');

  console.log('3. 非当前上下文 worktree 的改动在页面重载后可见');
  // The current context is main; wt is focused in the sidebar, so refreshGit()
  // queries it, but the hub does not watch it. Warm its status first, then edit
  // it without any new subscription: a cache for an unwatched root would keep
  // the pre-edit answer.
  const wtBefore = (await status([wt]))[0];
  ok((wtBefore.files || []).length === 0, '改动前 worktree 是干净的（缓存已预热）');
  fs.writeFileSync(path.join(wt, 'dirty.txt'), 'changed while unwatched\n');
  await until(`(async () => ((await (await fetch('/api/git/status?ws=${encodeURIComponent(wsId)}&roots=${encodeURIComponent(wt)}')).json())[0]?.files || []).length === 1)()`, '未被监听的 worktree 读取时不走旧缓存', 10000);
  ok(true, '未被监听的 worktree 不会返回缓存中的旧状态');
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready === '1'`, '重载后页面就绪', 30000);
  await until(`__loom.app.git.get(${JSON.stringify(wt)})?.dirty === true`, '侧栏读到 worktree 的未提交改动', 15000);
  ok(true, '非当前上下文的 worktree 改动在重载后显示为 dirty');

  console.log('4. rebase 停在冲突上（FT30-01）');
  const conflicted = 'c*[?].txt'; // glob characters in the conflict file name
  const stopRebase = () => {
    git(main, 'checkout', '-q', '-B', 'topic', 'main~0');
    for (const [i, f] of ['t1', conflicted, 't3'].entries()) { fs.writeFileSync(path.join(main, f), `topic ${i}\n`); git(main, 'add', '.'); git(main, 'commit', '-qm', `topic ${i + 1}`); }
    git(main, 'checkout', '-q', '-B', 'side', 'main');
    fs.writeFileSync(path.join(main, conflicted), 'side\n'); git(main, 'add', '.'); git(main, 'commit', '-qm', 'side');
    git(main, 'checkout', '-q', 'topic');
    const r = spawnSync('git', ['-c', 'user.name=f', '-c', 'user.email=f@example.com', 'rebase', 'side'], { cwd: main, env, stdio: 'pipe' });
    if (r.status === 0) throw new Error('rebase 没有停在冲突上');
    return git(main, 'rev-parse', 'topic').trim();
  };
  let topicHead = stopRebase();
  const label = 'rebase 中 2/3 · 1 个冲突';
  const badge = (scope) => `document.querySelector(${JSON.stringify(scope + ' .git-op-badge')})`;
  await until(`__loom.app.git.get(${JSON.stringify(main)})?.op?.kind === 'rebase'`, 'watch 事件带来 rebase 状态（不重载）', 10000);
  await until(`${badge('#statusbar')}?.textContent === ${JSON.stringify(label)}`, '状态栏徽标');
  await until(`${badge('#sidebar .ws-row')}?.textContent === 'rebase 2/3 · 1 冲突'`, '侧栏工作区行徽标（紧凑）');
  const shell = await page.evaluate(`__loom.term.newTerminal(${JSON.stringify(main)}).then((t) => t.id)`);
  await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(shell)}); return p && !p.el.classList.contains('headless') && p.gitOpEl.querySelector('.git-op-badge')?.textContent === ${JSON.stringify(label)}; })()`, '单独 shell 的窗格头显示徽标');
  const click = async (expr, msg) => {
    // Only once the point hits the target: a toast can sit over a dialog button.
    const r = await until(`(() => { const e = ${expr}; if (!e) return null; const b = e.getBoundingClientRect(); const x = b.left + b.width / 2, y = b.top + b.height / 2; return b.width && e.contains(document.elementFromPoint(x, y)) ? { x, y } : null; })()`, msg);
    for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: r.x, y: r.y, button: 'left', clickCount: 1 });
  };
  const menuItem = (text) => `[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.startsWith(${JSON.stringify(text)}))`;
  await click(badge('#sidebar .ws-row'), '侧栏徽标可点');
  const menu = await until(`(() => { const m = document.querySelector('.menu'); return m && [...m.querySelectorAll('[role=menuitem]')].map((b) => b.textContent + (b.getAttribute('aria-disabled') ? '（置灰）' : '')); })()`, '徽标菜单');
  ok(JSON.stringify(menu) === JSON.stringify([conflicted, '让 Agent 解决（置灰）', '在终端里继续git rebase --continue', '中止 rebase…']), `菜单列出冲突文件与三个动作：${JSON.stringify(menu)}`);
  ok(await page.evaluate(`__loom.app.wsId === ${JSON.stringify(wsId)} && document.querySelector('.menu') !== null`), '点徽标不触发工作区行的切换');
  const termsBefore = await page.evaluate('__loom.app.terms.size');
  await click(menuItem('在终端里继续'), '在终端里继续');
  const typed = await until(`(() => {
    const ids = [...__loom.app.terms.keys()];
    if (ids.length !== ${termsBefore} + 1) return null;
    const id = ids.at(-1);
    const p = __loom.term.paneOf(id);
    const b = p?.term?.buffer?.active;
    if (!b) return null;
    const logical = [];
    for (let i = 0; i < b.length; i++) {
      const l = b.getLine(i);
      const s = l?.translateToString(true) || '';
      if (l?.isWrapped && logical.length) logical[logical.length - 1] += s;
      else logical.push(s);
    }
    const row = logical.findIndex((t) => t.includes('git rebase --continue'));
    if (row < 0) return null;
    return { id, row, rows: logical.length };
  })()`, '新终端里输入了 continue 命令', 15000);
  await sleep(1500);
  // Run, `git rebase --continue` would print its refusal and a new prompt
  // below the command; typed only, the last logical line is the command line
  // (the command is echoed once, after the prompt) and the cursor stays on its
  // last physical row. Match on logical lines because a long command wraps
  // across several narrow physical rows.
  const after = await page.evaluate(`(() => {
    const term = __loom.term.paneOf(${JSON.stringify(typed.id)}).term;
    const b = term.buffer.active;
    const physical = [];
    for (let i = 0; i < b.length; i++) physical.push(b.getLine(i)?.translateToString(true) || '');
    let physLast = physical.length - 1;
    while (physLast > 0 && !physical[physLast]) physLast--;
    const logical = [];
    for (let i = 0; i <= physLast; i++) {
      const l = b.getLine(i);
      if (l?.isWrapped && logical.length) logical[logical.length - 1] += physical[i];
      else logical.push(physical[i]);
    }
    return { cursor: b.baseY + b.cursorY, physLast, logical };
  })()`);
  ok(after.cursor === after.physLast && after.logical[after.logical.length - 1].endsWith('$ git rebase --continue') && after.logical.join('\n').split('--continue').length === 2 && !after.logical.some((l) => l.includes('needs merge')) && git(main, 'status').includes('rebase'), `命令只输入、没有回车执行：${JSON.stringify(after)}`);
  ok(await page.evaluate(`__loom.term.paneOf(${JSON.stringify(typed.id)}).info.cwd === ${JSON.stringify(main)}`), '新终端开在该仓库目录');

  // 让 Agent 解决, from the Agent's own pane head: the message names the
  // operation and the conflict file and waits in its queue while it works.
  const agent = await page.evaluate(`__loom.term.newAgent('FakeClaude', ${JSON.stringify(main)}).then((t) => ({ id: t.id, agent: { run: t.agent.run } }))`);
  const agentState = async () => (await api(`/api/agents?ws=${encodeURIComponent(wsId)}`)).find((a) => a.run === agent.agent.run)?.state;
  for (const t0 = Date.now(); Date.now() - t0 < 20000 && await agentState() !== 'done'; await sleep(100));
  await api(`/api/terminals/${agent.id}/input`, { data: 'go\r' });
  for (const t0 = Date.now(); Date.now() - t0 < 20000 && await agentState() !== 'working'; await sleep(100));
  ok(await agentState() === 'working', 'Agent 在这个仓库里工作');
  await until(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`, 'Agent 终端在前台');
  await click(`__loom.term.paneOf(${JSON.stringify(agent.id)})?.gitOpEl.querySelector('.git-op-badge')`, 'Agent 窗格头的徽标');
  await click(menuItem('让 Agent 解决'), '让 Agent 解决');
  let queued = [];
  for (const t0 = Date.now(); Date.now() - t0 < 10000 && !queued.length; await sleep(100)) queued = (await api(`/api/agents/${agent.agent.run}/queue`)).items || [];
  ok(queued.length === 1 && queued[0].text.includes('git rebase 停在第 2/3 个提交') && queued[0].text.includes(`- ${conflicted}`) && queued[0].text.includes('git rebase --continue'), `消息进入该 Agent 的投递队列：${JSON.stringify(queued[0]?.text)}`);

  // The rebase ends in another terminal while the confirm is open.
  await click(badge('#statusbar'), '状态栏徽标可点');
  await click(menuItem('中止 rebase'), '中止 rebase…');
  await until(`document.querySelector('.dialog')?.textContent.includes('git rebase --abort')`, '中止前确认，写明会回到开始前的状态');
  git(main, 'rebase', '--abort');
  await click(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '中止 rebase')`, '确认中止');
  await until(`[...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '仓库状态已变化，没有执行中止')`, '确认后状态已变：提示且不执行');
  await until(`!document.querySelector('.git-op-badge')`, '徽标随之消失');

  topicHead = stopRebase();
  await until(`${badge('#statusbar')}?.textContent === ${JSON.stringify(label)}`, '再次 rebase 后徽标回来');
  await click(badge('#statusbar'), '状态栏徽标可点（第二次）');
  await click(menuItem('中止 rebase'), '中止 rebase…（第二次）');
  await click(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '中止 rebase')`, '确认中止（第二次）');
  await until(`!document.querySelector('.git-op-badge') && !__loom.app.git.get(${JSON.stringify(main)})?.op`, '中止后侧栏、窗格头、状态栏的徽标都消失');
  ok(!fs.existsSync(path.join(main, '.git', 'rebase-merge')) && git(main, 'rev-parse', 'HEAD').trim() === topicHead && git(main, 'branch', '--show-current').trim() === 'topic', '中止后回到 rebase 前的分支与提交');

  console.log('5. 中止合并前备份无关的已暂存改动（BG35-01）');
  const merge = spawnSync('git', ['-c', 'user.name=f', '-c', 'user.email=f@example.com', 'merge', 'side'], { cwd: main, env, stdio: 'pipe' });
  if (merge.status === 0) throw new Error('merge 没有停在冲突上');
  fs.writeFileSync(path.join(main, 'readme.md'), '# fixture\nmy note\n');
  fs.writeFileSync(path.join(main, conflicted), 'resolved\n');
  git(main, 'add', '-A'); // the Agent's resolution takes readme.md along
  await until(`${badge('#statusbar')}?.textContent === '合并中'`, '合并中徽标');
  const dialogFiles = `[...document.querySelectorAll('.dialog .git-op-files code')].map((c) => c.textContent)`;
  await click(badge('#statusbar'), '状态栏徽标（合并）');
  await click(menuItem('中止合并'), '中止合并…');
  ok(JSON.stringify(await until(`(() => { const f = ${dialogFiles}; return f.length && f; })()`, '确认框列出要备份的文件')) === '["readme.md"]', '确认框列出 readme.md，不再承诺「不受影响」');
  ok(await page.evaluate(`!document.querySelector('.dialog').textContent.includes('不受影响') && document.querySelector('.dialog').textContent.includes('已暂存（git add）的改动会被重置')`), '确认框如实说明已暂存的改动会被重置');
  fs.writeFileSync(path.join(main, 'later.txt'), 'staged while the dialog was open\n');
  git(main, 'add', 'later.txt');
  await click(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '中止合并')`, '确认中止合并');
  await until(`(() => { const f = ${dialogFiles}; return f.length === 2 && f.includes('later.txt'); })()`, '要备份的改动变了：重新确认，列出两个文件');
  ok(git(main, 'status').includes('merging'), '计划变化时没有中止');
  await click(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '中止合并')`, '再次确认中止合并');
  await until(`document.querySelector('.dialog')?.textContent.includes('2 个不属于这次合并的改动已备份')`, '中止后提示已备份并给出恢复入口');
  ok(!fs.existsSync(path.join(main, '.git', 'MERGE_HEAD')) && fs.readFileSync(path.join(main, 'readme.md'), 'utf8') === '# fixture\n', '合并已中止，readme.md 被 git 重置');
  await click(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '恢复这些改动')`, '恢复这些改动');
  await until(`!document.querySelector('.dialog') && [...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '已恢复 2 个文件（未暂存）')`, '恢复完成');
  ok(fs.readFileSync(path.join(main, 'readme.md'), 'utf8') === '# fixture\nmy note\n' && git(main, 'status', '--porcelain').split('\n').filter(Boolean).sort().join(',') === ' M readme.md,?? later.txt', '无关改动回到工作区（未暂存）');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  const owned = recordOwned(env);
  if (chrome) await chrome.close?.();
  if (daemon) { try { spawnSync(binary, ['stop'], { env, timeout: 15000 }); } catch { /* gone */ } }
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log(`E2E（git cache）通过（${results.length} 项断言）`);
