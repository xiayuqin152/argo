import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { questionFields, sendQuestionReply } from '../../js/agent-reply.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { cleanText, preview, draftKey, isImageType, loadDrafts, setDraft, UNKNOWN_DELIVERY_MESSAGE } from '../../js/delivery-model.js';
import { checkFiles, mention, safeForTerminal } from '../../js/drop-format.js';
import { quoteDraftFits } from '../../js/agent-chat-quote.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { prepareAgentMembers, workerCounts } from '../../js/agent-members-model.js';

const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function')
  .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
// Use the real async methods with a private in-memory API and storage. The
// deferred transport deliberately ignores AbortSignal so late replies still run.
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
function element(selector = '', attrs, ...children) {
  if (typeof attrs === 'string' || attrs?.children) { children.unshift(attrs); attrs = null; }
  return { selector, attrs, children, listeners: new Map(), addEventListener(name, fn) { if (!this.listeners.has(name)) this.listeners.set(name, new Set()); this.listeners.get(name).add(fn); }, removeEventListener(name, fn) { this.listeners.get(name)?.delete(fn); }, dataset: attrs?.dataset || {}, textContent: '', hidden: false, disabled: false, setAttribute() {},
    append(...nodes) { this.children.push(...nodes); }, replaceChildren(...nodes) { this.children = nodes; }, querySelectorAll: () => [] };
}
function fixture() {
  const values = new Map(), cards = new Map(), answered = [], events = [];
  const storage = { getItem: key => values.get(key) || null, setItem: (key, value) => values.set(key, value) };
  const context = { window: { localStorage: storage, removeEventListener() {} }, document: { querySelector: () => true, removeEventListener() {} }, ChatWindow, AbortController, clearTimeout, setTimeout, projectChat,
    FormData, createImeGuard, bindImeGuard, askChoices, askLabels, questionFields, sendQuestionReply, cleanText, preview, draftKey, isImageType, loadDrafts, setDraft, UNKNOWN_DELIVERY_MESSAGE, quoteDraftFits, checkFiles, mention, safeForTerminal,
    activeHostID: () => 'host', visiblePane: () => true, app: { wsId: 'workspace', agents: { bound: () => cards } }, bus: { emit: (...args) => events.push(args) },
    h: element, icon: () => element(), chatElapsed: () => '1 秒', newAttemptID: () => 'attempt', LINK_WAIT_MS: 1, chatReceiptStatus: () => 'sent',
    questionAnswered: (run, receipt, host) => answered.push([run, receipt.id, host]) };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;globalThis.setChatDelivery = setChatDelivery;`, context);
  const c = Object.create(context.AgentChat.prototype);
  const identity = { engine: 'claude', session: 'one' };
  Object.assign(c, { p: { hostID: 'host', ws: 'workspace', id: 'pane', info: { unmanaged: { engine: 'claude', state: 'working' } } },
    identity, identityKey: JSON.stringify(identity), active: true, visible: true, seq: 0, mode: 'latest', stuck: true, items: new Map(), windowPage: new ChatWindow(), pending: [], attachments: [], approvalItems: new Map(),
    input: { value: 'private draft', selectionStart: 2, selectionEnd: 7, disabled: false, setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; } },
    notice: element(), draftWarning: { hidden: true }, toggle: element(), modelBtn: element(), sendBtn: element(), attachBtn: element(), stopBtn: element(), runStatus: element(), runText: element(), cards: element(), approvals: element(),
    earlier: element(), next: element(), jump: element(), list: element(), scroller: { scrollTop: 0 }, navigation: { reset() {}, updateReady() {} },
    renderPerformance() {}, projection: () => ({ groups: [] }), renderItems() {}, renderPending() {}, renderAttachments() {}, resizeInput() {}, bottom() {}, schedulePoll() {},
  });
  let serverIdentity = identity;
  c.api = { terminalChat: async () => ({ identity: serverIdentity, items: [], start: 0, end: 0 }) };
  const bindRun = (run = 'old-run') => {
    c.p.agent = { run, engine: 'claude' };
    c.identity = serverIdentity = { ...c.identity, run }; c.identityKey = JSON.stringify(c.identity);
  };
  const switchSession = async (session = 'two') => {
    serverIdentity = { engine: 'claude', session, ...(c.p.agent?.run ? { run: c.p.agent.run } : {}) };
    await c.load('latest');
  };
  const button = () => c.cards.children[0].children.find(node => node?.attrs?.onclick && node.children?.includes('Continue'));
  return { c, context, cards, answered, events, switchSession, bindRun, button, stored: () => loadDrafts(storage, c.draftStoreKey).get(c.draftID) };
}
const file = name => Object.assign(new Blob(['private file'], { type: 'text/plain' }), { name });

// Follow the input handler's edit/save path, including explicit clearing. Each
// navigation below uses the production load/restore path and private transport.
function draftFixture() {
  const f = fixture(), { c, context } = f, requests = [];
  let attempt = 0;
  context.newAttemptID = () => `attempt-${++attempt}`;
  c.focus = c.poll = () => {};
  context.setChatDelivery(request => {
    const response = deferred(); requests.push({ request, response }); return response.promise;
  });
  const edit = (text, refs = []) => {
    c.input.value = text; c.attachments = refs; c.input.selectionStart = 3; c.draftCaret = null;
    c.editDraft(); c.saveDraft(); c.updateComposer();
  };
  const snapshot = (id = c.draftID) => loadDrafts(context.window.localStorage, c.draftStoreKey).get(id);
  return { ...f, edit, snapshot, requests };
}

for (const phase of ['boundary', 'delivery']) test(`draft continuity: another session's edits preserve the failed ${phase} draft`, async () => {
  const { c, edit, snapshot, requests, switchSession } = draftFixture(), boundary = deferred();
  const originalRead = c.api.terminalChat;
  let reads = 0;
  if (phase === 'boundary') c.api.terminalChat = (...args) => ++reads === 1 ? boundary.promise : originalRead(...args);
  edit('session A draft', [{ kind: 'file', label: 'A.txt', text: '@/private/A.txt' }]);
  const originalID = c.draftID, saved = snapshot(), sending = c.send();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(snapshot(), undefined, 'sending clears only the original slot');
  await switchSession('two');
  edit('session B draft', [{ kind: 'file', label: 'B.txt', text: '@/private/B.txt' }]);
  const otherID = c.draftID, other = snapshot();
  c.pending = []; // Recovery ownership survives dismissing the old receipt.
  if (phase === 'boundary') boundary.reject(Error('private read failure'));
  else requests[0].response.resolve({ ok: false, notSent: true, error: 'private refusal' });
  await sending;
  assert.equal(c.input.value, other.text);
  assert.deepEqual(snapshot(), other);
  assert.deepEqual(snapshot(originalID), saved, 'editing session B must preserve the failed session A draft');
  await switchSession('one');
  assert.equal(c.input.value, saved.text);
  assert.deepEqual(Array.from(c.attachments), saved.refs);
  assert.equal(c.draftCaret, saved.caret);
  assert.equal(snapshot(otherID).text, other.text);
  assert.deepEqual(snapshot(otherID).refs, other.refs);
  assert.equal(snapshot(otherID).caret, other.caret);
  assert.equal(c.retryIntent, null, 'returning to a native session does not silently restore a send attempt');
  assert.equal(requests.length, phase === 'boundary' ? 0 : 1, 'restoring a draft never sends it');
  assert.equal(c.draftSends.size, 0);
});

for (const revisit of [false, true]) test(`draft continuity: clearing the original slot cancels recovery${revisit ? ' after returning' : ''}`, async () => {
  const { c, edit, snapshot, requests, switchSession } = draftFixture();
  edit('original draft');
  const sending = c.send(); await new Promise(resolve => setImmediate(resolve));
  if (revisit) { await switchSession('two'); edit('other draft'); await switchSession('one'); }
  edit('replacement draft'); edit('');
  requests[0].response.resolve({ ok: false, notSent: true, error: 'private refusal' }); await sending;
  assert.equal(snapshot(), undefined, 'an explicit clear in the original slot must not resurrect its failed draft');
  assert.equal(c.input.value, ''); assert.equal(c.retryIntent, null);
  assert.equal(requests.length, 1); assert.equal(c.draftSends.size, 0);
});

for (const order of ['AB', 'BA']) test(`draft continuity: two edited sessions recover independently in ${order} order`, async () => {
  const { c, edit, snapshot, requests, switchSession } = draftFixture();
  edit('same text', [{ kind: 'file', label: 'A.txt', text: '@/private/A.txt' }]);
  const aID = c.draftID, aDraft = snapshot(), a = c.send(); await new Promise(resolve => setImmediate(resolve));
  await switchSession('two');
  edit('same text', [{ kind: 'file', label: 'B.txt', text: '@/private/B.txt' }]);
  const bID = c.draftID, bDraft = snapshot(), b = c.send(); await new Promise(resolve => setImmediate(resolve));
  for (const which of order) {
    requests[which === 'A' ? 0 : 1].response.resolve({ ok: false, notSent: true, error: 'private refusal' });
    await (which === 'A' ? a : b);
  }
  assert.deepEqual(snapshot(aID), aDraft, 'session A recovers despite edits and a send in session B');
  assert.equal(snapshot(bID).text, bDraft.text);
  assert.deepEqual(snapshot(bID).refs, bDraft.refs);
  assert.equal(c.input.value, bDraft.text);
  assert.deepEqual(Array.from(c.attachments), bDraft.refs);
  assert.equal(c.retryIntent.id, requests[1].request.attempt);
  assert.notEqual(requests[0].request.attempt, requests[1].request.attempt);
  assert.equal(requests[0].request.target.session, 'one'); assert.equal(requests[1].request.target.session, 'two');
  assert.equal(requests.length, 2); assert.equal(c.draftSends.size, 0);
});

