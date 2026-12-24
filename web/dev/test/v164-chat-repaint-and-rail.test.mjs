// v1.0.164 regression suite:
// 1. ChatRail WKWebView dirty-rect ghost elimination (fixed 16x2 .bar + GPU scaleX,
//    --rail-dim / --bar-opacity without container opacity group, app.css :not(.chat-rail)
//    isolation, track position:relative + padTop scrubAt, pre-hidden style settle,
//    applyTurns domReady skip, jumping/jumpLock/navIndex guards, preceding-turn assistant selection).
// 2. AgentChat zero-repaint / zero-micro-jump invariants (ChatWindow folded high-water budget
//    & prepend object identity & unchanged tail no-op, projectChat readsByMember ID stability
//    & annotateTurnChanges reference reuse, ghostSuggestion monotonic latestTranscriptEnd across
//    history slides, foldPrompt synchronous pre-anchor measurement + ResizeObserver scroll
//    compensation, settleStreamingTurnMessages block reuse & non-tainted prose fast path,
//    turn-images:turnId stability, above-viewport image settle compensation, source-link-prober
//    aroundMutate & synchronous cached prose upgrade).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as delivery from '../../js/delivery-model.js';
import * as receipts from '../../js/agent-chat-model.js';
import * as ime from '../../js/ime.js';
import * as tools from '../../js/agent-chat-tools-model.js';
import * as quotes from '../../js/agent-chat-quote.js';
import * as railModel from '../../js/agentrail-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { annotateTurnChanges } from '../../js/agent-chat-changes.js';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile, findProsePathCandidates, settledPathScanText } from '../../js/chat-source-links-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { checkFiles, safeForTerminal, mention, hasFiles, isVscodeDrag, vscodePaths } from '../../js/drop-format.js';
import { pastedImages, unsupportedImagesText } from '../../js/clip-model.js';
import { isRemoteDrag, readRemoteDrag } from '../../js/xfer-format.js';
import { isImage, fileURL, extractChatImagePaths, chatImageURL, unwrapPastedContent, stripNativeImagePlaceholders } from '../../js/images-model.js';
import { SELF_HOST } from '../../js/host-client.js';

