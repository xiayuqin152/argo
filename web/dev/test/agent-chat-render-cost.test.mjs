// Offline counts through the production Chat renderer and Markdown parser.
// Transport, observers, clock and generic DOM are private; no browser or CLI.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { execFileSync } from 'node:child_process';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as delivery from '../../js/delivery-model.js';
import * as receipts from '../../js/agent-chat-model.js';
import * as ime from '../../js/ime.js';
import * as tools from '../../js/agent-chat-tools-model.js';
import * as quotes from '../../js/agent-chat-quote.js';
import * as railModel from '../../js/agentrail-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
// Bind the same probe to a Git object for baseline/combination verification.
const chatSource = process.env.ARGO_CHAT_RENDER_REF
  ? execFileSync('git', ['show', `${process.env.ARGO_CHAT_RENDER_REF}:web/js/agent-chat.js`], { encoding: 'utf8', timeout: 10000 }) : read('agent-chat.js');
const unmodule = text => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const util = read('util.js');
const helpers = unmodule(section(util, 'export function h(', '// put(el,'))
  + section(util, 'function listen(', '\nconst OPAQUE')
  + unmodule(section(util, 'export class Emitter', '\nexport const bus'));
const rows = (count, from = 0) => Array.from({ length: count }, (_, n) => {
  const i = from + n;
  return { id: `row:${i}`, offset: i * 100, type: 'message', role: i % 4 === 0 ? 'user' : 'assistant', cwd: '/fixture',
    text: `## Message ${i}\n\n[source](src/chat.js:42)\n\n\`\`\`js\n${'const example = 1;\n'.repeat(8)}\`\`\`` };
});

