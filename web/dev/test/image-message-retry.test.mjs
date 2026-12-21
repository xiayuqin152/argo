// Real Chat send/restore/edit handlers and terminal paste/FIFO callbacks. Only
// DOM, upload and HTTP transport are controlled; no browser or live Agent.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { cleanText, draftKey, loadDrafts, setDraft, isImageType } from '../../js/delivery-model.js';
import { capChatReceipts, chatReceiptStatus } from '../../js/agent-chat-model.js';
import { quoteDraftFits } from '../../js/agent-chat-quote.js';
import { checkFiles, mention, safeForTerminal } from '../../js/drop-format.js';
import { pastedImages, unsupportedImagesText } from '../../js/clip-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import * as M from '../../js/delivery-model.js';
import { orderedInput } from '../../js/inputbatch.js';
import { ApiError, HostError } from '../../js/host-client.js';

const root = process.env.IMAGE_RETRY_SOURCE_ROOT;
const read = name => fs.readFileSync(root ? `${root}/${name}` : new URL(`../../js/${name}`, import.meta.url), 'utf8');
const chatSource = read('agent-chat.js');
const terminalSource = read('terminals.js');
const select = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b);
};
const image = name => new File(['controlled image'], name, { type: 'image/png' });
const deferred = () => {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
};
const turn = () => new Promise(setImmediate);
function element(selector = '', attrs, ...children) {
  if (attrs == null || typeof attrs === 'string' || attrs?.selector || Array.isArray(attrs)) { children.unshift(attrs); attrs = null; }
  return { selector, attrs: attrs || {}, children: children.flat(Infinity).filter(x => x != null), dataset: attrs?.dataset || {},
    value: '', textContent: '', disabled: false, hidden: false, listeners: new Map(),
    addEventListener(name, fn) { this.listeners.set(name, fn); },
    dispatch(name, event = {}) { return this.listeners.get(name)?.(event); },
    replaceChildren(...items) { this.children = items.flat(Infinity); },
    setRangeText(text) { this.value += text; }, setAttribute() {},
    classList: { add() {}, remove() {} },
  };
}
function button(node, label) {
  if (node?.attrs?.onclick && node.children.includes(label)) return node;
  return node?.children?.map(child => button(child, label)).find(Boolean);
}
// Mirrors the existing server contract: method/path scope is represented by
// host + route; only successful accepts are cached, including lost responses.
function transport() {
  const requests = [], accepted = [], outcomes = new Map();
  let lose = 1, refuse = 0;
  return { requests, accepted, lose: n => { lose = n; }, refuse: n => { refuse = n; },
    async send(request) {
      requests.push(request);
      if (refuse-- > 0) return { ok: false, notSent: true, error: 'fixture: refused before accept' };
      const key = `${request.hostID}/${request.route}/${request.attempt}`;
      if (request.attempt && outcomes.has(key)) return { ok: true, queued: true };
      accepted.push(request);
      if (request.attempt) outcomes.set(key, true);
      if (lose-- > 0) return { ok: false, notSent: true, error: 'fixture: response lost after accept' };
      return { ok: true, queued: true };
    },
  };
}
function chat() {
  const wire = transport(), values = new Map();
  const storage = { getItem: key => values.get(key) || null, setItem: (key, value) => values.set(key, value) };
  let host = 'host', next = 0;
  const context = { window: { localStorage: storage }, document: { querySelector: () => true },
    cleanText, draftKey, loadDrafts, setDraft, isImageType, preview: M.preview, capChatReceipts, chatReceiptStatus, quoteDraftFits,
    checkFiles, mention, safeForTerminal, pastedImages, unsupportedImagesText, messageQuote, MAX_CODE_CONTEXTS, FormData, AbortController,
    pasteImageHint: M.pasteImageHint, bus: { emit() {} }, h: element, icon: () => element(),
    activeHostID: () => host, newAttemptID: () => `attempt-${++next}`, LINK_WAIT_MS: 1,
  };
  const source = chatSource.replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function');
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(request => wire.send({ ...request, route: `chat/${request.terminal}/${request.run || ''}` }));
  const c = Object.create(context.AgentChat.prototype);
  Object.assign(c, {
    p: { hostID: 'host', ws: 'workspace', id: 'pane', agent: { run: 'run' }, info: {}, markSeen() {} },
    identity: { engine: 'claude', session: 'one', run: 'run' },
    input: Object.assign(element(), { value: 'inspect this image', selectionStart: 0, selectionEnd: 0 }),
    attachments: [{ label: 'one.png', title: '/uploads/one.png', text: '请用 Read查看图片：@/uploads/one.png' }], pending: [],
    sendBtn: element(), notice: element(), draftWarning: element(), receipts: element(), receiptStatus: element(), receiptPreview: element(), receiptCount: element(), receiptList: element(),
    attachmentList: element(), composer: element(),
    updateComposer() {}, resizeInput() {}, bottom() {}, focus() {}, poll() {},
    syncNodes(parent, items, make) { parent.replaceChildren(...items.map(item => make(item))); },
  });
  c.api = { terminalChat: async () => ({ identity: c.identity }), pasteImage: async () => ({ path: '/uploads/one.png' }) };
  // Bind the actual input listener, so editing away and back exercises intent
  // cancellation at the UI event rather than inferring identity from content.
  const inputLine = chatSource.split('\n').find(line => line.includes("this.input.addEventListener('input',"));
  vm.runInNewContext(`(function () { ${inputLine} })`, context).call(c);
  c.bindAttachments();
  const restore = () => {
    const action = button(c.receiptList, '放回输入框');
    assert.ok(action, 'the real failed receipt exposes restore');
    action.attrs.onclick();
  };
  return { c, wire, restore, host: value => { host = value; },
    edit(text) { c.input.value = text; c.input.dispatch('input'); },
  };
}
test('clipboard feedback: Chat mixed files retain text and attachment order and report skips after upload', async () => {
  const f = chat(), c = f.c, uploads = [], gate = deferred();
  c.attachments = []; c.input.value = 'draft ';
  c.api.pasteImage = async file => { uploads.push(file.name); await gate.promise; return { path: `/uploads/${file.name}` }; };
  let done;
  const add = c.addFiles.bind(c);
  c.addFiles = (...args) => { done = add(...args); return done; };
  c.input.dispatch('paste', {
    clipboardData: { files: [image('first.png'), new File(['tiff'], 'lost.tiff', { type: 'image/tiff' }), image('last.png')], getData: () => 'keep text' },
    preventDefault() {}, stopPropagation() {},
  });
  assert.equal(c.input.value, 'draft keep text');
  gate.resolve(); await done;
  assert.deepEqual(uploads, ['first.png', 'last.png']);
  assert.deepEqual(c.attachments.map(it => it.label), ['first.png', 'last.png']);
  assert.match(c.notice.textContent, /1.*不支持|不支持.*1/);
  assert.match(c.notice.textContent, /点击发送/);
  assert.equal(f.wire.requests.length, 0);
});

