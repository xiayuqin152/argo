import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/delivery-model.js';
import { capChatReceipts, chatReceiptStatus } from '../../js/agent-chat-model.js';
import { deliverEach, sendSummary } from '../../js/multisend-model.js';
import { noteResult } from '../../js/leave-model.js';

const listeners = [];
globalThis.window = { addEventListener: (name, fn) => { if (name === 'loom:native') listeners.push(fn); }, loomNative: {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible' };
const { createApi, apiFor } = await import('../../js/api.js');
const { setActiveHost, setPageHost, setHostDirectory } = await import('../../js/host-client.js');
const link = await import('../../js/link.js');
setPageHost('self'); setActiveHost('self'); setHostDirectory([]); link.initLink();
const native = state => { for (const fn of listeners) fn({ detail: { type: 'connection', state } }); };
const tick = () => new Promise(setImmediate);
const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const response = (value, status = 200) => new Response(JSON.stringify(value), { status });
const identity = { run: 'private-run', engine: 'claude', session: 'private-session' };
const body = 'private dispatch fixture';
const delivered = { delivered: true, item: { id: 'private-item', text: body, target: identity }, queue: { items: [] } };
function fixture(fetch) {
  const calls = [];
  const api = createApi({ hostID: 'self', async fetch(path, init) { calls.push({ path, ...init }); return fetch(path, init); } });
  return { api, calls };
}
test('cancel carries the selected session, permission and menu in one idempotent request', async () => {
  const { api, calls } = fixture(() => response({ sent: true }));
  const dialog = { target: identity, questionID: 'approval', agent: 'child', fingerprint: 'menu' };
  await api.cancelTerminalDialog('private-terminal', dialog, { attempt: 'cancel-once' });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].path, '/api/terminals/private-terminal/cancel-dialog');
  assert.deepEqual(JSON.parse(calls[0].body), dialog);
  assert.equal(calls[0].headers['X-Loom-Attempt'], 'cancel-once');
});

function createDeliver(api) {
  const source = read('delivery.js'), a = source.indexOf('export async function deliver('), b = source.indexOf('// Where a target Agent', a);
  return vm.runInNewContext(`${source.slice(a, b).replace('export ', '')}; deliver`, {
    M, app: { terms: new Map(), agents: new Map(), ui: {} }, apiFor: () => api, activeHostID: () => 'self',
    paneOf: () => ({ info: {} }), confirmHanded: async () => true, agentName: () => 'Private Agent',
    setQueued() {}, toast() {}, toastError() {}, errorLine: e => e.message, focusTerminal() {},
  });
}
const productionDeliver = (api, valid = () => true) => createDeliver(api)({ terminal: 'private-terminal', target: identity, text: body, submit: true, focus: false, hostID: 'self', attempt: 'private-attempt', valid });

for (const [name, fetch, status] of [
  ['abort after dispatch', async () => { throw new DOMException('private late abort', 'AbortError'); }, 0],
  ['disconnect', async () => { throw new TypeError('private disconnect'); }, 0],
  ['200 body abort', async () => ({ ok: true, status: 200, text: async () => { throw new DOMException('private body abort', 'AbortError'); } }), 200],
  ['invalid JSON', async () => new Response('private non JSON', { status: 200 }), 200],
  ['empty body', async () => new Response('', { status: 200 }), 200],
  ['missing receipt', async () => response({}), 200],
  ['500 after effect', async () => response({ error: 'private receipt save failed', code: 'private_save' }, 500), 500],
  ['409 after paste/noEnter', async () => response({ error: 'private no Enter', code: 'private_held' }, 409), 409],
  ['403 after missing receipt', async () => response({ error: 'private refusal', code: 'private_auth' }, 403), 403],
  ['remote 503 is not a local routing refusal', async () => response({ error: 'private remote routing error', code: 'host_offline' }, 503), 503],
]) test(`${name} is consumed unknown, retains status and never becomes retryable`, async () => {
  const f = fixture(fetch), result = await productionDeliver(f.api);
  assert.equal(result.ok, true); assert.equal(result.unknown, true); assert.equal(result.queued, false);
  assert.equal(result.notSent, undefined); assert.equal(result.status, status);
  assert.equal(result.attempt, 'private-attempt'); assert.equal(result.target, identity);
  assert.match(chatReceiptStatus(result), /未知/);
  const done = new Map(), targets = [{ key: 'private-run' }];
  const all = await deliverEach(done, targets, async () => result);
  await deliverEach(done, targets, () => assert.fail('unknown cannot be replayed'));
  const summary = sendSummary(all, x => x);
  assert.equal(summary.kind, 'unknown'); assert.equal(summary.retry, ''); assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0].headers['X-Loom-Attempt'], 'private-attempt');
  if (status === 503) assert.equal(result.code, 'host_offline');
  else if (status >= 400) assert.match(result.code, /^private_/);
});

