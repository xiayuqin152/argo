#!/usr/bin/env node
// maccap_ux e2e (mock): PM-03 the 「正在用 Mac/手机」 badge on the Agent's
// sidebar row, its terminal pane head and the activity list, only while the
// operation runs; PM-04 the phone pane's 「接管/交还」, the user's input taking
// the phone over, the Agent shown waiting, focus reports for the hand-back.
//
//   node web/dev/e2e-maccap-ux.mjs --engine webkit     # the Mac's engine; decodes the picture
//   node web/dev/e2e-maccap-ux.mjs --engine chromium   # no H.264: PM-03 only
//
// WebKit needs the private Playwright/WPE tree (see /tmp/mac_perf-wk/wk-env.sh):
//   source /tmp/mac_perf-wk/wk-env.sh
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { chromePath } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { ownedTempDir, trackTestEnv, registerProcess, recordOwned, stopOwned, disposeAll } from './test-resources.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = path.resolve(opt('--shots', '/tmp/loom-maccap-ux-e2e'));
const ENGINE = opt('--engine', 'webkit');
const INDICATOR_ONLY = argv.includes('--indicator-only');
fs.mkdirSync(SHOTS, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const failures = [];
function ok(cond, what) {
  if (cond) { console.log(`  ✓ ${what}`); return; }
  failures.push(what);
  console.log(`  ✗ ${what}`);
}

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  const { createRequire } = await import('node:module');
  return createRequire(import.meta.url)('playwright-core');
}

async function launch(pw, env) {
  if (ENGINE === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000, env }); }
    catch (e) { console.error(`WebKit 环境不可用：${e.message.split('\n')[0]}`); process.exit(3); }
  }
  return pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'], env });
}

function startMock(home, env) {
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  registerProcess(proc, env);
  const closed = new Promise((resolve) => proc.once('close', resolve));
  let out = '', err = '';
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => {
      out += d;
      const m = out.match(/LOOM_MOCK (.*)/);
      if (m) { clearTimeout(timer); resolve({ roots, info: JSON.parse(m[1]), proc, closed }); }
    });
    proc.stderr.on('data', (d) => { err += d; });
    proc.once('exit', (c) => { clearTimeout(timer); reject(new Error(`mock 退出 ${c}: ${err}`)); });
  });
}

