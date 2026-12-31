// v1.0.166 web workspace-switch UX:
// 1. 0ms composer editing on cold/waiting sessions while sending stays gated;
//    dead sessions still lock the composer.
// 2. Pending drafts follow the terminal generation and promote into the bound
//    session draft without losing text; run switches clear old text.
// 3. Deactivating Chat aborts an in-flight terminal dialog probe.
// 4. Live chat-changes WebSocket backs off the fallback poll (6s/25s) and
//    returns to 1.2s/5s when the feed is not live.
// 5. Workspace-switch side reads defer behind the terminal list loading promise
//    and abort their in-flight requests when the workspace changes.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { questionFields } from '../../js/agent-reply.js';
import { createDOM } from './support/overlay-dom.mjs';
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
import {
  readWorkingEnterMode, writeWorkingEnterMode, isSlashCommandText, chatSlashMatches,
  resolveChatSendMode, reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS,
  chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
} from '../../js/agent-chat-model.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const slice = (src, from, to) => {
  const a = src.indexOf(from);
  const b = src.indexOf(to, a);
  assert.ok(a >= 0 && b > a, `missing slice ${from} .. ${to}`);
  return src.slice(a, b);
};
const flush = async (n = 6) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };
const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no; }); return { promise, resolve, reject }; };

function createChatFixture(t, { managed = true, engine = 'claude' } = {}) {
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
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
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
  const delivered = [], busEvents = [];
  let clockID = 0, attemptSeq = 0;
  let deliverResult = { ok: true, delivered: true };
  let pageData = {
    identity: managed
      ? { engine, session: 's-1', run: 'run-1' }
      : { engine, session: 's-1', pid: 101, start: '100', started: '2026-01-01T00:00:00Z' },
    source: 'src-1', items: [], start: 0, end: 0, newer: false,
  };
  const cards = new Map();
  if (managed) {
    cards.set('run-1', {
      run: 'run-1', terminal: 'pane-1', id: 's-1', engine,
      profile: engine === 'codex' ? 'Codex' : 'Claude Code', state: 'done', cwd: '/repo/demo',
    });
  }

  const api = {
    terminalChat: async (_id, q = {}) => {
      if (q.identity) return { identity: pageData.identity, end: pageData.end ?? 0 };
      return structuredClone(pageData);
    },
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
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
    projectChat, ChatWindow, askChoices, askLabels, questionFields, messageQuote, MAX_CODE_CONTEXTS,
    slashTable: async () => [],
    chatElapsed: () => '5 秒',
    resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (txt) => ({ paths: [], displayText: txt }), chatImageURL: () => '',
    viewImage() {}, openLocalPath() {}, questionAnswered() {},
    copyText() {}, toast() {},
    newAttemptID: () => `att-${++attemptSeq}`,
    LINK_WAIT_MS: 1000,
    apiFor: () => api,
    approvalSnapshotVersion: () => 0,
    agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'host-1',
    hasCap: () => true,
    CAP: { terminalDialog: 'terminal.dialog', chatChanges: 'chat.changes' },
    visiblePane: () => true,
    isMac: false,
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
      updateReady() {}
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
  context.setChatDelivery(async (req) => {
    delivered.push(req);
    return typeof deliverResult === 'function' ? deliverResult(req) : deliverResult;
  }, { openQueue() {}, setQueued() {}, resumeRun: () => Promise.resolve(true) });

  const agentStub = managed ? { run: 'run-1', engine } : null;
  const pane = {
    hostID: 'host-1', ws: 'ws-1', id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo',
    agent: agentStub,
    info: {
      id: 'pane-1', cwd: '/repo/demo',
      unmanaged: managed ? null : { engine, state: 'done', session: { engine, id: 's-1', source: 'src-1', identity: pageData.identity } },
    },
    el: context.h('section.pane-term'),
    head: context.h('header', context.h('div.acts')),
    host: context.h('div.xterm-host'),
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);

  const chat = new context.AgentChat(pane);
  chat.visible = true;

  t.after(() => {
    if (!chat.disposed) chat.dispose();
    for (const timer of timers.keys()) clearTimeout(timer);
    timers.clear();
  });

  return {
    dom, context, document, pane, chat, api, cards, delivered, timers,
    setPage: (p) => { pageData = p; },
    setDeliverResult: (r) => { deliverResult = r; },
    draftKey: deliveryModel.draftKey('host-1:chat'),
  };
}

test('cold and waiting sessions keep the composer editable at 0ms while sending stays gated; dead runs stay locked', async (t) => {
  const f = createChatFixture(t);
  const { chat, document } = f;
  assert.equal(chat.input.disabled, false, 'constructor composer starts editable');
  const pending = deferred();
  chat.api.terminalChat = () => pending.promise;
  chat.active = true;
  chat.visible = true;
  const loading = chat.load('latest');
  assert.equal(chat.loading, true);
  assert.equal(chat.input.disabled, false, 'cold first load keeps textarea editable');
  assert.equal(chat.emptyTitle.textContent, '正在读取会话');
  chat.input.value = 'typed during cold load';
  chat.updateComposer();
  assert.equal(chat.sendBtn.disabled, true, 'send stays disabled before identity arrives');
  assert.equal(chat.attachBtn.disabled, true);
  await chat.send();
  assert.equal(f.delivered.length, 0, 'Enter/send cannot deliver before identity');

  pending.resolve({
    waiting: '正在等待当前 CLI 的原生会话记录', alive: true, engine: 'claude', run: 'run-1', items: [],
  });
  await loading;
  assert.equal(chat.hasLoadedOnce, true);
  assert.equal(chat.input.disabled, false, 'live waiting page remains editable');
  assert.equal(chat.input.value, 'typed during cold load');
  assert.notEqual(chat.emptyTitle.textContent, '正在读取会话');
  chat.updateComposer();
  assert.equal(chat.sendBtn.disabled, true, 'waiting page still cannot send');

  // send() itself is guarded by sendBtn.disabled, so even a direct call sends nothing.
  await chat.send();
  assert.equal(f.delivered.length, 0);

  chat.applyWaitingPage({ waiting: '当前终端或 CLI 已退出', alive: false, exited: true, exitCode: 0 });
  assert.equal(chat.isDead(), true);
  assert.equal(chat.input.disabled, true, 'dead session keeps composer locked');
  assert.equal(chat.sendBtn.disabled, true);
});

test('waiting draft promotes to the bound session draft, restores stored drafts when untouched, and never leaks across runs', async (t) => {
  // 1. Typed while waiting -> promoted to the bound session draft without losing text.
  {
    const f = createChatFixture(t);
    const { chat, context, dom, pane } = f;
    chat.active = true;
    chat.visible = true;
    chat.applyWaitingPage({ waiting: '正在等待原生会话记录', alive: true, engine: 'claude', run: 'run-1' });
    chat.input.value = 'pending typed words';
    chat.input.setSelectionRange(4, 9);
    chat.saveDraft();
    const pendingKey = 'ws-1:pane-1:pending:run-1';
    const boundKey = 'ws-1:pane-1:s-1';
    const drafts = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(drafts.get(pendingKey)?.text, 'pending typed words');
    assert.equal(drafts.get(boundKey), undefined);

    f.setPage({ identity: { engine: 'claude', run: 'run-1', session: 's-1' }, source: 'src-1', items: [], start: 0, end: 10, newer: false });
    await chat.load('latest');
    assert.equal(chat.input.value, 'pending typed words', 'promoted draft stays in the composer');
    assert.equal(chat.input.selectionStart, 4);
    assert.equal(chat.input.selectionEnd, 9);
    const promoted = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(promoted.get(boundKey)?.text, 'pending typed words');
    assert.equal(promoted.get(pendingKey), undefined, 'pending key is cleared after promotion');
    assert.equal(chat.input.disabled, false);
    chat.updateComposer();
    assert.equal(chat.sendBtn.disabled, false, 'bound session unlocks sending with the promoted draft');

    // Switching to another run immediately clears the old composer text and saves it under its own key.
    chat.input.value = 'run-1 draft only';
    chat.saveDraft();
    pane.agent = { run: 'run-2', engine: 'claude' };
    chat.syncRun();
    assert.equal(chat.input.value, '', 'old run text is cleared immediately on run switch');
    assert.equal(chat.attachments.length, 0);
    const after = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(after.get('ws-1:pane-1:s-1')?.text, 'run-1 draft only');
  }

  // 2. Nothing typed while waiting -> stored bound draft is restored.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    const boundKey = 'ws-1:pane-1:s-1';
    const old = { text: 'stored older draft', caret: 3, refs: [], ws: 'ws-1' };
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey, boundKey, old, Date.now());
    chat.identity = null; chat.identityKey = null;
    chat.active = true; chat.visible = true;
    chat.applyWaitingPage({ waiting: '正在等待', alive: true, engine: 'claude', run: 'run-1' });
    assert.equal(chat.input.value, '');
    f.setPage({ identity: { engine: 'claude', run: 'run-1', session: 's-1' }, source: 'src-1', items: [], start: 0, end: 10, newer: false });
    await chat.load('latest');
    assert.equal(chat.input.value, 'stored older draft');
  }

  // 3. A pending draft for a mismatched run is never promoted and is cleaned up.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    chat.identity = null; chat.identityKey = null; chat.waitingRun = '';
    chat.draftRun = 'run-a';
    chat.active = true; chat.visible = true;
    chat.input.value = 'secret run-a draft';
    chat.saveDraft();
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get('ws-1:pane-1:pending:run-a')?.text, 'secret run-a draft');
    f.setPage({ identity: { engine: 'claude', run: 'run-b', session: 's-b' }, source: 'src-b', items: [], start: 0, end: 5, newer: false });
    await chat.load('latest');
    assert.equal(chat.input.value, '', 'cross-run pending draft is not restored');
    const clean = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(clean.get('ws-1:pane-1:s-b'), undefined);
    assert.equal(clean.get('ws-1:pane-1:pending:run-a'), undefined, 'mismatched pending draft is cleaned');
  }

  // 4. Switching to a run that already has a pending draft restores it immediately.
  {
    const f = createChatFixture(t);
    const { chat, context, dom, pane } = f;
    chat.identity = null; chat.identityKey = null; chat.waitingRun = ''; chat.draftRun = 'run-b';
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey,
      'ws-1:pane-1:pending:run-c', { text: 'run-c preexisting draft', caret: 5, refs: [], ws: 'ws-1' }, Date.now());
    pane.agent = { run: 'run-c', engine: 'claude' };
    chat.syncRun();
    assert.equal(chat.input.value, 'run-c preexisting draft');
  }
});