test('pre-aborted signal and real local routing reject without dispatch or network', async t => {
  const f = fixture(() => assert.fail('pre-cancelled request must not reach fetch')), ctl = new AbortController(); ctl.abort();
  await assert.rejects(f.api.enqueue(identity.run, { text: body }, { signal: ctl.signal, onDispatch: () => assert.fail('not dispatched') }), e => e.notSent === true && !e.mayHaveBeenDelivered);
  const circular = { text: body }; circular.self = circular;
  await assert.rejects(f.api.enqueue(identity.run, circular), e => e.notSent === true);
  let network = 0;
  t.mock.method(globalThis, 'fetch', () => { network++; assert.fail('unknown host must not reach network'); });
  await assert.rejects(apiFor('private-missing-host').enqueue(identity.run, { text: body }), e => e.notSent === true && e.code === 'host_unknown');
  assert.equal(network, 0); assert.equal(f.calls.length, 0);
});

test('a real pasted receipt remains pasted and never becomes delivered, queued or retryable', async () => {
  const f = fixture(() => response({ delivered: false, pasted: true, note: 'private permission dialog', item: { id: 'pasted-item' } }));
  const result = await productionDeliver(f.api);
  assert.equal(result.ok, true); assert.equal(result.pasted, true); assert.equal(result.unknown, false);
  assert.equal(result.delivered, false); assert.equal(result.queued, false);
  assert.match(chatReceiptStatus(result), /已粘贴/);
  const summary = sendSummary([{ key: identity.run, r: result }], x => x);
  assert.equal(summary.kind, 'pasted'); assert.equal(summary.retry, ''); assert.equal(f.calls.length, 1);
});

test('waiting cancellation is notSent and can be retried; dispatch notification follows recovery', async () => {
  native('unknown');
  const order = [], f = fixture(() => { order.push('fetch'); return response(delivered); });
  const ctl = new AbortController();
  const send = f.api.enqueue(identity.run, { text: body }, { signal: ctl.signal, waitLink: 1000, attempt: 'private-wait', onDispatch: () => order.push('dispatch') });
  await tick(); ctl.abort();
  await assert.rejects(send, e => e.notSent === true);
  assert.deepEqual(order, []); assert.equal(f.calls.length, 0);
  const retry = f.api.enqueue(identity.run, { text: body }, { waitLink: 1000, attempt: 'private-wait', onDispatch: () => order.push('dispatch') });
  await tick(); assert.equal(f.calls.length, 0); native('live');
  assert.equal((await retry).delivered, true); assert.deepEqual(order, ['dispatch', 'fetch']);
  assert.equal(f.calls.length, 1);
});

test('expired link wait and immediate link refusal are proven notSent', async () => {
  native('unknown'); const f = fixture(() => assert.fail('no write while disconnected'));
  try {
    await assert.rejects(f.api.enqueue(identity.run, { text: body }), e => e.notSent === true);
    await assert.rejects(f.api.enqueue(identity.run, { text: body }, { waitLink: 5 }), e => e.notSent === true);
    assert.equal(f.calls.length, 0);
  } finally { native('live'); }
});

test('owner/session change while waiting never rebinds or starts the original POST', async () => {
  native('unknown'); let current = true;
  const f = fixture(() => assert.fail('stale owner cannot dispatch'));
  const source = read('delivery.js'), a = source.indexOf('export async function deliver('), b = source.indexOf('// Where a target Agent', a);
  const deliver = vm.runInNewContext(`${source.slice(a, b).replace('export ', '')}; deliver`, {
    M, app: { terms: new Map(), agents: new Map(), ui: {} }, apiFor: () => f.api, activeHostID: () => 'self',
    paneOf: () => ({ info: {} }), confirmHanded: async () => true, agentName: () => 'Private Agent',
    setQueued() {}, toast() {}, toastError() {}, errorLine: e => e.message,
  });
  const pending = deliver({ terminal: 'private-terminal', target: identity, hostID: 'self', text: body, attempt: 'original-attempt', waitLink: 1000, valid: () => current });
  await tick(); current = false; native('live');
  const result = await pending;
  assert.equal(result.notSent, true); assert.equal(result.ok, false); assert.equal(f.calls.length, 0);
  assert.equal(identity.session, 'private-session');
});

