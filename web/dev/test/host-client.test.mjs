// U133/D41 P0: host-bound client, composite identity, one-time storage
// migration and async result ownership. DOM behavior is covered by
// web/dev/e2e-multihost.mjs. node --test web/dev/test/host-client.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

// state.js and api.js only need a storage and a window at import time.
const storage = new Map();
const localStorageStub = {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => { storage.set(k, String(v)); },
  removeItem: (k) => { storage.delete(k); },
  key: (i) => [...storage.keys()][i] ?? null,
  get length() { return storage.size; },
};
Object.defineProperty(globalThis, 'localStorage', { value: localStorageStub, configurable: true, writable: true });
globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };

const {
  HostError, HostScopedMap, HostScopedSet, SELF_HOST, activeClient, activeHostID, client, discoverHosts,
  hostDirectory, hostOf, pageHostID, resourceKey, sameWorkspace, setActiveHost,
  setHostDirectory, workspaceKey, workspaceRef, absoluteURL,
} = await import('../../js/host-client.js');
const {
  HOST_SCOPE_MARKER, LAYOUT_LAST_WS, LAYOUT_OWNER_KEY, LAYOUT_SAVED_AT, LAYOUT_WS, migrateLegacyStorage,
  parseSlot, storageSlot,
} = await import('../../js/host-storage.js');
const { api, apiFor, LiveSocket } = await import('../../js/api.js');
const { takePageKey, ensureMediaKey } = await import('../../js/page-key.js');
const { BrowserConnection } = await import('../../js/browser-client.js');
const state = await import('../../js/state.js');
const { cachedProfiles, refreshProfiles, rememberProfiles, editProfile } = await import('../../js/profiles-cache.js');

const A = '00000000-0000-0000-0000-00000000000a';
const B = '00000000-0000-0000-0000-00000000000b';
const MAC = '00000000-0000-0000-0000-000000000001';
const entry = (id, extra = {}) => ({ id, name: id, kind: 'remote', state: 'online', capabilities: [], ...extra });

function reset() {
  setHostDirectory([entry(A), entry(B), entry(MAC, { kind: 'local' })]);
  setActiveHost(SELF_HOST);
  storage.clear();
}
const code = (c) => (e) => e instanceof HostError && e.code === c;
const never = () => { throw new Error('no request may be sent'); };
const json = (body, status = 200) => ({ ok: status < 400, status, text: async () => JSON.stringify(body), json: async () => body });
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };

// ---------- routing ----------

test('self mode: every leaf URL and the fetch arguments pass through byte for byte', async (t) => {
  reset();
  for (const url of ['/api/terminals/t1/io?flow=1&since=9', '/api/watch?ws=w1&roots=%2Frepo', '/api/projects', '/api/image?ws=w1&path=%2F%E5%9B%BE.png']) {
    assert.equal(client(SELF_HOST).path(url), url);
  }
  const calls = t.mock.method(globalThis, 'fetch', async () => json({}));
  const init = { method: 'POST', credentials: 'same-origin', body: 'x' };
  await client(SELF_HOST).fetch('/api/workspaces/w1', init);
  assert.equal(calls.mock.callCount(), 1);
  assert.deepEqual(calls.mock.calls[0].arguments[0], '/api/workspaces/w1');
  assert.equal(calls.mock.calls[0].arguments[1], init, 'init is passed through untouched');
});

test('a local-kind directory entry (the Mac host UUID) keeps the leaf API', () => {
  reset();
  assert.equal(client(MAC).path('/api/projects'), '/api/projects');
});

test('a remote host maps /api/<rest> to /api/hosts/<id>/<rest>, query kept', () => {
  reset();
  assert.equal(client(A).path('/api/terminals/t1/io?flow=1&since=9'), `/api/hosts/${A}/terminals/t1/io?flow=1&since=9`);
  assert.equal(client(B).path('/api/image?ws=w1&path=%2Fa.png'), `/api/hosts/${B}/image?ws=w1&path=%2Fa.png`);
});

test('fetchRouted accepts only a URL this client produced, never another host or the registry', async (t) => {
  reset();
  const calls = t.mock.method(globalThis, 'fetch', async () => json({}));
  await client(SELF_HOST).fetchRouted('/api/image?ws=w&path=%2Fa.png', { credentials: 'same-origin' });
  assert.equal(calls.mock.calls[0].arguments[0], '/api/image?ws=w&path=%2Fa.png');
  await client(A).fetchRouted(`/api/hosts/${A}/image?ws=w`);
  assert.equal(calls.mock.calls[1].arguments[0], `/api/hosts/${A}/image?ws=w`);
  await assert.rejects(client(A).fetchRouted('/api/image?ws=w'), code('host_missing'), 'a leaf URL belongs to no remote client');
  await assert.rejects(client(SELF_HOST).fetchRouted(`/api/hosts/${A}/image`), code('host_missing'), 'the host registry is not a page resource');
  await assert.rejects(client(A).fetchRouted(`/api/hosts/${B}/image`), code('host_missing'), 'another host is refused');
  assert.equal(calls.mock.callCount(), 2, 'refusals send nothing');
});

