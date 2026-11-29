#!/usr/bin/env node
// Worktree management end to end against a real loomd + Chromium (v1.44):
// one Project with a repository whose worktrees cover every state (clean and
// merged, a task's checkout, dirty, unmerged, locked, a live terminal, stale).
// The palette opens 「管理工作树…」, filters narrow the table, the safe batch
// removes only observed-safe worktrees; an unreadable process cwd requires
// an explicit per-row review even for a clean merged checkout. A delete confirms the files it
// will lose (also after 「后台继续」 meets a 409, BG93-02), and prune clears
// the stale record. Screenshots at 1280 and 900.
//
//   node web/dev/e2e-worktree-manager.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { ownedTempDir, registerProcess } from './test-resources.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/worktree_manager-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(ownedTempDir('loom-worktree-e2e-'));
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
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const repo = path.join(base, 'repo');
fs.mkdirSync(repo, { recursive: true });
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};
git(repo, 'init', '-q', '-b', 'main');
fs.writeFileSync(path.join(repo, 'base.txt'), 'base\n');
git(repo, 'add', '-A');
git(repo, 'commit', '-qm', 'base');

const wtRoot = path.join(base, 'wts');
fs.mkdirSync(wtRoot, { recursive: true });
const wtPath = (name) => path.join(wtRoot, name);
const addWT = (name) => { git(repo, 'worktree', 'add', '-q', '-b', name, wtPath(name)); return wtPath(name); };

const clean = addWT('clean');
const tasked = addWT('tasked');
const dirty = addWT('dirty');
fs.writeFileSync(path.join(dirty, 'lost.txt'), 'will be lost\n');
const unmerged = addWT('unmerged');
fs.writeFileSync(path.join(unmerged, 'work.txt'), 'work\n');
git(unmerged, 'add', '-A');
git(unmerged, 'commit', '-qm', 'unmerged work');
const busy = addWT('busy');
const locked = addWT('locked');
git(repo, 'worktree', 'lock', '--reason', 'agent busy', locked);
const stale = addWT('stale');
fs.rmSync(stale, { recursive: true, force: true });

