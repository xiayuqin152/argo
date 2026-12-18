import test from 'node:test';
import assert from 'node:assert/strict';
import { webcrypto } from 'node:crypto';
import { FILE_TRANSFER_MIME, readRemoteDrag } from '../../js/xfer-format.js';

// Exercise the real page/native bridge with a small DOM, without WebKit,
// HTTP requests or a real terminal. The native side replies explicitly.
test('native drag offers, progress, completion and cancellation preserve the drop target', async (t) => {
  class Element {
    constructor() { this.children = []; this.events = {}; this.attrs = {}; this.classes = new Set(); this.classList = { add: (s) => this.classes.add(s), contains: (s) => this.classes.has(s) }; }
    // Toasts (ui.js) look up their live regions and parts by one class.
    querySelector(sel) {
      const cls = sel.split('.').pop();
      for (const c of this.children) { if (c.classes?.has(cls)) return c; const f = c.querySelector?.(sel); if (f) return f; }
      return null;
    }
    append(...nodes) { for (let n of nodes) { if (typeof n === 'string') n = Object.assign(new Element(), { textContent: n }); this.children.push(n); n.parent = this; } }
    prepend(n) { if (typeof n === 'string') n = Object.assign(new Element(), { textContent: n }); this.children.unshift(n); n.parent = this; }
    addEventListener(k, fn) { this.events[k] = fn; }
    setAttribute(k, v) { this.attrs[k] = v; }
    removeAttribute(k) { delete this.attrs[k]; }
    remove() { if (this.parent) this.parent.children = this.parent.children.filter((x) => x !== this); }
  }
  const body = new Element(), overlays = new Element(), sent = [], timers = [];
  const globals = ['Node', 'window', 'document', 'navigator', 'crypto', 'setTimeout'];
  const saved = new Map(globals.map((k) => [k, Object.getOwnPropertyDescriptor(globalThis, k)]));
  const define = (k, value) => Object.defineProperty(globalThis, k, { value, configurable: true, writable: true });
  t.after(() => {
    for (const timer of timers) clearTimeout(timer);
    for (const k of globals) { const d = saved.get(k); if (d) Object.defineProperty(globalThis, k, d); else delete globalThis[k]; }
  });
  const realTimeout = globalThis.setTimeout;
  define('setTimeout', (...args) => { const timer = realTimeout(...args); timers.push(timer); return timer; });
  define('Node', Element);
  define('navigator', { platform: 'MacIntel' });
  define('crypto', webcrypto);
  define('document', {
    body, createElement: () => new Element(), createElementNS: () => new Element(), createTextNode: (text) => Object.assign(new Element(), { textContent: text }), querySelectorAll: () => [],
    addEventListener() {}, getElementById: () => overlays, querySelector: (sel) => sel === '.toasts' ? body.children.find((x) => x.classes.has('toasts')) : null,
  });
  define('window', {
    loomNative: { hostID: '11111111-2222-4333-8444-555555555555' }, addEventListener() {},
    webkit: { messageHandlers: { loom: { postMessage: (m) => sent.push(m) } } },
  });
  const { app } = await import('../../js/state.js');
  app.wsId = 'source-ws';
  const { decorateDrag, transferDrop, downloadToMac, pastedPathInfo, uploadPastedPath } = await import('../../js/xfer.js');
  const data = new Map();
  const dt = { get types() { return [...data.keys()]; }, setData: (k, v) => data.set(k, v), getData: (k) => data.get(k) || '' };
  const row = { dataset: { loomPath: '/source/artifact.zip', loomTerminal: 'source-terminal' } };
  const event = { isTrusted: true, dataTransfer: dt, target: { closest: () => row } };
  decorateDrag({ ...event, isTrusted: false });
  assert.equal(sent.length, 0, 'synthetic events cannot issue native offers');
  decorateDrag(event);
  assert.equal(sent[0].type, 'fileDrag');
  assert.deepEqual(sent[0].files, [{ ws: 'source-ws', path: '/source/artifact.zip', terminal: 'source-terminal' }]);
  const ref = readRemoteDrag(dt.getData);
  assert.equal(ref.drag, sent[0].drag);
  assert.ok(data.has(FILE_TRANSFER_MIME) && data.get('text/uri-list').startsWith('loom-file://'));

  const { activeHostID } = await import('../../js/host-client.js');
  const target = { termId: 'target-terminal', context: { hostID: activeHostID() } }, inserted = [];
  const insert = (...args) => inserted.push(args);
  const run = transferDrop(dt, target, insert);
  const request = sent.at(-1);
  assert.equal(request.type, 'fileTransfer');
  assert.equal(request.source, window.loomNative.hostID);
  assert.equal(inserted.length, 0, 'source paths are not inserted before transfer completion');
  assert.equal(overlays.children.length, 1);
  window.loomFileTransfer.receive({ id: request.id, phase: 'upload', file: 1, count: 1, bytes: 50, total: 100 });
  assert.equal(overlays.children[0].children[1].value, 75);
  // Switching workspace while bytes are in flight must keep the captured target.
  app.wsId = 'another-ws';
  window.loomFileTransfer.receive({ id: request.id, phase: 'done', uploaded: true, files: [{ path: '/target/uploads/artifact.zip', size: 100 }] });
  await run;
  assert.deepEqual(inserted, [[target, ['/target/uploads/artifact.zip'], true]]);
  assert.equal(overlays.children.length, 0);

  const cancelled = transferDrop(dt, target, insert);
  const cancelID = sent.at(-1).id;
  overlays.children[0].children[2].events.click();
  assert.deepEqual(sent.at(-1), { hostID: sent.at(-1).hostID, type: 'fileTransferCancel', id: cancelID });
  assert.equal(typeof sent.at(-1).hostID, 'string', 'every native message names its host');
  window.loomFileTransfer.receive({ id: cancelID, phase: 'error', error: '已取消文件传输' });
  await cancelled;
  assert.equal(inserted.length, 1, 'cancelled files never reach a terminal');

  const badReply = transferDrop(dt, target, insert);
  window.loomFileTransfer.receive({ id: sent.at(-1).id, phase: 'done', uploaded: true, files: [{ path: '/target/file\ncommand', size: 1 }] });
  await badReply;
  assert.equal(inserted.length, 1, 'unsafe returned paths never reach a terminal');
  assert.equal(overlays.children.length, 0);

  data.clear();
  data.set('text/plain', '/tmp/generated report.pdf');
  app.wsId = 'source-ws';
  decorateDrag({ ...event, target: { closest: (s) => s.includes('[data-loom-path]') ? null : { dataset: { term: 'source-terminal' } } } });
  assert.deepEqual(sent.at(-1).files, [{ ws: 'source-ws', path: '/tmp/generated report.pdf', terminal: 'source-terminal' }]);

  // ---- a dev machine is the focused host ----
  // The drag offer, the transfer and its cancel must all name that host, and
  // the drag reference must be the same host as the `fileDrag` (M4). The shell
  // records the offer under the message's host and refuses a transfer whose
  // source differs; using the page host here made every drag there fail.
  const REMOTE = '22222222-2222-4222-8222-222222222222';
  const { setHostDirectory, setActiveHost } = await import('../../js/host-client.js');
  setHostDirectory([{ id: REMOTE, name: '远端远程', kind: 'remote', state: 'online', capabilities: [] }]);
  setActiveHost(REMOTE);
  sent.length = 0;
  data.clear();
  data.set('text/plain', '/remote/source.pdf');
  decorateDrag({ ...event, target: { closest: (s) => s.includes('[data-loom-path]') ? null : { dataset: { term: 'remote-terminal' } } } });
  const remoteOffer = sent.at(-1);
  assert.equal(remoteOffer.type, 'fileDrag');
  assert.equal(remoteOffer.hostID, REMOTE, 'the offer names the host the files are on');
  assert.equal(readRemoteDrag(dt.getData).host, REMOTE, 'the drag reference names the same host as the fileDrag');
  target.context = { hostID: REMOTE };
  const remoteRun = transferDrop(dt, target, insert);
  const remoteRequest = sent.at(-1);
  assert.equal(remoteRequest.type, 'fileTransfer');
  assert.equal(remoteRequest.hostID, REMOTE, 'the transfer is routed to the drop target host');
  assert.equal(remoteRequest.source, REMOTE, 'and its source is the host that recorded the offer');
  window.loomFileTransfer.receive({ id: remoteRequest.id, phase: 'done', uploaded: false, files: [{ path: '/remote/x.pdf', size: 1 }] });
  await remoteRun;
  const remoteCancel = transferDrop(dt, target, insert);
  overlays.children[0].children[2].events.click();
  assert.deepEqual(sent.at(-1), { hostID: REMOTE, type: 'fileTransferCancel', id: sent.at(-1).id });
  window.loomFileTransfer.receive({ id: sent.at(-1).id, phase: 'error', error: '已取消文件传输' });
  await remoteCancel;

  // 页面已经切走，下载仍须显式使用文件的来源 host，不能取当前焦点。
  setActiveHost(window.loomNative.hostID);
  const downloading = downloadToMac({ hostID: REMOTE, ws: 'source-ws', path: '/remote/source.pdf' });
  const downloadRequest = sent.at(-1);
  assert.equal(downloadRequest.type, 'fileDownload');
  assert.equal(downloadRequest.hostID, REMOTE);
  assert.deepEqual(downloadRequest.file, { ws: 'source-ws', path: '/remote/source.pdf' });
  window.loomFileTransfer.receive({ id: downloadRequest.id, phase: 'cancelled' });
  await downloading;

  // FT59-07: pastedPathInfo and uploadPastedPath carry the explicit target hostID
  // even when activeHostID() has moved back to another host.
  const infoPromise = pastedPathInfo('/Users/demo/shot.png', REMOTE);
  const infoReq = sent.at(-1);
  assert.equal(infoReq.type, 'pastedPath');
  assert.equal(infoReq.hostID, REMOTE);
  assert.equal(infoReq.path, '/Users/demo/shot.png');
  window.loomFileTransfer.receive({ id: infoReq.id, found: true, name: 'shot.png', size: 128, max: 1024 });
  assert.deepEqual(await infoPromise, { id: infoReq.id, found: true, name: 'shot.png', size: 128, max: 1024 });

  const uploadPromise = uploadPastedPath('/Users/demo/shot.png', REMOTE);
  const uploadReq = sent.at(-1);
  assert.equal(uploadReq.type, 'pastedPathUpload');
  assert.equal(uploadReq.hostID, REMOTE);
  assert.equal(uploadReq.path, '/Users/demo/shot.png');
  window.loomFileTransfer.receive({ id: uploadReq.id, phase: 'done', file: { path: '/remote/uploads/shot.png' } });
  assert.deepEqual(await uploadPromise, { id: uploadReq.id, phase: 'done', file: { path: '/remote/uploads/shot.png' } });

  // ---- floating terminal from host A dragged while viewing REMOTE ----
  setActiveHost(REMOTE);
  const FLOAT_HOST = '11111111-2222-4333-8444-555555555555';
  sent.length = 0;
  data.clear();
  data.set('text/plain', '/host-a/floating-artifact.tar.gz');
  const floatTermEl = {
    dataset: { term: 'float-term-a', host: FLOAT_HOST, ws: 'float-ws-a' },
    closest: (s) => (s.includes('.pane[data-term]') ? floatTermEl : null),
  };
  // Simulate WebKit Text-node target (no .closest on target, only .parentElement):
  decorateDrag({ ...event, target: { parentElement: floatTermEl } });
  const floatOffer = sent.at(-1);
  assert.equal(floatOffer.hostID, FLOAT_HOST, 'floating terminal drag uses pane dataset.host instead of activeHostID()');
  assert.deepEqual(floatOffer.files, [{ ws: 'float-ws-a', path: '/host-a/floating-artifact.tar.gz', terminal: 'float-term-a' }]);
  assert.equal(readRemoteDrag(dt.getData).host, FLOAT_HOST);
});