function fixture(t) {
  const dom = createDOM(), { document, window, Node } = dom;
  // Extend the established generic DOM adapter with native tree operations.
  Node.prototype.insertBefore = function(node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    assert.ok(at >= 0);
    this.childNodes.splice(at, 0, node); node.parentNode = this; return node;
  };
  Node.prototype.replaceWith = function(node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function(node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;
  const counts = { markdown: 0, nodes: 0 }, timers = new Map(), frames = new Map(), observers = new Set(), requests = [], copied = [], opened = [];
  let clockID = 0, page = null;
  for (const method of ['createElement', 'createTextNode']) {
    const original = document[method];
    document[method] = (...args) => { counts.nodes++; return original(...args); };
  }
  class Observer {
    constructor(fn) { this.fn = fn; observers.add(this); }
    observe() {}
    unobserve() {}
    disconnect() { observers.delete(this); }
  }
  const api = {
    async terminalChat(id, query, signal) {
      requests.push({ id, query, signal });
      return structuredClone('after' in query ? { ...page, items: [], start: page.end } : page);
    },
    async agentApprovals() { return { items: [] }; },
  };
  const context = vm.createContext({ ...dom, ...delivery, ...receipts, ...ime, ...tools, ...quotes, ...railModel, ChatWindow, parseMarkdown, chatSourceFile, messageQuote, MAX_CODE_CONTEXTS,
    console, AbortController, TextEncoder, URL, IntersectionObserver: Observer, ResizeObserver: Observer,
    activeHostID: () => 'host', visiblePane: () => true, apiFor: () => api, approvalSnapshotVersion: () => 0,
    app: { wsId: 'workspace', agents: { bound: () => new Map() } }, isMac: false, asset: value => value,
    setTimeout: fn => { const id = ++clockID; timers.set(id, fn); return id; }, clearTimeout: id => timers.delete(id),
    requestAnimationFrame: fn => { const id = ++clockID; frames.set(id, fn); return id; }, cancelAnimationFrame: id => frames.delete(id),
    openLocalPath: file => opened.push(file), openExternal() {}, copyText: text => copied.push(text), toast() {},
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = () => h('span');`, context);
  const markdown = vm.runInContext(`${unmodule(read('session-markdown.js'))}\nrenderMarkdown;`, context);
  context.renderMarkdown = (...args) => { counts.markdown++; return markdown(...args); };
  vm.runInContext(unmodule(read('agent-chat-tools.js')), context);
  vm.runInContext(unmodule(read('agent-chat-navigation.js')), context);
  vm.runInContext(unmodule(read('agent-chat-rail.js')), context);
  vm.runInContext(`${unmodule(chatSource)}\nglobalThis.Chat = AgentChat;`, context);
  const pane = { hostID: 'host', ws: 'workspace', id: 'pane', key: 'terminal:pane', ctx: 'root:/fixture', info: { unmanaged: { engine: 'claude' } },
    el: context.h('section'), head: context.h('header', context.h('div.acts')), host: context.h('div'), markSeen() {}, flushOutbox() {}, refit() {}, focus() {} };
  pane.el.append(pane.head, pane.host); document.body.append(pane.el);
  const chat = new context.Chat(pane);
  chat.visible = true;
  t.after(() => { if (!chat.disposed) chat.dispose(); assert.equal(timers.size, 0); assert.equal(frames.size, 0); assert.equal(observers.size, 0); });
  const setPage = (items, more = {}) => {
    page = { identity: { engine: 'claude', session: 'session' }, source: 'source', items, start: items[0]?.offset || 0, end: (items.at(-1)?.offset || 0) + 100, newer: false, ...more };
  };
  return { ...dom, context, chat, counts, timers, observers, requests, copied, opened, bus: context.bus, setPage,
    resetCounts() { counts.markdown = counts.nodes = 0; },
    messages: () => chat.list.querySelectorAll('.chat-message'),
  };
}

test('returning to latest reuses an unchanged 300-message Markdown window', async t => {
  const f = fixture(t); f.setPage(rows(300));
  await f.chat.load('latest');
  assert.equal(f.counts.markdown, 300);
  const before = f.messages(); f.resetCounts();
  f.chat.stuck = false;
  await f.chat.latest();
  t.diagnostic(JSON.stringify({ latestUnchanged: f.counts }));
  assert.equal(f.counts.markdown, 0, 'unchanged messages do not repeat Markdown processing');
  assert.deepEqual(f.messages(), before);
  assert.equal(f.messages().length, receipts.CHAT_WINDOW);
});

test('an overlapping latest page renders only the new message and keeps copy/source actions', async t => {
  const f = fixture(t); f.setPage(rows(300)); await f.chat.load('latest');
  const before = new Map(f.messages().map(node => [node.dataset.id, node]));
  f.resetCounts(); f.setPage(rows(300, 1)); f.chat.stuck = false;
  await f.chat.latest();
  t.diagnostic(JSON.stringify({ latestOverlap: f.counts }));
  assert.equal(f.counts.markdown, 1);
  assert.deepEqual(f.messages().map(node => node.dataset.id), rows(300, 1).map(row => row.id));
  for (const node of f.messages().slice(0, -1)) assert.equal(node, before.get(node.dataset.id));
  const kept = f.messages()[0];
  kept.querySelector('.chat-copy').click();
  kept.querySelector('.chat-source-link').click();
  assert.equal(f.copied[0], rows(1, 1)[0].text);
  assert.equal(f.opened[0].path, '/fixture/src/chat.js');
  assert.equal(f.opened[0].hostID, 'host');
});

test('same-id revisions and reordered overlapping pages display current native content in order', async t => {
  const f = fixture(t), initial = rows(12); f.setPage(initial); await f.chat.load('latest');
  const before = new Map(f.messages().map(node => [node.dataset.id, node]));
  const changed = { ...initial[5], text: 'Revised **native answer**' };
  const next = [initial[8], initial[9], initial[10], initial[11], ...initial.slice(0, 5), changed, initial[6], initial[7]];
  f.setPage(next); f.resetCounts(); await f.chat.load('latest');
  assert.deepEqual(f.messages().map(node => node.dataset.id), next.map(row => row.id));
  assert.equal(f.counts.markdown, 1);
  assert.match(f.messages().find(node => node.dataset.id === changed.id).textContent, /Revised native answer/);
  for (const node of f.messages().filter(node => node.dataset.id !== changed.id)) assert.equal(node, before.get(node.dataset.id));
});

test('overlapping reads retain expanded tool state, full output, scroll and keyboard focus', async t => {
  const f = fixture(t), output = 'synthetic output\n'.repeat(400);
  const items = [rows(1)[0], ...Array.from({ length: 3 }, (_, i) => [
    { id: `call:${i}`, call: `call:${i}`, type: 'tool', name: 'Read', text: JSON.stringify({ file_path: `${i}.js` }), offset: 100 + i * 200 },
    { id: `result:${i}`, call: `call:${i}`, type: 'result', text: output, offset: 200 + i * 200 },
  ]).flat(), rows(1, 10)[0]];
  f.setPage(items); await f.chat.load('latest');
  f.chat.setActive(true); await f.chat.poll();
  const process = f.chat.list.querySelector('.chat-process'); process.open = true;
  const run = process.querySelector('.chat-tool'); run.open = true; f.dispatch(run, 'toggle');
  const tools = run.querySelectorAll('.chat-tool'), tool = tools[1]; tool.open = true; f.dispatch(tool, 'toggle');
  const box = tool.querySelector('[data-output="output"]'), all = box.querySelector('.chat-output-all'), pre = box.querySelector('pre');
  all.click(); pre.scrollTop = 123; pre.scrollLeft = 17; all.focus();
  assert.ok(f.document.activeElement === all, 'the visible output control is focused before reloading');
  f.resetCounts(); f.setPage(items); await f.chat.load('latest');
  assert.equal(f.chat.list.querySelector('.chat-process'), process); assert.equal(process.open, true);
  assert.equal(f.chat.list.querySelector('.chat-tool'), run); assert.equal(run.open, true);
  assert.equal(run.querySelectorAll('.chat-tool')[1], tool); assert.equal(tool.open, true);
  assert.equal(pre.textContent, output); assert.equal(pre.scrollTop, 123); assert.equal(pre.scrollLeft, 17);
  assert.ok(f.document.activeElement === all, 'unchanged tool retains its focused output control'); assert.equal(f.counts.markdown, 0);
  // A later native result still refreshes its view and preserves the controls.
  f.setPage(items.map(item => item.id === 'result:1' ? { ...item, text: output + 'revised', failed: true } : item));
  await f.chat.load('latest');
  const updated = f.chat.list.querySelector('.chat-read-run').children[1];
  assert.equal(updated.open, true); assert.match(updated.textContent, /失败/);
  const updatedOutput = updated.querySelector('[data-output="output"]');
  assert.equal(updatedOutput.querySelector('pre').textContent, output + 'revised');
  assert.equal(updatedOutput.querySelector('pre').scrollTop, 123);
  assert.ok(f.document.activeElement === updatedOutput.querySelector('.chat-output-all'), 'changed tool restores its focused output control');
});

for (const change of ['session', 'source']) test(`${change} replacement rebuilds same-id messages and retires old quote actions`, async t => {
  const f = fixture(t), items = rows(8); f.setPage(items); await f.chat.load('latest');
  const before = f.messages(), quote = before[0].querySelector('.chat-quote');
  f.setPage(items, change === 'source' ? { source: 'replacement-source' } : { identity: { engine: 'claude', session: 'replacement-session' } });
  f.resetCounts(); await f.chat.load('latest');
  assert.equal(f.counts.markdown, 8);
  for (const node of before) assert.equal(node.isConnected, false);
  quote.click(); assert.equal(f.chat.attachments.length, 0);
  f.messages()[0].querySelector('.chat-quote').click();
  assert.equal(f.chat.attachments.length, 1);
});

test('view toggles and empty polls keep Markdown nodes, subscriptions and timers bounded; dispose removes global listeners', async t => {
  const f = fixture(t); f.setPage(rows(300)); await f.chat.load('latest');
  const before = f.messages(), subscriptions = () => [...f.bus.m.values()].reduce((n, set) => n + set.size, 0);
  assert.equal(subscriptions(), 4);
  f.resetCounts();
  for (let i = 0; i < 12; i++) {
    f.chat.setActive(false); assert.equal(f.timers.size, 0);
    f.chat.setActive(true); await f.chat.poll();
    for (let turn = 0; turn < 8; turn++) await Promise.resolve();
    assert.equal(subscriptions(), 4); assert.ok(f.timers.size <= 1);
  }
  t.diagnostic(JSON.stringify({ viewToggles: 12, ...f.counts, subscriptions: subscriptions(), timers: f.timers.size }));
  assert.equal(f.counts.markdown, 0); assert.deepEqual(f.messages(), before);
  f.chat.dispose();
  assert.equal(subscriptions(), 0); assert.equal(f.timers.size, 0); assert.equal(f.observers.size, 0);
  assert.equal([...f.document.listeners.values(), ...f.window.listeners.values()].flat().length, 0);
  assert.equal(f.chat.el.isConnected, false);
});

test('reads group updates in place without tearing down the container or unchanged sibling tools', async t => {
  const f = fixture(t);
  const makeRead = (i, failed = false) => [
    { id: `call:${i}`, call: `call:${i}`, type: 'tool', name: 'Read', text: JSON.stringify({ file_path: `${i}.js` }), offset: 100 + i * 200 },
    { id: `result:${i}`, call: `call:${i}`, type: 'result', text: `content ${i}`, failed, offset: 200 + i * 200 },
  ];
  const initial = [rows(1)[0], ...makeRead(0), ...makeRead(1)];
  f.setPage(initial); await f.chat.load('latest');
  const process = f.chat.list.querySelector('.chat-process');
  const readsDetails = process.querySelector('.chat-tool');
  assert.equal(readsDetails.dataset.tool, 'reads');
  assert.equal(readsDetails.chatFilled, undefined);
  assert.equal(readsDetails.querySelector('.chat-tool-failure'), null);

  // Growing a collapsed reads group updates summary and failure badge in place without mounting children.
  const grown = [...initial, ...makeRead(2, true)];
  f.setPage(grown); await f.chat.load('latest');
  assert.equal(process.querySelector('.chat-tool'), readsDetails, 'collapsed reads group container is reused in place');
  assert.equal(readsDetails.chatFilled, undefined);
  assert.ok(readsDetails.querySelector('.chat-tool-failure'), 'failure badge added on failed read');

  // Opening now lazily mounts all 3 current children (not the stale 2).
  readsDetails.open = true; f.dispatch(readsDetails, 'toggle');
  const run = readsDetails.querySelector('.chat-read-run');
  assert.equal(run.children.length, 3);
  const [child0, child1, child2] = [...run.children];

  // Appending a 4th read and clearing the failure updates summary/badge and keeps children 0 and 1 untouched.
  const fixed = [...initial, ...makeRead(2, false), ...makeRead(3, false)];
  f.setPage(fixed); await f.chat.load('latest');
  assert.equal(process.querySelector('.chat-tool'), readsDetails, 'expanded reads group container stays mounted');
  assert.equal(readsDetails.querySelector('.chat-tool-failure'), null, 'failure badge removed when no children fail');
  assert.equal(run.children.length, 4);
  assert.equal(run.children[0], child0, 'unchanged sibling 0 is preserved');
  assert.equal(run.children[1], child1, 'unchanged sibling 1 is preserved');
  assert.notEqual(run.children[2], child2, 'revised sibling 2 is updated');
});

test('empty tail polls skip item rebuild, renderItems, and bottom() reflow', async t => {
  const f = fixture(t);
  f.setPage(rows(5));
  await f.chat.load('latest');
  f.chat.setActive(true);
  const itemsRef = f.chat.items;
  let renders = 0, bottoms = 0;
  const origRenderItems = f.chat.renderItems.bind(f.chat);
  const origBottom = f.chat.bottom.bind(f.chat);
  f.chat.renderItems = (...args) => { renders++; return origRenderItems(...args); };
  f.chat.bottom = (...args) => { bottoms++; return origBottom(...args); };

  await f.chat.load('tail');
  assert.equal(f.chat.items, itemsRef, 'empty tail poll does not rebuild items Map');
  assert.equal(renders, 0, 'empty tail poll skips renderItems');
  assert.equal(bottoms, 0, 'empty tail poll skips bottom() reflow');
  assert.equal(f.chat.jump.hidden, true);
});

test('resizeInput scopes CSS variables, batches layout reads, and restores follow-bottom on scroller height change', async t => {
  const f = fixture(t);
  f.setPage(rows(5));
  await f.chat.load('latest');
  f.chat.active = true;
  let computedStyleCalls = 0;
  f.context.getComputedStyle = () => { computedStyleCalls++; return { paddingBottom: '12px' }; };
  // Give the chat container and child boxes deterministic geometry.
  let elWidth = 800, elHeight = 700, scrollerHeight = 500;
  Object.defineProperty(f.chat.el, 'clientWidth', { get: () => elWidth, configurable: true });
  Object.defineProperty(f.chat.el, 'clientHeight', { get: () => elHeight, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { get: () => scrollerHeight, configurable: true });
  Object.defineProperty(f.chat.input, 'offsetHeight', { get: () => 56, configurable: true });
  Object.defineProperty(f.chat.input, 'clientHeight', { get: () => 56, configurable: true });
  Object.defineProperty(f.chat.input, 'scrollHeight', { get: () => 56, configurable: true });
  Object.defineProperty(f.chat.composer, 'scrollHeight', { get: () => 96, configurable: true });
  Object.defineProperty(f.chat.attention, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.navigation.el, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.dockStatus, 'scrollHeight', { get: () => 0, configurable: true });

  const cssWrites = new Map();
  const trackStyle = (el, name) => {
    const map = new Map();
    cssWrites.set(name, map);
    el.style.setProperty = (k, v) => map.set(k, { value: v, count: (map.get(k)?.count || 0) + 1 });
  };
  trackStyle(f.chat.el, 'el');
  trackStyle(f.chat.receiptList, 'receiptList');
  trackStyle(f.chat.attention, 'attention');
  trackStyle(f.chat.navigation.el, 'navigation');

  let bottoms = 0;
  const origBottom = f.chat.bottom.bind(f.chat);
  f.chat.bottom = () => { bottoms++; origBottom(); };

  f.chat.resizeInput();
  assert.equal(computedStyleCalls, 1);
  assert.equal(bottoms, 1, 'initial layout measurement snaps stuck latest view to bottom');
  // CSS variables are scoped onto their target elements, not root this.el.
  assert.equal(cssWrites.get('el').size, 0);
  assert.ok(cssWrites.get('receiptList').get('--chat-receipts-max')?.value.endsWith('px'));
  assert.ok(cssWrites.get('attention').get('--chat-attention-max')?.value.endsWith('px'));
  assert.ok(cssWrites.get('navigation').get('--chat-navigation-max')?.value.endsWith('px'));

  // Repeating resizeInput at the same geometry does not re-call getComputedStyle, setProperty, or bottom().
  f.chat.resizeInput();
  assert.equal(computedStyleCalls, 1);
  assert.equal(bottoms, 1);
  assert.equal(cssWrites.get('receiptList').get('--chat-receipts-max').count, 1);

  // Shrinking scroller (e.g. viewport or composer growth) follows bottom when stuck.
  scrollerHeight = 420;
  f.chat.resizeInput();
  assert.equal(bottoms, 2);

  // Hiding and reactivating resets lastScrollerHeight so returning to Chat restores follow-bottom.
  f.chat.setActive(false);
  assert.equal(f.chat.lastScrollerHeight, undefined);
  f.chat.setActive(true);
  assert.equal(bottoms, 3);

  // Crossing the 560px narrow breakpoint refreshes dockPaddingBottom once.
  elWidth = 500;
  f.chat.resizeInput();
  assert.equal(computedStyleCalls, 2);
});

test('BUG-2: programmatic AgentChat.setActive(false) calls ensureOpen() before flushOutbox() and refit()', async t => {
  const f = fixture(t);
  const order = [];
  f.chat.p.ensureOpen = () => order.push('ensureOpen');
  f.chat.p.flushOutbox = () => order.push('flushOutbox');
  f.chat.p.refit = () => order.push('refit');
  f.chat.p.focus = () => order.push('focus');
  f.chat.setActive(true, false);
  f.chat.setActive(false, false);
  assert.deepEqual(order, ['ensureOpen', 'flushOutbox', 'refit'], 'ensureOpen runs before flushOutbox and refit even when user=false');
});

test('r10-web-chat-05: chatDiffCounts matches chatDiffLines, large diffs cap at 200 lines with expand toggle, empty tail polls skip renderPending/renderApprovals, and dock ResizeObserver echo is ignored', async t => {
  const f = fixture(t);
  const diff = [
    '*** Update File: src/app.js',
    '--- a/src/app.js',
    '+++ b/src/app.js',
    '@@ -1,3 +1,4 @@',
    ' const keep = 1;',
    '-const oldLine = 2;',
    '+const newLine = 2;',
    '+--- literal minus inside hunk',
    '++++ literal plus inside hunk',
    ...Array.from({ length: 1100 }, (_, i) => `+added line ${i}`),
  ].join('\n');
  const lines = receipts.chatDiffLines(diff);
  const counts = receipts.chatDiffCounts(diff);
  assert.equal(counts.added, lines.filter(l => l.kind === 'add').length);
  assert.equal(counts.removed, lines.filter(l => l.kind === 'del').length);

  // Large diff tool card mounts capped 200 lines initially and expands/collapses on button click.
  const toolItem = tools.toolPresentation({ id: 'tool-1', type: 'tool', name: 'Edit', text: JSON.stringify({ file_path: '/fixture/src/app.js', patch: diff }) }, { output: 'ok' });
  const node = f.context.chatToolNode(toolItem, f.chat.p);
  node.open = true;
  f.dispatch(node, 'toggle');
  const pre = node.querySelector('.chat-diff');
  const toggleBtn = node.querySelector('.chat-diff-all');
  assert.ok(pre && toggleBtn, 'large diff renders expand button');
  assert.equal(pre.children.length, 200, 'initial diff render caps at 200 DOM lines');
  assert.equal(toggleBtn.getAttribute('aria-expanded'), 'false');
  toggleBtn.click();
  assert.equal(pre.children.length, lines.length, 'clicking expand mounts all diff lines');
  assert.equal(toggleBtn.getAttribute('aria-expanded'), 'true');
  // Re-rendering chatToolNode preserves expanded state.
  const rerendered = f.context.chatToolNode(toolItem, f.chat.p, node);
  assert.equal(rerendered.querySelector('.chat-diff').children.length, lines.length);

  // Empty tail poll skips renderPending and renderApprovals.
  f.setPage(rows(3));
  await f.chat.load('latest');
  f.chat.setActive(true);
  await new Promise(setImmediate);
  f.chat.approvalsLoaded = true;
  let pendingCalls = 0, approvalCalls = 0;
  f.chat.renderPending = () => { pendingCalls++; };
  f.chat.renderApprovals = () => { approvalCalls++; };
  await f.chat.load('tail');
  assert.equal(pendingCalls, 0, 'empty tail poll skips renderPending');
  assert.equal(approvalCalls, 0, 'empty tail poll skips renderApprovals');

  // ResizeObserver self-resize echo on this.dock does not schedule a second resizeInput pass.
  f.context.getComputedStyle = () => ({ paddingBottom: '0px' });
  Object.defineProperty(f.chat.el, 'clientWidth', { get: () => 800, configurable: true });
  Object.defineProperty(f.chat.el, 'clientHeight', { get: () => 600, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { get: () => 400, configurable: true });
  Object.defineProperty(f.chat.input, 'offsetHeight', { get: () => 56, configurable: true });
  Object.defineProperty(f.chat.input, 'clientHeight', { get: () => 56, configurable: true });
  Object.defineProperty(f.chat.input, 'scrollHeight', { get: () => 92, configurable: true });
  Object.defineProperty(f.chat.composer, 'scrollHeight', { get: () => 96, configurable: true });
  Object.defineProperty(f.chat.attention, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.navigation.el, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.dockStatus, 'scrollHeight', { get: () => 0, configurable: true });
  f.chat.input.value = 'line1\nline2';
  f.chat.resizeInput();
  let scheduled = 0;
  const origSchedule = f.chat.scheduleResizeInput.bind(f.chat);
  f.chat.scheduleResizeInput = (...args) => { scheduled++; return origSchedule(...args); };
  f.chat.resizeObserver.fn([{ target: f.chat.dock }]);
  assert.equal(scheduled, 0, 'self-triggered dock resize echo does not schedule redundant resizeInput');
});

test('r10-web-dlv-04: AgentChat gates composer-draft on presence transitions and defers caret-only saves to blur', async t => {
  const f = fixture(t);
  f.setPage(rows(2));
  await f.chat.load('latest');
  let draftEvents = 0;
  f.bus.on('composer-draft', () => draftEvents++);
  f.chat.input.value = 'a';
  f.dispatch(f.chat.input, 'input', { inputType: 'insertText' });
  assert.equal(draftEvents, 1, 'empty -> non-empty emits composer-draft once');
  f.chat.input.value = 'ab';
  f.dispatch(f.chat.input, 'input', { inputType: 'insertText' });
  f.chat.input.value = 'abc';
  f.dispatch(f.chat.input, 'input', { inputType: 'insertText' });
  assert.equal(draftEvents, 1, 'non-empty -> non-empty keystrokes do not spam composer-draft');
  f.chat.saveDraft();
  const timersBeforeSelect = f.timers.size;
  f.chat.input.selectionStart = 1;
  f.dispatch(f.chat.input, 'select');
  assert.equal(f.timers.size, timersBeforeSelect, 'caret-only select does not schedule a 250ms draft write timer');
  f.dispatch(f.chat.input, 'blur');
  const saved = delivery.loadDrafts(f.storage, f.chat.draftStoreKey).get(f.chat.draftID);
  assert.equal(saved?.caret, 1, 'blur flushes dirty caret position');
  f.chat.input.value = '';
  f.dispatch(f.chat.input, 'input', { inputType: 'deleteContentBackward' });
  assert.equal(draftEvents, 2, 'non-empty -> empty emits composer-draft once');
});

test('Markdown tables render tiered data-fit/data-chip and TSV copy button with zero leaked timers', async t => {
  const f = fixture(t);
  const md = [
    '| 负责人 | 未命中行 (占比) | 状态 | 这是一个非常非常长的表头描述字段说明 |',
    '| --- | --- | --- | --- |',
    '| alex.chen.1027 (陈明) | 2,599 行 (43.4%) | `1.0.248` | 在 `codex/example-audience-tag-raw` 中统计 |',
  ].join('\n');
  f.setPage([{ id: 'row:table', offset: 100, type: 'message', role: 'assistant', cwd: '/fixture', text: md }]);
  await f.chat.load('latest');
  const wrap = f.chat.list.querySelector('.sv-table-wrap');
  const scroll = wrap?.querySelector('.sv-table-scroll');
  const table = scroll?.querySelector('table.sv-table');
  const copyBtn = wrap?.querySelector('.sv-table-copy');
  assert.ok(wrap && scroll && table && copyBtn, 'table card wraps scroll container and sibling copy button');
  assert.equal(table.contains(copyBtn), false, 'copy button sits outside <table> so cell selection excludes it');

  const ths = table.querySelectorAll('th');
  assert.equal(ths[0].matches('[data-fit]'), true);
  assert.equal(ths[1].matches('[data-fit]'), true);
  assert.equal(ths[2].matches('[data-fit]'), true);
  assert.equal(ths[3].matches('[data-fit]'), false, 'long header must not get data-fit');

  const tds = table.querySelectorAll('td');
  assert.equal(tds[0].matches('[data-fit]'), false);
  assert.equal(tds[1].matches('[data-fit]'), false);
  assert.equal(tds[2].matches('[data-fit]'), true);
  assert.equal(tds[2].querySelector('code').matches('[data-chip]'), true);
  assert.equal(tds[3].querySelector('code').matches('[data-chip]'), false);

  const timersBefore = f.timers.size;
  copyBtn.click();
  assert.equal(f.timers.size, timersBefore, 'table TSV copy leaves zero timers');
  assert.equal(f.copied.at(-1), [
    '负责人\t未命中行 (占比)\t状态\t这是一个非常非常长的表头描述字段说明',
    'alex.chen.1027 (陈明)\t2,599 行 (43.4%)\t1.0.248\t在 codex/example-audience-tag-raw 中统计',
  ].join('\n'));
});

test('chat-sticky-bottom-resize-images: clientWidth-only resize pins bottom, capturing load/error coalesces microtask after target mutations, and no-op height swaps do not arm ignoreNextDockResize', async t => {
  const f = fixture(t);
  f.setPage(rows(3));
  await f.chat.load('latest');
  f.chat.active = true;
  f.chat.stuck = true;
  f.chat.mode = 'latest';
  f.context.getComputedStyle = () => ({ paddingBottom: '0px' });

  let elWidth = 900, elHeight = 700, scrollerHeight = 500, inputClient = 52, inputScroll = 52;
  Object.defineProperty(f.chat.el, 'clientWidth', { get: () => elWidth, configurable: true });
  Object.defineProperty(f.chat.el, 'clientHeight', { get: () => elHeight, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { get: () => scrollerHeight, configurable: true });
  Object.defineProperty(f.chat.input, 'offsetHeight', { get: () => inputClient, configurable: true });
  Object.defineProperty(f.chat.input, 'clientHeight', { get: () => inputClient, configurable: true });
  Object.defineProperty(f.chat.input, 'scrollHeight', { get: () => inputScroll, configurable: true });
  Object.defineProperty(f.chat.composer, 'scrollHeight', { get: () => 96, configurable: true });
  Object.defineProperty(f.chat.attention, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.navigation.el, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.dockStatus, 'scrollHeight', { get: () => 0, configurable: true });

  let bottoms = 0;
  const order = [];
  const origBottom = f.chat.bottom.bind(f.chat);
  f.chat.bottom = () => { bottoms++; order.push('bottom'); origBottom(); };

  // 1. No-op empty height swap ('' -> 'auto' with nextInputHeight === prevInputClient === 52) MUST NOT arm ignoreNextDockResize!
  f.chat.input.value = '';
  f.chat.input.style.height = '';
  f.chat.resizeInput();
  assert.equal(f.chat.input.style.height, 'auto');
  assert.equal(f.chat.ignoreNextDockResize, false, "no-op '' -> 'auto' does not arm ignoreNextDockResize");

  // No-op '52px' -> 'auto' when height is already 52 also MUST NOT arm ignoreNextDockResize!
  f.chat.input.style.height = '52px';
  f.chat.resizeInput();
  assert.equal(f.chat.input.style.height, 'auto');
  assert.equal(f.chat.ignoreNextDockResize, false, "no-op '52px' -> 'auto' does not arm ignoreNextDockResize");

  // Consequently, a real subsequent dock resize is NOT swallowed.
  let scheduled = 0;
  const origSchedule = f.chat.scheduleResizeInput.bind(f.chat);
  f.chat.scheduleResizeInput = (...args) => { scheduled++; return origSchedule(...args); };
  f.chat.resizeObserver.fn([{ target: f.chat.dock }]);
  assert.equal(scheduled, 1, 'real dock resize after no-op height swap is not swallowed');

  // 2. clientWidth-only resize (scrollerHeight unchanged) re-pins sticky-bottom.
  bottoms = 0;
  elWidth = 620;
  f.chat.resizeInput();
  assert.equal(bottoms, 1, 'width-only resize restores sticky-bottom');

  // 3. Capturing load & error listeners on this.list coalesce into 1 microtask AFTER target-phase mutations, with 0 timers/rAFs.
  bottoms = 0;
  order.length = 0;
  const img1 = f.context.h('img', { src: '/a.png' });
  const img2 = f.context.h('img', { src: '/b.png' });
  const btn = f.context.h('button.chat-image-thumb', img1, img2);
  f.chat.list.append(btn);
  img2.addEventListener('error', () => {
    btn.classList.add('chat-image-failed');
    order.push('failed-mutation');
  });
  const timersBefore = f.timers.size;
  f.dispatch(img1, 'load');
  f.dispatch(img2, 'error');
  assert.equal(bottoms, 0, 'image settle defers bottom() to microtask');
  assert.equal(f.timers.size, timersBefore, 'zero timers created by image settle');
  await Promise.resolve();
  assert.equal(bottoms, 1, 'multiple load/error events coalesce into a single bottom() call');
  assert.deepEqual(order, ['failed-mutation', 'bottom'], 'bottom() runs after target-phase .chat-image-failed mutation');

  // Detached (stuck=false) and history mode do not snap to bottom on image load.
  bottoms = 0;
  f.chat.stuck = false;
  f.dispatch(img1, 'load');
  await Promise.resolve();
  assert.equal(bottoms, 0);
  f.chat.stuck = true;
  f.chat.mode = 'history';
  f.dispatch(img1, 'load');
  await Promise.resolve();
  assert.equal(bottoms, 0);
});

test('composer-min-height-poisoning: AgentChat measures minInputHeight only when empty (clamped by clientHeight) so wrapped single-line drafts shrink on backspace', async t => {
  const f = fixture(t);
  f.setPage(rows(2));
  await f.chat.load('latest');
  f.chat.active = true;
  f.context.getComputedStyle = () => ({ paddingBottom: '0px' });

  let inputClient = 52, inputScroll = 140;
  const heightWrites = [];
  let heightVal = '';
  Object.defineProperty(f.chat.input.style, 'height', {
    get: () => heightVal,
    set: (v) => { heightVal = v; heightWrites.push(v); if (v === 'auto') inputClient = Math.min(inputScroll, 52); else if (v.endsWith('px')) inputClient = parseFloat(v); },
    configurable: true,
  });
  Object.defineProperty(f.chat.el, 'clientWidth', { get: () => 500, configurable: true });
  Object.defineProperty(f.chat.el, 'clientHeight', { get: () => 700, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { get: () => 500, configurable: true });
  Object.defineProperty(f.chat.input, 'offsetHeight', { get: () => inputClient, configurable: true });
  Object.defineProperty(f.chat.input, 'clientHeight', { get: () => inputClient, configurable: true });
  Object.defineProperty(f.chat.input, 'scrollHeight', { get: () => inputScroll, configurable: true });
  Object.defineProperty(f.chat.composer, 'scrollHeight', { get: () => 96, configurable: true });
  Object.defineProperty(f.chat.attention, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.navigation.el, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.dockStatus, 'scrollHeight', { get: () => 0, configurable: true });

  // 1. Restored wrapped single-line draft (no newlines, scrollHeight=140) must NOT poison minInputHeight.
  f.chat.minInputHeight = 0;
  f.chat.input.value = 'a'.repeat(180);
  f.chat.resizeInput();
  assert.equal(f.chat.input.style.height, '140px');
  assert.equal(f.chat.minInputHeight, 0, 'non-empty wrapped single-line text never sets minInputHeight');

  // Deleting text shrinks back to 1-line 52px (not stuck at 140px).
  f.chat.input.value = 'short';
  inputScroll = 52;
  f.chat.inputMayShrink = true;
  f.chat.resizeInput();
  assert.equal(f.chat.input.style.height, '52px', 'wrapped single-line draft shrinks cleanly on backspace');
  assert.equal(f.chat.minInputHeight, 0);

  // 2. Empty input with wrapped placeholder (clientHeight=52, scrollHeight=84) clamps minInputHeight to 52.
  f.chat.input.value = '';
  inputScroll = 84;
  f.chat.resizeInput();
  assert.equal(f.chat.minInputHeight, 52, 'empty measurement clamps scrollHeight with clientHeight');

  // 3. Subsequent short single-line backspace uses fast path without height='auto' reflow.
  f.chat.input.value = 'line1\nline2';
  inputScroll = 84;
  f.chat.resizeInput();
  assert.equal(f.chat.input.style.height, '84px');
  f.chat.input.value = 'hello';
  inputScroll = 52;
  f.chat.inputMayShrink = true;
  f.chat.resizeInput();
  assert.equal(f.chat.input.style.height, '52px');
  heightWrites.length = 0;
  f.chat.input.value = 'hell';
  f.chat.inputMayShrink = true;
  f.chat.resizeInput();
  assert.equal(heightWrites.includes('auto'), false, '1-line fast path avoids height=auto reflow after valid empty measurement');
});

test('s5 polish (Items 2, 4, 5, 6): plan marks, zero-timer copy feedback, SVG chevrons, delegated disclosure keyboard nav, and floating jump', async t => {
  const f = fixture(t);
  f.context.icon = (name, cls = '') => f.context.h('span', { class: cls ? `i ${cls}` : 'i', dataset: { icon: name } });
  const planTool = {
    id: 'plan-1', call: 'plan-1', offset: 10, type: 'tool', name: 'update_plan',
    text: JSON.stringify({
      plan: [
        { step: 'Design spec', status: 'completed' },
        { step: 'Implement changes', status: 'in_progress' },
        { step: 'Verify tests', status: 'pending' },
      ],
    }),
  };
  const runningTool = { id: 'web-1', call: 'web-1', offset: 20, type: 'tool', name: 'web_search', text: JSON.stringify({ query: 'argo' }) };
  const doneTool = { id: 'web-2', call: 'web-2', offset: 30, type: 'tool', name: 'web_search', text: JSON.stringify({ query: 'done' }) };
  const doneRes = { id: 'res-2', call: 'web-2', offset: 35, type: 'result', text: '' };
  const msg = { id: 'm-copy', offset: 40, type: 'message', role: 'assistant', cwd: '/fixture', text: 'Answer\n\n```js\nconst a = 1;\n```\n\n| K | V |\n| --- | --- |\n| x | 1 |' };
  f.setPage([rows(1)[0], runningTool, doneTool, doneRes, planTool, msg]);
  await f.chat.load('latest');
  f.chat.setActive(true);
  await f.chat.poll();
  for (let turn = 0; turn < 4; turn++) await Promise.resolve();

  // Item 6: floating .chat-jump is mounted inside this.stage (not direct child of this.el) and contains chevronDown.
  assert.equal(f.chat.jump.parentNode, f.chat.stage, 'floating .chat-jump mounts inside .chat-stage');
  assert.equal(f.chat.jump.querySelector('[data-icon="chevronDown"]') !== null || f.chat.jump.children.length >= 1, true);

  // Item 2: plan renders SVG circleCheckSoft + .chat-plan-dot (zero raw Unicode checkmarks).
  const planDetails = [...f.chat.list.querySelectorAll('.chat-tool')].find((d) => d.dataset.tool === 'plan');
  assert.ok(planDetails);
  planDetails.open = true;
  f.dispatch(planDetails, 'toggle');
  const planLis = planDetails.querySelectorAll('.chat-plan li');
  assert.equal(planLis.length, 3);
  assert.equal(planLis[0].querySelector('.chat-plan-mark').getAttribute('aria-label'), '已完成');
  assert.equal(planLis[0].querySelector('[data-icon="circleCheckSoft"]') !== null, true);
  assert.equal(planLis[1].querySelector('.chat-plan-mark').getAttribute('aria-label'), '进行中');
  assert.ok(planLis[1].querySelector('.chat-plan-dot'));
  assert.equal(planLis[2].querySelector('.chat-plan-mark').getAttribute('aria-label'), '未开始');
  assert.ok(planLis[2].querySelector('.chat-plan-dot'));
  assert.doesNotMatch(planDetails.textContent, /[✓◉○]/);

  // Item 5: activity running indicator, tool chevrons, status pills, empty pending dataset, and delegated keyboard nav.
  const act = f.chat.list.querySelector('.chat-process');
  assert.equal(act.dataset.running, 'true');
  assert.ok(act.querySelector('.chat-process-dot'));
  const actSummary = act.children[0];
  actSummary.focus();
  // ArrowRight expands collapsed activity and triggers toggle.
  assert.equal(act.open, undefined);
  f.dispatch(actSummary, 'keydown', { key: 'ArrowRight' });
  assert.equal(act.open, true);
  // Second ArrowRight moves focus into first visible child tool summary.
  f.dispatch(actSummary, 'keydown', { key: 'ArrowRight' });
  const toolDetails = [...act.querySelectorAll('.chat-tool')];
  assert.equal(toolDetails.length, 2);
  const s0 = toolDetails[0].children[0];
  const s1 = toolDetails[1].children[0];
  assert.equal(f.document.activeElement, s0);
  assert.ok(s0.querySelector('.chat-tool-chevron'), 'tool summary starts with SVG chevron');
  assert.ok(s0.querySelector('.chat-tool-running'), 'in-flight tool renders running pill');
  assert.equal(s1.querySelector('.chat-tool-done').textContent, '已返回');
  // ArrowRight on collapsed running tool expands it and mounts .chat-tool-empty[data-pending="true"].
  f.dispatch(s0, 'keydown', { key: 'ArrowRight' });
  assert.equal(toolDetails[0].open, true);
  assert.equal(toolDetails[0].querySelector('.chat-tool-empty').dataset.pending, 'true');
  // Escape inside open tool collapses it and restores focus to its summary.
  const emptyP = toolDetails[0].querySelector('.chat-tool-empty');
  f.dispatch(emptyP, 'keydown', { key: 'Escape' });
  assert.equal(toolDetails[0].open, false);
  assert.equal(f.document.activeElement, s0);
  // ArrowDown / ArrowUp / Home / End traverse visible summaries in turn body.
  f.dispatch(s0, 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, s1);
  f.dispatch(s1, 'keydown', { key: 'ArrowRight' });
  assert.equal(toolDetails[1].open, true);
  assert.equal(toolDetails[1].querySelector('.chat-tool-empty').dataset.pending, 'false');
  f.dispatch(s1, 'keydown', { key: 'Home' });
  assert.equal(f.document.activeElement, actSummary);
  f.dispatch(actSummary, 'keydown', { key: 'End' });
  assert.equal(f.document.activeElement, planDetails.children[0]);
  // ArrowLeft on collapsed child summary jumps focus to parent disclosure summary.
  s0.focus();
  f.dispatch(s0, 'keydown', { key: 'ArrowLeft' });
  assert.equal(f.document.activeElement, actSummary);
  // ArrowLeft on open activity collapses it.
  f.dispatch(actSummary, 'keydown', { key: 'ArrowLeft' });
  assert.equal(act.open, false);

  // Item 4: zero-timer copy feedback on .chat-copy, .sv-copy, .sv-table-copy.
  const asst = f.chat.list.querySelector('.chat-message[data-role="assistant"]');
  const copyButtons = [
    asst.querySelector('.chat-copy'),
    asst.querySelector('.sv-copy'),
    asst.querySelector('.sv-table-copy'),
  ];
  const timersBefore = f.timers.size;
  for (const btn of copyButtons) {
    assert.ok(btn);
    btn.click();
    await Promise.resolve();
    await Promise.resolve();
    assert.equal(f.timers.size, timersBefore, 'copy feedback adds zero timers');
    assert.equal(btn.dataset.copied, 'true');
    f.dispatch(btn, 'animationend', { animationName: 'chat-copy-hold' });
    assert.equal(btn.dataset.copied, undefined);
  }
});

test('item-8: sealed-prefix Markdown memoization (tables, quotes, inline images, cwd change, find marks) and diffView expand/collapse node preservation', async t => {
  const f = fixture(t);
  f.context.chatImageURL = ({ path }) => `/api/chat-img?path=${encodeURIComponent(path)}`;
  f.context.isImage = (p) => /\.(png|jpe?g|webp|gif)$/i.test(p);

  // 1. Streaming multi-block message: sealed prefix nodes keep exact DOM identity; table extends without blank line then seals after blank line; quotes stay isolated; inline images replay gallery & inlinePaths.
  const baseMsg = {
    id: 'a-stream', offset: 100, type: 'message', role: 'assistant', cwd: '/fixture',
    text: '# Intro\n\n> quoted **line**\n\nSee ![one](docs/one.png)\n\n| K | V |\n| --- | --- |\n| a | 1 |',
    images: [{ path: 'docs/one.png' }, { path: 'docs/extra.png' }],
  };
  f.setPage([baseMsg]);
  await f.chat.load('latest');
  const article = f.chat.list.querySelector('.chat-message[data-role="assistant"]');
  const body = article.querySelector('.sv-text');
  assert.equal(body.childNodes.length, 4, 'heading, quote, image para, table');
  const [h0, q0, p0, tbl0] = [...body.childNodes];
  // docs/one.png is inlined so only docs/extra.png appears in trailing bar.
  assert.equal(article.querySelectorAll('.chat-message-images button.chat-image-thumb').length, 1);

  // Chunk 2: append another row to table WITHOUT a blank line -> heading/quote/image para reused by identity, table re-parsed with 2 rows!
  const chunk2 = { ...baseMsg, text: `${baseMsg.text}\n| b | 2 |` };
  f.setPage([chunk2]);
  await f.chat.load('latest');
  assert.equal(body.childNodes[0], h0, 'sealed heading DOM node reused by identity');
  assert.equal(body.childNodes[1], q0, 'sealed quote DOM node reused by identity');
  assert.equal(body.childNodes[2], p0, 'sealed inline-image paragraph DOM node reused by identity');
  assert.notEqual(body.childNodes[3], tbl0, 'unsealed table re-parsed when row added without blank line');
  assert.equal(body.childNodes[3].querySelectorAll('tbody tr').length, 2);
  // Replayed inlinePaths still deduplicates docs/one.png from trailing extra bar!
  assert.equal(article.querySelectorAll('.chat-message-images button.chat-image-thumb').length, 1);
  // Shared gallery still contains both inline image + extra image!
  assert.equal(article._msgGallery.length, 2);

  // Chunk 3: blank line + trailing paragraph seals the 2-row table!
  const tbl2 = body.childNodes[3];
  const chunk3 = { ...baseMsg, text: `${chunk2.text}\n\nTail paragraph` };
  f.setPage([chunk3]);
  await f.chat.load('latest');
  assert.equal(body.childNodes[3], tbl2, 'table reused on suffix match and now sealed by blank line');
  assert.ok(article._mdCache[3].sealedEnd > 0, 'table cache entry upgraded to fast-sealed');

  // Chunk 4: extending trailing paragraph reuses all 4 preceding blocks including sealed table.
  const chunk4 = { ...baseMsg, text: `${chunk3.text} more words` };
  f.setPage([chunk4]);
  await f.chat.load('latest');
  assert.equal(body.childNodes[0], h0);
  assert.equal(body.childNodes[1], q0);
  assert.equal(body.childNodes[2], p0);
  assert.equal(body.childNodes[3], tbl2);
  assert.equal(body.childNodes[4].textContent, 'Tail paragraph more words');

  // Chunk 5: cwd change invalidates _mdCacheKey so relative links/images rebuild cleanly.
  const chunk5 = { ...chunk4, cwd: '/other-repo', text: `${chunk4.text}!` };
  f.setPage([chunk5]);
  await f.chat.load('latest');
  assert.notEqual(body.childNodes[0], h0, 'cwd change invalidates memoized prefix cache');

  // 2. diffView expand/collapse preserves first 200 DOM line nodes without replacing them.
  const bigDiff = ['@@ -1,1 +1,250 @@', ...Array.from({ length: 250 }, (_, i) => `+line ${i}`)].join('\n');
  const editItem = tools.toolPresentation({ id: 'diff-1', type: 'tool', name: 'Edit', text: JSON.stringify({ file_path: '/fixture/a.js', patch: bigDiff }) }, { output: 'ok' });
  const editNode = f.context.chatToolNode(editItem, f.chat.p);
  editNode.open = true;
  f.dispatch(editNode, 'toggle');
  const pre = editNode.querySelector('.chat-diff');
  const btn = editNode.querySelector('.chat-diff-all');
  assert.equal(pre.childNodes.length, 200);
  const first200 = [...pre.childNodes];
  btn.click();
  assert.equal(pre.childNodes.length, 251);
  for (let i = 0; i < 200; i++) assert.equal(pre.childNodes[i], first200[i], `line ${i} node identity preserved on expand`);
  btn.click();
  assert.equal(pre.childNodes.length, 200);
  for (let i = 0; i < 200; i++) assert.equal(pre.childNodes[i], first200[i], `line ${i} node identity preserved on collapse`);
});

test('item-9: keystroke resizeInput skips rail.onResize() when container geometry is unchanged and inactive ResizeObserver returns early', async t => {
  const f = fixture(t);
  f.setPage(rows(3));
  await f.chat.load('latest');
  f.chat.active = true;
  f.context.getComputedStyle = () => ({ paddingBottom: '0px' });

  let elWidth = 800, elHeight = 700, scrollerHeight = 500, inputHeight = 52;
  let jumpReads = 0;
  Object.defineProperty(f.chat.jump, 'offsetHeight', { get: () => { jumpReads++; return 30; }, configurable: true });
  Object.defineProperty(f.chat.el, 'clientWidth', { get: () => elWidth, configurable: true });
  Object.defineProperty(f.chat.el, 'clientHeight', { get: () => elHeight, configurable: true });
  Object.defineProperty(f.chat.scroller, 'clientHeight', { get: () => scrollerHeight, configurable: true });
  Object.defineProperty(f.chat.input, 'offsetHeight', { get: () => inputHeight, configurable: true });
  Object.defineProperty(f.chat.input, 'clientHeight', { get: () => inputHeight, configurable: true });
  Object.defineProperty(f.chat.input, 'scrollHeight', { get: () => inputHeight, configurable: true });
  Object.defineProperty(f.chat.composer, 'scrollHeight', { get: () => 96, configurable: true });
  Object.defineProperty(f.chat.attention, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.navigation.el, 'offsetHeight', { get: () => 0, configurable: true });
  Object.defineProperty(f.chat.dockStatus, 'scrollHeight', { get: () => 0, configurable: true });

  let railResizes = 0;
  f.chat.rail.onResize = () => { railResizes++; };
  f.chat.rail.preview.hidden = true;

  // Initial layout triggers rail.onResize() once; never reads jump.offsetHeight.
  f.chat.resizeInput();
  assert.equal(railResizes, 1);
  assert.equal(jumpReads, 0, 'floating jump pill offsetHeight is never read in resizeInput');

  // Typing keystrokes with unchanged container/scroller geometry calls rail.onResize() 0 times.
  railResizes = 0;
  for (const text of ['h', 'he', 'hel', 'hell', 'hello']) {
    f.chat.input.value = text;
    f.chat.resizeInput();
  }
  assert.equal(railResizes, 0, 'keystrokes with stable geometry trigger 0 rail.onResize() calls');

  // Resizing container height or width calls rail.onResize() once.
  elHeight = 620;
  f.chat.resizeInput();
  assert.equal(railResizes, 1);

  // Inactive ResizeObserver callback does not schedule resizeInput.
  let scheduled = 0;
  f.chat.scheduleResizeInput = () => { scheduled++; };
  f.chat.active = false;
  f.chat.resizeObserver.fn([{ target: f.chat.el }]);
  assert.equal(scheduled, 0, 'inactive ResizeObserver does not schedule resizeInput');
});
