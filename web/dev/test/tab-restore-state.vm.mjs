import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { removeEven } from '../../js/split-model.js';
import { normalizeClosed, recordClosed } from '../../js/termclosed-model.js';
import { page, clone, ctx, leaf, tab, entries, mappings, tick, offer, finish, read } from './support/tab-restore-fixture.mjs';

const keys = n => !n ? [] : n.k ? [n.k + ':' + n.id] : [...keys(n.a), ...keys(n.b)];
const ids = c => c.tabs.flatMap(t => keys(t.tree));
const splitOf = c => c.tabs.find(t => t.tree?.a?.id === 'A' && t.tree?.b?.id === 'C');
async function started() {
  const p = await page(); p.open('alpha', 'w1'); await offer(p); p.accept([]);
  const done = p.clickRestore(); await tick();
  return { p, done };
}
async function replyPartial(p, done) {
  p.reply('run', { restored: [{ from: 'a', id: 'A' }], failed: [{ from: 'b', error: 'temporary' }, { from: 'c', error: 'temporary' }] });
  await tick(); p.reply('list', entries(['b', 'c']), { ws: 'w1' }); await tick(); await done;
  p.accept(['A']);
}
async function retry(p) {
  const done = p.clickRestore(); await tick();
  p.reply('run', { restored: [{ from: 'b', id: 'B' }, { from: 'c', id: 'C' }] });
  await tick(); p.reply('list', entries([]), { ws: 'w1' }); await tick(); await done;
}

test('A/B histories: not-yet-listed C restores its split, explicitly closed C stays absent', async () => {
  const outcomes = [];
  for (const close of [false, true]) {
    const { p, done } = await started();
    p.seed('alpha', 'w2', {}); p.open('alpha', 'w2'); p.open('alpha', 'w1');
    p.accept(close ? ['A', 'B', 'C'] : ['A', 'B']);
    if (close) {
      const c = p.state.app.ui.contexts[ctx]; c.tabs = c.tabs.filter(t => t.id !== 'tab-C'); c.active = 'tab-A'; p.state.saveUiNow();
    }
    outcomes.push({ before: clone(p.state.app.ui.contexts) });
    await finish(p, done);
    const actual = p.ui('alpha', 'w1').contexts[ctx];
    outcomes.at(-1).actual = actual;
    if (close) assert.deepEqual(actual, outcomes.at(-1).before[ctx]);
    else { assert.ok(splitOf(actual)); assert.equal(splitOf(actual).tree.r, .3); }
  }
  assert.deepEqual(outcomes[0].before, outcomes[1].before);
  assert.notDeepEqual(outcomes[0].actual, outcomes[1].actual);
});

test('selection alone keeps the chosen B while untouched A+C recovers', async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C']);
  p.state.app.ui.contexts[ctx].active = 'tab-B'; p.state.saveUiNow();
  await finish(p, done);
  const c = p.ui('alpha', 'w1').contexts[ctx];
  assert.ok(splitOf(c)); assert.equal(c.active, 'tab-b'); assert.equal(c.tabs.find(t => t.id === c.active)?.tree.id, 'B');
});

test('user reorder is retained across another automatic list and host navigation', async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C']);
  const c = p.state.app.ui.contexts[ctx]; c.tabs.reverse(); c.active = 'tab-B'; p.state.saveUiNow();
  const wanted = clone(c); p.accept(['A', 'B', 'C']); p.seed('beta', 'w1', {}); p.open('beta', 'w1');
  await finish(p, done); assert.deepEqual(p.ui('alpha', 'w1').contexts[ctx], wanted);
});

test('unobserved mapped sibling has a saved anchor beside a user-owned group', async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'X']);
  const c = p.state.app.ui.contexts[ctx];
  c.tabs = [{ id: 'tab-A', tree: { d: 'v', r: .7, a: leaf('A'), b: leaf('X') }, focus: 'terminal:X' }, tab('B')];
  c.active = 'tab-A'; p.state.saveUiNow(); const editedTab = c.tabs[0], editedTree = editedTab.tree; await finish(p, done);
  const result = p.ui('alpha', 'w1').contexts[ctx];
  assert.deepEqual(result.tabs.map(t => keys(t.tree)), [['terminal:A', 'terminal:X'], ['terminal:C'], ['terminal:B']]);
  assert.equal(result.tabs[0].tree.r, .7); assert.equal(result.active, 'tab-A'); assert.equal(result.tabs[0].focus, 'terminal:X');
  assert.equal(p.state.app.ui.contexts[ctx].tabs[0], editedTab);
  assert.equal(p.state.app.ui.contexts[ctx].tabs[0].tree, editedTree, 'an ongoing sash callback still holds the live user tree');
});

