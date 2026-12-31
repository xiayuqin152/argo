import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../../js/sidebar.js', import.meta.url), 'utf8');
function refreshContext(allTerminals) {
  const document = { hidden: false, listeners: new Map(), get visibilityState() { return this.hidden ? 'hidden' : 'visible'; }, addEventListener(name, fn) { this.listeners.set(name, fn); } };
  const pending = [], intervals = new Map();
  let observed = [];
  let nextInterval = 0;
  const sandbox = {
    AbortController, document, intervals, activeHostID: () => 'host', hostFocused: () => true, treeEl: {}, renderSoon() {},
    stampHost: (rows) => rows, agentTerminalCache: { bound: () => ({ get() { return observed; }, set(_key, rows) { observed = rows; } }) }, bus: { emit() {} },
    apiFor: () => ({ allTerminals }), agentTerminals: () => observed,
    debounce(fn) { let queued = false; return () => { if (!queued) { queued = true; pending.push(() => { queued = false; fn(); }); } }; },
    setInterval(fn, ms) { const id = ++nextInterval; intervals.set(id, { fn, ms }); return id; },
    clearInterval(id) { intervals.delete(id); },
  };
  const start = source.indexOf('export async function refreshAgentTerminals()');
  const end = source.indexOf('export function currentTree', start);
  vm.runInNewContext('const terminalMissed=new Set(); const terminalReads=new Map();\n' + source.slice(start, end).replace('export ', '') + '\nthis.read=refreshAgentTerminals;', sandbox);
  return { sandbox, document, intervals, flush: async () => { while (pending.length) pending.shift()(); await new Promise((r) => setImmediate(r)); } };
}

test('hidden terminal reads pause at the shared request entry', async () => {
  let reads = 0;
  const { sandbox, document } = refreshContext(async () => { reads++; return []; });
  document.hidden = true;
  await sandbox.read();
  assert.equal(reads, 0);
});

test('local pane events skip the terminal list without cancelling a real terminal refresh', async () => {
  let reads = 0;
  const h = refreshContext(async () => { reads++; return []; });
  const listeners = new Map();
  h.sandbox.bus.on = (name, fn) => listeners.set(name, fn);
  const start = source.indexOf('  // A hidden page');
  const end = source.indexOf("  bus.on('workspace', refresh);", start);
  assert.ok(start >= 0 && end > start);
  vm.runInNewContext(source.slice(start, end), h.sandbox);
  const changed = listeners.get('terminals-changed');
  changed({ terminalListChanged: false });
  await h.flush();
  assert.equal(reads, 0, 'opening or closing a local pane needs no server list');
  for (const event of [{ terminalListChanged: true }, undefined, {}]) {
    changed(event);
    await h.flush();
  }
  assert.equal(reads, 3, 'real and existing terminal lifecycle events still refresh');
  changed({ terminalListChanged: true });
  changed({ terminalListChanged: false });
  await h.flush();
  assert.equal(reads, 4, 'a local layout change keeps the pending terminal refresh');
});

test('a pending reread is suspended if the page hides during the old GET', async () => {
  const pending = [];
  const { sandbox, document } = refreshContext(() => new Promise((resolve) => pending.push(resolve)));
  const first = sandbox.read(), second = sandbox.read();
  assert.equal(pending.length, 1);
  document.hidden = true;
  pending[0]([]);
  await new Promise((r) => setImmediate(r));
  assert.equal(pending.length, 1, 'finishing the old GET must not start another hidden GET');
  await Promise.all([first, second]);
});

test('manual observation stops while hidden and refreshes immediately on visibility', async () => {
  let reads = 0;
  const h = refreshContext(async () => { reads++; return [{ alive: true, unmanaged: { engine: 'codex' } }]; });
  const lifecycleStart = source.indexOf('  // A hidden page');
  const lifecycleEnd = source.indexOf('  // W3:', lifecycleStart);
  const timerStart = source.indexOf('  // Manual CLIs have no run events.');
  const timerEnd = source.indexOf("  bus.on('ssh-drops'", timerStart);
  assert.ok(lifecycleStart >= 0 && timerStart >= 0);
  vm.runInNewContext(source.slice(lifecycleStart, lifecycleEnd) + source.slice(timerStart, timerEnd), h.sandbox);
  await h.flush();
  assert.equal(reads, 1);
  assert.equal(h.intervals.size, 1);
  h.document.hidden = true;
  h.document.listeners.get('visibilitychange')();
  assert.equal(h.intervals.size, 0, 'the one-second observer must stop in a hidden page');
  await h.sandbox.read();
  await h.flush();
  assert.equal(reads, 1);
  h.document.hidden = false;
  h.document.listeners.get('visibilitychange')();
  assert.equal(reads, 2, 'visibility starts a GET synchronously, without the lifecycle debounce');
  assert.equal(h.intervals.size, 1);
  await h.flush();
});

