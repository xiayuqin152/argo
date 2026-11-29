// Session persistence: authoritative terminal reads and host-scoped layout
// snapshots. node --test web/dev/test/session-layout.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  makeNativeLayout, nativeRecordWins,
  parseNativeLayout, sanitizeUi, sanitizeEditorTabs, validTerminalList,
} from '../../js/layout-model.js';
import { LAYOUT_OWNER_KEY, LAYOUT_STASH_PREFIX } from '../../js/native-layout.js';
import { setPageHost } from '../../js/host-client.js';
import {
  LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT, LAYOUT_SAVED_AT, LAYOUT_WS, storageSlot,
} from '../../js/host-storage.js';
import { loadTerminalList } from '../../js/workspace-load.js';

// Layout records are scoped by host: one origin can hold several hosts, and two
// hosts may use the same workspace id.
const wsKey = (h, w) => storageSlot(LAYOUT_WS, h, w);
const savedAtKey = (h, w) => storageSlot(LAYOUT_SAVED_AT, h, w);
const lastKey = (h) => storageSlot(LAYOUT_LAST_WS, h);
const lastAtKey = (h) => storageSlot(LAYOUT_LAST_WS_SAVED_AT, h);

const term = (id, extra = {}) => ({ id, ws: 'w1', cwd: '/repo', context: 'root:/repo', ...extra });

test('editor tab layout preserves order and names across origins without iframe identities or buffers', () => {
  const tabs = { tabs: [
    { id: 'tab-b', title: '资料 B', context: 'root:/b', roots: ['/b'], token: 'frame-token', scope: '/private/scope', window: 'native-b', script: 'never persist', buffer: 'unsaved code' },
    { id: 'tab-a', title: '源代码', context: 'root:/a', roots: ['/a', '/a'] },
  ], active: 'tab-a', manual: true, output: 'private output' };
  const clean = sanitizeEditorTabs(tabs);
  assert.deepEqual(clean, { tabs: [
    { id: 'tab-b', title: '资料 B', context: 'root:/b', roots: ['/b'] },
    { id: 'tab-a', title: '源代码', context: 'root:/a', roots: ['/a'] },
  ], active: 'tab-a', manual: true });
  const layout = makeNativeLayout({ hostID: 'host-a', savedAt: 10, lastWs: 'w1', workspaces: { w1: { savedAt: 10, ui: { ctx: 'root:/a', editorTabs: tabs } } } });
  assert.deepEqual(parseNativeLayout(layout, 'host-a').workspaces.w1.ui.editorTabs, clean);
  for (const secret of ['frame-token', '/private/scope', 'native-b', 'never persist', 'unsaved code', 'private output']) assert.equal(JSON.stringify(layout).includes(secret), false);
  assert.deepEqual(sanitizeEditorTabs({ tabs: [], active: null, manual: true }), { tabs: [], active: null, manual: true });
  assert.equal(sanitizeEditorTabs({ ...tabs, active: 'missing' }).active, 'tab-b');
  // D68: one unusable tab is skipped, never the whole group.
  const good = tabs.tabs[1];
  for (const bad of [
    { ...tabs.tabs[0], roots: ['relative'] },
    { ...tabs.tabs[0], title: 'bad\nname' },
    { ...tabs.tabs[0], id: 'path/identity' },
    { ...good },
    null,
  ]) {
    const got = sanitizeEditorTabs({ tabs: [good, bad], active: 'tab-a', manual: true });
    assert.deepEqual(got, { tabs: [{ id: 'tab-a', title: '源代码', context: 'root:/a', roots: ['/a'] }], active: 'tab-a', manual: true }, JSON.stringify(bad));
    assert.deepEqual(sanitizeUi({ ctx: 'root:/a', editorTabs: { tabs: [bad, good], active: 'tab-a' } }).editorTabs.tabs.map((t) => t.id), ['tab-a']);
  }
  const many = Array.from({ length: 14 }, (_, i) => ({ ...good, id: 't' + i }));
  assert.deepEqual(sanitizeEditorTabs({ tabs: many }).tabs.map((t) => t.id), many.slice(0, 12).map((t) => t.id), 'past the limit only the extra tabs go');
  // A container that is not a tab list leaves editorTabs out; the record stays.
  for (const container of [{ tabs: 'x' }, 'x', 5]) {
    assert.equal(sanitizeEditorTabs(container), null);
    assert.deepEqual(sanitizeUi({ ctx: 'root:/a', editorTabs: container }), { ctx: 'root:/a' });
  }
});

test('terminal list: only a complete array of this workspace\'s terminals is usable', () => {
  assert.deepEqual(validTerminalList([], 'w1'), []);
  assert.deepEqual(validTerminalList([term('a'), term('b')], 'w1').map((t) => t.id), ['a', 'b']);
  assert.deepEqual(validTerminalList([{ id: 'a' }], 'w1'), [{ id: 'a' }]);
  for (const bad of [
    null, undefined, {}, '[]', [null], [{}], [{ id: '' }], [{ id: 3 }],
    [{ id: 'a' }, { id: 'a' }], [{ id: 'a', ws: 'other' }], [{ id: 'a', context: 4 }],
  ]) assert.equal(validTerminalList(bad, 'w1'), null, JSON.stringify(bad));
});

test('terminal loader: a failed read never becomes an empty list', async () => {
  const seen = [];
  const sleeps = [];
  let n = 0;
  const res = await loadTerminalList({
    wsId: 'w1',
    fetchList: async () => { n += 1; if (n < 3) { const e = new Error('503'); e.status = 503; throw e; } return []; },
    isCurrent: () => true,
    onRetry: (x) => seen.push(x.failures),
    sleep: async (ms) => { sleeps.push(ms); },
  });
  assert.equal(res.state, 'ready');
  assert.deepEqual(res.list, []);
  assert.equal(res.attempts, 3);
  assert.deepEqual(seen, [1, 2]);
  assert.deepEqual(sleeps, [1000, 2000]);
});

test('terminal loader: permission errors stop immediately with a recoverable state', async () => {
  let calls = 0;
  const res = await loadTerminalList({
    wsId: 'w1',
    fetchList: async () => { calls += 1; const e = new Error('forbidden'); e.status = 403; throw e; },
    isCurrent: () => true,
    sleep: async () => { throw new Error('must not retry'); },
  });
  assert.equal(calls, 1);
  assert.equal(res.state, 'failed');
  assert.equal(res.status, 403);
  assert.equal(res.transient, false);
});

