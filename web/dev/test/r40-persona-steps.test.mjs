// Persona-style intermediate phase folding in Chat UI (r40).
// Covers flat single-message turns, multi-phase folding into <details class="chat-process">,
// active running turns, manual open-state preservation across live polls, auto-expansion
// on locateMessage / locateCommentSource, plan/question pinning, keyboard disclosure nav,
// turn-images ordering, DOM reuse on fold, and dark/light contrast compliance.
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

test('2. Multi-phase turn folds [act1, msg1, act2, msg2, act3] into ONE collapsed .chat-process while keeping finalMsg visible outside', async (t) => {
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
  assert.equal(procs.length, 1, 'all earlier steps collapse into ONE unified .chat-process');
  assert.equal(turnBody.children.length, 2, 'top-level turn body has [process, finalMsg]');

  const proc = procs[0];
  assert.equal(Boolean(proc.open), false, '.chat-process is collapsed by default');
  assert.equal(proc.dataset.failed, 'true');
  assert.equal(proc.dataset.running, 'false');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(proc.querySelector('.chat-process-failure').textContent, '失败');

  // 一次展开即按时间看到思考、逐条工具和阶段正文，没有第二层计数。
  const procBody = proc.querySelector('.chat-process-body');
  assert.deepEqual(procBody.children.map((el) => el.dataset.id), ['th1', 'reads:t1', 'm1', 'th2', 't3', 'm2', 'th3', 't4', 't5']);
  assert.equal(proc.querySelector('.chat-activity'), null);
  assert.equal(procBody.children[2].classList.contains('chat-message-step'), true);
  assert.equal(procBody.children[5].classList.contains('chat-message-step'), true);
  proc.open = true;
  f.dispatch(proc, 'toggle');
  const reads = procBody.children[1];
  assert.equal(reads.open, true, 'opening the process lazily reveals each read target');
  assert.deepEqual(reads.querySelector('.chat-read-run').children.map((el) => el.dataset.id), ['t1', 't2']);
  reads.open = false;
  proc.open = false;
  f.dispatch(proc, 'toggle');
  proc.open = true;
  f.dispatch(proc, 'toggle');
  assert.equal(reads.open, false, 'a manual reads collapse is not overridden on later process toggles');

  // Final message stays visible outside in full primary typography (no .chat-message-step)
  const finalNode = turnBody.children[1];
  assert.equal(finalNode.dataset.id, 'm3');
  assert.equal(finalNode.classList.contains('chat-message'), true);
  assert.equal(finalNode.classList.contains('chat-message-step'), false);
  assert.match(finalNode.textContent, /Final summary: bug fixed/);

  // 只有多条正文时保留阶段折叠，但不生成计数文案。
  f.setPage([
    userMsg('u2', 'two replies', 10),
    asstMsg('x1', 'step one', 20),
    asstMsg('x2', 'final reply', 30),
  ]);
  await f.chat.load('latest');
  const proc2 = f.chat.list.querySelector('.chat-process');
  assert.equal(proc2.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(proc2.querySelector('.chat-process-failure').textContent, '');
  assert.equal(proc2.dataset.failed, 'false');

  // 未完成的工具让唯一入口显示进行中，结果回填后恢复工作过程。
  f.setPage([
    userMsg('u3', 'bg tool', 10),
    toolCall('bg1', 'Bash', { command: 'sleep 10' }, 20),
    asstMsg('y1', 'Started background command.', 30),
    asstMsg('y2', 'Continuing with next step.', 40),
  ]);
  await f.chat.load('latest');
  const proc3 = f.chat.list.querySelector('.chat-process');
  assert.equal(proc3.dataset.running, 'true');
  assert.equal(proc3.querySelector('.chat-process-label').textContent, '进行中');

  f.setPage([
    userMsg('u3', 'bg tool', 10),
    toolCall('bg1', 'Bash', { command: 'sleep 10' }, 20),
    asstMsg('y1', 'Started background command.', 30),
    asstMsg('y2', 'Continuing with next step.', 40),
    toolRes('bg1', 'done', 50),
  ]);
  await f.chat.load('latest');
  assert.equal(proc3.dataset.running, 'false');
  assert.equal(proc3.querySelector('.chat-process-label').textContent, '工作过程');
});

test('3. Active trailing work joins the SAME process while the latest message stays outside', async (t) => {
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
  assert.equal(turnBody.children.length, 2, 'top-level turn body has [process, latestMsg]');
  assert.equal(turnBody.children[0].classList.contains('chat-process'), true);
  const proc = turnBody.children[0];
  assert.equal(proc.querySelector('.chat-process-label').textContent, '进行中');
  assert.equal(turnBody.children[1].dataset.id, 'm2');
  assert.equal(turnBody.children[1].classList.contains('chat-message-step'), false);
  assert.equal(proc.dataset.running, 'true');
  assert.ok(proc.querySelector('[data-id="t3"]'), 'activity after the latest body is inside the same entry');
  assert.equal(turnBody.querySelectorAll('.chat-process').length, 1);
  assert.equal(turnBody.querySelector('.chat-activity'), null);
});

test('4. Manual open state on .chat-process survives live polls AND folding reuses existing message/tool DOM nodes with zero Markdown re-parse', async (t) => {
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
  const proc = turnBody.querySelector('.chat-process');
  const tool1Node = proc.querySelector('[data-id="t1"]');
  const m1Node = turnBody.querySelector('.chat-message');
  assert.equal(Boolean(proc.open), false);
  tool1Node.open = true;

  // Poll 2把 m1 移入既有 process，继续复用工具和消息 DOM。
  f.counts.markdown = 0;
  const poll2 = [
    ...poll1,
    toolCall('t2', 'Bash', { command: 'test' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'Second progress note.', 50),
  ];
  f.setPage(poll2);
  await f.chat.load('latest');

  assert.equal(f.counts.markdown, 1, 'only new m2 parses Markdown; folded m1 reuses its DOM node');
  assert.equal(turnBody.querySelector('.chat-process'), proc, 'stable process ID reuses the original node');
  assert.equal(Boolean(proc.open), false, 'process remains collapsed until the user opens it');
  assert.equal(proc.querySelector('[data-id="t1"]'), tool1Node, 'tool DOM node preserved on fold');
  assert.equal(tool1Node.open, true, 'tool manual open state preserved on fold');
  assert.equal(proc.querySelector('.chat-message'), m1Node, 'm1 DOM node preserved on fold');
  assert.equal(m1Node.classList.contains('chat-message-step'), true);

  // User manually opens .chat-process, then Poll 3 arrives with act3 + m3!
  proc.open = true;
  const m2Node = turnBody.children[1];
  f.counts.markdown = 0;
  const poll3 = [
    ...poll2,
    toolCall('t3', 'Bash', { command: 'build' }, 60),
    toolRes('t3', 'ok', 65),
    asstMsg('m3', 'Final result.', 70),
  ];
  f.setPage(poll3);
  await f.chat.load('latest');

  assert.equal(f.counts.markdown, 1, 'only new m3 parses Markdown; m2 moves into process without re-parsing');
  assert.equal(turnBody.querySelector('.chat-process'), proc, 'stable process ID retains exact DOM node');
  assert.equal(proc.open, true, 'user manual open state is preserved across live polls');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(proc.querySelectorAll('.chat-message')[1], m2Node, 'm2 DOM node reused inside .chat-process');
  assert.equal(m2Node.classList.contains('chat-message-step'), true);
  assert.equal(turnBody.children[1].dataset.id, 'm3');
  assert.equal(turnBody.children[1].classList.contains('chat-message-step'), false);
});

test('5. locateMessage and locateCommentSource targeting an intermediate message auto-open collapsed .chat-process', async (t) => {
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

  let proc = f.chat.list.querySelector('.chat-process');
  assert.equal(Boolean(proc.open), false);

  // 5a. Search locateMessage targets intermediate m1 -> auto-opens .chat-process and highlights query!
  let toggleEvents = 0;
  proc.addEventListener('toggle', () => toggleEvents++);
  await f.chat.locateMessage({ id: 'm1', offset: 30 }, 'needle');
  assert.equal(f.chat.list.querySelector('.chat-process'), proc, 'locateMessage preserves existing .chat-process node');
  assert.equal(proc.open, true, 'locateMessage auto-opens enclosing .chat-process');
  assert.equal(toggleEvents, 1, 'locateMessage dispatches toggle once when opening .chat-process');
  const m1Node = proc.querySelector('.chat-message');
  assert.equal(m1Node.classList.contains('chat-location'), true);
  assert.equal(m1Node.querySelector('mark[data-chat-find]')?.textContent, 'needle');

  // 5b. Collapse .chat-process again, then jump via locateCommentSource (by messageId and by offset)!
  proc.open = false;
  toggleEvents = 0;
  const locatedById = f.chat.locateCommentSource({ messageId: 'm1', offset: 30 });
  assert.equal(locatedById, m1Node);
  assert.equal(proc.open, true, 'locateCommentSource by messageId auto-opens enclosing .chat-process');
  assert.equal(toggleEvents, 1);
  assert.equal(m1Node.dataset.commentFlash, 'true');

  proc.open = false;
  toggleEvents = 0;
  const locatedByOffset = f.chat.locateCommentSource({ offset: 30 });
  assert.equal(locatedByOffset, m1Node);
  assert.equal(proc.open, true, 'locateCommentSource by offset auto-opens enclosing .chat-process');
  assert.equal(toggleEvents, 1);
});

test('6. plan and question blocks are NEVER folded inside .chat-process, and turn-images stays visible above finalMsg', async (t) => {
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
  assert.equal(procs.length, 1, 'plans/questions never split a turn into multiple entries');
  for (const proc of procs) {
    assert.equal(proc.querySelector('[data-tool="plan"]'), null, 'plan must NEVER be inside .chat-process');
    assert.equal(proc.querySelector('[data-tool="question"]'), null, 'question must NEVER be inside .chat-process');
  }
  const topIds = turnBody.children.map((el) => el.dataset.id);
  const planIdx = topIds.indexOf('plan1');
  const qIdx = topIds.indexOf('q1');
  const imgIdx = turnBody.children.findIndex((el) => el.classList.contains('chat-turn-images'));
  const finalIdx = topIds.indexOf('m3');
  assert.ok(planIdx >= 0, 'plan is a direct child of .chat-turn-body');
  assert.ok(qIdx > planIdx, 'question is a direct child of .chat-turn-body after plan');
  assert.ok(imgIdx >= 0 && finalIdx === imgIdx + 1, 'turn-images sits directly above visible finalMsg outside .chat-process');
  // 主对话保留 process、plan、question、图片与最终正文；后续工具仍归入同一 process。
  assert.equal(turnBody.children[0].classList.contains('chat-process'), true);
  assert.equal(turnBody.children[planIdx + 1], turnBody.children[qIdx], 'pinned blocks stay adjacent without a second process');
  assert.ok(procs[0].querySelector('[data-id="t3"]'), 'tool after the question joins the same chronological process');
});

test('7. Keyboard disclosure navigation supports .chat-process (ArrowRight/ArrowLeft/ArrowDown/Escape)', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'keyboard nav', 10),
    toolCall('t1', 'Bash', { command: 'echo 1' }, 20),
    toolRes('t1', '1', 25),
    asstMsg('m1', 'Step 1', 30),
    toolCall('t2', 'Bash', { command: 'echo 2' }, 40),
    toolRes('t2', '2', 45),
    asstMsg('m2', 'Final', 50),
  ]);
  await f.chat.load('latest');

  const proc = f.chat.list.querySelector('.chat-process');
  const procSummary = proc.children[0];
  assert.equal(procSummary.getAttribute('tabindex'), '0');
  procSummary.focus();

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
  const stepCopy = proc.querySelector('.chat-message-step .chat-copy');
  stepCopy.focus();
  f.dispatch(stepCopy, 'keydown', { key: 'Escape' });
  assert.equal(proc.open, false);
  assert.equal(f.document.activeElement, procSummary);
});

