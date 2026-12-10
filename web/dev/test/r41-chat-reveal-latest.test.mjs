// Regression tests for R41 Chat reveal-latest fixes:
// 1. Stale-tail pagination jump (dir === 'tail' && page.newer -> immediate latest fetch, no 5s/page crawl)
// 2. 2-frame pinToBottomAfterLayout in showWindow & immediate pin in setActive(true)
// 3. Hidden -> visible reveal race (scroll listener !visible guard, onReveal(), visibilitychange,
//    and synchronous onReveal() calls across terminals.js unhide transitions)
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import {
  chatScope, capChatReceipts, chatReceiptStatus, nearChatBottom,
  CHAT_DELIVERED_GRACE_MS, reconcileChatReceipts, isSlashCommandText,
  chatSlashMatches, resolveChatSendMode, backgroundActivitySummary,
} from '../../js/agent-chat-model.js';
import * as deliveryModel from '../../js/delivery-model.js';
import * as ime from '../../js/ime.js';
import * as quote from '../../js/agent-chat-quote.js';
import * as drop from '../../js/drop-format.js';
import * as clip from '../../js/clip-model.js';
import * as xfer from '../../js/xfer-format.js';
import * as usage from '../../js/usage.js';
import * as chatModelModel from '../../js/chat-model-model.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { messageQuote, formatChatPayload } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import * as agentRailModel from '../../js/agentrail-model.js';
import * as imagesModel from '../../js/images-model.js';
import { floatingRect, sanitizeFloatingTerminal } from '../../js/layout-model.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (src, from, to) => {
  const a = src.indexOf(from);
  const b = src.indexOf(to, a + from.length);
  assert.ok(a >= 0 && b > a, `missing slice: ${from}`);
  return src.slice(a, b);
};

function makeChatEnv(t, { terminalChat, deliverMessage, withRail = false } = {}) {
  const dom = createDOM();
  const { document, window, Node, dispatch } = dom;
  document.head ||= document.createElement('head');
  document.hidden = false;
  Object.defineProperty(Node.prototype, 'parentElement', {
    get() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; },
    configurable: true,
  });
  Node.prototype.after = function (node) {
    if (!this.parentNode) return;
    const at = this.parentNode.childNodes.indexOf(this);
    node.remove?.();
    node.parentNode = this.parentNode;
    this.parentNode.childNodes.splice(at + 1, 0, node);
  };
  Node.prototype.insertBefore = function (node, ref) {
    node.remove?.();
    node.parentNode = this;
    const at = ref ? this.childNodes.indexOf(ref) : -1;
    if (at < 0) this.childNodes.push(node);
    else this.childNodes.splice(at, 0, node);
    return node;
  };
  Node.prototype.replaceWith = function (...nodes) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    if (at < 0) return;
    for (const n of nodes) { n.remove?.(); n.parentNode = parent; }
    parent.childNodes.splice(at, 1, ...nodes);
    this.parentNode = null;
  };
  const utilSrc = readJS('util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

  const rafQueue = new Map();
  let rafSeq = 0;
  const timers = new Map();
  let timerSeq = 0;
  const scheduledDelays = [];
  let ioInstance = null;
  let roInstance = null;

  const defaultRows = Array.from({ length: 6 }, (_, i) => ({
    id: `m${i + 1}`, offset: (i + 1) * 10, type: 'message', role: 'user', text: `message ${i + 1}`,
  }));
  let chatHandler = terminalChat || (async () => ({
    identity: { run: 'run-1', engine: 'claude', session: 's-1' },
    source: 'src-1',
    items: defaultRows,
    start: 0,
    end: 100,
    newer: false,
  }));

  const context = vm.createContext({
    ...dom, ...deliveryModel, ...ime, ...quote, ...drop, ...clip, ...xfer, ...usage, ...chatModelModel,
    ...agentRailModel, ...imagesModel,
    localStorage: dom.storage,
    chatScope, capChatReceipts, chatReceiptStatus, nearChatBottom,
    CHAT_DELIVERED_GRACE_MS, reconcileChatReceipts, isSlashCommandText,
    chatSlashMatches, resolveChatSendMode, backgroundActivitySummary,
    projectChat, ChatWindow, askChoices, askLabels, messageQuote, formatChatPayload, MAX_CODE_CONTEXTS,
    chatElapsed: () => '1 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (txt) => ({ paths: [], displayText: txt }), chatImageURL: () => '',
    mediaURL: (u) => u, retryImageWithMediaKey: () => {},
    viewImage() {}, openLocalPath() {}, questionAnswered() {}, copyText() {}, toast() {},
    newAttemptID: () => 'att-1', LINK_WAIT_MS: 1000,
    apiFor: () => ({
      terminalChat: (id, q, sig) => chatHandler(id, q || {}, sig),
      agentApprovals: async () => ({ items: [] }),
      queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
    }),
    approvalSnapshotVersion: () => 0,
    agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'host-1', visiblePane: () => true, isMac: true, asset: (v) => v,
    app: { wsId: 'ws-1', home: '/home/dev', agents: { bound: () => new Map() } },
    IntersectionObserver: class {
      constructor(fn) { this.fn = fn; ioInstance = this; }
      observe() {} disconnect() {}
      fire(isIntersecting) { this.fn([{ isIntersecting }]); }
    },
    ResizeObserver: class {
      constructor(fn) { this.fn = fn; roInstance = this; }
      observe() {} disconnect() {}
      fire(entries = []) { this.fn(entries); }
    },
    AbortController, FormData, URL, console,
    setTimeout: (fn, ms) => {
      const id = ++timerSeq;
      timers.set(id, { fn, ms });
      scheduledDelays.push(ms);
      return id;
    },
    clearTimeout: (id) => { timers.delete(id); },
    requestAnimationFrame: (fn) => { const id = ++rafSeq; rafQueue.set(id, fn); return id; },
    cancelAnimationFrame: (id) => { rafQueue.delete(id); },
    getComputedStyle: () => ({ paddingBottom: '8px' }),
    ChatNavigation: class {
      constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); }
      reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} highlight() {}
    },
    ChatRail: null,
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls='') => h('span', { class: cls ? 'i ' + cls : 'i' });`, context);
  if (withRail) {
    const railSrc = readJS('agent-chat-rail.js')
      .replace(/^import .*;\n/gm, '')
      .replace(/^export /gm, '');
    vm.runInContext(`${railSrc}\nglobalThis.ChatRail = ChatRail;`, context);
  }
  const chatSrc = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat; globalThis.setChatDelivery = setChatDelivery;`, context);
  if (deliverMessage) context.setChatDelivery(deliverMessage);

  const pane = {
    hostID: 'host-1', ws: 'ws-1', id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo', kind: 'terminal',
    agent: { run: 'run-1', engine: 'claude' },
    info: { id: 'pane-1', cwd: '/repo/demo' },
    el: context.h('section.pane', { dataset: { pane: 'terminal:pane-1' } }),
    head: context.h('header', context.h('div.acts')),
    host: context.h('div.xterm-host'),
    released: false,
    mountGeneration: 1,
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {}, connect() {}, label: () => 'Claude',
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);
  const chat = new context.AgentChat(pane);
  pane.chat = chat;
  t.after(() => { if (!chat.disposed) chat.dispose(); });

  const geom = { w: 600, h: 500, sh: 2400 };
  let scrollTop = 0;
  Object.defineProperty(chat.scroller, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.scroller, 'clientHeight', { get: () => geom.h, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollHeight', { get: () => geom.sh, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollTop', {
    get: () => scrollTop,
    set: (v) => { scrollTop = Math.max(0, Math.min(Number(v) || 0, Math.max(0, geom.sh - geom.h))); },
    configurable: true,
  });
  Object.defineProperty(chat.el, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.el, 'clientHeight', { get: () => geom.h + 120, configurable: true });

  const stepRaf = async () => {
    const batch = [...rafQueue];
    rafQueue.clear();
    for (const [, fn] of batch) fn();
    await Promise.resolve();
    await Promise.resolve();
  };
  const flushRaf = async () => {
    for (let n = 0; rafQueue.size && n < 8; n++) await stepRaf();
  };
  const runNextTimer = async () => {
    const first = timers.entries().next();
    if (first.done) return false;
    const [id, entry] = first.value;
    timers.delete(id);
    await entry.fn();
    return true;
  };

  return {
    dom, document, window, dispatch, context, pane, chat, geom, rafQueue, timers, scheduledDelays,
    setChatHandler: (fn) => { chatHandler = fn; },
    getScrollTop: () => scrollTop,
    setScrollTopRaw: (v) => { scrollTop = v; },
    stepRaf,
    flushRaf,
    runNextTimer,
    io: ioInstance,
    ro: roInstance,
  };
}

