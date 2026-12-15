import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}.js`, import.meta.url), 'utf8');
const between = (source, start, end) => {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from); return source.slice(from, to);
};
const util = read('util'), chatSource = read('agent-chat');
const domSource = between(util, 'export function h(', '// put(').replace('export function', 'function')
  + between(util, 'function listen(', '\nconst OPAQUE');
const chatMethods = between(chatSource, '  sessionContext()', '  resetSessionActions()')
  + between(chatSource, '  holdControlFocus(', '  cancelRead()')
  + between(chatSource, '  canRender()', '  schedulePoll()');
const navigationSource = read('agent-chat-navigation').replace(/^import .*;\n/gm, '').replace('export class', 'class');
const flush = () => new Promise(setImmediate);
const page = (identity, items = [], start = 0, end = 100, newer = false) => ({ identity, items, start, end, newer });
const message = (id, offset = 0) => ({ id, offset, text: id, role: 'user', type: 'message' });

// Real navigation constructor, DOM builder/listeners, IME and Chat scope/focus
// helpers. Only transport, timers and unrelated transcript rendering are fake.
function fixture(t) {
  const dom = createDOM(), timers = new Map(), calls = [], locations = [], pending = [];
  const focused = { host: 'host', ws: 'workspace' }; let timerID = 0, pollCalls = 0;
  dom.Node.prototype.select = function() { this.setSelectionRange(0, this.value.length); };
  dom.Node.prototype.getClientRects = function() { return this.offsetParent ? [this.getBoundingClientRect()] : []; };
  const scope = { ...dom, ChatWindow, createImeGuard, bindImeGuard, AbortController,
    activeHostID: () => focused.host, visiblePane: () => focused.ws === 'workspace',
    setTimeout: fn => { const id = ++timerID; timers.set(id, fn); return id; }, clearTimeout: id => timers.delete(id),
  };
  vm.runInNewContext(`${domSource}\n${navigationSource}\nclass Chat {${chatMethods}}\nglobalThis.classes = { Chat, ChatNavigation };`, scope);
  scope.icon = () => dom.document.createElement('i');
  const chat = new scope.classes.Chat();
  Object.assign(chat, { p: { id: 'pane', hostID: 'host', ws: 'workspace' }, identity: { engine: 'claude', session: 'native-one' },
    active: true, visible: true, agentLabel: 'Claude', el: dom.document.createElement('section'),
    input: dom.document.createElement('textarea'), list: dom.document.createElement('div'),
    locateMessage: async (...args) => { locations.push(args); }, poll: () => { pollCalls++; },
  });
  chat.identityKey = JSON.stringify(chat.identity); chat.input.value = 'unsent composer draft'; chat.input.setSelectionRange(2, 7);
  chat.el.append(chat.input, chat.list); dom.document.body.append(chat.el); chat.focus = () => chat.input.focus();
  chat.api = { terminalChatNavigation: (terminal, q, signal) => {
    const request = { terminal, q: { ...q }, signal }; calls.push(request);
    request.promise = new Promise((resolve, reject) => Object.assign(request, { resolve, reject }));
    pending.push(request); return request.promise;
  } };
  const n = chat.navigation = new scope.classes.ChatNavigation(chat); chat.el.append(n.el);
  n.actions.hidden = false; dom.document.body.append(n.actions);
  n.updateReady(true);
  chat.invalidateSession = () => { chat.identity = null; n.reset(); };
  const retry = () => {
    const button = [...n.panel.querySelectorAll('button')].find(b => b.textContent === '重试' && b.offsetParent !== null);
    assert.ok(button, 'NAV_RETRY_ACTION_MISSING: current failed read needs a visible retry button');
    assert.equal(button.type, 'button'); assert.equal(button.disabled, false); return button;
  };
  const fail = async (index = calls.length - 1, error = Error('offline navigation')) => { calls[index].reject(error); await flush(); };
  const succeed = async (index = calls.length - 1, result = page(chat.identity, [message('result')])) => { calls[index].resolve(result); await flush(); };
  const openFailure = async (mode = 'search') => { n.query.value = '  needle  '; n.open(mode); await fail(); return retry(); };
  t.after(async () => {
    n.dispose(); for (const request of pending) request.resolve(page(chat.identity)); await flush();
    assert.equal(timers.size, 0); chat.el.remove();
  });
  return { ...dom, n, chat, calls, locations, focused, timers, retry, fail, succeed, openFailure, pollCalls: () => pollCalls,
    runTimer: () => { assert.equal(timers.size, 1); const [id, fn] = [...timers][0]; timers.delete(id); fn(); } };
}

test('session search shows my recent questions on open and after clearing a search', async t => {
  const f = fixture(t), { chat, n, calls, document } = f;
  chat.sessionMode = true;
  chat.input.focus();
  n.open();
  assert.deepEqual(calls[0].q, { session: 'native-one', role: 'user' });
  assert.equal(document.activeElement, n.query);
  n.query.value = ' startup ';
  f.dispatch(n.query, 'input');
  assert.ok(calls[0].signal.aborted);
  f.runTimer();
  assert.deepEqual(calls[1].q, { session: 'native-one', q: 'startup' });
  await f.succeed(1, page(chat.identity, [message('startup')]));
  await f.succeed(0, page(chat.identity, [message('old')]));
  assert.equal(n.rows.children[0].dataset.id, 'startup');
  n.query.value = '';
  f.dispatch(n.query, 'input');
  f.runTimer();
  assert.deepEqual(calls[2].q, calls[0].q);
  await f.succeed(2);
  assert.match(n.status.textContent, /提问目录/);
  n.close(true);
  assert.equal(document.activeElement, chat.input);
  assert.equal(chat.input.value, 'unsent composer draft');
});

test('first search failure has a visible retry; click succeeds with exact parameters and preserved input', async t => {
  const f = fixture(t), button = await f.openFailure(), { n, chat, calls } = f;
  assert.match(n.status.textContent, /offline navigation/); assert.equal(n.prev.disabled, true); assert.equal(n.next.disabled, true);
  assert.equal(n.status.getAttribute('role'), 'status'); n.query.setSelectionRange(3, 6); button.focus(); button.click();
  assert.equal(calls.length, 2); assert.deepEqual(calls[1].q, { session: 'native-one', q: 'needle' });
  assert.equal(calls[1].terminal, 'pane'); assert.equal(n.loading, true); assert.equal(n.prev.disabled, true);
  button.click(); assert.equal(calls.length, 2, 'an old button cannot duplicate the in-flight read');
  await f.succeed();
  assert.equal(n.panel.hidden, false); assert.equal(n.loading, false); assert.equal(n.query.value, '  needle  ');
  assert.deepEqual([n.query.selectionStart, n.query.selectionEnd], [3, 6]); assert.equal(f.document.activeElement, n.query);
  assert.equal(chat.identity.session, 'native-one'); assert.equal(chat.input.value, 'unsent composer draft');
  assert.deepEqual([chat.input.selectionStart, chat.input.selectionEnd], [2, 7]); assert.equal(f.locations.length, 0);
  assert.equal(n.rows.children[0].dataset.id, 'result'); assert.doesNotMatch(n.status.textContent, /offline/);
  assert.equal(n.panel.querySelectorAll('button').filter(b => b.textContent === '重试' && b.offsetParent !== null).length, 0);
});

test('question-directory retry retains its role filter and hidden search text', async t => {
  const f = fixture(t), button = await f.openFailure('questions'); button.focus(); button.click();
  assert.deepEqual(f.calls[1].q, { session: 'native-one', role: 'user' }); await f.succeed();
  assert.equal(f.n.mode, 'questions'); assert.equal(f.n.query.value, '  needle  '); assert.equal(f.n.query.hidden, true);
  assert.equal(f.document.activeElement, f.n.outlineBtn); assert.equal(f.locations.length, 0);
});

for (const dir of ['before', 'after']) test(`${dir} retry keeps its cursor and current reading selection`, async t => {
  const f = fixture(t), { n, chat, calls } = f;
  n.query.value = 'needle'; n.open('search');
  await f.succeed(0, page(chat.identity, [message('selected', 100)], 100, 200, true));
  n.rows.children[0].click(); await flush(); const selected = n.selected;
  (dir === 'before' ? n.older : n.newer).click(); await f.fail();
  const expected = { session: 'native-one', q: 'needle', [dir === 'before' ? 'before' : 'after']: dir === 'before' ? 100 : 200 };
  f.retry().click(); assert.deepEqual(calls[2].q, expected);
  await f.succeed(2, page(chat.identity, [message('different page', dir === 'before' ? 0 : 200)]));
  assert.equal(n.selected, selected); assert.equal(f.locations.length, 1, 'retry reads navigation only, without another transcript locate');
  assert.equal(n.query.value, 'needle'); assert.equal(chat.input.value, 'unsent composer draft');
});

test('repeated failure exposes the current retry and retires the previous button', async t => {
  const f = fixture(t), first = await f.openFailure(); first.focus(); first.click(); await f.fail(1, Error('still offline'));
  const current = f.retry(); assert.notEqual(current, first); assert.equal(f.document.activeElement, current);
  first.click(); assert.equal(f.calls.length, 2); current.click(); assert.equal(f.calls.length, 3); await f.succeed();
  assert.equal(f.n.loading, false); assert.equal(f.document.activeElement, f.n.query);
});

for (const change of ['query', 'mode', 'session', 'host', 'close', 'dispose']) test(`old error button cannot replay after ${change}`, async t => {
  const f = fixture(t), old = await f.openFailure();
  if (change === 'query') { f.n.query.value = 'new query'; f.dispatch(f.n.query, 'input'); f.runTimer(); await f.fail(1, Error('new query error')); }
  if (change === 'mode') { f.n.open('questions'); await f.fail(1, Error('directory error')); }
  if (change === 'session') { f.chat.identity = { ...f.chat.identity }; f.n.reset(); f.n.query.value = 'new session query'; f.n.open(); await f.fail(1, Error('new session error')); }
  if (change === 'host') f.focused.host = 'other-host';
  if (change === 'close') f.n.close();
  if (change === 'dispose') f.n.dispose();
  const count = f.calls.length; old.click(); await flush(); assert.equal(f.calls.length, count);
  if (change === 'query' || change === 'session' || change === 'mode') {
    const current = f.retry(); current.click();
    assert.equal(f.calls.length, count + 1);
    assert.deepEqual(f.calls.at(-1).q, change === 'mode' ? { session: 'native-one', role: 'user' }
      : { session: 'native-one', q: change === 'query' ? 'new query' : 'new session query' });
    await f.succeed();
  }
});

test('completed errors stay recoverable; a paused keyboard-page retry resumes without moving the transcript', async t => {
  const f = fixture(t), { n, chat, calls } = f;
  n.query.value = 'needle'; n.open('search');
  await f.succeed(0, page(chat.identity, [message('selected', 100)], 100, 200, true));
  n.rows.children[0].click(); await flush(); const selected = n.selected;
  f.dispatch(n.query, 'keydown', { key: 'Enter' }); await f.fail();
  assert.equal(calls[1].q.after, 200);
  n.pause(); n.resume(); assert.equal(calls.length, 2, 'a completed failure waits for explicit retry');
  f.retry().click(); const old = calls[2]; n.pause(); assert.equal(old.signal.aborted, true); n.resume();
  assert.equal(calls.length, 4); assert.deepEqual(calls[3].q, calls[2].q);
  await f.succeed(3, page(chat.identity, [message('next page', 200)], 200, 300));
  await f.succeed(2, page(chat.identity, [message('cancelled page', 200)], 200, 300));
  assert.equal(n.selected, selected); assert.equal(f.locations.length, 1);
  assert.equal(n.rows.children[0].dataset.id, 'next page'); assert.equal(n.loading, false);
});

test('retry completion keeps focus with a user who returned to the composer', async t => {
  const f = fixture(t), button = await f.openFailure(); button.focus(); button.click(); f.chat.input.focus();
  await f.succeed(); assert.equal(f.document.activeElement, f.chat.input); assert.equal(f.n.query.value, '  needle  ');
});

test('disposing a focused pending retry releases its focus listeners before the transport settles', async t => {
  const f = fixture(t), button = await f.openFailure(); button.focus(); button.click();
  assert.equal(f.document.listeners.get('focusin').length, 1); assert.equal(f.window.listeners.get('blur').length, 1);
  f.n.dispose(); assert.equal(f.calls[1].signal.aborted, true);
  assert.equal(f.document.listeners.get('focusin').length, 0); assert.equal(f.window.listeners.get('blur').length, 0);
  f.chat.input.focus(); await f.fail(1, Error('late transport failure'));
  assert.equal(f.document.activeElement, f.chat.input); assert.equal(f.n.loading, false); assert.equal(f.n.error, '');
});

test('a cancelled retry cannot restore an error or replace a newer query result', async t => {
  const f = fixture(t), oldButton = await f.openFailure(); oldButton.focus(); oldButton.click();
  const retryRequest = f.calls[1]; f.n.query.focus(); f.n.query.value = 'current query'; f.dispatch(f.n.query, 'input');
  assert.equal(retryRequest.signal.aborted, true); oldButton.click(); assert.equal(f.calls.length, 2);
  f.runTimer(); await f.succeed(2, page(f.chat.identity, [message('current result')]));
  await f.fail(1, Object.assign(Error('old conflict'), { status: 409 }));
  assert.equal(f.chat.identity.session, 'native-one'); assert.equal(f.n.query.value, 'current query');
  assert.equal(f.n.rows.children[0].dataset.id, 'current result'); assert.equal(f.n.loading, false);
  assert.equal(f.pollCalls(), 0); assert.equal(f.document.activeElement, f.n.query);
});

test('an older page with the same native ID but a different source invalidates the old search scope', async t => {
  const f = fixture(t), { n, chat } = f, reasons = [], identity = chat.identity;
  chat.source = 'source-home-A';
  chat.invalidateSession = reason => { reasons.push(reason); chat.identity = null; chat.source = ''; n.reset(); };
  n.query.value = 'needle'; n.open('search');
  await f.succeed(0, { ...page(identity, [message('from-home-A', 100)], 100, 200, true), source: 'source-home-A' });
  assert.equal(n.rows.children[0].dataset.id, 'from-home-A');
  n.older.click();
  assert.deepEqual(f.calls[1].q, { session: 'native-one', q: 'needle', before: 100 });
  await f.succeed(1, { ...page(identity, [message('from-home-B')], 0, 100, true), source: 'source-home-B' });
  assert.deepEqual(reasons, ['session']);
  assert.equal(chat.identity, null);
  assert.equal(n.window.items.length, 0);
  assert.equal(n.rows.children.length, 0);
  assert.equal(n.panel.hidden, true);
  assert.equal(f.pollCalls(), 1);
  assert.equal(f.locations.length, 0);
});

test('search and outline buttons toggle close when active, arrow keys traverse results, and status.dataset.error tracks failure state', async t => {
  const f = fixture(t), { n, chat } = f;
  // 1. Clicking active searchBtn closes panel; switching to outlineBtn stays open; clicking active outlineBtn closes panel.
  n.searchBtn.click();
  assert.equal(n.panel.hidden, false);
  assert.equal(n.mode, 'search');
  assert.equal(n.searchBtn.getAttribute('aria-pressed'), 'true');
  n.searchBtn.click();
  assert.equal(n.panel.hidden, true);
  assert.equal(n.searchBtn.getAttribute('aria-pressed'), 'false');

  n.outlineBtn.click();
  await f.succeed(0, page(chat.identity, [message('q1', 10), message('q2', 20), message('q3', 30)]));
  assert.equal(n.panel.hidden, false);
  assert.equal(n.mode, 'questions');
  assert.equal(n.outlineBtn.getAttribute('aria-pressed'), 'true');
  // Switching from questions to search keeps panel open.
  n.searchBtn.click();
  assert.equal(n.panel.hidden, false);
  assert.equal(n.mode, 'search');
  // Re-opening questions and clicking outlineBtn again closes panel.
  n.outlineBtn.click();
  await f.succeed(1, page(chat.identity, [message('q1', 10), message('q2', 20), message('q3', 30)]));
  n.outlineBtn.click();
  assert.equal(n.panel.hidden, true);

  // 2. ArrowDown from query focuses first (or aria-current) result; ArrowDown/ArrowUp/Home/End traverse rows; ArrowUp at 0 returns to query.
  n.query.value = 'match';
  n.open('search');
  await f.succeed(2, page(chat.identity, [message('m1', 10), message('m2', 20), message('m3', 30)]));
  const rows = [...n.rows.children];
  assert.equal(rows.length, 3);
  n.query.focus();
  f.dispatch(n.query, 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, rows[0]);
  f.dispatch(rows[0], 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, rows[1]);
  f.dispatch(rows[1], 'keydown', { key: 'End' });
  assert.equal(f.document.activeElement, rows[2]);
  f.dispatch(rows[2], 'keydown', { key: 'Home' });
  assert.equal(f.document.activeElement, rows[0]);
  f.dispatch(rows[0], 'keydown', { key: 'ArrowUp' });
  assert.equal(f.document.activeElement, n.query, 'ArrowUp from row 0 returns focus to query in search mode');

  // Selecting middle row sets aria-current="true" so ArrowDown from query jumps straight to it.
  rows[1].click();
  await flush();
  n.query.focus();
  f.dispatch(n.query, 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, rows[1], 'ArrowDown from query targets aria-current row when present');

  // 3. status.dataset.error reflects error vs recovered state.
  assert.equal(n.status.dataset.error, 'false');
  n.open('questions');
  await f.fail(3, Error('boom'));
  assert.equal(n.status.dataset.error, 'true');
  f.retry().click();
  await f.succeed(4, page(chat.identity, [message('q1', 10)]));
  assert.equal(n.status.dataset.error, 'false');
});

test('Escape from pane-head navigation actions closes open panel without bubbling, and passes through when closed', async t => {
  const f = fixture(t), { n, chat } = f;
  chat.input.focus();
  n.outlineBtn.focus();
  n.outlineBtn.click();
  await f.succeed(0, page(chat.identity, [message('q1', 10)]));
  assert.equal(n.panel.hidden, false);
  assert.equal(n.el.hidden, false);

  // While open: Escape on pane-head button closes drawer and blocks bubbling to window/pane-zoom.
  let bubbledOpen = 0;
  f.document.body.addEventListener('keydown', () => { bubbledOpen++; });
  const evOpen = f.dispatch(n.outlineBtn, 'keydown', { key: 'Escape' });
  assert.equal(evOpen.defaultPrevented, true);
  assert.equal(bubbledOpen, 0, 'Escape stops propagation while navigation drawer is open');
  assert.equal(n.panel.hidden, true);
  assert.equal(n.el.hidden, true);
  assert.equal(f.document.activeElement, n.outlineBtn);

  // While closed: Escape passes through unprevented so pane zoom / global handlers still work.
  let bubbledClosed = 0;
  f.document.body.addEventListener('keydown', () => { bubbledClosed++; });
  const evClosed = f.dispatch(n.outlineBtn, 'keydown', { key: 'Escape' });
  assert.equal(evClosed.defaultPrevented, false);
  assert.equal(bubbledClosed, 1, 'Escape bubbles normally when navigation drawer is closed');
});
