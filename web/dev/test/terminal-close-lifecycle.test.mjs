// Production close/notification paths with deferred fake transport. No PTY or browser.
// Promotes the two original lifecycle probes and their passing controls.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as closed from '../../js/termclosed-model.js';
import { removeEven } from '../../js/split-model.js';
import { storageSlot } from '../../js/host-storage.js';
import { CommandBlocks, isFailed } from '../../js/cmdblocks.js';
import { commandDoneMessage } from '../../js/termsignal-model.js';
import { terminalSignal } from '../../js/bridge.js';
import { ApiError, HostScopedMap, activeHostID, hostDirectory, setActiveHost, setHostDirectory } from '../../js/host-client.js';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const section = (start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, start);
  return source.slice(a, b).replace(/^export /gm, '');
};
const settle = () => new Promise(resolve => setImmediate(resolve));
const plain = value => JSON.parse(JSON.stringify(value));
const keys = tree => !tree ? [] : tree.k ? [`${tree.k}:${tree.id}`] : [...keys(tree.a), ...keys(tree.b)];

// Uses the actual history storage, split removal and host-scoped pane tables.
function closeFixture() {
  let host = 'host-a', batch = 0;
  const panes = new HostScopedMap(() => host), termCtx = new HostScopedMap(() => host);
  const app = { wsId: 'ws-a', terms: new HostScopedMap(() => host), agents: new Map() };
  const layouts = new Map(), data = new Map(), requests = [], events = [], changes = [], errors = [];
  const ui = () => layouts.get(host + '/' + app.wsId);
  const focusRef = () => ({ hostID: host, wsID: app.wsId });
  const document = { body: {}, activeElement: null };
  const env = {
    ...closed, removeEven, storageSlot, panes, termCtx, app, document, ApiError,
    newClosedId: () => 'batch-' + ++batch,
    store: { get: (key, fallback) => data.get(key) ?? fallback, set: (key, value) => data.set(key, value) },
    activeHostID: () => host, focusRef,
    stillFocused: ref => ref.hostID === host && ref.wsID === app.wsId,
    apiFor: hostID => ({ deleteTerminal: id => new Promise((resolve, reject) => requests.push({ hostID, id, resolve, reject })) }),
    paneKey: l => `${l.k}:${l.id}`, tabOf: (ctx, key) => ui().tabs.find(t => keys(t.tree).includes(key)),
    ctxUi: ui, T: ui, cur: () => 'ctx', spaces: new Map(),
    asksBeforeClose: () => false, isTileTab: () => false,
    broadcasts: new Set(), broadcastMeta: new Map(), broadcastWs: new Map(),
    bus: { emit: (name, payload) => events.push({ name, ...payload }) },
    saveUiNow: () => changes.push('save'), renderContext: () => changes.push('render'), reconcileBroadcast() {},
    focusActive: () => { changes.push('focus'); return true; }, focusEmpty() {},
    forgetTerminal: (id, hostID) => changes.push(['forget', hostID, id]),
    toast() {}, toastError: (prefix, error) => errors.push(error), shortcutOf: () => 'Mod+Shift+T',
  };
  vm.runInNewContext(section('const leaves =', 'function replaceLeaf')
    + section('const closedKey =', '// A deleted workspace\'s ended terminals')
    + section('async function closePane(', '// FT13-02')
    + section('function dropClosedPane(', '// FT16-02')
    + section('async function closeBatch(', '// FT15-02 收拾这个上下文')
    + '\nthis.readClosed = readClosed;', env);
  function addPane(id, title = 'shell ' + id) {
    const p = { id, key: 'terminal:' + id, kind: 'terminal', ctx: 'ctx', hostID: host,
      info: { id, cwd: '/repo', ws: app.wsId, alive: false }, label: () => title, disposed: 0,
      dispose() { this.disposed++; if (panes.bound(this.hostID).get(this.key) === this) panes.bound(this.hostID).delete(this.key); },
    };
    panes.set(p.key, p); app.terms.set(id, p.info); termCtx.set(id, p.ctx);
    return p;
  }
  function enter(hostID, wsID) {
    host = hostID; app.wsId = wsID;
    if (!layouts.has(host + '/' + wsID)) layouts.set(host + '/' + wsID, { active: null, tabs: [] });
  }
  function split(ids = ['a', 'b']) {
    const tree = ids.map(id => ({ k: 'terminal', id })).reduce((a, b) => ({ d: 'h', r: .5, a, b }));
    ui().tabs = [{ id: 'split', focus: 'terminal:' + ids[0], tree }]; ui().active = 'split';
    return ids.map(id => addPane(id));
  }
  enter(host, app.wsId);
  const original = split();
  return { env, requests, events, changes, errors, panes, app, ui, enter, split, addPane, original,
    records: (ws = app.wsId, hostID = host) => env.readClosed(ws, hostID),
    close: key => env.closePane(key, { ask: false }),
    batch: (why = 'tab') => env.closeBatch(['terminal:a', 'terminal:b'], why),
  };
}

