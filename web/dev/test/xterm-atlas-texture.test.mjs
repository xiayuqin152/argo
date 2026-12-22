// Real pinned atlas and GlyphRenderer; no browser, daemon or user terminal.
// The transport records the canvases uploaded to GPU texture slots.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { EventEmitter } from 'node:events';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermPool } from '../../js/termpool.js';

const source = await fs.readFile(new URL('../../vendor/xterm/addon-webgl.mjs', import.meta.url), 'utf8');
const { TextureAtlas, AtlasPage, GlyphRenderer, WebglRenderer, WebglModel, WorkCell, atlasCache, atlasConfig, releaseAtlas, acquireAtlas } = await import('data:text/javascript;base64,' +
  Buffer.from(source + '\nexport {ae as TextureAtlas,ot as AtlasPage,Kt as GlyphRenderer,ui as WebglRenderer,Vt as WebglModel,at as WorkCell,le as atlasCache,On as atlasConfig,Ai as releaseAtlas,Nt as acquireAtlas};').toString('base64'));

function fixture({ bind = true } = {}) {
  const document = { createElement: () => ({ width: 0, height: 0,
    getContext: () => ({ drawImage() {}, clearRect() {} }), remove() {} }) };
  const atlas = Object.create(TextureAtlas.prototype);
  Object.assign(atlas, { _document: document, _pages: [], _activePages: [], _textureSize: 512,
    _layoutVersion: 0, _requestClearModel: false, _cacheMap: { clear() {} }, _cacheMapCombined: { clear() {} },
    _onAddTextureAtlasCanvas: { fire() {} }, _onRemoveTextureAtlasCanvas: { fire() {} } });
  TextureAtlas.maxAtlasPages = 16; TextureAtlas.maxTextureSize = 4096;
  for (let i = 0; i < 16; i++) {
    const page = new AtlasPage(document, 512);
    page.canvas.id = i;
    page.version = i === 4 ? 996 : 1000;
    page._usedPixels = 512 * 512 * (i < 4 ? .99 : .9);
    page.addGlyph({ texturePage: i, size: { x: 10, y: 10 }, sizeClipSpace: { x: 10 / 512, y: 10 / 512 },
      texturePosition: { x: 0, y: 0 }, texturePositionClipSpace: { x: 0, y: 0 } });
    atlas._pages.push(page); atlas._activePages.push(page);
  }
  const uploaded = [], calls = [], gl = {
    useProgram() {}, bindVertexArray() {}, bindBuffer() {}, bufferData() {},
    activeTexture(slot) { this.slot = slot; }, bindTexture() {}, texParameteri() {},
    texImage2D(_target, _level, _format, _format2, _type, canvas) {
      uploaded[this.slot] = canvas; calls.push(this.slot);
    }, generateMipmap() {}, drawElementsInstanced() {}, TEXTURE0: 0,
  };
  const glyph = Object.create(GlyphRenderer.prototype);
  Object.assign(glyph, { _atlasTextures: Array.from({ length: 16 }, () => ({ version: -1, texture: {} })),
    _gl: gl, _terminal: { cols: 1 }, _activeBuffer: 0,
    _vertices: { attributes: new Float32Array(11), attributesBuffers: [new Float32Array(11), new Float32Array(11)] } });
  const render = () => glyph.render({ lineLengths: [1] });
  if (bind) { glyph.setAtlas(atlas); render(); calls.length = 0; }
  return { atlas, glyph, render, uploaded, calls };
}

test('atlas merge uploads a relocated canvas even when its page version matches the old slot', () => {
  const { atlas, glyph, render, uploaded, calls } = fixture();
  const moved = atlas.pages[4], oldCanvas = uploaded[0], oldVersion = glyph._atlasTextures[0].version;
  atlas._createNewPage();
  assert.equal(atlas._layoutVersion, 1);
  assert.equal(atlas.pages[0], moved, 'real merge/delete shifts old page 4 into slot 0');
  assert.equal(moved.version, oldVersion, 'page-local versions collide after the four deletions');
  assert.notEqual(moved.canvas, oldCanvas);
  render();
  assert.ok(calls.includes(0), 'replacement pixels must be uploaded');
  for (let i = 0; i < atlas.pages.length; i++) assert.equal(uploaded[i], atlas.pages[i].canvas);
});

