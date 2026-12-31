// Regression tests for Web RC-2, RC-3, RC-5, and RC-7:
// - RC-2: TermPool LRU touch & headless revival in Chat mode, release() polling
//   preservation while visible, managed lifecycle updates via 'agent-terminals'.
// - RC-3: Chat lifecycle banners (exited/released/awaitingViewer/exitCode=0),
//   omitted-field live defaults, composer lock with readable/searchable history,
//   unknown/pasted warning receipts & notice surfacing, v.ended queue CTAs,
//   and resumeRun(run, fallback) synthesis.
// - RC-5: Cross-workspace FloatingTerminal currentCard() via pane.card(),
//   fallback waiting card, error card + resumeErroredRun(), and non-truncated
//   queue hold row with 「去终端查看」.
// - RC-7: History-mode send hitting stale boundary identity / waiting /
//   409 session_changed breaks deadlock, resets mode='latest', reloads, and
//   exposes 「放入当前输入框」 without setting retryIntent.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { TermPool } from '../../js/termpool.js';
import {
  readWorkingEnterMode, writeWorkingEnterMode,
  isSlashCommandText, chatSlashMatches, resolveChatSendMode,
  reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS,
  chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
} from '../../js/agent-chat-model.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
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

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (src, from, to) => {
  const a = src.indexOf(from);
  const b = src.indexOf(to, a);
  assert.ok(a >= 0 && b > a, `missing slice ${from} .. ${to}`);
  return src.slice(a, b);
};
const flush = async (n = 6) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };

function textOf(node) {
  if (!node) return '';
  if (typeof node === 'string') return node;
  return node.textContent ?? '';
}

function createChatFixture(t, {
  managed = true,
  engine = 'claude',
  crossWorkspaceCard = null,
  paneInfo = {},
  resumeRun = null,
  withResumeAPI = true,
  withCancelDialogAPI = true,
} = {}) {
  const dom = createDOM();
  const { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get: () => this.children.length });
  document.head = document.createElement('head');
  document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  const utilSrc = readJS('util.js');
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

  const timers = new Map(), frames = new Map(), observers = new Set();
  const delivered = [], resumeCalls = [], cancelDialogCalls = [], copied = [], historyOpens = [], navReadyCalls = [], ensureOpenCalls = [], busEvents = [], openQueueCalls = [], resumeRunCalls = [];
  let clockID = 0, attemptSeq = 0;
  let deliverResult = { ok: true, delivered: true };
  let resumeResult = { sent: true };
  let pageData = {
    identity: { engine, session: 's-1', ...(managed ? { run: 'run-1' } : { pid: 101, start: '100', started: '2026-01-01T00:00:00Z' }) },
    source: 'src-1',
    items: [],
    start: 0,
    end: 0,
    newer: false,
  };
  let boundaryResponder = null;
  const cards = new Map();
  if (managed && !crossWorkspaceCard) {
    cards.set('run-1', {
      run: 'run-1', terminal: 'pane-1', id: 's-1', engine,
      profile: engine === 'codex' ? 'Codex' : 'Claude Code',
      state: 'done', cwd: '/repo/demo',
    });
  }

  const api = {
    terminalChat: async (_id, q = {}) => {
      if (q.identity) {
        if (boundaryResponder) return boundaryResponder(q);
        return { identity: pageData.identity, end: pageData.end ?? 0 };
      }
      return structuredClone(pageData);
    },
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
    ...(withResumeAPI ? {
      resume: async (run, body) => {
        resumeCalls.push({ run, body });
        return typeof resumeResult === 'function' ? resumeResult(run, body) : resumeResult;
      },
    } : {}),
    ...(withCancelDialogAPI ? {
      cancelTerminalDialog: async (id, { target }) => {
        cancelDialogCalls.push({ id, target });
        return { sent: true };
      },
    } : {}),
  };

  class Observer {
    constructor(fn) { this.fn = fn; observers.add(this); }
    observe() {}
    disconnect() { observers.delete(this); }
  }

  const context = vm.createContext({
    ...dom, ...deliveryModel, ...ime, ...quote, ...drop, ...clip, ...xfer, ...usage, ...chatModelModel,
    readWorkingEnterMode, writeWorkingEnterMode,
    isSlashCommandText, chatSlashMatches, resolveChatSendMode,
    reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS, chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
    projectChat, ChatWindow, askChoices, askLabels, messageQuote, MAX_CODE_CONTEXTS,
    slashTable: async () => [],
    chatElapsed: () => '5 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (txt) => ({ paths: [], displayText: txt }), chatImageURL: () => '',
    viewImage() {}, openLocalPath() {}, questionAnswered() {},
    copyText: (text, msg) => copied.push({ text, msg }),
    toast() {},
    newAttemptID: () => `att-${++attemptSeq}`,
    LINK_WAIT_MS: 1000,
    apiFor: () => api,
    approvalSnapshotVersion: () => 0,
    agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'host-1',
    visiblePane: () => true,
    isMac: true,
    asset: (v) => v,
    app: { wsId: 'ws-1', home: '/home/dev', agents: { bound: () => cards } },
    IntersectionObserver: Observer,
    ResizeObserver: Observer,
    AbortController, FormData, URL, console,
    setTimeout: (fn) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    requestAnimationFrame: (fn) => { const id = ++clockID; frames.set(id, fn); return id; },
    cancelAnimationFrame: (id) => { frames.delete(id); },
    ChatNavigation: class {
      constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); }
      reset() {}
      updateReady(ready) { navReadyCalls.push(ready); }
      pause() {}
      resume() {}
      dispose() {}
      open() {}
    },
    ChatRail: null,
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls='') => h('span', { class: cls ? 'i ' + cls : 'i', dataset: { icon: n } });`, context);
  context.bus.on('agents-changed', () => busEvents.push('agents-changed'));
  const chatSrc = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat; globalThis.setChatDelivery = setChatDelivery;`, context);

  const resumeFn = resumeRun || ((run, fallback) => { resumeRunCalls.push({ run, fallback }); return Promise.resolve(true); });
  context.setChatDelivery(async (req) => {
    delivered.push(req);
    return typeof deliverResult === 'function' ? deliverResult(req) : deliverResult;
  }, {
    openQueue: (r, opts) => openQueueCalls.push({ run: r, opts }),
    setQueued() {},
    resumeRun: resumeFn,
  });

  const agentStub = managed ? { run: 'run-1', engine } : null;
  const pane = {
    hostID: 'host-1',
    ws: crossWorkspaceCard ? 'ws-other' : 'ws-1',
    id: 'pane-1',
    key: 'terminal:pane-1',
    ctx: 'root:/repo',
    agent: agentStub,
    card: crossWorkspaceCard ? () => crossWorkspaceCard : undefined,
    info: {
      id: 'pane-1',
      cwd: '/repo/demo',
      unmanaged: managed ? null : { engine, state: 'done', session: { engine, id: 's-1', source: 'src-1', identity: pageData.identity } },
      ...paneInfo,
    },
    el: context.h('section.pane-term'),
    head: context.h('header', context.h('div.acts')),
    host: context.h('div.xterm-host'),
    markSeen() {},
    flushOutbox() {},
    ensureOpen(opts) { ensureOpenCalls.push(opts); },
    refit() {},
    focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);

  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.setActive(true, false);
  chat._loadHistoryModule = async () => ({ openAgentHistory: (opts) => historyOpens.push(opts) });

  t.after(() => {
    if (!chat.disposed) chat.dispose();
    assert.equal(timers.size, 0, 'all timers cleaned on dispose');
    assert.equal(frames.size, 0, 'all frames cleaned on dispose');
    assert.equal(observers.size, 0, 'all observers disconnected on dispose');
  });

  return {
    dom, context, pane, chat, api, cards, timers, delivered, resumeCalls, cancelDialogCalls,
    copied, historyOpens, navReadyCalls, ensureOpenCalls, busEvents, openQueueCalls, resumeRunCalls,
    setPage: (p) => { pageData = p; },
    setBoundary: (fn) => { boundaryResponder = fn; },
    setDeliverResult: (r) => { deliverResult = r; },
    setResumeResult: (r) => { resumeResult = r; },
  };
}