test('control: sequential repeated tab close records the two original panes in one group', async () => {
  const f = closeFixture(), closing = f.env.closeTabs(['split'], 'tab');
  f.requests[0].resolve(); await settle(); f.requests[1].resolve(); await closing;
  await f.env.closeTabs(['split'], 'tab');
  assert.equal(f.requests.length, 2);
  assert.equal(f.records().length, 2);
  assert.equal(closed.groupClosed(f.records()).length, 1);
});

test('C1 overlapping split-tab closes delete and record each original terminal once', async () => {
  const f = closeFixture(), layout = plain(f.ui().tabs[0].tree);
  const first = f.env.closeTabs(['split'], 'tab'), second = f.env.closeTabs(['split'], 'tab');
  assert.deepEqual(f.requests.map(r => r.id), ['a']);
  f.requests[0].resolve(); await settle();
  assert.deepEqual(f.requests.map(r => r.id), ['a', 'b']);
  f.requests[1].reject(new ApiError(404, 'already gone')); await Promise.all([first, second]);
  const records = f.records();
  assert.equal(records.length, 2, 'C1_DUPLICATE_CLOSED_RECORDS');
  assert.deepEqual(records.map(r => r.pane).sort(), ['terminal:a', 'terminal:b']);
  assert.ok(records.every(r => r.batch === 'batch-1' && r.why === 'tab'));
  assert.deepEqual(records.map(r => plain(r.slot.tree)), [layout, layout]);
  assert.equal(closed.groupClosed(records).length, 1);
  assert.equal(f.ui().tabs.length, 0);
  assert.deepEqual(f.original.map(p => p.disposed), [1, 1]);
  assert.equal(f.events.filter(e => e.name === 'terminal-close-start').length, 2);
  assert.equal(f.events.filter(e => e.name === 'terminal-closed').length, 2);
});

test('single-pane/batch overlap shares success and preserves the first action metadata in either order', async t => {
  for (const batchFirst of [false, true]) await t.test(batchFirst ? 'batch first' : 'single first', async () => {
    const f = closeFixture();
    const first = batchFirst ? f.batch() : f.close('terminal:a');
    const second = batchFirst ? f.close('terminal:a') : f.batch();
    assert.equal(f.requests.length, 1);
    f.requests[0].resolve(); await settle();
    assert.equal(f.requests.length, 2);
    f.requests[1].resolve();
    assert.deepEqual(await Promise.all([first, second]), batchFirst ? [2, true] : [true, 2]);
    assert.equal(f.records().length, 2);
    assert.equal(f.records().find(r => r.pane === 'terminal:a').batch || '', batchFirst ? 'batch-1' : '');
    assert.equal(f.records().find(r => r.pane === 'terminal:b').batch, 'batch-1');
    assert.equal(closed.groupClosed(f.records()).length, batchFirst ? 1 : 2);
    assert.deepEqual(f.original.map(p => p.disposed), [1, 1]);
  });
});

