import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import * as tabdragModel from '../../js/tabdrag-model.js';
import { sessionDropHostMatches } from '../../js/session-drop-model.js';
import { removeEven } from '../../js/split-model.js';

const jsRoot = fileURLToPath(new URL('../../js/', import.meta.url));
const stripModule = (src) => src
  .replace(/^import .*;\n/gm, '')
  .replace(/^export \{[^}]+\} from .*;\n/gm, '')
  .replace(/^export /gm, '');

class MockClassList {
  constructor(el) {
    this.el = el;
    this.set = new Set();
    this.addCalls = 0;
    this.removeCalls = 0;
  }
  add(...names) {
    this.addCalls++;
    for (const n of names) if (n) this.set.add(n);
  }
  remove(...names) {
    this.removeCalls++;
    for (const n of names) this.set.delete(n);
  }
  contains(name) { return this.set.has(name); }
}

class MockElement {
  constructor(tag, { classes = [], dataset = {}, rect = null } = {}) {
    this.tagName = tag;
    this.classList = new MockClassList(this);
    for (const c of classes) this.classList.set.add(c);
    this.dataset = { ...dataset };
    this.attrs = {};
    this.children = [];
    this.parentNode = null;
    this._connected = false;
    this._rect = rect || { left: 0, top: 0, width: 100, height: 30, right: 100, bottom: 30 };
    this._scrollLeft = 0;
    this.scrollWidth = 100;
    this.clientWidth = 100;
    this.listeners = new Map();
    this.captured = [];
    this.stats = { rectReads: 0, qsaCalls: 0, qsCalls: 0, styleWrites: 0, scrollLeftWrites: 0 };
    this._styleStore = {};
    this.style = new Proxy(this._styleStore, {
      set: (target, prop, value) => {
        this.stats.styleWrites++;
        target[prop] = value;
        return true;
      },
    });
  }
  get scrollLeft() { return this._scrollLeft; }
  set scrollLeft(v) {
    this.stats.scrollLeftWrites++;
    const max = Math.max(0, this.scrollWidth - this.clientWidth);
    this._scrollLeft = Math.max(0, Math.min(max, v));
  }
  get isConnected() {
    if (this._connected) return true;
    return !!this.parentNode && this.parentNode.isConnected;
  }
  set isConnected(v) { this._connected = !!v; }
  get lastElementChild() { return this.children[this.children.length - 1] || null; }
  get previousElementSibling() {
    if (!this.parentNode) return null;
    const idx = this.parentNode.children.indexOf(this);
    return idx > 0 ? this.parentNode.children[idx - 1] : null;
  }
  appendChild(child) {
    if (child.parentNode) child.remove();
    child.parentNode = this;
    this.children.push(child);
    return child;
  }
  remove() {
    if (!this.parentNode) return;
    const idx = this.parentNode.children.indexOf(this);
    if (idx >= 0) this.parentNode.children.splice(idx, 1);
    this.parentNode = null;
  }
  getBoundingClientRect() {
    this.stats.rectReads++;
    if (typeof this._rect === 'function') return this._rect();
    return { ...this._rect };
  }
  setPointerCapture(id) { this.captured.push(id); }
  closest() { return null; }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(fn);
  }
  removeEventListener(type, fn) {
    this.listeners.get(type)?.delete(fn);
  }
  dispatchEvent(ev) {
    for (const fn of [...(this.listeners.get(ev.type) || [])]) fn(ev);
  }
  querySelectorAll(sel) {
    this.stats.qsaCalls++;
    if (sel === '.tab') return this.children.filter((c) => c.classList.contains('tab'));
    if (sel === '.tab.tab-dragging') return this.children.filter((c) => c.classList.contains('tab') && c.classList.contains('tab-dragging'));
    if (sel === '.tab:not(.tab-dragging)') return this.children.filter((c) => c.classList.contains('tab') && !c.classList.contains('tab-dragging'));
    if (sel === '.drop-before, .drop-after') return this.children.filter((c) => c.classList.contains('drop-before') || c.classList.contains('drop-after'));
    return [];
  }
  querySelector(sel) {
    this.stats.qsCalls++;
    const m = sel.match(/^\.tab\[data-tab="([^"]+)"\]$/);
    if (m) return this.children.find((c) => c.classList.contains('tab') && c.dataset.tab === m[1]) || null;
    return null;
  }
}