test('leafPath never prefixes: a native message names the host separately (H2)', () => {
  reset();
  const leaf = '/api/image?ws=w1&path=%2Fa.png';
  assert.equal(client(A).leafPath(leaf), leaf, 'the shell expects the leaf path and routes by hostID');
  assert.equal(client(SELF_HOST).leafPath(leaf), leaf);
  assert.throws(() => client(A).leafPath('http://x/api/image'), code('host_missing'));
  assert.throws(() => client(A).leafPath('/api/hosts/x'), code('host_missing'));
});

test('leafPath refuses a host the page cannot route to (N9)', () => {
  reset();
  // Unknown and offline hosts fail like `path()` does, instead of becoming a
  // native message the shell silently drops (the page then waits 8 s).
  assert.throws(() => client('99999999-9999-4999-8999-999999999999').leafPath('/api/image?ws=w&path=%2Fa.png'), code('host_unknown'));
  setHostDirectory([entry(A, { state: 'offline' })]);
  assert.throws(() => client(A).leafPath('/api/image?ws=w&path=%2Fa.png'), code('host_offline'));
});

test('the host registry is unreachable through any client; only /api/ paths are accepted', () => {
  reset();
  for (const id of [SELF_HOST, A, MAC]) {
    for (const url of ['/api/hosts', '/api/hosts/', '/api/hosts?x=1', `/api/hosts/${A}/projects`, '/api/hosts/register']) {
      assert.throws(() => client(id).path(url), code('host_missing'), `${id} ${url}`);
    }
    for (const url of ['/projects', 'api/projects', 'http://evil.invalid/api/x', undefined, 3]) assert.throws(() => client(id).path(url), code('host_missing'), String(url));
  }
  assert.equal(client(A).path('/api/hostsfoo'), `/api/hosts/${A}/hostsfoo`, 'only the registry subtree is blocked');
});

test('an unknown host rejects with host_unknown and sends nothing — no fallback to the page host', async (t) => {
  reset();
  const calls = t.mock.method(globalThis, 'fetch', never);
  const ghost = '00000000-0000-0000-0000-0000000000ff';
  await assert.rejects(client(ghost).fetch('/api/projects'), code('host_unknown'));
  assert.throws(() => client(ghost).path('/api/projects'), (e) => e.status === 404);
  assert.throws(() => client(ghost).wsUrl('/api/x'), code('host_unknown'));
  assert.throws(() => client(ghost).openEventSource('/api/x'), code('host_unknown'));
  assert.throws(() => client(ghost).openXHR('POST', '/api/upload'), code('host_unknown'));
  assert.equal(calls.mock.callCount(), 0);
});

test('an offline host rejects with host_offline until the directory says online again', async (t) => {
  reset();
  setHostDirectory([entry(A, { state: 'offline' })]);
  const calls = t.mock.method(globalThis, 'fetch', async () => json([]));
  await assert.rejects(client(A).fetch('/api/projects'), (e) => code('host_offline')(e) && e.status === 503);
  assert.equal(calls.mock.callCount(), 0);
  setHostDirectory([entry(A)]);
  await client(A).fetch('/api/projects');
  assert.equal(calls.mock.calls[0].arguments[0], `/api/hosts/${A}/projects`);
});

test('a missing or malformed host id is host_missing, never a guess', () => {
  for (const ref of [undefined, null, '', {}, { hostID: '' }, 'a/b', 'x y', 7]) assert.throws(() => client(ref), code('host_missing'), String(ref));
  assert.equal(hostOf({ hostID: A }), A);
  assert.throws(() => workspaceRef(undefined, 'w1'), code('host_missing'));
});

test('websocket URLs keep the page origin and add only the host route; no location is an error', () => {
  reset();
  const prior = globalThis.location;
  try {
    globalThis.location = { protocol: 'http:', host: '127.0.0.1:7100', href: 'http://127.0.0.1:7100/' };
    assert.equal(client(SELF_HOST).wsUrl('/api/ui/events?ws=w'), 'ws://127.0.0.1:7100/api/ui/events?ws=w');
    assert.equal(client(A).wsUrl('/api/ui/events?ws=w'), `ws://127.0.0.1:7100/api/hosts/${A}/ui/events?ws=w`);
    globalThis.location = { protocol: 'https:', host: 'dev.example:443', href: 'https://dev.example/' };
    assert.equal(client(SELF_HOST).wsUrl('/api/x'), 'wss://dev.example:443/api/x');
    const opened = [];
    class Socket { constructor(url) { opened.push(url); } }
    client(A).openSocket('/api/bridge?ws=w', Socket);
    assert.deepEqual(opened, [`wss://dev.example:443/api/hosts/${A}/bridge?ws=w`]);
    assert.equal(absoluteURL(`/api/hosts/${A}/image?ws=w`), `https://dev.example/api/hosts/${A}/image?ws=w`);
    delete globalThis.location;
    assert.throws(() => client(SELF_HOST).wsUrl('/api/x'), code('host_missing'), 'no location.host fallback');
    assert.throws(() => absoluteURL('/api/x'), code('host_missing'));
  } finally {
    if (prior === undefined) delete globalThis.location; else globalThis.location = prior;
  }
});