test('overlapping failures share one outcome and release the pane for a successful retry', async () => {
  const f = closeFixture(), first = f.close('terminal:a'), second = f.close('terminal:a');
  assert.equal(f.requests.length, 1);
  f.requests[0].reject(new ApiError(503, 'fixture close failure'));
  assert.deepEqual(await Promise.all([first, second]), [undefined, undefined]);
  assert.equal(f.records().length, 0); assert.equal(f.original[0].disposed, 0);
  assert.equal(f.errors.length, 1);
  assert.equal(f.events.filter(e => e.name === 'terminal-close-failed').length, 1);
  const retry = f.close('terminal:a'), overlap = f.close('terminal:a');
  assert.equal(f.requests.length, 2);
  f.requests[1].resolve();
  assert.deepEqual(await Promise.all([retry, overlap]), [true, true]);
  assert.equal(f.records().length, 1); assert.equal(f.original[0].disposed, 1);
});

test('a shared canceled confirmation can be retried without issuing an earlier DELETE', async () => {
  const f = closeFixture(), prompts = [];
  Object.assign(f.env, { asksBeforeClose: () => true, bgOf: () => null, queueNoteOf: async () => '',
    closePaneText: () => ({ title: 'close?', body: '', ok: 'close' }),
    confirmDialog: () => new Promise(resolve => prompts.push(resolve)),
  });
  const first = f.env.closePane('terminal:a'), second = f.env.closePane('terminal:a'); await settle();
  assert.equal(prompts.length, 1); prompts[0](false);
  assert.deepEqual(await Promise.all([first, second]), [undefined, undefined]);
  assert.equal(f.requests.length, 0);
  const retry = f.env.closePane('terminal:a'); await settle();
  assert.equal(prompts.length, 2); prompts[1](true); await settle();
  f.requests[0].resolve(); assert.equal(await retry, true);
});

test('overlapping batches keep successful history and allow the failed member to be retried', async () => {
  const f = closeFixture(), first = f.batch(), second = f.batch();
  f.requests[0].reject(new ApiError(503, 'first member failed')); await settle();
  assert.deepEqual(f.requests.map(r => r.id), ['a', 'b']);
  f.requests[1].resolve(); assert.deepEqual(await Promise.all([first, second]), [1, 1]);
  assert.equal(f.records().length, 1);
  assert.equal(f.records()[0].pane, 'terminal:b'); assert.equal(f.records()[0].batch, 'batch-1');
  const recorded = f.records()[0].id, retry = f.batch();
  assert.deepEqual(f.requests.map(r => r.id), ['a', 'b', 'a']);
  f.requests[2].resolve(); assert.equal(await retry, 1);
  assert.equal(f.records().length, 2); assert.ok(f.records().some(r => r.id === recorded));
  assert.deepEqual(f.original.map(p => p.disposed), [1, 1]);
});

test('a rejected beforeClose shares its error and still allows retry', async () => {
  const f = closeFixture(), error = new Error('fixture beforeClose failure');
  let reject, calls = 0;
  f.original[0].beforeClose = () => { calls++; return new Promise((resolve, fail) => { reject = fail; }); };
  const results = Promise.allSettled([f.close('terminal:a'), f.close('terminal:a')]);
  reject(error);
  for (const result of await results) { assert.equal(result.status, 'rejected'); assert.equal(result.reason, error); }
  assert.equal(calls, 1); assert.equal(f.requests.length, 0);
  f.original[0].beforeClose = async () => true;
  const retry = f.close('terminal:a'); await settle(); f.requests[0].resolve();
  assert.equal(await retry, true);
});

test('shared close keeps source history and leaves the destination workspace layout intact', async () => {
  const f = closeFixture(), first = f.close('terminal:a'), second = f.close('terminal:a');
  f.enter('host-a', 'ws-b'); const destination = f.split(['keep']), layout = plain(f.ui());
  f.requests[0].resolve(); assert.deepEqual(await Promise.all([first, second]), [true, true]);
  assert.equal(f.records('ws-a').length, 1); assert.equal(f.records('ws-b').length, 0);
  assert.deepEqual(plain(f.ui()), layout); assert.equal(destination[0].disposed, 0);
  assert.deepEqual(f.changes, [['forget', 'host-a', 'a']]);
  assert.equal(f.events.find(e => e.name === 'terminal-closed').wsID, 'ws-a');
  assert.equal(f.original[0].disposed, 1);
});