test('stable atlas frames upload nothing; changing one page uploads only that page', () => {
  const { atlas, render, calls } = fixture();
  render(); assert.deepEqual(calls, []);
  atlas.pages[5].version++; render();
  assert.deepEqual(calls, [5]);
  calls.length = 0; render(); assert.deepEqual(calls, []);
});

test('switching to an atlas with the same layout revision still replaces every texture', () => {
  const first = fixture(), second = fixture();
  first.glyph.setAtlas(second.atlas); first.render();
  assert.equal(first.calls.length, second.atlas.pages.length);
  for (let i = 0; i < second.atlas.pages.length; i++) assert.equal(first.uploaded[i], second.atlas.pages[i].canvas);
});

test('repeated atlas binding preserves uploads and still notices a changed page', () => {
  const { atlas, glyph, render, calls } = fixture();
  glyph.setAtlas(atlas); render();
  assert.deepEqual(calls, [], 'same atlas and layout must not invalidate every page');
  atlas.pages[5].version++;
  glyph.setAtlas(atlas); render();
  assert.deepEqual(calls, [5], 'page contents remain independently versioned');
});

test('the shared glyph canvas cannot hold a closed terminal or disconnect a live owner', (t) => {
  const first = { element: {} }, second = { element: {} }, third = { element: {} };
  const canvas = { parentElement: second.element, remove() { this.parentElement = null; } };
  let disposed = 0;
  const atlas = { _tmpCanvas: canvas, dispose() { disposed++; } };
  const entry = { atlas, ownedBy: [first, second, third] };
  atlasCache.push(entry);
  t.after(() => { if (atlasCache.includes(entry)) atlasCache.splice(atlasCache.indexOf(entry), 1); });
  releaseAtlas(first);
  assert.equal(canvas.parentElement, second.element);
  releaseAtlas(second);
  assert.equal(canvas.parentElement, null);
  assert.deepEqual(entry.ownedBy, [third]);
  assert.equal(disposed, 0);
  releaseAtlas(third);
  assert.equal(disposed, 1);
  assert.ok(!atlasCache.includes(entry));
});

test('a terminal changing cell size releases its old atlas canvas', (t) => {
  const term = new Terminal();
  const owner = { element: {} }, peer = { element: {} };
  const options = term._core.optionsService.rawOptions;
  const colors = { foreground: { rgba: 0xffffffff }, background: { rgba: 0x000000ff },
    ansi: Array.from({ length: 256 }, (_, rgba) => ({ rgba })) };
  const entry = (width, ownedBy) => ({
    config: atlasConfig(width, 16, width, 16, options, colors, 1, 4096), ownedBy,
    atlas: { _tmpCanvas: { parentElement: owner.element, remove() { this.parentElement = null; } } },
  });
  const old = entry(8, [owner, peer]), next = entry(9, [peer]);
  atlasCache.push(old, next);
  t.after(() => { atlasCache.splice(atlasCache.indexOf(old), 2); term.dispose(); });
  assert.equal(acquireAtlas(owner, options, colors, 9, 16, 9, 16, 1, 4096), next.atlas);
  assert.equal(old.atlas._tmpCanvas.parentElement, null);
  assert.deepEqual(old.ownedBy, [peer]);
  assert.deepEqual(next.ownedBy, [peer, owner]);
});

