// Real Chat lifecycle + createApi/request, with private File/storage/transport
// boundaries. No browser, clipboard, filesystem upload or network is involved.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { File } from 'node:buffer';
import { createApi } from '../../js/api.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { cleanText, draftKey, isImageType, loadDrafts, setDraft, pasteImageHint } from '../../js/delivery-model.js';
import { checkFiles, mention, safeForTerminal, hasFiles, isVscodeDrag, vscodePaths } from '../../js/drop-format.js';
import { pastedImages, unsupportedImagesText } from '../../js/clip-model.js';
import { isRemoteDrag, readRemoteDrag } from '../../js/xfer-format.js';
import { quoteDraftFits } from '../../js/agent-chat-quote.js';

const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function');
const file = (name, type = 'text/plain') => new File(['controlled fixture bytes'], name, { type });
const turn = () => new Promise(setImmediate);
function element(selector = '', attrs, ...children) {
  if (typeof attrs === 'string' || attrs?.children) { children.unshift(attrs); attrs = null; }
  const node = { selector, attrs, children, listeners: new Map(), dataset: attrs?.dataset || {}, textContent: '', value: '', disabled: false,
    classList: { toggle() {}, add() {}, remove() {} }, setAttribute() {}, remove() {}, focus() {},
    addEventListener(name, fn) { this.listeners.set(name, fn); }, removeEventListener(name) { this.listeners.delete(name); },
    replaceChildren(...nodes) { this.children = nodes; }, setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; } };
  for (const [key, value] of Object.entries(attrs || {})) if (key.startsWith('on') && typeof value === 'function') node[key] = value;
  return node;
}
function fixture(t, { honorAbort = true, hostID = 'host-a', values = new Map() } = {}) {
  const state = { hostID }, requests = [], active = new Set(), tasks = [], delivered = [], events = [];
  const storage = { getItem: key => values.get(key) || null, setItem: (key, value) => values.set(key, value) };
  const context = { window: { localStorage: storage, removeEventListener() {} }, document: { querySelector: () => true, removeEventListener() {} },
    ChatWindow, AbortController, FormData, cleanText, draftKey, isImageType, loadDrafts, setDraft, pasteImageHint,
    checkFiles, mention, safeForTerminal, hasFiles, isVscodeDrag, vscodePaths, pastedImages, unsupportedImagesText,
    isRemoteDrag, readRemoteDrag, quoteDraftFits, clearTimeout, cancelAnimationFrame() {},
    activeHostID: () => state.hostID, app: { wsId: 'workspace' }, h: element, icon: () => element(),
    bus: { emit: (...args) => events.push(args) }, captureDelivery: request => { delivered.push(request); return { ok: true }; } };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;setChatDelivery(captureDelivery);`, context);
  const c = Object.create(context.AgentChat.prototype), identity = { engine: 'claude', session: 'one' };
  Object.assign(c, { renderPerformance() {}, identity, identityKey: JSON.stringify(identity), active: true, visible: true, seq: 0, items: new Map(), windowPage: new ChatWindow(),
    p: { hostID, ws: 'workspace', id: 'pane', info: { unmanaged: { engine: 'claude' } }, el: element(), flushOutbox() {}, refit() {} },
    attachments: [], pending: [], input: element(), notice: element(), draftWarning: element(), toggle: element(),
    modelBtn: element(), sendBtn: element(), attachBtn: element(), stopBtn: element(), jump: element(), approvals: element(),
    earlier: element(), next: element(), attachmentList: element(), composer: element(), el: element(), terminalBtn: element(), chatBtn: element(),
    navigation: { reset() {}, updateReady() {}, pause() {}, dispose() {} },
    observer: { disconnect() {} }, resizeObserver: { disconnect() {} }, unbindIme() {}, unsub() {}, unsubApproval() {},
    renderItems() {}, renderPending() {}, renderModel() {}, showWindow() {}, resizeInput() {}, focus() {}, schedulePoll() {},
  });
  c.input.value = 'original draft'; c.input.setSelectionRange(2, 5); c.saveDraft();
  let serverIdentity = identity, sourceID = '';
  const api = createApi({ hostID, fetch(path, init) {
    let resolve, reject, done = false;
    const pending = new Promise((yes, no) => { resolve = yes; reject = no; });
    const request = { path, method: init.method, signal: init.signal,
      name: init.body instanceof FormData ? init.body.get('file').name : init.body.name,
      resolve(data, status = 200) { finish(); resolve({ ok: status < 400, status, text: async () => JSON.stringify(data) }); },
      reject(error) { finish(); reject(error); } };
    const abort = () => { if (honorAbort) request.reject(new DOMException('controlled cancellation', 'AbortError')); };
    function finish() {
      if (done) return;
      done = true; active.delete(request); init.signal?.removeEventListener('abort', abort);
    }
    requests.push(request); active.add(request);
    init.signal?.addEventListener('abort', abort, { once: true });
    return pending;
  } });
  c.api = { pasteImage: api.pasteImage, upload: api.upload,
    terminalChat: async () => ({ identity: serverIdentity, source: sourceID, items: [], start: 0, end: 0 }) };
  const addFiles = c.addFiles.bind(c);
  c.addFiles = (...args) => { const pending = addFiles(...args); tasks.push(pending); return pending; };
  const add = files => c.addFiles(files);
  const switchSession = async (session = 'two', source = '') => {
    serverIdentity = { engine: 'claude', session }; sourceID = source; await c.load('latest');
  };
  t.after(async () => {
    if (!c.disposed) c.dispose();
    // Even a failing baseline (or a transport ignoring abort) is fully reaped.
    for (const request of [...active]) request.resolve(request.path === '/api/upload' ? [{ path: '/fixture/cleanup' }] : { path: '/fixture/cleanup' });
    await Promise.allSettled(tasks);
    assert.equal(active.size, 0);
    assert.equal(c.uploadControllers?.size || 0, 0);
  });
  return { c, state, requests, active, delivered, events, values, add, switchSession,
    stored: () => loadDrafts(storage, c.draftStoreKey).get(c.draftID) };
}

test('attachment resources: invalidation aborts both upload endpoints and settles all batches', { timeout: 5000 }, async t => {
  const f = fixture(t), { c } = f;
  const pending = [f.add([file('one.txt'), file('never-started.txt')]), f.add([file('two.png', 'image/png')])];
  assert.deepEqual(f.requests.map(r => r.path), ['/api/upload', '/api/paste-image']);
  c.invalidateSession();
  assert.equal(c.uploading, 0); assert.equal(c.notice.textContent, '');
  await turn();
  assert.equal(f.active.size, 0, 'invalidated uploads must release their transport without a server response');
  assert.ok(f.requests.every(r => r.signal?.aborted));
  await Promise.all(pending);
  assert.equal(f.requests.length, 2, 'the remaining file must never start');
  assert.equal(c.attachments.length, 0); assert.equal(c.uploadFailures?.length || 0, 0); assert.equal(f.delivered.length, 0);
});

test('attachment resources: dispose aborts a pending paste and rejects a late file selection', { timeout: 5000 }, async t => {
  const f = fixture(t), { c } = f;
  c.bindAttachments();
  let prevented = 0;
  c.input.listeners.get('paste')({ clipboardData: { files: [file('pasted.png', 'image/png')], getData: () => '' },
    preventDefault() { prevented++; }, stopPropagation() {} });
  assert.equal(prevented, 1); assert.equal(f.requests.length, 1);
  c.dispose();
  await turn();
  assert.equal(f.active.size, 0, 'closing Chat must cancel its pending upload');
  assert.equal(f.requests[0].signal?.aborted, true);
  await f.add([file('late-picker.txt')]);
  assert.equal(f.requests.length, 1, 'a file-picker completion for a disposed Chat must not upload');
  assert.equal(c.uploading, 0); assert.equal(c.attachments.length, 0); assert.equal(f.delivered.length, 0);
});

test('attachment resources: a late file-picker result cannot start an upload after dispose', { timeout: 5000 }, async t => {
  const f = fixture(t);
  f.c.dispose();
  const pending = f.add([file('late-picker.txt')]);
  assert.equal(f.requests.length, 0, 'disposed Chat must reject the selection before creating a request');
  await pending;
  assert.equal(f.c.uploading || 0, 0); assert.equal(f.delivered.length, 0);
});

test('attachment resources: a late real fileInput.onchange is fully retired by dispose', { timeout: 5000 }, async t => {
  let uploads = 0, seen = 0, focuses = 0;
  const storage = { getItem: () => null, setItem() {} };
  const document = { querySelector: () => true, addEventListener() {}, removeEventListener() {}, hidden: false };
  const window = { localStorage: storage, addEventListener() {}, removeEventListener() {} };
  const bus = { emit() {}, on: () => () => {} };
  class Observer { observe() {} disconnect() {} }
  class ChatNavigation { constructor() { this.el = element(); } dispose() {} }
  const context = {
    window, document, bus, ChatWindow, ChatNavigation, AbortController, FormData, clearTimeout,
    IntersectionObserver: Observer, ResizeObserver: Observer,
    requestAnimationFrame: () => 0, cancelAnimationFrame() {},
    h: element, icon: () => element(), asset: String, isMac: false,
    apiFor: () => ({ upload: async () => { uploads++; return []; }, pasteImage: async () => { uploads++; return {}; } }),
    chatScope: () => 'fixture-scope', nearChatBottom: () => true,
    createImeGuard: () => ({}), bindImeGuard: () => () => {},
    activeHostID: () => 'host-a', app: { wsId: 'workspace' },
  };
  vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;`, context);
  const p = {
    hostID: 'host-a', ws: 'workspace', id: 'pane', info: { unmanaged: { engine: 'claude' } },
    head: { querySelector: () => ({ prepend() {} }) }, host: { after() {} }, el: element(),
    markSeen() { seen++; }, flushOutbox() {}, refit() {},
  };
  const c = new context.AgentChat(p), focus = c.focus;
  c.focus = function (...args) { focuses++; return focus.apply(this, args); };
  c.dispose();
  c.fileInput.files = [file('late-picker.txt')];
  c.fileInput.value = 'controlled selection';
  c.fileInput.onchange();
  assert.equal(uploads, 0, 'disposed Chat must not upload the late selection');
  assert.equal(seen, 0, 'disposed Pane must not have its unread state cleared');
  assert.equal(focuses, 0, 'disposed Chat must not focus its composer');
});

