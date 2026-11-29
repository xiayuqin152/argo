#!/usr/bin/env node
// 工作区看板 lane 头的「＋」 (feat/mew-borrow A4). Real private loomd/ptyd +
// real Chromium/WebKit. Every daemon, project and file belongs to a private HOME.
//
//   node web/dev/e2e-board-lane-add.mjs [--loomd <path>] [--both | --engine webkit] [--shots <dir>] [--keep]
//
// 1. every lane has a ＋ named after it; it opens the sidebar's 新建工作区 dialog
//    with the lane's manual status announced; creating puts the new workspace
//    in that lane (persisted on the daemon), the board stays open, and the
//    page does not jump into the new workspace.
// 2. project: the open workspace's project by default, the one filtered project
//    when a single project chip is on, and a picker when there are several.
// 3. 无状态 lane announces nothing and sets nothing; Esc / 取消 close only the
//    dialog (not the board) and create nothing; an empty name stays in the dialog.
// 4. a failed status write leaves the created workspace (无状态) and says so.
// 5. keyboard: Tab/Enter reaches and presses the ＋.  6. light / dark screenshots.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, chromePath, opt } from './e2e-args.mjs';
import { disposeAll, ownedTempDir } from './test-resources.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [opt(argv, '--engine', 'chromium')];
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-mew-borrow/board-lane-add'));
fs.mkdirSync(shots, { recursive: true });
const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
const results = [];