test('8. Design-system CSS tokens & WCAG AA contrast for .chat-process and .chat-message-step in dark & light themes', () => {
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.match(css, /\.chat-process > summary \{[^}]*width:\s*fit-content/);
  assert.match(css, /\.chat-process-body \{[^}]*border-left:\s*1\.5px solid var\(--border\)/);
  assert.match(css, /\.chat-process-body > \.chat-tool \{[^}]*font-size:\s*var\(--fs-md\)/);
  assert.match(css, /\.chat-process-body \.chat-tool-done \{[^}]*order:\s*-1;[^}]*font-size:\s*0;/);
  assert.match(css, /\.chat-process-body \.chat-tool-chevron \{[^}]*order:\s*2;[^}]*margin-left:\s*auto;/);
  assert.match(css, /\.chat-process-body \.chat-tool > summary:focus-visible \{[^}]*outline:\s*2px solid var\(--ring\);/);
  assert.match(css, /\.chat-message\.chat-message-step \{[^}]*color:\s*var\(--muted-foreground\);[^}]*font-size:\s*var\(--fs-md\);[^}]*line-height:\s*1\.6;/);
  assert.match(css, /\.agent-chat \.chat-process-dot \{[^}]*background:\s*var\(--agent-working\)/);

  const dark = reader(darkRoot);
  const light = reader(lightRoot, dark);
  for (const [theme, tok, surfaceToken] of [['dark', dark, 'background'], ['light', light, 'pane']]) {
    const summaryBg = tok('card');
    const runningBg = mix(tok('agent-working'), 0.08, tok('card'));
    const summaryHoverBg = mix(tok('agent-working'), 0.12, tok('card'));
    const failureBg = mix(tok('status-bad'), 0.12, tok('card'));
    const chatSurface = tok(surfaceToken);

    assert.ok(ratio(tok('muted-foreground'), summaryBg) >= 4.5, `${theme} process summary text contrast`);
    assert.ok(ratio(tok('foreground'), summaryHoverBg) >= 4.5, `${theme} process summary hover/open text contrast`);
    assert.ok(ratio(tok('status-bad'), failureBg) >= 4.5, `${theme} process failure badge contrast`);
    assert.ok(ratio(tok('muted-foreground'), chatSurface) >= 4.5, `${theme} step message muted prose contrast`);
    assert.ok(ratio(tok('foreground'), tok('secondary')) >= 4.5, `${theme} step message code block contrast`);
    assert.ok(ratio(tok('agent-working'), runningBg) >= 3, `${theme} process running dot WCAG 1.4.11 contrast`);
  }
});