test('clipboard feedback: Chat upload failure retains the draft and its skipped-image warning', async () => {
  const f = chat(), c = f.c, old = [...c.attachments];
  c.api.pasteImage = async () => { throw Error('fixture upload refused'); };
  let done;
  const add = c.addFiles.bind(c);
  c.addFiles = (...args) => { done = add(...args); return done; };
  c.input.dispatch('paste', {
    clipboardData: { files: [image('first.png'), new File(['tiff'], 'lost.tiff', { type: 'image/tiff' })], getData: () => 'extra' },
    preventDefault() {}, stopPropagation() {},
  });
  await done;
  assert.equal(c.input.value, 'inspect this imageextra');
  assert.deepEqual(c.attachments, old);
  assert.match(c.notice.textContent, /fixture upload refused/);
  assert.match(c.notice.textContent, /1.*不支持|不支持.*1/);
  assert.equal(c.uploading, 0);
  assert.equal(f.wire.requests.length, 0);
});

test('clipboard feedback: Chat plain text, empty paste and unsupported text alternatives remain quiet', () => {
  for (const files of [[], [new File(['tiff'], 'alternative.tiff', { type: 'image/tiff' })]]) {
    for (const text of files.length ? ['text alternative'] : ['', 'ordinary text']) {
      const { c } = chat();
      let prevented = false;
      c.addFiles = () => assert.fail('no image should be uploaded');
      c.input.dispatch('paste', { clipboardData: { files, getData: () => text }, preventDefault() { prevented = true; } });
      assert.equal(prevented, false);
      assert.equal(c.notice.textContent, '');
    }
  }
});

