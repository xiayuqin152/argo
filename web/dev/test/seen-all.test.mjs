// FT51-02 「全部标为已看」: only finished-unread cards, each checked again just
// before its own seen request; a failed request stays unread; 「撤销」 puts the
// marks back in the page.
import test from 'node:test';
import assert from 'node:assert/strict';
import { unseenOf, markAllSeen, seenText, keepUnread } from '../../js/seen-all-model.js';

const now = Date.parse('2026-11-06T12:00:00Z');
const ago = (min) => new Date(now - min * 60000).toISOString();
const card = (run, extra) => ({ run, state: 'done', unread: true, stateStartedAt: ago(5), ...extra });

test('which cards count as finished and unread', () => {
  const list = [
    card('a'),
    card('waiting', { state: 'waiting' }),
    card('error', { state: 'error' }),
    card('working', { state: 'working' }),
    card('read', { unread: false }),
    card('old', { stateStartedAt: ago(120) }), // past UNREAD_FOR: no longer counted
    card('stale'), // the overview's copy says done; the live card waits now
  ];
  const live = (run) => (run === 'stale' ? card('stale', { state: 'waiting' }) : undefined);
  assert.deepEqual(unseenOf(list, live, now).map((a) => a.run), ['a']);
});

test('unseen selection passes host identity to live lookup for equal runs on different hosts', () => {
  const a = card('same', { hostID: 'a' }), b = card('same', { hostID: 'b' });
  const read = [];
  const live = (run, source) => {
    read.push([run, source.hostID]);
    return source.hostID === 'a' ? card(run, { state: 'working' }) : null;
  };
  assert.deepEqual(unseenOf([a, b], live, now), [b]);
  assert.deepEqual(read, [['same', 'a'], ['same', 'b']]);
});

test('marking: rechecked per card, failures stay unread, undo restores', async () => {
  const live = new Map([['b', card('b')]]);
  const list = [card('a'), card('b'), card('c', { state: 'error' }), card('d')];
  const sent = [], toasts = [];
  let emits = 0;
  const marked = await markAllSeen(list, {
    live: (run) => live.get(run),
    seen: async (run) => {
      sent.push(run);
      if (run === 'a') live.get('b').state = 'waiting'; // b starts waiting while a is being marked
      if (run === 'd') throw new Error('Argo 不可用');
    },
    emit: () => emits++, say: (...a) => toasts.push(a), now: () => now,
  });
  assert.equal(marked, 1);
  assert.deepEqual(sent, ['a', 'd'], 'one request per finished-unread card, in list order');
  assert.deepEqual(list.map((a) => a.unread), [false, true, true, true]);
  assert.equal(live.get('b').unread, true, 'the Agent that started waiting is not marked');
  const [[text, kind, opts]] = toasts;
  assert.deepEqual([text, kind, opts.action.label], ['已标记 1 个，1 个没标上', 'warn', '撤销']);
  assert.equal(emits, 1);
  opts.action.run();
  assert.equal(list[0].unread, true, 'undo puts the mark back');
  assert.equal(emits, 2);
});

test('nothing to mark: no request, no undo', async () => {
  const toasts = [];
  const sent = [];
  assert.equal(await markAllSeen([card('w', { state: 'waiting' })], { live: () => undefined, seen: async (r) => sent.push(r), emit() {}, say: (...a) => toasts.push(a), now: () => now }), 0);
  assert.deepEqual([sent, toasts], [[], [['没有做完未看的 Agent', '', undefined]]]);
  assert.equal(seenText(3), '已标记 3 个');
});

test('an undone mark survives the next read of the cards, until that turn ends or is seen', async () => {
  const kept = new Map();
  const toasts = [];
  const a = card('a');
  await markAllSeen([a], { live: () => undefined, seen: async () => {}, emit() {}, say: (...x) => toasts.push(x), kept, now: () => now });
  toasts[0][2].action.run();
  const fresh = () => [card('a', { unread: false })]; // loomd keeps it seen
  assert.equal(keepUnread(kept, fresh())[0].unread, true, 'the same turn reads unread in this page');
  assert.equal(keepUnread(kept, [card('a', { unread: false, state: 'working' })])[0].unread, false, 'a new turn drops the mark');
  assert.equal(kept.size, 0);
  assert.equal(keepUnread(kept, fresh())[0].unread, false);
});

test('a question arriving during mark-all stays unread after both the response and undo', async () => {
  const live = card('a');
  const drawn = { ...live };
  let undo;
  await markAllSeen([drawn], {
    live: () => live,
    seen: async () => Object.assign(live, { state: 'waiting', stateStartedAt: ago(1), waitingIDs: ['new-permission'] }),
    emit() {}, say: (text, kind, opts) => { undo = opts.action.run; }, now: () => now,
  });
  assert.equal(live.unread, true, 'a completed-turn read must not consume a new question');
  assert.deepEqual(live.waitingIDs, ['new-permission']);
  undo();
  assert.equal(live.unread, true);
});

test('undo restores only the completed turn the batch originally marked', async () => {
  const a = card('a'), kept = new Map();
  let undo;
  await markAllSeen([a], { live: () => a, seen: async () => {}, emit() {}, say: (text, kind, opts) => { undo = opts.action.run; }, kept, now: () => now });
  Object.assign(a, { stateStartedAt: ago(1), unread: false });
  undo();
  assert.equal(a.unread, false, 'undo must not make a later already-viewed turn unread');
  assert.equal(kept.size, 0);
});

test('custom match predicate marks finished-unread cards past UNREAD_FOR while default keeps 30m cutoff', async () => {
  const recent = card('recent', { stateStartedAt: ago(5) });
  const older = card('older', { stateStartedAt: ago(90) });
  const askingOld = card('asking-old', { stateStartedAt: ago(90), endsAsking: '继续吗？' });
  const waitingCard = card('waiting', { state: 'waiting', stateStartedAt: ago(90) });
  const list = [recent, older, askingOld, waitingCard];
  const liveMap = new Map(list.map((c) => [c.run, c]));
  const live = (run) => liveMap.get(run);

  // Default behavior preserves 30-minute UNREAD_FOR cutoff for Overview/Team.
  assert.deepEqual(unseenOf(list, live, now).map((a) => a.run), ['recent']);

  // Custom predicate (Persona sidebar indefinite unread-done) includes older done-unread cards.
  const match = (a) => !!a && a.state === 'done' && !a.interrupted && a.unread === true && !a.endsAsking;
  assert.deepEqual(unseenOf(list, live, now, match).map((a) => a.run), ['recent', 'older']);

  const sent = [];
  const kept = new Map();
  let undo;
  const marked = await markAllSeen(list, {
    live,
    seen: async (run) => { sent.push(run); },
    emit() {},
    say: (_text, _kind, opts) => { undo = opts?.action?.run; },
    kept,
    now: () => now,
    match,
  });
  assert.equal(marked, 2);
  assert.deepEqual(sent, ['recent', 'older']);
  assert.equal(recent.unread, false);
  assert.equal(older.unread, false);
  assert.equal(askingOld.unread, true);
  undo();
  assert.equal(older.unread, true);
  assert.equal(keepUnread(kept, [card('older', { stateStartedAt: ago(90), unread: false })])[0].unread, true);
});
