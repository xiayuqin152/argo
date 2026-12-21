#!/usr/bin/env node
// Core-interaction compatibility e2e for the Mac WKWebView (WebKit/JavaScriptCore)
// and the Chromium baseline the rest of web/dev runs on.
//
// Both engines execute the same scenario against a private mock (web/dev/mock.mjs):
//   sidebar workspace/agent/tab clicks, terminal typing + paste, IME candidate
//   Enter, split-sash drag, terminal context menu, Mod+K palette, settings,
//   browser tab add/close through a mock native host, and layout after resize.
//
// The run deliberately emulates the Mac shell the user actually uses: before any
// page script runs, navigator.platform is MacIntel (so `isMac`/⌘ shortcuts take
// the Mac path) and the WKScriptMessageHandler bridge exists. The mock host then
// answers `browser` bridge messages by updating the server catalog, which is what
// the Mac BrowserTabsController does for the page.
//
//   node web/dev/e2e-webkit.mjs --engine webkit
//   node web/dev/e2e-webkit.mjs --engine chromium
//   node web/dev/e2e-webkit.mjs --both            # side-by-side comparison
//   ... [--loomd <unused>] [--shots <dir>] [--keep]
//
// WebKit needs the private Playwright/WPE tree documented by mac_perf:
//   source /tmp/mac_perf-wk/wk-env.sh
//   LOOM_PLAYWRIGHT=/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs
// When it cannot launch, the script prints `WebKit 环境不可用：…` and exits 3;
// it never silently skips the WebKit group.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(DIR, '..', '..');
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = path.resolve(opt('--shots', '/tmp/loom-webkit-e2e'));
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// ---------- Playwright (not a repo dependency: resolved from the environment) ----------
async function loadPlaywright() {
  const candidates = [
    process.env.LOOM_PLAYWRIGHT,
    '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs',
  ].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  try {
    const { createRequire } = await import('node:module');
    return createRequire(import.meta.url)('playwright-core');
  } catch {
    throw tagged('unavailable', `找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
  }
}

const tagged = (kind, message) => Object.assign(new Error(message), { kind });

function chromePath() {
  const home = process.env.HOME || os.homedir();
  const found = process.env.LOOM_CHROME || [
    path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),
    path.join(home, '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome'),
  ].find((c) => fs.existsSync(c));
  if (!found || !fs.existsSync(found)) throw tagged('unavailable', 'LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}

// The WebKit browser binary lives in the real Playwright cache; run-e2e.sh may
// have replaced HOME for state isolation, so resolve it through the env var.
function webkitCache() {
  return process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
}

async function launchBrowser(pw, engine) {
  if (engine === 'webkit') {
    const cache = webkitCache();
    const installed = fs.existsSync(cache) && fs.readdirSync(cache).some((n) => /^webkit/.test(n));
    if (!installed) throw tagged('unavailable', `没有找到 Playwright WebKit（${cache}）`);
    try {
      return await pw.webkit.launch({ headless: true, timeout: 60000 });
    } catch (e) {
      throw tagged('unavailable', `Playwright WebKit 启动失败：${e.message.split('\n')[0]}`);
    }
  }
  try {
    return await pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
  } catch (e) {
    throw tagged('unavailable', `Chromium 启动失败：${e.message.split('\n')[0]}`);
  }
}

// ---------- mock (private HOME, never the real loom state) ----------
async function startMock(home) {
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
  let out = '', err = '';
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => {
      out += d;
      const m = out.match(/LOOM_MOCK (.*)/);
      if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); }
    });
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
  return { roots, info, base, auth, api, proc, stop, log: () => out + err };
}

// ---------- one engine run ----------
async function runEngine(pw, engine) {
  const results = [];
  const runHome = fs.mkdtempSync(path.join(os.tmpdir(), `loom-wk-${engine}-`));
  const prefix = `${engine}-`;
  let mock = null, browser = null, context = null;
  let seq = 0;
  const shotDir = path.join(SHOTS, engine);
  fs.mkdirSync(shotDir, { recursive: true });

  try {
    mock = await startMock(runHome);
    const { roots, info, api } = mock;

    // Fixture: one project with four roots and two workspaces, terminals in
    // each, one managed Agent, and two server-owned browser tabs.
    const { project, workspace: ws1 } = await api('POST', '/api/projects', { name: 'WkDemo', path: roots.container });
    for (const p of [roots.api, roots.web, roots.tools, roots.webWt]) await api('POST', `/api/projects/${project.id}/roots`, { path: p });
    const ws1v = await api('PUT', `/api/workspaces/${ws1.id}`, { focus: [roots.api, roots.web] });
    const ws2 = await api('POST', '/api/workspaces', { name: 'Second', projectId: project.id });
    await api('PUT', `/api/workspaces/${ws2.id}`, { focus: [roots.tools] });
    const CTX1 = 'root:' + roots.api, CTX2 = 'root:' + roots.tools;
    const term1 = await api('POST', '/api/terminals', { ws: ws1v.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'core', context: CTX1 });
    const term2 = await api('POST', '/api/terminals', { ws: ws1v.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'second', context: CTX1 });
    await api('POST', '/api/terminals', { ws: ws2.id, cwd: roots.tools, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'tools', context: CTX2 });
    const agent = await api('POST', '/api/agents', { ws: ws1v.id, cwd: roots.api, profile: 'claude', context: CTX1 });
    const agentTermId = agent.id;
    // An Agent in the second workspace behind its shell: a click on its row
    // from the first workspace lands on a tab that is not the one shown first.
    const agent2 = await api('POST', '/api/agents', { ws: ws2.id, cwd: roots.tools, profile: 'claude', context: CTX2 });
    const hostDefault = { connected: true, ready: true, stale: false, available: false, leaseActive: false, leaseWorkspace: '', leaseExpiresAt: null, reason: 'denied' };
    let catalog = [
      { id: 't1', group: 'fixture-browser', owner: 'user', url: 'https://example.test/one', title: 'One' },
      { id: 't2', group: 'fixture-browser', owner: 'user', url: 'https://example.test/two', title: 'Two' },
    ];
    let activeTab = 't1';
    const setCatalog = (ws, next, active) => api('POST', `/__mock/browser/state?ws=${encodeURIComponent(ws)}`, { tabs: next, groups: [{ id: 'fixture-browser', ws, current: active }], active, host: hostDefault });
    await setCatalog(ws1v.id, catalog, activeTab);

    browser = await launchBrowser(pw, engine);
    // Retina like the user's Mac (the WebKit WPE port reports DPR 1 by itself).
    context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
    // Headless Chromium denies clipboard writes without the grant; WebKit
    // allows them inside a click, which is what summary.copy checks there.
    if (engine === 'chromium') await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: new URL(info.url).origin });
    // Emulate the Mac shell the user has: MacIntel platform (so isMac and ⌘
    // shortcuts are exercised) and the WKScriptMessageHandler bridge.
    await context.addInitScript(() => {
      try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
      window.__nativeMessages = [];
      window.webkit = { messageHandlers: { loom: { postMessage(m) {
        window.__nativeMessages.push({ ...m, at: performance.now() });
        try { window.__toHost?.(m); } catch {}
      } } } };
      window.loomNative = { hostID: 'wk-fixture' };
      // MAC-01/02: a shell that writes OSC 52 text and answers ⌃V image
      // requests. No other capability, as before this object existed.
      window.loom = { shell: { build: 1, caps: ['clipboard.write', 'clipboard.image'] } };
      window.__requests = [];
      const f = window.fetch;
      window.fetch = (input, init) => {
        const url = String(input);
        if (url.includes('/input') || url.includes('/api/agents')) window.__requests.push({ url, body: init?.body ?? null });
        return f(input, init);
      };
    });
    // The mock native host: answer the page's browser ops with a catalog push,
    // the observable half of BrowserTabsController.
    await context.exposeBinding('__toHost', async (src, msg) => {
      if (msg?.type === 'clipboardImage') {
        // An empty Mac clipboard: the shell answers `none`, 80 ms later so
        // keys typed meanwhile must wait behind the ⌃V.
        await src.page.evaluate((id) => setTimeout(() => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'clipboardImage', id, none: true } })), 80), msg.id);
        return;
      }
      if (!msg || msg.type !== 'browser') return;
      const ws = msg.ws || ws1v.id;
      try {
        if (msg.op === 'open') {
          const id = 'n' + (++seq);
          catalog = [...catalog, { id, group: msg.group, owner: 'user', url: msg.url, title: msg.url }];
          activeTab = id;
        } else if (msg.op === 'close') {
          catalog = catalog.filter((t) => t.id !== msg.tab);
          activeTab = catalog[0]?.id || null;
        } else if (msg.op === 'activate') {
          activeTab = msg.tab;
        } else if (msg.op === 'navigate') {
          catalog = catalog.map((t) => (t.id === msg.tab ? { ...t, url: msg.url, title: msg.url } : t));
        } else return;
        await setCatalog(ws, catalog, activeTab);
      } catch { /* the page re-reads the catalog on reconnect */ }
    });

    const page = await context.newPage();
    const pageErrors = [];
    page.on('pageerror', (e) => pageErrors.push(String(e)));
    page.on('console', (m) => { if (m.type() === 'error') pageErrors.push('console: ' + m.text() + (m.location()?.url ? ' ' + m.location().url : '')); });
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
      try { await fn(); results.push({ name, ok: true }); console.log(`  ✓ ${prefix}${name}`); }
      catch (e) { results.push({ name, ok: false, error: e.message }); console.log(`  ✗ ${prefix}${name}: ${e.message}`); }
    };
    const shot = async (name) => {
      try {
        const file = path.join(shotDir, `${String(++seq).padStart(2, '0')}-${name}.png`);
        await page.screenshot({ path: file });
      } catch { /* screenshots are evidence, not assertions */ }
    };
    const termText = (id) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); if (!p?.term) return ''; const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`);
    // A command's output line and its following prompt arrive as separate
    // PTY frames. Sampling a later check before the prompt lands used to make
    // a delayed prompt look like a command the IME had just executed.
    const promptCount = (id) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); if (!p?.term) return 0; const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return (s.match(/@mock:/g) || []).length; })()`);
    const waitPrompt = async (id, before, what) => {
      for (let i = 0; i < 200; i++) { if ((await promptCount(id)) > before) return; await sleep(50); }
      throw new Error(`等待超时：${what}（提示符仍是 ${before} 个）`);
    };
    const clickSel = async (sel, opts = {}) => { await page.locator(sel).first().click(opts); };
    // A split renames the tab ("core" → "bash — svc-api×2"), so select it by
    // the stable tab id that owns the terminal instead of by text.
    const selectTermTab = async (termId) => {
      const id = await ev(`__loom.term.tabOfPane('terminal:' + ${JSON.stringify(termId)})?.id`);
      if (!id) throw new Error('找不到终端所在的标签');
      await clickSel(`.tab[data-tab="${id}"]`);
    };
    const key = (k) => page.keyboard.press(k);

    await page.goto(info.url);
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
    // Approved default: single click selects; double click / Enter opens.
    // The press-specific cases below opt in explicitly in their own scopes.
    await ev(`__loom.app.settings.sidebarFollowOnPress = false`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws1v.id)}`, '默认工作区');
    await until(`__loom.term.paneOf(${JSON.stringify(term1.id)})`, '终端挂载');
    await until(`__loom.term.paneOf(${JSON.stringify(agentTermId)})`, 'Agent 终端挂载');

    // ---------- 侧栏：工作区、Agent ----------
    await check('sidebar.workspace.click', async () => {
      await until(`document.querySelectorAll('.ws-row').length === 2`, '两个工作区行');
      await clickSel(`.ws-row[data-ws="${ws2.id}"]`);
      await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '切到第二工作区');
      await clickSel(`.ws-row[data-ws="${ws1v.id}"]`);
      await until(`__loom.app.wsId === ${JSON.stringify(ws1v.id)}`, '切回第一工作区');
      await until(`document.querySelector('.ws-row[aria-selected="true"]')?.dataset.ws === ${JSON.stringify(ws1v.id)}`, '侧栏选中第一工作区');
      await sleep(150);
    });
    await check('sidebar.agent.click', async () => {
      await until(`!!document.querySelector('.agent-row[data-ws="${ws1v.id}"]')`, '侧栏 Agent 行');
      await sleep(100);
      // The sidebar follows terminal-focus with a soon() redraw. Record that
      // exact focus event and the sidebar render count at the moment it is
      // dispatched; the assertion then waits for THAT redraw. Reading the DOM
      // inside the event (or right after the pane appears) is before the
      // redraw in WebKit, which was the source of the intermittent failure.
      await ev(`(() => {
        window.__u139Focus = null;
        const off = __loom.bus.on('terminal-focus', (key) => {
          if (key !== ${JSON.stringify('terminal:' + agentTermId)}) return;
          window.__u139Focus = {
            selected: [...document.querySelectorAll('#sidebar .t-row[aria-selected="true"]')].map((r) => r.dataset.id),
            renders: (__loom.perf.snapshot()['render.sidebar'] || 0),
          };
          off();
        });
      })()`);
      // 「侧栏点击跟随」 is off by default: one click only selects the row and
      // leaves the visible terminal alone; a double click opens the Agent.
      const agentRow = `.agent-row[data-ws="${ws1v.id}"]`;
      await clickSel(agentRow);
      await until(`document.querySelector(${JSON.stringify(agentRow)})?.getAttribute('aria-selected') === 'true'`, '单击选中 Agent 行');
      await sleep(250);
      if (await ev(`document.querySelector('.pane.focused')?.dataset.term`) === agentTermId) throw new Error('单击不应打开 Agent 终端');
      await page.locator(agentRow).first().dblclick();
      try { await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(agentTermId)}`, 'Agent 终端获得焦点', 8000); }
      catch (e) {
        // A timeout here is one of: the pane was not mounted yet (toast), the
        // workspace did not switch back, or focus stayed elsewhere. Say which.
        const state = await ev(`JSON.stringify({ wsId: __loom.app.wsId, paneMounted: !!__loom.term.paneOf(${JSON.stringify(agentTermId)}),
          focusedPane: document.querySelector('.pane.focused')?.dataset.term ?? null,
          active: (document.activeElement?.className || document.activeElement?.tagName || '').toString().slice(0, 60),
          toasts: [...document.querySelectorAll('.toast')].map((t) => t.textContent.slice(0, 60)) })`);
        throw new Error(`${e.message}；现场 ${state}`);
      }
      await until(`window.__u139Focus && (__loom.perf.snapshot()['render.sidebar'] || 0) > window.__u139Focus.renders`, 'terminal-focus 触发的侧栏重绘');
      // U139: the Agent being viewed is the sidebar's one current row; its
      // Workspace stops being current, and the accent fill is not grey.
      const current = () => ev(`(() => {
        const rows = [...document.querySelectorAll('#sidebar .t-row')];
        const sel = rows.filter((r) => r.getAttribute('aria-selected') === 'true');
        const normal = rows.find((r) => r.getAttribute('aria-selected') !== 'true');
        const rail = sel[0] ? getComputedStyle(sel[0], '::before') : null;
        return {
          ids: sel.map((r) => r.dataset.id),
          wsCurrent: rows.filter((r) => r.classList.contains('ws-row') && r.getAttribute('aria-selected') === 'true').map((r) => r.dataset.ws),
          bg: sel[0] ? getComputedStyle(sel[0]).backgroundColor : null,
          normalBg: normal ? getComputedStyle(normal).backgroundColor : null,
          railDisplay: rail ? rail.display : null,
        };
      })()`);
      // The sidebar redraw may land after the pane focus; wait for the causal
      // state instead of sampling one render.
      await until(`(() => {
        const rows = [...document.querySelectorAll('#sidebar .t-row')];
        const sel = rows.filter((r) => r.getAttribute('aria-selected') === 'true');
        return sel.length === 1 && sel[0].dataset.id === 'agent:${agentTermId}';
      })()`, '侧栏当前行是该 Agent', 8000);
      const a = await current();
      if (a.ids.length !== 1 || a.ids[0] !== 'agent:' + agentTermId) throw new Error(`当前行应唯一且为该 Agent：${JSON.stringify(a.ids)}`);
      if (a.wsCurrent.length) throw new Error('Agent 为当前行时 Workspace 行不应处于当前态');
      if (!a.bg || a.bg === 'rgba(0, 0, 0, 0)' || a.bg === a.normalBg) throw new Error(`当前行背景与普通行相同：${a.bg}`);
      const channels = (a.bg.match(/[\\d.]+/g) || []).map(Number);
      if (channels.length >= 3 && Math.max(...channels.slice(0, 3)) - Math.min(...channels.slice(0, 3)) >= 0.03) {
        throw new Error(`当前行仍是彩色色块，不是 Orca 中性洗：${a.bg}`);
      }
      if (a.railDisplay !== 'none') throw new Error(`当前行不应再有蓝色强调轨道：${a.railDisplay}`);
      await shot('sidebar-agent-current');
      await ev(`(async () => { (await import('/js/util.js')).bus.emit('agents'); })()`);
      await sleep(600);
      const b = await current();
      if (b.ids.length !== 1 || b.ids[0] !== 'agent:' + agentTermId) throw new Error(`Agent 事件重绘后当前行漂移：${JSON.stringify(b.ids)}`);
    });
    await check('tab.click', async () => {
      // Back to the first terminal's tab by title (tab ids are UI-local).
      await clickSel(`.tab:has-text("core")`);
      await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '终端标签切回 core');
      // A plain shell is no Agent row: the Workspace becomes the one current row.
      await until(`document.querySelector('.ws-row[data-ws="${ws1v.id}"][aria-selected="true"]')`, '无 Agent 时选中工作区');
      if (await ev(`[...document.querySelectorAll('#sidebar .agent-row[aria-selected="true"]')].length`)) throw new Error('shell 为当前终端时不应选中 Agent 行');
      await shot('sidebar-workspace-current');
      await clickSel(`.tab:has-text("second")`);
      await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term2.id)}`, '终端标签切到 second');
      await clickSel(`.tab:has-text("core")`);
      await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '回到 core');
    });

    // ---------- N7：按下即反馈 ----------
    // With 「侧栏点击跟随」 on (off by default, see sidebar.agent.click), a left press on a sidebar row selects it in the press's own frame and,
    // for an Agent of the context on screen, shows its pane; the click then
    // only moves the keyboard. The frame is read in the first animation frame
    // after pointerdown (what the user sees next). A right press, a press with
    // a modifier, a drag and a press released elsewhere change nothing.
    await check('sidebar.press.feedback', async () => {
      const agentRow = `.agent-row[data-id="agent:${agentTermId}"]`, ws2Row = `.ws-row[data-ws="${ws2.id}"]`;
      const center = async (sel) => { const b = await page.locator(sel).first().boundingBox(); if (!b) throw new Error('找不到 ' + sel); return { x: b.x + Math.min(60, b.width / 2), y: b.y + b.height / 2 }; };
      const state = `({ sel: [...document.querySelectorAll('#sidebar .t-row[aria-selected="true"]')].map((r) => r.dataset.id),
        agent: !!__loom.term.paneOf(${JSON.stringify(agentTermId)})?.el.offsetParent, core: !!__loom.term.paneOf(${JSON.stringify(term1.id)})?.el.offsetParent,
        ws: __loom.app.wsId })`;
      const arm = () => ev(`(() => { window.__press = null; addEventListener('pointerdown', () => requestAnimationFrame(() => { window.__press = ${state}; }), { capture: true, once: true }); })()`);
      const firstFrame = () => until(`window.__press`, '按下后的第一帧');
      const back = async () => {
        await key('Escape');
        await selectTermTab(term1.id);
        await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)} && document.querySelector('.ws-row[data-ws="${ws1v.id}"][aria-selected="true"]')`, '回到 core');        console.log('DBG', await ev(`JSON.stringify({ cols: __loom.term.paneOf(${JSON.stringify(term1.id)}).term.cols, tabs: [...document.querySelectorAll('.tab[data-tab]')].map((t) => t.textContent.slice(0, 20)), panes: document.querySelectorAll('.term-tabview:not([hidden]) .pane').length })`));
      };
      const wsSel = ['ws:' + ws1v.id];
      // Every case runs; a failed one is reported with the others at the end.
      const bad = [];
      const expect = (cond, msg) => { if (!cond) bad.push(msg); };
      await ev(`__loom.app.settings.sidebarFollowOnPress = true`);
      await back();
      try {
        const a = await center(agentRow);
        // Not a selecting press: the frame after it is unchanged.
        for (const [name, opts, mods] of [['右键', { button: 'right' }, []], ['⌘', {}, ['Meta']], ['⇧', {}, ['Shift']], ['⌥', {}, ['Alt']]]) {
          await page.mouse.move(a.x, a.y); await arm();
          for (const m of mods) await page.keyboard.down(m);
          await page.mouse.down(opts);
          const f = await firstFrame();
          await page.mouse.up(opts);
          for (const m of mods) await page.keyboard.up(m);
          expect(JSON.stringify(f.sel) === JSON.stringify(wsSel) && !f.agent && f.core, `${name}按下不应改变选中与窗格：${JSON.stringify(f)}`);
          await back();
        }
        // A left press: selected and shown in the press's frame, focus on click.
        await page.mouse.move(a.x, a.y); await arm();
        await page.mouse.down();
        const f = await firstFrame();
        expect(JSON.stringify(f.sel) === JSON.stringify(['agent:' + agentTermId]) && f.agent && !f.core, `按下的那一帧应已选中 Agent 行并显示它的窗格：${JSON.stringify(f)}`);
        await sleep(120);
        await page.mouse.up();
        await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(agentTermId)} && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentTermId)}`, '松开后 Agent 终端获得键盘');
        await until(`(${state}).sel.join() === 'agent:${agentTermId}'`, '侧栏当前行是该 Agent');
        // The current workspace's own row: its click changes no current row, so its press does not either.
        const cw = await center(`.ws-row[data-ws="${ws1v.id}"]`);
        await page.mouse.move(cw.x, cw.y); await arm();
        await page.mouse.down();
        const k = await firstFrame();
        await page.mouse.up();
        expect(JSON.stringify(k.sel) === JSON.stringify(['agent:' + agentTermId]) && k.agent, `按下当前工作区行不应改变当前行：${JSON.stringify(k)}`);
        await back();
        // A drag past the slop puts the view back before any drop target is shown.
        await page.mouse.move(a.x, a.y);
        await page.mouse.down();
        await page.mouse.move(a.x, a.y + 30, { steps: 4 });
        const dragging = await ev(`({ ...${state}, dragging: !!document.querySelector('.row-dragging') })`);
        await page.mouse.up();
        expect(dragging.dragging, '拖动没有开始');
        expect(!dragging.agent && dragging.core && !dragging.sel.includes('agent:' + agentTermId), `拖动开始后应恢复原来的窗格与选中：${JSON.stringify(dragging)}`);
        await sleep(150);
        const afterDrag = await ev(`(${state})`);
        expect(!afterDrag.agent && afterDrag.core && JSON.stringify(afterDrag.sel) === JSON.stringify(wsSel), `拖到侧栏内松开后不应切换：${JSON.stringify(afterDrag)}`);
        await back();
        // Another workspace's row: selected at once; released elsewhere, no click, put back.
        const w = await center(ws2Row);
        await page.mouse.move(w.x, w.y); await arm();
        await page.mouse.down();
        const g = await firstFrame();
        expect(JSON.stringify(g.sel) === JSON.stringify(['ws:' + ws2.id]) && g.ws === ws1v.id, `按下另一工作区行的那一帧应只选中它、不切换：${JSON.stringify(g)}`);
        const head = await center('#sidebar .sb-title');
        await page.mouse.move(head.x, head.y, { steps: 3 });
        await page.mouse.up();
        await sleep(150);
        const h2 = await ev(`(${state})`);
        expect(h2.ws === ws1v.id && JSON.stringify(h2.sel) === JSON.stringify(wsSel), `在别处松开后应恢复原来的选中：${JSON.stringify(h2)}`);
        await back();
      } finally {
        await ev(`__loom.app.settings.sidebarFollowOnPress = false`);
        // A timeout mid-press must not leave the button or a modifier down for the next checks.
        await page.mouse.up().catch(() => {});
        for (const m of ['Meta', 'Shift', 'Alt']) await page.keyboard.up(m).catch(() => {});
      }
      if (bad.length) throw new Error(bad.join('；'));
    });

    // An Agent row of another workspace: pressed, it stays the one current
    // row in every frame until its terminal has the keyboard (no hand-off to
    // either workspace's row while the switch runs).
    await check('sidebar.press.crossWorkspace', async () => {
      const sel = `.agent-row[data-id="agent:${agent2.id}"]`;
      await until(`!!document.querySelector(${JSON.stringify(sel)})`, '第二工作区的 Agent 行');
      const b = await page.locator(sel).first().boundingBox();
      await page.mouse.move(b.x + Math.min(60, b.width / 2), b.y + b.height / 2);
      await ev(`__loom.app.settings.sidebarFollowOnPress = true`);
      await ev(`(() => {
        const f = window.__frames = { seen: [], done: false };
        addEventListener('pointerdown', () => {
          const loop = () => {
            const ids = [...document.querySelectorAll('#sidebar .t-row[aria-selected="true"]')].map((r) => r.dataset.id).join(',');
            if (f.seen[f.seen.length - 1] !== ids) f.seen.push(ids);
            if (document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agent2.id)}) { f.done = true; return; }
            requestAnimationFrame(loop);
          };
          requestAnimationFrame(loop);
        }, { capture: true, once: true });
      })()`);
      try {
        await page.mouse.down(); await sleep(120); await page.mouse.up();
        await until(`window.__frames.done`, '第二工作区 Agent 获得键盘');
        const seen = await ev(`window.__frames.seen`);
        if (JSON.stringify(seen) !== JSON.stringify(['agent:' + agent2.id])) throw new Error(`从按下到获得键盘，每一帧的当前行都应只是该 Agent：${JSON.stringify(seen)}`);
      } finally {
        // Back to the first workspace's core terminal for the checks that follow, also after a failure.
        await ev(`__loom.app.settings.sidebarFollowOnPress = false`);
        await page.mouse.up().catch(() => {});
        await ev(`__loom.switchWorkspace(${JSON.stringify(ws1v.id)})`);
        await until(`__loom.app.wsId === ${JSON.stringify(ws1v.id)} && __loom.term.tabOfPane('terminal:' + ${JSON.stringify(term1.id)})`, '切回第一工作区');
        await selectTermTab(term1.id);
        await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '回到 core');
      }
    });

    // An Agent-row click that cannot land: an ended Agent whose terminal is
    // gone still has its row (the run summary outlives the terminal); the
    // click says so and the sidebar does not keep marking that row current.
    await check('sidebar.press.failedOpen', async () => {
      const ghost = { run: 'run-ghost', terminal: 'tghost', ws: ws1v.id, context: CTX1, profile: 'claude', engine: 'claude', title: 'Ghost', state: 'done', created: new Date(Date.now() + 60000).toISOString() };
      await ev(`(() => { const l = __loom.app.agentsByWs.get(${JSON.stringify(ws1v.id)}) || []; __loom.app.agentsByWs.set(${JSON.stringify(ws1v.id)}, [...l, ${JSON.stringify(ghost)}]); __loom.sidebar.render(); })()`);
      await ev(`__loom.app.settings.sidebarFollowOnPress = true`);
      try {
        const sel = '.agent-row[data-id="agent:tghost"]';
        await until(`!!document.querySelector(${JSON.stringify(sel)})`, '终端已不在的 Agent 行');
        const b = await page.locator(sel).first().boundingBox();
        await page.mouse.click(b.x + Math.min(60, b.width / 2), b.y + b.height / 2, { delay: 60 });
        await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('终端已经不在了'))`, '「终端已经不在了」提示');
        await sleep(200); // the sidebar's own redraw after the failure
        const r = await ev(`({ row: !!document.querySelector(${JSON.stringify(sel)}), sel: [...document.querySelectorAll('#sidebar .t-row[aria-selected="true"]')].map((x) => x.dataset.id) })`);
        if (!r.row) throw new Error('Agent 行应仍在');
        if (r.sel.includes('agent:tghost')) throw new Error(`打开失败后侧栏不应仍把该 Agent 当当前行：${JSON.stringify(r.sel)}`);
      } finally {
        await ev(`__loom.app.settings.sidebarFollowOnPress = false`);
        await ev(`(() => { __loom.app.agentsByWs.set(${JSON.stringify(ws1v.id)}, (__loom.app.agentsByWs.get(${JSON.stringify(ws1v.id)}) || []).filter((a) => a.run !== 'run-ghost')); __loom.sidebar.render(); })()`);
        await selectTermTab(term1.id);
        await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '回到 core');
      }
    });

    // ---------- N6：点击三段（性能诊断与 perf harness 共用 clicktiming.js） ----------
    // A click during 性能诊断's sample is split into input delay / processing /
    // presentation from the page's own marks, and from Event Timing where the
    // engine lists it; after the sample nothing is listening any more.
    await check('click.timing', async () => {
      const tab = await page.locator('.tab:has-text("second")').first().boundingBox();
      if (!tab) throw new Error('找不到 second 标签');
      // A 30 ms handler between the first capture and the last bubble listener.
      await ev(`(() => { window.__slow = (e) => { const t = performance.now(); while (performance.now() - t < 30); }; document.addEventListener('click', window.__slow, true); })()`);
      try {
        const sampling = ev(`(async () => (await import('/js/perfdiag.js')).sample({ ms: 1500 }))()`);
        await sleep(300);
        await page.mouse.click(tab.x + tab.width / 2, tab.y + tab.height / 2, { delay: 60 });
        const report = await sampling;
        const c = report.clicks;
        const listed = await ev(`PerformanceObserver.supportedEntryTypes.includes('event')`);
        console.log(`    ${engine}: Event Timing ${listed ? '支持' : '不支持'}；marks click ${JSON.stringify(c?.summary?.marks?.click)}`);
        if (!c || c.eventTiming.supported !== listed) throw new Error(`eventTiming.supported 应与 supportedEntryTypes 一致（${listed}）：${JSON.stringify(c?.eventTiming)}`);
        for (const type of ['pointerdown', 'pointerup', 'click']) {
          const m = c.summary.marks?.[type];
          if (!m?.n || !(m.inputDelay.p50 >= 0) || !(m.total.max >= m.inputDelay.p50)) throw new Error(`marks 缺少 ${type} 或数值不对：${JSON.stringify(m)}`);
        }
        if (!(c.summary.marks.click.processing.max >= 29)) throw new Error(`click 处理段应含 30 ms 的处理函数：${JSON.stringify(c.summary.marks.click.processing)}`);
        if (listed && !(c.summary['event-timing']?.click?.processing?.max >= 29)) throw new Error(`Event Timing 的 click 处理段应 ≥30 ms：${JSON.stringify(c.summary['event-timing'])}`);
        // Stopped: a later click adds nothing.
        const after = ev(`(async () => {
          const m = await import('/js/clicktiming.js');
          const stopped = m.start(); stopped.stop();
          const running = m.start();
          await new Promise((r) => setTimeout(r, 500));
          return { stopped: stopped.take().length, running: running.stop().records.length };
        })()`);
        await sleep(150);
        await page.mouse.click(tab.x + tab.width / 2, tab.y + tab.height / 2);
        const n = await after;
        if (n.stopped !== 0 || n.running < 3) throw new Error(`stop() 之后不应再记录，运行中的应记录这次点击：${JSON.stringify(n)}`);
      } finally {
        await ev(`document.removeEventListener('click', window.__slow, true)`).catch(() => {});
        await selectTermTab(term1.id);
        await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '回到 core');
      }
    });

    // ---------- 终端：输入、粘贴 ----------
    const pasteEvent = (text) => ev(`(() => {
      const ta = document.querySelector('.pane.focused .xterm-helper-textarea');
      if (!ta) return { ok: false, why: 'no textarea' };
      ta.focus();
      const dt = new DataTransfer();
      dt.setData('text/plain', ${JSON.stringify(text)});
      const e = new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt });
      if (!e.clipboardData || e.clipboardData.getData('text/plain') !== ${JSON.stringify(text)}) {
        Object.defineProperty(e, 'clipboardData', { value: dt });
      }
      const delivered = ta.dispatchEvent(e);
      return { ok: true, delivered, prevented: e.defaultPrevented };
    })()`);
    await check('terminal.type', async () => {
      const token = 'wk-type-' + Date.now();
      const promptsBefore = await promptCount(term1.id);
      await clickSel(`.pane[data-term="${term1.id}"] .xterm`);
      await until(`document.activeElement?.classList.contains('xterm-helper-textarea')`, '终端获得键盘焦点');
      await page.keyboard.type(`echo ${token}`);
      await key('Enter');
      // The PTY echoes the command's output on its own line. A wrapped input
      // line must not be mistaken for the output, so match the exact line.
      const outLine = (tok) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const b = p.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).trim() === ${JSON.stringify(tok)}) return true; return false; })()`;
      try {
        await until(outLine(token), '输入到达 PTY 并回显');
        await waitPrompt(term1.id, promptsBefore, '输入命令后的提示符');
      } catch (e) {
        const g = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const r = p.host.getBoundingClientRect(); return { cols: p.term.cols, rows: p.term.rows, w: r.width, h: r.height }; })()`);
        throw new Error(`${e.message}；终端 ${g.cols}×${g.rows}，宽度 ${g.w}px；缓冲区末尾：${JSON.stringify((await termText(term1.id)).slice(-200))}`);
      }
    });
    await check('terminal.paste', async () => {
      const token = 'wk-paste-' + Date.now();
      const promptsBefore = await promptCount(term1.id);
      const r = await pasteEvent(`echo ${token}`);
      if (!r.ok) throw new Error(r.why);
      // The pasted input may wrap; test the visible bytes without newlines,
      // then the executed command's exact output line.
      const hasBytes = (tok) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true); return s.replace(/\\s+/g, '').includes(${JSON.stringify(tok)}); })()`;
      const outLine = (tok) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const b = p.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).trim() === ${JSON.stringify(tok)}) return true; return false; })()`;
      try {
        await until(hasBytes(token), '粘贴文本到达终端');
        await key('Enter');
        await until(outLine(token), '粘贴命令被执行');
        await waitPrompt(term1.id, promptsBefore, '粘贴命令后的提示符');
      } catch (e) {
        throw new Error(`${e.message}；缓冲区末尾：${JSON.stringify((await termText(term1.id)).slice(-240))}`);
      }
    });
    // MAC-01 OSC 52 and MAC-02 ⌃V, with WebKit's own key events.
    await check('terminal.macclip', async () => {
      const inputLog = async (id) => (await api('GET', `/__mock/terminals/${id}/input-log`)).data;
      const msgs = (type) => ev(`window.__nativeMessages.filter((m) => m.type === ${JSON.stringify(type)}).map((m) => m.text ?? m.id)`);
      await clickSel(`.pane[data-term="${term1.id}"] .xterm`);
      await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(term1.id)}`, 'core 获得焦点');
      const text = 'wk-osc52-' + Date.now();
      await api('POST', `/__mock/terminals/${term1.id}/output`, { data: `\x1b]52;c;${Buffer.from(text).toString('base64')}\x07` });
      await until(`window.__nativeMessages.some((m) => m.type === 'clipboardWrite' && m.text === ${JSON.stringify(text)})`, 'OSC 52 → clipboardWrite');
      let b0 = (await inputLog(term1.id)).length;
      await key('Control+v');
      for (let i = 0; i < 100 && (await inputLog(term1.id)).length === b0; i++) await sleep(50);
      const plain = (await inputLog(term1.id)).slice(b0);
      if (plain !== '\x16') throw new Error(`普通 shell 的 ⌃V 应原样发 0x16：${JSON.stringify(plain)}`);
      if ((await msgs('clipboardImage')).length) throw new Error('普通 shell 的 ⌃V 不应询问壳');
      await page.keyboard.press('Backspace');
      await selectTermTab(agentTermId);
      await clickSel(`.pane[data-term="${agentTermId}"] .xterm`);
      await until(`document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(agentTermId)}`, 'Agent 终端获得焦点');
      b0 = (await inputLog(agentTermId)).length;
      // term_tm's Shift+Enter newline (ESC CR) shares the key handler and the
      // input path; it must wait behind the pending ⌃V like a typed key.
      await key('Control+v');
      await key('Shift+Enter');
      await page.keyboard.type('q');
      for (let i = 0; i < 100 && (await inputLog(agentTermId)).length < b0 + 4; i++) await sleep(50);
      const agentIn = (await inputLog(agentTermId)).slice(b0);
      if (agentIn !== '\x16\x1b\rq') throw new Error(`Agent 终端无图片时应依次 0x16、ESC CR、q：${JSON.stringify(agentIn)}`);
      if ((await msgs('clipboardImage')).length !== 1) throw new Error('Agent 终端的 ⌃V 应询问壳一次');
      await selectTermTab(term1.id);
      await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '回到 core');
    });
    await check('terminal.ime.enter', async () => {
      // The WKWebView ordering: marked candidate-confirm keydown (229),
      // compositionend, then the same Enter redispatched without the
      // composition marker. The committed text must reach the terminal once
      // and the redispatch must not run a line.
      const before = await promptCount(term1.id);
      await ev(`(() => {
        const p = __loom.term.paneOf(${JSON.stringify(term1.id)});
        p.term.focus();
        const ta = document.querySelector('.pane.focused .xterm-helper-textarea');
        ta.value = '';
        ta.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true, data: '' }));
        ta.value = 'nihao';
        ta.dispatchEvent(new CompositionEvent('compositionupdate', { bubbles: true, data: 'nihao' }));
        const confirm = new KeyboardEvent('keydown', { key: 'Process', code: 'Enter', bubbles: true, cancelable: true });
        Object.defineProperty(confirm, 'keyCode', { value: 229 }); Object.defineProperty(confirm, 'which', { value: 229 });
        Object.defineProperty(confirm, 'isComposing', { value: true });
        ta.dispatchEvent(confirm);
        // xterm records the preedit end on the next task; end the composition
        // after it, like a real IME does.
        window.__imeFinish = () => {
          ta.value = '你好';
          ta.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '你好' }));
          const again = new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', bubbles: true, cancelable: true });
          Object.defineProperty(again, 'keyCode', { value: 13 }); Object.defineProperty(again, 'which', { value: 13 });
          ta.dispatchEvent(again);
          window.__imeRedispatchPrevented = again.defaultPrevented;
        };
        return true;
      })()`);
      await sleep(60);
      await ev(`window.__imeFinish()`);
      await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s.includes('你好'); })()`, '组字结果进入终端');
      if (!(await ev(`window.__imeRedispatchPrevented`))) throw new Error('WebKit 重派的回车没有被输入法保护');
      await sleep(150);
      const promptsNow = await promptCount(term1.id);
      if (promptsNow !== before) throw new Error(`候选回车执行了一行（prompt ${before} → ${promptsNow}）；缓冲区末尾：${JSON.stringify((await termText(term1.id)).slice(-220))}`);

      // Deterministic load regression: compositionend, 300 ms of blocked main
      // thread, then the redispatch keydown. A timer or animation-frame
      // expiry would lose the carry here; the event-sequence carry must not.
      const promptsBlocked = await promptCount(term1.id);
      await ev(`(() => {
        const p = __loom.term.paneOf(${JSON.stringify(term1.id)});
        p.term.focus();
        const ta = document.querySelector('.pane.focused .xterm-helper-textarea');
        ta.value = '';
        ta.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true, data: '' }));
        ta.value = 'zaici';
        ta.dispatchEvent(new CompositionEvent('compositionupdate', { bubbles: true, data: 'zaici' }));
        const confirm = new KeyboardEvent('keydown', { key: 'Process', code: 'Enter', bubbles: true, cancelable: true });
        Object.defineProperty(confirm, 'keyCode', { value: 229 }); Object.defineProperty(confirm, 'which', { value: 229 });
        Object.defineProperty(confirm, 'isComposing', { value: true });
        ta.dispatchEvent(confirm);
        window.__imeCommitThenRedispatch = () => {
          ta.value = '再次';
          ta.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '再次' }));
          const until = Date.now() + 300;
          while (Date.now() < until) { /* block the main thread */ }
          const again = new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', bubbles: true, cancelable: true });
          Object.defineProperty(again, 'keyCode', { value: 13 }); Object.defineProperty(again, 'which', { value: 13 });
          ta.dispatchEvent(again);
          window.__imeBlockedPrevented = again.defaultPrevented;
        };
      })()`);
      await sleep(60);
      await ev(`window.__imeCommitThenRedispatch()`);
      await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s.includes('再次'); })()`, '阻塞后的组字结果进入终端');
      if (!(await ev(`window.__imeBlockedPrevented`))) throw new Error('阻塞 300ms 后的重派回车没有被输入法保护');
      await sleep(200);
      if ((await promptCount(term1.id)) !== promptsBlocked) throw new Error(`主线程阻塞 300ms 后候选回车执行了一行（prompt ${promptsBlocked} → ${await promptCount(term1.id)}）`);
      // The committed text is still on the shell's input line; clear it (the
      // user's later typing starts from a clean prompt), then prove that a
      // deliberate Enter still executes.
      await clickSel(`.pane[data-term="${term1.id}"] .xterm`);
      await key('Control+c');
      await waitPrompt(term1.id, promptsBlocked, '清空组字行后的提示符');
      const token = 'wk-after-ime-' + Date.now();
      await page.keyboard.type(`echo ${token}`);
      await key('Enter');
      await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(term1.id)}); const b = p.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).trim() === ${JSON.stringify(token)}) return true; return false; })()`, '用户之后的显式回车执行');
    });

    // ---------- 输入法：Agent 消息框里候选回车不发送 ----------
    await check('composer.ime.enter', async () => {
      await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTermId)})`);
      await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(agentTermId)}`, 'Agent 终端可见');
      await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(agentTermId)}, true, { focus: true }))`);
      await until(`!!document.querySelector('.dq-input') && document.activeElement === document.querySelector('.dq-input')`, 'Agent 消息框打开并聚焦');
      const before = await ev(`window.__requests.length`);
      const r = await ev(`(() => {
        const ta = document.querySelector('.dq-input');
        ta.value = ''; ta.focus();
        ta.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true, data: '' }));
        ta.value = '中文';
        ta.dispatchEvent(new CompositionEvent('compositionupdate', { bubbles: true, data: '中文' }));
        const confirm = new KeyboardEvent('keydown', { key: 'Process', code: 'Enter', bubbles: true, cancelable: true });
        Object.defineProperty(confirm, 'keyCode', { value: 229 }); Object.defineProperty(confirm, 'which', { value: 229 });
        Object.defineProperty(confirm, 'isComposing', { value: true });
        ta.dispatchEvent(confirm);
        ta.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '中文' }));
        const enter = new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', bubbles: true, cancelable: true });
        Object.defineProperty(enter, 'keyCode', { value: 13 }); Object.defineProperty(enter, 'which', { value: 13 });
        const delivered = ta.dispatchEvent(enter);
        return { value: ta.value, delivered, prevented: enter.defaultPrevented };
      })()`);
      if (r.value !== '中文') throw new Error(`组字文本被改动：${JSON.stringify(r.value)}`);
      if (!r.prevented) throw new Error('候选回车没有被输入法保护（defaultPrevented=false）');
      await sleep(200);
      const after = await ev(`window.__requests.length`);
      if (after !== before) throw new Error(`候选回车触发了发送（请求 ${before} → ${after}）`);
      // The deliberate Enter after the rAF carry-expiry must still send.
      await key('Enter');
      await until(`window.__requests.some((x) => x.url.includes('/queue') && String(x.body || '').includes('中文'))`, '显式回车把消息发给 Agent');
      // Evidence for the composer layout and the last-sent summary on this
      // engine (the run-e2e --webkit comparison keeps both screenshots).
      await page.screenshot({ path: path.join(shotDir, 'composer-sent.png') });
      await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(agentTermId)}, false))`);
    });

    // ---------- 分屏拖拽 ----------
    await check('split.drag', async () => {
      await clickSel(`.tab:has-text("core")`);
      await ev(`__loom.term.focusTerminal(${JSON.stringify(term1.id)})`);
      await clickSel(`.tabbar [aria-label="窗格布局"]`);
      await clickSel(`.menu [role=menuitem]:has-text("向右拆分")`);
      await until(`!!document.querySelector('.term-tabview:not([hidden]) .split.h .pane-divider[role="separator"]')`, '出现可拖拽分屏');
      const divider = '.term-tabview:not([hidden]) .split.h .pane-divider[role="separator"]';
      const box = await page.locator(divider).first().boundingBox();
      if (!box) throw new Error('找不到分屏拖拽条');
      const before = await ev(`+document.querySelector(${JSON.stringify(divider)}).getAttribute('aria-valuenow')`);
      const x = box.x + box.width / 2, y = box.y + Math.min(box.height / 2, 120);
      await page.mouse.move(x, y);
      await page.mouse.down();
      await page.mouse.move(x + 140, y, { steps: 12 });
      await page.mouse.up();
      await until(`+document.querySelector(${JSON.stringify(divider)}).getAttribute('aria-valuenow') !== ${before}`, '拖拽改变分屏比例');
      const now = await ev(`+document.querySelector(${JSON.stringify(divider)}).getAttribute('aria-valuenow')`);
      if (!(now > before)) throw new Error(`比例没有向拖动方向变化：${before} → ${now}`);
    });

    // ---------- 右键菜单 ----------
    await check('menu.context', async () => {
      const p = page.locator(`.pane[data-term="${term1.id}"] .xterm`).first();
      const box = await p.boundingBox();
      if (!box) throw new Error('找不到终端');
      await page.mouse.click(box.x + Math.min(box.width / 2, 180), box.y + Math.min(box.height / 2, 120), { button: 'right' });
      await until(`!!document.querySelector('.menu')`, '右键菜单出现');
      const text = await ev(`document.querySelector('.menu').textContent`);
      for (const item of ['复制全部输出', '向右拆分', '关闭终端']) {
        if (!text.includes(item)) throw new Error(`右键菜单缺少「${item}」：${text.slice(0, 160)}`);
      }
      const mbox = await ev(`(() => { const r = document.querySelector('.menu').getBoundingClientRect(); return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, iw: innerWidth, ih: innerHeight }; })()`);
      if (mbox.left < -1 || mbox.top < -1 || mbox.right > mbox.iw + 1 || mbox.bottom > mbox.ih + 1) {
        throw new Error(`右键菜单超出视口：${JSON.stringify(mbox)}`);
      }
      // The menu item itself must work, not just render.
      const panesBefore = await ev(`document.querySelectorAll('.split.h .pane').length`);
      await clickSel(`.menu [role=menuitem]:has-text("向右拆分")`);
      await until(`document.querySelectorAll('.split.h .pane').length > ${panesBefore}`, '菜单里的「向右拆分」生效');
    });

    // ---------- 复制摘要 (FT17-01): the real clipboard accepts the write ----------
    // WebKit rejects writeText outside the click's gesture; the preview's
    // 复制 must write inside its own click. The page's own writeText runs; the
    // wrapper only records how it settled.
    await check('summary.copy', async () => {
      const run = agent.agent?.run;
      if (!run) throw new Error('Agent 终端没有 run');
      await ev(`(() => { const c = navigator.clipboard, w = c.writeText.bind(c); window.__copy = null;
        c.writeText = (s) => w(s).then(() => { window.__copy = { ok: true, text: s }; }, (e) => { window.__copy = { ok: false, error: e.name + ': ' + e.message }; throw e; }); })()`);
      await ev(`__loom.agents.openDrawer(${JSON.stringify(run)})`);
      const pane = `.agent-session-pane[data-run="${run}"]`;
      await until(`!!document.querySelector('${pane} .asp-actions')`, '会话信息标签');
      // The agent drawer rebuilds its whole body on every event (agents.js),
      // so under the mock's steady event stream the button node is replaced
      // faster than a Playwright actionability click can land. Click the
      // current node in-page (idempotent: stop once the summary dialog opens)
      // — still the real handler, and the summary/clipboard asserts below are
      // unchanged.
      await until(`(() => {
        if (document.querySelector('.dialog textarea.ws-summary')) return true;
        document.querySelector('${pane} .asp-actions button[title*="工作摘要"]')?.click();
        return false;
      })()`, '复制摘要按钮可点');
      await until(`!!document.querySelector('.dialog textarea.ws-summary')`, '可编辑预览');
      await page.locator('.dialog textarea.ws-summary').first().click();
      await key('End');
      await page.keyboard.type(' 手改');
      await clickSel(`.dialog footer .btn:has-text("复制")`);
      await until(`window.__copy`, '剪贴板写入结束');
      const r = await ev(`window.__copy`);
      if (!r.ok) throw new Error(`剪贴板拒绝写入：${r.error}`);
      if (!r.text.startsWith('# ') || !r.text.includes('手改')) throw new Error(`复制的不是预览里编辑后的文本：${r.text.slice(0, 120)}`);
      await until(`!document.querySelector('.dialog textarea.ws-summary')`, '复制后关闭');
    }).finally(async () => {
      // A failed check must not leave the dialog over the next checks.
      if (await ev(`!!document.querySelector('.dialog textarea.ws-summary')`)) await key('Escape');
      await ev(`__loom.agents.closeDrawer()`);
    });

    // ---------- ⌘K ----------
    await check('shortcut.commandK', async () => {
      if (!(await ev(`__loom.isMac`))) throw new Error('页面没有按 Mac 平台运行');
      // The shortcut must win while the terminal (an xterm textarea) has
      // focus: that is where the user actually presses it.
      await selectTermTab(term1.id);
      await clickSel(`.pane[data-term="${term1.id}"] .xterm`);
      await until(`document.activeElement?.classList.contains('xterm-helper-textarea')`, '终端持有焦点');
      await key('Meta+KeyK');
      await until(`!!document.querySelector('.palette')`, '⌘K 打开上下文面板');
      const options = await ev(`[...document.querySelectorAll('.palette [role=option]')].map((e) => e.textContent)`);
      if (!options.some((t) => /svc-api|svc-web/.test(t))) throw new Error('上下文面板没有列出仓库：' + options.slice(0, 5));
      // Keyboard selection through the palette must switch context.
      await page.keyboard.type('tools');
      await until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => /tools/.test(e.textContent))`, '筛选出 tools');
      await clickSel(`.palette [role=option]:has-text("tools")`);
      await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.tools)}`, '选到 tools 上下文');
      await key('Meta+KeyK');
      await until(`!!document.querySelector('.palette')`, '再次打开 ⌘K');
      await page.keyboard.type('svc-api');
      await until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => /svc-api/.test(e.textContent))`, '筛选出 svc-api');
      await clickSel(`.palette [role=option]:has-text("svc-api")`);
      await until(`__loom.app.ui.ctx === ${JSON.stringify(CTX1)}`, '切回 svc-api 上下文');
      await until(`!document.querySelector('.palette')`, '选择后面板关闭');
    });

    await check('palette.pinyinCommon', async () => {
      const titles = [
        ['部署日志', 'bsrz', 'bushurizhi'],
        ['回滚', 'hg', 'huigun'],
        ['堡垒', 'bl', 'baolei'],
      ];
      await ev(`import('/js/commands.js').then(({ register }) => {
        ${JSON.stringify(titles.map(([title]) => title))}.forEach((title, i) =>
          register('pinyinCommon' + i, { title, category: '测试', run: () => {} }));
      })`);
      await ev(`window.loom.command('commandPalette')`);
      try {
        for (const [title, ...queries] of titles) for (const q of queries) {
          await page.locator('.palette input').fill('>' + q);
          await until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes(${JSON.stringify(title)}))`, `「>${q}」找到「${title}」`);
        }
      } finally { await key('Escape'); }
      await until(`!document.querySelector('.palette')`, '命令面板关闭');
    });

    // ---------- ⇧⌘M：Agent 多行输入框（EX1-07） ----------
    await check('shortcut.agentComposer', async () => {
      const pane = `__loom.term.paneOf(${JSON.stringify(agentTermId)})`;
      await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTermId)})`);
      await until(`document.activeElement === ${pane}?.term.textarea`, 'Agent 终端持有焦点');
      await key('Meta+Shift+KeyM');
      await until(`document.activeElement === ${pane}.el.querySelector('.dq-input')`, '⇧⌘M 打开并聚焦多行输入框');
      await key('Meta+Shift+KeyM');
      await until(`!${pane}.el.querySelector('.dq-input')`, '输入框里再按 ⇧⌘M 收起');
    });

    // ---------- ⇧⌘U：链接提示（EX1-08） ----------
    await check('shortcut.linkHints', async () => {
      const pane = `__loom.term.paneOf(${JSON.stringify(term1.id)})`;
      await selectTermTab(term1.id);
      await api('POST', `/api/terminals/${term1.id}/input`, { data: 'links\r' });
      await until(`(() => { const p = ${pane}, b = p.term.buffer.active; for (let i = b.viewportY; i < b.viewportY + p.term.rows; i++) if (b.getLine(i)?.translateToString(true).startsWith('PATH ')) return true; return false; })()`, '链接样例输出在可见区域');
      await ev(`__loom.term.focusTerminal(${JSON.stringify(term1.id)})`);
      await until(`document.activeElement === ${pane}.term.textarea`, '终端持有焦点');
      const sent = await ev(`window.__requests.filter((r) => r.url.includes('/input')).length`);
      await key('Meta+Shift+KeyU');
      await until(`document.activeElement?.classList.contains('term-hints') && ${pane}.el.querySelectorAll('.xterm-decoration.term-hint').length > 0`, '⇧⌘U 画出字母并接管键盘');
      const label = await ev(`[...${pane}.el.querySelectorAll('.xterm-decoration.term-hint')].find((el) => el.title === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F')?.dataset.hint`);
      if (!label) throw new Error('裸 URL 没有字母');
      await shot('link-hints');
      await key(label);
      await until(`document.querySelector('.menu .mh.url')?.textContent === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F'`, '按字母打开与单击相同的链接菜单');
      if (await ev(`!!${pane}.el.querySelector('.term-hints')`)) throw new Error('动作后提示没有退出');
      await key('Escape');
      if ((await ev(`window.__requests.filter((r) => r.url.includes('/input')).length`)) !== sent) throw new Error('提示按键进了 PTY');
    });

    // ---------- 设置面板 ----------
    await check('settings.panel', async () => {
      // Also from terminal focus, like ⌘K.
      await key('Meta+Comma');
      await until(`!!document.querySelector('#settings:not([hidden])') && !!document.querySelector('.settings-tab')`, '设置面板打开');
      await until(`document.getElementById('main')?.classList.contains('settings-active') && document.querySelector('#settings').offsetWidth > 200`, '设置页占满主区域');
      await page.locator('.settings-tab[data-cat="notify"]').waitFor({ state: 'visible', timeout: 5000 });
      const cats = await ev(`[...document.querySelectorAll('.settings-tab')].map((e) => e.textContent)`);
      if (!cats.some((t) => t.includes('终端'))) throw new Error('设置没有终端分类：' + cats.join(','));
      await clickSel(`.settings-tab[data-cat="notify"]`);
      await until(`document.querySelector('.settings-panel:not([hidden])')?.textContent.includes('通知')`, '切到通知分类');
      // This fixture is a native shell whose `window.loom.shell` lacks
      // `agent.notify`, i.e. an old Argo (N-7): the category must ask for an
      // upgrade and never post notifications itself.
      const notice = await ev(`document.querySelector('.settings-panel:not([hidden])')?.textContent || ''`);
      if (!notice.includes('升级到新版本才能收到 Agent 通知')) throw new Error('旧壳应提示升级：' + notice.slice(0, 200));
      if (await ev(`!!document.querySelector('#settings-panel-notify .switch')`)) throw new Error('旧壳不应显示通知开关');
      await clickSel('.settings-back');
      await until(`document.querySelector('#settings').hidden`, '返回工作区');
    });

    // UD-11: 设置 › 网络 › 网关 renders and unbans inline on both engines.
    await check('settings.gateway', async () => {
      await key('Meta+Comma');
      await until(`!!document.querySelector('#settings:not([hidden])') && !!document.querySelector('.settings-tab[data-cat="network"]')`, '设置面板打开');
      await clickSel(`.settings-tab[data-cat="network"]`);
      const row = `document.querySelector('.settings-panel:not([hidden]) .gw-ref[data-address="192.0.2.10"]')`;
      await until(`${row}?.textContent.includes('已封禁')`, '网关列表显示被封禁的来源');
      const text = await ev(`${row}.textContent`);
      if (!text.includes('TLS 握手失败 17') || !text.includes('最后')) throw new Error('来源行缺原因次数或最后时间：' + text);
      const note = await ev(`document.querySelector('.settings-panel:not([hidden]) .gw-group')?.textContent || ''`);
      if (!note.includes('网关对内网开放，没有凭据的连接都会被拒绝')) throw new Error('缺少网关说明：' + note.slice(0, 200));
      // UD-08: the Mac's drops under it, newest first, one compact row each.
      const drops = await ev(`[...document.querySelectorAll('.settings-panel:not([hidden]) .gw-drop')].map((li) => li.textContent)`);
      if (drops.length !== 2 || !drops[0].includes('网络切换') || !drops[0].includes('断开 4 秒') || !drops[0].includes('本地：探活无响应')
        || !drops[1].includes('Mac 睡眠') || !drops[1].includes('断开 30 分 3 秒') || !drops[1].includes('远程：心跳超时')) throw new Error('断线记录：' + JSON.stringify(drops));
      await page.locator('.gw-ref[data-address="192.0.2.10"] button').scrollIntoViewIfNeeded();
      // A new toast, not a count: an older one (⌘C 已复制摘要) may expire meanwhile.
      await ev(`window.__toastsBefore = new Set(document.querySelectorAll('.toasts .toast'))`);
      await clickSel(`.gw-ref[data-address="192.0.2.10"] button`);
      await until(`document.querySelector('.settings-panel:not([hidden]) .gw-status')?.textContent.includes('已解除 192.0.2.10 的封禁') && ${row}?.querySelector('.gw-ref-state')?.textContent === '未封禁'`, '行内显示已解除');
      if (await ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => !window.__toastsBefore.has(t))`)) throw new Error('解封不应弹 toast');
      // BG380-01: an unreadable log is said above the (now empty) list.
      await api('POST', '/__mock/gateway/disconnects', { unreadable: 'Mac 断线记录无法读取：权限不足', notSaved: true });
      await clickSel(`.settings-panel:not([hidden]) .gw-group .net-actions button`);
      await until(`document.querySelector('.settings-panel:not([hidden]) .gw-drops-unreadable')?.textContent === '断线记录读不了，新的断线不会保存（只留到 Argo 重启）：Mac 断线记录无法读取：权限不足'`, '页面写明断线记录读不了');
      await api('POST', '/__mock/gateway/disconnects', null);
      await clickSel('.settings-back');
      await until(`document.querySelector('#settings').hidden`, '返回工作区');
    });

    // ---------- ⌘⇧N：再开一个上次的 CLI（FT43-01） ----------
    await check('addmenu.again', async () => {
      // Cold first open: hold the catalog response. The first frame only has
      // the loading row; when the catalog arrives and inserts 「再开一个」 the
      // focus must move there (both engines). This is the real cold path — the
      // catalog is neither prewarmed nor hidden behind an always-cached page.
      await ev(`(async () => {
        const { forgetProfiles } = await import('/js/profiles-cache.js');
        forgetProfiles(__loom.activeHostID());
        localStorage.removeItem('loom.agent.profiles.' + __loom.app.pageHostName);
        localStorage.removeItem('loom.agent.profiles.wk-fixture');
        __loom.app.profiles = [];
        const real = window.fetch;
        window.__realFetchForMenu = real;
        let hold = true;
        window.__releaseAddCatalog = null;
        window.fetch = (u, o) => {
          if (hold && String(u).includes('/api/agents/profiles') && (!o || !o.method || o.method === 'GET')) {
            return real(u, o).then((r) => new Promise((resolve) => { window.__releaseAddCatalog = () => { hold = false; resolve(r); }; }));
          }
          return real(u, o);
        };
        localStorage.setItem('loom.agent.recent.' + __loom.activeHostID(), JSON.stringify(['codex', 'claude']));
      })()`);
      await key('Meta+Shift+N');
      await until(`!!document.querySelector('.menu [aria-disabled]')?.textContent.includes('正在读取 Agent 列表')`, '冷开 ⌘⇧N 首帧是加载行');
      await until(`typeof window.__releaseAddCatalog === 'function'`, 'catalog 响应已在闸门上等待');
      await ev(`window.__releaseAddCatalog()`);
      await until(`document.activeElement?.dataset?.itemLabel === '再开一个 Codex'`, '冷开 catalog 到达后焦点落到「再开一个 Codex」');
      await key('Escape');
      await until(`!document.querySelector('.menu')`, '关闭冷开菜单');
      // Steady state: the catalog is now cached; ⌘⇧N opening on 「再开一个」
      // from the cached menu is the stable contract e2e-add-menu also drives.
      await ev(`(async () => {
        const { refreshProfiles } = await import('/js/profiles-cache.js');
        await refreshProfiles();
        window.__agentPosts = [];
        window.fetch = (u, o) => { if (String(u).endsWith('/api/agents') && o?.method === 'POST') window.__agentPosts.push(JSON.parse(o.body).profile); return window.__realFetchForMenu(u, o); };
      })()`);
      await key('Meta+Shift+N');
      await until(`document.activeElement?.dataset?.itemLabel === '再开一个 Codex'`, '焦点在「再开一个 Codex」');
      await key('Enter');
      await until(`!document.querySelector('.menu') && window.__agentPosts.length === 1`, 'Enter 启动一个 Agent');
      const started = await ev(`window.__agentPosts[0]`);
      if (started !== 'codex') throw new Error('启动的不是上次的 CLI：' + started);
    });
    // ---------- ＋ 菜单启动权限（FT8-03） ----------
    await check('plus.permission.levels', async () => {
      const row = `[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.includes('启动权限'))`;
      const radio = (label) => `[...document.querySelectorAll('.menu [role=menuitemradio]')].find((b) => b.textContent.startsWith(${JSON.stringify(label)}))`;
      await clickSel('.tab-new');
      await until(`${row}?.querySelector('.sub')?.textContent === '完全自主 · 不逐条确认'`, '＋ 菜单写明完全自主');
      await clickSel(`.menu [role=menuitem]:has-text("启动权限")`);
      await until(`!!${radio('只读')}`, '点开列出四档');
      await clickSel(`.menu [role=menuitemradio]:has-text("只读")`);
      await until(`${row}?.querySelector('.sub')?.textContent === '只读 · 不能改文件' && !${radio('只读')}`, '选中后收起并显示当前档');
      await page.keyboard.press('Escape');
      await until(`!document.querySelector('.menu')`, 'Esc 关闭菜单');
    });

    // ---------- 浏览器标签（mock host） ----------
    await check('browser.tabs.catalog', async () => {
      await clickSel('.tab-new');
      await until(`!!document.querySelector('.menu')`, '＋ 菜单');
      await clickSel(`.menu [role=menuitem]:has-text("浏览器")`);
      await until(`!!document.querySelector('.bw-pane')`, '浏览器窗格');
      await until(`document.querySelectorAll('.bw-tab').length === 2`, '目录里的两个标签');
    });
    await check('browser.tab.activate', async () => {
      await clickSel(`.bw-tab[data-tab="t2"] .label`);
      await until(`document.querySelector('.bw-tab[data-tab="t2"]')?.getAttribute('aria-selected') === 'true'`, '第二个标签被选中');
      await until(`window.__nativeMessages.some((m) => m.type === 'browser' && m.op === 'activate' && m.tab === 't2')`, '向宿主发送 activate');
    });
    await check('browser.tab.close', async () => {
      await clickSel(`.bw-tab[data-tab="t1"] .close`);
      await until(`window.__nativeMessages.some((m) => m.type === 'browser' && m.op === 'close' && m.tab === 't1')`, '向宿主发送 close');
      await until(`document.querySelectorAll('.bw-tab').length === 1`, '目录删掉标签');
    });
    await check('browser.tab.open', async () => {
      await clickSel('.bw-new');
      await until(`document.activeElement?.classList.contains('bw-addr')`, '新标签页聚焦地址栏');
      const addr = page.locator('.bw-addr');
      await addr.click();
      await sleep(80);
      await addr.fill('');
      await page.keyboard.type('https://wk.test/new');
      await until(`document.querySelector('.bw-addr').value === 'https://wk.test/new'`, '地址栏收全输入');
      await key('Enter');
      try {
        await until(`window.__nativeMessages.some((m) => m.type === 'browser' && m.op === 'open' && String(m.url).includes('wk.test/new'))`, '向宿主发送 open');
      } catch (e) {
        const detail = await ev(`({ msgs: window.__nativeMessages.filter((m) => m.type === 'browser').slice(-6), addr: document.querySelector('.bw-addr')?.value, tabs: document.querySelectorAll('.bw-tab').length })`);
        throw new Error(`${e.message}；${JSON.stringify(detail)}`);
      }
      await until(`document.querySelectorAll('.bw-tab').length === 2`, '宿主目录出现新标签');
    });

    // ---------- 悬停：没有变化的重绘不能换掉指针下的元素 ----------
    // Sidebar, tab strip, status bar and browser tabs are rebuilt on every Agent
    // event. WebKit drops :hover on a replaced element until its next fake mouse
    // move, so a hovered row/tab blinked several times a second (U139). The
    // frames in which the element under a resting pointer has no :hover must be
    // zero, and the element must be the same one.
    await check('hover.stable', async () => {
      const targets = [['侧栏工作区行', '#sidebar .t-row.ws-row'], ['侧栏 Agent 行', '#sidebar .agent-row'], ['终端标签', '.tabbar .tab[aria-selected="true"]'],
        ['浏览器标签', '.bw-pane .bw-tab'], ['状态栏', '#statusbar [data-key="context"]']];
      for (const [name, sel] of targets) {
        const box = await page.locator(sel).first().boundingBox();
        if (!box) throw new Error(`找不到「${name}」(${sel})`);
        const x = Math.round(box.x + Math.min(box.width / 2, 60)), y = Math.round(box.y + box.height / 2);
        await page.mouse.move(x - 3, y); await page.mouse.move(x, y);
        await sleep(150);
        if (!(await ev(`document.elementFromPoint(${x}, ${y})?.matches(':hover') === true`))) {
          throw new Error(`指针放到「${name}」(${x},${y})上，指针下的元素没有 :hover：${await ev(`document.elementFromPoint(${x}, ${y})?.outerHTML.slice(0, 120)`)}`);
        }
        await ev(`(() => {
          const s = window.__hover = { frames: 0, replaced: 0, noHover: 0, on: true };
          let prev = null;
          const loop = () => {
            if (!s.on) return;
            const el = document.elementFromPoint(${x}, ${y});
            s.frames++;
            if (el !== prev) { if (prev) s.replaced++; prev = el; }
            if (!(el && el.matches(':hover'))) s.noHover++;
            requestAnimationFrame(loop);
          };
          requestAnimationFrame(loop);
        })()`);
        for (let i = 0; i < 14; i++) {
          await ev(`__loom.bus.emit('agents'); __loom.bus.emit('terminals-changed')`);
          await sleep(110);
        }
        await sleep(600);
        const r = await ev(`(() => { window.__hover.on = false; return { ...window.__hover }; })()`);
        if (r.replaced || r.noHover) throw new Error(`「${name}」在 14 次事件中被换掉 ${r.replaced} 次，${r.noHover}/${r.frames} 帧没有 :hover`);
      }
    });

    // ---------- 浏览器面板自己的界面字号 ----------
    // U139 「浏览器字体太大」: the pane's own chrome (tabs, address bar, buttons,
    // banners) is drawn at the compact pane-header scale: no text larger than the
    // terminal tab strip's, the monospace address bar smaller than the labels.
    await check('browser.chrome.type', async () => {
      const r = await ev(`(() => {
        const size = (el) => parseFloat(getComputedStyle(el).fontSize);
        const tab = document.querySelector('.tabbar .tab[aria-selected="true"] .label') || document.querySelector('.tabbar .tab .label');
        const pane = document.querySelector('.bw-pane');
        const view = pane.querySelector('.bw-view');
        const texts = [];
        for (const el of pane.querySelectorAll('*')) {
          if (view?.contains(el)) continue;
          const own = [...el.childNodes].some((n) => n.nodeType === 3 && n.textContent.trim());
          const field = el.matches('input') && (el.value || el.placeholder);
          const box = el.getBoundingClientRect();
          if ((own || field) && box.width && box.height) texts.push({ el: el.tagName.toLowerCase() + '.' + [...el.classList].join('.'), size: size(el) });
        }
        return { ref: size(tab), addr: size(pane.querySelector('.bw-addr')), texts };
      })()`);
      if (!r.texts.length) throw new Error('浏览器面板里没有量到任何文字');
      const big = r.texts.filter((t) => t.size > r.ref);
      if (big.length) throw new Error(`比终端标签条的 ${r.ref}px 更大的文字：${JSON.stringify(big)}`);
      if (!(r.addr <= 11.5)) throw new Error(`地址栏字号 ${r.addr}px，应不大于 11.5px`);
    });

    // ---------- resize 后布局铺满 ----------
    await check('resize.fill', async () => {
      await selectTermTab(term1.id);
      await clickSel(`.pane[data-term="${term1.id}"] .xterm`);
      await until(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(term1.id)}`, '回到终端');
      if (await ev('devicePixelRatio') !== 2) throw new Error('没有按 Retina（DPR=2）运行');
      const geom = () => ev(`(() => {
        const app = document.getElementById('app').getBoundingClientRect();
        const main = document.getElementById('main').getBoundingClientRect();
        const term = document.querySelector('.pane.focused .xterm-host')?.getBoundingClientRect();
        const de = document.documentElement;
        return { iw: innerWidth, ih: innerHeight, appW: app.width, appH: app.height, mainW: main.width, mainH: main.height,
          termW: term?.width || 0, termH: term?.height || 0, scrollW: de.scrollWidth, bodyW: document.body.scrollWidth };
      })()`);
      let last;
      for (const [w, h] of [[1000, 700], [1600, 1000], [900, 640]]) {
        await page.setViewportSize({ width: w, height: h });
        await until(`innerWidth === ${w} && innerHeight === ${h}`, `视口 ${w}×${h}`);
        await sleep(250);
        // A toast can briefly be wider than the viewport; wait for the layout
        // to settle, then hold the engine to the settled numbers. A persistent
        // overflow is still a failure.
        let g = await geom();
        for (let i = 0; i < 20 && (g.scrollW > w + 1 || g.bodyW > w + 1); i++) { await sleep(100); g = await geom(); }
        last = g;
        if (Math.abs(g.appW - w) > 1 || Math.abs(g.appH - h) > 1) throw new Error(`${w}×${h}: #app ${g.appW}×${g.appH} 没有铺满`);
        if (Math.abs(g.mainW - w) > 1) throw new Error(`${w}×${h}: #main 宽 ${g.mainW}，视口 ${w}`);
        if (g.scrollW > w + 1 || g.bodyW > w + 1) {
          const over = await ev(`(() => { const out = []; for (const el of document.querySelectorAll('body *')) { const r = el.getBoundingClientRect(); if (r.width > 0 && r.right > innerWidth + 1) out.push({ tag: el.tagName, cls: String(el.className || '').slice(0, 70), right: Math.round(r.right), w: Math.round(r.width) }); } return out.sort((a, b) => b.right - a.right).slice(0, 12); })()`);
          throw new Error(`${w}×${h}: 出现横向溢出 ${g.scrollW}/${g.bodyW}；越界元素：${JSON.stringify(over)}`);
        }
        if (!(g.termW > 100 && g.termH > 100)) throw new Error(`${w}×${h}: 终端没有尺寸 ${g.termW}×${g.termH}`);
      }
      // Enlarged from 1000 to 1600, the terminal must actually grow, not just
      // keep a stale frame ("放大也没全屏").
      if (!(last.termW > 0)) throw new Error('终端宽度为 0');
      await page.setViewportSize({ width: 1600, height: 1000 });
      await sleep(300);
      const big = await geom();
      await page.setViewportSize({ width: 1000, height: 700 });
      await sleep(300);
      const small = await geom();
      if (!(big.termW > small.termW * 1.4)) throw new Error(`终端宽度没有随窗口放大：${small.termW} → ${big.termW}`);
    });

    // The Mac shell overlays the native page at the reported browserFrame
    // rect. Enlarging the window must move that rect with the DOM view, or the
    // page stays at the old size inside a bigger window ("放大也没全屏").
    await check('browser.frame.resize', async () => {
      // Browser sessions now name their top-level tabs after the page. The
      // one-page inner strip is hidden, so select the bound pane itself.
      await ev(`(() => {
        const pane = [...__loom.browser._debug.panes.values()].find((p) => p.native && p.cur());
        if (!pane) throw new Error('没有绑定网页的原生浏览器夹具');
        __loom.term.revealPane(pane.key, { focus: true });
      })()`);
      await until(`!!document.querySelector('.pane.focused.bw-pane')`, '浏览器窗格可见');
      await until(`!!__loom.term.focusedPane()?.cur()?.url`, '窗格绑定一个网页标签');
      const frame = () => ev(`window.__nativeMessages.filter((m) => m.type === 'browserFrame').at(-1)`);
      await until(`(() => { const f = window.__nativeMessages.filter((m) => m.type === 'browserFrame').at(-1); return !!f && f.visible && f.rect.width > 100; })()`, '原生页 frame 可见');
      const small = await frame();
      await page.setViewportSize({ width: 1700, height: 1050 });
      await sleep(350);
      const big = await until(`(() => { const a = window.__nativeMessages.filter((m) => m.type === 'browserFrame'); const f = a.at(-1); return f && f.visible && f.rect.width > ${Math.round(small.rect.width) + 100} && f; })()`, '放大后原生页 frame 跟随');
      const view = await ev(`(() => { const r = document.querySelector('.pane.focused.bw-pane .bw-view').getBoundingClientRect(); return { x: r.x, y: r.y, width: r.width, height: r.height }; })()`);
      for (const k of ['x', 'y', 'width', 'height']) {
        if (Math.abs(big.rect[k] - view[k]) > 2) throw new Error(`原生页 frame ${k}=${big.rect[k]} 与 DOM ${k}=${view[k]} 不一致`);
      }
      if (!(big.rect.width - small.rect.width > 100)) throw new Error(`frame 宽度没有随窗口放大：${small.rect.width} → ${big.rect.width}`);
    });

    // FT27-02: this engine's real uncaught errors and rejections reach the
    // ring and the shell bridge redacted, a repeat is folded, and
    // 「页面脚本错误」 shows them. The engine's own stack and JSON.parse
    // message formats are what the redaction rules are checked against here.
    await check('page.scriptErrors', async () => {
      await ev(`(() => {
        const ft27Throw = () => { const o = null; return o.ft27marker; };
        setTimeout(ft27Throw, 0); setTimeout(ft27Throw, 10);
        setTimeout(() => JSON.parse('{"FT27E2E user typed'), 20);
        Promise.reject(new Error('FT27E2E reject token=abc123def456 "secret input" Bearer s3cr3tvalue'));
      })()`);
      const sent = await until(`(() => { const a = window.__nativeMessages.filter((m) => m.type === 'pageError'); return a.length >= 3 && a; })()`, '三条 pageError 交给壳');
      const text = JSON.stringify(sent);
      for (const leak of ['abc123def456', 'secret input', 's3cr3tvalue', 'user typed', '127.0.0.1']) {
        if (text.includes(leak)) throw new Error(`pageError 带出了 ${leak}：${text.slice(0, 400)}`);
      }
      const typeErr = sent.filter((m) => m.error.kind === 'error' && /ft27marker/.test(m.error.message));
      if (typeErr.length !== 1) throw new Error(`同一处 TypeError 应只交给壳一次（折叠计数）：${typeErr.length}`);
      const frames = typeErr[0].error.stack;
      if (!frames.length || !frames.some((l) => /\/js\/|ft27Throw|:\d+:\d+/.test(l))) throw new Error(`栈没有可读的帧：${JSON.stringify(frames)}`);
      const rej = sent.find((m) => m.error.kind === 'rejection');
      if (!rej || !rej.error.message.includes('token=[已隐去]') || !rej.error.message.includes('"…"')) throw new Error(`拒绝原因没有脱敏：${JSON.stringify(rej)}`);
      await ev(`import('/js/palette.js').then((m) => m.openPalette('commands'))`);
      await until(`!!document.querySelector('.palette')`, '命令面板打开');
      await page.keyboard.type('页面脚本错误');
      await until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => /页面脚本错误/.test(e.textContent))`, '筛选出「页面脚本错误」');
      await key('Enter');
      const shown = await until(`document.querySelector('.page-errors-log')?.textContent`, '弹出最近的页面脚本错误');
      if (!/×2/.test(shown) || !/ft27marker/.test(shown)) throw new Error(`弹层没有显示折叠后的计数：${shown.slice(0, 300)}`);
      await shot('page-errors');
      await key('Escape');
      await until(`!document.querySelector('.page-errors-log')`, 'Esc 关闭弹层');
    });

    await shot('final');
    if (pageErrors.length) {
      const loom = pageErrors.filter((e) => !/vscode|WebSocket|favicon/i.test(e) && !/ft27marker|FT27E2E|JSON Parse error|is not valid JSON|Unexpected end of JSON|Unterminated string in JSON/.test(e));
      if (loom.length) {
        const msg = loom.slice(0, 3).join(' | ');
        results.push({ name: 'page.errors', ok: false, error: msg });
        console.log(`  ✗ ${prefix}page.errors: ${msg}`);
      }
    }
    return results;
  } finally {
    try { await context?.close(); } catch {}
    try { await browser?.close(); } catch {}
    try { await mock?.stop(); } catch {}
    if (!KEEP) fs.rmSync(runHome, { recursive: true, force: true, maxRetries: 5 });
  }
}

// ---------- compare / report ----------
function printTable(runs) {
  const names = [];
  for (const r of Object.values(runs)) for (const x of r) if (!names.includes(x.name)) names.push(x.name);
  const engines = Object.keys(runs);
  console.log('\n场景' + ' '.repeat(24) + engines.map((e) => e.padEnd(12)).join('') + '差异');
  let diffs = 0;
  for (const name of names) {
    const cells = engines.map((e) => {
      const x = runs[e].find((y) => y.name === name);
      return x ? (x.ok ? 'PASS' : 'FAIL') : '—';
    });
    const differ = new Set(cells).size > 1;
    if (differ) diffs++;
    console.log(name.padEnd(30) + cells.map((c) => c.padEnd(12)).join('') + (differ ? '  ←' : ''));
  }
  if (diffs) {
    console.log(`\n仅在部分引擎失败的场景：${diffs}`);
    for (const name of names) {
      const cells = engines.map((e) => runs[e].find((y) => y.name === name));
      if (new Set(cells.map((x) => x?.ok)).size <= 1) continue;
      for (const [i, e] of engines.entries()) if (cells[i] && !cells[i].ok) console.log(`  ${e}: ${name}: ${cells[i].error}`);
    }
  }
  return diffs;
}

const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [opt('--engine', 'webkit')];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) {
  console.error('--engine 只能是 chromium 或 webkit');
  process.exit(2);
}
let pw;
try { pw = await loadPlaywright(); }
catch (e) { console.error(`WebKit 环境不可用：${e.message}`); process.exit(3); }

const runs = {};
let unavailable = null;
for (const engine of engines) {
  console.log(`\n=== ${engine} ===`);
  try {
    runs[engine] = await runEngine(pw, engine);
  } catch (e) {
    if (e.kind === 'unavailable') {
      console.error(`WebKit 环境不可用：${e.message}`);
      unavailable = e;
      break;
    }
    console.error(`${engine} 运行失败：${e.stack || e.message}`);
    runs[engine] = [{ name: 'run', ok: false, error: e.message }];
  }
}

if (engines.length > 1 && Object.keys(runs).length === engines.length) {
  const diffs = printTable(runs);
  const failed = Object.values(runs).flat().filter((x) => !x.ok).length;
  const report = {
    engines,
    results: runs,
    differences: diffs,
    at: new Date().toISOString(),
    ua: {},
  };
  fs.writeFileSync(path.join(SHOTS, 'webkit-compat.json'), JSON.stringify(report, null, 2));
  console.log(`\n结果写入 ${path.join(SHOTS, 'webkit-compat.json')}`);
  process.exit(failed ? 1 : 0);
}

const failed = (runs[engines[0]] || []).filter((x) => !x.ok).length;
process.exit(unavailable ? 3 : failed ? 1 : 0);
