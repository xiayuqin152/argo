// v1.0.167 workspace, terminal pool and WebSocket regression coverage:
// 1. sendViewerReady emits display geometry/colors before viewer-ready even
//    when opened is unset, the viewFocus Web Lock is async, or layout is not
//    ready yet.
// 2. TermPool skips on-screen panes when trimming the LRU pool.
// 3. Complete HTML/Notebook reads (>1 MiB) keep the 1 MiB UTF-8 source prefix.
// 4. Session-start model input ignores IME Enter; removed start boxes dispose
//    their document capture listeners.
// 5. Host-client blocks path traversal/control chars and aborts the native
//    approval bridge (including same-tick aborts).
// 6. WsPrefetch clears `next` on leave and detaches a claimed in-flight read
//    without opening prefetch sockets.
// 7. worktree-precheck cancels old timers/requests on workspace switch.
// 8. source-link-prober releases its flush lock after clearPending.
// 9. chat-changes keeps a hidden same-workspace tab's feed while alive.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/overlay-dom.mjs';
import { harness } from './support/terminal-geometry-harness.mjs';
import { TermPool } from '../../js/termpool.js';
import { WsPrefetch, DWELL_MS } from '../../js/wsprefetch-model.js';
import { readRange } from '../../js/file-read.js';
import { client, setActiveHost, setHostDirectory, SELF_HOST } from '../../js/host-client.js';

