import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { questionFields, sendQuestionReply } from '../../js/agent-reply.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK } from '../../js/chat-model-model.js';

// Real AgentChat constructor/methods and IME guard; this DOM fixture models
// focus loss on disabled/hidden controls, not browser layout or native IME.
const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function')
  .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
const modelSource = fs.readFileSync(new URL('../../js/chat-model.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
const deferred = () => { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; };
const tick = () => new Promise(resolve => setImmediate(resolve));
function fixture() {
  const frames = [], sent = [], docListeners = new Map(), windowListeners = new Map();
  let hostID = 'host';
  const on = (map, name, fn) => { if (!map.has(name)) map.set(name, new Set()); map.get(name).add(fn); };
  const off = (map, name, fn) => map.get(name)?.delete(fn);
  const document = { activeElement: null, hidden: false, querySelector: () => true,
    addEventListener: (name, fn) => on(docListeners, name, fn), removeEventListener: (name, fn) => off(docListeners, name, fn) };
  class Node {
    constructor(selector = '', attrs = {}) { this.selector = selector; this.children = []; this.listeners = new Map(); this.parent = null; this.isConnected = true; this.dataset = {}; this.value = ''; this.selectionStart = this.selectionEnd = 0; this.selectionDirection = 'none'; Object.assign(this, attrs); }
    addEventListener(name, fn) { on(this.listeners, name, fn); }
    removeEventListener(name, fn) { off(this.listeners, name, fn); }
    event(name, init = {}) {
      const e = { type: name, key: '', keyCode: 0, defaultPrevented: false, currentTarget: this, target: this,
        preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...init };
      this['on' + name]?.(e);
      for (const fn of [...(this.listeners.get(name) || [])]) fn(e);
      return e;
    }
    click() { if (!this.disabled) this.event('click'); }
    contains(el) { return this === el || this.children.some(c => c instanceof Node && c.contains(el)); }
    append(...children) { for (const child of children) { this.children.push(child); if (child instanceof Node) child.parent = this; } }
    prepend(...children) { this.children.unshift(...children); for (const child of children) if (child instanceof Node) child.parent = this; }
    replaceChildren(...children) { for (const c of this.children) if (c instanceof Node) c.isConnected = false; this.children = []; this.append(...children); }
    querySelector(selector) { if (this.selector.includes(selector.replace(/^\./, ''))) return this; for (const c of this.children) { const found = c instanceof Node && c.querySelector(selector); if (found) return found; } return null; }
    after(el) { this.parent?.append(el); }
    remove() { this.isConnected = false; }
    setAttribute() {}
    get classList() { return { toggle() {} }; }
    get style() { return { setProperty() {} }; }
    set hidden(v) { this._hidden = v; if (v && this.contains(document.activeElement)) document.activeElement = document.body; }
    get hidden() { return !!this._hidden; }
    set disabled(v) { this._disabled = v; if (v && document.activeElement === this) document.activeElement = document.body; }
    get disabled() { return !!this._disabled; }
    getClientRects() { return this.isConnected && !this.hidden && !this.parent?.hidden ? [{}] : []; }
    focus() {
      if (this.disabled || !this.getClientRects().length) return;
      const old = document.activeElement;
      if (old === this) return;
      old?.event('focusout'); document.activeElement = this; this.event('focus');
      for (const fn of [...(docListeners.get('focusin') || [])]) fn({ target: this });
    }
    blur() { if (document.activeElement === this) { this.event('focusout'); document.activeElement = document.body; } }
    setSelectionRange(a, b, direction = 'none') { this.selectionStart = a; this.selectionEnd = b; this.selectionDirection = direction; }
  }
  document.body = new Node('body'); document.activeElement = document.body;
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof Node) { children.unshift(attrs); attrs = {}; }
    const node = new Node(selector, attrs); node.append(...children.filter(c => c !== null && c !== undefined)); return node;
  };
  const card = { state: 'waiting', ask: { kind: 'question', text: 'Continue?', questionID: 'q1', options: ['Yes'] } };
  const context = { document, window: { localStorage: { getItem: () => null }, addEventListener: (name, fn) => on(windowListeners, name, fn), removeEventListener: (name, fn) => off(windowListeners, name, fn) },
    h, icon: () => new Node('svg'), ChatWindow, chatScope: () => 'fixture', apiFor: () => ({}), isMac: false,
    createImeGuard: () => createImeGuard({ schedule: fn => frames.push(fn) }), bindImeGuard, askChoices, askLabels, questionFields, sendQuestionReply,
    app: { wsId: 'workspace', agents: { bound: () => new Map([['run', card]]) } }, activeHostID: () => hostID, visiblePane: () => true, bus: { on: () => () => {}, emit() {} },
    chatModelOptions, chatModelBlock, chatModelNameOK, toast() {},
    newAttemptID: () => 'attempt', LINK_WAIT_MS: 1, questionAnswered() {}, chatElapsed: () => '1 秒',
    ChatNavigation: class { constructor() { this.el = new Node('nav'); this.ime = createImeGuard(); } dispose() {} updateReady() {} },
    IntersectionObserver: class { observe() {} disconnect() {} }, ResizeObserver: class { observe() {} disconnect() {} },
    clearTimeout, setTimeout, cancelAnimationFrame() {} };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;`, context);
  vm.runInContext(`${modelSource}\nglobalThis.switchChatModel = switchChatModel;`, context);
  context.chatModelModule = { switchChatModel: context.switchChatModel };
  const el = new Node('pane'), head = new Node('head'), acts = new Node('acts'), host = new Node('host'); head.append(acts); el.append(head, host);
  const chat = new context.AgentChat({ id: 'terminal', hostID: 'host', ws: 'workspace', agent: { run: 'run', engine: 'claude' }, info: {}, el, head, host, markSeen() {} });
  chat.active = chat.visible = true; chat.el.hidden = false; chat.identity = { run: 'run', session: 'one', engine: 'claude' };
  chat.input.disabled = false; chat.input.value = 'keep draft'; chat.input.setSelectionRange(2, 7, 'backward');
  chat.projection = () => ({ groups: [] }); chat.saveDraft = () => {};
  chat.api.replyAgent = async (...args) => { sent.push(args); return { status: 'sent', id: 'q1' }; };
  chat.renderQuestion();
  return { chat, card, context, document, sent, frames, docListeners, windowListeners, other: new Node('other'), setHost: value => { hostID = value; }, free: () => chat.cards.querySelector('input'), reply: () => chat.cards.children[0].children.find(c => c instanceof Node && c.children.includes('回复')) };
}

test('free-answer Enter uses the button, rejects empty text, and delivers only once while pending', async () => {
  const f = fixture(), write = deferred();
  f.chat.api.replyAgent = (...args) => { f.sent.push(args); return write.promise; };
  const free = f.free(); free.focus(); free.value = '   '; free.event('keydown', { key: 'Enter' });
  assert.equal(f.sent.length, 0);
  free.value = 'custom answer';
  free.event('keydown', { key: 'Enter' }); assert.equal(f.sent.length, 1, 'Enter activates the existing reply button');
  free.event('keydown', { key: 'Enter', repeat: true }); f.reply().click();
  assert.equal(f.sent.length, 1); assert.equal(f.sent[0][1].text, 'custom answer');
  write.reject(Error('fixture failure')); await tick();
  assert.equal(free.value, 'custom answer'); assert.equal(f.reply().disabled, false);
  free.event('keydown', { key: 'Enter' }); assert.equal(f.sent.length, 2); await tick();
});

for (const keyupFirst of [false, true]) test(`free-answer IME confirm and bare redispatch do not send (${keyupFirst ? 'WebKit keyup first' : 'keydown first'})`, async () => {
  const f = fixture(), free = f.free(); free.focus(); free.value = '日本語回答';
  free.event('compositionstart'); free.event('keydown', { key: 'Enter', keyCode: 229, isComposing: true });
  free.event('compositionend'); if (keyupFirst) free.event('keyup', { key: 'Enter' });
  const bare = free.event('keydown', { key: 'Enter' });
  assert.equal(f.sent.length, 0); assert.equal(bare.defaultPrevented, true);
  free.event('keyup', { key: 'Enter' }); f.frames.splice(0).forEach(fn => fn());
  free.event('keydown', { key: 'Enter' }); assert.equal(f.sent.length, 1); await tick();
  const second = fixture(); second.free().value = 'button answer'; second.reply().click();
  assert.equal(second.sent[0][1].text, 'button answer');
});

test('keyboard latest transfers focus to the transcript after the jump button hides', async () => {
  const f = fixture(), read = deferred(); f.chat.jump.hidden = false; f.chat.jump.focus();
  f.chat.load = async () => { await read.promise; f.chat.bottom(); };
  const loading = f.chat.latest(); read.resolve(); await loading;
  assert.equal(f.document.activeElement === f.chat.scroller, true, 'hidden jump hands focus to the transcript');
  assert.equal(f.chat.input.value, 'keep draft'); assert.deepEqual([f.chat.input.selectionStart, f.chat.input.selectionEnd], [2, 7]);
  assert.equal(f.docListeners.get('focusin')?.size || 0, 0);
});

for (const change of ['other-control', 'other-and-body', 'leave-chat', 'window-blur', 'hidden-page']) test(`pending latest does not steal focus after ${change}`, async () => {
  const f = fixture(), read = deferred(); f.chat.jump.hidden = false; f.chat.jump.focus();
  f.chat.load = async () => { await read.promise; f.chat.bottom(); };
  const loading = f.chat.latest();
  if (change.startsWith('other')) { f.other.focus(); if (change === 'other-and-body') f.other.blur(); }
  if (change === 'leave-chat') { f.chat.active = false; f.chat.el.hidden = true; }
  if (change === 'window-blur') for (const fn of [...(f.windowListeners.get('blur') || [])]) fn();
  if (change === 'hidden-page') f.document.hidden = true;
  read.resolve(); await loading;
  assert.notEqual(f.document.activeElement, f.chat.scroller);
  assert.equal(f.docListeners.get('focusin')?.size || 0, 0);
});

test('keyboard interrupt transfers focus only when the footer hides and preserves draft selection', async () => {
  const f = fixture(), request = deferred(); f.card.state = 'working'; f.chat.renderQuestion();
  f.chat.api.interruptAgent = () => request.promise;
  f.chat.stopBtn.focus(); f.chat.stopBtn.click();
  f.card.state = 'done'; f.chat.renderQuestion();
  assert.equal(f.document.activeElement === f.chat.input, true, 'state may hide the footer before HTTP returns');
  assert.equal(f.chat.input.value, 'keep draft'); assert.deepEqual([f.chat.input.selectionStart, f.chat.input.selectionEnd, f.chat.input.selectionDirection], [2, 7, 'backward']);
  f.other.focus(); request.resolve({ sent: true, stopped: true }); await tick();
  assert.equal(f.document.activeElement === f.other, true, 'late interrupt completion must not reclaim focus');
});

test('interrupt completion before the footer hides retains focus ownership until the state update', async () => {
  const f = fixture(); f.card.state = 'working'; f.chat.renderQuestion();
  f.chat.api.interruptAgent = async () => ({ sent: true, stopped: true });
  f.chat.stopBtn.focus(); f.chat.stopBtn.click(); await tick();
  assert.notEqual(f.document.activeElement, f.chat.input);
  f.card.state = 'done'; f.chat.renderQuestion(); assert.equal(f.document.activeElement === f.chat.input, true);
});

test('a user focus change during interrupt prevents both state and response from reclaiming focus', async () => {
  const f = fixture(), request = deferred(); f.card.state = 'working'; f.chat.renderQuestion();
  f.chat.api.interruptAgent = () => request.promise;
  f.chat.stopBtn.focus(); f.chat.stopBtn.click(); f.other.focus(); f.other.blur();
  f.card.state = 'done'; f.chat.renderQuestion(); request.resolve({ sent: true, stopped: true }); await tick();
  assert.equal(f.document.activeElement, f.document.body);
});

test('a failed interrupt releases its focus handoff before a later unrelated state update', async () => {
  const f = fixture(); f.card.state = 'working'; f.chat.renderQuestion();
  f.chat.api.interruptAgent = async () => { throw Error('fixture failure'); };
  f.chat.stopBtn.focus(); f.chat.stopBtn.click(); await tick();
  f.card.state = 'done'; f.chat.renderQuestion();
  assert.equal(f.document.activeElement === f.chat.input, false);
  assert.equal(f.docListeners.get('focusin')?.size || 0, 0);
});

test('free-answer leaves unhandled shortcuts to Chat and owns Enter and IME keys', async () => {
  const f = fixture(), free = f.free(); free.value = 'private answer';
  for (const key of [{ key: 'f', ctrlKey: true }, { key: 'f', metaKey: true }, { key: 'Escape' }, { key: 'Enter', shiftKey: true }]) {
    let stopped = 0;
    const event = free.event('keydown', { ...key, stopPropagation() { stopped++; } });
    assert.equal(stopped, 0); assert.equal(event.defaultPrevented, false);
  }
  let stopped = 0;
  free.event('compositionstart');
  free.event('keydown', { key: 'f', ctrlKey: true, stopPropagation() { stopped++; } });
  assert.equal(stopped, 1); assert.equal(f.sent.length, 0);
  free.event('compositionend'); stopped = 0;
  const enter = free.event('keydown', { key: 'Enter', stopPropagation() { stopped++; } });
  assert.equal(stopped, 1); assert.equal(enter.defaultPrevented, true); assert.equal(f.sent.length, 1);
  await tick();
});

// WebKit can retain activeElement on a disabled button. Retiring its old
// session must release that element before renderRun can create a new handoff.
for (const name of ['stopBtn', 'jump']) test(`session reset releases a retained ${name} focus before a replacement is rendered`, () => {
  const f = fixture(), control = f.chat[name];
  control.hidden = false; control.focus();
  const marker = name === 'stopBtn' ? 'stopFocus' : 'jumpFocus';
  f.chat[marker] = f.chat.holdControlFocus(control);
  control._disabled = true; // WebKit's disabled-control focus retention.
  f.chat.resetSessionActions();
  assert.equal(f.document.activeElement, f.document.body);
  f.chat.identity = { run: 'run', session: 'replacement', engine: 'claude' };
  f.chat.renderRun({ state: 'done' });
  assert.equal(f.document.activeElement, f.document.body, 'the replacement cannot recreate an old control handoff');
  assert.equal(f.docListeners.get('focusin')?.size || 0, 0);
  assert.equal(f.chat.input.value, 'keep draft');
  assert.deepEqual([f.chat.input.selectionStart, f.chat.input.selectionEnd], [2, 7]);
});

function modelFixture(disableBlurs, engine = 'codex') {
  const f = fixture();
  f.chat.p.agent = { run: 'run', engine };
  f.chat.identity = { run: 'run', session: 'one', engine };
  Object.assign(f.card, { state: 'done', ask: null, profile: 'Fixture', engine, modelSelection: '', usage: { model: 'observed' } });
  f.chat.api.agent = async () => f.card;
  f.chat.api.modelTiers = async () => ({ tiers: [{ profile: 'Fixture', engine, model: 'configured', available: true }] });
  f.chat.modelDraftOwner = owner => owner;
  f.chat.handoffModelDraft = owner => ({ session: owner.identity.session });
  f.context.defaultSize = () => ({ cols: 80, rows: 24 });
  f.chat.modelBtn.hidden = false;
  if (!disableBlurs) Object.defineProperty(f.chat.modelBtn, 'disabled', {
    configurable: true, get() { return !!this._disabled; }, set(value) { this._disabled = value; },
  });
  f.chat.modelBtn.focus();
  return f;
}

function modelDialog(f, result) {
  const observed = {};
  f.context.modal = async options => {
    observed.previous = f.document.activeElement;
    const dialogInput = f.context.h('input.text', {});
    const box = f.context.h('div.dialog', {}, dialogInput);
    options.focusScope?.add(box);
    dialogInput.focus();
    f.chat.renderModel(f.card);
    assert.equal(f.chat.modelBtn.disabled, false, 'a live render keeps the modal opener enabled');
    const picked = typeof result === 'function' ? result(options) : result;
    options.focusScope?.delete(box);
    dialogInput.isConnected = false;
    if (f.document.activeElement === dialogInput) f.document.activeElement = f.document.body;
    if (!options.canRestoreFocus || options.canRestoreFocus(observed.previous)) observed.previous.focus();
    return picked;
  };
  return observed;
}

function modelRestart(f) {
  const entered = deferred(), response = deferred();
  f.chat.api.restartAgent = () => { entered.resolve(); return response.promise; };
  return { entered, response };
}

function assertModelListenersReleased(f) {
  assert.equal(f.docListeners.get('focusin')?.size || 0, 0);
  assert.equal(f.windowListeners.get('blur')?.size || 0, 0);
}

for (const boundary of ['session-reset', 'inactive-chat', 'dispose']) {
  test(`pending model ownership is released immediately on ${boundary}`, async () => {
    const f = modelFixture(true), catalog = deferred();
    f.chat.api.modelTiers = () => catalog.promise;
    const pending = f.chat.changeModel(); await tick();
    assert.equal(f.docListeners.get('focusin')?.size, 1);
    if (boundary === 'session-reset') f.chat.resetSessionActions();
    if (boundary === 'inactive-chat') {
      f.chat.navigation.pause = () => {};
      f.chat.p.flushOutbox = f.chat.p.refit = () => {};
      f.chat.setActive(false);
    }
    if (boundary === 'dispose') f.chat.dispose();
    assertModelListenersReleased(f);
    catalog.reject(Error('fixture catalog failure')); await pending;
    assertModelListenersReleased(f);
    assert.notEqual(f.document.activeElement, f.chat.modelBtn);
  });
}

for (const disableBlurs of [true, false]) {
  test(`Chat model cancellation restores the keyboard opener (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs), dialog = modelDialog(f, null);
    await f.chat.changeModel();
    assert.equal(dialog.previous, disableBlurs ? f.document.body : f.chat.modelBtn);
    assert.equal(f.document.activeElement, f.chat.modelBtn);
    assert.equal(f.chat.modelBtn.disabled, false);
    assertModelListenersReleased(f);
  });

  test(`Chat model catalog failure restores the keyboard opener (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs);
    f.chat.api.modelTiers = async () => { throw Error('fixture catalog failure'); };
    await f.chat.changeModel();
    assert.equal(f.document.activeElement, f.chat.modelBtn);
    assert.equal(f.chat.modelBtn.disabled, false);
    assertModelListenersReleased(f);
  });

  test(`closing the model dialog after a workspace change cannot restore the old button (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs);
    modelDialog(f, () => { f.context.app.wsId = 'other'; return 'configured'; });
    await f.chat.changeModel();
    assert.notEqual(f.document.activeElement, f.chat.modelBtn);
    assertModelListenersReleased(f);
  });

  test(`Chat model restart failure restores the keyboard opener (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs), dialog = modelDialog(f, 'configured'), restart = modelRestart(f);
    const switching = f.chat.changeModel(); await restart.entered.promise;
    assert.equal(dialog.previous, disableBlurs ? f.document.body : f.chat.modelBtn);
    assert.equal(f.chat.modelBtn.disabled, true);
    restart.response.reject(Error('fixture restart failure'));
    await switching;
    assert.equal(f.document.activeElement, f.chat.modelBtn);
    assert.equal(f.chat.modelBtn.disabled, false);
    assertModelListenersReleased(f);
  });

  for (const boundary of ['host', 'workspace', 'run', 'dispose']) {
    test(`late model failure cannot restore old focus after ${boundary} (disableBlurs=${disableBlurs})`, async () => {
      const f = modelFixture(disableBlurs); modelDialog(f, 'configured');
      const restart = modelRestart(f), switching = f.chat.changeModel(); await restart.entered.promise;
      if (boundary === 'host') f.setHost('other');
      if (boundary === 'workspace') f.context.app.wsId = 'other';
      if (boundary === 'run') {
        f.chat.p.agent.run = 'other'; f.chat.identity = { ...f.chat.identity, run: 'other' };
        f.chat.resetSessionActions();
      }
      if (boundary === 'dispose') {
        f.chat.disposed = true; f.chat.modelBtn.isConnected = false;
        if (f.document.activeElement === f.chat.modelBtn) f.document.activeElement = f.document.body;
      }
      restart.response.reject(Error('stale fixture failure')); await switching;
      assert.notEqual(f.document.activeElement, f.chat.modelBtn);
      assertModelListenersReleased(f);
    });
  }

  test(`model failure does not steal a newer focus owner, even after it blurs (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs); modelDialog(f, 'configured');
    const restart = modelRestart(f), switching = f.chat.changeModel(); await restart.entered.promise;
    f.other.focus(); f.other.blur();
    restart.response.reject(Error('fixture restart failure')); await switching;
    assert.equal(f.document.activeElement, f.document.body);
    assertModelListenersReleased(f);
  });

  test(`successful model replacement never returns focus to the old button (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs); modelDialog(f, 'configured');
    const restart = modelRestart(f), replacementInput = f.context.h('textarea', {});
    const replacement = { notice: {}, setActive() { replacementInput.focus(); } };
    f.context.allPanes = () => [{ hostID: 'host', id: 'terminal' }, { hostID: 'host', id: 'new-terminal', chat: replacement }];
    f.context.adoptTerminal = () => assert.fail('the visible old pane uses swap');
    f.context.swapTerminal = () => { f.chat.disposed = true; f.chat.modelBtn.isConnected = false; return true; };
    f.context.defaultSize = () => ({ cols: 80, rows: 24 });
    const switching = f.chat.changeModel(); await restart.entered.promise;
    restart.response.resolve({ terminal: { id: 'new-terminal' }, resumed: true }); await switching;
    assert.equal(f.document.activeElement, replacementInput);
    assert.notEqual(f.document.activeElement, f.chat.modelBtn);
    assertModelListenersReleased(f);
  });

  test(`Claude in-place model switch success and failure restore keyboard opener without pane swap (disableBlurs=${disableBlurs})`, async () => {
    const f = modelFixture(disableBlurs, 'claude'); modelDialog(f, 'configured');
    const switched = [];
    f.chat.api.switchModel = async (run, model, opts) => { switched.push({ run, model, opts }); return { switched: true, model }; };
    f.chat.poll = () => {};
    await f.chat.changeModel();
    assert.equal(switched.length, 1);
    assert.equal(switched[0].model, 'configured');
    assert.equal(switched[0].opts.resume, false);
    assert.equal(f.document.activeElement, f.chat.modelBtn);
    assert.equal(f.chat.modelBtn.disabled, false);
    assertModelListenersReleased(f);

    f.chat.api.switchModel = async () => { throw Error('in-place refused'); };
    await f.chat.changeModel();
    assert.equal(f.document.activeElement, f.chat.modelBtn);
    assert.equal(f.chat.modelBtn.disabled, false);
    assertModelListenersReleased(f);
  });
}

test('UX-21: Alt+Enter does not send in AgentChat input, while bare Enter sends', () => {
  const f = fixture();
  let sendCalls = 0;
  f.chat.send = () => { sendCalls++; };
  const altEnter = f.chat.input.event('keydown', { key: 'Enter', altKey: true });
  assert.equal(altEnter.defaultPrevented, false, 'Alt+Enter stays unprevented for textarea newline');
  assert.equal(sendCalls, 0);
  const shiftEnter = f.chat.input.event('keydown', { key: 'Enter', shiftKey: true });
  assert.equal(shiftEnter.defaultPrevented, false);
  assert.equal(sendCalls, 0);
  const bareEnter = f.chat.input.event('keydown', { key: 'Enter' });
  assert.equal(bareEnter.defaultPrevented, true);
  assert.equal(sendCalls, 1);
});

test('UX-21: renderRun shows distinct unmanaged busy tooltip and notSent restore includes result.error', async () => {
  const f = fixture();
  f.chat.renderRun({ state: 'working' });
  assert.match(f.chat.sendBtn.title, /现有投递规则/);
  // Switch to unmanaged CLI: no run on pane or identity.
  f.chat.p.agent = null;
  f.chat.identity = { engine: 'claude', session: 'manual-1' };
  f.chat.renderRun({ state: 'working' });
  assert.match(f.chat.sendBtn.title, /不支持排队/);
  assert.match(f.chat.sendBtn.title, /空输入框/);
});

test('chat-question-double-reply-and-unknown: free-answer Enter locks sibling buttons with free.readOnly (preserving focus) and enters unknown state after post-dispatch error', async () => {
  const f = fixture(), write = deferred();
  const answered = [];
  f.context.questionAnswered = (...args) => answered.push(args);
  let onDispatchFn = null;
  f.chat.api.replyAgent = (...args) => {
    f.sent.push(args);
    onDispatchFn = args[2]?.onDispatch;
    return write.promise;
  };
  const free = f.free();
  const yesBtn = f.chat.cards.children[0].children.find(c => c?.children?.includes('Yes'));
  const replyBtn = f.reply();
  free.focus();
  assert.equal(f.document.activeElement, free);
  free.value = 'keyboard reply';
  free.event('keydown', { key: 'Enter' });

  // While pending: all buttons disabled, free is readOnly (NOT disabled so focus stays on free!).
  assert.equal(f.sent.length, 1);
  assert.equal(yesBtn.disabled, true);
  assert.equal(replyBtn.disabled, true);
  assert.equal(free.readOnly, true);
  assert.equal(free.disabled, false);
  assert.equal(f.document.activeElement, free, 'free input keeps focus while reply is in flight');
  yesBtn.click();
  assert.equal(f.sent.length, 1, 'sibling option button blocked while free reply is pending');

  // Post-dispatch failure transitions to unknown state and hides controls without calling questionAnswered.
  onDispatchFn();
  write.reject(new Error('network lost after send'));
  await tick();
  assert.equal(f.chat.unknownQuestion, 'q1');
  assert.equal(f.chat.notice.textContent, '接收结果未知 · 请查看原会话');
  assert.equal(answered.length, 0);
  assert.equal(f.free(), null, 'free input removed after unknown delivery');
  assert.equal(f.reply(), undefined, 'reply button removed after unknown delivery');
});