test('clearing a shared atlas resets every owner and all page allocation metadata', t => {
  const { atlas } = fixture();
  const owner = () => {
    const term = { rows: 1 }, state = { clears: 0, glyphs: 0, redraws: 0 };
    const renderer = Object.create(WebglRenderer.prototype);
    Object.assign(renderer, { _terminal: term, _charAtlas: atlas,
      _model: { clear() { state.clears++; } },
      _glyphRenderer: { value: { clear() { state.glyphs++; } } },
      _onRequestRedraw: { fire() { state.redraws++; } } });
    term._core = { _renderService: { _renderer: { value: renderer } } };
    return { term, renderer, state };
  };
  const first = owner(), second = owner(), entry = { atlas, ownedBy: [first.term, second.term] };
  atlasCache.push(entry);
  t.after(() => atlasCache.splice(atlasCache.indexOf(entry), 1));
  const pageClears = atlas.pages.map(() => 0);
  atlas.pages.forEach((page, i) => { const clear = page.ctx.clearRect.bind(page.ctx); page.ctx.clearRect = () => { pageClears[i]++; clear(); }; });
  first.renderer.clearTextureAtlas();
  for (const page of atlas.pages) {
    assert.equal(page.glyphs.length, 0, 'cleared glyphs cannot participate in a later merge');
    assert.equal(page._usedPixels, 0, 'an empty page must offer its full area');
  }
  assert.deepEqual([first.state, second.state], [
    { clears: 1, glyphs: 1, redraws: 1 }, { clears: 1, glyphs: 1, redraws: 1 },
  ], 'the peer must rebuild its UVs even if its next render is paused or partial');
  assert.equal(atlas._requestClearModel, true);
  atlas.pages[9].currentRow.x = 99;
  atlas.pages[9].addGlyph({ size: { x: 1, y: 1 } });
  atlas._requestClearModel = false;
  second.renderer.clearTextureAtlas();
  assert.equal(pageClears[9], 2, 'page zero being empty must not skip a dirty later page');
  assert.equal(atlas.pages[9]._usedPixels, 0);
  assert.equal(atlas._requestClearModel, true);
  assert.deepEqual([first.state, second.state], [
    { clears: 2, glyphs: 2, redraws: 2 }, { clears: 2, glyphs: 2, redraws: 2 },
  ]);
});

test('an empty alternate screen rebuilds cleared background and cursor rectangles', async t => {
  const term = new Terminal({ allowProposedApi: true, cols: 12, rows: 4 });
  t.after(() => term.dispose());
  await new Promise(resolve => term.write('\x1b[41mOLD STATUS\x1b[0m\r\n\x1b[?1049h\x1b[?25l', resolve));
  assert.equal(term.buffer.active.type, 'alternate');
  assert.equal(term._core.coreService.isCursorHidden, true);
  const calls = { backgrounds: 0, cursors: 0, glyphs: 0 };
  const renderer = Object.create(WebglRenderer.prototype), model = new WebglModel();
  model.resize(term.cols, term.rows);
  model.rectangleDirty = false; // consume the initial resize before the buffer switch
  const core = term._core;
  Object.assign(renderer, {
    _terminal: term, _core: core, _optionsService: core.optionsService,
    _coreService: core.coreService, _characterJoinerService: { getJoinedCharacters: () => [] },
    _workCell: new WorkCell(), _model: model,
    dimensions: { device: { cell: { width: 1, height: 1 } } },
    _cellColorResolver: { result: { bg: 0, fg: 0, ext: 0 }, resolve() {} },
    _cursorBlinkStateManager: { value: undefined },
    _glyphRenderer: { value: { clear() {}, updateCell() { calls.glyphs++; } } },
    _rectangleRenderer: { value: {
      updateBackgrounds() { calls.backgrounds++; }, updateCursor() { calls.cursors++; },
    } },
  });
  renderer._clearModel(true);
  renderer._updateModel(0, term.rows - 1);
  assert.equal(calls.glyphs, 0, 'the blank alternate cells have no new glyph or color delta');
  assert.deepEqual(calls, { backgrounds: 1, cursors: 1, glyphs: 0 },
    'a model clear is itself a rectangle invalidation, even with a hidden cursor');
  renderer._updateModel(0, term.rows - 1);
  assert.deepEqual(calls, { backgrounds: 1, cursors: 2, glyphs: 0 },
    'a stable blank frame does not rebuild the background again');
});

