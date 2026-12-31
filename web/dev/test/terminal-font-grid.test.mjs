// Real pane, parser, CharSizeService, RenderService and DOM-renderer rounding.
// Font metrics, DOM visibility, frames and transport are controlled; no pixels.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { fontFamilyFor, clampFont, zoomStep, pinchSize, zoomHint } from '../../js/termfont.js';
import { extractText } from '../../js/termexport-model.js';

const noop = () => {};
const bundle = new URL('../../vendor/xterm/xterm.mjs', import.meta.url);
const nativeSource = fs.readFileSync(bundle, 'utf8').replace("from './deferred-reflow.mjs'",
  `from ${JSON.stringify(new URL('./deferred-reflow.mjs', bundle).href)}`);
const { Terminal, CharSizeService, RenderService, DomRenderer, Emitter } = await import('data:text/javascript;base64,'
  + Buffer.from(nativeSource + '\nexport { jt as CharSizeService, Qt as RenderService, Yt as DomRenderer, v as Emitter };\n//# sourceURL=font-grid-native.mjs').toString('base64'));
const fitSource = fs.readFileSync(new URL('../../js/term-fit.js', import.meta.url), 'utf8')
  .replace("'/vendor/xterm/addon-fit.mjs'", JSON.stringify(new URL('../../vendor/xterm/addon-fit.mjs', import.meta.url).href));
const { OverlayScrollbarFitAddon, proposeOverlayDimensions } = await import('data:text/javascript;base64,' + Buffer.from(fitSource + '\n//# sourceURL=font-grid-fit.mjs').toString('base64'));
const source = fs.readFileSync(process.env.TERMINAL_PANE_SOURCE || new URL('../../js/terminals.js', import.meta.url), 'utf8');
const fontSource = source.slice(source.indexOf('// The font size setting `px`'), source.indexOf('export const termPool'))
  .replace(/^export /gm, '');
const parsed = p => new Promise(resolve => p.term.write('', resolve));