const webJs = fileURLToPath(new URL('../../js/', import.meta.url));
const readJS = (name) => fs.readFileSync(path.join(webJs, name), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const flush = async (n = 8) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

// ---------------------------------------------------------------------------
// 1. sendViewerReady / sendDisplay
// ---------------------------------------------------------------------------
test('sendViewerReady sends display before viewer-ready before opened is set', () => {
  const h = harness({
    globals: { terminalDisplay: () => ({ fg: '#eeeeee', bg: '#111111', cursor: '#eeeeee', cell: [8, 16] }) },
  });
  const p = h.pane('pane-viewer');
  h.ready(p);
  h.wire.length = 0;
  p.opened = false;
  p.syncing = false;
  p.released = false;
  p.displaySupported = true;
  p.inputOriginSupported = true;
  p.term.element = {};
  p.openTerm = () => {};
  p.sentDisplay = null;
  p.viewerLaunch = { proof: 'viewer-proof', socket: p.sock, generation: p.sock.generation, sent: false };

  p.sendDisplay();
  assert.deepEqual(h.wire, [], 'sendDisplay stays gated before the pane is opened');

  p.sendViewerReady();
  assert.deepEqual(h.wire.map((m) => m.kind), ['display', 'viewer-ready']);
  assert.deepEqual(h.wire[0].display, { fg: '#eeeeee', bg: '#111111', cursor: '#eeeeee', cell: [8, 16] });
  assert.equal(h.wire[1].viewer, 'viewer-proof');
  assert.equal(p.viewerLaunch.sent, true);
  h.close();
});

test('sendViewerReady waits for an async viewFocus lock and keeps display before viewer-ready', async () => {
  const h = harness({
    globals: { terminalDisplay: () => ({ fg: '#eeeeee', bg: '#111111', cursor: '#eeeeee', cell: [8, 16] }) },
  });
  const p = h.pane('pane-async-viewer');
  h.ready(p);
  h.wire.length = 0;
  p.opened = false;
  p.syncing = false;
  p.released = false;
  p.displaySupported = true;
  p.inputOriginSupported = true;
  p.term.element = {};
  p.openTerm = () => {};
  p.sentDisplay = null;
  p.viewerLaunch = { proof: 'async-proof', socket: p.sock, generation: p.sock.generation, sent: false };
  const gate = deferred();
  p.viewFocus = { next: () => gate.promise };

  p.sendViewerReady();
  assert.deepEqual(h.wire, [], 'viewer-ready must wait while the display claim waits for the focus lock');
  assert.equal(p.viewerLaunch.sent, false);

  gate.resolve(7);
  await flush(2);
  assert.deepEqual(h.wire.map((m) => m.kind), ['display', 'viewer-ready']);
  assert.equal(h.wire[0].focusSeq, 7);
  assert.equal(h.wire[1].viewer, 'async-proof');
  assert.equal(p.viewerLaunch.sent, true);
  h.close();
});

test('sendViewerReady stays pending while hidden or zero-sized and sends once layout is ready', () => {
  const h = harness({
    globals: { terminalDisplay: () => ({ fg: '#eeeeee', bg: '#111111', cursor: '#eeeeee', cell: [8, 16] }) },
  });
  const p = h.pane('pane-zero-viewer');
  h.ready(p);
  h.wire.length = 0;
  p.opened = false;
  p.syncing = false;
  p.released = false;
  p.displaySupported = true;
  p.inputOriginSupported = true;
  p.term.element = {};
  p.openTerm = () => {};
  p.sentDisplay = null;
  p.viewerLaunch = { proof: 'zero-proof', socket: p.sock, generation: p.sock.generation, sent: false };

  p.host.offsetWidth = 0;
  p.host.offsetHeight = 0;
  p.sendViewerReady();
  assert.deepEqual(h.wire, [], 'zero-sized host keeps viewer readiness pending');
  assert.equal(p.viewerLaunch.sent, false);

  p.host.offsetWidth = 800;
  p.host.offsetHeight = 240;
  h.doc.hasFocus = () => false;
  p.sendViewerReady();
  assert.deepEqual(h.wire, [], 'unfocused window keeps viewer readiness pending');
  assert.equal(p.viewerLaunch.sent, false);

  h.doc.hasFocus = () => true;
  p.sendViewerReady();
  assert.deepEqual(h.wire.map((m) => m.kind), ['display', 'viewer-ready']);
  assert.equal(p.viewerLaunch.sent, true);
  h.close();
});

// ---------------------------------------------------------------------------
// 2. TermPool on-screen protection
// ---------------------------------------------------------------------------
test('TermPool skips on-screen panes and soft-retains them when all are visible', () => {
  const released = [];
  const pool = new TermPool({
    max: 3,
    isPinned: (_id, pane) => pane?.visible === true,
    release: (_pane, id) => released.push(id),
  });
  pool.add('a', { visible: true });
  pool.add('b', {});
  pool.add('c', { visible: true });
  pool.add('d', { visible: true });
  assert.deepEqual(released, ['b'], 'oldest off-screen pane is evicted instead of the visible oldest one');
  assert.deepEqual(pool.live(), ['d', 'c', 'a']);

  pool.add('e', { visible: true });
  assert.deepEqual(released, ['b'], 'all-visible pool soft-retains instead of blanking a split pane');
  assert.equal(pool.live().length, 4);
  assert.equal(pool.live().includes('a'), true);

  // Default construction has no visibility predicate and keeps plain LRU.
  const plain = [];
  const standard = new TermPool({ max: 2, release: (_p, id) => plain.push(id) });
  standard.add('x', { visible: true });
  standard.add('y', { visible: true });
  standard.add('z', { visible: true });
  assert.deepEqual(plain, ['x']);
  assert.equal(standard.max, 2);
});

test('terminals.js wires visible panes into the term pool without lowering its budget', () => {
  const source = readJS('terminals.js');
  assert.match(source, /isPinned:\s*\(_id, pane\)\s*=>\s*pane\?\.isOnScreen\?\.\(\) === true/);
  assert.match(source, /max:\s*termPoolMax\(app\.settings\.performanceMode\)/);
});

// ---------------------------------------------------------------------------
// 3. file-read complete document prefix
// ---------------------------------------------------------------------------
test('readRange keeps the bounded 1 MiB UTF-8 source prefix for complete >1 MiB documents and truncated ranges', async () => {
  const originalFetch = globalThis.fetch;
  const limit = 1 << 20;
  const makeResponse = (body, total) => ({
    status: 200,
    ok: true,
    headers: new Headers({ 'Content-Range': `bytes 0-${body.length - 1}/${total}` }),
    arrayBuffer: async () => body.buffer,
  });
  const multiLine = new TextEncoder().encode(('<p>report line</p>\n'.repeat(1)).repeat(80_000));
  const longLine = new Uint8Array(limit + 256).fill(65);
  try {
    assert.ok(multiLine.length > limit);
    globalThis.fetch = async () => makeResponse(multiLine, multiLine.length);
    const complete = await readRange(
      { ws: 'w1', path: '/r/report.html', hostID: SELF_HOST },
      20 << 20,
      { prefixBytes: limit },
    );
    assert.equal(complete.complete, true);
    assert.equal(typeof complete.prefix, 'string', 'complete HTML/Notebook keeps the bounded source prefix');
    assert.ok(complete.prefix.length <= limit + 1);
    assert.equal(complete.text.length, multiLine.length);

    globalThis.fetch = async () => makeResponse(longLine, longLine.length);
    const long = await readRange(
      { ws: 'w1', path: '/r/one-line.html', hostID: SELF_HOST },
      20 << 20,
      { prefixBytes: limit },
    );
    assert.equal(long.complete, true);
    assert.equal(typeof long.prefix, 'string', 'an overlong single line keeps the bounded source prefix for DOM safety');

    globalThis.fetch = async () => makeResponse(multiLine, multiLine.length + 4096);
    const truncated = await readRange(
      { ws: 'w1', path: '/r/huge.html', hostID: SELF_HOST },
      20 << 20,
      { prefixBytes: limit },
    );
    assert.equal(truncated.complete, false);
    assert.equal(typeof truncated.prefix, 'string');
    assert.ok(truncated.prefix.length <= limit + 1, 'incomplete document still gets the bounded UTF-8 prefix');
  } finally {
    globalThis.fetch = originalFetch;
  }
});

// ---------------------------------------------------------------------------
// 4. session-start IME guard and start-box disposal
// ---------------------------------------------------------------------------
async function loadSessionStart(profiles) {
  const dom = createDOM();
  dom.window.localStorage = dom.storage;
  dom.document.head = dom.document.createElement('head');
  dom.document.prepend(dom.document.head);
  const context = vm.createContext({
    ...dom, console, URL, URLSearchParams, Map, Set, Array, JSON, Promise, String, Boolean, Math, WeakRef,
    setTimeout, clearTimeout, setInterval: () => 0, clearInterval: () => {},
    navigator: { platform: 'MacIntel', userAgent: '' },
    localStorage: dom.storage,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
  });
  const stubs = {
    'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: () => {} },
    'page-state.js': { hydratePageState: () => {}, mirrorWrite: () => {} },
    'time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map((k) => [k, String])),
    'host-client.js': { activeHostID: () => 'host-a', sameHostID: (a, b) => String(a || '').toLowerCase() === String(b || '').toLowerCase() },
    'state.js': { app: { workspaces: [] } },
    'profiles-cache.js': { cachedProfiles: () => profiles, refreshProfiles: async () => profiles },
    'ime.js': { bindImeGuard() {}, createImeGuard: () => ({ composing: false, ownsKeyDown: () => false }) },
    'clip-model.js': { PASTE_IMAGE_TYPES: ['image/png'], PASTE_IMAGE_MAX: 4 },
    'delivery-model.js': { cleanText: String },
    'images.js': { viewImage() {} },
  };
  const modules = new Map();
  const moduleFor = (file) => {
    if (modules.has(file)) return modules.get(file);
    const base = path.basename(file);
    let mod;
    if (Object.hasOwn(stubs, base)) {
      const values = stubs[base];
      mod = new vm.SyntheticModule(Object.keys(values), function () {
        for (const [k, v] of Object.entries(values)) this.setExport(k, v);
      }, { context, identifier: file });
    } else {
      mod = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    }
    modules.set(file, mod);
    return mod;
  };
  const entry = new vm.SourceTextModule(
    "import { sessionStart } from './session-start.js'; export { sessionStart };",
    { context, identifier: path.join(webJs, '__v167_session_start__.js') },
  );
  await entry.link((spec, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), spec)));
  await entry.evaluate();
  return { dom, sessionStart: entry.namespace.sessionStart };
}