test('R41-1: stale-tail response with newer:true skips intermediate render & 5s wait, immediately chains load(latest), and pins to bottom', async (t) => {
  const identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  const oldItems = [
    { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'old message 1' },
    { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'old reply 1' },
  ];
  const staleMiddleItems = [
    { id: 'u2', offset: 110, type: 'message', role: 'user', text: 'stale page 2 message' },
    { id: 'a2', offset: 120, type: 'message', role: 'assistant', text: 'stale page 2 reply' },
  ];
  const newestItems = [
    { id: 'u99', offset: 9900, type: 'message', role: 'user', text: 'newest prompt' },
    { id: 'a99', offset: 9950, type: 'message', role: 'assistant', text: 'newest reply' },
  ];

  const queries = [];
  let away = false;
  const f = makeChatEnv(t, {
    terminalChat: async (_id, q) => {
      queries.push({ ...q });
      if ('after' in q) {
        return { identity, source: 'src-1', items: staleMiddleItems, start: 100, end: 500, newer: true };
      }
      return away
        ? { identity, source: 'src-1', items: newestItems, start: 9000, end: 10000, older: true, newer: false }
        : { identity, source: 'src-1', items: oldItems, start: 0, end: 100, older: false, newer: false };
    },
  });

  f.chat.visible = true;
  f.chat.active = true;
  f.chat.el.hidden = false;
  await f.chat.load('latest');
  await f.flushRaf();
  assert.deepEqual([...f.chat.items.keys()], ['u1', 'a1']);
  assert.equal(f.chat.end, 100);
  assert.equal(f.chat.stuck, true);

  // User leaves tab for hours; >1 page of messages accumulated on server.
  away = true;
  f.timers.clear();
  f.scheduledDelays.length = 0;
  let renderCount = 0;
  const origRenderItems = f.chat.renderItems.bind(f.chat);
  f.chat.renderItems = (...args) => { renderCount++; return origRenderItems(...args); };

  // Returning to tab triggers poll() -> load('tail') with after=100 -> receives newer:true.
  await f.chat.poll();
  assert.equal(queries.at(-1).after, 100, 'initial return poll probes tail after old cursor');
  assert.equal(renderCount, 0, 'must NOT render stale intermediate page when newer:true');
  assert.deepEqual([...f.chat.items.keys()], ['u1', 'a1'], 'displayed window never flashes stale middle items');
  assert.equal(f.chat.pendingJumpLatest, true, 'arms immediate latest jump flag');
  assert.equal(f.chat.pollDelay, 0, 'schedules 0ms immediate poll instead of 5000ms wait');
  assert.deepEqual(f.scheduledDelays, [0]);

  // Execute the 0ms timer -> immediately runs load('latest') and lands on newest items pinned at bottom.
  f.geom.sh = 3600;
  assert.equal(await f.runNextTimer(), true);
  assert.deepEqual(queries.at(-1), {}, 'chained poll fetches latest without after cursor');
  assert.equal(f.chat.pendingJumpLatest, false);
  assert.equal(renderCount, 1, 'renders directly to newest page in one shot');
  assert.deepEqual([...f.chat.items.keys()], ['u99', 'a99']);
  assert.equal(f.chat.end, 10000);
  assert.equal(f.chat.earlier.hidden, false);
  assert.equal(f.chat.next.hidden, true);
  assert.equal(f.chat.stuck, true);
  assert.equal(f.getScrollTop(), 3100, 'lands pinned at bottom of newest page');
  await f.flushRaf();
  assert.equal(f.chat.pinningLayout, false);

  // Edge case: if user unsticks before the 0ms timer runs, poll() does NOT jump to latest or yank scroll.
  f.timers.clear();
  f.chat.pendingJumpLatest = true;
  f.chat.stuck = false;
  f.setScrollTopRaw(200);
  queries.length = 0;
  await f.chat.poll();
  assert.equal(queries.length, 1);
  assert.equal(queries[0].after, 10000, 'unstuck user reverts to detached tail scan instead of wasting latest fetch');
  assert.equal(f.chat.pendingJumpLatest, false);
  assert.equal(f.getScrollTop(), 200);
});

test('R41-2: hidden (!visible) scroll event at scrollTop=0 with unchanged geometry does not clear stuck; onReveal, IntersectionObserver & visibilitychange re-pin while preserving mid-history', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom, dispatch, document, io } = f;

  chat.visible = true;
  chat.setActive(true, false);
  await chat.load('latest');
  await f.flushRaf();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), geom.sh - geom.h);
  const savedGeom = { ...chat.lastScrollGeom };

  // Tab hides via display:none -> IntersectionObserver marks visible=false.
  io.fire(false);
  assert.equal(chat.visible, false);

  // Tab unhides, WebKit resets scrollTop=0 with IDENTICAL geometry BEFORE IntersectionObserver runs!
  f.setScrollTopRaw(0);
  assert.deepEqual({ ...chat.lastScrollGeom }, savedGeom);
  assert.equal(chat.hasScrollGeomChanged(), false, 'geometry matches cached lastScrollGeom');
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, true, 'scroll event while !visible without user scroll intent must NOT flip stuck=false');
  assert.equal(chat.jump.hidden, true);

  // Synchronous onReveal() pins immediately & arms pinningLayout BEFORE IntersectionObserver runs!
  chat.onReveal();
  assert.equal(chat.pinningLayout, true, 'onReveal arms pinningLayout synchronously before async IO');
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), geom.sh - geom.h, 'onReveal immediately restores bottom when clientHeight > 0');

  // Even if IO now sets visible=true and WebKit fires another stray scrollTop=0 before rAF finishes, pinningLayout blocks it!
  io.fire(true);
  f.setScrollTopRaw(0);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, true, 'pinningLayout catches stray post-reveal scroll after visible=true');
  assert.equal(f.getScrollTop(), geom.sh - geom.h);
  await f.flushRaf();
  assert.equal(chat.pinningLayout, false);

  // document.visibilitychange (hidden -> visible) also re-pins bottom when active & visible & stuck & latest.
  document.hidden = true;
  dispatch(document, 'visibilitychange');
  f.setScrollTopRaw(0);
  document.hidden = false;
  dispatch(document, 'visibilitychange');
  assert.equal(chat.stuck, true);
  assert.equal(chat.pinningLayout, true, 'visibilitychange arms 2-frame pin on return to foreground');
  assert.equal(f.getScrollTop(), geom.sh - geom.h, 'visibilitychange re-pins bottom immediately');
  await f.flushRaf();

  // Mid-history (stuck=false) MUST NOT be yanked to bottom by onReveal(), IntersectionObserver, or visibilitychange!
  dispatch(chat.scroller, 'wheel');
  f.setScrollTopRaw(700);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, false);
  io.fire(false);
  chat.onReveal();
  io.fire(true);
  document.hidden = true;
  dispatch(document, 'visibilitychange');
  document.hidden = false;
  dispatch(document, 'visibilitychange');
  await f.flushRaf();
  assert.equal(chat.stuck, false, 'mid-history stays unstuck across reveal and visibilitychange');
  assert.equal(f.getScrollTop(), 700, 'mid-history scrollTop is preserved untouched');
});

