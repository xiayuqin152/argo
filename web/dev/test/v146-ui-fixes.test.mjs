import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK } from '../../js/chat-model-model.js';
import { normalizeDeliveryError } from '../../js/delivery-model.js';
import { reconcileChatReceipts } from '../../js/agent-chat-model.js';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');

function createChatFixture() {
  const source = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace('export function', 'function')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  let nextTimerId = 1;
  const timers = new Map();
  let suggestionReply = { suggestion: '' };
  let suggestionCalls = 0;
  let deliverResolve = null;
  const on = (map, name, fn) => { if (!map.has(name)) map.set(name, new Set()); map.get(name).add(fn); };
  const off = (map, name, fn) => map.get(name)?.delete(fn);
  const docListeners = new Map(), windowListeners = new Map();
  const document = {
    activeElement: null,
    hidden: false,
    querySelector: () => true,
    addEventListener: (name, fn) => on(docListeners, name, fn),
    removeEventListener: (name, fn) => off(docListeners, name, fn),
    emit(name) { for (const fn of [...(docListeners.get(name) || [])]) fn(); },
  };
  class Node {
    constructor(selector = '', attrs = {}) {
      this.selector = selector;
      this.children = [];
      this.listeners = new Map();
      this.parent = null;
      this.isConnected = true;
      this.dataset = {};
      this.value = '';
      this.placeholder = attrs.placeholder || '';
      this.selectionStart = this.selectionEnd = 0;
      this.selectionDirection = 'none';
      Object.assign(this, attrs);
    }
    addEventListener(name, fn) { on(this.listeners, name, fn); }
    removeEventListener(name, fn) { off(this.listeners, name, fn); }
    event(name, init = {}) {
      const e = {
        type: name, key: '', keyCode: 0, defaultPrevented: false, currentTarget: this, target: this,
        preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...init,
      };
      this['on' + name]?.(e);
      for (const fn of [...(this.listeners.get(name) || [])]) fn(e);
      return e;
    }
    contains(el) { return this === el || this.children.some((c) => c instanceof Node && c.contains(el)); }
    append(...children) { for (const child of children) { this.children.push(child); if (child instanceof Node) child.parent = this; } }
    replaceChildren(...children) { for (const c of this.children) if (c instanceof Node) c.isConnected = false; this.children = []; this.append(...children); }
    querySelector(selector) {
      if (this.selector.includes(selector.replace(/^\./, ''))) return this;
      for (const c of this.children) { const found = c instanceof Node && c.querySelector(selector); if (found) return found; }
      return null;
    }
    after(el) { this.parent?.append(el); }
    remove() { this.isConnected = false; }
    setAttribute() {}
    get classList() { return { toggle() {}, contains: () => false }; }
    get style() { return { setProperty() {} }; }
    set hidden(v) { this._hidden = !!v; }
    get hidden() { return !!this._hidden; }
    set disabled(v) { this._disabled = !!v; }
    get disabled() { return !!this._disabled; }
    getClientRects() { return this.isConnected && !this.hidden ? [{}] : []; }
    focus() { document.activeElement = this; this.event('focus'); }
    setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; }
  }
  document.body = new Node('body');
  document.activeElement = document.body;
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof Node) { children.unshift(attrs); attrs = {}; }
    const node = new Node(selector, attrs);
    node.append(...children.filter((c) => c !== null && c !== undefined));
    return node;
  };
  const card = { state: 'done', engine: 'claude', stateStartedAt: '2026-12-20T11:00:00Z', lastReply: '完成' };
  const apiStub = {
    terminalSuggestion: async () => { suggestionCalls++; return suggestionReply; },
    terminalChat: async () => ({ items: [], end: 0, identity: { id: 'sess-1', run: 'run-1', session: 'sess-1', engine: 'claude' } }),
    agentQueue: async () => ({ items: [], later: [] }),
  };
  let restoredFocusCount = 0;
  const context = {
    document,
    window: { localStorage: { getItem: () => null }, addEventListener: (n, fn) => on(windowListeners, n, fn), removeEventListener: (n, fn) => off(windowListeners, n, fn) },
    h, icon: () => new Node('svg'), ChatWindow, chatScope: () => 'fixture', apiFor: () => apiStub, isMac: true,
    createImeGuard: () => createImeGuard({ schedule: (fn) => fn() }), bindImeGuard, askChoices, askLabels,
    app: { wsId: 'ws-1', settings: { workspaceMode: 'session' }, agents: { bound: () => new Map([['run-1', card]]) } },
    activeHostID: () => 'host-1', visiblePane: () => true, bus: { on: () => () => {}, emit() {} },
    chatModelOptions, chatModelBlock, chatModelNameOK, toast() {}, cleanText: (s) => String(s || ''),
    fallbackIsSlashText: (s) => String(s || '').trimStart().startsWith('/'),
    partitionChatAttachments: (list) => ({ images: [], otherAttachments: list || [] }),
    quoteDraftFits: () => true, loadDrafts: () => new Map(), setDraft() {}, draftKey: (h) => `loom.drafts:${h}`, hostIdentity: () => 'host-1',
    chatReceiptStatus: () => ({ kind: 'delivered' }),
    newAttemptID: () => 'attempt', LINK_WAIT_MS: 1, questionAnswered() {}, chatElapsed: () => '1 秒',
    ChatNavigation: class { constructor() { this.el = new Node('nav'); this.panel = new Node('panel', { hidden: true }); this.ime = createImeGuard(); } pause() {} resume() {} dispose() {} updateReady() {} },
    IntersectionObserver: class { observe() {} disconnect() {} }, ResizeObserver: class { observe() {} disconnect() {} },
    setTimeout: (fn) => { const id = nextTimerId++; timers.set(id, fn); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    cancelAnimationFrame() {},
  };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;\nglobalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(() => new Promise((resolve) => { deliverResolve = resolve; }));
  const el = new Node('pane'), head = new Node('head'), acts = new Node('acts'), host = new Node('host');
  head.append(acts); el.append(head, host);
  const chat = new context.AgentChat({
    id: 't-1', hostID: 'host-1', ws: 'ws-1', agent: { run: 'run-1', engine: 'claude' }, info: {}, el, head, host,
    markSeen() {}, flushOutbox() {}, refit() {}, focus() {}, restoreTerminalFocusReport() { restoredFocusCount++; },
  });
  chat.active = chat.visible = true;
  chat.el.hidden = false;
  chat.identity = { id: 'sess-1', run: 'run-1', session: 'sess-1', engine: 'claude' };
  chat.input.disabled = false;
  chat.input.value = '';
  chat.saveDraft = () => {};
  chat.renderPending = () => {};
  chat.poll = () => {};
  return {
    chat, card, document,
    setSuggestion: (s) => { suggestionReply = { suggestion: s }; },
    getCalls: () => suggestionCalls,
    getRestoredFocusCount: () => restoredFocusCount,
    resolveDelivery: (v) => deliverResolve?.(v),
    flushTimers: async () => {
      const entries = [...timers.entries()];
      timers.clear();
      for (const [, fn] of entries) fn();
      await new Promise((r) => setImmediate(r));
    },
  };
}

