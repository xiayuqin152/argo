#!/usr/bin/env node
// Terminal navigation against a real loomd + ptyd, on Chromium and WebKit with
// the Mac shell emulated (MacIntel platform, so ⌘ shortcuts take the Mac path):
//
//   UX-C04 ⌘T from a focused terminal opens the new tab where that terminal is
//          now: after `cd sub/deep` (the page sends the start directory and the
//          source id; loomd resolves the cd) the new shell's `pwd` is that
//          directory. The press's first request is the create (no read of
//          the source terminal first, no extra round trip). ⌘T in a context without
//          a terminal still opens at the context root.
//   FT58-04 ⌘1 picks the first tab, ⌘9 the last; a digit past the end does nothing.
//   UX-C03 ⌃⌘\ (回到上一个终端) jumps between the two terminals focused last:
//          inside one workspace, then across workspaces (the workspace is
//          switched and the terminal focused). After every jump the keyboard
//          types into the right shell (each shell has its own $TN), and the
//          first request of a cross-workspace jump is the terminal list read,
//          as for a sidebar click (W1 order).
//
//   node web/dev/e2e-term-nav.mjs [--engine chromium|webkit|both | --both] [--loomd <path>] [--shots <dir>]
// WebKit needs the private Playwright/WPE tree of web/dev/e2e-webkit.mjs
// (LOOM_PLAYWRIGHT, source /tmp/mac_perf-wk/wk-env.sh); without it the run fails
// with `WebKit 环境不可用`, it never skips the group.
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import fsSync from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = argv.includes('--both') ? 'both' : opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const binary = loomdBinary(argv);
const shots = shotsDir(argv, '/tmp/loom-term-nav-e2e');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fsSync.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}

async function launch(pw, engine) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); } catch (e) {
      console.error(`WebKit 环境不可用：${e.message.split('\n')[0]}`);
      process.exit(3);
    }
  }
  return pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

async function until(fn, what, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`timeout: ${what} (last: ${JSON.stringify(last)})`);
}

// ---- a real loomd with private state ----
const base = fsSync.realpathSync(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-term-nav-')));
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', ...runMarker() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir);
  await fs.mkdir(env[key], { mode: 0o700 });
}
env.PATH = safePath();
trackTestEnv(env);
// A plain prompt: no rc files from the real user, nothing that rewrites $PWD.
await fs.writeFile(path.join(env.HOME, '.bashrc'), 'PS1="$ "\n');
await fs.mkdir(path.join(env.XDG_CONFIG_HOME, 'loom'));
await fs.writeFile(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }));

