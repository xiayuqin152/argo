// Real api/HostClient transport and bgtasks refresh, with only DOM/pane
// dependencies stubbed. Run with --experimental-vm-modules; no browser/server.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';

globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible' };
const { api, apiFor, ApiError } = await import('../../js/api.js');
const { app } = await import('../../js/state.js');
const { setActiveHost, setHostDirectory } = await import('../../js/host-client.js');
const A = 'read-host-a', B = 'read-host-b';
const flush = () => new Promise((resolve) => setImmediate(resolve));
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };
const data = (id, extra = {}) => ({ tasks: [{ id, state: 'running' }], more: 2, unreadable: [], capacity: { active: 1, rows: [] }, ...extra });
const answer = (value, etag = '"v1"', status = 200) => new Response(status === 304 ? null : JSON.stringify(value), { status, headers: { ETag: etag } });

function reset() {
  setHostDirectory([A, B].map((id) => ({ id, name: id, kind: 'remote', state: 'online' })));
  setActiveHost(A); app.wsId = 'same-ws';
}

async function background() {
  const listeners = new Map(), visibility = [], intervals = [], errors = [], events = [];
  const bus = {
    on(name, fn) { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); },
    emit(name) { events.push(name); for (const fn of listeners.get(name) || []) fn(); },
  };
  const document = { hidden: false, addEventListener: (name, fn) => { if (name === 'visibilitychange') visibility.push(fn); } };
  let stringifies = 0;
  const trackedJSON = Object.create(JSON);
  trackedJSON.stringify = (...args) => { stringifies++; return JSON.stringify(...args); };
  const context = vm.createContext({ document, JSON: trackedJSON, setInterval: (fn, ms) => { intervals.push({ fn, ms }); return 1; } });
  const path = process.env.BGTASKS_READ_SOURCE || new URL('../../js/bgtasks.js', import.meta.url);
  const module = new vm.SourceTextModule(await fs.readFile(path, 'utf8'), { context });
  const stubs = {
    './api.js': { api, apiFor },
    './state.js': { app },
    './util.js': { bus, store: { get: (_key, fallback) => fallback, set() {} } },
    './terminals.js': { addPane() {}, revealPane() {}, allPanes: () => [] },
    './ui.js': { toast() {}, toastError: (prefix, e) => errors.push({ prefix, e }) },
  };
  await module.link((name) => {
    const values = stubs[name]; assert.ok(values, `unexpected import ${name}`);
    return new vm.SyntheticModule(Object.keys(values), function () { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context });
  });
  await module.evaluate();
  return { ...module.namespace, document, bus, errors, events, intervals, visible: () => visibility.forEach((fn) => fn()), stringifies: () => stringifies };
}

test('tasks transport returns conditional metadata, preserves plain consumers and scopes dedupe by validator', async (t) => {
  reset();
  const value = data('first');
  const fetch = t.mock.method(globalThis, 'fetch', async () => answer(value));
  assert.deepEqual(await api.tasks('same-ws'), value, 'existing consumers still receive JSON');
  assert.deepEqual(await apiFor(A).tasks('same-ws', {}), { data: value, etag: '"v1"', notModified: false });
  assert.equal(fetch.mock.calls[1].arguments[1].headers?.['If-None-Match'], undefined, 'no validator until a local result exists');
  fetch.mock.mockImplementation(async () => answer(null, '"v1"', 304));
  const parse = t.mock.method(JSON, 'parse');
  assert.deepEqual(await apiFor(A).tasks('same-ws', { etag: '"v1"' }), { data: null, etag: '"v1"', notModified: true });
  assert.equal(parse.mock.callCount(), 0, '304 never parses JSON');
  assert.equal(fetch.mock.calls[2].arguments[1].headers?.['If-None-Match'], '"v1"');
  await assert.rejects(apiFor(A).tasks('same-ws'), (e) => e instanceof ApiError && e.status === 304, 'plain reads do not silently accept 304');
  const pending = [];
  fetch.mock.mockImplementation(() => { const d = deferred(); pending.push(d); return d.promise; });
  const reads = [apiFor(A).tasks('same-ws', { etag: '"one"' }), apiFor(A).tasks('same-ws', { etag: '"two"' }), apiFor(A).tasks('same-ws')];
  assert.equal(pending.length, 3, 'different validators and response shapes cannot share an in-flight read');
  pending.forEach((d) => d.resolve(answer(value)));
  await Promise.all(reads);
});