test('Ghost suggestion resumes probing after transient tab hide / view switch and never flashes stale suggestion after manual send', async () => {
  const f = createChatFixture();
  f.setSuggestion('');
  f.chat.updateComposer();

  // Tab hides before first retry produces a suggestion -> must NOT wedge stint!
  f.document.hidden = true;
  f.document.emit('visibilitychange');
  assert.equal(f.chat.ghostStintKey, '', 'transient pause clears unfinished stint key');

  f.document.hidden = false;
  f.setSuggestion('提交代码并跑单测');
  f.document.emit('visibilitychange');
  await f.flushTimers();
  assert.equal(f.chat.ghostOverlay.hidden, false);
  assert.equal(f.chat.ghostTextEl.textContent, '提交代码并跑单测');

  // User types a custom message and sends it manually -> stale suggestion must NOT flash back!
  f.chat.input.value = '我自己写的另一条消息';
  f.chat.input.event('input');
  f.chat.updateComposer();
  const sendPromise = f.chat.send();
  let sendErr = null;
  sendPromise.catch((e) => { sendErr = e; });
  await new Promise((r) => setImmediate(r));
  assert.equal(sendErr, null, sendErr ? String(sendErr.stack || sendErr) : '');
  assert.equal(f.chat.input.value, '');
  assert.equal(f.chat.ghostOverlay.hidden, true, 'stale suggestion must not reappear when input clears on manual send');
  const tabAfterSend = f.chat.input.event('keydown', { key: 'Tab' });
  assert.equal(tabAfterSend.defaultPrevented, false);
  assert.equal(f.chat.input.value, '');
  f.resolveDelivery({ ok: true, delivered: true });
  await sendPromise;

  // Switching Terminal -> Chat calls restoreTerminalFocusReport and prevents mousedown blur on toggle buttons.
  const mdEv = f.chat.chatBtn.event('mousedown');
  assert.equal(mdEv.defaultPrevented, true);
  f.chat.setActive(false, true);
  f.chat.setActive(true, true);
  assert.ok(f.getRestoredFocusCount() >= 1);
});