// =============================================================================
// RC-2: TermPool LRU touch, headless revival, release() polling, agent-terminals
// =============================================================================

test('RC-2: TerminalPane.ensureOpen revives released Chat pane when .xterm-host has offsetWidth===0 and touches TermPool without mounting xterm/WebGL', () => {
  const termSource = readJS('terminals.js');
  const paneClassSrc = slice(termSource, 'class TerminalPane {', "registerPaneType('terminal'");
  const touched = [];
  const stoppedTimings = [];
  const calls = [];
  const pool = new TermPool({ max: 2, release: (p) => p.release() });
  const origTouch = pool.touch.bind(pool);
  pool.touch = (id) => { touched.push(id); return origTouch(id); };

  const sandbox = {
    pool,
    poolKey: (id, hostID) => `${hostID}:${id}`,
    switchTimings: {
      pending: (p) => ({ pane: p }),
      mark: () => {},
      stop: (timing, reason) => stoppedTimings.push({ pane: timing?.pane?.id, reason }),
      forget: () => {},
    },
    app: { settings: { termFontFamily: '', termLineHeight: 1 } },
    termFontSize: () => 13,
    fontFamilyFor: () => 'mono',
  };
  const Pane = vm.runInNewContext(`${paneClassSrc}\nTerminalPane`, sandbox);

  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    id: 't-chat', hostID: 'host-1', key: 'terminal:t-chat',
    el: { isConnected: true, offsetWidth: 800 },
    host: { isConnected: true, offsetWidth: 0, offsetHeight: 0 }, // hidden by .pane-term.chat-active > .xterm-host { display: none }
    chat: { active: true, visible: true },
    released: true,
    opened: false,
    term: null,
    sock: null,
    _updateDirty: true,
    makeTerm() { calls.push('makeTerm'); this.term = { options: {} }; this.released = false; },
    connect() { calls.push('connect'); this.sock = { open: true }; },
    openTerm() { calls.push('openTerm'); },
    attachWebgl() { calls.push('attachWebgl'); },
    reattachWebgl() { calls.push('reattachWebgl'); },
    refit() { calls.push('refit'); },
    flushOutbox() { calls.push('flushOutbox'); },
    syncFont() { calls.push('syncFont'); },
    update() { calls.push('update'); },
    release() { calls.push('release'); this.released = true; this.term = null; this.sock = null; },
  });
  pool.add('host-1:t-chat', p);
  touched.length = 0;

  // Reveal in Chat mode with host.offsetWidth === 0: headless revival + pool.touch + dirty update, NO openTerm/WebGL/refit!
  p.ensureOpen();
  assert.equal(p.released, false);
  assert.ok(p.term, 'headless term created');
  assert.ok(p.sock, 'IO socket reconnected');
  assert.equal(p.opened, false, 'xterm DOM stays unmounted in Chat mode');
  assert.equal(p._updateDirty, false);
  assert.deepEqual(calls, ['makeTerm', 'connect', 'update']);
  assert.deepEqual(touched, ['host-1:t-chat']);
  assert.deepEqual(stoppedTimings, [{ pane: 't-chat', reason: 'non-xterm-surface' }]);

  // Switching back to Terminal view (chat.active = false, host.offsetWidth > 0) now mounts xterm + WebGL + refit.
  calls.length = 0;
  p.chat.active = false;
  p.host.offsetWidth = 800;
  p.ensureOpen();
  assert.equal(p.opened, true);
  assert.ok(calls.includes('openTerm'));
  assert.ok(calls.includes('attachWebgl'));
  assert.ok(calls.includes('refit'));
});

