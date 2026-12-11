#!/usr/bin/env node
// 界面外观（暗色 / 亮色 / 跟随系统）、终端内置配色和网页暗色联动，在 Mac 壳用的
// WebKit 和 Chromium 上对 web/dev/mock.mjs 跑一遍；页面以为自己在 Mac 壳里
// （window.webkit 记录每条 post，loom.shell 声明能力）。
//
//   外观      设置 › 外观 点「亮色」：不刷新页面，html[data-theme]、meta color-scheme、
//             令牌取值、终端画布全部随之变；壳收到 {type:'appearance'}；
//             「跟随系统」跟 prefers-color-scheme 实时翻，刷新后仍是所选项
//   终端配色  暗色槽、亮色槽各选一套：每个选项带自己的画布和 8 个 ANSI 色块，
//             可按名字搜索；悬停/上下键只改旁边的效果预览，点选或回车才应用到
//             已打开的终端（xterm theme），Esc 取消；当前外观用的那套标「正在使用」；
//             只有当前外观对应的槽影响终端，换外观时终端换到另一槽
//   网页暗色  三个选项，旧的 force 读作「跟随 Argo 外观」；壳收到的 browserDark
//             消息带当前外观
//   可读性    亮色下逐屏扫描：可见文字对比度 ≥ 3、没有残留的深色大块；每屏出暗/亮两张图
//
//   node web/dev/e2e-appearance.mjs [--engine chromium|webkit|both] [--shots DIR] [--keep]
//
// 不带 --engine 时两个引擎都跑。WebKit 起不来就打印「WebKit 环境不可用：…」并以 3 退出，不静默跳过。
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { SCAN_SOURCE } from './appearance-probe.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = path.resolve(opt('--shots', '/tmp/loom-appearance'));
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const tagged = (kind, message) => Object.assign(new Error(message), { kind });

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw tagged('unavailable', `找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}

function chromePath() {
  const home = process.env.REAL_HOME || process.env.HOME || os.homedir();
  const found = process.env.LOOM_CHROME || path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  if (!fs.existsSync(found)) throw tagged('unavailable', 'LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}

async function launchBrowser(pw, engine) {
  if (engine === 'webkit') {
    const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
    if (!fs.existsSync(cache) || !fs.readdirSync(cache).some((n) => /^webkit/.test(n))) throw tagged('unavailable', `没有找到 Playwright WebKit（${cache}）`);
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw tagged('unavailable', `Playwright WebKit 启动失败：${e.message.split('\n')[0]}`); }
  }
  try { return await pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] }); }
  catch (e) { throw tagged('unavailable', `Chromium 启动失败：${e.message.split('\n')[0]}`); }
}

async function startMock(home) {
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
  let out = '', err = '';
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.*)/); if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); } });
    proc.stderr.on('data', (d) => { err += d; });
    proc.once('exit', (c) => { clearTimeout(timer); reject(new Error(`mock 退出 ${c}: ${err}`)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const api = async (method, route, body) => {
    const r = await fetch(base + route, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw new Error(`${method} ${route}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const stop = async () => {
    if (proc.exitCode !== null || proc.signalCode !== null) return;
    const exited = new Promise((r) => proc.once('exit', r));
    proc.kill('SIGKILL');
    await Promise.race([exited, sleep(3000)]);
  };
  return { roots, info, api, stop };
}

// What a reader would call unreadable or wrong on a light screen, measured on
// the page's own computed styles: visible text under 3:1 against what is
// behind it, and big opaque dark blocks (leftovers of the dark look).
// Terminal canvases, the editor/browser frames and images are not the page's
// chrome and are skipped.
const SCAN = SCAN_SOURCE;

