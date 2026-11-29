#!/usr/bin/env node
// What an Agent's links and pages do in the Argo window, end to end: real
// loomd/ptyd and the real web page in real Chromium/WebKit; only the AppKit
// shell is replaced (a fake Mac host over /api/browser/host and the native
// bridge recorder, as in e2e-browser-sessions.mjs). Private HOME, random ports,
// fake CLI only.
//
// What it proves (feat/browser-agent-efficiency, rounds 5 and 6):
//   * `loomd ui url` of an Agent without a page opens a native tab carrying
//     loomd's one-time claim token, not in a pane group of the page's own; the
//     tab belongs to the Agent, is in its own group, and the page shows it: a
//     visible pane beside the Agent's terminal whose strip lists the tab;
//   * the same link again reuses that tab; another link goes into the Agent's
//     current page (no native open, no new tab or pane); `--new` opens a tab
//     only while the Agent has fewer than its limit (3), then moves the page
//     used longest ago ("tab_limit"); five addresses never leave more than
//     three tabs; a tab the user took over is neither counted nor moved; other
//     Agents' and the user's tabs are untouched; `browser open --new` obeys the
//     same limit; a user who sends links to the system browser keeps that;
//   * a page the user opens by hand for the same URL while a link is pending is
//     not the Agent's; two Agents asking for the same link each get their own;
//     a shell that predates tokens still gets the URL-matched claim;
//   * a page the user handed to an Agent shows 「已交给 …」 with 撤销 in its pane,
//     follows same-site and cross-site navigation, and ends on revoke or close.
//
//   node web/dev/e2e-browser-agent-claim.mjs [--engine chromium|webkit | --both] [--loomd <bin>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const option = (key, fallback) => argv.includes(key) ? argv[argv.indexOf(key) + 1] : fallback;
const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [option('--engine', 'chromium')];
const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
const quote = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
const results = [];
const shots = shotsDir(argv, '/tmp/argo-browser-claim-shots');
fs.mkdirSync(shots, { recursive: true });

