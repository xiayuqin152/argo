#!/usr/bin/env node
// Real loomd/ptyd, four continuously writing PTYs, Chromium + WebKit. No user
// HOME, daemon, terminal, or native window is touched. --engine both exercises
// pointer capture, layout restoration, search, input and latency on both engines.
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import fsSync from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { observePageExceptions } from './page-engine.mjs';
import { chromePath, hostBusy, hostCounters, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), engineArg = opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
assert.ok(engines.every(e => ['chromium', 'webkit'].includes(e)));
const binary = loomdBinary(argv);
const shots = shotsDir(argv, '/tmp/argo-floating-terminal-e2e');
const pwFile = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
const mod = await import(pathToFileURL(pwFile).href), pw = mod.default?.webkit ? mod.default : mod;
const sleep = ms => new Promise(r => setTimeout(r, ms));
async function until(fn, label, ms = 25000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(60);
  }
  throw Error(`timeout: ${label} (${JSON.stringify(last)})`);
}
const base = await fs.mkdtemp(path.join(os.tmpdir(), 'argo-floating-'));
const bin = path.join(base, 'bin');
await fs.mkdir(bin);
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', PATH: safePath(bin), ...runMarker() };
for (const [key, name] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, name);
  await fs.mkdir(env[key], { mode: 0o700 });
}
trackTestEnv(env);
env.FAKE_CTL = path.join(base, 'agent-control');
env.FAKE_LOOMD = binary;
await fs.mkdir(env.FAKE_CTL);
const fakeAgent = new URL('./fake-agent.mjs', import.meta.url).pathname;
const shQuote = s => "'" + s.replaceAll("'", "'\\''") + "'";
for (const cli of ['float-a', 'float-b']) await fs.writeFile(path.join(bin, cli),
  `#!/bin/sh\nFAKE_NAME=${cli} exec /usr/bin/node ${shQuote(fakeAgent)} "$@"\n`, { mode: 0o755 });