test('9. Q21: Whitespace-only assistant messages never hijack lastMsgIdx, stepCount, or turn-images; image-only messages count as visible', async (t) => {
  const f = fixture(t);

  // 9a. 尾部空白正文不劫持最后可见消息，活动和真实正文仍共用一个入口。
  f.setPage([
    userMsg('u1', 'summarize', 10),
    toolCall('t1', 'Read', { file_path: '/fixture/a.js' }, 20),
    toolRes('t1', 'code', 25),
    asstMsg('m1', 'Real final answer.', 30),
    asstMsg('m2', '\n\n  \t ', 40),
  ]);
  await f.chat.load('latest');
  let turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.equal(turnBody.querySelectorAll('.chat-process').length, 1, 'activity still has one process; whitespace does not hide the answer');
  const m1Flat = [...turnBody.children].find((el) => el.dataset.id === 'm1');
  assert.ok(m1Flat, 'real final answer m1 stays directly in .chat-turn-body');
  assert.equal(m1Flat.classList.contains('chat-message-step'), false);

  // 9b. Multi-phase turn ending with whitespace-only block keeps real final answer m2 outside .chat-process.
  f.setPage([
    userMsg('u2', 'multi', 10),
    toolCall('t1', 'Read', { file_path: '/fixture/a.js' }, 20),
    toolRes('t1', 'ok', 25),
    asstMsg('m1', 'Phase 1 done.', 30),
    toolCall('t2', 'Bash', { command: 'test' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'Real final answer after phase 2.', 50),
    asstMsg('m3', '\n\n', 60),
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  let procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 1);
  assert.equal(procs[0].querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(procs[0].querySelector('[data-id="m2"]'), null, 'm2 must stay outside .chat-process');
  const m2Top = [...turnBody.children].find((el) => el.dataset.id === 'm2');
  assert.ok(m2Top && !m2Top.classList.contains('chat-message-step'));

  // 9c. 前导空白不制造额外入口，图片仍位于唯一 process 与可见正文之间。
  f.setPage([
    userMsg('u3', 'view shot', 10),
    asstMsg('m0', '\n\n', 15),
    toolCall('img1', 'Read', { file_path: '/fixture/shot.png' }, 20),
    toolRes('img1', '', 25),
    asstMsg('m1', 'Reviewed screenshot.', 30),
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  assert.equal(turnBody.querySelectorAll('.chat-process').length, 1, 'leading whitespace and activity produce only one entry');
  const actIdx = turnBody.children.findIndex((el) => el.classList.contains('chat-process'));
  const imgIdx = turnBody.children.findIndex((el) => el.classList.contains('chat-turn-images'));
  const finalIdx = turnBody.children.findIndex((el) => el.dataset.id === 'm1');
  assert.ok(actIdx >= 0 && imgIdx > actIdx && finalIdx === imgIdx + 1, 'turn-images sits after activity and directly before visible m1');

  // 9d. Leading whitespace-only message inside a multi-phase turn is NOT counted in stepCount;
  //     a whitespace-only segment before a pinned plan is NOT wrapped in an empty .chat-process.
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
  procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 1, 'whitespace-only pre-plan segment must not create an empty .chat-process');
  assert.equal(procs[0].querySelector('.chat-process-label').textContent, '工作过程');

  // 9e. Image-only assistant message (empty text + images array) still counts as a visible turn message.
  f.setPage([
    userMsg('u5', 'render chart', 10),
    asstMsg('m1', 'Generating image…', 20),
    { id: 'm2', offset: 30, type: 'message', role: 'assistant', cwd: '/fixture', text: '   ', images: [{ path: '/fixture/chart.png', mime: 'image/png' }] },
  ]);
  await f.chat.load('latest');
  turnBody = f.chat.list.querySelector('.chat-turn-body');
  procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 1);
  assert.equal(procs[0].querySelector('.chat-process-label').textContent, '工作过程');
  assert.equal(turnBody.children[1].dataset.id, 'm2', 'image-only assistant message remains visible as final answer');
});

test('10. Q22: Expanding/collapsing disclosures reconciles stuck/scrollGeom without r39 yanking back to bottom, and programmatic reveals suppress async toggle', async (t) => {
  const f = fixture(t);
  const { chat, dispatch, ro } = f;
  f.setPage([
    userMsg('u1', 'audit', 10),
    toolCall('t1', 'Bash', { command: 'echo 1' }, 20),
    toolRes('t1', 'output 1', 25),
    asstMsg('m1', 'Phase 1 note.', 30),
    toolCall('t2', 'Bash', { command: 'echo 2' }, 40),
    toolRes('t2', 'output 2', 45),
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

  // 10d. locateCommentSource updates scrollGeom, avoids yanking smooth scroll, and suppresses async native toggle.
  const m1Node = proc.querySelector('[data-id="m1"]');
  m1Node.getBoundingClientRect = () => ({ top: geom.top + 1180 - scrollTop, bottom: geom.top + 1240 - scrollTop, left: 0, right: geom.w, width: geom.w, height: 60 });
  const scrollToCalls = [];
  chat.scroller.scrollTo = ({ top, behavior }) => {
    scrollToCalls.push({ top, behavior });
    // Simulate mid-smooth-scroll intermediate position before reaching near-bottom target.
    scrollTop = 900;
    dispatch(chat.scroller, 'scroll');
  };
  chat.pinningLayout = true;
  const located = chat.locateCommentSource({ messageId: 'm1', offset: 30 });
  assert.equal(located, m1Node);
  assert.equal(proc.open, true);
  assert.equal(scrollToCalls.length, 1);
  assert.equal(scrollToCalls[0].behavior, 'smooth');
  assert.equal(scrollTop, 900, 'intermediate smooth scroll after locateCommentSource is not yanked to bottom');
  assert.equal(chat.lastScrollGeom.sh, 2200, 'locateCommentSource updates lastScrollGeom after expanding disclosures');

  // Delayed native async toggle from programmatic reveal is consumed without canceling a new layout pin or flipping state.
  chat.pinningLayout = true;
  const stuckBeforeAsync = chat.stuck;
  dispatch(proc, 'toggle');
  assert.equal(chat.pinningLayout, true, 'programmatic native async toggle is suppressed by programmaticToggle');
  assert.equal(chat.stuck, stuckBeforeAsync);
  chat.cancelLayoutPin();

  // 10e. locateMessage (load('around', location)) also updates lastScrollGeom and suppresses async native toggle.
  delete chat.scroller.scrollTo;
  proc.open = false;
  scrollTop = 500;
  chat.bottom();
  await chat.locateMessage({ id: 'm1', offset: 30 }, 'Phase');
  const procAfterLocate = chat.list.querySelector('.chat-process');
  assert.equal(procAfterLocate.open, true);
  assert.equal(chat.lastScrollGeom.sh, geom.sh, 'locateMessage records post-reveal scrollHeight');
  chat.pinningLayout = true;
  dispatch(procAfterLocate, 'toggle');
  assert.equal(chat.pinningLayout, true, 'locateMessage programmatic reveal suppresses async native toggle');
  chat.cancelLayoutPin();
});

test('11. Q23: captureScrollState/restoreScrollState anchors inner step inside expanded .chat-process across reflow and reparenting', async (t) => {
  const f = fixture(t);
  const { chat } = f;
  f.setPage([
    userMsg('u1', 'deep audit', 10),
    toolCall('t1', 'Bash', { command: 'step 1' }, 20),
    toolRes('t1', 'ok', 25),
    asstMsg('m1', 'Phase 1 prose', 30),
    toolCall('t2', 'Bash', { command: 'step 2' }, 40),
    toolRes('t2', 'ok', 45),
    asstMsg('m2', 'Phase 2 prose (reading target)', 50),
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

  const geom = { w: 700, h: 500, top: 50, userH: 100, headH: 40, summaryH: 36, finalH: 600, stepHeights: [160, 200, 160, 220, 160] };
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
  assert.equal(stepKids.length, 5);
  assert.equal(stepKids[3].dataset.id, 'm2');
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

  // 11b. Expanded .chat-process scrolled partway into m2 (step index 3, offset -25px) anchors m2 precisely.
  proc.open = true;
  const m2YBefore = geom.userH + geom.headH + geom.summaryH + geom.stepHeights[0] + geom.stepHeights[1] + geom.stepHeights[2];
  scrollTop = m2YBefore + 25;
  chat.stuck = false;
  const savedExpanded = chat.captureScrollState();
  assert.equal(savedExpanded.stuck, false);
  assert.equal(savedExpanded.anchorId, turn.dataset.id);
  assert.equal(savedExpanded.anchorInnerId, proc.dataset.id);
  assert.equal(savedExpanded.anchorStepId, 'm2');
  assert.equal(savedExpanded.anchorStepOffset, -25);

  // Simulate pane split/float narrowing: steps 0..2 reflow +450px taller and browser resets scrollTop to 0.
  geom.w = 380;
  geom.stepHeights = [310, 350, 310, 220, 160];
  scrollTop = 0;
  chat.restoreScrollState(savedExpanded);
  const m2RectAfter = stepKids[3].getBoundingClientRect();
  assert.equal(m2RectAfter.top - geom.top, -25, 'm2 stays anchored at exact -25px offset despite +450px reflow above it');

  // 11c. Fallback when anchorInnerId changed (e.g. process ID renamed before deferred restore): still finds m2 inside open .chat-process.
  scrollTop = 0;
  chat.restoreScrollState({ ...savedExpanded, anchorInnerId: 'process:renamed-before-restore' });
  assert.equal(stepKids[3].getBoundingClientRect().top - geom.top, -25, 'fallback locates anchorStepId inside open .chat-process');

  // 11d. Fallback when m2 was reparented to top-level .chat-turn-body (no longer inside .chat-process).
  scrollTop = 0;
  chat.restoreScrollState({ ...savedExpanded, anchorInnerId: 'process:removed', anchorStepId: 'm3', anchorStepOffset: -10 });
  assert.equal(finalMsg.getBoundingClientRect().top - geom.top, -10, 'fallback locates anchorStepId at top level of .chat-turn-body');
});

test('12. Q24: Sliding-window clips keep ONE stable process and the user open/collapsed choice', async (t) => {
  const f = fixture(t);
  const { chat } = f;
  const planTool = toolCall('plan1', 'update_plan', {
    plan: [{ step: 'Analyze', status: 'completed' }, { step: 'Implement', status: 'in_progress' }],
  }, 20);

  // 12a. plan 不拆分 process；跨过 plan 的窗口裁切仍复用节点和展开状态。
  f.setPage([
    asstMsg('m1', 'Step before plan.', 10),
    planTool,
    toolRes('plan1', 'ok', 22),
    toolCall('t2', 'Bash', { command: 'check' }, 30),
    toolRes('t2', 'ok', 35),
    asstMsg('m2', 'Step after plan.', 40),
    asstMsg('m3', 'Final answer.', 50),
  ]);
  await chat.load('latest');

  let turn = chat.list.querySelector('.chat-turn');
  let turnBody = turn.querySelector('.chat-turn-body');
  assert.equal(turn.dataset.id, 'turn:m1');
  let procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 1);
  const proc = procs[0];
  assert.equal(proc.dataset.id, 'process:turn:m1');
  proc.open = true;
  const tool2Node = proc.querySelector('[data-id="t2"]');
  const m2Node = proc.querySelector('[data-id="m2"]');

  f.setPage([
    toolCall('t2', 'Bash', { command: 'check' }, 30),
    toolRes('t2', 'ok', 35),
    asstMsg('m2', 'Step after plan.', 40),
    asstMsg('m3', 'Final answer.', 50),
  ]);
  await chat.load('latest');

  turn = chat.list.querySelector('.chat-turn');
  turnBody = turn.querySelector('.chat-turn-body');
  assert.equal(turn.dataset.id, 'turn:m1', 'projection keeps leading turn ID across clip');
  procs = turnBody.querySelectorAll('.chat-process');
  assert.equal(procs.length, 1);
  assert.equal(procs[0], proc);
  assert.equal(procs[0].open, true, 'manual expansion survives clipping across a pinned plan');
  assert.equal(procs[0].querySelector('[data-id="t2"]'), tool2Node, 'surviving tool DOM node is reused');
  assert.equal(procs[0].querySelector('[data-id="m2"]'), m2Node, 'surviving m2 DOM node is reused');

  // 12b. 手动收起同样跨裁切保持，不被新记录自动展开。
  proc.open = false;
  chat.resetWindow();
  f.setPage([
    asstMsg('m1', 'Step before plan.', 10),
    planTool,
    toolRes('plan1', 'ok', 22),
    toolCall('t2', 'Bash', { command: 'check' }, 30),
    toolRes('t2', 'ok', 35),
    asstMsg('m2', 'Step after plan.', 40),
    asstMsg('m3', 'Final answer.', 50),
  ]);
  await chat.load('latest');
  const collapsedProc = chat.list.querySelector('.chat-process');
  collapsedProc.open = false;
  f.setPage([
    toolCall('t2', 'Bash', { command: 'check' }, 30),
    toolRes('t2', 'ok', 35),
    asstMsg('m2', 'Step after plan.', 40),
    asstMsg('m3', 'Final answer.', 50),
  ]);
  await chat.load('latest');
  assert.equal(chat.list.querySelector('.chat-process'), collapsedProc);
  assert.equal(collapsedProc.open, false);

  // 12c. 裁切后最后正文变成历史正文，也不替换 process 或丢失展开状态。
  chat.resetWindow();
  f.setPage([
    asstMsg('m1', 'Step before plan.', 10),
    planTool,
    toolRes('plan1', 'ok', 22),
    asstMsg('m2', 'Previously final reply.', 40),
  ]);
  await chat.load('latest');
  const oldProc = chat.list.querySelector('.chat-process');
  const oldFinal = chat.list.querySelector('[data-id="m2"]');
  oldProc.open = true;
  f.setPage([
    asstMsg('m2', 'Previously final reply.', 40),
    asstMsg('m3', 'Brand new final reply.', 50),
  ]);
  await chat.load('latest');
  assert.equal(chat.list.querySelector('.chat-process'), oldProc);
  assert.equal(oldProc.open, true);
  assert.equal(oldProc.querySelector('[data-id="m2"]'), oldFinal);
  assert.equal(oldFinal.classList.contains('chat-message-step'), true);

  // 12d. 同一片段内部裁切继续复用 process 与展开状态。
  chat.resetWindow();
  f.setPage([
    toolCall('t1', 'Bash', { command: 'one' }, 10),
    toolRes('t1', 'ok', 15),
    asstMsg('m1', 'Step 1.', 20),
    toolCall('t2', 'Bash', { command: 'two' }, 30),
    toolRes('t2', 'ok', 35),
    asstMsg('m2', 'Step 2.', 40),
    asstMsg('m3', 'Final.', 50),
  ]);
  await chat.load('latest');
  const sameProc = chat.list.querySelector('.chat-process');
  sameProc.open = true;
  f.setPage([
    toolCall('t2', 'Bash', { command: 'two' }, 30),
    toolRes('t2', 'ok', 35),
    asstMsg('m2', 'Step 2.', 40),
    asstMsg('m3', 'Final.', 50),
  ]);
  await chat.load('latest');
  assert.equal(chat.list.querySelector('.chat-process'), sameProc);
  assert.equal(sameProc.open, true);
});

test('13. Q25: .chat-message-step first/last-child margin resets have (0,4,0) specificity and follow step p/ul/ol margin rules', () => {
  const css = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  const pRuleIdx = css.indexOf('.chat-message.chat-message-step .sv-text p { margin: 6px 0; }');
  const listRuleIdx = css.indexOf('.chat-message.chat-message-step .sv-text ul, .chat-message.chat-message-step .sv-text ol { margin: 6px 0; }');
  const firstResetIdx = css.indexOf('.chat-message.chat-message-step .sv-text > :first-child { margin-top: 0; }');
  const lastResetIdx = css.indexOf('.chat-message.chat-message-step .sv-text > :last-child { margin-bottom: 0; }');
  assert.ok(pRuleIdx >= 0, 'step paragraph margin rule exists');
  assert.ok(listRuleIdx > pRuleIdx, 'step list margin rule exists');
  assert.ok(firstResetIdx > listRuleIdx, 'step first-child margin-top reset follows step p/ul/ol rules');
  assert.ok(lastResetIdx > firstResetIdx, 'step last-child margin-bottom reset follows first-child reset');
});

test('14. Process labels use reliable timestamps only and expose running elapsed time', async (t) => {
  const f = fixture(t);
  f.setPage([
    userMsg('u1', 'timed', 10),
    { ...toolCall('t1', 'Bash', { command: 'test' }, 20), at: '2026-01-01T00:00:00Z' },
    toolRes('t1', 'ok', 25),
    { ...asstMsg('m1', 'Done.', 30), at: '2026-01-01T00:00:18Z' },
  ]);
  await f.chat.load('latest');
  const proc = f.chat.list.querySelector('.chat-process');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '已工作 18 秒');
  assert.equal(proc.querySelector('.chat-process-elapsed').textContent, '');
  const unmanaged = f.chat.p.info.unmanaged;
  unmanaged.state = 'working';
  f.chat.renderRun(unmanaged);
  assert.equal(proc.dataset.running, 'true', 'the latest process follows run state even with completed tools');
  unmanaged.state = 'done';
  f.chat.renderRun(unmanaged);
  assert.equal(proc.dataset.running, 'false', 'completion without a new native row clears 进行中');
  assert.equal(proc.querySelector('.chat-process-label').textContent, '已工作 18 秒');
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

test('15. user-notice stays in the main transcript across updates and reloads', async (t) => {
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
  const rows = [n1, asstMsg('m1', 'Earlier progress.', 20), n2, asstMsg('m2', 'Final answer.', 30)];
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
  assert.equal(parent.querySelectorAll('.chat-process').length, 1);
  assert.equal(parent.querySelector('.chat-process').querySelector('.chat-user-notice'), null);
  assert.equal(parent.querySelector('.chat-question'), null);
  assert.equal(parent.children.at(-1).dataset.id, 'm2');

  const updated = [n1, asstMsg('m1', 'Earlier progress.', 20), { ...n2, failed: false, output: 'sent' }, asstMsg('m2', 'Final answer.', 30), asstMsg('m3', 'A later final answer.', 40)];
  f.chat.renderTurn(parent, updated, 'turn:notice');
  notices = parent.querySelectorAll('.chat-user-notice');
  assert.equal(notices.length, 2, 'result backfill and a later answer do not duplicate notices');
  assert.equal(notices[0], n1Node);
  assert.equal(notices[1], n2Node);
  assert.equal(n2Node.dataset.failed, 'false');
  assert.equal(n2Node.querySelector('.chat-user-notice-failure').hidden, true);
  assert.equal(parent.querySelectorAll('.chat-process').length, 1);
  assert.equal(parent.children.at(-1).dataset.id, 'm3');

  const reloaded = f.context.h('div.chat-turn-body');
  f.chat.renderTurn(reloaded, updated, 'turn:notice');
  assert.deepEqual(reloaded.querySelectorAll('.chat-user-notice').map((node) => node.dataset.id), ['n1', 'n2']);
  for (const notice of reloaded.querySelectorAll('.chat-user-notice')) assert.equal(notice.parentNode, reloaded);
  assert.equal(reloaded.children.at(-1).dataset.id, 'm3');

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

