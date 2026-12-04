// BUG-19: hosts.js readRouter() bounded ReconnectCycle retries on transient
// failures and unrouted online remote hosts, pauses when hidden, responds to
// manual-reconnect / transport-reconnect, and schedules one follow-up read
// when applyShell arrives during an in-flight readRouter().
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const web = fileURLToPath(new URL('../../js/', import.meta.url));

function deferred() {
  let resolve, reject;
  const promise = new Promise((r, j) => { resolve = r; reject = j; });
  return { promise, resolve, reject };
}

const flush = async () => { for (let i = 0; i < 20; i++) await Promise.resolve(); };

async function createHostsEnv({ discover }) {
  let now = 0, timerSeq = 0;
  const timers = new Map();
  const busHandlers = new Map();
  const windowListeners = new Map();
  const docListeners = new Map();
  const document = {
    visibilityState: 'visible',
    addEventListener(ev, fn) {
      const list = docListeners.get(ev) || [];
      list.push(fn);
      docListeners.set(ev, list);
    },
  };
  const window = {
    loomNative: {},
    addEventListener(ev, fn) {
      const list = windowListeners.get(ev) || [];
      list.push(fn);
      windowListeners.set(ev, list);
    },
  };
  const bus = {
    on(ev, fn) {
      const list = busHandlers.get(ev) || [];
      list.push(fn);
      busHandlers.set(ev, list);
      return () => { busHandlers.set(ev, (busHandlers.get(ev) || []).filter((x) => x !== fn)); };
    },
    emit(ev, payload) { for (const fn of [...(busHandlers.get(ev) || [])]) fn(payload); },
  };
  const storage = new Map();
  const store = {
    get: (k, d) => (storage.has(k) ? storage.get(k) : d),
    set: (k, v) => { storage.set(k, v); },
  };
  let directory = [];
  const context = vm.createContext({
    window, document, console, Map, Set, Date, Array, Object, Promise, Error,
    localStorage: { removeItem: (k) => storage.delete(k) },
    setTimeout: (fn, ms) => {
      const id = ++timerSeq;
      timers.set(id, { at: now + (ms || 0), delay: ms || 0, fn });
      return id;
    },
    clearTimeout: (id) => { timers.delete(id); },
    setInterval: () => 999999,
    clearInterval: () => {},
  });
  const stubs = {
    './util.js': { bus, store },
    './api.js': { apiFor: () => ({ projects: async () => [], workspaces: async () => [] }) },
    './bridge.js': { post: () => true, inNativeShell: () => true },
    './host-client.js': {
      activeHostID: () => 'self',
      pageHostID: () => 'self',
      discoverHosts: (...args) => discover(...args),
      HostDirectory: class {
        constructor(list) { this._list = Array.isArray(list) ? list : []; }
        list() { return this._list; }
      },
      setHostDirectory: (d) => { directory = d; },
    },
    './host-storage.js': { storageSlot: (k, id) => `${k}.${id}` },
    './link.js': { setHostGate: () => {} },
    './host-auth.js': { markAuthFailed: () => {} },
    './native-layout.js': { forgetHostStorage: () => {} },
  };
  const modules = new Map();
  function moduleFor(specifier, owner) {
    if (Object.hasOwn(stubs, specifier)) {
      if (!modules.has(specifier)) {
        const vals = stubs[specifier];
        modules.set(specifier, new vm.SyntheticModule(Object.keys(vals), function () {
          for (const [k, v] of Object.entries(vals)) this.setExport(k, v);
        }, { context, identifier: specifier }));
      }
      return modules.get(specifier);
    }
    const file = path.resolve(path.dirname(owner.identifier), specifier);
    if (!modules.has(file)) {
      modules.set(file, new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file }));
    }
    return modules.get(file);
  }
  const entry = new vm.SourceTextModule(fs.readFileSync(path.join(web, 'hosts.js'), 'utf8'), {
    context, identifier: path.join(web, 'hosts.js'),
  });
  await entry.link(moduleFor);
  await entry.evaluate();

  const advance = async (ms) => {
    const target = now + ms;
    while (true) {
      let nextId = null, nextAt = Infinity;
      for (const [id, t] of timers) {
        if (t.at <= target && t.at < nextAt) { nextAt = t.at; nextId = id; }
      }
      if (nextId === null) break;
      const t = timers.get(nextId);
      timers.delete(nextId);
      now = t.at;
      t.fn();
      await flush();
    }
    now = target;
  };
  const native = (detail) => { for (const fn of windowListeners.get('loom:native') || []) fn({ detail }); };
  const setVisibility = (state) => {
    document.visibilityState = state;
    for (const fn of docListeners.get('visibilitychange') || []) fn();
  };
  return { hosts: entry.namespace, bus, timers, advance, native, setVisibility, directory: () => directory };
}

