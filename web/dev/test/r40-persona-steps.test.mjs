// Multi-phase process folding in Chat UI (r40 + Bug 07).
// Covers flat single/multi-message turns, contiguous tool/thinking folding into
// chronological <details class="chat-process"> entries while keeping every non-empty
// assistant prose message visible in main prose in original order, active running
// turns, manual open-state preservation across live polls, sliding-window in-place
// adoption, plan/question/user-notice pinning, keyboard disclosure nav, turn-images
// ordering, DOM reuse, and dark/light contrast compliance.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { darkRoot, lightRoot, reader, mix, ratio } from './contrast-helpers.mjs';
import * as delivery from '../../js/delivery-model.js';
import * as receipts from '../../js/agent-chat-model.js';
import * as ime from '../../js/ime.js';
import * as tools from '../../js/agent-chat-tools-model.js';
import * as quotes from '../../js/agent-chat-quote.js';
import * as railModel from '../../js/agentrail-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { parseMarkdown } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { messageQuote, messageComment, formatChatPayload, MAX_INLINE_COMMENTS } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (text) => text.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const section = (text, from, to) => {
  const a = text.indexOf(from), b = text.indexOf(to, a);
  assert.ok(a >= 0 && b > a, from);
  return text.slice(a, b);
};
const util = read('util.js');
const helpers = unmodule(section(util, 'export function h(', '// put(el,'))
  + section(util, 'function listen(', '\nconst OPAQUE')
  + unmodule(section(util, 'export class Emitter', '\nexport const bus'));

function fixture(t, engine = 'claude') {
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
  Node.prototype.replaceWith = function (...nodes) {
    const parent = this.parentNode;
    for (const item of nodes) {
      const n = item instanceof Node ? item : document.createTextNode(String(item));
      parent.insertBefore(n, this);
    }
    this.remove();
  };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'nodeValue', { get() { return this.nodeType === 3 ? this._text : null; } });
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get() { return this.children.length; } });
  document.head = document.createElement('head');
  document.prepend(document.head);
  document.getSelection = () => null;
  document.createTreeWalker = (root) => {
    const out = [];
    const walk = (n) => {
      if (n.nodeType === 3) out.push(n);
      for (const c of n.childNodes || []) walk(c);
    };
    walk(root);
    let idx = -1;
    return {
      get currentNode() { return out[idx] || null; },
      nextNode() { idx++; return idx < out.length ? out[idx] : null; },
    };
  };
  window.localStorage = dom.storage;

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
  let roInstance = null;
  class Observer {
    observe() {}
    disconnect() {}
  }
  class MockResizeObserver {
    constructor(fn) { this.fn = fn; roInstance = this; }
    observe() {}
    disconnect() {}
    fire(entries = []) { this.fn(entries); }
  }

  const context = vm.createContext({
    ...dom, ...delivery, ...receipts, ...ime, ...tools, ...quotes, ...railModel,
    ChatWindow, parseMarkdown, chatSourceFile,
    messageQuote, messageComment, formatChatPayload, MAX_INLINE_COMMENTS, MAX_CODE_CONTEXTS,
    NodeFilter: { SHOW_TEXT: 4 },
    console, AbortController, TextEncoder, URL,
    IntersectionObserver: Observer, ResizeObserver: MockResizeObserver,
    activeHostID: () => 'host', visiblePane: () => true,
    apiFor: () => api, approvalSnapshotVersion: () => 0,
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
  t.after(() => { if (!chat.disposed) chat.dispose(); });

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
  const flushRaf = async () => {
    for (let n = 0; frames.size && n < 8; n++) {
      for (const [id, fn] of [...frames]) {
        if (frames.delete(id)) fn();
      }
    }
    await Promise.resolve();
    await Promise.resolve();
  };
  return { ...dom, context, chat, counts, setPage, ro: roInstance, flushRaf };
}

const userMsg = (id, text, offset = 10) => ({ id, offset, type: 'message', role: 'user', cwd: '/fixture', text });
const asstMsg = (id, text, offset) => ({ id, offset, type: 'message', role: 'assistant', cwd: '/fixture', text });
const thinking = (id, text, offset) => ({ id, offset, type: 'thinking', text });
const toolCall = (id, name, args, offset) => ({ id, call: id, offset, type: 'tool', name, cwd: '/fixture', text: JSON.stringify(args) });
const toolRes = (callId, text, offset, failed = false) => ({ id: `res:${callId}`, call: callId, offset, type: 'result', text, failed });

test('1. Activity gets ONE collapsed process; a text-only turn stays flat', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'check status', 10),
    thinking('th1', 'considering files', 20),
    toolCall('t1', 'Bash', { command: 'git status' }, 30),
    toolRes('t1', 'clean', 40),
    asstMsg('m1', 'Everything is clean.', 50),
  ]);
  await f.chat.load('latest');

  const turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.ok(turnBody);
  const proc = turnBody.querySelector('.chat-process');
  assert.ok(proc, 'activity and one reply still have a process entry');
  assert.equal(Boolean(proc.open), false);
  assert.equal(proc.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(turnBody.children.length, 2);
  assert.equal(turnBody.children[0], proc);
  assert.equal(turnBody.children[1].classList.contains('chat-message'), true);
  assert.equal(turnBody.children[1].classList.contains('chat-message-step'), false);
  assert.equal(turnBody.children[1].dataset.id, 'm1');
  assert.deepEqual(proc.querySelector('.chat-process-body').children.map((el) => el.dataset.id), ['th1', 't1']);
  assert.equal(proc.querySelector('.chat-activity'), null, 'tools are direct process details, not a second count disclosure');
  const done = proc.querySelector('.chat-tool-done');
  assert.ok(done);
  assert.equal(done.textContent, '已返回', 'compact styling retains the accessible completion text');
  assert.ok(done.querySelector('.chat-tool-done-ico'), 'the visible check is the existing completion icon child');

  f.setPage([userMsg('u2', 'text only', 60), asstMsg('m2', 'Just the answer.', 70)]);
  await f.chat.load('latest');
  assert.equal(f.chat.list.querySelector('.chat-process'), null, 'a lone answer does not manufacture an entry');

  f.setPage([userMsg('u3', 'activity only', 80), toolCall('t3', 'Bash', { command: 'pwd' }, 90), toolRes('t3', '/fixture', 100)]);
  await f.chat.load('latest');
  assert.equal(f.chat.list.querySelectorAll('.chat-process').length, 1, 'activity-only work still has one entry');
});

test('2. Multi-phase turn keeps EVERY non-empty assistant prose visible in order and folds only contiguous tools/thinking into .chat-process', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'run full audit', 10),
    thinking('th1', 'plan audit', 20),
    toolCall('t1', 'Read', { file_path: '/fixture/a.js' }, 30),
    toolRes('t1', 'code a', 35),
    toolCall('t2', 'Read', { file_path: '/fixture/b.js' }, 40),
    toolRes('t2', 'code b', 45),
    asstMsg('m1', 'Phase 1 complete: read files.', 50),
    thinking('th2', 'run checks', 60),
    toolCall('t3', 'Bash', { command: 'npm test' }, 70),
    toolRes('t3', 'Exit code 1\nboom', 75, true),
    asstMsg('m2', 'Phase 2 complete: reproduced error.', 80),
    thinking('th3', 'fix and verify', 90),
    toolCall('t4', 'Edit', { file_path: '/fixture/a.js', patch: '--- a/a.js\n+++ b/a.js\n-1\n+2\n' }, 100),
    toolRes('t4', 'ok', 105),
    toolCall('t5', 'Bash', { command: 'npm test' }, 110),
    toolRes('t5', 'pass', 115),
    asstMsg('m3', 'Final summary: bug fixed and tests pass.', 120),
  ]);
  await f.chat.load('latest');

  const turnBody = f.chat.list.querySelector('.chat-turn-body');
  const procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 3, 'each contiguous activity run gets its own chronological .chat-process');
  assert.deepEqual(
    turnBody.children.map((el) => el.dataset.id),
    ['process:th1', 'm1', 'process:th2', 'm2', 'process:th3', 'm3', 'turn-changes:turn:th1'],
    'all prose messages stay directly in .chat-turn-body in original chronological order',
  );
  assert.equal(turnBody.querySelector('.chat-process .chat-message'), null, 'assistant prose never folds inside .chat-process');
  assert.equal(turnBody.querySelector('.chat-message-step'), null, 'no obsolete .chat-message-step class is applied');

  // Phase 1 process: collapsed by default, lazily reveals reads on first open, preserves manual collapse.
  const [proc1, proc2, proc3] = procs;
  assert.equal(Boolean(proc1.open), false);
  assert.equal(proc1.dataset.failed, 'false');
  assert.equal(proc1.dataset.running, 'false');
  assert.equal(proc1.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(proc1.querySelector('.chat-process-failure').textContent, '');
  const proc1Body = proc1.querySelector('.chat-process-body');
  assert.deepEqual(proc1Body.children.map((el) => el.dataset.id), ['th1', 'reads:t1']);
  proc1.open = true;
  f.dispatch(proc1, 'toggle');
  const reads = proc1Body.children[1];
  assert.equal(reads.open, true, 'opening the process lazily reveals each read target');
  assert.deepEqual(reads.querySelector('.chat-read-run').children.map((el) => el.dataset.id), ['t1', 't2']);
  reads.open = false;
  proc1.open = false;
  f.dispatch(proc1, 'toggle');
  proc1.open = true;
  f.dispatch(proc1, 'toggle');
  assert.equal(reads.open, false, 'a manual reads collapse is not overridden on later process toggles');

  // Phase 2 process exposes failure badge; Phase 3 process stays clean.
  assert.equal(Boolean(proc2.open), false);
  assert.equal(proc2.dataset.failed, 'true');
  assert.equal(proc2.dataset.running, 'false');
  assert.equal(proc2.querySelector('.chat-process-failure').textContent, '失败');
  assert.deepEqual(proc2.querySelector('.chat-process-body').children.map((el) => el.dataset.id), ['th2', 't3']);

  assert.equal(Boolean(proc3.open), false);
  assert.equal(proc3.dataset.failed, 'false');
  assert.equal(proc3.dataset.running, 'false');
  assert.deepEqual(proc3.querySelector('.chat-process-body').children.map((el) => el.dataset.id), ['th3', 't4', 't5']);
  assert.equal(turnBody.querySelector('.chat-activity'), null);

  // Every prose message renders directly in primary typography.
  for (const [idx, id, re] of [[1, 'm1', /Phase 1 complete/], [3, 'm2', /Phase 2 complete/], [5, 'm3', /Final summary/]]) {
    const msgNode = turnBody.children[idx];
    assert.equal(msgNode.dataset.id, id);
    assert.equal(msgNode.classList.contains('chat-message'), true);
    assert.equal(msgNode.classList.contains('chat-message-step'), false);
    assert.match(msgNode.textContent, re);
  }

  // Prose-only multi-message turn creates ZERO .chat-process entries; both messages remain flat in order.
  f.setPage([
    userMsg('u2', 'two replies', 10),
    asstMsg('x1', 'step one', 20),
    asstMsg('x2', 'final reply', 30),
  ]);
  await f.chat.load('latest');
  const flatBody = f.chat.list.querySelector('.chat-turn-body');
  assert.equal(flatBody.querySelectorAll('.chat-process').length, 0);
  assert.deepEqual(flatBody.children.map((el) => el.dataset.id), ['x1', 'x2']);

  // Unfinished tool in an earlier phase still reflects running state until its result returns.
  f.setPage([
    userMsg('u3', 'bg tool', 10),
    toolCall('bg1', 'Bash', { command: 'sleep 10' }, 20),
    asstMsg('y1', 'Started background command.', 30),
    asstMsg('y2', 'Continuing with next step.', 40),
  ]);
  await f.chat.load('latest');
  const bgBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(bgBody.children.map((el) => el.dataset.id), ['process:bg1', 'y1', 'y2']);
  const procBg = bgBody.querySelector('.chat-process');
  assert.equal(procBg.dataset.running, 'true');
  assert.equal(procBg.querySelector('.chat-process-label').textContent, '进行中');

  f.setPage([
    userMsg('u3', 'bg tool', 10),
    toolCall('bg1', 'Bash', { command: 'sleep 10' }, 20),
    asstMsg('y1', 'Started background command.', 30),
    asstMsg('y2', 'Continuing with next step.', 40),
    toolRes('bg1', 'done', 50),
  ]);
  await f.chat.load('latest');
  assert.equal(procBg.dataset.running, 'false');
  assert.equal(procBg.querySelector('.chat-process-label').textContent, '工作过程');
});