test('start-box model input ignores IME Enter and removed start boxes dispose document listeners', async () => {
  const profiles = [{ name: 'claude-a', engine: 'claude', available: true, defaultModel: 'default-model', models: ['m1'] }];
  const { dom, sessionStart } = await loadSessionStart(profiles);
  const box = sessionStart({
    hostID: 'host-a', wsID: 'ws-a', ctx: 'root:/repo', cwd: '/repo', recent: [],
    launch: async () => true, valid: () => true, done() {}, configure() {},
  });
  dom.document.body.append(box);
  const modelBtn = box.querySelector('.start-model');
  const modelMenu = box.querySelector('.start-model-menu');
  const modelLabel = box.querySelector('.start-model-label');
  const input = modelMenu.querySelector('.start-model-input');
  const baseDown = (dom.document.listeners.get('pointerdown') || []).length;
  const baseKey = (dom.document.listeners.get('keydown') || []).length;

  dom.dispatch(modelBtn, 'click');
  await flush();
  assert.equal(modelMenu.hidden, false);
  assert.equal((dom.document.listeners.get('keydown') || []).length, baseKey + 1);

  input.value = 'ime-model';
  const composing = dom.dispatch(input, 'keydown', { key: 'Enter', isComposing: true });
  assert.equal(modelMenu.hidden, false, 'IME composition Enter does not close the menu');
  assert.equal(composing.defaultPrevented, false);
  const legacyIme = dom.dispatch(input, 'keydown', { key: 'Enter', keyCode: 229 });
  assert.equal(modelMenu.hidden, false, 'keyCode 229 Enter is also ignored');
  assert.equal(legacyIme.defaultPrevented, false);
  assert.equal(modelLabel.textContent, 'default-model');

  dom.dispatch(input, 'keydown', { key: 'Enter' });
  assert.equal(modelMenu.hidden, true);
  assert.equal(modelLabel.textContent, 'ime-model');
  assert.equal(modelBtn.dataset.explicit, 'true');
  assert.equal((dom.document.listeners.get('pointerdown') || []).length, baseDown);
  assert.equal((dom.document.listeners.get('keydown') || []).length, baseKey);
  box._dispose?.();
});

