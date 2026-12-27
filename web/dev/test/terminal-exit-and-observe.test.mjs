// Focused regression tests for BUG-6, cross-3, WTC-03, WTC-06, WTC-07, and WTC-08
// in web/js/terminals.js, web/js/term-fit.js, web/js/termmask.js, and web/css/app.css.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { register } from 'node:module';
import { TermFlow } from '../../js/termflow.js';
import { osc52Accepted } from '../../js/clip-model.js';
import { createResizeGate } from '../../js/ptyresize.js';

register(new URL('./support/vendor-stub-loader.mjs', import.meta.url));
const { proposeOverlayDimensions, OverlayScrollbarFitAddon } = await import('../../js/term-fit.js');

const termSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const maskSource = fs.readFileSync(new URL('../../js/termmask.js', import.meta.url), 'utf8');
const cssSource = fs.readFileSync(new URL('../../css/app.css', import.meta.url), 'utf8');

function slice(src, start, end) {
  const a = src.indexOf(start);
  const b = src.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `missing slice ${start} .. ${end}`);
  return src.slice(a, b);
}

test('BUG-6: {type: "exit"} during snapshot replay keeps syncing=true until parser-ordered ready, blocking OSC 52', () => {
  const paneClassSrc = slice(termSource, 'class TerminalPane {', "registerPaneType('terminal'");
  const noteTitleSrc = slice(termSource, 'function noteTitle(', '// The Mac shell');
  let socketHandlers = null;
  let queuedWriteCb = null;
  let clipWrites = 0;

  class FakeLiveSocket {
    constructor(_pathFn, opts) { socketHandlers = opts; this.open = true; this.generation = 1; }
    close() { this.open = false; }
    sendJSON() { return true; }
  }

  const sandbox = {
    terminalFocus: null, LiveSocket: FakeLiveSocket,
    clientFor: () => ({}),
    terminalIoPath: (id) => `/api/terminals/${id}/io`,
    termStat: () => ({ msgs: 0, bytes: 0 }),
    bgNoteOutput() {},
    bgPump() {},
    floating: null,
    isFloating: () => false,
    visiblePane: () => true,
    nativeWindowKey: true,
    document: { hasFocus: () => true, body: { classList: { contains: () => false } }, visibilityState: 'visible' },
    hostFocused: () => true,
    app: { wsId: 'ws-1', terms: new Map() },
    panes: new Map(),
    termCtx: { bound: () => new Map([['t1', 'root:/r']]) },
    unmanagedSignature: () => '',
    remoteSignature: () => '',
    renderTabs() {},
    reconcileBroadcast() {},
    tabOf: () => ({ id: 'tab-1', focus: 'terminal:t1', tree: { k: 'terminal', id: 't1' } }),
    leafKeys: () => ['terminal:t1'],
    bus: { emit() {} },
    firstTerminalPaint: { open() {} },
    parseOsc52: () => ({ kind: 'write', text: 'stale-clipboard' }),
    osc52Accepted,
    count() {},
    writeClipboardText() { clipWrites++; },
    titleUiSoon() {},
  };
  const { TerminalPane } = vm.runInNewContext(`${noteTitleSrc}\n${paneClassSrc}\n({ TerminalPane })`, sandbox);
  const p = Object.create(TerminalPane.prototype);
  const flow = new TermFlow({
    write(_bytes, cb) { queuedWriteCb = cb; },
    reset() {},
    ack() {},
    resize() {},
    ready() { p.syncing = false; },
    failed(reason) { if (reason) p.syncing = false; },
  });
  Object.assign(p, {
    id: 't1', key: 'terminal:t1', hostID: 'host-a', ws: 'ws-1',
    term: { cols: 80, rows: 24 },
    released: false, syncing: true, flow,
    blocks: { onSnapshot() {}, onBlock() {} },
    el: { offsetParent: null, contains: () => true },
    info: { id: 't1', ws: 'ws-1', alive: true, title: 'bash' },
    showBanner() {}, update() {}, updateSshDrop() {}, refreshLinkNotice() {}, label: () => 'bash',
  });
  sandbox.panes.set(p.key, p);

  p.connect();
  socketHandlers.onOpen();
  // Snapshot declares 5 bytes of replay, followed by replay bytes + immediate {type:"exit"} on the wire.
  socketHandlers.onText({ type: 'snapshot', cols: 80, rows: 24, offset: 0, end: 5, prefix: 0, resume: false });
  socketHandlers.onBinary(new Uint8Array([65, 66, 67, 68, 69]));
  socketHandlers.onText({ type: 'exit', code: 0 });

  assert.equal(p.info.alive, false);
  assert.equal(p.syncing, true, 'exit must NOT clear syncing while replay bytes are still queued in xterm');
  // Historical OSC 52 parsed mid-replay must be dropped!
  p.onOsc52('c;c3RhbGU=');
  assert.equal(clipWrites, 0, 'historical OSC 52 during replay must be dropped even after exit arrived');

  // Now xterm finishes parsing the queued replay bytes -> TermFlow invokes ready().
  assert.equal(typeof queuedWriteCb, 'function');
  queuedWriteCb();
  assert.equal(p.syncing, false, 'parser-ordered ready() clears syncing once replay finishes');

  // Verify flow.fail(reason) clears syncing so error states never stick.
  p.syncing = true;
  flow.fail('invalid-boundary');
  assert.equal(p.syncing, false, 'output-error failure clears syncing');
});

