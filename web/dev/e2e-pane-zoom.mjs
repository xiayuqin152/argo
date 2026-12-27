#!/usr/bin/env node
// 窗格临时放大 / 还原 (feat/mew-borrow A2). Real loomd/ptyd + real Chromium/WebKit;
// only the AppKit browser bridge is replaced (each native page is a real browser
// page against a local HTTP fixture, as in e2e-unsplit-panes.mjs). Every daemon,
// terminal, browser profile and file belongs to a private HOME.
//
//   node web/dev/e2e-pane-zoom.mjs [--loomd <path>] [--both | --engine webkit] [--shots <dir>] [--keep]
//
// 1. an Agent's terminal + session browser: double-click the browser's / the
//    Agent's pane head zooms it over the whole tab and again restores; the
//    native browser frame follows; the hidden Agent terminal is not "on screen".
// 2. three panes (two shells, a file pane) in nested splits: ⌘⇧↩ zooms the
//    focused pane; the saved layout, the pane elements and the shells are
//    untouched (no remount, same PID); one resize per zoom/restore for the zoomed
//    terminal and none while a sibling is hidden; focus stays and typing lands in
//    the zoomed shell; Esc belongs to the terminal but restores from the bar;
//    menus, palette command, tab switch, reload, new pane, closing the pane,
//    ⌘⌥← and a custom shortcut.
// 3. light / dark screenshots.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, chromePath, opt } from './e2e-args.mjs';
import { disposeAll, ownedTempDir } from './test-resources.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [opt(argv, '--engine', 'chromium')];
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-mew-borrow/pane-zoom'));
fs.mkdirSync(shots, { recursive: true });
const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
const quote = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
const results = [];