test('R41-3: terminals.js unhide transitions (renderTab, activate, renderContext, showContext, setZoom) synchronously call p.chat.onReveal() before async observers', async (t) => {
  const dom = createDOM();
  const { document } = dom;
  const utilSrc = readJS('util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'));
  const termSrc = readJS('terminals.js');
  const termSlice = (a, b) => slice(termSrc, a, b).replace(/^export /gm, '');

  const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
  const leafKeys = (n) => leaves(n).map((x) => `${x.k}:${x.id}`);
  const revealLog = [];
  const makePane = (id, floating = false) => {
    const el = dom.document.createElement('section');
    const p = {
      id,
      key: `terminal:${id}`,
      kind: 'terminal',
      ctx: 'root:/repoA',
      released: false,
      floating,
      mountGeneration: 1,
      el,
      chat: {
        onReveal() { revealLog.push(id); },
        captureScrollState() { return null; },
        restoreScrollState() {},
      },
      ensureOpen() {},
      refit() {},
      focus() {},
    };
    return p;
  };

  const p1 = makePane('p1');
  const p2 = makePane('p2');
  const p3 = makePane('p3');
  const pFloat = makePane('pFloat', true);
  const pCtxB = makePane('pCtxB');
  pCtxB.ctx = 'root:/repoB';
  const panes = new Map([p1, p2, p3, pFloat, pCtxB].map((p) => [p.key, p]));

  const bodyEl = document.createElement('div');
  document.body.append(bodyEl);
  const spaces = new Map();
  let currentCtx = 'root:/repoA';
  const uiContexts = {
    'root:/repoA': {
      active: 'tab-1',
      tabs: [
        { id: 'tab-1', focus: p1.key, tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'p1' }, b: { k: 'terminal', id: 'p3' } } },
        { id: 'tab-2', focus: p2.key, tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'p2' }, b: { k: 'terminal', id: 'pFloat' } } },
      ],
    },
    'root:/repoB': {
      active: 'tab-b1',
      tabs: [
        { id: 'tab-b1', focus: pCtxB.key, tree: { k: 'terminal', id: 'pCtxB' } },
      ],
    },
  };

  const rafs = [];
  const env = vm.createContext({
    ...dom,
    panes,
    spaces,
    bodyEl,
    tabsEl: document.createElement('div'),
    workspaceState: 'ready',
    emptyCtxEl: null,
    pendingNewTab: null,
    pendingNewTabs: new Map(),
    pendingSplits: new Map(),
    cur: () => currentCtx,
    ctxUi: (ctx) => uiContexts[ctx],
    T: () => uiContexts[currentCtx],
    paneKey: (n) => `${n.k}:${n.id}`,
    leafKeys,
    isFloating: (p) => !!p?.floating,
    floating: { slot: () => document.createElement('div') },
    liveZoom: (saved, keys) => (saved && keys.includes(saved.key) ? saved : null),
    bus: { emit() {} },
    saveUiNow() {},
    saveUi() {},
    noteTabSwitch() {},
    renderTabHeaders() {},
    dedupeHeads() {},
    applyBroadcast() {},
    syncPaneCloseButtons() {},
    renderEmpty() {},
    renderTabs() {},
    renderWorkspaceNotice() {},
    renderNoDirectory() {},
    bgPump() {},
    zoomFromHead() {},
    markSeen() {},
    onFocus() {},
    splitDivider: () => env.h('div.pane-divider'),
    bindSplitDivider() {},
    requestAnimationFrame: (fn) => { rafs.push(fn); return rafs.length; },
    cancelAnimationFrame() {},
  });
  vm.runInContext(helpers, env);

  const code = termSlice('function space(ctx)', 'export function togglePaneZoom(')
    + termSlice('function renderTab(', '// 「3 分钟前」')
    + termSlice('function buildNode(tab,', 'function splitDivider(')
    + termSlice('function renderContext(ctx,', '// ---------- deferred focus ownership')
    + termSlice('export function showContext(ctx)', '// Only reachable when a Project')
    + '\n({ space, setZoom, renderTab, renderContext, activate, showContext });';
  const { renderTab, renderContext, activate, showContext, setZoom } = vm.runInContext(code, env);

  // 1. Initial renderContext on repoA reveals tab-1 panes (p1, p3); tab-2 stays hidden so p2 is NOT revealed.
  renderContext('root:/repoA');
  assert.deepEqual(revealLog, ['p1', 'p3'], 'initial renderTab reveals active visible tab panes synchronously before rAF');
  assert.equal(rafs.length > 0, true, 'rAF not yet run when onReveal fired');

  // 2. activate('tab-2') flips tab-2 el.hidden true -> false and calls p2.chat.onReveal() synchronously (skipping floating pFloat).
  revealLog.length = 0;
  activate('tab-2');
  assert.deepEqual(revealLog, ['p2'], 'activate() synchronously calls onReveal() on non-floating revealed tab panes');

  // Calling activate('tab-2') again when already visible does NOT double-fire onReveal().
  revealLog.length = 0;
  activate('tab-2');
  assert.deepEqual(revealLog, [], 'already-visible tab does not re-trigger onReveal()');

  // 3. renderContext with changedTabs skipping tab-1 still flips tab-1 hidden true -> false and fires onReveal().
  revealLog.length = 0;
  uiContexts['root:/repoA'].active = 'tab-1';
  renderContext('root:/repoA', [uiContexts['root:/repoA'].tabs[1]]);
  assert.deepEqual(revealLog, ['p1', 'p3'], 'renderContext unhide branch synchronously calls onReveal()');

  // 4. renderTab on a hidden tab whose active status just flipped to visible fires onReveal().
  revealLog.length = 0;
  uiContexts['root:/repoA'].active = 'tab-2';
  renderTab('root:/repoA', uiContexts['root:/repoA'].tabs[1]);
  assert.deepEqual(revealLog, ['p2'], 'renderTab el.hidden true->false calls onReveal()');

  // 5. showContext switching to repoB and back to repoA: s.el.hidden true -> false calls onReveal() even though tab el.hidden stayed false!
  revealLog.length = 0;
  currentCtx = 'root:/repoB';
  showContext('root:/repoB');
  assert.deepEqual(revealLog, ['pCtxB'], 'showContext reveals first-visit context active tab');
  assert.equal(spaces.get('root:/repoA').el.hidden, true);
  assert.equal(spaces.get('root:/repoA').tabEls.get('tab-2').hidden, false, 'tab inside hidden space remains el.hidden=false');

  revealLog.length = 0;
  currentCtx = 'root:/repoA';
  showContext('root:/repoA');
  assert.equal(spaces.get('root:/repoA').el.hidden, false);
  assert.deepEqual(revealLog, ['p2'], 'showContext s.el.hidden true->false calls onReveal() synchronously');

  // 6. setZoom exiting zoom reveals formerly display:none sibling pane p3 (not already-visible p1).
  activate('tab-1');
  revealLog.length = 0;
  const tab1 = uiContexts['root:/repoA'].tabs[0];
  setZoom('root:/repoA', tab1, { key: p1.key });
  assert.deepEqual(revealLog, []);
  setZoom('root:/repoA', tab1, null);
  assert.deepEqual(revealLog, ['p3'], 'exiting pane zoom calls onReveal() on unhidden sibling pane');
  void t;
});

