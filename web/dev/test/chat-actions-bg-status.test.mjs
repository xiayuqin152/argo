// Tests for:
// 1. Atomic .chat-message-actions hover/focus/copied visibility, [copy, quote] order,
//    WebKit SVG visibility guard (without breaking keyboard focusability), and zero-jump rhythm.
// 2. Background activity visibility (.chat-bg-status) in Chat UI for managed & unmanaged
//    agents (background shells/commands, workflows, and subagents) + bg-commands host routing.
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
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { bgRows } from '../../js/bg-commands-model.js';

const readWeb = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};

const util = readWeb('js/util.js');
const helpers = unmodule(slice(util, 'export function h(', '// put(el,'))
  + slice(util, 'function listen(', '\nconst OPAQUE')
  + unmodule(slice(util, 'export class Emitter', '\nexport const bus'));

function chatFixture(t, { managed = true, engine = 'claude', hostID = 'host-1', label = 'My Agent' } = {}) {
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
  const copied = [], openedBg = [], focusCalls = [];
  let clockID = 0;

  class Observer {
    constructor(fn) { this.fn = fn; observers.add(this); }
    observe() {}
    disconnect() { observers.delete(this); }
  }

  const run = managed ? 'run-bg-1' : '';
  const cards = new Map();
  if (managed) cards.set(run, { run, engine, state: 'done', title: label });

  let chatPage = {
    identity: { ...(managed ? { run } : {}), engine, session: 'sess-bg-1' },
    source: 'src-bg-1',
    items: [
      { id: 'u1', offset: 0, type: 'message', role: 'user', text: 'Run build in background' },
      { id: 'a1', offset: 100, type: 'message', role: 'assistant', text: 'First progress line.' },
      { id: 'a2', offset: 200, type: 'message', role: 'assistant', text: 'Second progress line.' },
    ],
    start: 0,
    end: 300,
    newer: false,
  };

  const api = {
    async terminalChat(id, query = {}) {
      if (query.identity) return { identity: chatPage.identity, end: chatPage.end };
      if ('after' in query) return structuredClone({ ...chatPage, items: [], start: chatPage.end });
      return structuredClone(chatPage);
    },
    async agentApprovals() { return { items: [] }; },
  };

  const context = vm.createContext({
    ...dom, ...delivery, ...receipts, ...ime, ...tools, ...quotes, ...railModel,
    ChatWindow, parseMarkdown, chatSourceFile, messageQuote, MAX_CODE_CONTEXTS,
    console, AbortController, TextEncoder, URL,
    IntersectionObserver: Observer, ResizeObserver: Observer,
    activeHostID: () => hostID, visiblePane: () => true, apiFor: () => api,
    approvalSnapshotVersion: () => 0,
    app: { wsId: 'ws-1', home: '/home/dev', agents: { bound: () => cards } },
    isMac: false, asset: (v) => v,
    setTimeout: (fn) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => timers.delete(id),
    requestAnimationFrame: (fn) => { const id = ++clockID; frames.set(id, fn); return id; },
    cancelAnimationFrame: (id) => frames.delete(id),
    openLocalPath() {}, openExternal() {},
    copyText: (text, msg) => { copied.push({ text, msg }); return true; },
    toast() {},
  });

  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter();globalThis.icon = (name, cls = '') => h('span', { className: 'i ' + cls, dataset: { icon: name } });`, context);
  vm.runInContext(unmodule(readWeb('js/session-markdown.js')), context);
  vm.runInContext(unmodule(readWeb('js/agent-chat-tools.js')), context);
  vm.runInContext(unmodule(readWeb('js/agent-chat-navigation.js')), context);
  vm.runInContext(unmodule(readWeb('js/agent-chat-rail.js')), context);
  vm.runInContext(`${unmodule(readWeb('js/agent-chat.js'))}\nglobalThis.AgentChat = AgentChat;`, context);

  const pane = {
    hostID,
    ws: 'ws-1',
    id: 'term-1',
    key: 'terminal:term-1',
    ctx: 'root:/repo',
    agent: managed ? { run, engine } : null,
    info: managed ? { alive: true } : { alive: true, unmanaged: { engine, state: 'done' } },
    label: () => label,
    el: context.h('section'),
    head: context.h('header', context.h('div.acts')),
    host: context.h('div'),
    markSeen() {},
    ensureOpen() {},
    flushOutbox() {},
    refit() {},
    focus() { focusCalls.push(1); },
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);

  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat._loadBgCommandsModule = async () => ({
    openBackground: (r, name, hID) => openedBg.push({ run: r, name, hostID: hID }),
  });

  t.after(() => {
    if (!chat.disposed) chat.dispose();
    assert.equal(timers.size, 0, 'no leaked setTimeout timers after dispose');
    assert.equal(frames.size, 0, 'no leaked rAF frames after dispose');
    assert.equal(observers.size, 0, 'no leaked observers after dispose');
  });

  return {
    ...dom,
    chat,
    pane,
    cards,
    bus: context.bus,
    timers,
    frames,
    copied,
    openedBg,
    focusCalls,
    setPage(p) { chatPage = p; },
  };
}

// ---------------------------------------------------------------------------
// Issue 1: Atomic .chat-message-actions, [copy, quote] order, WebKit SVG guard
// ---------------------------------------------------------------------------

test('Issue 1 CSS: .chat-message-actions hides/shows atomically with WebKit SVG guard, zero hover jump, and touch/reduced-motion rules', () => {
  const css = readWeb('css/agent-chat.css');

  // Atomic hiding on .chat-message-actions itself (never separate opacity: 0 on .chat-copy/.chat-quote).
  assert.match(css, /\.chat-message-actions \{[^}]*min-height:\s*20px;[^}]*margin-top:\s*1px;[^}]*opacity:\s*0;[^}]*pointer-events:\s*none;[^}]*transition:\s*opacity \.14s;/);
  assert.match(css, /\.chat-message:hover > \.chat-message-actions,\s*\.chat-message:focus-within > \.chat-message-actions,\s*\.chat-message-actions:has\(\[data-copied="true"\]\) \{\s*opacity:\s*1;\s*pointer-events:\s*auto;\s*\}/);

  // Neither .chat-quote nor .chat-copy has individual opacity: 0 or separate :hover opacity rules.
  const quoteRule = css.match(/\.chat-message \.chat-quote \{([^}]*)\}/);
  const copyRule = css.match(/\.chat-message \.chat-copy \{([^}]*)\}/);
  assert.ok(quoteRule && copyRule);
  assert.doesNotMatch(quoteRule[1], /\bopacity\s*:/, '.chat-quote must not toggle opacity independently');
  assert.doesNotMatch(copyRule[1], /\bopacity\s*:/, '.chat-copy must not toggle opacity independently');
  assert.doesNotMatch(css, /\.chat-message:hover \.chat-copy\b/, 'no independent .chat-copy hover opacity');
  assert.doesNotMatch(css, /\.chat-message:hover \.chat-quote\b/, 'no independent .chat-quote hover opacity');

  // WebKit composited SVG leak guard lives on SVG children so the <button> stays keyboard-focusable!
  assert.doesNotMatch(css, /\.chat-message-actions \{[^}]*visibility:\s*hidden;/, 'container stays visibility:visible so Tab/.focus() reaches buttons');
  assert.match(css, /\.agent-chat \.chat-message-actions \.chat-copy > svg\.i \{[^}]*visibility:\s*hidden;/);
  assert.match(css, /\.agent-chat \.chat-message:hover > \.chat-message-actions \.chat-copy > svg\.i,\s*\.agent-chat \.chat-message:focus-within > \.chat-message-actions \.chat-copy > svg\.i,\s*\.agent-chat \.chat-message-actions:has\(\[data-copied="true"\]\) \.chat-copy > svg\.i \{[^}]*visibility:\s*visible;/);

  // Tightened vertical rhythm with zero layout shift on hover.
  assert.match(css, /\.chat-turn-body \{[^}]*gap:\s*2px;/);
  assert.match(copyRule[1], /height:\s*20px;/);
  assert.match(quoteRule[1], /height:\s*20px;/);

  // Touch devices (@media (hover: none)) reveal both .chat-message-actions and .sv-table-copy + copy SVG.
  assert.match(css, /@media \(hover: none\) and \(pointer: coarse\) \{[^}]*\.chat-message-actions,\s*\.chat-message \.sv-table-copy \{\s*opacity:\s*1;\s*pointer-events:\s*auto;\s*\}/);
  assert.match(css, /@media \(hover: none\) and \(pointer: coarse\) \{[\s\S]*?\.agent-chat \.chat-message-actions \.chat-copy > svg\.i \{\s*visibility:\s*visible;\s*\}/);

  // Reduced motion disables .chat-message-actions transition, .chat-bg-dot pulse, and .chat-bg-action transition.
  const rmBlock = css.slice(css.indexOf('@media (prefers-reduced-motion: reduce)'));
  assert.match(rmBlock, /\.chat-message-actions,/);
  assert.match(rmBlock, /\.chat-bg-dot,/);
  assert.match(rmBlock, /\.chat-bg-status \.chat-bg-action,/);

  // .chat-bg-action selector must have >= (0,2,0) specificity to override app.css .btn.sm height/padding.
  assert.match(css, /\.chat-bg-status \.chat-bg-action \{[^}]*height:\s*22px;[^}]*padding:\s*0 8px;/);
});

test('Issue 1 DOM: .chat-message-actions orders [copyBtn, quote] for assistant and user messages with zero-timer copy feedback', async (t) => {
  const f = chatFixture(t);
  f.chat.setActive(true);
  await f.chat.load('latest');

  const msgs = f.chat.list.querySelectorAll('.chat-message');
  assert.equal(msgs.length, 3);
  for (const msg of msgs) {
    const actions = msg.querySelector('.chat-message-actions');
    assert.ok(actions);
    assert.equal(actions.children.length, 2);
    assert.equal(actions.children[0].classList.contains('chat-copy'), true, 'copyBtn must be first');
    assert.equal(actions.children[1].classList.contains('chat-quote'), true, 'quote must be second');
  }

  // Click copy on an assistant message: copies raw text, sets data-copied with zero timers, clears on animationend.
  const timersBefore = f.timers.size;
  const copyBtn = msgs[1].querySelector('.chat-copy');
  copyBtn.click();
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(f.copied.length, 1);
  assert.equal(f.copied[0].text, 'First progress line.');
  assert.equal(copyBtn.dataset.copied, 'true');
  assert.equal(f.timers.size, timersBefore, 'copy flash creates zero timers');
  f.dispatch(copyBtn, 'animationend', { animationName: 'chat-copy-hold' });
  assert.equal(copyBtn.dataset.copied, undefined);
});

// ---------------------------------------------------------------------------
// Issue 2: Pure model backgroundActivitySummary(card)
// ---------------------------------------------------------------------------

test('Issue 2 model: backgroundActivitySummary covers background shells, workflows, and subagents cleanly', () => {
  const { backgroundActivitySummary } = receipts;

  // Empty / idle / working without background commands -> null.
  assert.equal(backgroundActivitySummary(null), null);
  assert.equal(backgroundActivitySummary(undefined), null);
  assert.equal(backgroundActivitySummary({ state: 'done', backgroundCommands: 0 }), null);
  assert.equal(backgroundActivitySummary({
    state: 'working',
    backgroundCommands: 0,
    workflows: [{ id: 'w1', name: 'release', status: 'running' }],
    members: [{ id: 'm1', name: 'worker', status: 'active', ended: '' }],
  }), null);

  // Single background command with name (idle/done).
  const oneNamed = backgroundActivitySummary({
    state: 'done',
    backgroundCommands: 1,
    backgroundNames: ['swift test'],
  });
  assert.deepEqual(oneNamed, {
    text: '后台 1 个命令运行中 · swift test',
    title: '后台 1 个命令运行中：swift test',
    bgCount: 1,
    hasWorkflow: false,
    activeMembers: 0,
  });

  // Multiple background commands with names (both <= names.length and > names.length).
  const twoNamed = backgroundActivitySummary({
    state: 'done',
    backgroundCommands: 2,
    backgroundNames: ['make build', 'go test ./...'],
  });
  assert.equal(twoNamed.text, '后台 2 个命令运行中 · make build 等');
  assert.equal(twoNamed.title, '后台 2 个命令运行中：make build、go test ./...');
  assert.equal(twoNamed.bgCount, 2);

  const fourNamed = backgroundActivitySummary({
    state: 'interrupted',
    backgroundCommands: 4,
    backgroundNames: ['cmd1', 'cmd2', 'cmd3'],
  });
  assert.equal(fourNamed.text, '后台 4 个命令运行中 · cmd1 等');
  assert.equal(fourNamed.title, '后台 4 个命令运行中：cmd1、cmd2、cmd3 等');

  // Background commands without names still show count cleanly, even while main turn is working.
  const workingBg = backgroundActivitySummary({
    state: 'working',
    backgroundCommands: 2,
    workflows: [{ id: 'w1', name: 'release', status: 'running' }],
    members: [{ id: 'm1', name: 'sub', status: 'active' }],
  });
  assert.deepEqual(workingBg, {
    text: '后台 2 个命令运行中',
    title: '后台 2 个命令运行中',
    bgCount: 2,
    hasWorkflow: false,
    activeMembers: 0,
  });

  // Idle main turn with running workflow + workflow-owned active member does not double-count members.
  const wfOnly = backgroundActivitySummary({
    state: 'done',
    workflows: [
      { id: 'w0', name: 'old', status: 'completed', phase: 2, phases: ['A', 'B'] },
      { id: 'w1', name: 'release', status: 'running', phase: 2, phases: ['Build', 'Sign'], done: 1, agents: 2 },
    ],
    members: [
      { id: 'm1', name: 'signer', status: 'active', workflow: 'w1', ended: '0001-01-01T00:00:00Z' },
    ],
  });
  assert.equal(wfOnly.bgCount, 0);
  assert.equal(wfOnly.hasWorkflow, true);
  assert.equal(wfOnly.activeMembers, 1);
  assert.equal(wfOnly.text, '后台工作流 release（阶段 2/2 Sign）运行中');
  assert.equal(wfOnly.title, '工作流 release · 阶段 2/2 Sign · 1/2');

  // Idle main turn with standalone active non-task subagents (ignoring task-backed and ended members).
  const subagents = backgroundActivitySummary({
    state: 'done',
    members: [
      { id: 'm1', name: 'reviewer', status: 'active', ended: '' },
      { id: 'm2', name: 'verifier', status: 'running', ended: '0001-01-01T00:00:00Z' },
      { id: 'm3', name: 'done-one', status: 'active', ended: '2026-12-09T10:00:00Z' },
      { id: 'm4', name: 'complete-one', status: 'complete', ended: '' },
      { id: 'm5', name: 'task-worker', status: 'working', task: { id: 't1' }, ended: '' },
    ],
  });
  assert.deepEqual(subagents, {
    text: '2 个后台子 Agent 运行中',
    title: '2 个后台子 Agent 运行中：reviewer、verifier',
    bgCount: 0,
    hasWorkflow: false,
    activeMembers: 2,
  });

  // Dead / exited / released cards must never show stale background status.
  for (const deadCard of [
    { state: 'exited', backgroundCommands: 2, backgroundNames: ['go test ./...'] },
    { state: 'closed', backgroundCommands: 1 },
    { state: 'dead', backgroundCommands: 1 },
    { state: 'done', exited: true, backgroundCommands: 1, backgroundNames: ['make build'] },
    { state: 'done', released: true, backgroundCommands: 1, backgroundNames: ['make build'] },
    { state: 'done', alive: false, backgroundCommands: 1 },
    { state: 'done', exitCode: 0, backgroundCommands: 1, workflows: [{ id: 'w1', name: 'ci', status: 'running' }] },
    { state: 'done', exitCode: 137, members: [{ id: 'm1', name: 'sub', status: 'active' }] },
  ]) {
    assert.equal(backgroundActivitySummary(deadCard), null, `dead card must yield null: ${JSON.stringify(deadCard)}`);
  }

  // Interrupted (still-alive) turn with active background commands still reports them.
  const interruptedBg = backgroundActivitySummary({
    state: 'done',
    status: 'stopped',
    interrupted: true,
    backgroundCommands: 1,
    backgroundNames: ['npm run dev'],
  });
  assert.equal(interruptedBg?.text, '后台 1 个命令运行中 · npm run dev');
});

// ---------------------------------------------------------------------------
// Issue 2: AgentChat .chat-bg-status live UI wiring (managed & unmanaged)
// ---------------------------------------------------------------------------

test('Issue 2 UI (managed): .chat-bg-status tracks background shells while done and working, wires 查看后台, and hides when finished or dead', async (t) => {
  const f = chatFixture(t, { managed: true, hostID: 'remote-sg', label: 'Release Agent' });
  f.chat.setActive(true);
  await f.chat.load('latest');

  // Initially hidden when no background commands.
  assert.equal(f.chat.bgStatus.hidden, true);
  assert.equal(f.chat.bgActionBtn.hidden, true);

  // Background command starts while main turn is done -> visible via agents bus event.
  f.cards.set('run-bg-1', {
    run: 'run-bg-1',
    engine: 'claude',
    state: 'done',
    title: 'Release Agent',
    backgroundCommands: 1,
    backgroundNames: ['Monitor GitHub Actions release'],
  });
  f.bus.emit('agents', { wsID: 'ws-1', hostID: 'remote-sg' });
  assert.equal(f.chat.runStatus.hidden, true, 'main run bar stays hidden when turn is done');
  assert.equal(f.chat.bgStatus.hidden, false, 'bg status bar is visible when done + bg shell active');
  assert.equal(f.chat.bgText.textContent, '后台 1 个命令运行中 · Monitor GitHub Actions release');
  assert.equal(f.chat.bgText.title, '后台 1 个命令运行中：Monitor GitHub Actions release');
  assert.equal(f.chat.bgActionBtn.hidden, false);
  assert.equal(f.chat.bgActionBtn.textContent, '查看后台');

  // Clicking 查看后台 invokes openBackground(run, label, hostID).
  f.chat.bgActionBtn.click();
  await new Promise(setImmediate);
  assert.deepEqual(f.openedBg, [{ run: 'run-bg-1', name: 'Release Agent', hostID: 'remote-sg' }]);

  // Main turn starts working while background command is still active -> BOTH runStatus and bgStatus visible.
  f.cards.set('run-bg-1', {
    run: 'run-bg-1',
    engine: 'claude',
    state: 'working',
    stateStartedAt: new Date().toISOString(),
    title: 'Release Agent',
    backgroundCommands: 2,
    backgroundNames: ['Monitor GitHub Actions release', 'swift test'],
  });
  f.bus.emit('agent-event', { ws: 'ws-1', run: 'run-bg-1', terminal: 'term-1' });
  f.chat.renderQuestion();
  assert.equal(f.chat.runStatus.hidden, false);
  assert.equal(f.chat.bgStatus.hidden, false);
  assert.equal(f.chat.bgText.textContent, '后台 2 个命令运行中 · Monitor GitHub Actions release 等');

  // Background commands finish -> bgStatus hides cleanly on unchanged tail poll too.
  f.cards.set('run-bg-1', {
    run: 'run-bg-1',
    engine: 'claude',
    state: 'done',
    title: 'Release Agent',
    backgroundCommands: 0,
  });
  f.chat.showWindow('tail', false, false);
  assert.equal(f.chat.bgStatus.hidden, true);
  assert.equal(f.chat.bgActionBtn.hidden, true);

  // Idle turn with running workflow -> shows workflow status without background-command action button.
  f.cards.set('run-bg-1', {
    run: 'run-bg-1',
    engine: 'claude',
    state: 'done',
    title: 'Release Agent',
    workflows: [{ id: 'wf-1', name: 'ci-watch', status: 'running', phase: 1, phases: ['Watch'] }],
  });
  f.bus.emit('agents', { wsID: 'ws-1', hostID: 'remote-sg' });
  assert.equal(f.chat.bgStatus.hidden, false);
  assert.equal(f.chat.bgText.textContent, '后台工作流 ci-watch（阶段 1/1 Watch）运行中');
  assert.equal(f.chat.bgActionBtn.hidden, true);

  // CLI exits -> bgStatus hides immediately.
  f.pane.info.alive = false;
  f.chat.onLifecycleChange();
  assert.equal(f.chat.bgStatus.hidden, true);
});

test('Issue 2 UI (unmanaged): .chat-bg-status shows backgroundNames on unmanaged terminal and wires 去终端查看', async (t) => {
  const f = chatFixture(t, { managed: false, engine: 'claude', hostID: 'host-local', label: 'Claude' });
  f.chat.setActive(true);
  await f.chat.load('latest');
  assert.equal(f.chat.bgStatus.hidden, true);

  // Unmanaged terminal reports background command via terminal-state event.
  f.pane.info.unmanaged = {
    engine: 'claude',
    state: 'done',
    backgroundCommands: 1,
    backgroundNames: ['npm run dev'],
  };
  f.bus.emit('terminal-state', { hostID: 'host-local', ws: 'ws-1', terminal: 'term-1' });
  assert.equal(f.chat.bgStatus.hidden, false);
  assert.equal(f.chat.bgText.textContent, '后台 1 个命令运行中 · npm run dev');
  assert.equal(f.chat.bgActionBtn.hidden, false);
  assert.equal(f.chat.bgActionBtn.textContent, '去终端查看');

  // Unmanaged terminal while working still keeps bgStatus visible.
  f.pane.info.unmanaged = {
    engine: 'claude',
    state: 'working',
    stateAt: new Date().toISOString(),
    backgroundCommands: 1,
    backgroundNames: ['npm run dev'],
  };
  f.chat.update();
  assert.equal(f.chat.runStatus.hidden, false);
  assert.equal(f.chat.bgStatus.hidden, false);

  // Clicking 去终端查看 switches out of Chat UI back to Terminal view.
  f.chat.bgActionBtn.click();
  assert.equal(f.chat.active, false);
  assert.equal(f.focusCalls.length, 1);

  // Re-entering Chat UI after background command finishes hides bgStatus.
  f.pane.info.unmanaged = { engine: 'claude', state: 'done', backgroundCommands: 0 };
  f.chat.setActive(true);
  assert.equal(f.chat.bgStatus.hidden, true);
});

test('Issue 2 bg-commands.js: openBackground routes through apiFor(hostID) when hostID is provided and falls back to api otherwise', async () => {
  const dom = createDOM();
  const calls = [];
  let modalBody = null;
  const makeClient = (tag) => ({
    async agentBackground(run) {
      calls.push({ tag, op: 'list', run });
      return { commands: [{ id: 'bg1', description: 'build', seconds: 12, output: true, tail: ['ok'] }] };
    },
    async agentBackgroundOutput(run, id) {
      calls.push({ tag, op: 'out', run, id });
      return { text: 'full log', truncated: false };
    },
  });
  const ctx = vm.createContext({
    ...dom,
    bgRows,
    api: makeClient('default'),
    apiFor: (hostID) => makeClient(hostID),
    modal: async ({ body }) => { modalBody = body; },
    toast() {},
    toastError() {},
    openViewer: async () => {},
    textView: (t) => t,
  });
  vm.runInContext(helpers, ctx);
  const { openBackground } = vm.runInContext(`${unmodule(readWeb('js/bg-commands.js'))}\n({ openBackground });`, ctx);

  await openBackground('run-remote', 'Agent', 'remote-sg');
  assert.deepEqual(calls, [{ tag: 'remote-sg', op: 'list', run: 'run-remote' }]);
  modalBody.querySelector('.bg-cmd-open').click();
  await Promise.resolve();
  assert.deepEqual(calls[1], { tag: 'remote-sg', op: 'out', run: 'run-remote', id: 'bg1' });

  calls.length = 0;
  await openBackground('run-local', 'Agent');
  assert.deepEqual(calls, [{ tag: 'default', op: 'list', run: 'run-local' }]);

  // Terminal header 「后台 N」 action forwards this.hostID to openBackground too.
  const terminalsSrc = readWeb('js/terminals.js');
  assert.match(terminalsSrc, /const run = this\.agent\.run, label = this\.label\(\), hostID = this\.hostID;\s*void import\('\.\/bg-commands\.js'\)\.then\(\(m\) => m\.openBackground\(run, label, hostID\)\);/);
});

test('Issue 2 adversarial guards: zero DOM thrashing on unchanged ticks, released/exited card suppression, title cleanup, cross-host agent-event ignore, and stale async openBackground guard', async (t) => {
  const f = chatFixture(t, { managed: true, hostID: 'host-a', label: 'HostA Agent' });
  f.chat.setActive(true);
  await f.chat.load('latest');

  const card = {
    run: 'run-bg-1',
    engine: 'claude',
    state: 'done',
    title: 'HostA Agent',
    backgroundCommands: 1,
    backgroundNames: ['swift test'],
  };
  f.cards.set('run-bg-1', card);
  f.chat.renderBackgroundStatus(card);
  assert.equal(f.chat.bgStatus.hidden, false);
  assert.equal(f.chat.bgActionBtn.title, '查看后台运行中的命令列表与输出');

  // Instrument DOM writes on bgStatus/bgText/bgActionBtn to verify zero mutations on unchanged ticks.
  let writes = 0;
  const wrapProp = (obj, prop) => {
    let val = obj[prop];
    Object.defineProperty(obj, prop, {
      configurable: true,
      get() { return val; },
      set(next) { writes++; val = next; },
    });
  };
  wrapProp(f.chat.bgStatus, 'hidden');
  wrapProp(f.chat.bgText, 'textContent');
  wrapProp(f.chat.bgText, 'title');
  wrapProp(f.chat.bgActionBtn, 'hidden');
  wrapProp(f.chat.bgActionBtn, 'textContent');
  wrapProp(f.chat.bgActionBtn, 'title');

  // Repeated ticks with identical card state perform 0 DOM writes.
  f.chat.renderBackgroundStatus(card);
  f.chat.renderBackgroundStatus({ ...card, backgroundNames: ['swift test'] });
  f.chat.showWindow('tail', false, false);
  assert.equal(writes, 0, 'unchanged ticks must not touch bgStatus DOM properties');

  // Cross-host agent-event with same ws/run is ignored (does not schedule poll or mutate state).
  const timersBeforeCrossHost = f.timers.size;
  f.bus.emit('agent-event', { hostID: 'host-b', ws: 'ws-1', run: 'run-bg-1', terminal: 'term-1' });
  assert.equal(f.timers.size, timersBeforeCrossHost, 'cross-host agent-event must be ignored');

  // Stale async openBackground resolution after pane exits does not open modal.
  let resolveLoader;
  f.chat._loadBgCommandsModule = () => new Promise((r) => { resolveLoader = r; });
  f.chat.bgActionBtn.click();
  f.pane.info.alive = false;
  f.chat.onLifecycleChange();
  resolveLoader({ openBackground: (r, name, hID) => f.openedBg.push({ run: r, name, hostID: hID }) });
  await new Promise(setImmediate);
  assert.equal(f.openedBg.length, 0, 'stale openBackground must not fire after pane dies');
  assert.equal(f.chat.bgStatus.hidden, true);
  assert.equal(f.chat.bgActionBtn.title, '', 'hiding bgStatus clears bgActionBtn.title');

  // Alive pane whose card reports released:true still hides bgStatus immediately.
  f.pane.info.alive = true;
  f.chat.applyLifecycle({ alive: true, exited: false, released: false });
  f.chat.renderBackgroundStatus(card);
  assert.equal(f.chat.bgStatus.hidden, false);
  f.chat.renderBackgroundStatus({ ...card, released: true });
  assert.equal(f.chat.bgStatus.hidden, true);
  assert.equal(f.chat.bgActionBtn.title, '');
});
