#!/usr/bin/env node
// External worktree adoption end to end against a real private loomd on both
// Chromium and WebKit (2026-11-10). A throwaway repository the Project does not
// contain gets a hand-made worktree outside its main-checkout scan root. The
// worktree manager's 「外部工作树」 view discovers it hidden by default; the
// page shows it (a view-only sidebar root appears), adopts it (protected),
// then hides it again. No real user directory is read or changed.
//
//   node web/dev/e2e-external-worktrees.mjs --engine both [--loomd FILE] [--shots DIR]
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt, loomdBinary, shotsDir, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { ownedTempDir } from './test-resources.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/feat-external-worktrees');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(ownedTempDir('loom-ext-wt-'));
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

// The Project's own repository.
const repo = path.join(base, 'repo');
fs.mkdirSync(repo, { recursive: true });
git(repo, 'init', '-q', '-b', 'main');
fs.writeFileSync(path.join(repo, 'base.txt'), 'base\n');
git(repo, 'add', '-A');
git(repo, 'commit', '-qm', 'base');

// Scanning a foreign main checkout must discover its registered worktrees
// elsewhere, and allow the page to show and adopt those same entries.
const extRepo = path.join(base, 'other-repo');
fs.mkdirSync(extRepo, { recursive: true });
git(extRepo, 'init', '-q', '-b', 'main');
git(extRepo, 'commit', '--allow-empty', '-qm', 'base');
const scanRoot = extRepo;
const worktreeRoot = path.join(base, 'scan');
const shownWT = path.join(worktreeRoot, 'hand-made');
const hiddenWT = path.join(worktreeRoot, 'kept-hidden');
git(extRepo, 'worktree', 'add', '-q', '-b', 'hand-made', shownWT);
git(extRepo, 'worktree', 'add', '-q', '-b', 'kept-hidden', hiddenWT);
// A second scan root, added through the browser picker instead of the API.
const secondRoot = path.join(base, 'scan-two');
fs.mkdirSync(secondRoot, { recursive: true });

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

  const created = await api('POST', '/api/projects', { name: '外部工作树验收', path: repo });
  const ws = created.workspace;
  const pid = created.project.id;
  // The primary scan root is preset; the browser adds the second one itself.
  await api('POST', `/api/projects/${pid}/worktrees/scan-roots`, { path: scanRoot });

  for (const engine of ENGINES) {
    const results = [];
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log(`  ✓ [${engine}]`, msg); };
    const errors = [];
    let browser = null, page = null;
    try {
      browser = await launchEngine(engine);
      page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 20000) => {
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

      await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
      await until('__loom && __loom.app.workspaces.length > 0', '页面载入工作区');
      await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
      await sleep(500);

      // Open the manager and switch to the external filter view.
      await ev(`import('/js/worktrees.js').then((m) => m.openWorktrees({ projectId: ${JSON.stringify(pid)} }))`);
      await until(`document.querySelector('.dialog.wt-dialog .wt-filter[data-filter="external"]')`, '管理工作树弹层');
      await click(`document.querySelector('.wt-filter[data-filter="external"]')`);
      await until(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}]')`, '外部工作树视图列出手工工作树');

      // Both foreign worktrees are discovered hidden; the preset scan root shows.
      const rows = await ev(`[...document.querySelectorAll('.wt-ext-row')].map((tr) => ({
        path: tr.dataset.path, badge: tr.querySelector('.wt-badge')?.textContent || '',
        actions: [...tr.querySelectorAll('button')].map((b) => b.textContent),
      }))`);
      const byPath = Object.fromEntries(rows.map((r) => [r.path, r]));
      ok(byPath[shownWT]?.badge === '隐藏' && byPath[hiddenWT]?.badge === '隐藏', '发现的外部工作树默认隐藏');
      ok((byPath[shownWT]?.actions || []).includes('显示') && (byPath[shownWT]?.actions || []).includes('接管'), '隐藏行提供「显示」和「接管」');
      ok((await ev(`[...document.querySelectorAll('.wt-scan-root code')].some((c) => c.textContent === ${JSON.stringify(scanRoot)})`)), '预置扫描根以标签展示');
      await shot('01-external-hidden');

      // Add the second scan root through the real folder picker.
      await click(`[...document.querySelectorAll('.wt-ext-head button')].find((b) => b.textContent.includes('添加扫描根'))`);
      await until(`document.querySelector('.browse-list')`, '目录选择器打开');
      // Drive the path input (no insertText on the WebKit adapter): set the
      // value, confirm with Enter to navigate, then pick the current folder.
      await ev(`(() => { const i = document.querySelector('input[aria-label="路径"]'); i.value = ${JSON.stringify(secondRoot)};
        i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })); })()`);
      await sleep(400);
      await click(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent.includes('选择此文件夹'))`);
      await until(`[...document.querySelectorAll('.wt-scan-root code')].some((c) => c.textContent === ${JSON.stringify(secondRoot)})`, '浏览器添加的第二个扫描根出现');
      ok(true, '通过目录选择器添加扫描根');

      // Hold a completed pre-write read until after Show has saved. The next
      // refresh must issue a fresh GET, and this older answer must not replace
      // it when it arrives. A gate makes the race independent of machine load.
      await until(`!document.querySelector('.wt-summary').textContent.includes('正在读取')`, '扫描根刷新完成');
      await ev(`(() => {
        const original = window.fetch;
        const gate = window.__wtReadGate = { armed: true, held: false, released: false };
        window.fetch = async (...args) => {
          const url = new URL(typeof args[0] === 'string' ? args[0] : args[0].url, location.href);
          const hold = gate.armed && url.pathname === '/api/worktrees' && (args[1]?.method || 'GET') === 'GET';
          if (hold) gate.armed = false;
          const response = await original(...args);
          if (!hold) return response;
          const text = await response.text();
          gate.external = JSON.parse(text).external;
          gate.held = true;
          await new Promise((resolve) => { gate.release = resolve; });
          window.fetch = original;
          gate.released = true;
          return new Response(text, { status: response.status, headers: response.headers });
        };
      })()`);
      await click(`document.querySelector('[aria-label="刷新工作树列表"]')`);
      await until(`window.__wtReadGate.held`, '写入前的列表读取已挂起');
      ok(await ev(`window.__wtReadGate.external.find((e) => e.path === ${JSON.stringify(shownWT)})?.state === 'hidden'`), '挂起的是显示前的隐藏状态');

      // Show the worktree: it becomes a view-only sidebar root, labelled 外部.
      await click(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] button[aria-label^="显示"]')`);
      await until(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] .wt-badge')?.textContent === '已显示'`, '状态变为已显示');
      await ev(`window.__wtReadGate.release()`);
      await until(`window.__wtReadGate.released`, '旧读取已返回');
      await ev(`new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))`);
      ok(await ev(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] .wt-badge')?.textContent === '已显示'`), '延迟到达的旧读取没有覆盖显示结果');
      const sidebarRoot = await until(`__loom.app.ws?.roots?.some((r) => r.path === ${JSON.stringify(shownWT)} && r.external)`, '显示后进入工作区视图且标记 external');
      ok(!!sidebarRoot, '显示的外部工作树成为 view-only 侧栏根');
      // The other foreign worktree stays hidden and never enters the view.
      ok(!(await ev(`__loom.app.ws.roots.some((r) => r.path === ${JSON.stringify(hiddenWT)})`)), '未选择的外部工作树保持隐藏');
      await shot('02-external-shown');

      // Adopt it: the badge flips to 已接管 and the action set offers release.
      await click(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] button[aria-label^="接管"]')`);
      await until(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] .wt-badge')?.textContent === '已接管'`, '状态变为已接管');
      const adoptedRow = await ev(`(() => { const tr = document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}]');
        return [...tr.querySelectorAll('button')].map((b) => b.textContent); })()`);
      ok(adoptedRow.includes('解除接管') && adoptedRow.includes('隐藏'), '接管行提供「解除接管」和「隐藏」，没有删除按钮');
      // The adopted worktree is protected from the managed delete route.
      const del = await fetch(BASE + `/api/projects/${pid}/worktrees/remove`, { method: 'POST', headers: AUTH, body: JSON.stringify({ path: shownWT }) });
      ok(del.status === 403, '外部仓库的工作树不被项目删除路由解析（403），目录保留');
      ok(fs.existsSync(shownWT), '接管的工作树目录仍在磁盘上');
      await shot('03-external-adopted');

      // Hide it: the view-only root leaves the workspace view.
      await click(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] button[aria-label^="隐藏"]')`);
      await until(`!__loom.app.ws?.roots?.some((r) => r.path === ${JSON.stringify(shownWT)})`, '隐藏后侧栏根消失');
      await until(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] .wt-badge')?.textContent === '隐藏'`, '记录回到隐藏状态');
      const hiddenAgain = await ev(`document.querySelector('.wt-ext-row[data-path=${JSON.stringify(shownWT)}] .wt-badge')?.textContent`);
      ok(hiddenAgain === '隐藏', '记录回到隐藏状态（可再次显示，未删除目录）');
      ok(fs.existsSync(shownWT) && fs.existsSync(hiddenWT), '整个流程没有删除任何外部检出');
      await shot('04-external-hidden-again');

      // The "all projects" view exposes no external section and is read-only.
      await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + repo)})`);
      await click(`document.querySelector('#wt-project')`);
      await ev(`(() => { const s = document.querySelector('#wt-project'); s.value = 'all'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
      await until(`!document.querySelector('.wt-ext-row')`, '全部项目视图不显示外部工作树');
      ok(!(await ev(`!!document.querySelector('.wt-ext-head button:not([disabled])')`)), '全部项目视图的添加扫描根按钮禁用（只读）');
      await shot('05-all-projects-readonly');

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