test('RC-2: .agent-chat mousedown touches TermPool and revives released pane without focusing xterm', () => {
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    parentElement: { get() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; } },
  });
  const termSource = readJS('terminals.js');
  const exemptMatch = termSource.match(/static FOCUS_EXEMPT = ([^;]+);/);
  const listenerStart = termSource.indexOf("    this.el.addEventListener('mousedown', (e) => {");
  const listenerEnd = termSource.indexOf('    // The capture route is the single action route', listenerStart);
  const listenerCode = termSource.slice(listenerStart, listenerEnd);

  const paneEl = dom.document.createElement('div');
  paneEl.className = 'pane pane-term';
  const chatEl = dom.document.createElement('section');
  chatEl.className = 'agent-chat';
  const child = dom.document.createElement('div');
  chatEl.append(child);
  paneEl.append(chatEl);
  dom.document.body.append(paneEl);

  const events = [];
  const pane = {
    id: 't-1', hostID: 'host-1', el: paneEl, released: true,
    revive() { events.push('revive'); this.released = false; },
    markSeen() { events.push('markSeen'); },
    focus() { events.push('focus'); },
  };
  const fn = vm.runInNewContext(`(function() { ${listenerCode} })`, {
    TerminalPane: { FOCUS_EXEMPT: vm.runInNewContext(exemptMatch[1]) },
    pool: { touch: (k) => events.push(`touch:${k}`) },
    poolKey: (id, hostID) => `${hostID}:${id}`,
    focusNextFrame: (cb) => cb(),
  });
  fn.call(pane);

  dom.dispatch(child, 'mousedown', { bubbles: true, button: 0 });
  assert.deepEqual(events, ['touch:host-1:t-1', 'revive', 'markSeen']);
});

test('RC-2: TerminalPane.release preserves chat HTTP polling while chat.active && chat.visible, cancels otherwise', () => {
  const termSource = readJS('terminals.js');
  const paneClassSrc = slice(termSource, 'class TerminalPane {', "registerPaneType('terminal'");
  const sandbox = {
    switchTimings: { forget() {} },
    cancelAnimationFrame() {},
    closeTerminalSearch() {},
    closeTermHints() {},
    termBatch: { drop() {} },
  };
  const Pane = vm.runInNewContext(`${paneClassSrc}\nTerminalPane`, sandbox);

  const makePane = (chatState) => {
    let cancelled = 0;
    const p = Object.create(Pane.prototype);
    Object.assign(p, {
      id: 't-1',
      chat: { ...chatState, cancelRead() { cancelled++; } },
      host: { textContent: '', append() {} },
      newOut: { hidden: true },
      topNote: { hidden: true },
      inputHold: { drop() {} },
      cancelGeometryInput() {},
      cancelCwdObservation() {},
      endPointerDrag() {},
      dropWebgl() {},
      setNewOutput() {},
      setTopNote() {},
    });
    return { p, cancelled: () => cancelled };
  };

  const visibleChat = makePane({ active: true, visible: true });
  visibleChat.p.release();
  assert.equal(visibleChat.p.released, true);
  assert.equal(visibleChat.cancelled(), 0, 'eviction must not kill visible active Chat polling');

  const hiddenChat = makePane({ active: true, visible: false });
  hiddenChat.p.release();
  assert.equal(hiddenChat.cancelled(), 1, 'eviction cancels polling for off-screen Chat');

  const termMode = makePane({ active: false, visible: true });
  termMode.p.release();
  assert.equal(termMode.cancelled(), 1, 'eviction cancels polling when Terminal view is active');
});

test('RC-2: agent-terminals bus handler updates managed panes on alive/awaitingViewer/exitCode changes and notifies AgentChat.onLifecycleChange', () => {
  const termSource = readJS('terminals.js');
  const paneClassSrc = slice(termSource, 'class TerminalPane {', "registerPaneType('terminal'");
  const busHandlerStart = termSource.indexOf("  bus.on('agent-terminals', (list, hostID) => {");
  const busHandlerEnd = termSource.indexOf('  blockMenu = installCommandBlocks({', busHandlerStart);
  assert.ok(busHandlerStart >= 0 && busHandlerEnd > busHandlerStart);
  const busHandlerCode = termSource.slice(busHandlerStart, busHandlerEnd);

  let handler = null;
  let lifecycleChanges = 0;
  let observeCalls = 0;
  const panes = new Map();
  const app = { wsId: 'ws-1', terms: new Map() };
  const sandbox = {
    app, panes, floating: null,
    termCtx: { bound: () => new Map([['t-1', 'root:/repo']]) },
    hostFocused: () => true,
    termKey: (id) => `terminal:${id}`,
    isFloating: () => false,
    visiblePane: () => true,
    unmanagedSignature: (u) => JSON.stringify(u || null),
    remoteSignature: (r) => JSON.stringify(r || null),
    renderTabs() {}, dedupeHeads() {}, applyBroadcast() {}, reconcileBroadcast() {},
    tabOf: () => null,
    bus: {
      on: (ev, fn) => { if (ev === 'agent-terminals') handler = fn; },
      emit() {},
    },
  };
  const Pane = vm.runInNewContext(`${paneClassSrc}\n${busHandlerCode}\nTerminalPane`, sandbox);
  assert.equal(typeof handler, 'function');

  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    kind: 'terminal', id: 't-1', key: 'terminal:t-1', hostID: 'host-1', ws: 'ws-1',
    info: { id: 't-1', ws: 'ws-1', alive: true, awaitingViewer: true, agent: { run: 'run-1', engine: 'codex' } },
    chat: { active: true, onLifecycleChange() { lifecycleChanges++; } },
    inputHold: { drop() {} },
    applySetupSummary() {},
    update() {},
    label: () => 'Codex',
  });
  const origObserve = Pane.prototype.observeTerminal;
  p.observeTerminal = function (t, batch) { observeCalls++; return origObserve.call(this, t, batch); };
  panes.set(p.key, p);

  // Unchanged managed snapshot -> skipped!
  handler([{ id: 't-1', ws: 'ws-1', alive: true, awaitingViewer: true, agent: { run: 'run-1', engine: 'codex' } }], 'host-1');
  assert.equal(observeCalls, 0);
  assert.equal(lifecycleChanges, 0);

  // awaitingViewer clears -> observed & notifies chat!
  handler([{ id: 't-1', ws: 'ws-1', alive: true, awaitingViewer: false, agent: { run: 'run-1', engine: 'codex' } }], 'host-1');
  assert.equal(observeCalls, 1);
  assert.equal(p.info.awaitingViewer, false);
  assert.equal(lifecycleChanges, 1);

  // alive flips false with exitCode -> observed & notifies chat!
  handler([{ id: 't-1', ws: 'ws-1', alive: false, exitCode: 137, agent: { run: 'run-1', engine: 'codex' } }], 'host-1');
  assert.equal(observeCalls, 2);
  assert.equal(p.info.alive, false);
  assert.equal(p.info.exitCode, 137);
  assert.equal(lifecycleChanges, 2);
});