async function runEngine(pw, engine) {
  const results = [];
  const prefix = `${engine}-`;
  const runHome = fs.mkdtempSync(path.join(os.tmpdir(), `loom-appearance-${engine}-`));
  const shotDir = path.join(SHOTS, engine);
  fs.mkdirSync(shotDir, { recursive: true });
  let mock = null, browser = null, context = null, seq = 0;
  try {
    mock = await startMock(runHome);
    const { roots, info, api } = mock;
    const req = (p, body, method) => api(method || 'GET', p, body);
    browser = await launchBrowser(pw, engine);
    context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 1, colorScheme: 'dark' });
    await context.addInitScript(() => {
      window.__native = [];
      window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__native.push(JSON.parse(JSON.stringify(m))); } } } };
      window.loom = { shell: { build: 1, caps: ['appearance', 'browser.dark.appearance', 'agent.keepawake', 'shortcut.overrides'] } };
      // 防休眠：壳报告「正在阻止睡眠」，状态栏出现「保持唤醒中」，设置 › Agent 出现对应行。
      window.loomNative = { hostID: 'appearance-fixture', keepAwake: { mode: 'auto', active: true } };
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
    const pageErrors = [];
    let reloading = false;
    const CANCELLED = /^Fetch API cannot load http: ?\/.* due to access control checks\.?$/;
    let step = 'load';
    page.on('pageerror', (e) => { if (!(reloading && CANCELLED.test(String(e)))) pageErrors.push(`[${step}] ${String(e)}`); });
    const reload = async () => { reloading = true; try { await page.goto(info.url); await sleep(300); } finally { reloading = false; } };
    const ev = (js) => page.evaluate(js);
    const until = async (js, what, timeout = 12000) => {
      const end = Date.now() + timeout;
      let last;
      while (Date.now() < end) {
        try { last = await page.evaluate(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 300)}）`);
    };
    const check = async (name, fn) => {
      step = name;
      try { await fn(); results.push({ name, ok: true }); console.log(`  ✓ ${prefix}${name}`); }
      catch (e) { results.push({ name, ok: false, error: e.message }); console.log(`  ✗ ${prefix}${name}: ${e.message}`); }
    };
    const ok = (cond, msg) => { if (!cond) throw new Error(msg); };
    const shot = async (name) => { try { await page.screenshot({ path: path.join(shotDir, `${name}.png`) }); } catch (e) { console.log(`    截图失败 ${name}: ${e.message}`); } };
    const css = (prop, sel = 'document.documentElement') => ev(`getComputedStyle(${sel}).getPropertyValue(${JSON.stringify(prop)}).trim()`);
    const native = (type) => ev(`window.__native.filter((m) => m.type === ${JSON.stringify(type)})`);
    const theme = () => ev(`document.documentElement.getAttribute('data-theme')`);
    const openSettings = async (cat) => {
      if (await ev(`document.querySelector('#settings')?.hidden !== false`)) await ev(`window.loom.command('settingsPanel')`);
      await until(`document.querySelector('#settings .settings-tab[data-cat="${cat}"]')`, `设置分类 ${cat}`);
      await ev(`document.querySelector('#settings .settings-tab[data-cat="${cat}"]').click()`);
      await sleep(150);
    };
    const closeSettings = async () => {
      await ev(`import('/js/settings.js').then((m) => m.closeSettings({ focus: false }))`);
      await until(`document.querySelector('#settings')?.hidden !== false`, '设置关闭');
    };
    const pickAppearance = async (mode) => {
      await openSettings('appearance');
      await page.locator(`#settings button[data-key="uiAppearance:${mode}"]`).click();
      await sleep(200);
    };

    // ---------- 场景准备：两个 Agent 状态、一个 shell、第二个工作区 ----------
    await page.goto(info.url);
    const ws1 = await createProjectFixture(req, 'Vis', [roots.container, roots.api, roots.tools], { focus: [roots.api] });
    const ws2 = await api('POST', '/api/workspaces', { name: 'Second', projectId: ws1.projectId || ws1.project });
    await api('PUT', `/api/workspaces/${ws2.id}`, { focus: [roots.tools] });
    const a1 = await api('POST', '/api/agents', { ws: ws1.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
    const a2 = await api('POST', '/api/agents', { ws: ws1.id, cwd: roots.api, profile: 'codex', context: 'root:' + roots.api });
    const a3 = await api('POST', '/api/agents', { ws: ws2.id, cwd: roots.tools, profile: 'claude', context: 'root:' + roots.tools });
    const runOf = async (ws, term) => (await api('GET', `/api/agents?ws=${encodeURIComponent(ws)}`)).find((a) => a.terminal === term)?.run;
    let run1, run2, run3;
    for (let i = 0; i < 100 && !(run1 && run2 && run3); i++) {
      run1 ||= await runOf(ws1.id, a1.id); run2 ||= await runOf(ws1.id, a2.id); run3 ||= await runOf(ws2.id, a3.id);
      if (!(run1 && run2 && run3)) await sleep(50);
    }
    if (!(run1 && run2 && run3)) throw new Error('mock Agent 没有出现');
    const setStatus = (run, state, extra = {}) => api('POST', `/__mock/agents/${run}/state`, { state, ...extra });
    await setStatus(run1, 'working');
    await setStatus(run2, 'waiting');
    await setStatus(run3, 'error', { upstream: true });
    const sh1 = await api('POST', '/api/terminals', { ws: ws1.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'shell', context: 'root:' + roots.api });
    await reload();
    await until(`window.__loom?.app?.wsId === ${JSON.stringify(ws1.id)}`, '默认工作区');
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
    await until(`document.querySelectorAll('.t-row.agent-row').length >= 3`, '侧栏有 Agent 行');

    // The page's own xterm of the shell, filled with the 16 ANSI colors and a
    // few lines a developer would recognise (prompt, build output, a diff).
    const fillTerminal = async () => {
      await ev(`(() => {
        const sgr = (n, t) => '\\x1b[' + n + 'm' + t + '\\x1b[0m';
        const row = (base) => [0, 1, 2, 3, 4, 5, 6, 7].map((i) => sgr(base + i, ' ' + String(base + i).padStart(3) + ' ')).join('');
        const text = ['\\x1b[2J\\x1b[H',
          sgr('1;34', 'svc-api') + ' ' + sgr('32', 'main') + ' $ go test ./...\\r\\n',
          sgr('32', 'ok') + '   example.com/svc-api/internal/billing  0.312s\\r\\n',
          sgr('31', 'FAIL') + ' example.com/svc-api/cmd/server  ' + sgr('33', '(2 warnings)') + '\\r\\n',
          sgr('2', 'dim text, ') + sgr('1', 'bold text, ') + sgr('4', 'underline, ') + sgr('7', ' inverse ') + '\\r\\n',
          row(30) + '\\r\\n', row(90) + '\\r\\n', row(40) + '\\r\\n',
          sgr('36', 'diff --git a/main.go b/main.go') + '\\r\\n' + sgr('31', '-\\tfmt.Println("v1")') + '\\r\\n' + sgr('32', '+\\tfmt.Println("v2")') + '\\r\\n',
          sgr('1;34', 'svc-api') + ' ' + sgr('32', 'main') + ' $ '].join('');
        for (const [, p] of __loom.app.terms) { const pane = __loom.term.paneOf(p.id); if (pane?.term && p.id === ${JSON.stringify(sh1.id)}) pane.term.write(text); }
      })()`);
    };

    // ---------- 暗色默认：和以前一样 ----------
    await check('dark is the default: html, meta, tokens and the terminal canvas', async () => {
      ok(await theme() === 'dark', `data-theme ${await theme()}`);
      ok(await ev(`document.querySelector('meta[name="color-scheme"]').getAttribute('content')`) === 'dark', 'meta color-scheme');
      ok(await css('--background') === '#0a0a0a' && await css('--foreground') === '#fafafa', `令牌 ${await css('--background')} / ${await css('--foreground')}`);
      ok(await ev(`getComputedStyle(document.documentElement).colorScheme`) === 'dark', 'color-scheme');
      const frames = await ev('window.__frames');
      ok(frames.length >= 2 && frames.every((v) => v === 'dark'), `页面模块跑起来之前画出的每一帧 data-theme 都该是 dark：${JSON.stringify(frames)}`);
      const stored = await ev(`JSON.parse(localStorage.getItem('loom.settings') || '{}')`);
      ok(stored.uiAppearance === undefined || stored.uiAppearance === 'dark', `默认外观 ${stored.uiAppearance}`);
    });

    // ---------- 打开一个有内容的终端，拍暗色基线 ----------
    await ev(`__loom.switchContext('root:' + ${JSON.stringify(roots.api)})`);
    await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)})?.term`, 'shell 窗格有 xterm', 20000).catch(async () => {
      await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1.id)})`);
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)})?.term`, 'shell 窗格有 xterm', 20000);
    });
    await fillTerminal();
    await sleep(300);

    await check('dark terminal: the xterm theme is the one Argo always had', async () => {
      const t = await ev(`(() => { const th = __loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme; return { background: th.background, foreground: th.foreground, cursor: th.cursor, selectionBackground: th.selectionBackground, red: th.red, brightBlack: th.brightBlack }; })()`);
      ok(t.background === '#141414' && t.foreground === '#e8e8e8' && t.cursor === '#fafafa', JSON.stringify(t));
      ok(t.selectionBackground === '#5a789880', `选区 ${t.selectionBackground}`);
      ok(await css('--term-bg') === '#141414' && await ev(`document.documentElement.getAttribute('data-term-mode')`) === 'dark', '--term-bg / data-term-mode');
    });

    const scenes = async (look) => {
      const n = (name) => `${look}-${name}`;
      // 1. 主界面：侧栏、拆分窗格、状态栏
      await closeSettings();
      await ev(`__loom.term.focusTerminal(${JSON.stringify(sh1.id)})`);
      await fillTerminal();
      await sleep(300);
      await shot(n('01-main'));
      // 2. 总览
      await ev(`window.loom.command('overview')`);
      await until(`document.querySelector('.overview, #overview:not([hidden])')`, '总览').catch(() => {});
      await sleep(500);
      await shot(n('02-overview'));
      await ev(`window.loom.command('overview')`);
      await sleep(300);
      // 3. 设置：外观 / 浏览器
      await openSettings('appearance');
      await sleep(200);
      await shot(n('03-settings-appearance'));
      await openSettings('browser');
      await sleep(200);
      await shot(n('04-settings-browser'));
      await openSettings('notify');
      await sleep(200);
      await shot(n('05-settings-notify'));
      // Every other settings page, whatever categories this build has.
      const cats = await ev(`[...document.querySelectorAll('#settings .settings-tab[data-cat]')].map((t) => t.dataset.cat)`);
      for (const cat of cats.filter((c) => !['appearance', 'browser', 'notify'].includes(c))) {
        await openSettings(cat);
        await sleep(250);
        await shot(n(`14-settings-${cat}`));
      }
      await closeSettings();
      // 4. 命令面板
      await ev(`window.loom.command('commandPalette')`);
      await until(`document.querySelector('#palette, .palette')`, '命令面板').catch(() => {});
      await sleep(300);
      await shot(n('06-palette'));
      await page.keyboard.press('Escape');
      await sleep(200);
      // 5. 菜单：「＋」添加菜单和侧栏右键菜单
      await ev(`document.querySelector('.tab-new')?.click()`);
      await sleep(300);
      await shot(n('07-add-menu'));
      await page.keyboard.press('Escape');
      await ev(`document.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))`);
      const row = page.locator('.t-row.agent-row').first();
      await row.click({ button: 'right' });
      await sleep(300);
      await shot(n('08-context-menu'));
      await page.keyboard.press('Escape');
      await ev(`document.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))`);
      // 6. 对话框
      await ev(`window.loom.command('newWorkspace')`);
      await until(`document.querySelector('#overlays .dialog')`, '新建工作区对话框');
      await shot(n('09-dialog'));
      await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
      await until(`!document.querySelector('#overlays .dialog')`, '对话框关闭');
      // 7. Agent 会话信息抽屉
      await ev(`__loom.agents.openDrawer(${JSON.stringify(run1)})`).catch(() => {});
      await sleep(700);
      await shot(n('10-agent-drawer'));
      await ev(`__loom.agents.closeDrawer()`).catch(() => {});
      await sleep(200);
      // 8. 文件面板
      await ev(`window.loom.command('workspaceFiles')`);
      await sleep(700);
      await shot(n('11-files-panel'));
      await ev(`window.loom.command('workspaceFiles')`);
      await sleep(200);
    };

    // The browser pane's toolbar and start card (the pane's own DOM; the page
    // pixels are the Mac shell's). Plain-Web mode, so the bridge goes first.
    const browserScene = async (look) => {
      await ev(`(() => { window.__realWebkit = window.webkit; delete window.webkit; })()`);
      await ev(`__loom.browser.newBrowserPane()`);
      await until(`document.querySelector('.bw-bar')`, '浏览器窗格工具栏', 8000);
      await sleep(400);
      await shot(`${look}-12-browser-pane`);
      await ev(`window.loom.command('closeTab')`);
      await sleep(300);
      await ev(`window.webkit = window.__realWebkit`);
    };

    // ---------- 暗色场景图 ----------
    await check('dark scenes: screenshots of every view', async () => {
      await scenes('dark');
      await browserScene('dark');
    });

    // ---------- 切到亮色：不刷新页面 ----------
    await check('「亮色」: the page turns light without a reload', async () => {
      await ev(`window.__noReload = 'same page'`);
      await pickAppearance('light');
      await until(`document.documentElement.getAttribute('data-theme') === 'light'`, 'data-theme=light');
      ok(await ev(`window.__noReload`) === 'same page', '页面被刷新了');
      ok(await ev(`document.querySelector('meta[name="color-scheme"]').getAttribute('content')`) === 'light', 'meta color-scheme');
      ok(await css('--background') === '#f1f1f3' && await css('--foreground') === '#171717', `令牌 ${await css('--background')} / ${await css('--foreground')}`);
      ok(await ev(`getComputedStyle(document.documentElement).colorScheme`) === 'light', 'color-scheme');
      ok(await ev(`getComputedStyle(document.body).backgroundColor`) === 'rgb(241, 241, 243)', `body 背景 ${await ev('getComputedStyle(document.body).backgroundColor')}`);
      const posted = (await native('appearance')).at(-1);
      ok(posted && posted.mode === 'light' && posted.persist === true, `壳收到 ${JSON.stringify(posted)}`);
      ok((await ev(`JSON.parse(localStorage.getItem('loom.settings')).uiAppearance`)) === 'light', '写进设置');
    });
    await check('「亮色」: open terminals take the light slot at once', async () => {
      const t = await ev(`(() => { const th = __loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme; return { background: th.background, foreground: th.foreground, red: th.red, brightBlack: th.brightBlack }; })()`);
      ok(t.background === '#ffffff' && t.foreground === '#4d4d4c', JSON.stringify(t));
      ok(await css('--term-bg') === '#ffffff' && await ev(`document.documentElement.getAttribute('data-term-mode')`) === 'light', '--term-bg / data-term-mode');
      ok(await ev(`getComputedStyle(document.querySelector('.pane .xterm')).backgroundColor`) === 'rgb(255, 255, 255)', '窗格背景跟着终端画布');
    });
    await check('light scenes: screenshots, no unreadable text and no leftover dark blocks', async () => {
      await scenes('light');
      await browserScene('light');
    });
    await closeSettings();
    await fillTerminal();
    await openSettings('appearance');
    const allCats = await ev(`[...document.querySelectorAll('#settings .settings-tab[data-cat]')].map((t) => t.dataset.cat)`);
    await closeSettings();
    for (const [name, selector] of [['main', null], ...allCats.map((c) => [`settings-${c}`, c])]) {
      await check(`light readability scan: ${name}`, async () => {
        if (selector) await openSettings(selector); else await closeSettings();
        await sleep(300);
        if (!selector) ok(await ev(`!!document.querySelector('.sb-item[data-key="keepAwake"]')`), '状态栏有「保持唤醒中」（防休眠）');
        const { faint, dark } = await ev(SCAN);
        const allowed = (d) => /scheme-swatch|term-/.test(d.el);
        const bad = [...faint.map((f) => `文字对比不足 ${JSON.stringify(f)}`), ...dark.filter((d) => !allowed(d)).map((d) => `残留深色块 ${JSON.stringify(d)}`)];
        ok(bad.length === 0, `${bad.length} 处：\n      ${bad.slice(0, 12).join('\n      ')}`);
      });
    }

    await closeSettings();
    for (const reason of ['正在操控手机', '正在操控浏览器']) {
      await check('light keep-awake reason: ' + reason, async () => {
        await ev(`(() => { window.loomNative.keepAwake = { mode: 'auto', active: true, reason: ${JSON.stringify(reason)} }; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'keepAwake' } })); })()`);
        await until(`document.querySelector('.sb-item[data-key="keepAwake"]')?.title.includes(${JSON.stringify(reason)})`, '状态栏显示唤醒原因');
        await openSettings('agent');
        ok(await ev(`document.querySelector('[data-row="keepAwake"]').textContent.includes(${JSON.stringify(reason)})`), '设置显示唤醒原因');
        const { faint, dark } = await ev(SCAN);
        ok(!faint.length && !dark.length, JSON.stringify({ faint, dark }));
        await shot('light-awake-' + (reason.includes('手机') ? 'phone' : 'browser'));
      });
    }

    // ---------- 终端配色：两个槽 ----------
    await check('terminal schemes: a pick in the light slot applies now; the dark slot waits for dark', async () => {
      await openSettings('appearance');
      const list = page.locator('#settings [data-key="termThemeLight"] .scheme-opt');
      ok((await list.count()) >= 8, `亮色槽 ${await list.count()} 套`);
      ok((await page.locator('#settings [data-key="termThemeDark"] .scheme-opt').count()) >= 18, '暗色槽套数');
      await page.locator('#settings button[data-key="termThemeLight:solarized-light"]').click();
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background === '#fdf6e3'`, '终端换成 Solarized Light');
      ok(await css('--term-bg') === '#fdf6e3', '--term-bg 跟着');
      ok((await page.locator('#settings button[data-key="termThemeLight:solarized-light"]').getAttribute('aria-checked')) === 'true', '选中项 aria-checked');
      await page.locator('#settings button[data-key="termThemeDark:dracula"]').click();
      await sleep(200);
      ok(await ev(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background`) === '#fdf6e3', '亮色外观下选暗色槽不动终端');
      const stored = await ev(`JSON.parse(localStorage.getItem('loom.settings'))`);
      ok(stored.termThemeLight === 'solarized-light' && stored.termThemeDark === 'dracula', JSON.stringify([stored.termThemeLight, stored.termThemeDark]));
      await shot('light-13a-term-scheme-picker');
      await closeSettings();
      await fillTerminal();
      await sleep(200);
      ok(await ev(`getComputedStyle(document.querySelector('.pane .xterm')).backgroundColor`) === 'rgb(253, 246, 227)', '窗格背景是 Solarized Light 画布');
      await shot('light-13-terminal-solarized');
    });
    await check('terminal schemes: back to 「暗色」 the terminal takes the dark slot', async () => {
      await pickAppearance('dark');
      await until(`document.documentElement.getAttribute('data-theme') === 'dark'`, '回到暗色');
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background === '#282a36'`, '终端换成 Dracula');
      ok(await ev(`document.documentElement.getAttribute('data-term-mode')`) === 'dark', 'data-term-mode');
      await closeSettings();
      await fillTerminal();
      await sleep(200);
      await shot('dark-13-terminal-dracula');
      await openSettings('appearance');
      await page.locator('#settings button[data-key="termThemeDark:argo-dark"]').click();
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background === '#141414'`, '回到 Argo 默认');
    });
    await check('terminal schemes: options show their eight ANSI colors; the slot in use says 正在使用; search filters by name', async () => {
      await openSettings('appearance');
      // 色块用主题自己的颜色：画布上写 Aa，再排 8 个 ANSI 色（普通色，不含亮色）。
      const swatch = await ev(`(() => {
        const el = document.querySelector('#settings button[data-key="termThemeDark:dracula"] .scheme-swatch');
        return {
          blocks: [...el.querySelectorAll('i')].map((i) => getComputedStyle(i).backgroundColor),
          background: getComputedStyle(el).backgroundColor,
          color: getComputedStyle(el).color,
        };
      })()`);
      const dracula = await ev(`import('/js/terminal-themes.js').then((m) => m.themeById('dracula'))`);
      const rgb = (hex) => {
        const n = parseInt(hex.slice(1), 16);
        return `rgb(${(n >> 16) & 255}, ${(n >> 8) & 255}, ${n & 255})`;
      };
      ok(swatch.blocks.length === 8, `色块 ${swatch.blocks.length} 个`);
      ok(JSON.stringify(swatch.blocks) === JSON.stringify(dracula.ansi.slice(0, 8).map(rgb)), `色块 ${swatch.blocks.join(' / ')}`);
      ok(swatch.background === rgb(dracula.background) && swatch.color === rgb(dracula.foreground), '画布与前景色也是这套的');
      // 暗色外观下：暗色槽的已选项「正在使用」，亮色槽只是「已选」。
      const badges = await ev(`(() => {
        const text = (key) => document.querySelector('#settings button[data-key="' + key + '"] .scheme-badge')?.textContent || '';
        return { dark: text('termThemeDark:argo-dark'), light: text('termThemeLight:solarized-light') };
      })()`);
      ok(badges.dark === '正在使用' && badges.light === '已选', JSON.stringify(badges));
      // 搜索只按名字筛，清空后整套回来。
      const search = '#settings .scheme-search[aria-label="搜索暗色外观时用"]';
      await page.locator(search).fill('gruv');
      await sleep(100);
      ok(JSON.stringify(await ev(`[...document.querySelectorAll('#settings [data-key="termThemeDark"] .scheme-name')].map((n) => n.textContent)`)) === JSON.stringify(['Gruvbox Dark']), '只剩 Gruvbox Dark');
      await page.locator(search).fill('tokyo');
      await sleep(100);
      ok((await page.locator('#settings [data-key="termThemeDark"] .scheme-opt').count()) === 1, '东京之夜只剩暗色那套');
      await page.locator(search).fill('');
      await sleep(100);
      ok((await page.locator('#settings [data-key="termThemeDark"] .scheme-opt').count()) >= 18, '清空搜索后全回来');
      await shot('dark-13a-term-scheme-picker');
    });
    await check('terminal schemes: hover and arrows only preview; Esc restores; Enter applies', async () => {
      await openSettings('appearance');
      const saved = await ev(`JSON.parse(localStorage.getItem('loom.settings')).termThemeDark`);
      const termBg = () => ev(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background`);
      const previewBg = () => ev(`getComputedStyle(document.querySelector('#settings .scheme-preview .term-theme-preview')).backgroundColor`);

      // 悬停 dracula：预览是它的画布，终端和已保存设置都不动。
      await page.locator('#settings button[data-key="termThemeDark:dracula"]').hover();
      await sleep(120);
      ok(await previewBg() === 'rgb(40, 42, 54)', `预览 ${await previewBg()}`);
      ok(await termBg() === '#141414', '终端没换');
      ok(await ev(`JSON.parse(localStorage.getItem('loom.settings')).termThemeDark`) === saved, '没有保存');
      // 鼠标离开列表：预览回到已选的 Argo 默认。
      await page.mouse.move(5, 5);
      await sleep(120);
      ok(await previewBg() === 'rgb(20, 20, 20)', `离开后预览 ${await previewBg()}`);

      // 上下键：只移动焦点和预览，不保存。
      await page.locator('#settings button[data-key="termThemeDark:argo-dark"]').focus();
      await page.keyboard.press('ArrowDown');
      await sleep(120);
      const focused = await ev(`document.activeElement?.dataset?.key`);
      ok(focused === 'termThemeDark:ghostty-default-dark', `焦点 ${focused}`);
      ok((await page.locator('#settings button[data-key="termThemeDark:argo-dark"]').getAttribute('aria-checked')) === 'true', '移动不改变已选');
      ok(await termBg() === '#141414' && await ev(`JSON.parse(localStorage.getItem('loom.settings')).termThemeDark`) === saved, '移动不保存');
      ok(await previewBg() === 'rgb(40, 44, 52)', `预览 ${await previewBg()}`);

      // Esc：预览回到已选，焦点回到它，设置页不关。
      await page.keyboard.press('Escape');
      await sleep(120);
      ok(await previewBg() === 'rgb(20, 20, 20)', `Esc 后预览 ${await previewBg()}`);
      ok(await ev(`document.querySelector('#settings')?.hidden === false`), '设置页还开着');
      ok(await ev(`document.activeElement?.dataset?.key`) === 'termThemeDark:argo-dark', '焦点回到已选');

      // 回车：保存并应用到现在打开的终端。
      await page.keyboard.press('ArrowDown');
      await sleep(120);
      await page.keyboard.press('Enter');
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background === '#282c34'`, '回车后终端换成 Ghostty Default Style Dark');
      ok(await ev(`JSON.parse(localStorage.getItem('loom.settings')).termThemeDark`) === 'ghostty-default-dark', '回车保存');
      // 恢复 Argo 默认，后面的检查仍从这里开始。
      await page.locator('#settings button[data-key="termThemeDark:argo-dark"]').click();
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background === '#141414'`, '恢复 Argo 默认');
    });
    await check('terminal schemes: the preview is set in the terminal font settings; the two pickers are spaced like page sections', async () => {
      await openSettings('appearance');
      // 两个选择器之间按设置页分组的节奏（18px 外距 + 分隔线 + 12px 内距），不再贴着上面的列表。
      const gap = await ev(`(() => {
        const rows = [...document.querySelectorAll('#settings .scheme-row')].filter((r) => r.querySelector('[data-key="termThemeDark"], [data-key="termThemeLight"]'));
        return Math.round(rows[1].querySelector('.lbl').getBoundingClientRect().top - rows[0].querySelector('.scheme-picker').getBoundingClientRect().bottom);
      })()`);
      ok(gap >= 28, `亮色标题离暗色选择器 ${gap}px`);
      // 预览用终端的字体、字号、行高；光标是占一格、一行高的块。
      const measure = () => ev(`(() => {
        const p = document.querySelector('#settings .scheme-row .term-theme-preview');
        const cs = getComputedStyle(p);
        const probe = document.createElement('span');
        probe.textContent = '0'.repeat(10);
        probe.style.cssText = 'position:absolute;visibility:hidden;white-space:pre';
        p.append(probe);
        const cell = probe.getBoundingClientRect().width / 10;
        probe.remove();
        const lines = p.querySelectorAll('.term-preview-line');
        const cursor = p.querySelector('.term-preview-cursor').getBoundingClientRect();
        return { family: cs.fontFamily, size: parseFloat(cs.fontSize), cell, cursorW: cursor.width, cursorH: cursor.height, first: lines[0].getBoundingClientRect().height, wide: p.scrollWidth - p.clientWidth };
      })()`);
      let m = await measure();
      ok(m.size === 14 && Math.abs(m.first - 14) < 1.5, `默认 14px、行高 1：${JSON.stringify(m)}`);
      ok(Math.abs(m.cursorW - m.cell) < 1 && Math.abs(m.cursorH - m.first) < 1.5, `光标占一格一行：${JSON.stringify(m)}`);
      const setFont = (size, lh, family) => ev(`(async () => { const s = await import('/js/state.js'); Object.assign(s.app.settings, { termFont: ${size}, termLineHeight: ${lh}, termFontFamily: ${JSON.stringify(family)} }); s.saveSettings(); })()`);
      await setFont(18, 1.5, 'Menlo');
      await closeSettings();
      await openSettings('appearance');
      m = await measure();
      ok(m.size === 18 && m.family.startsWith('Menlo'), `字号和字体跟终端设置：${m.size}px ${m.family.slice(0, 40)}`);
      ok(Math.abs(m.first - 27) < 1.5, `行高 1.5 → 27px：${m.first}`);
      ok(Math.abs(m.cursorW - m.cell) < 1 && Math.abs(m.cursorH - 27) < 1.5, `光标仍占一格一行：${JSON.stringify(m)}`);
      ok(m.wide <= 1, `大字号下预览折行，不横向溢出：${m.wide}px`);
      await shot('dark-13c-term-scheme-preview-font');
      await setFont(14, 1, '');
      await closeSettings();
    });
    await check('terminal schemes: opening the appearance pickers stays quick', async () => {
      await closeSettings();
      const t = await ev(`new Promise((resolve) => {
        const t0 = performance.now();
        window.loom.command('settingsPanel');
        requestAnimationFrame(() => resolve({
          ms: performance.now() - t0,
          pickers: document.querySelectorAll('#settings .scheme-picker').length,
          previews: document.querySelectorAll('#settings .term-theme-preview').length,
          chatPreviews: document.querySelectorAll('#settings .chat-theme-preview').length,
          options: document.querySelectorAll('#settings .scheme-opt').length,
        }));
      })`);
      ok(t.pickers === 4 && t.previews === 2 && t.chatPreviews === 2, JSON.stringify(t));
      ok(t.options >= 50, `聊天+终端共 ${t.options} 项`);
      ok(t.ms < 1500, `打开耗时 ${Math.round(t.ms)}ms`);
      console.log(`     打开外观设置并画出聊天与终端配色：${Math.round(t.ms)}ms（${t.options} 项，${t.chatPreviews}+${t.previews} 个预览）`);
      await shot('dark-13b-term-scheme-reopen');
    });
    await check('chat schemes: independent from terminal schemes, live CSS update, search and Escape cancel', async () => {
      await openSettings('appearance');
      ok(await css('--chat-strong') === '#ffffff', '默认极简中性 --chat-strong');
      await page.locator('#settings button[data-key="chatThemeDark:azure-bold"]').click();
      await until(`getComputedStyle(document.documentElement).getPropertyValue('--chat-strong').trim() === '#7dd3fc'`, '切到澄蓝强调立即生效');
      ok(await ev(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background`) === '#141414', '切聊天配色不影响终端画布');
      await page.locator('#settings .scheme-search[aria-label="搜索暗色外观时的聊天配色"]').fill('rose pine');
      await sleep(100);
      ok((await page.locator('#settings [data-key="chatThemeDark"] .scheme-opt').count()) === 1, 'rose pine 折叠音标命中 Rosé Pine');
      await page.locator('#settings .scheme-search[aria-label="搜索暗色外观时的聊天配色"]').fill('');
      await sleep(100);
      await page.locator('#settings button[data-key="chatThemeDark:clean-neutral"]').click();
      await until(`getComputedStyle(document.documentElement).getPropertyValue('--chat-strong').trim() === '#ffffff'`, '恢复极简中性');
    });

    // ---------- 跟随系统 ----------
    await check('「跟随系统」 follows prefers-color-scheme live and survives a reload', async () => {
      await pickAppearance('system');
      await page.emulateMedia({ colorScheme: 'dark' });
      await until(`document.documentElement.getAttribute('data-theme') === 'dark'`, '系统暗色 → 暗色');
      await ev(`window.__noReload = 'same page'`);
      await page.emulateMedia({ colorScheme: 'light' });
      await until(`document.documentElement.getAttribute('data-theme') === 'light'`, '系统亮色 → 亮色');
      ok(await ev(`window.__noReload`) === 'same page', '没有刷新');
      await until(`__loom.term.paneOf(${JSON.stringify(sh1.id)}).term.options.theme.background === '#fdf6e3'`, '终端跟着系统换到亮色槽');
      await page.emulateMedia({ colorScheme: 'dark' });
      await until(`document.documentElement.getAttribute('data-theme') === 'dark'`, '系统再变暗');
      ok((await native('appearance')).at(-1).mode === 'system', `壳收到 ${JSON.stringify((await native('appearance')).at(-1))}`);
      await page.emulateMedia({ colorScheme: 'light' });
      await reload();
      await until(`document.documentElement.dataset.ready === '1'`, '刷新后就绪');
      ok(await theme() === 'light', `刷新后 data-theme ${await theme()}`);
      ok(await ev(`JSON.parse(localStorage.getItem('loom.settings')).uiAppearance`) === 'system', '刷新后设置仍是跟随系统');
      // The page's modules arrive late (context.route below): every frame drawn meanwhile is already light.
      const frames = await ev('window.__frames');
      ok(frames.length >= 2 && frames.every((v) => v === 'light'), `首屏闪了一下，模块加载前画出的帧：${JSON.stringify(frames)}`);
      // 「跟随系统」 moves the shell's pages too: no settings event, only the OS flip.
      const before = (await native('browserDark')).length;
      await page.emulateMedia({ colorScheme: 'dark' });
      await until(`window.__native.filter((m) => m.type === 'browserDark').length > ${before} && window.__native.filter((m) => m.type === 'browserDark').at(-1).appearance === 'dark'`, '系统变暗时壳收到 browserDark appearance=dark');
      await page.emulateMedia({ colorScheme: 'light' });
      await until(`window.__native.filter((m) => m.type === 'browserDark').at(-1).appearance === 'light'`, '系统变亮时壳收到 browserDark appearance=light');
    });

    // ---------- 网页暗色 ----------
    await check('网页暗色: three options, the default follows Argo, and the shell is told the look', async () => {
      await pickAppearance('light');
      await openSettings('browser');
      const labels = await ev(`[...document.querySelectorAll('#settings .seg[data-key="browserDarkMode"] button')].map((b) => b.textContent)`);
      ok(JSON.stringify(labels) === JSON.stringify(['跟随 Argo 外观（默认）', '始终暗色', '跟随网站']), JSON.stringify(labels));
      ok(await ev(`document.querySelector('#settings button[data-key="browserDarkMode:app"]').getAttribute('aria-pressed')`) === 'true', '默认选中跟随 Argo 外观');
      await until(`window.__native.some((m) => m.type === 'browserDark' && m.appearance === 'light')`, '亮色下壳收到 browserDark appearance=light');
      const m = (await native('browserDark')).at(-1);
      ok(m.mode === 'app' && m.appearance === 'light' && Array.isArray(m.exceptions), JSON.stringify(m));
      await page.locator('#settings button[data-key="browserDarkMode:dark"]').click();
      await until(`window.__native.filter((x) => x.type === 'browserDark').at(-1)?.mode === 'dark'`, '始终暗色');
      ok((await native('browserDark')).at(-1).appearance === 'light', '始终暗色在亮色界面下仍带 appearance=light');
      await page.locator('#settings button[data-key="browserDarkMode:app"]').click();
      await pickAppearance('dark');
      await until(`window.__native.filter((x) => x.type === 'browserDark').at(-1)?.appearance === 'dark'`, '外观翻回暗色，网页暗色一起收到');
    });
    await check('网页暗色: a stored force is read as 跟随 Argo 外观 and written back as app', async () => {
      await ev(`(() => { const s = JSON.parse(localStorage.getItem('loom.settings') || '{}'); s.browserDarkMode = 'force'; localStorage.setItem('loom.settings', JSON.stringify(s)); })()`);
      await reload();
      await until(`document.documentElement.dataset.ready === '1'`, '就绪');
      await until(`window.__native.some((m) => m.type === 'browserDark')`, '启动时发布');
      ok((await native('browserDark')).at(-1).mode === 'app', `发布的 mode ${(await native('browserDark')).at(-1).mode}`);
      await openSettings('browser');
      ok(await ev(`document.querySelector('#settings button[data-key="browserDarkMode:app"]').getAttribute('aria-pressed')`) === 'true', '设置里显示跟随 Argo 外观');
    });

    ok(pageErrors.length === 0, `页面异常：${pageErrors.slice(0, 3).join(' | ')}`);
    return results;
  } finally {
    try { await context?.close(); } catch {}
    try { await browser?.close(); } catch {}
    try { await mock?.stop(); } catch {}
    if (!KEEP) fs.rmSync(runHome, { recursive: true, force: true, maxRetries: 5 });
  }
}

const engineArg = opt('--engine', 'both');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
let pw;
try { pw = await loadPlaywright(); } catch (e) { console.error(`WebKit 环境不可用：${e.message}`); process.exit(3); }
let failed = 0;
for (const engine of engines) {
  console.log(`\n=== ${engine} ===`);
  try {
    const r = await runEngine(pw, engine);
    failed += r.filter((x) => !x.ok).length;
    for (const x of r.filter((y) => !y.ok)) console.log(`  ✗ ${engine}-${x.name}: ${x.error}`);
  } catch (e) {
    if (e.kind === 'unavailable') { console.error(`WebKit 环境不可用：${e.message}`); process.exit(3); }
    console.error(`${engine} 运行失败：${e.stack || e.message}`);
    failed++;
  }
}
console.log(failed ? `\nFAIL ${failed}` : `\nPASS（截图 ${SHOTS}）`);
process.exit(failed ? 1 : 0);
