#!/usr/bin/env node
// 取消拆分 (feat/unsplit-panes). Real loomd/ptyd + real Chromium/WebKit; only
// the AppKit browser bridge is replaced (each native page is a real browser
// page against a local HTTP fixture, as in e2e-browser-sessions.mjs). Every
// daemon, terminal, browser profile and file belongs to a private HOME.
//
//   node web/dev/e2e-unsplit-panes.mjs [--loomd <path>] [--both | --engine webkit] [--shots <dir>] [--keep]
//
// 1. terminals: two shells in one tab leave it without a PID change and keep
//    taking input; the new tab sits right after the old one; the item is
//    greyed out when nothing is split; reload keeps it; the panes join again
//    (right / below); 全部取消拆分 and the commands.
// 2. an Agent's session browser: leaves the split next to its terminal, keeps
//    its top-level tab and binding (the Agent's next open lands in the same
//    page), reload keeps it, and it can be put back beside the terminal.
// 3. every pane head in a split tab carries a small close ✕ that runs the same
//    close as 「关闭窗格」 ⌘W (confirmation, focus, fill); a lone pane has none.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, chromePath, opt } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [opt(argv, '--engine', 'chromium')];
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/unsplit'));
fs.mkdirSync(shots, { recursive: true });
const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
const quote = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
const results = [];

