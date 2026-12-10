// Regression tests for R39 Part B (Chat scroll preservation across pane detach/reattach,
// browser collapse, floating attach/detach, resize/reflow, and visibility reveal)
// and F03 (main.js mediaKey link-wait and reconnect recovery).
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
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { floatingRect, sanitizeFloatingTerminal } from '../../js/layout-model.js';
import { ReconnectCycle } from '../../js/reconnect-policy.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (src, from, to) => {
  const a = src.indexOf(from);
  const b = src.indexOf(to, a + from.length);
  assert.ok(a >= 0 && b > a, `missing slice: ${from}`);
  return src.slice(a, b);
};

function makeChatEnv(t) {
  const dom = createDOM();
  const { document, window, Node, dispatch } = dom;
  document.head ||= document.createElement('head');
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
  let ioInstance = null;
  let roInstance = null;

  const rows = Array.from({ length: 6 }, (_, i) => ({
    id: `m${i + 1}`, offset: (i + 1) * 10, type: 'message', role: 'user', text: `message ${i + 1}`,
  }));

  const context = vm.createContext({
    ...dom, ...deliveryModel, ...ime, ...quote, ...drop, ...clip, ...xfer, ...usage, ...chatModelModel,
    chatScope, capChatReceipts, chatReceiptStatus, nearChatBottom,
    CHAT_DELIVERED_GRACE_MS, reconcileChatReceipts, isSlashCommandText,
    chatSlashMatches, resolveChatSendMode, backgroundActivitySummary,
    projectChat, ChatWindow, askChoices, askLabels, messageQuote, MAX_CODE_CONTEXTS,
    chatElapsed: () => '1 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (t) => ({ paths: [], displayText: t }), chatImageURL: () => '',
    mediaURL: (u) => u, retryImageWithMediaKey: (img, _u, fn) => img?.addEventListener?.('error', () => fn?.(), { once: true }),
    viewImage() {}, openLocalPath() {}, questionAnswered() {}, copyText() {}, toast() {},
    newAttemptID: () => 'att-1', LINK_WAIT_MS: 1000,
    apiFor: () => ({
      terminalChat: async () => ({ identity: { run: 'run-1', engine: 'claude', session: 's-1' }, items: rows, start: 0, end: 100, newer: false }),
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
    setTimeout: () => 1, clearTimeout: () => {},
    requestAnimationFrame: (fn) => { const id = ++rafSeq; rafQueue.set(id, fn); return id; },
    cancelAnimationFrame: (id) => { rafQueue.delete(id); },
    getComputedStyle: () => ({ paddingBottom: '8px' }),
    ChatNavigation: class { constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); } reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} },
    ChatRail: null,
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls='') => h('span', { class: cls ? 'i ' + cls : 'i' });`, context);
  const chatSrc = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat;`, context);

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
  chat.visible = true;
  chat.setActive(true, false);
  t.after(() => { if (!chat.disposed) chat.dispose(); });

  // Controllable scroller & list-child layout geometry model.
  const geom = { w: 600, h: 500, sh: 2400, top: 60, itemHeights: [400, 400, 400, 400, 400, 400] };
  let scrollTop = 0;
  Object.defineProperty(chat.scroller, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.scroller, 'clientHeight', { get: () => geom.h, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollHeight', { get: () => geom.sh, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollTop', {
    get: () => scrollTop,
    set: (v) => { scrollTop = Math.max(0, Math.min(Number(v) || 0, Math.max(0, geom.sh - geom.h))); },
    configurable: true,
  });
  chat.scroller.getBoundingClientRect = () => ({ top: geom.top, bottom: geom.top + geom.h, left: 0, right: geom.w, width: geom.w, height: geom.h });
  Object.defineProperty(chat.el, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.el, 'clientHeight', { get: () => geom.h + 120, configurable: true });

  // Populate 6 user messages so this.list.children has predictable dataset.id nodes.
  chat.windowPage.read({ items: rows, start: 0, end: 100, newer: false }, 'latest');
  chat.showWindow('latest', true, true);
  chat.cancelRead();
  const bindRowRects = () => {
    for (let i = 0; i < chat.list.children.length; i++) {
      const idx = i;
      chat.list.children[i].getBoundingClientRect = () => {
        let y = 0;
        for (let k = 0; k < idx; k++) y += geom.itemHeights[k];
        const top = geom.top + y - scrollTop;
        return { top, bottom: top + geom.itemHeights[idx], left: 0, right: geom.w, width: geom.w, height: geom.itemHeights[idx] };
      };
    }
  };
  bindRowRects();

  const flushRaf = async () => {
    for (let n = 0; rafQueue.size && n < 8; n++) {
      for (const [id, fn] of [...rafQueue]) {
        if (rafQueue.delete(id)) fn();
      }
    }
    await Promise.resolve();
    await Promise.resolve();
  };

  return {
    dom, document, window, dispatch, context, pane, chat, geom,
    getScrollTop: () => scrollTop,
    resetScrollTopAsBrowserDetach: () => { scrollTop = 0; },
    setScrollTopRaw: (v) => { scrollTop = v; },
    flushRaf,
    io: ioInstance,
    ro: roInstance,
  };
}

