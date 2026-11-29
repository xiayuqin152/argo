#!/usr/bin/env node
// 「在 Mac 上打开」 E2E (workspace menu, file path menu, 设置 › 外部 App)
// against web/dev/mock.mjs in a private HOME, on Chromium and on Playwright
// WebKit (the Mac shell's engine). The Mac shell is simulated before page
// scripts (window.webkit + window.loom.shell caps), so the page sees exactly
// what the real shell would announce:
//   - the workspace menu offers installed VS Code/Zed/custom apps, hides an
//     uninstalled Cursor, and says 仅本地 for Finder on a remote host;
//   - a remote open posts `openInApp {hostID, appId, paths}`, and the shell's
//     ssh-alias failure reaches the user as a toast;
//   - switching the host to local enables Finder and drops the Remote SSH note;
//   - the file path menu offers 在 Finder 中显示 for a file and opens its path;
//   - 设置 › 外部 App lists installed state, keeps a shell-side validation
//     error inline, saves a custom app, and the workspace menu then offers it.
//   node web/dev/e2e-open-in-app.mjs [--engine chromium|webkit|both] [--loomd <unused>] [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-open-in-app/e2e'));
fs.mkdirSync(SHOTS, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const HOST = '11111111-1111-1111-1111-111111111111';

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-open-in-app-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json', Origin: BASE };
const api = async (method, p, body) => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};
const fixture = (p, body, method) => api(method || 'POST', p, body);
const ws = await createProjectFixture(fixture, 'oia', [roots.api, roots.web], { focus: [roots.api] });

const errors = [];
let failed = null;

