import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { performanceProfile } from '../../js/performance-model.js';
import { TermPool, termPoolMax, pressureBudget, webglPressureBudget } from '../../js/termpool.js';

const readWeb = (rel) => fs.readFileSync(new URL('../../' + rel, import.meta.url), 'utf8');

test('high performance mode preserves full 128 live terminal pool without UX degradation', () => {
  const high = performanceProfile('high');
  assert.equal(high.termPool.max, 128);
  assert.equal(high.termPool.warning, 128);
  assert.equal(termPoolMax('high'), 128);
  assert.equal(pressureBudget('normal', { mode: 'high' }), 128);
  assert.equal(pressureBudget('warning', { mode: 'high' }), 128);
});

test('addon-webgl caps maxTextureSize to 2048, uses LINEAR without mipmaps, and zeroes deleted/disposed canvases', async () => {
  const source = readWeb('vendor/xterm/addon-webgl.mjs');
  assert.ok(!source.includes('generateMipmap('), 'glyph atlas must not generate unnecessary mipmaps');
  const mod = await import('data:text/javascript;base64,' +
    Buffer.from(source + '\nexport {ae as TextureAtlas,ot as AtlasPage,Kt as GlyphRenderer};').toString('base64'));
  const { TextureAtlas, AtlasPage, GlyphRenderer } = mod;

  TextureAtlas.maxAtlasPages = undefined;
  TextureAtlas.maxTextureSize = undefined;

  const texParams = [];
  let mipmaps = 0;
  const fakeGl = {
    MAX_TEXTURE_IMAGE_UNITS: 0x8872,
    MAX_TEXTURE_SIZE: 0x0d33,
    VERTEX_SHADER: 0x8b31,
    FRAGMENT_SHADER: 0x8b30,
    COMPILE_STATUS: 0x8b81,
    LINK_STATUS: 0x8b82,
    ARRAY_BUFFER: 0x8892,
    ELEMENT_ARRAY_BUFFER: 0x8893,
    STATIC_DRAW: 0x88e4,
    FLOAT: 0x1406,
    TEXTURE0: 0x84c0,
    TEXTURE_2D: 0x0de1,
    TEXTURE_WRAP_S: 0x2802,
    TEXTURE_WRAP_T: 0x2803,
    TEXTURE_MIN_FILTER: 0x2801,
    TEXTURE_MAG_FILTER: 0x2800,
    CLAMP_TO_EDGE: 0x812f,
    LINEAR: 0x2601,
    RGBA: 0x1908,
    UNSIGNED_BYTE: 0x1401,
    BLEND: 0x0be2,
    SRC_ALPHA: 0x0302,
    ONE_MINUS_SRC_ALPHA: 0x0303,
    canvas: { width: 800, height: 600 },
    getParameter(p) { return p === 0x0d33 ? 16384 : 16; },
    createProgram: () => ({}),
    createShader: () => ({}),
    shaderSource() {},
    compileShader() {},
    getShaderParameter: () => true,
    attachShader() {},
    linkProgram() {},
    getProgramParameter: () => true,
    getUniformLocation: () => ({}),
    createVertexArray: () => ({}),
    bindVertexArray() {},
    createBuffer: () => ({}),
    bindBuffer() {},
    bufferData() {},
    enableVertexAttribArray() {},
    vertexAttribPointer() {},
    vertexAttribDivisor() {},
    useProgram() {},
    uniform1iv() {},
    uniformMatrix4fv() {},
    uniform2f() {},
    viewport() {},
    createTexture: () => ({}),
    activeTexture() {},
    bindTexture() {},
    texParameteri(_target, pname, param) { texParams.push([pname, param]); },
    texImage2D() {},
    generateMipmap() { mipmaps++; },
    enable() {},
    blendFunc() {},
    deleteProgram() {},
    deleteBuffer() {},
    deleteTexture() {},
  };

  const gr = new GlyphRenderer({ cols: 80, rows: 24 }, fakeGl, {}, { rawOptions: {} });
  assert.equal(TextureAtlas.maxTextureSize, 2048, 'Apple Silicon 16384 maxTextureSize capped to 2048');
  assert.equal(mipmaps, 0);
  assert.ok(texParams.some(([k, v]) => k === fakeGl.TEXTURE_MIN_FILTER && v === fakeGl.LINEAR));
  assert.ok(texParams.some(([k, v]) => k === fakeGl.TEXTURE_MAG_FILTER && v === fakeGl.LINEAR));

  const doc = {
    createElement: () => ({
      width: 0,
      height: 0,
      getContext: () => ({ drawImage() {}, clearRect() {} }),
      remove() { this.removed = true; },
    }),
  };
  const atlas = Object.create(TextureAtlas.prototype);
  const p0 = new AtlasPage(doc, 512);
  const p1 = new AtlasPage(doc, 512);
  Object.assign(atlas, {
    _document: doc,
    _tmpCanvas: doc.createElement(),
    _pages: [p0, p1],
    _activePages: [p0, p1],
    _onAddTextureAtlasCanvas: { dispose() {} },
  });
  atlas._tmpCanvas.width = 64;
  atlas._tmpCanvas.height = 64;

  texParams.length = 0;
  gr._bindAtlasPageTexture(fakeGl, atlas, 0);
  assert.equal(mipmaps, 0);
  assert.ok(texParams.some(([k, v]) => k === fakeGl.TEXTURE_MIN_FILTER && v === fakeGl.LINEAR));

  assert.equal(p0.canvas.width, 512);
  atlas._deletePage(0);
  assert.equal(p0.canvas.width, 0, 'deleted atlas page backing store is zeroed immediately');
  assert.equal(p0.canvas.height, 0);

  atlas.dispose();
  assert.equal(p1.canvas.width, 0, 'disposed atlas page backing store is zeroed immediately');
  assert.equal(p1.canvas.height, 0);
  assert.equal(atlas._tmpCanvas.width, 0);
  assert.equal(atlas._tmpCanvas.height, 0);
  gr.dispose();
});