test('R41-4: load(latest) pins across 2 animation frames as scrollHeight settles, and user wheel immediately cancels pinning', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom, dispatch } = f;
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;

  // Initial load('latest') with scrollHeight = 2000 -> immediate bottom() sets scrollTop = 1500 and arms 2-frame pin.
  geom.sh = 2000;
  await chat.load('latest');
  assert.equal(chat.pinningLayout, true, 'load(latest) arms pinningLayout via showWindow');
  assert.equal(f.getScrollTop(), 1500, 'immediate synchronous bottom pin');
  assert.equal(f.rafQueue.size, 1, 'frame 1 queued');

  // Frame 1: late layout (fonts / container query / dock) expands scrollHeight 2000 -> 2600.
  geom.sh = 2600;
  await f.stepRaf();
  assert.equal(f.getScrollTop(), 2100, 'rAF 1 re-pins after first layout growth');
  assert.equal(chat.pinningLayout, true, 'pinningLayout stays armed through frame 2');
  assert.equal(f.rafQueue.size, 1, 'frame 2 queued');

  // Frame 2: async queue/approvals/images settle, expanding scrollHeight 2600 -> 3100.
  geom.sh = 3100;
  await f.stepRaf();
  assert.equal(f.getScrollTop(), 2600, 'rAF 2 re-pins after second layout growth');
  assert.equal(chat.pinningLayout, false, 'pinningLayout releases in microtask after rAF 2');
  assert.equal(f.rafQueue.size, 0);

  // User wheel between rAF 1 and rAF 2 cancels scrollPinFrame2 immediately and never yanks user back!
  geom.sh = 3100;
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  await f.stepRaf(); // advances to frame 2
  assert.equal(chat.pinningLayout, true);
  assert.equal(f.rafQueue.size, 1, 'frame 2 pending');
  dispatch(chat.scroller, 'wheel');
  assert.equal(chat.pinningLayout, false, 'wheel cancels frame 2 pinning immediately');
  assert.equal(f.rafQueue.size, 0, 'cancelLayoutPin removes pending frame 2 handle');
  f.setScrollTopRaw(400);
  dispatch(chat.scroller, 'scroll');
  await f.flushRaf();
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 400, 'user scroll position is never overridden');
});

test('R41-5: setActive(true) pins immediately even when el.clientWidth > 0 without double synchronous bottom()', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom } = f;
  chat.visible = true;
  await chat.load('latest');
  await f.flushRaf();

  // Switch away to Terminal mode, reset scrollTop as browser would when hiding, then switch back to Chat with clientWidth > 0.
  chat.setActive(false, false);
  f.setScrollTopRaw(0);
  assert.equal(chat.el.clientWidth, 600, 'chat.el has non-zero clientWidth');

  let bottomCalls = 0;
  const origBottom = chat.bottom.bind(chat);
  chat.bottom = () => { bottomCalls++; origBottom(); };

  chat.setActive(true, false);
  assert.equal(bottomCalls, 1, 'setActive(true) performs exactly one immediate synchronous bottom() pin');
  assert.equal(f.getScrollTop(), geom.sh - geom.h, 'immediately pinned to bottom before rAF even when clientWidth > 0');
  assert.equal(chat.pinningLayout, true, '2-frame pin is armed');

  geom.sh = 3000;
  await f.flushRaf();
  assert.equal(f.getScrollTop(), 2500, '2-frame pin follows late layout after setActive(true)');
  assert.equal(chat.pinningLayout, false);
});

test('R41-W01: showWindow respects userScrollAwayUntil, reconciles stuck/jump when skipping pin, and downward scroll/keys/explicit jumps still pin', async (t) => {
  const identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  let tailTick = 0;
  const f = makeChatEnv(t, {
    deliverMessage: async () => ({ ok: true }),
    terminalChat: async (_id, q) => {
      if (q.identity) return { identity, source: 'src-1', end: 100 + tailTick * 10 };
      if ('after' in q) {
        tailTick++;
        return {
          identity, source: 'src-1',
          items: [{ id: `t${tailTick}`, offset: 100 + tailTick * 10, type: 'message', role: 'assistant', text: `stream ${tailTick}` }],
          start: 100 + (tailTick - 1) * 10, end: 100 + tailTick * 10, older: false, newer: false,
        };
      }
      return {
        identity, source: 'src-1',
        items: [
          { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'hello' },
          { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'world' },
        ],
        start: 0, end: 100, older: false, newer: false,
      };
    },
  });
  const { chat, geom, dispatch } = f;
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;

  geom.sh = 2400;
  await chat.load('latest');
  await f.flushRaf();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), 1900);

  // 1. User begins scrolling UP (first wheel tick; scrollTop still within 48px so stuck is still true).
  dispatch(chat.scroller, 'wheel', { deltaY: -20 });
  f.setScrollTopRaw(1880);
  assert.equal(chat.hasRecentUserScrollIntent(), true);
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  assert.equal(chat.stuck, true);

  // Streaming tail arrives and expands scrollHeight well beyond bottom.
  geom.sh = 3000;
  await chat.load('tail');
  assert.equal(f.getScrollTop(), 1880, 'showWindow(tail) must NOT yank active upward scroll back to bottom');
  assert.equal(chat.pinningLayout, false, 'showWindow(tail) must NOT arm layout pin while away-intent is active');
  assert.equal(chat.stuck, false, 'reconciles stuck=false when newly appended content leaves viewport above bottom');
  assert.equal(chat.jump.hidden, false, 'shows jump-to-latest button after skipping pin');

  // 2. Reaching bottom from unstuck clears userScrollAwayUntil so pinning resumes immediately.
  f.setScrollTopRaw(geom.sh - geom.h);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, true);
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'reaching bottom from unstuck clears userScrollAwayUntil');
  geom.sh = 3400;
  await chat.load('tail');
  assert.equal(f.getScrollTop(), 2900, 'tail resumes pinning after user returns to bottom');
  assert.equal(chat.pinningLayout, true);
  await f.flushRaf();

  // 3. Downward wheel (deltaY > 0) clears userScrollAwayUntil so showWindow + 2-frame pin still complete.
  dispatch(chat.scroller, 'wheel', { deltaY: 40 });
  assert.equal(chat.hasRecentUserScrollIntent(), true);
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'downward wheel clears away intent');
  geom.sh = 3600;
  await chat.load('tail');
  assert.equal(f.getScrollTop(), 3100, 'downward catch-up wheel allows showWindow to pin');
  assert.equal(chat.pinningLayout, true);
  geom.sh = 3800;
  await f.flushRaf();
  assert.equal(f.getScrollTop(), 3300, '2-frame pinToBottomAfterLayout completes after downward wheel');

  // 4. Keyboard directionality: upward keys set away intent; downward keys clear it.
  for (const keyInit of [{ key: 'PageUp' }, { key: 'Home' }, { key: 'ArrowUp' }, { key: ' ', shiftKey: true }]) {
    dispatch(chat.scroller, 'keydown', keyInit);
    assert.equal(chat.hasRecentUserScrollAwayIntent(), true, `key ${JSON.stringify(keyInit)} sets away intent`);
  }
  for (const keyInit of [{ key: 'PageDown' }, { key: 'End' }, { key: ' ' }]) {
    dispatch(chat.scroller, 'keydown', { key: 'PageUp' });
    dispatch(chat.scroller, 'keydown', keyInit);
    assert.equal(chat.hasRecentUserScrollIntent(), true);
    assert.equal(chat.hasRecentUserScrollAwayIntent(), false, `key ${JSON.stringify(keyInit)} clears away intent`);
  }

  // 5. Explicit latest(), resetWindow(), and send() clear userScrollAwayUntil.
  dispatch(chat.scroller, 'wheel', { deltaY: -30 });
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  geom.sh = 4000;
  await chat.latest();
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'latest() clears userScrollAwayUntil');
  assert.equal(f.getScrollTop(), 3500, 'latest() pins to bottom despite recent upward wheel');
  await f.flushRaf();

  dispatch(chat.scroller, 'wheel', { deltaY: -30 });
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  chat.resetWindow();
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'resetWindow() clears userScrollAwayUntil');

  await chat.load('latest');
  await f.flushRaf();
  dispatch(chat.scroller, 'wheel', { deltaY: -30 });
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  chat.input.value = 'follow up';
  chat.sendBtn.disabled = false;
  await chat.send('now');
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'send() clears userScrollAwayUntil in latest mode');

  // History-mode send() also clears userScrollAwayUntil before jumping to latest.
  chat.windowPage.read({
    items: [{ id: 'u0', offset: 1, type: 'message', role: 'user', text: 'older' }],
    start: 0, end: 10, older: false, newer: true,
  }, 'before');
  chat.mode = 'history';
  assert.equal(chat.windowPage.later, true);
  dispatch(chat.scroller, 'wheel', { deltaY: -30 });
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  chat.input.value = 'from history';
  chat.sendBtn.disabled = false;
  await chat.send('now');
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'send() clears userScrollAwayUntil in history mode');
});