for (const engine of engines) {
  const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `argo-browser-claim-${engine}-`)));
  const privateHome = path.join(base, 'home'), bin = path.join(base, 'bin');
  for (const dir of [privateHome, bin, 'state', 'config/loom', 'cache', 'data', 'run'].map((x) => path.isAbsolute(x) ? x : path.join(base, x))) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME|HTTP_PROXY|HTTPS_PROXY|ALL_PROXY|http_proxy|https_proxy|all_proxy)$/.test(k)));
  Object.assign(env, { HOME: privateHome, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: bin, PATH: safePath(bin) });
  const loomd = fs.realpathSync(loomdBinary(argv, bin));
  for (const name of ['loomd', 'argo-cli']) if (!fs.existsSync(path.join(bin, name))) fs.symlinkSync(loomd, path.join(bin, name));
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
    const ws = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), 'Browser claim', [project]);
    const ctx = 'root:' + project;
    const startAgent = () => api('POST', '/api/agents', { ws: ws.id, cwd: project, context: ctx, profile: 'FakeClaude', cols: 100, rows: 30 });
    const a = await startAgent(), b = await startAgent(), c = await startAgent(), dd = await startAgent();
    browser = engine === 'webkit'
      ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: process.env.LOOM_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'), headless: true, timeout: 60000, args: ['--no-sandbox'] });
    context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    await context.addInitScript(() => {
      Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' });
      window.loomNative = { hostID: 'browser-claim-fixture' };
      window.__nativeMessages = [];
      window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__nativeMessages.push(m); window.__toHost?.(m); } } } };
    });
    const pages = new Map(), inbox = [];
    let epoch, seq = 0, request = 0, shellClaims = true, adoptDelay = 0;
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
    // A current shell says it puts claim tokens on adopt; an old one has no `claims`.
    const announce = (claims) => { shellClaims = claims; send({ type: 'ready', protocol: 1, revision: hello.revision, ...(claims ? { claims: true } : {}) }); };
    announce(true);
    send({ type: 'grant', token: 'g_claim', workspace: ws.id });
    await next('grantState', (m) => m.active);
    beat = setInterval(() => send({ type: 'heartbeat', token: 'g_claim', workspace: ws.id }), 4000);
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
      } catch (err) { send({ type: 'reply', id: m.id, ok: false, code: 'failed', error: err.message }); }
    };
    // The shell: a page's native `open` becomes a provisional tab that is
    // adopted (with the claim token a current shell carries); a user opening a
    // page by hand is an adopt without one.
    const adopt = async (m, { claim } = {}) => {
      const id = 'adopt-' + ++request;
      send({ type: 'adopt', requestId: id, provisional: 'p' + request, ws: ws.id, url: m.url, user: true, ...(m.group ? { group: m.group } : {}), ...(claim ? { claim } : {}) });
      return (await next('adopted', (x) => x.requestId === id)).tab;
    };
    await context.exposeBinding('__toHost', async (_src, m) => {
      if (m.type === 'browser' && m.op === 'open') {
        if (adoptDelay) await pause(adoptDelay);
        await adopt(m, { claim: shellClaims ? m.claim : undefined });
      }
      if (m.type === 'browser' && m.op === 'activate') send({ type: 'ui', requestId: 'activate-' + ++request, ws: m.ws, tab: m.tab, action: 'activate' });
    });
    const page = await context.newPage(), errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    await page.goto(origin + '/?t=' + token);
    const until = async (js, label) => {
      for (const end = Date.now() + 15000; Date.now() < end; await pause(25)) { if (await page.evaluate(js)) return; }
      throw new Error('timeout: ' + label);
    };
    await until(`!!window.__loom?.app.wsId && !!__loom.term.paneOf(${JSON.stringify(a.id)}) && !!__loom.term.paneOf(${JSON.stringify(b.id)}) && !!__loom.term.paneOf(${JSON.stringify(c.id)}) && !!__loom.term.paneOf(${JSON.stringify(dd.id)})`, 'workspace terminals');
    const sh = async (agent, ...args) => {
      const id = agent.agent?.run || agent.id, command = path.join(privateHome, 'cmd-' + id);
      fs.rmSync(command + '.out', { force: true });
      fs.writeFileSync(command + '.new', [path.join(bin, 'loomd'), ...args].map(quote).join(' ') + '\n');
      fs.renameSync(command + '.new', command);
      for (const end = Date.now() + 60000; Date.now() < end; await pause(25)) {
        if (!fs.existsSync(command + '.out')) continue;
        const text = fs.readFileSync(command + '.out', 'utf8');
        const match = text.match(/\nrc=(\d+)\n$|^rc=(\d+)\n$/);
        if (!match) continue;
        return { code: Number(match[1] ?? match[2]), out: text.replace(/\n?rc=\d+\n$/, '').trim() };
      }
      throw new Error('loomd timed out: ' + args.join(' '));
    };
    const directory = () => api('GET', '/api/browser/tabs?ws=' + ws.id);
    const opens = () => page.evaluate(() => __nativeMessages.filter((m) => m.type === 'browser' && m.op === 'open'));
    const paneInfo = () => page.evaluate(() => [...__loom.browser._debug.panes.values()].map((p) => ({
      group: p.st.group, cur: p.cur()?.id || null, visible: p.frame().visible,
      strip: [...p.tabsEl.querySelectorAll('[data-tab]')].map((e) => e.dataset.tab),
    })));
    const tabOf = (out) => /标签 (t\d+)/.exec(out)?.[1];
    const cli = (agent, ...args) => sh(agent, 'browser', '--json', '--workspace', ws.id, ...args);
    const tabsOf = async (agent) => {
      const d = await directory();
      const g = d.groups.find((x) => x.session === `${ws.id}/run/${agent.agent.run}`);
      return d.tabs.filter((t) => g && t.group === g.id);
    };
    const urlsOf = async (tabs) => Object.fromEntries((await directory()).tabs.filter((t) => tabs.includes(t.id)).map((t) => [t.id, t.url]));
    const setting = (key, value) => page.evaluate(async ([k, v]) => { (await import('/js/state.js')).app.settings[k] = v; }, [key, value]);
    // The Mac says tab `id` is (no longer) under the user's hands.
    const takeover = (id, on) => send({ type: 'state', tab: id, seq: seq += 1000, fields: { takeover: on } });
    const navigated = (id, to) => send({ type: 'state', tab: id, seq: seq += 1000, fields: { url: to, title: 'Page ' + to } });
    const waitFor = async (fn, label) => { for (const end = Date.now() + 10000; Date.now() < end; await pause(20)) { if (await fn()) return; } throw new Error('timeout: ' + label); };

    // 1. an Agent without a browser tab of its own asks for a link
    const U1 = url('login');
    const r1 = await sh(a, 'ui', 'url', U1);
    const t1 = tabOf(r1.out);
    check(r1.code === 0 && t1, 'ui url answers with the tab it opened: ' + r1.out);
    let d = await directory();
    const tab1 = d.tabs.find((t) => t.id === t1);
    const groupA = d.groups.find((g) => g.id === tab1?.group);
    check(tab1?.owner === 'agent:' + a.agent.run && groupA?.session === `${ws.id}/run/${a.agent.run}`, `the tab is the Agent's and its group is the Agent's own (${tab1?.group})`);
    const sent = await opens();
    check(sent.length === 1 && sent[0].url === U1 && /^c[0-9a-f]{32}$/.test(sent[0].claim || '') && !('group' in sent[0]), 'the page asked the shell to open it once, with loomd\'s claim token and no group of its own');
    await until(`__loom.browser._debug.panes.size === 1 && [...__loom.browser._debug.panes.values()][0].cur()?.id === ${JSON.stringify(t1)}`, 'pane showing the tab');
    let panes = await paneInfo();
    check(panes.length === 1 && panes[0].group === tab1.group && panes[0].visible && panes[0].strip.includes(t1) && panes[0].cur === t1, `a visible pane follows the Agent's group and lists the tab: ${JSON.stringify(panes)}`);
    const layout = await page.evaluate((terminal) => {
      const t = __loom.term.paneOf(terminal), p = [...__loom.browser._debug.panes.values()][0];
      const tab = __loom.term.tabOfPane(t.key);
      return { sameCtx: p.ctx === t.ctx, shown: __loom.term.visiblePane(p.key) === true, session: !!p.group()?.session, sameTab: tab?.id === __loom.term.tabOfPane(p.key)?.id, panes: __loom.term.leafKeysOf(tab).length, terminalOpen: !!__loom.term.paneOf(terminal) };
    }, a.id);
    check(layout.sameCtx && layout.shown && layout.session && layout.sameTab && layout.panes === 2 && layout.terminalOpen, `the pane shares the Agent terminal's real ×2 tab, its terminal still open: ${JSON.stringify(layout)}`);
    check(!d.groups.some((g) => g.id !== tab1.group && !d.tabs.some((t) => t.group === g.id)), 'no empty leftover group');

    // 2. the same link again: the Agent's tab is shown, nothing new is opened
    const r2 = await sh(a, 'ui', 'url', '--json', U1);
    d = await directory();
    panes = await paneInfo();
    const j2 = JSON.parse(r2.out);
    check(r2.code === 0 && j2.reused === true && j2.reason === 'same_url' && j2.tab === t1, 'the same link reuses the tab (reason same_url): ' + r2.out);
    check((await opens()).length === 1 && d.tabs.length === 1 && panes.length === 1 && panes[0].cur === t1, 'no second native open, tab or pane');

    // 3. another link: the Agent's current page goes there, nothing new opens
    const U2 = url('docs');
    const r3 = await sh(a, 'ui', 'url', '--json', U2);
    const j3 = JSON.parse(r3.out);
    await until(`[...__loom.browser._debug.panes.values()][0].cur()?.url === ${JSON.stringify(U2)}`, 'pane shows the moved page');
    d = await directory();
    panes = await paneInfo();
    check(r3.code === 0 && j3.reused === true && j3.reason === 'current_page' && j3.tab === t1 && j3.navigation?.state === 'loaded', 'another link moves the Agent\'s current page (reason current_page): ' + r3.out);
    check((await opens()).length === 1 && d.tabs.length === 1 && d.tabs[0].url === U2 && panes.length === 1 && panes[0].strip.length === 1 && panes[0].cur === t1, `no native open, no new tab: the tab and its pane now show ${U2}`);

    // 4. --new opens tabs while the Agent is under its limit of 3 …
    const U3 = url('compare-1'), U4 = url('compare-2'), U5 = url('compare-3');
    const r4 = await sh(a, 'ui', 'url', '--new', U3);
    const t2 = tabOf(r4.out);
    await until(`[...__loom.browser._debug.panes.values()][0].cur()?.id === ${JSON.stringify(t2)}`, 'pane shows the second tab');
    const r5 = await sh(a, 'ui', 'url', '--new', U4);
    const t3 = tabOf(r5.out);
    await until(`[...__loom.browser._debug.panes.values()][0].cur()?.id === ${JSON.stringify(t3)}`, 'pane shows the third tab');
    panes = await paneInfo();
    check(t2 && t3 && new Set([t1, t2, t3]).size === 3 && (await opens()).length === 3 && panes.length === 1 && panes[0].strip.length === 3, `--new opens a tab each time under the limit: the pane lists ${JSON.stringify(panes[0].strip)}`);
    const inGroup = () => tabsOf(a);
    // … and at the limit moves the page used longest ago instead of opening a fourth
    const before = await urlsOf([t1, t2, t3]);
    const r6 = await sh(a, 'ui', 'url', '--new', '--json', U5);
    const j6 = JSON.parse(r6.out);
    const after = await urlsOf([t1, t2, t3]);
    check(r6.code === 0 && j6.reused === true && j6.reason === 'tab_limit' && j6.tab === t1, `--new at the limit moves the least recently used tab ${t1} (reason tab_limit): ${r6.out}`);
    check((await opens()).length === 3 && (await inGroup()).length === 3 && after[t1] === U5 && after[t2] === before[t2] && after[t3] === before[t3], 'no fourth tab, the other two pages are untouched');

    // 5. a tab the user took over is not counted and not moved
    // t2 is the page the Agent used longest ago by now (t1 was moved after it, t3 opened after it).
    const least = t2;
    takeover(least, true);
    await waitFor(async () => (await directory()).tabs.find((t) => t.id === least)?.takeover === true, 'takeover reaches loomd');
    // (browser open --new: the same budget as ui url --new; ui url is limited to six links a minute per terminal)
    const r7 = await cli(a, 'open', url('after-takeover-1'), '--new');
    const t4 = JSON.parse(r7.out).tab?.id;
    check(r7.code === 0 && t4 && ![t1, t2, t3].includes(t4) && (await tabsOf(a)).length === 4, `with one page under the user's hands only two count: --new opens a fourth tab ${t4}`);
    await until(`[...__loom.browser._debug.panes.values()][0].tabsEl.querySelector('[data-tab="${t4}"]')`, 'pane lists the new tab');
    const heldUrl = (await urlsOf([least]))[least];
    const r8 = await cli(a, 'open', url('after-takeover-2'), '--new');
    const j8 = JSON.parse(r8.out);
    check(j8.reason === 'tab_limit' && j8.tab.id === t3 && (await urlsOf([least]))[least] === heldUrl, `at the limit the least recently used page that is not under takeover moves (${j8.tab.id}, not ${least}); the user's page keeps ${heldUrl}`);
    takeover(least, false);

    // 6. five different addresses as new pages leave no more than three tabs for
    //    an Agent that starts from nothing; the other Agent's tabs and the
    //    user's are untouched
    const aBefore = await urlsOf((await tabsOf(a)).map((t) => t.id));
    const userPage = await adopt({ url: url('user-page') });
    const rb = await sh(b, 'ui', 'url', U1);
    const tb1 = tabOf(rb.out);
    check(tb1 && tb1 !== t1 && !rb.out.includes('已切换') && (await directory()).tabs.find((t) => t.id === tb1)?.owner === 'agent:' + b.agent.run, `the same link for another Agent is a new tab of its own: ${rb.out}`);
    await until(`__loom.browser._debug.panes.size === 2`, 'second Agent pane');
    check((await paneInfo()).some((p) => p.cur === tb1 && p.visible), 'and it is shown in its own pane');
    const crossed = await sh(b, 'browser', '--workspace', ws.id, 'use', t1);
    check(crossed.code !== 0 && crossed.out.includes('别的会话或用户'), 'the second Agent cannot use the first one\'s tab');
    const moves = [];
    for (let i = 1; i <= 5; i++) {
      const r = await cli(b, 'open', url('b-' + i), '--new');
      if (r.code !== 0) throw new Error('browser open --new: ' + r.out);
      moves.push(JSON.parse(r.out));
    }
    const bTabs = await tabsOf(b);
    check(bTabs.length === 3, `five addresses opened with --new leave the Agent ${bTabs.length} tabs, not six`);
    check(moves.slice(0, 2).every((m) => !m.reason) && moves.slice(2).every((m) => m.reused === true && m.reason === 'tab_limit' && m.limit === 3), 'the first two open tabs, the later ones say reused with reason tab_limit and the limit: ' + JSON.stringify(moves.map((m) => m.reason || 'opened')));
    const aAfter = await urlsOf(Object.keys(aBefore));
    check(JSON.stringify(aAfter) === JSON.stringify(aBefore) && (await tabsOf(a)).length === 4, 'the other Agent\'s tabs did not change');
    check((await directory()).tabs.find((t) => t.id === userPage.id)?.url === url('user-page'), 'the user\'s page did not change');
    const plain = await cli(b, 'open', url('b-plain'));
    check(JSON.parse(plain.out).tab.id && (await tabsOf(b)).length === 3 && !JSON.parse(plain.out).reason, 'open without --new goes into the current page, no new tab');

    // 7. a user who sends links to the system browser keeps that: nothing in Argo moves
    await setting('browserLinkSwap', true);
    const aUrls = await urlsOf((await tabsOf(a)).map((t) => t.id));
    const rs = await sh(a, 'ui', 'url', '--json', url('system-browser'));
    const js = JSON.parse(rs.out);
    check(rs.code === 0 && !js.reused && JSON.stringify(await urlsOf(Object.keys(aUrls))) === JSON.stringify(aUrls), 'with the system browser first, loomd moves none of the Agent\'s pages: ' + rs.out);
    await setting('browserLinkSwap', false);

    // 8. the user opens the same address by hand while a link is pending
    adoptDelay = 700;
    const U8 = url('oauth');
    const before8 = (await opens()).length;
    const pending = sh(c, 'ui', 'url', U8);
    for (const end = Date.now() + 10000; (await opens()).length <= before8 && Date.now() < end; await pause(10));
    const byHand = await adopt({ url: U8 }); // no claim: the user's own page
    adoptDelay = 0;
    const r9 = await pending;
    const t9 = tabOf(r9.out);
    d = await directory();
    const agentTab = d.tabs.find((t) => t.id === t9), userTab = d.tabs.find((t) => t.id === byHand.id);
    check(t9 && t9 !== byHand.id && agentTab?.owner === 'agent:' + c.agent.run, `the Agent's link got its own tab, not the user's: ${r9.out}`);
    check(userTab?.owner === 'user' && userTab.group !== agentTab.group, 'the page the user opened by hand stays the user\'s');
    const denied = await sh(c, 'browser', '--workspace', ws.id, 'use', byHand.id);
    check(denied.code !== 0 && denied.out.includes('别的会话或用户'), 'the Agent cannot drive the user\'s page: ' + denied.out.split('\n')[0]);

    // 9. with 「Agent 使用浏览器时自动打开」 off the asked-for link is still shown:
    //    the claim itself makes the pane, in the Agent's group, and brings it up
    await setting('browserAutoOpen', false);
    const r10 = await sh(dd, 'ui', 'url', url('manual-open'));
    const t10 = tabOf(r10.out);
    d = await directory();
    const tab10 = d.tabs.find((t) => t.id === t10);
    await until(`[...__loom.browser._debug.panes.values()].some((p) => p.st.group === ${JSON.stringify(tab10?.group)} && p.cur()?.id === ${JSON.stringify(t10)})`, 'auto-open off: pane for the claimed tab');
    panes = await paneInfo();
    check(tab10?.owner === 'agent:' + dd.agent.run && panes.some((p) => p.group === tab10.group && p.visible && p.strip.includes(t10) && p.cur === t10), `auto-open off: the claimed link is still shown in a pane of the Agent's group: ${JSON.stringify(panes.filter((p) => p.group === tab10?.group))}`);
    const r11 = await sh(dd, 'ui', 'url', '--new', url('manual-open-2'));
    const t11 = tabOf(r11.out);
    await until(`[...__loom.browser._debug.panes.values()].some((p) => p.st.group === ${JSON.stringify(tab10?.group)} && p.cur()?.id === ${JSON.stringify(t11)})`, 'auto-open off: pane shows the second link');
    panes = await paneInfo();
    check(panes.filter((p) => p.group === tab10.group).length === 1 && panes.find((p) => p.group === tab10.group).strip.length === 2, 'auto-open off: the second link is a second tab of the same pane');
    await setting('browserAutoOpen', true);

    // 10. a shell without claim tokens: the URL-matched claim still works
    announce(false);
    const r12 = await sh(dd, 'ui', 'url', '--new', url('legacy'));
    const t12 = tabOf(r12.out);
    d = await directory();
    check(t12 && d.tabs.find((t) => t.id === t12)?.owner === 'agent:' + dd.agent.run && d.tabs.find((t) => t.id === t12)?.group === tab10.group, `an old shell: the claim is matched by URL and lands in the Agent's group: ${r12.out}`);
    await until(`[...__loom.browser._debug.panes.values()].some((p) => p.st.group === ${JSON.stringify(tab10.group)} && p.cur()?.id === ${JSON.stringify(t12)})`, 'old shell: the pane shows the claimed tab');
    announce(true);
    const rt = await sh(dd, 'ui', 'url', url('current-page'));
    check(rt.out.includes(`已在你当前的标签 `) && rt.out.includes('--new') && (await tabsOf(dd)).length === 3, 'the CLI says where a link went and how to get a second tab: ' + rt.out);
    const rl = await sh(dd, 'ui', 'url', '--new', url('over-the-limit'));
    check(rl.out.includes('标签已达上限') && (await tabsOf(dd)).length === 3, 'at the limit the CLI says why no tab opened: ' + rl.out);

    // 11. a page the user handed to an Agent follows navigation; revoke and close end it
    const handed = await adopt({ url: url('handed/inbox') });
    const hid = handed.id;
    await page.evaluate(async ([tab, run, ws]) => { const { api } = await import('/js/api.js'); await api.grantBrowserPage(ws, tab, run); }, [hid, a.agent.run, ws.id]);
    await page.evaluate((tab) => __loom.browser.newBrowserPane({ tab, focus: true }), hid);
    const grantBar = () => page.evaluate((tab) => {
      const p = [...__loom.browser._debug.panes.values()].find((x) => x.cur()?.id === tab);
      return p ? { hidden: p.agentBar.hidden, visible: !!p.agentBar.getClientRects().length, text: p.agentBar.textContent, revoke: [...p.agentBar.querySelectorAll('[data-revoke-grant]')].map((b) => b.dataset.revokeGrant) } : null;
    }, hid);
    await waitFor(async () => (await grantBar())?.revoke?.length === 1 && (await grantBar())?.visible, 'granted page visibly shows 已交给');
    let bar = await grantBar();
    check(!bar.hidden && bar.text.includes('已交给') && bar.revoke[0] === a.agent.run, `the pane shows who the page was handed to, with 撤销: ${bar.text}`);
    await page.screenshot({ path: path.join(shots, `${engine}-granted-page.png`) });
    check((await sh(a, 'browser', '--workspace', ws.id, 'use', hid)).code === 0, 'the granted Agent can use the page');
    navigated(hid, url('handed/sent?folder=1#top'));
    await waitFor(async () => (await directory()).tabs.find((t) => t.id === hid)?.url.endsWith('/handed/sent?folder=1#top'), 'same-origin navigation reaches loomd');
    check((await sh(a, 'browser', '--workspace', ws.id, 'use', hid)).code === 0 && (await grantBar()).revoke.length === 1, 'same-site navigation keeps the hand-off');
    // A user navigation to another origin keeps the grant and the revoke entry.
    navigated(hid, 'http://localhost:' + fixture.address().port + '/sso');
    await waitFor(async () => (await directory()).tabs.find((t) => t.id === hid)?.url.endsWith('/sso'), 'cross-origin navigation reaches loomd');
    check((await sh(a, 'browser', '--workspace', ws.id, 'use', hid)).code === 0 && (await grantBar()).revoke.length === 1, 'cross-site navigation keeps the hand-off and 撤销');
    // The Agent can still navigate the granted tab to yet another origin.
    const agentDestination = url('handed/after-agent-goto');
    const agentGoto = await sh(a, 'browser', '--workspace', ws.id, '--tab', hid, 'goto', agentDestination);
    check(agentGoto.code === 0, 'the Agent can still goto another site after cross-site navigation: ' + agentGoto.out.split('\n')[0]);
    await waitFor(async () => {
      const t = (await directory()).tabs.find((t) => t.id === hid);
      return t?.url === agentDestination && t?.grantedRuns?.includes(a.agent.run);
    }, 'the Agent cross-origin goto reaches loomd and keeps its grant');
    check((await sh(a, 'browser', '--workspace', ws.id, 'use', hid)).code === 0, 'the Agent can still use the page after its own cross-site goto');
    // the user takes it back from the pane
    await page.evaluate((tab) => [...__loom.browser._debug.panes.values()].find((x) => x.cur()?.id === tab).agentBar.querySelector('[data-revoke-grant]').click(), hid);
    await waitFor(async () => (await grantBar())?.hidden === true, 'the 已交给 bar goes after 撤销');
    const revoked = await sh(a, 'browser', '--workspace', ws.id, 'use', hid);
    check(revoked.code !== 0 && revoked.out.includes('别的会话或用户'), 'after 撤销 the Agent is refused: ' + revoked.out.split('\n')[0]);
    // Handed again, closing the tab removes the grant instead of moving it.
    await page.evaluate(async ([tab, run, ws]) => { const { api } = await import('/js/api.js'); await api.grantBrowserPage(ws, tab, run); }, [hid, a.agent.run, ws.id]);
    await waitFor(async () => (await grantBar())?.revoke?.length === 1, 'handed again');
    await api('DELETE', '/api/browser/groups/' + handed.group + '?ws=' + ws.id);
    await waitFor(async () => !(await directory()).tabs.some((t) => t.id === hid), 'closing the granted tab removes it');
    const closed = await sh(a, 'browser', '--workspace', ws.id, 'use', hid);
    check(closed.code !== 0, 'after the tab closes its grant is gone: ' + closed.out.split('\n')[0]);
    check(errors.length === 0, 'no browser page errors: ' + errors.join('; '));
    results.push({ engine, checks: checks.length, ok: true });
  } catch (e) {
    results.push({ engine, checks: checks.length, ok: false, error: e.stack });
    console.error(e.stack);
    process.exitCode = 1;
  } finally {
    clearInterval(beat);
    host?.close();
    await context?.close();
    await browser?.close();
    fixture?.close();
    const owned = recordOwned(env);
    run('stop');
    await stopOwned(owned, env);
    if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
    else console.log('private fixture:', base);
  }
}
console.log(JSON.stringify(results, null, 2));