test('Part B (renderTab): closing/collapsing split browser pane preserves Chat bottom-pinned state AND mid-history anchor across DOM detach/reattach', async (t) => {
  const f = makeChatEnv(t);
  const { document, dispatch, pane, chat, geom } = f;

  // Build real renderTab + buildNode + mountedNode + syncMountedSplit from web/js/terminals.js.
  const termSrc = readJS('terminals.js');
  const termSlice = (a, b) => slice(termSrc, a, b).replace(/^export /gm, '');
  const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
  const leafKeys = (n) => leaves(n).map((x) => `${x.k}:${x.id}`);
  const browserPane = {
    id: 'b1', key: 'browser:b1', kind: 'browser', released: false, mountGeneration: 1,
    el: f.context.h('section.pane.browser-pane', { dataset: { pane: 'browser:b1' } }),
  };
  const panes = new Map([[pane.key, pane], [browserPane.key, browserPane]]);
  const layout = { active: 'tab-1', tabs: [] };
  const tabSpace = { el: f.context.h('div.ctx-space'), tabEls: new Map() };
  document.body.append(tabSpace.el);

  // Simulate real browser behavior: setting el.textContent = '' detaches pane.el and resets scroller.scrollTop to 0!
  const origTextDesc = Object.getOwnPropertyDescriptor(f.dom.Node.prototype, 'textContent');
  Object.defineProperty(tabSpace.el, '_patchTab', { value: true });
  const env = vm.createContext({
    document,
    h: f.context.h,
    panes,
    space: () => tabSpace,
    ctxUi: () => layout,
    cur: () => 'root:/repo',
    pendingNewTab: null,
    pendingSplits: new Map(),
    paneKey: (n) => `${n.k}:${n.id}`,
    leafKeys,
    isFloating: () => false,
    noteTabSwitch() {},
    applyZoom() {},
    renderTabHeaders() {},
    dedupeHeads() {},
    applyBroadcast() {},
    syncPaneCloseButtons() {},
    bgPump() {},
    zoomFromHead() {},
    splitDivider: () => f.context.h('div.pane-divider'),
    bindSplitDivider() {},
    requestAnimationFrame: f.context.requestAnimationFrame,
    cancelAnimationFrame: f.context.cancelAnimationFrame,
    onDetach: () => f.resetScrollTopAsBrowserDetach(),
  });
  const renderCode = termSlice('function renderTab(', '// 「3 分钟前」')
    + termSlice('function buildNode(tab,', 'function splitDivider(')
    + '\n({ renderTab });';
  const { renderTab } = vm.runInContext(renderCode, env);

  // Mount initial split layout: [Chat pane | Browser pane].
  const tab = {
    id: 'tab-1',
    focus: pane.key,
    tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: pane.id }, b: { k: 'browser', id: browserPane.id } },
  };
  layout.tabs.push(tab);
  renderTab('root:/repo', tab);
  const tabEl = tabSpace.tabEls.get('tab-1');
  // Intercept tabEl.textContent = '' to simulate real browser resetting scrollTop to 0 when pane.el is detached!
  Object.defineProperty(tabEl, 'textContent', {
    get() { return origTextDesc.get.call(this); },
    set(v) {
      if (v === '' && this.contains?.(pane.el)) f.resetScrollTopAsBrowserDetach();
      return origTextDesc.set.call(this, v);
    },
    configurable: true,
  });

  // Scenario 1: Chat is pinned at bottom (stuck = true); closing/collapsing browser pane detaches & widens pane.el!
  chat.bottom();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), geom.sh - geom.h);

  // Close browser pane: tree shrinks from split to single Chat leaf; pane widens (600 -> 1000) and text reflows shorter (2400 -> 1800).
  tab.tree = { k: 'terminal', id: pane.id };
  geom.w = 1000;
  geom.itemHeights = [300, 300, 300, 300, 300, 300];
  geom.sh = 1800;
  renderTab('root:/repo', tab);
  // Even if the browser fires a stray post-reattach scroll event at scrollTop=0 before rAF settles, Chat MUST stay pinned!
  f.setScrollTopRaw(0);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, true, 'stray re-attach scroll event during pinning must not clear stuck');
  assert.equal(f.getScrollTop(), geom.sh - geom.h, 'Chat snapped straight back to bottom');
  await f.flushRaf();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), geom.sh - geom.h);
  assert.equal(chat.jump.hidden, true);

  // Scenario 2: User scrolls up to read mid-history message m4 (stuck = false); reopening/closing browser keeps exact anchor!
  dispatch(chat.scroller, 'wheel');
  // m1..m3 are 3*300 = 900px, so scrollTop = 940 puts m4 at top -40px from scrollerTop.
  f.setScrollTopRaw(940);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, false, 'user wheel scroll unsticks cleanly');
  assert.equal(chat.jump.hidden, false);
  const m4BeforeTop = chat.list.children[3].getBoundingClientRect().top - chat.scroller.getBoundingClientRect().top;
  assert.equal(m4BeforeTop, -40);

  // Re-split browser pane: pane narrows back (1000 -> 600), each item grows from 300px -> 420px!
  tab.tree = { d: 'h', r: 0.5, a: { k: 'terminal', id: pane.id }, b: { k: 'browser', id: browserPane.id } };
  // Simulate pre-detach width during capture, then post-detach narrower width during restore.
  const origCapture = chat.captureScrollState.bind(chat);
  chat.captureScrollState = () => {
    const saved = origCapture();
    // After capture (during reattach layout), pane narrows to 600px and items reflow to 420px each.
    geom.w = 600;
    geom.itemHeights = [420, 420, 420, 420, 420, 420];
    geom.sh = 2520;
    return saved;
  };
  renderTab('root:/repo', tab);
  await f.flushRaf();
  // m1..m3 now occupy 3*420 = 1260px -> to keep m4 at offset -40, scrollTop must be 1300!
  assert.equal(chat.stuck, false, 'mid-history scroll stays unstuck');
  assert.equal(f.getScrollTop(), 1300, 'mid-history restore anchors exact same message m4 despite width reflow');
  const m4AfterTop = chat.list.children[3].getBoundingClientRect().top - chat.scroller.getBoundingClientRect().top;
  assert.equal(m4AfterTop, -40, 'm4 stays at identical viewport offset (-40px)');
});