// One finished Argo task record references the tasked checkout, so the UI
// shows a real association and removal marks worktree.removed_at.
const taskDir = path.join(base, 'state', 'loom', 'tasks', 'demo-task');
fs.mkdirSync(taskDir, { recursive: true });
fs.writeFileSync(path.join(taskDir, 'meta.json'), JSON.stringify({
  id: 'demo-task', name: '导出任务', cli: 'claude', engine: 'claude', autonomy: 'full',
  workdir: tasked, status: 'done', created: new Date().toISOString(),
  worktree: { repo, branch: 'tasked', base: 'main', base_commit: git(repo, 'rev-parse', 'main'), path: tasked },
}));

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
let chrome = null;
let served = false;
const removeRequests = [];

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

  const created = await api('POST', '/api/projects', { name: '工作树验收', path: repo });
  const ws = created.workspace;
  // A terminal may only start inside a Project root. Task-created worktrees
  // are appended to the Project, so register the busy checkout the same way.
  await api('POST', `/api/projects/${created.project.id}/roots`, { path: busy });
  // A live shell in `busy` blocks both safe deletion and forced deletion.
  const term = await api('POST', '/api/terminals', {
    ws: ws.id, cwd: busy, context: 'root:' + repo, cols: 100, rows: 30, title: 'busy-shell',
    command: ['/bin/sh', '-c', 'exec sleep 300'],
  });
  for (let i = 0; i < 100; i++) {
    const list = await api('GET', '/api/terminals');
    if (list.find((t) => t.id === term.id)?.alive) break;
    await sleep(50);
  }

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  page.on('Network.requestWillBeSent', ({ request }) => {
    if (request.method === 'POST' && /\/worktrees\/(remove|remove-safe)$/.test(new URL(request.url).pathname)) {
      removeRequests.push({ url: request.url, body: JSON.parse(request.postData) });
    }
  });
  await page.send('Network.enable');
  const errors = [];
  // F7: count the page's retry-status polls so the test can prove the loop
  // stops when the manager closes. Only this path is intercepted.
  let statusHits = 0;
  page.on('Fetch.requestPaused', (p) => {
    (async () => {
      if (p.request.url.includes('/api/worktree-setup/status')) statusHits++;
      await page.send('Fetch.continueRequest', { requestId: p.requestId });
    })().catch(() => {});
  });
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => {
    if (p.type === 'error' || p.type === 'assert' || p.type === 'warning') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' '));
  });
  page.on('Log.entryAdded', (p) => {
    if (p.entry.level !== 'error' || (p.entry.url || '').includes('/vscode/')) return;
    // The 409s this test provokes on purpose: the running worktree, and a
    // forced delete whose files changed after the dialog opened.
    if (/status of 409/.test(p.entry.text) && /worktrees\/(remove|rescued\/delete)/.test(p.entry.url || '')) return;
    errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  const until = async (js, msg, timeout = 20000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后：${JSON.stringify(last)}）`);
  };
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
  async function shot(page, name) {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  }
  const rowData = () => ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((tr) => ({
    path: tr.dataset.path,
    text: tr.textContent,
    badge: tr.querySelector('.wt-badge')?.textContent || '',
    actions: [...tr.querySelectorAll('button')].map((b) => b.textContent),
  }))`);
  const rowFor = (rows, p) => rows.find((x) => x.path === p);
  const reviewRemove = async (p) => {
    const entry = (await api('GET', `/api/worktrees?project=${encodeURIComponent(created.project.id)}`)).worktrees.find((e) => e.path === p);
    const before = removeRequests.length;
    await ev(`[...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(p)}).querySelector('td.wt-actions button').click()`);
    await until(`document.querySelector('.wt-review-row[data-path=${JSON.stringify(p)}]')`, '逐行复核 ' + path.basename(p));
    if (entry.occupantsUnknown) ok(await ev(`!!document.querySelector('.wt-review-row .wt-occupants-unknown')`), '复核明确显示占用情况未知：' + path.basename(p));
    await ev(`document.querySelector('.dialog.wt-review-dialog footer .danger').click()`);
    await until(`!document.querySelector('.dialog.wt-review-dialog') && ![...document.querySelectorAll('.wt-table tbody tr')].some((tr) => tr.dataset.path === ${JSON.stringify(p)})`, '已复核条目删除并刷新');
    const sent = removeRequests.slice(before).find((r) => r.body.path === p)?.body;
    ok(sent?.force === true && sent.ignoreOccupants === true && sent.fingerprint === entry.fingerprint && sent.expectedHead === entry.head,
      '显式复核提交精确 fingerprint、HEAD 与占用确认：' + path.basename(p));
    ok(!fs.existsSync(p), '显式复核后删除：' + path.basename(p));
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
  await sleep(500);

  // ---- palette → 管理工作树… ----
  await key('P', { ctrl: true, shift: true });
  await until(`document.querySelector('.palette')`, '命令面板打开');
  await type('管理工作树');
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('管理工作树…'))`, '面板里有「管理工作树…」');
  await ev(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('管理工作树…')).click()`);
  await until(`document.querySelector('.dialog.wt-dialog .wt-table tbody tr')`, '管理工作树弹层');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 8`, '列出主检出与 7 个工作树', 10000);
  await setWidth(1280, 900);

  const rows = await rowData();
  const initial = await api('GET', `/api/worktrees?project=${encodeURIComponent(created.project.id)}`);
  fs.writeFileSync(path.join(SHOTS, 'initial-worktrees.json'), JSON.stringify(initial, null, 2));
  fs.writeFileSync(path.join(SHOTS, 'initial-rows.json'), JSON.stringify(rows, null, 2));
  const initialFor = (p) => initial.worktrees.find((e) => e.path === p);
  const safePaths = initial.worktrees.filter((e) => e.safe).map((e) => e.path);
  ok(rows.length === 8, '主检出 + 7 个 worktree 全部列出');
  const main = rowFor(rows, repo);
  ok(main && main.badge === '主检出' && main.actions.length === 0, '主检出标为「主检出」，没有删除按钮');
  for (const p of [clean, tasked]) {
    const e = initialFor(p);
    ok(e.merged && e.tracked === 0 && e.untracked === 0, 'API 确认干净且已合入：' + path.basename(p));
    ok(rowFor(rows, p)?.badge === (e.occupantsUnknown ? '占用情况未知' : '可安全删除') && e.safe === !e.occupantsUnknown,
      '干净已合入仍按实际占用决定是否安全：' + path.basename(p));
  }
  ok(rowFor(rows, tasked)?.text.includes('导出任务'), '任务工作树显示关联任务「导出任务」');
  ok(rowFor(rows, dirty)?.badge === (initialFor(dirty).occupantsUnknown ? '占用情况未知' : '有改动') && rowFor(rows, dirty)?.text.includes('未跟踪'), '有改动条目保留未跟踪证据，占用未知时优先警告');
  ok(rowFor(rows, unmerged)?.badge === (initialFor(unmerged).occupantsUnknown ? '占用情况未知' : '未合入') && !initialFor(unmerged).merged, '未合入条目保留 Git 状态，占用未知时优先警告');
  ok(rowFor(rows, locked)?.badge === '已锁', '被锁的工作树标为「已锁」');
  ok(rowFor(rows, busy)?.badge === '运行中' && rowFor(rows, busy)?.text.includes('busy-shell'), '被运行中终端占用的工作树标为「运行中」并显示终端');
  ok(rowFor(rows, stale)?.badge === '失效', '目录已删除的工作树标为「失效」');
  const summary = await ev(`document.querySelector('.wt-summary').textContent`);
  ok(summary.includes('共 8 个') && summary.includes(`可安全删除 ${safePaths.length} 个`) && summary.includes('失效 1 个'), `汇总行与 API 安全集合一致：${summary}`);
  const options = await ev(`[...document.querySelectorAll('#wt-project option')].map((o) => o.value)`);
  ok(options.includes('all') && options.includes(created.project.id), '项目选择器包含当前项目和「全部项目」');
  await shot(page, '01-1280-list');

  // ---- filters ----
  const clickFilter = (label) => ev(`[...document.querySelectorAll('.wt-filter')].find((b) => b.textContent.startsWith(${JSON.stringify(label)})).click()`);
  await clickFilter('可安全删除');
  await until(`document.querySelectorAll('.wt-table tbody tr[data-path]').length === ${safePaths.length}`, '安全筛选与 API 一致');
  let filtered = await rowData();
  ok(filtered.length === safePaths.length && filtered.every((x) => safePaths.includes(x.path) && [clean, tasked].includes(x.path)), '安全筛选只含 API 已确认安全的干净条目，排除 unknown');
  await clickFilter('有改动');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 1`, '「有改动」筛选出 1 个');
  ok((await rowData())[0].path === dirty, '「有改动」筛选只含 dirty');
  await clickFilter('未合入');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 1`, '「未合入」筛选出 1 个');
  ok((await rowData())[0].path === unmerged, '「未合入」筛选只含 unmerged');
  await clickFilter('失效');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 1`, '「失效」筛选出 1 个');
  ok((await rowData())[0].path === stale, '「失效」筛选只含 stale');
  await clickFilter('全部');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 8`, '回到全部');

  await setWidth(900, 820);
  await shot(page, '02-900-list');
  const layout = await ev(`(() => { const d = document.querySelector('.dialog.wt-dialog'); const b = d.getBoundingClientRect(); const s = d.querySelector('.wt-scroll'); return { left: b.left, right: b.right, width: innerWidth, overflow: s.scrollWidth > s.clientWidth }; })()`);
  ok(layout.left >= 0 && layout.right <= layout.width + 1, `900px 弹层在窗口内（${layout.left}..${layout.right}/${layout.width}）`);
  await setWidth(1280, 900);

  // A running terminal refuses even a forced delete.
  await clickFilter('全部');
  await ev(`[...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(busy)}).querySelector('button')?.click()`);
  await sleep(300);
  ok(await ev(`[...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(busy)}).textContent.includes('先停止')`), '运行中的工作树没有强制删除按钮，提示先停止');

  // Unknown occupancy is never admitted to the safe batch. Review those
  // entries individually, showing the actual unknown state before confirming.
  if (safePaths.length) {
    await ev(`document.querySelector('.wt-toolbar .btn.primary').click()`);
    await until(`[...document.querySelectorAll('.dialog footer button')].some((b) => b.textContent === '删除 ${safePaths.length} 个')`, '批量删除确认框');
    await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '删除 ${safePaths.length} 个').click()`);
    await until(`!document.querySelector('.dialog.wt-review-dialog') && document.querySelectorAll('.wt-table tbody tr[data-path]').length === ${8 - safePaths.length}`, '安全批量删除后刷新');
  } else {
    ok(await ev(`document.querySelector('.wt-toolbar .btn.primary').disabled`), '实际占用未知时安全批量按钮禁用');
    ok(fs.existsSync(clean) && fs.existsSync(tasked), '未复核的 unknown 干净树全部保留');
  }
  for (const p of [clean, tasked].filter((p) => !safePaths.includes(p))) {
    ok(initialFor(p).occupantsUnknown && !initialFor(p).safe, 'unknown 不属于安全批量集合：' + path.basename(p));
    await reviewRemove(p);
  }
  for (let i = 0; i < 100 && (fs.existsSync(clean) || fs.existsSync(tasked)); i++) await sleep(100);
  ok(!fs.existsSync(clean) && !fs.existsSync(tasked), '确认后删除 clean 和 tasked 两个工作树');
  ok(fs.existsSync(dirty) && fs.existsSync(unmerged) && fs.existsSync(busy) && fs.existsSync(locked), '其余有改动、未合入、运行中和被锁的工作树都保留');
  // The directory disappears before the server finishes writing the task's
  // removal metadata. Wait for the observable marker instead of sampling the
  // file at the instant the directories are gone.
  let taskMeta = null;
  for (let i = 0; i < 200; i++) {
    try { taskMeta = JSON.parse(fs.readFileSync(path.join(taskDir, 'meta.json'), 'utf8')); } catch { taskMeta = null; }
    if (taskMeta?.worktree?.removed_at) break;
    await sleep(50);
  }
  ok(!!taskMeta?.worktree?.removed_at, '任务记录的 worktree.removed_at 已标记');
  ok(git(repo, 'branch', '--list', 'clean').includes('clean') && git(repo, 'branch', '--list', 'tasked').includes('tasked'), '删除默认保留分支');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 6`, '列表刷新后剩 6 行');

  // ---- forced delete with a confirmation listing the lost file ----
  await clickFilter('有改动');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 1`, '有改动筛选');
  await ev(`document.querySelector('.wt-table tbody tr button[aria-label^="强制删除"]').click()`);
  await until(`document.querySelector('.dialog .wt-confirm')`, '强制删除确认框');
  const confirm = await ev(`document.querySelector('.wt-confirm').textContent`);
  ok(confirm.includes(dirty) && confirm.includes('lost.txt') && confirm.includes('未跟踪') && confirm.includes('分支 dirty 会保留'), '确认框列出路径、丢失文件、原因和分支保留');
  await setWidth(900, 820);
  await shot(page, '03-900-force-confirm');
  // BG150-01: a file written while the dialog is open is not in the list the
  // user confirmed; the dialog comes back with it instead of deleting.
  fs.writeFileSync(path.join(dirty, 'written-later.txt'), 'agent output\n');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '强制删除').click()`);
  await until(`document.querySelector('.wt-confirm')?.textContent.includes('written-later.txt')`, '新写的文件出现在重新弹出的确认框里');
  ok(fs.existsSync(path.join(dirty, 'written-later.txt')), '确认后才写的文件没有被删');
  // BG93-02: 「后台继续」 and then the server's 409 with a fresh entry (the
  // worktree changed since the list): nothing was deleted, so the page must
  // say so (not 「已在后台完成」) and offer the fresh confirmation. The page's
  // own request is held, then answered with loomd's 409 shape built from the
  // real list entry.
  const listedNow = await api('GET', `/api/worktrees?project=${encodeURIComponent(created.project.id)}`);
  const freshEntry = listedNow.worktrees.find((x) => x.path === dirty);
  ok(!!freshEntry, '真实列表里取到 dirty 的条目（409 的 entry 用同一形状）');
  await ev(`(() => {
    window.__wtGate = new Promise((r) => { window.__wtRelease = r; });
    window.__wtFetch = window.fetch;
    window.fetch = async (u, o) => {
      if (window.__wtGate && /worktrees\\/remove$/.test(String(u)) && JSON.parse(o.body).force) {
        await window.__wtGate;
        window.__wtGate = null;
        return new Response(JSON.stringify({ error: '工作树在列表读取后有变化，需要重新确认', entry: ${JSON.stringify(freshEntry)} }), { status: 409, headers: { 'Content-Type': 'application/json' } });
      }
      return window.__wtFetch(u, o);
    };
  })()`);
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '强制删除').click()`);
  for (let i = 0; i < 100 && !(await ev(`[...document.querySelectorAll('.dialog .dlg-close')].at(-1)?.textContent === '后台继续'`)); i++) await sleep(50);
  await ev(`[...document.querySelectorAll('.dialog .dlg-close')].at(-1).click()`);
  ok(await ev(`!document.querySelector('.dialog .wt-confirm')`), '「后台继续」关掉强制删除确认框');
  await ev(`window.__wtRelease()`);
  let bgToasts = [];
  for (let i = 0; i < 60; i++) { bgToasts = await ev(`[...document.querySelectorAll('.toast')].map((t) => t.textContent)`); if (bgToasts.some((t) => t.includes('没有删除'))) break; await sleep(100); }
  ok(bgToasts.some((t) => t.includes('没有删除') && t.includes(path.basename(dirty))), `409 后提示没有删除（${bgToasts.join(' | ')}）`);
  ok(!bgToasts.some((t) => t.includes('已在后台完成')), '不说「已在后台完成」');
  ok(fs.existsSync(dirty) && !await ev(`!!document.querySelector('.dialog .wt-confirm')`), '工作树还在，也没有自己弹出新的确认框');
  await ev(`[...document.querySelectorAll('.toast .toast-action')].find((b) => b.textContent === '重新确认').click()`);
  for (let i = 0; i < 50 && !(await ev(`!!document.querySelector('.dialog .wt-confirm')`)); i++) await sleep(100);
  ok(await ev(`document.querySelector('.wt-confirm').textContent.includes('lost.txt')`), '「重新确认」打开按最新条目的确认框');
  await ev(`window.fetch = window.__wtFetch`);
  // BG2-01: a worker outside Argo writes while the dialog is open. The
  // confirmed delete removes nothing and the dialog comes back with the
  // fresh state; only the second confirmation deletes.
  fs.writeFileSync(path.join(dirty, 'written-after-confirm.txt'), 'outside worker\n');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '强制删除').click()`);
  await until(`document.querySelector('.dialog .wt-changed') && document.querySelector('.wt-confirm').textContent.includes('written-after-confirm.txt')`, '确认后有新改动：重新弹出并列出新文件');
  ok(fs.existsSync(path.join(dirty, 'written-after-confirm.txt')), '确认之后写入的文件没有被删');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '强制删除').click()`);
  for (let i = 0; i < 100 && fs.existsSync(dirty); i++) await sleep(100);
  ok(!fs.existsSync(dirty), '再次确认后强制删除了有改动的工作树');
  ok(git(repo, 'branch', '--list', 'dirty').includes('dirty'), '强制删除保留未合入分支');
  await setWidth(1280, 900);

  // ---- prune stale records ----
  await clickFilter('全部');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 5`, '强制删除后剩 5 行');
  // BG80-01: a stale record on a detached HEAD whose commit nothing else
  // holds. It is listed but not cleared unless 「先保存提交」 is ticked.
  const lostWT = wtPath('lost');
  git(repo, 'worktree', 'add', '-q', '--detach', lostWT);
  fs.writeFileSync(path.join(lostWT, 'only.txt'), 'only here\n');
  git(lostWT, 'add', '-A');
  git(lostWT, 'commit', '-qm', 'only here');
  const lostHead = git(lostWT, 'rev-parse', 'HEAD');
  fs.rmSync(lostWT, { recursive: true, force: true });
  await ev(`document.querySelector('.wt-toolbar .icon-btn[aria-label="刷新工作树列表"]').click()`);
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 6`, '刷新后多出 lost 行');
  // Refresh keeps the previous rows while loading. Wait for the new lost row
  // and an enabled prune action before sampling its count.
  await until(`document.querySelector('.wt-table tbody tr[data-path=${JSON.stringify(lostWT)}]') && document.querySelector('.wt-summary').textContent !== '正在读取…' && ![...document.querySelectorAll('.wt-toolbar .btn')].find((b) => b.textContent.startsWith('清理失效记录')).disabled`, '失效列表响应完成并允许清理');
  const pruneBtn = await ev(`[...document.querySelectorAll('.wt-toolbar .btn')].find((b) => b.textContent.startsWith('清理失效记录')).textContent`);
  ok(pruneBtn.includes('清理失效记录（2）'), '清理失效记录按钮显示 2 个');
  const registered = (p) => git(repo, 'worktree', 'list', '--porcelain').split('\n').includes('worktree ' + p);
  const openPrune = async () => {
    await ev(`[...document.querySelectorAll('.wt-toolbar .btn')].find((b) => b.textContent.startsWith('清理失效记录')).click()`);
    await until(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('清理失效记录？'))`, '清理确认框');
  };
  const pruneDialog = `[...document.querySelectorAll('.dialog')].find((d) => d.textContent.includes('清理失效记录？'))`;
  await openPrune();
  const listed = await ev(`[...${pruneDialog}.querySelectorAll('.wt-prune-list li')].map((li) => ({ p: li.dataset.path, warn: !!li.querySelector('input[type=checkbox]') }))`);
  ok(listed.length === 2 && listed.find((x) => x.p === stale && !x.warn) && listed.find((x) => x.p === lostWT && x.warn), '确认框列出 2 个失效记录，lost 带「提交会丢失」提示和保存勾选');
  ok(await ev(`${pruneDialog}.querySelector('footer .danger').textContent`) === '清理 1 个', '默认只清理有引用的那 1 个');
  await shot(page, '04a-1280-prune-confirm');
  // Between confirmation and execution another record goes stale; it was
  // never shown, so it must stay.
  const late = addWT('late');
  fs.rmSync(late, { recursive: true, force: true });
  await ev(`${pruneDialog}.querySelector('footer .danger').click()`);
  for (let i = 0; i < 100 && registered(stale); i++) await sleep(100);
  ok(!registered(stale), '确认过的失效记录已清理');
  ok(registered(lostWT) && registered(late), '没勾保存的 lost 和确认后才失效的 late 都没被清理');
  // The old list also has 6 rows (stale instead of late) and its 清理 button
  // is disabled while the list is read again: wait for the new list itself.
  await until(`(() => { const p = [...document.querySelectorAll('.wt-table tbody tr')].map((tr) => tr.dataset.path);
    const btn = [...document.querySelectorAll('.wt-toolbar .btn')].find((b) => b.textContent.startsWith('清理失效记录'));
    return p.length === 6 && p.includes(${JSON.stringify(late)}) && !p.includes(${JSON.stringify(stale)}) && !btn.disabled; })()`, '清理后列表剩 6 行（含 lost、late）');
  await openPrune();
  await ev(`${pruneDialog}.querySelector('.wt-prune-list li[data-path=${JSON.stringify(lostWT)}] input[type=checkbox]').click()`);
  ok(await ev(`${pruneDialog}.querySelector('footer .danger').textContent`) === '清理 2 个', '勾选保存后清理 2 个');
  await ev(`${pruneDialog}.querySelector('footer .danger').click()`);
  for (let i = 0; i < 100 && registered(lostWT); i++) await sleep(100);
  ok(!registered(lostWT) && !registered(late), '第二次确认后 lost 和 late 都已清理');
  ok(git(repo, 'for-each-ref', '--contains', lostHead, '--format=%(refname)', 'refs/argo/rescue').startsWith('refs/argo/rescue/lost-'), 'lost 的提交保存在 refs/argo/rescue/lost-…');
  await until(`document.querySelectorAll('.wt-table tbody tr').length === 4`, '清理后列表剩 4 行');
  const after = await rowData();
  ok(!after.some((x) => x.path === stale), '失效行已从列表移除');
  ok(after.some((x) => x.path === unmerged) && after.some((x) => x.path === locked) && after.some((x) => x.path === busy), '未合入、被锁和运行中的工作树仍保留');
  ok(git(repo, 'rev-parse', '--abbrev-ref', 'HEAD') === 'main' && git(repo, 'status', '--porcelain') === '', '主检出没有被改动');
  await shot(page, '04-1280-after-cleanup');


  // ---- v1.43 integration: archive before delete, retry, port release ----
  console.log('删除先归档：失败不删，修好后删除并回收端口段');
  const allow = path.join(base, 'archive-allow');
  await api('PUT', '/api/worktree-setup', {
    repo, copy: [], init: '',
    archive: `test -f '${allow}' || { echo archive-not-ready; exit 5; }`,
    timeoutSeconds: 30,
  });
  const archiveWT = addWT('archive');
  const setupStatus = async (p) => api('GET', '/api/worktree-setup/status?path=' + encodeURIComponent(p));
  const runRes = await fetch(BASE + '/api/worktree-setup/run', { method: 'POST', headers: AUTH, body: JSON.stringify({ path: archiveWT }) });
  ok(runRes.status === 202, 'setup run 返回 202');
  let archStatus;
  for (let i = 0; i < 100; i++) {
    archStatus = await setupStatus(archiveWT);
    if (archStatus.state === 'succeeded' || archStatus.state === 'failed') break;
    await sleep(100);
  }
  ok(archStatus.state === 'succeeded' && archStatus.portRange, `归档工作树已分配端口段 ${archStatus.portRange}`);
  const archRange = archStatus.portRange;

  // Refresh the still-open manager dialog so the new Argo worktree appears.
  await ev(`document.querySelector('.wt-toolbar .icon-btn[title="刷新"]').click()`);
  await until(`[...document.querySelectorAll('.wt-table tbody tr')].some((tr) => tr.dataset.path === ${JSON.stringify(archiveWT)})`, '列表出现归档工作树');
  const archRow = await ev(`(() => { const tr = [...document.querySelectorAll('.wt-table tbody tr')].find((x) => x.dataset.path === ${JSON.stringify(archiveWT)}); return { text: tr.textContent, buttons: [...tr.querySelectorAll('button')].map((b) => b.textContent) }; })()`);
  ok(archRow.text.includes(archRange.replace('-', '–')), `列表显示端口段 ${archRange}`);
  const archEntry = (await api('GET', `/api/worktrees?project=${encodeURIComponent(created.project.id)}`)).worktrees.find((e) => e.path === archiveWT);
  ok(archRow.buttons.includes(archEntry.occupantsUnknown ? '强制删除…' : '删除'), '归档工作树按实际占用提供删除或显式复核');
  // A failed initialisation is visible and can be retried from the manager.
  const failedWT = addWT('failedinit');
  await api('PUT', '/api/worktree-setup', {
    repo, copy: [], init: 'echo broken; exit 7',
    archive: `test -f '${allow}' || { echo archive-not-ready; exit 5; }`, timeoutSeconds: 30,
  });
  await fetch(BASE + '/api/worktree-setup/run', { method: 'POST', headers: AUTH, body: JSON.stringify({ path: failedWT }) });
  let failedStatus;
  for (let i = 0; i < 100; i++) {
    failedStatus = await setupStatus(failedWT);
    if (failedStatus.state === 'failed') break;
    await sleep(100);
  }
  ok(failedStatus.state === 'failed', '失败的工作树初始化已记录');
  await ev(`document.querySelector('.wt-toolbar .icon-btn[title="刷新"]').click()`);
  await until(`[...document.querySelectorAll('.wt-table tbody tr')].some((tr) => tr.dataset.path === ${JSON.stringify(failedWT)} && tr.textContent.includes('初始化失败'))`, '列表显示初始化失败');
  const failedRow = await ev(`(() => { const tr = [...document.querySelectorAll('.wt-table tbody tr')].find((x) => x.dataset.path === ${JSON.stringify(failedWT)}); return [...tr.querySelectorAll('button')].map((b) => b.textContent); })()`);
  ok(failedRow.includes('重试初始化'), '失败的条目提供「重试初始化」');
  await shot(page, '05b-1280-setup-state');

  await api('PUT', '/api/worktree-setup', {
    repo, copy: [], init: 'sleep 3; echo retried > retried.txt',
    archive: `test -f '${allow}' || { echo archive-not-ready; exit 5; }`, timeoutSeconds: 30,
  });
  statusHits = 0;
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/worktree-setup/status*', requestStage: 'Request' }] });
  await ev(`[...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(failedWT)}).querySelector('.wt-retry').click()`);
  for (let i = 0; i < 50 && statusHits < 1; i++) await sleep(100);
  ok(statusHits >= 1, '重试初始化开始轮询状态');
  await ev(`document.querySelector('.dialog.wt-dialog .dlg-close').click()`);
  await until(`!document.querySelector('.dialog.wt-dialog')`, '重试轮询期间关闭管理弹层');
  await sleep(300);
  const afterClose = statusHits;
  await sleep(2000);
  ok(statusHits === afterClose, `关闭后没有再发初始化状态轮询（${afterClose} -> ${statusHits}）`);
  await page.send('Fetch.disable');
  for (let i = 0; i < 150; i++) {
    const st = await setupStatus(failedWT);
    if (st.state === 'succeeded') break;
    await sleep(100);
  }
  ok((await setupStatus(failedWT)).state === 'succeeded', '从列表重试初始化成功');
  // The F7 scenario closed the manager; reopen it for the archive-delete flow.
  await ev(`import('/js/worktrees.js').then((m) => { m.openWorktrees(); })`);
  await until(`document.querySelector('.dialog.wt-dialog .wt-table tbody tr')`, '重新打开管理工作树');
  await until(`[...document.querySelectorAll('.wt-table tbody tr')].some((tr) => tr.dataset.path === ${JSON.stringify(archiveWT)})`, '重新打开后归档工作树在列表');


  await ev(`[...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(archiveWT)}).querySelector('button').click()`);
  await until(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('删除前会先运行归档命令'))`, '删除确认写明会先跑归档命令');
  ok(true, '删除确认写明会先运行归档命令');
  await ev(`[...document.querySelectorAll('.dialog')].at(-1).querySelector('footer .danger').click()`);
  await until(`document.querySelector('.wt-archive-item')`, '归档失败弹层', 20000);
  const archiveText = await ev(`document.querySelector('.wt-archive-item').closest('.dialog').textContent`);
  ok(archiveText.includes('archive-not-ready') && archiveText.includes('退出码：5') && archiveText.includes('失败命令'), '弹层显示失败命令、退出码和日志尾部');
  await setWidth(1280, 900);
  await shot(page, '05-1280-archive-failure');
  await setWidth(900, 820);
  await shot(page, '06-900-archive-failure');
  ok(fs.existsSync(archiveWT), '归档失败后工作树仍在');
  const stillThere = await setupStatus(archiveWT);
  ok(stillThere.state === 'succeeded' && stillThere.portRange === archRange, '归档失败后端口段仍保留');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '知道了').click()`);
  await until(`!document.querySelector('.wt-archive-item')`, '关闭归档失败弹层');

  fs.writeFileSync(allow, 'ok\n');
  await setWidth(1280, 900);
  await ev(`[...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(archiveWT)}).querySelector('button').click()`);
  await until(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('删除前会先运行归档命令'))`, '第二次删除确认');
  await ev(`[...document.querySelectorAll('.dialog')].at(-1).querySelector('footer .danger').click()`);
  for (let i = 0; i < 150 && fs.existsSync(archiveWT); i++) await sleep(100);
  ok(!fs.existsSync(archiveWT), '归档成功后删除工作树');
  // The directory goes first; loomd releases the port segment after it (the
  // AfterRemove hook) and only then answers, and the list refreshes on that
  // answer. Read the segment once the row is gone, not as soon as the
  // directory is.
  await until(`[...document.querySelectorAll('.wt-table tbody tr')].every((tr) => tr.dataset.path !== ${JSON.stringify(archiveWT)})`, '列表刷新后移除该行');
  const released = await setupStatus(archiveWT);
  ok(released.state === 'none' && !released.portRange, '删除成功后回收端口段');
  await shot(page, '07-1280-after-archive-delete');

  // ---- processes outside Argo working in a worktree (2026-11-12) ----
  // A CLI typed into another terminal (here: `script` gives it a controlling
  // terminal) and a plain process. Argo's own terminals are already reported
  // as terminals and must not show up as outside occupants.
  console.log('工作树里的其他进程：外部 shell 需要确认，外部 Agent 一律拒绝');
  const outside = addWT('outside');
  const outsideAgent = addWT('outside-agent');
  const outsideClean = addWT('outside-clean');
  const fakeAgentBin = path.join(base, 'bin', 'claude');
  fs.copyFileSync('/bin/sleep', fakeAgentBin);
  fs.chmodSync(fakeAgentBin, 0o755);
  const outsideEnv = { ...env, XDG_STATE_HOME: path.join(base, 'outside-state') };
  fs.mkdirSync(outsideEnv.XDG_STATE_HOME, { mode: 0o700 });
  trackTestEnv(outsideEnv, { root: base });
  const spawnOutside = (dir, cmd, hostEnv = {}) => {
    // detached already creates a session. script is a system PTY helper,
    // deliberately outside the fixture PATH's CLI/tool allowlist.
    const child = spawn('/usr/bin/script', ['-qfc', cmd, '/dev/null'], { cwd: dir, env: { ...outsideEnv, ...hostEnv }, detached: true, stdio: ['ignore', 'ignore', 'inherit'] });
    registerProcess(child, outsideEnv);
    child.unref();
    return child;
  };
  const shells = [spawnOutside(outside, 'exec sleep 300'), spawnOutside(outsideAgent, `exec ${fakeAgentBin} 300`, { TERM_PROGRAM: 'Orca' })];
  const killOutside = async () => {
    const exited = shells.map((child) => child.exitCode !== null || child.signalCode !== null
      ? Promise.resolve() : new Promise((resolve) => child.once('exit', resolve)));
    await stopOwned(recordOwned(outsideEnv), outsideEnv);
    await Promise.all(exited);
  };
  try {
    // The leaf CLI execs a moment after its host starts; wait for the process
    // table to show it before reading the page, instead of sampling a row
    // that was rendered from an earlier scan.
    let agentEntry = null;
    for (let i = 0; i < 100; i++) {
      const listed = await api('GET', `/api/worktrees?project=${encodeURIComponent(created.project.id)}`);
      agentEntry = listed.worktrees.find((x) => x.path === outsideAgent);
      if (agentEntry?.occupants?.some((o) => o.agent)) break;
      await sleep(100);
    }
    ok(agentEntry?.occupants?.some((o) => o.agent), '进程表里出现外部 Agent');
    await ev(`document.querySelector('.wt-toolbar .icon-btn[aria-label="刷新工作树列表"]').click()`);
    await until(`[...document.querySelectorAll('.wt-table tbody tr')].some((tr) => tr.dataset.path === ${JSON.stringify(outsideAgent)})`, '刷新后出现外部进程占用的工作树');
    // Watch refreshes can replace the same rows between two reads. Capture one
    // complete DOM observation containing both native processes and the Argo
    // terminal, then assert every original badge/action contract on that value.
    const observed = await until(`(() => {
      const row = (p) => {
        const tr = [...document.querySelectorAll('.wt-table tbody tr')].find((x) => x.dataset.path === p);
        return tr ? { badge: tr.querySelector('.wt-badge')?.textContent || '', text: tr.textContent, occupants: [...tr.querySelectorAll('.wt-occupant')].map((o) => o.textContent), unknown: !!tr.querySelector('.wt-occupants-unknown'), action: tr.querySelector('td.wt-actions button')?.textContent || tr.querySelector('td.wt-actions')?.textContent || '' } : null;
      };
      const shell = row(${JSON.stringify(outside)}), agent = row(${JSON.stringify(outsideAgent)}), busy = row(${JSON.stringify(busy)});
      return document.querySelector('.wt-summary').textContent !== '正在读取…' && shell?.occupants.some((s) => s.startsWith('sleep · pid ')) && agent?.occupants.some((s) => s.startsWith('claude · pid ')) && busy ? { shell, agent, busy } : null;
    })()`, '同一已完成列表显示 shell、Agent 和 Argo 终端');
    fs.writeFileSync(path.join(SHOTS, 'observed-occupants.json'), JSON.stringify(observed, null, 2));
    const shellRow = observed.shell;
    ok(shellRow.badge === '有进程占用' && shellRow.occupants.some((t) => /^sleep · pid \d+/.test(t)), `只有进程占用时标为「有进程占用」并列出 sleep（${shellRow.occupants.join(' | ')}）`);
    ok(shellRow.action.includes('强制删除'), '只有进程占用的工作树删除需要复核确认');
    const agentRow = observed.agent;
    ok(agentRow.badge === '运行中' && agentRow.occupants.some((t) => /^claude · pid \d+/.test(t)), `外部 Agent 让工作树标为「运行中」并列出 claude（${agentRow.occupants.join(' | ')}）`);
    ok(agentRow.action.includes('先停止运行'), '外部 Agent 在工作树里时没有删除按钮，提示先停止');
    ok(agentRow.occupants.some((t) => t.includes('Orca 终端') && /空闲|刚刚活动/.test(t)), '占用者显示 CLI、pid、宿主与空闲时长');
    const busyRow = observed.busy;
    ok(busyRow.badge === '运行中' && busyRow.occupants.length === 0, 'Argo 自己的终端进程不算外部占用');

    // The API refuses a forced delete of a live external Agent and names it.
    ok(agentEntry.running === true && agentEntry.occupants.length === 1 && agentEntry.occupants[0].agent === true, 'API 条目带 running 与 agent 占用者');
    const agentPID = agentEntry.occupants[0].pid;
    const forced = await fetch(BASE + `/api/projects/${created.project.id}/worktrees/remove`, {
      method: 'POST', headers: AUTH, body: JSON.stringify({ path: outsideAgent, force: true, fingerprint: agentEntry.fingerprint, ignoreOccupants: true }),
    });
    const forcedBody = await forced.json();
    ok(forced.status === 409 && /claude/.test(forcedBody.error) && forcedBody.error.includes(String(agentPID)), `强制删除外部 Agent 返回 409 并点名（${forced.status} ${forcedBody.error}）`);
    ok(fs.existsSync(outsideAgent), '被拒绝后外部 Agent 的工作树还在');

    // Light and dark appearances of the same list.
    const appearance = await ev(`document.documentElement.dataset.theme`);
    for (const mode of ['light', 'dark']) {
      await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(mode)}; applyAppearance(); })`);
      await sleep(200);
      await shot(page, `09-1280-occupants-${mode}`);
    }
    await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(appearance)}; applyAppearance(); })`);

    // The safe batch excludes both occupied rows, including when another
    // clean row (failedinit, retried above) remains from the earlier steps.
    const outsideEntries = (await api('GET', `/api/worktrees?project=${encodeURIComponent(created.project.id)}`)).worktrees;
    fs.writeFileSync(path.join(SHOTS, 'outside-worktrees.json'), JSON.stringify(outsideEntries, null, 2));
    const batchRows = outsideEntries.filter((e) => e.safe);
    const cleanEntry = outsideEntries.find((e) => e.path === outsideClean);
    ok(batchRows.every((e) => !e.occupantsUnknown && !e.occupants?.length) && !batchRows.some((e) => [outside, outsideAgent].includes(e.path)), '安全批量集合排除实际 unknown、普通进程和 Agent');
    if (batchRows.length) {
      await ev(`[...document.querySelectorAll('.wt-toolbar .btn')].find((b) => b.textContent.startsWith('删除可安全删除的')).click()`);
      await until(`[...document.querySelectorAll('.dialog footer button')].some((b) => b.textContent === '删除 ${batchRows.length} 个')`, '批量清理只确认实际安全的行');
      await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '删除 ${batchRows.length} 个').click()`);
      await until(`document.querySelector('.wt-summary').textContent !== '正在读取…' && !document.querySelector('.dialog.wt-review-dialog')`, '安全批量删除完成');
    } else ok(await ev(`document.querySelector('.wt-toolbar .btn.primary').disabled`), '没有可确认安全条目时批量删除禁用');
    if (!cleanEntry.safe) {
      ok(cleanEntry.occupantsUnknown && fs.existsSync(outsideClean), '没有已知占用者的 unknown 工作树仍保留');
      await reviewRemove(outsideClean);
    }
    for (let i = 0; i < 100 && fs.existsSync(outsideClean); i++) await sleep(100);
    ok(!fs.existsSync(outsideClean) && fs.existsSync(outside) && fs.existsSync(outsideAgent), '安全删除或显式复核只处理指定树，保留普通进程和 Agent');
    await until(`document.querySelector('.wt-summary').textContent !== '正在读取…' && ![...document.querySelectorAll('.wt-table tbody tr')].some((tr) => tr.dataset.path === ${JSON.stringify(outsideClean)})`, '批量删除后列表读取结束');

    // The forced confirmation names the processes and deletes only after it.
    const shellEntry = outsideEntries.find((e) => e.path === outside);
    const unconfirmed = await fetch(BASE + `/api/projects/${created.project.id}/worktrees/remove`, {
      method: 'POST', headers: AUTH, body: JSON.stringify({ path: outside, force: true, fingerprint: shellEntry.fingerprint }),
    });
    ok(unconfirmed.status === 409 && fs.existsSync(outside), '普通占用仅 force 仍拒绝，必须显式确认占用');
    // Capture the row's actual occupied entry and click it in the same turn;
    // an earlier count/path match may belong to a preceding loading render.
    await until(`(() => {
      const tr = [...document.querySelectorAll('.wt-table tbody tr')].find((tr) => tr.dataset.path === ${JSON.stringify(outside)});
      if (document.querySelector('.wt-summary').textContent === '正在读取…' || ![...tr?.querySelectorAll('.wt-occupant') || []].some((o) => o.textContent.startsWith('sleep · pid '))) return false;
      tr.querySelector('td.wt-actions button').click(); return true;
    })()`, '从显示普通进程的行发起显式复核');
    await until(`document.querySelector('.wt-confirm')`, '进程占用的复核确认框');
    const confirmText = await ev(`document.querySelector('.wt-confirm').textContent`);
    ok(confirmText.includes('工作树里的进程') && /sleep · pid \d+/.test(confirmText), '确认框列出工作树里的进程');
    await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '强制删除').click()`);
    for (let i = 0; i < 100 && fs.existsSync(outside); i++) await sleep(100);
    ok(!fs.existsSync(outside), '确认后删除了只有进程占用的工作树');
    ok(fs.existsSync(outsideAgent), '外部 Agent 的工作树仍保留');
    // The review dialog closes only after the server answers and the list is
    // re-read; the next section presses keys on the manager itself.
    await until(`!document.querySelector('.dialog .wt-confirm')`, '进程占用的复核确认框关闭');
  } finally {
    await killOutside();
  }

  // int44: the manager's own controls steer the list; changing them by
  // keyboard (trusted events) and pressing Esc closes it without 「放弃已填的内容？」.
  const rawKey = async (k, vk) => {
    for (const type of ['rawKeyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, key: k, code: k, windowsVirtualKeyCode: vk });
    await sleep(80);
  };
  const sortBefore = await ev(`(() => { const s = document.querySelector('#wt-sort'); s.focus(); return s.value; })()`);
  await rawKey('ArrowDown', 40);
  await ev(`document.querySelector('#wt-delete-branch').focus()`);
  await key(' ');
  ok(await ev(`document.querySelector('#wt-sort').value`) !== sortBefore && await ev(`document.querySelector('#wt-delete-branch').checked`), '用键盘改了排序并勾上「同时删除已合入的分支」');
  await rawKey('Escape', 27);
  await until(`!document.querySelector('.dialog')`, '改过排序和勾选后 Esc 直接关掉管理工作树，不问放弃', 5000);
  ok(true, '改过排序和勾选后 Esc 直接关掉管理工作树，不问放弃');

  // ---- FT139-01: the commit saved while clearing `lost` ----
  await ev(`import('/js/worktrees.js').then((m) => { m.openWorktrees(); })`);
  await until(`document.querySelector('.wt-filter[data-filter="rescued"]')`, '重新打开管理工作树');
  await ev(`document.querySelector('.wt-filter[data-filter="rescued"]').click()`);
  await until(`document.querySelectorAll('.wt-table tr.wt-rescued').length === 1`, '「已保存的提交」列出 lost 的提交');
  const rescueRow = `document.querySelector('.wt-table tr.wt-rescued')`;
  const rescueRef = await ev(`${rescueRow}.dataset.ref`);
  ok(rescueRef.startsWith('refs/argo/rescue/lost-') && (await ev(`${rescueRow}.textContent`)).includes('only here'), `行内是 ref 和提交标题（${rescueRef}）`);
  await shot(page, '08-1280-rescued');
  await ev(`[...${rescueRow}.querySelectorAll('button')].find((b) => b.textContent === '新建 worktree…').click()`);
  await until(`document.getElementById('wt-rescue-branch')?.value === 'lost'`, '新建对话框的分支名默认去掉 -<sha>');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '新建').click()`);
  const rebuilt = path.join(path.dirname(repo), path.basename(repo) + '-worktrees', 'lost');
  // git creates the directory before checkout has finished. The dialog
  // closes after the actual request answers; its list refresh is observable.
  await until(`!document.getElementById('wt-rescue-branch') && document.querySelector('.wt-summary').textContent !== '正在读取…'`, '重建请求完成并刷新列表');
  fs.writeFileSync(path.join(SHOTS, 'rescued-checkout.json'), JSON.stringify({
    expectedPath: rebuilt,
    worktrees: git(repo, 'worktree', 'list', '--porcelain'),
    dialogs: await ev(`[...document.querySelectorAll('.dialog')].map((d) => d.textContent)`),
  }, null, 2));
  ok(fs.existsSync(rebuilt) && git(rebuilt, 'rev-parse', 'HEAD') === lostHead && git(rebuilt, 'rev-parse', '--abbrev-ref', 'HEAD') === 'lost', '从保存的提交新建了 worktree，分支 lost 指向那个提交');
  // The ref moves after the row was read: the delete names the commit the
  // row showed and is refused; after a refresh it goes through.
  await until(`document.querySelectorAll('.wt-table tr.wt-rescued').length === 1`, '刷新后保存的提交还在（新建不删除它）');
  git(repo, 'update-ref', rescueRef, git(repo, 'rev-parse', 'main'));
  await ev(`[...document.querySelector('.wt-table tr.wt-rescued').querySelectorAll('button')].find((b) => b.textContent === '删除…').click()`);
  await until(`[...document.querySelectorAll('.dialog footer button')].some((b) => b.textContent === '删除')`, '删除确认框');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '删除').click()`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('删除失败'))`, 'ref 变了：删除被拒绝');
  ok(git(repo, 'for-each-ref', '--format=%(refname)', rescueRef) === rescueRef, '被拒绝后 ref 还在');
  const loaded = `document.querySelector('.wt-summary').textContent !== '正在读取…'`;
  await until(loaded, '拒绝后的重新读取结束');
  git(repo, 'update-ref', rescueRef, lostHead);
  await ev(`document.querySelector('.wt-toolbar .icon-btn[aria-label="刷新工作树列表"]').click()`);
  await until(loaded, '刷新结束');
  await until(`document.querySelector('.wt-table tr.wt-rescued')?.textContent.includes(${JSON.stringify(lostHead.slice(0, 9))})`, '刷新后行内是 ref 现在指向的提交');
  await ev(`[...document.querySelector('.wt-table tr.wt-rescued').querySelectorAll('button')].find((b) => b.textContent === '删除…').click()`);
  await until(`[...document.querySelectorAll('.dialog footer button')].some((b) => b.textContent === '删除')`, '再次删除确认框');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '删除').click()`);
  await until(`!document.querySelector('.wt-table tr.wt-rescued')`, '删除后列表为空');
  ok(git(repo, 'for-each-ref', '--format=%(refname)', 'refs/argo/rescue/') === '', 'ref 已删除');

  ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
  console.log('\n全部通过。截图：' + SHOTS);
} finally {
  fs.writeFileSync(path.join(SHOTS, 'remove-requests.json'), JSON.stringify(removeRequests, null, 2));
  if (chrome) await chrome.close();
  const owned = recordOwned(env);
  if (served) run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