test('RC-2: AgentChat.setActive(true) revives released pane and calls ensureOpen({ refit: false }) on user toggle', async (t) => {
  const f = createChatFixture(t);
  f.ensureOpenCalls.length = 0;

  f.chat.setActive(false, false);
  f.ensureOpenCalls.length = 0;
  f.pane.released = true;
  f.chat.setActive(true, false);
  assert.deepEqual(JSON.parse(JSON.stringify(f.ensureOpenCalls)), [{ refit: false }], 'released pane revives on programmatic setActive(true)');

  f.pane.released = false;
  f.ensureOpenCalls.length = 0;
  f.chat.setActive(true, true);
  assert.deepEqual(JSON.parse(JSON.stringify(f.ensureOpenCalls)), [{ refit: false }], 'user toggle into Chat touches TermPool via ensureOpen');
});

// =============================================================================
// RC-3: Lifecycle banners, composer lock, warning receipts, v.ended queue, resumeRun
// =============================================================================

test('RC-3: omitted lifecycle fields default to live; exited/released/awaitingViewer render banners & lock composer while keeping history readable & searchable', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'codex' });
  await flush();

  // 1. Omitted lifecycle fields => live defaults, banner hidden, composer unlocked.
  assert.equal(f.chat.isDead(), false);
  assert.equal(f.chat.lifecycleBar.hidden, true);
  assert.equal(f.chat.input.disabled, false);

  // 2. awaitingViewer: true => starting banner shown, composer stays enabled so messages can queue.
  f.setPage({
    identity: { run: 'run-1', engine: 'codex', session: 's-1' },
    source: 'src-1',
    items: [],
    start: 0,
    end: 0,
    alive: true,
    awaitingViewer: true,
  });
  await f.chat.load('latest');
  assert.equal(f.chat.isDead(), false);
  assert.equal(f.chat.lifecycleBar.hidden, false);
  assert.equal(f.chat.lifecycleBar.dataset.state, 'starting');
  assert.match(textOf(f.chat.lifecycleBar), /正在等待 Codex 启动就绪/);
  assert.equal(f.chat.input.disabled, false, 'awaitingViewer keeps composer enabled for queueing');

  // 3. Exited normal transcript page with items & exitCode: 137 => history readable & searchable, composer locked, banner offers 重启并续接 + 切到终端.
  f.navReadyCalls.length = 0;
  f.setPage({
    identity: { run: 'run-1', engine: 'codex', session: 's-1' },
    source: 'src-1',
    items: [{ id: 'm1', offset: 0, type: 'message', role: 'assistant', text: 'history remains readable' }],
    start: 0,
    end: 50,
    alive: false,
    exited: true,
    exitCode: 137,
  });
  await f.chat.load('latest');
  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.input.disabled, true, 'dead run locks composer');
  assert.equal(f.chat.sendBtn.disabled, true);
  assert.equal(f.navReadyCalls.at(-1), true, 'history navigation & search remain enabled on dead run');
  assert.match(textOf(f.chat.list), /history remains readable/);
  assert.equal(f.chat.lifecycleBar.hidden, false);
  assert.equal(f.chat.lifecycleBar.dataset.state, 'exited');
  assert.match(textOf(f.chat.lifecycleBar), /CLI 已退出（退出码 137）/);
  const resumeBtn = f.chat.lifecycleBar.querySelector('.chat-lifecycle-resume');
  assert.equal(textOf(resumeBtn), '重启并续接');
  resumeBtn.click();
  assert.equal(f.resumeRunCalls.length, 1);
  assert.equal(f.resumeRunCalls[0].run, 'run-1');
  assert.equal(f.resumeRunCalls[0].fallback.session, 's-1');

  // 4. Exit code 0 is displayed (not skipped as falsy).
  f.setPage({
    identity: { run: 'run-1', engine: 'codex', session: 's-1' },
    source: 'src-1',
    items: [],
    start: 0,
    end: 50,
    alive: false,
    exited: true,
    exitCode: 0,
  });
  await f.chat.load('latest');
  assert.match(textOf(f.chat.lifecycleBar), /退出码 0/);

  // 5. Released waiting page => released banner, composer locked, misleading waiting notice cleared, unboundWritable stays null.
  f.setPage({
    waiting: '原 Agent 已退出并返回终端 shell',
    writable: true, // even if stale flag were ever present, dead overrides it
    engine: 'codex',
    items: [],
    alive: false,
    exited: true,
    released: true,
  });
  await f.chat.load('latest');
  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.unboundWritable, null);
  assert.equal(f.chat.input.disabled, true);
  assert.equal(f.chat.notice.textContent, '', 'dead waiting page does not show misleading waiting notice');
  assert.match(textOf(f.chat.lifecycleBar), /原 Agent 已退出并返回终端 shell；历史记录仍可查看/);

  // Clicking 切到终端 switches to Terminal view.
  f.chat.lifecycleBar.querySelector('.chat-lifecycle-terminal').click();
  assert.equal(f.chat.active, false);
});