test('EventSource and XMLHttpRequest are opened through the client route', (t) => {
  reset();
  const made = [];
  class FakeES { constructor(url) { made.push(['es', url]); } }
  class FakeXHR { open(method, url) { made.push(['xhr', method, url]); } }
  const saved = { EventSource: globalThis.EventSource, XMLHttpRequest: globalThis.XMLHttpRequest };
  globalThis.EventSource = FakeES; globalThis.XMLHttpRequest = FakeXHR;
  t.after(() => { for (const [k, v] of Object.entries(saved)) { if (v === undefined) delete globalThis[k]; else globalThis[k] = v; } });
  client(SELF_HOST).openEventSource('/api/ext/example/purge/events');
  client(A).openEventSource('/api/ext/example/purge/events');
  client(B).openXHR('POST', '/api/upload');
  assert.deepEqual(made, [
    ['es', '/api/ext/example/purge/events'],
    ['es', `/api/hosts/${A}/ext/example/purge/events`],
    ['xhr', 'POST', `/api/hosts/${B}/upload`],
  ]);
});

test('LiveSocket and BrowserConnection cannot be built without a client', () => {
  assert.throws(() => new LiveSocket('/api/x', {}), code('host_missing'));
  assert.throws(() => new BrowserConnection({ ws: 'w' }), code('host_missing'));
});

test('api follows the focused host at call time; apiFor(hostID) is fixed; an unknown host fails before any request', async (t) => {
  reset();
  const urls = [];
  t.mock.method(globalThis, 'fetch', async (url) => { urls.push(url); return json([]); });
  await api.projects();
  setActiveHost(A);
  await api.projects();
  await apiFor(B).projects();
  await apiFor(SELF_HOST).projects();
  assert.deepEqual(urls, ['/api/projects', `/api/hosts/${A}/projects`, `/api/hosts/${B}/projects`, '/api/projects']);
  assert.equal(activeHostID(), A);
  assert.equal(activeClient().hostID, A);
  urls.length = 0;
  await apiFor(B).tpsHistory();
  await apiFor(B).tpsHistory({ models: true });
  assert.deepEqual(urls, [`/api/hosts/${B}/tps/history?range=1h&step=60s`, `/api/hosts/${B}/tps/history?range=1h&step=60s&models=1`]);
  urls.length = 0;
  await assert.rejects(apiFor('00000000-0000-0000-0000-0000000000ff').projects(), code('host_unknown'));
  assert.deepEqual(urls, []);
});

// ---------- discovery ----------

const refreshHosts = async () => setHostDirectory(await discoverHosts());

test('discovery: 404 means a single-host page; a failed read is an error that keeps the directory', async (t) => {
  reset();
  const calls = t.mock.method(globalThis, 'fetch', async () => ({ ok: false, status: 404, json: async () => ({}) }));
  assert.deepEqual(await discoverHosts(), []);
  assert.equal(calls.mock.calls[0].arguments[0], '/api/hosts', 'the one bare request is the directory read');
  calls.mock.mockImplementation(async () => ({ ok: false, status: 500, json: async () => ({}) }));
  await assert.rejects(refreshHosts(), code('host_unreachable'));
  calls.mock.mockImplementation(async () => { throw new TypeError('network'); });
  await assert.rejects(refreshHosts(), TypeError);
  calls.mock.mockImplementation(async () => ({ ok: true, status: 200, json: async () => ({ not: 'a list' }) }));
  await assert.rejects(refreshHosts(), code('host_unreachable'));
  assert.ok(hostDirectory().has(A), 'the directory survived every failure');
  calls.mock.mockImplementation(async () => ({ ok: true, status: 200, json: async () => [entry(B, { state: 'offline' })] }));
  await refreshHosts();
  assert.equal(hostDirectory().has(A), false);
  assert.equal(hostDirectory().get(B).state, 'offline');
  assert.ok(hostDirectory().has(pageHostID()), 'the page\'s own daemon is always listed');
});

test('focusing a host the directory does not list is host_unknown; the focus does not move', () => {
  reset();
  assert.throws(() => setActiveHost('00000000-0000-0000-0000-0000000000ff'), code('host_unknown'));
  assert.equal(activeHostID(), SELF_HOST);
});

// ---------- composite identity ----------

