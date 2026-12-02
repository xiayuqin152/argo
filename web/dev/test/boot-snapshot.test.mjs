import test from 'node:test';
import assert from 'node:assert/strict';
import {
  BOOT_SNAPSHOT_VERSION, BOOT_SNAPSHOT_FIELDS, BOOT_SNAPSHOT_MAX, BOOT_SNAPSHOT_DELAY_MS, BOOT_SNAPSHOT_TYPING_MS,
  bootSnapshotKey, makeBootSnapshot, parseBootSnapshot, bootSnapshotTerminals, confirmedSnapshotInput, createBootSnapshotWriter, agentStructureSig,
} from '../../js/boot-snapshot-model.js';
import vm from 'node:vm';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const SECRET = 'ARGO_SECRET_MARK_7f3a';
const project = { id: 'p1', name: 'loom', path: '/home/u/loom', roots: [{ path: '/home/u/loom', name: 'loom', repo: 'loom', kind: 'repo', git: { branch: 'main', dirty: true } }], hiddenTasks: [], updated: '2026-11-05T00:00:00Z' };
const workspace = {
  id: 'w1', projectId: 'p1', name: '默认', path: '/home/u/loom', focus: ['/home/u/loom'],
  roots: [{ path: '/home/u/loom', name: 'loom', repo: 'loom', kind: 'repo', git: { branch: 'main' } }],
  tasks: [{ name: 'feat-x', roots: ['/home/u/wt/feat-x'], retired: false }], updated: '2026-11-05T00:00:00Z',
};
// Everything a live terminal/Agent answer carries that must not be stored.
const terminals = [
  { id: 't1', ws: 'w1', title: `mysql -p${SECRET} prod`, cwd: '/home/u/loom', cwdNow: '/home/u/loom/x', context: 'root:/home/u/loom', command: ['bash', '-c', `deploy --token ${SECRET}`],
    cols: 80, rows: 24, alive: true, exitCode: null, created: '2026-11-05T00:00:00Z', output: SECRET, scrollback: SECRET,
    unmanaged: { engine: 'codex', name: 'Codex', process: `codex --key ${SECRET}`, title: SECRET, state: 'working' },
    setup: { state: 'error', error: SECRET } },
  { id: 't2', ws: 'w1', title: '我的构建', pinned: true, cwd: '/home/u/loom', context: 'root:/home/u/loom', alive: false, exitCode: 1,
    agent: { run: 'r1', profile: 'Claude', engine: 'claude', session: SECRET, status: 'working', created: '2026-11-05T00:00:00Z' } },
];
const agents = [
  { run: 'r1', ws: 'w1', context: 'root:/home/u/loom', terminal: 't2', profile: 'Claude', engine: 'claude', cli: 'claude', title: `修复 ${SECRET}`,
    state: 'waiting', stateText: '等你回答', status: 'working', unread: true, attention: 5, usage: { context: 1000 }, activity: SECRET,
    ask: { text: SECRET }, error: SECRET, plan: { steps: [SECRET] }, created: '2026-11-05T00:00:00Z', updated: '2026-11-05T00:01:00Z', queued: 2 },
];
const input = (over = {}) => ({ hostID: 'devbox', wsId: 'w1', projects: [project], workspaces: [workspace], terminals, agents, savedAt: 1, ...over });

// Every key path of a JSON value, e.g. "terminals[].agent.run".
function keyPaths(v, at = '', out = new Set()) {
  if (Array.isArray(v)) { for (const x of v) keyPaths(x, at + '[]', out); return out; }
  if (v && typeof v === 'object') for (const [k, x] of Object.entries(v)) { out.add(at ? `${at}.${k}` : k); keyPaths(x, at ? `${at}.${k}` : k, out); }
  return out;
}