test('dropWebgl forces WEBGL_lose_context and zeroes WebGL + layer canvas dimensions', () => {
  const panesSrc = readWeb('js/terminals.js');
  const start = panesSrc.indexOf('  attachWebgl() {');
  const end = panesSrc.indexOf('\n  // Shown again without a context:', start);
  assert.ok(start > 0 && end > start);

  const webglPool = new TermPool({ max: 4, release: (p) => p.dropWebgl() });
  const env = vm.createContext({
    WebglAddon: class {},
    webglPool,
    poolKey: (k, h) => `${h}:${k}`,
    inNativeShell: () => true,
    count() {},
    clearTimeout,
  });
  const proto = vm.runInContext(`class P {\n${panesSrc.slice(start, end)}\n}; P.prototype`, env);

  let disposedFirst = false;
  let lostAfterDispose = false;
  const glCanvas = { width: 2560, height: 1440 };
  const layerCanvas = { width: 2560, height: 1440 };
  const pane = Object.assign(Object.create(proto), {
    key: 'terminal:1',
    hostID: 'self',
    webgl: true,
    gl: {
      _renderer: {
        _canvas: glCanvas,
        _renderLayers: [{ _canvas: layerCanvas }],
        _gl: {
          isContextLost: () => false,
          getExtension(name) {
            if (name !== 'WEBGL_lose_context') return null;
            return {
              loseContext() {
                assert.equal(disposedFirst, true, 'addon disposes GL resources before context loss');
                lostAfterDispose = true;
              },
            };
          },
        },
      },
      dispose() { disposedFirst = true; },
    },
    refit() {},
  });

  pane.dropWebgl();
  assert.equal(lostAfterDispose, true);
  assert.equal(glCanvas.width, 0);
  assert.equal(glCanvas.height, 0);
  assert.equal(layerCanvas.width, 0);
  assert.equal(layerCanvas.height, 0);
});

test('applyPoolBudgets drops hidden WebGL contexts on warning while keeping visible panes and 128 xterms', () => {
  const src = readWeb('js/terminals.js');
  const start = src.indexOf("let lastPressureLevel = 'normal';");
  const end = src.indexOf('// A rename of a hand-started CLI', start);
  assert.ok(start > 0 && end > start);

  const pool = new TermPool({ max: 128, release: () => {} });
  const webglPool = new TermPool({ max: 12, release: (p) => p.dropWebgl?.() });
  let droppedHidden = 0;
  let droppedVisible = 0;
  const visiblePane = { key: 'terminal:vis', dropWebgl() { droppedVisible++; webglPool.delete('vis'); } };
  const hiddenPane = { key: 'terminal:hid', dropWebgl() { droppedHidden++; webglPool.delete('hid'); } };
  webglPool.add('vis', visiblePane);
  webglPool.add('hid', hiddenPane);

  const listeners = new Map();
  const ctx = vm.createContext({
    app: { settings: { performanceMode: 'high' } },
    bus: { on() {} },
    pool,
    webglPool,
    pressureBudget,
    webglPressureBudget,
    shownPanes: () => [visiblePane],
    window: { addEventListener: (t, fn) => listeners.set(t, fn) },
    console: { info() {} },
    Math,
    Set,
  });
  vm.runInContext(src.slice(start, end), ctx);

  listeners.get('loom:native')({ detail: { type: 'memoryPressure', level: 'warning' } });
  assert.equal(pool.max, 128, 'high mode keeps all 128 xterms on warning');
  assert.equal(droppedHidden, 1, 'hidden WebGL context is dropped on warning');
  assert.equal(droppedVisible, 0, 'visible WebGL context stays attached');
});

test('session-start bindDraftPrune uses WeakRef instead of retaining detached DOM subtrees', () => {
  const src = readWeb('js/session-start.js');
  assert.ok(src.includes('new WeakRef(box)'), 'session-start uses WeakRef for draft prune notifier');
  assert.ok(src.includes('draft.onPrune = bindDraftPrune(box);'));
});