test('HostScopedMap: the same id on two hosts never collides; bound() addresses a host explicitly', () => {
  reset();
  const m = new HostScopedMap();
  setActiveHost(A); m.set('t1', 'on-A'); m.set('t2', 'A2');
  setActiveHost(B); assert.equal(m.has('t1'), false); assert.equal(m.size, 0);
  m.set('t1', 'on-B');
  assert.equal(m.get('t1'), 'on-B');
  assert.equal(m.bound(A).get('t1'), 'on-A');
  assert.equal(m.bound(A).size, 2);
  m.clear();
  assert.equal(m.size, 0); assert.equal(m.bound(A).size, 2, 'clear() only empties the focused host\'s slice');
  assert.deepEqual(m.hosts().sort(), [A, B].sort());
  setActiveHost(A);
  assert.deepEqual([...m], [['t1', 'on-A'], ['t2', 'A2']]);
});

test('HostScopedMap and HostScopedSet expose real iterators', () => {
  reset();
  const m = new HostScopedMap([], undefined);
  m.set('a', 1); m.set('b', 2);
  for (const it of [m.keys(), m.values(), m.entries(), m[Symbol.iterator]()]) assert.equal(typeof it.next, 'function');
  assert.deepEqual([...m.keys()], ['a', 'b']); assert.deepEqual([...m.values()], [1, 2]);
  const seen = []; m.forEach((v, k) => seen.push([k, v])); assert.deepEqual(seen, [['a', 1], ['b', 2]]);
  const s = new HostScopedSet();
  s.add('x'); s.add('y');
  assert.equal(typeof s.values().next, 'function');
  assert.deepEqual([...s], ['x', 'y']);
  assert.equal(s.values().next().value, 'x');
  setActiveHost(A);
  assert.equal(s.has('x'), false, 'another host does not see the slice');
  assert.equal(s.bound(SELF_HOST).has('x'), true);
});

test('composite keys keep the host: same id, different host, different key', () => {
  assert.notEqual(resourceKey(A, 'run', 'r1'), resourceKey(B, 'run', 'r1'));
  assert.notEqual(resourceKey(A, 'run', 'r1'), resourceKey(A, 'terminal', 'r1'));
  assert.notEqual(workspaceKey(A, 'w1'), workspaceKey(B, 'w1'));
  assert.throws(() => resourceKey(undefined, 'run', 'r1'), code('host_missing'));
  assert.equal(sameWorkspace(workspaceRef(A, 'w1'), workspaceRef(A, 'w1')), true);
  assert.equal(sameWorkspace(workspaceRef(A, 'w1'), workspaceRef(B, 'w1')), false);
  assert.ok(Object.isFrozen(workspaceRef(A, 'w1')));
});

// ---------- storage ----------

test('one-time migration: legacy keys move to host-scoped names, old keys are removed, a marker is written', () => {
  const s = new Map([
    ['loom.ws.w1', '{"ctx":"a"}'], ['loom.layout.savedAt.w1', '5'], ['loom.lastWs', '"w1"'], ['loom.closed.w1', '[]'],
    ['loom.sidebar.projects.collapsed', '["p"]'], ['loom.fork.recent', '["claude"]'], ['loom.settings', '{"x":1}'], ['unrelated', 'keep'],
  ]);
  const store = { get length() { return s.size; }, key: (i) => [...s.keys()][i] ?? null, getItem: (k) => (s.has(k) ? s.get(k) : null), setItem: (k, v) => s.set(k, v), removeItem: (k) => s.delete(k) };
  const r = migrateLegacyStorage(store, A);
  assert.equal(r.done, true);
  assert.equal(s.get(storageSlot(LAYOUT_WS, A, 'w1')), '{"ctx":"a"}');
  assert.equal(s.get(storageSlot(LAYOUT_SAVED_AT, A, 'w1')), '5');
  assert.equal(s.get(storageSlot(LAYOUT_LAST_WS, A)), '"w1"');
  assert.equal(s.get(storageSlot('loom.closed', A, 'w1')), '[]');
  assert.equal(s.get(storageSlot('loom.sidebar.projects.collapsed', A)), '["p"]');
  assert.equal(s.get(storageSlot('loom.fork.recent', A)), '["claude"]');
  for (const old of ['loom.ws.w1', 'loom.layout.savedAt.w1', 'loom.lastWs', 'loom.closed.w1', 'loom.sidebar.projects.collapsed', 'loom.fork.recent']) assert.equal(s.has(old), false, old);
  assert.equal(s.get('loom.settings'), '{"x":1}', 'window-wide settings are not host data');
  assert.equal(s.get('unrelated'), 'keep');
  assert.equal(s.get(HOST_SCOPE_MARKER), '1');
  s.set('loom.ws.w2', 'late');
  assert.equal(migrateLegacyStorage(store, B).done, true);
  assert.equal(s.get('loom.ws.w2'), 'late', 'after the marker nothing is touched again');
});