test('cross-3: out-of-order HTTP observeTerminal never clobbers WS exit, 4004 gone, or live WS title', () => {
  const paneClassSrc = slice(termSource, 'class TerminalPane {', "registerPaneType('terminal'");
  const noteTitleSrc = slice(termSource, 'function noteTitle(', '// The Mac shell');
  let socketHandlers = null;
  let aborted = 0;

  class FakeLiveSocket {
    constructor(_pathFn, opts) { socketHandlers = opts; this.open = true; this.generation = 7; }
    close() { this.open = false; }
  }

  const sandbox = {
    LiveSocket: FakeLiveSocket,
    clientFor: () => ({}),
    terminalIoPath: (id) => `/api/terminals/${id}/io`,
    termStat: () => ({ msgs: 0, bytes: 0 }),
    bgPump() {},
    hostFocused: () => true,
    isFloating: () => false,
    floating: null,
    app: { wsId: 'ws-1', terms: new Map() },
    panes: new Map(),
    termCtx: { bound: () => new Map([['t1', 'root:/r']]) },
    unmanagedSignature: (u) => JSON.stringify(u || null),
    remoteSignature: (r) => JSON.stringify(r || null),
    renderTabs() {},
    applyBroadcast() {},
    reconcileBroadcast() {},
    tabOf: () => null,
    bus: { emit() {} },
    titleUiSoon() {},
  };
  const { TerminalPane } = vm.runInNewContext(`${noteTitleSrc}\n${paneClassSrc}\n({ TerminalPane })`, sandbox);
  const p = Object.create(TerminalPane.prototype);
  Object.assign(p, {
    id: 't1', key: 'terminal:t1', hostID: 'host-a', ws: 'ws-1',
    term: {}, released: false,
    info: { id: 't1', ws: 'ws-1', alive: true, pinned: false, title: 'zsh', unmanaged: { engine: 'codex', name: 'Codex' } },
    refreshing: { abort() { aborted++; } },
    showBanner() {}, update() {}, updateSshDrop() {}, refreshLinkNotice() {}, applySetupSummary() {},
    notifyGenericState() {},
    label() { return this.info.title; },
  });
  sandbox.panes.set(p.key, p);
  p.connect();

  // 1. Live WS title update must survive an out-of-order unpinned HTTP GET /api/terminals response.
  socketHandlers.onText({ type: 'title', title: 'vim main.go' });
  assert.equal(p.info.title, 'vim main.go');
  assert.equal(aborted, 1, 'WS title aborts pending refreshCwd');
  p.observeTerminal({ id: 't1', ws: 'ws-1', alive: true, pinned: false, title: 'zsh' });
  assert.equal(p.info.title, 'vim main.go', 'older unpinned HTTP snapshot must not clobber live WS title');

  // An explicit user-pinned rename DOES apply.
  p.observeTerminal({ id: 't1', ws: 'ws-1', alive: true, pinned: true, title: 'My Build' });
  assert.equal(p.info.title, 'My Build');
  assert.equal(p.info.pinned, true);

  // 2. WS {type: "exit"} latches exited, aborts refreshing, and resists stale alive:true / unmanaged HTTP response.
  p.refreshing = { abort() { aborted++; } };
  socketHandlers.onText({ type: 'exit', code: 0 });
  assert.equal(p.exited, true);
  assert.equal(aborted, 2, 'WS exit aborts in-flight refreshing');
  assert.equal(p.info.alive, false);
  assert.equal(p.info.unmanaged, undefined);

  p.observeTerminal({
    id: 't1', ws: 'ws-1', alive: true, exitCode: null, title: 'My Build', pinned: true,
    unmanaged: { engine: 'codex', name: 'Codex' },
  });
  assert.equal(p.info.alive, false, 'stale HTTP alive:true must not resurrect exited terminal');
  assert.equal(p.info.exitCode, 0, 'exitCode must stay preserved');
  assert.equal(p.info.unmanaged, undefined, 'stale HTTP unmanaged CLI must not resurrect');

  // 3. WS 4004 gone latches gone, aborts refreshing, and ignores all subsequent observeTerminal calls.
  p.refreshing = { abort() { aborted++; } };
  socketHandlers.onState('gone');
  assert.equal(p.gone, true);
  assert.equal(aborted, 3, '4004 gone aborts in-flight refreshing');
  p.observeTerminal({ id: 't1', ws: 'ws-1', alive: true, title: 'Resurrected', pinned: true });
  assert.equal(p.info.alive, false);
  assert.equal(p.info.title, 'My Build', 'gone terminal ignores stale HTTP snapshots');
});

