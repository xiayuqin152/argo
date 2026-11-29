#!/usr/bin/env node
// Stale-response and event lifecycle for the worktree manager's merge
// precheck (review fixes): out-of-order replies across project switches, a
// late error from the previous project, a response that lands after the
// dialog closed, and a burst of worktrees events coalesced into one reload.
// Controlled delays/errors come from CDP Fetch interception; no real merge,
// ref or work-tree write happens.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { ownedTempDir } from './test-resources.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const KEEP = argv.includes('--keep');
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/review_merge_db/shots');

const base = fs.realpathSync(ownedTempDir('loom-wt-race-'));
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
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};

function makeRepo(root, name, conflicting) {
  const repo = path.join(root, name);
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
  const wts = path.join(root, name + '-wts');
  if (conflicting) {
    const a = path.join(wts, 'feat-a'), b = path.join(wts, 'feat-b');
    git(repo, 'worktree', 'add', '-q', '-b', 'feat/a', a);
    git(repo, 'worktree', 'add', '-q', '-b', 'feat/b', b);
    fs.writeFileSync(path.join(a, 'shared.txt'), 'from A\n'); git(a, 'add', '-A'); git(a, 'commit', '-qm', 'A');
    fs.writeFileSync(path.join(b, 'shared.txt'), 'from B\n'); git(b, 'add', '-A'); git(b, 'commit', '-qm', 'B');
    fs.writeFileSync(path.join(repo, 'shared.txt'), 'from main\n'); git(repo, 'add', '-A'); git(repo, 'commit', '-qm', 'main');
    return { repo, wts: [a, b] };
  }
  const wt = path.join(wts, 'feat-clean');
  git(repo, 'worktree', 'add', '-q', '-b', 'feat/clean', wt);
  fs.writeFileSync(path.join(wt, 'only-here.txt'), 'clean\n'); git(wt, 'add', '-A'); git(wt, 'commit', '-qm', 'clean');
  return { repo, wt };
}