function terminal({ plain = false } = {}) {
  const wire = transport(), toasts = [], uploads = [], reads = [], copies = [], state = { host: 'host', app: { wsId: 'workspace' } };
  const identity = () => p.agent ? { run: p.agent.run, engine: p.agent.engine, session: p.agent.session }
    : { engine: p.info.unmanaged?.engine, session: p.info.unmanaged?.session?.id, pid: 123, start: '456', started: '2026-11-14T00:00:00Z' };
  let next = 0;
  const context = { app: state.app, activeHostID: () => state.host, panes: { get: () => p },
    newAttemptID: () => `attempt-${++next}`,
    apiFor: hostID => ({
      async terminalChat(id, query) { reads.push({ hostID, id, query }); return { identity: identity() }; },
      async pasteImage(file) { uploads.push(file.name); return { path: `/uploads/${file.name}` }; },
      async terminalWrite(id, text, opts) {
        const result = await wire.send({ hostID, route: `input/${id}`, terminal: id, text, ...opts });
        if (!result.ok) throw Error(result.error);
        return {};
      },
    }),
    agentDeliver: request => wire.send({ ...request, route: `agent/${request.terminal}` }),
    async orderedWrite(id, fn, handled) {
      try { return (await fn(null)) !== false; }
      catch (error) { handled?.(error); return false; }
    },
    toast: (message, kind, opts) => toasts.push({ message, kind, opts }),
    toastError: (message, error) => toasts.push({ message: message + error.message, kind: 'err' }),
    copyText: text => { copies.push(text); return true; },
  };
  const methods = select(terminalSource, "  async pasteImages(files, text = '') {", '\n  // Resolve the raw http');
  const proto = vm.runInNewContext(`(class { ${methods} }).prototype`, context);
  const p = Object.create(proto);
  Object.assign(p, { hostID: 'host', ws: 'workspace', id: 'term', key: 'terminal:term', info: { ws: 'workspace', alive: true, unmanaged: plain ? null : { engine: 'claude', session: { id: 'one' } } },
    term: {}, released: false, floating: false, isAgentPane: !plain, fanOut() {},
  });
  return { p, wire, toasts, uploads, reads, copies, state, context, identity,
    retry() {
      const action = [...toasts].reverse().find(t => t.opts?.action)?.opts.action;
      assert.ok(action, 'failed delivery must expose an explicit retry action');
      assert.match(action.label, /重试/);
      return action.run();
    },
  };
}

// Exercise the existing delivery, input queue and API serialization. The mock
// transport returns native-origin reads and captures actual POST payloads;
// it does not reproduce server identity checks or alter the attempt contract.
function connectDelivery(f) {
  const p = f.p, posts = [], reads = [], apis = new Map(), noop = () => {};
  const acceptedSend = f.wire.send.bind(f.wire), uploadApi = f.context.apiFor;
  const app = { terms: new Map([[p.id, { ...p.info, agent: p.agent }]]), agents: new Map(), ui: { ctx: 'ctx' } };
  const context = {
    M, app, activeHostID: () => f.state.host, pageHostID: () => 'host', paneOf: () => p,
    ApiError, HostError, AbortController, AbortSignal, Blob, FormData, TextDecoder, URLSearchParams,
    setTimeout, clearTimeout, performance, console: { debug: noop }, keyHeaders: h => h,
    linkState: () => null, linkUnknown: () => false, noted: e => e,
    transportDown: noop, transportUp: noop, noteAnswer: noop, fetchDown: false, updateConn: noop,
    clearAuthFailed: noop, reportUnauthorized: noop, isDiskCode: () => false,
    bus: { emit: noop }, confirmHanded: async () => true,
    agentName: () => 'fixture agent', targetTerminal: noop, focusTerminal: noop,
    toast: noop, toastError: noop, setQueued: noop, errorLine: e => e.message,
  };
  const apiSource = read('api.js');
  const code = select(apiSource, 'export const REQUEST_TIMEOUT_MS', '\n// Every answer') + '\n'
    + select(apiSource, 'export function createApi(', '\nconst bound =') + '\n'
    + select(read('terminals.js'), 'export async function writeTo(', '\n// Put a non-terminal pane') + '\n'
    + select(read('delivery.js'), 'export async function deliver(', '\n// Where a target Agent');
  vm.runInNewContext(`${code}\nglobalThis.production = { createApi, deliver, orderedWrite };`.replace(/^export /gm, ''), context);
  context.apiFor = hostID => {
    if (apis.has(hostID)) return apis.get(hostID);
    const api = context.production.createApi({ hostID, async fetch(path, init) {
      if (init.method === 'GET') {
        reads.push({ hostID, path });
        return new Response(JSON.stringify(await (f.nativePage?.() ?? { identity: f.identity() })));
      }
      const body = JSON.parse(init.body), request = { hostID, method: init.method, route: path,
        attempt: init.headers?.['X-Loom-Attempt'], body, text: body.text ?? body.data };
      posts.push(request);
      const result = await acceptedSend(request);
      if (!result.ok) throw Object.assign(Error(result.error), result.notSent ? { notSent: true } : {});
      return new Response(JSON.stringify({ delivered: true }));
    } });
    apis.set(hostID, api); return api;
  };
  const queue = orderedInput(() => false, async () => { throw Error('unexpected raw input'); });
  p.inputQueue = () => queue;
  f.context.apiFor = hostID => ({ ...context.apiFor(hostID), pasteImage: uploadApi(hostID).pasteImage });
  f.context.agentDeliver = context.production.deliver;
  f.context.orderedWrite = context.production.orderedWrite;
  return { posts, reads };
}