test('start-box disposal runs when an empty context or workspace is removed or switched away', () => {
  const terms = readJS('terminals.js');
  const clearStart = terms.indexOf('function clearWorkspaceView() {');
  const clearEnd = terms.indexOf('\n// The page is leaving a host', clearStart);
  assert.ok(clearStart > 0 && clearEnd > clearStart);
  const clearSrc = terms.slice(clearStart, clearEnd);
  const disposed = [], removed = [];
  const startEl = (label) => ({
    querySelector(sel) { return sel === '.start-box' ? { _dispose: () => disposed.push(label) } : null; },
    remove() { removed.push(label); },
  });
  const ctx = vm.createContext({
    renaming: null,
    clearRenameLatest() {},
    pendingNewTabs: new Map([['draft-1', { el: startEl('pending') }]]),
    pendingNewTab: { el: startEl('pending-current') },
    pendingSplits: new Map(),
    panes: new Map(),
    isFloating: () => false,
    spaces: new Map([['root:/repo', { el: startEl('space') }]]),
    termCtx: new Map(),
    syncRemotePoller() {},
  });
  vm.runInContext(`${clearSrc}\nclearWorkspaceView();`, ctx);
  assert.deepEqual(disposed.sort(), ['pending', 'pending-current', 'space']);
  assert.deepEqual(removed.sort(), ['pending', 'space']);
  assert.equal(ctx.pendingNewTab, null);

  const renderStart = terms.indexOf('function renderEmpty(ctx) {');
  const renderEnd = terms.indexOf('\nfunction renderContext(', renderStart);
  assert.ok(renderStart > 0 && renderEnd > renderStart);
  const renderSrc = terms.slice(renderStart, renderEnd);
  const renderDisposed = [], renderRemoved = [];
  const prev = {
    querySelector(sel) { return sel === '.start-box' ? { _dispose: () => renderDisposed.push('prev') } : null; },
    remove() { renderRemoved.push('prev'); },
  };
  const s = { el: { querySelector(sel) { return sel === ':scope > .ctx-empty' ? prev : null; } } };
  const renderCtx = vm.createContext({
    space: () => s,
    ctxUi: () => ({ tabs: [] }),
    cur: () => 'root:/other',
    pendingNewTab: null,
  });
  vm.runInContext(`${renderSrc}\nrenderEmpty('root:/repo');`, renderCtx);
  assert.deepEqual(renderDisposed, ['prev']);
  assert.deepEqual(renderRemoved, ['prev']);

  assert.match(terms, /if \(k !== ctx && !s\.el\.hidden\) s\.el\.querySelector\?\.\('\.start-box'\)\?\._dispose\?\.\(\);/);
  assert.match(terms, /for \(const s of spaces\.values\(\)\) \{ s\.el\.querySelector\?\.\('\.start-box'\)\?\._dispose\?\.\(\); s\.el\.hidden = true; \}/);
  assert.match(terms, /for \(const s of \[\.\.\.spaces\.bound\(hostID\)\.values\(\)\]\) \{ s\.el\.querySelector\?\.\('\.start-box'\)\?\._dispose\?\.\(\); s\.el\.remove\(\); \}/);
});

// ---------------------------------------------------------------------------
// 5. host-client security and abort handling
// ---------------------------------------------------------------------------
const HOST_A = '00000000-0000-4000-8000-00000000000a';

test('host-client rejects path traversal, encoded dots and backslashes before URL normalization', () => {
  setHostDirectory([{ id: HOST_A, name: 'host-a', kind: 'remote', state: 'online', capabilities: [] }]);
  setActiveHost(SELF_HOST);
  const bad = [
    '/api/../hosts', '/api/./hosts', '/api/x/../hosts', '/api/x/.',
    '/api/%2e%2e/hosts', '/api/%2E/hosts', '/api/%2e%2e%2fhosts',
    '/api/x%2f..%2f..%2fhosts', '/api/x%5c..%5chosts', '/api/x\\..\\hosts', '/api/hosts\\..\\x',
    '/api/x/.\t./hosts', '/api/x/.\n./hosts', '/api/x/.\r./hosts',
    '/api/x/%09./hosts', '/api/x/%0a../hosts',
  ];
  for (const leaf of bad) {
    for (const id of [SELF_HOST, HOST_A]) {
      assert.throws(() => client(id).path(leaf), (e) => e?.code === 'host_missing' && e.status === 400, `${id} ${JSON.stringify(leaf)}`);
    }
  }
  assert.equal(client(SELF_HOST).path('/api/image?ws=w1&path=%2Fa.png'), '/api/image?ws=w1&path=%2Fa.png');
  assert.equal(client(HOST_A).path('/api/image?ws=w1&path=%2Fa.png'), `/api/hosts/${HOST_A}/image?ws=w1&path=%2Fa.png`);
  assert.equal(client(HOST_A).path('/api/watch?ws=w1&roots=%2Frepo'), `/api/hosts/${HOST_A}/watch?ws=w1&roots=%2Frepo`);
  assert.equal(client(HOST_A).path('/api/x%252e%252e/hosts'), `/api/hosts/${HOST_A}/x%252e%252e/hosts`, 'double-encoded %252e is a literal segment, not traversal');
  assert.equal(client(SELF_HOST).path('/api/%252e'), '/api/%252e');
  assert.throws(() => client(HOST_A).path('/api/hosts'), (e) => e?.code === 'host_missing');
});