async function createDragHarness({ withMutationObserver = true, scrollWidth = 300, clientWidth = 300 } = {}) {
  const windowListeners = new Map();
  const mockWindow = {
    addEventListener(type, fn) {
      if (!windowListeners.has(type)) windowListeners.set(type, new Set());
      windowListeners.get(type).add(fn);
    },
    removeEventListener(type, fn) {
      windowListeners.get(type)?.delete(fn);
    },
    dispatchEvent(ev) {
      for (const fn of [...(windowListeners.get(ev.type) || [])]) fn(ev);
    },
    listenerCount(type) { return windowListeners.get(type)?.size || 0; },
  };
  const docListeners = new Map();
  const body = new MockElement('body');
  body.isConnected = true;
  const mockDocument = {
    body,
    activeElement: body,
    contains: (node) => !!node?.isConnected,
    addEventListener(type, fn) {
      if (!docListeners.has(type)) docListeners.set(type, new Set());
      docListeners.get(type).add(fn);
    },
    removeEventListener(type, fn) {
      docListeners.get(type)?.delete(fn);
    },
    listenerCount(type) { return docListeners.get(type)?.size || 0; },
  };

  const observers = [];
  class MockMutationObserver {
    constructor(cb) {
      this.cb = cb;
      this.target = null;
      this.options = null;
      this.disconnected = false;
      observers.push(this);
    }
    observe(target, options) {
      this.target = target;
      this.options = { ...options };
      this.disconnected = false;
    }
    disconnect() {
      this.disconnected = true;
    }
    trigger(records = [{}]) {
      if (!this.disconnected) this.cb(records, this);
    }
  }

  const h = (spec, attrs = {}) => {
    const [tag, ...classes] = spec.split('.');
    const el = new MockElement(tag || 'div', { classes });
    for (const [k, v] of Object.entries(attrs || {})) el.attrs[k] = v;
    return el;
  };
  const bus = { emit() {} };
  const app = { wsId: 'ws-1' };
  let tabsEl = new MockElement('div', {
    classes: ['tabs'],
    rect: { left: 0, top: 0, width: clientWidth, height: 32, right: clientWidth, bottom: 32 },
  });
  tabsEl.isConnected = true;
  tabsEl.scrollWidth = scrollWidth;
  tabsEl.clientWidth = clientWidth;

  const makeTabEl = (id, contentLeft, width = 100) => {
    const el = new MockElement('div', {
      classes: ['tab'],
      dataset: { tab: id },
      rect: () => {
        const left = contentLeft - tabsEl.scrollLeft;
        return { left, top: 0, width, height: 32, right: left + width, bottom: 32 };
      },
    });
    tabsEl.appendChild(el);
    return el;
  };

  const tabEls = [
    makeTabEl('t1', 0, 100),
    makeTabEl('t2', 100, 100),
    makeTabEl('t3', 200, 100),
  ];

  const paneA = {
    key: 'terminal:a', ctx: 'ctx-1', hostID: 'h1',
    el: new MockElement('div', { rect: { left: 0, top: 40, width: 300, height: 200, right: 300, bottom: 240 } }),
  };
  const paneB = {
    key: 'terminal:b', ctx: 'ctx-1', hostID: 'h1',
    el: new MockElement('div', { rect: { left: 300, top: 40, width: 300, height: 200, right: 600, bottom: 240 } }),
  };
  const tabObjs = [
    { id: 't1', tree: { k: 'terminal', id: 'a' }, focus: 'terminal:a' },
    { id: 't2', tree: { k: 'terminal', id: 'b' }, focus: 'terminal:b' },
    { id: 't3', tree: { k: 'terminal', id: 'c' }, focus: 'terminal:c' },
  ];
  const ctxState = { tabs: tabObjs, active: 't2' };
  const panesMap = new Map([
    ['terminal:a', paneA],
    ['terminal:b', paneB],
    ['terminal:c', { key: 'terminal:c', ctx: 'ctx-1', hostID: 'h1', el: new MockElement('div') }],
  ]);

  const reorders = [];
  const context = vm.createContext({
    console,
    performance,
    CSS: { escape: (s) => String(s) },
    window: mockWindow,
    document: mockDocument,
    getSelection: () => ({ removeAllRanges() {} }),
    ...(withMutationObserver ? { MutationObserver: MockMutationObserver } : {}),
    h, bus,
    activeHostID: () => 'h1',
    app, saveUiNow: () => {}, ctxUi: () => ctxState,
    dragStarted: () => {},
    ...tabdragModel,
    sessionDropHostMatches,
    toast: () => {},
    removeEven,
  });

  const pointerSrc = await fs.readFile(jsRoot + 'pointer-drag.js', 'utf8');
  const dragSrc = await fs.readFile(jsRoot + 'terminal-drag.js', 'utf8');
  Object.assign(context, vm.runInContext(`(() => { ${stripModule(pointerSrc)}; return { trackPointer }; })()`, context, { filename: 'pointer-drag.js' }));
  const { createDragController } = vm.runInContext(`(() => { ${stripModule(dragSrc)}; return { createDragController }; })()`, context, { filename: 'terminal-drag.js' });

  let currentTabsEl = tabsEl;
  const ctrl = createDragController({
    getTabsEl: () => currentTabsEl,
    cur: () => 'ctx-1',
    T: () => ctxState,
    activeTab: () => ctxState.tabs.find((t) => t.id === ctxState.active) || null,
    tabPanes: (tab) => {
      if (!tab) return [];
      const out = [];
      const walk = (n) => {
        if (!n) return;
        if (n.k) { const p = panesMap.get(`${n.k}:${n.id}`); if (p) out.push(p); }
        else { walk(n.a); walk(n.b); }
      };
      walk(tab.tree);
      return out;
    },
    tabOf: (_ctx, key) => ctxState.tabs.find((t) => {
      const has = (n) => !n ? false : n.k ? `${n.k}:${n.id}` === key : has(n.a) || has(n.b);
      return has(t.tree);
    }) || null,
    panes: panesMap,
    paneKey: (leaf) => `${leaf.k}:${leaf.id}`,
    termKey: (id) => `terminal:${id}`,
    leafKeys: (n) => !n ? [] : n.k ? [`${n.k}:${n.id}`] : [...(n.a ? [`${n.a.k}:${n.a.id}`] : []), ...(n.b ? [`${n.b.k}:${n.b.id}`] : [])],
    focusedPane: () => paneB,
    reorderTab: (tab, at) => reorders.push({ id: tab.id, at }),
    renderContext: () => {},
    activate: (id) => { ctxState.active = id; },
    focusActive: () => {},
    stopBroadcast: () => {},
    reconcileBroadcast: () => {},
    applyBroadcast: () => {},
  });

  return {
    ctrl, tabsEl, tabEls, tabObjs, ctxState, paneA, paneB, body,
    mockWindow, mockDocument, observers, reorders, makeTabEl,
    setTabsEl: (el) => { currentTabsEl = el; },
  };
}