test('3. Active trailing work gets its own running process while earlier phases stay settled and all prose stays visible', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'deploy pipeline', 10),
    toolCall('t1', 'Bash', { command: 'step 1' }, 20),
    toolRes('t1', 'ok', 25),
    asstMsg('m1', 'Step 1 done.', 30),
    toolCall('t2', 'Bash', { command: 'step 2' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'Step 2 done, starting step 3…', 50),
    toolCall('t3', 'Bash', { command: 'step 3 running' }, 60),
  ]);
  await f.chat.load('latest');

  const turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(
    turnBody.children.map((el) => el.dataset.id),
    ['process:t1', 'm1', 'process:t2', 'm2', 'process:t3'],
    'top-level turn body keeps chronological [proc1, m1, proc2, m2, proc3]',
  );
  const procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 3);
  assert.equal(procs[0].dataset.running, 'false');
  assert.equal(procs[0].querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(procs[1].dataset.running, 'false');
  assert.equal(procs[1].querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(procs[2].dataset.running, 'true');
  assert.equal(procs[2].querySelector('.chat-process-label').textContent, '进行中');
  assert.ok(procs[2].querySelector('[data-id="t3"]'));
  assert.equal(turnBody.querySelector('.chat-activity'), null);
});

test('4. Manual open state on .chat-process survives live polls AND existing message/tool DOM nodes reuse with zero Markdown re-parse', async (t) => {
  const f = fixture(t);
  const poll1 = [
    userMsg('u1', 'iterate', 10),
    toolCall('t1', 'Bash', { command: 'ls' }, 20),
    toolRes('t1', 'ok', 25),
    asstMsg('m1', 'Initial progress note.', 30),
  ];
  f.setPage(poll1);
  await f.chat.load('latest');
  const turnBody = f.chat.list.querySelector('.chat-turn-body');
  const proc1 = turnBody.querySelector('[data-id="process:t1"]');
  const tool1Node = proc1.querySelector('[data-id="t1"]');
  const m1Node = turnBody.querySelector('[data-id="m1"]');
  assert.equal(Boolean(proc1.open), false);
  tool1Node.open = true;

  // Poll 2 appends phase 2: proc1, tool1, and m1 stay in place with zero re-parse.
  f.counts.markdown = 0;
  const poll2 = [
    ...poll1,
    toolCall('t2', 'Bash', { command: 'test' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'Second progress note.', 50),
  ];
  f.setPage(poll2);
  await f.chat.load('latest');

  assert.equal(f.counts.markdown, 1, 'only new m2 parses Markdown; m1 reuses its DOM node');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t1', 'm1', 'process:t2', 'm2']);
  assert.equal(turnBody.children[0], proc1, 'stable process:t1 ID reuses original node');
  assert.equal(Boolean(proc1.open), false, 'process:t1 remains collapsed until user opens it');
  assert.equal(proc1.querySelector('[data-id="t1"]'), tool1Node, 'tool1 DOM node preserved');
  assert.equal(tool1Node.open, true, 'tool1 manual open state preserved');
  assert.equal(turnBody.children[1], m1Node, 'm1 DOM node stays in place outside .chat-process');

  // User manually opens proc1 and proc2, then Poll 3 arrives with t3 + m3.
  const proc2 = turnBody.children[2];
  const m2Node = turnBody.children[3];
  proc1.open = true;
  proc2.open = true;
  f.counts.markdown = 0;
  const poll3 = [
    ...poll2,
    toolCall('t3', 'Bash', { command: 'build' }, 60),
    toolRes('t3', 'ok', 65),
    asstMsg('m3', 'Final result.', 70),
  ];
  f.setPage(poll3);
  await f.chat.load('latest');

  assert.equal(f.counts.markdown, 1, 'only new m3 parses Markdown; m1 and m2 stay untouched');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t1', 'm1', 'process:t2', 'm2', 'process:t3', 'm3']);
  assert.equal(turnBody.children[0], proc1);
  assert.equal(turnBody.children[1], m1Node);
  assert.equal(turnBody.children[2], proc2);
  assert.equal(turnBody.children[3], m2Node);
  assert.equal(proc1.open, true, 'proc1 manual open state preserved across live polls');
  assert.equal(proc2.open, true, 'proc2 manual open state preserved across live polls');
  assert.equal(Boolean(turnBody.children[4].open), false, 'new proc3 starts collapsed');
});

test('5. locateMessage and locateCommentSource locate intermediate prose directly without expanding collapsed .chat-process', async (t) => {
  const f = fixture(t);
  const items = [
    userMsg('u1', 'investigate', 10),
    toolCall('t1', 'Bash', { command: 'grep' }, 20),
    toolRes('t1', 'match', 25),
    asstMsg('m1', 'Found critical needle in auth.go', 30),
    toolCall('t2', 'Bash', { command: 'go test' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'All fixed.', 50),
  ];
  f.setPage(items);
  await f.chat.load('latest');

  const procs = f.chat.list.querySelectorAll('.chat-process');
  assert.equal(procs.length, 2);
  assert.equal(Boolean(procs[0].open), false);
  assert.equal(Boolean(procs[1].open), false);

  // 5a. Search locateMessage highlights visible intermediate m1 directly while processes remain collapsed.
  await f.chat.locateMessage({ id: 'm1', offset: 30 }, 'needle');
  assert.equal(Boolean(procs[0].open), false);
  assert.equal(Boolean(procs[1].open), false);
  const m1Node = f.chat.list.querySelector('[data-id="m1"]');
  assert.equal(m1Node.closest('.chat-process'), null);
  assert.equal(m1Node.classList.contains('chat-location'), true);
  assert.equal(m1Node.querySelector('mark[data-chat-find]')?.textContent, 'needle');

  // 5b. locateCommentSource (by messageId and by offset) flashes visible intermediate m1 directly.
  const locatedById = f.chat.locateCommentSource({ messageId: 'm1', offset: 30 });
  assert.equal(locatedById, m1Node);
  assert.equal(m1Node.dataset.commentFlash, 'true');

  const locatedByOffset = f.chat.locateCommentSource({ offset: 30 });
  assert.equal(locatedByOffset, m1Node);
  assert.equal(Boolean(procs[0].open), false);
  assert.equal(Boolean(procs[1].open), false);
});

test('6. plan and question blocks stay pinned in chronological order alongside visible prose, and turn-images sits after the last image tool', async (t) => {
  const f = fixture(t);
  const planTool = toolCall('plan1', 'update_plan', {
    plan: [
      { step: 'Read code', status: 'completed' },
      { step: 'Ship fix', status: 'in_progress' },
    ],
  }, 55);
  const questionTool = toolCall('q1', 'AskUserQuestion', {
    questions: [{ question: 'Proceed with migration?', options: [{ label: 'Yes' }, { label: 'No' }] }],
  }, 85);

  f.setPage([
    userMsg('u1', 'plan and verify', 10),
    toolCall('img1', 'Read', { file_path: '/fixture/shot.png' }, 20),
    toolRes('img1', '', 25),
    asstMsg('m1', 'Reviewed screenshot.', 30),
    planTool,
    toolRes('plan1', 'ok', 58),
    toolCall('t2', 'Bash', { command: 'check' }, 60),
    toolRes('t2', 'ok', 65),
    asstMsg('m2', 'Checked prerequisites.', 70),
    questionTool,
    toolRes('q1', 'Yes', 88),
    toolCall('t3', 'Bash', { command: 'migrate' }, 90),
    toolRes('t3', 'done', 95),
    asstMsg('m3', 'Migration finished.', 100),
  ]);
  await f.chat.load('latest');

  const turnBody = f.chat.list.querySelector('.chat-turn-body');
  const procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 3);
  for (const proc of procs) {
    assert.equal(proc.querySelector('[data-tool="plan"]'), null, 'plan must NEVER be inside .chat-process');
    assert.equal(proc.querySelector('[data-tool="question"]'), null, 'question must NEVER be inside .chat-process');
    assert.equal(proc.querySelector('.chat-message'), null, 'prose must NEVER be inside .chat-process');
  }
  const topIds = turnBody.children.map((el) => el.dataset.id);
  assert.deepEqual(
    topIds,
    ['process:img1', 'm1', 'plan1', 'process:t2', 'm2', 'q1', 'process:t3', 'turn-images:img1', 'm3'],
    'chronological order keeps prose, pinned blocks, and turn-images directly above the final message',
  );

  // When an image is viewed AFTER the latest visible message, turn-images appends at the end instead of jumping before m1.
  f.setPage([
    userMsg('u2', 'view late shot', 10),
    asstMsg('m1', 'Checking screenshot now…', 20),
    toolCall('img2', 'Read', { file_path: '/fixture/late.png' }, 30),
    toolRes('img2', '', 35),
  ]);
  await f.chat.load('latest');
  const lateBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(lateBody.children.map((el) => el.dataset.id), ['m1', 'process:img2', 'turn-images:m1']);
});

test('7. Keyboard disclosure navigation supports multi-process turns (ArrowRight/ArrowLeft/ArrowDown/Escape)', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'keyboard nav', 10),
    toolCall('t1', 'Bash', { command: 'echo 1' }, 20),
    toolRes('t1', '1', 25),
    toolCall('t2', 'Bash', { command: 'echo 2' }, 28),
    toolRes('t2', '2', 29),
    asstMsg('m1', 'Step 1', 30),
    toolCall('t3', 'Bash', { command: 'echo 3' }, 40),
    toolRes('t3', '3', 45),
    asstMsg('m2', 'Final', 50),
  ]);
  await f.chat.load('latest');

  const procs = f.chat.list.querySelectorAll('.chat-process');
  assert.equal(procs.length, 2);
  const proc = procs[0];
  const procSummary = proc.children[0];
  assert.equal(procSummary.getAttribute('tabindex'), '0');
  procSummary.focus();

  // ArrowDown from collapsed proc1 skips visible prose m1 and focuses proc2 summary.
  f.dispatch(procSummary, 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, procs[1].children[0]);
  f.dispatch(procs[1].children[0], 'keydown', { key: 'ArrowUp' });
  assert.equal(f.document.activeElement, procSummary);

  // ArrowRight expands collapsed .chat-process
  f.dispatch(procSummary, 'keydown', { key: 'ArrowRight' });
  assert.equal(proc.open, true);

  // Second ArrowRight moves focus into the first direct tool summary
  f.dispatch(procSummary, 'keydown', { key: 'ArrowRight' });
  const nestedTools = proc.querySelectorAll('.chat-tool');
  assert.equal(nestedTools.length, 2);
  assert.equal(f.document.activeElement, nestedTools[0].children[0]);

  // ArrowDown moves to the second direct tool summary
  f.dispatch(nestedTools[0].children[0], 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, nestedTools[1].children[0]);

  // ArrowLeft on collapsed nested summary returns focus to enclosing .chat-process summary
  f.dispatch(nestedTools[1].children[0], 'keydown', { key: 'ArrowLeft' });
  assert.equal(f.document.activeElement, procSummary);

  // Escape inside open .chat-process collapses it and restores focus to .chat-process summary
  nestedTools[0].children[0].focus();
  f.dispatch(nestedTools[0].children[0], 'keydown', { key: 'Escape' });
  assert.equal(proc.open, false);
  assert.equal(f.document.activeElement, procSummary);
});