test('unchanged 304 reuses rows, more and capacity without parsing or stringify; changed 200 updates them', async (t) => {
  reset();
  const value = data('first');
  const fetch = t.mock.method(globalThis, 'fetch', async () => answer(value));
  const bg = await background();
  await bg.refreshBgTasks();
  const rows = bg.bgTasks(app.wsId), capacity = bg.bgCapacity();
  assert.equal(rows[0].id, 'first'); assert.equal(bg.bgTasksMore(app.wsId), 2);
  const parsed = t.mock.method(JSON, 'parse'), stringified = bg.stringifies();
  fetch.mock.mockImplementation(async () => answer(null, '"v1"', 304));
  await bg.refreshBgTasks();
  assert.equal(bg.bgTasks(app.wsId), rows); assert.equal(bg.bgCapacity(), capacity);
  assert.equal(parsed.mock.callCount(), 0); assert.equal(bg.stringifies(), stringified);
  assert.equal(bg.events.filter((x) => x === 'bgtasks').length, 1);
  fetch.mock.mockImplementation(async () => answer(data('changed', { more: 8, capacity: { active: 7, rows: [] } }), '"v2"'));
  await bg.refreshBgTasks();
  assert.equal(bg.bgTasks(app.wsId)[0].id, 'changed'); assert.equal(bg.bgTasksMore(app.wsId), 8); assert.equal(bg.bgCapacity().active, 7);
  assert.equal(bg.errors.length, 0);
});

test('first 304 and HTTP/format failures are explicit errors, never empty successes or silent stale reads', async (t) => {
  reset();
  const fetch = t.mock.method(globalThis, 'fetch', async () => answer(null, '"unexpected"', 304));
  const bg = await background();
  await bg.refreshBgTasks();
  assert.equal(bg.bgTasks(app.wsId).length, 0); assert.equal(bg.bgCapacity(), null);
  assert.match(bg.errors[0].e.message, /304/); assert.equal(bg.events.length, 0);
  fetch.mock.mockImplementation(async () => answer(data('good')));
  await bg.refreshBgTasks();
  assert.equal(fetch.mock.calls[1].arguments[1].headers?.['If-None-Match'], undefined);
  fetch.mock.mockImplementation(async () => answer({ error: 'read refused' }, '', 500));
  await bg.refreshBgTasks();
  assert.equal(bg.errors[1].e.status, 500); assert.equal(bg.bgTasks(app.wsId)[0].id, 'good');
  fetch.mock.mockImplementation(async () => answer({ unexpected: [] }, '"bad"'));
  await bg.refreshBgTasks();
  assert.match(bg.errors[2].e.message, /响应格式异常/);
  fetch.mock.mockImplementation(async () => answer(null, '"v1"', 304));
  await bg.refreshBgTasks();
  assert.equal(fetch.mock.calls.at(-1).arguments[1].headers?.['If-None-Match'], '"v1"', 'failed data never replaces the validated snapshot');
});

test('host/workspace switches isolate validators and late old-host responses, including identical workspace IDs', async (t) => {
  reset();
  const old = deferred();
  const fetch = t.mock.method(globalThis, 'fetch', () => old.promise);
  const bg = await background();
  const before = bg.refreshBgTasks();
  setActiveHost(B);
  fetch.mock.mockImplementation(async () => answer(data('host-b'), '"host-b"'));
  await bg.refreshBgTasks();
  assert.equal(fetch.mock.calls[1].arguments[0], `/api/hosts/${B}/tasks?ws=same-ws`);
  assert.equal(fetch.mock.calls[1].arguments[1].headers?.['If-None-Match'], undefined);
  old.resolve(answer(data('late-host-a'), '"host-a"')); await before;
  assert.equal(bg.bgTasks(app.wsId)[0].id, 'host-b');
  setActiveHost(A);
  assert.equal(bg.bgTasks(app.wsId).length, 0); assert.equal(bg.bgCapacity(), null);
  fetch.mock.mockImplementation(async () => answer(data('host-a'), '"host-a"'));
  await bg.refreshBgTasks();
  assert.equal(fetch.mock.calls.at(-1).arguments[1].headers?.['If-None-Match'], undefined);
  app.wsId = 'other-query';
  await bg.refreshBgTasks();
  assert.match(fetch.mock.calls.at(-1).arguments[0], /ws=other-query$/);
  assert.equal(fetch.mock.calls.at(-1).arguments[1].headers?.['If-None-Match'], undefined);
});