test('showTabDrop memoizes unchanged strip and pane targets with zero DOM mutations', async () => {
  const h = await createDragHarness();
  const [t1, t2, t3] = h.tabEls;

  // Strip beforeId target: first call queries once and marks t2
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: 't2' });
  assert.equal(t2.classList.contains('drop-before'), true);
  assert.equal(h.tabsEl.stats.qsaCalls, 0);
  const qsAfterFirst = h.tabsEl.stats.qsCalls;
  const addAfterFirst = t2.classList.addCalls;
  const remAfterFirst = t2.classList.removeCalls;

  // Repeated identical strip target hits fast path: zero queries, zero classList mutations
  for (let i = 0; i < 20; i++) h.ctrl.showTabDrop({ kind: 'strip', beforeId: 't2' });
  assert.equal(h.tabsEl.stats.qsaCalls, 0);
  assert.equal(h.tabsEl.stats.qsCalls, qsAfterFirst);
  assert.equal(t2.classList.addCalls, addAfterFirst);
  assert.equal(t2.classList.removeCalls, remAfterFirst);

  // Strip beforeId === null marks last non-dragging tab (t3) in O(1) without querySelectorAll
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: null });
  assert.equal(t2.classList.contains('drop-before'), false);
  assert.equal(t3.classList.contains('drop-after'), true);
  assert.equal(h.tabsEl.stats.qsaCalls, 0);

  // Appending a new tab t4 updates .drop-after to t4; removing t4 returns it to t3
  const t4 = h.makeTabEl('t4', 300, 100);
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: null });
  assert.equal(t3.classList.contains('drop-after'), false);
  assert.equal(t4.classList.contains('drop-after'), true);
  assert.equal(h.tabsEl.stats.qsaCalls, 0);

  t4.remove();
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: null });
  assert.equal(t3.classList.contains('drop-after'), true);
  assert.equal(h.tabsEl.stats.qsaCalls, 0);

  // Disconnected markedTabEl recovers cleanly when replaced by a new element with same data-tab
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: 't1' });
  assert.equal(t1.classList.contains('drop-before'), true);
  t1.remove();
  const replacementT1 = h.makeTabEl('t1', 0, 100);
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: 't1' });
  assert.equal(replacementT1.classList.contains('drop-before'), true);

  // Pane target memoizes identical box with zero style writes
  const box = { left: 300, top: 40, width: 150, height: 200 };
  h.ctrl.showTabDrop({ kind: 'pane', key: 'terminal:b', edge: 'left', box });
  const mark = h.body.children.find((c) => c.classList.contains('pane-drop'));
  assert.ok(mark);
  assert.equal(replacementT1.classList.contains('drop-before'), false);
  const writesAfterFirst = mark.stats.styleWrites;
  for (let i = 0; i < 20; i++) {
    h.ctrl.showTabDrop({ kind: 'pane', key: 'terminal:b', edge: 'left', box: { ...box } });
  }
  assert.equal(mark.stats.styleWrites, writesAfterFirst);

  // showSessionDrop(null) when getTabsEl() is null clears pane mark and memoized state
  h.setTabsEl(null);
  h.ctrl.showSessionDrop(null);
  assert.equal(h.body.children.find((c) => c.classList.contains('pane-drop')), undefined);
  // Restoring tabsEl and passing same box recreates mark cleanly (proving lastDropBox was reset)
  h.setTabsEl(h.tabsEl);
  h.ctrl.showSessionDrop({ kind: 'pane', key: 'terminal:b', edge: 'left', box });
  assert.ok(h.body.children.find((c) => c.classList.contains('pane-drop')));
  h.ctrl.showTabDrop(null);
});