test('WTC-06: hidden panes defer DOM update on observeTerminal and batch loops dedupeHeads once per split tab', () => {
  const obsSrc = slice(termSource, '  observeTerminal(t, after = null) {', '  // FT66-02:');
  const refreshSrc = slice(termSource, 'export function refreshAgentState() {', 'export function visiblePane(').replace(/^export /, '');
  let visibleKeys = new Set(['terminal:p1', 'terminal:p2', 'terminal:p3', 'terminal:p4']);
  let dedupeCalls = 0;
  let tabRenders = 0;
  const tab = { id: 'split-tab' };
  const view = { _tab: tab };
  const panes = new Map();
  const sandbox = {
    hostFocused: () => true,
    isFloating: () => false,
    visiblePane: (k) => visibleKeys.has(k),
    cur: () => 'root:/r',
    floating: null,
    app: { wsId: 'ws-1', terms: new Map() },
    panes,
    document: { activeElement: null, hasFocus: () => false },
    unmanagedSignature: (u) => JSON.stringify(u || null),
    remoteSignature: (r) => JSON.stringify(r || null),
    renderTabs: () => { tabRenders++; },
    tabOf: () => tab,
    applyBroadcast() {},
    reconcileBroadcast() {},
    dedupeHeads: () => { dedupeCalls++; },
    bus: { emit() {} },
  };
  const { Pane, refreshAgentState } = vm.runInNewContext(`class Pane {\n${obsSrc}\n}\n${refreshSrc}\n({ Pane, refreshAgentState })`, sandbox);

  const mkPane = (id) => {
    const p = new Pane();
    p.updates = 0; p.sshUpdates = 0; p.dedupeFlags = [];
    Object.assign(p, {
      id, key: 'terminal:' + id, hostID: 'host-a', ctx: 'root:/r',
      info: { id, ws: 'ws-1', alive: true, title: id },
      el: { closest: () => view },
      label() { return this.info.title; },
      applySetupSummary() {},
      update(opts) { this.updates++; this.dedupeFlags.push(opts?.dedupe !== false); },
      updateSshDrop() { this.sshUpdates++; },
    });
    panes.set(p.key, p);
    return p;
  };
  const ps = ['p1', 'p2', 'p3', 'p4'].map(mkPane);

  // Batch refreshAgentState on 4 visible panes in one split tab -> dedupeHeads called ONCE, not 4 times.
  refreshAgentState();
  assert.equal(dedupeCalls, 1, '4-pane split tab batch must invoke dedupeHeads once');
  assert.deepEqual(ps.map((p) => p.dedupeFlags[0]), [false, false, false, false]);

  // Batch observeTerminal with hidden panes: hidden panes skip update(), mark _updateDirty=true, still run updateSshDrop().
  visibleKeys = new Set(['terminal:p1', 'terminal:p2']);
  dedupeCalls = 0;
  const batch = { runs: [], dirtyTabs: false, dirtyBroadcastTabs: null, dirtyDedupeTabs: null, changed: false };
  for (const p of ps) p.observeTerminal({ id: p.id, ws: 'ws-1', alive: true, title: p.id + '-next' }, batch);
  for (const run of batch.runs) run();
  if (batch.dirtyDedupeTabs) for (const t of batch.dirtyDedupeTabs) sandbox.dedupeHeads(t);

  assert.equal(ps[0].updates, 2); assert.equal(ps[0]._updateDirty, false);
  assert.equal(ps[1].updates, 2); assert.equal(ps[1]._updateDirty, false);
  assert.equal(ps[2].updates, 1, 'hidden pane skips DOM update()'); assert.equal(ps[2]._updateDirty, true); assert.equal(ps[2].sshUpdates, 1, 'hidden pane keeps updateSshDrop side effect');
  assert.equal(ps[3].updates, 1, 'hidden pane skips DOM update()'); assert.equal(ps[3]._updateDirty, true); assert.equal(ps[3].sshUpdates, 1);
  assert.equal(dedupeCalls, 1, 'observeTerminal batch invokes dedupeHeads once per tab');
  assert.equal(batch.dirtyTabs, true);
  assert.ok(tabRenders >= 1);
});