test('RC-3: unknown and pasted receipts auto-open with data-warn="true" (without setting it.failed or adding unknown recovery buttons) and surface result.note / queue.hold', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await flush();

  // 1. Unknown outcome with note: surfaces note in notice, auto-opens receipts with data-warn="true", keeps it.failed undefined and buttons ['移除提示'].
  f.setDeliverResult({ ok: true, unknown: true, delivered: false, queued: false, note: '终端写入回执超时' });
  f.chat.input.value = 'first message';
  f.chat.updateComposer();
  await f.chat.send();

  assert.equal(f.chat.notice.textContent, '终端写入回执超时');
  assert.equal(f.chat.pending.length, 1);
  assert.equal(f.chat.pending[0].failed, undefined, 'unknown receipt must never set it.failed');
  assert.equal(f.chat.receipts.open, true, 'unknown receipt auto-opens details');
  assert.equal(f.chat.receipts.dataset.failed, 'false');
  assert.equal(f.chat.receipts.dataset.warn, 'true');
  assert.equal(f.chat.receiptStatus.textContent, deliveryModel.UNKNOWN_DELIVERY_MESSAGE);
  const firstItem = f.chat.receiptList.querySelector('.chat-pending-item');
  assert.equal(firstItem.dataset.warn, 'true');
  assert.match(textOf(firstItem), /终端写入回执超时/);
  const firstBtns = [...firstItem.querySelectorAll('.chat-receipt-actions button')].map((b) => textOf(b));
  assert.deepEqual(firstBtns, ['移除提示'], 'unknown receipt never gains recovery buttons');

  // 2. Pasted outcome (not in liveQueueIds) adds a second warning receipt -> header shows '2 条消息需到终端确认'.
  f.setDeliverResult({ ok: true, pasted: true, delivered: false, queued: false, note: '已粘贴进输入框但未按回车' });
  f.chat.input.value = 'second message';
  f.chat.updateComposer();
  await f.chat.send();

  assert.equal(f.chat.notice.textContent, '已粘贴进输入框但未按回车');
  assert.equal(f.chat.pending[1].failed, undefined, 'pasted receipt must never set it.failed');
  assert.equal(f.chat.receipts.open, true);
  assert.equal(f.chat.receipts.dataset.warn, 'true');
  assert.equal(f.chat.receiptStatus.textContent, '2 条消息需到终端确认');

  // 3. The queue shows its own hold once, without a second composer notice.
  f.setDeliverResult({
    ok: true, delivered: false, queued: true, note: '',
    item: { id: 'q-1', text: 'third' },
    queue: { run: 'run-1', state: 'working', hold: '终端页面或 CLI 启动尚未确认，消息保留', items: [{ id: 'q-1', text: 'third' }], later: [], sent: [] },
  });
  f.chat.input.value = 'third message';
  f.chat.updateComposer();
  await f.chat.send();
  assert.equal(textOf(f.chat.queuePanel.querySelector('.chat-queue-hold')), '终端页面或 CLI 启动尚未确认，消息保留');
  assert.equal(f.chat.notice.textContent, '');
});

test('RC-3: renderQueue on v.ended renders 续接并送达 + 去终端查看 and invokes resumeRun', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await flush();

  f.chat.applyQueueView({
    run: 'run-1',
    state: 'done',
    ended: true,
    hold: 'Agent 的终端已退出，消息保留在队列中',
    items: [{ id: 'q-1', text: 'queued while dead', source: 'chat' }],
    later: [],
    sent: [],
  }, { syncBadge: false });

  assert.equal(f.chat.queuePanel.hidden, false);
  const resumeBtn = f.chat.queuePanel.querySelector('.chat-queue-resume');
  const termBtn = f.chat.queuePanel.querySelector('.chat-queue-terminal');
  assert.ok(resumeBtn, 'v.ended queue renders 续接并送达 button');
  assert.equal(textOf(resumeBtn), '续接并送达');
  assert.ok(termBtn, 'v.ended queue renders 去终端查看 button');
  assert.equal(textOf(termBtn), '去终端查看');

  resumeBtn.click();
  assert.equal(f.resumeRunCalls.length, 1);
  assert.equal(f.resumeRunCalls[0].run, 'run-1');
  assert.equal(f.resumeRunCalls[0].fallback.session, 's-1');
});

test('RC-3: terminals.js resumeRun(run, fallback) synthesizes reopen record when agent was already released to shell', async () => {
  const termSource = readJS('terminals.js');
  const fnMatch = termSource.match(/export function resumeRun\([\s\S]*?\n\}/);
  assert.ok(fnMatch, 'resumeRun must exist in terminals.js');
  const reopened = [];
  const toasts = [];
  const panes = new Map([
    ['terminal:t-1', { kind: 'terminal', ctx: 'root:/repo', info: { id: 't-1', cwdNow: '/repo/demo', agent: null } }],
  ]);
  const resumeRun = vm.runInNewContext(`${fnMatch[0].replace(/^export /, '')}\nresumeRun`, {
    panes,
    termKey: (id) => `terminal:${id}`,
    readClosed: () => [],
    closeRecordOf: () => null,
    reopenClosed: (rec) => { reopened.push(rec); return Promise.resolve(true); },
    toast: (msg) => toasts.push(msg),
  });

  const ok = await resumeRun('run-old', { run: 'run-old', session: 'sess-xyz', engine: 'codex', pane: 't-1' });
  assert.equal(ok, true);
  assert.equal(toasts.length, 0);
  assert.equal(reopened.length, 1);
  assert.equal(reopened[0].kind, 'agent');
  assert.equal(reopened[0].run, 'run-old');
  assert.equal(reopened[0].session, 'sess-xyz');
  assert.equal(reopened[0].engine, 'codex');
  assert.equal(reopened[0].cwd, '/repo/demo');
  assert.equal(reopened[0].context, 'root:/repo');
});

// =============================================================================
// RC-5: Cross-workspace currentCard(), fallback waiting & error cards, queue hold
// =============================================================================