test('only whitelisted structure is stored: no state, counts, output, commands or automatic titles', () => {
  const json = makeBootSnapshot(input());
  assert.ok(json);
  assert.equal(json.includes(SECRET), false, 'secret text from output/titles/commands leaked: ' + json);
  const r = JSON.parse(json);
  const allowed = new Set(Object.values(BOOT_SNAPSHOT_FIELDS).flat());
  for (const p of keyPaths(r)) assert.ok(allowed.has(p.split('.').pop().replace('[]', '')), 'field not in the whitelist: ' + p);
  for (const banned of ['state', 'stateText', 'status', 'unread', 'attention', 'usage', 'activity', 'ask', 'error', 'plan', 'queued', 'alive', 'exitCode', 'cwdNow', 'command', 'output', 'scrollback', 'git', 'updated', 'setup', 'session']) {
    for (const p of keyPaths(r)) assert.notEqual(p.split('.').pop(), banned, `${banned} stored at ${p}`);
  }
  assert.deepEqual(r.terminals[0], { id: 't1', context: 'root:/home/u/loom', cwd: '/home/u/loom', engine: 'codex' }, 'an automatic (OSC) title is not stored');
  assert.deepEqual(r.terminals[1], { id: 't2', context: 'root:/home/u/loom', cwd: '/home/u/loom', pinned: true, title: '我的构建', agent: { run: 'r1', profile: 'Claude', engine: 'claude' } });
  assert.deepEqual(r.agents[0], { run: 'r1', terminal: 't2', context: 'root:/home/u/loom', profile: 'Claude', engine: 'claude', created: '2026-11-05T00:00:00Z' }, 'no Agent title (the card cannot tell a rename from an automatic one)');
  assert.deepEqual(r.workspaces[0].roots[0], { path: '/home/u/loom', name: 'loom', repo: 'loom', kind: 'repo' });
  assert.equal(r.v, BOOT_SNAPSHOT_VERSION);
  assert.equal(r.hostID, 'devbox');
});

test('a pinned title is cut to 256 characters; another workspace\'s rows are not stored', () => {
  const long = { id: 't3', ws: 'w1', pinned: true, title: 'x'.repeat(1000), cwd: '/a', context: '' };
  const other = { id: 't4', ws: 'w2', pinned: true, title: 'elsewhere', cwd: '/b', context: '' };
  const r = JSON.parse(makeBootSnapshot(input({ terminals: [long, other], agents: [{ run: 'r9', ws: 'w2', terminal: 't4' }] })));
  assert.equal(r.terminals.length, 1);
  assert.equal(r.terminals[0].title.length, 256);
  assert.deepEqual(r.agents, []);
});

test('a record over the size limit is not produced; unusable input is refused', () => {
  const many = Array.from({ length: 2000 }, (_, i) => ({ id: 't' + i, ws: 'w1', cwd: '/home/u/very/long/path/' + 'd'.repeat(40), context: 'root:/home/u/loom' }));
  assert.equal(makeBootSnapshot(input({ terminals: many })), null);
  const json = makeBootSnapshot(input());
  assert.equal(makeBootSnapshot(input(), { max: json.length }), json, 'exactly at the limit is written');
  assert.equal(makeBootSnapshot(input(), { max: json.length - 1 }), null);
  assert.equal(BOOT_SNAPSHOT_MAX, 65536);
  assert.equal(makeBootSnapshot(input({ hostID: '' })), null, 'no host: nothing to key it by');
  assert.equal(makeBootSnapshot(input({ wsId: 'nope' })), null, 'the workspace must be in the list');
  assert.equal(makeBootSnapshot(input({ terminals: null })), null);
});

test('version, host, workspace or shape mismatches parse as null (deleted, never migrated)', () => {
  const json = makeBootSnapshot(input());
  assert.ok(parseBootSnapshot(json, { hostID: 'devbox', wsId: 'w1' }));
  const r = JSON.parse(json);
  assert.equal(parseBootSnapshot(JSON.stringify({ ...r, v: BOOT_SNAPSHOT_VERSION + 1 }), { hostID: 'devbox' }), null);
  assert.equal(parseBootSnapshot(JSON.stringify({ ...r, v: 0 }), { hostID: 'devbox' }), null);
  assert.equal(parseBootSnapshot(json, { hostID: 'other' }), null);
  assert.equal(parseBootSnapshot(json, { hostID: 'devbox', wsId: 'w2' }), null);
  assert.equal(parseBootSnapshot(JSON.stringify({ ...r, extra: 1 }), {}), null);
  assert.equal(parseBootSnapshot(JSON.stringify({ ...r, terminals: {} }), {}), null);
  assert.equal(parseBootSnapshot('{not json', {}), null);
  assert.equal(parseBootSnapshot(null, {}), null);
});