test('WTC-03: OverlayScrollbarFitAddon reuses ResizeObserver contentRect + cached padding, refit defers during body.dragging, setFontSize scopes to shownPanes', () => {
  // 1. term-fit.js zero getComputedStyle after ResizeObserver rect + cached padding.
  let styleReads = 0;
  const parent = { parent: true };
  const element = { parentElement: parent };
  const term = { element, _core: { _renderService: { dimensions: { css: { cell: { width: 8, height: 16 } } } } } };
  const styleOf = (el) => {
    styleReads++;
    const map = el === parent
      ? { width: '800px', height: '400px' }
      : { 'padding-top': '6px', 'padding-bottom': '2px', 'padding-left': '4px', 'padding-right': '4px' };
    return { getPropertyValue: (k) => map[k] };
  };
  const addon = new OverlayScrollbarFitAddon();
  addon._terminal = term;
  const origWin = globalThis.window;
  globalThis.window = { getComputedStyle: styleOf };
  try {
    addon.setMeasuredRect({ width: 808, height: 408 });
    assert.deepEqual(addon.proposeDimensions(), { cols: 100, rows: 25 });
    assert.equal(styleReads, 1, 'only own padding measured once; parent width/height came from contentRect');
    addon.setMeasuredRect({ width: 888, height: 488 });
    assert.deepEqual(addon.proposeDimensions(), { cols: 110, rows: 30 });
    assert.equal(styleReads, 1, 'subsequent ResizeObserver updates perform zero getComputedStyle calls');
    addon.clearPaddingCache();
    assert.deepEqual(addon.proposeDimensions(), { cols: 110, rows: 30 });
    assert.equal(styleReads, 2, 'clearPaddingCache refreshes padding once');
  } finally {
    if (origWin === undefined) delete globalThis.window; else globalThis.window = origWin;
  }

  // 2. refit() defers during body.dragging until resizeGate.dragEnded().
  const refitSrc = slice(termSource, '  refit(immediate = false) {', '  focusInput()');
  let dragging = true;
  const gate = createResizeGate({ isDragging: () => dragging });
  let measuredCalls = 0;
  const refitSandbox = {
    count() {},
    isFloating: () => false,
    floating: null,
    document: { body: { classList: { contains: (c) => c === 'dragging' && dragging } } },
    resizeGate: gate,
    cancelAnimationFrame() {},
    requestAnimationFrame: (fn) => { fn(); return 1; },
  };
  const { refit } = vm.runInNewContext(`({ ${refitSrc} })`, refitSandbox);
  const pane = {
    opened: true, term: {}, host: { offsetWidth: 800, offsetHeight: 400 },
    canClaimGeometry: () => true,
    applyMeasuredGrid() { measuredCalls++; },
    refit(imm) { return refit.call(this, imm); },
  };
  pane.refit();
  pane.refit(true);
  assert.equal(measuredCalls, 0, 'refit skips applyMeasuredGrid while body.dragging is active');
  assert.equal(gate.held, 1, 'pane is registered on resizeGate for post-drag refit');
  dragging = false;
  gate.dragEnded();
  assert.equal(measuredCalls, 1, 'dragEnded refits held pane once at final size');

  // 3. setFontSize updates only shownPanes(), not hidden tabs.
  const fontSrc = slice(termSource, 'export function setFontSize(', '// FT38-03:').replace(/^export /, '');
  const visible = { term: { options: { fontSize: 14 } }, refits: 0, refit() { this.refits++; } };
  const hidden = { term: { options: { fontSize: 14 } }, refits: 0, refit() { this.refits++; } };
  const setFontSize = vm.runInNewContext(fontSrc + '\nsetFontSize', {
    app: { settings: { termFont: 16 } },
    fontZoom: 0,
    clampFont: (n) => n,
    shownPanes: () => [visible],
    viewPanes: () => [visible, hidden],
  });
  setFontSize(16);
  assert.equal(visible.term.options.fontSize, 16);
  assert.equal(visible.refits, 1);
  assert.equal(hidden.term.options.fontSize, 14, 'hidden pane stays untouched until lazy syncFont() on reveal');
  assert.equal(hidden.refits, 0);
});