test('terminal loader: malformed success is invalid, network errors stop after three attempts', async () => {
  const bad = await loadTerminalList({ wsId: 'w1', fetchList: async () => null, isCurrent: () => true });
  assert.equal(bad.state, 'invalid');
  let calls = 0;
  const retried = await loadTerminalList({
    wsId: 'w1',
    fetchList: async () => { calls += 1; if (calls < 3) throw new Error('offline'); return [term('t1')]; },
    isCurrent: () => true,
    sleep: async () => {},
  });
  assert.equal(calls, 3);
  assert.equal(retried.state, 'ready');
  assert.equal(retried.attempts, 3);
  assert.deepEqual(retried.list.map((t) => t.id), ['t1']);
  let downCalls = 0;
  const down = await loadTerminalList({
    wsId: 'w1',
    fetchList: async () => { downCalls += 1; throw new Error('offline'); },
    isCurrent: () => true,
    sleep: async () => {},
  });
  assert.equal(downCalls, 3);
  assert.equal(down.state, 'failed');
  assert.equal(down.exhausted, true);
  // A permission error is not transient: it stops at once instead of retrying.
  let denied = 0;
  const permanent = await loadTerminalList({
    wsId: 'w1',
    fetchList: async () => { denied += 1; throw Object.assign(new Error('denied'), { status: 403 }); },
    isCurrent: () => true,
    sleep: async () => {},
  });
  assert.equal(permanent.state, 'failed');
  assert.equal(permanent.permanent, true);
  assert.equal(denied, 1);
  // Boot mode: one attempt returns a retry descriptor instead of holding the
  // caller forever; the caller owns the next timer.
  let bootCalls = 0;
  const boot = await loadTerminalList({
    wsId: 'w1',
    fetchList: async () => { bootCalls += 1; throw new Error('offline'); },
    isCurrent: () => true,
    sleep: async () => {},
    stopAfterFailure: true,
  });
  assert.equal(bootCalls, 1);
  assert.equal(boot.state, 'retry');
  assert.equal(boot.failures, 1);
  assert.equal(boot.delay, 1000);
});

test('terminal loader: a delayed answer for the old workspace is stale, not applied', async () => {
  let current = 'a';
  let release;
  const waiting = new Promise((r) => { release = r; });
  const p = loadTerminalList({
    wsId: 'a',
    fetchList: async () => { await waiting; return [term('old', { ws: 'a' })]; },
    isCurrent: () => current === 'a',
  });
  current = 'b';
  release();
  assert.deepEqual(await p, { state: 'stale' });
});

test('layout sanitizer keeps split trees, editor and other pane kinds', () => {
  const ui = {
    ctx: 'root:/repo', codeHidden: true, sizes: { sidebar: 300, code: 0.4, junk: 9 },
    contexts: {
      'root:/repo': {
        active: 'tab-a', lastRoot: '/repo', editor: { open: true, root: '/repo' }, futureField: { ok: true },
        tabs: [{ id: 'tab-a', focus: 'terminal:t1', tree: { d: 'h', r: 0.63, a: { k: 'terminal', id: 't1' }, b: { k: 'browser', id: 'b1' } } }],
      },
    },
    selected: ['/repo'], collapsed: ['task:x'], follow: { r1: true }, browser: { b1: { tab: 'bt', run: null } },
  };
  const out = sanitizeUi(ui);
  assert.deepEqual(out.contexts['root:/repo'].editor, { open: true, root: '/repo' });
  assert.deepEqual(out.contexts['root:/repo'].tabs[0].tree.b, { k: 'browser', id: 'b1' });
  assert.deepEqual(out.contexts['root:/repo'].futureField, { ok: true });
  assert.deepEqual(out.sizes, { sidebar: 300, code: 0.4 });
  assert.equal(out.codeHidden, true);
});

test('layout sanitizer never copies credentials, transcripts or terminal output', () => {
  const out = sanitizeUi({
    ctx: 'x', token: 'secret', contexts: {
      x: { active: 't', token: 'secret', tabs: [{ id: 't', transcript: ['hi'], output: 'raw', cookie: 'c',
        tree: { k: 'terminal', id: 'term', authorization: 'Bearer x', meta: { password: 'p', ok: 1 } } }] },
    },
    browser: { b: { cookie: 'c', tab: 'x' } },
  });
  const text = JSON.stringify(out);
  for (const bad of ['secret', 'Bearer', 'transcript', 'cookie', 'password', '"output"', 'raw']) assert.ok(!text.includes(bad), bad);
  assert.equal(out.contexts.x.tabs[0].tree.meta.ok, 1);
});

test('native layout parsing is host-scoped and versioned', () => {
  const rec = makeNativeLayout({ hostID: 'host-a', lastWs: 'w1', savedAt: 10, workspaces: { w1: { savedAt: 10, ui: { ctx: 'root:/a' } } } });
  assert.ok(rec);
  assert.deepEqual(parseNativeLayout(rec, 'host-a').workspaces.w1.ui.ctx, 'root:/a');
  assert.equal(parseNativeLayout(rec, 'host-b'), null);
  assert.equal(parseNativeLayout({ ...rec, version: 2 }, 'host-a'), null, 'a newer snapshot is not read');
  assert.equal(parseNativeLayout({ ...rec, workspaces: null }, 'host-a'), null);
  assert.equal(parseNativeLayout(null, 'host-a'), null);
  assert.equal(makeNativeLayout({ hostID: 'h', savedAt: 1, workspaces: { 'bad key': { savedAt: 1, ui: { ctx: 'x' } } } }), null);
});

test('newer native record wins, stale injected layouts do not overwrite current records', () => {
  assert.equal(nativeRecordWins(null, 0, { savedAt: 1 }), true);
  assert.equal(nativeRecordWins('{}', 5, { savedAt: 6 }), true);
  assert.equal(nativeRecordWins('{}', 6, { savedAt: 6 }), false);
  assert.equal(nativeRecordWins('{}', 7, { savedAt: 6 }), false);
});

function makeStorage(initial = {}) {
  const data = new Map(Object.entries(initial));
  let failSet = null, failRemove = null;
  const quota = () => { const e = new Error('QuotaExceededError'); e.name = 'QuotaExceededError'; return e; };
  return {
    get length() { return data.size; },
    key(i) { return [...data.keys()][i] ?? null; },
    getItem(k) { return data.has(k) ? data.get(k) : null; },
    setItem(k, v) { if (failSet?.(k, v)) throw quota(); data.set(k, String(v)); },
    removeItem(k) { if (failRemove?.(k)) throw quota(); data.delete(k); },
    failSet(fn) { failSet = fn; },
    failRemove(fn) { failRemove = fn; },
  };
}

function fakeWindow({ host = 'host-a', layout = null, local = {}, webkit = false, store = null } = {}) {
  const storage = store || makeStorage(local);
  const win = { loomNative: { hostID: host, hostLayouts: { [host]: layout } }, localStorage: storage, addEventListener() {} };
  if (webkit) win.webkit = { messageHandlers: { loom: { postMessage: (m) => win.posts.push(m) } } };
  win.posts = [];
  return win;
}

