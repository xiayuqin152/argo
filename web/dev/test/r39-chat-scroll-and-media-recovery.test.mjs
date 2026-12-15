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
    id: 'b1', key: 'browser:b1', kind: 'browser', st: { terminal: pane.id }, released: false, mountGeneration: 1,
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
  dispatch(chat.scroller, 'wheel', { deltaY: -40 });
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

  const tabHost = f.context.h('div.tab-host');
  f.document.body.append(tabHost);
  tabHost.append(pane.el);
  const floatBody = f.context.h('div.floating-terminal-body');
  f.document.body.append(floatBody);
  const origBodyReplace = floatBody.replaceChildren.bind(floatBody);
  floatBody.replaceChildren = (...kids) => {
    if (kids.includes(pane.el)) f.resetScrollTopAsBrowserDetach();
    return origBodyReplace(...kids);
  };
  const makeSlot = () => {
    const slotEl = f.context.h('div.floating-terminal-slot');
    const origReplaceWith = slotEl.replaceWith.bind(slotEl);
    slotEl.replaceWith = (...nodes) => {
      if (nodes.includes(pane.el)) f.resetScrollTopAsBrowserDetach();
      return origReplaceWith(...nodes);
    };
    return slotEl;
  };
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
    placeholder: null,
    slot: makeSlot,
    paint() {},
    body: floatBody,
    env: { save() {}, pin() {}, returnPane() {}, focus() {}, layoutChanged() {} },
  });
  pane.host.offsetWidth = 500;

  // 1. Bottom-pinned Chat stays pinned across attach() and close().
  chat.bottom();
  assert.equal(chat.stuck, true);
  assert.equal(f.getScrollTop(), geom.sh - geom.h);
  floating.attach(pane, { focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, true, 'FloatingTerminal.attach preserves bottom-pinned stuck state');
  assert.equal(f.getScrollTop(), geom.sh - geom.h);

  floating.close({ focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, true, 'FloatingTerminal.close preserves bottom-pinned stuck state');
  assert.equal(f.getScrollTop(), geom.sh - geom.h);

  // 2. Mid-history anchor stays preserved across attach() and close().
  dispatch(chat.scroller, 'wheel', { deltaY: -40 });
  f.setScrollTopRaw(850); // m3 (starts at 800) at offset -50
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, false);
  floating.state = { hostID: 'host-1', ws: 'ws-1', id: pane.id, ctx: pane.ctx, collapsed: false, rect: { x: 100, y: 100, width: 500, height: 400 } };
  floating.attach(pane, { focus: false });
  await f.flushRaf();
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 850, 'FloatingTerminal.attach restores mid-history scroll position');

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

  // 4. Genuine user scroll-up via vertical wheel, touchmove, scrollbar-track pointerdown, and PageUp keydown all unstick cleanly.
  for (const gesture of [
    () => dispatch(chat.scroller, 'wheel', { deltaY: -40 }),
    () => dispatch(chat.scroller, 'touchmove'),
    () => dispatch(chat.scroller, 'pointerdown', { clientX: geom.w - 4, clientY: geom.top + 100 }),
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

  // 6. User upward wheel during active layout pinning cancels pinning immediately and never fights back on rAF.
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  dispatch(chat.scroller, 'wheel', { deltaY: -40 });
  assert.equal(chat.pinningLayout, false, 'user wheel cancels active layout pin');
  f.setScrollTopRaw(400);
  dispatch(chat.scroller, 'scroll');
  await f.flushRaf();
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 400, 'cancelled rAF must not snap user back to bottom');
});