test('R41-W02: direct <summary> click synchronously cancels 2-frame layout pin before async toggle fires while ignoring nested interactive controls', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom, dispatch, context, ro } = f;
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;

  geom.sh = 2400;
  await chat.load('latest');
  assert.equal(chat.pinningLayout, true, '2-frame pin is armed');
  assert.equal(f.rafQueue.size, 1);

  const det = context.h('details.chat-tool');
  det.open = false;
  const label = context.h('span', 'Read file');
  const fileBtn = context.h('button.chat-file', { type: 'button' }, 'src/app.js');
  const firstSummary = context.h('summary', label, fileBtn);
  const secondSummary = context.h('summary', 'secondary summary');
  const body = context.h('div', 'tool output');
  det.append(firstSummary, secondSummary, body);
  chat.list.append(det);

  // 1. Nested interactive button inside <summary> must NOT cancel layout pin or mark user scroll intent.
  dispatch(fileBtn, 'click');
  assert.equal(chat.pinningLayout, true, 'clicking button inside <summary> preserves active layout pin');
  assert.equal(chat.hasRecentUserScrollIntent(), false);

  // 2. Non-first <summary> inside <details> must NOT trigger user scroll intent.
  dispatch(secondSummary, 'click');
  assert.equal(chat.pinningLayout, true, 'clicking non-first <summary> preserves active layout pin');
  assert.equal(chat.hasRecentUserScrollIntent(), false);

  // 3. Default-prevented click on <summary> must NOT trigger user scroll intent.
  dispatch(label, 'click', { defaultPrevented: true });
  assert.equal(chat.pinningLayout, true, 'defaultPrevented click preserves active layout pin');
  assert.equal(chat.hasRecentUserScrollIntent(), false);

  // 4. Direct activation of first <summary> synchronously cancels layout pin & sets user scroll intent BEFORE toggle!
  const beforeScrollTop = f.getScrollTop();
  dispatch(label, 'click');
  assert.equal(chat.pinningLayout, false, '<summary> click cancels 2-frame layout pin synchronously');
  assert.equal(f.rafQueue.size, 0, '<summary> click cancels pending scrollPinFrame handle');
  assert.equal(chat.hasRecentUserScrollIntent(), true, '<summary> click sets userScrollUntil synchronously');
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);

  // Simulate HTML Standard §4.11.1: det.open flips synchronously and layout expands BEFORE queued async toggle fires.
  det.open = true;
  geom.sh = 3200;
  await f.flushRaf();
  dispatch(chat.scroller, 'scroll');
  ro.fire([]);
  assert.equal(f.getScrollTop(), beforeScrollTop, 'neither rAF, scroll, nor ResizeObserver yanks scrollTop past expanded disclosure');

  // Async toggle now fires and reconciles stuck=false / jump.hidden=false (Q22).
  dispatch(det, 'toggle');
  await Promise.resolve();
  assert.equal(f.getScrollTop(), beforeScrollTop);
  assert.equal(chat.stuck, false, 'Q22: expanding disclosure leaves user unstuck at expanded content');
  assert.equal(chat.jump.hidden, false);
});

test('R41-W03: locateMessage() / load(around) and before/after showWindow() cancel active 2-frame layout pin even near bottom', async (t) => {
  const identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  const rows = Array.from({ length: 6 }, (_, i) => ({
    id: `m${i + 1}`, offset: (i + 1) * 10, type: 'message', role: 'user', text: `message ${i + 1}`,
  }));
  const f = makeChatEnv(t, {
    terminalChat: async (_id, q) => ({
      identity, source: 'src-1',
      items: rows,
      start: 0, end: 100, older: 'around' in q, newer: false,
    }),
  });
  const { chat, geom } = f;
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;

  // Arm a 2-frame layout pin via load('latest').
  geom.sh = 2400;
  await chat.load('latest');
  assert.equal(chat.pinningLayout, true);
  assert.equal(f.rafQueue.size, 1);

  // Make scroller rect top=0 and target node m6 rect top=1886 so locateMessage sets scrollTop = 0 + 1886 - 0 - 16 = 1870
  // (within 48px of 1900 bottom -> nearChatBottom === true -> line 1726 sets stuck = true!).
  chat.scroller.getBoundingClientRect = () => ({ top: 0, bottom: 500, left: 0, right: 600, width: 600, height: 500 });
  const origQueryAll = chat.list.querySelectorAll.bind(chat.list);
  chat.list.querySelectorAll = (sel) => {
    const res = origQueryAll(sel);
    for (const el of res) {
      if (el.dataset?.id === 'm6' || el._chatIds?.includes?.('m6')) {
        el.getBoundingClientRect = () => ({ top: 1886, bottom: 1936, left: 0, right: 600, width: 600, height: 50 });
      }
    }
    return res;
  };

  await chat.locateMessage({ id: 'm6', offset: 60 }, '');
  assert.equal(chat.mode, 'latest');
  assert.equal(chat.stuck, true, 'target landed within 48px of bottom so stuck becomes true');
  assert.equal(chat.pinningLayout, false, 'showWindow(around) cancelled the stale 2-frame layout pin');
  assert.equal(f.rafQueue.size, 0, 'no stale scrollPinFrame left queued');
  assert.equal(f.getScrollTop(), 1870, 'scrollTop rests at located message, not yanked to 1900');

  // Even if scrollHeight grows on the next frame, the cancelled pin must NOT run.
  geom.sh = 2600;
  await f.flushRaf();
  assert.equal(f.getScrollTop(), 1870, 'cancelled layout pin does not jump away from located message');

  // showWindow('before', true, true) also cancels any active layout pin.
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  assert.equal(f.rafQueue.size, 1);
  chat.showWindow('before', true, true);
  assert.equal(chat.pinningLayout, false, 'showWindow(before) cancels layout pin');
  assert.equal(f.rafQueue.size, 0);
  assert.equal(f.getScrollTop(), 0);
  assert.equal(chat.stuck, false);
});

