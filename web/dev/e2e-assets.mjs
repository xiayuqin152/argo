#!/usr/bin/env node
// Static files at content-hashed URLs, against a real loomd and a real page
// (internal/server/static.go; docs/api.md「静态资源内容哈希」).
//
// Loads the page in a fresh browser context and lists every request it makes:
//   - every /js, /css, /vendor file and the favicon is asked for at the "?v=<hash>"
//     URL of index.html's import map, and answered 200 (no plain path, no stale hash);
//   - modules imported later by path (`import('/js/…')`, as the e2e scripts and the
//     page's lazy imports do) resolve through the map to the same module instances;
//   - stylesheets and icons scripts add (asset()) are hashed URLs and load;
//   - a reload asks the network for none of them (immutable);
//   - the plain path and a wrong hash are refused, with a message that says to reload;
//   - N3's update prefetch reads this import map and every URL in it loads.
//
//   node web/dev/e2e-assets.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots <dir>]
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
import { chromePath, loomdBinary, opt, recordOwned, shotsDir, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engines = argv.includes('--both') ? ['chromium', 'webkit'] : [opt(argv, '--engine', 'chromium')];
const binary = loomdBinary(argv);
const shots = shotsDir(argv, '/tmp/loom-assets-e2e');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const STATIC = (p) => /^\/(js|css|vendor)\//.test(p) || p === '/favicon.svg';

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

// ---- a real loomd with private state and one fake agent (so the sidebar draws a CLI logo) ----
const base = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-assets-e2e-'));
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir);
  await fs.mkdir(env[key], { mode: 0o700 });
}
const fakebin = path.join(base, 'fakebin');
await fs.mkdir(fakebin);
await fs.writeFile(path.join(fakebin, 'assets-fake'), '#!/bin/sh\nprintf "fake Agent ready\\n"\nexec sleep 600\n', { mode: 0o700 });
env.PATH = safePath(fakebin);
await fs.mkdir(path.join(env.XDG_CONFIG_HOME, 'loom'));
await fs.writeFile(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [{ name: 'AssetsFake', engine: 'claude', command: 'assets-fake' }] }));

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
  const dir = path.join(env.HOME, 'assets');
  await fs.mkdir(dir);
  const ws = await createProjectFixture(api, 'assets', [dir]);
  const agent = await api('/api/agents', { ws: ws.id, cwd: dir, profile: 'AssetsFake', context: `root:${dir}`, cols: 100, rows: 30 });
  assert.ok(agent?.id, 'no agent');
  owned = recordOwned(env);

  const pw = await loadPlaywright();
  for (const engine of engines) {
    browser = await launch(pw, engine);
    const label = (s) => `${engine}: ${s}`;
    const check = (name, fn) => Promise.resolve().then(fn).then(() => console.log(`  ✓ ${label(name)}`), (e) => { failed++; console.log(`  ✗ ${label(name)}\n      ${String(e.message).split('\n').join('\n      ')}`); });
    const context = await browser.newContext({ viewport: { width: 1400, height: 900 } });
    const page = await context.newPage();
    await page.addInitScript(`localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});`);
    // The default 250 resource entries are fewer than the page's files.
    await page.addInitScript('performance.setResourceTimingBufferSize(5000)');
    const responses = [], problems = [];
    page.on('response', (r) => responses.push({ url: new URL(r.url()), status: r.status(), cache: r.headers()['cache-control'] || '' }));
    page.on('console', (m) => { if (m.type() === 'error' && /\/(js|css|vendor)\/|Content Security Policy|import ?map|Failed to load module/i.test(m.text())) problems.push(m.text()); });
    page.on('pageerror', (e) => problems.push(String(e.message)));
    const ready = () => page.waitForFunction(() => document.documentElement.dataset.ready === '1' && document.querySelector('.agent-row'), null, { timeout: 90000 });

    console.log(`== ${engine}`);
    await page.goto(`${url}/?t=${token}`, { waitUntil: 'commit' });
    await ready();
    await sleep(1500);
    const imports = await page.evaluate(() => JSON.parse(document.querySelector('script[type="importmap"]').textContent).imports);

    await check('every static request is at its hashed URL and answered 200', () => {
      const hits = responses.filter((r) => STATIC(r.url.pathname));
      assert.ok(hits.length > 100, `only ${hits.length} static responses`);
      const bad = hits.filter((r) => r.url.search !== '?v=' + imports[r.url.pathname]?.split('?v=')[1] || r.status !== 200);
      assert.deepEqual(bad.map((r) => `${r.status} ${r.url.pathname}${r.url.search}`), []);
      const immutable = hits.filter((r) => !/immutable/.test(r.cache));
      assert.deepEqual(immutable.map((r) => r.url.pathname), [], 'a hashed file without immutable');
      const modules = new Set(hits.filter((r) => /\.m?js$/.test(r.url.pathname)).map((r) => r.url.pathname));
      assert.ok(modules.size > 80, `only ${modules.size} modules loaded`);
    });

    await check('the page asked for nothing that was refused and logged no load error', () => {
      const refused = responses.filter((r) => r.status === 404 && (STATIC(r.url.pathname) || r.url.pathname === '/'));
      assert.deepEqual(refused.map((r) => r.url.pathname + r.url.search), []);
      assert.deepEqual(problems, []);
    });

    await check('modules imported by path get the page\'s own instances', async () => {
      const same = await page.evaluate(async () => {
        const state = await import('/js/state.js');
        const util = await import('/js/util.js');
        return { app: state.app === window.__loom?.app, util: typeof util.asset === 'function', hasLoom: !!window.__loom };
      });
      assert.deepEqual(same, { app: true, util: true, hasLoom: true });
    });

    await check('modules loaded later bring hashed stylesheets that apply', async () => {
      const lazy = ['review', 'checkpoints', 'fork', 'worktrees', 'race', 'delivery', 'code-context', 'quickcommands', 'code-view', 'ext-api'];
      const failedImports = await page.evaluate(async (names) => {
        const bad = [];
        for (const n of names) { try { await import(`/js/${n}.js`); } catch (e) { bad.push(`${n}: ${e.message}`); } }
        return bad;
      }, lazy);
      assert.deepEqual(failedImports, []);
      await sleep(500);
      const links = await page.evaluate(() => [...document.querySelectorAll('link[rel="stylesheet"]')].map((l) => ({ href: l.getAttribute('href'), loaded: !!l.sheet })));
      assert.ok(links.some((l) => /^\/css\/boot\.css\?v=[0-9a-f]{24}$/.test(l.href) && l.loaded), `missing bundled /css/boot.css in ${JSON.stringify(links)}`);
      assert.ok(links.length >= 4, `only ${links.length} stylesheets`);
      assert.deepEqual(links.filter((l) => !/\?v=[0-9a-f]{24}$/.test(l.href)).map((l) => l.href), [], 'a stylesheet at a plain path');
      assert.deepEqual(links.filter((l) => !l.loaded).map((l) => l.href), [], 'a stylesheet that did not load');
      const dynamic = await page.evaluate(() => [...document.querySelectorAll('link[data-loom]')].map((l) => l.dataset.loom));
      assert.ok(dynamic.length >= 3, `only ${dynamic.length} script-added stylesheets: ${dynamic}`);
      for (const deferred of ['review', 'checkpoints', 'fork', 'worktrees', 'race', 'code-context', 'quickcommands', 'code-view']) {
        assert.ok(!dynamic.includes(deferred), `deferred stylesheet ${deferred} should not load on bare module import`);
      }
    });

    await check('the Claude brand logo draws as an inline SVG (A2)', async () => {
      const logo = await page.evaluate(() => {
        const svg = document.querySelector('.agent-row svg.logo.cli-brand[data-cli="claude"]');
        if (!svg) return null;
        const box = svg.getBoundingClientRect();
        return { viewBox: svg.getAttribute('viewBox'), paths: svg.querySelectorAll('path').length, width: box.width, height: box.height };
      });
      assert.ok(logo, 'no agent logo in the sidebar');
      assert.equal(logo.viewBox, '0 0 24 24');
      assert.ok(logo.paths > 0 && logo.width > 0 && logo.height > 0, 'the brand icon did not draw');
    });

    await check('the plain path and a stale hash are refused, the page and the right hash are served', async () => {
      const got = await page.evaluate(async (good) => {
        const one = async (u) => { const r = await fetch(u, { cache: 'no-store' }); return { status: r.status, cc: r.headers.get('cache-control'), body: (await r.text()).slice(0, 60) }; };
        return {
          plain: await one('/js/util.js'), stale: await one('/js/util.js?v=000000000000000000000000'),
          good: await one(good), page: await one('/'),
        };
      }, imports['/js/util.js']);
      assert.equal(got.plain.status, 404);
      assert.equal(got.stale.status, 404);
      assert.match(got.plain.body + got.stale.body, /重新加载页面/);
      assert.equal(got.good.status, 200);
      assert.match(got.good.cc, /immutable/);
      assert.equal(got.page.status, 200);
      assert.equal(got.page.cc, 'no-cache');
    });

    // N3: the real index.html's import map is what update-prefetch.js reads,
    // and a file it preloads is a cache hit in the page after a reload. The
    // "new" files are icons and stylesheets this page never loaded (as an
    // upgrade's changed files would be; every module is loaded at boot): they
    // are preloaded, the page reloads, and loading them then transfers nothing.
    await check('the update prefetch reads the real import map and fills the cache for the reload', async () => {
      const first = await page.evaluate(async () => {
        const m = await import('/js/update-prefetch.js');
        const html = await (await fetch('/', { cache: 'no-store' })).text();
        const map = JSON.parse(document.querySelector('script[type="importmap"]').textContent).imports;
        const loaded = new Set(performance.getEntriesByType('resource').map((e) => new URL(e.name).pathname + new URL(e.name).search));
        const fresh = Object.entries(map).filter(([p, u]) => /\.(svg|css)$/.test(p) && !loaded.has(u)).slice(0, 5);
        const have = Object.fromEntries(Object.entries(map).filter(([p]) => !fresh.some(([q]) => q === p)));
        return {
          listed: m.changedAssets({}, html).length,
          same: await window.loom.prefetchUpdate(),
          fresh: fresh.map(([p]) => p),
          got: await m.prefetchUpdate({ currentImports: have }),
        };
      });
      assert.equal(first.listed, new Set(Object.values(imports)).size);
      assert.ok(first.listed > 100, `only ${first.listed} hashed files`);
      assert.deepEqual(first.same, { fetched: 0, failed: 0 }, 'the same build prefetches nothing');
      assert.ok(first.fresh.length >= 3, `only ${first.fresh.length} files the page never loaded: ${first.fresh}`);
      assert.deepEqual(first.got, { fetched: first.fresh.length, failed: 0 });
      await page.reload({ waitUntil: 'commit' });
      await ready();
      const sizes = await page.evaluate(async (paths) => {
        const map = JSON.parse(document.querySelector('script[type="importmap"]').textContent).imports;
        for (const p of paths) {
          await new Promise((resolve) => {
            const el = p.endsWith('.css') ? Object.assign(document.createElement('link'), { rel: 'stylesheet', href: map[p] }) : Object.assign(new Image(), { src: map[p] });
            el.onload = el.onerror = resolve;
            if (el.tagName === 'LINK') document.head.append(el);
          });
        }
        // A cached stylesheet's load event may precede its Resource Timing entry.
        await new Promise(requestAnimationFrame);
        return paths.map((p) => {
          const e = performance.getEntriesByType('resource').filter((r) => new URL(r.name).pathname === p).pop();
          return `${p} ${e ? e.transferSize : 'none'}`;
        });
      }, first.fresh);
      assert.deepEqual(sizes, first.fresh.map((p) => `${p} 0`), 'a preloaded file was downloaded again');
    });

    await check('a reload takes the static files from the cache', async () => {
      await page.reload({ waitUntil: 'commit' });
      await ready();
      await sleep(1500);
      const fresh = await page.evaluate(() => performance.getEntriesByType('resource')
        .filter((e) => /^\/(js|css|vendor)\//.test(new URL(e.name).pathname) && e.transferSize > 0)
        .map((e) => `${new URL(e.name).pathname} ${e.transferSize}`));
      const total = await page.evaluate(() => performance.getEntriesByType('resource').filter((e) => /^\/(js|css|vendor)\//.test(new URL(e.name).pathname)).length);
      assert.ok(total > 100, `only ${total} static resources after the reload`);
      assert.deepEqual(fresh, [], 'static files fetched again after a reload');
    });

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
console.log('e2e-assets: all checks passed');