test('attachment resources: public session, source and run rebinds cancel their retired upload', { timeout: 5000 }, async t => {
  for (const change of ['session', 'source', 'run']) await t.test(change, async t => {
    const f = fixture(t), { c } = f;
    if (change === 'run') { c.p.agent = { run: 'old-run' }; c.identity.run = 'old-run'; }
    const pending = f.add([file('retired.txt')]);
    if (change === 'run') { c.p.agent.run = 'new-run'; c.syncRun(); }
    else await f.switchSession(change === 'source' ? 'one' : 'two', change === 'source' ? 'new-source' : '');
    await turn();
    assert.equal(f.active.size, 0, `${change} rebind must cancel the retired transport`);
    assert.equal(f.requests[0].signal?.aborted, true);
    await pending;
    assert.equal(c.uploading, 0); assert.equal(c.attachments.length, 0); assert.equal(f.delivered.length, 0);
  });
});

test('attachment resources: parked host uploads still finish on their original API and draft', { timeout: 5000 }, async t => {
  const f = fixture(t), b = fixture(t, { hostID: 'host-b', values: f.values }), { c } = f;
  b.c.input.value = 'B draft'; b.c.attachPath('/fixture/B.txt', 'B.txt', false); b.c.saveDraft();
  const beforeB = JSON.stringify([...f.values].filter(([key]) => key.includes('host-b')));
  const pending = f.add([file('a.png', 'image/png'), file('b.png', 'image/png')]);
  c.setActive(false); f.state.hostID = 'host-b';
  c.api = { pasteImage() { throw Error('replacement API must not own the parked batch'); } };
  c.input.value = 'A edited while parked'; c.input.setSelectionRange(4, 7); c.saveDraft();
  assert.notEqual(f.requests[0].signal?.aborted, true);
  f.requests[0].resolve({ path: '/fixture/a.png' }); await turn();
  assert.equal(f.requests.length, 2); assert.notEqual(f.requests[1].signal?.aborted, true);
  f.requests[1].resolve({ path: '/fixture/b.png' }); await pending;
  f.state.hostID = 'host-a'; c.restoreDraft();
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['a.png', 'b.png']);
  assert.equal(c.input.value, 'A edited while parked'); assert.equal(c.draftCaret, 4);
  assert.equal(f.stored().refs.length, 2); assert.equal(c.uploading, 0); assert.equal(c.uploadControllers?.size || 0, 0);
  assert.equal(JSON.stringify([...f.values].filter(([key]) => key.includes('host-b'))), beforeB);
  assert.equal(b.c.input.value, 'B draft'); assert.equal(b.c.attachments[0].title, '/fixture/B.txt');
  assert.equal(f.delivered.length + b.delivered.length, 0);
});