test('partial retry after a reload uses advanced identities without storing mapping metadata', async () => {
  const { p: first, done } = await started(); await replyPartial(first, done);
  const snap = first.snapshot();
  assert.deepEqual(Object.keys(snap), [ctx]); assert.deepEqual(keys(snap[ctx].tabs[1].tree), ['terminal:A', 'terminal:c']);
  const storage = Object.fromEntries(Array.from({ length: first.storage.length }, (_, i) => first.storage.key(i)).map(k => [k, first.storage.getItem(k)]));
  const p = await page([], { storage }); p.open('alpha', 'w1');
  p.reply('list', entries(['b', 'c']), { ws: 'w1' }); await tick(); p.accept(['A']);
  await retry(p); p.accept(['A', 'B', 'C']);
  const c = p.ui('alpha', 'w1').contexts[ctx];
  assert.ok(splitOf(c)); assert.equal(splitOf(c).tree.r, .3); assert.equal(splitOf(c).focus, 'terminal:C');
  assert.equal(p.snapshot(), null);
});

test('partial retry retains a selection made after the first success', async () => {
  const { p, done } = await started(); await replyPartial(p, done);
  // The chosen existing A now owns focus, including inside the eventual split.
  p.state.app.ui.contexts[ctx].tabs[0].focus = 'terminal:A';
  p.state.app.ui.contexts[ctx].active = null; p.state.saveUiNow();
  p.state.app.ui.contexts[ctx].active = 'tab-A'; p.state.saveUiNow();
  await retry(p);
  const c = p.ui('alpha', 'w1').contexts[ctx]; assert.ok(splitOf(c));
  assert.equal(c.active, splitOf(c).id); assert.equal(splitOf(c).focus, 'terminal:A');
});

test('closing a first-attempt success cannot resurrect it on retry', async () => {
  const { p, done } = await started(); await replyPartial(p, done);
  p.state.app.ui.contexts[ctx].tabs = []; p.state.app.ui.contexts[ctx].active = null; p.state.saveUiNow();
  await retry(p);
  assert.deepEqual(new Set(ids(p.ui('alpha', 'w1').contexts[ctx])), new Set(['terminal:B', 'terminal:C']));
});

test('empty offer during an in-flight restore retains topology until mapping arrives', async () => {
  const { p, done } = await started();
  const empty = p.restore.refresh(); p.reply('list', entries([]), { ws: 'w1' }); await empty;
  assert.ok(p.snapshot()); await finish(p, done);
  assert.ok(splitOf(p.ui('alpha', 'w1').contexts[ctx])); assert.equal(p.snapshot(), null);
});

test('removed current host rejects delayed offer as well as prune writes', async () => {
  const p = await page(); p.seed('beta', 'w1'); p.open('beta', 'w1');
  p.hosts.setHostDirectory([{ id: 'alpha' }]); p.native.forgetHostStorage('beta');
  p.reply('list', entries(['a', 'b', 'c']), { host: 'beta', ws: 'w1' }); await tick(); p.accept([]);
  assert.equal(p.storage.getItem('loom.restore.beta.w1'), null);
  assert.equal(p.document.querySelector('.restore-bar'), null);
});

test('removed/re-added host cannot accept its old restore callback', async () => {
  const p = await page(); p.seed('beta', 'w1'); p.open('beta', 'w1'); await offer(p); p.accept([]);
  const done = p.clickRestore(); await tick();
  p.hosts.setHostDirectory([{ id: 'alpha' }]); p.native.forgetHostStorage('beta'); p.util.bus.emit('hosts-removed', ['beta']);
  p.hosts.setHostDirectory([{ id: 'alpha' }, { id: 'beta' }]);
  await finish(p, done);
  assert.equal(p.storage.getItem('loom.restore.beta.w1'), null); assert.equal(p.storage.getItem('loom.ws.beta.w1'), null);
});