test('Chat lost response: restoring a failed image message reuses its attempt and accepts once', async () => {
  const f = chat();
  await f.c.send(); f.restore(); await f.c.send();
  assert.equal(f.wire.requests.length, 2, 'an explicit retry sends another HTTP request');
  assert.ok(f.wire.requests[0].attempt);
  assert.equal(f.wire.requests[1].attempt, f.wire.requests[0].attempt);
  assert.equal(f.wire.accepted.length, 1);
  assert.equal(f.c.pending.length, 1, 'one logical intent has one receipt');
});

test('Chat direct resend after automatic failure recovery retains the attempt', async () => {
  const f = chat();
  await f.c.send(); await f.c.send();
  assert.equal(f.wire.requests.length, 2);
  assert.equal(f.wire.accepted.length, 1);
});

test('Chat successful send followed by independent identical content is a new intent', async () => {
  const f = chat(), text = f.c.input.value, refs = f.c.attachments;
  f.wire.lose(0); await f.c.send();
  f.edit(text); f.c.attachments = refs; await f.c.send();
  assert.equal(f.wire.accepted.length, 2);
  assert.notEqual(f.wire.requests[0].attempt, f.wire.requests[1].attempt);
});

test('Chat body edits, even reverted edits, detach a recovered intent', async t => {
  for (const revert of [false, true]) await t.test(revert ? 'edit then restore identical text' : 'changed text', async () => {
    const f = chat(), original = f.c.input.value;
    await f.c.send(); f.edit('new message'); if (revert) f.edit(original);
    await f.c.send();
    assert.equal(f.wire.accepted.length, 2);
    assert.notEqual(f.wire.requests[0].attempt, f.wire.requests[1].attempt);
  });
});

test('Chat attachment edits detach the recovered intent, including adding the same path again', async t => {
  for (const kind of ['remove and add', 'upload', 'quote', 'mixed image paste']) await t.test(kind, async () => {
    const f = chat(); await f.c.send();
    if (kind === 'remove and add') {
      const remove = f.c.attachmentList.children[0].children.find(node => node?.attrs?.onclick);
      remove.attrs.onclick(); f.c.attachPath('/uploads/one.png', 'one.png', true); f.c.renderAttachments();
    }
    if (kind === 'upload') await f.c.addFiles([image('one.png')]);
    if (kind === 'quote') f.c.addMessageQuote('context', { speaker: 'Claude' });
    if (kind === 'mixed image paste') {
      f.c.addFiles = () => {}; // isolate the real programmatic text insertion
      f.c.input.dispatch('paste', { clipboardData: { files: [image('one.png')], getData: () => 'extra' }, preventDefault() {}, stopPropagation() {} });
    }
    await f.c.send();
    assert.equal(f.wire.accepted.length, 2);
    assert.notEqual(f.wire.requests[0].attempt, f.wire.requests[1].attempt);
  });
});

test('Chat failed receipts cannot restore across host, Agent or native-session switches', async t => {
  for (const change of ['host', 'workspace', 'terminal', 'run', 'session', 'disposed', 'inactive host']) await t.test(change, async () => {
    const f = chat(); await f.c.send(); f.edit(''); f.c.attachments = [];
    if (change === 'host') { f.c.p.hostID = 'other'; f.host('other'); }
    if (change === 'workspace') f.c.p.ws = 'other';
    if (change === 'terminal') f.c.p.id = 'other';
    if (change === 'run') f.c.p.agent = { run: 'other' };
    if (change === 'session') f.c.identity = { ...f.c.identity, session: 'two' };
    if (change === 'disposed') f.c.disposed = true;
    if (change === 'inactive host') f.host('other');
    f.restore();
    assert.equal(f.c.input.value, '', 'stale restore does not change the current composer');
    assert.equal(f.c.attachments.length, 0);
    assert.equal(f.wire.requests.length, 1);
  });
});

test('Chat a confirmed refusal can retry the same intent, then a fresh send gets a new attempt', async () => {
  const f = chat(); f.wire.lose(0); f.wire.refuse(1);
  await f.c.send(); f.restore(); await f.c.send();
  assert.equal(f.wire.accepted.length, 1);
  assert.equal(f.wire.requests[0].attempt, f.wire.requests[1].attempt);
  f.edit('new'); await f.c.send(); assert.equal(f.wire.accepted.length, 2);
});

test('Chat editing a recovered draft never mutates the failed receipt attachment snapshot', async () => {
  const f = chat(); await f.c.send();
  const original = f.c.pending[0], text = original.text;
  await f.c.addFiles([image('one.png')]);
  assert.equal(f.c.attachments.length, 2);
  assert.equal(original.attachments.length, 1, 'the failed receipt keeps its original batch');
  f.edit(''); f.c.attachments = []; f.restore(); await f.c.send();
  assert.equal(f.wire.requests[1].text, text);
  assert.equal(f.wire.requests[1].attempt, f.wire.requests[0].attempt);
  assert.equal(f.wire.accepted.length, 1);
});

