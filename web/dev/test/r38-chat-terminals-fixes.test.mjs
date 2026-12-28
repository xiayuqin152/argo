// Regression tests for Slice W1 (R38 deep bug hunt):
// Bugs #26, #27, #41, #42, #43, #44, #45, #46.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { HostScopedMap } from '../../js/host-client.js';
import { TermPool } from '../../js/termpool.js';
import { removeEven, splitEven } from '../../js/split-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import * as chatModel from '../../js/agent-chat-model.js';
import * as chatModelModel from '../../js/chat-model-model.js';
import * as deliveryModel from '../../js/delivery-model.js';
import * as ime from '../../js/ime.js';
import * as tools from '../../js/agent-chat-tools-model.js';
import * as quotes from '../../js/agent-chat-quote.js';
import * as railModel from '../../js/agentrail-model.js';
import * as quoteModel from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (src, from, to) => {
  const a = src.indexOf(from);
  const b = src.indexOf(to, a + from.length);
  assert.ok(a >= 0 && b > a, `missing slice: ${from}`);
  return src.slice(a, b);
};
const utilSrc = readJS('util.js');
const utilHelpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
  + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
  + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function makeChatFixture(t, { managed = true, engine = 'claude', hostID = 'host-1', ws = 'ws-1', realNavigation = false } = {}) {
  const dom = createDOM();
  const { document, window, Node } = dom;
  Object.defineProperty(Node.prototype, 'nodeValue', {
    get() { return this.nodeType === 3 ? String(this._text ?? '') : null; },
    set(v) { if (this.nodeType === 3) this._text = String(v ?? ''); },
    configurable: true,
  });
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  Node.prototype.replaceWith = function (...nodes) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    if (at < 0) return;
    const converted = nodes.map((n) => (typeof n === 'string' ? document.createTextNode(n) : n));
    for (const n of converted) { n.remove(); n.parentNode = parent; }
    parent.childNodes.splice(at, 1, ...converted);
    this.parentNode = null;
  };
  Node.prototype.normalize = function () {
    for (let i = 0; i < this.childNodes.length; i++) {
      const child = this.childNodes[i];
      if (child.nodeType === 3) {
        if (child.nodeValue === '') { this.childNodes.splice(i--, 1); child.parentNode = null; continue; }
        while (i + 1 < this.childNodes.length && this.childNodes[i + 1].nodeType === 3) {
          const next = this.childNodes.splice(i + 1, 1)[0];
          child.nodeValue += next.nodeValue;
          next.parentNode = null;
        }
      } else {
        child.normalize();
      }
    }
  };
  Node.prototype.after = function (node) {
    this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null);
  };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document, configurable: true });
  Object.defineProperty(Node.prototype, 'childElementCount', { get: () => this.children.length, configurable: true });
  Node.prototype.select = function () { this._selected = true; };
  document.createTreeWalker = (root) => {
    const texts = [];
    const walk = (n) => {
      for (const c of n.childNodes) {
        if (c.nodeType === 3) texts.push(c);
        else walk(c);
      }
    };
    walk(root);
    let idx = -1;
    return {
      currentNode: null,
      nextNode() {
        idx++;
        if (idx >= texts.length) return null;
        this.currentNode = texts[idx];
        return this.currentNode;
      },
    };
  };
  if (!document.head) { document.head = document.createElement('head'); document.prepend(document.head); }
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  let curHost = hostID;
  let curWs = ws;
  const delivered = [];
  const toasts = [];
  const chatCalls = [];
  const switchModelCalls = [];
  const terminalModelCalls = [];
  const cards = new Map();
  if (managed) {
    cards.set('run-1', {
      run: 'run-1', terminal: 'pane-1', id: 's-1', engine, profile: 'Claude Code',
      state: 'done', cwd: '/repo', usage: { model: 'claude-sonnet-5-5' },
    });
  }
  let pageHandler = (_id, q) => ({
    identity: { engine, session: 's-1', ...(managed ? { run: 'run-1' } : { pid: 101, start: '100', started: '2026-01-01T00:00:00Z' }) },
    source: 'src-1',
    items: [
      { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'first question' },
      { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'first answer' },
    ],
    start: 10,
    end: 30,
    newer: false,
    ...(q.identity ? {} : {}),
  });
  let navHandler = async () => ({
    identity: { engine, session: 's-1', ...(managed ? { run: 'run-1' } : { pid: 101, start: '100', started: '2026-01-01T00:00:00Z' }) },
    items: [],
    start: 0,
    end: 0,
    newer: false,
  });
  let switchModelHandler = async (run, model, opts) => {
    switchModelCalls.push({ run, model, opts });
    return { switched: true, model };
  };
  let terminalModelHandler = async (id, body) => {
    terminalModelCalls.push({ id, body });
    return { switched: true, model: body.model };
  };
  const api = {
    terminalChat: async (id, q = {}, signal = null) => { chatCalls.push({ id, q: { ...q }, signal }); return pageHandler(id, q, signal); },
    terminalChatNavigation: async (id, q = {}, signal = null) => navHandler(id, q, signal),
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
    switchModel: (run, model, opts) => switchModelHandler(run, model, opts),
    terminalModel: (id, body) => terminalModelHandler(id, body),
  };
  class Observer { observe() {} disconnect() {} }
  const app = {
    get wsId() { return curWs; },
    set wsId(v) { curWs = v; },
    home: '/home/dev',
    agents: { bound: () => cards },
  };
  const context = vm.createContext({
    ...dom, ...deliveryModel, ...chatModel, ...chatModelModel, ...ime, ...tools, ...quotes, ...railModel, ...quoteModel,
    ChatWindow, MAX_CODE_CONTEXTS, NodeFilter: { SHOW_TEXT: 4 },
    slashTable: async () => [],
    chatElapsed: () => '1 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (t) => ({ paths: [], displayText: t }), chatImageURL: () => '',
    viewImage() {}, openLocalPath() {}, questionAnswered() {}, copyText() {},
    toast: (...args) => toasts.push(args),
    newAttemptID: () => `att-${Math.random().toString(36).slice(2, 8)}`,
    LINK_WAIT_MS: 1000,
    apiFor: () => api, approvalSnapshotVersion: () => 0, agentApprovalCard: () => context.h('div'),
    activeHostID: () => curHost, visiblePane: () => true, isMac: true, asset: (v) => v,
    app, IntersectionObserver: Observer, ResizeObserver: Observer,
    AbortController, FormData, URL, console, setTimeout, clearTimeout,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
    ...(realNavigation ? {} : {
      ChatNavigation: class {
        constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); }
        reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} highlight(node) { node.classList.add('chat-location'); }
      },
    }),
    ChatRail: null, ChatSelectionBar: null,
  });
  vm.runInContext(`${utilHelpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n) => h('span.i', { dataset: { icon: n } });`, context);
  if (realNavigation) {
    vm.runInContext(`${unmodule(readJS('agent-chat-navigation.js'))}\nglobalThis.ChatNavigation = ChatNavigation;`, context);
  }
  const chatSrc = unmodule(readJS('agent-chat.js')).replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat; globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(async (req) => { delivered.push(req); return { ok: true, delivered: true }; });

  const pane = {
    hostID, ws, id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo',
    agent: managed ? { run: 'run-1', engine } : null,
    info: { id: 'pane-1', cwd: '/repo', unmanaged: managed ? null : { engine, state: 'done', session: { engine, id: 's-1', source: 'src-1' } } },
    el: context.h('section.pane-term'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);
  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.setActive(true, false);
  t.after(() => { if (!chat.disposed) chat.dispose(); });
  return {
    dom, document, chat, pane, cards, app, delivered, toasts, chatCalls, switchModelCalls, terminalModelCalls, context,
    setHost: (h) => { curHost = h; },
    setWs: (w) => { curWs = w; },
    setPageHandler: (fn) => { pageHandler = fn; },
    setNavHandler: (fn) => { navHandler = fn; },
    setSwitchModelHandler: (fn) => { switchModelHandler = fn; },
    setTerminalModelHandler: (fn) => { terminalModelHandler = fn; },
  };
}

