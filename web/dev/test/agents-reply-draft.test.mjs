import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { sendQuestionReply } from '../../js/agent-reply.js';
import { UNKNOWN_DELIVERY_MESSAGE } from '../../js/delivery-model.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { FOCUSABLE, captureFocusTarget, findFocusTarget } from '../../js/focus.js';
import { saidParts } from '../../js/agent-insight-model.js';
import { fixture as combinationFixture, installClock, tick } from './support/agents-combination-review-fixture.mjs';

const source = fs.readFileSync(new URL('../../js/agents.js', import.meta.url), 'utf8');
const start = source.indexOf('async function answerAsk('), end = source.indexOf('// v1.22 Agent', start);
assert.ok(start >= 0 && end > start);
const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no; }); return { promise, resolve, reject }; };
const util = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
const domSource = util.slice(util.indexOf('export function h('), util.indexOf('// ---------- icons')).replace(/^export /gm, '');
const pressSource = fs.readFileSync(new URL('../../js/press.js', import.meta.url), 'utf8').replace(/^export /gm, '');
const paneSource = source.slice(source.indexOf('class SessionInfo {'), source.indexOf("setAgentRename((p, title)"));
const teamSource = source.slice(source.indexOf('function renderSessionView('), source.indexOf('// FT4-03:', source.indexOf('function renderSessionView(')));
const memberSource = source.slice(source.indexOf('function renderMemberView('), source.indexOf('// AG-07:'));
const saidSource = source.slice(source.indexOf('// FT97-01'), source.indexOf('// FT70-01')).replace(/^export /gm, '');
const liveStatusStart = source.indexOf('function liveStatus(');
const liveStatusSource = source.slice(liveStatusStart, source.indexOf('\n}\n', liveStatusStart) + 3);
const insightSource = fs.readFileSync(new URL('../../js/agent-insight.js', import.meta.url), 'utf8');
const memberSaidSource = insightSource.slice(insightSource.indexOf('// FT97-01'), insightSource.indexOf('// FT99-01'));
const clipboardSource = fs.readFileSync(new URL('../../js/clipboard.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');

// Minimal DOM with detachment/focus and reflected attributes. The real h,
// morph, patchChildren, pane render, team renderer, IME guard and answerAsk
// run together in a VM. No browser, service or third-party DOM dependency.
function fixture() {
  const document = { activeElement: null, listeners: {} }, window = { listeners: {} };
  let body;
  class Node {
    constructor(type) { this.nodeType = type; this.parentNode = null; this.childNodes = []; }
    get isConnected() { return this === body || !!this.parentNode?.isConnected; }
    get children() { return this.childNodes.filter(n => n.nodeType === 1); }
    contains(node) { return node === this || this.childNodes.some(n => n.contains(node)); }
    remove() {
      if (this.contains(document.activeElement)) {
        const active = document.activeElement;
        active.dispatch('blur'); active.dispatch('focusout'); document.activeElement = body;
      }
      if (this.parentNode) this.parentNode.childNodes.splice(this.parentNode.childNodes.indexOf(this), 1);
      this.parentNode = null;
    }
    append(...nodes) { for (const n of nodes) this.insertBefore(n instanceof Node ? n : new Text(n), null); }
    insertBefore(node, before) {
      if (node === before) return node;
      node.remove();
      const at = before === null ? this.childNodes.length : this.childNodes.indexOf(before);
      assert.ok(at >= 0); this.childNodes.splice(at, 0, node); node.parentNode = this;
      return node;
    }
    replaceChildren(...nodes) { for (const n of [...this.childNodes]) n.remove(); this.append(...nodes); }
    get textContent() { return this.nodeType === 3 ? this.nodeValue : this.childNodes.map(n => n.textContent).join(''); }
    set textContent(text) { this.replaceChildren(...(text ? [new Text(text)] : [])); }
  }
  class Text extends Node {
    constructor(text) { super(3); this.nodeName = '#text'; this.nodeValue = String(text); }
  }
  class Element extends Node {
    constructor(tag) {
      super(1); this.tagName = this.nodeName = tag.toUpperCase(); this.attrs = {}; this.dataset = {};
      this.style = {}; this.listeners = {}; this.value = ''; this.selectionStart = this.selectionEnd = 0;
      this.selectionDirection = 'none'; this.scrollTop = 0; this.offsetParent = {};
      this.classList = { add: name => { this.className = [this.className, name].filter(Boolean).join(' '); }, contains: name => this.className.split(/\s+/).includes(name) };
    }
    get className() { return this.attrs.class || ''; }
    set className(value) { this.attrs.class = value; }
    get disabled() { return this.hasAttribute('disabled'); }
    set disabled(value) { if (value) this.setAttribute('disabled', ''); else this.removeAttributeNS(null, 'disabled'); }
    get attributes() { return Object.entries(this.attrs).map(([name, value]) => ({ name, localName: name, value, namespaceURI: null })); }
    setAttribute(name, value) { this.attrs[name] = String(value); }
    getAttribute(name) { return this.attrs[name] ?? null; }
    hasAttribute(name) { return name in this.attrs; }
    getAttributeNS(_ns, name) { return this.getAttribute(name); }
    setAttributeNS(_ns, name, value) { this.setAttribute(name, value); }
    hasAttributeNS(_ns, name) { return this.hasAttribute(name); }
    removeAttributeNS(_ns, name) { delete this.attrs[name]; }
    isEqualNode() { return false; } // persistent node identity is matched before equality
    matches(selector) {
      return selector.split(',').some(raw => {
        let s = raw.trim();
        const excluded = [...s.matchAll(/:not\(([^)]+)\)/g)].map(m => m[1]);
        s = s.replace(/:not\([^)]+\)/g, '');
        if (excluded.some(part => this.matches(part))) return false;
        if (s.startsWith('.')) return this.classList.contains(s.slice(1));
        if (s.startsWith('[')) {
          const [, name, value] = s.match(/^\[([^=\]]+)(?:="([^"]*)")?\]$/) || [];
          const actual = name?.startsWith('data-') ? this.dataset[name.slice(5).replace(/-([a-z])/g, (_m, c) => c.toUpperCase())] ?? this.getAttribute(name) : this.getAttribute(name);
          return actual != null && (value === undefined || actual === value);
        }
        return s === '*' || this.tagName.toLowerCase() === s;
      });
    }
    closest(selector) { for (let n = this; n?.nodeType === 1; n = n.parentNode) if (n.matches(selector)) return n; return null; }
    querySelectorAll(selector) { return this.children.flatMap(n => [...(n.matches(selector) ? [n] : []), ...n.querySelectorAll(selector)]); }
    querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
    addEventListener(type, fn, capture = false) { (this.listeners[type] ||= []).push({ fn, capture }); }
    removeEventListener(type, fn) { this.listeners[type] = (this.listeners[type] || []).filter(l => l.fn !== fn); }
    dispatch(type, init = {}) {
      const event = { type, target: this, currentTarget: this, defaultPrevented: false, key: '', keyCode: 0,
        preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...init };
      for (const { fn } of [...(this.listeners[type] || [])].sort((a, b) => Number(b.capture) - Number(a.capture))) fn.call(this, event);
      return event;
    }
    focus() {
      if (document.activeElement === this || !this.isConnected) return;
      document.activeElement?.dispatch?.('blur'); document.activeElement?.dispatch?.('focusout');
      document.activeElement = this; this.dispatch('focus');
    }
    setSelectionRange(start, end, direction = 'none') { Object.assign(this, { selectionStart: start, selectionEnd: end, selectionDirection: direction }); }
    // Keep the original draft tests' direct handler calls alongside events.
    oninput() { return this._on?.input?.(); }
    onfocus() { this.focus(); }
    onclick() { return this._on?.click?.({ target: this, currentTarget: this }); }
  }
  body = new Element('body'); document.activeElement = body;
  for (const target of [document, window]) Object.assign(target, {
    addEventListener: Element.prototype.addEventListener, removeEventListener: Element.prototype.removeEventListener,
  });
  Object.assign(document, { body, createElement: tag => new Element(tag), createTextNode: text => new Text(text) });
  const response = deferred(), calls = [], answered = [], requests = [], routes = [], focused = [], notices = [], events = [], refreshes = [], frames = [], copies = [];
  const timers = new Map(); let timerID = 0;
  let host = 'host';
  const api = { member: async (_run, _id, options) => options?.conditional ? { notModified: false, etag: '', data: null } : null, replyAgent: (...args) => {
    const reply = requests.length ? deferred() : response;
    calls.push(args); requests.push(reply); return reply.promise;
  } };
  const context = {
    Node, document, window, queueMicrotask, console, AbortController, CSS: { escape: String },
    navigator: { clipboard: { writeText: async text => { copies.push(text); } } },
    setTimeout: (fn, ms = 0) => { const id = ++timerID; timers.set(id, { fn, ms }); return id; },
    clearTimeout: id => timers.delete(id),
    requestAnimationFrame: fn => { frames.push(fn); }, count() {},
    createImeGuard: () => createImeGuard({ schedule: fn => frames.push(fn) }), bindImeGuard,
    FOCUSABLE, captureFocusTarget, findFocusTarget, askChoices, askLabels, sendQuestionReply, UNKNOWN_DELIVERY_MESSAGE,
    questionAnswered(...args) { answered.push(args); context.bus.emit('agents-changed'); },
    writesPaused: () => false, LINK_WAIT_MS: 1, newAttemptID: () => 'attempt', api,
    apiFor: id => { routes.push(id); return api; }, activeHostID: () => host, hostFocused: id => id === host,
    focusTerminal: id => focused.push(id), bus: { emit: (...args) => events.push(args) },
    app: { wsId: 'workspace', ws: {}, ui: {} }, refreshWs: (...args) => refreshes.push(args),
    toast: (...args) => notices.push(args), toastError: (...args) => notices.push(args),
    workspaceKey: (hostID, wsID) => `${hostID}\0${wsID}`, savePaneLeaf() {},
    startClock() {}, relatedRuns: () => new Set(), endedExtras: [], leadRecord: () => null,
    isLeader: () => false, teamHeaderExtras: [], agentCwd: () => '', effectiveCwd: () => '',
    uiStatus: a => a.state, stateLabel: a => a.state, cliLabel: () => '', icon: () => null,
    statusEl: () => null, statusText: () => '', planChip: () => null, continueChip: () => null, scheduledChip: () => null,
    continueBlock: () => null, saidParts, memberExtras: [], searchNote: () => null, currentStep: () => null, planOf: () => null,
    failLine: () => '', terminalAlive: () => false, sessionNotices: [], usageBlock: () => null,
    fallbackText: () => '', stuckBlock: () => null, wakeupOf: () => null, resumeRow: () => null,
    askRiskClass: () => '', timeTag: () => null, drawerExtras: [],
  };
  vm.runInNewContext(`${domSource}\nglobalThis.deferRender = (() => { ${pressSource}\nreturn deferRender; })();\n${saidSource}\n${memberSaidSource}\n${clipboardSource}\n${liveStatusSource}\n${paneSource}\n${teamSource}\n${memberSource}\n${source.slice(start, end)}\nglobalThis.Pane = SessionInfo;`, context);
  const p = Object.assign(Object.create(context.Pane.prototype), {
    body: context.h('div.agent-session-body'), el: context.h('div'), run: 'run', detail: null,
    selected: null, memberSeq: 0, seq: 0, disposed: false, updateHeader() {},
    // This DOM fixture exercises production methods without the constructor.
    // Keep its per-pane reading and conditional state for all adapter users.
    memberReadings: new Map(), readingLeaf: {}, newOut: context.h('button'),
    detailConditional: null, detailPatchSeq: 0, offReadingSave() {},
  });
  p.el.append(p.body); body.append(p.el);
  const view = () => {
    const row = p.body.querySelector('.ask-free');
    return { input: row?.querySelector('input'), button: row?.querySelector('button') };
  };
  const render = (questionID = 'q1', changes = {}) => {
    p.agent = { run: 'run', terminal: 'terminal', state: 'waiting', ask: { questionID, agent: 'agent', count: 1 }, ...changes };
    p.render();
    return view();
  };
  const edit = (view, text) => {
    view.input.value = text; view.input.selectionStart = view.input.selectionEnd = text.length;
    view.input.oninput(); view.input.onfocus();
  };
  return { p, response, calls, answered, requests, routes, focused, notices, events, refreshes, render, view, edit, document, context, copies,
    async documentEvent(type, target, init = {}) {
      const event = { type, target, button: 0, ...init };
      for (const { fn } of document.listeners[type] || []) {
        fn(event);
        await Promise.resolve(); // native event dispatch has a microtask checkpoint between listeners
      }
    },
    releasePress() {
      for (const [id, timer] of [...timers]) if (timer.ms === 0) { timers.delete(id); timer.fn(); }
    },
    setHost: id => { host = id; }, frame: () => { for (const fn of frames.splice(0)) fn(); } };
}