test('hydrating a fresh origin uses the host snapshot; a newer local record wins', async () => {
  const nativeLayout = makeNativeLayout({
    hostID: 'host-a', lastWs: 'w1', savedAt: 20,
    workspaces: {
      w1: { savedAt: 20, ui: { ctx: 'root:/native', codeHidden: true, contexts: {} } },
      w2: { savedAt: 15, ui: { ctx: 'root:/two', contexts: {} } },
    },
  });
  // native-layout reads the browser globals, so install this window there.
  const prev = globalThis.window;
  const win = fakeWindow({ layout: nativeLayout, local: {
    [wsKey('host-a', 'w2')]: JSON.stringify({ ctx: 'root:/local-newer', contexts: {} }),
    [savedAtKey('host-a', 'w2')]: '30',
    'unrelated.key': 'keep',
  } });
  globalThis.window = win;
  try {
    const { hydrateNativeLayout } = await import(`../../js/native-layout.js?${Date.now()}`);
    const res = hydrateNativeLayout(win);
    assert.deepEqual(res, { applied: 1, skipped: 1 });
    assert.equal(JSON.parse(win.localStorage.getItem(wsKey('host-a', 'w1'))).ctx, 'root:/native');
    assert.equal(JSON.parse(win.localStorage.getItem(wsKey('host-a', 'w2'))).ctx, 'root:/local-newer');
    assert.equal(win.localStorage.getItem(lastKey('host-a')), JSON.stringify('w1'));
    assert.equal(win.localStorage.getItem('unrelated.key'), 'keep');
  } finally { globalThis.window = prev; }
});

test('host A snapshot is never applied to host B', async () => {
  const nativeLayout = makeNativeLayout({ hostID: 'host-a', lastWs: 'w1', savedAt: 20, workspaces: { w1: { savedAt: 20, ui: { ctx: 'root:/a', contexts: {} } } } });
  const prev = globalThis.window;
  const win = fakeWindow({ host: 'host-b', layout: nativeLayout });
  globalThis.window = win;
  try {
    const { hydrateNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 1}`);
    assert.deepEqual(hydrateNativeLayout(win), { applied: 0, skipped: 0 });
    assert.equal(win.localStorage.getItem(wsKey('host-a', 'w1')), null);
  } finally { globalThis.window = prev; }
});

test('publishing includes only layout keys for the current host', async () => {
  const prev = globalThis.window;
  const win = fakeWindow({
    host: 'host-a', webkit: true,
    local: {
      [wsKey('host-a', 'w1')]: JSON.stringify({ ctx: 'root:/one', contexts: {} }),
      [savedAtKey('host-a', 'w1')]: '5',
      [lastKey('host-a')]: JSON.stringify('w1'),
      [LAYOUT_OWNER_KEY]: 'host-a',
      'loom.settings': JSON.stringify({ termFont: 99, token: 'secret' }),
      'loom.agent.recent': JSON.stringify(['claude']),
      [lastAtKey('host-a')]: '5',
    },
  });
  globalThis.window = win;
  try {
    const { publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 2}`);
    const ok = publishNativeLayout({ wsId: 'w1', ui: { ctx: 'root:/one', contexts: {}, codeHidden: true }, savedAt: 9 });
    assert.equal(ok, true);
    assert.equal(win.posts.length, 1);
    const msg = win.posts[0];
    assert.equal(msg.type, 'layoutSave');
    assert.equal(msg.hostID, 'host-a');
    assert.equal(msg.snapshot.version, 1);
    assert.deepEqual(Object.keys(msg.snapshot.workspaces), ['w1']);
    assert.equal(msg.snapshot.workspaces.w1.ui.codeHidden, true);
    assert.ok(!JSON.stringify(msg).includes('termFont'));
    assert.ok(!JSON.stringify(msg).includes('secret'));
    assert.ok(!JSON.stringify(msg).includes('claude'));
  } finally { globalThis.window = prev; }
});

// perf_audit M6: a save is one workspace's record after the first one of the page session.
const CAPS_PATCH = ['browser.find', 'layout.patch'];
function patchWindow({ workspaces = 3, caps = CAPS_PATCH, host = 'host-a' } = {}) {
  const local = {
    [LAYOUT_OWNER_KEY]: host, [lastKey(host)]: JSON.stringify('w0'), [lastAtKey(host)]: '5',
    'loom.settings': JSON.stringify({ termFont: 99, token: 'secret' }),
  };
  for (let i = 0; i < workspaces; i++) {
    local[wsKey(host, 'w' + i)] = JSON.stringify({ ctx: 'root:/old/' + i, contexts: {} });
    local[savedAtKey(host, 'w' + i)] = String(10 + i);
  }
  const win = fakeWindow({ host, webkit: true, local });
  if (caps) win.loom = { shell: { build: 1, caps } };
  const reads = { getItem: 0, key: 0 };
  const store = win.localStorage;
  const getItem = store.getItem.bind(store), key = store.key.bind(store);
  store.getItem = (k) => { reads.getItem += 1; return getItem(k); };
  store.key = (i) => { reads.key += 1; return key(i); };
  return { win, reads };
}
const publishFrom = async (win, n) => {
  const prev = globalThis.window;
  globalThis.window = win;
  const mod = await import(`../../js/native-layout.js?${Date.now()}-${n}`);
  return { mod, restore: () => { globalThis.window = prev; } };
};
const uiOf = (ctx) => ({ ctx, contexts: { [ctx]: { tabs: [], active: null } }, codeHidden: true, token: 'secret' });

