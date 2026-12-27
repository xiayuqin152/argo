// D68 page state: old sample → upgrade → read back the same; port/origin
// changes keep user state through the Mac shell; unreadable stored state is
// kept read-only instead of being replaced by defaults.
// node --test web/dev/test/state-upgrade.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import {
  LAYOUT_VERSION, UI_VERSION, makeNativeLayout, nativeLayoutVersion, parseNativeLayout, upgradeUi, upgradeVersioned,
} from '../../js/layout-model.js';
import {
  MIRRORED_KEYS, MIRRORED_PREFIXES, PAGE_STATE_CAP, PAGE_STATE_META, mirroredKey, parseInjected, planHydrate, readMeta,
} from '../../js/page-state.js';

const fixture = (name) => JSON.parse(readFileSync(new URL(`../../../mac/Tests/LoomKitTests/Fixtures/a2-state/${name}`, import.meta.url), 'utf8'));
const A2 = fixture('page.json');
const LEGACY = fixture('ui-legacy.json');
const HOST = A2.hostID;
const CAPS = ['layout.patch', 'agent.notify', PAGE_STATE_CAP];
const BOOT = fileURLToPath(new URL('./support/state-boot.mjs', import.meta.url));

function boot(input) {
  return JSON.parse(execFileSync(process.execPath, [BOOT], { input: JSON.stringify(input), encoding: 'utf8' }));
}
// The shell side of `pageStateSave`, as HostPageStateStore applies it: the
// newer timestamp wins per key; value null is a removal (kept as a tombstone).
function shellFold(posts, base = {}) {
  const keys = { ...base };
  for (const p of posts) {
    if (p.type !== 'pageStateSave' || p.hostID !== HOST) continue;
    if (keys[p.key] && keys[p.key].at > p.at) continue;
    keys[p.key] = { at: p.at, value: p.value };
  }
  return { status: 'ok', keys };
}
const userKeys = (ls) => Object.fromEntries(Object.entries(ls).filter(([k]) => mirroredKey(k)));
const a2UserKeys = userKeys(A2.localStorage);
const perHost = ['loom.sidebar.projects.collapsed', 'loom.sidebar.workspaces.collapsed', 'loom.ctxMru', 'loom.agent.recent', 'loom.race.recent', 'loom.fork.recent', 'loom.review.last', 'loom.review.cli', 'loom.automation.notices', 'loom.scheduled.notices', 'loom.selfNotes'];
function scopedKey(key, host = 'self') {
  if (perHost.includes(key) || ['loom.lastWs', 'loom.layout.lastWs.savedAt'].includes(key)) return key + '.' + host;
  for (const prefix of ['loom.ws.', 'loom.layout.savedAt.', 'loom.closed.', 'loom.restore.']) {
    if (key.startsWith(prefix) && /^[A-Za-z0-9_-]+$/.test(key.slice(prefix.length))) return prefix + host + '.' + key.slice(prefix.length);
  }
  return key;
}
const scopedState = (state, host) => Object.fromEntries(Object.entries(state).map(([k, v]) => [scopedKey(k, host), v]));
const a2ScopedUserKeys = scopedState(a2UserKeys, HOST);

// ---------- workspace UI record: numbered steps ----------

function expectedLayout({ codeHidden, codeFocused, codeFocusRestore, editorTabs, sizes, ...rest }) {
  return { ...rest, sizes: { sidebar: sizes.sidebar } };
}

test('legacy layouts keep their terminal panes and lose obsolete editor fields', () => {
  for (const ws of ['ws-v0-closed', 'ws-v0-open', 'ws-v1-open', 'ws-v1-closed']) {
    const previous = JSON.parse(LEGACY.records['loom.ws.' + ws]);
    const ui = upgradeUi(previous).value;
    assert.equal(ui.editorState, UI_VERSION);
    assert.equal('editorTabs' in ui || 'codeHidden' in ui, false);
    for (const [key, { editor, ...rest }] of Object.entries(previous.contexts)) {
      assert.deepEqual(ui.contexts[key], rest);
    }
  }
});

test('leaving the retired focus mode restores the original sidebar choice', () => {
  for (const sidebarHidden of [false, true]) {
    const saved = { editorState: 2, sidebarHidden: true, codeFocused: true, codeFocusRestore: { sidebarHidden } };
    assert.deepEqual(upgradeUi(saved).value, { editorState: UI_VERSION, sidebarHidden });
  }
});

test('A2 records upgrade without losing live tabs or changing the original record', () => {
  for (const ws of ['ws-alpha', 'ws-beta']) {
    const a2 = JSON.parse(A2.localStorage['loom.ws.' + ws]);
    const up = upgradeUi(a2).value;
    assert.deepEqual(up, { ...expectedLayout(a2), editorState: UI_VERSION }, ws);
    assert.equal(a2.editorState, 1);
  }
});

test('future and malformed layouts are never replaced with defaults', () => {
  assert.deepEqual(upgradeUi({ editorState: UI_VERSION + 1, ctx: 'x' }), { newer: true });
  assert.equal(upgradeUi('nope'), null);
  assert.equal(upgradeUi({ editorState: -1 }), null);
});