test('Chat a recovered composer cannot silently become a fresh send to a different target', async t => {
  for (const change of ['host', 'workspace', 'terminal', 'run', 'session']) await t.test(change, async () => {
    const f = chat(); await f.c.send();
    if (change === 'host') { f.c.p.hostID = 'other'; f.host('other'); }
    if (change === 'workspace') f.c.p.ws = 'other';
    if (change === 'terminal') f.c.p.id = 'other';
    if (change === 'run') f.c.p.agent = { run: 'other' };
    if (change === 'session') f.c.identity = { ...f.c.identity, session: 'two' };
    await f.c.send(); assert.equal(f.wire.requests.length, 1);
    assert.match(f.c.notice.textContent, /切换/);
  });
});

test('Chat a pending failure does not recover over an intervening edit-and-clear', async () => {
  const f = chat(), gate = deferred(), api = f.c.api.terminalChat;
  f.c.api.terminalChat = async (...args) => { await gate.promise; return api(...args); };
  const sending = f.c.send(); f.edit('another draft'); f.edit('');
  gate.resolve(); await sending;
  assert.equal(f.c.input.value, ''); assert.equal(f.c.attachments.length, 0);
  f.restore(); await f.c.send();
  assert.equal(f.wire.accepted.length, 1, 'explicit recovery still owns the old attempt');
});

test('Terminal lost response exposes explicit retry; two independent pastes remain two intents', async () => {
  const f = terminal(), file = image('one.png');
  await f.p.pasteImages([file]);
  assert.equal(f.wire.requests.length, 1); assert.equal(f.wire.accepted.length, 1);
  await f.retry();
  assert.equal(f.wire.requests.length, 2);
  assert.ok(f.wire.requests[0].attempt);
  assert.equal(f.wire.requests[1].attempt, f.wire.requests[0].attempt);
  assert.equal(f.wire.accepted.length, 1);
  assert.deepEqual(f.uploads, ['one.png'], 'retry uses the uploaded path');
  await f.p.pasteImages([file]);
  assert.equal(f.wire.accepted.length, 2, 'a second paste, even the same File, is a new intent');
  assert.notEqual(f.wire.requests[2].attempt, f.wire.requests[0].attempt);
});

test('Terminal mixed Agent text has its own explicit retry identity', async () => {
  const f = terminal();
  await f.p.pasteImages([], 'pasted text'); await f.retry();
  assert.equal(f.wire.requests.length, 2); assert.equal(f.wire.accepted.length, 1);
  assert.equal(f.wire.requests[1].text, 'pasted text');
  assert.equal(f.wire.requests[1].attempt, f.wire.requests[0].attempt);
});

test('Terminal plain-shell image writes reuse the server attempt contract on explicit retry', async () => {
  const f = terminal({ plain: true });
  await f.p.pasteImages([image('one.png')]); await f.retry();
  assert.equal(f.wire.requests.length, 2); assert.equal(f.wire.accepted.length, 1);
  assert.ok(f.wire.requests[0].attempt); assert.equal(f.wire.requests[1].attempt, f.wire.requests[0].attempt);
});

test('Terminal stale retry actions cannot cross host, workspace, pane or Agent bindings', async t => {
  for (const change of ['host', 'workspace', 'run', 'engine', 'session', 'closed', 'disposed', 'term']) await t.test(change, async () => {
    const f = terminal(); await f.p.pasteImages([image('one.png')]);
    if (change === 'host') f.state.host = 'other';
    if (change === 'workspace') f.state.app.wsId = 'other';
    if (change === 'run') f.p.agent = { run: 'new-agent' };
    if (change === 'engine') f.p.info.unmanaged.engine = 'codex';
    if (change === 'session') f.p.info.unmanaged.session = { id: 'two' };
    if (change === 'closed') f.p.info.alive = false;
    if (change === 'disposed') f.p.released = true;
    if (change === 'term') f.p.term = {};
    await f.retry(); assert.equal(f.wire.requests.length, 1);
    assert.match(f.toasts.at(-1).message, /切换|关闭/);
  });
});

test('Terminal an Agent switch during upload cancels that batch before delivery', async t => {
  for (const change of ['run', 'session']) await t.test(change, async () => {
    const f = terminal(), gate = deferred(), entered = deferred(), old = f.context.apiFor;
    f.context.apiFor = host => ({ ...old(host), pasteImage: async () => { entered.resolve(); await gate.promise; return { path: '/uploads/one.png' }; } });
    const batch = f.p.pasteImages([image('one.png')], 'mixed text'); await entered.promise;
    if (change === 'run') f.p.agent = { run: 'other' };
    if (change === 'session') f.p.info.unmanaged.session = { id: 'two' };
    gate.resolve(); await batch;
    assert.equal(f.wire.requests.length, 0); assert.match(f.toasts.at(-1).message, /切换/);
  });
});