test('RC-5: currentCard() uses pane.card() for cross-workspace FloatingTerminal, ignores bare pane.agent stub, and renders waiting fallback & error cards', async (t) => {
  const foreignCard = {
    run: 'run-1', terminal: 'pane-1', id: 's-1', engine: 'codex',
    state: 'waiting', activity: 'Codex 正在终端请求命令审批',
  };
  const f = createChatFixture(t, { managed: true, engine: 'codex', crossWorkspaceCard: foreignCard });
  await flush();

  // Cross-workspace card resolved via pane.card() even though active-workspace app.agents is empty!
  assert.equal(f.chat.currentCard(), foreignCard);

  // Waiting without card.ask renders fallback card + 发 Esc 取消 + 去终端查看.
  f.chat.renderQuestion();
  const waitCard = f.chat.cards.querySelector('.chat-question[data-kind="waiting-fallback"]');
  assert.ok(waitCard, 'renders fallback waiting card without card.ask');
  assert.match(textOf(waitCard), /Agent 正在终端等待确认/);
  assert.match(textOf(waitCard), /Codex 正在终端请求命令审批/);
  const waitBtns = [...waitCard.querySelectorAll('button')];
  assert.deepEqual(waitBtns.map((b) => textOf(b)), ['发 Esc 取消', '去终端查看']);
  waitBtns[0].click();
  await flush();
  assert.equal(f.cancelDialogCalls.length, 1);

  // State === 'error' renders inline error card with 续跑 + 去终端查看.
  foreignCard.state = 'error';
  foreignCard.error = '上游接口返回 429';
  foreignCard.errorAt = '2026-12-08T10:00:00Z';
  f.chat.renderQuestion();
  const errCard = f.chat.cards.querySelector('.chat-question.chat-error-card[data-kind="error"]');
  assert.ok(errCard, 'renders inline error card');
  assert.match(textOf(errCard), /上一轮出错已停止/);
  assert.match(textOf(errCard), /上游接口返回 429/);
  const errBtns = [...errCard.querySelectorAll('button')];
  assert.deepEqual(errBtns.map((b) => textOf(b)), ['续跑', '去终端查看']);
  errBtns[0].click();
  await flush();
  assert.deepEqual(JSON.parse(JSON.stringify(f.resumeCalls)), [{ run: 'run-1', body: { error: '2026-12-08T10:00:00Z' } }]);
  assert.equal(f.chat.notice.textContent, '已发送续跑请求');
  assert.ok(f.busEvents.includes('agents-changed'));

  // Once dead, error card clears cleanly (exited banner owns recovery).
  f.pane.info.alive = false;
  f.chat.onLifecycleChange();
  assert.equal(f.chat.cards.querySelector('.chat-error-card'), null);

  // Bare pane.card() === pane.agent stub is ignored (returns null).
  f.pane.card = () => f.pane.agent;
  assert.equal(f.chat.currentCard(), null);
});

test('RC-5: renderQueue displays full non-truncated hold text in .chat-queue-hold plus 去终端查看 button', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await flush();

  const longHold = '终端中存在尚未确认的权限弹窗或交互提示，Argo 暂停自动投递以避免误触发，请前往终端确认后再继续';
  f.chat.applyQueueView({
    run: 'run-1',
    state: 'waiting',
    hold: longHold,
    items: [{ id: 'q-1', text: 'follow up', source: 'chat' }],
    later: [],
    sent: [],
  }, { syncBadge: false });

  const holdEl = f.chat.queuePanel.querySelector('.chat-queue-hold');
  assert.ok(holdEl, 'renders dedicated .chat-queue-hold row');
  assert.equal(textOf(holdEl), longHold);
  const termBtn = f.chat.queuePanel.querySelector('.chat-queue-terminal');
  assert.ok(termBtn, 'renders 去终端查看 button when held');
  termBtn.click();
  assert.equal(f.chat.active, false);
});

// =============================================================================
// RC-7: History-mode stale-identity deadlock recovery
// =============================================================================

test('RC-7: history-mode send hitting stale boundary identity invalidates session, resets mode=latest, reloads new session, and exposes 放入当前输入框 without looping', async (t) => {
  const f = createChatFixture(t, { managed: false, engine: 'claude' });
  await flush();

  assert.equal(f.chat.identity.session, 's-1');
  // Simulate user scrolled into history mode while session rotated to s-2 on disk.
  f.chat.mode = 'history';
  f.chat.stuck = false;
  const newIdentity = { engine: 'claude', session: 's-2', pid: 101, start: '100', started: '2026-01-01T00:00:00Z' };
  f.setBoundary(() => ({ identity: newIdentity, end: 200 }));
  f.setPage({ identity: newIdentity, source: 'src-2', items: [], start: 0, end: 200, newer: false });

  f.chat.input.value = 'fix the flaky test';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();

  assert.equal(f.delivered.length, 0, 'mismatch must refuse before calling deliverMessage');
  assert.equal(f.chat.mode, 'latest', 'mode resets from history to latest');
  assert.equal(f.chat.retryIntent, null, 'never sets retryIntent against dead identity');
  assert.equal(f.chat.identity.session, 's-2', 'automatically reloaded and rebound to new session');
  assert.match(f.chat.notice.textContent, /当前会话已切换，消息未发送；已刷新到最新会话/);
  assert.equal(f.chat.receipts.open, true, 'failed receipt auto-opens for one-click recovery');

  const row = f.chat.receiptList.querySelector('.chat-pending-item');
  const btns = [...row.querySelectorAll('.chat-receipt-actions button')];
  assert.deepEqual(btns.map((b) => textOf(b)), ['放入当前输入框', '复制待发内容', '移除提示']);

  // Clicking 放入当前输入框 places unsent text into the new session's composer and sends cleanly!
  btns[0].click();
  assert.equal(f.chat.input.value, 'fix the flaky test');
  assert.equal(f.chat.retryIntent, null);

  await f.chat.send();
  await flush();
  assert.equal(f.delivered.length, 1, 'second send targets the new session cleanly without looping');
  assert.equal(f.delivered[0].target.session, 's-2');
});

