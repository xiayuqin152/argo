#!/usr/bin/env node
// Worktree management and the ⌘K switcher at the scale of a real workspace
// (W-06 / W-07 / W-09) against a real loomd + Chromium: three repositories
// with 370 worktrees in total. The manager groups rows by repository (fold /
// unfold), searches and sorts them; 「陈旧可删」 deletes only the one safe
// worktree whose commit and directory are both 14+ days old; 「已合入但有改动」
// lists the merged dirty ones with their files and has no batch delete. The
// switcher shows one row for a single-repo task, keeps the result list at 80
// and says how many more there are.
//
//   node web/dev/e2e-ws-manage.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/ws_manage-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-ws-manage-e2e-'));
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
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const git = (cwd, args, extra = {}) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env: { ...env, ...extra }, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};
const DAY = 86400000;
const ago = (days) => new Date(Date.now() - days * DAY);
const dated = (d) => ({ GIT_AUTHOR_DATE: d.toISOString(), GIT_COMMITTER_DATE: d.toISOString() });
const age = (p, days) => { const t = ago(days); fs.utimesSync(p, t, t); };

// Three repositories; every base commit is 40 days old, so a freshly added
// worktree has an old commit but a new directory (not stale).
const SIZES = { alpha: 300, beta: 55, gamma: 12 };
const repos = {};
const wtsOf = {};
for (const [name, n] of Object.entries(SIZES)) {
  const main = path.join(base, 'repos', name, 'main');
  fs.mkdirSync(main, { recursive: true });
  git(main, ['init', '-q', '-b', 'main']);
  fs.writeFileSync(path.join(main, 'base.txt'), 'base\n');
  git(main, ['add', '-A']);
  git(main, ['commit', '-qm', 'base'], dated(ago(40)));
  repos[name] = main;
  wtsOf[name] = [];
  for (let i = 0; i < n; i++) {
    const task = `${['fix', 'feat', 'run', 'perf'][i % 4]}-${name}-${String(i).padStart(3, '0')}`;
    const p = path.join(base, 'repos', name, 'worktrees', task);
    git(main, ['worktree', 'add', '-q', '-b', task, p]);
    wtsOf[name].push(p);
  }
}
const A = (n) => path.join(base, 'repos', 'alpha', 'worktrees', n);
const addAlpha = (n) => { git(repos.alpha, ['worktree', 'add', '-q', '-b', n, A(n)]); return A(n); };
const oldClean = addAlpha('old-clean');
age(oldClean, 30);
const oldDirty = addAlpha('old-dirty');
fs.writeFileSync(path.join(oldDirty, 'notes.txt'), 'keep me\n');
age(oldDirty, 30);
const mergedDirty = addAlpha('merged-dirty');
fs.writeFileSync(path.join(mergedDirty, 'base.txt'), 'edited\n');
const oldUnpushed = addAlpha('old-unpushed');
fs.writeFileSync(path.join(oldUnpushed, 'local.txt'), 'only here\n');
git(oldUnpushed, ['add', '-A']);
git(oldUnpushed, ['commit', '-qm', 'local work'], dated(ago(30)));
age(oldUnpushed, 30);
const recentCommit = addAlpha('recent-commit');
fs.writeFileSync(path.join(recentCommit, 'r.txt'), 'r\n');
git(recentCommit, ['add', '-A']);
git(recentCommit, ['commit', '-qm', 'recent']);
const special = [oldClean, oldDirty, mergedDirty, oldUnpushed, recentCommit];
const total = Object.values(SIZES).reduce((a, b) => a + b, 0) + special.length + 3;
const kept = [...Object.values(wtsOf).flat(), oldDirty, mergedDirty, oldUnpushed, recentCommit];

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

  const created = await api('POST', '/api/projects', { name: '规模验收', path: repos.alpha });
  const pid = created.project.id;
  const ws = created.workspace;
  // Every directory is added explicitly (U056: no discovery).
  for (const p of [repos.beta, repos.gamma, ...wtsOf.alpha.slice(0, 120), oldDirty]) await api('POST', `/api/projects/${pid}/roots`, { path: p });
  const project = (await api('GET', '/api/projects')).find((p) => p.id === pid);
  await api('PUT', `/api/workspaces/${ws.id}`, { focus: project.roots.map((x) => x.path) });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => {
    const text = p.args.map((a) => a.value ?? a.description).join(' ');
    // The service lookup provider of the switcher warns once when no PSM
    // registry is configured; the fixture has none on purpose.
    if (p.type === 'warning' && text.startsWith('PSM registry:')) return;
    if (p.type === 'error' || p.type === 'assert' || p.type === 'warning') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' '));
  });
  page.on('Log.entryAdded', (p) => {
    if (p.entry.level !== 'error' || (p.entry.url || '').includes('/vscode/')) return;
    errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  const until = async (js, msg, timeout = 30000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    console.error('PALETTE_DIAGNOSTIC', await ev(`JSON.stringify({query:document.querySelector('.palette input')?.value,rows:[...document.querySelectorAll('.palette li[role=option]')].map(e=>e.textContent).slice(0,4),count:document.querySelectorAll('.palette li[role=option]').length,more:document.querySelector('.palette .p-more')?.textContent,body:document.querySelector('.palette')?.textContent.slice(0,1500)})`));
    throw new Error(`等待超时：${msg}（最后：${JSON.stringify(last)}）`);
  };
  async function key(k, { ctrl = false } = {}) {
    const special = { Enter: ['Enter', 'Enter', 13, '\r'], Escape: ['Escape', 'Escape', 27, undefined] };
    const [keyName, code, vk, text] = special[k] || [k, /^[a-z]$/i.test(k) ? 'Key' + k.toUpperCase() : k, k.toUpperCase().charCodeAt(0), ctrl ? undefined : k];
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: keyName, code, windowsVirtualKeyCode: vk, modifiers: ctrl ? 2 : 0, ...(text ? { text } : {}) });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, modifiers: ctrl ? 2 : 0 });
    await sleep(80);
  }
  async function shot(name) {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
  }
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repos.alpha)})`);
  await sleep(500);

  // ---- 管理工作树 at 370 worktrees ----
  const t0 = Date.now();
  await ev(`import('/js/worktrees.js').then((m) => { m.openWorktrees(); })`);
  await until(`document.querySelectorAll('.wt-table tbody tr[data-path]').length === ${total}`, `列出 ${total} 个检出`, 60000);
  console.log(`  · 打开到列表画完 ${Date.now() - t0} ms（${total} 个检出）`);
  const groups = await ev(`[...document.querySelectorAll('.wt-table tr.wt-group')].map((tr) => tr.textContent)`);
  ok(groups.length === 3 && ['alpha', 'beta', 'gamma'].every((n, i) => groups[i].startsWith(n)), `按仓库分 3 组，组名是仓库名而不是 main：${groups.join(' | ')}`);
  ok(groups.some((g) => g.includes(`${SIZES.beta + 1} 个`)), 'beta 组显示条目数');
  await shot('01-1280-grouped');

  // Fold beta: its rows go, the header stays.
  const betaRows = `[...document.querySelectorAll('.wt-table tbody tr[data-path]')].filter((tr) => tr.dataset.path.includes('/repos/beta/')).length`;
  ok(await ev(betaRows) === SIZES.beta + 1, 'beta 的行都在');
  await ev(`document.querySelector('.wt-table tr.wt-group[data-repo=${JSON.stringify(repos.beta)}] button').click()`);
  await until(`${betaRows} === 0`, '折叠 beta');
  ok(await ev(`document.querySelector('.wt-table tr.wt-group[data-repo=${JSON.stringify(repos.beta)}] button').getAttribute('aria-expanded') === 'false'`), '折叠按钮 aria-expanded=false');
  await ev(`document.querySelector('.wt-table tr.wt-group[data-repo=${JSON.stringify(repos.beta)}] button').click()`);
  await until(`${betaRows} === ${SIZES.beta + 1}`, '展开 beta');

  // Search: each keystroke repaints the table; time it in the page.
  const typeSearch = (v) => ev(`(() => { const i = document.querySelector('#wt-search'); i.value = ${JSON.stringify(v)}; const t = performance.now(); i.dispatchEvent(new Event('input')); return performance.now() - t; })()`);
  const costs = [];
  for (const v of ['o', 'ol', 'old', 'old-']) costs.push(await typeSearch(v));
  const shown = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((tr) => tr.dataset.path)`);
  ok(shown.length === 3 && shown.every((p) => /\/old-/.test(p)), `搜索 old- 只剩 3 行：${shown.map((p) => path.basename(p)).join(', ')}`);
  console.log(`  · 搜索每次按键重绘 ${costs.map((c) => c.toFixed(1)).join(' / ')} ms`);
  const full = await typeSearch('');
  console.log(`  · 清空搜索（重绘 ${total} 行）${full.toFixed(1)} ms`);
  ok(Math.max(...costs, full) < 1000, '重绘没有卡住（<1 s）');
  ok(await ev(`document.querySelectorAll('.wt-table tbody tr[data-path]').length`) === total, '清空搜索后全部回来');
  await typeSearch('beta perf');
  ok(await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].every((tr) => tr.dataset.path.includes('/beta/') && tr.dataset.path.includes('perf-'))`), '多个词同时匹配');
  await typeSearch('');

  // Sort by last commit: inside alpha the main checkout stays first, then the newest commit.
  await ev(`(() => { const s = document.querySelector('#wt-sort'); s.value = 'recent'; s.dispatchEvent(new Event('change')); })()`);
  const alphaOrder = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((tr) => tr.dataset.path).filter((p) => p.includes('/repos/alpha/')).slice(0, 2)`);
  ok(alphaOrder[0] === repos.alpha && alphaOrder[1] === recentCommit, `按最后提交排序：主检出后是 recent-commit（${alphaOrder.map((p) => path.basename(p)).join(', ')}）`);
  await ev(`(() => { const s = document.querySelector('#wt-sort'); s.value = 'path'; s.dispatchEvent(new Event('change')); })()`);

  // ---- 已合入但有改动: review only ----
  const clickFilter = (id) => ev(`document.querySelector('.wt-filter[data-filter=${JSON.stringify(id)}]').click()`);
  await clickFilter('mergedDirty');
  await until(`document.querySelectorAll('.wt-table tbody tr[data-path]').length === 2`, '「已合入但有改动」2 行');
  const md = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((tr) => ({ p: tr.dataset.path, files: tr.querySelector('.wt-review-files')?.textContent || '', btn: tr.querySelector('.wt-actions button')?.textContent || '' }))`);
  ok(md.map((x) => x.p).sort().join() === [mergedDirty, oldDirty].sort().join(), '只列出已合入且有改动的两个');
  ok(md.find((x) => x.p === mergedDirty).files.includes('base.txt') && md.find((x) => x.p === oldDirty).files.includes('notes.txt'), '行内列出改动文件');
  ok(md.every((x) => x.btn === '强制删除…'), '只有逐个「强制删除…」');
  const mdBtn = await ev(`(() => { const b = document.querySelector('.wt-toolbar .btn.primary'); return { t: b.textContent, d: b.disabled, title: b.title }; })()`);
  ok(mdBtn.d && mdBtn.t === '不提供批量删除' && mdBtn.title.includes('复核'), `没有批量删除：${mdBtn.t}`);
  await shot('02-1280-merged-dirty');

  // ---- 陈旧可删 ----
  await clickFilter('stale');
  await until(`document.querySelectorAll('.wt-table tbody tr[data-path]').length === 1`, '「陈旧可删」1 行');
  ok(await ev(`document.querySelector('.wt-table tbody tr[data-path]').dataset.path`) === oldClean, '只有 old-clean（提交与目录都 ≥14 天、干净、已合入）');
  const staleBtn = await ev(`document.querySelector('.wt-toolbar .btn.primary').textContent`);
  ok(staleBtn === '删除陈旧可删的（1）', `批量按钮：${staleBtn}`);
  await shot('03-1280-stale');
  // WS-1: after the list was read, old-dirty loses its only change (and its
  // directory is old again), so the server would now call it stale too. The
  // user only sees and confirms old-clean; old-dirty must stay.
  fs.rmSync(path.join(oldDirty, 'notes.txt'));
  age(oldDirty, 30);
  await ev(`document.querySelector('.wt-toolbar .btn.primary').click()`);
  await until(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('14 天前'))`, '确认框写明 14 天条件');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '删除 1 个').click()`);
  for (let i = 0; i < 150 && fs.existsSync(oldClean); i++) await sleep(100);
  ok(!fs.existsSync(oldClean), 'old-clean 已删除');
  ok(fs.existsSync(oldDirty), 'old-dirty 在确认后才变成陈旧，没有被删除（只删用户确认过的路径）');
  ok(kept.every((p) => fs.existsSync(p)), `其余 ${kept.length} 个工作树都还在（含未提交、未推送、近期提交、近期目录）`);
  ok(git(oldUnpushed, ['log', '-1', '--format=%s']) === 'local work', '未推送提交原样保留');
  await until(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((tr) => tr.dataset.path).join() === ${JSON.stringify(oldDirty)}`, '列表刷新后「陈旧可删」只剩刚变陈旧的 old-dirty');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '关闭').click()`);
  await until(`!document.querySelector('.wt-dialog')`, '关闭管理工作树');

  // ---- ⌘K at scale ----
  await ev(`document.activeElement?.blur()`);
  await key('k', { ctrl: true });
  await until(`document.querySelector('.palette')`, 'Ctrl+K 打开切换器');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = 'alpha'; i.dispatchEvent(new Event('input')); })()`);
  await until(`document.querySelectorAll('.palette li[role=option]').length === 80`, '结果截断到 80 条');
  const more = await ev(`document.querySelector('.palette .p-more')?.textContent || ''`);
  ok(/^还有 \d+ 个结果/.test(more), `截断提示：${more}`);
  await shot('04-1280-palette-more');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = 'old-dirty'; i.dispatchEvent(new Event('input')); })()`);
  await until(`document.querySelectorAll('.palette li[role=option]').length >= 1 && !document.querySelector('.palette .p-more').textContent`, 'old-dirty 结果');
  const rowsFor = await ev(`[...document.querySelectorAll('.palette li[role=option]')].filter((li) => li.textContent.includes('old-dirty')).map((li) => li.textContent)`);
  ok(rowsFor.length === 1, `单仓库任务只有一行：${rowsFor.join(' | ')}`);
  await key('Enter');
  await until(`__loom.app.ui.ctx === ${JSON.stringify('task:old-dirty')} && !document.querySelector('.palette')`, '回车打开该任务');

  // Recent use counts once a query is typed: open fix-alpha-000 by key, then
  // a one-letter query puts it first.
  await ev(`__loom.switchContext(${JSON.stringify('task:fix-alpha-000')})`);
  await ev(`__loom.switchContext(${JSON.stringify('root:' + repos.alpha)})`);
  await key('k', { ctrl: true });
  await until(`document.querySelector('.palette')`, '再次打开');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = 'f'; i.dispatchEvent(new Event('input')); })()`);
  await until(`document.querySelector('.palette li[aria-selected=true]')?.textContent.includes('fix-alpha-000')`, '输入 f 后最近用过的 fix-alpha-000 排第一');
  ok(true, '⌘K + f + ↵ 回到最近用过的任务');
  await key('Escape');

  ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
  console.log('\n全部通过。截图：' + SHOTS);
} finally {
  if (chrome) await chrome.close();
  const owned = recordOwned(env);
  if (served) run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