test('migration: layout keys follow the origin\'s recorded owner, other keys retain that owner until page-state hydration; an existing target wins', () => {
  const s = new Map([
    [LAYOUT_OWNER_KEY, B], ['loom.ws.w1', 'layout'], ['loom.layout.savedAt.w1', '9'], ['loom.lastWs', '"w1"'],
    ['loom.restore.w1', 'snap'], ['loom.ctxMru', '["x"]'], [storageSlot(LAYOUT_WS, B, 'w9'), 'already'], ['loom.ws.w9', 'stale'],
  ]);
  const store = { get length() { return s.size; }, key: (i) => [...s.keys()][i] ?? null, getItem: (k) => (s.has(k) ? s.get(k) : null), setItem: (k, v) => s.set(k, v), removeItem: (k) => s.delete(k) };
  migrateLegacyStorage(store, A);
  assert.equal(s.get(storageSlot(LAYOUT_WS, B, 'w1')), 'layout');
  assert.equal(s.get(storageSlot(LAYOUT_LAST_WS, B)), '"w1"');
  assert.equal(s.has(storageSlot(LAYOUT_WS, A, 'w1')), false, 'the previous owner\'s layout is not handed to this host');
  assert.equal(s.get(storageSlot('loom.restore', B, 'w1')), 'snap');
  assert.equal(s.get(storageSlot('loom.ctxMru', B)), '["x"]');
  assert.equal(s.has(storageSlot('loom.restore', A, 'w1')), false, 'foreign restore state is never relabelled to the page host');
  assert.equal(s.get(storageSlot(LAYOUT_WS, B, 'w9')), 'already');
  assert.equal(s.has('loom.ws.w9'), false);
});

test('migration failure leaves the old key in place and writes no marker, so the next load retries', () => {
  const s = new Map([['loom.ws.w1', 'a'], ['loom.ws.w2', 'b']]);
  const store = {
    get length() { return s.size; }, key: (i) => [...s.keys()][i] ?? null, getItem: (k) => (s.has(k) ? s.get(k) : null),
    setItem: (k, v) => { if (k.endsWith('.w2')) throw new Error('quota'); s.set(k, v); }, removeItem: (k) => s.delete(k),
  };
  const r = migrateLegacyStorage(store, A);
  assert.equal(r.done, false);
  assert.equal(s.get('loom.ws.w2'), 'b');
  assert.equal(s.has(HOST_SCOPE_MARKER), false);
});

test('after the marker, an unscoped layout key is never read: loadUi reads the host-scoped key only', () => {
  reset();
  storage.set(HOST_SCOPE_MARKER, '1');
  storage.set('loom.ws.w1', JSON.stringify({ ctx: 'root:/legacy' }));
  assert.notEqual(state.loadUi('w1', SELF_HOST).ctx, 'root:/legacy');
  storage.set(storageSlot(LAYOUT_WS, SELF_HOST, 'w1'), JSON.stringify({ ctx: 'root:/self' }));
  assert.equal(state.loadUi('w1', SELF_HOST).ctx, 'root:/self');
  assert.notEqual(state.loadUi('w1', A).ctx, 'root:/self', 'the same workspace id on another host has its own layout');
});

test('storage slots are host-qualified and parse back', () => {
  assert.equal(storageSlot('loom.ws', A, 'w1'), `loom.ws.${A}.w1`);
  assert.deepEqual(parseSlot(`loom.ws.${A}.w1`, 'loom.ws'), { hostID: A, id: 'w1' });
  assert.equal(parseSlot('loom.ws.w1', 'loom.ws'), null);
  assert.equal(parseSlot(`loom.closed.${A}.w1`, 'loom.ws'), null);
});

// ---------- async result ownership ----------

test('a slow answer from the host the page left is not written into the new focus', async (t) => {
  reset();
  const slow = { projects: deferred(), workspaces: deferred(), projectLayout: deferred() };
  t.mock.method(globalThis, 'fetch', async (url) => {
    if (url === '/api/projects') return slow.projects.promise;
    if (url === '/api/workspaces') return slow.workspaces.promise;
    if (url === '/api/project-layout') return slow.projectLayout.promise;
    if (url === `/api/hosts/${A}/projects`) return json([{ id: 'p', name: 'project on A' }]);
    if (url === `/api/hosts/${A}/workspaces`) return json([{ id: 'w', name: 'workspace on A', projectId: 'p' }]);
    if (url === `/api/hosts/${A}/project-layout`) return json({ groups: [{ id: 'g', name: 'group on A', projectIds: ['p'] }], pinnedWorkspaces: ['w'] });
    throw new Error('unexpected ' + url);
  });
  const staleRefresh = state.refreshProjectViews(); // under the page's own host
  setActiveHost(A);
  await state.refreshProjectViews(); // fast answer from the new focus
  slow.projects.resolve(json([{ id: 'p', name: 'project on self' }]));
  slow.workspaces.resolve(json([{ id: 'w', name: 'workspace on self', projectId: 'p' }]));
  slow.projectLayout.resolve(json({ groups: [{ id: 'g', name: 'group on self', projectIds: ['p'] }], pinnedWorkspaces: ['w'] }));
  await staleRefresh;
  assert.deepEqual(state.app.projects.map((p) => p.name), ['project on A']);
  assert.deepEqual(state.app.workspaces.map((w) => [w.name, w.hostID]), [['workspace on A', A]]);
  assert.equal(state.app.projectLayout.groups[0].name, 'group on A');
});