test('layout.patch shell: the first save of a page session carries every workspace, merged; later saves carry one', async () => {
  const { win } = patchWindow({ workspaces: 4 });
  const { mod, restore } = await publishFrom(win, 'seed');
  try {
    assert.equal(mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/new/1'), savedAt: 100 }), true);
    const seed = win.posts.at(-1);
    assert.equal(seed.type, 'layoutSave');
    assert.equal(seed.merge, true, 'the shell folds it in, never replaces with it');
    assert.deepEqual(Object.keys(seed.snapshot.workspaces).sort(), ['w0', 'w1', 'w2', 'w3']);
    assert.equal(seed.snapshot.workspaces.w1.ui.ctx, 'root:/new/1');
    assert.equal(seed.snapshot.workspaces.w2.ui.ctx, 'root:/old/2');

    assert.equal(mod.publishNativeLayout({ wsId: 'w2', ui: uiOf('root:/new/2'), savedAt: 200 }), true);
    const delta = win.posts.at(-1);
    assert.equal(delta.merge, true);
    assert.deepEqual(Object.keys(delta.snapshot.workspaces), ['w2'], 'only the saved workspace');
    assert.equal(delta.snapshot.workspaces.w2.ui.ctx, 'root:/new/2');
    assert.equal(delta.snapshot.workspaces.w2.savedAt, 200);
    assert.equal(delta.snapshot.lastWs, 'w0', 'the last workspace still rides along');
    assert.equal(delta.snapshot.savedAt, 200);
    assert.equal(delta.hostID, 'host-a');
    for (const bad of ['secret', 'termFont']) assert.ok(!JSON.stringify(delta).includes(bad), bad);
  } finally { restore(); }
});

test('layout.patch shell: what a save reads from localStorage does not grow with the number of workspaces', async () => {
  const counts = [];
  for (const n of [3, 12, 60]) {
    const { win, reads } = patchWindow({ workspaces: n });
    const { mod, restore } = await publishFrom(win, 'count' + n);
    try {
      mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/a'), savedAt: 1 });   // the seed
      reads.getItem = 0; reads.key = 0;
      for (let i = 0; i < 5; i++) mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/b' + i), savedAt: 2 + i });
      counts.push({ n, getItem: reads.getItem, key: reads.key, bytes: JSON.stringify(win.posts.at(-1)).length });
    } finally { restore(); }
  }
  assert.deepEqual(counts.map((c) => c.getItem), [counts[0].getItem, counts[0].getItem, counts[0].getItem], JSON.stringify(counts));
  assert.deepEqual(counts.map((c) => c.key), [0, 0, 0], 'no key enumeration in a steady save');
  assert.ok(counts[2].bytes < counts[0].bytes * 1.2, `the message does not grow either: ${JSON.stringify(counts)}`);
});

test('a shell without layout.patch always gets the complete set and no merge flag', async () => {
  for (const caps of [null, ['browser.find', 'browser.zoom']]) {
    const { win } = patchWindow({ workspaces: 3, caps });
    const { mod, restore } = await publishFrom(win, 'legacy' + JSON.stringify(caps));
    try {
      for (let i = 0; i < 3; i++) mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/n' + i), savedAt: 10 + i });
      assert.equal(win.posts.length, 3);
      for (const m of win.posts) {
        assert.equal('merge' in m, false, 'an old shell would replace its snapshot with whatever it gets');
        assert.deepEqual(Object.keys(m.snapshot.workspaces).sort(), ['w0', 'w1', 'w2']);
      }
    } finally { restore(); }
  }
});

test('layout.patch shell: a rejected save seeds again, and a failed post is not a seed', async () => {
  const { win } = patchWindow({ workspaces: 3 });
  const { mod, restore } = await publishFrom(win, 'reseed');
  try {
    let fail = true;
    const post = win.webkit.messageHandlers.loom.postMessage;
    win.webkit.messageHandlers.loom.postMessage = (m) => { if (fail) throw new Error('bridge down'); post(m); };
    assert.equal(mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/a'), savedAt: 1 }), false);
    fail = false;
    mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/b'), savedAt: 2 });
    assert.equal(Object.keys(win.posts.at(-1).snapshot.workspaces).length, 3, 'the post that failed was not the seed');
    mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/c'), savedAt: 3 });
    assert.equal(Object.keys(win.posts.at(-1).snapshot.workspaces).length, 1);
    mod.reseedNativeLayout();   // main.js calls this on the shell's layoutError
    mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/d'), savedAt: 4 });
    assert.equal(Object.keys(win.posts.at(-1).snapshot.workspaces).length, 3, 'the next save carries every workspace again');
    assert.equal(win.posts.at(-1).merge, true);
  } finally { restore(); }
});

test('layout.patch shell: every host of the unified window is seeded once on its own', async () => {
  const { win } = patchWindow({ workspaces: 3 });
  for (let i = 0; i < 2; i++) win.localStorage.setItem(wsKey('host-b', 'w' + i), JSON.stringify({ ctx: 'root:/b/' + i, contexts: {} }));
  win.localStorage.setItem(lastKey('host-b'), JSON.stringify('w0'));
  const { mod, restore } = await publishFrom(win, 'perhost');
  try {
    mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/a1'), savedAt: 1 });
    assert.equal(Object.keys(win.posts.at(-1).snapshot.workspaces).length, 3, 'host-a seed');
    // host-a is seeded; host-b is not, so its first save still carries all its records.
    mod.publishNativeLayout({ hostID: 'host-b', wsId: 'w1', ui: uiOf('root:/b1'), savedAt: 2 });
    const seedB = win.posts.at(-1);
    assert.equal(seedB.hostID, 'host-b');
    assert.deepEqual(Object.keys(seedB.snapshot.workspaces).sort(), ['w0', 'w1']);
    assert.equal(seedB.snapshot.workspaces.w0.ui.ctx, 'root:/b/0', 'host-b\'s own record, never host-a\'s');
    mod.publishNativeLayout({ hostID: 'host-b', wsId: 'w0', ui: uiOf('root:/b0'), savedAt: 3 });
    assert.deepEqual(Object.keys(win.posts.at(-1).snapshot.workspaces), ['w0'], 'host-b now sends one record');
    mod.publishNativeLayout({ wsId: 'w2', ui: uiOf('root:/a2'), savedAt: 4 });
    assert.deepEqual(Object.keys(win.posts.at(-1).snapshot.workspaces), ['w2'], 'host-a stays seeded');
    mod.reseedNativeLayout();
    mod.publishNativeLayout({ hostID: 'host-b', wsId: 'w0', ui: uiOf('root:/b0'), savedAt: 5 });
    assert.equal(Object.keys(win.posts.at(-1).snapshot.workspaces).length, 2, 'a layoutError reseeds every host');
  } finally { restore(); }
});

test('layout.patch shell: a save that cannot be built from this workspace posts nothing', async () => {
  const { win } = patchWindow({ workspaces: 2 });
  const { mod, restore } = await publishFrom(win, 'invalid');
  try {
    mod.publishNativeLayout({ wsId: 'w1', ui: uiOf('root:/a'), savedAt: 1 });
    const before = win.posts.length;
    assert.equal(mod.publishNativeLayout({ wsId: 'w1', ui: null, savedAt: 2 }), false, 'not a layout');
    assert.equal(mod.publishNativeLayout({ wsId: 'bad id', ui: uiOf('root:/a'), savedAt: 2 }), false, 'not a workspace id');
    assert.equal(win.posts.length, before);
  } finally { restore(); }
});

test('the unified window mirrors each host\'s layout under its own id and never mixes records', async () => {
  const prev = globalThis.window;
  const win = fakeWindow({
    host: 'host-a', webkit: true,
    local: {
      [wsKey('host-a', 'w1')]: JSON.stringify({ ctx: 'root:/one', contexts: {} }),
      [wsKey('host-b', 'w1')]: JSON.stringify({ ctx: 'root:/other', contexts: {} }),
      [lastKey('host-a')]: JSON.stringify('w1'), [lastKey('host-b')]: JSON.stringify('w1'),
      [LAYOUT_OWNER_KEY]: 'host-a',
    },
  });
  globalThis.window = win;
  try {
    const { publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 11}`);
    // The same workspace id under two hosts is two layouts, each published as its own host's.
    assert.equal(publishNativeLayout({ hostID: 'host-b', wsId: 'w1', ui: { ctx: 'root:/other-new', contexts: {} }, savedAt: 9 }), true);
    assert.equal(win.posts[0].hostID, 'host-b');
    assert.equal(win.posts[0].snapshot.hostID, 'host-b');
    assert.deepEqual(Object.keys(win.posts[0].snapshot.workspaces), ['w1']);
    assert.equal(win.posts[0].snapshot.workspaces.w1.ui.ctx, 'root:/other-new', 'host-b\'s own record, not host-a\'s');
    assert.equal(publishNativeLayout({ hostID: 'host-a', wsId: 'w1', ui: { ctx: 'root:/one', contexts: {} }, savedAt: 9 }), true);
    assert.equal(win.posts[1].snapshot.workspaces.w1.ui.ctx, 'root:/one');
    // A host id that is not an identifier is refused outright.
    assert.equal(publishNativeLayout({ hostID: '../x', wsId: 'w1', ui: { ctx: 'root:/x', contexts: {} }, savedAt: 9 }), false);
    assert.equal(win.posts.length, 2);
  } finally { globalThis.window = prev; }
});

test('hydrating restores every host\'s mirror into that host\'s own records only', async () => {
  const prev = globalThis.window;
  const mk = (host, ctx, at) => makeNativeLayout({ hostID: host, lastWs: 'w1', savedAt: at, workspaces: { w1: { savedAt: at, ui: { ctx, contexts: {} } } } });
  const win = fakeWindow({ host: 'host-a', webkit: true, local: {} });
  win.loomNative.hostLayouts = { 'host-a': mk('host-a', 'root:/a', 100), 'host-b': mk('host-b', 'root:/b', 100) };
  globalThis.window = win;
  try {
    const { hydrateNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 21}`);
    const res = hydrateNativeLayout(win);
    assert.equal(res.blocked, undefined);
    assert.equal(JSON.parse(win.localStorage.getItem(wsKey('host-a', 'w1'))).ctx, 'root:/a');
    assert.equal(JSON.parse(win.localStorage.getItem(wsKey('host-b', 'w1'))).ctx, 'root:/b', 'the other host\'s mirror lands under its own id');
    assert.equal(JSON.parse(win.localStorage.getItem(lastKey('host-b'))), 'w1');
  } finally { globalThis.window = prev; }
});

test('first upgrade keeps existing localStorage when the shell has no record yet', async () => {
  const prev = globalThis.window;
  const win = fakeWindow({
    host: 'host-a', layout: null,
    local: {
      [wsKey('host-a', 'w1')]: JSON.stringify({ ctx: 'root:/old', contexts: {}, codeHidden: true }),
      [lastKey('host-a')]: JSON.stringify('w1'),
      'unrelated.key': 'keep',
    },
  });
  globalThis.window = win;
  try {
    const { hydrateNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 3}`);
    assert.deepEqual(hydrateNativeLayout(win), { applied: 0, skipped: 0 });
    assert.equal(JSON.parse(win.localStorage.getItem(wsKey('host-a', 'w1'))).ctx, 'root:/old');
    assert.equal(win.localStorage.getItem(lastKey('host-a')), JSON.stringify('w1'));
    assert.equal(win.localStorage.getItem('unrelated.key'), 'keep');
  } finally { globalThis.window = prev; }
});

test('layout saves are bound to the workspace captured when scheduled; pagehide flushes latest', async () => {
  const data = new Map();
  const localStorage = {
    getItem: (k) => (data.has(k) ? data.get(k) : null),
    setItem: (k, v) => { data.set(k, String(v)); },
    removeItem: (k) => { data.delete(k); },
  };
  const listeners = new Map();
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.localStorage = localStorage;
  globalThis.window = { localStorage, addEventListener: (ev, fn) => listeners.set(ev, fn), loomNative: {} };
  globalThis.document = { addEventListener: (ev, fn) => listeners.set('document:' + ev, fn), hidden: false };
  try {
    setPageHost('self');
    const state = await import(`../../js/state.js?${Date.now() + 4}`);
    state.app.wsId = 'wA';
    state.app.ui = { ctx: 'root:/a', contexts: {}, sizes: { sidebar: 200, code: 0.4 } };
    state.saveUi(); // schedules wA, not yet flushed
    state.app.wsId = 'wB';
    state.app.ui = { ctx: 'root:/b', contexts: {}, sizes: { sidebar: 260, code: 0.5 } };
    state.saveUiNow(); // must flush wA under wA and wB under wB
    assert.equal(JSON.parse(localStorage.getItem(wsKey('self', 'wA'))).ctx, 'root:/a');
    assert.equal(JSON.parse(localStorage.getItem(wsKey('self', 'wB'))).ctx, 'root:/b');
    state.app.ui.ctx = 'root:/b2';
    listeners.get('pagehide')();
    assert.equal(JSON.parse(localStorage.getItem(wsKey('self', 'wB'))).ctx, 'root:/b2');
    assert.equal(JSON.parse(localStorage.getItem(wsKey('self', 'wA'))).ctx, 'root:/a');
  } finally {
    setPageHost('self');
    globalThis.window = prevWin;
    globalThis.document = prevDoc;
    globalThis.localStorage = prevLS;
  }
});

test('reused origin: B never inherits or publishes A layout; A returns from its own stash', async () => {
  const store = makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {}, editorState: 1 }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [lastKey('host-a')]: JSON.stringify('workspace-a'),
    [lastAtKey('host-a')]: '100',
    'loom.settings': JSON.stringify({ token: 'keep-me', termFont: 14 }),
  });
  const layoutA = makeNativeLayout({
    hostID: 'host-a', lastWs: 'workspace-a', savedAt: 100,
    workspaces: { 'workspace-a': { savedAt: 100, ui: { ctx: 'root:/host-a/repo', contexts: {}, editorState: 1 } } },
  });
  const layoutB = makeNativeLayout({
    hostID: 'host-b', lastWs: 'workspace-b', savedAt: 200,
    workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } },
  });
  const prev = globalThis.window;
  try {
    const { hydrateNativeLayout, publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 5}`);
    // Legacy first use on this origin: no owner yet, A's existing layout stays.
    const a1 = fakeWindow({ host: 'host-a', layout: layoutA, store });
    globalThis.window = a1;
    hydrateNativeLayout(a1);
    assert.equal(JSON.parse(store.getItem(wsKey('host-a', 'workspace-a'))).ctx, 'root:/host-a/repo');
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-a');

    // The same origin/localStorage is reused by host B with its own snapshot.
    const b = fakeWindow({ host: 'host-b', layout: layoutB, store, webkit: true });
    globalThis.window = b;
    hydrateNativeLayout(b);
    assert.equal(store.getItem(wsKey('host-a', 'workspace-a')), null, "A's canonical layout is not readable by B");
    assert.equal(JSON.parse(store.getItem(wsKey('host-b', 'workspace-b'))).ctx, 'root:/host-b/repo');
    assert.equal(store.getItem('loom.settings'), JSON.stringify({ token: 'keep-me', termFont: 14 }), 'non-layout keys stay untouched');
    assert.ok(store.getItem(LAYOUT_STASH_PREFIX + 'host-a'), "A's records were stashed under its host id");
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-b');

    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 201 }), true);
    const msg = b.posts.at(-1);
    assert.equal(msg.hostID, 'host-b');
    assert.deepEqual(Object.keys(msg.snapshot.workspaces), ['workspace-b'], 'B publishes only B-owned canonical records');

    // Host A returns to the same origin: B is stashed, A's own records return.
    const a2 = fakeWindow({ host: 'host-a', layout: layoutA, store, webkit: true });
    globalThis.window = a2;
    hydrateNativeLayout(a2);
    assert.equal(store.getItem(wsKey('host-b', 'workspace-b')), null, "B's canonical layout is not readable by A");
    assert.equal(JSON.parse(store.getItem(wsKey('host-a', 'workspace-a'))).ctx, 'root:/host-a/repo');
    assert.equal(store.getItem(lastKey('host-a')), JSON.stringify('workspace-a'));
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-a');
    assert.equal(store.getItem('loom.settings'), JSON.stringify({ token: 'keep-me', termFont: 14 }));
  } finally { globalThis.window = prev; }
});