test('WTC-07: TermMask maskField attaches observers/listeners only while presenting() is true', () => {
  let isPresenting = false;
  const observers = [];
  class Observer {
    constructor(cb) { this.cb = cb; this.disconnected = false; observers.push(this); }
    observe() {}
    disconnect() { this.disconnected = true; }
  }
  const listeners = new Map();
  const el = {
    value: 'token=abc', isConnected: true,
    classList: { remove() {}, toggle() {} },
    addEventListener(type, fn) { listeners.set(type, fn); },
    removeEventListener(type, fn) { if (listeners.get(type) === fn) listeners.delete(type); },
  };
  const section = slice(maskSource, 'const fields = new Set();', "if (typeof window !== 'undefined')").replaceAll('export ', '');
  const ctx = {
    api: { redactSpans: async () => ({ spans: [[]] }) },
    MutationObserver: Observer,
    presenting: () => isPresenting,
    RETRY_MS: [1000],
    setTimeout, clearTimeout,
  };
  vm.runInNewContext(`${section}\nthis.maskField = maskField; this.fields = fields;`, ctx);

  const stop = ctx.maskField(el);
  assert.equal(observers.length, 0, 'zero MutationObservers created when presenting() is false');
  assert.equal(listeners.size, 0, 'zero input listeners attached when presenting() is false');

  // Entering presentation mode attaches observer + input listener.
  isPresenting = true;
  for (const f of ctx.fields) f.check();
  assert.equal(observers.length, 1);
  assert.equal(observers[0].disconnected, false);
  assert.equal(listeners.has('input'), true);

  // Leaving presentation mode disconnects observer + removes input listener.
  isPresenting = false;
  for (const f of ctx.fields) f.check();
  assert.equal(observers[0].disconnected, true);
  assert.equal(listeners.has('input'), false);
  stop();
});

