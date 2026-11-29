#!/usr/bin/env node
// uxload1 F5: real loomd/ptyd, 24 tabs, four streaming Agents and 240 native
// sessions. Timings start at the trusted input event and end at the first rAF
// with ready content (or a live, focused terminal), in both browser engines.
// Latency is reported as data; correctness checks determine the exit status.
//
// node web/dev/e2e-interaction-perf.mjs --loomd BIN [--engine both|chromium|webkit]
//   [--shots DIR] [--attach env.json] [--n 12] [--only history,file,split,workspace,tab,overview]
// --attach reuses ONLY an explicitly supplied private uxload1 fixture.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { loomdBinary, chromePath, opt } from './e2e-args.mjs';
import { startEnv } from './perf/interaction-fixture.mjs';
import { disposeAll, finishResources, registerDisposer } from './test-resources.mjs';

const argv = process.argv.slice(2), n = Number(opt(argv, '--n', '12'));
assert.ok(Number.isInteger(n) && n >= 12, '--n must be at least 12');
const engine = opt(argv, '--engine', 'chromium');
const engines = engine === 'both' ? ['chromium', 'webkit'] : [engine];
assert.ok(engines.every(e => ['chromium', 'webkit'].includes(e)), 'unknown engine');
const only = new Set(opt(argv, '--only', 'history,file,split,workspace,tab,overview').split(','));
assert.ok(only.size && [...only].every(op => ['history', 'file', 'split', 'workspace', 'tab', 'overview'].includes(op)), 'unknown operation');
const out = path.resolve(opt(argv, '--shots') || fs.mkdtempSync(path.join(os.tmpdir(), 'argo-interaction-perf-')));
fs.mkdirSync(out, { recursive: true });
const sleep = ms => new Promise(r => setTimeout(r, ms));
const attach = opt(argv, '--attach');
const offscreenFile = argv.includes('--offscreen-file');
let fixture, browser;
const results = {};
const checks = [], profiles = {};
const check = (ok, message) => { checks.push({ ok, message }); if (!ok) console.error('FAIL', message); };
registerDisposer(() => browser?.close());
try {
  let env;
  if (attach) env = JSON.parse(fs.readFileSync(attach, 'utf8'));
  else {
    fixture = await startEnv({ out, binary: loomdBinary(argv, out), log: console.log });
    env = { BASE: fixture.BASE, token: fixture.token, fx: fixture.fx };
  }
  assert.notEqual(new URL(env.BASE).port, '3432', 'use a private daemon');
  assert.ok(env.fx.base.startsWith(fs.realpathSync(os.tmpdir()) + path.sep), 'use a temporary fixture HOME');
  // Indexing native transcripts is a separate cold-start operation. Every
  // timed opening below still reads fresh data from the real Vault endpoint.
  const deadline = Date.now() + 30000;
  for (;;) {
    const r = await fetch(env.BASE + '/api/sessions/vault?limit=100', { headers: { Authorization: `Bearer ${env.token}` } });
    assert.ok(r.ok, 'private session index available');
    const v = await r.json();
    if (!v.scan.scanning && v.total === 240) break;
    assert.ok(Date.now() < deadline, '240-session index ready within 30 seconds');
    await sleep(500);
  }
  const mod = await import(process.env.LOOM_PLAYWRIGHT ? pathToFileURL(process.env.LOOM_PLAYWRIGHT).href : 'playwright-core');
  const pw = mod.default || mod;
  for (const engine of engines) {
    browser = await pw[engine].launch({ headless: true, ...(fixture ? { env: fixture.env } : {}), ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
    await context.addInitScript(() => {
      Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true });
      window.webkit = { messageHandlers: { loom: { postMessage() {} } } };
      window.loomNative = { hostID: 'interaction-fixture' };
      const get = HTMLCanvasElement.prototype.getContext;
      HTMLCanvasElement.prototype.getContext = function (kind, ...args) { return /webgl/i.test(kind) ? null : get.call(this, kind, ...args); };
      const u = window.__interaction = { counts: {}, events: {}, pending: null, removed: [], profile: false, calls: [], requests: [], phase: 'setup' };
      for (const kind of ['pointerdown', 'keydown']) addEventListener(kind, e => { if (e.isTrusted) { u.counts[kind] = (u.counts[kind] || 0) + 1; u.events[kind] = e.timeStamp; if (u.phase === 'input-wait' && u.input.kind === kind && u.counts[kind] > u.input.before) u.phase = 'interaction'; } }, true);
      const live = p => p?.sock?.state === 'open' && !p.syncing;
      const visible = el => !!el?.offsetParent;
      const conditions = {
        history: () => visible(document.querySelector('.ahp')) && document.querySelectorAll('.ahp-row').length === 100,
        file: name => { const p = document.querySelector('.file-view-pane'); return visible(p) && p.dataset.file.endsWith('/' + name) && p.textContent.includes('package src'); },
        split: keys => { const id = document.activeElement?.closest('.pane')?.dataset.term; return id && !keys.includes(id) && live(__loom.term.paneOf(id)); },
        tab: id => document.activeElement?.closest('.pane')?.dataset.term === id && live(__loom.term.paneOf(id)),
        workspace: id => __loom.app.wsId === id && document.querySelector('#statusbar .ctx')?.textContent.includes(__loom.app.ws.name),
        overview: () => visible(document.querySelector('#overview')) && document.querySelectorAll('#overview .ov-card').length >= 9,
      };
      u.arm = (kind, op, arg, skip = 0) => {
        const before = (u.counts[kind] || 0) + skip;
        u.input = { kind, before };
        u.phase = 'input-wait';
        u.pending = new Promise((resolve, reject) => {
          const started = performance.now();
          const step = () => {
            if ((u.counts[kind] || 0) > before && conditions[op](arg)) { u.phase = 'cleanup'; return resolve(performance.now() - u.events[kind]); }
            if (performance.now() - started > 10000) return reject(new Error(op + ' timed out'));
            requestAnimationFrame(step);
          };
          requestAnimationFrame(step);
        });
      };
      u.watchMounts = () => {
        u.removed = [];
        u.observer?.disconnect();
        u.observer = new MutationObserver(records => {
          for (const r of records) for (const node of r.removedNodes) {
            if (node.nodeType !== 1) continue;
            for (const p of [node, ...node.querySelectorAll('.pane[data-term]')]) if (p.matches('.pane[data-term]')) u.removed.push(p.dataset.term);
          }
        });
        u.observer.observe(document.querySelector('.term-body'), { childList: true, subtree: true });
      };
    });
    const page = await context.newPage(), errors = [], terminalReads = [], vaultResponses = [];
    let vaultReads = 0;
    page.on('pageerror', e => errors.push(e.message));
    page.on('request', r => { if (new URL(r.url()).pathname === '/api/terminals') terminalReads.push(Date.now()); });
    page.on('request', r => { if (new URL(r.url()).pathname === '/api/sessions/vault') vaultReads++; });
    page.on('response', r => {
      if (new URL(r.url()).pathname !== '/api/sessions/vault') return;
      vaultResponses.push(r.json().then(v => ({ scanning: v.scan.scanning })).catch(e => ({ error: e.message })));
    });
    await page.goto(`${env.BASE}/?t=${encodeURIComponent(env.token)}&ws=${encodeURIComponent(env.fx.ws.a)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    console.log(engine, 'page ready');
    // The background connection queue deliberately paces scrollback replay.
    // Measure steady interaction after all 24 terminals are live, as in the
    // uxload1 matrix (its tab/split scenarios warm the queue before history).
    try {
      await page.waitForFunction(() => {
        const panes = __loom.term.allPanes().filter(p => p.kind === 'terminal');
        return panes.length === 24 && panes.every(p => p.sock?.state === 'open' && !p.syncing);
      }, null, { timeout: 90000 });
    } catch (error) {
      const readiness = await page.evaluate(() => ({ ws: __loom.app.wsId, ctx: __loom.app.ctx, panes: __loom.term.allPanes().map(p => ({ id: p.id, kind: p.kind, state: p.sock?.state, syncing: p.syncing })) }));
      fs.writeFileSync(path.join(out, `readiness-${engine}.json`), JSON.stringify({ readiness, errors }, null, 2));
      throw error;
    }
    console.log(engine, '24 terminals live');
    await sleep(500);
    const cdp = engine === 'chromium' ? await context.newCDPSession(page) : null;
    if (cdp) { await cdp.send('Profiler.enable'); await cdp.send('Profiler.setSamplingInterval', { interval: 200 }); await cdp.send('Performance.enable'); }
    await page.evaluate(() => {
      const u = __interaction;
      const wrapped = new WeakMap();
      const wrap = (target, key, label = key) => {
        const original = target?.[key];
        if (typeof original !== 'function') return;
        if (wrapped.get(target)?.has(key)) return;
        if (!wrapped.has(target)) wrapped.set(target, new Set());
        wrapped.get(target).add(key);
        target[key] = function (...args) {
          if (!u.profile) return original.apply(this, args);
          const started = performance.now(), phase = u.phase;
          let value;
          try { return value = original.apply(this, args); }
          finally { u.calls.push({ key: label, duration: performance.now() - started, phase, ...(key === '_measure' ? { width: value } : {}) }); }
        };
      };
      const terminal = __loom.term.allPanes().find(p => p.kind === 'terminal');
      for (const key of ['ensureOpen', 'applyMeasuredGrid', 'refit', 'resizeScreen', 'focus']) wrap(Object.getPrototypeOf(terminal), key);
      for (const key of ['fit', 'proposeDimensions']) wrap(Object.getPrototypeOf(terminal.fit), key);
      for (const key of ['open', 'resize', 'focus']) wrap(Object.getPrototypeOf(terminal.term), key, 'xterm.' + key);
      const opened = __loom.term.allPanes().find(p => p.term?._core?._renderService?._renderer?.value);
      const render = opened.term._core._renderService, renderer = render._renderer.value;
      for (const key of ['_renderRows', 'handleBlur', 'handleFocus', 'handleResize', 'handleCharSizeChanged', 'handleSelectionChanged']) wrap(Object.getPrototypeOf(render), key, 'render.' + key);
      for (const key of ['renderRows', 'handleBlur', 'handleFocus', 'handleResize', '_updateDimensions', '_injectCss']) wrap(Object.getPrototypeOf(renderer), key, 'dom.' + key);
      if (renderer._widthCache) for (const key of ['_measure', 'clear']) wrap(Object.getPrototypeOf(renderer._widthCache), key, 'width.' + key);
      wrap(Object.getPrototypeOf(opened.term._core._charSizeService), 'measure', 'char.measure');
      const fetch = window.fetch;
      window.fetch = function (input, init) {
        if (u.profile) {
          const url = new URL(input instanceof Request ? input.url : String(input), location.href);
          if (url.pathname === '/api/terminals') u.requests.push({ url: url.pathname + url.search, method: init?.method || input.method || 'GET', phase: u.phase, stack: new Error().stack });
        }
        return fetch.apply(this, arguments);
      };
    });
    const measure = async (kind, op, arg, input, skip = 0) => {
      await page.evaluate(([kind, op, arg, skip]) => { __interaction.arm(kind, op, arg, skip); }, [kind, op, arg, skip]);
      await input();
      try { return await page.evaluate(() => __interaction.pending); }
      catch (error) {
        const state = await page.evaluate(() => ({ counts: __interaction.counts, history: { shown: !!document.querySelector('.ahp')?.offsetParent, count: document.querySelectorAll('.ahp-row').length, status: document.querySelector('.ahp-count')?.textContent }, vault: document.querySelectorAll('.vault-row').length, focused: document.activeElement?.closest('.pane')?.dataset.pane, files: [...document.querySelectorAll('.file-view-pane')].map(p => ({ path: p.dataset.file, shown: !!p.offsetParent, text: p.textContent.slice(0, 80) })) }));
        fs.writeFileSync(path.join(out, `failure-${engine}-${op}.json`), JSON.stringify({ state, errors }, null, 2));
        throw error;
      }
    };
    const click = async (locator, op, arg) => {
      await locator.scrollIntoViewIfNeeded();
      const box = await locator.boundingBox();
      assert.ok(box, 'input target visible');
      return measure('pointerdown', op, arg, () => page.mouse.click(box.x + box.width / 2, box.y + box.height / 2));
    };
    const focus = async id => {
      await page.evaluate(id => __loom.term.focusTerminal(id), id);
      await page.waitForFunction(id => { const p = __loom.term.paneOf(id); return p?.sock?.state === 'open' && !p.syncing && document.activeElement?.closest('.pane')?.dataset.term === id; }, id);
      await sleep(150);
    };
    const closeActive = () => page.evaluate(async () => { const p = __loom.term.focusedPane(); await __loom.term.closePane(p.key, { ask: false }); });
    const nav = name => page.locator('#sidebar .sb-nav-item').filter({ hasText: name });
    const sample = async (op, run) => {
      if (!only.has(op)) return;
      const values = [], readsBefore = terminalReads.length, vaultBefore = vaultReads, responsesBefore = vaultResponses.length, started = Date.now();
      for (let i = 0; i < n; i++) { values.push(await run(i)); await sleep(200); }
      const sorted = values.toSorted((a, b) => a - b);
      const stats = { n, p50: sorted[Math.floor(n * .5)], p95: sorted[Math.floor(n * .95)], raw: values };
      (results[engine] ||= {})[op] = stats;
      console.log(engine, op, JSON.stringify(stats));
      if (op === 'history' || op === 'file') {
        // The independent 20-second fallback read may land in this window.
        // Opening and closing a local pane must add no terminal-list reads.
        const fallbackReads = Math.ceil((Date.now() - started) / 20000);
        stats.terminalReads = terminalReads.length - readsBefore;
        check(stats.terminalReads <= fallbackReads, `${engine} ${op} adds no terminal-list reads`);
      }
      if (op === 'history') {
        const responses = await Promise.all(vaultResponses.slice(responsesBefore));
        stats.reads = vaultReads - vaultBefore;
        stats.scanResponses = responses.filter(r => r.scanning).length;
        console.log(engine, 'history reads', JSON.stringify({ reads: stats.reads, responses }));
        check(stats.reads >= n, `${engine} each history opening reads fresh data`);
        // An in-progress native index schedules one 500 ms follow-up read.
        check(stats.reads <= n + stats.scanResponses, `${engine} history adds no reads beyond openings and scan progress`);
      }
      // One additional diagnostic round uses the same action, outside the
      // unprofiled latency samples above. Do not mix its overhead into p50.
      await page.evaluate(() => { __interaction.calls = []; __interaction.requests = []; __interaction.phase = 'setup'; __interaction.profile = true; performance.clearResourceTimings(); });
      const before = cdp && await cdp.send('Performance.getMetrics');
      if (cdp) await cdp.send('Profiler.start');
      let profile;
      try { await run(n); }
      finally {
        if (cdp) profile = (await cdp.send('Profiler.stop')).profile;
        await page.evaluate(() => { __interaction.profile = false; });
      }
      const after = cdp && await cdp.send('Performance.getMetrics');
      const diagnostic = await page.evaluate(() => ({ calls: __interaction.calls, requests: __interaction.requests, resources: performance.getEntriesByType('resource').filter(r => r.initiatorType === 'fetch').map(r => ({ path: new URL(r.name).pathname, duration: r.duration })) }));
      if (cdp) {
        const a = Object.fromEntries(after.metrics.map(m => [m.name, m.value])), b = Object.fromEntries(before.metrics.map(m => [m.name, m.value]));
        diagnostic.metrics = Object.fromEntries(['LayoutCount', 'LayoutDuration', 'RecalcStyleCount', 'RecalcStyleDuration', 'ScriptDuration', 'TaskDuration'].map(key => [key, a[key] - b[key]]));
        diagnostic.profile = profile;
      }
      (profiles[engine] ||= {})[op] = diagnostic;
      fs.writeFileSync(path.join(out, `profile-${engine}-${op}.json`), JSON.stringify(diagnostic, null, 2));
    };
    await focus(env.fx.A.shells[1].id);
    const scroll = await page.evaluate(() => {
      __loom.term.focusTab(2);
      const strip = document.querySelector('.tabs');
      strip.scrollLeft = strip.scrollWidth;
      const before = strip.scrollLeft;
      __loom.term.refreshTabs(); // an unchanged Agent refresh while browsing other tabs
      return { before, after: strip.scrollLeft };
    });
    assert.ok(scroll.before > 0, '24 tabs overflow the strip');
    check(scroll.after === scroll.before, `${engine} unchanged refresh preserves tab scrolling`);
    await focus(env.fx.A.shells[1].id);
    if (only.has('history')) {
      // The current sidebar entry opens the history panel. Its scope is
      // workspace by default; select all once, outside timing, to preserve
      // the original 100-row library workload across all 240 sessions.
      await nav('历史会话').click();
      await page.getByRole('button', { name: '全部', exact: true }).click();
      await page.waitForFunction(() => document.querySelectorAll('.ahp-row').length === 100);
      await page.locator('#right-tab-files').click();
    }
    await sample('history', async () => {
      await page.evaluate(() => __interaction.watchMounts());
      const ms = await click(nav('历史会话'), 'history');
      check(await page.evaluate(() => __interaction.removed.length) === 0, `${engine} opening history preserves terminal DOM`);
      await page.locator('#right-tab-files').click();
      check(await page.evaluate(() => __interaction.removed.length) === 0, `${engine} closing history preserves terminal DOM`);
      return ms;
    });
    if (only.has('file')) {
      await page.locator('.files-row').filter({ hasText: /^src$/ }).click();
      await page.locator('.files-row').filter({ hasText: /^mod0\.go$/ }).waitFor();
    }
    // Use the existing tree order: all first twelve distinct files fit on
    // screen. The current explorer rebuilds after the first click; scrolling
    // to mod4 then double-clicking could otherwise hit a different second row.
    const fileNames = only.has('file') ? await page.locator('.files-row .files-name').allTextContents().then(names => names.filter(name => /^mod\d+\.go$/.test(name))) : [];
    if (only.has('file')) {
      assert.ok(fileNames.length >= 12, 'twelve distinct modN files exist');
      fs.writeFileSync(path.join(out, `file-targets-${engine}.json`), JSON.stringify(fileNames.slice(0, n), null, 2));
    }
    await sample('file', async i => {
      await page.evaluate(() => __interaction.watchMounts());
      const name = fileNames[i % fileNames.length], row = page.locator('.files-row').filter({ hasText: new RegExp('^' + name.replace('.', '\\.') + '$') });
      await row.scrollIntoViewIfNeeded();
      const b = await row.boundingBox();
      const ms = await measure('pointerdown', 'file', name, () => page.mouse.dblclick(b.x + b.width / 2, b.y + b.height / 2), 1);
      check(await page.evaluate(() => __interaction.removed.length) === 0, `${engine} opening file preserves terminal DOM`);
      await closeActive();
      return ms;
    });
    await sample('split', async () => {
      await focus(env.fx.A.shells[1].id);
      const keys = await page.evaluate(() => __loom.term.allPanes().map(p => p.id));
      const ms = await measure('keydown', 'split', keys, () => page.keyboard.press('Meta+d'));
      await closeActive();
      return ms;
    });
    await sample('workspace', async i => {
      const [id, q] = i % 2 ? [env.fx.ws.c, 'c'] : [env.fx.ws.b, 'b'];
      await page.keyboard.press('Meta+k');
      await page.locator('.palette input').fill(q);
      await sleep(200);
      const ms = await measure('keydown', 'workspace', id, () => page.keyboard.press('Enter'));
      await page.evaluate(id => __loom.switchWorkspace(id, null, { focus: true }), env.fx.ws.a);
      return ms;
    });
    await sample('tab', async i => {
      const id = env.fx.A.shells[i % env.fx.A.shells.length].id;
      const tab = await page.evaluate(id => __loom.term.tabOfPane('terminal:' + id).id, id);
      return click(page.locator(`.tab[data-tab="${tab}"]`), 'tab', id);
    });
    await sample('overview', async () => {
      const ms = await click(nav('总览'), 'overview');
      await page.keyboard.press('Escape');
      return ms;
    });
    if (offscreenFile) {
      await focus(env.fx.A.shells[1].id);
      const src = page.locator('.files-row').filter({ hasText: /^src$/ });
      if (await src.getAttribute('aria-expanded') !== 'true') await src.click();
      const row = page.locator('.files-row').filter({ hasText: /^mod4\.go$/ });
      await row.scrollIntoViewIfNeeded();
      const before = await row.evaluate(el => {
        __interaction.offscreenRow = el;
        return el.closest('.files-list').scrollTop;
      });
      check(before > 0, `${engine} offscreen file requires scrolling`);
      const box = await row.boundingBox();
      try {
        await measure('pointerdown', 'file', 'mod4.go', () => page.mouse.dblclick(box.x + box.width / 2, box.y + box.height / 2), 1);
        const after = await row.evaluate(el => ({ sameRow: el === __interaction.offscreenRow, scroll: el.closest('.files-list').scrollTop }));
        check(after.sameRow && after.scroll === before, `${engine} double-click retains offscreen file row and scroll`);
      } catch (error) {
        check(false, `${engine} double-click opens intended offscreen mod4.go: ${error.message.split('\n')[0]}`);
      }
    }
    assert.deepEqual(errors, [], 'no page errors');
    await context.close();
    await browser.close(); browser = null;
  }
  assert.ok(checks.every(c => c.ok), 'interaction acceptance checks; see checks.json');
} finally {
  fs.writeFileSync(path.join(out, 'interaction-perf.json'), JSON.stringify(results, null, 2));
  fs.writeFileSync(path.join(out, 'checks.json'), JSON.stringify(checks, null, 2));
  await disposeAll([
    async () => { await browser?.close(); browser = null; },
    () => fixture?.stop(),
    async () => { const receipt = await finishResources(); fs.writeFileSync(path.join(out, 'resources-closed.json'), JSON.stringify(receipt, null, 2)); },
  ]);
}
console.log('PASS interaction correctness; latency samples reported');