for (const unknown of [false, true]) test(`draft continuity: a late ${unknown ? 'unknown' : 'successful'} receipt never restores sent content`, async () => {
  const { c, edit, snapshot, requests, switchSession } = draftFixture();
  edit('sent draft'); const originalID = c.draftID, sending = c.send(); await new Promise(resolve => setImmediate(resolve));
  await switchSession('two'); edit('current draft');
  requests[0].response.resolve({ ok: true, unknown }); await sending;
  assert.equal(snapshot(originalID), undefined); assert.equal(c.input.value, 'current draft');
  await switchSession('one');
  assert.equal(c.input.value, ''); assert.equal(c.retryIntent, null);
  assert.equal(requests.length, 1); assert.equal(c.draftSends.size, 0);
});

test('model restart restores text and attachment drafts only into the original native session', () => {
  const { c, stored } = fixture();
  c.resumedDraft = { session: c.identity.session, text: 'draft edited during restart', caret: 6, refs: [{ kind: 'file', label: 'file', text: '/private/file' }] };
  c.restoreDraft();
  assert.equal(c.input.value, 'draft edited during restart');
  assert.equal(c.attachments[0].text, '/private/file');
  assert.equal(c.draftCaret, 6); assert.equal(c.resumedDraft, null);
  assert.equal(stored().text, 'draft edited during restart');
  c.resumedDraft = { session: 'other-session', text: 'foreign draft', refs: [] };
  c.restoreDraft();
  assert.equal(c.input.value, 'draft edited during restart');
  assert.equal(c.resumedDraft.text, 'foreign draft');
});

test('model display distinguishes the CLI observation and launch choice; switching keeps input editable and pauses sending', () => {
  const { c, bindRun } = fixture(); bindRun();
  c.renderModel({ run: 'old-run', terminal: 'pane', engine: 'claude', id: 'one', usage: { model: 'reported-model' }, modelSelection: 'chosen-model' });
  assert.equal(c.modelBtn.textContent, 'reported-model'); assert.match(c.modelBtn.title, /最近使用 reported-model.*启动选择 chosen-model/);
  c.modelSwitching = true; c.updateComposer();
  assert.equal(c.sendBtn.disabled, true); assert.equal(c.input.disabled, false); assert.equal(c.input.value, 'private draft');
  c.modelSwitching = false; c.updateComposer(); assert.equal(c.sendBtn.disabled, false);
});

for (const managed of [true, false]) test(`model provenance follows the loaded native session (${managed ? 'managed' : 'manual'})`, async () => {
  const { c, cards, bindRun, switchSession } = fixture();
  if (managed) bindRun();
  else {
    c.identity = { engine: 'claude', session: 'one', pid: 101, start: '1001', started: '2026-01-01T00:00:01Z' };
    c.identityKey = JSON.stringify(c.identity); c.source = 'source-one';
  }
  const card = { engine: 'claude', usage: { model: 'old-observed' }, ...(managed
    ? { run: 'old-run', terminal: 'pane', id: 'one', modelSelection: 'saved-launch' }
    : { session: { engine: 'claude', id: 'one', identity: c.identity, source: c.source } }) };
  if (managed) cards.set('old-run', card); else c.p.info.unmanaged = card;
  c.renderQuestion(); assert.match(c.modelBtn.textContent, /old-observed/);
  // Transcript and agent/terminal reads are independent. The native rebind
  // arrives first; a delayed card must not label this new session's model.
  if (managed) await switchSession();
  else {
    const next = { ...c.identity, session: 'two' };
    c.api.terminalChat = async () => ({ identity: next, source: 'source-two', items: [], start: 0, end: 0 });
    await c.load('latest');
  }
  assert.equal(c.identity.session, 'two');
  assert.doesNotMatch(c.modelBtn.textContent, /old-observed/, 'a previous native session must not supply the displayed model');
  assert.equal(c.modelBtn.textContent, managed ? '预选 saved-launch' : '选择模型');
  assert.match(c.modelBtn.title, /CLI 尚未报告/);
  assert.doesNotMatch(c.modelBtn.title, /old-observed/);
  if (managed) assert.match(c.modelBtn.title, /启动选择 saved-launch/);
  card.usage = { model: 'new-observed' };
  if (managed) card.id = 'two'; else card.session = { ...card.session, id: 'two', identity: c.identity, source: c.source };
  c.renderQuestion(); assert.match(c.modelBtn.textContent, /new-observed/);
  // A reconnect can deliver the prior card after the current one.
  card.usage = { model: 'late-old-observed' };
  if (managed) card.id = 'one'; else card.session.id = 'one';
  c.renderQuestion(); assert.doesNotMatch(c.modelBtn.textContent, /late-old-observed/);
});

test('model provenance rejects a prior terminal launch after same-session restore', () => {
  const { c, cards, bindRun } = fixture(); bindRun();
  const card = { run: 'old-run', terminal: 'prior-pane', id: 'one', engine: 'claude', usage: { model: 'prior-observed' }, modelSelection: 'prior-selection' };
  cards.set('old-run', card); c.renderQuestion();
  assert.doesNotMatch(c.modelBtn.textContent, /prior-/, 'a restored terminal must wait for its own launch metadata');
  card.terminal = c.p.id; card.modelSelection = 'restored-selection';
  c.renderQuestion(); assert.match(c.modelBtn.title, /启动选择 restored-selection/);
  assert.match(c.modelBtn.textContent, /prior-observed/, 'same-session history remains the last observation, separately from the launch choice');
});

test('model provenance becomes unknown as soon as the session is invalidated', () => {
  const { c, cards, bindRun } = fixture(); bindRun();
  cards.set('old-run', { run: 'old-run', terminal: 'pane', id: 'one', engine: 'claude', usage: { model: 'old-observed' }, modelSelection: 'old-selection' });
  c.renderQuestion(); assert.match(c.modelBtn.textContent, /old-observed/);
  c.invalidateSession();
  assert.doesNotMatch(c.modelBtn.textContent, /old-observed|old-selection/, 'an invalidated binding must clear its model label immediately');
  assert.match(c.modelBtn.textContent, /^选择模型$/);
});

test('missing model provenance stays unknown without inferring from the launch selection', () => {
  const { c, bindRun } = fixture(); bindRun();
  c.renderModel({ run: 'old-run', terminal: 'pane', engine: 'claude', usage: { model: 'unbound-observation' }, modelSelection: 'saved-selection' });
  assert.doesNotMatch(c.modelBtn.textContent, /unbound-observation/);
  assert.equal(c.modelBtn.textContent, '预选 saved-selection');
  assert.match(c.modelBtn.title, /CLI 尚未报告.*启动选择 saved-selection/);
});

test('model refresh leaves native history and the next send bound to the loaded session', async () => {
  const { c, context, cards, bindRun, switchSession } = fixture(); bindRun();
  await switchSession('two');
  cards.set('old-run', { run: 'old-run', terminal: 'pane', id: 'two', engine: 'claude', usage: { model: 'current-observed' }, modelSelection: 'current-selection' });
  const historical = Object.freeze({ id: 'old-message', type: 'message', role: 'assistant', text: 'historical response' });
  c.items.set(historical.id, historical); delete c.projection;
  const projected = c.projection(); c.renderQuestion();
  cards.get('old-run').modelSelection = 'next-selection'; c.renderQuestion();
  assert.equal(c.projection(), projected); assert.equal(c.items.get(historical.id), historical);
  assert.equal(Object.hasOwn(historical, 'model'), false, 'native records without per-message model data stay unknown');
  const deliveries = [];
  context.setChatDelivery(async request => { deliveries.push(request); return { ok: true }; });
  c.input.value = 'next message'; c.updateComposer(); c.focus = () => {}; c.poll = () => {};
  await c.send();
  assert.equal(deliveries.length, 1); assert.equal(deliveries[0].target, c.identity);
  assert.equal(deliveries[0].target.session, 'two'); assert.equal(deliveries[0].hostID, 'host');
  assert.equal(Object.hasOwn(deliveries[0], 'model'), false, 'Chat sends to the bound CLI; a stale UI model is never a delivery override');
});