for (const event of ['workspace-deleted', 'workspace-lists', 'workspace-list-read']) test(`workspace removal via ${event} retires in-flight recovery and retains its history`, async () => {
  const { p, done } = await started();
  const history = p.storage.getItem('loom.ws.alpha.w1'); const snapshot = p.snapshot();
  if (event === 'workspace-deleted') {
    p.util.bus.emit(event, { hostID: 'alpha', wsID: 'w1' });
    p.state.app.workspaces = []; p.accept([]);
  } else if (event === 'workspace-lists') {
    p.state.app.workspaces = []; p.util.bus.emit(event); p.accept([]);
  } else {
    p.seed('beta', 'w1', {}); p.open('beta', 'w1');
    p.util.bus.emit(event, { hostID: 'alpha', workspaces: [] });
  }
  // A reused ID does not authorize the old operation either.
  if (event !== 'workspace-list-read') p.state.app.workspaces = [{ id: 'w1', roots: [{ path: '/repo' }], tasks: [] }];
  await finish(p, done);
  assert.equal(p.storage.getItem('loom.ws.alpha.w1'), history);
  assert.deepEqual(p.snapshot(), snapshot);
});

// Execute the real async close function. Only transport, confirmation and
// terminal rendering are substituted; the production recovery subscriber,
// state writer and host/workspace ownership run in the page VM.
function closeHarness(p, { onScreen = false } = {}) {
  let resolve, reject;
  const deferred = new Promise((yes, no) => { resolve = yes; reject = no; });
  const pane = { id: 'C', hostID: 'alpha', kind: 'terminal', ctx, info: {}, dispose() {} };
  const panes = new Map([['terminal:C', pane]]), calls = [];
  const sandbox = vm.createContext({ panes, focusRef: p.state.focusRef, stillFocused: p.state.stillFocused,
    asksBeforeClose: () => false, closeRecordOf: () => ({ kind: 'shell', context: ctx, cwd: '/repo', title: 'C', tabId: 'tab-C' }),
    apiFor: host => ({ deleteTerminal: id => { calls.push([host, id]); return deferred; } }),
    ApiError: p.hosts.ApiError, bus: p.util.bus, toast() {}, toastError() {},
    app: p.state.app, activeHostID: p.hosts.activeHostID, store: p.util.store,
    storageSlot: (prefix, hostID, wsID) => `${prefix}.${hostID}.${wsID}`, normalizeClosed, recordClosed, forgetTerminal() {},
    dropClosedPane() { throw new Error('this fixture closes after navigation'); },
  });
  const source = read('terminals.js');
  const storageStart = source.indexOf('const closedKey ='), storageEnd = source.indexOf('function closeRecordOf(', storageStart);
  const recordStart = source.indexOf('function recordClosedPane('), recordEnd = source.indexOf('// A deleted workspace', recordStart);
  assert.ok(storageStart >= 0 && storageEnd > storageStart && recordStart >= 0 && recordEnd > recordStart);
  vm.runInContext(source.slice(storageStart, storageEnd) + source.slice(recordStart, recordEnd), sandbox);
  const start = source.indexOf('async function closePane('), end = source.indexOf('// FT13-02', start);
  assert.ok(start >= 0 && end > start); vm.runInContext(source.slice(start, end) + '\nthis.close = closePane;', sandbox);
  if (onScreen) {
    Object.assign(sandbox, { app: p.state.app, ctxUi: key => p.state.app.ui.contexts[key],
      tabOf: (context, key) => p.state.app.ui.contexts[context].tabs.find(t => keys(t.tree).includes(key)),
      spaces: new Map(), termCtx: new Map(), broadcasts: new Map(), broadcastMeta: new Map(), broadcastWs: new Map(),
      removeEven, leafKeys: keys, saveUiNow: p.state.saveUiNow,
      reconcileBroadcast: tab => calls.push(['broadcast', keys(tab.tree)]), renderContext() {}, cur: () => ctx, focusActive: () => true,
    });
    const start = source.indexOf('function dropClosedPane('), end = source.indexOf('// FT16-02', start);
    assert.ok(start >= 0 && end > start); vm.runInContext(source.slice(start, end), sandbox);
  }
  return { close: () => sandbox.close('terminal:C'), resolve, reject, calls };
}

