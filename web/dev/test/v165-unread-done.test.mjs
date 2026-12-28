// v1.65: unread-done ("完成未看") regressions.
// Covers active-window/unoccluded guards, split/floating isolation, programmatic
// focus suppression, window-focus re-marking, press preview suppression,
// seen identity (stateStartedAt), unread-done indicators and background host
// Agent refresh.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { statusShape, statusText } from '../../js/status-words.js';
import { acknowledgeWaiting, asking } from '../../js/agentstate.js';
import { waitingSeenReceipt } from '../../js/waiting-seen-reads.js';
import { unseenOf, markAllSeen, keepUnread as keepUnreadModel } from '../../js/seen-all-model.js';
import { HostScopedMap } from '../../js/host-client.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK } from '../../js/chat-model-model.js';

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const termSrc = read('terminals.js');
const chatSrc = read('agent-chat.js');
const sidebarSrc = read('sidebar.js');
const agentsSrc = read('agents.js');
const noop = () => {};

const slice = (source, start, end) => {
  const a = source.indexOf(start);
  const b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `missing slice: ${start}`);
  return source.slice(a, b);
};

function docDouble({ hidden = false, hasFocus = true, occluded = false, nativeWindowKey, extra = {} } = {}) {
  const doc = {
    hidden,
    getElementById: (id) => {
      if (id === 'main') return { classList: { contains: (c) => occluded && c === 'settings-active' } };
      return null;
    },
    ...extra,
  };
  if (hasFocus !== undefined) doc.hasFocus = () => hasFocus;
  return { doc, nativeWindowKey };
}

test('windowActive: unified active predicate covers focus, hidden, WKWebView key state and Overview/Settings occlusion', () => {
  const occlStart = termSrc.indexOf('export function centerOccluded() {');
  const activeEnd = termSrc.indexOf('\n}\n', termSrc.indexOf('export function windowActive(')) + 3;
  assert.ok(occlStart >= 0 && activeEnd > occlStart);
  const code = termSrc.slice(occlStart, activeEnd).replace(/^export /gm, '');
  const load = (document, nativeWindowKey = null, extra = {}) => vm.runInNewContext(
    `${code}\n({ centerOccluded, windowActive })`,
    { document, nativeWindowKey, ...extra },
  );

  const baseDoc = (opts = {}) => {
    const overview = opts.overview || null;
    return {
      hidden: !!opts.hidden,
      ...(opts.hasFocus === undefined ? {} : { hasFocus: () => opts.hasFocus }),
      getElementById: (id) => id === 'main'
        ? { classList: { contains: (c) => c === 'settings-active' && !!opts.settings } }
        : id === 'overview' ? overview : null,
    };
  };

  assert.equal(load(baseDoc({ hasFocus: true })).windowActive(), true, 'browser active');
  assert.equal(load(baseDoc({ hasFocus: false })).windowActive(), false, 'blurred window');
  assert.equal(load(baseDoc({ hasFocus: false }), true).windowActive(), true, 'WKWebView key window');
  assert.equal(load(baseDoc({ hasFocus: true, hidden: true })).windowActive(), false, 'hidden page');
  assert.equal(load(baseDoc({ hasFocus: true, overview: { hidden: false } })).windowActive(), false, 'Overview occludes center');
  assert.equal(load(baseDoc({ hasFocus: true, overview: { hidden: true } })).windowActive(), true, 'hidden Overview is no occlusion');
  assert.equal(load(baseDoc({ hasFocus: true, settings: true })).windowActive(), false, 'Settings active');
  assert.equal(load({ getElementById: () => null, hidden: false }).windowActive(), true, 'missing hasFocus defaults to active');

  // A catch-all getElementById test double must not look like an Overview layer.
  const overlays = { classList: { contains: () => false } };
  assert.equal(load({ hidden: false, getElementById: () => overlays }).windowActive(), true);

  // A visible floating pane sits above Overview and outside #center, so it is
  // exempt from center occlusion; a hidden/collapsed floating pane is not.
  const floatPane = { floating: true };
  assert.equal(load(baseDoc({ hasFocus: true, overview: { hidden: false } }), null, {
    floating: { pane: floatPane, visible: () => true },
  }).windowActive(floatPane), true, 'visible floating pane above Overview');
  assert.equal(load(baseDoc({ hasFocus: true, settings: true }), null, {
    floating: { pane: floatPane, visible: () => true },
  }).windowActive(floatPane), true, 'visible floating pane above Settings');
  assert.equal(load(baseDoc({ hasFocus: true, overview: { hidden: false } }), null, {
    floating: { pane: floatPane, visible: () => false },
  }).windowActive(floatPane), false, 'collapsed floating pane stays occluded');
  assert.equal(load(baseDoc({ hasFocus: true, overview: { hidden: false } })).windowActive({ floating: false }), false,
    'normal pane is still occluded');
});

function refreshFixture({ activeElement = null, hidden = false, hasFocus = true, occluded = false, overviewVisible = false, nativeWindowKey, panes, tab, floating = null } = {}) {
  const refreshCode = slice(termSrc, 'export function refreshAgentState() {', 'export function visiblePane(').replace('export ', '');
  const seen = [];
  const doc = {
    hidden,
    activeElement,
    hasFocus: () => hasFocus,
    getElementById: (id) => id === 'main'
      ? { classList: { contains: (c) => occluded && c === 'settings-active' } }
      : id === 'overview' ? (overviewVisible ? { hidden: false } : null) : null,
  };
  const sandbox = {
    document: doc,
    panes,
    renderTabs: noop,
    leafKeys: (n) => (n?.k ? [`${n.k}:${n.id}`] : []),
    markSeen: (p) => seen.push(p.key),
    visiblePane: () => true,
    cur: () => 'ctx',
    activeTab: () => tab,
    floating,
    isFloating: (p) => !!floating?.owns?.(p),
    ...(nativeWindowKey !== undefined ? { nativeWindowKey } : {}),
  };
  const refresh = vm.runInNewContext(`${refreshCode}\nrefreshAgentState`, sandbox);
  refresh();
  return seen;
}

