#!/usr/bin/env node
// Budget guard against a real loomd + ptyd + the repository's fake Agent CLI,
// on Chromium and WebKit. The feature is web + loomd (the Mac shell posts the
// same notice from /api/attention), so this drives the real page:
//   - set a launch budget in the ＋ menu panel;
//   - cross the token and cost thresholds with live OTel usage;
//   - one notice, the pane chip, 继续观察 / 打开会话 / 打断;
//   - raising a threshold crosses again;
//   - a page reload keeps the budget and what was announced.
//
//   node web/dev/e2e-budget-guard.mjs --engine both [--loomd PATH] [--shots DIR] [--keep]
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = argv.includes('--both') ? 'both' : opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const KEEP = argv.includes('--keep');
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/feat-budget-guard');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Separate processes give each engine its own daemon, HOME and localStorage.
if (engines.length > 1) {
  const shared = argv.filter((a) => a !== '--both');
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  if (!argv.includes('--loomd')) shared.push('--loomd', loomdBinary(argv));
  let code = 0;
  for (const engine of engines) {
    const args = shared.includes('--engine') ? shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a)) : [...shared, '--engine', engine];
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}
const engine = engines[0];
const binary = fs.realpathSync(loomdBinary(argv));
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `loom-budget-guard-${engine}-`)));
const BIN = path.join(base, 'bin');
const CTL = path.join(base, 'ctl');
for (const dir of ['home', 'bin', 'ctl', 'state', 'config/loom', 'cache', 'data', 'runtime']) fs.mkdirSync(path.join(base, dir), { recursive: true, mode: 0o700 });
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', TZ: 'Asia/Shanghai', ...runMarker() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) env[key] = path.join(base, dir);
env.PATH = safePath(BIN);
env.LOOM_CLI_PATH = BIN;
env.FAKE_CTL = CTL;
env.FAKE_MODEL = 'claude-sonnet-4-5-20250929';
// The fake CLI is the repository's own, driven through a shell wrapper.
fs.writeFileSync(path.join(BIN, 'fakecc'), `#!/bin/sh\nFAKE_NAME=fakecc FAKE_LOOMD=${JSON.stringify(binary)} exec node ${JSON.stringify(path.join(path.dirname(fileURLToPath(import.meta.url)), 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  ext: false,
  profiles: [{ name: 'FakeCC', engine: 'claude', command: 'fakecc' }],
  // The price table the budget's cost threshold uses; no price is built in.
  usage: { currency: 'USD', pricing: { 'claude-sonnet-4-5-20250929': { input: 3, output: 15, cache_read: 0.3, cache_write: 3.75 } } },
}), { mode: 0o600 });
trackTestEnv(env);

async function until(fn, what, ms = 30000) {
  const deadline = Date.now() + ms;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}）`);
}
async function loadPlaywright() {
  for (const candidate of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(candidate)) continue;
    const mod = await import(pathToFileURL(candidate).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}
async function launch(pw) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw new Error('WebKit 环境不可用：' + e.message.split('\n')[0]); }
  }
  return pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