async function fixture(t) {
  const app = { settings: { termFont: 14, termFontFamily: '', termLineHeight: 1, termScrollback: 100 } };
  let controller, h, frameID = 0, reads = 0;
  const paint = [], reveal = [], view = [];
  const events = () => new Emitter();
  const dpr = events(), windowChange = events();
  const browser = { dpr: 1, onDprChange: dpr.event, onWindowChange: windowChange.event,
    window: { requestAnimationFrame(fn) { const id = --frameID; h.frames.set(id, fn); return id; }, cancelAnimationFrame: id => h.frames.delete(id) } };
  h = harness({ source, globals: { app, fontFamilyFor, termFontSize: () => controller.terminalFontSize(),
    switchTimings: { pending: () => null, mark: noop, stop: noop, afterGrid: noop, forget: noop },
    bindTerminalIme: noop, WebglAddon: null, ResizeObserver: class {
      constructor(callback) { this.callback = callback; }
      observe(host) { this.target = host; }
      disconnect() { this.target = null; }
    } },
  terminalFactory(p) {
    p.host.offsetWidth = 140; p.host.offsetHeight = 84;
    const term = new Terminal({ cols: 20, rows: 6, allowProposedApi: true,
      fontSize: controller ? controller.terminalFontSize() : app.settings.termFont,
      fontFamily: fontFamilyFor(app.settings.termFontFamily), lineHeight: app.settings.termLineHeight, scrollback: 100 });
    term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
    const core = term._core;
    const span = { style: {}, classList: { add: noop }, setAttribute: noop,
      get offsetWidth() { reads++; return p.host.offsetWidth ? 32 * Number.parseFloat(this.style.fontSize) * (this.style.fontFamily.startsWith('Wide') ? 1 : 0.5) : 0; },
      get offsetHeight() { reads++; return p.host.offsetHeight ? Number.parseFloat(this.style.fontSize) : 0; } };
    const char = core._register(new CharSizeService({ createElement: () => span }, { appendChild: noop }, core.optionsService));
    core._charSizeService = char; core._coreBrowserService = browser;
    char.measure();
    const dimensions = { device: { char: {}, cell: {}, canvas: {} }, css: { cell: {}, canvas: {} } };
    const metrics = Object.assign(Object.create(DomRenderer.prototype), {
      dimensions, _coreBrowserService: browser, _charSizeService: char, _optionsService: core.optionsService,
      _bufferService: core._bufferService, _rowElements: [], _dimensionsStyleElement: {},
      _selectionContainer: { style: {} }, _viewportElement: { style: {} }, _screenElement: { style: {} },
    });
    const update = () => metrics._updateDimensions();
    update();
    const decoration = core._decorationService, colors = events();
    const render = core._register(new RenderService(term.rows, {}, core.optionsService, char, core.coreService,
      decoration, core._bufferService, browser, { onChangeColors: colors.event }));
    const redraw = events();
    render.setRenderer({ dimensions, onRequestRedraw: redraw.event, dispose: noop, clear: noop,
      handleResize: update, handleCharSizeChanged: update, handleDevicePixelRatioChange: update,
      handleSelectionChanged: noop, renderRows() { paint.push({ cols: term.cols, rows: term.rows,
        cursor: [term.buffer.active.cursorX, term.buffer.active.cursorY], text: extractText(term.buffer.active, term.cols) }); } });
    core._renderService = render;
    core._register(term.onResize(({ cols, rows }) => render.handleResize(cols, rows)));
    // Opening is the DOM seam; all font measurement and geometry code is native.
    term.open = host => { core.element = { parentElement: host }; };
    const fit = new OverlayScrollbarFitAddon(); term.loadAddon(fit);
    fit.proposeDimensions = () => proposeOverlayDimensions(term, el => ({ getPropertyValue: key => {
      if (el === p.host) return `${key === 'width' ? p.host.offsetWidth : p.host.offsetHeight}px`;
      return '0px';
    } }));
    return { term, fit };
  } });
  const p = h.pane();
  delete p.syncFont; // Font tests execute the real method, not the geometry fixture's seam.
  let settingsHandler;
  controller = vm.runInNewContext(`let fontZoom = 0;
    const termFontSize = () => clampFont(app.settings.termFont + fontZoom);
    ${fontSource}
    ({setFontSize, zoomTerminals, terminalFontSize});`, {
    app, fontFamilyFor, clampFont, zoomStep, pinchSize, zoomHint,
    viewPanes: () => view, pool: { panes: new Map([['pane', p]]) }, panes: new Map(),
    bus: { on: (_event, fn) => { settingsHandler = fn; } },
    optionIsMeta: () => p.term.options.macOptionIsMeta, minContrast: () => p.term.options.minimumContrastRatio,
    screenReader: () => p.term.options.screenReaderMode, paneCloseTitle: () => '', PANE_CLOSE_SEL: '.unused',
    document: { querySelectorAll: () => [] }, resizeGate: h.gate, focusedPane: () => null,
  });
  p.opened = false; p.ensureOpen();
  // These cases assert the legacy local-fit geometry used before output-end
  // capability detection. Active ordered-resize coverage has its own suite.
  h.ready(p, { cols: 20, rows: 6, outputEndSupported: false }); await parsed(p); h.frame(); await parsed(p); h.frame();
  view.push(p);
  p.reattachWebgl = () => reveal.push({ font: p.term.options.fontSize, family: p.term.options.fontFamily,
    height: p.term._core._charSizeService.height, width: p.term._core._charSizeService.width });
  h.wire.length = 0; paint.length = 0;
  t.after(() => { p.dispose(); h.close(); dpr.dispose(); windowChange.dispose(); });
  return { p, h, app, view, paint, reveal, browser, dpr, reads: () => reads,
    settings(patch) { Object.assign(app.settings, patch); settingsHandler(app.settings); controller.setFontSize(app.settings.termFont); },
    controller, async settle() { h.frame(); await parsed(p); h.frame(); await parsed(p); } };
}

test('parked font family, size and line height reach measurement before warm reveal', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, view, app, reveal } = f;
  p.write('abc🙂z'); await parsed(p);
  view.length = 0; p.host.offsetWidth = 0; p.host.offsetHeight = 0; p.host.isConnected = false;
  f.settings({ termFont: 18, termFontFamily: 'Wide', termLineHeight: 1.5 });
  assert.equal(p.term.cols, 20, 'parked output keeps its server grid');
  p.host.isConnected = true; p.host.offsetWidth = 140; p.host.offsetHeight = 84; view.push(p);
  p.ensureOpen();
  assert.deepEqual(reveal.at(-1), { font: 18, family: fontFamilyFor(app.settings.termFontFamily), width: 18, height: 18 }, 'reveal sees current font and measured cells');
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [7, 3]);
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'abc🙂z');
  assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [6, 0]);
  assert.ok(f.paint.some(frame => frame.cols === 7 && frame.rows === 3 && frame.text === 'abc🙂z'));
});