test('A returns to a reused origin with no shell snapshot: its layout comes back from its own stash under its own host keys', async () => {
  const store = makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [lastKey('host-a')]: JSON.stringify('workspace-a'),
    [lastAtKey('host-a')]: '100',
    [LAYOUT_OWNER_KEY]: 'host-a',
  });
  const layoutB = makeNativeLayout({ hostID: 'host-b', lastWs: 'workspace-b', savedAt: 200, workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } } });
  const prev = globalThis.window;
  try {
    const { hydrateNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 13}`);
    const b = fakeWindow({ host: 'host-b', layout: layoutB, store, webkit: true });
    globalThis.window = b;
    hydrateNativeLayout(b);
    assert.equal(store.getItem(wsKey('host-a', 'workspace-a')), null);
    const a = fakeWindow({ host: 'host-a', layout: null, store, webkit: true });
    globalThis.window = a;
    hydrateNativeLayout(a);
    assert.equal(JSON.parse(store.getItem(wsKey('host-a', 'workspace-a'))).ctx, 'root:/host-a/repo');
    assert.equal(store.getItem(savedAtKey('host-a', 'workspace-a')), '100');
    assert.equal(store.getItem(lastKey('host-a')), JSON.stringify('workspace-a'));
    assert.equal(store.getItem('loom.ws.workspace-a'), null, 'no unscoped key is written');
    assert.equal(store.getItem('loom.lastWs'), null);
  } finally { globalThis.window = prev; }
});

test('a third host\'s records in a reused origin are not archived, cleared or published by the other two', async () => {
  const store = makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [lastKey('host-a')]: JSON.stringify('workspace-a'),
    [LAYOUT_OWNER_KEY]: 'host-a',
    [wsKey('host-c', 'workspace-c')]: JSON.stringify({ ctx: 'root:/host-c/repo', contexts: {} }),
    [savedAtKey('host-c', 'workspace-c')]: '90',
    [lastKey('host-c')]: JSON.stringify('workspace-c'),
  });
  const layoutB = makeNativeLayout({ hostID: 'host-b', lastWs: 'workspace-b', savedAt: 200, workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } } });
  const prev = globalThis.window;
  try {
    const { hydrateNativeLayout, publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 12}`);
    // The owner's own publish never lists host C's workspace.
    const a = fakeWindow({ host: 'host-a', store, webkit: true });
    globalThis.window = a;
    assert.equal(publishNativeLayout({ wsId: 'workspace-a', ui: { ctx: 'root:/host-a/repo', contexts: {} }, savedAt: 101 }), true);
    assert.deepEqual(Object.keys(a.posts.at(-1).snapshot.workspaces), ['workspace-a'], 'only the owner\'s own records are published');
    // B takes the origin over: A is archived without C's records, and C's keys stay put.
    const b = fakeWindow({ host: 'host-b', layout: layoutB, store, webkit: true });
    globalThis.window = b;
    hydrateNativeLayout(b);
    assert.equal(store.getItem(wsKey('host-a', 'workspace-a')), null, 'the previous owner\'s canonical records are gone');
    assert.ok(!String(store.getItem(LAYOUT_STASH_PREFIX + 'host-a')).includes('workspace-c'), 'the archive holds the previous owner\'s records only');
    assert.equal(JSON.parse(store.getItem(wsKey('host-c', 'workspace-c'))).ctx, 'root:/host-c/repo', 'a third host\'s record is not cleared');
    assert.equal(store.getItem(savedAtKey('host-c', 'workspace-c')), '90');
    assert.equal(store.getItem(lastKey('host-c')), JSON.stringify('workspace-c'));
    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 201 }), true);
    assert.deepEqual(Object.keys(b.posts.at(-1).snapshot.workspaces), ['workspace-b'], 'the new owner publishes its own records only');
  } finally { globalThis.window = prev; }
});

