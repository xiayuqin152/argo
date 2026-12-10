// Real headless Chromium tests for r40 widescreen/document screenshot helpers
// in mac/Resources/browser/loom-agent.js: 100vh SPA inner scroll container
// auto-detection, explicit scrollSelector, scrollCaptureTarget, inner-scroller
// hideFixed/restoreFixed, tall-card selectorBox inside an inner scroll
// container, hideSelectors sidebar collapse, and taint-safe settleState.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../browser-agent-page.mjs';

const spaFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>SPA Dashboard Fixture</title>
<style>
  * { box-sizing: border-box; }
  html, body { margin: 0; padding: 0; width: 100%; height: 100vh; overflow: hidden; font: 14px sans-serif; }
  .shell { display: flex; flex-direction: column; width: 100%; height: 100vh; overflow: hidden; }
  header.topbar { height: 60px; flex: 0 0 60px; background: #1e293b; color: #fff; display: flex; align-items: center; padding: 0 16px; }
  .body-row { display: flex; flex: 1 1 auto; min-height: 0; overflow: hidden; }
  aside.sidebar { width: 240px; flex: 0 0 240px; overflow-y: auto; background: #f1f5f9; border-right: 1px solid #cbd5e1; }
  .sidebar-inner { height: 1600px; padding: 12px; }
  main#dashboard { flex: 1 1 auto; min-width: 0; height: 100%; overflow-y: auto; position: relative; background: #fff; }
  .sticky-subnav { position: sticky; top: 0; height: 44px; background: #e2e8f0; z-index: 5; }
  .panel { margin: 20px; padding: 16px; border: 1px solid #cbd5e1; background: #f8fafc; }
  #top-panel { height: 700px; }
  #tall-card { height: 1100px; background: #eef2ff; }
  #bottom-panel { height: 700px; }
  #aux-scroller { width: 320px; height: 200px; overflow-y: auto; border: 1px solid #94a3b8; margin: 20px; }
  #aux-scroller .aux-body { height: 900px; }
  .floating-help { position: fixed; right: 24px; bottom: 24px; width: 80px; height: 32px; background: #0ea5e9; z-index: 20; }
  .sidebar-float { position: fixed; left: 16px; bottom: 24px; width: 80px; height: 32px; background: #64748b; z-index: 20; }
  canvas { display: block; width: 400px; height: 160px; }
</style>
</head>
<body>
<div class="shell">
  <header class="topbar">Argos 监控看板</header>
  <div class="body-row">
    <aside class="sidebar">
      <div class="sidebar-inner">导航菜单</div>
    </aside>
    <main id="dashboard" role="main">
      <div id="subnav" class="sticky-subnav">时间范围：近 24 小时</div>
      <section id="top-panel" class="panel">
        <h2>概览指标</h2>
        <canvas id="chart-a" width="400" height="160"></canvas>
      </section>
      <section id="tall-card" class="panel">
        <h2>长卡片详情</h2>
        <canvas id="chart-b" width="400" height="160"></canvas>
      </section>
      <div id="aux-scroller">
        <div class="aux-body">
          <div id="aux-item" style="margin-top: 350px; height: 120px; background: #fef08a;">辅助容器项</div>
        </div>
      </div>
      <section id="bottom-panel" class="panel">底部面板</section>
    </main>
  </div>
</div>
<div id="float-over-dash" class="floating-help">帮助</div>
<div id="float-over-side" class="sidebar-float">侧栏徽标</div>
</body>
</html>`;

const bodyScrollFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Body-Scrolling SPA Fixture</title>
<style>
  html { margin: 0; padding: 0; height: 100%; overflow: hidden; }
  body { margin: 0; padding: 0; height: 100%; overflow-y: auto; font: 14px sans-serif; }
  .content { height: 2800px; padding: 20px; }
</style>
</head>
<body>
  <div class="content">
    <h1>Body-scrolling SPA</h1>
    <div id="bottom-marker" style="margin-top: 2200px; height: 120px;">Bottom Marker</div>
  </div>
</body>
</html>`;

const partialScrollerFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Partial Viewport Scroller Fixture</title>
<style>
  * { box-sizing: border-box; }
  html, body { margin: 0; padding: 0; width: 100%; height: 100vh; overflow: clip; }
  header { height: 60px; background: #1e293b; }
  main#fullvh { width: 100%; height: 100vh; overflow-y: auto; position: relative; }
  .tall-inner { height: 2600px; padding: 16px; }
  #mid-card { margin-top: 500px; height: 300px; background: #dbeafe; }
  #zero-el { display: none; }
</style>
</head>
<body>
  <header>Header 60px</header>
  <main id="fullvh">
    <div class="tall-inner">
      <div id="mid-card">Card</div>
      <div id="zero-el">Hidden</div>
    </div>
  </main>
</body>
</html>`;

const negOriginScrollerFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Negative Origin Scroller Fixture</title>
<style>
  * { box-sizing: border-box; }
  html, body { margin: 0; padding: 0; width: 100%; height: 100vh; overflow: hidden; }
  #shifted { position: relative; top: -100px; left: -40px; width: 1480px; height: 900px; overflow: auto; }
  .inner { width: 2200px; height: 2400px; position: relative; }
  #target-item { position: absolute; left: 200px; top: 300px; width: 400px; height: 250px; background: #dcfce7; }
</style>
</head>
<body>
  <div id="shifted">
    <div class="inner">
      <div id="target-item">Shifted Target</div>
    </div>
  </div>
</body>
</html>`;

const windowTallFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Window Tall Element Fixture</title>
<style>
  html, body { margin: 0; padding: 0; }
  #hero-tall { width: 1440px; height: 1600px; background: #f8fafc; }
</style>
</head>
<body>
  <main id="hero-tall">Tall Main Starting At Zero</main>
</body>
</html>`;

const strictCspFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Strict CSP Fixture</title>
</head>
<body>
  <aside id="csp-sidebar">Sidebar</aside>
  <main id="csp-main">Main Content</main>
</body>
</html>`;

const webglFixture = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Canvas Modes Fixture</title>
<style>
  canvas { display: block; width: 200px; height: 100px; }
</style>
</head>
<body>
  <canvas id="c-webgl" width="200" height="100"></canvas>
  <canvas id="c-webgl2" width="200" height="100"></canvas>
  <canvas id="c-offscreen" width="200" height="100"></canvas>
  <canvas id="c-2d-opts" width="200" height="100"></canvas>
  <canvas id="c-tainted" width="200" height="100"></canvas>
  <canvas id="c-clean-empty" width="200" height="100"></canvas>
</body>
</html>`;

let page, server, crossOriginServer;

test.before(async () => {
  server = await serve({
    '/': spaFixture,
    '/body-scroll': bodyScrollFixture,
    '/partial-scroller': partialScrollerFixture,
    '/neg-origin': negOriginScrollerFixture,
    '/window-tall': windowTallFixture,
    '/strict-csp': {
      body: strictCspFixture,
      headers: { 'content-security-policy': "default-src 'self'; style-src 'none'" },
    },
    '/webgl': webglFixture,
  });
  crossOriginServer = await serve({
    '/tile.svg': {
      type: 'image/svg+xml',
      body: '<svg xmlns="http://www.w3.org/2000/svg" width="100" height="40"><rect width="100" height="40" fill="#16a34a"/></svg>',
    },
  });
  page = await openPage({ width: 1440, height: 900 });
});

test.after(async () => {
  await page?.close();
  await server?.close();
  await crossOriginServer?.close();
});

test('100vh SPA shell: pageSize auto-detects primary inner scroller, scrollCaptureTarget scrolls it, hideFixed hides sticky + overlapping fixed only', async () => {
  await page.goto(server.origin + '/');
  // Plain pageSize() without autoScroller stays backward compatible (window).
  const plain = await page.agent('pageSize');
  assert.equal(plain.scroller, 'window');
  assert.equal(plain.clipX, 0);
  assert.equal(plain.clipY, 0);
  assert.equal(plain.clipWidth, 1440);
  assert.equal(plain.clipHeight, 900);

  // autoScroller detects main#dashboard (ignoring 240px sidebar < 35% width and 320px aux widget).
  const auto = await page.agent('pageSize', null, true);
  assert.equal(auto.scroller, 'element');
  assert.equal(auto.clipX, 240);
  assert.equal(auto.clipY, 60);
  assert.equal(auto.clipWidth, 1200);
  assert.equal(auto.clipHeight, 840);
  assert.ok(auto.height > 2500, `expected full inner scrollHeight > 2500, got ${auto.height}`);
  assert.equal(auto.viewportWidth, 1440);
  assert.equal(auto.viewportHeight, 900);

  // scrollCaptureTarget scrolls #dashboard (not window) and reports clamped scroll position.
  const s1 = await page.agent('scrollCaptureTarget', 0, 900);
  assert.equal(s1.y, 900);
  assert.equal(await page.evaluate('window.scrollY'), 0, 'window must not scroll');
  assert.equal(await page.evaluate('document.getElementById("dashboard").scrollTop'), 900);

  // hideFixed hides sticky subnav inside #dashboard AND fixed widget overlapping #dashboard,
  // while leaving fixed widget outside #dashboard untouched (and never hiding #dashboard itself).
  const hidCount = await page.agent('hideFixed');
  assert.equal(hidCount, 2);
  const vis = await page.evaluate(`({
    subnav: getComputedStyle(document.getElementById('subnav')).visibility,
    overDash: getComputedStyle(document.getElementById('float-over-dash')).visibility,
    overSide: getComputedStyle(document.getElementById('float-over-side')).visibility,
    dash: getComputedStyle(document.getElementById('dashboard')).visibility,
  })`);
  assert.deepEqual(vis, { subnav: 'hidden', overDash: 'hidden', overSide: 'visible', dash: 'visible' });

  assert.equal(await page.agent('restoreFixed'), 2);
  assert.equal(await page.evaluate('getComputedStyle(document.getElementById("subnav")).visibility'), 'visible');

  // Reset scroller back to top and clear binding.
  const back = await page.agent('scrollCaptureTarget', 0, 0);
  assert.equal(back.y, 0);
  assert.equal(await page.agent('resetCaptureScroller'), true);
});

test('explicit scrollSelector targets a specific inner container and validates errors', async () => {
  await page.goto(server.origin + '/');
  const aux = await page.agent('pageSize', '#aux-scroller');
  assert.equal(aux.scroller, 'element');
  assert.ok(aux.height >= 900, `aux scrollHeight=${aux.height}`);
  assert.ok(aux.clipWidth > 280 && aux.clipWidth <= 320, `aux clipWidth=${aux.clipWidth}`);
  assert.ok(aux.clipHeight > 160 && aux.clipHeight <= 200, `aux clipHeight=${aux.clipHeight}`);

  const moved = await page.agent('scrollCaptureTarget', 0, 300);
  assert.equal(moved.y, 300);
  assert.equal(await page.evaluate('document.getElementById("aux-scroller").scrollTop'), 300);

  await assert.rejects(page.agent('pageSize', '[['), /不是合法的 CSS 选择器/);
  await assert.rejects(page.agent('pageSize', '#does-not-exist'), /找不到 scrollSelector 对应的滚动容器/);
  await page.agent('resetCaptureScroller');
});

test('selectorBox measures a tall card inside an inner scroll container in full content space without clipping or scrolling', async () => {
  await page.goto(server.origin + '/');
  // Pre-scroll #dashboard to verify coordinates stay invariant in scroller content space.
  await page.evaluate('document.getElementById("dashboard").scrollTop = 450');
  const box = await page.agent('selectorBox', '#tall-card');
  assert.equal(box.scroller, 'element');
  assert.equal(box.matches, 1);
  assert.equal(box.clipX, 240);
  assert.equal(box.clipY, 60);
  assert.equal(box.clipWidth, 1200);
  assert.equal(box.clipHeight, 840);
  assert.equal(box.height, 1100, 'full tall-card height preserved beyond 840px scrollport');
  assert.ok(box.width >= 1140 && box.width <= 1180, `card width=${box.width}`);
  assert.equal(box.scrollY, 450, 'reports current scroller scrollY without mutating it');
  assert.equal(await page.evaluate('document.getElementById("dashboard").scrollTop'), 450);

  // Content coordinate y should stay identical when scrolled back to 0.
  await page.evaluate('document.getElementById("dashboard").scrollTop = 0');
  const boxAtTop = await page.agent('selectorBox', '#tall-card');
  assert.equal(boxAtTop.y, box.y);
  assert.equal(boxAtTop.x, box.x);
  assert.equal(boxAtTop.height, 1100);

  // Explicit scrollSelector mismatch fails clearly.
  await assert.rejects(page.agent('selectorBox', '#tall-card', '#aux-scroller'), /不在 scrollSelector/);
  // Explicit scrollSelector matching target element itself captures its full scrollable content.
  const wholeAux = await page.agent('selectorBox', '#aux-scroller', '#aux-scroller');
  assert.equal(wholeAux.scroller, 'element');
  assert.equal(wholeAux.x, 0);
  assert.equal(wholeAux.y, 0);
  assert.ok(wholeAux.height >= 900, `wholeAux.height=${wholeAux.height}`);
});

test('hideSelectors collapses sidebar so main content expands to full 1440px width', async () => {
  await page.goto(server.origin + '/');
  const before = await page.agent('pageSize', null, true);
  assert.equal(before.clipX, 240);
  assert.equal(before.clipWidth, 1200);

  let resized = false;
  await page.evaluate('window.__gotResize = false; window.addEventListener("resize", () => { window.__gotResize = true; });');
  const count = await page.agent('hideSelectors', ['aside.sidebar', '#float-over-side']);
  assert.equal(count, 2);
  resized = await page.evaluate('window.__gotResize');
  assert.equal(resized, true);

  const after = await page.agent('pageSize', null, true);
  assert.equal(after.clipX, 0);
  assert.equal(after.clipWidth, 1440);
  assert.equal(await page.evaluate('getComputedStyle(document.querySelector("aside.sidebar")).display'), 'none');
  assert.ok(await page.evaluate('!!document.getElementById("__loom_hide_selectors")'));

  await assert.rejects(page.agent('hideSelectors', ['[[']), /不是合法的 CSS 选择器/);
});

test('settleState tracks target readiness and distinguishes empty vs painted and cross-origin tainted canvases safely', async () => {
  await page.goto(server.origin + '/');
  const s0 = await page.agent('settleState', '#tall-card');
  assert.equal(s0.targetReady, true);
  assert.equal(s0.canvasCount, 2);
  assert.equal(s0.nonEmptyCanvasCount, 0, 'fresh transparent canvases are empty');

  const missing = await page.agent('settleState', '#lazy-widget');
  assert.equal(missing.targetReady, false);

  // Paint onto chart-a (simulating ECharts rendering its first frame).
  await page.evaluate(`(() => {
    const ctx = document.getElementById('chart-a').getContext('2d');
    ctx.fillStyle = '#2563eb';
    ctx.fillRect(10, 10, 380, 140);
  })()`);
  const s1 = await page.agent('settleState', '#tall-card');
  assert.equal(s1.canvasCount, 2);
  assert.equal(s1.nonEmptyCanvasCount, 1);

  // Real cross-origin canvas tainting: draw an image from a different loopback origin
  // without CORS headers so Blink's origin-clean flag flips false across all worlds.
  await page.evaluate(`new Promise((resolve, reject) => {
    const img = new Image();
    img.onload = () => {
      const ctx = document.getElementById('chart-b').getContext('2d');
      ctx.drawImage(img, 0, 0);
      resolve();
    };
    img.onerror = () => reject(new Error('cross-origin image failed to load'));
    img.src = ${JSON.stringify(crossOriginServer.origin + '/tile.svg')};
  })`);
  const taintCheck = await page.evaluate(`(() => {
    try { document.getElementById('chart-b').getContext('2d').getImageData(0, 0, 1, 1); return 'clean'; }
    catch (e) { return e.name; }
  })()`);
  assert.equal(taintCheck, 'SecurityError', 'chart-b must be genuinely cross-origin tainted');
  const s2 = await page.agent('settleState', '#tall-card');
  assert.equal(s2.canvasCount, 2);
  assert.equal(s2.nonEmptyCanvasCount, 2);
});

test('Q06: hideSelectors blocks CSS rule breakout, @import, unclosed tokens, preserves existing style, and works under strict CSP', async () => {
  await page.goto(server.origin + '/');
  // Install a valid hide rule first to verify failed calls leave it intact.
  assert.equal(await page.agent('hideSelectors', ['#float-over-side']), 1);
  const bodyColorBefore = await page.evaluate('getComputedStyle(document.body).color');

  // Two-selector comment breakout payload that used to bypass querySelectorAll().
  const payloads = [
    ['a/*', 'a[x="*/{}body{color:rgb(1,2,3)!important}/*"]'],
    ['@import url(http://127.0.0.1:8080/leak)'],
    ['body { color: rgb(1, 2, 3) !important; }'],
    ['a } body { background: url(http://127.0.0.1:8080/leak) }'],
    ['a; body { color: red }'],
    ['a[x="foo'],
    ['a[x'],
    ['a\\'],
  ];
  for (const payload of payloads) {
    await assert.rejects(page.agent('hideSelectors', payload), /不是合法的 CSS 选择器/, `must reject ${JSON.stringify(payload)}`);
  }

  // Body color untouched and prior valid __loom_hide_selectors style still active.
  assert.equal(await page.evaluate('getComputedStyle(document.body).color'), bodyColorBefore);
  assert.equal(await page.evaluate('getComputedStyle(document.getElementById("float-over-side")).display'), 'none');

  // Strict CSP page (`style-src 'none'`): inline fallback hides matched elements without throwing.
  await page.goto(server.origin + '/strict-csp');
  const hiddenCount = await page.agent('hideSelectors', ['#csp-sidebar']);
  assert.equal(hiddenCount, 1);
  assert.equal(await page.evaluate('getComputedStyle(document.getElementById("csp-sidebar")).display'), 'none');
  assert.notEqual(await page.evaluate('getComputedStyle(document.getElementById("csp-main")).display'), 'none');
});

test('Q07: settleState never locks uninitialized canvases to 2D and isolates cross-origin taint per canvas', async () => {
  await page.goto(server.origin + '/webgl');
  // Skipping canvas scan during hydration returns zero counts without touching canvases.
  const noCanvas = await page.agent('settleState', '#c-webgl', false);
  assert.equal(noCanvas.targetReady, true);
  assert.equal(noCanvas.canvasCount, 0);
  assert.equal(noCanvas.nonEmptyCanvasCount, 0);

  // Full settleState runs isCanvasNonEmpty via detached scratch canvas.
  const initial = await page.agent('settleState', '#c-webgl', true);
  assert.equal(initial.canvasCount, 6);
  assert.equal(initial.nonEmptyCanvasCount, 0);

  // Subsequent page-world context acquisitions must all succeed with requested types/attributes.
  const caps = await page.evaluate(`(() => {
    const gl = document.getElementById('c-webgl').getContext('webgl');
    const gl2 = document.getElementById('c-webgl2').getContext('webgl2');
    let offscreenOk = false;
    try {
      const off = document.getElementById('c-offscreen').transferControlToOffscreen();
      offscreenOk = !!off;
    } catch {}
    const ctx2d = document.getElementById('c-2d-opts').getContext('2d', { alpha: false });
    const attrs = ctx2d && typeof ctx2d.getContextAttributes === 'function' ? ctx2d.getContextAttributes() : null;
    return {
      hasWebGL: !!(gl || gl2),
      offscreenOk,
      ctx2dAlphaFalse: !!(ctx2d && (!attrs || attrs.alpha === false)),
    };
  })()`);
  assert.equal(caps.offscreenOk, true, 'transferControlToOffscreen must not throw InvalidStateError');
  assert.equal(caps.ctx2dAlphaFalse, true, '2D context options must not be pre-locked');
  // In headless Chromium without GPU, webgl may or may not have a driver, so verify specifically
  // that c-webgl was NOT locked to 2d (if webgl failed only due to headless driver, getContext('2d')
  // would still be unlocked; if SwiftShader is enabled, hasWebGL is true).
  const webglCheck = await page.evaluate(`(() => {
    const fresh = document.createElement('canvas');
    const baseline = !!fresh.getContext('webgl');
    const afterSettle = !!document.getElementById('c-webgl').getContext('webgl');
    return { baseline, afterSettle };
  })()`);
  assert.equal(webglCheck.afterSettle, webglCheck.baseline, 'c-webgl must match a fresh canvas WebGL availability');

  // Taint c-tainted with cross-origin image while leaving c-clean-empty blank.
  await page.evaluate(`new Promise((resolve, reject) => {
    const img = new Image();
    img.onload = () => {
      const ctx = document.getElementById('c-tainted').getContext('2d');
      ctx.drawImage(img, 0, 0);
      resolve();
    };
    img.onerror = () => reject(new Error('cross-origin image failed to load'));
    img.src = ${JSON.stringify(crossOriginServer.origin + '/tile.svg')};
  })`);
  // Draw nothing on c-clean-empty; only c-tainted (and c-2d-opts with alpha:false opaque black) are non-empty.
  const afterTaint = await page.agent('settleState', '#c-tainted', true);
  assert.equal(afterTaint.canvasCount, 6);
  // c-clean-empty must remain detected as empty (not tainted by c-tainted's scratch canvas).
  const cleanEmptyStillEmpty = await page.evaluate(`(() => {
    const c = document.getElementById('c-clean-empty');
    const s = document.createElement('canvas');
    s.width = 16; s.height = 16;
    const ctx = s.getContext('2d');
    ctx.drawImage(c, 0, 0, 16, 16);
    return ctx.getImageData(0, 0, 16, 16).data.every((v) => v === 0);
  })()`);
  assert.equal(cleanEmptyStillEmpty, true);
  assert.ok(afterTaint.nonEmptyCanvasCount < afterTaint.canvasCount,
    `tainted canvas must not make empty canvases look non-empty (got ${afterTaint.nonEmptyCanvasCount}/${afterTaint.canvasCount})`);
});

test('Q08: pageBox / selectorBox on window-scrolled tall element reports actual post-scrollIntoView scrollX/scrollY', async () => {
  await page.goto(server.origin + '/window-tall');
  assert.equal(await page.evaluate('window.scrollY'), 0);
  const b = await page.agent('selectorBox', '#hero-tall');
  const actualScroll = await page.evaluate('({ x: window.scrollX, y: window.scrollY })');
  assert.equal(b.scroller, 'window');
  assert.equal(b.x, 0);
  assert.equal(b.y, 0);
  assert.equal(b.height, 1600);
  assert.equal(b.scrollX, actualScroll.x);
  assert.equal(b.scrollY, actualScroll.y);
  assert.ok(b.scrollY > 0, `expected scrollIntoView to move window.scrollY > 0, got ${b.scrollY}`);
});

test('Q10: body-scrolling SPA (html overflow:hidden, body overflow-y:auto) is auto-detected as element scroller', async () => {
  await page.goto(server.origin + '/body-scroll');
  const metrics = await page.agent('pageSize', null, true);
  assert.equal(metrics.scroller, 'element');
  assert.ok(metrics.height >= 2800, `expected body scrollHeight >= 2800, got ${metrics.height}`);
  assert.equal(metrics.originX, 0);
  assert.equal(metrics.originY, 0);
  assert.equal(metrics.clipWidth, metrics.clientWidth);
  assert.equal(metrics.clipHeight, metrics.clientHeight);

  const moved = await page.agent('scrollCaptureTarget', 0, 1000);
  assert.equal(moved.y, 1000);
  assert.equal(await page.evaluate('document.body.scrollTop'), 1000);
  await page.agent('resetCaptureScroller');
});

test('Q11 & Q14: partially outside-viewport scrollports report originX/originY/clientWidth/clientHeight and clean failure leaves no stale captureScroller', async () => {
  // Case 1: 60px header + 100vh main -> clientHeight (900) > clipHeight (840).
  await page.goto(server.origin + '/partial-scroller');
  const m1 = await page.agent('pageSize', null, true);
  assert.equal(m1.scroller, 'element');
  assert.equal(m1.originX, 0);
  assert.equal(m1.originY, 60);
  assert.equal(m1.clipY, 60);
  assert.equal(m1.clientHeight, 900);
  assert.equal(m1.clipHeight, 840);
  assert.equal(m1.windowScrollX, 0);
  assert.equal(m1.windowScrollY, 0);

  // Q14: hidden zero-size element inside inner scroller throws not_visible without binding captureScroller.
  await page.agent('resetCaptureScroller');
  await assert.rejects(page.agent('selectorBox', '#zero-el', '#fullvh'), /不可见/);
  // captureScroller must still be null: scrollCaptureTarget scrolls window (0), NOT #fullvh.
  await page.agent('scrollCaptureTarget', 0, 300);
  assert.equal(await page.evaluate('document.getElementById("fullvh").scrollTop'), 0);

  // Case 2: negative origin (-40, -100) clamped to clipX=0, clipY=0 while preserving signed originX/originY.
  await page.goto(server.origin + '/neg-origin');
  const m2 = await page.agent('pageSize', '#shifted');
  assert.equal(m2.scroller, 'element');
  assert.equal(m2.originX, -40);
  assert.equal(m2.originY, -100);
  assert.equal(m2.clipX, 0);
  assert.equal(m2.clipY, 0);
  assert.equal(m2.clipHeight, 800);
  assert.equal(m2.clientHeight, 900);

  const box2 = await page.agent('selectorBox', '#target-item', '#shifted');
  assert.equal(box2.scroller, 'element');
  assert.equal(box2.originX, -40);
  assert.equal(box2.originY, -100);
  assert.equal(box2.clientHeight, 900);
  assert.equal(box2.clipX, 0);
  assert.equal(box2.clipY, 0);
  assert.equal(box2.x, 200);
  assert.equal(box2.y, 300);
  await page.agent('resetCaptureScroller');
});

test('Q15: boxes(limit) scopes refs to active captureScroller and its visible scrollport', async () => {
  await page.goto(server.origin + '/');
  // Add interactive buttons in topbar, sidebar, visible top-panel, and off-scrollport bottom-panel.
  await page.evaluate(`(() => {
    const mk = (id, label, parent) => {
      const btn = document.createElement('button');
      btn.id = id;
      btn.textContent = label;
      parent.appendChild(btn);
    };
    mk('btn-topbar', 'Topbar Action', document.querySelector('header.topbar'));
    mk('btn-sidebar', 'Sidebar Action', document.querySelector('.sidebar-inner'));
    mk('btn-top-dash', 'Dash Top Action', document.getElementById('top-panel'));
    mk('btn-bot-dash', 'Dash Bottom Action', document.getElementById('bottom-panel'));
  })()`);
  const snap = await page.snapshot({ interactive: true });
  const refFor = (label) => {
    const m = snap.text.match(new RegExp(`button "${label}" \\[ref=(e\\d+)\\]`));
    assert.ok(m, `missing ref for ${label} in snapshot:\n${snap.text}`);
    return m[1];
  };
  const topbarRef = refFor('Topbar Action');
  const sidebarRef = refFor('Sidebar Action');
  const dashTopRef = refFor('Dash Top Action');
  const dashBotRef = refFor('Dash Bottom Action');

  // Bind captureScroller to #dashboard at scrollTop = 0.
  const m = await page.agent('pageSize', null, true);
  assert.equal(m.scroller, 'element');
  const topBoxes = await page.agent('boxes', 300);
  const topRefs = new Set(topBoxes.map((b) => b.ref));
  assert.equal(topRefs.has(dashTopRef), true, 'visible ref inside #dashboard must be included');
  assert.equal(topRefs.has(topbarRef), false, 'topbar ref outside #dashboard must be excluded');
  assert.equal(topRefs.has(sidebarRef), false, 'sidebar ref outside #dashboard must be excluded');
  assert.equal(topRefs.has(dashBotRef), false, 'off-scrollport ref inside #dashboard must be excluded');

  // Scroll #dashboard down to bottom-panel -> now dashBotRef appears and dashTopRef disappears.
  await page.agent('scrollCaptureTarget', 0, 2200);
  const botBoxes = await page.agent('boxes', 300);
  const botRefs = new Set(botBoxes.map((b) => b.ref));
  assert.equal(botRefs.has(dashBotRef), true, 'scrolled-into-view ref inside #dashboard must be included');
  assert.equal(botRefs.has(dashTopRef), false, 'scrolled-away ref inside #dashboard must be excluded');
  assert.equal(botRefs.has(topbarRef), false);
  assert.equal(botRefs.has(sidebarRef), false);
  await page.agent('resetCaptureScroller');
});