const fakePane = (key, { unread = true, chatActive = true, kind = 'terminal' } = {}) => ({
  key, kind, ctx: 'ctx', chat: { active: chatActive },
  unread: () => unread,
  update() {},
  el: { closest: () => null },
});
const activeIn = (key) => ({ closest: (sel) => sel === '.pane' ? { dataset: { pane: key } } : null });

test('refreshAgentState never marks seen when window is unfocused, hidden or occluded by Settings/Overview', () => {
  const p1 = fakePane('terminal:p1');
  const tab = { id: 'tab1', focus: p1.key, tree: { k: 'terminal', id: 'p1' } };
  const panes = new Map([[p1.key, p1]]);
  assert.deepEqual(refreshFixture({ hasFocus: false, panes, tab }), [], 'window blur');
  assert.deepEqual(refreshFixture({ hasFocus: true, hidden: true, panes, tab }), [], 'hidden page');
  assert.deepEqual(refreshFixture({ hasFocus: true, occluded: true, panes, tab }), [], 'Settings active');
  assert.deepEqual(refreshFixture({ hasFocus: true, overviewVisible: true, panes, tab }), [], 'Overview visible');
  assert.deepEqual(refreshFixture({ hasFocus: false, nativeWindowKey: true, panes, tab }), ['terminal:p1'], 'WKWebView key state');
  assert.deepEqual(refreshFixture({ hasFocus: true, activeElement: { closest: () => null }, panes, tab }), ['terminal:p1'], 'loose focus');
});

test('refreshAgentState split tab does not clear another focused pane and floating pane needs its own focus', () => {
  const p1 = fakePane('terminal:p1');
  const p2 = fakePane('terminal:p2');
  const tab = { id: 'tab1', focus: p1.key, tree: { d: 'h', a: { k: 'terminal', id: 'p1' }, b: { k: 'terminal', id: 'p2' } } };
  const panes = new Map([[p1.key, p1], [p2.key, p2]]);

  // Focus is inside p2: p1 (tab.focus) must stay unread.
  assert.deepEqual(refreshFixture({ activeElement: activeIn(p2.key), panes, tab }), ['terminal:p2']);
  // Focus is inside an unrelated pane that is not tab.focus: p1 stays unread.
  const p3 = fakePane('terminal:p3', { unread: false });
  const panes3 = new Map([[p1.key, p1], [p2.key, p2], [p3.key, p3]]);
  assert.deepEqual(refreshFixture({ activeElement: activeIn(p3.key), panes: panes3, tab }), []);
  // Loose focus (body) keeps the active tab's pane behavior.
  assert.deepEqual(refreshFixture({ activeElement: { closest: () => null }, panes, tab }), ['terminal:p1']);

  // Floating pane visible + chat active, main window focused elsewhere: do not clear it.
  const fltPane = fakePane('terminal:float');
  const flt = { pane: fltPane, visible: () => true, hasFocus: () => false, owns: (p) => p === fltPane };
  const mainP1 = fakePane('terminal:p1', { unread: false });
  const mainPanes = new Map([[mainP1.key, mainP1]]);
  const mainTab = { id: 'tab1', focus: mainP1.key, tree: { k: 'terminal', id: 'p1' } };
  assert.deepEqual(refreshFixture({ activeElement: activeIn(mainP1.key), panes: mainPanes, tab: mainTab, floating: flt }), [],
    'main window focus must not clear an unoperated floating pane');

  // When the floating pane itself owns focus, it is marked and main tab is not.
  const fltFocused = { ...flt, hasFocus: () => true };
  assert.deepEqual(refreshFixture({ activeElement: { closest: () => null }, panes: mainPanes, tab: mainTab, floating: fltFocused }), ['terminal:float']);

  // Overview occlusion blocks the main pane but not a focused visible floating pane.
  const mainUnread = fakePane('terminal:p1', { unread: true });
  const mainPanesUnread = new Map([[mainUnread.key, mainUnread]]);
  assert.deepEqual(refreshFixture({ activeElement: activeIn(mainUnread.key), overviewVisible: true, panes: mainPanesUnread, tab: mainTab, floating: fltFocused }), ['terminal:float'],
    'visible floating pane is marked above Overview; occluded main pane is not');
});