test('reused origin: B first use with no snapshot starts without A data', async () => {
  const store = makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [LAYOUT_OWNER_KEY]: 'host-a',
    'unrelated.key': 'keep',
  });
  const prev = globalThis.window;
  const b = fakeWindow({ host: 'host-b', layout: null, store, webkit: true });
  globalThis.window = b;
  try {
    const { hydrateNativeLayout, publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 6}`);
    hydrateNativeLayout(b);
    assert.equal(store.getItem(wsKey('host-a', 'workspace-a')), null);
    assert.equal(store.getItem('unrelated.key'), 'keep');
    publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 10 });
    assert.deepEqual(Object.keys(b.posts.at(-1).snapshot.workspaces), ['workspace-b']);
  } finally { globalThis.window = prev; }
});

test('shell flush sends layoutSave before the ordered layoutFlush barrier', async () => {
  const store = makeStorage({
    [LAYOUT_OWNER_KEY]: 'host-b',
    [wsKey('host-b', 'workspace-b')]: JSON.stringify({ ctx: 'root:/host-b/repo', contexts: {} }),
    [savedAtKey('host-b', 'workspace-b')]: '5',
    [lastKey('host-b')]: JSON.stringify('workspace-b'),
    [lastAtKey('host-b')]: '5',
  });
  const win = fakeWindow({ host: 'host-b', layout: null, store, webkit: true });
  const listeners = new Map();
  win.addEventListener = (ev, fn) => listeners.set(ev, fn);
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.window = win;
  globalThis.localStorage = store;
  globalThis.document = { addEventListener() {}, hidden: false };
  try {
    setPageHost('host-b');
    const state = await import(`../../js/state.js?${Date.now() + 7}`);
    state.app.wsId = 'workspace-b';
    state.app.ui = { ctx: 'root:/host-b/repo', contexts: {}, sizes: { sidebar: 300, code: 0.4 } };
    assert.equal(win.__loomFlushLayout('flush-1'), true);
    const types = win.posts.map((m) => m.type);
    assert.deepEqual(types, ['layoutSave', 'layoutFlush']);
    assert.equal(win.posts[0].hostID, 'host-b');
    assert.deepEqual(Object.keys(win.posts[0].snapshot.workspaces), ['workspace-b']);
    assert.equal(win.posts[1].flushID, 'flush-1');
    assert.equal(win.posts[1].ok, true);
  } finally {
    setPageHost('self');
    globalThis.window = prevWin;
    globalThis.document = prevDoc;
    globalThis.localStorage = prevLS;
  }
});

test('publishing refuses canonical records when the origin owner is another host', async () => {
  const store = makeStorage({
    [LAYOUT_OWNER_KEY]: 'host-a',
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '8',
  });
  const prev = globalThis.window;
  const b = fakeWindow({ host: 'host-b', layout: null, store, webkit: true });
  globalThis.window = b;
  try {
    const { publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 8}`);
    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 9 }), false);
    assert.deepEqual(b.posts, []);
  } finally { globalThis.window = prev; }
});