test('native approval bridge rejects AbortError on later abort and removes its abort listener', async () => {
  const prevWindow = globalThis.window;
  const posted = [];
  let replyPromise;
  globalThis.window = {
    webkit: {
      messageHandlers: {
        loomApproval: {
          postMessage(msg) {
            posted.push(msg);
            return replyPromise;
          },
        },
      },
    },
  };
  try {
    const listeners = new Map();
    const fakeSignal = {
      aborted: false,
      addEventListener(type, fn) { listeners.set(type, fn); },
      removeEventListener(type, fn) { if (listeners.get(type) === fn) listeners.delete(type); },
    };
    replyPromise = new Promise(() => {});
    const pending = client(SELF_HOST).fetch('/api/agent-approvals/run-1/approve', { method: 'POST', signal: fakeSignal });
    await flush(2);
    assert.equal(posted.length, 1);
    assert.deepEqual(posted[0], { hostID: SELF_HOST, approvalID: 'run-1', action: 'approve' });
    assert.equal(listeners.has('abort'), true);
    fakeSignal.aborted = true;
    listeners.get('abort')();
    await assert.rejects(pending, (e) => e?.name === 'AbortError');
    assert.equal(listeners.has('abort'), false, 'abort listener is cleaned up');

    const replyDeferred = deferred();
    replyPromise = replyDeferred.promise;
    const listeners2 = new Map();
    const fakeSignal2 = {
      aborted: false,
      addEventListener(type, fn) { listeners2.set(type, fn); },
      removeEventListener(type, fn) { if (listeners2.get(type) === fn) listeners2.delete(type); },
    };
    const answered = client(SELF_HOST).fetch('/api/agent-approvals/run-2/reject', { method: 'POST', signal: fakeSignal2 });
    await flush(2);
    replyDeferred.resolve({ status: 200, text: '{"ok":true}' });
    const response = await answered;
    assert.equal(response.status, 200);
    assert.deepEqual(await response.json(), { ok: true });
    assert.equal(listeners2.has('abort'), false, 'settled reply removes abort listener');
  } finally {
    globalThis.window = prevWindow;
  }
});

test('native approval bridge does not postMessage when aborted in the same tick', async () => {
  const prevWindow = globalThis.window;
  const posted = [];
  globalThis.window = {
    webkit: {
      messageHandlers: {
        loomApproval: {
          postMessage(msg) {
            posted.push(msg);
            return Promise.resolve({ status: 200, text: '{}' });
          },
        },
      },
    },
  };
  try {
    const listeners = new Map();
    const fakeSignal = {
      aborted: false,
      addEventListener(type, fn) { listeners.set(type, fn); },
      removeEventListener(type, fn) { if (listeners.get(type) === fn) listeners.delete(type); },
    };
    const pending = client(SELF_HOST).fetch('/api/agent-approvals/run-3/approve', { method: 'POST', signal: fakeSignal });
    fakeSignal.aborted = true;
    listeners.get('abort')?.();
    await assert.rejects(pending, (e) => e?.name === 'AbortError');
    await flush(2);
    assert.equal(posted.length, 0, 'same-tick abort suppresses the native postMessage');
    assert.equal(listeners.has('abort'), false);
  } finally {
    globalThis.window = prevWindow;
  }
});