test('8. Design-system CSS tokens & WCAG AA contrast for .chat-process in dark & light themes (no dead .chat-message-step rules)', () => {
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.match(css, /\.chat-process > summary \{[^}]*width:\s*fit-content/);
  assert.match(css, /\.chat-process-body \{[^}]*border-left:\s*1\.5px solid var\(--border\)/);
  assert.match(css, /\.chat-process-body > \.chat-tool \{[^}]*font-size:\s*var\(--fs-md\)/);
  assert.match(css, /\.chat-process-body \.chat-tool-done \{[^}]*order:\s*-1;[^}]*font-size:\s*0;/);
  assert.match(css, /\.chat-process-body \.chat-tool-chevron \{[^}]*order:\s*2;[^}]*margin-left:\s*auto;/);
  assert.match(css, /\.chat-process-body \.chat-tool > summary:focus-visible \{[^}]*outline:\s*2px solid var\(--ring\);/);
  assert.doesNotMatch(css, /\.chat-message-step/, 'obsolete .chat-message-step CSS rules must be removed');
  assert.match(css, /\.agent-chat \.chat-process-dot \{[^}]*background:\s*var\(--agent-working\)/);

  const dark = reader(darkRoot);
  const light = reader(lightRoot, dark);
  for (const [theme, tok] of [['dark', dark], ['light', light]]) {
    const summaryBg = tok('card');
    const runningBg = mix(tok('agent-working'), 0.08, tok('card'));
    const summaryHoverBg = mix(tok('agent-working'), 0.12, tok('card'));
    const failureBg = mix(tok('status-bad'), 0.12, tok('card'));

    assert.ok(ratio(tok('muted-foreground'), summaryBg) >= 4.5, `${theme} process summary text contrast`);
    assert.ok(ratio(tok('foreground'), summaryHoverBg) >= 4.5, `${theme} process summary hover/open text contrast`);
    assert.ok(ratio(tok('status-bad'), failureBg) >= 4.5, `${theme} process failure badge contrast`);
    assert.ok(ratio(tok('foreground'), tok('secondary')) >= 4.5, `${theme} code block contrast`);
    assert.ok(ratio(tok('agent-working'), runningBg) >= 3, `${theme} process running dot WCAG 1.4.11 contrast`);
  }
});