test('attachment resources: a transport ignoring abort cannot settle a new session batch', { timeout: 5000 }, async t => {
  const f = fixture(t, { honorAbort: false }), { c } = f;
  const old = f.add([file('old.txt'), file('old-second.txt')]);
  await f.switchSession();
  c.input.value = 'new draft'; c.saveDraft();
  const current = f.add([file('new.txt')]);
  f.requests[0].resolve([{ path: '/fixture/old.txt' }]); await old;
  assert.equal(c.uploading, 1); assert.equal(c.notice.textContent, '正在上传附件…');
  assert.equal(c.attachments.length, 0); assert.equal(f.requests.length, 2);
  f.requests[1].resolve([{ path: '/fixture/new.txt' }]); await current;
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['new.txt']);
  assert.equal(f.stored().text, 'new draft'); assert.equal(c.uploading, 0); assert.equal(c.uploadControllers?.size || 0, 0);
  assert.equal(f.delivered.length, 0);
});

test('attachment resources: completion, removal and reselection keep only intentional path references', { timeout: 5000 }, async t => {
  const f = fixture(t), { c } = f, sameFile = file('same.txt');
  let pending = f.add([sameFile]); f.requests[0].resolve([{ path: '/fixture/first.txt' }]); await pending;
  assert.equal(f.active.size, 0); assert.equal(c.uploadControllers?.size || 0, 0);
  const remove = c.attachmentList.children[0].children.find(node => node?.attrs?.onclick);
  remove.attrs.onclick();
  assert.equal(c.attachments.length, 0); assert.equal(f.stored().refs.length, 0);
  pending = f.add([sameFile]); f.requests[1].resolve([{ path: '/fixture/second.txt' }]); await pending;
  assert.equal(f.requests.length, 2); assert.equal(c.attachments.length, 1);
  assert.deepEqual(Object.keys(c.attachments[0]).sort(), ['label', 'text', 'title']);
  assert.equal(c.attachments[0].title, '/fixture/second.txt'); assert.equal(f.stored().refs[0].title, '/fixture/second.txt');
  assert.equal(c.uploading, 0); assert.equal(c.uploadControllers?.size || 0, 0); assert.equal(f.delivered.length, 0);
});

