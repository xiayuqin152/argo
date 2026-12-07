import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/browser-model.js';

const source = fs.readFileSync(new URL('../../js/browser.js', import.meta.url), 'utf8');

function section(start, end) {
  const i = source.indexOf(start);
  const j = source.indexOf(end, i);
  assert.ok(i >= 0 && j > i, `missing section: ${start}`);
  return source.slice(i, j);
}

test('BUG-05: openRemoteChooser routes cancel/answer and browse calls to originating ev.hostID/ev.ws after host switch', async () => {
  const posted = [];
  const browsed = [];
  let resolveModal;
  const fakeEl = () => ({
    textContent: '',
    replaceChildren() {},
  });
  const ctx = vm.createContext({
    app: { wsId: 'ws-a', ws: { roots: [{ path: '/repo-a' }] } },
    workspace: 'ws-a',
    workspaceHost: 'host-a',
    activeHostID: () => ctx.workspaceHost,
    M,
    h: () => fakeEl(),
    icon: () => '',
    apiFor: (hostID) => ({
      browse: async (p, opts) => {
        browsed.push({ hostID, p, opts });
        return { path: p, parent: '/', entries: [] };
      },
    }),
    modal: () => new Promise((r) => { resolveModal = r; }),
    nativeAction: (m) => { posted.push(JSON.parse(JSON.stringify(m))); return true; },
    nativeBrowser: () => { throw new Error('must not stamp reply with active host'); },
    groupCloseRequests: new Map(),
    multiHost: () => false,
    hostView: () => null,
    toast() {},
    deadFocus: () => false,
    focusCurrent() {},
    document: { activeElement: null },
  });
  vm.runInContext(section('async function openRemoteChooser(', '\n// FT46-02:'), ctx);
  vm.runInContext(section('export function onNativeBrowser(', '\nexport const paneCount').replace('export ', ''), ctx);

  // (a) Open chooser on host-a/ws-a, then switch active host to host-b/ws-b before modal closes.
  const ok = ctx.onNativeBrowser({ type: 'remoteChooser', hostID: 'host-a', ws: 'ws-a', id: 'rc-1', multiple: false });
  assert.equal(ok, true);
  assert.equal(browsed.length, 1);
  assert.equal(browsed[0].hostID, 'host-a');

  ctx.workspaceHost = 'host-b';
  ctx.workspace = 'ws-b';
  ctx.app.wsId = 'ws-b';
  resolveModal(null);
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(posted, [{ type: 'browser', hostID: 'host-a', ws: 'ws-a', op: 'remoteChooser', id: 'rc-1', cancel: true }]);

  // (b) Incoming cross-host remoteChooser cancels back to ev.hostID/ev.ws before active-host filter drops it.
  posted.length = 0;
  const crossOk = ctx.onNativeBrowser({ type: 'remoteChooser', hostID: 'host-a', ws: 'ws-a', id: 'rc-2', multiple: false });
  assert.equal(crossOk, true);
  assert.deepEqual(posted, [{ type: 'browser', hostID: 'host-a', ws: 'ws-a', op: 'remoteChooser', id: 'rc-2', cancel: true }]);
});