test('mixed native accepted, unknown, pasted and notSent retries only the proven notSent target', async () => {
  const calls = [], done = new Map(), targets = ['accepted', 'unknown', 'pasted', 'notSent'].map(key => ({ key }));
  const send = async ({ key }) => {
    calls.push(key);
    if (key === 'accepted') return { ok: true, item: { native: { state: 'accepted' } } };
    if (key === 'unknown') return { ok: false, unknown: true, error: 'private dropped reply' };
    if (key === 'pasted') return { ok: true, pasted: true };
    return { ok: false, notSent: true, error: 'private local preflight refusal' };
  };
  const all = await deliverEach(done, targets, send), summary = sendSummary(all, x => x);
  assert.equal(summary.retry, '重试 1 个（notSent）'); assert.deepEqual(summary.queued, []);
  assert.match(summary.state, /1 个接收结果未知/); assert.match(summary.state, /1 个已粘贴/);
  await deliverEach(done, targets, send);
  assert.deepEqual(calls, ['accepted', 'unknown', 'pasted', 'notSent', 'notSent']);
  assert.match(noteResult([{ ok: true, unknown: true }]), /接收结果未知/);
  assert.doesNotMatch(noteResult([{ ok: true, unknown: true }]), /排好/);
});

test('manual Agent quickSend preserves unknown and local cancellation without another input path', async () => {
  const f = fixture(() => response({ error: 'private partial input', code: 'private_held' }, 409));
  const source = read('terminals.js'), a = source.indexOf('export async function quickSend('), b = source.indexOf('// Put a non-terminal pane', a);
  const quickSend = vm.runInNewContext(`${source.slice(a, b).replace('export ', '')}; quickSend`, {
    apiFor: () => f.api, activeHostID: () => 'self', paneOf: () => null, toast() {}, toastError() {}, REQUEST_TIMEOUT_MS: 1000,
  });
  const unknown = await quickSend('manual-terminal', body, true, { attempt: 'manual-attempt', target: { engine: 'claude', session: 'manual-session' } });
  assert.equal(unknown.unknown, true); assert.equal(unknown.notSent, false); assert.equal(f.calls.length, 1);
  assert.equal(unknown.code, 'private_held');
  const cancelled = await quickSend('manual-terminal', body, true, { valid: () => false });
  assert.equal(cancelled.notSent, true); assert.equal(cancelled.cancelled, true); assert.equal(f.calls.length, 1);
});

test('HTTP 409 with explicit notSent: true is proven notSent (never unknown) while 409 without notSent stays unknown', async () => {
  const proven = fixture(() => response({ error: 'private pre-write guard', code: 'guard', notSent: true }, 409));
  await assert.rejects(
    proven.api.terminalInput('manual-terminal', { data: body }),
    (e) => e.status === 409 && e.code === 'guard' && e.notSent === true && !e.mayHaveBeenDelivered,
  );
  const deliveredResult = await productionDeliver(proven.api);
  assert.equal(deliveredResult.ok, false);
  assert.equal(deliveredResult.notSent, true);
  assert.equal(M.isDeliveryUnknown(deliveredResult), false);
  assert.equal(deliveredResult.code, 'guard');

  const source = read('terminals.js'), a = source.indexOf('export async function quickSend('), b = source.indexOf('// Put a non-terminal pane', a);
  const quickSend = vm.runInNewContext(`${source.slice(a, b).replace('export ', '')}; quickSend`, {
    apiFor: () => proven.api, activeHostID: () => 'self', paneOf: () => null, toast() {}, toastError() {}, REQUEST_TIMEOUT_MS: 1000,
  });
  const qsResult = await quickSend('manual-terminal', body, true, { attempt: 'manual-prewrite' });
  assert.equal(qsResult.ok, false);
  assert.equal(qsResult.notSent, true);
  assert.equal(qsResult.unknown, false);
  assert.equal(qsResult.code, 'guard');

  // Post-paste 409 omitting notSent stays consumed unknown.
  const ambiguous = fixture(() => response({ error: 'private post-paste guard', code: 'dialog_enter' }, 409));
  await assert.rejects(
    ambiguous.api.terminalInput('manual-terminal', { data: body }),
    (e) => e.status === 409 && e.code === 'dialog_enter' && !e.notSent && e.mayHaveBeenDelivered === true,
  );
  const unknownResult = await productionDeliver(ambiguous.api);
  assert.equal(unknownResult.ok, true);
  assert.equal(unknownResult.unknown, true);
  assert.equal(unknownResult.notSent, undefined);

  // Pre-write 400/401/403/404 with notSent: true are all proven notSent.
  for (const status of [400, 401, 403, 404]) {
    const pre = fixture(() => response({ error: `pre-write ${status}`, notSent: true }, status));
    const res = await productionDeliver(pre.api);
    assert.equal(res.ok, false, `HTTP ${status} with notSent: true fails cleanly`);
    assert.equal(res.notSent, true);
    assert.equal(M.isDeliveryUnknown(res), false);
  }
});