test('the stored shape is pinned to the version: change one, change the other', () => {
  // A new or renamed field is a new format. Bump BOOT_SNAPSHOT_VERSION and
  // update this fingerprint in the same commit; old records are then dropped.
  assert.deepEqual({ v: BOOT_SNAPSHOT_VERSION, fields: BOOT_SNAPSHOT_FIELDS }, {
    v: 1,
    fields: {
      record: ['v', 'hostID', 'wsId', 'savedAt', 'projects', 'workspaces', 'terminals', 'agents'],
      project: ['id', 'name', 'path', 'roots', 'hiddenTasks'],
      workspace: ['id', 'projectId', 'name', 'path', 'focus', 'roots', 'tasks'],
      root: ['path', 'name', 'repo', 'kind', 'worktree'],
      task: ['name', 'roots', 'retired'],
      terminal: ['id', 'context', 'cwd', 'pinned', 'title', 'agent', 'engine'],
      terminalAgent: ['run', 'profile', 'engine'],
      agent: ['run', 'terminal', 'context', 'profile', 'engine', 'created'],
    },
  });
  assert.equal(bootSnapshotKey('devbox'), 'loom.boot.devbox');
  assert.equal(bootSnapshotKey(''), null);
});

test('only sections confirmed by a live read for the current workspace are written', () => {
  const page = { hostID: 'devbox', wsId: 'w1', projects: [project], workspaces: [workspace], terms: new Map(terminals.map((t) => [t.id, t])), agentsByWs: new Map([['w1', agents]]) };
  const all = { lists: true, terminals: 'w1', agents: 'w1' };
  assert.ok(confirmedSnapshotInput({ ...page, confirmed: all }));
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: { ...all, lists: false } }), null, 'lists unconfirmed');
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: { ...all, terminals: null } }), null, 'terminal list unconfirmed');
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: { ...all, terminals: 'w0' } }), null, 'terminal list confirmed for the previous workspace');
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: { ...all, agents: 'w0' } }), null, 'Agent rows of the previous workspace');
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: all, blocked: true }), null, 'layout ownership blocked');
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: all, hostID: '' }), null, 'host unknown');
});

