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
  const activity = f.chat.list.querySelector('.chat-activity'); activity.open = true;
  const run = f.chat.list.querySelector('.chat-tool'); run.open = true; f.dispatch(run, 'toggle');
  const tools = run.querySelectorAll('.chat-tool'), tool = tools[1]; tool.open = true; f.dispatch(tool, 'toggle');
  const box = tool.querySelector('[data-output="output"]'), all = box.querySelector('.chat-output-all'), pre = box.querySelector('pre');
  all.click(); pre.scrollTop = 123; pre.scrollLeft = 17; all.focus();
  assert.ok(f.document.activeElement === all, 'the visible output control is focused before reloading');
  f.resetCounts(); f.setPage(items); await f.chat.load('latest');
  assert.equal(f.chat.list.querySelector('.chat-activity'), activity); assert.equal(activity.open, true);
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
  const activity = f.chat.list.querySelector('.chat-activity');
  const readsDetails = activity.querySelector('.chat-tool');
  assert.equal(readsDetails.dataset.tool, 'reads');
  assert.equal(readsDetails.chatFilled, undefined);
  assert.equal(readsDetails.querySelector('.chat-tool-failure'), null);

  // Growing a collapsed reads group updates summary and failure badge in place without mounting children.
  const grown = [...initial, ...makeRead(2, true)];
  f.setPage(grown); await f.chat.load('latest');
  assert.equal(activity.querySelector('.chat-tool'), readsDetails, 'collapsed reads group container is reused in place');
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
  assert.equal(activity.querySelector('.chat-tool'), readsDetails, 'expanded reads group container stays mounted');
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