test('team reply clears an unchanged draft after success and sends once while pending', async () => {
  const f = fixture(), view = f.render();
  f.edit(view, 'answer A');
  const sending = view.button.onclick();
  await view.button.onclick();
  assert.equal(f.calls.length, 1); assert.equal(f.calls[0][1].text, 'answer A'); assert.equal(f.calls[0][1].questionID, 'q1');
  assert.equal(view.button.disabled, true); assert.equal(view.input.value, 'answer A');
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(view.input.value, ''); assert.equal(f.p.askDraft.value, ''); assert.equal(f.p.askDraft.focused, false);
  assert.equal(view.button.disabled, false); assert.deepEqual(f.focused, ['terminal']);
});

test('team reply preserves new text and caret entered during a successful send', async () => {
  const f = fixture(), view = f.render();
  f.edit(view, 'answer A'); const sending = view.button.onclick();
  f.edit(view, 'new draft B');
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(view.input.value, 'new draft B'); assert.equal(f.p.askDraft.value, 'new draft B');
  assert.equal(f.p.askDraft.focused, true); assert.equal(f.p.askDraft.start, 11); assert.equal(f.p.askDraft.end, 11);
  assert.deepEqual(f.focused, []);
});

test('team reply checks current input text even before its input event updates the draft', async () => {
  const f = fixture(), view = f.render();
  f.edit(view, 'answer A'); const sending = view.button.onclick();
  view.input.value = 'new draft B';
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(view.input.value, 'new draft B'); assert.equal(f.p.askDraft.value, 'answer A'); assert.deepEqual(f.focused, []);
});