function harness({ collect = () => input(), storage } = {}) {
  let t = 1000, seq = 0;
  const timers = new Map();
  const clock = {
    setTimeout: (fn, ms) => { const id = ++seq; timers.set(id, { fn, at: t + ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
  };
  const store = storage || (() => {
    const m = new Map(); let sets = 0;
    return { m, get sets() { return sets; }, getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => { sets++; m.set(k, v); }, removeItem: (k) => { m.delete(k); } };
  })();
  let input = 0;
  const w = createBootSnapshotWriter({ storage: store, collect, now: () => t, timers: clock, lastInputAt: () => input });
  const advance = (ms) => {
    const end = t + ms;
    for (;;) {
      const next = [...timers.entries()].sort((a, b) => a[1].at - b[1].at)[0];
      if (!next || next[1].at > end) break;
      timers.delete(next[0]); t = next[1].at; next[1].fn();
    }
    t = end;
  };
  return { w, store, advance, type: () => { input = t; }, pending: () => timers.size };
}

test('changes within 2 s are written once; an unchanged record is not rewritten', () => {
  const { w, store, advance } = harness();
  for (let i = 0; i < 50; i++) { w.mark(); advance(30); }
  assert.equal(store.sets, 0, 'nothing before the window closes');
  advance(BOOT_SNAPSHOT_DELAY_MS);
  assert.equal(store.sets, 1, 'one write for the whole burst');
  const saved = JSON.parse(store.getItem('loom.boot.devbox'));
  assert.equal(saved.savedAt, 1000 + 50 * 30 + (BOOT_SNAPSHOT_DELAY_MS - 50 * 30), 'savedAt is the write time');
  w.mark(); advance(BOOT_SNAPSHOT_DELAY_MS);
  assert.equal(store.sets, 1, 'same structure: no second write');
  assert.equal(w.stats().unchanged, 1);
});

test('typing pushes the write back until the keys pause', () => {
  const { w, store, advance, type } = harness();
  w.mark();
  advance(BOOT_SNAPSHOT_DELAY_MS - 100);
  for (let i = 0; i < 10; i++) { type(); advance(100); }
  assert.equal(store.sets, 0, 'no write while keys arrive every 100 ms');
  advance(BOOT_SNAPSHOT_TYPING_MS);
  assert.equal(store.sets, 1);
});

test('flush writes a pending change at once and cancels the timer; unconfirmed data stays pending', () => {
  let ready = false;
  const { w, store, pending } = harness({ collect: () => (ready ? input() : null) });
  w.mark();
  assert.equal(w.flush(), false, 'unconfirmed: nothing written');
  assert.equal(store.sets, 0);
  assert.equal(w.stats().pending, true);
  ready = true;
  w.mark();
  assert.equal(w.flush(), true);
  assert.equal(store.sets, 1);
  assert.equal(pending(), 0);
  assert.equal(w.flush(), false, 'nothing pending');
});

test('a record that grows over the limit removes the stored one instead of keeping it stale', () => {
  let big = false;
  const many = Array.from({ length: 3000 }, (_, i) => ({ id: 't' + i, ws: 'w1', cwd: '/x/' + 'd'.repeat(40), context: '' }));
  const { w, store } = harness({ collect: () => input(big ? { terminals: many } : {}) });
  w.mark(); w.flush();
  assert.ok(store.getItem('loom.boot.devbox'));
  big = true;
  w.mark(); w.flush();
  assert.equal(store.getItem('loom.boot.devbox'), null);
  assert.equal(w.stats().removed, 1);
});

test('a storage failure leaves no old record behind', () => {
  const m = new Map([['loom.boot.devbox', 'old']]);
  const storage = { getItem: (k) => m.get(k) ?? null, setItem: () => { throw new Error('QuotaExceededError'); }, removeItem: (k) => m.delete(k) };
  const { w } = harness({ storage });
  w.mark(); w.flush();
  assert.equal(m.has('loom.boot.devbox'), false);
});

test('prune deletes a record of another version or workspace and keeps a matching one', () => {
  const { w, store } = harness();
  w.mark(); w.flush();
  assert.equal(w.prune('devbox', 'w1'), false);
  assert.ok(store.getItem('loom.boot.devbox'));
  assert.equal(w.prune('devbox', 'w2'), true, 'lastWs moved on: the record no longer describes it');
  assert.equal(store.getItem('loom.boot.devbox'), null);
  store.setItem('loom.boot.devbox', JSON.stringify({ ...JSON.parse(makeBootSnapshot(input())), v: 99 }));
  assert.equal(w.prune('devbox', 'w1'), true, 'old version');
  assert.equal(w.prune('', 'w1'), false, 'no host: nothing to look at');
});

test('writer.read returns a valid snapshot in one storage read and removes invalid ones', () => {
  let gets = 0;
  const m = new Map();
  const storage = {
    getItem: (k) => { gets++; return m.has(k) ? m.get(k) : null; },
    setItem: (k, v) => { m.set(k, v); },
    removeItem: (k) => { m.delete(k); },
  };
  const { w } = harness({ storage });
  assert.equal(w.read('devbox', 'w1'), null, 'missing key does not count as removed');
  assert.equal(w.stats().removed, 0);
  w.mark(); w.flush();
  gets = 0;
  const parsed = w.read('devbox', 'w1');
  assert.equal(gets, 1, 'read reads localStorage once');
  assert.equal(parsed?.wsId, 'w1');
  assert.equal(parsed?.terminals.length, 2);
  assert.equal(m.has('loom.boot.devbox'), true);
  assert.equal(w.read('devbox', 'w2'), null, 'workspace mismatch removes record');
  assert.equal(m.has('loom.boot.devbox'), false);
  assert.equal(w.stats().removed, 1);
  m.set('loom.boot.devbox', JSON.stringify({ ...JSON.parse(makeBootSnapshot(input())), v: 99 }));
  assert.equal(w.read('devbox', 'w1'), null, 'version mismatch removes record');
  assert.equal(m.has('loom.boot.devbox'), false);
  assert.equal(w.stats().removed, 2);
  assert.equal(w.read('', 'w1'), null, 'empty hostID returns null');
});

test('bootSnapshotTerminals maps live-shaped terminals and refuses incomplete layout coverage', () => {
  const snap = parseBootSnapshot(makeBootSnapshot(input()), { hostID: 'devbox', wsId: 'w1' });
  const uiComplete = {
    contexts: {
      'root:/home/u/loom': {
        tabs: [
          { id: 'tab1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 't1' }, b: { k: 'terminal', id: 't2' } } },
          { id: 'tab2', tree: { k: 'browser', id: 'b1' } },
        ],
      },
    },
  };
  const hydrated = bootSnapshotTerminals(snap, uiComplete);
  assert.deepEqual(hydrated, [
    { id: 't1', ws: 'w1', context: 'root:/home/u/loom', cwd: '/home/u/loom', alive: true, unmanaged: { engine: 'codex' } },
    { id: 't2', ws: 'w1', context: 'root:/home/u/loom', cwd: '/home/u/loom', alive: true, pinned: true, title: '我的构建', agent: { run: 'r1', profile: 'Claude', engine: 'claude' } },
  ]);
  // Agent object is cloned so mutating hydrated output cannot mutate the snapshot.
  hydrated[1].agent.profile = 'Mutated';
  assert.equal(snap.terminals[1].agent.profile, 'Claude');
  // Missing leaf in saved layout returns null so reconcile never prunes layout.
  const uiMissing = {
    contexts: {
      'root:/home/u/loom': {
        tabs: [{ id: 'tab1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 't1' }, b: { k: 'terminal', id: 't99' } } }],
      },
    },
  };
  assert.equal(bootSnapshotTerminals(snap, uiMissing), null);
  // Legacy { t } leaf format is checked too.
  assert.equal(bootSnapshotTerminals(snap, { contexts: { c: { tabs: [{ tree: { t: 't99' } }] } } }), null);
  // Empty / null snapshot returns null.
  assert.equal(bootSnapshotTerminals(null, uiComplete), null);
  assert.equal(bootSnapshotTerminals({ ...snap, terminals: [] }, uiComplete), null);
  assert.equal(bootSnapshotTerminals({ ...snap, wsId: '' }, uiComplete), null);
  // An agent terminal that also had an engine field keeps agent only, not unmanaged.
  const both = bootSnapshotTerminals({ wsId: 'w1', terminals: [{ id: 't3', agent: { run: 'r2', profile: 'Claude', engine: 'claude' }, engine: 'claude' }] }, {});
  assert.deepEqual(both, [{ id: 't3', ws: 'w1', context: '', cwd: '', alive: true, agent: { run: 'r2', profile: 'Claude', engine: 'claude' } }]);
});

test('cross-1: host-scoped confirmations reject cross-host contamination and reset on host switch', async () => {
  const page = { hostID: 'host-b', wsId: 'w1', projects: [project], workspaces: [workspace], terms: new Map(terminals.map((t) => [t.id, t])), agentsByWs: new Map([['w1', agents]]) };
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: { lists: 'host-a', terminals: { hostID: 'host-b', wsId: 'w1' }, agents: { hostID: 'host-b', wsId: 'w1' } } }), null);
  assert.equal(confirmedSnapshotInput({ ...page, confirmed: { lists: 'host-b', terminals: { hostID: 'host-a', wsId: 'w1' }, agents: { hostID: 'host-b', wsId: 'w1' } } }), null);
  assert.ok(confirmedSnapshotInput({ ...page, confirmed: { lists: 'host-b', terminals: { hostID: 'host-b', wsId: 'w1' }, agents: { hostID: 'host-b', wsId: 'w1' } } }));

  // Load real boot-snapshot.js with a controlled host-switch & timer environment.
  const jsDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../js');
  const src = fs.readFileSync(path.join(jsDir, 'boot-snapshot.js'), 'utf8');
  const listeners = new Map();
  const bus = {
    on(ev, fn) { (listeners.get(ev) || listeners.set(ev, []).get(ev)).push(fn); },
    emit(ev, payload) { for (const fn of listeners.get(ev) || []) fn(payload); },
  };
  let curHost = 'host-a';
  const storageMap = new Map();
  const storage = {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => { storageMap.set(k, String(v)); },
    removeItem: (k) => { storageMap.delete(k); },
  };
  const timers = new Map();
  let nextTimer = 1;
  const app = {
    wsId: 'w1', projects: [project], workspaces: [workspace],
    terms: new Map(terminals.map((t) => [t.id, { ...t }])),
    agentsByWs: new Map([['w1', agents.map((a) => ({ ...a }))]]),
  };
  const context = vm.createContext({
    localStorage: storage,
    performance: { now: () => 0 },
    Date,
    addEventListener() {},
    setTimeout(fn, ms) { const id = nextTimer++; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
  });
  const mod = new vm.SourceTextModule(src, { context, identifier: path.join(jsDir, 'boot-snapshot.js') });
  await mod.link(async (spec) => {
    if (spec === './util.js') {
      return new vm.SyntheticModule(['bus'], function () { this.setExport('bus', bus); }, { context });
    }
    if (spec === './host-client.js') {
      return new vm.SyntheticModule(['activeHostID'], function () { this.setExport('activeHostID', () => curHost); }, { context });
    }
    if (spec === './state.js') {
      return new vm.SyntheticModule(['app', 'hostIdentity', 'layoutBlockStatus', 'onLayoutFlush'], function () {
        this.setExport('app', app);
        this.setExport('hostIdentity', () => curHost);
        this.setExport('layoutBlockStatus', () => null);
        this.setExport('onLayoutFlush', () => {});
      }, { context });
    }
    if (spec === './boot-snapshot-model.js') {
      return new vm.SyntheticModule(['createBootSnapshotWriter', 'confirmedSnapshotInput', 'agentStructureSig'], function () {
        this.setExport('createBootSnapshotWriter', (opts) => createBootSnapshotWriter({ ...opts, timers: { setTimeout: context.setTimeout, clearTimeout: context.clearTimeout } }));
        this.setExport('confirmedSnapshotInput', confirmedSnapshotInput);
        this.setExport('agentStructureSig', agentStructureSig);
      }, { context });
    }
    throw new Error('unexpected import ' + spec);
  });
  await mod.evaluate();
  const { confirmTerminals, confirmAgents, flushBootSnapshot, bootSnapshotStats } = mod.namespace;

  // 1. Confirm Host A completely and flush.
  bus.emit('workspace-lists');
  confirmTerminals('w1');
  confirmAgents('w1');
  assert.equal(flushBootSnapshot(), true);
  assert.ok(storageMap.has('loom.boot.host-a'));

  // 2. WTC-07: streaming status/usage-only agent ticks and unpinned OSC titles schedule zero timers.
  timers.clear();
  app.agentsByWs.get('w1')[0].state = 'working';
  app.agentsByWs.get('w1')[0].usage = { context: 9999 };
  bus.emit('agents', { wsID: 'w1', hostID: 'host-a' });
  bus.emit('terminal-title', { hostID: 'host-a', id: 't1', title: 'vim file.js', pinned: false });
  assert.equal(timers.size, 0, 'non-structural agent ticks and unpinned OSC titles must not wake boot-snapshot timer');
  assert.equal(bootSnapshotStats().pending, false);

  // Clearing a previously pinned title or structural agent change DOES mark dirty.
  bus.emit('terminal-title', { hostID: 'host-a', id: 't2', title: 'shell', pinned: false });
  assert.equal(timers.size, 1, 'clearing a pinned title must schedule boot snapshot update');
  assert.equal(flushBootSnapshot(), true);
  timers.clear();

  app.agentsByWs.get('w1').push({ run: 'r2', ws: 'w1', terminal: 't1', context: 'root:/home/u/loom', profile: 'Codex', engine: 'codex', created: '2026-11-05T00:02:00Z' });
  bus.emit('agents', { wsID: 'w1', hostID: 'host-a' });
  assert.equal(timers.size, 1, 'adding an agent row must schedule boot snapshot update');
  assert.equal(flushBootSnapshot(), true);

  // 3. Switch to Host B with unconfirmed catalog: confirming terminals/agents must NOT write Host B snapshot before Host B workspace-lists.
  curHost = 'host-b';
  bus.emit('host', 'host-b');
  bus.emit('workspace');
  confirmTerminals('w1');
  confirmAgents('w1');
  assert.equal(flushBootSnapshot(), false, 'Host B snapshot must stay unconfirmed without Host B workspace-lists');
  assert.equal(storageMap.has('loom.boot.host-b'), false);

  // Once Host B confirms workspace-lists, Host B writes cleanly.
  bus.emit('workspace-lists');
  assert.equal(flushBootSnapshot(), true);
  assert.ok(storageMap.has('loom.boot.host-b'));
});
