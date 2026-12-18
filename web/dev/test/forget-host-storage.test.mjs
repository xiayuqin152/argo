// N3/F9: deleting a dev machine in the shell removes that host's records from
// this origin's localStorage, and only that host's.
// node --test web/dev/test/forget-host-storage.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { forgetHostStorage } from '../../js/native-layout.js';

const A = '22222222-2222-4222-8222-222222222222';
const B = '33333333-3333-4333-8333-333333333333';

function storeOf(entries) {
  const map = new Map(Object.entries(entries));
  return {
    get length() { return map.size; },
    key: (i) => [...map.keys()][i] ?? null,
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => { map.set(k, String(v)); },
    removeItem: (k) => { map.delete(k); },
    has: (k) => map.has(k),
    dump: () => Object.fromEntries(map),
  };
}

const ALL = (host) => [
  `loom.ws.${host}.w1`, `loom.layout.savedAt.${host}.w1`,
  `loom.closed.${host}.w1`, `loom.restore.${host}.w1`,
  `loom.lastWs.${host}`, `loom.layout.lastWs.savedAt.${host}`,
  `loom.sidebar.projects.collapsed.${host}`, `loom.sidebar.workspaces.collapsed.${host}`,
  `loom.sidebar.repoHint.off.${host}`,
  `loom.review.last.${host}`, `loom.review.cli.${host}`,
  `loom.agent.recent.${host}`, `loom.fork.recent.${host}`, `loom.race.recent.${host}`,
  `loom.automation.notices.${host}`, `loom.scheduled.notices.${host}`, `loom.ctxMru.${host}`, `loom.selfNotes.${host}`,
  `loom.hostCatalog.${host}`, `loom.layout.stash.${host}`,
  `loom.agent.profiles.${host}`, // the + menu's CLI catalog of that host (b_merge)
  `loom.board.mergeInto.${host}`,
  `loom.digestHintDay.${host}`,
  `loom.fork.asked.${host}`,
  `loom.task.recentBases.${host}`,
  `loom.race.recentChecks.${host}`,
  `loom.quickCommands.recent.${host}`,
  `loom.quickOpen.recent.${host}.w1`,
  `loom.quickOpen.recent.${host}|w1`,
  `argo.chat:${encodeURIComponent(host)}:w1:pane-1`,
  `loom.drafts:${encodeURIComponent(host)}`,
  `loom.drafts:${encodeURIComponent(`${host}:chat`)}`,
  `loom.discuss:${encodeURIComponent(host)}`,
  `loom.boot.${host}`,
  `loom.recallPins:${encodeURIComponent(host)}`,
  `loom.sentHistory:${encodeURIComponent(host)}`,
  `loom.leave.prefs:${encodeURIComponent(host)}`,
  `loom.leave.active:${encodeURIComponent(host)}`,
  `loom.layout.offered.${encodeURIComponent(host)}.w1`,
  `loom.pageState.stash.${host}`,
];

test('only the removed host\'s keys go; another host and window settings stay', () => {
  const entries = {
    'loom.settings': '{"termFont":15}',
    'argo.chat.workingEnter': 'queue',
    'loom.layout.owner': A,
    'loom.pageState.meta': JSON.stringify({ v: 1, host: A, keys: {} }),
    'loom.focus': JSON.stringify({ hostID: A, wsID: 'w1' }),
  };
  for (const key of ALL(A)) entries[key] = 'a';
  for (const key of ALL(B)) entries[key] = 'b';
  const store = storeOf(entries);
  assert.equal(forgetHostStorage(A, store), true);

  for (const key of ALL(A)) assert.equal(store.has(key), false, `A key removed: ${key}`);
  for (const key of ALL(B)) assert.equal(store.has(key), true, `B key kept: ${key}`);
  assert.equal(store.getItem('loom.settings'), '{"termFont":15}', 'window-wide settings are not touched');
  assert.equal(store.getItem('argo.chat.workingEnter'), 'queue', 'window-wide chat working-enter preference is not touched');
  assert.equal(store.has('loom.layout.owner'), false, 'the removed host no longer owns the origin');
  assert.equal(store.has('loom.pageState.meta'), false, 'the removed host no longer owns page-state meta');
  assert.equal(store.has('loom.focus'), false, 'the last-focus record of the removed host is gone (R7)');
});

test('a last-focus record naming another host stays', () => {
  const store = storeOf({ 'loom.focus': JSON.stringify({ hostID: B, wsID: 'w1' }), [`loom.ws.${A}.w1`]: 'a' });
  forgetHostStorage(A, store);
  assert.equal(JSON.parse(store.getItem('loom.focus')).hostID, B);
});

test('the owner mark of another host and an invalid id are left alone', () => {
  const store = storeOf({ 'loom.layout.owner': B, [`loom.ws.${A}.w1`]: 'a' });
  forgetHostStorage(A, store);
  assert.equal(store.getItem('loom.layout.owner'), B);
  assert.equal(store.has(`loom.ws.${A}.w1`), false);

  const other = storeOf({ [`loom.ws.${A}.w1`]: 'a' });
  assert.equal(forgetHostStorage('../x', other), false);
  assert.equal(other.has(`loom.ws.${A}.w1`), true);
});

// F11: the unscoped round-1 Agent catalog belonged to whatever host had this
// origin; the one-time scoping move never hands it to the page's host.
test('the unscoped round-1 CLI catalog is not moved to the page host', async () => {
  const { migrateLegacyStorage } = await import('../../js/host-storage.js');
  const store = storeOf({ 'loom.agent.profiles': '[{"name":"OTHER"}]' });
  migrateLegacyStorage(store, A);
  assert.equal(store.has(`loom.agent.profiles.${A}`), false);
});