for (const edited of [false, true]) test(`team reply follows the current render of the same question (${edited ? 'edited' : 'unchanged'})`, async () => {
  const f = fixture(), old = f.render();
  f.edit(old, 'answer A'); const sending = old.button.onclick(), current = f.render();
  if (edited) f.edit(current, 'new draft B');
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(current.input.value, edited ? 'new draft B' : '');
  assert.equal(f.p.askDraft.value, edited ? 'new draft B' : '');
  assert.equal(f.p.askDraft.focused, edited); assert.deepEqual(f.focused, edited ? [] : ['terminal']);
});

for (const change of ['question', 'draft']) test(`team reply cannot clear a replacement ${change}, even with identical text`, async () => {
  const f = fixture(), old = f.render();
  f.edit(old, 'answer A'); const previous = f.p.askDraft, sending = old.button.onclick();
  if (change === 'draft') f.p.askDraft = { ...previous };
  const current = f.render(change === 'question' ? 'q2' : 'q1'); f.edit(current, 'answer A');
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.notEqual(f.p.askDraft, previous); assert.equal(f.p.askDraft.value, 'answer A'); assert.equal(f.p.askDraft.focused, true);
  assert.equal(current.input.value, 'answer A'); assert.equal(previous.value, 'answer A'); assert.deepEqual(f.focused, []);
});

test('team reply leaves a detached pane draft intact without focusing its terminal', async () => {
  const f = fixture(), view = f.render();
  f.edit(view, 'answer A'); const sending = view.button.onclick();
  f.p.el.remove();
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(f.p.askDraft.value, 'answer A'); assert.equal(view.input.value, 'answer A'); assert.deepEqual(f.focused, []);
});

for (const edited of [false, true]) test(`team reply retains ${edited ? 'new' : 'original'} input after a failed send`, async () => {
  const f = fixture(), view = f.render();
  f.edit(view, 'answer A'); const sending = view.button.onclick();
  if (edited) f.edit(view, 'new draft B');
  f.response.reject(Error('fixture refusal')); await sending;
  assert.equal(view.input.value, edited ? 'new draft B' : 'answer A'); assert.equal(f.p.askDraft.value, view.input.value);
  assert.equal(view.button.disabled, false); assert.equal(f.notices.length, 1); assert.deepEqual(f.focused, []);
});

const settle = async () => { for (let n = 0; n < 6; n++) await Promise.resolve(); };
const enter = (input, init = {}) => input.dispatch('keydown', { key: 'Enter', keyCode: 13, ...init });
const saidView = f => ({
  node: f.p.body.querySelector('.dr-said'), text: f.p.body.querySelector('.dr-said-text'),
  toggle: f.p.body.querySelector('.dr-said-toggle'), copy: f.p.body.querySelector('.dr-said-copy'),
});
const activateButton = (button, key) => {
  assert.ok(button, 'the native button exists');
  assert.equal(button.tagName, 'BUTTON');
  button.focus();
  const init = { key, keyCode: key === 'Enter' ? 13 : 32 };
  button.dispatch('keydown', init); button.dispatch('keyup', init);
  button.dispatch('click'); // native buttons dispatch click for Enter/Space in the browser
};

