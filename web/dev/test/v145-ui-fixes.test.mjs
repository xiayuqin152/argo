import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK } from '../../js/chat-model-model.js';
import { trackFields } from '../../js/draft.js';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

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
  const on = (map, name, fn) => { if (!map.has(name)) map.set(name, new Set()); map.get(name).add(fn); };
  const off = (map, name, fn) => map.get(name)?.delete(fn);
  const docListeners = new Map(), windowListeners = new Map();
  const document = {
    activeElement: null,
    hidden: false,
    querySelector: () => true,
    addEventListener: (name, fn) => on(docListeners, name, fn),
    removeEventListener: (name, fn) => off(docListeners, name, fn),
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
  const card = { state: 'done', engine: 'claude', stateStartedAt: '2026-12-20T10:00:00Z', lastReply: '已完成修改' };
  let terminalChatHandler = async () => ({ items: [], start: 0, end: 0, newer: false, identity: { run: 'run-1', engine: 'claude', pid: 1, start: '1', started: '2026-12-20T09:00:00Z', session: 'sess-1' } });
  const apiStub = {
    terminalSuggestion: async () => { suggestionCalls++; return suggestionReply; },
    terminalChat: async (...args) => terminalChatHandler(...args),
  };
  const busListeners = new Map();
  const bus = {
    on: (name, fn) => { on(busListeners, name, fn); return () => off(busListeners, name, fn); },
    emit: (name, ...args) => { for (const fn of [...(busListeners.get(name) || [])]) fn(...args); },
  };
  let ioCallback = null;
  const context = {
    document,
    AbortController,
    window: { localStorage: { getItem: () => null }, addEventListener: (n, fn) => on(windowListeners, n, fn), removeEventListener: (n, fn) => off(windowListeners, n, fn) },
    h, icon: () => new Node('svg'), ChatWindow, chatScope: () => 'fixture', apiFor: () => apiStub, isMac: true,
    createImeGuard: () => createImeGuard({ schedule: (fn) => fn() }), bindImeGuard, askChoices, askLabels,
    app: { wsId: 'ws-1', settings: { workspaceMode: 'session' }, agents: { bound: () => new Map([['run-1', card]]) } },
    activeHostID: () => 'host-1', visiblePane: () => true, bus,
    chatModelOptions, chatModelBlock, chatModelNameOK, toast() {}, cleanText: (s) => String(s || ''),
    fallbackIsSlashText: (s) => String(s || '').trimStart().startsWith('/'),
    loadDrafts: () => new Map(), setDraft() {}, draftKey: (h) => `loom.drafts:${h}`, hostIdentity: () => 'host-1', store: {},
    nearChatBottom: () => true, isUserNotice: () => false,
    newAttemptID: () => 'attempt', LINK_WAIT_MS: 1, questionAnswered() {}, chatElapsed: () => '1 秒',
    ChatNavigation: class { constructor() { this.el = new Node('nav'); this.panel = new Node('panel', { hidden: true }); this.ime = createImeGuard(); } dispose() {} updateReady() {} pause() {} resume() {} reset() {} },
    IntersectionObserver: class { constructor(cb) { ioCallback = cb; } observe() {} disconnect() {} }, ResizeObserver: class { observe() {} disconnect() {} },
    setTimeout: (fn) => { const id = nextTimerId++; timers.set(id, fn); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    cancelAnimationFrame() {},
  };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;`, context);
  const el = new Node('pane'), head = new Node('head'), acts = new Node('acts'), host = new Node('host');
  head.append(acts); el.append(head, host);
  const chat = new context.AgentChat({ id: 't-1', hostID: 'host-1', ws: 'ws-1', agent: { run: 'run-1', engine: 'claude' }, info: {}, el, head, host, markSeen() {} });
  chat.active = chat.visible = true;
  chat.el.hidden = false;
  chat.identity = { id: 'sess-1', run: 'run-1', session: 'sess-1', engine: 'claude' };
  chat.input.disabled = false;
  chat.input.value = '';
  chat.saveDraft = () => {};
  return {
    chat, card, timers, bus,
    setIntersecting: (isIntersecting) => ioCallback?.([{ isIntersecting }]),
    setSuggestion: (s) => { suggestionReply = { suggestion: s }; },
    setTerminalChat: (fn) => { terminalChatHandler = fn; },
    getCalls: () => suggestionCalls,
    flushTimer: async () => {
      const entries = [...timers.entries()];
      timers.clear();
      for (const [, fn] of entries) fn();
      await new Promise((r) => setImmediate(r));
    },
  };
}

test('Post-turn ghost suggestion: probes idle turn, hides during IME/typing, restores on empty, and accepts via Tab or ArrowRight without auto-sending', async () => {
  const f = createChatFixture();
  f.setSuggestion('推送分支并运行全量测试');
  f.chat.updateComposer();
  assert.equal(f.chat.ghostOverlay.hidden, true);

  await f.flushTimer();
  assert.equal(f.getCalls(), 1);
  assert.equal(f.chat.ghostOverlay.hidden, false);
  assert.equal(f.chat.ghostTextEl.textContent, '推送分支并运行全量测试');
  assert.equal(f.chat.input.placeholder, '', 'native placeholder clears while ghost overlay is visible');

  // Bare Enter on empty input must NOT send the unaccepted ghost suggestion.
  let sentCount = 0;
  const origSend = f.chat.send.bind(f.chat);
  f.chat.send = (...args) => { sentCount++; return origSend(...args); };
  const enterEv = f.chat.input.event('keydown', { key: 'Enter' });
  assert.equal(enterEv.defaultPrevented, true);
  assert.equal(f.chat.input.value, '');

  // IME composition hides ghost overlay immediately and restores on compositionend.
  f.chat.input.event('compositionstart');
  assert.equal(f.chat.ghostOverlay.hidden, true);
  assert.notEqual(f.chat.input.placeholder, '');
  f.chat.input.event('compositionend');
  assert.equal(f.chat.ghostOverlay.hidden, false);

  // Manual typing hides ghost without consuming it; clearing input restores ghost from memory.
  f.chat.input.value = '手动输入';
  f.chat.input.event('input');
  assert.equal(f.chat.ghostOverlay.hidden, true);
  f.chat.input.value = '';
  f.chat.input.event('input');
  assert.equal(f.chat.ghostOverlay.hidden, false);
  assert.equal(f.getCalls(), 1, 'restores cached suggestion without re-fetching');

  // Shift+Tab must NOT accept suggestion (preserves backward focus traversal).
  const shiftTab = f.chat.input.event('keydown', { key: 'Tab', shiftKey: true });
  assert.equal(shiftTab.defaultPrevented, false);
  assert.equal(f.chat.input.value, '');

  // Unmodified Tab accepts suggestion into editable input, caret at end, without auto-sending.
  sentCount = 0;
  const tabEv = f.chat.input.event('keydown', { key: 'Tab' });
  assert.equal(tabEv.defaultPrevented, true);
  assert.equal(f.chat.input.value, '推送分支并运行全量测试');
  assert.equal(f.chat.input.selectionStart, '推送分支并运行全量测试'.length);
  assert.equal(f.chat.ghostOverlay.hidden, true);
  assert.equal(sentCount, 0, 'Tab fills composer without auto-sending');

  // A second Tab does NOT preventDefault (normal focus traversal).
  const secondTab = f.chat.input.event('keydown', { key: 'Tab' });
  assert.equal(secondTab.defaultPrevented, false);

  // Next turn transition clears consumed state and probes fresh suggestion via ArrowRight.
  f.card.state = 'working';
  f.chat.updateComposer();
  assert.equal(f.chat.ghostSuggestion, '');
  f.chat.input.value = '';
  f.card.state = 'done';
  f.card.stateStartedAt = '2026-12-20T10:05:00Z';
  f.setSuggestion('继续部署到测试环境');
  f.chat.updateComposer();
  await f.flushTimer();
  assert.equal(f.chat.ghostOverlay.hidden, false);
  const rightEv = f.chat.input.event('keydown', { key: 'ArrowRight' });
  assert.equal(rightEv.defaultPrevented, true);
  assert.equal(f.chat.input.value, '继续部署到测试环境');

  // Next turn: Escape dismisses ghost suggestion for the current turn without filling;
  // and on a subsequent turn, clicking the Tab badge fills the suggestion into composer.
  f.chat.input.value = '';
  f.card.state = 'working';
  f.chat.updateComposer();
  f.card.state = 'done';
  f.card.stateStartedAt = '2026-12-20T10:08:00Z';
  f.setSuggestion('检查日志输出');
  f.chat.updateComposer();
  await f.flushTimer();
  assert.equal(f.chat.ghostOverlay.hidden, false);
  assert.match(f.chat.ghostBadgeEl.title, /检查日志输出/);
  const escEv = f.chat.input.event('keydown', { key: 'Escape' });
  assert.equal(escEv.defaultPrevented, true);
  assert.equal(f.chat.ghostOverlay.hidden, true);
  assert.equal(f.chat.input.value, '');

  f.card.state = 'working';
  f.chat.updateComposer();
  f.card.state = 'done';
  f.card.stateStartedAt = '2026-12-20T10:12:00Z';
  f.setSuggestion('运行回归用例并核对结果');
  f.chat.updateComposer();
  await f.flushTimer();
  assert.equal(f.chat.ghostOverlay.hidden, false);
  f.chat.ghostBadgeEl.event('click');
  assert.equal(f.chat.input.value, '运行回归用例并核对结果');
  assert.equal(f.chat.ghostOverlay.hidden, true);
});

test('Closing Settings clears ghost probe state for hidden/inactive panes so they re-probe when visible again', async () => {
  const f = createChatFixture();
  f.chat.poll = () => {};
  f.chat.syncQueue = () => {};
  f.chat.renderQuestion = () => {};
  f.chat.renderApprovals = () => {};

  // Exhaust initial retries with empty replies so ghostProbeDoneKey & ghostStintKey are set.
  f.setSuggestion('');
  f.chat.updateComposer();
  for (let i = 0; i < 4; i++) await f.flushTimer();
  assert.equal(f.getCalls(), 4);
  assert.notEqual(f.chat.ghostProbeDoneKey, '');
  assert.notEqual(f.chat.ghostStintKey, '');

  // Opening Settings hides #center via display:none -> IntersectionObserver marks visible = false.
  f.setIntersecting(false);
  f.bus.emit('settings-visibility', true);
  assert.equal(f.chat.visible, false);

  // Closing Settings emits settings-visibility=false synchronously BEFORE IntersectionObserver fires.
  // Probe keys must clear immediately while deferring the network probe until visible becomes true.
  f.setSuggestion('关闭设置后恢复推荐回复');
  f.bus.emit('settings-visibility', false);
  assert.equal(f.chat.ghostProbeDoneKey, '');
  assert.equal(f.chat.ghostStintKey, '');
  assert.equal(f.timers.size, 0, 'must not schedule probe while pane is still hidden');

  // When IntersectionObserver restores visibility, updateComposer re-probes and renders the suggestion.
  f.setIntersecting(true);
  assert.equal(f.chat.visible, true);
  await f.flushTimer();
  assert.equal(f.getCalls(), 5);
  assert.equal(f.chat.ghostSuggestion, '关闭设置后恢复推荐回复');
  assert.equal(f.chat.ghostOverlay.hidden, false);

  // Inactive background session: closing Settings clears probe keys without probing until reactivated.
  const bg = createChatFixture();
  bg.setSuggestion('');
  bg.chat.updateComposer();
  for (let i = 0; i < 4; i++) await bg.flushTimer();
  assert.notEqual(bg.chat.ghostProbeDoneKey, '');
  bg.chat.active = false;
  bg.setSuggestion('切回后台标签后的推荐');
  bg.bus.emit('settings-visibility', false);
  assert.equal(bg.chat.ghostProbeDoneKey, '');
  assert.equal(bg.chat.ghostStintKey, '');
  assert.equal(bg.timers.size, 0, 'must not schedule probe for inactive background pane');
  bg.chat.active = true;
  bg.chat.updateComposer();
  await bg.flushTimer();
  assert.equal(bg.getCalls(), 5);
  assert.equal(bg.chat.ghostSuggestion, '切回后台标签后的推荐');
});

test('trackFields dynamically respects [data-draft="off"] toggled on receipt containers', () => {
  class El {
    constructor(tagName, props = {}) {
      this.tagName = tagName;
      this.dataset = {};
      this.children = [];
      this.parent = null;
      this.isConnected = true;
      this.listeners = new Map();
      Object.assign(this, props);
    }
    append(...kids) { for (const k of kids) { k.parent = this; this.children.push(k); } }
    getAttribute(name) { return name === 'role' ? (this.role || null) : (this[name] || null); }
    contains(other) { return this === other || this.children.some((c) => c.contains(other)); }
    closest(sel) {
      if (sel === '[data-draft="off"]') {
        for (let cur = this; cur; cur = cur.parent) if (cur.dataset?.draft === 'off') return cur;
      }
      return null;
    }
    querySelectorAll() {
      const out = [];
      const walk = (n) => {
        for (const c of n.children) {
          if (['INPUT', 'TEXTAREA', 'SELECT'].includes(c.tagName)) out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    }
    addEventListener(t, fn) { if (!this.listeners.has(t)) this.listeners.set(t, new Set()); this.listeners.get(t).add(fn); }
    removeEventListener(t, fn) { this.listeners.get(t)?.delete(fn); }
    dispatchEvent() {}
  }

  const root = new El('DIV');
  const section = new El('SECTION');
  const ta = new El('TEXTAREA', { id: 'cmd-ta', value: '', defaultValue: '' });
  section.append(ta);
  root.append(section);

  const tracked = trackFields(root);
  ta.value = '派发指令';
  for (const fn of root.listeners.get('input') || []) fn({ target: ta, isTrusted: true });
  assert.equal(tracked.dirty(), true);

  // Once receipt arrives and container opts out via data-draft="off", dirty() becomes false.
  section.dataset.draft = 'off';
  assert.equal(tracked.dirty(), false);

  delete section.dataset.draft;
  assert.equal(tracked.dirty(), true);
  tracked.stop();
});

test('Round 33 Web fixes (#6-#9) and DECSET 1004 FocusOut suppression contracts', () => {
  assert.match(readJS('api.js'), /terminalSuggestion:\s*\(id,\s*signal\s*=\s*null(?:,\s*opts\s*=\s*null)?\)\s*=>\s*req\('GET',\s*`\/api\/terminals\/\$\{enc\(id\)\}\/suggestion(?:\$\{opts\?\.surface\s*\?\s*`\?\$\{qs\(\{\s*surface:\s*opts\.surface\s*\}\)\}`\s*:\s*''\})?`/);
  assert.match(readJS('terminals.js'), /if\s*\(d\s*===\s*'\\x1b\[O'[\s\S]{0,160}this\.chat\?\.active/);
  assert.match(readJS('terminals.js'), /bus\.emit\('terminal-disposed',\s*\{\s*hostID:\s*this\.hostID,\s*id:\s*this\.id,\s*closed,\s*dropDraft\s*\}\)/);
  assert.match(readJS('delivery.js'), /bus\.on\('terminal-disposed',\s*\(\{\s*hostID,\s*id,\s*closed\s*=\s*false,\s*dropDraft\s*=\s*false\s*\}\s*=\s*\{\}\)/);
  assert.match(readJS('delivery.js'), /if\s*\(!dropDraft\)\s*\{\s*try\s*\{\s*c\.saveClosedDraft\(\);/);
  assert.match(readJS('disk-banner.js'), /else\s+host\(\)\.prepend\(node\)/);
  assert.match(readCSS('app.css'), /\.backdrop\s*~\s*\.disk-bar,\s*\.usage-backdrop\s*~\s*\.disk-bar,\s*\.monitor-backdrop\s*~\s*\.disk-bar/);
  assert.match(readCSS('app.css'), /#overlays:has\(\.bw-history-popover,\s*\.rmd-menu\)\s*\.disk-bar\s*\{\s*z-index:\s*840;\s*\}/);
  assert.match(readJS('team.js'), /'aria-label':\s*`选择台账 \$\{it\.id\}`,\s*dataset:\s*\{\s*draft:\s*'off'\s*\}/);
  assert.match(readJS('settings.js'), /const queryIme = createImeGuard\(\);\s*const unbindQueryIme = bindImeGuard\(query,\s*queryIme\);/);
  assert.match(readJS('workspace-notes.js'), /wsIme = createImeGuard\(\);/);
  assert.match(readJS('workspace-notes.js'), /if\s*\(pop\.contains\(e\.target\)\s*&&\s*wsIme\?\.ownsKeyDown\(e\)\)/);
});

test('computeGhostStintKey and load() hydration guard handle unboundWritable, TerminalAgentIdentity.session, tailEnd, and identityChanged cleanly', async () => {
  const f = createChatFixture();
  f.chat.poll = () => {};
  f.chat.schedulePoll = () => {};
  f.chat.syncQueue = () => {};
  f.chat.renderItems = () => {};
  f.chat.renderPending = () => {};
  f.chat.renderApprovals = () => {};
  f.chat.loadApprovals = () => {};
  f.chat.pinToBottomAfterLayout = () => {};
  f.chat.bottom = () => {};

  // 1. Unbound writable session (!identity, end === 0) falls back to card timestamp and includes unboundWritable.run.
  f.chat.identity = null;
  f.chat.identityKey = null;
  f.chat.p.agent = null;
  f.chat.p.info = { unmanaged: { state: 'done', engine: 'codex', stateStartedAt: '2026-12-22T10:00:00Z', lastReply: '第一轮完成' } };
  f.chat.unboundWritable = { engine: 'codex', run: 'run-unbound-1' };
  f.chat.end = 0;
  assert.equal(f.chat.computeGhostStintKey(), 't-1|run-unbound-1|s:2026-12-22T10:00:00Z');
  f.chat.unboundWritable = { engine: 'codex', run: '' };
  f.setSuggestion('第一轮建议');
  f.chat.updateComposer();
  assert.equal(f.chat.computeGhostStintKey(), 't-1||s:2026-12-22T10:00:00Z');
  await f.flushTimer();
  assert.equal(f.getCalls(), 1);
  assert.equal(f.chat.ghostSuggestion, '第一轮建议');
  // Consume the suggestion; next turn updates stateStartedAt without an observed working state.
  assert.equal(f.chat.dismissGhostSuggestion(), true);
  f.chat.p.info.unmanaged.stateStartedAt = '2026-12-22T10:05:00Z';
  f.setSuggestion('第二轮建议');
  f.chat.updateComposer();
  assert.equal(f.chat.computeGhostStintKey(), 't-1||s:2026-12-22T10:05:00Z');
  await f.flushTimer();
  assert.equal(f.getCalls(), 2);
  assert.equal(f.chat.ghostSuggestion, '第二轮建议');

  // 2. Server TerminalAgentIdentity ({engine, pid, start, started, session}, no .id) uses session and tailEnd without churn.
  const idA = { engine: 'claude', pid: 101, start: '11', started: '2026-12-22T10:00:00Z', session: 'sess-a' };
  const idB = { engine: 'claude', pid: 102, start: '12', started: '2026-12-22T10:06:00Z', session: 'sess-b' };
  f.chat.unboundWritable = null;
  f.chat.identity = idA;
  f.chat.end = 100;
  f.chat.tailEnd = 240;
  assert.equal(f.chat.computeGhostStintKey(), 't-1|sess-a|e:240');
  f.chat.tailEnd = undefined;
  f.chat.end = 240;
  assert.equal(f.chat.computeGhostStintKey(), 't-1|sess-a|e:240', 'jumping back to latest preserves stint key');
  f.chat.identity = idB;
  assert.equal(f.chat.computeGhostStintKey(), 't-1|sess-b|e:240', 'distinct unmanaged sessions do not collide');

  // 3. load() on identityChanged suppresses unsettled e:0 probe during resetWindow()/updateComposer()
  //    and schedules a single probe under the settled page.end after showWindow().
  const observedKeys = [];
  const origSync = f.chat.syncGhostSuggestionProbe.bind(f.chat);
  f.chat.syncGhostSuggestionProbe = (card) => {
    const res = origSync(card);
    if (f.chat.ghostStintKey) observedKeys.push(f.chat.ghostStintKey);
    return res;
  };
  f.chat.cancelGhostProbe({ clearState: true });
  f.chat.identity = null;
  f.chat.identityKey = null;
  f.chat.end = 0;
  f.chat.p.info = { unmanaged: { state: 'done', engine: 'claude', stateStartedAt: '2026-12-22T10:10:00Z', lastReply: '完成' } };
  f.setSuggestion('新会话建议');
  const callsBeforeLoad = f.getCalls();
  f.setTerminalChat(async () => ({
    identity: { engine: 'claude', pid: 201, start: '21', started: '2026-12-22T10:10:00Z', session: 'sess-hydrated' },
    items: [{ id: 'm1', type: 'message', role: 'assistant', text: '完成', offset: 0 }],
    start: 0,
    end: 320,
    newer: false,
    alive: true,
  }));
  await f.chat.load('latest');
  assert.equal(f.chat.hydratingTranscript, false);
  assert.equal(f.chat.end, 320);
  assert.equal(f.chat.ghostStintKey, 't-1|sess-hydrated|e:320');
  assert.ok(observedKeys.length > 0 && observedKeys.every((k) => k === 't-1|sess-hydrated|e:320'),
    `expected only settled stint key, saw: ${JSON.stringify(observedKeys)}`);
  assert.equal(f.timers.size, 1, 'schedules exactly one probe timer after hydration settles');
  await f.flushTimer();
  assert.equal(f.getCalls(), callsBeforeLoad + 1);
  assert.equal(f.chat.ghostSuggestion, '新会话建议');

  // 4. Scrolled up (!stuck): tail poll advancing tailEnd updates stint key and probes once;
  //    subsequent jump to latest with same page.end preserves stint key without re-probing.
  f.chat.stuck = false;
  f.setSuggestion('新回合滚动建议');
  f.setTerminalChat(async () => ({
    identity: { engine: 'claude', pid: 201, start: '21', started: '2026-12-22T10:10:00Z', session: 'sess-hydrated' },
    items: [{ id: 'm2', type: 'message', role: 'assistant', text: '第二回合', offset: 320 }],
    start: 320,
    end: 480,
    newer: false,
    alive: true,
  }));
  await f.chat.load('tail');
  assert.equal(f.chat.tailEnd, 480);
  assert.equal(f.chat.ghostStintKey, 't-1|sess-hydrated|e:480');
  await f.flushTimer();
  assert.equal(f.getCalls(), callsBeforeLoad + 2);
  assert.equal(f.chat.ghostSuggestion, '新回合滚动建议');

  f.chat.stuck = true;
  f.setTerminalChat(async () => ({
    identity: { engine: 'claude', pid: 201, start: '21', started: '2026-12-22T10:10:00Z', session: 'sess-hydrated' },
    items: [{ id: 'm2', type: 'message', role: 'assistant', text: '第二回合', offset: 320 }],
    start: 320,
    end: 480,
    newer: false,
    alive: true,
  }));
  await f.chat.load('latest');
  assert.equal(f.chat.tailEnd, undefined);
  assert.equal(f.chat.end, 480);
  assert.equal(f.chat.ghostStintKey, 't-1|sess-hydrated|e:480');
  assert.equal(f.timers.size, 0, 'jumping to latest with unchanged max offset must not re-probe');
  assert.equal(f.chat.ghostSuggestion, '新回合滚动建议');
});