// ---------------------------------------------------------------------------
// Bug #26: locateMessage('around') on <=300-block sessions must stay in latest mode
// ---------------------------------------------------------------------------
test('Bug #26: locateMessage keeps latest mode when located.later is false, syncs short-chat stickiness, and preserves history mode when later is true', async (t) => {
  const f = makeChatFixture(t);
  const identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  const smallItems = [
    { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'first' },
    { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'second' },
  ];
  let tailItems = [];
  f.setPageHandler((_id, q) => {
    if ('after' in q) return { identity, source: 'src-1', items: tailItems, start: 30, end: tailItems.length ? 40 : 30, newer: false };
    return { identity, source: 'src-1', items: smallItems, start: 10, end: 30, newer: false };
  });

  await f.chat.load('latest');
  // Case 1: short non-scrollable chat (scrollHeight <= clientHeight) -> stays in latest mode with stuck=true & jump hidden.
  f.chat.scroller.scrollHeight = 300;
  f.chat.scroller.clientHeight = 500;
  f.chat.scroller.scrollTop = 0;
  f.chat.scroller.getBoundingClientRect = () => ({ top: 0 });
  await f.chat.locateMessage({ id: 'u1', offset: 10 }, 'first');
  assert.equal(f.chat.mode, 'latest', 'short session locateMessage must not lock into history mode');
  assert.equal(f.chat.stuck, true, 'non-scrollable short chat remains stuck at bottom');
  assert.equal(f.chat.jump.hidden, true, 'non-scrollable short chat hides spurious jump pill');

  // Live tail polling still runs and delivers new messages!
  tailItems = [{ id: 'a2', offset: 30, type: 'message', role: 'assistant', text: 'live tail' }];
  await f.chat.poll();
  assert.ok(f.chat.items.has('a2'), 'live polling resumes and appends new tail records');

  // Case 2: scrollable <=300-block session locating an upper message -> mode='latest', stuck=false, jump visible; scrolling to bottom resumes catch-up.
  f.chat.scroller.scrollHeight = 1200;
  f.chat.scroller.clientHeight = 400;
  f.chat.scroller.scrollTop = 0;
  await f.chat.locateMessage({ id: 'u1', offset: 10 }, 'first');
  assert.equal(f.chat.mode, 'latest');
  assert.equal(f.chat.stuck, false, 'scrolled-away located message stays detached');
  assert.equal(f.chat.jump.hidden, false, 'scrolled-away located message shows jump pill');
  // Simulate user scrolling back down to bottom.
  f.chat.scroller.scrollTop = 800;
  f.dom.dispatch(f.chat.scroller, 'scroll');
  assert.equal(f.chat.stuck, true);
  assert.equal(f.chat.jump.hidden, true);

  // Case 3: >300-block session locating an older window (later === true) stays in history mode.
  const bigItems = Array.from({ length: 601 }, (_, i) => ({ id: `m${i}`, offset: 0, type: 'message', role: 'assistant', text: `msg ${i}` }));
  f.setPageHandler(() => ({ identity, source: 'src-1', items: bigItems, start: 0, end: 100, newer: false }));
  await f.chat.locateMessage({ id: 'm10', offset: 0 }, 'msg 10');
  assert.equal(f.chat.mode, 'history', 'older window with later===true remains in history mode');
  assert.equal(f.chat.stuck, false);
  assert.equal(f.chat.jump.hidden, false);
});

