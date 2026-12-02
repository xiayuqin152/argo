import test from 'node:test';
import assert from 'node:assert/strict';
import { viewportFixture, write } from './support/xterm-viewport-harness.mjs';
import { TermFlow } from '../../js/termflow.js';

const lines = (n, start = 0, width = 20) => Array.from({ length: n }, (_, i) =>
  `ROW-${String(i + start).padStart(6, '0')}-`.padEnd(width, 'x') + '\r\n').join('');
const top = term => term.buffer.active.getLine(term.buffer.active.viewportY).translateToString(true);

for (const mode of ['hidden', 'detached']) {
  test(`${mode} output has zero scrollbar DOM writes, reveal syncs without new bytes`, { timeout: 5000 }, async t => {
    const f = viewportFixture(t, { mode });
    await write(f.term, 'line\r\n'.repeat(1000));
    const beforeFrame = { ...f.stats };
    assert.equal(beforeFrame.bufferScrollEvents, 977);
    assert.equal(beforeFrame.styleWrites, 0);
    assert.equal(beforeFrame.scrollbarDimensions, 0);
    assert.equal(beforeFrame.scrollbarPositions, 0);
    f.frame();
    assert.equal(f.stats.styleWrites, 0);
    assert.equal(f.frames.size, 0, 'hidden display does not retain a recurring frame');
    f.visible(true); f.frame();
    f.aligned(977);
    assert.equal(f.stats.scrollbarDimensions, 1);
    assert.equal(f.stats.scrollbarPositions, 1);
    assert.equal(f.stats.renderRows, 1);
    assert.equal(f.term.buffer.active.getLine(999).translateToString(true), 'line');
    assert.equal(f.stats.requestedScrolls, 0, 'display catch-up never feeds a scroll into the buffer');
    console.log(JSON.stringify({ scenario: mode, inputLines: 1000, beforeFrame, afterReveal: { ...f.stats } }));
  });
}

test('visible output coalesces 977 notifications into one final display sync', { timeout: 5000 }, async t => {
  const f = viewportFixture(t, { visible: true });
  await write(f.term, 'line\r\n'.repeat(1000));
  assert.equal(f.stats.bufferScrollEvents, 977);
  assert.equal(f.stats.styleWrites, 0, 'parsing does not write scrollbar styles');
  f.frame(); f.aligned(977);
  assert.equal(f.stats.scrollbarDimensions, 1);
  assert.equal(f.stats.scrollbarPositions, 1);
  assert.equal(f.stats.requestedScrolls, 0);
  console.log(JSON.stringify({ scenario: 'visible', inputLines: 1000, afterFrame: { ...f.stats } }));
});

test('hide after scheduling a frame, then reveal without more output, retains pending display sync', async t => {
  const f = viewportFixture(t, { visible: true });
  await write(f.term, 'line\r\n'.repeat(100));
  assert.ok(f.frames.size > 0);
  f.visible(false); f.frame();
  assert.equal(f.stats.styleWrites, 0);
  assert.equal(f.stats.scrollbarDimensions, 0);
  f.visible(true); f.frame(); f.aligned();
  assert.equal(f.stats.scrollbarDimensions, 1);
});

test('resize and the first explicit scroll use the current reading anchor before a frame', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame(); f.aligned(40);
  const before = top(f.term);
  f.term.resize(10, 6);
  assert.equal(f.term.buffer.active.viewportY, 80);
  assert.equal(top(f.term), before.slice(0, 10));
  f.term.scrollLines(1); f.aligned(81);
  f.term.scrollLines(-1); f.aligned(80);
  f.frame(); f.aligned(80);
  f.term.scrollToBottom(); f.aligned(f.term.buffer.active.baseY);
  f.frame(); f.aligned();
});

test('first wheel flushes a pending resize before the actual scrollbar handles its delta', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame();
  f.term.resize(10, 6);
  assert.equal(f.term.buffer.active.viewportY, 80);
  // 14.4 DOM pixel units -> 18 scrollbar pixels in the pinned wheel policy.
  const event = f.dom.dispatch(f.screen, 'wheel', { deltaY: 14.4, deltaX: 0,
    deltaMode: 0, DOM_DELTA_LINE: 1, view: f.dom.window });
  assert.equal(event.defaultPrevented, true, 'the real scrollbar consumed the event');
  f.aligned(81); f.frame(); f.aligned(81);
});