test('Part B (Pointerdown scrollbar track): blank .chat-scroll margin clicks never unstick or cancel layout pin, while real scrollbar track clicks do', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom, dispatch } = f;
  let scrollWidth = geom.w;
  let rectWidth = geom.w;
  let rectHeight = geom.h;
  Object.defineProperty(chat.scroller, 'scrollWidth', { get: () => scrollWidth, configurable: true });
  chat.scroller.getBoundingClientRect = () => ({
    top: geom.top, bottom: geom.top + rectHeight, left: 0, right: rectWidth, width: rectWidth, height: rectHeight,
  });

  // 1. Blank left/right/bottom margin & coordinate-less pointerdown on .chat-scroll must NOT cancel pin or unstick.
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  for (const init of [
    {}, // missing coordinates
    { clientX: 12, clientY: geom.top + 80 }, // blank left gutter
    { clientX: geom.w / 2, clientY: geom.top + geom.h - 24 }, // blank space below .chat-list
    { clientX: geom.w - 30, clientY: geom.top + 120 }, // inside content area left of overlay scrollbar
  ]) {
    dispatch(chat.scroller, 'pointerdown', init);
    assert.equal(chat.pinningLayout, true, `blank click ${JSON.stringify(init)} must preserve active layout pin`);
    assert.equal(chat.hasRecentUserScrollIntent(), false, `blank click ${JSON.stringify(init)} must not set scroll intent`);
  }
  // Clicking a child node inside .chat-list near the right edge also must not trigger scroller scrollbar intent.
  dispatch(chat.list.children[0], 'pointerdown', { clientX: geom.w - 2, clientY: geom.top + 100 });
  assert.equal(chat.pinningLayout, true);
  assert.equal(chat.hasRecentUserScrollIntent(), false);

  // Right-edge click when NOT overflowing vertically must NOT set scroll intent.
  const prevSh = geom.sh;
  geom.sh = geom.h;
  dispatch(chat.scroller, 'pointerdown', { clientX: geom.w - 2, clientY: geom.top + 100 });
  assert.equal(chat.pinningLayout, true, 'non-overflowing right-edge click must not cancel pin');
  assert.equal(chat.hasRecentUserScrollIntent(), false);
  geom.sh = prevSh;

  // 2. Classic vertical scrollbar track (rect.width > clientWidth) cancels pin and marks away intent.
  rectWidth = geom.w + 15;
  dispatch(chat.scroller, 'pointerdown', { clientX: geom.w + 5, clientY: geom.top + 100 });
  assert.equal(chat.pinningLayout, false, 'classic vertical scrollbar click cancels layout pin');
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
  rectWidth = geom.w;

  // 3. Overlay vertical scrollbar track (rect.width === clientWidth, right - 16) cancels pin and marks away intent.
  chat.pinToBottomAfterLayout({ immediate: true });
  chat.userScrollUntil = 0; chat.userScrollAwayUntil = 0;
  dispatch(chat.scroller, 'pointerdown', { clientX: geom.w - 6, clientY: geom.top + 100 });
  assert.equal(chat.pinningLayout, false, 'overlay vertical scrollbar click cancels layout pin');
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);

  // 4. Horizontal scrollbar track (scrollWidth > clientWidth) cancels pin and marks away intent.
  scrollWidth = geom.w + 300;
  chat.pinToBottomAfterLayout({ immediate: true });
  chat.userScrollUntil = 0; chat.userScrollAwayUntil = 0;
  dispatch(chat.scroller, 'pointerdown', { clientX: 120, clientY: geom.top + geom.h - 4 });
  assert.equal(chat.pinningLayout, false, 'horizontal scrollbar click cancels layout pin');
  assert.equal(chat.hasRecentUserScrollAwayIntent(), true);
});