test('startTabDrag caches geometry across pointermove, tracks scrollLeft delta, invalidates on resize/DOM mutation, and cleans up', async () => {
  const h = await createDragHarness({ scrollWidth: 500, clientWidth: 200 });
  const [t1, t2, t3] = h.tabEls;
  const tab1 = h.tabObjs[0];

  // Pointerdown does not instantiate geometry cache or MutationObserver before slop
  h.ctrl.startTabDrag({ button: 0, pointerId: 1, clientX: 50, clientY: 15, target: t1 }, t1, tab1);
  assert.equal(h.observers.length, 0);
  assert.equal(h.mockWindow.listenerCount('resize'), 0);

  // Sub-slop move does nothing
  t1.dispatchEvent({ type: 'pointermove', clientX: 52, clientY: 15 });
  assert.equal(h.observers.length, 0);
  assert.equal(h.tabsEl.stats.rectReads, 0);

  // Past slop triggers single measurement pass
  t1.dispatchEvent({ type: 'pointermove', clientX: 120, clientY: 15 });
  assert.equal(h.observers.length, 1);
  assert.equal(h.observers[0].options.childList, true);
  assert.equal(h.observers[0].options.subtree, true);
  assert.equal(h.observers[0].options.characterData, true);
  assert.equal(h.observers[0].options.attributes, undefined);
  assert.equal(h.tabsEl.stats.rectReads, 1);
  assert.equal(t2.stats.rectReads, 1);
  assert.equal(t3.stats.rectReads, 1);
  assert.equal(t1.stats.rectReads, 0, 'excluded dragged tab is not measured');
  assert.equal(h.paneB.el.stats.rectReads, 0, 'pane geometry is not measured during strip-only drag');
  assert.equal(t2.classList.contains('drop-before'), true);

  // Many subsequent pointermoves across the strip incur zero additional getBoundingClientRect() calls
  for (let x = 125; x <= 170; x += 5) {
    t1.dispatchEvent({ type: 'pointermove', clientX: x, clientY: 15 });
  }
  assert.equal(h.tabsEl.stats.rectReads, 1);
  assert.equal(t2.stats.rectReads, 1);
  assert.equal(t3.stats.rectReads, 1);
  assert.equal(t3.classList.contains('drop-before'), true);

  // Auto-scroll near right edge (x = 190 > 200 - 24) shifts scrollLeft by +12 per move
  // t3 was at [200..300] (mid 250). With x=190 and scroll=60 -> x + scroll = 250; at scroll=72 -> 262 > 250 -> after t3
  for (let i = 0; i < 6; i++) {
    t1.dispatchEvent({ type: 'pointermove', clientX: 190, clientY: 15 });
  }
  assert.equal(h.tabsEl.scrollLeft, 72);
  assert.equal(h.tabsEl.stats.rectReads, 1, 'auto-scroll uses scrollLeft delta without re-measuring');
  assert.equal(t3.classList.contains('drop-after'), true);

  // Moving into pane area lazily measures active tab pane once, then reuses across moves
  t1.dispatchEvent({ type: 'pointermove', clientX: 320, clientY: 100 });
  assert.equal(h.paneB.el.stats.rectReads, 1);
  t1.dispatchEvent({ type: 'pointermove', clientX: 325, clientY: 110 });
  t1.dispatchEvent({ type: 'pointermove', clientX: 580, clientY: 120 });
  assert.equal(h.paneB.el.stats.rectReads, 1);

  // Resize invalidates both strip and pane caches
  h.mockWindow.dispatchEvent({ type: 'resize' });
  t1.dispatchEvent({ type: 'pointermove', clientX: 580, clientY: 120 });
  assert.equal(h.tabsEl.stats.rectReads, 2);
  assert.equal(h.paneB.el.stats.rectReads, 2);

  // MutationObserver childList/characterData invalidates stripCache only (not paneCache)
  h.observers[0].trigger();
  t1.dispatchEvent({ type: 'pointermove', clientX: 580, clientY: 120 });
  assert.equal(h.tabsEl.stats.rectReads, 3);
  assert.equal(h.paneB.el.stats.rectReads, 2);

  // pointerup cleans up resize listener and disconnects MutationObserver
  t1.dispatchEvent({ type: 'pointerup', clientX: 190, clientY: 15 });
  assert.equal(h.observers[0].disconnected, true);
  assert.equal(h.mockWindow.listenerCount('resize'), 0);
  assert.equal(h.mockWindow.listenerCount('blur'), 0);
  assert.equal(h.mockDocument.listenerCount('selectstart'), 0);
});