test('performance package member snapshots preserve Chat model provenance across a native rebind', async () => {
  const { c, context, cards, bindRun, switchSession } = fixture(); bindRun();
  const before = { run: 'old-run', terminal: 'pane', id: 'one', engine: 'claude', usage: { model: 'session-one-model' }, modelSelection: 'saved-choice',
    members: [{ id: 'task:worker', task: { id: 'worker', taskID: 'family', state: 'running', outcome: 'running' } }] };
  prepareAgentMembers([before]);
  const members = before.members, counts = workerCounts(before);
  cards.set(before.run, before); c.renderQuestion();
  assert.match(c.modelBtn.textContent, /session-one-model/);

  const next = { ...before, id: 'two', usage: { model: 'session-two-model' }, members: structuredClone(members) };
  prepareAgentMembers([next], [before]);
  assert.equal(next.members, members); assert.equal(workerCounts(next), counts);
  assert.ok(Object.isFrozen(members[0].task));
  cards.set(next.run, next); c.renderQuestion();
  assert.doesNotMatch(c.modelBtn.textContent, /session-two-model/);
  assert.equal(c.modelBtn.textContent, '预选 saved-choice');
  assert.match(c.modelBtn.title, /CLI 尚未报告.*启动选择 saved-choice/);
  await switchSession('two'); c.renderQuestion();
  assert.match(c.modelBtn.textContent, /session-two-model/);
  const historical = Object.freeze({ id: 'history', type: 'message', role: 'assistant', text: 'native history' });
  c.items.set(historical.id, historical); delete c.projection;
  const projected = c.projection();
  next.modelSelection = 'later-choice'; c.renderQuestion();
  assert.equal(c.projection(), projected); assert.equal(c.items.get(historical.id), historical);
  assert.equal(Object.hasOwn(historical, 'model'), false);
  const deliveries = [];
  context.setChatDelivery(async request => { deliveries.push(request); return { ok: true }; });
  c.input.value = 'next message'; c.updateComposer(); c.focus = () => {}; c.poll = () => {};
  await c.send();
  assert.equal(deliveries.length, 1); assert.equal(deliveries[0].target, c.identity);
  assert.equal(deliveries[0].target.session, 'two'); assert.equal(deliveries[0].hostID, 'host');
  assert.equal(Object.hasOwn(deliveries[0], 'model'), false);
  assert.equal(workerCounts(next), counts);
});

for (const engine of ['claude', 'codex']) {
  const identity = { engine, session: 'copied-native-id', pid: 101, start: '1001', started: '2026-01-01T00:00:01Z' };
  const card = (owner, source, model) => ({ engine, state: 'working', session: { engine, id: owner.session, identity: { ...owner }, source }, usage: { model } });

  test(`manual model source rejects old process/home cards after load and reconnect: ${engine}`, { timeout: 5000 }, async t => {
    const { c, context } = fixture();
    const current = { ...identity, pid: 202, start: '2002', started: '2026-01-01T00:00:02Z' };
    const old = card(identity, 'source-home-A', 'old-home-model');
    c.identity = identity; c.identityKey = JSON.stringify(identity); c.source = old.session.source;
    c.p.info.unmanaged = old; c.renderQuestion(); assert.match(c.modelBtn.textContent, /old-home-model/);
    const history = Object.freeze({ id: 'B', type: 'message', role: 'assistant', text: 'from home B', offset: 0 });
    c.api.terminalChat = async () => ({ identity: current, source: 'source-home-B', items: [history], start: 0, end: 10 });
    await c.load('latest'); assert.equal(c.identity, current);
    const afterSwitch = c.modelBtn.textContent;
    c.p.info.unmanaged = card(current, 'source-home-B', 'current-home-model');
    c.renderQuestion(); assert.match(c.modelBtn.textContent, /current-home-model/);
    delete c.projection; const projection = c.projection();
    c.p.info.unmanaged = old; c.renderQuestion();
    const afterLateCard = c.modelBtn.textContent;
    t.diagnostic(JSON.stringify({ engine, afterSwitch, afterLateCard, currentPID: c.identity.pid }));
    assert.ok([afterSwitch, afterLateCard].every(label => label === '选择模型'), 'MANUAL_MODEL_SOURCE: old process/home must not supply the current model');
    assert.equal(c.items.get(history.id), history); assert.equal(c.projection(), projection);
    assert.equal(Object.hasOwn(history, 'model'), false);
    const calls = []; context.setChatDelivery(async request => { calls.push(request); return { ok: true }; });
    c.input.value = 'next message'; c.focus = c.poll = () => {}; c.updateComposer();
    await c.send();
    assert.equal(calls.length, 1); assert.equal(calls[0].target, current); assert.equal(calls[0].hostID, 'host');
    assert.equal(Object.hasOwn(calls[0], 'model'), false);
  });

  test(`manual model source needs all process and source evidence: ${engine}`, { timeout: 5000 }, () => {
    const { c } = fixture(); c.identity = identity; c.source = 'source-home-A';
    const good = card(identity, c.source, 'verified-model');
    c.renderModel(good); assert.match(c.modelBtn.textContent, /verified-model/);
    const wrong = [
      { ...good, session: { ...good.session, identity: undefined } },
      { ...good, session: { ...good.session, source: undefined } },
      { ...good, session: { ...good.session, source: 'source-home-B' } },
      { ...good, session: { ...good.session, identity: { ...identity, run: 'foreign-run' } } },
      ...['engine', 'session', 'pid', 'start', 'started'].flatMap(key => [undefined, key === 'pid' ? 202 : 'different'].map(value =>
        ({ ...good, session: { ...good.session, identity: { ...identity, [key]: value } } }))),
    ];
    for (const candidate of wrong) {
      c.renderModel(candidate);
      assert.doesNotMatch(c.modelBtn.textContent, /verified-model/, 'MANUAL_MODEL_SOURCE: missing or unequal evidence must remain unknown');
    }
    c.source = ''; c.renderModel(good); assert.match(c.modelBtn.textContent, /^选择模型$/);
    c.source = good.session.source;
    for (const key of ['pid', 'start', 'started']) {
      c.identity = { ...identity, [key]: undefined }; c.renderModel(card(c.identity, c.source, 'unproven'));
      assert.doesNotMatch(c.modelBtn.textContent, /unproven/);
    }
  });

  test(`manual model source changes even when the process and native ID stay equal: ${engine}`, { timeout: 5000 }, async () => {
    const { c } = fixture();
    c.identity = identity; c.identityKey = JSON.stringify(identity); c.source = 'source-home-A';
    c.p.info.unmanaged = card(identity, c.source, 'old-source-model');
    const oldMessage = { id: 'A', type: 'message', role: 'assistant', text: 'from A', offset: 0 };
    c.windowPage.read({ items: [oldMessage], start: 0, end: 10 }, 'latest'); c.showWindow('latest', true);
    c.api.terminalChat = async () => ({ identity: { ...identity }, source: 'source-home-B', items: [], start: 10, end: 10 });
    await c.load('tail');
    assert.match(c.modelBtn.textContent, /^选择模型$/, 'MANUAL_MODEL_SOURCE: native ID alone does not bind a transcript');
    assert.equal(c.items.has('A'), false, 'source change must clear the prior transcript window');
    c.p.info.unmanaged = card(identity, 'source-home-B', 'current-source-model');
    c.renderQuestion(); assert.match(c.modelBtn.textContent, /current-source-model/);
    c.api.terminalChat = async () => ({ identity: { ...identity }, items: [], start: 0, end: 0 });
    await c.load('latest'); assert.match(c.modelBtn.textContent, /^选择模型$/);
    c.api.terminalChat = async () => ({ identity: { ...identity }, source: 'source-home-B', items: [], start: 0, end: 0 });
    await c.load('latest'); assert.match(c.modelBtn.textContent, /current-source-model/);
    c.api.terminalChat = async () => ({ waiting: 'awaiting native transcript', items: [] });
    await c.load('latest'); assert.match(c.modelBtn.textContent, /^选择模型$/);
    c.invalidateSession(); assert.equal(c.source, '');
  });
}

test('model switch completion cannot release a newer session model action', async () => {
  const { c, context, switchSession } = fixture(), old = deferred(), current = deferred();
  context.chatModelModule = { switchChatModel: () => old.promise };
  const first = c.changeModel(); assert.equal(c.modelBtn.disabled, true);
  await switchSession('two');
  assert.equal(c.modelBtn.disabled, false);
  context.chatModelModule = { switchChatModel: () => current.promise };
  const second = c.changeModel(); assert.equal(c.modelBtn.disabled, true);
  old.resolve(); await first;
  assert.equal(c.modelBtn.disabled, true); assert.equal(c.sendBtn.disabled, true);
  current.resolve(); await second;
  assert.equal(c.modelBtn.disabled, false);
});
const image = name => Object.assign(new Blob([name], { type: 'image/png' }), { name });

test('a delayed interrupt result belongs to its original session, host and workspace', async t => {
  for (const change of ['session', 'host', 'workspace', 'disposed']) for (const failure of [false, true]) await t.test(`${change}/${failure ? 'failure' : 'success'}`, async () => {
    const { c, switchSession, events } = fixture(), pending = deferred();
    c.api.interruptTerminal = () => pending.promise;
    const interrupting = c.interrupt();
    if (change === 'session') await switchSession();
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'disposed') c.disposed = true;
    c.notice.textContent = 'current session notice';
    if (failure) pending.reject(Error('old interrupt failure')); else pending.resolve({ sent: true });
    await interrupting;
    assert.equal(c.notice.textContent, 'current session notice');
    assert.equal(events.filter(([event]) => event === 'agents-changed').length, 0);
  });
});

test('a new session can interrupt while the old request is pending; old finally cannot enable the new button', async () => {
  const { c, switchSession } = fixture(), old = deferred(), current = deferred();
  c.api.interruptTerminal = () => old.promise;
  const first = c.interrupt(); assert.equal(c.stopBtn.disabled, true);
  await switchSession();
  assert.equal(c.stopBtn.disabled, false, 'a different session owns the stop control');
  c.api.interruptTerminal = () => current.promise;
  const second = c.interrupt(); assert.equal(c.stopBtn.disabled, true);
  c.notice.textContent = 'new request is still pending';
  old.resolve({ sent: true }); await first;
  assert.equal(c.stopBtn.disabled, true); assert.equal(c.notice.textContent, 'new request is still pending');
  current.resolve({ sent: true, stopped: true }); await second;
  assert.equal(c.stopBtn.disabled, false); assert.equal(c.notice.textContent, '已打断');
});