test('RC-7: history-mode send hitting 409 session_changed from deliverMessage also resets mode=latest and reloads', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await flush();

  f.chat.mode = 'history';
  f.chat.stuck = false;
  const newIdentity = { run: 'run-1', engine: 'claude', session: 's-2' };
  // Boundary matches s-1 right before rotation, then server rejects deliver with session_changed.
  f.setBoundary(() => ({ identity: { run: 'run-1', engine: 'claude', session: 's-1' }, end: 0 }));
  f.setDeliverResult({ ok: false, notSent: true, code: 'session_changed', error: '会话已切换' });
  f.setPage({ identity: newIdentity, source: 'src-2', items: [], start: 0, end: 100, newer: false });

  f.chat.input.value = 'continue work';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();

  assert.equal(f.chat.mode, 'latest');
  assert.equal(f.chat.retryIntent, null);
  assert.equal(f.chat.identity.session, 's-2');
});

test('RC-7: history-mode send hitting live boundary.waiting invalidates stale identity, resets mode=latest, and reloads', async (t) => {
  const f = createChatFixture(t, { managed: false, engine: 'claude' });
  await flush();

  f.chat.mode = 'history';
  f.chat.stuck = false;
  f.setBoundary(() => ({ waiting: '正在等待原生会话记录', alive: true }));
  f.setPage({ waiting: '正在等待原生会话记录', alive: true, items: [] });

  f.chat.input.value = 'wait recovery test';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();

  assert.equal(f.delivered.length, 0);
  assert.equal(f.chat.mode, 'latest');
  assert.equal(f.chat.retryIntent, null);
  assert.equal(f.chat.identity, null);
  assert.equal(f.chat.waiting, true);
});

test('RC-7 & RC-3: boundary returning released/exited locks composer, shows lifecycle banner, and never sets retryIntent or 放回输入框', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  await flush();

  f.setBoundary(() => ({ waiting: '原 Agent 已退出并返回终端 shell', alive: false, exited: true, released: true }));
  f.chat.input.value = 'hello dead session';
  f.chat.updateComposer();
  await f.chat.send();

  assert.equal(f.delivered.length, 0);
  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.input.disabled, true);
  assert.equal(f.chat.retryIntent, null);
  assert.equal(f.chat.lifecycleBar.hidden, false);
  assert.equal(f.chat.lifecycleBar.dataset.state, 'exited');
  assert.match(f.chat.notice.textContent, /原 Agent 已退出并返回终端 shell，消息未发送/);

  const row = f.chat.receiptList.querySelector('.chat-pending-item');
  const btns = [...row.querySelectorAll('.chat-receipt-actions button')].map((b) => textOf(b));
  assert.deepEqual(btns, ['复制待发内容', '移除提示'], 'dead session receipt never offers broken 放回输入框');
});

test('RC-3: unmanaged CLI PTY exit preserves Chat view via unmanagedExited, updates receipts, and authoritative alive:true clears stale awaitingViewer', async (t) => {
  const f = createChatFixture(t, { managed: false, engine: 'claude', paneInfo: { alive: true, awaitingViewer: true } });
  await flush();

  // Authoritative page { alive: true } (awaitingViewer omitted) clears stale pane.info.awaitingViewer banner immediately.
  f.setPage({
    identity: f.chat.identity,
    source: 'src-1',
    items: [{ id: 'm1', offset: 0, type: 'message', role: 'assistant', text: 'unmanaged history' }],
    start: 0,
    end: 30,
    alive: true,
  });
  await f.chat.load('latest');
  assert.equal(f.chat.lifecycle.awaitingViewer, false, 'authoritative alive:true page clears stale awaitingViewer');
  assert.equal(f.chat.lifecycleBar.hidden, true);

  // Add a recoverable failed receipt before exit (shows 放回输入框 while alive).
  f.setDeliverResult({ ok: false, notSent: true, error: '临时拒绝' });
  f.chat.input.value = 'retryable msg';
  f.chat.updateComposer();
  await f.chat.send();
  let btns = [...f.chat.receiptList.querySelectorAll('.chat-pending-item .chat-receipt-actions button')].map((b) => textOf(b));
  assert.equal(btns[0], '放回输入框');

  // Simulate WS exit on unmanaged CLI: unmanaged moves to unmanagedExited and alive flips false.
  f.pane.info.alive = false;
  f.pane.info.exitCode = 0;
  f.pane.info.unmanagedExited = f.pane.info.unmanaged;
  f.pane.info.unmanaged = undefined;
  f.chat.update();
  assert.equal(f.chat.active, true, 'dead unmanaged CLI keeps Chat active so history stays readable');
  assert.equal(f.chat.toggle.hidden, false);
  f.chat.onLifecycleChange();
  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.input.disabled, true);
  assert.equal(f.chat.lifecycleBar.hidden, false);
  assert.match(textOf(f.chat.lifecycleBar), /CLI 已退出（退出码 0）/);
  btns = [...f.chat.receiptList.querySelectorAll('.chat-pending-item .chat-receipt-actions button')].map((b) => textOf(b));
  assert.deepEqual(btns, ['复制待发内容', '移除提示'], 'transitioning to dead immediately removes 放回输入框 from receipts');
});

test('RC-3: released/dead lifecycle sticks across Terminal->Chat toggle before poll, preserves lastIdentity for resume, and blocks cross-workspace resumeRun', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'codex', paneInfo: { alive: true } });
  await flush();

  // Released waiting page while shell PTY still has pane.info.alive === true.
  f.setPage({
    waiting: '原 Agent 已退出并返回终端 shell',
    items: [],
    alive: false,
    exited: true,
    released: true,
  });
  await f.chat.load('latest');
  assert.equal(f.chat.identity, null);
  assert.equal(f.chat.isDead(), true);

  // Toggle Terminal -> Chat before poll finishes: applyLifecycle(null) must not flash banner away!
  f.chat.setActive(false, false);
  f.chat.setActive(true, false);
  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.lifecycle.released, true);
  assert.equal(f.chat.lifecycleBar.hidden, false);
  assert.equal(f.chat.lifecycleBar.dataset.state, 'exited');

  // Even after applyWaitingPage invalidated identity, resumeOrRestart still knows lastIdentity.session.
  f.cards.clear();
  f.chat.resumeOrRestart();
  assert.equal(f.resumeRunCalls.length, 1);
  assert.equal(f.resumeRunCalls[0].fallback.session, 's-1');

  // Cross-workspace pane must not invoke resumeRun in the active workspace.
  f.pane.ws = 'ws-foreign';
  const ok = f.chat.resumeOrRestart();
  assert.equal(ok, false);
  assert.equal(f.resumeRunCalls.length, 1);
  assert.match(f.chat.notice.textContent, /切到此会话所属的主机和工作区/);
});

