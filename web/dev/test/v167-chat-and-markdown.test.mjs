// v1.0.167 Chat & Markdown fixes:
// 1. Streaming table tail rollback no longer lets Step 2 corrupt the last
//    completed table row with an unclosed inline marker.
// 2. Keyboard ArrowUp/Down/Home/End navigation works on standalone
//    <details class="chat-process"> summaries.
// 3. chat-math keeps still-connected pending formulas across a failed KaTeX
//    load so a later retry hydrates them; chat-mermaid skips repeated full
//    sanitizer passes for module-trusted cached SVG strings.
// 4. Shared approval cache avoids duplicate GET /api/agent-approvals; history
//    mode stops idle poll self-renewal and keeps pendingIdentityCheck across
//    pagination; pending draft refs, renderModel key, comment flash fallback,
//    and table/code-head CSS hardening.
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
import * as panehead from '../../js/panehead-model.js';
import { resolveEffortBadge } from '../../js/chat-composer-status-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { parseMarkdown, repairStreamingTail } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { messageQuote, messageComment, formatChatPayload, MAX_INLINE_COMMENTS } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { pageEvents } from './events-harness.mjs';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const readCSS = (name) => fs.readFileSync(new URL(`../../css/${name}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const settle = async (n = 12) => {
  for (let i = 0; i < n; i++) await Promise.resolve();
  await new Promise((r) => setImmediate(r));
};

function makeH(dom) {
  const parse = (sel) => {
    const m = /^([a-zA-Z][\w-]*)?((?:[.#][^.#]+)*)$/.exec(String(sel || ''));
    const tag = m?.[1] || 'div';
    const classes = [], ids = [];
    for (const part of (m?.[2] || '').match(/[.#][^.#]+/g) || []) {
      if (part[0] === '.') classes.push(part.slice(1));
      else ids.push(part.slice(1));
    }
    return { tag, classes, ids };
  };
  return function h(sel, attrs, ...kids) {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof dom.Node) {
      kids.unshift(attrs);
      attrs = {};
    }
    const { tag, classes, ids } = parse(sel);
    const el = dom.document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    if (ids.length) el.id = ids[0];
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === undefined || v === null) continue;
      if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k === 'class') el.className = [el.className, v].filter(Boolean).join(' ');
      else if (k === 'hidden') el.hidden = !!v;
      else if (k === 'type') el.setAttribute('type', String(v));
      else if (k.startsWith('on') && typeof v === 'function') el[k] = v;
      else if (k === 'style' && typeof v === 'object') Object.assign(el.style, v);
      else el.setAttribute(k, String(v));
    }
    for (const child of kids) {
      if (child === null || child === undefined || child === false) continue;
      el.append(child);
    }
    return el;
  };
}

function synthetic(context, values) {
  return new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context });
}

// ---------------------------------------------------------------------------
// 1. Streaming table rollback vs Step 2 inline repair
// ---------------------------------------------------------------------------

test('repairStreamingTail truncates an incomplete trailing table row without closing emphasis on the previous completed row', () => {
  const input = '| A | B |\n| --- | --- |\n| a*b | c |\n| x';
  const repaired = repairStreamingTail(input);
  assert.equal(repaired.mutated, true);
  assert.equal(repaired.text, '| A | B |\n| --- | --- |\n| a*b | c |');
  assert.equal(repaired.text.endsWith('|*'), false, 'completed table row must not gain a stray closing asterisk');
  assert.equal(repaired.firstMutatedLine, 0);

  const divider = repairStreamingTail('| A | B |\n| --- | --- |\n| a*b | c |\n| ---');
  assert.equal(divider.text, '| A | B |\n| --- | --- |\n| a*b | c |');

  // Non-table streaming tails still repair unclosed inline emphasis.
  assert.equal(repairStreamingTail('**bold').text, '**bold**');
  assert.equal(repairStreamingTail('hello *wor').text, 'hello *wor*');

  // A prose line containing a pipe that was mistaken for a table header still
  // converges its unclosed emphasis (the global skip used to drop this).
  assert.equal(repairStreamingTail('see **bold | text\n---').text, 'see **bold | text**');
  assert.equal(repairStreamingTail('see **bold | text\n| ---').text, 'see **bold | text**');
  const proseBlocks = parseMarkdown('see **bold | text\n---', { streaming: true });
  assert.equal(proseBlocks.length, 1);
  assert.equal(proseBlocks[0].type, 'para');
  assert.equal(proseBlocks[0].inline.some((node) => node.type === 'strong'), true);

  // A real pipe-delimited table row without leading/trailing pipes is protected
  // by its preceding divider row.
  const bare = repairStreamingTail('A | B\n--- | ---\na*b | c\n| x');
  assert.equal(bare.text, 'A | B\n--- | ---\na*b | c');
  assert.equal(bare.text.endsWith('|*'), false);

  // The parsed streaming table keeps the completed row intact.
  const blocks = parseMarkdown(input, { streaming: true });
  const table = blocks.find((b) => b.type === 'table');
  assert.ok(table);
  assert.equal(table.rows.length, 1);
  assert.equal(JSON.stringify(table.rows[0]).includes('a*b*'), false);
});