test('hidden size and zoom changes do not strand the old valid measurement', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, reveal } = f;
  p.host.offsetWidth = 0; p.host.offsetHeight = 0;
  f.settings({ termFont: 18 }); f.controller.zoomTerminals(1, null);
  p.host.offsetWidth = 140; p.host.offsetHeight = 84;
  p.ensureOpen();
  assert.deepEqual(reveal.at(-1), { font: 19, family: fontFamilyFor(''), width: 9.5, height: 19 }, 'visible measurement follows the final zoom');
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [14, 4]);
});

test('DPR cell rounding refits the grid when CSS host dimensions stay constant', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, browser, dpr } = f;
  p.write('abc🙂z'); await parsed(p);
  browser.dpr = 1.25; dpr.fire(1.25);
  await f.settle();
  assert.deepEqual([p.host.offsetWidth, p.host.offsetHeight], [140, 84]);
  assert.deepEqual([p.term.cols, p.term.rows], [20, 5], 'updated device-cell rounding determines the grid');
  assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [6, 0]);
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'abc🙂z');
  browser.dpr = 2; dpr.fire(2); await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [20, 6], 'moving back restores the available row');
});

test('visible font changes keep output and input behind the existing geometry fence', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  p.write('abc🙂z');
  f.settings({ termFont: 20, termFontFamily: 'Wide', termLineHeight: 1.2 });
  const input = p.sendNow(new TextEncoder().encode('K'));
  assert.deepEqual(h.inputs(), []);
  await parsed(p); assert.equal(await input, true);
  assert.deepEqual(h.wire.map(item => item.kind), ['resize', 'ws-input']);
  assert.deepEqual(h.inputs()[0].grid, [7, 3]);
  assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [6, 0]);
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'abc🙂z');
});

test('unchanged warm reveal adds no measurement or parser fit', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  await f.settle(); h.wire.length = 0;
  const reads = f.reads(), version = p.writeVersion;
  p.ensureOpen(); await f.settle();
  assert.equal(f.reads(), reads);
  assert.equal(p.writeVersion, version);
  assert.equal(h.wire.length, 0);
});

test('a released pane applies the latest font before its replacement renderer opens', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  const previous = p.term, observer = p.ro;
  assert.ok(p.fit._terminal === previous && p.inputGeometry().term === previous);
  assert.ok(observer.target === p.host);
  p.release();
  assert.ok(!p.fit && !p.geometry?.term, 'eviction releases both references to the disposed renderer');
  assert.ok(!p.ro && !observer.target, 'the host observer must not retain the old renderer through its callback');
  f.settings({ termFont: 18, termFontFamily: 'Wide', termLineHeight: 1.5 });
  p.ensureOpen();
  assert.notEqual(p.term, previous);
  assert.ok(p.fit._terminal === p.term && p.inputGeometry().term === p.term);
  assert.ok(p.ro !== observer && p.ro.target === p.host);
  assert.equal(p.term.options.fontSize, 18);
  assert.equal(p.term.options.fontFamily, fontFamilyFor('Wide'));
  assert.deepEqual([p.term._core._charSizeService.width, p.term._core._charSizeService.height], [18, 18]);
  h.ready(p, { cols: 20, rows: 6, outputEndSupported: false }); await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [7, 3]);
});


test('an evicted pane can stay in the pool without retaining xterm or its core', { skip: typeof globalThis.gc !== 'function' }, async t => {
  const { p, h } = await fixture(t);
  p.term.write('scrollback\r\n'.repeat(150));
  await parsed(p); h.frame();
  assert.ok(p.term.buffer.normal.length > p.term.rows);
  // A listener can keep the core alive even after the wrapper is collected.
  const term = new WeakRef(p.term), core = new WeakRef(p.term._core);
  p.release();
  for (let i = 0; i < 8; i++) {
    await new Promise(setImmediate);
    globalThis.gc();
    if (!term.deref() && !core.deref()) return;
  }
  assert.fail('evicted terminal or its scrollback still reachable');
});

