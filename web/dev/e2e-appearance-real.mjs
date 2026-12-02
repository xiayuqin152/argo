#!/usr/bin/env node
// 界面外观在真实 loomd 提供的页面上：CSP 下的首屏、真实终端、检查点差异页。
// 假的只有 Mac 原生桥（Linux 没有 WKWebView）；loomd、ptyd、HTTP API、页面模块和两个浏览器引擎都是真的。
//
//   首屏      localStorage 里是「亮色」时，页面在第一次绘制之前就是亮色（loomd 的 CSP 只放行同源脚本，
//             阻塞脚本 /js/appearance-boot.js 要在这个 CSP 下照样跑）；没有 CSP 违规；
//             「跟随系统」按系统偏好定首屏
//   终端      真实 bash 里打出的 ANSI 色，切外观 / 选配色后 xterm 立即换色，渲染出来的画布底色跟着变
//   差异页    检查点的「恢复」确认页里的文件差异（增/删/块头）在亮色下可读，暗/亮各一张图
//
//   node web/dev/e2e-appearance-real.mjs --engine both [--loomd PATH] [--shots DIR] [--keep]
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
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
const SHOTS = shotsDir(argv, '/tmp/loom-appearance-real');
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
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `loom-appearance-real-${engine}-`)));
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

  // A git project with one checkpoint and a few edits since: the 恢复 plan shows a real diff.
  const root = path.join(env.HOME, 'project');
  const git = (...args) => spawnSync('git', args, { cwd: root, env, encoding: 'utf8' });
  fs.mkdirSync(root);
  git('init', '-q', '-b', 'main'); git('config', 'user.name', 'Test'); git('config', 'user.email', 'test@example.com');
  fs.writeFileSync(path.join(root, 'main.go'), 'package main\n\nimport "fmt"\n\nfunc main() {\n\tfmt.Println("v1")\n\tfmt.Println("unchanged")\n}\n');
  git('add', '-A'); git('commit', '-qm', 'init');
  const ws = await createProjectFixture(api, 'appearance', [root]);
  const checkpoint = (await api(`/api/checkpoints?ws=${ws.id}`, {}))?.checkpoint;
  assert.ok(checkpoint, '创建检查点');
  fs.writeFileSync(path.join(root, 'main.go'), 'package main\n\nimport "fmt"\n\nfunc main() {\n\tfmt.Println("v2")\n\tfmt.Println("unchanged")\n\tfmt.Println("added")\n}\n');
  const shell = await api('/api/terminals', { ws: ws.id, cwd: root, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'shell', context: 'root:' + root });

  const pw = await loadPlaywright();
  browser = await launch(pw);
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 1, colorScheme: 'dark' });
  // 页面从 sessionStorage 取一次性种子：只在第一次加载时写入 localStorage，
  // 之后的刷新读设置页自己写下的值。
  await context.addInitScript(() => {
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.__native = [];
    window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__native.push(JSON.parse(JSON.stringify(m))); } } } };
    window.loom = { shell: { build: 1, caps: ['appearance', 'browser.dark.appearance'] } };
    const seed = sessionStorage.getItem('__seed');
    if (seed) { localStorage.setItem('loom.settings', seed); sessionStorage.removeItem('__seed'); }
    window.__violations = [];
    document.addEventListener('securitypolicyviolation', (e) => window.__violations.push(`${e.violatedDirective} ${e.blockedURI}`));
    // data-theme at every frame the browser draws before the page's own
    // modules have run (main.js sets dataset.ready): the first paint must
    // already be the chosen look.
    window.__frames = [];
    (function tick() {
      const root = document.documentElement;
      if (root) window.__frames.push(root.getAttribute('data-theme'));
      if (!root || root.dataset.ready !== '1') requestAnimationFrame(tick);
    })();
  });
  // The page's modules arrive late, so any frame drawn meanwhile shows what the blocking script chose.
  await context.route('**/js/main.js*', async (route) => { await sleep(700); await route.continue(); });
  const page = await context.newPage();
  const errors = [];
  // A deliberate reload cancels the page's in-flight reads; WebKit reports each
  // as 「… due to access control checks」. Only that message, and only while
  // loading (or just after), is not a page error.
  let navigatingUntil = 0;
  page.on('pageerror', (e) => {
    if (Date.now() < navigatingUntil && /due to access control checks\.?$/.test(String(e.message))) return;
    errors.push(String(e.message));
  });
  const ev = (js) => page.evaluate(js);
  const open = async (seed) => {
    navigatingUntil = Infinity;
    try {
      if (seed !== undefined) await page.evaluate((s) => sessionStorage.setItem('__seed', s), seed).catch(() => {});
      await page.goto(`${url}/?t=${encodeURIComponent(token)}`, { waitUntil: 'commit' });
      await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 60000 });
    } finally { navigatingUntil = Date.now() + 2000; }
  };
  const theme = () => ev(`document.documentElement.getAttribute('data-theme')`);
  const shot = (name) => page.screenshot({ path: path.join(SHOTS, `${engine}-${name}.png`) });
  const paneBg = () => ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.options.theme.background`);
  const settingsHidden = () => ev(`document.querySelector('#settings')?.hidden !== false`);
  const openSettings = async () => {
    if (await settingsHidden()) await ev(`window.loom.command('settingsPanel')`);
    await page.locator('#settings .settings-tab[data-cat="appearance"]').click();
  };
  const closeSettings = async () => {
    if (!(await settingsHidden())) {
      await page.keyboard.press('Escape');
      // feat/theme-picker-preview: Escape in a scheme option cancels its
      // preview and keeps 设置 open; the back button then leaves the page.
      await sleep(100);
      if (!(await settingsHidden())) await page.locator('#settings .settings-back').click();
    }
    await until(settingsHidden, '设置关闭', 5000);
  };
  const pickAppearance = async (mode) => {
    await openSettings();
    await page.locator(`#settings button[data-key="uiAppearance:${mode}"]`).click();
    await sleep(200);
  };
  const flashFree = async (want) => {
    const frames = await ev('window.__frames');
    assert.ok(frames.length >= 2 && frames.every((v) => v === want), `页面模块跑起来之前画出的每一帧 data-theme 都该是 ${want}：${JSON.stringify(frames)}`);
  };

  console.log(`== ${engine}: 私有 loomd ${url}`);
  // ---- 首屏：CSP 下的阻塞脚本 ----
  const served = await fetch(`${url}/`, { headers: { Authorization: `Bearer ${token}` } });
  const html = await served.text();
  const csp = served.headers.get('content-security-policy') || '';
  const bootMatch = html.match(/<script>([\s\S]*?data-theme[\s\S]*?)<\/script>/);
  assert.ok(bootMatch, `页面内联外观启动脚本：${html.slice(0, 900)}`);
  assert.doesNotMatch(html, /<script src="\/js\/appearance-boot\.js/, '外观启动脚本不再发外部请求');
  assert.ok(html.indexOf(bootMatch[0]) < html.indexOf('rel="stylesheet"'), '内联启动脚本在所有样式表之前');
  assert.match(csp, /script-src[^;]*'self'/, 'CSP 放行同源脚本');
  assert.ok((csp.match(/'sha256-[A-Za-z0-9+/=]+'/g) || []).length >= 2, `CSP 用 sha256 哈希放行内联启动脚本和 importmap：${csp}`);
  assert.doesNotMatch(csp, /script-src[^;]*unsafe-inline/, 'CSP 不放行 unsafe-inline');
  console.log('  ✓ 页面内联外观启动脚本，CSP 用 sha256 哈希精确放行');

  await open();
  assert.equal(await theme(), 'dark', '没有设置时是暗色');
  await flashFree('dark');
  console.log('  ✓ 默认暗色：模块加载前画出的每一帧都是 dark');

  await open(JSON.stringify({ uiAppearance: 'light' }));
  assert.equal(await theme(), 'light');
  await flashFree('light');
  assert.deepEqual(await ev('window.__violations'), [], '没有 CSP 违规');
  assert.equal(await ev(`getComputedStyle(document.body).backgroundColor`), 'rgb(241, 241, 243)');
  console.log('  ✓ 存的是亮色：模块加载前画出的每一帧都是 light，body 背景是亮色令牌，无 CSP 违规');

  await page.emulateMedia({ colorScheme: 'light' });
  await open(JSON.stringify({ uiAppearance: 'system' }));
  assert.equal(await theme(), 'light', '跟随系统 + 系统亮色');
  await flashFree('light');
  await page.emulateMedia({ colorScheme: 'dark' });
  await until(async () => (await theme()) === 'dark', '系统变暗后页面跟着变暗');
  console.log('  ✓ 「跟随系统」：首屏按系统偏好，系统变化时实时跟随');

  // ---- 真实终端 ----
  await page.emulateMedia({ colorScheme: 'dark' });
  await open(JSON.stringify({ uiAppearance: 'dark' }));
  await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})?.term`).catch(() => false), '终端窗格', 30000).catch(async () => {
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})?.term`), '终端窗格', 30000);
  });
  const printf = 'printf "\\033[1;34msvc-api\\033[0m \\033[32mmain\\033[0m $ go test\\n\\033[32mok\\033[0m  billing  0.3s\\n\\033[31mFAIL\\033[0m server \\033[33m(2 warnings)\\033[0m\\n\\033[40m 40 \\033[41m 41 \\033[42m 42 \\033[43m 43 \\033[44m 44 \\033[45m 45 \\033[46m 46 \\033[47m 47 \\033[0m\\n"\r';
  await api(`/api/terminals/${shell.id}/input`, { data: printf });
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(shell.id)}).term.buffer.active.getLine(0) && [...Array(10).keys()].some((i) => __loom.term.paneOf(${JSON.stringify(shell.id)}).term.buffer.active.getLine(i)?.translateToString().includes('FAIL'))`), '终端里有真实 bash 的彩色输出');
  assert.equal(await paneBg(), '#141414', '暗色：Argo 默认暗色配色');
  await shot('real-terminal-dark');
  await pickAppearance('light');
  await until(async () => (await paneBg()) === '#ffffff', '终端立即换成亮色槽');
  assert.equal(await theme(), 'light');
  assert.equal(await ev(`getComputedStyle(document.querySelector('.pane .xterm')).backgroundColor`), 'rgb(255, 255, 255)');
  await closeSettings();
  await sleep(500);
  await shot('real-terminal-light');
  await openSettings();
  await page.locator('#settings button[data-key="termThemeLight:github-light"]').click();
  await until(async () => (await paneBg()) === '#ffffff' || (await paneBg()) === '#fff', 'GitHub Light 的画布是白色（与 Argo 默认亮色相同）');
  await page.locator('#settings button[data-key="termThemeLight:solarized-light"]').click();
  await until(async () => (await paneBg()) === '#fdf6e3', '亮色槽选 Solarized Light 后终端立即换色');
  assert.equal(await ev(`getComputedStyle(document.querySelector('.pane .xterm')).backgroundColor`), 'rgb(253, 246, 227)', '窗格背景跟着画布');
  await page.locator('#settings button[data-key="termThemeLight:argo-light"]').click();
  await until(async () => (await paneBg()) === '#ffffff', '回到 Argo 默认亮色');
  await closeSettings();
  console.log('  ✓ 真实终端：切到亮色、选配色后 xterm 立即换色，画布背景跟着变');

  // ---- 差异页 ----
  const scan = async (what) => {
    const bad = await ev(`(() => {
      const root = document.querySelector('#overlays .dialog'); if (!root) return ['没有对话框'];
      const lin = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; };
      const parse = (c) => { const m = String(c).match(/(?:rgba?|color)\\(([^)]+)\\)/); const p = m[1].replace('srgb', '').split(/[ ,/]+/).filter(Boolean).map(Number); const s = String(c).startsWith('color(') ? p.map((v) => v * 255) : p; return { r: s[0], g: s[1], b: s[2], a: p.length > 3 ? p[3] : 1 }; };
      const over = (t, u) => ({ r: t.r * t.a + u.r * (1 - t.a), g: t.g * t.a + u.g * (1 - t.a), b: t.b * t.a + u.b * (1 - t.a), a: 1 });
      const lum = (c) => 0.2126 * lin(c.r) + 0.7152 * lin(c.g) + 0.0722 * lin(c.b);
      const out = [];
      for (const el of root.querySelectorAll('.ck-diff pre span, .ck-diff pre, .ck-file-name, .ck-summary, h2')) {
        if (!el.getClientRects().length || !(el.textContent || '').trim()) continue;
        let bg = { r: 255, g: 255, b: 255, a: 1 };
        const chain = []; for (let e = el; e; e = e.parentElement) chain.push(parse(getComputedStyle(e).backgroundColor));
        for (const c of chain.reverse()) if (c.a > 0) bg = over(c, bg);
        const fg = over(parse(getComputedStyle(el).color), bg);
        const [hi, lo] = [lum(fg), lum(bg)].sort((a, b) => b - a);
        const ratio = (hi + 0.05) / (lo + 0.05);
        if (ratio < 4.5) out.push(el.className + ' "' + el.textContent.trim().slice(0, 20) + '" ' + ratio.toFixed(2));
      }
      return out;
    })()`);
    assert.deepEqual(bad, [], `${what}：差异页文字对比度低于 4.5 : ${JSON.stringify(bad)}`);
  };
  const diff = async (look) => {
    await ev(`window.loom.command('checkpointList')`);
    await until(() => ev(`document.querySelectorAll('.ck-row').length >= 1`), '检查点列表');
    await shot(`checkpoint-list-${look}`);
    await ev(`[...document.querySelector('.ck-row').querySelectorAll('button')].find((b) => b.textContent.includes('恢复')).click()`);
    await until(() => ev(`document.querySelector('#overlays .dialog .ck-file')`), '恢复确认页', 30000);
    await ev(`document.querySelector('#overlays .dialog .ck-file .ck-file-name').click()`);
    await until(() => ev(`document.querySelector('#overlays .dialog .ck-diff pre')`), '文件差异展开');
    const text = await ev(`document.querySelector('#overlays .dialog .ck-diff pre').textContent`);
    assert.ok(text.includes('-\tfmt.Println("v1")') && text.includes('+\tfmt.Println("v2")'), `差异内容：${text}`);
    const colors = await ev(`(() => { const c = (cls) => { const e = document.querySelector('#overlays .dialog .ck-diff .' + cls); return e ? getComputedStyle(e).color : null; }; const p = document.createElement('span'); document.body.append(p); const tok = (v) => { p.style.color = 'var(' + v + ')'; return getComputedStyle(p).color; }; const r = { add: c('ck-dl-add'), del: c('ck-dl-del'), addTok: tok('--data-add'), delTok: tok('--data-del') }; p.remove(); return r; })()`);
    assert.equal(colors.add, colors.addTok, '增加行用 --data-add');
    assert.equal(colors.del, colors.delTok, '删除行用 --data-del');
    await shot(`checkpoint-diff-${look}`);
    await scan(look);
    await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
    await until(() => ev(`!document.querySelector('#overlays .dialog')`), '对话框关闭');
  };
  await pickAppearance('dark');
  await closeSettings();
  await diff('dark');
  await pickAppearance('light');
  await closeSettings();
  await diff('light');
  console.log('  ✓ 检查点差异页：暗/亮两种外观，增删行用数据令牌，文字对比度 ≥ 4.5');

  assert.deepEqual(errors, [], '页面无 JavaScript 异常');
  assert.deepEqual(await ev('window.__violations'), [], '没有 CSP 违规');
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
console.log(`E2E（appearance-real，${engine}，真实 loomd）通过`);