function scrollbarPointer(f, { flushFrame, drag = false }) {
  const scrollbar = f.viewport._scrollableElement;
  const state = () => ({ y: f.term.buffer.active.viewportY, latest: f.viewport._latestYDisp,
    scrollTop: scrollbar.getScrollPosition().scrollTop,
    height: scrollbar.getScrollDimensions().height,
    scrollHeight: scrollbar.getScrollDimensions().scrollHeight });
  const target = drag ? scrollbar._verticalScrollbar.slider.domNode
    : scrollbar._verticalScrollbar.domNode.domNode;
  // Keep the real pointer handlers and drag monitor; only DOM capture is fake.
  const oldElement = globalThis.Element;
  globalThis.Element = f.dom.Node;
  target.setPointerCapture = () => {};
  target.releasePointerCapture = () => {};
  let beforeHandler, countsBeforeHandler;
  const capture = () => { beforeHandler = state(); countsBeforeHandler = { ...f.stats }; };
  target.addEventListener('pointerdown', capture, true);
  try {
    f.resetStats();
    if (flushFrame) f.frame();
    const before = state(), y = f.dimensions.css.canvas.height / 2;
    const pointer = { button: 0, buttons: 1, pointerId: 1,
      offsetX: 0, offsetY: y, pageX: 0, pageY: y };
    const down = f.dom.dispatch(target, 'pointerdown', pointer);
    assert.equal(down.defaultPrevented, true, 'the real scrollbar consumes pointerdown');
    if (drag) {
      const move = f.dom.dispatch(target, 'pointermove', { ...pointer, pageY: y + 18 });
      assert.equal(move.defaultPrevented, true, 'the real drag monitor consumes pointermove');
    }
    f.dom.dispatch(target, 'pointerup', { ...pointer, buttons: 0 });
    const afterPointer = state(), countsAfterPointer = { ...f.stats };
    f.frame();
    const afterFrame = state();
    assert.equal(afterFrame.y, afterPointer.y, 'the display frame retains the user-selected row');
    assert.equal(f.viewport._syncPending, false);
    return { before, beforeHandler, afterPointer, afterFrame,
      countsBeforeHandler, countsAfterPointer, countsAfterFrame: { ...f.stats } };
  } finally {
    target.removeEventListener('pointerdown', capture, true);
    if (oldElement === undefined) delete globalThis.Element;
    else globalThis.Element = oldElement;
  }
}

for (const drag of [false, true]) {
  test(`first pointerdown after resize uses the current range for ${drag ? 'slider drag' : 'track click'}`, async t => {
    const results = [];
    for (const flushFrame of [true, false]) {
      const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
      try {
        await write(f.term, lines(120)); f.frame();
        f.term.scrollToLine(40); f.frame(); f.aligned(40);
        f.term.resize(10, 6);
        assert.equal(f.term.buffer.active.viewportY, 80);
        const result = scrollbarPointer(f, { flushFrame, drag });
        console.log(JSON.stringify({ scenario: drag ? 'resize-slider-drag' : 'resize-track-click', flushFrame, ...result }));
        results.push(result);
      } finally { f.dispose(); }
    }
    const [synced, pending] = results;
    if (!drag) assert.equal(synced.afterFrame.y, 118, 'original review control row');
    assert.deepEqual(pending.afterFrame, synced.afterFrame, 'the same pointer gesture must select the same row before or after the display frame');
    assert.deepEqual(pending.beforeHandler, synced.beforeHandler, 'range and position are current before the scrollbar reads or clones them');
    assert.equal(pending.beforeHandler.y, 80, 'geometry sync preserves the resized reading anchor');
    assert.equal(pending.countsBeforeHandler.viewportSyncs, 1);
    assert.equal(pending.countsBeforeHandler.requestedScrolls, 0);
  });
}