test('RC-3 & RC-7: deliverMessage returning code=terminal_exited locks composer, applies exited lifecycle, and never sets retryIntent', async (t) => {
  const f = createChatFixture(t, { managed: false, engine: 'claude' });
  await flush();

  f.setDeliverResult({ ok: false, notSent: true, code: 'terminal_exited', error: '终端已退出，消息未发送' });
  f.chat.input.value = 'raced with exit';
  f.chat.updateComposer();
  await f.chat.send();

  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.input.disabled, true);
  assert.equal(f.chat.retryIntent, null);
  assert.equal(f.chat.lifecycleBar.hidden, false);
  assert.equal(f.chat.lifecycleBar.dataset.state, 'exited');
  const btns = [...f.chat.receiptList.querySelectorAll('.chat-pending-item .chat-receipt-actions button')].map((b) => textOf(b));
  assert.deepEqual(btns, ['复制待发内容', '移除提示']);
});

test('RC-7: history-mode send hitting boundary.waiting then reloading unbound writable Codex exposes 放入当前输入框 immediately', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'codex' });
  await flush();

  f.chat.mode = 'history';
  f.chat.stuck = false;
  f.setBoundary(() => ({ waiting: '正在等待原生会话记录', alive: true }));
  f.setPage({ waiting: '正在等待原生会话记录', writable: true, fresh: true, engine: 'codex', run: 'run-1', alive: true, items: [] });

  f.chat.input.value = 'after codex /new';
  f.chat.updateComposer();
  await f.chat.send();
  await flush();

  assert.equal(f.chat.mode, 'latest');
  assert.ok(f.chat.unboundWritable, 'rebound to unbound writable Codex');
  const btns = [...f.chat.receiptList.querySelectorAll('.chat-pending-item .chat-receipt-actions button')].map((b) => textOf(b));
  assert.deepEqual(btns, ['放入当前输入框', '复制待发内容', '移除提示']);
});

test('RC-5: resumeErroredRun surfaces resumeRefusal reason and waiting-fallback hides when terminal is dead', async (t) => {
  const foreignCard = {
    run: 'run-1', terminal: 'pane-1', id: 's-1', engine: 'claude',
    state: 'error', error: 'rate limit', errorAt: '2026-12-08T10:00:00Z',
  };
  const f = createChatFixture(t, { managed: true, engine: 'claude', crossWorkspaceCard: foreignCard });
  await flush();

  f.setResumeResult({ sent: false, reason: 'duplicate' });
  f.chat.renderQuestion();
  f.chat.cards.querySelector('.chat-error-card button.primary').click();
  await flush();
  assert.equal(f.chat.notice.textContent, '这个错误已经续跑过了');

  foreignCard.state = 'waiting';
  foreignCard.activity = 'waiting in terminal';
  f.chat.renderQuestion();
  assert.ok(f.chat.cards.querySelector('[data-kind="waiting-fallback"]'));

  f.pane.info.alive = false;
  f.chat.onLifecycleChange();
  assert.equal(f.chat.cards.querySelector('[data-kind="waiting-fallback"]'), null, 'dead terminal hides stale waiting fallback card');
});

test('RC-2 & RC-3: TerminalPane.onAgentReleased clears stale awaitingViewer flag immediately', () => {
  const termSource = readJS('terminals.js');
  const paneClassSrc = slice(termSource, 'class TerminalPane {', "registerPaneType('terminal'");
  const sandbox = {
    hostFocused: () => false,
    isFloating: () => false,
    app: { wsId: 'ws-1', terms: new Map() },
    panes: new Map(),
    AgentChat: { clearStoredPreference() {} },
  };
  const Pane = vm.runInNewContext(`${paneClassSrc}\nTerminalPane`, sandbox);
  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    id: 't-1', hostID: 'host-1', ws: 'ws-1', key: 'terminal:t-1',
    info: { id: 't-1', ws: 'ws-1', alive: true, awaitingViewer: true, agent: { run: 'run-1', engine: 'codex' } },
    inputHold: { drop() {} },
    update() {},
  });

  p.onAgentReleased({ pinned: false, title: 'zsh', command: ['/bin/zsh'] });
  assert.equal(p.info.agent, undefined);
  assert.equal(p.info.awaitingViewer, false, 'released shell must not retain stale awaitingViewer');
});

test('RC-3: dead applyWaitingPage preserves already-rendered history items while clearing identity and locking composer', async (t) => {
  const f = createChatFixture(t, { managed: false, engine: 'claude' });
  await flush();

  f.setPage({
    identity: f.chat.identity,
    source: 'src-live',
    items: [{ id: 'm-keep', offset: 0, type: 'message', role: 'assistant', text: 'must stay visible after exit' }],
    start: 0,
    end: 40,
    alive: true,
  });
  await f.chat.load('latest');
  assert.match(textOf(f.chat.list), /must stay visible after exit/);

  // Simulate dead waiting page (e.g. server restarted after unmanaged PTY exited).
  f.setPage({
    waiting: '当前终端或 CLI 已退出',
    items: [],
    alive: false,
    exited: true,
    exitCode: 0,
  });
  await f.chat.load('tail');
  assert.equal(f.chat.isDead(), true);
  assert.equal(f.chat.identity, null);
  assert.equal(f.chat.lastIdentity?.session, 's-1');
  assert.equal(f.chat.input.disabled, true);
  assert.match(textOf(f.chat.list), /must stay visible after exit/, 'dead waiting fallback must not wipe already-rendered history');
  assert.match(textOf(f.chat.lifecycleBar), /CLI 已退出（退出码 0）；历史记录仍可查看/);
});