test('late uploads never replace a different session, host or workspace notice or draft', async t => {
  for (const change of ['session', 'host', 'workspace', 'disposed']) for (const failure of [false, true]) await t.test(`${change}/${failure ? 'failure' : 'success'}`, async () => {
    const { c, switchSession } = fixture(), upload = deferred();
    c.api.upload = () => upload.promise;
    const uploading = c.addFiles([file('old.txt')]);
    if (change === 'session') await switchSession();
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'disposed') c.disposed = true;
    c.input.value = 'new draft'; c.input.setSelectionRange(2, 5); c.notice.textContent = 'current session notice';
    if (failure) upload.reject(Error('old upload failure')); else upload.resolve([{ path: '/private/old.txt' }]);
    await uploading;
    assert.equal(c.notice.textContent, 'current session notice'); assert.equal(c.attachments.length, 0);
    assert.equal(c.input.value, 'new draft'); assert.equal(c.input.selectionStart, 2); assert.equal(c.input.selectionEnd, 5);
  });
});

test('new-session uploads and send controls are independent of an earlier pending upload', async () => {
  const { c, switchSession, stored } = fixture(), old = deferred(), current = deferred();
  c.api.upload = () => old.promise;
  const first = c.addFiles([file('old.txt')]); assert.equal(c.sendBtn.disabled, true);
  await switchSession(); c.input.value = 'current draft'; c.input.setSelectionRange(3, 8); c.updateComposer();
  assert.equal(c.sendBtn.disabled, false); assert.equal(c.attachBtn.disabled, false);
  c.api.upload = () => current.promise;
  const second = c.addFiles([file('current.txt')]);
  assert.equal(c.sendBtn.disabled, true);
  current.resolve([{ path: '/private/current.txt' }]); await second;
  assert.equal(c.sendBtn.disabled, false); assert.equal(c.uploading, 0);
  const notice = c.notice.textContent;
  old.resolve([{ path: '/private/old.txt' }]); await first;
  assert.equal(c.uploading, 0); assert.equal(c.sendBtn.disabled, false); assert.equal(c.notice.textContent, notice);
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['current.txt']);
  assert.equal(stored().text, 'current draft'); assert.equal(stored().refs[0].title, '/private/current.txt');
  assert.equal(c.input.selectionStart, 3); assert.equal(c.input.selectionEnd, 8);
});

test('invalidation detaches old upload and interrupt busy state before rebinding the same native session', async () => {
  const { c, switchSession } = fixture(), upload = deferred(), interrupt = deferred();
  c.api.upload = () => upload.promise; c.api.interruptTerminal = () => interrupt.promise;
  const oldIdentity = c.identity;
  const uploading = c.addFiles([file('old.txt')]), interrupting = c.interrupt();
  c.invalidateSession();
  assert.equal(c.identity, null); assert.equal(c.uploading, 0); assert.equal(c.stopBtn.disabled, false); assert.equal(c.input.disabled, true);
  await switchSession('one'); assert.notEqual(c.identity, oldIdentity);
  c.input.value = 'rebound draft'; c.updateComposer(); c.notice.textContent = 'rebound notice';
  upload.resolve([{ path: '/private/old.txt' }]); interrupt.resolve({ sent: true });
  await Promise.all([uploading, interrupting]);
  assert.equal(c.notice.textContent, 'rebound notice'); assert.equal(c.attachments.length, 0); assert.equal(c.uploading, 0);
  assert.equal(c.sendBtn.disabled, false); assert.equal(c.stopBtn.disabled, false);
});

test('multiple uploads in the current session keep send busy until every batch settles', async () => {
  const { c, stored } = fixture(), first = deferred(), second = deferred(); let calls = 0;
  const existing = { label: 'existing.txt', title: '/private/existing.txt', text: '文件引用：@/private/existing.txt' };
  c.attachments = [existing]; c.saveDraft();
  c.api.upload = () => ++calls === 1 ? first.promise : second.promise;
  const one = c.addFiles([file('one.txt')]), two = c.addFiles([file('two.txt')]);
  assert.equal(c.uploading, 2); assert.equal(c.sendBtn.disabled, true);
  second.resolve([{ path: '/private/two.txt' }]); await two;
  assert.equal(c.uploading, 1); assert.equal(c.sendBtn.disabled, true);
  first.resolve([{ path: '/private/one.txt' }]); await one;
  assert.equal(c.uploading, 0); assert.equal(c.sendBtn.disabled, false);
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['existing.txt', 'two.txt', 'one.txt']);
  assert.deepEqual(Array.from(stored().refs, ref => ref.label), ['existing.txt', 'two.txt', 'one.txt']);
});

test('an image batch is atomic across failure, retry, draft persistence and final delivery', async () => {
  const { c, context, stored } = fixture(), delivered = [];
  context.captureDelivery = async request => { delivered.push(request); return { ok: true }; };
  vm.runInNewContext('setChatDelivery(captureDelivery)', context);
  c.focus = () => {}; c.poll = () => {};
  const original = { label: 'keep.txt', title: '/private/keep.txt', text: '文件引用：@/private/keep.txt' };
  c.attachments = [original]; c.input.value = '分析这两张图'; c.saveDraft();
  let calls = 0;
  c.api.pasteImage = async file => {
    calls++;
    if (calls === 2) throw Error('fixture upload refused');
    return { path: `/uploads/${file.name}` };
  };
  const files = [image('a.png'), image('b.png')];
  await c.addFiles(files);
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['keep.txt']);
  assert.deepEqual(Array.from(stored().refs, ref => ref.label), ['keep.txt']);
  assert.match(c.notice.textContent, /fixture upload refused/);

  await c.addFiles(files);
  assert.equal(calls, 4);
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['keep.txt', 'a.png', 'b.png']);
  const refs = Array.from(c.attachments, ref => ref.text);
  assert.deepEqual(Array.from(stored().refs, ref => ref.text), refs);
  const draft = c.input.value;
  await c.send();
  assert.equal(delivered.length, 1);
  assert.equal(delivered[0].text, [
    draft,
    original.text,
  ].join('\n'));
  assert.deepEqual([...delivered[0].images], ['/uploads/a.png', '/uploads/b.png']);
  assert.equal(delivered[0].text.includes('<attached_images>'), false);
  assert.equal(delivered[0].text.split('/private/keep.txt').length - 1, 1, '/private/keep.txt');
});

test('successful repeated image additions remain intentional duplicates', async () => {
  const { c, stored } = fixture();
  c.api.pasteImage = async () => ({ path: '/uploads/same.png' });
  await c.addFiles([image('same.png')]);
  await c.addFiles([image('same.png')]);
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['same.png', 'same.png']);
  assert.equal(new Set(c.attachments).size, 2);
  assert.equal(stored().refs.length, 2);
});

test('upload batches preserve draft edits made while files are in flight', async t => {
  for (const failure of [false, true]) await t.test(failure ? 'failure' : 'success', async () => {
    const { c, stored } = fixture(), second = deferred(), secondStarted = deferred(); let calls = 0;
    const original = { label: 'keep.txt', title: '/private/keep.txt', text: '文件引用：@/private/keep.txt' };
    c.attachments = [original]; c.input.value = 'before upload'; c.saveDraft();
    c.api.upload = () => {
      if (++calls === 1) return Promise.resolve([{ path: '/private/a.txt' }]);
      secondStarted.resolve(); return second.promise;
    };
    const uploading = c.addFiles([file('a.txt'), file('b.txt')]);
    await secondStarted.promise;
    c.input.value = 'edited during upload'; c.input.setSelectionRange(3, 6); c.saveDraft();
    if (failure) second.reject(Error('second file refused')); else second.resolve([{ path: '/private/b.txt' }]);
    await uploading;
    const labels = failure ? ['keep.txt'] : ['keep.txt', 'a.txt', 'b.txt'];
    assert.deepEqual(Array.from(c.attachments, ref => ref.label), labels);
    assert.equal(c.input.value, 'edited during upload');
    assert.deepEqual([c.input.selectionStart, c.input.selectionEnd], [3, 6]);
    assert.equal(stored().text, 'edited during upload');
    assert.deepEqual(Array.from(stored().refs, ref => ref.label), labels);
  });
});

test('a partially uploaded batch never commits to its old scope after a switch', async t => {
  for (const change of ['session', 'host', 'workspace', 'disposed']) for (const failure of [false, true]) await t.test(`${change}/${failure ? 'failure' : 'success'}`, async () => {
    const { c, context, switchSession } = fixture(), second = deferred(), secondStarted = deferred(); let calls = 0;
    c.input.value = 'old scope draft'; c.saveDraft();
    const oldKey = c.draftStoreKey, oldID = c.draftID;
    c.api.upload = () => {
      if (++calls === 1) return Promise.resolve([{ path: '/private/old-a.txt' }]);
      secondStarted.resolve(); return second.promise;
    };
    const uploading = c.addFiles([file('old-a.txt'), file('old-b.txt')]);
    await secondStarted.promise;
    if (change === 'session') await switchSession();
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'disposed') c.disposed = true;
    c.input.value = 'new scope draft'; c.input.setSelectionRange(2, 5); c.notice.textContent = 'current scope notice';
    if (failure) second.reject(Error('old second file refused')); else second.resolve([{ path: '/private/old-b.txt' }]);
    await uploading;
    assert.equal(c.notice.textContent, 'current scope notice');
    assert.equal(c.attachments.length, 0);
    assert.equal(c.input.value, 'new scope draft');
    assert.deepEqual([c.input.selectionStart, c.input.selectionEnd], [2, 5]);
    const oldDraft = loadDrafts(context.window.localStorage, oldKey).get(oldID);
    assert.equal(oldDraft.text, 'old scope draft');
    assert.deepEqual(Array.from(oldDraft.refs, ref => ref.label), []);
  });
});

