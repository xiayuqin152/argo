// Regression tests for v157 WebKit anti-tamper watermark ping-pong, inline
// image analysis / canvas IOSurface retention, positive fetch caching, and
// Safari-specific Dark Reader churn fixes in mac/Resources/browser/{darkreader,loom-dark}.js.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { openPage, serve, script } from '../browser-agent-page.mjs';

const readBrowser = (name) =>
  fs.readFileSync(new URL(`../../../mac/Resources/browser/${name}`, import.meta.url), 'utf8');

const SVG_WATERMARK_DATA_URL =
  'data:image/svg+xml;base64,' +
  Buffer.from(
    '<svg xmlns="http://www.w3.org/2000/svg" width="120" height="60">' +
      '<text x="8" y="36" fill="rgba(128,128,128,0.12)" font-size="14">WATERMARK</text>' +
    '</svg>'
  ).toString('base64');

const WHITE_SVG_DATA_URL =
  'data:image/svg+xml;base64,' +
  Buffer.from(
    '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64">' +
      '<rect width="64" height="64" fill="#ffffff"/>' +
    '</svg>'
  ).toString('base64');

const DARK_SVG_DATA_URL =
  'data:image/svg+xml;base64,' +
  Buffer.from(
    '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64">' +
      '<rect width="64" height="64" fill="#101010"/>' +
    '</svg>'
  ).toString('base64');

// ============================================================================
// 1. loom-dark.js bounded positive text cache
// ============================================================================

test('loom-dark.js caches positive CSS text fetches in-world with 32-entry LRU and 4 MiB byte caps', async () => {
  const glue = readBrowser('loom-dark.js');
  const nativeCalls = [];
  let registeredFetchMethod = null;
  let enabled = false;
  const payloads = new Map();
  let delayNext = null;

  const DarkReader = {
    setFetchMethod(fn) { registeredFetchMethod = fn; },
    enable() { enabled = true; },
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
    Date,
    location: { protocol: 'https:', hostname: 'app.example.com', href: 'https://app.example.com/page' },
    document: { documentElement: {}, readyState: 'complete' },
    DarkReader,
    DarkReaderDetector,
    webkit: {
      messageHandlers: {
        argoDarkFetch: {
          async postMessage(payload) {
            nativeCalls.push(payload.url);
            if (delayNext) {
              const gate = delayNext;
              delayNext = null;
              await gate;
            }
            const text = payloads.has(payload.url)
              ? payloads.get(payload.url)
              : `/* css for ${payload.url} */ body { color: #222; }`;
            return { ok: true, status: 200, contentType: 'text/css', text };
          },
        },
      },
    },
  });
  env.globalThis = env;
  vm.runInContext(glue, env);

  // Concurrent requests for the same URL coalesce to 1 XPC IPC call and populate positive cache.
  let releaseGate;
  delayNext = new Promise((r) => { releaseGate = r; });
  const p1 = DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/shared.css', responseType: 'text', mimeType: 'text/css' });
  const p2 = DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/shared.css', responseType: 'text', mimeType: 'text/css' });
  releaseGate();
  const [r1, r2] = await Promise.all([p1, p2]);
  assert.equal(r1, r2);
  assert.equal(nativeCalls.length, 1, 'concurrent requests must share 1 in-flight IPC');

  // Re-inserted <link> fetching the same URL via Plugins.fetch or setFetchMethod hits cache (0 IPC).
  const r3 = await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/shared.css', responseType: 'text' });
  assert.equal(r3, r1);
  const resp = await registeredFetchMethod('https://cdn.example.com/shared.css');
  assert.equal(await resp.text(), r1);
  assert.equal(nativeCalls.length, 1, 'cached CSS text must not re-cross native IPC');

  // Entry cap = 32 with LRU refresh: fill 32 distinct entries, touch entry 0, add entry 32.
  for (let i = 0; i < 32; i++) {
    await DarkReader.Plugins.fetch({ url: `https://cdn.example.com/sheet-${i}.css`, responseType: 'text' });
  }
  const callsAfter32 = nativeCalls.length;
  // Touch sheet-0 so it becomes MRU; sheet-1 is now LRU.
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/sheet-0.css', responseType: 'text' });
  assert.equal(nativeCalls.length, callsAfter32, 'sheet-0 is still cached before overflow');
  // Insert sheet-32 -> evicts sheet-1 (oldest untouched), keeps sheet-0.
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/sheet-32.css', responseType: 'text' });
  assert.equal(nativeCalls.length, callsAfter32 + 1);
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/sheet-0.css', responseType: 'text' });
  assert.equal(nativeCalls.length, callsAfter32 + 1, 'LRU-refreshed sheet-0 stays cached');
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/sheet-1.css', responseType: 'text' });
  assert.equal(nativeCalls.length, callsAfter32 + 2, 'evicted sheet-1 must re-fetch');

  // Byte cap = 4 MiB (UTF-16 length * 2): two 1M-char strings (2 MiB each = 4 MiB) fit; a third evicts the first.
  const oneMillionChars = 'a'.repeat(1024 * 1024);
  payloads.set('https://cdn.example.com/big-1.css', oneMillionChars);
  payloads.set('https://cdn.example.com/big-2.css', oneMillionChars);
  payloads.set('https://cdn.example.com/big-3.css', oneMillionChars);
  payloads.set('https://cdn.example.com/too-big.css', 'b'.repeat(2 * 1024 * 1024 + 1));

  const beforeBig = nativeCalls.length;
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-1.css', responseType: 'text' });
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-2.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 2);
  // Both big-1 and big-2 fit within 4 MiB.
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-1.css', responseType: 'text' });
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-2.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 2, 'both 2 MiB entries fit inside 4 MiB budget');

  // Adding big-3 (2 MiB) evicts big-1 (oldest) so total cached bytes stay <= 4 MiB.
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-3.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 3);
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-2.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 3, 'big-2 remains cached');
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-3.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 3, 'big-3 remains cached');

  // Oversized response (> 4 MiB) is returned cleanly without evicting cached entries and is not cached itself.
  const huge = await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/too-big.css', responseType: 'text' });
  assert.equal(huge.length, 2 * 1024 * 1024 + 1);
  assert.equal(nativeCalls.length, beforeBig + 4);
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-2.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 4, 'oversized payload must not evict existing cached entries');
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/too-big.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 5, 'oversized payload is not retained in cache');

  // Disabling dark mode clears cached CSS text.
  env.__argoDarkMode.set({ mode: 'site', exceptions: [] });
  env.__argoDarkMode.set({ mode: 'force', exceptions: [] });
  await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/big-2.css', responseType: 'text' });
  assert.equal(nativeCalls.length, beforeBig + 6, 'disabling dark mode clears positive fetch cache');
});