test('Part B (parkScrollState & hidden restore): parking before detach prevents detached capture wipe and hidden restore waits for clientHeight > 0', async (t) => {
  const f = makeChatEnv(t);
  const { pane, chat, geom, dispatch, io } = f;

  // Scroll up to m4 at offset -40px (m1..m3 = 3 * 400 = 1200 -> scrollTop = 1240).
  dispatch(chat.scroller, 'wheel', { deltaY: -40 });
  f.setScrollTopRaw(1240);
  dispatch(chat.scroller, 'scroll');
  assert.equal(chat.stuck, false);
  assert.equal(chat.jump.hidden, false);

  // Park scroll state BEFORE detaching pane.el (as clearWorkspaceView / retireHost / FloatingTerminal.close do).
  const parked = chat.parkScrollState();
  assert.equal(parked.stuck, false);
  assert.equal(parked.anchorId, 'm4');
  assert.equal(parked.anchorOffset, -40);
  assert.equal(chat.pendingScrollRestore, parked);

  // Detach pane.el and simulate browser resetting scrollTop to 0.
  pane.el.remove();
  f.resetScrollTopAsBrowserDetach();
  assert.equal(chat.scroller.isConnected, false);

  // Detached captureScrollState() returns parked state instead of wiping to { stuck: false, scrollTop: 0, anchorId: null }!
  const detachedCapture = chat.captureScrollState();
  assert.deepEqual(detachedCapture, parked, 'detached capture returns parked anchor instead of scrollTop=0');

  // Reattach pane into a hidden tab (clientHeight === 0): restoreScrollState MUST NOT evaluate nearChatBottom(0-0-0 <= 48)!
  f.document.body.append(pane.el);
  geom.h = 0;
  geom.sh = 0;
  f.setScrollTopRaw(0);
  chat.restoreScrollState(detachedCapture);
  await f.flushRaf();
  assert.equal(chat.stuck, false, 'hidden restore must never evaluate nearChatBottom at clientHeight=0');
  assert.equal(chat.jump.hidden, false);
  assert.deepEqual(chat.pendingScrollRestore, parked, 'hidden restore keeps pendingScrollRestore for reveal');

  // Unhide tab with reflowed item heights (400 -> 300): onReveal() restores exact m4 anchor (-40px -> scrollTop=940)!
  geom.h = 500;
  geom.itemHeights = [300, 300, 300, 300, 300, 300];
  geom.sh = 1800;
  chat.onReveal();
  assert.equal(chat.pendingScrollRestore, null, 'onReveal consumes pendingScrollRestore');
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 940, 'onReveal restores exact m4 anchor despite height reflow');
  assert.equal(chat.list.children[3].getBoundingClientRect().top - chat.scroller.getBoundingClientRect().top, -40);

  // Also verify IntersectionObserver applies pendingScrollRestore when onReveal ran while clientHeight was still 0.
  dispatch(chat.scroller, 'wheel', { deltaY: -40 });
  f.setScrollTopRaw(620); // m3 at -20px (2 * 300 = 600)
  dispatch(chat.scroller, 'scroll');
  chat.userScrollUntil = 0; chat.userScrollAwayUntil = 0;
  const parked2 = chat.parkScrollState();
  assert.equal(parked2.anchorId, 'm3');
  io.fire(false);
  geom.h = 0;
  f.setScrollTopRaw(0);
  chat.restoreScrollState(parked2);
  chat.onReveal(); // still clientHeight === 0, stays stashed
  assert.deepEqual(chat.pendingScrollRestore, parked2);
  geom.h = 500;
  io.fire(true);
  assert.equal(chat.pendingScrollRestore, null, 'IntersectionObserver consumes pendingScrollRestore when visible with clientHeight > 0');
  assert.equal(chat.stuck, false);
  assert.equal(f.getScrollTop(), 620);

  // Verify terminals.js clearWorkspaceView & retireHost call parkScrollState() BEFORE p.el.remove().
  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /function clearWorkspaceView\(\)[\s\S]{0,450}p\.chat\?\.parkScrollState\?\.\(\);\s*p\.el\.remove\(\)/);
  assert.match(termSrc, /export function retireHost\(hostID\)[\s\S]{0,900}p\.chat\?\.parkScrollState\?\.\(\);\s*p\.el\.remove\(\)/);

  // Verify FloatingTerminal.close() with disconnected placeholder calls parkScrollState() BEFORE pane.el.remove().
  const viewSrc = readJS('floating-terminal.js');
  const fc = vm.createContext({
    document: f.document, window: f.window, h: f.context.h, icon: f.context.icon,
    floatingRect, sanitizeFloatingTerminal, trackPointer: () => () => {},
    ResizeObserver: class { observe() {} disconnect() {} },
    requestAnimationFrame: f.context.requestAnimationFrame, cancelAnimationFrame: f.context.cancelAnimationFrame,
  });
  vm.runInContext(viewSrc.slice(viewSrc.indexOf('export class')).replace('export class', 'this.FloatingTerminal = class'), fc);
  const floatBody = f.context.h('div.floating-terminal-body');
  f.document.body.append(floatBody);
  floatBody.append(pane.el);
  const ops = [];
  const origPark = chat.parkScrollState.bind(chat);
  chat.parkScrollState = () => { ops.push(`park:connected=${chat.scroller.isConnected}`); return origPark(); };
  const origRemove = pane.el.remove.bind(pane.el);
  pane.el.remove = () => { ops.push('remove'); return origRemove(); };
  const fl = Object.create(fc.FloatingTerminal.prototype);
  Object.assign(fl, {
    state: { hostID: 'host-1', ws: 'ws-1', id: pane.id, ctx: pane.ctx, collapsed: false, rect: { x: 10, y: 10, width: 500, height: 400 } },
    pane, serial: 0, activity: false, placeholder: { isConnected: false },
    paint() {}, body: floatBody,
    env: { save() {}, pin() {}, returnPane() {}, focus() {}, layoutChanged() {} },
  });
  fl.close({ focus: false });
  assert.deepEqual(ops, ['park:connected=true', 'remove'], 'FloatingTerminal.close parks scroll state while still connected before detaching pane.el');
});

