#!/usr/bin/env node
// Real loomd/ptyd + real Chromium/WebKit. Only the AppKit bridge is replaced:
// each native page runs in a real browser page against a local HTTP fixture.
// All daemons, terminals, browser profiles and files belong to a private HOME.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { observePageExceptions } from './page-engine.mjs';

const argv = process.argv.slice(2);
const option = (key, fallback) => argv.includes(key) ? argv[argv.indexOf(key) + 1] : fallback;
const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [option('--engine', 'chromium')];
const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
const quote = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
const results = [];
const shots = path.resolve(option('--shots', '/tmp/argo-verify-1110/browser-sessions'));
fs.mkdirSync(shots, { recursive: true });

for (const engine of engines) {
  const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `argo-browser-session-${engine}-`)));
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
  const checks = [], diagnostics = [];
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
    const ws = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), 'Browser sessions', [project]);
    const ctx = 'root:' + project;
    const a = await api('POST', '/api/agents', { ws: ws.id, cwd: project, context: ctx, profile: 'FakeClaude', cols: 100, rows: 30 });
    const b = await api('POST', '/api/agents', { ws: ws.id, cwd: project, context: ctx, profile: 'FakeClaude', cols: 100, rows: 30 });
    const manual = await api('POST', '/api/terminals', { ws: ws.id, cwd: project, context: ctx, command: [path.join(bin, 'fakeclaude')], cols: 100, rows: 30 });
    browser = engine === 'webkit'
      ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: process.env.LOOM_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    await context.addInitScript(() => {
      Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' });
      window.loomNative = { hostID: 'browser-session-fixture' };
      window.__nativeMessages = [];
      window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__nativeMessages.push(m); window.__toHost?.(m); } } } };
    });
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
    send({ type: 'grant', token: 'g_sessions', workspace: ws.id });
    await next('grantState', (m) => m.active);
    beat = setInterval(() => send({ type: 'heartbeat', token: 'g_sessions', workspace: ws.id }), 4000);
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
    // WPE reports caught fetch failures during reload as pageerror too.
    // Retain those diagnostics and assert the shared native uncaught events.
    page.on('pageerror', (e) => diagnostics.push(e.stack || e.message));
    page.on('crash', () => errors.push('browser page crashed'));
    await observePageExceptions(page, ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
    await page.goto(origin + '/?t=' + token);
    const until = async (js, label) => {
      for (const end = Date.now() + 15000; Date.now() < end; await pause(25)) { if (await page.evaluate(js)) return; }
      throw new Error('timeout: ' + label);
    };
    await until(`!!window.__loom?.app.wsId && !!__loom.term.paneOf(${JSON.stringify(a.id)}) && !!__loom.term.paneOf(${JSON.stringify(b.id)})`, 'workspace terminals');
    const terminalTopID = await page.evaluate((id) => __loom.term.tabOfPane(__loom.term.paneOf(id).key).id, a.id);
    const terminalTitle = await page.locator(`.tab[data-tab="${terminalTopID}"] .label`).textContent();
    await page.locator(`.tab[data-tab="${terminalTopID}"]`).click();
    await page.evaluate((id) => __loom.term.paneOf(id).focus(), a.id);
    await pause(100);
    const topCount = () => page.evaluate((c) => __loom.app.ui.contexts[c].tabs.length, ctx);
    const browserTopCount = () => page.evaluate((c) => __loom.app.ui.contexts[c].tabs.filter((t) => __loom.term.leafKeysOf(t).some((k) => k.startsWith('browser:'))).length, ctx);
    const initialTopCount = await topCount();
    const cli = async (agent, ...args) => {
      const id = agent.agent?.run || agent.id, command = path.join(privateHome, 'cmd-' + id);
      fs.rmSync(command + '.out', { force: true });
      // Drop the terminal env in the manual case: the real gate must recover
      // its identity from ancestry rather than UI selection or a supplied id.
      const prefix = agent.agent ? [] : ['env', '-u', 'LOOM_TERMINAL_ID'];
      fs.writeFileSync(command + '.new', [...prefix, path.join(bin, 'argo-cli'), 'browser', '--json', '--workspace', ws.id, ...args].map(quote).join(' ') + '\n');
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
    const first = (await cli(a, 'open', url('one'))).tab;
    await until(`__loom.browser._debug.panes.size === 1 && [...__loom.browser._debug.panes.values()][0].cur()?.id === ${JSON.stringify(first.id)}`, 'first browser pane');
    const split = await page.evaluate((terminal) => {
      const t = __loom.term.paneOf(terminal), p = [...__loom.browser._debug.panes.values()][0];
      const a = t.el.getBoundingClientRect(), b = p.el.getBoundingClientRect();
      const terminalTab = __loom.term.tabOfPane(t.key), browserTab = __loom.term.tabOfPane(p.key);
      return {
        right: b.x >= a.right - 2 && b.width > 0 && a.width > 0,
        sameTab: terminalTab?.id === browserTab?.id,
        tree: __loom.term.leafKeysOf(terminalTab),
        terminalKey: t.key,
        browserKey: p.key,
        topCount: __loom.app.ui.contexts[t.ctx].tabs.length,
        active: __loom.app.ui.contexts[t.ctx].active,
        focused: document.activeElement?.closest?.('.pane')?.dataset?.pane || null,
      };
    }, a.id);
    check(split.right && split.sameTab, 'first open puts a real browser split on the right of the same session tab');
    check(split.topCount === initialTopCount && split.active === terminalTopID, 'first open adds no top-level tab and does not switch tabs');
    check(split.focused === split.terminalKey, 'automatic open preserves keyboard focus in the Agent terminal');
    check(split.tree.length === 2 && split.tree.includes(split.terminalKey) && split.tree.includes(split.browserKey), 'the persisted tree owns both panes exactly once');
    check(await page.locator(`.tab[data-tab="${terminalTopID}"] .n`).textContent() === '×2', 'the existing session tab displays ×2');
    check(await page.locator(`.tab[data-tab="${terminalTopID}"] .label`).textContent() === terminalTitle, 'the Agent terminal keeps its original tab and title');
    for (const appearance of ['dark', 'light']) {
      await page.evaluate((value) => { __loom.app.settings.uiAppearance = value; __loom.bus.emit('settings', __loom.app.settings); }, appearance);
      await until(`document.documentElement.getAttribute('data-theme') === ${JSON.stringify(appearance)}`, appearance + ' appearance');
      await page.screenshot({ path: path.join(shots, `${engine}-session-split-${appearance}.png`) });
    }
    const repeated = await directory();
    await page.evaluate(({ catalog, ws }) => {
      // A saved pre-group ×2 layout receives its binding on the next catalog.
      // Binding metadata must not move the browser out of its existing tree.
      [...__loom.browser._debug.panes.values()][0].st.group = '';
      __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: catalog.tabs, groups: catalog.groups });
    }, { catalog: repeated, ws: ws.id });
    check(await page.evaluate((top) => {
      const p = [...__loom.browser._debug.panes.values()][0];
      return p.st.group && __loom.term.tabOfPane(p.key)?.id === top && __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)).length === 2;
    }, terminalTopID), 'catalog group binding preserves an existing pre-group ×2 layout');
    await page.evaluate(({ catalog, activity }) => {
      for (let i = 0; i < 3; i++) {
        __loom.browser._debug.onEvent({ type: 'browserActivity', ...activity });
        __loom.browser._debug.onEvent({ type: 'tabs', ws: activity.ws, tabs: catalog.tabs, groups: catalog.groups });
      }
    }, { catalog: repeated, activity: { ws: ws.id, run: a.agent.run, terminal: a.id, session: `${ws.id}/run/${a.agent.run}`, group: first.group, tab: first.id, op: 'use' } });
    await pause(200);
    check(await page.evaluate((top) => {
      const panes = [...__loom.browser._debug.panes.values()];
      return panes.length === 1 && __loom.term.tabOfPane(panes[0].key)?.id === top && __loom.term.leafKeysOf(__loom.term.tabOfPane(panes[0].key)).length === 2;
    }, terminalTopID), 'repeated activity and catalog pushes create no pane and keep the same real split');
    for (const suffix of ['two', 'three']) {
      const opened = (await cli(a, 'open', url(suffix))).tab;
      check(opened.id === first.id && opened.group === first.group, `open ${suffix} reuses its current internal page`);
    }
    let d = await directory();
    check(d.tabs.length === 1 && d.groups.length === 1, 'three URLs leave one browser group and one internal page');
    check(await topCount() === initialTopCount, 'subsequent opens add neither a top-level tab nor another split');
    const second = (await cli(a, 'open', url('new'), '--new')).tab;
    check(second.id !== first.id && second.group === first.group, '--new creates a second internal page in the same browser group');
    await until(`document.querySelectorAll('.bw-pane .bw-tab').length === 2`, 'two page tabs');
    // Rename the browser while it shares the top-level tab with its terminal.
    await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].focus());
    await pause(100);
    const topID = terminalTopID;
    const top = page.locator(`.tab[data-tab="${topID}"]`);
    await top.dblclick();
    await page.locator('.tab-rename').fill('任务浏览器');
    await page.locator('.tab-rename').press('Enter');
    await until(`document.querySelector('.tab[data-tab="${topID}"] .label')?.textContent === '任务浏览器' && !document.querySelector('.tab-rename')`, 'rename saved');
    await cli(a, 'open', url('changed-title'));
    check((await directory()).groups[0].name === '任务浏览器', 'page navigation preserves the custom browser name');
    await page.reload();
    await until(`document.querySelector('.tab[data-tab="${topID}"] .label')?.textContent === '任务浏览器' && __loom.browser._debug.panes.size === 1`, 'name and pane restored after reload');
    check(await page.evaluate((top) => {
      const p = [...__loom.browser._debug.panes.values()][0];
      return __loom.term.tabOfPane(p.key)?.id === top && __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)).length === 2;
    }, topID), 'reload preserves the saved ×2 tree and browser name');
    await top.click({ button: 'right' });
    await page.getByRole('menuitem', { name: /^重命名/ }).click();
    await page.locator('.tab-rename').press('Escape');
    await until(`!document.querySelector('.tab-rename')`, 'context-menu rename cancelled');
    check(await top.locator('.label').textContent() === '任务浏览器', 'right-click rename uses the same editor and Escape preserves the name');

    // An explicit 取消拆分 moves the browser to its own tab. Later activity,
    // catalog updates and reloads must preserve that user-chosen layout.
    await page.evaluate(() => [...__loom.browser._debug.panes.values()][0].focus());
    await pause(100);
    const beforeUnsplit = await topCount();
    await top.click({ button: 'right' });
    await page.getByRole('menuitem', { name: '取消拆分', exact: true }).click();
    await until(`__loom.term.tabOfPane([...__loom.browser._debug.panes.values()][0].key)?.id !== ${JSON.stringify(terminalTopID)}`, 'browser explicitly unsplit');
    const browserTopID = await page.evaluate(() => __loom.term.tabOfPane([...__loom.browser._debug.panes.values()][0].key).id);
    check(await topCount() === beforeUnsplit + 1, 'explicit unsplit creates exactly one independent browser tab');
    const independent = (await cli(a, 'open', url('independent'))).tab;
    check(independent.id === second.id && independent.group === first.group, 'Agent activity keeps the unsplit browser group and current page');
    await page.reload();
    await until(`__loom.browser._debug.panes.size === 1 && !!__loom.term.paneOf(${JSON.stringify(a.id)})`, 'independent layout restored');
    check(await page.evaluate(({ browserTab, terminalTab, terminal }) => {
      const p = [...__loom.browser._debug.panes.values()][0];
      return __loom.term.tabOfPane(p.key)?.id === browserTab && __loom.term.tabOfPane(__loom.term.paneOf(terminal).key)?.id === terminalTab;
    }, { browserTab: browserTopID, terminalTab: terminalTopID, terminal: a.id }), 'reload preserves the explicit independent browser layout');

    const [nextA, firstB] = await Promise.all([cli(a, 'open', url('a-concurrent')), cli(b, 'open', url('b-concurrent'))]);
    d = await directory();
    check(d.groups.length === 2 && nextA.tab.group !== firstB.tab.group, 'concurrent Agents retain separate browser groups');
    await until(`__loom.browser._debug.panes.size === 2 && [...__loom.browser._debug.panes.values()].every((p) => p.tabsEl.querySelectorAll('[data-tab]').length === (p.st.group === ${JSON.stringify(first.group)} ? 2 : 1))`, 'second agent page tabs rendered');
    const ownPages = await page.evaluate(() => [...__loom.browser._debug.panes.values()].map((p) => ({ group: p.st.group, pages: [...p.tabsEl.querySelectorAll('[data-tab]')].map((e) => e.dataset.tab) })));
    check(ownPages.some((p) => p.group === first.group && p.pages.length === 2) && ownPages.some((p) => p.group === firstB.tab.group && p.pages.length === 1), 'each browser pane has only its own internal pages');
    check(await page.evaluate(({ aTab, bTerminal, aGroup, bGroup }) => {
      const panes = [...__loom.browser._debug.panes.values()];
      const pa = panes.find((p) => p.st.group === aGroup), pb = panes.find((p) => p.st.group === bGroup);
      const bt = __loom.term.paneOf(bTerminal);
      return __loom.term.tabOfPane(pa.key)?.id === aTab && __loom.term.tabOfPane(pb.key)?.id === __loom.term.tabOfPane(bt.key)?.id && __loom.term.leafKeysOf(__loom.term.tabOfPane(pb.key)).length === 2;
    }, { aTab: browserTopID, bTerminal: b.id, aGroup: first.group, bGroup: firstB.tab.group }), 'the second Agent splits its own session tab without pulling the first browser back');
    const beforeManual = await topCount();
    const manualFirst = (await cli(manual, 'open', url('manual'))).tab;
    const manualNext = (await cli(manual, 'open', url('manual-next'))).tab;
    check(manualFirst.id === manualNext.id && manualFirst.owner === 'terminal:' + manual.id, 'manual CLI without caller env is recovered from its terminal and reuses its page');
    await until(`__loom.browser._debug.panes.size === 3`, 'manual terminal browser pane');
    check(await page.evaluate((id) => {
      const t = __loom.term.paneOf(id), p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === id);
      return p && __loom.term.tabOfPane(t.key)?.id === __loom.term.tabOfPane(p.key)?.id && __loom.term.leafKeysOf(__loom.term.tabOfPane(t.key)).length === 2;
    }, manual.id), 'a registered manual terminal gets the same real ×2 layout');
    check(await topCount() === beforeManual, 'the second Agent and manual terminal add no top-level tabs');

    // Closing the independent browser dismisses that group. Replayed activity
    // cannot reopen it; an explicit later open binds a new group and opens once.
    await page.locator(`.tab[data-tab="${browserTopID}"] .close`).click();
    await until(`__loom.browser._debug.panes.size === 2`, 'independent browser group closed');
    check((await api('GET', '/api/terminals/' + a.id)).alive, 'closing the independent browser preserves its Agent terminal');
    const afterClose = await topCount();
    await page.evaluate((activity) => {
      for (let i = 0; i < 3; i++) __loom.browser._debug.onEvent({ type: 'browserActivity', ...activity });
    }, { ws: ws.id, run: a.agent.run, terminal: a.id, session: `${ws.id}/run/${a.agent.run}`, group: first.group, tab: first.id, op: 'use' });
    await pause(250);
    check(await page.evaluate(() => __loom.browser._debug.panes.size) === 2 && await topCount() === afterClose, 'replayed activity for a closed group does not recreate its pane');
    await page.evaluate((activity) => {
      // The tab is already gone, so a late event no longer carries its group.
      // Session/run/terminal aliases must still tie it to the closed source.
      const { group, ...late } = activity;
      for (let i = 0; i < 3; i++) __loom.browser._debug.onEvent({ type: 'browserActivity', ...late });
    }, { ws: ws.id, run: a.agent.run, terminal: a.id, session: `${ws.id}/run/${a.agent.run}`, group: first.group, tab: first.id, op: 'use' });
    await pause(250);
    check(await page.evaluate(() => __loom.browser._debug.panes.size) === 2 && await topCount() === afterClose, 'a late group-less activity for the deleted tab does not recreate an empty pane');
    const rebound = (await cli(a, 'open', url('rebound'))).tab;
    check(rebound.group !== first.group, 'a later explicit open binds a replacement browser group');
    await until(`__loom.browser._debug.panes.size === 3`, 'replacement split');
    check(await topCount() === afterClose, 'the replacement opens beside the existing terminal without a new top-level tab');

    // With auto-open off, an Agent command creates no pane; the user's explicit
    // show action still opens that existing page beside its terminal.
    await page.evaluate(() => { __loom.app.settings.browserAutoOpen = false; });
    await page.evaluate((group) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.group === group);
      return __loom.term.closePane(p.key, { ask: false });
    }, rebound.group);
    await until(`__loom.browser._debug.panes.size === 2`, 'replacement browser closed');
    const explicit = (await cli(a, 'open', url('explicit'))).tab;
    await pause(250);
    check(await page.evaluate(() => __loom.browser._debug.panes.size) === 2, 'auto-open off leaves explicit Agent navigation without a pane');
    const beforeExplicit = await topCount();
    check(await page.evaluate(({ tab, run }) => __loom.browser.showTab(tab, { run, focus: false }), { tab: explicit.id, run: a.agent.run }), 'the user can explicitly show the page with auto-open off');
    await until(`__loom.browser._debug.panes.size === 3`, 'explicit browser pane');
    check(await topCount() === beforeExplicit && await page.evaluate(({ terminal, tab }) => {
      const t = __loom.term.paneOf(terminal), p = [...__loom.browser._debug.panes.values()].find((x) => x.cur()?.id === tab);
      return p && __loom.term.tabOfPane(t.key)?.id === __loom.term.tabOfPane(p.key)?.id;
    }, { terminal: a.id, tab: explicit.id }), 'explicit show uses the existing session tab even when auto-open is off');
    await page.evaluate(() => { __loom.app.settings.browserAutoOpen = true; });
    await api('DELETE', '/api/terminals/' + manual.id);
    await until(`__loom.browser._debug.panes.size === 2`, 'manual terminal cleanup');
    check(!(await directory()).tabs.some((t) => t.group === manualFirst.group), 'terminal close cleans the unmanaged session browser');

    // Persist the exact legacy default shape: one independent browser leaf,
    // borrowed to its terminal, with detached unset. The first catalog moves
    // that same leaf into the real tree and keeps the browser's focus.
    const beforeLegacy = await topCount();
    await page.evaluate((terminal) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      __loom.term.unsplitPane(p.key);
    }, a.id);
    await until(`__loom.browser._debug.panes.size === 2 && [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === ${JSON.stringify(a.id)}).el.closest('.split') === null`, 'legacy independent browser leaf');
    await page.evaluate(async (terminal) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      delete p.st.detached;
      const { saveUiNow } = await import('/js/state.js');
      saveUiNow();
      p.focus();
    }, a.id);
    const legacyBrowserTab = await page.evaluate((terminal) => __loom.term.tabOfPane([...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal).key).id, a.id);
    await page.evaluate(({ catalog, ws }) => __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: catalog.tabs, groups: catalog.groups }), { catalog: await directory(), ws: ws.id });
    check(await page.evaluate(({ terminal, top }) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      const t = __loom.term.paneOf(terminal);
      return __loom.term.tabOfPane(p.key)?.id === __loom.term.tabOfPane(t.key)?.id && __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)).length === 2 && __loom.app.ui.contexts[p.ctx].tabs.length === top && document.activeElement?.closest?.('.pane')?.dataset?.pane === p.key;
    }, { terminal: a.id, top: beforeLegacy }), 'legacy default upgrades to a real ×2 without moving browser focus');
    await page.reload();
    await until(`__loom.browser._debug.panes.size === 2 && !!__loom.term.paneOf(${JSON.stringify(a.id)})`, 'legacy upgraded layout restored');
    check(await page.evaluate((terminal) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      return __loom.term.tabOfPane(p.key)?.id === __loom.term.tabOfPane(__loom.term.paneOf(terminal).key)?.id && __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)).length === 2;
    }, a.id), 'reload persists the migrated real tree');
    await page.evaluate(({ catalog, ws }) => {
      for (let i = 0; i < 3; i++) __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: catalog.tabs, groups: catalog.groups });
    }, { catalog: await directory(), ws: ws.id });
    await page.reload();
    await until(`__loom.browser._debug.panes.size === 2 && !!__loom.term.paneOf(${JSON.stringify(a.id)})`, 'idempotent migration restored again');
    const repeatedLayout = await page.evaluate((terminal) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      return { panes: __loom.browser._debug.panes.size, tab: __loom.term.tabOfPane(p.key)?.id, tree: __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)),
      browserTabs: __loom.app.ui.contexts[p.ctx].tabs.filter((t) => __loom.term.leafKeysOf(t).some((k) => k.startsWith('browser:'))).length };
    }, a.id);
    check(repeatedLayout.browserTabs === 2 && repeatedLayout.panes === 2 && repeatedLayout.tree.length === 2, 'repeated catalogs and reloads add no duplicate browser or top-level tab: ' + JSON.stringify(repeatedLayout));

    // An explicit detached choice and a custom multi-pane tab are not legacy
    // defaults: neither may be pulled back into the terminal's tree.
    await page.evaluate((terminal) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      __loom.term.unsplitPane(p.key);
    }, a.id);
    await until(`[...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === ${JSON.stringify(a.id)}).st.detached === true`, 'explicit detached saved');
    await page.reload();
    await until(`__loom.browser._debug.panes.size === 2 && !!__loom.term.paneOf(${JSON.stringify(a.id)})`, 'detached independent layout restored');
    check(await page.evaluate(({ terminal, tab }) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      return __loom.term.tabOfPane(p.key)?.id === tab && __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)).length === 1;
    }, { terminal: a.id, tab: legacyBrowserTab }), 'explicit detached stays independent across reload');

    const detachedTop = await topCount();
    const customTab = await page.evaluate((terminal) => __loom.term.tabOfPane([...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal).key).id, a.id);
    await page.evaluate(async ({ aTerminal, bTerminal, context, tabId }) => {
      const { movePane } = await import('/js/tabdrag-model.js');
      const { removeEven } = await import('/js/split-model.js');
      const { saveUiNow } = await import('/js/state.js');
      const c = __loom.app.ui.contexts[context];
      const other = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === bTerminal);
      const anchor = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === aTerminal).key;
      for (const key of ['terminal:' + bTerminal, other.key]) {
        const m = movePane(c.tabs, key, { kind: 'pane', tabId, key: anchor, edge: 'right' }, { keyOf: __loom.term.paneKey, remove: removeEven, newTab: null });
        if (!m) throw new Error('cannot build the custom multi-pane fixture: ' + JSON.stringify({ key, tabId, anchor, tabs: c.tabs.map((t) => ({ id: t.id, keys: __loom.term.leafKeysOf(t) })) }));
        c.tabs.splice(0, c.tabs.length, ...m.tabs);
      }
      c.active = tabId;
      saveUiNow();
    }, { aTerminal: a.id, bTerminal: b.id, context: ctx, tabId: customTab });
    await until(`__loom.term.leafKeysOf(__loom.app.ui.contexts[${JSON.stringify(ctx)}].tabs.find((t) => t.id === ${JSON.stringify(customTab)})).length > 2`, 'custom multi-pane browser tab');
    await page.evaluate(async (terminal) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      delete p.st.detached;
      const { saveUiNow } = await import('/js/state.js');
      saveUiNow();
    }, a.id);
    await page.evaluate(({ catalog, ws }) => __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: catalog.tabs, groups: catalog.groups }), { catalog: await directory(), ws: ws.id });
    check(await page.evaluate(({ terminal, tab }) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.terminal === terminal);
      return __loom.term.tabOfPane(p.key)?.id === tab && __loom.term.leafKeysOf(__loom.term.tabOfPane(p.key)).length > 2;
    }, { terminal: a.id, tab: customTab }), 'custom multi-pane layout is not migrated');
    check(await topCount() === detachedTop - 1, 'custom layout only merges the requested existing tab');

    // A catalog/session with no registered terminal keeps the independent
    // container fallback; it cannot guess a terminal to split beside.
    const isolated = await directory();
    const beforeOrphan = await browserTopCount();
    const activeBeforeOrphan = await page.evaluate((c) => __loom.app.ui.contexts[c].active, ctx);
    await page.evaluate(({ catalog, ws }) => {
      const tab = { id: 'layout-orphan-page', ws, group: 'layout-orphan-group', owner: 'agent:layout-orphan', url: 'http://orphan.invalid/' };
      const group = { id: 'layout-orphan-group', ws, session: `${ws}/run/layout-orphan`, current: tab.id };
      __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: [...catalog.tabs, tab], groups: [...catalog.groups, group] });
      __loom.browser._debug.onEvent({ type: 'browserActivity', ws, run: 'layout-orphan', session: group.session, group: group.id, tab: tab.id, op: 'open' });
    }, { catalog: isolated, ws: ws.id });
    await until(`__loom.browser._debug.panes.size === 3`, 'browser pane without a terminal');
    const orphanLayout = await page.evaluate(({ c, active }) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.st.group === 'layout-orphan-group');
      const tab = p && __loom.term.tabOfPane(p.key);
      return { single: tab?.tree?.k === 'browser', active: __loom.app.ui.contexts[c].active, before: active,
        browserTabs: __loom.app.ui.contexts[c].tabs.filter((t) => __loom.term.leafKeysOf(t).some((k) => k.startsWith('browser:'))).length };
    }, { c: ctx, active: activeBeforeOrphan });
    check(orphanLayout.browserTabs === beforeOrphan + 1 && orphanLayout.single && orphanLayout.active === orphanLayout.before, 'no registered terminal falls back to one independent tab without switching the active tab: ' + JSON.stringify(orphanLayout));
    await page.evaluate(({ catalog, ws }) => __loom.browser._debug.onEvent({ type: 'tabs', ws, tabs: catalog.tabs, groups: catalog.groups }), { catalog: isolated, ws: ws.id });
    await until(`__loom.browser._debug.panes.size === 2`, 'orphan catalog fixture cleanup');
    check(errors.length === 0, 'no browser page errors: ' + errors.join('; '));
    results.push({ engine, checks: checks.length, ok: true, diagnostics });
  } catch (e) {
    results.push({ engine, checks: checks.length, ok: false, error: e.stack, diagnostics });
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