test('BUG-08: Tab and Shift+Tab enter addr without bouncing while programmatic focus still bounces to findUI.input', async () => {
  const docListeners = new Map();
  const addrListeners = new Map();
  let focused = null;
  const addr = {
    addEventListener: (type, fn) => {
      if (!addrListeners.has(type)) addrListeners.set(type, []);
      addrListeners.get(type).push(fn);
    },
    focus() {
      focused = addr;
      for (const fn of addrListeners.get('focus') || []) fn();
    },
  };
  const findInput = {
    focus() { focused = findInput; },
  };
  const ctx = vm.createContext({
    document: {
      addEventListener: (type, fn) => {
        if (!docListeners.has(type)) docListeners.set(type, []);
        docListeners.get(type).push(fn);
      },
    },
    setTimeout,
    clearTimeout,
  });
  vm.runInContext(section('let keyboardTabFocus = false;', '\nlet raf = 0;'), ctx);
  const focusGuard = section('    ensureKeyboardTabWatch();', '\n    // The standard IME order');
  const pane = { addr, findUI: { state: { open: true }, input: findInput } };
  ctx.pane = pane;
  vm.runInContext(`(function(){ ${focusGuard} }).call(pane);`, ctx);

  // Programmatic/implicit focus while find bar is open bounces back to findInput (S1 preserved).
  addr.focus();
  assert.equal(focused, findInput, 'programmatic focus bounces to findUI.input');

  // Shift+Tab keydown marks keyboard Tab focus and lets addr keep focus.
  for (const fn of docListeners.get('keydown') || []) fn({ key: 'Tab', shiftKey: true, metaKey: false, ctrlKey: false, altKey: false });
  addr.focus();
  assert.equal(focused, addr, 'Shift+Tab focuses addr without bouncing back');

  // Flag is consumed immediately, so a subsequent implicit focus still bounces.
  addr.focus();
  assert.equal(focused, findInput, 'consumed Tab flag does not weaken S1 guard');

  // Forward Tab keydown also lets addr keep focus.
  for (const fn of docListeners.get('keydown') || []) fn({ key: 'Tab', shiftKey: false, metaKey: false, ctrlKey: false, altKey: false });
  addr.focus();
  assert.equal(focused, addr, 'forward Tab focuses addr without skipping it');

  // Ctrl+Tab / Meta+Tab do not enable Tab focus.
  for (const fn of docListeners.get('keydown') || []) fn({ key: 'Tab', shiftKey: false, metaKey: true, ctrlKey: false, altKey: false });
  addr.focus();
  assert.equal(focused, findInput, 'chorded Meta+Tab does not bypass S1 guard');
});

test('WPBV-01: mainMo and overlayMo ignore isolated panel subtrees while preserving layout and overlay popups', () => {
  const observers = [];
  let scheduled = 0;
  let published = 0;
  let subtreeScans = 0;

  class FakeNode {
    constructor(classes = [], parent = null, { overlay = false, childCount = 0 } = {}) {
      this.nodeType = 1;
      this.classes = new Set(classes);
      this.parentElement = parent;
      this.overlay = overlay;
      this.childElementCount = childCount;
      this.attrs = {};
    }
    matches(selector) {
      return selector.split(',').some((part) => {
        const s = part.trim();
        if (s === '[data-native-overlay]') return this.overlay;
        if (s === '.pane:not(.bw-pane)') return this.classes.has('pane') && !this.classes.has('bw-pane');
        if (s.startsWith('.')) return this.classes.has(s.slice(1));
        return false;
      });
    }
    closest(selector) {
      for (let cur = this; cur; cur = cur.parentElement) if (cur.matches(selector)) return cur;
      return null;
    }
    hasAttribute(name) { return name === 'data-native-overlay' && this.overlay; }
    getAttribute(name) { return this.attrs[name] ?? null; }
    querySelector(sel) { if (sel === '[data-native-overlay]') subtreeScans++; return null; }
  }

  class Observer {
    constructor(cb) { this.cb = cb; this.targets = []; observers.push(this); }
    observe(target, opts) { this.targets.push({ target, opts }); }
    disconnect() { this.targets = []; }
  }

  const ctx = vm.createContext({
    MutationObserver: Observer,
    ResizeObserver: Observer,
    document: { body: new FakeNode(['body']), querySelectorAll: () => [] },
    count() {},
    scheduleFrames: () => { scheduled++; },
    publishOverlay: () => { published++; },
    hasNativePane: () => true,
    publishBrowserDark() {},
    ensureKeyboardTabWatch() {},
    watchMain() { ctx.syncOverlayWatch(); },
  });
  const initBody = section('  const ISOLATED_SUBTREE =', '\n  // A popup\'s input or first item');
  vm.runInContext(`var mainMo, readOverlayRoots, syncOverlayWatch;\n${initBody}`, ctx);
  const [mainMo, , , overlayMo] = observers;
  assert.ok(mainMo && overlayMo);

  // Isolated subtrees trigger 0 scheduleFrames() and 0 overlay subtree scans.
  for (const cls of ['tabbar', 'tabs', 'ahp-list', 'chat-list', 'sb-tree', 'files-list', 'file-code', 'file-markdown', 'vault-list', 'sv-list', 'wt-scroll']) {
    const container = new FakeNode([cls]);
    const inner = new FakeNode(['row'], container, { childCount: 3 });
    mainMo.cb([{ type: 'childList', target: container, addedNodes: [inner], removedNodes: [] }]);
    mainMo.cb([{ type: 'attributes', target: inner, attributeName: 'class', oldValue: 'old' }]);
    overlayMo.cb([{ type: 'childList', target: container, addedNodes: [inner], removedNodes: [] }]);
    overlayMo.cb([{ type: 'childList', target: inner, addedNodes: [inner], removedNodes: [] }]);
  }
  assert.equal(scheduled, 0, 'isolated subtree mutations do not scheduleFrames');
  assert.equal(subtreeScans, 0, 'isolated subtree mutations do not scan for [data-native-overlay]');

  // Non-browser pane inner mutations skip scheduleFrames, but pane root hidden/class toggles still schedule.
  const chatPane = new FakeNode(['pane', 'chat-pane']);
  const chatHeader = new FakeNode(['chat-head'], chatPane);
  mainMo.cb([{ type: 'childList', target: chatPane, addedNodes: [chatHeader], removedNodes: [] }]);
  mainMo.cb([{ type: 'attributes', target: chatHeader, attributeName: 'class', oldValue: 'a' }]);
  assert.equal(scheduled, 0, 'mutations strictly inside non-browser .pane skip scheduleFrames');

  chatPane.attrs.hidden = '';
  mainMo.cb([{ type: 'attributes', target: chatPane, attributeName: 'hidden', oldValue: null }]);
  assert.equal(scheduled, 1, 'pane root hidden toggle still triggers scheduleFrames');

  // Newly appended [data-native-overlay] popup on body still publishes immediately.
  const popup = new FakeNode(['menu'], null, { overlay: true });
  const beforePub = published;
  overlayMo.cb([{ type: 'childList', target: ctx.document.body, addedNodes: [popup], removedNodes: [] }]);
  assert.equal(published, beforePub + 1, 'overlay popup append publishes immediately');
});