test('9. Q21: Whitespace-only assistant messages never split activity runs, create empty bubbles/processes, or distort turn-images; image-only messages count as visible', async (t) => {
  const f = fixture(t);

  // 9a. Trailing whitespace-only assistant message is skipped without creating an empty bubble or extra process.
  f.setPage([
    userMsg('u1', 'summarize', 10),
    toolCall('t1', 'Read', { file_path: '/fixture/a.js' }, 20),
    toolRes('t1', 'code', 25),
    asstMsg('m1', 'Real final answer.', 30),
    asstMsg('m2', '\n\n  \t ', 40),
  ]);
  await f.chat.load('latest');
  let turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t1', 'm1']);

  // 9b. Whitespace-only assistant message between two tools must NOT split the activity run.
  f.setPage([
    userMsg('u2', 'multi', 10),
    toolCall('t1', 'Read', { file_path: '/fixture/a.js' }, 20),
    toolRes('t1', 'ok', 25),
    asstMsg('ws1', '  \n\t ', 28),
    toolCall('t2', 'Bash', { command: 'test' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'Real final answer after tools.', 50),
    asstMsg('m3', '\n\n', 60),
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t1', 'm2']);
  const mergedProc = turnBody.querySelector('.chat-process');
  assert.deepEqual(mergedProc.querySelector('.chat-process-body').children.map((el) => el.dataset.id), ['t1', 't2']);

  // 9c. Leading whitespace does not create an empty bubble or extra process; turn-images sits between process and visible prose.
  f.setPage([
    userMsg('u3', 'view shot', 10),
    asstMsg('m0', '\n\n', 15),
    toolCall('img1', 'Read', { file_path: '/fixture/shot.png' }, 20),
    toolRes('img1', '', 25),
    asstMsg('m1', 'Reviewed screenshot.', 30),
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:img1', 'turn-images:m0', 'm1']);

  // 9d. Whitespace-only segments before and after a pinned plan never create empty .chat-process entries.
  const planTool = toolCall('plan1', 'update_plan', {
    plan: [{ step: 'Check', status: 'in_progress' }],
  }, 22);
  f.setPage([
    userMsg('u4', 'plan check', 10),
    asstMsg('m0', '   \n', 15),
    planTool,
    toolRes('plan1', 'ok', 24),
    asstMsg('m0b', '\t\n', 28),
    toolCall('t1', 'Bash', { command: 'ls' }, 30),
    toolRes('t1', 'ok', 35),
    asstMsg('m1', 'Step 1.', 40),
    asstMsg('m2', 'Final answer.', 50),
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['plan1', 'process:t1', 'm1', 'm2']);

  // 9e. Image-only assistant message (empty text + images array) still counts as a visible turn message.
  f.setPage([
    userMsg('u5', 'render chart', 10),
    toolCall('t5', 'Bash', { command: 'render' }, 15),
    toolRes('t5', 'ok', 18),
    asstMsg('m1', 'Generating image…', 20),
    { id: 'm2', offset: 30, type: 'message', role: 'assistant', cwd: '/fixture', text: '   ', images: [{ path: '/fixture/chart.png', mime: 'image/png' }] },
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t5', 'm1', 'm2']);

  // 9f. Degenerate whitespace-only turn falls back without dropping the row to empty.
  f.setPage([userMsg('u6', 'blank', 10), asstMsg('blank1', '   \n', 20)]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['blank1']);
});

test('10. Q22: Expanding/collapsing disclosures reconciles stuck/scrollGeom without r39 yanking back to bottom, and programmatic reveals suppress async toggle', async (t) => {
  const f = fixture(t);
  const { chat, dispatch, ro } = f;
  f.setPage([
    userMsg('u1', 'audit', 10),
    toolCall('t1', 'Bash', { command: 'echo 1' }, 20),
    toolRes('t1', 'output 1', 25),
    toolCall('t2', 'Bash', { command: 'echo 2' }, 27),
    toolRes('t2', 'output 2', 29),
    asstMsg('m1', 'Phase 1 note.', 30),
    toolCall('t3', 'Bash', { command: 'echo 3' }, 40),
    toolRes('t3', 'output 3', 45),
    asstMsg('m2', 'Final answer.', 50),
  ]);
  await chat.load('latest');

  const geom = { w: 600, h: 500, sh: 1000, top: 40 };
  let scrollTop = 500;
  Object.defineProperty(chat.scroller, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.scroller, 'clientHeight', { get: () => geom.h, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollHeight', { get: () => geom.sh, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollTop', {
    get: () => scrollTop,
    set: (v) => { scrollTop = Math.max(0, Math.min(Number(v) || 0, Math.max(0, geom.sh - geom.h))); },
    configurable: true,
  });
  chat.scroller.getBoundingClientRect = () => ({ top: geom.top, bottom: geom.top + geom.h, left: 0, right: geom.w, width: geom.w, height: geom.h });

  const proc = chat.list.querySelector('.chat-process');
  const procSummary = proc.children[0];
  let procOpen = false;
  Object.defineProperty(proc, 'open', {
    get: () => procOpen,
    set: (v) => {
      procOpen = Boolean(v);
      geom.sh = procOpen ? 2200 : 1000;
    },
    configurable: true,
  });

  // Start pinned to bottom.
  chat.mode = 'latest';
  chat.bottom();
  assert.equal(chat.stuck, true);
  assert.equal(scrollTop, 500);
  assert.equal(chat.lastScrollGeom.sh, 1000);

  // 10a. Manual click expansion of .chat-process (toggle event) updates stuck=false and lastScrollGeom.sh=2200.
  chat.pinningLayout = true;
  proc.open = true;
  dispatch(proc, 'toggle');
  assert.equal(chat.pinningLayout, false, 'manual disclosure toggle cancels pending layout pin');
  assert.equal(chat.stuck, false, 'expanding .chat-process while pinned updates stuck to false');
  assert.equal(chat.jump.hidden, false, 'jump-to-bottom button appears when expanded content pushes bottom away');
  assert.equal(chat.lastScrollGeom.sh, 2200, 'lastScrollGeom records expanded scrollHeight');

  // Subsequent scroll, ResizeObserver tick, and lazy image load inside .chat-process must NOT yank back to bottom.
  scrollTop = 540;
  dispatch(chat.scroller, 'scroll');
  assert.equal(scrollTop, 540, 'subsequent scroll is not yanked back to bottom');
  ro.fire();
  assert.equal(scrollTop, 540, 'ResizeObserver tick does not yank back to bottom');
  const img = f.context.h('img');
  proc.querySelector('.chat-process-body').append(img);
  dispatch(img, 'load');
  await Promise.resolve();
  assert.equal(scrollTop, 540, 'image load inside expanded .chat-process does not yank back to bottom');

  // Collapsing .chat-process back near bottom restores stuck=true and hides jump button.
  scrollTop = 500;
  proc.open = false;
  dispatch(proc, 'toggle');
  assert.equal(chat.stuck, true);
  assert.equal(chat.jump.hidden, true);
  assert.equal(chat.lastScrollGeom.sh, 1000);

  // 10b. Keyboard ArrowRight expand + second ArrowRight / ArrowDown scrollIntoView must NOT yank to bottom.
  procSummary.focus();
  dispatch(procSummary, 'keydown', { key: 'ArrowRight' });
  assert.equal(proc.open, true);
  assert.equal(chat.stuck, false);
  assert.equal(chat.lastScrollGeom.sh, 2200);

  const nestedTools = proc.querySelectorAll('.chat-tool');
  assert.equal(nestedTools.length, 2);
  nestedTools[0].children[0].scrollIntoView = () => {
    scrollTop = 580;
    dispatch(chat.scroller, 'scroll');
  };
  nestedTools[1].children[0].scrollIntoView = () => {
    scrollTop = 640;
    dispatch(chat.scroller, 'scroll');
  };
  dispatch(procSummary, 'keydown', { key: 'ArrowRight' });
  assert.equal(scrollTop, 580, 'second ArrowRight scrollIntoView stays at nested summary instead of yanking to bottom');
  dispatch(nestedTools[0].children[0], 'keydown', { key: 'ArrowDown' });
  assert.equal(scrollTop, 640, 'ArrowDown scrollIntoView stays at next summary instead of yanking to bottom');

  // Escape collapses back and reconciles geometry.
  scrollTop = 500;
  dispatch(nestedTools[1].children[0], 'keydown', { key: 'Escape' });
  assert.equal(proc.open, false);
  assert.equal(chat.stuck, true);
  assert.equal(chat.lastScrollGeom.sh, 1000);

  // 10c. Unfilled .chat-tool defers reconcileDisclosureToggle by one microtask so target-phase lazy mount grows scrollHeight first.
  const toolDet = proc.querySelector('.chat-tool');
  assert.ok(toolDet);
  assert.equal(Boolean(toolDet.chatFilled), false);
  toolDet.addEventListener('toggle', () => {
    if (toolDet.open && toolDet.chatFilled) {
      geom.sh = 1800;
    }
  });
  chat.bottom();
  assert.equal(chat.stuck, true);
  toolDet.open = true;
  dispatch(toolDet, 'toggle');
  assert.equal(chat.stuck, true, 'before microtask, capture phase deferred reconciliation while tool was unfilled');
  await Promise.resolve();
  assert.equal(toolDet.chatFilled, true, 'lazy() mounted tool content during target phase');
  assert.equal(chat.stuck, false, 'deferred microtask reconciles after lazy .chat-tool mount grows scrollHeight');
  assert.equal(chat.lastScrollGeom.sh, 1800);

  // Reset geometry back to collapsed baseline.
  toolDet.open = false;
  geom.sh = 1000;
  scrollTop = 500;
  chat.bottom();

  // 10d. locateCommentSource updates scrollGeom and avoids yanking smooth scroll on visible top-level intermediate m1.
  const m1Node = chat.list.querySelector('[data-id="m1"]');
  geom.sh = 2200;
  m1Node.getBoundingClientRect = () => ({ top: geom.top + 1180 - scrollTop, bottom: geom.top + 1240 - scrollTop, left: 0, right: geom.w, width: geom.w, height: 60 });
  const scrollToCalls = [];
  chat.scroller.scrollTo = ({ top, behavior }) => {
    scrollToCalls.push({ top, behavior });
    scrollTop = 900;
    dispatch(chat.scroller, 'scroll');
  };
  chat.pinningLayout = true;
  const located = chat.locateCommentSource({ messageId: 'm1', offset: 30 });
  assert.equal(located, m1Node);
  assert.equal(scrollToCalls.length, 1);
  assert.equal(scrollToCalls[0].behavior, 'smooth');
  assert.equal(scrollTop, 900, 'intermediate smooth scroll after locateCommentSource is not yanked to bottom');
  assert.equal(chat.lastScrollGeom.sh, 2200, 'locateCommentSource updates lastScrollGeom');

  // Programmatic toggle entry suppresses delayed native async toggle without canceling a new layout pin.
  chat.programmaticToggle.set(proc, true);
  proc.open = true;
  chat.pinningLayout = true;
  const stuckBeforeAsync = chat.stuck;
  dispatch(proc, 'toggle');
  assert.equal(chat.pinningLayout, true, 'programmatic native async toggle is suppressed by programmaticToggle');
  assert.equal(chat.stuck, stuckBeforeAsync);
  chat.cancelLayoutPin();

  // 10e. locateMessage (load('around', location)) updates lastScrollGeom cleanly.
  delete chat.scroller.scrollTo;
  proc.open = false;
  scrollTop = 500;
  chat.bottom();
  await chat.locateMessage({ id: 'm1', offset: 30 }, 'Phase');
  assert.equal(chat.lastScrollGeom.sh, geom.sh, 'locateMessage records post-locate scrollHeight');
});

test('11. Q23: captureScrollState/restoreScrollState anchors inner tool step inside expanded .chat-process across reflow and reparenting', async (t) => {
  const f = fixture(t);
  const { chat } = f;
  f.setPage([
    userMsg('u1', 'deep audit', 10),
    thinking('th1', 'plan steps', 15),
    toolCall('t1', 'Bash', { command: 'step 1' }, 20),
    toolRes('t1', 'ok', 25),
    toolCall('t2', 'Bash', { command: 'step 2' }, 40),
    toolRes('t2', 'ok', 45),
    toolCall('t3', 'Bash', { command: 'step 3' }, 60),
    toolRes('t3', 'ok', 65),
    asstMsg('m3', 'Final summary', 70),
  ]);
  await chat.load('latest');

  const turn = chat.list.querySelector('.chat-turn');
  const turnBody = turn.querySelector('.chat-turn-body');
  const proc = turnBody.querySelector('.chat-process');
  const procBody = proc.querySelector('.chat-process-body');
  const finalMsg = turnBody.children[1];
  const userEl = chat.list.children[0];

  const geom = { w: 700, h: 500, top: 50, userH: 100, headH: 40, summaryH: 36, finalH: 600, stepHeights: [160, 200, 220, 160] };
  let scrollTop = 0;
  const totalHeight = () => geom.userH + geom.headH + (proc.open ? geom.summaryH + geom.stepHeights.reduce((a, b) => a + b, 0) : geom.summaryH) + geom.finalH;
  Object.defineProperty(chat.scroller, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.scroller, 'clientHeight', { get: () => geom.h, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollHeight', { get: () => totalHeight(), configurable: true });
  Object.defineProperty(chat.scroller, 'scrollTop', {
    get: () => scrollTop,
    set: (v) => { scrollTop = Math.max(0, Math.min(Number(v) || 0, Math.max(0, totalHeight() - geom.h))); },
    configurable: true,
  });
  chat.scroller.getBoundingClientRect = () => ({ top: geom.top, bottom: geom.top + geom.h, left: 0, right: geom.w, width: geom.w, height: geom.h });

  const rectAt = (y, h) => ({ top: geom.top + y - scrollTop, bottom: geom.top + y + h - scrollTop, left: 0, right: geom.w, width: geom.w, height: h });
  const procHeight = () => (proc.open ? geom.summaryH + geom.stepHeights.reduce((a, b) => a + b, 0) : geom.summaryH);
  userEl.getBoundingClientRect = () => rectAt(0, geom.userH);
  turn.getBoundingClientRect = () => rectAt(geom.userH, geom.headH + procHeight() + geom.finalH);
  proc.getBoundingClientRect = () => rectAt(geom.userH + geom.headH, procHeight());
  finalMsg.getBoundingClientRect = () => rectAt(geom.userH + geom.headH + procHeight(), geom.finalH);
  const stepKids = procBody.children;
  assert.equal(stepKids.length, 4);
  assert.equal(stepKids[2].dataset.id, 't2');
  for (let i = 0; i < stepKids.length; i++) {
    const idx = i;
    stepKids[idx].getBoundingClientRect = () => {
      let y = geom.userH + geom.headH + geom.summaryH;
      for (let k = 0; k < idx; k++) y += geom.stepHeights[k];
      return rectAt(y, geom.stepHeights[idx]);
    };
  }

  // 11a. Collapsed .chat-process does not anchor an inner step.
  proc.open = false;
  chat.stuck = false;
  scrollTop = 120;
  const savedCollapsed = chat.captureScrollState();
  assert.equal(savedCollapsed.anchorInnerId, proc.dataset.id);
  assert.equal(savedCollapsed.anchorStepId, null);

  // 11b. Expanded .chat-process scrolled partway into t2 (step index 2, offset -25px) anchors t2 precisely.
  proc.open = true;
  const t2YBefore = geom.userH + geom.headH + geom.summaryH + geom.stepHeights[0] + geom.stepHeights[1];
  scrollTop = t2YBefore + 25;
  chat.stuck = false;
  const savedExpanded = chat.captureScrollState();
  assert.equal(savedExpanded.stuck, false);
  assert.equal(savedExpanded.anchorId, turn.dataset.id);
  assert.equal(savedExpanded.anchorInnerId, proc.dataset.id);
  assert.equal(savedExpanded.anchorStepId, 't2');
  assert.equal(savedExpanded.anchorStepOffset, -25);

  // Simulate pane split/float narrowing: steps 0..1 reflow +300px taller and browser resets scrollTop to 0.
  geom.w = 380;
  geom.stepHeights = [310, 350, 220, 160];
  scrollTop = 0;
  chat.restoreScrollState(savedExpanded);
  const t2RectAfter = stepKids[2].getBoundingClientRect();
  assert.equal(t2RectAfter.top - geom.top, -25, 't2 stays anchored at exact -25px offset despite +300px reflow above it');

  // 11c. Fallback when anchorInnerId changed (e.g. process ID renamed on clip): still finds t2 inside open .chat-process.
  scrollTop = 0;
  chat.restoreScrollState({ ...savedExpanded, anchorInnerId: 'process:renamed-before-restore' });
  assert.equal(stepKids[2].getBoundingClientRect().top - geom.top, -25, 'fallback locates anchorStepId inside open .chat-process');

  // 11d. Fallback locates top-level message in .chat-turn-body when anchorInnerId no longer exists.
  scrollTop = 0;
  chat.restoreScrollState({ ...savedExpanded, anchorInnerId: 'process:removed', anchorStepId: 'm3', anchorStepOffset: -10 });
  assert.equal(finalMsg.getBoundingClientRect().top - geom.top, -10, 'fallback locates anchorStepId at top level of .chat-turn-body');
});

test('12. Q24: Sliding-window clips adopt retiring process in-place (including reads groups) without leaking open state across prose boundaries', async (t) => {
  const f = fixture(t);
  const { chat } = f;

  // 12a. Dropping the leading tool of a segment adopts oldProc in-place and preserves DOM identity + open state.
  f.setPage([
    toolCall('t1', 'Bash', { command: 'one' }, 10),
    toolRes('t1', 'ok', 15),
    toolCall('t2', 'Bash', { command: 'two' }, 20),
    toolRes('t2', 'ok', 25),
    asstMsg('m1', 'Step 1.', 30),
    toolCall('t3', 'Bash', { command: 'three' }, 40),
    toolRes('t3', 'ok', 45),
    asstMsg('m2', 'Final.', 50),
  ]);
  await chat.load('latest');
  let turnBody = chat.list.querySelector('.chat-turn-body');
  const proc1 = turnBody.querySelector('[data-id="process:t1"]');
  const proc2 = turnBody.querySelector('[data-id="process:t3"]');
  const tool2Node = proc1.querySelector('[data-id="t2"]');
  const m1Node = turnBody.querySelector('[data-id="m1"]');
  proc1.open = true;
  proc2.open = false;

  f.setPage([
    toolCall('t2', 'Bash', { command: 'two' }, 20),
    toolRes('t2', 'ok', 25),
    asstMsg('m1', 'Step 1.', 30),
    toolCall('t3', 'Bash', { command: 'three' }, 40),
    toolRes('t3', 'ok', 45),
    asstMsg('m2', 'Final.', 50),
  ]);
  await chat.load('latest');
  turnBody = chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t2', 'm1', 'process:t3', 'm2']);
  assert.equal(turnBody.children[0], proc1, 'retiring process:t1 is adopted in-place as process:t2');
  assert.equal(proc1.open, true, 'user open state survives leading-tool clip');
  assert.equal(proc1.querySelector('[data-id="t2"]'), tool2Node, 'surviving tool DOM node is reused');
  assert.equal(turnBody.children[1], m1Node, 'visible prose m1 is reused');
  assert.equal(turnBody.children[2], proc2);
  assert.equal(proc2.open, false);

  // 12b. Dropping the leading read inside a reads group (both collapsed and expanded, including shrinking to a single tool) adopts oldProc in-place.
  for (const initiallyOpen of [false, true]) {
    chat.resetWindow();
    const mkRead = (id, off) => [
      toolCall(id, 'Read', { file_path: `/fixture/${id}.js` }, off),
      toolRes(id, `body ${id}`, off + 2),
    ];
    f.setPage([...mkRead('r0', 10), ...mkRead('r1', 20), ...mkRead('r2', 30), asstMsg('mr', 'Read done.', 40)]);
    await chat.load('latest');
    const readsProc = chat.list.querySelector('[data-id="process:r0"]');
    readsProc.open = initiallyOpen;
    // Clip r0 -> reads(r1, r2)
    f.setPage([...mkRead('r1', 20), ...mkRead('r2', 30), asstMsg('mr', 'Read done.', 40)]);
    await chat.load('latest');
    assert.equal(chat.list.querySelector('.chat-process'), readsProc, `reads clip (open=${initiallyOpen}) adopts process in-place`);
    assert.equal(readsProc.dataset.id, 'process:r1');
    assert.equal(readsProc.open, initiallyOpen, `reads clip preserves open=${initiallyOpen}`);
    // Clip r1 -> single tool r2 (reads group shrinks to single tool)
    f.setPage([...mkRead('r2', 30), asstMsg('mr', 'Read done.', 40)]);
    await chat.load('latest');
    assert.equal(chat.list.querySelector('.chat-process'), readsProc, `reads->single clip (open=${initiallyOpen}) adopts process in-place`);
    assert.equal(readsProc.dataset.id, 'process:r2');
    assert.equal(readsProc.open, initiallyOpen, `reads->single clip preserves open=${initiallyOpen}`);
  }

  // 12c. Clipping across a prose boundary NEVER leaks an earlier open process's state into a later collapsed process.
  chat.resetWindow();
  f.setPage([
    toolCall('t1', 'Bash', { command: 'one' }, 10),
    toolRes('t1', 'ok', 15),
    asstMsg('m1', 'Phase 1 prose.', 20),
    toolCall('t2', 'Bash', { command: 'two' }, 30),
    toolRes('t2', 'ok', 35),
    toolCall('t3', 'Bash', { command: 'three' }, 40),
    toolRes('t3', 'ok', 45),
    asstMsg('m2', 'Phase 2 prose.', 50),
  ]);
  await chat.load('latest');
  const openEarly = chat.list.querySelector('[data-id="process:t1"]');
  const closedLate = chat.list.querySelector('[data-id="process:t2"]');
  openEarly.open = true;
  closedLate.open = false;

  // Clip t1 + m1 + t2 -> only [t3, m2] survive; openEarly retires and closedLate is adopted as process:t3 staying collapsed.
  f.setPage([
    toolCall('t3', 'Bash', { command: 'three' }, 40),
    toolRes('t3', 'ok', 45),
    asstMsg('m2', 'Phase 2 prose.', 50),
  ]);
  await chat.load('latest');
  const surviving = chat.list.querySelectorAll('.chat-process');
  assert.equal(surviving.length, 1);
  assert.equal(surviving[0], closedLate, 'phase 2 process is adopted in-place without inheriting phase 1 node');
  assert.equal(surviving[0].dataset.id, 'process:t3');
  assert.equal(surviving[0].open, false, 'phase 1 open=true does not leak across prose boundary into phase 2');
});

test('13. Q25: Dead .chat-message-step rules are absent while primary .chat-message typography resets remain intact', () => {
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.equal(css.includes('.chat-message-step'), false);
  const firstResetIdx = css.indexOf('.chat-message .sv-text > :first-child { margin-top: 0; }');
  const lastResetIdx = css.indexOf('.chat-message .sv-text > :last-child { margin-bottom: 0; }');
  assert.ok(firstResetIdx >= 0 && lastResetIdx > firstResetIdx, 'primary .chat-message first/last-child resets exist');
});

test('14. Process labels use reliable timestamps only and expose running elapsed time (per-phase in multi-phase turns)', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'timed', 10),
    { ...toolCall('t1', 'Bash', { command: 'test' }, 20), at: '2026-01-01T00:00:00Z' },
    toolRes('t1', 'ok', 25),
    { ...asstMsg('m1', 'Phase 1.', 30), at: '2026-01-01T00:00:05Z' },
    { ...toolCall('t1b', 'Bash', { command: 'verify' }, 32), at: '2026-01-01T00:00:06Z' },
    toolRes('t1b', 'ok', 34),
    { ...asstMsg('m1b', 'Done.', 36), at: '2026-01-01T00:00:24Z' },
  ]);
  await f.chat.load('latest');
  const [procA, procB] = f.chat.list.querySelectorAll('.chat-process');
  assert.equal(procA.querySelector('.chat-process-label').textContent, '已工作 5 秒');
  assert.equal(procB.querySelector('.chat-process-label').textContent, '已工作 18 秒');
  assert.equal(procB.querySelector('.chat-process-elapsed').textContent, '');
  const unmanaged = f.chat.p.info.unmanaged;
  unmanaged.state = 'working';
  f.chat.renderRun(unmanaged);
  assert.equal(procA.dataset.running, 'false', 'settled earlier phase stays settled while turn works');
  assert.equal(procA.querySelector('.chat-process-label').textContent, '已工作 5 秒');
  assert.equal(procB.dataset.running, 'true', 'only the latest process follows run state when earlier tools completed');
  unmanaged.state = 'done';
  f.chat.renderRun(unmanaged);
  assert.equal(procB.dataset.running, 'false', 'completion without a new native row clears 进行中');
  assert.equal(procB.querySelector('.chat-process-label').textContent, '已工作 18 秒');
  delete unmanaged.state;

  f.setPage([
    userMsg('u2', 'unknown time', 40),
    { ...toolCall('t2', 'Bash', { command: 'test' }, 50), at: 'not-a-time' },
    toolRes('t2', 'ok', 55),
    { ...asstMsg('m2', 'Done without a reliable start.', 60), at: '2026-01-01T00:00:18Z' },
  ]);
  await f.chat.load('latest');
  assert.equal(f.chat.list.querySelector('.chat-process-label').textContent, '工作过程');

  const started = new Date(Date.now() - 8000).toISOString();
  f.setPage([
    userMsg('u3', 'running time', 70),
    { ...toolCall('t3', 'Bash', { command: 'sleep 10' }, 80), at: started },
    { ...asstMsg('m3', 'Still checking.', 90), at: new Date().toISOString() },
  ]);
  await f.chat.load('latest');
  const running = f.chat.list.querySelector('.chat-process');
  assert.equal(running.dataset.running, 'true');
  assert.equal(running.querySelector('.chat-process-label').textContent, '进行中');
  assert.match(running.querySelector('.chat-process-elapsed').textContent, /^\d+ (?:秒|分)/);
  assert.ok(running.querySelector('.chat-process-dot'));
});

test('15. user-notice stays in the main transcript in chronological order alongside visible prose across updates and reloads', async (t) => {
  const f = fixture(t);
  const parent = f.context.h('div.chat-turn-body');
  const n1 = {
    id: 'n1', call: 'n1', type: 'tool', kind: 'user-notice', name: 'send_message_to_user_async',
    message: '**已完成备份**\n第二行正文', text: '{"message":"raw arguments must stay hidden"}',
    done: true, failed: false, output: '',
  };
  const n2 = {
    id: 'n2', call: 'n2', type: 'tool', kind: 'user-notice', name: 'send_message_to_user_async',
    message: '第二条通知', text: '{"message":"raw two"}', done: true, failed: true, output: 'failed',
  };
  const tCheck = { id: 't-check', call: 't-check', type: 'tool', kind: 'command', name: 'Bash', label: '运行 check', text: '{"command":"check"}', done: true, failed: false, output: 'ok' };
  const rows = [n1, asstMsg('m1', 'Earlier progress.', 20), tCheck, n2, asstMsg('m2', 'Final answer.', 30)];
  f.chat.renderTurn(parent, rows, 'turn:notice');

  let notices = parent.querySelectorAll('.chat-user-notice');
  assert.equal(notices.length, 2);
  assert.deepEqual(notices.map((node) => node.dataset.id), ['n1', 'n2']);
  const n1Node = notices[0], n2Node = notices[1];
  assert.equal(n1Node.parentNode, parent);
  assert.equal(n2Node.parentNode, parent);
  assert.equal(n1Node.querySelector('strong').textContent, '已完成备份');
  assert.match(n1Node.textContent, /第二行正文/);
  assert.equal(n1Node._msgText, n1.message);
  assert.ok(n1Node.querySelector('.chat-copy'));
  assert.ok(n1Node.querySelector('.chat-quote'));
  assert.doesNotMatch(parent.textContent, /raw arguments|send_message_to_user_async/);
  assert.equal(n1Node.querySelector('.chat-user-notice-failure').hidden, true);
  assert.equal(n2Node.querySelector('.chat-user-notice-failure').hidden, false);
  assert.match(n2Node.textContent, /通知发送失败/);
  assert.deepEqual(parent.children.map((el) => el.dataset.id), ['n1', 'm1', 'process:t-check', 'n2', 'm2']);
  assert.equal(parent.querySelector('.chat-process').querySelector('.chat-user-notice'), null);
  assert.equal(parent.querySelector('.chat-question'), null);

  const updated = [n1, asstMsg('m1', 'Earlier progress.', 20), tCheck, { ...n2, failed: false, output: 'sent' }, asstMsg('m2', 'Final answer.', 30), asstMsg('m3', 'A later final answer.', 40)];
  f.chat.renderTurn(parent, updated, 'turn:notice');
  notices = parent.querySelectorAll('.chat-user-notice');
  assert.equal(notices.length, 2, 'result backfill and a later answer do not duplicate notices');
  assert.equal(notices[0], n1Node);
  assert.equal(notices[1], n2Node);
  assert.equal(n2Node.dataset.failed, 'false');
  assert.equal(n2Node.querySelector('.chat-user-notice-failure').hidden, true);
  assert.deepEqual(parent.children.map((el) => el.dataset.id), ['n1', 'm1', 'process:t-check', 'n2', 'm2', 'm3']);

  const reloaded = f.context.h('div.chat-turn-body');
  f.chat.renderTurn(reloaded, updated, 'turn:notice');
  assert.deepEqual(reloaded.children.map((el) => el.dataset.id), ['n1', 'm1', 'process:t-check', 'n2', 'm2', 'm3']);
  for (const notice of reloaded.querySelectorAll('.chat-user-notice')) assert.equal(notice.parentNode, reloaded);

  const projection = f.chat.projection;
  f.chat.projection = () => ({ groups: [{ children: [{ ...n1, done: false, label: n1.name }] }], activeToolLabel: undefined, lastUser: null });
  f.chat.renderRun({ state: 'working', stateStartedAt: 'invalid' });
  assert.doesNotMatch(f.chat.runText.textContent, /send_message_to_user_async/);
  f.chat.projection = projection;
});

test('16. Late timestamps, next user and history mode settle the SAME process node', async (t) => {
  const rows = [
    userMsg('u', 'test', 10),
    { ...toolCall('c', 'exec_command', { cmd: 'ls' }, 20), at: '2026-01-01T00:00:00Z' },
    toolRes('c', 'ok', 25),
  ];
  const text = { ...asstMsg('txt', 'final', 80), at: '2026-01-01T00:00:18Z' };
  const f = fixture(t), c = f.chat;
  const show = (items) => { c.items = new Map(items.map((item) => [item.id, item])); c.renderItems(false); };
  show(rows);
  const proc = c.list.querySelector('.chat-process');
  const tool = proc.querySelector('[data-id="c"]');
  proc.open = true;
  f.counts.markdown = 0;
  show([...rows, text]);
  assert.equal(c.list.querySelector('.chat-process'), proc, 'late final timestamp updates the existing process');
  assert.equal(proc.querySelector('[data-id="c"]'), tool);
  assert.equal(proc.open, true);
  assert.equal(proc.querySelector('.chat-process-label').textContent, '已工作 18 秒');
  assert.equal(f.counts.markdown, 1, 'only the late answer renders Markdown');

  c.renderRun({ state: 'working' });
  assert.equal(proc.dataset.running, 'true');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '进行中');
  show([...rows, text, userMsg('u2', 'next', 110)]);
  c.renderRun({ state: 'working' });
  assert.equal(c.list.querySelector('.chat-process'), proc, 'old DOM is retained after the next user arrives');
  assert.equal(proc.querySelector('[data-id="c"]'), tool);
  assert.equal(proc.open, true);
  assert.equal(proc.dataset.running, 'false');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '已工作 18 秒');
  assert.equal(proc.querySelector('.chat-process-elapsed').textContent, '');

  const g = fixture(t);
  g.chat.mode = 'history';
  g.chat.currentCard = () => ({ state: 'working' });
  g.chat.items = new Map([...rows, text].map((item) => [item.id, item]));
  g.chat.renderItems(false);
  const historical = g.chat.list.querySelector('.chat-process');
  assert.equal(historical.dataset.running, 'false');
  assert.equal(historical.querySelector('.chat-process-label').textContent, '已工作 18 秒');
  g.chat.renderRun({ state: 'working' });
  assert.equal(historical.dataset.running, 'false');
  assert.equal(historical.querySelector('.chat-process-label').textContent, '已工作 18 秒');

  const h = fixture(t);
  const pending = [
    userMsg('hu', 'history pending', 10),
    { ...toolCall('hc', 'exec_command', { cmd: 'sleep 10' }, 20), at: '2026-01-01T00:00:00Z' },
  ];
  h.chat.items = new Map(pending.map((item) => [item.id, item]));
  h.chat.mode = 'history';
  h.chat.currentCard = () => ({ state: 'working' });
  h.chat.renderItems(false);
  const pendingProc = h.chat.list.querySelector('.chat-process');
  assert.equal(pendingProc.dataset.running, 'false');
  assert.equal(pendingProc.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(pendingProc.querySelector('.chat-process-elapsed').textContent, '');
  h.chat.renderRun({ state: 'working' });
  assert.equal(pendingProc.dataset.running, 'false');

  h.chat.mode = 'latest';
  h.chat.currentCard = () => null;
  h.chat.renderItems(false);
  assert.equal(h.chat.list.querySelector('.chat-process'), pendingProc, 'mode-only changes reuse the process');
  assert.equal(pendingProc.dataset.running, 'true', 'latest pending tool keeps no-card running compatibility');
  assert.equal(pendingProc.querySelector('.chat-process-label').textContent, '进行中');
  h.chat.mode = 'history';
  h.chat.currentCard = () => ({ state: 'working' });
  h.chat.renderItems(false);
  assert.equal(h.chat.list.querySelector('.chat-process'), pendingProc);
  assert.equal(pendingProc.dataset.running, 'false');
  assert.equal(pendingProc.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(pendingProc.querySelector('.chat-process-elapsed').textContent, '');
});

test('17. Explicit done/error settle an unreturned Claude/Codex tool across replay and page changes', async (t) => {
  for (const engine of ['claude', 'codex']) {
    for (const end of [{ state: 'done' }, { state: 'done', interrupted: true }, { state: 'error' }]) {
      const f = fixture(t, engine);
      const run = f.chat.p.info.unmanaged;
      Object.assign(run, { state: 'working', interrupted: false, stateStartedAt: '2026-01-01T00:00:00Z' });
      const answer = end.state === 'error' ? 'Failed.' : end.interrupted ? 'Interrupted.' : 'Done.';
      const rows = [
        userMsg('u1', 'run until stopped'),
        { ...toolCall('t1', engine === 'claude' ? 'Bash' : 'exec_command', engine === 'claude' ? { command: 'sleep 60' } : { cmd: 'sleep 60' }, 20), at: '2026-01-01T00:00:00Z' },
        { ...asstMsg('m1', answer, 30), at: '2026-01-01T00:00:18Z' },
      ];
      const context = `${engine} ${end.state}${end.interrupted ? '+interrupted' : ''}`;
      f.setPage(rows);
      await f.chat.load('latest');
      const proc = f.chat.list.querySelector('.chat-process');
      assert.equal(proc.dataset.running, 'true', `${context}: working starts active`);
      proc.open = true;

      Object.assign(run, end);
      f.chat.renderRun(run);
      assert.equal(proc.dataset.running, 'false', `${context}: terminal state overrides the missing result`);
      assert.equal(proc.querySelector('.chat-process-label').textContent, '已工作 18 秒', context);
      assert.equal(proc.querySelector('.chat-process-elapsed').textContent, '', context);
      assert.equal(f.chat.runStatus.hidden, true, `${context}: existing non-busy controls stay unchanged`);

      f.setPage(rows);
      await f.chat.load('latest');
      assert.equal(f.chat.list.querySelector('.chat-process'), proc, `${context}: replay reuses the process`);
      assert.equal(f.chat.list.querySelectorAll('.chat-process').length, 1, context);
      assert.equal(f.chat.list.querySelectorAll('[data-id="m1"]').length, 1, context);
      assert.equal(proc.open, true, `${context}: replay preserves manual disclosure`);
      assert.equal(proc.dataset.running, 'false', `${context}: replay does not resurrect 进行中`);
      assert.equal(proc.querySelector('.chat-process-label').textContent, '已工作 18 秒', context);

      f.chat.mode = 'history';
      f.chat.renderItems(false);
      Object.assign(run, { state: 'working', interrupted: false });
      f.chat.renderRun(run);
      assert.equal(proc.dataset.running, 'false', `${context}: history does not follow the live run`);
      f.chat.mode = 'latest';
      Object.assign(run, end);
      f.chat.renderItems(false);
      f.chat.renderRun(run);
      assert.equal(f.chat.list.querySelector('.chat-process'), proc, context);
      assert.equal(proc.dataset.running, 'false', `${context}: returning to latest stays settled`);
      assert.equal(proc.open, true, context);
    }
  }
});

test('18. Codex waiting ask.async and unknown state retain pending-tool activity without changing busy controls', async (t) => {
  const f = fixture(t, 'codex');
  const run = f.chat.p.info.unmanaged;
  Object.assign(run, { state: 'working', stateStartedAt: '2026-01-01T00:00:00Z' });
  const rows = [
    userMsg('u1', 'continue while the async question is open'),
    { ...toolCall('t1', 'exec_command', { cmd: 'sleep 60' }, 20), at: '2026-01-01T00:00:00Z' },
    { ...asstMsg('m1', 'Continuing while the asynchronous question is open.', 30), at: '2026-01-01T00:00:18Z' },
  ];
  f.setPage(rows);
  await f.chat.load('latest');
  const proc = f.chat.list.querySelector('.chat-process');
  assert.equal(proc.dataset.running, 'true');
  assert.equal(f.chat.runStatus.hidden, false);

  Object.assign(run, { state: 'waiting', ask: { async: true, question: 'Continue?' } });
  f.chat.renderRun(run);
  assert.equal(f.chat.runStatus.hidden, true, 'waiting keeps the existing non-busy status controls');
  assert.equal(proc.dataset.running, 'true', 'an async question must not settle a still-pending Codex tool');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '进行中');

  f.setPage(rows);
  await f.chat.load('latest');
  assert.equal(f.chat.list.querySelector('.chat-process'), proc);
  assert.equal(proc.dataset.running, 'true', 'waiting replay retains pending-tool activity');

  delete run.ask;
  run.state = 'unknown';
  f.chat.renderRun(run);
  assert.equal(f.chat.runStatus.hidden, true, 'unknown state keeps the existing non-busy status controls');
  assert.equal(proc.dataset.running, 'true', 'unknown state retains the pending-tool fallback');

  run.state = 'done';
  f.chat.renderRun(run);
  assert.equal(proc.dataset.running, 'false', 'a later explicit done still settles the process');
});

test('19. Bug 07: incremental 3-phase [prose1, tool1, prose2, tool2, prose3] keeps all progress prose visible in order across streaming and reload (Codex & Claude)', async (t) => {
  for (const engine of ['codex', 'claude']) {
    const f = fixture(t, engine);
    const run = f.chat.p.info.unmanaged;
    Object.assign(run, { state: 'working', stateStartedAt: '2026-01-01T00:00:00Z' });
    const mkTool = (id, cmd, offset, at) => ({
      ...toolCall(id, engine === 'claude' ? 'Bash' : 'exec_command', engine === 'claude' ? { command: cmd } : { cmd }, offset),
      at,
    });
    const u1 = userMsg('u1', 'execute three phases', 10);
    const prose1 = { ...asstMsg('prose1', 'Phase 1: starting inspection.', 20), at: '2026-01-01T00:00:01Z' };
    const t1 = mkTool('tool1', 'echo step1', 30, '2026-01-01T00:00:02Z');
    const r1 = toolRes('tool1', 'step1 ok', 35);
    const prose2 = { ...asstMsg('prose2', 'Phase 2: inspection complete, running verification.', 40), at: '2026-01-01T00:00:10Z' };
    const t2 = mkTool('tool2', 'echo step2', 50, '2026-01-01T00:00:12Z');
    const r2 = toolRes('tool2', 'step2 ok', 55);
    const prose3 = { ...asstMsg('prose3', 'Phase 3: all checks passed.', 60), at: '2026-01-01T00:00:25Z' };

    // Step 1: prose1 arrives -> visible directly with 0 processes.
    f.setPage([u1, prose1]);
    await f.chat.load('latest');
    let turnBody = f.chat.list.querySelector('.chat-turn-body');
    assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['prose1'], `${engine}: phase 1a`);
    const prose1Node = turnBody.children[0];

    // Step 2: tool1 starts -> [prose1, process:tool1(running)].
    f.counts.markdown = 0;
    f.setPage([u1, prose1, t1]);
    await f.chat.load('latest');
    assert.equal(f.counts.markdown, 0, `${engine}: prose1 not re-parsed when tool1 starts`);
    assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['prose1', 'process:tool1'], `${engine}: phase 1b`);
    assert.equal(turnBody.children[0], prose1Node);
    const proc1Node = turnBody.children[1];
    assert.equal(proc1Node.dataset.running, 'true');
    assert.equal(proc1Node.querySelector('.chat-process-label').textContent, '进行中');

    // Step 3: tool1 completes + prose2 arrives -> [prose1, process:tool1(isLast=true), prose2].
    f.counts.markdown = 0;
    f.setPage([u1, prose1, t1, r1, prose2]);
    await f.chat.load('latest');
    assert.equal(f.counts.markdown, 1, `${engine}: only prose2 parses Markdown`);
    assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['prose1', 'process:tool1', 'prose2'], `${engine}: phase 2a`);
    assert.equal(turnBody.children[0], prose1Node);
    assert.equal(turnBody.children[1], proc1Node);
    const prose2Node = turnBody.children[2];
    assert.equal(proc1Node._procIsLast, true);
    assert.equal(proc1Node.dataset.running, 'true', `${engine}: still working with proc1 as last process`);
    proc1Node.open = true;

    // Step 4: tool2 starts -> proc1 transitions last->non-last and clears data-running="true" immediately!
    f.counts.markdown = 0;
    f.setPage([u1, prose1, t1, r1, prose2, t2]);
    await f.chat.load('latest');
    assert.equal(f.counts.markdown, 0, `${engine}: prose1 & prose2 stay mounted without re-parse`);
    assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['prose1', 'process:tool1', 'prose2', 'process:tool2'], `${engine}: phase 2b`);
    assert.equal(turnBody.children[0], prose1Node);
    assert.equal(turnBody.children[1], proc1Node);
    assert.equal(turnBody.children[2], prose2Node);
    assert.equal(proc1Node.open, true, `${engine}: proc1 manual open state preserved`);
    assert.equal(proc1Node._procIsLast, false, `${engine}: proc1 transitioned to non-last`);
    assert.equal(proc1Node.dataset.running, 'false', `${engine}: proc1 clears data-running immediately on last->non-last`);
    assert.equal(proc1Node.querySelector('.chat-process-label').textContent, '已工作 8 秒', `${engine}: proc1 shows settled duration`);
    const proc2Node = turnBody.children[3];
    assert.equal(Boolean(proc2Node.open), false);
    assert.equal(proc2Node._procIsLast, true);
    assert.equal(proc2Node.dataset.running, 'true');
    assert.equal(proc2Node.querySelector('.chat-process-label').textContent, '进行中');

    // Step 5: tool2 completes + prose3 arrives + turn finishes -> all 3 prose messages visible in order, both processes settled.
    f.counts.markdown = 0;
    f.setPage([u1, prose1, t1, r1, prose2, t2, r2, prose3]);
    await f.chat.load('latest');
    assert.equal(f.counts.markdown, 1, `${engine}: only prose3 parses Markdown`);
    run.state = 'done';
    f.chat.renderRun(run);
    assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['prose1', 'process:tool1', 'prose2', 'process:tool2', 'prose3'], `${engine}: phase 3`);
    assert.equal(turnBody.children[0], prose1Node);
    assert.equal(turnBody.children[1], proc1Node);
    assert.equal(turnBody.children[2], prose2Node);
    assert.equal(turnBody.children[3], proc2Node);
    assert.equal(proc1Node.dataset.running, 'false');
    assert.equal(proc2Node.dataset.running, 'false');
    assert.equal(proc1Node.querySelector('.chat-process-label').textContent, '已工作 8 秒');
    assert.equal(proc2Node.querySelector('.chat-process-label').textContent, '已工作 13 秒');
    assert.equal(turnBody.querySelector('.chat-process .chat-message'), null);
    assert.equal(turnBody.querySelector('.chat-message-step'), null);

    // Step 6: Full reload reproduces exact chronological 5-child layout with both processes collapsed and settled.
    f.chat.resetWindow();
    f.setPage([u1, prose1, t1, r1, prose2, t2, r2, prose3]);
    await f.chat.load('latest');
    const reloadedBody = f.chat.list.querySelector('.chat-turn-body');
    assert.deepEqual(reloadedBody.children.map((el) => el.dataset.id), ['prose1', 'process:tool1', 'prose2', 'process:tool2', 'prose3'], `${engine}: reload layout`);
    const reloadedProcs = reloadedBody.querySelectorAll('.chat-process');
    assert.equal(reloadedProcs.length, 2);
    assert.equal(Boolean(reloadedProcs[0].open), false);
    assert.equal(Boolean(reloadedProcs[1].open), false);
    assert.equal(reloadedProcs[0].dataset.running, 'false');
    assert.equal(reloadedProcs[1].dataset.running, 'false');
    assert.equal(reloadedProcs[0].querySelector('.chat-process-label').textContent, '已工作 8 秒');
    assert.equal(reloadedProcs[1].querySelector('.chat-process-label').textContent, '已工作 13 秒');
    assert.equal(reloadedBody.querySelector('.chat-process .chat-message'), null);
  }
});

test('20. CSL-1: revealProcessReads(!programmatic) reconciles after lazy reads mount, suppresses delayed native async toggle, and leaves no stale WeakMap entries when already open', async (t) => {
  const f = fixture(t);
  const { chat, dispatch } = f;
  f.setPage([
    userMsg('u1', 'inspect two files', 10),
    toolCall('r1', 'Read', { file_path: '/fixture/alpha.js' }, 20),
    toolRes('r1', 'alpha content', 25),
    toolCall('r2', 'Read', { file_path: '/fixture/beta.js' }, 30),
    toolRes('r2', 'beta content', 35),
    asstMsg('a1', 'Done inspecting.', 40),
  ]);
  await chat.load('latest');

  const geom = { w: 600, h: 500, sh: 1000, top: 0 };
  let scrollTop = 0;
  Object.defineProperty(chat.scroller, 'clientWidth', { get: () => geom.w, configurable: true });
  Object.defineProperty(chat.scroller, 'clientHeight', { get: () => geom.h, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollHeight', { get: () => geom.sh, configurable: true });
  Object.defineProperty(chat.scroller, 'scrollTop', {
    get: () => scrollTop,
    set: (v) => { scrollTop = Math.max(0, Math.min(Number(v) || 0, Math.max(0, geom.sh - geom.h))); },
    configurable: true,
  });

  const proc = chat.list.querySelector('.chat-process');
  const reads = proc.querySelector('[data-tool="reads"]');
  assert.ok(proc && reads, 'process with nested lazy reads group exists');
  assert.equal(Boolean(reads.chatFilled), false);

  // Wire Event + dispatchEvent on reads so dispatchDisclosureToggle(reads) runs browser-accurate capture + target listeners.
  f.context.Event = class { constructor(type) { this.type = type; } };
  reads.dispatchEvent = (ev) => dispatch(reads, ev.type || 'toggle');
  // Opening proc adds <= 48px (collapsed reads summary); lazy() mounting .chat-read-run adds +500px!
  let procOpen = false;
  Object.defineProperty(proc, 'open', {
    get: () => procOpen,
    set: (v) => { procOpen = Boolean(v); geom.sh = procOpen ? (reads.chatFilled ? 1530 : 1030) : 1000; },
    configurable: true,
  });
  reads.addEventListener('toggle', () => {
    if (reads.open && reads.chatFilled) geom.sh = 1530;
  });

  chat.mode = 'latest';
  chat.bottom();
  assert.equal(chat.stuck, true);
  assert.equal(chat.jump.hidden, true);
  assert.equal(chat.lastScrollGeom.sh, 1000);

  // Case A: User expands .chat-process (programmatic=false, wasOpen=false).
  // Capture on proc reconciles at 1030 (still within 48px -> stuck stays true), then target listener runs
  // revealProcessReads(proc, { programmatic: false }): sync dispatch must NOT be suppressed so deferred
  // microtask reconciles post-fill height 1530, AND programmaticToggle must be armed for the delayed native toggle.
  proc.open = true;
  dispatch(proc, 'toggle');
  assert.equal(reads.open, true);
  assert.equal(reads.chatFilled, true, 'lazy() mounted .chat-read-run synchronously');
  assert.equal(geom.sh, 1530);
  await Promise.resolve();
  assert.equal(chat.stuck, false, 'post-fill microtask reconciles stuck=false after reads mount');
  assert.equal(chat.jump.hidden, false, 'jump button appears after post-fill reconciliation');
  assert.equal(chat.lastScrollGeom.sh, 1530, 'lastScrollGeom records post-fill scrollHeight');
  assert.equal(chat.programmaticToggle.has(reads), true, 'programmaticToggle armed for browser delayed native async toggle');

  // Delayed browser native async toggle fires later on `reads` after a new layout pin -> MUST be suppressed!
  chat.pinToBottomAfterLayout({ immediate: true });
  assert.equal(chat.pinningLayout, true);
  dispatch(reads, 'toggle');
  assert.equal(chat.pinningLayout, true, 'delayed native async toggle on reads is suppressed and keeps layout pin alive');
  assert.equal(chat.programmaticToggle.has(reads), false, 'delayed native async toggle consumed programmaticToggle entry');

  // Case B: child.open is ALREADY true with !child.chatProcessOpened (programmatic=true and programmatic=false).
  // No browser open-state transition occurs -> must NOT leave stale WeakMap entries!
  for (const programmatic of [true, false]) {
    reads.chatProcessOpened = false;
    reads.open = true;
    chat.revealProcessReads(proc, { programmatic });
    assert.equal(chat.programmaticToggle.has(reads), false, `already-open reads (programmatic=${programmatic}) leaves no stale programmaticToggle entry`);
  }
});

test('21. Codex commentary phase updates stay visible with adjacent tools and final_answer across streaming and reload', async (t) => {
  const f = fixture(t, 'codex');
  const noted = (id, text, phase, offset) => ({ ...asstMsg(id, text, offset), phase });
  const u1 = userMsg('u1', 'investigate codex progress', 10);
  const t1 = toolCall('t1', 'exec_command', { cmd: 'git status' }, 20), r1 = toolRes('t1', 'clean', 25);
  const c1 = noted('c1', 'First progress summary.', 'commentary', 30);
  const t2 = toolCall('t2', 'exec_command', { cmd: 'go test ./...' }, 40), r2 = toolRes('t2', 'ok', 45);
  const c2 = noted('c2', 'Second progress summary.', 'commentary', 50);
  const c3 = noted('c3', 'Third progress summary.', 'commentary', 55);
  const t3 = toolCall('t3', 'exec_command', { cmd: 'go vet ./...' }, 60), r3 = toolRes('t3', 'ok', 65);
  const f1 = noted('f1', 'Final answer.', 'final_answer', 70);

  // Streaming phase 1: first commentary is visible beside its collapsed process.
  f.setPage([u1, t1, r1, c1]);
  await f.chat.load('latest');
  let turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t1', 'c1']);
  assert.equal(turnBody.querySelector('.chat-process .chat-message'), null);
  assert.equal(turnBody.querySelector('[data-id="c1"]').dataset.phase, 'commentary');
  const c1Node = turnBody.children[1];

  // Streaming phase 2: earlier commentary is kept in place; new process and commentary append visibly.
  f.setPage([u1, t1, r1, c1, t2, r2, c2, c3]);
  await f.chat.load('latest');
  assert.deepEqual(turnBody.children.map((el) => el.dataset.id), ['process:t1', 'c1', 'process:t2', 'c2', 'c3']);
  assert.equal(turnBody.children[1], c1Node, 'earlier commentary keeps its DOM node');
  assert.equal(turnBody.querySelector('.chat-process .chat-message'), null);

  // Final answer arrives: every commentary update plus the final answer stays readable in order.
  f.setPage([u1, t1, r1, c1, t2, r2, c2, c3, t3, r3, f1]);
  await f.chat.load('latest');
  assert.deepEqual(
    turnBody.children.map((el) => el.dataset.id),
    ['process:t1', 'c1', 'process:t2', 'c2', 'c3', 'process:t3', 'f1'],
    'all commentary updates and the final answer stay directly in .chat-turn-body',
  );
  assert.equal(turnBody.querySelector('.chat-process .chat-message'), null, 'commentary prose never folds into .chat-process');
  assert.deepEqual(
    turnBody.querySelectorAll('.chat-message[data-phase="commentary"]').map((el) => el.dataset.id),
    ['c1', 'c2', 'c3'],
  );
  for (const proc of turnBody.querySelectorAll('.chat-process')) {
    assert.equal(Boolean(proc.open), false, 'tool activity still starts collapsed');
  }
  assert.equal(turnBody.querySelector('[data-id="c1"]').dataset.phase, 'commentary');
  assert.equal(turnBody.querySelector('[data-id="f1"]').dataset.phase, 'final_answer');
  for (const [id, re] of [['c1', /First progress summary/], ['c2', /Second progress summary/], ['c3', /Third progress summary/], ['f1', /Final answer/]]) {
    const node = turnBody.querySelector(`[data-id="${id}"]`);
    assert.ok(node, id);
    assert.equal(node.closest('.chat-process'), null, `${id} is top-level`);
    assert.equal(node.classList.contains('chat-message'), true, id);
    assert.match(node.textContent, re);
  }

  // Dead in-process commentary styling is removed and commentary actions cannot overlap the next row.
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.doesNotMatch(css, /\.chat-process-body > \.chat-message\[data-phase="commentary"\]/);
  assert.match(css, /\.chat-message-actions \{ margin: 0 0 -8px 12px; \}/);
});


