// Real pinned xterm parser, buffer, Viewport, scrollbar and RenderService.
// Only the DOM, renderer pixels and frame/visibility delivery are controlled.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { createDOM } from './overlay-dom.mjs';
const bundle = new URL('../../../vendor/xterm/xterm.mjs', import.meta.url);
const source = fs.readFileSync(bundle, 'utf8').replace("from './deferred-reflow.mjs'",
  `from ${JSON.stringify(new URL('./deferred-reflow.mjs', bundle).href)}`);
const xterm = await import('data:text/javascript;base64,' + Buffer.from(source
  + '\nexport { Qt as RenderService, zt as Viewport };\n//# sourceURL=viewport-real-xterm.mjs\n').toString('base64'));
const noop = () => {};
const event = () => {
  const listeners = new Set();
  const subscribe = fn => { listeners.add(fn); return { dispose: () => listeners.delete(fn) }; };
  subscribe.fire = value => { for (const fn of listeners) fn(value); };
  return subscribe;
};
export const write = (term, text) => new Promise(resolve => term.write(text, resolve));

export function viewportFixture(t, { mode = 'hidden', visible: initiallyVisible = false, cols = 80, rows = 24, scrollback = 5000 } = {}) {
  const dom = createDOM(), frames = new Map(), observers = [];
  let frameID = 0;
  const stats = { styleWrites: 0, scrollbarDimensions: 0, scrollbarPositions: 0,
    viewportSyncs: 0, renderRows: 0, frameCallbacks: 0, bufferScrollEvents: 0, requestedScrolls: 0 };
  dom.Node.prototype.appendChild = function(child) { this.append(child); return child; };
  dom.Node.prototype.removeChild = function(child) { assert.equal(child.parentNode, this); child.remove(); return child; };
  const create = dom.document.createElement;
  dom.document.createElement = tag => {
    const el = create(tag);
    el.ownerDocument = dom.document;
    el.style = new Proxy(el.style, { set(target, key, value) {
      stats.styleWrites++; target[key] = value; return true;
    } });
    return el;
  };
  Object.assign(dom.window, {
    document: dom.document, devicePixelRatio: 1,
    requestAnimationFrame: fn => { const id = ++frameID; frames.set(id, fn); return id; },
    cancelAnimationFrame: id => frames.delete(id),
    IntersectionObserver: class {
      constructor(fn) { this.fn = fn; observers.push(this); }
      observe() {}
      disconnect() { this.disconnected = true; }
    },
  });
  dom.document.defaultView = dom.window;
  const old = { document: globalThis.document, window: globalThis.window };
  globalThis.document = dom.document; globalThis.window = dom.window;
  const term = new xterm.Terminal({ allowProposedApi: true, cols, rows, scrollback });
  const core = term._core, buffer = core._bufferService;
  const host = dom.document.createElement('div'), screen = dom.document.createElement('div');
  dom.document.body.append(host); host.append(screen);
  const browser = { window: dom.window, mainDocument: dom.document, onDprChange: event(), onWindowChange: event() };
  const theme = { onChangeColors: event(), colors: Object.fromEntries([
    'background', 'scrollbarSliderBackground', 'scrollbarSliderHoverBackground', 'scrollbarSliderActiveBackground',
  ].map(key => [key, { css: '#123456' }])) };
  const render = new xterm.RenderService(term.rows, screen, core.optionsService,
    { hasValidSize: true, measure: noop, onCharSizeChange: event() }, core.coreService,
    core._decorationService, buffer, browser, theme);
  const dimensions = { css: { cell: { width: 10, height: 18 }, canvas: { width: cols * 10, height: rows * 18 } } };
  render.setRenderer({ dimensions, onRequestRedraw: event(), dispose: noop, clear: noop,
    handleSelectionChanged: noop, handleResize(cols, rows) { dimensions.css.canvas = { width: cols * 10, height: rows * 18 }; },
    renderRows() { stats.renderRows++; } });
  core._renderService = render;
  const viewport = new xterm.Viewport(host, screen, buffer, browser, core.coreMouseService,
    theme, core.optionsService, render);
  core._viewport = viewport;
  for (const [owner, key, counter] of [[viewport, '_sync', 'viewportSyncs'],
    [viewport._scrollableElement, 'setScrollDimensions', 'scrollbarDimensions'],
    [viewport._scrollableElement, 'setScrollPosition', 'scrollbarPositions']]) {
    const original = owner[key];
    owner[key] = function(...args) { stats[counter]++; return original.apply(this, args); };
  }
  // These two subscriptions are the exact Terminal.open event wiring. The
  // Viewport constructor already registered bufferService.onScroll -> queueSync.
  const bindings = [
    term.onResize(({ cols, rows }) => render.handleResize(cols, rows)),
    viewport.onRequestScrollLines(delta => { stats.requestedScrolls++; buffer.scrollLines(delta, false); core.refresh(0, term.rows - 1); }),
    core._onScroll.event(() => viewport.queueSync()),
    core._inputHandler.onScroll(() => viewport.queueSync()),
    buffer.onScroll(() => stats.bufferScrollEvents++)];
  const frame = () => {
    const pending = [...frames.values()]; frames.clear();
    for (const fn of pending) { stats.frameCallbacks++; fn(); }
  };
  const visible = value => {
    if (mode === 'detached') { if (value) dom.document.body.append(host); else host.remove(); }
    else host.hidden = !value;
    for (const observer of observers) observer.fn([{ isIntersecting: value, intersectionRatio: value ? 1 : 0 }]);
  };
  viewport._sync(); frame(); visible(initiallyVisible);
  for (const key of Object.keys(stats)) stats[key] = 0;
  let disposed = false;
  const dispose = () => {
    if (disposed) return;
    disposed = true;
    for (const binding of bindings) binding.dispose();
    viewport.dispose(); core._viewport = null;
    core._renderService = null; render.dispose(); term.dispose();
    assert.equal(frames.size, 0, 'real RenderDebouncer is disposed');
    for (const [key, value] of Object.entries(old)) {
      if (value === undefined) delete globalThis[key]; else globalThis[key] = value;
    }
  };
  t.after(dispose);
  return { term, viewport, render, stats, frame, frames, visible, dimensions, dom, host, screen, dispose,
    resetStats() { for (const key of Object.keys(stats)) stats[key] = 0; },
    aligned(y = term.buffer.active.viewportY) {
      assert.equal(viewport._scrollableElement.getScrollPosition().scrollTop, y * dimensions.css.cell.height);
      assert.equal(viewport._latestYDisp, y);
    },
  };
}
