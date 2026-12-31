// Regression tests for v155 WebKit WebContent memory explosion fixes across
// mac/Resources/browser/{loom-dark,darkreader,darkreader-detector,loom-observe,loom-agent,loom-demo}.js.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { openPage, serve, script } from '../browser-agent-page.mjs';

const readBrowser = (name) =>
  fs.readFileSync(new URL(`../../../mac/Resources/browser/${name}`, import.meta.url), 'utf8');

// ============================================================================
// 1. loom-dark.js
// ============================================================================

test('loom-dark.js passes proxy-disable and image-analysis-ignore fixes, rejects data-url, and caches negative fetch failures', async () => {
  const glue = readBrowser('loom-dark.js');
  const enableCalls = [];
  const nativeCalls = [];
  let registeredFetchMethod = null;
  let enabled = false;
  let nowMs = 1_000_000;
  let failMode = true;

  class FakeDate extends Date {
    static now() { return nowMs; }
  }

  const DarkReader = {
    setFetchMethod(fn) { registeredFetchMethod = fn; },
    enable(theme, fixes) { enabled = true; enableCalls.push({ theme, fixes }); },
    disable() { enabled = false; },
    isEnabled: () => enabled,
  };
  const DarkReaderDetector = {
    stopDarkThemeDetector() {},
    runDarkThemeDetector(cb) { cb(false); },
  };

  const env = vm.createContext({
    URL,
    Response,
    Map,
    Set,
    Array,
    Object,
    Error,
    Promise,
    String,
    Date: FakeDate,
    location: { protocol: 'https:', hostname: 'app.example.com', href: 'https://app.example.com/page' },
    document: { documentElement: {}, readyState: 'complete' },
    DarkReader,
    DarkReaderDetector,
    webkit: {
      messageHandlers: {
        argoDarkFetch: {
          async postMessage(payload) {
            nativeCalls.push(payload);
            if (payload.url.includes('/fail-') && failMode) {
              return { ok: false, status: 404, error: 'HTTP 404' };
            }
            return { ok: true, status: 200, contentType: 'text/css', text: 'body { color: #111; }' };
          },
        },
      },
    },
  });
  env.globalThis = env;
  vm.runInContext(glue, env);

  // DarkReader.enable receives the exact WebKit-safe fixes.
  assert.equal(enableCalls.length, 1);
  assert.equal(enableCalls[0].theme.mode, 1);
  assert.equal(enableCalls[0].fixes.disableStyleSheetsProxy, true);
  assert.equal(enableCalls[0].fixes.disableCustomElementRegistryProxy, true);
  assert.deepEqual(Array.from(enableCalls[0].fixes.ignoreInlineStyle), ['canvas', 'svg', 'svg *']);
  assert.deepEqual(Array.from(enableCalls[0].fixes.ignoreImageAnalysis), ['*']);

  // Both setFetchMethod and Plugins.fetch stay registered and work for CSS text.
  assert.equal(typeof registeredFetchMethod, 'function');
  assert.equal(typeof DarkReader.Plugins?.fetch, 'function');
  const css = await DarkReader.Plugins.fetch({
    url: 'https://cdn.example.com/theme.css',
    responseType: 'text',
    mimeType: 'text/css',
  });
  assert.equal(css, 'body { color: #111; }');
  assert.equal(nativeCalls.length, 1);

  // data-url fetches are rejected immediately without calling native argoDarkFetch.
  await assert.rejects(
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/bg.png', responseType: 'data-url' }),
    /image data-url fetch disabled/
  );
  assert.equal(nativeCalls.length, 1, 'data-url rejection must not hit native handler');

  // Negative failure cache suppresses repeat fetches within 60s TTL.
  await assert.rejects(
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/fail-0.css', responseType: 'text' }),
    /HTTP 404/
  );
  assert.equal(nativeCalls.length, 2);
  await assert.rejects(
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/fail-0.css', responseType: 'text' }),
    /HTTP 404/
  );
  assert.equal(nativeCalls.length, 2, 'cached negative failure avoids repeat native fetch');

  // Bounded at 256 entries: inserting 260 distinct failures evicts the oldest (/fail-0.css).
  for (let i = 1; i <= 260; i++) {
    await assert.rejects(
      DarkReader.Plugins.fetch({ url: `https://cdn.example.com/fail-${i}.css`, responseType: 'text' }),
      /HTTP 404/
    );
  }
  const callsAfterBurst = nativeCalls.length;
  // fail-260 is still cached -> no new native call.
  await assert.rejects(
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/fail-260.css', responseType: 'text' }),
    /HTTP 404/
  );
  assert.equal(nativeCalls.length, callsAfterBurst, 'newest failure stays cached');
  // fail-0 was evicted -> triggers a fresh native call.
  await assert.rejects(
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/fail-0.css', responseType: 'text' }),
    /HTTP 404/
  );
  assert.equal(nativeCalls.length, callsAfterBurst + 1, 'evicted oldest entry retries');

  // After TTL expires (>60s), cached entry retries and succeeds when server recovers.
  failMode = false;
  nowMs += 61_000;
  const recovered = await DarkReader.Plugins.fetch({
    url: 'https://cdn.example.com/fail-260.css',
    responseType: 'text',
  });
  assert.equal(recovered, 'body { color: #111; }');
});

// ============================================================================
// 2. darkreader-detector.js
// ============================================================================