test('the original 332-character reply expands and folds from the keyboard and copies in full', async () => {
  const f = fixture(), text = '说：' + '需要用户确认的长回复。'.repeat(30);
  assert.equal(text.length, 332, 'keep the original reproduction length');
  f.render('q1', { state: 'working', said: { text: text.slice(2), at: new Date().toISOString() } });
  let view = saidView(f);
  assert.equal(view.text.textContent, text);
  assert.ok(view.toggle, 'the 332-character reply has a keyboard expansion button');
  assert.equal(view.toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(view.toggle.getAttribute('aria-label'), '展开回复全文');
  assert.equal(view.copy, null, 'the folded row stays compact');
  assert.ok(view.node.querySelectorAll(FOCUSABLE).includes(view.toggle));
  activateButton(view.toggle, 'Enter'); view = saidView(f);
  assert.equal(view.toggle.getAttribute('aria-expanded'), 'true');
  assert.equal(view.toggle.getAttribute('aria-label'), '收起回复');
  assert.equal(view.text.textContent, text);
  assert.equal(view.text.getAttribute('tabindex'), '0');
  assert.equal(view.text.getAttribute('aria-label'), 'Agent 回复全文');
  assert.equal(f.document.activeElement, view.toggle, 'redraw keeps the expansion control focused');
  assert.ok(view.copy, 'the expanded reply has a keyboard copy button');
  assert.ok(view.node.querySelectorAll(FOCUSABLE).includes(view.copy));
  activateButton(view.copy, 'Enter'); await settle();
  assert.deepEqual(f.copies, [text]);
  assert.equal(f.notices.at(-1)[0], '已复制');
  activateButton(view.toggle, ' '); view = saidView(f);
  assert.equal(view.toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(view.copy, null);
});

test('ordinary feed refreshes preserve the open reply while a new reply starts folded', () => {
  const f = fixture(), text = '说：' + '需要用户确认的长回复。'.repeat(30), at = new Date().toISOString();
  const said = { text: text.slice(2), at };
  f.render('q1', { state: 'working', said });
  activateButton(saidView(f).toggle, 'Enter');
  for (let n = 0; n < 3; n++) {
    const previous = saidView(f); previous.text.focus();
    f.render('q1', { state: 'working', activity: `普通 feed 刷新 ${n}`, said: { ...said } });
    const current = saidView(f);
    assert.equal(current.toggle.getAttribute('aria-expanded'), 'true');
    assert.equal(current.text.textContent, text);
    assert.equal(current.copy.getAttribute('aria-label'), '复制回复全文');
    assert.equal(f.document.activeElement, current.text);
  }
  f.render('q1', { state: 'working', said: { text: said.text, at: new Date(Date.now() + 1000).toISOString() } });
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'false', 'a new timestamp is a new reply even with identical text');
  activateButton(saidView(f).toggle, 'Enter');
  const replacement = '说：' + '新回复内容。'.repeat(60);
  f.render('q1', { state: 'working', said: { text: replacement.slice(2), at: said.at } });
  const next = saidView(f);
  assert.equal(next.toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(next.text.textContent, replacement);
  assert.equal(next.copy, null);
  assert.doesNotMatch(next.node.textContent, /需要用户确认/);
});

test('a short working reply stays one compact text button and can expand at any available width', () => {
  const f = fixture();
  f.render('q1', { state: 'working', said: { text: '短回复', at: new Date().toISOString() } });
  const view = saidView(f);
  assert.equal(view.text.textContent, '说：短回复');
  assert.equal(view.text.tagName, 'BUTTON', 'a narrower pane never leaves truncated text without an action');
  assert.equal(view.toggle, view.text, 'the text itself is the expansion control');
  assert.equal(view.toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(view.copy, null);
  assert.equal(view.node.children.length, 2, 'only the text and age occupy the compact row');
  assert.equal(view.node.querySelectorAll(FOCUSABLE).length, 1);
  activateButton(view.toggle, 'Enter');
  assert.equal(saidView(f).text.textContent, '说：短回复');
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'true');
});

test('working member replies use the real shared renderer and keep independent expansion and focus', () => {
  const f = combinationFixture(), at = new Date().toISOString();
  const said = { text: '需要用户确认的长回复。'.repeat(30), at };
  f.render('q1', { state: 'working', said });
  f.p.detail = { id: 'lead', status: 'working', said, members: [
    { id: 'one', name: '成员一', status: 'active', said },
    { id: 'two', name: '成员二', status: 'active', said: { ...said } },
    { id: 'quiet', name: '无回复成员', status: 'active' },
  ], changes: [] };
  f.p.render();
  const memberReplies = () => f.p.body.querySelector('.agent-list').querySelectorAll('.dr-said');
  assert.equal(memberReplies().length, 2, 'an active member without said renders without error');
  activateButton(memberReplies()[0].querySelector('.dr-said-toggle'), 'Enter');
  assert.equal(memberReplies()[0].querySelector('.dr-said-toggle').getAttribute('aria-expanded'), 'true');
  assert.equal(memberReplies()[1].querySelector('.dr-said-toggle').getAttribute('aria-expanded'), 'false');
  activateButton(memberReplies()[1].querySelector('.dr-said-toggle'), ' ');
  f.p.render();
  assert.equal(memberReplies()[0].querySelector('.dr-said-toggle').getAttribute('aria-expanded'), 'true');
  assert.equal(memberReplies()[1].querySelector('.dr-said-toggle').getAttribute('aria-expanded'), 'true');
  assert.equal(f.document.activeElement, memberReplies()[1].querySelector('.dr-said-toggle'));
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'false', 'member expansion leaves the team reply folded');
  f.p.selected = 'one';
  f.p.member = { data: f.p.detail.members[0] };
  f.p.render();
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'true', 'the same member keeps its expanded reply in detail');
  assert.equal(saidView(f).text.textContent, '说：' + said.text);
});

test('real feed and detail reload retain the expanded reply, then replace it with a folded new reply', async () => {
  const f = installClock(combinationFixture()), said = { text: '需要用户确认的长回复。'.repeat(30), at: new Date().toISOString() };
  f.server.detail = { id: 'lead', status: 'working', said, members: [], changes: [] };
  f.render('q1', { state: 'working', said });
  await f.p.load(); await tick();
  activateButton(saidView(f).toggle, 'Enter'); saidView(f).text.focus();
  f.p.body.scrollTop = 91;
  for (let n = 0; n < 2; n++) {
    const reading = f.refresh('workspace', new Set(['run']));
    f.requests.findLast(r => r.type === 'agents').resolve([{ ...f.p.agent, activity: `feed ${n}`, said: { ...said } }]);
    await reading; f.advance(500); await tick();
    const current = saidView(f);
    assert.equal(current.toggle.getAttribute('aria-expanded'), 'true');
    assert.equal(current.text.textContent, '说：' + said.text);
    assert.equal(f.document.activeElement, current.text);
    assert.equal(f.p.body.scrollTop, 91);
  }
  const replacement = { text: '更新后的长回复。'.repeat(40), at: new Date(Date.now() + 1000).toISOString() };
  f.server.detail = { ...f.server.detail, said: replacement };
  const reading = f.refresh('workspace', new Set(['run']));
  f.requests.findLast(r => r.type === 'agents').resolve([{ ...f.p.agent, said: replacement }]);
  await reading; f.advance(500); await tick();
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(saidView(f).text.textContent, '说：' + replacement.text);
  assert.equal(saidView(f).copy, null);
});

for (const change of ['host', 'workspace', 'run']) test(`expanded replies do not follow a changed ${change} scope`, () => {
  const f = fixture(), said = { text: '需要用户确认的长回复。'.repeat(30), at: new Date().toISOString() };
  f.render('q1', { state: 'working', said });
  activateButton(saidView(f).toggle, 'Enter');
  if (change === 'host') f.setHost('host-two');
  if (change === 'workspace') f.context.app.wsId = 'workspace-two';
  if (change === 'run') f.p.run = 'run-two';
  f.render('q1', { state: 'working', said: { ...said } });
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(saidView(f).copy, null);
});

test('a multiline reply preserves whitespace and stays readable when clipboard access is refused', async () => {
  const f = fixture(), said = { text: '第一行\n  第二行😀', at: new Date().toISOString() };
  f.render('q1', { state: 'working', said });
  activateButton(saidView(f).toggle, ' ');
  assert.equal(saidView(f).text.textContent, '说：' + said.text);
  f.context.navigator.clipboard.writeText = async () => { throw new Error('NotAllowedError'); };
  assert.equal(await saidView(f).copy.onclick(), false);
  assert.deepEqual(f.notices.at(-1), ['复制失败：浏览器不允许访问剪贴板', 'err']);
  assert.equal(saidView(f).toggle.getAttribute('aria-expanded'), 'true');
});