test('first pointerdown after reveal uses pending viewport height and cell geometry', async t => {
  const results = [];
  for (const flushFrame of [true, false]) {
    const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
    try {
      await write(f.term, lines(120)); f.frame();
      f.term.scrollToLine(40); f.frame();
      f.visible(false); f.resetStats();
      f.term.resize(20, 10);
      assert.equal(f.stats.styleWrites, 0, 'hidden geometry changes do not write DOM styles');
      f.visible(true);
      // Deliver new font metrics after the renderer applies its parked resize.
      f.dimensions.css.cell.height = 20; f.dimensions.css.canvas.height = 200;
      f.render._onDimensionsChange.fire(f.dimensions);
      const result = scrollbarPointer(f, { flushFrame });
      console.log(JSON.stringify({ scenario: 'reveal-height-track-click', flushFrame, ...result }));
      results.push(result);
    } finally { f.dispose(); }
  }
  const [synced, pending] = results;
  assert.deepEqual(pending.afterFrame, synced.afterFrame);
  assert.deepEqual(pending.beforeHandler, synced.beforeHandler);
  assert.equal(pending.beforeHandler.y, 40);
  assert.equal(pending.beforeHandler.scrollTop, 800);
  assert.equal(pending.beforeHandler.height, 200);
  assert.equal(pending.beforeHandler.scrollHeight, 2420);
  assert.equal(pending.countsBeforeHandler.viewportSyncs, 1);
  assert.equal(pending.countsBeforeHandler.requestedScrolls, 0);
});

test('hidden trim preserves the surviving reading line, then scrollback shrink and first scroll stay aligned', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6, scrollback: 100 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame(); const before = top(f.term);
  f.visible(false); f.resetStats();
  await write(f.term, lines(20, 120)); f.frame();
  assert.equal(f.term.buffer.active.viewportY, 20);
  assert.equal(top(f.term), before);
  assert.equal(f.stats.styleWrites, 0);
  f.visible(true); f.frame(); f.aligned(20);
  f.term.options.scrollback = 20;
  assert.equal(f.term.buffer.active.viewportY, 0, 'trimmed anchor falls to the first surviving row');
  f.term.scrollLines(1); f.aligned(1); f.frame(); f.aligned(1);
  f.term.scrollToBottom(); f.aligned(f.term.buffer.active.baseY);
});

test('hidden normal/alternate switches catch up the current buffer and range only', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame(); const before = top(f.term);
  f.visible(false); f.resetStats();
  await write(f.term, '\x1b[?1049hALT'); f.frame();
  assert.equal(f.stats.styleWrites, 0);
  f.visible(true); f.frame(); f.aligned(0);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().scrollHeight, 6 * 18);
  f.visible(false); f.resetStats();
  await write(f.term, '\x1b[?1049l'); f.frame();
  assert.equal(f.stats.styleWrites, 0);
  assert.equal(top(f.term), before);
  f.visible(true); f.frame(); f.aligned(40);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().scrollHeight, f.term.buffer.active.length * 18);
});

test('programmatic hidden scroll changes the buffer without touching the parked scrollbar', async t => {
  const f = viewportFixture(t);
  await write(f.term, lines(120, 0, 80));
  f.term.scrollToLine(40);
  assert.equal(f.term.buffer.active.viewportY, 40);
  f.term.scrollToBottom();
  assert.equal(f.term.buffer.active.viewportY, f.term.buffer.active.baseY);
  f.term._core.scrollToBottom(true);
  f.term.scrollLines(-2);
  assert.equal(f.term.buffer.active.viewportY, f.term.buffer.active.baseY - 2);
  assert.equal(f.stats.styleWrites, 0);
  f.visible(true); f.frame(); f.aligned();
});

test('hidden explicit scroll keeps the user-scroll flag used to cancel pending reading restoration', async t => {
  const f = viewportFixture(t);
  let readBack = true;
  const off = f.term.onScroll(() => {
    if (f.viewport._isHandlingScroll && f.term.buffer.active.viewportY >= f.term.buffer.active.baseY) readBack = false;
  });
  t.after(() => off.dispose());
  await write(f.term, lines(120, 0, 80));
  assert.equal(readBack, true, 'output catch-up is not user input');
  f.term.scrollLines(-2);
  assert.equal(readBack, true);
  f.term.scrollToBottom();
  assert.equal(readBack, false, 'an explicit bottom action cancels pending restoration');
  assert.equal(f.viewport._isHandlingScroll, false);
  assert.equal(f.stats.styleWrites, 0);
  f.visible(true); f.frame(); f.aligned();
});