test('quota failure while archiving keeps the old owner layout and never publishes it', async () => {
  const store = makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [lastKey('host-a')]: JSON.stringify('workspace-a'),
    [lastAtKey('host-a')]: '100',
    [LAYOUT_OWNER_KEY]: 'host-a',
    'loom.settings': JSON.stringify({ token: 'keep', termFont: 14 }),
  });
  store.failSet((key) => key === LAYOUT_STASH_PREFIX + 'host-a');
  const layoutB = makeNativeLayout({
    hostID: 'host-b', lastWs: 'workspace-b', savedAt: 200,
    workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } },
  });
  const prev = globalThis.window;
  const b = fakeWindow({ host: 'host-b', layout: layoutB, store, webkit: true });
  globalThis.window = b;
  try {
    const { hydrateNativeLayout, publishNativeLayout, layoutTransitionState } = await import(`../../js/native-layout.js?${Date.now() + 9}`);
    const failed = hydrateNativeLayout(b);
    assert.equal(failed.blocked, true);
    assert.equal(failed.code, 'archive-failed');
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-a', 'ownership is not relabelled');
    assert.equal(JSON.parse(store.getItem(wsKey('host-a', 'workspace-a'))).ctx, 'root:/host-a/repo', 'original layout is untouched');
    assert.equal(store.getItem(LAYOUT_STASH_PREFIX + 'host-a'), null, 'no half-written archive');
    assert.equal(store.getItem(wsKey('host-b', 'workspace-b')), null);
    assert.equal(store.getItem('loom.settings'), JSON.stringify({ token: 'keep', termFont: 14 }));
    assert.equal(layoutTransitionState().code, 'archive-failed');
    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 201 }), false);
    assert.deepEqual(b.posts, [], 'foreign records are never published under host B');

    // Storage becomes usable: retry completes A→B and A's layout is preserved.
    store.failSet(null);
    const recovered = hydrateNativeLayout(b);
    assert.equal(recovered.blocked, undefined);
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-b');
    assert.equal(store.getItem(wsKey('host-a', 'workspace-a')), null);
    const stashA = parseNativeLayout(JSON.parse(store.getItem(LAYOUT_STASH_PREFIX + 'host-a')), 'host-a');
    assert.equal(stashA.workspaces['workspace-a'].ui.ctx, 'root:/host-a/repo');
    assert.equal(JSON.parse(store.getItem(wsKey('host-b', 'workspace-b'))).ctx, 'root:/host-b/repo');
    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 202 }), true);
    assert.deepEqual(Object.keys(b.posts.at(-1).snapshot.workspaces), ['workspace-b']);
  } finally { globalThis.window = prev; }
});