// ---------------------------------------------------------------------------
// 6. WsPrefetch
// ---------------------------------------------------------------------------
function prefetchRig() {
  let now = 0, nextId = 1;
  const timers = [];
  const reads = [];
  const sockets = [];
  const p = new WsPrefetch({
    fetchList: (ws, ...extra) => new Promise((resolve, reject) => {
      reads.push({ ws, extra, resolve, reject });
    }),
    targets: (t) => ['t-' + t.ws],
    openSocket: (id) => { const s = { id, closed: 0, close() { this.closed++; } }; sockets.push(s); return s; },
    setTimer: (fn, ms) => { const id = nextId++; timers.push({ at: now + ms, fn, id }); return id; },
    clearTimer: (id) => { const i = timers.findIndex((t) => t.id === id); if (i >= 0) timers.splice(i, 1); },
  });
  const advance = (ms) => {
    const end = now + ms;
    for (;;) {
      timers.sort((a, b) => a.at - b.at);
      if (!timers.length || timers[0].at > end) break;
      const t = timers.shift(); now = t.at; t.fn();
    }
    now = end;
  };
  const open = () => sockets.filter((s) => !s.closed).map((s) => s.id);
  return { p, advance, reads, sockets, open };
}
const B = { key: 'ws:b', ws: 'b' };
const C = { key: 'ws:c', ws: 'c' };

test('WsPrefetch leave clears a waiting next target so a superseded read opens nothing for it', async () => {
  const r = prefetchRig();
  r.p.hover(B);
  r.advance(DWELL_MS);
  r.p.hover(C);
  r.advance(DWELL_MS);
  assert.equal(r.reads.length, 1);
  r.p.leave();
  r.reads[0].resolve([{ id: 't-b' }]);
  await flush(2);
  assert.equal(r.reads.length, 1, 'left workspace is not prefetched after the pointer left');
  assert.deepEqual(r.open(), ['t-b'], 'only the already-running prefetch opened its socket');
  r.p.cancel();
});

test('WsPrefetch claim detaches an in-flight same-workspace read without extra fetch options or prefetch sockets', async () => {
  const r = prefetchRig();
  r.p.hover(B);
  r.advance(DWELL_MS);
  assert.equal(r.reads.length, 1);
  assert.equal(r.reads[0].extra.length, 0, 'fetchList receives only the workspace id so api.js keeps single-flight dedupe');
  assert.equal(r.p.claim('b'), null, 'in-flight prefetch is joined, not claimed with a list');
  assert.equal(r.p.state.active, null, 'claim detaches the prefetch without leaving it active');
  r.reads[0].resolve([{ id: 't-b' }]);
  await flush(2);
  assert.deepEqual(r.open(), [], 'joined read opens no prefetch sockets');

  r.p.hover(C);
  r.advance(DWELL_MS);
  assert.equal(r.p.claim('b'), null);
  r.reads[1].resolve([{ id: 't-c' }]);
  await flush(2);
  assert.deepEqual(r.open(), [], 'a switch to another workspace closes its prefetch and late answer opens nothing');
});