test('visible zoom then hidden reset must refresh the restored font cache', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  p.write('abc🙂z'); await parsed(p);
  f.controller.zoomTerminals(1, null); await f.settle();
  assert.equal(p.term.options.fontSize, 15);
  assert.deepEqual([p.term._core._charSizeService.width, p.term._core._charSizeService.height], [7.5, 15]);
  p.host.offsetWidth = 0; p.host.offsetHeight = 0;
  p.term._core._renderService._handleIntersectionChange({ isIntersecting: false });
  f.controller.zoomTerminals(0, null);
  assert.equal(p.term.options.fontSize, 14);
  p.host.offsetWidth = 140; p.host.offsetHeight = 84;
  p.term._core._renderService._handleIntersectionChange({ isIntersecting: true });
  const reads = f.reads();
  p.ensureOpen(); p.refit(); await f.settle();
  const sent = p.sendNow(new TextEncoder().encode('K'));
  await parsed(p); assert.equal(await sent, true);
  const observed = {
    font: p.term.options.fontSize,
    char: [p.term._core._charSizeService.width, p.term._core._charSizeService.height],
    grid: [p.term.cols, p.term.rows], inputGrid: h.inputs().at(-1).grid,
    readDelta: f.reads() - reads, text: extractText(p.term.buffer.active, p.term.cols),
    cursor: [p.term.buffer.active.cursorX, p.term.buffer.active.cursorY],
  };
  console.log('restored font state', JSON.stringify(observed));
  assert.deepEqual(observed.char, [7, 14], 'restored 14px font must replace the valid 15px cache');
  assert.deepEqual(observed.grid, [20, 6]);
  assert.deepEqual(observed.inputGrid, [20, 6]);
});

test('DPR subscription is singular and disposed across release and revive', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h, browser, dpr } = f;
  const listeners = dpr._size;
  assert.equal(listeners, 2, 'native RenderService plus pane refit');
  for (let i = 0; i < 3; i++) { p.openTerm(); p.ensureOpen(); }
  assert.equal(dpr._size, listeners);
  let refits = 0;
  const refit = p.refit;
  p.refit = function () { refits++; return refit.call(this); };
  browser.dpr = 1.25; dpr.fire(1.25); await f.settle();
  assert.equal(refits, 1);
  assert.deepEqual([p.term.cols, p.term.rows], [20, 5]);
  const previous = p.term;
  p.release();
  assert.equal(dpr._size, 0);
  browser.dpr = 2; dpr.fire(2);
  assert.equal(refits, 1, 'released core no longer invokes the pane');
  p.ensureOpen();
  assert.notEqual(p.term, previous);
  assert.equal(dpr._size, listeners);
  h.ready(p, { cols: 20, rows: 6, outputEndSupported: false }); await f.settle();
  refits = 0; browser.dpr = 1.25; dpr.fire(1.25); await f.settle();
  assert.equal(refits, 1);
  assert.deepEqual([p.term.cols, p.term.rows], [20, 5]);
  p.dispose();
  assert.equal(dpr._size, 0);
  refits = 0; browser.dpr = 2; dpr.fire(2);
  assert.equal(refits, 0);
});

test('DPR resize waits for parsed output before sending user input', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h, browser, dpr } = f;
  p.write('abc🙂z');
  browser.dpr = 1.25; dpr.fire(1.25);
  const sent = p.sendNow(new TextEncoder().encode('K'));
  assert.equal(h.inputs().length, 0);
  await parsed(p); assert.equal(await sent, true);
  assert.deepEqual(h.wire.map(x => x.kind), ['resize', 'ws-input']);
  assert.deepEqual(h.inputs()[0].grid, [20, 5]);
  assert.equal(extractText(p.term.buffer.active, p.term.cols), 'abc🙂z');
  assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [6, 0]);
});

test('one hidden refresh is followed by zero extra warm measurements', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  p.host.offsetWidth = 0; p.host.offsetHeight = 0;
  f.settings({ termFont: 20, termFontFamily: 'Wide', termLineHeight: 1.2 });
  p.host.offsetWidth = 140; p.host.offsetHeight = 84;
  const reads = f.reads();
  p.ensureOpen();
  assert.equal(f.reads() - reads, 2, 'one DOM measurement reads width and height');
  await f.settle();
  const settledReads = f.reads(), version = p.writeVersion;
  h.wire.length = 0;
  for (let i = 0; i < 3; i++) { p.ensureOpen(); await f.settle(); }
  assert.equal(f.reads(), settledReads);
  assert.equal(p.writeVersion, version);
  assert.equal(h.wire.length, 0);
});

