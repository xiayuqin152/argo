// UX-39: copyOnSelect survives edge/outside-host mouseup and grazing a sibling
// split pane mid-drag, still suppresses copy when released inside another pane,
// and CJK double-click works in mouse-reporting TUIs via term.element listener.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const start = source.indexOf('class TerminalPane {');
const end = source.indexOf("registerPaneType('terminal'", start);
assert.ok(start >= 0 && end > start);
const paneClassSource = source.slice(start, end);
const noop = () => {};

function dragFixture({ isMac = true, mouseReporting = false } = {}) {
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    firstChild: { get() { return this.childNodes[0] || null; } },
    parentElement: { get() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; } },
  });
  const winListeners = new Map();
  const win = {
    addEventListener(t, fn) { (winListeners.get(t) || winListeners.set(t, new Set()).get(t)).add(fn); },
    removeEventListener(t, fn) { winListeners.get(t)?.delete(fn); },
  };
  let copies = 0;
  let removedListeners = 0;
  let cjkSelected = null;

  const sandbox = {
    document: dom.document,
    window: win,
    app: { settings: { termCopyOnSelect: true } },
    isMac,
    queueMicrotask,
    bindTerminalIme: noop,
    agentNewline: () => null,
    onFocus: noop,
    ResizeObserver: class { observe() {} disconnect() {} },
    cjkWordAt: (_cells, col) => ({ x: col, len: 3 }),
  };
  const Pane = vm.runInNewContext(paneClassSource + '\nTerminalPane', sandbox);

  const paneAEl = dom.document.createElement('div');
  paneAEl.className = 'pane pane-term';
  const hostA = dom.document.createElement('div');
  hostA.className = 'xterm-host';
  const screenA = dom.document.createElement('div');
  screenA.className = 'xterm-screen';
  screenA.getBoundingClientRect = () => ({ left: 0, top: 0, width: 200, height: 100 });
  hostA.append(screenA);
  paneAEl.append(hostA);

  const paneBEl = dom.document.createElement('div');
  paneBEl.className = 'pane pane-term';
  const hostB = dom.document.createElement('div');
  hostB.className = 'xterm-host';
  const textInB = dom.document.createTextNode('sibling text');
  hostB.append(textInB);
  paneBEl.append(hostB);

  const edgeOuter = dom.document.createElement('div');
  edgeOuter.className = 'term-body';
  edgeOuter.append(paneAEl, paneBEl);
  dom.document.body.append(edgeOuter);

  const selectionService = {
    shouldForceSelection: (e) => (isMac ? !!e.altKey : !!e.shiftKey),
    _removeMouseDownListeners() { removedListeners++; },
  };
  let hasSel = true;
  const term = {
    cols: 20, rows: 5,
    hasSelection: () => hasSel,
    getSelectionPosition: () => ({ start: { x: 1, y: 0 }, end: { x: 5, y: 0 } }),
    select(x, row, len) { cjkSelected = { x, row, len }; },
    buffer: {
      active: {
        viewportY: 0,
        getNullCell: () => ({ getChars: () => '中', getWidth: () => 2 }),
        getLine: () => ({ getCell: () => ({ getChars: () => '中', getWidth: () => 2 }) }),
      },
    },
    _core: {
      coreMouseService: { areMouseEventsActive: mouseReporting },
      _selectionService: selectionService,
      _coreBrowserService: { onDprChange: () => ({ dispose: noop }) },
      _charSizeService: { hasValidSize: true },
      optionsService: { onMultipleOptionChange: () => ({ dispose: noop }) },
      _register: (d) => d,
    },
    open(host) {
      const termEl = dom.document.createElement('div');
      termEl.className = 'xterm';
      // Simulate xterm's own mousedown listener calling stopPropagation during forced selection.
      termEl.addEventListener('mousedown', (e) => {
        if (mouseReporting && selectionService.shouldForceSelection(e)) e.stopPropagation();
      });
      host.append(termEl);
      this.element = termEl;
      this.textarea = dom.document.createElement('textarea');
    },
  };

  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    id: 'a', key: 'terminal:a', el: paneAEl, host: hostA, term,
    info: { alive: true },
    label: () => 'a',
    refit: noop,
    onKey: () => false,
    copyOnSelect() { copies++; },
  });

  return {
    dom, p, paneAEl, hostA, screenA, paneBEl, hostB, textInB, edgeOuter, term,
    setHasSel(v) { hasSel = v; },
    getCopies: () => copies,
    getRemovedListeners: () => removedListeners,
    getCjkSelected: () => cjkSelected,
  };
}