test('deleting the waiting draft never resurrects the stored bound draft, and unbound cleared drafts also stay empty', async (t) => {
  // Bound session draft -> waiting page -> user deletes all -> identity returns.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    chat.active = true;
    chat.visible = true;
    chat.identity = { engine: 'claude', run: 'run-1', session: 's-1' };
    chat.identityKey = JSON.stringify(chat.identity);
    chat.input.value = 'hello';
    chat.saveDraft();
    const key = 'ws-1:pane-1:s-1';
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get(key)?.text, 'hello');
    chat.applyWaitingPage({ waiting: '正在等待原生会话记录', alive: true, engine: 'claude', run: 'run-1' });
    assert.equal(chat.identity, null);
    assert.equal(chat.waitingRun, 'run-1');
    chat.input.value = '';
    chat.editDraft();
    chat.saveDraft();
    assert.equal(chat.pendingUserEdited, true);
    f.setPage({ identity: { engine: 'claude', run: 'run-1', session: 's-1' }, source: 'src-1', items: [], start: 0, end: 10, newer: false });
    await chat.load('latest');
    assert.equal(chat.input.value, '', 'empty edit stays empty');
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get(key), undefined, 'cleared draft does not resurrect');
    assert.equal(chat.pendingUserEdited, false);
  }

  // Unbound Codex draft deleted while still unbound (edit before identity bind).
  {
    const f = createChatFixture(t, { engine: 'codex' });
    const { chat, context, dom } = f;
    chat.active = true;
    chat.visible = true;
    chat.applyWaitingPage({ waiting: '等待绑定', writable: true, engine: 'codex', run: 'run-1' });
    assert.ok(chat.unboundWritable);
    const boundKey = 'ws-1:pane-1:s-1';
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey, boundKey,
      { text: 'old bound draft', caret: 0, refs: [], ws: 'ws-1' }, Date.now());
    chat.input.value = '';
    chat.editDraft();
    assert.equal(chat.pendingUserEdited, true);
    f.setPage({ identity: { engine: 'codex', run: 'run-1', session: 's-1' }, source: 'src-c', items: [], start: 0, end: 5, newer: false });
    await chat.load('latest');
    assert.equal(chat.input.value, '');
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get(boundKey), undefined,
      'clearing the unbound composer does not restore an old bound draft');
  }
});