test('background refresh keeps the live input, focus, selection direction and uncommitted Chinese text', () => {
  const f = fixture(), original = f.render();
  f.edit(original, '原草稿');
  let blurred = 0, focused = 0;
  original.input.addEventListener('blur', () => blurred++);
  original.input.addEventListener('focus', () => focused++);
  original.input.dispatch('compositionstart');
  original.input.value = '组合中的中文😀'; // the input event has not arrived yet
  original.input.setSelectionRange(1, 6, 'backward');
  f.p.body.scrollTop = 137;
  for (let n = 0; n < 12; n++) {
    const current = f.render('q1', { activity: n % 2 ? '后台状态更新' : '' });
    assert.equal(current.input === original.input, true, 'the mounted field instance survives');
    assert.equal(f.document.activeElement, original.input);
    assert.equal(current.input.value, '组合中的中文😀');
    assert.deepEqual([current.input.selectionStart, current.input.selectionEnd, current.input.selectionDirection], [1, 6, 'backward']);
    assert.equal(f.p.askReply.ime.composing, true);
    assert.equal(f.p.body.scrollTop, 137);
  }
  assert.equal(blurred, 0); assert.equal(focused, 0);
  assert.equal(f.p.askDraft.value, '原草稿', 'render never overwrites the live value from an older saved draft');
  assert.equal(f.calls.length, 0);
});

for (const marked of [
  { key: 'Enter', keyCode: 13, isComposing: true },
  { key: 'Enter', keyCode: 229 },
  { key: 'Process', keyCode: 229 },
  { key: 'Enter', keyCode: 13 }, // composition state also guards unmarked events
]) test(`team reply keeps IME ownership across refresh (${marked.key}/${marked.keyCode}/${!!marked.isComposing})`, async () => {
  const f = fixture(), original = f.render();
  f.edit(original, '中文候选'); original.input.dispatch('compositionstart');
  const confirming = enter(original.input, marked);
  assert.equal(confirming.defaultPrevented, false, 'native IME keeps the confirmation');
  f.render('q1', { activity: '刷新组合中的问题' });
  original.input.dispatch('compositionend'); original.input.dispatch('keyup', { key: 'Enter', keyCode: 13 });
  f.render();
  const redispatch = enter(original.input);
  assert.equal(redispatch.defaultPrevented, true); assert.equal(f.calls.length, 0);
  f.frame();
  assert.equal(enter(original.input).defaultPrevented, true); assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0][1].text, '中文候选');
  f.response.resolve({ status: 'sent', id: 'q1' }); await settle();
  assert.equal(original.input.value, ''); assert.equal(original.button.disabled, false);
});

test('normal Enter sends, Shift+Enter and whitespace do not send, and a blur releases the IME carry', async () => {
  const f = fixture(), view = f.render();
  f.edit(view, '   '); enter(view.input); assert.equal(f.calls.length, 0);
  f.edit(view, '正常回答');
  assert.equal(enter(view.input, { shiftKey: true }).defaultPrevented, false); assert.equal(f.calls.length, 0);
  view.input.dispatch('compositionstart'); enter(view.input, { isComposing: true }); view.input.dispatch('compositionend');
  f.document.body.focus(); view.input.focus();
  enter(view.input); assert.equal(f.calls.length, 1);
  f.response.resolve({ status: 'sent', id: 'q1' }); await settle();
  assert.equal(view.input.value, '');
});

test('pending belongs to the pane question and survives render or a changed button property', async () => {
  const f = fixture(), original = f.render(); f.edit(original, '回答一次');
  const sending = original.button.onclick();
  original.button.disabled = false;
  const repeated = original.button.onclick();
  assert.equal(f.calls.length, 1, 'state blocks reentry independently of disabled'); await repeated;
  const current = f.render('q1', { activity: '发送期间刷新' });
  assert.equal(current.input, original.input); assert.equal(current.button, original.button);
  assert.equal(current.button.disabled, true); assert.equal(f.p.askReply.pending, true);
  await current.button.onclick(); enter(current.input); assert.equal(f.calls.length, 1);
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(f.p.askReply.pending, false); assert.equal(current.button.disabled, false);
});

for (const status of [400, 409, 500]) test(`failed reply ${status} unlocks retry after refresh and keeps newer input`, async () => {
  const f = fixture(), view = f.render(); f.edit(view, '原回答');
  const sending = view.button.onclick(), current = f.render(); f.edit(current, '失败期间的新草稿😀');
  current.input.setSelectionRange(2, 5, 'backward'); current.input.dispatch('select');
  f.response.reject(Object.assign(Error('fixture refusal'), { status })); await sending;
  assert.equal(current.button.disabled, false); assert.equal(f.p.askReply.pending, false);
  assert.equal(current.input.value, '失败期间的新草稿😀'); assert.equal(f.p.askDraft.value, current.input.value);
  assert.deepEqual([current.input.selectionStart, current.input.selectionEnd, current.input.selectionDirection], [2, 5, 'backward']);
  assert.equal(f.notices.length, 1); assert.equal(f.refreshes.length, status === 409 ? 1 : 0);
  const retry = current.button.onclick(); assert.equal(f.calls.length, 2); assert.equal(f.calls[1][1].text, '失败期间的新草稿😀');
  f.requests[1].resolve({ status: 'sent', id: 'q1' }); await retry;
  assert.equal(current.input.value, ''); assert.equal(current.button.disabled, false);
});

for (const change of ['question', 'host', 'workspace', 'run', 'terminal', 'agent']) test(`a replacement ${change} isolates draft and concurrent reply state`, async () => {
  const f = fixture(), old = f.render(); f.edit(old, '相同草稿');
  const previous = f.p.askDraft, previousReply = f.p.askReply, sending = old.button.onclick();
  const changes = {};
  if (change === 'host') f.setHost('host-two');
  if (change === 'workspace') f.context.app.wsId = 'workspace-two';
  if (change === 'run') changes.run = 'run-two';
  if (change === 'terminal') changes.terminal = 'terminal-two';
  if (change === 'agent') changes.ask = { questionID: 'q1', agent: 'agent-two', count: 1 };
  const current = f.render(change === 'question' ? 'q2' : 'q1', changes);
  assert.notEqual(current.input, old.input); assert.notEqual(f.p.askDraft, previous);
  assert.equal(current.input.value, ''); assert.equal(previousReply.pending, false);
  assert.equal(previousReply.ime.composing, false); assert.equal((old.input.listeners.compositionstart || []).length, 0);
  f.edit(current, '相同草稿');
  const nextSending = current.button.onclick(); assert.equal(f.calls.length, 2);
  assert.deepEqual(f.routes, ['host', change === 'host' ? 'host-two' : 'host']);
  await old.button.onclick(); assert.equal(f.calls.length, 2, 'a detached old handler cannot send');
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(current.input.value, '相同草稿'); assert.equal(f.p.askDraft.value, '相同草稿');
  assert.equal(current.button.disabled, true); assert.equal(f.p.askReply.pending, true); assert.deepEqual(f.focused, []);
  f.requests[1].resolve({ status: 'sent', id: change === 'question' ? 'q2' : 'q1' }); await nextSending;
  assert.equal(current.input.value, ''); assert.equal(current.button.disabled, false);
  assert.deepEqual(f.focused, [changes.terminal || 'terminal']);
});