test('an answer for the still-focused host is applied and every row carries its host', async (t) => {
  reset();
  t.mock.method(globalThis, 'fetch', async (url) => {
    if (url.endsWith('/project-layout')) return json({ groups: [], pinnedWorkspaces: [] });
    return json(url.endsWith('/projects') ? [{ id: 'p', name: 'P' }] : [{ id: 'w', name: 'W', projectId: 'p' }]);
  });
  await state.refreshProjectViews();
  assert.deepEqual(state.app.projects.map((p) => p.hostID), [SELF_HOST]);
  assert.deepEqual(state.app.workspaces.map((w) => w.hostID), [SELF_HOST]);
});

test('refreshProfiles does not store another host\'s answer', async (t) => {
  reset();
  state.app.profiles = [];
  const slow = deferred();
  t.mock.method(globalThis, 'fetch', async () => slow.promise);
  const pending = refreshProfiles();
  setActiveHost(B);
  slow.resolve(json([{ name: 'claude' }]));
  assert.deepEqual((await pending).map((p) => p.name), ['claude'], 'the caller still gets the list it asked for');
  assert.deepEqual(state.app.profiles, [], 'but the focused host\'s list is untouched');
});

test('focusRef/stillFocused compare host and workspace', () => {
  reset();
  state.app.wsId = 'w1';
  const ref = state.focusRef();
  assert.equal(state.stillFocused(ref), true);
  setActiveHost(A);
  assert.equal(state.stillFocused(ref), false, 'same workspace id on another host is not the same focus');
  setActiveHost(SELF_HOST);
  state.app.wsId = 'w2';
  assert.equal(state.stillFocused(ref), false);
  state.app.wsId = null;
});

test('a remote editor session is asked from the local router, never through a host prefix', async (t) => {
  reset();
  const expiresAt = new Date(Date.now() + 300_000).toISOString();
  const calls = t.mock.method(globalThis, 'fetch', async () =>
    ({ ok: true, status: 200, text: async () => JSON.stringify({ origin: 'http://127.0.0.1:52002', expiresAt }) }));
  assert.deepEqual(await client(A).editor(false, { 'X-Loom-Session': 'page-key-one' }), { origin: 'http://127.0.0.1:52002', expiresAt });
  assert.equal(calls.mock.calls[0].arguments[0], `/api/hosts/${A}/editor`);
  assert.equal(calls.mock.calls[0].arguments[1].method, 'POST');
  assert.equal(calls.mock.calls[0].arguments[1].credentials, 'same-origin');
  assert.deepEqual(calls.mock.calls[0].arguments[1].headers, { Accept: 'application/json', 'X-Loom-Session': 'page-key-one' });
  await client(A).editor(true, { 'X-Loom-Session': 'page-key-two' });
  assert.equal(calls.mock.calls[1].arguments[0], `/api/hosts/${A}/editor?refresh=1`, 'renewal asks for a rotation');
  assert.deepEqual(calls.mock.calls[1].arguments[1].headers, { Accept: 'application/json', 'X-Loom-Session': 'page-key-two' }, 'renewal uses its supplied current key');

  for (const [id, code] of [[SELF_HOST, 'host_missing'], [MAC, 'host_missing']]) {
    await assert.rejects(client(id).editor(), (e) => e instanceof HostError && e.code === code, `${id} has no E_host`);
  }
  setHostDirectory([entry(A, { state: 'offline' })]);
  await assert.rejects(client(A).editor(), (e) => e instanceof HostError && e.code === 'host_offline');
  setHostDirectory([entry(B)]);
  await assert.rejects(client(A).editor(), (e) => e instanceof HostError && e.code === 'host_unknown');
});

test('HostScopedMap/HostScopedSet cache bound views while keeping live data and validating host IDs', () => {
  reset();
  const m = new HostScopedMap();
  const mA1 = m.bound(A);
  const mA2 = m.bound(A);
  const mARef = m.bound({ hostID: A });
  const mAChained = mA1.bound(A);
  assert.equal(mA1, mA2);
  assert.equal(mA1, mARef);
  assert.equal(mA1, mAChained);
  assert.equal(mA1.bound(B), m.bound(B));
  assert.notEqual(mA1, m.bound(B));

  mA1.set('k', 1);
  assert.equal(mA2.get('k'), 1);
  setActiveHost(A);
  assert.equal(m.get('k'), 1);
  m.delete('k');
  assert.equal(mA1.has('k'), false);
  mA1.set('k2', 2);
  mA2.clear();
  assert.equal(m.size, 0);
  assert.throws(() => m.bound('bad/host'), code('host_missing'));
  assert.throws(() => m.bound(null), code('host_missing'));

  const s = new HostScopedSet();
  const sA1 = s.bound(A);
  const sA2 = s.bound(A);
  assert.equal(sA1, sA2);
  assert.equal(sA1, s.bound({ hostID: A }));
  assert.equal(sA1.bound(B), s.bound(B));
  sA1.add('v1');
  assert.equal(sA2.has('v1'), true);
  assert.equal(s.has('v1'), true);
  s.clear();
  assert.equal(sA1.size, 0);
  assert.throws(() => s.bound(''), code('host_missing'));
});