test('rebuilding Chat restores pending:<run> on waiting pages and promotes it when identity arrives directly', async (t) => {
  // First /chat returns waiting: true for run1 -> pending draft is shown.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    const pendingKey = 'ws-1:pane-1:pending:run-1';
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey, pendingKey,
      { text: 'saved before reload', caret: 4, refs: [], ws: 'ws-1' }, Date.now());
    chat.active = true;
    chat.visible = true;
    f.setPage({ waiting: '正在等待原生会话记录', alive: true, engine: 'claude', run: 'run-1', items: [] });
    await chat.load('latest');
    assert.equal(chat.waitingRun, 'run-1');
    assert.equal(chat.input.value, 'saved before reload', 'waiting page restores pending:<run>');
    assert.equal(chat.pendingUserEdited, false, 'restoring pending draft is not a user edit');
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get(pendingKey)?.text, 'saved before reload');
  }

  // First /chat returns identity directly -> stored pending draft is not wiped before identity is set; it promotes into the bound draft.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    const pendingKey = 'ws-1:pane-1:pending:run-1';
    const boundKey = 'ws-1:pane-1:s-1';
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey, pendingKey,
      { text: 'survives direct bind', caret: 6, refs: [], ws: 'ws-1' }, Date.now());
    chat.active = true;
    chat.visible = true;
    f.setPage({ identity: { engine: 'claude', run: 'run-1', session: 's-1' }, source: 'src-1', items: [], start: 0, end: 10, newer: false });
    await chat.load('latest');
    assert.equal(chat.input.value, 'survives direct bind');
    const drafts = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(drafts.get(boundKey)?.text, 'survives direct bind', 'stored pending draft promotes to the bound draft');
    assert.equal(drafts.get(pendingKey), undefined, 'pending key is cleared after promotion');
    assert.equal(chat.pendingUserEdited, false);
  }
});

test('waitingA to waitingB and waitingA to unboundCodexB save the old run draft and clear old text', async (t) => {
  // waitingA -> waitingB (general waiting page) with a pending draft for B.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    chat.active = true;
    chat.visible = true;
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey, 'ws-1:pane-1:pending:run-b',
      { text: 'draft B', caret: 2, refs: [], ws: 'ws-1' }, Date.now());
    chat.applyWaitingPage({ waiting: '等待 A', alive: true, engine: 'claude', run: 'run-a' });
    chat.input.value = 'draft A';
    chat.editDraft();
    chat.saveDraft();
    chat.applyWaitingPage({ waiting: '等待 B', alive: true, engine: 'claude', run: 'run-b' });
    assert.equal(chat.waitingRun, 'run-b');
    assert.equal(chat.input.value, 'draft B', 'new waiting run restores its own pending draft');
    const drafts = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(drafts.get('ws-1:pane-1:pending:run-a')?.text, 'draft A', 'old run draft is saved under its own run key');
    assert.equal(chat.pendingUserEdited, false);
  }

  // waitingA -> unbound writable Codex run-b with a pending draft for B.
  {
    const f = createChatFixture(t, { engine: 'codex' });
    const { chat, context, dom } = f;
    chat.active = true;
    chat.visible = true;
    context.setDraft(context.loadDrafts(dom.storage, f.draftKey), dom.storage, f.draftKey, 'ws-1:pane-1:pending:run-b',
      { text: 'codex draft B', caret: 2, refs: [], ws: 'ws-1' }, Date.now());
    chat.applyWaitingPage({ waiting: '等待 A', alive: true, engine: 'codex', run: 'run-a' });
    chat.input.value = 'claude draft A';
    chat.editDraft();
    chat.saveDraft();
    chat.applyWaitingPage({ waiting: '', writable: true, engine: 'codex', run: 'run-b' });
    assert.equal(chat.unboundWritable?.run, 'run-b');
    assert.equal(chat.input.value, 'codex draft B', 'new unbound run restores its own run draft');
    const drafts = context.loadDrafts(dom.storage, f.draftKey);
    assert.equal(drafts.get('ws-1:pane-1:pending:run-a')?.text, 'claude draft A');
  }
});

test('api tasks, restoreList and stats forward caller AbortSignals to the transport', async () => {
  const prev = { localStorage: globalThis.localStorage, window: globalThis.window, document: globalThis.document };
  globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
  globalThis.window = { addEventListener() {}, removeEventListener() {}, location: { host: '127.0.0.1' }, localStorage: globalThis.localStorage };
  globalThis.document = { addEventListener() {}, visibilityState: 'visible', hidden: false, querySelector: () => null };
  try {
    const { createApi } = await import('../../js/api.js');
    const calls = [];
    const hostClient = {
      hostID: 'self',
      fetch: (path, init) => {
        const entry = { path, init };
        calls.push(entry);
        return new Promise((_resolve, reject) => {
          init.signal?.addEventListener('abort', () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' })), { once: true });
        });
      },
    };
    const hostApi = createApi(hostClient);
    const check = async (invoke) => {
      const ctl = new AbortController();
      const pending = invoke(ctl.signal);
      await new Promise((resolve) => setImmediate(resolve));
      assert.equal(calls.length, 1);
      assert.ok(calls[0].init.signal, 'caller signal reaches fetch');
      assert.equal(calls[0].init.signal.aborted, false);
      ctl.abort();
      await assert.rejects(pending, /aborted/);
      assert.equal(calls[0].init.signal.aborted, true);
      calls.length = 0;
    };
    await check((signal) => hostApi.tasks('w1', { etag: '"v1"', signal }));
    await check((signal) => hostApi.restoreList('w1', signal));
    await check((signal) => hostApi.stats('w1', ['/repo/a.js'], 'term-1', { signal }));

    // The conditional { etag } behavior remains intact.
    const captured = [];
    const okClient = {
      hostID: 'self',
      fetch: async (path, init) => {
        captured.push({ path, init });
        return { ok: true, status: 200, headers: { get: () => '"e9"' }, text: async () => JSON.stringify({ tasks: [] }) };
      },
    };
    const okApi = createApi(okClient);
    const out = await okApi.tasks('w1', { etag: '"e8"', signal: new AbortController().signal });
    assert.match(captured[0].path, /^\/api\/tasks\?/);
    assert.equal(captured[0].init.headers?.['If-None-Match'], '"e8"', 'etag header still comes from conditional');
    assert.equal(out.notModified, false);
    assert.equal(out.etag, '"e9"');
  } finally {
    globalThis.localStorage = prev.localStorage;
    globalThis.window = prev.window;
    globalThis.document = prev.document;
  }
});

test('deactivating Chat immediately aborts an in-flight terminal dialog probe', async (t) => {
  const f = createChatFixture(t);
  const { chat } = f;
  const probe = deferred();
  let signal = null;
  chat.api.terminalDialog = (_id, sig) => { signal = sig; return probe.promise; };
  f.cards.set('run-1', { run: 'run-1', terminal: 'pane-1', id: 's-1', engine: 'claude', state: 'waiting', cwd: '/repo/demo' });
  chat.active = true;
  chat.visible = true;
  chat.renderQuestion();
  assert.ok(chat.dialogProbe, 'dialog probe started for the waiting card');
  assert.ok(signal && signal.aborted === false);
  chat.setActive(false);
  assert.equal(chat.dialogProbe, null);
  assert.equal(signal.aborted, true, 'leaving Chat cancels the terminal dialog probe');
  probe.resolve({ open: false });
  await flush();
});

const permissionMenu = (fingerprint) => ({
  open: true, menu: { fingerprint, prompt: 'Do you want to proceed?', options: ['Yes', 'No'], numbered: true, highlighted: 0 },
});

test('binding a waiting session replaces its unbound dialog probe and ignores the late response', async (t) => {
  const { chat, api, pane } = createChatFixture(t, { managed: false });
  chat.active = true;
  pane.info.unmanaged.state = 'waiting';
  const first = deferred();
  const signals = [];
  api.terminalDialog = (_id, signal) => {
    signals.push(signal);
    return signals.length === 1 ? first.promise : Promise.resolve(permissionMenu('current'));
  };
  api.answerTerminalDialog = async () => ({ sent: true });
  chat.renderQuestion();
  await chat.load('latest');
  await flush();
  first.resolve(permissionMenu('old'));
  await flush();
  assert.equal(signals.length, 2);
  assert.equal(signals[0].aborted, true);
  assert.equal(chat.screenDialog.fingerprint, 'current');
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 2);
});