test('late replies cannot acknowledge or overwrite the next native session question', async t => {
  for (const change of ['session', 'host', 'workspace', 'disposed', 'question']) for (const failure of [false, true]) await t.test(`${change}/${failure ? 'failure' : 'success'}`, async () => {
    const { c, cards, button, answered, switchSession, bindRun } = fixture(), reply = deferred();
    bindRun();
    cards.set('old-run', { state: 'waiting', ask: { questionID: 'old-question', text: 'Old?', options: ['Continue'] } });
    c.api.replyAgent = () => reply.promise;
    c.renderQuestion(); const oldButton = button();
    const answering = oldButton.attrs.onclick({ currentTarget: oldButton });
    if (change === 'session') {
      c.p.agent = { run: 'new-run' };
      cards.set('new-run', { state: 'waiting', ask: { questionID: 'new-question', text: 'New?', options: ['Continue'] } });
      await switchSession();
    }
    if (change === 'host') c.p.hostID = 'other';
    if (change === 'workspace') c.p.ws = 'other';
    if (change === 'disposed') c.disposed = true;
    if (change === 'question') {
      cards.get('old-run').ask = { questionID: 'new-question', text: 'New?', options: ['Continue'] };
      c.renderQuestion();
    }
    c.notice.textContent = 'current question notice';
    if (failure) reply.reject(Error('old reply failure')); else reply.resolve({ status: 'sent', id: 'old-question' });
    await answering;
    assert.equal(c.notice.textContent, 'current question notice'); assert.ok(!c.answeredQuestion);
    assert.equal(answered.length, 0);
    if (change === 'session' || change === 'question') assert.equal(button().disabled, false);
  });
});

test('unboundWritable Codex run change or exit resets pending uploads and interrupt busy state cleanly', async () => {
  const { c } = fixture();
  c.identity = null;
  c.identityKey = null;
  c.p.info = { alive: true };
  c.p.agent = { run: 'run-a', engine: 'codex' };
  c.unboundWritable = { engine: 'codex', run: 'run-a' };
  c.waiting = false;
  c.input.value = 'codex draft';
  c.input.disabled = false;
  c.updateComposer();

  const upload = deferred();
  const interruptA = deferred();
  c.api.upload = () => upload.promise;
  c.api.interruptAgent = () => interruptA.promise;

  const uploading = c.addFiles([file('pending.txt')]);
  const interrupting = c.interrupt();
  assert.equal(c.uploading, 1);
  assert.equal(c.sendBtn.disabled, true);
  assert.equal(c.stopBtn.disabled, true);

  // Switch run while still in unboundWritable state (before native JSONL identity exists)
  c.p.agent = { run: 'run-b', engine: 'codex' };
  c.syncRun();
  assert.equal(c.uploading, 0);
  assert.equal(c.stopBtn.disabled, false);

  // Re-enter unboundWritable on run-b and start a fresh interrupt; old interruptA settling must NOT re-enable stopBtn!
  c.applyWaitingPage({ writable: true, engine: 'codex', run: 'run-b', waiting: '' });
  c.input.value = 'run-b draft';
  c.updateComposer();
  assert.equal(c.sendBtn.disabled, false);
  assert.equal(c.attachBtn.disabled, false);

  const interruptB = deferred();
  c.api.interruptAgent = () => interruptB.promise;
  const interruptingB = c.interrupt();
  assert.equal(c.stopBtn.disabled, true);

  upload.resolve([{ path: '/private/pending.txt' }]);
  interruptA.resolve({ sent: true, stopped: true });
  await Promise.all([uploading, interrupting]);
  assert.equal(c.uploading, 0);
  assert.equal(c.stopBtn.disabled, true, 'stale interrupt from run-a must not re-enable run-b stopBtn');

  interruptB.resolve({ sent: true, stopped: true });
  await interruptingB;
  assert.equal(c.stopBtn.disabled, false);

  // Also verify dead terminal teardown from unboundWritable clears pending upload state
  const uploadDead = deferred();
  c.api.upload = () => uploadDead.promise;
  const deadUploading = c.addFiles([file('dead.txt')]);
  assert.equal(c.uploading, 1);
  c.p.info = { alive: false, exitCode: 0 };
  c.applyWaitingPage({ alive: false, exited: true, exitCode: 0, waiting: '' });
  assert.equal(c.uploading, 0);
  uploadDead.resolve([{ path: '/private/dead.txt' }]);
  await deadUploading;
  assert.equal(c.uploading, 0);
});

test('identical questions after session switch or invalidation get fresh actions; stale actions send nothing', async () => {
  const { c, cards, button, switchSession, bindRun } = fixture(); let calls = 0;
  bindRun('run');
  cards.set('run', { state: 'waiting', ask: { questionID: 'same-question', text: 'Same?', options: ['Continue'] } });
  c.api.replyAgent = async () => { calls++; return { status: 'sent', id: 'same-question' }; };
  c.renderQuestion(); const oldButton = button();
  await switchSession(); const currentButton = button(); assert.notEqual(currentButton, oldButton);
  await oldButton.attrs.onclick({ currentTarget: oldButton }); assert.equal(calls, 0);
  c.invalidateSession(); await switchSession('two'); const reboundButton = button();
  assert.notEqual(reboundButton, currentButton);
  await currentButton.attrs.onclick({ currentTarget: currentButton }); assert.equal(calls, 0);
  await reboundButton.attrs.onclick({ currentTarget: reboundButton }); assert.equal(calls, 1); assert.equal(c.answeredQuestion, 'same-question');
});

test('current-session reply and upload failures still show actionable errors', async () => {
  const { c, cards, button, answered, bindRun } = fixture();
  c.api.interruptTerminal = async () => { throw Error('current interrupt failure'); };
  await c.interrupt(); assert.equal(c.stopBtn.disabled, false); assert.match(c.notice.textContent, /current interrupt failure/);
  c.api.upload = async () => { throw Error('current upload failure'); };
  await c.addFiles([file('current.txt')]); assert.equal(c.uploading, 0); assert.match(c.notice.textContent, /current upload failure/);
  bindRun('run');
  cards.set('run', { state: 'waiting', ask: { questionID: 'question', text: 'Continue?', options: ['Continue'] } });
  c.api.replyAgent = async () => { throw Error('current reply failure'); };
  c.renderQuestion(); let btn = button(); await btn.attrs.onclick({ currentTarget: btn });
  assert.match(c.notice.textContent, /current reply failure/); assert.equal(btn.disabled, false);
  c.api.replyAgent = async () => ({ status: 'sent', id: 'question' });
  btn = button(); await btn.attrs.onclick({ currentTarget: btn });
  assert.equal(c.answeredQuestion, 'question'); assert.deepEqual(answered, [['run', 'question', 'host']]);
});

test('a canceled upload clears its own progress through A→B→A without a replacement notice', async t => {
  for (const failure of [false, true]) await t.test(failure ? 'failure' : 'success', async () => {
    const { c, switchSession, stored } = fixture(), old = deferred();
    c.api.upload = () => old.promise;
    const uploading = c.addFiles([file('old.txt')]);
    assert.equal(c.notice.textContent, '正在上传附件…'); assert.equal(c.uploading, 1);
    await switchSession('two');
    assert.equal(c.notice.textContent, ''); assert.equal(c.uploading, 0); assert.equal(c.attachBtn.disabled, false);
    await switchSession('one');
    assert.equal(c.notice.textContent, ''); assert.equal(c.input.value, 'private draft'); assert.equal(c.sendBtn.disabled, false);
    const selection = [c.input.selectionStart, c.input.selectionEnd];
    if (failure) old.reject(Error('old upload failure')); else old.resolve([{ path: '/private/old.txt' }]);
    await uploading;
    assert.equal(c.notice.textContent, ''); assert.equal(c.uploading, 0); assert.equal(c.attachments.length, 0);
    assert.equal(stored().text, 'private draft'); assert.equal(c.sendBtn.disabled, false);
    assert.deepEqual([c.input.selectionStart, c.input.selectionEnd], selection);
  });
});

test('session invalidation clears only the still-owned upload progress and preserves unrelated notices', async t => {
  for (const notice of [null, '引用已加入草稿', '读取审批卡失败：private refusal']) await t.test(notice || 'upload progress', async () => {
    const { c, switchSession } = fixture(), upload = deferred();
    c.api.upload = () => upload.promise;
    const uploading = c.addFiles([file('old.txt')]);
    if (notice) c.notice.textContent = notice;
    c.invalidateSession();
    assert.equal(c.notice.textContent, notice || ''); assert.equal(c.uploading, 0);
    await switchSession(); upload.resolve([{ path: '/private/old.txt' }]); await uploading;
    assert.equal(c.notice.textContent, notice || ''); assert.equal(c.attachments.length, 0);
  });
});