test('a cell-height change updates scrollbar pixels even when ydisp is unchanged', async t => {
  const f = viewportFixture(t, { visible: true });
  await write(f.term, 'line\r\n'.repeat(100)); f.frame();
  const y = f.term.buffer.active.viewportY;
  f.dimensions.css.cell.height = 20; f.dimensions.css.canvas.height = 480;
  f.render._onDimensionsChange.fire(f.dimensions); f.frame();
  f.aligned(y);
});

test('disposing only the Viewport invalidates callbacks retained by the live RenderService', async t => {
  const f = viewportFixture(t, { visible: true });
  await write(f.term, 'line\r\n'.repeat(100));
  f.viewport.dispose(); f.resetStats(); f.frame();
  assert.equal(f.stats.styleWrites, 0);
  assert.equal(f.stats.scrollbarDimensions, 0);
  await write(f.term, 'more\r\n'); f.frame();
  assert.equal(f.stats.scrollbarDimensions, 0);
});

test('hidden display deferral leaves real parser completion and TermFlow acknowledgements live', { timeout: 5000 }, async t => {
  const f = viewportFixture(t), acks = [];
  let ready = 0;
  const flow = new TermFlow({ write: (bytes, done) => f.term.write(bytes, done),
    reset: () => f.term.reset(), resize: (cols, rows) => f.term.resize(cols, rows),
    ack: n => acks.push(n), ready: () => ready++ });
  flow.snapshot({ offset: 0, end: 0, prefix: 0, cols: 80, rows: 24 });
  await write(f.term, ''); assert.equal(ready, 1);
  const bytes = new TextEncoder().encode('line\r\n'.repeat(6000));
  flow.data(bytes); await write(f.term, '');
  assert.deepEqual(acks, [bytes.length]);
  assert.equal(flow.since(), bytes.length);
  assert.equal(f.term.buffer.active.getLine(f.term.buffer.active.length - 2).translateToString(true), 'line');
  assert.equal(f.stats.styleWrites, 0);
  f.visible(true); f.frame(); f.aligned();
  flow.closed();
});

test('pre-populated buffer opened into a fresh Viewport syncs scrollHeight without new output', { timeout: 5000 }, async t => {
  // Reproduces background-connected sessions: replay populates term buffer BEFORE
  // Terminal.open() constructs Viewport, and refit keeps the same grid (no resize).
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.viewport.dispose();
  // Construct a brand-new Viewport over the already-populated buffer without
  // manually calling viewport._sync() (exact Terminal.open() sequence).
  const core = f.term._core;
  const fresh = new f.viewport.constructor(f.host, f.screen, core._bufferService,
    f.render._coreBrowserService, core.coreMouseService,
    { onChangeColors: () => ({ dispose() {} }), colors: Object.fromEntries(
      ['background', 'scrollbarSliderBackground', 'scrollbarSliderHoverBackground', 'scrollbarSliderActiveBackground']
        .map(k => [k, { css: '#123456' }])) },
    core.optionsService, f.render);
  t.after(() => fresh.dispose());
  core._viewport = fresh;
  assert.equal(fresh._syncPending, true, 'fresh Viewport starts with a pending display sync');
  // Even before the next animation frame, the very first wheel event must flush
  // _sync() and scroll instead of seeing scrollHeight === 0.
  const ev = f.dom.dispatch(f.host, 'wheel', { deltaY: -18, deltaX: 0, deltaMode: 0, DOM_DELTA_LINE: 1, view: f.dom.window });
  assert.equal(fresh._syncPending, false, 'first wheel flushes initial viewport sync');
  assert.equal(fresh._scrollableElement.getScrollDimensions().scrollHeight, f.term.buffer.active.length * 18);
  assert.equal(fresh._scrollableElement.getScrollDimensions().height, 6 * 18);
  assert.ok(fresh._scrollableElement.getScrollPosition().scrollTop > 0, 'scrollTop starts at bottom of pre-populated buffer');
  assert.ok(ev);
});