test('a Claude permission retries missing frames and transient failures, then retires the old buttons', async (t) => {
  const { chat, api, cards, timers } = createChatFixture(t);
  chat.active = true;
  await chat.load('latest');
  const card = cards.get('run-1');
  Object.assign(card, { state: 'waiting', ask: { kind: 'permission', questionID: 'first', text: 'Run test?', terminalOnly: '去终端批准' } });
  const second = deferred(), answers = [];
  let reads = 0;
  api.terminalDialog = async () => {
    reads++;
    if (reads === 1) return { open: false };
    if (reads === 2) throw new Error('connection reset');
    return reads === 3 ? permissionMenu('first') : second.promise;
  };
  api.answerTerminalDialog = async (_id, body) => { answers.push(body); return { sent: true }; };
  const retry = async () => {
    const id = chat.dialogRetryTimer;
    assert.ok(timers.has(id), 'a visible unresolved permission needs a fresh screen');
    const fn = timers.get(id);
    timers.delete(id);
    fn();
    await flush();
  };
  chat.renderQuestion();
  await flush();
  chat.renderQuestion();
  assert.equal(reads, 1, 'agent events do not multiply retries');
  await retry();
  await retry();
  assert.equal(reads, 3);
  assert.ok(!chat.dialogRetryTimer);
  const buttons = chat.cards.querySelectorAll('[data-ask-role="opt"]');
  assert.equal(buttons.length, 2);
  card.ask = { ...card.ask, questionID: 'next' };
  chat.renderQuestion();
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 0);
  buttons[0].click();
  assert.equal(answers.length, 0);
  second.resolve(permissionMenu('next'));
  await flush();
  chat.cards.querySelectorAll('[data-ask-role="opt"]')[1].click();
  await flush();
  assert.equal(answers.length, 1);
  assert.equal(answers[0].questionID, 'next');
  assert.equal(answers[0].label, 'No');
  assert.equal(answers[0].target.session, 's-1');
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 0);

  // A fresh permission may have the same visible command tail and choices.
  chat.visible = false;
  chat.cancelRead();
  card.ask = { ...card.ask, questionID: 'after-switch' };
  chat.visible = true;
  chat.renderQuestion();
  await flush();
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 2);
  assert.equal(answers.length, 1, 'returning to a permission never resends the previous choice');
});

async function confirmationCards(t, pendingScreen) {
  const { chat, api, cards, context } = createChatFixture(t);
  chat.active = true;
  await chat.load('latest');
  const card = cards.get('run-1');
  Object.assign(card, { state: 'waiting', ask: { kind: 'permission', questionID: 'p', text: 'Run?', terminalOnly: '去终端批准' } });
  const sent = [], receipt = deferred();
  let reads = 0;
  api.terminalDialog = async () => ++reads === 1 && pendingScreen ? pendingScreen.promise : permissionMenu('menu');
  api.answerTerminalDialog = (_id, body, opts) => { opts.onDispatch(); sent.push(body.label); return receipt.promise; };
  api.cancelTerminalDialog = async () => { sent.push('Esc'); return { sent: true }; };
  chat.renderQuestion();
  chat.showTerminalDialogCard();
  await flush();
  const screen = () => chat.cards.querySelectorAll('[data-ask-role="opt"]');
  const inline = () => chat.inlineCardHost.querySelectorAll('[data-ask-role="opt"]');
  return { chat, api, card, context, screen, inline, sent, receipt };
}

for (const first of ['screen', 'inline']) test('Claude confirmation has one pending choice across both cards: ' + first, async t => {
  const { chat, card, screen, inline, sent, receipt } = await confirmationCards(t);
  (first === 'screen' ? screen() : inline())[1].click();
  card.ask = { ...card.ask, text: 'Run test?' };
  chat.renderQuestion();
  assert.ok(screen()[0].disabled && inline()[0].disabled, 'both copies are busy after a redraw');
  screen()[0]?.click();
  inline()[0]?.click();
  await chat.cancelTerminalDialog();
  assert.deepEqual(sent, ['No']);
  receipt.resolve({ sent: true });
  await flush();
  assert.equal(inline().length + screen().length, 0, 'both copies of the submitted permission are retired');
  assert.match(chat.cards.textContent, /已发送选择/);
});

test('unknown delivery retires both Claude controls until a different permission arrives', async t => {
  const { chat, card, inline, screen, receipt, sent } = await confirmationCards(t);
  inline()[1].click();
  receipt.reject(Object.assign(new Error('lost receipt'), { mayHaveBeenDelivered: true }));
  await flush();
  chat.showTerminalDialogCard();
  await flush();
  assert.equal(screen().length + inline().length, 0);
  assert.match(chat.cards.textContent, /状态未知/);
  card.ask = { ...card.ask, questionID: 'next-permission' };
  chat.renderQuestion();
  await flush();
  assert.equal(screen().length, 2, 'a new permission may have identical options and fingerprint');
  assert.ok(!screen()[0].disabled);
  assert.deepEqual(sent, ['No']);
});

test('pending Esc blocks choices and its receipt leaves a newer inline card alone', async t => {
  const { chat, api, screen, inline, sent, receipt } = await confirmationCards(t);
  api.cancelTerminalDialog = () => { sent.push('Esc'); return receipt.promise; };
  const cancelling = chat.cancelTerminalDialog();
  inline()[0].click();
  screen()[1].click();
  chat.showInlineCard('status', '会话状态', []);
  receipt.resolve({ sent: true });
  await cancelling;
  assert.deepEqual(sent, ['Esc']);
  assert.ok(!chat.inlineCardHost.hidden);
  assert.match(chat.inlineCardHost.textContent, /会话状态/);
  assert.equal(screen().length, 0);
});

test('a reconnected Claude confirmation cannot dispatch after switching hosts', async t => {
  const { chat, context, api } = await confirmationCards(t);
  const link = deferred();
  let writes = 0;
  api.answerTerminalDialog = async (_id, _body, opts) => {
    await link.promise;
    opts.onDispatch();
    writes++;
    return { sent: true };
  };
  chat.cards.querySelector('[data-ask-role="opt"]').click();
  context.activeHostID = () => 'other';
  link.resolve();
  await flush();
  assert.equal(writes, 0);
});