test('UX-39: dragging outside host (edge/autoscroll) and grazing a sibling pane mid-drag still copies on release', () => {
  const f = dragFixture();
  f.p.startPointerDrag({ target: f.screenA, clientX: 10, clientY: 10, detail: 1 });
  // Graze sibling pane B while mouse button 1 is held -> must NOT abort selection.
  f.dom.dispatch(f.hostB, 'mousemove', { buttons: 1, clientX: 250, clientY: 20 });
  assert.equal(f.p.pointerSelecting, true, 'grazing sibling pane mid-drag must keep selection active');
  assert.equal(f.getRemovedListeners(), 0);

  // Release outside host (on outer terminal area, not inside pane B) -> copies!
  f.dom.dispatch(f.edgeOuter, 'mouseup', { button: 0, clientX: 5, clientY: 120 });
  assert.equal(f.getCopies(), 1, 'edge/outside-host mouseup must trigger copyOnSelect');
  assert.equal(f.p.pointerHeld, false);
  assert.equal(f.getRemovedListeners(), 1, 'outside-host release detaches xterm drag listeners');
});

test('UX-39: releasing inside a sibling split pane (including on a Text node) suppresses copy and detaches drag', () => {
  const f = dragFixture();
  f.p.startPointerDrag({ target: f.screenA, clientX: 10, clientY: 10, detail: 1 });
  f.dom.dispatch(f.hostB, 'mousemove', { buttons: 1, clientX: 250, clientY: 20 });
  // Release on a Text node inside sibling pane B.
  f.dom.dispatch(f.textInB, 'mouseup', { button: 0, clientX: 250, clientY: 20 });
  assert.equal(f.getCopies(), 0, 'releasing inside another pane must never copy');
  assert.equal(f.p.pointerHeld, false);
  assert.equal(f.p.pointerSelecting, false);
  assert.equal(f.getRemovedListeners(), 1);
});

test('UX-39: Document target on mouseup and plain clicks without drag behave safely', () => {
  const f = dragFixture();
  // Document target on mouseup (edge release) copies cleanly without throwing.
  f.p.startPointerDrag({ target: f.screenA, clientX: 10, clientY: 10, detail: 1 });
  f.dom.dispatch(f.screenA, 'mousemove', { buttons: 1, clientX: 50, clientY: 10 });
  f.dom.dispatch(f.dom.document, 'mouseup', { button: 0, clientX: 50, clientY: 10 });
  assert.equal(f.getCopies(), 1);

  // Plain single click without moving or changing selection does NOT copy.
  f.p.startPointerDrag({ target: f.screenA, clientX: 10, clientY: 10, detail: 1 });
  f.dom.dispatch(f.screenA, 'mouseup', { button: 0, clientX: 10, clientY: 10 });
  assert.equal(f.getCopies(), 1, 'plain click without drag/selection change must not copy');
});

test('UX-39: CJK double-click via term.element listener works in mouse-reporting TUIs for Mac Alt and non-Mac Shift', () => {
  for (const [isMac, mod] of [[true, { altKey: true }], [false, { shiftKey: true }]]) {
    const f = dragFixture({ isMac, mouseReporting: true });
    f.p.openTerm();
    // Without forced-selection modifier: blocked in mouse-reporting TUI.
    f.dom.dispatch(f.term.element, 'mousedown', { button: 0, detail: 2, clientX: 45, clientY: 10, bubbles: true });
    assert.equal(f.getCjkSelected(), null, 'plain dblclick stays with mouse-reporting TUI');

    // With forced-selection modifier: even though xterm stops propagation on term.element,
    // our listener attached directly on term.element still runs and narrows the CJK word!
    f.dom.dispatch(f.term.element, 'mousedown', { button: 0, detail: 2, clientX: 45, clientY: 10, bubbles: true, ...mod });
    assert.deepEqual(f.getCjkSelected(), { x: 4, row: 0, len: 3 }, `forced CJK dblclick works for isMac=${isMac}`);
  }
});