for (const engine of engines) {
  const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `argo-unsplit-${engine}-`)));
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
    const ws = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), 'Unsplit panes', [project]);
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
      window.loomNative = { hostID: 'unsplit-fixture' };
      window.__nativeMessages = [];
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
    send({ type: 'grant', token: 'g_unsplit', workspace: ws.id });
    await next('grantState', (m) => m.active);
    beat = setInterval(() => send({ type: 'heartbeat', token: 'g_unsplit', workspace: ws.id }), 4000);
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
    page.on('pageerror', (e) => { if (!(unloading && engine === 'webkit' && /due to access control checks/.test(e.message))) errors.push(e.message); if (!(unloading && engine === 'webkit' && /due to access control checks/.test(e.message))) errors.push(e.message); });
    await page.goto(origin + '/?t=' + token);
    const until = async (js, label, arg) => {
      for (const end = Date.now() + 20000; Date.now() < end; await pause(25)) { if (await page.evaluate(js, arg)) return; }
      throw new Error('timeout: ' + label);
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
    const layoutMenu = async () => { await page.locator('button[aria-label="窗格布局"]').click(); await until(`!!document.querySelector('[role="menu"]')`, 'layout menu'); };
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

    // ================= 1. terminals =================
    console.log(`${engine}: 1. terminals`);
    const t1 = await tabOfTerm(s1.id), t2 = await tabOfTerm(s2.id), tAgent = await tabOfTerm(agent.id);
    check(new Set([t1, t2, tAgent]).size === 3, 'start: a tab per terminal');
    const pidA0 = await shellPid(s1.id, 'a0'), pidB0 = await shellPid(s2.id, 'b0');
    check(pidA0 !== pidB0, `shell pids ${pidA0} / ${pidB0}`);

    // Nothing is split: the entries are greyed out, with the reason.
    await openTabMenu(t1);
    check(await disabled(/^取消拆分/) && await disabled(/^全部取消拆分/), 'a tab with one pane: 取消拆分 / 全部取消拆分 are greyed out');
    check(await menuItem(/^取消拆分/).getAttribute('title') === '当前标签只有一个窗格', 'the grey entry says why');
    // The tab menu of the tab on screen cannot dock it into itself.
    check(await disabled(/^拆分到当前标签右侧/), 'a tab cannot split into itself');
    await closeMenus();
    check(await page.evaluate(() => window.loom.command('unsplitPane')) === false, 'command 取消拆分 is not available without a split');

    // Put the two shells in one tab: 拆分到当前标签右侧 on the other shell's tab.
    await tabEl(t1).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active === ${JSON.stringify(t1)}`, 'tab 1 on screen');
    await openTabMenu(t2);
    check(!(await disabled(/^拆分到当前标签右侧/)), 'another tab can split into the tab on screen');
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.length === 2`, 'tab 2 joined tab 1');
    let lay = await layout();
    check(same(lay.map((t) => t.id), [t1, tAgent]) && same(lay[0].panes, ['terminal:' + s1.id, 'terminal:' + s2.id]), 'both shells are one tab, the second on the right');
    check((await split(s1.id, s2.id)).sameSplit && (await split(s1.id, s2.id)).right, 'they are side by side on screen');
    await shot('01-two-shells-split');

    // 取消拆分 from the tab menu.
    await openTabMenu(t1);
    check(!(await disabled(/^取消拆分/)) && !(await disabled(/^全部取消拆分/)), 'a split tab: both entries are enabled');
    await shot('02-tab-menu');
    await menuItem(/^取消拆分/).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.length === 3`, 'the pane left');
    lay = await layout();
    check(same(lay.map((t) => t.panes.length), [1, 1, 1]) && lay[0].id === t1 && lay[0].panes[0] === 'terminal:' + s1.id && lay[1].panes[0] === 'terminal:' + s2.id && lay[2].id === tAgent,
      'the focused pane became a tab right after the old one (before the Agent tab)');
    check(same(await stripOrder(), lay.map((t) => t.id)), 'the tab strip shows the same order');
    check(await activeTabId() === lay[1].id, 'the new tab is on screen');
    const pidA1 = await typedPid(s2.id, 'b1');
    await tabEl(t1).click();
    const pidB1 = await typedPid(s1.id, 'a1');
    check(pidA1 === pidB0 && pidB1 === pidA0, `both shells kept their PIDs (${pidB1} / ${pidA1}) and take keyboard input`);
    await shot('03-unsplit');

    // The layout is saved: reload keeps it, the shells are the same processes.
    await reload();
    lay = await layout();
    check(same(lay.map((t) => t.panes.length), [1, 1, 1]) && lay[0].panes[0] === 'terminal:' + s1.id && lay[1].panes[0] === 'terminal:' + s2.id, 'reload keeps the unsplit layout');
    check(await shellPid(s1.id, 'a2') === pidA0 && await shellPid(s2.id, 'b2') === pidB0, 'after reload the shells are still the same processes');

    // Put them back, below this time.
    await tabEl(lay[0].id).click();
    await openTabMenu(lay[1].id);
    await menuItem(/^拆分到当前标签下方/).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.length === 2`, 'joined below');
    check((await split(s1.id, s2.id)).below && (await split(s1.id, s2.id)).sameSplit, 'the pane comes back below');
    // A third pane by the layout menu, then everything out at once.
    await layoutMenu();
    await menuItem(/^向右拆分/).click();
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs[0]).length === 3`, 'third pane');
    const reading = (await layout())[0].panes;
    await shot('04-three-panes');
    await layoutMenu();
    check(!(await disabled(/^全部取消拆分/)), 'layout menu: 全部取消拆分 is enabled with three panes');
    await shot('05-layout-menu');
    await menuItem(/^全部取消拆分/).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.length === 4`, 'every pane has a tab');
    lay = await layout();
    check(lay.slice(0, 3).every((t) => t.panes.length === 1) && same(lay.slice(0, 3).map((t) => t.panes[0]), reading) && lay[3].id === tAgent, 'every pane is a tab, in the tree\'s reading order, before the Agent tab');
    await shot('06-unsplit-all');
    const alive = await Promise.all([s1.id, s2.id].map((id) => api('GET', '/api/terminals/' + id)));
    check(alive.every((t) => t.alive), 'no terminal was ended');
    await reload();
    check(same((await layout()).slice(0, 3).map((t) => t.panes[0]), reading), 'reload keeps 全部取消拆分');
    // The commands: join two, then the palette command takes the focused pane out.
    lay = await layout();
    await tabEl(lay[0].id).click();
    await openTabMenu(lay[1].id);
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.length === 3`, 'joined for the command');
    check(await page.evaluate(() => window.loom.command('unsplitPane')) !== false, 'command 取消拆分 runs with a split');
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.length === 4`, 'the command moved the pane out');
    check(await page.evaluate(() => window.loom.commands().includes('unsplitPane') && window.loom.commands().includes('unsplitAllPanes')), 'both commands are in the command list (command palette)');

    // ================= 2. an Agent's session browser =================
    console.log(`${engine}: 2. Agent browser`);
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
    const directory = () => api('GET', '/api/browser/tabs?ws=' + ws.id);
    // Is the browser on screen next to the Agent's terminal (one real split), and which top-level tab is it in?
    const beside = () => page.evaluate((term) => {
      const p = [...__loom.browser._debug.panes.values()][0], t = __loom.term.paneOf(term);
      return { shared: !!t.el.closest('.split')?.contains(p.el), ownTab: __loom.term.tabOfPane(p.key)?.id, termTab: __loom.term.tabOfPane(t.key)?.id, panes: __loom.browser._debug.panes.size };
    }, agent.id);
    await tabEl(tAgent).click();
    const first = (await cli('open', url('one'))).tab;
    await until(`__loom.browser._debug.panes.size === 1`, 'browser pane');
    await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !!p.el.closest('.split'); })()`, 'browser beside the terminal');
    let b = await beside();
    const tabsBefore = (await layout()).length;
    check(b.shared && b.ownTab === b.termTab, 'the Agent browser and terminal share one real split tab');
    await shot('07-agent-browser-beside');

    // Focus the browser so 取消拆分 moves that pane, not its terminal.
    await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].focus());
    await pause(100);
    await layoutMenu();
    check(!(await disabled(/^取消拆分/)), 'a terminal with its browser beside it counts as split');
    await menuItem(/^取消拆分/).click();
    await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !p.el.closest('.split'); })()`, 'browser left the terminal');
    b = await beside();
    const browserTab = b.ownTab;
    check(!b.shared && b.ownTab !== b.termTab && b.termTab === tAgent && (await layout()).length === tabsBefore + 1, '取消拆分 moves the browser to exactly one independent top-level tab');
    await shot('08-agent-browser-unsplit');
    // Straight to a reload, with nothing else saving the layout in between.
    await reload();
    await until(`__loom.browser._debug.panes.size === 1`, 'browser pane after an immediate reload');
    await tabEl(tAgent).click();
    await pause(300);
    check(!(await beside()).shared && (await beside()).ownTab === browserTab, 'a reload right after 取消拆分 keeps the independent browser tab');
    await layoutMenu();
    check(await disabled(/^取消拆分/), 'nothing is split any more: greyed out again');
    await closeMenus();

    // The binding is untouched: the Agent's next open goes to the same page of
    // the same independent tab and never pulls it back beside the terminal.
    const again = (await cli('open', url('two'))).tab;
    const dir = await directory();
    check(again.id === first.id && again.group === first.group && dir.groups.length === 1 && dir.tabs.length === 1, 'the Agent\'s next open lands in the same page and the same browser group');
    b = await beside();
    check(b.panes === 1 && b.ownTab === browserTab && !b.shared, 'activity keeps one independent browser pane');
    await reload();
    await until(`__loom.browser._debug.panes.size === 1`, 'browser pane after reload');
    await tabEl(tAgent).click();
    await pause(300);
    b = await beside();
    check(!b.shared && b.ownTab === browserTab, 'reload keeps the user-chosen independent layout');
    check((await cli('open', url('three'))).tab.group === first.group, 'after reload the Agent still opens in the same browser group');

    // Back beside the terminal: the tab menu of the browser's tab.
    await tabEl(tAgent).click();
    await openTabMenu(browserTab);
    check(!(await disabled(/^拆分到当前标签右侧/)), 'the browser tab can split into the tab on screen');
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !!p.el.closest('.split'); })()`, 'browser beside the terminal again');
    b = await beside();
    check(b.shared && b.ownTab === b.termTab && (await layout()).length === tabsBefore, 'the browser returns to the terminal\'s real tree and its empty tab disappears');
    await shot('09-agent-browser-resplit');
    const rebound = (await cli('open', url('four'))).tab;
    check(rebound.group === first.group && (await directory()).groups.length === 1 && (await beside()).panes === 1, 'the Agent\'s open still lands in the same browser group after the re-split');
    // Out again: subsequent activity respects that explicit layout too.
    await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].focus());
    await pause(100);
    await openTabMenu(tAgent);
    await menuItem(/^取消拆分/).click();
    await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !p.el.closest('.split'); })()`, 'browser out again');
    b = await beside();
    check(!b.shared && b.ownTab !== b.termTab && (await cli('open', url('five'))).tab.group === first.group, 'unsplit again: own tab, same binding');
    check((await beside()).panes === 1 && !(await beside()).shared, 'the next open does not pull it back');

    // Explicit layout choices must survive catalog and reload whether the
    // browser itself or its associated terminal was moved out of the split.
    const catalogPulse = async () => {
      const catalog = await directory();
      await page.evaluate(({ catalog, ws }) => __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: catalog.tabs, groups: catalog.groups }), { catalog, ws: ws.id });
    };
    const freshBrowser = async (name) => {
      await page.evaluate(() => {
        const p = [...__loom.browser._debug.panes.values()][0];
        return __loom.term.closePane(p.key, { ask: false });
      });
      await until(`__loom.browser._debug.panes.size === 0`, 'previous browser closed for a fresh default');
      await cli('open', url(name));
      await until(`__loom.browser._debug.panes.size === 1 && !!([...__loom.browser._debug.panes.values()][0].el.closest('.split'))`, 'fresh default terminal and browser split');
    };
    const independentChoice = () => page.evaluate((term) => {
      const p = [...__loom.browser._debug.panes.values()][0], t = __loom.term.paneOf(term);
      return { detached: p.st.detached === true, ownTab: __loom.term.tabOfPane(p.key)?.id, termTab: __loom.term.tabOfPane(t.key)?.id,
        shared: !!t.el.closest('.split')?.contains(p.el), panes: __loom.browser._debug.panes.size };
    }, agent.id);
    const reSplitBrowser = async () => {
      const current = await beside();
      if (current.shared && current.ownTab === current.termTab) return;
      await tabEl(current.termTab).click();
      await openTabMenu(current.ownTab);
      await menuItem(/^拆分到当前标签右侧/).click();
      await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !!p.el.closest('.split'); })()`, 'browser rejoined for the next explicit choice');
    };

    // 2a. Move the terminal out, not the browser. The browser left behind is
    // part of the user's choice and must not be restored on the next catalog.
    await freshBrowser('choice-unsplit-terminal');
    await page.evaluate((term) => __loom.term.paneOf(term).focus(), agent.id);
    await layoutMenu();
    await menuItem(/^取消拆分/).click();
    const afterUnsplit = await independentChoice();
    check(afterUnsplit.ownTab !== afterUnsplit.termTab && !afterUnsplit.shared, 'unsplit terminal initially separates the browser: ' + JSON.stringify(afterUnsplit));
    await catalogPulse();
    check((await independentChoice()).detached && !(await independentChoice()).shared && (await independentChoice()).ownTab !== (await independentChoice()).termTab, 'unsplit terminal marks the remaining browser as an explicit independent choice');
    await reload();
    check((await independentChoice()).detached && !(await independentChoice()).shared && (await independentChoice()).ownTab !== (await independentChoice()).termTab, 'unsplit terminal keeps two independent tabs after reload');

    // 2b. Put the browser first in the real tree, then unsplit all. The first
    // browser leaf remains in src; it needs the same persisted choice as moved leaves.
    await freshBrowser('choice-unsplit-all-first');
    await page.evaluate(async (term) => {
      const { movePane } = await import('/js/tabdrag-model.js');
      const { removeEven } = await import('/js/split-model.js');
      const { saveUiNow } = await import('/js/state.js');
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx], home = __loom.term.tabOfPane(__loom.term.paneOf(term).key);
      const browserKey = [...__loom.browser._debug.panes.values()][0].key;
      const m = movePane(c.tabs, browserKey, { kind: 'pane', tabId: home.id, key: 'terminal:' + term, edge: 'left' }, { keyOf: __loom.term.paneKey, remove: removeEven, newTab: null });
      if (!m) throw new Error('cannot place browser first in the real tree');
      c.tabs.splice(0, c.tabs.length, ...m.tabs);
      saveUiNow();
    }, agent.id);
    await until(`__loom.term.leafKeysOf(__loom.term.tabOfPane(__loom.term.paneOf(${JSON.stringify(agent.id)}).key))[0].startsWith('browser:')`, 'browser is the first leaf before unsplit all');
    await layoutMenu();
    await menuItem(/^全部取消拆分/).click();
    await catalogPulse();
    check((await independentChoice()).detached && !(await independentChoice()).shared && (await independentChoice()).ownTab !== (await independentChoice()).termTab, 'unsplit all preserves the first browser leaf as an explicit choice');
    await reload();
    check((await independentChoice()).detached && !(await independentChoice()).shared && (await independentChoice()).ownTab !== (await independentChoice()).termTab, 'unsplit all keeps the first browser independent after reload');

    // 2c. Drag the terminal's sidebar row to the strip. dropRow must preserve
    // the remaining browser's choice just like the menu-driven unsplit paths.
    await freshBrowser('choice-sidebar-strip');
    await tabEl(tAgent).click();
    const row = await page.locator(`.agent-row[data-id="agent:${agent.id}"]`).boundingBox();
    const firstTab = await page.locator('#center .tab').first().boundingBox();
    if (!row || !firstTab) throw new Error('sidebar row or tab strip unavailable');
    await page.mouse.move(row.x + row.width / 2, row.y + row.height / 2);
    await page.mouse.down();
    await page.mouse.move(firstTab.x + 6, firstTab.y + firstTab.height / 2, { steps: 12 });
    await page.mouse.up();
    const afterStrip = await independentChoice();
    check(afterStrip.ownTab !== afterStrip.termTab && !afterStrip.shared, 'sidebar drag initially separates the browser: ' + JSON.stringify(afterStrip));
    await catalogPulse();
    check((await independentChoice()).detached && !(await independentChoice()).shared && (await independentChoice()).ownTab !== (await independentChoice()).termTab, 'sidebar strip drop preserves the remaining browser as an explicit choice');
    await reload();
    check((await independentChoice()).detached && !(await independentChoice()).shared && (await independentChoice()).ownTab !== (await independentChoice()).termTab, 'sidebar strip drop keeps the browser independent after reload');
    await reSplitBrowser();
    check((await beside()).shared, 'an explicit later merge still rejoins the same terminal and browser');
    await layoutMenu();
    await menuItem(/^取消拆分/).click();
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.every((t) => __loom.term.leafKeysOf(t).length === 1)`, 'explicit choice restored before pane close checks');

    // ================= 3. pane close ✕ =================
    console.log(`${engine}: 3. pane close buttons`);
    const closeX = (paneKey) => page.locator(`.pane[data-pane=${JSON.stringify(paneKey)}] .pane-close-x`);
    const visibleCloseX = () => page.evaluate(() => [...document.querySelectorAll('.pane-close-x:not([hidden])')].length);
    // A lone pane never shows the ✕: closing it is the tab strip's job.
    await until(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.every((t) => __loom.term.leafKeysOf(t).length === 1)`, 'every tab holds one pane again');
    check(await visibleCloseX() === 0, 'a tab with one pane shows no close ✕');
    // Join the two shells again; now each pane head has the small ✕.
    const shellTabs = await layout();
    const tShell1 = shellTabs.find((t) => t.panes.includes('terminal:' + s1.id)).id;
    const tShell2 = shellTabs.find((t) => t.panes.includes('terminal:' + s2.id)).id;
    await tabEl(tShell1).click();
    await openTabMenu(tShell2);
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(tShell1)})).length === 2`, 'shells joined for the ✕');
    await until(`[...document.querySelectorAll('.term-tabview:not([hidden]) .pane-term')].every((p) => !p.querySelector('.pane-close-x')?.hidden)`, 'both terminal heads show the ✕');
    check(await visibleCloseX() === 2, 'two panes → two visible close ✕');
    // A split terminal never stays headless: it gets a full-height compact
    // header. The heads align across panes, and each ✕ sits entirely above its
    // xterm screen instead of floating over the first output row.
    const headInfo = await page.evaluate(() => {
      const panes = [...document.querySelectorAll('.term-tabview:not([hidden]) .pane-term')];
      const heads = panes.map((p) => p.querySelector('.pane-head').getBoundingClientRect());
      const headTops = heads.map((r) => Math.round(r.top));
      const headHeights = heads.map((r) => Math.round(r.height));
      const overlaps = panes.map((p) => {
        const x = p.querySelector('.pane-close-x').getBoundingClientRect();
        const screen = p.querySelector('.xterm-screen')?.getBoundingClientRect();
        const head = p.querySelector('.pane-head').getBoundingClientRect();
        return screen ? { xBottom: Math.round(x.bottom), screenTop: Math.round(screen.top), clearsFirstRow: x.bottom <= screen.top + 1, rightGap: Math.round(head.right - x.right) } : null;
      });
      return {
        headless: panes.filter((p) => p.classList.contains('headless')).length,
        aligned: new Set(headTops).size === 1,
        realHeads: headHeights.every((hgt) => hgt >= 24),
        headTops, headHeights, overlaps,
      };
    });
    check(headInfo.headless === 0, 'no split terminal stays headless — a compact header replaces the overlay: ' + JSON.stringify(headInfo));
    check(headInfo.aligned && headInfo.realHeads, 'every pane head is full-height and top-aligned: ' + JSON.stringify({ headTops: headInfo.headTops, headHeights: headInfo.headHeights }));
    check(headInfo.overlaps.every((o) => o?.clearsFirstRow), 'each ✕ clears the xterm screen first row (no overlay over text): ' + JSON.stringify(headInfo.overlaps));
    // Every ✕ sits at its head's right edge, whether or not the head has a
    // growing item (a split headless terminal shows only its name).
    check(headInfo.overlaps.every((o) => o && o.rightGap <= 12) && new Set(headInfo.overlaps.map((o) => o.rightGap)).size === 1, 'each ✕ is pinned to its head\'s right edge: ' + JSON.stringify(headInfo.overlaps));
    const xMeta = await page.evaluate(() => {
      const b = document.querySelector('.term-tabview:not([hidden]) .pane-term .pane-close-x');
      return { label: b.getAttribute('aria-label'), title: b.title, tag: b.tagName, tabIndex: b.tabIndex };
    });
    check(xMeta.tag === 'BUTTON' && xMeta.label === '关闭窗格' && /^关闭窗格（.+）$/.test(xMeta.title) && xMeta.tabIndex === 0,
      'the ✕ is a keyboard-focusable button labelled 关闭窗格 with the shortcut in its tooltip: ' + JSON.stringify(xMeta));
    await shot('10-split-close-x');
    // The same split in the light look, then back to dark (settings → applyAppearance).
    await page.evaluate(() => { __loom.app.settings.uiAppearance = 'light'; __loom.bus.emit('settings', __loom.app.settings); });
    await until(`document.documentElement.getAttribute('data-theme') === 'light'`, 'light look applied');
    await shot('10b-split-close-x-light');
    await page.evaluate(() => { __loom.app.settings.uiAppearance = 'dark'; __loom.bus.emit('settings', __loom.app.settings); });
    await until(`document.documentElement.getAttribute('data-theme') === 'dark'`, 'dark look restored');

    // Clicking the ✕ is exactly 「关闭窗格」 ⌘W. A shell sitting at its prompt
    // closes without a question; one with a running process asks. Either way the
    // remaining pane fills the tab and takes focus, and the PTY really ends.
    await closeX('terminal:' + s2.id).click();
    await until(`!!document.querySelector('.dialog') || !__loom.term.paneOf(${JSON.stringify(s2.id)})`, 'the ✕ closes or asks, on the normal close-pane rule');
    if (await page.evaluate(() => !!document.querySelector('.dialog'))) {
      check(await page.evaluate(() => document.querySelector('.dialog').textContent.includes('无法恢复')), 'the question is the normal close-pane one');
      await page.evaluate(() => [...document.querySelectorAll('.dialog footer button')].find((x) => x.textContent === '结束并关闭').click());
    }
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(tShell1)})).length === 1`, 'the pane closed through its ✕');
    const remainKey = 'terminal:' + s1.id;
    check(await page.evaluate((k) => document.activeElement?.closest?.('.pane')?.dataset?.pane === k, remainKey), 'focus moved to the remaining pane');
    const s2Gone = await api('GET', '/api/terminals/' + s2.id).then(() => false).catch((e) => e.message.includes('404'));
    check(s2Gone, 'the ✕ really ended the shell (same path as ⌘W), not just unsplit it');
    check(await visibleCloseX() === 0, 'back to one pane: the ✕ hides again');
    // Back to a lone pane, a plain shell returns to headless (no empty strip).
    await until(`[...document.querySelectorAll('.term-tabview:not([hidden]) .pane-term')].every((p) => p.classList.contains('headless'))`, 'the lone shell goes headless again after the split ends');
    check(await page.evaluate(() => [...document.querySelectorAll('.term-tabview:not([hidden]) .pane-term')].every((p) => p.classList.contains('headless'))), 'the lone shell is headless again once the split ends');

    // A browser pane split beside a terminal shows the same ✕; recording keeps
    // its confirmation, reached through the pane's own close check (so ⌘W, the
    // tab ✕, the layout menu and this button all ask the same question).
    b = await beside();
    await tabEl(b.termTab).click();
    await openTabMenu(b.ownTab);
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`(() => { const p = [...__loom.browser._debug.panes.values()][0]; return !!p?.el.closest('.split') && !p.el.querySelector('.pane-close-x')?.hidden; })()`, 'the browser pane is split and shows its ✕');
    check(await page.evaluate(() => ![...document.querySelectorAll('.bw-pane .pane-close-x')].some((x) => x.hidden)), 'the browser pane carries the close ✕ (head or compact toolbar)');
    const recordingTab = await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].cur()?.id);
    check(!!recordingTab, 'the visible browser has a current page for recording');
    await page.evaluate(([w, tab]) => window.loom.browser({ type: 'demo', hostID: __loom.activeHostID(), ws: w, tab, active: true, count: 3 }), [ws.id, recordingTab]);
    await until(`__loom.browser._debug.recording?.count === 3 && __loom.browser._debug.recording.pane === [...__loom.browser._debug.panes.values()][0].key`, 'a demo is being recorded in the visible browser pane');
    await page.locator('.bw-pane .pane-close-x').click();
    await until(`!!document.querySelector('.dialog')`, 'the recording question');
    check(await page.evaluate(() => document.querySelector('.dialog').textContent.includes('已录 3 步')), 'closing the browser pane via ✕ asks first, naming the steps');
    await page.evaluate(() => [...document.querySelectorAll('.dialog footer button')].find((x) => x.textContent === '继续录制').click());
    await until(`!document.querySelector('.dialog')`, 'question closed');
    check((await beside()).panes === 1 && await page.evaluate(() => !!__loom.browser._debug.recording), '继续录制: the pane stays and the recording goes on');
    await page.locator('.bw-pane .pane-close-x').click();
    await until(`!!document.querySelector('.dialog')`, 'the recording question again');
    await page.evaluate(() => [...document.querySelectorAll('.dialog footer button')].find((x) => x.textContent === '结束录制并关闭窗格').click());
    await until(`__loom.browser._debug.panes.size === 0`, 'pane closed after the answer');
    check(true, '结束录制并关闭窗格: the ✕ closes through the same check as the layout menu');

    // A non-terminal info pane (Agent session): alone it has no ✕; split in,
    // its ✕ closes the view while the Agent keeps running.
    await page.evaluate((run) => __loom.bus.emit('open-agent', run), agent.agent.run);
    await until(`!!document.querySelector('.agent-session-pane')`, 'Agent session pane');
    check(await visibleCloseX() === 0, 'the session pane opens as its own lone tab: no ✕');
    await shot('11-session-pane-lone');
    const sessionKey = await page.evaluate(() => document.querySelector('.agent-session-pane').dataset.pane);
    const tSession = (await layout()).find((t) => t.panes.includes(sessionKey)).id;
    await tabEl(await tabOfTerm(agent.id)).click();
    await openTabMenu(tSession);
    await menuItem(/^拆分到当前标签右侧/).click();
    await until(`!document.querySelector('.agent-session-pane .pane-close-x')?.hidden`, 'the split session pane shows its ✕');
    await shot('12-session-pane-split-x');
    await closeX(sessionKey).click();
    await until(`!document.querySelector('.agent-session-pane')`, 'the session pane closed through its ✕');
    check((await api('GET', '/api/terminals/' + agent.id)).alive, 'closing the session view keeps the Agent running');

    // The floating terminal keeps its own 「放回原位置」; its borrowed pane's
    // head ✕ must never show inside the floating window.
    await page.evaluate((id) => __loom.term.paneOf(id).focus(), s1.id);
    await page.evaluate(() => window.loom.command('floatFocusedTerminal'));
    await until(`!!document.querySelector('.floating-terminal:not([hidden]) .xterm')`, 'the terminal entered the floating window');
    const floatX = await page.evaluate(() => {
      const x = document.querySelector('.floating-terminal .pane-close-x');
      const restore = document.querySelector('.floating-terminal [aria-label="关闭浮层并放回终端"]');
      return { hasX: !!x, xDisplay: x ? getComputedStyle(x).display : null, restoreVisible: !!restore && restore.getBoundingClientRect().width > 0 };
    });
    check(floatX.hasX && floatX.xDisplay === 'none', 'the pane ✕ is hidden inside the floating window: ' + JSON.stringify(floatX));
    check(floatX.restoreVisible, 'the floating window keeps its own 放回原位置 button');
    await page.locator('.floating-terminal [aria-label="关闭浮层并放回终端"]').click();
    await until(`document.querySelector('.floating-terminal')?.hidden`, 'the floating window closed and the pane returned');
    check(errors.length === 0, 'no page errors: ' + errors.join('; '));
    results.push({ engine, checks: checks.length, ok: true });
  } catch (e) {
    results.push({ engine, checks: checks.length, ok: false, error: e.stack });
    console.error(e.stack);
    process.exitCode = 1;
  } finally {
    clearInterval(beat);
    if (host && host.readyState !== 3) {
      const closed = new Promise((resolve) => host.addEventListener('close', resolve, { once: true }));
      host.close();
      await closed;
    }
    await context?.close();
    await browser?.close();
    if (fixture?.listening) await new Promise((resolve) => fixture.close(resolve));
    const owned = recordOwned(env);
    run('stop');
    const residual = await stopOwned(owned, env);
    if (residual.length) {
      const message = `private fixture processes remain: ${residual.join(',')}`;
      process.exitCode = 1;
      console.error(message);
      const result = results.find((x) => x.engine === engine);
      if (result) { result.ok = false; result.error = message; }
    }
    if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
    else console.log('private fixture:', base);
  }
}
console.log(JSON.stringify(results, null, 2));