test('BUG-19: readRouter retries transient failures with bounded ReconnectCycle and recovers on manual/transport reconnect', async () => {
  let calls = 0, shouldFail = true;
  const env = await createHostsEnv({
    discover: async () => {
      calls++;
      if (shouldFail) throw new Error('router down');
      return [{ id: 'self', name: '本地', kind: 'local', state: 'online' }];
    },
  });

  // Boot read fails (1/3) -> schedules 1000ms retry.
  await env.hosts.initHosts({ router: true });
  assert.equal(calls, 1);
  assert.equal(env.hosts.routerProblem(), 'router down');
  assert.equal(env.timers.size, 1);
  assert.equal([...env.timers.values()][0].delay, 1000);

  // Retry 2/3 fails -> schedules 2000ms retry.
  await env.advance(1000);
  assert.equal(calls, 2);
  assert.equal(env.timers.size, 1);
  assert.equal([...env.timers.values()][0].delay, 2000);

  // Retry 3/3 fails -> exhausted, no more automatic timers.
  await env.advance(2000);
  assert.equal(calls, 3);
  assert.equal(env.timers.size, 0, 'bounded ReconnectCycle stops after 3 consecutive failures');

  // visibilitychange alone does NOT refill an exhausted budget.
  env.setVisibility('hidden');
  env.setVisibility('visible');
  await env.advance(5000);
  assert.equal(calls, 3);

  // transport-reconnect resets the budget and retries immediately.
  shouldFail = false;
  env.bus.emit('transport-reconnect');
  await flush();
  assert.equal(calls, 4);
  assert.equal(env.hosts.routerProblem(), '');

  // Exhaust again, then verify manual-reconnect recovers too.
  shouldFail = true;
  await env.hosts.readRouter();
  await env.advance(1000);
  await env.advance(2000);
  assert.equal(calls, 7);
  assert.equal(env.timers.size, 0);
  shouldFail = false;
  env.bus.emit('manual-reconnect');
  await flush();
  assert.equal(calls, 8);
  assert.equal(env.hosts.routerProblem(), '');
});

test('BUG-19: readRouter retries when shell marks a remote host online before router lists it, and pauses while hidden', async () => {
  let calls = 0;
  let routerList = [{ id: 'self', name: '本地', kind: 'local', state: 'online' }];
  const env = await createHostsEnv({
    discover: async () => { calls++; return routerList; },
  });

  await env.hosts.initHosts({ router: true });
  assert.equal(calls, 1);

  // Shell announces remote-1 is online; router does not yet list remote-1.
  env.native({
    type: 'hosts',
    hosts: [
      { id: 'self', name: '本地', kind: 'local', state: 'online' },
      { id: 'remote-1', name: '远端一', kind: 'remote', state: 'online' },
    ],
  });
  assert.equal(env.hosts.hostView('remote-1').state, 'connecting');

  // 120ms debounce fires attempt 1 -> remote-1 still unrouted -> schedules 1000ms retry.
  await env.advance(120);
  assert.equal(calls, 2);
  assert.equal(env.hosts.hostView('remote-1').state, 'connecting');
  assert.equal(env.timers.size, 1);

  // Page goes hidden -> pending retry pauses (timer cleared, zero calls while hidden).
  env.setVisibility('hidden');
  assert.equal(env.timers.size, 0);
  await env.advance(10_000);
  assert.equal(calls, 2, 'retries stay paused while document is hidden');

  // Router now has remote-1; page becomes visible -> resumes and promotes remote-1 to online!
  routerList = [
    { id: 'self', name: '本地', kind: 'local', state: 'online' },
    { id: 'remote-1', name: '远端一', kind: 'remote', state: 'online' },
  ];
  env.setVisibility('visible');
  await env.advance(120);
  assert.equal(calls, 3);
  assert.equal(env.hosts.hostView('remote-1').online, true);
  assert.equal(env.timers.size, 0, 'stops retrying once shell and router agree');
});

test('BUG-19: applyShell arriving during an in-flight readRouter schedules one follow-up read', async () => {
  const inflight = [];
  const env = await createHostsEnv({
    discover: () => {
      const d = deferred();
      inflight.push(d);
      return d.promise;
    },
  });

  const booting = env.hosts.initHosts({ router: true });
  assert.equal(inflight.length, 1);

  // While initial readRouter() is still in flight, shell pushes a new online remote host twice.
  env.native({
    type: 'hosts',
    hosts: [
      { id: 'self', name: '本地', kind: 'local', state: 'online' },
      { id: 'remote-2', name: '远端二', kind: 'remote', state: 'online' },
    ],
  });
  env.native({
    type: 'hosts',
    hosts: [
      { id: 'self', name: '本地', kind: 'local', state: 'online' },
      { id: 'remote-2', name: '远端二', kind: 'remote', state: 'online' },
    ],
  });
  assert.equal(inflight.length, 1, 'does not start overlapping readRouter while one is in flight');

  // Complete the stale in-flight read without remote-2.
  inflight[0].resolve([{ id: 'self', name: '本地', kind: 'local', state: 'online' }]);
  await booting;
  await flush();

  // Exactly one follow-up read is scheduled (120ms debounce) instead of dropping the shell update.
  assert.equal(env.timers.size, 1);
  assert.equal([...env.timers.values()][0].delay, 120);
  await env.advance(120);
  assert.equal(inflight.length, 2);

  // Follow-up read delivers remote-2 online and settles cleanly.
  inflight[1].resolve([
    { id: 'self', name: '本地', kind: 'local', state: 'online' },
    { id: 'remote-2', name: '远端二', kind: 'remote', state: 'online' },
  ]);
  await flush();
  assert.equal(env.hosts.hostView('remote-2').online, true);
  assert.equal(env.timers.size, 0);
});