test('a late tab close refreshes the original host even when the new host reuses both IDs', async () => {
  const f = closeFixture();
  f.original[0].info.agent = { run: 'source-run', engine: 'codex' };
  const closing = f.close('terminal:a');
  f.enter('host-b', 'ws-a');
  const [other] = f.split(['a']);
  f.requests[0].resolve();
  await closing;
  assert.equal(other.disposed, 0);
  assert.deepEqual(f.events.filter(e => e.name === 'remote-terminal-closed'), [{
    name: 'remote-terminal-closed', hostID: 'host-a', wsID: 'ws-a', terminalId: 'a', run: 'source-run',
  }]);
});

test('A to B to A shares the old instance and removes it once from the restored layout', async () => {
  const f = closeFixture(), first = f.close('terminal:a');
  f.enter('host-a', 'ws-b'); f.split(['keep']); f.enter('host-a', 'ws-a');
  const second = f.close('terminal:a'); assert.equal(f.requests.length, 1);
  f.requests[0].resolve(); assert.deepEqual(await Promise.all([first, second]), [true, true]);
  assert.deepEqual(keys(f.ui().tabs[0].tree), ['terminal:b']);
  assert.equal(f.records().length, 1); assert.equal(f.original[0].disposed, 1);
  assert.equal(f.changes.filter(c => c === 'save').length, 1);
});

test('batch continuation cannot close same-key panes on a destination workspace or host', async t => {
  for (const hostID of ['host-a', 'host-b']) await t.test(hostID, async () => {
    const f = closeFixture(), first = f.batch(), second = f.batch();
    f.enter(hostID, 'ws-b'); const destination = f.split(['b']), layout = plain(f.ui());
    f.requests[0].resolve(); assert.deepEqual(await Promise.all([first, second]), [1, 1]);
    assert.equal(f.requests.length, 1);
    assert.equal(f.records('ws-a', 'host-a').length, 1); assert.equal(f.records().length, 0);
    assert.deepEqual(plain(f.ui()), layout); assert.equal(destination[0].disposed, 0);
    assert.equal(f.original[1].disposed, 0);
  });
});

test('a batch skips a replaced future member without removing the replacement', async () => {
  const f = closeFixture(), batch = f.batch(), replacement = f.addPane('b');
  f.requests[0].resolve(); assert.equal(await batch, 1);
  assert.equal(f.requests.length, 1); assert.equal(replacement.disposed, 0);
  assert.equal(f.panes.get('terminal:b'), replacement);
});

test('distinct pane instances sharing a key never share a close result', async t => {
  for (const hostID of ['host-a', 'host-b']) await t.test(hostID, async () => {
    const f = closeFixture(), first = f.close('terminal:a');
    if (hostID === 'host-b') { f.enter(hostID, 'ws-b'); f.split(['a']); }
    const replacement = f.addPane('a'), second = f.close('terminal:a');
    assert.equal(f.requests.length, 2);
    assert.deepEqual(f.requests.map(r => r.hostID), ['host-a', hostID]);
    f.requests[0].reject(new ApiError(503, 'old instance failed')); assert.equal(await first, undefined);
    assert.equal(replacement.disposed, 0); assert.equal(f.panes.get(replacement.key), replacement);
    f.requests[1].resolve(); assert.equal(await second, true); assert.equal(replacement.disposed, 1);
    assert.equal(f.original[0].disposed, 0);
  });
});

test('distinct panes with identical history identities remain separate members of a batch', async () => {
  const f = closeFixture(); for (const pane of f.original) pane.label = () => 'same title';
  const closing = f.batch(); f.requests[0].resolve(); await settle(); f.requests[1].resolve();
  assert.equal(await closing, 2); assert.equal(f.requests.length, 2);
  const records = f.records(); assert.equal(records.length, 2);
  assert.equal(closed.recordKey(records[0]), closed.recordKey(records[1]));
  assert.notEqual(records[0].id, records[1].id);
  assert.equal(closed.groupClosed(records).length, 1);
});

