#!/usr/bin/env node
// feat/custom-shortcuts: 全局快捷键自定义的真实浏览器 E2E。
//
// 驱动 web/dev/mock.mjs（私有 HOME，不碰真实 daemon），在 Chromium 和
// WebKit 上验证同一条链路：设置 › 键盘快捷键 的改键/冲突/清除/恢复默认、
// 页面真实按键按新映射派发、持久化（含 reload）、以及给 Mac 壳的
// shortcutOverrides bridge 消息。
//
//   node web/dev/e2e-custom-shortcuts.mjs [--engine chromium|webkit|both]
//   ... [--shots DIR] [--keep]
// WebKit 需要 /tmp/mac_perf-wk 的私有 Playwright/WPE 环境；不可用时失败退出，
// 不静默跳过。
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINE = opt('--engine', 'chromium');
const ENGINES = ENGINE === 'both' ? ['chromium', 'webkit'] : [ENGINE];
const SHOTS = opt('--shots', '/tmp/loom-custom-shortcuts-e2e');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${ENGINE}`);
if (ENGINES.length > 1) {
  const shared = argv.filter((a) => a !== '--both');
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  let code = 0;
  for (const engine of ENGINES) {
    const args = shared.includes('--engine')
      ? shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a))
      : [...shared, '--engine', engine];
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}
const engine = ENGINES[0];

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
  const home = process.env.HOME || os.homedir();
  const chrome = process.env.LOOM_CHROME
    || path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  try { return await pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] }); }
  catch (e) { throw new Error('Chromium 环境不可用：' + e.message.split('\n')[0]); }
}

const home = fs.mkdtempSync(path.join(os.tmpdir(), `loom-shortcuts-${engine}-`));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

let browser = null;
const results = [];
const ok = (cond, msg) => { assert.ok(cond, '断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
let failed = null;
let shotSeq = 0;
async function shot(page, name) {
  try { await page.screenshot({ path: path.join(SHOTS, `${engine}-${String(++shotSeq).padStart(2, '0')}-${name}.png`) }); }
  catch { /* 截图是证据，不是断言 */ }
}

try {
  const project = await createProjectFixture((p, b, m) => apiPost(p, b, m), 'shortcuts', [roots.api, roots.web], { focus: [roots.api] });
  const pw = await loadPlaywright();
  browser = await launch(pw);
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
  // 模拟 Mac 壳：MacIntel 平台（⌘ 走 Meta），并记录页面发给壳的桥消息。
  await context.addInitScript(() => {
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.__nativeMessages = [];
    window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__nativeMessages.push(JSON.parse(JSON.stringify(m))); } } } };
    window.loom = { shell: { build: 1, caps: ['shortcut.overrides'] } };
  });
  const page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', (e) => pageErrors.push(String(e)));
  page.on('console', (m) => { if (m.type() === 'error') pageErrors.push('console: ' + m.text() + ' ' + m.location().url); });
  const ev = (js) => page.evaluate(js);
  const until = async (js, what, ms = 15000) => {
    const end = Date.now() + ms;
    let last;
    while (Date.now() < end) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(50);
    }
    throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 200)}）`);
  };

  await page.goto(`${BASE}/?t=${encodeURIComponent(info.token)}`, { waitUntil: 'commit' });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(project.id)}`, '进入项目工作区');

  console.log(`== ${engine}: 1. 设置里列出命令与当前快捷键`);
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!!document.querySelector('#settings:not([hidden]) .settings-tab')`, '设置页打开');
  await page.locator('.settings-tab[data-cat="shortcuts"]').click();
  await until(`document.querySelectorAll('#settings-panel-shortcuts [data-cmd-row]').length > 30`, '列出全部命令行');
  // 分类在导航里只出现一次，且没有渲染出字面 null/undefined。
  ok(await ev(`document.querySelectorAll('.settings-nav .settings-tab[data-cat="shortcuts"]').length === 1`), '键盘快捷键分类只注册一次');
  ok(await ev(`!document.querySelector('#settings-panel-shortcuts').textContent.match(/\\b(null|undefined)\\b/)`), '面板没有字面 null/undefined');
  ok(await ev(`!!document.querySelector('[data-cmd-row="newTerminal"] .key kbd')`), '带快捷键的命令显示当前键');
  // integ 新增的浮动终端命令（Mod+Shift+J）也被同一张表枚举并可改键。
  ok(await ev(`!!document.querySelector('[data-cmd-row="floatingTerminal"] .key kbd')`), '列出 integ 新增的浮动终端命令及其默认键');
  ok(await ev(`[...document.querySelectorAll('#settings-panel-shortcuts [data-cmd-row]')].some((r) => r.querySelector('.sc-empty'))`), '没有默认键的命令显示「无快捷键」');
  // 设置搜索（DOM 即索引）能按命令名筛到行。
  await ev(`(() => { const q = document.querySelector('.settings-search'); q.focus(); q.value = ''; })()`);
  await page.keyboard.type('新建终端');
  await sleep(200);
  ok(await ev(`!document.querySelector('#settings-panel-shortcuts [data-cmd-row="newTerminal"].set-miss') && !!document.querySelector('#settings-panel-shortcuts [data-cmd-row="newTerminal"]')`), '设置搜索按命令名筛到「新建终端」行');
  await page.keyboard.press('Escape');
  await until(`document.querySelector('.settings-search').value === ''`, 'Esc 清空搜索');
  await shot(page, 'shortcuts-list');

  console.log(`== ${engine}: 2. 改键并持久化，同步 Mac 壳，真实按键按新映射派发`);
  await ev(`__loom.app.settings.__nativeBefore = JSON.stringify(__loom.app.settings.customShortcuts || {})`);
  await page.locator('[data-cmd-row="toggleSidebar"] button:has-text("改键")').click();
  await until(`document.querySelector('[data-capture="toggleSidebar"].sc-capture')`, '进入改键捕获态');
  await page.keyboard.press('Meta+Shift+Y');
  await until(`__loom.app.settings.customShortcuts?.toggleSidebar === 'Mod+Shift+Y'`, '新快捷键写入设置');
  ok(await ev(`document.querySelector('[data-cmd-row="toggleSidebar"] .key kbd')?.textContent.includes('⇧')`), '设置行显示新键');
  ok(await ev(`[...document.querySelectorAll('[data-cmd-row="toggleSidebar"] button')].some((b) => b.textContent.includes('恢复默认'))`), '改过的行出现「恢复默认」');
  await until(`window.__nativeMessages.some((m) => m.type === 'shortcutOverrides' && m.overrides?.toggleSidebar === 'Mod+Shift+Y')`, '桥消息 shortcutOverrides 发给 Mac 壳');
  // 关闭设置后，真实按下新键要切换侧栏（commands.js 按覆盖后的 keys 派发）。
  await ev(`document.querySelector('.settings-back').click()`);
  await until(`document.getElementById('settings').hidden`, '设置关闭');
  await ev(`document.body.focus()`);
  const before = await ev(`__loom.app.ui.sidebarHidden`);
  await page.keyboard.press('Meta+Shift+Y');
  await until(`__loom.app.ui.sidebarHidden === ${!before}`, '新快捷键实际切换了侧栏');
  await page.keyboard.press('Meta+Shift+Y');
  await until(`__loom.app.ui.sidebarHidden === ${before}`, '再按一次切回');
  // 命令面板的键位标签也读同一份有效 keys（三表面一致）。
  await ev(`import('/js/palette.js').then((m) => m.openPalette('shortcuts'))`);
  await until(`!!document.querySelector('.palette')`, '快捷键一览打开');
  ok(await ev(`[...document.querySelectorAll('.palette [role=option]')].some((li) => li.textContent.includes('显示/隐藏侧栏') && li.textContent.includes('⇧') && li.textContent.includes('⌘'))`), '命令面板显示改后的 ⌘⇧ 标签');
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('.palette')`, '关闭面板');
  await shot(page, 'rebind-dispatches');

  console.log(`== ${engine}: 3. 冲突明确提示，用户选择后占用者让出`);
  await ev(`window.loom.command('settingsPanel')`);
  await page.locator('.settings-tab[data-cat="shortcuts"]').click();
  await until(`document.querySelectorAll('#settings-panel-shortcuts [data-cmd-row]').length`, '快捷键分类可见');
  // newTerminal 默认 ⌘T；把它改到 toggleSidebar 当前的 ⌘⇧Y。
  await page.locator('[data-cmd-row="newTerminal"] button:has-text("改键")').click();
  await page.keyboard.press('Meta+Shift+Y');
  await until(`!!document.querySelector('.sc-conflict-pop')`, '弹出冲突选择（行内弹层，不是屏幕中央模态框）');
  ok(await ev(`document.querySelector('.sc-conflict-pop').textContent.includes('toggleSidebar') === false && document.querySelector('.sc-conflict-pop').textContent.includes('显示/隐藏侧栏')`), '冲突弹层说的是占用命令的中文名');
  await shot(page, 'conflict-popover');
  await page.locator('.sc-conflict-pop button.primary').click();
  await until(`!document.querySelector('.sc-conflict-pop')`, '弹层关闭');
  ok(await ev(`__loom.app.settings.customShortcuts.newTerminal === 'Mod+Shift+Y'`), 'newTerminal 接管 ⌘⇧Y');
  ok(await ev(`__loom.app.settings.customShortcuts.toggleSidebar === null`), '原占用者 toggleSidebar 让出（清除）');
  ok(await ev(`!!document.querySelector('[data-cmd-row="toggleSidebar"] .sc-empty')`), '让出的行显示无快捷键');

  console.log(`== ${engine}: 3b. 冲突弹层点取消，什么都不改`);
  const snapshot = await ev(`JSON.stringify(__loom.app.settings.customShortcuts)`);
  // 此时 ⌘⇧Y 被 newTerminal 占着（步骤 3 的接管结果），改到它必冲突。
  await page.locator('[data-cmd-row="splitTerminal"] button:has-text("改键")').click();
  await page.keyboard.press('Meta+Shift+Y');
  await until(`!!document.querySelector('.sc-conflict-pop')`, '再次出现冲突弹层');
  await page.locator('.sc-conflict-pop button:has-text("取消")').click();
  await until(`!document.querySelector('.sc-conflict-pop')`);
  ok(await ev(`JSON.stringify(__loom.app.settings.customShortcuts) === ${JSON.stringify(snapshot)}`), '取消后覆盖层无变化');

  console.log(`== ${engine}: 4. 校验：纯 Shift 拒绝；macOS 保留键拒绝`);
  await page.locator('[data-cmd-row="overview"] button:has-text("改键")').click();
  await until(`document.querySelector('[data-capture="overview"].sc-capture')`, 'overview 进入捕获态');
  await page.keyboard.press('Shift+KeyP');
  await sleep(100);
  ok(await ev(`!!document.querySelector('[data-capture="overview"].sc-capture') && document.querySelector('[data-capture="overview"] .sc-hint').textContent.length > 0`), '纯 Shift 被拒绝并提示，仍在捕获态');
  await page.keyboard.press('Meta+KeyQ');
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('留给'))`, 'macOS 保留键 ⌘Q 被拒绝并 toast 说明');
  ok(await ev(`__loom.app.settings.customShortcuts.overview === undefined`), 'overview 没有被绑定');
  await page.keyboard.press('Escape');
  await until(`!document.querySelector('[data-capture="overview"].sc-capture')`, 'Esc 退出捕获态');

  console.log(`== ${engine}: 5. 清除与恢复默认（单行 + 全部）`);
  await page.locator('[data-cmd-row="newTerminal"] button:has-text("清除")').click();
  await until(`__loom.app.settings.customShortcuts.newTerminal === null`, '清除后该命令无键');
  ok(await ev(`!!document.querySelector('[data-cmd-row="newTerminal"] .sc-empty')`), '清除行显示无快捷键');
  await page.locator('[data-cmd-row="newTerminal"] button:has-text("恢复默认")').click();
  await until(`__loom.app.settings.customShortcuts.newTerminal === undefined`, '单行恢复默认：覆盖条目移除');
  ok(await ev(`document.querySelector('[data-cmd-row="newTerminal"] .key kbd')`), '默认键重新显示');
  await page.locator('#settings-panel-shortcuts button', { hasText: '恢复全部默认' }).click();
  await until(`JSON.stringify(__loom.app.settings.customShortcuts) === '{}'`, '全部恢复默认：覆盖层清空');
  ok(await ev(`[...document.querySelectorAll('#settings-panel-shortcuts button')].find((b) => b.textContent.includes('恢复全部默认'))?.disabled`), '无覆盖时「恢复全部默认」禁用');

  console.log(`== ${engine}: 6. 持久化：reload 后覆盖层仍生效`);
  // 全部恢复默认后 ⇧⌘Y 空闲（toggleSidebar 已回到默认 ⇧⌘B），直接绑定不触发冲突。
  await page.locator('[data-cmd-row="toggleSidebar"] button:has-text("改键")').click();
  await page.keyboard.press('Meta+Shift+Y');
  await until(`__loom.app.settings.customShortcuts.toggleSidebar === 'Mod+Shift+Y'`, '再次改键写入');
  await page.reload({ waitUntil: 'commit' });
  await until(`document.documentElement.dataset.ready === '1'`, 'reload 后页面就绪', 30000);
  ok(await ev(`__loom.app.settings.customShortcuts.toggleSidebar === 'Mod+Shift+Y'`), 'reload 后设置保留');
  await ev(`window.loom.command('settingsPanel')`);
  await page.locator('.settings-tab[data-cat="shortcuts"]').click();
  await until(`document.querySelector('[data-cmd-row="toggleSidebar"] .key kbd')?.textContent.includes('⇧')`, 'reload 后设置行显示改后的键');
  await until(`window.__nativeMessages.filter((m) => m.type === 'shortcutOverrides').length >= 1`, 'reload 后重新同步 Mac 壳菜单');
  await shot(page, 'after-reload');

  console.log(`== ${engine}: 7. 标点键完整捕获、存储、壳同步和实际派发`);
  for (const [code, key] of [
    ['BracketLeft', '['], ['BracketRight', ']'], ['Minus', '-'], ['Equal', '='],
    ['Backslash', '\\'], ['Comma', ','], ['Period', '.'], ['Slash', '/'],
    ['Backquote', '`'], ['Semicolon', ';'], ['Quote', "'"],
  ]) {
    const spec = `Mod+Alt+${key}`;
    await page.locator('[data-cmd-row="toggleSidebar"] button:has-text("改键")').click();
    await page.keyboard.press(`Meta+Alt+${code}`);
    await until(`__loom.app.settings.customShortcuts.toggleSidebar === ${JSON.stringify(spec)}`, `${code} 捕获为字符主键`);
    await until(`window.__nativeMessages.some((m) => m.type === 'shortcutOverrides' && m.overrides?.toggleSidebar === ${JSON.stringify(spec)})`, `${code} 同步壳菜单`);
    await ev(`document.querySelector('.settings-back').click()`);
    await until(`document.getElementById('settings').hidden`, '设置关闭');
    await ev(`document.body.focus()`);
    const hidden = await ev(`__loom.app.ui.sidebarHidden`);
    await page.keyboard.press(`Meta+Alt+${code}`);
    await until(`__loom.app.ui.sidebarHidden === ${!hidden}`, `${code} 按新映射派发`);
    ok(true, `${code} 标点主键完成捕获、壳同步和实际派发`);
    await ev(`window.loom.command('settingsPanel')`);
    await page.locator('.settings-tab[data-cat="shortcuts"]').click();
  }

  // Each punctuation default can be captured again for its original command.
  for (const [id, code, spec] of [
    ['browserBack', 'BracketLeft', 'Mod+['], ['browserForward', 'BracketRight', 'Mod+]'],
    ['browserZoomOut', 'Minus', 'Mod+-'], ['browserZoomIn', 'Equal', 'Mod+='],
    ['settingsPanel', 'Comma', 'Mod+,'],
  ]) {
    await page.locator(`[data-cmd-row="${id}"] button:has-text("改键")`).click();
    await page.keyboard.press(`Meta+${code}`);
    await until(`__loom.app.settings.customShortcuts[${JSON.stringify(id)}] === ${JSON.stringify(spec)}`, `${id} 可设回默认标点键`);
    ok(true, `${id} 可重新捕获默认 ${spec}`);
  }
  await page.reload({ waitUntil: 'commit' });
  await until(`document.documentElement.dataset.ready === '1'`, '标点覆盖 reload 后页面就绪', 30000);
  ok(await ev(`__loom.app.settings.customShortcuts.toggleSidebar === "Mod+Alt+'"`), '标点覆盖 reload 往返不丢失');

  console.log(`== ${engine}: 8. 编辑与导航主键捕获并同步给 Mac 菜单`);
  await ev(`window.loom.command('settingsPanel')`);
  await page.locator('.settings-tab[data-cat="shortcuts"]').click();
  for (const code of ['Backspace', 'Delete', 'Home', 'End', 'PageUp', 'PageDown']) {
    await page.locator('[data-cmd-row="toggleSidebar"] button:has-text("改键")').click();
    await page.keyboard.press(`Meta+${code}`);
    const spec = `Mod+${code[0]}${code.slice(1).toLowerCase()}`;
    await until(`__loom.app.settings.customShortcuts.toggleSidebar === ${JSON.stringify(spec)} || !!document.querySelector('.sc-conflict-pop')`, `${code} 捕获或提示现有占用`);
    if (await page.locator('.sc-conflict-pop').count()) await page.locator('.sc-conflict-pop button.primary').click();
    await until(`__loom.app.settings.customShortcuts.toggleSidebar === ${JSON.stringify(spec)}`, `${code} 捕获并保留`);
    await until(`window.__nativeMessages.some((m) => m.type === 'shortcutOverrides' && m.overrides?.toggleSidebar === ${JSON.stringify(spec)})`, `${code} 已同步菜单覆盖`);
    ok(true, `${code} 页面捕获和 Mac 桥消息一致`);
  }
  await shot(page, 'punctuation-and-navigation');

  if (pageErrors.length) throw new Error('页面错误：\n' + pageErrors.slice(0, 5).join('\n'));
  console.log(`E2E（custom-shortcuts / ${engine}）通过（${results.length} 项断言）`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot(await contextOrPage(page), 'failure'); } catch { /* ignore */ }
} finally {
  try { await browser?.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  mock.kill('SIGTERM');
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  process.exit(failed ? 1 : 0);
}
function contextOrPage(p) { return p; }