await fs.mkdir(path.join(env.XDG_CONFIG_HOME, 'loom'));
await fs.writeFile(path.join(env.XDG_CONFIG_HOME, 'loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: ['A', 'B'].map(name => ({ name: 'Float ' + name, engine: 'claude', command: 'float-' + name.toLowerCase(), native_home: path.join(env.HOME, '.claude') })) }));
// 1 KiB every 20 ms per PTY (~200 KiB/s total), while recording actual input.
const fixture = path.join(base, 'stream.py');
await fs.writeFile(fixture, `import os,sys,time,select,tty
tty.setcbreak(sys.stdin.fileno())
i=0
while True:
 print('[load-'+sys.argv[1]+'] '+str(i)+' '+('x'*1024), flush=True)
 i+=1
 ready,_,_=select.select([sys.stdin],[],[],0.02)
 if ready:
  b=os.read(sys.stdin.fileno(),4096)
  with open(sys.argv[2],'ab') as f: f.write(b)
  print('INPUT:'+repr(b), flush=True)
`);
let daemon, browser, page;
const serverLog = [], results = [];
try {
  const port = await freePort(), url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  for (const stream of [daemon.stdout, daemon.stderr]) stream.on('data', b => serverLog.push(b.toString()));
  const token = await until(async () => (await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(), 'private daemon token');
  const api = async (p, body, method = body ? 'POST' : 'GET') => {
    const r = await fetch(url + p, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
    const text = await r.text();
    assert.ok(r.ok, `${method} ${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(() => api('/api/health'), 'private daemon health');
  for (const engine of engines) {
    const rootA = path.join(env.HOME, engine + '-alpha'), rootB = path.join(env.HOME, engine + '-beta');
    await fs.mkdir(rootA); await fs.mkdir(rootB);
    const a = await createProjectFixture(api, 'Alpha ' + engine, [rootA]);
    const b = await createProjectFixture(api, 'Beta ' + engine, [rootB]);
    const terms = [];
    for (let i = 0; i < 4; i++) terms.push(await api('/api/terminals', { ws: a.id, cwd: rootA, context: 'root:' + rootA,
      title: 'Load ' + i, cols: 100, rows: 30, command: ['/usr/bin/python3', '-u', fixture, String(i), path.join(base, engine + '-input-' + i)] }));
    browser = engine === 'webkit' ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    const context = await browser.newContext({ viewport: { width: 1440, height: 960 } });
    await context.addInitScript(() => Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }));
    page = await context.newPage();
    const errors = [], requests = [];
    await observePageExceptions(page, p => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
    page.on('request', r => { if (r.url().includes('/api/terminals')) requests.push({ method: r.method(), path: new URL(r.url()).pathname }); });
    await page.goto(url + '/?t=' + encodeURIComponent(token));
    await until(() => page.evaluate(() => !!window.__loom && document.documentElement.dataset.ready === '1'), engine + ' app boot complete');
    const go = async id => {
      await page.evaluate(id => window.__loom.switchWorkspace(id, null, { focus: false }), id);
      await until(() => page.evaluate(id => __loom.app.wsId === id && __loom.term.workspaceStatus() === 'ready', id), 'workspace ' + id);
    };
    await go(a.id);
    await page.evaluate(ids => {
      const L = __loom, c = L.app.ui.contexts[L.app.ui.ctx];
      const leaf = i => ({ k: 'terminal', id: ids[i] });
      c.tabs = [{ id: 'four-load', tree: { d: 'h', r: 0.5, a: { d: 'v', r: 0.5, a: leaf(0), b: leaf(1) }, b: { d: 'v', r: 0.5, a: leaf(2), b: leaf(3) } }, focus: 'terminal:' + ids[0] }];
      c.active = 'four-load';
      L.term.showContext(L.app.ui.ctx);
    }, terms.map(t => t.id));
    await until(() => page.evaluate(ids => ids.every(id => { const p = __loom.term.paneOf(id); return p?.opened && !p.syncing && p.sock?.open; }), terms.map(t => t.id)), 'four live xterms');
    const originalTree = await page.evaluate(() => JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs));
    await page.evaluate(id => { const p = __loom.term.paneOf(id); p.focus(); window.__originalPane = p; window.__originalSock = p.sock; }, terms[0].id);
    // The actual terminal tab context menu is the discoverable entry.
    await page.locator('.tabs .tab[data-tab="four-load"]').click({ button: 'right' });
    await page.getByRole('menuitem', { name: '放入浮动终端', exact: true }).click();
    await page.locator('.floating-terminal').waitFor({ state: 'visible' });
    assert.ok(await page.getByRole('button', { name: '收起浮动终端', exact: true }).locator('svg path').count(), 'collapse uses a real shared icon');
    assert.ok(await page.locator('.floating-terminal-resize svg path').count(), 'resize uses a real shared icon');
    assert.equal(await page.evaluate(() => __loom.term.paneOf(__originalPane.id) === __originalPane && __originalPane.sock === __originalSock), true, 'same pane/socket');
    assert.equal(await page.evaluate(() => JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs)), originalTree, 'source split layout stays exact');
    await go(b.id);
    await page.locator('.floating-terminal .xterm').waitFor({ state: 'visible' });
    assert.equal(await page.evaluate(() => __originalPane.el.isConnected && __originalPane.sock === __originalSock && !__originalPane.released), true, 'cross-workspace pane/socket retained');
    await page.locator('.floating-terminal .xterm-helper-textarea').focus();
    await page.keyboard.type('CROSS_WORKSPACE_INPUT');
    await page.keyboard.press('Enter');
    await until(async () => (await fs.readFile(path.join(base, engine + '-input-0'), 'utf8')).includes('CROSS_WORKSPACE_INPUT'), 'actual original PTY input');
    await page.evaluate(() => {
      const data = new DataTransfer(); data.setData('text/plain', 'PASTED_FLOAT');
      document.querySelector('.floating-terminal .xterm-helper-textarea').dispatchEvent(new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: data }));
    });
    await until(async () => (await fs.readFile(path.join(base, engine + '-input-0'), 'utf8')).includes('PASTED_FLOAT'), 'existing paste handler reaches original PTY');
    assert.equal(await page.evaluate(ctx => !!__loom.app.ui.contexts[ctx], 'root:' + rootA), false, 'foreign source context never enters B layout');
    const font = await page.evaluate(() => __loom.term.focusedPane().term.options.fontSize);
    await page.evaluate(() => __loom.term.zoomTerminals(1));
    assert.ok(await page.evaluate(n => __loom.term.focusedPane().term.options.fontSize > n, font), 'floating terminal uses existing font zoom');
    await page.evaluate(() => __loom.term.zoomTerminals(0));
    for (let i = 1; i < 4; i++) assert.equal(fsSync.existsSync(path.join(base, engine + '-input-' + i)), false, 'no broadcast to other PTYs');
    // Existing terminal search/addon and its keyboard focus, inside the frame.
    await page.keyboard.press('Meta+f');
    const search = page.locator('.floating-terminal .term-search input').first();
    await search.fill('[load-0]');
    await until(() => page.evaluate(() => !!__loom.term.focusedPane()?.searchAddon), 'original search addon');
    await search.press('Escape');
    const inputBefore = await fs.readFile(path.join(base, engine + '-input-0'), 'utf8');
    await page.keyboard.press('Escape');
    await until(async () => (await fs.readFile(path.join(base, engine + '-input-0'), 'utf8')).length > inputBefore.length, 'Escape reaches terminal program');
    assert.equal(await page.locator('.floating-terminal').isVisible(), true);
    await page.getByRole('button', { name: '收起浮动终端', exact: true }).click();
    await page.locator('.floating-terminal-trigger.new-activity').waitFor({ state: 'visible' });
    assert.match(await page.locator('.floating-terminal-trigger').getAttribute('aria-label'), /有新输出/);
    await page.screenshot({ path: path.join(shots, engine + '-collapsed-activity.png') });
    await page.reload();
    await page.locator('.floating-terminal-trigger.new-activity').waitFor({ state: 'visible' });
    assert.equal(await page.evaluate(id => __loom.term.floatingTerminalState()?.id === id && __loom.term.floatingTerminalState().collapsed, terms[0].id), true, 'collapsed binding restores and new stream data marks activity');
    await until(() => page.evaluate(id => !!__loom.term.paneOf(id)?.sock?.open, terms[0].id), 'restored collapsed stream');
    await page.evaluate(id => { window.__originalPane = __loom.term.paneOf(id); window.__originalSock = __originalPane.sock; }, terms[0].id);
    // Budget pressure never releases the collapsed pane or loses its stream.
    await page.evaluate(() => __loom.term.termPool.setMax(1));
    assert.equal(await page.evaluate(() => !__originalPane.released && __originalPane.sock === __originalSock), true);
    await page.keyboard.press('Meta+Shift+j');
    await page.locator('.floating-terminal').waitFor({ state: 'visible' });
    assert.equal(await page.locator('.floating-terminal-trigger').getAttribute('aria-label').then(s => s.includes('有新输出')), false);
    // Re-open other live panes before the performance run (pool pressure was
    // already verified). Four producers keep writing throughout the run.
    await page.evaluate(() => __loom.term.termPool.setMax(40));
    await go(a.id);
    await until(() => page.evaluate(ids => ids.every(id => { const p = __loom.term.paneOf(id); return p?.opened && p.sock?.open && !p.syncing && p.term.buffer.active.length > p.term.rows; }), terms.map(t => t.id)), 'four live parsers after budget test');
    await go(b.id);
    await page.evaluate(() => {
      window.__floatPerf = { events: [], commit: [], frame: [] };
      let last = null;
      document.addEventListener('pointermove', e => {
        if (!document.body.classList.contains('dragging')) return;
        last = { at: performance.now(), recorded: false };
        __floatPerf.events.push(last.at);
      }, true);
      new MutationObserver(() => {
        if (!last || last.recorded) return;
        last.recorded = true;
        const at = last.at;
        __floatPerf.commit.push(performance.now() - at);
        requestAnimationFrame(() => __floatPerf.frame.push(performance.now() - at));
      }).observe(document.querySelector('.floating-terminal'), { attributes: true, attributeFilter: ['style'] });
    });
    const drag = async (selector, dx, dy) => {
      const box = await page.locator(selector).boundingBox(); assert.ok(box);
      const x = box.x + box.width / 2, y = box.y + box.height / 2;
      await page.mouse.move(x, y); await page.mouse.down();
      for (let i = 1; i <= 30; i++) { await page.mouse.move(x + dx * i / 30, y + dy * i / 30); await sleep(12); }
      await page.mouse.up();
    };
    const hostBefore = hostCounters();
    await drag('.floating-terminal-move', -280, -170);
    await drag('.floating-terminal-resize', 160, 110);
    assert.equal(await page.evaluate(() => document.body.classList.contains('dragging')), false, 'drag ends cleanly');
    const perf = await page.evaluate(() => __floatPerf);
    const stats = list => { const a = [...list].sort((a, b) => a - b); return { n: a.length, p50: a[Math.floor(a.length * 0.5)], p95: a[Math.floor(a.length * 0.95)], max: a.at(-1) }; };
    const metrics = { commitMs: stats(perf.commit), frameMs: stats(perf.frame) };
    // How many frames the drag gets and how soon each comes depend on how much CPU the host leaves
    // the renderer, so the sample count and the 150 ms budget apply when the host was quiet during
    // the drag. Otherwise the measured values are reported, not compared, and only a stalled
    // renderer fails.
    const hostAfter = hostCounters(), busy = hostBusy(hostBefore, hostAfter);
    const quiet = busy === null || (busy < 50 && hostAfter.memUsedPercent <= 50);
    assert.ok(metrics.commitMs.n >= 3 && metrics.frameMs.n > 0, `drag samples: ${JSON.stringify(metrics)}`);
    console.log(engine, 'drag metrics', JSON.stringify(metrics), busy === null ? 'host load unknown; enforcing the 150 ms budget' : `host CPU busy ${busy.toFixed(0)}% memory used ${hostAfter.memUsedPercent.toFixed(0)}%`);
    if (quiet) {
      assert.ok(metrics.commitMs.n >= 20, 'pointer load samples');
      assert.ok(metrics.frameMs.p95 < 150, `responsive drag/resize: ${JSON.stringify(metrics)}`);
    } else {
      console.log(`⚠ ${engine}: 拖动期间主机 CPU 占用 ${busy.toFixed(0)}%、内存已用 ${hostAfter.memUsedPercent.toFixed(0)}%，采样数 ${metrics.commitMs.n}、帧时延 p95 ${metrics.frameMs.p95.toFixed(0)} ms 不与预算（≥ 20 个、150 ms）比较，只要求有样本且 < 2000 ms`);
      assert.ok(metrics.commitMs.n >= 3, `pointer load samples: ${JSON.stringify(metrics)}`);
      assert.ok(metrics.frameMs.p95 < 2000, `renderer stalled while dragging on a busy host: ${JSON.stringify(metrics)}`);
    }
    const frame = page.locator('.floating-terminal');
    const resized = await frame.boundingBox();
    const fits = async () => page.evaluate(() => {
      const r = document.querySelector('.floating-terminal').getBoundingClientRect(), side = document.querySelector('#sidebar').getBoundingClientRect(), main = document.querySelector('#main').getBoundingClientRect();
      return r.left >= side.right && r.bottom <= main.bottom && r.top >= main.top && r.right <= main.right;
    });
    assert.equal(await fits(), true, 'sidebar/titlebar/statusbar stay reachable');
    await page.screenshot({ path: path.join(shots, engine + '-cross-workspace.png') });
    // Keyboard movement, keyboard sizing and Escape on the frame (not shell).
    const handle = page.getByRole('button', { name: '移动浮动终端', exact: true });
    await handle.focus(); await handle.press('ArrowRight');
    assert.ok((await frame.boundingBox()).x > resized.x, 'keyboard moves frame');
    const size = page.getByRole('button', { name: '调整浮动终端大小', exact: true });
    const beforeSize = await frame.boundingBox(); await size.focus(); await size.press('ArrowLeft');
    assert.ok((await frame.boundingBox()).width < beforeSize.width, 'keyboard resizes frame');
    await size.press('Escape');
    assert.equal(await page.locator('.floating-terminal-trigger').evaluate(el => el === document.activeElement), true, 'frame Escape returns focus to trigger');
    // ⌘K has a floating entry across workspaces; it opens without switching.
    await page.keyboard.press('Meta+k');
    const pal = page.locator('.palette input'); await pal.fill('浮动终端');
    await page.getByRole('option', { name: /^浮动终端 ·/ }).click();
    await frame.waitFor({ state: 'visible' });
    assert.equal(await page.evaluate(() => __loom.app.wsId), b.id);
    // Cancellation/lost capture always clears the shared iframe drag mask.
    const headerBox = await handle.boundingBox();
    await page.mouse.move(headerBox.x + 20, headerBox.y + 10); await page.mouse.down();
    await page.mouse.move(headerBox.x + 30, headerBox.y + 20);
    await handle.evaluate(el => el.dispatchEvent(new PointerEvent('pointercancel', { pointerId: 1, bubbles: true })));
    await page.mouse.up();
    assert.equal(await page.evaluate(() => document.body.classList.contains('dragging')), false, 'pointercancel restores iframe interactions');
    // Exact geometry + original terminal binding restore while B is selected.
    const saved = await page.evaluate(() => __loom.term.floatingTerminalState());
    await page.reload();
    await until(() => page.evaluate(id => __loom.app.wsId === id && !!__loom.term.floatingTerminalState(), b.id), 'reload on B');
    await frame.locator('.xterm').waitFor({ state: 'visible' });
    assert.deepEqual(await page.evaluate(() => __loom.term.floatingTerminalState()), saved);
    await page.locator('.floating-terminal .xterm-helper-textarea').focus(); await page.keyboard.type('AFTER_RELOAD');
    await until(async () => (await fs.readFile(path.join(base, engine + '-input-0'), 'utf8')).includes('AFTER_RELOAD'), 'input after reload');
    await page.setViewportSize({ width: 760, height: 550 });
    await until(fits, 'small viewport keeps frame controls reachable');
    await page.screenshot({ path: path.join(shots, engine + '-narrow.png') });
    await page.setViewportSize({ width: 1440, height: 960 });
    // Closing via the existing command key returns the terminal without DELETE.
    await page.locator('.floating-terminal .xterm-helper-textarea').focus(); await page.keyboard.press('Meta+w');
    await frame.waitFor({ state: 'hidden' });
    assert.equal((await api('/api/terminals/' + terms[0].id)).alive, true, 'closing view keeps original process');
    assert.equal(requests.some(r => r.method === 'DELETE'), false, 'no terminal DELETE');
    await go(a.id);
    await until(() => page.evaluate(id => !!__loom.term.paneOf(id)?.el.closest('.term-tabview') && __loom.term.paneOf(id).host.offsetWidth > 0, terms[0].id), 'returned to original split');
    assert.equal(await page.evaluate(() => JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs)), originalTree);
    await until(() => page.evaluate(ids => ids.every(id => { const p = __loom.term.paneOf(id); return p?.opened && !p.syncing && p.term.buffer.active.length > p.term.rows; }), terms.map(t => t.id)), 'four returned terminal screens');
    await page.screenshot({ path: path.join(shots, engine + '-returned.png') });
    // New command palette entries can open, toggle and return an existing pane.
    await page.evaluate(id => __loom.term.focusTerminal(id), terms[0].id);
    await page.keyboard.press('Meta+Shift+p'); await page.locator('.palette input').fill('>将当前终端放入浮层');
    await page.getByRole('option', { name: '将当前终端放入浮层', exact: true }).click();
    await frame.waitFor({ state: 'visible' });
    await page.getByRole('button', { name: '关闭浮层并放回终端', exact: true }).click();

    // Linux has no WKWebView. Use the same captured shell messages as the
    // browser-address e2e, with a real browser pane and a fixture tab feed.
    await page.evaluate(id => __loom.term.floatTerminal(id), terms[0].id);
    await go(b.id);
    await page.evaluate(() => {
      window.__nativeMessages = [];
      window.webkit = { messageHandlers: { loom: { postMessage: m => __nativeMessages.push(structuredClone(m)) } } };
      const ws = __loom.app.wsId;
      // Replace only the native tab directory feed for this Linux fixture.
      // The daemon has no Mac tab catalog and would otherwise overwrite the
      // injected tab with an asynchronous empty directory push.
      __loom.browser._debug.socket.suspend();
      __loom.browser._debug.socket.live = true;
      __loom.browser._debug.socket.message({ type: 'tabs', ws, tabs: [{ id: 'float-web', ws, owner: 'user', title: 'Floating test', url: 'https://example.test/' }], active: 'float-web' });
      __loom.browser.newBrowserPane({ tab: 'float-web', focus: false });
    });
    const overlayMatches = selector => page.evaluate(selector => {
      const el = document.querySelector(selector), r = el?.getBoundingClientRect();
      const m = __nativeMessages.filter(m => m.type === 'browserOverlay' && m.ws === __loom.app.wsId).at(-1);
      return !!r && m?.hostID === __loom.activeHostID() && m.rects.some(x =>
        Math.abs(x.x - r.left) < 1 && Math.abs(x.y - r.top) < 1 && Math.abs(x.width - r.width) < 1 && Math.abs(x.height - r.height) < 1);
    }, selector);
    await until(() => overlayMatches('.floating-terminal'), 'floating frame registered over browser');
    const coverage = await page.evaluate(() => {
      const p = [...__loom.browser._debug.panes.values()].find(p => p.cur()?.id === 'float-web');
      const frame = p.frame(), r = document.querySelector('.floating-terminal').getBoundingClientRect(), b = frame.rect;
      const area = Math.max(0, Math.min(r.right, b.x + b.width) - Math.max(r.left, b.x)) * Math.max(0, Math.min(r.bottom, b.y + b.height) - Math.max(r.top, b.y));
      const sent = __nativeMessages.filter(m => m.type === 'browserFrame' && m.tab === 'float-web').at(-1);
      return { area, pageArea: b.width * b.height, visible: sent?.visible, native: p.native };
    });
    assert.equal(coverage.native, true);
    assert.equal(coverage.visible, true, 'floating view does not hide the whole native page');
    assert.ok(coverage.area > 0 && coverage.area < coverage.pageArea, 'only intersecting part of page yields to floating frame');
    await handle.focus(); await handle.press('ArrowLeft');
    await until(() => overlayMatches('.floating-terminal'), 'moved body-level floating frame updates bridge rectangle');
    // The file column on the right is outside the native page. Move the
    // bottom-right trigger over the page before asserting its cutout too.
    for (let i = 0; i < 8; i++) await handle.press('Shift+ArrowLeft');
    await until(() => overlayMatches('.floating-terminal'), 'frame moved inside browser bounds');
    await page.getByRole('button', { name: '收起浮动终端', exact: true }).click();
    await until(() => overlayMatches('.floating-terminal-trigger'), 'collapsed trigger registered over browser');
    assert.equal(await page.evaluate(() => {
      const m = __nativeMessages.filter(m => m.type === 'browserOverlay').at(-1);
      return m.rects.some(r => r.width > 300 && r.height > 180);
    }), false, 'hidden floating frame releases its old rectangle');
    await page.evaluate(async () => {
      const notes = await import('/js/workspace-notes.js');
      notes.openWorkspaceDetails(__loom.app.ws, { x: 600, y: 300 });
    });
    await until(() => overlayMatches('.ws-details-pop'), 'workspace details registered over browser');
    await page.getByRole('button', { name: '关闭工作区详情', exact: true }).click();
    await page.locator('.floating-terminal-trigger').click();
    await page.screenshot({ path: path.join(shots, engine + '-browser-overlap.png') });
    await page.getByRole('button', { name: '关闭浮层并放回终端', exact: true }).click();
    await page.evaluate(async () => {
      const p = [...__loom.browser._debug.panes.values()].find(p => p.cur()?.id === 'float-web');
      await __loom.term.closePane(p.key, { ask: false });
      delete window.webkit;
    });

    // Real restart and CLI-switch endpoints, real replacement PTYs. The
    // shared fake Claude writes the native transcript/hook evidence required
    // by resume; only the model itself is replaced by this local fixture.
    await go(a.id);
    const agent = await api('/api/agents', { ws: a.id, cwd: rootA, context: 'root:' + rootA, profile: 'Float A', cols: 100, rows: 30 });
    await page.evaluate(info => __loom.term.adoptTerminal(info, { placement: 'tab', focus: true }), agent);
    await until(() => page.evaluate(id => !!__loom.term.paneOf(id), agent.id), 'new Agent pane');
    await page.evaluate(id => __loom.term.floatTerminal(id), agent.id);
    await frame.locator('.xterm-helper-textarea').focus();
    await page.keyboard.type('establish resumable session'); await page.keyboard.press('Enter');
    await until(async () => (await api('/api/agents/' + agent.agent.run)).state === 'done', 'Agent first turn completed');
    await until(() => page.evaluate(({ run, id }) => {
      const card = __loom.app.agents.get(run);
      return card?.terminal === id && card.state === 'done';
    }, { run: agent.agent.run, id: agent.id }), 'current Agent card reflects completed turn');
    const agentBinding = await page.evaluate(() => __loom.term.floatingTerminalState());
    await frame.locator('.xterm-helper-textarea').focus();
    assert.equal(await page.evaluate(() => window.loom.command('restartAgent')), true, 'restart current floating Agent command accepted');
    await until(() => page.evaluate(old => {
      const s = __loom.term.floatingTerminalState(), p = s && __loom.term.paneOf(s.id);
      return s?.id !== old && p?.sock?.open && p.el.closest('.floating-terminal');
    }, agent.id), 'restarted Agent stays in floating frame');
    const restarted = await page.evaluate(() => __loom.term.floatingTerminalState());
    assert.deepEqual({ ...restarted, id: agentBinding.id }, agentBinding, 'same-workspace restart retains geometry and ownership');
    assert.equal((await api('/api/terminals/' + restarted.id)).agent.run, agent.agent.run, 'same Agent run');
    const ended = await fetch(url + '/api/terminals/' + agent.id, { headers: { Authorization: `Bearer ${token}` } });
    assert.equal(ended.status, 404, 'restart removed the old Agent PTY');
    assert.equal((await ended.json()).code, 'terminal_not_found');
    // Complete a turn on the replacement PTY before testing the between-turn
    // CLI switch. A socket opens before the CLI's startup hooks have settled.
    await frame.locator('.xterm-helper-textarea').focus();
    await page.keyboard.type('prepare CLI switch'); await page.keyboard.press('Enter');
    await until(() => page.evaluate(id => {
      const b = __loom.term.paneOf(id)?.term?.buffer.active;
      return b && Array.from({ length: b.length }, (_, i) => b.getLine(i)?.translateToString()).join('\n').includes('完成：prepare CLI switch');
    }, restarted.id), 'replacement Agent receives and completes input');
    await until(async () => (await api('/api/agents/' + agent.agent.run)).state === 'done', 'replacement Agent turn completed');
    await go(b.id);
    await until(() => page.evaluate(({ run, id }) => {
      const card = [...__loom.app.agentsByWs.values()].flat().find(a => a.run === run);
      return card?.terminal === id && card.state === 'done';
    }, { run: agent.agent.run, id: restarted.id }), 'foreign Agent card reflects completed replacement turn');
    await page.getByRole('button', { name: '收起浮动终端', exact: true }).click();
    const switched = await page.evaluate(async run => {
      const { restartOnProfile } = await import('/js/restart.js');
      const card = [...__loom.app.agentsByWs.values()].flat().find(a => a.run === run);
      return restartOnProfile([card], 'Float B');
    }, agent.agent.run);
    assert.ok(switched[0].res, JSON.stringify(switched));
    const newId = switched[0].res.terminal.id;
    await until(() => page.evaluate(id => __loom.term.floatingTerminalState()?.id === id && __loom.term.paneOf(id)?.sock?.open, newId), 'foreign collapsed floating Agent uses replacement id');
    const switchedBinding = await page.evaluate(() => __loom.term.floatingTerminalState());
    assert.deepEqual(switchedBinding, { ...restarted, id: newId, collapsed: true }, 'CLI switch retains source workspace and frame');
    assert.equal((await api('/api/terminals/' + newId)).agent.profile, 'Float B');
    assert.equal(await page.evaluate(() => __loom.app.wsId), b.id, 'CLI switch stays on selected workspace');
    await page.reload();
    await until(() => page.evaluate(id => __loom.term.floatingTerminalState()?.id === id && __loom.term.paneOf(id)?.sock?.open, newId), 'replacement binding survives reload on another workspace');
    await page.locator('.floating-terminal-trigger').click();
    await until(() => page.evaluate(id => {
      const p = __loom.term.paneOf(id), b = p?.term?.buffer.active;
      return b && Array.from({ length: b.length }, (_, i) => b.getLine(i)?.translateToString()).join('\n').includes('float-b (fake Claude Code)');
    }, newId), 'replacement CLI output visible inside floating frame');
    assert.equal(await frame.locator('.floating-terminal-message').count(), 0, 'no stale-id connection failure');
    await page.screenshot({ path: path.join(shots, engine + '-restarted-cli.png') });
    await page.getByRole('button', { name: '关闭浮层并放回终端', exact: true }).click();
    await api('/api/terminals/' + newId, undefined, 'DELETE');
    assert.deepEqual(errors, [], 'no page errors');
    results.push({ engine, pass: true, metrics, coverage, load: '4 PTYs, 1024 bytes/20ms each', assertions: 'same pane/socket; exact source split; cross-workspace input; no broadcast; search; Escape; activity; pool pressure; drag/resize; keyboard; palettes; reload; viewport; close keeps PTY; browser intersection; moved/collapsed overlay rects; workspace details overlay; Agent restart; cross-workspace collapsed CLI switch; new-id reload/output' });
    console.log('PASS', engine, JSON.stringify(metrics));
    await context.close(); await browser.close(); browser = null;
    for (const t of terms) await api('/api/terminals/' + t.id, undefined, 'DELETE');
  }
} catch (e) {
  if (page) { try {
    await page.screenshot({ path: path.join(shots, 'failure.png') });
    await fs.writeFile(path.join(shots, 'failure-state.json'), JSON.stringify(await page.evaluate(() => ({
      binding: window.__loom?.term.floatingTerminalState(),
      agents: [...(window.__loom?.app.agentsByWs.values() || [])].flat().map(a => ({ run: a.run, terminal: a.terminal, state: a.state })),
      overlays: [...document.querySelectorAll('[data-native-overlay]')].map(el => ({ class: el.className, hidden: el.hidden,
        display: getComputedStyle(el).display, rect: el.getBoundingClientRect().toJSON() })),
      panes: [...(window.__loom?.browser._debug.panes.values() || [])].map(p => ({ native: p.native, frame: p.frame() })),
      messages: window.__nativeMessages?.slice(-30),
    })), null, 2));
  } catch {} }
  await fs.writeFile(path.join(shots, 'server.log'), serverLog.join(''));
  throw e;
} finally {
  await fs.writeFile(path.join(shots, 'results.json'), JSON.stringify(results, null, 2));
  await browser?.close();
  if (daemon) { try { process.kill(-daemon.pid, 'SIGTERM'); } catch {} }
  const left = await stopOwned(recordOwned(env), env);
  assert.deepEqual(left, [], 'all private processes cleaned up');
  await fs.rm(base, { recursive: true, force: true });
}
console.log('e2e-floating-terminal: all checks passed');