test('page boot: legacy and A2 records load and are written back without the IDE', () => {
  const ls = { ...LEGACY.records, ...A2.localStorage };
  const out = boot({ pageHost: HOST, localStorage: ls, actions: [
    { do: 'loadUi', ws: 'ws-v1-open' }, { do: 'loadUi', ws: 'ws-alpha' }, { do: 'loadAndSave', ws: 'ws-v0-closed' },
  ] });
  const v0 = JSON.parse(out.localStorage[scopedKey('loom.ws.ws-v0-closed', HOST)]);
  assert.equal(v0.editorState, UI_VERSION, 'the next save writes the upgraded record');
  assert.equal('editorTabs' in v0, false);
  const [v1, alpha] = out.results;
  assert.equal(v1.editorState, UI_VERSION);
  assert.equal('editorTabs' in v1, false);
  const a2 = JSON.parse(A2.localStorage['loom.ws.ws-alpha']);
  for (const k of ['ctx', 'contexts', 'sizes', 'collapsed', 'selected', 'follow', 'sidebarHidden']) {
    assert.deepEqual(alpha[k], expectedLayout(a2)[k], k);
  }
  assert.deepEqual(out.events, []);
});

test('a UI record written by a newer Argo is not read and not overwritten', () => {
  const newer = JSON.stringify({ ctx: 'root:/future', contexts: {}, editorState: UI_VERSION + 1, futureField: 1 });
  const out = boot({ localStorage: { 'loom.ws.ws-n': newer }, actions: [
    { do: 'loadUi', ws: 'ws-n' },
    { do: 'saveUi', ws: 'ws-n', ui: { ctx: 'root:/now', contexts: {}, editorState: UI_VERSION } },
    { do: 'unreadable' },
  ] });
  assert.equal(out.results[0].ctx, null, 'defaults for this page');
  assert.equal(out.results[1], false);
  assert.equal(out.localStorage[scopedKey('loom.ws.ws-n', 'self')], newer, 'the newer record is byte-for-byte unchanged');
  assert.deepEqual(out.results[2], { [scopedKey('loom.ws.ws-n')]: 'newer' });
  assert.match(out.events.find((e) => e.type === 'layout-save-error').message, /无法读取，原记录保持不变/);
});

// ---------- native layout snapshot ----------

test('native snapshot: current version reads, a newer one is not read, older ones go through LAYOUT_STEPS', () => {
  const snap = makeNativeLayout({ hostID: 'h1', lastWs: 'w1', savedAt: 5, workspaces: { w1: { savedAt: 5, ui: { ctx: 'root:/a' } } } });
  assert.equal(nativeLayoutVersion(snap), 'current');
  assert.equal(nativeLayoutVersion({ ...snap, version: LAYOUT_VERSION + 1 }), 'newer');
  assert.equal(parseNativeLayout({ ...snap, version: LAYOUT_VERSION + 1 }, 'h1'), null);
  assert.equal(nativeLayoutVersion({ ...snap, version: 0 }), 'older');
  assert.equal(parseNativeLayout({ ...snap, version: 0 }, 'h1'), null, 'no step from 0 exists: not guessed');
  assert.deepEqual(upgradeVersioned({ a: 1 }, 0, 2, { 0: (v) => ({ ...v, b: 1 }), 1: (v) => ({ ...v, c: 1 }) }), { value: { a: 1, b: 1, c: 1 } });
});

test('native snapshot: one unusable workspace record is skipped, the others are kept', () => {
  const snap = makeNativeLayout({ hostID: 'h1', lastWs: 'w1', savedAt: 5, workspaces: {
    w1: { savedAt: 5, ui: { ctx: 'root:/a' } }, w2: { savedAt: 6, ui: { ctx: 'root:/b' } },
  } });
  snap.workspaces.w2 = { savedAt: 'x', ui: { ctx: 'root:/b' } };
  snap.workspaces['bad id'] = { savedAt: 1, ui: {} };
  snap.workspaces.w3 = { savedAt: 7, ui: 'nope' };
  assert.deepEqual(Object.keys(parseNativeLayout(snap, 'h1').workspaces), ['w1']);
});

test('A2 shell snapshot (folded layoutSave messages) reads back the same workspaces', () => {
  let folded = null;
  for (const { snapshot } of A2.layoutSaves) folded = { ...snapshot, workspaces: { ...(folded?.workspaces || {}), ...snapshot.workspaces } };
  const parsed = parseNativeLayout(folded, HOST);
  assert.deepEqual(Object.keys(parsed.workspaces).sort(), ['ws-alpha', 'ws-beta']);
  const alpha = JSON.parse(A2.localStorage['loom.ws.ws-alpha']);
  assert.equal('editorTabs' in parsed.workspaces['ws-alpha'].ui, false);
  assert.deepEqual(parsed.workspaces['ws-alpha'].ui.contexts, alpha.contexts);
});