// ---------------------------------------------------------------------------
// 2. AgentChat fixture (real constructor/methods in a DOM fixture)
// ---------------------------------------------------------------------------

function createChatFixture(t, { engine = 'claude', reducedMotion = false, getCachedApprovalItems = null, approvalSnapshotVersion = null } = {}) {
  const dom = createDOM();
  const { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    assert.ok(at >= 0);
    this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head');
  document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  const utilSrc = read('util.js');
  const helpers = unmodule(section(utilSrc, 'export function h(', '// put(el,'))
    + section(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(section(utilSrc, 'export class Emitter', '\nexport const bus'));

  const counts = { markdown: 0 };
  const timers = new Map();
  const frames = new Map();
  let clockID = 0;
  let page = null;

  const api = {
    async terminalChat(_id, query) {
      if (query?.around !== undefined) return structuredClone(page);
      return structuredClone('after' in (query || {}) ? { ...page, items: [], start: page.end } : page);
    },
    async agentApprovals() { return { items: [] }; },
  };
  class Observer {
    observe() {}
    disconnect() {}
  }
  const context = vm.createContext({
    ...dom, ...delivery, ...receipts, ...ime, ...tools, ...quotes, ...railModel, ...panehead,
    resolveEffortBadge,
    ChatWindow, parseMarkdown, chatSourceFile,
    messageQuote, messageComment, formatChatPayload, MAX_INLINE_COMMENTS, MAX_CODE_CONTEXTS,
    NodeFilter: { SHOW_TEXT: 4 },
    console, AbortController, TextEncoder, URL,
    IntersectionObserver: Observer, ResizeObserver: Observer,
    activeHostID: () => 'host', visiblePane: () => true,
    apiFor: () => api,
    approvalSnapshotVersion: approvalSnapshotVersion || (() => 0),
    getCachedApprovalItems: getCachedApprovalItems || (() => null),
    app: { wsId: 'workspace', home: '/home/tester', agents: { bound: () => new Map() } },
    isMac: false, asset: (v) => v,
    setTimeout: (fn) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => timers.delete(id),
    requestAnimationFrame: (fn) => { const id = ++clockID; frames.set(id, fn); return id; },
    cancelAnimationFrame: (id) => frames.delete(id),
    openLocalPath() {}, openExternal() {}, copyText() { return true; }, toast() {},
    chatImageURL: ({ path }) => (path ? `/api/chat-img?path=${encodeURIComponent(path)}` : ''),
    isImage: (p) => /\.(?:png|jpe?g|gif|webp)$/i.test(p),
    viewImage() {},
  });
  if (reducedMotion) {
    context.matchMedia = (query) => ({ matches: query === '(prefers-reduced-motion: reduce)' });
  }
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls='') => h('span', { class: cls ? 'i ' + cls : 'i', dataset: { icon: n } });`, context);
  const markdown = vm.runInContext(`${unmodule(read('session-markdown.js'))}\nrenderMarkdown;`, context);
  context.renderMarkdown = (...args) => { counts.markdown++; return markdown(...args); };
  vm.runInContext(unmodule(read('agent-chat-tools.js')), context);
  vm.runInContext(unmodule(read('agent-chat-navigation.js')), context);
  vm.runInContext(unmodule(read('agent-chat-rail.js')), context);
  vm.runInContext(`${unmodule(read('agent-chat.js'))}\nglobalThis.Chat = AgentChat;`, context);

  const pane = {
    hostID: 'host', ws: 'workspace', id: 'pane', key: 'terminal:pane', ctx: 'root:/fixture',
    info: { cwd: '/fixture', unmanaged: { engine } },
    el: context.h('section'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);
  const chat = new context.Chat(pane);
  chat.visible = true;
  chat.active = true;
  chat.el.hidden = false;
  t.after(() => {
    if (!chat.disposed) chat.dispose();
    for (const id of timers.keys()) clearTimeout(id);
    timers.clear();
  });

  const setPage = (items, more = {}) => {
    page = {
      identity: { engine, session: 'session-r40' },
      source: 'source-r40',
      items,
      start: items[0]?.offset || 0,
      end: (items.at(-1)?.offset || 0) + 100,
      newer: false,
      ...more,
    };
  };
  return { ...dom, context, chat, counts, setPage, timers, frames, api };
}

const asstMsg = (id, text, offset) => ({ id, offset, type: 'message', role: 'assistant', cwd: '/fixture', text });

test('ArrowDown/ArrowUp/Home/End navigate sibling summaries of a standalone .chat-process', async (t) => {
  const f = createChatFixture(t);
  const { chat, context, document } = f;
  const proc1 = context.h('details.chat-process',
    context.h('summary', { tabindex: '0' }, 'process one'),
    context.h('div.chat-process-body'));
  const proc2 = context.h('details.chat-process',
    context.h('summary', { tabindex: '0' }, 'process two'),
    context.h('div.chat-process-body'));
  chat.list.append(proc1, proc2);
  const s1 = proc1.children[0], s2 = proc2.children[0];
  s1.focus();
  assert.equal(document.activeElement, s1);
  f.dispatch(s1, 'keydown', { key: 'ArrowDown' });
  assert.equal(document.activeElement, s2, 'ArrowDown moves to the next sibling .chat-process summary');
  f.dispatch(s2, 'keydown', { key: 'ArrowUp' });
  assert.equal(document.activeElement, s1);
  f.dispatch(s1, 'keydown', { key: 'End' });
  assert.equal(document.activeElement, s2);
  f.dispatch(s2, 'keydown', { key: 'Home' });
  assert.equal(document.activeElement, s1);
});

test('history-mode idle poll does not re-arm a timer, and pagination load preserves pendingIdentityCheck', async (t) => {
  const f = createChatFixture(t);
  const { chat, timers } = f;
  f.setPage([asstMsg('m1', 'first', 10), asstMsg('m2', 'second', 20)], { newer: true });
  await chat.load('latest');
  await chat.load('before');
  assert.equal(chat.mode, 'history');
  assert.equal(chat.pendingIdentityCheck, false);
  if (chat.timer) { clearTimeout(chat.timer); timers.delete(chat.timer); chat.timer = 0; chat.pollDelay = null; }
  const before = timers.size;
  await chat.poll();
  assert.equal(timers.size, before, 'pinned history poll must not schedule an idle timer');
  assert.equal(chat.timer, 0);
  assert.equal(chat.pollDelay, null);

  chat.pendingIdentityCheck = true;
  const queries = [];
  const orig = chat.api.terminalChat;
  chat.api.terminalChat = async (id, q, signal) => {
    queries.push({ ...q });
    return orig(id, q, signal);
  };
  await chat.load('before');
  assert.equal(chat.pendingIdentityCheck, true, 'before/after/around pagination preserves pendingIdentityCheck');
  if (chat.timer) { clearTimeout(chat.timer); timers.delete(chat.timer); chat.timer = 0; chat.pollDelay = null; }
  await chat.poll();
  assert.equal(queries.some((q) => q.identity === 1), true, 'pendingIdentityCheck still runs the lightweight identity probe');
  assert.equal(chat.timer, 0, 'history probe that sees no session switch does not re-arm idle polling');
});

test('history mode re-arms a 120ms poll when an agents snapshot reports a session change', async (t) => {
  const f = createChatFixture(t);
  const { chat, timers } = f;
  f.setPage([asstMsg('m1', 'hello', 10)], { newer: true, size: 100 });
  await chat.load('latest');
  await chat.load('before');
  assert.equal(chat.mode, 'history');
  if (chat.timer) { clearTimeout(chat.timer); timers.delete(chat.timer); chat.timer = 0; chat.pollDelay = null; }
  chat.p.info.unmanaged.session = { id: 'next-session' };
  assert.equal(chat.hasObservedSessionChange(), true);
  const queries = [];
  chat.api.terminalChat = async (_id, q) => {
    queries.push({ ...q });
    if (q.identity === 1) return { identity: chat.identity, source: chat.source, end: 100 };
    return {
      identity: { engine: 'claude', session: 'next-session' },
      source: 'source-r40',
      items: [asstMsg('m9', 'new session', 30)],
      start: 30, end: 130, size: 130, newer: false, older: false,
    };
  };
  f.context.bus.emit('agents', { hostID: 'host', wsID: 'workspace' });
  assert.equal(chat.pollDelay, 120, 'history agents session change schedules a 120ms poll');
  assert.ok(chat.timer);
  const timerId = chat.timer;
  const fire = timers.get(timerId);
  assert.ok(fire);
  timers.delete(timerId);
  await fire();
  assert.equal(queries.length, 1);
  assert.equal(Object.keys(queries[0]).length, 0, 'poll reloads latest for the observed new session');
  assert.equal(chat.mode, 'latest');
  assert.equal(chat.identity.session, 'next-session');
});

test('history mode transcriptChanged/agents events probe EOF and light the new-message indicator without periodic polling', async (t) => {
  const f = createChatFixture(t);
  const { chat, timers } = f;
  f.setPage([asstMsg('m1', 'old', 10)], { newer: true, size: 100 });
  await chat.load('latest');
  await chat.load('before');
  assert.equal(chat.mode, 'history');
  assert.equal(chat.transcriptSize, 100);
  if (chat.timer) { clearTimeout(chat.timer); timers.delete(chat.timer); chat.timer = 0; chat.pollDelay = null; }
  const queries = [];
  const orig = chat.api.terminalChat;
  chat.api.terminalChat = async (id, q, signal) => {
    queries.push({ ...q });
    if (q.identity === 1) return { identity: chat.identity, source: chat.source, end: 250 };
    return orig(id, q, signal);
  };

  chat.transcriptChanged();
  assert.equal(chat.pendingIdentityCheck, true, 'history transcriptChanged queues an identity probe');
  assert.equal(chat.pollDelay, 150);
  assert.equal(chat.jump.dataset.unseen, 'true', 'history transcriptChanged immediately lights the new-message indicator');
  let timerId = chat.timer;
  let fire = timers.get(timerId);
  assert.ok(fire);
  timers.delete(timerId);
  await fire();
  assert.equal(queries.filter((q) => q.identity === 1).length, 1);
  assert.equal(chat.pendingIdentityCheck, false);
  assert.equal(chat.jump.hidden, false);
  assert.equal(chat.jump.dataset.unseen, 'true');
  assert.equal(chat.jumpLabel.textContent, '有新消息');
  assert.equal(chat.timer, 0, 'event-driven history probe does not arm a periodic timer');

  // Same-session agents status change also probes and re-lights the indicator.
  delete chat.jump.dataset.unseen;
  chat.jumpLabel.textContent = '回到最新';
  f.context.bus.emit('agents', { hostID: 'host', wsID: 'workspace' });
  assert.equal(chat.pendingIdentityCheck, true);
  assert.equal(chat.pollDelay, 150);
  timerId = chat.timer;
  fire = timers.get(timerId);
  assert.ok(fire);
  timers.delete(timerId);
  await fire();
  assert.equal(chat.jump.dataset.unseen, 'true');
  assert.equal(chat.jumpLabel.textContent, '有新消息');
  assert.equal(chat.timer, 0);
});

test('pendingDraft in memory preserves attachment refs across save and restore', (t) => {
  const f = createChatFixture(t);
  const { chat } = f;
  chat.identity = null;
  chat.unboundWritable = null;
  chat.waitingRun = '';
  chat.draftRun = '';
  chat.draftGen = 0;
  chat.pendingDraft = null;
  const ref = { label: 'notes.txt', title: '/repo/notes.txt', text: '文件引用：@/repo/notes.txt' };
  chat.attachments = [ref];
  chat.input.value = 'draft text';
  chat.saveDraft();
  assert.ok(chat.pendingDraft);
  assert.equal(JSON.stringify(chat.pendingDraft.refs), JSON.stringify([ref]));
  assert.notEqual(chat.pendingDraft.refs, chat.attachments, 'stored refs are copied out of the live attachment array');

  chat.input.value = '';
  chat.attachments = [];
  chat.restoreDraft();
  assert.equal(chat.input.value, 'draft text');
  assert.equal(JSON.stringify(chat.attachments), JSON.stringify([ref]));
});

test('renderModel updates access mark and effort badge when permission args or engine change', (t) => {
  const f = createChatFixture(t);
  const { chat } = f;
  chat.identity = { engine: 'claude', session: 's1', run: 'r1', pid: 0 };
  const card = {
    id: 's1', engine: 'claude', run: 'r1', terminal: chat.p.id,
    usage: { model: 'm1' }, effort: 'high',
    permission: 'limited', permissionArgs: ['--permission-mode', 'dontAsk'], permissionAllowed: ['Edit'], permissionFrom: 'launch',
  };
  chat.renderModel(card);
  assert.match(chat.access.title, /dontAsk/);
  assert.match(chat.effortBtn.title, /点击切换/);

  // Same model/effort/permission level, different permission args.
  chat.renderModel({ ...card, permissionArgs: ['--permission-mode', 'dontAsk', '--add-dir', '/tmp'] });
  assert.match(chat.access.title, /--add-dir/, 'permission args change refreshes the permission mark');

  // Same model/effort/permission, engine switches from Claude to Codex.
  chat.identity = { ...chat.identity, engine: 'codex' };
  chat.renderModel({ ...card, engine: 'codex', permissionArgs: ['--permission-mode', 'dontAsk', '--add-dir', '/tmp'] });
  assert.equal(chat.effortBtn.title.includes('点击切换'), false, 'engine change refreshes the effort badge');
});

test('comment flash clears via fallback timer under prefers-reduced-motion', async (t) => {
  const f = createChatFixture(t, { reducedMotion: true });
  const { chat, timers } = f;
  f.setPage([asstMsg('m1', 'hello', 10)]);
  await chat.load('latest');
  if (chat.timer) { clearTimeout(chat.timer); timers.delete(chat.timer); chat.timer = 0; chat.pollDelay = null; }
  const before = timers.size;
  const node = chat.locateCommentSource({ messageId: 'm1' });
  assert.ok(node);
  assert.equal(node.dataset.commentFlash, 'true');
  assert.equal(timers.size, before + 1, 'reduced motion arms a fallback cleanup timer');
  assert.equal((node.listeners.get('animationend') || []).length, 1);
  const entry = [...timers.entries()].find(([, fn]) => typeof fn === 'function');
  assert.ok(entry);
  const [id, fn] = entry;
  timers.delete(id);
  fn();
  assert.equal(node.dataset.commentFlash, undefined);
  assert.equal((node.listeners.get('animationend') || []).length, 0);
});

// ---------------------------------------------------------------------------
// 3. chat-math pending hydration survives failed load; chat-mermaid trusted SVG
// ---------------------------------------------------------------------------

test('chat-math keeps connected pending formulas after a failed KaTeX load and hydrates them on retry', async () => {
  const dom = createDOM();
  const h = makeH(dom);
  let importAttempts = 0;
  const fakeKatex = {
    renderToString(tex) {
      return `<span class="katex"><span class="katex-html">${tex}</span></span>`;
    },
  };
  const context = vm.createContext({
    document: dom.document,
    console,
    setTimeout,
    clearTimeout,
  });
  const deps = {
    './util.js': { h, icon: (name, cls) => h('span.i', cls ? { class: `i ${cls}` } : {}), asset: (v) => v, ensureStylesheet: () => null },
    './clipboard.js': { copyText: async () => true },
    './chat-math-model.js': {
      MAX_MATH_TEX_LENGTH: 10000,
      buildKaTeXDOM: (tree) => h('span.katex', tree.html),
      extractKaTeXErrorMessage: () => '',
      getKaTeXRenderOptions: () => ({}),
      isDocumentLevelLaTeX: () => false,
      isMathLanguage: () => false,
      parseAndSanitizeKaTeXHTML: (html) => ({ html }),
      sanitizeMathSource: (s) => String(s ?? ''),
      stripOuterMathDelimiters: (s) => s,
    },
  };
  const mod = new vm.SourceTextModule(read('chat-math.js'), {
    context,
    importModuleDynamically: async (name) => {
      assert.match(name, /katex\.mjs/);
      importAttempts++;
      if (importAttempts === 1) throw new Error('simulated katex network failure');
      const katexMod = synthetic(context, { katex: fakeKatex });
      await katexMod.link(() => {});
      await katexMod.evaluate();
      return katexMod;
    },
  });
  await mod.link((name) => {
    const exports = deps[name];
    assert.ok(exports, `unexpected chat-math dependency ${name}`);
    return synthetic(context, exports);
  });
  await mod.evaluate();
  const ns = mod.namespace;

  const w1 = ns.renderMathBlockNode('x^2');
  dom.document.body.append(w1);
  const w2 = ns.renderMathInlineNode('y');
  dom.document.body.append(w2);
  const detached = ns.renderMathBlockNode('z');
  await settle();
  assert.equal(importAttempts, 1);
  assert.ok(w1.querySelector('.sv-math-pending'));
  assert.ok(w2.querySelector('.sv-math-pending'));
  assert.ok(detached.querySelector('.sv-math-pending'));

  const w3 = ns.renderMathBlockNode('w');
  dom.document.body.append(w3);
  await settle(20);
  assert.equal(importAttempts, 2, 'a new pending formula retries the failed library load');
  assert.equal(w1.querySelector('.sv-math-pending'), null);
  assert.equal(w2.querySelector('.sv-math-pending'), null);
  assert.equal(w3.querySelector('.sv-math-pending'), null);
  assert.ok(w1.querySelector('.katex'));
  assert.ok(w2.querySelector('.katex'));
  assert.ok(w3.querySelector('.katex'));
  assert.ok(detached.querySelector('.sv-math-pending'), 'detached pending entry was dropped and never hydrated');
});

test('chat-mermaid sanitizes external SVG once and reuses trusted cached SVG without repeated sanitizer passes', async () => {
  const dom = createDOM();
  dom.document.documentElement = dom.document.createElement('html');
  dom.document.documentElement.dataset.theme = 'dark';
  dom.document.importNode = (node) => node;
  const h = makeH(dom);
  const counts = { sanitize: 0, namespace: 0, parser: 0 };
  const parsedStrings = [];
  class FakeDOMParser {
    constructor() { counts.parser++; }
    parseFromString(str) {
      parsedStrings.push(str);
      return { documentElement: dom.document.createElement('svg'), querySelector: () => null };
    }
  }
  const sanitizeMermaidSVG = (raw) => {
    counts.sanitize++;
    const src = String(raw || '').trim();
    if (!/^<svg(?=[\s/>])/i.test(src)) return '';
    return src.replace(/\son\w+="[^"]*"/gi, '');
  };
  const namespaceMermaidSVGIds = (svg, suffix) => {
    counts.namespace++;
    const clean = sanitizeMermaidSVG(svg);
    return clean.replace(/\bid="([A-Za-z0-9_.:-]+)"/g, (full, id) => `id="${id}-${suffix}"`);
  };
  const context = vm.createContext({
    document: dom.document,
    DOMParser: FakeDOMParser,
    console,
    setTimeout,
    clearTimeout,
    requestAnimationFrame: (fn) => setTimeout(fn, 0),
    CustomEvent: class CustomEvent { constructor(type, opts) { this.type = type; this.bubbles = !!opts?.bubbles; } },
  });
  context.globalThis = context;
  context.mermaid = {
    initialize() {},
    async render(_id, text) { return { svg: `<svg id="argo-chat-mmd-1" onload="evil()"><text>${text}</text></svg>` }; },
  };
  const deps = {
    './util.js': { h, icon: () => h('span.i') },
    './ui.js': { modal: () => Promise.resolve(null) },
    './clipboard.js': { copyText: async () => true },
    './host-client.js': { clientFor: () => ({ path: (p) => p }), pageHostID: () => 'self' },
    './page-key.js': { ensureMediaKey: async () => true, mediaURL: (u) => u },
    './chat-code-model.js': { sanitizeMermaidSVG, namespaceMermaidSVGIds },
  };
  const mod = new vm.SourceTextModule(read('chat-mermaid.js'), { context });
  await mod.link((name) => {
    const exports = deps[name];
    assert.ok(exports, `unexpected chat-mermaid dependency ${name}`);
    return synthetic(context, exports);
  });
  await mod.evaluate();
  const ns = mod.namespace;

  // External untrusted input always passes through the sanitizer before mount.
  const externalHost = dom.document.createElement('div');
  assert.equal(ns.mountNamespacedMermaidSVG(externalHost, '<svg id="r" onload="evil()"><rect/></svg>'), true);
  assert.equal(counts.sanitize, 1, 'external SVG sanitized once');
  assert.equal(parsedStrings.at(-1).includes('onload'), false, 'sanitized output mounted without event handler');
  assert.equal(counts.namespace, 1);

  // First render sanitizes once and remembers the trusted cached string.
  const svg = await ns.renderMermaidSVG('graph LR', 'dark');
  assert.equal(counts.sanitize, 2);
  assert.equal(svg.includes('onload'), false);
  const cachedSvg = await ns.renderMermaidSVG('graph LR', 'dark');
  assert.equal(cachedSvg, svg);
  assert.equal(counts.sanitize, 2, 'cache hit does not re-sanitize');

  // Mounting the trusted cached SVG skips namespace sanitizer and mount sanitizer.
  const host = dom.document.createElement('div');
  const beforeParser = counts.parser;
  assert.equal(ns.mountNamespacedMermaidSVG(host, svg), true);
  assert.equal(counts.sanitize, 2, 'trusted cached SVG mount performs zero extra sanitizer passes');
  assert.equal(counts.namespace, 1, 'trusted namespacing is done locally without re-sanitizing');
  assert.equal(counts.parser, beforeParser + 1, 'mount still parses the namespaced SVG into DOM');

  // Block render from the cached string and zoom modal reuse the same trusted string.
  const block = ns.renderChatMermaidBlock({ text: 'graph LR' });
  assert.ok(block);
  assert.equal(counts.sanitize, 2);
  assert.equal(counts.namespace, 1);
  ns.openMermaidZoomModal({ text: 'graph LR', svg });
  assert.equal(counts.sanitize, 2, 'zoom preview performs zero extra sanitizer passes');
  assert.equal(counts.namespace, 1);
  await settle();
});

// ---------------------------------------------------------------------------
// 4. Approvals cache and AgentChat loadApprovals reuse
// ---------------------------------------------------------------------------

test('getCachedApprovalItems returns null until a snapshot is applied, then the merged pending/decision items', async () => {
  const dom = createDOM();
  const h = makeH(dom);
  const page = pageEvents([{ file: 'agent-approvals.js', names: ['approvalSnapshotVersion', 'agentApprovalCard', 'getCachedApprovalItems'] }], {
    globals: {
      h,
      apiFor: () => ({
        agentApprovals: async () => ({ items: [] }),
        agentApproval: async (id) => ({ id, status: 'executed' }),
        approveAgentRequest: async (id) => ({ id, status: 'executed' }),
        rejectAgentRequest: async (id) => ({ id, status: 'rejected' }),
        restoreSession: async () => {},
      }),
      clientFor: (ref) => (typeof ref === 'string' ? { hostID: ref } : ref),
      activeClient: () => ({ hostID: 'self' }),
      activeHostID: () => 'self',
      toast(body) {
        const card = dom.document.createElement('div');
        card.classList.add('toast');
        card.append(body);
        card._restart = () => {};
        return card;
      },
      toastError() {},
    },
  });
  assert.equal(page.getCachedApprovalItems('self'), null, 'no applied snapshot yet');
  page.sock().up();
  await settle();
  const empty = page.getCachedApprovalItems('self');
  assert.equal(empty.items.length, 0);
  assert.equal(empty.snapshot, 1);
  assert.equal(page.getCachedApprovalItems('other'), null);

  const item = { id: 'ap-1', workspace: 'ws', run: 'r', terminal: 't', status: 'pending', summary: 's', details: 'd' };
  page.frame('agent-approvals', '', item);
  await settle();
  const pending = page.getCachedApprovalItems('self');
  assert.equal(pending.items.length, 1);
  assert.equal(pending.items[0].id, 'ap-1');
  assert.equal(pending.items[0].status, 'pending');

  page.frame('agent-approvals', '', { ...item, status: 'executed' });
  await settle();
  const decided = page.getCachedApprovalItems('self');
  assert.equal(decided.items.find((it) => it.id === 'ap-1')?.status, 'executed');
});

test('getCachedApprovalItems is null while a refresh is mid-flight and after a failed refresh', async () => {
  const dom = createDOM();
  const h = makeH(dom);
  const deferred = () => {
    let resolve, reject;
    const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
    return { promise, resolve, reject };
  };
  let listRead = async () => ({ items: [] });
  let detail = null;
  const detailIds = [];
  const errors = [];
  const page = pageEvents([{ file: 'agent-approvals.js', names: ['approvalSnapshotVersion', 'agentApprovalCard', 'getCachedApprovalItems'] }], {
    globals: {
      h,
      apiFor: () => ({
        agentApprovals: () => listRead(),
        agentApproval: (id) => {
          detailIds.push(id);
          return detail ? detail.promise : Promise.resolve({ id, status: 'executed' });
        },
        approveAgentRequest: async (id) => ({ id, status: 'executed' }),
        rejectAgentRequest: async (id) => ({ id, status: 'rejected' }),
        restoreSession: async () => {},
      }),
      clientFor: (ref) => (typeof ref === 'string' ? { hostID: ref } : ref),
      activeClient: () => ({ hostID: 'self' }),
      activeHostID: () => 'self',
      toast(body) {
        const card = dom.document.createElement('div');
        card.classList.add('toast');
        card.append(body);
        card._restart = () => {};
        return card;
      },
      toastError(_prefix, error) { errors.push(error?.message || String(error)); },
    },
  });
  const oldItem = { id: 'ap-old', workspace: 'ws', run: 'r', terminal: 't', status: 'pending', summary: 'old', details: 'd' };
  const fresh = { id: 'ap-new', workspace: 'ws', run: 'r', terminal: 't', status: 'pending', summary: 'new', details: 'd' };

  listRead = async () => ({ items: [oldItem] });
  page.sock().up();
  await settle();
  let cached = page.getCachedApprovalItems('self');
  assert.equal(cached.snapshot, 1);
  assert.equal(cached.items.find((it) => it.id === 'ap-old')?.status, 'pending');

  // Reconnect refresh resolves its list early, then awaits the missing old
  // item's detail read. During that window the published snapshot would still
  // hold only old items, so the cache must report unready.
  detail = deferred();
  listRead = async () => ({ items: [fresh] });
  page.sock().down();
  page.sock().up();
  await settle();
  assert.equal(detailIds.length, 1);
  assert.equal(page.approvalSnapshotVersion('self'), 2);
  assert.equal(page.getCachedApprovalItems('self'), null, 'new snapshot in flight must not return stale items');
  detail.resolve({ ...oldItem, status: 'executed' });
  await settle();
  detail = null;
  cached = page.getCachedApprovalItems('self');
  assert.equal(cached.snapshot, 2);
  assert.equal(cached.items.find((it) => it.id === 'ap-new')?.status, 'pending');
  assert.equal(cached.items.find((it) => it.id === 'ap-old')?.status, 'executed');

  // A failed refresh invalidates readiness instead of leaving the previous
  // ready snapshot as a silent stale cache.
  listRead = async () => { throw new Error('list failed'); };
  page.sock().down();
  page.sock().up();
  await settle();
  assert.equal(errors.includes('list failed'), true);
  assert.equal(page.getCachedApprovalItems('self'), null, 'failed refresh clears readySnapshot');
});

test('AgentChat loadApprovals uses the shared cache snapshot without an HTTP GET and falls back when unavailable', async () => {
  const context = vm.createContext({
    console,
    document: { hidden: false, querySelector: () => ({}), addEventListener() {}, removeEventListener() {} },
    window: { addEventListener() {}, removeEventListener() {}, localStorage: { getItem: () => null } },
    navigator: { platform: '', userAgent: '' },
    setTimeout, clearTimeout, requestAnimationFrame() {}, cancelAnimationFrame() {},
  });
  let cached = null;
  context.getCachedApprovalItems = (hostID) => (hostID === 'host' ? cached : null);
  context.approvalSnapshotVersion = () => 0;
  vm.runInContext(`${unmodule(read('agent-chat.js'))}\nglobalThis.AgentChat = AgentChat;`, context);
  const chat = Object.create(context.AgentChat.prototype);
  let apiCalls = 0;
  Object.assign(chat, {
    p: { hostID: 'host', ws: 'ws' },
    api: {
      agentApprovals: async () => {
        apiCalls++;
        return { items: [{ id: 'http', status: 'pending' }] };
      },
    },
    approvalItems: new Map(),
    approvalsLoading: false,
    approvalsLoaded: false,
    approvalSeq: 0,
    approvalRequestSeq: 0,
    approvalAppliedSeq: 0,
    approvalGlobalSnapshot: 0,
    approvalSnapshotBase: 0,
    notice: { textContent: '' },
  });
  chat.sessionContext = () => ({ identity: null, hostID: 'host', ws: 'ws', run: '' });
  chat.sameSession = () => true;
  chat.normalizeApprovalItem = context.AgentChat.prototype.normalizeApprovalItem.bind(chat);
  chat.renderApprovals = () => {};

  cached = { items: [{ id: 'cached', status: 'pending', workspace: 'ws' }], snapshot: 4 };
  await chat.loadApprovals();
  assert.equal(apiCalls, 0, 'shared cache snapshot avoids a duplicate GET /api/agent-approvals');
  assert.equal(chat.approvalItems.get('cached')?.id, 'cached');
  assert.equal(chat.approvalsLoaded, true);
  assert.equal(chat.approvalSnapshotBase, 4);

  cached = null;
  await chat.loadApprovals();
  assert.equal(apiCalls, 1, 'null cache falls back to the Chat-specific HTTP list read');
  assert.equal(chat.approvalItems.get('http')?.id, 'http');
});

// ---------------------------------------------------------------------------
// 5. CSS hardening
// ---------------------------------------------------------------------------

test('agent-chat.css wraps long table tokens and keeps code block actions from being squeezed out', () => {
  const css = readCSS('agent-chat.css');
  assert.match(css, /\.chat-message \.sv-table th, \.chat-message \.sv-table td \{[^}]*overflow-wrap:\s*anywhere;/);
  assert.match(css, /\.chat-message \.sv-code-head > span \{[^}]*min-width:\s*0;[^}]*overflow:\s*hidden;[^}]*text-overflow:\s*ellipsis;/);
  assert.match(css, /\.sv-code-actions \{[^}]*flex:\s*none;/);
});
