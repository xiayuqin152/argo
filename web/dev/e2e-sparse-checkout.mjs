#!/usr/bin/env node
// Sparse checkout directory presets end to end against a real private loomd
// on Chromium (2026-11). A throwaway repository with src/ and docs/ gets a
// preset through the real worktree settings dialog; a task created from the
// new-task dialog with that preset is a partial checkout on disk, the
// workspace row and the worktree manager name its directory set, and opening a
// file outside it says 「文件未检出」 rather than 「文件已不存在」. A second task
// uses a temporary directory set typed in the same dialog. No real user
// directory is read or changed.
//
//   node web/dev/e2e-sparse-checkout.mjs [--engine chromium|webkit|both] [--loomd FILE] [--shots DIR]
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt, loomdBinary, shotsDir, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/feat-sparse-checkout-presets/e2e');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-sparse-'));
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

const repo = path.join(base, 'repo');
for (const d of ['src', 'docs']) fs.mkdirSync(path.join(repo, d), { recursive: true });
fs.writeFileSync(path.join(repo, 'src', 'main.go'), 'package main\n');
fs.writeFileSync(path.join(repo, 'docs', 'readme.md'), '# readme\n');
git(repo, 'init', '-q', '-b', 'main');
git(repo, 'add', '-A');
git(repo, 'commit', '-qm', 'base');

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let served = false;
try {
  const port = await freePort();
  const BASE = `http://127.0.0.1:${port}`;
  const srv = run('serve', '--daemon', '--port', String(port));
  if (srv.status !== 0) throw new Error('serve --daemon: ' + srv.stdout + srv.stderr);
  served = true;
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json', Origin: BASE };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };

  const created = await api('POST', '/api/projects', { name: '稀疏检出验收', path: repo });
  const ws = created.workspace;
  const pid = created.project.id;

  for (const engine of ENGINES) {
    const taskA = `sparse-a-${engine}`, taskB = `sparse-b-${engine}`;
    const results = [];
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log(`  ✓ [${engine}]`, msg); };
    const errors = [];
    let browser = null;
    try {
      browser = await launchEngine(engine);
      const page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 25000) => {
        const t0 = Date.now(); let last;
        while (Date.now() - t0 < timeout) { try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; } await sleep(100); }
        throw new Error(`等待超时：${msg}（最后：${JSON.stringify(last)}）`);
      };
      const click = async (js) => { const done = await ev(`(() => { const e = ${js}; if (!e) return false; e.click(); return true; })()`); if (!done) throw new Error('找不到元素：' + js); await sleep(150); };
      const shot = async (name) => {
        const r = await page.send('Page.captureScreenshot', { format: 'png' });
        const file = path.join(SHOTS, `${engine}-${name}.png`);
        fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
        console.log('  📷', file);
      };
      const setValue = (sel, value) => ev(`(() => { const e = document.querySelector(${JSON.stringify(sel)}); if (!e) return false;
        e.value = ${JSON.stringify(value)}; e.dispatchEvent(new Event('input', { bubbles: true })); e.dispatchEvent(new Event('change', { bubbles: true })); return true; })()`);

      await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
      await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
      await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
      await sleep(500);

      // 1) Save a preset through the real settings dialog.
      await ev(`import('/js/worktreesetup.js').then((m) => { void m.openWorktreeSetup(${JSON.stringify(repo)}); }); true`);
      await until(`document.querySelector('.dialog textarea[aria-label="复制文件列表"]')`, '工作树初始化弹层');
      await click(`[...document.querySelectorAll('.dialog button')].find((b) => b.textContent.trim() === '添加预设')`);
      await until(`document.querySelector('.dialog .wt-preset-row')`, '预设行');
      await setValue('.dialog .wt-preset-row input', '后端');
      await setValue('.dialog .wt-preset-row textarea', 'src');
      await shot('01-preset-editor');
      await click(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent.trim() === '保存')`);
      await until(`!document.querySelector('.dialog')`, '设置保存后弹层关闭');
      const saved = await api('GET', `/api/worktree-setup?repo=${encodeURIComponent(repo)}`);
      ok(Array.isArray(saved.config?.sparsePresets) && saved.config.sparsePresets.some((p) => p.name === '后端' && p.paths.join() === 'src'), '设置对话框把预设保存到仓库配置');

      // 2) Create a task with that preset through the new-task dialog.
      const openTaskDialog = async () => {
        await ev(`import('/js/tasks.js').then((m) => { void m.newTaskDialog(__loom.app.ws, { repos: ${JSON.stringify([repo])} }); }); true`);
        await until(`document.querySelector('#nt-name')`, '新建任务弹层');
        await ev(`(() => { const b = document.querySelector('.repo-pick input[type=checkbox][value=${JSON.stringify(repo)}]');
          if (b && !b.checked) { b.checked = true; b.dispatchEvent(new Event('change', { bubbles: true })); } })()`);
      };
      await openTaskDialog();
      await until(`[...document.querySelectorAll('#nt-checkout option')].some((o) => o.value === 'preset:后端')`, '检出内容出现保存的预设');
      await setValue('#nt-name', taskA);
      await setValue('#nt-base', 'main');
      await setValue('#nt-checkout', 'preset:后端');
      await shot('02-task-dialog-preset');
      await click(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent.trim() === '创建')`);
      await until(`!document.querySelector('.dialog')`, '任务创建后弹层关闭', 40000);

      const wtA = path.join(base, 'repo-worktrees', taskA);
      await until(`__loom.app.ws?.tasks?.some((t) => t.name === ${JSON.stringify(taskA)})`, '任务出现在工作区');
      ok(fs.existsSync(path.join(wtA, 'src', 'main.go')), '预设任务检出了 src/');
      ok(!fs.existsSync(path.join(wtA, 'docs', 'readme.md')), '预设任务没有检出 docs/');
      ok(!fs.existsSync(path.join(wtA, 'docs')), '目录集外的 docs/ 整个不在磁盘上');

      // 3) The workspace card names the partial checkout.
      await ev(`__loom.bus.emit('git-refresh')`);
      const label = await until(`document.querySelector('.ws-row .ws-sparse')?.textContent`, '工作区卡片显示部分检出');
      ok(label.includes('部分检出：src'), `工作区卡片显示「${label}」`);

      // 4) The worktree manager names it, and its status counts no changes.
      await ev(`import('/js/worktrees.js').then((m) => { void m.openWorktrees({ projectId: ${JSON.stringify(pid)} }); }); true`);
      await until(`document.querySelector('tr[data-path=${JSON.stringify(wtA)}]')`, '工作树管理列出新工作树');
      const sparseCell = await ev(`document.querySelector('tr[data-path=${JSON.stringify(wtA)}] .wt-sparse')?.textContent`);
      ok(sparseCell === '部分检出：src', `工作树管理显示「${sparseCell}」`);
      const changes = await ev(`document.querySelector('tr[data-path=${JSON.stringify(wtA)}] .wt-col-changes')?.textContent?.trim()`);
      ok(changes === '0 / 0', `未检出的文件不算改动（已跟踪/未跟踪 ${changes}）`);
      await shot('03-worktree-manager');
      await click(`document.querySelector('.dialog .dlg-close')`);
      await until(`!document.querySelector('.dialog')`, '关闭工作树管理');

      // 5) Opening a file outside the set says it is not checked out.
      const dl = await fetch(`${BASE}/api/download?ws=${encodeURIComponent(ws.id)}&path=${encodeURIComponent(path.join(wtA, 'docs', 'readme.md'))}`, { headers: AUTH });
      const dlBody = await dl.json().catch(() => ({}));
      ok(dl.status === 404 && /文件未检出/.test(dlBody.error || '') && /部分检出：src/.test(dlBody.error || ''), `打开未检出文件：${dl.status} ${dlBody.error || ''}`);
      const okDl = await fetch(`${BASE}/api/download?ws=${encodeURIComponent(ws.id)}&path=${encodeURIComponent(path.join(wtA, 'src', 'main.go'))}`, { headers: AUTH });
      ok(okDl.status === 200, '目录集内的文件照常读取');

      // 6) A temporary directory set typed in the same dialog.
      await openTaskDialog();
      await until(`[...document.querySelectorAll('#nt-checkout option')].some((o) => o.textContent.includes('临时目录集'))`, '检出内容出现临时目录集');
      await setValue('#nt-name', taskB);
      await setValue('#nt-base', 'main');
      await ev(`(() => { const s = document.querySelector('#nt-checkout');
        const o = [...s.options].find((x) => x.textContent.includes('临时目录集')); s.value = o.value; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
      await until(`!document.querySelector('#nt-sparse-dirs').closest('div[hidden]')`, '临时目录集输入框出现');
      await setValue('#nt-sparse-dirs', 'docs');
      await shot('04-task-dialog-dirs');
      await click(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent.trim() === '创建')`);
      await until(`!document.querySelector('.dialog')`, '第二个任务创建后弹层关闭', 40000);
      const wtB = path.join(base, 'repo-worktrees', taskB);
      ok(fs.existsSync(path.join(wtB, 'docs', 'readme.md')), '临时目录集任务检出了 docs/');
      ok(!fs.existsSync(path.join(wtB, 'src', 'main.go')), '临时目录集任务没有检出 src/');

      ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
      fs.writeFileSync(path.join(SHOTS, `${engine}-result.json`), JSON.stringify({ engine, passed: true, checks: results, errors }, null, 2));
    } catch (e) {
      try { const r = await page?.send?.('Page.captureScreenshot', { format: 'png' }); if (r) fs.writeFileSync(path.join(SHOTS, `${engine}-failure.png`), Buffer.from(r.data, 'base64')); } catch { /* best effort */ }
      throw e;
    } finally {
      await browser?.close();
    }
  }
  console.log('\n全部通过。截图：' + SHOTS);
} finally {
  if (served) run('stop');
  const remaining = await stopOwned(recordOwned(env), env);
  if (remaining.length) throw new Error('私有进程残留：' + remaining.join(','));
  if (!process.env.E2E_KEEP) fs.rmSync(base, { recursive: true, force: true });
}