for (const engine of engines) {
  const base = argv.includes('--keep') ? fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `argo-lane-add-${engine}-`))) : ownedTempDir(`argo-lane-add-${engine}-`);
  const privateHome = path.join(base, 'home'), bin = path.join(base, 'bin');
  for (const dir of [privateHome, bin, 'state', 'config/loom', 'cache', 'data', 'run'].map((x) => path.isAbsolute(x) ? x : path.join(base, x))) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME|HTTP_PROXY|HTTPS_PROXY|ALL_PROXY|http_proxy|https_proxy|all_proxy)/.test(k)));
  Object.assign(env, { HOME: privateHome, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: bin, PATH: safePath(bin) });
  const loomd = fs.realpathSync(loomdBinary(argv, bin));
  for (const name of ['argo', 'argo-cli']) if (!fs.existsSync(path.join(bin, name))) fs.symlinkSync(loomd, path.join(bin, name));
  trackTestEnv(env);
  const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
  fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }));
  const rootA = path.join(privateHome, 'alpha'), rootB = path.join(privateHome, 'beta');
  for (const root of [rootA, rootB]) { fs.mkdirSync(root); spawnSync('git', ['init', '-q', '-b', 'main'], { env, cwd: root }); }
  let browser, context;
  const checks = [];
  const check = (condition, label) => { if (!condition) throw new Error(label); checks.push(label); console.log(`  ✓ ${engine}: ${label}`); };
  try {
    const port = await freePort(), origin = `http://127.0.0.1:${port}`;
    const started = run('serve', '--daemon', '--port', String(port));
    if (started.status !== 0) throw new Error(started.stdout + started.stderr);
    const token = run('token').stdout.trim();
    const api = async (method, route, body) => {
      const r = await fetch(origin + route, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
      const text = await r.text();
      if (!r.ok) throw new Error(`${method} ${route}: ${r.status} ${text}`);
      return text ? JSON.parse(text) : null;
    };
    const wsA = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), 'Alpha', [rootA]);
    const wsB = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), 'Beta', [rootB]);
    const waiting = await api('POST', '/api/workspaces', { projectId: wsA.projectId, name: 'Waiting' });
    await api('PUT', `/api/workspaces/${waiting.id}/status`, { status: 'todo' });
    const workspaces = () => api('GET', '/api/workspaces');
    const byName = async (name) => (await workspaces()).filter((w) => w.name === name);

    browser = engine === 'webkit'
      ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    await context.addInitScript(() => { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' }); });
    const page = await context.newPage(), errors = [];
    // A fetch the reload cancels is WebKit's unload artifact (as in e2e-unsplit-panes.mjs), not a page error.
    let unloading = false;
    page.on('pageerror', (e) => { if (!(unloading && engine === 'webkit' && /due to access control checks/.test(e.message))) errors.push(e.message); });
    await page.goto(origin + '/?t=' + token);
    const until = async (js, label, arg) => {
      for (const end = Date.now() + 20000; Date.now() < end; await pause(25)) { if (await page.evaluate(js, arg)) return; }
      throw new Error('timeout: ' + label + (errors.length ? ' (page errors: ' + errors.join('; ') + ')' : ''));
    };
    const shot = (name) => page.screenshot({ path: path.join(shots, `${engine}-${name}.png`) });
    const theme = async (mode) => {
      await page.evaluate((m) => { __loom.app.settings.uiAppearance = m; __loom.bus.emit('settings', __loom.app.settings, { persisted: false }); }, mode);
      await until(`document.documentElement.getAttribute('data-theme') === ${JSON.stringify(mode)}`, 'theme ' + mode);
      await pause(300);
    };
    const bothThemes = async (name) => { await shot(name + '-dark'); await theme('light'); await shot(name + '-light'); await theme('dark'); };
    await until(`!!window.__loom?.app.wsId`, 'workspace open');
    const openWs = await page.evaluate(() => __loom.app.wsId);
    const lane = (status) => `#overview .ov-lane[data-status="${status}"]`;
    const plus = (status) => page.locator(`${lane(status)} .ov-lane-add`);
    const dialog = page.locator('.dialog');
    const cardsIn = (status) => page.evaluate((s) => [...document.querySelectorAll(`#overview .ov-lane[data-status="${s}"] .ov-ws-card`)].map((c) => c.querySelector('.ov-ws-open').textContent), status);
    const openBoard = async () => {
      await page.evaluate(() => window.loom.command('overview'));
      await until(`!!document.querySelector('#overview:not([hidden]) .ov-view[data-view="board"]')`, 'overview open');
      await page.click('#overview .ov-view[data-view="board"]');
      await until(`document.querySelectorAll('#overview .ov-lane').length === 5`, 'five lanes');
    };
    const boardOpen = () => page.evaluate(() => !!document.querySelector('#overview:not([hidden]) .ov-board'));
    const createVia = async (status, name, { project } = {}) => {
      await plus(status).click();
      await dialog.waitFor();
      if (project) await page.selectOption('#nw-project', project);
      await page.fill('#nw-name', name);
      await dialog.locator('footer .btn.primary').click();
      await dialog.waitFor({ state: 'detached' });
    };

    // ================= 1. lanes and their ＋ =================
    console.log(`${engine}: 1. lane ＋`);
    await openBoard();
    const labels = await page.evaluate(() => [...document.querySelectorAll('#overview .ov-lane')].map((l) => ({ status: l.dataset.status, add: l.querySelector('.ov-lane-add')?.getAttribute('aria-label') || '', head: l.querySelector('.ov-lane-head h3').textContent })));
    check(labels.length === 5 && labels.every((l) => l.add === `在「${l.head}」新建工作区`), `every lane has a ＋ named after it: ${labels.map((l) => l.add).join(' / ')}`);
    await bothThemes('board-plus');
    await plus('todo').click();
    await dialog.waitFor();
    check(await page.evaluate(() => document.querySelector('.dialog h2')?.textContent === '新建工作区' && document.querySelector('.dialog')?.textContent.includes('创建后人工状态：待办')), 'the ＋ of 待办 opens 新建工作区 and says the workspace starts as 待办');
    check(await page.evaluate((w) => document.querySelector('#nw-project')?.value === __loom.app.ws.projectId, openWs), 'the project is the open workspace\'s project, with a picker for the others');
    await bothThemes('dialog-todo');
    await page.fill('#nw-name', 'Board todo');
    await dialog.locator('footer .btn.primary').click();
    await dialog.waitFor({ state: 'detached' });
    await until(`[...document.querySelectorAll('#overview .ov-lane[data-status="todo"] .ov-ws-open')].some((e) => e.textContent === 'Board todo')`, 'card in 待办');
    const created = (await byName('Board todo'))[0];
    check(created?.status === 'todo' && created.projectId === wsA.projectId, `the daemon has the workspace as 待办 in the open project: ${JSON.stringify(created && { status: created.status, projectId: created.projectId })}`);
    check(await boardOpen() && await page.evaluate(() => __loom.app.wsId) === openWs, 'the board stays open and the page did not jump into the new workspace');
    check((await cardsIn('todo')).includes('Board todo') && !(await cardsIn('')).includes('Board todo'), 'the card is in the 待办 lane only');
    check(await page.evaluate(() => [...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已创建工作区「Board todo」') && /打开/.test(t.textContent))), 'the notice offers 打开');

    // Each lane gets its own status.
    for (const [status, label] of [['in-progress', '进行中'], ['in-review', '待审'], ['completed', '已完成']]) {
      await createVia(status, `Board ${status}`);
      await until(`[...document.querySelectorAll('#overview .ov-lane[data-status="${status}"] .ov-ws-open')].some((e) => e.textContent === 'Board ${status}')`, 'card in ' + label);
      check((await byName(`Board ${status}`))[0]?.status === status, `the ＋ of ${label} creates a ${status} workspace`);
    }

    // ================= 2. projects =================
    console.log(`${engine}: 2. project`);
    await createVia('in-progress', 'Board beta', { project: wsB.projectId });
    await until(`[...document.querySelectorAll('#overview .ov-lane[data-status="in-progress"] .ov-ws-open')].some((e) => e.textContent === 'Board beta')`, 'beta card');
    const beta = (await byName('Board beta'))[0];
    check(beta?.projectId === wsB.projectId && beta.status === 'in-progress', 'the picker puts the workspace in the other project, still 进行中');
    await page.click(`#overview .ov-chip[data-facet="project"][data-key="${wsB.projectId}"]`);
    await until(`document.querySelector('#overview .ov-chip[data-facet="project"][aria-pressed="true"]')`, 'one project chip on');
    await plus('todo').click();
    await dialog.waitFor();
    check(await page.evaluate((id) => document.querySelector('#nw-project')?.value === id, wsB.projectId), 'with one project chip on, the dialog starts on that project');
    await page.keyboard.press('Escape');
    await dialog.waitFor({ state: 'detached' });
    await page.click('#overview .ov-clear');

    // ================= 3. 无状态, cancel, empty name =================
    console.log(`${engine}: 3. 无状态 / cancel`);
    await plus('').click();
    await dialog.waitFor();
    check(await page.evaluate(() => !document.querySelector('.dialog')?.textContent.includes('创建后人工状态')), 'the 无状态 lane announces no status');
    await page.fill('#nw-name', 'Board plain');
    await dialog.locator('footer .btn.primary').click();
    await dialog.waitFor({ state: 'detached' });
    await until(`[...document.querySelectorAll('#overview .ov-lane[data-status=""] .ov-ws-open')].some((e) => e.textContent === 'Board plain')`, 'plain card');
    check((await byName('Board plain'))[0]?.status === '', 'the 无状态 lane creates a workspace without a status');
    const before = (await workspaces()).length;
    await plus('todo').click();
    await dialog.waitFor();
    await page.keyboard.press('Escape');
    await dialog.waitFor({ state: 'detached' });
    check(await boardOpen(), 'Esc closes only the dialog, not the board');
    await plus('todo').click();
    await dialog.waitFor();
    await dialog.getByRole('button', { name: '取消' }).click();
    await dialog.waitFor({ state: 'detached' });
    check(await boardOpen() && (await workspaces()).length === before, '取消 creates nothing');
    await plus('todo').click();
    await dialog.waitFor();
    await dialog.locator('footer .btn.primary').click();
    await until(`!!document.querySelector('.dialog .error-text')?.textContent`, 'empty-name error');
    check(await dialog.count() === 1 && (await workspaces()).length === before, 'an empty name shows the error and stays in the dialog');
    await page.keyboard.press('Escape');
    await dialog.waitFor({ state: 'detached' });

    // ================= 4. a failed status write =================
    console.log(`${engine}: 4. status write fails`);
    await page.route('**/api/workspaces/*/status', (r) => r.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'disk full' }) }));
    await createVia('in-review', 'Board unlucky');
    await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('设置人工状态失败'))`, 'status failure notice');
    const unlucky = (await byName('Board unlucky'))[0];
    check(!!unlucky && unlucky.status === '', 'the workspace exists without a status and the failure is shown');
    await until(`[...document.querySelectorAll('#overview .ov-lane[data-status=""] .ov-ws-open')].some((e) => e.textContent === 'Board unlucky')`, 'unlucky card in 无状态');
    await page.unroute('**/api/workspaces/*/status');
    check(true, 'the card shows in 无状态 (what the daemon has), not in the lane it was created from');

    // ================= 5. keyboard =================
    console.log(`${engine}: 5. keyboard`);
    await plus('completed').focus();
    await page.keyboard.press('Enter');
    await dialog.waitFor();
    check(await page.evaluate(() => document.querySelector('.dialog')?.textContent.includes('创建后人工状态：已完成')), 'Enter on a focused ＋ opens the dialog for that lane');
    await page.keyboard.type('Board keyboard');
    await page.keyboard.press('Enter');
    await dialog.waitFor({ state: 'detached' });
    await until(`[...document.querySelectorAll('#overview .ov-lane[data-status="completed"] .ov-ws-open')].some((e) => e.textContent === 'Board keyboard')`, 'keyboard card');
    check((await byName('Board keyboard'))[0]?.status === 'completed', 'typing a name and Enter creates it as 已完成');
    unloading = true;
    try { await page.reload(); await until(`!!window.__loom?.app.wsId`, 'reload'); } finally { unloading = false; }
    await openBoard();
    check((await cardsIn('completed')).includes('Board keyboard') && (await cardsIn('todo')).includes('Board todo'), 'after a reload the new workspaces are in their lanes');
    check(errors.length === 0, 'no page errors: ' + errors.join('; '));
    results.push({ engine, checks: checks.length, ok: true });
  } catch (e) {
    results.push({ engine, checks: checks.length, ok: false, error: e.stack });
    console.error(e.stack);
    process.exitCode = 1;
  } finally {
    let stopped = false;
    await disposeAll([
      () => context?.close(),
      () => browser?.close(),
      async () => { const owned = recordOwned(env); run('stop'); await stopOwned(owned, env); stopped = true; },
      () => { if (stopped && !argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true }); },
    ]);
    if (argv.includes('--keep')) console.log('private fixture:', base);
  }
}
console.log(JSON.stringify(results, null, 2));
