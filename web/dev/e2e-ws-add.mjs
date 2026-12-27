#!/usr/bin/env node
// ws_add end to end against a real loomd + Chromium, private HOME/XDG only
// (D65, round 2):
//  1. A repository's linked worktrees come with it: they show under the
//     focused repository, grouped into tasks by name across repositories,
//     without the user adding them; a worktree created outside Argo
//     (`git worktree add`) appears by itself and a removed one goes away.
//     There is no 「发现 N 个新 worktree」 notice any more.
//  2. The multi-select folder picker offers the repositories of a container
//     (its checkouts and <name>/main one level down), never linked worktrees;
//     the checked ones are added in one request.
//  3. Tasks whose worktrees are idle (14 days without activity, or merged and
//     a day old) fold into 「更早」; search and ⌘K with a query still find them.
//  4. FT106-02: a project made of a plain folder that holds repos/<x>/main
//     is offered those repositories under its row. New projects are created
//     directly, without querying another application.
//
//   node web/dev/e2e-ws-add.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/ws_add-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-ws-add-e2e-'));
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

const loomd = fs.realpathSync(loomdBinary(argv, BIN));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};
const repoAt = (dir) => {
  fs.mkdirSync(dir, { recursive: true });
  git(dir, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(dir, 'a.txt'), 'a\n');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-qm', 'a');
  return dir;
};
const commit = (dir, file) => { fs.writeFileSync(path.join(dir, file), file + '\n'); git(dir, 'add', '-A'); git(dir, 'commit', '-qm', file); };
const age = (wt, days) => {
  const admin = git(wt, 'rev-parse', '--absolute-git-dir');
  const when = new Date(Date.now() - days * 86400e3);
  for (const f of ['logs/HEAD', 'HEAD']) { try { fs.utimesSync(path.join(admin, f), when, when); } catch { /* absent */ } }
};
const repos = path.join(HOME, 'repos');
const app = repoAt(path.join(repos, 'app', 'main'));
const lib = repoAt(path.join(repos, 'lib', 'main'));
const wtOf = (repo, name) => { const p = path.join(path.dirname(repo), 'worktrees', name); git(repo, 'worktree', 'add', '-q', '-b', name, p); return p; };
const appLive = wtOf(app, 'live'); commit(appLive, 'live.txt');
const appOld = wtOf(app, 'old'); commit(appOld, 'old.txt'); age(appOld, 30);
const appDone = wtOf(app, 'done'); commit(appDone, 'done.txt');
git(app, 'merge', '-q', '--ff-only', 'done'); commit(app, 'later.txt'); age(appDone, 2);
const libLive = wtOf(lib, 'live'); commit(libLive, 'lib-live.txt');
const libOld = wtOf(lib, 'old'); commit(libOld, 'lib-old.txt'); age(libOld, 40);
// W-01 container: a checkout, a depth-2 repository, a linked worktree, a
// plain directory and a repository two levels down (not offered).
const cont = path.join(HOME, 'cont');
const g1 = repoAt(path.join(cont, 'g1'));
const svc = repoAt(path.join(cont, 'nested', 'svc'));
const g2 = path.join(cont, 'g2'); git(app, 'worktree', 'add', '-q', '-b', 'g2', g2);
fs.mkdirSync(path.join(cont, 'plain'), { recursive: true });
repoAt(path.join(cont, 'deep', 'x', 'y'));