test('Terminal retries cannot cross a managed native-session change within the same run', async () => {
  const f = terminal(); f.p.agent = { run: 'managed', engine: 'claude', session: 'one' }; f.p.info.unmanaged = null;
  await f.p.pasteImages([image('one.png')]);
  f.p.agent = { ...f.p.agent, session: 'two' };
  await f.retry(); assert.equal(f.wire.requests.length, 1);
  assert.match(f.toasts.at(-1).message, /切换/);
});

test('Terminal explicit retries join FIFO after a whole later image batch; repeated action cannot resend success', async () => {
  const f = terminal(); await f.p.pasteImages([image('one.png')]);
  const gate = deferred(), entered = deferred(), old = f.context.apiFor;
  f.context.apiFor = host => ({ ...old(host), pasteImage: async file => { entered.resolve(); await gate.promise; return { path: `/uploads/${file.name}` }; } });
  const batch = f.p.pasteImages([image('two.png'), image('three.png')], 'mixed'); await entered.promise;
  const retry = f.retry(); await turn();
  assert.equal(f.wire.requests.length, 1, 'retry waits for the in-progress batch');
  gate.resolve(); await Promise.all([batch, retry]);
  assert.deepEqual(f.wire.requests.map(r => r.text), ['/uploads/one.png ', '/uploads/two.png ', '/uploads/three.png ', 'mixed', '/uploads/one.png ']);
  assert.equal(f.wire.accepted.length, 4);
  await f.retry(); assert.equal(f.wire.requests.length, 5, 'completed intent cannot replay from a retained action');
});

test('Terminal failed retry remains visible and can be explicitly retried again without upload', async () => {
  const f = terminal(); f.wire.lose(0); f.wire.refuse(2);
  await f.p.pasteImages([image('one.png')]); await f.retry(); await f.retry();
  assert.equal(f.wire.requests.length, 3); assert.equal(f.wire.accepted.length, 1);
  assert.equal(new Set(f.wire.requests.map(r => r.attempt)).size, 1);
  assert.equal(f.toasts.filter(t => t.opts?.action).length, 2);
  assert.deepEqual(f.uploads, ['one.png']);
});

test('Terminal real HTTP initial send and cache-miss retry preserve the full original target', async t => {
  for (const mode of ['manual', 'managed']) await t.test(mode, async () => {
    const f = terminal();
    if (mode === 'managed') { f.p.agent = { run: 'original-run', engine: 'claude', session: 'one' }; f.p.info.unmanaged = null; }
    const original = f.identity(), x = connectDelivery(f);
    f.wire.lose(0); f.wire.refuse(1);
    await f.p.pasteImages([image('one.png')]);
    f.nativePage = () => ({ identity: { ...original, session: 'two', pid: 999 } });
    await f.retry();
    assert.equal(x.posts.length, 2); assert.equal(x.reads.length, 1, 'retry never samples the new native session');
    assert.equal(x.posts[0].attempt, x.posts[1].attempt);
    assert.deepEqual(x.posts[0].body.target, original); assert.deepEqual(x.posts[1].body.target, original);
    assert.equal(x.posts[1].route.split('?')[0], mode === 'managed' ? '/api/agents/original-run/queue' : '/api/terminals/term/input');
    assert.equal(x.posts[1].body.guard, mode === 'manual' ? true : undefined);
  });
});

test('Terminal captures one native origin before upload, shared by all image and text intents', async () => {
  const f = terminal(), gate = deferred(), entered = deferred(), uploadApi = f.context.apiFor;
  const original = f.identity();
  f.context.apiFor = hostID => ({ ...uploadApi(hostID), pasteImage: async file => { entered.resolve(); await gate.promise; return { path: `/uploads/${file.name}` }; } });
  const x = connectDelivery(f); f.wire.lose(0);
  const batch = f.p.pasteImages([image('one.png'), image('two.png')], 'mixed text'); await entered.promise;
  f.nativePage = () => ({ identity: { ...original, session: 'two' } });
  gate.resolve(); await batch;
  assert.equal(x.reads.length, 1); assert.equal(x.posts.length, 3);
  for (const request of x.posts) assert.deepEqual(request.body.target, original);
  assert.equal(new Set(x.posts.map(r => r.attempt)).size, 3, 'each independent path/text retains its own attempt');
});