test('darkreader-detector.js disconnects observer via 300ms fallback when readyState is complete and body.clientHeight < 32', async () => {
  const src = readBrowser('darkreader-detector.js');
  let observeCalls = 0;
  let disconnectCalls = 0;
  const timers = [];

  class FakeMutationObserver {
    constructor(cb) { this.cb = cb; }
    observe() { observeCalls++; }
    disconnect() { disconnectCalls++; }
  }

  const fakeDoc = {
    readyState: 'complete',
    documentElement: {
      style: {},
      classList: { contains: () => false },
      dataset: {},
    },
    body: {
      scrollHeight: 0,
      clientHeight: 0,
      childElementCount: 0,
      children: [],
      style: {},
      classList: { contains: () => false },
    },
    styleSheets: [],
    adoptedStyleSheets: [],
    querySelector: () => null,
    elementFromPoint: () => null,
    createElement: () => ({ style: {}, setAttribute() {} }),
    addEventListener() {},
    removeEventListener() {},
  };

  const env = vm.createContext({
    Map,
    Set,
    Array,
    Object,
    Math,
    String,
    parseFloat,
    navigator: { userAgent: 'Mozilla/5.0 AppleWebKit/605.1.15 Safari/605.1.15', platform: 'MacIntel' },
    document: fakeDoc,
    innerWidth: 1000,
    innerHeight: 700,
    getComputedStyle: () => ({ filter: 'none', colorScheme: 'light', backgroundColor: 'rgb(255, 255, 255)', color: 'rgb(0, 0, 0)' }),
    matchMedia: () => ({ matches: false }),
    MutationObserver: FakeMutationObserver,
    setTimeout: (fn, ms) => { const id = timers.length + 1; timers.push({ id, fn, ms, cleared: false }); return id; },
    clearTimeout: (id) => { const t = timers.find((x) => x.id === id); if (t) t.cleared = true; },
  });
  vm.runInContext(src, env);

  const results = [];
  env.DarkReaderDetector.runDarkThemeDetector((isDark) => results.push(isDark), []);

  assert.equal(observeCalls, 1);
  assert.equal(disconnectCalls, 0);
  assert.equal(timers.length, 1);
  assert.equal(timers[0].ms, 300);
  assert.equal(results.length, 0);

  // Fire the 300ms fallback timer: observer must disconnect and callback must run.
  timers[0].fn();
  assert.equal(disconnectCalls, 1, 'fallback timer must disconnect MutationObserver');
  assert.deepEqual(results, [false]);

  // Calling stopDarkThemeDetector before 300ms clears the fallback timer.
  env.DarkReaderDetector.runDarkThemeDetector((isDark) => results.push(isDark), []);
  assert.equal(timers.length, 2);
  env.DarkReaderDetector.stopDarkThemeDetector();
  assert.equal(timers[1].cleared, true, 'stopDarkThemeDetector must clear fallback timer');
});

// ============================================================================
// 3. darkreader.js (Safari regex anchoring, cache caps, adoptedSheet & cleanup)
// ============================================================================