test('Part B (FloatingTerminal): floating attach and close preserve Chat bottom-pinned state and mid-history scroll anchor', async (t) => {
  const f = makeChatEnv(t);
  const { pane, chat, geom, dispatch } = f;
  const viewSrc = readJS('floating-terminal.js');

  const slot = { isConnected: true, replaceWith(node) { this.isConnected = false; f.resetScrollTopAsBrowserDetach(); node.isConnected = true; } };
  const c = vm.createContext({
    document: f.document,
    window: f.window,
    h: f.context.h,
    icon: f.context.icon,
    floatingRect,
    sanitizeFloatingTerminal,
    trackPointer: () => () => {},
    ResizeObserver: class { observe() {} disconnect() {} },
    requestAnimationFrame: f.context.requestAnimationFrame,
    cancelAnimationFrame: f.context.cancelAnimationFrame,
  });
  vm.runInContext(viewSrc.slice(viewSrc.indexOf('export class')).replace('export class', 'this.FloatingTerminal = class'), c);

  const floating = Object.create(c.FloatingTerminal.prototype);
  Object.assign(floating, {
    state: { hostID: 'host-1', ws: 'ws-1', id: pane.id, ctx: pane.ctx, collapsed: false, rect: { x: 100, y: 100, width: 500, height: 400 } },
    pane: null,
    serial: 0,
    activity: false,
    placeholder: slot,
    paint() {},
    body: {
      children: [],
      replaceChildren(...kids) {
        if (kids.includes(pane.el)) f.resetScrollTopAsBrowserDetach();
        this.children = kids;
      },
    },
    env: { save() {}, pin() {}, returnPane() {}, focus() {}, layoutChanged() {} },
  });
  pane.host.offsetWidth = 500;
  Object.defineProperty(pane.el, 'isConnected', { value: true, configurable: true, writable: true });

  // 1. Bottom-pinned Chat stays pinned across attach() and close().
  chat.bottom();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), geom.sh - geom.h);
  floating.attach(pane, { focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, true, 'FloatingTerminal.attach preserves bottom-pinned stuck state');
  assert.equal(f.getScrollTop(), geom.sh - geom.h);

  floating.placeholder = { isConnected: true, replaceWith() { f.resetScrollTopAsBrowserDetach(); } };
  floating.close({ focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, true, 'FloatingTerminal.close preserves bottom-pinned stuck state');
  assert.equal(f.getScrollTop(), geom.sh - geom.h);

  // 2. Mid-history anchor stays preserved across attach() and close().
  dispatch(chat.scroller, 'wheel');
  f.setScrollTopRaw(850); // m3 (starts at 800) at offset -50
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, false);
  floating.state = { hostID: 'host-1', ws: 'ws-1', id: pane.id, ctx: pane.ctx, collapsed: false, rect: { x: 100, y: 100, width: 500, height: 400 } };
  floating.placeholder = { isConnected: true, replaceWith() { f.resetScrollTopAsBrowserDetach(); } };
  floating.attach(pane, { focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 850, 'FloatingTerminal.attach restores mid-history scroll position');

  floating.placeholder = { isConnected: true, replaceWith() { f.resetScrollTopAsBrowserDetach(); } };
  floating.close({ focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 850, 'FloatingTerminal.close restores mid-history scroll position');
});

test('Part B (Resize/Reflow/Visibility): layout-driven scroll before rAF stays pinned, ResizeObserver & IntersectionObserver pin immediately, while genuine user scroll always unsticks', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom, dispatch, io, ro } = f;

  chat.bottom();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), 1900);

  // 1. Width narrows & scrollHeight jumps BEFORE ResizeObserver/rAF, browser fires a scroll event while scrollTop is still 1900 (far from 3200-500=2700).
  geom.w = 380;
  geom.sh = 3200;
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, true, 'layout/reflow scroll event before rAF must NOT flip stuck to false');
  assert.equal(f.getScrollTop(), 2700, 'scroll listener pins back to new bottom immediately');
  assert.equal(chat.jump.hidden, true);

  // 2. ResizeObserver callback pins immediately synchronously before rAF runs!
  geom.w = 500;
  geom.sh = 2800;
  f.setScrollTopRaw(1500);
  ro.fire([{ target: chat.el }]);
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), 2300, 'ResizeObserver pins bottom synchronously with zero 1-frame jump');

  // 3. IntersectionObserver reveal (false -> true, e.g. switching back to tab) re-pins bottom when stuck & latest.
  io.fire(false);
  f.setScrollTopRaw(0);
  io.fire(true);
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), 2300, 'IntersectionObserver reveal re-pins stuck latest chat to bottom');
  await f.flushRaf();

  // 4. Genuine user scroll-up via wheel, touchmove, pointerdown on scroller, and PageUp keydown all unstick cleanly.
  for (const gesture of [
    () => dispatch(chat.scroller, 'wheel'),
    () => dispatch(chat.scroller, 'touchmove'),
    () => dispatch(chat.scroller, 'pointerdown'),
    () => dispatch(chat.scroller, 'keydown', { key: 'PageUp' }),
  ]) {
    chat.bottom();
    assert.equal(chat.stuck, true);
    gesture();
    f.setScrollTopRaw(500);
    dispatch(chat.scroller, 'scroll');
    assert.equal(chat.stuck, false, 'genuine user scroll gesture must unstick immediately');
    assert.equal(f.getScrollTop(), 500, 'must never fight user scroll back to bottom');
    assert.equal(chat.jump.hidden, false);
  }

  // 5. Programmatic scrollTop change WITHOUT geometry change also unsticks cleanly (preserves e2e/scroll-follow semantics).
  chat.bottom();
  assert.equal(chat.stuck, true);
  f.setScrollTopRaw(600);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, false, 'programmatic scroll without geometry change unsticks cleanly');
  assert.equal(f.getScrollTop(), 600);

  // 6. User wheel during active layout pinning cancels pinning immediately and never fights back on rAF.
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  dispatch(chat.scroller, 'wheel');
  assert.equal(chat.pinningLayout, false, 'user wheel cancels active layout pin');
  f.setScrollTopRaw(400);
  dispatch(chat.scroller, 'scroll');
  await f.flushRaf();
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 400, 'cancelled rAF must not snap user back to bottom');
});