for (const lost of [false, true]) test('a late screen read cannot reopen a choice already made inline, lost=' + lost, async t => {
  const probe = deferred();
  const { chat, screen, inline, receipt, sent } = await confirmationCards(t, probe);
  assert.equal(screen().length, 0);
  inline()[1].click();
  if (lost) receipt.reject(Object.assign(new Error('lost receipt'), { mayHaveBeenDelivered: true }));
  else receipt.resolve({ sent: true });
  await flush();
  probe.resolve(permissionMenu('menu'));
  await flush();
  assert.equal(screen().length + inline().length, 0);
  assert.match(chat.cards.textContent, lost ? /状态未知/ : /已发送选择/);
  assert.deepEqual(sent, ['No']);
});

test('closing an inline card after dispatch does not reactivate the same permission', async t => {
  const { chat, screen, inline, receipt, sent } = await confirmationCards(t);
  inline()[0].click();
  chat.showInlineCard('status', '会话状态', []);
  receipt.resolve({ sent: true });
  await flush();
  assert.equal(screen().length, 0);
  assert.match(chat.inlineCardHost.textContent, /会话状态/);
  assert.deepEqual(sent, ['Yes']);
});

test('stale Esc buttons cannot dismiss a consecutive permission with identical choices', async t => {
  const { chat, card, sent, api, inline } = await confirmationCards(t);
  const esc = host => host.querySelector('[data-ask-role="esc"]');
  const old = [esc(chat.cards), esc(chat.inlineCardHost)];
  card.ask = { ...card.ask, questionID: 'next', agent: 'child' };
  chat.renderQuestion();
  await flush();
  for (const button of old) button.click();
  await flush();
  assert.deepEqual(sent, []);
  assert.equal(inline().length, 0, 'old inline menu removed');
  let request;
  api.cancelTerminalDialog = async (_id, body) => { request = body; return { sent: true }; };
  esc(chat.cards).click();
  await flush();
  assert.equal(request.target.session, 's-1');
  assert.equal(request.questionID, 'next');
  assert.equal(request.agent, 'child');
  assert.equal(request.fingerprint, 'menu');
});

test('a lost Esc receipt holds both sets of controls until the next permission', async t => {
  const { chat, card, api, screen, inline, receipt } = await confirmationCards(t);
  api.cancelTerminalDialog = () => receipt.promise;
  const cancelling = chat.cancelTerminalDialog();
  receipt.reject(Object.assign(new Error('socket closed'), { mayHaveBeenDelivered: true }));
  await cancelling;
  assert.equal(inline().length + screen().length, 0);
  assert.match(chat.cards.textContent, /状态未知/);
  card.ask = { ...card.ask, questionID: 'next' };
  chat.renderQuestion();
  await flush();
  assert.equal(screen().length, 2);
});

test('choosing from the screen retires the pending inline probe and its Esc control', async t => {
  const { chat, api, screen, receipt } = await confirmationCards(t);
  const probe = deferred();
  let signal;
  api.terminalDialog = (_id, s) => { signal = s; return probe.promise; };
  chat.showTerminalDialogCard();
  screen()[1].click();
  receipt.resolve({ sent: true });
  await flush();
  assert.ok(signal.aborted);
  assert.ok(chat.inlineCardHost.hidden);
  probe.resolve(permissionMenu('menu'));
  await flush();
  assert.equal(screen().length, 0);
});

test('Esc in the waiting card leaves an unrelated inline status open', async t => {
  const { chat, screen } = await confirmationCards(t);
  chat.showInlineCard('status', '会话状态', []);
  await chat.cancelTerminalDialog();
  assert.ok(!chat.inlineCardHost.hidden);
  assert.match(chat.inlineCardHost.textContent, /会话状态/);
  assert.equal(screen().length, 0);
});

test('Esc after a dialog closes refreshes stale choices without writing a second key', async t => {
  const { chat, api, screen, inline, sent } = await confirmationCards(t);
  api.cancelTerminalDialog = async () => ({ sent: false, reason: 'no_dialog' });
  api.terminalDialog = async () => ({ open: false });
  await chat.cancelTerminalDialog();
  await flush();
  assert.equal(inline().length + screen().length, 0);
  assert.deepEqual(sent, []);
});

for (const withAsk of [false, true]) test('lost Esc without screen options belongs to just one Codex wait, ask=' + withAsk, async t => {
  const { chat, api, cards } = createChatFixture(t, { engine: 'codex' });
  chat.active = true;
  await chat.load('latest');
  const card = cards.get('run-1');
  Object.assign(card, { state: 'waiting', stateStartedAt: 'first', activity: 'Permission' });
  if (withAsk) card.ask = { kind: 'permission', questionID: 'p', terminalOnly: '请到终端操作' };
  let writes = 0;
  api.cancelTerminalDialog = async () => {
    writes++;
    throw Object.assign(new Error('lost'), { mayHaveBeenDelivered: true });
  };
  const esc = () => chat.cards.querySelector('[data-ask-role="esc"]');
  chat.renderQuestion();
  const old = esc();
  old.click();
  await flush();
  chat.renderQuestion();
  old.click();
  await flush();
  assert.equal(writes, 1);
  assert.equal(esc(), null);
  assert.match(chat.cards.textContent, /状态未知/);
  if (withAsk) card.ask = { ...card.ask, questionID: 'next' };
  else card.stateStartedAt = 'second';
  chat.renderQuestion();
  assert.ok(esc() && !esc().disabled);
});

test('waiting dialog retries stop when hidden or replaced by a plan', async (t) => {
  const { chat, cards, api, timers } = createChatFixture(t);
  chat.active = true;
  const card = cards.get('run-1');
  Object.assign(card, { state: 'waiting', ask: { kind: 'permission', questionID: 'p' } });
  api.terminalDialog = async () => ({ open: false });
  chat.renderQuestion();
  await flush();
  const pending = chat.dialogRetryTimer;
  assert.ok(timers.has(pending));
  chat.visible = false;
  chat.cancelRead();
  assert.equal(timers.has(pending), false);
  chat.visible = true;
  chat.renderQuestion();
  await flush();
  const next = chat.dialogRetryTimer;
  assert.ok(timers.has(next));
  card.ask.plan = 'plan-id';
  chat.renderQuestion();
  assert.equal(timers.has(next), false);
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 0);
});

test('an unreadable permission stops polling and can be re-read in Chat without sending a choice', async (t) => {
  const { chat, cards, api, timers } = createChatFixture(t);
  chat.active = true;
  Object.assign(cards.get('run-1'), { state: 'waiting', ask: { kind: 'permission', questionID: 'p', terminalOnly: '去终端批准' } });
  let reads = 0, writes = 0;
  api.terminalDialog = async () => ++reads <= 5 ? { open: false } : permissionMenu('ready');
  api.answerTerminalDialog = async () => { writes++; return { sent: true }; };
  chat.renderQuestion();
  await flush();
  for (let retry = 0; retry < 4; retry++) {
    timers.get(chat.dialogRetryTimer)();
    await flush();
  }
  assert.equal(chat.dialogRetryTimer, 0);
  chat.cards.querySelector('[data-ask-role="retry-dialog"]').click();
  await flush();
  assert.equal(reads, 6);
  assert.equal(writes, 0);
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 2);
});