for (const engine of engines) {
  const base = argv.includes('--keep') ? fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `argo-pane-zoom-${engine}-`))) : ownedTempDir(`argo-pane-zoom-${engine}-`);
  const privateHome = path.join(base, 'home'), bin = path.join(base, 'bin');
  for (const dir of [privateHome, bin, 'state', 'config/loom', 'cache', 'data', 'run'].map((x) => path.isAbsolute(x) ? x : path.join(base, x))) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME|HTTP_PROXY|HTTPS_PROXY|ALL_PROXY|http_proxy|https_proxy|all_proxy)/.test(k)));
  Object.assign(env, { HOME: privateHome, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: bin, PATH: safePath(bin) });
  const loomd = fs.realpathSync(loomdBinary(argv, bin));
  for (const name of ['argo', 'argo-cli']) if (!fs.existsSync(path.join(bin, name))) fs.symlinkSync(loomd, path.join(bin, name));
  trackTestEnv(env);
  const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
  fs.writeFileSync(path.join(bin, 'fakeclaude'), `#!/bin/sh
echo FAKE-READY
me=$$
identity="$LOOM_RUN_ID"
if [ -z "$identity" ]; then identity="$LOOM_TERMINAL_ID"; fi
cmd="$HOME/cmd-$identity"
( while kill -0 $me 2>/dev/null; do
    if [ -f "$cmd" ]; then sh "$cmd" > "$cmd.tmp" 2>&1; echo "rc=$?" >> "$cmd.tmp"; rm -f "$cmd"; mv "$cmd.tmp" "$cmd.out"; fi
    sleep 0.05
  done ) &
while IFS= read -r line; do :; done
`, { mode: 0o700 });
  fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }] }));
  const project = path.join(privateHome, 'project');
  fs.mkdirSync(project);
  fs.writeFileSync(path.join(project, 'notes.md'), '# Notes\n\nA file pane next to two shells.\n');
  spawnSync('git', ['init', '-q', '-b', 'main'], { env, cwd: project });
  let browser, context, host, beat, fixture;
  const checks = [];
  const check = (condition, label) => { if (!condition) throw new Error(label); checks.push(label); console.log(`  ✓ ${engine}: ${label}`); };
  try {
    fixture = http.createServer((req, res) => { res.setHeader('Content-Type', 'text/html; charset=utf-8'); res.end(`<title>Fixture ${req.url}</title><h1>${req.url}</h1>`); });
    await new Promise((r) => fixture.listen(0, '127.0.0.1', r));
    const url = (s) => `http://127.0.0.1:${fixture.address().port}/${s}`;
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
    const ws = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), 'Pane zoom', [project]);
    const ctx = 'root:' + project;
    // Three shells and an Agent, each in a tab of its own on first load.
    const mk = (extra) => api('POST', '/api/terminals', { ws: ws.id, cwd: project, context: ctx, cols: 100, rows: 30, ...extra });
    const s1 = await mk(), s2 = await mk();
    const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: project, context: ctx, profile: 'FakeClaude', cols: 100, rows: 30 });
    browser = engine === 'webkit'
      ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    await context.addInitScript(() => {
      Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' });
      window.loomNative = { hostID: 'pane-zoom-fixture' };
      window.__nativeMessages = [];
      // The PTY resize frames each terminal socket sends, to count them per zoom/restore.
      window.__resizes = [];
      const sendOrig = WebSocket.prototype.send;
      WebSocket.prototype.send = function (d) {
        if (typeof d === 'string' && d.includes('"resize"')) { try { const m = JSON.parse(d); if (m.type === 'resize') window.__resizes.push({ url: this.url, cols: m.cols, rows: m.rows }); } catch { /* not JSON */ } }
        return sendOrig.call(this, d);
      };
      window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__nativeMessages.push(m); window.__toHost?.(m); } } } };
    });
    // The browser host: a real page per native tab (as e2e-browser-sessions.mjs).
    const pages = new Map(), inbox = [];
    let epoch, seq = 0, request = 0;
    host = new WebSocket(origin.replace('http:', 'ws:') + '/api/browser/host', { headers: { Authorization: `Bearer ${token}`, Origin: origin } });
    host.onmessage = (e) => inbox.push(JSON.parse(e.data));
    const next = async (type, predicate = () => true) => {
      for (const end = Date.now() + 10000; Date.now() < end; await pause(10)) {
        const i = inbox.findIndex((m) => m.type === type && predicate(m));
        if (i >= 0) return inbox.splice(i, 1)[0];
      }
      throw new Error('host did not receive ' + type);
    };
    const hello = await next('hello');
    epoch = hello.epoch;
    const send = (m) => host.send(JSON.stringify({ ...m, epoch }));
    send({ type: 'ready', protocol: 1, revision: hello.revision });
    send({ type: 'grant', token: 'g_zoom', workspace: ws.id });
    await next('grantState', (m) => m.active);
    beat = setInterval(() => send({ type: 'heartbeat', token: 'g_zoom', workspace: ws.id }), 4000);
    host.onmessage = async (e) => {
      const m = JSON.parse(e.data);
      if (m.type !== 'command') { inbox.push(m); return; }
      try {
        if (m.op === 'open' || m.op === 'goto') {
          let p = pages.get(m.tab);
          if (!p) { p = await context.newPage(); pages.set(m.tab, p); }
          await p.goto(m.args.url);
          const state = { url: p.url(), title: await p.title(), loading: false, canGoBack: m.op === 'goto', canGoForward: false, seq: ++seq };
          if (m.op === 'goto') send({ type: 'state', tab: m.tab, seq: state.seq, fields: state });
          send({ type: 'reply', id: m.id, ok: true, result: m.op === 'open' ? { tabState: state } : { page: { url: state.url, title: state.title, navigated: true } } });
        } else send({ type: 'reply', id: m.id, ok: true, result: {} });
      } catch (e) { send({ type: 'reply', id: m.id, ok: false, code: 'failed', error: e.message }); }
    };
    await context.exposeBinding('__toHost', async (_src, m) => {
      if (m.type === 'browser' && m.op === 'activate') send({ type: 'ui', requestId: 'activate-' + ++request, ws: m.ws, tab: m.tab, action: 'activate' });
    });
    const page = await context.newPage(), errors = [];
    // A fetch the reload cancels is WebKit's unload artifact (as in e2e-sidebar-tabs.mjs), not a page error.
    let unloading = false;
    page.on('pageerror', (e) => { if (!(unloading && engine === 'webkit' && /due to access control checks/.test(e.message))) errors.push(e.message); });
    await page.goto(origin + '/?t=' + token);
    const until = async (js, label, arg) => {
      for (const end = Date.now() + 20000; Date.now() < end; await pause(25)) { if (await page.evaluate(js, arg)) return; }
      throw new Error('timeout: ' + label + (errors.length ? ' (page errors: ' + errors.join('; ') + ')' : ''));
    };
    const shot = (name) => page.screenshot({ path: path.join(shots, `${engine}-${name}.png`) });
    const ready = async () => {
      await until(`!!window.__loom?.app.wsId && [${JSON.stringify(s1.id)}, ${JSON.stringify(s2.id)}, ${JSON.stringify(agent.id)}].every((id) => !!__loom.term.paneOf(id))`, 'workspace terminals');
      await until(`__loom.term.allPanes().every((p) => !p.sock || p.sock.state === 'open' || p.kind !== 'terminal' || p.info.alive === false)`, 'sockets open');
    };
    await ready();
    const reload = async () => {
      unloading = true;
      try { await page.reload(); await ready(); await pause(300); } finally { unloading = false; }
    };

    // ---------- helpers over the page's layout ----------
    // [{id, panes: [key…]}] of the context's tabs, in strip order.
    const layout = () => page.evaluate((c) => __loom.app.ui.contexts[c].tabs.map((t) => ({ id: t.id, panes: __loom.term.leafKeysOf(t) })), ctx);
    const activeTabId = () => page.evaluate((c) => __loom.app.ui.contexts[c].active, ctx);
    const tabOfTerm = (id) => page.evaluate((i) => __loom.term.tabOfPane(__loom.term.paneOf(i).key)?.id, id);
    const stripOrder = () => page.evaluate(() => [...document.querySelectorAll('.tabs .tab')].map((e) => e.dataset.tab));
    const tabEl = (id) => page.locator(`.tab[data-tab="${id}"]`);
    const menuItem = (name) => page.getByRole('menuitem', { name });
    const closeMenus = async () => { await page.keyboard.press('Escape'); await until(`!document.querySelector('[role="menu"]')`, 'menu closed'); };
    const openTabMenu = async (id) => { await tabEl(id).click({ button: 'right' }); await until(`!!document.querySelector('[role="menu"]')`, 'tab menu'); };
    const disabled = async (name) => menuItem(name).evaluate((e) => e.hasAttribute('aria-disabled'));
    const layoutMenu = async () => { await page.locator('button[aria-label="工作区工具与窗格布局"]').click(); await until(`!!document.querySelector('[role="menu"]')`, 'layout menu'); };
    const same = (xs, ys) => JSON.stringify(xs) === JSON.stringify(ys);
    const pid = (id) => path.join(privateHome, 'pid-' + id);
    const readPid = async (file) => {
      for (const end = Date.now() + 15000; Date.now() < end; await pause(50)) {
        if (fs.existsSync(file)) { const t = fs.readFileSync(file, 'utf8').trim(); if (/^\d+$/.test(t)) return Number(t); }
      }
      throw new Error('no shell pid in ' + file);
    };
    // The shell's own PID, asked through the terminal's input API.
    const shellPid = async (id, tag) => {
      const file = pid(`${tag}-${id}`);
      fs.rmSync(file, { force: true });
      await api('POST', `/api/terminals/${id}/input`, { data: `echo $$ > ${file}\r` });
      return readPid(file);
    };
    // The same question typed on the keyboard into the pane the user sees.
    const typedPid = async (id, tag) => {
      const file = pid(`${tag}-${id}`);
      fs.rmSync(file, { force: true });
      await page.evaluate((i) => __loom.term.paneOf(i).focus(), id);
      await page.keyboard.type(`echo $$ > ${file}\n`);
      return readPid(file);
    };
    const split = (a, b) => page.evaluate(([x, y]) => {
      const ra = __loom.term.paneOf(x).el.getBoundingClientRect(), rb = __loom.term.paneOf(y).el.getBoundingClientRect();
      return { sameSplit: !!__loom.term.paneOf(x).el.closest('.split')?.contains(__loom.term.paneOf(y).el), right: rb.x >= ra.right - 2, below: rb.y >= ra.bottom - 2, visible: ra.width > 50 && rb.width > 50 && ra.height > 50 && rb.height > 50 };
    }, [a, b]);


    // ---------- helpers ----------
    const tabview = () => page.evaluate(() => { const r = document.querySelector('.term-tabview:not([hidden])').getBoundingClientRect(); return { x: r.x, y: r.y, w: r.width, h: r.height }; });
    const grid = (id) => page.evaluate((i) => {
      const p = __loom.term.paneOf(i), r = p.el.getBoundingClientRect();
      return { cols: p.term?.cols, rows: p.term?.rows, x: r.x, y: r.y, w: r.width, h: r.height, shown: p.el.offsetParent !== null };
    }, id);
    const rectOfKey = (key) => page.evaluate((k) => { const el = document.querySelector(`.pane[data-pane="${k}"]`); const r = el.getBoundingClientRect(); return { x: r.x, y: r.y, w: r.width, h: r.height, shown: el.offsetParent !== null }; }, key);
    const resizes = (id) => page.evaluate((i) => window.__resizes.filter((m) => m.url.includes(i)).map(({ cols, rows }) => ({ cols, rows })), id);
    const clearResizes = () => page.evaluate(() => { window.__resizes.length = 0; });
    const zoomedKey = () => page.evaluate(() => __loom.term.zoomedPane());
    const zoomClass = () => page.evaluate(() => !!document.querySelector('.term-tabview:not([hidden]).zoomed'));
    const focusKey = () => page.evaluate(() => document.activeElement?.closest?.('.pane')?.dataset.pane || null);
    const onScreen = (key) => page.evaluate((k) => __loom.term.visiblePane(k), key);
    const near = (a, b, d = 2) => Math.abs(a - b) <= d;
    const fills = (r, area, barH = 0) => near(r.x, area.x) && near(r.y, area.y + barH, 2) && near(r.w, area.w) && near(r.h, area.h - barH, 2);
    const treesJSON = () => page.evaluate((c) => JSON.stringify(__loom.app.ui.contexts[c].tabs.map((t) => t.tree)), ctx);
    // The layout record the page persisted (localStorage), to prove a zoom writes nothing into it.
    const savedLayout = () => page.evaluate((w) => {
      const out = {};
      for (const k of Object.keys(localStorage)) {
        if (!k.includes(w)) continue;
        try { const v = JSON.parse(localStorage.getItem(k)); if (v?.contexts) out[k] = JSON.stringify(v.contexts); } catch { /* other key */ }
      }
      return JSON.stringify(out);
    }, ws.id);
    // A point on a pane's header that no button, link or field covers.
    const headPoint = (key) => page.evaluate(({ k, skip }) => {
      for (const sel of ['.pane-head', '.file-bar', '.bw-bar']) {
        const head = document.querySelector(`.pane[data-pane="${k}"] ${sel}`);
        if (!head || head.offsetParent === null) continue;
        const r = head.getBoundingClientRect(), y = r.y + r.height / 2;
        for (let x = Math.ceil(r.x) + 10; x < r.right - 10; x += 2) {
          const el = document.elementFromPoint(x, y);
          if (el && head.contains(el) && !el.closest(skip)) return { x, y };
        }
      }
      return null;
    }, { k: key, skip: 'button, a, input, textarea, select, label, [contenteditable="true"], [role="button"], .acts' });
    const dblclickHead = async (key) => {
      const pt = await headPoint(key);
      if (!pt) throw new Error('no free spot on the head of ' + key);
      await page.mouse.dblclick(pt.x, pt.y);
    };
    const settle = () => pause(700);
    // 界面外观 light / dark (settings event, as the settings page does), then a shot of the same view.
    const theme = async (mode) => {
      await page.evaluate((m) => { __loom.app.settings.uiAppearance = m; __loom.bus.emit('settings', __loom.app.settings, { persisted: false }); }, mode);
      await until(`document.documentElement.getAttribute('data-theme') === ${JSON.stringify(mode)}`, 'theme ' + mode);
      await pause(300);
    };
    const bothThemes = async (name) => { await shot(name + '-dark'); await theme('light'); await shot(name + '-light'); await theme('dark'); };
    const allShown = (tab) => page.evaluate(([c, t]) => __loom.term.leafKeysOf(__loom.app.ui.contexts[c].tabs.find((x) => x.id === t)).every((k) => document.querySelector(`.pane[data-pane="${k}"]`)?.offsetParent !== null), [ctx, tab]);
    // Every .pane node of the tab view that left the DOM since this was called.
    const watchRemovals = () => page.evaluate(() => {
      window.__removedPanes = 0;
      window.__paneObs?.disconnect();
      window.__paneObs = new MutationObserver((ms) => { for (const m of ms) for (const n of m.removedNodes) if (n.nodeType === 1 && (n.matches?.('.pane') || n.querySelector?.('.pane'))) window.__removedPanes++; });
      window.__paneObs.observe(document.querySelector('#center') || document.body, { childList: true, subtree: true });
    });
    const removedPanes = () => page.evaluate(() => window.__removedPanes);

    // ================= 1. the Agent's terminal + session browser =================
    console.log(`${engine}: 1. Agent terminal + browser`);
    const cli = async (...args) => {
      const id = agent.agent?.run || agent.id, command = path.join(privateHome, 'cmd-' + id);
      fs.rmSync(command + '.out', { force: true });
      fs.writeFileSync(command + '.new', [path.join(bin, 'argo-cli'), 'browser', '--json', '--workspace', ws.id, ...args].map(quote).join(' ') + '\n');
      fs.renameSync(command + '.new', command);
      for (const end = Date.now() + 60000; Date.now() < end; await pause(25)) {
        if (!fs.existsSync(command + '.out')) continue;
        const text = fs.readFileSync(command + '.out', 'utf8');
        const match = text.match(/\nrc=(\d+)\n$/);
        if (!match) continue;
        if (Number(match[1]) !== 0) throw new Error('CLI: ' + text);
        return JSON.parse(text.slice(0, match.index));
      }
      throw new Error('CLI timed out: ' + args.join(' '));
    };
    const tAgent = await tabOfTerm(agent.id);
    const agentKey = await page.evaluate((i) => __loom.term.paneOf(i).key, agent.id);
    await tabEl(tAgent).click();
    await cli('open', url('one'));
    await until(`__loom.browser._debug.panes.size === 1 && [...__loom.browser._debug.panes.values()][0].el.closest('.split')`, 'browser beside the Agent terminal');
    const bKey = await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].key);
    await settle();
    check(!(await zoomClass()) && (await zoomedKey()) === null, 'nothing is zoomed at first');
    const bBefore = await rectOfKey(bKey), aBefore = await rectOfKey(agentKey);
    const area1 = await tabview();
    check(bBefore.w < area1.w - 50 && aBefore.w < area1.w - 50, 'the Agent terminal and the browser share the tab');
    await watchRemovals();
    const frameBefore = await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].frame());
    await dblclickHead(bKey);
    await until(`__loom.term.zoomedPane() !== null`, 'zoom by a double-click on the browser head');
    await settle();
    check((await zoomedKey()) === bKey, 'double-click on the browser pane head zooms the browser pane');
    let bz = await rectOfKey(bKey);
    const bar1 = await page.evaluate(() => document.querySelector('.zoom-bar')?.getBoundingClientRect().height || 0);
    check(bar1 > 0 && fills(bz, area1, bar1), `the browser fills the tab under the 已放大 bar (${JSON.stringify(bz)} in ${JSON.stringify(area1)} bar ${bar1})`);
    check(!(await rectOfKey(agentKey)).shown && !(await onScreen(agentKey)) && await onScreen(bKey), 'the Agent terminal is hidden and no longer "on screen" for notifications; the browser is');
    const frameZoomed = await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].frame());
    check(frameZoomed.visible && frameZoomed.rect.width > frameBefore.rect.width + 50, 'the native browser frame follows the zoomed size');
    check(await removedPanes() === 0, 'no pane element was removed or rebuilt by the zoom');
    await bothThemes('browser-zoomed');
    await dblclickHead(bKey);
    await until(`__loom.term.zoomedPane() === null`, 'restore by a second double-click');
    await settle();
    const bAfter = await rectOfKey(bKey), aAfter = await rectOfKey(agentKey);
    check(near(bAfter.w, bBefore.w) && near(bAfter.x, bBefore.x) && near(aAfter.w, aBefore.w) && aAfter.shown && await onScreen(agentKey), 'a second double-click restores the split exactly');
    await dblclickHead(agentKey);
    await until(`__loom.term.zoomedPane() !== null`, 'zoom by a double-click on the Agent head');
    check((await zoomedKey()) === agentKey && !(await rectOfKey(bKey)).shown, 'double-click on the Agent pane head zooms the Agent terminal and hides the browser');
    check(await page.evaluate((k) => document.activeElement?.closest?.('.pane')?.dataset.pane === k, agentKey), 'the zoomed Agent terminal holds the keyboard focus');
    await settle();
    const frameHidden = await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].frame());
    check(!frameHidden.visible, 'the browser frame is hidden while the terminal is zoomed');
    await page.evaluate(() => __loom.term.exitPaneZoom());
    await settle();
    check((await zoomedKey()) === null && (await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].frame().visible)), 'restored: the browser frame is back');
    // Put the browser away so the next part has the terminals only.
    await page.evaluate((k) => __loom.term.closePane(k, { keepBrowser: true }), bKey);
    await until(`__loom.browser._debug.panes.size === 0`, 'browser closed');

    // ================= 2. two shells and a file pane =================
    console.log(`${engine}: 2. shells + file pane`);
    const t1 = await tabOfTerm(s1.id), t2 = await tabOfTerm(s2.id);
    await tabEl(t1).click();
    await openTabMenu(t2);
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(t1)})).length === 2`, 'two shells in one tab');
    await page.evaluate(async (a) => (await import('/js/file-view.js')).openFileView(a), { ws: ws.id, path: path.join(project, 'notes.md') });
    const fKey = await page.evaluate(() => __loom.term.focusedPane().key);
    await until(`!!__loom.term.tabOfPane(${JSON.stringify(fKey)})`, 'file pane has a tab');
    await tabEl(t1).click();
    await page.locator('.reader-open').click({ button: 'right' });
    await until(`!!document.querySelector('[role="menu"]')`, 'reader menu');
    await menuItem(/^拆分到当前标签下方/).click();
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(t1)})).length === 3`, 'three panes in one tab');
    await settle();
    const k1 = await page.evaluate((i) => __loom.term.paneOf(i).key, s1.id), k2 = await page.evaluate((i) => __loom.term.paneOf(i).key, s2.id);
    const pidS1 = await shellPid(s1.id, 'z1'), pidS2 = await shellPid(s2.id, 'z2');
    check(await page.evaluate(([a, b, c]) => new Set([a, b, c].map((k) => document.querySelector(`.pane[data-pane="${k}"]`).closest('.term-tabview'))).size === 1, [k1, k2, fKey]), 'shell, shell and file pane are in one tab view');
    const area = await tabview();

    // --- ⌘⇧↩ on the focused terminal ---
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), s2.id);
    await until(`document.activeElement?.closest?.('.pane')?.dataset.pane === ${JSON.stringify(k2)}`, 'shell 2 focused');
    await settle();
    // A command typed in the shell makes the pane head re-evaluate (it hides when it repeats the
    // tab title); measure the baseline after that, so only the zoom is compared.
    const warm = pid('z2-warm');
    fs.rmSync(warm, { force: true });
    await page.keyboard.type(`echo $$ > ${warm}\n`);
    await readPid(warm);
    await settle();
    const before = { s1: await grid(s1.id), s2: await grid(s2.id), file: await rectOfKey(fKey) };
    check(before.s1.shown && before.s2.shown && before.file.shown, 'all three panes are on screen');
    await pause(400);
    const trees0 = await treesJSON(), saved0 = await savedLayout();
    check(saved0 !== '{}', 'the page has a saved layout record to compare');
    await clearResizes();
    await watchRemovals();
    const marks = await page.evaluate(([a, b]) => { const out = []; for (const i of [a, b]) { const p = __loom.term.paneOf(i); p.el.__mark = 'z' + i; p.term.element.__mark = 'x' + i; out.push(p.term.element.isConnected); } return out; }, [s1.id, s2.id]);
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom by the shortcut');
    await settle();
    check((await zoomedKey()) === k2 && await zoomClass(), '⌘⇧↩ zooms the focused terminal');
    const barH = await page.evaluate(() => document.querySelector('.zoom-bar')?.getBoundingClientRect().height || 0);
    const z2 = await grid(s2.id);
    check(fills(z2, area, barH), `the zoomed shell fills the whole tab under the bar (${JSON.stringify(z2)} / ${JSON.stringify(area)})`);
    const hidden1 = await grid(s1.id), hiddenF = await rectOfKey(fKey);
    check(!hidden1.shown && !hiddenF.shown && !(await onScreen(k1)) && !(await onScreen(fKey)) && await onScreen(k2), 'the siblings are hidden and not "on screen"; the zoomed pane is');
    check(z2.cols > before.s2.cols && z2.rows >= before.s2.rows, `the zoomed terminal got a bigger grid (${before.s2.cols}x${before.s2.rows} → ${z2.cols}x${z2.rows})`);
    const rz = await resizes(s2.id);
    check(rz.length === 1 && rz[0].cols === z2.cols && rz[0].rows === z2.rows, `exactly one resize for the zoomed terminal, at the new size: ${JSON.stringify(rz)}`);
    check((await resizes(s1.id)).length === 0, 'the hidden sibling terminal sent no resize');
    const trees1 = await treesJSON(), saved1 = await savedLayout();
    check(trees1 === trees0, 'the split tree is unchanged by the zoom' + (trees1 === trees0 ? '' : `: ${trees0} → ${trees1}`));
    check(saved1 === saved0, 'the saved layout record is unchanged by the zoom' + (saved1 === saved0 ? '' : `: ${saved0} → ${saved1}`));
    check(await removedPanes() === 0 && await page.evaluate(([a, b]) => [a, b].every((i) => { const p = __loom.term.paneOf(i); return p.el.__mark === 'z' + i && p.term.element.__mark === 'x' + i && p.term.element.isConnected; }), [s1.id, s2.id]), 'no pane or xterm element was removed, rebuilt or replaced');
    check(await focusKey() === k2, 'the keyboard focus stays in the zoomed terminal');
    const typed = pid('z2-typed');
    fs.rmSync(typed, { force: true });
    await page.keyboard.type(`echo $$ > ${typed}\n`);
    check(await readPid(typed) === pidS2, 'typing after the zoom reaches the same shell (PID unchanged)');
    await bothThemes('terminal-zoomed');
    // Esc in a terminal belongs to the program.
    await page.keyboard.press('Escape');
    await pause(200);
    check((await zoomedKey()) === k2, 'Esc inside the terminal does not restore (the program owns it)');
    await page.keyboard.press('Control+c'); // the shell got that Esc: clear its half-typed escape sequence
    await pause(200);
    // --- restore ---
    await clearResizes();
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() === null`, 'restore by the shortcut');
    await settle();
    const back = { s1: await grid(s1.id), s2: await grid(s2.id), file: await rectOfKey(fKey) };
    check(!(await zoomClass()) && back.s1.shown && back.file.shown && await onScreen(k1) && await onScreen(fKey), 'restored: every pane is shown and on screen again');
    const geoOk = back.s2.cols === before.s2.cols && back.s2.rows === before.s2.rows && near(back.s2.w, before.s2.w) && near(back.s1.w, before.s1.w) && near(back.file.h, before.file.h);
    check(geoOk, 'the split geometry is exactly what it was' + (geoOk ? '' : `: ${JSON.stringify(before)} → ${JSON.stringify(back)}`));
    const rb = await resizes(s2.id);
    check(rb.length === 1 && rb[0].cols === before.s2.cols && rb[0].rows === before.s2.rows, `exactly one resize for the zoomed terminal on restore, back to its old size: ${JSON.stringify(rb)}`);
    const rs1 = await resizes(s1.id);
    check(rs1.every((m) => m.cols === before.s1.cols && m.rows === before.s1.rows) && rs1.length <= 1, `the sibling only re-announces its unchanged size once: ${JSON.stringify(rs1)}`);
    check(await focusKey() === k2, 'focus is still in the terminal after the restore');
    await page.evaluate(() => { window.__resizes.length = 0; });
    check(await treesJSON() === trees0 && await savedLayout() === saved0, 'the layout record is unchanged after zoom + restore');
    check(await shellPid(s2.id, 'z2-after') === pidS2 && await shellPid(s1.id, 'z1-after') === pidS1, 'both shells are the same processes');

    // --- programmatic focus on a hidden pane while zoomed (the 切到终端 /
    // focusTerminal entry used by Agent cards and attention jumps): leaving the
    // zoom must put the real keyboard into the requested pane, not yank it back
    // to the formerly zoomed one. Raw per-socket user bytes prove PTY routing.
    await page.evaluate(() => {
      window.__typedBytes = new Map();
      if (window.__sendWrappedForTyped) return;
      window.__sendWrappedForTyped = true;
      const sendOrig = WebSocket.prototype.send;
      WebSocket.prototype.send = function (d) {
        if (typeof d === 'string') {
          try { const m = JSON.parse(d); if (m.type === 'input-origin' && m.user === false) this.__nonUser = true; } catch { /* not JSON */ }
        } else if (d instanceof Uint8Array || d instanceof ArrayBuffer) {
          const m = String(this.url).match(/\/api\/terminals\/([^/]+)\//);
          if (m && !this.__nonUser) window.__typedBytes.set(m[1], (window.__typedBytes.get(m[1]) || 0) + (d.byteLength || 0));
          this.__nonUser = false;
        }
        return sendOrig.call(this, d);
      };
    });
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), s2.id);
    await until(`document.activeElement?.closest?.('.pane')?.dataset.pane === ${JSON.stringify(k2)}`, 's2 focused before the hidden-focus repro');
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() === ${JSON.stringify(k2)}`, 'zoom s2 for the hidden-focus repro');
    await settle();
    // The same entry every 切到终端 card and attention/409 jump goes through.
    await page.evaluate((i) => __loom.term.focusTerminal(i), s1.id);
    await settle();
    const hiddenFocus = await page.evaluate(([c, t, a, b]) => {
      const paneA = document.querySelector(`.pane[data-pane="${a}"]`);
      const paneB = document.querySelector(`.pane[data-pane="${b}"]`);
      return {
        zoom: __loom.term.zoomedPane(),
        tabFocus: __loom.app.ui.contexts[c].tabs.find((x) => x.id === t).focus,
        active: document.activeElement?.closest?.('.pane')?.dataset.pane || null,
        activeTag: document.activeElement?.tagName || null,
        visualA: paneA.classList.contains('focused'),
        visualB: paneB.classList.contains('focused'),
        aShown: paneA.offsetParent !== null,
      };
    }, [ctx, t1, k1, k2]);
    check(hiddenFocus.zoom === null, 'focusing the hidden pane leaves the zoom first');
    check(hiddenFocus.aShown, 'the formerly hidden pane is back on screen');
    check(hiddenFocus.tabFocus === k1, 'tab.focus follows the programmatically requested pane');
    check(hiddenFocus.active === k1, `the keyboard is really inside the requested pane, not on ${hiddenFocus.activeTag}`);
    check(hiddenFocus.visualA && !hiddenFocus.visualB, 'the focused visual mark is on the requested pane only');
    const reproFile = pid('repro');
    fs.rmSync(reproFile, { force: true });
    await page.evaluate(() => window.__typedBytes.clear());
    await page.keyboard.type(`echo $$ > ${reproFile}\n`);
    check((await readPid(reproFile)) === pidS1, 'keystrokes after the programmatic focus reach the requested shell');
    const typedBytes = await page.evaluate(([i1, i2]) => ({ a: window.__typedBytes.get(i1) || 0, b: window.__typedBytes.get(i2) || 0 }), [s1.id, s2.id]);
    check(typedBytes.a > 0 && typedBytes.b === 0, `only the requested pane receives keystrokes (user bytes: ${JSON.stringify(typedBytes)})`);
    // Hand the keyboard back to s2: the bar/menu section below starts from it.
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), s2.id);
    await until(`document.activeElement?.closest?.('.pane')?.dataset.pane === ${JSON.stringify(k2)}`, 'focus back on s2 after the repro');

    // --- the bar, Esc outside a terminal, and the menus ---
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom again');
    check(await page.evaluate(() => !!document.querySelector('.zoom-bar .zoom-restore') && document.querySelector('.zoom-bar').textContent.includes('已放大')), 'the bar says 已放大 and offers 还原');
    await page.focus('.zoom-restore');
    await page.keyboard.press('Escape');
    await until(`__loom.term.zoomedPane() === null`, 'Esc on the bar restores');
    await settle();
    check(await focusKey() === k2, 'Esc on the bar restores and returns the keyboard to the zoomed pane');
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom for the bar button');
    await page.click('.zoom-restore');
    await until(`__loom.term.zoomedPane() === null`, 'the 还原 button restores');
    check(true, 'the 还原 button on the bar restores');
    await openTabMenu(t1);
    check(!(await disabled(/^放大窗格/)), 'the tab menu offers 放大窗格 on a split tab');
    await menuItem(/^放大窗格/).click();
    await until(`__loom.term.zoomedPane() !== null`, 'zoom from the tab menu');
    await openTabMenu(t1);
    check(await menuItem(/^还原窗格/).count() === 1, 'while zoomed the tab menu says 还原窗格');
    await menuItem(/^还原窗格/).click();
    await until(`__loom.term.zoomedPane() === null`, 'restore from the tab menu');
    await layoutMenu();
    check(await menuItem(/^放大窗格/).count() === 1, 'the layout menu has 放大窗格');
    await closeMenus();
    check(await page.evaluate(() => window.loom.commands().includes('zoomPane')), 'the zoomPane command is in the command list (command palette)');
    check(await page.evaluate(() => window.loom.command('zoomPane')) !== false, 'command 放大 / 还原当前窗格 runs on a split tab');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom from the command');
    check(await page.evaluate(() => window.loom.command('zoomPane')) !== false, 'the command toggles back');
    await until(`__loom.term.zoomedPane() === null`, 'restored by the command');
    // The default key is only a default: a custom shortcut (设置 › 键盘) drives the same command.
    check(await page.evaluate(() => window.loom.commands().includes('zoomPane') && !!document.body), 'zoomPane is a registered command, so 设置 › 键盘 can rebind it');
    await page.evaluate(async () => {
      __loom.app.settings.customShortcuts = { zoomPane: 'Mod+Alt+z' };
      (await import('/js/custom-shortcuts.js')).applyStoredShortcuts();
    });
    await page.keyboard.press('Meta+Alt+z');
    await until(`__loom.term.zoomedPane() !== null`, 'the custom shortcut zooms');
    await page.keyboard.press('Meta+Shift+Enter');
    check((await zoomedKey()) !== null, 'after rebinding, the old default key no longer toggles');
    await page.keyboard.press('Meta+Alt+z');
    await until(`__loom.term.zoomedPane() === null`, 'the custom shortcut restores');
    await page.evaluate(async () => {
      __loom.app.settings.customShortcuts = {};
      (await import('/js/custom-shortcuts.js')).applyStoredShortcuts();
    });
    check(true, 'a custom shortcut (⌘⌥Z) zooms and restores through the same command');

    // --- the file pane (an editor-type pane): double-click its header bar ---
    await dblclickHead(fKey);
    await until(`__loom.term.zoomedPane() !== null`, 'zoom the file pane');
    await settle();
    let fz = await rectOfKey(fKey);
    check((await zoomedKey()) === fKey && fills(fz, area, barH), 'double-click on the file pane header zooms it over the whole tab');
    await bothThemes('file-zoomed');
    await dblclickHead(fKey);
    await until(`__loom.term.zoomedPane() === null`, 'restore the file pane');
    check(near((await rectOfKey(fKey)).h, before.file.h), 'the file pane is back in its slot');

    // --- tab switch and reload ---
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom before switching tabs');
    await tabEl(tAgent).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active === ${JSON.stringify(tAgent)}`, 'other tab on screen');
    await tabEl(t1).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active === ${JSON.stringify(t1)}`, 'back on the split tab');
    await settle();
    check((await zoomedKey()) !== null && await zoomClass(), 'a tab switch keeps the zoom of the tab');
    await reload();
    check((await zoomedKey()) === null && !(await zoomClass()), 'a reload starts unzoomed (view state is not persisted)');
    check(await treesJSON() === trees0, 'the saved split layout survives the reload unchanged');

    // --- a new pane, ⌘⌥←, closing the zoomed pane end the zoom ---
    await tabEl(t1).click();
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), s2.id);
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom before the new pane');
    await page.keyboard.press('Meta+d');
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(t1)})).length === 4`, 'a new pane split in');
    await settle();
    check((await zoomedKey()) === null && !(await zoomClass()), 'a new pane in the tab ends the zoom (it is not hidden behind the bar)');
    const shownNow = await allShown(t1);
    check(shownNow, 'all four panes are on screen');
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), s1.id);
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom before ⌘⌥→');
    await page.keyboard.press('Meta+Alt+ArrowRight');
    await until(`__loom.term.zoomedPane() === null`, '⌘⌥→ leaves the zoom');
    await until(`(() => {
      const p = __loom.term.focusedPane();
      return p?.id !== ${JSON.stringify(s1.id)} && p?.el.contains(document.activeElement);
    })()`, 'neighbour has keyboard focus');
    check(true, 'moving the focus to a neighbour pane leaves the zoom');
    // Closing the zoomed pane shows the rest.
    const gone = await page.evaluate(() => __loom.term.focusedPane().key);
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom before closing');
    await page.evaluate((k) => __loom.term.closePane(k, { ask: false }), gone);
    await settle();
    check((await zoomedKey()) === null && await allShown(t1), 'closing the zoomed pane ends the zoom and shows the remaining panes');
    // A single pane has nothing to zoom.
    await tabEl(tAgent).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active === ${JSON.stringify(tAgent)}`, 'single-pane tab');
    check(await page.evaluate(() => window.loom.command('zoomPane')) === false && (await zoomedKey()) === null, 'a tab with one pane cannot be zoomed');
    // A pane joining the tab by another route than ⌘D (a tab docked into it) also ends the zoom.
    await tabEl(t1).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active === ${JSON.stringify(t1)}`, 'split tab again');
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() !== null`, 'zoom before docking a tab');
    await openTabMenu(tAgent);
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(t1)})).includes(${JSON.stringify(agentKey)})`, 'the Agent pane joined the tab');
    await settle();
    check((await zoomedKey()) === null && await allShown(t1) && await onScreen(agentKey), 'a tab docked into the zoomed tab ends the zoom and the new pane is shown');
    // A hidden pane that closes keeps the zoom; the Agent's browser joining the tab ends it.
    const leavesNow = await page.evaluate(([c, t]) => __loom.term.leafKeysOf(__loom.app.ui.contexts[c].tabs.find((x) => x.id === t)), [ctx, t1]);
    const other = leavesNow.find((k) => k !== agentKey && k.startsWith('terminal:'));
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), agent.id);
    await until(`document.activeElement?.closest?.('.pane')?.dataset.pane === ${JSON.stringify(agentKey)}`, 'the Agent pane is focused');
    await page.keyboard.press('Meta+Shift+Enter');
    await until(`__loom.term.zoomedPane() === ${JSON.stringify(agentKey)}`, 'zoom the Agent pane');
    await page.evaluate((k) => __loom.term.closePane(k, { ask: false }), other);
    await until(`!document.querySelector('.pane[data-pane="${other}"]')`, 'the hidden pane closed');
    await settle();
    check((await zoomedKey()) === agentKey && await zoomClass() && (await rectOfKey(agentKey)).w > area.w - 4, 'closing a hidden pane keeps the zoom on the pane the user is working in');
    await cli('open', url('two'));
    await until(`__loom.browser._debug.panes.size === 1`, 'the Agent opened a browser');
    await settle();
    const joined = await page.evaluate(() => { const p = [...__loom.browser._debug.panes.values()][0]; return { shown: p.el.offsetParent !== null, w: p.el.getBoundingClientRect().width }; });
    check((await zoomedKey()) === null && !(await zoomClass()) && joined.shown && joined.w > 100, 'a browser joining the tab ends the zoom and is shown');
    // ⌘⇧↩ is also the Agent composer's 插话: in the composer the key stays the composer's.
    await page.evaluate((i) => __loom.term.paneOf(i).focus(), agent.id);
    await until(`document.activeElement?.closest?.('.pane')?.dataset.pane === ${JSON.stringify(agentKey)}`, 'the Agent pane is focused for the composer');
    await page.keyboard.press('Meta+Shift+M');
    await until(`!!document.querySelector('.pane[data-pane="${agentKey}"] textarea.dq-input')`, 'the composer opened');
    await page.evaluate((k) => {
      const ta = document.querySelector(`.pane[data-pane="${k}"] textarea.dq-input`);
      window.__composerSaw = 0;
      ta.addEventListener('keydown', (e) => { if (e.key === 'Enter' && e.shiftKey && e.metaKey) window.__composerSaw++; });
      ta.focus();
    }, agentKey);
    await page.keyboard.press('Meta+Shift+Enter');
    await pause(300);
    check(await page.evaluate(() => window.__composerSaw) === 1 && (await zoomedKey()) === null && await page.evaluate(() => document.activeElement?.matches('textarea.dq-input')), '⌘⇧↩ typed in the Agent composer reaches the composer (插话) and does not zoom');
    await page.evaluate((k) => document.querySelector(`.pane[data-pane="${k}"] textarea.dq-input`)?.blur(), agentKey);

    check(errors.length === 0, 'no page errors: ' + errors.join('; '));
    results.push({ engine, checks: checks.length, ok: true });
  } catch (e) {
    results.push({ engine, checks: checks.length, ok: false, error: e.stack });
    console.error(e.stack);
    process.exitCode = 1;
  } finally {
    let stopped = false;
    await disposeAll([
      () => clearInterval(beat),
      () => new Promise(resolve => {
        if (!host || host.readyState === 3) return resolve();
        host.addEventListener('close', resolve, { once: true });
        host.close();
      }),
      () => context?.close(),
      () => browser?.close(),
      () => fixture?.listening ? new Promise((resolve, reject) => fixture.close(error => error ? reject(error) : resolve())) : undefined,
      async () => { const owned = recordOwned(env); run('stop'); await stopOwned(owned, env); stopped = true; },
      () => { if (stopped && !argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true }); },
    ]);
    if (argv.includes('--keep')) console.log('private fixture:', base);
  }
}
console.log(JSON.stringify(results, null, 2));