test('A2 singular bootstrap restores both layouts and preserves them in the first shell seed', () => {
  const snap = fixture('shell-layout.json');
  const shell = { hostID: HOST, caps: CAPS, hostLayout: snap };
  const out = boot({ localStorage: {}, shell, actions: [] });
  for (const ws of ['ws-alpha', 'ws-beta']) {
    const restored = JSON.parse(out.localStorage[scopedKey('loom.ws.' + ws, HOST)]);
    assert.deepEqual(restored, expectedLayout(snap.workspaces[ws].ui), 'bootstrap preserves the stored UI version until loadUi upgrades it');
    assert.equal(out.localStorage['loom.ws.' + ws], undefined, 'legacy shell data uses current host-scoped storage');
  }
  const saved = boot({ localStorage: out.localStorage, shell, actions: [{ do: 'loadAndSave', ws: 'ws-alpha' }] });
  const seed = saved.posts.find((p) => p.type === 'layoutSave');
  assert.equal(seed.hostID, HOST);
  assert.equal(seed.merge, true);
  assert.deepEqual(Object.keys(seed.snapshot.workspaces).sort(), ['ws-alpha', 'ws-beta']);
  assert.deepEqual(seed.snapshot.workspaces['ws-beta'].ui, expectedLayout(snap.workspaces['ws-beta'].ui));
  assert.equal(seed.snapshot.workspaces['ws-alpha'].ui.editorState, UI_VERSION);
  assert.equal('editorTabs' in seed.snapshot.workspaces['ws-alpha'].ui, false);
  assert.deepEqual(seed.snapshot.workspaces['ws-alpha'].ui.contexts, snap.workspaces['ws-alpha'].ui.contexts);
});

test('explicit plural bootstrap takes precedence even when empty or malformed', async (t) => {
  const legacy = fixture('shell-layout.json');
  for (const hostLayouts of [{}, null, [], false, '', { [HOST]: null }, { [HOST]: { ...legacy, hostID: 'other-host' } }]) {
    await t.test(JSON.stringify(hostLayouts), () => {
      const out = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, hostLayout: legacy, hostLayouts }, actions: [] });
      assert.equal(out.localStorage[scopedKey('loom.ws.ws-alpha', HOST)], undefined);
      assert.equal(out.localStorage[scopedKey('loom.ws.ws-beta', HOST)], undefined);
    });
  }
  const current = makeNativeLayout({ hostID: HOST, lastWs: 'current', savedAt: 10,
    workspaces: { current: { savedAt: 10, ui: { ctx: 'root:/current', contexts: {} } } } });
  const out = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS,
    hostLayout: { ...legacy, version: LAYOUT_VERSION + 1 }, hostLayouts: { [HOST]: current },
  }, actions: [{ do: 'nativeReadOnly' }] });
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.current', HOST)]).ctx, 'root:/current');
  assert.equal(out.localStorage[scopedKey('loom.ws.ws-alpha', HOST)], undefined);
  assert.deepEqual(out.results, [false], 'ignored singular data cannot mark the explicit current snapshot read-only');
});

test('singular bootstrap retains host identity, version and snapshot validation', async (t) => {
  const snap = fixture('shell-layout.json');
  for (const hostLayout of [
    { ...snap, hostID: 'other-host' }, { ...snap, hostID: null },
    { ...snap, version: 0 }, { ...snap, savedAt: 'invalid' }, { ...snap, workspaces: [] },
  ]) {
    await t.test(JSON.stringify({ host: hostLayout.hostID, version: hostLayout.version, at: hostLayout.savedAt, ws: Array.isArray(hostLayout.workspaces) }), () => {
      const out = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, hostLayout }, actions: [] });
      assert.equal(out.localStorage[scopedKey('loom.ws.ws-alpha', HOST)], undefined);
      assert.equal(out.localStorage[scopedKey('loom.ws.ws-alpha', 'other-host')], undefined);
      assert.equal(out.localStorage[scopedKey('loom.lastWs', HOST)], undefined);
    });
  }
});

test('singular bootstrap newer and unreadable copies are never read or replaced', async (t) => {
  const snap = fixture('shell-layout.json');
  for (const protection of [
    { hostLayoutStatus: 'newer', hostLayout: snap },
    { hostLayoutStatus: 'unreadable', hostLayout: snap },
    { hostLayout: { ...snap, version: LAYOUT_VERSION + 1 } },
  ]) {
    await t.test(protection.hostLayoutStatus || 'newer snapshot version', () => {
      const out = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, ...protection }, actions: [
        { do: 'nativeReadOnly' }, { do: 'saveUi', ws: 'new', ui: { ctx: 'root:/local', contexts: {} } },
      ] });
      assert.equal(out.results[0], true);
      assert.equal(out.localStorage[scopedKey('loom.ws.ws-alpha', HOST)], undefined);
      assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.new', HOST)]).ctx, 'root:/local');
      assert.equal(out.posts.filter((p) => p.type === 'layoutSave').length, 0);
    });
  }
});