// ============================================================================
// 2. Real Chromium: anti-tamper watermark MutationObserver -> 0 ping-pong, 0 canvas
// ============================================================================

test('real Chromium: anti-tamper watermark MutationObserver causes 0 ping-pong iterations and 0 canvas allocations', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>watermark-overlay</title>
      <body style="min-height:400px;background-color:#ffffff;background-image:url('${SVG_WATERMARK_DATA_URL}');">
        <div id="content" style="background-color:#ffffff;color:#111111;padding:12px;">Readable page content</div>
        <div id="reset-target" style="background-color:#ffffff;color:#222222;">Resettable element</div>
        <div id="static-bg-url" style="background:url('${SVG_WATERMARK_DATA_URL}') repeat;">Static shorthand bg url</div>
        <div id="abs-watermark" style="position:absolute;inset:0;pointer-events:none;background-image:url('${SVG_WATERMARK_DATA_URL}');"></div>
      </body>`,
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    const summary = await page.evaluate(`(async () => {
      const watermarkUrl = ${JSON.stringify(SVG_WATERMARK_DATA_URL)};
      let canvasAllocations = 0;
      const origCreateElement = document.createElement.bind(document);
      document.createElement = function(tag, opts) {
        if (String(tag).toLowerCase() === 'canvas') canvasAllocations++;
        return origCreateElement(tag, opts);
      };

      // Build an anti-tamper fixed pointer-events:none background-image overlay
      // guarded by a page MutationObserver that tears down and recreates it on
      // any attribute or childList mutation touching the overlay.
      let watermarkRecreations = 0;
      let watermarkAttrMutations = 0;
      let staticBgUrlAttrMutations = 0;
      let absWatermarkAttrMutations = 0;
      const MAX_SAFETY_RECREATIONS = 40;

      function createWatermarkOverlay() {
        const el = origCreateElement('div');
        el.setAttribute('data-role', 'watermark-overlay');
        el.setAttribute(
          'style',
          'position: fixed !important; inset: 0px !important; z-index: 2147483647 !important; ' +
          'pointer-events: none !important; background: url("' + watermarkUrl + '") repeat !important;'
        );
        return el;
      }

      let watermarkEl = createWatermarkOverlay();
      document.body.appendChild(watermarkEl);

      const staticBgEl = document.getElementById('static-bg-url');
      const absWatermarkEl = document.getElementById('abs-watermark');

      let rebuilding = false;
      const pageObserver = new MutationObserver((records) => {
        if (rebuilding) return;
        let tampered = false;
        for (const rec of records) {
          if (rec.target === staticBgEl && rec.type === 'attributes') {
            staticBgUrlAttrMutations++;
          }
          if (rec.target === absWatermarkEl && rec.type === 'attributes') {
            absWatermarkAttrMutations++;
          }
          if (rec.target === watermarkEl) {
            if (rec.type === 'attributes') watermarkAttrMutations++;
            tampered = true;
          }
          for (const removed of rec.removedNodes) {
            if (removed === watermarkEl) tampered = true;
          }
        }
        if (tampered && watermarkRecreations < MAX_SAFETY_RECREATIONS) {
          rebuilding = true;
          watermarkRecreations++;
          watermarkEl.remove();
          watermarkEl = createWatermarkOverlay();
          document.body.appendChild(watermarkEl);
          rebuilding = false;
        }
      });
      pageObserver.observe(document.body, {
        childList: true,
        subtree: true,
        attributes: true,
      });

      window.__argoDarkConfig = { mode: 'force', exceptions: [] };
      ${script('darkreader-detector.js')}
      ${script('darkreader.js')}
      ${script('loom-dark.js')}

      await new Promise((r) => setTimeout(r, 200));

      // Also dynamically insert a brand-new fixed pointer-events:none overlay after enable.
      const dynamicWatermark = createWatermarkOverlay();
      dynamicWatermark.setAttribute('data-role', 'watermark-overlay-dynamic');
      let dynamicAttrMutations = 0;
      const dynObs = new MutationObserver((records) => {
        for (const rec of records) {
          if (rec.target === dynamicWatermark && rec.type === 'attributes') {
            dynamicAttrMutations++;
          }
        }
      });
      dynObs.observe(dynamicWatermark, { attributes: true });
      document.body.appendChild(dynamicWatermark);
      await new Promise((r) => setTimeout(r, 150));

      // Verify normal inline-styled content still gets darkened.
      const contentEl = document.getElementById('content');
      const contentDarkened =
        contentEl.hasAttribute('data-darkreader-inline-bgcolor') &&
        contentEl.hasAttribute('data-darkreader-inline-color');

      // Verify transitioning a previously darkened element to "initial" still updates customProp.
      const resetEl = document.getElementById('reset-target');
      const resetWasDarkened = resetEl.hasAttribute('data-darkreader-inline-bgcolor');
      resetEl.style.backgroundColor = 'initial';
      await new Promise((r) => setTimeout(r, 80));
      const resetPropAfterInitial = resetEl.style.getPropertyValue('--darkreader-inline-bgcolor').trim();

      pageObserver.disconnect();
      dynObs.disconnect();
      DarkReader.disable();

      return {
        canvasAllocations,
        watermarkRecreations,
        watermarkAttrMutations,
        absWatermarkAttrMutations,
        staticBgUrlAttrMutations,
        dynamicAttrMutations,
        watermarkHasDRAttr: watermarkEl.hasAttribute('data-darkreader-inline-bgcolor') || watermarkEl.hasAttribute('data-darkreader-inline-bgimage'),
        staticBgHasDRAttr: staticBgEl.hasAttribute('data-darkreader-inline-bgcolor'),
        contentDarkened,
        resetWasDarkened,
        resetPropAfterInitial,
      };
    })()`);

    assert.equal(summary.watermarkRecreations, 0, 'anti-tamper watermark overlay must cause 0 ping-pong recreations');
    assert.equal(summary.watermarkAttrMutations, 0, 'fixed pointer-events:none overlay must suffer 0 attribute mutations');
    assert.equal(summary.absWatermarkAttrMutations, 0, 'absolute pointer-events:none overlay must suffer 0 attribute mutations');
    assert.equal(summary.dynamicAttrMutations, 0, 'dynamically inserted overlay must suffer 0 attribute mutations');
    assert.equal(summary.staticBgUrlAttrMutations, 0, 'CSSOM-expanded background-color:initial must not mutate element attributes');
    assert.equal(summary.watermarkHasDRAttr, false, 'watermark overlay must not receive data-darkreader-inline-* attributes');
    assert.equal(summary.staticBgHasDRAttr, false, 'static shorthand background:url() must not receive data-darkreader-inline-bgcolor');
    assert.equal(summary.canvasAllocations, 0, 'ignoreImageAnalysis:["*"] must block inline image analysis and allocate 0 canvases');
    assert.equal(summary.contentDarkened, true, 'ordinary inline-styled content must still be darkened');
    assert.equal(summary.resetWasDarkened, true, 'reset-target should start darkened');
    assert.equal(summary.resetPropAfterInitial, 'initial', 'transitioning an already-overridden element to initial must update its custom property');
  } finally {
    await page.close();
  }
});

// ============================================================================
// 3. Real Chromium: WebKit cross-world microtask ordering & bounded teardown
// ============================================================================

test('real Chromium: teardown detection survives WebKit cross-world microtask ordering and caps anti-tamper loops at 4', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>teardown-order</title>
      <body style="min-height:300px;background:#ffffff;color:#111111;">
        <div id="wk-host"></div>
        <div id="loop-container"></div>
      </body>`,
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    const drInstrumented = script('darkreader.js').replace(
      'exports.auto = auto;',
      'exports.auto = auto; exports.__testTeardown = { DEFAULT_THEME, overrideInlineStyle, parentHadTeardown, resetInlineStyleLoopDetection, getMaxLoopTeardowns: () => MAX_LOOP_TEARDOWNS, getPendingCount: () => inlineStyleParents.size };'
    );
    assert.ok(drInstrumented.includes('__testTeardown'));

    const res = await page.evaluate(`(async () => {
      ${drInstrumented}
      const td = DarkReader.__testTeardown;
      const theme = { ...td.DEFAULT_THEME, mode: 1 };

      // Part A: Simulate WebKit cross-world microtask ordering where isolated-world
      // queueMicrotask() runs BEFORE the page-world MutationObserver disconnects the node!
      const wkHost = document.getElementById('wk-host');
      td.resetInlineStyleLoopDetection();
      const pendingAfterFirstMicrotask = [];
      for (let i = 0; i < 4; i++) {
        const node = document.createElement('div');
        node.setAttribute('style', 'background-color: #ffffff; color: #111111;');
        wkHost.appendChild(node);

        // Isolated-world inline style mutation schedules macrotask checkForTeardown via setTimeout(..., 0).
        td.overrideInlineStyle(node, theme, [], ['*']);

        // First microtask simulates JSC isolated-world microtask checkpoint running BEFORE
        // WebCore delivers cross-world MutationObserver records to the .page world.
        await new Promise((resolve) => {
          queueMicrotask(() => {
            // Node is STILL connected here (page observer hasn't run yet).
            pendingAfterFirstMicrotask.push(td.getPendingCount());
            // Delayed .page world MutationObserver runs after isolated-world microtask,
            // removing the mutated element before the next macrotask turn.
            Promise.resolve().then(() => {
              node.remove();
              resolve();
            });
          });
        });

        // Wait for macrotask setTimeout(checkForTeardown, 0) to observe !node.isConnected.
        await new Promise((r) => setTimeout(r, 10));
      }

      const fifthNode = document.createElement('div');
      fifthNode.setAttribute('style', 'background-color: #ffffff; color: #111111;');
      wkHost.appendChild(fifthNode);
      const fifthSuspended = td.parentHadTeardown(fifthNode);
      td.overrideInlineStyle(fifthNode, theme, [], ['*']);
      const fifthMutated = fifthNode.hasAttribute('data-darkreader-inline-bgcolor');

      // Part B: Real live MutationObserver anti-tamper loop on a non-watermark colored element.
      // Even without structural watermark skipping, DarkReader must detect teardown and
      // halt after MAX_LOOP_TEARDOWNS = 4 iterations without freezing the microtask queue.
      td.resetInlineStyleLoopDetection();
      const loopContainer = document.getElementById('loop-container');
      let recreateCount = 0;
      const SAFETY_LIMIT = 30;
      let guardedNode = null;
      let swapping = false;

      function mountGuardedColoredNode() {
        const el = document.createElement('div');
        el.setAttribute('style', 'background-color: #fafafa; color: #222222;');
        el.textContent = 'guarded-' + recreateCount;
        loopContainer.appendChild(el);
        return el;
      }

      DarkReader.enable({ mode: 1 }, {
        disableStyleSheetsProxy: true,
        disableCustomElementRegistryProxy: true,
        ignoreImageAnalysis: ['*'],
      });
      await new Promise((r) => setTimeout(r, 60));

      const loopObserver = new MutationObserver((records) => {
        if (swapping) return;
        let touched = false;
        for (const rec of records) {
          if (rec.target === guardedNode && rec.type === 'attributes') {
            touched = true;
          }
        }
        if (touched && recreateCount < SAFETY_LIMIT) {
          swapping = true;
          recreateCount++;
          guardedNode.remove();
          guardedNode = mountGuardedColoredNode();
          swapping = false;
        }
      });
      loopObserver.observe(loopContainer, { attributes: true, subtree: true });

      guardedNode = mountGuardedColoredNode();
      await new Promise((r) => setTimeout(r, 250));
      const countAfterSettle = recreateCount;
      const finalNodeConnected = Boolean(guardedNode && guardedNode.isConnected);
      const finalNodeUntouched = Boolean(guardedNode && !guardedNode.hasAttribute('data-darkreader-inline-bgcolor'));

      // Wait another 150ms to confirm complete quiescence.
      await new Promise((r) => setTimeout(r, 150));
      const countAfterWait = recreateCount;

      loopObserver.disconnect();
      DarkReader.disable();

      return {
        maxLoopTeardowns: td.getMaxLoopTeardowns(),
        pendingAfterFirstMicrotask,
        fifthSuspended,
        fifthMutated,
        countAfterSettle,
        countAfterWait,
        finalNodeConnected,
        finalNodeUntouched,
      };
    })()`);

    assert.equal(res.maxLoopTeardowns, 4, 'MAX_LOOP_TEARDOWNS must be lowered to 4');
    assert.deepEqual(
      res.pendingAfterFirstMicrotask,
      [1, 1, 1, 1],
      'inlineStyleParents must still hold pending entry after queueMicrotask (not cleared prematurely before page MutationObserver)'
    );
    assert.equal(res.fifthSuspended, true, 'after 4 cross-world teardowns parentHadTeardown must suspend container');
    assert.equal(res.fifthMutated, false, 'suspended container must not mutate the 5th recreated element');
    assert.equal(res.countAfterSettle, 4, `live anti-tamper loop must halt at 4 teardowns, got ${res.countAfterSettle}`);
    assert.equal(res.countAfterWait, 4, 'no further teardowns may occur once container is suspended');
    assert.equal(res.finalNodeConnected, true, '5th recreated node stays connected');
    assert.equal(res.finalNodeUntouched, true, '5th recreated node is not mutated by DarkReader');
  } finally {
    await page.close();
  }
});