test('manual Agent quickSend keeps a dispatched unknown consumed after its caller becomes stale', async () => {
  let valid = true, dispatches = 0;
  const f = fixture(() => { valid = false; throw new TypeError('fixture lost acknowledgement'); });
  const source = read('terminals.js'), start = source.indexOf('export async function quickSend('), end = source.indexOf('// Put a non-terminal pane', start);
  assert.ok(start >= 0 && end > start);
  const quickSend = vm.runInNewContext(`${source.slice(start, end).replaceAll('export ', '')}; quickSend`, {
    apiFor: () => f.api, activeHostID: () => 'self', paneOf: () => null, REQUEST_TIMEOUT_MS: 1000,
    toast: () => assert.fail('unknown is handled by the caller'), toastError: () => assert.fail('unknown is handled by the caller'),
  });
  const result = await quickSend('manual-terminal', body, true, {
    valid: () => valid, onDispatch: () => { dispatches++; }, attempt: 'original-attempt',
  });
  assert.equal(valid, false);
  assert.equal(dispatches, 1, 'the composed dispatch notification fires exactly once');
  assert.equal(f.calls.length, 1);
  assert.equal(result.unknown, true);
  assert.equal(result.notSent, false);
  assert.equal(result.cancelled, undefined);
});

test('chat retains the original unknown intent and never offers or accepts a stale retry after navigation', async () => {
  const f = fixture(() => response({ error: 'private post-write 409', code: 'held' }, 409));
  const source = read('agent-chat.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const h = (selector = '', ...parts) => {
    const props = parts[0] && typeof parts[0] === 'object' && !parts[0].selector ? parts.shift() : {};
    return { selector, children: parts.filter(x => x != null), dataset: props.dataset || {}, textContent: '', hidden: false };
  };
  const storage = { getItem: () => null, setItem() {} };
  const AgentChat = vm.runInNewContext(`${source}; setChatDelivery(deliver); AgentChat`, {
    window: { localStorage: storage }, document: { querySelector: () => true }, activeHostID: () => 'self',
    cleanText: M.cleanText, loadDrafts: M.loadDrafts, setDraft: M.setDraft, preview: M.preview, capChatReceipts, chatReceiptStatus,
    newAttemptID: () => 'private-attempt', LINK_WAIT_MS: 0, h, deliver: createDeliver(f.api),
  });
  const chat = Object.create(AgentChat.prototype);
  Object.assign(chat, { identity, p: { id: 'private-terminal', hostID: 'self', ws: 'private-ws', agent: { run: identity.run } },
    api: { terminalChat: async () => ({ identity }) }, input: { value: body }, sendBtn: { disabled: false }, attachments: [], pending: [],
    notice: h(), receipts: h(), receiptStatus: h(), receiptPreview: h(), receiptCount: h(), receiptList: h(),
    saveDraft() {}, renderAttachments() {}, resizeInput() {}, bottom() {}, focus() {}, poll() {},
    syncNodes(parent, items, make) { parent.children = items.map(make); } });
  Object.defineProperties(chat, { draftStoreKey: { value: 'private-key' }, draftID: { value: 'private-draft' } });
  await chat.send();
  const pending = chat.pending[0];
  assert.equal(pending.unknown, true); assert.equal(pending.failed, undefined); assert.equal(pending.notSent, false);
  assert.equal(pending.id, 'private-attempt'); assert.equal(pending.text, body); assert.equal(pending.context.identity, identity);
  assert.equal(chat.retryIntent, null); assert.match(chat.receiptStatus.textContent, /未知/);
  const textOf = node => typeof node === 'string' ? node : (node?.children || []).map(textOf).join('');
  assert.doesNotMatch(textOf(chat.receiptList), /放回输入框|重试/);
  chat.retryIntent = pending; chat.input.value = body;
  await chat.send(); assert.equal(f.calls.length, 1, 'unknown never becomes a retry intent');
  chat.identity = { ...identity, session: 'other-session' }; chat.p.ws = 'other-ws';
  await chat.send(); assert.equal(f.calls.length, 1);
  assert.equal(pending.context.identity, identity); assert.equal(pending.context.ws, 'private-ws');
});