test('Delivery quick-composer syncs on open, syncs on code-context-rendered, and suppresses FocusOut on pane controls', () => {
  const deliverySrc = readJS('delivery.js');
  const codeCtxSrc = readJS('code-context.js');
  const termsSrc = readJS('terminals.js');
  assert.match(deliverySrc, /renderImages\(termId\);\s*renderCodeContexts\(\);[\s\S]{0,120}c\.sync\(\);/);
  assert.match(deliverySrc, /bus\.on\('code-context-rendered'/);
  assert.match(deliverySrc, /onmousedown:\s*\(e\)\s*=>\s*e\.preventDefault\?\.\(\),\s*onclick:\s*\(\)\s*=>\s*toggleComposer/);
  assert.match(codeCtxSrc, /bus\.emit\('code-context-rendered',\s*\{\s*hostID:\s*p\.hostID,\s*id:\s*p\.id\s*\}\)/);
  assert.match(termsSrc, /restoreTerminalFocusReport\(\)/);
  assert.match(termsSrc, /this\.el\?\.querySelector\?\.\('\.dq-composer'\)/);
  assert.match(termsSrc, /supportsSuggestionFocus\(\)/);
});

test('normalizeDeliveryError rewrites legacy quick-command refusal wording for chat sends only', () => {
  const raw = '终端输入框里有你还没发出的内容，请先发出或清空，常用命令没有发送；请先在终端里看一下';
  assert.equal(
    normalizeDeliveryError(raw, 'chat'),
    '终端输入框里有你还没发出的内容，请先发出或清空，消息没有发送；请先在终端里看一下',
  );
  assert.equal(normalizeDeliveryError(raw, 'quick-command'), raw);
  assert.equal(normalizeDeliveryError(raw, ''), raw);
});

test('Unmanaged working Claude session on legacy remote host queues follow-up message behind in-flight queued item and auto-flushes on turn completion', async () => {
  const source = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace('export function', 'function')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  const docListeners = new Map(), windowListeners = new Map();
  const on = (map, name, fn) => { if (!map.has(name)) map.set(name, new Set()); map.get(name).add(fn); };
  const off = (map, name, fn) => map.get(name)?.delete(fn);
  class Node {
    constructor(selector = '', attrs = {}) {
      this.selector = selector;
      this.children = [];
      this.listeners = new Map();
      this.parent = null;
      this.isConnected = true;
      this.dataset = {};
      this.value = '';
      this.placeholder = attrs.placeholder || '';
      this.selectionStart = this.selectionEnd = 0;
      Object.assign(this, attrs);
    }
    addEventListener(name, fn) { on(this.listeners, name, fn); }
    removeEventListener(name, fn) { off(this.listeners, name, fn); }
    contains(el) { return this === el || this.children.some((c) => c instanceof Node && c.contains(el)); }
    append(...children) { for (const child of children) { this.children.push(child); if (child instanceof Node) child.parent = this; } }
    replaceChildren(...children) { this.children = []; this.append(...children); }
    querySelector() { return null; }
    after(el) { this.parent?.append(el); }
    remove() { this.isConnected = false; }
    setAttribute() {}
    get classList() { return { toggle() {}, contains: () => false }; }
    get style() { return { setProperty() {} }; }
    set hidden(v) { this._hidden = !!v; }
    get hidden() { return !!this._hidden; }
    set disabled(v) { this._disabled = !!v; }
    get disabled() { return !!this._disabled; }
    getClientRects() { return [{}]; }
    focus() {}
    setSelectionRange() {}
  }
  const document = {
    activeElement: null, hidden: false, body: new Node('body'),
    querySelector: () => true,
    addEventListener: (name, fn) => on(docListeners, name, fn),
    removeEventListener: (name, fn) => off(docListeners, name, fn),
  };
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof Node) { children.unshift(attrs); attrs = {}; }
    const node = new Node(selector, attrs);
    node.append(...children.filter((c) => c !== null && c !== undefined));
    return node;
  };
  const unmanagedCard = { state: 'working', engine: 'claude' };
  const identity = { engine: 'claude', session: 'sess-u1', pid: 42 };
  const calls = [];
  let nextAttempt = 1;
  let legacyServerHasCap = false;
  const context = {
    document,
    window: { localStorage: { getItem: () => null }, addEventListener: (n, fn) => on(windowListeners, n, fn), removeEventListener: (n, fn) => off(windowListeners, n, fn) },
    h, icon: () => new Node('svg'), ChatWindow, chatScope: () => 'fixture',
    apiFor: () => ({ terminalChat: async () => ({ items: [], end: 10, identity, alive: true }) }),
    isMac: true,
    CAP: { terminalSuggestion: 'terminal.suggestion' },
    hasCap: (name) => (name === 'terminal.suggestion' ? legacyServerHasCap : true),
    hostDirectory: () => ({ get: () => ({ capabilities: legacyServerHasCap ? ['terminal.suggestion'] : [] }) }),
    normalizeDeliveryError,
    reconcileChatReceipts,
    capChatReceipts: (items) => items,
    createImeGuard: () => createImeGuard({ schedule: (fn) => fn() }), bindImeGuard, askChoices, askLabels,
    app: { wsId: 'ws-1', settings: { workspaceMode: 'session' }, agents: { bound: () => new Map() } },
    activeHostID: () => 'host-remote', visiblePane: () => true, bus: { on: () => () => {}, emit() {} },
    chatModelOptions, chatModelBlock, chatModelNameOK, toast() {}, cleanText: (s) => String(s || ''),
    fallbackIsSlashText: (s) => String(s || '').trimStart().startsWith('/'),
    partitionChatAttachments: (list) => ({
      images: (list || []).filter((a) => a.kind === 'image').map((a) => a.path),
      otherAttachments: (list || []).filter((a) => a.kind !== 'image'),
    }),
    formatChatPayload: (text) => text,
    quoteDraftFits: () => true, loadDrafts: () => new Map(), setDraft() {}, store: {}, draftKey: (h) => `loom.drafts:${h}`,
    chatReceiptStatus: () => '已投递 · 等待原生确认',
    newAttemptID: () => `att-${nextAttempt++}`, LINK_WAIT_MS: 1, questionAnswered() {}, chatElapsed: () => '1 秒',
    ChatNavigation: class { constructor() { this.el = new Node('nav'); this.panel = new Node('panel', { hidden: true }); this.ime = createImeGuard(); } pause() {} resume() {} dispose() {} updateReady() {} },
    IntersectionObserver: class { observe() {} disconnect() {} }, ResizeObserver: class { observe() {} disconnect() {} },
    setTimeout: () => 1, clearTimeout() {}, cancelAnimationFrame() {},
  };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;\nglobalThis.setChatDelivery = setChatDelivery;`, context);
  let rejectWithGuard = false;
  context.setChatDelivery(async (req) => {
    calls.push(req);
    if (rejectWithGuard) {
      return {
        ok: false,
        notSent: true,
        code: 'guard',
        error: '终端输入框里有你还没发出的内容，请先发出或清空，常用命令没有发送；请先在终端里看一下',
      };
    }
    return { ok: true, delivered: true };
  });

  const el = new Node('pane'), head = new Node('head'), acts = new Node('acts'), host = new Node('host');
  head.append(acts); el.append(head, host);
  const chat = new context.AgentChat({
    id: 't-u1', hostID: 'host-remote', ws: 'ws-1', agent: null,
    info: { alive: true, unmanaged: unmanagedCard }, el, head, host,
    markSeen() {}, flushOutbox() {}, refit() {}, focus() {},
  });
  chat.active = chat.visible = true;
  chat.el.hidden = false;
  chat.waiting = false;
  chat.identity = identity;
  chat.input.disabled = false;
  chat.saveDraft = () => {};
  chat.renderPending = () => {};
  chat.poll = () => {};

  // Message 1 succeeds and remains unconfirmed in pending while Claude is working.
  chat.input.value = '第一条指令';
  chat.updateComposer();
  await chat.send();
  assert.equal(calls.length, 1);
  assert.equal(calls[0].source, 'chat');
  assert.equal(chat.pending.length, 1);
  assert.equal(chat.pending[0].kind, 'delivered');

  // Message 2 (with an image) hits legacy ptyd guard refusal because Message 1 is queued in Claude.
  rejectWithGuard = true;
  chat.input.value = '继续补充第二条';
  chat.attachments = [{ image: true, title: '/tmp/paste-1.png', label: 'paste-1.png', text: '' }];
  chat.updateComposer();
  await chat.send();
  assert.equal(calls.length, 2);
  assert.equal(chat.pending.length, 2);
  assert.equal(chat.pending[1].kind, 'local-queued', 'second message is held in local queue instead of failing');
  assert.equal(chat.input.value, '', 'composer stays clean while message 2 waits');

  // Once the working turn finishes (or earlier item confirms) and terminal queue clears,
  // sending Message 3 while Message 2 is mid-flush queues M3 behind M2 in strict FIFO order!
  rejectWithGuard = false;
  unmanagedCard.state = 'done';
  chat.updateComposer();
  // While M2 is mid-flush (state === 'done'), send M3 -> must FIFO-queue behind M2, NOT fail!
  chat.input.value = '紧跟在第二条后面的第三条';
  chat.updateComposer();
  const sendM3 = chat.send();
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  await sendM3;
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(calls.length, 4, 'queued M2 and FIFO-chained M3 both dispatch in order');
  assert.equal(calls[2].text, '继续补充第二条');
  assert.deepEqual(Array.from(calls[2].images || []), ['/tmp/paste-1.png']);
  assert.equal(calls[3].text, '紧跟在第二条后面的第三条');
  assert.equal(chat.pending[1].kind, 'delivered');
  assert.equal(chat.pending[2].kind, 'delivered');

  // On an upgraded v1.0.146+ host (legacyServerHasCap = true), a real user draft guard surfaces normalized error + terminal button.
  legacyServerHasCap = true;
  unmanagedCard.state = 'working';
  rejectWithGuard = true;
  chat.input.value = '第三条撞上真实终端草稿';
  chat.updateComposer();
  await chat.send();
  const failedItem = chat.pending.at(-1);
  assert.equal(failedItem.kind, 'failed');
  assert.match(failedItem.failed, /消息没有发送/);
  assert.doesNotMatch(failedItem.failed, /常用命令没有发送/);
});

test('showTerminalDialogCard probes /dialog even when card.state is done and renders clickable Yes/No options for unhooked /model dialogs', async () => {
  const f = createChatFixture();
  const answered = [];
  f.chat.api = {
    ...f.chat.api,
    switchModel: async () => ({ switched: false, message: 'PreModelSwitch hook 需要确认，请在终端中完成模型切换' }),
    terminalDialog: async () => ({
      open: true,
      engine: 'claude',
      menu: {
        prompt: 'Switch model?',
        detail: 'A PreModelSwitch hook asked you to confirm',
        options: ['Yes, switch to claude-sonnet-5-5', 'No, go back'],
        highlighted: 0,
        fingerprint: 'fp-model-1',
      },
    }),
    answerTerminalDialog: async (id, body) => {
      answered.push({ id, body });
      return { sent: true };
    },
  };
  await f.chat.switchClaudeModelInPlace('claude-sonnet-5-5', f.card);
  await new Promise((r) => setImmediate(r));
  const findButtons = (node, out = []) => {
    if (!node) return out;
    if (String(node.selector || '').startsWith('button') && node.dataset?.askRole === 'opt') out.push(node);
    for (const c of node.children || []) findButtons(c, out);
    return out;
  };
  const optBtns = findButtons(f.chat.inlineCardHost);
  assert.equal(optBtns.length, 2, 'renders both Yes and No buttons inside ChatUI inline card');
  assert.equal(optBtns[0].children[0], 'Yes, switch to claude-sonnet-5-5');
  await optBtns[0].onclick();
  assert.equal(answered.length, 1);
  assert.equal(answered[0].body.fingerprint, 'fp-model-1');
  assert.equal(answered[0].body.index, 0);
  assert.equal(f.chat.inlineCardHost.hidden, true, 'dismisses inline dialog card once answered');
});