test('CSI 3 J while scrolled up reconciles isUserScrolling, marks dirty under DECSTBM, and resumes auto-scroll', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame(); f.aligned(40);
  assert.equal(f.term._core._bufferService.isUserScrolling, true);

  // Set a narrow DECSTBM scroll region before standalone CSI 3 J.
  await write(f.term, '\x1b[2;5r');
  const publicScrolls = [];
  const off = f.term.onScroll(y => publicScrolls.push(y));
  t.after(() => off.dispose());
  const dirty = f.term._core._inputHandler._dirtyRowTracker;
  const dirtyRanges = [];
  const origMarkRange = dirty.markRangeDirty.bind(dirty);
  dirty.markRangeDirty = (start, end) => { dirtyRanges.push([start, end]); return origMarkRange(start, end); };
  f.resetStats();

  await write(f.term, '\x1b[3J');
  assert.equal(f.term.buffer.active.baseY, 0);
  assert.equal(f.term.buffer.active.viewportY, 0);
  assert.equal(f.term._core._bufferService.isUserScrolling, false, 'CSI 3 J clears stale isUserScrolling on normal buffer');
  assert.deepEqual(publicScrolls, [0], 'CSI 3 J fires public onScroll once with ydisp=0');
  assert.equal(f.stats.bufferScrollEvents, 1, 'CSI 3 J emits _bufferService._onScroll once');
  assert.ok(dirtyRanges.some(([s, e]) => s === 0 && e === 5), 'CSI 3 J marks full viewport dirty even under DECSTBM');
  f.frame(); f.aligned(0);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().scrollHeight, 6 * 18);

  // Subsequent output must auto-scroll instead of freezing at line 0.
  await write(f.term, '\x1b[r' + lines(20, 200)); f.frame();
  assert.ok(f.term.buffer.active.baseY > 0);
  assert.equal(f.term.buffer.active.viewportY, f.term.buffer.active.baseY);
  f.aligned(f.term.buffer.active.baseY);
});

test('Terminal.clear() while scrolled up resets isUserScrolling, emits buffer scroll, and resumes auto-scroll', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame(); f.aligned(40);
  assert.equal(f.term._core._bufferService.isUserScrolling, true);

  const publicScrolls = [];
  const off = f.term.onScroll(y => publicScrolls.push(y));
  t.after(() => off.dispose());
  f.resetStats();

  f.term.clear();
  assert.equal(f.term.buffer.active.baseY, 0);
  assert.equal(f.term.buffer.active.viewportY, 0);
  assert.equal(f.term._core._bufferService.isUserScrolling, false);
  assert.deepEqual(publicScrolls, [0]);
  assert.equal(f.stats.bufferScrollEvents, 1);
  f.frame(); f.aligned(0);

  await write(f.term, lines(20, 200)); f.frame();
  assert.ok(f.term.buffer.active.baseY > 0);
  assert.equal(f.term.buffer.active.viewportY, f.term.buffer.active.baseY);
  f.aligned(f.term.buffer.active.baseY);
});

test('CSI 3 J and clear() on alternate screen preserve scrolled-up normal buffer state', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.term.scrollToLine(40); f.frame(); f.aligned(40);
  const before = top(f.term);
  assert.equal(f.term._core._bufferService.isUserScrolling, true);

  await write(f.term, '\x1b[?1049hALT-1\r\nALT-2\r\n'); f.frame();
  assert.equal(f.term.buffer.active.type, 'alternate');
  await write(f.term, '\x1b[3J');
  f.term.clear();
  assert.equal(f.term._core._bufferService.isUserScrolling, true, 'alt-screen erase/clear never clobbers normal isUserScrolling');

  await write(f.term, '\x1b[?1049l'); f.frame();
  assert.equal(f.term.buffer.active.type, 'normal');
  assert.equal(f.term.buffer.active.viewportY, 40);
  assert.equal(top(f.term), before);
  f.aligned(40);
  await write(f.term, lines(5, 200)); f.frame();
  assert.equal(f.term.buffer.active.viewportY, 40, 'normal buffer stays anchored instead of jumping to bottom');
});