test('manual CLI observation refreshes every view within two seconds', () => {
  const source = fs.readFileSync(new URL('../../js/sidebar.js', import.meta.url), 'utf8');
  const start = source.indexOf('  // Manual CLIs have no run events.');
  const end = source.indexOf("\n  bus.on('ssh-drops'", start);
  assert.ok(start >= 0 && end > start);
  let rows = [], tick, interval, reads = 0;
  vm.runInNewContext(source.slice(start, end), {
    setInterval(fn, ms) { tick = fn; interval = ms; },
    terminalMissed: new Set(),
    clearInterval() {}, document: { hidden: false, addEventListener() {} }, refreshAgentTerminals() {},
    agentTerminals: () => rows, refresh() { reads++; },
  });
  assert.equal(interval, 1000);
  reads = 0; // Initial visibility may read once; count only observer ticks.
  for (rows of [[], [{ alive: true }], [{ alive: false, unmanaged: { engine: 'codex' } }], [{ alive: true, agent: {}, unmanaged: { engine: 'claude' } }]]) tick();
  assert.equal(reads, 0, 'ordinary shells and exited/managed CLIs keep their existing event lifecycle');
  for (const engine of ['codex', 'claude']) {
    rows = [{ alive: true, unmanaged: { engine } }];
    tick();
  }
  assert.equal(reads, 2, 'the shared snapshot is published to panes and every aggregate');
});

test('an event during the terminal list read waits for a new snapshot', async () => {
  const source = fs.readFileSync(new URL('../../js/sidebar.js', import.meta.url), 'utf8');
  const start = source.indexOf('export async function refreshAgentTerminals()');
  const end = source.indexOf('export function currentTree', start);
  const pending = [], snapshots = [];
  const sandbox = {
    AbortController, document: { hidden: false },
    activeHostID: () => 'host', hostFocused: () => true, treeEl: {}, renderSoon() {},
    stampHost: (rows) => rows,
    agentTerminalCache: { bound: () => ({ get: () => snapshots.at(-1), set: (_, rows) => snapshots.push(rows) }) }, bus: { emit() {} },
    apiFor: () => ({ allTerminals: () => new Promise((resolve) => pending.push(resolve)) }),
  };
  vm.runInNewContext('const terminalMissed=new Set(); const terminalReads=new Map();\n' + source.slice(start, end).replace('export ', '') + '\nthis.refresh=refreshAgentTerminals;', sandbox);
  const first = sandbox.refresh(), second = sandbox.refresh();
  assert.equal(pending.length, 1);
  pending[0]([{ id: 'term', state: 'working' }]);
  await new Promise((r) => setImmediate(r));
  assert.equal(pending.length, 2, 'the event gets a read started after the old response');
  pending[1]([{ id: 'term', state: 'waiting' }]);
  await Promise.all([first, second]);
  assert.equal(snapshots.at(-1)[0].state, 'waiting');
});

test('unchanged terminal observations do not publish or redraw, changed observations do', async () => {
  let rows = [{ id: 'term', state: 'working' }], events = 0, renders = 0;
  const { sandbox } = refreshContext(async () => structuredClone(rows));
  sandbox.bus.emit = () => events++;
  sandbox.renderSoon = () => renders++;
  await sandbox.read();
  await sandbox.read();
  assert.equal(events, 1);
  assert.equal(renders, 1);
  rows = [{ id: 'term', state: 'waiting' }];
  await sandbox.read();
  assert.equal(events, 2);
  assert.equal(renders, 2);
});

