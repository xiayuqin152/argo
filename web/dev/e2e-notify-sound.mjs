#!/usr/bin/env node
// Notification sound settings against a real loomd, on Chromium and WebKit.
// The native bridge is a recording fake (Linux has no Mac notification center);
// loomd, its HTTP API, page modules and both browser engines are real.
//
//   node web/dev/e2e-notify-sound.mjs --engine both [--loomd PATH] [--shots DIR] [--keep]
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = argv.includes('--both') ? 'both' : opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const KEEP = argv.includes('--keep');
const SHOTS = shotsDir(argv, '/tmp/loom-notify-sound-e2e');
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
const binary = loomdBinary(argv);
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `loom-notify-sound-${engine}-`)));
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', ...runMarker() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir);
  fs.mkdirSync(env[key], { mode: 0o700 });
}
env.PATH = safePath();
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'));
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }));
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
  await createProjectFixture(api, 'notify-sound', [root]);

  const pw = await loadPlaywright();
  browser = await launch(pw);
  const context = await browser.newContext({ viewport: { width: 1440, height: 1100 }, deviceScaleFactor: 1 });
  await context.addInitScript(() => {
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.__nativeMessages = [];
    window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__nativeMessages.push(JSON.parse(JSON.stringify(m))); } } } };
    window.loom = { shell: { build: 1, caps: ['agent.notify', 'agent.notify.sound'] } };
  });
  const page = await context.newPage();
  const errors = [];
  page.on('pageerror', (e) => errors.push(String(e.message)));
  const openNotify = async () => {
    await page.evaluate(() => window.loom.command('settingsPanel'));
    await page.locator('#settings .settings-tab[data-cat="notify"]').click();
    await page.locator('#settings select[data-key="notifyNeedsYouSound"]').waitFor();
  };
  const reply = async (settings) => page.evaluate((s) => {
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { ...s, type: 'notifySettings' } }));
  }, settings);
  const boot = async () => {
    await page.goto(`${url}/?t=${encodeURIComponent(token)}`, { waitUntil: 'commit' });
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 60000 });
    await until(() => page.evaluate(() => window.__nativeMessages.some((m) => m.type === 'notifySettingsQuery')), '启动查询通知设置');
  };
  const sound = (key) => `#settings select[data-key="${key}"]`;
  const volume = (key) => `#settings input[data-key="${key}"]`;
  const setVolume = async (key, value) => page.locator(volume(key)).evaluate((el, v) => {
    el.value = String(v);
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  }, value);
  const messages = (type) => page.evaluate((t) => window.__nativeMessages.filter((m) => m.type === t), type);

  console.log(`== ${engine}: 私有 loomd ${url}`);
  await boot();
  await reply({ needsYou: true, done: true, asking: true, reply: true, needsYouSound: 'hero', needsYouVolume: 65, doneSound: 'none', doneVolume: 100 });
  await openNotify();
  assert.equal(await page.locator(sound('notifyNeedsYouSound')).inputValue(), 'hero');
  assert.equal(await page.locator(sound('notifyDoneSound')).inputValue(), 'none');
  assert.equal(await page.locator(volume('notifyNeedsYouVolume')).inputValue(), '65');
  assert.equal(await page.locator(volume('notifyDoneVolume')).isDisabled(), true, '静音分类不能调音量');
  for (const key of ['notifyNeedsYouSound', 'notifyDoneSound']) {
    assert.deepEqual(await page.locator(sound(key) + ' option').evaluateAll((els) => els.map((e) => e.value)),
      ['default', 'glass', 'hero', 'ping', 'pop', 'submarine', 'none']);
  }
  await page.screenshot({ path: path.join(SHOTS, `${engine}-notify-sound.png`), fullPage: true });
  console.log('  ✓ 分类声音、独立默认值、七种选项与音量状态');

  await page.locator(sound('notifyNeedsYouSound')).selectOption('ping');
  await setVolume('notifyNeedsYouVolume', 35);
  await page.locator(sound('notifyDoneSound')).selectOption('submarine');
  await setVolume('notifyDoneVolume', 20);
  await until(async () => {
    const all = await messages('notifySettings');
    return all.some((m) => m.needsYouSound === 'ping' && m.needsYouVolume === 35 && m.doneSound === 'submarine' && m.doneVolume === 20);
  }, '两类声音和音量同步到 Mac');
  assert.equal(await page.locator('.notify-volume-value').nth(0).textContent(), '35%');
  assert.equal(await page.locator('.notify-volume-value').nth(1).textContent(), '20%');
  const stored = await page.evaluate(() => JSON.parse(localStorage.getItem('loom.settings')));
  assert.equal(stored.notifyNeedsYouSound, 'ping');
  assert.equal(stored.notifyNeedsYouVolume, 35);
  assert.equal(stored.notifyDoneSound, 'submarine');
  assert.equal(stored.notifyDoneVolume, 20);
  await page.screenshot({ path: path.join(SHOTS, `${engine}-notify-sound-custom.png`), fullPage: true });
  console.log('  ✓ 声音/音量写入本地并同步到 Mac 桥');

  await page.locator(sound('notifyNeedsYouSound')).locator('xpath=..').getByRole('button', { name: '试听' }).click();
  await page.locator(sound('notifyDoneSound')).locator('xpath=..').getByRole('button', { name: '试听' }).click();
  assert.deepEqual((await messages('notifySoundPreview')).map((m) => m.kind), ['waiting', 'done']);
  assert.equal((await messages('notifyTest')).length, 0, '试听不发送系统通知');
  await page.locator('.notify-test-kind').selectOption('waiting');
  await page.locator('[data-action="notify-test"]').click();
  await page.locator('.notify-test-kind').selectOption('done');
  await page.locator('[data-action="notify-test"]').click();
  assert.deepEqual((await messages('notifyTest')).map((m) => m.kind), ['waiting', 'done']);
  console.log('  ✓ 两类试听只发声，两类测试都走真实通知桥');

  await page.reload({ waitUntil: 'commit' });
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 60000 });
  const query = await until(async () => (await messages('notifySettingsQuery')).at(-1), '重载后的设置查询');
  assert.equal(query.needsYouSound, 'ping');
  assert.equal(query.needsYouVolume, 35);
  assert.equal(query.doneSound, 'submarine');
  assert.equal(query.doneVolume, 20);
  await reply(query);
  await openNotify();
  assert.equal(await page.locator(sound('notifyNeedsYouSound')).inputValue(), 'ping');
  assert.equal(await page.locator(sound('notifyDoneSound')).inputValue(), 'submarine');
  assert.equal(await page.locator(volume('notifyNeedsYouVolume')).inputValue(), '35');
  assert.equal(await page.locator(volume('notifyDoneVolume')).inputValue(), '20');
  console.log('  ✓ 重载后查询和显示保留两类配置');

  const beforeDenied = (await messages('notifyTest')).length;
  await page.evaluate(() => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'notifyAuth', state: 'denied' } })));
  await page.locator('#settings .notify-denied').waitFor();
  await page.locator('[data-action="notify-test"]').click();
  assert.equal((await messages('notifyTest')).length, beforeDenied, '拒绝权限时不声称测试已发送');
  assert.ok((await messages('openNotificationSettings')).length >= 1, '测试按钮打开现有系统权限设置');
  await page.screenshot({ path: path.join(SHOTS, `${engine}-notify-permission-denied.png`), fullPage: true });
  assert.deepEqual(errors, [], '页面无 JavaScript 异常');
  console.log('  ✓ 权限拒绝时沿用系统设置引导，截图与页面异常检查完成');
} catch (e) {
  failed = e;
  console.error(`✗ ${engine}: ${e.stack || e}`);
  try { console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').split('\n').slice(-30).join('\n')); } catch {}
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
console.log(`E2E（notify-sound，${engine}，真实 loomd）通过`);