test('singular bootstrap archives the previous owner before import and blocks on archive failure', () => {
  const snap = fixture('shell-layout.json'), owner = 'other-host';
  const otherKey = scopedKey('loom.ws.ws-alpha', owner);
  const localStorage = { 'loom.layout.owner': owner, [otherKey]: JSON.stringify({ ctx: 'root:/other', contexts: {} }) };
  const shell = { hostID: HOST, caps: CAPS, hostLayout: snap };
  const failed = boot({ localStorage, shell, failSet: ['loom.layout.stash.' + owner], actions: [] });
  for (const [key, value] of Object.entries(localStorage)) assert.equal(failed.localStorage[key], value, 'archive failure preserves the original owner and record');
  assert.equal(failed.localStorage[scopedKey('loom.ws.ws-alpha', HOST)], undefined, 'blocked transition does not import into the new owner');
  assert.equal(failed.posts.length, 0);
  const out = boot({ localStorage, shell, actions: [] });
  assert.equal(out.localStorage['loom.layout.owner'], HOST);
  assert.equal(out.localStorage[otherKey], undefined);
  assert.equal(JSON.parse(out.localStorage['loom.layout.stash.' + owner]).workspaces['ws-alpha'].ui.ctx, 'root:/other');
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.ws-alpha', HOST)]).ctx, snap.workspaces['ws-alpha'].ui.ctx);
});

test('a newer shell layout copy is neither applied nor replaced by this page', () => {
  const snap = { ...makeNativeLayout({ hostID: HOST, lastWs: 'ws-x', savedAt: 9e12, workspaces: { 'ws-x': { savedAt: 9e12, ui: { ctx: 'root:/x' } } } }), version: LAYOUT_VERSION + 1 };
  const out = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, hostLayout: snap, hostLayoutStatus: 'newer' }, actions: [
    { do: 'nativeReadOnly' },
    { do: 'saveUi', ws: 'ws-y', ui: { ctx: 'root:/y', contexts: {}, editorState: UI_VERSION } },
  ] });
  assert.equal(out.results[0], true);
  assert.equal(out.localStorage[scopedKey('loom.ws.ws-x', HOST)], undefined);
  assert.ok(out.localStorage[scopedKey('loom.ws.ws-y', HOST)], 'the page still saves locally');
  assert.equal(out.posts.filter((p) => p.type === 'layoutSave').length, 0, 'no save that would replace the newer copy');
});

// ---------- page user state through the shell (port change) ----------

test('mirrored keys: the same list as the Mac store, and every user key A2 wrote is mirrored', () => {
  const swift = readFileSync(new URL('../../../mac/Sources/LoomKit/HostPageStateStore.swift', import.meta.url), 'utf8');
  const list = (name) => [...swift.match(new RegExp(`static let ${name}: \\[String\\] = \\[([^\\]]*)\\]`))[1].matchAll(/"([^"]+)"/g)].map((m) => m[1]);
  assert.deepEqual(list('exact'), [...MIRRORED_KEYS]);
  assert.deepEqual(list('prefixes'), [...MIRRORED_PREFIXES]);
  const layoutOwned = (k) => k.startsWith('loom.ws.') || k.startsWith('loom.layout.') || k === 'loom.lastWs';
  for (const k of Object.keys(A2.localStorage)) assert.equal(mirroredKey(k) || layoutOwned(k), true, k);
  assert.equal(mirroredKey('loom.agent.profiles.h1'), false, 'caches are not mirrored');
  assert.equal(mirroredKey('loom.closed.bad/id'), false);
});

test('A2 origin → upgrade → port change: the new origin starts with the same user state', () => {
  // 1. First boot after the upgrade, same origin as A2, the shell has no record yet.
  const first = boot({ localStorage: A2.localStorage, shell: { hostID: HOST, caps: CAPS, pageState: { status: 'absent' } }, actions: [{ do: 'settings' }] });
  const seeded = first.posts.filter((p) => p.type === 'pageStateSave');
  assert.deepEqual(seeded.map((p) => p.key).sort(), Object.keys(a2ScopedUserKeys).sort(), 'every A2 user key reaches the shell');
  for (const p of seeded) assert.equal(p.value, a2ScopedUserKeys[p.key], p.key);
  const before = first.results[0];
  assert.equal(before.termFont, 16);
  assert.equal(before.notifyNeedsYou, false, 'A2 single notify switch migrated');

  // 2. The tunnel port changed: a fresh origin, the shell injects its copy.
  const shell = shellFold(seeded);
  const second = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, pageState: shell }, actions: [
    { do: 'settings' }, { do: 'storeGet', key: 'loom.sidebar.projects.collapsed' }, { do: 'storeGet', key: 'loom.closed.ws-alpha' },
  ] });
  assert.deepEqual(userKeys(second.localStorage), a2ScopedUserKeys, 'every user key reads back byte-for-byte');
  assert.deepEqual(second.results[0], before, 'settings (font, line height, switches) as before the port change');
  assert.deepEqual(second.results[1], ['proj-beta']);
  assert.equal(second.results[2].length, 2);
  assert.equal(second.posts.filter((p) => p.type === 'pageStateSave').length, 0, 'nothing new to seed');
});