test('an emptied atlas can merge pages without recovering indices from glyphs', t => {
  const { atlas } = fixture();
  atlas.clearTexture();
  TextureAtlas.maxAtlasPages = 4;
  t.after(() => { TextureAtlas.maxAtlasPages = 16; });
  let created;
  assert.doesNotThrow(() => { created = atlas._createNewPage(); });
  assert.equal(created, atlas.pages.at(-1));
  assert.ok(atlas.pages.length < 16, 'four empty pages merge before the new page is added');
  assert.ok(atlas.pages.some(page => page.canvas.width === 1024), 'the merged page uses the existing 2× layout');
  assert.equal(created.canvas.width, 512);
});

test('same-cell-count grid resizes rebuild row metadata in both directions', () => {
  const model = new WebglModel();
  model.resize(60, 4);
  model.lineLengths.fill(1);
  model.cells.fill(7);
  model.resize(40, 6);
  assert.equal(model.cells.length, 40 * 6 * 4, 'cell storage already has the required size');
  assert.equal(model.lineLengths.length, 6, 'the two new bottom rows must be drawable');
  model.lineLengths.fill(1);
  model.resize(60, 4);
  assert.equal(model.lineLengths.length, 4, 'removed rows must not retain their old glyph counts');
});

test('first binding and a fresh renderer after context restoration upload every page', () => {
  const first = fixture({ bind: false });
  assert.equal(first.glyph._atlas, undefined);
  first.glyph.setAtlas(first.atlas); first.render();
  assert.equal(first.calls.length, first.atlas.pages.length);
  first.calls.length = 0; first.render(); assert.deepEqual(first.calls, []);

  // WebglRenderer._initializeWebGLState creates a new GlyphRenderer on
  // context restoration. Even a previously used atlas needs fresh uploads.
  const restored = fixture({ bind: false });
  restored.glyph.setAtlas(first.atlas); restored.render();
  assert.equal(restored.calls.length, first.atlas.pages.length);
  for (let i = 0; i < first.atlas.pages.length; i++) assert.equal(restored.uploaded[i], first.atlas.pages[i].canvas);
});