function hostReads() {
  let focused = 'a';
  const caches = new Map([['a', new Map()], ['b', new Map()]]);
  const calls = [], published = [], queued = [], listeners = new Map();
  const views = [...caches.keys()].map(id => ({ id, online: true }));
  const sandbox = {
    AbortController, document: { hidden: false, addEventListener: (event, fn) => listeners.set(event, fn) },
    treeEl: {}, renderSoon() {}, setInterval() {}, clearInterval() {},
    queueAgentEvent: (host, ws, { run }) => queued.push([host, ws, run]),
    agentTerminals: () => caches.get(focused).get('all') || [],
    activeHostID: () => focused, hostFocused: id => id === focused, hostViews: () => views,
    agentTerminalCache: { bound: id => caches.get(id) },
    stampHost: (rows, hostID) => rows.map(row => ({ ...row, hostID })),
    bus: {
      on: (name, fn) => listeners.set(name, fn),
      emit: (name, rows, host) => published.push([name, host, rows.map(t => t.id)]),
    },
    apiFor: host => ({
      allTerminals: ({ conditional, signal }) => new Promise((resolve, reject) => {
        calls.push({ host, conditional, signal, resolve, reject });
      }),
    }),
    repoHints: { bound: () => new Map() }, seenRows: { bound: () => new Map() }, sidebarSets: new Map(),
    COLLAPSED_PROJECTS: 'p', COLLAPSED_WORKSPACES: 'w', REPO_HINT_OFF: 'h', storageSlot: k => k,
  };
  const region = (from, to) => {
    const start = source.indexOf(from), end = source.indexOf(to, start);
    assert.ok(start >= 0 && end > start, from);
    return source.slice(start, end).replace(/^export /gm, '');
  };
  vm.runInNewContext(region('const terminalMissed', "bus.on('terminal-will-focus'")
    + region('export function setLoadError(', 'export function currentTree(')
    + region("  bus.on('hosts-removed'", "  bus.on('workspace-deleted'")
    + region("  bus.on('terminal-title'", "  bus.on('terminal-seen'")
    + region('  const refreshManual =', '  refreshAgentTerminals();')
    + region("  bus.on('terminal-closed'", '  initBgTasks();'), sandbox);
  return {
    calls, published, queued, views, caches, document: sandbox.document,
    focus: host => { focused = host; }, read: sandbox.refreshAgentTerminals,
    background: sandbox.refreshBackgroundHostTerminals, hydrate: sandbox.hydrateBackgroundHosts,
    remove: host => listeners.get('hosts-removed')([host]),
    emit: (event, data) => listeners.get(event)(data),
  };
}

for (const initial of ['focused', 'background']) {
  test('terminal changes survive a host switch during a ' + initial + ' read', async () => {
    const h = hostReads();
    const fromFront = initial === 'focused';
    const first = fromFront ? h.read() : h.background('b');
    const id = fromFront ? 'a' : 'b';
    h.focus('b');
    const second = fromFront ? h.background('a') : h.read();
    const third = fromFront ? h.background('a') : h.read();
    assert.equal(h.calls.length, 1, 'the same host has one outstanding GET, independent of focus');
    h.calls[0].resolve([{ id: 'already-closed' }]);
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(h.calls.map(c => c.host), [id, id]);
    h.calls[1].resolve([{ id: 'still-live' }]);
    await Promise.all([first, second, third]);
    assert.equal(h.caches.get(id).get('all')[0].id, 'still-live');
    assert.deepEqual(h.published, [['agent-terminals', id, ['still-live']]], 'do not paint the obsolete terminal');
  });
}

test('removing the focused host fences its old GET even after the same ID returns', async () => {
  const h = hostReads();
  const first = h.read();
  h.remove('a');
  assert.equal(h.calls[0].signal.aborted, true);
  const second = h.read();
  assert.equal(h.calls.length, 2);
  h.calls[1].resolve([{ id: 'new-pairing' }]);
  await second;
  h.calls[0].resolve([{ id: 'removed-pairing' }]);
  await first;
  assert.equal(h.caches.get('a').get('all')[0].id, 'new-pairing');
  assert.equal(h.published.length, 1);
});

