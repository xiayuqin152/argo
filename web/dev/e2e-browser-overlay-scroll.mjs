#!/usr/bin/env node
// Native overlay geometry and observer work, against the private page mock.
// --browser-js replays a saved browser.js for the same operation-count probe.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { opt, chromePath } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { FIXTURE_HOST, nativeShellScript } from './native-fixture.mjs';
import { ownedTempDir, trackTestEnv, registerProcess, registerDisposer, disposeAll, finishResources } from './test-resources.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'both');
const engines = engine === 'both' ? ['chromium', 'webkit'] : [engine];
assert.ok(engines.every(name => ['chromium', 'webkit'].includes(name)));
const out = path.resolve(opt(argv, '--out', '/tmp/argo-browser-overlay-scroll'));
fs.mkdirSync(out, { recursive: true });
const baseline = argv.includes('--baseline'), source = opt(argv, '--browser-js');
const base = ownedTempDir('browser-overlay-scroll-');
const env = { ...process.env, PATH: safePath() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir); fs.mkdirSync(env[key], { mode: 0o700 });
}
trackTestEnv(env, { root: base });
const roots = seed(env.HOME), results = {};
let browser, mock;
registerDisposer(() => browser?.close());
registerDisposer(async () => {
  if (mock?.exitCode === null) { const exited = new Promise(resolve => mock.once('exit', resolve)); mock.kill('SIGTERM'); await exited; }
});