let chrome = null, served = false;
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

  const A = makeRepo(base, 'repo-a', true);   // two worktrees, predicted conflicts
  const B = makeRepo(base, 'repo-b', false);  // one clean worktree
  const createdA = await api('POST', '/api/projects', { name: '冲突项目', path: A.repo });
  const createdB = await api('POST', '/api/projects', { name: '干净项目', path: B.repo });
  const projA = createdA.project;
  const projB = createdB.project;
  const wsB = createdB.workspace;
  // Focus every root of B's workspace so the sidebar directory picker renders
  // its linked worktrees (the F3 sidebar consumer).
  const wsList = await api('GET', '/api/workspaces');
  const wsArr = Array.isArray(wsList) ? wsList : wsList.workspaces || [];
  const wsBDetail = wsArr.find((w) => w.id === wsB.id);
  const wsBRoots = (wsBDetail?.roots || []).map((r) => r.path);
  if (wsBRoots.length) await api('PUT', '/api/workspaces/' + wsB.id, { focus: wsBRoots });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => {
    if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' '));
  });
  await page.send('Runtime.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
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

  // Per-project interception config, mutated between scenarios. precheckHits
  // is counted per project because the sidebar listens to the same
  // worktrees-changed bus event and fires its own precheck for the workspace's
  // project; the dialog's coalescing is judged on its own project only.
  const ctl = {
    delayMs: {}, precheckDelayMs: {}, failPrecheck: {}, failListAt: {},
    injectPrecheckWarnings: {}, injectList: {}, precheckHits: {}, listHits: {},
  };
  const projectOf = (url) => new URL(url, 'http://x').searchParams.get('project') || '';
  page.on('Fetch.requestPaused', (p) => {
    (async () => {
      const url = p.request.url;
      const isPrecheck = url.includes('/api/worktrees/precheck');
      const isList = url.includes('/api/worktrees?');
      const proj = projectOf(url);
      if (isPrecheck) ctl.precheckHits[proj] = (ctl.precheckHits[proj] || 0) + 1;
      if (isList) ctl.listHits[proj] = (ctl.listHits[proj] || 0) + 1;
      const failThisList = isList && ctl.failListAt[proj] === ctl.listHits[proj];
      const delay = isPrecheck
        ? (ctl.precheckDelayMs[proj] ?? ctl.delayMs[proj] ?? 0)
        : (ctl.delayMs[proj] || 0);
      await sleep(delay);
      if (isPrecheck && ctl.injectPrecheckWarnings[proj]) {
        const body = {
          supported: true, merges: [], sameFiles: [],
          warnings: [ctl.injectPrecheckWarnings[proj]],
        };
        await page.send('Fetch.fulfillRequest', {
          requestId: p.requestId, responseCode: 200,
          responseHeaders: [{ name: 'Content-Type', value: 'application/json' }],
          body: Buffer.from(JSON.stringify(body)).toString('base64'),
        });
        return;
      }
      if (isPrecheck && ctl.failPrecheck[proj]) {
        await page.send('Fetch.fulfillRequest', {
          requestId: p.requestId, responseCode: 500,
          responseHeaders: [{ name: 'Content-Type', value: 'application/json' }],
          body: Buffer.from(JSON.stringify({ error: '注入的预检失败' })).toString('base64'),
        });
        return;
      }
      if (failThisList) {
        await page.send('Fetch.fulfillRequest', {
          requestId: p.requestId, responseCode: 500,
          responseHeaders: [{ name: 'Content-Type', value: 'application/json' }],
          body: Buffer.from(JSON.stringify({ error: '注入的后台刷新失败' })).toString('base64'),
        });
        return;
      }
      if (isList && ctl.injectList[proj]) {
        await page.send('Fetch.fulfillRequest', {
          requestId: p.requestId, responseCode: 200,
          responseHeaders: [{ name: 'Content-Type', value: 'application/json' }],
          body: Buffer.from(JSON.stringify(ctl.injectList[proj])).toString('base64'),
        });
        return;
      }
      await page.send('Fetch.continueRequest', { requestId: p.requestId });
    })().catch(() => {}); // an aborted (superseded/closed) request is expected
  });
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/worktrees*', requestStage: 'Request' }] });

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await sleep(500);

  const openDialog = async () => {
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'P', code: 'KeyP', windowsVirtualKeyCode: 80, modifiers: 2 | 8 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'P', code: 'KeyP', windowsVirtualKeyCode: 80, modifiers: 2 | 8 });
    await until(`document.querySelector('.palette')`, '命令面板打开');
    await page.send('Input.insertText', { text: '管理工作树' });
    await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('管理工作树…'))`, '面板里有管理工作树');
    await ev(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('管理工作树…')).click()`);
    await until(`document.querySelector('.dialog.wt-dialog .wt-table tbody tr')`, '管理工作树弹层');
  };
  const closeDialog = async () => {
    await ev(`document.querySelector('.dialog.wt-dialog .dlg-close').click()`);
    await until(`!document.querySelector('.dialog.wt-dialog')`, '弹层关闭');
  };
  const switchProject = async (id) => {
    await ev(`(() => { const s = document.getElementById('wt-project'); s.value = ${JSON.stringify(id)}; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  };
  const summary = () => ev(`document.querySelector('.wt-precheck-summary')?.textContent || ''`);
  const selectedProject = () => ev(`document.getElementById('wt-project').value`);
  const warningText = () => ev(`document.querySelector('.wt-precheck-warning')?.textContent || ''`);
  const warningTitle = () => ev(`document.querySelector('.wt-precheck-warning')?.title || ''`);
  const rowPaths = () => ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].map((tr) => tr.dataset.path)`);
  const waitCount = async (fn, msg, timeout = 10000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) { if (fn()) return true; await sleep(50); }
    throw new Error('等待超时：' + msg);
  };
  // --only=<base|f2|f5|f1|f3> narrows a mutation run to the scenario it binds;
  // the default (no flag) runs the whole regression.
  const ONLY = (argv.find((a) => a.startsWith('--only=')) || '').slice(7);
  const scenario = (name, fn) => (!ONLY || ONLY === name ? fn() : Promise.resolve());

  await scenario('base', async () => {
  // ---- scenario 1: slow project A replies after fast project B is shown ----
  ctl.delayMs = { [projA.id]: 900, [projB.id]: 30 };
  await openDialog();
  // Start A's slow round first, then switch to B while A is still in flight:
  // A's late reply must be dropped by the generation guard, never overwrite B.
  await switchProject(projA.id);
  await sleep(150); // make sure A's slow request is now in flight
  await switchProject(projB.id);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 0 个')`, '干净项目 B 的预检渲染');
  await sleep(1100); // let project A's slow (conflicting) round return
  ok((await selectedProject()) === projB.id, '慢项目 A 回来后选中项仍是 B');
  const s1 = await summary();
  ok(s1.includes('预测冲突的工作树 0 个'), `A 的冲突结果未覆盖 B：${s1}`);
  ok(!/读取失败/.test(s1), '正常乱序没有留下错误状态');
  const bOnly = await ev(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].every((tr) => tr.dataset.path.includes('repo-b'))`);
  ok(bOnly, '主列表未被慢项目 A 的工作树行覆盖（代次防护）');
  await closeDialog();

  // ---- scenario 2: project A's precheck errors late, after B is shown ----
  ctl.delayMs = { [projA.id]: 900, [projB.id]: 30 };
  ctl.failPrecheck = { [projA.id]: true };
  await openDialog();
  await switchProject(projA.id);
  await sleep(150); // A's failing precheck is now in flight
  await switchProject(projB.id);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 0 个')`, 'B 正常渲染');
  await sleep(1100); // A's injected 500 lands late
  const s2 = await summary();
  ok(!/读取失败/.test(s2), `旧项目 A 的迟到错误未污染 B：${s2}`);
  ok(s2.includes('同改文件'), 'B 的预检摘要仍在');
  await closeDialog();
  ctl.failPrecheck = {};

  // ---- scenario 3: close while the first project is still in flight ----
  ctl.delayMs = { [projA.id]: 900, [projB.id]: 30 };
  await openDialog();
  await closeDialog();
  await sleep(1200); // the slow round returns/aborts after dismiss
  const stillClosed = await ev(`!document.querySelector('.dialog.wt-dialog')`);
  ok(stillClosed, '迟到响应没有重新打开或改写已关闭弹层');

  // ---- scenario 4: a burst of worktrees events merges into one reload ----
  ctl.delayMs = { [projA.id]: 0, [projB.id]: 0 };
  await openDialog();
  await switchProject(projB.id);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突')`, 'B 就绪');
  // Count the list and its follow-up precheck across a deliberately slow list.
  ctl.delayMs[projB.id] = 700;
  ctl.precheckHits = {};
  ctl.listHits = {};
  await ev(`for (let i = 0; i < 10; i++) __loom.bus.emit('worktrees-changed')`);
  // The burst coalesces into one background reload (there is no
  // pointer/keyboard activity here, so the quiet window passes). The list
  // request fires once per reload, so it is the clean coalescing sentinel.
  let burstListHits = 0;
  for (let i = 0; i < 30; i++) {
    burstListHits = ctl.listHits[projB.id] || 0;
    if (burstListHits >= 1) break;
    await sleep(100);
  }
  // A request-stage list hit precedes its response and the chained precheck.
  await waitCount(() => (ctl.precheckHits[projB.id] || 0) >= 1, '合批列表返回后发起预检');
  await sleep(400);
  burstListHits = ctl.listHits[projB.id] || 0;
  ok(burstListHits === 1, `10 个事件合批为 1 次列表刷新（实际 ${burstListHits}）`);
  const burstHits = ctl.precheckHits[projB.id] || 0;
  ok(burstHits === 1, `10 个事件为弹层当前项目合批为 1 次预检请求（实际 ${burstHits}）`);

  // ---- light/dark screenshots of the precheck column ----
  await ev(`document.documentElement.setAttribute('data-theme', 'light')`);
  await sleep(200);
  const light = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, 'worktree-precheck-race-light.png'), Buffer.from(light.data, 'base64'));
  await ev(`document.documentElement.setAttribute('data-theme', 'dark')`);
  await sleep(200);
  const dark = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, 'worktree-precheck-race-dark.png'), Buffer.from(dark.data, 'base64'));
  await closeDialog();

  });

  await scenario('f2', async () => {
  // ---- F2: a project switch clears the old project's committed precheck ----
  ctl.delayMs = {}; ctl.precheckDelayMs = {}; ctl.failPrecheck = {}; ctl.failListAt = {}; ctl.injectList = {}; ctl.injectPrecheckWarnings = {};
  await openDialog();
  await switchProject(projA.id);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 2 个')`, 'A 的冲突摘要已提交');
  ctl.precheckDelayMs = { [projB.id]: 900 };
  await switchProject(projB.id);
  await until(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].some((tr) => tr.dataset.path.includes('repo-b'))`, 'B 主列表先可见');
  const mid = await summary();
  ok(!/预测冲突的工作树 [1-9]/.test(mid) && !/读取失败/.test(mid), `B 列表可见时未显示 A 的摘要：${mid}`);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 0 个')`, 'B 预检后到并显示 0');
  ctl.precheckDelayMs = {}; ctl.failPrecheck = { [projA.id]: true };
  await switchProject(projA.id);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('合并预检读取失败')`, 'A 的预检错误已提交');
  ctl.failPrecheck = {}; ctl.precheckDelayMs = { [projB.id]: 900 };
  await switchProject(projB.id);
  await until(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].some((tr) => tr.dataset.path.includes('repo-b'))`, 'B 主列表再次可见');
  const midErr = await summary();
  ok(!/合并预检读取失败/.test(midErr), `B 列表可见时未显示 A 的预检错误：${midErr}`);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 0 个')`, 'B 预检恢复 0');
  await closeDialog();
  ctl.precheckDelayMs = {};

  });

  await scenario('f5', async () => {
  // ---- F5: a background failure cannot take over a manual refresh ----
  ctl.delayMs = {}; ctl.precheckDelayMs = {}; ctl.failPrecheck = {}; ctl.failListAt = {}; ctl.injectList = {}; ctl.injectPrecheckWarnings = {};
  await openDialog();
  await switchProject(projB.id);
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 0 个')`, 'B 初始就绪');
  await sleep(1200);
  const manualWT = path.join(base, 'repo-b-wts', 'feat-manual');
  const listB = await api('GET', '/api/worktrees?project=' + encodeURIComponent(projB.id));
  const baseB = (listB.worktrees || [])[0] || {};
  ctl.injectList[projB.id] = {
    ...listB,
    worktrees: [...(listB.worktrees || []), {
      path: manualWT, repo: B.repo, repoName: 'repo-b', branch: 'feat/manual',
      head: baseB.head || '', main: false, detached: false, bare: false, locked: false,
      prunable: false, missing: false, merged: false, base: baseB.base || 'main',
      baseCommit: baseB.baseCommit || '', tracked: 1, untracked: 0, changedFiles: ['manual.txt'],
      safe: false, projectIds: [projB.id], projectNames: ['干净项目'], associations: [], keepReasons: [],
    }],
  };
  ctl.delayMs = { [projB.id]: 1200 };
  ctl.precheckDelayMs = { [projB.id]: 100 };
  ctl.listHits[projB.id] = 0;
  ctl.failListAt[projB.id] = 2;
  await ev(`document.querySelector('.wt-toolbar .icon-btn[aria-label="刷新工作树列表"]').click()`);
  await waitCount(() => (ctl.listHits[projB.id] || 0) >= 1, '手动刷新请求已发出');
  await ev(`for (let i = 0; i < 10; i++) __loom.bus.emit('worktrees-changed')`);
  await until(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].some((tr) => tr.dataset.path === ${JSON.stringify(manualWT)})`, '手动刷新先提交新工作树', 8000);
  await sleep(2600); // the background list's injected 500 lands after its 1200 ms delay
  ok((await rowPaths()).includes(manualWT), '后台刷新失败后手动结果仍在');
  ok(!(await ev(`document.querySelector('.wt-dialog .error-text')?.textContent || ''`)).includes('读取失败'), '后台失败没有装成手动失败');
  ok((await ev(`document.querySelector('.wt-summary')?.textContent || ''`)) !== '正在读取…', '手动刷新 loading 已结束');
  ok((ctl.listHits[projB.id] || 0) >= 2, `后台刷新确实发出过（实际 ${ctl.listHits[projB.id] || 0}）`);
  // A second explicit refresh while the first is still slow keeps the newest
  // manual answer; it must not leave an error.
  ctl.delayMs = { [projB.id]: 600 };
  await ev(`document.querySelector('.wt-toolbar .icon-btn[aria-label="刷新工作树列表"]').click()`);
  await sleep(80);
  await ev(`document.querySelector('.wt-toolbar .icon-btn[aria-label="刷新工作树列表"]').click()`);
  await sleep(1000);
  ok((await rowPaths()).includes(manualWT), '第二次显式刷新后新工作树仍在');
  ok(!(await summary()).includes('读取失败'), '第二次显式刷新没有错误');
  await closeDialog();
  ctl.delayMs = {}; ctl.precheckDelayMs = {}; ctl.failListAt = {}; ctl.injectList = {};

  });

  await scenario('f1', async () => {
  // ---- F1: a response during a held row button must not replace the row ----
  ctl.delayMs = {}; ctl.precheckDelayMs = {}; ctl.failPrecheck = {}; ctl.failListAt = {}; ctl.injectList = {}; ctl.injectPrecheckWarnings = {};
  await openDialog();
  await switchProject(projA.id);
  await until(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].some((tr) => tr.dataset.path === ${JSON.stringify(A.wts[0])})`, 'A 行就绪');
  // Wait for the manual precheck to settle too, so the hold scenario only has
  // the background round in flight.
  await until(`(document.querySelector('.wt-precheck-summary')?.textContent || '').includes('预测冲突的工作树 2 个')`, 'A 预检就绪');
  await sleep(500);
  const holdWT = path.join(base, 'repo-a-wts', 'feat-hold');
  const listA = await api('GET', '/api/worktrees?project=' + encodeURIComponent(projA.id));
  const baseA = (listA.worktrees || [])[0] || {};
  ctl.injectList[projA.id] = {
    ...listA,
    worktrees: [...(listA.worktrees || []), {
      path: holdWT, repo: A.repo, repoName: 'repo-a', branch: 'feat/hold',
      head: baseA.head || '', main: false, detached: false, bare: false, locked: false,
      prunable: false, missing: false, merged: false, base: baseA.base || 'main',
      baseCommit: baseA.baseCommit || '', tracked: 1, untracked: 0, changedFiles: ['hold.txt'],
      safe: false, projectIds: [projA.id], projectNames: ['冲突项目'], associations: [], keepReasons: [],
    }],
  };
  const hold = await ev(`(() => {
    const tr = [...document.querySelectorAll('.wt-table tbody tr[data-path]')].find((x) => x.dataset.path === ${JSON.stringify(A.wts[0])});
    const b = tr?.querySelector('.wt-actions button');
    if (!b) return null;
    b.dataset.holdProbe = '1';
    window.__holdClicks = 0;
    b.addEventListener('click', () => { window.__holdClicks++; });
    b.scrollIntoView({ block: 'center' });
    b.focus();
    const r = b.getBoundingClientRect();
    return { x: r.left + r.width / 2, y: r.top + r.height / 2, text: b.textContent };
  })()`);
  ok(!!hold, `找到可操作的按钮：${hold?.text}`);
  ctl.delayMs = { [projA.id]: 900 };
  const beforeHits = ctl.listHits[projA.id] || 0;
  await ev(`for (let i = 0; i < 10; i++) __loom.bus.emit('worktrees-changed')`);
  await waitCount(() => (ctl.listHits[projA.id] || 0) > beforeHits, '后台列表请求已发出');
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: hold.x, y: hold.y, button: 'left', clickCount: 1 });
  await sleep(1100);
  const held = await ev(`({ probe: !!document.querySelector('[data-hold-probe="1"]'), active: document.activeElement?.dataset?.holdProbe === '1', clicks: window.__holdClicks })`);
  ok(held.probe && held.active, `响应到达后按钮和焦点仍在（${JSON.stringify(held)}）`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: hold.x, y: hold.y, button: 'left', clickCount: 1 });
  await until(`document.querySelector('.dialog.wt-review-dialog')`, '按钮动作打开复核框');
  ok((await ev(`window.__holdClicks`)) === 1, 'pointerup 动作恰好一次');
  await sleep(1100);
  ok(await ev(`!!document.querySelector('[data-hold-probe="1"]')`), '嵌套框打开期间表格行没有被重绘');
  await ev(`document.querySelector('.dialog.wt-review-dialog .dlg-close')?.click()`);
  await until(`!document.querySelector('.dialog.wt-review-dialog')`, '复核框关闭');
  await until(`[...document.querySelectorAll('.wt-table tbody tr[data-path]')].some((tr) => tr.dataset.path === ${JSON.stringify(holdWT)})`, '延迟paint在关闭后补上新行', 8000);
  ok(!(await ev(`!!document.querySelector('[data-hold-probe="1"]')`)), '补画后旧行按钮已替换');
  await closeDialog();
  ctl.delayMs = {};

  });

  await scenario('f3', async () => {
  // ---- F3: the dialog and sidebar consume precheck.warnings ----
  ctl.delayMs = {}; ctl.precheckDelayMs = {}; ctl.failPrecheck = {}; ctl.failListAt = {};
  ctl.injectPrecheckWarnings = {
    [projB.id]: `工作树 ${B.wt} 的分支改动未计入同改预警，只剩未提交改动（git diff 失败）：injected`,
  };
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)}, ${JSON.stringify('root:' + B.repo)})`);
  await sleep(500);
  await openDialog();
  await switchProject(projB.id);
  await until(`(document.querySelector('.wt-precheck-warning')?.textContent || '').includes('预检不完整 1 项')`, '弹层显示预检不完整提示');
  ok((await warningTitle()).includes('injected'), '弹层 warning 详情可见');
  await closeDialog();
  for (let i = 0; i < 3; i++) { await ev(`__loom.bus.emit('worktrees-changed')`); await sleep(500); }
  await ev(`void __loom.sidebar.openDirectories(__loom.app.ws)`);
  await until(`document.querySelector('.directory-option')`, '目录选择器打开');
  await until(`[...document.querySelectorAll('.wt-pre-pill')].some((el) => el.textContent.includes('预检不完整'))`, '侧栏显示预检不完整 pill');
  ok(true, '侧栏消费 precheck.warnings');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.directory-option')`, '目录选择器关闭');
  ctl.injectPrecheckWarnings = {};
  });

  await page.send('Fetch.disable');
  ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
  console.log('\n全部通过。截图：' + SHOTS);
} finally {
  if (chrome) await chrome.close();
  const owned = recordOwned(env);
  if (served) run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