test('run-only update releases old interrupt state, reloads identity, and isolates both response orders', async t => {
  for (const oldFirst of [false, true]) await t.test(oldFirst ? 'old first' : 'new first', async () => {
    const { c, cards, bindRun, switchSession, events } = fixture(), old = deferred(), current = deferred(), requests = [];
    bindRun(); c.active = true; c.mode = 'history';
    cards.set('old-run', { state: 'working' }); cards.set('new-run', { state: 'working' });
    c.api.interruptAgent = run => { requests.push(run); return run === 'old-run' ? old.promise : current.promise; };
    const first = c.interrupt(); assert.equal(c.stopBtn.disabled, true);
    c.p.agent = { run: 'new-run', engine: 'claude' }; c.update();
    assert.equal(c.identity, null); assert.equal(c.mode, 'latest'); assert.equal(c.stopBtn.disabled, false);
    assert.equal(c.input.disabled, true); assert.equal(c.notice.textContent, '');
    // Neither a click nor an upload can target old-run while native identity is pending.
    await c.interrupt(); assert.deepEqual(requests, ['old-run']);
    await switchSession();
    const second = c.interrupt(); assert.equal(c.stopBtn.disabled, true); assert.deepEqual(requests, ['old-run', 'new-run']);
    if (oldFirst) {
      old.resolve({ sent: true, stopped: true }); await first;
      assert.equal(c.stopBtn.disabled, true); assert.equal(c.notice.textContent, '');
      assert.equal(events.filter(([name]) => name === 'agents-changed').length, 0);
    }
    current.resolve({ sent: true }); await second; const notice = c.notice.textContent;
    if (!oldFirst) { old.resolve({ sent: true, stopped: true }); await first; }
    assert.equal(c.stopBtn.disabled, false); assert.equal(c.notice.textContent, notice);
    assert.equal(events.filter(([name]) => name === 'agents-changed').length, 1);
  });
});

test('run-only interrupt responses are discarded even if the pane update has not rendered yet', async t => {
  for (const failure of [false, true]) await t.test(failure ? 'failure' : 'success', async () => {
    const { c, bindRun, events } = fixture(), old = deferred();
    bindRun(); c.api.interruptAgent = () => old.promise;
    const interrupting = c.interrupt();
    c.p.agent = { run: 'new-run', engine: 'claude' }; c.notice.textContent = 'new run notice';
    if (failure) old.reject(Error('old interrupt failure')); else old.resolve({ sent: true, stopped: true });
    await interrupting;
    assert.equal(c.identity, null); assert.equal(c.stopBtn.disabled, false); assert.equal(c.notice.textContent, 'new run notice');
    assert.equal(events.filter(([name]) => name === 'agents-changed').length, 0);
  });
});

test('run-only upload rebind clears real progress, rejects premature uploads and keeps current counters independent', async t => {
  for (const oldFirst of [false, true]) await t.test(oldFirst ? 'old first' : 'new first', async () => {
    const { c, cards, bindRun, switchSession, stored } = fixture(), old = deferred(), current = deferred(); let uploads = 0;
    bindRun(); c.active = true;
    cards.set('new-run', { state: 'working' });
    c.api.upload = () => ++uploads === 1 ? old.promise : current.promise;
    const first = c.addFiles([file('old.txt')]);
    assert.equal(c.notice.textContent, '正在上传附件…');
    c.p.agent = { run: 'new-run', engine: 'claude' }; c.update();
    assert.equal(c.identity, null); assert.equal(c.uploading, 0); assert.equal(c.notice.textContent, '');
    await c.addFiles([file('premature.txt')]); assert.equal(uploads, 1);
    assert.match(c.notice.textContent, /等待会话身份/);
    await switchSession(); c.input.value = 'new run draft'; c.input.setSelectionRange(2, 6);
    const second = c.addFiles([file('new.txt')]); assert.equal(c.uploading, 1);
    if (oldFirst) {
      old.resolve([{ path: '/private/old.txt' }]); await first;
      assert.equal(c.uploading, 1); assert.equal(c.notice.textContent, '正在上传附件…');
    }
    current.resolve([{ path: '/private/new.txt' }]); await second; const notice = c.notice.textContent;
    if (!oldFirst) { old.resolve([{ path: '/private/old.txt' }]); await first; }
    assert.equal(c.notice.textContent, notice); assert.equal(c.uploading, 0); assert.equal(c.sendBtn.disabled, false);
    assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['new.txt']); assert.equal(stored().text, 'new run draft');
    assert.equal(c.input.selectionStart, 2); assert.equal(c.input.selectionEnd, 6);
  });
});

test('run-only question rebind ignores old reply completion and keeps the new run answerable', async t => {
  for (const failure of [false, true]) await t.test(failure ? 'old failure' : 'old success', async () => {
    const { c, cards, bindRun, button, answered } = fixture(), old = deferred();
    bindRun(); c.active = true;
    const ask = { questionID: 'shared-question', text: 'Continue?', options: ['Continue'] };
    cards.set('old-run', { state: 'waiting', ask }); cards.set('new-run', { state: 'waiting', ask: { ...ask } });
    c.api.replyAgent = run => run === 'old-run' ? old.promise : Promise.resolve({ status: 'sent', id: 'shared-question' });
    c.renderQuestion(); const oldButton = button(), replying = oldButton.attrs.onclick({ currentTarget: oldButton });
    c.p.agent = { run: 'new-run', engine: 'claude' }; c.update();
    assert.equal(c.identity, null); assert.equal(c.answeredQuestion, null);
    const currentButton = button(); assert.ok(currentButton); assert.equal(currentButton.disabled, false);
    if (failure) old.reject(Error('old reply failure')); else old.resolve({ status: 'sent', id: 'shared-question' });
    await replying;
    assert.equal(c.notice.textContent, ''); assert.equal(c.answeredQuestion, null); assert.equal(answered.length, 0);
    await oldButton.attrs.onclick({ currentTarget: oldButton }); assert.equal(answered.length, 0);
    await currentButton.attrs.onclick({ currentTarget: currentButton });
    assert.deepEqual(answered, [['new-run', 'shared-question', 'host']]);
  });
});

test('a completed old-run reply does not suppress an identical question after a run-only update', async () => {
  const { c, cards, bindRun, button, answered } = fixture();
  bindRun(); c.active = true;
  const ask = { questionID: 'shared-question', text: 'Continue?', options: ['Continue'] };
  cards.set('old-run', { state: 'waiting', ask }); cards.set('new-run', { state: 'waiting', ask: { ...ask } });
  c.api.replyAgent = async () => ({ status: 'sent', id: 'shared-question' });
  c.renderQuestion(); const oldButton = button(); await oldButton.attrs.onclick({ currentTarget: oldButton });
  assert.equal(c.answeredQuestion, 'shared-question'); assert.deepEqual(answered, [['old-run', 'shared-question', 'host']]);
  c.p.agent = { run: 'new-run', engine: 'claude' }; c.update();
  assert.equal(c.answeredQuestion, null); assert.ok(button()); assert.equal(button().disabled, false);
  const currentButton = button(); await currentButton.attrs.onclick({ currentTarget: currentButton });
  assert.deepEqual(answered, [['old-run', 'shared-question', 'host'], ['new-run', 'shared-question', 'host']]);
});