test('F03 (main.js): refreshMediaKey waits for link live, retries transient boot failures via ReconnectCycle, and recovers on reconnect/workspace-lists', async () => {
  const mainSrc = readJS('main.js');
  const helperSrc = slice(mainSrc, 'const mediaKeyCycle = new ReconnectCycle', '\nfunction terminalCycleFor(');

  let linkIsUnknown = true;
  let linkLiveResolve = null;
  let currentPageKey = 'aa'.repeat(32);
  let currentMediaKey = '';
  let attempts = 0;
  let succeedAtAttempt = 3;
  const timers = new Map();
  let timerSeq = 0;

  const ctx = vm.createContext({
    ReconnectCycle,
    MAX_AUTO_FAILURES: 3,
    pageKey: () => currentPageKey,
    mediaKey: () => currentMediaKey,
    pageHostID: () => 'self',
    linkUnknown: () => linkIsUnknown,
    waitForLinkLive: () => new Promise((r) => { linkLiveResolve = r; }),
    ensureMediaKey: async () => {
      attempts++;
      if (attempts >= succeedAtAttempt) {
        currentMediaKey = 'bb'.repeat(32);
        return true;
      }
      return false;
    },
    setTimeout: (fn, ms) => { const id = ++timerSeq; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
  });
  vm.runInContext(`${helperSrc}\nglobalThis.refreshMediaKey = refreshMediaKey; globalThis.mediaKeyCycle = mediaKeyCycle;`, ctx);

  // 1. Starts while link is unknown: waits on waitForLinkLive instead of failing immediately.
  const waiting = ctx.refreshMediaKey();
  await Promise.resolve();
  assert.equal(attempts, 0, 'does not call ensureMediaKey while linkUnknown(pageHostID()) is true');
  assert.ok(linkLiveResolve);

  // 2. Link comes live -> attempt 1 fails -> schedules 1000ms retry.
  linkIsUnknown = false;
  linkLiveResolve();
  assert.equal(await waiting, false);
  assert.equal(attempts, 1);
  assert.equal(timers.size, 1);
  assert.equal([...timers.values()][0].ms, 1000);

  // 3. Fire retry 1 -> attempt 2 fails -> schedules 2000ms retry.
  const [id1, t1] = [...timers.entries()][0];
  timers.delete(id1);
  t1.fn();
  await new Promise((r) => setImmediate(r));
  assert.equal(attempts, 2);
  assert.equal(timers.size, 1);
  assert.equal([...timers.values()][0].ms, 2000);

  // 4. Fire retry 2 -> attempt 3 succeeds -> mediaKey populated and cycle reset!
  const [id2, t2] = [...timers.entries()][0];
  timers.delete(id2);
  t2.fn();
  await new Promise((r) => setImmediate(r));
  assert.equal(attempts, 3);
  assert.equal(currentMediaKey, 'bb'.repeat(32));
  assert.equal(ctx.mediaKeyCycle.failureCount, 0);
  assert.equal(timers.size, 0);

  // 5. Verify main.js wires refreshMediaKey into link, transport-reconnect, manual-reconnect, workspace-lists, and boot.
  assert.match(mainSrc, /bus\.on\('link',[\s\S]{0,220}refreshMediaKey/);
  assert.match(mainSrc, /function resyncAfterReconnect\(\)\s*\{[\s\S]{0,160}refreshMediaKey/);
  assert.match(mainSrc, /bus\.on\('manual-reconnect',[\s\S]{0,160}refreshMediaKey/);
  assert.match(mainSrc, /bus\.on\('workspace-lists',[\s\S]{0,160}refreshMediaKey/);
  assert.match(mainSrc, /const mediaKeyReady =[\s\S]{0,280}linkUnknown\(pageHostID\(\)\)/);
});