for (const result of ['success', '404', '500']) test(`async close ${result} after same-ID host move keeps original ownership`, async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C']);
  const h = closeHarness(p), closing = h.close(); await tick();
  p.seed('beta', 'w1', { [ctx]: { tabs: [tab('foreign')], active: 'tab-foreign' } }); p.open('beta', 'w1');
  const destination = p.ui('beta', 'w1');
  if (result === 'success') h.resolve({}); else h.reject(new p.hosts.ApiError(Number(result), 'close response'));
  await closing; await finish(p, done);
  assert.deepEqual(h.calls[0], ['alpha', 'C']); assert.deepEqual(p.ui('beta', 'w1'), destination);
  assert.equal(ids(p.ui('alpha', 'w1').contexts[ctx]).includes('terminal:C'), result === '500');
  const records = p.util.store.get('loom.closed.alpha.w1', []);
  assert.equal(records.length, result === '500' ? 0 : 1);
  if (result !== '500') { assert.equal(records[0].title, 'C'); assert.equal(records[0].context, ctx); }
  assert.equal(p.util.store.get('loom.closed.beta.w1', null), null);
});

test('renamed terminal metadata survives the mapping and layout rebuild', async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C']);
  const renamed = { id: 'A', ws: 'w1', context: ctx, title: '用户的新名字', pinned: true };
  p.state.app.terms.set('A', renamed); p.util.bus.emit('terminal-title', { hostID: 'alpha', ...renamed });
  await finish(p, done);
  assert.deepEqual(clone(p.state.app.terms.get('A')), renamed); assert.ok(splitOf(p.ui('alpha', 'w1').contexts[ctx]));
});

for (const success of [true, false]) test(`restore response precedes outstanding background close (${success ? 'success' : 'failure'})`, async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C']);
  const h = closeHarness(p), closing = h.close(); await tick();
  await finish(p, done); assert.ok(p.snapshot(), 'the outstanding close still belongs to this recovery');
  p.seed('beta', 'w1', {}); p.open('beta', 'w1'); const destination = p.ui('beta', 'w1');
  if (success) h.resolve({}); else h.reject(new p.hosts.ApiError(500, 'failed'));
  await closing;
  assert.equal(ids(p.ui('alpha', 'w1').contexts[ctx]).includes('terminal:C'), !success);
  assert.deepEqual(p.ui('beta', 'w1'), destination); assert.equal(p.snapshot(), null);
});

test('failed entries dismissed after navigating away release their recovery record', async () => {
  const { p, done } = await started(); await replyPartial(p, done);
  const dismiss = p.document.querySelectorAll('.restore-bar button').find(b => b.textContent === '忽略');
  const dismissed = dismiss._on.click({}); await tick();
  p.seed('beta', 'w1', {}); p.open('beta', 'w1'); p.reply('dismiss', { dismissed: 2 }); await dismissed;
  assert.equal(p.snapshot(), null);
  // A later ordinary save/close event must not recreate a finished snapshot.
  p.util.bus.emit('terminal-closed', { hostID: 'alpha', wsID: 'w1', id: 'A' });
  assert.equal(p.snapshot(), null);
});

test('an older refresh finalizer cannot retire the next partial-recovery attempt', async () => {
  const { p, done } = await started();
  const action = p.document.querySelector('.restore-bar .primary')._on.click;
  p.reply('run', { restored: [{ from: 'a', id: 'A' }], failed: [{ from: 'b' }, { from: 'c' }] }); await tick();
  const second = action({}); await tick();
  p.reply('list', entries([]), { ws: 'w1' }); await tick(); await done;
  const refresh = p.restore.refresh(); p.reply('list', entries([]), { ws: 'w1' }); await refresh;
  assert.ok(p.snapshot());
  p.reply('run', { restored: [{ from: 'b', id: 'B' }, { from: 'c', id: 'C' }] }); await tick();
  p.reply('list', entries([]), { ws: 'w1' }); await tick(); await second;
  assert.ok(splitOf(p.ui('alpha', 'w1').contexts[ctx]));
});