test('a mixed shell snapshot keeps the newest legacy or host-scoped value regardless of key order', () => {
  const key = scopedKey('loom.fork.recent', HOST);
  for (const entries of [
    [[key, { at: 20, value: '["new"]' }], ['loom.fork.recent', { at: 10, value: '["old"]' }]],
    [['loom.fork.recent', { at: 20, value: '["new"]' }], [key, { at: 10, value: '["old"]' }]],
  ]) {
    const out = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, pageState: { status: 'ok', keys: Object.fromEntries(entries) } },
      actions: [{ do: 'storeGet', key }] });
    assert.deepEqual(out.results[0], ['new']);
    assert.equal(out.localStorage[key], '["new"]');
  }
});

// BG41-01: 「我先走了」 is kept per host (`loom.leave.active:<host>`, the same
// for its choices); the shell mirrors those keys, so the same host on a new
// tunnel port is still away.
test('a departure follows its host to a new tunnel port', () => {
  const key = `loom.leave.active:${HOST}`, prefs = `loom.leave.prefs:${HOST}`;
  const at = Date.now() - 3600_000;
  const first = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, pageState: { status: 'absent' } }, actions: [
    { do: 'storeSet', key, value: { at, notify: true } }, { do: 'storeSet', key: prefs, value: { notify: true, awake: false, note: false, text: '早' } },
  ] });
  const saved = first.posts.filter((p) => p.type === 'pageStateSave').map((p) => p.key).sort();
  assert.deepEqual(saved, [key, prefs].sort(), 'both keys reach the shell');
  const second = boot({ localStorage: {}, shell: { hostID: HOST, caps: CAPS, pageState: shellFold(first.posts) }, actions: [
    { do: 'storeGet', key }, { do: 'storeGet', key: prefs },
  ] });
  assert.deepEqual(second.results[0], { at, notify: true });
  assert.equal(second.results[1].text, '早');
});

test('later edits travel with timestamps: newer wins per key, a removal stays removed', () => {
  const t0 = Date.now();
  const a = boot({ localStorage: A2.localStorage, shell: { hostID: HOST, caps: CAPS, pageState: { status: 'absent' } }, actions: [
    { do: 'saveSettings', patch: { termFont: 18 } }, { do: 'storeRemove', key: 'loom.restore.ws-alpha' },
  ] });
  const shell = shellFold(a.posts);
  assert.equal(shell.keys[scopedKey('loom.restore.ws-alpha', HOST)].value, null);
  assert.ok(shell.keys['loom.settings'].at >= t0);
  // The old origin (A2 data, no meta: first boot there) comes back later.
  const b = boot({ localStorage: A2.localStorage, shell: { hostID: HOST, caps: CAPS, pageState: shell }, actions: [{ do: 'settings' }] });
  assert.equal(b.results[0].termFont, 18, 'the shell copy is newer than the untimed A2 value');
  assert.equal(b.localStorage[scopedKey('loom.restore.ws-alpha', HOST)], undefined, 'the dismissed restore offer does not come back');
  assert.equal(b.posts.filter((p) => p.type === 'pageStateSave' && p.key === 'loom.settings').length, 0);
  // A local edit after that is newer than the shell copy and is not undone on the next boot.
  const c = boot({ localStorage: b.localStorage, shell: { hostID: HOST, caps: CAPS, pageState: shell }, actions: [{ do: 'saveSettings', patch: { termFont: 20 } }] });
  const shell2 = shellFold(c.posts, shell.keys);
  const d = boot({ localStorage: c.localStorage, shell: { hostID: HOST, caps: CAPS, pageState: shell }, actions: [{ do: 'settings' }] });
  assert.equal(d.results[0].termFont, 20, 'a stale injected copy never undoes a newer local edit');
  assert.equal(JSON.parse(shell2.keys['loom.settings'].value).termFont, 20);
});

// BG11-01: the origin (tunnel port) another host used before.
const HOST_A = 'aaaaaaaa-0000-4000-8000-000000000001';
const A_VALUES = { 'loom.fork.recent': '["Claude"]', 'loom.review.last': '{"mode":"range","base":"a","head":"b"}', 'loom.settings': '{"termFont":19}' };
const sentKeys = (...runs) => runs.flatMap((r) => r.posts).filter((p) => p.type === 'pageStateSave').map((p) => p.key);

test('reused origin: host A\'s values are not shown to host B, not seeded on a reload, and come back to A', () => {
  const meta = JSON.stringify({ v: 1, host: HOST_A, at: { 'loom.fork.recent': 5, 'loom.review.last': 5, 'loom.settings': 5 } });
  const shellB = { status: 'ok', keys: { 'loom.settings': { at: 1, value: '{"termFont":13}' } } };
  const read = [{ do: 'settings' }, { do: 'storeGet', key: 'loom.fork.recent' }, { do: 'storeGet', key: 'loom.review.last' }];
  const b1 = boot({ localStorage: { ...A_VALUES, [PAGE_STATE_META]: meta }, shell: { hostID: HOST, caps: CAPS, pageState: shellB }, actions: read });
  assert.equal(b1.results[0].termFont, 13, 'B\'s own copy');
  assert.equal(b1.results[1], null, 'B does not list A\'s recent forks');
  assert.equal(b1.results[2], null, 'B does not reuse A\'s review choice');
  const b2 = boot({ localStorage: b1.localStorage, shell: { hostID: HOST, caps: CAPS, pageState: shellFold(b1.posts, shellB.keys) }, actions: read });
  assert.equal(b2.results[1], null);
  assert.deepEqual(sentKeys(b1, b2), [], 'nothing of A reaches B\'s Mac copy, on the first load or after a reload');
  // A gets the port back, its Mac copy lacks these keys: they come back from this origin.
  const a = boot({ localStorage: b2.localStorage, shell: { hostID: HOST_A, caps: CAPS, pageState: { status: 'absent' } }, actions: read });
  assert.equal(a.results[0].termFont, 19);
  assert.deepEqual(a.results[1], ['Claude']);
  assert.ok(!a.posts.some((p) => p.type === 'pageStateSave' && p.hostID === HOST_A && p.key === 'loom.settings' && JSON.parse(p.value).termFont === 13), 'B\'s value is not seeded under A');
});