test('onFocus only marks seen for an active unoccluded window while still syncing tab.focus', () => {
  const onFocusCode = slice(termSrc, 'function onFocus(key) {', '// ---------- command blocks');
  const mk = (pane) => {
    const calls = [];
    const tab = { id: 'tab1', focus: 'terminal:p1', tree: { k: 'terminal', id: 'p1' } };
    const panes = new Map([[pane.key, pane]]);
    let activeTab = tab;
    const spaces = new Map([['ctx', { order: [], el: {} }]]);
    const doc = { hidden: false, activeElement: null, hasFocus: () => true, getElementById: () => null };
    const sandbox = {
      floating: null, isFloating: () => false, panes, spaces, cur: () => 'ctx',
      activeTab: () => activeTab, zoomKey: () => null, exitPaneZoom: noop,
      recentTerms: { bound: () => ({ set() {} }) }, noteFocus: () => [], saveUiNow() {},
      renderTabs: () => calls.push('renderTabs'), $$: () => [], bus: { emit: () => {} }, tabOf: () => tab,
      markSeen: (p) => calls.push(`seen:${p.key}`), document: doc,
    };
    const onFocus = vm.runInNewContext(`${onFocusCode}\nonFocus`, sandbox);
    return { onFocus, calls, tab, doc, sandbox };
  };
  const mkPane = (key) => ({
    key, ctx: 'ctx', kind: 'other', unread: () => true,
    el: { classList: { add() {} } }, dataset: {},
  });

  // Active focus marks seen.
  const a = mk(mkPane('terminal:p1'));
  a.onFocus('terminal:p1');
  assert.ok(a.calls.includes('seen:terminal:p1'));

  // Unfocused window: no markSeen, but tab.focus still syncs to the focused split pane.
  const b = mk(mkPane('terminal:p1'));
  b.sandbox.panes.set('terminal:p2', mkPane('terminal:p2'));
  b.doc.hasFocus = () => false;
  b.onFocus('terminal:p2');
  assert.equal(b.calls.includes('seen:terminal:p2'), false, 'blurred programmatic focus must not clear unread');
  assert.equal(b.tab.focus, 'terminal:p2', 'tab.focus follows AgentChat/pane focus');
  assert.ok(b.calls.includes('renderTabs'));

  // Overview occlusion blocks marking.
  const c = mk(mkPane('terminal:p1'));
  c.doc.getElementById = (id) => id === 'overview' ? { hidden: false } : null;
  c.onFocus('terminal:p1');
  assert.equal(c.calls.includes('seen:terminal:p1'), false);

  // WKWebView native window key allows marking even when document.hasFocus() is false.
  const d = mk(mkPane('terminal:p1'));
  d.doc.hasFocus = () => false;
  d.sandbox.nativeWindowKey = true;
  d.onFocus('terminal:p1');
  assert.ok(d.calls.includes('seen:terminal:p1'));
});