// ---------------------------------------------------------------------------
// 7. worktree-precheck cancellation
// ---------------------------------------------------------------------------
async function loadPrecheck() {
  const listeners = new Map();
  const events = [];
  const app = { wsId: 'w1', ws: { projectId: 'p1' } };
  let host = 'h1';
  let focused = true;
  const calls = [];
  let impl = (project, base, opts) => new Promise((resolve, reject) => {
    calls.push({ project, base, opts });
    opts?.signal?.addEventListener?.('abort', () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' })), { once: true });
  });
  const timers = new Map();
  let nextTimer = 1;
  const bus = {
    on(name, fn) { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); },
    emit(name, ...args) { events.push(name); for (const fn of listeners.get(name) || []) fn(...args); },
  };
  const context = vm.createContext({
    AbortController, Promise, Map, Set, Array, String, Number, Object, Error, Symbol,
    setTimeout: (fn, ms) => { const id = nextTimer++; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
  });
  const module = new vm.SourceTextModule(readJS('worktree-precheck.js'), { context, identifier: 'worktree-precheck.js' });
  const stubs = {
    './util.js': { h: (...args) => ({ args }), bus },
    './state.js': { app, hostFocused: (id) => focused && id === host },
    './api.js': { apiFor: () => ({ worktreePrecheck: (...args) => impl(...args) }) },
    './host-client.js': { activeHostID: () => host },
    './sidebar.js': { extendSidebar() {} },
    './worktree-precheck-model.js': { sameFileBadge: () => null, mergeBadge: () => null, warningsFor: () => [] },
  };
  await module.link((spec) => {
    const deps = stubs[spec];
    assert.ok(deps, `unexpected import ${spec}`);
    return new vm.SyntheticModule(Object.keys(deps), function () {
      for (const [k, v] of Object.entries(deps)) this.setExport(k, v);
    }, { context });
  });
  await module.evaluate();
  return {
    ns: module.namespace, app, bus, calls, timers, events,
    setImpl: (fn) => { impl = fn; },
    setHost: (id) => { host = id; },
    setFocused: (v) => { focused = v; },
    runTimers() {
      for (const [id, entry] of [...timers]) {
        timers.delete(id);
        entry.fn();
      }
    },
  };
}

test('worktree-precheck clears stale timers and aborts in-flight reads when the workspace switches', async () => {
  const f = await loadPrecheck();
  f.ns.refreshPrecheck('p1');
  assert.equal(f.timers.size, 1);
  // Switch workspace/project before the 400ms debounce fires.
  f.app.wsId = 'w2';
  f.app.ws = { projectId: 'p2' };
  f.ns.refreshPrecheck('p2');
  assert.equal(f.timers.size, 1, 'old project debounce timer was cleared');
  f.runTimers();
  await flush();
  assert.deepEqual(f.calls.map((c) => c.project), ['p2']);
  const p2Signal = f.calls[0].opts?.signal;
  assert.ok(p2Signal && p2Signal.aborted === false);

  // Switch again while p2 is in flight: abort it and schedule only p3.
  f.app.wsId = 'w3';
  f.app.ws = { projectId: 'p3' };
  f.ns.refreshPrecheck('p3');
  assert.equal(p2Signal.aborted, true, 'old workspace in-flight precheck is aborted');
  assert.equal(f.timers.size, 1);
  f.runTimers();
  await flush();
  assert.deepEqual(f.calls.map((c) => c.project), ['p2', 'p3']);

  // A timer whose workspace changed without a new refresh still refuses to run.
  const g = await loadPrecheck();
  g.ns.refreshPrecheck('p1');
  g.app.wsId = 'w-other';
  g.app.ws = { projectId: 'p-other' };
  g.runTimers();
  await flush();
  assert.deepEqual(g.calls, [], 'stale timer checks current workspace before fetching');

  // Unfocused host schedules nothing.
  const h = await loadPrecheck();
  h.setFocused(false);
  h.ns.refreshPrecheck('p1');
  assert.equal(h.timers.size, 0);
});

// ---------------------------------------------------------------------------
// 8. source-link-prober flush generation
// ---------------------------------------------------------------------------
function proberFixture() {
  const dom = createDOM();
  const timers = new Map();
  let clockID = 0;
  const calls = [];
  let impl = () => new Promise(() => {});
  const context = vm.createContext({
    ...dom,
    console, AbortController, FormData, TextEncoder, Map, Set, WeakMap, URL,
    Date: { now: () => 1_700_000_000_000 },
    setTimeout: (fn, ms = 0) => { const id = ++clockID; timers.set(id, fn); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    activeHostID: () => 'host-1',
    apiFor: () => ({ stats: async () => ({ items: [] }) }),
    probeLocalPaths: (files, opts) => { calls.push({ files, opts }); return impl(files, opts); },
  });
  vm.runInContext(`${unmodule(readJS('source-link-prober.js'))}\nglobalThis.createSourceLinkProber = createSourceLinkProber;globalThis.sourceLinkCacheKey = sourceLinkCacheKey;`, context);
  return {
    context, calls, timers,
    setProbeImpl: (fn) => { impl = fn; },
    runTimers() {
      for (const [id, fn] of [...timers]) {
        timers.delete(id);
        fn();
      }
    },
  };
}

test('source-link-prober clearPending releases the flush lock without waiting for a stale probe', async () => {
  const f = proberFixture();
  const containerEl = { contains: (el) => el?.parentNode === containerEl };
  const p = f.context.createSourceLinkProber({
    hostID: () => 'host-1',
    container: () => containerEl,
    root: () => null,
  });
  const opts = p.opts();
  const file = (name) => ({ hostID: 'host-1', ws: 'ws-1', ctx: 'root:/repo', terminal: 'term-1', path: `/repo/${name}` });

  const stale = deferred();
  let staleSignal = null;
  f.setProbeImpl((_files, o) => { staleSignal = o?.signal; return stale.promise; });
  opts.onCodeSourceCandidate(file('old.js'), { parentNode: containerEl }, { promoteToLink() {} });
  f.runTimers();
  await flush(2);
  assert.equal(f.calls.length, 1);
  assert.equal(staleSignal.aborted, false);

  p.clearPending();
  assert.equal(staleSignal.aborted, true, 'clearPending aborts the in-flight probe');

  const second = deferred();
  const secondSignal = [];
  const promoted = [];
  f.setProbeImpl((_files, o) => { secondSignal.push(o?.signal); return second.promise; });
  opts.onCodeSourceCandidate(file('new.js'), { parentNode: containerEl }, { promoteToLink: (x) => promoted.push(x) });
  f.runTimers();
  await flush(2);
  assert.equal(f.calls.length, 2, 'new candidate starts without waiting for the stale promise to settle');

  // Queue a third candidate while the second is in flight: it must wait for
  // the second, not for the stale first.
  opts.onCodeSourceCandidate(file('third.js'), { parentNode: containerEl }, { promoteToLink: (x) => promoted.push(x) });
  f.runTimers();
  await flush(2);
  assert.equal(f.calls.length, 2);

  stale.resolve([{ matchedPath: '/repo/old.js' }]);
  await flush(2);
  assert.equal(f.calls.length, 2, 'stale settlement does not release the newer in-flight lock');
  assert.equal(p.cache.has(f.context.sourceLinkCacheKey(file('old.js'))), false);

  second.resolve([{ matchedPath: '/repo/new.js' }]);
  await flush(2);
  assert.equal(promoted.length, 1);
  assert.equal(promoted[0].path, '/repo/new.js');
  f.runTimers();
  await flush(2);
  assert.equal(f.calls.length, 3, 'queued third candidate runs after the second settles');
  assert.equal(secondSignal[0].aborted, false);
  p.dispose();
});

// ---------------------------------------------------------------------------
// 9. chat-changes parked same-workspace tab
// ---------------------------------------------------------------------------
async function loadChatChanges() {
  const active = new Map(), opened = [], closed = [];
  const stubs = {
    './caps.js': { CAP: { chatChanges: 'chat.changes' }, hasCap: (name) => name === 'chat.changes' },
    './host-client.js': {
      activeHostID: () => 'one',
      clientFor: (hostID) => ({ hostID }),
      hostDirectory: () => ({ get: (id) => ({ capabilities: id === 'two' ? ['chat.changes'] : [] }) }),
    },
    './events.js': {
      subscribeFeed(src, ws, params, handlers) {
        assert.equal(src, 'chat');
        assert.equal(ws, '');
        const feed = { ...handlers, params: structuredClone(params) };
        opened.push(feed);
        active.set(handlers.client.hostID, feed);
        return feed;
      },
      unsubscribeFeed(src, feed) {
        assert.equal(src, 'chat');
        assert.equal(active.get(feed.client.hostID), feed);
        active.delete(feed.client.hostID);
        closed.push(feed);
      },
    },
  };
  const context = vm.createContext({ queueMicrotask });
  const mod = new vm.SourceTextModule(readJS('chat-changes.js'), { context });
  await mod.link((name) => {
    const deps = stubs[name];
    return new vm.SyntheticModule(Object.keys(deps), function () {
      for (const [k, v] of Object.entries(deps)) this.setExport(k, v);
    }, { context });
  });
  await mod.evaluate();
  return { active, opened, closed, sync: mod.namespace.syncChatFeed };
}

test('chat-changes keeps a hidden same-workspace tab feed and drops it when disposed or detached', async () => {
  const { sync, active, opened, closed } = await loadChatChanges();
  // Real AgentChat starts before dispose() runs; verify both undefined and
  // explicit false disposed states stay subscribed while parked in-DOM.
  const chat = {
    p: { hostID: 'one', ws: 'ws', id: 'a', el: { isConnected: true } },
    el: { isConnected: true },
    mode: 'latest', identity: { session: 's' }, source: 'file', transcriptSize: 10,
    active: true, visible: true,
    canPoll() { return !this.disposed && this.active && this.visible; },
    isDead() { return false; },
    transcriptChanged() {},
  };
  sync(chat);
  await Promise.resolve();
  assert.equal(opened.length, 1);

  chat.visible = false; // same-workspace tab switch: pane hidden in DOM
  sync(chat);
  await Promise.resolve();
  assert.equal(closed.length, 0, 'hidden tab keeps its chat feed');
  assert.equal(active.has('one'), true);

  chat.p.el.isConnected = false; // workspace switch detaches pane element
  sync(chat);
  await Promise.resolve();
  assert.equal(closed.length, 1, 'detached cross-workspace pane unsubscribes');
  assert.equal(active.size, 0);

  chat.p.el.isConnected = true;
  chat.visible = true;
  sync(chat);
  await Promise.resolve();
  assert.equal(opened.length, 2);
  chat.visible = false;
  chat.disposed = true;
  sync(chat);
  await Promise.resolve();
  assert.equal(closed.length, 2, 'disposed pane unsubscribes');
  assert.equal(active.size, 0);

  // Legacy hidden pane without the active/visible lifecycle flags still
  // unsubscribes immediately (preserves the existing immediate-unsubscribe contract).
  const legacy = {
    p: { hostID: 'one', ws: 'ws', id: 'b' },
    mode: 'latest', identity: { session: 's' }, source: 'file', transcriptSize: 10,
    canPoll: () => false, isDead: () => false, transcriptChanged() {},
  };
  sync(legacy);
  await Promise.resolve();
  assert.equal(opened.length, 2);
  assert.equal(closed.length, 2);
});