test('R41-W04: renderTab applies zoom BEFORE restoring chat/term scroll on !mounted rebuild and fires onReveal on mounted unzoom', () => {
  const dom = createDOM();
  const { document } = dom;
  const utilSrc = readJS('util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'));
  const termSrc = readJS('terminals.js');
  const termSlice = (a, b) => slice(termSrc, a, b).replace(/^export /gm, '');

  const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
  const leafKeys = (n) => leaves(n).map((x) => `${x.k}:${x.id}`);

  const order = [];
  const revealLog = [];
  let tabElRef = null;
  const makePane = (kind, id) => {
    const el = document.createElement('section');
    return {
      id,
      key: `${kind}:${id}`,
      kind,
      ctx: 'root:/repoA',
      released: false,
      floating: false,
      mountGeneration: 1,
      el,
      term: kind === 'terminal' ? {
        buffer: { active: { viewportY: 12, baseY: 12 } },
        focus() {},
        scrollToBottom() { order.push(`termRestore:${id}:zoomed=${tabElRef?.classList.contains('zoomed')}`); },
        scrollToLine() { order.push(`termLine:${id}:zoomed=${tabElRef?.classList.contains('zoomed')}`); },
      } : null,
      chat: kind === 'terminal' ? {
        captureScrollState() { return { stuck: true, scrollTop: 0 }; },
        restoreScrollState() { order.push(`chatRestore:${id}:zoomed=${tabElRef?.classList.contains('zoomed')}`); },
        onReveal() { revealLog.push(id); },
      } : null,
      ensureOpen() {},
      refit() {},
      focus() {},
    };
  };

  const p1 = makePane('terminal', 'p1');
  const p2 = makePane('terminal', 'p2');
  const b1 = makePane('browser', 'b1');
  const panes = new Map([p1, p2, b1].map((p) => [p.key, p]));
  const bodyEl = document.createElement('div');
  document.body.append(bodyEl);
  const spaces = new Map();
  const tab = {
    id: 'tab-1',
    focus: b1.key,
    tree: { d: 'h', r: 0.5, a: { d: 'v', r: 0.5, a: { k: 'terminal', id: 'p1' }, b: { k: 'terminal', id: 'p2' } }, b: { k: 'browser', id: 'b1' } },
  };
  const uiContexts = { 'root:/repoA': { active: 'tab-1', tabs: [tab] } };

  const env = vm.createContext({
    ...dom,
    panes,
    spaces,
    bodyEl,
    tabsEl: document.createElement('div'),
    workspaceState: 'ready',
    emptyCtxEl: null,
    pendingNewTab: null,
    pendingNewTabs: new Map(),
    pendingSplits: new Map(),
    cur: () => 'root:/repoA',
    ctxUi: (ctx) => uiContexts[ctx],
    T: () => uiContexts['root:/repoA'],
    paneKey: (n) => `${n.k}:${n.id}`,
    leafKeys,
    isFloating: () => false,
    floating: { slot: () => document.createElement('div') },
    liveZoom: (saved, keys) => (saved && keys.includes(saved.key) && keys.length > 1 ? saved : null),
    bus: { emit() {} },
    saveUiNow() {},
    saveUi() {},
    noteTabSwitch() {},
    renderTabHeaders() {},
    dedupeHeads() {},
    applyBroadcast() {},
    syncPaneCloseButtons() {},
    renderEmpty() {},
    renderTabs() {},
    renderWorkspaceNotice() {},
    renderNoDirectory() {},
    bgPump() {},
    zoomFromHead() {},
    markSeen() {},
    onFocus() {},
    splitDivider: () => env.h('div.pane-divider'),
    bindSplitDivider() {},
    requestAnimationFrame: () => 1,
    cancelAnimationFrame() {},
  });
  vm.runInContext(helpers, env);

  const code = termSlice('function space(ctx)', 'export function togglePaneZoom(')
    + termSlice('function renderTab(', '// 「3 分钟前」')
    + termSlice('function buildNode(tab,', 'function splitDivider(')
    + '\n({ space, zoomed, setZoom, renderTab });';
  const { space, zoomed, setZoom, renderTab } = vm.runInContext(code, env);

  // Initial mount of 3-pane split, then zoom browser pane b1.
  renderTab('root:/repoA', tab);
  tabElRef = space('root:/repoA').tabEls.get('tab-1');
  setZoom('root:/repoA', tab, { key: b1.key });
  assert.equal(tabElRef.classList.contains('zoomed'), true);
  assert.equal(tabElRef.dataset.zoom, b1.key);

  // 1. !mounted rebuild: closing zoomed browser pane b1 leaves split of p1 + p2; applyZoom MUST clear .zoomed BEFORE restoreScrollState!
  order.length = 0;
  revealLog.length = 0;
  tab.tree = { d: 'v', r: 0.5, a: { k: 'terminal', id: 'p1' }, b: { k: 'terminal', id: 'p2' } };
  tab.focus = p1.key;
  renderTab('root:/repoA', tab);
  assert.equal(tabElRef.classList.contains('zoomed'), false);
  assert.deepEqual(order, [
    'termRestore:p1:zoomed=false',
    'termRestore:p2:zoomed=false',
    'chatRestore:p1:zoomed=false',
    'chatRestore:p2:zoomed=false',
  ], 'applyZoom clears .zoomed BEFORE both term and chat scroll restore');

  // 2. mounted && unzoomed path: stale .zoomed class cleared by applyZoom triggers onReveal ONLY on formerly hidden siblings (not prevZoomKey).
  setZoom('root:/repoA', tab, { key: p1.key });
  assert.equal(tabElRef.classList.contains('zoomed'), true);
  assert.equal(tabElRef.dataset.zoom, p1.key);
  zoomed.delete(tab.id); // simulates zoom invalidated before mounted renderTab runs
  revealLog.length = 0;
  renderTab('root:/repoA', tab);
  assert.equal(tabElRef.classList.contains('zoomed'), false);
  assert.deepEqual(revealLog, ['p2'], 'mounted unzoom calls onReveal on newly unhidden sibling p2 and skips already-visible prevZoomKey p1');

  // 3. mounted && unzoomed while space s.el is hidden must NOT call onReveal.
  setZoom('root:/repoA', tab, { key: p1.key });
  zoomed.delete(tab.id);
  space('root:/repoA').el.hidden = true;
  revealLog.length = 0;
  renderTab('root:/repoA', tab);
  assert.deepEqual(revealLog, [], 'hidden space skips onReveal on mounted unzoom');
});