// Minimal DOM/node fixture for the real AgentChat constructor.
function agentChatFixture() {
  const frames = [], docListeners = new Map(), windowListeners = new Map();
  const on = (map, name, fn) => { if (!map.has(name)) map.set(name, new Set()); map.get(name).add(fn); };
  const off = (map, name, fn) => map.get(name)?.delete(fn);
  const document = {
    activeElement: null, hidden: false, querySelector: () => true,
    addEventListener: (name, fn) => on(docListeners, name, fn),
    removeEventListener: (name, fn) => off(docListeners, name, fn),
    hasFocus: () => true,
    getElementById: () => null,
  };
  class Node {
    constructor(selector = '', attrs = {}) { this.selector = selector; this.children = []; this.listeners = new Map(); this.parent = null; this.isConnected = true; this.dataset = {}; this.value = ''; this.selectionStart = this.selectionEnd = 0; this.selectionDirection = 'none'; Object.assign(this, attrs); }
    addEventListener(name, fn) { on(this.listeners, name, fn); }
    removeEventListener(name, fn) { off(this.listeners, name, fn); }
    event(name, init = {}) {
      const e = { type: name, key: '', keyCode: 0, defaultPrevented: false, currentTarget: this, target: this,
        preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...init };
      this['on' + name]?.(e);
      for (const fn of [...(this.listeners.get(name) || [])]) fn(e);
      return e;
    }
    click() { if (!this.disabled) this.event('click'); }
    contains(el) { return this === el || this.children.some(c => c instanceof Node && c.contains(el)); }
    append(...children) { for (const child of children) { this.children.push(child); if (child instanceof Node) child.parent = this; } }
    prepend(...children) { this.children.unshift(...children); for (const child of children) if (child instanceof Node) child.parent = this; }
    replaceChildren(...children) { for (const c of this.children) if (c instanceof Node) c.isConnected = false; this.children = []; this.append(...children); }
    querySelector(selector) { if (this.selector.includes(selector.replace(/^\./, ''))) return this; for (const c of this.children) { const found = c instanceof Node && c.querySelector(selector); if (found) return found; } return null; }
    after(el) { this.parent?.append(el); }
    remove() { this.isConnected = false; }
    setAttribute() {}
    get classList() { return { toggle() {}, add() {}, remove() {}, contains: () => false }; }
    get style() { return { setProperty() {} }; }
    set hidden(v) { this._hidden = v; if (v && this.contains(document.activeElement)) document.activeElement = document.body; }
    get hidden() { return !!this._hidden; }
    set disabled(v) { this._disabled = v; if (v && document.activeElement === this) document.activeElement = document.body; }
    get disabled() { return !!this._disabled; }
    getClientRects() { return this.isConnected && !this.hidden && !this.parent?.hidden ? [{}] : []; }
    focus() {
      if (this.disabled || !this.getClientRects().length) return;
      const old = document.activeElement;
      if (old === this) return;
      old?.event('focusout'); document.activeElement = this; this.event('focus');
      for (const fn of [...(docListeners.get('focusin') || [])]) fn({ target: this });
    }
    blur() { if (document.activeElement === this) { this.event('focusout'); document.activeElement = document.body; } }
    setSelectionRange(a, b, direction = 'none') { this.selectionStart = a; this.selectionEnd = b; this.selectionDirection = direction; }
  }
  document.body = new Node('body'); document.activeElement = document.body;
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof Node) { children.unshift(attrs); attrs = {}; }
    const node = new Node(selector, attrs); node.append(...children.filter(c => c !== null && c !== undefined)); return node;
  };
  const card = { state: 'done', unread: true, stateStartedAt: '2026-12-25T00:00:00Z' };
  const context = {
    document,
    window: { localStorage: { getItem: () => null }, addEventListener: (name, fn) => on(windowListeners, name, fn), removeEventListener: (name, fn) => off(windowListeners, name, fn) },
    h, icon: () => new Node('svg'), ChatWindow, chatScope: () => 'fixture', apiFor: () => ({}), isMac: false,
    createImeGuard: () => createImeGuard({ schedule: fn => frames.push(fn) }), bindImeGuard, askChoices, askLabels,
    app: { wsId: 'workspace', agents: { bound: () => new Map([['run', card]]) } }, activeHostID: () => 'host',
    visiblePane: () => true, bus: { on: () => () => {}, emit() {} },
    chatModelOptions, chatModelBlock, chatModelNameOK, toast() {},
    newAttemptID: () => 'attempt', LINK_WAIT_MS: 1, questionAnswered() {}, chatElapsed: () => '1 秒',
    ChatNavigation: class { constructor() { this.el = new Node('nav'); } dispose() {} updateReady() {} },
    IntersectionObserver: class { observe() {} disconnect() {} }, ResizeObserver: class { observe() {} disconnect() {} },
    clearTimeout, setTimeout, cancelAnimationFrame() {}, nativeWindowKey: null,
    notePaneFocus: (key) => { context.noteCalls.push(key); }, noteCalls: [],
  };
  const source = chatSrc
    .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;`, context);
  const el = new Node('pane'), head = new Node('head'), acts = new Node('acts'), host = new Node('host');
  head.append(acts); el.append(head, host);
  const marks = [];
  const pane = {
    id: 'terminal', key: 'terminal:t1', hostID: 'host', ws: 'workspace',
    agent: { run: 'run', engine: 'claude' }, info: {}, el, head, host,
    markSeen() { marks.push(Date.now()); }, flushOutbox() {}, refit() {}, focus() {}, ensureOpen() {}, closeHints() {},
  };
  const chat = new context.AgentChat(pane);
  chat.active = chat.visible = true; chat.el.hidden = false;
  chat.identity = { run: 'run', session: 'one', engine: 'claude' };
  chat.input.disabled = false; chat.input.value = 'draft';
  chat.saveDraft = () => {};
  return { chat, pane, context, document, marks, noteCalls: context.noteCalls };
}

test('AgentChat programmatic focus/focus listener/restoreFocus only mark seen for an active unoccluded window and sync pane focus', () => {
  const f = agentChatFixture();
  const { chat, document, marks, noteCalls } = f;

  // Blurred window: focus() / input focus / updateComposer focus path must not clear unread.
  document.hasFocus = () => false;
  chat.focus();
  chat.input.blur(); chat.input.focus();
  document.activeElement = chat.composer;
  chat.isComposerReady = () => true;
  chat.updateComposer();
  assert.equal(marks.length, 0, 'unfocused programmatic focus must not mark seen');
  assert.ok(noteCalls.includes('terminal:t1'), 'focusing the chat pane syncs tab.focus');
  document.activeElement = chat.input;
  chat.input.event('pointerdown');
  assert.ok(noteCalls.length >= 2, 'pointerdown syncs pane focus');

  // Active window marks on focus() and input focus.
  document.hasFocus = () => true;
  chat.focus();
  assert.equal(marks.length, 1);
  chat.input.blur(); chat.input.focus();
  assert.equal(marks.length, 2);

  // WKWebView key state works when document.hasFocus() is false.
  document.hasFocus = () => false;
  f.context.nativeWindowKey = true;
  chat.focus();
  assert.equal(marks.length, 3);

  // Overview occlusion blocks marking even when focused.
  document.hasFocus = () => true;
  f.context.nativeWindowKey = false;
  document.getElementById = (id) => id === 'overview' ? { hidden: false } : null;
  chat.input.blur();
  chat.focus();
  assert.equal(marks.length, 3, 'Overview occludes the pane');
  document.activeElement = chat.composer;
  chat.updateComposer();
  assert.equal(marks.length, 3, 'updateComposer focus path is guarded by occlusion');

  // A visible floating pane sits above Overview and outside #center.
  f.pane.floating = true;
  chat.focus();
  assert.equal(marks.length, 4, 'visible floating pane marks seen above Overview');
  f.context.floating = { pane: f.pane, visible: () => false };
  chat.input.blur();
  chat.focus();
  assert.equal(marks.length, 4, 'collapsed floating pane is not exempt from occlusion');
  f.context.floating = { pane: f.pane, visible: () => true };
  chat.focus();
  assert.equal(marks.length, 5, 'visible floating pane exempt again');
  f.context.floating = null;
  f.pane.floating = false;

  // holdControlFocus.restoreFocus refuses when blurred or occluded, restores when active.
  const btn = new (f.chat.input.constructor)('button');
  document.getElementById = () => null;
  btn.isConnected = true; btn.hidden = false;
  document.body.append(btn);
  btn.focus();
  const restore = chat.holdControlFocus(btn);
  document.hasFocus = () => false;
  restore(chat.input);
  assert.notEqual(document.activeElement, chat.input, 'blurred restoreFocus does not reclaim focus');
  document.activeElement = btn;
  document.hasFocus = () => true;
  document.getElementById = (id) => id === 'overview' ? { hidden: false } : null;
  restore(chat.input);
  assert.notEqual(document.activeElement, chat.input, 'occluded restoreFocus does not reclaim focus');
  document.activeElement = btn;
  document.getElementById = () => null;
  const restore2 = chat.holdControlFocus(btn);
  restore2(chat.input);
  assert.equal(document.activeElement, chat.input, 'active restoreFocus reclaims focus');
});

test('showOnPress preview activation suppresses markSeen; activate still marks on confirmed activation', () => {
  // Real activate slice: default marks, suppressSeen preview does not.
  const actCode = slice(termSrc, 'function activate(tabId) {', '// ---------- deferred focus ownership');
  const seenLog = [];
  const pChat = { key: 'terminal:t1', chat: { active: true }, unread: () => true, update() {}, ensureOpen() {}, refit() {} };
  const panes = new Map([[pChat.key, pChat]]);
  const tab = { id: 'tab1', tree: { k: 'terminal', id: 't1' }, focus: pChat.key };
  const activate = vm.runInNewContext(`${actCode}\nactivate`, {
    T: () => ({ tabs: [tab], active: 'tab0' }), cur: () => 'ctx1', pendingNewTab: null,
    noteTabSwitch() {}, space: () => ({ tabEls: new Map([['tab1', { hidden: false }]]) }),
    saveUiNow() {}, renderTabs() {}, bgPump() {}, refitRevealedTab() {},
    document: { hidden: false, hasFocus: () => true, getElementById: () => null },
    panes, leafKeys: () => [pChat.key], markSeen: (pane) => seenLog.push(pane.key), requestAnimationFrame: () => 0,
  });
  activate('tab1', { suppressSeen: true });
  assert.deepEqual(seenLog, [], 'preview activation does not clear unread');
  activate('tab1');
  assert.deepEqual(seenLog, ['terminal:t1'], 'confirmed activation marks seen');

  // showOnPress passes suppression to both preview and undo activation.
  const showCode = slice(termSrc, 'export function showOnPress(id) {', '// The terminal the workspace view is showing');
  const calls = [];
  const t = { active: 'tab0', tabs: [{ id: 'tab0' }, { id: 'tab1' }] };
  const showOnPress = vm.runInNewContext(`${showCode.replace(/^export /gm, '')}\nshowOnPress`, {
    termKey: (id) => `terminal:${id}`,
    panes: new Map([['terminal:t1', { key: 'terminal:t1', ctx: 'ctx' }]]),
    T: () => t, cur: () => 'ctx', workspaceStatus: () => 'ready', pendingNewTab: null,
    tabOf: () => t.tabs[1], tabsEl: { querySelectorAll: () => [] },
    activate: (id, opts) => { calls.push([id, opts]); t.active = id; },
  });
  const undo = showOnPress('t1');
  assert.deepEqual(JSON.parse(JSON.stringify(calls)), [['tab1', { suppressSeen: true }]]);
  undo();
  assert.deepEqual(JSON.parse(JSON.stringify(calls.at(-1))), ['tab0', { suppressSeen: true }]);
});

test('markAgentSeen carries stateStartedAt and markTerminalSeen keeps stale seen calls from clearing a newer round', async () => {
  const seenSrc = read('agent-seen.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const host = 'H1';
  const app = { agents: new HostScopedMap(() => host), agentsByWs: new HostScopedMap(() => host), terms: new Map() };
  const emitted = [];
  const apiCalls = [];
  const oldAt = '2026-12-25T00:00:00.000Z';
  const newAt = '2026-12-25T00:05:00.000Z';
  const doneCard = { run: 'r1', state: 'done', unread: true, stateStartedAt: oldAt };
  app.agents.set('r1', doneCard);
  const oldInfo = { id: 't-um', unmanaged: { engine: 'claude', state: 'done', unread: true, stateAt: oldAt } };
  const current = { id: 't-um', unmanaged: { engine: 'claude', state: 'done', unread: true, stateAt: newAt } };
  app.terms.set('t-um', current);
  const fns = vm.runInNewContext(`${seenSrc}\n({ markAgentSeen, markTerminalSeen })`, {
    app, acknowledgeWaiting, activeHostID: () => host,
    waitingSeenReceipt: () => () => {},
    bus: { emit: (ev, payload) => emitted.push([ev, payload]) },
    apiFor: () => ({
      agentSeen: async (...args) => { apiCalls.push(['agent', ...args]); return {}; },
      terminalSeen: async (...args) => { apiCalls.push(['terminal', ...args]); return {}; },
    }),
  });

  await fns.markAgentSeen(doneCard, host);
  assert.deepEqual(JSON.parse(JSON.stringify(apiCalls.find((c) => c[0] === 'agent').slice(1))), ['r1', [], { stateStartedAt: oldAt }]);
  const agentEvt = emitted.find(([ev]) => ev === 'agent-seen')[1];
  assert.equal(agentEvt.stateStartedAt, oldAt);

  await fns.markTerminalSeen(oldInfo, host);
  assert.equal(oldInfo.unmanaged.unread, false, 'the source round itself is cleared');
  assert.equal(current.unmanaged.unread, true, 'a newer finished round stays unread');
  const oldEvt = emitted.filter(([ev]) => ev === 'terminal-seen').at(-1)[1];
  assert.equal(oldEvt.stateStartedAt, oldAt);
  assert.deepEqual(JSON.parse(JSON.stringify(apiCalls.filter((c) => c[0] === 'terminal').at(-1).slice(1))), ['t-um', [], { stateStartedAt: oldAt }]);

  await fns.markTerminalSeen(current, host);
  assert.equal(current.unmanaged.unread, false, 'matching round clears');
  const newEvt = emitted.filter(([ev]) => ev === 'terminal-seen').at(-1)[1];
  assert.equal(newEvt.stateStartedAt, newAt);
});

test('seen-all markSeen uses the latest live card stateStartedAt and receipt for /seen', async () => {
  const host = 'H1';
  const oldAt = new Date(Date.now() - 60_000).toISOString();
  const newAt = new Date().toISOString();
  const oldCard = { run: 'r1', hostID: host, state: 'done', unread: true, stateStartedAt: oldAt };
  const liveCard = { run: 'r1', hostID: host, state: 'done', unread: true, stateStartedAt: newAt };
  const app = { agentsByWs: new HostScopedMap(() => host), agents: new HostScopedMap(() => host) };
  app.agentsByWs.bound(host).set('w1', [liveCard]);
  app.agents.bound(host).set('r1', liveCard);
  const requests = [], receipts = [];
  const source = read('seen-all.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const mod = vm.runInNewContext(`${source}\n({ markSeen })`, {
    app,
    apiFor: () => ({ agentSeen: async (...args) => { requests.push(args); } }),
    activeHostID: () => host, HostScopedMap, sameHostID: (a, b) => a === b,
    bus: { on() {}, emit() {} }, toast: noop,
    waitingSeenReceipt: (h, ids, card) => { receipts.push([h, ids, card]); return () => {}; },
    unseenOf, markAllSeen, keep: keepUnreadModel,
  });
  await mod.markSeen([oldCard]);
  assert.deepEqual(JSON.parse(JSON.stringify(requests[0])), ['r1', [], { stateStartedAt: newAt }]);
  assert.equal(receipts[0][0], host);
  assert.equal(receipts[0][2].stateStartedAt, newAt);
  assert.equal(receipts[0][2], liveCard, 'waitingSeenReceipt uses the latest live card');
  assert.equal(liveCard.unread, false);
  assert.equal(oldCard.unread, true, 'stale list snapshot is not the request identity');
});

test('api.js seen POST bodies include stateStartedAt alongside waitingIDs', async (t) => {
  const { apiFor } = await import('../../js/api.js');
  const { setHostDirectory, setActiveHost, SELF_HOST } = await import('../../js/host-client.js');
  setHostDirectory([]);
  setActiveHost(SELF_HOST);
  const requests = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    requests.push({ url: String(url), body: JSON.parse(init.body) });
    return new Response(JSON.stringify({}), { status: 200, headers: { 'Content-Type': 'application/json' } });
  });
  const at = '2026-12-25T00:05:00.000Z';
  await apiFor(SELF_HOST).agentSeen('run-1', ['q1'], { stateStartedAt: at });
  await apiFor(SELF_HOST).terminalSeen('term-1', ['q2'], { stateStartedAt: at });
  assert.deepEqual(requests[0], { url: '/api/agents/run-1/seen?images=0', body: { waitingIDs: ['q1'], stateStartedAt: at } });
  assert.deepEqual(requests[1], { url: '/api/terminals/term-1/seen', body: { waitingIDs: ['q2'], stateStartedAt: at } });
});

test('sidebar terminal-seen listener compares stateStartedAt and openActivities renders unread-done', async () => {
  const listenerCode = slice(sidebarSrc, "  bus.on('terminal-seen'", '  setInterval(');
  const listeners = new Map();
  const host = 'H1';
  let renders = 0;
  const cache = new HostScopedMap(() => host);
  const list = [
    { id: 't-new', unmanaged: { engine: 'claude', state: 'done', stateAt: '2026-12-25T00:05:00Z', unread: true } },
    { id: 't-old', unmanaged: { engine: 'claude', state: 'done', stateAt: '2026-12-25T00:00:00Z', unread: true } },
    { id: 't-wait', unmanaged: { engine: 'claude', state: 'waiting', stateAt: '2026-12-25T00:01:00Z', unread: true, waitingIDs: ['q1'] } },
  ];
  list._etag = '"e1"'; list._json = '[]';
  cache.set('all', list);
  vm.runInNewContext(`(() => {\n${listenerCode}\n})()`, {
    bus: { on: (ev, fn) => listeners.set(ev, fn) },
    agentTerminalCache: cache, acknowledgeWaiting, hostFocused: () => true,
    renderSoon: () => { renders++; },
  });
  const terminalSeen = listeners.get('terminal-seen');
  terminalSeen({ hostID: host, id: 't-new', waitingIDs: [], stateStartedAt: '2026-12-25T00:00:00Z' });
  assert.equal(list[0].unmanaged.unread, true, 'stale event cannot clear a newer finished round');
  assert.equal(list._etag, '"e1"', 'stale event does not invalidate cache');
  terminalSeen({ hostID: host, id: 't-new', waitingIDs: [], stateStartedAt: '2026-12-25T00:05:00Z' });
  assert.equal(list[0].unmanaged.unread, false);
  assert.equal(list._etag, undefined);
  terminalSeen({ hostID: host, id: 't-wait', waitingIDs: ['q1'], stateStartedAt: '2026-12-25T00:01:00Z' });
  assert.equal(list[2].unmanaged.unread, false);
  assert.ok(renders >= 3);

  // openActivities renders unread-done for a done+unread Agent.
  const openCode = slice(sidebarSrc, 'export async function openActivities(ws) {', '// Root/task operations');
  const statusCalls = [];
  class El {
    constructor(spec, attrs, children) {
      this.spec = spec; this.attrs = attrs && typeof attrs === 'object' ? attrs : {}; this.children = children;
      this.dataset = {}; this.hidden = false; this.tabIndex = -1; this.textContent = '';
    }
    append(...xs) { this.children.push(...xs); }
    replaceChildren(...xs) { this.children = xs; }
    contains() { return false; }
    matches() { return false; }
    querySelectorAll() { return []; }
    setAttribute() {}
    getAttribute() { return null; }
    removeAttribute() {}
  }
  const h = (spec, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof El) { children.unshift(attrs); attrs = {}; }
    const flat = children.flat().filter((x) => x !== null && x !== undefined && x !== false);
    return new El(spec, attrs, flat);
  };
  const cards = [
    { run: 'r-done-unread', ws: 'w', terminal: 't1', title: 'Unread', profile: 'claude', state: 'done', unread: true, attention: 3 },
    { run: 'r-background', ws: 'w', terminal: 't2', title: 'Bg', profile: 'claude', state: 'done', unread: true, attention: 2, backgroundCommands: 2 },
    { run: 'r-asking', ws: 'w', terminal: 't3', title: 'Ask', profile: 'claude', state: 'done', unread: true, attention: 1, endsAsking: '继续吗？' },
  ];
  let modalBody = null;
  const sandbox = {
    app: { wsId: 'w', ui: { ctx: 'ctx' } }, ws: { id: 'w', name: 'W', hostID: 'h' },
    h, icon: () => new El('svg'), deferRender: () => false,
    backgroundControls: () => null, allContexts: () => [{ key: 'ctx', agents: cards }], currentTree: () => '',
    attention: (a) => a.attention || 0, agentExtras: [], agentDisplayText: () => '已完成', stateLabel: () => '已完成',
    agentDisplayStatus: (a) => a.state, uiStatus: (a) => a.state, asking,
    statusEl: (st, opts) => { statusCalls.push([st, opts]); return new El('span.st', {}, []); },
    document: { activeElement: null }, hooks: { pick: async () => true },
    isFocusedWs: () => true, openTerminal: async () => {}, beginNavigation: noop, navSeq: 0,
    navigationIntent: () => () => true, hostFocused: () => true, activeHostID: () => 'h',
    toastError: noop, bus: { on: () => () => {}, emit: noop },
    modal: async (opts) => { modalBody = opts; return null; },
  };
  const openActivities = vm.runInNewContext(`${openCode.replace(/^export /gm, '')}\nopenActivities`, sandbox);
  await openActivities(sandbox.ws);
  assert.ok(modalBody, 'modal opened');
  const statuses = statusCalls.map((c) => c[0]);
  assert.ok(statuses.includes('unread-done'), `done+unread must render unread-done, got ${statuses.join(',')}`);
  assert.ok(statuses.includes('background'), `done+unread with backgroundCommands keeps background, got ${statuses.join(',')}`);
  assert.ok(statuses.includes('waiting'), `done+unread endsAsking keeps waiting, got ${statuses.join(',')}`);

  // A plain done+seen card keeps done.
  cards.splice(0, cards.length, { run: 'r-done-seen', ws: 'w', terminal: 't4', title: 'Seen', profile: 'claude', state: 'done', unread: false, attention: 0 });
  statusCalls.length = 0;
  await openActivities(sandbox.ws);
  assert.deepEqual(statusCalls.map((c) => c[0]), ['done']);
});

test('statusEl maps unread-done to complete.unread-done and circleCheckFilled', () => {
  const code = slice(termSrc, 'const STATUS_CLASS = {', 'export { statusText }').replace(/^export /gm, '');
  const h = (spec, attrs, ...children) => ({ spec, attrs, children });
  const icons = [];
  const { statusEl, stClass, stIcon } = vm.runInNewContext(`${code}\n({ statusEl, stClass, stIcon })`, {
    statusShape, h, icon: (name) => { icons.push(name); return { icon: name }; },
  });
  assert.equal(stClass('unread-done'), 'complete');
  assert.deepEqual(JSON.parse(JSON.stringify(stIcon('unread-done'))), [{ icon: 'circleCheckFilled' }]);
  const node = statusEl('unread-done');
  assert.match(node.spec, /^span\.st\.complete\.unread-done$/);
  assert.equal(node.children[0].icon, 'circleCheckFilled');
  assert.equal(statusText('unread-done'), '已完成（未查看）');
});

test('TerminalPane.update renders unread-done for a done+unread pane while status() stays done', () => {
  const updateCode = slice(termSrc, '  update() {\n    const dedupe', '  // The operation badge of the repository');
  const statusCode = slice(termSrc, 'const STATUS_CLASS = {', 'export { statusText }').replace(/^export /gm, '');
  const mkEl = () => ({
    className: '', hidden: false, title: '', textContent: '', dataset: {},
    classList: { toggle() {}, contains: () => false, add() {} },
    getAttribute() { return null; }, setAttribute() {}, removeAttribute() {}, hasAttribute() { return false; },
    append() {}, querySelector() { return null; }, closest() { return null; }, children: [],
  });
  const icons = [];
  const sandbox = {
    statusShape,
    h: (spec, attrs, ...children) => ({ spec, attrs, children }),
    icon: (name) => { icons.push(name); return { icon: name }; },
    patchChildren: (parent, children) => { parent.children = children; },
    stamp: (node) => node,
    setText: (el, text) => { el.textContent = text; },
    cliLabel: (s) => s || 'Agent',
    cliLogo: () => ({}),
    basename: (s) => s,
    terminalCreatorLines: () => [],
    shortPath: (s) => s,
    paneStateChip: () => null,
    handedText: (x) => x,
    stateLabel: () => '已完成',
    linkUnknown: () => false,
    hostFocused: () => true,
    app: { ws: null, settings: {} },
    takeoverWhenIdle: () => false,
    takeoverHint: () => false,
    takeoverHinted: new Set(),
    toast: noop,
  };
  const update = vm.runInNewContext(`${statusCode}\n({ ${updateCode} }).update`, sandbox);
  const st = mkEl();
  const pane = {
    syncRail: noop, syncEdits: noop, chat: undefined,
    info: { alive: true, cwd: '/repo', title: 'repo', command: ['bash'] },
    agent: { profile: 'claude', run: 'r1' }, ws: 'w', hostID: 'h',
    st, logoEl: mkEl(), nameEl: mkEl(), stateChip: mkEl(), tagEl: mkEl(), remoteEl: mkEl(), dirEl: mkEl(),
    scopeBtn: null, permEl: mkEl(), banner: mkEl(), el: mkEl(),
    label: () => 'Agent', card: () => ({ run: 'r1', state: 'done', unread: true }),
    status: () => 'done', unread: () => true, remote: () => null, logo: () => ({}),
    updateGitOp: noop, updateAgentInfo: noop, refreshLinkNotice: noop, updateSshDrop: noop, showBanner: noop,
    gone: false, setupText: null,
  };
  update.call(pane);
  assert.equal(pane.status(), 'done', 'base status() stays done');
  assert.match(st.className, /unread-done/);
  assert.match(st.className, /complete/);
  assert.equal(st.children[0].icon, 'circleCheckFilled');

  pane.unread = () => false;
  update.call(pane);
  assert.doesNotMatch(st.className, /unread-done/);
  assert.equal(st.children[0].icon, 'circleCheck');
});

test('tabState maps done+unread panes to unread-done while keeping unread and base status', () => {
  const code = slice(termSrc, 'function tabState(tab) {', 'function renderTabs() {');
  const mkPane = (key, { status = 'done', unread = true, attention = 2 } = {}) => ({
    key, agent: { run: key }, status: () => status, unread: () => unread, attention: () => attention,
    card: () => ({ state: 'done', unread, stateStartedAt: '2026-12-25T00:00:00Z' }),
  });
  const panes = new Map([['terminal:p1', mkPane('terminal:p1')]]);
  const tab = { id: 'tab1', focus: 'terminal:p1', tree: { k: 'terminal', id: 'p1' } };
  const tabState = vm.runInNewContext(`${code}\ntabState`, {
    panes, linkUnknown: () => false, agentDisplayText: () => '已完成', stateLabel: () => '已完成', statusText,
    leafKeys: (n) => (n?.k ? [`${n.k}:${n.id}`] : []),
  });
  const state = tabState(tab);
  assert.equal(state.st, 'unread-done');
  assert.equal(state.unread, true);
  assert.equal(panes.get('terminal:p1').status(), 'done');

  panes.get('terminal:p1').unread = () => false;
  panes.get('terminal:p1').attention = () => 0;
  const seen = tabState(tab);
  assert.equal(seen.st, 'done');
  assert.equal(seen.unread, false);
});

test('closing Overview or Settings triggers refreshAgentState for the focused pane', () => {
  const mainSrc = read('main.js');
  const start = mainSrc.indexOf("bus.on('settings-visibility',");
  assert.ok(start > 0);
  const overviewStart = mainSrc.indexOf("bus.on('overview-visibility',", start);
  assert.ok(overviewStart > start);
  const overviewEnd = mainSrc.indexOf('\n});', overviewStart) + 4;
  const code = mainSrc.slice(start, overviewEnd);
  const listeners = new Map();
  let refresh = 0;
  const classes = new Set();
  vm.runInNewContext(code, {
    bus: { on: (ev, fn) => listeners.set(ev, fn) },
    mainEl: { classList: { toggle: (n, on) => { if (n === 'settings-active') { if (on) classes.add(n); else classes.delete(n); } } } },
    settingsEl: {}, overview: { overviewOpen: () => false }, settings: { settingsOpen: () => false },
    syncCenterReveal: noop, applyLayout: noop, requestAnimationFrame: (fn) => fn(),
    term: { refitAll: noop, revealVisibleChats: noop, refreshAgentState: () => { refresh++; } },
    dismissPanel: noop,
  });
  const settings = listeners.get('settings-visibility');
  const overview = listeners.get('overview-visibility');
  settings(true);
  assert.equal(refresh, 0, 'opening Settings does not refresh seen state');
  settings(false);
  assert.equal(refresh, 1, 'closing Settings refreshes the focused pane');
  assert.equal(classes.has('settings-active'), false, 'Settings class removed before refresh');
  overview(true);
  assert.equal(refresh, 1, 'opening Overview does not refresh seen state');
  overview(false);
  assert.equal(refresh, 2, 'closing Overview refreshes the focused pane');
});

test('window focus, visibility restore and native windowFocus true refresh Agent seen state', () => {
  const code = slice(termSrc, 'function reclaimDisplay() {', '// Force WebContent');
  const winListeners = new Map(), docListeners = new Map();
  let refresh = 0;
  const sandbox = {
    window: { addEventListener: (ev, fn) => winListeners.set(ev, fn) },
    document: { visibilityState: 'visible', addEventListener: (ev, fn) => docListeners.set(ev, fn) },
    windowFocus: 0, shownPanes: () => [], refitAll: noop,
    switchTimings: { hidden: noop }, webglPool: { panes: new Map() },
    nativeWindowKey: null, refreshAgentState: () => { refresh++; },
  };
  vm.runInNewContext(code, sandbox);
  winListeners.get('focus')();
  assert.equal(refresh, 1, 'window focus refreshes');
  docListeners.get('visibilitychange')();
  assert.equal(refresh, 2, 'visibility restore refreshes');
  winListeners.get('loom:native')({ detail: { type: 'windowFocus', key: true } });
  assert.equal(refresh, 3, 'native windowFocus true refreshes');
  winListeners.get('loom:native')({ detail: { type: 'windowFocus', key: true } });
  assert.equal(refresh, 3, 'unchanged key state does not repeat');
  winListeners.get('loom:native')({ detail: { type: 'windowFocus', key: false } });
  assert.equal(refresh, 3, 'losing key does not refresh seen state');
});

test('syncBackgroundHostAgents refreshes a background host even when its workspace cache already exists', async () => {
  const code = slice(agentsSrc, 'export function syncBackgroundHostAgents(hostID) {', '// attention changes by time alone');
  const calls = [];
  let focused = false;
  const closedAgentHosts = new Set();
  const cache = new HostScopedMap(() => 'h1');
  cache.set('w1', []);
  cache.set('w2', []);
  const sync = vm.runInNewContext(`${code.replace(/^export /gm, '')}\nsyncBackgroundHostAgents`, {
    hostFocused: () => focused,
    closedAgentHosts,
    catalogOf: () => ({ workspaces: [{ id: 'w1' }, { id: 'w2' }] }),
    app: { agentsByWs: cache },
    refreshAllWorkspaces: async (wsIds, hostID) => { calls.push([wsIds, hostID]); return true; },
  });
  assert.equal(await sync('h1'), true);
  assert.deepEqual(calls, [[['w1', 'w2'], 'h1']], 'cache presence must not skip refresh');
  focused = true;
  assert.equal(await sync('h1'), false);
  focused = false;
  closedAgentHosts.add('h1');
  assert.equal(await sync('h1'), false);
  assert.equal(calls.length, 1);
});