test('WTC-08: CSS containment and flat attribute/class chrome rules replace hot :has() selectors on .tab and .pane-head', () => {
  assert.match(cssSource, /\.xterm-host\s*\{[^}]*contain:\s*strict;/);
  assert.match(cssSource, /\.term-tabview\s*\{[^}]*contain:\s*layout paint style;/);
  assert.match(cssSource, /\.tabbar\s*\{[^}]*contain:\s*layout paint style;/);
  assert.match(cssSource, /\.pane-head\s*\{[^}]*contain:\s*layout style;/);
  assert.doesNotMatch(cssSource, /\.pane-head\s*\{[^}]*contain:[^;]*paint/, '.pane-head omits paint containment so focus rings stay unclipped');
  assert.doesNotMatch(cssSource, /\.tab[^;{]*:has\(/, 'hot .tab :has() selectors replaced with data-agent-st / .has-lead');
  assert.doesNotMatch(cssSource, /\.pane-head:has\(/, 'hot .pane-head :has() selectors replaced with .bcast-excluded');
  assert.match(cssSource, /\.pane-head\.bcast-excluded\s+\.pane-logo/);
  assert.match(cssSource, /\.tab\.has-lead\s*>\s*\.logo/);
  assert.match(cssSource, /\.tab\[data-agent-st="waiting"\]::before/);
});

test('refitAll refits visible non-terminal panes and non-collapsed floating pane while shownPanes stays terminal-only', () => {
  const paneHelpers = slice(termSource, 'const termPane = (p) =>', '// Panes still without a stream');
  const refitAllSrc = slice(termSource, 'export function refitAll()', 'export function endResizeDrag()').replace(/^export /, '');

  const makePane = (kind, extra = {}) => ({ kind, released: false, refits: 0, refit() { this.refits++; }, ...extra });
  const termLive = makePane('terminal');
  const termReleased = makePane('terminal', { released: true });
  const agentPane = makePane('agent-session');
  const browserPane = makePane('browser');
  const hiddenTerm = makePane('terminal');
  const floatPane = makePane('terminal');

  const floatingState = { pane: floatPane, state: { collapsed: false } };
  const ctx = {
    activeTab: () => 'active',
    tabPanes: (tab) => (tab === 'active' ? [termLive, termReleased, agentPane, browserPane] : [hiddenTerm]),
    isFloating: (p) => p === floatPane,
    floating: floatingState,
  };
  const { visiblePanes, shownPanes, refitAll } = vm.runInNewContext(
    `${paneHelpers}\n${refitAllSrc}\n({ visiblePanes, shownPanes, refitAll })`,
    ctx,
  );

  assert.deepEqual([...visiblePanes()], [termLive, agentPane, browserPane, floatPane]);
  assert.deepEqual([...shownPanes()], [termLive, floatPane], 'shownPanes remains terminal-only');

  refitAll();
  assert.equal(termLive.refits, 1, 'visible terminal pane refitted');
  assert.equal(agentPane.refits, 1, 'visible AgentSessionPane refitted');
  assert.equal(browserPane.refits, 1, 'visible BrowserPane refitted');
  assert.equal(floatPane.refits, 1, 'non-collapsed floating pane refitted');
  assert.equal(termReleased.refits, 0, 'released pane skipped');
  assert.equal(hiddenTerm.refits, 0, 'hidden-tab pane skipped');

  // Collapsed floating pane is excluded from refitAll and shownPanes.
  floatingState.state.collapsed = true;
  refitAll();
  assert.equal(floatPane.refits, 1, 'collapsed floating pane skipped');
  assert.equal(agentPane.refits, 2);
  assert.equal(browserPane.refits, 2);
  assert.deepEqual([...shownPanes()], [termLive]);
});

test('alignComposerToGrid applies --term-right-remainder to a recreated .dq-composer element at the same width', () => {
  const alignSrc = slice(termSource, '  alignComposerToGrid(cols) {', '  // A view that is not visible/focused');
  const { alignComposerToGrid } = vm.runInNewContext(`({ ${alignSrc} })`, {
    getComputedStyle: () => ({ paddingLeft: '4px', paddingRight: '4px' }),
  });

  const makeComposer = () => {
    const props = new Map();
    let setCalls = 0;
    return {
      props,
      get setCalls() { return setCalls; },
      style: { setProperty(k, v) { setCalls++; props.set(k, v); } },
    };
  };

  let currentComposer = makeComposer();
  const pane = {
    _hostRect: { width: 653.2 },
    fit: { padding: () => ({ horizontal: 8 }) },
    term: { element: {}, _core: { _renderService: { dimensions: { css: { cell: { width: 8 } } } } } },
    el: { querySelector: (sel) => (sel === ':scope > .dq-composer' ? currentComposer : null) },
  };

  // First composer receives the computed remainder (653.2 - 8 - 80 * 8 = 5.20px).
  alignComposerToGrid.call(pane, 80);
  assert.equal(currentComposer.props.get('--term-right-remainder'), '5.20px');
  assert.equal(currentComposer.setCalls, 1);

  // Same composer at the same width hits the per-element cache.
  alignComposerToGrid.call(pane, 80);
  assert.equal(currentComposer.setCalls, 1, 'repeated alignment on same composer skips redundant style write');

  // Closing and recreating .dq-composer at the exact same pane width must apply --term-right-remainder to the new element.
  const composer2 = makeComposer();
  currentComposer = composer2;
  alignComposerToGrid.call(pane, 80);
  assert.equal(composer2.props.get('--term-right-remainder'), '5.20px', 'recreated composer gets --term-right-remainder');
  assert.equal(composer2.setCalls, 1);
});
