import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/delivery-model.js';
import { capChatReceipts, chatReceiptStatus } from '../../js/agent-chat-model.js';
import { deliverEach, sendSummary } from '../../js/multisend-model.js';

globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible' };
const { apiFor } = await import('../../js/api.js');
const { setHostDirectory, setActiveHost } = await import('../../js/host-client.js');
const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const deliverySource = process.env.DELIVERY_UNKNOWN_SOURCE ? fs.readFileSync(process.env.DELIVERY_UNKNOWN_SOURCE, 'utf8') : read('delivery.js');
function section(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section: ${start}`);
  return source.slice(a, b).replace(/^export /gm, '');
}
const UNKNOWN = '接收结果未知 · 请查看原会话';
const identity = { run: 'private-run', engine: 'claude', session: 'private-session' };
const body = 'private fixture message';
const unknownItem = { id: 'private-item', clientID: 'private-attempt', text: body, target: identity, deliveryUnknown: 'private lost PTY ACK' };
const receipt = item => ({ delivered: false, item, queue: { items: [item], later: [], pending: 1, nativeHistory: 0 } });

function fixture(t, response = receipt(unknownItem), status = 200) {
  const requests = [], notices = [], counts = [];
  setHostDirectory([{ id: 'private-host', name: 'Private fixture', kind: 'remote', state: 'online' }]);
  setActiveHost('private-host');
  const api = apiFor('private-host');
  const cancelled = new AbortController();
  if (status === 'notSent') cancelled.abort();
  const deliveryApi = status === 'notSent' ? { ...api, enqueue: (run, payload, options) => api.enqueue(run, payload, { ...options, signal: cancelled.signal }) } : api;
  t.mock.method(globalThis, 'fetch', async (path, init) => {
    requests.push({ path, method: init.method, attempt: new Headers(init.headers).get('X-Loom-Attempt'), body: init.body });
    const value = init.method === 'POST' ? response : path.includes('/chat') ? { identity, items: [] } : { run: identity.run, item: response.item };
    return new Response(JSON.stringify(value), { status: init.method === 'POST' ? status : 200 });
  });
  const deliver = vm.runInNewContext(`${section(deliverySource, 'export async function deliver(', '// Where a target Agent')}; deliver`, {
    M, app: { terms: new Map([['private-terminal', { agent: { run: identity.run } }]]), agents: new Map([[identity.run, { terminal: 'private-terminal' }]]), ui: {} },
    activeHostID: () => 'private-host', apiFor: () => deliveryApi, paneOf: () => ({ info: { cwd: '/private-fixture' } }), targetTerminal: () => null,
    agentName: () => 'Private Agent', confirmHanded: async () => true,
    setQueued: (...args) => counts.push(args), toast: text => notices.push(text), toastError: (_prefix, e) => notices.push(e.message), errorLine: e => e.message,
    focusTerminal: () => assert.fail('fixture must not focus a terminal'),
    quickSend: () => assert.fail('managed delivery must not write a second PTY path'),
    writeTo: () => assert.fail('managed delivery must not echo into a PTY'),
  });
  const send = (options = {}) => deliver({ terminal: 'private-terminal', hostID: 'private-host', target: identity,
    text: body, submit: true, attempt: 'private-attempt', focus: false, ...options });
  return { api, deliver, send, requests, notices, counts, posts: () => requests.filter(r => r.method === 'POST') };
}

test('HTTP 200 ordinary PTY unknown is a separate successful receipt, never queued', async t => {
  const f = fixture(t), result = await f.send();
  assert.equal(result.ok, true);
  assert.equal(result.queued, false, 'an unknown PTY receipt must not claim the message is queued');
  assert.equal(result.unknown, true);
  assert.equal(result.delivered, false);
  assert.equal(result.native, null);
  assert.equal(result.position, 0);
  assert.equal(result.item.clientID, 'private-attempt');
  assert.equal(chatReceiptStatus(result), UNKNOWN);
  assert.equal(f.notices.length, 1);
  assert.match(f.notices[0], /接收结果未知/);
  assert.doesNotMatch(f.notices[0], /已排队/);
  assert.equal(f.posts().length, 1);
  assert.equal(f.posts()[0].attempt, 'private-attempt');
});

for (const [name, response, status, expected] of [
  ['normal queued', receipt({ id: 'pending', text: body }), 200, { queued: true, text: '已排队 · 等待 Agent 接收' }],
  ['native accepted', receipt({ id: 'native', native: { state: 'accepted', note: 'private accepted' } }), 200, { queued: false, text: 'Codex 已接收' }],
  ['native unknown', receipt({ id: 'native', native: { state: 'unknown', note: 'private uncertain' } }), 200, { queued: false, text: UNKNOWN }],
  ['definitive failed', null, 'notSent', { queued: undefined, text: '已取消，没有发送', failed: true }],
]) test(`production delivery and chat retain ${name} semantics`, async t => {
  const f = fixture(t, response, status), result = await f.send({ notify: false });
  assert.equal(result.ok, !expected.failed);
  assert.equal(result.queued, expected.queued);
  assert.equal(!!result.unknown, false);
  assert.equal(chatReceiptStatus(result), expected.text);
  assert.equal(f.posts().length, status === 'notSent' ? 0 : 1);
});

function node(selector = '', ...parts) {
  const props = parts[0] && typeof parts[0] === 'object' && !parts[0].selector ? parts.shift() : {};
  return { selector, props, children: parts.filter(x => x != null), dataset: props.dataset || {}, hidden: false, textContent: '', setAttribute() {} };
}
const textOf = n => typeof n === 'string' ? n : (n?.children || []).map(textOf).join('');
function chatFixture(deliver, api) {
  const storage = { getItem: () => null, setItem() {} };
  const source = read('agent-chat.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const context = { window: { localStorage: storage }, document: { querySelector: () => true },
    activeHostID: () => 'private-host', cleanText: M.cleanText, loadDrafts: M.loadDrafts, setDraft: M.setDraft,
    preview: M.preview, capChatReceipts, chatReceiptStatus, newAttemptID: () => 'private-attempt', LINK_WAIT_MS: 0, h: node };
  const AgentChat = vm.runInNewContext(`${source}; setChatDelivery(deliver); AgentChat`, { ...context, deliver });
  const chat = Object.create(AgentChat.prototype);
  Object.assign(chat, { identity, p: { id: 'private-terminal', hostID: 'private-host', ws: 'private-workspace', agent: { run: identity.run } }, api,
    input: { value: body }, sendBtn: { disabled: false }, attachments: [], pending: [], notice: node(),
    receipts: node(), receiptStatus: node(), receiptPreview: node(), receiptCount: node(), receiptList: node(),
    saveDraft() {}, renderAttachments() {}, resizeInput() {}, bottom() {}, focus() {}, poll() {},
    syncNodes(parent, items, make) { parent.children = items.map(it => make(it)); } });
  Object.defineProperties(chat, { draftStoreKey: { value: 'private-drafts' }, draftID: { value: 'private-draft' } });
  return chat;
}

for (const [name, response, status, expected] of [
  ['queued', receipt({ id: 'pending', text: body }), 200, '已排队 · 等待 Agent 接收'],
  ['native accepted', receipt({ id: 'native', native: { state: 'accepted', note: 'private accepted' } }), 200, 'Codex 已接收'],
  ['native unknown', receipt({ id: 'native', native: { state: 'unknown', note: 'private uncertain' } }), 200, UNKNOWN],
  ['definitive failed', null, 'notSent', '1 条消息需要处理'],
]) test(`real chat render preserves ${name} and its recovery controls`, async t => {
  const f = fixture(t, response, status), chat = chatFixture(f.deliver, f.api);
  await chat.send();
  assert.equal(chat.receiptStatus.textContent, expected);
  assert.equal(f.posts().length, status === 'notSent' ? 0 : 1);
  if (status === 'notSent') {
    assert.equal(chat.pending[0].failed, '已取消，没有发送');
    assert.equal(chat.retryIntent.id, 'private-attempt');
    assert.equal(chat.input.value, body);
    assert.match(textOf(chat.receiptList), /放回输入框/);
  } else {
    assert.equal(chat.pending[0].failed, undefined);
    assert.equal(chat.retryIntent, null);
    assert.equal(chat.input.value, '');
    assert.doesNotMatch(textOf(chat.receiptList), /放回输入框/);
  }
});

test('real chat send/render and same clientID full reads never restore or resend an unknown message', async t => {
  const f = fixture(t), chat = chatFixture(f.deliver, f.api);
  await chat.send();
  assert.equal(chat.receiptStatus.textContent, UNKNOWN);
  assert.equal(chat.pending[0].id, 'private-attempt');
  assert.equal(chat.pending[0].failed, undefined);
  assert.equal(chat.retryIntent, null);
  assert.equal(chat.input.value, '');
  assert.doesNotMatch(textOf(chat.receiptList), /放回输入框|已排队/);
  for (let i = 0; i < 2; i++) {
    const full = await f.api.queueItem(identity.run, unknownItem.id);
    assert.equal(full.item.clientID, chat.pending[0].id);
    assert.equal(full.item.deliveryUnknown, unknownItem.deliveryUnknown);
    chat.renderPending();
  }
  await chat.send(); // Empty composer does not turn the receipt into a retry.
  assert.equal(f.posts().length, 1);
  assert.equal(f.posts()[0].attempt, 'private-attempt');
  assert.equal(f.requests.filter(r => r.path.endsWith('/queue/private-item')).length, 2);
});

test('single composer exposes unknown without retry/withdraw and reuses the completed attempt', async t => {
  const f = fixture(t), state = {}, elements = Object.fromEntries(['last', 'lastTime', 'status', 'lastText', 'lastRef', 'lastQueue', 'lastWithdraw', 'lastRetry', 'lastCancel'].map(key => [key, node()]));
  const render = vm.runInNewContext(`${section(deliverySource, '  function renderLast() {', '\n  function failed(')}; renderLast`, { M, state, ...elements, setTime() {} });
  const attempt = { id: 'private-attempt', at: 1, draft: body, images: [], pins: [], targets: [{ key: identity.run, run: identity.run }], done: new Map(), textFor: () => body };
  state.attempt = attempt;
  const perform = vm.runInNewContext(`${section(deliverySource, '  async function perform(a) {', '\n  // FT59-02:')}; perform`, {
    M, deliver: f.deliver, deliverEach, sendSummary, agentName: x => x, showLast: patch => { state.lastView = { ...state.lastView, ...patch }; render(); },
    writesPaused: () => false, LINK_WAIT_MS: 0, hostID: 'private-host', ws: 'private-workspace', id: 'private-terminal', run: identity.run,
    app: { wsId: 'private-workspace' }, paneOf: () => ({ agent: { run: identity.run }, ws: 'private-workspace' }), currentSendOwner: () => true,
    finishCodeContext() {}, finishPins() {}, addons: [], settleOwnedDraft: () => null, draftOwner: {}, ta: node(),
    failed: message => assert.fail(message), errorLine: e => e.message, focusTerminal: () => assert.fail('unknown must not focus a PTY'),
  });
  await perform(attempt);
  assert.equal(state.lastView.kind, 'unknown');
  assert.equal(elements.status.textContent, UNKNOWN);
  assert.equal(elements.status.dataset.kind, 'warn');
  assert.equal(elements.lastRetry.hidden, true);
  assert.equal(elements.lastWithdraw.hidden, true);
  assert.equal(attempt.item, null);
  await perform(attempt);
  assert.equal(f.posts().length, 1, 'completed unknown targets must never enter retry delivery');
});

test('multi-send separates unknown from queued and retries only a definitive failure', async t => {
  const f = fixture(t), unknown = await f.send({ notify: false });
  const results = { unknown, queued: { ok: true, delivered: false, queued: true, queue: { state: 'working' } }, failed: { ok: false, notSent: true, error: 'private refusal' } };
  const targets = Object.keys(results).map(key => ({ key, run: key })), done = new Map(), calls = [];
  const send = async ({ key }) => { calls.push(key); return results[key]; };
  const all = await deliverEach(done, targets, send), sum = sendSummary(all, x => x);
  assert.equal(sum.rows[0].kind, 'unknown');
  assert.match(sum.rows[0].text, /接收结果未知/);
  assert.doesNotMatch(sum.rows[0].text, /已排队/);
  assert.deepEqual(sum.queued, ['queued']);
  assert.equal(sum.retry, '重试 1 个（failed）');
  assert.match(sum.state, /1 个接收结果未知/);
  assert.match(sum.state, /1 个排队/);
  assert.equal(sendSummary(all.slice(0, 1), x => x).kind, 'unknown');
  await deliverEach(done, targets, send);
  assert.deepEqual(calls, ['unknown', 'queued', 'failed', 'failed']);
  assert.equal(f.posts().length, 1);
});

test('checkpoint and keep-full direct queue callers show ordinary PTY unknown', async t => {
  const f = fixture(t), toasts = [], btn = node();
  const tellAgent = vm.runInNewContext(`${section(read('checkpoints.js'), 'async function tellAgent(', '\nconst cpLabel')}; tellAgent`, {
    ...M, apiFor, activeHostID: () => 'private-host', agentMessage: () => body, cpLabel: () => 'private checkpoint',
    toast: text => toasts.push(text), toastError: (_prefix, e) => assert.fail(e.message),
  });
  await tellAgent({ run: identity.run }, {}, {}, btn);
  assert.equal(btn.textContent, '接收结果未知');
  assert.equal(btn.disabled, true);
  assert.match(toasts.at(-1), /接收结果未知/);
  const keepSource = read('keepfull.js'), context = { ...M, api: f.api, sending: new Set(), dismissed: new Set(), repaint() {}, limitsLdText: () => body,
    toast: text => toasts.push(text), toastError: (_prefix, e) => assert.fail(e.message) };
  const remind = vm.runInNewContext(`${section(keepSource, 'async function remind(', '\nfunction dismiss(')}; remind`, context);
  await remind({ run: identity.run }, { dismissKey: 'private-reminder', message: body });
  assert.match(toasts.at(-1), /接收结果未知/);
  const tellLead = vm.runInNewContext(`${section(keepSource, 'async function tellLead(', '\nteamHeaderExtras')}; tellLead`, context);
  await tellLead({ run: identity.run }, []);
  assert.match(toasts.at(-1), /接收结果未知/);
  assert.equal(f.posts().length, 3, 'one request for each explicitly invoked caller');
});