test('reused origin before any page-state meta (A2 era): the layout owner marks A\'s values, B seeds none of them', () => {
  const out = boot({ localStorage: { ...A_VALUES, 'loom.layout.owner': HOST_A }, shell: { hostID: HOST, caps: CAPS, pageState: { status: 'absent' } },
    actions: [{ do: 'storeGet', key: 'loom.fork.recent' }] });
  assert.equal(out.results[0], null);
  assert.deepEqual(sentKeys(out), []);
  const same = boot({ localStorage: { ...A_VALUES, 'loom.layout.owner': HOST }, shell: { hostID: HOST, caps: CAPS, pageState: { status: 'absent' } }, actions: [] });
  assert.deepEqual(sentKeys(same).sort(), Object.keys(scopedState(A_VALUES, HOST)).sort(), 'the same host\'s first boot after the upgrade still seeds');
});

test('outside the shell, with an old shell, or with a newer shell copy, nothing is read from or sent to it', () => {
  const shell = { status: 'ok', keys: { 'loom.settings': { at: 9e12, value: JSON.stringify({ termFont: 30 }) } } };
  for (const s of [null, { hostID: HOST, caps: ['layout.patch'], pageState: shell }, { hostID: HOST, caps: CAPS, pageState: { status: 'newer' } }]) {
    const out = boot({ localStorage: A2.localStorage, shell: s, actions: [{ do: 'settings' }, { do: 'saveSettings', patch: { termFont: 17 } }, { do: 'pageStateStatus' }] });
    assert.equal(out.results[0].termFont, 16, JSON.stringify(s?.caps));
    assert.equal(out.posts.filter((p) => p.type === 'pageStateSave').length, 0);
    assert.equal(JSON.parse(out.localStorage['loom.settings']).termFont, 17, 'local saves work as before');
  }
});

test('page-state model: injected entries are checked one by one', () => {
  const inj = parseInjected({ status: 'ok', keys: {
    'loom.settings': { at: 3, value: '{"termFont":15}' },
    'loom.ctxMru': { at: 'x', value: '[]' },
    'loom.fork.recent': { at: 2, value: '{bad' },
    'loom.token': { at: 2, value: '"x"' },
    'loom.restore.w1': { at: 4, value: null },
  } });
  assert.deepEqual(Object.keys(inj.keys).sort(), ['loom.restore.w1', 'loom.settings']);
  assert.deepEqual(parseInjected(null), { status: 'unavailable', keys: {} });
  const plan = planHydrate({ injected: inj, local: { 'loom.settings': '{bad', 'loom.restore.w1': null }, meta: readMeta(null, 'h'), now: 10 });
  assert.deepEqual(plan.writes, [], 'an unparseable local value is never replaced; a tombstone for a missing key is nothing to do');
});

// ---------- unreadable local values stay read-only ----------

test('unreadable settings: defaults for this page, original text kept, saving is refused with a notice; backup unlocks', () => {
  const broken = '{"termFont":16,';
  const out = boot({ localStorage: { 'loom.settings': broken }, actions: [
    { do: 'settings' }, { do: 'saveSettings', patch: { termFont: 19 } }, { do: 'unreadable' },
    { do: 'backup', key: 'loom.settings' }, { do: 'saveSettings', patch: { termFont: 19 } },
  ] });
  assert.equal(out.results[0].termFont, 14);
  assert.deepEqual(out.results[2], { 'loom.settings': 'parse' });
  assert.equal(out.localStorage['loom.unreadable.loom.settings'], broken, 'backup holds the original bytes');
  assert.equal(JSON.parse(out.localStorage['loom.settings']).termFont, 19, 'after the backup the key is writable again');
  const err = out.events.find((e) => e.type === 'settings-save-error');
  assert.match(err.message, /无法读取，原值保持不变/);
  assert.equal(out.events.filter((e) => e.type === 'store-unreadable').length, 1);

  const kept = boot({ localStorage: { 'loom.settings': broken }, actions: [{ do: 'saveSettings', patch: { termFont: 19 } }] });
  assert.equal(kept.localStorage['loom.settings'], broken, 'without the backup the original is never overwritten');
});