// FT106-02: a WorkspaceKit workspace root added as a plain folder.
const spw = path.join(HOME, 'spw');
const spA = repoAt(path.join(spw, 'repos', 'alpha', 'main'));
const spB = repoAt(path.join(spw, 'repos', 'beta', 'main'));
git(spA, 'worktree', 'add', '-q', '-b', 'sp-task', path.join(spw, 'repos', 'alpha', 'worktrees', 'sp-task'));
const spw2 = path.join(HOME, 'spw2');
repoAt(path.join(spw2, 'repos', 'gamma', 'main'));
// An installed foreign CLI must never be called when creating an Argo project.
const foreignCallLog = path.join(base, 'foreign-cli-calls');
fs.writeFileSync(path.join(BIN, 'orca'), `#!/bin/sh
printf 'called\\n' >> '${foreignCallLog}'
exit 1
`, { mode: 0o755 });
const ownProjects = path.join(HOME, 'own-projects');
for (const name of ['native-project', 'background-project']) fs.mkdirSync(path.join(ownProjects, name), { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
let chrome = null;
let served = false;

try {
  const port = await freePort();
  const BASE = `http://127.0.0.1:${port}`;
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  served = true;
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const created = await api('POST', '/api/projects', { name: '仓库验收', path: app });
  const pid = created.project.id;
  const ws = created.workspace;
  await api('PUT', `/api/workspaces/${ws.id}`, { focus: [app] });
  const saved = async () => (await api('GET', '/api/projects')).find((p) => p.id === pid).roots.map((x) => x.path);
  const focus = async () => (await api('GET', '/api/workspaces')).find((w) => w.id === ws.id).focus;

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const errors = [];
  const provoked = { checkpoint: false };
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => {
    // ⌘K's PSM provider warns about its missing registry when the user types.
    if (p.type === 'warning' && /PSM registry/.test(p.args.map((a) => a.value ?? '').join(' '))) return;
    if (p.type === 'error' || p.type === 'assert' || p.type === 'warning') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' '));
  });
  page.on('Log.entryAdded', (p) => {
    if (p.entry.level !== 'error' || (p.entry.url || '').includes('/vscode/')) return;
    // The one 400 the FT106-02 step provokes on purpose: a checkpoint of a
    // project that has no repository yet.
    if (provoked.checkpoint && /status of 400/.test(p.entry.text) && /\/api\/checkpoints\?/.test(p.entry.url || '')) { provoked.checkpoint = false; return; }
    errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 860, deviceScaleFactor: 1, mobile: false });
  const ev = (js) => page.evaluate(js);
  const until = async (js, msg, timeout = 20000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(50);
    }
    throw new Error(`等待超时：${msg}（最后：${JSON.stringify(last)}）`);
  };
  async function shot(name) {
    const res = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `r2-${name}.png`);
    fs.writeFileSync(file, Buffer.from(res.data, 'base64'));
    console.log('  📷', file);
  }
  const J = JSON.stringify;
  const footBtn = (label) => `[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.startsWith(${J(label)}))`;
  const dirRows = () => ev(`[...document.querySelectorAll('.dialog .directory-option')].map((b) => b.querySelector('.directory-label span').textContent + '|' + (b.querySelector('small')?.textContent || ''))`);
  const openDirs = async () => {
    await ev(`(() => { __loom.sidebar.openDirectories(__loom.app.ws); return true; })()`);
    await until(`document.querySelector('.dialog .directory-list')`, '工作目录对话框');
  };
  const closeDialog = async () => {
    await ev(`document.querySelector('.dialog footer .btn')?.click()`);
    await until(`!document.querySelector('.dialog')`, '关闭对话框');
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${J(ws.id)}, ${J('root:' + app)})`);

  // ---- 1. worktrees come with their repository ----
  console.log('1. 已加入仓库的 worktree 自动出现，按同名归成任务');
  await until(`__loom.app.ws.roots.some((r) => r.path === ${J(appLive)} && r.linked === ${J(app)})`, 'app 的 worktree 出现在工作区里');
  ok((await saved()).length === 1, '没有写入项目目录：worktree 只是随仓库出现');
  await openDirs();
  let rows = await dirRows();
  ok(rows.some((x) => x.startsWith('live|')) && rows.some((x) => x.startsWith('g2|')), `活跃任务 live、g2 直接列出（${rows.join(' / ')}）`);
  // W-04: a single-repository task is one row, not a task row plus its worktree row.
  ok(await ev(`!!document.querySelector('.dialog .directory-option[data-ctx="task:g2"]') && !document.querySelector(${J(`.dialog .directory-option[data-ctx="root:${g2}"]`)})`), '单仓库任务 g2 只占一行');
  ok(!rows.some((x) => x.startsWith('old|')) && !rows.some((x) => x.startsWith('done|')), '久未活动的 old、已合入的 done 不在主列表');
  ok(await ev(`document.querySelector('.directory-earlier')?.textContent === '更早（2）' && document.querySelector('.directory-earlier').getAttribute('aria-expanded') === 'false'`), '「更早（2）」默认折叠');
  await shot('01-dirs-active');
  await ev(`document.querySelector('.directory-earlier').click()`);
  await until(`[...document.querySelectorAll('.dialog .directory-option')].some((b) => b.textContent.startsWith('old'))`, '展开「更早」');
  rows = await dirRows();
  ok(rows.some((x) => x.startsWith('old|')) && rows.some((x) => x.startsWith('done|')), '展开后列出 old 与 done');
  await shot('02-dirs-earlier-open');
  await ev(`(() => { const i = document.querySelector('.dialog input[type=search]'); i.value = 'old'; i.dispatchEvent(new Event('input')); return true; })()`);
  await until(`[...document.querySelectorAll('.dialog .directory-option small')].some((s) => s.textContent.startsWith('更早'))`, '搜索能找到「更早」里的任务');
  await closeDialog();
  // ⌘K: browsing shows active work, a query reaches 更早
  const palette = async (q) => ev(`(async () => { const p = await import('/js/palette.js'); p.openPalette('contexts', ${J(q)}); await new Promise((r) => requestAnimationFrame(() => r())); const t = [...document.querySelectorAll('.palette li[role=option] .base')].map((e) => e.textContent); document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })); return t; })()`);
  const browse = await palette('');
  ok(browse.includes('live') && !browse.includes('old'), `⌘K 不输入时只列活跃的（${browse.join(', ')}）`);
  const found = await palette('old');
  ok(found.includes('old'), '⌘K 输入 old 能找到「更早」的任务');
  await until(`!document.querySelector('.palette')`, '关闭 ⌘K');

  // With Codebase on, the new worktree's git frame starts an MR badge batch
  // (600 ms debounce) that reads every visible root. Deleting the worktree
  // while that batch still has to read it makes the read a legitimate 403
  // ("不在工作区内") — a race of adding and removing within a second, not
  // what this step checks. So before removing, wait until a badge request
  // for ext itself has come back and the badge reads are idle: none in
  // flight and none started for longer than the 600 ms debounce, so no
  // later batch still holds ext (CDP Network, by path and root parameter).
  const badges = { inflight: new Set(), lastStart: 0, extSent: new Set(), extDone: false };
  page.on('Network.requestWillBeSent', (p) => {
    const u = new URL(p.request.url);
    if (u.pathname !== '/api/ext/example/mr/badge') return;
    badges.inflight.add(p.requestId);
    badges.lastStart = Date.now();
    if ((u.searchParams.get('root') || '').endsWith('/worktrees/ext')) badges.extSent.add(p.requestId);
  });
  const badgeBack = (p) => { badges.inflight.delete(p.requestId); if (badges.extSent.has(p.requestId)) badges.extDone = true; };
  page.on('Network.loadingFinished', badgeBack);
  page.on('Network.loadingFailed', badgeBack);
  await page.send('Network.enable');
  const t0 = Date.now();
  const ext = wtOf(app, 'ext');
  const tGit = Date.now();
  await until(`__loom.app.ws.roots.some((r) => r.path === ${J(ext)})`, '外部 git worktree add 自动出现', 10000);
  const tSeen = Date.now();
  console.log(`  ⏱ git worktree add ${tGit - t0} ms；页面在 add 返回后 ${tSeen - tGit} ms 看到它`);
  ok(tSeen - tGit < 5000, `新 worktree ${tSeen - tGit} ms 内出现`);
  ok(!(await ev(`document.querySelector('.ws-discovered')`)) && !(await ev(`[...document.querySelectorAll('.toast')].some((t) => /worktree|发现/.test(t.textContent))`)), '没有「发现 N 个新 worktree」提示，也没有 toast');
  ok(!(await saved()).includes(ext), '仍然没有写入项目目录');
  if (await ev(`import('/js/ext-api.js').then((m) => m.overviewMrSource.available())`)) {
    const idle = () => badges.extDone && badges.inflight.size === 0 && Date.now() - badges.lastStart > 700;
    for (let i = 0; i < 200 && !idle(); i++) await sleep(50);
    ok(idle(), `新 worktree 的 MR 徽标已读完、徽标读取已空闲（ext 请求 ${badges.extSent.size} 个）`);
  }
  git(app, 'worktree', 'remove', ext);
  await until(`!__loom.app.ws.roots.some((r) => r.path === ${J(ext)})`, '删除的 worktree 自动消失', 10000);
  ok(true, '删除的 worktree 自动消失');

  // ---- 2. the picker offers repositories, never worktrees ----
  console.log('2. 选容器目录：候选只有仓库，不列 worktree');
  await ev(`(async () => { __loom.sidebar.openFocusPicker(__loom.app.workspaces.find((w) => w.id === ${J(ws.id)})); })()`);
  await until(`document.querySelector(${J(`.dialog .focus-row[data-root=${J(app)}]`)})`, '关注仓库对话框');
  ok(await ev(`document.querySelectorAll('.dialog .focus-row').length === 1 && document.querySelector('.dialog .focus-row .kind').textContent === '仓库 · 4 个 worktree'`), '关注列表只列仓库本身，写明「仓库 · 4 个 worktree」');
  const toPicker = async (dir) => {
    await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent.includes('添加目录')).click()`);
    await until(`document.querySelector('input[aria-label="路径"]')?.value`, '选择器打开');
    await ev(`(() => { const i = document.querySelector('input[aria-label="路径"]'); i.value = ${J(dir)}; i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true })); return true; })()`);
    // The start folder may already contain the name, and the input holds what
    // the test typed: the breadcrumb changes only once the answer is drawn.
    const crumb = dir.split('/').filter(Boolean).join('/') + '/';
    await until(`document.querySelector('.browse-path').textContent.replace(/^\\//, '') === ${J(crumb)} && document.querySelector('.browse-list [role=option]')`, '进入 ' + path.basename(dir));
  };
  await toPicker(cont);
  const cands = await ev(`[...document.querySelectorAll('.browse-repo')].map((l) => l.querySelector('.browse-name').textContent)`);
  ok(J(cands) === J(['g1', 'nested/svc']), `候选仓库只有 g1、nested/svc（${cands.join(', ')}）`);
  const tags = await ev(`Object.fromEntries([...document.querySelectorAll('.browse-list [role=option]')].map((o) => [o.querySelector('.browse-name').textContent, o.querySelector('.browse-git')?.textContent || '']))`);
  ok(tags.g1 === 'git' && tags.g2 === 'worktree' && tags.plain === '' && tags.deep === '', `浏览列表标出 git / worktree（${J(tags)}）`);
  ok(await ev(`document.querySelector('.browse-warn').textContent.includes('「cont」不是 git 检出，任务和工作树管理不会生效') && document.querySelector('.browse-warn').textContent.includes('这里有 2 个仓库')`), '容器本身不是 git 检出时提示，并指出 2 个仓库');
  await ev(`[...document.querySelectorAll('.browse-tools .btn')].find((b) => b.textContent.startsWith('勾选全部仓库（2）')).click()`);
  await until(`${footBtn('加入所选（2）')}`, '主按钮「加入所选（2）」');
  await shot('03-picker-repos');
  await ev(`${footBtn('加入所选（2）')}.click()`);
  await until(`document.querySelector(${J(`.dialog .focus-row[data-root=${J(g1)}]`)}) && document.querySelector(${J(`.dialog .focus-row[data-root=${J(svc)}]`)})`, 'g1、nested/svc 进入关注列表');
  let s2 = await saved();
  ok(s2.includes(g1) && s2.includes(svc) && !s2.includes(g2) && !s2.includes(cont), '一次加入两个仓库，worktree 和容器都没加入');
  // the repos container: app/main is already in, lib/main joins with its worktrees
  await toPicker(repos);
  const repoCands = await ev(`[...document.querySelectorAll('.browse-repo')].map((l) => l.querySelector('.browse-name').textContent)`);
  ok(J(repoCands) === J(['app/main', 'lib/main']), `repos/ 下只列主检出（${repoCands.join(', ')}），不列 worktrees/`);
  await ev(`document.querySelector(${J(`.browse-repo[data-path=${J(lib)}] input`)}).click()`);
  await ev(`${footBtn('加入所选（1）')}.click()`);
  await until(`document.querySelector(${J(`.dialog .focus-row[data-root=${J(lib)}] input`)})?.checked`, 'lib 加入并默认勾选');
  // W-02: the panel filters by name or path.
  await ev(`(() => { const i = document.querySelector('.dialog input[aria-label="筛选项目目录"]'); i.value = 'lib'; i.dispatchEvent(new Event('input')); return true; })()`);
  await until(`document.querySelectorAll('.dialog .focus-row').length === 1 && document.querySelector(${J(`.dialog .focus-row[data-root=${J(lib)}]`)})`, '筛选 lib 只剩 lib');
  await ev(`(() => { const i = document.querySelector('.dialog input[aria-label="筛选项目目录"]'); i.value = ''; i.dispatchEvent(new Event('input')); return true; })()`);
  await shot('04-focus-repos');
  await ev(`${footBtn('保存关注')}.click()`);
  await until(`!document.querySelector('.dialog')`, '保存关注');
  ok((await focus()).includes(lib), 'lib 已关注');
  await until(`__loom.app.ws.roots.some((r) => r.path === ${J(libLive)})`, 'lib 的 worktree 随仓库出现');
  await openDirs();
  await until(`document.querySelectorAll('.dialog .directory-option[data-ctx="task:live"]').length === 1 && document.querySelector(${J(`.dialog .directory-option[data-ctx="root:${appLive}"]`)}) && document.querySelector(${J(`.dialog .directory-option[data-ctx="root:${libLive}"]`)})`, '同名 live 归成跨两个仓库的一个任务');
  ok(await ev(`__loom.app.ws.tasks.find((t) => t.name === 'live').roots.length === 2`), '任务 live 含 app 与 lib 两个 worktree');
  ok(await ev(`document.querySelector('.directory-earlier')?.textContent === '更早（2）'`), 'lib 的 old 与 app 的 old 合成一个任务，仍在「更早」');
  await shot('05-dirs-two-repos');
  await closeDialog();

  // ---- FT106-02: a folder-only project is offered the repositories inside ----
  console.log('FT106-02 普通目录项目里的仓库');
  const sp = await api('POST', '/api/projects', { name: 'SP 工作区', path: spw });
  await api('PUT', `/api/workspaces/${sp.workspace.id}`, { focus: [spw] });
  await ev(`(async () => { const { refreshProjectViews } = await import('/js/state.js'); await refreshProjectViews(); return true; })()`);
  const hintSel = `[...document.querySelectorAll('.project-repo-hint')].find((x) => x.textContent.includes('这个目录里有 2 个仓库'))`;
  await until(hintSel, '项目行下提示「这个目录里有 2 个仓库」', 10000);
  // The two "no repository here" places offer the same next step.
  await ev(`__loom.switchWorkspace(${J(sp.workspace.id)}, ${J('root:' + spw)})`);
  const noRepo = async (trigger, what) => {
    await ev(`(async () => { document.querySelectorAll('.toast').forEach((t) => t.remove()); ${trigger}; return true; })()`);
    await until(`[...document.querySelectorAll('.toast .toast-action')].some((b) => b.textContent === '选择要加入的仓库…')`, what + '提示带「选择要加入的仓库…」');
    await ev(`[...document.querySelectorAll('.toast .toast-action')].find((b) => b.textContent === '选择要加入的仓库…').click()`);
    await until(`[...document.querySelectorAll('.dialog h2')].some((x) => x.textContent === '选择要加入「SP 工作区」的仓库')`, what + '：打开仓库选择器');
    await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent === '取消').click()`);
    await until(`!document.querySelector('.dialog')`, '关闭选择器');
  };
  await noRepo(`import('/js/review.js').then((m) => m.compareDialog())`, '审阅');
  provoked.checkpoint = true;
  await noRepo(`import('/js/checkpoints.js').then((m) => m.createCheckpoint().catch(() => {}))`, '检查点');
  await shot('06-repo-hint');
  await ev(`[...${hintSel}.querySelectorAll('button')].find((b) => b.textContent === '加入全部').click()`);
  await until(`!document.querySelector('.project-repo-hint')`, '加入后提示消失', 10000);
  const spRoots = (await api('GET', '/api/projects')).find((p) => p.id === sp.project.id).roots.map((r) => r.path);
  ok(spRoots.includes(spw) && spRoots.includes(spA) && spRoots.includes(spB), '加入全部：两个仓库加入，原普通目录保留');
  const spFocus = (await api('GET', '/api/workspaces')).find((w) => w.id === sp.workspace.id).focus;
  ok(spFocus.includes(spA) && spFocus.includes(spB) && spFocus.includes(spw), '原来关注这个目录的工作区也关注了这两个仓库');
  // 「不再提示」 is remembered for that project, across a reload.
  const sp2 = await api('POST', '/api/projects', { name: 'SP 另一个', path: spw2 });
  await ev(`(async () => { const { refreshProjectViews } = await import('/js/state.js'); await refreshProjectViews(); return true; })()`);
  const hint2 = `[...document.querySelectorAll('.project-repo-hint')].find((x) => x.textContent.includes('这个目录里有 1 个仓库'))`;
  await until(hint2, '另一个普通目录项目也有提示', 10000);
  await ev(`[...${hint2}.querySelectorAll('button')].find((b) => b.textContent === '不再提示').click()`);
  await until(`!document.querySelector('.project-repo-hint')`, '不再提示后消失');
  await page.send('Page.reload');
  await until('__loom && __loom.app.projects.some((p) => p.id === ' + J(sp2.project.id) + ')', '重新载入');
  await sleep(1500);
  ok(!(await ev(`!!document.querySelector('.project-repo-hint')`)), '重新载入后仍不提示');

  console.log('原生创建项目：不查询外部应用');
  await ev(`(async () => { __loom.sidebar.newProject(); return true; })()`);
  await until(`document.querySelector('#np-name')`, '新建项目表单');
  ok(await ev(`!document.querySelector('.dialog').textContent.includes('Orca')`), '项目表单没有外部应用入口');
  await ev(`(() => { document.querySelector('#np-name').value = 'native-project'; document.querySelector('#np-path').value = ${J(path.join(ownProjects, 'native-project'))}; })()`);
  await shot('07-native-project');
  await ev(`${footBtn('创建')}.click()`);
  await until(`!document.querySelector('.dialog')`, '创建后关闭表单', 10000);
  const sd = (await api('GET', '/api/projects')).find((p) => p.path === path.join(ownProjects, 'native-project'));
  const sdDefault = (await api('GET', '/api/workspaces')).find((w) => w.projectId === sd?.id && w.name === 'default');
  await until(`__loom.app.wsId === ${J(sdDefault?.id)}`, '切到新项目默认工作区');
  ok(!fs.existsSync(foreignCallLog), '本地安装的外部项目 CLI 没有被执行');

  // FT135-02: a project created after 「后台继续」 stays put,
  // highlights nothing new to switch to, and offers 「打开」 in the toast.
  const stayWs = await ev(`__loom.app.wsId`);
  await ev(`(() => {
    window.__projectGate = new Promise((r) => { window.__projectRelease = r; });
    const f = window.fetch;
    window.fetch = async (u, o) => {
      if (window.__projectGate && /\\/api\\/projects$/.test(String(u)) && o?.method === 'POST') { const g = window.__projectGate; window.__projectGate = null; await g; }
      return f(u, o);
    };
  })()`);
  await ev(`(async () => { __loom.sidebar.newProject(); return true; })()`);
  await until(`document.querySelector('#np-name')`, '后台项目表单');
  await ev(`(() => { document.querySelector('#np-name').value = 'background-project'; document.querySelector('#np-path').value = ${J(path.join(ownProjects, 'background-project'))}; })()`);
  await ev(`${footBtn('创建')}.click()`);
  await until(`document.querySelector('.dialog .dlg-close.dlg-bg')`, '加入被挂住时出现「后台继续」', 5000);
  await ev(`document.querySelector('.dialog .dlg-close.dlg-bg').click()`);
  await until(`!document.querySelector('.dialog')`, '「后台继续」关掉对话框');
  await ev(`window.__projectRelease()`);
  const lateToast = `[...document.querySelectorAll('.toast')].find((t) => t.textContent.includes('已创建项目「background-project」') && t.querySelector('.toast-action')?.textContent === '打开')`;
  await until(lateToast, '后台完成后 toast「已创建项目「background-project」」带「打开」', 10000);
  ok(await ev(`__loom.app.wsId`) === stayWs, '后台完成的加入不切走当前工作区');
  const pf = (await api('GET', '/api/projects')).find((p) => p.path === path.join(ownProjects, 'background-project'));
  const pfWs = (await api('GET', '/api/workspaces')).find((w) => w.projectId === pf?.id && w.name === 'default');
  await ev(`${lateToast}.querySelector('.toast-action').click()`);
  await until(`__loom.app.wsId === ${J(pfWs?.id)}`, '点「打开」切到 background-project 的默认工作区');

  ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
  console.log('\n全部通过。截图：' + SHOTS);
} finally {
  if (chrome) await chrome.close();
  const owned = recordOwned(env);
  if (served) run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