test('font settings roundtrip refreshes both size and family caches', { timeout: 5000 }, async t => {
  for (const [name, next, restored] of [
    ['size', { termFont: 15 }, { termFont: 14 }],
    ['family', { termFontFamily: 'Wide' }, { termFontFamily: '' }],
  ]) await t.test(name, async t => {
    const f = await fixture(t), { p, h } = f;
    p.write('abc🙂z'); await parsed(p);
    f.settings(next); await f.settle();
    p.host.offsetWidth = 0; p.host.offsetHeight = 0;
    p.term._core._renderService._handleIntersectionChange({ isIntersecting: false });
    f.settings(restored);
    p.host.offsetWidth = 140; p.host.offsetHeight = 84;
    p.term._core._renderService._handleIntersectionChange({ isIntersecting: true });
    p.ensureOpen(); p.refit(); await f.settle();
    const sent = p.sendNow(new TextEncoder().encode('K'));
    await parsed(p); assert.equal(await sent, true);
    assert.deepEqual([p.term._core._charSizeService.width, p.term._core._charSizeService.height], [7, 14]);
    assert.deepEqual([p.term.cols, p.term.rows], [20, 6]);
    assert.deepEqual(h.inputs().at(-1).grid, [20, 6]);
    assert.equal(extractText(p.term.buffer.active, p.term.cols), 'abc🙂z');
    assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [6, 0]);
  });
});

test('visible font writes with unchanged cell dimensions keep warm measurement ready', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  f.settings({ termFontFamily: 'SameWidth' }); await f.settle();
  const reads = f.reads(), version = p.writeVersion;
  let refits = 0;
  const refit = p.refit;
  p.refit = function () { refits++; return refit.call(this); };
  h.wire.length = 0;
  for (let i = 0; i < 3; i++) { p.ensureOpen(); await f.settle(); }
  assert.equal(f.reads(), reads);
  assert.equal(refits, 0);
  assert.equal(p.writeVersion, version);
  assert.equal(h.wire.length, 0);
});

test('zero-height reveal retains a pending font measurement until layout returns', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p } = f;
  p.host.offsetHeight = 0;
  p.term._core._renderService._handleIntersectionChange({ isIntersecting: false });
  f.settings({ termFont: 16 });
  p.ensureOpen();
  assert.deepEqual([p.term._core._charSizeService.width, p.term._core._charSizeService.height], [7, 14]);
  p.host.offsetHeight = 84;
  p.term._core._renderService._handleIntersectionChange({ isIntersecting: true });
  p.ensureOpen(); await f.settle();
  assert.deepEqual([p.term._core._charSizeService.width, p.term._core._charSizeService.height], [8, 16]);
  assert.deepEqual([p.term.cols, p.term.rows], [17, 5]);
});

test('UX-40: visible termLineHeight-only change invalidates _gridCache and refits rows', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p } = f;
  assert.deepEqual([p.term.cols, p.term.rows], [20, 6]);
  f.settings({ termLineHeight: 1.5 });
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [20, 4], 'increasing lineHeight shrinks rows from 6 to 4');
  f.settings({ termLineHeight: 1 });
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [20, 6], 'restoring lineHeight restores 6 rows');
});

test('UX-40: hidden termLineHeight change updates rows on reveal without extra CharSizeService reads', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p } = f;
  p.host.offsetWidth = 0; p.host.offsetHeight = 0;
  const readsBefore = f.reads();
  f.settings({ termLineHeight: 1.5 });
  assert.equal(p.fontMeasurementPending, false, 'lineHeight must not mark fontMeasurementPending');
  p.host.offsetWidth = 140; p.host.offsetHeight = 84;
  p.ensureOpen();
  assert.equal(f.reads(), readsBefore, 'hidden lineHeight reveal must not trigger extra syncFont CharSizeService reads');
  p.refit();
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [20, 4]);
});

test('UX-40: unfocused window termLineHeight change refits rows when focus returns', { timeout: 5000 }, async t => {
  const f = await fixture(t), { p, h } = f;
  // Populate _gridCache while focused.
  assert.deepEqual([p.term.cols, p.term.rows], [20, 6]);
  assert.ok(p._gridCache, '_gridCache is populated');
  // Window loses focus; settings sync updates lineHeight while unfocused.
  h.doc.hasFocus = () => false;
  f.settings({ termLineHeight: 1.5 });
  assert.equal(p._gridCache, null, 'option listener clears _gridCache even while unfocused');
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [20, 6], 'unfocused window does not claim PTY resize yet');
  // Window regains focus -> refit recomputes rows without stale _gridCache.
  h.doc.hasFocus = () => true;
  p.refit();
  await f.settle();
  assert.deepEqual([p.term.cols, p.term.rows], [20, 4], 'returning focus refits to 4 rows');
});