test('WPBV-05: overlayRect skips getComputedStyle on hidden overlays and flushFrames reads pane geometry once', () => {
  let computedCalls = 0;
  const ctx = vm.createContext({
    getComputedStyle: () => { computedCalls++; return { display: 'block', visibility: 'visible', opacity: '1' }; },
    document: { querySelectorAll: () => [], activeElement: null, hidden: false },
    bpanes: new Map(),
    app: { wsId: 'w1' },
    workspaceHost: 'h1',
    activeHostID: () => 'h1',
    M,
    findPane: () => null,
    nativeAction: () => true,
    count() {},
    bus: { emit() {} },
    loadErrors: new Set(),
    recording: null,
    histories: new Map(),
    host: { available: true },
  });
  vm.runInContext(section('const overlayRect =', '\n// per-pane state lives').replaceAll('export ', '') + '\nthis.overlayRect = overlayRect;', ctx);
  vm.runInContext(section('function flushFrames()', '\nfunction onTabs('), ctx);

  // Hidden overlay short-circuits before getComputedStyle.
  assert.equal(ctx.overlayRect({ isConnected: true, hidden: true }), null);
  assert.equal(computedCalls, 0, 'hidden overlay must not trigger getComputedStyle');

  // flushFrames batches Phase 1 (bar reads) -> Phase 2 (toolbar writes) -> Phase 3 (view rects) without duplicating getBoundingClientRect in publishOverlay.
  const order = [];
  let rectReads = 0;
  const makePane = (id) => ({
    id, key: 'browser:' + id, hostID: 'h1', ws: 'w1', native: true, disposed: false,
    cur: () => ({ id: 't-' + id }),
    needsFrameSync: () => true,
    bar: { get clientWidth() { order.push(`read-bar:${id}`); return 600; } },
    applyToolbarForWidth: () => { order.push(`write-bar:${id}`); },
    view: {
      getBoundingClientRect() { rectReads++; return { left: 100, top: 50, width: 400, height: 300 }; },
    },
    commitFrame() {
      order.push(`read-view:${id}`);
      const b = this.view.getBoundingClientRect();
      return { tab: 't-' + id, visible: true, rect: { x: b.left, y: b.top, width: b.width, height: b.height } };
    },
  });
  ctx.bpanes.set('p1', makePane('p1'));
  ctx.bpanes.set('p2', makePane('p2'));
  ctx.flushFrames();

  assert.equal(rectReads, 2, 'each visible pane view is measured once, not duplicated in publishOverlay');
  assert.deepEqual(order, [
    'read-bar:p1', 'read-bar:p2',
    'write-bar:p1', 'write-bar:p2',
    'read-view:p1', 'read-view:p2',
  ], 'flushFrames separates all bar reads, all toolbar writes, and all view reads');

  // BrowserPane.render() coalesces frame sync via scheduleFrames() instead of synchronous sendFrame().
  const renderSrc = section('  render() {', '\n  // The Mac owns the page');
  assert.match(renderSrc, /scheduleFrames\(\);\s*\}$/);
  assert.doesNotMatch(renderSrc, /this\.sendFrame\(/);
});