test('Terminal unconfirmed original identity refuses every Agent POST and retains copy recovery', async t => {
  for (const problem of ['waiting', 'read failure', 'already changed']) await t.test(problem, async () => {
    const f = terminal(), x = connectDelivery(f);
    f.nativePage = () => {
      if (problem === 'read failure') throw Error('fixture origin unavailable');
      return problem === 'waiting' ? { waiting: '正在等待原生会话记录' } : { identity: { ...f.identity(), session: 'two' } };
    };
    await f.p.pasteImages([image('one.png')], 'mixed text');
    assert.equal(x.posts.length, 0); assert.equal(x.reads.length, 1);
    assert.equal(f.toasts.filter(t => t.opts?.action).length, 2);
    for (const notice of f.toasts) {
      assert.match(notice.message, /未发送/); assert.equal(notice.opts.action.label, '复制待发内容');
      await notice.opts.action.run();
    }
    assert.deepEqual(f.copies, ['/uploads/one.png ', 'mixed text']);
  });
});

test('Terminal ordinary shell keeps program writes without Agent-origin reads or target', async () => {
  const f = terminal({ plain: true }), x = connectDelivery(f);
  await f.p.pasteImages([image('one.png')]); await f.retry();
  assert.equal(x.reads.length, 0); assert.equal(x.posts.length, 2);
  assert.equal(x.posts[0].attempt, x.posts[1].attempt);
  for (const request of x.posts) { assert.equal(request.body.program, true); assert.equal(request.body.target, undefined); }
});

test('Terminal unconfirmed origin releases FIFO and a later independent paste captures a new origin', async () => {
  const f = terminal(), x = connectDelivery(f), file = image('one.png'); f.wire.lose(0);
  f.nativePage = () => ({ waiting: '正在等待原生会话记录' });
  await f.p.pasteImages([file]);
  assert.equal(x.posts.length, 0);
  f.nativePage = () => ({ identity: f.identity() });
  await f.p.pasteImages([file]);
  assert.equal(x.reads.length, 2); assert.equal(x.posts.length, 1); assert.equal(f.wire.accepted.length, 1);
  assert.deepEqual(x.posts[0].body.target, f.identity());
});

test('Terminal target change during origin await retains the uploaded path and full text, then releases FIFO', async () => {
  const f = terminal(), x = connectDelivery(f), gate = deferred(), reached = deferred(), original = f.identity();
  const body = '完整伴随文本：' + 'context '.repeat(30), makeAttempt = f.context.newAttemptID;
  f.context.newAttemptID = () => { reached.resolve(); return makeAttempt(); };
  f.nativePage = async () => { await gate.promise; return { identity: original }; };
  const batch = f.p.pasteImages([image('one.png')], body);
  await reached.promise; // The uploaded path is now waiting for the original native identity.
  f.p.info.unmanaged.session.id = 'replacement-session';
  gate.resolve(); await batch;
  assert.equal(x.reads.length, 1); assert.equal(x.posts.length, 0);
  for (const notice of f.toasts) if (notice.opts?.action?.label === '复制待发内容') await notice.opts.action.run();
  assert.deepEqual(f.copies, ['/uploads/one.png ', body], 'copy actions retain complete strings beyond the notice preview');
  f.nativePage = () => ({ identity: f.identity() }); f.wire.lose(0);
  await f.p.pasteImages([image('later.png')]);
  assert.equal(x.posts.length, 1, 'cancelled origin wait releases the FIFO turn');
  assert.equal(x.posts[0].body.target.session, 'replacement-session', 'only a new paste may target the replacement');
});

