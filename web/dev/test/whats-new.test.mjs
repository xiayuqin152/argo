// node --test web/dev/test/ — IA-06 / FT45-02 ②: the one-time 「新」 marks
// (whats-new-model.js). A mark shows until the user uses the feature or 14
// days after it was first shown; a built-in feature older than 30 days never
// shows; update notes add marks through `[cmd:<id>]` tags.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createNewMarks, notesCommands, stripNoteTags, SHOW_DAYS, FEATURE_DAYS } from '../../js/whats-new-model.js';

const DAY = 86400000;
const T0 = Date.parse('2026-11-06T09:00:00+08:00');
// A store like util.store: get(key, fallback) / set(key, value) → boolean.
function memStore(init = {}, { fail = false } = {}) {
  const data = { ...init };
  return { data, get: (k, d) => (k in data ? JSON.parse(data[k]) : d), set: (k, v) => { if (fail) return false; data[k] = JSON.stringify(v); return true; } };
}
const marks = (opts = {}) => {
  let now = opts.now ?? T0;
  const store = opts.store || memStore();
  const m = createNewMarks({ store, now: () => now, known: opts.known || ((id) => id !== 'cmd:gone') });
  return { m, store, at: (t) => { now = t; } };
};

test('a built-in feature shows until used, then never again', () => {
  const { m, store } = marks();
  m.add([{ id: 'cmd:newLeader', since: '2026-11-05' }]);
  assert.equal(m.isNew('cmd:newLeader'), true);
  m.used('cmd:newLeader');
  assert.equal(m.isNew('cmd:newLeader'), false);
  // The decision survives a reload of the page (same store).
  const again = createNewMarks({ store, now: () => T0, known: () => true });
  again.add([{ id: 'cmd:newLeader', since: '2026-11-05' }]);
  assert.equal(again.isNew('cmd:newLeader'), false);
});

test('a mark expires SHOW_DAYS after it was first shown, not after it was added', () => {
  const { m, at } = marks();
  m.add([{ id: 'set:resume', since: '2026-11-06' }]);
  at(T0 + 3 * DAY);
  assert.equal(m.isNew('set:resume'), true, 'first shown on day 3');
  at(T0 + (3 + SHOW_DAYS) * DAY - 1);
  assert.equal(m.isNew('set:resume'), true);
  at(T0 + (3 + SHOW_DAYS) * DAY + 1);
  assert.equal(m.isNew('set:resume'), false);
});

test('a built-in feature older than FEATURE_DAYS never shows (a user who installs later)', () => {
  const { m, at } = marks();
  m.add([{ id: 'cmd:old', since: '2026-11-06' }]);
  at(T0 + (FEATURE_DAYS + 1) * DAY);
  assert.equal(m.isNew('cmd:old'), false);
});

test('update notes: [cmd:id] tags mark registered commands only', () => {
  assert.deepEqual(notesCommands('一个键跳到下一个需要你的 Agent [cmd:nextAttention]\n[cmd:jsonView] 作为 JSON 查看 [cmd:gone]\n[cmd:../x] [cmd:] [cmd:a b]\n'),
    ['nextAttention', 'jsonView', 'gone']);
  assert.deepEqual(notesCommands(''), []);
  assert.deepEqual(notesCommands(null), []);
  assert.deepEqual(notesCommands('[cmd:x]'.repeat(100)), ['x'], 'one id once');
  assert.equal(stripNoteTags('[cmd:nextAttention] 一个键跳到下一个需要你的 Agent'), '一个键跳到下一个需要你的 Agent');
  const { m } = marks();
  assert.deepEqual(m.fromNotes('新功能 [cmd:newLeader]\n[cmd:gone] 已删除的命令'), ['cmd:newLeader']);
  assert.equal(m.isNew('cmd:newLeader'), true);
  assert.equal(m.isNew('cmd:gone'), false);
});

test('a broken or full store never breaks the page', () => {
  const broken = { get: () => { throw new Error('quota'); }, set: () => { throw new Error('quota'); } };
  const m = createNewMarks({ store: broken, now: () => T0, known: () => true });
  m.add([{ id: 'cmd:newLeader', since: '2026-11-06' }]);
  assert.equal(m.isNew('cmd:newLeader'), true);
  m.used('cmd:newLeader');
  assert.equal(m.isNew('cmd:newLeader'), false, 'the in-memory state still applies');
  const wrongShape = createNewMarks({ store: memStore({ 'loom.seen': JSON.stringify(['x']) }), now: () => T0, known: () => true });
  wrongShape.add([{ id: 'cmd:newLeader', since: '2026-11-06' }]);
  assert.equal(wrongShape.isNew('cmd:newLeader'), true);
});

// loom.seen is shared with other one-time notices (FT8-03's full-permission
// note writes its own key): saving the marks keeps keys written after load.
test('saving the marks keeps the other keys of the shared loom.seen record', () => {
  const store = memStore({ 'loom.seen': JSON.stringify({ early: true }) });
  const { m } = marks({ store });
  store.set('loom.seen', { ...store.get('loom.seen'), 'agent-full-permission': true });
  m.used('cmd:newLeader');
  const rec = store.get('loom.seen');
  assert.equal(rec.early, true);
  assert.equal(rec['agent-full-permission'], true);
  assert.ok(rec.used['cmd:newLeader']);
});