test('remove or owner-write failure aborts the transition without losing the archive', async () => {
  const base = () => makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [lastKey('host-a')]: JSON.stringify('workspace-a'),
    [lastAtKey('host-a')]: '100',
    [LAYOUT_OWNER_KEY]: 'host-a',
  });
  const layoutB = makeNativeLayout({ hostID: 'host-b', savedAt: 200, workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } } });
  const prev = globalThis.window;
  try {
    const { hydrateNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 10}`);
    // Clearing the old canonical key fails: the archive is complete and the
    // original key remains; ownership stays with A.
    const clearStore = base();
    clearStore.failRemove((key) => key === wsKey('host-a', 'workspace-a'));
    const clearWin = fakeWindow({ host: 'host-b', layout: layoutB, store: clearStore, webkit: true });
    globalThis.window = clearWin;
    const clearFailed = hydrateNativeLayout(clearWin);
    assert.equal(clearFailed.code, 'clear-failed');
    assert.equal(clearStore.getItem(LAYOUT_OWNER_KEY), 'host-a');
    assert.equal(JSON.parse(clearStore.getItem(wsKey('host-a', 'workspace-a'))).ctx, 'root:/host-a/repo');
    assert.ok(clearStore.getItem(LAYOUT_STASH_PREFIX + 'host-a'), 'archive survived');
    clearStore.failRemove(null);
    assert.equal(hydrateNativeLayout(clearWin).blocked, undefined);
    assert.equal(clearStore.getItem(LAYOUT_OWNER_KEY), 'host-b');

    // Writing the owner marker fails after a successful archive+clear. The
    // original canonical data lives in the stash and retry finishes safely.
    const ownerStore = base();
    ownerStore.failSet((key) => key === LAYOUT_OWNER_KEY);
    const ownerWin = fakeWindow({ host: 'host-b', layout: layoutB, store: ownerStore, webkit: true });
    globalThis.window = ownerWin;
    const ownerFailed = hydrateNativeLayout(ownerWin);
    assert.equal(ownerFailed.code, 'owner-failed');
    assert.equal(ownerStore.getItem(LAYOUT_OWNER_KEY), 'host-a');
    assert.equal(ownerStore.getItem(wsKey('host-a', 'workspace-a')), null);
    const beforeRetry = parseNativeLayout(JSON.parse(ownerStore.getItem(LAYOUT_STASH_PREFIX + 'host-a')), 'host-a');
    assert.equal(beforeRetry.workspaces['workspace-a'].ui.ctx, 'root:/host-a/repo');
    ownerStore.failSet(null);
    assert.equal(hydrateNativeLayout(ownerWin).blocked, undefined);
    assert.equal(ownerStore.getItem(LAYOUT_OWNER_KEY), 'host-b');
    assert.equal(JSON.parse(ownerStore.getItem(wsKey('host-b', 'workspace-b'))).ctx, 'root:/host-b/repo');
  } finally { globalThis.window = prev; }
});

test('blocked ownership prevents loadUi/persistUi from consuming or overwriting foreign records, then retry recovers', async () => {
  const store = makeStorage({
    [wsKey('host-a', 'workspace-a')]: JSON.stringify({ ctx: 'root:/host-a/repo', contexts: {} }),
    [savedAtKey('host-a', 'workspace-a')]: '100',
    [lastKey('host-a')]: JSON.stringify('workspace-a'),
    [lastAtKey('host-a')]: '100',
    [LAYOUT_OWNER_KEY]: 'host-a',
    'loom.settings': JSON.stringify({ token: 'keep', termFont: 14 }),
  });
  store.failSet((key) => key === LAYOUT_STASH_PREFIX + 'host-a');
  const layoutB = makeNativeLayout({
    hostID: 'host-b', lastWs: 'workspace-b', savedAt: 200,
    workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } },
  });
  const win = fakeWindow({ host: 'host-b', layout: layoutB, store, webkit: true });
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.window = win;
  globalThis.localStorage = store;
  globalThis.document = { addEventListener() {}, hidden: false };
  try {
    setPageHost('host-b');
    const { bus } = await import('../../js/util.js');
    let ownerEvent = null;
    const off = bus.on('layout-owner-error', (e) => { ownerEvent = e; });
    const state = await import(`../../js/state.js?${Date.now() + 11}`);
    await new Promise((resolve) => setTimeout(resolve, 10));
    assert.equal(ownerEvent?.code, 'archive-failed', 'a recoverable error is surfaced after listeners register');
    assert.equal(typeof ownerEvent?.retry, 'function');
    off();
    assert.equal(state.layoutBlockStatus().code, 'archive-failed');
    assert.deepEqual(state.loadUi('workspace-a'), state.defaultUi(), 'foreign canonical layout is not consumed');
    state.app.wsId = 'workspace-b';
    state.app.ui = { ctx: 'root:/temporary', contexts: {}, sizes: { sidebar: 300, code: 0.4 } };
    assert.equal(state.saveUiNow(), false, 'saves are disabled during the blocked transition');
    assert.equal(store.getItem(wsKey('host-b', 'workspace-b')), null);
    assert.equal(JSON.parse(store.getItem(wsKey('host-a', 'workspace-a'))).ctx, 'root:/host-a/repo');
    assert.equal(state.rememberWorkspace('workspace-b'), false);
    assert.equal(store.getItem(lastKey('host-a')), JSON.stringify('workspace-a'));
    assert.equal(store.getItem('loom.settings'), JSON.stringify({ token: 'keep', termFont: 14 }));

    store.failSet(null);
    const recovered = state.retryLayoutOwnership();
    assert.equal(recovered.blocked, undefined);
    assert.equal(state.layoutBlockStatus(), null);
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-b');
    assert.equal(JSON.parse(store.getItem(wsKey('host-b', 'workspace-b'))).ctx, 'root:/host-b/repo');
    assert.equal(state.loadUi('workspace-b').ctx, 'root:/host-b/repo');
    assert.equal(JSON.parse(store.getItem(wsKey('host-a', 'workspace-a')) || 'null'), null);
  } finally {
    setPageHost('self');
    globalThis.window = prevWin;
    globalThis.document = prevDoc;
    globalThis.localStorage = prevLS;
  }
});

test('write failure while hydrating is blocked, preserves the native copy, and recovers without publishing an empty layout', async () => {
  const store = makeStorage({ 'loom.settings': JSON.stringify({ termFont: 14 }) });
  store.failSet((key) => key === wsKey('host-b', 'workspace-b'));
  const layoutB = makeNativeLayout({
    hostID: 'host-b', lastWs: 'workspace-b', savedAt: 200,
    workspaces: { 'workspace-b': { savedAt: 200, ui: { ctx: 'root:/host-b/repo', contexts: {} } } },
  });
  const prev = globalThis.window;
  const b = fakeWindow({ host: 'host-b', layout: layoutB, store, webkit: true });
  globalThis.window = b;
  try {
    const { hydrateNativeLayout, publishNativeLayout } = await import(`../../js/native-layout.js?${Date.now() + 12}`);
    const failed = hydrateNativeLayout(b);
    assert.equal(failed.code, 'write-failed');
    assert.equal(failed.blocked, true);
    assert.equal(store.getItem(wsKey('host-b', 'workspace-b')), null, 'no partial canonical record');
    assert.equal(store.getItem(LAYOUT_OWNER_KEY), 'host-b');
    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/empty', contexts: {} }, savedAt: 201 }), false);
    assert.deepEqual(b.posts, []);
    store.failSet(null);
    const recovered = hydrateNativeLayout(b);
    assert.equal(recovered.blocked, undefined);
    assert.equal(JSON.parse(store.getItem(wsKey('host-b', 'workspace-b'))).ctx, 'root:/host-b/repo');
    assert.equal(publishNativeLayout({ wsId: 'workspace-b', ui: { ctx: 'root:/host-b/repo', contexts: {} }, savedAt: 202 }), true);
    assert.deepEqual(Object.keys(b.posts.at(-1).snapshot.workspaces), ['workspace-b']);
  } finally { globalThis.window = prev; }
});

test('saveSettings reports a refused localStorage write', async () => {
  const data = new Map();
  const listeners = new Map();
  const localStorage = {
    getItem: (k) => (data.has(k) ? data.get(k) : null),
    setItem: () => { throw new Error('quota exceeded'); },
    removeItem: (k) => data.delete(k),
  };
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.localStorage = localStorage;
  globalThis.window = { localStorage, addEventListener: (ev, fn) => listeners.set(ev, fn), loomNative: {} };
  globalThis.document = { addEventListener: (ev, fn) => listeners.set('document:' + ev, fn), hidden: false };
  try {
    const { bus } = await import('../../js/util.js');
    const state = await import(`../../js/state.js?${Date.now() + 13}`);
    const got = [];
    const off = bus.on('settings-save-error', (p) => got.push(p));
    state.saveSettings();
    off();
    assert.equal(got.length, 1);
    assert.match(got[0].message, /浏览器拒绝保存设置（存储空间不足或被禁用）/);
  } finally {
    globalThis.window = prevWin;
    globalThis.document = prevDoc;
    globalThis.localStorage = prevLS;
  }
});

test('ST-19: sidebar sash clamps to 200–480 and collapses below 150', async () => {
  const { sidebarDrag, SIDEBAR_WIDTH } = await import('../../js/layout-model.js');
  assert.deepEqual(SIDEBAR_WIDTH, { min: 200, max: 480, reset: 280, collapseBelow: 150 });
  for (const [x, want] of [[320.4, { collapse: false, width: 320 }], [170, { collapse: false, width: 200 }], [150, { collapse: false, width: 200 }],
    [149, { collapse: true }], [-5, { collapse: true }], [NaN, { collapse: true }], [900, { collapse: false, width: 480 }]]) assert.deepEqual(sidebarDrag(x), want, String(x));
});