async function main() {
  const root = ownedTempDir('loom-maccap-ux-');
  const home = path.join(root, 'home');
  const env = { ...process.env, HOME: home, PATH: safePath(), XDG_CONFIG_HOME: path.join(root, 'config'),
    XDG_STATE_HOME: path.join(root, 'state'), XDG_CACHE_HOME: path.join(root, 'cache'),
    XDG_DATA_HOME: path.join(root, 'data'), XDG_RUNTIME_DIR: path.join(root, 'runtime') };
  for (const dir of [home, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  trackTestEnv(env, { root });
  let browser = null, mock = null;
  try {
    const pw = await loadPlaywright();
    browser = await launch(pw, env);
    mock = await startMock(home, env);
    const base = `http://127.0.0.1:${mock.info.port}`;
    const headers = { Authorization: `Bearer ${mock.info.token}`, 'Content-Type': 'application/json' };
    const api = async (method, route, body) => {
      const r = await fetch(base + route, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
      const text = await r.text();
      if (!r.ok) throw new Error(`${method} ${route}: ${r.status} ${text}`);
      return text ? JSON.parse(text) : null;
    };
    const { project, workspace } = await api('POST', '/api/projects', { name: 'MacCap', path: mock.roots.container });
    await api('POST', `/api/projects/${project.id}/roots`, { path: mock.roots.api });
    const w = await api('PUT', `/api/workspaces/${workspace.id}`, { focus: [mock.roots.api] });
    const ctx = 'root:' + mock.roots.api;
    await api('POST', '/api/terminals', { ws: w.id, cwd: mock.roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'shell', context: ctx });
    const agent = await api('POST', '/api/agents', { ws: w.id, cwd: mock.roots.api, profile: 'claude', context: ctx });
    const run = (await api('GET', `/api/terminals/${agent.id}`)).agent.run;

    const context = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    const page = await context.newPage();
    const pageErrors = [];
    let reloading = false;
    page.on('pageerror', (e) => {
      if (reloading && /Fetch API cannot load .*\/api\/index\/status.*due to access control checks/.test(String(e))) return;
      pageErrors.push(String(e));
    });
    page.on('console', (m) => {
      if (m.type() !== 'error') return;
      if (/WebSocket is closed before the connection is established/.test(m.text())) return;
      if (reloading && /Fetch API cannot load .*\/api\/index\/status.*due to access control checks/.test(m.text())) return;
      pageErrors.push('console: ' + m.text());
    });
    const ev = (js) => page.evaluate(js);
    const until = async (js, what, timeout = 12000) => {
      const end = Date.now() + timeout;
      let last;
      while (Date.now() < end) {
        try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 200)}）`);
    };
    const log = () => api('GET', '/__mock/phone/log');
    const shot = async (name) => { try { await page.screenshot({ path: path.join(SHOTS, `${ENGINE}-${name}.png`) }); } catch { /* evidence only */ } };

    await page.clock.install();
    await page.goto(`${base}/?t=${mock.info.token}`);
    await until(`document.documentElement.dataset.ready === '1' && !!window.__loom`, '页面就绪', 20000);
    await until(`__loom.term.workspaceStatus() === 'ready'`, '终端列表读完');
    const row = `document.querySelector('.agent-row[data-ws="${w.id}"]')`;
    await until(`!!${row}`, '侧栏 Agent 行');
    await until(async () => true, '');
    const pages = async () => (await log()).macSubs;
    await (async () => { const end = Date.now() + 10000; while (Date.now() < end && !(await pages())) await sleep(50); })();
    ok((await pages()) === 1, '页面订阅了一条 /api/mac/events');

    console.log('PM-03 侧栏 Agent 行与终端头部的忙碌徽标');
    const head = `__loom.term.paneOf(${JSON.stringify(agent.id)})?.el.querySelector('.pane-head .mc-busy')`;
    ok(await ev(`!${row}.querySelector('.mc-busy') && !${head}`), '没有操作时没有徽标');
    await api('POST', '/__mock/mac/activity', { id: 1, run, op: 'phone.tap', target: '手机' });
    await until(`${row}?.querySelector('.mc-busy')?.textContent === '手机'`, '侧栏行出现「手机」徽标');
    ok(await ev(`${row}.getAttribute('aria-label').includes('正在用手机')`), '行的读屏标签含「正在用手机」');
    await until(`!!${head}`, '终端头部出现徽标');
    await shot('busy-phone');
    await api('POST', '/__mock/mac/activity', { id: 2, run, op: 'click', target: 'Safari' });
    await until(`${row}?.querySelector('.mc-busy')?.textContent === 'Mac·手机'`, 'Mac 和手机同时进行');
    // The Mac app's echo of a call (no id) and calls without a run show nothing extra.
    await api('POST', '/__mock/mac/activity', { run: 'nobody', op: 'click' });
    await api('POST', '/__mock/mac/activity', { id: 3, run: '', op: 'device.status' });
    await api('POST', '/__mock/mac/activity', { id: 1, run, op: 'phone.tap', done: true, ok: true });
    await api('POST', '/__mock/mac/activity', { id: 2, run, op: 'click', done: true, ok: true });
    await page.clock.fastForward(15_000);
    ok(await ev(`${row}?.querySelector('.mc-busy')?.textContent === 'Mac·手机' && !!${head}`), '推理间隔 15 秒时 Mac/手机徽标持续显示');
    await api('POST', '/__mock/mac/activity', { id: 12, run, op: 'click', target: 'Safari' });
    await api('POST', '/__mock/mac/activity', { id: 12, run, op: 'click', done: true });
    await page.clock.fastForward(16_000);
    await until(`${row}?.querySelector('.mc-busy')?.textContent === 'Mac'`, 'Mac 续期，手机独立到期');
    const ended = Date.now();
    await page.clock.fastForward(15_000);
    await until(`!${row}?.querySelector('.mc-busy') && !${head}`, '操作结束后徽标消失', 5000);
    const gone = Date.now() - ended;
    ok(gone < 2500, '最后一次 Mac 命令后的 30 秒安静期到期后收起');

    // A page that connects while a call runs gets it at once (reload = new socket).
    await api('POST', '/__mock/mac/activity', { id: 4, run, op: 'type', target: 'Notes' });
    reloading = true;
    await page.reload();
    await until(`document.documentElement.dataset.ready === '1' && !!window.__loom`, '重新加载就绪', 20000);
    await until(`${row}?.querySelector('.mc-busy')?.textContent === 'Mac'`, '新页面立即看到进行中的 Mac 操作');
    reloading = false;
    await api('POST', '/__mock/mac/activity', { id: 4, run, op: 'type', done: true });
    await page.clock.fastForward(31_000);
    await until(`!${row}?.querySelector('.mc-busy')`, '结束后消失');

    // The activity list (the browser badge's place) shows it too.
    await api('POST', '/__mock/mac/activity', { id: 5, run, op: 'phone.swipe', target: '手机' });
    await ev(`__loom.sidebar.openActivities(__loom.app.ws); 0`);
    await until(`!!document.querySelector('.activity-entry[data-run="${run}"] .mc-busy')`, '活动会话列表里也有徽标');
    await api('POST', '/__mock/mac/activity', { id: 5, run, op: 'phone.swipe', done: true });
    await page.clock.fastForward(15_000);
    ok(await ev(`!!document.querySelector('.activity-entry[data-run="${run}"] .mc-busy')`), '活动列表的手机徽标在推理期间保留');
    await page.clock.fastForward(16_000);
    await until(`!document.querySelector('.activity-entry[data-run="${run}"] .mc-busy')`, '打开着的活动列表随结束刷新', 5000);
    await page.keyboard.press('Escape');
    await until(`!document.querySelector('.activity-entry')`, '活动列表关闭');

    if (INDICATOR_ONLY) {
      ok(pageErrors.length === 0, '指示测试没有页面错误');
      if (failures.length) throw new Error(failures.join('\n'));
      return;
    }

    console.log('PM-10 设置 › 手机：通道状态与「关闭手机通道」');
    await api('POST', '/__mock/phone/state', { adbOpen: true });
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!document.querySelector('#settings').hidden`, '设置页打开');
    await ev(`document.querySelector('.settings-nav [data-cat="browser"]').click()`);
    const chRow = `document.querySelector('#settings [data-row="phone-channel"]')`;
    await until(`${chRow}?.textContent.includes('已开启：adb，1 个连接') && !${chRow}.querySelector('button').disabled`, '通道已开启，按钮可点');
    await ev(`${chRow}.querySelector('button').click(); 0`);
    await until(`${chRow}.textContent.includes('未开启') && ${chRow}.querySelector('button').disabled`, '关闭后显示未开启');
    ok((await log()).disables === 1, '点一次只关一次通道');
    // BG72-04: a failed read says why, and the button stays usable.
    const errorsBefore = pageErrors.length;
    await api('POST', '/__mock/phone/state', { channelsError: '通道清单读取超时' });
    await ev(`document.querySelector('.settings-back').click()`);
    await until(`document.querySelector('#settings').hidden`, '关闭设置');
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!document.querySelector('#settings').hidden`, '设置页再打开');
    await ev(`document.querySelector('.settings-nav [data-cat="browser"]').click()`);
    await until(`${chRow}?.textContent.includes('读取通道状态失败：通道清单读取超时') && !${chRow}.querySelector('button').disabled`, '读取失败时显示原因');
    await api('POST', '/__mock/phone/state', { channelsError: '' });
    // The browser logs the injected 500 itself; anything else still counts.
    pageErrors.push(...pageErrors.splice(errorsBefore).filter((e) => !/status of 500/.test(e)));
    await ev(`document.querySelector('.settings-back').click()`);
    await until(`document.querySelector('#settings').hidden`, '回到工作区');

    console.log('FT124-02 演示中：命令面板、状态栏');
    ok(await ev(`(async () => { const m = await import('/js/commands.js'); return m.get('togglePresentation')?.enabled() === false; })()`), '普通浏览器里没有演示开关（由 Mac 壳管）');
    {
      const shellCtx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
      await shellCtx.addInitScript(() => {
        if (window !== window.top) return;
        window.__posts = [];
        window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } };
        window.loom = { shell: { build: 1, caps: ['presentation'] } };
      });
      const sp = await shellCtx.newPage();
      const sev = (js) => sp.evaluate(js);
      const suntil = async (js, what, timeout = 12000) => {
        const end = Date.now() + timeout;
        while (Date.now() < end) { try { if (await sev(js)) return; } catch { /* page loading */ } await sleep(50); }
        throw new Error(`等待超时：${what}`);
      };
      // What NativeBridge.presentation(on:) evaluates in the page.
      const shellSays = (on) => sev(`(function(m){var n=window.loomNative=window.loomNative||{};if(m.type==="presentation")n.presentation=!!m.on;window.dispatchEvent(new CustomEvent("loom:native",{detail:m}));})({type:"presentation",on:${on}})`);
      await sp.goto(`${base}/?t=${mock.info.token}`);
      await suntil(`document.documentElement.dataset.ready === '1' && !!window.__loom`, 'Mac 壳页面就绪', 20000);
      ok(await sev(`window.loom.command('togglePresentation') === true`), '命令面板的演示开关可用');
      ok(await sev(`window.__posts.some((m) => m.type === 'presentation' && m.on === true)`), '开关请壳开始演示');
      ok(await sev(`!document.querySelector('#statusbar [data-key="presentation"], [data-key="presentation"].sb-item')`), '壳确认之前状态栏不显示');
      await shellSays(true);
      await suntil(`!!document.querySelector('.sb-item.presenting')?.textContent.includes('演示中')`, '状态栏显示「演示中」');
      await sev(`window.__posts.length = 0; document.querySelector('.sb-item.presenting').click(); 0`);
      ok(await sev(`window.__posts.some((m) => m.type === 'presentation' && m.on === false)`), '点状态栏的「演示中」请壳结束');
      await shellSays(false);
      await suntil(`!document.querySelector('.sb-item.presenting')`, '结束后状态栏不再显示');
      await shellCtx.close();
    }

    ok(await ev(`!document.querySelector('[data-key="openPhone"], .phone-pane') && !window.__loom.phone`), '手机投屏入口和画面窗格已移除');
    ok(await ev(`(async () => !(await import('/js/commands.js')).get('openPhone'))()`), '命令面板不提供手机画面');
    ok(pageErrors.length === 0, `页面没有报错${pageErrors.length ? '：' + pageErrors.join(' | ').slice(0, 300) : ''}`);
  } finally {
    const owned = recordOwned(env);
    await disposeAll([
      async () => { if (browser) await browser.close(); },
      () => stopOwned(owned, env),
      async () => { if (mock) await mock.closed; },
    ]);
    fs.rmSync(root, { recursive: true, force: true });
  }
}

main().then(() => {
  if (failures.length) { console.log(`\n✗ ${failures.length} 项失败`); process.exit(1); }
  console.log('\n✓ 全部通过');
}, (e) => { console.error(e); process.exit(1); });
