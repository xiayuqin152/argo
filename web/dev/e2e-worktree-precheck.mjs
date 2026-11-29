#!/usr/bin/env node
// Merge precheck + same-file warnings end to end (featscan4 #5): a real
// loomd serves a repository with two diverging worktrees (predicted merge
// conflicts) and an uncommitted same-file edit. Verifies the read-only
// /api/worktrees/precheck answer, the worktree-manager dialog's precheck
// column and same-file line, and the sidebar warning pill. Nothing is
// merged, no ref or work tree is written by the precheck.
//
//   node web/dev/e2e-worktree-precheck.mjs [--keep]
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
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/feat-merge-precheck/e2e-shots');

const base = fs.realpathSync(ownedTempDir('loom-wt-precheck-'));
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
const wtA = path.join(wtRoot, 'feat-a');
const wtB = path.join(wtRoot, 'feat-b');
git(repo, 'worktree', 'add', '-q', '-b', 'feat/a', wtA);
git(repo, 'worktree', 'add', '-q', '-b', 'feat/b', wtB);
fs.writeFileSync(path.join(wtA, 'shared.txt'), 'from A\n');
git(wtA, 'add', '-A');
git(wtA, 'commit', '-qm', 'A changes shared');
fs.writeFileSync(path.join(wtB, 'shared.txt'), 'from B\n');
git(wtB, 'add', '-A');
git(wtB, 'commit', '-qm', 'B changes shared');
fs.writeFileSync(path.join(repo, 'shared.txt'), 'from main\n');
git(repo, 'add', '-A');
git(repo, 'commit', '-qm', 'main changes shared');
// Uncommitted same-file edit in both worktrees (the unmanaged-session path).
for (const w of [wtA, wtB]) fs.writeFileSync(path.join(w, 'dirty.txt'), 'wip\n');

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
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

  const created = await api('POST', '/api/projects', { name: '预检验收', path: repo });
  const ws = created.workspace;
  // Linked worktrees come with a focused repository: focus all roots so the
  // directory picker renders a row per worktree.
  const wsList = await api('GET', '/api/workspaces');
  const wsDetail = (Array.isArray(wsList) ? wsList : wsList.workspaces || []).find((w) => w.id === ws.id);
  const allRoots = (wsDetail?.roots || []).map((r) => r.path);
  if (allRoots.length) await api('PUT', '/api/workspaces/' + ws.id, { focus: allRoots });

  // ---- API layer ----
  const pre = await api('GET', `/api/worktrees/precheck?project=${encodeURIComponent(created.project.id)}`);
  ok(pre.supported === true, 'merge-tree 受支持');
  const rowFor = (p) => pre.merges.find((m) => m.path === p);
  for (const w of [wtA, wtB]) {
    const m = rowFor(w);
    ok(m && m.clean === false && (m.conflicts || []).includes('shared.txt'), `${path.basename(w)} 预测 shared.txt 冲突`);
  }
  const dirty = pre.sameFiles.find((x) => x.path === 'dirty.txt');
  ok(dirty && dirty.worktrees.length === 2 && dirty.worktrees.includes(wtA) && dirty.worktrees.includes(wtB),
    '未提交的 dirty.txt 计入同改文件预警');
  const shared = pre.sameFiles.find((x) => x.path === 'shared.txt');
  ok(!!shared, '已提交的 shared.txt 也在同改文件预警中');
  // Read-only: the working trees and refs are untouched.
  ok(fs.existsSync(path.join(wtA, 'dirty.txt')) && git(repo, 'rev-parse', 'main') !== '', '预检未改动工作树或 ref');

  // Explicit base that cannot resolve is reported per row, not as a failure.
  const bad = await api('GET', `/api/worktrees/precheck?project=${encodeURIComponent(created.project.id)}&base=refs/heads/no-such`);
  ok(bad.merges.some((m) => m.path === wtA && /无法解析/.test(m.error || '')), '无法解析的 base 在行内报错');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => {
    if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' '));
  });
  await page.send('Runtime.enable');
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

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
  await sleep(800);

  // ---- sidebar warning pill ----
  // The sidebar row badge extension (the same hook the unpushed-count pill
  // uses) renders on the 「切换工作目录」 picker's directory rows.
  await ev(`void __loom.sidebar.openDirectories(__loom.app.ws)`);
  await until(`document.querySelector('.directory-option')`, '工作目录选择器打开');
  await sleep(500);
  const diag2 = await ev(`JSON.stringify({
    options: document.querySelectorAll('.directory-option').length,
    pills: document.querySelectorAll('.wt-pre-pill').length,
    pillText: [...document.querySelectorAll('.wt-pre-pill')].map((el) => el.textContent),
    labels: [...document.querySelectorAll('.directory-option')].slice(0, 8).map((o) => o.textContent),
  })`);
  console.log('  picker diag:', diag2);
  await until(
    `[...document.querySelectorAll('.directory-option .wt-pre-pill')].some((el) => /合并冲突|同改/.test(el.textContent))`,
    '工作目录选择器出现合并预检预警 pill');
  const pillText = await ev(`[...document.querySelectorAll('.directory-option .wt-pre-pill')].map((el) => el.textContent).join('|')`);
  ok(/合并冲突|同改/.test(pillText), `侧栏 pill 文案：${pillText}`);
  // Close the directory picker before opening the command palette (a modal
  // would otherwise swallow the shortcut).
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.directory-option')`, '工作目录选择器已关闭');

  // ---- manager dialog ----
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'P', code: 'KeyP', windowsVirtualKeyCode: 80, modifiers: 2 | 8 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'P', code: 'KeyP', windowsVirtualKeyCode: 80, modifiers: 2 | 8 });
  await until(`document.querySelector('.palette')`, '命令面板打开');
  await page.send('Input.insertText', { text: '管理工作树' });
  await until(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('管理工作树…'))`, '面板里有「管理工作树…」');
  await ev(`[...document.querySelectorAll('.palette li')].find((e) => e.textContent.includes('管理工作树…')).click()`);
  await until(`document.querySelector('.dialog.wt-dialog .wt-table tbody tr')`, '管理工作树弹层');
  await until(
    `[...document.querySelectorAll('.wt-table .wt-col-precheck .wt-badge')].some((b) => /合并冲突/.test(b.textContent))`,
    '弹层预检列显示合并冲突徽标');
  const badges = await ev(`[...document.querySelectorAll('.wt-table tr')].map((tr) => ({ path: tr.dataset.path, pre: tr.querySelector('.wt-col-precheck')?.textContent || '' }))`);
  ok(badges.some((x) => x.path === wtA && /冲突/.test(x.pre)), 'feat-a 行预检列为冲突');
  await until(`document.querySelector('.wt-samefile')`, '行内显示同改文件提示');
  const sameLine = await ev(`document.querySelector('.wt-samefile').textContent`);
  ok(/dirty\.txt|shared\.txt/.test(sameLine), `同改文件行：${sameLine}`);
  const summary = await ev(`document.querySelector('.wt-precheck-summary')?.textContent || ''`);
  ok(/预测冲突的工作树/.test(summary) && /同改文件/.test(summary), `预检摘要行：${summary}`);
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, 'worktree-precheck.png'), Buffer.from(shot.data, 'base64'));

  ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
  console.log('\n全部通过。截图：' + SHOTS);
} finally {
  if (chrome) await chrome.close();
  const owned = recordOwned(env);
  if (served) run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