test('Part B (Fonts & async image mediaKey failure settle): document.fonts.ready and async retryImageWithMediaKey onFail re-pin bottom when visible & stuck', async (t) => {
  const f = makeChatEnv(t);
  const { chat, geom, document, context } = f;

  // 1. One-shot document.fonts.ready re-pins when late web-font swap expands scrollHeight while stuck at latest.
  let resolveFonts;
  document.fonts = { ready: new Promise((r) => { resolveFonts = r; }) };
  const pane2 = {
    ...f.pane, id: 'pane-2', key: 'terminal:pane-2',
    el: context.h('section.pane', { dataset: { pane: 'terminal:pane-2' } }),
    head: context.h('header', context.h('div.acts')),
    host: context.h('div.xterm-host'),
  };
  pane2.el.append(pane2.head, pane2.host);
  document.body.append(pane2.el);
  const chat2 = new context.AgentChat(pane2);
  t.after(() => { if (!chat2.disposed) chat2.dispose(); });
  chat2.visible = true;
  chat2.setActive(true, false);
  let st2 = 0, sh2 = 2000;
  Object.defineProperty(chat2.scroller, 'clientWidth', { get: () => 600, configurable: true });
  Object.defineProperty(chat2.scroller, 'clientHeight', { get: () => 500, configurable: true });
  Object.defineProperty(chat2.scroller, 'scrollHeight', { get: () => sh2, configurable: true });
  Object.defineProperty(chat2.scroller, 'scrollTop', { get: () => st2, set: (v) => { st2 = Math.max(0, Math.min(Number(v) || 0, Math.max(0, sh2 - 500))); }, configurable: true });
  Object.defineProperty(chat2.el, 'clientWidth', { get: () => 600, configurable: true });
  chat2.bottom();
  assert.equal(st2, 1500);
  sh2 = 2240; // font swap makes content 240px taller
  resolveFonts();
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(st2, 1740, 'document.fonts.ready re-pins bottom after late font layout growth');

  // 2. Async retryImageWithMediaKey failure in makeImageTile / session-markdown triggers scheduleImageSettle() -> bottom().
  chat.bottom();
  let asyncOnFail = null;
  let asyncOnSettle = null;
  context.retryImageWithMediaKey = (_img, _url, onFail, onSettle) => {
    asyncOnFail = onFail;
    asyncOnSettle = onSettle;
  };
  const tile = chat.makeImageTile({ url: '/api/chat/image?id=1', name: 'shot.png' });
  chat.list.append(tile);
  geom.sh = 2900; // image fallback tile alters list height after initial error
  f.setScrollTopRaw(1900);
  asyncOnFail();
  asyncOnSettle?.();
  await Promise.resolve();
  assert.equal(f.getScrollTop(), 2400, 'async retryImageWithMediaKey failure re-pins pinned latest chat');

  // Guard: hidden / zero-size chat does NOT call bottom() on image settle.
  let bottomCalls = 0;
  const origBottom = chat.bottom.bind(chat);
  chat.bottom = () => { bottomCalls++; origBottom(); };
  chat.visible = false;
  chat.scheduleImageSettle();
  await Promise.resolve();
  assert.equal(bottomCalls, 0, 'hidden chat skips onImageSettle bottom()');
  chat.visible = true;
  geom.h = 0;
  chat.scheduleImageSettle();
  await Promise.resolve();
  assert.equal(bottomCalls, 0, 'zero-height chat skips onImageSettle bottom()');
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

test('CSL-3 (terminals.js renderTab): hides newly created inactive tabs before restoreScrollState so parked pendingScrollRestore survives workspace switches and visibility transitions', async (t) => {
  const f = makeChatEnv(t);
  const { pane, chat, geom, dispatch, document, context } = f;
  const utilSrc = readJS('util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'));
  const termSrc = readJS('terminals.js');
  const termSlice = (a, b) => slice(termSrc, a, b).replace(/^export /gm, '');
  const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
  const leafKeys = (n) => leaves(n).map((x) => `${x.k}:${x.id}`);

  // Layout-aware clientHeight: returns 0 whenever pane.el is detached or inside any hidden ancestor!
  const isLayoutVisible = (node) => {
    let cur = node;
    while (cur) {
      if (cur.hidden) return false;
      cur = cur.parentNode;
    }
    return node.isConnected;
  };
  Object.defineProperty(chat.scroller, 'clientHeight', {
    get: () => (isLayoutVisible(chat.scroller) ? geom.h : 0),
    configurable: true,
  });

  // Scroll pane (tab-2) mid-history to m4 (-40px -> scrollTop=1240), then park and detach (A -> B).
  dispatch(chat.scroller, 'wheel', { deltaY: -40 });
  f.setScrollTopRaw(1240);
  dispatch(chat.scroller, 'scroll');
  chat.userScrollUntil = 0;
  chat.userScrollAwayUntil = 0;
  const parked = chat.parkScrollState();
  assert.equal(parked.anchorId, 'm4');
  assert.equal(parked.anchorOffset, -40);
  pane.el.remove();
  f.resetScrollTopAsBrowserDetach();

  const pane1 = {
    id: 'pane-1', key: 'terminal:pane-1', kind: 'terminal', ctx: 'root:/repoA',
    released: false, mountGeneration: 1, el: context.h('section.pane'),
    chat: null, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.ctx = 'root:/repoA';
  pane.released = false;
  pane.mountGeneration = 1;
  pane.ensureOpen = () => {};
  pane.refit = () => {};
  pane.focus = () => {};
  const panes = new Map([[pane1.key, pane1], [pane.key, pane]]);
  const spaces = new Map();
  const bodyEl = context.h('div.term-body');
  document.body.append(bodyEl);
  const uiContexts = {
    'root:/repoA': {
      active: 'tab-1',
      tabs: [
        { id: 'tab-1', focus: pane1.key, tree: { k: 'terminal', id: 'pane-1' } },
        { id: 'tab-2', focus: pane.key, tree: { k: 'terminal', id: pane.id } },
      ],
    },
  };
  const hiddenDuringAppend = [];
  const env = vm.createContext({
    ...f.dom, panes, spaces, bodyEl, tabsEl: context.h('div'),
    workspaceState: 'ready', emptyCtxEl: null, pendingNewTab: null, pendingNewTabs: new Map(), pendingSplits: new Map(),
    cur: () => 'root:/repoA', ctxUi: (c) => uiContexts[c], T: () => uiContexts['root:/repoA'],
    paneKey: (n) => `${n.k}:${n.id}`, leafKeys, isFloating: () => false, floating: null,
    liveZoom: () => null, bus: { emit() {} }, saveUiNow() {}, saveUi() {}, noteTabSwitch() {},
    renderTabHeaders() {}, dedupeHeads() {}, applyBroadcast() {}, syncPaneCloseButtons() {},
    renderEmpty() {}, renderTabs() {}, bgPump() {}, zoomFromHead() {}, markSeen() {}, onFocus() {},
    splitDivider: () => env.h('div.pane-divider'), bindSplitDivider() {},
    requestAnimationFrame: () => 1, cancelAnimationFrame() {},
  });
  vm.runInContext(helpers, env);
  const code = termSlice('function space(ctx)', 'export function togglePaneZoom(')
    + termSlice('function renderTab(', '// 「3 分钟前」')
    + termSlice('function buildNode(tab,', 'function splitDivider(')
    + termSlice('function renderContext(ctx,', '// ---------- deferred focus ownership')
    + '\n({ space, renderTab, renderContext, activate });';
  const { space, renderTab, renderContext, activate } = vm.runInContext(code, env);

  // Intercept space().el.append to confirm inactive tabview is already hidden before append!
  const sA = space('root:/repoA');
  const origAppend = sA.el.append.bind(sA.el);
  sA.el.append = (...nodes) => {
    for (const n of nodes) hiddenDuringAppend.push({ hidden: Boolean(n.hidden) });
    return origAppend(...nodes);
  };

  // Return to Workspace A while tab-1 is active (tab-2 is newly created & inactive).
  renderContext('root:/repoA');
  assert.deepEqual(hiddenDuringAppend, [{ hidden: false }, { hidden: true }], 'newly created inactive tab has el.hidden=true before s.el.append');
  assert.deepEqual(chat.pendingScrollRestore, parked, 'renderTab keeps pendingScrollRestore parked on newly mounted inactive tab');

  // Second workspace round-trip (A -> B -> A) without visiting tab-2 must NOT lose parked anchor!
  assert.deepEqual(chat.parkScrollState(), parked, 'parkScrollState while tab-2 is hidden preserves parked anchor');
  pane.el.remove();
  f.resetScrollTopAsBrowserDetach();
  spaces.clear();
  renderContext('root:/repoA');
  assert.deepEqual(chat.pendingScrollRestore, parked, 'pendingScrollRestore survives repeated A->B->A->B->A without visiting tab-2');

  // Activating tab-2 now reveals it and restores the exact m4 (-40px) anchor even after height reflow!
  geom.itemHeights = [300, 300, 300, 300, 300, 300];
  geom.sh = 1800;
  activate('tab-2');
  assert.equal(chat.pendingScrollRestore, null, 'activate() consumes parked pendingScrollRestore on reveal');
  assert.equal(f.getScrollTop(), 940, 'exact m4 (-40px) anchor restored after reflow');

  // Visibility transition during !mounted rebuild: visible -> hidden captures live scroll BEFORE hiding, then parks it!
  f.setScrollTopRaw(620); // m3 at -20px
  const tab2 = uiContexts['root:/repoA'].tabs[1];
  const tab2El = space('root:/repoA').tabEls.get('tab-2');
  tab2El._treeRoot = null; // force !mounted rebuild
  uiContexts['root:/repoA'].active = 'tab-1'; // tab-2 transitions false -> true
  renderTab('root:/repoA', tab2, false);
  assert.equal(tab2El.hidden, true);
  assert.equal(chat.pendingScrollRestore?.anchorId, 'm3', 'false->true rebuild captures live anchor before hiding and parks it');
  assert.equal(chat.pendingScrollRestore?.anchorOffset, -20);

  // Visibility transition during !mounted rebuild: hidden -> visible reads parked anchor BEFORE unhiding, then restores live!
  f.resetScrollTopAsBrowserDetach();
  tab2El._treeRoot = null; // force !mounted rebuild
  uiContexts['root:/repoA'].active = 'tab-2'; // tab-2 transitions true -> false
  renderTab('root:/repoA', tab2, false);
  assert.equal(tab2El.hidden, false);
  assert.equal(chat.pendingScrollRestore, null, 'true->false rebuild restores parked anchor after unhiding');
  assert.equal(f.getScrollTop(), 620, 'true->false rebuild lands on parked m3 anchor instead of stale scrollTop=0');
});