test('a dropped key allows manual re-selection and a reconnect never dispatches a stale choice', async (t) => {
  const { chat, cards, api, timers } = createChatFixture(t);
  chat.active = true;
  await chat.load('latest');
  const card = cards.get('run-1');
  Object.assign(card, { state: 'waiting', ask: { kind: 'permission', questionID: 'p', terminalOnly: '去终端批准' } });
  let writes = 0;
  const link = deferred();
  api.terminalDialog = async () => {
    const res = permissionMenu('same');
    res.menu.notAnsweredYet = writes > 0;
    return res;
  };
  api.answerTerminalDialog = async (_id, body, opts) => {
    if (writes) await link.promise;
    opts.onDispatch();
    writes++;
    return { sent: true };
  };
  chat.renderQuestion();
  await flush();
  chat.cards.querySelectorAll('[data-ask-role="opt"]')[1].click();
  await flush();
  timers.get(chat.dialogRefreshTimer)();
  await flush();
  assert.equal(writes, 1, 'the follow-up read must not press the key again');
  chat.cards.querySelectorAll('[data-ask-role="opt"]')[1].click();
  card.ask = { ...card.ask, questionID: 'new' };
  link.resolve();
  await flush();
  assert.equal(writes, 1);
  assert.equal(chat.cards.querySelectorAll('[data-ask-role="opt"]').length, 2);
});

test('live chat feed backs off fallback polling and returns to fast polling when disconnected', async (t) => {
  const f = createChatFixture(t);
  const { chat, cards } = f;
  chat.active = true;
  chat.visible = true;
  chat.identity = { engine: 'claude', run: 'run-1', session: 's-1' };
  chat.waiting = false;
  chat.clearedSession = null;
  chat.mode = 'latest';
  const card = cards.get('run-1');
  const arm = () => { clearTimeout(chat.timer); chat.timer = 0; chat.pollDelay = null; chat.schedulePoll(); };
  card.state = 'working';
  chat.isChatFeedLive = true;
  arm();
  assert.equal(chat.pollDelay, 6000, 'busy with live feed backs off to 6000ms');
  card.state = 'done';
  arm();
  assert.equal(chat.pollDelay, 25000, 'idle with live feed backs off to 25000ms');
  chat.isChatFeedLive = false;
  arm();
  assert.equal(chat.pollDelay, 5000, 'disconnected feed falls back to 5000ms');
  card.state = 'working';
  arm();
  assert.equal(chat.pollDelay, 1200, 'busy fallback is 1200ms');
  chat.isChatFeedLive = true;
  arm();
  assert.equal(chat.pollDelay, 6000);
  chat.isChatFeedLive = false;
  chat.onChatFeedState(false);
  assert.equal(chat.pollDelay, 1200, 'feed disconnect notification immediately re-arms the short timer');
  chat.mode = 'history';
  chat.isChatFeedLive = true;
  arm();
  assert.equal(chat.pollDelay, 1200, 'history view never uses the live-feed backoff');
});

test('chat-changes reports a live feed only while its active subscription is open', async () => {
  const active = new Map(), opened = [], closed = [];
  const stubs = {
    './caps.js': { CAP: { chatChanges: 'chat.changes' }, hasCap: (name) => name === 'chat.changes' },
    './host-client.js': {
      activeHostID: () => 'one', clientFor: (hostID) => ({ hostID }),
      hostDirectory: () => ({ get: () => ({ capabilities: ['chat.changes'] }) }),
    },
    './events.js': {
      subscribeFeed(src, ws, params, handlers) {
        const feed = { ...handlers, src, ws, params: structuredClone(params), state: 'connecting' };
        opened.push(feed); active.set(handlers.client.hostID, feed); return feed;
      },
      unsubscribeFeed(src, feed) { active.delete(feed.client.hostID); closed.push(feed); },
    },
  };
  const context = vm.createContext({ queueMicrotask });
  const mod = new vm.SourceTextModule(readJS('chat-changes.js'), { context });
  await mod.link((name) => {
    const deps = stubs[name]; assert.ok(deps, name);
    return new vm.SyntheticModule(Object.keys(deps), function () { for (const [k, v] of Object.entries(deps)) this.setExport(k, v); }, { context });
  });
  await mod.evaluate();
  const { syncChatFeed, isChatFeedLive } = mod.namespace;
  const chat = {
    p: { hostID: 'one', ws: 'ws', id: 'a' }, mode: 'latest', identity: { session: 's' }, source: 'file',
    transcriptSize: 10, canPoll: () => true, isDead: () => false, transcriptChanged() {},
  };
  syncChatFeed(chat);
  await Promise.resolve();
  assert.equal(opened.length, 1);
  assert.equal(isChatFeedLive(chat), false, 'connecting feed is not live yet');
  opened[0].state = 'open';
  assert.equal(isChatFeedLive(chat), true);
  opened[0].state = 'retry';
  assert.equal(isChatFeedLive(chat), false, 'disconnected feed is not live');
  opened[0].onState('open');
  await Promise.resolve();
  assert.equal(isChatFeedLive(chat), true);
  opened[0].onState('exhausted');
  await Promise.resolve();
  assert.equal(isChatFeedLive(chat), false);
  chat.canPoll = () => false;
  syncChatFeed(chat);
  await Promise.resolve();
  assert.equal(isChatFeedLive(chat), false, 'unregistered pane is not live');
  assert.equal(closed.length, 1);
});

// ---------------------------------------------------------------------------
// Workspace T=0 side-read deferral and cancellation
// ---------------------------------------------------------------------------
async function loadBgtasks() {
  const listeners = new Map(), events = [], errors = [];
  const app = { hostId: 'h1', wsId: 'w1', terminalsLoadingPromise: null };
  const bus = {
    on(name, fn) { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); },
    emit(name) { events.push(name); for (const fn of listeners.get(name) || []) fn(); },
  };
  const calls = [];
  let readImpl = () => Promise.resolve({ notModified: false, etag: '"1"', data: { tasks: [], capacity: null } });
  const apiFor = () => ({ tasks: (...args) => { calls.push(args); return readImpl(...args); } });
  const globals = {
    document: { hidden: false, addEventListener() {} },
    setInterval: () => 1,
    setTimeout, clearTimeout, AbortController, Promise, JSON, Set, Map, Error,
  };
  const context = vm.createContext(globals);
  const module = new vm.SourceTextModule(readJS('bgtasks.js'), { context });
  const stubs = {
    './api.js': { apiFor },
    './state.js': { app },
    './util.js': { bus, store: { get: (_k, f) => f, set() {} } },
    './terminals.js': { addPane() {}, revealPane() {}, allPanes: () => [] },
    './ui.js': { toast() {}, toastError: (prefix, e) => errors.push({ prefix, e }) },
  };
  await module.link((name) => {
    const values = stubs[name];
    assert.ok(values, `unexpected bgtasks import ${name}`);
    return new vm.SyntheticModule(Object.keys(values), function () { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context });
  });
  await module.evaluate();
  return {
    ns: module.namespace, app, bus, calls, errors, events,
    setRead: (fn) => { readImpl = fn; },
  };
}