test('attachment resources: a rejected batch releases its handles and allows the same files to be retried', { timeout: 5000 }, async t => {
  const f = fixture(t), { c } = f, files = [file('one.txt'), file('two.txt')];
  c.attachPath('/fixture/keep.txt', 'keep.txt', false); c.saveDraft(); c.renderAttachments();
  let pending = f.add(files);
  f.requests[0].resolve([{ path: '/fixture/one.txt' }]); await turn();
  f.requests[1].resolve({ error: 'controlled refusal' }, 500); await pending;
  assert.match(c.notice.textContent, /controlled refusal/);
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['keep.txt']);
  assert.equal(f.active.size, 0); assert.equal(c.uploadControllers.size, 0); assert.equal(c.uploading, 0);
  pending = f.add(files);
  f.requests[2].resolve([{ path: '/fixture/one-retry.txt' }]); await turn();
  assert.equal(c.uploading, 1); assert.equal(c.sendBtn.disabled, true);
  f.requests[3].resolve([{ path: '/fixture/two-retry.txt' }]); await pending;
  assert.deepEqual(Array.from(c.attachments, ref => ref.label), ['keep.txt', 'one.txt', 'two.txt']);
  assert.equal(f.stored().refs.length, 3); assert.equal(f.stored().text, 'original draft');
  assert.equal(c.uploadControllers.size, 0); assert.equal(c.uploading, 0); assert.equal(c.sendBtn.disabled, false);
  assert.equal(f.delivered.length, 0);
});