test('unreadable or wrongly shaped keys: every store user keeps the original', () => {
  const ls = { 'loom.settings': '[1,2]', 'loom.closed.ws-alpha': '{oops', 'loom.ws.ws-z': '"string"' };
  const out = boot({ localStorage: ls, actions: [
    { do: 'storeGet', key: 'loom.closed.ws-alpha', dflt: [] }, { do: 'storeSet', key: 'loom.closed.ws-alpha', value: [] },
    { do: 'loadUi', ws: 'ws-z' }, { do: 'saveUi', ws: 'ws-z', ui: { ctx: 'root:/z', contexts: {} } },
    { do: 'saveSettings', patch: {} }, { do: 'unreadable' },
  ] });
  assert.deepEqual(out.results[0], []);
  assert.equal(out.results[1], false);
  assert.equal(out.results[3], false);
  for (const [k, v] of Object.entries(ls)) assert.equal(out.localStorage[scopedKey(k)], v, k);
  assert.deepEqual(out.results[5], { 'loom.settings': 'shape', [scopedKey('loom.closed.ws-alpha')]: 'parse', [scopedKey('loom.ws.ws-z')]: 'shape' });
});

test('an unreadable local key is not replaced by the shell copy either', () => {
  const shell = { status: 'ok', keys: { 'loom.settings': { at: 9e12, value: JSON.stringify({ termFont: 30 }) } } };
  const out = boot({ localStorage: { 'loom.settings': '{bad' }, shell: { hostID: HOST, caps: CAPS, pageState: shell }, actions: [{ do: 'settings' }] });
  assert.equal(out.localStorage['loom.settings'], '{bad');
  assert.equal(out.results[0].termFont, 14);
});

test('a local UI record a newer Argo wrote is not replaced by the shell layout copy', () => {
  const newer = JSON.stringify({ ctx: 'root:/future', contexts: {}, editorState: UI_VERSION + 1 });
  const snap = makeNativeLayout({ hostID: HOST, lastWs: 'ws-n', savedAt: 9e12, workspaces: { 'ws-n': { savedAt: 9e12, ui: { ctx: 'root:/copy', contexts: {} } } } });
  const out = boot({ localStorage: { 'loom.ws.ws-n': newer, 'loom.layout.owner': HOST }, shell: { hostID: HOST, caps: CAPS, hostLayout: snap }, actions: [] });
  assert.equal(out.localStorage[scopedKey('loom.ws.ws-n', HOST)], newer);
});