test('HostClient route singletons, fragment registry blocking, and route-before-leaf error precedence', () => {
  reset();
  const cSelf = client(SELF_HOST);
  const cRemote = client(A);
  assert.equal(client(SELF_HOST), cSelf);
  assert.equal(client(A), cRemote);
  assert.equal(cSelf.route, client(MAC).route);
  assert.ok(Object.isFrozen(cSelf.route));
  assert.ok(Object.isFrozen(cRemote.route));
  assert.equal(cRemote.route, client(B).route);
  assert.throws(() => cSelf.path('/api/hosts#frag'), code('host_missing'));
  assert.throws(() => cRemote.leafPath('/api/hosts#frag'), code('host_missing'));
  assert.equal(cRemote.leafPath('/api/hostsfoo'), '/api/hostsfoo');

  const ghost = '00000000-0000-0000-0000-0000000000fe';
  assert.throws(() => client(ghost).path('/not-api'), code('host_unknown'));
  assert.throws(() => client(ghost).leafPath('/api/hosts'), code('host_unknown'));
  setHostDirectory([entry(A, { state: 'offline' })]);
  assert.throws(() => client(A).path('/not-api'), code('host_offline'));
  assert.throws(() => client(A).leafPath('/api/hosts'), code('host_offline'));
});

test('Bug #09: HostClient injects X-Loom-Session on fetch/fetchRouted/editor/discoverHosts and ?mk= on openEventSource without mutating caller init', async (t) => {
  reset();
  const K = 'aa'.repeat(32);
  const M = 'bb'.repeat(32);
  const mem = new Map();
  const st = { getItem: (k) => mem.get(k) ?? null, setItem: (k, v) => mem.set(k, String(v)), removeItem: (k) => mem.delete(k) };
  takePageKey({ hash: '#loom-key=' + K, pathname: '/', search: '' }, st, null);
  await ensureMediaKey(async () => ({ ok: true, status: 200, json: async () => ({ key: M }) }), st);
  t.after(() => { takePageKey({ hash: '', pathname: '/', search: '' }, { getItem: () => null }, null); });

  const calls = t.mock.method(globalThis, 'fetch', async () => json([]));

  // 1. fetch(leaf) with undefined init and plain object init (does not mutate init)
  await client(SELF_HOST).fetch('/api/health');
  assert.deepEqual(calls.mock.calls[0].arguments[1], { headers: { 'X-Loom-Session': K } });

  const initPlain = { method: 'GET', credentials: 'same-origin', headers: { Accept: 'application/json' } };
  await client(SELF_HOST).fetch('/api/projects', initPlain);
  assert.deepEqual(initPlain.headers, { Accept: 'application/json' }, 'caller init.headers must not be mutated');
  assert.deepEqual(calls.mock.calls[1].arguments[1].headers, { Accept: 'application/json', 'X-Loom-Session': K });

  // 2. Existing X-Loom-Session header is preserved (case-insensitive)
  const initExisting = { method: 'GET', headers: { 'x-loom-session': 'custom-key' } };
  await client(SELF_HOST).fetch('/api/projects', initExisting);
  assert.equal(calls.mock.calls[2].arguments[1], initExisting);

  // 3. Headers instance and entry-array headers preserved without mutation
  const hdrs = new Headers({ Accept: 'text/plain' });
  await client(SELF_HOST).fetchRouted('/api/image?ws=w1', { credentials: 'same-origin', headers: hdrs });
  assert.equal(hdrs.has('X-Loom-Session'), false, 'caller Headers instance not mutated');
  assert.equal(calls.mock.calls[3].arguments[1].headers instanceof Headers, true);
  assert.equal(calls.mock.calls[3].arguments[1].headers.get('X-Loom-Session'), K);
  assert.equal(calls.mock.calls[3].arguments[1].headers.get('Accept'), 'text/plain');

  const arrHdrs = [['Accept', 'application/octet-stream']];
  await client(A).fetchRouted(`/api/hosts/${A}/image?ws=w1`, { headers: arrHdrs });
  assert.equal(arrHdrs.length, 1, 'caller array headers not mutated');
  assert.deepEqual(calls.mock.calls[4].arguments[1].headers, [['Accept', 'application/octet-stream'], ['X-Loom-Session', K]]);

  // 4. discoverHosts() includes X-Loom-Session
  await discoverHosts();
  assert.equal(calls.mock.calls[5].arguments[0], '/api/hosts');
  assert.deepEqual(calls.mock.calls[5].arguments[1].headers, { Accept: 'application/json', 'X-Loom-Session': K });

  // 5. editor() includes X-Loom-Session when not supplied, and preserves caller's when supplied
  calls.mock.mockImplementation(async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ origin: 'http://127.0.0.1:52002', expiresAt: new Date().toISOString() }) }));
  await client(A).editor(false);
  assert.deepEqual(calls.mock.calls[6].arguments[1].headers, { Accept: 'application/json', 'X-Loom-Session': K });
  await client(A).editor(true, { 'X-Loom-Session': 'override-key' });
  assert.deepEqual(calls.mock.calls[7].arguments[1].headers, { Accept: 'application/json', 'X-Loom-Session': 'override-key' });

  // 6. openEventSource wraps routed path with ?mk=
  const opened = [];
  class FakeES { constructor(url) { opened.push(url); } }
  const savedES = globalThis.EventSource;
  globalThis.EventSource = FakeES;
  t.after(() => { if (savedES === undefined) delete globalThis.EventSource; else globalThis.EventSource = savedES; });
  client(SELF_HOST).openEventSource('/api/review/events?ws=w1');
  client(A).openEventSource('/api/ext/example/purge/events');
  assert.deepEqual(opened, [
    `/api/review/events?ws=w1&mk=${M}`,
    `/api/hosts/${A}/ext/example/purge/events?mk=${M}`,
  ]);
});