test('repeated catalog hydration joins the first background read without scheduling another', async () => {
  const h = hostReads();
  h.hydrate('b');
  h.hydrate('b');
  h.hydrate('b');
  h.calls[0].resolve([{ id: 'latest' }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(h.calls.length, 1);
  assert.equal(h.caches.get('b').get('all')[0].id, 'latest');
});

test('a background terminal reread stops when the host goes offline', async () => {
  const h = hostReads();
  const first = h.background('b');
  const second = h.background('b');
  h.views[1].online = false;
  h.calls[0].resolve([]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(h.calls.length, 1);
  await Promise.all([first, second]);
});


test('a delayed GET never rolls a rename back, even when the host has no validator', async () => {
  for (const etag of ['"old"', '']) {
    const h = hostReads();
    const initial = h.read();
    h.calls[0].resolve({ notModified: false, etag, data: [{ id: 'x', title: 'old' }] });
    await initial;
    const second = h.read();
    h.emit('terminal-title', { hostID: 'a', id: 'x', title: 'new' });
    h.calls[1].resolve({ notModified: false, etag: '"late"', data: [{ id: 'x', title: 'old' }] });
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(h.caches.get('a').get('all')[0].title, 'new');
    assert.equal(h.calls[2].conditional.etag, '');
    h.calls[2].resolve({ notModified: false, etag: '"new"', data: [{ id: 'x', title: 'new' }] });
    await second;
    assert.equal(h.caches.get('a').get('all')._etag, '"new"');
    assert.equal(h.published.length, 1, 'no transient rollback and redraw');
  }
});

test('visibility recovers only the hosts with missed reads, including a hidden close', async () => {
  const h = hostReads();
  h.document.hidden = true;
  for (let i = 0; i < 3; i++) h.emit('remote-terminal-closed', { hostID: 'b' });
  assert.equal(h.calls.length, 0);
  h.document.hidden = false;
  h.emit('visibilitychange');
  assert.deepEqual(h.calls.map(c => c.host), ['b']);
  h.calls[0].resolve([]);
  await new Promise(resolve => setImmediate(resolve));
  h.document.hidden = true;
  await h.read();
  h.emit('remote-terminal-closed', { hostID: 'b' });
  h.remove('b');
  h.document.hidden = false;
  h.emit('visibilitychange');
  assert.deepEqual(h.calls.map(c => c.host), ['b', 'a']);
  h.calls[1].resolve([]);
});

test('a slow background read neither delays the active host nor loses a close on failure', async () => {
  const h = hostReads();
  const slow = h.background('b');
  const foreground = h.read();
  h.emit('remote-terminal-closed', { hostID: 'b' });
  assert.deepEqual(h.calls.map(c => c.host), ['b', 'a']);
  h.calls[1].resolve([{ id: 'live' }]);
  await foreground;
  h.calls[0].reject(new Error('offline'));
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(h.calls.map(c => c.host), ['b', 'a', 'b']);
  h.calls[2].resolve([]);
  await slow;
  assert.deepEqual(h.published, [['agent-terminals', 'a', ['live']], ['agent-terminals', 'b', []]]);
});

test('a slow snapshot already in flight at remote close is never displayed', async () => {
  const h = hostReads(), initial = h.background('b');
  h.emit('remote-terminal-closed', { hostID: 'b' });
  h.calls[0].resolve([{ id: 'closed' }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(h.calls.length, 2);
  h.calls[1].resolve([]);
  await initial;
  assert.deepEqual(h.published, [['agent-terminals', 'b', []]]);
});


test('a managed close refreshes both terminal and agent rows on their own host and workspace', async () => {
  const h = hostReads();
  for (const hostID of ['a', 'b']) h.emit('remote-terminal-closed', { hostID, wsID: 'other', run: 'same-run' });
  assert.deepEqual(h.calls.map(c => c.host), ['a', 'b']);
  assert.deepEqual(h.queued, [['a', 'other', 'same-run'], ['b', 'other', 'same-run']]);
  for (const call of h.calls) call.resolve([]);
  await new Promise(resolve => setImmediate(resolve));
  h.emit('remote-terminal-closed', { hostID: 'b', wsID: 'other', run: '' });
  h.calls[2].resolve([]);
  assert.equal(h.queued.length, 2, 'a plain shell does not refresh agents');
});


test('a confirmed tab close invalidates a live read before the pane debounce fires', async () => {
  const h = hostReads(), read = h.read();
  h.emit('terminal-closed', { hostID: 'a', id: 'x' });
  h.calls[0].resolve([{ id: 'x' }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(h.published, []);
  assert.equal(h.calls.length, 2);
  h.calls[1].resolve([]);
  await read;
  assert.deepEqual(h.published, [['agent-terminals', 'a', []]]);
});