test('R41-W05: FloatingTerminal.show(), terminals.revealVisibleChats(), and main.js syncCenterReveal() fire onReveal on unhide transitions', () => {
  // Part A: FloatingTerminal.show() calls onReveal() synchronously after paint() and before ensureOpen()/focus().
  const dom = createDOM();
  const utilSrc = readJS('util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE');
  const floatSrc = readJS('floating-terminal.js');
  dom.window.innerWidth = 1200;
  dom.window.innerHeight = 800;
  const floatMain = dom.document.createElement('div');
  floatMain.id = 'main';
  floatMain.getBoundingClientRect = () => ({ left: 0, top: 0, right: 1200, bottom: 800, width: 1200, height: 800 });
  dom.document.body.append(floatMain);
  const floatEnv = vm.createContext({
    ...dom,
    floatingRect,
    sanitizeFloatingTerminal,
    trackPointer: () => () => {},
    ResizeObserver: class { observe() {} disconnect() {} },
    requestAnimationFrame: (fn) => { fn(); return 1; },
    cancelAnimationFrame() {},
  });
  vm.runInContext(
    `${helpers}\nglobalThis.icon = () => h('span');\n`
    + floatSrc.slice(floatSrc.indexOf('export class')).replace('export class', 'globalThis.FloatingTerminal = class'),
    floatEnv,
  );
  const seq = [];
  const floating = new floatEnv.FloatingTerminal({
    pin() {},
    save() { seq.push('save'); },
    resolve: async () => null,
    dragEnded() {},
    layoutChanged() {},
    showSource() {},
  });
  floating.state = { hostID: 'h1', ws: 'w1', id: 't1', ctx: 'root:/a', collapsed: true, rect: { x: 20, y: 20, width: 400, height: 300 } };
  floating.el.hidden = true;
  floating.pane = {
    label: () => 'Claude',
    chat: { onReveal() { seq.push(`onReveal:hidden=${floating.el.hidden}`); } },
    ensureOpen() { seq.push('ensureOpen'); },
    focus() { seq.push('focus'); },
  };
  assert.equal(floating.show(), true);
  assert.deepEqual(seq, ['onReveal:hidden=false', 'ensureOpen', 'focus', 'save'], 'FloatingTerminal.show reveals chat after unhiding and before ensureOpen/focus');

  // Calling show() when already visible does NOT double-fire onReveal().
  seq.length = 0;
  assert.equal(floating.show(), true);
  assert.deepEqual(seq, ['ensureOpen', 'focus', 'save'], 'already-visible FloatingTerminal.show does not re-trigger onReveal');

  // Part B: terminals.js revealVisibleChats() reveals visible #center panes, skips floating/released/zoomed-out/pendingNewTab.
  const termSrc = readJS('terminals.js');
  const paneHelpers = slice(termSrc, 'const termPane = (p) =>', '// Panes still without a stream');
  const revealFn = slice(termSrc, 'export function revealVisibleChats()', 'export function refitAll()').replace(/^export /, '');
  const revealed = [];
  const mkPane = (id, extra = {}) => ({
    key: `terminal:${id}`, kind: 'terminal', released: false,
    chat: { onReveal() { revealed.push(id); } },
    ...extra,
  });
  const pVis = mkPane('vis');
  const pSib = mkPane('sib');
  const pRel = mkPane('rel', { released: true });
  const pFloat = mkPane('float');
  let zoomedKey = null;
  let pendingNewTab = null;
  const termCtx = vm.createContext({
    activeTab: () => 'tab-1',
    tabPanes: () => [pVis, pSib, pRel],
    isFloating: (p) => p === pFloat,
    floating: { pane: pFloat, state: { collapsed: false } },
    zoomKey: () => zoomedKey,
    cur: () => 'root:/a',
    get pendingNewTab() { return pendingNewTab; },
  });
  const { revealVisibleChats } = vm.runInContext(`${paneHelpers}\n${revealFn}\n({ revealVisibleChats });`, termCtx);

  revealVisibleChats();
  assert.deepEqual(revealed, ['vis', 'sib'], 'revealVisibleChats reveals visible non-floating non-released panes');

  revealed.length = 0;
  zoomedKey = pVis.key;
  revealVisibleChats();
  assert.deepEqual(revealed, ['vis'], 'revealVisibleChats skips zoomed-out sibling panes');

  revealed.length = 0;
  zoomedKey = null;
  pendingNewTab = { selected: true, ctx: 'root:/a' };
  revealVisibleChats();
  assert.deepEqual(revealed, [], 'revealVisibleChats skips while pendingNewTab hides active tab');

  // Part C: main.js syncCenterReveal() fires term.revealVisibleChats() on closing Settings & exiting Code Focus.
  const mainSrc = readJS('main.js');
  const layoutSlice = slice(mainSrc, 'let lastCodeVisible = null;', 'let refitRaf = 0;');
  const settingsStart = mainSrc.indexOf("bus.on('settings-visibility',");
  const settingsSlice = mainSrc.slice(settingsStart, mainSrc.indexOf('\n});', settingsStart) + '\n});'.length);
  const events = new Map();
  const bus = {
    on(name, fn) { (events.get(name) || events.set(name, []).get(name)).push(fn); },
    emit(name, val) { for (const fn of events.get(name) || []) fn(val); },
  };
  const makeEl = () => {
    const classes = new Set();
    return {
      hidden: false,
      clientWidth: 1200,
      style: { setProperty() {} },
      classList: {
        contains: (k) => classes.has(k),
        toggle: (k, v) => { if (v) classes.add(k); else classes.delete(k); },
      },
      setAttribute() {},
      tabIndex: 0,
    };
  };
  let revealCalls = 0;
  const app = {
    wsId: 'ws-1',
    projects: [{ id: 'p1' }],
    settings: { rightPanel: 'editor', sidebarWidth: 240, filesPanelWidth: 300 },
    ui: { codeHidden: false, codeFocused: false, sidebarHidden: false, sizes: { sidebar: 240, code: 0.45 } },
  };
  const mainEl = makeEl();
  const mainSandbox = vm.createContext({
    app,
    bus,
    mainEl,
    settingsEl: makeEl(),
    sideEl: makeEl(),
    codeEl: makeEl(),
    fileEl: makeEl(),
    filesPane: makeEl(),
    historyPane: makeEl(),
    sashFiles: makeEl(),
    sashLeft: makeEl(),
    sashCode: makeEl(),
    fileTab: makeEl(),
    historyTab: makeEl(),
    document: { body: makeEl() },
    files: { rightPanel: () => app.settings.rightPanel },
    hasCap: () => true,
    CAP: { editor: 'editor' },
    codeColumnVisible: (u, projects) => projects > 0 && !u.codeHidden,
    setSidebarWidth() {},
    sideWidth: () => 240,
    term: { refitAll() {}, revealVisibleChats() { revealCalls++; } },
    refitRaf: 0,
    requestAnimationFrame: () => 1,
  });
  const { applyLayout } = vm.runInContext(`${layoutSlice}\n${settingsSlice}\n({ applyLayout });`, mainSandbox);

  applyLayout();
  assert.equal(revealCalls, 0, 'initial layout does not reveal');

  // Open then close Settings -> reveals once on close.
  bus.emit('settings-visibility', true);
  assert.equal(mainEl.classList.contains('settings-active'), true);
  assert.equal(revealCalls, 0);
  bus.emit('settings-visibility', false);
  assert.equal(mainEl.classList.contains('settings-active'), false);
  assert.equal(revealCalls, 1, 'closing Settings synchronously calls term.revealVisibleChats()');

  // Enter then exit Code Focus -> reveals once on exit.
  app.ui.codeFocused = true;
  applyLayout();
  assert.equal(mainEl.classList.contains('code-focus'), true);
  assert.equal(revealCalls, 1);
  app.ui.codeFocused = false;
  applyLayout();
  assert.equal(mainEl.classList.contains('code-focus'), false);
  assert.equal(revealCalls, 2, 'exiting Code Focus synchronously calls term.revealVisibleChats()');

  // Open + close Settings while STILL in Code Focus -> waits until Code Focus exits too!
  app.ui.codeFocused = true;
  applyLayout();
  bus.emit('settings-visibility', true);
  bus.emit('settings-visibility', false);
  assert.equal(revealCalls, 2, 'closing Settings while Code Focus still hides #center does not spuriously reveal');
  app.ui.codeFocused = false;
  applyLayout();
  assert.equal(revealCalls, 3, 'exiting Code Focus after Settings closed reveals #center once');
});