let daemon, browser, owned = new Map(), failed = 0;
const logs = [];
try {
  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  for (const s of [daemon.stdout, daemon.stderr]) s.on('data', (b) => logs.push(b.toString()));
  let token = '';
  for (let i = 0; i < 300 && !token; i++) { try { token = (await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); } catch { await sleep(100); } }
  assert.ok(token, 'argo wrote no token');
  const api = async (p, body, method) => {
    const r = await fetch(url + p, { method: method || (body ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
    const text = await r.text();
    assert.ok(r.ok, `${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  for (let i = 0; i < 100; i++) { try { await api('/api/health'); break; } catch { await sleep(100); } }
  const out = path.join(base, 'out');
  await fs.mkdir(out);

  const pw = await loadPlaywright();
  for (const engine of engines) {
    // Fresh workspaces per engine: the first one has one terminal, the second
    // none (its ⌘T has no terminal to follow); a third one is set up below.
    const rootA = path.join(env.HOME, `${engine}-alpha`), rootB = path.join(env.HOME, `${engine}-beta`);
    const deep = path.join(rootA, 'sub', 'deep');
    await fs.mkdir(deep, { recursive: true });
    await fs.mkdir(rootB, { recursive: true });
    const wsA = await createProjectFixture(api, `${engine}-alpha`, [rootA]);
    const wsB = await createProjectFixture(api, `${engine}-beta`, [rootB]);
    const t1 = await api('/api/terminals', { ws: wsA.id, cwd: rootA, context: `root:${rootA}`, cols: 100, rows: 30 });
    // A third workspace whose terminal the page only shows (never focused).
    const rootC = path.join(env.HOME, `${engine}-gamma`);
    await fs.mkdir(rootC, { recursive: true });
    const wsC = await createProjectFixture(api, `${engine}-gamma`, [rootC]);
    const t4 = await api('/api/terminals', { ws: wsC.id, cwd: rootC, context: `root:${rootC}`, cols: 100, rows: 30 });
    owned = recordOwned(env);

    browser = await launch(pw, engine);
    const label = (s) => `${engine}: ${s}`;
    const check = async (name, fn) => {
      try { await fn(); console.log(`  ✓ ${label(name)}`); } catch (e) { failed++; console.log(`  ✗ ${label(name)}\n      ${String(e.message).split('\n').join('\n      ')}`); }
    };
    const context = await browser.newContext({ viewport: { width: 1400, height: 900 } });
    await context.addInitScript(() => {
      try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
      // Where each keystroke went (socket or HTTP fallback), for a failure report.
      window.__inputTrail = [];
      const note = (via, url, data) => {
        let text = '';
        try { text = typeof data === 'string' ? data : new TextDecoder().decode(data instanceof ArrayBuffer ? new Uint8Array(data) : data); } catch { text = '?'; }
        window.__inputTrail.push({ via, url: String(url).replace(/^.*\/api\//, ''), text: text.slice(0, 40), at: Math.round(performance.now()) });
        if (window.__inputTrail.length > 400) window.__inputTrail.shift();
      };
      const send = WebSocket.prototype.send;
      WebSocket.prototype.send = function (data) { if (/\/io/.test(this.url)) note('ws', this.url, data); return send.call(this, data); };
      const f = window.fetch;
      window.fetch = (input, init) => {
        if (String(input).includes('/input')) note('http', input, init?.body ?? '');
        return f(input, init);
      };
    });
    const page = await context.newPage();
    await page.addInitScript(`localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsA.id))});`); // store.get JSON-parses it
    const errors = [];
    page.on('pageerror', (e) => errors.push(String(e.message)));
    const requests = [];
    page.on('request', (r) => { const u = new URL(r.url()); if (u.pathname.startsWith('/api/')) requests.push({ method: r.method(), path: u.pathname + u.search, body: r.postData(), at: Date.now() }); });
    // N8: ⌘T creates the terminal inside the first io upgrade; the WS upgrade
    // is the create request and its query carries POST's fields.
    page.on('websocket', (sock) => {
      const u = new URL(sock.url());
      if (u.pathname === '/api/terminals/new/io') requests.push({ method: 'WS', path: u.pathname, body: JSON.stringify({ cwd: u.searchParams.get('cwd'), sourceTerminal: u.searchParams.get('sourceTerminal') || undefined }), at: Date.now() });
    });

    const state = () => page.evaluate(() => {
      const L = window.__loom;
      const pane = document.activeElement?.closest?.('.pane')?.dataset?.pane || null;
      return { ws: L?.app.wsId, focused: pane, current: L?.term.currentTerminalId() };
    });
    // Type into whatever has the keyboard, then wait for the shell to write `file`.
    let lastEnter = 0;
    const shell = async (cmd, file) => {
      await fs.rm(file, { force: true });
      await page.keyboard.type(cmd);
      await page.keyboard.press('Enter');
      lastEnter = Date.now(); // observeStartup counts from the Enter, not from the first key
      try {
        return (await until(async () => { try { return (await fs.readFile(file, 'utf8')).trim() || null; } catch { return null; } }, `shell wrote ${path.basename(file)}`)).trim();
      } catch (e) {
        const trail = await page.evaluate(() => window.__inputTrail.slice(-120)).catch(() => []);
        throw new Error(`${e.message}\n${JSON.stringify(await state())}\n${trail.map((x) => `${x.at} ${x.via} ${x.url} ${JSON.stringify(x.text)}`).join('\n')}`);
      }
    };
    // Request-order checks start from a quiet page: an Enter schedules the
    // terminal's cwd refresh 600 ms later (cwdSoon), which is not the press's.
    const quiet = async () => { const end = Date.now() + 10000; while (Date.now() < end && Date.now() - (requests.at(-1)?.at || 0) < 900) await sleep(100); };
    const focusedOn = (id, ws) => until(async () => { const s = await state(); return s.focused === 'terminal:' + id && s.ws === ws && s; }, `terminal ${id} in ${ws} has the keyboard`);

    console.log(`== ${engine}`);
    await page.goto(`${url}/?t=${token}`, { waitUntil: 'commit' });
    await until(() => page.evaluate((id) => document.documentElement.dataset.ready === '1' && !!document.querySelector(`.pane[data-pane="terminal:${id}"] .xterm`), t1.id), 'first terminal shown', 90000);
    await page.click(`.pane[data-pane="terminal:${t1.id}"] .xterm`);
    await focusedOn(t1.id, wsA.id);
    let t2 = null;

    await check('UX-C04: ⌘T after cd opens the new shell in that directory, with no extra request', async () => {
      await shell(`export TN=one; cd sub/deep && pwd > ${out}/${engine}-t1`, path.join(out, `${engine}-t1`));
      await until(async () => (await api(`/api/terminals/${t1.id}`)).cwdNow === deep, 'ptyd reports the cd');
      const before = new Set(await page.evaluate(() => [...window.__loom.app.terms.keys()]));
      // The cd's Enter makes t1 read itself 1.6/4/8 s later (observeStartup):
      // let those pass, so a read of t1 after the press would be the press's.
      while (Date.now() - lastEnter < 8500) await sleep(100);
      await quiet();
      const mark = requests.length;
      const t0 = Date.now();
      await page.keyboard.press('Meta+KeyT');
      const id = await until(() => page.evaluate((b) => [...window.__loom.app.terms.keys()].find((k) => !b.includes(k)) || null, [...before]), 'a new terminal');
      t2 = id;
      await focusedOn(t2, wsA.id);
      const made = requests.slice(mark);
      // The press's first request is the create: no read of the source
      // terminal before it (later reads are the new pane's own).
      assert.equal(made[0] && `${made[0].method} ${made[0].path}`, 'WS /api/terminals/new/io',
        `the first request is the create (source ${t1.id}; before the press: ${requests.slice(Math.max(0, mark - 4), mark).map((r) => `${r.at - t0} ${r.method} ${r.path}`).join(', ')}; after: ${made.slice(0, 4).map((r) => `${r.at - t0} ${r.method} ${r.path}`).join(', ')})`);
      // The page names the source and sends its start directory; only loomd
      // knows where the shell is now, so the pwd below proves the server path.
      const body = JSON.parse(made[0].body || '{}');
      assert.deepEqual({ cwd: body.cwd, sourceTerminal: body.sourceTerminal }, { cwd: rootA, sourceTerminal: t1.id });
      const pwd = await shell(`export TN=two; pwd > ${out}/${engine}-t2`, path.join(out, `${engine}-t2`));
      assert.equal(pwd, deep, 'new tab pwd');
    });

    await check('UX-C03: ⌃⌘\\ jumps back and forth inside a workspace, typing goes to that shell', async () => {
      assert.ok(t2, 'needs the ⌘T terminal');
      await page.keyboard.press('Control+Meta+Backslash');
      await focusedOn(t1.id, wsA.id);
      assert.equal(await shell(`echo $TN > ${out}/${engine}-j1`, path.join(out, `${engine}-j1`)), 'one');
      await page.keyboard.press('Control+Meta+Backslash');
      await focusedOn(t2, wsA.id);
      assert.equal(await shell(`echo $TN > ${out}/${engine}-j2`, path.join(out, `${engine}-j2`)), 'two');
    });

    await check('FT58-04: ⌘1 the first tab, ⌘9 the last, ⌘3 past the end does nothing; typing follows', async () => {
      assert.ok(t2, 'needs two tabs');
      await page.keyboard.press('Meta+Digit1');
      await focusedOn(t1.id, wsA.id);
      assert.equal(await shell(`echo $TN > ${out}/${engine}-k1`, path.join(out, `${engine}-k1`)), 'one');
      await page.keyboard.press('Meta+Digit9');
      await focusedOn(t2, wsA.id);
      await page.keyboard.press('Meta+Digit3');
      await sleep(200);
      assert.equal((await state()).focused, 'terminal:' + t2, '⌘3 with two tabs keeps the tab');
      assert.equal(await shell(`echo $TN > ${out}/${engine}-k9`, path.join(out, `${engine}-k9`)), 'two');
    });

    let t3 = null;
    await check('UX-C04: ⌘T in a context without a terminal opens at the context root', async () => {
      await page.click(`#sidebar .ws-row[data-ws="${wsB.id}"]`);
      await until(async () => (await state()).ws === wsB.id && await page.evaluate(() => window.__loom.term.workspaceStatus() === 'ready'), 'workspace B shown');
      const before = new Set(await page.evaluate(() => [...window.__loom.app.terms.keys()]));
      await page.keyboard.press('Meta+KeyT');
      t3 = await until(() => page.evaluate((b) => [...window.__loom.app.terms.keys()].find((k) => !b.includes(k)) || null, [...before]), 'a terminal in B');
      await focusedOn(t3, wsB.id);
      assert.equal(await shell(`export TN=three; pwd > ${out}/${engine}-t3`, path.join(out, `${engine}-t3`)), rootB);
    });

    await check('UX-C03: ⌃⌘\\ across workspaces switches and focuses, and returns', async () => {
      assert.ok(t3, 'needs the terminal in B');
      await quiet();
      const mark = requests.length;
      const t0 = Date.now();
      await page.keyboard.press('Control+Meta+Backslash');
      await focusedOn(t2, wsA.id);
      const jumpMs = Date.now() - t0;
      // A pane's own refresh (`GET /api/terminals/{id}`: observeStartup probes
      // up to 8 s after an Enter) can land at any time; the switch's first
      // request among the rest must be the terminal list.
      const first = requests.slice(mark).find((r) => !/^\/api\/terminals\/[\w-]+$/.test(r.path));
      assert.equal(first && `${first.method} ${first.path}`, `GET /api/terminals?ws=${encodeURIComponent(wsA.id)}`, 'the terminal list is the first request (W1 order)');
      assert.equal(await shell(`echo $TN > ${out}/${engine}-x1`, path.join(out, `${engine}-x1`)), 'two');
      const t1ms = Date.now();
      await page.keyboard.press('Control+Meta+Backslash');
      await focusedOn(t3, wsB.id);
      const backMs = Date.now() - t1ms;
      assert.equal(await shell(`echo $TN > ${out}/${engine}-x2`, path.join(out, `${engine}-x2`)), 'three');
      // Manual baseline: the same switch by a sidebar click, then a click into the terminal.
      const t2ms = Date.now();
      await page.click(`#sidebar .ws-row[data-ws="${wsA.id}"]`);
      await until(() => page.evaluate((id) => !!document.querySelector(`.pane[data-pane="terminal:${id}"] .xterm`)?.offsetParent, t2), 'A shown by the sidebar');
      const manualMs = Date.now() - t2ms;
      console.log(`    ${engine}: 跨工作区跳转到可输入 ${jumpMs} ms / 返回 ${backMs} ms；侧栏点击到终端可见 ${manualMs} ms（参考，不作断言）`);
    });

    await check('UX-C03: a terminal only shown (not focused yet) is where the second press returns', async () => {
      // Workspace C's terminal was made by the API: a sidebar click shows it
      // without giving it the keyboard, so it is not among the focused ones.
      // A sidebar click now focuses the shown terminal; switch without focus
      // (the way the old click-only show used to) to build the not-focused C.
      await focusedOn(t2, wsA.id);
      await page.evaluate((id) => window.__loom.switchWorkspace(id, null, { focus: false }), wsC.id);
      await until(async () => { const s = await state(); return s.ws === wsC.id && s.current === t4.id; }, 'C shows its terminal');
      assert.notEqual((await state()).focused, 'terminal:' + t4.id, 'precondition: the shown terminal does not have the keyboard');
      await page.keyboard.press('Control+Meta+Backslash');
      await focusedOn(t2, wsA.id); // the explicit wait above focused t2 before C was shown without focus
      await page.keyboard.press('Control+Meta+Backslash');
      await focusedOn(t4.id, wsC.id);
      assert.equal(await shell(`pwd > ${out}/${engine}-t4`, path.join(out, `${engine}-t4`)), rootC);
    });

    await check('no page errors', () => assert.deepEqual(errors, []));
    await page.screenshot({ path: path.join(shots, `${engine}.png`) });
    await context.close();
    await browser.close();
    browser = null;
  }
} catch (e) {
  failed++;
  console.error('FAILED:', e.stack || e);
  console.error(logs.join('').split('\n').slice(-20).join('\n'));
} finally {
  try { await browser?.close(); } catch { /* gone */ }
  try { process.kill(-daemon.pid, 'SIGTERM'); } catch { /* gone */ }
  const left = await stopOwned(owned, env);
  if (left.length) console.error('killed leftovers by exact pid:', left.join(','));
  await fs.rm(base, { recursive: true, force: true });
}
if (failed) { console.error(`${failed} check(s) failed`); process.exit(1); }
console.log('e2e-term-nav: all checks passed');