for (const endEvent of ['pointercancel', 'blur']) {
  test(`startRowDrag caches geometry, prevents self-drop, and cleans up on ${endEvent}`, async () => {
    const h = await createDragHarness({ scrollWidth: 400, clientWidth: 200 });
    const rowEl = new MockElement('div', { dataset: { ws: 'ws-1' } });
    // Drag terminal:b (which is alone in t2, and is also the active tab's pane)
    const started = h.ctrl.startRowDrag({ button: 0, pointerId: 2, clientX: 10, clientY: 80, target: rowEl }, rowEl, 'b');
    assert.equal(started, true);

    rowEl.dispatchEvent({ type: 'pointermove', clientX: 120, clientY: 15 });
    assert.equal(h.tabsEl.stats.rectReads, 1);
    assert.equal(h.tabEls[1].classList.contains('tab-dragging'), true);
    assert.equal(h.tabEls[1].stats.rectReads, 0, 'solo tab of dragged row is excluded');

    // Repeated strip moves do not re-measure
    for (let i = 0; i < 10; i++) rowEl.dispatchEvent({ type: 'pointermove', clientX: 130 + i, clientY: 15 });
    assert.equal(h.tabsEl.stats.rectReads, 1);

    // Dragging over its own pane (terminal:b) returns null target and does not show pane-drop
    rowEl.dispatchEvent({ type: 'pointermove', clientX: 350, clientY: 100 });
    assert.equal(h.paneB.el.stats.rectReads, 1);
    assert.equal(h.body.children.find((c) => c.classList.contains('pane-drop')), undefined);

    if (endEvent === 'blur') h.mockWindow.dispatchEvent({ type: 'blur' });
    else rowEl.dispatchEvent({ type: endEvent });

    assert.equal(h.observers[0].disconnected, true);
    assert.equal(h.mockWindow.listenerCount('resize'), 0);
    assert.equal(h.mockWindow.listenerCount('blur'), 0);
    assert.equal(h.mockDocument.listenerCount('selectstart'), 0);
    assert.equal(h.tabEls[1].classList.contains('tab-dragging'), false);
  });
}