test('start-page grant/resize updates toolbar without commitFrame, skips unchanged/width-0 ticks, preserves Phase 1/2/3 order, and hides native controls on plain Web', () => {
  let hostState = { available: false, connected: true, ready: true, leaseActive: false, leaseWorkspace: '' };
  let rafCb = null;
  const ctx = vm.createContext({
    getComputedStyle: () => ({ display: 'block', visibility: 'visible', opacity: '1' }),
    document: { querySelectorAll: () => [], activeElement: null, hidden: false },
    requestAnimationFrame: (cb) => { rafCb = cb; return 1; },
    bpanes: new Map(),
    app: { wsId: 'w1' },
    workspaceHost: 'h1',
    activeHostID: () => 'h1',
    M,
    findPane: () => null,
    nativeAction: () => true,
    count() {},
    bus: { emit() {} },
    loadErrors: new Set(),
    recording: null,
    histories: new Map(),
    get host() { return hostState; },
    raf: 0,
  });
  vm.runInContext(section('const overlayRect =', '\n// per-pane state lives').replaceAll('export ', ''), ctx);
  vm.runInContext(section('function scheduleFrames()', '\nfunction onTabs('), ctx);
  const applySrc = section('  applyToolbarForWidth(barWidth) {', '\n  commitFrame(');
  const needsSrc = section('  needsFrameSync() {', '\n  syncVisibility(');
  const proto = vm.runInContext(`(class {${applySrc}\n${needsSrc}}).prototype`, ctx);

  const mkBtn = () => ({ hidden: false, textContent: '' });
  const order = [];
  const makeStartPane = (id, { native = true, width = 620 } = {}) => {
    const pageActionEl = mkBtn();
    let barWidth = width;
    const p = Object.assign(Object.create(proto), {
      id, key: 'browser:' + id, hostID: 'h1', ws: 'w1', native, disposed: false,
      singleMode: true, emptyFrameSent: false, toolbarDirty: true, lastBarWidth: null,
      commitCalls: 0, applyCalls: 0,
      cur: () => null,
      renderProblems: () => null,
      controlBtn: mkBtn(), inspectBtn: mkBtn(), pickBtn: mkBtn(), pickMenuBtn: mkBtn(),
      recordBtn: mkBtn(), backBtn: mkBtn(), fwdBtn: mkBtn(), extBtn: mkBtn(),
      problemsBtn: mkBtn(), demoLibBtn: mkBtn(),
      pageActions: [{ action: { visible: () => true }, el: pageActionEl }],
      bar: { get clientWidth() { order.push(`read-bar:${id}`); return barWidth; } },
      setWidth(w) { barWidth = w; },
      commitFrame() {
        this.commitCalls++;
        order.push(`read-view:${id}`);
        return { tab: null, visible: false, rect: { x: 0, y: 0, width: 0, height: 0 } };
      },
    });
    const origApply = proto.applyToolbarForWidth;
    p.applyToolbarForWidth = function (w) {
      this.applyCalls++;
      order.push(`write-bar:${id}:${w}`);
      return origApply.call(this, w);
    };
    return { p, pageActionEl };
  };

  // 1. Native start page: initial tick sends 1 empty frame + toolbar, then subsequent grant/resize ticks update toolbar WITHOUT commitFrame().
  const { p: sp } = makeStartPane('start', { native: true, width: 620 });
  ctx.bpanes.set('start', sp);
  ctx.flushFrames();
  assert.equal(sp.commitCalls, 1, 'initial empty frame sent once');
  assert.equal(sp.applyCalls, 1);
  assert.equal(sp.controlBtn.textContent, '允许 Agent');
  assert.equal(sp.toolbarDirty, false);
  assert.equal(sp.lastBarWidth, 620);

  // Unchanged tick -> 0 applyToolbarForWidth writes and 0 commitFrame calls.
  ctx.flushFrames();
  assert.equal(sp.commitCalls, 1);
  assert.equal(sp.applyCalls, 1, 'unchanged start-page tick performs zero toolbar writes');

  // Hidden width-0 tick -> 0 writes (lastBarWidth remains 620).
  sp.setWidth(0);
  ctx.flushFrames();
  assert.equal(sp.applyCalls, 1, 'hidden width-0 pane skips toolbar writes when clean');
  assert.equal(sp.lastBarWidth, 620);

  // Grant state changes (render() marks toolbarDirty = true) while still on start page -> updates label without commitFrame!
  sp.setWidth(620);
  hostState = { available: true, connected: true, ready: true, leaseActive: true, leaseWorkspace: 'w1' };
  sp.toolbarDirty = true;
  ctx.flushFrames();
  assert.equal(sp.commitCalls, 1, 'start-page grant update does not call commitFrame');
  assert.equal(sp.applyCalls, 2);
  assert.equal(sp.controlBtn.textContent, '停止 Agent');

  // Resize on start page to narrow 400px -> updates toolbar label to compact '停止' without commitFrame!
  sp.setWidth(400);
  ctx.flushFrames();
  assert.equal(sp.commitCalls, 1, 'start-page resize does not call commitFrame');
  assert.equal(sp.applyCalls, 3);
  assert.equal(sp.controlBtn.textContent, '停止');
  assert.equal(sp.lastBarWidth, 400);

  // 2. Plain Web pane (!native): scheduleFrames runs (via hasLivePane), hides pickMenuBtn/demoLibBtn/pageActions, never calls commitFrame.
  ctx.bpanes.clear();
  const { p: wp, pageActionEl: webActionEl } = makeStartPane('web', { native: false, width: 620 });
  ctx.bpanes.set('web', wp);
  rafCb = null;
  ctx.scheduleFrames();
  assert.equal(typeof rafCb, 'function', 'scheduleFrames arms rAF for plain-Web live pane');
  rafCb();
  assert.equal(wp.commitCalls, 0, 'plain-Web pane never calls commitFrame');
  assert.equal(wp.applyCalls, 1);
  assert.equal(wp.pickMenuBtn.hidden, true, 'plain-Web hides pickMenuBtn');
  assert.equal(wp.demoLibBtn.hidden, true, 'plain-Web hides demoLibBtn');
  assert.equal(webActionEl.hidden, true, 'plain-Web hides pageActions');

  // 3. Mixed native active pane + start-page pane: strict Phase 1 (reads) -> Phase 2 (writes) -> Phase 3 (commitFrame).
  ctx.bpanes.clear();
  order.length = 0;
  const { p: active } = makeStartPane('active', { native: true, width: 620 });
  active.cur = () => ({ id: 't-1' });
  const { p: start2 } = makeStartPane('start2', { native: true, width: 620 });
  start2.emptyFrameSent = true; // already sent empty frame, only toolbarDirty
  ctx.bpanes.set('active', active);
  ctx.bpanes.set('start2', start2);
  ctx.flushFrames();
  assert.deepEqual(order, [
    'read-bar:active', 'read-bar:start2',
    'write-bar:active:620', 'write-bar:start2:620',
    'read-view:active',
  ], 'Phase 1 reads, Phase 2 writes, Phase 3 commitFrame only for frame-syncing panes');
});