test('workspace sequence discards an older same-host read after a fresh list, including its validator', async (t) => {
  reset();
  const fetch = t.mock.method(globalThis, 'fetch', async () => answer(data('initial'), '"old"'));
  const bg = await background(); bg.initBgTasks(); await flush();
  const slow = deferred();
  fetch.mock.mockImplementation(() => slow.promise);
  const before = bg.refreshBgTasks();
  fetch.mock.mockImplementation(async () => answer(data('newest'), '"new"'));
  bg.bus.emit('workspace'); await flush();
  slow.resolve(answer(data('older'), '"older"')); await before;
  assert.equal(bg.bgTasks(app.wsId)[0].id, 'newest');
  fetch.mock.mockImplementation(async () => answer(null, '"new"', 304));
  await bg.refreshBgTasks();
  assert.equal(fetch.mock.calls.at(-1).arguments[1].headers?.['If-None-Match'], '"new"');
  // An old response also stays retired across host A -> B -> A while hidden.
  const retired = deferred();
  fetch.mock.mockImplementation(() => retired.promise);
  const retiring = bg.refreshBgTasks();
  bg.document.hidden = true;
  setActiveHost(B); bg.bus.emit('host'); setActiveHost(A); bg.bus.emit('host');
  retired.resolve(answer(data('retired'), '"retired"')); await retiring;
  assert.equal(bg.bgTasks(app.wsId).length, 0);
});

test('visibility and background polling stay intact, and unchanged keepFull capacity repaints reminders', async (t) => {
  reset();
  const value = data('first', { capacity: { rows: [{ keepFull: true, free: 2 }] } });
  const fetch = t.mock.method(globalThis, 'fetch', async () => answer(value));
  const bg = await background(); bg.document.hidden = true; bg.initBgTasks();
  assert.equal(fetch.mock.callCount(), 0);
  assert.equal(bg.intervals.length, 1); assert.equal(bg.intervals[0].ms, 10000);
  await bg.intervals[0].fn(); assert.equal(fetch.mock.callCount(), 0);
  bg.document.hidden = false; bg.visible(); await flush();
  assert.equal(fetch.mock.callCount(), 1, 'visible workspaces still poll');
  fetch.mock.mockImplementation(async () => answer(null, '"v1"', 304));
  await bg.intervals[0].fn();
  assert.equal(bg.events.filter((x) => x === 'bgtasks').length, 2, 'unchanged capacity still drives timed reminders');
  assert.equal(bg.bgCapacity().rows[0].free, 2);
  fetch.mock.mockImplementation(async () => answer(data('first', { capacity: undefined, capacityError: 'broken config' }), '"error"'));
  await bg.refreshBgTasks(); assert.equal(bg.bgCapacity(), null, 'capacity errors never retain old slots');
  bg.document.hidden = true; await bg.intervals[0].fn();
  assert.equal(fetch.mock.callCount(), 3);
});

test('hide/restore bursts and polling ticks share one pending background task read', async (t) => {
  reset();
  const pending = deferred();
  const fetch = t.mock.method(globalThis, 'fetch', () => pending.promise);
  const bg = await background(); bg.initBgTasks();
  const ticks = [];
  for (let i = 0; i < 12; i++) {
    bg.document.hidden = true; bg.visible();
    ticks.push(bg.intervals[0].fn());
    bg.document.hidden = false; bg.visible();
    ticks.push(bg.intervals[0].fn());
  }
  assert.equal(fetch.mock.callCount(), 1, 'visibility and interval triggers reuse the in-flight transport');
  pending.resolve(answer(data('settled')));
  await Promise.all(ticks); await flush();
  assert.equal(bg.bgTasks(app.wsId)[0].id, 'settled');
  assert.equal(bg.events.filter((x) => x === 'bgtasks').length, 1, 'only the latest refresh publishes the answer');
  assert.equal(bg.errors.length, 0);
  assert.equal(bg.intervals.length, 1);
});

test('the task entry follows the active host, workspace and session after feed replacement', async t => {
  reset();
  const fetch = t.mock.method(globalThis, 'fetch', async () => answer(data('first', { tasks: [{ id: 'active', run: 'lead' }, { id: 'solo' }] })));
  const bg = await background();
  await bg.refreshBgTasks();
  assert.equal(bg.hasRunTasks(A, app.wsId, 'lead'), true);
  assert.equal(bg.hasRunTasks(B, app.wsId, 'lead'), false);
  assert.equal(bg.hasRunTasks(A, 'elsewhere', 'lead'), false);
  assert.equal(bg.hasRunTasks(A, app.wsId, ''), false);
  setActiveHost(B);
  assert.equal(bg.hasRunTasks(A, app.wsId, 'lead'), false);
  setActiveHost(A);
  fetch.mock.mockImplementation(async () => answer(data('next'), '"v2"'));
  await bg.refreshBgTasks();
  assert.equal(bg.hasRunTasks(A, app.wsId, 'lead'), false);
});