// ---------------------------------------------------------------------------
// Bug #27: swapPaneTerminal reuses existing pane, deduplicates tabs, handles floating
// ---------------------------------------------------------------------------
test('Bug #27: swapPaneTerminal reuses existing pane without leaking, deduplicates tabs/splits, and preserves floating terminals', () => {
  const termSrc = readJS('terminals.js');
  const swapSrc = slice(termSrc, 'function swapPaneTerminal(old, info) {', '\nconst answerSource =');
  const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
  const paneKey = (n) => `${n.k}:${n.id}`;
  const leafKeys = (n) => leaves(n).map(paneKey);
  const treeHasKey = (n, k) => leafKeys(n).includes(k);
  const replaceLeaf = (n, target, replacement) => (!n ? n : n.k ? (paneKey(n) === target ? replacement : n) : { ...n, a: replaceLeaf(n.a, target, replacement), b: replaceLeaf(n.b, target, replacement) });

  function buildSwapEnv() {
    let activeHost = 'host-a';
    const panes = new HostScopedMap(() => activeHost);
    const termCtx = new HostScopedMap(() => activeHost);
    const spaces = new HostScopedMap(() => activeHost);
    const pool = new TermPool({ release() {} });
    const app = { terms: new HostScopedMap(() => activeHost), ui: { contexts: {} } };
    const broadcasts = new Set(), broadcastMeta = new Map(), broadcastWs = new Map(), zoomed = new Map();
    const calls = { create: 0, deleted: [], rendered: [], focused: [], toasts: [], floatingOps: [] };
    const makePane = (id, ctx, hostID = activeHost) => {
      const classes = new Set();
      return {
        id, key: `terminal:${id}`, kind: 'terminal', hostID, ws: 'ws-1',
        get ctx() { return floating.owns(this) ? floating.state.ctx : termCtx.bound(this.hostID).get(this.id); },
        el: { classList: { add: (c) => classes.add(c), remove: (c) => classes.delete(c), has: (c) => classes.has(c) } },
        disposed: 0, observed: [],
        observeTerminal(info) { this.observed.push(info); },
        dispose({ closed = false } = {}) {
          this.disposed++;
          floating.forget(this);
          pool.delete(`${this.hostID}\0${this.id}`);
          if (panes.bound(this.hostID).get(this.key) === this) panes.bound(this.hostID).delete(this.key);
          this.closedFlag = closed;
        },
      };
    };
    const floating = {
      pane: null,
      state: null,
      owns(p) { return !!p && this.pane === p; },
      replace(id) { calls.floatingOps.push(['replace', id]); this.pane = null; this.state.id = id; },
      attach(p, opts) { calls.floatingOps.push(['attach', p.id, opts]); this.pane = p; pool.pin(`${p.hostID}\0${p.id}`); },
      forget(p) { if (this.owns(p)) { calls.floatingOps.push(['forget-close', p.id]); this.state = null; this.pane = null; } },
    };
    const env = {
      activeHostID: () => activeHost,
      withHost: (info, h = info?.hostID || activeHost) => ({ ...info, hostID: h }),
      apiFor: () => ({ deleteTerminal: async (id) => { calls.deleted.push(id); } }),
      app, panes, termCtx, spaces, pool, floating,
      poolKey: (id, h = activeHost) => `${h}\0${id}`,
      termKey: (id) => `terminal:${id}`,
      isFloating: (p) => floating.owns(p),
      tabOf: (ctx, key) => app.ui.contexts[ctx]?.tabs?.find((t) => treeHasKey(t.tree, key)),
      ctxUi: (ctx) => (app.ui.contexts[ctx] ||= { tabs: [], active: null }),
      treeHasKey, removeEven, replaceLeaf, leafKeys,
      broadcasts, broadcastMeta, broadcastWs, zoomed,
      PANE_TYPES: new Map([['terminal', { create: (leaf) => { calls.create++; const np = makePane(leaf.id, termCtx.get(leaf.id)); pool.add(`${np.hostID}\0${np.id}`, np); return np; } }]]),
      saveUiNow() {},
      reconcileBroadcast() {},
      renderContext: (ctx) => calls.rendered.push(ctx),
      renderTabs() {},
      focusTerminal: (id) => calls.focused.push(id),
      toast: (msg) => calls.toasts.push(msg),
      bus: { emit() {} },
    };
    vm.runInNewContext(`${swapSrc}\nglobalThis.swapPaneTerminal = swapPaneTerminal;`, env);
    return { env, panes, termCtx, spaces, pool, app, broadcasts, broadcastMeta, broadcastWs, zoomed, floating, calls, makePane };
  }

  // 27a: Concurrent refresh already created TerminalPane for info.id in another context's tab.
  {
    const f = buildSwapEnv();
    const oldPane = f.makePane('old-1', 'ctx-1');
    const existing = f.makePane('new-1', 'ctx-2');
    f.panes.set(oldPane.key, oldPane); f.termCtx.set('old-1', 'ctx-1'); f.pool.add('host-a\0old-1', oldPane);
    f.panes.set(existing.key, existing); f.termCtx.set('new-1', 'ctx-2'); f.pool.add('host-a\0new-1', existing);
    f.spaces.set('ctx-1', { order: ['terminal:old-1'] });
    f.spaces.set('ctx-2', { order: ['terminal:new-1'] });
    f.app.ui.contexts['ctx-1'] = { active: 'tab-1', tabs: [{ id: 'tab-1', tree: { k: 'terminal', id: 'old-1' }, focus: 'terminal:old-1' }] };
    f.app.ui.contexts['ctx-2'] = { active: 'tab-dup', tabs: [{ id: 'tab-dup', tree: { k: 'terminal', id: 'new-1' }, focus: 'terminal:new-1' }] };
    f.broadcasts.add('tab-dup'); f.broadcastMeta.set('tab-dup', {}); f.broadcastWs.set('tab-dup', 'ws-1'); f.zoomed.set('tab-dup', { key: 'terminal:new-1' });

    f.env.swapPaneTerminal(oldPane, { id: 'new-1', oldTerminalFree: true });
    assert.equal(f.calls.create, 0, 'existing pane must be reused without constructing a second TerminalPane');
    assert.equal(f.panes.get('terminal:new-1'), existing);
    assert.equal(existing.observed.length, 1, 'reused pane metadata is synced');
    assert.equal(f.app.ui.contexts['ctx-2'].tabs.length, 0, 'duplicate tab in other context is removed');
    assert.equal(f.app.ui.contexts['ctx-2'].active, null);
    assert.equal(f.broadcasts.has('tab-dup'), false);
    assert.equal(f.broadcastMeta.has('tab-dup'), false);
    assert.equal(f.broadcastWs.has('tab-dup'), false);
    assert.equal(f.zoomed.has('tab-dup'), false);
    assert.deepEqual(JSON.parse(JSON.stringify(f.app.ui.contexts['ctx-1'].tabs[0].tree)), { k: 'terminal', id: 'new-1' });
    assert.equal(f.termCtx.get('new-1'), 'ctx-1');
    assert.ok(f.calls.rendered.includes('ctx-2'), 'affected other context is re-rendered');
    assert.equal(oldPane.disposed, 1);
  }

  // 27b: Both old.key and newKey already sit in the same split tab -> old.key removed without duplicating newKey.
  {
    const f = buildSwapEnv();
    const oldPane = f.makePane('old-1', 'ctx-1');
    const existing = f.makePane('new-1', 'ctx-1');
    f.panes.set(oldPane.key, oldPane); f.termCtx.set('old-1', 'ctx-1');
    f.panes.set(existing.key, existing); f.termCtx.set('new-1', 'ctx-1');
    f.spaces.set('ctx-1', { order: ['terminal:old-1', 'terminal:new-1'] });
    f.app.ui.contexts['ctx-1'] = {
      active: 'tab-1',
      tabs: [{ id: 'tab-1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'old-1' }, b: { k: 'terminal', id: 'new-1' } }, focus: 'terminal:old-1' }],
    };
    f.env.swapPaneTerminal(oldPane, { id: 'new-1', oldTerminalFree: true });
    assert.deepEqual(leafKeys(f.app.ui.contexts['ctx-1'].tabs[0].tree), ['terminal:new-1']);
    assert.equal(f.app.ui.contexts['ctx-1'].tabs[0].focus, 'terminal:new-1');
    assert.deepEqual(f.spaces.get('ctx-1').order, ['terminal:new-1']);
  }

  // 27c: Floating terminal takeover with oldTerminalFree: true preserves floating overlay and attaches new pane.
  {
    const f = buildSwapEnv();
    const oldPane = f.makePane('old-f', 'ctx-1');
    f.panes.set(oldPane.key, oldPane); f.termCtx.set('old-f', 'ctx-1'); f.pool.add('host-a\0old-f', oldPane);
    f.floating.state = { hostID: 'host-a', ws: 'ws-1', id: 'old-f', ctx: 'ctx-1', collapsed: false };
    f.floating.pane = oldPane;
    f.pool.pin('host-a\0old-f');
    f.app.ui.contexts['ctx-1'] = { active: 'tab-1', tabs: [{ id: 'tab-1', tree: { k: 'terminal', id: 'old-f' }, focus: 'terminal:old-f' }] };

    f.env.swapPaneTerminal(oldPane, { id: 'new-f', oldTerminalFree: true });
    assert.equal(f.floating.state.id, 'new-f', 'floating overlay survives old.dispose');
    assert.equal(f.floating.pane.id, 'new-f');
    assert.equal(f.calls.floatingOps.some(([op]) => op === 'forget-close'), false, 'old.dispose must not close floating overlay');
    assert.deepEqual(f.calls.focused, [], 'floating takeover must not steal main-view focus');
    assert.deepEqual(JSON.parse(JSON.stringify(f.calls.floatingOps[0])), ['replace', 'new-f']);
    assert.deepEqual(JSON.parse(JSON.stringify(f.calls.floatingOps[1])), ['attach', 'new-f', { focus: true }]);
  }

  // 27d: Floating terminal takeover with oldTerminalFree: false detaches & unpins old pane and moves it to a single new tab.
  {
    const f = buildSwapEnv();
    const oldPane = f.makePane('old-f', 'ctx-1');
    oldPane.el.classList.add('in-floating-terminal');
    f.panes.set(oldPane.key, oldPane); f.termCtx.set('old-f', 'ctx-1'); f.pool.add('host-a\0old-f', oldPane);
    f.floating.state = { hostID: 'host-a', ws: 'ws-1', id: 'old-f', ctx: 'ctx-1', collapsed: true };
    f.floating.pane = oldPane;
    f.pool.pin('host-a\0old-f');
    f.app.ui.contexts['ctx-1'] = { active: 'tab-1', tabs: [{ id: 'tab-1', tree: { k: 'terminal', id: 'old-f' }, focus: 'terminal:old-f' }] };

    f.env.swapPaneTerminal(oldPane, { id: 'new-f', oldTerminalFree: false });
    assert.equal(oldPane.disposed, 0);
    assert.equal(oldPane.el.classList.has('in-floating-terminal'), false, 'old pane loses floating class');
    assert.equal(f.pool.pinned.has('host-a\0old-f'), false, 'old pane is unpinned from pool');
    assert.equal(f.app.ui.contexts['ctx-1'].tabs.length, 2);
    assert.deepEqual(leafKeys(f.app.ui.contexts['ctx-1'].tabs[0].tree), ['terminal:new-f']);
    assert.deepEqual(leafKeys(f.app.ui.contexts['ctx-1'].tabs[1].tree), ['terminal:old-f']);
    assert.deepEqual(JSON.parse(JSON.stringify(f.calls.floatingOps.at(-1))), ['attach', 'new-f', { focus: false }], 'collapsed floating terminal stays collapsed');
  }
});

// ---------------------------------------------------------------------------
// Bug #41: /model <id> enforces chatModelBlock, modelSwitching lock, and error recovery
// ---------------------------------------------------------------------------
test('Bug #41: Claude /model <id> respects chatModelBlock, acquires modelSwitching lock, blocks concurrent sends, and restores command on failure', async (t) => {
  const f = makeChatFixture(t, { managed: true, engine: 'claude' });
  await f.chat.load('latest');

  // 1. Blocked by chatModelBlock (pending unconfirmed delivery) -> keeps draft intact, zero API calls.
  f.chat.pending.push({ id: 'p1', text: 'in-flight', context: { identity: f.chat.identity } });
  f.chat.input.value = '/model claude-opus-5-5';
  f.chat.updateComposer();
  await f.chat.send();
  assert.equal(f.switchModelCalls.length, 0, 'blocked /model must not call switchModel');
  assert.equal(f.chat.input.value, '/model claude-opus-5-5', 'blocked /model must not erase composer draft');
  assert.match(f.chat.notice.textContent, /投递/);
  f.chat.pending.length = 0;

  // 2. While switchModel is in flight: modelSwitching lock is held, buttons disabled, concurrent send & /model blocked!
  const inflight = deferred();
  f.setSwitchModelHandler((run, model, opts) => {
    f.switchModelCalls.push({ run, model, opts });
    return inflight.promise;
  });
  f.chat.input.value = '/model claude-opus-5-5';
  f.chat.updateComposer();
  const pendingSwitch = f.chat.send();
  assert.ok(f.chat.modelSwitching, 'modelSwitching lock acquired');
  assert.equal(f.chat.modelBtn.disabled, true);
  assert.equal(f.chat.sendBtn.disabled, true);
  assert.equal(f.chat.attachBtn.disabled, true);
  assert.equal(f.chat.input.value, '', 'composer cleared once lock acquired');

  // Attempt concurrent send and concurrent /model while locked -> both refused!
  f.chat.input.value = 'concurrent message';
  await f.chat.send();
  assert.equal(f.delivered.length, 0, 'concurrent PTY send blocked while /model is in flight');
  await f.chat.switchClaudeModelInPlace('claude-haiku-5-5');
  assert.equal(f.switchModelCalls.length, 1, 'concurrent /model switch blocked');

  // Resolve switch -> lock released, buttons restored, user typed text untouched!
  inflight.resolve({ switched: true, model: 'claude-opus-5-5' });
  await pendingSwitch;
  assert.equal(f.chat.modelSwitching, null);
  assert.equal(f.chat.modelBtn.disabled, false);
  assert.equal(f.chat.sendBtn.disabled, false);
  assert.equal(f.chat.input.value, 'concurrent message');

  // 3. Failure restores /model <id> when composer is empty, records failedModelSwitch, and emits retry toast!
  f.chat.input.value = '/model claude-opus-5-5';
  f.chat.updateComposer();
  f.setSwitchModelHandler(async () => { throw new Error('timeout waiting prompt'); });
  await f.chat.send();
  assert.equal(f.chat.modelSwitching, null);
  assert.equal(f.chat.modelBtn.disabled, false);
  assert.equal(f.chat.input.value, '/model claude-opus-5-5', 'failed /model restores command to empty composer');
  assert.equal(f.chat.failedModelSwitch?.model, 'claude-opus-5-5');
  assert.ok(f.toasts.some((args) => args[1] === 'err' && args[2]?.action?.label === '重试'), 'failed /model offers retry toast');

  // 4. switched === false also restores command when composer is empty.
  f.chat.input.value = '/model claude-opus-5-5';
  f.chat.updateComposer();
  f.setSwitchModelHandler(async () => ({ switched: false, message: 'unconfirmed' }));
  await f.chat.send();
  assert.equal(f.chat.input.value, '/model claude-opus-5-5');
  assert.match(f.chat.notice.textContent, /模型未切换/);
});

// ---------------------------------------------------------------------------
// Bug #42: closeTabs guards disappeared panes and workspace/host navigation
// ---------------------------------------------------------------------------
test('Bug #42: closeTabs handles panes disappearing during async queueNoteOf and aborts on workspace/host switch during dialogs', async () => {
  const termSrc = readJS('terminals.js');
  const closeTabsSrc = slice(termSrc, 'async function closeTabs(ids, why) {', '\n// FT15-02 收拾这个上下文');
  const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
  const leafKeys = (n) => leaves(n).map((l) => `${l.k}:${l.id}`);

  function buildCloseTabsEnv() {
    let host = 'host-a', ws = 'ws-a', activeCtx = 'ctx';
    const panes = new HostScopedMap(() => host);
    const layouts = new Map();
    const broadcasts = new Set(), broadcastMeta = new Map(), broadcastWs = new Map();
    const closedBatches = [], confirmCalls = [], tileCalls = [];
    let queueGate = null, confirmGate = null, tileGate = null;
    const ui = (c = activeCtx) => {
      const k = `${host}/${ws}/${c}`;
      if (!layouts.has(k)) layouts.set(k, { tabs: [] });
      return layouts.get(k);
    };
    const enter = (h, w, c = 'ctx') => { host = h; ws = w; activeCtx = c; ui(c); };
    const enterCtx = (c) => { activeCtx = c; ui(c); };
    enter(host, ws, activeCtx);
    const env = {
      panes, broadcasts, broadcastMeta, broadcastWs, leafKeys,
      focusRef: () => ({ hostID: host, wsID: ws }),
      stillFocused: (ref) => ref.hostID === host && ref.wsID === ws,
      cur: () => activeCtx,
      T: () => ui(activeCtx),
      ctxUi: (c) => ui(c),
      asksBeforeClose: (p) => !!p?.needsConfirm,
      queueNoteOf: async () => (queueGate ? queueGate.promise : ''),
      closeTabText: (names, n) => ({ title: `close ${n}`, body: names, ok: '关闭' }),
      bgOf: () => ({ count: 0, names: [] }),
      isTileTab: (t) => !!t.tile,
      confirmTileClose: async (tiles, body) => { tileCalls.push({ tiles: [...tiles].map((t) => t.id), body }); return tileGate ? tileGate.promise : null; },
      confirmDialog: async (title, body) => { confirmCalls.push({ title, body }); return confirmGate ? confirmGate.promise : true; },
      applyBroadcast() {},
      bus: { emit() {} },
      closeBatch: async (keys, why) => { closedBatches.push({ host, ws, keys: [...keys], why }); return keys.length; },
      batchClosedToast() {},
      toast() {},
      shortcutOf: () => '⌘⇧T',
    };
    vm.runInNewContext(`${closeTabsSrc}\nglobalThis.closeTabs = closeTabs;`, env);
    return {
      env, panes, ui, enter, enterCtx, broadcasts, closedBatches, confirmCalls, tileCalls,
      setQueueGate: (g) => { queueGate = g; },
      setConfirmGate: (g) => { confirmGate = g; },
      setTileGate: (g) => { tileGate = g; },
    };
  }

  // 42a: One of two live panes disappears while queueNoteOf is awaiting -> no TypeError, prompts only surviving pane!
  {
    const f = buildCloseTabsEnv();
    const p1 = { key: 'terminal:a', agent: { run: 'r1' }, needsConfirm: true, info: { alive: true }, label: () => 'Pane A' };
    const p2 = { key: 'terminal:b', agent: { run: 'r2' }, needsConfirm: true, info: { alive: true }, label: () => 'Pane B' };
    f.panes.set(p1.key, p1); f.panes.set(p2.key, p2);
    f.ui().tabs.push({ id: 't1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'a' }, b: { k: 'terminal', id: 'b' } } });
    const qg = deferred(); f.setQueueGate(qg);
    const p = f.env.closeTabs(['t1'], 'tab');
    f.panes.delete('terminal:a'); // pane A disappeared during async queue fetch!
    qg.resolve('有 1 条排队消息');
    await p;
    assert.equal(f.confirmCalls.length, 1);
    assert.equal(f.confirmCalls[0].body, '「Pane B」', 'disappeared pane A is excluded without throwing TypeError');
    assert.deepEqual(f.closedBatches, [{ host: 'host-a', ws: 'ws-a', keys: ['terminal:b'], why: 'tab' }]);
  }

  // 42b: User navigates to another workspace while confirmDialog is open -> confirming aborts and never closes destination panes!
  {
    const f = buildCloseTabsEnv();
    const p1 = { key: 'terminal:shared', agent: { run: 'r1' }, needsConfirm: true, info: { alive: true }, label: () => 'Src' };
    f.panes.set(p1.key, p1);
    f.ui().tabs.push({ id: 't1', tree: { k: 'terminal', id: 'shared' } });
    f.broadcasts.add('t1');
    const cg = deferred(); f.setConfirmGate(cg);
    const p = f.env.closeTabs(['t1'], 'tab');
    await Promise.resolve();
    await Promise.resolve();
    f.enter('host-b', 'ws-b');
    const destPane = { key: 'terminal:shared', agent: { run: 'r2' }, info: { alive: true }, label: () => 'Dest' };
    f.panes.set(destPane.key, destPane);
    f.ui().tabs.push({ id: 't1', tree: { k: 'terminal', id: 'shared' } });
    cg.resolve(true);
    await p;
    assert.equal(f.closedBatches.length, 0, 'navigation during confirmDialog must not close destination panes');
    assert.equal(f.broadcasts.has('t1'), true, 'source/destination broadcast state is not clobbered after navigation');
  }

  // 42c: tile === 'back' forwards why to recursive closeTabs call.
  {
    const f = buildCloseTabsEnv();
    const pTile = { key: 'terminal:t', needsConfirm: false, info: { alive: false }, label: () => 'Tile' };
    const pRest = { key: 'terminal:r', needsConfirm: false, info: { alive: false }, label: () => 'Rest' };
    f.panes.set(pTile.key, pTile); f.panes.set(pRest.key, pRest);
    f.ui().tabs.push(
      { id: 'tile-1', tile: true, tree: { k: 'terminal', id: 't' } },
      { id: 'rest-1', tile: false, tree: { k: 'terminal', id: 'r' } },
    );
    const tg = deferred(); f.setTileGate(tg);
    const p = f.env.closeTabs(['tile-1', 'rest-1'], 'other');
    tg.resolve('back');
    await p;
    assert.deepEqual(f.closedBatches, [{ host: 'host-a', ws: 'ws-a', keys: ['terminal:r'], why: 'other' }]);
  }

  // R10a: Untiling a tile tab during async queueNoteOf never kills its restored panes!
  {
    const f = buildCloseTabsEnv();
    const pTile = { key: 'terminal:t1', agent: { run: 'r1' }, needsConfirm: true, info: { alive: true }, label: () => 'Tiled' };
    const pOther = { key: 'terminal:o1', needsConfirm: false, info: { alive: true }, label: () => 'Other' };
    f.panes.set(pTile.key, pTile); f.panes.set(pOther.key, pOther);
    f.ui().tabs.push(
      { id: 'tile-1', tile: true, tree: { k: 'terminal', id: 't1' } },
      { id: 'tab-2', tile: false, tree: { k: 'terminal', id: 'o1' } },
    );
    const qg = deferred(); f.setQueueGate(qg);
    const p = f.env.closeTabs(['tile-1', 'tab-2'], 'other');
    // Untile tile-1 while queueNoteOf awaits: tile-1 disappears and pTile moves back to its own tab while staying live in panes!
    f.ui().tabs = [
      { id: 'restored-tab', tile: false, tree: { k: 'terminal', id: 't1' } },
      f.ui().tabs[1],
    ];
    qg.resolve('');
    await p;
    assert.equal(f.tileCalls.length, 0, 'untiled tile tab skips confirmTileClose');
    assert.deepEqual(f.closedBatches, [{ host: 'host-a', ws: 'ws-a', keys: ['terminal:o1'], why: 'other' }], 'untiled panes are never killed');
  }

  // R10b: reconcile() cloning tab objects by reference preserves id matching for confirmTileClose, tile === 'back', and broadcast cleanup.
  {
    const f = buildCloseTabsEnv();
    const pTile = { key: 'terminal:t1', agent: { run: 'r1' }, needsConfirm: true, info: { alive: true }, label: () => 'Tiled' };
    const pRest = { key: 'terminal:r1', needsConfirm: false, info: { alive: true }, label: () => 'Rest' };
    f.panes.set(pTile.key, pTile); f.panes.set(pRest.key, pRest);
    f.ui().tabs.push(
      { id: 'tile-1', tile: true, tree: { k: 'terminal', id: 't1' } },
      { id: 'rest-1', tile: false, tree: { k: 'terminal', id: 'r1' } },
    );
    f.broadcasts.add('rest-1');
    const qg = deferred(); f.setQueueGate(qg);
    const tg = deferred(); f.setTileGate(tg);
    const p = f.env.closeTabs(['tile-1', 'rest-1'], 'other');
    // reconcile() replaces tab objects with shallow clones keeping the same ids!
    f.ui().tabs = f.ui().tabs.map((tab) => ({ ...tab, tree: { ...tab.tree } }));
    qg.resolve('');
    await new Promise((r) => setImmediate(r));
    assert.deepEqual(f.tileCalls.map((c) => c.tiles), [['tile-1']], 'cloned tile tab still matched by id');
    // Clone again during confirmTileClose before resolving 'back'.
    f.ui().tabs = f.ui().tabs.map((tab) => ({ ...tab, tree: { ...tab.tree } }));
    tg.resolve('back');
    await p;
    assert.equal(f.broadcasts.has('rest-1'), false, 'surviving cloned tab broadcast cleared');
    assert.deepEqual(f.closedBatches, [{ host: 'host-a', ws: 'ws-a', keys: ['terminal:r1'], why: 'other' }]);
  }

  // R10c: Same-workspace context switch (cur() !== ctx) during confirmTileClose ('back') aborts instead of recursing in wrong context.
  {
    const f = buildCloseTabsEnv();
    const pTile = { key: 'terminal:t1', needsConfirm: false, info: { alive: true }, label: () => 'Tiled' };
    const pRest = { key: 'terminal:r1', needsConfirm: false, info: { alive: true }, label: () => 'Rest' };
    const pCtx2 = { key: 'terminal:c2', needsConfirm: false, info: { alive: true }, label: () => 'Ctx2' };
    f.panes.set(pTile.key, pTile); f.panes.set(pRest.key, pRest); f.panes.set(pCtx2.key, pCtx2);
    f.ui('ctx').tabs.push(
      { id: 'tile-1', tile: true, tree: { k: 'terminal', id: 't1' } },
      { id: 'shared-id', tile: false, tree: { k: 'terminal', id: 'r1' } },
    );
    f.ui('ctx-2').tabs.push({ id: 'shared-id', tile: false, tree: { k: 'terminal', id: 'c2' } });
    f.broadcasts.add('shared-id');
    const tg = deferred(); f.setTileGate(tg);
    const p = f.env.closeTabs(['tile-1', 'shared-id'], 'other');
    f.enterCtx('ctx-2'); // same host + same ws, different context!
    tg.resolve('back');
    await p;
    assert.equal(f.closedBatches.length, 0, 'context switch aborts tile === back without closing target context tab');
    assert.equal(f.broadcasts.has('shared-id'), true, 'context switch leaves broadcasts untouched');
  }

  // R10d: Idle pane becoming busy during await prompts confirmDialog (and if busy during confirmDialog, is spared without silent kill).
  {
    const f = buildCloseTabsEnv();
    const p1 = { key: 'terminal:p1', agent: { run: 'r1' }, needsConfirm: true, info: { alive: true }, label: () => 'Busy1' };
    const p2 = { key: 'terminal:p2', needsConfirm: false, info: { alive: true }, label: () => 'Idle2' };
    const p3 = { key: 'terminal:p3', needsConfirm: false, info: { alive: true }, label: () => 'Idle3' };
    f.panes.set(p1.key, p1); f.panes.set(p2.key, p2); f.panes.set(p3.key, p3);
    f.ui().tabs.push(
      { id: 't1', tile: true, tree: { k: 'terminal', id: 'p1' } },
      { id: 't2', tile: false, tree: { k: 'terminal', id: 'p2' } },
      { id: 't3', tile: false, tree: { k: 'terminal', id: 'p3' } },
    );
    f.broadcasts.add('t3');
    const tg = deferred(); f.setTileGate(tg);
    const cg = deferred(); f.setConfirmGate(cg);
    const p = f.env.closeTabs(['t1', 't2', 't3'], 'other');
    await new Promise((r) => setImmediate(r));
    // During confirmTileClose, p2 becomes busy (was not in tileLive)!
    p2.needsConfirm = true;
    tg.resolve('end');
    await new Promise((r) => setImmediate(r));
    assert.equal(f.confirmCalls.length, 1, 'newly busy p2 triggers confirmDialog even after tile === end');
    assert.equal(f.confirmCalls[0].body, '「Idle2」');
    // During confirmDialog, p3 ALSO becomes busy (not in confirmed)!
    p3.needsConfirm = true;
    cg.resolve(true);
    await p;
    assert.deepEqual(f.closedBatches, [{ host: 'host-a', ws: 'ws-a', keys: ['terminal:p1', 'terminal:p2'], why: 'other' }], 'p3 that became busy during confirmDialog is spared');
    assert.equal(f.broadcasts.has('t3'), true, 'spared tab broadcast is preserved');
  }
});

// ---------------------------------------------------------------------------
// Bug #43: HostScopedMap binding in split(), newTerminal(), retireHost(), clearWorkspaceView()
// ---------------------------------------------------------------------------
test('Bug #43: split(), newTerminal(), retireHost(), and clearWorkspaceView() clean up host-bound pending placeholders across host switches', async () => {
  const termSrc = readJS('terminals.js');
  const clearSrc = slice(termSrc, 'function clearWorkspaceView() {', '// A host left the page').replace(/^export /gm, '');
  const newTermSrc = slice(termSrc, 'export async function newTerminal(', '// UX-C04:').replace(/^export /, '');
  const splitSrc = slice(termSrc, 'async function split(key,', '// FT110-01 均分窗格');

  let host = 'host-a', ws = 'ws-1';
  const panes = new HostScopedMap(() => host);
  const spaces = new HostScopedMap(() => host);
  const termCtx = new HostScopedMap(() => host);
  const pendingSplits = new HostScopedMap(() => host);
  const pendingNewTabs = new HostScopedMap(() => host);
  const splitReqs = new Map(), newTabReqs = new Map();
  let removedEls = 0;
  const makeEl = () => ({
    hidden: false, isConnected: true,
    append() {}, remove() { removedEls++; }, contains() { return false; }, focus() {},
  });
  const spaceObj = () => ({ el: makeEl(), tabEls: new Map(), order: [] });
  const env = {
    app: { get wsId() { return ws; }, ws: { id: 'ws-1' }, terms: new HostScopedMap(() => host) },
    activeHostID: () => host,
    focusRef: () => ({ hostID: host, wsID: ws }),
    stillFocused: (ref) => ref.hostID === host && ref.wsID === ws,
    apiFor: (h) => ({
      createTerminalIO: () => (splitReqs.has(h) ? splitReqs.get(h).promise : newTabReqs.get(h).promise),
    }),
    panes, spaces, termCtx, pendingSplits, pendingNewTabs,
    pendingNewTab: null, pendingNewSerial: 0,
    isFloating: () => false,
    cur: () => 'ctx',
    defaultRoot: () => '/repo',
    size: () => ({ cols: 80, rows: 24 }),
    space: (ctx) => {
      if (!spaces.has(ctx)) spaces.set(ctx, spaceObj());
      return spaces.get(ctx);
    },
    h: () => makeEl(),
    document: { activeElement: null },
    renderTabs() {}, renderContext() {}, renderTab() {}, exitPaneZoom() {},
    toast() {}, toastError() {}, failureContext: () => ({}), bus: { emit() {} },
    tabOf: () => ({ id: 'tab-1', tree: { k: 'terminal', id: 'src' } }),
    contextOf: () => 'ctx',
    splitEven,
  };
  vm.runInNewContext(`${clearSrc}\n${newTermSrc}\n${splitSrc}\nglobalThis.fns = { clearWorkspaceView, retireHost, newTerminal, split, getPendingNewTab: () => pendingNewTab };`, env);

  // 43a: split() started on host-a, host switches to host-b before createTerminalIO settles -> host-a pendingSplits cleaned up, host-b untouched!
  const paneA = { id: 'src', key: 'terminal:src', kind: 'terminal', ctx: 'ctx', el: makeEl(), info: { cwd: '/repo' }, term: { cols: 80, rows: 24 } };
  panes.bound('host-a').set(paneA.key, paneA);
  const splitGateA = deferred();
  splitReqs.set('host-a', splitGateA);
  const splitPromise = env.fns.split('terminal:src', 'h');
  assert.equal(pendingSplits.bound('host-a').get('terminal:src')?.length, 1);

  // Switch active host to host-b with its own pending split entry on the same key!
  host = 'host-b';
  pendingSplits.bound('host-b').set('terminal:src', [{ tab: { id: 'tab-b' }, dir: 'h' }]);
  splitGateA.reject(new Error('timed out'));
  assert.equal(await splitPromise, false);
  assert.equal(pendingSplits.bound('host-a').has('terminal:src'), false, 'host-a pendingSplits entry removed despite active host being host-b');
  assert.equal(pendingSplits.bound('host-b').get('terminal:src')?.length, 1, 'host-b pendingSplits entry untouched');

  // 43b: newTerminal() started on host-a, host switches to host-b -> finally deletes from host-a, not host-b!
  splitReqs.clear();
  host = 'host-a';
  const newTabGateA = deferred();
  newTabReqs.set('host-a', newTabGateA);
  const newTabPromise = env.fns.newTerminal('/repo');
  assert.equal(pendingNewTabs.bound('host-a').size, 1);
  const pendingA = [...pendingNewTabs.bound('host-a').values()][0];
  assert.equal(pendingA.hostID, 'host-a');

  host = 'host-b';
  pendingNewTabs.bound('host-b').set(pendingA.id, { id: pendingA.id, hostID: 'host-b', el: makeEl() });
  newTabGateA.reject(new Error('network error'));
  assert.equal(await newTabPromise, false);
  assert.equal(pendingNewTabs.bound('host-a').size, 0, 'host-a pendingNewTabs cleaned up');
  assert.equal(pendingNewTabs.bound('host-b').size, 1, 'host-b pendingNewTabs untouched');

  // 43c: retireHost('host-a') clears host-a pendingNewTabs, pendingSplits, and host-a pendingNewTab without touching host-b!
  host = 'host-a';
  const gate2 = deferred();
  newTabReqs.set('host-a', gate2);
  const p2 = env.fns.newTerminal('/repo');
  pendingSplits.bound('host-a').set('terminal:x', [{ dir: 'h' }]);
  const beforeRemoved = removedEls;
  env.fns.retireHost('host-a');
  assert.equal(pendingNewTabs.bound('host-a').size, 0);
  assert.equal(pendingSplits.bound('host-a').size, 0);
  assert.equal(env.fns.getPendingNewTab(), null);
  assert.ok(removedEls > beforeRemoved, 'retireHost removes pending placeholder DOM');
  assert.equal(pendingNewTabs.bound('host-b').size, 1, 'retireHost(host-a) leaves host-b alone');
  gate2.reject(new Error('aborted'));
  await p2;

  // 43d: clearWorkspaceView() also clears pendingSplits on active host.
  host = 'host-b';
  assert.equal(pendingSplits.bound('host-b').size, 1);
  env.fns.clearWorkspaceView();
  assert.equal(pendingSplits.bound('host-b').size, 0, 'clearWorkspaceView clears pendingSplits');
  assert.equal(pendingNewTabs.bound('host-b').size, 0);
});

// ---------------------------------------------------------------------------
// Bug #44: ChatNavigation normalizes text nodes on re-highlight, clears marks on close/reset, guards null activeElement
// ---------------------------------------------------------------------------
test('Bug #44: ChatNavigation normalizes text nodes for query refinement, clears marks on close/reset, and guards null activeElement', () => {
  const dom = createDOM();
  const { document, Node } = dom;
  // Implement browser-spec Text.nodeValue, replaceWith(string|Node), and normalize() for realistic text-node splitting!
  Object.defineProperty(Node.prototype, 'nodeValue', {
    get() { return this.nodeType === 3 ? String(this._text ?? '') : null; },
    set(v) { if (this.nodeType === 3) this._text = String(v ?? ''); },
    configurable: true,
  });
  Node.prototype.replaceWith = function (...items) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    if (at < 0) return;
    const nodes = items.map((item) => (typeof item === 'string' ? document.createTextNode(item) : item));
    for (const n of nodes) { n.remove(); n.parentNode = parent; }
    parent.childNodes.splice(at, 1, ...nodes);
    this.parentNode = null;
  };
  Node.prototype.normalize = function () {
    for (let i = 0; i < this.childNodes.length; i++) {
      const child = this.childNodes[i];
      if (child.nodeType === 3) {
        if (child.nodeValue === '') { this.childNodes.splice(i--, 1); child.parentNode = null; continue; }
        while (i + 1 < this.childNodes.length && this.childNodes[i + 1].nodeType === 3) {
          const next = this.childNodes.splice(i + 1, 1)[0];
          child.nodeValue += next.nodeValue;
          next.parentNode = null;
        }
      } else {
        child.normalize();
      }
    }
  };
  document.createTreeWalker = (root) => {
    const texts = [];
    const walk = (n) => {
      for (const c of n.childNodes) {
        if (c.nodeType === 3) texts.push(c);
        else walk(c);
      }
    };
    walk(root);
    let idx = -1;
    return {
      currentNode: null,
      nextNode() {
        idx++;
        if (idx >= texts.length) return null;
        this.currentNode = texts[idx];
        return this.currentNode;
      },
    };
  };

  const scope = { ...dom, ChatWindow, ...ime, NodeFilter: { SHOW_TEXT: 4 }, setTimeout, clearTimeout };
  const navSrc = unmodule(readJS('agent-chat-navigation.js'));
  vm.runInNewContext(`${utilHelpers}\nglobalThis.icon = (n) => h('span.i', { dataset: { icon: n } });\n${navSrc}\nglobalThis.ChatNavigation = ChatNavigation;`, scope);

  const list = scope.h('div.chat-list');
  const svText = scope.h('div.sv-text', 'Found error handling issue');
  const article = scope.h('article.chat-message', svText);
  list.append(article);
  const chat = { el: scope.h('section.agent-chat', list), list, focus() {}, agentLabel: 'Claude' };
  const nav = new scope.ChatNavigation(chat);

  // 1. Highlight 'err', then refine to 'error' on the SAME reused DOM article -> must merge split text nodes and match 'error'!
  nav.highlight(article, 'err');
  assert.equal(article.querySelectorAll('mark[data-chat-find]').length, 1);
  assert.equal(article.querySelector('mark[data-chat-find]').textContent, 'err');

  nav.highlight(article, 'error');
  const refinedMarks = article.querySelectorAll('mark[data-chat-find]');
  assert.equal(refinedMarks.length, 1, 'normalizing unmerged Text nodes allows refined query to match across boundary');
  assert.equal(refinedMarks[0].textContent, 'error');
  assert.equal(svText.textContent, 'Found error handling issue');

  // 2. close() clears both .chat-location AND mark[data-chat-find] AND normalizes text nodes!
  nav.close(false);
  assert.equal(article.classList.contains('chat-location'), false);
  assert.equal(article.querySelectorAll('mark[data-chat-find]').length, 0);
  assert.equal(svText.childNodes.length, 1, 'close() normalizes unwrapped text nodes');

  // 3. reset() also clears mark[data-chat-find] and .chat-location!
  nav.highlight(article, 'handling');
  assert.equal(article.querySelectorAll('mark[data-chat-find]').length, 1);
  nav.reset();
  assert.equal(article.classList.contains('chat-location'), false);
  assert.equal(article.querySelectorAll('mark[data-chat-find]').length, 0);

  // 4. rememberFocus() with document.activeElement === null does not throw TypeError!
  document.activeElement = null;
  assert.doesNotThrow(() => nav.rememberFocus());
  assert.equal(nav.returnFocus, null);
  nav.dispose();
});

// ---------------------------------------------------------------------------
// Bug #45: Inline comment edits never silently discard on blur/Send/view-switch/reload/dispose
// ---------------------------------------------------------------------------
test('Bug #45: inline comment edits surface validation errors on blur/Send instead of sending stale text, and flush valid edits across lifecycle hooks', async (t) => {
  const f = makeChatFixture(t);
  await f.chat.load('latest');
  assert.equal(f.chat.addMessageComment('excerpt 1', { speaker: 'Claude', comment: 'initial-note', messageId: 'a1', offset: 20 }), true);
  assert.equal(f.chat.addMessageComment('excerpt 2', { speaker: 'Claude', comment: 'second-note', messageId: 'a1', offset: 20 }), true);

  // Enter edit mode on comment #1.
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-body').click();
  let editChip = f.chat.attachmentList.querySelector('.chat-attachment-comment.is-editing');
  let editInput = editChip.querySelector('.chat-comment-edit');
  assert.ok(editInput);

  // 1. Oversized edit (> 20 KiB) on focusout keeps editor open and sets notice (never silently reverts!).
  const oversized = '中'.repeat(7000);
  editInput.value = oversized;
  f.dom.dispatch(editChip, 'focusout', { relatedTarget: f.chat.sendBtn });
  assert.ok(f.chat.editingComment, 'oversized edit stays open on focusout');
  assert.match(f.chat.notice.textContent, /20 KiB/);
  assert.equal(f.chat.attachmentList.querySelector('.chat-comment-edit').value, oversized);

  // 2. Send buttons prevent mousedown focus shift while editing a comment.
  for (const btn of [f.chat.sendBtn, f.chat.interjectBtn, f.chat.interruptSendBtn]) {
    let prevented = false;
    f.dom.dispatch(btn, 'mousedown', { preventDefault() { prevented = true; } });
    assert.equal(prevented, true, `${btn.className} prevents mousedown blur during comment edit`);
  }

  // 3. Clicking Send with invalid edit aborts delivery (does NOT send stale unedited comment!).
  await f.chat.send();
  assert.equal(f.delivered.length, 0, 'invalid comment edit must abort send() instead of sending stale text');
  assert.ok(f.chat.editingComment, 'editor stays open after blocked send');

  // 4. Clicking another comment chip while active edit is invalid refuses switch and keeps invalid edit open.
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[1].querySelector('.chat-attachment-comment-body').click();
  assert.equal(f.chat.editingComment, f.chat.attachments[0], 'chip switch refused while edit is invalid');

  // 5. Removing another big attachment frees budget so the active edit fits and commits cleanly!
  f.chat.attachments.push({ kind: 'file', label: 'big.txt', text: 'x'.repeat(18000) });
  editInput.value = 'y'.repeat(2500);
  // Confirm over 20 KiB with big.txt present
  f.dom.dispatch(editChip, 'focusout', { relatedTarget: f.chat.sendBtn });
  assert.ok(f.chat.editingComment, 'over 20 KiB while big.txt is attached');
  f.chat.renderAttachments();
  const fileRemoveBtn = f.chat.attachmentList.querySelectorAll('.chat-attachment').at(-1).querySelector('button');
  fileRemoveBtn.click();
  assert.equal(f.chat.editingComment, null, 'removing big attachment freed budget and committed edit');
  assert.equal(f.chat.attachments[0].comment, 'y'.repeat(2500));

  // 6. setActive(false) flushes valid edit into attachments & saved draft.
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-body').click();
  f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'saved-on-view-switch';
  f.chat.setActive(false, true);
  assert.equal(f.chat.attachments[0].comment, 'saved-on-view-switch');
  let saved = deliveryModel.loadDrafts(f.dom.storage, f.chat.draftStoreKey).get(f.chat.draftID);
  assert.equal(saved.refs[0].comment, 'saved-on-view-switch');

  // 7. onPageHide flushes valid edit into saved draft.
  f.chat.setActive(true, false);
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-body').click();
  f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'saved-on-pagehide';
  f.chat.onPageHide();
  assert.equal(f.chat.attachments[0].comment, 'saved-on-pagehide');
  saved = deliveryModel.loadDrafts(f.dom.storage, f.chat.draftStoreKey).get(f.chat.draftID);
  assert.equal(saved.refs[0].comment, 'saved-on-pagehide');

  // 8. dispose() flushes valid edit into saved draft before tearing down.
  f.chat.attachmentList.querySelectorAll('.chat-attachment-comment')[0].querySelector('.chat-attachment-comment-body').click();
  f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'saved-on-dispose';
  f.chat.dispose();
  saved = deliveryModel.loadDrafts(f.dom.storage, f.chat.draftStoreKey).get(f.chat.draftID);
  assert.equal(saved.refs[0].comment, 'saved-on-dispose');
});

// ---------------------------------------------------------------------------
// Bug #46: quoteSelection / turnFor / quotePath host, workspace, nav & liveness guards
// ---------------------------------------------------------------------------
test('Bug #46: turnFor uses apiFor(p.hostID); quoteSelection and quotePath enforce host, workspace, navigation and liveness guards', async () => {
  const quoteSrc = unmodule(readJS('quote.js'));
  let curHost = 'host-a', curWs = 'ws-a', navSeq = 0;
  const apiCalls = [], added = [], chosen = [], toasts = [], toastErrors = [], paneLookups = [];
  let agentGate = null, readGate = null;
  const panes = new Map();
  const env = {
    cliLabel: (p) => p || 'Claude',
    apiFor: (hostID) => ({
      agent: async () => { throw new Error('turnFor must not read full agent detail'); },
      terminalUserTurns: async (id, query) => {
        apiCalls.push({ hostID, id, query });
        return agentGate ? agentGate.promise : { data: { userTurns: [{ nativeId: 't1', prompt: 'hello', at: '' }] } };
      },
    }),
    app: { ui: { ctx: 'ctx-a' } },
    activeHostID: () => curHost,
    focusRef: () => ({ hostID: curHost, wsID: curWs }),
    stillFocused: (ref) => ref.hostID === curHost && ref.wsID === curWs,
    navigationIntent: () => { const mine = navSeq; return () => mine === navSeq; },
    toast: (msg, kind) => toasts.push({ msg, kind }),
    toastError: (prefix, err) => toastErrors.push({ prefix, err }),
    register() {}, shortcutOf: () => '',
    focusedPane: () => null,
    paneOf: (id, hostID) => { paneLookups.push({ id, hostID }); return panes.get(`${hostID || curHost}:${id}`) || null; },
    terminalMenuExtras: [], pathMenuExtras: [],
    addQuote: (id, quote) => { added.push({ id, quote }); return true; },
    codeReferenceTarget: () => null,
    logicalLines: (buf) => { buf.logicalLinesCalls = (buf.logicalLinesCalls || 0) + 1; return ['hello', 'world']; },
    locateTurns: () => new Map([['t1', 0]]),
    normalizeUserTurns: (u) => u || [],
    turnReadSource: railModel.turnReadSource,
    sameTurnSource: railModel.sameTurnSource,
    turnReadQuery: railModel.turnReadQuery,
    turnResponseMatches: railModel.turnResponseMatches,
    terminalQuote: quoteModel.terminalQuote,
    turnOf: quoteModel.turnOf,
    pathQuote: quoteModel.pathQuote,
    readRange: async (file) => (readGate ? readGate.promise : { text: 'line1\nline2\n', binary: false, complete: true, file }),
    lines: (r) => r.text.split('\n'),
    peekWindow: (ls) => ({ lines: ls }),
    chooseQuoteTarget: (q, opts) => { chosen.push({ q, opts }); return ['target-1']; },
  };
  vm.runInNewContext(`${quoteSrc}\nglobalThis.exports = { turnFor, quoteSelection, quotePath };`, env);
  const { turnFor, quoteSelection, quotePath } = env.exports;

  // 46a: turnFor uses apiFor(p.hostID) even when activeHostID differs, and skips logicalLines if pane was released during await!
  {
    curHost = 'host-other';
    const buf = { type: 'normal', baseY: 0, cursorY: 1, logicalLinesCalls: 0 };
    const term = { buffer: { active: buf } };
    const p = { id: 'p1', hostID: 'host-remote', agent: { run: 'run-r' }, term, released: false };
    agentGate = deferred();
    const resP = turnFor(p, term, buf, 1);
    assert.deepEqual(apiCalls.at(-1), { hostID: 'host-remote', id: 'p1', query: {} }, 'turnFor reads light user turns from apiFor(p.hostID)');
    p.released = true;
    agentGate.resolve({ data: { userTurns: [{ nativeId: 't1', prompt: 'hello' }] } });
    assert.equal(await resP, null, 'released pane aborts before calling logicalLines(buffer)');
    assert.equal(buf.logicalLinesCalls, 0);
    curHost = 'host-a';
  }

  // 46b: quoteSelection null range guard -> warns cleanly without TypeError!
  {
    const term = { hasSelection: () => true, getSelectionPosition: () => null, getSelection: () => 'abc', buffer: { active: { type: 'normal' } } };
    const p = { id: 'p1', hostID: 'host-a', ws: 'ws-a', agent: { run: 'r1' }, info: { alive: true }, term, label: () => 'A' };
    assert.equal(await quoteSelection(p), false);
    assert.match(toasts.at(-1).msg, /选中/);
  }

  // 46c: quoteSelection aborts cleanly if host switches while awaiting turnFor!
  {
    const buf = { type: 'normal', baseY: 0, cursorY: 1 };
    const term = {
      hasSelection: () => true,
      getSelectionPosition: () => ({ start: { x: 0, y: 0 }, end: { x: 4, y: 0 } }),
      getSelection: () => 'selected output',
      buffer: { active: buf },
    };
    const p = { id: 'agent-1', hostID: 'host-a', ws: 'ws-a', agent: { run: 'r1', profile: 'claude' }, info: { alive: true }, term, label: () => 'A', released: false };
    panes.set('host-a:agent-1', p);
    agentGate = deferred();
    const toastsBefore = toasts.length;
    const qp = quoteSelection(p);
    curHost = 'host-b'; // switch host mid-flight!
    agentGate.resolve({ data: { userTurns: [{ nativeId: 't1', prompt: 'hello' }] } });
    assert.equal(await qp, false, 'host switch during turnFor aborts quoteSelection');
    assert.equal(added.length, 0, 'addQuote is not called after host switch');
    assert.equal(toasts.length, toastsBefore, 'no spurious toast after host switch');
    curHost = 'host-a';
  }

  // 46d: quotePath rejects pre-await cross-host file immediately without calling readRange.
  {
    readGate = deferred();
    const ok = await quotePath({ hostID: 'host-other', ws: 'ws-a', path: '/repo/a.js', line: 1 });
    assert.equal(ok, false);
    assert.equal(chosen.length, 0);
  }

  // 46e: quotePath aborts silently when workspace/host/navigation changes during readRange (both resolve & reject)!
  {
    readGate = deferred();
    const chosenBefore = chosen.length, toastsBefore = toasts.length, errBefore = toastErrors.length;
    const qp1 = quotePath({ hostID: 'host-a', ws: 'ws-a', path: '/repo/a.js', line: 1, terminal: 'agent-1' });
    curWs = 'ws-b'; // switch workspace while readRange is in flight!
    readGate.resolve({ text: 'line1\nline2', binary: false, complete: true });
    assert.equal(await qp1, false);
    assert.equal(chosen.length, chosenBefore, 'must not open chooseQuoteTarget on destination workspace');
    assert.equal(toasts.length, toastsBefore);

    // Reject path after navigation intent change -> no toastError!
    curWs = 'ws-a';
    readGate = deferred();
    const qp2 = quotePath({ hostID: 'host-a', ws: 'ws-a', path: '/repo/a.js', line: 1 });
    navSeq++;
    readGate.reject(new Error('network drop'));
    assert.equal(await qp2, false);
    assert.equal(toastErrors.length, errBefore, 'must not toast error after navigation');
  }

  // 46f: quotePath when still focused looks up source pane on focus.hostID and opens chooseQuoteTarget.
  {
    readGate = null;
    paneLookups.length = 0;
    const ok = await quotePath({ hostID: 'host-a', ws: 'ws-a', path: '/repo/a.js', line: 1, terminal: 'agent-1' });
    assert.equal(ok, true);
    assert.deepEqual(paneLookups.at(-1), { id: 'agent-1', hostID: 'host-a' });
    assert.equal(chosen.length, 1);
  }
});

// ---------------------------------------------------------------------------
// R11: identityChanged, page.cleared (resetWindow), and invalidateSession flush comment edits cleanly
// ---------------------------------------------------------------------------
test('R11: identityChanged (with and without carryUnboundDraft), page.cleared, and invalidateSession flush inline comment edits without leaving orphaned inputs', async (t) => {
  // 11a: identityChanged (!carryUnboundDraft) flushes edit into old session draft before switching.
  {
    const f = makeChatFixture(t, { managed: true, engine: 'claude' });
    let curSession = 's-1';
    f.setPageHandler(() => ({
      identity: { run: 'run-1', engine: 'claude', session: curSession },
      source: `src-${curSession}`,
      items: [{ id: `a-${curSession}`, offset: 10, type: 'message', role: 'assistant', text: 'reply' }],
      start: 10, end: 20, newer: false,
    }));
    await f.chat.load('latest');
    const oldDraftID = f.chat.draftID;
    const oldStoreKey = f.chat.draftStoreKey;
    assert.equal(f.chat.addMessageComment('excerpt 1', { speaker: 'Claude', comment: 'before', messageId: 'a-s-1', offset: 10 }), true);
    f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
    f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'edited-before-switch';

    curSession = 's-2';
    await f.chat.load('tail');
    const savedOld = deliveryModel.loadDrafts(f.dom.storage, oldStoreKey).get(oldDraftID);
    assert.equal(savedOld?.refs?.[0]?.comment, 'edited-before-switch', 'old session draft preserves flushed comment edit');
    assert.equal(f.chat.editingComment, null);
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-edit'), null, 'no orphaned edit input after switch');
  }

  // 11b: identityChanged with carryUnboundDraft (Codex unboundWritable -> bound) flushes edit, carries it, and re-renders attachments.
  {
    const f = makeChatFixture(t, { managed: true, engine: 'codex' });
    let mode = 'unbound';
    f.setPageHandler(() => {
      if (mode === 'unbound') return { waiting: '等待绑定', writable: true, engine: 'codex', run: 'run-1' };
      return {
        identity: { run: 'run-1', engine: 'codex', session: 's-bound' },
        source: 'src-bound',
        items: [{ id: 'a1', offset: 10, type: 'message', role: 'assistant', text: 'bound reply' }],
        start: 10, end: 20, newer: false,
      };
    });
    await f.chat.load('latest');
    assert.ok(f.chat.unboundWritable);
    const unboundDraftID = f.chat.draftID;
    const unboundStoreKey = f.chat.draftStoreKey;
    assert.equal(f.chat.addMessageComment('excerpt u', { speaker: 'Codex', comment: 'before-unbound', messageId: 'm0', offset: 0 }), true);
    f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
    f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'edited-unbound';

    mode = 'bound';
    await f.chat.load('latest');
    assert.equal(f.chat.identity?.session, 's-bound');
    assert.equal(f.chat.editingComment, null);
    assert.equal(f.chat.attachments[0]?.comment, 'edited-unbound', 'carried unbound draft keeps flushed comment edit');
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-edit'), null, 'no orphaned .chat-comment-edit input after carryUnboundDraft');
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-note')?.textContent, 'edited-unbound');
    const savedBound = deliveryModel.loadDrafts(f.dom.storage, f.chat.draftStoreKey).get(f.chat.draftID);
    assert.equal(savedBound?.refs?.[0]?.comment, 'edited-unbound');
    const oldUnbound = deliveryModel.loadDrafts(f.dom.storage, unboundStoreKey).get(unboundDraftID);
    assert.equal(oldUnbound, undefined, 'old unbound draft cleared after carry');
  }

  // 11c: page.cleared (resetWindow) flushes valid inline comment edit instead of reverting it!
  {
    const f = makeChatFixture(t, { managed: true, engine: 'codex' });
    let cleared = false;
    f.setPageHandler(() => ({
      identity: { run: 'run-1', engine: 'codex', session: 's-1' },
      source: 'src-1',
      cleared,
      items: cleared ? [] : [{ id: 'a1', offset: 10, type: 'message', role: 'assistant', text: 'hello' }],
      start: 10, end: cleared ? 0 : 20, newer: false,
    }));
    await f.chat.load('latest');
    assert.equal(f.chat.addMessageComment('excerpt c', { speaker: 'Codex', comment: 'before-clear', messageId: 'a1', offset: 10 }), true);
    f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
    f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'edited-before-clear';

    cleared = true;
    await f.chat.load('tail');
    assert.equal(f.chat.editingComment, null);
    assert.equal(f.chat.attachments[0]?.comment, 'edited-before-clear', 'resetWindow flushes edit on page.cleared');
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-edit'), null);
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-note')?.textContent, 'edited-before-clear');
  }

  // 11d: invalidateSession flushes with render: true so waiting / unboundWritable transitions never leave an orphaned edit input.
  {
    const f = makeChatFixture(t, { managed: true, engine: 'codex' });
    let nextWaiting = false;
    f.setPageHandler(() => {
      if (nextWaiting) return { waiting: '等待中', writable: true, engine: 'codex', run: 'run-1' };
      return {
        identity: { run: 'run-1', engine: 'codex', session: 's-1' },
        source: 'src-1',
        items: [{ id: 'a1', offset: 10, type: 'message', role: 'assistant', text: 'hello' }],
        start: 10, end: 20, newer: false,
      };
    });
    await f.chat.load('latest');
    assert.equal(f.chat.addMessageComment('excerpt i', { speaker: 'Codex', comment: 'before-inv', messageId: 'a1', offset: 10 }), true);
    f.chat.attachmentList.querySelector('.chat-attachment-comment-body').click();
    f.chat.attachmentList.querySelector('.chat-comment-edit').value = 'edited-before-inv';

    nextWaiting = true;
    await f.chat.load('tail');
    assert.equal(f.chat.editingComment, null);
    assert.equal(f.chat.attachments[0]?.comment, 'edited-before-inv');
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-edit'), null, 'invalidateSession re-renders attachments without orphaned edit input');
    assert.equal(f.chat.attachmentList.querySelector('.chat-comment-note')?.textContent, 'edited-before-inv');
  }
});

// ---------------------------------------------------------------------------
// R12: In-flight locateMessage cancelled/invalidated by ChatNavigation.close() or query change
// ---------------------------------------------------------------------------
test('R12: ChatNavigation.close() and query input abort and invalidate in-flight locateMessage so stale highlights and errors never apply', async (t) => {
  const f = makeChatFixture(t, { managed: true, engine: 'claude', realNavigation: true });
  const identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  const initialPage = {
    identity, source: 'src-1',
    items: [
      { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'first question' },
      { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'alpha beta gamma' },
    ],
    start: 10, end: 30, newer: false,
  };
  let aroundGate = null;
  let lastAroundSignal = null;
  f.setPageHandler((_id, q, signal) => {
    if ('around' in q) {
      lastAroundSignal = signal;
      return aroundGate ? aroundGate.promise : initialPage;
    }
    return initialPage;
  });
  f.setNavHandler(async () => ({
    identity,
    items: [{ id: 'a1', offset: 20, role: 'assistant', text: 'alpha beta gamma' }],
    start: 10, end: 30, newer: false,
  }));

  await f.chat.load('latest');
  f.chat.scroller.getBoundingClientRect = () => ({ top: 0 });
  const nav = f.chat.navigation;
  nav.query.value = 'beta';
  nav.open('search');
  await new Promise((r) => setImmediate(r));

  // 12a: Close navigation while locateMessage('around') is in flight (transport ignores abort and still resolves!).
  aroundGate = deferred();
  const selectP1 = nav.select({ id: 'a1', offset: 20 });
  assert.ok(lastAroundSignal, 'around request received abort signal');
  assert.equal(lastAroundSignal.aborted, false);
  nav.close(false);
  assert.equal(lastAroundSignal.aborted, true, 'nav.close() aborts in-flight locate signal');
  // Resolve despite abort (simulating late fetch resolution).
  aroundGate.resolve(initialPage);
  await selectP1;
  assert.equal(f.chat.list.querySelectorAll('.chat-location').length, 0, 'stale around response does not re-apply .chat-location');
  assert.equal(f.chat.list.querySelectorAll('mark[data-chat-find]').length, 0, 'stale around response does not re-insert <mark data-chat-find>');
  assert.equal(f.chat.loading, false, 'loading flag cleared after canceled locate');

  // 12b: Query input change while locateMessage('around') is in flight aborts and skips highlights.
  nav.query.value = 'beta';
  nav.open('search');
  await new Promise((r) => setImmediate(r));
  aroundGate = deferred();
  const selectP2 = nav.select({ id: 'a1', offset: 20 });
  const sig2 = lastAroundSignal;
  nav.query.value = 'gamma';
  f.dom.dispatch(nav.query, 'input');
  assert.equal(sig2.aborted, true, 'query edit aborts in-flight locate signal');
  aroundGate.resolve(initialPage);
  await selectP2;
  assert.equal(f.chat.list.querySelectorAll('.chat-location').length, 0);
  assert.equal(f.chat.list.querySelectorAll('mark[data-chat-find]').length, 0);
  assert.equal(f.chat.loading, false);

  // 12c: Stale around failure after close() is suppressed without clobbering notice or invalidating session.
  nav.query.value = 'beta';
  nav.open('search');
  await new Promise((r) => setImmediate(r));
  f.chat.notice.textContent = '';
  aroundGate = deferred();
  const selectP3 = nav.select({ id: 'a1', offset: 20 });
  nav.close(false);
  aroundGate.reject(new Error('late network error'));
  await selectP3;
  assert.equal(f.chat.notice.textContent, '', 'stale around error does not overwrite notice');
  assert.equal(f.chat.identity?.session, 's-1', 'stale around error does not invalidate session');
  assert.equal(f.chat.loading, false);

  // 12d: Direct 2-arg locateMessage (e.g. ChatRail) still highlights normally!
  aroundGate = null;
  await f.chat.locateMessage({ id: 'a1', offset: 20 }, 'beta');
  assert.equal(f.chat.list.querySelectorAll('.chat-location').length, 1);
  assert.equal(f.chat.list.querySelectorAll('mark[data-chat-find]').length, 1);
});