for (const move of ['question', 'host', 'workspace']) test(`a reply arriving after a ${move} change cannot affect the next view before render`, async () => {
  const f = fixture(), view = f.render(); f.edit(view, '未变的旧草稿');
  const sending = view.button.onclick();
  if (move === 'host') f.setHost('host-two');
  if (move === 'workspace') f.context.app.wsId = 'workspace-two';
  if (move === 'question') f.p.agent = { ...f.p.agent, ask: { questionID: 'q2' } };
  await view.button.onclick(); assert.equal(f.calls.length, 1);
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(view.input.value, '未变的旧草稿'); assert.deepEqual(f.focused, []);
  assert.equal(view.button.disabled, false);
});

for (const outcome of ['success', 'failure']) test(`dispose releases input state and ignores a late ${outcome}`, async () => {
  const f = fixture(), view = f.render(); f.edit(view, '退出前的草稿');
  view.input.dispatch('compositionstart');
  const reply = f.p.askReply, sending = view.button.onclick();
  f.p.dispose();
  assert.equal(f.p.askReply, null); assert.equal(f.p.askDraft, null); assert.equal(reply.pending, false);
  assert.equal(reply.ime.composing, false); assert.equal((view.input.listeners.compositionstart || []).length, 0);
  if (outcome === 'success') f.response.resolve({ status: 'sent', id: 'q1' }); else f.response.reject(Error('late fixture refusal'));
  await sending;
  assert.deepEqual(f.focused, []); assert.deepEqual(f.notices, []); assert.equal(view.button.disabled, false);
});

for (const removal of ['answered', 'browser', 'terminal-only', 'missing']) test(`removing the reply for ${removal} drops the pane question state`, async () => {
  const f = fixture(), view = f.render(); f.edit(view, '草稿');
  const sending = view.button.onclick(), reply = f.p.askReply;
  if (removal === 'answered') f.p.agent.state = 'working';
  if (removal === 'browser') f.p.agent.ask = { kind: 'browser', tab: 'tab' };
  if (removal === 'terminal-only') f.p.agent.ask.terminalOnly = '请到终端批准';
  if (removal === 'missing') f.p.agent = null;
  f.p.render();
  assert.equal(f.p.askReply, null); assert.equal(f.p.askDraft, null); assert.equal(reply.pending, false);
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.deepEqual(f.focused, []);
  f.p.selected = null;
  const back = f.render(); assert.equal(back.input.value, ''); assert.equal(back.button.disabled, false);
});

for (const first of ['free', 'option']) test(`option and free-form answers share the question pending lock (${first} first)`, async () => {
  const f = fixture();
  const options = { ask: { questionID: 'q1', agent: 'agent', count: 1, options: ['允许', '拒绝'] } };
  const view = f.render('q1', options); f.edit(view, '自定义回答');
  const option = () => f.p.body.querySelector('.ask-opt');
  const sending = first === 'free' ? view.button.onclick() : option().onclick();
  f.render('q1', options);
  await option().onclick(); await view.button.onclick(); assert.equal(f.calls.length, 1);
  f.response.reject(Error('retryable fixture refusal')); await sending;
  const retry = option().onclick(); assert.equal(f.calls.length, 2);
  f.requests[1].resolve({ status: 'sent', id: 'q1' }); await retry;
  assert.equal(f.p.askReply.pending, false); assert.equal(view.input.value, '自定义回答');
});

test('Unicode text reaches the existing reply boundary intact and an oversized refusal keeps the draft', async () => {
  const f = fixture(), view = f.render();
  const text = '中'.repeat(21844) + '😀'; assert.equal(Buffer.byteLength(text), 64 << 10);
  f.edit(view, text); const sending = view.button.onclick(); assert.equal(f.calls[0][1].text, text);
  const larger = text + '中'; f.edit(view, larger);
  f.response.reject(Object.assign(Error('existing reply size refusal'), { status: 400 })); await sending;
  assert.equal(view.input.value, larger); assert.equal(f.p.askDraft.value, larger); assert.equal(view.button.disabled, false);
});

test('an old reply finishing after the new reply cannot clear a later draft or refocus', async () => {
  const f = fixture(), old = f.render(); f.edit(old, '旧回答'); const first = old.button.onclick();
  const next = f.render('q2'); f.edit(next, '新回答'); const second = next.button.onclick();
  f.requests[1].resolve({ status: 'sent', id: 'q2' }); await second;
  f.edit(next, '第二题后续草稿');
  f.response.resolve({ status: 'sent', id: 'q1' }); await first;
  assert.equal(next.input.value, '第二题后续草稿'); assert.equal(f.p.askDraft.value, '第二题后续草稿');
  assert.deepEqual(f.focused, ['terminal']); assert.equal(next.button.disabled, false);
});

for (const change of ['question', 'host', 'workspace']) test(`a stale error after ${change} leaves the next question's feedback alone`, async () => {
  const f = fixture(), old = f.render(); f.edit(old, '旧问题回答'); const sending = old.button.onclick();
  if (change === 'host') f.setHost('host-two');
  if (change === 'workspace') f.context.app.wsId = 'workspace-two';
  const next = f.render(change === 'question' ? 'q2' : 'q1'); f.edit(next, '新问题草稿');
  f.response.reject(Object.assign(Error('stale refusal'), { status: 409 })); await sending;
  assert.deepEqual(f.notices, []); assert.deepEqual(f.refreshes, []); assert.deepEqual(f.events, []);
  assert.equal(next.input.value, '新问题草稿'); assert.equal(next.button.disabled, false);
});

test('only the current multi-question reply requests the next question refresh', async () => {
  const f = fixture(), view = f.render('q1', { ask: { questionID: 'q1', count: 2 } });
  f.edit(view, '第一题回答'); const sending = view.button.onclick();
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.deepEqual(f.events, [['agents-changed']]);
  const next = f.render('q2', { ask: { questionID: 'q2', count: 2 } }); f.edit(next, '第二题回答'); const older = next.button.onclick();
  f.render('q3'); f.requests[1].resolve({ status: 'sent', id: 'q2' }); await older;
  assert.deepEqual(f.events, [['agents-changed']]);
});