test('R41-W06: ChatRail.onTrackWheel marks scroll intent with away polarity and ChatRail.activate cancels layout pin + clears stuck before scrollTop mutation', async (t) => {
  const identity = { run: 'run-1', engine: 'claude', session: 's-1' };
  const rows = [
    { id: 'u1', offset: 10, type: 'message', role: 'user', text: 'first prompt' },
    { id: 'a1', offset: 20, type: 'message', role: 'assistant', text: 'first answer' },
    { id: 'u2', offset: 30, type: 'message', role: 'user', text: 'second prompt' },
    { id: 'a2', offset: 40, type: 'message', role: 'assistant', text: 'second answer' },
  ];
  const f = makeChatEnv(t, {
    withRail: true,
    terminalChat: async (_id, q) => {
      if ('after' in q) {
        return {
          identity, source: 'src-1',
          items: [{ id: 'a3', offset: 50, type: 'message', role: 'assistant', text: 'streamed' }],
          start: 40, end: 50, older: false, newer: false,
        };
      }
      return { identity, source: 'src-1', items: rows, start: 0, end: 40, older: false, newer: false };
    },
  });
  const { chat, geom, dispatch } = f;
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;
  assert.ok(chat.rail, 'real ChatRail is attached');

  geom.sh = 2400;
  await chat.load('latest');
  assert.equal(chat.pinningLayout, true, '2-frame pin is active');
  assert.equal(f.getScrollTop(), 1900);

  // 1. Wheel UP over ChatRail track cancels layout pin, sets away intent, scrolls up, and is not yanked back by scroll/rAF/tail.
  Object.defineProperty(chat.rail.track, 'scrollHeight', { get: () => 100, configurable: true });
  Object.defineProperty(chat.rail.track, 'clientHeight', { get: () => 200, configurable: true });
  let prevented = false;
  chat.rail.onTrackWheel({
    deltaY: -80, deltaX: 0, deltaMode: 0,
    preventDefault() { prevented = true; },
    stopPropagation() {},
  });
  assert.equal(prevented, true);
  assert.equal(chat.pinningLayout, false, 'ChatRail upward wheel cancels 2-frame layout pin');
  assert.equal(f.rafQueue.size, 0);
  assert.equal(chat.hasRecentUserScrollIntent(), true);
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  assert.equal(f.getScrollTop(), 1820);
  dispatch(chat.scroller, 'scroll');
  geom.sh = 2600;
  await chat.load('tail');
  await f.flushRaf();
  assert.equal(f.getScrollTop(), 1820, 'ChatRail wheel-up is never yanked back by scroll, rAF, or streaming tail');
  assert.equal(chat.stuck, false);

  // 2. Wheel DOWN over ChatRail sets userScrollUntil and clears userScrollAwayUntil.
  chat.rail.onTrackWheel({
    deltaY: 80, deltaX: 0, deltaMode: 0,
    preventDefault() {},
    stopPropagation() {},
  });
  assert.equal(chat.hasRecentUserScrollIntent(), true);
  assert.equal(chat.hasRecentUserScrollAwayIntent(), false, 'ChatRail downward wheel clears away intent');

  // 3. ChatRail.activate() in-DOM jump cancels layout pin and clears stuck BEFORE mutating scroller.scrollTop!
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  assert.equal(chat.stuck, true);
  assert.equal(f.rafQueue.size, 1);

  chat.rail.turns = [
    { id: 'u1', offset: 10, text: 'first prompt' },
    { id: 'u-old', offset: 2, text: 'earlier off-page prompt' },
  ];
  const userNode = [...chat.list.children].find((el) => el.dataset?.id === 'u1');
  assert.ok(userNode, 'in-DOM user message u1 exists');
  chat.scroller.getBoundingClientRect = () => ({ top: 0, bottom: 500, left: 0, right: 600, width: 600, height: 500 });
  userNode.getBoundingClientRect = () => ({ top: -1200, bottom: -1150, left: 0, right: 600, width: 600, height: 50 });

  const observedBeforeScrollTopSet = [];
  const origDesc = Object.getOwnPropertyDescriptor(chat.scroller, 'scrollTop');
  Object.defineProperty(chat.scroller, 'scrollTop', {
    get: origDesc.get,
    set(v) {
      observedBeforeScrollTopSet.push({ pinningLayout: chat.pinningLayout, stuck: chat.stuck, next: v });
      origDesc.set.call(this, v);
      dispatch(chat.scroller, 'scroll');
    },
    configurable: true,
  });

  assert.equal(await chat.rail.activate(0), true);
  assert.equal(observedBeforeScrollTopSet.length, 1);
  assert.equal(observedBeforeScrollTopSet[0].pinningLayout, false, 'cancelLayoutPin runs BEFORE scroller.scrollTop mutation');
  assert.equal(observedBeforeScrollTopSet[0].stuck, false, 'chat.stuck=false runs BEFORE scroller.scrollTop mutation');
  const landedScrollTop = f.getScrollTop();
  assert.equal(landedScrollTop, 2100 - 1200 - 16, 'scrollTop landed at jumped user message');
  await f.flushRaf();
  assert.equal(f.getScrollTop(), landedScrollTop, 'in-DOM rail jump stays pinned at target across rAFs');

  // Restore scrollTop descriptor before cross-page jump check.
  Object.defineProperty(chat.scroller, 'scrollTop', origDesc);

  // 4. ChatRail.activate() cross-page jump cancels layout pin BEFORE calling locateMessage().
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  let pinningAtLocate = null;
  chat.locateMessage = async () => {
    pinningAtLocate = chat.pinningLayout;
  };
  await chat.rail.activate(1);
  assert.equal(pinningAtLocate, false, 'cross-page rail activate cancels layout pin BEFORE locateMessage()');
});