test('UX-03: brand-new session waiting, Gemini/OpenCode skipping terminalChat, managed run pass-through, and resolvedSession race', async t => {
  await t.test('brand-new Claude session with empty session + waiting delivers with target: null', async () => {
    const f = terminal(), delivered = [];
    f.p.info.unmanaged = { engine: 'claude' };
    f.context.agentDeliver = async (req) => { delivered.push(req); return { ok: true }; };
    const origApi = f.context.apiFor;
    const queries = [];
    f.context.apiFor = (h) => ({
      ...origApi(h),
      terminalChat: async (id, q) => { queries.push({ id, q }); return { waiting: '正在等待原生会话记录' }; },
    });
    await f.p.pasteImages([image('first.png')], 'prompt');
    assert.deepEqual(JSON.parse(JSON.stringify(queries)), [{ id: 'term', q: { session: '', identity: 1 } }]);
    assert.equal(delivered.length, 2);
    assert.equal(delivered[0].target, null);
    assert.equal(delivered[0].text, '/uploads/first.png ');
    assert.equal(delivered[1].text, 'prompt');
  });

  await t.test('Gemini and OpenCode skip terminalChat completely and deliver with target: null', async () => {
    for (const engine of ['gemini', 'opencode']) {
      const f = terminal(), delivered = [];
      let chatCalls = 0;
      f.p.info.unmanaged = { engine };
      f.context.agentDeliver = async (req) => { delivered.push(req); return { ok: true }; };
      const origApi = f.context.apiFor;
      f.context.apiFor = (h) => ({
        ...origApi(h),
        terminalChat: async () => { chatCalls++; return { waiting: 'unexpected' }; },
      });
      await f.p.pasteImages([image('g.png')]);
      assert.equal(chatCalls, 0, `${engine} must not call terminalChat`);
      assert.equal(delivered.length, 1);
      assert.equal(delivered[0].target, null);
    }
  });

  await t.test('managed Agent passes run to agentDeliver even when session is initially empty', async () => {
    const f = terminal(), delivered = [];
    f.p.agent = { run: 'run-new', engine: 'claude', session: '' };
    f.p.info.unmanaged = null;
    f.context.agentDeliver = async (req) => { delivered.push(req); return { ok: true }; };
    const origApi = f.context.apiFor;
    f.context.apiFor = (h) => ({ ...origApi(h), terminalChat: async () => ({ waiting: 'waiting' }) });
    await f.p.pasteImages([image('m.png')]);
    assert.equal(delivered.length, 1);
    assert.equal(delivered[0].run, 'run-new');
    assert.equal(delivered[0].target, null);
  });

  await t.test('empty initial session locks resolvedSession from origin: allows empty/matching, rejects switched session', async () => {
    const f = terminal(), delivered = [], gate = deferred(), entered = deferred();
    f.p.info.unmanaged = { engine: 'claude' };
    f.context.agentDeliver = async (req) => {
      delivered.push({ valid: req.valid(), target: req.target, text: req.text });
      return { ok: true };
    };
    const origApi = f.context.apiFor;
    f.context.apiFor = (h) => ({
      ...origApi(h),
      terminalChat: async () => ({ identity: { engine: 'claude', session: 'one', pid: 42, start: '1', started: '2026-11-20T00:00:00Z' } }),
      pasteImage: async (file) => { entered.resolve(); await gate.promise; return { path: `/uploads/${file.name}` }; },
    });
    const batch = f.p.pasteImages([image('a.png')]);
    await entered.promise;
    // Pane still hasn't polled session ('') -> valid() permits !session && !curSession.
    gate.resolve();
    await batch;
    assert.equal(delivered.length, 1);
    assert.equal(delivered[0].valid, true);
    assert.equal(delivered[0].target.session, 'one');

    // Now test switching to 'two' while upload is in flight -> rejected!
    const f2 = terminal(), delivered2 = [], gate2 = deferred(), entered2 = deferred();
    f2.p.info.unmanaged = { engine: 'claude' };
    f2.context.agentDeliver = async (req) => { delivered2.push(req); return { ok: true }; };
    const origApi2 = f2.context.apiFor;
    f2.context.apiFor = (h) => ({
      ...origApi2(h),
      terminalChat: async () => ({ identity: { engine: 'claude', session: 'one', pid: 42, start: '1', started: '2026-11-20T00:00:00Z' } }),
      pasteImage: async (file) => { entered2.resolve(); await gate2.promise; return { path: `/uploads/${file.name}` }; },
    });
    const batch2 = f2.p.pasteImages([image('b.png')]);
    await entered2.promise;
    f2.p.info.unmanaged.session = { id: 'two' };
    gate2.resolve();
    await batch2;
    assert.equal(delivered2.length, 0, 'switching from resolved session one to two must abort delivery');
  });
});

test('UX-28: plain-shell program_input refusal triggers refreshCwd and copy recovery for image and mixed text without dead-end retry', async () => {
  const f = terminal({ plain: true });
  let refreshed = 0;
  let pastedRaw = 0;
  f.p.refreshCwd = () => { refreshed++; };
  f.p.pasteText = () => { pastedRaw++; return false; };
  f.p.pasteRaw = () => { pastedRaw++; };
  const origApi = f.context.apiFor;
  f.context.apiFor = (h) => ({
    ...origApi(h),
    terminalWrite: async () => {
      throw Object.assign(new Error('terminal is running a program'), { code: 'program_input', notSent: true });
    },
  });
  await f.p.pasteImages([image('shot.png')], 'do not leak raw');
  assert.equal(refreshed, 1, 'must refresh terminal state so pane learns about the newly started Agent');
  assert.equal(pastedRaw, 0, 'accompanying mixed text must never leak raw into the new Agent');
  assert.equal(f.toasts.length, 2, 'both image path and mixed text get copy recovery');
  for (const notice of f.toasts) {
    assert.match(notice.message, /终端里已启动 Agent，已取消普通终端写入/);
    assert.equal(notice.opts?.action?.label, '复制待发内容');
    await notice.opts.action.run();
  }
  assert.deepEqual(f.copies, ['/uploads/shot.png ', 'do not leak raw']);
});