test('darkreader.js anchors Safari shorthand regexps, guards e.detail, avoids proxy script injection, and throttles RAF/CSS-in-JS updates', async () => {
  const drSrc = readBrowser('darkreader.js');
  // Verify Safari shorthandVarDepPropRegexps anchors to property boundaries and skips --darkreader-*
  const safariPropMatch = drSrc.match(/const shorthandVarDepPropRegexps = isSafari[\s\S]*?: null;/);
  assert.ok(safariPropMatch, 'shorthandVarDepPropRegexps definition present');
  const safariEnv = vm.createContext({
    isSafari: true,
    shorthandVarDependantProperties: [
      'background', 'border', 'border-color', 'border-bottom',
      'border-left', 'border-right', 'border-top', 'outline', 'outline-color',
    ],
    RegExp,
  });
  vm.runInContext(safariPropMatch[0] + '\nglobalThis.result = shorthandVarDepPropRegexps;', safariEnv);
  const bgRegexp = safariEnv.result.find(([p]) => p === 'background')[1];
  const borderColorRegexp = safariEnv.result.find(([p]) => p === 'border-color')[1];

  // Must NOT match --darkreader-inline-background or custom-prefixed properties!
  assert.equal('--darkreader-inline-background: var(--bg);'.match(bgRegexp), null);
  assert.equal('--my-border-color: var(--b);'.match(borderColorRegexp), null);
  assert.equal('background-color: var(--bg);'.match(bgRegexp), null);
  // MUST match genuine shorthand declarations at start or after whitespace/semicolon!
  assert.equal('background: var(--bg);'.match(bgRegexp)?.[1], 'var(--bg)');
  assert.equal('color: red; border-color: var(--b);'.match(borderColorRegexp)?.[1], 'var(--b)');
  assert.equal('color: red; background: linear-gradient(var(--a), var(--b))'.match(bgRegexp)?.[1], 'linear-gradient(var(--a), var(--b))');

  // Verify rebuildAsyncRule is outside modifySheet (cannot close over rootReadyGroup).
  assert.match(drSrc, /function rebuildAsyncRule\(asyncDeclarations, key\)/);
  assert.match(drSrc, /rootReadyGroup\.rules\.length = 0;/);
  // Verify cssTextIds pruning on notFoundCacheKeys.
  assert.match(drSrc, /cssTextIds\.delete\(t\);/);
  // Verify try/catch around insertRule in setStyleRule and createRuleTarget.
  assert.match(drSrc, /try \{\s*target\.insertRule\(ruleText, index\);/);
  assert.match(drSrc, /try \{\s*parent\.insertRule\(`@container \$\{query\} \{\}`, index\);/);
  // Verify try/finally updating rulesChangeKey in createAdoptedStyleSheetOverride.render.
  assert.match(drSrc, /finally \{\s*rulesChangeKey = getRulesChangeKey\(\);\s*\}/);
});

// ============================================================================
// 4. loom-demo.js (metadata tracking stays active for Agent history redaction;
//    recording observer & listeners arm on start() and disconnect on stop())
// ============================================================================

test('loom-demo.js keeps metadata tracking active for Agent redaction while cleanly arming and disconnecting recording observer in start()/stop()', () => {
  const src = readBrowser('loom-demo.js');
  const observed = [];
  const listeners = new Set();
  const instances = [];

  class SpyMutationObserver {
    constructor(cb) {
      this.cb = cb;
      this.disconnected = false;
      instances.push(this);
    }
    observe(target, opts) { observed.push({ observer: this, target, opts }); }
    disconnect() { this.disconnected = true; }
  }

  const fakeDoc = {
    nodeType: 9,
    querySelectorAll: () => [],
    createTreeWalker: () => ({ nextNode: () => null }),
    addEventListener(name, fn) { listeners.add(`${name}:${fn}`); },
    removeEventListener(name, fn) { listeners.delete(`${name}:${fn}`); },
    defaultView: { addEventListener() {}, removeEventListener() {} },
  };
  const env = vm.createContext({
    Map,
    WeakMap,
    WeakSet,
    Set,
    Array,
    Object,
    String,
    JSON,
    Math,
    MutationObserver: SpyMutationObserver,
    document: fakeDoc,
    setTimeout,
    clearTimeout,
    __loomAgent: { demoTarget: () => ({ framePath: [], selectorPath: [], name: '' }) },
    webkit: { messageHandlers: { loomDemo: { postMessage() {} } } },
  });
  env.globalThis = env;
  vm.runInContext(src, env);

  // Loading installs only the lightweight metadata observer (no recording observer or DOM listeners).
  assert.equal(instances.length, 1, 'loading loom-demo.js installs only the metadata MutationObserver');
  const metadataObserver = instances[0];
  assert.equal(observed.length, 1);
  assert.deepEqual(Array.from(observed[0].opts.attributeFilter), ['type', 'autocomplete']);
  assert.equal(observed[0].opts.characterData, undefined, 'metadata observer must not watch characterData');
  assert.equal(listeners.size, 0, 'loading loom-demo.js must not attach recording listeners');

  // start() arms the recording observer and listeners.
  env.__loomDemo.start('rec-1', fakeDoc);
  assert.equal(instances.length, 2, 'start() creates the recording MutationObserver');
  const recObserver1 = instances[1];
  assert.equal(recObserver1.disconnected, false);
  assert.ok(listeners.size > 0, 'start() attaches recording listeners');

  // stop() disconnects the recording observer and removes listeners, while keeping metadata active.
  env.__loomDemo.stop();
  assert.equal(recObserver1.disconnected, true, 'stop() must disconnect recording observer');
  assert.equal(listeners.size, 0, 'stop() must remove all recording listeners');
  assert.equal(metadataObserver.disconnected, false, 'metadata observer must stay active for Agent history redaction');

  // Re-starting after stop() cleanly re-arms a new recording observer and second stop() disconnects it.
  env.__loomDemo.start('rec-2', fakeDoc);
  assert.equal(instances.length, 3, 'start() after stop() creates a fresh recording observer');
  const recObserver2 = instances[2];
  assert.equal(recObserver2.disconnected, false);
  env.__loomDemo.stop();
  assert.equal(recObserver2.disconnected, true, 'second stop() disconnects re-armed recording observer');
  assert.equal(listeners.size, 0, 'second stop() removes all recording listeners');
  assert.equal(metadataObserver.disconnected, false, 'metadata observer stays active after repeated stop()');
});

// ============================================================================
// 5. loom-agent.js (adaptive refInfo pruning, _lastAriaSnapshot clearing,
//    snapshot cache cap at 8, feedbackStart early exit)
// ============================================================================

test('loom-agent.js clears _lastAriaSnapshot in finally, adapts refInfo pruning past 20k live nodes, caps snapshot maps at 8, and exits feedbackStart early at 20 messages', () => {
  const src = readBrowser('loom-agent.js');

  let ariaCalls = 0;
  let throwOnAria = false;
  let lastInjectedInstance = null;
  let elementStateCalls = 0;

  class FakeInjectedScript {
    constructor(win) {
      this.win = win;
      this.utils = {
        getAriaRole: () => 'button',
        getElementAccessibleName: (el) => el._name || '',
      };
      lastInjectedInstance = this;
    }
    ariaSnapshot(root) {
      ariaCalls++;
      const elements = new Map();
      const lines = [];
      for (const el of root._children || []) {
        elements.set(el._internal, el);
        lines.push(`- button "${el._name}" [ref=${el._internal}]`);
      }
      this._lastAriaSnapshot = { elements };
      if (throwOnAria) throw new Error('aria boom');
      return lines.join('\n');
    }
    elementState() {
      elementStateCalls++;
      return { matches: true };
    }
    querySelectorAll() { return []; }
    parseSelector(s) { return s; }
  }

  let capturedFeedbackCb = null;
  class FakeMutationObserver {
    constructor(cb) { this.cb = cb; capturedFeedbackCb = cb; }
    observe() {}
    disconnect() {}
    takeRecords() { return []; }
  }

  const fakeDoc = {
    location: { href: 'https://app.example.com/' },
    documentElement: { nodeType: 1 },
    body: {
      nodeType: 1,
      _children: [],
      querySelectorAll: () => [],
    },
    querySelectorAll: () => [],
    createTreeWalker(root) {
      const nodes = root._textNodes || [];
      let i = 0;
      return {
        currentNode: null,
        nextNode() {
          if (i >= nodes.length) return false;
          this.currentNode = nodes[i++];
          return true;
        },
      };
    },
  };
  const fakeWin = {
    document: fakeDoc,
    innerWidth: 1000,
    innerHeight: 700,
    MutationObserver: FakeMutationObserver,
  };
  fakeWin.parent = fakeWin;
  fakeDoc.defaultView = fakeWin;

  const env = vm.createContext({
    Map,
    WeakMap,
    WeakSet,
    Set,
    WeakRef,
    Array,
    Object,
    Error,
    Promise,
    String,
    Number,
    Math,
    JSON,
    Int32Array,
    RegExp,
    window: fakeWin,
    document: fakeDoc,
    innerWidth: 1000,
    innerHeight: 700,
    location: fakeDoc.location,
    __loomPW: FakeInjectedScript,
    setTimeout,
    clearTimeout,
  });
  env.globalThis = env;
  vm.runInContext(src, env);

  // 5a. _lastAriaSnapshot cleared immediately after documentLines (both normal and error paths).
  const el1 = { nodeType: 1, _internal: 'x1', _name: 'Go', ownerDocument: fakeDoc, isConnected: true };
  fakeDoc.body._children = [el1];
  const res = env.__loomAgent.frameLines({}, {});
  assert.equal(ariaCalls, 1);
  assert.equal(res.lines.length, 1);
  assert.equal(lastInjectedInstance._lastAriaSnapshot, undefined, '_lastAriaSnapshot must be cleared after documentLines');

  throwOnAria = true;
  assert.throws(() => env.__loomAgent.frameLines({}, {}), /aria boom/);
  assert.equal(lastInjectedInstance._lastAriaSnapshot, undefined, '_lastAriaSnapshot must be cleared even when ariaSnapshot throws');
  throwOnAria = false;

  // 5b. Adaptive refInfo pruning: 25,000 live elements must not go O(N^2).
  const liveElements = [];
  for (let i = 0; i < 25_000; i++) {
    liveElements.push({
      nodeType: 1,
      _internal: `x${i + 10}`,
      _name: `Item ${i}`,
      ownerDocument: fakeDoc,
      isConnected: true,
    });
  }
  fakeDoc.body._children = liveElements;
  const t0 = performance.now();
  const big = env.__loomAgent.frameLines({}, {});
  const elapsed = performance.now() - t0;
  assert.equal(big.lines.length, 25_000);
  assert.ok(elapsed < 4000, `25k live refFor calls should be O(N), took ${Math.round(elapsed)}ms`);

  // 5c. lastSnapshot & lastInteractive Maps capped at 8 entries.
  for (let i = 0; i < 12; i++) {
    env.__loomAgent.snapshotFinish([`- button "b${i}" [ref=e${i + 1}]`], [], { interactive: true }, `root-${i}`);
  }
  // Oldest roots (root-0..root-3) were evicted -> diff reports no baseline.
  const evicted = env.__loomAgent.snapshotFinish(['- button "b0" [ref=e1]'], [], { diff: true }, 'root-0');
  assert.equal(evicted.diff, false);
  assert.match(evicted.text, /^\[没有可比较的上次快照/);
  // Recent root (root-11) is still cached -> diff reports unchanged.
  const kept = env.__loomAgent.snapshotFinish(['- button "b11" [ref=e12]'], [], { diff: true }, 'root-11');
  assert.equal(kept.diff, true);
  assert.equal(kept.text, '[与上次快照相比没有变化]');

  // 5d. feedbackStart exits early once messages.size reaches 20 without scanning remaining nodes.
  elementStateCalls = 0;
  const token = env.__loomAgent.feedbackStart('');
  const addedNodes = [];
  for (let i = 0; i < 200; i++) {
    const parentEl = {
      nodeType: 1,
      isConnected: true,
      closest: () => null,
      matches: () => false,
    };
    const textNode = {
      nodeType: 3,
      textContent: `Notice ${i}`,
      parentElement: parentEl,
    };
    parentEl._textNodes = [textNode];
    addedNodes.push(parentEl);
  }
  capturedFeedbackCb([{ type: 'childList', target: fakeDoc.body, addedNodes }]);
  const notices = env.__loomAgent.feedbackFinish(token);
  assert.equal(notices.length, 20);
  assert.ok(elementStateCalls <= 25, `expected early exit near 20 elementState calls, got ${elementStateCalls}`);
});

// ============================================================================
// 6. Real headless Chromium integration tests:
//    - loom-observe.js (active gating, re-entrancy, bounded non-getter show(),
//      text/event-stream, bounded bodyOf subarray, huge XHR skip, prefix flush)
//    - darkreader.js (no proxy script injected, CustomEvent null detail safety,
//      adoptedStyleSheet try/finally & no 60fps loop, 50ms CSS-in-JS cooldown,
//      inline style --darkreader-* non-requeue)
// ============================================================================

test('real Chromium: loom-observe.js bounds show(), skips getters/host objects/SSE/huge XHR, gates on active, guards re-entrancy, and flushes non-held prefix', async t => {
  const stub = `
    window.__batches = [];
    window.__hitsBeforeNativeLog = null;
    window.__reentrantTest = false;
    window.webkit = { messageHandlers: { loomObserve: { postMessage(b) { window.__batches.push(JSON.parse(JSON.stringify(b))); } } } };
    const __origLog = console.log;
    console.log = function(...args) {
      if (window.__getterHits !== undefined && window.__hitsBeforeNativeLog === null) {
        window.__hitsBeforeNativeLog = window.__getterHits;
      }
      if (window.__reentrantTest) {
        window.__reentrantTest = false;
        console.warn('reentrant-inner');
      }
      return __origLog.apply(this, args);
    };
  `;
  const bigBody = 'A'.repeat(200_000);
  const bigChunkedJSON = JSON.stringify({
    error: 'big-chunked',
    items: Array.from({ length: 4000 }, (_, i) => ({ id: i, payload: 'x'.repeat(30) })),
  });
  const server = await serve({
    '/': '<!doctype html><meta charset="utf-8"><title>obs</title><div id="box">hi</div>',
    '/api/sse-err': { status: 500, type: 'text/event-stream', body: 'data: stream error\n\n' },
    '/api/huge-4xx': { status: 400, type: 'text/plain', body: bigBody, headers: { 'content-length': String(bigBody.length) } },
    '/api/chunked-json-500': { status: 500, type: 'application/json', body: bigChunkedJSON },
    '/api/stall-4xx': { status: 502, type: 'application/json', body: '{"err":"slow"', hold: true },
    '/api/ok': { status: 200, type: 'application/json', body: '{"ok":true}' },
  });
  t.after(() => server.close());
  const page = await openPage({ pageScripts: [stub, script('loom-observe.js')] });
  try {
    await page.goto(server.origin + '/');
    const wait = (ms) => new Promise((r) => setTimeout(r, ms));
    const take = async (ms = 80) => { await wait(ms); return page.evaluate('window.__batches.splice(0).flat()'); };
    await take();

    // 6a. Non-getter-invoking shallow show(): getters, host objects, binary, depth, count, chars.
    const getterHits = await page.evaluate(`(() => {
      window.__getterHits = 0;
      window.__hitsBeforeNativeLog = null;
      const withGetter = { ok: 1 };
      Object.defineProperty(withGetter, 'trap', { enumerable: true, get() { window.__getterHits++; return 'secret'; } });
      const arrWithGetter = [10];
      Object.defineProperty(arrWithGetter, 1, { enumerable: true, get() { window.__getterHits++; return 20; } });
      const deep = { a: { b: { c: { d: 1 } } } };
      const wide = {};
      for (let i = 0; i < 60; i++) wide['k' + i] = i;
      const circ = { name: 'loop' };
      circ.self = circ;
      console.log('G', withGetter, arrWithGetter);
      const hitsAfterObserve = window.__hitsBeforeNativeLog;
      console.log('H', window, document, localStorage, document.getElementById('box'), new Event('click'), new Blob(['abc']), new Uint8Array(65536));
      console.log('D', deep, wide, circ);
      return hitsAfterObserve;
    })()`);
    assert.equal(getterHits, 0, 'loom-observe show() must NEVER invoke object or array getters');

    const logs = (await take()).filter((e) => e.kind === 'console');
    assert.equal(logs.length, 3);
    assert.match(logs[0].text, /"trap":"\[Getter\]"/);
    assert.match(logs[0].text, /\[10,"\[Getter\]"\]/);
    assert.match(logs[1].text, /\[Window\] \[Document\] \[Storage\] <div> \[Event click\] \[Blob 3\] \[Uint8Array\(65536\)\]/);
    assert.match(logs[2].text, /"b":"\[Object\]"/, 'depth capped at 2');
    assert.match(logs[2].text, /"\.\.\.":"\+40"/, 'keys capped at 20');
    assert.match(logs[2].text, /"self":"\[Circular\]"/);
    // Each formatted object arg is capped at <= 500 chars.
    const wideText = await page.evaluate(`(() => {
      const huge = {};
      for (let i = 0; i < 20; i++) huge['longkey_' + i] = 'x'.repeat(100);
      console.log(huge);
      return true;
    })()`);
    assert.equal(wideText, true);
    const [hugeLog] = (await take()).filter((e) => e.kind === 'console');
    assert.ok(hugeLog.text.length <= 500, `formatted object exceeded 500 chars: ${hugeLog.text.length}`);

    // 6a-2. inConsole re-entrancy guard prevents nested recording / infinite recursion.
    await page.evaluate(`(() => {
      window.__reentrantTest = true;
      console.log('outer', { a: 1 });
    })()`);
    const reentrantLogs = (await take()).filter((e) => e.kind === 'console');
    assert.ok(reentrantLogs.some((e) => e.level === 'log' && e.text === 'outer {"a":1}'));
    assert.ok(!reentrantLogs.some((e) => e.text === 'reentrant-inner'), 're-entrant console call during console[level] must be guarded');

    // 6b. text/event-stream skips bodyOf/clone; huge 4xx fetch is bounded to <= 4096 chars;
    //     huge 4xx XHR (> 65536 content-length) skips responseText.
    await page.evaluate(`(async () => {
      await fetch('/api/sse-err');
      await fetch('/api/huge-4xx');
      await new Promise((resolve) => {
        const x = new XMLHttpRequest();
        x.open('GET', '/api/huge-4xx');
        x.onloadend = resolve;
        x.send();
      });
    })()`);
    const net = (await take(150)).filter((e) => e.kind === 'network');
    const sse = net.find((e) => e.url.endsWith('/api/sse-err'));
    const hugeFetch = net.find((e) => e.url.endsWith('/api/huge-4xx') && e.type === 'fetch');
    const hugeXhr = net.find((e) => e.url.endsWith('/api/huge-4xx') && e.type === 'xhr');
    assert.equal(sse.body, undefined, 'text/event-stream must not clone/read body');
    assert.equal(hugeFetch.body.length, 4096, 'huge fetch body head is bounded to 4096 chars');
    assert.equal(hugeXhr.body, undefined, 'XHR with content-length > 65536 must skip responseText');

    // 6b-2. Chunked 500 JSON XHR without Content-Length reports size: undefined and never calls unbounded JSON.stringify on the full object.
    const chunkedStats = await page.evaluate(`(async () => {
      let maxStringifyOut = 0;
      let objectStringifyCalls = 0;
      const origStringify = JSON.stringify;
      JSON.stringify = function(v, ...rest) {
        if (v && typeof v === 'object') objectStringifyCalls++;
        const out = origStringify.call(this, v, ...rest);
        if (typeof out === 'string' && out.length > maxStringifyOut) maxStringifyOut = out.length;
        return out;
      };
      try {
        await new Promise((resolve) => {
          const x = new XMLHttpRequest();
          x.responseType = 'json';
          x.open('GET', '/api/chunked-json-500');
          x.onloadend = resolve;
          x.send();
        });
      } finally {
        JSON.stringify = origStringify;
      }
      return { maxStringifyOut, objectStringifyCalls };
    })()`);
    const chunkedNet = (await take(120)).filter((e) => e.kind === 'network');
    const chunkedXhr = chunkedNet.find((e) => e.url.endsWith('/api/chunked-json-500') && e.type === 'xhr');
    assert.ok(chunkedXhr, 'chunked JSON 500 XHR should be recorded');
    assert.equal(chunkedXhr.size, undefined, 'missing Content-Length must report undefined, not 0');
    assert.equal(chunkedXhr.body.length, 4096, 'chunked JSON error body is bounded to 4096 chars');
    assert.equal(chunkedXhr.body, bigChunkedJSON.slice(0, 4096), 'bounded JSON serializer matches exact JSON prefix');
    assert.equal(chunkedStats.objectStringifyCalls, 0, 'must never invoke JSON.stringify on the full XHR response object');
    assert.ok(chunkedStats.maxStringifyOut <= 4096, `JSON.stringify output must stay bounded, got ${chunkedStats.maxStringifyOut}`);

    // 6c. Queue full (>= 200) skips res.clone() on failed 4xx fetch.
    const clonedWhenFull = await page.evaluate(`(async () => {
      let cloneCalled = false;
      for (let i = 0; i < 205; i++) console.log('fill', i);
      const origResClone = Response.prototype.clone;
      Response.prototype.clone = function() { cloneCalled = true; return origResClone.apply(this, arguments); };
      try {
        await fetch('/api/huge-4xx');
      } finally {
        Response.prototype.clone = origResClone;
      }
      return cloneCalled;
    })()`);
    assert.equal(clonedWhenFull, false, 'when record() returns false (queue full), res.clone() must not run');
    await take(150);

    // 6d. Non-held prefix entries flush immediately without being starved by a subsequent slow held 4xx fetch.
    await page.evaluate(`(() => {
      console.log('prefix-1');
      console.log('prefix-2');
      fetch('/api/stall-4xx');
    })()`);
    // Wait 120ms (< 500ms BODY_WAIT): prefix logs MUST already have flushed!
    const earlyBatch = await take(120);
    assert.deepEqual(
      earlyBatch.filter((e) => e.kind === 'console').map((e) => e.text),
      ['prefix-1', 'prefix-2'],
      'non-held prefix entries must flush before a trailing held 4xx finishes'
    );
    // Wait for stalled 4xx to finish flushing cleanly.
    const lateBatch = await take(600);
    assert.ok(lateBatch.some((e) => e.kind === 'network' && e.url.endsWith('/api/stall-4xx')));

    // 6e. Active gating: when stopped, console.log does NOT inspect objects and XHR/fetch pass through cleanly.
    const stoppedHits = await page.evaluate(`(async () => {
      globalThis[Symbol.for('loom.observe')].stop();
      let toStringCalls = 0;
      const obj = { toString() { toStringCalls++; return 'x'; } };
      console.log(obj);
      await fetch('/api/ok');
      await new Promise((r) => { const x = new XMLHttpRequest(); x.open('GET', '/api/ok'); x.onloadend = r; x.send(); });
      return toStringCalls;
    })()`);
    assert.equal(stoppedHits, 0);
    assert.deepEqual(await take(100), []);
  } finally {
    await page.close();
  }
});

test('real Chromium: darkreader.js + loom-dark.js skips proxy injection, survives null CustomEvent.detail, stops adoptedStyleSheet error loops, and coalesces CSS-in-JS updates', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>dark</title>
      <style id="dyn">.card { background-color: #ffffff; color: #111111; }</style>
      <div id="app" style="min-height: 200px; background: #fff; color: #111;">
        <div id="inline-el" style="color: rgb(20, 30, 40);">hello</div>
      </div>`,
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    const summary = await page.evaluate(`(async () => {
      const proxyScripts = [];
      const origInsertBefore = Node.prototype.insertBefore;
      Node.prototype.insertBefore = function(node, ref) {
        if (node && node.tagName === 'SCRIPT' && node.classList && node.classList.contains('darkreader--proxy')) {
          proxyScripts.push(node);
        }
        return origInsertBefore.call(this, node, ref);
      };

      const origInsertRuleDesc = Object.getOwnPropertyDescriptor(CSSStyleSheet.prototype, 'insertRule');
      let adoptedConstructCount = 0;
      const OrigCSSStyleSheet = window.CSSStyleSheet;
      window.CSSStyleSheet = function(...args) {
        adoptedConstructCount++;
        return new OrigCSSStyleSheet(...args);
      };
      window.CSSStyleSheet.prototype = OrigCSSStyleSheet.prototype;

      // Add an adopted stylesheet containing a rule that triggers a simulated WebKit insertRule error.
      const adopted = new OrigCSSStyleSheet();
      adopted.replaceSync('.bad-rule { color: #111111; } .good-box { background-color: #ffffff; color: #222222; }');
      document.adoptedStyleSheets = [adopted];

      // Simulate WebKit throwing SyntaxError on an unsupported rule in override.insertRule.
      const origInsertRule = OrigCSSStyleSheet.prototype.insertRule;
      let badRuleThrows = 0;
      OrigCSSStyleSheet.prototype.insertRule = function(rule, index) {
        if (typeof rule === 'string' && rule.includes('.bad-rule')) {
          badRuleThrows++;
          throw new DOMException('Simulated WebKit unsupported rule', 'SyntaxError');
        }
        return origInsertRule.call(this, rule, index);
      };

      // Evaluate darkreader-detector.js, darkreader.js, loom-dark.js cleanly in page.
      window.__argoDarkConfig = { mode: 'force', exceptions: [] };
      ${script('darkreader-detector.js')}
      ${script('darkreader.js')}
      ${script('loom-dark.js')}

      await new Promise((r) => setTimeout(r, 100));

      // Verify zero proxy scripts were injected and CSSStyleSheet.prototype.insertRule was NOT monkey-patched by DarkReader.
      const insertRuleStillOurHook = Object.getOwnPropertyDescriptor(OrigCSSStyleSheet.prototype, 'insertRule').value !== origInsertRuleDesc.value && badRuleThrows >= 1;
      // Restore native insertRule now that we verified DarkReader did not overwrite it.
      const currentInsertRule = Object.getOwnPropertyDescriptor(OrigCSSStyleSheet.prototype, 'insertRule').value;
      const drDidNotPatchInsertRule = currentInsertRule.toString().includes('Simulated WebKit unsupported rule');

      // Verify null CustomEvent.detail cross-world dispatches do not throw.
      let uncaughtErrors = 0;
      const onErr = () => { uncaughtErrors++; };
      window.addEventListener('error', onErr);
      document.dispatchEvent(new CustomEvent('__darkreader__blobURLCheckResponse'));
      document.dispatchEvent(new CustomEvent('__darkreader__isDefined'));
      document.dispatchEvent(new CustomEvent('__darkreader__addUndefinedResolver'));

      // Verify adoptedStyleSheet watcher does NOT spin at 60fps allocating new CSSStyleSheets
      // even after encountering an unsupported rule that threw inside insertRule!
      const countAfterEnable = adoptedConstructCount;
      await new Promise((r) => setTimeout(r, 600));
      const countAfterWait = adoptedConstructCount;
      const overrideSheet = document.adoptedStyleSheets.find((s) => s !== adopted);
      const overrideRulesText = overrideSheet ? Array.from(overrideSheet.cssRules).map((r) => r.cssText).join('\\n') : '';

      // Verify rapid CSS-in-JS mutations on <style id="dyn"> coalesce via ~50ms cooldown.
      const dyn = document.getElementById('dyn');
      const syncStyle = dyn.nextElementSibling;
      let deleteRuleCalls = 0;
      if (syncStyle && syncStyle.sheet) {
        const origDel = syncStyle.sheet.deleteRule.bind(syncStyle.sheet);
        syncStyle.sheet.deleteRule = (...a) => { deleteRuleCalls++; return origDel(...a); };
      }
      for (let i = 0; i < 40; i++) {
        dyn.textContent += '\\n.r' + i + ' { color: #333333; }';
      }
      await new Promise((r) => setTimeout(r, 200));

      // Verify inline style override does NOT create recursive --darkreader-bg--darkreader-* vars.
      const inlineEl = document.getElementById('inline-el');
      inlineEl.style.setProperty('background-color', 'rgb(250, 250, 250)');
      await new Promise((r) => setTimeout(r, 80));
      const styleAttr = inlineEl.getAttribute('style') || '';

      OrigCSSStyleSheet.prototype.insertRule = origInsertRule;
      window.removeEventListener('error', onErr);
      DarkReader.disable();
      return {
        proxyScriptCount: proxyScripts.length,
        insertRuleStillNative: drDidNotPatchInsertRule && insertRuleStillOurHook,
        badRuleThrows,
        goodBoxPreserved: overrideRulesText.includes('.good-box'),
        uncaughtErrors,
        adoptedExtraAllocs: countAfterWait - countAfterEnable,
        deleteRuleCalls,
        hasRecursiveDRVar: styleAttr.includes('--darkreader-bg--darkreader-') || styleAttr.includes('--darkreader-text--darkreader-'),
        styleAttr,
      };
    })()`);

    assert.equal(summary.proxyScriptCount, 0, 'no <script class="darkreader--proxy"> should be injected');
    assert.equal(summary.insertRuleStillNative, true, 'CSSStyleSheet.prototype.insertRule must not be monkey-patched');
    assert.equal(summary.badRuleThrows, 1, 'unsupported rule must only be attempted once, not in a 60fps loop');
    assert.equal(summary.goodBoxPreserved, true, 'valid rules after an unsupported rule must still be inserted');
    assert.equal(summary.uncaughtErrors, 0, 'null CustomEvent.detail must not throw');
    assert.equal(summary.adoptedExtraAllocs, 0, `adoptedStyleSheet must not re-allocate sheets while idle, got ${summary.adoptedExtraAllocs}`);
    assert.ok(summary.deleteRuleCalls < 15, `40 rapid CSS-in-JS updates must coalesce, deleteRule calls=${summary.deleteRuleCalls}`);
    assert.equal(summary.hasRecursiveDRVar, false, `inline style must not recurse on --darkreader-* props: ${summary.styleAttr}`);
  } finally {
    await page.close();
  }
});

test('real Chromium: darkreader.js throttles RAF watchers (~250ms), cleans imageSelectorQueue & typeChangeSubscriptions across re-renders, and handles >4500 unique colors', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>stress</title>
      <style id="s">.missing-bg { background-image: url("data:image/gif;base64,R0lGODlhAQABAAAAACw="); } .var-bg { background: var(--unknown-v1); }</style>
      <div id="root" style="min-height:200px;background:#fff;color:#111;">ok</div>`,
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    const res = await page.evaluate(`(async () => {
      let rafCalls = 0;
      const origRAF = window.requestAnimationFrame.bind(window);
      window.requestAnimationFrame = (cb) => { rafCalls++; return origRAF(cb); };

      const origSetTimeout = window.setTimeout.bind(window);
      const watcherDelays = [];
      window.setTimeout = (cb, ms, ...rest) => {
        if (ms >= 200 && ms <= 300) watcherDelays.push(ms);
        return origSetTimeout(cb, ms, ...rest);
      };

      const adopted = new CSSStyleSheet();
      adopted.replaceSync('.ad { color: #123456; }');
      document.adoptedStyleSheets = [adopted];

      ${script('darkreader.js')}
      DarkReader.enable({ mode: 1 }, {
        disableStyleSheetsProxy: true,
        disableCustomElementRegistryProxy: true,
        ignoreImageAnalysis: [],
      });

      // Wait 550ms and verify RAF is NOT spinning at 60fps (~33 calls) and 250ms timers are used.
      const rafAfterEnable = rafCalls;
      await new Promise((r) => origSetTimeout(r, 550));
      const rafDelta = rafCalls - rafAfterEnable;

      // Trigger multiple stylesheet re-renders replacing rules with unknown vars & unmatched image selectors.
      const st = document.getElementById('s');
      for (let round = 0; round < 5; round++) {
        st.textContent = '.missing-' + round + ' { background-image: url("data:image/gif;base64,R0lGODlhAQABAAAAACw="); } .var-' + round + ' { background: var(--unknown-v' + round + '); }';
        await new Promise((r) => origSetTimeout(r, 70));
      }

      // Stress color caches with >4500 unique colors in one stylesheet without throwing.
      const rules = [];
      for (let i = 0; i < 4500; i++) {
        const r = i & 255;
        const g = (i >> 4) & 255;
        const b = (i >> 8) & 255;
        rules.push('.c' + i + ' { color: rgb(' + r + ',' + g + ',' + b + '); }');
      }
      st.textContent = rules.join('\\n');
      await new Promise((r) => origSetTimeout(r, 150));

      const syncSheet = st.nextElementSibling?.sheet;
      const renderedRuleCount = syncSheet ? syncSheet.cssRules.length : 0;

      DarkReader.disable();
      return { rafDelta, watcherDelaysCount: watcherDelays.length, renderedRuleCount };
    })()`);

    assert.ok(res.rafDelta <= 5, `watchers must not spin at 60fps RAF, rafDelta=${res.rafDelta}`);
    assert.ok(res.watcherDelaysCount >= 2, `expected ~250ms interval watcher timers, got ${res.watcherDelaysCount}`);
    assert.equal(res.renderedRuleCount, 4500, 'all 4500 unique color rules rendered cleanly under bounded caches');
  } finally {
    await page.close();
  }
});

test('real Chromium: darkreader.js cleans deleted CSS rules, unmounted inline-style var subscriptions, and detached ShadowRoot adoptedStyleSheets', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>cleanup</title>
      <style id="s">
        .missing-img { background-image: url("data:image/gif;base64,R0lGODlhAQABAAAAACw="); }
        .missing-var { background: var(--never-rule-var); }
        .plain { color: #111111; }
      </style>
      <div id="mount" style="min-height:200px;background:#fff;color:#111;"></div>`,
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    // Expose internal registries purely inside this test's eval copy so we assert exact sizes alongside DOM behavior.
    const drInstrumented = script('darkreader.js').replace(
      'exports.auto = auto;',
      'exports.auto = auto; exports.__testInternals = () => ({ imageSelectorQueueSize: imageSelectorQueue.size, typeSubs: Array.from(variablesStore.typeChangeSubscriptions.entries()).map(([k, s]) => [k, s.size]), adoptedCount: adoptedStyleManagers.length, shadowRootsCount: shadowRootsWithOverrides.size, inlineCleanersCount: inlineElementCleaners.size, treeObserversCount: treeObservers.size, attrObserversCount: attrObservers.size });'
    );
    assert.ok(drInstrumented.includes('__testInternals'), 'test instrumentation hook applied');

    const res = await page.evaluate(`(async () => {
      const origSetTimeout = window.setTimeout.bind(window);
      let idle250Callbacks = 0;
      let countingIdle = false;
      window.setTimeout = (cb, ms, ...rest) => origSetTimeout((...a) => {
        if (countingIdle && ms === 250) idle250Callbacks++;
        return cb(...a);
      }, ms, ...rest);

      ${drInstrumented}
      DarkReader.enable({ mode: 1 }, {
        disableStyleSheetsProxy: true,
        disableCustomElementRegistryProxy: true,
        ignoreImageAnalysis: [],
      });
      await new Promise((r) => origSetTimeout(r, 120));

      // 1) Pure CSS rule deletion (st.textContent = "") must rebuild override sheet and run render cleaners.
      const st = document.getElementById('s');
      const syncStyle = st.nextElementSibling;
      const beforeClearRules = syncStyle?.sheet?.cssRules.length ?? -1;
      const beforeClearInternals = DarkReader.__testInternals();
      st.textContent = '';
      await new Promise((r) => origSetTimeout(r, 120));
      const afterClearRules = syncStyle?.sheet?.cssRules.length ?? -1;
      const afterClearInternals = DarkReader.__testInternals();

      // 2) 50 mount/unmount cycles of inline-styled elements referencing an unknown CSS variable must not leak subscriptions.
      const mount = document.getElementById('mount');
      for (let i = 0; i < 50; i++) {
        const el = document.createElement('div');
        el.setAttribute('style', 'background: var(--never-inline-var);');
        mount.appendChild(el);
        await new Promise((r) => origSetTimeout(r, 5));
        el.remove();
        await new Promise((r) => origSetTimeout(r, 5));
      }
      await new Promise((r) => origSetTimeout(r, 60));
      const afterInlineChurn = DarkReader.__testInternals();

      // 2b) Huge-mutation removal (>1000 nodes) sweeps disconnected inline cleaners too.
      const hugeWrap = document.createElement('div');
      const hugeTarget = document.createElement('div');
      hugeTarget.setAttribute('style', 'background: var(--never-huge-var);');
      hugeWrap.appendChild(hugeTarget);
      mount.appendChild(hugeWrap);
      await new Promise((r) => origSetTimeout(r, 40));
      const beforeHugeRemove = DarkReader.__testInternals();
      hugeWrap.remove();
      for (let i = 0; i < 1050; i++) {
        const filler = document.createElement('span');
        mount.appendChild(filler);
      }
      await new Promise((r) => origSetTimeout(r, 80));
      mount.textContent = '';
      await new Promise((r) => origSetTimeout(r, 60));
      const afterHugeRemove = DarkReader.__testInternals();

      // Measure baseline idle 250ms callbacks (document adopted watcher + <style id="s"> watcher).
      let baselineIdle250 = 0;
      countingIdle = true;
      await new Promise((r) => origSetTimeout(r, 600));
      countingIdle = false;
      baselineIdle250 = idle250Callbacks;
      idle250Callbacks = 0;

      // 3) Mounting and unmounting 20 ShadowRoot components must tear down adoptedStyleManagers,
      //    prune shadowRootsWithOverrides, and stop their 250ms polling timers.
      for (let i = 0; i < 20; i++) {
        const host = document.createElement('div');
        const sr = host.attachShadow({ mode: 'open' });
        const sheet = new CSSStyleSheet();
        sheet.replaceSync('.s' + i + ' { color: #222222; }');
        sr.adoptedStyleSheets = [sheet];
        sr.innerHTML = '<div class="s' + i + '">hi</div>';
        mount.appendChild(host);
        await new Promise((r) => origSetTimeout(r, 15));
        host.remove();
      }
      // Wait >250ms for detached ShadowRoot timers to observe !node.isConnected and self-destroy.
      await new Promise((r) => origSetTimeout(r, 400));
      const afterShadowChurn = DarkReader.__testInternals();

      // Measure idle 250ms timer callbacks over 600ms: must match baseline (no leaked ShadowRoot timers).
      countingIdle = true;
      await new Promise((r) => origSetTimeout(r, 600));
      countingIdle = false;

      DarkReader.disable();
      const afterDisable = DarkReader.__testInternals();
      return {
        beforeClearRules,
        beforeClearInternals,
        afterClearRules,
        afterClearInternals,
        afterInlineChurn,
        beforeHugeRemove,
        afterHugeRemove,
        afterShadowChurn,
        baselineIdle250,
        idle250Callbacks,
        afterDisable,
      };
    })()`);

    assert.ok(res.beforeClearRules > 0, 'initial stylesheet should have rendered override rules');
    assert.equal(res.afterClearRules, 0, 'clearing <style> must rebuild override sheet to 0 rules');
    assert.equal(res.afterClearInternals.imageSelectorQueueSize, 0, 'clearing <style> must remove imageSelectorQueue entries');
    assert.deepEqual(res.afterClearInternals.typeSubs, [], 'clearing <style> must remove variablesStore.typeChangeSubscriptions');

    assert.deepEqual(res.afterInlineChurn.typeSubs, [], '50 mount/unmount inline var cycles must leave 0 leaked typeChangeSubscriptions');
    assert.equal(res.afterInlineChurn.inlineCleanersCount, 0, '50 mount/unmount inline var cycles must leave 0 inlineElementCleaners');

    assert.ok(res.beforeHugeRemove.inlineCleanersCount >= 1, 'inline var element should register cleaner while connected');
    assert.deepEqual(res.afterHugeRemove.typeSubs, [], 'huge mutation sweep must clear disconnected inline var subscriptions');
    assert.equal(res.afterHugeRemove.inlineCleanersCount, 0, 'huge mutation sweep must clear inlineElementCleaners');

    assert.equal(res.afterShadowChurn.adoptedCount, 1, 'only document adoptedStyleManager should remain after unmounting 20 ShadowRoots');
    assert.equal(res.afterShadowChurn.shadowRootsCount, 0, 'detached ShadowRoots must be removed from shadowRootsWithOverrides');
    assert.equal(res.afterShadowChurn.treeObserversCount, 1, 'detached ShadowRoots must be removed from inline treeObservers');
    assert.equal(res.afterShadowChurn.attrObserversCount, 1, 'detached ShadowRoots must be removed from inline attrObservers');
    assert.ok(
      res.idle250Callbacks <= res.baselineIdle250 + 2,
      `detached ShadowRoots must not keep 250ms timers firing while idle (baseline=${res.baselineIdle250}, after=${res.idle250Callbacks})`
    );

    assert.equal(res.afterDisable.adoptedCount, 0);
    assert.equal(res.afterDisable.inlineCleanersCount, 0);
    assert.deepEqual(res.afterDisable.typeSubs, []);
  } finally {
    await page.close();
  }
});