const readJs = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const readCss = (name) => fs.readFileSync(new URL(`../../css/${name}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const util = readJs('util.js');
const helpers = unmodule(section(util, 'export function h(', '// put(el,'))
  + section(util, 'function listen(', '\nconst OPAQUE')
  + unmodule(section(util, 'export class Emitter', '\nexport const bus'));
const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(setImmediate); };

function makeChatFixture(t, { sessionMode = true, engine = 'claude', statsImpl = null } = {}) {
  const dom = createDOM(), { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    assert.ok(at >= 0);
    this.childNodes.splice(at, 0, node); node.parentNode = this; return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  document.hasFocus = () => true;
  window.localStorage = dom.storage;

  const timers = new Map(), frames = new Map(), observers = new Set();
  const resizeObservers = [];
  let clockID = 0, nowMs = 1_700_000_000_000;

  class Observer {
    constructor(fn) {
      this.fn = fn;
      this.targets = new Set();
      observers.add(this);
      resizeObservers.push(this);
    }
    observe(el) { this.targets.add(el); }
    unobserve(el) { this.targets.delete(el); }
    disconnect() { this.targets.clear(); observers.delete(this); }
  }

  const run = 'run-1';
  const cards = new Map([[run, { run, engine, state: 'done', queued: 0 }]]);
  let pagesByQuery = null;
  let userTurnsResponse = { notModified: false, etag: '"ut-1"', data: { userTurns: [] } };
  let suggestionText = '';
  const apiCalls = { chat: [], suggestion: [], userTurns: [] };

  const api = {
    async terminalChat(id, query = {}) {
      apiCalls.chat.push({ id, query });
      if (typeof pagesByQuery === 'function') return structuredClone(await pagesByQuery(query));
      return { identity: { run, engine, session: 'sess-1' }, source: 'src-1', items: [], start: 0, end: 100, newer: false };
    },
    async terminalUserTurns(id, query = {}, opts = {}) {
      apiCalls.userTurns.push({ id, query, etag: opts.conditional?.etag });
      return typeof userTurnsResponse === 'function' ? userTurnsResponse(id, query, opts) : structuredClone(userTurnsResponse);
    },
    async terminalSuggestion(id, _signal, opts) {
      apiCalls.suggestion.push({ id, opts });
      return { suggestion: suggestionText };
    },
    async agentApprovals() { return { items: [] }; },
    async queue() { return { run, state: 'done', items: [], later: [], sent: [], sentOffsets: {} }; },
    ...(statsImpl ? { stats: statsImpl } : {}),
  };

  let computedLineHeight = null;
  const context = vm.createContext({
    ...dom, ...delivery, ...receipts, ...ime, ...tools, ...quotes, ...railModel,
    checkFiles, safeForTerminal, mention, hasFiles, isVscodeDrag, vscodePaths,
    pastedImages, unsupportedImagesText, isRemoteDrag, readRemoteDrag,
    isImage, fileURL, extractChatImagePaths, chatImageURL, unwrapPastedContent, stripNativeImagePlaceholders,
    ChatWindow, parseMarkdown, chatSourceFile, findProsePathCandidates, settledPathScanText,
    messageQuote, MAX_CODE_CONTEXTS,
    console, AbortController, FormData, TextEncoder, Map, URL, Date: { now: () => nowMs },
    IntersectionObserver: Observer, ResizeObserver: Observer,
    getComputedStyle: (el) => (computedLineHeight ? { visibility: 'visible', lineHeight: computedLineHeight(el) } : { visibility: 'visible' }),
    activeHostID: () => SELF_HOST, visiblePane: () => true, apiFor: () => api,
    approvalSnapshotVersion: () => 0,
    app: {
      wsId: 'workspace',
      home: '/home/tester',
      settings: { workspaceMode: sessionMode ? 'session' : 'terminal', chatContinuous: true },
      agents: { bound: () => cards },
    },
    isMac: false, asset: (v) => v,
    newAttemptID: () => `att-${++clockID}`, LINK_WAIT_MS: 0,
    setTimeout: (fn) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    requestAnimationFrame: (fn) => { const id = ++clockID; frames.set(id, fn); return id; },
    cancelAnimationFrame: (id) => frames.delete(id),
    probeLocalPaths: statsImpl ? async (files) => statsImpl(files) : undefined,
    openLocalPath() {}, openExternal() {}, copyText() {}, toast() {}, viewImage: async () => {},
  });

  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = () => h('span');`, context);
  vm.runInContext(unmodule(readJs('source-link-prober.js')), context);
  vm.runInContext(unmodule(readJs('session-markdown.js')), context);
  vm.runInContext(unmodule(readJs('agent-chat-tools.js')), context);
  vm.runInContext(unmodule(readJs('agent-chat-navigation.js')), context);
  vm.runInContext(unmodule(readJs('agent-chat-rail.js')), context);
  vm.runInContext(`${unmodule(readJs('agent-chat.js'))}\nglobalThis.AgentChat = AgentChat;globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(async () => ({ ok: true, delivered: true }), { openQueue() {}, setQueued() {} });

  const pane = {
    hostID: SELF_HOST, ws: 'workspace', id: 'term-1', key: 'terminal:term-1', ctx: 'root:/repo',
    agent: { run, engine },
    info: { cwd: '/repo', cwdNow: '/repo' },
    el: context.h('section'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() {}, flushOutbox() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);

  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;
  chat.approvalsLoaded = true;
  chat.resizeInput = () => {};
  chat.schedulePoll = () => {};

  t.after(() => {
    if (!chat.disposed) chat.dispose();
    assert.equal(timers.size, 0, 'all timers cleaned up on dispose');
    assert.equal(frames.size, 0, 'all rAFs cleaned up on dispose');
    assert.equal(observers.size, 0, 'all observers disconnected on dispose');
    assert.equal([...document.listeners.values(), ...window.listeners.values()].flat().length, 0, 'all document/window listeners removed on dispose');
  });

  return {
    ...dom, context, chat, pane, api, apiCalls, cards, timers, frames, resizeObservers,
    runAllTimers: async () => {
      for (const [id, fn] of [...timers.entries()]) {
        timers.delete(id);
        fn();
      }
      await flush();
    },
    setPages: (fn) => { pagesByQuery = fn; },
    setUserTurns: (r) => { userTurnsResponse = r; },
    setSuggestion: (s) => { suggestionText = s; },
    setComputedLineHeight: (fn) => { computedLineHeight = fn; },
  };
}

test('ChatRail CSS & DOM invariants: fixed 16x2 bar with GPU scaleX, no container opacity group, app.css :not(.chat-rail) isolation, pre-hidden style write, and domReady skip', async (t) => {
  const appCss = readCss('app.css');
  const chatCss = readCss('agent-chat.css');

  // 1. app.css .agent-rail rules are scoped to .agent-rail:not(.chat-rail)
  assert.doesNotMatch(appCss, /^\.agent-rail\s*\{/m, 'app.css base .agent-rail must exclude .chat-rail');
  assert.doesNotMatch(appCss, /^\.agent-rail\s+\.agent-rail-tick/m, 'app.css tick/bar hover rules must exclude .chat-rail');
  assert.match(appCss, /\.agent-rail:not\(\.chat-rail\)\s+\.agent-rail-tick:hover\s+\.bar/);

  // 2. agent-chat.css eliminates container opacity: .68 / .58 and width/height bar transitions
  assert.match(chatCss, /\.chat-stage > \.agent-rail\.chat-rail:not\(:hover\):not\(:focus-within\)\s*\{\s*--rail-dim:\s*\.68;\s*\}/);
  assert.match(chatCss, /\[data-workspace-mode="session"\]\s+\.chat-stage > \.agent-rail\.chat-rail:not\(:hover\):not\(:focus-within\)\s*\{\s*--rail-dim:\s*\.58;\s*\}/);
  assert.doesNotMatch(chatCss, /\.chat-rail-track[^{]*\{\s*[^}]*\bopacity\s*:/, '.chat-rail-track must never set container opacity');
  assert.doesNotMatch(chatCss, /\.agent-rail\.chat-rail(?::[^{]*)?\s*\{\s*[^}]*\bopacity\s*:/, '.chat-rail must never set container opacity');
  assert.match(chatCss, /\.chat-stage > \.agent-rail\.chat-rail \.chat-rail-track\s*\{[^}]*position:\s*relative;/);
  const barRule = chatCss.match(/\.chat-stage > \.agent-rail\.chat-rail \.agent-rail-tick \.bar\s*\{([^}]*)\}/);
  assert.ok(barRule, '.bar rule exists in agent-chat.css');
  assert.match(barRule[1], /width:\s*16px/);
  assert.match(barRule[1], /height:\s*2px/);
  assert.match(barRule[1], /opacity:\s*calc\(var\(--bar-opacity,\s*\.45\)\s*\*\s*var\(--rail-dim,\s*1\)\)/);
  assert.doesNotMatch(barRule[1], /transition:[^;]*\bwidth\b/, '.bar must not transition layout width');
  assert.doesNotMatch(barRule[1], /transition:[^;]*\bheight\b/, '.bar must not transition layout height');

  // 3. Runtime: updateMarkStyles sets transform scaleX & --bar-opacity (never style.width/height),
  //    and applyTurns skips redundant renderTicks when domReady is true.
  const f = makeChatFixture(t);
  const turns = [
    { id: 'u0:0', nativeId: 'u0', offset: 0, text: 'First question', answer: 'First answer' },
    { id: 'u1:0', nativeId: 'u1', offset: 100, text: 'Second question', answer: 'Second answer' },
    { id: 'u2:0', nativeId: 'u2', offset: 200, text: 'Third question', answer: 'Third answer' },
  ];
  f.setUserTurns({ notModified: false, etag: '"ut-a"', data: { userTurns: turns } });
  f.setPages(() => ({
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
    items: turns.map((u) => ({ id: u.id, offset: u.offset, type: 'message', role: 'user', text: u.text })),
    start: 0,
    end: 300,
    newer: false,
  }));
  await f.chat.load('latest');
  await flush();

  const rail = f.chat.rail;
  rail.setCurrentIndex(2);
  const bars = [...rail.track.querySelectorAll('.agent-rail-tick .bar')];
  assert.equal(bars.length, 3);
  assert.equal(bars[2].style.width, undefined, 'bar layout width is never mutated inline');
  assert.equal(bars[2].style.height, undefined, 'bar layout height is never mutated inline');
  assert.equal(bars[2].style.transform, 'scaleX(1)');
  assert.equal(bars[0].style.transform, 'scaleX(0.4375)');
  assert.equal(bars[2]._barOpacity, '1');
  assert.equal(bars[0]._barOpacity, '0.45');

  const revBefore = rail._ticksRev;
  rail.applyTurns(rail.turns.map((x) => ({ ...x })), true);
  assert.equal(rail._ticksRev, revBefore, 'applyTurns skips redundant renderTicks when turns and DOM match');
});

test('ChatRail scroll & scrub geometry: padTop-aware scrubAt, preceding-turn assistant selection, and jumping/jumpLock/navIndex guards', async (t) => {
  const f = makeChatFixture(t);
  const turns = Array.from({ length: 5 }, (_, i) => ({
    id: `u${i}:0`, nativeId: `u${i}`, offset: i * 100, text: `Turn ${i}`, answer: `Reply ${i}`,
  }));
  f.setUserTurns({ notModified: false, etag: '"ut-b"', data: { userTurns: turns } });
  // Window starts mid-session with turn 2's assistant section BEFORE turn 3's user bubble!
  f.setPages(() => ({
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
    items: [
      { id: 'a2:0', offset: 250, type: 'message', role: 'assistant', text: 'Long answer from turn 2' },
      { id: 'u3:0', offset: 300, type: 'message', role: 'user', text: 'Turn 3' },
      { id: 'a3:0', offset: 350, type: 'message', role: 'assistant', text: 'Answer 3' },
    ],
    start: 250,
    end: 400,
    newer: true,
  }));
  await f.chat.load('latest');
  await flush();

  const rail = f.chat.rail;
  f.chat.scroller.getBoundingClientRect = () => ({ top: 0, bottom: 500, height: 500 });
  const u3Node = [...f.chat.list.children].find((el) => el.dataset?.role === 'user');
  assert.ok(u3Node && f.chat.list.children[0] !== u3Node, 'assistant turn 2 precedes user turn 3');
  // u3Node is at y = 220 (> threshold 48), so viewport top is reading turn 2's assistant reply!
  u3Node.getBoundingClientRect = () => ({ top: 220, bottom: 280, height: 60 });
  rail.updateCurrentFromScroll();
  assert.equal(rail.currentIndex, 2, 'selects preceding turn (idx - 1) when viewing its assistant content above userNodes[0]');

  // Guard checks: jumping / jumpLock / navIndex prevent snap-back during onItemsChanged
  rail.navIndex = 4;
  rail.onItemsChanged('before');
  assert.equal(rail.currentIndex, 4, 'navIndex holds current tick steady across history window updates');
  rail.navIndex = null;
  rail.jumpLock = true;
  rail.setCurrentIndex(1);
  rail.onItemsChanged('tail');
  assert.equal(rail.currentIndex, 1, 'jumpLock prevents updateCurrentFromScroll from snapping currentIndex');
  rail.jumpLock = false;

  // scrubAt subtracts 4px top padding when firstTick.offsetTop === 4
  rail.track.getBoundingClientRect = () => ({ top: 100, bottom: 153, left: 10, right: 46, width: 36, height: 53 });
  const tickEls = [...rail.track.children];
  tickEls.forEach((el, idx) => {
    Object.defineProperty(el, 'offsetHeight', { value: 9, configurable: true });
    Object.defineProperty(el, 'offsetTop', { value: 4 + idx * 9, configurable: true });
  });
  // clientY = 112 -> localY = 12 -> localY - padTop(4) = 8 -> floor(8 / 9) = tick 0 (without padTop fix, floor(12 / 9) = 1!)
  rail.scrubAt(112);
  assert.equal(rail.activeIndex, 0, 'scrubAt subtracts 4px track padding so bottom of tick 0 does not hit tick 1');
  rail.close();

  // Leading .chat-event row (not an assistant .chat-turn) does NOT decrement idx to 2!
  f.setPages(() => ({
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
    items: [
      { id: 'ev:1', offset: 290, type: 'event', name: 'compact', text: 'Compacted' },
      { id: 'u3:0', offset: 300, type: 'message', role: 'user', text: 'Turn 3' },
      { id: 'a3:0', offset: 350, type: 'message', role: 'assistant', text: 'Answer 3' },
    ],
    start: 290,
    end: 400,
    newer: true,
  }));
  await f.chat.load('latest');
  await flush();
  const u3AfterEvent = [...f.chat.list.children].find((el) => el.dataset?.role === 'user');
  u3AfterEvent.getBoundingClientRect = () => ({ top: 220, bottom: 280, height: 60 });
  rail.updateCurrentFromScroll();
  assert.equal(rail.currentIndex, 3, 'leading .chat-event without preceding .chat-turn selects userNodes[0] turn 3');
});

test('ChatWindow & projectChat: folded high-water budget avoids premature bottom eviction, preserves row & changes object identity, and skips unchanged tail merges', () => {
  const w = new ChatWindow();
  const newerPage = {
    start: 1000,
    end: 2000,
    newer: false,
    items: Array.from({ length: 180 }, (_, i) => ({
      id: `n:${i}`,
      offset: 1000 + i * 5,
      type: 'message',
      role: i % 2 === 0 ? 'user' : 'assistant',
      text: `msg ${i}`,
    })),
  };
  assert.equal(w.read(newerPage, 'latest', true, { foldedProcess: true }), true);
  const origLast = w.items.at(-1);

  // Unchanged overlapping tail poll returns false (zero showWindow churn)
  assert.equal(w.read({
    start: 1995,
    end: 2000,
    newer: false,
    items: [{ ...origLast }],
  }, 'tail', true, { foldedProcess: true }), false, 'unchanged overlapping tail row returns applied=false');
  assert.equal(w.items.at(-1), origLast);

  // Prepend 180 older messages (total 360 messages = 1080 cost > 900 default budget, <= 1800 FOLDED_BUDGET):
  // With foldedProcess: true, newer===false is preserved (no bottom eviction -> stays in mode==='latest'!)
  // and origLast keeps exact object identity!
  const olderPage = {
    start: 0,
    end: 1000,
    newer: true,
    items: Array.from({ length: 180 }, (_, i) => ({
      id: `o:${i}`,
      offset: i * 5,
      type: 'message',
      role: i % 2 === 0 ? 'user' : 'assistant',
      text: `old ${i}`,
    })),
  };
  w.read(olderPage, 'before', true, { foldedProcess: true });
  assert.equal(w.later, false, 'foldedProcess high-water budget keeps bottom mounted without flipping to history mode');
  assert.equal(w.items.at(-1), origLast, 'prepend preserves existing row object reference');

  // projectChat preserves reads group ID across cross-turn prepend and reuses unchanged group.changes reference
  const r2 = { id: 't-r2', call: 'c-r2', type: 'tool', name: 'Read', text: '{"file_path":"/repo/b.js"}', cwd: '/repo', offset: 20 };
  const res2 = { id: 'res-r2', call: 'c-r2', type: 'result', text: 'ok', offset: 21 };
  const r3 = { id: 't-r3', call: 'c-r3', type: 'tool', name: 'Read', text: '{"file_path":"/repo/c.js"}', cwd: '/repo', offset: 22 };
  const res3 = { id: 'res-r3', call: 'c-r3', type: 'result', text: 'ok', offset: 23 };
  const ed = { id: 't-ed', call: 'c-ed', type: 'tool', name: 'Edit', text: '{"file_path":"/repo/c.js"}', diff: '@@ -1 +1 @@\n-old\n+new\n', cwd: '/repo', offset: 30 };
  const resEd = { id: 'res-ed', call: 'c-ed', type: 'result', text: 'updated', offset: 31 };

  const p1 = tools.projectChat([r2, res2, r3, res3, ed, resEd], null, { older: true, later: false });
  const readsId1 = p1.groups[0].children[0].id;
  const changes1 = p1.groups[0].changes;
  assert.equal(readsId1, 'reads:t-r2');
  assert.ok(changes1);

  // Prepend r1 before r2 (older stays true so edge partial flag matches, testing pure prepend stability):
  const r1 = { id: 't-r1', call: 'c-r1', type: 'tool', name: 'Read', text: '{"file_path":"/repo/a.js"}', cwd: '/repo', offset: 10 };
  const res1 = { id: 'res-r1', call: 'c-r1', type: 'result', text: 'ok', offset: 11 };
  const p2 = tools.projectChat([r1, res1, r2, res2, r3, res3, ed, resEd], p1, { older: true, later: false });
  assert.equal(p2.groups[0].children[0].id, readsId1, 'reads group ID stays stable when prepending earlier read tool');
  assert.equal(p2.groups[0].changes, changes1, 'annotateTurnChanges reuses exact changes reference when edit tools are unchanged');

  // Splitting a previously prepended reads group produces distinct unique IDs (never duplicate sibling IDs)
  const r0 = { id: 't-r0', call: 'c-r0', type: 'tool', name: 'Read', text: '{"file_path":"/repo/0.js"}', cwd: '/repo', offset: 5 };
  const res0 = { id: 'res-r0', call: 'c-r0', type: 'result', text: 'ok', offset: 6 };
  const cmdMid = { id: 't-cmd', call: 'c-cmd', type: 'tool', name: 'Bash', text: '{"command":"npm test"}', cwd: '/repo', offset: 15 };
  const resMid = { id: 'res-cmd', call: 'c-cmd', type: 'result', text: 'ok', offset: 16 };
  const pSplit = tools.projectChat([r0, res0, r1, res1, cmdMid, resMid, r2, res2, r3, res3, ed, resEd], p2, { older: true, later: false });
  const splitReadIds = pSplit.groups[0].children.filter((c) => c.kind === 'reads').map((c) => c.id);
  assert.equal(splitReadIds.length, 2);
  assert.notEqual(splitReadIds[0], splitReadIds[1], 'split reads groups receive distinct unique IDs');
  assert.equal(splitReadIds[1], 'reads:t-r2', 'second half keeps its natural reads:t-r2 ID');

  // Standalone annotateTurnChanges backward-compatibility check (no 3rd arg)
  const standaloneGroups = [{ id: 'turn:1', kind: 'assistant', children: p2.groups[0].children }];
  const cache = annotateTurnChanges(standaloneGroups, { older: false, later: false });
  assert.ok(cache instanceof Map && standaloneGroups[0].changes?.files?.length === 1);
});

test('AgentChat ghostSuggestion stays mounted without clearing or re-probing across load("before") / load("after") history slides', async (t) => {
  const f = makeChatFixture(t);
  f.setSuggestion('先在灰度环境跑一轮回归验证');

  const olderItems = [
    { id: 'u0:0', offset: 0, type: 'message', role: 'user', text: 'Old prompt' },
    { id: 'a0:0', offset: 40, type: 'message', role: 'assistant', text: 'Old reply' },
  ];
  const latestItems = [
    { id: 'u1:0', offset: 100, type: 'message', role: 'user', text: 'Latest prompt' },
    { id: 'a1:0', offset: 150, type: 'message', role: 'assistant', text: 'Latest reply' },
  ];
  f.setPages((q) => {
    if ('before' in q) {
      return {
        identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
        source: 'src-1',
        items: olderItems,
        start: 0,
        end: 100,
        newer: true,
      };
    }
    return {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      items: latestItems,
      start: 100,
      end: 220,
      newer: false,
    };
  });

  await f.chat.load('latest');
  await f.runAllTimers();
  assert.equal(f.chat.ghostSuggestion, '先在灰度环境跑一轮回归验证');
  assert.equal(f.chat.ghostOverlay.hidden, false);
  assert.equal(f.apiCalls.suggestion.length, 1);
  const stintAtLatest = f.chat.computeGhostStintKey();

  // Scroll up to older page (this.end moves from 220 -> 220 or 100 if evicted):
  // Even if windowPage.end shrinks on eviction, latestTranscriptEnd stays 220!
  f.chat.continuousHistory; // session mode
  await f.chat.load('before');
  // Also simulate far history jump where windowPage.end < 220:
  f.chat.end = 100;
  f.chat.syncGhostSuggestionProbe();
  f.chat.syncGhostOverlay();

  assert.equal(f.chat.latestTranscriptEnd, 220, 'latestTranscriptEnd stays monotonic across history pagination');
  assert.equal(f.chat.computeGhostStintKey(), stintAtLatest, 'ghost stintKey does not change when browsing older windows');
  assert.equal(f.chat.ghostSuggestion, '先在灰度环境跑一轮回归验证', 'ghost suggestion is never wiped on scroll-up');
  assert.equal(f.chat.ghostOverlay.hidden, false, 'ghost overlay does not flash hidden on scroll-up');
  assert.equal(f.apiCalls.suggestion.length, 1, 'no redundant terminalSuggestion probe on scroll-up');
});

test('AgentChat streaming settle, foldPrompt pre-anchor sync + ResizeObserver compensation, turn-images:turnId, and above-viewport image settle', async (t) => {
  let statsCalls = 0;
  const f = makeChatFixture(t, {
    statsImpl: async (files) => {
      statsCalls++;
      return files.map((file) => ({ matchedPath: file.path || '/repo/web/js/agent-chat.js' }));
    },
  });

  // 1. Streaming assistant message with normal English prose does NOT set _mdStreamingDirty
  //    and does NOT replaceChildren when turn finishes!
  f.cards.get('run-1').state = 'working';
  const longPrompt = '这是一段超过一百六十个字符但实际排版不到十二行的用户提问内容：'.repeat(7);
  f.setComputedLineHeight(() => '22px');
  Object.defineProperty(f.chat.scroller, 'isConnected', { value: true, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { value: 600, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientWidth', { value: 900, configurable: true });
  Object.defineProperty(f.chat.scroller, 'scrollHeight', { value: 1800, configurable: true, writable: true });
  Object.defineProperty(f.chat.el, 'clientWidth', { value: 960, configurable: true });
  f.chat.scroller.getBoundingClientRect = () => ({ top: 0, bottom: 600, height: 600, width: 900 });

  f.setPages(() => ({
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
    items: [
      { id: 'u1:0', offset: 10, type: 'message', role: 'user', text: longPrompt },
      { id: 't-img', call: 'c-img', offset: 20, type: 'tool', name: 'Read', text: '{"file_path":"/repo/diagram.png"}', cwd: '/repo' },
      { id: 'r-img', call: 'c-img', offset: 21, type: 'result', text: 'image read', images: [{ mediaType: 'image/png', path: '/repo/diagram.png' }] },
      { id: 'a1:0', offset: 30, type: 'message', role: 'assistant', text: 'First paragraph settled.\n\nSecond paragraph complete.', cwd: '/repo' },
    ],
    start: 10,
    end: 100,
    newer: false,
  }));

  await f.chat.load('latest');
  await flush();

  // Check foldPrompt initial state: button starts hidden=true (zero flash before measurement!)
  const moreBtn = f.chat.list.querySelector('.chat-prompt-more');
  assert.ok(moreBtn, 'foldPrompt created .chat-prompt-more');
  assert.equal(moreBtn.hidden, true, '.chat-prompt-more starts hidden by default instead of flashing visible');

  // Check turn-images uses stabilized turnId (stripped of 'turn:' prefix) rather than raw children[0].id,
  // and keeps the exact same DOM node across prepends when an earlier tool joins the turn!
  const turnSection = f.chat.list.querySelector('.chat-turn');
  const turnImgStrip = turnSection.querySelector('.chat-turn-images');
  assert.ok(turnImgStrip, '.chat-turn-images rendered');
  const expectedTurnImgKey = turnSection.dataset.id.replace(/^turn:/, '');
  assert.equal(turnImgStrip.dataset.id, `turn-images:${expectedTurnImgKey}`, 'turn-images row uses stabilized turn key');

  // Prepend an earlier tool row into the same turn and verify .chat-turn-images DOM node is preserved!
  f.setPages((q) => {
    if ('before' in q) {
      return {
        identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
        source: 'src-1',
        items: [
          { id: 'u1:0', offset: 10, type: 'message', role: 'user', text: longPrompt },
          { id: 't-pre', call: 'c-pre', offset: 15, type: 'tool', name: 'Read', text: '{"file_path":"/repo/README.md"}', cwd: '/repo' },
          { id: 'r-pre', call: 'c-pre', offset: 16, type: 'result', text: 'readme' },
        ],
        start: 0,
        end: 20,
        newer: true,
      };
    }
    return {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      items: [],
      start: 10,
      end: 100,
      newer: false,
    };
  });
  f.chat.windowPage.start = 15;
  await f.chat.load('before');
  assert.equal(turnSection.querySelector('.chat-turn-images'), turnImgStrip, 'prepend preserves exact .chat-turn-images DOM node');

  // Check streaming assistant message without held-back path has _mdStreamingDirty === false
  const msgNode = turnSection.querySelector('.chat-message[data-role="assistant"]');
  assert.equal(msgNode._mdStreaming, true);
  assert.equal(msgNode._mdStreamingDirty, false, 'ordinary English prose at end of streaming message does not taint _mdStreamingDirty');
  const firstParaBefore = msgNode._msgBody.childNodes[0];
  const secondParaBefore = msgNode._msgBody.childNodes[1];

  // Finish turn -> settleStreamingTurnMessages runs -> zero DOM replacement!
  f.cards.get('run-1').state = 'done';
  f.chat.renderedProjection = null;
  f.chat.renderItems(false);
  assert.equal(msgNode._msgBody.childNodes[0], firstParaBefore, 'first paragraph DOM node preserved across streaming settle');
  assert.equal(msgNode._msgBody.childNodes[1], secondParaBefore, 'second paragraph DOM node preserved across streaming settle');

  // 2. Streaming assistant message WITH a held-back trailing path candidate taints ONLY the trailing block
  //    and reuses leading blocks on settle!
  f.cards.get('run-1').state = 'working';
  f.setPages(() => ({
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
    items: [
      { id: 'u1:0', offset: 10, type: 'message', role: 'user', text: longPrompt },
      { id: 'a1:0', offset: 30, type: 'message', role: 'assistant', text: 'First paragraph settled.\n\nSee web/js/agent-chat.js', cwd: '/repo' },
    ],
    start: 10,
    end: 120,
    newer: false,
  }));
  await f.chat.load('latest');
  const leadBlockDuringStream = msgNode._msgBody.childNodes[0];
  assert.equal(msgNode._mdStreamingDirty, true, 'trailing prose path candidate sets _mdStreamingDirty');

  f.cards.get('run-1').state = 'done';
  f.chat.renderedProjection = null;
  f.chat.renderItems(false);
  assert.equal(msgNode._mdStreamingDirty, false);
  assert.equal(msgNode._msgBody.childNodes[0], leadBlockDuringStream, 'leading block DOM node reused even when trailing block settles prose path');

  // 3. Above-viewport scheduleImageSettle compensates scrollTop when !stuck, while ignoring .chat-list container target
  f.chat.stuck = false;
  f.chat.mode = 'history';
  f.chat.scroller.scrollTop = 500;
  f.chat.scroller.scrollHeight = 1800;
  f.chat.recordScrollGeom();
  f.chat.scroller.scrollHeight = 1900;
  f.chat.scheduleImageSettle(f.chat.list);
  assert.equal(f.chat.scroller.scrollTop, 500, 'container .chat-list settle target never shifts scrollTop');
  const fakeAboveImg = f.document.createElement('button');
  f.chat.list.prepend(fakeAboveImg);
  Object.defineProperty(fakeAboveImg, 'isConnected', { value: true, configurable: true });
  fakeAboveImg.getBoundingClientRect = () => ({ top: -220, bottom: -20, width: 300, height: 200 });
  f.chat.scroller.scrollHeight = 2080; // +180px decoded above viewport
  f.chat.scheduleImageSettle(fakeAboveImg);
  assert.equal(f.chat.scroller.scrollTop, 680, 'above-viewport image expansion compensates scrollTop by exact +180px delta');
  fakeAboveImg.remove();
  void statsCalls;
});