async function loadRestore() {
  const listeners = new Map(), events = [];
  let hostID = 'h1';
  const app = { wsId: 'w1', ui: { contexts: {} }, workspaces: [{ id: 'w1' }, { id: 'w2' }], restorePending: { bound: () => new Map() }, terminalsLoadingPromise: null };
  const bus = {
    on(name, fn) { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); },
    emit(name, payload) { events.push(name); for (const fn of listeners.get(name) || []) fn(payload); },
  };
  const calls = [];
  let listImpl = () => Promise.resolve({ count: 0, agents: 0, shells: 0, terminals: [] });
  let endedImpl = () => Promise.resolve({ count: 0, agents: [] });
  const apiFor = () => ({
    restoreList: (...args) => { calls.push(['list', ...args]); return listImpl(...args); },
    restoreEnded: (...args) => { calls.push(['ended', ...args]); return endedImpl(...args); },
  });
  const timers = [];
  const context = vm.createContext({
    AbortController, Promise, JSON, Map, Set, Array, String, Number, Error, Date,
    setTimeout: (fn) => { timers.push(fn); return timers.length; },
    clearTimeout() {},
  });
  const module = new vm.SourceTextModule(readJS('restore.js'), { context });
  const stubs = {
    './util.js': { h: () => ({}), icon: () => ({}), bus, store: { get: (_k, f) => f, set() {}, remove() {} }, debounce: (fn) => fn, morph() {} },
    './api.js': { apiFor },
    './host-client.js': { activeHostID: () => hostID, hostDirectory: () => ({ has: () => true, get: () => ({ state: 'online' }) }), workspaceKey: (h, w) => `${h}:${w}` },
    './host-storage.js': { storageSlot: (prefix, h, w) => `${prefix}:${h}:${w}` },
    './state.js': {
      app, loadUi: () => ({ contexts: {} }), persistUi() {}, saveUiNow() {},
      focusRef: () => ({ hostID, wsID: app.wsId }), stillFocused: (ref) => ref.hostID === hostID && ref.wsID === app.wsId,
    },
    './ui.js': { toast() {}, toastError() {}, modal: async () => null },
    './restore-model.js': {
      summary: (view) => ({ count: view?.count || 0 }),
      pendingCounts: () => ({}),
      mergePending: (prev) => prev,
      barState: () => null,
      snapshotContexts: () => ({}),
      recovery: () => ({ pending: new Set(), inFlight: false, closing: new Set(), endedUnknown: false, snapshot: {} }),
      shownItems: () => ({ ids: [], runs: [] }),
      observeRecovery: () => false,
    },
    './end-reason-model.js': { resumeCost: () => '', resumeCostTotal: () => 0, resumeAllText: () => '' },
    './terminals.js': { focusTerminal() {} },
    './commands.js': { register() {} },
    './heal.js': { editHealRulesDialog() {} },
  };
  await module.link((name) => {
    const values = stubs[name];
    assert.ok(values, `unexpected restore import ${name}`);
    return new vm.SyntheticModule(Object.keys(values), function () { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context });
  });
  await module.evaluate();
  return {
    ns: module.namespace, app, bus, calls, events,
    setHost: (h) => { hostID = h; },
    setList: (fn) => { listImpl = fn; },
    setEnded: (fn) => { endedImpl = fn; },
  };
}

test('workspace switch side reads wait for the terminal list, then abort when switching again', async (t) => {
  // bgtasks: deferred until terminalsLoadingPromise settles.
  {
    const bg = await loadBgtasks();
    bg.ns.initBgTasks(); // initial read for w1
    await flush();
    assert.equal(bg.calls.length, 1);
    bg.calls.length = 0;
    const gate = deferred();
    bg.app.wsId = 'w2';
    bg.app.terminalsLoadingPromise = gate.promise;
    bg.bus.emit('workspace');
    await flush();
    assert.equal(bg.calls.length, 0, 'bgtasks read waits while the terminal list is loading');
    gate.resolve();
    await flush();
    assert.equal(bg.calls.length, 1, 'bgtasks read runs once the terminal list settles');
    assert.equal(bg.app.terminalsLoadingPromise, gate.promise);
    const signal = bg.calls[0][1]?.signal;
    assert.ok(signal && typeof signal.aborted === 'boolean');

    // Repeated workspace switch aborts the previous in-flight read.
    const old = deferred();
    bg.setRead((_ws, opts) => new Promise((resolve, reject) => {
      const pending = old;
      const signal = opts?.signal;
      signal?.addEventListener?.('abort', () => reject(new Error('aborted')), { once: true });
      pending.promise.then(resolve, reject);
    }));
    const firstCall = bg.calls.length;
    bg.app.wsId = 'w2'; bg.app.terminalsLoadingPromise = null;
    bg.bus.emit('workspace');
    await flush();
    assert.equal(bg.calls.length, firstCall + 1);
    const firstSignal = bg.calls.at(-1)[1]?.signal;
    assert.equal(firstSignal.aborted, false);
    bg.app.wsId = 'w3';
    bg.bus.emit('workspace');
    await flush();
    assert.equal(firstSignal.aborted, true, 'next workspace switch aborts the older tasks read');
    old.resolve({ notModified: false, etag: '"2"', data: { tasks: [], capacity: null } });
    await flush();
  }

  // restore: both /api/restore and /api/restore/ended defer and abort.
  {
    const rs = await loadRestore();
    const gate = deferred();
    rs.app.terminalsLoadingPromise = gate.promise;
    const listPending = deferred();
    let oldSignals = null;
    rs.setList((ws, signal) => {
      oldSignals = { ws, signal };
      return new Promise((resolve, reject) => {
        signal?.addEventListener?.('abort', () => reject(new Error('aborted')), { once: true });
        listPending.promise.then(resolve, reject);
      });
    });
    const gated = rs.ns.refresh('w1');
    await flush();
    const wsCalls = () => rs.calls.filter(([kind, ws]) => ws === 'w1' && (kind === 'list' || kind === 'ended'));
    assert.equal(wsCalls().length, 0, 'restore reads wait while the terminal list is loading');
    gate.resolve();
    await flush();
    assert.ok(wsCalls().some(([kind]) => kind === 'list'), 'restore list read starts after the list settles');
    assert.ok(wsCalls().some(([kind]) => kind === 'ended'), 'restore ended read starts after the list settles');
    assert.equal(oldSignals.ws, 'w1');
    assert.equal(oldSignals.signal.aborted, false);
    // A second workspace switch aborts the previous reads immediately.
    rs.app.wsId = 'w2';
    const nextList = deferred(), nextEnded = deferred();
    rs.setList((_ws, signal) => new Promise((resolve, reject) => {
      signal?.addEventListener?.('abort', () => reject(new Error('aborted')), { once: true });
      nextList.promise.then(resolve, reject);
    }));
    rs.setEnded((_ws, signal) => new Promise((resolve, reject) => {
      signal?.addEventListener?.('abort', () => reject(new Error('aborted')), { once: true });
      nextEnded.promise.then(resolve, reject);
    }));
    rs.bus.emit('workspace');
    await flush();
    assert.equal(oldSignals.signal.aborted, true, 'new workspace aborts the previous restore list read');
    listPending.resolve({ count: 0, agents: 0, shells: 0, terminals: [] });
    await gated;
    rs.app.wsId = 'w1';
    rs.bus.emit('workspace');
    await flush();
  }

  // Same-host workspace switch preserves the in-flight host-wide refreshPending read so
  // sibling workspaces receive their pending counts.
  {
    const rs = await loadRestore();
    const pendingList = deferred();
    let signal = null;
    rs.setList((_ws, sig) => { signal = sig; return pendingList.promise; });
    const pending = rs.ns.refreshPending('h1');
    await flush();
    assert.ok(signal && signal.aborted === false);
    rs.app.wsId = 'w2';
    rs.bus.emit('workspace');
    assert.equal(signal.aborted, false, 'same-host workspace switch keeps host-wide pending read alive');
    pendingList.resolve({ count: 0, agents: 0, shells: 0, terminals: [] });
    assert.ok(await pending);
  }
});