test('handleCharSizeChanged recovers from 0x0 initial measurement without a resize and guards null renderer', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  let dimEvents = 0;
  const off = f.render.onDimensionsChange(() => dimEvents++);
  t.after(() => off.dispose());

  // Early Terminal.open(): renderer may be null when char size fires.
  const prevRenderer = f.render._renderer.value;
  f.render._renderer.value = null;
  assert.doesNotThrow(() => f.render.handleCharSizeChanged());
  assert.equal(dimEvents, 0);

  // Start at 0x0 (hidden/unmeasured open): _fireOnCanvasResize suppresses 0x0.
  const dims = { css: { cell: { width: 0, height: 0 }, canvas: { width: 0, height: 0 } } };
  f.render.setRenderer({
    dimensions: dims,
    onRequestRedraw: () => ({ dispose() {} }),
    dispose() {}, clear() {}, handleSelectionChanged() {},
    handleResize(c, r) { dims.css.canvas = { width: c * dims.css.cell.width, height: r * dims.css.cell.height }; },
    handleCharSizeChanged() { dims.css.cell = { width: 10, height: 18 }; dims.css.canvas = { width: 20 * 10, height: 6 * 18 }; },
    renderRows() { f.stats.renderRows++; },
  });
  assert.equal(dimEvents, 0, '0x0 dimensions are suppressed');
  f.frame();

  // Char size measurement completes with valid metrics at the same cols x rows.
  f.render.handleCharSizeChanged();
  assert.equal(dimEvents, 1, 'handleCharSizeChanged fires onDimensionsChange once');
  assert.equal(f.viewport._syncPending, true);
  f.frame();
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().scrollHeight, f.term.buffer.active.length * 18);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().height, 6 * 18);
  assert.equal(f.viewport._scrollableElement.getScrollPosition().scrollTop, f.term.buffer.active.viewportY * 18);
  f.render._renderer.value = prevRenderer;
});

test('DPR change at unchanged cols x rows fires onDimensionsChange before refreshRows and syncs viewport', async t => {
  const f = viewportFixture(t, { visible: true, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame(); f.aligned();
  const order = [];
  const origRefresh = f.render.refreshRows.bind(f.render);
  f.render.refreshRows = (...args) => { order.push(['refreshRows', f.viewport._syncPending]); return origRefresh(...args); };
  const off = f.render.onDimensionsChange(() => order.push(['onDimensionsChange', f.dimensions.css.cell.height]));
  t.after(() => off.dispose());
  f.render._renderer.value.handleDevicePixelRatioChange = () => {
    order.push(['renderer.handleDevicePixelRatioChange']);
    f.dimensions.css.cell.height = 19;
    f.dimensions.css.canvas.height = 6 * 19;
  };

  f.render.handleDevicePixelRatioChange();
  assert.deepEqual(order, [
    ['renderer.handleDevicePixelRatioChange'],
    ['onDimensionsChange', 19],
    ['refreshRows', true],
  ], '_fireOnCanvasResize runs after renderer DPR update and before refreshRows');
  assert.equal(f.viewport._syncPending, true);
  f.frame();
  f.aligned();
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().scrollHeight, f.term.buffer.active.length * 19);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().height, 6 * 19);
});

test('DPR change while paused performs zero DOM writes and syncs once on reveal', async t => {
  const f = viewportFixture(t, { visible: false, cols: 20, rows: 6 });
  await write(f.term, lines(120)); f.frame();
  f.resetStats();
  f.render._renderer.value.handleDevicePixelRatioChange = () => {
    f.dimensions.css.cell.height = 20;
    f.dimensions.css.canvas.height = 6 * 20;
  };

  f.render.handleDevicePixelRatioChange();
  assert.equal(f.viewport._syncPending, true);
  assert.equal(f.stats.styleWrites, 0, 'paused DPR change makes zero scrollbar style writes');
  assert.equal(f.stats.scrollbarDimensions, 0);

  f.visible(true); f.frame();
  f.aligned();
  assert.equal(f.stats.scrollbarDimensions, 1);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().scrollHeight, f.term.buffer.active.length * 20);
  assert.equal(f.viewport._scrollableElement.getScrollDimensions().height, 6 * 20);
});