test('question turnover keeps one pane draft and releases all preceding IME listeners', () => {
  const f = fixture();
  let previous;
  for (let n = 0; n < 30; n++) {
    const view = f.render(`question-${n}`); assert.equal(view.input.value, '');
    if (previous) assert.equal((previous.input.listeners.compositionstart || []).length, 0);
    f.edit(view, `草稿-${n}`); previous = view;
    assert.equal(f.p.body.querySelectorAll('.ask-reply').length, 1);
  }
  const firstAgain = f.render('question-0'); assert.equal(firstAgain.input.value, '');
});

test('an old option handler cannot answer or lock a replacement question', async () => {
  const f = fixture();
  f.render('q1', { ask: { questionID: 'q1', options: ['允许'] } });
  const oldOption = f.p.body.querySelector('.ask-opt');
  const next = f.render('q2'); await oldOption.onclick();
  assert.equal(f.calls.length, 0); assert.equal(next.button.disabled, false); assert.equal(f.p.askReply.pending, false);
});

test('click microtask redraw followed by morph release keeps newly rendered notices outside the question', async () => {
  const f = fixture(), original = f.render();
  await f.documentEvent('pointerdown', original.button);
  f.context.sessionNotices.push(() => f.context.h('div.reply-test-notice', '新到的提示'));
  f.p.loading = true;
  f.render('q1', { ask: { questionID: 'q1', agent: 'agent', text: '最新问题文本' } });
  assert.equal(f.p.body.querySelector('.reply-test-notice'), null, 'press.js defers the redraw until click');
  await f.documentEvent('click', original.button);
  original.button.dispatch('click');
  assert.equal(f.p.body.querySelector('.reply-test-notice')?.textContent, '新到的提示', 'the click microtask paints the new notice');
  f.releasePress(); // util.js releases its separate morph hold in a later task
  assert.equal(f.p.body.querySelector('.reply-test-notice')?.textContent, '新到的提示', 'question hold replay cannot revert the pane body');
  assert.equal(f.p.body.querySelector('.dr-now')?.textContent, '正在读取会话信息…');
  assert.equal(f.p.body.querySelector('.q')?.textContent, '最新问题文本');
  assert.equal(f.view().input === original.input, true);
  assert.equal(f.p.body._morph, undefined, 'the pane body is never registered for morph replay');
});

test('member round trips keep the same question draft, input node and selection', async () => {
  const f = fixture(), original = f.render(); f.edit(original, '成员往返期间的中文草稿😀');
  original.input.setSelectionRange(2, 6, 'backward'); original.input.dispatch('select');
  const draft = f.p.askDraft;
  for (let n = 0; n < 3; n++) {
    f.p.openMember('member'); await settle();
    assert.equal(f.p.selected, 'member'); assert.equal(original.input.isConnected, false);
    assert.equal(f.p.askDraft === draft, true, 'member navigation keeps the question draft');
    f.p.back();
    const current = f.view();
    assert.equal(current.input === original.input, true); assert.equal(current.input.value, '成员往返期间的中文草稿😀');
    assert.deepEqual([current.input.selectionStart, current.input.selectionEnd, current.input.selectionDirection], [2, 6, 'backward']);
    assert.equal(current.button.disabled, false);
  }
  assert.equal(f.calls.length, 0);
});

for (const first of ['free', 'option']) test(`member round trips preserve the question send lock (${first} first)`, async () => {
  const f = fixture(), view = f.render('q1', { ask: { questionID: 'q1', agent: 'agent', options: ['允许'] } });
  f.edit(view, '原回答');
  const sending = first === 'free' ? view.button.onclick() : f.p.body.querySelector('.ask-opt').onclick();
  f.p.openMember('member'); await settle(); f.p.back();
  const current = f.view(); f.edit(current, '新草稿');
  const again = current.button.onclick(), option = f.p.body.querySelector('.ask-opt').onclick();
  assert.equal(f.calls.length, 1, 'the same question remains locked until the original request settles');
  assert.equal(current.button.disabled, true);
  await again; await option;
  f.response.reject(Error('retryable refusal')); await sending;
  assert.equal(current.button.disabled, false); assert.equal(current.input.value, '新草稿');
  const retry = current.button.onclick(); assert.equal(f.calls.length, 2);
  f.requests[1].resolve({ status: 'sent', id: 'q1' }); await retry;
  assert.equal(current.input.value, '');
});

for (const outcome of ['success', 'failure']) for (const edited of [false, true]) test(`a ${outcome} during member view preserves the correct ${edited ? 'new' : 'sent'} draft`, async () => {
  const f = fixture(), view = f.render(); f.edit(view, '已发送的草稿');
  const sending = view.button.onclick();
  if (edited) f.edit(view, '发送期间的新草稿');
  f.p.openMember('member'); await settle();
  if (outcome === 'success') f.response.resolve({ status: 'sent', id: 'q1' }); else f.response.reject(Error('member-view refusal'));
  await sending;
  assert.equal(f.p.askReply?.pending, false); assert.deepEqual(f.focused, [], 'the reply does not navigate away from the member view');
  f.p.back();
  const current = f.view(), expected = edited ? '发送期间的新草稿' : outcome === 'success' ? '' : '已发送的草稿';
  assert.equal(current.input.value, expected); assert.equal(f.p.askDraft.value, expected); assert.equal(current.button.disabled, false);
});

test('an option reply finishing in member view unlocks without refocusing or clearing the free draft', async () => {
  const f = fixture(), view = f.render('q1', { ask: { questionID: 'q1', agent: 'agent', options: ['允许'] } });
  f.edit(view, '未发送的自由回复草稿'); const sending = f.p.body.querySelector('.ask-opt').onclick();
  f.p.openMember('member'); await settle();
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.equal(f.p.askReply.pending, false); assert.deepEqual(f.focused, []);
  f.p.back(); assert.equal(f.view().input.value, '未发送的自由回复草稿'); assert.equal(f.view().button.disabled, false);
});

for (const change of ['question', 'host', 'workspace', 'answered', 'dispose']) test(`${change} still cancels the hidden member-view question`, async () => {
  const f = fixture(), view = f.render(); f.edit(view, '旧问题草稿'); const sending = view.button.onclick();
  f.p.openMember('member'); await settle();
  if (change === 'question') f.p.agent.ask.questionID = 'q2';
  if (change === 'host') f.setHost('host-two');
  if (change === 'workspace') f.context.app.wsId = 'workspace-two';
  if (change === 'answered') f.p.agent.state = 'working';
  if (change === 'dispose') f.p.dispose(); else f.p.render();
  assert.equal(f.p.askReply, null); assert.equal(f.p.askDraft, null);
  f.response.resolve({ status: 'sent', id: 'q1' }); await sending;
  assert.deepEqual(f.focused, []);
  if (change !== 'dispose') { f.p.back(); assert.equal(f.view().input?.value ?? '', ''); }
});