test('parked scrollback update preserves an unchanged atlas through the next draw', async t => {
  const f = fixture(), term = new Terminal({ allowProposedApi: true, cols: 80, rows: 24, scrollback: 5000 });
  const bus = new EventEmitter(), pool = new TermPool({ release: () => assert.fail('unexpected pool eviction') });
  pool.add('host-A:parked', { term });
  await new Promise(resolve => term.write('retained output\r\n'.repeat(32), resolve));
  const buffer = term.buffer.active;
  const text = () => Array.from({ length: buffer.length }, (_, n) => buffer.getLine(n).translateToString(true)).join('\n');
  const originalText = text();
  const work = { optionEvents: [], setAtlas: 0, uploads: 0, mipmaps: 0, rgbaBaseBytes: 0,
    parserWrites: 0, parserBytes: 0, bufferResize: 0, fullReflows: 0, terminalDispose: 0 };
  const wrap = (obj, name, note) => {
    const fn = obj[name];
    obj[name] = function (...args) { note(...args); return fn.apply(this, args); };
  };
  wrap(term, 'write', bytes => { work.parserWrites++; work.parserBytes += typeof bytes === 'string' ? Buffer.byteLength(bytes) : bytes.length; });
  wrap(term, 'dispose', () => work.terminalDispose++);
  wrap(term._core._bufferService, 'resize', () => work.bufferResize++);
  for (const b of [term._core._bufferService.buffers.normal, term._core._bufferService.buffers.alt]) {
    wrap(b, '_reflowLarger', () => work.fullReflows++);
    wrap(b, '_reflowSmaller', () => work.fullReflows++);
  }
  wrap(f.glyph, 'setAtlas', () => work.setAtlas++);
  wrap(f.glyph._gl, 'generateMipmap', () => work.mipmaps++);
  wrap(f.glyph._gl, 'texImage2D', (...args) => {
    const canvas = args[5]; work.uploads++; work.rgbaBaseBytes += canvas.width * canvas.height * 4;
  });
  const colors = { foreground: { rgba: 0xffffffff }, background: { rgba: 0x000000ff },
    ansi: Array.from({ length: 256 }, (_, rgba) => ({ rgba })) };
  const options = term._core.optionsService;
  // Exercise the real shared-cache hit and refresh methods with a warm atlas.
  f.atlas._didWarmUp = true;
  const entry = { atlas: f.atlas, ownedBy: [term], config: atlasConfig(8, 16, 8, 16, options.rawOptions, colors, 1, 4096) };
  atlasCache.push(entry);
  const renderer = Object.create(WebglRenderer.prototype);
  Object.assign(renderer, {
    _terminal: term, _optionsService: options, _themeService: { colors },
    _charSizeService: { width: 8, height: 16 }, _coreBrowserService: { dpr: 1 },
    _devicePixelRatio: 1, _deviceMaxTextureSize: 4096,
    dimensions: { device: { char: {}, cell: {}, canvas: {} }, css: { cell: {}, canvas: {} } },
    _charAtlas: f.atlas, _glyphRenderer: { value: f.glyph }, _updateCursorBlink() {},
  });
  renderer._updateDimensions();
  const subscription = options.onOptionChange(key => { work.optionEvents.push(key); renderer._handleOptionsChanged(); });
  t.after(() => { subscription.dispose(); atlasCache.splice(atlasCache.indexOf(entry), 1); term.dispose(); });
  // Same source-slice seam as terminal-scrollback.test.mjs. Empty view leaves
  // this terminal parked in the pool, outside the current workspace/host.
  const panes = await fs.readFile(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const a = panes.indexOf("bus.on('settings', (s) => {"), b = panes.indexOf('\nexport const termPool', a);
  assert.ok(a >= 0 && b > a);
  vm.runInNewContext(panes.slice(a, b), { bus, pool, viewPanes: () => [],
    paneCloseTitle: () => '', PANE_CLOSE_SEL: '', document: { querySelectorAll: () => [] } });
  const versions = f.atlas.pages.map(p => p.version), canvases = f.atlas.pages.map(p => p.canvas), layout = f.atlas._layoutVersion;
  f.render();
  bus.emit('settings', { termScrollback: 5000, notifyDone: false });
  f.render();
  assert.equal(work.uploads, 0);
  assert.equal(work.optionEvents.length, 0);
  bus.emit('settings', { termScrollback: 10000, notifyDone: false });
  assert.equal(term.options.scrollback, 10000, 'the setting takes effect while parked');
  assert.equal(renderer._charAtlas, f.atlas);
  assert.equal(f.glyph._atlas, f.atlas);
  assert.equal(f.atlas._layoutVersion, layout);
  assert.deepEqual(f.atlas.pages.map(p => p.version), versions);
  assert.deepEqual(f.atlas.pages.map(p => p.canvas), canvases);
  assert.equal(term.buffer.active, buffer);
  assert.equal(text(), originalText);
  f.render(); // Next draw, including a first draw after reveal.
  t.diagnostic(JSON.stringify({ scenario: 'parked-scrollback-only', ...work }));
  assert.equal(work.uploads, 0, 'unchanged atlas should not reupload after scrollback-only setting');
  assert.deepEqual(work, { optionEvents: ['scrollback'], setAtlas: 1, uploads: 0, mipmaps: 0, rgbaBaseBytes: 0,
    parserWrites: 0, parserBytes: 0, bufferResize: 1, fullReflows: 0, terminalDispose: 0 });
  f.render(); assert.equal(work.uploads, 0);
});

test('attachWebgl disposes failed addons without leaking _addons and pre-evicts webglPool before loadAddon', async (t) => {
  const panesSrc = await fs.readFile(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const start = panesSrc.indexOf('  attachWebgl() {');
  const end = panesSrc.indexOf('\n  // Shown again without a context:', start);
  assert.ok(start > 0 && end > start, 'attachWebgl/dropWebgl section found');

  const events = [];
  let activeContexts = 0;
  let maxConcurrentContexts = 0;
  let failActivate = false;

  class FakeWebglAddon {
    constructor() { this._disposed = false; }
    onContextLoss(fn) { this._onLost = fn; return { dispose() {} }; }
    activate(term) {
      events.push(`activate:${term._id}`);
      if (failActivate) throw new Error('WebGL2 init failed');
      activeContexts++;
      maxConcurrentContexts = Math.max(maxConcurrentContexts, activeContexts);
      this._active = true;
    }
    dispose() {
      if (this._disposed) return;
      this._disposed = true;
      if (this._active) { this._active = false; activeContexts--; }
      events.push(`dispose:${this._label || 'addon'}`);
    }
  }

  const webglPool = new TermPool({ max: 2, release: (p) => { events.push(`evict:${p.key}`); p.dropWebgl(); } });
  const env = vm.createContext({
    WebglAddon: FakeWebglAddon,
    webglPool,
    poolKey: (key, hostID) => `${hostID}:${key}`,
    inNativeShell: () => false,
    count() {},
    clearTimeout,
  });
  const proto = vm.runInContext(`class P {\n${panesSrc.slice(start, end)}\n}; P.prototype`, env);

  const makePane = (id) => {
    const term = new Terminal({ allowProposedApi: true, cols: 40, rows: 10 });
    term._id = id;
    t.after(() => term.dispose());
    return Object.assign(Object.create(proto), {
      key: `terminal:${id}`,
      hostID: 'host-a',
      opened: true,
      released: false,
      term,
      gl: null,
      webgl: false,
      _webglCleanup: null,
      scheduleWebglRetry() {},
    });
  };

  // 1. Repeated failing attachWebgl must not leak entries into term._addonManager._addons.
  const failing = makePane('fail');
  failActivate = true;
  const beforeAddons = failing.term._addonManager._addons.length;
  for (let i = 0; i < 5; i++) failing.attachWebgl();
  assert.equal(failing.term._addonManager._addons.length, beforeAddons, 'failed WebglAddon is disposed and removed from _addons');
  assert.equal(failing.gl, null);
  assert.equal(failing.webgl, false);
  assert.equal(webglPool.live().length, 0);

  // 2. At webglPool.max = 2, attaching a 3rd pane evicts the LRU pane BEFORE loadAddon/activate runs.
  failActivate = false;
  const p1 = makePane('p1'), p2 = makePane('p2'), p3 = makePane('p3');
  events.length = 0;
  p1._gridCache = { cols: 101, rows: 50 };
  p1.attachWebgl();
  assert.equal(p1._gridCache, null, 'WebGL remeasures the former DOM grid');
  p1._gridCache = { cols: 106, rows: 50 };
  p1.sock = { open: true };
  let refits = 0;
  p1.refit = () => { refits++; };
  p2.attachWebgl();
  assert.equal(activeContexts, 2);
  events.length = 0;
  p3.attachWebgl();
  assert.equal(p1.gl, null, 'oldest pane p1 evicted');
  assert.equal(p1._gridCache, null, 'DOM remeasures the former WebGL grid');
  assert.equal(refits, 1);
  assert.equal(p3.webgl, true);
  assert.equal(maxConcurrentContexts, 2, 'concurrent WebGL contexts never exceed webglPool.max');
  assert.ok(events.indexOf('evict:terminal:p1') >= 0 && events.indexOf('evict:terminal:p1') < events.indexOf('activate:p3'),
    `expected pre-eviction before activate:p3, got ${JSON.stringify(events)}`);
});

test('WebglRenderer constructor cleans up canvases, blink interval and listeners if _initializeWebGLState throws', () => {
  const children = [];
  let peakChildren = 0;
  const screenElement = {
    isConnected: true,
    style: {},
    appendChild(node) { node.parentElement = this; children.push(node); peakChildren = Math.max(peakChildren, children.length); return node; },
    removeChild(node) { const i = children.indexOf(node); if (i >= 0) children.splice(i, 1); node.parentElement = null; return node; },
  };
  let liveCanvasListeners = 0;
  let liveServiceListeners = 0;
  const makeEvent = () => (fn) => {
    liveServiceListeners++;
    let disposed = false;
    return { dispose() { if (!disposed) { disposed = true; liveServiceListeners--; } } };
  };
  const makeCanvas = () => {
    const c = {
      width: 0, height: 0, style: {}, parentElement: null,
      classList: { add() {} },
      remove() { this.parentElement?.removeChild(this); },
      addEventListener() { liveCanvasListeners++; },
      removeEventListener() { liveCanvasListeners--; },
      getContext(kind) {
        if (kind === '2d') return { clearRect() {}, fillRect() {} };
        if (kind === 'webgl2') {
          return {
            MAX_TEXTURE_SIZE: 0x0d33,
            VERTEX_SHADER: 0x8b31,
            FRAGMENT_SHADER: 0x8b30,
            getParameter: () => 4096,
            createProgram: () => ({}),
            createShader: () => { throw new Error('shader-compile-boom'); },
            getShaderInfoLog: () => '',
          };
        }
        return null;
      },
    };
    return c;
  };
  let liveTimers = 0, peakTimers = 0;
  const fakeWindow = {
    setInterval() { liveTimers++; peakTimers = Math.max(peakTimers, liveTimers); return liveTimers; },
    clearInterval() { liveTimers--; },
    setTimeout() { liveTimers++; peakTimers = Math.max(peakTimers, liveTimers); return liveTimers; },
    clearTimeout() { liveTimers--; },
  };
  const colors = {
    foreground: { rgba: 0xffffffff, css: '#fff' },
    background: { rgba: 0x000000ff, css: '#000' },
    cursor: { rgba: 0xffffffff, css: '#fff' },
    ansi: Array.from({ length: 256 }, () => ({ rgba: 0xffffffff, css: '#fff' })),
  };
  const terminal = {
    cols: 80, rows: 24,
    buffer: { active: { cursorY: 0 } },
    options: { fontWeight: 'normal', fontWeightBold: 'bold', fontSize: 14, fontFamily: 'monospace', cursorBlink: true },
    _core: {
      screenElement,
      linkifier: { onShowLinkUnderline: makeEvent(), onHideLinkUnderline: makeEvent() },
    },
  };
  const charSizeService = { width: 8, height: 16 };
  const coreBrowserService = {
    mainDocument: { createElement: () => makeCanvas() },
    dpr: 1,
    window: fakeWindow,
    isFocused: true,
    onWindowChange: makeEvent(),
  };
  const optionsService = {
    rawOptions: { cursorBlink: true, letterSpacing: 0, lineHeight: 1 },
    onOptionChange: makeEvent(),
  };
  const themeService = { colors, onChangeColors: makeEvent() };

  assert.throws(() => new WebglRenderer(
    terminal,
    { getJoinedCharacters: () => [] },
    charSizeService,
    coreBrowserService,
    { isCursorHidden: false, decPrivateModes: { cursorBlink: true } },
    { onDecorationRegistered: makeEvent(), onDecorationRemoved: makeEvent(), decorations: [] },
    optionsService,
    themeService,
    false,
  ), /shader-compile-boom/);
  assert.equal(peakChildren, 2, 'both link-layer and webgl canvases were mounted before failure');
  assert.equal(children.length, 0, 'both link-layer canvas and webgl canvas are removed from screenElement');
  assert.equal(peakTimers, 1, 'cursor blink timer was started before failure');
  assert.equal(liveTimers, 0, 'cursor blink timer is cleared');
  assert.equal(liveCanvasListeners, 0, 'webglcontextlost/restored canvas listeners are removed');
  assert.equal(liveServiceListeners, 0, 'service listeners are disposed');
});
