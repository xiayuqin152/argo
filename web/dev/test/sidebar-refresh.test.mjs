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
    document, intervals, activeHostID: () => 'host', hostFocused: () => true, treeEl: {}, renderSoon() {},
    stampHost: (rows) => rows, agentTerminalCache: { bound: () => ({ get() { return observed; }, set(_key, rows) { observed = rows; } }) }, bus: { emit() {} },
    apiFor: () => ({ allTerminals }), agentTerminals: () => observed,
    debounce(fn) { let queued = false; return () => { if (!queued) { queued = true; pending.push(() => { queued = false; fn(); }); } }; },
    setInterval(fn, ms) { const id = ++nextInterval; intervals.set(id, { fn, ms }); return id; },
    clearInterval(id) { intervals.delete(id); },
  };
  const start = source.indexOf('export async function refreshAgentTerminals()');
  const end = source.indexOf('export function currentTree', start);
  vm.runInNewContext('let terminalSeq=0, terminalRead=null, terminalMissed=false;\n' + source.slice(start, end).replace('export ', '') + '\nthis.read=refreshAgentTerminals;', sandbox);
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
    terminalMissed: false,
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
    document: { hidden: false },
    activeHostID: () => 'host', hostFocused: () => true, treeEl: {}, renderSoon() {},
    stampHost: (rows) => rows,
    agentTerminalCache: { bound: () => ({ get: () => snapshots.at(-1), set: (_, rows) => snapshots.push(rows) }) }, bus: { emit() {} },
    apiFor: () => ({ allTerminals: () => new Promise((resolve) => pending.push(resolve)) }),
  };
  vm.runInNewContext('let terminalSeq=0, terminalRead=null, terminalMissed=false;\n' + source.slice(start, end).replace('export ', '') + '\nthis.refresh=refreshAgentTerminals;', sandbox);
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