let browser = null;
let failed = null;
try {
  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
  spawn(binary, ['serve', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
  let token = '';
  for (let i = 0; i < 300 && !token; i++) {
    try { token = (await fs.promises.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); }
    catch { await sleep(100); }
  }
  assert.ok(token, '私有 loomd 未写 token');
  const api = async (p, body, method) => {
    const r = await fetch(url + p, { method: method || (body ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
    const text = await r.text();
    assert.ok(r.ok, `${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(async () => (await fetch(url + '/api/health', { headers: { Authorization: `Bearer ${token}` } })).ok, '真实 loomd 健康');
  const root = path.join(env.HOME, 'project');
  fs.mkdirSync(root);
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: root });
  fs.writeFileSync(path.join(root, 'README.md'), '# budget\n');
  spawnSync('git', ['add', '-A'], { cwd: root });
  spawnSync('git', ['-c', 'user.name=fake', '-c', 'user.email=fake@invalid', 'commit', '-qm', 'base'], { cwd: root });
  await createProjectFixture(api, 'budget', [root]);

  const pw = await loadPlaywright();
  browser = await launch(pw);
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
  await context.addInitScript(() => {
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.loom = { shell: { build: 1, caps: ['agent.notify'] } };
  });
  const page = await context.newPage();
  const errors = [];
  page.on('pageerror', (e) => errors.push(String(e.message)));
  const boot = async () => {
    await page.goto(`${url}/?t=${encodeURIComponent(token)}`, { waitUntil: 'commit' });
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 60000 });
  };

  const cardOf = async (run) => {
    const list = await api('/api/agents');
    return list.find((a) => a.run === run) || null;
  };
  const writeUsage = (run, requestId, input, output, cacheWrite = 0) => {
    const dir = path.join(env.XDG_STATE_HOME, 'loom', 'sessions', run);
    fs.mkdirSync(dir, { recursive: true });
    fs.appendFileSync(path.join(dir, 'otel.jsonl'), JSON.stringify({
      at: new Date().toISOString(), session: '', requestId, model: env.FAKE_MODEL,
      inputTokens: input, outputTokens: output, cacheReadTokens: 0, cacheCreationTokens: cacheWrite,
    }) + '\n');
  };
  const toasts = (text) => page.locator('.toasts .toast', { hasText: text });

  await boot();
  console.log(`== ${engine}: 私有 loomd ${url}`);

  // 1. Launch through the ＋ menu with a budget set in its panel.
  await page.locator('button.tab-new').click();
  await page.locator('.menu [role^="menuitem"]', { hasText: '预算提醒' }).click();
  const pop = page.locator('.budget-pop');
  await pop.waitFor();
  await pop.getByLabel('Token预算').fill('2000');
  await pop.getByLabel('费用预算（USD）').fill('0.01');
  await page.screenshot({ path: path.join(SHOTS, `${engine}-budget-launch-panel.png`) });
  await pop.getByRole('button', { name: '保存' }).click();
  // Saving reopens the ＋ menu with the choice kept.
  const addMenu = page.locator('.menu').filter({ hasText: 'FakeCC' });
  await addMenu.waitFor();
  assert.match(await addMenu.locator('[role^="menuitem"]', { hasText: '预算提醒' }).textContent(), /2000|2,000/, 'the launch panel keeps its thresholds in the menu row');
  await addMenu.locator('[role^="menuitem"]', { hasText: 'FakeCC' }).first().click();
  await page.locator('.pane-budget').waitFor({ state: 'visible', timeout: 30000 });
  const run = await until(async () => (await api('/api/agents')).find((a) => a.profile === 'FakeCC' && a.budget)?.run, '带预算的 Agent 卡片');
  assert.equal((await cardOf(run)).budget.tokens, 2000, 'launch budget reached the run');
  console.log('  ✓ ＋ 菜单面板设置预算，随启动写入 run');

  // 2. Make the fake Agent work. Its own hooks and transcript are real.
  await api(`/api/agents/${encodeURIComponent(run)}/queue`, { text: '[fake {"sleep": 60}]', submit: true, when: 'auto', source: 'notification' }, 'POST');
  await until(async () => (await cardOf(run))?.state === 'working', 'Agent 进入 working');

  // 3. Live OTel usage crosses tokens (110万) and cost (~$4.5) at once.
  writeUsage(run, 'budget-r1', 1_000_000, 100_000);
  const crossed = await until(async () => {
    const c = await cardOf(run);
    return c?.budget?.exceeded?.length === 2 ? c : null;
  }, 'Token 与费用同时超过');
  assert.deepEqual(crossed.budget.exceeded.sort(), ['cost', 'tokens']);
  assert.equal(crossed.budget.costKnown, true, 'cost is priced by the configured table');
  await toasts('估算花费').first().waitFor({ timeout: 10000 });
  assert.equal(await toasts('估算花费').count(), 1, 'one notice for one crossing');
  await page.waitForFunction(() => document.querySelector('.pane-budget')?.classList.contains('warn'), null, { timeout: 10000 });
  assert.equal((await page.locator('.pane-budget').textContent()).trim(), '预算超了');
  // The poll keeps ticking; the same thresholds never notify again.
  await sleep(2500);
  assert.equal(await toasts('估算花费').count(), 1, 'the same crossing does not repeat');
  await page.screenshot({ path: path.join(SHOTS, `${engine}-budget-notice-toast.png`), fullPage: true });
  console.log('  ✓ 事件驱动跨越 Token/费用，只提醒一次，窗格头变「预算超了」');

  // 4. The chip opens the same panel with the notice's three actions.
  await page.locator('.pane-budget').click();
  await pop.waitFor();
  assert.match(await pop.locator('.budget-notice-text').textContent(), /花费|Token/, 'the notice names what crossed');
  for (const label of ['继续观察', '打开会话', '打断']) {
    assert.equal(await pop.getByRole('button', { name: label }).count(), 1, label + ' action');
  }
  await page.screenshot({ path: path.join(SHOTS, `${engine}-budget-notice-panel.png`) });
  await pop.getByRole('button', { name: '继续观察' }).click();
  await pop.waitFor({ state: 'detached' });
  console.log('  ✓ 预算面板提供 继续观察 / 打开会话 / 打断');

  // 5. Raising the token threshold allows a fresh notice at the new limit.
  await page.locator('.pane-budget').click();
  await pop.getByLabel('Token预算').fill('5000000');
  await pop.getByRole('button', { name: '保存' }).click();
  await pop.waitFor({ state: 'detached' });
  await until(async () => (await cardOf(run))?.budget?.tokens === 5000000, '新阈值写入');
  writeUsage(run, 'budget-r2', 6_000_000, 0);
  await until(async () => {
    const c = await cardOf(run);
    return c?.budget?.notified?.includes('tokens') && c.budget.notified.includes('tokens') ? c : null;
  }, '新 Token 阈值再次跨越');
  await until(() => toasts('Token 预算').count(), '第二条预算通知');
  assert.equal(await page.locator('.pane-budget.warn').count(), 1);
  await page.screenshot({ path: path.join(SHOTS, `${engine}-budget-raised.png`), fullPage: true });
  console.log('  ✓ 调高阈值后到新阈值会再次提醒');

  // 6. 打断 reuses the existing interrupt (Esc to the CLI; the fake stops).
  await page.locator('.pane-budget').click();
  await pop.getByRole('button', { name: '打断' }).click();
  await until(async () => (await cardOf(run))?.state === 'done', '打断后这一轮结束');
  console.log('  ✓ 通知里的「打断」复用现有 interrupt');

  // 7. Reload: the budget and the latest notice come back from loomd.
  await boot();
  await page.locator('.pane-budget').waitFor({ state: 'visible', timeout: 30000 });
  assert.equal((await page.locator('.pane-budget').textContent()).trim(), '预算超了');
  const after = await cardOf(run);
  assert.equal(after.budget.tokens, 5000000);
  assert.ok(after.budget.notice?.at, 'the announced crossing survives a reload');
  await page.screenshot({ path: path.join(SHOTS, `${engine}-budget-after-reload.png`), fullPage: true });
  console.log('  ✓ 重载后预算与已提醒状态仍在');

  // 8. The Agent row's menu offers the same entry with its summary.
  await page.locator('.pane-more').click();
  const item = page.locator('.menu [role^="menuitem"]', { hasText: '预算提醒' });
  await item.waitFor();
  assert.match(await item.textContent(), /500万|预算/);
  await page.keyboard.press('Escape');
  console.log('  ✓ 会话操作菜单也有「预算提醒…」');

  assert.deepEqual(errors, [], '页面无 JavaScript 异常');
} catch (e) {
  failed = e;
  console.error(`✗ ${engine}: ${e.stack || e}`);
  try { console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').split('\n').slice(-40).join('\n')); } catch {}
} finally {
  await browser?.close();
  const left = await stopOwned(recordOwned(env), env);
  if (left.length) {
    failed ||= new Error(`测试进程未清理：${left.join(',')}`);
    console.error(failed.message);
  }
  if (!KEEP && !failed) fs.rmSync(base, { recursive: true, force: true });
  else console.log(`测试目录：${base}`);
}
if (failed) process.exit(1);
console.log(`E2E（budget-guard，${engine}，真实 loomd）通过`);