// Real CommandBlocks transition, callback, model and bridge; only native postMessage is fake.
function completionFixture(t, host, { exit = 0, visible = false, agent = false } = {}) {
  const previousWindow = globalThis.window, previousHost = activeHostID(), previousHosts = hostDirectory().list();
  const posts = [];
  setHostDirectory([{ id: 'host-a' }, { id: 'host-b' }]); setActiveHost(host);
  globalThis.window = { webkit: { messageHandlers: { loom: { postMessage: m => posts.push(m) } } } };
  t.after(() => { globalThis.window = previousWindow; setHostDirectory(previousHosts); setActiveHost(previousHost); });
  const p = { id: 'only-on-A', hostID: 'host-a', isAgentPane: agent, key: 'terminal:only-on-A', info: { cwd: '/repo' } };
  p.commandDone = vm.runInNewContext('({' + section('  commandDone(b) {', '  // called whenever the pane is shown:') + '}).commandDone', {
    isFloating: () => false, visiblePane: () => visible, renderTabs() {}, isFailed, commandDoneMessage, terminalSignal,
  });
  const blocks = Object.create(CommandBlocks.prototype);
  Object.assign(blocks, { pane: p, recs: new Map(), pending: [], pos: null, paint() {}, live: {} });
  blocks.upsert({ seq: 1, state: 'running', command: 'bounded-build', cwd: '/repo' });
  blocks.upsert({ seq: 1, state: 'done', exit, durationMs: 31000, command: 'bounded-build', cwd: '/repo' });
  return { posts, p };
}

test('control: background completion on the active host has the correct target', t => {
  const f = completionFixture(t, 'host-a');
  assert.equal(f.posts.length, 1); assert.equal(f.posts[0].hostID, 'host-a');
  assert.equal(f.posts[0].terminal, f.p.id); assert.equal(f.p.cmdNews, 'ok');
});

test('C2 a parked host-A completion retains host A while host B is active', async t => {
  for (const exit of [0, 1]) await t.test('exit ' + exit, t => {
    const f = completionFixture(t, 'host-b', { exit });
    assert.equal(f.posts.length, 1);
    assert.equal(f.posts[0].hostID, f.p.hostID, 'C2_COMPLETION_HOST_MISMATCH');
    assert.equal(f.posts[0].terminal, f.p.id); assert.equal(activeHostID(), 'host-b');
    assert.equal(f.p.cmdNews, exit ? 'fail' : 'ok');
    terminalSignal({ type: 'fixture-default' });
    assert.equal(f.posts[1].hostID, 'host-b', 'bridge defaults remain tied to the active host');
  });
});

test('visible and Agent panes still suppress command completion notices', async t => {
  for (const options of [{ visible: true }, { agent: true }]) await t.test(JSON.stringify(options), t => {
    const f = completionFixture(t, 'host-a', options);
    assert.deepEqual(f.posts, []); assert.equal(f.p.cmdNews, undefined);
  });
});

for (const host of ['host-a', 'host-b']) test('a floating close targets the original workspace after a switch to ' + host, async () => {
  const f = closeFixture(), pane = f.original[0];
  f.env.hostFocused = id => f.env.activeHostID() === id;
  f.env.visited = new HostScopedMap(f.env.activeHostID);
  pane.ws = 'ws-a';
  pane.info.agent = { run: 'source-run', engine: 'codex' };
  const closing = f.env.closeFloatingPane(pane);
  f.enter(host, 'ws-b');
  const [other] = f.split(['keep']);
  f.requests[0].resolve();
  await closing;
  assert.equal(other.disposed, 0);
  assert.equal(f.records('ws-a', 'host-a').length, 1);
  assert.equal(f.events.some(e => e.name === 'agents-changed'), false);
  assert.deepEqual(f.events.filter(e => e.name === 'remote-terminal-closed'), [{
    name: 'remote-terminal-closed', hostID: 'host-a', wsID: 'ws-a', terminalId: 'a', run: 'source-run',
  }]);
});