const navigationSource = fs.readFileSync(new URL('../../js/agent-chat-navigation.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
function navigationFixture() {
  const f = fixture(), { c, context } = f;
  const document = context.document;
  Object.assign(c.input, { isConnected: true, focus() { document.activeElement = this; }, select() {} });
  c.el = { contains: node => node === c.input }; document.activeElement = c.input;
  vm.runInNewContext(`${navigationSource}\nglobalThis.ChatNavigation = ChatNavigation;`, context);
  const n = Object.create(context.ChatNavigation.prototype);
  Object.assign(n, { chat: c, window: new ChatWindow(), seq: 0, mode: 'search', panel: { hidden: false }, query: { value: 'old' }, rows: element(),
    status: element(), retry: element(), prev: element(), next: element(), older: element(), newer: element(), searchBtn: element(), outlineBtn: element() });
  c.navigation = n; c.active = c.visible = true;
  // Keep poll timers deterministic. The real load/cancel paths still run.
  c.schedulePoll = () => {};
  return { ...f, n, document };
}
const page = (identity, id) => ({ identity, items: [{ id, offset: 0, type: 'message', role: 'user', text: id }], start: 0, end: 100, size: 100 });

test('paused search resumes with a newer request; reverse arrival never replaces its results or focus snapshot', async () => {
  const { c, n, document } = navigationFixture(), old = deferred(), current = deferred();
  const identity = c.identity; let calls = 0;
  c.api.terminalChatNavigation = () => ++calls === 1 ? old.promise : current.promise;
  n.rememberFocus(); const first = n.load('latest');
  const controller = n.controller;
  n.pause(); assert.equal(controller.signal.aborted, true); assert.equal(n.rows.children.length, 0);
  n.query.value = 'current'; c.visible = true;
  n.resume(); const second = n.controller;
  current.resolve(page(identity, 'current')); await current.promise; await Promise.resolve();
  old.resolve(page(identity, 'old')); await first;
  assert.equal(calls, 2); assert.equal(second.signal.aborted, false); assert.equal(n.loading, false);
  assert.deepEqual(Array.from(n.window.visible, item => item.id), ['current']); assert.equal(n.rows.children[0].dataset.id, 'current');
  document.activeElement = null; n.close(true);
  assert.equal(document.activeElement, c.input); assert.equal(c.input.value, 'private draft');
  assert.equal(c.input.selectionStart, 2); assert.equal(c.input.selectionEnd, 7);
});

test('a native rebind clears old search and history requests even when their transports ignore abort', async () => {
  const { c, n, switchSession } = navigationFixture(), search = deferred(), history = deferred();
  const identity = c.identity, readCurrent = c.api.terminalChat;
  c.api.terminalChatNavigation = () => search.promise;
  c.api.terminalChat = (id, q = {}) => 'around' in q ? history.promise : readCurrent(id, q);
  const searching = n.load('latest'), locating = c.locateMessage({ id: 'old-history', offset: 0 });
  await switchSession(); c.input.value = 'new session draft'; c.input.setSelectionRange(3, 8);
  search.resolve(page(identity, 'old-search')); history.resolve(page(identity, 'old-history'));
  await Promise.all([searching, locating]);
  assert.equal(c.identity.session, 'two'); assert.equal(n.rows.children.length, 0); assert.equal(n.panel.hidden, true);
  assert.equal(c.items.size, 0); assert.equal(c.input.value, 'new session draft');
  assert.equal(c.input.selectionStart, 3); assert.equal(c.input.selectionEnd, 8);
});

test('UX-03/UX-21: AgentChat.send() queries terminalChat with { identity: 1 } and includes result.error when restoring notSent draft', async () => {
  const { c, context } = fixture();
  const chatQueries = [];
  c.api.terminalChat = async (id, q) => { chatQueries.push({ id, q }); return { identity: c.identity }; };
  c.focus = c.poll = () => {};
  context.setChatDelivery(async () => ({ ok: false, notSent: true, error: '当前有权限弹窗待确认' }));
  c.input.value = 'test prompt';
  await c.send();
  assert.equal(chatQueries.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(chatQueries[0])), { id: 'pane', q: { identity: 1 } });
  assert.equal(c.input.value, 'test prompt');
  assert.match(c.notice.textContent, /当前有权限弹窗待确认/);
  assert.match(c.notice.textContent, /原消息已放回输入框/);
});

test('UX-07: preference scoping prevents hijacks across plain shell / engine / run changes while preserving same-Agent reload', () => {
  const { c, context } = fixture();
  const storage = context.window.localStorage;
  const values = new Map();
  storage.getItem = k => values.get(k) ?? null;
  storage.setItem = (k, v) => values.set(k, v);
  storage.removeItem = k => values.delete(k);
  context.chatScope = p => `argo.chat:${p.hostID}:${p.ws}:${p.id}`;
  c.scope = context.chatScope(c.p);
  c.emptyTitle = { textContent: '' };
  let activeCalls = [];
  c.setActive = (active, user = false) => {
    activeCalls.push({ active, user });
    c.active = active;
    if (user) {
      const token = c.preferenceToken();
      c.preferred = active && !!token;
      if (active && token) storage.setItem(c.scope, token);
      else storage.removeItem(c.scope);
    }
  };
  // Managed run-1 enters Chat -> stores chat:run:run-1
  c.p.agent = { run: 'run-1', engine: 'claude' };
  c.setActive(true, true);
  assert.equal(values.get(c.scope), 'chat:run:run-1');

  // Exiting to plain shell (!available) clears preference, deactivates Chat, and invalidates session.
  c.p.agent = null;
  c.p.info.unmanaged = null;
  c.update();
  assert.equal(c.active, false);
  assert.equal(c.preferred, false);
  assert.equal(c.identity, null);
  assert.equal(values.has(c.scope), false);

  // Starting unmanaged claude afterwards does NOT auto-hijack into Chat.
  c.p.info.unmanaged = { engine: 'claude' };
  c.update();
  assert.equal(c.active, false);
  assert.equal(c.emptyTitle.textContent, '与 Claude 开始对话');

  // Entering Chat on unmanaged claude stores chat:unmanaged:claude; switching to codex clears preference, invalidates & updates title.
  c.setActive(true, true);
  assert.equal(values.get(c.scope), 'chat:unmanaged:claude');
  c.identity = { engine: 'claude', session: 's-claude' };
  c.p.info.unmanaged = { engine: 'codex' };
  c.update();
  assert.equal(c.active, false);
  assert.equal(c.identity, null);
  assert.equal(values.has(c.scope), false);
  assert.equal(c.emptyTitle.textContent, '与 Codex 开始对话');

  // Static clearStoredPreference removes stored scope.
  storage.setItem(c.scope, 'chat:run:run-2');
  context.AgentChat.clearStoredPreference(c.p);
  assert.equal(values.has(c.scope), false);
});

test('a temporary loss of identity cannot hide a truncated native transcript', async () => {
  for (const scenario of ['rewritten', 'unchanged', 'different session', 'paged', 'cleared']) {
    const { c } = fixture();
    const identity = c.identity;
    c.end = 100;
    const sent = { id: 'sent', kind: 'delivered', text: 'again', boundaryOffset: 120, status: '已投递', context: { identity } };
    const confirmed = { ...sent, id: 'confirmed', kind: 'native-accepted', confirmed: true };
    c.pending = [sent, confirmed];
    c.api.terminalChat = async () => { throw Object.assign(new Error('unbound'), { status: 409, code: 'session_changed' }); };
    await c.load('tail');
    assert.equal(sent.failed, undefined);
    c.api.terminalChat = async () => ({
      identity: { ...identity, ...(scenario === 'different session' ? { session: 'next' } : {}) },
      start: 0, end: scenario === 'unchanged' ? 100 : 80, items: [],
      newer: scenario === 'paged', cleared: scenario === 'cleared',
    });
    await c.load('latest');
    if (scenario === 'rewritten') assert.match(sent.failed, /记录已变化/);
    else assert.equal(sent.failed, undefined, scenario);
    assert.equal(confirmed.failed, undefined, scenario);
    assert.equal(c.interruptedRead, null);
  }
});

test('UX-07: session_changed / page.waiting / session invalidation never turn settled receipts red; bad_cursor marks only unconfirmed; recovery buttons follow canRetry/canCopyDraft', async () => {
  const { c, context } = fixture();
  const copied = [];
  context.copyText = (text, msg) => copied.push({ text, msg });
  context.capChatReceipts = list => list;
  c.receipts = element(); c.receiptStatus = element(); c.receiptPreview = element(); c.receiptCount = element(); c.receiptList = element();
  c.emptyTitle = { textContent: '' };
  c.focus = c.poll = () => {};
  c.renderPending = context.AgentChat.prototype.renderPending;
  c.syncNodes = (parent, items, make, _upd, _tr, keyOf) => {
    parent.children = items.map(it => {
      const node = make(it);
      node.chatContent = JSON.stringify(keyOf ? keyOf(it) : it);
      return node;
    });
  };

  const origId = c.identity;
  const settled = { id: 'r-settled', text: 'already sent', status: '已送达', context: { identity: origId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  const confirmed = { id: 'r-confirmed', text: 'codex accepted', status: 'Codex 已接收', confirmed: true, context: { identity: origId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  const unknown = { id: 'r-unknown', text: 'maybe sent', status: '接收结果未知', unknown: true, context: { identity: origId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  const inFlight = { id: 'r-inflight', text: 'sending now', context: { identity: origId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  const failedNotSent = { id: 'r-notsent', text: 'failed draft', draft: 'failed draft', attachments: [], failed: '被拒绝', notSent: true, context: { identity: origId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  c.pending = [settled, confirmed, unknown, inFlight, failedNotSent];
  c.sending = new Set([inFlight]);

  // 1. 409 session_changed calls invalidateSession('session'): only in-flight unsettled is marked failed; settled/confirmed/unknown stay green!
  c.api.terminalChat = async () => { throw Object.assign(new Error('changed'), { status: 409, code: 'session_changed' }); };
  await c.load('tail');
  assert.equal(c.identity, null);
  assert.equal(settled.failed, undefined, 'settled receipt must not turn red on session_changed');
  assert.equal(confirmed.failed, undefined, 'confirmed receipt must not turn red on session_changed');
  assert.equal(unknown.failed, undefined, 'unknown receipt must not turn red on session_changed');
  assert.ok(inFlight.failed, 'in-flight unsettled receipt marked failed');
  assert.equal(failedNotSent.failed, '被拒绝', 'existing notSent failure reason preserved');

  // While identity is null, failedNotSent offers 复制待发内容 (not 放回输入框 or 放入当前输入框).
  const buttonsOf = id => {
    const row = c.receiptList.children.find(n => n.dataset?.attempt === id);
    const acts = row?.children?.find(n => n.selector === 'div.chat-receipt-actions');
    return (acts?.children || []).filter(Boolean).map(b => ({ label: b.children?.[0], onclick: b.attrs?.onclick }));
  };
  assert.deepEqual(buttonsOf('r-notsent').map(b => b.label), ['复制待发内容', '移除提示']);
  assert.deepEqual(buttonsOf('r-unknown').map(b => b.label), ['移除提示'], 'unknown never shows recovery buttons');
  assert.deepEqual(buttonsOf('r-inflight').map(b => b.label), ['移除提示'], 'non-notSent failure never shows recovery buttons');

  // 2. New session with same engine (claude) binds: failedNotSent shows 放入当前输入框 + 复制待发内容 (never dead 放回输入框).
  c.api.terminalChat = async () => ({ identity: { engine: 'claude', session: 'two' }, items: [], start: 0, end: 0 });
  await c.load('latest');
  c.input.value = '';
  c.renderPending();
  assert.deepEqual(buttonsOf('r-notsent').map(b => b.label), ['放入当前输入框', '复制待发内容', '移除提示']);
  buttonsOf('r-notsent').find(b => b.label === '放入当前输入框').onclick();
  assert.equal(c.input.value, 'failed draft');
  assert.equal(c.retryIntent, null, '放入当前输入框 clears retryIntent so next send is a new message');

  // Existing-draft protection: refuses to clobber non-empty different draft.
  c.input.value = 'newer user draft';
  buttonsOf('r-notsent').find(b => b.label === '放入当前输入框').onclick();
  assert.equal(c.input.value, 'newer user draft');
  assert.match(c.notice.textContent, /已有新草稿/);

  // 复制待发内容 invokes copyText.
  buttonsOf('r-notsent').find(b => b.label === '复制待发内容').onclick();
  assert.equal(copied.length, 1);
  assert.equal(copied[0].text, 'failed draft');

  // 3. Engine switch to codex hides 放入当前输入框 and keeps 复制待发内容.
  c.api.terminalChat = async () => ({ identity: { engine: 'codex', session: 'three' }, items: [], start: 0, end: 0 });
  await c.load('latest');
  assert.deepEqual(buttonsOf('r-notsent').map(b => b.label), ['复制待发内容', '移除提示']);

  // 4. 409 bad_cursor marks unconfirmed current-session receipt while preserving confirmed native accepted.
  const curId = c.identity;
  const curUnconfirmed = { id: 'r-cur-unconf', text: 'sent', status: '已送达', context: { identity: curId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  const curConfirmed = { id: 'r-cur-conf', text: 'accepted', status: 'Codex 已接收', confirmed: true, context: { identity: curId, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  c.pending = [curUnconfirmed, curConfirmed];
  c.api.terminalChat = async () => { throw Object.assign(new Error('truncated'), { status: 409, code: 'bad_cursor' }); };
  await c.load('tail');
  assert.ok(curUnconfirmed.failed, 'bad_cursor marks unconfirmed current-session receipt');
  assert.equal(curConfirmed.failed, undefined, 'bad_cursor preserves confirmed native accepted receipt');

  // 5. page.waiting clears active identity via session invalidation without failing settled receipts.
  c.api.terminalChat = async () => ({ identity: { engine: 'claude', session: 'four' }, items: [], start: 0, end: 0 });
  await c.load('latest');
  const s4 = { id: 'r-s4', text: 'done', status: '已送达', context: { identity: c.identity, hostID: 'host', ws: 'workspace', terminal: 'pane', run: '' } };
  c.pending = [s4];
  c.api.terminalChat = async () => ({ waiting: '正在等待原生会话记录', items: [] });
  await c.load('tail');
  assert.equal(c.identity, null);
  assert.equal(s4.failed, undefined);
  assert.equal(c.notice.textContent, '正在等待原生会话记录');
});

test('UX-07: ChatNavigation passes session vs cursor reason to invalidateSession on identity mismatch and 409', async () => {
  const { c, n } = navigationFixture();
  const reasons = [];
  c.invalidateSession = (reason) => { reasons.push(reason); c.identity = null; };
  c.poll = () => {};

  c.api.terminalChatNavigation = async () => ({ identity: { engine: 'claude', session: 'other' }, items: [], start: 0, end: 0 });
  await n.load('latest');
  assert.deepEqual(reasons, ['session']);

  c.identity = { engine: 'claude', session: 'one' }; c.identityKey = JSON.stringify(c.identity);
  c.api.terminalChatNavigation = async () => { throw Object.assign(new Error('changed'), { status: 409, code: 'session_changed' }); };
  await n.load('latest');
  assert.deepEqual(reasons, ['session', 'session']);

  c.identity = { engine: 'claude', session: 'one' }; c.identityKey = JSON.stringify(c.identity);
  c.api.terminalChatNavigation = async () => { throw Object.assign(new Error('bad cursor'), { status: 409, code: 'bad_cursor' }); };
  await n.load('latest');
  assert.deepEqual(reasons, ['session', 'session', 'cursor']);
});

test('chat-question-double-reply-and-unknown: sibling lock, onDispatch freshness, post-dispatch unknown/null receipt, and notSent retryability', async () => {
  const { c, context, cards, answered, bindRun } = fixture();
  bindRun('run');
  const ask = { questionID: 'q-race', text: 'Proceed?', options: ['Yes', 'No'] };
  cards.set('run', { state: 'waiting', ask });

  // 1. Clicking one option disables ALL option buttons + reply button, sets free.readOnly (NOT disabled), and blocks sibling clicks.
  let pending = deferred();
  const calls = [];
  c.api.replyAgent = (run, body, opts) => { calls.push({ run, body, opts }); return pending.promise; };
  c.renderQuestion();
  const cardEl = () => c.cards.children[0];
  const optBtns = () => cardEl().children.filter(n => n?.selector === 'button.btn.sm' && (n.children.includes('Yes') || n.children.includes('No')));
  const replyBtn = () => cardEl().children.find(n => n?.selector === 'button.btn.sm' && n.children.includes('回复'));
  const freeInput = () => cardEl().children.find(n => n?.selector === 'input.text');

  const [yesBtn, noBtn] = optBtns();
  const rBtn = replyBtn();
  const free = freeInput();
  const firstReply = yesBtn.attrs.onclick();
  assert.equal(yesBtn.disabled, true);
  assert.equal(noBtn.disabled, true, 'sibling option button locked while in flight');
  assert.equal(rBtn.disabled, true, 'reply button locked while in flight');
  assert.equal(free.readOnly, true, 'free input uses readOnly instead of disabled');
  assert.equal(free.disabled, false, 'free input stays enabled to avoid focus blur');

  // Sibling click while pending does NOT send a second replyAgent request.
  await noBtn.attrs.onclick();
  assert.equal(calls.length, 1);

  // Definite notSent refusal after onDispatch unlocks all controls for retry.
  calls[0].opts.onDispatch();
  pending.reject(Object.assign(new Error('question expired'), { notSent: true }));
  await firstReply;
  assert.equal(c.notice.textContent, '回答未发送：question expired');
  assert.equal(c.unknownQuestion, undefined);
  assert.equal(yesBtn.disabled, false);
  assert.equal(noBtn.disabled, false);
  assert.equal(rBtn.disabled, false);
  assert.equal(free.readOnly, false);

  // 2. onDispatch rejects with notSent:true when activeHostID switches before dispatch (during waitLink).
  let currentHost = 'host';
  context.activeHostID = () => currentHost;
  pending = deferred();
  c.api.replyAgent = async (run, body, opts) => {
    calls.push({ run, body, opts });
    await pending.promise;
    opts.onDispatch();
    return { status: 'sent', id: 'q-race' };
  };
  const switchedReply = yesBtn.attrs.onclick();
  currentHost = 'other-host';
  pending.resolve();
  await switchedReply;
  assert.match(c.notice.textContent, /回答未发送：/);
  assert.equal(answered.length, 0);
  assert.equal(yesBtn.disabled, false);
  currentHost = 'host';

  // 3. Post-dispatch unknown error (or null receipt) sets unknownQuestion, shows UNKNOWN_DELIVERY_MESSAGE, hides reply controls across re-renders, and never calls questionAnswered().
  c.api.replyAgent = async (run, body, opts) => {
    opts.onDispatch();
    return null;
  };
  await noBtn.attrs.onclick();
  assert.equal(c.unknownQuestion, 'q-race');
  assert.equal(c.notice.textContent, UNKNOWN_DELIVERY_MESSAGE);
  assert.equal(answered.length, 0, 'unknown delivery must not mark questionAnswered');
  assert.equal(optBtns().length, 0, 'reply options hidden once unknown');
  assert.equal(replyBtn(), undefined, 'reply button hidden once unknown');
  assert.ok(cardEl().children.some(n => n?.selector === 'p' && n.children.includes(UNKNOWN_DELIVERY_MESSAGE)));

  // Re-rendering the same waiting question preserves the unknown delivery state.
  c.askKey = null;
  c.renderQuestion();
  assert.equal(optBtns().length, 0);
  assert.ok(cardEl().children.some(n => n?.selector === 'p' && n.children.includes(UNKNOWN_DELIVERY_MESSAGE)));

  // resetSessionActions clears unknownQuestion so a fresh session is answerable.
  c.resetSessionActions();
  assert.equal(c.unknownQuestion, null);
  c.renderQuestion();
  assert.equal(optBtns().length, 2);

  // Post-dispatch transport error without notSent (or mayHaveBeenDelivered) also enters unknown state.
  c.api.replyAgent = async (_run, _body, opts) => {
    opts.onDispatch();
    throw new Error('connection dropped');
  };
  await optBtns()[0].attrs.onclick();
  assert.equal(c.unknownQuestion, 'q-race');
  assert.equal(c.notice.textContent, UNKNOWN_DELIVERY_MESSAGE);
  assert.equal(answered.length, 0);
  assert.equal(optBtns().length, 0);
});