for (const engine of ENGINES) {
  const checks = [];
  const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log(`  ✓ ${engine}：${msg}`); };
  let browser = null;
  let step = 0;
  try {
    browser = await launchEngine(engine);
    const page = await browser.connect();
    page.on('Runtime.exceptionThrown', (p) => errors.push(`[${engine}] exception: ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
    await page.send('Runtime.enable');
    await page.send('Page.enable');
    await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
    await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
    await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  if (window !== window.top) return;
  const HOST = ${JSON.stringify(HOST)};
  window.__HOST = HOST;
  window.__hostKind = 'remote';
  window.__posts = [];
  window.__opens = [];
  window.__saved = [];
  window.__customs = [{ id: 'custom-subl0001', label: 'Sublime', command: '/usr/local/bin/subl', installed: true, custom: true }];
  window.__reply = (m) => window.dispatchEvent(new CustomEvent('loom:native', { detail: m }));
  const apps = () => [
    { id: 'vscode', label: 'VS Code', command: '/usr/local/bin/code', installed: true, remote: 'vscode' },
    { id: 'cursor', label: 'Cursor', installed: false, remote: 'vscode' },
    { id: 'zed', label: 'Zed', command: '/usr/local/bin/zed', installed: true, remote: 'zed' },
    { id: 'finder', label: 'Finder', installed: true },
    ...window.__customs,
  ];
  window.loom = { shell: { build: 3300, caps: ['open.in.apps'] } };
  window.loomNative = { hostID: HOST, hosts: [{ id: HOST, name: 'devbox', kind: 'remote', state: 'online', message: '', attempt: 0, max: 3, address: '192.0.2.3', browserViaDevMachine: false }] };
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push(m);
    if (m.type === 'openInAppsQuery' || m.type === 'openInAppsSave') {
      if (m.type === 'openInAppsSave') {
        if (window.__rejectSave) { window.__reply({ type: 'openInApps', id: m.id, apps: apps(), error: window.__rejectSave }); return; }
        window.__saved = (m.apps || []).map((a, i) => ({ id: 'custom-' + String(i + 1).padStart(8, '0'), label: a.label, command: a.command, installed: true, remote: '', custom: true }));
        window.__customs = window.__saved;
      }
      setTimeout(() => window.__reply({ type: 'openInApps', id: m.id, apps: apps() }), 0);
    } else if (m.type === 'openInApp') {
      window.__opens.push(m);
      setTimeout(() => window.__reply(window.__openFail
        ? { type: 'openInAppResult', id: m.id, ok: false, message: window.__openFail }
        : { type: 'openInAppResult', id: m.id, ok: true }), 0);
    }
  } } } };
})();` });

    const ev = (js) => page.evaluate(js);
    const until = async (js, msg, timeout = 20000) => {
      const t0 = Date.now();
      let last;
      while (Date.now() - t0 < timeout) {
        try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(80);
      }
      throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
    };
    const shot = async (name) => {
      const r = await page.send('Page.captureScreenshot', { format: 'png' });
      const file = path.join(SHOTS, `${engine}-${String(++step).padStart(2, '0')}-${name}.png`);
      fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
      console.log('  📷', file);
    };
    const contextAt = (sel) => ev(`(() => { const el = document.querySelector(${JSON.stringify(sel)}); if (!el) return false;
      const r = el.getBoundingClientRect();
      el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: r.x + r.width / 2, clientY: r.y + r.height / 2 }));
      return true; })()`);
    const menuRows = () => ev(`(() => [...document.querySelectorAll('.menu[role="menu"] [role^="menuitem"]')].map((b) => ({
      label: b.dataset.itemLabel, disabled: b.getAttribute('aria-disabled') === 'true', sub: b.querySelector('.sub')?.textContent || '' })))()`);
    const clickMenu = (label) => ev(`(() => { const b = [...document.querySelectorAll('.menu[role="menu"] [role^="menuitem"]')].find((x) => x.dataset.itemLabel === ${JSON.stringify(label)});
      if (!b) return false; b.click(); return true; })()`);
    const header = () => ev(`(() => [...document.querySelectorAll('.menu[role="menu"] .mh')].map((h) => h.textContent))()`);
    const esc = async () => {
      await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
      await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
      await sleep(80);
    };
    const setKind = (kind) => ev(`(() => {
      window.__hostKind = ${JSON.stringify(kind)};
      window.__reply({ type: 'hosts', hosts: [{ id: window.__HOST, name: 'devbox', kind: ${JSON.stringify(kind)}, state: 'online', message: '', attempt: 0, max: 3, address: '192.0.2.3', browserViaDevMachine: false }] });
      return true; })()`);
    const wsRow = `.ws-row[data-ws="${ws.id}"]`;
    const lastOpen = () => ev(`window.__opens[window.__opens.length - 1] || null`);

    await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
    await until(`!!document.querySelector(${JSON.stringify(wsRow)})`, '工作区行出现');
    // The catalog arrives after boot; the menu group only appears once it did.
    await until(`(() => { const m = window.__posts.filter((p) => p.type === 'openInAppsQuery'); return m.length > 0; })()`, '页面发出 openInAppsQuery');
    await sleep(150);

    // ---- workspace menu on a remote host ----
    ok(await contextAt(wsRow), '右键工作区');
    await until(`!!document.querySelector('.menu[role="menu"]')`, '工作区菜单打开');
    const heads = await header();
    ok(heads.includes('在 Mac 上打开'), '工作区菜单有「在 Mac 上打开」分组');
    const rows = await menuRows();
    const labels = rows.map((r) => r.label);
    ok(labels.includes('用 VS Code 打开'), '已安装的 VS Code 在菜单里');
    ok(labels.includes('用 Zed 打开'), '已安装的 Zed 在菜单里');
    ok(labels.includes('用 Sublime 打开'), '自定义 App 在菜单里');
    ok(!labels.includes('用 Cursor 打开'), '没装的 Cursor 不显示');
    ok(labels.includes('在 Finder 中打开'), 'Finder 行在菜单里');
    const finder = rows.find((r) => r.label === '在 Finder 中打开');
    ok(finder.disabled && finder.sub === '仅本地', '远程工作区的 Finder 置灰并说明「仅本地」', finder);
    const vscode = rows.find((r) => r.label === '用 VS Code 打开');
    ok(!vscode.disabled && vscode.sub === 'Remote SSH', '远程工作区的 VS Code 注明 Remote SSH', vscode);
    await shot('workspace-menu-remote');

    ok(await clickMenu('用 VS Code 打开'), '点击「用 VS Code 打开」');
    await until(`window.__opens.length === 1`, '页面发出 openInApp');
    const sent = await lastOpen();
    ok(sent.type === 'openInApp' && sent.hostID === HOST && sent.appId === 'vscode', 'openInApp 带 hostID 和 appId', sent);
    ok(Array.isArray(sent.paths) && sent.paths[0] === roots.api && sent.paths.length === 1, '打开工作区关注的仓库路径', sent.paths);

    // ---- shell-side ssh alias failure is a toast ----
    await ev(`(() => { window.__openFail = 'SSH 配置里没有指向 192.0.2.3 的别名。在 ~/.ssh/config 里加上…'; return true; })()`);
    await contextAt(wsRow);
    await until(`!!document.querySelector('.menu[role="menu"]')`, '工作区菜单再次打开');
    await clickMenu('用 VS Code 打开');
    await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('SSH 配置里没有指向 192.0.2.3 的别名'))`, 'SSH 别名失败提示');
    ok(true, 'shell 的 SSH 别名错误以提示出现');
    await shot('ssh-alias-error');
    await ev(`(() => { window.__openFail = ''; return true; })()`);

    // ---- the local host enables Finder ----
    await setKind('local');
    await sleep(150);
    await contextAt(wsRow);
    await until(`!!document.querySelector('.menu[role="menu"]')`, '本地工作区菜单打开');
    const localRows = await menuRows();
    const localFinder = localRows.find((r) => r.label === '在 Finder 中打开');
    ok(localFinder && !localFinder.disabled && localFinder.sub === '', '本地工作区的 Finder 可用', localFinder);
    const localVscode = localRows.find((r) => r.label === '用 VS Code 打开');
    ok(localVscode.sub === '', '本地工作区不再标 Remote SSH');
    await shot('workspace-menu-local');
    await esc();
    await setKind('remote');
    await sleep(150);

    // ---- file path menu ----
    // workspaceFiles toggles the panel; it may already be open (boot picks
    // files for a mock without the editor), so only toggle when it is closed.
    const filesVisible = await ev(`(() => { const el = document.querySelector('.files-row'); return !!el && el.offsetParent !== null; })()`);
    if (!filesVisible) await ev(`window.loom.command('workspaceFiles')`);
    const fileSel = `.files-row[data-path="${path.join(roots.api, 'README.md')}"]`;
    await until(`(() => { const el = document.querySelector(${JSON.stringify(fileSel)}); return !!el && el.offsetParent !== null; })()`, '文件面板列出 README.md');
    ok(await contextAt(fileSel), '右键文件 README.md');
    await until(`!!document.querySelector('.menu[role="menu"]')`, '文件路径菜单打开');
    const fileHeads = await header();
    ok(fileHeads.includes('在 Mac 上打开'), '文件路径菜单有「在 Mac 上打开」');
    const fileRows = await menuRows();
    ok(fileRows.some((r) => r.label === '在 Finder 中显示'), '文件菜单用「在 Finder 中显示」');
    ok(fileRows.some((r) => r.label === '用 VS Code 打开'), '文件菜单可用 VS Code 打开');
    await shot('path-menu');
    ok(await clickMenu('用 VS Code 打开'), '点击文件菜单的 VS Code 行');
    await until(`window.__opens.length === 3`, '文件打开请求到达 shell');
    const fileOpen = await lastOpen();
    ok(fileOpen.appId === 'vscode' && fileOpen.paths[0] === path.join(roots.api, 'README.md'), '打开的是这个文件的绝对路径', fileOpen.paths);
    ok(!('line' in fileOpen), '没有行号时不带 line');

    // ---- 设置 › 外部 App ----
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-tab[data-cat="openapps"]')`, '设置里有「外部 App」类别');
    await ev(`(() => { document.querySelector('.settings-tab[data-cat="openapps"]').click(); return true; })()`);
    await until(`document.querySelector('.settings-panel:not([hidden]) .oi-settings')`, '外部 App 面板渲染');
    await until(`document.body.textContent.includes('已安装')`, '读取到安装状态');
    const detected = await ev(`([...document.querySelectorAll('.oi-settings .oi-state')].map((x) => x.textContent))`);
    ok(detected.includes('已安装') && detected.includes('未安装'), '已安装/未安装状态都在', detected);
    ok(await ev(`document.querySelector('.oi-settings').textContent.includes('Remote-SSH')`), '预设 App 标注远程方式');
    // The shell reported one custom app; its row is editable and removable.
    ok(await ev(`([...document.querySelectorAll('.oi-settings .oi-row input.text')].map((i) => i.value).join('|')) === 'Sublime|/usr/local/bin/subl'`),
      '已有的自定义 App 以名称和命令显示');
    await shot('settings-openapps');

    // Replace it with a new app the shell will reject first.
    await ev(`(() => { [...document.querySelectorAll('.settings-panel:not([hidden]) .oi-settings button')].find((b) => b.textContent === '删除').click(); return true; })()`);
    await sleep(100);
    await ev(`(() => { window.__rejectSave = '「Sublime Text」的命令不可执行：sublx'; return true; })()`);
    await ev(`(() => { [...document.querySelectorAll('.settings-panel:not([hidden]) .oi-settings button')].find((b) => b.textContent === '添加 App').click(); return true; })()`);
    await until(`document.querySelectorAll('.oi-settings .oi-row input.text').length === 2`, '新增一行自定义 App');
    await ev(`(() => { const [l, c] = document.querySelectorAll('.oi-settings .oi-row input.text');
      l.value = 'Sublime Text'; l.dispatchEvent(new Event('input', { bubbles: true }));
      c.value = 'sublx'; c.dispatchEvent(new Event('input', { bubbles: true })); return true; })()`);
    await ev(`(() => { [...document.querySelectorAll('.settings-panel:not([hidden]) .oi-settings button')].find((b) => b.textContent === '保存').click(); return true; })()`);
    await until(`document.querySelector('.oi-settings .error-text:not([hidden])')?.textContent.includes('命令不可执行')`, '保存错误显示在设置里');
    ok(true, 'shell 的校验错误原地显示');
    await shot('settings-save-error');

    // A successful save replaces the list on the shell and appears in menus.
    await ev(`(() => { window.__rejectSave = ''; return true; })()`);
    await ev(`(() => { [...document.querySelectorAll('.settings-panel:not([hidden]) .oi-settings button')].find((b) => b.textContent === '保存').click(); return true; })()`);
    await until(`window.__posts.filter((p) => p.type === 'openInAppsSave').length === 2`, '页面发出 openInAppsSave');
    const saved = await ev(`window.__posts.filter((p) => p.type === 'openInAppsSave').pop()`);
    ok(Array.isArray(saved.apps) && saved.apps.length === 1 && saved.apps[0].label === 'Sublime Text' && saved.apps[0].command === 'sublx',
      '保存的是设置页填的名称与命令', saved.apps);
    await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已保存外部 App'))`, '保存成功提示');
    ok(true, '保存后有成功提示');

    // Close settings and see the saved app in the workspace menu.
    await ev(`(() => { document.querySelector('.settings-back').click(); return true; })()`);
    await until(`!document.querySelector('#settings:not([hidden])')`, '设置关闭');
    await contextAt(wsRow);
    await until(`!!document.querySelector('.menu[role="menu"]')`, '工作区菜单再次打开');
    const afterRows = await menuRows();
    ok(afterRows.some((r) => r.label === '用 Sublime Text 打开'), '保存的自定义 App 出现在工作区菜单');
    await shot('workspace-menu-with-custom');

    // An old shell without `open.in.apps` has no group at all (the page never
    // posts into a capability the shell did not announce).
    await esc();
    await ev(`(() => { window.loom = { shell: { build: 3200, caps: [] } }; return true; })()`);
    await contextAt(wsRow);
    await until(`!!document.querySelector('.menu[role="menu"]')`, '无能力的壳里工作区菜单打开');
    const oldHeads = await header();
    const oldRows = await menuRows();
    ok(!oldHeads.includes('在 Mac 上打开') && !oldRows.some((r) => r.label === '用 VS Code 打开'), '没有 open.in.apps 能力的旧壳不显示外部 App 分组');
    await shot('old-shell-no-group');

    console.log(`  ${engine}：${checks.length} 项断言通过`);
  } catch (e) {
    failed = e;
    console.error(`  ✗ ${engine}：${e.message}`);
  } finally {
    try { await browser?.close(); } catch { /* already gone */ }
  }
  if (failed) break;
}

mock.kill('SIGTERM');
await new Promise((r) => mock.once('exit', r));
fs.rmSync(home, { recursive: true, force: true });
if (errors.length) {
  console.error('页面错误：\n' + errors.join('\n'));
  process.exit(1);
}
if (failed) {
  console.error(failed.stack || failed.message);
  process.exit(1);
}
console.log(`open-in-app：${ENGINES.join(' + ')} 通过；截图在 ${SHOTS}`);