try {
  mock = spawn(process.execPath, [fileURLToPath(new URL('./mock.mjs', import.meta.url)), '--home', env.HOME, '--fast'], { env, stdio: ['ignore', 'pipe', 'inherit'] });
  registerProcess(mock, env);
  const info = await new Promise((resolve, reject) => {
    let output = '';
    mock.stdout.on('data', data => { output += data; const match = output.match(/LOOM_MOCK (.+)/); if (match) resolve(JSON.parse(match[1])); });
    mock.once('error', reject); mock.once('exit', code => reject(new Error('private overlay mock exited ' + code)));
  });
  const request = async (url, body, method = 'POST') => {
    const response = await fetch(`http://127.0.0.1:${info.port}${url}`, { method, headers: { authorization: 'Bearer ' + info.token, 'content-type': 'application/json' }, body: JSON.stringify(body) });
    assert.ok(response.ok, url + ': ' + response.status); return response.json();
  };
  const workspace = await createProjectFixture(request, 'Native overlay scrolling', [roots.api]);
  const mod = await import(process.env.LOOM_PLAYWRIGHT ? pathToFileURL(process.env.LOOM_PLAYWRIGHT).href : 'playwright-core');
  const pw = mod.default || mod;
  for (const name of engines) {
    browser = await pw[name].launch({ headless: true, env, ...(name === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
    const page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
    const errors = [], checks = [], counts = {};
    results[name] = { checks, counts, errors };
    const pass = message => { checks.push(message); console.log('PASS', name, message); };
    page.on('pageerror', error => errors.push(error.message));
    if (source) await page.route('**/js/browser.js*', route => route.fulfill({ contentType: 'text/javascript', body: fs.readFileSync(source, 'utf8') }));
    await page.addInitScript({ content: nativeShellScript({ hostID: FIXTURE_HOST, caps: ['browser.zoom', 'browser.history'], state: { links: { [FIXTURE_HOST]: { connection: 'live' } } } }) });
    await page.addInitScript(() => {
      const stats = window.__overlayWork = { active: false, scans: 0, subtreeScans: 0, terminalScans: 0, registryCallbacks: 0, registryRecords: 0 };
      const queryAll = Document.prototype.querySelectorAll;
      Document.prototype.querySelectorAll = function(selector) {
        if (stats.active && selector === '[data-native-overlay]') stats.scans++;
        return queryAll.call(this, selector);
      };
      const query = Element.prototype.querySelector;
      Element.prototype.querySelector = function(selector) {
        if (stats.active && selector === '[data-native-overlay]') {
          stats.subtreeScans++;
          if (this.closest('.xterm') || this.matches('.xterm-rows > div, .xterm-rows > div > span')) stats.terminalScans++;
        }
        return query.call(this, selector);
      };
      const NativeObserver = window.MutationObserver;
      window.MutationObserver = class extends NativeObserver {
        constructor(callback) {
          const state = { registry: false };
          super((records, observer) => {
            if (stats.active && state.registry) { stats.registryCallbacks++; stats.registryRecords += records.length; }
            callback(records, observer);
          });
          this.registryState = state;
        }
        observe(target, options) {
          if (target === document.body && options.attributeFilter?.includes('data-native-overlay')) this.registryState.registry = true;
          return super.observe(target, options);
        }
      };
      // Exercise the DOM row mutations on both engines, independently of GPU availability.
      const getContext = HTMLCanvasElement.prototype.getContext;
      HTMLCanvasElement.prototype.getContext = function(kind, ...args) { return /^webgl/.test(kind) ? null : getContext.call(this, kind, ...args); };
      window.__overlayPosts = () => __posts.filter(message => message.type === 'browserOverlay');
      window.__browserPane = () => [...__loom.browser._debug.panes.values()].at(-1);
    });
    await page.goto(`http://127.0.0.1:${info.port}/?t=${info.token}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    const terminal = await page.evaluate(async ({ ws, root }) => {
      await __loom.switchWorkspace(ws); await __loom.switchContext('root:' + root);
      await __loom.term.newTerminal();
      return __loom.term.focusedPane().id;
    }, { ws: workspace.id, root: roots.api });
    await page.waitForFunction(id => { const pane = __loom.term.paneOf(id); return pane?.opened && !pane.syncing && pane.host.offsetWidth > 0; }, terminal);
    const settle = () => page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    const operations = async action => {
      await settle();
      await page.evaluate(() => { for (const key of Object.keys(__overlayWork)) if (key !== 'active') __overlayWork[key] = 0; __overlayWork.active = true; __overlayWork.frames = -(__loom.perf.snapshot()['browser.flushFrames'] || 0); });
      await action(); await settle();
      return page.evaluate(() => { __overlayWork.active = false; __overlayWork.frames += __loom.perf.snapshot()['browser.flushFrames'] || 0; return { ...__overlayWork }; });
    };
    const output = () => page.evaluate(async id => {
      const pane = __loom.term.paneOf(id);
      for (let frame = 0; frame < 16; frame++) {
        await new Promise(resolve => pane.term.write(Array.from({ length: 16 }, (_, row) => `row ${frame}-${row} \x1b[31m中文\x1b[0m colored terminal output\r\n`).join(''), resolve));
        await new Promise(requestAnimationFrame);
      }
    }, terminal);
    counts.terminalWithoutBrowser = await operations(output);
    if (!baseline) {
      assert.equal(counts.terminalWithoutBrowser.scans, 0);
      assert.equal(counts.terminalWithoutBrowser.registryCallbacks, 0);
      assert.equal(counts.terminalWithoutBrowser.frames, 0);
    }
    pass('terminal output probe without a native pane');

    await page.evaluate(id => {
      const pane = __loom.term.paneOf(id), scroller = document.createElement('div');
      scroller.id = 'overlay-scroll-fixture';
      scroller.style.cssText = 'position:fixed;left:20px;top:150px;width:280px;height:200px;overflow:auto;z-index:20';
      scroller.innerHTML = '<div style="height:5000px">scroll fixture</div>';
      pane.el.append(scroller);
    }, terminal);
    const rect = await page.locator('#overlay-scroll-fixture').boundingBox();
    await page.mouse.move(rect.x + 40, rect.y + 40);
    counts.scrollWithoutBrowser = await operations(async () => {
      for (let i = 0; i < 12; i++) { await page.mouse.wheel(0, 72); await page.waitForTimeout(25); }
    });
    assert.ok(await page.evaluate(() => document.querySelector('#overlay-scroll-fixture').scrollTop > 100));
    if (!baseline) { assert.equal(counts.scrollWithoutBrowser.scans, 0); assert.equal(counts.scrollWithoutBrowser.frames, 0); }
    pass('trusted scrolling probe without a native pane');
    await page.evaluate(() => document.querySelector('#overlay-scroll-fixture').remove());

    // A root created while there is no browser must be discovered on first reveal.
    await page.evaluate(() => {
      const root = document.createElement('div'); root.id = 'overlay-fixture'; root.dataset.nativeOverlay = ''; root.tabIndex = 0;
      root.style.cssText = 'position:fixed;left:350px;top:200px;width:700px;height:400px;z-index:300';
      document.body.append(root);
    });
    await request(`/__mock/browser/state?ws=${encodeURIComponent(workspace.id)}`, { tabs: [{ id: 'overlay-tab', owner: 'user', url: 'https://example.test/overlay', title: 'Overlay fixture' }], active: 'overlay-tab' });
    await page.waitForFunction(() => __loom.browser._debug.tabs.some(tab => tab.id === 'overlay-tab'));
    await page.evaluate(({ id, root }) => {
      __loom.bus.emit('open-url', { url: 'https://example.test/overlay', force: 'argo', ctx: 'root:' + root, key: 'terminal:' + id });
    }, { id: terminal, root: roots.api });
    await page.waitForFunction(() => __browserPane()?.cur()?.id === 'overlay-tab' && __browserPane().frame().visible);
    assert.ok(await page.evaluate(id => __loom.term.paneOf(id).host.getBoundingClientRect().width > 0, terminal));
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length > 0);
    pass('the first native pane discovers overlays created before it existed');
    await page.evaluate(() => document.querySelector('#overlay-fixture').remove());
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 0);

    counts.terminalBesideBrowser = await operations(output);
    if (!baseline) assert.equal(counts.terminalBesideBrowser.terminalScans, 0);
    pass('DOM-rendered terminal output probe beside a native pane');

    const beforePaint = await page.evaluate(async () => {
      const box = __browserPane().view.getBoundingClientRect(), wrapper = document.createElement('div');
      wrapper.id = 'overlay-wrapper';
      wrapper.innerHTML = '<div id="overlay-fixture" data-native-overlay tabindex="0">registered popup</div>';
      const root = wrapper.firstElementChild;
      root.style.cssText = `position:fixed;left:${box.left + 20}px;top:${box.top + 20}px;width:220px;height:100px;z-index:300`;
      document.body.append(wrapper); root.focus();
      await new Promise(resolve => queueMicrotask(resolve));
      const message = __overlayPosts().at(-1);
      return message?.rects.length === 1 && message.focus === true;
    });
    assert.equal(beforePaint, true, 'popup geometry and focus publish in the mutation microtask before paint');
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 1 && __overlayPosts().at(-1)?.focus === true);
    pass('a nested registered popup publishes its cutout and keyboard focus before paint');
    await page.evaluate(() => { const root = document.querySelector('#overlay-fixture'); root.removeAttribute('data-native-overlay'); });
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 0);
    await page.evaluate(() => { document.querySelector('#overlay-fixture').dataset.nativeOverlay = ''; });
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 1);
    pass('adding and removing an existing root registration updates the native cutout');
    const original = await page.evaluate(() => __overlayPosts().at(-1).rects[0]);
    await page.evaluate(() => { document.querySelector('#overlay-fixture').style.transform = 'translateX(18px)'; });
    await page.waitForFunction(x => Math.abs(__overlayPosts().at(-1)?.rects[0]?.x - x - 18) < 1, original.x);
    await page.evaluate(() => { document.querySelector('#overlay-fixture').style.width = '250px'; });
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects[0]?.width === 250);
    pass('popup movement and resize keep native geometry current');
    await page.evaluate(() => { __browserPane().el.hidden = true; });
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 0 && __posts.some(message => message.type === 'browserFrame' && !message.visible));
    await page.evaluate(() => { __browserPane().el.hidden = false; });
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 1 && __browserPane().frame().visible);
    pass('hiding and revealing a native pane withdraws and restores popup intersections');

    await page.evaluate(() => { document.querySelector('#overlay-wrapper').remove(); __browserPane().view.focus(); });
    await page.waitForFunction(() => { const message = __overlayPosts().at(-1); return message?.rects.length === 0 && !message.focus && message.view === 'overlay-tab'; });
    pass('closing a popup returns keyboard ownership to the native view placeholder');

    await page.evaluate(() => {
      const box = __browserPane().view.getBoundingClientRect(), port = document.createElement('div');
      port.id = 'overlay-wrapper';
      port.style.cssText = `position:fixed;left:${box.left + 20}px;top:${box.top + 20}px;width:260px;height:160px;overflow:auto;z-index:300`;
      port.innerHTML = '<div style="height:500px;padding-top:50px"><div id="overlay-fixture" data-native-overlay style="width:220px;height:80px">scrolling popup</div></div>';
      document.body.append(port);
    });
    await page.waitForFunction(() => __overlayPosts().at(-1)?.rects.length === 1);
    const top = await page.evaluate(() => __overlayPosts().at(-1).rects[0].y);
    await page.evaluate(() => { document.querySelector('#overlay-wrapper').scrollTop = 30; });
    await page.waitForFunction(y => Math.abs(__overlayPosts().at(-1)?.rects[0]?.y - y + 30) < 1, top);
    pass('ancestor scrolling still refreshes the registered popup position');

    await page.evaluate(() => { __loom.term.closePane(__browserPane().key); });
    await page.waitForFunction(() => !__loom.browser._debug.panes.size && __overlayPosts().at(-1)?.rects.length === 0);
    pass('closing the last native pane sends the empty overlay withdrawal');
    counts.afterLastBrowserClosed = await operations(output);
    if (!baseline) { assert.equal(counts.afterLastBrowserClosed.scans, 0); assert.equal(counts.afterLastBrowserClosed.registryCallbacks, 0); }
    pass('terminal output probe after closing the last native pane');
    assert.deepEqual(errors, []);
    console.log('COUNTS', name, JSON.stringify(counts));
    await browser.close(); browser = null;
  }
} finally {
  fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify(results, null, 2));
  await disposeAll([
    async () => { await browser?.close(); browser = null; },
    async () => { const receipt = await finishResources(); fs.writeFileSync(path.join(out, 'resources-closed.json'), JSON.stringify(receipt, null, 2)); },
  ]);
}