test('works cleanly in non-browser environments without MutationObserver or lastElementChild', async () => {
  const h = await createDragHarness({ withMutationObserver: false });
  const [t1, t2, t3] = h.tabEls;
  // Simulate a minimal mock tabsEl lacking lastElementChild
  const minimalTabs = {
    scrollLeft: 0, scrollWidth: 300, clientWidth: 300,
    getBoundingClientRect: () => h.tabsEl.getBoundingClientRect(),
    querySelectorAll: (sel) => h.tabsEl.querySelectorAll(sel),
    querySelector: (sel) => h.tabsEl.querySelector(sel),
  };
  h.setTabsEl(minimalTabs);
  h.ctrl.showTabDrop({ kind: 'strip', beforeId: null });
  assert.equal(t3.classList.contains('drop-after'), true);

  h.ctrl.startTabDrag({ button: 0, pointerId: 3, clientX: 50, clientY: 15, target: t1 }, t1, h.tabObjs[0]);
  t1.dispatchEvent({ type: 'pointermove', clientX: 120, clientY: 15 });
  assert.equal(t2.classList.contains('drop-before'), true);
  t1.dispatchEvent({ type: 'pointerup', clientX: 120, clientY: 15 });
  assert.equal(h.mockWindow.listenerCount('resize'), 0);
});

test('WTC-02: sessionDropTarget caches strip/pane rects per drag session and disposes when drag ends', async () => {
  const h = await createDragHarness();
  h.body.classList.add('tab-drag');
  // 20 consecutive dragover queries across strip & panes should measure rects only once.
  for (let i = 0; i < 10; i++) {
    const t = h.ctrl.sessionDropTarget('h1', 40 + i * 5, 15);
    assert.equal(t?.kind, 'strip');
    h.ctrl.showSessionDrop(t);
  }
  for (let i = 0; i < 10; i++) {
    const t = h.ctrl.sessionDropTarget('h1', 350 + i * 2, 120);
    assert.equal(t?.kind, 'pane');
    h.ctrl.showSessionDrop(t);
  }
  // Brief pass over empty area during drag keeps cache alive while body.tab-drag is active.
  const none = h.ctrl.sessionDropTarget('h1', 900, 900);
  assert.equal(none, null);
  h.ctrl.showSessionDrop(none);
  const again = h.ctrl.sessionDropTarget('h1', 355, 120);
  assert.equal(again?.kind, 'pane');
  assert.equal(h.tabsEl.stats.rectReads, 1, 'strip rect read once across entire session drag');
  assert.equal(h.tabEls[0].stats.rectReads, 1, 'tab rects read once across entire session drag');
  assert.equal(h.paneB.el.stats.rectReads, 1, 'pane rects read once across entire session drag');
  assert.equal(h.mockWindow.listenerCount('resize'), 1);

  // Ending the drag clears tab-drag and disposes session drag geometry cleanly.
  h.body.classList.remove('tab-drag');
  h.ctrl.showSessionDrop(null);
  assert.equal(h.mockWindow.listenerCount('resize'), 0, 'resize listener disposed on drag end');
  assert.equal(h.observers[0].disconnected, true, 'MutationObserver disposed on drag end');
});