// ============================================================================
// 4. Real Chromium: analyzeImage zeroes temporary canvas dimensions immediately
// ============================================================================

test('real Chromium: analyzeImage zeroes canvas dimensions to 0x0 after reading pixels and still analyzes consecutive images accurately', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>canvas-cleanup</title>
      <body style="min-height:200px;background:#fff;color:#111;">ok</body>`,
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    const drInstrumented = script('darkreader.js').replace(
      'exports.auto = auto;',
      'exports.auto = auto; exports.__testImages = { getImageDetails, removeCanvas };'
    );
    assert.ok(drInstrumented.includes('__testImages'));

    const res = await page.evaluate(`(async () => {
      const createdCanvases = [];
      const origCreateElement = document.createElement.bind(document);
      document.createElement = function(tag, opts) {
        const el = origCreateElement(tag, opts);
        if (String(tag).toLowerCase() === 'canvas') {
          createdCanvases.push(el);
        }
        return el;
      };

      ${drInstrumented}
      const whiteDetails = await DarkReader.__testImages.getImageDetails(${JSON.stringify(WHITE_SVG_DATA_URL)});
      const dimsAfterFirst = createdCanvases.map((c) => ({ w: c.width, h: c.height }));

      const darkDetails = await DarkReader.__testImages.getImageDetails(${JSON.stringify(DARK_SVG_DATA_URL)});
      const dimsAfterSecond = createdCanvases.map((c) => ({ w: c.width, h: c.height }));

      DarkReader.__testImages.removeCanvas();
      const dimsAfterRemove = createdCanvases.map((c) => ({ w: c.width, h: c.height }));

      return {
        canvasCount: createdCanvases.length,
        whiteIsLight: whiteDetails.isLight,
        whiteIsDark: whiteDetails.isDark,
        darkIsDark: darkDetails.isDark,
        darkIsLight: darkDetails.isLight,
        dimsAfterFirst,
        dimsAfterSecond,
        dimsAfterRemove,
      };
    })()`);

    assert.equal(res.canvasCount, 1, 'analyzeImage should reuse a single scratch canvas');
    assert.equal(res.whiteIsLight, true, 'first image analysis must detect white SVG as light');
    assert.equal(res.whiteIsDark, false);
    assert.equal(res.darkIsDark, true, 'second consecutive analysis after zeroing must detect dark SVG as dark');
    assert.equal(res.darkIsLight, false);
    assert.deepEqual(res.dimsAfterFirst, [{ w: 0, h: 0 }], 'canvas must be zeroed to 0x0 immediately after first analyzeImage');
    assert.deepEqual(res.dimsAfterSecond, [{ w: 0, h: 0 }], 'canvas must be zeroed to 0x0 immediately after second analyzeImage');
    assert.deepEqual(res.dimsAfterRemove, [{ w: 0, h: 0 }], 'removeCanvas leaves canvas at 0x0');
  } finally {
    await page.close();
  }
});

// ============================================================================
// 5. Real Chromium: WebKit retention & churn fixes in darkreader.js
// ============================================================================

test('real Chromium: darkreader.js gates :not(:defined), strips Safari !important, guards large handleEmptyShorthand, removes re-wrapped adopted sheets, caps parsedURLCache at 1024, and records corsCopiesTextLengths', async t => {
  const server = await serve({
    '/': `<!doctype html><meta charset="utf-8"><title>webkit-churn</title>
      <style id="safari-style">
        .imp-var { background: var(--unknown-safari-fallback, #ffffff) !important; }
      </style>
      <style id="small-empty"></style>
      <style id="huge-empty"></style>
      <div id="mount" style="min-height:200px;background:#fff;color:#111;">
        <div class="imp-var">var box</div>
      </div>`,
    '/ext.css': {
      type: 'text/css; charset=utf-8',
      body: '.ext-box { color: #222222; background-color: #ffffff; }',
    },
  });
  t.after(() => server.close());
  const page = await openPage({});
  try {
    await page.goto(server.origin + '/');
    const drInstrumented = script('darkreader.js').replace(
      'exports.auto = auto;',
      'exports.auto = auto; exports.__testChurn = { DEFAULT_THEME, isSafari, iterateCSSDeclarations, isFallbackResolved, parsedURLCache, parseURL, undefinedGroups, handleEmptyShorthand, variablesStore, corsCopies, corsCopiesTextLengths, createManager };'
    );
    assert.ok(drInstrumented.includes('__testChurn'));

    const res = await page.evaluate(`(async () => {
      // Spoof Safari userAgent (and clear Chromium userAgentData) BEFORE evaluating darkreader.js
      // so isSafari === true genuinely.
      Object.defineProperty(navigator, 'userAgentData', {
        value: undefined,
        configurable: true,
      });
      Object.defineProperty(navigator, 'userAgent', {
        value: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15',
        configurable: true,
      });

      // Spy on querySelectorAll(':not(:defined)') calls on Document and Element.
      let notDefinedCalls = 0;
      const origDocQSA = Document.prototype.querySelectorAll;
      const origElQSA = Element.prototype.querySelectorAll;
      Document.prototype.querySelectorAll = function(sel) {
        if (String(sel).includes(':not(:defined)')) notDefinedCalls++;
        return origDocQSA.call(this, sel);
      };
      Element.prototype.querySelectorAll = function(sel) {
        if (String(sel).includes(':not(:defined)')) notDefinedCalls++;
        return origElQSA.call(this, sel);
      };

      // Construct an adopted stylesheet + a simulated cross-world re-wrapped DarkReader sheet
      // (has #__darkreader__adoptedOverride rule, but NOT registered in DarkReader's overrides$1 WeakSet).
      const sourceAdopted = new CSSStyleSheet();
      sourceAdopted.replaceSync('.ad-card { background-color: #ffffff; color: #111111; }');
      const staleRewrappedDRSheet = new CSSStyleSheet();
      staleRewrappedDRSheet.replaceSync('#__darkreader__adoptedOverride {} .stale { color: red; }');
      document.adoptedStyleSheets = [sourceAdopted, staleRewrappedDRSheet];

      ${drInstrumented}
      const tc = DarkReader.__testChurn;

      DarkReader.enable({ mode: 1 }, {
        disableStyleSheetsProxy: true,
        disableCustomElementRegistryProxy: true,
        ignoreImageAnalysis: ['*'],
      });
      await new Promise((r) => setTimeout(r, 120));

      // 5a) Custom element churn with disableCustomElementRegistryProxy: true.
      const mount = document.getElementById('mount');
      for (let i = 0; i < 30; i++) {
        const ce = document.createElement('x-test-widget-' + i);
        mount.appendChild(ce);
        ce.remove();
      }
      // Also trigger a huge mutation (>1000 elements) containing undefined custom elements.
      const frag = document.createDocumentFragment();
      for (let i = 0; i < 1050; i++) {
        frag.appendChild(document.createElement(i % 20 === 0 ? 'x-huge-widget' : 'span'));
      }
      mount.appendChild(frag);
      await new Promise((r) => setTimeout(r, 80));
      mount.textContent = '';
      await new Promise((r) => setTimeout(r, 60));
      const undefinedGroupsSize = tc.undefinedGroups.size;

      // 5b) Safari !important stripping on var() shorthand: check rendered rule & synchronous resolution (no async Promise leak).
      const safariStyle = document.getElementById('safari-style');
      const safariRule = safariStyle.sheet.cssRules[0];
      const safariIterated = [];
      tc.iterateCSSDeclarations(safariRule.style, (p, v) => safariIterated.push([p, v]));
      const safariBgEntry = safariIterated.find(([p]) => p === 'background');
      const modFn = tc.variablesStore.getModifierForVarDependant(
        'background',
        safariBgEntry ? safariBgEntry[1] : '',
        safariRule
      );
      const modResult = modFn ? modFn({ ...tc.DEFAULT_THEME, mode: 1 }) : null;
      const safariSync = safariStyle.nextElementSibling;
      const safariOverrideCSS = safariSync?.sheet
        ? Array.from(safariSync.sheet.cssRules).map((r) => r.cssText).join('\\n')
        : '';
      const hasDoubleImportant = /!important\\s*!important/i.test(safariOverrideCSS);
      const resolvedSyncAsString = typeof modResult === 'string' && !(modResult instanceof Promise);
      const safariBgVal = safariBgEntry ? safariBgEntry[1] : '';

      // 5c) handleEmptyShorthand skips scanning ownerNode.textContent when length > 32768.
      const smallStyle = document.getElementById('small-empty');
      smallStyle.textContent = '.sm-box { background: linear-gradient(red, blue); color: #111; }';
      const hugeStyle = document.getElementById('huge-empty');
      hugeStyle.textContent = '/* ' + 'x'.repeat(33000) + ' */ .lg-box { background: linear-gradient(red, blue); color: #111; }';
      const smallCalls = [];
      const hugeCalls = [];
      tc.handleEmptyShorthand('background', smallStyle.sheet.cssRules[0].style, (p, v) => smallCalls.push([p, v]));
      tc.handleEmptyShorthand('background', hugeStyle.sheet.cssRules[0].style, (p, v) => hugeCalls.push([p, v]));

      // 5d) AdoptedStyleSheets clear() removes cross-world re-wrapped DarkReader sheet.
      const adoptedWhileEnabled = document.adoptedStyleSheets.length;
      const staleStillPresentWhileEnabled = document.adoptedStyleSheets.includes(staleRewrappedDRSheet);

      // 5e) parsedURLCache capped at 1024 entries.
      tc.parsedURLCache.clear();
      for (let i = 0; i < 1500; i++) {
        tc.parseURL('https://cdn.example.com/asset-' + i + '.css');
      }
      const parsedURLCacheSize = tc.parsedURLCache.size;

      // 5f) corsCopiesTextLengths recorded in the else branch on first creation so a repeat
      // createOrUpdateCORSCopy with identical resolved text length skips redundant replaceSync.
      let corsReplaceSyncCalls = 0;
      const origReplaceSync = CSSStyleSheet.prototype.replaceSync;
      CSSStyleSheet.prototype.replaceSync = function(text) {
        if (String(text).includes('.ext-box')) corsReplaceSyncCalls++;
        return origReplaceSync.call(this, text);
      };
      const importStyle = document.createElement('style');
      importStyle.textContent = '@import url("/ext.css"); /* a */';
      document.head.appendChild(importStyle);
      await new Promise((r) => setTimeout(r, 120));
      const recordedLengthAfterFirst = tc.corsCopiesTextLengths.get(importStyle) ?? 0;
      // Mutate characterData keeping the same @import text length: enters createOrUpdateCORSCopy
      // if (corsCopies.has(element)) branch; since recorded length === fullCSSText.length,
      // replaceSync must NOT be called a second time.
      importStyle.firstChild.data = '@import url("/ext.css"); /* b */';
      await new Promise((r) => setTimeout(r, 120));
      CSSStyleSheet.prototype.replaceSync = origReplaceSync;

      DarkReader.disable();
      const adoptedAfterDisable = document.adoptedStyleSheets.length;
      const staleStillPresentAfterDisable = document.adoptedStyleSheets.includes(staleRewrappedDRSheet);

      Document.prototype.querySelectorAll = origDocQSA;
      Element.prototype.querySelectorAll = origElQSA;

      return {
        isSafari: tc.isSafari,
        notDefinedCalls,
        undefinedGroupsSize,
        safariOverrideCSS,
        safariBgVal,
        resolvedSyncAsString,
        hasDoubleImportant,
        smallCallsCount: smallCalls.length,
        hugeCallsCount: hugeCalls.length,
        adoptedWhileEnabled,
        staleStillPresentWhileEnabled,
        adoptedAfterDisable,
        staleStillPresentAfterDisable,
        parsedURLCacheSize,
        recordedLengthAfterFirst,
        corsReplaceSyncCalls,
      };
    })()`);

    assert.equal(res.isSafari, true, 'Safari UA override must activate isSafari branch');
    assert.equal(res.notDefinedCalls, 0, 'disableCustomElementRegistryProxy:true must never query :not(:defined)');
    assert.equal(res.undefinedGroupsSize, 0, 'disableCustomElementRegistryProxy:true must never retain nodes in undefinedGroups');
    assert.equal(res.safariBgVal, 'var(--unknown-safari-fallback, #ffffff)', 'Safari iterateCSSDeclarations must strip trailing !important from shorthand var()');
    assert.equal(res.resolvedSyncAsString, true, 'stripped !important var() with fallback must resolve synchronously as a string without leaking an async Promise');
    assert.equal(res.hasDoubleImportant, false, `Safari !important shorthand must not emit double !important: ${res.safariOverrideCSS}`);
    assert.match(res.safariOverrideCSS, /\.imp-var/, 'Safari !important var() rule must be rendered synchronously');
    assert.equal(res.smallCallsCount, 1, 'handleEmptyShorthand must still scan small (<32KB) style sheets');
    assert.equal(res.hugeCallsCount, 0, 'handleEmptyShorthand must skip scanning style sheets larger than 32768 chars');
    assert.equal(res.staleStillPresentWhileEnabled, false, 'clear() must evict cross-world re-wrapped DarkReader adopted sheet during render');
    assert.equal(res.adoptedWhileEnabled, 2, 'only source sheet + 1 DarkReader override sheet should be adopted while enabled');
    assert.equal(res.staleStillPresentAfterDisable, false, 'disable() must not leave re-wrapped DarkReader sheet behind');
    assert.equal(res.adoptedAfterDisable, 1, 'only the original source adopted sheet should remain after disable()');
    assert.equal(res.parsedURLCacheSize, 1024, 'parsedURLCache must stay capped at 1024 entries');
    assert.ok(res.recordedLengthAfterFirst > 0, 'corsCopiesTextLengths must be populated in the else branch on first creation');
    assert.equal(res.corsReplaceSyncCalls, 1, 'second CORS copy update with identical text length must skip redundant replaceSync');
  } finally {
    await page.close();
  }
});