test('CLI catalog joins fresh scans and never repaints a completed edit with an older reply', async (t) => {
  reset();
  const scans = [deferred(), deferred(), deferred()];
  let calls = 0;
  t.mock.method(globalThis, 'fetch', async (url) => {
    assert.equal(url.endsWith('?rescan=1'), calls === 1);
    return scans[calls++].promise;
  });
  const first = refreshProfiles();
  assert.equal(refreshProfiles(), first);
  const rescan = refreshProfiles(SELF_HOST, { rescan: true });
  assert.equal(refreshProfiles(), rescan);
  assert.equal(refreshProfiles(SELF_HOST, { rescan: true }), rescan);
  scans[0].resolve(json([{ name: 'older' }]));
  scans[1].resolve(json([{ name: 'new' }]));
  assert.deepEqual(await first, [{ name: 'new' }]);
  assert.equal(await rescan, cachedProfiles());
  const stale = refreshProfiles();
  rememberProfiles([], SELF_HOST);
  scans[2].resolve(json([{ name: 'before edit' }]));
  assert.deepEqual(await stale, []);
  assert.deepEqual(cachedProfiles(), []);
  assert.deepEqual(state.app.profiles, []);
  assert.equal(calls, 3);
});

test('a delayed failed read cannot replace a completed rescan or the next host', async (t) => {
  reset();
  const old = deferred();
  t.mock.method(globalThis, 'fetch', async (url) =>
    url.endsWith('rescan=1') ? json([{ name: 'current' }]) : old.promise);
  const pending = refreshProfiles();
  await refreshProfiles(SELF_HOST, { rescan: true });
  setActiveHost(B);
  rememberProfiles([{ name: 'private' }], B);
  old.resolve(json({ error: 'old list' }, 400));
  assert.deepEqual(await pending, [{ name: 'current' }]);
  assert.deepEqual(state.app.profiles, [{ name: 'private' }]);
  assert.deepEqual(cachedProfiles(SELF_HOST), [{ name: 'current' }]);
  assert.deepEqual(cachedProfiles(), [{ name: 'private' }]);
  assert.equal(JSON.parse(storage.get(storageSlot('loom.agent.profiles', B)))[0].name, 'private');
});


test('CLI edits serialize per host and dropping a host cancels queued writes and its cache', async t => {
  reset();
  const { bus } = await import('../../js/util.js');
  const first = deferred(), writes = [];
  t.mock.method(globalThis, 'fetch', async (url, opts) => {
    writes.push([url, JSON.parse(opts.body).action]);
    return writes.length === 1 ? first.promise : json([{ name: 'other' }]);
  });
  const add = editProfile(A, { action: 'add', name: 'stale' });
  const hide = editProfile(A, { action: 'hide', command: 'stale' });
  await editProfile(B, { action: 'add', name: 'other' });
  assert.equal(writes.length, 2);
  assert.match(writes[1][0], new RegExp(B));
  bus.emit('hosts-removed', [A]);
  first.resolve(json([{ name: 'stale' }]));
  await add;
  await assert.rejects(hide, /主机已移除/);
  assert.equal(writes.length, 2);
  assert.equal(cachedProfiles(A), null);
  assert.deepEqual(cachedProfiles(B), [{ name: 'other' }]);
});