test('the actual sidebar delete success invalidates recovery before its navigation callback', async () => {
  const { p, done } = await started(); const events = [];
  p.util.bus.on('workspace-deleted', value => events.push(clone(value)));
  const source = read('sidebar.js');
  const start = source.indexOf('async function deleteWorkspace('), end = source.indexOf('// 恢复已删除的工作区', start);
  const sandbox = vm.createContext({ app: p.state.app, activeHostID: p.hosts.activeHostID, hostFocused: hostID => hostID === p.hosts.activeHostID(), navigationIntent: () => () => true, bus: p.util.bus,
    catalogOf: () => null, noteCatalog() {},
    apiFor: hostID => ({ deletePlan: async () => ({ token: 'plan', terminals: [] }), deleteWorkspace: async id => { assert.equal(hostID, 'alpha'); assert.equal(id, 'w1'); return {}; } }),
    deleteText: () => ({}), confirmDialog: async () => true, deleteNotices: () => [], toast() {}, toastError() {},
    hooks: { workspacesChanged: () => { p.seed('alpha', 'w2', {}); p.open('alpha', 'w2'); } },
  });
  assert.ok(start >= 0 && end > start); vm.runInContext(source.slice(start, end) + '\nthis.remove = deleteWorkspace;', sandbox);
  await sandbox.remove({ id: 'w1', name: 'source' }); const history = p.storage.getItem('loom.ws.alpha.w1');
  await finish(p, done);
  assert.deepEqual(events, [{ hostID: 'alpha', wsID: 'w1' }]); assert.equal(p.storage.getItem('loom.ws.alpha.w1'), history);
});

test('the actual background catalog read retires recovery for an absent workspace', async () => {
  const { p, done } = await started(); p.seed('beta', 'w1', {}); p.open('beta', 'w1');
  const history = p.storage.getItem('loom.ws.alpha.w1'); const calls = [];
  const source = read('hosts.js');
  const start = source.indexOf('export async function loadCatalog('), end = source.indexOf('// The user asked', start);
  const cycle = { reset() {}, isExhausted: false };
  const sandbox = vm.createContext({ activeHostID: p.hosts.activeHostID, hostView: () => ({ online: true }), cycleOf: () => cycle,
    loading: new Map(), timers: new Map(), sequence: 0, clearTimeout() {}, bus: p.util.bus,
    apiFor: hostID => ({ projects: async () => { calls.push(hostID); return []; }, workspaces: async () => [] }), noteCatalog() {},
  });
  assert.ok(start >= 0 && end > start); vm.runInContext(source.slice(start, end).replace('export ', '') + '\nthis.read = loadCatalog;', sandbox);
  assert.equal(await sandbox.read('alpha'), true); await finish(p, done);
  assert.deepEqual(calls, ['alpha']); assert.equal(p.storage.getItem('loom.ws.alpha.w1'), history);
});

test('on-screen close retains the real pane cleanup and equal-row behaviour', async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C', 'X']);
  const c = p.state.app.ui.contexts[ctx];
  c.tabs = [{ id: 'group', tree: { d: 'h', r: 1 / 3, a: leaf('A'), b: { d: 'h', r: .5, a: leaf('C'), b: leaf('X') } }, focus: 'terminal:C' }, tab('B')];
  c.active = 'group'; p.state.saveUiNow();
  const h = closeHarness(p, { onScreen: true }), closing = h.close(); await tick(); h.resolve({}); await closing;
  await finish(p, done);
  const result = p.ui('alpha', 'w1').contexts[ctx];
  assert.deepEqual(keys(result.tabs[0].tree), ['terminal:A', 'terminal:X']); assert.equal(result.tabs[0].tree.r, .5);
  assert.deepEqual(h.calls.find(c => c[0] === 'broadcast'), ['broadcast', ['terminal:A', 'terminal:X']]);
  assert.equal(result.active, 'group'); assert.equal(result.tabs[0].focus, 'terminal:A');
});

test('background close uses the same equal-row and adjacent selection rules', async () => {
  const { p, done } = await started(); p.accept(['A', 'B', 'C', 'X']);
  const c = p.state.app.ui.contexts[ctx];
  c.tabs = [{ id: 'group', tree: { d: 'h', r: 1 / 3, a: leaf('A'), b: { d: 'h', r: .5, a: leaf('C'), b: leaf('X') } }, focus: 'terminal:C' }, tab('B')];
  c.active = 'group'; p.state.saveUiNow();
  const h = closeHarness(p), closing = h.close(); await tick(); p.seed('beta', 'w1', {}); p.open('beta', 'w1'); h.resolve({}); await closing;
  await finish(p, done); const result = p.ui('alpha', 'w1').contexts[ctx];
  assert.equal(result.tabs[0].tree.r, .5); assert.deepEqual(keys(result.tabs[0].tree), ['terminal:A', 'terminal:X']);
  assert.equal(result.active, 'group'); assert.equal(result.tabs[0].focus, 'terminal:A');
});