test('native mirror protection and flush failures follow the target host', () => {
  const a = 'host-a', b = 'host-b', c = 'host-c';
  const out = boot({ localStorage: {}, shell: { hostID: a, caps: CAPS,
    hostLayoutStatuses: { [a]: 'newer', [b]: 'current', [c]: 'unreadable' },
    hosts: [{ id: a, kind: 'local' }, { id: b, kind: 'remote' }, { id: c, kind: 'remote' }],
  }, actions: [
    { do: 'nativeReadOnly', host: a }, { do: 'nativeReadOnly', host: b }, { do: 'nativeReadOnly', host: c },
    { do: 'selectHost', host: b }, { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/b', contexts: {} } },
    { do: 'selectHost', host: a }, { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/a', contexts: {} } },
    { do: 'flushLayout', id: 'flush-readonly' },
  ] });
  assert.deepEqual(out.results, [true, false, true, true, true, true, false, false]);
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.host-b.same', 'self')]).ctx, 'root:/b');
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.host-a.same', 'self')]).ctx, 'root:/a');
  assert.deepEqual(out.posts.filter((p) => p.type === 'layoutSave').map((p) => p.hostID), [b]);
  assert.equal(out.posts.find((p) => p.type === 'layoutFlush')?.ok, false);
  assert.ok(out.events.some((e) => e.type === 'layout-save-error'));
});


test('a native bridge save failure is reported while the local layout remains intact', () => {
  const host = 'host-a';
  const out = boot({ localStorage: {}, shell: { hostID: host, caps: CAPS, failLayoutSave: true }, actions: [
    { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/local', contexts: {} } },
    { do: 'flushLayout', id: 'flush-failed' },
  ] });
  assert.deepEqual(out.results, [false, false]);
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.host-a.same', 'self')]).ctx, 'root:/local');
  assert.equal(out.posts.find((p) => p.type === 'layoutFlush')?.ok, false);
  assert.ok(out.events.some((e) => e.type === 'layout-save-error'));
});


test('opening a same-ID workspace explicitly records its source host save time', () => {
  const a = 'host-a', b = 'host-b';
  const out = boot({ localStorage: { 'loom.layout.savedAt.host-a.same': '10', 'loom.layout.savedAt.host-b.same': '20' },
    shell: { hostID: a, caps: CAPS, hosts: [{ id: a, kind: 'local' }, { id: b, kind: 'remote' }] }, actions: [
      { do: 'loadUi', ws: 'same', host: b }, { do: 'beforeOpen', ws: 'same', host: b },
      { do: 'loadUi', ws: 'same', host: a }, { do: 'beforeOpen', ws: 'same', host: a },
    ] });
  assert.equal(out.results[1], 20);
  assert.equal(out.results[3], 10);
});


test('a newer host is not hydrated even if its snapshot was captured earlier', () => {
  const a = 'host-a', b = 'host-b';
  const snap = (hostID, ctx) => makeNativeLayout({ hostID, lastWs: 'same', savedAt: 50,
    workspaces: { same: { savedAt: 50, ui: { ctx, contexts: {} } } } });
  const out = boot({ localStorage: {}, shell: { hostID: a, caps: CAPS,
    hostLayoutStatuses: { [a]: 'newer' }, hostLayouts: { [a]: snap(a, 'root:/old-a'), [b]: snap(b, 'root:/b') },
  }, actions: [] });
  assert.equal(out.localStorage[scopedKey('loom.ws.host-a.same', 'self')], undefined);
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.host-b.same', 'self')]).ctx, 'root:/b');
});


test('a pending protected-host save cannot be hidden by a successful save for another host', () => {
  const a = 'host-a', b = 'host-b';
  const out = boot({ localStorage: {}, shell: { hostID: a, caps: CAPS,
    hostLayoutStatuses: { [a]: 'newer' }, hosts: [{ id: a, kind: 'local' }, { id: b, kind: 'remote' }],
  }, actions: [
    { do: 'scheduleUi', ws: 'same', ui: { ctx: 'root:/a', contexts: {} } },
    { do: 'selectHost', host: b }, { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/b', contexts: {} } },
  ] });
  assert.equal(out.results[2], false, 'the flush reports A even though B saved successfully');
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.host-a.same', 'self')]).ctx, 'root:/a');
  assert.equal(JSON.parse(out.localStorage[scopedKey('loom.ws.host-b.same', 'self')]).ctx, 'root:/b');
  assert.deepEqual(out.posts.filter((p) => p.type === 'layoutSave').map((p) => p.hostID), [b]);
});


test('a failed mirror send stays in the close barrier across a later host switch', () => {
  const a = 'host-a', b = 'host-b';
  const out = boot({ localStorage: {}, shell: { hostID: a, caps: CAPS, failLayoutSave: true,
    hosts: [{ id: a, kind: 'local' }, { id: b, kind: 'remote' }],
  }, actions: [
    { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/a', contexts: {} } },
    { do: 'nativeFailure', fail: false }, { do: 'selectHost', host: b },
    { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/b', contexts: {} } }, { do: 'flushLayout', id: 'flush' },
    { do: 'selectHost', host: a }, { do: 'saveUi', ws: 'same', ui: { ctx: 'root:/a', contexts: {} } },
    { do: 'flushLayout', id: 'retry' },
  ] });
  assert.equal(out.results[0], false);
  assert.equal(out.results[3], true);
  assert.equal(out.results[4], false, 'B success does not acknowledge the failed A mirror');
  assert.equal(out.results[6], true);
  assert.equal(out.results[7], true, 'successful A retry clears its failure');
  assert.deepEqual(out.posts.filter((p) => p.type === 'layoutFlush').map((p) => p.ok), [false, true]);
});


test('a failed workspace mirror is not cleared by another workspace on the same host', () => {
  const a = 'host-a';
  const out = boot({ localStorage: {}, shell: { hostID: a, caps: CAPS, failLayoutSave: true }, actions: [
    { do: 'saveUi', ws: 'first', ui: { ctx: 'root:/first', contexts: {} } },
    { do: 'nativeFailure', fail: false },
    { do: 'saveUi', ws: 'second', ui: { ctx: 'root:/second', contexts: {} } },
    { do: 'flushLayout', id: 'still-failed' },
    { do: 'saveUi', ws: 'first', ui: { ctx: 'root:/first', contexts: {} } },
    { do: 'flushLayout', id: 'recovered' },
  ] });
  assert.equal(out.results[0], false);
  assert.equal(out.results[2], true);
  assert.equal(out.results[3], false, 'the second workspace does not repair the first');
  assert.equal(out.results[5], true, 'retrying the failed workspace clears the barrier');
});

test('file tabs migrate to one reader per context, preserving the active document and split', () => {
  const file = path => ({ k: 'file', id: 'w@' + path, ws: 'w', path });
  const term = { k: 'terminal', id: 't' };
  const tabs = [
    { id: 'one', tree: { a: term, b: file('/a'), d: 'h', r: 0.35 }, focus: 'terminal:t' },
    { id: 'two', tree: file('/b'), focus: 'file:w@/b' },
  ];
  const saved = { editorState: 2, contexts: { c: { tabs, active: 'two' }, d: { tabs: [tabs[1]], active: 'two' } } };
  const before = structuredClone(saved);
  const { value } = upgradeUi(saved);
  const { c, d } = value.contexts;
  assert.equal(c.active, 'one');
  assert.equal(c.tabs.length, 1);
  assert.equal(c.tabs[0].tree.a, term);
  assert.equal(c.tabs[0].tree.r, 0.35);
  const reader = c.tabs[0].tree.b;
  assert.equal(reader.current, '/b');
  assert.equal(reader.id, 'w@c');
  assert.equal(c.tabs[0].focus, 'file:w@c');
  assert.deepEqual(reader.files.map(f => f.path), ['/a', '/b']);
  assert.equal(d.tabs[0].tree.id, 'w@d');
  assert.deepEqual(saved, before);
  assert.deepEqual(upgradeUi(value).value, value);
});