test('direct queue consumers retain unknown instead of inviting another send', async () => {
  const f = fixture(() => response({ error: 'private ambiguous rejection', code: 'held' }, 409)), notices = [];
  const section = (file, start, end) => { const source = read(file), a = source.indexOf(start), b = source.indexOf(end, a); assert.ok(a >= 0 && b > a); return source.slice(a, b); };
  const context = { ...M, api: f.api, apiFor: () => f.api, activeHostID: () => 'self', toast: text => notices.push(text), toastError: () => assert.fail('unknown is not definite failure'),
    agentMessage: () => body, cpLabel: () => 'private checkpoint', sending: new Set(), dismissed: new Set(), repaint() {}, limitsLdText: () => body, bus: { emit() {} } };
  const tell = vm.runInNewContext(`${section('checkpoints.js', 'async function tellAgent(', '\nconst cpLabel')}; tellAgent`, context);
  const btn = {}; await tell({ run: identity.run }, {}, {}, btn);
  assert.equal(btn.disabled, true); assert.equal(btn.textContent, '接收结果未知');
  const remind = vm.runInNewContext(`${section('keepfull.js', 'async function remind(', '\nfunction dismiss(')}; remind`, context);
  await remind({ run: identity.run }, { dismissKey: 'private', message: body }); assert.equal(context.dismissed.has('private'), true);
  const tellLead = vm.runInNewContext(`${section('keepfull.js', 'async function tellLead(', '\nteamHeaderExtras')}; tellLead`, context);
  await tellLead({ run: identity.run }, []);
  const resume = vm.runInNewContext(`${section('agents.js', 'async function resumeAfterReset(', '// FT84-01:')}; resumeAfterReset`, context);
  await resume({ run: identity.run }, 1);
  assert.equal(f.calls.length, 4); assert.equal(notices.length, 4);
  for (const text of notices) { assert.match(text, /未知/); assert.doesNotMatch(text, /已排队|已定时|发送失败/); }
});

test('consult result persistence cannot convert an unknown or accepted receipt into a resendable failure', async () => {
  const source = read('consult.js'), a = source.indexOf('  async function deliverOne('), b = source.indexOf('  async function startFollowup(', a);
  for (const outcome of [{ ok: true, unknown: true }, { ok: true, native: { state: 'accepted' }, item: { native: { state: 'accepted' } } }]) {
    let patches = 0, sends = 0;
    const deliverOne = vm.runInNewContext(`${source.slice(a, b)}; deliverOne`, {
      hostApi: { agentAnswer: async () => ({ turns: 0 }) }, patchReply: async () => { if (++patches === 2) throw Error('private record save failed'); },
      deliver: async () => { sends++; return outcome; }, errorLine: e => e.message, UNKNOWN_DELIVERY_MESSAGE: M.UNKNOWN_DELIVERY_MESSAGE, say() {},
    });
    const done = new Map(), targets = [{ key: identity.run }];
    const send = () => deliverOne({}, { run: identity.run }, {}, body);
    const first = await deliverEach(done, targets, send);
    assert.equal(first[0].r.ok, true); assert.equal(first[0].r.recordError, 'private record save failed');
    await deliverEach(done, targets, send); assert.equal(sends, 1);
    assert.equal(sendSummary(first, x => x).retry, '');
  }
});