test('v166 edge cases: unloaded pending panes preserve stored drafts, server Claude waiting without run restores pending:<run>, and 409 session rotation never leaks drafts', async (t) => {
  // 1. An already-dead pane starts with composer locked at 0ms even before /chat settles.
  {
    const f = createChatFixture(t);
    const deadChat = new f.context.AgentChat({
      ...f.pane,
      id: 'pane-dead',
      info: { ...f.pane.info, id: 'pane-dead', alive: false, exitCode: 1 },
    });
    t.after(() => { if (!deadChat.disposed) deadChat.dispose(); });
    assert.equal(deadChat.input.disabled, true, 'dead pane locks textarea immediately on construction');
  }

  // 2. Unloaded / inactive pending pane hitting onPageHide / setActive(false) / dispose
  //    never wipes a pre-existing ws:pane:pending:<run> draft from storage.
  {
    const f = createChatFixture(t);
    const { context, dom } = f;
    const pendingKey = 'ws-1:pane-1:pending:run-1';
    const drafts = context.loadDrafts(dom.storage, f.draftKey);
    context.setDraft(drafts, dom.storage, f.draftKey, pendingKey, { text: 'important waiting draft', caret: 9, refs: [], ws: 'ws-1' }, 1000);
    f.chat.onPageHide?.();
    f.chat.setActive(false);
    f.chat.dispose();
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get(pendingKey)?.text, 'important waiting draft',
      'unloaded pane lifecycle hooks must not erase stored pending:<run> draft');
  }

  // 3. Real server Claude waiting response (no run field) restores pending:<run> via pane.agent.run.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    f.pane.agent = { engine: 'claude', run: 'run-claude' };
    const pendingKey = 'ws-1:pane-1:pending:run-claude';
    const drafts = context.loadDrafts(dom.storage, f.draftKey);
    context.setDraft(drafts, dom.storage, f.draftKey, pendingKey, { text: 'claude reload draft', caret: 6, refs: [], ws: 'ws-1' }, 2000);
    chat.applyWaitingPage({ waiting: '正在等待当前 CLI 的原生会话记录', alive: true });
    assert.equal(chat.input.value, 'claude reload draft', 'waiting page without run restores pending:<run>');
  }

  // 4. Same-run 409 session_changed rotation (s-1 -> s-2) keeps s-1 draft during same-run waiting
  //    but never leaks unedited s-1 text into rotated session s-2.
  {
    const f = createChatFixture(t);
    const { chat, context, dom } = f;
    f.pane.agent = { engine: 'claude', run: 'run-rot' };
    chat.active = true;
    chat.visible = true;
    chat.identity = { engine: 'claude', run: 'run-rot', session: 's-1' };
    chat.identityKey = JSON.stringify(chat.identity);
    chat.input.value = 'secret s-1 draft';
    chat.editDraft();
    chat.invalidateSession('session');
    assert.equal(chat.input.value, 'secret s-1 draft', 'same-run waiting keeps s-1 draft visible');
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get('ws-1:pane-1:s-1')?.text, 'secret s-1 draft');
    f.setPage({
      identity: { engine: 'claude', run: 'run-rot', session: 's-2' },
      source: 'managed',
      start: 0,
      end: 10,
      size: 10,
      items: [],
    });
    await chat.load('latest');
    assert.equal(chat.input.value, '', 'unedited s-1 draft never leaks into rotated session s-2');
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get('ws-1:pane-1:s-2'), undefined);
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get('ws-1:pane-1:s-1')?.text, 'secret s-1 draft');
  }

  // 5. unboundWritable(run-1) -> unboundWritable(run-2) never leaks :unbound draft across runs.
  {
    const f = createChatFixture(t, { engine: 'codex' });
    const { chat, context, dom } = f;
    chat.applyWaitingPage({ waiting: 'wait', writable: true, fresh: true, engine: 'codex', run: 'run-1', alive: true });
    chat.input.value = 'run-1 unbound secret';
    chat.editDraft();
    chat.saveDraft();
    f.pane.agent = { engine: 'codex', run: 'run-2' };
    chat.applyWaitingPage({ waiting: 'wait', writable: true, fresh: true, engine: 'codex', run: 'run-2', alive: true });
    assert.equal(chat.input.value, '', 'unbound draft from run-1 must not leak to run-2');
    assert.equal(context.loadDrafts(dom.storage, f.draftKey).get('ws-1:pane-1:unbound'), undefined);
  }
});

test('main.js publishes the terminal-list loading promise across the workspace switch', () => {
  const main = readJS('main.js');
  const start = main.indexOf('async function switchWorkspace(');
  const end = main.indexOf('\n// Same-workspace switch:', start);
  assert.ok(start >= 0 && end > start);
  const body = main.slice(start, end);
  const publish = body.indexOf('app.terminalsLoadingPromise = t0Gate');
  const emit = body.indexOf("bus.emit('workspace')");
  const clear = body.indexOf('if (app.terminalsLoadingPromise === t0Gate) app.terminalsLoadingPromise = null');
  assert.ok(publish > 0 && emit > publish, 'terminalsLoadingPromise is set before bus.emit(workspace)');
  assert.ok(clear > emit, 'terminalsLoadingPromise is cleared after awaiting the list');
});