for (const change of ['disposed', 'host', 'workspace', 'run', 'terminal', 'question', 'agent', 'options', 'text', 'followUp', 'terminalOnly', 'metadata']) {
  test('drawer rechecks the live question after link recovery: ' + change, async () => {
    const f = fixture(), sent = [], link = deferred();
    const ask = { questionID: 'q1', agent: 'agent', kind: 'question', text: '继续吗？', options: ['继续', '等待'], async: true };
    const view = f.render('q1', { ask });
    f.edit(view, '保留回答');
    f.context.api.replyAgent = async (run, body, opts) => {
      await link.promise;
      opts.onDispatch?.();
      sent.push(body);
      return { status: 'sent', id: body.questionID };
    };
    const pending = view.button.onclick();
    if (change === 'disposed') f.p.dispose();
    if (change === 'host') f.setHost('other-host');
    if (change === 'workspace') f.context.app.wsId = 'other-ws';
    if (change === 'run' || change === 'terminal') f.p.agent[change] = 'other';
    // Mutate the existing card: an object reference is not a snapshot.
    if (change === 'options') ask.options.reverse();
    if (change === 'text') ask.text = '删除吗？';
    if (change === 'question') ask.questionID = 'q2';
    if (change === 'agent') ask.agent = 'other-agent';
    if (change === 'followUp') ask.followUp = true;
    if (change === 'terminalOnly') ask.terminalOnly = '需要在终端操作';
    if (change === 'metadata') Object.assign(ask, { unread: false, changedSince: 7 });
    link.resolve();
    await pending;
    const accepted = change === 'metadata';
    assert.equal(sent.length, accepted ? 1 : 0);
    assert.equal(view.input.value, accepted ? '' : '保留回答');
    assert.deepEqual(f.answered, accepted ? [['run', { status: 'sent', id: 'q1' }, 'host']] : []);
    if (accepted) assert.equal(sent[0].text, '保留回答');
    else assert.deepEqual(f.focused, []);
  });
}

for (const result of ['null', 'wrong-question', 'missing-status', 'invalid-review', 'lost', 'partial-409', 'refused-409']) {
  test('drawer distinguishes a refused answer from an unknown one: ' + result, async () => {
    const f = fixture();
    const ask = { questionID: 'q1', options: ['继续', '等待'] };
    const view = f.render('q1', { ask });
    f.edit(view, '原回答');
    const pending = view.button.onclick();
    f.calls[0][2].onDispatch?.();
    if (result === 'lost') f.response.reject(Error('connection dropped after write'));
    else if (result.endsWith('409')) f.response.reject(Object.assign(Error('stale'), { status: 409, notSent: result === 'refused-409' }));
    else f.response.resolve({
      'null': null, 'wrong-question': { status: 'sent', id: 'q2' }, 'missing-status': { id: 'q1' },
      'invalid-review': { status: 'sent', id: 'q1', submittedID: ['review'] },
    }[result]);
    await pending;
    assert.equal(view.input.value, '原回答');
    assert.deepEqual(f.answered, []);
    assert.deepEqual(f.focused, []);
    const refused = result === 'refused-409';
    assert.match(f.notices.at(-1)[0], refused ? /没有发送/ : /接收结果未知/);
    f.render('q1', { ask: { ...ask, unread: false } });
    assert.equal(view.button.disabled, !refused);
    const option = f.p.body.querySelector('.ask-opt');
    assert.equal(!!option.disabled, !refused);
    const retry = option.onclick();
    assert.equal(f.calls.length, refused ? 2 : 1, 'an unknown write is never staged for retry');
    f.requests[1]?.resolve({ status: 'sent', id: 'q1' });
    await retry;
    const next = f.render('q2');
    assert.equal(next.button.disabled, false);
  });
}

test('the drawer acknowledges the question and the submitted Claude review from one receipt', async () => {
  const f = fixture(), view = f.render('q1', { ask: { questionID: 'q1', count: 2, index: 1 } });
  f.edit(view, '确认');
  const pending = view.button.onclick();
  f.response.resolve({ status: 'sent', id: 'q1', submittedID: 'review' });
  await pending;
  assert.deepEqual(f.answered, [['run', { status: 'sent', id: 'q1', submittedID: 'review' }, 'host']]);
  assert.deepEqual(f.events, [['agents-changed']]);
  assert.deepEqual(f.focused, []);
});

for (const order of ['receipt-first', 'review-first', 'render-deferred']) test('a confirmed multi-step drawer reply cannot be sent again: ' + order, async () => {
  const f = fixture();
  const ask = { questionID: 'q1', agent: 'agent', count: 2, index: 1, options: ['继续'] };
  const view = f.render('q1', { ask });
  const result = { status: 'sent', id: 'q1', submittedID: 'review' };
  f.edit(view, '确认');
  const sending = view.button.onclick();
  const review = { ...ask, questionID: 'review', options: ['提交答案'] };
  if (order === 'review-first') f.render('review', { ask: review });
  if (order === 'render-deferred') f.p.agent = { ...f.p.agent, ask: review };
  f.response.resolve(result);
  await sending;
  assert.deepEqual(f.answered, [['run', result, 'host']]);
  if (order === 'receipt-first') assert.equal(f.render('q1', { ask }).button.disabled, true);
  const current = f.render('review', { ask: review });
  assert.equal(current.button.disabled, true);
  assert.match(f.p.body.textContent, /已回答/);
  const option = f.p.body.querySelector('.ask-opt');
  assert.equal(option.disabled, true);
  await option.onclick();
  assert.equal(f.calls.length, 1);
  assert.equal(f.render('q3').button.disabled, false);
  assert.deepEqual(f.focused, []);
});

for (const ask of [
  { questionID: 'q', options: ['方案 A', '方案 B'], preview: true },
  { questionID: 'q#2', count: 2, index: 1, options: ['提交答案'] },
]) test('the drawer only accepts a visible option on ' + ask.questionID, async () => {
  const f = fixture(), form = f.render(ask.questionID, { ask });
  assert.equal(f.p.body.querySelector('.ask-free').hasAttribute('hidden'), true);
  f.edit(form, '不支持自定义回答');
  const ignored = form.button.onclick();
  assert.equal(f.calls.length, 0);
  await ignored;
  const select = f.p.body.querySelector('.ask-opt').onclick();
  assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0][1].text, ask.options[0]);
  f.response.resolve({ status: 'sent', id: ask.questionID });
  await select;
});
